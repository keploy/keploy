// Package routes defines the routes for the agent service.
package routes

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	syncmgr "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.keploy.io/server/v3/pkg/neterr"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/utils"
	"go.keploy.io/server/v3/utils/bindaddr"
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
// return when no unheld recording frame stream is making drain progress. When
// an unheld frame stream actively writes bytes after lc.frameEnding closes,
// shutdown may extend up to shutdownTimeout + frameStreamDrainMaxCap +
// shutdownPollGrace (~25.75s with defaults).
// A variable for tests.
var shutdownTimeout = 10 * time.Second

// frameStreamDrainMargin reserves time at the end of shutdownTimeout for open,
// unheld recording frame streams (HandleIncoming, HandleOutgoing,
// HandleMappings) whose producer has not closed its channel to drain buffered
// frames, write their end markers, flush, and return before reqCtx is
// cancelled and Shutdown times out. Clamped to at most shutdownTimeout/2.
// A variable for tests.
var frameStreamDrainMargin = 1 * time.Second

// frameStreamProducerQuiet bounds how long Phase 2 waits for open unheld
// recording frame streams to go quiet once the caller signals that capture
// producers have torn down (WithProducersDone) before closing lc.frameEnding.
// Any bytes written or acknowledged during the window extend it up to
// shutdownTimeout - frameStreamDrainMargin, so an actively draining stream
// continues unimpeded while an idle stream emits its end marker and exits
// promptly instead of waiting out the full pre-drain deadline.
// A variable for tests.
var frameStreamProducerQuiet = 250 * time.Millisecond

// frameStreamDrainMaxCap bounds how long Phase 2 may extend past
// shutdownTimeout while an open unheld recording frame stream is actively
// making forward progress draining its queued backlog after lc.frameEnding
// closes. A stalled stream (no frames written during a frameStreamDrainMargin
// window) still times out at shutdownTimeout without using this extension.
// A variable for tests.
var frameStreamDrainMaxCap = 15 * time.Second

// shutdownPollGrace ensures net/http.Server.Shutdown receives at least one
// full max-backoff poll interval (500ms + jitter) after open frame streams
// have finished draining cleanly, preventing a false timeout and srv.Close()
// right after handlers have already returned.
// A variable for tests.
var shutdownPollGrace = 750 * time.Millisecond

// ServerShutdownBound returns the upper bound on how long StartAgentServer may
// spend shutting down and draining active unheld recording frame streams once
// its context is cancelled:
//
//	shutdownTimeout + max(frameStreamDrainMaxCap, clampedMargin) + shutdownPollGrace
//
// With the default knobs this is 25.75s, leaving headroom below Kubernetes's
// default 30s terminationGracePeriodSeconds. Callers joining the goroutine
// that runs StartAgentServer use this bound so normal frame-stream drains
// finish cleanly while a wedged server or startup hook cannot block exit past
// the pod's termination grace period.
func ServerShutdownBound() time.Duration {
	timeout := shutdownTimeout
	if timeout < 0 {
		timeout = 0
	}
	margin := frameStreamDrainMargin
	if margin > timeout/2 {
		margin = timeout / 2
	}
	if margin < 0 {
		margin = 0
	}
	drainMaxCap := frameStreamDrainMaxCap
	if drainMaxCap < 0 {
		drainMaxCap = 0
	}
	pollGrace := shutdownPollGrace
	if pollGrace < 0 {
		pollGrace = 0
	}
	ext := drainMaxCap
	if margin > ext {
		ext = margin
	}
	return timeout + ext + pollGrace
}

// Optional test hooks invoked during StartAgentServer shutdown so tests can
// deterministically exercise listener-close delay, stream exit right after
// lc.frameEnding closes, and TCP ACK progress sampling.
var (
	beforeListenersClosed  func()
	afterFrameEndingClosed func()
	tcpBytesAckedFn        = tcpBytesAcked
)

type (
	serverLifecycleKey struct{}
	frameConnKey       struct{}
	producersDoneKey   struct{}
)

// WithProducersDone returns a child context carrying a channel that closes once
// the agent's capture producers (hooks and proxy) have finished tearing down.
// When StartAgentServer shuts down with open unheld recording frame streams and
// this channel closes, Phase 2 waits only for a short quiet window
// (frameStreamProducerQuiet) instead of waiting until
// shutdownTimeout - frameStreamDrainMargin before closing lc.frameEnding.
func WithProducersDone(ctx context.Context, done <-chan struct{}) context.Context {
	if done == nil {
		return ctx
	}
	return context.WithValue(ctx, producersDoneKey{}, done)
}

func producersDoneFromContext(ctx context.Context) <-chan struct{} {
	ch, _ := ctx.Value(producersDoneKey{}).(<-chan struct{})
	return ch
}

// serverConnTracker tracks HTTP server connections via srv.ConnState so
// StartAgentServer can:
//  1. Close never-used StateNew connections promptly when shutdown begins
//     (Go's net/http.Server.Shutdown otherwise keeps StateNew connections open
//     for 5-6 seconds, delaying exit when client dial pools leave spare
//     connections); and
//  2. Detect exact quiescence (srv.Serve returned and every accepted connection
//     reached StateClosed or StateHijacked) without waiting up to 500ms on
//     net/http.Server.Shutdown's exponential poll backoff.
type serverConnTracker struct {
	mu              sync.Mutex
	stopping        bool
	serveDone       bool
	quiescentClosed bool
	newConns        map[net.Conn]struct{}
	openConns       map[net.Conn]struct{}
	quiescent       chan struct{}
}

func newServerConnTracker() *serverConnTracker {
	return &serverConnTracker{
		newConns:  make(map[net.Conn]struct{}),
		openConns: make(map[net.Conn]struct{}),
		quiescent: make(chan struct{}),
	}
}

func (t *serverConnTracker) onState(c net.Conn, state http.ConnState) {
	var closeNow bool
	t.mu.Lock()
	switch state {
	case http.StateNew:
		t.openConns[c] = struct{}{}
		if t.stopping {
			closeNow = true
		} else {
			t.newConns[c] = struct{}{}
		}
	case http.StateClosed, http.StateHijacked:
		delete(t.newConns, c)
		delete(t.openConns, c)
		t.maybeCloseQuiescentLocked()
	default:
		delete(t.newConns, c)
	}
	t.mu.Unlock()
	if closeNow {
		_ = c.Close()
	}
}

func (t *serverConnTracker) closeNew() {
	t.mu.Lock()
	t.stopping = true
	toClose := make([]net.Conn, 0, len(t.newConns))
	for c := range t.newConns {
		toClose = append(toClose, c)
	}
	clear(t.newConns)
	t.mu.Unlock()
	for _, c := range toClose {
		_ = c.Close()
	}
}

func (t *serverConnTracker) markServeDone() {
	t.mu.Lock()
	t.serveDone = true
	t.maybeCloseQuiescentLocked()
	t.mu.Unlock()
}

func (t *serverConnTracker) maybeCloseQuiescentLocked() {
	if t.serveDone && len(t.openConns) == 0 && !t.quiescentClosed {
		t.quiescentClosed = true
		close(t.quiescent)
	}
}

// waitQuietAfterProducersDone waits until open unheld frame streams have been
// quiet (neither writing bytes nor receiving peer TCP ACKs) for quiet, or until
// all active frame streams exit (gone) or frameEndAt is reached.
func waitQuietAfterProducersDone(lc *serverLifecycle, gone <-chan struct{}, quiet time.Duration, frameEndAt time.Time) {
	if quiet <= 0 || !time.Now().Before(frameEndAt) {
		return
	}
	select {
	case <-gone:
		return
	default:
	}

	lastProgress := lc.frameProgress.Load()
	lc.frameConns.advance()
	quietUntil := time.Now().Add(quiet)
	if quietUntil.After(frameEndAt) {
		quietUntil = frameEndAt
	}

	poll := quiet / 5
	if poll > 25*time.Millisecond {
		poll = 25 * time.Millisecond
	}
	if poll < time.Millisecond {
		poll = time.Millisecond
	}

	ticker := time.NewTicker(poll)
	defer ticker.Stop()

	for {
		select {
		case <-gone:
			return
		case now := <-ticker.C:
			cur := lc.frameProgress.Load()
			ackedDelta := lc.frameConns.advance()
			if cur != lastProgress || ackedDelta > 0 {
				lastProgress = cur
				quietUntil = now.Add(quiet)
				if quietUntil.After(frameEndAt) {
					quietUntil = frameEndAt
				}
			}
			if !now.Before(quietUntil) || !now.Before(frameEndAt) {
				return
			}
		}
	}
}

// frameConnTracker tracks the active TCP connections backing unheld recording
// frame streams so Phase 2 can detect peer ACK progress (TCP_INFO.Bytes_acked
// on Linux) even when a blocked Write is asleep waiting for the kernel's
// send-buffer wake threshold.
type frameConnTracker struct {
	mu      sync.Mutex
	conns   map[net.Conn]uint64
	ackedFn func(net.Conn) (uint64, bool)
}

func newFrameConnTracker() *frameConnTracker {
	return &frameConnTracker{
		conns:   make(map[net.Conn]uint64),
		ackedFn: tcpBytesAckedFn,
	}
}

func (t *frameConnTracker) track(c net.Conn) func() {
	if t == nil || c == nil {
		return func() {}
	}
	ackedFn := t.ackedFn
	if ackedFn == nil {
		ackedFn = tcpBytesAcked
	}
	acked, _ := ackedFn(c)
	t.mu.Lock()
	if t.conns == nil {
		t.conns = make(map[net.Conn]uint64)
	}
	t.conns[c] = acked
	t.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			t.mu.Lock()
			delete(t.conns, c)
			t.mu.Unlock()
		})
	}
}

// advance samples each tracked connection's peer-acknowledged byte count and
// returns the cumulative positive increase since the previous sample.
func (t *frameConnTracker) advance() uint64 {
	if t == nil {
		return 0
	}
	ackedFn := t.ackedFn
	if ackedFn == nil {
		ackedFn = tcpBytesAcked
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	var delta uint64
	for c, prev := range t.conns {
		if cur, ok := ackedFn(c); ok && cur > prev {
			delta += cur - prev
			t.conns[c] = cur
		}
	}
	return delta
}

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
//     marker, flush, and return;
//   - frameProgress counts bytes written by unheld recording frame streams in
//     bounded chunks so Phase 2 can distinguish an actively draining backlog
//     from a stalled client;
//   - frameConns tracks the underlying TCP connections of unheld frame streams
//     so Phase 2 also observes peer ACK progress while a write sleeps in the
//     kernel send buffer.
type serverLifecycle struct {
	stopping      chan struct{}
	frameEnding   chan struct{}
	frameStreams  *streamClients
	frameProgress atomic.Uint64
	frameConns    *frameConnTracker
}

func frameConnFromContext(ctx context.Context) net.Conn {
	c, _ := ctx.Value(frameConnKey{}).(net.Conn)
	return c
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

// frameProgressWriteChunk bounds each inner Write so a single large frame
// (such as a multi-megabyte JSON mapping or gob mock exceeding socket buffers)
// advances lc.frameProgress incrementally as bytes enter the socket rather
// than only after the entire frame finishes.
const frameProgressWriteChunk = 32 << 10

type frameProgressWriter struct {
	http.ResponseWriter
	flusher       http.Flusher
	lc            *serverLifecycle
	headerChecked atomic.Bool
}

func (w *frameProgressWriter) Write(p []byte) (int, error) {
	rw := w.ResponseWriter
	if w.headerChecked.CompareAndSwap(false, true) {
		if rw.Header().Get("Content-Type") == "" {
			rw.Header().Set("Content-Type", "application/octet-stream")
		}
		if rw.Header().Get("X-Content-Type-Options") == "" {
			rw.Header().Set("X-Content-Type-Options", "nosniff")
		}
	}
	if len(p) == 0 {
		return rw.Write(p)
	}
	var written int
	for len(p) > 0 {
		chunk := p
		if len(chunk) > frameProgressWriteChunk {
			chunk = chunk[:frameProgressWriteChunk]
		}
		n, err := rw.Write(chunk)
		if n > 0 {
			written += n
			w.lc.frameProgress.Add(uint64(n))
		}
		if err != nil {
			return written, err
		}
		if n < len(chunk) {
			return written, io.ErrShortWrite
		}
		p = p[n:]
	}
	return written, nil
}

func (w *frameProgressWriter) Flush() {
	if w.flusher != nil {
		w.flusher.Flush()
	}
}

func (w *frameProgressWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// trackFrameProgress wraps w so every successful chunked byte write by an
// unheld recording frame stream advances lc.frameProgress, and registers the
// stream's underlying TCP connection with lc.frameConns so Phase 2 also sees
// peer ACK progress while a blocked write sleeps in the kernel send buffer.
// Callers should invoke trackFrameProgress only after request-decode and setup
// error paths succeed, and defer the returned untrack func.
func trackFrameProgress(w http.ResponseWriter, r *http.Request) (http.ResponseWriter, func()) {
	if isManagedDrainClient(r) {
		return w, func() {}
	}
	lc := lifecycleFromContext(r.Context())
	if lc == nil {
		return w, func() {}
	}
	untrackConn := lc.frameConns.track(frameConnFromContext(r.Context()))
	f, _ := w.(http.Flusher)
	return &frameProgressWriter{
		ResponseWriter: w,
		flusher:        f,
		lc:             lc,
	}, untrackConn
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
	addrs := agentBindAddrs(isDocker, bindaddr.HostNetworkEnabled(), bindaddr.PodIPFromEnv())
	addr := formatBindAddrs(addrs, port)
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
	drainMaxCap := frameStreamDrainMaxCap
	if drainMaxCap < 0 {
		drainMaxCap = 0
	}
	pollGrace := shutdownPollGrace
	if pollGrace < 0 {
		pollGrace = 0
	}
	producerQuiet := frameStreamProducerQuiet
	if producerQuiet < 0 {
		producerQuiet = 0
	}
	producersDone := producersDoneFromContext(ctx)
	onBeforeListenersClosed := beforeListenersClosed
	onAfterFrameEndingClosed := afterFrameEndingClosed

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
	//      shutdownDeadline - frameStreamDrainMargin. At that bound (or once
	//      active streams have finished), close lc.frameEnding unconditionally
	//      and wait for any still-open or late-attaching frame stream to drain
	//      its channel, write its end marker, flush, and exit before reqCtx is
	//      cancelled. While bytes continue to be written, Phase 2 extends in
	//      frameStreamDrainMargin windows up to frameStreamDrainMaxCap; a
	//      stalled stream still stops at shutdownTimeout.
	//   3. Cancel reqCtx so any remaining non-frame long-poll handlers exit
	//      cleanly, wait for srv.Shutdown (giving at least shutdownPollGrace
	//      when active frame streams drained cleanly so net/http's 500ms+jitter
	//      poll backoff does not falsely time out), and force-close via
	//      srv.Close if shutdown still exceeds its deadline.
	reqCtx, cancelReqs := context.WithCancel(context.Background())
	defer cancelReqs()

	lc := &serverLifecycle{
		stopping:     make(chan struct{}),
		frameEnding:  make(chan struct{}),
		frameStreams: newStreamClients(),
		frameConns:   newFrameConnTracker(),
	}
	baseCtx := context.WithValue(reqCtx, serverLifecycleKey{}, lc)

	srv := newAgentHTTPServer(router)
	srv.BaseContext = func(net.Listener) context.Context { return baseCtx }
	srv.ConnContext = func(ctx context.Context, c net.Conn) context.Context {
		return context.WithValue(ctx, frameConnKey{}, c)
	}
	conns := newServerConnTracker()
	prevConnState := srv.ConnState
	srv.ConnState = func(c net.Conn, state http.ConnState) {
		conns.onState(c, state)
		if prevConnState != nil {
			prevConnState(c, state)
		}
	}
	listenersClosed := make(chan struct{})
	var closeListenersOnce sync.Once
	srv.RegisterOnShutdown(func() {
		if onBeforeListenersClosed != nil {
			onBeforeListenersClosed()
		}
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

		// Phase 1: exit non-capture control/telemetry long-polls immediately
		// and close never-used StateNew connections so net/http.Server.Shutdown
		// does not wait 5-6s on spare dial-pool connections.
		close(lc.stopping)
		conns.closeNew()

		shutdownDeadline := time.Now().Add(timeout)
		frameEndAt := shutdownDeadline.Add(-margin)

		shutdownCtx, cancelShutdown := context.WithCancel(context.Background())
		defer cancelShutdown()

		shutdownErrCh := make(chan error, 1)
		go func() {
			shutdownErrCh <- srv.Shutdown(shutdownCtx)
		}()

		// Wait until srv.Shutdown has closed the listener so no new stream can
		// be accepted after we inspect active frame streams.
		if wait := time.Until(shutdownDeadline); wait > 0 {
			listenerTimer := time.NewTimer(wait)
			select {
			case <-listenersClosed:
				listenerTimer.Stop()
			case <-listenerTimer.C:
			}
		}

		// Phase 2: let open, unheld recording frame streams run until their
		// producer closes their channel, bounded by shutdownDeadline - margin,
		// then unconditionally close lc.frameEnding so any still-open or
		// late-attaching frame stream drains its channel, writes its end
		// marker, flushes, and exits before reqCtx is cancelled.
		hadActiveFrameStreams := false
		frameStreamsDrainedCleanly := false
		if gone, active := lc.frameStreams.activeDone(); active {
			hadActiveFrameStreams = true
			if wait := time.Until(frameEndAt); wait > 0 {
				waitTimer := time.NewTimer(wait)
				select {
				case <-gone:
					waitTimer.Stop()
				case <-waitTimer.C:
				case <-producersDone:
					waitTimer.Stop()
					waitQuietAfterProducersDone(lc, gone, producerQuiet, frameEndAt)
				}
			}
		}
		lastProgress := lc.frameProgress.Load()
		lc.frameConns.advance()
		close(lc.frameEnding)
		if onAfterFrameEndingClosed != nil {
			onAfterFrameEndingClosed()
		}
		if gone, active := lc.frameStreams.activeDone(); active {
			// Wait for active frame streams to drain their queued backlog and
			// emit their end marker. If lc.frameEnding closed late (for example
			// after a delayed listener close or scheduling pause), still grant
			// a full margin window so active streams can write their end marker
			// before reqCtx is cancelled. A stalled stream (no bytes written or
			// acknowledged during the margin window) stops after that window; a
			// stream actively delivering queued frames extends in margin-sized
			// progress windows up to drainMaxCap so a large backlog or single
			// large frame is not cut mid-frame.
			hardCap := shutdownDeadline.Add(drainMaxCap)
			waitUntil := shutdownDeadline
			if full := time.Now().Add(margin); full.After(waitUntil) {
				waitUntil = full
			}
			drained := false
			for {
				if wait := time.Until(waitUntil); wait > 0 {
					drainTimer := time.NewTimer(wait)
					select {
					case <-gone:
						drainTimer.Stop()
						drained = true
					case <-drainTimer.C:
					}
				}
				if !drained {
					select {
					case <-gone:
						drained = true
					default:
					}
				}
				if drained {
					break
				}
				cur := lc.frameProgress.Load()
				ackedDelta := lc.frameConns.advance()
				if (cur == lastProgress && ackedDelta == 0) || margin <= 0 || !time.Now().Before(hardCap) {
					break
				}
				lastProgress = cur
				next := time.Now().Add(margin)
				if next.After(hardCap) {
					next = hardCap
				}
				waitUntil = next
			}
			frameStreamsDrainedCleanly = drained
		} else if hadActiveFrameStreams {
			frameStreamsDrainedCleanly = true
		}

		// Phase 3: cancel remaining request contexts (e.g. non-frame streams
		// not using nonCaptureContext) while srv.Shutdown still lets handlers
		// like POST /agent/stop finish flushing their replies.
		cancelReqs()

		// Wait for srv.Shutdown to finish. When active frame streams drained
		// cleanly, give net/http.Server.Shutdown at least pollGrace (exceeding
		// its 500ms + jitter poll backoff) so it observes the now-idle
		// connections instead of falsely timing out and calling srv.Close().
		settleDeadline := shutdownDeadline
		if frameStreamsDrainedCleanly {
			if minSettle := time.Now().Add(pollGrace); minSettle.After(settleDeadline) {
				settleDeadline = minSettle
			}
		}
		var err error
		timedOut := false
		if wait := time.Until(settleDeadline); wait > 0 {
			settleTimer := time.NewTimer(wait)
			select {
			case err = <-shutdownErrCh:
				settleTimer.Stop()
			case <-conns.quiescent:
				settleTimer.Stop()
				cancelShutdown()
				err = <-shutdownErrCh
				if errors.Is(err, context.Canceled) {
					err = nil
				}
			case <-settleTimer.C:
				timedOut = true
				cancelShutdown()
				err = <-shutdownErrCh
			}
		} else {
			select {
			case err = <-shutdownErrCh:
			case <-conns.quiescent:
				cancelShutdown()
				err = <-shutdownErrCh
				if errors.Is(err, context.Canceled) {
					err = nil
				}
			default:
				timedOut = true
				cancelShutdown()
				err = <-shutdownErrCh
			}
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			logErr := err
			if timedOut && errors.Is(err, context.Canceled) {
				logErr = context.DeadlineExceeded
			}
			logger.Error("HTTP server shutdown did not complete; check for long-running handlers or increase shutdown timeout", zap.Error(logErr))
			_ = srv.Close()
		}
	}()

	// Bind explicitly (with bounded retry on a transiently-held port) so a
	// previous session's not-yet-released host port doesn't permanently fail
	// this agent's startup; then serve on the acquired listener.
	listener, err := listenWithRetryAddrs(srvCtx, logger, addrs, port, bindRetryBudget, bindRetryInterval)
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
		conns.markServeDone()
		logger.Error("failed to start HTTP server; verify port availability and network configuration", zap.String("addr", addr), zap.Error(err))
		return
	}
	conns.markServeDone()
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

type netInterface struct {
	flags net.Flags
	addrs []net.Addr
}

// listInterfaces enumerates host network interfaces and their addresses; tests
// override it to exercise UP/DOWN, link-local, and unbindable address handling.
var listInterfaces = defaultListInterfaces

func defaultListInterfaces() ([]netInterface, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	out := make([]netInterface, 0, len(ifaces))
	for _, ifc := range ifaces {
		ni := netInterface{flags: ifc.Flags}
		if ifc.Flags&net.FlagUp != 0 && ifc.Flags&net.FlagLoopback == 0 {
			ni.addrs, _ = ifc.Addrs()
		}
		out = append(out, ni)
	}
	return out, nil
}

// agentBindTarget pairs a concrete bind address with whether failing to bind it
// must abort startup (mandatory: 127.0.0.1 and explicit KEPLOY_POD_IP) or may
// be skipped with a warning on non-EADDRINUSE errors such as tentative IPv6
// addresses (optional: interface-derived container addresses).
type agentBindTarget struct {
	addr      bindaddr.SpecificAddr
	mandatory bool
}

// agentBindAddrs picks the exact concrete IP addresses the agent control-plane
// HTTP server binds (never wildcard 0.0.0.0 or ::):
//   - Native (!isDocker): 127.0.0.1 only (mandatory).
//   - docker --network host (isDocker && hostNetwork && podIP == ""): 127.0.0.1 only (mandatory).
//   - k8s hostNetwork: true (isDocker && hostNetwork && podIP != ""): 127.0.0.1 + podIP (both mandatory).
//   - Docker bridge / non-hostNetwork k8s pod (isDocker && !hostNetwork):
//     127.0.0.1 + podIP (if set, mandatory) + every non-loopback, non-link-local
//     unicast IP on UP non-loopback interfaces inside the container namespace
//     (optional: unbindable addresses such as tentative IPv6 are skipped).
func agentBindAddrs(isDocker, hostNetwork bool, podIP string) []agentBindTarget {
	seen := map[netip.Addr]struct{}{bindaddr.Loopback4().Addr(): {}}
	out := []agentBindTarget{{addr: bindaddr.Loopback4(), mandatory: true}}
	add := func(sa bindaddr.SpecificAddr, mandatory bool) {
		if !sa.IsValid() {
			return
		}
		if _, dup := seen[sa.Addr()]; dup {
			return
		}
		seen[sa.Addr()] = struct{}{}
		out = append(out, agentBindTarget{addr: sa, mandatory: mandatory})
	}
	if !isDocker {
		return out
	}
	if podIP != "" {
		if sa, err := bindaddr.ParseSpecific(podIP); err == nil {
			add(sa, true)
		}
	}
	if hostNetwork {
		return out
	}
	if ifaces, err := listInterfaces(); err == nil {
		for _, ifc := range ifaces {
			if ifc.flags&net.FlagUp == 0 || ifc.flags&net.FlagLoopback != 0 {
				continue
			}
			for _, a := range ifc.addrs {
				ipNet, ok := a.(*net.IPNet)
				if !ok || ipNet.IP == nil {
					continue
				}
				addr, ok := netip.AddrFromSlice(ipNet.IP)
				if !ok {
					continue
				}
				addr = addr.Unmap()
				if addr.IsUnspecified() || addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() {
					continue
				}
				if sa, err := bindaddr.Specific(addr); err == nil {
					add(sa, false)
				}
			}
		}
	}
	return out
}

func formatBindAddrs(targets []agentBindTarget, port int) string {
	parts := make([]string, 0, len(targets))
	p := strconv.Itoa(port)
	for _, t := range targets {
		parts = append(parts, net.JoinHostPort(t.addr.String(), p))
	}
	return strings.Join(parts, ",")
}

// agentBindAddr returns the primary concrete bind address for port (never a
// wildcard ":port").
func agentBindAddr(port int, isDocker bool) string {
	targets := agentBindAddrs(isDocker, bindaddr.HostNetworkEnabled(), bindaddr.PodIPFromEnv())
	return net.JoinHostPort(targets[0].addr.String(), strconv.Itoa(port))
}

// listenWithRetry binds a single concrete host:port via bindaddr.ListenTCP,
// retrying only transient EADDRINUSE up to budget.
func listenWithRetry(ctx context.Context, logger *zap.Logger, addr string, budget, interval time.Duration) (net.Listener, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	sa, err := bindaddr.ParseSpecific(host)
	if err != nil {
		return nil, err
	}
	p, err := strconv.Atoi(portStr)
	if err != nil {
		return nil, err
	}
	return listenWithRetryAddrs(ctx, logger, []agentBindTarget{{addr: sa, mandatory: true}}, p, budget, interval)
}

// listenWithRetryAddrs binds a plain-TCP listener on every concrete address in
// targets (wrapping multiple addresses in a bindaddr.MultiListener), retrying
// only transient EADDRINUSE until the port frees or budget elapses.
func listenWithRetryAddrs(ctx context.Context, logger *zap.Logger, targets []agentBindTarget, port int, budget, interval time.Duration) (net.Listener, error) {
	if len(targets) == 0 {
		targets = []agentBindTarget{{addr: bindaddr.Loopback4(), mandatory: true}}
	}
	addrDesc := formatBindAddrs(targets, port)
	if port < 0 || port > 65535 {
		return nil, fmt.Errorf("listen tcp %s: invalid port %d", addrDesc, port)
	}
	deadline := time.Now().Add(budget)
	for {
		ln, err := bindConcreteListeners(logger, targets, uint16(port))
		if err == nil {
			return ln, nil
		}
		// Only "address already in use" is transient here; anything else is a
		// real failure the operator must see now.
		if !neterr.IsAddrInUse(err) || !time.Now().Before(deadline) {
			return nil, err
		}
		logger.Warn("agent HTTP port is transiently in use (a previous session's agent is likely still releasing it); retrying bind",
			zap.String("addr", addrDesc),
			zap.Duration("retry_in", interval),
			zap.Error(err))
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(interval):
		}
	}
}

func bindConcreteListeners(logger *zap.Logger, targets []agentBindTarget, port uint16) (net.Listener, error) {
	var opened []net.Listener
	closeAll := func() {
		for _, l := range opened {
			_ = l.Close()
		}
	}
	boundPort := port
	for _, target := range targets {
		ln, err := bindaddr.ListenTCP(context.Background(), target.addr, boundPort)
		if err != nil {
			if !target.mandatory && !neterr.IsAddrInUse(err) {
				if logger != nil {
					logger.Warn("skipping unbindable interface address for agent HTTP server",
						zap.String("addr", net.JoinHostPort(target.addr.String(), strconv.Itoa(int(boundPort)))),
						zap.Error(err))
				}
				continue
			}
			closeAll()
			return nil, err
		}
		if boundPort == 0 {
			if ta, ok := ln.Addr().(*net.TCPAddr); ok && ta.Port > 0 && ta.Port <= 65535 {
				boundPort = uint16(ta.Port)
			}
		}
		opened = append(opened, ln)
	}
	if len(opened) == 0 {
		return nil, fmt.Errorf("listen tcp port %d: no bindable addresses", port)
	}
	if len(opened) == 1 {
		return opened[0], nil
	}
	ml, err := bindaddr.NewMultiListener(opened...)
	if err != nil {
		closeAll()
		return nil, err
	}
	return ml, nil
}
