package proxy

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/directive"
	"go.keploy.io/server/v3/pkg/agent/proxy/fakeconn"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/relay"
	"go.keploy.io/server/v3/pkg/agent/proxy/supervisor"
	syncMock "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	pTls "go.keploy.io/server/v3/pkg/agent/proxy/tls"
	"go.keploy.io/server/v3/pkg/agent/proxy/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
)

// stopCutWarnMsg is the WARN warnStopCut logs.
const stopCutWarnMsg = "the recording's stop cut short a parser that made no progress on what its connection carried before the stop: the test cases over the requests it had not read are left out"

// warnStopCut says that the recording's stop cut short a connection's parser
// the hang watchdog found making no progress on bytes captured for it before
// the stop, and names the test cases that cost: those over the requests the
// cut left out (leftOut), by when their requests or answers came.
func warnStopCut(logger *zap.Logger, parserType integrations.IntegrationType, clientConnID string, leftOut leftOutRequests) {
	fields := []zap.Field{
		zap.String("parser", string(parserType)),
		zap.String("clientConnID", clientConnID),
		zap.Int("unread_request_chunks", leftOut.chunks),
	}
	next := "the parser had read every request this connection carried before the stop: only the exchange it was in may lack its mock"
	if leftOut.chunks > 0 {
		fields = append(fields, zap.Time("test_cases_from", leftOut.from), zap.Time("test_cases_to", leftOut.to))
		next = "every test case whose request or answer came between test_cases_from and test_cases_to is left out of the recording, rather than saved without its mocks: the agent names them by test case as the recording ends"
	}
	fields = append(fields, zap.String("next_step", next+". The parser made no progress for its hang budget of the time the agent could run, so it was cut: re-run with --debug for why"))
	logger.Warn(stopCutWarnMsg, fields...)
}

// recordViaSupervisor runs a V2-capable parser's RecordOutgoing inside
// the new supervisor + relay architecture.
//
// Responsibilities:
//
//  1. Stand up a Relay that owns srcConn and dstConn as sole writer; tees
//     timestamped Chunks into a pair of FakeConns.
//  2. Stand up a Supervisor that wraps the parser call with a panic
//     firewall, an activity-based hang watchdog, and a per-connection
//     memory cap.
//  3. Build a supervisor.Session exposing the FakeConns, directive
//     channels, and legacy fields; attach the Session to RecordSession.V2
//     so the parser receives both surfaces through its existing
//     RecordOutgoing signature.
//  4. Invoke sv.Run; on a FallthroughToPassthrough result, drop the
//     parser and keep the existing relay forwarding raw bytes on the
//     real sockets until peer close so user traffic continues
//     regardless of the parser's fate. (Critically we do NOT call
//     globalPassThrough here: that would create a gap between the
//     relay stopping and a replacement read loop starting — exactly
//     the kind of stall the V2 architecture is meant to eliminate.
//     See invariant I1 in pkg/agent/proxy/README.md.)
//
// The caller remains responsible for closing srcConn/dstConn in its
// deferred cleanup; this helper never closes them.
func (p *Proxy) recordViaSupervisor(
	ctx context.Context,
	srcConn, dstConn net.Conn,
	parser integrations.Integrations,
	parserType integrations.IntegrationType,
	mocks chan<- *models.Mock,
	errGrp *errgroup.Group,
	logger *zap.Logger,
	clientConnID, destConnID int64,
	opts models.OutgoingOptions,
) error {
	sv := supervisor.New(supervisor.Config{
		Logger: logger,
		// Leave HangBudget / MemCap / PanicReporter, and the clock (unless
		// a test sets one), defaulted by the supervisor package. Tune via
		// config once we have production telemetry on the fallback rate.
		Clock: p.supervisorClock,
	})
	defer sv.Close()
	// No StopDeadline: at the recording's stop the supervisor waits on the
	// parser for as long as it makes progress on what its connection
	// carried before the stop, on no clock but the time the process could
	// run (Supervisor.Run). A parser that makes none for its hang budget is
	// cut, and the record path says what that left out (stopCutWarnMsg).

	// Parser-facing session is constructed before the relay so its
	// MarkMockIncomplete / ClearPendingWork hooks can be wired into
	// the relay's tee callbacks below. ClientStream/DestStream and
	// the directive channels are patched in after r := relay.New().
	// Ctx is overwritten by Supervisor.Run with the supervised
	// lifetime context.
	svSess := &supervisor.Session{
		Mocks:            mocks,
		Logger:           logger,
		ClientConnID:     fmt.Sprint(clientConnID),
		DestConnID:       fmt.Sprint(destConnID),
		Opts:             opts,
		OnPendingCleared: sv.ClearPendingWork,
		// A parser that identifies its in-flight request as a long-poll
		// async lane calls this to disarm the hang watchdog for the
		// connection (the poll makes no byte progress for far longer than
		// the hang budget). See supervisor.SuspendWatchdog.
		SuspendWatchdog: sv.SuspendWatchdog,
		// Route EmitMock through the SyncMockManager (obtained via
		// syncMock.Get(), then mgr.AddMock) so V2 parsers pick up the
		// same firstReqSeen session-window buffering, lifetime
		// derivation, and drop accounting that legacy parsers (http,
		// mysql, generic) get. Without this, V2-recorded mocks
		// captured before the first app test request bypass the
		// session window and are lost at replay — the symptom that
		// broke postgres e2e record-build-replay-build runs in
		// integrations#133 (the app's startup DB queries never found
		// their mocks).
		RouteMocksViaSyncMock: true,
		// Per-app manager carried on the parser ctx by a multi-app caller
		// (nil otherwise ⇒ EmitMock uses the package-global). Routes V2
		// parser mocks to the right app's manager, like the legacy parsers.
		Mgr: syncMock.FromContext(ctx),
		// Closed as the recording stops: the session's rule for a stop then
		// (Session.RecordingStopping) reads it.
		RecordingDone: ctx.Done(),
		// Legacy fields kept populated so a migrated parser can still
		// consult them for fields we haven't promoted yet. The parser
		// must not touch Ingress/Egress net.Conn values on the V2 path.
		TLSUpgrader: nil,
		ErrGroup:    errGrp,
	}
	if connIsUnconditionalPassThroughSkip(opts, dstConn, parserType) {
		svSess.NoteWholeConnPassThroughSkip()
	}

	// Build the relay. It owns srcConn/dstConn for the duration of its
	// Run call but never closes them. The caller's deferred Close still
	// runs on handleConnection return.
	//
	// OnMarkMockIncomplete wires the relay's drop signals (memoryguard
	// pressure / per-conn cap / channel full / write error / short
	// write / KindAbortMock directive) to the session's incomplete
	// flag so EmitMock drops any mock whose underlying tee chunks were
	// lost. Without this wiring partial mocks could still ship despite
	// the documented invariant I4 in PLAN.md.
	//
	// OnClientChunkTeed wires the relay's per-chunk "client bytes
	// delivered to parser" signal to the supervisor's pending-work
	// flag so the activity watchdog can distinguish an idle
	// connection (no pending requests) from a parser that received
	// bytes but isn't emitting a mock (hang candidate). EmitMock's
	// OnPendingCleared clears the flag after each successful emit.
	// Opt-in pre-dispatch pause: parsers that need to deterministically
	// observe the first chunk on a connection before any byte reaches
	// the real peer implement the WantsPreDispatchPause capability.
	// Today only postgres v3 sets this (to close the SSL preamble
	// race; see keploy/enterprise#2012). Most parsers don't need it
	// and would deadlock if their first action wasn't a ResumePreDispatch
	// directive — so we ONLY engage pre-dispatch when the parser
	// explicitly asks for it via this opt-in.
	//
	// Duck-typed instead of extending the IntegrationsV2 interface so
	// each parser stays free to add the method independently and we
	// don't have to touch every IntegrationsV2 implementation in this
	// change.

	// Opt-in gap resync. See [parserCanResyncAfterGap].
	canResyncAfterGap := parserCanResyncAfterGap(parser)

	// RealCertHook wires the V2-relay upstream-TLS chokepoint into
	// the cbshim. The post-handshake upgradeDstConn carries the real
	// upstream cert; we publish (connID = source-port-as-string,
	// realDER, sigAlgo) so cbshim can pair it with the MITM cert from
	// CertForClient. Nil-safe: p.cbshim is nil when BPF cbshim
	// failed to load, in which case the relay just skips publishing.
	var realCertHook func(connID string, realDER []byte, sigAlgo x509.SignatureAlgorithm)
	if p.cbshim != nil {
		realCertHook = p.cbshim.RegisterReal
	}

	// A connection whose parser can no longer follow it stops being recorded,
	// and the test cases recorded while it carries traffic from then on are
	// left out (syncMock.UnrecordedConn: the rule a DaemonSet agent applies
	// too). Two causes stop it, a desync the parser cannot re-align across and
	// a retired parser, and they are not independent: the incident's chain was
	// memory-pressure drop, parser starves mid-frame, hang watchdog,
	// passthrough fallthrough. So they share one UnrecordedConn and the first
	// one wins. Every stop is stamped as it happens, at the session's stop
	// instant (Session.StoppedAt): the parser's stop on an exchange, its death
	// or retirement, or a capture hole, the first of them. The stamp tells the
	// session's OnStop, which stops the connection here at that instant, so
	// the span of what it carries from then on is open from the moment of the
	// stop, not from when Run returns. No span opens once the recording is
	// stopping (openSpan). It is ended when the connection ends, here or by a
	// panic, so no span outlives it.
	//
	// The recording itself is stopping: its context is done. A stop then,
	// whatever stamps it and however the parser ends, is the end of the
	// connection, not a loss: the connection is torn down with the recording,
	// and nothing it would carry is left to lose. One rule says so, defined on
	// the session (Session.RecordingStopping, from the RecordingDone set
	// above), and it decides each span of what the connection carries after a
	// stop, which would leave out the test cases in flight as the recording
	// stops, and each WARN that would say that every test case recorded from
	// then on is left out: the tee's for a capture hole (OnCaptureDesync), the
	// "parser retired" one below, and the one a parser that reports its own
	// stop logs in its place (supervisor.ErrReported: the MySQL recorder's for
	// lost framing). The followed spans read it in one place, openSpan, as
	// each opens: at the stop (OnStop), from the connection's next bytes after
	// its parser returns (StopFromNextBytes, below), or on the connection's
	// traffic after a span closed for idleness (UnrecordedConn.Note). The
	// closed spans of the requests a parser returned without reading go by
	// the recording's stop instant instead (parserReads): those captured
	// before it are a loss, whenever the return comes (and cover the test
	// cases not streamed by then). Read where a stop is
	// armed instead, it would let a span open after the recording had
	// stopped, from a write the relay finishes once an app slow to read an
	// answer reads it: the write would reopen a span closed for idleness after
	// a stop while the recording ran, or open the first after a parser's
	// return while it ran. The retirement WARN was decided apart, by a status
	// of canceled, and a parser that panicked as the recording stopped had it
	// logged with no span opened; the hole's was logged whatever the recording
	// did, and so was the MySQL recorder's. A span at the stop opens as the
	// stop is stamped, and each WARN reads the rule after it. A recording that
	// has stopped does not resume, so no WARN goes out for a stop that opened
	// no span. A span opened while the recording ran goes without its WARN if
	// the recording stops before the WARN is due: a parser whose return wins
	// the supervisor's select over the stop has its stop stamped as it
	// returns, before the stop, and is seen retired once the recording has
	// stopped. Its span is a loss before the stop, and the session's summary
	// counts the test cases it leaves out.
	openSpan := func(start time.Time) func() {
		if svSess.RecordingStopping() {
			return func() {}
		}
		return svSess.OpenOrphanWindow(start)
	}
	unrecorded := syncMock.NewUnrecordedConn(openSpan, syncMock.UnrecordedIdleGrace, syncMock.UnrecordedIdleCheck)
	defer unrecorded.End()
	// What the connection carries is noted through what its parser read
	// (parserReads): once the parser's Run has returned, a request it read is
	// recorded, whenever the relay gets to tell of it, and one it never read
	// is not, whenever it was told of. Every stop goes through it,
	// so the return knows whether one came first, and when.
	reads := newParserReads(unrecorded, svSess.RecordOrphanWindow, svSess.RecordingStopping, syncMock.UnrecordedIdleGrace, logger)
	reads.stopOnSkipped = svSess.StoppedOnSkippedCall
	svSess.OnStop = reads.stop
	stopRecordingStamp := context.AfterFunc(ctx, func() { reads.recordingStopped(time.Now()) })
	defer stopRecordingStamp()

	relayCfg := relay.Config{
		Logger:        logger,
		OnCaptureLoss: p.losses.Add,
		// A client-side upgrade's failed handshake is charged as any
		// client-side handshake with the proxy, not as starttls_failed.
		OnClientHandshakeFailed: p.relayClientHandshake(dstConn),
		// verify / rootCAs come from record.upstreamTls.* and are captured
		// once per connection: the relay calls the returned fn with no
		// options in hand. With the flag unset this is the historic
		// InsecureSkipVerify=true dial, unchanged.
		TLSUpgradeFn: newProxyTLSUpgradeFn(logger, opts.UpstreamTLSVerify, opts.UpstreamTLSRootCAs),
		// Only when verification is on: run the client-side handshake first so
		// the application's SNI is captured before keploy dials the upstream it
		// has to verify. Off (the default) keeps the historic dest-first order
		// untouched — a dest-side failure is survivable there. See
		// relay.Config.ClientTLSFirst.
		ClientTLSFirst: opts.UpstreamTLSVerify,
		BumpActivity:   sv.BumpActivity,
		// Each chunk the forwarders hand to the tees (not those only stashed
		// across a pause), to stamp when the connection last carried bytes.
		// After a parser is retired the relay keeps forwarding, so this is
		// the signal that says WHEN the dead connection was actually in use
		// — which is what bounds the suppression window below to the periods
		// that can really have cost a mock. Once the parser's Run has
		// returned, it also says which chunks it had read (parserReads).
		OnCarried:            reads.carried,
		OnMarkMockIncomplete: p.teeDropped(svSess.MarkMockIncomplete, func() string { return fmt.Sprintf("%s", dstConn.RemoteAddr()) }, svSess.RecordingStopping),
		OnClientChunkTeed:    sv.MarkPendingWork,
		RealCertHook:         realCertHook,
		// A hole in this connection's capture: every test case recorded while
		// it carries traffic from here on is left out rather than shipped
		// mock-less (replay would report match_phase=no_mocks). A parser that
		// cannot re-align is no longer fed (the tee stops that direction). One
		// that can re-aligns at some later message, but when is known only
		// once it gets there, and it can be a full queue behind the traffic:
		// the test cases in between would already have been streamed.
		// A hole stops the connection as every stop does: it stamps the
		// session's stop instant, and OnStop opens the span there. A hole
		// that comes after the parser stopped on an exchange
		// (ReportStoppedOn), its queue full behind it, finds the stop stamped
		// already, and the span open from where that exchange's span ends.
		// It costs the recording nothing as the recording stops
		// (Session.RecordingStopping): no span opens (openSpan), and the tee
		// then logs no WARN for it.
		OnCaptureDesync: func(reason string) bool {
			svSess.MarkCaptureLoss()
			svSess.StoppedAt()
			if svSess.RecordingStopping() {
				return false
			}
			if canResyncAfterGap {
				if kind, ok := teeDropLoss(reason); ok {
					dstAddr := "<nil>"
					if addr := dstConn.RemoteAddr(); addr != nil {
						dstAddr = addr.String()
					}
					p.losses.Add(kind, reason+" on a connection to "+dstAddr)
				}
			}
			return true
		},
		// The destination's stream ends where the client stopped taking it
		// (it closed its socket, and refused what came after): a parser
		// that reaches that end mid-message knows the client's close cut
		// the message there, not the destination (the HTTP recorder records
		// that response as far as the client took it, with a stopped_reading
		// fault, and leaves out, saying why, one whose head the client did
		// not have whole, and one whose client's end came first and records
		// no fault: the recording's stop, its process's own exit, or an end
		// the hooks cannot judge).
		ClientStopped: svSess.MarkEndedWhereClientStopped,
		// The client had ended its side before the destination's end
		// reached it, whichever end the relay read first: the HTTP recorder
		// judges a call the client closed partway by the client's own end
		// then, as when the client's end is read first.
		ClientEndedBeforeDest: svSess.MarkClientEndedBeforeDest,
		// How each side ended its side of the connection, and which ended
		// first: a call the destination never answered is recorded with
		// the fault it gave (its reset or its close), or as the client's
		// giving up when the client closed first. An end that is the
		// application's stop, or a client's end the hooks cannot tell from
		// its process's exit, records no fault (peerEndMarker).
		PeerEnded: p.peerEndMarker(svSess, appEndOf(srcConn)),
		// The error the client's socket gave after the relay's last write
		// to it: a client that sent its FIN and then reset what reached it
		// after, which no read of its end says (relay/client_end.go).
		ClientEndError: svSess.MarkClientEndError,
		// User-tunable record-buffer caps. Snapshotted onto the Proxy
		// at startup from config.Record.RecordBuffer (yaml/flag/env).
		// Zero values fall through to relay package defaults via
		// withDefaults() — preserving the zero-config path.
		PerConnCap:         p.recordBufferCap,
		TeeChanBuf:         p.recordBufferQueueSize,
		ConsumerStallGrace: p.recordBufferStallGrace,
		HalfCloseGrace:     p.recordBufferHalfCloseGrace,
		// PreDispatchPause and HoldClientWrites are set by
		// applyClientBrakes below, together with the session's
		// ClientWritesHeld — they are one decision and must not drift.

		// Default false — see relay.Config.ParserCanResyncAfterGap for why
		// "cannot resync" is the safe default for everything that has not
		// explicitly claimed otherwise.
		ParserCanResyncAfterGap: canResyncAfterGap,
		// Zero unless KEPLOY_DEBUG_PARSER_LAG is set (debugParserLag).
		ReaderLag: p.parserLag,
	}

	dstAddr := ""
	if opts.DstCfg != nil {
		dstAddr = opts.DstCfg.Addr
	}
	if dstAddr == "" && dstConn != nil && dstConn.RemoteAddr() != nil {
		dstAddr = dstConn.RemoteAddr().String()
	}
	srcPort := 0
	if srcConn != nil {
		if tcpAddr, ok := srcConn.RemoteAddr().(*net.TCPAddr); ok {
			srcPort = tcpAddr.Port
		}
	}
	if p.shouldNoCATLSForConn(ctx, models.MODE_RECORD, NoCATLSPassthroughInfo{
		DstAddr:  dstAddr,
		SrcPort:  srcPort,
		SrcPID:   opts.SrcPid,
		Protocol: noCADBProtocolName(string(parserType)),
	}) {
		// In no-CA record mode (global or selective for a tapped process), never
		// terminate in-band DB TLS upgrades with a Keploy MITM CA. Leaving
		// TLSUpgradeFn nil makes relay.handleUpgradeTLS release the client hold
		// and forward the client's raw TLS ClientHello straight to the real DB
		// server, charging CaptureLossSTARTTLS as the client's bytes go through
		// raw (none for a client that hangs up at its request). A Postgres
		// server that declines TLS goes on in cleartext, recorded.
		relayCfg.TLSUpgradeFn = nil
		relayCfg.ProbePreambleWithoutTLSUpgrade = true
		relayCfg.OnCaptureLoss = func(kind models.CaptureLossKind, what string, hosts ...models.LossHost) {
			if kind == models.CaptureLossSTARTTLS {
				p.reportNoCADBTLSPassthrough(string(parserType), dstAddr, srcPort, opts.SrcPid, hosts...)
				return
			}
			p.losses.Add(kind, what, hosts...)
		}
	}

	// One call sets the relay's client-direction brake AND the parser's
	// view of it. They are set together because they cannot be allowed
	// to drift: the relay holding bytes the parser does not know are
	// held wedges the connection, and the parser trying to release a
	// hold the relay never armed blocks on an ack nobody sends. Wiring
	// them at two sites is what let the hold ship switched off.
	applyClientBrakes(&relayCfg, svSess, parser, logger, parserType)

	// A parser that cannot re-align after a hole, and asks for it, gets a
	// direction that lost a chunk ended where the hole is, with the session
	// saying so. See relay.Config.EndAtHole.
	applyEndAtHole(&relayCfg, svSess, parser)

	r := relay.New(relayCfg, srcConn, dstConn)

	svSess.ClientStream = r.ClientStream()
	svSess.DestStream = r.DestStream()
	svSess.Order = r.StreamedBefore
	svSess.MarkLosslessRelay()
	reads.follow(svSess.ClientStream, r.Teed)
	svSess.Directives = r.Directives()
	svSess.Acks = r.Acks()

	// The recording's capture watermark follows this connection while its
	// parser runs (capture_watermark.go): a test case it carried bytes for
	// is held until the parser is done with them, and a stop drains until
	// the parser is past it. Once the parser has returned, and what it never
	// read is left out (parserReads), nothing it parses can hand over a mock
	// or open a span; what the connection carries after is the
	// UnrecordedConn's.
	untrack := p.capture.Track(r, fmt.Sprintf("connection %s to %s (%s parser)",
		svSess.ClientConnID, dstConn.RemoteAddr(), parserType))
	defer untrack()

	// Run the relay in its own goroutine under the supervisor's lifetime.
	// The supervisor's Close (via sv.SessionOnAbort below) closes the
	// FakeConns so the parser's reads unblock on abort.
	relayDone := make(chan error, 1)
	// A client-side TLS upgrade the relay makes is charged as every
	// client-side handshake is (clientTLS), to this connection's destination.
	relayCtx, relayCancel := context.WithCancel(p.withClientTLS(ctx, remoteOf(dstConn), srcProcess(opts)))
	defer relayCancel()
	go func() { relayDone <- r.Run(relayCtx) }()

	sv.SessionOnAbort = func() {
		// PauseTees also ends any client write hold, flushing what it
		// held. That matters here more than the tee pausing does: this
		// runs when the parser has been retired — hung, panicked, over
		// its memory cap, cancelled — and the dispatcher's answer to
		// all of those is to leave the relay forwarding raw bytes so
		// user traffic survives (invariant I1 below, and the Warn the
		// caller emits promising exactly that). A hold that outlives
		// its parser blackholes the client direction for the rest of
		// the connection, and no cap rescues it, because a client
		// blocked waiting for a reply to the request we are sitting on
		// never sends the bytes a cap would count.
		//
		// Pause the tees FIRST so every subsequent chunk drops
		// cheaply via the pause fast-path (atomic-bool check) instead
		// of falling through to the channel-full DropChannelFull
		// branch, which also logs at Debug. On a long-lived
		// post-abort connection the spam would otherwise be one
		// log line per chunk for the rest of the connection.
		//
		// Pausing does NOT stop the real-socket forwarders — every
		// byte still reaches its peer. The relay's raw forwarding
		// continues until peer close; only parser-side delivery is
		// suppressed.
		//
		// The capture ends at the pause, so this is where the connection
		// stops being recorded, unless the parser's stop, its death or a
		// capture hole came first: stamp the session's stop instant
		// (Session.StoppedAt) before it, and every chunk the pause drops is
		// at or after it. The stamp opens the span of what the connection
		// carries from there (OnStop), before the supervisor logs why it
		// aborted and the dispatcher logs the retirement.
		svSess.StoppedAt()
		r.PauseTees()

		// Then unblock the parser's ClientStream/DestStream reads so
		// the supervisor's cancel-select can observe the parser
		// goroutine exiting promptly.
		_ = r.ClientStream().Close()
		_ = r.DestStream().Close()
	}

	// Adapter: the parser's RecordOutgoing takes *integrations.RecordSession
	// but the supervisor's ParserFunc takes *supervisor.Session. Build a
	// RecordSession whose V2 field points at the supervisor.Session.
	//
	// On the V2 path, Ingress/Egress/TLSUpgrader are intentionally nil so
	// that a parser bug that reaches for the legacy fields surfaces as an
	// obvious nil panic (which the supervisor catches) rather than a
	// silent misuse of sockets the relay owns. ErrGroup remains populated
	// because the legacy integration helper layer (ReadBytes, etc.) still
	// retrieves it via context.Value in shared code; once every parser
	// migrates off that accessor the field will be set to nil here as
	// well.
	result := sv.Run(ctx, func(parserCtx context.Context, sv2sess *supervisor.Session) error {
		recSess := &integrations.RecordSession{
			Ingress:      nil,
			Egress:       nil,
			Mocks:        mocks,
			ErrGroup:     errGrp,
			TLSUpgrader:  nil,
			Logger:       logger,
			ClientConnID: fmt.Sprint(clientConnID),
			DestConnID:   fmt.Sprint(destConnID),
			Opts:         opts,
			V2:           sv2sess,
		}
		return parser.RecordOutgoing(parserCtx, recSess)
	}, svSess)

	// What the caller gets back: nothing for a retired parser, whose stop is
	// logged here and whose connection is forwarded whole; the error of a
	// parser that returned with one, unless the network closed under it.
	var err error
	switch {
	case result.FallthroughToPassthrough:
		// A parser retired as the recording stops (RecordingStopping), however
		// it ends: aborted once it has read its streams to their end and then
		// made no progress on what it read for its fold window (canceled),
		// or cut while it had captured bytes unread and made no progress on
		// them for its hang budget (hung: said below the switch, as it costs
		// the test cases over them), or dead of a panic as the recording
		// stops (panicked).
		// There is no "rest of the connection" left to lose, so the warning
		// does not apply, any more than the span does (openSpan): emitting it
		// would tell the user their recording is broken at the exact moment
		// they are reading the logs, on every clean stop. A retired parser's
		// stop is stamped as it dies or is aborted, before Run returns, under
		// the same rule, and a recording that was stopping then is stopping
		// now: no WARN goes out for a stop that opened no span. If the
		// recording stops in between, after a stop that opened a span, no
		// WARN goes out for that one either: the connection is torn down with
		// the recording, and the span closes with it.
		shuttingDown := svSess.RecordingStopping()
		// A parser that stopped on purpose and reported why where it did, at
		// WARN and rate-limited across connections (supervisor.ErrReported),
		// has said what the WARN below would, under the same rule: at WARN
		// only while the recording runs. Logged here as well, once per
		// connection, one fault on hundreds of pooled connections would log
		// hundreds of lines. Only that line is skipped: the Debug line after
		// it still carries the error, and the span is open all the same
		// (OnStop).
		reported := result.Status == supervisor.StatusError && errors.Is(result.Err, supervisor.ErrReported)

		if !shuttingDown && !reported {
			// Warn, not Debug. This is permanent, silent capture loss for
			// the rest of a connection's life, and several of the exits
			// that land here (StatusError, StatusMemCap) log nothing of
			// their own — so at Debug a whole recording could come back
			// unreplayable without a single line above Debug to explain
			// it. Bounded: one line per connection, only on a retired
			// parser that has not reported its stop itself.
			//
			// result.Err is deliberately NOT attached here. For
			// StatusPanicked it reads "supervisor: parser panic: ..."
			// (wrapPanic), and the memory-load lane scripts grep record.txt
			// for /panic:|fatal error:/ under `set -Eeuo pipefail` to catch
			// a CRASHED keploy. A recovered, structured, handled panic is
			// not a crash, but the token is the token: putting it in an
			// Info-level line would convert "some tests failed" into "Fatal
			// error detected in record.txt" and kill the lane before it
			// reaches its report. Status names the mechanism; the full
			// error follows at Debug.
			held := r.HeldAtParserEnd()
			logger.Warn("parser retired; this connection can no longer be recorded",
				zap.String("parser", string(parserType)),
				zap.String("status", result.Status.String()),
				zap.String("clientConnID", svSess.ClientConnID),
				zap.Bool("traffic_held", held),
				zap.String("next_step", retiredNextStep(held)),
			)
		}
		logger.Debug("parser supervisor triggered passthrough fallback; relay continues raw forwarding until peer close",
			zap.String("parser", string(parserType)),
			zap.String("status", result.Status.String()),
			zap.Bool("shutting_down", shuttingDown),
			zap.Error(result.Err),
		)
		// Crucial invariant (I1): the relay keeps forwarding client↔dest
		// bytes end-to-end during the fallback. We do NOT cancel it here
		// — cancelling would introduce a gap between the relay stopping
		// and any replacement read loop starting, exactly the kind of
		// stall the V2 architecture is meant to eliminate.
		//
		// SessionOnAbort has already closed the FakeConns so no further
		// tee chunks reach the parser side (no partial mocks, I4). The
		// relay's forwarder goroutines continue draining srcConn/dstConn
		// until either peer closes the connection, which triggers a
		// normal Run exit.
		//
		// That is correct for USER TRAFFIC and wrong for RECORDING, and
		// until now nothing said so. From this instant the connection
		// emits no further mock — there is no path anywhere that puts a
		// parser back on a live connection — while the app keeps issuing
		// requests over it perfectly happily. On a pooled client the peer
		// never closes, so "until peer close" means "until shutdown": every
		// test case recorded from here on is streamed with no mocks behind
		// it and fails replay with match_phase=no_mocks. Left silent, that
		// is indistinguishable from a healthy recording until replay.
		//
		// So the span is marked un-capturable for as long as it lasts. The TC
		// suppressor in pkg/agent/routes/record.go drops every test case
		// whose window overlaps it, which is the same coverage-for-honesty
		// trade the memory-pressure and resync-hole suppressors already
		// make: a smaller recording in which every test replays, instead of
		// a larger one that lies. It is open already, unless the recording
		// was stopping as the stop was stamped (openSpan): the session's
		// OnStop opened it then, as the parser reported its stop,
		// or as the supervisor or the abort stamped it, before Run returned.
		// When it was opened here, after the parser's return and the WARN
		// above, a test case checked before then, as proxy mode checks each
		// one as it streams it, overlapped no span and was saved without its
		// mocks.
		// `defer unrecorded.End()` at the top of this function closes the span
		// when the connection ends, so the close survives a panic here rather
		// than only the happy path. A span that never closes would suppress
		// every test case for the REST OF THE SESSION.
	case result.Err != nil && isNetworkClosedErr(result.Err):
		logger.Debug("V2 parser exited with network-closed error", zap.Error(result.Err))
	case result.Err != nil:
		err = result.Err
	default:
		logger.Debug("V2 parser recorded outgoing message successfully",
			zap.String("parser", string(parserType)),
			zap.String("status", result.Status.String()),
		)
	}

	// Whatever the connection carries from here is not recorded: its parser
	// is gone, and the relay keeps forwarding. A parser that stopped on an
	// exchange, died or was retired stopped the connection as its stop was
	// stamped (OnStop, above), no later than the retirement: what it had
	// captured and not recorded is lost, the exchange it was in, which only
	// the parser can report (ReportStoppedOn), and those queued behind it. A
	// parser that returned on its own recorded what it read, so the
	// connection is left out from the next bytes it carries, if any (a parser
	// that returns at its connection's end leaves no span). What it never
	// read is decided by where its streams stood as it returned, not by
	// whether the relay told of a chunk before now (parserReads): the relay
	// tells of a chunk once it has teed it, so the parser can have read it
	// and returned by then, and it can have returned with requests in its
	// stream it never took, told of before now. Those requests are left out
	// here, in closed spans, up to the first stop if one came before, or the
	// recording's stop. The first stop counts, so the return stops nothing
	// after a stamped one, a capture hole's included (OnCaptureDesync).
	// Whether the bytes after the return cost the recording anything is
	// decided as their span opens (openSpan), not here: they can come after
	// the recording stopped, whether the parser returned before the stop or
	// as it, from a write the relay finishes once an app slow to read an
	// answer reads it, and they open no span then. Called before the tees are
	// paused below: a chunk a paused tee refuses is told of as after the
	// return.
	//
	// A hang as the recording stops is the one way the stop cuts a parser
	// that still had captured bytes to read: it made no progress on them for
	// its hang budget, on the time the process could run. What it had not
	// read of the requests captured before the stop is left out as the stop
	// cut's (Session.RecordStopCutWindow), and the test cases over them with
	// it: routes/record.go names them at WARN, once per stop.
	var cutAtStop func(start, end time.Time)
	stopCut := result.Status == supervisor.StatusHung && svSess.RecordingStopping()
	if stopCut {
		cutAtStop = svSess.RecordStopCutWindow
	}
	leftOut := reads.parserReturned(cutAtStop)
	if stopCut {
		// The "parser retired" WARN above is not logged for a stopping
		// recording, and the supervisor logs the hang at Debug: said here,
		// with the connection and the window of what it cost, so no stop
		// drops a test case silently.
		warnStopCut(logger, parserType, svSess.ClientConnID, leftOut)
	}
	// Only now does the watermark stop following the connection: a test case
	// held for what its parser never read is let go once that is left out
	// (above), not before, when it would be checked against no span and
	// saved without its mocks.
	untrack()

	// The teardown, the same whether the parser returned on its own or was
	// retired. A parser's return never ends the relay (invariant I1): the
	// relay forwards the application's bytes until a peer closes, or the
	// outer context is cancelled, whatever the parser does. A parser can
	// return while the connection goes on: one that reads each direction to
	// its own end returns once a capture hole in each has ended both
	// (relay.Config.EndAtHole). Cancelling the relay here would have the
	// caller close the application's socket and the destination's: the
	// application would lose its connection at the holes.
	//
	// Pause the tees first: every later chunk then drops on the pause fast
	// path, and PauseTees also ends a client write hold the parser can no
	// longer release. Then close the FakeConns: the parser has EXITED, so
	// nothing will ever read these streams again, and closing them fires
	// their Done() channels, which is what releases a tee drain still holding
	// chunks for a full out channel. Without this the drain has no way to
	// distinguish "parser is slow" from "parser is gone" and has to wait out
	// ConsumerStallGrace — on a path where the answer is already known for
	// certain. Go has no goroutine-death event, so the owner of the goroutine
	// has to publish it. A retired parser's SessionOnAbort has done both
	// already, to unblock its reads; both are idempotent.
	//
	// Ordering matters: this must precede <-relayDone, which is where the
	// relay waits for the drains.
	r.PauseTees()
	_ = r.ClientStream().Close()
	_ = r.DestStream().Close()

	if relayErr := <-relayDone; relayErr != nil && !errors.Is(relayErr, context.Canceled) {
		logger.Debug("relay exited with error", zap.Error(relayErr))
	}
	// An upgrade the parser asked for that the relay never got to, with client
	// bytes gone through raw after it, is charged as a refused one is
	// (SettleUnhandledDirectives).
	if n := r.SettleUnhandledDirectives(relayCtx); n > 0 {
		logger.Debug("relay ended before handling TLS upgrades the parser asked for; charged as capture losses",
			zap.String("parser", string(parserType)),
			zap.Int("upgrades", n))
	}
	return err
}

// newProxyTLSUpgradeFn adapts keploy's existing TLS helpers into the
// relay.TLSUpgradeFn shape. The returned function:
//
//   - For isClient=true (upgrading the destination side — keploy
//     acts as TLS client to the real server), dials TLS over the
//     existing conn using tls.Client and performs the handshake.
//     Upstream cert verification is skipped unless the operator opted
//     in — see the dest-side rationale on the cfg clone below.
//   - For isClient=false (upgrading the client side — keploy acts
//     as TLS server presenting the MITM cert), hands off to
//     pTls.HandleTLSConnection which already implements the server-
//     side handshake used elsewhere in the proxy.
//
// verify / rootCAs come from the session's OutgoingOptions
// (record.upstreamTls.verify / .caCert, resolved once in Proxy.New).
// They are captured at closure-construction time because the relay
// calls this fn per connection with no options in hand.
//
// The fn returned is this connection's alone: it keeps the SNI the
// application sent in the client-side handshake it serves, for the
// destination-side dial it makes after (relay.Config.ClientTLSFirst).
//
// The conn pointer update (so the forwarders switch to the upgraded
// conn on subsequent iterations) is the relay's responsibility; this
// fn only performs the handshake and returns the new net.Conn —
// hence it does not need the caller's *net.Conn handles.
func newProxyTLSUpgradeFn(logger *zap.Logger, verify bool, rootCAs *x509.CertPool) relay.TLSUpgradeFn {
	// The name the application asked for in this connection's client-side
	// handshake: its SNI, once that handshake is done.
	var clientSNI atomic.Pointer[string]
	return func(ctx context.Context, conn net.Conn, isClient bool, cfg *tls.Config) (net.Conn, error) {
		if cfg == nil {
			return conn, nil
		}
		if isClient {
			// By default, upstream identity verification is keploy's
			// responsibility to NOT do. Keploy is a transparent MITM
			// record/replay proxy: the real client (pgx, asyncpg, libpq,
			// JDBC, mongo driver, etc.) already made its trust decision
			// against keploy's minted cert when it dialed in, and the
			// upstream it points at in record mode is whatever the
			// application would have dialed itself — typically a
			// self-signed dev / CI / staging Postgres or Mongo, or a
			// Kubernetes service reachable only by ClusterIP. Either way
			// the upstream cert's SAN/CN often does not match the IP
			// literal keploy sees in `Destination Address` (e.g. cert
			// valid for 127.0.0.1, dial target 10.224.0.152), and Go's
			// default hostname/IP verification would surface that as
			// `dest TLS handshake failed: x509: certificate is valid
			// for X, not Y` and trip the parser supervisor's
			// passthrough fallback — silently dropping all recording
			// for that connection. A recording proxy must not be
			// stricter than the app it records.
			//
			// This used to be an UNCONDITIONAL override, justified by the
			// claim that parsers set InsecureSkipVerify on their own
			// DestTLSConfig anyway. That claim was false for the one OSS
			// parser it named: mysql/recorder.buildDestTLSConfigV2 sets no
			// such field, so the override was silently stripping a
			// decision a layer above had already made — and that parser's
			// docstring, which promised verification against the system
			// trust store, described behaviour that had not existed for as
			// long as this override had. Both are now driven by
			// record.upstreamTls.verify: off reproduces the old behaviour
			// exactly, on leaves the caller's cfg alone and lets Go verify.
			//
			// Either way the parser's cfg is CLONED, never mutated —
			// ServerName / NextProtos / ClientCert material on it is
			// preserved (shallow clone via tls.Config.Clone), so SNI for
			// vhosted PG-as-a-service providers (RDS, Cloud SQL, Neon)
			// and any upstream-mTLS material a parser might wire in
			// still reaches the wire. RootCAs is only overwritten when
			// the operator configured roots of their own; a parser that
			// pinned its own pool keeps it otherwise.
			dialCfg := cfg.Clone()
			dialCfg.InsecureSkipVerify = !verify //#nosec G402 -- MITM record-time proxy: upstream verification is opt-in via record.upstreamTls.verify. See the docstring above.
			if verify {
				if rootCAs != nil {
					dialCfg.RootCAs = rootCAs
				}
				// ServerName, in descending order of trustworthiness:
				//
				//  1. The name the APPLICATION asked for: the SNI it sent
				//     in this connection's client-side handshake, else its
				//     CONNECT target (pTls.ConnectTargetFrom). Parsers
				//     derive their ServerName from the destination
				//     ADDRESS — e.g.
				//     mysql/recorder.buildDestTLSConfigV2 takes the host of
				//     sess.Opts.DstCfg.Addr, which the proxy always sets to
				//     the `ip:port` eBPF reported, never the hostname the
				//     app dialled. Against a DNS-SAN-only upstream (a
				//     hostname DSN, the normal shape outside dev) that IP
				//     literal fails verification with `doesn't contain any
				//     IP SANs`, the supervisor falls through to raw
				//     passthrough, and the mock vanishes with a Debug log.
				//     A NON-EMPTY parser ServerName is therefore not enough
				//     to leave alone — it has to be overridden, not merely
				//     backfilled. The relay runs the client-side handshake
				//     first whenever verification is on (see
				//     relay.Config.ClientTLSFirst) precisely so this value
				//     exists by the time we get here.
				//  2. The parser's own ServerName, for parsers that pin a
				//     vhost name of their own (RDS/Cloud SQL/Neon proxies)
				//     and for apps that sent no SNI at all.
				//  3. The peer we are already connected to. An IP literal
				//     is correct here, Go matches it against the
				//     certificate's IP SANs; without it crypto/tls rejects
				//     an empty ServerName outright ("either ServerName or
				//     InsecureSkipVerify must be specified") before it
				//     looks at any certificate.
				//
				// The whole ladder is guarded by `verify` so the default
				// path never gains an SNI the application did not send.
				sni := pTls.ConnectTargetFrom(ctx)
				if s := clientSNI.Load(); s != nil && *s != "" {
					sni = *s
				}
				if sni != "" {
					dialCfg.ServerName = sni
				}
				if dialCfg.ServerName == "" {
					dialCfg.ServerName = hostFromConn(conn)
				}
			}
			tlsConn := tls.Client(conn, dialCfg)
			if err := tlsConn.HandshakeContext(ctx); err != nil {
				// The handshake's error names the server name it checked
				// and the certificate's names whole: written by their
				// shape and tag, as the relay logs it.
				return nil, models.HostsInError(ctx, fmt.Errorf("dest TLS handshake failed: %w", err), dialCfg.ServerName)
			}
			return tlsConn, nil
		}
		// Server side: reuse the existing proxy TLS server plumbing.
		// HandleTLSConnection performs the TLS handshake presenting
		// keploy's MITM cert chain. It returns the TLS-wrapped conn
		// which we use for subsequent plaintext forwarding. The
		// backdate argument is left zero; the helper clamps it to
		// "now" internally.
		wrapped, _, err := pTls.HandleTLSConnection(ctx, logger, conn, time.Time{})
		if err != nil {
			return nil, fmt.Errorf("client TLS handshake failed: %w", err)
		}
		sni := util.ClientServerName(wrapped)
		clientSNI.Store(&sni)
		return wrapped, nil
	}
}

// Compile-time sanity: ensure the dispatcher-side V2 call site can be
// resolved. This guards against the package moving out from under us.
var _ = fakeconn.FromClient
var _ directive.Kind = directive.KindUpgradeTLS
var _ = util.DefaultKillSwitch

// waitForConnDrain blocks until either every in-flight
// handleConnection goroutine has returned or ctx is done (typically
// a 5-second shutdown grace). Called from StopProxyServer after the
// listener is closed and the kill switch is tripped.
//
// Implementation: each handleConnection invocation calls
// activeConns.Add(1)/Done(), so a single Wait() drains the whole
// active set. We can't wait on a WaitGroup with a deadline
// directly, so a sentinel goroutine closes a done channel when Wait
// returns and we select on that vs ctx. After ctx-done we leave the
// remaining goroutines to exit via the parent ctx cancellation they
// already inherited (their deferred srcConn/dstConn closes fire on
// their own return).
func (p *Proxy) waitForConnDrain(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		p.activeConns.Wait()
		close(done)
	}()
	select {
	case <-done:
		return
	case <-ctx.Done():
		p.logger.Debug("shutdown drain grace expired; remaining connections will exit via ctx cancellation")
		return
	}
}

// parserCanResyncAfterGap reports whether parser can re-anchor its framer
// after a HOLE in capture — bytes the proxy observed and forwarded but never
// delivered to the parser, because a tee dropped them.
//
// The relay uses the answer to decide whether to keep feeding a tee that has
// already desynced permanently. For a parser that cannot recover, feeding it
// is worse than useless: every subsequent length prefix is read out of the
// middle of a body, so the connection produces no further mocks, and a
// postgres framer that read four bytes of misread row data as a uint32 length
// once tried to allocate multiple gigabytes. For a parser that CAN recover it
// is mandatory — mongo/v2 finds the next message boundary by content-scanning
// the bytes that arrive after the hole, so cutting its feed would strand it
// desynced for the life of a pooled connection.
//
// Absent the capability the answer is FALSE. A parser that has never heard of
// this mechanism is precisely the one least likely to have a resync path, so
// omission must not be an opt-in.
//
// The parser is already chosen by the time recordViaSupervisor builds the
// relay, so the answer rides in through relay.Config exactly like
// WantsPreDispatchPause — no post-construction setter is needed, and none is
// offered: relay's tees read the flag from their forwarder goroutines without
// synchronisation precisely because it is fixed before Run starts them.
//
// Asserted against the named [integrations.GapResyncCapable] rather than an
// anonymous interface so the contract has one documented home; the assertion
// still keeps non-implementers compiling.
// applyClientBrakes resolves the client-direction brakes for a parser
// and writes BOTH consequences: the relay's config, which decides
// whether bytes are actually held, and the supervisor session's
// ClientWritesHeld, which is how the parser learns a hold is in force.
//
// The two live in one function because splitting them is precisely how
// this feature shipped inert. "I asked for a hold" and "a hold is in
// force" are different claims and the parser needs the second: ending a
// hold costs an ack round-trip, and on a path with no relay to answer
// it — an observe-only proxyless capture — a parser that assumed one
// would block forever. Setting one without the other is a wedge in
// whichever direction it drifts, so neither is reachable alone.
func applyClientBrakes(
	cfg *relay.Config,
	sess *supervisor.Session,
	parser integrations.Integrations,
	logger *zap.Logger,
	parserType integrations.IntegrationType,
) {
	hold, preDispatch := parserClientBrakes(parser, logger, parserType)
	if cfg != nil {
		cfg.HoldClientWrites = hold
		cfg.PreDispatchPause = preDispatch
	}
	if sess != nil {
		sess.ClientWritesHeld = hold
	}
}

// parserClientBrakes resolves the two client-direction brakes a parser
// may ask the relay for: a client write hold
// ([relay.Config.HoldClientWrites]) and a pre-dispatch pause
// ([relay.Config.PreDispatchPause]).
//
// Extracted for the same reason shouldRecordViaSupervisor was: written
// inline, the rule is untestable, and an inline probe that is simply
// never called compiles, passes every test, and silently leaves the
// feature switched off. That is not hypothetical — this is the second
// brake to be wired here, and the first review of the hold caught
// exactly that: the parser declared WantsClientWriteHold, the session
// field existed, the relay implemented the hold, and the one line
// connecting them was missing. Every test still passed, because they
// all built relay.Config themselves.
//
// Both probes are duck-typed rather than added to IntegrationsV2 so a
// parser can opt in without every other implementation being touched.
//
// The two are mutually exclusive, and the hold wins. Pre-dispatch
// routes the client's first chunk through the pause stash, which
// bypasses the hold's byte accounting entirely, and its resume handler
// acks OK while leaving the hold armed — the parser would believe the
// connection resumed while every client byte was still being swallowed.
// relay.Run refuses the combination too; this is the earlier, louder
// half, where the parser can still be named.
func parserClientBrakes(parser integrations.Integrations, logger *zap.Logger, parserType integrations.IntegrationType) (holdClientWrites, preDispatchPause bool) {
	if hp, ok := parser.(interface{ WantsClientWriteHold() bool }); ok {
		holdClientWrites = hp.WantsClientWriteHold()
	}
	if pp, ok := parser.(interface{ WantsPreDispatchPause() bool }); ok {
		preDispatchPause = pp.WantsPreDispatchPause()
	}
	if holdClientWrites && preDispatchPause {
		if logger != nil {
			logger.Error("parser asked for both a client write hold and a pre-dispatch pause; using the hold",
				zap.String("parser", string(parserType)),
				zap.String("next_step", "implement WantsClientWriteHold or WantsPreDispatchPause, not both — the hold subsumes pre-dispatch for the client direction"),
			)
		}
		preDispatchPause = false
	}
	return holdClientWrites, preDispatchPause
}

func parserCanResyncAfterGap(parser integrations.Integrations) bool {
	gr, ok := parser.(integrations.GapResyncCapable)
	return ok && gr.CanResyncAfterGap()
}

// applyEndAtHole has the relay end a direction at its capture hole, and say so
// on the session (Session.MarkEndedAtHole), for a parser that asks for it
// (integrations.EndAtHoleCapable) and cannot re-align after a hole: cfg's
// ParserCanResyncAfterGap is already set. A parser that re-aligns is fed the
// bytes after the hole, so it has no hole to end at.
//
// It is one function with the relay's and the session's halves for the reason
// applyClientBrakes is: an EndAtHole wired to anything but the session leaves
// the parser an end it cannot tell from the connection's, and one never wired
// leaves it waiting at the hole, with no test failing for either unless the
// production path is driven.
func applyEndAtHole(cfg *relay.Config, sess *supervisor.Session, parser integrations.Integrations) {
	if cfg == nil || sess == nil || cfg.ParserCanResyncAfterGap || !parserCanEndAtHole(parser) {
		return
	}
	cfg.EndAtHole = sess.MarkEndedAtHole
}

// parserCanEndAtHole reports whether parser asks for a direction that lost a
// chunk to be ended at the hole (integrations.EndAtHoleCapable). Absent the
// capability the answer is false: a parser that has not said it tells a
// hole's end from the connection's would record what the hole cut as though
// the connection had closed there.
func parserCanEndAtHole(parser integrations.Integrations) bool {
	ep, ok := parser.(integrations.EndAtHoleCapable)
	return ok && ep.CanEndAtHole()
}

// connIsUnconditionalPassThroughSkip reports whether parserType honours
// PassThroughPorts/PassThroughHosts (HTTP/1.1, HTTP/2, gRPC) and an explicit
// PassThroughPorts rule unconditionally skips every call to dstConn's
// destination (empty Path and Method with Mode == PassThroughSkip) with no
// non-skip rule in either list that could apply to this port.
func connIsUnconditionalPassThroughSkip(opts models.OutgoingOptions, dstConn net.Conn, parserType integrations.IntegrationType) bool {
	switch parserType {
	case integrations.HTTP, integrations.HTTP2, integrations.GRPC:
	default:
		return false
	}
	if len(opts.PassThroughPorts) == 0 {
		return false
	}
	var port uint32
	var host string
	if opts.DstCfg != nil {
		port = uint32(opts.DstCfg.Port)
		host = opts.DstCfg.Addr
		if h, p, err := net.SplitHostPort(host); err == nil {
			host = h
			if port == 0 {
				if n, err := strconv.Atoi(p); err == nil && n > 0 {
					port = uint32(n)
				}
			}
		}
	}
	if dstConn != nil && dstConn.RemoteAddr() != nil {
		if h, p, err := net.SplitHostPort(dstConn.RemoteAddr().String()); err == nil {
			if host == "" {
				host = h
			}
			if port == 0 {
				if n, err := strconv.Atoi(p); err == nil && n > 0 {
					port = uint32(n)
				}
			}
		}
	}
	for _, list := range [][]models.PassThroughRule{opts.PassThroughPorts, opts.PassThroughHosts} {
		for _, r := range list {
			// Pure built-in disable markers ({id, mode: off}) only toggle
			// built-in telemetry defaults and do not override explicit port skip rules.
			if r.ID != "" && r.Mode == models.PassThroughOff && r.Port == 0 && r.Host == "" && r.Path == "" && r.Method == "" {
				continue
			}
			if r.Mode != models.PassThroughSkip && (r.Port == 0 || r.Port == port) {
				return false
			}
		}
	}
	hasUnconditionalSkip := false
	for _, r := range opts.PassThroughPorts {
		if r.Port == 0 && r.Host == "" {
			continue
		}
		if r.Port != 0 && r.Port != port {
			continue
		}
		if r.Host != "" && !strings.EqualFold(r.Host, host) {
			continue
		}
		if r.Mode == models.PassThroughSkip && r.Path == "" && r.Method == "" {
			hasUnconditionalSkip = true
		}
	}
	return hasUnconditionalSkip
}

// retiredNextStep is the next step of the "parser retired" warning. It says
// user traffic is unaffected only when the relay was not holding the
// connection's bytes for the parser as it retired (Relay.HeldAtParserEnd):
// a held connection forwarded nothing while the parser was stuck -- a hung
// parser's hang budget -- so the application may have seen it stall or time
// out, though the relay releases the hold as the parser goes.
func retiredNextStep(held bool) string {
	const rest = "no further mock can be captured on this connection. From here on, every test case recorded while this connection carries traffic is left out of the recording rather than saved without its mocks: all of them, not only the ones that used this connection. Re-run with --debug for the underlying error. If this repeats, set KEPLOY_DISABLE_PARSING=1 to disable record parsing entirely (raw passthrough)"
	if held {
		return "user traffic on this connection WAS AFFECTED: keploy held its bytes for the parser until the parser stopped, so the application may have seen it stall or time out; the relay has released them and forwards raw bytes from here, but " + rest
	}
	return "user traffic is unaffected — the relay keeps forwarding raw bytes — but " + rest
}
