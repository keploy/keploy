package pkg

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"io"
	"math/big"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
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

// A cleartext HTTP/2 (gRPC) app that closes or resets the TCP connection on a
// TLS ClientHello without sending bytes the client can read as a
// tls.RecordHeaderError (Windows Winsock discarding queued SETTINGS on RST, or
// an h2c server rejecting a bad preface before writing SETTINGS) still replays
// in cleartext after the HTTP/2 preface probe confirms it speaks h2c.
func TestSimulateGRPC_ACallRecordedHTTPSToACleartextAppThatResetsOrClosesClientHelloGoesCleartext(t *testing.T) {
	for _, mode := range []string{"reset", "eof"} {
		t.Run(mode, func(t *testing.T) {
			backend := startStreamingServer(t, &streamingServer{respond: [][]byte{pbMsg("pong")}})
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
					go func(cli net.Conn) {
						var first [1]byte
						if _, err := io.ReadFull(cli, first[:]); err != nil {
							_ = cli.Close()
							return
						}
						if first[0] == 0x16 { // TLS ClientHello
							if mode == "reset" {
								if tc, ok := cli.(*net.TCPConn); ok {
									_ = tc.SetLinger(0)
								}
								_ = cli.Close()
								return
							}
							// Drain ClientHello so closing sends a clean FIN (io.EOF),
							// never a RST from unread kernel receive bytes.
							_ = cli.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
							buf := make([]byte, 4096)
							for {
								n, rerr := cli.Read(buf)
								if n == 0 || rerr != nil {
									break
								}
								_ = cli.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
							}
							_ = cli.Close()
							return
						}
						up, err := net.Dial("tcp", backend)
						if err != nil {
							_ = cli.Close()
							return
						}
						defer func() { _ = up.Close(); _ = cli.Close() }()
						if _, err := up.Write(first[:]); err != nil {
							return
						}
						done := make(chan struct{}, 2)
						go func() { _, _ = io.Copy(up, cli); done <- struct{}{} }()
						go func() { _, _ = io.Copy(cli, up); done <- struct{}{} }()
						<-done
					}(c)
				}
			}()

			tc := grpcTestCase(ln.Addr().String(), []models.GrpcLengthPrefixedMessage{{}})
			tc.GrpcReq.Headers.PseudoHeaders[":scheme"] = "https"
			resp, err := SimulateGRPC(context.Background(), tc, "set", zap.NewNop(), SimulationConfig{APITimeout: 10})
			if err != nil {
				t.Fatalf("mode %s: a call recorded with https to a cleartext app: %v", mode, err)
			}
			if got := resp.AllMessages(); len(got) != 1 || int(got[0].MessageLength) != len(pbMsg("pong")) {
				t.Fatalf("mode %s: answer: %+v", mode, got)
			}
		})
	}
}

// SimulateGRPC fails closed with the TLS handshake error — never downgrading
// to cleartext or leaking recorded request headers — when a peer drops the TLS
// handshake with RST/EOF and does not speak cleartext HTTP/2, or after the
// peer already began a TLS record, or on a TLS alert.
func TestSimulateGRPC_FailsClosedWhenNonHTTP2PeerResetsOrClosesTLSHandshake(t *testing.T) {
	const canarySecret = "super-secret-bearer-token-never-in-cleartext"

	for _, mode := range []string{"reset-not-http2", "eof-not-http2"} {
		t.Run(mode, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = ln.Close() })

			var mu sync.Mutex
			var seen []byte
			go func() {
				for {
					c, err := ln.Accept()
					if err != nil {
						return
					}
					go func(cli net.Conn) {
						_ = cli.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
						buf := make([]byte, 4096)
						n, _ := cli.Read(buf)
						if n > 0 {
							mu.Lock()
							seen = append(seen, buf[:n]...)
							mu.Unlock()
						}
						if mode == "reset-not-http2" {
							if tc, ok := cli.(*net.TCPConn); ok {
								_ = tc.SetLinger(0)
							}
						}
						_ = cli.Close()
					}(c)
				}
			}()

			tc := grpcTestCase(ln.Addr().String(), []models.GrpcLengthPrefixedMessage{{}})
			tc.GrpcReq.Headers.PseudoHeaders[":scheme"] = "https"
			tc.GrpcReq.Headers.OrdinaryHeaders["authorization"] = canarySecret
			_, err = SimulateGRPC(context.Background(), tc, "set", zap.NewNop(), SimulationConfig{APITimeout: 5})
			if err == nil || !strings.Contains(err.Error(), "TLS handshake with the app for a call recorded over TLS") {
				t.Fatalf("mode %s: got %v; want TLS handshake error", mode, err)
			}
			mu.Lock()
			leaked := bytes.Contains(seen, []byte(canarySecret))
			mu.Unlock()
			if leaked {
				t.Fatalf("mode %s: recorded request secret was sent in cleartext to a non-h2c peer", mode)
			}
		})
	}

	t.Run("tls-record-then-close", func(t *testing.T) {
		backend := startStreamingServer(t, &streamingServer{respond: [][]byte{pbMsg("pong")}})
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })

		var accepts atomic.Int32
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				n := accepts.Add(1)
				go func(cli net.Conn, idx int32) {
					if idx == 1 {
						// Read ClientHello, write a truncated TLS handshake record
						// (0x16 0x03 ...) and close cleanly so crypto/tls gets
						// io.ErrUnexpectedEOF after tlsPeekConn has seen a TLS
						// record header on every OS (no Write/RST race).
						buf := make([]byte, 4096)
						_, _ = cli.Read(buf)
						_, _ = cli.Write([]byte{0x16, 0x03, 0x03, 0x00, 0x20, 0x02, 0x00})
						_ = cli.Close()
						return
					}
					// Even if a second connection would speak cleartext HTTP/2,
					// SimulateGRPC must never dial it once the first spoke TLS.
					up, err := net.Dial("tcp", backend)
					if err != nil {
						_ = cli.Close()
						return
					}
					defer func() { _ = up.Close(); _ = cli.Close() }()
					done := make(chan struct{}, 2)
					go func() { _, _ = io.Copy(up, cli); done <- struct{}{} }()
					go func() { _, _ = io.Copy(cli, up); done <- struct{}{} }()
					<-done
				}(c, n)
			}
		}()

		tc := grpcTestCase(ln.Addr().String(), []models.GrpcLengthPrefixedMessage{{}})
		tc.GrpcReq.Headers.PseudoHeaders[":scheme"] = "https"
		_, err = SimulateGRPC(context.Background(), tc, "set", zap.NewNop(), SimulationConfig{APITimeout: 5})
		if err == nil || !strings.Contains(err.Error(), "TLS handshake with the app for a call recorded over TLS") {
			t.Fatalf("got %v; want TLS handshake error", err)
		}
		if got := accepts.Load(); got != 1 {
			t.Fatalf("accepted %d connections; want 1 (must not probe cleartext after peer sent a TLS record)", got)
		}
	})

	t.Run("tls-alert", func(t *testing.T) {
		cert := tlsCertFor(t, "orders.test")
		rawLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rawLn.Close() })
		var accepts atomic.Int32
		go func() {
			for {
				raw, err := rawLn.Accept()
				if err != nil {
					return
				}
				accepts.Add(1)
				go func(c net.Conn) {
					defer func() { _ = c.Close() }()
					tc := tls.Server(c, &tls.Config{
						Certificates: []tls.Certificate{cert.tls},
						MinVersion:   tls.VersionTLS13,
					})
					_ = tc.Handshake()
				}(raw)
			}
		}()
		_, port, _ := net.SplitHostPort(rawLn.Addr().String())
		tc := grpcTestCase("orders.test:"+port, []models.GrpcLengthPrefixedMessage{{}})
		tc.GrpcReq.Headers.PseudoHeaders[":scheme"] = "https"
		_, err = SimulateGRPC(context.Background(), tc, "set", zap.NewNop(), SimulationConfig{
			APITimeout: 5,
			ConfigHost: "127.0.0.1",
			TLSConfig:  &tls.Config{RootCAs: cert.pool, MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12},
		})
		if err == nil || !strings.Contains(err.Error(), "TLS handshake with the app for a call recorded over TLS") {
			t.Fatalf("got %v; want TLS handshake error on alert", err)
		}
		if got := accepts.Load(); got != 1 {
			t.Fatalf("accepted %d connections; want 1 (TLS alert must not probe cleartext)", got)
		}
	})

	t.Run("local-tls-config-error", func(t *testing.T) {
		// Even against a real cleartext HTTP/2 server, a non-drop TLS error
		// (here an invalid client TLSConfig that fails before any read) must
		// fail closed and never fall back to cleartext.
		addr := startStreamingServer(t, &streamingServer{respond: [][]byte{pbMsg("pong")}})
		tc := grpcTestCase(addr, []models.GrpcLengthPrefixedMessage{{}})
		tc.GrpcReq.Headers.PseudoHeaders[":scheme"] = "https"
		_, err := SimulateGRPC(context.Background(), tc, "set", zap.NewNop(), SimulationConfig{
			APITimeout: 5,
			TLSConfig:  &tls.Config{MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS12},
		})
		if err == nil || !strings.Contains(err.Error(), "TLS handshake with the app for a call recorded over TLS") {
			t.Fatalf("got %v; want TLS handshake error on invalid client TLSConfig", err)
		}
	})
}

func TestIsHTTP2ServerPrefaceHeader(t *testing.T) {
	cases := []struct {
		name string
		hdr  [9]byte
		want bool
	}{
		{"empty-settings", [9]byte{0, 0, 0, 0x04, 0x00, 0, 0, 0, 0}, true},
		{"one-setting", [9]byte{0, 0, 6, 0x04, 0x00, 0, 0, 0, 0}, true},
		{"reserved-stream-bit-ignored", [9]byte{0, 0, 12, 0x04, 0x00, 0x80, 0, 0, 0}, true},
		{"ack-flag-set", [9]byte{0, 0, 0, 0x04, 0x01, 0, 0, 0, 0}, false},
		{"wrong-frame-type-data", [9]byte{0, 0, 0, 0x00, 0x00, 0, 0, 0, 0}, false},
		{"wrong-frame-type-goaway", [9]byte{0, 0, 6, 0x07, 0x00, 0, 0, 0, 0}, false},
		{"nonzero-stream-id", [9]byte{0, 0, 6, 0x04, 0x00, 0, 0, 0, 1}, false},
		{"length-not-multiple-of-6", [9]byte{0, 0, 5, 0x04, 0x00, 0, 0, 0, 0}, false},
		{"length-above-default-max", [9]byte{0x00, 0x40, 0x02, 0x04, 0x00, 0, 0, 0, 0}, false}, // 16386
		{"tls-alert-bytes", [9]byte{0x15, 0x03, 0x03, 0x00, 0x02, 0x02, 0x46, 0, 0}, false},
		{"http1-response", [9]byte{'H', 'T', 'T', 'P', '/', '1', '.', '1', ' '}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isHTTP2ServerPrefaceHeader(tc.hdr); got != tc.want {
				t.Fatalf("isHTTP2ServerPrefaceHeader(%x) = %v, want %v", tc.hdr, got, tc.want)
			}
		})
	}
}

func TestTLSPeekConnSawTLSRecord(t *testing.T) {
	readChunks := func(chunks ...[]byte) *tlsPeekConn {
		c1, c2 := net.Pipe()
		t.Cleanup(func() { _ = c1.Close(); _ = c2.Close() })
		peek := &tlsPeekConn{Conn: c1}
		go func() {
			for _, ch := range chunks {
				_, _ = c2.Write(ch)
			}
			_ = c2.Close()
		}()
		buf := make([]byte, 16)
		for {
			if _, err := peek.Read(buf); err != nil {
				break
			}
		}
		return peek
	}
	if !readChunks([]byte{0x16}, []byte{0x03, 0x03}).sawTLSRecord() {
		t.Fatal("split TLS Handshake record (0x16, 0x03) not recognized")
	}
	if !readChunks([]byte{0x15, 0x03, 0x03}).sawTLSRecord() {
		t.Fatal("TLS Alert record (0x15, 0x03) not recognized")
	}
	if readChunks([]byte{0x00, 0x00, 0x00, 0x04}).sawTLSRecord() {
		t.Fatal("HTTP/2 SETTINGS header misclassified as TLS record")
	}
	if readChunks([]byte{0x16, 0x02}).sawTLSRecord() {
		t.Fatal("non-TLS major version 0x02 misclassified as TLS record")
	}
	if readChunks([]byte{0x16}).sawTLSRecord() {
		t.Fatal("single byte misclassified as TLS record")
	}
}

func TestIsTLSHandshakeDropWithoutTLS(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"eof", io.EOF, true},
		{"unexpected-eof", io.ErrUnexpectedEOF, true},
		{"econnreset", &net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ECONNRESET)}, true},
		{"epipe", &net.OpError{Op: "write", Net: "tcp", Err: os.NewSyscallError("write", syscall.EPIPE)}, true},
		{"deadline-exceeded", context.DeadlineExceeded, false},
		{"cert-error", x509.UnknownAuthorityError{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isTLSHandshakeDropWithoutTLS(tc.err); got != tc.want {
				t.Fatalf("isTLSHandshakeDropWithoutTLS(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

type cleartextCaptureSink struct {
	mu   sync.Mutex
	md   metadata.MD
	body []byte
}

func (s *cleartextCaptureSink) snapshot() (auth, cookie string, body []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.md.Get("authorization"), ","),
		strings.Join(s.md.Get("cookie"), ","),
		append([]byte(nil), s.body...)
}

func startCleartextCaptureSink(t *testing.T) (string, *cleartextCaptureSink) {
	t.Helper()
	sink := &cleartextCaptureSink{}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(
		grpc.ForceServerCodec(rawSrvCodec{}),
		grpc.UnknownServiceHandler(func(_ interface{}, st grpc.ServerStream) error {
			md, _ := metadata.FromIncomingContext(st.Context())
			var m rawMessage
			_ = st.RecvMsg(&m)
			sink.mu.Lock()
			sink.md = md.Copy()
			sink.body = append([]byte(nil), m.data...)
			sink.mu.Unlock()
			return st.SendMsg(&rawMessage{data: pbMsg("pong")})
		}),
	)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { srv.Stop(); _ = ln.Close() })
	return ln.Addr().String(), sink
}

func nonLoopbackIPv4(t *testing.T) string {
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

type testWriterFunc func([]byte) (int, error)

func (f testWriterFunc) Write(p []byte) (int, error) { return f(p) }

type prefixedConn struct {
	net.Conn
	prefix []byte
}

func (p *prefixedConn) Read(b []byte) (int, error) {
	if len(p.prefix) > 0 {
		n := copy(b, p.prefix)
		p.prefix = p.prefix[n:]
		return n, nil
	}
	return p.Conn.Read(b)
}

func resetTCPConn(c net.Conn) {
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetLinger(0)
	}
	_ = c.Close()
}

// startDualProtocolPeer handles TLS ClientHellos (first byte 0x16) with onHello
// and forwards any cleartext connection to sink while recording wire bytes.
func startDualProtocolPeer(
	t *testing.T,
	ip, sink string,
	onHello func(c net.Conn, first byte, helloNum int32),
) (port string, wireBytes func() []byte) {
	t.Helper()
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var mu sync.Mutex
	var seen bytes.Buffer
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
				up, err := net.Dial("tcp", sink)
				if err != nil {
					_ = c.Close()
					return
				}
				defer func() { _ = up.Close(); _ = c.Close() }()
				_, _ = up.Write(first[:])
				done := make(chan struct{}, 2)
				go func() {
					_, _ = io.Copy(io.MultiWriter(up, testWriterFunc(func(p []byte) (int, error) {
						mu.Lock()
						defer mu.Unlock()
						return seen.Write(p)
					})), c)
					done <- struct{}{}
				}()
				go func() {
					_, _ = io.Copy(c, up)
					done <- struct{}{}
				}()
				<-done
			}(c)
		}
	}()
	_, port, _ = net.SplitHostPort(ln.Addr().String())
	return port, func() []byte {
		mu.Lock()
		defer mu.Unlock()
		return append([]byte(nil), seen.Bytes()...)
	}
}

func recordedHTTPSCaseWithCredentials(authority string) *models.TestCase {
	const body = "recorded-secret-payload"
	tc := grpcTestCase(authority, []models.GrpcLengthPrefixedMessage{
		{DecodedData: `1: {"` + body + `"}`, MessageLength: uint32(len(body) + 2)},
	})
	tc.GrpcReq.Headers.PseudoHeaders[":scheme"] = "https"
	tc.GrpcReq.Headers.OrdinaryHeaders["authorization"] = "Bearer recorded-secret-token"
	tc.GrpcReq.Headers.OrdinaryHeaders["cookie"] = "session=recorded-secret-cookie"
	return tc
}

func TestSimulateGRPC_NonLoopbackHandshakeDropRefusesCleartextFallback(t *testing.T) {
	ip := nonLoopbackIPv4(t)

	t.Run("reset-then-h2c", func(t *testing.T) {
		sinkAddr, sink := startCleartextCaptureSink(t)
		port, wire := startDualProtocolPeer(t, ip, sinkAddr, func(c net.Conn, _ byte, _ int32) {
			resetTCPConn(c)
		})
		_, err := SimulateGRPC(
			context.Background(),
			recordedHTTPSCaseWithCredentials("payments.example.com:"+port),
			"set",
			zap.NewNop(),
			SimulationConfig{APITimeout: 5, ConfigHost: ip},
		)
		if err == nil || !strings.Contains(err.Error(), "TLS handshake with the app") {
			t.Fatalf("expected TLS handshake error, got: %v", err)
		}
		auth, cookie, body := sink.snapshot()
		if auth != "" || cookie != "" || len(body) != 0 || len(wire()) != 0 {
			t.Fatalf("non-loopback reset triggered cleartext fallback: auth=%q cookie=%q bodyLen=%d wireLen=%d",
				auth, cookie, len(body), len(wire()))
		}
	})

	t.Run("eof-then-h2c", func(t *testing.T) {
		sinkAddr, sink := startCleartextCaptureSink(t)
		port, wire := startDualProtocolPeer(t, ip, sinkAddr, func(c net.Conn, _ byte, _ int32) {
			_ = c.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
			_, _ = io.Copy(io.Discard, c)
			_ = c.Close()
		})
		_, err := SimulateGRPC(
			context.Background(),
			recordedHTTPSCaseWithCredentials("payments.example.com:"+port),
			"set",
			zap.NewNop(),
			SimulationConfig{APITimeout: 5, ConfigHost: ip},
		)
		if err == nil || !strings.Contains(err.Error(), "TLS handshake with the app") {
			t.Fatalf("expected TLS handshake error, got: %v", err)
		}
		auth, cookie, body := sink.snapshot()
		if auth != "" || cookie != "" || len(body) != 0 || len(wire()) != 0 {
			t.Fatalf("non-loopback EOF triggered cleartext fallback: auth=%q cookie=%q bodyLen=%d wireLen=%d",
				auth, cookie, len(body), len(wire()))
		}
	})

	t.Run("verified-tls-then-reset", func(t *testing.T) {
		cert := tlsCertFor(t, "payments.example.com")
		tlsSinkAddr, tlsSink := startCleartextCaptureSink(t)
		clearSinkAddr, clearSink := startCleartextCaptureSink(t)
		port, wire := startDualProtocolPeer(t, ip, clearSinkAddr, func(c net.Conn, first byte, n int32) {
			if n > 1 {
				resetTCPConn(c)
				return
			}
			tlsSrv := tls.Server(&prefixedConn{Conn: c, prefix: []byte{first}}, &tls.Config{
				Certificates: []tls.Certificate{cert.tls},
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
			go func() {
				_, _ = io.Copy(up, tlsSrv)
				done <- struct{}{}
			}()
			go func() {
				_, _ = io.Copy(tlsSrv, up)
				done <- struct{}{}
			}()
			<-done
		})
		cfg := SimulationConfig{
			APITimeout: 5,
			ConfigHost: ip,
			TLSConfig:  &tls.Config{RootCAs: cert.pool, MinVersion: tls.VersionTLS12},
		}
		if _, err := SimulateGRPC(context.Background(), recordedHTTPSCaseWithCredentials("payments.example.com:"+port), "set", zap.NewNop(), cfg); err != nil {
			t.Fatalf("first call over verified TLS failed: %v", err)
		}
		if auth, _, _ := tlsSink.snapshot(); auth != "Bearer recorded-secret-token" {
			t.Fatalf("first call did not reach TLS server: auth=%q", auth)
		}
		_, err := SimulateGRPC(context.Background(), recordedHTTPSCaseWithCredentials("payments.example.com:"+port), "set", zap.NewNop(), cfg)
		if err == nil || !strings.Contains(err.Error(), "TLS handshake with the app") {
			t.Fatalf("second call after reset should fail TLS handshake, got: %v", err)
		}
		auth, cookie, body := clearSink.snapshot()
		if auth != "" || cookie != "" || len(body) != 0 || len(wire()) != 0 {
			t.Fatalf("reset after verified TLS leaked cleartext: auth=%q cookie=%q bodyLen=%d wireLen=%d",
				auth, cookie, len(body), len(wire()))
		}
	})
}

func TestSimulateGRPC_CleartextRedialFailureDoesNotPanic(t *testing.T) {
	for _, mode := range []string{"non-tls-record", "reset-then-h2c-probe"} {
		t.Run(mode, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = ln.Close() })
			addr := ln.Addr().String()
			go func() {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				buf := make([]byte, 4096)
				_, _ = c.Read(buf)
				if mode == "non-tls-record" {
					_ = ln.Close()
					_, _ = c.Write([]byte("HTTP/1.1 400 Bad Request\r\n\r\n"))
					time.Sleep(50 * time.Millisecond)
					_ = c.Close()
					return
				}
				resetTCPConn(c)
				p, err := ln.Accept()
				if err != nil {
					return
				}
				_ = ln.Close()
				_, _ = p.Read(buf)
				_, _ = p.Write([]byte{0, 0, 0, 4, 0, 0, 0, 0, 0})
				time.Sleep(50 * time.Millisecond)
				_ = p.Close()
			}()
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("SimulateGRPC panicked when cleartext re-dial failed: %v", r)
				}
			}()
			_, err = SimulateGRPC(context.Background(), recordedHTTPSCaseWithCredentials(addr), "set", zap.NewNop(), SimulationConfig{APITimeout: 5})
			if err == nil {
				t.Fatal("expected dial error after listener closed, got nil")
			}
		})
	}
}

func TestSimulateGRPC_DropProbeMustReturnHTTP2Settings(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var conns atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			n := conns.Add(1)
			go func(c net.Conn, n int32) {
				buf := make([]byte, 4096)
				_, _ = c.Read(buf)
				if n == 1 {
					resetTCPConn(c)
					return
				}
				_, _ = c.Write([]byte("HTTP/1.1 400 Bad Request\r\nConnection: close\r\n\r\n"))
				time.Sleep(50 * time.Millisecond)
				_ = c.Close()
			}(c, n)
		}
	}()
	_, err = SimulateGRPC(context.Background(), recordedHTTPSCaseWithCredentials(ln.Addr().String()), "set", zap.NewNop(), SimulationConfig{APITimeout: 5})
	if err == nil || !strings.Contains(err.Error(), "TLS handshake with the app") || conns.Load() != 2 {
		t.Fatalf("got conns=%d err=%v; want TLS handshake error after ClientHello + probe alone", conns.Load(), err)
	}
}

func TestSimulateGRPC_SilentDropProbeRespectsAPITimeout(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var held []net.Conn
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		for _, c := range held {
			_ = c.Close()
		}
		mu.Unlock()
	})
	go func() {
		for i := 0; ; i++ {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			if i == 0 {
				var b [1]byte
				_, _ = c.Read(b[:])
				resetTCPConn(c)
				continue
			}
			mu.Lock()
			held = append(held, c)
			mu.Unlock()
		}
	}()
	ended := make(chan error, 1)
	go func() {
		_, callErr := SimulateGRPC(context.Background(), recordedHTTPSCaseWithCredentials(ln.Addr().String()), "set", zap.NewNop(), SimulationConfig{APITimeout: 2})
		ended <- callErr
	}()
	select {
	case err = <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("silent drop probe hung past APITimeout")
	}
	if err == nil || !strings.Contains(err.Error(), "TLS handshake with the app") {
		t.Fatalf("expected TLS handshake error, got: %v", err)
	}
}

type fakeAddrConn struct {
	net.Conn
	remote net.Addr
}

func (f fakeAddrConn) RemoteAddr() net.Addr { return f.remote }

func TestIsLoopbackPeer(t *testing.T) {
	cases := []struct {
		name string
		conn net.Conn
		want bool
	}{
		{"nil-conn", nil, false},
		{"nil-addr", fakeAddrConn{remote: nil}, false},
		{"non-tcp", fakeAddrConn{remote: &net.UnixAddr{Name: "/tmp/x", Net: "unix"}}, false},
		{"ipv4-loopback", fakeAddrConn{remote: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 50051}}, true},
		{"ipv6-loopback", fakeAddrConn{remote: &net.TCPAddr{IP: net.ParseIP("::1"), Port: 50051}}, true},
		{"ipv4-non-loopback", fakeAddrConn{remote: &net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 50051}}, false},
		{"ipv6-non-loopback", fakeAddrConn{remote: &net.TCPAddr{IP: net.ParseIP("2001:db8::1"), Port: 50051}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isLoopbackPeer(tc.conn); got != tc.want {
				t.Fatalf("isLoopbackPeer(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}
