package replay

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

func peerOwnerSelfSignedCert(t *testing.T, cn string, serial int64) (tls.Certificate, *x509.CertPool) {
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
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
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
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool
}

func peerOwnerHTTPSServer(t *testing.T, cert tls.Certificate) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	srv.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{cert},
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

func peerOwnerGRPCServer(t *testing.T, cert tls.Certificate) (port string, portNum uint16) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(&tls.Config{
			Certificates: []tls.Certificate{cert},
			MinVersion:   tls.VersionTLS12,
		})),
		grpc.ForceServerCodec(bpRawCodec{}),
		grpc.UnknownServiceHandler(func(_ interface{}, stream grpc.ServerStream) error {
			var in []byte
			for stream.RecvMsg(&in) == nil {
			}
			out := []byte{0x0a, 0x02, 'o', 'k'}
			return stream.SendMsg(&out)
		}),
	)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { srv.Stop(); _ = ln.Close() })

	_, pStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	pUint, err := strconv.ParseUint(pStr, 10, 16)
	if err != nil {
		t.Fatal(err)
	}
	return pStr, uint16(pUint)
}

func peerOwnerHTTPTestCase(rawURL string, appPort uint16) *models.TestCase {
	return &models.TestCase{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    "peer-owner-http",
		AppPort: appPort,
		HTTPReq: models.HTTPReq{
			Method:     models.Method("GET"),
			URL:        rawURL,
			ProtoMajor: 1,
			ProtoMinor: 1,
			Header:     map[string]string{},
			Timestamp:  time.Now(),
		},
	}
}

func peerOwnerGRPCTestCase(authority string, appPort uint16) *models.TestCase {
	req := models.GrpcReq{
		Headers: models.GrpcHeaders{
			PseudoHeaders: map[string]string{
				":authority": authority,
				":path":      "/orders.Orders/Get",
				":method":    "POST",
				":scheme":    "https",
			},
			OrdinaryHeaders: map[string]string{
				"content-type": "application/grpc",
			},
		},
		Timestamp: time.Now(),
	}
	req.SetMessages([]models.GrpcLengthPrefixedMessage{{}})
	return &models.TestCase{
		Version: models.GetVersion(),
		Kind:    models.GRPC_EXPORT,
		Name:    "peer-owner-grpc",
		AppPort: appPort,
		GrpcReq: req,
	}
}

func assertPeerOwnerX509Err(t *testing.T, err error, desc string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected x509 error, got nil", desc)
	}
	var unknownAuth x509.UnknownAuthorityError
	if !errors.As(err, &unknownAuth) {
		t.Fatalf("%s: expected x509.UnknownAuthorityError, got %T: %v", desc, err, err)
	}
}

func TestHooks_SetReplayPeerOwnerChecker_HTTPAndGRPC(t *testing.T) {
	cert, _ := peerOwnerSelfSignedCert(t, "orders.test", 1)
	_, wrongPool := peerOwnerSelfSignedCert(t, "wrong.test", 2)

	httpSrv := peerOwnerHTTPSServer(t, cert)
	_, httpPortStr, err := net.SplitHostPort(httpSrv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	httpPortUint, err := strconv.ParseUint(httpPortStr, 10, 16)
	if err != nil {
		t.Fatal(err)
	}
	grpcPortStr, grpcPort := peerOwnerGRPCServer(t, cert)

	cfg := &config.Config{}
	cfg.Test.Host = "127.0.0.1"
	cfg.Test.APITimeout = 5

	hooks := newHooks(zap.NewNop(), cfg, &bpNoAgent{}, false)
	httpTC := peerOwnerHTTPTestCase("https://orders.test:"+httpPortStr+"/ping", uint16(httpPortUint))
	grpcTC := peerOwnerGRPCTestCase("orders.test:"+grpcPortStr, grpcPort)

	// Without peer owner checker or explicit TLSConfig, both fail closed.
	_, err = hooks.SimulateRequest(context.Background(), httpTC, "test-set-0")
	assertPeerOwnerX509Err(t, err, "http without checker")
	_, err = hooks.SimulateRequest(context.Background(), grpcTC, "test-set-0")
	assertPeerOwnerX509Err(t, err, "grpc without checker")

	// With peer owner checker installed, both HTTP and gRPC succeed automatically.
	var checkerCalls atomic.Int32
	hooks.SetReplayPeerOwnerChecker(func(_ context.Context, local, remote netip.AddrPort) (bool, error) {
		if !local.IsValid() || local.Port() == 0 || !remote.IsValid() || remote.Port() == 0 {
			return false, nil
		}
		checkerCalls.Add(1)
		return true, nil
	})

	httpResp, err := hooks.SimulateRequest(context.Background(), httpTC, "test-set-0")
	if err != nil {
		t.Fatalf("http with peer owner checker failed: %v", err)
	}
	if r, ok := httpResp.(*models.HTTPResp); !ok || r.StatusCode != http.StatusOK || r.Body != "ok" {
		t.Fatalf("unexpected http response: %+v", httpResp)
	}

	grpcResp, err := hooks.SimulateRequest(context.Background(), grpcTC, "test-set-0")
	if err != nil {
		t.Fatalf("grpc with peer owner checker failed: %v", err)
	}
	if r, ok := grpcResp.(*models.GrpcResp); !ok || len(r.AllMessages()) != 1 {
		t.Fatalf("unexpected grpc response: %+v", grpcResp)
	}
	if checkerCalls.Load() < 4 {
		t.Fatalf("expected checker to run for both HTTP and gRPC handshakes, got %d calls", checkerCalls.Load())
	}

	// Explicit ReplayTLSConfig overrides automatic peer-ownership trust (no fallback).
	checkerCalls.Store(0)
	hooks.SetReplayTLSConfig(&tls.Config{RootCAs: wrongPool, MinVersion: tls.VersionTLS12})
	_, err = hooks.SimulateRequest(context.Background(), httpTC, "test-set-0")
	assertPeerOwnerX509Err(t, err, "http with explicit wrong CA")
	_, err = hooks.SimulateRequest(context.Background(), grpcTC, "test-set-0")
	assertPeerOwnerX509Err(t, err, "grpc with explicit wrong CA")
	if got := checkerCalls.Load(); got != 0 {
		t.Fatalf("expected peer owner checker to be skipped when explicit TLSConfig is set, got %d calls", got)
	}
}

func TestHooks_BasePathWithoutAgentDisablesPeerOwnerChecker(t *testing.T) {
	cert, _ := peerOwnerSelfSignedCert(t, "remote.test", 3)
	httpSrv := peerOwnerHTTPSServer(t, cert)
	grpcPortStr, grpcPort := peerOwnerGRPCServer(t, cert)

	cfg := &config.Config{}
	cfg.Test.BasePath = httpSrv.URL
	cfg.Test.APITimeout = 5

	hooks := newHooks(zap.NewNop(), cfg, &bpNoAgent{}, true)
	if hooks.appAt == nil {
		t.Fatal("expected h.appAt to be set for noAgent run with https --base-path")
	}

	var checkerCalls atomic.Int32
	hooks.SetReplayPeerOwnerChecker(func(context.Context, netip.AddrPort, netip.AddrPort) (bool, error) {
		checkerCalls.Add(1)
		return true, nil
	})

	httpTC := peerOwnerHTTPTestCase(httpSrv.URL+"/ping", 0)
	_, err := hooks.SimulateRequest(context.Background(), httpTC, "test-set-0")
	assertPeerOwnerX509Err(t, err, "base-path noAgent http")

	grpcTC := peerOwnerGRPCTestCase("127.0.0.1:"+grpcPortStr, grpcPort)
	_, err = hooks.SimulateRequest(context.Background(), grpcTC, "test-set-0")
	assertPeerOwnerX509Err(t, err, "base-path noAgent grpc")

	if got := checkerCalls.Load(); got != 0 {
		t.Fatalf("expected PeerOwnerChecker NOT to be invoked when h.appAt != nil (--base-path without agent), got %d calls", got)
	}
}

func TestHooks_PathPrefixBasePathWithoutAgentDisablesPeerOwnerChecker(t *testing.T) {
	cert, _ := peerOwnerSelfSignedCert(t, "prefix-remote.test", 4)
	httpSrv := peerOwnerHTTPSServer(t, cert)
	_, httpPortStr, err := net.SplitHostPort(httpSrv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	httpPortUint, err := strconv.ParseUint(httpPortStr, 10, 16)
	if err != nil {
		t.Fatal(err)
	}
	grpcPortStr, grpcPort := peerOwnerGRPCServer(t, cert)

	cfg := &config.Config{}
	cfg.Test.Host = "127.0.0.1"
	cfg.Test.BasePath = "/api"
	cfg.Test.APITimeout = 5

	hooks := newHooks(zap.NewNop(), cfg, &bpNoAgent{}, true)
	if hooks.appAt != nil {
		t.Fatalf("expected h.appAt == nil for path-prefix-only --base-path, got %v", hooks.appAt)
	}
	if !hooks.noAgent {
		t.Fatal("expected h.noAgent == true for noAgent run with path-prefix --base-path")
	}

	var checkerCalls atomic.Int32
	hooks.SetReplayPeerOwnerChecker(func(context.Context, netip.AddrPort, netip.AddrPort) (bool, error) {
		checkerCalls.Add(1)
		return true, nil
	})
	if hooks.effectivePeerOwnerChecker() != nil {
		t.Fatal("expected effectivePeerOwnerChecker() to be nil for noAgent path-prefix --base-path")
	}

	httpTC := peerOwnerHTTPTestCase("https://prefix-remote.test:"+httpPortStr+"/ping", uint16(httpPortUint))
	_, err = hooks.SimulateRequest(context.Background(), httpTC, "test-set-0")
	assertPeerOwnerX509Err(t, err, "path-prefix base-path noAgent http")

	grpcTC := peerOwnerGRPCTestCase("prefix-remote.test:"+grpcPortStr, grpcPort)
	_, err = hooks.SimulateRequest(context.Background(), grpcTC, "test-set-0")
	assertPeerOwnerX509Err(t, err, "path-prefix base-path noAgent grpc")

	if got := checkerCalls.Load(); got != 0 {
		t.Fatalf("expected PeerOwnerChecker NOT to be invoked when h.noAgent == true with path-prefix --base-path, got %d calls", got)
	}
}
