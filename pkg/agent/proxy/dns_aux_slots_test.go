package proxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/miekg/dns"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/neterr"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/sync/errgroup"
)

type fakeDNSSlotSetter struct {
	mu      sync.Mutex
	v4Ports []uint32
	v6Ports []uint32
	setErr  error
	cleared atomic.Int32
}

func (f *fakeDNSSlotSetter) SetDNSSlotPorts(v4Ports, v6Ports []uint32) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.setErr != nil {
		return f.setErr
	}
	f.v4Ports = append([]uint32(nil), v4Ports...)
	f.v6Ports = append([]uint32(nil), v6Ports...)
	return nil
}

func (f *fakeDNSSlotSetter) ClearDNSSlotPorts() {
	f.cleared.Add(1)
}

type fakeFilteredDNSSlotSetter struct {
	fakeDNSSlotSetter
	attachCalls atomic.Int32
	attachErr   error
	onAttach    func(rc syscall.RawConn) error
}

func (f *fakeFilteredDNSSlotSetter) AttachDNSSlotFilter(rc syscall.RawConn) error {
	f.attachCalls.Add(1)
	if f.onAttach != nil {
		if err := f.onAttach(rc); err != nil {
			return err
		}
	}
	return f.attachErr
}

type fakeProxyAddrDestInfo struct {
	agent.DestInfo
	ip4 string
	ip6 string
}

func (f *fakeProxyAddrDestInfo) ProxyIPv4() string { return f.ip4 }
func (f *fakeProxyAddrDestInfo) ProxyIPv6() string { return f.ip6 }

type fakeFilteredDestInfo struct {
	fakeProxyAddrDestInfo
	fakeFilteredDNSSlotSetter
}

func TestStartAuxDNSServers_IPv4OnlySkipsIPv6PoolBindsExactTargetAndContiguousRange(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	cfg := config.New()
	p := New(zap.New(core), &fakeProxyAddrDestInfo{ip4: "127.0.0.2"}, cfg)
	p.DNSPort = 27800
	p.dnsUpstreamServers = []string{"10.96.0.10", "10.96.0.11"}
	prevForce := forceIPv6DNSSlots
	forceIPv6DNSSlots = false
	t.Cleanup(func() { forceIPv6DNSSlots = prevForce })

	// Occupy one port inside the contiguous range (DNSPort+3 = 27803) to prove
	// startAuxDNSServers steps past a busy port cleanly without failing.
	busy, err := net.ListenPacket("udp4", "127.0.0.2:27803")
	if err != nil {
		t.Fatalf("bind busy port: %v", err)
	}
	t.Cleanup(func() { _ = busy.Close() })

	setter := &fakeFilteredDNSSlotSetter{}
	g, gctx := errgroup.WithContext(context.Background())
	ctx, cancel := context.WithCancel(gctx)

	p.startAuxDNSServers(ctx, g, setter)

	setter.mu.Lock()
	v4Ports := append([]uint32(nil), setter.v4Ports...)
	v6Len := len(setter.v6Ports)
	setter.mu.Unlock()
	if len(v4Ports) != agent.DNSMaxSlots {
		t.Fatalf("v4 slots = %d, want %d", len(v4Ports), agent.DNSMaxSlots)
	}
	if v4Ports[0] != p.DNSPort {
		t.Fatalf("v4 slot 0 = %d, want main DNSPort %d", v4Ports[0], p.DNSPort)
	}
	if v6Len != 0 {
		t.Fatalf("v6 slots on IPv4-only nameservers = %d, want 0", v6Len)
	}
	wantAux := agent.DNSMaxSlots - 1
	// Filter attaches inside ListenConfig.Control BEFORE bind(), so the 1 busy
	// port (27803) also ran AttachDNSSlotFilter before bind() returned EADDRINUSE.
	if got := setter.attachCalls.Load(); got != int32(wantAux+1) {
		t.Fatalf("AttachDNSSlotFilter calls = %d, want %d (%d bound aux slots + 1 busy probe)", got, wantAux+1, wantAux)
	}
	for _, port := range v4Ports[1:] {
		if port == 27803 {
			t.Fatalf("slot pool collided with busy port 27803")
		}
		if port < 27801 || port > 27850 {
			t.Fatalf("aux slot port %d outside expected contiguous band starting at DNSPort+1 (27801)", port)
		}
	}

	p.auxUDPDNSMu.Lock()
	aux := append([]*dnsServer(nil), p.auxUDPDNS...)
	p.auxUDPDNSMu.Unlock()
	if len(aux) != wantAux {
		t.Fatalf("auxUDPDNS len = %d, want %d", len(aux), wantAux)
	}
	// Verify listeners bind the EXACT redirect target (127.0.0.2), NEVER wildcard 0.0.0.0.
	for i, s := range aux {
		addr, ok := s.srv.PacketConn.LocalAddr().(*net.UDPAddr)
		if !ok || addr.IP.IsUnspecified() || addr.IP.String() != "127.0.0.2" {
			t.Fatalf("aux[%d] listener addr = %v, want exact target 127.0.0.2", i, s.srv.PacketConn.LocalAddr())
		}
	}

	// Verify ONE INFO startup log naming exact bound IP and port range.
	infoCount := 0
	for _, e := range logs.All() {
		if e.Message == "registered per-nameserver UDP DNS slot listeners" {
			infoCount++
			ctxMap := e.ContextMap()
			if ctxMap["ipv4_bind"] != "127.0.0.2" {
				t.Fatalf("startup log ipv4_bind = %v, want 127.0.0.2", ctxMap["ipv4_bind"])
			}
			if gotRange, _ := ctxMap["ipv4_ports"].(string); gotRange == "" || !strings.Contains(gotRange, "-") {
				t.Fatalf("startup log ipv4_ports = %q, want formatted port range", gotRange)
			}
		}
	}
	if infoCount != 1 {
		t.Fatalf("expected exactly 1 INFO startup log, got %d", infoCount)
	}

	cancel()
	if err := g.Wait(); err != nil {
		t.Fatalf("errgroup Wait returned unexpected error: %v", err)
	}
}

func TestStartAuxDNSServers_IPv6NameserverBindsExactIPv6Target(t *testing.T) {
	// Skip only if IPv6 loopback is unavailable on this host.
	pc, err := listenFilteredDNSPacket(context.Background(), "udp6", "[::1]:0", nil)
	if err != nil {
		t.Skipf("IPv6 unavailable: %v", err)
	}
	_ = pc.Close()

	cfg := config.New()
	p := New(zap.NewNop(), &fakeProxyAddrDestInfo{ip4: "127.0.0.1", ip6: "::ffff:127.0.0.1"}, cfg)
	p.DNSPort = 27860
	p.dnsUpstreamServers = []string{"10.96.0.10", "fd00::53"}

	setter := &fakeFilteredDNSSlotSetter{}
	g, gctx := errgroup.WithContext(context.Background())
	ctx, cancel := context.WithCancel(gctx)

	p.startAuxDNSServers(ctx, g, setter)

	setter.mu.Lock()
	v4Ports := append([]uint32(nil), setter.v4Ports...)
	v6Ports := append([]uint32(nil), setter.v6Ports...)
	setter.mu.Unlock()
	if len(v4Ports) != agent.DNSMaxSlots || len(v6Ports) != agent.DNSMaxSlots {
		t.Fatalf("slots = (v4=%d, v6=%d), want (%d, %d)", len(v4Ports), len(v6Ports), agent.DNSMaxSlots, agent.DNSMaxSlots)
	}
	if v4Ports[0] != p.DNSPort || v6Ports[0] != p.DNSPort {
		t.Fatalf("slot 0 = (v4=%d, v6=%d), want DNSPort %d for both", v4Ports[0], v6Ports[0], p.DNSPort)
	}
	// IPv6 auxiliary slots 1..15 start at DNSPort+16 (27876..27890).
	for _, port := range v6Ports[1:] {
		if port < p.DNSPort+agent.DNSMaxSlots || port > p.DNSPort+agent.DNSMaxSlots+64 {
			t.Fatalf("v6 aux port %d outside expected band starting at %d", port, p.DNSPort+agent.DNSMaxSlots)
		}
	}

	p.auxUDPDNSMu.Lock()
	aux := append([]*dnsServer(nil), p.auxUDPDNS...)
	p.auxUDPDNSMu.Unlock()
	for _, s := range aux {
		addr := s.srv.PacketConn.LocalAddr().(*net.UDPAddr)
		if addr.IP.IsUnspecified() {
			t.Fatalf("aux listener bound wildcard %v; must bind exact target", addr)
		}
		if addr.IP.To4() == nil && addr.IP.String() != "::1" {
			t.Fatalf("v6 aux listener addr = %v, want ::1 when ProxyIPv6 is v4-mapped", addr)
		}
	}

	cancel()
	if err := g.Wait(); err != nil {
		t.Fatalf("errgroup Wait returned unexpected error: %v", err)
	}
}

func TestStartAuxDNSServers_MissingFilterAttacherFailsClosed(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	cfg := config.New()
	p := New(zap.New(core), nil, cfg)
	p.DNSPort = 27900
	p.dnsUpstreamServers = []string{"10.96.0.10"}

	// fakeDNSSlotSetter implements DNSSlotPortsSetter WITHOUT DNSSlotFilterAttacher:
	// must fail closed with 0 slots and 0 auxiliary sockets opened.
	setter := &fakeDNSSlotSetter{}
	g, gctx := errgroup.WithContext(context.Background())
	ctx, cancel := context.WithCancel(gctx)
	defer cancel()

	p.startAuxDNSServers(ctx, g, setter)

	setter.mu.Lock()
	v4Len, v6Len := len(setter.v4Ports), len(setter.v6Ports)
	setter.mu.Unlock()
	if v4Len != 0 || v6Len != 0 {
		t.Fatalf("expected 0 slots when DNSSlotFilterAttacher is missing, got v4=%d v6=%d", v4Len, v6Len)
	}
	if setter.cleared.Load() == 0 {
		t.Fatalf("expected ClearDNSSlotPorts to be called when DNSSlotFilterAttacher is missing")
	}
	p.auxUDPDNSMu.Lock()
	auxLen := len(p.auxUDPDNS)
	p.auxUDPDNSMu.Unlock()
	if auxLen != 0 {
		t.Fatalf("expected 0 aux listeners when DNSSlotFilterAttacher is missing, got %d", auxLen)
	}
	if logs.Len() == 0 {
		t.Fatalf("expected WARN log when DNSSlotFilterAttacher is missing")
	}
}

func TestBindDNS_SetterWithoutFilterAttacherFailsClosed(t *testing.T) {
	cfg := config.New()
	type destWithSlotsOnly struct {
		*fakeProxyAddrDestInfo
		*fakeDNSSlotSetter
	}
	p := New(zap.NewNop(), &destWithSlotsOnly{
		fakeProxyAddrDestInfo: &fakeProxyAddrDestInfo{ip4: "127.0.0.1"},
		fakeDNSSlotSetter:     &fakeDNSSlotSetter{},
	}, cfg)
	p.DNSPort = 27920
	if _, _, _, err := p.bindDNS(context.Background()); !errors.Is(err, errDNSFilterAttach) {
		t.Fatalf("bindDNS error = %v, want errDNSFilterAttach when DestInfo implements DNSSlotPortsSetter without DNSSlotFilterAttacher", err)
	}
}

func TestStartAuxDNSServers_FilterAttachFailureDisablesPool(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	cfg := config.New()
	p := New(zap.New(core), nil, cfg)
	p.DNSPort = 27920
	p.dnsUpstreamServers = []string{"10.96.0.10"}

	setter := &fakeFilteredDNSSlotSetter{
		attachErr: errors.New("SO_ATTACH_BPF failed"),
	}
	g, gctx := errgroup.WithContext(context.Background())
	ctx, cancel := context.WithCancel(gctx)
	defer cancel()

	p.startAuxDNSServers(ctx, g, setter)

	setter.mu.Lock()
	v4Len, v6Len := len(setter.v4Ports), len(setter.v6Ports)
	setter.mu.Unlock()
	if v4Len != 0 || v6Len != 0 {
		t.Fatalf("expected 0 slots published when socket filter attach fails, got v4=%d v6=%d", v4Len, v6Len)
	}
	if setter.cleared.Load() == 0 {
		t.Fatalf("expected ClearDNSSlotPorts to be called when socket filter attach fails")
	}
	p.auxUDPDNSMu.Lock()
	auxLen := len(p.auxUDPDNS)
	p.auxUDPDNSMu.Unlock()
	if auxLen != 0 {
		t.Fatalf("expected 0 running aux listeners when filter attach fails, got %d", auxLen)
	}
	// Verify socket was never bound / closed (port 27921 is free).
	checkPC, err := net.ListenPacket("udp4", fmt.Sprintf("127.0.0.1:%d", p.DNSPort+1))
	if err != nil {
		t.Fatalf("expected failed aux socket on port %d to be closed, got %v", p.DNSPort+1, err)
	}
	_ = checkPC.Close()
	if logs.Len() == 0 {
		t.Fatalf("expected WARN log when socket filter attach fails")
	}
}

func TestStartAuxDNSServers_MidRunListenerDeathClearsSlotPoolAndReturnsNil(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	cfg := config.New()
	p := New(zap.New(core), nil, cfg)
	p.DNSPort = 27960
	p.dnsUpstreamServers = []string{"10.96.0.10"}

	setter := &fakeFilteredDNSSlotSetter{}
	g, gctx := errgroup.WithContext(context.Background())
	ctx, cancel := context.WithCancel(gctx)
	defer cancel()

	p.startAuxDNSServers(ctx, g, setter)

	wantAux := agent.DNSMaxSlots - 1
	p.auxUDPDNSMu.Lock()
	if len(p.auxUDPDNS) != wantAux {
		p.auxUDPDNSMu.Unlock()
		t.Fatalf("expected %d aux servers, got %d", wantAux, len(p.auxUDPDNS))
	}
	victim := p.auxUDPDNS[0].srv.PacketConn
	p.auxUDPDNSMu.Unlock()

	// Kill one auxiliary listener mid-run (before ctx is cancelled).
	if err := victim.Close(); err != nil {
		t.Fatalf("close victim socket: %v", err)
	}

	// Slot pool must be cleared promptly while ctx is still live so BPF never
	// routes queries to the closed port.
	deadline := time.Now().Add(3 * time.Second)
	for setter.cleared.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if setter.cleared.Load() == 0 {
		t.Fatalf("expected ClearDNSSlotPorts to be called after mid-run aux listener death")
	}

	// Shut down and verify errgroup.Wait() returns nil (no spurious "failed to stop the proxy").
	cancel()
	if err := g.Wait(); err != nil {
		t.Fatalf("errgroup Wait returned error after aux listener death: %v (want nil)", err)
	}

	foundWarn := false
	for _, e := range logs.All() {
		if e.Message == "auxiliary DNS slot listener stopped unexpectedly; disabling per-nameserver slot pool" {
			foundWarn = true
			break
		}
	}
	if !foundWarn {
		t.Fatalf("expected WARN log on mid-run aux listener death, got %d logs", logs.Len())
	}
}

// holdTCPWithFreeUDP4 holds a TCP listener on an OS-assigned port whose
// 127.0.0.1 UDP port is free at the moment of selection, so tests can
// deterministically trigger a UDP-free/TCP-busy collision on that port.
func holdTCPWithFreeUDP4(t *testing.T) uint32 {
	t.Helper()
	var held []net.Listener
	defer func() {
		for _, ln := range held {
			_ = ln.Close()
		}
	}()
	for i := 0; i < 32; i++ {
		ln, err := net.Listen("tcp", ":0")
		if err != nil {
			t.Fatalf("listen tcp :0: %v", err)
		}
		port := uint32(ln.Addr().(*net.TCPAddr).Port)
		pc, err := net.ListenPacket("udp4", fmt.Sprintf("127.0.0.1:%d", port))
		if err == nil {
			_ = pc.Close()
			t.Cleanup(func() { _ = ln.Close() })
			return port
		}
		held = append(held, ln)
	}
	t.Fatalf("could not allocate a TCP-held port with free 127.0.0.1 UDP after 32 tries")
	return 0
}

func TestStartProxy_EphemeralDNSPortRetriesTCPConflict(t *testing.T) {
	takenPort := holdTCPWithFreeUDP4(t)

	prevSkipCA := SkipCAForTest
	SkipCAForTest = true
	t.Cleanup(func() { SkipCAForTest = prevSkipCA })

	cfg := config.New()
	cfg.Agent.Mode = models.MODE_TEST
	cfg.ProxyPort = 0
	cfg.DNSPort = 0

	setter := &fakeFilteredDestInfo{
		fakeProxyAddrDestInfo: fakeProxyAddrDestInfo{ip4: "127.0.0.1"},
	}
	p := New(zap.NewNop(), setter, cfg)

	var udp4Calls atomic.Int32
	p.listenDNSPacket = func(ctx context.Context, network, addr string, filterAttacher agent.DNSSlotFilterAttacher) (net.PacketConn, error) {
		if network == "udp4" {
			host, _, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, fmt.Errorf("split host port %q: %w", addr, err)
			}
			if host != "127.0.0.1" {
				return nil, fmt.Errorf("ephemeral DNS UDP4 bind must target exact IP 127.0.0.1, got %q", host)
			}
			if udp4Calls.Add(1) == 1 {
				// Simulate the kernel handing out a UDP port whose TCP side is
				// already held by another process.
				addr = fmt.Sprintf("127.0.0.1:%d", takenPort)
			}
		}
		return listenFilteredDNSPacket(ctx, network, addr, filterAttacher)
	}

	g, gctx := errgroup.WithContext(context.Background())
	ctx, cancel := context.WithCancel(gctx)
	ctx = context.WithValue(ctx, models.ErrGroupKey, g)
	defer func() {
		cancel()
		_ = g.Wait()
	}()

	if err := p.StartProxy(ctx, agent.ProxyOptions{DNSIPv4Addr: "127.0.0.1"}); err != nil {
		t.Fatalf("StartProxy with ephemeral DNSPort=0 failed on TCP conflict at port %d: %v", takenPort, err)
	}

	if got := udp4Calls.Load(); got < 2 {
		t.Fatalf("expected at least 2 UDP4 bind attempts after TCP conflict, got %d", got)
	}
	if p.DNSPort == 0 || p.DNSPort == takenPort {
		t.Fatalf("StartProxy resolved DNSPort=%d, want non-zero port != %d", p.DNSPort, takenPort)
	}

	// Slot 0 in the BPF slot pool must match the winning ephemeral DNSPort,
	// and the socket filter must have been attached before bind().
	setter.mu.Lock()
	v4Slots := append([]uint32(nil), setter.v4Ports...)
	setter.mu.Unlock()
	if len(v4Slots) == 0 || v4Slots[0] != p.DNSPort {
		t.Fatalf("expected v4 slot 0 = %d, got %v", p.DNSPort, v4Slots)
	}
	if setter.attachCalls.Load() < 2 {
		t.Fatalf("expected filter attach on every UDP bind attempt, got %d", setter.attachCalls.Load())
	}

	// Both UDP and TCP must serve DNS on the chosen port.
	for _, network := range []string{"udp", "tcp"} {
		c := &dns.Client{Net: network, Timeout: 2 * time.Second}
		m := new(dns.Msg)
		m.SetQuestion("localhost.", dns.TypeA)
		resp, _, err := c.Exchange(m, fmt.Sprintf("127.0.0.1:%d", p.DNSPort))
		if err != nil {
			t.Fatalf("%s DNS query on ephemeral port %d failed: %v", network, p.DNSPort, err)
		}
		if resp.Rcode != dns.RcodeSuccess {
			t.Fatalf("%s DNS query on ephemeral port %d returned rcode %d, want NOERROR", network, p.DNSPort, resp.Rcode)
		}
	}

	// The rejected attempt-1 UDP socket must have been released.
	checkPC, err := net.ListenPacket("udp4", fmt.Sprintf("127.0.0.1:%d", takenPort))
	if err != nil {
		t.Fatalf("expected rejected UDP4 socket on conflicting port %d to be closed, got %v", takenPort, err)
	}
	_ = checkPC.Close()
}

func TestBindDNS_EphemeralRetriesExhaustedReturnsClearErrorAndReleasesSockets(t *testing.T) {
	taken := make([]uint32, ephemeralDNSBindAttempts)
	for i := range taken {
		taken[i] = holdTCPWithFreeUDP4(t)
	}

	cfg := config.New()
	cfg.DNSPort = 0
	p := New(zap.NewNop(), &fakeFilteredDestInfo{
		fakeProxyAddrDestInfo: fakeProxyAddrDestInfo{ip4: "127.0.0.1"},
	}, cfg)

	var udp4Calls atomic.Int32
	p.listenDNSPacket = func(ctx context.Context, network, addr string, filterAttacher agent.DNSSlotFilterAttacher) (net.PacketConn, error) {
		if network == "udp4" {
			idx := int(udp4Calls.Add(1)) - 1
			if idx < len(taken) {
				addr = fmt.Sprintf("127.0.0.1:%d", taken[idx])
			}
		}
		return listenFilteredDNSPacket(ctx, network, addr, filterAttacher)
	}

	udpConn, udp6Conn, tcpLn, err := p.bindDNS(context.Background())
	if err == nil {
		if udpConn != nil {
			_ = udpConn.Close()
		}
		if udp6Conn != nil {
			_ = udp6Conn.Close()
		}
		if tcpLn != nil {
			_ = tcpLn.Close()
		}
		t.Fatalf("expected bindDNS to fail after exhausting %d TCP-conflicting ports", ephemeralDNSBindAttempts)
	}
	if !neterr.IsAddrInUse(err) {
		t.Fatalf("expected exhausted ephemeral bind error to wrap EADDRINUSE, got: %v", err)
	}
	if !strings.Contains(err.Error(), fmt.Sprintf("%d attempts", ephemeralDNSBindAttempts)) {
		t.Fatalf("expected exhausted ephemeral bind error to report bounded attempt count, got: %v", err)
	}
	if got := int(udp4Calls.Load()); got != ephemeralDNSBindAttempts {
		t.Fatalf("expected exactly %d UDP4 attempts, got %d", ephemeralDNSBindAttempts, got)
	}
	if p.DNSPort != 0 {
		t.Fatalf("expected p.DNSPort to remain 0 on failure, got %d", p.DNSPort)
	}
	for _, port := range taken {
		pc, lerr := net.ListenPacket("udp4", fmt.Sprintf("127.0.0.1:%d", port))
		if lerr != nil {
			t.Fatalf("expected rejected UDP4 socket on port %d to be closed after exhaustion, got %v", port, lerr)
		}
		_ = pc.Close()
	}
}

func TestBindDNS_EphemeralRetriesIPv6ConflictWhenV6Needed(t *testing.T) {
	v6Holder, err := net.ListenPacket("udp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	defer func() { _ = v6Holder.Close() }()
	takenV6Port := uint32(v6Holder.LocalAddr().(*net.UDPAddr).Port)

	// Confirm 127.0.0.1 UDP and TCP on takenV6Port are free so only udp6 conflicts.
	if pc, err := net.ListenPacket("udp4", fmt.Sprintf("127.0.0.1:%d", takenV6Port)); err != nil {
		t.Skipf("udp4 port %d busy: %v", takenV6Port, err)
	} else {
		_ = pc.Close()
	}
	if ln, err := net.Listen("tcp", fmt.Sprintf(":%d", takenV6Port)); err != nil {
		t.Skipf("tcp port %d busy: %v", takenV6Port, err)
	} else {
		_ = ln.Close()
	}

	cfg := config.New()
	cfg.DNSPort = 0
	p := New(zap.NewNop(), &fakeFilteredDestInfo{
		fakeProxyAddrDestInfo: fakeProxyAddrDestInfo{ip4: "127.0.0.1", ip6: "::1"},
	}, cfg)
	p.dnsUpstreamServers = []string{"fd00::10"}

	var udp4Calls atomic.Int32
	p.listenDNSPacket = func(ctx context.Context, network, addr string, filterAttacher agent.DNSSlotFilterAttacher) (net.PacketConn, error) {
		if network == "udp4" && udp4Calls.Add(1) == 1 {
			addr = fmt.Sprintf("127.0.0.1:%d", takenV6Port)
		}
		return listenFilteredDNSPacket(ctx, network, addr, filterAttacher)
	}

	udpConn, udp6Conn, tcpLn, err := p.bindDNS(context.Background())
	if err != nil {
		t.Fatalf("bindDNS with ephemeral DNSPort=0 failed on udp6 conflict at port %d: %v", takenV6Port, err)
	}
	defer func() {
		if udpConn != nil {
			_ = udpConn.Close()
		}
		if udp6Conn != nil {
			_ = udp6Conn.Close()
		}
		if tcpLn != nil {
			_ = tcpLn.Close()
		}
	}()

	if got := udp4Calls.Load(); got < 2 {
		t.Fatalf("expected retry after udp6 conflict, got %d udp4 attempts", got)
	}
	if p.DNSPort == 0 || p.DNSPort == takenV6Port {
		t.Fatalf("expected winning DNSPort != %d, got %d", takenV6Port, p.DNSPort)
	}
	if udp6Conn == nil {
		t.Fatalf("expected non-nil udp6Conn on winning port %d", p.DNSPort)
	}
	// Rejected attempt-1 UDP4 and TCP sockets must both be closed.
	if pc, lerr := net.ListenPacket("udp4", fmt.Sprintf("127.0.0.1:%d", takenV6Port)); lerr != nil {
		t.Fatalf("rejected udp4 socket on %d leaked: %v", takenV6Port, lerr)
	} else {
		_ = pc.Close()
	}
	if ln, lerr := net.Listen("tcp", fmt.Sprintf(":%d", takenV6Port)); lerr != nil {
		t.Fatalf("rejected tcp socket on %d leaked: %v", takenV6Port, lerr)
	} else {
		_ = ln.Close()
	}
}

func TestBindDNS_EphemeralFilterAttachErrorFailsClosedAtOnce(t *testing.T) {
	cfg := config.New()
	cfg.DNSPort = 0
	di := &fakeFilteredDestInfo{fakeProxyAddrDestInfo: fakeProxyAddrDestInfo{ip4: "127.0.0.1"}}
	di.attachErr = errors.New("socket filter attach failed")
	p := New(zap.NewNop(), di, cfg)

	udpConn, udp6Conn, tcpLn, err := p.bindDNS(context.Background())
	if err == nil {
		if udpConn != nil {
			_ = udpConn.Close()
		}
		if udp6Conn != nil {
			_ = udp6Conn.Close()
		}
		if tcpLn != nil {
			_ = tcpLn.Close()
		}
		t.Fatalf("expected bindDNS to fail closed on filter attach error")
	}
	if !errors.Is(err, errDNSFilterAttach) {
		t.Fatalf("expected errDNSFilterAttach, got: %v", err)
	}
	if got := di.attachCalls.Load(); got != 1 {
		t.Fatalf("expected filter attach error to fail on attempt 1 without retry, got %d attach calls", got)
	}
	if p.DNSPort != 0 {
		t.Fatalf("expected p.DNSPort to remain 0 on filter attach error, got %d", p.DNSPort)
	}
}

func TestBindDNS_EphemeralSkipsProxyAndAgentPorts(t *testing.T) {
	for _, tc := range []struct {
		name      string
		assignOwn func(p *Proxy, port uint32)
	}{
		{
			name:      "proxy_port",
			assignOwn: func(p *Proxy, port uint32) { p.Port = port },
		},
		{
			name:      "agent_port",
			assignOwn: func(p *Proxy, port uint32) { p.agentPort = port },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Allocate and immediately release a port so its TCP side is FREE:
			// only the p.Port / p.agentPort conflict guard rejects attempt 1.
			ln, err := net.Listen("tcp", ":0")
			if err != nil {
				t.Fatalf("listen tcp :0: %v", err)
			}
			ownPort := uint32(ln.Addr().(*net.TCPAddr).Port)
			_ = ln.Close()

			cfg := config.New()
			cfg.DNSPort = 0
			di := &fakeFilteredDestInfo{fakeProxyAddrDestInfo: fakeProxyAddrDestInfo{ip4: "127.0.0.1"}}
			p := New(zap.NewNop(), di, cfg)
			tc.assignOwn(p, ownPort)

			var udp4Calls atomic.Int32
			p.listenDNSPacket = func(ctx context.Context, network, addr string, filterAttacher agent.DNSSlotFilterAttacher) (net.PacketConn, error) {
				if network == "udp4" && udp4Calls.Add(1) == 1 {
					addr = fmt.Sprintf("127.0.0.1:%d", ownPort)
				}
				return listenFilteredDNSPacket(ctx, network, addr, filterAttacher)
			}

			udpConn, udp6Conn, tcpLn, err := p.bindDNS(context.Background())
			if err != nil {
				t.Fatalf("bindDNS failed skipping %s %d: %v", tc.name, ownPort, err)
			}
			defer func() {
				if udpConn != nil {
					_ = udpConn.Close()
				}
				if udp6Conn != nil {
					_ = udp6Conn.Close()
				}
				if tcpLn != nil {
					_ = tcpLn.Close()
				}
			}()

			if p.DNSPort == 0 || p.DNSPort == ownPort {
				t.Fatalf("expected ephemeral DNSPort != %d, got %d", ownPort, p.DNSPort)
			}
			if got := udp4Calls.Load(); got < 2 {
				t.Fatalf("expected retry past %s %d, got %d udp4 attempts", tc.name, ownPort, got)
			}
			// Rejected attempt-1 UDP socket must have been closed.
			checkPC, lerr := net.ListenPacket("udp4", fmt.Sprintf("127.0.0.1:%d", ownPort))
			if lerr != nil {
				t.Fatalf("rejected udp4 socket on %s %d leaked: %v", tc.name, ownPort, lerr)
			}
			_ = checkPC.Close()
		})
	}
}

func TestBindDNS_EphemeralCancelledContext(t *testing.T) {
	cfg := config.New()
	cfg.DNSPort = 0
	di := &fakeFilteredDestInfo{fakeProxyAddrDestInfo: fakeProxyAddrDestInfo{ip4: "127.0.0.1"}}
	p := New(zap.NewNop(), di, cfg)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	udpConn, udp6Conn, tcpLn, err := p.bindDNS(ctx)
	if err == nil {
		if udpConn != nil {
			_ = udpConn.Close()
		}
		if udp6Conn != nil {
			_ = udp6Conn.Close()
		}
		if tcpLn != nil {
			_ = tcpLn.Close()
		}
		t.Fatalf("expected bindDNS to fail immediately on cancelled context")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got: %v", err)
	}
	if got := di.attachCalls.Load(); got != 0 {
		t.Fatalf("expected 0 attach calls on cancelled context, got %d", got)
	}
}
