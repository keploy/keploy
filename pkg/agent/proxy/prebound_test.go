package proxy

import (
	"context"
	"fmt"
	"net"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/miekg/dns"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/neterr"
	"go.keploy.io/server/v3/utils/bindaddr"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/sync/errgroup"
)

func holdTCPPort(t *testing.T) (uint32, net.Listener) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp4 127.0.0.1:0: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return uint32(ln.Addr().(*net.TCPAddr).Port), ln
}

func holdUDPPort(t *testing.T) (uint32, net.PacketConn) {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen udp4 127.0.0.1:0: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	return uint32(pc.LocalAddr().(*net.UDPAddr).Port), pc
}

func assertTCPPortHeld(t *testing.T, port uint32) {
	t.Helper()
	ln, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
	if err == nil {
		_ = ln.Close()
		t.Fatalf("TCP port %d was NOT held open (check-then-bind window!)", port)
	}
	if !neterr.IsAddrInUse(err) {
		t.Fatalf("expected EADDRINUSE on held TCP port %d, got: %v", port, err)
	}
}

func assertUDPPortHeld(t *testing.T, port uint32) {
	t.Helper()
	pc, err := net.ListenPacket("udp4", fmt.Sprintf("127.0.0.1:%d", port))
	if err == nil {
		_ = pc.Close()
		t.Fatalf("UDP port %d was NOT held open (check-then-bind window!)", port)
	}
	if !neterr.IsAddrInUse(err) {
		t.Fatalf("expected EADDRINUSE on held UDP port %d, got: %v", port, err)
	}
}

func TestPreBindPortsKeepsFreePortsAndHoldsSockets(t *testing.T) {
	// Bind ephemeral ports then release them just to choose free port numbers
	// for this test; if another process grabs one in between, PreBindPorts
	// still succeeds (just moves), so assert holding regardless.
	core, logs := observer.New(zapcore.WarnLevel)
	pb, err := PreBindPorts(context.Background(), zap.New(core), 0, 0, 0, false)
	if err != nil {
		t.Fatalf("PreBindPorts(0, 0): %v", err)
	}
	if pb.ProxyPort == 0 || pb.DNSPort == 0 || pb.ProxyPort == pb.DNSPort {
		pb.CloseUnused()
		t.Fatalf("unexpected bound ports: proxy=%d dns=%d", pb.ProxyPort, pb.DNSPort)
	}
	if logs.Len() != 0 {
		pb.CloseUnused()
		t.Fatalf("expected 0 warnings for desired=0, got %v", logs.All())
	}

	assertTCPPortHeld(t, pb.ProxyPort)
	assertTCPPortHeld(t, pb.DNSPort)
	assertUDPPortHeld(t, pb.DNSPort)

	// Releasing unused sockets must close every bound fd.
	proxyPort, dnsPort := pb.ProxyPort, pb.DNSPort
	pb.CloseUnused()

	if ln, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", proxyPort)); err == nil {
		_ = ln.Close()
	} else if neterr.IsAddrInUse(err) {
		// Another process could theoretically claim it right after CloseUnused,
		// so only check that CloseUnused is idempotent and cleared fields.
		t.Logf("proxy port %d reused immediately after close: %v", proxyPort, err)
	}
	if pb.TakeProxyListener() != nil {
		t.Fatal("TakeProxyListener returned non-nil after CloseUnused")
	}
	if u, ln := pb.TakeDNSSockets(); u != nil || ln != nil {
		t.Fatalf("TakeDNSSockets returned (%v, %v) after CloseUnused; want nil, nil", u, ln)
	}
	_ = dnsPort
}

func TestPreBindPortsMovesOffTakenAndConflictingPorts(t *testing.T) {
	t.Run("proxy taken over TCP", func(t *testing.T) {
		takenProxy, _ := holdTCPPort(t)
		agentPort, _ := holdTCPPort(t)
		core, logs := observer.New(zapcore.WarnLevel)

		pb, err := PreBindPorts(context.Background(), zap.New(core), takenProxy, 0, agentPort, false)
		if err != nil {
			t.Fatalf("PreBindPorts: %v", err)
		}
		defer pb.CloseUnused()

		if pb.ProxyPort == takenProxy || pb.ProxyPort == agentPort || pb.ProxyPort == pb.DNSPort {
			t.Fatalf("proxy=%d dns=%d agent=%d taken=%d", pb.ProxyPort, pb.DNSPort, agentPort, takenProxy)
		}
		assertTCPPortHeld(t, pb.ProxyPort)
		assertTCPPortHeld(t, pb.DNSPort)
		assertUDPPortHeld(t, pb.DNSPort)
		if logs.Len() != 1 || !strings.Contains(logs.All()[0].Message, fmt.Sprintf("the proxy's port %d is taken", takenProxy)) {
			t.Fatalf("expected 1 proxy-moved warning naming port %d, got %v", takenProxy, logs.All())
		}
	})

	t.Run("DNS taken over TCP", func(t *testing.T) {
		takenDNS, _ := holdTCPPort(t)
		agentPort, _ := holdTCPPort(t)
		core, logs := observer.New(zapcore.WarnLevel)

		pb, err := PreBindPorts(context.Background(), zap.New(core), 0, takenDNS, agentPort, false)
		if err != nil {
			t.Fatalf("PreBindPorts: %v", err)
		}
		defer pb.CloseUnused()

		if pb.DNSPort == takenDNS || pb.DNSPort == agentPort || pb.DNSPort == pb.ProxyPort {
			t.Fatalf("proxy=%d dns=%d agent=%d taken=%d", pb.ProxyPort, pb.DNSPort, agentPort, takenDNS)
		}
		assertTCPPortHeld(t, pb.ProxyPort)
		assertTCPPortHeld(t, pb.DNSPort)
		assertUDPPortHeld(t, pb.DNSPort)
		if logs.Len() != 1 || !strings.Contains(logs.All()[0].Message, fmt.Sprintf("the DNS server's port %d is taken", takenDNS)) {
			t.Fatalf("expected 1 DNS-moved warning naming port %d, got %v", takenDNS, logs.All())
		}
	})

	t.Run("DNS taken over UDP alone", func(t *testing.T) {
		takenUDP, _ := holdUDPPort(t)
		agentPort, _ := holdTCPPort(t)
		core, logs := observer.New(zapcore.WarnLevel)

		pb, err := PreBindPorts(context.Background(), zap.New(core), 0, takenUDP, agentPort, false)
		if err != nil {
			t.Fatalf("PreBindPorts: %v", err)
		}
		defer pb.CloseUnused()

		if pb.DNSPort == takenUDP || pb.DNSPort == agentPort || pb.DNSPort == pb.ProxyPort {
			t.Fatalf("proxy=%d dns=%d agent=%d takenUDP=%d", pb.ProxyPort, pb.DNSPort, agentPort, takenUDP)
		}
		assertUDPPortHeld(t, pb.DNSPort)
		assertTCPPortHeld(t, pb.DNSPort)
		if logs.Len() != 1 || !strings.Contains(logs.All()[0].Message, fmt.Sprintf("the DNS server's port %d is taken", takenUDP)) {
			t.Fatalf("expected 1 DNS-moved warning naming port %d, got %v", takenUDP, logs.All())
		}
	})

	t.Run("proxy and DNS equal keeps proxy and moves DNS", func(t *testing.T) {
		// Pick an actually-free port by binding & releasing on a fresh pb first.
		seed, err := PreBindPorts(context.Background(), zap.NewNop(), 0, 0, 0, false)
		if err != nil {
			t.Fatal(err)
		}
		shared := seed.ProxyPort
		seed.CloseUnused()

		pb, err := PreBindPorts(context.Background(), zap.NewNop(), shared, shared, 0, false)
		if err != nil {
			t.Fatalf("PreBindPorts: %v", err)
		}
		defer pb.CloseUnused()

		if pb.ProxyPort == pb.DNSPort {
			t.Fatalf("proxy and DNS collided on port %d", pb.ProxyPort)
		}
		assertTCPPortHeld(t, pb.ProxyPort)
		assertTCPPortHeld(t, pb.DNSPort)
		assertUDPPortHeld(t, pb.DNSPort)
	})

	t.Run("proxy or DNS equal to agentPort moves off agentPort", func(t *testing.T) {
		// Pick an unbound port to act as agentPort (not yet bound by agent HTTP server).
		seed, err := PreBindPorts(context.Background(), zap.NewNop(), 0, 0, 0, false)
		if err != nil {
			t.Fatal(err)
		}
		agentPort := seed.ProxyPort
		seed.CloseUnused()

		pb, err := PreBindPorts(context.Background(), zap.NewNop(), agentPort, agentPort, agentPort, false)
		if err != nil {
			t.Fatalf("PreBindPorts: %v", err)
		}
		defer pb.CloseUnused()

		if pb.ProxyPort == agentPort || pb.DNSPort == agentPort || pb.ProxyPort == pb.DNSPort {
			t.Fatalf("proxy=%d dns=%d collided with agentPort=%d", pb.ProxyPort, pb.DNSPort, agentPort)
		}
	})

	t.Run("skipProxyListener binds DNS only", func(t *testing.T) {
		pb, err := PreBindPorts(context.Background(), zap.NewNop(), 16789, 0, 0, true)
		if err != nil {
			t.Fatalf("PreBindPorts(skipProxyListener=true): %v", err)
		}
		defer pb.CloseUnused()

		if pb.TakeProxyListener() != nil {
			t.Fatal("expected nil proxy listener when skipProxyListener=true")
		}
		if pb.DNSPort == 0 {
			t.Fatal("expected non-zero DNS port")
		}
		assertTCPPortHeld(t, pb.DNSPort)
		assertUDPPortHeld(t, pb.DNSPort)
	})
}

// TestPreBindPortsConcurrentDefaultPortsNeverCollide launches N concurrent
// callers targeting the exact same default proxy and DNS ports behind a
// barrier. Because each caller binds and holds its sockets atomically, all N
// succeed on the first attempt with mutually-disjoint ports and zero TOCTOU
// window.
func TestPreBindPortsConcurrentDefaultPortsNeverCollide(t *testing.T) {
	const workers = 16
	const desiredProxy, desiredDNS uint32 = 16789, 26789

	start := make(chan struct{})
	results := make([]*PreBoundSockets, workers)
	errs := make([]error, workers)

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			results[idx], errs[idx] = PreBindPorts(context.Background(), zap.NewNop(), desiredProxy, desiredDNS, 0, false)
		}(i)
	}
	close(start)
	wg.Wait()

	t.Cleanup(func() {
		for _, pb := range results {
			pb.CloseUnused()
		}
	})

	seenProxy := make(map[uint32]int, workers)
	seenDNS := make(map[uint32]int, workers)
	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("worker %d failed: %v", i, errs[i])
		}
		pb := results[i]
		if prev, dup := seenProxy[pb.ProxyPort]; dup {
			t.Fatalf("workers %d and %d both got proxy port %d", prev, i, pb.ProxyPort)
		}
		seenProxy[pb.ProxyPort] = i
		if prev, dup := seenDNS[pb.DNSPort]; dup {
			t.Fatalf("workers %d and %d both got DNS port %d", prev, i, pb.DNSPort)
		}
		seenDNS[pb.DNSPort] = i
	}
	for p, w := range seenProxy {
		if dw, overlap := seenDNS[p]; overlap {
			t.Fatalf("worker %d proxy port %d overlaps worker %d DNS port", w, p, dw)
		}
	}
}

// TestPreBindPortsHandedToStartProxyServesWithoutRebind proves that a Proxy
// without SetPortMover (the macOS/Windows native path) starts cleanly on
// pre-bound sockets even when the originally configured ports are taken, and
// serves both TCP proxy connections and UDP/TCP DNS queries on those exact
// pre-bound sockets without closing or re-binding them.
func TestPreBindPortsHandedToStartProxyServesWithoutRebind(t *testing.T) {
	takenProxy, _ := holdTCPPort(t)
	takenDNS, _ := holdUDPPort(t)

	pb, err := PreBindPorts(context.Background(), zap.NewNop(), takenProxy, takenDNS, 0, false)
	if err != nil {
		t.Fatalf("PreBindPorts: %v", err)
	}
	defer pb.CloseUnused()

	cfg := &config.Config{
		ProxyPort: pb.ProxyPort,
		DNSPort:   pb.DNSPort,
	}
	p := New(zap.NewNop(), nil, cfg)
	// Explicitly NO SetPortMover — matches macOS/Windows hooks.
	// Skip CA install in this unit test by stubbing setupCAForApp.
	origCA := setupCAForApp
	setupCAForApp = func(context.Context, *zap.Logger, bool, int, string) error { return nil }
	t.Cleanup(func() { setupCAForApp = origCA })

	g, gctx := errgroup.WithContext(context.Background())
	ctx, cancel := context.WithCancel(gctx)
	ctx = context.WithValue(ctx, models.ErrGroupKey, g)
	ctx = WithPreBoundSockets(ctx, pb)
	defer func() {
		cancel()
		_ = g.Wait()
	}()

	if err := p.StartProxy(ctx, agent.ProxyOptions{DNSIPv4Addr: "127.0.0.1"}); err != nil {
		t.Fatalf("StartProxy with PreBoundSockets failed: %v", err)
	}

	// Verify the pre-bound proxy listener is actively accepting connections.
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", pb.ProxyPort), 2*time.Second)
	if err != nil {
		t.Fatalf("dial pre-bound proxy port %d: %v", pb.ProxyPort, err)
	}
	_ = conn.Close()

	// Verify the pre-bound DNS server answers both UDP and TCP queries.
	for _, network := range []string{"udp", "tcp"} {
		c := &dns.Client{Net: network, Timeout: 2 * time.Second}
		m := new(dns.Msg)
		m.SetQuestion("localhost.", dns.TypeA)
		resp, _, err := c.Exchange(m, fmt.Sprintf("127.0.0.1:%d", pb.DNSPort))
		if err != nil {
			t.Fatalf("%s DNS query on pre-bound port %d failed: %v", network, pb.DNSPort, err)
		}
		if resp.Rcode != dns.RcodeSuccess || len(resp.Answer) == 0 {
			t.Fatalf("%s DNS answer on port %d: rcode=%d answers=%d", network, pb.DNSPort, resp.Rcode, len(resp.Answer))
		}
	}
}

// ephemeralFloorForTest returns the OS ephemeral port floor:
// /proc/sys/net/ipv4/ip_local_port_range on Linux (falling back to 32768 if
// unreadable), and IANA's 49152 on macOS and Windows.
func ephemeralFloorForTest() uint32 {
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		return preBindDynamicLo
	}
	if b, err := os.ReadFile("/proc/sys/net/ipv4/ip_local_port_range"); err == nil {
		if fields := strings.Fields(string(b)); len(fields) >= 1 {
			if lo, err := strconv.ParseUint(fields[0], 10, 16); err == nil && lo > 0 {
				return uint32(lo)
			}
		}
	}
	return 32768
}

// TestPreBindPortsMovedPortsStayInEphemeralRange verifies that when PreBindPorts
// moves off a taken port, it draws from the OS ephemeral range via ":0" rather
// than scanning 1024-65535 and landing on well-known application/database ports
// (3000, 5432, 8080, etc.).
func TestPreBindPortsMovedPortsStayInEphemeralRange(t *testing.T) {
	takenProxy, _ := holdTCPPort(t)
	takenDNS, _ := holdUDPPort(t)

	minEphemeral := ephemeralFloorForTest()

	const draws = 16
	held := make([]*PreBoundSockets, 0, draws)
	t.Cleanup(func() {
		for _, pb := range held {
			pb.CloseUnused()
		}
	})
	for i := 0; i < draws; i++ {
		pb, err := PreBindPorts(context.Background(), zap.NewNop(), takenProxy, takenDNS, 0, false)
		if err != nil {
			t.Fatalf("draw %d: PreBindPorts: %v", i, err)
		}
		held = append(held, pb)
		if pb.ProxyPort < minEphemeral {
			t.Fatalf("draw %d: moved proxy port %d is below ephemeral floor %d", i, pb.ProxyPort, minEphemeral)
		}
		if pb.DNSPort < minEphemeral {
			t.Fatalf("draw %d: moved DNS port %d is below ephemeral floor %d", i, pb.DNSPort, minEphemeral)
		}
	}
}

type stubTCPListener struct {
	port   uint32
	closed bool
}

func (l *stubTCPListener) Accept() (net.Conn, error) { return nil, net.ErrClosed }
func (l *stubTCPListener) Close() error              { l.closed = true; return nil }
func (l *stubTCPListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(l.port)}
}

type stubUDPConn struct {
	net.PacketConn
	port   uint32
	closed bool
}

func (c *stubUDPConn) Close() error { c.closed = true; return nil }
func (c *stubUDPConn) LocalAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(c.port)}
}

// TestPreBindFreeDNSRetriesOnTCPConflictAndFallsBackToTCPFirst verifies that
// preBindFreeDNSWith holds skipped ":0" sockets until the loop finishes (so
// the OS advances past conflicts), closes every discarded socket, and switches
// to TCP ":0" first when UDP ":0" hits a contiguous TCP-busy/excluded run.
func TestPreBindFreeDNSRetriesOnTCPConflictAndFallsBackToTCPFirst(t *testing.T) {
	t.Run("UDP first retries past held and TCP-busy ports without leaking", func(t *testing.T) {
		udpSeq := []uint32{50001, 50002, 50003}
		udpIdx := 0
		var openedUDP []*stubUDPConn
		udpListen := func(_, addr string) (net.PacketConn, error) {
			if addr != "127.0.0.1:0" {
				t.Fatalf("unexpected explicit UDP bind %q in UDP-first path", addr)
			}
			p := udpSeq[udpIdx]
			udpIdx++
			c := &stubUDPConn{port: p}
			openedUDP = append(openedUDP, c)
			return c, nil
		}
		tcpListen := func(_ context.Context, _, addr string) (net.Listener, error) {
			if addr == "127.0.0.1:50002" {
				return nil, syscall.EADDRINUSE
			}
			if addr == "127.0.0.1:50003" {
				return &stubTCPListener{port: 50003}, nil
			}
			t.Fatalf("unexpected TCP bind %q", addr)
			return nil, nil
		}

		pc, ln, port, err := preBindFreeDNSWith(context.Background(), udpListen, tcpListen, 50001)
		if err != nil {
			t.Fatalf("preBindFreeDNSWith: %v", err)
		}
		if port != 50003 || pc == nil || ln == nil {
			t.Fatalf("got port=%d pc=%v ln=%v; want 50003 with live sockets", port, pc, ln)
		}
		// Discarded UDP sockets (50001 held, 50002 TCP-busy) must be closed;
		// the winning socket (50003) must remain open.
		if !openedUDP[0].closed || !openedUDP[1].closed || openedUDP[2].closed {
			t.Fatalf("UDP socket close states = [%v %v %v]; want [true true false]",
				openedUDP[0].closed, openedUDP[1].closed, openedUDP[2].closed)
		}
	})

	t.Run("falls back to TCP first when UDP cursor is stuck in TCP-busy block", func(t *testing.T) {
		var nextUDP uint32 = 51000
		var openedUDP []*stubUDPConn
		udpListen := func(_, addr string) (net.PacketConn, error) {
			if addr == "127.0.0.1:0" {
				p := nextUDP
				nextUDP++
				c := &stubUDPConn{port: p}
				openedUDP = append(openedUDP, c)
				return c, nil
			}
			if addr == "127.0.0.1:52002" {
				return &stubUDPConn{port: 52002}, nil
			}
			return nil, syscall.EADDRINUSE
		}
		tcpSeq := []uint32{52001, 52002}
		tcpIdx := 0
		var openedTCP []*stubTCPListener
		tcpListen := func(_ context.Context, _, addr string) (net.Listener, error) {
			if addr == "127.0.0.1:0" {
				p := tcpSeq[tcpIdx]
				tcpIdx++
				l := &stubTCPListener{port: p}
				openedTCP = append(openedTCP, l)
				return l, nil
			}
			// Every UDP-first candidate is busy on TCP.
			return nil, syscall.EADDRINUSE
		}

		pc, ln, port, err := preBindFreeDNSWith(context.Background(), udpListen, tcpListen)
		if err != nil {
			t.Fatalf("preBindFreeDNSWith: %v", err)
		}
		if port != 52002 || pc == nil || ln == nil {
			t.Fatalf("got port=%d pc=%v ln=%v; want 52002", port, pc, ln)
		}
		for i, c := range openedUDP {
			if !c.closed {
				t.Fatalf("discarded UDP-first socket %d (port %d) leaked open", i, c.port)
			}
		}
		if !openedTCP[0].closed || openedTCP[1].closed {
			t.Fatalf("TCP-first socket close states = [%v %v]; want [true false]",
				openedTCP[0].closed, openedTCP[1].closed)
		}
	})
}

func TestVerifyTargetsCoveredRefusesUncovered(t *testing.T) {
	v4 := bindaddr.Loopback4()
	v6 := bindaddr.Loopback6()
	other, err := bindaddr.ParseSpecific("10.0.0.5")
	if err != nil {
		t.Fatal(err)
	}

	// Missing required IPv4/non-v6 proxy target must fail closed.
	err = verifyTargetsCovered("proxy", []bindaddr.SpecificAddr{v4, other}, false, []bindaddr.SpecificAddr{v4})
	if err == nil || !strings.Contains(err.Error(), "10.0.0.5") {
		t.Fatalf("expected uncovered proxy target error naming 10.0.0.5, got %v", err)
	}

	// Missing required IPv6 proxy target when optionalV6=false must fail closed.
	err = verifyTargetsCovered("proxy", []bindaddr.SpecificAddr{v4, v6}, false, []bindaddr.SpecificAddr{v4})
	if err == nil || !strings.Contains(err.Error(), "::1") {
		t.Fatalf("expected uncovered required IPv6 proxy target error, got %v", err)
	}

	// Missing IPv6 proxy target when optionalV6=true is allowed (v6 disabled host).
	if err := verifyTargetsCovered("proxy", []bindaddr.SpecificAddr{v4, v6}, true, []bindaddr.SpecificAddr{v4}); err != nil {
		t.Fatalf("unexpected error for optional IPv6 target: %v", err)
	}

	// Missing required DNS target must fail closed.
	err = verifyTargetsCovered("DNS", []bindaddr.SpecificAddr{v4, other}, false, []bindaddr.SpecificAddr{v4})
	if err == nil || !strings.Contains(err.Error(), "10.0.0.5") {
		t.Fatalf("expected uncovered DNS target error naming 10.0.0.5, got %v", err)
	}
}

func TestPreBindMovesWholeAddressSetOnV6PortConflict(t *testing.T) {
	// Skip only if IPv6 loopback itself is unavailable in this environment.
	v6Holder, err := bindaddr.ListenTCP(context.Background(), bindaddr.Loopback6(), 0)
	if err != nil {
		if bindaddr.IsIPv6Unavailable(err) {
			t.Skipf("IPv6 loopback unavailable: %v", err)
		}
		t.Fatalf("bind IPv6 holder: %v", err)
	}
	defer func() { _ = v6Holder.Close() }()
	conflictPort := uint32(v6Holder.Addr().(*net.TCPAddr).Port)

	// Hold ONLY [::1]:conflictPort (127.0.0.1:conflictPort is free). Even with
	// optionalV6=true, preBindProxyTargets must NOT swallow EADDRINUSE on [::1]
	// and drop v6; it must move the whole address set to a port free on both
	// 127.0.0.1 and ::1.
	addrs := []bindaddr.SpecificAddr{bindaddr.Loopback4(), bindaddr.Loopback6()}
	ln, boundPort, boundAddrs, err := preBindProxyTargets(context.Background(), zap.NewNop(), addrs, true, conflictPort, 0, 0)
	if err != nil {
		t.Fatalf("preBindProxyTargets failed: %v", err)
	}
	defer func() { _ = ln.Close() }()
	if boundPort == conflictPort {
		t.Fatalf("expected proxy to move off v6-conflicted port %d, stayed on %d (bound=%v)", conflictPort, boundPort, boundAddrs)
	}
	if len(boundAddrs) != 2 {
		t.Fatalf("expected both 127.0.0.1 and ::1 bound after moving off conflicted port, got %v", boundAddrs)
	}
}

func TestPreBindDNSTargetsMovesOnV6PortConflict(t *testing.T) {
	for _, proto := range []string{"udp6", "tcp6"} {
		t.Run(proto, func(t *testing.T) {
			var conflictPort uint32
			if proto == "udp6" {
				c, err := bindaddr.ListenPacket(context.Background(), bindaddr.Loopback6(), 0)
				if err != nil {
					if bindaddr.IsIPv6Unavailable(err) {
						t.Skipf("IPv6 loopback unavailable: %v", err)
					}
					t.Fatalf("bind IPv6 UDP holder: %v", err)
				}
				defer func() { _ = c.Close() }()
				conflictPort = uint32(c.LocalAddr().(*net.UDPAddr).Port)
			} else {
				ln, err := bindaddr.ListenTCP(context.Background(), bindaddr.Loopback6(), 0)
				if err != nil {
					if bindaddr.IsIPv6Unavailable(err) {
						t.Skipf("IPv6 loopback unavailable: %v", err)
					}
					t.Fatalf("bind IPv6 TCP holder: %v", err)
				}
				defer func() { _ = ln.Close() }()
				conflictPort = uint32(ln.Addr().(*net.TCPAddr).Port)
			}

			addrs := []bindaddr.SpecificAddr{bindaddr.Loopback4(), bindaddr.Loopback6()}
			pc4, pc6, ln4, ln6, boundPort, boundAddrs, err := preBindDNSTargets(context.Background(), zap.NewNop(), addrs, true, conflictPort, 0, 0)
			if err != nil {
				t.Fatalf("preBindDNSTargets failed: %v", err)
			}
			defer func() {
				_ = pc4.Close()
				_ = ln4.Close()
				if pc6 != nil {
					_ = pc6.Close()
				}
				if ln6 != nil {
					_ = ln6.Close()
				}
			}()
			if boundPort == conflictPort {
				t.Fatalf("expected DNS to move off %s-conflicted port %d, stayed on %d (bound=%v)", proto, conflictPort, boundPort, boundAddrs)
			}
			if pc6 == nil || ln6 == nil || len(boundAddrs) != 2 {
				t.Fatalf("expected both IPv4 and IPv6 DNS bound after moving off %s conflict, got pc6=%v ln6=%v bound=%v", proto, pc6, ln6, boundAddrs)
			}
		})
	}
}

type stubRedirectDestInfo struct {
	agent.DestInfo
	targets agent.RedirectTargets
}

func (s *stubRedirectDestInfo) RedirectTargets() agent.RedirectTargets {
	return s.targets
}

func TestProxyStartRejectsUncoveredPreBoundProxyTarget(t *testing.T) {
	v4 := bindaddr.Loopback4()
	other, err := bindaddr.ParseSpecific("10.0.0.5")
	if err != nil {
		t.Fatal(err)
	}
	preLn, err := bindaddr.ListenTCP(context.Background(), v4, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = preLn.Close() }()

	p := &Proxy{
		logger: zap.NewNop(),
		DestInfo: &stubRedirectDestInfo{
			targets: agent.RedirectTargets{
				Proxy:      []bindaddr.SpecificAddr{v4, other},
				DNS:        []bindaddr.SpecificAddr{v4},
				OptionalV6: true,
			},
		},
	}
	pb := &PreBoundSockets{
		proxyLn:      preLn,
		ProxyPort:    uint32(preLn.Addr().(*net.TCPAddr).Port),
		ProxyTargets: []bindaddr.SpecificAddr{v4},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ctx = WithPreBoundSockets(ctx, pb)
	ready := make(chan error, 1)
	err = p.start(ctx, ready)
	if err == nil || !strings.Contains(err.Error(), "10.0.0.5") {
		t.Fatalf("Proxy.start with uncovered pre-bound proxy targets: got err=%v, want error naming 10.0.0.5", err)
	}
	// Listener must have been closed when rejected.
	if _, aerr := preLn.Accept(); aerr == nil {
		t.Fatalf("expected rejected pre-bound proxy listener to be closed")
	}
}

func TestProxyBindDNSRejectsUncoveredPreBoundTarget(t *testing.T) {
	v4 := bindaddr.Loopback4()
	other, err := bindaddr.ParseSpecific("10.0.0.5")
	if err != nil {
		t.Fatal(err)
	}
	var pc4 net.PacketConn
	var ln4 net.Listener
	var port uint16
	for attempt := 0; attempt < 32; attempt++ {
		pc, perr := bindaddr.ListenPacket(context.Background(), v4, 0)
		if perr != nil {
			t.Fatal(perr)
		}
		p := uint16(pc.LocalAddr().(*net.UDPAddr).Port)
		ln, lerr := bindaddr.ListenTCP(context.Background(), v4, p)
		if lerr == nil {
			pc4, ln4, port = pc, ln, p
			break
		}
		_ = pc.Close()
	}
	if pc4 == nil || ln4 == nil {
		t.Fatal("could not reserve a loopback port free on both UDP and TCP")
	}
	defer func() { _ = pc4.Close() }()
	defer func() { _ = ln4.Close() }()

	p := &Proxy{
		logger: zap.NewNop(),
		DestInfo: &stubRedirectDestInfo{
			targets: agent.RedirectTargets{
				Proxy:      []bindaddr.SpecificAddr{v4},
				DNS:        []bindaddr.SpecificAddr{v4, other},
				OptionalV6: true,
			},
		},
	}
	pb := &PreBoundSockets{
		dnsUDP:     pc4,
		dnsTCP:     ln4,
		DNSPort:    uint32(port),
		DNSTargets: []bindaddr.SpecificAddr{v4},
	}
	ctx := WithPreBoundSockets(context.Background(), pb)
	_, _, _, _, err = p.bindDNS(ctx)
	if err == nil || !strings.Contains(err.Error(), "10.0.0.5") {
		t.Fatalf("Proxy.bindDNS with uncovered pre-bound DNS targets: got err=%v, want error naming 10.0.0.5", err)
	}
	if _, aerr := ln4.Accept(); aerr == nil {
		t.Fatalf("expected rejected pre-bound DNS TCP listener to be closed")
	}
}

func TestBindDNSFailsOnIPv6AddrInUseWhenOptional(t *testing.T) {
	for _, proto := range []string{"udp6", "tcp6"} {
		t.Run(proto, func(t *testing.T) {
			var conflictPort uint32
			if proto == "udp6" {
				c, err := bindaddr.ListenPacket(context.Background(), bindaddr.Loopback6(), 0)
				if err != nil {
					if bindaddr.IsIPv6Unavailable(err) {
						t.Skipf("IPv6 loopback unavailable: %v", err)
					}
					t.Fatalf("bind IPv6 UDP holder: %v", err)
				}
				defer func() { _ = c.Close() }()
				conflictPort = uint32(c.LocalAddr().(*net.UDPAddr).Port)
			} else {
				ln, err := bindaddr.ListenTCP(context.Background(), bindaddr.Loopback6(), 0)
				if err != nil {
					if bindaddr.IsIPv6Unavailable(err) {
						t.Skipf("IPv6 loopback unavailable: %v", err)
					}
					t.Fatalf("bind IPv6 TCP holder: %v", err)
				}
				defer func() { _ = ln.Close() }()
				conflictPort = uint32(ln.Addr().(*net.TCPAddr).Port)
			}

			// OptionalV6=true (!needV6), fixed p.DNSPort=conflictPort, no port mover:
			// bindDNS must fail closed with EADDRINUSE rather than silently dropping IPv6.
			p := &Proxy{
				logger:  zap.NewNop(),
				DNSPort: conflictPort,
				DestInfo: &stubRedirectDestInfo{
					targets: agent.DefaultLoopbackTargets(),
				},
			}
			pc4, pc6, ln4, ln6, err := p.bindDNS(context.Background())
			if err == nil {
				if pc4 != nil {
					_ = pc4.Close()
				}
				if pc6 != nil {
					_ = pc6.Close()
				}
				if ln4 != nil {
					_ = ln4.Close()
				}
				if ln6 != nil {
					_ = ln6.Close()
				}
				t.Fatalf("bindDNS with %s conflict on port %d succeeded (swallowed IPv6 EADDRINUSE)", proto, conflictPort)
			}
		})
	}
}

func TestProxyListenDropsUnwrapsMultiListener(t *testing.T) {
	ln1, err := bindaddr.ListenTCP(context.Background(), bindaddr.Loopback4(), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln1.Close() }()
	ln2, err := bindaddr.ListenTCP(context.Background(), bindaddr.Loopback4(), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln2.Close() }()
	ml, err := bindaddr.NewMultiListener(ln1, ln2)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ml.Close() }()

	p := &Proxy{logger: zap.NewNop()}
	p.noteMark(ml, nil)
	drops, err := p.ListenDrops()
	if err != nil {
		t.Fatalf("Proxy.ListenDrops() on marked *bindaddr.MultiListener failed: %v", err)
	}
	if drops.Listener != 0 {
		t.Fatalf("unexpected non-zero drops on idle MultiListener: %+v", drops)
	}
}

func TestPreBindDNSTargetsRetriesEphemeralOnV6Conflict(t *testing.T) {
	v6Holder, err := bindaddr.ListenTCP(context.Background(), bindaddr.Loopback6(), 0)
	if err != nil {
		if bindaddr.IsIPv6Unavailable(err) {
			t.Skipf("IPv6 loopback unavailable: %v", err)
		}
		t.Fatalf("bind IPv6 TCP holder: %v", err)
	}
	defer func() { _ = v6Holder.Close() }()
	conflictPort := uint32(v6Holder.Addr().(*net.TCPAddr).Port)

	attempts := 0
	var sawConflictInHeld bool
	freeDNS := func(ctx context.Context, udpListen udpListenFunc, tcpListen tcpListenFunc, held ...uint32) (net.PacketConn, net.Listener, uint32, error) {
		attempts++
		if attempts == 1 {
			pc, ln, berr := bindDNSPair(ctx, udpListen, tcpListen, conflictPort)
			if berr != nil {
				t.Skipf("127.0.0.1:%d busy concurrently: %v", conflictPort, berr)
			}
			return pc, ln, conflictPort, nil
		}
		for _, h := range held {
			if h == conflictPort {
				sawConflictInHeld = true
			}
		}
		return preBindFreeDNSWith(ctx, udpListen, tcpListen, held...)
	}

	addrs := []bindaddr.SpecificAddr{bindaddr.Loopback4(), bindaddr.Loopback6()}
	pc4, pc6, ln4, ln6, boundPort, boundAddrs, err := preBindDNSTargetsWith(context.Background(), zap.NewNop(), addrs, true, 0, 0, 0, freeDNS)
	if err != nil {
		t.Fatalf("preBindDNSTargetsWith failed: %v", err)
	}
	defer func() {
		_ = pc4.Close()
		_ = ln4.Close()
		if pc6 != nil {
			_ = pc6.Close()
		}
		if ln6 != nil {
			_ = ln6.Close()
		}
	}()
	if attempts < 2 {
		t.Fatalf("expected >=2 attempts after IPv6 conflict on ephemeral port %d, got %d", conflictPort, attempts)
	}
	if !sawConflictInHeld {
		t.Fatalf("expected conflictPort %d to be appended to held on retry", conflictPort)
	}
	if boundPort == conflictPort || pc6 == nil || ln6 == nil || len(boundAddrs) != 2 {
		t.Fatalf("expected retry to bind fresh dual-stack port != %d, got port=%d pc6=%v ln6=%v addrs=%v", conflictPort, boundPort, pc6, ln6, boundAddrs)
	}
}

func TestBindEphemeralDNSRetriesOnIPv6AddrInUseWhenOptional(t *testing.T) {
	t.Run("udp6 conflict retries instead of dropping IPv6", func(t *testing.T) {
		// Check IPv6 loopback availability first.
		probe, err := bindaddr.ListenPacket(context.Background(), bindaddr.Loopback6(), 0)
		if err != nil {
			if bindaddr.IsIPv6Unavailable(err) {
				t.Skipf("IPv6 loopback unavailable: %v", err)
			}
			t.Fatalf("probe IPv6 loopback: %v", err)
		}
		_ = probe.Close()

		v6Attempts := 0
		p := &Proxy{
			logger:  zap.NewNop(),
			DNSPort: 0,
			DestInfo: &stubRedirectDestInfo{
				targets: agent.DefaultLoopbackTargets(),
			},
			listenDNSPacket: func(ctx context.Context, network, addr string, fa agent.DNSSlotFilterAttacher) (net.PacketConn, error) {
				if network == "udp6" {
					v6Attempts++
					if v6Attempts == 1 {
						return nil, syscall.EADDRINUSE
					}
				}
				return listenFilteredDNSPacket(ctx, network, addr, fa)
			},
		}
		pc4, pc6, ln4, ln6, err := p.bindDNS(context.Background())
		if err != nil {
			t.Fatalf("bindDNS(ephemeral, udp6 conflict): %v", err)
		}
		defer func() {
			_ = pc4.Close()
			_ = ln4.Close()
			if pc6 != nil {
				_ = pc6.Close()
			}
			if ln6 != nil {
				_ = ln6.Close()
			}
		}()
		if v6Attempts < 2 {
			t.Fatalf("expected udp6 conflict to retry (>=2 attempts), got %d", v6Attempts)
		}
		if pc6 == nil || ln6 == nil {
			t.Fatalf("expected both IPv6 UDP and TCP bound after udp6 retry, got pc6=%v ln6=%v", pc6, ln6)
		}
	})

	t.Run("tcp6 conflict retries instead of dropping IPv6", func(t *testing.T) {
		v6Holder, err := bindaddr.ListenTCP(context.Background(), bindaddr.Loopback6(), 0)
		if err != nil {
			if bindaddr.IsIPv6Unavailable(err) {
				t.Skipf("IPv6 loopback unavailable: %v", err)
			}
			t.Fatalf("bind IPv6 TCP holder: %v", err)
		}
		defer func() { _ = v6Holder.Close() }()
		conflictPort := v6Holder.Addr().(*net.TCPAddr).Port

		v4Attempts := 0
		p := &Proxy{
			logger:  zap.NewNop(),
			DNSPort: 0,
			DestInfo: &stubRedirectDestInfo{
				targets: agent.DefaultLoopbackTargets(),
			},
			listenDNSPacket: func(ctx context.Context, network, addr string, fa agent.DNSSlotFilterAttacher) (net.PacketConn, error) {
				if network == "udp4" {
					v4Attempts++
					if v4Attempts == 1 {
						host, _, _ := net.SplitHostPort(addr)
						c, berr := listenFilteredDNSPacket(ctx, network, net.JoinHostPort(host, strconv.Itoa(conflictPort)), fa)
						if berr != nil {
							t.Skipf("127.0.0.1:%d busy concurrently: %v", conflictPort, berr)
						}
						return c, nil
					}
				}
				return listenFilteredDNSPacket(ctx, network, addr, fa)
			},
		}
		pc4, pc6, ln4, ln6, err := p.bindDNS(context.Background())
		if err != nil {
			t.Fatalf("bindDNS(ephemeral, tcp6 conflict): %v", err)
		}
		defer func() {
			_ = pc4.Close()
			_ = ln4.Close()
			if pc6 != nil {
				_ = pc6.Close()
			}
			if ln6 != nil {
				_ = ln6.Close()
			}
		}()
		if v4Attempts < 2 {
			t.Fatalf("expected tcp6 conflict on port %d to retry (>=2 attempts), got %d", conflictPort, v4Attempts)
		}
		if int(p.DNSPort) == conflictPort || pc6 == nil || ln6 == nil {
			t.Fatalf("expected retry to move off tcp6 conflict %d and bind IPv6, got port=%d pc6=%v ln6=%v", conflictPort, p.DNSPort, pc6, ln6)
		}
	})
}
