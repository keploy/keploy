package pkg

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"golang.org/x/net/dns/dnsmessage"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

type optinCleartextSink struct {
	mu   sync.Mutex
	md   metadata.MD
	body []byte
}

func (s *optinCleartextSink) snapshot() (auth, cookie string, body []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.md.Get("authorization"), ","),
		strings.Join(s.md.Get("cookie"), ","),
		append([]byte(nil), s.body...)
}

func startOptinCleartextSink(t *testing.T) (string, *optinCleartextSink) {
	t.Helper()
	sink := &optinCleartextSink{}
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

func optinNonLoopbackIPv4(t *testing.T) string {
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

type optinWriterFunc func([]byte) (int, error)

func (f optinWriterFunc) Write(p []byte) (int, error) { return f(p) }

type optinPrefixedConn struct {
	net.Conn
	prefix []byte
}

func (p *optinPrefixedConn) Read(b []byte) (int, error) {
	if len(p.prefix) > 0 {
		n := copy(b, p.prefix)
		p.prefix = p.prefix[n:]
		return n, nil
	}
	return p.Conn.Read(b)
}

// startOptinDualPeer routes TLS ClientHellos (0x16) to onHello and forwards
// any cleartext HTTP/2 connection to sink while recording wire bytes.
func startOptinDualPeer(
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
					_, _ = io.Copy(io.MultiWriter(up, optinWriterFunc(func(p []byte) (int, error) {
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

func optinHTTPSCase(authority string) *models.TestCase {
	const body = "recorded-secret-payload"
	tc := grpcTestCase(authority, []models.GrpcLengthPrefixedMessage{
		{DecodedData: `1: {"` + body + `"}`, MessageLength: uint32(len(body) + 2)},
	})
	tc.GrpcReq.Headers.PseudoHeaders[":scheme"] = "https"
	tc.GrpcReq.Headers.OrdinaryHeaders["authorization"] = "Bearer recorded-secret-token"
	tc.GrpcReq.Headers.OrdinaryHeaders["cookie"] = "session=recorded-secret-cookie"
	return tc
}

func sendNonTLSResponse(c net.Conn) {
	_, _ = c.Write([]byte("HTTP/1.1 400 Bad Request\r\n\r\n"))
	_ = c.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	_, _ = io.Copy(io.Discard, c)
	_ = c.Close()
}

func TestSimulateGRPC_NonLoopbackNonTLSRequiresHostOptIn(t *testing.T) {
	ip := optinNonLoopbackIPv4(t)

	t.Run("default-off-refuses-non-loopback", func(t *testing.T) {
		sinkAddr, sink := startOptinCleartextSink(t)
		port, wire := startOptinDualPeer(t, ip, sinkAddr, func(c net.Conn, _ byte, _ int32) {
			sendNonTLSResponse(c)
		})
		_, err := SimulateGRPC(
			context.Background(),
			optinHTTPSCase("payments.example.com:"+port),
			"set",
			zap.NewNop(),
			SimulationConfig{APITimeout: 5, ConfigHost: ip},
		)
		if err == nil || !strings.Contains(err.Error(), "TLS handshake with the app") {
			t.Fatalf("expected TLS handshake error without opt-in, got: %v", err)
		}
		wantHint := "the server did not answer with TLS; to replay this gRPC test over plain HTTP/2 use --base-path http://" + net.JoinHostPort(ip, port)
		if !strings.Contains(err.Error(), wantHint) {
			t.Fatalf("expected actionable --base-path hint %q, got: %v", wantHint, err)
		}
		auth, cookie, body := sink.snapshot()
		if auth != "" || cookie != "" || len(body) != 0 || len(wire()) != 0 {
			t.Fatalf("non-loopback non-TLS answer leaked cleartext without opt-in: auth=%q cookie=%q bodyLen=%d wireLen=%d",
				auth, cookie, len(body), len(wire()))
		}
	})

	t.Run("mismatched-optin-host-refuses", func(t *testing.T) {
		sinkAddr, sink := startOptinCleartextSink(t)
		port, wire := startOptinDualPeer(t, ip, sinkAddr, func(c net.Conn, _ byte, _ int32) {
			sendNonTLSResponse(c)
		})
		_, err := SimulateGRPC(
			context.Background(),
			optinHTTPSCase("payments.example.com:"+port),
			"set",
			zap.NewNop(),
			SimulationConfig{
				APITimeout:                5,
				ConfigHost:                ip,
				CleartextGRPCFallbackHost: "other-pod.default.svc.cluster.local",
			},
		)
		if err == nil || !strings.Contains(err.Error(), "TLS handshake with the app") {
			t.Fatalf("expected TLS handshake error for mismatched opt-in host, got: %v", err)
		}
		auth, cookie, body := sink.snapshot()
		if auth != "" || cookie != "" || len(body) != 0 || len(wire()) != 0 {
			t.Fatalf("mismatched opt-in host allowed cleartext fallback: auth=%q cookie=%q bodyLen=%d wireLen=%d",
				auth, cookie, len(body), len(wire()))
		}
	})

	t.Run("url-replacement-away-from-optin-host-refuses", func(t *testing.T) {
		sinkAddr, sink := startOptinCleartextSink(t)
		port, wire := startOptinDualPeer(t, ip, sinkAddr, func(c net.Conn, _ byte, _ int32) {
			sendNonTLSResponse(c)
		})
		_, err := SimulateGRPC(
			context.Background(),
			optinHTTPSCase("payments.example.com:"+port),
			"set",
			zap.NewNop(),
			SimulationConfig{
				APITimeout:                5,
				CleartextGRPCFallbackHost: "172.31.253.2",
				URLReplacements:           map[string]string{"payments.example.com": ip},
			},
		)
		if err == nil || !strings.Contains(err.Error(), "TLS handshake with the app") {
			t.Fatalf("expected TLS handshake error when URL replacement targets another host, got: %v", err)
		}
		auth, cookie, body := sink.snapshot()
		if auth != "" || cookie != "" || len(body) != 0 || len(wire()) != 0 {
			t.Fatalf("URL replacement bypassed host-named opt-in: auth=%q cookie=%q bodyLen=%d wireLen=%d",
				auth, cookie, len(body), len(wire()))
		}
	})

	t.Run("matching-optin-host-succeeds-in-cleartext", func(t *testing.T) {
		sinkAddr, sink := startOptinCleartextSink(t)
		port, _ := startOptinDualPeer(t, ip, sinkAddr, func(c net.Conn, _ byte, _ int32) {
			sendNonTLSResponse(c)
		})
		resp, err := SimulateGRPC(
			context.Background(),
			optinHTTPSCase("payments.example.com:"+port),
			"set",
			zap.NewNop(),
			SimulationConfig{
				APITimeout:                5,
				ConfigHost:                ip,
				CleartextGRPCFallbackHost: ip,
				TLSVerifiedAddrs:          NewTLSVerifiedAddrSet(),
			},
		)
		if err != nil {
			t.Fatalf("expected opted-in host to fall back to cleartext, got: %v", err)
		}
		if got := resp.AllMessages(); len(got) != 1 {
			t.Fatalf("unexpected response messages: %+v", got)
		}
		if auth, _, _ := sink.snapshot(); auth != "Bearer recorded-secret-token" {
			t.Fatalf("opted-in cleartext call did not reach server: auth=%q", auth)
		}
	})
}

// firstTLSRecordThenNonTLSConn forwards only the first complete TLS record
// written by tls.Server (the TLS 1.2 ServerHello), immediately followed by
// non-TLS bytes, so crypto/tls returns tls.RecordHeaderError after the peer
// has already sent a valid TLS record header.
type firstTLSRecordThenNonTLSConn struct {
	net.Conn
	buf  []byte
	sent bool
}

func (c *firstTLSRecordThenNonTLSConn) Write(p []byte) (int, error) {
	if c.sent {
		return 0, io.ErrClosedPipe
	}
	c.buf = append(c.buf, p...)
	if len(c.buf) < 5 {
		return len(p), nil
	}
	recLen := 5 + (int(c.buf[3])<<8 | int(c.buf[4]))
	if len(c.buf) < recLen {
		return len(p), nil
	}
	c.sent = true
	if _, err := c.Conn.Write(c.buf[:recLen]); err != nil {
		return 0, err
	}
	_, _ = c.Conn.Write([]byte("HTTP/1.1 400 Bad Request\r\n\r\n"))
	return 0, io.ErrClosedPipe
}

// A peer that starts a TLS handshake and then sends non-TLS bytes triggers
// tls.RecordHeaderError after tlsPeekConn has seen a TLS record header. Even
// when cleartext fallback is allowed (loopback or opted-in target), SimulateGRPC
// must fail closed and send zero cleartext bytes.
func TestSimulateGRPC_TLSRecordThenNonTLSBytesRefusesCleartext(t *testing.T) {
	ip := optinNonLoopbackIPv4(t)
	cert := tlsCertFor(t, "payments.example.com")

	modes := []struct {
		name      string
		bindIP    string
		useHost   bool
		useTarget bool
	}{
		{name: "loopback", bindIP: "127.0.0.1"},
		{name: "opted-in-host", bindIP: ip, useHost: true},
		{name: "opted-in-target", bindIP: ip, useTarget: true},
	}

	for _, m := range modes {
		t.Run(m.name, func(t *testing.T) {
			sinkAddr, sink := startOptinCleartextSink(t)
			port, wire := startOptinDualPeer(t, m.bindIP, sinkAddr, func(c net.Conn, first byte, _ int32) {
				raw := &optinPrefixedConn{Conn: c, prefix: []byte{first}}
				srv := tls.Server(&firstTLSRecordThenNonTLSConn{Conn: raw}, &tls.Config{
					Certificates: []tls.Certificate{cert.tls},
					NextProtos:   []string{"h2"},
					MinVersion:   tls.VersionTLS12,
					MaxVersion:   tls.VersionTLS12,
				})
				_ = srv.Handshake()
				_ = c.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
				_, _ = io.Copy(io.Discard, c)
				_ = c.Close()
			})

			cfg := SimulationConfig{
				APITimeout:       5,
				ConfigHost:       m.bindIP,
				TLSConfig:        &tls.Config{RootCAs: cert.pool, MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12},
				TLSVerifiedAddrs: NewTLSVerifiedAddrSet(),
			}
			if m.useHost {
				cfg.CleartextGRPCFallbackHost = m.bindIP
			}
			if m.useTarget {
				cfg.CleartextGRPCFallbackTarget = net.JoinHostPort(m.bindIP, port)
			}

			_, err := SimulateGRPC(context.Background(), optinHTTPSCase("payments.example.com:"+port), "set", zap.NewNop(), cfg)
			var notTLS tls.RecordHeaderError
			if err == nil || !errors.As(err, &notTLS) {
				t.Fatalf("expected tls.RecordHeaderError after partial TLS handshake, got: %v", err)
			}
			if strings.Contains(err.Error(), "--base-path http://") {
				t.Fatalf("peer that began TLS must not emit --base-path cleartext hint, got: %v", err)
			}
			auth, cookie, body := sink.snapshot()
			if auth != "" || cookie != "" || len(body) != 0 || len(wire()) != 0 {
				t.Fatalf("peer that began TLS then sent non-TLS bytes leaked cleartext: auth=%q cookie=%q bodyLen=%d wireLen=%d",
					auth, cookie, len(body), len(wire()))
			}
		})
	}
}

func TestSimulateGRPC_CleartextFallbackTargetExactHostAndPort(t *testing.T) {
	ip := optinNonLoopbackIPv4(t)

	t.Run("exact-host-and-port-succeeds", func(t *testing.T) {
		sinkAddr, sink := startOptinCleartextSink(t)
		port, _ := startOptinDualPeer(t, ip, sinkAddr, func(c net.Conn, _ byte, _ int32) {
			sendNonTLSResponse(c)
		})
		resp, err := SimulateGRPC(
			context.Background(),
			optinHTTPSCase("payments.example.com:"+port),
			"set",
			zap.NewNop(),
			SimulationConfig{
				APITimeout:                  5,
				ConfigHost:                  ip,
				CleartextGRPCFallbackTarget: net.JoinHostPort(ip, port),
				TLSVerifiedAddrs:            NewTLSVerifiedAddrSet(),
			},
		)
		if err != nil {
			t.Fatalf("expected exact CleartextGRPCFallbackTarget to succeed, got: %v", err)
		}
		if len(resp.AllMessages()) != 1 {
			t.Fatalf("unexpected response messages: %+v", resp.AllMessages())
		}
		if auth, _, _ := sink.snapshot(); auth != "Bearer recorded-secret-token" {
			t.Fatalf("call did not reach cleartext server: auth=%q", auth)
		}
	})

	t.Run("different-port-on-same-host-refuses-with-hint", func(t *testing.T) {
		sinkAddr, sink := startOptinCleartextSink(t)
		port, wire := startOptinDualPeer(t, ip, sinkAddr, func(c net.Conn, _ byte, _ int32) {
			sendNonTLSResponse(c)
		})
		otherPort := "50051"
		if port == otherPort {
			otherPort = "50052"
		}
		_, err := SimulateGRPC(
			context.Background(),
			optinHTTPSCase("payments.example.com:"+port),
			"set",
			zap.NewNop(),
			SimulationConfig{
				APITimeout:                  5,
				ConfigHost:                  ip,
				CleartextGRPCFallbackTarget: net.JoinHostPort(ip, otherPort),
				TLSVerifiedAddrs:            NewTLSVerifiedAddrSet(),
			},
		)
		wantHint := "the server did not answer with TLS; to replay this gRPC test over plain HTTP/2 use --base-path http://" + net.JoinHostPort(ip, port)
		if err == nil || !strings.Contains(err.Error(), wantHint) {
			t.Fatalf("expected refusal with hint %q, got: %v", wantHint, err)
		}
		auth, cookie, body := sink.snapshot()
		if auth != "" || cookie != "" || len(body) != 0 || len(wire()) != 0 {
			t.Fatalf("different port on same host leaked cleartext: auth=%q cookie=%q bodyLen=%d wireLen=%d",
				auth, cookie, len(body), len(wire()))
		}
	})

	t.Run("replaceWith-away-from-target-refuses-with-hint", func(t *testing.T) {
		sinkAddr, sink := startOptinCleartextSink(t)
		port, wire := startOptinDualPeer(t, ip, sinkAddr, func(c net.Conn, _ byte, _ int32) {
			sendNonTLSResponse(c)
		})
		_, err := SimulateGRPC(
			context.Background(),
			optinHTTPSCase("payments.example.com:"+port),
			"set",
			zap.NewNop(),
			SimulationConfig{
				APITimeout:                  5,
				ConfigHost:                  "172.31.253.2",
				CleartextGRPCFallbackTarget: net.JoinHostPort("172.31.253.2", port),
				URLReplacements:             map[string]string{"payments.example.com": ip},
				TLSVerifiedAddrs:            NewTLSVerifiedAddrSet(),
			},
		)
		wantHint := "the server did not answer with TLS; to replay this gRPC test over plain HTTP/2 use --base-path http://" + net.JoinHostPort(ip, port)
		if err == nil || !strings.Contains(err.Error(), wantHint) {
			t.Fatalf("expected refusal with hint %q, got: %v", wantHint, err)
		}
		auth, cookie, body := sink.snapshot()
		if auth != "" || cookie != "" || len(body) != 0 || len(wire()) != 0 {
			t.Fatalf("replaceWith destination rode CleartextGRPCFallbackTarget: auth=%q cookie=%q bodyLen=%d wireLen=%d",
				auth, cookie, len(body), len(wire()))
		}
	})

	t.Run("verified-tls-latch-still-blocks-matching-target", func(t *testing.T) {
		cert := tlsCertFor(t, "payments.example.com")
		tlsSinkAddr, tlsSink := startOptinCleartextSink(t)
		clearSinkAddr, clearSink := startOptinCleartextSink(t)
		port, wire := startOptinDualPeer(t, ip, clearSinkAddr, func(c net.Conn, first byte, n int32) {
			if n > 1 {
				sendNonTLSResponse(c)
				return
			}
			tlsSrv := tls.Server(&optinPrefixedConn{Conn: c, prefix: []byte{first}}, &tls.Config{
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
			go func() { _, _ = io.Copy(up, tlsSrv); done <- struct{}{} }()
			go func() { _, _ = io.Copy(tlsSrv, up); done <- struct{}{} }()
			<-done
		})

		cfg := SimulationConfig{
			APITimeout:                  5,
			ConfigHost:                  ip,
			TLSConfig:                   &tls.Config{RootCAs: cert.pool, MinVersion: tls.VersionTLS12},
			CleartextGRPCFallbackTarget: net.JoinHostPort(ip, port),
			TLSVerifiedAddrs:            NewTLSVerifiedAddrSet(),
		}
		if _, err := SimulateGRPC(context.Background(), optinHTTPSCase("payments.example.com:"+port), "set", zap.NewNop(), cfg); err != nil {
			t.Fatalf("first call over verified TLS failed: %v", err)
		}
		if auth, _, _ := tlsSink.snapshot(); auth != "Bearer recorded-secret-token" {
			t.Fatalf("first call did not reach TLS sink: auth=%q", auth)
		}
		_, err := SimulateGRPC(context.Background(), optinHTTPSCase("payments.example.com:"+port), "set", zap.NewNop(), cfg)
		if err == nil || !strings.Contains(err.Error(), "TLS handshake with the app") {
			t.Fatalf("second call after verified TLS must refuse cleartext, got: %v", err)
		}
		if strings.Contains(err.Error(), "--base-path http://") {
			t.Fatalf("latched TLS refusal must not suggest --base-path http://, got: %v", err)
		}
		auth, cookie, body := clearSink.snapshot()
		if auth != "" || cookie != "" || len(body) != 0 || len(wire()) != 0 {
			t.Fatalf("matching target bypassed verified-TLS latch: auth=%q cookie=%q bodyLen=%d wireLen=%d",
				auth, cookie, len(body), len(wire()))
		}
	})
}

func TestSimulateGRPC_NeverDowngradesAfterTLSVerifiedInRun(t *testing.T) {
	ip := optinNonLoopbackIPv4(t)
	cases := []struct {
		name         string
		bindIP       string
		fallbackHost string
		secondMode   string
	}{
		{"loopback-not-tls", "127.0.0.1", "", "not-tls"},
		{"loopback-reset", "127.0.0.1", "", "reset"},
		{"opted-in-non-loopback-not-tls", ip, ip, "not-tls"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cert := tlsCertFor(t, "payments.example.com")
			tlsSinkAddr, tlsSink := startOptinCleartextSink(t)
			clearSinkAddr, clearSink := startOptinCleartextSink(t)
			port, wire := startOptinDualPeer(t, tc.bindIP, clearSinkAddr, func(c net.Conn, first byte, n int32) {
				if n > 1 {
					if tc.secondMode == "reset" {
						resetTCPConn(c)
					} else {
						sendNonTLSResponse(c)
					}
					return
				}
				tlsSrv := tls.Server(&optinPrefixedConn{Conn: c, prefix: []byte{first}}, &tls.Config{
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

			verified := NewTLSVerifiedAddrSet()
			cfg := SimulationConfig{
				APITimeout:                5,
				ConfigHost:                tc.bindIP,
				TLSConfig:                 &tls.Config{RootCAs: cert.pool, MinVersion: tls.VersionTLS12},
				CleartextGRPCFallbackHost: tc.fallbackHost,
				TLSVerifiedAddrs:          verified,
			}
			if _, err := SimulateGRPC(context.Background(), optinHTTPSCase("payments.example.com:"+port), "set", zap.NewNop(), cfg); err != nil {
				t.Fatalf("first call over verified TLS failed: %v", err)
			}
			if auth, _, _ := tlsSink.snapshot(); auth != "Bearer recorded-secret-token" {
				t.Fatalf("first call did not reach TLS server: auth=%q", auth)
			}
			_, err := SimulateGRPC(context.Background(), optinHTTPSCase("payments.example.com:"+port), "set", zap.NewNop(), cfg)
			if err == nil || !strings.Contains(err.Error(), "TLS handshake with the app") {
				t.Fatalf("second call after verified TLS must fail closed on non-TLS bytes, got: %v", err)
			}
			auth, cookie, body := clearSink.snapshot()
			if auth != "" || cookie != "" || len(body) != 0 || len(wire()) != 0 {
				t.Fatalf("non-TLS answer after verified TLS leaked cleartext: auth=%q cookie=%q bodyLen=%d wireLen=%d",
					auth, cookie, len(body), len(wire()))
			}
		})
	}
}

func TestSimulateGRPC_NonTLSRedialFailureDoesNotPanic(t *testing.T) {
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
		_ = ln.Close()
		_, _ = c.Write([]byte("HTTP/1.1 400 Bad Request\r\n\r\n"))
		time.Sleep(50 * time.Millisecond)
		_ = c.Close()
	}()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("SimulateGRPC panicked on re-dial error: %v", r)
		}
	}()
	_, err = SimulateGRPC(context.Background(), optinHTTPSCase(addr), "set", zap.NewNop(), SimulationConfig{APITimeout: 5})
	if err == nil {
		t.Fatal("expected dial error after listener closed, got nil")
	}
	if !strings.Contains(err.Error(), "failed to dial") {
		t.Fatalf("expected dial error context, got: %v", err)
	}
	var notTLS tls.RecordHeaderError
	if !errors.As(err, &notTLS) {
		t.Fatalf("re-dial failure should wrap the triggering TLS handshake error, got: %v", err)
	}
}

// startRebindingDNS serves A records returning each IP in sequence (holding the
// last IP once exhausted) via a temporary net.DefaultResolver override.
func startRebindingDNS(t *testing.T, ips ...string) func() int32 {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	var lookups atomic.Int32
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			var msg dnsmessage.Message
			if msg.Unpack(buf[:n]) != nil || len(msg.Questions) != 1 {
				continue
			}
			q := msg.Questions[0]
			resp := dnsmessage.Message{
				Header: dnsmessage.Header{
					ID:                 msg.ID,
					Response:           true,
					Authoritative:      true,
					RecursionAvailable: true,
				},
				Questions: msg.Questions,
			}
			if q.Type == dnsmessage.TypeA {
				idx := int(lookups.Add(1)) - 1
				if idx >= len(ips) {
					idx = len(ips) - 1
				}
				var a [4]byte
				copy(a[:], net.ParseIP(ips[idx]).To4())
				resp.Answers = []dnsmessage.Resource{{
					Header: dnsmessage.ResourceHeader{
						Name:  q.Name,
						Type:  q.Type,
						Class: q.Class,
						TTL:   0,
					},
					Body: &dnsmessage.AResource{A: a},
				}}
			}
			if out, err := resp.Pack(); err == nil {
				_, _ = pc.WriteTo(out, from)
			}
		}
	}()
	old := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "udp", pc.LocalAddr().String())
		},
	}
	t.Cleanup(func() { net.DefaultResolver = old })
	return lookups.Load
}

func startPeerAtExactAddr(t *testing.T, addr, sink string, onHello func(c net.Conn, first byte, n int32)) func() []byte {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var mu sync.Mutex
	var seen []byte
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
				mu.Lock()
				seen = append(seen, first[0])
				mu.Unlock()
				up, err := net.Dial("tcp", sink)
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
	return func() []byte {
		mu.Lock()
		defer mu.Unlock()
		return append([]byte(nil), seen...)
	}
}

func startMatchedPortPeers(t *testing.T, remoteIP string, loopHello, remoteHello func(c net.Conn, first byte, n int32)) (port string, loopSink, remoteSink *optinCleartextSink, loopWire, remoteWire func() []byte) {
	t.Helper()
	loopAddr, loopSink := startOptinCleartextSink(t)
	remoteAddr, remoteSink := startOptinCleartextSink(t)
	var chosenPort string
	for i := 0; i < 20; i++ {
		l1, err := net.Listen("tcp", net.JoinHostPort(remoteIP, "0"))
		if err != nil {
			t.Fatal(err)
		}
		_, p, _ := net.SplitHostPort(l1.Addr().String())
		l2, err := net.Listen("tcp", "127.0.0.1:"+p)
		_ = l1.Close()
		if err != nil {
			continue
		}
		_ = l2.Close()
		chosenPort = p
		break
	}
	if chosenPort == "" {
		t.Fatal("failed to reserve matching ephemeral port on loopback and remote interface")
	}
	remoteWire = startPeerAtExactAddr(t, net.JoinHostPort(remoteIP, chosenPort), remoteAddr, remoteHello)
	loopWire = startPeerAtExactAddr(t, "127.0.0.1:"+chosenPort, loopAddr, loopHello)
	return chosenPort, loopSink, remoteSink, loopWire, remoteWire
}

func TestSimulateGRPC_RebindLoopbackThenRemotePinsPeerAddress(t *testing.T) {
	ip := optinNonLoopbackIPv4(t)
	modes := map[string]func(c net.Conn, _ byte, _ int32){
		"drop":    func(c net.Conn, _ byte, _ int32) { resetTCPConn(c) },
		"not-tls": func(c net.Conn, _ byte, _ int32) { sendNonTLSResponse(c) },
	}
	for name, onHello := range modes {
		t.Run(name, func(t *testing.T) {
			port, loopSink, remoteSink, _, remoteWire := startMatchedPortPeers(t, ip, onHello, func(c net.Conn, _ byte, _ int32) { resetTCPConn(c) })
			lookups := startRebindingDNS(t, "127.0.0.1", ip)
			_, err := SimulateGRPC(context.Background(), optinHTTPSCase("app.rebind.example:"+port), "set", zap.NewNop(), SimulationConfig{APITimeout: 5})
			loopAuth, _, _ := loopSink.snapshot()
			remoteAuth, _, _ := remoteSink.snapshot()
			if remoteAuth != "" || len(remoteWire()) != 0 {
				t.Fatalf("DNS rebind sent cleartext to remote address (lookups=%d): remoteAuth=%q wireLen=%d", lookups(), remoteAuth, len(remoteWire()))
			}
			if err != nil || loopAuth != "Bearer recorded-secret-token" {
				t.Fatalf("pinned loopback fallback did not reach loopback app (lookups=%d): err=%v loopAuth=%q", lookups(), err, loopAuth)
			}
		})
	}
}

func TestSimulateGRPC_RebindRemoteThenLoopbackRefusesCleartext(t *testing.T) {
	ip := optinNonLoopbackIPv4(t)
	port, loopSink, remoteSink, loopWire, remoteWire := startMatchedPortPeers(
		t,
		ip,
		func(c net.Conn, _ byte, _ int32) { resetTCPConn(c) },
		func(c net.Conn, _ byte, _ int32) { resetTCPConn(c) },
	)
	startRebindingDNS(t, ip, "127.0.0.1")
	_, err := SimulateGRPC(context.Background(), optinHTTPSCase("app.rebind.example:"+port), "set", zap.NewNop(), SimulationConfig{APITimeout: 5})
	loopAuth, _, _ := loopSink.snapshot()
	remoteAuth, _, _ := remoteSink.snapshot()
	if err == nil || loopAuth != "" || remoteAuth != "" || len(loopWire()) != 0 || len(remoteWire()) != 0 {
		t.Fatalf("remote handshake drop must not fall back to cleartext after DNS rebind: err=%v loopAuth=%q remoteAuth=%q loopWire=%d remoteWire=%d",
			err, loopAuth, remoteAuth, len(loopWire()), len(remoteWire()))
	}
}

func TestMatchesCleartextFallbackHostAndVerifiedAddrSet(t *testing.T) {
	hostCases := []struct {
		name      string
		authority string
		allowed   string
		want      bool
	}{
		{"empty-allowed", "10.0.0.5:50051", "", false},
		{"whitespace-allowed", "10.0.0.5:50051", "   ", false},
		{"exact-ipv4", "10.244.0.15:50051", "10.244.0.15", true},
		{"different-ipv4", "10.244.0.16:50051", "10.244.0.15", false},
		{"ipv4-mapped-ipv6", "[::ffff:10.244.0.15]:50051", "10.244.0.15", true},
		{"exact-ipv6-bracketed", "[2001:db8::1]:50051", "2001:db8::1", true},
		{"exact-ipv6-both-bracketed", "[2001:db8::1]:50051", "[2001:db8::1]", true},
		{"fqdn-case-and-dot", "App-Rpl.Default.Svc.Cluster.Local.:50051", "app-rpl.default.svc.cluster.local", true},
		{"fqdn-mismatch", "other.default.svc.cluster.local:50051", "app-rpl.default.svc.cluster.local", false},
		{"allowed-with-port-rejected", "10.244.0.15:50051", "10.244.0.15:50051", false},
	}
	for _, tc := range hostCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := matchesCleartextFallbackHost(tc.authority, tc.allowed); got != tc.want {
				t.Fatalf("matchesCleartextFallbackHost(%q, %q) = %v, want %v", tc.authority, tc.allowed, got, tc.want)
			}
		})
	}

	targetCases := []struct {
		name      string
		authority string
		allowed   string
		want      bool
	}{
		{"empty-allowed", "10.0.0.5:50051", "", false},
		{"bare-host-allowed-rejected", "10.0.0.5:50051", "10.0.0.5", false},
		{"exact-ipv4-port", "10.244.0.15:50051", "10.244.0.15:50051", true},
		{"same-ipv4-different-port", "10.244.0.15:50052", "10.244.0.15:50051", false},
		{"different-ipv4-same-port", "10.244.0.16:50051", "10.244.0.15:50051", false},
		{"ipv4-mapped-ipv6-same-port", "[::ffff:10.244.0.15]:50051", "10.244.0.15:50051", true},
		{"exact-ipv6-port", "[2001:db8::1]:50051", "[2001:0db8::0001]:50051", true},
		{"ipv6-different-port", "[2001:db8::1]:50052", "[2001:db8::1]:50051", false},
		{"fqdn-case-dot-default-port-80", "Staging.Example.COM.:80", "staging.example.com:80", true},
		{"prefix-host-rejected", "10.244.0.15:50051", "10.244.0.1:50051", false},
		{"zero-port-rejected", "10.244.0.15:0", "10.244.0.15:0", false},
		{"non-numeric-port-rejected", "10.244.0.15:grpc", "10.244.0.15:grpc", false},
		{"empty-host-rejected", ":50051", ":50051", false},
	}
	for _, tc := range targetCases {
		t.Run("target/"+tc.name, func(t *testing.T) {
			if got := matchesCleartextFallbackTarget(tc.authority, tc.allowed); got != tc.want {
				t.Fatalf("matchesCleartextFallbackTarget(%q, %q) = %v, want %v", tc.authority, tc.allowed, got, tc.want)
			}
		})
	}

	for _, tc := range []struct {
		in, want string
	}{
		{"192.0.2.10:50051", "192.0.2.10:50051"},
		{"staging.example.com:50051", "staging.example.com:50051"},
		{"[2001:db8::1]:50051", "[2001:db8::1]:50051"},
	} {
		if got := formatDialedHostPort(tc.in); got != tc.want {
			t.Fatalf("formatDialedHostPort(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	var nilSet *TLSVerifiedAddrSet
	nilSet.Mark("10.0.0.1:443")
	if nilSet.Has("10.0.0.1:443") {
		t.Fatal("nil TLSVerifiedAddrSet.Has returned true")
	}

	set := NewTLSVerifiedAddrSet()
	if set.Has("10.0.0.1:443") {
		t.Fatal("empty set returned true")
	}
	set.Mark("10.0.0.1:443")
	if !set.Has("10.0.0.1:443") {
		t.Fatal("marked address not found")
	}
	if set.Has("10.0.0.2:443") {
		t.Fatal("unmarked address found")
	}
}
