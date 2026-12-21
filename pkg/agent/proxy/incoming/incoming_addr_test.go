package proxy

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/internal/testnet"
	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils/bindaddr"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func reserveFreePort(t *testing.T, addr bindaddr.SpecificAddr) uint16 {
	t.Helper()
	ln, err := bindaddr.ListenTCP(context.Background(), addr, 0)
	if err != nil {
		t.Fatalf("reserveFreePort(%s): %v", addr, err)
	}
	port := uint16(ln.Addr().(*net.TCPAddr).Port)
	_ = ln.Close()
	return port
}

func startOKUpstream(t *testing.T) uint16 {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return uint16(ln.Addr().(*net.TCPAddr).Port)
}

func httpGetOK(addr string) error {
	c := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{DisableKeepAlives: true, Proxy: nil}}
	resp, err := c.Get("http://" + addr + "/ok")
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(b) != "ok" {
		return fmt.Errorf("status %d body %q", resp.StatusCode, b)
	}
	return nil
}

func eventuallyHTTPGetOK(addr string, d time.Duration) error {
	deadline := time.Now().Add(d)
	var err error
	for time.Now().Before(deadline) {
		if err = httpGetOK(addr); err == nil {
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return err
}

func findBindableNonLoopbackV4() string {
	ifs, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, ifc := range ifs {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok || ipn.IP.To4() == nil || ipn.IP.IsLoopback() || ipn.IP.IsLinkLocalUnicast() {
				continue
			}
			ip := ipn.IP.String()
			if ln, err := net.Listen("tcp4", net.JoinHostPort(ip, "0")); err == nil {
				_ = ln.Close()
				return ip
			}
		}
	}
	return ""
}

func TestStartIngressOnAddrsBindsExactAddrOnly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pm := New(zap.NewNop(), nil, &config.Config{})
	hook := newGoTCPIngressHook(pm)

	t.Run("loopback v4 binds 127.0.0.1 only never wildcard", func(t *testing.T) {
		origPort := reserveFreePort(t, bindaddr.Loopback4())
		newPort := reserveFreePort(t, bindaddr.Loopback4())
		appAddr := bindaddr.AppAddr{Kind: bindaddr.AppBindV4, Addr: netip.AddrFrom4([4]byte{127, 0, 0, 1})}
		if err := hook.StartIngressOnAddrs(ctx, origPort, newPort, []bindaddr.AppAddr{appAddr}); err != nil {
			t.Fatalf("StartIngressOnAddrs: %v", err)
		}
		defer func() { _ = hook.StopIngress(origPort) }()

		hook.mu.Lock()
		st := hook.forwarders[origPort]
		hook.mu.Unlock()
		if st == nil {
			t.Fatalf("no forwarder state recorded for port %d", origPort)
		}
		st.mu.Lock()
		if len(st.listeners) != 1 {
			st.mu.Unlock()
			t.Fatalf("listener count = %d, want 1 (127.0.0.1 only)", len(st.listeners))
		}
		ln := st.listeners[appAddr]
		st.mu.Unlock()
		if ln == nil {
			t.Fatalf("missing listener for %s", appAddr)
		}
		ta := ln.Addr().(*net.TCPAddr)
		if !ta.IP.Equal(net.IPv4(127, 0, 0, 1)) {
			t.Fatalf("listener IP = %s, want 127.0.0.1 (must never widen to 0.0.0.0)", ta.IP)
		}

		// Duplicate address event is a clean no-op.
		if err := hook.StartIngressOnAddrs(ctx, origPort, newPort, []bindaddr.AppAddr{appAddr}); err != nil {
			t.Fatalf("duplicate StartIngressOnAddrs: %v", err)
		}
		st.mu.Lock()
		cnt := len(st.listeners)
		st.mu.Unlock()
		if cnt != 1 {
			t.Fatalf("listener count after dup = %d, want 1", cnt)
		}
	})

	t.Run("nginx pattern 0.0.0.0 then [::] V6ONLY=1 adds second listener on same port", func(t *testing.T) {
		probe6, err := bindaddr.ListenTCP(ctx, bindaddr.Loopback6(), 0)
		if err != nil {
			t.Skipf("IPv6 unavailable in test environment: %v", err)
		}
		_ = probe6.Close()

		origPort := reserveFreePort(t, bindaddr.Loopback4())
		newPort := reserveFreePort(t, bindaddr.Loopback4())
		v4Any := bindaddr.AppAddr{Kind: bindaddr.AppBindV4, Addr: netip.IPv4Unspecified()}
		v6Any := bindaddr.AppAddr{Kind: bindaddr.AppBindV6, Addr: netip.IPv6Unspecified()}

		if err := hook.StartIngressOnAddrs(ctx, origPort, newPort, []bindaddr.AppAddr{v4Any}); err != nil {
			t.Fatalf("first StartIngressOnAddrs(0.0.0.0): %v", err)
		}
		defer func() { _ = hook.StopIngress(origPort) }()

		if err := hook.StartIngressOnAddrs(ctx, origPort, newPort, []bindaddr.AppAddr{v6Any}); err != nil {
			t.Fatalf("second StartIngressOnAddrs([::] V6ONLY): %v", err)
		}
		hook.mu.Lock()
		st := hook.forwarders[origPort]
		hook.mu.Unlock()
		st.mu.Lock()
		gotCount := len(st.listeners)
		st.mu.Unlock()
		if gotCount != 2 {
			t.Fatalf("nginx listener count = %d, want 2 (0.0.0.0 + [::] V6ONLY)", gotCount)
		}
	})

	t.Run("ListenForIngressEvents forwards APP_BIND_V6_UNKNOWN (BindKind 7) with WARN", func(t *testing.T) {
		probe6, err := bindaddr.ListenTCP(ctx, bindaddr.Loopback6(), 0)
		if err != nil {
			t.Skipf("IPv6 unavailable in test environment: %v", err)
		}
		_ = probe6.Close()

		core, logs := observer.New(zapcore.WarnLevel)
		events := make(chan models.IngressEvent, 1)
		hooks := holdingHooks{fakePortHolder: &fakePortHolder{}, events: events}
		pmKind7 := New(zap.New(core), hooks, &config.Config{})

		appPort := startOKUpstream(t)
		origPort := uint16(testnet.ReservedPort(t))
		subCtx, subCancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { pmKind7.ListenForIngressEvents(subCtx); close(done) }()
		t.Cleanup(func() { subCancel(); close(events); <-done })

		events <- models.IngressEvent{PID: 123, Family: 10, OrigAppPort: origPort, NewAppPort: appPort, BindKind: 7}

		deadline := time.Now().Add(5 * time.Second)
		for {
			pmKind7.mu.Lock()
			_, active := pmKind7.active[origPort]
			pmKind7.mu.Unlock()
			if active {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("no forwarder started for BindKind 7 on port %d; logs: %v", origPort, logs.All())
			}
			time.Sleep(10 * time.Millisecond)
		}

		p := strconv.Itoa(int(origPort))
		if err := eventuallyHTTPGetOK(net.JoinHostPort("127.0.0.1", p), 5*time.Second); err != nil {
			t.Fatalf("BindKind 7 IPv4 loopback forward failed: %v", err)
		}
		if err := eventuallyHTTPGetOK(net.JoinHostPort("::1", p), 5*time.Second); err != nil {
			t.Fatalf("BindKind 7 IPv6 loopback forward failed: %v", err)
		}
		if logs.FilterLevelExact(zapcore.WarnLevel).FilterMessageSnippet("indeterminate IPV6_V6ONLY").Len() != 1 {
			t.Fatalf("expected 1 WARN log for BindKind 7 fallback, got %v", logs.All())
		}
		if errs := logs.FilterLevelExact(zapcore.ErrorLevel).All(); len(errs) != 0 {
			t.Fatalf("unexpected ERROR logs for BindKind 7: %v", errs)
		}
	})

	t.Run("ListenForIngressEvents fails closed on unknown non-zero bind kind", func(t *testing.T) {
		core, logs := observer.New(zap.ErrorLevel)
		events := make(chan models.IngressEvent)
		hooks := holdingHooks{fakePortHolder: &fakePortHolder{}, events: events}
		pmErr := New(zap.New(core), hooks, &config.Config{})

		origPort := uint16(testnet.ReservedPort(t))
		sentinelPort := uint16(testnet.ReservedPort(t))
		appPort := startOKUpstream(t)

		subCtx, subCancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			pmErr.ListenForIngressEvents(subCtx)
			close(done)
		}()
		t.Cleanup(func() { subCancel(); close(events); <-done })

		events <- models.IngressEvent{PID: 123, Family: 10, OrigAppPort: origPort, NewAppPort: appPort, BindKind: 99}
		// Send a valid sentinel event on a separate port over the unbuffered
		// channel so we know the watcher has finished handling BindKind 99
		// while still running (before StopAll clears pmErr.active).
		var lo4 [16]byte
		copy(lo4[:4], []byte{127, 0, 0, 1})
		events <- models.IngressEvent{PID: 123, Family: 2, OrigAppPort: sentinelPort, NewAppPort: appPort, BindKind: 4, BindAddr: lo4}

		deadline := time.Now().Add(5 * time.Second)
		for {
			pmErr.mu.Lock()
			_, sentinelActive := pmErr.active[sentinelPort]
			pmErr.mu.Unlock()
			if sentinelActive {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("sentinel forwarder on port %d did not start; logs: %v", sentinelPort, logs.All())
			}
			time.Sleep(10 * time.Millisecond)
		}

		if logs.FilterMessageSnippet("missing valid bind address").Len() != 1 {
			t.Fatalf("expected 1 fail-closed error log, got %d: %v", logs.Len(), logs.All())
		}
		pmErr.mu.Lock()
		_, origActive := pmErr.active[origPort]
		activeCount := len(pmErr.active)
		pmErr.mu.Unlock()
		if origActive || activeCount != 1 {
			t.Fatalf("unexpected active forwarders for BindKind 99 (origActive=%v, total=%d, want false/1)", origActive, activeCount)
		}
		p := strconv.Itoa(int(origPort))
		if c, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", p), 500*time.Millisecond); err == nil {
			_ = c.Close()
			t.Fatalf("port %d accepted IPv4 connections after BindKind 99 event", origPort)
		}
		if c, err := net.DialTimeout("tcp6", net.JoinHostPort("::1", p), 500*time.Millisecond); err == nil {
			_ = c.Close()
			t.Fatalf("port %d accepted IPv6 connections after BindKind 99 event", origPort)
		}
	})

	t.Run("AppBindV6Dual downgraded beside AppBindV4 still targets IPv4 loopback", func(t *testing.T) {
		v4Any := bindaddr.AppAddr{Kind: bindaddr.AppBindV4, Addr: netip.IPv4Unspecified()}
		v6Dual := bindaddr.AppAddr{Kind: bindaddr.AppBindV6Dual, Addr: netip.IPv6Unspecified()}
		v6Only := bindaddr.AppAddr{Kind: bindaddr.AppBindV6, Addr: netip.IPv6Unspecified()}
		if got := forwardTargetAddr(v4Any, 9001); got != "127.0.0.1:9001" {
			t.Fatalf("forwardTargetAddr(v4Any) = %q, want 127.0.0.1:9001", got)
		}
		if got := forwardTargetAddr(v6Dual, 9001); got != "127.0.0.1:9001" {
			t.Fatalf("forwardTargetAddr(v6Dual) = %q, want 127.0.0.1:9001", got)
		}
		if got := forwardTargetAddr(v6Only, 9001); got != "[::1]:9001" {
			t.Fatalf("forwardTargetAddr(v6Only) = %q, want [::1]:9001", got)
		}
	})
}

type legacyPeerBindEvents struct {
	agent.Hooks
	ch chan models.IngressEvent
}

func (h legacyPeerBindEvents) WatchBindEvents(context.Context) (<-chan models.IngressEvent, error) {
	return h.ch, nil
}

// TestLegacyPeerEventWithoutBindKindKeepsLegacyForwarder ensures that an older
// peer sending only PID/Family/OrigAppPort/NewAppPort (BindKind == 0, as
// enterprise macOS/Windows hooks emit before bind-address propagation) keeps
// the exact legacy forwarder: IPv4 wildcard (0.0.0.0:P) plus best-effort IPv6
// ([::]:P), forwarding calls to 127.0.0.1:NewAppPort.
func TestLegacyPeerEventWithoutBindKindKeepsLegacyForwarder(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	ch := make(chan models.IngressEvent, 1)
	pm := New(zap.New(core), legacyPeerBindEvents{ch: ch}, &config.Config{})

	appPort := startOKUpstream(t)
	orig := uint16(testnet.ReservedPort(t))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { pm.ListenForIngressEvents(ctx); close(done) }()
	t.Cleanup(func() { cancel(); close(ch); <-done })

	// AF_INET, as older peer shims send it: no BindKind, no BindAddr.
	ch <- models.IngressEvent{PID: 4242, Family: 2, OrigAppPort: orig, NewAppPort: appPort}

	deadline := time.Now().Add(5 * time.Second)
	for {
		pm.mu.Lock()
		_, active := pm.active[orig]
		pm.mu.Unlock()
		if active {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no forwarder for port %d after legacy peer bind event; ERRORs: %v",
				orig, logs.FilterLevelExact(zapcore.ErrorLevel).All())
		}
		time.Sleep(10 * time.Millisecond)
	}

	p := strconv.Itoa(int(orig))
	if err := eventuallyHTTPGetOK(net.JoinHostPort("127.0.0.1", p), 5*time.Second); err != nil {
		t.Fatalf("legacy peer IPv4 loopback failed: %v", err)
	}
	// IPv4 wildcard: a non-loopback address of this host reaches the app too.
	if ip := findBindableNonLoopbackV4(); ip != "" {
		if err := eventuallyHTTPGetOK(net.JoinHostPort(ip, p), 5*time.Second); err != nil {
			t.Fatalf("legacy peer IPv4 wildcard via %s failed: %v (legacy forwarder listened on 0.0.0.0)", ip, err)
		}
	}
	// IPv6: the legacy forwarder also listened on [::] (v6only) and forwarded to 127.0.0.1.
	if l6, err := net.Listen("tcp6", "[::1]:0"); err == nil {
		_ = l6.Close()
		if err := eventuallyHTTPGetOK(net.JoinHostPort("::1", p), 5*time.Second); err != nil {
			t.Fatalf("legacy peer IPv6 loopback failed: %v (legacy forwarder listened on [::])", err)
		}
	}
	// The forwarder holds the IPv4 wildcard itself: nobody else can bind 0.0.0.0:orig.
	if l, err := net.Listen("tcp4", net.JoinHostPort("0.0.0.0", p)); err == nil {
		_ = l.Close()
		t.Fatalf("0.0.0.0:%s was free: legacy forwarder did not hold the IPv4 wildcard", p)
	}
	for _, e := range logs.FilterLevelExact(zapcore.ErrorLevel).All() {
		t.Errorf("unexpected ERROR log: %s %v", e.Message, e.Context)
	}
	for _, e := range logs.All() {
		if strings.Contains(e.Message, "refusing") {
			t.Errorf("unexpected refusal logged: %s", e.Message)
		}
	}
}
