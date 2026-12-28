// Package bindaddr is the single package in keploy permitted to open TCP or
// UDP sockets (net.Listen*, net.ListenConfig, plaintcp, syscall.Bind).
//
// Every internal listener (proxy, DNS, control plane, ingress park, port
// probes, pprof) MUST pass a SpecificAddr, which refuses unspecified wildcard
// addresses (0.0.0.0, ::, ::ffff:0.0.0.0) at runtime and panics under go test
// so wildcard regressions fail loudly before merge.
//
// Only ListenAppTCP — called exclusively by the ingress forwarder after
// observing an actual application bind — accepts an AppAddr carrying a
// wildcard address.
package bindaddr

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"go.keploy.io/server/v3/utils/plaintcp"
)

// ErrUnspecifiedAddr is returned when an internal listener or probe attempts
// to bind an invalid or unspecified wildcard address (0.0.0.0 or ::).
var ErrUnspecifiedAddr = errors.New("bindaddr: unspecified or invalid address is not permitted for internal listeners")

// SpecificAddr is a validated, concrete, non-unspecified IP address suitable
// for internal Keploy listeners and port probes.
type SpecificAddr struct {
	addr netip.Addr
}

// Loopback4 returns 127.0.0.1.
func Loopback4() SpecificAddr {
	return SpecificAddr{addr: netip.AddrFrom4([4]byte{127, 0, 0, 1})}
}

// Loopback6 returns ::1.
func Loopback6() SpecificAddr {
	return SpecificAddr{addr: netip.IPv6Loopback()}
}

// Specific validates addr and returns a SpecificAddr. IPv4-mapped IPv6
// addresses (::ffff:a.b.c.d) are unmapped to IPv4. Invalid or unspecified
// addresses (0.0.0.0, ::) are rejected with ErrUnspecifiedAddr.
func Specific(addr netip.Addr) (SpecificAddr, error) {
	if !addr.IsValid() {
		return SpecificAddr{}, ErrUnspecifiedAddr
	}
	addr = addr.Unmap()
	if addr.IsUnspecified() {
		return SpecificAddr{}, fmt.Errorf("%w: %s", ErrUnspecifiedAddr, addr)
	}
	return SpecificAddr{addr: addr}, nil
}

// ParseSpecific parses a concrete IP literal (or "localhost" -> 127.0.0.1)
// into a SpecificAddr, rejecting empty strings and wildcard addresses.
func ParseSpecific(host string) (SpecificAddr, error) {
	h := strings.TrimSpace(host)
	h = strings.TrimPrefix(strings.TrimSuffix(h, "]"), "[")
	if h == "" {
		return SpecificAddr{}, fmt.Errorf("%w: empty host", ErrUnspecifiedAddr)
	}
	if strings.EqualFold(h, "localhost") {
		return Loopback4(), nil
	}
	addr, err := netip.ParseAddr(h)
	if err != nil {
		return SpecificAddr{}, fmt.Errorf("bindaddr: invalid IP %q: %w", host, err)
	}
	return Specific(addr)
}

// IsValid reports whether a holds a valid non-unspecified IP address.
func (a SpecificAddr) IsValid() bool {
	return a.addr.IsValid() && !a.addr.IsUnspecified()
}

// Addr returns the underlying netip.Addr.
func (a SpecificAddr) Addr() netip.Addr {
	return a.addr
}

// Is6 reports whether a is a native IPv6 address.
func (a SpecificAddr) Is6() bool {
	return a.addr.Is6() && !a.addr.Is4In6()
}

// NetworkTCP returns "tcp4" or "tcp6".
func (a SpecificAddr) NetworkTCP() string {
	if a.Is6() {
		return "tcp6"
	}
	return "tcp4"
}

// NetworkUDP returns "udp4" or "udp6".
func (a SpecificAddr) NetworkUDP() string {
	if a.Is6() {
		return "udp6"
	}
	return "udp4"
}

// HostPort formats a and port as host:port (with brackets for IPv6).
func (a SpecificAddr) HostPort(port uint16) string {
	return net.JoinHostPort(a.addr.String(), strconv.FormatUint(uint64(port), 10))
}

// String returns the canonical IP string.
func (a SpecificAddr) String() string {
	return a.addr.String()
}

// HostNetworkEnabled reports whether KEPLOY_HOST_NETWORK is enabled ("1" or
// "true", case-insensitive), indicating a containerized agent sharing the host
// network namespace (for example docker --network host or a Kubernetes
// hostNetwork: true sidecar).
func HostNetworkEnabled() bool {
	v := strings.TrimSpace(os.Getenv("KEPLOY_HOST_NETWORK"))
	return v == "1" || strings.EqualFold(v, "true")
}

// PodIPFromEnv returns the trimmed KEPLOY_POD_IP environment variable (from
// Kubernetes downward API status.podIP), or "" when unset.
func PodIPFromEnv() string {
	return strings.TrimSpace(os.Getenv("KEPLOY_POD_IP"))
}

func (a SpecificAddr) check() error {
	if a.IsValid() {
		return nil
	}
	err := fmt.Errorf("%w: %q", ErrUnspecifiedAddr, a.addr)
	if flag.Lookup("test.v") != nil {
		panic(err.Error())
	}
	return err
}

// AppBindKind matches the eBPF / shim wire constants for an observed
// application bind address kind.
type AppBindKind uint16

const (
	// AppBindV4 is an IPv4 bind (either 0.0.0.0 or a specific IPv4 address).
	AppBindV4 AppBindKind = 4
	// AppBindV6 is an IPv6-only bind (either :: with IPV6_V6ONLY=1 or a specific IPv6 address).
	AppBindV6 AppBindKind = 6
	// AppBindV6Dual is a dual-stack IPv6 wildcard bind (:: with IPV6_V6ONLY=0).
	AppBindV6Dual AppBindKind = 46
)

// AppAddr is an address observed from an application's own bind(2)/listen(2).
// It is the ONLY address type permitted to carry a wildcard (0.0.0.0 or ::).
type AppAddr struct {
	Kind AppBindKind
	Addr netip.Addr
}

// NewAppAddr constructs and validates an AppAddr from an observed application bind.
func NewAppAddr(kind AppBindKind, addr netip.Addr) (AppAddr, error) {
	if !addr.IsValid() {
		return AppAddr{}, errors.New("bindaddr: invalid app bind address")
	}
	switch kind {
	case AppBindV4:
		addr = addr.Unmap()
		if !addr.Is4() {
			return AppAddr{}, fmt.Errorf("bindaddr: AppBindV4 requires IPv4 address, got %s", addr)
		}
		return AppAddr{Kind: AppBindV4, Addr: addr}, nil
	case AppBindV6:
		if addr.Is4In6() {
			return AppAddr{Kind: AppBindV4, Addr: addr.Unmap()}, nil
		}
		if !addr.Is6() {
			return AppAddr{}, fmt.Errorf("bindaddr: AppBindV6 requires IPv6 address, got %s", addr)
		}
		return AppAddr{Kind: AppBindV6, Addr: addr}, nil
	case AppBindV6Dual:
		if !addr.Is6() || addr.Is4In6() || !addr.IsUnspecified() {
			return AppAddr{}, fmt.Errorf("bindaddr: AppBindV6Dual requires ::, got %s", addr)
		}
		return AppAddr{Kind: AppBindV6Dual, Addr: netip.IPv6Unspecified()}, nil
	default:
		return AppAddr{}, fmt.Errorf("bindaddr: unknown app bind kind %d", kind)
	}
}

// IsWildcard reports whether a is an unspecified wildcard (0.0.0.0 or ::).
func (a AppAddr) IsWildcard() bool {
	return a.Addr.IsValid() && a.Addr.IsUnspecified()
}

// String formats a for logs and diagnostics.
func (a AppAddr) String() string {
	switch a.Kind {
	case AppBindV6Dual:
		return "[::](dual)"
	case AppBindV6:
		return "[" + a.Addr.String() + "](v6only)"
	default:
		return a.Addr.String()
	}
}

// ControlFunc matches net.ListenConfig.Control.
type ControlFunc func(network, address string, c syscall.RawConn) error

func chainControl(funcs ...ControlFunc) ControlFunc {
	var nonNil []ControlFunc
	for _, fn := range funcs {
		if fn != nil {
			nonNil = append(nonNil, fn)
		}
	}
	if len(nonNil) == 0 {
		return nil
	}
	return func(network, address string, c syscall.RawConn) error {
		for _, fn := range nonNil {
			if err := fn(network, address, c); err != nil {
				return err
			}
		}
		return nil
	}
}

// ListenTCP opens a plain-TCP (non-MPTCP) listener on a concrete,
// non-unspecified address. On IPv6 it sets IPV6_V6ONLY=1; on Windows it sets
// SO_EXCLUSIVEADDRUSE=1 before bind().
func ListenTCP(ctx context.Context, addr SpecificAddr, port uint16, control ...ControlFunc) (net.Listener, error) {
	if err := addr.check(); err != nil {
		return nil, err
	}
	isV6 := addr.Is6()
	base := func(network, address string, c syscall.RawConn) error {
		return applyInternalSocketOptions(c, isV6)
	}
	lc := plaintcp.Config(chainControl(append([]ControlFunc{base}, control...)...))
	return lc.Listen(ctx, addr.NetworkTCP(), addr.HostPort(port))
}

// ListenPacket opens a UDP packet socket on a concrete, non-unspecified
// address. On IPv6 it sets IPV6_V6ONLY=1; on Windows it sets
// SO_EXCLUSIVEADDRUSE=1 before bind().
func ListenPacket(ctx context.Context, addr SpecificAddr, port uint16, control ...ControlFunc) (net.PacketConn, error) {
	if err := addr.check(); err != nil {
		return nil, err
	}
	isV6 := addr.Is6()
	base := func(network, address string, c syscall.RawConn) error {
		return applyInternalSocketOptions(c, isV6)
	}
	lc := net.ListenConfig{
		Control: chainControl(append([]ControlFunc{base}, control...)...),
	}
	return lc.ListenPacket(ctx, addr.NetworkUDP(), addr.HostPort(port))
}

// ListenAppTCP opens a plain-TCP (non-MPTCP) ingress forwarder listener
// matching an application's own observed bind address and family.
func ListenAppTCP(ctx context.Context, app AppAddr, port uint16, control ...ControlFunc) (net.Listener, error) {
	norm, err := NewAppAddr(app.Kind, app.Addr)
	if err != nil {
		return nil, err
	}
	portStr := strconv.FormatUint(uint64(port), 10)
	var network string
	var base ControlFunc
	switch norm.Kind {
	case AppBindV4:
		network = "tcp4"
	case AppBindV6:
		network = "tcp6"
		base = func(_, _ string, c syscall.RawConn) error {
			return setV6Only(c, true)
		}
	case AppBindV6Dual:
		network = "tcp6"
		base = func(_, _ string, c syscall.RawConn) error {
			return setV6Only(c, false)
		}
	}
	lc := plaintcp.Config(chainControl(append([]ControlFunc{base}, control...)...))
	return lc.Listen(ctx, network, net.JoinHostPort(norm.Addr.String(), portStr))
}

// MultiListener presents one or more net.Listeners (for example 127.0.0.1:P
// plus [::1]:P) as a single net.Listener whose Addr() is the primary (first)
// listener's address. Callers needing accept deadlines should call
// MultiListener.SetDeadline so stale os.ErrDeadlineExceeded results from
// earlier deadline epochs are discarded across all wrapped listeners.
type MultiListener struct {
	listeners      []net.Listener
	acceptCh       chan acceptResult
	done           chan struct{}
	closeOnce      sync.Once
	wg             sync.WaitGroup
	deadlineMu     sync.Mutex
	deadlineGen    uint64
	deadlineCancel chan struct{}
}

type acceptResult struct {
	conn      net.Conn
	err       error
	gen       uint64
	isTimeout bool
}

func (m *MultiListener) deadlineEpoch() (uint64, <-chan struct{}) {
	m.deadlineMu.Lock()
	defer m.deadlineMu.Unlock()
	return m.deadlineGen, m.deadlineCancel
}

func (m *MultiListener) currentDeadlineGen() uint64 {
	m.deadlineMu.Lock()
	defer m.deadlineMu.Unlock()
	return m.deadlineGen
}

// SetDeadline sets the deadline on every wrapped listener that supports
// SetDeadline and advances the internal deadline epoch so any in-flight
// os.ErrDeadlineExceeded from an earlier epoch is discarded rather than
// delivered to subsequent Accept calls.
func (m *MultiListener) SetDeadline(t time.Time) error {
	if len(m.listeners) == 1 {
		if dl, ok := m.listeners[0].(interface{ SetDeadline(time.Time) error }); ok {
			return dl.SetDeadline(t)
		}
		return nil
	}
	m.deadlineMu.Lock()
	defer m.deadlineMu.Unlock()

	// Apply the new deadline to every wrapped listener BEFORE advancing
	// deadlineGen and closing deadlineCancel, so a woken worker entering its
	// next l.Accept() under the new epoch cannot observe the prior deadline.
	var firstErr error
	for _, ln := range m.listeners {
		if dl, ok := ln.(interface{ SetDeadline(time.Time) error }); ok {
			if err := dl.SetDeadline(t); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	m.deadlineGen++
	close(m.deadlineCancel)
	m.deadlineCancel = make(chan struct{})
	return firstErr
}

// NewMultiListener wraps one or more non-nil listeners into a MultiListener.
// Callers must pass at least one non-nil listener; the first listener defines
// Addr() and Primary().
func NewMultiListener(listeners ...net.Listener) (*MultiListener, error) {
	var clean []net.Listener
	for _, ln := range listeners {
		if ln != nil {
			clean = append(clean, ln)
		}
	}
	if len(clean) == 0 {
		return nil, errors.New("bindaddr: NewMultiListener requires at least one listener")
	}
	ml := &MultiListener{
		listeners:      clean,
		done:           make(chan struct{}),
		deadlineCancel: make(chan struct{}),
	}
	if len(clean) == 1 {
		return ml, nil
	}
	// Unbuffered acceptCh ensures a worker goroutine never spins ahead calling
	// Accept() repeatedly while no caller is blocked in Accept(); Close()
	// unblocks all workers via ml.done, and SetDeadline() discards pending
	// timeouts from prior epochs via deadlineCancel.
	ml.acceptCh = make(chan acceptResult)
	for _, ln := range clean {
		ml.wg.Add(1)
		go func(l net.Listener) {
			defer ml.wg.Done()
			for {
				gen, cancel := ml.deadlineEpoch()
				conn, err := l.Accept()
				if err != nil {
					if errors.Is(err, os.ErrDeadlineExceeded) {
						if ml.currentDeadlineGen() != gen {
							continue
						}
						select {
						case <-ml.done:
							return
						case <-cancel:
							continue
						case ml.acceptCh <- acceptResult{err: err, gen: gen, isTimeout: true}:
						}
						continue
					}
					select {
					case <-ml.done:
						return
					case ml.acceptCh <- acceptResult{err: err}:
						// If the underlying listener closed unexpectedly, stop
						// spinning on a permanently closed listener.
						if errors.Is(err, net.ErrClosed) {
							return
						}
					}
					continue
				}
				select {
				case ml.acceptCh <- acceptResult{conn: conn}:
				case <-ml.done:
					_ = conn.Close()
					return
				}
			}
		}(ln)
	}
	go func() {
		ml.wg.Wait()
		close(ml.acceptCh)
	}()
	return ml, nil
}

// Accept waits for and returns the next connection from any wrapped listener.
func (m *MultiListener) Accept() (net.Conn, error) {
	if len(m.listeners) == 1 {
		return m.listeners[0].Accept()
	}
	for {
		res, ok := <-m.acceptCh
		if !ok {
			return nil, net.ErrClosed
		}
		if res.isTimeout && res.gen != m.currentDeadlineGen() {
			continue
		}
		return res.conn, res.err
	}
}

// Close closes every wrapped listener.
func (m *MultiListener) Close() error {
	var firstErr error
	m.closeOnce.Do(func() {
		close(m.done)
		for _, ln := range m.listeners {
			if err := ln.Close(); err != nil && !errors.Is(err, net.ErrClosed) && firstErr == nil {
				firstErr = err
			}
		}
	})
	return firstErr
}

// Addr returns the primary (first) listener's address.
func (m *MultiListener) Addr() net.Addr {
	return m.listeners[0].Addr()
}

// Primary returns the first wrapped listener.
func (m *MultiListener) Primary() net.Listener {
	return m.listeners[0]
}

// Listeners returns a copy of the wrapped listeners slice so callers such as
// socket marking or liveness canaries can inspect every underlying socket.
func (m *MultiListener) Listeners() []net.Listener {
	out := make([]net.Listener, len(m.listeners))
	copy(out, m.listeners)
	return out
}
