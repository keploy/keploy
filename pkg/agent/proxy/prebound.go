package proxy

import (
	"context"
	"fmt"
	"net"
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
// already-bound proxy port for DNS), utils.BindFreePort binds and holds a free
// port directly without ever probing and releasing a socket.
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

func preBindProxy(ctx context.Context, logger *zap.Logger, desiredProxy, desiredDNS, agentPort uint32) (net.Listener, uint32, error) {
	var listener net.Listener
	bind := func(port uint32) error {
		ln, err := plaintcp.Listen(ctx, "tcp", fmt.Sprintf(":%d", port))
		if err != nil {
			return err
		}
		listener = ln
		return nil
	}

	if desiredProxy != 0 && desiredProxy != agentPort {
		err := bind(desiredProxy)
		if err == nil {
			return listener, desiredProxy, nil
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
	moved, err := utils.BindFreePort(bind, held...)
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

func preBindDNS(ctx context.Context, logger *zap.Logger, desiredDNS, boundProxy, agentPort uint32) (net.PacketConn, net.Listener, uint32, error) {
	var (
		udpConn net.PacketConn
		tcpLn   net.Listener
	)
	bind := func(port uint32) error {
		addr := fmt.Sprintf(":%d", port)
		pc, err := net.ListenPacket("udp", addr)
		if err != nil {
			return err
		}
		ln, err := plaintcp.Listen(ctx, "tcp", addr)
		if err != nil {
			_ = pc.Close()
			return err
		}
		udpConn, tcpLn = pc, ln
		return nil
	}

	if desiredDNS != 0 && desiredDNS != agentPort && desiredDNS != boundProxy {
		err := bind(desiredDNS)
		if err == nil {
			return udpConn, tcpLn, desiredDNS, nil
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
	moved, err := utils.BindFreePort(bind, held...)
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
