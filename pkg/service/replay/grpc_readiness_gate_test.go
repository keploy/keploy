package replay

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

// proxyThenApp listens like Docker's userland proxy on a published port:
// until up is set it accepts each connection and closes it unanswered (the
// application behind it is not listening yet); after, it answers the client's
// first bytes, as an HTTP/2 server sends its SETTINGS frame.
func proxyThenApp(t *testing.T) (host, port string, up *atomic.Bool) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	up = &atomic.Bool{}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			if !up.Load() {
				_ = c.Close()
				continue
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				buf := make([]byte, len(grpcReadinessPreface))
				if _, err := c.Read(buf); err == nil {
					_, _ = c.Write([]byte{0, 0, 0, 0x4, 0, 0, 0, 0, 0})
				}
			}(c)
		}
	}()
	h, p, _ := net.SplitHostPort(ln.Addr().String())
	return h, p, up
}

// THE REGRESSION (keploy/enterprise#3693). A gRPC test set was gated on its
// address accepting TCP alone: in a Docker replay the userland proxy accepts
// before the application listens, the tests fired at once, and every one
// failed "Unavailable … broken pipe". The gate now waits for the application
// itself to answer the HTTP/2 preface.
func TestGateOnAppAddress_GRPCWaitsForTheAppNotTheProxy(t *testing.T) {
	host, port, up := proxyThenApp(t)
	const appStartsAfter = 700 * time.Millisecond
	time.AfterFunc(appStartsAfter, func() { up.Store(true) })
	start := time.Now()
	ok := gateOnAppAddress(context.Background(), zap.NewNop(), gateCfg(10*time.Second), host, port, "grpc",
		httpProbeTarget{host: host, port: port, ok: true, tcpOnly: true})
	if !ok {
		t.Fatal("gate returned false without a cancellation")
	}
	if took := time.Since(start); took < appStartsAfter {
		t.Fatalf("gate opened after %v, before the application answered (at %v): an accepting proxy is not the app", took, appStartsAfter)
	}
}

// A real gRPC server answers the preface at once.
func TestWaitForGRPCServing_ARealGRPCServerAnswers(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	healthpb.RegisterHealthServer(srv, health.NewServer())
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(srv.Stop)
	host, port, _ := net.SplitHostPort(ln.Addr().String())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := waitForGRPCServing(ctx, host, port); err != nil {
		t.Fatalf("a serving gRPC server did not answer the preface: %v", err)
	}
}

// A gRPC server serving TLS (grpc-go's credentials) closes the plaintext
// preface unanswered; its TLS handshake is the answer. Mutation: drop the
// TLS try from grpcAnswers.
func TestWaitForGRPCServing_AGRPCServerOverTLSAnswers(t *testing.T) {
	srv := httptest.NewUnstartedServer(nil)
	srv.StartTLS() // only for its certificate
	cert := srv.TLS.Certificates
	srv.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	g := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{Certificates: cert})))
	healthpb.RegisterHealthServer(g, health.NewServer())
	go func() { _ = g.Serve(ln) }()
	t.Cleanup(g.Stop)
	host, port, _ := net.SplitHostPort(ln.Addr().String())
	if err := grpcAnswersPlain(context.Background(), ln.Addr().String()); err == nil {
		t.Fatal("the gRPC TLS server answered the plaintext preface: the TLS try goes untested")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := waitForGRPCServing(ctx, host, port); err != nil {
		t.Fatalf("a gRPC server serving TLS did not answer: %v", err)
	}
}

// A server that refuses the probe's handshake with an alert before it sends
// a certificate (here: it speaks no h2, so ALPN fails) answered: it is
// listening. Mutation: drop the "remote error" arm of grpcAnswersTLS.
func TestGRPCAnswersTLS_AnAlertIsAnAnswer(t *testing.T) {
	srv := httptest.NewUnstartedServer(nil)
	srv.TLS = &tls.Config{NextProtos: []string{"http/1.1"}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	if err := grpcAnswersTLS(context.Background(), srv.Listener.Addr().String()); err != nil {
		t.Fatalf("a server that refused the handshake with an alert is not counted as answering: %v", err)
	}
	// An address that accepts and closes says nothing: no answer.
	host, port := acceptOnlyListener(t)
	if err := grpcAnswersTLS(context.Background(), net.JoinHostPort(host, port)); err == nil {
		t.Fatal("a connection closed unanswered counted as a TLS answer")
	}
}

// A server whose certificate the probe cannot verify (self-signed, as a
// replay's app often is) sent one: it answered. The probe verifies, it does
// not skip verification, and an untrusted certificate is still an answer.
// Mutation: drop the CertificateVerificationError arm.
func TestGRPCAnswersTLS_AnUnverifiableCertificateIsAnAnswer(t *testing.T) {
	srv := httptest.NewUnstartedServer(nil)
	srv.TLS = &tls.Config{NextProtos: []string{"h2"}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	if err := grpcAnswersTLS(context.Background(), srv.Listener.Addr().String()); err != nil {
		t.Fatalf("a server with a self-signed certificate is not counted as answering: %v", err)
	}
	// An address that names no host: verification still has a name, so the
	// server is reached and its certificate read. Mutation: drop the
	// localhost default (the handshake fails before it is sent).
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	if err := grpcAnswersTLS(context.Background(), ":"+port); err != nil {
		t.Fatalf("an address with no host is not probed: %v", err)
	}
}

func TestGRPCTLSProbeClientConfig_UsesNonNilEmptyRootCAs(t *testing.T) {
	cfg := grpcTLSProbeClientConfig("127.0.0.1")
	if cfg.InsecureSkipVerify {
		t.Fatal("grpcTLSProbeClientConfig must keep InsecureSkipVerify=false")
	}
	if cfg.RootCAs == nil {
		t.Fatal("grpcTLSProbeClientConfig must set a non-nil empty RootCAs pool so crypto/x509 does not lazily parse system roots inside the readiness probe timeout")
	}
	if cfg.MinVersion != tls.VersionTLS12 {
		t.Fatalf("grpcTLSProbeClientConfig MinVersion = %#x, want TLS 1.2 (%#x)", cfg.MinVersion, tls.VersionTLS12)
	}
}

// A stopped wait ends a try at once, not at its one-second deadline.
func TestGRPCAnswersPlain_EndsWhenItsContextDoes(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() { // accepts, reads, never answers
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(io.Discard, c) }()
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	_ = grpcAnswersPlain(ctx, ln.Addr().String())
	if took := time.Since(start); took > 600*time.Millisecond {
		t.Fatalf("a cancelled try ran on for %v", took)
	}
}

// An address that only ever accepts and closes is waited on to the ceiling,
// then the gate warns and fires the tests, as the HTTP stage does.
func TestGateOnAppAddress_GRPCPastItsCeilingWarnsAndProceeds(t *testing.T) {
	host, port := acceptOnlyListener(t)
	core, logs := observer.New(zapcore.DebugLevel)
	start := time.Now()
	ok := gateOnAppAddress(context.Background(), zap.New(core), gateCfg(1500*time.Millisecond), host, port, "grpc",
		httpProbeTarget{host: host, port: port, ok: true, tcpOnly: true})
	if !ok {
		t.Fatal("gate returned false without a cancellation")
	}
	if took := time.Since(start); took < time.Second {
		t.Fatalf("gate gave up after %v, before its ceiling", took)
	}
	if logs.FilterMessageSnippet("never answered an HTTP/2 connection preface").Len() != 1 {
		t.Fatalf("no warning for an address that never answered: %v", logs.All())
	}
}
