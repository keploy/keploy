package proxy

import (
	"context"
	"crypto/rand"
	"fmt"
	"math/big"
	"net"
	"net/netip"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/neterr"
	"go.keploy.io/server/v3/utils"
	"go.keploy.io/server/v3/utils/bindaddr"
	"go.keploy.io/server/v3/utils/portholder"
	"go.uber.org/zap"
)

// PreBoundSockets holds the already-bound concrete loopback proxy TCP
// listener(s) and DNS UDP+TCP sockets for a native agent whose hooks read
// their proxy/DNS ports when constructed (macOS, Windows). Binding and holding
// these sockets before hook construction eliminates any check-then-bind window
// between port selection and StartProxy while keeping every listener strictly
// on concrete redirect targets (never wildcard 0.0.0.0 or ::).
type PreBoundSockets struct {
	mu      sync.Mutex
	proxyLn net.Listener
	dnsUDP  net.PacketConn
	dnsUDP6 net.PacketConn
	dnsTCP  net.Listener
	dnsTCP6 net.Listener

	ProxyPort    uint32
	DNSPort      uint32
	ProxyTargets []bindaddr.SpecificAddr
	DNSTargets   []bindaddr.SpecificAddr
}

type preBoundContextKey struct{}

// WithPreBoundSockets attaches s to ctx so Proxy.StartProxy takes ownership of
// the already-bound proxy and DNS sockets without closing or re-binding them.
func WithPreBoundSockets(ctx context.Context, s *PreBoundSockets) context.Context {
	if s == nil {
		return ctx
	}
	return context.WithValue(ctx, preBoundContextKey{}, s)
}

// PreBoundSocketsFromContext returns the PreBoundSockets attached to ctx, or
// nil if none were attached.
func PreBoundSocketsFromContext(ctx context.Context) *PreBoundSockets {
	if ctx == nil {
		return nil
	}
	s, _ := ctx.Value(preBoundContextKey{}).(*PreBoundSockets)
	return s
}

// TakeProxyListener transfers ownership of the pre-bound proxy TCP listener to
// the caller. Subsequent calls return nil.
func (s *PreBoundSockets) TakeProxyListener() net.Listener {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ln := s.proxyLn
	s.proxyLn = nil
	return ln
}

// TakeDNSSockets transfers ownership of the primary IPv4 pre-bound DNS UDP and
// TCP sockets to the caller (closing any optional IPv6 sockets if unused).
// Prefer TakeDNSSocketsAll to take both IPv4 and IPv6 sockets.
func (s *PreBoundSockets) TakeDNSSockets() (net.PacketConn, net.Listener) {
	if s == nil {
		return nil, nil
	}
	s.mu.Lock()
	pc, ln, pc6, ln6 := s.dnsUDP, s.dnsTCP, s.dnsUDP6, s.dnsTCP6
	s.dnsUDP, s.dnsTCP, s.dnsUDP6, s.dnsTCP6 = nil, nil, nil, nil
	s.mu.Unlock()
	if pc6 != nil {
		_ = pc6.Close()
	}
	if ln6 != nil {
		_ = ln6.Close()
	}
	return pc, ln
}

// TakeDNSSocketsAll transfers ownership of all pre-bound DNS sockets (IPv4 and
// optional IPv6, UDP and TCP) to the caller. Subsequent calls return nils.
func (s *PreBoundSockets) TakeDNSSocketsAll() (udp4, udp6 net.PacketConn, tcp4, tcp6 net.Listener) {
	if s == nil {
		return nil, nil, nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	udp4, udp6, tcp4, tcp6 = s.dnsUDP, s.dnsUDP6, s.dnsTCP, s.dnsTCP6
	s.dnsUDP, s.dnsUDP6, s.dnsTCP, s.dnsTCP6 = nil, nil, nil, nil
	return udp4, udp6, tcp4, tcp6
}

// CloseUnused closes any pre-bound sockets whose ownership has not been taken
// by Proxy.StartProxy. Safe to call multiple times (e.g. via defer).
func (s *PreBoundSockets) CloseUnused() {
	if s == nil {
		return
	}
	s.mu.Lock()
	ln, pc, pc6, tcpLn, tcpLn6 := s.proxyLn, s.dnsUDP, s.dnsUDP6, s.dnsTCP, s.dnsTCP6
	s.proxyLn, s.dnsUDP, s.dnsUDP6, s.dnsTCP, s.dnsTCP6 = nil, nil, nil, nil, nil
	s.mu.Unlock()
	if ln != nil {
		_ = ln.Close()
	}
	if pc != nil {
		_ = pc.Close()
	}
	if pc6 != nil {
		_ = pc6.Close()
	}
	if tcpLn != nil {
		_ = tcpLn.Close()
	}
	if tcpLn6 != nil {
		_ = tcpLn6.Close()
	}
}

// PreBindPorts atomically binds and holds the proxy TCP listener(s) (unless
// skipProxyListener is true) and the DNS UDP+TCP sockets on the exact concrete
// redirect targets registered for the current OS (127.0.0.1 + optional ::1;
// never wildcard 0.0.0.0 or ::). Both pre-bind and post-bind OS socket-table
// checks (utils/portholder) ensure Keploy never silently co-binds beside
// another process's wildcard listener on macOS or Windows.
//
// On any error, any socket already bound is closed before returning.
func PreBindPorts(ctx context.Context, logger *zap.Logger, desiredProxy, desiredDNS, agentPort uint32, skipProxyListener bool) (*PreBoundSockets, error) {
	if logger == nil {
		logger = zap.NewNop()
	}
	targets := agent.RegisteredRedirectTargets()
	res := &PreBoundSockets{
		ProxyPort: desiredProxy,
		DNSPort:   desiredDNS,
	}

	if !skipProxyListener {
		ln, boundProxy, boundAddrs, err := preBindProxyTargets(ctx, logger, targets.Proxy, targets.OptionalV6, desiredProxy, desiredDNS, agentPort)
		if err != nil {
			return nil, err
		}
		res.proxyLn = ln
		res.ProxyPort = boundProxy
		res.ProxyTargets = boundAddrs
	}

	udp4, udp6, tcp4, tcp6, boundDNS, boundDNSAddrs, err := preBindDNSTargets(ctx, logger, targets.DNS, targets.OptionalV6, desiredDNS, res.ProxyPort, agentPort)
	if err != nil {
		res.CloseUnused()
		return nil, err
	}
	res.dnsUDP = udp4
	res.dnsUDP6 = udp6
	res.dnsTCP = tcp4
	res.dnsTCP6 = tcp6
	res.DNSPort = boundDNS
	res.DNSTargets = boundDNSAddrs
	return res, nil
}

func isPortUnavailable(err error) bool {
	return neterr.IsAddrInUse(err) || neterr.IsBindExcluded(err)
}

// preBindDynamicLo is the IANA dynamic/ephemeral range floor (49152-65535),
// matching macOS and Windows ephemeral allocation and staying clear of
// well-known application and database ports (3000, 5432, 8080, etc.).
const (
	preBindDynamicLo  uint32 = 49152
	preBindDNSRetries int    = 8
)

type tcpListenFunc func(ctx context.Context, network, addr string) (net.Listener, error)
type udpListenFunc func(network, addr string) (net.PacketConn, error)

func bindaddrTCPListen(ctx context.Context, _ string, addr string) (net.Listener, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	sa, err := bindaddr.ParseSpecific(host)
	if err != nil {
		return nil, err
	}
	p, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil {
		return nil, err
	}
	if p != 0 {
		if held, herr := portholder.HeldByOther(portholder.ProtoTCP, uint16(p)); herr == nil && held {
			return nil, syscall.EADDRINUSE
		}
	}
	ln, err := bindaddr.ListenTCP(ctx, sa, uint16(p))
	if err != nil {
		return nil, err
	}
	actualPort := uint16(ln.Addr().(*net.TCPAddr).Port)
	if held, herr := portholder.HeldByOther(portholder.ProtoTCP, actualPort); herr == nil && held {
		_ = ln.Close()
		return nil, syscall.EADDRINUSE
	}
	return ln, nil
}

func bindaddrUDPListen(_ string, addr string) (net.PacketConn, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	sa, err := bindaddr.ParseSpecific(host)
	if err != nil {
		return nil, err
	}
	p, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil {
		return nil, err
	}
	if p != 0 {
		if held, herr := portholder.HeldByOther(portholder.ProtoUDP, uint16(p)); herr == nil && held {
			return nil, syscall.EADDRINUSE
		}
	}
	pc, err := bindaddr.ListenPacket(context.Background(), sa, uint16(p))
	if err != nil {
		return nil, err
	}
	actualPort := uint16(pc.LocalAddr().(*net.UDPAddr).Port)
	if held, herr := portholder.HeldByOther(portholder.ProtoUDP, actualPort); herr == nil && held {
		_ = pc.Close()
		return nil, syscall.EADDRINUSE
	}
	return pc, nil
}

func primaryAndSecondaryAddrs(targets []bindaddr.SpecificAddr) (primary bindaddr.SpecificAddr, rest []bindaddr.SpecificAddr) {
	if len(targets) == 0 {
		return bindaddr.Loopback4(), nil
	}
	return targets[0], targets[1:]
}

func preBindProxyTargets(ctx context.Context, logger *zap.Logger, targets []bindaddr.SpecificAddr, optionalV6 bool, desiredProxy, desiredDNS, agentPort uint32) (net.Listener, uint32, []bindaddr.SpecificAddr, error) {
	primary, secondary := primaryAndSecondaryAddrs(targets)
	bindAllAt := func(port uint32) (net.Listener, []bindaddr.SpecificAddr, error) {
		ln, err := bindaddrTCPListen(ctx, primary.NetworkTCP(), primary.HostPort(uint16(port)))
		if err != nil {
			return nil, nil, err
		}
		opened := []net.Listener{ln}
		bound := []bindaddr.SpecificAddr{primary}
		actualPort := uint16(ln.Addr().(*net.TCPAddr).Port)
		for _, extra := range secondary {
			lnExtra, err := listenSpecificTCP(ctx, extra, actualPort)
			if err != nil {
				if optionalV6 && extra.Is6() && !isPortUnavailable(err) {
					if logger != nil {
						logger.Warn("skipping optional IPv6 pre-bound proxy listener target; continuing with IPv4 fallback",
							zap.String("target", extra.HostPort(actualPort)), zap.Error(err))
					}
					continue
				}
				for _, l := range opened {
					_ = l.Close()
				}
				return nil, nil, err
			}
			opened = append(opened, lnExtra)
			bound = append(bound, extra)
		}
		if len(opened) == 1 {
			return opened[0], bound, nil
		}
		ml, err := bindaddr.NewMultiListener(opened...)
		if err != nil {
			for _, l := range opened {
				_ = l.Close()
			}
			return nil, nil, err
		}
		return ml, bound, nil
	}

	if desiredProxy != 0 && desiredProxy != agentPort {
		ln, bound, err := bindAllAt(desiredProxy)
		if err == nil {
			return ln, desiredProxy, bound, nil
		}
		if !isPortUnavailable(err) {
			return nil, 0, nil, fmt.Errorf("failed to bind proxy port %d: %w", desiredProxy, err)
		}
	}

	held := make([]uint32, 0, 3)
	if agentPort != 0 {
		held = append(held, agentPort)
	}
	if desiredProxy != 0 {
		held = append(held, desiredProxy)
	}
	if desiredDNS != 0 && desiredDNS != desiredProxy {
		held = append(held, desiredDNS)
	}
	var (
		finalLn net.Listener
		moved   uint32
		bound   []bindaddr.SpecificAddr
		lastErr error
	)
	for attempt := 0; attempt < ephemeralDNSBindAttempts; attempt++ {
		lnPrimary, cand, perr := preBindFreeProxyWith(ctx, bindaddrTCPListen, held...)
		if perr != nil {
			lastErr = perr
			break
		}
		opened := []net.Listener{lnPrimary}
		candBound := []bindaddr.SpecificAddr{primary}
		secFailed := false
		for _, extra := range secondary {
			lnExtra, serr := listenSpecificTCP(ctx, extra, uint16(cand))
			if serr != nil {
				if optionalV6 && extra.Is6() && (!isPortUnavailable(serr) || attempt == ephemeralDNSBindAttempts-1) {
					if logger != nil {
						logger.Warn("skipping optional IPv6 pre-bound proxy listener target; continuing with IPv4 fallback",
							zap.String("target", extra.HostPort(uint16(cand))), zap.Error(serr))
					}
					continue
				}
				for _, l := range opened {
					_ = l.Close()
				}
				lastErr = fmt.Errorf("failed to bind secondary proxy target %s:%d: %w", extra, cand, serr)
				if !isPortUnavailable(serr) {
					return nil, 0, nil, lastErr
				}
				secFailed = true
				break
			}
			opened = append(opened, lnExtra)
			candBound = append(candBound, extra)
		}
		if secFailed {
			held = append(held, cand)
			continue
		}
		finalLn = lnPrimary
		if len(opened) > 1 {
			ml, merr := bindaddr.NewMultiListener(opened...)
			if merr != nil {
				for _, l := range opened {
					_ = l.Close()
				}
				return nil, 0, nil, merr
			}
			finalLn = ml
		}
		moved = cand
		bound = candBound
		lastErr = nil
		break
	}
	if finalLn == nil {
		if desiredProxy != 0 && desiredProxy != agentPort {
			return nil, 0, nil, fmt.Errorf("the proxy's %s, and no other port could be bound: %w", utils.PortTaken(desiredProxy), lastErr)
		}
		return nil, 0, nil, fmt.Errorf("failed to bind a free port for the proxy: %w", lastErr)
	}
	if desiredProxy != 0 {
		if desiredProxy == agentPort {
			logger.Warn(fmt.Sprintf("the proxy's port %d conflicts with the agent's port; the proxy listens on port %d instead", desiredProxy, moved))
		} else {
			logger.Warn(fmt.Sprintf("the proxy's %s; the proxy listens on port %d instead", utils.PortTaken(desiredProxy), moved))
		}
	}
	return finalLn, moved, bound, nil
}

// preBindFreeProxyWith binds and holds a free ephemeral loopback TCP listener
// outside held by asking the OS for "127.0.0.1:0" first (staying inside the OS
// ephemeral range and natively avoiding Windows Hyper-V/WinNAT excluded blocks
// and well-known app ports), falling back to a dynamic-range scan and finally
// utils.BindFreePort.
func preBindFreeProxyWith(ctx context.Context, tcpListen tcpListenFunc, held ...uint32) (net.Listener, uint32, error) {
	var discard []net.Listener
	defer func() {
		for _, ln := range discard {
			_ = ln.Close()
		}
	}()
	asks := len(held) + 1
	for i := 0; i < asks; i++ {
		ln, err := tcpListen(ctx, "tcp4", "127.0.0.1:0")
		if err != nil {
			break
		}
		port := uint32(ln.Addr().(*net.TCPAddr).Port)
		if slices.Contains(held, port) {
			discard = append(discard, ln)
			continue
		}
		return ln, port, nil
	}
	var listener net.Listener
	bind := func(port uint32) error {
		ln, err := tcpListen(ctx, "tcp4", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			return err
		}
		listener = ln
		return nil
	}
	if port, err := bindFreePortRange(preBindDynamicLo, 65535, bind, held...); err == nil {
		return listener, port, nil
	}
	port, err := utils.BindFreePort(bind, held...)
	if err != nil {
		return nil, 0, err
	}
	return listener, port, nil
}

type freeDNSBinder func(ctx context.Context, udpListen udpListenFunc, tcpListen tcpListenFunc, held ...uint32) (net.PacketConn, net.Listener, uint32, error)

func preBindDNSTargets(ctx context.Context, logger *zap.Logger, targets []bindaddr.SpecificAddr, optionalV6 bool, desiredDNS, boundProxy, agentPort uint32) (udp4, udp6 net.PacketConn, tcp4, tcp6 net.Listener, port uint32, boundAddrs []bindaddr.SpecificAddr, err error) {
	return preBindDNSTargetsWith(ctx, logger, targets, optionalV6, desiredDNS, boundProxy, agentPort, preBindFreeDNSWith)
}

func preBindDNSTargetsWith(ctx context.Context, logger *zap.Logger, targets []bindaddr.SpecificAddr, optionalV6 bool, desiredDNS, boundProxy, agentPort uint32, freeDNS freeDNSBinder) (udp4, udp6 net.PacketConn, tcp4, tcp6 net.Listener, port uint32, boundAddrs []bindaddr.SpecificAddr, err error) {
	primary, secondary := primaryAndSecondaryAddrs(targets)
	var v6Target bindaddr.SpecificAddr
	hasV6 := false
	for _, s := range secondary {
		if s.Is6() {
			v6Target = s
			hasV6 = true
			break
		}
	}
	bindV6 := func(p uint16) (net.PacketConn, net.Listener, bool, error) {
		if !hasV6 {
			return nil, nil, false, nil
		}
		c6, err6 := bindaddr.ListenPacket(ctx, v6Target, p)
		if err6 != nil {
			if optionalV6 && bindaddr.IsIPv6Unavailable(err6) {
				return nil, nil, false, nil
			}
			return nil, nil, false, err6
		}
		t6, err6 := bindaddr.ListenTCP(ctx, v6Target, p)
		if err6 != nil {
			_ = c6.Close()
			if optionalV6 && bindaddr.IsIPv6Unavailable(err6) {
				return nil, nil, false, nil
			}
			return nil, nil, false, err6
		}
		return c6, t6, true, nil
	}

	if desiredDNS != 0 && desiredDNS != agentPort && desiredDNS != boundProxy {
		pc, ln, berr := bindDNSPair(ctx, bindaddrUDPListen, bindaddrTCPListen, desiredDNS)
		if berr == nil {
			pc6, ln6, ok6, err6 := bindV6(uint16(desiredDNS))
			if err6 == nil {
				bound := []bindaddr.SpecificAddr{primary}
				if ok6 {
					bound = append(bound, v6Target)
				}
				return pc, pc6, ln, ln6, desiredDNS, bound, nil
			}
			_ = pc.Close()
			_ = ln.Close()
			if !isPortUnavailable(err6) {
				return nil, nil, nil, nil, 0, nil, fmt.Errorf("failed to bind IPv6 DNS port %d: %w", desiredDNS, err6)
			}
		} else if !isPortUnavailable(berr) {
			return nil, nil, nil, nil, 0, nil, fmt.Errorf("failed to bind DNS port %d: %w", desiredDNS, berr)
		}
	}

	held := make([]uint32, 0, 3+ephemeralDNSBindAttempts)
	if agentPort != 0 {
		held = append(held, agentPort)
	}
	if boundProxy != 0 {
		held = append(held, boundProxy)
	}
	if desiredDNS != 0 {
		held = append(held, desiredDNS)
	}
	var (
		pc, pc6 net.PacketConn
		ln, ln6 net.Listener
		moved   uint32
		ok6     bool
		lastErr error
	)
	for attempt := 0; attempt < ephemeralDNSBindAttempts; attempt++ {
		candPC, candLN, cand, perr := freeDNS(ctx, bindaddrUDPListen, bindaddrTCPListen, held...)
		if perr != nil {
			lastErr = perr
			break
		}
		candPC6, candLN6, candOK6, err6 := bindV6(uint16(cand))
		if err6 != nil {
			_ = candPC.Close()
			_ = candLN.Close()
			lastErr = fmt.Errorf("failed to bind IPv6 DNS port %d: %w", cand, err6)
			if !isPortUnavailable(err6) {
				return nil, nil, nil, nil, 0, nil, lastErr
			}
			held = append(held, cand)
			continue
		}
		pc, pc6, ln, ln6, moved, ok6 = candPC, candPC6, candLN, candLN6, cand, candOK6
		lastErr = nil
		break
	}
	if pc == nil || ln == nil {
		if desiredDNS != 0 && desiredDNS != agentPort && desiredDNS != boundProxy {
			return nil, nil, nil, nil, 0, nil, fmt.Errorf("the DNS server's %s, and no other port could be bound: %w", utils.PortTaken(desiredDNS), lastErr)
		}
		return nil, nil, nil, nil, 0, nil, fmt.Errorf("failed to bind a free port for the DNS server: %w", lastErr)
	}
	bound := []bindaddr.SpecificAddr{primary}
	if ok6 {
		bound = append(bound, v6Target)
	}
	if desiredDNS != 0 {
		switch desiredDNS {
		case agentPort:
			logger.Warn(fmt.Sprintf("the DNS server's port %d conflicts with the agent's port; the DNS server listens on port %d instead", desiredDNS, moved))
		case boundProxy:
			logger.Warn(fmt.Sprintf("the DNS server's port %d conflicts with the proxy's port; the DNS server listens on port %d instead", desiredDNS, moved))
		default:
			logger.Warn(fmt.Sprintf("the DNS server's %s; the DNS server listens on port %d instead", utils.PortTaken(desiredDNS), moved))
		}
	}
	return pc, pc6, ln, ln6, moved, bound, nil
}

func bindDNSPair(ctx context.Context, udpListen udpListenFunc, tcpListen tcpListenFunc, port uint32) (net.PacketConn, net.Listener, error) {
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	pc, err := udpListen("udp4", addr)
	if err != nil {
		return nil, nil, err
	}
	ln, err := tcpListen(ctx, "tcp4", addr)
	if err != nil {
		_ = pc.Close()
		return nil, nil, err
	}
	return pc, ln, nil
}

// preBindFreeDNSWith binds and holds a matched loopback UDP+TCP DNS socket
// pair on a free ephemeral port outside held without ever probing and releasing.
func preBindFreeDNSWith(ctx context.Context, udpListen udpListenFunc, tcpListen tcpListenFunc, held ...uint32) (net.PacketConn, net.Listener, uint32, error) {
	asks := len(held) + 1 + preBindDNSRetries

	if pc, ln, port, ok, err := preBindDNSUDPFirst(ctx, udpListen, tcpListen, held, asks); err != nil {
		return nil, nil, 0, err
	} else if ok {
		return pc, ln, port, nil
	}

	if pc, ln, port, ok, err := preBindDNSTCPFirst(ctx, udpListen, tcpListen, held, asks); err != nil {
		return nil, nil, 0, err
	} else if ok {
		return pc, ln, port, nil
	}

	var (
		udpConn net.PacketConn
		tcpLn   net.Listener
	)
	bind := func(port uint32) error {
		pc, ln, err := bindDNSPair(ctx, udpListen, tcpListen, port)
		if err != nil {
			return err
		}
		udpConn, tcpLn = pc, ln
		return nil
	}
	if port, err := bindFreePortRange(preBindDynamicLo, 65535, bind, held...); err == nil {
		return udpConn, tcpLn, port, nil
	}
	port, err := utils.BindFreePort(bind, held...)
	if err != nil {
		return nil, nil, 0, err
	}
	return udpConn, tcpLn, port, nil
}

func preBindDNSUDPFirst(ctx context.Context, udpListen udpListenFunc, tcpListen tcpListenFunc, held []uint32, asks int) (net.PacketConn, net.Listener, uint32, bool, error) {
	var discard []net.PacketConn
	defer func() {
		for _, pc := range discard {
			_ = pc.Close()
		}
	}()
	for i := 0; i < asks; i++ {
		pc, err := udpListen("udp4", "127.0.0.1:0")
		if err != nil {
			return nil, nil, 0, false, nil
		}
		port := uint32(pc.LocalAddr().(*net.UDPAddr).Port)
		if slices.Contains(held, port) {
			discard = append(discard, pc)
			continue
		}
		ln, err := tcpListen(ctx, "tcp4", fmt.Sprintf("127.0.0.1:%d", port))
		if err == nil {
			return pc, ln, port, true, nil
		}
		if isPortUnavailable(err) {
			discard = append(discard, pc)
			continue
		}
		_ = pc.Close()
		return nil, nil, 0, false, fmt.Errorf("bind DNS TCP port %d: %w", port, err)
	}
	return nil, nil, 0, false, nil
}

func preBindDNSTCPFirst(ctx context.Context, udpListen udpListenFunc, tcpListen tcpListenFunc, held []uint32, asks int) (net.PacketConn, net.Listener, uint32, bool, error) {
	var discard []net.Listener
	defer func() {
		for _, ln := range discard {
			_ = ln.Close()
		}
	}()
	for i := 0; i < asks; i++ {
		ln, err := tcpListen(ctx, "tcp4", "127.0.0.1:0")
		if err != nil {
			return nil, nil, 0, false, nil
		}
		port := uint32(ln.Addr().(*net.TCPAddr).Port)
		if slices.Contains(held, port) {
			discard = append(discard, ln)
			continue
		}
		pc, err := udpListen("udp4", fmt.Sprintf("127.0.0.1:%d", port))
		if err == nil {
			return pc, ln, port, true, nil
		}
		if isPortUnavailable(err) {
			discard = append(discard, ln)
			continue
		}
		_ = ln.Close()
		return nil, nil, 0, false, fmt.Errorf("bind DNS UDP port %d: %w", port, err)
	}
	return nil, nil, 0, false, nil
}

func bindFreePortRange(lo, hi uint32, bind func(port uint32) error, held ...uint32) (uint32, error) {
	span := hi - lo + 1
	start := lo
	if n, err := rand.Int(rand.Reader, big.NewInt(int64(span))); err == nil {
		start = lo + uint32(n.Int64())
	}
	var last error
	for i := uint32(0); i < span; i++ {
		port := lo + ((start - lo + i) % span)
		if slices.Contains(held, port) {
			continue
		}
		err := bind(port)
		if err == nil {
			return port, nil
		}
		if !isPortUnavailable(err) {
			return 0, fmt.Errorf("bind port %d: %w", port, err)
		}
		last = err
	}
	return 0, fmt.Errorf("every port from %d to %d is taken: %w", lo, hi, last)
}

// proxyBindTargets resolves the concrete redirect targets for proxy and DNS
// listeners from DestInfo's RedirectTargetReporter (preferred), falling back
// to ProxyAddressReporter / ProxyIPv6AddressReporter / p.IP4 / loopback.
func (p *Proxy) proxyBindTargets() agent.RedirectTargets {
	if rep, ok := p.DestInfo.(agent.RedirectTargetReporter); ok {
		t := rep.RedirectTargets()
		if len(t.Proxy) > 0 && len(t.DNS) > 0 {
			return t
		}
	}
	v4 := bindaddr.Loopback4()
	if rep, ok := p.DestInfo.(agent.ProxyAddressReporter); ok {
		if sa, err := bindaddr.ParseSpecific(strings.TrimSpace(rep.ProxyIPv4())); err == nil && !sa.Is6() {
			v4 = sa
		}
	} else if sa, err := bindaddr.ParseSpecific(strings.TrimSpace(p.IP4)); err == nil && !sa.Is6() {
		v4 = sa
	}
	v6 := bindaddr.Loopback6()
	nativeV6 := false
	if rep, ok := p.DestInfo.(agent.ProxyIPv6AddressReporter); ok {
		if sa, err := bindaddr.ParseSpecific(strings.TrimSpace(rep.ProxyIPv6())); err == nil && sa.Is6() {
			v6 = sa
			nativeV6 = true
		}
	}
	proxyAddrs := []bindaddr.SpecificAddr{v4}
	if nativeV6 {
		proxyAddrs = append(proxyAddrs, v6)
	} else if runtime.GOOS != "linux" && v4.Addr().IsLoopback() {
		// Native macOS/Windows shims redirect IPv6 traffic to [::1]:proxyPort;
		// Linux eBPF reports its native IPv6 target (::1 or a container's IPv6)
		// via ProxyIPv6() and falls back to v4-mapped ::ffff:<ipv4> only on
		// IPv4-only containers.
		proxyAddrs = append(proxyAddrs, bindaddr.Loopback6())
	}
	return agent.RedirectTargets{
		Proxy:      proxyAddrs,
		DNS:        []bindaddr.SpecificAddr{v4, v6},
		OptionalV6: !nativeV6 || v6.Addr().IsLoopback(),
	}
}

// verifyTargetsCovered checks that every required target declared by the hooks
// is covered by the pre-bound socket set (fail closed on mismatch).
func verifyTargetsCovered(kind string, declared []bindaddr.SpecificAddr, optionalV6 bool, bound []bindaddr.SpecificAddr) error {
	if len(bound) == 0 {
		// PreBoundSockets constructed directly in legacy unit tests without
		// target metadata: skip check.
		return nil
	}
	boundSet := make(map[netip.Addr]struct{}, len(bound))
	for _, b := range bound {
		boundSet[b.Addr()] = struct{}{}
	}
	for _, req := range declared {
		if optionalV6 && req.Is6() {
			continue
		}
		if _, ok := boundSet[req.Addr()]; !ok {
			return fmt.Errorf("pre-bound %s sockets %v do not cover hook redirect target %s", kind, bound, req)
		}
	}
	return nil
}
