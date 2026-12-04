package pkg

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"strings"
	"testing"

	"go.uber.org/zap"
)

// The named host is compared with the host the call is sent to, whole: one
// that a replaceWith rule moves a call away from, or whose text is only the
// start of the target's, names another host.
func TestSimulateGRPC_NamedHostIsTheHostDialed(t *testing.T) {
	ip := optinNonLoopbackIPv4(t)
	for name, cfg := range map[string]SimulationConfig{
		"test.host is the named host, replaceWith sends the call elsewhere": {
			ConfigHost: "172.31.253.2", CleartextGRPCFallbackHost: "172.31.253.2",
			URLReplacements: map[string]string{"payments.example.com": ip},
		},
		"the named host is the start of the target": {
			ConfigHost: ip, CleartextGRPCFallbackHost: ip[:len(ip)-1],
		},
	} {
		t.Run(name, func(t *testing.T) {
			sinkAddr, sink := startOptinCleartextSink(t)
			port, wire := startOptinDualPeer(t, ip, sinkAddr, func(c net.Conn, _ byte, _ int32) { sendNonTLSResponse(c) })
			cfg.APITimeout = 5
			_, err := SimulateGRPC(context.Background(), optinHTTPSCase("payments.example.com:"+port), "set", zap.NewNop(), cfg)
			auth, _, _ := sink.snapshot()
			if err == nil || !strings.Contains(err.Error(), "TLS handshake with the app") || auth != "" || len(wire()) != 0 {
				t.Fatalf("want the handshake's error and nothing sent in cleartext, got err=%v, %d cleartext bytes", err, len(wire()))
			}
		})
	}
}

// A handshake that verified the peer's certificate counts for the rest of the
// run though the peer then chose HTTP/1.1, which fails that call.
func TestSimulateGRPC_AVerifiedHandshakeWithoutHTTP2StillCounts(t *testing.T) {
	ip := optinNonLoopbackIPv4(t)
	cert := tlsCertFor(t, "payments.example.com")
	sinkAddr, sink := startOptinCleartextSink(t)
	port, wire := startOptinDualPeer(t, ip, sinkAddr, func(c net.Conn, first byte, n int32) {
		if n > 1 {
			sendNonTLSResponse(c)
			return
		}
		srv := tls.Server(&optinPrefixedConn{Conn: c, prefix: []byte{first}}, &tls.Config{Certificates: []tls.Certificate{cert.tls}, NextProtos: []string{"http/1.1"}})
		_, _ = io.Copy(io.Discard, srv)
		_ = srv.Close()
	})
	cfg := SimulationConfig{
		APITimeout: 5, ConfigHost: ip, CleartextGRPCFallbackHost: ip, TLSVerifiedAddrs: NewTLSVerifiedAddrSet(),
		TLSConfig: &tls.Config{RootCAs: cert.pool, NextProtos: []string{"h2", "http/1.1"}},
	}
	if _, err := SimulateGRPC(context.Background(), optinHTTPSCase("payments.example.com:"+port), "set", zap.NewNop(), cfg); err == nil || !strings.Contains(err.Error(), "not HTTP/2") {
		t.Fatalf("first call: want the app's choice of HTTP/1.1 said, got %v", err)
	}
	_, err := SimulateGRPC(context.Background(), optinHTTPSCase("payments.example.com:"+port), "set", zap.NewNop(), cfg)
	auth, _, _ := sink.snapshot()
	if err == nil || auth != "" || len(wire()) != 0 {
		t.Fatalf("second call: want the handshake's error and nothing sent in cleartext, got err=%v, %d cleartext bytes", err, len(wire()))
	}
}
