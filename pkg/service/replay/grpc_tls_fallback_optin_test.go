package replay

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"math/big"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

func nonLoopbackIPv4ForHooks(t *testing.T) string {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range addrs {
		if ipNet, ok := a.(*net.IPNet); ok && ipNet.IP.To4() != nil && !ipNet.IP.IsLoopback() && !ipNet.IP.IsLinkLocalUnicast() && !ipNet.IP.IsLinkLocalMulticast() {
			return ipNet.IP.String()
		}
	}
	t.Skip("no non-loopback IPv4 interface available")
	return ""
}

type hooksPrefixedConn struct {
	net.Conn
	prefix []byte
}

func (p *hooksPrefixedConn) Read(b []byte) (int, error) {
	if len(p.prefix) > 0 {
		n := copy(b, p.prefix)
		p.prefix = p.prefix[n:]
		return n, nil
	}
	return p.Conn.Read(b)
}

func startHooksCleartextGRPCSink(t *testing.T) (string, func() string) {
	t.Helper()
	var mu sync.Mutex
	var auth string
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(
		grpc.ForceServerCodec(bpRawCodec{}),
		grpc.UnknownServiceHandler(func(_ interface{}, stream grpc.ServerStream) error {
			md, _ := metadata.FromIncomingContext(stream.Context())
			var in []byte
			for stream.RecvMsg(&in) == nil {
			}
			mu.Lock()
			auth = strings.Join(md.Get("authorization"), ",")
			mu.Unlock()
			out := []byte{0x0a, 0x02, 'o', 'k'}
			return stream.SendMsg(&out)
		}),
	)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { srv.Stop(); _ = ln.Close() })
	return ln.Addr().String(), func() string {
		mu.Lock()
		defer mu.Unlock()
		return auth
	}
}

func startHooksDualPeer(t *testing.T, ip, sinkAddr string, onHello func(c net.Conn, first byte, n int32)) string {
	t.Helper()
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var hellos atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				var first [1]byte
				if _, err := io.ReadFull(c, first[:]); err != nil {
					_ = c.Close()
					return
				}
				if first[0] == 0x16 {
					onHello(c, first[0], hellos.Add(1))
					return
				}
				up, err := net.Dial("tcp", sinkAddr)
				if err != nil {
					_ = c.Close()
					return
				}
				defer func() { _ = up.Close(); _ = c.Close() }()
				_, _ = up.Write(first[:])
				done := make(chan struct{}, 2)
				go func() { _, _ = io.Copy(up, c); done <- struct{}{} }()
				go func() { _, _ = io.Copy(c, up); done <- struct{}{} }()
				<-done
			}(c)
		}
	}()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	return port
}

func hooksHTTPSCase(port string) *models.TestCase {
	p, _ := strconv.Atoi(port)
	req := models.GrpcReq{Headers: models.GrpcHeaders{
		PseudoHeaders: map[string]string{
			":authority": "orders.test:" + port,
			":path":      "/orders.Orders/Get",
			":method":    "POST",
			":scheme":    "https",
		},
		OrdinaryHeaders: map[string]string{
			"content-type":  "application/grpc",
			"authorization": "Bearer hooks-secret-token",
		},
	}}
	req.SetMessages([]models.GrpcLengthPrefixedMessage{{}})
	return &models.TestCase{
		Version: models.GetVersion(),
		Kind:    models.GRPC_EXPORT,
		Name:    "test-1",
		AppPort: uint16(p),
		GrpcReq: req,
	}
}

func TestHooksCleartextGRPCFallbackHostAndVerifiedLatch(t *testing.T) {
	ip := nonLoopbackIPv4ForHooks(t)

	t.Run("default-off-then-named-host-optin", func(t *testing.T) {
		sinkAddr, gotAuth := startHooksCleartextGRPCSink(t)
		port := startHooksDualPeer(t, ip, sinkAddr, func(c net.Conn, _ byte, _ int32) {
			_, _ = c.Write([]byte("HTTP/1.1 400 Bad Request\r\n\r\n"))
			_ = c.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
			_, _ = io.Copy(io.Discard, c)
			_ = c.Close()
		})
		cfg := &config.Config{}
		cfg.Test.Host = ip
		cfg.Test.APITimeout = 5
		hooks := NewHooks(zap.NewNop(), cfg, &bpNoAgent{}).(*Hooks)

		if _, err := hooks.SimulateRequest(context.Background(), hooksHTTPSCase(port), "test-set-0"); err == nil || !strings.Contains(err.Error(), "TLS handshake with the app") {
			t.Fatalf("default hooks should refuse non-loopback non-TLS fallback, got: %v", err)
		} else if wantHint := "the server did not answer with TLS; to replay this gRPC test over plain HTTP/2 use --base-path http://" + net.JoinHostPort(ip, port); !strings.Contains(err.Error(), wantHint) {
			t.Fatalf("default hooks refusal missing actionable hint %q, got: %v", wantHint, err)
		}
		if got := gotAuth(); got != "" {
			t.Fatalf("default hooks leaked auth in cleartext: %q", got)
		}

		hooks.SetCleartextGRPCFallbackHost(ip)
		resp, err := hooks.SimulateRequest(context.Background(), hooksHTTPSCase(port), "test-set-0")
		if err != nil {
			t.Fatalf("hooks with matching fallback host should succeed, got: %v", err)
		}
		if g, ok := resp.(*models.GrpcResp); !ok || len(g.AllMessages()) != 1 {
			t.Fatalf("unexpected response: %+v", resp)
		}
		if got := gotAuth(); got != "Bearer hooks-secret-token" {
			t.Fatalf("opted-in hooks call did not reach server: auth=%q", got)
		}
	})

	t.Run("basePath-host-cannot-ride-another-optin-host", func(t *testing.T) {
		sinkAddr, gotAuth := startHooksCleartextGRPCSink(t)
		port := startHooksDualPeer(t, ip, sinkAddr, func(c net.Conn, _ byte, _ int32) {
			_, _ = c.Write([]byte("HTTP/1.1 400 Bad Request\r\n\r\n"))
			_ = c.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
			_, _ = io.Copy(io.Discard, c)
			_ = c.Close()
		})
		cfg := &config.Config{}
		cfg.Test.Host = "172.31.253.2"
		cfg.Test.BasePath = "https://" + ip + ":" + port
		cfg.Test.APITimeout = 5
		hooks := NewHooks(zap.NewNop(), cfg, &bpNoAgent{}).(*Hooks)
		hooks.SetCleartextGRPCFallbackHost("172.31.253.2")

		if _, err := hooks.SimulateRequest(context.Background(), hooksHTTPSCase(port), "test-set-0"); err == nil || !strings.Contains(err.Error(), "TLS handshake with the app") {
			t.Fatalf("basePath host must not inherit another host's opt-in, got: %v", err)
		}
		if got := gotAuth(); got != "" {
			t.Fatalf("basePath host leaked auth in cleartext: %q", got)
		}
	})

	t.Run("per-run-verified-address-latch-blocks-later-downgrade", func(t *testing.T) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber:          big.NewInt(1),
			Subject:               pkix.Name{CommonName: "orders.test"},
			DNSNames:              []string{"orders.test"},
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
		cert, _ := x509.ParseCertificate(der)
		pool := x509.NewCertPool()
		pool.AddCert(cert)

		tlsSinkAddr, tlsAuth := startHooksCleartextGRPCSink(t)
		clearSinkAddr, clearAuth := startHooksCleartextGRPCSink(t)
		port := startHooksDualPeer(t, ip, clearSinkAddr, func(c net.Conn, first byte, n int32) {
			if n > 1 {
				_, _ = c.Write([]byte("HTTP/1.1 400 Bad Request\r\n\r\n"))
				_ = c.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
				_, _ = io.Copy(io.Discard, c)
				_ = c.Close()
				return
			}
			tlsSrv := tls.Server(&hooksPrefixedConn{Conn: c, prefix: []byte{first}}, &tls.Config{
				Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
				NextProtos:   []string{"h2"},
				MinVersion:   tls.VersionTLS12,
			})
			up, err := net.Dial("tcp", tlsSinkAddr)
			if err != nil {
				_ = tlsSrv.Close()
				return
			}
			defer func() { _ = up.Close(); _ = tlsSrv.Close() }()
			done := make(chan struct{}, 2)
			go func() { _, _ = io.Copy(up, tlsSrv); done <- struct{}{} }()
			go func() { _, _ = io.Copy(tlsSrv, up); done <- struct{}{} }()
			<-done
		})

		cfg := &config.Config{}
		cfg.Test.Host = ip
		cfg.Test.APITimeout = 5
		hooks := NewHooks(zap.NewNop(), cfg, &bpNoAgent{}).(*Hooks)
		hooks.SetReplayTLSConfig(&tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12})
		hooks.SetCleartextGRPCFallbackHost(ip)

		if _, err := hooks.SimulateRequest(context.Background(), hooksHTTPSCase(port), "test-set-0"); err != nil {
			t.Fatalf("first call over verified TLS failed: %v", err)
		}
		if got := tlsAuth(); got != "Bearer hooks-secret-token" {
			t.Fatalf("first call did not reach TLS sink: auth=%q", got)
		}
		if _, err := hooks.SimulateRequest(context.Background(), hooksHTTPSCase(port), "test-set-0"); err == nil || !strings.Contains(err.Error(), "TLS handshake with the app") {
			t.Fatalf("second call after verified TLS must refuse cleartext fallback, got: %v", err)
		}
		if got := clearAuth(); got != "" {
			t.Fatalf("second call leaked auth in cleartext after TLS succeeded: %q", got)
		}
	})
}

func TestHooksBasePathHTTPExactHostPortOptIn(t *testing.T) {
	ip := nonLoopbackIPv4ForHooks(t)

	nonTLSHandler := func(c net.Conn, _ byte, _ int32) {
		_, _ = c.Write([]byte("HTTP/1.1 400 Bad Request\r\n\r\n"))
		_ = c.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		_, _ = io.Copy(io.Discard, c)
		_ = c.Close()
	}

	t.Run("http-base-path-exact-host-and-port-succeeds", func(t *testing.T) {
		sinkAddr, gotAuth := startHooksCleartextGRPCSink(t)
		port := startHooksDualPeer(t, ip, sinkAddr, nonTLSHandler)
		cfg := &config.Config{}
		cfg.Test.BasePath = "http://" + net.JoinHostPort(ip, port)
		cfg.Test.APITimeout = 5
		hooks := NewHooks(zap.NewNop(), cfg, &bpNoAgent{}).(*Hooks)

		resp, err := hooks.SimulateRequest(context.Background(), hooksHTTPSCase(port), "test-set-0")
		if err != nil {
			t.Fatalf("--base-path http://%s:%s should opt in exact host:port, got: %v", ip, port, err)
		}
		if g, ok := resp.(*models.GrpcResp); !ok || len(g.AllMessages()) != 1 {
			t.Fatalf("unexpected response: %+v", resp)
		}
		if got := gotAuth(); got != "Bearer hooks-secret-token" {
			t.Fatalf("cleartext call did not reach server: auth=%q", got)
		}
	})

	t.Run("http-base-path-different-port-refuses", func(t *testing.T) {
		sinkAddr, gotAuth := startHooksCleartextGRPCSink(t)
		port := startHooksDualPeer(t, ip, sinkAddr, nonTLSHandler)
		otherPort := "50051"
		if port == otherPort {
			otherPort = "50052"
		}
		cfg := &config.Config{}
		cfg.Test.BasePath = "http://" + net.JoinHostPort(ip, otherPort)
		cfg.Test.APITimeout = 5
		hooks := NewHooks(zap.NewNop(), cfg, &bpNoAgent{}).(*Hooks)

		wantHint := "the server did not answer with TLS; to replay this gRPC test over plain HTTP/2 use --base-path http://" + net.JoinHostPort(ip, port)
		if _, err := hooks.SimulateRequest(context.Background(), hooksHTTPSCase(port), "test-set-0"); err == nil || !strings.Contains(err.Error(), wantHint) {
			t.Fatalf("different port in --base-path must refuse with %q, got: %v", wantHint, err)
		}
		if got := gotAuth(); got != "" {
			t.Fatalf("different port in --base-path leaked auth in cleartext: %q", got)
		}
	})

	t.Run("http-base-path-default-port-80-does-not-opt-in-other-ports", func(t *testing.T) {
		sinkAddr, gotAuth := startHooksCleartextGRPCSink(t)
		port := startHooksDualPeer(t, ip, sinkAddr, nonTLSHandler)
		cfg := &config.Config{}
		cfg.Test.BasePath = "http://" + ip
		cfg.Test.APITimeout = 5
		hooks := NewHooks(zap.NewNop(), cfg, &bpNoAgent{}).(*Hooks)

		wantHint := "the server did not answer with TLS; to replay this gRPC test over plain HTTP/2 use --base-path http://" + net.JoinHostPort(ip, port)
		if _, err := hooks.SimulateRequest(context.Background(), hooksHTTPSCase(port), "test-set-0"); err == nil || !strings.Contains(err.Error(), wantHint) {
			t.Fatalf("--base-path http://host (port 80) must refuse other ports with %q, got: %v", wantHint, err)
		}
		if got := gotAuth(); got != "" {
			t.Fatalf("--base-path http://host leaked auth on another port: %q", got)
		}
	})

	t.Run("https-base-path-refuses-cleartext", func(t *testing.T) {
		sinkAddr, gotAuth := startHooksCleartextGRPCSink(t)
		port := startHooksDualPeer(t, ip, sinkAddr, nonTLSHandler)
		cfg := &config.Config{}
		cfg.Test.BasePath = "https://" + net.JoinHostPort(ip, port)
		cfg.Test.APITimeout = 5
		hooks := NewHooks(zap.NewNop(), cfg, &bpNoAgent{}).(*Hooks)

		wantHint := "the server did not answer with TLS; to replay this gRPC test over plain HTTP/2 use --base-path http://" + net.JoinHostPort(ip, port)
		if _, err := hooks.SimulateRequest(context.Background(), hooksHTTPSCase(port), "test-set-0"); err == nil || !strings.Contains(err.Error(), wantHint) {
			t.Fatalf("--base-path https:// must refuse cleartext with %q, got: %v", wantHint, err)
		}
		if got := gotAuth(); got != "" {
			t.Fatalf("--base-path https:// leaked auth in cleartext: %q", got)
		}
	})

	t.Run("http-base-path-replaceWith-destination-cannot-ride-optin", func(t *testing.T) {
		sinkAddr, gotAuth := startHooksCleartextGRPCSink(t)
		port := startHooksDualPeer(t, ip, sinkAddr, nonTLSHandler)
		cfg := &config.Config{}
		cfg.Test.BasePath = "http://" + net.JoinHostPort("172.31.253.2", port)
		cfg.Test.ReplaceWith.Global.URL = map[string]string{"orders.test": ip}
		cfg.Test.APITimeout = 5
		hooks := NewHooks(zap.NewNop(), cfg, &bpNoAgent{}).(*Hooks)

		wantHint := "the server did not answer with TLS; to replay this gRPC test over plain HTTP/2 use --base-path http://" + net.JoinHostPort(ip, port)
		if _, err := hooks.SimulateRequest(context.Background(), hooksHTTPSCase(port), "test-set-0"); err == nil || !strings.Contains(err.Error(), wantHint) {
			t.Fatalf("replaceWith destination must not ride --base-path opt-in, want %q, got: %v", wantHint, err)
		}
		if got := gotAuth(); got != "" {
			t.Fatalf("replaceWith destination leaked auth in cleartext: %q", got)
		}
	})

	t.Run("http-base-path-still-honors-verified-tls-latch", func(t *testing.T) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber:          big.NewInt(1),
			Subject:               pkix.Name{CommonName: "orders.test"},
			DNSNames:              []string{"orders.test"},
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
		cert, _ := x509.ParseCertificate(der)
		pool := x509.NewCertPool()
		pool.AddCert(cert)

		tlsSinkAddr, tlsAuth := startHooksCleartextGRPCSink(t)
		clearSinkAddr, clearAuth := startHooksCleartextGRPCSink(t)
		port := startHooksDualPeer(t, ip, clearSinkAddr, func(c net.Conn, first byte, n int32) {
			if n > 1 {
				nonTLSHandler(c, first, n)
				return
			}
			tlsSrv := tls.Server(&hooksPrefixedConn{Conn: c, prefix: []byte{first}}, &tls.Config{
				Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
				NextProtos:   []string{"h2"},
				MinVersion:   tls.VersionTLS12,
			})
			up, err := net.Dial("tcp", tlsSinkAddr)
			if err != nil {
				_ = tlsSrv.Close()
				return
			}
			defer func() { _ = up.Close(); _ = tlsSrv.Close() }()
			done := make(chan struct{}, 2)
			go func() { _, _ = io.Copy(up, tlsSrv); done <- struct{}{} }()
			go func() { _, _ = io.Copy(tlsSrv, up); done <- struct{}{} }()
			<-done
		})

		cfg := &config.Config{}
		cfg.Test.BasePath = "http://" + net.JoinHostPort(ip, port)
		cfg.Test.APITimeout = 5
		hooks := NewHooks(zap.NewNop(), cfg, &bpNoAgent{}).(*Hooks)
		hooks.SetReplayTLSConfig(&tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12})

		if _, err := hooks.SimulateRequest(context.Background(), hooksHTTPSCase(port), "test-set-0"); err != nil {
			t.Fatalf("first call over verified TLS failed: %v", err)
		}
		if got := tlsAuth(); got != "Bearer hooks-secret-token" {
			t.Fatalf("first call did not reach TLS sink: auth=%q", got)
		}
		if _, err := hooks.SimulateRequest(context.Background(), hooksHTTPSCase(port), "test-set-0"); err == nil || !strings.Contains(err.Error(), "TLS handshake with the app") {
			t.Fatalf("second call after verified TLS must refuse cleartext even with --base-path http://, got: %v", err)
		}
		if got := clearAuth(); got != "" {
			t.Fatalf("--base-path http:// bypassed verified-TLS latch: auth=%q", got)
		}
	})
}
