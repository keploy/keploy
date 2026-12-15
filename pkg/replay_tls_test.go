package pkg

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

type replayTLSTestCert struct {
	tls  tls.Certificate
	pool *x509.CertPool
}

func replayTLSNewCert(t *testing.T, cn string, serial int64) replayTLSTestCert {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(serial),
		Subject:               pkix.Name{CommonName: cn},
		DNSNames:              []string{cn, "localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(parsed)
	return replayTLSTestCert{
		tls:  tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key},
		pool: pool,
	}
}

type replayTLSFourTuple struct {
	local  netip.AddrPort
	remote netip.AddrPort
}

type replayTLSRecordingListener struct {
	net.Listener
	mu       sync.Mutex
	accepted []replayTLSFourTuple
}

func (l *replayTLSRecordingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	local, okL := addrToAddrPort(conn.LocalAddr())
	remote, okR := addrToAddrPort(conn.RemoteAddr())
	if okL && okR {
		l.mu.Lock()
		l.accepted = append(l.accepted, replayTLSFourTuple{local: local, remote: remote})
		l.mu.Unlock()
	}
	return conn, nil
}

func (l *replayTLSRecordingListener) lastAccepted() (replayTLSFourTuple, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.accepted) == 0 {
		return replayTLSFourTuple{}, false
	}
	return l.accepted[len(l.accepted)-1], true
}

func replayTLSHTTPTestCase(rawURL string, protoMajor int) *models.TestCase {
	return &models.TestCase{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    "tls-http-test",
		HTTPReq: models.HTTPReq{
			Method:     models.Method("GET"),
			URL:        rawURL,
			ProtoMajor: protoMajor,
			ProtoMinor: 1,
			Header:     map[string]string{},
		},
	}
}

func replayTLSStreamTestCase(rawURL string) *models.TestCase {
	return &models.TestCase{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    "tls-stream-test",
		HTTPReq: models.HTTPReq{
			Method:     models.Method("GET"),
			URL:        rawURL,
			ProtoMajor: 1,
			ProtoMinor: 1,
			Header:     map[string]string{"Accept": "text/event-stream"},
		},
		HTTPResp: models.HTTPResp{
			StatusCode: http.StatusOK,
			Header:     map[string]string{"Content-Type": "text/event-stream"},
		},
	}
}

func replayTLSGRPCTestCase(authority string) *models.TestCase {
	tc := grpcTestCase(authority, []models.GrpcLengthPrefixedMessage{{}})
	tc.GrpcReq.Headers.PseudoHeaders[":scheme"] = "https"
	return tc
}

func assertUnknownAuthorityErr(t *testing.T, err error, contextMsg string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected x509 error, got nil", contextMsg)
	}
	var unknownAuth x509.UnknownAuthorityError
	if !errors.As(err, &unknownAuth) {
		t.Fatalf("%s: expected x509.UnknownAuthorityError, got %T: %v", contextMsg, err, err)
	}
}

func TestReplayTLS_OwnedHTTPSAndCertRotation(t *testing.T) {
	cert1 := replayTLSNewCert(t, "local.app.test", 1)
	cert2 := replayTLSNewCert(t, "local.app.test", 2)

	var activeCert atomic.Pointer[tls.Certificate]
	activeCert.Store(&cert1.tls)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/events":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("event: tick\ndata: ok\n\n"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(r.Proto))
		}
	}))
	srv.EnableHTTP2 = true
	srv.TLS = &tls.Config{
		MinVersion: tls.VersionTLS12,
		NextProtos: []string{"h2", "http/1.1"},
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			return &tls.Config{
				MinVersion:   tls.VersionTLS12,
				NextProtos:   []string{"h2", "http/1.1"},
				Certificates: []tls.Certificate{*activeCert.Load()},
			}, nil
		},
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	alwaysOwned := func(context.Context, netip.AddrPort, netip.AddrPort) (bool, error) {
		return true, nil
	}

	assertAllHTTPModesPass := func(phase string) {
		t.Helper()
		cfg := SimulationConfig{
			APITimeout:       5,
			TargetFromURL:    true,
			PeerOwnerChecker: alwaysOwned,
		}

		resp1, err := SimulateHTTP(context.Background(), replayTLSHTTPTestCase(srv.URL+"/ping", 1), "set", zap.NewNop(), cfg)
		if err != nil {
			t.Fatalf("%s: HTTP/1.1 failed: %v", phase, err)
		}
		if resp1.StatusCode != http.StatusOK || resp1.Body != "HTTP/1.1" {
			t.Fatalf("%s: HTTP/1.1 got status=%d body=%q, want 200 HTTP/1.1", phase, resp1.StatusCode, resp1.Body)
		}

		resp2, err := SimulateHTTP(context.Background(), replayTLSHTTPTestCase(srv.URL+"/ping", 2), "set", zap.NewNop(), cfg)
		if err != nil {
			t.Fatalf("%s: HTTP/2 failed: %v", phase, err)
		}
		if resp2.StatusCode != http.StatusOK || resp2.Body != "HTTP/2.0" {
			t.Fatalf("%s: HTTP/2 got status=%d body=%q, want 200 HTTP/2.0", phase, resp2.StatusCode, resp2.Body)
		}

		streamResp, err := SimulateHTTPStreaming(context.Background(), replayTLSStreamTestCase(srv.URL+"/events"), "set", zap.NewNop(), cfg)
		if err != nil {
			t.Fatalf("%s: SimulateHTTPStreaming failed: %v", phase, err)
		}
		body, readErr := io.ReadAll(streamResp.Reader)
		_ = streamResp.Reader.Close()
		if readErr != nil {
			t.Fatalf("%s: streaming read failed: %v", phase, readErr)
		}
		if streamResp.StatusCode != http.StatusOK || string(body) != "event: tick\ndata: ok\n\n" {
			t.Fatalf("%s: streaming got status=%d body=%q", phase, streamResp.StatusCode, string(body))
		}
	}

	// Verify pinning cert1 passes before rotation.
	if _, err := SimulateHTTP(context.Background(), replayTLSHTTPTestCase(srv.URL+"/ping", 1), "set", zap.NewNop(), SimulationConfig{
		APITimeout:    5,
		TargetFromURL: true,
		TLSConfig:     &tls.Config{RootCAs: cert1.pool, MinVersion: tls.VersionTLS12},
	}); err != nil {
		t.Fatalf("pre-rotation pinned cert1 failed: %v", err)
	}

	assertAllHTTPModesPass("before cert rotation")

	// Rotate to a brand-new self-signed certificate on the same server.
	activeCert.Store(&cert2.tls)

	// Confirm the old pinned cert no longer verifies (proving rotation took effect).
	_, pinnedErr := SimulateHTTP(context.Background(), replayTLSHTTPTestCase(srv.URL+"/ping", 1), "set", zap.NewNop(), SimulationConfig{
		APITimeout:    5,
		TargetFromURL: true,
		TLSConfig:     &tls.Config{RootCAs: cert1.pool, MinVersion: tls.VersionTLS12},
	})
	assertUnknownAuthorityErr(t, pinnedErr, "post-rotation pinned cert1")

	// Automatic peer-ownership trust continues to pass without re-recording or pinning.
	assertAllHTTPModesPass("after cert rotation")
}

func TestReplayTLS_OwnedGRPC(t *testing.T) {
	addr, _ := tlsGRPCServer(t, "orders.test", &streamingServer{respond: [][]byte{pbMsg("pong")}})
	_, port, _ := net.SplitHostPort(addr)
	verified := NewTLSVerifiedAddrSet()

	resp, err := SimulateGRPC(context.Background(), replayTLSGRPCTestCase("orders.test:"+port), "set", zap.NewNop(), SimulationConfig{
		APITimeout:       5,
		ConfigHost:       "127.0.0.1",
		TLSVerifiedAddrs: verified,
		PeerOwnerChecker: func(context.Context, netip.AddrPort, netip.AddrPort) (bool, error) {
			return true, nil
		},
	})
	if err != nil {
		t.Fatalf("owned TLS gRPC failed: %v", err)
	}
	if got := resp.AllMessages(); len(got) != 1 || int(got[0].MessageLength) != len(pbMsg("pong")) {
		t.Fatalf("unexpected gRPC response messages: %+v", got)
	}
	if !verified.Has(addr) {
		t.Fatalf("expected TLSVerifiedAddrs to mark %s after successful owned TLS handshake", addr)
	}
}

func TestReplayTLS_UnownedAndCheckerErrorsFailClosed(t *testing.T) {
	httpSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(httpSrv.Close)

	grpcAddr, _ := tlsGRPCServer(t, "orders.test", &streamingServer{respond: [][]byte{pbMsg("pong")}})
	_, grpcPort, _ := net.SplitHostPort(grpcAddr)

	cases := []struct {
		name    string
		checker ReplayPeerOwnerChecker
	}{
		{
			name: "unowned-false-nil",
			checker: func(context.Context, netip.AddrPort, netip.AddrPort) (bool, error) {
				return false, nil
			},
		},
		{
			name: "checker-error-false",
			checker: func(context.Context, netip.AddrPort, netip.AddrPort) (bool, error) {
				return false, errors.New("lookup failed")
			},
		},
		{
			name: "checker-error-true",
			checker: func(context.Context, netip.AddrPort, netip.AddrPort) (bool, error) {
				return true, errors.New("lookup failed")
			},
		},
	}

	for _, tc := range cases {
		t.Run("http/"+tc.name, func(t *testing.T) {
			_, err := SimulateHTTP(context.Background(), replayTLSHTTPTestCase(httpSrv.URL+"/ping", 1), "set", zap.NewNop(), SimulationConfig{
				APITimeout:       5,
				TargetFromURL:    true,
				PeerOwnerChecker: tc.checker,
			})
			assertUnknownAuthorityErr(t, err, "http "+tc.name)
		})

		t.Run("grpc/"+tc.name, func(t *testing.T) {
			_, err := SimulateGRPC(context.Background(), replayTLSGRPCTestCase("orders.test:"+grpcPort), "set", zap.NewNop(), SimulationConfig{
				APITimeout:       5,
				ConfigHost:       "127.0.0.1",
				PeerOwnerChecker: tc.checker,
			})
			assertUnknownAuthorityErr(t, err, "grpc "+tc.name)
		})
	}
}

func TestReplayTLS_TOCTOURevokedDuringHandshakeFailsClosed(t *testing.T) {
	httpSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(httpSrv.Close)

	grpcAddr, _ := tlsGRPCServer(t, "orders.test", &streamingServer{respond: [][]byte{pbMsg("pong")}})
	_, grpcPort, _ := net.SplitHostPort(grpcAddr)

	subtests := []struct {
		name       string
		secondBool bool
		secondErr  error
		wantSubstr string
	}{
		{
			name:       "revoked-false",
			secondBool: false,
			secondErr:  nil,
			wantSubstr: "ownership revoked",
		},
		{
			name:       "recheck-error",
			secondBool: true,
			secondErr:  errors.New("pid reused"),
			wantSubstr: "pid reused",
		},
	}

	for _, st := range subtests {
		t.Run("http/"+st.name, func(t *testing.T) {
			var calls atomic.Int32
			checker := func(context.Context, netip.AddrPort, netip.AddrPort) (bool, error) {
				if calls.Add(1) == 1 {
					return true, nil
				}
				return st.secondBool, st.secondErr
			}
			_, err := SimulateHTTP(context.Background(), replayTLSHTTPTestCase(httpSrv.URL+"/ping", 1), "set", zap.NewNop(), SimulationConfig{
				APITimeout:       5,
				TargetFromURL:    true,
				PeerOwnerChecker: checker,
			})
			if err == nil || !strings.Contains(err.Error(), st.wantSubstr) {
				t.Fatalf("expected error containing %q, got %v", st.wantSubstr, err)
			}
			if got := calls.Load(); got != 2 {
				t.Fatalf("expected checker to be called twice (pre-handshake + VerifyConnection), got %d", got)
			}
		})

		t.Run("grpc/"+st.name, func(t *testing.T) {
			var calls atomic.Int32
			checker := func(context.Context, netip.AddrPort, netip.AddrPort) (bool, error) {
				if calls.Add(1) == 1 {
					return true, nil
				}
				return st.secondBool, st.secondErr
			}
			_, err := SimulateGRPC(context.Background(), replayTLSGRPCTestCase("orders.test:"+grpcPort), "set", zap.NewNop(), SimulationConfig{
				APITimeout:       5,
				ConfigHost:       "127.0.0.1",
				PeerOwnerChecker: checker,
			})
			if err == nil || !strings.Contains(err.Error(), st.wantSubstr) {
				t.Fatalf("expected error containing %q, got %v", st.wantSubstr, err)
			}
			if got := calls.Load(); got != 2 {
				t.Fatalf("expected checker to be called twice (pre-handshake + VerifyConnection), got %d", got)
			}
		})
	}
}

func TestReplayTLS_ExplicitTLSConfigWinsAndNeverCallsChecker(t *testing.T) {
	serverCert := replayTLSNewCert(t, "orders.test", 10)
	wrongCert := replayTLSNewCert(t, "wrong.test", 11)

	httpSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(r.Proto))
	}))
	httpSrv.EnableHTTP2 = true
	httpSrv.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS12,
		NextProtos:   []string{"h2", "http/1.1"},
		Certificates: []tls.Certificate{serverCert.tls},
	}
	httpSrv.StartTLS()
	t.Cleanup(httpSrv.Close)

	grpcAddr, grpcRoots := tlsGRPCServer(t, "orders.test", &streamingServer{respond: [][]byte{pbMsg("pong")}})
	_, grpcPort, _ := net.SplitHostPort(grpcAddr)

	var checkerCalls atomic.Int32
	checker := func(context.Context, netip.AddrPort, netip.AddrPort) (bool, error) {
		checkerCalls.Add(1)
		return true, nil
	}

	_, err := SimulateHTTP(context.Background(), replayTLSHTTPTestCase(httpSrv.URL+"/ping", 1), "set", zap.NewNop(), SimulationConfig{
		APITimeout:       5,
		TargetFromURL:    true,
		TLSConfig:        &tls.Config{RootCAs: wrongCert.pool, MinVersion: tls.VersionTLS12},
		PeerOwnerChecker: checker,
	})
	assertUnknownAuthorityErr(t, err, "http explicit wrong CA")

	_, err = SimulateGRPC(context.Background(), replayTLSGRPCTestCase("orders.test:"+grpcPort), "set", zap.NewNop(), SimulationConfig{
		APITimeout:       5,
		ConfigHost:       "127.0.0.1",
		TLSConfig:        &tls.Config{RootCAs: wrongCert.pool, MinVersion: tls.VersionTLS12},
		PeerOwnerChecker: checker,
	})
	assertUnknownAuthorityErr(t, err, "grpc explicit wrong CA")

	if got := checkerCalls.Load(); got != 0 {
		t.Fatalf("expected PeerOwnerChecker to be called 0 times when TLSConfig is set, got %d", got)
	}

	// Verify cloning prevents mutating caller's TLSConfig.NextProtos across HTTP/2 and gRPC.
	sharedHTTP := &tls.Config{
		RootCAs:    serverCert.pool,
		MinVersion: tls.VersionTLS12,
		NextProtos: []string{"http/1.1"},
	}
	if _, err := SimulateHTTP(context.Background(), replayTLSHTTPTestCase(httpSrv.URL+"/ping", 2), "set", zap.NewNop(), SimulationConfig{
		APITimeout:       5,
		TargetFromURL:    true,
		TLSConfig:        sharedHTTP,
		PeerOwnerChecker: checker,
	}); err != nil {
		t.Fatalf("http explicit valid CA failed: %v", err)
	}
	if !slices.Equal(sharedHTTP.NextProtos, []string{"http/1.1"}) {
		t.Fatalf("caller TLSConfig.NextProtos was mutated by HTTP replay: %v", sharedHTTP.NextProtos)
	}

	sharedGRPC := &tls.Config{
		RootCAs:    grpcRoots,
		MinVersion: tls.VersionTLS12,
		NextProtos: []string{"custom-proto"},
	}
	if _, err := SimulateGRPC(context.Background(), replayTLSGRPCTestCase("orders.test:"+grpcPort), "set", zap.NewNop(), SimulationConfig{
		APITimeout:       5,
		ConfigHost:       "127.0.0.1",
		TLSConfig:        sharedGRPC,
		PeerOwnerChecker: checker,
	}); err != nil {
		t.Fatalf("grpc explicit valid CA failed: %v", err)
	}
	if !slices.Equal(sharedGRPC.NextProtos, []string{"custom-proto"}) {
		t.Fatalf("caller TLSConfig.NextProtos was mutated by gRPC replay: %v", sharedGRPC.NextProtos)
	}
	if got := checkerCalls.Load(); got != 0 {
		t.Fatalf("expected PeerOwnerChecker to remain uncalled with valid explicit TLSConfig, got %d", got)
	}
}

func TestReplayTLS_TLS11RefusedEvenWhenPeerOwned(t *testing.T) {
	cert := replayTLSNewCert(t, "legacy.test", 20)

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	t.Cleanup(func() {
		_ = rawLn.Close()
		wg.Wait()
	})

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, acceptErr := rawLn.Accept()
			if acceptErr != nil {
				return
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer func() { _ = c.Close() }()
				tlsSrv := tls.Server(c, &tls.Config{
					Certificates: []tls.Certificate{cert.tls},
					MinVersion:   tls.VersionTLS11, // #nosec G402 -- intentionally testing TLS 1.1 refusal
					MaxVersion:   tls.VersionTLS11,
				})
				_ = tlsSrv.Handshake()
			}(conn)
		}
	}()

	var httpCalls atomic.Int32
	_, err = SimulateHTTP(context.Background(), replayTLSHTTPTestCase("https://"+rawLn.Addr().String()+"/ping", 1), "set", zap.NewNop(), SimulationConfig{
		APITimeout:    5,
		TargetFromURL: true,
		PeerOwnerChecker: func(context.Context, netip.AddrPort, netip.AddrPort) (bool, error) {
			httpCalls.Add(1)
			return true, nil
		},
	})
	if err == nil {
		t.Fatal("expected TLS 1.1 HTTPS server to be refused even when peer is owned")
	}
	if httpCalls.Load() == 0 {
		t.Fatal("expected PeerOwnerChecker to be consulted before TLS 1.1 refusal")
	}

	_, port, _ := net.SplitHostPort(rawLn.Addr().String())
	var grpcCalls atomic.Int32
	_, err = SimulateGRPC(context.Background(), replayTLSGRPCTestCase("legacy.test:"+port), "set", zap.NewNop(), SimulationConfig{
		APITimeout: 5,
		ConfigHost: "127.0.0.1",
		PeerOwnerChecker: func(context.Context, netip.AddrPort, netip.AddrPort) (bool, error) {
			grpcCalls.Add(1)
			return true, nil
		},
	})
	if err == nil {
		t.Fatal("expected TLS 1.1 gRPC server to be refused even when peer is owned")
	}
	if grpcCalls.Load() == 0 {
		t.Fatal("expected PeerOwnerChecker to be consulted before TLS 1.1 gRPC refusal")
	}
}

func TestReplayTLS_ExactFourTuplePassedToChecker(t *testing.T) {
	t.Run("http", func(t *testing.T) {
		cert := replayTLSNewCert(t, "tuple-http.test", 30)
		baseLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		recLn := &replayTLSRecordingListener{Listener: baseLn}

		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		}))
		_ = srv.Listener.Close()
		srv.Listener = recLn
		srv.TLS = &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{cert.tls},
		}
		srv.StartTLS()
		t.Cleanup(srv.Close)

		var mu sync.Mutex
		var seen []replayTLSFourTuple
		_, err = SimulateHTTP(context.Background(), replayTLSHTTPTestCase(srv.URL+"/ping", 1), "set", zap.NewNop(), SimulationConfig{
			APITimeout:    5,
			TargetFromURL: true,
			PeerOwnerChecker: func(_ context.Context, local, remote netip.AddrPort) (bool, error) {
				mu.Lock()
				seen = append(seen, replayTLSFourTuple{local: local, remote: remote})
				mu.Unlock()
				return true, nil
			},
		})
		if err != nil {
			t.Fatalf("HTTP request failed: %v", err)
		}

		accepted, ok := recLn.lastAccepted()
		if !ok {
			t.Fatal("server did not record an accepted connection")
		}
		mu.Lock()
		defer mu.Unlock()
		if len(seen) != 2 {
			t.Fatalf("expected 2 checker calls (pre-handshake + VerifyConnection), got %d", len(seen))
		}
		for i, tup := range seen {
			if !tup.local.IsValid() || tup.local.Port() == 0 || tup.local.Addr().IsUnspecified() {
				t.Fatalf("call %d: invalid local addr %v", i, tup.local)
			}
			if !tup.remote.IsValid() || tup.remote.Port() == 0 || tup.remote.Addr().IsUnspecified() {
				t.Fatalf("call %d: invalid remote addr %v", i, tup.remote)
			}
			if tup.local != accepted.remote || tup.remote != accepted.local {
				t.Fatalf("call %d: checker saw (%s -> %s), server accepted (%s <- %s)",
					i, tup.local, tup.remote, accepted.local, accepted.remote)
			}
		}
	})

	t.Run("grpc", func(t *testing.T) {
		cert := replayTLSNewCert(t, "tuple-grpc.test", 31)
		baseLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		recLn := &replayTLSRecordingListener{Listener: baseLn}
		srv := &streamingServer{respond: [][]byte{pbMsg("pong")}}
		g := grpc.NewServer(
			grpc.Creds(credentials.NewTLS(&tls.Config{
				Certificates: []tls.Certificate{cert.tls},
				MinVersion:   tls.VersionTLS12,
			})),
			grpc.ForceServerCodec(rawSrvCodec{}),
			grpc.UnknownServiceHandler(srv.handle),
		)
		go func() { _ = g.Serve(recLn) }()
		t.Cleanup(func() { g.Stop(); _ = recLn.Close() })

		_, port, _ := net.SplitHostPort(recLn.Addr().String())
		var mu sync.Mutex
		var seen []replayTLSFourTuple
		_, err = SimulateGRPC(context.Background(), replayTLSGRPCTestCase("tuple-grpc.test:"+port), "set", zap.NewNop(), SimulationConfig{
			APITimeout: 5,
			ConfigHost: "127.0.0.1",
			PeerOwnerChecker: func(_ context.Context, local, remote netip.AddrPort) (bool, error) {
				mu.Lock()
				seen = append(seen, replayTLSFourTuple{local: local, remote: remote})
				mu.Unlock()
				return true, nil
			},
		})
		if err != nil {
			t.Fatalf("gRPC request failed: %v", err)
		}

		accepted, ok := recLn.lastAccepted()
		if !ok {
			t.Fatal("gRPC server did not record an accepted connection")
		}
		mu.Lock()
		defer mu.Unlock()
		if len(seen) != 2 {
			t.Fatalf("expected 2 checker calls (pre-handshake + VerifyConnection), got %d", len(seen))
		}
		for i, tup := range seen {
			if !tup.local.IsValid() || tup.local.Port() == 0 || tup.local.Addr().IsUnspecified() {
				t.Fatalf("call %d: invalid local addr %v", i, tup.local)
			}
			if !tup.remote.IsValid() || tup.remote.Port() == 0 || tup.remote.Addr().IsUnspecified() {
				t.Fatalf("call %d: invalid remote addr %v", i, tup.remote)
			}
			if tup.local != accepted.remote || tup.remote != accepted.local {
				t.Fatalf("call %d: checker saw (%s -> %s), server accepted (%s <- %s)",
					i, tup.local, tup.remote, accepted.local, accepted.remote)
			}
		}
	})
}

type fakeNetAddr struct {
	network string
	value   string
}

func (a fakeNetAddr) Network() string { return a.network }
func (a fakeNetAddr) String() string  { return a.value }

func TestReplayTLS_HelperEdgeCases(t *testing.T) {
	t.Run("addrToAddrPort", func(t *testing.T) {
		if _, ok := addrToAddrPort(nil); ok {
			t.Fatal("nil addr should fail")
		}
		if _, ok := addrToAddrPort(&net.TCPAddr{IP: net.IPv4zero, Port: 443}); ok {
			t.Fatal("unspecified IPv4 should fail")
		}
		if _, ok := addrToAddrPort(&net.TCPAddr{IP: net.IPv6unspecified, Port: 443}); ok {
			t.Fatal("unspecified IPv6 should fail")
		}
		if _, ok := addrToAddrPort(&net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0}); ok {
			t.Fatal("port 0 should fail")
		}
		if _, ok := addrToAddrPort(fakeNetAddr{network: "unix", value: "/tmp/app.sock"}); ok {
			t.Fatal("non-IP addr should fail")
		}
		ap, ok := addrToAddrPort(&net.TCPAddr{IP: net.ParseIP("::ffff:127.0.0.1"), Port: 8443})
		if !ok || !ap.Addr().Is4() || ap.String() != "127.0.0.1:8443" {
			t.Fatalf("expected unmapped IPv4 127.0.0.1:8443, got (%v, %v)", ap, ok)
		}
		ap2, ok := addrToAddrPort(fakeNetAddr{network: "tcp", value: "[::1]:9443"})
		if !ok || ap2.String() != "[::1]:9443" {
			t.Fatalf("expected [::1]:9443 from string fallback, got (%v, %v)", ap2, ok)
		}
	})

	t.Run("replayTLSServerName", func(t *testing.T) {
		cases := []struct {
			in   string
			want string
		}{
			{"orders.test:8443", "orders.test"},
			{"  orders.test:443  ", "orders.test"},
			{"[::1]:8443", "::1"},
			{"[::1]", "::1"},
			{"localhost", "localhost"},
		}
		for _, tc := range cases {
			if got := replayTLSServerName(tc.in); got != tc.want {
				t.Fatalf("replayTLSServerName(%q) = %q, want %q", tc.in, got, tc.want)
			}
		}
	})

	t.Run("verifyReplayPeerConnection", func(t *testing.T) {
		local := netip.MustParseAddrPort("127.0.0.1:50000")
		remote := netip.MustParseAddrPort("127.0.0.1:8443")
		cert := replayTLSNewCert(t, "verify-edge.test", 40)
		parsedLeaf, err := x509.ParseCertificate(cert.tls.Certificate[0])
		if err != nil {
			t.Fatal(err)
		}
		allow := func(context.Context, netip.AddrPort, netip.AddrPort) (bool, error) { return true, nil }

		if err := verifyReplayPeerConnection(context.Background(), tls.ConnectionState{
			Version:          tls.VersionTLS11,
			PeerCertificates: []*x509.Certificate{parsedLeaf},
		}, "verify-edge.test", local, remote, true, allow); err == nil {
			t.Fatal("expected TLS 1.1 to be rejected")
		}
		if err := verifyReplayPeerConnection(context.Background(), tls.ConnectionState{
			Version:          tls.VersionTLS12,
			PeerCertificates: nil,
		}, "verify-edge.test", local, remote, true, allow); err == nil {
			t.Fatal("expected empty PeerCertificates to be rejected")
		}
		if err := verifyReplayPeerConnection(context.Background(), tls.ConnectionState{
			Version:          tls.VersionTLS12,
			PeerCertificates: []*x509.Certificate{nil},
		}, "verify-edge.test", local, remote, true, allow); err == nil {
			t.Fatal("expected nil leaf certificate to be rejected")
		}
		if err := verifyReplayPeerConnection(context.Background(), tls.ConnectionState{
			Version:          tls.VersionTLS12,
			PeerCertificates: []*x509.Certificate{{Raw: []byte("not-valid-der")}},
		}, "verify-edge.test", local, remote, true, allow); err == nil {
			t.Fatal("expected unparseable leaf certificate to be rejected")
		}
		if err := verifyReplayPeerConnection(context.Background(), tls.ConnectionState{
			Version:          tls.VersionTLS13,
			PeerCertificates: []*x509.Certificate{parsedLeaf},
		}, "verify-edge.test", local, remote, true, func(context.Context, netip.AddrPort, netip.AddrPort) (bool, error) {
			return false, nil
		}); err == nil {
			t.Fatal("expected revoked ownership to be rejected")
		}
		if err := verifyReplayPeerConnection(context.Background(), tls.ConnectionState{
			Version:          tls.VersionTLS13,
			PeerCertificates: []*x509.Certificate{parsedLeaf},
		}, "verify-edge.test", local, remote, true, func(context.Context, netip.AddrPort, netip.AddrPort) (bool, error) {
			return true, errors.New("lookup failed")
		}); err == nil {
			t.Fatal("expected checker error to be rejected")
		}
		if err := verifyReplayPeerConnection(context.Background(), tls.ConnectionState{
			Version:          tls.VersionTLS13,
			PeerCertificates: []*x509.Certificate{parsedLeaf},
		}, "verify-edge.test", local, remote, true, allow); err != nil {
			t.Fatalf("expected valid cert and owned peer to pass, got %v", err)
		}
		// Unanchored pre-check (e.g. accept() race) recovers when VerifyConnection confirms ownership.
		if err := verifyReplayPeerConnection(context.Background(), tls.ConnectionState{
			Version:          tls.VersionTLS13,
			PeerCertificates: []*x509.Certificate{parsedLeaf},
		}, "verify-edge.test", local, remote, false, allow); err != nil {
			t.Fatalf("expected unanchored pre-check to pass when VerifyConnection proves ownership, got %v", err)
		}
		// Unowned self-signed cert fails closed with wrapped x509 error, reason, and --app-ca hint.
		unownedErr := verifyReplayPeerConnection(context.Background(), tls.ConnectionState{
			Version:          tls.VersionTLS13,
			PeerCertificates: []*x509.Certificate{parsedLeaf},
		}, "verify-edge.test", local, remote, false, func(context.Context, netip.AddrPort, netip.AddrPort) (bool, error) {
			return false, errors.New("proc fd permission denied")
		})
		assertUnknownAuthorityErr(t, unownedErr, "unowned wrapped error")
		if !strings.Contains(unownedErr.Error(), "proc fd permission denied") || !strings.Contains(unownedErr.Error(), "--app-ca") {
			t.Fatalf("expected wrapped error to include reason and --app-ca remedy, got %v", unownedErr)
		}
	})
}

func TestReplayTLS_GRPC_CleartextFallbackPreservedWithPeerOwnerChecker(t *testing.T) {
	srv := &streamingServer{respond: [][]byte{pbMsg("h2c-ok")}}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	g := grpc.NewServer(
		grpc.ForceServerCodec(rawSrvCodec{}),
		grpc.UnknownServiceHandler(srv.handle),
	)
	go func() { _ = g.Serve(ln) }()
	t.Cleanup(func() { g.Stop(); _ = ln.Close() })

	_, port, _ := net.SplitHostPort(ln.Addr().String())
	verified := NewTLSVerifiedAddrSet()
	resp, err := SimulateGRPC(context.Background(), replayTLSGRPCTestCase("cleartext.test:"+port), "set", zap.NewNop(), SimulationConfig{
		APITimeout:       5,
		ConfigHost:       "127.0.0.1",
		TLSVerifiedAddrs: verified,
		PeerOwnerChecker: func(context.Context, netip.AddrPort, netip.AddrPort) (bool, error) {
			return true, nil
		},
	})
	if err != nil {
		t.Fatalf("expected loopback cleartext gRPC fallback to succeed with PeerOwnerChecker set, got %v", err)
	}
	if len(resp.AllMessages()) != 1 {
		t.Fatalf("expected 1 cleartext gRPC message, got %d", len(resp.AllMessages()))
	}
	if verified.Has(ln.Addr().String()) {
		t.Fatalf("cleartext fallback must not mark %s as TLS-verified", ln.Addr().String())
	}
}

func TestReplayTLS_HandshakeRespectsDialContextDeadline(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(srv.Close)

	t.Run("DialTLSContext preserves 30s dialCtx deadline without 10s cap", func(t *testing.T) {
		var sawDeadline bool
		var remaining time.Duration
		prepared, err := prepareHTTPRequest(context.Background(), replayTLSHTTPTestCase(srv.URL+"/ping", 1), "set", zap.NewNop(), SimulationConfig{
			APITimeout:    30,
			TargetFromURL: true,
			PeerOwnerChecker: func(ctx context.Context, _, _ netip.AddrPort) (bool, error) {
				if dl, ok := ctx.Deadline(); ok {
					sawDeadline = true
					remaining = time.Until(dl)
				}
				return true, nil
			},
		})
		if err != nil {
			t.Fatalf("prepareHTTPRequest failed: %v", err)
		}
		tr, ok := prepared.Client.Transport.(*http.Transport)
		if !ok || tr.DialTLSContext == nil {
			t.Fatalf("expected *http.Transport with custom DialTLSContext")
		}
		dialCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		conn, err := tr.DialTLSContext(dialCtx, "tcp", srv.Listener.Addr().String())
		if err != nil {
			t.Fatalf("DialTLSContext failed: %v", err)
		}
		_ = conn.Close()
		if !sawDeadline {
			t.Fatal("expected 30s dialCtx deadline to propagate into PeerOwnerChecker")
		}
		if remaining < 20*time.Second {
			t.Fatalf("handshake context deadline was capped to %s (< 20s) instead of honoring 30s dialCtx", remaining)
		}
	})

	t.Run("bounded apiTimeout without caller deadline injects no hidden 10s context clock", func(t *testing.T) {
		var sawDeadline bool
		resp, err := SimulateHTTP(context.Background(), replayTLSHTTPTestCase(srv.URL+"/ping", 1), "set", zap.NewNop(), SimulationConfig{
			APITimeout:    30,
			TargetFromURL: true,
			PeerOwnerChecker: func(ctx context.Context, _, _ netip.AddrPort) (bool, error) {
				if _, ok := ctx.Deadline(); ok {
					sawDeadline = true
				}
				return true, nil
			},
		})
		if err != nil {
			t.Fatalf("SimulateHTTP failed: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		if sawDeadline {
			t.Fatal("expected bounded APITimeout=30 without caller deadline to inject NO hidden handshake deadline")
		}
	})

	t.Run("unbounded request has no hidden handshake clock", func(t *testing.T) {
		var sawDeadline bool
		resp, err := SimulateHTTP(context.Background(), replayTLSHTTPTestCase(srv.URL+"/ping", 1), "set", zap.NewNop(), SimulationConfig{
			APITimeout:    0,
			Unbounded:     true,
			TargetFromURL: true,
			PeerOwnerChecker: func(ctx context.Context, _, _ netip.AddrPort) (bool, error) {
				if _, ok := ctx.Deadline(); ok {
					sawDeadline = true
				}
				return true, nil
			},
		})
		if err != nil {
			t.Fatalf("SimulateHTTP unbounded failed: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		if sawDeadline {
			t.Fatal("expected Unbounded=true request to carry NO hidden handshake deadline into PeerOwnerChecker")
		}
	})

	t.Run("cancelled dialCtx aborts stalled TLS handshake promptly", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen failed: %v", err)
		}
		defer func() { _ = ln.Close() }()
		stopAccept := make(chan struct{})
		acceptDone := make(chan struct{})
		defer func() {
			close(stopAccept)
			_ = ln.Close()
			<-acceptDone
		}()
		go func() {
			defer close(acceptDone)
			c, aErr := ln.Accept()
			if aErr == nil {
				// Hold socket open without writing ServerHello until test finishes.
				<-stopAccept
				_ = c.Close()
			}
		}()

		prepared, err := prepareHTTPRequest(context.Background(), replayTLSHTTPTestCase("https://"+ln.Addr().String()+"/ping", 1), "set", zap.NewNop(), SimulationConfig{
			APITimeout:    30,
			TargetFromURL: true,
			PeerOwnerChecker: func(context.Context, netip.AddrPort, netip.AddrPort) (bool, error) {
				return true, nil
			},
		})
		if err != nil {
			t.Fatalf("prepareHTTPRequest failed: %v", err)
		}
		tr := prepared.Client.Transport.(*http.Transport)
		dialCtx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
		defer cancel()
		conn, err := tr.DialTLSContext(dialCtx, "tcp", ln.Addr().String())
		if conn != nil {
			_ = conn.Close()
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded on stalled TLS handshake, got %v", err)
		}
	})
}

func TestReplayTLS_PreHandshakeAcceptRaceRecoversInVerifyConnection(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("accepted"))
	}))
	t.Cleanup(srv.Close)

	var calls atomic.Int32
	resp, err := SimulateHTTP(context.Background(), replayTLSHTTPTestCase(srv.URL+"/ping", 1), "set", zap.NewNop(), SimulationConfig{
		APITimeout:    5,
		TargetFromURL: true,
		PeerOwnerChecker: func(context.Context, netip.AddrPort, netip.AddrPort) (bool, error) {
			// Call 1 (pre-handshake) simulates socket still in listen queue (inode 0).
			// Call 2 (VerifyConnection, after ServerHello/accept) proves ownership.
			if calls.Add(1) == 1 {
				return false, nil
			}
			return true, nil
		},
	})
	if err != nil {
		t.Fatalf("expected post-accept VerifyConnection check to succeed after pre-accept miss, got %v", err)
	}
	if resp.StatusCode != http.StatusOK || resp.Body != "accepted" {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("expected 2 checker calls (pre-handshake + VerifyConnection), got %d", got)
	}
}

func TestReplayTLS_FailClosedWrapsErrorWithReasonAndAppCAHint(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	_, err := SimulateHTTP(context.Background(), replayTLSHTTPTestCase(srv.URL+"/ping", 1), "set", zap.NewNop(), SimulationConfig{
		APITimeout:    5,
		TargetFromURL: true,
		PeerOwnerChecker: func(context.Context, netip.AddrPort, netip.AddrPort) (bool, error) {
			return false, errors.New("hidepid blocked /proc lookup")
		},
	})
	assertUnknownAuthorityErr(t, err, "fail-closed wrapped checker error")
	if !strings.Contains(err.Error(), "hidepid blocked /proc lookup") {
		t.Fatalf("expected wrapped error to carry checker reason, got %v", err)
	}
	if !strings.Contains(err.Error(), "--app-ca") {
		t.Fatalf("expected wrapped error to mention --app-ca remedy, got %v", err)
	}
}

func TestReplayTLS_FallbackRejectsEmptyServerName(t *testing.T) {
	cert := replayTLSNewCert(t, "example.internal", 99)
	leaf, err := x509.ParseCertificate(cert.tls.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}

	t.Run("verifyPeerWithRoots rejects empty serverName even for CA-trusted cert", func(t *testing.T) {
		if err := verifyPeerWithRoots(leaf, nil, "example.internal", cert.pool); err != nil {
			t.Fatalf("precondition failed: valid serverName should verify against cert.pool, got %v", err)
		}
		if err := verifyPeerWithRoots(leaf, nil, "", cert.pool); err == nil {
			t.Fatal("empty serverName must be rejected even when leaf is signed by a trusted CA")
		}
		if err := verifyPeerWithRoots(leaf, nil, "   ", cert.pool); err == nil {
			t.Fatal("whitespace-only serverName must be rejected even when leaf is signed by a trusted CA")
		}
	})

	t.Run("handshakeReplayTLS fail-closed rejects empty serverName", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(srv.Close)

		rawConn, err := net.DialTimeout("tcp", srv.Listener.Addr().String(), 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rawConn.Close() }()

		tlsConn, err := handshakeReplayTLS(
			context.Background(),
			rawConn,
			"",
			nil,
			nil,
			func(context.Context, netip.AddrPort, netip.AddrPort) (bool, error) {
				return false, nil
			},
		)
		if tlsConn != nil {
			_ = tlsConn.Close()
		}
		if err == nil {
			t.Fatal("expected empty serverName fail-closed handshake to fail")
		}
		if !strings.Contains(err.Error(), "serverName") || !strings.Contains(err.Error(), "--app-ca") {
			t.Fatalf("expected error to report empty serverName and --app-ca hint, got %v", err)
		}
	})

	t.Run("SimulateGRPC empty authority host fails closed on unowned peer", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		tlsLn := tls.NewListener(ln, &tls.Config{
			Certificates: []tls.Certificate{cert.tls},
			NextProtos:   []string{"h2"},
		})
		t.Cleanup(func() { _ = tlsLn.Close() })
		srv := grpc.NewServer()
		go func() { _ = srv.Serve(tlsLn) }()
		t.Cleanup(srv.Stop)

		_, port, err := net.SplitHostPort(ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		tc := &models.TestCase{
			Name: "grpc-empty-authority-host",
			GrpcReq: models.GrpcReq{
				Headers: models.GrpcHeaders{
					PseudoHeaders: map[string]string{
						":scheme":    "https",
						":authority": ":" + port,
						":path":      "/svc.Echo/Ping",
					},
					OrdinaryHeaders: map[string]string{
						"content-type": "application/grpc",
					},
				},
			},
		}
		_, err = SimulateGRPC(context.Background(), tc, "set", zap.NewNop(), SimulationConfig{
			APITimeout: 5,
			ConfigHost: "127.0.0.1",
			PeerOwnerChecker: func(context.Context, netip.AddrPort, netip.AddrPort) (bool, error) {
				return false, nil
			},
		})
		if err == nil {
			t.Fatal("expected SimulateGRPC with empty :authority host and unowned peer to fail closed")
		}
		if !strings.Contains(err.Error(), "serverName") {
			t.Fatalf("expected empty serverName rejection in error, got %v", err)
		}
	})
}

func TestNewPeerVerifiedReplayTLSConfig(t *testing.T) {
	local := netip.MustParseAddrPort("127.0.0.1:41000")
	remote := netip.MustParseAddrPort("127.0.0.1:8443")

	t.Run("nil checker returns fail-closed default config", func(t *testing.T) {
		inProtos := []string{"h2"}
		cfg := newPeerVerifiedReplayTLSConfig(context.Background(), "localhost", inProtos, local, remote, true, nil)
		inProtos[0] = "mutated"

		if cfg.InsecureSkipVerify {
			t.Fatal("nil checker must keep InsecureSkipVerify=false")
		}
		if cfg.VerifyConnection != nil {
			t.Fatal("nil checker must not attach VerifyConnection")
		}
		if cfg.MinVersion != tls.VersionTLS12 {
			t.Fatalf("MinVersion = 0x%04x, want TLS 1.2 (0x%04x)", cfg.MinVersion, tls.VersionTLS12)
		}
		if cfg.ServerName != "localhost" {
			t.Fatalf("ServerName = %q, want %q", cfg.ServerName, "localhost")
		}
		if !slices.Equal(cfg.NextProtos, []string{"h2"}) {
			t.Fatalf("NextProtos = %v, want [h2]", cfg.NextProtos)
		}

		// Real handshake against a self-signed server must fail closed with
		// standard x509 verification.
		cert := replayTLSNewCert(t, "localhost", 9901)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		tlsLn := tls.NewListener(ln, &tls.Config{
			Certificates: []tls.Certificate{cert.tls},
			MinVersion:   tls.VersionTLS12,
		})
		t.Cleanup(func() { _ = tlsLn.Close() })
		go func() {
			for {
				c, acceptErr := tlsLn.Accept()
				if acceptErr != nil {
					return
				}
				go func(conn net.Conn) {
					defer func() { _ = conn.Close() }()
					if tc, ok := conn.(*tls.Conn); ok {
						_ = tc.Handshake()
					}
				}(c)
			}
		}()

		rawConn, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rawConn.Close() }()
		tlsConn := tls.Client(rawConn, cfg)
		hsErr := tlsConn.Handshake()
		if hsErr == nil {
			t.Fatal("expected nil-checker config to reject self-signed server")
		}
		var unknownAuth x509.UnknownAuthorityError
		if !errors.As(hsErr, &unknownAuth) {
			t.Fatalf("expected x509.UnknownAuthorityError, got %T: %v", hsErr, hsErr)
		}
	})

	t.Run("non-nil checker pairs InsecureSkipVerify with fail-closed VerifyConnection", func(t *testing.T) {
		deny := func(context.Context, netip.AddrPort, netip.AddrPort) (bool, error) {
			return false, nil
		}
		cfg := newPeerVerifiedReplayTLSConfig(context.Background(), "localhost", []string{"h2"}, local, remote, false, deny)
		if cfg.MinVersion != tls.VersionTLS12 {
			t.Fatalf("MinVersion = 0x%04x, want TLS 1.2", cfg.MinVersion)
		}
		if !cfg.InsecureSkipVerify {
			t.Fatal("expected InsecureSkipVerify=true so VerifyConnection runs before default root rejection")
		}
		if cfg.VerifyConnection == nil {
			t.Fatal("expected non-nil VerifyConnection paired with InsecureSkipVerify")
		}
		if err := cfg.VerifyConnection(tls.ConnectionState{}); err == nil {
			t.Fatal("expected VerifyConnection to fail closed on empty ConnectionState")
		}
	})

	t.Run("verifyReplayPeerConnection fails closed on nil checker", func(t *testing.T) {
		cert := replayTLSNewCert(t, "localhost", 9902)
		leaf, err := x509.ParseCertificate(cert.tls.Certificate[0])
		if err != nil {
			t.Fatal(err)
		}
		err = verifyReplayPeerConnection(context.Background(), tls.ConnectionState{
			Version:          tls.VersionTLS13,
			PeerCertificates: []*x509.Certificate{leaf},
		}, "localhost", local, remote, false, nil)
		if err == nil || !strings.Contains(err.Error(), "checker is nil") {
			t.Fatalf("expected nil checker error, got %v", err)
		}
	})

	t.Run("every InsecureSkipVerify in replay_tls.go is paired with VerifyConnection inside a verified constructor", func(t *testing.T) {
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, "replay_tls.go", nil, 0)
		if err != nil {
			t.Fatalf("parse replay_tls.go: %v", err)
		}
		// Matches CodeQL go/disabled-certificate-check InsecureCertificateFlag
		// function-name exclusion so the explicit-verification contract stays
		// visible to static analysis as well as human reviewers.
		verifiedFnName := regexp.MustCompile(`(?i).*(selfcert|selfsign|validat|verif|trust).*`)

		found := 0
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.CompositeLit:
					hasSkip := false
					hasVerifyConn := false
					for _, elt := range node.Elts {
						kv, ok := elt.(*ast.KeyValueExpr)
						if !ok {
							continue
						}
						key, ok := kv.Key.(*ast.Ident)
						if !ok {
							continue
						}
						if key.Name == "InsecureSkipVerify" {
							if val, ok := kv.Value.(*ast.Ident); ok && val.Name == "true" {
								hasSkip = true
							}
						}
						if key.Name == "VerifyConnection" {
							if val, ok := kv.Value.(*ast.Ident); !ok || val.Name != "nil" {
								hasVerifyConn = true
							}
						}
					}
					if hasSkip {
						found++
						if !hasVerifyConn {
							t.Errorf("replay_tls.go %s: InsecureSkipVerify: true must be paired with non-nil VerifyConnection in the same tls.Config literal", fn.Name.Name)
						}
						if !verifiedFnName.MatchString(fn.Name.Name) {
							t.Errorf("replay_tls.go %s: InsecureSkipVerify: true must live inside a dedicated *Verified* constructor (matches CodeQL go/disabled-certificate-check contract)", fn.Name.Name)
						}
					}
				case *ast.AssignStmt:
					for i, lhs := range node.Lhs {
						sel, ok := lhs.(*ast.SelectorExpr)
						if !ok || sel.Sel.Name != "InsecureSkipVerify" {
							continue
						}
						if i < len(node.Rhs) {
							if val, ok := node.Rhs[i].(*ast.Ident); ok && val.Name == "true" {
								t.Errorf("replay_tls.go %s: unexpected standalone InsecureSkipVerify = true assignment outside verified tls.Config literal", fn.Name.Name)
							}
						}
					}
				}
				return true
			})
		}
		if found != 1 {
			t.Fatalf("expected exactly 1 InsecureSkipVerify: true site in replay_tls.go, found %d", found)
		}
	})
}
