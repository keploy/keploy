package provider

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/viper"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/pkg/service/replay"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

type cliTestNoAgent struct{ replay.Instrumentation }

func (cliTestNoAgent) BeforeSimulate(context.Context, *time.Time, string, string) error { return nil }
func (cliTestNoAgent) AfterSimulate(context.Context, string, string) error              { return nil }

type cliRawGRPCCodec struct{}

func (cliRawGRPCCodec) Marshal(v interface{}) ([]byte, error) { return *(v.(*[]byte)), nil }
func (cliRawGRPCCodec) Unmarshal(d []byte, v interface{}) error {
	*(v.(*[]byte)) = append([]byte(nil), d...)
	return nil
}
func (cliRawGRPCCodec) Name() string { return "proto" }

type cliWriterFunc func([]byte) (int, error)

func (f cliWriterFunc) Write(p []byte) (int, error) { return f(p) }

func cliNonLoopbackIPv4(t *testing.T) string {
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

// startCLICleartextGRPCApp binds a cleartext gRPC app on ip and records any
// non-ClientHello (cleartext) wire bytes plus received authorization headers.
func startCLICleartextGRPCApp(t *testing.T, ip string) (port string, gotAuth func() string, wireBytes func() []byte) {
	t.Helper()
	var sinkMu sync.Mutex
	var auth string
	sinkLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(
		grpc.ForceServerCodec(cliRawGRPCCodec{}),
		grpc.UnknownServiceHandler(func(_ interface{}, stream grpc.ServerStream) error {
			md, _ := metadata.FromIncomingContext(stream.Context())
			var in []byte
			for stream.RecvMsg(&in) == nil {
			}
			sinkMu.Lock()
			auth = strings.Join(md.Get("authorization"), ",")
			sinkMu.Unlock()
			out := []byte{0x0a, 0x02, 'o', 'k'}
			return stream.SendMsg(&out)
		}),
	)
	go func() { _ = srv.Serve(sinkLn) }()
	t.Cleanup(func() { srv.Stop(); _ = sinkLn.Close() })

	ln, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var wireMu sync.Mutex
	var seen bytes.Buffer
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
					_, _ = c.Write([]byte("HTTP/1.1 400 Bad Request\r\n\r\n"))
					_ = c.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
					_, _ = io.Copy(io.Discard, c)
					_ = c.Close()
					return
				}
				wireMu.Lock()
				_ = seen.WriteByte(first[0])
				wireMu.Unlock()
				up, err := net.Dial("tcp", sinkLn.Addr().String())
				if err != nil {
					_ = c.Close()
					return
				}
				defer func() { _ = up.Close(); _ = c.Close() }()
				_, _ = up.Write(first[:])
				done := make(chan struct{}, 2)
				go func() {
					_, _ = io.Copy(io.MultiWriter(up, cliWriterFunc(func(p []byte) (int, error) {
						wireMu.Lock()
						defer wireMu.Unlock()
						return seen.Write(p)
					})), c)
					done <- struct{}{}
				}()
				go func() { _, _ = io.Copy(c, up); done <- struct{}{} }()
				<-done
			}(c)
		}
	}()

	_, port, _ = net.SplitHostPort(ln.Addr().String())
	return port, func() string {
			sinkMu.Lock()
			defer sinkMu.Unlock()
			return auth
		}, func() []byte {
			wireMu.Lock()
			defer wireMu.Unlock()
			return append([]byte(nil), seen.Bytes()...)
		}
}

func cliHTTPSGRPCCase(port string) *models.TestCase {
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
			"authorization": "Bearer cli-secret-token",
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

func parseKeployTestCLI(t *testing.T, yml string, args ...string) *config.Config {
	t.Helper()
	viper.Reset()
	t.Cleanup(viper.Reset)
	t.Setenv(provenswitch.Env, "")

	original := NativeCommandSupported
	t.Cleanup(func() { NativeCommandSupported = original })
	RegisterNativeCommandSupport(func(string, string) bool { return true })

	cfgDir := writeKeployYML(t, yml)
	workDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workDir, "keploy"), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := config.New()
	cmd := newTestCmdForTest(t, cfg)
	fullArgs := append([]string{"--config-path", cfgDir, "-p", workDir, "--api-timeout", "5"}, args...)
	if err := cmd.ParseFlags(fullArgs); err != nil {
		t.Fatalf("ParseFlags(%q): %v", fullArgs, err)
	}
	c := NewCmdConfigurator(zap.NewNop(), cfg)
	if err := c.PreProcessFlags(cmd); err != nil {
		t.Fatalf("PreProcessFlags(%q): %v", fullArgs, err)
	}
	if err := c.ValidateFlags(context.Background(), cmd); err != nil {
		t.Fatalf("ValidateFlags(%q): %v", fullArgs, err)
	}
	return cfg
}

// TestKeployTestCLIGRPCCleartextBasePathAndHostWiring exercises `keploy test`'s
// real CLI flag parsing (`--base-path http://<host>:<port>` vs `--host <ip>`):
//   - `--base-path http://<host>:<port>` succeeds against a cleartext gRPC app
//     recorded with :scheme https on that exact host and port, and refuses a
//     different port or a replaceWith destination;
//   - `--host <non-loopback>` without `--base-path http://...` refuses with the
//     exact actionable `--base-path http://<host>:<port>` message and sends
//     zero cleartext bytes.
func TestKeployTestCLIGRPCCleartextBasePathAndHostWiring(t *testing.T) {
	ip := cliNonLoopbackIPv4(t)

	t.Run("base-path-http-exact-host-port-succeeds", func(t *testing.T) {
		port, gotAuth, _ := startCLICleartextGRPCApp(t, ip)
		cfg := parseKeployTestCLI(t, "", "--base-path", "http://"+net.JoinHostPort(ip, port))
		hooks := replay.NewHooks(zap.NewNop(), cfg, cliTestNoAgent{})

		resp, err := hooks.SimulateRequest(context.Background(), cliHTTPSGRPCCase(port), "test-set-0")
		if err != nil {
			t.Fatalf("keploy test --base-path http://%s:%s failed: %v", ip, port, err)
		}
		if g, ok := resp.(*models.GrpcResp); !ok || len(g.AllMessages()) != 1 {
			t.Fatalf("unexpected response: %+v", resp)
		}
		if got := gotAuth(); got != "Bearer cli-secret-token" {
			t.Fatalf("cleartext gRPC app did not receive request: auth=%q", got)
		}
	})

	t.Run("base-path-http-different-port-refuses", func(t *testing.T) {
		port, gotAuth, wire := startCLICleartextGRPCApp(t, ip)
		otherPort := "50051"
		if port == otherPort {
			otherPort = "50052"
		}
		cfg := parseKeployTestCLI(t, "", "--base-path", "http://"+net.JoinHostPort(ip, otherPort))
		hooks := replay.NewHooks(zap.NewNop(), cfg, cliTestNoAgent{})

		wantMsg := "the server did not answer with TLS; to replay this gRPC test over plain HTTP/2 use --base-path http://" + net.JoinHostPort(ip, port)
		_, err := hooks.SimulateRequest(context.Background(), cliHTTPSGRPCCase(port), "test-set-0")
		if err == nil || !strings.Contains(err.Error(), wantMsg) {
			t.Fatalf("expected refusal containing %q, got: %v", wantMsg, err)
		}
		if got := gotAuth(); got != "" || len(wire()) != 0 {
			t.Fatalf("different port in --base-path leaked cleartext: auth=%q wireLen=%d", got, len(wire()))
		}
	})

	t.Run("base-path-http-replaceWith-target-refuses", func(t *testing.T) {
		port, gotAuth, wire := startCLICleartextGRPCApp(t, ip)
		yml := "test:\n  replaceWith:\n    global:\n      url:\n        orders-svc: " + ip + "\n"
		cfg := parseKeployTestCLI(t, yml, "--base-path", "http://"+net.JoinHostPort("172.31.253.2", port))
		if got := cfg.Test.ReplaceWith.Global.URL["orders-svc"]; got != ip {
			t.Fatalf("replaceWith rule did not load from keploy.yml: got %q, want %q", got, ip)
		}
		hooks := replay.NewHooks(zap.NewNop(), cfg, cliTestNoAgent{})

		tc := cliHTTPSGRPCCase(port)
		tc.GrpcReq.Headers.PseudoHeaders[":authority"] = "orders-svc:" + port
		wantMsg := "the server did not answer with TLS; to replay this gRPC test over plain HTTP/2 use --base-path http://" + net.JoinHostPort(ip, port)
		_, err := hooks.SimulateRequest(context.Background(), tc, "test-set-0")
		if err == nil || !strings.Contains(err.Error(), wantMsg) {
			t.Fatalf("replaceWith destination must be refused with %q, got: %v", wantMsg, err)
		}
		if got := gotAuth(); got != "" || len(wire()) != 0 {
			t.Fatalf("replaceWith destination leaked cleartext: auth=%q wireLen=%d", got, len(wire()))
		}
	})

	t.Run("host-non-loopback-refuses-with-exact-actionable-message", func(t *testing.T) {
		port, gotAuth, wire := startCLICleartextGRPCApp(t, ip)
		cfg := parseKeployTestCLI(t, "", "-c", "echo app", "--host", ip)
		hooks := replay.NewHooks(zap.NewNop(), cfg, cliTestNoAgent{})

		wantMsg := "the server did not answer with TLS; to replay this gRPC test over plain HTTP/2 use --base-path http://" + net.JoinHostPort(ip, port)
		_, err := hooks.SimulateRequest(context.Background(), cliHTTPSGRPCCase(port), "test-set-0")
		if err == nil || !strings.Contains(err.Error(), wantMsg) {
			t.Fatalf("expected refusal containing %q, got: %v", wantMsg, err)
		}
		if got := gotAuth(); got != "" || len(wire()) != 0 {
			t.Fatalf("--host %s leaked cleartext: auth=%q wireLen=%d", ip, got, len(wire()))
		}
		// This run has a command (-c): a base path would set it aside and mock
		// nothing, so the refusal also names the way that keeps both.
		for _, want := range []string{"keploy then starts no app and mocks no call", "reach the app at localhost when keploy starts it"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("the refusal of a run with a command does not say %q: %v", want, err)
			}
		}
	})
}
