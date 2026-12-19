package proxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"runtime"
	"sync"
	"time"

	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/proxy/connseq"
	"go.keploy.io/server/v3/pkg/agent/proxy/synhold"
	"go.keploy.io/server/v3/pkg/agent/proxy/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// An application's connect is redirected to this proxy, whose listener would
// complete the handshake at once, whatever the destination does. While a
// connection's upstream will be dialled, the proxy holds its handshake
// (synhold) and dials the destination first: the application's connect then
// completes when the destination accepted, and fails the way the destination
// failed it — refused, unreachable, or never answered. The connection that
// dial opened is the one the proxy then uses for it (util.Predialed), so the
// destination sees the application's one connection, as it would without
// keploy.

// predialTTL bounds how long an upstream connection opened for a held
// handshake waits for the proxy to accept the application's end — on
// loopback that follows the answer within milliseconds. Past it the
// application gave up on the connection between the last check and the
// answer, and the upstream is closed.
const predialTTL = 5 * time.Second

type predialEntry struct {
	p        *util.Predialed
	at       time.Time
	listener treeListener
}

// treeListener is the listener the handshake hold found at a mock run's local
// destination as it dialed it (treeListenerAt): the process holding the
// socket (listenerOwner), when a socket listened there (found).
type treeListener struct {
	owner int
	found bool
}

// predials holds each pre-dialled upstream from the moment its handshake is
// released until handleConnection takes it, keyed by the application's end.
type predials struct {
	mu sync.Mutex
	m  map[netip.AddrPort]predialEntry
}

func (t *predials) put(client netip.AddrPort, p *util.Predialed) {
	t.putWith(client, p, treeListener{})
}

// putWith is put with the listener the hold found at the destination as it
// dialed it (takeWith gives it back).
func (t *predials) putWith(client netip.AddrPort, p *util.Predialed, l treeListener) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m == nil {
		t.m = map[netip.AddrPort]predialEntry{}
	}
	if old, ok := t.m[client]; ok {
		old.p.CloseIfUnused() // a new handshake from the same end: the old one was abandoned
	}
	t.m[client] = predialEntry{p: p, at: time.Now(), listener: l}
}

// drop closes and forgets the pre-dial kept for client, if any: a new
// handshake from that end supersedes it.
func (t *predials) drop(client netip.AddrPort) {
	if p := t.take(client); p != nil {
		p.CloseIfUnused()
	}
}

func (t *predials) take(client netip.AddrPort) *util.Predialed {
	p, _ := t.takeWith(client)
	return p
}

// takeWith is take with the listener putWith kept beside the connection.
func (t *predials) takeWith(client netip.AddrPort) (*util.Predialed, treeListener) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.m[client]
	if !ok {
		return nil, treeListener{}
	}
	delete(t.m, client)
	return e.p, e.listener
}

// reap closes the upstreams whose application never completed its handshake.
func (t *predials) reap(now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for k, e := range t.m {
		if now.Sub(e.at) > predialTTL {
			e.p.CloseIfUnused()
			delete(t.m, k)
		}
	}
}

func (t *predials) closeAll() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for k, e := range t.m {
		e.p.CloseIfUnused()
		delete(t.m, k)
	}
}

// failedDests rate-limits the Info line for a destination that fails held
// connects: once a minute per destination, so a retry loop against a
// dependency that is down does not flood the log.
type failedDests struct {
	mu   sync.Mutex
	last map[string]time.Time
}

func (f *failedDests) first(dest string, now time.Time) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.last == nil || len(f.last) >= 1024 {
		f.last = map[string]time.Time{}
	}
	if t, ok := f.last[dest]; ok && now.Sub(t) < time.Minute {
		return false
	}
	f.last[dest] = now
	return true
}

// clientEnd is the application's end of an accepted connection, as its SYN
// carried it (an IPv4 address for a v4-mapped one).
func clientEnd(a net.Addr) (netip.AddrPort, bool) {
	tcp, ok := a.(*net.TCPAddr)
	if !ok {
		return netip.AddrPort{}, false
	}
	ap := tcp.AddrPort()
	return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port()), true
}

// destAddr is a redirected connection's destination as the proxy dials it.
func destAddr(d *agent.NetworkAddress) string {
	if d.Version == 6 {
		return fmt.Sprintf("[%v]:%v", util.ToIPv6AddressStr(d.IPv6Addr), d.Port)
	}
	return fmt.Sprintf("%v:%v", util.ToIP4AddressStr(d.IPv4Addr), d.Port)
}

// dialsUpstream reports whether handleConnection will dial the destination
// of a connection under this session: always while recording; while testing,
// only when traffic passes through to real dependencies instead of being
// served from mocks. Read from the session, not from the proxy's fields that
// Record rewrites, since it runs on decision goroutines.
func (p *Proxy) dialsUpstream(rule *agent.Session) bool {
	if rule.Mode != models.MODE_TEST {
		return true
	}
	return p.GlobalPassthrough || rule.OpportunisticTLSIntercept || !rule.Mocking
}

// treeListenerAt is the listener at dest, a held connection's destination, as
// serveTreeListener asks for it (a mock run's local destination; none for
// any other): the hold looks before its dial, which is the connection the
// listener accepts for the application. serveTreeListener, which comes
// after, takes it: a listener that takes one connection and closes (a Gradle
// daemon's for the test worker it forks) is gone by then, and the call was
// closed as one the connect of which nothing accepted, while its listener
// had accepted the hold's dial for it (the daemon then failed writing to
// that dial, "Broken pipe", and the build hung).
func (p *Proxy) treeListenerAt(dest *agent.NetworkAddress) treeListener {
	if !p.refusesLocal() {
		return treeListener{}
	}
	ip, ok := treeListenerIP(destAddr(dest))
	if !ok {
		return treeListener{}
	}
	owner, found := listenerOwner(ip, dest.Port)
	return treeListener{owner: owner, found: found}
}

func (p *Proxy) refusesLocal() bool {
	return p.mockMode && !p.IsDocker && p.appPID != 0
}

func unowned(dest *agent.NetworkAddress) bool {
	host, _, err := net.SplitHostPort(destAddr(dest))
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	if ip.IsUnspecified() {
		ip = net.IPv4(127, 0, 0, 1)
		if dest.Version == 6 {
			ip = net.IPv6loopback
		}
	}
	if ip == nil || !ip.IsLoopback() {
		return false
	}
	return !listening(ip, dest.Port) && (!recorded.has(dest.Port) || recorded.child(dest.Port))
}

// decideHandshake is synhold's Decide for this proxy: it dials the held
// connection's destination, keeps the connection for handleConnection, and
// answers the application's handshake the way the destination answered.
func (p *Proxy) decideHandshake(lookup agent.HandshakeDestInfo) synhold.Decide {
	return func(ctx context.Context, client, proxy netip.AddrPort) synhold.Decision {
		// Whatever an earlier handshake from this end left is not this
		// connection's.
		p.predials.drop(client)
		rule := p.getSession()
		if rule == nil {
			return synhold.Decision{Outcome: synhold.Accept}
		}
		if rule.Mode == models.MODE_TEST {
			ctx = util.WithBlockMetadataDials(ctx)
		}
		if !p.dialsUpstream(rule) {
			// A replay serves its calls from mocks, so nothing is dialled at
			// the handshake: except, under the proven switch, a mock.real
			// destination known from the address alone, which the app
			// reaches for real, so its connect must answer as the real one
			// does.
			if !p.refusesLocal() && p.realList() == nil {
				return synhold.Decision{Outcome: synhold.Accept}
			}
			dest, err := lookup.GetForHandshake(ctx, client, proxy)
			if err != nil {
				return synhold.Decision{Outcome: synhold.Accept}
			}
			label, isReal, metadataBlocked := p.realAtHandshakeChecked(rule.Mode, dest)
			if metadataBlocked {
				return synhold.Decision{Outcome: synhold.Accept}
			}
			if isReal {
				return p.dialHeld(ctx, lookup, client, proxy, dest, label)
			}
			if !p.refusesLocal() || !unowned(dest) {
				return synhold.Decision{Outcome: synhold.Accept}
			}
			p.logger.Debug("nothing listens at the local destination; refusing the connect",
				zap.String("client", client.String()), zap.String("destination", destAddr(dest)))
			return synhold.Decision{Outcome: synhold.Refuse}
		}
		dest, err := lookup.GetForHandshake(ctx, client, proxy)
		if err != nil {
			// Not a connection the connect hook redirected (or its record is
			// gone): handleConnection treats it as untracked, as before.
			p.logger.Debug("held handshake has no recorded destination; letting it complete",
				zap.String("client", client.String()), zap.Error(err))
			return synhold.Decision{Outcome: synhold.Accept}
		}
		label, _, metadataBlocked := p.realAtHandshakeChecked(rule.Mode, dest)
		if metadataBlocked {
			return synhold.Decision{Outcome: synhold.Accept}
		}
		return p.dialHeld(ctx, lookup, client, proxy, dest, label)
	}
}

// dialHeld dials a held handshake's destination and answers the application's
// handshake the way the destination answered, keeping the connection for
// handleConnection. label is the mock.real destination dest is, "" for a
// dependency: a REAL destination that does not accept counts as a failed
// connection of the open test's REAL row, as the app sees it fail.
func (p *Proxy) dialHeld(ctx context.Context, lookup agent.HandshakeDestInfo, client, proxy netip.AddrPort, dest *agent.NetworkAddress, label string) synhold.Decision {
	addr := destAddr(dest)
	// Looked at before the dial, while the SYN is held: the dial below is
	// what the listener accepts for the application, and one that takes a
	// single connection and closes is gone once it has.
	listener := p.treeListenerAt(dest)
	conn, err := p.dialWhileHeld(ctx, lookup, client, proxy, addr)
	if errors.Is(err, errHandshakeAbandoned) {
		// The app's connect to its real destination failed.
		_, _ = p.realDialFailed(addr, label, realOrigin(dest))
		if p.failedDests.first("gave up "+addr, time.Now()) {
			p.logger.Info("the application gave up connecting to a dependency before the dependency's answer "+
				"reached it (its connect timed out or was cancelled), as it would without keploy; nothing is recorded for it",
				zap.String("destination", addr))
		}
		return synhold.Decision{Outcome: synhold.Drop}
	}
	if err != nil {
		// A dial error with no network-level counterpart (the proxy's own
		// limits) is answered with Accept: the connection completes and
		// fails in handleConnection's own dial, which reports it, as
		// before handshakes were held.
		out := synhold.OutcomeFor(err)
		p.logger.Debug("destination did not accept; answering the application's handshake the same way",
			zap.String("client", client.String()), zap.String("destination", addr),
			zap.Stringer("answer", out), zap.Error(err))
		telling := false
		if out != synhold.Accept {
			label, telling = p.realDialFailed(addr, label, realOrigin(dest))
		}
		if out != synhold.Accept && p.failedDests.first("refused "+addr, time.Now()) {
			what, recorded := "a dependency", "nothing is recorded for that attempt"
			switch {
			case label != "":
				what, recorded = "a mock.real destination ("+label+")", "the test's REAL row counts it failed"
			case telling:
				what, recorded = "a destination Docker is still starting a container at", "if that container is one mock.real lists, the test's REAL row counts it failed once keploy can tell"
			}
			p.logger.Info(what+" did not accept the application's connection; the application's connect "+
				"failed the same way, as it would without keploy (an application that tries another address of the "+
				"same name, IPv4 after IPv6 say, may still connect), and "+recorded,
				zap.String("destination", addr), zap.Stringer("answer", out), zap.Error(err))
		}
		return synhold.Decision{Outcome: out}
	}
	pre := util.NewPredialed(addr, conn)
	return synhold.Decision{
		Outcome: synhold.Accept,
		// Published before the SYN is let through, so handleConnection
		// finds it when the connection arrives.
		Keep:    func() { p.predials.putWith(client, pre, listener) },
		Discard: pre.CloseIfUnused,
	}
}

// handshakeRecheck is how often a held handshake's dial checks that the
// application still waits for it.
var handshakeRecheck = time.Second

var errHandshakeAbandoned = errors.New("the application closed the connecting socket")

// dialWhileHeld dials addr for a held handshake. It has no timeout of its
// own: the kernel's SYN retries bound it, the same retries (same network
// namespace) that bound the application's own connect. But an application
// with a shorter connect timeout gives up first, and its retries would each
// leave a dial — and a held SYN — running for that whole time; so the dial
// is abandoned as soon as the application's connecting socket is gone.
func (p *Proxy) dialWhileHeld(ctx context.Context, lookup agent.HandshakeDestInfo, client, proxy netip.AddrPort, addr string) (*connseq.Upstream, error) {
	if p.onDialWhileHeld != nil {
		p.onDialWhileHeld()
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		conn *connseq.Upstream
		err  error
	}
	res := make(chan result, 1)
	go func() {
		// Sent even if the dial panics, so the decision always returns.
		r := result{err: errors.New("the dial did not complete")}
		defer func() { res <- r }()
		defer utils.Recover(p.logger)
		r.conn, r.err = util.DialUpstream(ctx, nil, "tcp", addr)
	}()
	t := time.NewTicker(handshakeRecheck)
	defer t.Stop()
	for {
		select {
		case r := <-res:
			// The application may have given up while the dial was finishing
			// (a connect timeout shorter than the destination's answer):
			// check once more, so the destination is not left holding a
			// connection nobody will use.
			if r.err == nil {
				if _, err := lookup.GetForHandshake(ctx, client, proxy); errors.Is(err, agent.ErrConnectingSocketGone) {
					_ = r.conn.Close()
					p.logger.Debug("the application gave up on a held connection as its destination answered; closed the connection",
						zap.String("client", client.String()), zap.String("destination", addr))
					return nil, errHandshakeAbandoned
				}
			}
			return r.conn, r.err
		case <-t.C:
			// Only the socket's absence ends the dial; a lookup that failed
			// for any other reason (a netlink hiccup) says nothing about it.
			if _, err := lookup.GetForHandshake(ctx, client, proxy); errors.Is(err, agent.ErrConnectingSocketGone) {
				cancel()
				if r := <-res; r.conn != nil {
					_ = r.conn.Close()
				}
				p.logger.Debug("the application gave up on a held connection; stopped dialling its destination",
					zap.String("client", client.String()), zap.String("destination", addr))
				return nil, errHandshakeAbandoned
			}
		}
	}
}

// holdState is the handshake hold's lifecycle on a proxy: armed with the
// listener's context when the listener opens, started by the first session
// whose connections dial their destination, stopped when the listener
// closes.
type holdState struct {
	mu   sync.Mutex
	ctx  context.Context // nil until armed, and again once stopped
	stop func()          // non-nil once started
	// tried is the session the last attempt to start was for: each session
	// tries at most once, so a host where holding cannot work pays for it
	// once per session, not once per call.
	tried *agent.Session
	// reported: the reason it could not start has been logged at Info; a
	// later session tries again, and logs a failure only at Debug.
	reported bool
}

// armHandshakeHold records the listener's context and starts holding if the
// current session already needs it.
func (p *Proxy) armHandshakeHold(ctx context.Context) {
	p.hold.mu.Lock()
	p.hold.ctx = ctx
	p.hold.mu.Unlock()
	p.ensureHandshakeHold(p.getSession())
}

// ensureHandshakeHold starts holding handshakes for rule, the session about
// to take effect, if its connections dial their destination and the
// listener is open.
func (p *Proxy) ensureHandshakeHold(rule *agent.Session) {
	// A replay with mock.real destinations holds too: a REAL connect must
	// answer as the real destination does (decideHandshake).
	if rule == nil || !(p.dialsUpstream(rule) || p.refusesLocal() || p.realList() != nil) {
		return
	}
	p.hold.mu.Lock()
	defer p.hold.mu.Unlock()
	if p.hold.stop != nil || p.hold.ctx == nil || p.hold.ctx.Err() != nil || p.hold.tried == rule {
		return
	}
	p.hold.tried = rule
	// A replay holds only for its REAL connects: without the hold, the app's
	// connect to a REAL destination that refuses is accepted and then reset,
	// which the user must be able to tell, so it is said at Info too.
	report := !p.hold.reported && (p.dialsUpstream(rule) || p.realList() != nil)
	p.hold.stop = p.startHandshakeHold(p.hold.ctx, report)
	// Tried again with the next session, and said at Debug: under the proven
	// switch only once it was said at Info, so a replay's quiet try does not
	// silence a later record's.
	if p.hold.stop == nil && (report || !provenswitch.On()) {
		p.hold.reported = true
	}
}

// stopHandshakeHold stops holding for good: the listener has closed.
func (p *Proxy) stopHandshakeHold() {
	p.hold.mu.Lock()
	stop := p.hold.stop
	p.hold.ctx = nil
	p.hold.mu.Unlock()
	if stop != nil {
		stop()
	}
}

// startHandshakeHold holds the handshakes to the proxy's listener until the
// returned stop is called; once ctx ends, the decisions still in flight end
// and new ones accept at once. Where it cannot (no nf_tables or
// NFQUEUE in the kernel, no CAP_NET_ADMIN, no sock_diag, a DestInfo that
// cannot name a connection before it is established), handshakes complete at
// once, as they always did, and the reason is logged once.
//
// The decisions in flight end with ctx, so a SYN held at shutdown is
// answered at once rather than left for the application's next
// retransmission; the caller stops holding when its listener closes.
//
// It returns nil when it could not start, saying why at Info when report is
// set (the first time) and at Debug otherwise.
func (p *Proxy) startHandshakeHold(ctx context.Context, report bool) (stop func()) {
	notHeld := func(reason string, err error) func() {
		log := p.logger.Debug
		// Off Linux it is not a failure: holding handshakes is Linux-only.
		if report && runtime.GOOS == "linux" {
			log = p.logger.Info
		}
		log("could not hold the application's connections until their destination answers, so a "+
			"dependency that refuses, is unreachable, or does not answer is seen by the application as a "+
			"connection that opened and then closed (EOF), not as the connect error it would get without keploy",
			zap.String("reason", reason), zap.Error(err),
			zap.String("needs", "nf_tables with the nft_queue and nft_reject_inet modules, nfnetlink_queue, "+
				"sock_diag (inet_diag, tcp_diag), and CAP_NET_ADMIN"))
		return nil
	}
	if p.DisableHandshakeHold {
		p.logger.Debug("holding handshakes is turned off (--disable-handshake-hold); each connection is accepted at once")
		return func() {}
	}
	lookup, ok := p.DestInfo.(agent.HandshakeDestInfo)
	if !ok {
		return notHeld("the connection hooks in use cannot name a connection's destination during its handshake", nil)
	}
	if err := lookup.CheckHandshakeLookup(ctx); err != nil {
		return notHeld("sock_diag cannot name a connecting socket", err)
	}
	h, err := synhold.Start(ctx, p.logger, uint16(p.Port), p.decideHandshake(lookup))
	if err != nil {
		return notHeld("could not start holding handshakes", err)
	}
	p.logger.Debug("holding each connection's handshake until its destination answers",
		zap.Uint32("proxyPort", p.Port))

	done := make(chan struct{})
	var once sync.Once
	stop = func() {
		once.Do(func() {
			close(done)
			if err := h.Close(); err != nil {
				p.logger.Debug("failed to remove the handshake-hold rules", zap.Error(err))
			}
			p.predials.closeAll()
		})
	}
	go func() {
		defer utils.Recover(p.logger)
		t := time.NewTicker(predialTTL / 3)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case now := <-t.C:
				p.predials.reap(now)
			}
		}
	}()
	return stop
}
