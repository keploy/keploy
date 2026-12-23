package proxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"syscall"

	"go.uber.org/zap"

	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/proxy/relay"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/utils/bindaddr"
)

// errListenerNotMarked is Accepted's answer while the proxy's listener is not
// one the hooks count the connections of: nothing asked for the mark, the
// proxy has no listener, or it is not listening yet.
var errListenerNotMarked = fmt.Errorf("%w: the proxy's listener is not marked for the kernel's count", models.ErrProxyConnsUnsupported)

// errListenerClosed is every count's answer once the proxy's listener has
// closed: no connection the kernel counted after it, or before it and never
// accepted, will be accepted.
var errListenerClosed = fmt.Errorf("%w: the proxy's listener has closed", models.ErrProxyConnsUnsupported)

// SetListenerCounter makes the proxy have its listener counted by the hooks
// (agent.ListenerCountTaker): the agent hands it hooks that can count, before
// StartProxy, so each connection is routed by the kernel's pairing. Unset,
// the listener is opened as it always was.
func (p *Proxy) SetListenerCounter(c agent.ListenerCounter) {
	p.listenerCounter = c
}

// listen opens the proxy's listener at a single concrete addr (kept for unit
// tests); production StartProxy calls listenTargets with the exact redirect
// target set.
func (p *Proxy) listen(ctx context.Context, addr string) (net.Listener, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	sa, err := bindaddr.ParseSpecific(host)
	if err != nil {
		return nil, err
	}
	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil {
		return nil, err
	}
	return p.listenTargets(ctx, []bindaddr.SpecificAddr{sa}, uint16(port), false)
}

// listenSpecificTCP is bindaddr.ListenTCP, overridden in unit tests to simulate
// per-address bind refusals (EPERM/EACCES/EADDRINUSE/EAFNOSUPPORT).
var listenSpecificTCP = bindaddr.ListenTCP

// optionalV6BindErr marks a retryable port-unavailable failure on an optional
// IPv6 proxy listener target so Proxy.start only falls back to IPv4-only when
// optional IPv6 prevented port allocation (never on primary IPv4 bind errors).
type optionalV6BindErr struct {
	err error
}

func (e *optionalV6BindErr) Error() string { return e.err.Error() }
func (e *optionalV6BindErr) Unwrap() error { return e.err }

func ipv4OnlyTargets(addrs []bindaddr.SpecificAddr) []bindaddr.SpecificAddr {
	out := make([]bindaddr.SpecificAddr, 0, len(addrs))
	for _, sa := range addrs {
		if !sa.Is6() {
			out = append(out, sa)
		}
	}
	return out
}

// listenTargets opens plain-TCP proxy listeners on every concrete address in
// addrs (wrapping multiple addresses in a bindaddr.MultiListener whose Addr()
// is the primary IPv4 address). When optionalV6 is true, any refusal on an
// optional IPv6 target once the primary IPv4 target is bound (e.g. IPv6
// disabled, EPERM/EACCES from a sandbox/LSM, or fixed-port EADDRINUSE without
// a portMover) is logged at Warn and skipped so IPv4 workflows never fail
// startup. When listenerCounter is set, EVERY underlying socket is marked
// before listen() and has TCP Fast Open disabled.
func (p *Proxy) listenTargets(ctx context.Context, addrs []bindaddr.SpecificAddr, port uint16, optionalV6 bool) (net.Listener, error) {
	if len(addrs) == 0 {
		addrs = []bindaddr.SpecificAddr{bindaddr.Loopback4()}
	}
	var opened []net.Listener
	closeAll := func() {
		for _, l := range opened {
			_ = l.Close()
		}
	}
	var firstMarkErr error
	boundPort := port
	for _, sa := range addrs {
		var (
			ln      net.Listener
			markErr error
			err     error
		)
		if p.listenerCounter == nil {
			ln, err = listenSpecificTCP(context.Background(), sa, boundPort)
		} else {
			ln, markErr, err = listenMarkedSpecific(ctx, sa, boundPort, p.listenerCounter.MarkProxyListener)
		}
		if err != nil {
			canRetryPortMove := p.portMover != nil && isPortUnavailable(err)
			if optionalV6 && sa.Is6() && len(opened) > 0 {
				if !canRetryPortMove {
					p.logger.Warn("skipping optional IPv6 proxy listener target; continuing with IPv4 fallback",
						zap.String("target", sa.HostPort(boundPort)), zap.Error(err))
					continue
				}
				closeAll()
				return nil, &optionalV6BindErr{err: err}
			}
			closeAll()
			return nil, err
		}
		if boundPort == 0 {
			if ta, ok := ln.Addr().(*net.TCPAddr); ok && ta.Port > 0 && ta.Port <= 65535 {
				boundPort = uint16(ta.Port)
			}
		}
		if markErr != nil && firstMarkErr == nil {
			firstMarkErr = markErr
		}
		opened = append(opened, ln)
	}
	var out net.Listener
	if len(opened) == 1 {
		out = opened[0]
	} else {
		ml, err := bindaddr.NewMultiListener(opened...)
		if err != nil {
			closeAll()
			return nil, err
		}
		out = ml
	}
	if p.listenerCounter != nil {
		p.noteMark(out, firstMarkErr)
	}
	return out, nil
}

// adoptListener takes ln, the proxy's listener its agent bound and held before
// the hooks were made (PreBindPorts: a native macOS or Windows agent's), as
// listen's own: with a counter, the hooks mark it now (markListening), so its
// connections are counted as those of a listener the proxy bound itself. The
// mark comes after the socket's listen() here, which on those platforms loses
// nothing: their hooks number the connections themselves, from the shim's
// reports and the proxy's accepts, and only note the mark; no application is
// started before the agent says it is ready; and the canary proves the count
// before then (an unmarked or uncounted listener reads as unknown, never as
// settled). A mark that fails leaves it as listen's does: unmarked, its counts
// unknown, the proxy listening all the same, with a WARN.
func (p *Proxy) adoptListener(ln net.Listener) net.Listener {
	if p.listenerCounter == nil {
		return ln
	}
	p.noteMark(ln, markListening(ln, p.listenerCounter.MarkProxyListener))
	return ln
}

// listenerHasNativeV6 reports whether ln (or any underlying listener in a
// bindaddr.MultiListener) is actively bound on a native (non-IPv4-mapped)
// IPv6 address (such as ::1 on a host or a container's global IPv6 address).
func listenerHasNativeV6(ln net.Listener) bool {
	if ln == nil {
		return false
	}
	listeners := []net.Listener{ln}
	if ml, ok := ln.(*bindaddr.MultiListener); ok {
		listeners = ml.Listeners()
	}
	for _, l := range listeners {
		if ta, ok := l.Addr().(*net.TCPAddr); ok && ta.IP != nil && ta.IP.To4() == nil {
			return true
		}
	}
	return false
}

// markListening hands every underlying listening socket of ln (including all
// sockets in a bindaddr.MultiListener) to mark, and turns off TCP Fast Open on
// each, as ListenMarked does for the socket it opens.
func markListening(ln net.Listener, mark func(rc syscall.RawConn) error) error {
	listeners := []net.Listener{ln}
	if ml, ok := ln.(*bindaddr.MultiListener); ok {
		listeners = ml.Listeners()
	}
	for _, l := range listeners {
		tl, ok := l.(*net.TCPListener)
		if !ok {
			return fmt.Errorf("the proxy's listener is not TCP (%T)", l)
		}
		rc, err := tl.SyscallConn()
		if err != nil {
			return fmt.Errorf("reach the proxy's listener: %w", err)
		}
		if err := mark(rc); err != nil {
			return fmt.Errorf("marking it failed: %w", err)
		}
		if err := noFastOpen(l); err != nil {
			return err
		}
	}
	return nil
}

// noteMark keeps ln as the marked listener whose accepts are counted, or, when
// its mark failed (markErr), why its counts are unknown, said with a WARN.
func (p *Proxy) noteMark(ln net.Listener, markErr error) {
	p.acceptsMu.Lock()
	if markErr != nil {
		p.acceptsErr = fmt.Errorf("%w: %v", models.ErrProxyConnsUnsupported, markErr)
	} else {
		p.acceptsErr, p.acceptsLn = nil, ln
	}
	p.acceptsMu.Unlock()
	if markErr != nil {
		p.warnUncounted(markErr)
	}
}

// decideCounted records, once the canary has run and before the proxy says it
// is ready, whether the kernel counts the calls waiting for the proxy: the
// listener is marked, the canary was counted, and, for a proxy that holds its
// paired connections for their bytes (holdsPairedBytes), those bytes can be
// read. A count lost later does not change it (a read that then cannot vouch
// for every call says so: models.ErrProxyConnsUnsupported); with the switch
// off a NAT'd connection does, for good (dropCounting).
func (p *Proxy) decideCounted() {
	if _, err := p.Accepted(); err != nil {
		return
	}
	if p.holdsPairedBytes() && p.PairedBytesErr() != nil {
		return
	}
	p.countedFromStart.Store(true)
}

// CountedFromStart reports whether, when the proxy came up, the kernel counted
// the calls waiting for it (decideCounted): agent.CountingReporter.
func (p *Proxy) CountedFromStart() bool {
	return p.countedFromStart.Load() || p.countingLost.Load() != nil
}

// CountingLost is why, with the switch off, the run's calls stopped being
// counted after its start (dropCounting), nil while they are: every read of
// a test's misses from then on, and one in flight then, cannot vouch for
// every miss (agent.CountingReporter). The channel is closed then.
func (p *Proxy) CountingLost() (<-chan struct{}, error) {
	if e := p.countingLost.Load(); e != nil {
		return p.countingLostCh, *e
	}
	return p.countingLostCh, nil
}

// dropCounting is, with the switch off, a counted proxy's answer to a
// connection the kernel tied to none of the application's (a NAT between
// them): it cannot be paired, and the application's connection it is the
// proxy's side of will never settle. The proxy routes that connection by its
// source port, as it always did, so the application's call goes on working;
// every other connection still goes where its own pairing says (usesPairing).
// The run is counted no more, and an agent that settles reads answers every
// later read unread (CountingLost). The first such connection is said once,
// a WARN where a read waits for the run's calls and an INFO otherwise; each
// later one at DEBUG. It reports whether the connection is routed by its
// source port (false for a proxy that was not counting).
func (p *Proxy) dropCounting(conn net.Conn) bool {
	// The count before the reason: the caller that drops it sets the reason
	// first and clears the count after, so a count read as cleared here has
	// its reason set by the time it is read below.
	counted := p.countedFromStart.Load()
	if p.countingLost.Load() != nil {
		p.logger.Debug("keploy routes a connection to its proxy that the kernel could not tie to one of the application's by its source port",
			zap.String("from", conn.RemoteAddr().String()))
		return true
	}
	if !counted {
		return false
	}
	// The reason first, and by one caller only: a connection that drops the
	// count beside this one finds it set, and is routed too; and
	// CountedFromStart (so usesPairing), which reads either, never sees
	// neither.
	err := fmt.Errorf("%w: keploy found a connection to its proxy, from %s, that the kernel could not tie to one of the application's (a NAT between them?), so it cannot attribute this run's calls to its tests", models.ErrProxyConnsUnsupported, conn.RemoteAddr())
	if !p.countingLost.CompareAndSwap(nil, &err) {
		return true
	}
	p.countedFromStart.Store(false)
	if p.countingLostCh != nil {
		close(p.countingLostCh)
	}
	if !p.holdsPairedBytes() {
		// No read of this run's waits for its calls: nothing it learns
		// depends on the count.
		p.logger.Info("keploy found a connection to its proxy that the kernel could not tie to one of the application's (a NAT between them?): it routes each such connection by its source port, as before, and every other one by its own pairing",
			zap.String("from", conn.RemoteAddr().String()),
			zap.String("next_step", "keploy's proxy must see the application's own addresses: check for a NAT between the application and the agent"))
		return true
	}
	p.logger.Warn("keploy found a NAT'd connection it cannot attribute: it routes each such connection by its source port, as before, and every other one by its own pairing, but every later read of a test's misses is unread, so no noise is learned for the test sets read after it",
		zap.String("from", conn.RemoteAddr().String()),
		zap.String("next_step", "keploy's proxy must see the application's own addresses: check for a NAT between the application and the agent"))
	return true
}

func (p *Proxy) warnUncounted(err error) {
	if !p.holdsPairedBytes() {
		// No read of this run's waits for its calls: the proxy routes them
		// by their source port, as it always did.
		p.logger.Info("keploy's hooks cannot pair the connections to its proxy with the application's, so it routes them by their source port, as before",
			zap.Error(err))
		return
	}
	p.logger.Warn("keploy cannot count the connections waiting for its proxy, so it cannot tell that every call of a test is in its hands when the test's misses are read",
		zap.Error(err),
		zap.String("next_step", "check the agent's log for why its hooks could not count the proxy's listener, and report it"))
}

// canary proves the kernel's count works before the proxy says it is ready: it
// connects to the proxy's own marked listener, accepts that connection, and
// requires its sequence number. A count that is silently broken (the mark not
// copied, k_sockops not attached) then reads as unknown from the start, never
// as settled. A connection that arrives at the listener before the canary's is
// kept for the accept loop, counted there. It does nothing for an unmarked
// listener.
//
// The proxy's stop (ctx) ends it wherever it stands: its connect, which a
// listener whose queue is full holds for as long as the kernel retries the
// SYN, takes ctx, and its accept, which waits for a connection that may never
// come, ends as the stop closes the listener (a stopping proxy accepts nothing
// more). The proxy's shutdown, which removes the run's CA, runs only once the
// proxy has said it is ready. Nothing else ended them, and a stop that came
// then waited until the CLI killed the agent for want of progress, the CA
// still installed.
func (p *Proxy) canary(ctx context.Context, ln net.Listener) {
	if _, err := p.markedListener(); err != nil {
		return
	}
	defer context.AfterFunc(ctx, func() { _ = ln.Close() })()
	targets := []net.Listener{ln}
	if ml, ok := ln.(*bindaddr.MultiListener); ok {
		targets = ml.Listeners()
	}
	var d net.Dialer
	for _, targetLn := range targets {
		ta, ok := targetLn.Addr().(*net.TCPAddr)
		if !ok || ta == nil {
			continue
		}
		dialAddr := targetLn.Addr().String()
		network := "tcp4"
		if ta.IP != nil && ta.IP.To4() == nil {
			network = "tcp6"
		}
		c, err := d.DialContext(ctx, network, dialAddr)
		if err != nil {
			if p.canaryStopped(ctx) {
				return
			}
			err = fmt.Errorf("connect to the proxy's own listener (%s) to check the kernel's count: %w", dialAddr, err)
			p.accepts.Fail(fmt.Errorf("%w: %v", models.ErrProxyConnsUnsupported, err))
			p.warnUncounted(err)
			return
		}
		mineAddr := c.LocalAddr().(*net.TCPAddr)
		matched := false
		for !matched {
			conn, err := ln.Accept()
			if err != nil {
				_ = c.Close()
				if p.canaryStopped(ctx) {
					return
				}
				err = fmt.Errorf("accept the proxy's own check of the kernel's count (%s): %w", dialAddr, err)
				p.accepts.Fail(fmt.Errorf("%w: %v", models.ErrProxyConnsUnsupported, err))
				p.warnUncounted(err)
				return
			}
			if ra, ok := conn.RemoteAddr().(*net.TCPAddr); !ok || ra.Port != mineAddr.Port || !ra.IP.Equal(mineAddr.IP) {
				p.keepEarly(conn)
				continue
			}
			okCount := p.countAccept(conn)
			if okCount {
				p.checkPairedBytes(c, conn)
			}
			_ = conn.Close()
			// Never handled: nothing else would forget it, or its pairing.
			p.paired.remove(conn)
			p.pairs.Delete(pairKey(conn))
			if !okCount {
				_ = c.Close()
				return
			}
			matched = true
		}
		_ = c.Close()
	}
	p.logger.Debug("the kernel counts the connections to the proxy's listener")
}

// canaryStopped reports whether the proxy's stop (ctx) is what ended the
// canary. Then the count was never checked, and is unknown; and the
// connections it kept for the accept loop are closed: that loop sees the stop
// and returns, and must not hand one to a handler first.
func (p *Proxy) canaryStopped(ctx context.Context) bool {
	if ctx.Err() == nil {
		return false
	}
	p.accepts.Fail(fmt.Errorf("%w: the proxy was stopped before it checked the kernel's count", models.ErrProxyConnsUnsupported))
	p.closeEarly()
	p.logger.Debug("the proxy was stopped while it checked the kernel's count of its connections")
	return true
}

// keepEarly keeps a connection the canary accepted before its own, for the
// accept loop.
func (p *Proxy) keepEarly(c net.Conn) {
	p.earlyMu.Lock()
	defer p.earlyMu.Unlock()
	p.early = append(p.early, c)
}

// takeEarly hands the accept loop a connection the canary accepted before its
// own, in the order they came; none once the proxy's stop has closed them
// (closeEarly).
func (p *Proxy) takeEarly() net.Conn {
	p.earlyMu.Lock()
	defer p.earlyMu.Unlock()
	if len(p.early) == 0 {
		return nil
	}
	c := p.early[0]
	p.early = p.early[1:]
	return c
}

// closeEarly closes every connection the canary kept that the accept loop has
// not taken: the proxy has stopped, and nothing will take them. Under earlyMu,
// so a take in the loop's last round either gets a connection (which that
// round hands over, or closes at the stop) or none.
func (p *Proxy) closeEarly() {
	p.earlyMu.Lock()
	defer p.earlyMu.Unlock()
	for _, c := range p.early {
		_ = c.Close()
	}
	p.early = nil
}

// countAccept records an accepted connection's sequence number, as the kernel
// gave it, when the listener is the marked one. A number that cannot be read
// makes every count unknown from then on (with a WARN), and is false.
func (p *Proxy) countAccept(conn net.Conn) bool {
	if _, err := p.markedListener(); err != nil {
		return false
	}
	// Found under the conns put over it (NetConn), the count of writes
	// among them (relay.CountClientWrites).
	tc, ok := tcpConnOf(conn)
	if !ok {
		p.failCount(fmt.Errorf("an accepted connection is not TCP (%T)", conn))
		return false
	}
	rc, err := tc.SyscallConn()
	if err != nil {
		p.failCount(fmt.Errorf("reach an accepted connection's socket: %w", err))
		return false
	}
	var pairing agent.ProxyConnPairing
	if ap, ok := p.listenerCounter.(agent.AcceptedPeerPairer); ok {
		// The address accept() returned, kept by the conn: a connection
		// reset before the accept still has it.
		peer, _ := tc.RemoteAddr().(*net.TCPAddr)
		pairing, err = ap.ProxyConnPairPeer(rc, peer)
	} else {
		pairing, err = p.listenerCounter.ProxyConnPair(rc)
	}
	if err != nil {
		p.failCount(err)
		return false
	}
	// Kept only for a proxy that takes destinations from it: otherwise
	// pairedDest never takes the entry back.
	if p.usesPairing() {
		p.pairs.Store(pairKey(conn), pairing)
	}
	if pairing.AppSeq != 0 && pairing.Dst != nil && p.keepsConnections() {
		// Held until the proxy is done with it: a test's end waits for the
		// bytes the application writes to it (pairbytes.go). A proxy that
		// keeps no connection (an agent that settles no read) only routes
		// by the pairing: nothing would wait for the bytes.
		p.paired.add(tc, pairing.AppSeq, pairing.Dst.Instance)
		p.proveAppVisible(tc)
	}
	p.accepts.Add(pairing.Seq)
	if _, err := p.accepts.Accepted(); err != nil {
		p.failCount(err)
		return false
	}
	return true
}

// pairKey names an accepted connection by the connection itself, as the
// listener gave it to the accept loop: the handler is handed that connection,
// or the trackedConn that keeps it (inflight.go). Its two addresses would not
// do. An application connection reset while it waited for the proxy, and one
// the application then made from the same source port to the same proxy, are
// two accepted connections with the same two addresses, both waiting for the
// proxy; by them, the later one's pairing would replace the earlier one's
// before its handler took it, and send it to the later one's destination.
// The connection is taken from under the macOS and Windows count of what is
// written to it (relay.CountClientWrites), which the trackedConn keeps over it
// there.
func pairKey(conn net.Conn) net.Conn {
	if tc, ok := conn.(*trackedConn); ok {
		conn = tc.Conn
	}
	return relay.AcceptedConn(conn)
}

// usesPairing reports whether the proxy takes its connections' destinations
// from the kernel's pairing: under the proven switch, and with it off for a
// proxy whose calls were counted from its start (CountedFromStart), whether
// or not its agent settles reads, and whether or not a NAT'd connection has
// since dropped the count (dropCounting): only that connection, which the
// kernel paired with none of the application's, is routed by its source
// port. One that was not counted is the proxy it always was, routing by
// source port. Which paired connections it holds for the bytes on them is
// keepsConnections'.
func (p *Proxy) usesPairing() bool {
	return provenswitch.On() || p.CountedFromStart()
}

// holdsPairedBytes reports whether the proxy is one whose reads wait for the
// bytes on its paired connections, so that whether those bytes can be read
// decides whether it is counted: under the proven switch, or for an agent
// that settles reads (settleReads). Any other proxy uses the pairing only to
// route.
func (p *Proxy) holdsPairedBytes() bool {
	return provenswitch.On() || p.settleReads
}

// pairedDest is where an accepted connection of the counted listener is
// going, from its own socket (ProxyConnPairing), when the proxy uses the
// pairing (usesPairing): ok says the counter had it. A connection the kernel
// tied to no application connection has no destination (dst nil): under the
// switch the proxy refuses it, a capture loss, rather than guess one from a
// key another connection may share; with it off that one connection is
// routed by its source port (dropCounting), and every other keeps its own
// pairing. Taken once.
func (p *Proxy) pairedDest(conn net.Conn) (dst *agent.NetworkAddress, ok bool) {
	if p.listenerCounter == nil {
		return nil, false
	}
	// Taken whether or not it is used: one stored before the count was
	// dropped (dropCounting) is not left behind.
	v, ok := p.pairs.LoadAndDelete(pairKey(conn))
	if !ok || !p.usesPairing() {
		return nil, false
	}
	pairing := v.(agent.ProxyConnPairing)
	if pairing.AppSeq == 0 || pairing.Dst == nil {
		return nil, true
	}
	return pairing.Dst, true
}

// refuseUnpaired counts, and says, an accepted connection the kernel tied to
// no connection of the application's: keploy cannot tell where it is going.
func (p *Proxy) refuseUnpaired(conn net.Conn) {
	p.losses.Add(models.CaptureLossUnpairedConn, "from "+conn.RemoteAddr().String())
	p.logger.Warn("keploy refused a connection to its proxy that the kernel could not tie to a connection of the application's: it cannot tell where the connection was going",
		zap.String("from", conn.RemoteAddr().String()),
		zap.String("next_step", "keploy's proxy must see the application's own addresses: check for a NAT between the application and the agent"))
}

func (p *Proxy) failCount(err error) {
	if _, was := p.accepts.Accepted(); was != nil {
		return // said once
	}
	p.accepts.Fail(fmt.Errorf("%w: %v", models.ErrProxyConnsUnsupported, err))
	p.warnUncounted(err)
}

// closeAccepts ends the counts when the listener closes: a connection still
// waiting will never be accepted, so every wait ends, now, with that said,
// rather than waiting on a count that cannot grow. Called right after the
// listener is closed, before the shutdown's slower steps.
//
// The counts fail as the listener is dropped, under acceptsMu, which every
// read of them takes first (markedListener): a read finds the listener, or
// the counts failed, never neither, which it would take for a listener never
// marked.
func (p *Proxy) closeAccepts() {
	p.acceptsMu.Lock()
	p.acceptsLn = nil
	p.accepts.Fail(errListenerClosed)
	p.acceptsMu.Unlock()
	p.paired.fail(errListenerClosed)
}

// ListenMarked listens at addr the way the proxy does when the hooks count the
// connections completed to its listener: plain TCP, never MPTCP (an MPTCP
// listener's mark would reach none of its connections), with its socket handed
// to mark before listen(), so that every connection the listener can ever
// accept is one the kernel counts. markErr says why the listener is not
// marked; the listener is open all the same. err is listen's own failure.
func ListenMarked(ctx context.Context, addr string, mark func(rc syscall.RawConn) error) (ln net.Listener, markErr error, err error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, nil, err
	}
	sa, err := bindaddr.ParseSpecific(host)
	if err != nil {
		return nil, nil, err
	}
	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil {
		return nil, nil, err
	}
	return listenMarkedSpecific(ctx, sa, uint16(port), mark)
}

func listenMarkedSpecific(ctx context.Context, sa bindaddr.SpecificAddr, port uint16, mark func(rc syscall.RawConn) error) (ln net.Listener, markErr error, err error) {
	marked := false
	ln, err = bindaddr.ListenTCP(ctx, sa, port, func(_, _ string, rc syscall.RawConn) error {
		// One socket per listen; a second would be a listener the
		// first's mark does not cover.
		if marked || markErr != nil {
			markErr = errors.New("the proxy's listen made more than one socket")
			return nil
		}
		if err := mark(rc); err != nil {
			markErr = fmt.Errorf("marking it failed: %w", err)
			return nil
		}
		marked = true
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	if markErr == nil && !marked {
		markErr = errors.New("its listen never offered its socket to be marked")
	}
	// No TCP Fast Open, whatever the kernel's default: a Fast Open
	// connection's proxy side completes at its SYN, before the kernel numbers
	// the application's side of it, so the two would never pair.
	if markErr == nil {
		markErr = noFastOpen(ln)
	}
	return ln, markErr, nil
}

// markedListener is the marked listener, or why there is none.
func (p *Proxy) markedListener() (net.Listener, error) {
	p.acceptsMu.Lock()
	defer p.acceptsMu.Unlock()
	if p.acceptsLn != nil {
		return p.acceptsLn, nil
	}
	if p.acceptsErr != nil {
		return nil, p.acceptsErr
	}
	if _, err := p.accepts.Accepted(); err != nil {
		return nil, err
	}
	return nil, errListenerNotMarked
}

// Accepted is the highest n such that every connection the kernel numbered
// 1..n has been accepted by the proxy's marked listener. It only ever grows.
// It fails while the listener is not marked, once it has closed, or once a
// number could not be read: "unknown", never 0.
func (p *Proxy) Accepted() (uint64, error) {
	if _, err := p.markedListener(); err != nil {
		return 0, err
	}
	return p.accepts.Accepted()
}

// WaitAccepted returns once Accepted() >= n, or with ctx's error, or with
// Accepted's, at once or when it comes. It has no deadline of its own: each
// accept that completes a run of numbers wakes it.
func (p *Proxy) WaitAccepted(ctx context.Context, n uint64) error {
	if _, err := p.markedListener(); err != nil {
		return err
	}
	return p.accepts.WaitAccepted(ctx, n)
}

// ListenDrops are the kernel's counts of what it dropped at the proxy's
// marked listener (models.ListenDrops): the listener's own, then its network
// namespace's. It fails as Accepted does, and where the platform cannot read
// the listener's; the namespace's it cannot read is said in NetUnread, and
// every drop at the listener then counts.
func (p *Proxy) ListenDrops() (models.ListenDrops, error) {
	ln, err := p.markedListener()
	if err != nil {
		return models.ListenDrops{}, err
	}
	if _, err := p.accepts.Accepted(); err != nil {
		return models.ListenDrops{}, err
	}
	var tcpLns []*net.TCPListener
	if ml, ok := ln.(*bindaddr.MultiListener); ok {
		for _, sub := range ml.Listeners() {
			if tl, ok := sub.(*net.TCPListener); ok {
				tcpLns = append(tcpLns, tl)
			}
		}
	} else if tl, ok := ln.(*net.TCPListener); ok {
		tcpLns = append(tcpLns, tl)
	}
	if len(tcpLns) == 0 {
		return models.ListenDrops{}, fmt.Errorf("%w: proxy listener %T is not a TCP listener", models.ErrProxyConnsUnsupported, ln)
	}
	var totalOwn uint64
	var firstRC syscall.RawConn
	for _, tl := range tcpLns {
		rc, err := tl.SyscallConn()
		if err != nil {
			return models.ListenDrops{}, fmt.Errorf("%w: reach the proxy's listener: %v", models.ErrProxyConnsUnsupported, err)
		}
		if firstRC == nil {
			firstRC = rc
		}
		own, err := listenerDrops(rc)
		if err != nil {
			return models.ListenDrops{}, err
		}
		totalOwn += own
	}
	d := models.ListenDrops{Listener: totalOwn}
	if d.Net, err = netListenDrops(firstRC); err != nil {
		d.Net, d.NetUnread = 0, err.Error()
	} else {
		d.NetKnown = true
	}
	return d, nil
}

// Serve is the proxy's listener and accept loop, which StartProxy runs (and
// the hooks' root test drives with the kernel's count): it listens, says on
// ready that it is listening, or why not, and accepts until ctx ends.
func (p *Proxy) Serve(ctx context.Context, ready chan<- error) error {
	return p.start(ctx, ready)
}

// Compile-time proof that the proxy counts its accepts and takes the hooks'
// counter: were a method renamed, the agent's type assertion would stop
// matching and every begin and end would read "unknown".
var (
	_ agent.AcceptCounter      = (*Proxy)(nil)
	_ agent.ListenerCountTaker = (*Proxy)(nil)
	_ agent.PairedBytesWaiter  = (*Proxy)(nil)
	_ agent.PairedBytesSettler = (*Proxy)(nil)
	_ agent.PairedBytesChecker = (*Proxy)(nil)
	_ agent.CountingReporter   = (*Proxy)(nil)
)
