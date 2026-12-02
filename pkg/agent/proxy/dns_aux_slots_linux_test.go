//go:build linux

package proxy

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"
)

// TestStartDNSServers_AttachesFilterBeforeBindAndNeverBindsWildcard verifies:
//  1. AttachDNSSlotFilter is invoked inside ListenConfig.Control BEFORE bind()
//     on BOTH the main DNSPort UDP listener(s) AND every auxiliary slot socket
//     (Getsockname returns port 0 at attach time -> zero unfiltered window).
//  2. Every UDP DNS socket bound by startDNSServers (main v4, optional main v6,
//     and all auxiliary slots) binds an exact target address (never 0.0.0.0 or
//     [::]), verified via BOTH LocalAddr() and /proc/net/udp + /proc/net/udp6.
func TestStartDNSServers_AttachesFilterBeforeBindAndNeverBindsWildcard(t *testing.T) {
	var sawBoundAtAttach atomic.Int32
	dest := &fakeFilteredDestInfo{
		fakeProxyAddrDestInfo: fakeProxyAddrDestInfo{ip4: "127.0.0.2"},
	}
	dest.onAttach = func(rc syscall.RawConn) error {
		var checkErr error
		if err := rc.Control(func(fd uintptr) {
			sa, err := unix.Getsockname(int(fd))
			if err != nil {
				// On Linux an unbound socket returns port 0.
				checkErr = err
				return
			}
			switch v := sa.(type) {
			case *unix.SockaddrInet4:
				if v.Port != 0 {
					sawBoundAtAttach.Add(1)
				}
			case *unix.SockaddrInet6:
				if v.Port != 0 {
					sawBoundAtAttach.Add(1)
				}
			}
		}); err != nil {
			return err
		}
		return checkErr
	}

	cfg := config.New()
	p := New(zap.NewNop(), dest, cfg)
	p.DNSPort = uint32(freeDNSPort(t))
	p.dnsUpstreamServers = []string{"10.96.0.10"}
	p.SetPortMover(func(uint32, uint32) error { return nil })

	g, gctx := errgroup.WithContext(context.Background())
	ctx, cancel := context.WithCancel(gctx)
	t.Cleanup(func() {
		cancel()
		_ = g.Wait()
	})

	if err := p.startDNSServers(ctx, g); err != nil {
		t.Fatalf("startDNSServers: %v", err)
	}

	if sawBoundAtAttach.Load() != 0 {
		t.Fatalf("AttachDNSSlotFilter was called AFTER bind() on %d socket(s); must attach inside ListenConfig.Control before bind()", sawBoundAtAttach.Load())
	}
	// Main v4 (+ optional main v6) + 15 aux v4 sockets must all have attached the filter.
	if got := dest.attachCalls.Load(); got < agent.DNSMaxSlots {
		t.Fatalf("AttachDNSSlotFilter calls = %d, want >= %d", got, agent.DNSMaxSlots)
	}

	// Verify slot 0 = main DNSPort and total v4 slots = 16.
	dest.mu.Lock()
	v4Ports := append([]uint32(nil), dest.v4Ports...)
	dest.mu.Unlock()
	if len(v4Ports) != agent.DNSMaxSlots || v4Ports[0] != p.DNSPort {
		t.Fatalf("v4Ports = %v, want len %d with slot 0 = %d", v4Ports, agent.DNSMaxSlots, p.DNSPort)
	}

	// Collect every UDP listener socket owned by this proxy and assert:
	//   (a) LocalAddr() is exact (never 0.0.0.0 or [::])
	//   (b) Its inode in /proc/net/udp{,6} has a non-wildcard local address.
	inodes := map[string]string{}
	checkConn := func(label string, pc net.PacketConn) {
		t.Helper()
		if pc == nil {
			return
		}
		ua, ok := pc.LocalAddr().(*net.UDPAddr)
		if !ok || ua.IP.IsUnspecified() {
			t.Fatalf("%s bound wildcard address %v", label, pc.LocalAddr())
		}
		if sc, ok := pc.(syscall.Conn); ok {
			if rc, err := sc.SyscallConn(); err == nil {
				_ = rc.Control(func(fd uintptr) {
					var st unix.Stat_t
					if unix.Fstat(int(fd), &st) == nil {
						inodes[fmt.Sprintf("%d", st.Ino)] = fmt.Sprintf("%s (%s)", label, ua.String())
					}
				})
			}
		}
	}
	checkConn("main-udp4", p.udpDNS.srv.PacketConn)
	if p.udp6DNS != nil {
		checkConn("main-udp6", p.udp6DNS.srv.PacketConn)
	}
	p.auxUDPDNSMu.Lock()
	for i, s := range p.auxUDPDNS {
		checkConn(fmt.Sprintf("aux-%d", i), s.srv.PacketConn)
	}
	p.auxUDPDNSMu.Unlock()

	assertNoWildcardInProcNetUDP(t, inodes)

	// Verify TCP DNS listener(s) also bind exact targets (never 0.0.0.0 or [::])
	// via both LocalAddr() and /proc/net/tcp{,6}.
	tcpInodes := map[string]string{}
	checkTCP := func(label string, ln net.Listener) {
		t.Helper()
		if ln == nil {
			return
		}
		ta, ok := ln.Addr().(*net.TCPAddr)
		if !ok || ta.IP.IsUnspecified() {
			t.Fatalf("%s bound wildcard address %v", label, ln.Addr())
		}
		if sc, ok := ln.(syscall.Conn); ok {
			if rc, err := sc.SyscallConn(); err == nil {
				_ = rc.Control(func(fd uintptr) {
					var st unix.Stat_t
					if unix.Fstat(int(fd), &st) == nil {
						tcpInodes[fmt.Sprintf("%d", st.Ino)] = fmt.Sprintf("%s (%s)", label, ta.String())
					}
				})
			}
		}
	}
	checkTCP("main-tcp4", p.tcpDNS.srv.Listener)
	if p.tcp6DNS != nil {
		checkTCP("main-tcp6", p.tcp6DNS.srv.Listener)
	}
	assertNoWildcardInProcNetTCP(t, tcpInodes)
}

func assertNoWildcardInProcNetTCP(t *testing.T, trackedInodes map[string]string) {
	t.Helper()
	for _, procFile := range []struct {
		path     string
		wildcard string
	}{
		{"/proc/net/tcp", "00000000:"},
		{"/proc/net/tcp6", "00000000000000000000000000000000:"},
	} {
		f, err := os.Open(filepath.Clean(procFile.path))
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		_ = sc.Scan() // header
		for sc.Scan() {
			fields := strings.Fields(sc.Text())
			if len(fields) < 10 {
				continue
			}
			ino := fields[9]
			if label, tracked := trackedInodes[ino]; tracked {
				if strings.HasPrefix(fields[1], procFile.wildcard) {
					_ = f.Close()
					t.Fatalf("%s bound wildcard in %s: %s", label, procFile.path, sc.Text())
				}
			}
		}
		_ = f.Close()
	}
}

func assertNoWildcardInProcNetUDP(t *testing.T, trackedInodes map[string]string) {
	t.Helper()
	for _, procFile := range []struct {
		path     string
		wildcard string
	}{
		{"/proc/net/udp", "00000000:"},
		{"/proc/net/udp6", "00000000000000000000000000000000:"},
	} {
		f, err := os.Open(filepath.Clean(procFile.path))
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		_ = sc.Scan() // header
		for sc.Scan() {
			fields := strings.Fields(sc.Text())
			if len(fields) < 10 {
				continue
			}
			localAddr := fields[1]
			inode := fields[9]
			if label, ok := trackedInodes[inode]; ok {
				if strings.HasPrefix(localAddr, procFile.wildcard) {
					_ = f.Close()
					t.Fatalf("%s appears as wildcard %s in %s", label, localAddr, procFile.path)
				}
			}
		}
		_ = f.Close()
	}
}

// 127.0.0.2 is local only on Linux (all of 127/8); macOS has 127.0.0.1 alone.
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
