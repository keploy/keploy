package routes

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"

	"go.uber.org/zap"

	coreAgent "go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/proxy/util"
	"go.keploy.io/server/v3/pkg/neterr"
	"go.keploy.io/server/v3/pkg/replaycaller"
)

// Replayed callers: keploy test shows the application the caller each test
// case recorded (pkg/replaycaller says how and why). The replayer sends such
// a test case to this agent's API port, beginning the connection with a
// PROXY protocol v1 line; the API listener tells those connections from its
// HTTP ones by their first bytes (sniffListener) and hands them to the
// replayed-call forwarder here, which dials the application's port naming
// the caller (coreAgent.ReplayCallerNamer) and pipes the bytes both ways.
//
// The agent shares the application's network namespace in every mode it
// replays in (natively the host's, in Docker the application's container's,
// in Kubernetes the pod's), so the application's port is the agent's
// loopback's, as it is for record's ingress.

// replayCallersKey carries the replayed-call forwarder of the agent's API
// server (WithReplayCallers).
type replayCallersKey struct{}

// WithReplayCallers returns ctx carrying namer, for StartAgentServer to
// forward replayed calls with: its listener then hands a connection that
// begins with a PROXY line to the forwarder, and /agent/health says
// models.CapabilityReplayCaller. A nil namer leaves ctx as it is: the server
// forwards nothing and says nothing, as before. The agent command sets it
// from the agent service, only in test mode (agent.Agent.ReplayCallerNamer).
func WithReplayCallers(ctx context.Context, namer coreAgent.ReplayCallerNamer) context.Context {
	if namer == nil {
		return ctx
	}
	return context.WithValue(ctx, replayCallersKey{}, namer)
}

// replayCallersFrom is the namer WithReplayCallers put on ctx, or nil.
func replayCallersFrom(ctx context.Context) coreAgent.ReplayCallerNamer {
	n, _ := ctx.Value(replayCallersKey{}).(coreAgent.ReplayCallerNamer)
	return n
}

// forwardsReplayedCallers reports whether the server that answers a request
// on ctx forwards replayed calls: StartAgentServer puts its namer on every
// request's context only once its listener sniffs for them.
func forwardsReplayedCallers(ctx context.Context) bool {
	return replayCallersFrom(ctx) != nil
}

const (
	// replayLineWait bounds the read of a replayed call's PROXY line once
	// its first bytes said it is one: the replayer writes it whole, at once.
	replayLineWait = 5 * time.Second
	// replayDialWait bounds each dial of the application's port: on its own
	// network namespace's loopback a dial is answered at once, accepted or
	// refused, and an application still starting refuses it.
	replayDialWait = 5 * time.Second
	// replayAckWait bounds the write of the agent's one-byte answer.
	replayAckWait = 5 * time.Second
)

// replayForwarder forwards replayed calls to the application.
type replayForwarder struct {
	logger *zap.Logger
	namer  coreAgent.ReplayCallerNamer
	// isLocal says whether an address is one of the network namespace's own
	// (util.IsLocalAddr); a test's otherwise.
	isLocal func(netip.Addr) (bool, error)
	// authorized says whether a replayed call's credential (its auth line,
	// an Authorization header value) is one the agent's API takes
	// (routerAuthorizes); a test's otherwise.
	authorized func(auth string) bool
	// listenAddrs says where the application listens on a port
	// (coreAgent.ReplayAppListenAddrs), or is nil: dialApp dials those
	// addresses when every replayTargets one refuses.
	listenAddrs func(ctx context.Context, port uint16) ([]netip.Addr, error)
}

// newReplayForwarder is the forwarder of the agent's API server whose router
// is router: a replayed call is served only with a credential router's guard
// takes, as for every API request.
func newReplayForwarder(logger *zap.Logger, namer coreAgent.ReplayCallerNamer, router http.Handler) *replayForwarder {
	f := &replayForwarder{logger: logger, namer: namer, isLocal: util.IsLocalAddr, authorized: routerAuthorizes(router)}
	if l, ok := namer.(coreAgent.ReplayAppListenAddrs); ok {
		f.listenAddrs = l.AppListenAddrs
	}
	return f
}

// replayCallerAuthPath is the route a replayed call's credential is checked
// on (Agent.ReplayCallerAuth): the router's guard (Authenticate, or
// serveWithoutToken for an agent its operator started with no token) runs
// before it as before every route, so the forwarder serves exactly whom the
// agent's API serves.
const replayCallerAuthPath = agentRoutePrefix + "/replay-caller"

// routerAuthorizes is whether router answers a GET of replayCallerAuthPath
// carrying auth as its Authorization header with 204: its guard took the
// credential. A router without the route (an embedder's) answers otherwise,
// and no replayed call is served.
func routerAuthorizes(router http.Handler) func(auth string) bool {
	return func(auth string) bool {
		if router == nil {
			return false
		}
		req, err := http.NewRequest(http.MethodGet, replayCallerAuthPath, nil)
		if err != nil {
			return false
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		w := &statusOnly{header: http.Header{}}
		router.ServeHTTP(w, req)
		return w.status() == http.StatusNoContent
	}
}

// statusOnly is the ResponseWriter routerAuthorizes serves its request with:
// it keeps the status and drops the body.
type statusOnly struct {
	header http.Header
	code   int
}

func (w *statusOnly) Header() http.Header         { return w.header }
func (w *statusOnly) Write(b []byte) (int, error) { w.WriteHeader(http.StatusOK); return len(b), nil }
func (w *statusOnly) WriteHeader(code int) {
	if w.code == 0 {
		w.code = code
	}
}
func (w *statusOnly) status() int {
	if w.code == 0 {
		return http.StatusOK
	}
	return w.code
}

// replayTargets is where a replayed call whose line names dst is dialed, in
// order: dst itself when it is the loopback, and then the other family's
// loopback (the line names the loopback of the caller's family, and an
// application may listen on only one: on 0.0.0.0 for an IPv6 caller, on
// ::1 for a Node "localhost" and an IPv4 one, where a direct dial of
// localhost would have tried both); dst alone when it is one of the network
// namespace's own addresses (isLocal); else the loopback, IPv4's and then
// IPv6's, on dst's port. Never another address: the forwarder is reachable by
// whatever can reach the agent's API port, and must not relay a connection
// off the host to wherever its line says. An address isLocal cannot answer
// for is taken as not local.
func replayTargets(dst netip.AddrPort, isLocal func(netip.Addr) (bool, error)) []netip.AddrPort {
	a := dst.Addr().Unmap()
	port := dst.Port()
	if a.IsLoopback() {
		other := netip.IPv6Loopback()
		if a.Is6() {
			other = netip.AddrFrom4([4]byte{127, 0, 0, 1})
		}
		return []netip.AddrPort{netip.AddrPortFrom(a, port), netip.AddrPortFrom(other, port)}
	}
	if a.IsValid() && !a.IsUnspecified() && !a.IsMulticast() && isLocal != nil {
		if ok, err := isLocal(a); err == nil && ok {
			return []netip.AddrPort{netip.AddrPortFrom(a, port)}
		}
	}
	return []netip.AddrPort{
		netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), port),
		netip.AddrPortFrom(netip.IPv6Loopback(), port),
	}
}

// serve forwards one replayed call: c's first bytes, in br, are its PROXY
// line, and what follows in br and on c is the replayer's for the
// application. A line that is not one (replaycaller.Parse: UNKNOWN, a
// malformed or overlong line, mixed families) or names port 0 closes c with
// no answer, as does a call whose auth line (replaycaller.ReadAuth) carries
// no credential the agent's API takes (authorized): nothing is dialed for
// it. Otherwise it dials the application (dialApp), answers how that
// went (replaycaller.AckOK, AckRefused or AckFailed), and on AckOK pipes the
// bytes both ways until both sides are done or ctx (the server's) ends.
func (f *replayForwarder) serve(ctx context.Context, c net.Conn, br *bufio.Reader) {
	_ = c.SetReadDeadline(time.Now().Add(replayLineWait))
	line, err := replaycaller.ReadLine(br)
	if err == nil {
		var h replaycaller.Header
		if h, err = replaycaller.Parse(line); err == nil && h.Dst.Port() == 0 {
			err = errors.New("the PROXY line names port 0")
		}
		var auth string
		if err == nil {
			auth, err = replaycaller.ReadAuth(br)
		}
		if err == nil && (f.authorized == nil || !f.authorized(auth)) {
			// As the API refuses a request without the token: nothing is
			// dialed, and no answer says why.
			f.logger.Warn("refused a replayed call to the agent's API that does not carry this agent's control-plane token",
				zap.Stringer("from", c.RemoteAddr()))
			_ = c.Close()
			return
		}
		if err == nil {
			_ = c.SetReadDeadline(time.Time{})
			f.forward(ctx, c, br, h)
			return
		}
	}
	f.logger.Debug("closed a connection to the agent's API that began with \"PROXY \" but is not a replayed call keploy test sends",
		zap.Stringer("from", c.RemoteAddr()), zap.Error(err))
	_ = c.Close()
}

// forward dials the application for h, answers, and pipes.
func (f *replayForwarder) forward(ctx context.Context, c net.Conn, br *bufio.Reader, h replaycaller.Header) {
	app, named, refused, err := f.dialApp(ctx, h)
	ack := replaycaller.AckOK
	switch {
	case err == nil:
	case refused:
		ack = replaycaller.AckRefused
	default:
		ack = replaycaller.AckFailed
	}
	_ = c.SetWriteDeadline(time.Now().Add(replayAckWait))
	_, werr := c.Write([]byte{ack})
	_ = c.SetWriteDeadline(time.Time{})
	if err != nil || werr != nil {
		if err != nil && !refused {
			f.logger.Debug("keploy could not reach the application's port for a replayed test case",
				zap.Uint16("port", h.Dst.Port()), zap.Error(err))
		}
		if app != nil {
			_ = app.Close()
		}
		_ = c.Close()
		return
	}
	if !named {
		f.logger.Debug("the application sees keploy's address, not the caller its test case recorded, as the caller of a replayed test case",
			zap.Uint16("port", h.Dst.Port()))
	}
	pipeReplayed(ctx, c, br, app)
}

// dialApp dials the application for h at each of replayTargets in turn,
// and, when every one of them refused or failed, at each address the
// application listens on for h's port (listenAddrs, listenTargets),
// naming h.Src as the caller of each dial (the namer, in the dialer's
// Control), until one is accepted. refused reports that some target refused
// the dial: nothing listens there yet, and the replayer re-sends as it does
// a refused dial of its own. named reports whether the accepted connection's
// caller was named.
func (f *replayForwarder) dialApp(ctx context.Context, h replaycaller.Header) (app net.Conn, named, refused bool, err error) {
	targets := replayTargets(h.Dst, f.isLocal)
	extended := false
	for i := 0; i < len(targets); i++ {
		to := targets[i]
		named = false
		d := net.Dialer{Timeout: replayDialWait}
		if f.namer != nil {
			d.Control = func(network, _ string, rc syscall.RawConn) error {
				named = f.namer.NameReplayedCaller(rc, network, h.Src)
				return nil
			}
		}
		c, derr := d.DialContext(ctx, "tcp", to.String())
		if derr == nil {
			return c, named, false, nil
		}
		if neterr.IsConnRefused(derr) {
			refused = true
		}
		err = derr
		if ctx.Err() != nil {
			break
		}
		// Every loopback refused: an application that listens only on one
		// of its own addresses is dialed there next, once.
		if i == len(targets)-1 && !extended && f.listenAddrs != nil {
			extended = true
			if addrs, lerr := f.listenAddrs(ctx, h.Dst.Port()); lerr == nil {
				targets = append(targets, listenTargets(h.Dst.Port(), addrs, targets, f.isLocal)...)
			}
		}
	}
	return nil, false, refused, err
}

// listenTargets is where an application that refused every replayTargets
// address is dialed next: each address it listens on for port (listen), once,
// that replayTargets did not already try (tried) and that is one of the
// network namespace's own (isLocal). A wildcard (0.0.0.0, ::), which the
// loopback dials already reached, a multicast address, and one isLocal cannot
// answer for are skipped: the forwarder dials nothing off the host.
func listenTargets(port uint16, listen []netip.Addr, tried []netip.AddrPort, isLocal func(netip.Addr) (bool, error)) []netip.AddrPort {
	var out []netip.AddrPort
	seen := map[netip.AddrPort]bool{}
	for _, t := range tried {
		seen[t] = true
	}
	for _, a := range listen {
		a = a.Unmap()
		if !a.IsValid() || a.IsUnspecified() || a.IsMulticast() || a.Zone() != "" {
			continue
		}
		if !a.IsLoopback() {
			if isLocal == nil {
				continue
			}
			if ok, err := isLocal(a); err != nil || !ok {
				continue
			}
		}
		to := netip.AddrPortFrom(a, port)
		if seen[to] {
			continue
		}
		seen[to] = true
		out = append(out, to)
	}
	return out
}

// pipeReplayed copies the replayer's bytes (from, which holds what was read
// past the PROXY line, then c) to app and app's to c, until both directions
// are done: each end's FIN is passed on as a half-close of the other's
// connection, so a request whose client half-closes still gets its answer,
// and an error on either side closes both. ctx's end (the agent's server
// stopping) closes both at once.
func pipeReplayed(ctx context.Context, c net.Conn, from io.Reader, app net.Conn) {
	closeBoth := func() {
		_ = c.Close()
		_ = app.Close()
	}
	stop := context.AfterFunc(ctx, closeBoth)
	defer stop()
	defer closeBoth()
	done := make(chan struct{}, 2)
	half := func(dst net.Conn, src io.Reader) {
		defer func() { done <- struct{}{} }()
		if _, err := io.Copy(dst, src); err != nil {
			closeBoth()
			return
		}
		if cw, ok := dst.(interface{ CloseWrite() error }); ok {
			if cw.CloseWrite() == nil {
				return
			}
		}
		closeBoth()
	}
	go half(app, from)
	go half(c, app)
	<-done
	<-done
}

// ReplayCallerAuth answers 204 to whomever the router's guard let through:
// the replayed-call forwarder asks it whether a replayed call's credential is
// one the agent's API takes (routerAuthorizes). It does nothing else.
func (a *Agent) ReplayCallerAuth(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusNoContent)
}
