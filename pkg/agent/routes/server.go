// Package routes defines the routes for the agent service.
package routes

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	syncmgr "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.keploy.io/server/v3/pkg/neterr"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/utils"
	"go.keploy.io/server/v3/utils/plaintcp"
	"go.uber.org/zap"
)

// bindRetryBudget bounds how long StartAgentServer keeps retrying a transient
// "address already in use" before giving up. In docker mode the agent publishes
// its HTTP port to the host; when keploy sessions run back-to-back (e.g. a CI
// driver that records then replays then replays-with-mappings, each a fresh
// keploy process), the previous session's agent — or, more precisely, its
// docker userland-proxy holding the published host port — can still own the
// port for a short window while it tears down. That owner WILL release the
// port, so a transient bind failure must not be fatal: hard-failing here leaves
// the agent's readiness file unwritten and the container healthcheck fails for
// its full ceiling (~300s) before the run aborts. The budget is kept well under
// that ceiling (see pkg/platform/docker) so the retry always has room to land.
// A variable for tests.
var bindRetryBudget = 90 * time.Second

// bindRetryInterval is the delay between bind attempts. A departing agent's port
// frees within a second or two, so a sub-second cadence recovers quickly without
// busy-spinning. A variable for tests.
var bindRetryInterval = 500 * time.Millisecond

// shutdownTimeout bounds how long srv.Shutdown waits for active handlers to
// return on agent shutdown.
// A variable for tests.
var shutdownTimeout = 10 * time.Second

// frameStreamDrainMargin reserves time at the end of shutdownTimeout for open,
// unheld recording frame streams (HandleIncoming, HandleOutgoing,
// HandleMappings) whose producer has not closed its channel to drain buffered
// frames, write their end markers, flush, and return before reqCtx is
// cancelled and Shutdown times out. Clamped to at most shutdownTimeout/2.
// Kept at 1s by default so it comfortably exceeds net/http.Server.Shutdown's
// poll backoff (up to 500ms + jitter) after handlers exit.
// A variable for tests.
var frameStreamDrainMargin = 1 * time.Second

type serverLifecycleKey struct{}

// serverLifecycle links StartAgentServer's shutdown phases to active handlers
// via srv.BaseContext without global state shared across servers:
//   - stopping closes immediately when shutdown begins so long-lived control
//     and telemetry streams carrying no captured recording data (names/ask,
//     containers/settle, record/stopping, pcap/*) exit right away;
//   - frameStreams tracks open recording frame streams (HandleIncoming,
//     HandleOutgoing, HandleMappings);
//   - frameEnding closes unconditionally before reqCtx is cancelled: once open
//     unheld frame streams have finished on their producer's end or reached
//     shutdownTimeout - frameStreamDrainMargin, instructing any remaining or
//     late-attaching frame stream to drain buffered frames, emit its end
//     marker, flush, and return.
type serverLifecycle struct {
	stopping     chan struct{}
	frameEnding  chan struct{}
	frameStreams *streamClients
}

func lifecycleFromContext(ctx context.Context) *serverLifecycle {
	lc, _ := ctx.Value(serverLifecycleKey{}).(*serverLifecycle)
	return lc
}

// nonCaptureContext derives a context cancelled when either ctx ends (client
// disconnect) or StartAgentServer begins shutting down. Use only on long-lived
// handlers that carry no captured recording data (names/ask, containers/settle,
// record/stopping, pcap/traffic, pcap/keylog); frame streams must keep
// streaming during teardown and end via serverFrameEnding instead.
func nonCaptureContext(ctx context.Context) (context.Context, context.CancelFunc) {
	lc := lifecycleFromContext(ctx)
	if lc == nil {
		return ctx, func() {}
	}
	select {
	case <-lc.stopping:
		derived, cancel := context.WithCancel(ctx)
		cancel()
		return derived, func() {}
	default:
	}
	derived, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-lc.stopping:
			cancel()
		case <-derived.Done():
		}
	}()
	return derived, func() {
		cancel()
		<-done
	}
}

// serverStopping returns the channel that closes as soon as StartAgentServer
// begins shutting down (Phase 1). Nil outside StartAgentServer.
func serverStopping(ctx context.Context) <-chan struct{} {
	lc := lifecycleFromContext(ctx)
	if lc == nil {
		return nil
	}
	return lc.stopping
}

// isServerStopping reports whether StartAgentServer has begun shutting down
// for ctx. Unlike checking r.Context().Err() == nil, this stays true even
// after Phase 3 cancels BaseContext while the client TCP connection is still
// open, so post-wait handlers (HandleStopNotice, HandleSettleContainers) never
// race into returning an implicit 200 OK and streaming handlers
// (HandleNetworkNamesAsk, HandlePcapStream, HandleKeylogStream) reject late
// requests at entry with 503.
func isServerStopping(ctx context.Context) bool {
	stopping := serverStopping(ctx)
	if stopping == nil {
		return false
	}
	select {
	case <-stopping:
		return true
	default:
		return false
	}
}

// attachFrameStream registers an open unheld recording frame stream
// (HandleIncoming, HandleOutgoing, HandleMappings) with its StartAgentServer
// so shutdown lets it stay open until its producer closes its channel (bounded
// by shutdownTimeout - frameStreamDrainMargin) and otherwise finishes it
// through its drain+end-marker path instead of cutting r.Context() immediately.
//
// Managed-drain clients (DrainsAfterStopHeader / DrainsOnAgentStopHeader) are
// held for by HoldStop when the agent has captured data to hand over; if
// StartAgentServer is shutting down while one is still open, the stop is
// unannounced (e.g. docker compose recreating an idle agent before the app
// ran) or forced, so the stream must exit in Phase 1 without pinning Phase 2
// or fabricating a StreamEnd marker.
func attachFrameStream(r *http.Request) func() {
	if isManagedDrainClient(r) {
		return func() {}
	}
	lc := lifecycleFromContext(r.Context())
	if lc == nil {
		return func() {}
	}
	return lc.frameStreams.attach()
}

// frameShutdownChannels returns the StartAgentServer shutdown signals for a
// recording frame stream:
//   - abort closes in Phase 1 for managed-drain streams so they exit promptly
//     WITHOUT writing a StreamEnd marker (allowing the CLI's resumeStream loop
//     to reconnect to a recreated compose agent);
//   - drainEnd closes in Phase 2 (at shutdownTimeout - frameStreamDrainMargin)
//     for unheld streams so they drain buffered frames, write their StreamEnd
//     marker, flush, and return.
func frameShutdownChannels(r *http.Request) (abort, drainEnd <-chan struct{}) {
	if isManagedDrainClient(r) {
		return serverStopping(r.Context()), nil
	}
	return nil, serverFrameEnding(r.Context())
}

// serverFrameEnding returns the channel that closes before reqCtx is cancelled
// (at shutdownTimeout - frameStreamDrainMargin if an open frame stream's
// producer has not ended it) so open frame streams drain their channels, write
// their end markers, and return. Nil outside StartAgentServer.
func serverFrameEnding(ctx context.Context) <-chan struct{} {
	lc := lifecycleFromContext(ctx)
	if lc == nil {
		return nil
	}
	return lc.frameEnding
}

// StartAgentServer binds the agent's control-plane HTTP server. Its routes are
// guarded by a bearer token (see Authenticate); what it serves —
// /agent/pcap/keylog streams live TLS session keys, /agent/stop and
// /agent/storemocks mutate a running session — is why the bind address is kept
// as narrow as each mode allows on top of that.
//
// In native mode the agent and CLI share a network namespace, so loopback is
// both sufficient and necessary: binding 0.0.0.0 would expose the port to
// every host interface, and loopback already reaches every legitimate caller.
// In docker mode the CLI runs on the host and reaches the
// agent through its published port, so the server must stay reachable on the
// container's non-loopback interface for the docker proxy to forward into —
// exposure to the host network is instead closed off at the publish step
// (see GenerateKeployAgentService, which now publishes only to the host's
// loopback).
func StartAgentServer(ctx context.Context, logger *zap.Logger, port int, isDocker bool, router http.Handler) {
	addr := agentBindAddr(port, isDocker)
	logger.Info("Starting Agent's HTTP server", serverStartFields(addr)...)

	// Snapshot package-level shutdown knobs synchronously before spawning the
	// shutdown goroutine so tests overriding them cannot race with a
	// shutting-down server from an earlier test.
	timeout := shutdownTimeout
	margin := frameStreamDrainMargin
	if margin > timeout/2 {
		margin = timeout / 2
	}
	if margin < 0 {
		margin = 0
	}
	frameWait := timeout - margin

	// reqCtx is the BaseContext for every request served by this HTTP server.
	// Go's (*http.Server).Shutdown stops accepting new connections and waits for
	// active handlers to return, but does NOT cancel active request contexts on
	// its own.
	//
	// Shutdown runs in three phases so long-lived control/telemetry streams
	// cannot pin Shutdown for its full 10s deadline while open unheld recording
	// frame streams end on their producer's end or at the deadline:
	//   1. Close lc.stopping immediately: non-capture long-polls (names/ask,
	//      containers/settle, record/stopping, pcap/*) exit at once.
	//   2. Once srv.Shutdown has closed the listener, open unheld recording
	//      frame streams (HandleIncoming, HandleOutgoing, HandleMappings) stay
	//      alive until their producer ends them, bounded by
	//      shutdownTimeout - frameStreamDrainMargin. At that bound (or once
	//      active streams have finished), close lc.frameEnding unconditionally
	//      and wait for any still-open or late-attaching frame stream to drain
	//      its channel, write its end marker, flush, and exit before reqCtx is
	//      cancelled.
	//   3. Cancel reqCtx so any remaining non-frame long-poll handlers exit
	//      cleanly, wait for srv.Shutdown(timeout), and force-close via
	//      srv.Close if a handler still exceeds timeout.
	reqCtx, cancelReqs := context.WithCancel(context.Background())
	defer cancelReqs()

	lc := &serverLifecycle{
		stopping:     make(chan struct{}),
		frameEnding:  make(chan struct{}),
		frameStreams: newStreamClients(),
	}
	baseCtx := context.WithValue(reqCtx, serverLifecycleKey{}, lc)

	srv := newAgentHTTPServer(router)
	srv.BaseContext = func(net.Listener) context.Context { return baseCtx }
	listenersClosed := make(chan struct{})
	var closeListenersOnce sync.Once
	srv.RegisterOnShutdown(func() {
		closeListenersOnce.Do(func() { close(listenersClosed) })
	})

	// Derive a context tied to both the parent context and the lifetime of this function,
	// so the shutdown goroutine will always terminate when the server stops or fails to start.
	srvCtx, srvCancel := context.WithCancel(ctx)
	shutdownDone := make(chan struct{})
	defer func() {
		srvCancel()
		<-shutdownDone
	}()

	// Shut down the HTTP server when context is cancelled.
	go func() {
		defer close(shutdownDone)
		<-srvCtx.Done()
		logger.Info("Shutting down agent HTTP server")
		// The agent is stopping: what it left uncaptured since its last
		// recording ended, if one has, is said now, once (syncMock
		// SayNotCaptured). A sidecar's proxyless agent stops without the
		// proxy's teardown, which says it too.
		syncmgr.Get().SayNotCaptured()

		// Phase 1: exit non-capture control/telemetry long-polls immediately.
		close(lc.stopping)

		shutdownCtx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()

		shutdownErrCh := make(chan error, 1)
		go func() {
			shutdownErrCh <- srv.Shutdown(shutdownCtx)
		}()

		// Wait until srv.Shutdown has closed the listener so no new stream can
		// be accepted after we inspect active frame streams.
		select {
		case <-listenersClosed:
		case <-shutdownCtx.Done():
		}

		// Phase 2: let open, unheld recording frame streams run until their
		// producer closes their channel, bounded by
		// shutdownTimeout - frameStreamDrainMargin, then unconditionally close
		// lc.frameEnding so any still-open or late-attaching frame stream
		// drains its channel, writes its end marker, flushes, and exits before
		// reqCtx is cancelled.
		if gone, active := lc.frameStreams.activeDone(); active {
			waitTimer := time.NewTimer(frameWait)
			select {
			case <-gone:
				waitTimer.Stop()
			case <-waitTimer.C:
			case <-shutdownCtx.Done():
				waitTimer.Stop()
			}
		}
		close(lc.frameEnding)
		if gone, active := lc.frameStreams.activeDone(); active {
			select {
			case <-gone:
			case <-shutdownCtx.Done():
			}
		}

		// Phase 3: cancel remaining request contexts (e.g. non-frame streams
		// not using nonCaptureContext) while srv.Shutdown still lets handlers
		// like POST /agent/stop finish flushing their replies.
		cancelReqs()

		if err := <-shutdownErrCh; err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("HTTP server shutdown did not complete; check for long-running handlers or increase shutdown timeout", zap.Error(err))
			_ = srv.Close()
		}
	}()

	// Bind explicitly (with bounded retry on a transiently-held port) so a
	// previous session's not-yet-released host port doesn't permanently fail
	// this agent's startup; then serve on the acquired listener.
	listener, err := listenWithRetry(srvCtx, logger, addr, bindRetryBudget, bindRetryInterval)
	if err != nil {
		logger.Error("failed to start HTTP server; verify port availability and network configuration", zap.String("addr", addr), zap.Error(err))
		// The agent's start has failed: it lives on without its server, and
		// the CLI that waits for it fails the start with this at once. Not
		// for a port still held when the retries' budget ran out: that is no
		// failure a fresh start (which the CLI's retry is, on ports of its
		// own) would meet again, and the start, taking no step while it
		// waits for the port, is given up on as stalled, which retries.
		if srvCtx.Err() == nil && !neterr.IsAddrInUse(err) {
			utils.FailBoot(fmt.Errorf("failed to start the agent's HTTP server on %s: %w", addr, err))
		}
		return
	}
	// The agent's start is over: its health check answers from here
	// (utils.BootProgress.Ready).
	utils.MarkBootReady()

	if err := srv.Serve(listener); err != nil && err != http.ErrServerClosed {
		logger.Error("failed to start HTTP server; verify port availability and network configuration", zap.String("addr", addr), zap.Error(err))
		return
	}
	logger.Info("HTTP server stopped")
}

// serverStartFields are the fields of the line the agent's HTTP server logs as
// it starts: its address and, under the proven switch, the name this agent
// process gives itself in every answer (processInstance,
// models.AgentInstanceHeader) and its pid. A verdict that says keploy's agent
// was started again under the running application names the process before
// and the one after by that name ("agent process X, then Y",
// models.CaptureLossAgentStartedAgain); this line, once per start in the
// agent's log, says which start each was, so a user can find both starts in
// the log and match each one's time to a restart of the agent or of its
// container. The pid is the one in the agent's own PID namespace: under
// docker that is not the host's pid a kernel log line names. With the switch
// off the line is as it was: no answer names the process then.
func serverStartFields(addr string) []zap.Field {
	fields := []zap.Field{zap.String("addr", addr)}
	if provenswitch.On() {
		fields = append(fields, zap.String("agent process", processInstance), zap.Int("pid", os.Getpid()))
	}
	return fields
}

// newAgentHTTPServer builds the control-plane HTTP server around router.
func newAgentHTTPServer(router http.Handler) *http.Server {
	return &http.Server{
		Handler: router,
		// A connection that is opened and then never finishes its request
		// line, or that completes a request and then goes quiet, would
		// otherwise hold a goroutine indefinitely - on a port any local
		// process can reach. These two cover both, and neither touches a
		// request already in flight.
		//
		// Deliberately no ReadTimeout or WriteTimeout: /agent/pcap/keylog and
		// /agent/pcap/traffic are long-lived streams that either would cut.
		// IdleTimeout applies only BETWEEN requests on a keep-alive
		// connection, so it leaves those streams alone; a client that finds a
		// reused connection closed simply dials again.
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       5 * time.Minute,
		// The net/http default, pinned rather than changed, so the bound on
		// header memory is stated here rather than inherited silently.
		MaxHeaderBytes: 1 << 20,
	}
}

// agentBindAddr picks the agent control-plane server's bind address. Native
// mode binds loopback-only to narrow who can route to endpoints like
// /agent/pcap/keylog, which streams live TLS session keys; the bearer token
// enforced in Authenticate is what actually guards them, since loopback is not
// a privilege boundary between local users. Docker mode
// must still bind every interface inside the container so the docker proxy
// can forward the published port in; that publish is restricted to the
// host's own loopback in GenerateKeployAgentService instead.
func agentBindAddr(port int, isDocker bool) string {
	if isDocker {
		return fmt.Sprintf(":%d", port)
	}
	return fmt.Sprintf("127.0.0.1:%d", port)
}

// listenWithRetry binds a TCP listener on addr, retrying only the transient
// "address already in use" case until the port frees or budget elapses. Every
// other listen error (and a cancelled context) is returned immediately — the
// retry is strictly for a port a departing owner is still releasing, never a
// mask for a genuine misconfiguration.
func listenWithRetry(ctx context.Context, logger *zap.Logger, addr string, budget, interval time.Duration) (net.Listener, error) {
	deadline := time.Now().Add(budget)
	for {
		// Plain TCP, never Go's default MPTCP: in docker the agent listens on
		// every interface of its container.
		ln, err := plaintcp.Listen(context.Background(), "tcp", addr)
		if err == nil {
			return ln, nil
		}
		// Only "address already in use" is transient here; anything else is a
		// real failure the operator must see now.
		if !neterr.IsAddrInUse(err) || !time.Now().Before(deadline) {
			return nil, err
		}
		logger.Warn("agent HTTP port is transiently in use (a previous session's agent is likely still releasing it); retrying bind",
			zap.String("addr", addr),
			zap.Duration("retry_in", interval),
			zap.Error(err))
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(interval):
		}
	}
}
