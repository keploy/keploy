package proxy

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/proxy/connseq"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/synhold"
	"go.keploy.io/server/v3/pkg/agent/proxy/util"
	"go.keploy.io/server/v3/pkg/agent/realdeps"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestAllowReplayBypassBlocksCloudMetadata(t *testing.T) {
	tests := []struct {
		name    string
		mode    models.Mode
		dstAddr string
		host    string
		want    bool
	}{
		{"replay_imds_v4", models.MODE_TEST, "169.254.169.254:80", "", false},
		{"replay_ecs_v4", models.MODE_TEST, "169.254.170.2:80", "", false},
		{"replay_eks_pod_id_v4", models.MODE_TEST, "169.254.170.23:80", "", false},
		{"replay_imds_v6", models.MODE_TEST, "[fd00:ec2::254]:80", "", false},
		{"replay_eks_pod_id_v6", models.MODE_TEST, "[fd00:ec2::23]:80", "", false},
		{"replay_gce_host", models.MODE_TEST, "10.0.0.1:80", "metadata.google.internal", false},
		{"replay_gce_short_host", models.MODE_TEST, "10.0.0.1:80", "metadata.goog", false},
		{"replay_dns53_aws_resolver_exempt", models.MODE_TEST, "169.254.169.253:53", "", true},
		{"replay_dns53_nodelocal_exempt", models.MODE_TEST, "169.254.20.10:53", "", true},
		{"replay_dns53_gce_exempt", models.MODE_TEST, "169.254.169.254:53", "", true},
		{"replay_vpc_lattice_v4_allowed", models.MODE_TEST, "169.254.171.10:443", "svc.vpc-lattice-svcs.us-east-1.on.aws", true},
		{"replay_vpc_lattice_v6_allowed", models.MODE_TEST, "[fd00:ec2:80::1]:443", "svc.vpc-lattice-svcs.us-east-1.on.aws", true},
		{"replay_podman_host_allowed", models.MODE_TEST, "169.254.1.2:8080", "host.containers.internal", true},
		{"replay_dns53_v6_exempt", models.MODE_TEST, "[fd00:ec2::254]:53", "", true},
		{"replay_normal_host", models.MODE_TEST, "10.0.0.1:443", "api.example.com", true},
		{"record_imds_v4", models.MODE_RECORD, "169.254.169.254:80", "", true},
		{"record_gce_host", models.MODE_RECORD, "169.254.169.254:80", "metadata.google.internal", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := allowReplayBypass(tc.mode, tc.dstAddr, tc.host); got != tc.want {
				t.Fatalf("allowReplayBypass(%q, %q, %q) = %v, want %v", tc.mode, tc.dstAddr, tc.host, got, tc.want)
			}
		})
	}
}

func TestLookUndecidedReplayBlocksCloudMetadata(t *testing.T) {
	for _, addr := range []string{"169.254.169.254:80", "[fd00:ec2::254]:80", "169.254.170.23:80"} {
		t.Run(addr, func(t *testing.T) {
			rules := []models.BypassRule{{Host: `^api\.internal$`, Port: 80}}
			p := replayProxyTo(t, "127.0.0.1:80", models.OutgoingOptions{Rules: rules})
			p.deriveMysqlPorts(nil)
			app, src := acceptedConn(t)
			defer func() { _ = app.Close() }()
			defer func() { _ = src.Close() }()

			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()

			look, err := p.lookUndecidedReplay(ctx, zap.NewNop(), src, addr, nil, 80, rules)
			if ctx.Err() != nil {
				t.Fatalf("lookUndecidedReplay(%s) waited on upstream dial until ctx expired: %v", addr, ctx.Err())
			}
			if err != nil {
				t.Fatalf("lookUndecidedReplay(%s) returned error: %v", addr, err)
			}
			if look.Dst != nil || look.Predialed != nil {
				t.Fatalf("lookUndecidedReplay(%s) unexpectedly dialed metadata endpoint: %+v", addr, look)
			}
			if look.Src != src {
				t.Fatalf("lookUndecidedReplay(%s) should return original srcConn untouched", addr)
			}
		})
	}
}

func TestHandleConnection_BlocksCloudMetadataTLSBypassInReplay(t *testing.T) {
	addr, conns, _ := acceptingServer(t, func(c net.Conn) {
		_, _ = io.WriteString(c, "LIVE\n")
		_ = c.Close()
	})
	app, src := acceptedConn(t)
	defer func() { _ = app.Close() }()

	// A bypassRule matching metadata.google.internal must NOT pass through before
	// Keploy's TLS during MODE_TEST.
	p := replayProxyTo(t, addr, models.OutgoingOptions{
		Rules: []models.BypassRule{{Host: `^metadata\.google\.internal$`}},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = p.handleConnection(ctx, src)
	}()

	client := tls.Client(app, &tls.Config{ServerName: "metadata.google.internal", InsecureSkipVerify: true}) //nolint:gosec // test client verifying MITM rather than upstream bypass
	_ = client.SetDeadline(time.Now().Add(2 * time.Second))
	_ = client.Handshake()
	_ = client.Close()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("handleConnection did not exit after client close")
	}
	if conns.Load() != 0 {
		t.Fatalf("handleConnection bypassed to live upstream %d times for SNI metadata.google.internal, want 0", conns.Load())
	}
}

func TestServeWithoutSession_BlocksCloudMetadataInReplay(t *testing.T) {
	app, src := acceptedConn(t)
	defer func() { _ = app.Close() }()
	defer func() { _ = src.Close() }()

	p := &Proxy{
		logger:            zap.NewNop(),
		agentMode:         models.MODE_TEST,
		GlobalPassthrough: true,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := p.serveWithoutSession(ctx, src, "169.254.169.254:80", nil); err != nil {
		t.Fatalf("serveWithoutSession returned error: %v", err)
	}
	if ctx.Err() != nil {
		t.Fatalf("serveWithoutSession attempted to dial 169.254.169.254:80 until ctx expiry: %v", ctx.Err())
	}
}

func TestServeReal_BlocksCloudMetadataInReplayAllowsRecord(t *testing.T) {
	srv := realServer(t)
	_, port, err := net.SplitHostPort(srv)
	if err != nil {
		t.Fatalf("SplitHostPort(%q): %v", srv, err)
	}
	loopback := []netip.Addr{netip.MustParseAddr("127.0.0.1")}

	t.Run("replay_dns_answered_gce_blocked", func(t *testing.T) {
		p := realProxy(t, []string{"metadata.google.internal:" + port}, nil)
		p.realList().book.Answered("metadata.google.internal", loopback)
		p.setSession(&agent.Session{Mode: models.MODE_TEST})
		_, accepted := realConnPair(t)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		handled, _, err := p.serveReal(ctx, accepted, srv, "", 1, realdeps.Origin{}, nil)
		if err != nil {
			t.Fatalf("serveReal returned error: %v", err)
		}
		if handled {
			t.Fatal("serveReal unexpectedly relayed DNS-mapped metadata.google.internal during MODE_TEST")
		}
	})

	t.Run("replay_needname_gce_blocked", func(t *testing.T) {
		p := realProxy(t, []string{"metadata.google.internal:" + port, "api.example.com:" + port}, map[string]string{
			"metadata.google.internal": "127.0.0.1",
			"api.example.com":          "127.0.0.1",
		})
		p.setSession(&agent.Session{Mode: models.MODE_TEST})
		app, accepted := realConnPair(t)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		done := make(chan struct {
			handled bool
			err     error
		}, 1)
		go func() {
			h, _, serr := p.serveReal(ctx, accepted, srv, "", 1, realdeps.Origin{}, nil)
			done <- struct {
				handled bool
				err     error
			}{h, serr}
		}()
		if _, err := io.WriteString(app, "GET /computeMetadata/v1/ HTTP/1.1\r\nHost: metadata.google.internal\r\n\r\n"); err != nil {
			t.Fatalf("write: %v", err)
		}
		res := <-done
		if res.err != nil {
			t.Fatalf("serveReal returned error: %v", res.err)
		}
		if res.handled {
			t.Fatal("serveReal unexpectedly relayed NeedName metadata.google.internal during MODE_TEST")
		}
	})

	t.Run("replay_ip_blocked", func(t *testing.T) {
		p := realProxy(t, []string{"169.254.169.254:80"}, nil)
		p.setSession(&agent.Session{Mode: models.MODE_TEST})
		_, accepted := realConnPair(t)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		handled, _, err := p.serveReal(ctx, accepted, "169.254.169.254:80", "", 1, realdeps.Origin{}, nil)
		if err != nil {
			t.Fatalf("serveReal returned error: %v", err)
		}
		if handled {
			t.Fatal("serveReal unexpectedly relayed 169.254.169.254:80 during MODE_TEST")
		}
	})

	t.Run("record_dns_answered_gce_allowed", func(t *testing.T) {
		p := realProxy(t, []string{"metadata.google.internal:" + port}, nil)
		p.realList().book.Answered("metadata.google.internal", loopback)
		p.setSession(&agent.Session{Mode: models.MODE_RECORD})
		app, accepted := realConnPair(t)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		done := make(chan error, 1)
		var handled bool
		go func() {
			var serr error
			handled, _, serr = p.serveReal(ctx, accepted, srv, "", 1, realdeps.Origin{}, nil)
			done <- serr
		}()
		if _, err := io.WriteString(app, "ping"); err != nil {
			t.Fatalf("write: %v", err)
		}
		if tc, ok := app.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
		got, err := io.ReadAll(app)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if err := <-done; err != nil {
			t.Fatalf("serveReal in MODE_RECORD returned error: %v", err)
		}
		if !handled || string(got) != "real:ping" {
			t.Fatalf("serveReal in MODE_RECORD handled=%v got=%q, want handled=true got=%q", handled, string(got), "real:ping")
		}
	})
}

func TestDecideHandshake_BlocksCloudMetadataInReplay(t *testing.T) {
	t.Run("global_passthrough_imds_not_predialed", func(t *testing.T) {
		p := &Proxy{logger: zap.NewNop(), GlobalPassthrough: true}
		var dialAttempts atomic.Int32
		p.onDialWhileHeld = func() { dialAttempts.Add(1) }
		p.setSession(&agent.Session{
			Mode: models.MODE_TEST,
		})
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		d := p.decideHandshake(fakeHandshakeDest{dest: ipv4Dest(t, "169.254.169.254:80")})(ctx, appEnd, proxyEnd)
		if ctx.Err() != nil {
			t.Fatalf("decideHandshake attempted to dial 169.254.169.254:80 until ctx expiry: %v", ctx.Err())
		}
		if d.Outcome != synhold.Accept || d.Keep != nil {
			t.Fatalf("decideHandshake returned %+v, want plain Accept without pre-dial", d)
		}
		if got := dialAttempts.Load(); got != 0 {
			t.Fatalf("decideHandshake called dialWhileHeld %d times for global-passthrough literal metadata 169.254.169.254:80, want 0", got)
		}
	})

	t.Run("mock_real_literal_imds_not_predialed", func(t *testing.T) {
		p := realProxy(t, []string{"169.254.169.254:80"}, nil)
		var dialAttempts atomic.Int32
		p.onDialWhileHeld = func() { dialAttempts.Add(1) }
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		d := p.decideHandshake(fakeHandshakeDest{dest: ipv4Dest(t, "169.254.169.254:80")})(ctx, appEnd, proxyEnd)
		if d.Outcome != synhold.Accept || d.Keep != nil {
			t.Fatalf("decideHandshake returned %+v, want plain Accept without pre-dial", d)
		}
		if got := dialAttempts.Load(); got != 0 {
			t.Fatalf("decideHandshake called dialWhileHeld %d times for literal metadata 169.254.169.254:80, want 0", got)
		}
	})

	t.Run("mock_real_dns_mapped_gce_not_predialed", func(t *testing.T) {
		addr, dials := listenCounting(t)
		_, port, err := net.SplitHostPort(addr)
		if err != nil {
			t.Fatalf("SplitHostPort(%q): %v", addr, err)
		}
		p := realProxy(t, []string{"metadata.google.internal:" + port}, nil)
		p.realList().book.Answered("metadata.google.internal", []netip.Addr{netip.MustParseAddr("127.0.0.1")})
		p.setSession(&agent.Session{Mode: models.MODE_TEST, Mocking: true})
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		d := p.decideHandshake(fakeHandshakeDest{dest: ipv4Dest(t, addr)})(ctx, appEnd, proxyEnd)
		if d.Outcome != synhold.Accept || d.Keep != nil {
			t.Fatalf("decideHandshake returned %+v, want plain Accept without pre-dial", d)
		}
		if dials.Load() != 0 {
			t.Fatalf("decideHandshake dialed live upstream %d times for mock.real metadata.google.internal, want 0", dials.Load())
		}
	})

	t.Run("global_passthrough_dns_mapped_gce_not_predialed", func(t *testing.T) {
		addr, dials := listenCounting(t)
		_, port, err := net.SplitHostPort(addr)
		if err != nil {
			t.Fatalf("SplitHostPort(%q): %v", addr, err)
		}
		p := realProxy(t, []string{"metadata.google.internal:" + port}, nil)
		p.GlobalPassthrough = true
		p.realList().book.Answered("metadata.google.internal", []netip.Addr{netip.MustParseAddr("127.0.0.1")})
		p.setSession(&agent.Session{Mode: models.MODE_TEST, Mocking: true})
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		d := p.decideHandshake(fakeHandshakeDest{dest: ipv4Dest(t, addr)})(ctx, appEnd, proxyEnd)
		if d.Outcome != synhold.Accept || d.Keep != nil {
			t.Fatalf("decideHandshake returned %+v, want plain Accept without pre-dial", d)
		}
		if dials.Load() != 0 {
			t.Fatalf("decideHandshake dialed live upstream %d times for GlobalPassthrough DNS-mapped metadata.google.internal, want 0", dials.Load())
		}
	})
}

func TestHandleConnection_BlocksDNSMappedMetadataGlobalPassthrough(t *testing.T) {
	for _, tc := range []struct {
		name              string
		globalPassthrough bool
		opportunisticTLS  bool
		mocking           bool
		needName          bool
		tlsBroadRule      bool
	}{
		{name: "global_passthrough", globalPassthrough: true, mocking: true},
		{name: "opportunistic_tls", opportunisticTLS: true, mocking: true},
		{name: "mocking_false", mocking: false},
		{name: "needname_global_passthrough", globalPassthrough: true, mocking: true, needName: true},
		{name: "tls_broad_bypass_rule_dns_mapped", mocking: true, tlsBroadRule: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr, conns, _ := acceptingServer(t, func(c net.Conn) {
				_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 4\r\n\r\nLIVE")
				_ = c.Close()
			})
			_, port, err := net.SplitHostPort(addr)
			if err != nil {
				t.Fatalf("SplitHostPort(%q): %v", addr, err)
			}
			app, src := acceptedConn(t)
			defer func() { _ = app.Close() }()

			opts := models.OutgoingOptions{
				OpportunisticTLSIntercept: tc.opportunisticTLS,
			}
			if tc.tlsBroadRule {
				opts.Rules = []models.BypassRule{{Host: `.*`}}
			}
			p := replayProxyTo(t, addr, opts)
			p.GlobalPassthrough = tc.globalPassthrough
			if !tc.mocking {
				sess := p.getSession()
				cp := *sess
				cp.Mocking = false
				p.setSession(&cp)
			}
			if tc.needName {
				rp := realProxy(t, []string{"metadata.google.internal:" + port, "api.example.com:" + port}, map[string]string{
					"metadata.google.internal": "127.0.0.1",
					"api.example.com":          "127.0.0.1",
				})
				p.real.Store(rp.realList())
			} else {
				rp := realProxy(t, []string{"metadata.google.internal:" + port}, nil)
				rp.realList().book.Answered("metadata.google.internal", []netip.Addr{netip.MustParseAddr("127.0.0.1")})
				p.real.Store(rp.realList())
			}

			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			done := make(chan struct{})
			go func() {
				defer close(done)
				_ = p.handleConnection(ctx, src)
			}()

			if tc.tlsBroadRule {
				client := tls.Client(app, &tls.Config{ServerName: "other.internal", InsecureSkipVerify: true}) //nolint:gosec // test client verifying DNS-mapped metadata block before pre-TLS bypass
				_ = client.SetDeadline(time.Now().Add(500 * time.Millisecond))
				_ = client.Handshake()
				_ = client.Close()
			} else {
				_, _ = io.WriteString(app, "GET /computeMetadata/v1/instance/service-accounts/default/token HTTP/1.1\r\nHost: metadata.google.internal\r\nMetadata-Flavor: Google\r\n\r\n")
				_ = app.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
				buf := make([]byte, 64)
				_, _ = app.Read(buf)
				_ = app.Close()
			}

			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("handleConnection did not exit after client close")
			}
			if conns.Load() != 0 {
				t.Fatalf("handleConnection (%s) bypassed to live upstream %d times for DNS-mapped metadata.google.internal, want 0", tc.name, conns.Load())
			}
		})
	}
}

func TestHandleConnection_BlocksMetadataPostTLSAndServerFirstBypass(t *testing.T) {
	t.Run("plain_tcp_broad_bypass_rule_dns_mapped", func(t *testing.T) {
		addr, conns, _ := acceptingServer(t, func(c net.Conn) {
			_, _ = io.WriteString(c, "PONG\r\n")
			_ = c.Close()
		})
		_, portStr, err := net.SplitHostPort(addr)
		if err != nil {
			t.Fatalf("split %q: %v", addr, err)
		}
		portNum, err := strconv.Atoi(portStr)
		if err != nil {
			t.Fatalf("parse port %q: %v", portStr, err)
		}

		app, src := acceptedConn(t)
		p := replayProxyTo(t, addr, models.OutgoingOptions{
			Mocking: true,
			Rules:   []models.BypassRule{{Host: ".*", Port: uint(portNum)}},
		})
		rp := realProxy(t, []string{"metadata.google.internal:" + portStr}, nil)
		rp.realList().book.Answered("metadata.google.internal", []netip.Addr{netip.MustParseAddr("127.0.0.1")})
		p.real.Store(rp.realList())

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = p.handleConnection(ctx, src)
		}()

		_, _ = io.WriteString(app, "PING\r\n")
		_ = app.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		buf := make([]byte, 32)
		_, _ = app.Read(buf)
		_ = app.Close()

		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("handleConnection did not exit after client close")
		}
		if conns.Load() != 0 {
			t.Fatalf("handleConnection plain TCP broad bypass rule dialed live upstream %d times for DNS-mapped metadata, want 0", conns.Load())
		}
	})

	t.Run("mysql_port_broad_bypass_rule_dns_mapped", func(t *testing.T) {
		addr, conns, _ := acceptingServer(t, func(c net.Conn) {
			_, _ = io.WriteString(c, "greeting")
			_ = c.Close()
		})
		_, portStr, err := net.SplitHostPort(addr)
		if err != nil {
			t.Fatalf("split %q: %v", addr, err)
		}
		portNum, err := strconv.Atoi(portStr)
		if err != nil {
			t.Fatalf("parse port %q: %v", portStr, err)
		}

		app, src := acceptedConn(t)
		p := replayProxyTo(t, addr, models.OutgoingOptions{
			Mocking:    true,
			MysqlPorts: []uint32{uint32(portNum)},
			Rules:      []models.BypassRule{{Host: ".*", Port: uint(portNum)}},
		})
		rp := realProxy(t, []string{"metadata.google.internal:" + portStr}, nil)
		rp.realList().book.Answered("metadata.google.internal", []netip.Addr{netip.MustParseAddr("127.0.0.1")})
		p.real.Store(rp.realList())

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = p.handleConnection(ctx, src)
		}()

		_, _ = io.WriteString(app, "hello")
		_ = app.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		buf := make([]byte, 32)
		_, _ = app.Read(buf)
		_ = app.Close()

		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("handleConnection did not exit after client close")
		}
		if conns.Load() != 0 {
			t.Fatalf("handleConnection MySQL-port broad bypass rule dialed live upstream %d times for DNS-mapped metadata, want 0", conns.Load())
		}
	})

	t.Run("warn_once_per_destination_with_next_step", func(t *testing.T) {
		core, logs := observer.New(zapcore.WarnLevel)
		p := &Proxy{logger: zap.New(core)}
		p.warnMetadataReplayBlockedOnce(context.Background(), "169.254.169.254:80")
		p.warnMetadataReplayBlockedOnce(context.Background(), "169.254.169.254:80")
		p.warnMetadataReplayBlockedOnce(context.Background(), "secret-internal-alias.corp.example:80")
		entries := logs.All()
		if len(entries) != 2 {
			t.Fatalf("expected 2 warn-once entries (1 per unique destination), got %d", len(entries))
		}
		for _, e := range entries {
			dest, _ := e.ContextMap()["destination"].(string)
			if strings.Contains(dest, "secret-internal-alias") {
				t.Fatalf("warn entry logged raw hostname %q; expected HostLogName", dest)
			}
			ns, _ := e.ContextMap()["next_step"].(string)
			if !strings.Contains(ns, "metadata endpoints are answered from mocks during replay") {
				t.Fatalf("warn entry missing expected next_step, got %q", ns)
			}
		}
	})
}

type predialRemoteConn struct {
	net.Conn
	remote  net.Addr
	written atomic.Int64
	closed  atomic.Bool
}

func (c *predialRemoteConn) RemoteAddr() net.Addr { return c.remote }
func (c *predialRemoteConn) Write(p []byte) (int, error) {
	c.written.Add(int64(len(p)))
	return c.Conn.Write(p)
}
func (c *predialRemoteConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

// TestHandleConnection_PredialedMetadataBlockedBehindNonMetadataHost verifies
// in normal CI (no netns required) that serveConnection stamps
// WithBlockMetadataDials on parserCtx before dialing, refusing a pre-dialed
// connection whose RemoteAddr is 169.254.169.254 even when dstAddr is a
// non-metadata address, and surfacing the refusal as warn-once without an
// error-level log.
func TestHandleConnection_PredialedMetadataBlockedBehindNonMetadataHost(t *testing.T) {
	app, src := acceptedConn(t)
	defer func() { _ = app.Close() }()

	core, logs := observer.New(zapcore.WarnLevel)
	p := replayProxyTo(t, "203.0.113.10:80", models.OutgoingOptions{})
	p.logger = zap.New(core)
	p.GlobalPassthrough = true

	upClient, upServer := net.Pipe()
	copyDone := make(chan struct{})
	go func() {
		defer close(copyDone)
		_, _ = io.Copy(io.Discard, upServer)
	}()
	t.Cleanup(func() {
		_ = upClient.Close()
		_ = upServer.Close()
		<-copyDone
	})
	stub := &predialRemoteConn{
		Conn:   upClient,
		remote: &net.TCPAddr{IP: net.ParseIP("169.254.169.254"), Port: 80},
	}
	end, ok := clientEnd(src.RemoteAddr())
	if !ok {
		t.Fatalf("clientEnd(%v) failed", src.RemoteAddr())
	}
	p.predials.put(end, util.NewPredialed("203.0.113.10:80", connseq.NewUpstream(stub)))

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = p.handleConnection(ctx, src)
	}()

	_, _ = io.WriteString(app, "GET /latest/meta-data/ HTTP/1.1\r\nHost: api.example.com\r\n\r\n")
	_ = app.Close()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("handleConnection did not return")
	}

	if n := stub.written.Load(); n != 0 {
		t.Fatalf("handleConnection wrote %d bytes to pre-dialed metadata conn behind non-metadata dstAddr, want 0", n)
	}
	if !stub.closed.Load() {
		t.Fatal("pre-dialed metadata conn was not closed")
	}
	if errs := logs.FilterLevelExact(zapcore.ErrorLevel).Len(); errs != 0 {
		t.Fatalf("expected 0 Error-level logs on dial-layer metadata refusal, got %d: %v", errs, logs.FilterLevelExact(zapcore.ErrorLevel).All())
	}
	if warns := logs.FilterLevelExact(zapcore.WarnLevel).Len(); warns != 1 {
		t.Fatalf("expected 1 Warn-level warn-once log on dial-layer metadata refusal, got %d", warns)
	}
}

// TestMetadataWarnOnceOnlyWhenLiveEgressWouldHavePassed verifies that
// warnMetadataReplayBlockedOnce is silent when no live-egress setting or rule
// would have passed the metadata destination through, and warns once when a
// live-egress setting would have passed it through.
func TestMetadataWarnOnceOnlyWhenLiveEgressWouldHavePassed(t *testing.T) {
	const metaWarnMsg = "cloud metadata endpoint is not passed through during replay"

	t.Run("no_session_without_global_passthrough_silent", func(t *testing.T) {
		core, logs := observer.New(zapcore.WarnLevel)
		p := &Proxy{
			logger:            zap.New(core),
			agentMode:         models.MODE_TEST,
			GlobalPassthrough: false,
		}
		app, src := net.Pipe()
		t.Cleanup(func() { _ = app.Close(); _ = src.Close() })
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = p.serveWithoutSession(ctx, src, "169.254.169.254:80", nil)
		if warns := logs.FilterMessage(metaWarnMsg).Len(); warns != 0 {
			t.Fatalf("expected 0 metadata warnings when GlobalPassthrough=false in no_session, got %d", warns)
		}
	})

	t.Run("no_session_with_global_passthrough_warns_once", func(t *testing.T) {
		core, logs := observer.New(zapcore.WarnLevel)
		p := &Proxy{
			logger:            zap.New(core),
			agentMode:         models.MODE_TEST,
			GlobalPassthrough: true,
		}
		for i := 0; i < 2; i++ {
			app, src := net.Pipe()
			t.Cleanup(func() { _ = app.Close(); _ = src.Close() })
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = p.serveWithoutSession(ctx, src, "169.254.169.254:80", nil)
			cancel()
		}
		if warns := logs.FilterMessage(metaWarnMsg).Len(); warns != 1 {
			t.Fatalf("expected 1 metadata warning across 2 calls when GlobalPassthrough=true in no_session, got %d", warns)
		}
	})

	t.Run("mock_real_non_matching_rule_silent", func(t *testing.T) {
		core, logs := observer.New(zapcore.WarnLevel)
		rp := realProxy(t, []string{"10.0.0.5:5432"}, nil)
		rp.logger = zap.New(core)
		app, src := net.Pipe()
		t.Cleanup(func() { _ = app.Close(); _ = src.Close() })
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		handled, blocked, _, err := rp.serveRealChecked(ctx, models.MODE_TEST, src, "169.254.169.254:80", "", 1, realdeps.Origin{}, nil)
		if err != nil || handled || blocked {
			t.Fatalf("serveRealChecked(non-matching metadata) = (%v, %v, %v), want (false, false, nil)", handled, blocked, err)
		}
		if warns := logs.FilterMessage(metaWarnMsg).Len(); warns != 0 {
			t.Fatalf("expected 0 metadata warnings when mock.real would not have passed destination through, got %d", warns)
		}
	})

	t.Run("http_parser_err_metadata_dial_blocked_warns_once_without_error", func(t *testing.T) {
		app, src := acceptedConn(t)
		defer func() { _ = app.Close() }()

		core, logs := observer.New(zapcore.WarnLevel)
		p := replayProxyTo(t, "203.0.113.10:80", models.OutgoingOptions{})
		p.logger = zap.New(core)
		// Register a minimal parser that returns util.ErrMetadataDialBlocked
		// from MockOutgoing (the exact error decodeHTTP/passOneCallThrough
		// returns when DialUpstream refuses a resolved metadata target).
		p.Integrations = map[integrations.IntegrationType]integrations.Integrations{
			integrations.HTTP: &stubErrMetadataIntegration{},
		}
		p.integrationsPriority = []ParserPriority{{Priority: 100, ParserType: integrations.HTTP}}

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = p.handleConnection(ctx, src)
		}()

		_, _ = io.WriteString(app, "GET /latest/meta-data/ HTTP/1.1\r\nHost: imds-alias.test\r\n\r\n")
		_ = app.Close()

		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("handleConnection did not return")
		}

		if errs := logs.FilterLevelExact(zapcore.ErrorLevel).Len(); errs != 0 {
			t.Fatalf("expected 0 Error-level logs when parser returns ErrMetadataDialBlocked, got %d: %v", errs, logs.FilterLevelExact(zapcore.ErrorLevel).All())
		}
		if warns := logs.FilterMessage(metaWarnMsg).Len(); warns != 1 {
			t.Fatalf("expected 1 metadata warn-once log when parser returns ErrMetadataDialBlocked, got %d", warns)
		}
	})
}

type stubErrMetadataIntegration struct{}

func (*stubErrMetadataIntegration) MatchType(_ context.Context, _ []byte) bool { return true }

func (*stubErrMetadataIntegration) RecordOutgoing(_ context.Context, _ *integrations.RecordSession) error {
	return nil
}

func (*stubErrMetadataIntegration) MockOutgoing(_ context.Context, _ net.Conn, _ *models.ConditionalDstCfg, _ integrations.MockMemDb, _ models.OutgoingOptions) error {
	return fmt.Errorf("dial upstream: %w", util.ErrMetadataDialBlocked)
}

func (*stubErrMetadataIntegration) MockNoise() mocknoise.Adapter { return nil }
