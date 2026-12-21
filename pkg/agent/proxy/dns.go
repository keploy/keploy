package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/miekg/dns"
	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	syncMock "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.keploy.io/server/v3/pkg/lru"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/neterr"
	"go.keploy.io/server/v3/utils"
	"go.keploy.io/server/v3/utils/bindaddr"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
)

// dnsServer is one of the proxy's two DNS listeners, TCP or UDP, with the one
// rule for stopping it (stop).
type dnsServer struct {
	srv    *dns.Server
	logger *zap.Logger
	quiet  bool

	// settled is closed once srv serves on its socket, or once its serve call
	// has returned without serving. serving says which, and err why a serve
	// call that did not serve returned. Both are written before settled is
	// closed and read only after it is.
	settled chan struct{}
	settle  sync.Once
	serving bool
	err     error

	stopOnce sync.Once
	stopErr  error
}

// newDNSServer builds the DNS server for network ("tcp" or "udp") on
// p.DNSPort. It serves (serve) on the socket it is handed bound, in
// srv.Listener (TCP) or srv.PacketConn (UDP): startDNSServers binds both.
func (p *Proxy) newDNSServer(network string) *dnsServer {
	s := &dnsServer{logger: p.logger, settled: make(chan struct{})}
	s.srv = &dns.Server{
		Addr:    fmt.Sprintf(":%v", p.DNSPort),
		Net:     network,
		Handler: p,
		// miekg/dns calls it just before it enters its accept/read loop, on
		// the goroutine that called ActivateAndServe — before Accept on TCP
		// (every OS) and before touching the UDP socket on Windows. serve's
		// preBoundReady check stops a closed or unverifiable pre-bound socket
		// from reaching ActivateAndServe and being notified as started.
		NotifyStartedFunc: func() { s.settleAs(true, nil) },
	}
	return s
}

// name is s's network as its log lines and errors say it: TCP or UDP.
func (s *dnsServer) name() string { return strings.ToUpper(s.srv.Net) }

// settleAs settles s once: as serving, or as a serve call that returned with
// err without serving.
func (s *dnsServer) settleAs(serving bool, err error) {
	s.settle.Do(func() {
		s.serving, s.err = serving, err
		close(s.settled)
	})
}

// serve serves s on the socket it was handed bound until s is stopped, and
// returns: nil once stopped, else the error, which it also logs. Return it,
// never swallow it: a DNS listener that died silently looks healthy. The
// server closes its socket as it stops serving; serve closes it if the server
// never started to.
func (s *dnsServer) serve() (err error) {
	// A serve call that served has settled s already. This settles one that
	// returned, or panicked, before it served, so stop never waits on it.
	defer func() { s.settleAs(false, err) }()
	if sock := preBound(s.srv); sock != nil {
		defer func() { _ = sock.Close() }()
	}
	if s.quiet {
		s.logger.Debug(fmt.Sprintf("starting %s DNS server at addr %v", s.name(), s.srv.Addr))
	} else {
		s.logger.Info(fmt.Sprintf("starting %s DNS server at addr %v", s.name(), s.srv.Addr))
	}
	if err = preBoundReady(s.srv); err == nil {
		err = s.srv.ActivateAndServe()
	}
	if err != nil {
		utils.LogError(s.logger, err, fmt.Sprintf("the %s DNS server failed to serve or stopped serving", s.name()), zap.String("addr", s.srv.Addr))
	}
	return err
}

// stop shuts s down. It is the one rule for that, followed by both of s's
// stoppers, serveDNS as its context ends and stopDNSServers: wait until s
// serves or its serve call has returned without serving, and shut it down
// only if it serves. miekg/dns refuses to shut down a server that has not
// started yet ("server not started"), and the serve call that came after would
// then hold the port for the life of the process. A serve call that returned
// without serving closed the socket (serve). Only the first call shuts s
// down; later ones return its result.
func (s *dnsServer) stop() error {
	s.stopOnce.Do(func() {
		<-s.settled
		if !s.serving {
			return
		}
		if err := s.srv.Shutdown(); err != nil {
			utils.LogError(s.logger, err, fmt.Sprintf("failed to stop the %s DNS server", s.name()))
			s.stopErr = err
			return
		}
		s.logger.Debug(fmt.Sprintf("%s DNS server stopped", s.name()))
	})
	return s.stopErr
}

// startDNSServers binds the TCP and UDP DNS servers' sockets, serves each on
// g until ctx ends, and returns once both serve: nothing gated on StartProxy,
// notably the agent's readiness that releases the depends_on'd app container
// in docker-compose replay, may see an unbound DNS socket. Without the wait a
// reconstructed replay app's eager boot-time resolve of a recorded name raced
// an unbound socket and died with UnknownHostException, tearing down the
// whole stack (intermittent cloud-replay flake, saas/selfhosted pipeline
// 9847). A failed bind fails the start at once with its error, which names
// the port and what holds it; a serve call that fails before it serves fails
// the wait with its error; dnsBindTimeout is only a backstop for a server
// that neither serves nor fails, one deadline for both servers.
//
// p.tcpDNS and p.udpDNS are set here, before the goroutines that serve and
// stop them start, and each goroutine is handed its server.
// errDNSFilterAttach tags errors returned by DNSSlotFilterAttacher inside
// ListenConfig.Control so callers always fail closed instead of treating them
// as busy-port or IPv6-unavailable bind errors.
var errDNSFilterAttach = errors.New("attach DNS socket filter")

func (p *Proxy) startDNSServers(ctx context.Context, g *errgroup.Group) error {
	udpConn, udp6Conn, tcpLn, tcp6Ln, err := p.bindDNS(ctx)
	if err != nil {
		return fmt.Errorf("DNS server failed to start: %w", err)
	}
	p.tcpDNS, p.udpDNS = p.newDNSServer("tcp"), p.newDNSServer("udp")
	p.tcpDNS.srv.Listener, p.udpDNS.srv.PacketConn = p.gateTCPDNSListener(ctx, tcpLn), udpConn
	if ta := tcpLn.Addr(); ta != nil {
		p.tcpDNS.srv.Addr = ta.String()
	}
	if ua := udpConn.LocalAddr(); ua != nil {
		p.udpDNS.srv.Addr = ua.String()
	}
	servers := []*dnsServer{p.tcpDNS, p.udpDNS}
	if tcp6Ln != nil {
		p.tcp6DNS = p.newDNSServer("tcp")
		p.tcp6DNS.quiet = true
		p.tcp6DNS.srv.Listener = p.gateTCPDNSListener(ctx, tcp6Ln)
		if ta := tcp6Ln.Addr(); ta != nil {
			p.tcp6DNS.srv.Addr = ta.String()
		}
		servers = append(servers, p.tcp6DNS)
	} else {
		p.tcp6DNS = nil
	}
	if udp6Conn != nil {
		p.udp6DNS = p.newDNSServer("udp")
		p.udp6DNS.quiet = true
		p.udp6DNS.srv.PacketConn = udp6Conn
		if ua := udp6Conn.LocalAddr(); ua != nil {
			p.udp6DNS.srv.Addr = ua.String()
		}
		servers = append(servers, p.udp6DNS)
	} else {
		p.udp6DNS = nil
	}
	for _, s := range servers {
		g.Go(func() error {
			defer utils.Recover(p.logger)
			return p.serveDNS(ctx, s)
		})
	}

	deadline := time.After(dnsBindTimeout)
	for _, s := range servers {
		select {
		case <-s.settled:
			if !s.serving {
				return fmt.Errorf("DNS server failed to start: %w", s.err)
			}
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline:
			return fmt.Errorf("%s DNS server did not report listening within %s", s.name(), dnsBindTimeout)
		}
	}

	if setter, ok := p.DestInfo.(agent.DNSSlotPortsSetter); ok {
		p.startAuxDNSServers(ctx, g, setter)
	}
	return nil
}

// forceIPv6DNSSlots is a package-level test seam that forces binding the
// optional 16-slot IPv6 UDP DNS pool even when no IPv6 upstream nameserver is
// configured.
var forceIPv6DNSSlots bool

// shouldBindIPv6DNSSlots reports whether the optional IPv6 per-nameserver UDP
// DNS slot pool (bound on the exact IPv6 redirect target with IPV6_V6ONLY=1)
// should be bound. By default it is bound ONLY when an IPv6 nameserver is
// configured in dnsUpstreamServers, keeping the UDP port footprint on
// IPv4-only pods to 16 ports instead of 32.
func (p *Proxy) shouldBindIPv6DNSSlots() bool {
	if forceIPv6DNSSlots {
		return true
	}
	for _, srv := range p.dnsUpstreamServers {
		host := srv
		if h, _, err := net.SplitHostPort(srv); err == nil {
			host = h
		}
		ip := net.ParseIP(strings.Trim(host, "[]"))
		if ip != nil && ip.To4() == nil {
			return true
		}
	}
	return false
}

// resolveAuxDNSBindTargets returns the exact IPv4 and IPv6 addresses auxiliary
// DNS slot listeners must bind — never wildcard 0.0.0.0 or [::].
//   - IPv4: ProxyAddressReporter.ProxyIPv4() (or p.IP4), falling back to 127.0.0.1.
//   - IPv6: ProxyIPv6AddressReporter.ProxyIPv6() when native IPv6 (not ::ffff:),
//     else ::1.
func (p *Proxy) resolveAuxDNSBindTargets() (bindIP4, bindIP6 string) {
	bindIP4 = "127.0.0.1"
	if rep, ok := p.DestInfo.(agent.ProxyAddressReporter); ok {
		if ip := net.ParseIP(strings.TrimSpace(rep.ProxyIPv4())); ip != nil && ip.To4() != nil && !ip.IsUnspecified() {
			bindIP4 = ip.To4().String()
		}
	} else if ip := net.ParseIP(strings.TrimSpace(p.IP4)); ip != nil && ip.To4() != nil && !ip.IsUnspecified() {
		bindIP4 = ip.To4().String()
	}

	bindIP6 = "::1"
	if rep, ok := p.DestInfo.(agent.ProxyIPv6AddressReporter); ok {
		if ip := net.ParseIP(strings.TrimSpace(rep.ProxyIPv6())); ip != nil && ip.To4() == nil && !ip.IsUnspecified() {
			bindIP6 = ip.String()
		}
	}
	return bindIP4, bindIP6
}

// auxDNSBasePort returns the base DNS port (slot 0, default 26789) from which
// auxiliary contiguous slot ranges start:
//   - IPv4: slot 0 = DNSPort, auxiliary slots 1..15 = DNSPort+1..DNSPort+15 (default 26790-26804)
//   - IPv6: slot 0 = DNSPort (IPV6_V6ONLY=1), auxiliary slots 1..15 = DNSPort+16..DNSPort+30 (default 26805-26819)
func (p *Proxy) auxDNSBasePort() uint32 {
	if p.DNSPort > 0 && p.DNSPort <= 65535 {
		return p.DNSPort
	}
	if p.udpDNS != nil && p.udpDNS.srv != nil && p.udpDNS.srv.PacketConn != nil {
		if ua, ok := p.udpDNS.srv.PacketConn.LocalAddr().(*net.UDPAddr); ok && ua.Port > 0 && ua.Port <= 65535 {
			return uint32(ua.Port)
		}
	}
	return 26789
}

// nextAuxDNSPort advances candidate port within 1024..65535, wrapping to the
// default slot base (26790) if past 65535.
func nextAuxDNSPort(port uint32) uint32 {
	if port < 1024 || port > 65535 {
		return 26790
	}
	return port
}

// formatPortRanges formats a list of bound ports into compact contiguous
// ranges (e.g. "26790-26805" or "26790-26794,26796-26806") for startup logs.
func formatPortRanges(ports []uint32) string {
	if len(ports) == 0 {
		return ""
	}
	sorted := append([]uint32(nil), ports...)
	slices.Sort(sorted)
	var parts []string
	start, prev := sorted[0], sorted[0]
	for _, p := range sorted[1:] {
		if p == prev+1 {
			prev = p
			continue
		}
		if start == prev {
			parts = append(parts, strconv.FormatUint(uint64(start), 10))
		} else {
			parts = append(parts, fmt.Sprintf("%d-%d", start, prev))
		}
		start, prev = p, p
	}
	if start == prev {
		parts = append(parts, strconv.FormatUint(uint64(start), 10))
	} else {
		parts = append(parts, fmt.Sprintf("%d-%d", start, prev))
	}
	return strings.Join(parts, ",")
}

// startAuxDNSServers publishes a bounded per-nameserver UDP DNS slot pool of
// up to agent.DNSMaxSlots (16) slots per active family where:
//   - Slot 0 is the main DNSPort (default 26789) already bound on the exact
//     redirect target by bindDNS, so single-nameserver pods use ONLY DNSPort
//     with zero additional ports.
//   - Slots 1..15 (15 auxiliary ports) are bound on the exact IPv4 redirect
//     target over DNSPort+1..DNSPort+15 (default 26790-26804), stepping past
//     busy ports cleanly.
//   - When shouldBindIPv6DNSSlots() is true, IPv6 slot 0 is DNSPort on the
//     exact IPv6 redirect target with IPV6_V6ONLY=1 and IPv6 slots 1..15 (15
//     auxiliary ports) are bound over DNSPort+16..DNSPort+30 (default
//     26805-26819).
//
// DNSSlotFilterAttacher is MANDATORY: if setter does not implement it, or if
// SO_ATTACH_BPF inside ListenConfig.Control (before bind()) fails on any
// socket, the pool fails closed (0 slots published, ClearDNSSlotPorts called)
// so unfiltered auxiliary listeners are never served.
//
// Scope note: IPv4 and dual-stack IPv4-mapped nameservers work across
// same-netns and cross-netns topologies (native, sidecar, compose, DaemonSet).
// Native IPv6 nameservers work in same-netns and single-stack IPv6 pods, not
// across an IPv4-only cross-netns DaemonSet/compose boundary.
//
// Any filter-attach failure, startup failure, or mid-run listener death clears
// the BPF slot pool via setter.ClearDNSSlotPorts() so BPF never routes queries
// to an unfiltered or closed port, and returns nil to g so proxy shutdown does
// not report a spurious stop error.
func (p *Proxy) startAuxDNSServers(ctx context.Context, g *errgroup.Group, setter agent.DNSSlotPortsSetter) {
	filterAttacher, ok := setter.(agent.DNSSlotFilterAttacher)
	if !ok {
		p.logger.Warn("DNS slot setter does not implement DNSSlotFilterAttacher; disabling per-nameserver UDP DNS slot pool")
		setter.ClearDNSSlotPorts()
		return
	}

	bindIP4, bindIP6 := p.resolveAuxDNSBindTargets()
	basePort := p.auxDNSBasePort()

	skipPorts := map[uint32]struct{}{}
	for _, reserved := range []uint32{p.agentPort, p.Port, p.DNSPort, basePort} {
		if reserved != 0 {
			skipPorts[reserved] = struct{}{}
		}
	}

	var (
		servers  []*dnsServer
		v4Aux    []uint32
		v6Aux    []uint32
		v4Ports  []uint32
		v6Ports  []uint32
		auxSlots = agent.DNSMaxSlots - 1
	)
	closeAll := func() {
		for _, s := range servers {
			if s.srv != nil && s.srv.PacketConn != nil {
				_ = s.srv.PacketConn.Close()
			}
		}
		servers = nil
	}

	bindPool := func(network, bindIP string, startPort uint32, want int, outPorts *[]uint32) error {
		const maxProbes = 256
		candidate := nextAuxDNSPort(startPort)
		probes := 0
		for len(*outPorts) < want && probes < maxProbes {
			probes++
			port := candidate
			candidate = nextAuxDNSPort(candidate + 1)
			if _, skip := skipPorts[port]; skip {
				continue
			}
			addr := net.JoinHostPort(bindIP, strconv.FormatUint(uint64(port), 10))
			// Attach SO_ATTACH_BPF inside ListenConfig.Control BEFORE bind() so
			// there is zero unfiltered receive window.
			pc, err := listenFilteredDNSPacket(ctx, network, addr, filterAttacher)
			if err != nil {
				if errors.Is(err, errDNSFilterAttach) {
					return fmt.Errorf("attach DNS slot socket filter on %s: %w", addr, err)
				}
				if neterr.IsAddrInUse(err) || neterr.IsBindExcluded(err) {
					continue
				}
				p.logger.Debug("stopping auxiliary DNS slot pool bind",
					zap.String("network", network), zap.String("bind_ip", bindIP), zap.Int("bound", len(*outPorts)), zap.Error(err))
				return nil
			}
			udpAddr, ok := pc.LocalAddr().(*net.UDPAddr)
			if !ok || udpAddr.Port <= 0 || udpAddr.Port > 65535 {
				_ = pc.Close()
				return nil
			}
			boundPort := uint32(udpAddr.Port)
			skipPorts[boundPort] = struct{}{}
			s := &dnsServer{logger: p.logger, settled: make(chan struct{}), quiet: true}
			s.srv = &dns.Server{
				Addr:              udpAddr.String(),
				Net:               "udp",
				PacketConn:        pc,
				Handler:           p,
				NotifyStartedFunc: func() { s.settleAs(true, nil) },
			}
			servers = append(servers, s)
			*outPorts = append(*outPorts, boundPort)
		}
		return nil
	}

	if err := bindPool("udp4", bindIP4, basePort+1, auxSlots, &v4Aux); err != nil {
		p.logger.Warn("failed to secure auxiliary IPv4 DNS slot listeners; disabling per-nameserver slot pool",
			zap.String("ipv4_bind", bindIP4), zap.Error(err))
		closeAll()
		setter.ClearDNSSlotPorts()
		return
	}
	if len(v4Aux) > 0 {
		v4Ports = append([]uint32{basePort}, v4Aux...)
	}

	if p.shouldBindIPv6DNSSlots() && (p.udp6DNS != nil || p.udpDNS == nil) {
		if err := bindPool("udp6", bindIP6, basePort+agent.DNSMaxSlots, auxSlots, &v6Aux); err != nil {
			p.logger.Warn("failed to secure auxiliary IPv6 DNS slot listeners; disabling per-nameserver slot pool",
				zap.String("ipv6_bind", bindIP6), zap.Error(err))
			closeAll()
			setter.ClearDNSSlotPorts()
			return
		}
		if len(v6Aux) > 0 {
			v6Ports = append([]uint32{basePort}, v6Aux...)
		}
	}
	if len(servers) == 0 {
		return
	}

	var disableOnce sync.Once
	disablePool := func() {
		disableOnce.Do(func() {
			setter.ClearDNSSlotPorts()
			p.auxUDPDNSMu.Lock()
			p.auxUDPDNS = nil
			p.auxUDPDNSMu.Unlock()
			for _, srv := range servers {
				_ = srv.stop()
			}
		})
	}

	for _, s := range servers {
		g.Go(func() error {
			defer utils.Recover(p.logger)
			if err := s.serve(); err != nil && ctx.Err() == nil {
				p.logger.Warn("auxiliary DNS slot listener stopped unexpectedly; disabling per-nameserver slot pool",
					zap.String("addr", s.srv.Addr), zap.Error(err))
				disablePool()
			}
			return nil
		})
	}

	deadline := time.After(dnsBindTimeout)
	for _, s := range servers {
		select {
		case <-s.settled:
			if !s.serving {
				p.logger.Warn("auxiliary DNS slot server failed to start; disabling per-nameserver slot pool",
					zap.String("addr", s.srv.Addr), zap.Error(s.err))
				disablePool()
				return
			}
		case <-ctx.Done():
			disablePool()
			return
		case <-deadline:
			p.logger.Warn("auxiliary DNS slot servers timed out starting; disabling per-nameserver slot pool")
			disablePool()
			return
		}
	}

	if err := setter.SetDNSSlotPorts(v4Ports, v6Ports); err != nil {
		p.logger.Warn("failed to register auxiliary DNS slot ports with hooks; falling back to single DNS listener",
			zap.Error(err))
		disablePool()
		return
	}
	p.auxUDPDNSMu.Lock()
	p.auxUDPDNS = servers
	p.auxUDPDNSMu.Unlock()
	// Clear BPF slot mappings BEFORE closing auxiliary listeners on ctx shutdown
	// so in-flight packets are never routed to a closed port during teardown.
	g.Go(func() error {
		defer utils.Recover(p.logger)
		<-ctx.Done()
		disablePool()
		return nil
	})
	fields := []zap.Field{
		zap.String("ipv4_bind", bindIP4),
		zap.Uint32("slot0_port", basePort),
		zap.String("ipv4_ports", formatPortRanges(v4Ports)),
		zap.String("ipv4_aux_ports", formatPortRanges(v4Aux)),
		zap.Int("ipv4_slots", len(v4Ports)),
	}
	if len(v6Ports) > 0 {
		fields = append(fields,
			zap.String("ipv6_bind", bindIP6),
			zap.String("ipv6_ports", formatPortRanges(v6Ports)),
			zap.String("ipv6_aux_ports", formatPortRanges(v6Aux)),
			zap.Int("ipv6_slots", len(v6Ports)),
		)
	}
	p.logger.Info("registered per-nameserver UDP DNS slot listeners", fields...)
}

// ephemeralDNSBindAttempts bounds how many OS-assigned ephemeral ports
// bindEphemeralDNS probes when p.DNSPort == 0 before failing with an error.
const ephemeralDNSBindAttempts = 16

func (p *Proxy) listenDNSUDP(ctx context.Context, network, addr string, filterAttacher agent.DNSSlotFilterAttacher) (net.PacketConn, error) {
	if p.listenDNSPacket != nil {
		return p.listenDNSPacket(ctx, network, addr, filterAttacher)
	}
	return listenFilteredDNSPacket(ctx, network, addr, filterAttacher)
}

// bindEphemeralDNS picks an OS-assigned port free for both UDP and TCP on the
// exact redirect targets (bindIP4, and bindIP6 when needV6 is true), retrying
// a bounded number of times on address-in-use/bind-excluded conflicts while
// holding rejected UDP sockets open until return so the OS advances past them.
func (p *Proxy) bindEphemeralDNS(ctx context.Context, bindIP4, bindIP6 string, needV6 bool, filterAttacher agent.DNSSlotFilterAttacher) (net.PacketConn, net.PacketConn, net.Listener, net.Listener, error) {
	var discard []net.PacketConn
	defer func() {
		for _, d := range discard {
			_ = d.Close()
		}
	}()

	var lastErr error
	for attempt := 0; attempt < ephemeralDNSBindAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, nil, err
		}
		pc, err := p.listenDNSUDP(ctx, "udp4", net.JoinHostPort(bindIP4, "0"), filterAttacher)
		if err != nil {
			if errors.Is(err, errDNSFilterAttach) {
				return nil, nil, nil, nil, err
			}
			if neterr.IsAddrInUse(err) || neterr.IsBindExcluded(err) {
				lastErr = err
				continue
			}
			return nil, nil, nil, nil, err
		}
		ua, ok := pc.LocalAddr().(*net.UDPAddr)
		if !ok || ua.Port <= 0 {
			_ = pc.Close()
			return nil, nil, nil, nil, fmt.Errorf("ephemeral DNS UDP socket returned invalid local address %v", pc.LocalAddr())
		}
		actualPort := uint32(ua.Port)
		if (p.Port != 0 && actualPort == p.Port) || (p.agentPort != 0 && actualPort == p.agentPort) {
			discard = append(discard, pc)
			lastErr = fmt.Errorf("ephemeral DNS port %d conflicts with proxy/agent port", actualPort)
			continue
		}
		actualPortStr := strconv.FormatUint(uint64(actualPort), 10)
		ln, err := listenExactDNSTCP(context.Background(), "tcp4", net.JoinHostPort(bindIP4, actualPortStr))
		if err != nil {
			if neterr.IsAddrInUse(err) || neterr.IsBindExcluded(err) {
				discard = append(discard, pc)
				lastErr = err
				continue
			}
			_ = pc.Close()
			return nil, nil, nil, nil, err
		}
		var pc6 net.PacketConn
		if c6, err6 := p.listenDNSUDP(ctx, "udp6", net.JoinHostPort(bindIP6, actualPortStr), filterAttacher); err6 == nil {
			pc6 = c6
		} else if errors.Is(err6, errDNSFilterAttach) {
			_ = pc.Close()
			_ = ln.Close()
			return nil, nil, nil, nil, err6
		} else if !needV6 && bindaddr.IsIPv6Unavailable(err6) {
			// IPv6 is disabled on this host/loopback; IPv4 DNS alone suffices.
		} else if neterr.IsAddrInUse(err6) || neterr.IsBindExcluded(err6) {
			_ = ln.Close()
			discard = append(discard, pc)
			lastErr = err6
			continue
		} else {
			_ = pc.Close()
			_ = ln.Close()
			return nil, nil, nil, nil, err6
		}
		var ln6 net.Listener
		if t6, err6 := listenExactDNSTCP(context.Background(), "tcp6", net.JoinHostPort(bindIP6, actualPortStr)); err6 == nil {
			ln6 = t6
		} else if !needV6 && bindaddr.IsIPv6Unavailable(err6) {
			// IPv6 is disabled on this host/loopback; IPv4 DNS alone suffices.
		} else if neterr.IsAddrInUse(err6) || neterr.IsBindExcluded(err6) {
			if pc6 != nil {
				_ = pc6.Close()
			}
			_ = ln.Close()
			discard = append(discard, pc)
			lastErr = err6
			continue
		} else {
			if pc6 != nil {
				_ = pc6.Close()
			}
			_ = pc.Close()
			_ = ln.Close()
			return nil, nil, nil, nil, err6
		}
		p.DNSPort = actualPort
		return pc, pc6, ln, ln6, nil
	}
	return nil, nil, nil, nil, fmt.Errorf("failed to bind an ephemeral DNS port for both UDP and TCP after %d attempts: %w", ephemeralDNSBindAttempts, lastErr)
}

// bindDNS binds the DNS servers' UDP and TCP sockets on one port: p.DNSPort,
// or, when p.DNSPort is 0, an OS-assigned ephemeral port free for both UDP and
// TCP (SetPortMover applies only to a configured, non-zero p.DNSPort); or,
// where another socket holds a configured port and the port may move
// (SetPortMover), a free one. They bind it alone (no SO_REUSEPORT): with it, a
// second agent bound the same port beside the first, and the kernel then shared
// each one's DNS queries between the two. On every platform both UDP and TCP
// listeners bind the exact concrete redirect target addresses (never 0.0.0.0
// or [::]). When DestInfo implements DNSSlotFilterAttacher, UDP sockets
// attach SO_ATTACH_BPF inside ListenConfig.Control before bind() so slot 0 has
// zero unfiltered receive window. The bind is a stage of the agent's start of
// its own, on the calling goroutine (utils.BeginBootWork), so that a bind that
// stalls is named as the one in progress.
func (p *Proxy) bindDNS(ctx context.Context) (udpConn net.PacketConn, udp6Conn net.PacketConn, tcpLn net.Listener, tcp6Ln net.Listener, err error) {
	defer beginBootWork("the DNS servers' bind")()
	filterAttacher, hasFilter := p.DestInfo.(agent.DNSSlotFilterAttacher)
	if _, hasSlots := p.DestInfo.(agent.DNSSlotPortsSetter); hasSlots {
		if !hasFilter {
			return nil, nil, nil, nil, fmt.Errorf("%w: DestInfo implements DNSSlotPortsSetter without DNSSlotFilterAttacher", errDNSFilterAttach)
		}
		if _, hasTCPGate := p.DestInfo.(agent.TCPDNSCreditVerifier); !hasTCPGate {
			return nil, nil, nil, nil, fmt.Errorf("%w: DestInfo implements DNSSlotPortsSetter without TCPDNSCreditVerifier", errTCPDNSGateMissing)
		}
	}
	if pb := PreBoundSocketsFromContext(ctx); pb != nil {
		if pc, pc6, ln, ln6 := pb.TakeDNSSocketsAll(); pc != nil && ln != nil {
			targets := p.proxyBindTargets()
			if err := verifyTargetsCovered("DNS", targets.DNS, targets.OptionalV6, pb.DNSTargets); err != nil {
				_ = pc.Close()
				_ = ln.Close()
				if pc6 != nil {
					_ = pc6.Close()
				}
				if ln6 != nil {
					_ = ln6.Close()
				}
				return nil, nil, nil, nil, err
			}
			if filterAttacher != nil {
				for _, udpSock := range []net.PacketConn{pc, pc6} {
					if udpSock == nil {
						continue
					}
					sc, ok := udpSock.(syscall.Conn)
					if !ok {
						_ = pc.Close()
						_ = ln.Close()
						if pc6 != nil {
							_ = pc6.Close()
						}
						if ln6 != nil {
							_ = ln6.Close()
						}
						return nil, nil, nil, nil, fmt.Errorf("%w: pre-bound DNS UDP socket does not expose syscall.Conn", errDNSFilterAttach)
					}
					rc, rcErr := sc.SyscallConn()
					if rcErr != nil {
						_ = pc.Close()
						_ = ln.Close()
						if pc6 != nil {
							_ = pc6.Close()
						}
						if ln6 != nil {
							_ = ln6.Close()
						}
						return nil, nil, nil, nil, fmt.Errorf("%w: %w", errDNSFilterAttach, rcErr)
					}
					if attErr := filterAttacher.AttachDNSSlotFilter(rc); attErr != nil {
						_ = pc.Close()
						_ = ln.Close()
						if pc6 != nil {
							_ = pc6.Close()
						}
						if ln6 != nil {
							_ = ln6.Close()
						}
						return nil, nil, nil, nil, fmt.Errorf("%w: %w", errDNSFilterAttach, attErr)
					}
				}
			}
			p.DNSPort = pb.DNSPort
			return pc, pc6, ln, ln6, nil
		}
	}
	bindIP4, bindIP6 := p.resolveAuxDNSBindTargets()
	needV6 := p.shouldBindIPv6DNSSlots()

	if p.DNSPort == 0 {
		return p.bindEphemeralDNS(ctx, bindIP4, bindIP6, needV6, filterAttacher)
	}

	err = p.bindOrMove("DNS server", &p.DNSPort, func(port uint32) error {
		portStr := strconv.FormatUint(uint64(port), 10)
		pc, err := p.listenDNSUDP(ctx, "udp4", net.JoinHostPort(bindIP4, portStr), filterAttacher)
		if err != nil {
			return err
		}
		ln, err := listenExactDNSTCP(context.Background(), "tcp4", net.JoinHostPort(bindIP4, portStr))
		if err != nil {
			_ = pc.Close()
			return err
		}
		var pc6 net.PacketConn
		if c6, err6 := p.listenDNSUDP(ctx, "udp6", net.JoinHostPort(bindIP6, portStr), filterAttacher); err6 == nil {
			pc6 = c6
		} else if !needV6 && bindaddr.IsIPv6Unavailable(err6) {
			// IPv6 is disabled on this host/loopback; IPv4 DNS alone suffices.
		} else {
			_ = pc.Close()
			_ = ln.Close()
			return err6
		}
		var ln6 net.Listener
		if t6, err6 := listenExactDNSTCP(context.Background(), "tcp6", net.JoinHostPort(bindIP6, portStr)); err6 == nil {
			ln6 = t6
		} else if !needV6 && bindaddr.IsIPv6Unavailable(err6) {
			// IPv6 is disabled on this host/loopback; IPv4 DNS alone suffices.
		} else {
			if pc6 != nil {
				_ = pc6.Close()
			}
			_ = pc.Close()
			_ = ln.Close()
			return err6
		}
		udpConn, udp6Conn, tcpLn, tcp6Ln = pc, pc6, ln, ln6
		return nil
	}, func() {
		if udpConn != nil {
			_ = udpConn.Close()
		}
		if udp6Conn != nil {
			_ = udp6Conn.Close()
		}
		if tcpLn != nil {
			_ = tcpLn.Close()
		}
		if tcp6Ln != nil {
			_ = tcp6Ln.Close()
		}
	})
	return udpConn, udp6Conn, tcpLn, tcp6Ln, err
}

// serveDNS serves s until ctx ends, and then stops it.
func (p *Proxy) serveDNS(ctx context.Context, s *dnsServer) error {
	served := make(chan error, 1)
	go func() {
		defer utils.Recover(p.logger)
		served <- s.serve()
	}()
	select {
	case <-ctx.Done():
		return s.stop()
	case err := <-served:
		return err
	}
}

type dnsCacheEntry struct {
	*dns.Msg

	// true if the response came from upstream resolution or a recorded mock.
	// false if we synthesized defaults (fallback).
	FromUpstream bool
}

const (
	// dnsCacheMaxSize is the maximum number of entries in the DNS cache.
	dnsCacheMaxSize = 256
	// dnsCacheTTL is the default time-to-live for cached DNS entries.
	// Entries expire automatically after this duration.
	dnsCacheTTL = 30 * time.Second

	// recordedDNSMocksMaxSize is the maximum number of questions with a
	// resolved answer in the DNS deduplication tracker.
	recordedDNSMocksMaxSize = 1024
	// recordedDNSNegativesMaxSize is the maximum number of negative answers,
	// NXDOMAIN or NODATA, in the DNS deduplication tracker. An app asks many
	// more names that do not exist than names that do: under k8s ndots:5 an
	// external name is asked under each of four search domains first, so its
	// A and AAAA questions add 8 NXDOMAINs, and its AAAA a NODATA, to its one
	// resolved answer. Four times the resolved bound holds those 9 negative
	// answers of 455 names, near the 512 names (A and AAAA) the one shared
	// tracker of 1024 held before negative answers were recorded.
	recordedDNSNegativesMaxSize = 4 * recordedDNSMocksMaxSize
	// recordedDNSMocksTTL is the TTL for recorded DNS mock entries.
	// Recording sessions typically don't last longer than this.
	recordedDNSMocksTTL = 30 * time.Minute

	// nodataRelayLogMaxSize / nodataRelayLogTTL bound the "relayed NODATA"
	// log-dedupe tracker. Deliberately the same shape and numbers as
	// recordedDNSMocks: identical key space (the generateCacheKey
	// (name, qtype) pair, which is app-controlled and therefore unbounded —
	// per-request hostnames and search-domain permutations mint a fresh key
	// every time) and identical lifetime expectations. Re-logging a line
	// after eviction or expiry is harmless — this tracker only suppresses
	// duplicate log output, it carries no replay state — so the bound has
	// no correctness cost.
	nodataRelayLogMaxSize = 1024
	nodataRelayLogTTL     = 30 * time.Minute
)

// newDNSCache creates a new thread-safe, size-bounded, TTL-expiring DNS cache.
func newDNSCache() *lru.Expirable[string, dnsCacheEntry] {
	return lru.NewExpirable[string, dnsCacheEntry](dnsCacheMaxSize, nil, dnsCacheTTL)
}

// shouldCacheDNSResponse reports whether a DNS resolution result is
// eligible for the per-proxy dnsCache.
//
// Only answers marked FromUpstream are cached, in both record and test
// modes: a resolver's answer, and at replay a recorded mock's answer
// (dnsMockAnswer). Synthetic/fallback responses are NOT cached: caching
// a fallback would pin it for 30 s after transient upstream failures.
//
// Record-mode caching is safe against duplicate DNS-mock emission
// because a cache hit short-circuits before resolveUncachedDNSResponse
// is called — which is the only site that invokes recordDNSMock. As a
// second line of defense recordDNSMock has its own (name, qtype)
// dedupe tracker (p.recordedDNSMocks), so even if the cache were
// bypassed the mock stream would still see each query at most once.
// A 30 s TTL is short enough to pick up DNS record changes during a
// long recording session yet long enough to amortise repeated
// resolutions from client libraries that open one TCP connection per
// request.
func shouldCacheDNSResponse(mode models.Mode, resp dnsCacheEntry) bool {
	if !resp.FromUpstream {
		return false
	}
	return mode == models.MODE_TEST || mode == models.MODE_RECORD
}

// dnsRecordDedupe holds the questions recordDNSMock has recorded an answer of
// each kind (dnsAnswerRank) for, so each is recorded once while it stays here.
// Resolved answers and negative ones, NXDOMAIN and NODATA, are kept in bounded,
// TTL-expiring trackers of their own: the many names an app asks that do not
// exist (search-list expansions) never evict a resolved answer, which would be
// recorded again each time its question leaves the dnsCache.
type dnsRecordDedupe struct {
	resolved *lru.Expirable[string, bool]
	negative *lru.Expirable[string, bool]
}

// newRecordedDNSMocksCache creates the bounded, TTL-expiring trackers for DNS
// mock deduplication.
func newRecordedDNSMocksCache() *dnsRecordDedupe {
	return &dnsRecordDedupe{
		resolved: lru.NewExpirable[string, bool](recordedDNSMocksMaxSize, nil, recordedDNSMocksTTL),
		negative: lru.NewExpirable[string, bool](recordedDNSNegativesMaxSize, nil, recordedDNSMocksTTL),
	}
}

// firstAnswer reports whether question's answer of kind rank is not held yet,
// holding it when so, with the key it is held under. Non-atomic Get-then-Add:
// two concurrent first answers can both record, as before.
func (d *dnsRecordDedupe) firstAnswer(question dns.Question, rank int) (string, bool) {
	tracker, key := d.trackerFor(question, rank)
	if _, held := tracker.Get(key); held {
		return key, false
	}
	tracker.Add(key, true)
	return key, true
}

// giveBack lets go of question's answer of kind rank, held by firstAnswer for
// a mock the recording lost as it was handed over (the manager dropped it):
// held, it would skip the question's next answer of that kind as a duplicate
// of an answer no recording holds, for recordedDNSMocksTTL. Its next answer
// is recorded in its place.
func (d *dnsRecordDedupe) giveBack(question dns.Question, rank int) {
	tracker, key := d.trackerFor(question, rank)
	tracker.Remove(key)
}

// trackerFor is the tracker and key question's answer of kind rank is held
// under.
func (d *dnsRecordDedupe) trackerFor(question dns.Question, rank int) (*lru.Expirable[string, bool], string) {
	key := generateDNSDedupeKey(question)
	if rank != dnsRankResolved {
		return d.negative, key + dnsDedupeSuffix[rank]
	}
	return d.resolved, key
}

// Purge empties both trackers in place (see ResetRecordedDNSMocks).
func (d *dnsRecordDedupe) Purge() {
	d.resolved.Purge()
	d.negative.Purge()
}

// newNodataRelayLogCache creates the bounded, TTL-expiring tracker that dedupes
// the "relayed NODATA" Info log to once per (name, qtype). The unanswered
// forward WARN (logUnansweredForward) is deduped by another of the same shape:
// its key space is the same app-controlled (name, qtype).
func newNodataRelayLogCache() *lru.Expirable[string, bool] {
	return lru.NewExpirable[string, bool](nodataRelayLogMaxSize, nil, nodataRelayLogTTL)
}

// shouldLogNodataRelay reports whether the "relayed NODATA" Info line has not
// yet been emitted for this (name, qtype), recording it as emitted when it
// returns true.
//
// Non-atomic Get-then-Add on purpose: this is a log-dedupe, so the worst a
// concurrent race can do is print the same line twice. It mirrors the
// recordedDNSMocks dedupe a few hundred lines below.
//
// Nil-tolerant because the tracker is one optional field on a large struct: a
// construction path that forgets it should lose deduplication, not take the
// DNS server down mid-resolution. (It also keeps the bare &Proxy{} literals in
// this package's tests exercising the surrounding DNS logic.)
func (p *Proxy) shouldLogNodataRelay(key string) bool {
	return firstNotice(p.nodataRelayLogged, key)
}

// firstNotice reports whether key has not been seen by tracker yet, recording
// it as seen when it returns true: the once-per-key gate of a log line. A nil
// tracker sees nothing, so every sighting is a first one.
func firstNotice(tracker *lru.Expirable[string, bool], key string) bool {
	if tracker == nil {
		return true
	}
	if _, dup := tracker.Get(key); dup {
		return false
	}
	tracker.Add(key, true)
	return true
}

// dnsName is name, a DNS question's, as the agent's lines and errors name
// it: its labels' shape beside its tag (models.HostLogName) under the
// session the proxy serves now (its LogKeys; the process's key when it
// serves none). A name is the app's: a tenant's, a customer's. The mocks
// and the report keep it whole.
func (p *Proxy) dnsName(name string) string {
	return p.dnsKeys().HostLogName(name)
}

// dnsKeys is the key of the session the proxy serves now (its LogKeys), nil,
// the process's key, when it serves none: what the DNS proxy's lines name a
// question's name under (dnsName), and its miss's report carries the tag of
// (MockMismatchReport.HostTag).
func (p *Proxy) dnsKeys() *models.LogKeySession {
	if s := p.getSession(); s != nil {
		return s.LogKeys
	}
	return nil
}

func generateCacheKey(name string, qtype uint16) string {
	return fmt.Sprintf("%s-%s", dns.Fqdn(name), dns.TypeToString[qtype])
}

func dnsTypeString(qtype uint16) string {
	if typeName, ok := dns.TypeToString[qtype]; ok {
		return typeName
	}
	return strconv.Itoa(int(qtype))
}

// dnsQuestionFields are the fields a line names question by: its name by its
// labels' shape beside its tag under the session the proxy serves
// (dnsName), its type and its class.
func (p *Proxy) dnsQuestionFields(question dns.Question) []zap.Field {
	return []zap.Field{
		zap.String("query", p.dnsName(question.Name)),
		zap.String("qtype", dnsTypeString(question.Qtype)),
		zap.Uint16("qclass", question.Qclass),
	}
}

func mergeRcode(cur, next int) int {
	// keep success unless we see a failure
	if next == dns.RcodeSuccess {
		return cur
	}
	if cur == dns.RcodeSuccess {
		return next
	}

	// severity preference (helpful for rare multi-question queries)
	if cur == dns.RcodeServerFailure || next == dns.RcodeServerFailure {
		return dns.RcodeServerFailure
	}
	if cur == dns.RcodeRefused || next == dns.RcodeRefused {
		return dns.RcodeRefused
	}
	if cur == dns.RcodeNameError || next == dns.RcodeNameError {
		return dns.RcodeNameError
	}
	return cur
}

func (p *Proxy) ServeDNS(w dns.ResponseWriter, r *dns.Msg) {
	msg := new(dns.Msg)
	msg.SetReply(r)

	session := p.getSession()
	mode := models.GetMode()
	mockingEnabled := true
	if session != nil {
		mode = session.Mode
		mockingEnabled = session.Mocking
	}

	flagsSet := false
	// The run's mock.real (proven switch only): a name entry's questions are
	// answered live, and every answer is booked, so a connection to an
	// address can be named by the one name keploy's DNS gave it.
	rd := p.realList()

	for _, question := range r.Question {
		key := generateCacheKey(question.Name, question.Qtype)
		reqTimestamp := time.Now().UTC()

		var resp dnsCacheEntry
		found := false
		if isLocalhostName(question.Name) {
			// Before the mock.real list, the cache, a mock or an upstream:
			// keploy's DNS answers a localhost name itself, the same in a
			// recording and a replay (localhostDNSResponse).
			resp, found = localhostDNSResponse(question), true
		} else if _, listed := rd.listedNameOf(question.Name); listed {
			resp, found = p.realDNS(question), true
		} else {
			resp, found = p.dnsCache.Get(key)
		}
		if !found {
			// No per-cache-miss log: the dnsCache TTL is 30s, so any
			// unique query (including NXDOMAIN-heavy search-domain
			// expansion that we never record as a mock) cycles through
			// here every 30s and would fill the log on long sessions.
			// Diagnostic value is captured downstream — by upstream
			// failure logs in record mode, by mock-not-found SendError
			// in test mode, and by the deduped "Recording new DNS mock".
			resp = p.resolveUncachedDNSResponse(question, mode, mockingEnabled, reqTimestamp, session)

			if shouldCacheDNSResponse(mode, resp) {
				cached := dnsCacheEntry{Msg: resp.Msg.Copy(), FromUpstream: resp.FromUpstream}
				p.dnsCache.Add(key, cached)
			}
		}
		if rd != nil {
			rd.bookDNSAnswer(question, resp.Answer)
		}

		// Apply flags from the first response (DNS messages normally contain a single question)
		if !flagsSet {
			msg.Authoritative = resp.Authoritative
			msg.RecursionAvailable = resp.RecursionAvailable
			msg.Truncated = resp.Truncated
			flagsSet = true
		}

		// Merge rcode across questions (rare, but safe)
		msg.Rcode = mergeRcode(msg.Rcode, resp.Rcode)

		msg.Answer = append(msg.Answer, resp.Answer...)
		msg.Ns = append(msg.Ns, resp.Ns...)
		msg.Extra = append(msg.Extra, resp.Extra...)
	}

	// Over UDP an answer may be no larger than the client takes: 512 bytes,
	// or the size it advertised with EDNS0 (RFC 1035 4.2.1, RFC 6891 6.2.5).
	// Written whole, a larger one -- gmail.com's MX answer with its extra
	// records -- was cut off by the client's read and failed to parse ("dns:
	// overflowing header size"), while recording and when its mock was
	// replayed. Truncate drops what does not fit, extra records first, and
	// sets TC when it drops any record, so the client can ask over TCP.
	if addr := w.RemoteAddr(); addr != nil && addr.Network() == "udp" {
		msg.Truncate(udpAnswerSize(r))
	}

	err := w.WriteMsg(msg)
	if err != nil {
		utils.LogError(p.logger, err, "failed to write dns info back to the client")
	}
}

// udpAnswerSize is the most a UDP answer to r may be: the EDNS0 buffer size r
// advertises, or 512 bytes.
func udpAnswerSize(r *dns.Msg) int {
	if opt := r.IsEdns0(); opt != nil && int(opt.UDPSize()) > dns.MinMsgSize {
		return int(opt.UDPSize())
	}
	return dns.MinMsgSize
}

// isRedundantSearchExpansion reports whether name is a search-list expansion
// applied to a name that already carried that same suffix — the shape a
// resolver produces while walking its search list past an already-qualified
// name (ndots:5 is the Kubernetes default).
//
// Such a name cannot resolve. When the app asked it while keploy's DNS server
// recorded, its NXDOMAIN is a mock (recordDNSMock below) and the replay serves
// it. One with no mock was not asked then, or its recording holds no NXDOMAIN
// answers: one made before keploy recorded them, or by enterprise
// pkg/agent/proxy/dns_capture.go, which keeps NOERROR answers only. Its
// absence is a name that does not exist, not a gap in what the app depends
// on, so a test does not fail over it.
//
// Decided from the name alone on purpose. #4565 suppresses the same class of
// report but only on a definitive NXDOMAIN from upstream, which makes the
// verdict depend on the resolver being reachable within the forward deadline;
// a timeout or a SERVFAIL then reports a miss for a name that never could have
// had a mock. A name carrying only ONE search suffix is NOT redundant: it is
// a real name, and its miss is still worth reporting.
func (p *Proxy) isRedundantSearchExpansion(name string) bool {
	if len(p.dnsSearch) == 0 || name == "" {
		return false
	}
	q := strings.ToLower(dns.Fqdn(name))
	for _, s := range p.dnsSearch {
		s = strings.ToLower(strings.TrimSuffix(dns.Fqdn(s), "."))
		if s == "" {
			continue
		}
		suffix := "." + s + "."
		if !strings.HasSuffix(q, suffix) {
			continue
		}
		// Strip the trailing ".s", keeping the final dot, and ask whether
		// what remains still ends in the same suffix.
		base := q[:len(q)-len(s)-1]
		if strings.HasSuffix(base, suffix) {
			return true
		}
	}
	return false
}

func (p *Proxy) resolveUncachedDNSResponse(question dns.Question, mode models.Mode, mockingEnabled bool, reqTime time.Time, session *agent.Session) dnsCacheEntry {
	switch mode {
	case models.MODE_TEST:
		// The question's round as it reaches keploy, which its miss carries
		// (StampMark): forwarding it below can take long enough for the
		// replay to begin the next test before the miss is filed, and the
		// miss is listed where its question was asked.
		mark := p.dnsCallRound()
		// Use recorded DNS mocks only.
		if mockingEnabled {
			resp, mocked, err := p.getMockedDNSResponse(question)
			if err != nil {
				p.logger.Error("DNS mock window lookup failed; failing closed with SERVFAIL",
					zap.String("qname", question.Name),
					zap.Uint16("qtype", question.Qtype),
					zap.Error(err))
				if p.errChannel != nil || p.workersServed() {
					now := time.Now()
					report := &models.MockMismatchReport{
						At:            now,
						Protocol:      "DNS",
						ActualSummary: fmt.Sprintf("%s %s", dns.TypeToString[question.Qtype], question.Name),
						Command:       dns.TypeToString[question.Qtype],
						NextSteps:     fmt.Sprintf("Keploy internal error: DNS mock window store read failed (%v); inspect agent logs and disk/temp storage.", err),
						HostTag:       p.dnsKeys().HostTag(question.Name),
					}
					integrations.StampMark(report, mark)
					p.sendDNSMiss(models.ParserError{
						ParserErrorType: models.ErrMockNotFound,
						Err:             fmt.Errorf("keploy internal DNS mock window lookup error for %s (%s): %w", p.dnsName(question.Name), dns.TypeToString[question.Qtype], err),
						At:              now,
						MismatchReport:  report,
					}, question)
				}
				msg := new(dns.Msg)
				msg.SetRcode(&dns.Msg{Question: []dns.Question{question}}, dns.RcodeServerFailure)
				return dnsCacheEntry{Msg: msg}
			}
			if mocked {
				return p.replayDNSAnswer(question, resp)
			}
		}
		// Mock miss (or mocking disabled). Before falling back to a
		// synthetic/NXDOMAIN response, try forwarding to the cluster's
		// real resolver (typically CoreDNS). This is the fix for the
		// sap-demo / mysql.svc.cluster.local case: cluster-internal
		// hostnames are not — and should not be — recorded as mocks, so
		// a miss in replay mode is the expected shape for in-cluster
		// DB / cache / queue connections. Faking them with the proxy's
		// 127.0.0.1 (the legacy default) steers the app at the wrong
		// IP and crashes the DB driver.
		//
		// When mocking is explicitly disabled the operator's intent is
		// "use real traffic", so forwarding is even more clearly the
		// right behaviour than returning a synthetic proxy IP.
		//
		// If the forward succeeds we return the real answer as
		// FromUpstream so the outer cache layer retains it for the
		// usual 30 s — subsequent queries don't hit the network.
		// If the forward fails we fall through to the existing
		// "mock not found" path: same error, same log line, same
		// NXDOMAIN / synthetic fallback. Forwarding is strictly
		// additive.
		//
		// A replay is isolated from the real network by default, so the
		// miss goes only to a resolver inside the replay's own network
		// (replayMissServers: the cluster's DNS, docker's embedded
		// resolver), only for a name that network owns (networkOwnsName),
		// and only for a query type its resolver answers for such a name
		// itself (inNetworkAnswersItself): those resolvers recurse to the
		// host's and public resolvers for any other name, and docker's
		// for every type but A, AAAA and MX of its own names. The host's and public
		// resolvers are asked only when a named knob opens real egress:
		// test.allowEgress "dns", --global-passthrough, or mocking off. A
		// native replay has no in-network resolver, so its misses take the
		// fallback below, as does every name a container or cluster
		// network does not own.
		// Set when upstream answers authoritatively that the name does not
		// exist. Such a name has no mock to miss: a recording that asked it
		// holds its NXDOMAIN, served above, so one that reaches here was not
		// asked while recording or comes from a recording that holds no
		// NXDOMAIN answers. See the mock-miss report below.
		upstreamSaysNameDoesNotExist := false
		// keploy never reports the gRPC service-config probe or a redundant
		// search-list expansion as a miss (both below), so none of the
		// forward's lines (answered, NODATA, negative, failed) calls them one.
		redundantExpansion := mockingEnabled && p.isRedundantSearchExpansion(question.Name)
		reportable := mockingEnabled && !redundantExpansion && !isGrpcServiceConfigProbe(question)
		if fwdResp, fwdErr := p.forwardDNS(question, p.replayMissServers(mockingEnabled, question.Name, question.Qtype)); fwdErr == nil && fwdResp != nil {
			// A RcodeSuccess response splits into two cases by answer count:
			// resolved (>=1 RR) vs NODATA (0 RRs). Both are relayed as-is; only
			// a non-success rcode falls through to the #2006 steering below.
			if fwdResp.Rcode == dns.RcodeSuccess {
				if len(fwdResp.Answer) > 0 {
					// Resolved — relay the real answer. With mocking off no
					// mock was asked, and keploy does not report the queries
					// reportable leaves out, so neither line calls it a miss.
					fields := []zap.Field{
						zap.String("query", p.dnsName(question.Name)),
						zap.String("qtype", dns.TypeToString[question.Qtype]),
						zap.Int("rcode", fwdResp.Rcode),
						zap.Int("answers", len(fwdResp.Answer)),
					}
					switch {
					case reportable:
						p.logger.Debug("DNS mock miss resolved via upstream forward", fields...)
					case mockingEnabled:
						p.logger.Debug("DNS upstream forward answered a query keploy does not report as a miss; relaying upstream answer", fields...)
					default:
						p.logger.Debug("DNS query resolved via upstream forward; mocking disabled", fields...)
					}
					return dnsCacheEntry{Msg: fwdResp, FromUpstream: true}
				}
				// NODATA — NOERROR + zero answer RRs: a *valid* negative answer
				// ("the name exists but has no record of this type"), distinct
				// from NXDOMAIN. Relay it as-is even with mocking enabled. Only
				// NXDOMAIN (name absent) falls through to #2006 proxy-IP steering
				// below; fabricating an A→proxy-IP for a name that authoritatively
				// has no such record would be less correct than the honest empty
				// answer. Kept qtype-agnostic on purpose (the IPv6-only empty-A
				// case is symmetric). See issue #2006 and the regression tests
				// TestResolveUncachedDNSResponse_TestMode_UpstreamNODATA_* for the
				// deliberately-loosened bare-name-A case.
				//
				// Caveat (resolver-config-dependent): the "genuinely-needed
				// unmocked names return NXDOMAIN, not NODATA" assumption holds for
				// bare names on most resolvers, but a search-domain / ndots setup
				// (systemd-resolved, k8s pod DNS) can qualify a name into a zone
				// that answers NODATA — such a name would now get an empty answer
				// instead of being steered. Narrow; validate against the target
				// cluster resolver config if steering unmocked in-cluster names is
				// relied upon.
				//
				// Logging: this branch is on the HOT path — glibc fires A+AAAA for
				// essentially every hostname and every IPv4-only cluster service
				// yields an AAAA NODATA here — so an unconditional Info would spam.
				//   - mocking disabled: not a "mock miss" at all (the operator
				//     wants real DNS); log at Debug.
				//   - mocking enabled: keep it discoverable (a genuinely unrecorded
				//     record of this type also relays empty here) but dedupe to
				//     once per (name,qtype) so the signal survives without the spam.
				//   - mocking enabled for a query keploy does not report (the
				//     gRPC service-config probe, whose empty answer is the normal
				//     one; a redundant search-list expansion): not a miss, Debug.
				switch {
				case reportable:
					if p.shouldLogNodataRelay(generateCacheKey(question.Name, question.Qtype)) {
						p.logger.Info("DNS mock miss: upstream NODATA (empty NOERROR), relaying as valid negative answer (a genuinely unrecorded record of this type would also relay empty here)",
							zap.String("query", p.dnsName(question.Name)),
							zap.String("qtype", dns.TypeToString[question.Qtype]))
					} else {
						p.logger.Debug("DNS mock miss: upstream NODATA, relaying (already logged for this name/qtype)",
							zap.String("query", p.dnsName(question.Name)),
							zap.String("qtype", dns.TypeToString[question.Qtype]))
					}
				case mockingEnabled:
					p.logger.Debug("DNS NODATA (empty NOERROR) for a query keploy does not report as a miss; relaying upstream answer",
						zap.String("query", p.dnsName(question.Name)),
						zap.String("qtype", dns.TypeToString[question.Qtype]))
				default:
					p.logger.Debug("DNS NODATA (empty NOERROR); mocking disabled, relaying real upstream answer",
						zap.String("query", p.dnsName(question.Name)),
						zap.String("qtype", dns.TypeToString[question.Qtype]))
				}
				return dnsCacheEntry{Msg: fwdResp, FromUpstream: true}
			}
			// Upstream returned a genuinely negative answer: NXDOMAIN,
			// SERVFAIL, or any other non-success rcode (REFUSED, NOTIMP,
			// FORMERR, …) — everything except the RcodeSuccess cases handled
			// above.
			// When mocking is disabled the operator wants real DNS
			// behaviour, so honour the upstream negative answer as-is.
			// When mocking is enabled, a negative answer must NOT reach
			// the app: any unknown name should resolve to the proxy IP
			// so eBPF can intercept it and match against recorded mocks
			// (relaying NXDOMAIN crashes apps using bare service names
			// like "localstack" or "postgres" — issue #2006).
			if !mockingEnabled {
				p.logger.Debug("DNS upstream returned negative answer; mocking disabled, returning upstream response",
					zap.String("query", p.dnsName(question.Name)),
					zap.String("qtype", dns.TypeToString[question.Qtype]),
					zap.Int("rcode", fwdResp.Rcode))
				return dnsCacheEntry{Msg: fwdResp, FromUpstream: true}
			}
			// ONLY NXDOMAIN. This branch also covers SERVFAIL, REFUSED,
			// NOTIMP and FORMERR, which mean the resolver could not or would
			// not answer -- they say nothing about whether the name exists,
			// so they stay reportable like an unreachable upstream.
			fields := []zap.Field{
				zap.String("query", p.dnsName(question.Name)),
				zap.String("qtype", dns.TypeToString[question.Qtype]),
				zap.Int("rcode", fwdResp.Rcode),
			}
			if fwdResp.Rcode == dns.RcodeNameError {
				upstreamSaysNameDoesNotExist = true
				// Not a miss: no mock could exist for the name (see the
				// report below), so the line does not call it one.
				p.logger.Debug("DNS name does not exist upstream (NXDOMAIN), so no mock could answer it; falling back to synthetic DNS response", fields...)
			} else if reportable {
				p.logger.Debug("DNS mock miss: upstream returned negative answer; falling back to synthetic DNS response", fields...)
			} else {
				p.logger.Debug("DNS upstream returned negative answer for a query keploy does not report as a miss; falling back to synthetic DNS response", fields...)
			}
		} else if fwdErr != nil {
			fields := []zap.Field{
				zap.String("query", p.dnsName(question.Name)),
				zap.String("qtype", dns.TypeToString[question.Qtype]),
				zap.Error(fwdErr),
			}
			switch {
			case reportable:
				p.logger.Debug("DNS mock miss + upstream forward failed; falling back to synthetic response", fields...)
			case mockingEnabled:
				p.logger.Debug("DNS upstream forward failed for a query keploy does not report as a miss; falling back to synthetic response", fields...)
			default:
				p.logger.Debug("DNS upstream forward failed; mocking disabled, falling back to synthetic response", fields...)
			}
		}
		// grpc-go probes _grpc_config.<target> for a service-config TXT record on
		// EVERY target, and the absence of that record is the normal answer —
		// it means "no service config, use defaults". defaultDNSResponse below
		// already returns exactly that, so for this query the synthetic answer
		// is COMPLETE, not a degraded fallback.
		//
		// Reporting it as a missing mock therefore fails a replay that is
		// behaving correctly: every gRPC test case in a stock grpc-go
		// application reports two DNS mismatches it can do nothing about. That
		// is what the first run of the integrations gRPC e2e lane hit — every
		// test case failed on "Mock mismatch: [DNS] TXT _grpc_config.upstream"
		// without a single gRPC assertion being reached.
		//
		// Narrow on purpose: only the _grpc_config probe. A missing TXT mock for
		// any other name is still a real miss, because an application that reads
		// its own TXT records would be silently served an empty answer.
		if isGrpcServiceConfigProbe(question) {
			p.logger.Debug("no mock for the gRPC service-config TXT probe; "+
				"an empty TXT answer is the correct, complete response",
				zap.String("query", p.dnsName(question.Name)))
			return p.defaultDNSResponse(question)
		}
		// Skipped when upstream said NXDOMAIN: there is no mock to be missing.
		// A recording that asked the name holds its NXDOMAIN and the replay
		// served it above, so a name that reaches here does not exist and the
		// app did not ask it while recording, or its recording holds no
		// NXDOMAIN answers. Kubernetes resolvers reach here routinely: with
		// ndots:5 a name like appdb.ns.svc.cluster.local is first tried as
		// appdb.ns.svc.cluster.local.ns.svc.cluster.local, which NXDOMAINs by
		// design.
		//
		// Everything else that reaches this point is still reported: upstream
		// unreachable, no upstream configured, a non-forwardable qtype, and
		// SERVFAIL/REFUSED/NOTIMP/FORMERR -- none of which tell us the name is
		// absent. (A name that DOES resolve never gets here; it returns
		// upstream's answer above. So after this change DNS-miss reporting
		// fires only when the forwarder itself could not reach a verdict.)
		//
		// The app is unaffected either way -- it still receives the synthetic
		// NOERROR steer below (issue #2006). Only the spurious verdict goes.
		// A redundant search expansion cannot resolve by construction, so it
		// is filtered here rather than on upstream's verdict — that keeps the
		// report from depending on whether the resolver answered at all.
		if redundantExpansion {
			// The only field-visible trace that the name-shape gate fired.
			// Without it a suppressed report and a report that never reached
			// the gate look identical in the agent log.
			p.logger.Debug("DNS query not reported as a miss: redundant search-list expansion, a name that cannot resolve",
				zap.String("query", p.dnsName(question.Name)),
				zap.String("qtype", dns.TypeToString[question.Qtype]),
				zap.Strings("search", p.dnsSearch))
		}
		if mockingEnabled && !upstreamSaysNameDoesNotExist && !redundantExpansion {
			// Send mock not found error if we couldn't match any DNS
			// mock and upstream forwarding also failed.
			p.logger.Debug("mock miss",
				zap.String("protocol", "DNS"),
				zap.String("query", p.dnsName(question.Name)),
				zap.String("qtype", dns.TypeToString[question.Qtype]),
				zap.String("hint", "DNS mocks may be missing. Re-record to capture DNS queries."),
			)
			missed := time.Now()
			report := &models.MockMismatchReport{
				At:            missed,
				Protocol:      "DNS",
				ActualSummary: fmt.Sprintf("%s %s", dns.TypeToString[question.Qtype], question.Name),
				// The query's type names the call; its name is the
				// value it asked for.
				Command:   dns.TypeToString[question.Qtype],
				NextSteps: "DNS mocks may be missing. Re-record to capture DNS queries.",
				// The tag the lines above name the question's name by,
				// for the console and the report to print beside the
				// question whole.
				HostTag: p.dnsKeys().HostTag(question.Name),
			}
			integrations.StampMark(report, mark)
			proxyErr := models.ParserError{
				ParserErrorType: models.ErrMockNotFound,
				Err:             fmt.Errorf("DNS mock not found for query: %s (%s)", p.dnsName(question.Name), dns.TypeToString[question.Qtype]),
				At:              missed,
				MismatchReport:  report,
			}
			p.sendDNSMiss(proxyErr, question)
		}
		return p.defaultDNSResponse(question)

	case models.MODE_RECORD:
		resp, err := p.recordDNSMock(question, reqTime, session)
		if err != nil {
			// The failure's level says whose it is, as realDNS's does.
			// recordDNSMock marks its error errNoUpstreamAnswered when it
			// asked the app's own upstream resolvers and none answered: the
			// SERVFAIL is the one the app's resolver gives, so it is
			// logUnansweredForward's WARN. Any other failure is keploy's own
			// and stays an ERROR, such as public resolvers keploy picked
			// (recordDNSFallback) not answering when it captured none of the
			// app's.
			if errors.Is(err, errNoUpstreamAnswered) {
				p.logUnansweredForward(question, "DNS resolution failed in record mode",
					append(p.dnsQuestionFields(question), zap.Error(err),
						zap.String("app_answer", "SERVFAIL, as a recursive resolver answers when the servers it asks do not; nothing is recorded for the name"))...,
				)
			} else {
				utils.LogError(p.logger, err, "DNS resolution failed in record mode",
					p.dnsQuestionFields(question)...,
				)
			}
			return dnsCacheEntry{
				Msg: &dns.Msg{
					MsgHdr: dns.MsgHdr{Rcode: dns.RcodeServerFailure},
				},
				FromUpstream: false,
			}
		}
		return resp
	default:
		// any other mode -> best-effort defaults
		return p.defaultDNSResponse(question)
	}
}

// isLocalhostName reports whether name is a localhost name (RFC 6761 6.3):
// localhost. itself or any name under it, in any letter case.
func isLocalhostName(name string) bool {
	n := strings.ToLower(dns.Fqdn(name))
	return n == "localhost." || strings.HasSuffix(n, ".localhost.")
}

// localhostDNSResponse is keploy's own answer to a localhost name, the one RFC
// 6761 6.3 asks of a resolver: the loopback address for an address query
// (127.0.0.1 for A, ::1 for AAAA) and, for any other type, NOERROR with no
// record (NODATA: the name exists, it has addresses, but no record of that
// type). It never asks another server, so it is the same in a recording and in
// a replay, needs no mock and is never recorded.
//
// The names never leave the machine they are asked on, so no upstream can
// answer them better, and asking one only costs: grpc-go asks TXT
// _grpc_config.<host> before a client's first connection, and for a localhost
// target that went upstream, where a resolver that did not answer held the
// client back for its timeout. The addresses are the ones an app's own
// resolver gives (a hosts file's localhost entries; systemd-resolved for every
// name under localhost.); ::1 is the loopback address whether or not keploy
// redirects IPv6, as it is in a hosts file.
func localhostDNSResponse(question dns.Question) dnsCacheEntry {
	resp := dnsCacheEntry{Msg: &dns.Msg{MsgHdr: dns.MsgHdr{
		Rcode:              dns.RcodeSuccess,
		Authoritative:      true,
		RecursionAvailable: true,
	}}}
	hdr := dns.RR_Header{Name: question.Name, Rrtype: question.Qtype, Class: dns.ClassINET, Ttl: 3600}
	switch question.Qtype {
	case dns.TypeA:
		resp.Answer = []dns.RR{&dns.A{Hdr: hdr, A: net.IPv4(127, 0, 0, 1)}}
	case dns.TypeAAAA:
		resp.Answer = []dns.RR{&dns.AAAA{Hdr: hdr, AAAA: net.IPv6loopback}}
	}
	return resp
}

// logUnansweredForward logs msg for a query keploy forwarded for the app that
// no upstream resolver answered (a timeout, a refused or a failed exchange),
// and that keploy then answered SERVFAIL.
//
// At WARN, not ERROR, because keploy did not fail: it answered as a recursive
// resolver answers when the servers it asks do not (SERVFAIL), so the app got
// the failure its own resolver would have given it, and nothing keploy keeps
// is lost: a failed answer is never a mock (recordDNSMock records NOERROR
// answers only), and a mock.real name is never recorded. The app did see a
// DNS failure, which can shape what it did while it was recorded, so the line
// is said at the level an operator reads. It is a WARN once per (name, qtype)
// every 30 minutes and Debug in between: a failed answer is not cached, so
// every retry of an app comes back here, and an upstream that stays down would
// otherwise repeat the line for as long. The tracker (unansweredForwardLogged)
// holds the last 1024 questions for 30 minutes each, and a new recording
// session clears it (ResetRecordedDNSMocks).
func (p *Proxy) logUnansweredForward(question dns.Question, msg string, fields ...zap.Field) {
	if firstNotice(p.unansweredForwardLogged, generateCacheKey(question.Name, question.Qtype)) {
		p.logger.Warn(msg, fields...)
		return
	}
	p.logger.Debug(msg, fields...)
}

// isGrpcServiceConfigProbe reports whether q is grpc-go's service-config
// lookup: a TXT query for _grpc_config.<target>.
//
// grpc-go's default (dns) resolver issues one per target. The record has no
// bearing on the RPCs keploy captures, and its absence is the normal answer.
func isGrpcServiceConfigProbe(q dns.Question) bool {
	return q.Qtype == dns.TypeTXT && strings.HasPrefix(strings.ToLower(q.Name), "_grpc_config.")
}

func (p *Proxy) defaultDNSResponse(question dns.Question) dnsCacheEntry {
	// Default synthesized responses should be NOERROR.
	resp := dnsCacheEntry{
		Msg: &dns.Msg{
			MsgHdr: dns.MsgHdr{
				Rcode:              dns.RcodeSuccess,
				Authoritative:      true,
				RecursionAvailable: true,
			},
		},
		FromUpstream: false,
	}

	switch question.Qtype {
	case dns.TypeA:
		p.logger.Debug("using synthesized A fallback for DNS query",
			append(p.dnsQuestionFields(question), zap.String("proxy_ip4", p.IP4))...,
		)
		resp.Answer = []dns.RR{&dns.A{
			Hdr: dns.RR_Header{Name: question.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 3600},
			A:   net.ParseIP(p.IP4),
		}}
		return resp

	case dns.TypeAAAA:
		// When EnableIPv6Redirect is set, the BPF cgroup program rewrites
		// native IPv6 destinations (including ::1) to the proxy's native IPv6
		// target (or v4-mapped on IPv4-only containers for dual-stack sockets),
		// so it is safe — and in fact required on modern Linux distros
		// where glibc prefers ::1 over 127.0.0.1 — to answer AAAA with
		// the proxy's v6 address. Mirror the TypeA path symmetrically.
		//
		// With the flag disabled we preserve the legacy behaviour of
		// returning an empty AAAA answer: synthesising ::1 in a v4-only
		// environment (no v6 redirect) would point clients at an
		// unreachable destination.
		if p.EnableIPv6Redirect {
			proxyIP6 := net.ParseIP(p.IP6)
			if proxyIP6 == nil {
				// Fallback to v4-mapped ::ffff:<IP4> if p.IP6 is not a
				// valid address (defensive — p.IP6 is hard-coded to ::1
				// in New() today but could be overridden in docker mode).
				if v4 := net.ParseIP(p.IP4); v4 != nil {
					proxyIP6 = v4.To16()
				}
			}
			if proxyIP6 != nil {
				resp.Answer = []dns.RR{&dns.AAAA{
					Hdr:  dns.RR_Header{Name: question.Name, Rrtype: dns.TypeAAAA, Class: dns.ClassINET, Ttl: 3600},
					AAAA: proxyIP6,
				}}
				return resp
			}
			// fall through to empty AAAA response if we could not build an answer
		}
		return resp

	case dns.TypeSRV:
		// Special handling for MongoDB SRV queries
		if strings.HasPrefix(question.Name, "_mongodb._tcp.") {
			baseDomain := strings.TrimPrefix(question.Name, "_mongodb._tcp.")
			resp.Answer = []dns.RR{&dns.SRV{
				Hdr:      dns.RR_Header{Name: dns.Fqdn(question.Name), Rrtype: dns.TypeSRV, Class: dns.ClassINET, Ttl: 3600},
				Priority: 0,
				Weight:   0,
				Port:     27017,
				Target:   dns.Fqdn("mongodb." + baseDomain),
			}}
			return resp
		}
		p.logger.Debug("sending default SRV record response")
		resp.Answer = []dns.RR{&dns.SRV{
			Hdr:      dns.RR_Header{Name: question.Name, Rrtype: dns.TypeSRV, Class: dns.ClassINET, Ttl: 3600},
			Priority: 0,
			Weight:   0,
			Port:     8080,
			Target:   dns.Fqdn("keploy.proxy"),
		}}
		return resp

	case dns.TypeTXT:
		// Always return no TXT records (empty answer). Avoid bogus TXT payloads.
		p.logger.Debug("skipping TXT answer (configured to always return empty TXT)")
		return resp

	case dns.TypeMX:
		p.logger.Debug("sending default MX record response")
		resp.Answer = []dns.RR{&dns.MX{
			Hdr:        dns.RR_Header{Name: dns.Fqdn(question.Name), Rrtype: dns.TypeMX, Class: dns.ClassINET, Ttl: 3600},
			Preference: 10,
			Mx:         dns.Fqdn("mail." + question.Name),
		}}
		return resp

	default:
		p.logger.Debug("Ignoring unsupported DNS query type", zap.Int("query type", int(question.Qtype)))
		return resp
	}
}

// dnsCallRound is the run's store's round now (integrations.MarkCallRound),
// as a DNS question reaches keploy; the zero CallRound with no store.
func (p *Proxy) dnsCallRound() integrations.CallRound {
	mgr := p.getMockManager()
	if mgr == nil {
		return integrations.CallRound{}
	}
	return integrations.MarkCallRound(mgr)
}

func (p *Proxy) getMockedDNSResponse(question dns.Question) (dnsCacheEntry, bool, error) {
	mgr := p.getMockManager()
	if mgr == nil {
		return dnsCacheEntry{}, false, nil
	}

	// DNS mocks are stateless config mocks — no need to consume or
	// bump SortOrder. Just find and return the matching response.
	filteredMocks, unfilteredMocks, err := mgr.GetStatelessMocksWithErr(models.DNS, question.Name)
	if err != nil {
		return dnsCacheEntry{}, false, err
	}
	if len(filteredMocks) == 0 && len(unfilteredMocks) == 0 {
		return dnsCacheEntry{}, false, nil
	}

	// A question may hold up to three recorded answers, one of each kind
	// (recordDNSMock): resolved, NODATA and NXDOMAIN. The replay serves the
	// best (dnsMockRank), the first recorded of that kind, filtered mocks
	// before unfiltered ones. Only that one's records are decoded whole.
	var best *models.Mock
	bestRank := -1
	for _, mocks := range [][]*models.Mock{filteredMocks, unfilteredMocks} {
		for _, mock := range mocks {
			if mock == nil || !dnsRequestMatches(mock.Spec.DNSReq, question) {
				continue
			}
			if rank := dnsMockRank(mock.Spec.DNSResp); rank > bestRank {
				best, bestRank = mock, rank
			}
		}
	}
	if best == nil {
		return dnsCacheEntry{}, false, nil
	}
	return dnsMockAnswer(best, p.logger), true, nil
}

// replayDNSAnswer is a replay's answer to question, whose best recorded answer
// is recorded (getMockedDNSResponse). A negative one, NODATA or NXDOMAIN, says
// what the name was while recording, as for a container or service not up
// yet. So for a name the replay's own network owns, its resolver is asked
// first (inNetworkServers), and its answer is served when it ranks above the
// recorded one: a container that exists at replay resolves, as it did before
// keploy recorded negative answers. Every other name, and every name of a
// native replay, which has no in-network resolver, gets the recorded answer,
// as does an owned name the network does not resolve better or whose resolver
// does not answer.
func (p *Proxy) replayDNSAnswer(question dns.Question, recorded dnsCacheEntry) dnsCacheEntry {
	rank := dnsAnswerRank(recorded.Msg)
	if rank == dnsRankResolved {
		return recorded
	}
	live, err := p.forwardDNS(question, p.inNetworkServers(question.Name, question.Qtype))
	if err != nil || dnsAnswerRank(live) <= rank {
		return recorded
	}
	p.logger.Debug("DNS answer recorded as negative; the replay's own network answers the name better, serving its answer",
		zap.String("query", p.dnsName(question.Name)),
		zap.String("qtype", dns.TypeToString[question.Qtype]),
		zap.String("recorded_rcode", dns.RcodeToString[recorded.Rcode]),
		zap.Int("answers", len(live.Answer)))
	return dnsCacheEntry{Msg: live, FromUpstream: true}
}

// dnsMockAnswer is the answer recorded in mock, a DNS mock.
func dnsMockAnswer(mock *models.Mock, logger *zap.Logger) dnsCacheEntry {
	resp := dnsCacheEntry{
		Msg: &dns.Msg{
			MsgHdr: dns.MsgHdr{
				Rcode:              dns.RcodeSuccess,
				Authoritative:      true,
				RecursionAvailable: true,
			},
		},
		FromUpstream: true,
	}

	if mock.Spec.DNSResp != nil {
		resp.Rcode = mock.Spec.DNSResp.Rcode
		resp.Authoritative = mock.Spec.DNSResp.Authoritative
		resp.RecursionAvailable = mock.Spec.DNSResp.RecursionAvailable
		resp.Truncated = mock.Spec.DNSResp.Truncated

		resp.Answer = decodeDNSRRs(logger, mock.Spec.DNSResp.Answers)
		resp.Ns = decodeDNSRRs(logger, mock.Spec.DNSResp.Ns)
		resp.Extra = decodeDNSRRs(logger, mock.Spec.DNSResp.Extra)
	}

	return resp
}

func dnsRequestMatches(recorded *models.DNSReq, question dns.Question) bool {
	if recorded == nil {
		return false
	}
	if recorded.Qtype != 0 && recorded.Qtype != question.Qtype {
		return false
	}
	if recorded.Qclass != 0 && recorded.Qclass != question.Qclass {
		return false
	}
	return strings.EqualFold(dns.Fqdn(recorded.Name), dns.Fqdn(question.Name))
}

func decodeDNSRRs(logger *zap.Logger, rrs []string) []dns.RR {
	if len(rrs) == 0 {
		return nil
	}
	decoded := make([]dns.RR, 0, len(rrs))
	for _, raw := range rrs {
		if rr, ok := decodeDNSRR(logger, raw); ok {
			decoded = append(decoded, rr)
		}
	}
	return decoded
}

// decodeDNSRR is raw, a record recorded in zone format (encodeDNSRRs),
// decoded; ok is false for a string that does not parse or that holds no
// record (an empty line or a comment, which dns.NewRR returns as a nil
// record), as a hand edit can leave a mock. decodeDNSRRs leaves such a string
// out of the answer served. Served, its nil record crashed keploy's agent: a
// nil pointer dereference when the replay copied the answer into its
// dnsCache.
func decodeDNSRR(logger *zap.Logger, raw string) (rr dns.RR, ok bool) {
	rr, err := dns.NewRR(raw)
	if err != nil || rr == nil {
		if logger != nil {
			// Its size, never its text: a recorded answer names the host
			// it answered, and the parser's error quotes the token it
			// refused (withheld).
			logger.Debug("failed to parse dns rr", zap.Int("rr_bytes", len(raw)), zap.Error(utils.WithholdInput(err)))
		}
		return nil, false
	}
	return rr, true
}

func encodeDNSRRs(rrs []dns.RR) []string {
	if len(rrs) == 0 {
		return nil
	}
	encoded := make([]string, 0, len(rrs))
	for _, rr := range rrs {
		if rr == nil {
			continue
		}
		encoded = append(encoded, rr.String())
	}
	return encoded
}

// recordableDNSRcode reports whether a resolver's answer with rcode is
// recorded as a DNS mock: NOERROR, with its records or with none (NODATA: the
// name has no record of the type), and NXDOMAIN (the name does not exist).
// Each is what the app got, with the SOA whose TTL tells its resolver how long
// to keep a negative verdict, and an isolated replay can only serve what was
// recorded: an app that asks for AAAA of a host /etc/hosts holds as IPv4 only
// gets NXDOMAIN at every request, and each was a mock miss at replay.
//
// SERVFAIL, REFUSED, NOTIMP, FORMERR and the rest are not recorded: they say
// the resolver could not or would not answer at that moment, nothing about
// the name, so serving one at replay would fail the app on a failure that was
// the resolver's.
func recordableDNSRcode(rcode int) bool {
	return rcode == dns.RcodeSuccess || rcode == dns.RcodeNameError
}

// The kinds of a resolver's answer to a question, in the order a replay
// prefers them (getMockedDNSResponse): NXDOMAIN, the name does not exist;
// NODATA, NOERROR with no answer, the name exists with no record of the type;
// resolved, NOERROR with records. A name's answers can change while recording
// (a service not up yet), and the better kind is what the app got once the
// name existed: musl's getaddrinfo fails a name whose AAAA question answers
// NXDOMAIN even when its A question resolved, where NODATA lets it resolve.
const (
	dnsRankNXDOMAIN = iota
	dnsRankNODATA
	dnsRankResolved
)

// dnsAnswerRank is m's kind.
func dnsAnswerRank(m *dns.Msg) int {
	return dnsRank(m.Rcode, len(m.Answer))
}

// dnsMockRank is the kind of the answer recorded in resp as dnsMockAnswer
// serves it: its rcode, and whether one of its answer records decodes, since
// decodeDNSRRs leaves out the ones that do not. So a mock whose answer
// records all fail to decode, which keploy never writes but a hand edit can,
// ranks as the NODATA it is served as, under a valid resolved answer recorded
// after it. Answer records are decoded up to the first that decodes; the
// served mock's records are decoded whole by dnsMockAnswer. A mock with no
// response is served as NOERROR with no answer: NODATA.
func dnsMockRank(resp *models.DNSResp) int {
	if resp == nil {
		return dnsRankNODATA
	}
	answers := 0
	if slices.ContainsFunc(resp.Answers, func(raw string) bool {
		_, ok := decodeDNSRR(nil, raw)
		return ok
	}) {
		answers = 1
	}
	return dnsRank(resp.Rcode, answers)
}

// dnsRank is the kind of an answer with rcode and that many answer records.
// NXDOMAIN is negative even with records (a CNAME to a name that does not
// exist). Another rcode, which keploy does not record, ranks with NXDOMAIN.
func dnsRank(rcode, answers int) int {
	if rcode != dns.RcodeSuccess {
		return dnsRankNXDOMAIN
	}
	if answers == 0 {
		return dnsRankNODATA
	}
	return dnsRankResolved
}

// dnsDedupeSuffix keeps a question's negative answers of each kind apart in
// recordedDNSMocks, so each kind is recorded once.
var dnsDedupeSuffix = [...]string{dnsRankNXDOMAIN: ":nxdomain", dnsRankNODATA: ":nodata", dnsRankResolved: ""}

// generateDNSDedupeKey creates a unique key for DNS mock deduplication.
// The key is based solely on the DNS question (name + type + class).
// Response data (IP addresses, etc.) is intentionally excluded because services
// like AWS SQS return different IPs on every query via round-robin / load balancing,
// which would defeat deduplication and produce thousands of duplicate mocks.
// For test replay, a single recorded response is sufficient.
func generateDNSDedupeKey(question dns.Question) string {
	return fmt.Sprintf("%s:%d:%d",
		strings.ToLower(dns.Fqdn(question.Name)),
		question.Qtype,
		question.Qclass,
	)
}

// recordDNSFallback is what a recording's lookup asks when keploy captured
// no upstream resolver of the app's at startup (captureDNSUpstream): public
// resolvers keploy picked, as host:port. recordDNSTimeout caps each exchange
// of the lookup. Both are vars only so a test can point the fallback at a
// resolver that does not answer, and need not wait 5 s for one.
var (
	recordDNSFallback = []string{"8.8.8.8:53", "1.1.1.1:53"}
	recordDNSTimeout  = 5 * time.Second
)

func (p *Proxy) recordDNSMock(question dns.Question, reqTime time.Time, session *agent.Session) (dnsCacheEntry, error) {
	// Prefer the upstream resolver list captured once at proxy
	// startup (see captureDNSUpstream). This is critical in sidecar
	// deployments where the app-container resolv.conf has been
	// rewritten so the `nameserver` entry is 127.0.0.1 and DNS
	// traffic is redirected to the agent's port 26789 via iptables/
	// eBPF (resolv.conf entries themselves are IP-only and carry no
	// port). Re-reading the file here would either (a) discover the
	// loopback entry and forward queries back at ourselves, or
	// (b) discover nothing at all. Capturing once at startup pins
	// the REAL cluster resolvers.
	//
	// The public-DNS fallback (recordDNSFallback: 8.8.8.8 / 1.1.1.1) is
	// asked when keploy captured no upstream of the app's: resolv.conf
	// is missing or unreadable, or names no resolver keploy can use (no
	// nameserver given as a plain IP, or only keploy's own listener),
	// or on Windows when no adapter that is up has a DNS server. The
	// forwarder treats this as "no upstream" and we would otherwise be
	// stuck. Those servers are keploy's pick, not the app's, so a
	// failure to reach them is not marked errNoUpstreamAnswered, and it
	// stays an ERROR.
	type upstreamTarget struct {
		server string
		addr   string
	}
	var targets []upstreamTarget
	appUpstream := p.hasDNSUpstream()
	if appUpstream {
		for _, server := range p.dnsUpstreamServers {
			targets = append(targets, upstreamTarget{
				server: server,
				addr:   net.JoinHostPort(server, p.dnsUpstreamPort),
			})
		}
	} else {
		// captureDNSUpstream already logs once at startup if it cannot
		// snapshot a real resolver, so we don't re-log per-query here
		// (that path runs on every cache miss and would burst the log).
		for _, addr := range recordDNSFallback {
			targets = append(targets, upstreamTarget{server: addr, addr: addr})
		}
	}

	c := new(dns.Client)
	c.Timeout = recordDNSTimeout

	m := new(dns.Msg)
	m.SetQuestion(question.Name, question.Qtype)
	m.RecursionDesired = true

	var (
		in         *dns.Msg
		resolveErr error
	)

	// The servers are asked as the application's resolver asks them
	// (upstreamSearch): past a server's failure or refusal on every OS, and
	// on Windows adapter by adapter, so a recording holds the answer the
	// application gets.
	search := newUpstreamSearch(p.dnsUpstreamAdapter)
	for _, target := range targets {
		server, addr := target.server, target.addr
		if search.passes(server) {
			continue
		}
		// Per-server-attempt logs fire on every cache miss (worst case, multiple
		// servers per miss) so we keep only the diagnostic ones — silent success
		// path, log the rare failure / truncation / TCP-retry transitions.
		c.Net = "udp"
		resp, _, err := p.exchange(c, m, addr)
		if err != nil {
			resolveErr = err
			p.logger.Debug("upstream DNS exchange failed",
				append(p.dnsQuestionFields(question),
					zap.String("upstream_addr", addr),
					zap.String("transport", c.Net),
					zap.Error(err),
				)...,
			)
			continue
		}

		if resp != nil && resp.Truncated {
			p.logger.Debug("upstream DNS response truncated; retrying over TCP",
				append(p.dnsQuestionFields(question), zap.String("upstream_addr", addr))...,
			)
			c.Net = "tcp"
			resp, _, err = p.exchange(c, m, addr)
			if err != nil {
				resolveErr = err
				p.logger.Debug("upstream DNS TCP retry failed",
					append(p.dnsQuestionFields(question),
						zap.String("upstream_addr", addr),
						zap.String("transport", c.Net),
						zap.Error(err),
					)...,
				)
				continue
			}
		}

		if resp != nil {
			if !search.ends(server, resp) {
				p.logger.Debug("upstream DNS server did not answer the name (a failure, a refusal, or its adapter denies it); asking the next server",
					append(p.dnsQuestionFields(question),
						zap.String("upstream_addr", addr),
						zap.String("rcode", dns.RcodeToString[resp.Rcode]),
					)...,
				)
				continue
			}
			in = resp
			resolveErr = nil
			break
		}
	}
	// No server's answer was the answer: every adapter that answered said
	// the name does not exist (the preferred adapter's NXDOMAIN is the
	// answer), or every server that answered failed or refused (the first
	// failure is), whatever a later server's transport error was.
	if in == nil {
		if answer := search.answer(); answer != nil {
			in, resolveErr = answer, nil
		}
	}

	if resolveErr != nil {
		err := fmt.Errorf("failed to resolve DNS query for %s: %w", p.dnsName(question.Name), resolveErr)
		if appUpstream {
			// It asked the app's own upstream resolvers and none answered.
			err = fmt.Errorf("%w: %w", errNoUpstreamAnswered, err)
		}
		return dnsCacheEntry{}, err
	}
	if in == nil {
		return dnsCacheEntry{}, fmt.Errorf("nil DNS response for %s", p.dnsName(question.Name))
	}

	resp := dnsCacheEntry{
		Msg:          in,
		FromUpstream: true,
	}

	// If no session, we still return resolved response but skip recording.
	if session == nil || session.MC == nil {
		return resp, nil
	}

	// Only the resolver's answers about the name are recorded (see
	// recordableDNSRcode). A failure to answer is not: it re-enters
	// recordDNSMock every 30s once the dnsCache TTL elapses, so this path is
	// silent, or it would fill the agent log for a whole recording against a
	// chatty client.
	if !recordableDNSRcode(in.Rcode) {
		return resp, nil
	}

	// ========== DNS MOCK DEDUPLICATION ==========
	// Generate a unique key based on the DNS query (ignoring response IPs).
	// If we've already recorded a mock for this query, skip recording.
	// Silent on the dedup-hit path: this fires on every cache miss after
	// the first record (every 30s once the dnsCache TTL elapses) for the
	// duration of the dedup tracker TTL — a debug log here would burst
	// just like the resolver-failure path above.
	//
	// Each kind of answer (dnsAnswerRank) is recorded once: a name that did
	// not resolve at first (a service not up yet) and did later keeps its
	// later answer, which a replay serves before the earlier one
	// (getMockedDNSResponse).
	rank := dnsAnswerRank(in)
	_, first := p.recordedDNSMocks.firstAnswer(question, rank)
	if !first {
		return resp, nil
	}
	// ============================================

	resTime := time.Now().UTC()
	mock := &models.Mock{
		Version: models.GetVersion(),
		Name:    "mocks",
		Kind:    models.DNS,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"name":  "DNS",
				"qtype": dns.TypeToString[question.Qtype],
				"type":  "config",
			},
			DNSReq: &models.DNSReq{
				Name:   dns.Fqdn(question.Name),
				Qtype:  question.Qtype,
				Qclass: question.Qclass,
			},
			DNSResp: &models.DNSResp{
				Rcode:              in.Rcode,
				Authoritative:      in.Authoritative,
				RecursionAvailable: in.RecursionAvailable,
				Truncated:          in.Truncated,
				Answers:            encodeDNSRRs(in.Answer),
				Ns:                 encodeDNSRRs(in.Ns),
				Extra:              encodeDNSRRs(in.Extra),
			},
			ReqTimestampMock: reqTime,
			ResTimestampMock: resTime,
		},
	}

	// One log per UNIQUE (name, qtype, kind) — bounded by the dedupe
	// trackers' sizes so this is naturally rate-limited. Keep counts only; full
	// answer/ns/extra string dumps would balloon log size for chatty clients.
	// Its dedupe key is not named: it is the question's name whole, which
	// the query field names by its shape and tag (dnsQuestionFields).
	p.logger.Debug("Recording new DNS mock",
		append(p.dnsQuestionFields(question),
			zap.Int("rcode", in.Rcode),
			zap.Int("answer_count", len(in.Answer)),
			zap.Int("ns_count", len(in.Ns)),
			zap.Int("extra_count", len(in.Extra)),
		)...,
	)

	// DNS is a separate key-value map, not a streaming parser; each
	// (name, qtype) unique query is captured exactly once via the
	// p.recordedDNSMocks dedupe above, independent of whether the
	// first app request has been seen. Route every DNS mock through
	// SyncMockManager so its outChanMu also guards the send against
	// a concurrent CloseOutChan during proxy shutdown — a bare
	// `session.MC <- mock` here would race the close.
	//
	// SendConfigMock is the bypass-buffering path: unlike AddMock
	// it does not observe firstReqSeen, matching the original async
	// behavior of always forwarding immediately. The Synchronous
	// path keeps AddMock so its session-level ordering (startup
	// buffer then flush) stays intact.
	//
	// SetOutputChannel is safe to call on every DNS mock because it
	// is now idempotent: a same-pointer re-bind (this hot path) is
	// a no-op, and a post-Close same-pointer call deliberately does
	// NOT reset outChanClosed — see SetOutputChannel's doc. DNS
	// needs to be able to bind the channel the first time a query
	// arrives, which may precede the first TCP connection that
	// otherwise triggers proxy.buildRecordSession's SetOutputChannel.
	//
	// A mock the manager drops (counted and said there) gives its question
	// back (giveBack), so its next answer is recorded.
	if mgr := syncMock.Get(); mgr != nil {
		mgr.SetOutputChannel(session.MC)
		var drop syncMock.MockDrop
		if session.Synchronous {
			drop = mgr.AddMock(mock)
		} else {
			drop = mgr.SendConfigMock(mock)
		}
		if drop.Dropped() {
			p.recordedDNSMocks.giveBack(question, rank)
		}
	}
	return resp, nil
}

// stopDNSServers stops both DNS servers by dnsServer.stop, the rule serveDNS
// stops each by as its context ends: whichever comes first shuts a server
// down, and the other gets its result. Before StartProxy built them there is
// nothing to stop.
func (p *Proxy) stopDNSServers() error {
	var errs []error
	if setter, ok := p.DestInfo.(agent.DNSSlotPortsSetter); ok {
		setter.ClearDNSSlotPorts()
	}
	p.auxUDPDNSMu.Lock()
	aux := p.auxUDPDNS
	p.auxUDPDNS = nil
	p.auxUDPDNSMu.Unlock()
	for _, s := range aux {
		if s != nil {
			errs = append(errs, s.stop())
		}
	}
	for _, s := range []*dnsServer{p.tcpDNS, p.tcp6DNS, p.udpDNS, p.udp6DNS} {
		if s != nil {
			errs = append(errs, s.stop())
		}
	}
	return errors.Join(errs...)
}

var nsSwitchConfig = "/etc/nsswitch.conf"

const nsSwitchPerm = 0644

// setting up the dns routing for the linux system
func (p *Proxy) setupNsswitchConfig() error {
	if SkipNsswitchForTest {
		return nil
	}
	if _, err := os.Stat(nsSwitchConfig); err == nil {
		data, err := os.ReadFile(nsSwitchConfig)
		if err != nil {
			utils.LogError(p.logger, err, "failed to read the nsswitch.conf file from system")
			return errors.New("failed to setup the nsswitch.conf file to redirect the DNS queries to proxy")
		}

		p.nsswitchData = data

		lines := strings.Split(string(data), "\n")
		for i, line := range lines {
			if strings.HasPrefix(line, "hosts:") {
				lines[i] = "hosts: files dns"
			}
		}

		data = []byte(strings.Join(lines, "\n"))

		err = writeNsswitchConfig(p.logger, nsSwitchConfig, data, nsSwitchPerm)
		if err != nil {
			return errors.New("failed to setup the nsswitch.conf file to redirect the DNS queries to proxy")
		}

		p.logger.Debug("Successfully written to nsswitch config of linux")
	}
	return nil
}

// resetNsSwitchConfig resets the hosts config of nsswitch of the system
func (p *Proxy) resetNsSwitchConfig() error {
	if SkipNsswitchForTest {
		return nil
	}
	data := p.nsswitchData

	err := writeNsswitchConfig(p.logger, nsSwitchConfig, data, nsSwitchPerm)
	if err != nil {
		return errors.New("failed to reset the nsswitch.conf back to the original state")
	}

	p.logger.Debug("Successfully reset the nsswitch config of linux")
	return nil
}

// preBound is the socket srv was handed bound (startDNSServers), or nil.
func preBound(srv *dns.Server) io.Closer {
	if srv.Listener != nil {
		return srv.Listener
	}
	if srv.PacketConn != nil {
		return srv.PacketConn
	}
	return nil
}

// preBoundReady verifies that a pre-bound socket handed to srv is still open
// before miekg/dns enters ActivateAndServe. miekg/dns invokes NotifyStartedFunc
// before Accept on TCP (every OS) and before ReadFrom on UDP on Windows (where
// miekg/dns's setUDPSocketOptions is a no-op). Without this check, a socket
// closed between bindDNS and ActivateAndServe settles the server as serving and
// lets startDNSServers return nil while serve fails immediately on the closed
// socket. A non-nil socket that does not implement syscall.Conn fails closed so
// an unverifiable wrapper can never bypass the check silently.
func preBoundReady(srv *dns.Server) error {
	sock := preBound(srv)
	if sock == nil {
		return nil
	}
	sc, ok := sock.(syscall.Conn)
	if !ok {
		return fmt.Errorf("cannot verify the DNS socket is serving: %T does not expose its OS handle", sock)
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		return err
	}
	return raw.Control(func(uintptr) {})
}
