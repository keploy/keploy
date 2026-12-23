package replay

import (
	"bufio"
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
	"net/http"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// An app that serves HTTPS and gRPC on one TLS port: once an HTTPS test of the
// run has completed a handshake there, a gRPC test to the same address is
// never replayed in cleartext.
func TestHooksAnHTTPSTestsHandshakeCountsForGRPC(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "orders.test"}, DNSNames: []string{"orders.test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)

	ip := nonLoopbackIPv4ForHooks(t)
	sink, cleartextAuth := startHooksCleartextGRPCSink(t)
	port := startHooksDualPeer(t, ip, sink, func(c net.Conn, first byte, n int32) {
		defer func() { _ = c.Close() }()
		if n > 1 {
			_, _ = io.WriteString(c, "HTTP/1.1 400 Bad Request\r\n\r\n")
			_ = c.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
			_, _ = io.Copy(io.Discard, c)
			return
		}
		srv := tls.Server(&hooksPrefixedConn{Conn: c, prefix: []byte{first}}, &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}})
		if _, err := http.ReadRequest(bufio.NewReader(srv)); err == nil {
			_, _ = io.WriteString(srv, "HTTP/1.1 200 OK\r\nContent-Length: 4\r\nConnection: close\r\n\r\npong")
		}
		_ = srv.Close()
	})

	cfg := &config.Config{}
	cfg.Test.Host = ip
	cfg.Test.APITimeout = 5
	hooks := NewHooks(zap.NewNop(), cfg, &bpNoAgent{}).(*Hooks)
	hooks.SetReplayTLSConfig(&tls.Config{RootCAs: pool, ServerName: "orders.test"})
	hooks.SetCleartextGRPCFallbackHost(ip)

	grpcCase := hooksHTTPSCase(port)
	resp, err := hooks.SimulateRequest(context.Background(), &models.TestCase{
		Version: models.GetVersion(), Kind: models.HTTP, Name: "test-https", AppPort: grpcCase.AppPort,
		HTTPReq: models.HTTPReq{Method: "GET", ProtoMajor: 1, ProtoMinor: 1, URL: "https://orders.test:" + port + "/ping", Header: map[string]string{"Host": "orders.test"}},
	}, "test-set-0")
	if got, ok := resp.(*models.HTTPResp); err != nil || !ok || got.StatusCode != http.StatusOK {
		t.Fatalf("the HTTPS test was not answered over TLS: %+v, %v", resp, err)
	}
	if _, err := hooks.SimulateRequest(context.Background(), grpcCase, "test-set-0"); err == nil || cleartextAuth() != "" {
		t.Fatalf("after a verified handshake the gRPC test was sent in cleartext (err=%v)", err)
	}
}
