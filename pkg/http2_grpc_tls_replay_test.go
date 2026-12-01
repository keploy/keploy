package pkg

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
)

// testCert is a self-signed certificate for one name, and the pool that
// trusts it.
type testCert struct {
	tls  tls.Certificate
	pool *x509.CertPool
}

func tlsCertFor(t *testing.T, name string) testCert {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		DNSNames:              []string{name},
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
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return testCert{tls: tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool: pool}
}

// tlsGRPCServer is a gRPC server that serves TLS only, with a certificate for
// name alone, and the pool that trusts it.
func tlsGRPCServer(t *testing.T, name string, srv *streamingServer) (addr string, roots *x509.CertPool) {
	t.Helper()
	c := tlsCertFor(t, name)
	roots = c.pool
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	g := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(&tls.Config{Certificates: []tls.Certificate{c.tls}, MinVersion: tls.VersionTLS12})),
		grpc.ForceServerCodec(rawSrvCodec{}),
		grpc.UnknownServiceHandler(srv.handle),
	)
	go func() { _ = g.Serve(ln) }()
	t.Cleanup(func() { g.Stop(); _ = ln.Close() })
	return ln.Addr().String(), roots
}

// A gRPC call recorded over TLS (:scheme https) is replayed over TLS, as an
// https:// HTTP test case is: an app that serves TLS only answers it. The
// certificate is verified, by the name the call was recorded to, not the
// address the replay reached it at (here a host override), against the
// replay's TLS configuration's roots; with no roots that trust it, the call
// fails on the certificate, never with verification off.
func TestSimulateGRPC_ReplaysACallRecordedOverTLSOverTLS(t *testing.T) {
	addr, roots := tlsGRPCServer(t, "orders.test", &streamingServer{respond: [][]byte{pbMsg("pong")}})
	_, port, _ := net.SplitHostPort(addr)
	tc := func(scheme string) *models.TestCase {
		c := grpcTestCase("orders.test:"+port, []models.GrpcLengthPrefixedMessage{{}})
		if scheme != "" {
			c.GrpcReq.Headers.PseudoHeaders[":scheme"] = scheme
		}
		return c
	}
	cfg := func(tlsCfg *tls.Config) SimulationConfig {
		return SimulationConfig{APITimeout: 10, ConfigHost: "127.0.0.1", TLSConfig: tlsCfg}
	}

	resp, err := SimulateGRPC(context.Background(), tc("https"), "set", zap.NewNop(), cfg(&tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}))
	if err != nil {
		t.Fatalf("a call recorded over TLS, replayed to an app serving TLS: %v", err)
	}
	if got := resp.AllMessages(); len(got) != 1 || int(got[0].MessageLength) != len(pbMsg("pong")) {
		t.Fatalf("the app's answer did not come back over TLS: %+v", got)
	}

	_, err = SimulateGRPC(context.Background(), tc("https"), "set", zap.NewNop(), cfg(nil))
	if err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("an untrusted certificate did not fail the replay on the certificate: %v", err)
	}

	if _, err := SimulateGRPC(context.Background(), tc("http"), "set", zap.NewNop(), cfg(&tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12})); err == nil {
		t.Fatal("a call recorded in cleartext was sent over TLS: it reached an app serving TLS only")
	}
}

// A call recorded with :scheme https whose app serves cleartext (TLS ends
// before it, at a load balancer or a gateway) is replayed in cleartext: the
// app's answer to keploy's handshake is no TLS at all.
func TestSimulateGRPC_ACallRecordedHTTPSToACleartextAppGoesCleartext(t *testing.T) {
	addr := startStreamingServer(t, &streamingServer{respond: [][]byte{pbMsg("pong")}})
	tc := grpcTestCase(addr, []models.GrpcLengthPrefixedMessage{{}})
	tc.GrpcReq.Headers.PseudoHeaders[":scheme"] = "https"
	resp, err := SimulateGRPC(context.Background(), tc, "set", zap.NewNop(), SimulationConfig{APITimeout: 10})
	if err != nil {
		t.Fatalf("a call recorded with https, to an app serving cleartext: %v", err)
	}
	if got := resp.AllMessages(); len(got) != 1 || int(got[0].MessageLength) != len(pbMsg("pong")) {
		t.Fatalf("answer: %+v", got)
	}
}

// keploy's TLS handshake is bounded as the call is: an app that accepts the
// connection and then says nothing fails the call within its APITimeout.
func TestSimulateGRPC_ATLSHandshakeTheAppNeverAnswersIsBounded(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = c.Close() }) // held open, silent
		}
	}()
	tc := grpcTestCase(ln.Addr().String(), []models.GrpcLengthPrefixedMessage{{}})
	tc.GrpcReq.Headers.PseudoHeaders[":scheme"] = "https"
	start := time.Now()
	_, err = SimulateGRPC(context.Background(), tc, "set", zap.NewNop(), SimulationConfig{APITimeout: 1})
	if err == nil || time.Since(start) > 10*time.Second {
		t.Fatalf("a silent TLS app: err %v after %s; want an error within the APITimeout", err, time.Since(start))
	}
}

// An app that negotiates another protocol than HTTP/2 over TLS (an HTTPS
// server, not a gRPC one), which the replay's own TLS configuration offers
// beside h2, is said to, not read as gRPC.
func TestSimulateGRPC_AnAppThatNegotiatesNoHTTP2OverTLSIsSaid(t *testing.T) {
	cert := tlsCertFor(t, "orders.test")
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert.tls}, NextProtos: []string{"http/1.1"}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { _ = c.(*tls.Conn).Handshake(); time.Sleep(time.Second); _ = c.Close() }()
		}
	}()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	tc := grpcTestCase("orders.test:"+port, []models.GrpcLengthPrefixedMessage{{}})
	tc.GrpcReq.Headers.PseudoHeaders[":scheme"] = "https"
	_, err = SimulateGRPC(context.Background(), tc, "set", zap.NewNop(), SimulationConfig{APITimeout: 5, ConfigHost: "127.0.0.1", TLSConfig: &tls.Config{RootCAs: cert.pool, MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}}})
	if err == nil || !strings.Contains(err.Error(), "not HTTP/2") {
		t.Fatalf("an app negotiating http/1.1: %v; want it said that it is not HTTP/2", err)
	}
}

// A binary trailer is held as the wire carries it, base64, whatever its bytes
// hold: a google.rpc.Status whose message has ", " included, and two values
// of one name stay two.
func TestSimulateGRPC_HoldsABinaryTrailerAsTheWireCarriesIt(t *testing.T) {
	details := []byte{0x08, 0x03, 0x12, 0x08, 'b', 'a', 'd', ' ', 'a', ',', ' ', 'b'}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	g := grpc.NewServer(grpc.ForceServerCodec(rawSrvCodec{}), grpc.UnknownServiceHandler(func(_ interface{}, stream grpc.ServerStream) error {
		var m rawMessage
		for stream.RecvMsg(&m) == nil {
		}
		stream.SetTrailer(metadata.Pairs("x-sig-bin", string(details), "x-sig-bin", string([]byte{1})))
		return stream.SendMsg(&rawMessage{data: pbMsg("ok")})
	}))
	go func() { _ = g.Serve(ln) }()
	t.Cleanup(func() { g.Stop(); _ = ln.Close() })
	resp, err := SimulateGRPC(context.Background(), grpcTestCase(ln.Addr().String(), []models.GrpcLengthPrefixedMessage{{}}), "set", zap.NewNop(), SimulationConfig{APITimeout: 10})
	if err != nil {
		t.Fatal(err)
	}
	want := base64.RawStdEncoding.EncodeToString(details) + ", " + base64.RawStdEncoding.EncodeToString([]byte{1})
	if got := resp.Trailers.OrdinaryHeaders["x-sig-bin"]; got != want {
		t.Fatalf("x-sig-bin held as %q, want %q", got, want)
	}
}
