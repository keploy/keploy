package proxy

import (
	"context"
	"crypto/rand"
	"fmt"
	"math/big"
	"net"
	"slices"
	"sync"

	"go.keploy.io/server/v3/pkg/neterr"
	"go.keploy.io/server/v3/utils"
	"go.keploy.io/server/v3/utils/plaintcp"
	"go.uber.org/zap"
)

// PreBoundSockets holds the already-bound proxy TCP listener and DNS UDP+TCP
// sockets for a native agent whose hooks read their proxy/DNS ports when
// constructed (macOS, Windows). Binding and holding these sockets before hook
// construction eliminates any check-then-bind window between port selection and
// StartProxy.
type PreBoundSockets struct {
	mu      sync.Mutex
	proxyLn net.Listener
	dnsUDP  net.PacketConn
	dnsTCP  net.Listener

	ProxyPort uint32
	DNSPort   uint32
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

// TakeDNSSockets transfers ownership of the pre-bound DNS UDP and TCP sockets
// to the caller. Subsequent calls return nil, nil.
func (s *PreBoundSockets) TakeDNSSockets() (net.PacketConn, net.Listener) {
	if s == nil {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	pc, ln := s.dnsUDP, s.dnsTCP
	s.dnsUDP, s.dnsTCP = nil, nil
	return pc, ln
}

// CloseUnused closes any pre-bound sockets whose ownership has not been taken
// by Proxy.StartProxy. Safe to call multiple times (e.g. via defer).
func (s *PreBoundSockets) CloseUnused() {
	if s == nil {
		return
	}
	s.mu.Lock()
	ln, pc, tcpLn := s.proxyLn, s.dnsUDP, s.dnsTCP
	s.proxyLn, s.dnsUDP, s.dnsTCP = nil, nil, nil
	s.mu.Unlock()
	if ln != nil {
		_ = ln.Close()
	}
	if pc != nil {
		_ = pc.Close()
	}
	if tcpLn != nil {
		_ = tcpLn.Close()
	}
}

// PreBindPorts atomically binds and holds the proxy TCP listener (unless
// skipProxyListener is true) and the DNS UDP+TCP sockets. If a requested port
// is taken, excluded by the OS, zero, or conflicts with agentPort (or with the
// already-bound proxy port for DNS), a free ephemeral port is bound and held
// directly via OS ":0" assignment (falling back to the dynamic range 49152-65535
// and finally utils.BindFreePort), never probing and releasing a socket and
// keeping moved ports out of well-known application/database port ranges.
//
// On any error, any socket already bound is closed before returning.
func PreBindPorts(ctx context.Context, logger *zap.Logger, desiredProxy, desiredDNS, agentPort uint32, skipProxyListener bool) (*PreBoundSockets, error) {
	if logger == nil {
		logger = zap.NewNop()
	}
	res := &PreBoundSockets{
		ProxyPort: desiredProxy,
		DNSPort:   desiredDNS,
	}

	if !skipProxyListener {
		ln, boundProxy, err := preBindProxy(ctx, logger, desiredProxy, desiredDNS, agentPort)
		if err != nil {
			return nil, err
		}
		res.proxyLn = ln
		res.ProxyPort = boundProxy
	}

	udpConn, tcpLn, boundDNS, err := preBindDNS(ctx, logger, desiredDNS, res.ProxyPort, agentPort)
	if err != nil {
		res.CloseUnused()
		return nil, err
	}
	res.dnsUDP = udpConn
	res.dnsTCP = tcpLn
	res.DNSPort = boundDNS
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

func preBindProxy(ctx context.Context, logger *zap.Logger, desiredProxy, desiredDNS, agentPort uint32) (net.Listener, uint32, error) {
	if desiredProxy != 0 && desiredProxy != agentPort {
		ln, err := plaintcp.Listen(ctx, "tcp", fmt.Sprintf(":%d", desiredProxy))
		if err == nil {
			return ln, desiredProxy, nil
		}
		if !isPortUnavailable(err) {
			return nil, 0, fmt.Errorf("failed to bind proxy port %d: %w", desiredProxy, err)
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
	listener, moved, err := preBindFreeProxyWith(ctx, plaintcp.Listen, held...)
	if err != nil {
		if desiredProxy != 0 && desiredProxy != agentPort {
			return nil, 0, fmt.Errorf("the proxy's %s, and no other port could be bound: %w", utils.PortTaken(desiredProxy), err)
		}
		return nil, 0, fmt.Errorf("failed to bind a free port for the proxy: %w", err)
	}
	if desiredProxy != 0 {
		if desiredProxy == agentPort {
			logger.Warn(fmt.Sprintf("the proxy's port %d conflicts with the agent's port; the proxy listens on port %d instead", desiredProxy, moved))
		} else {
			logger.Warn(fmt.Sprintf("the proxy's %s; the proxy listens on port %d instead", utils.PortTaken(desiredProxy), moved))
		}
	}
	return listener, moved, nil
}

// preBindFreeProxyWith binds and holds a free ephemeral TCP listener outside
// held by asking the OS for ":0" first (staying inside the OS ephemeral range
// and natively avoiding Windows Hyper-V/WinNAT excluded blocks and well-known
// app ports like 3000/5432/8080), falling back to a dynamic-range scan and
// finally utils.BindFreePort.
func preBindFreeProxyWith(ctx context.Context, tcpListen tcpListenFunc, held ...uint32) (net.Listener, uint32, error) {
	var discard []net.Listener
	defer func() {
		for _, ln := range discard {
			_ = ln.Close()
		}
	}()
	asks := len(held) + 1
	for i := 0; i < asks; i++ {
		ln, err := tcpListen(ctx, "tcp", ":0")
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
		ln, err := tcpListen(ctx, "tcp", fmt.Sprintf(":%d", port))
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

func preBindDNS(ctx context.Context, logger *zap.Logger, desiredDNS, boundProxy, agentPort uint32) (net.PacketConn, net.Listener, uint32, error) {
	if desiredDNS != 0 && desiredDNS != agentPort && desiredDNS != boundProxy {
		pc, ln, err := bindDNSPair(ctx, net.ListenPacket, plaintcp.Listen, desiredDNS)
		if err == nil {
			return pc, ln, desiredDNS, nil
		}
		if !isPortUnavailable(err) {
			return nil, nil, 0, fmt.Errorf("failed to bind DNS port %d: %w", desiredDNS, err)
		}
	}

	held := make([]uint32, 0, 3)
	if agentPort != 0 {
		held = append(held, agentPort)
	}
	if boundProxy != 0 {
		held = append(held, boundProxy)
	}
	if desiredDNS != 0 {
		held = append(held, desiredDNS)
	}
	udpConn, tcpLn, moved, err := preBindFreeDNSWith(ctx, net.ListenPacket, plaintcp.Listen, held...)
	if err != nil {
		if desiredDNS != 0 && desiredDNS != agentPort && desiredDNS != boundProxy {
			return nil, nil, 0, fmt.Errorf("the DNS server's %s, and no other port could be bound: %w", utils.PortTaken(desiredDNS), err)
		}
		return nil, nil, 0, fmt.Errorf("failed to bind a free port for the DNS server: %w", err)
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
	return udpConn, tcpLn, moved, nil
}

func bindDNSPair(ctx context.Context, udpListen udpListenFunc, tcpListen tcpListenFunc, port uint32) (net.PacketConn, net.Listener, error) {
	addr := fmt.Sprintf(":%d", port)
	pc, err := udpListen("udp", addr)
	if err != nil {
		return nil, nil, err
	}
	ln, err := tcpListen(ctx, "tcp", addr)
	if err != nil {
		_ = pc.Close()
		return nil, nil, err
	}
	return pc, ln, nil
}

// preBindFreeDNSWith binds and holds a matched UDP+TCP DNS socket pair on a
// free ephemeral port outside held without ever probing and releasing:
//  1. Ask the OS for UDP ":0" and bind TCP on that exact port while holding
//     the UDP socket (retaining rejected UDP sockets during the loop so the
//     OS advances past conflicts).
//  2. If the UDP cursor sits inside a TCP-busy or Windows TCP-excluded run,
//     try the independent TCP ":0" cursor and bind UDP on that exact port
//     while holding the TCP listener.
//  3. Fall back to a random-start bind scan across the dynamic range
//     49152-65535, and finally utils.BindFreePort.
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
		pc, err := udpListen("udp", ":0")
		if err != nil {
			return nil, nil, 0, false, nil
		}
		port := uint32(pc.LocalAddr().(*net.UDPAddr).Port)
		if slices.Contains(held, port) {
			discard = append(discard, pc)
			continue
		}
		ln, err := tcpListen(ctx, "tcp", fmt.Sprintf(":%d", port))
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
		ln, err := tcpListen(ctx, "tcp", ":0")
		if err != nil {
			return nil, nil, 0, false, nil
		}
		port := uint32(ln.Addr().(*net.TCPAddr).Port)
		if slices.Contains(held, port) {
			discard = append(discard, ln)
			continue
		}
		pc, err := udpListen("udp", fmt.Sprintf(":%d", port))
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
