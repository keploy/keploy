package supervisor

import (
	"context"
	"net"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/directive"
	"go.keploy.io/server/v3/pkg/agent/proxy/fakeconn"
	syncMock "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
)

// PostRecordHook is invoked after a shared parser produces a mock and before
// the mock is handed off for storage. Wrapper parsers (for example an
// enterprise SQS parser that delegates recording to the OSS HTTP parser) use
// this hook to annotate or reshape the mock without teaching the shared
// parser about downstream protocols.
//
// Call Session.AddPostRecordHook rather than assigning to OnMockRecorded
// directly — the helper preserves any hook already installed by an outer
// parser, which is the usual chaining contract.
type PostRecordHook func(*models.Mock)

// Session bundles every resource a parser needs during record mode under
// the new split-ownership architecture. It is the successor to
// integrations.RecordSession and is a strict superset of that type's
// surface so parser migration is mechanical.
//
// The fields divide into three layers:
//
//  1. The new FakeConn-based I/O path (ClientStream, DestStream, Directives,
//     Acks, Mocks, ClientConnID, DestConnID, Opts, Logger, Ctx). Every
//     migrated parser should read exclusively from these.
//
//  2. Backward-compatibility fields retained only until every parser is
//     ported (Ingress, Egress, TLSUpgrader, ErrGroup). The shim that
//     feeds the old parsers into the new proxy populates these; new
//     parsers must not read them.
//
//  3. Hook surface (OnMockRecorded) shared across generations.
//
// Session carries modest internal bookkeeping (incomplete-mock flag,
// post-record hook chain mutex) used by the EmitMock / MarkMock*
// helpers. Methods on *Session are safe for concurrent use.
type Session struct {
	// --- New architecture ---

	// ClientStream is the read-only view of bytes the real client sent.
	// The relay tees each chunk of client→server traffic onto its channel.
	ClientStream *fakeconn.FakeConn

	// DestStream is the read-only view of bytes the real destination sent.
	// The relay tees each chunk of server→client traffic onto its channel.
	DestStream *fakeconn.FakeConn

	// Order says how far the producer has put each stream in capture order
	// (StreamedBefore). Set by the producer that numbers the chunks
	// (fakeconn.Chunk.ConnSeq) and knows what it captured and has not handed
	// on: the relay, which owns the capture order (relay.Relay.StreamedBefore).
	// nil when the producer cannot say. A parser then holds what only the order
	// proves: the MySQL recorder records an answer of several chunks once the
	// client's next command, or its stream's end, shows that no command was
	// sent before it.
	// A chunk captured before seq that the producer finds it lost never comes,
	// and ok alone does not say so: the producer calls MarkCaptureLoss and
	// MarkMockIncomplete before it answers, each time it is asked.
	Order func(dir fakeconn.Direction, seq uint32) (end int64, ok bool, changed <-chan struct{})

	// Directives is the parser's send channel for control messages to
	// the relay/supervisor (TLS upgrade, abort, finalize, pause/resume).
	Directives chan<- directive.Directive

	// Acks is the parser's receive channel for directive acknowledgements.
	Acks <-chan directive.Ack

	// Mocks is the mock-sink channel. Parsers should call EmitMock
	// rather than sending here directly so the incomplete-mock gate
	// and the post-record hook chain run consistently.
	Mocks chan<- *models.Mock

	// Logger is pre-configured with connection-scoped fields
	// (client conn ID, dest conn ID, addresses).
	Logger *zap.Logger

	// Ctx is the supervisor-managed lifetime for this parser run. It
	// is cancelled on outer cancel, hang, panic, or mem-cap. The
	// supervisor overwrites this field with its derived context
	// before invoking the parser; callers should not set it.
	Ctx context.Context

	// ClientConnID identifies the client connection for logging and
	// mock grouping. Carried into emitted mocks as ConnectionID.
	ClientConnID string

	// DestConnID identifies the destination connection for logging.
	DestConnID string

	// Opts carries protocol-specific options (bypass rules, passwords,
	// TLS keys, noise config, etc.).
	Opts models.OutgoingOptions

	// ClientWritesHeld reports that the relay behind this session armed
	// a client write hold (relay.Config.HoldClientWrites), so nothing
	// the client sends reaches the real destination until the parser
	// ends the hold — with directive.ReleaseClient, or with a
	// directive.UpgradeTLS carrying a ClientFlushBytes count.
	//
	// The dispatcher sets it from the same capability probe that arms
	// the hold, so a parser can tell "I asked for a hold" from "a hold
	// is actually in place". Those differ: an observe-only proxyless
	// capture has no relay to hold anything, and a parser that assumed
	// otherwise would send a release that nobody answers and block on
	// the ack forever. False on every path that does not hold, which
	// is every path today except MySQL under the V2 relay.
	ClientWritesHeld bool

	// JoinedMidConnection reports that this capture of the connection began
	// after the connection was established: the agent started, or restarted,
	// or a TLS hook attached, while the connection was open, so a request in
	// flight then was not captured and its answer may start the server
	// stream. The producer sets it once, when it makes the session, from what
	// it saw: false when it saw the connection open (the relay, which carries
	// a connection from its first byte, never sets it), true otherwise.
	// Session.NextRequest reports the server bytes it drops as the answer to
	// a request the capture does not have only when it is set. A producer
	// that sets it ends the server stream (closes DestStream's channel) as
	// the connection ends and as Ctx does: a parser that has not read that
	// stream past its start waits on it as it returns (EndExchanges). In
	// proxy mode every session's stream ends so: the relay ends it with the
	// connection and with the recording's context, which Ctx derives from,
	// and the supervisor closes it as it cancels Ctx on its own (a hang, the
	// memory cap).
	JoinedMidConnection bool

	// RouteMocksViaSyncMock, when true, makes EmitMock deliver the
	// mock via the package-singleton syncMock.SyncMockManager
	// (AddMock) instead of directly sending on s.Mocks. Production
	// recordViaSupervisor sets this to true so the V2 path gets the
	// same firstReqSeen session-window buffering, lifetime
	// derivation, and drop accounting that legacy parsers enjoy —
	// without it, V2-recorded mocks captured before the first app
	// test request fall outside the session window and are lost at
	// replay.
	//
	// Tests that wire a bare mocks channel and want to observe the
	// emitted mocks directly should leave this false (default) so
	// the direct-channel fallback below still fires. The two paths
	// both run the OnMockRecorded hook chain and the ClientConnID
	// / monotonic-timestamp normalisation — they only differ on the
	// final handoff.
	RouteMocksViaSyncMock bool
	// peerEnds: how each side of the connection ended, which ended first
	// (MarkPeerEndedBy; peerEndFirstShift), and whether that first end
	// records no fault (EndFollowedStop); whether the server spoke unasked
	// before the current request (ServerSpokeUnasked); whether the
	// destination's stream ended where the client stopped taking it
	// (endedWhereClientStoppedBit); whether the client had ended its side
	// before the destination's end reached it (ClientEndedBeforeDest); from
	// endedWithConnectionShift, one bit per fakeconn.Direction: that stream
	// ended because its connection did (MarkEndedWithConnection); from
	// clientEndShift, which end that records no fault the client's own end
	// was, first or not (ClientEndNoFault); captureLossBit and
	// losslessRelayBit for per-connection capture-loss and relay provenance
	// (MarkCaptureLoss, MarkLosslessRelay); and, from clientEndErrnoShift,
	// the errno the client's socket gave after the relay was done with it
	// (MarkClientEndError). Internal; one word here, in the padding after
	// the bools, so a Session stays in its size class with clientStopped.
	peerEnds atomic.Uint32

	// --- Backward-compatibility (populated by the migration shim) ---

	// Ingress is the legacy client-side net.Conn handle. nil on the
	// new code path; parsers on the new path must not use it.
	Ingress net.Conn

	// Egress is the legacy destination-side net.Conn handle. nil on
	// the new code path; parsers on the new path must not use it.
	Egress net.Conn

	// TLSUpgrader is the legacy mid-stream TLS upgrade API. On the
	// new code path, parsers send directive.KindUpgradeTLS instead.
	// Retained until every parser is migrated.
	TLSUpgrader models.TLSUpgrader

	// ErrGroup is the legacy parser-goroutine accounting. New parsers
	// use Supervisor.RegisterGoroutine. Deprecated; remove after
	// migration.
	ErrGroup *errgroup.Group

	// --- Hook surface ---

	// OnMockRecorded runs against each newly created mock before it is
	// stored. Wrapper parsers use AddPostRecordHook to chain hooks
	// front-of-chain so an outer hook's annotations are preserved.
	OnMockRecorded PostRecordHook

	// OnPendingCleared is called by EmitMock after a successful
	// emit so the supervisor can release "pending work" state — the
	// parser has visibly made progress on the request in flight.
	// Typically wired to supervisor.ClearPendingWork by the dispatcher.
	// Nil is safe.
	OnPendingCleared func()

	// SuspendWatchdog, when non-nil, permanently disarms the hang
	// watchdog for this connection. A parser calls it once it identifies
	// the in-flight request as a long-poll (e.g. an async httpPoll lane):
	// such a request holds the connection open with no byte progress for
	// far longer than the hang budget, which the watchdog would otherwise
	// abort as a hang (falling through to passthrough and losing the
	// mock). Typically wired to supervisor.SuspendWatchdog by the
	// dispatcher. Nil is safe.
	SuspendWatchdog func()

	// OnStop, when non-nil, is told the session's stop instant (StoppedAt)
	// once, by the StoppedAt call that reads it from the clock, before that
	// call returns. That call is made by whatever stops the connection's
	// recording first, as it happens: the parser as it reports the exchange
	// it stops on (ReportStoppedOn), the supervisor as it learns that the
	// parser panicked or returned with an error, the dispatcher's abort as it
	// pauses the capture of a parser it retires, or the relay at a capture
	// hole. The dispatcher opens the span of what the connection carries from
	// the stop on here (syncMock.UnrecordedConn), so the span is open from the
	// moment the stop is stamped, before any of those logs it: a test case
	// checked from then on overlaps it. It runs on the goroutine of the event
	// that stamped the stop, so it must not block, and must not call
	// StoppedAt; the dispatcher's takes only its connection's ledger lock
	// (pkg/agent/proxy's parserReads), which is held for a bounded time: to
	// open a span, or, once, while the parser's return records the spans of
	// what it never read.
	// Set it before the parser runs.
	OnStop func(at time.Time)

	// RecordingDone is closed once the recording this connection is captured
	// for stops: the dispatcher sets it to the Done channel of the recording's
	// context. It is not the parser's lifetime (Ctx), which also ends when
	// the parser is retired. It is read through RecordingStopping, the rule.
	// nil: the session is not told when its recording stops, and
	// RecordingStopping is false. Set it before the parser runs.
	RecordingDone <-chan struct{}

	// Mgr is the per-session sync-mock manager EmitMock routes through when
	// RouteMocksViaSyncMock is set. Lets a multi-app caller give each app its
	// own manager (so the V2 emit path is per-app, matching the legacy
	// parsers). nil ⇒ the package-global manager (single-session default).
	// Session.manager is that rule: the session reads its manager only
	// through it, never through Mgr directly.
	Mgr *syncMock.SyncMockManager

	// Orphans, when set, receives the spans this connection could not record
	// (RecordOrphanWindow, OpenOrphanWindow) instead of Mgr. A caller whose
	// test cases are checked against spans kept elsewhere sets it: a DaemonSet
	// agent keeps them per pod, since its test cases can only ride their own
	// pod's connections. nil ⇒ Mgr, as before.
	Orphans OrphanSpans

	// --- Internal bookkeeping ---

	// exchanges is NextRequest's state.
	exchanges exchanges
	// stops is how the connection stopped being recorded before its end:
	// when (StoppedAt), and at which capture holes its streams ended
	// (MarkEndedAtHole). nil until the first of those. Out of line, since only
	// a connection whose recording stops early (a hole, the parser's stop, its
	// death or its retirement) has any, so a Session stays in its size class.
	stops atomic.Pointer[sessionStops]
	// emitMu guards OnMockRecorded's chain (AddMockHook, EmitMock) and
	// order (enforceReqMonotonic, countClampedOut), each taken alone, never
	// one inside the other. One mutex for both keeps a Session in its size
	// class.
	emitMu sync.Mutex
	// order is what enforceReqMonotonic keeps of the mocks emitted on this
	// session: nil until the first one with a request stamp. Out of line, so
	// a connection that records nothing pays nothing for it and a Session
	// stays in its size class.
	order *emitOrder

	// incomplete is the incomplete-mock flag (MarkMockIncomplete): nil while
	// it is clear, else why it was set, the first reason since it was last
	// cleared, or the retirement's, which replaces it (retire). The reason is
	// the flag, one atomic: whoever takes the flag (TakeMockIncomplete) takes
	// the reason that set it, and a mark that lands while the flag is being
	// taken is either taken with it or left set for the next mock, never
	// lost. A retired parser's mark (retire) is set for good: taking it
	// leaves it set, and nothing clears it.
	incomplete atomic.Pointer[incompleteMark]

	// progressed notes that the parser made progress on what it has read
	// since the supervisor's last look (handedOver, taken by takeHandedOver).
	// Its own atomic, never a bit in peerEnds, so peer-end marks and
	// progress can never share a bit.
	progressed atomic.Bool

	// passThroughFlags packs wholeConnSkip (bit 0) and currentCallSkipped (bit 1)
	// into the 4 padding bytes after progressed so Session stays in the 640 B
	// size class.
	passThroughFlags atomic.Uint32

	// retired is the supervisor's, closed as it retires the parser (Retired);
	// Supervisor.Run sets it before the parser runs.
	retired <-chan struct{}
}

// sessionStops is what a Session keeps, out of line, of how the connection
// stopped being recorded before its end (Session.stops).
type sessionStops struct {
	// endedAtHole, per fakeconn.Direction: that stream ended at a capture
	// hole, and why (MarkEndedAtHole). nil while it has not.
	endedAtHole [2]atomic.Pointer[string]
	// at is the instant the connection stopped being recorded (StoppedAt), in
	// Unix nanoseconds: 0 until StoppedAt first reads the clock. The call
	// that stores it tells OnStop.
	at atomic.Int64
	// clientEndAt is the wall-clock UnixNano captured when MarkPeerEndedBy
	// first marked the client's end (FromClient) as EndAtStop or EndAtExit,
	// published before peerEnds records FromClient so readers of
	// ClientEndNoFault observe it race-free. Kept out of line here so Session
	// stays in the 640 B size class.
	clientEndAt atomic.Int64
	// stopBegunAt, when installed via SetStopBegunAt, returns the capture-clock
	// instant at which the recording began stopping even before
	// SyncMockManager.NoteStop fires (for example during a DaemonSet stop
	// drain while parsers stay open to finish pre-stop calls). Kept out of
	// line here so Session stays in the 640 B size class and sessions that
	// never call SetStopBegunAt pay zero allocation.
	stopBegunAt atomic.Pointer[func() time.Time]
	// openHTTPObserver, when installed via SetOpenHTTPObserver, receives
	// register/unregister callbacks from the HTTP/1.1 V2 recorder when a
	// response head becomes whole and when that exchange finishes. Stored out
	// of line here so Session stays in the 640 B size class and typed as any
	// to avoid a supervisor -> integrations/http import cycle.
	openHTTPObserver atomic.Pointer[any]
}

// madeStops is the session's sessionStops, made by the first call that needs
// it; every call gets the same one.
func (s *Session) madeStops() *sessionStops {
	if p := s.stops.Load(); p != nil {
		return p
	}
	s.stops.CompareAndSwap(nil, new(sessionStops))
	return s.stops.Load()
}

// Retired is closed once the supervisor running this session's parser retires
// it: a hang, a panic, the memory cap, an error the parser returned, or, at the
// recording's stop, no progress for its fold window once it has read its
// streams to their end (Config.FoldWindow), or the stop's own deadline where
// its caller set one (Supervisor.Run). From then on nothing the parser records
// is kept. Unlike Ctx, which the recording's stop ends as well, it says the
// parser itself is done: a parser that still reads, at the stop, what was
// captured before it waits on what that needs (a TLS connection's greeting,
// say) until this is closed, never longer. nil, never closed, for a session no
// supervisor runs. Nil-safe.
func (s *Session) Retired() <-chan struct{} {
	if s == nil {
		return nil
	}
	return s.retired
}

// AddPostRecordHook adds h to the front of the session's post-record chain
// so h runs before any previously-installed hook. The previously-installed
// hook (if any) then observes the mock already annotated by h and can layer
// its own annotations on top without clobbering them.
//
// Calling with a nil hook, or on a nil *Session, is a no-op. Making
// the nil-receiver case safe lets defensive call sites drop their own nil
// guard before invoking AddPostRecordHook.
func (s *Session) AddPostRecordHook(h PostRecordHook) {
	if s == nil || h == nil {
		return
	}
	s.emitMu.Lock()
	defer s.emitMu.Unlock()
	prev := s.OnMockRecorded
	if prev == nil {
		s.OnMockRecorded = h
		return
	}
	s.OnMockRecorded = func(m *models.Mock) {
		h(m)
		prev(m)
	}
}

// MarkMockIncomplete sets the session's incomplete-mock flag. The next mock
// EmitMock is handed, or a parser checks the flag for itself, is left out
// and reported (LeaveOutIfIncomplete, ReportLeftOut): its exchange as one the
// connection could not record (RecordOrphanWindow), a count for the
// recording's summary, and a log line, WARN rate-limited, with reason. The
// forward path is unaffected: only mock recording is.
//
// The relay calls this when it gates a chunk at the tee; parsers call
// it when they cannot continue decoding a mock cleanly. Safe to call
// repeatedly: while the flag is set, further calls are no-ops, and the
// reason kept is the first. Each call that sets the flag logs its reason at
// Debug.
//
// The flag leaves out whichever mock is emitted next. A parser that knows
// which exchange it cannot record reports that exchange instead, with
// ReportLeftOut(m, reason), m a minimal mock of it (its Kind and times), and
// leaves the flag alone: marking it here leaves out the next mock it emits,
// which may be a healthy one. ReportLeftOut records the exchange's span,
// counts it, logs the rate-limited WARN and clears pending work, and does not
// touch the flag. RecordOrphanWindow alone records only the span: nothing
// counts the loss or says why it happened, so a parser that leaves out an
// exchange of a connection it goes on recording reports it with ReportLeftOut,
// as the MySQL recorder's leaveOut does, and one that returns on the exchange
// reports it with ReportStoppedOn.
func (s *Session) MarkMockIncomplete(reason string) {
	if s == nil {
		return
	}
	// The relay calls this for every chunk it drops, so the usual call finds
	// the flag set already and must cost nothing: return before anything is
	// allocated. Only a call that may set the flag puts its mark on the heap.
	if s.incomplete.Load() != nil {
		return
	}
	if s.incomplete.CompareAndSwap(nil, &incompleteMark{reason: reason}) && s.Logger != nil {
		s.Logger.Debug("mock marked incomplete", zap.String("reason", reason), zap.String("connID", s.ClientConnID))
	}
}

// MarkEndedWithConnection says dir's stream ended because its connection did,
// with every byte the capture was handed for it: not at a hole, and not because
// the capture stopped (the recording ended) while the connection carried on.
// The caller calls it before it ends the stream (closes its chunk channel), so
// a parser that reaches the end of the stream sees it. It is tied to the end of
// the stream, the one place a parser that runs behind its capture can be sure
// of (unlike MarkMockIncomplete, which voids whichever mock is emitted next).
//
// It lets a parser of an observe-only capture (OutgoingOptions.SkipTLSMITM: a
// DaemonSet's), which carries the bytes the client read and nothing else,
// record a message its stream ends in the middle of as the client had it: the
// client read that much and closed the connection. Without it the end is not
// known to be the client's (the rest may have been lost, or never captured),
// and such a message is not recorded. Nil-safe.
func (s *Session) MarkEndedWithConnection(dir fakeconn.Direction) {
	if s == nil {
		return
	}
	// A direction past FromDest sets a bit EndedWithConnection never reads,
	// or none.
	s.peerEnds.Or(1 << (endedWithConnectionShift + uint32(dir)))
}

// EndedWithConnection reports whether dir's stream ended because its
// connection did (MarkEndedWithConnection). Nil-safe.
func (s *Session) EndedWithConnection(dir fakeconn.Direction) bool {
	if s == nil || dir > fakeconn.FromDest {
		return false
	}
	return s.peerEnds.Load()&(1<<(endedWithConnectionShift+uint32(dir))) != 0
}

// MarkEndedWhereClientStopped says the destination's stream ended where the
// client stopped taking it: a chunk was written to the client once a look had
// found its FIN at the proxy's socket, and the connection then closed with
// nothing acknowledged since that look, as it does for a client that closed
// its socket, so the capture gives the parser nothing from there on
// (relay.Config.ClientStopped). A message the stream ends in the middle of was
// cut there by the client's close, not by the destination. It says nothing
// exact of how much of the stream the application read: the stream before the
// cut can hold bytes the client's stack never took (written while its FIN was
// still on its way to the proxy) and bytes its stack took that the application
// never read, and a half-closed client that reset before its acknowledgement
// went out may have read some of what was cut. The caller calls it before the
// stream ends, so a parser that reaches the end sees it. Nil-safe.
func (s *Session) MarkEndedWhereClientStopped() {
	if s == nil {
		return
	}
	s.peerEnds.Or(endedWhereClientStoppedBit)
}

// EndedWhereClientStopped reports whether the destination's stream ended where
// the client stopped taking it (MarkEndedWhereClientStopped). Nil-safe.
func (s *Session) EndedWhereClientStopped() bool {
	return s != nil && s.peerEnds.Load()&endedWhereClientStoppedBit != 0
}

// MarkClientEndedBeforeDest says the client had ended its side of the
// connection (its FIN in, or the connection reset) before the destination's end
// reached it: a look at the proxy's end of the client connection, taken as the
// relay read the destination's end and before it forwarded it, found it so
// (relay.Config.ClientEndedBeforeDest). The client's end then came first,
// whichever of the two ends the relay read first: a destination that closes on
// its own as the client closes can have its close read first on a busy host.
// The caller calls it before the stream ends, so a parser that reaches the end
// sees it. Nil-safe.
func (s *Session) MarkClientEndedBeforeDest() {
	if s == nil {
		return
	}
	s.peerEnds.Or(clientEndedBeforeDestBit)
}

// ClientEndedBeforeDest reports whether the client had ended its side before
// the destination's end reached it (MarkClientEndedBeforeDest). False where the
// relay cannot look at the client's socket (off Linux), and where the
// destination's end was never read. Nil-safe.
func (s *Session) ClientEndedBeforeDest() bool {
	return s != nil && s.peerEnds.Load()&clientEndedBeforeDestBit != 0
}

// StreamedBefore reports whether every chunk of dir captured before the chunk
// numbered seq (fakeconn.Chunk.CapturedBefore), a number its producer gave on
// this connection, has gone on dir's stream, or never will (Order): end is then
// how far into the stream they all are, in the bytes FakeConn.Consumed counts,
// and ok is true. While one may still go on it, ok is false and changed is
// closed once that may have changed with nothing more on the stream. A
// parser that reads the two streams apart, and has read dir's stream through
// end, has seen every chunk of it captured before seq: none that comes after
// that on it was. ok and changed are both unset when the producer cannot say
// (no Order). Nil-safe.
func (s *Session) StreamedBefore(dir fakeconn.Direction, seq uint32) (end int64, ok bool, changed <-chan struct{}) {
	if s == nil || s.Order == nil {
		return 0, false, nil
	}
	return s.Order(dir, seq)
}

// PeerEnd is how one side of a connection ended its side, as the relay's
// read of it found.
type PeerEnd uint32

const (
	// PeerOpen: the side has not ended its side, or the relay ended the
	// read itself (the recording's stop, the other side's teardown).
	PeerOpen PeerEnd = iota
	// PeerClosed: the side sent its FIN.
	PeerClosed
	// PeerReset: the side reset the connection.
	PeerReset
)

// peerEndFirstShift: peerEnds holds each direction's PeerEnd in two bits
// (FromClient's in bits 0-1, FromDest's in bits 2-3), and, from this bit, the
// direction whose side ended first, plus one (0: neither has).
const peerEndFirstShift = 4

// endedWithConnectionShift: peerEnds holds, from this bit, one bit per
// fakeconn.Direction (MarkEndedWithConnection), past every PeerEnd bit.
const endedWithConnectionShift = 16

// spokeUnaskedBit, in peerEnds, past the first ender's two bits:
// ServerSpokeUnasked. Unlike the bits before it, it holds for one exchange:
// NextRequest clears it.
const spokeUnaskedBit = 1 << (peerEndFirstShift + 2)

// endFollowedStopBit, in peerEnds, after spokeUnaskedBit: EndFollowedStop.
const endFollowedStopBit = 1 << (peerEndFirstShift + 3)

// endedWhereClientStoppedBit, in peerEnds, after endFollowedStopBit:
// EndedWhereClientStopped.
const endedWhereClientStoppedBit = 1 << (peerEndFirstShift + 4)

// clientEndedBeforeDestBit, in peerEnds, after endedWhereClientStoppedBit:
// ClientEndedBeforeDest.
const clientEndedBeforeDestBit = 1 << (peerEndFirstShift + 5)

// captureLossBit, in peerEnds, after clientEndedBeforeDestBit: the producer
// observed per-connection capture loss on this connection (such as a relay tee
// capture desync on either direction, a TCP copied_seq byte gap, or a capture
// hole).
const captureLossBit = 1 << (peerEndFirstShift + 6)

// losslessRelayBit, in peerEnds, after captureLossBit: the producer is a
// forwarding relay whose transport delivers traffic losslessly unless
// captureLossBit is explicitly set (e.g. a tee drop).
const losslessRelayBit = 1 << (peerEndFirstShift + 7)

// MarkCaptureLoss records that the producer observed per-connection capture
// loss on this connection (e.g. a relay tee desync on either direction, a TCP
// copied_seq byte gap, or a capture hole). Unlike an agent-wide hook-loss
// counter, this flag is scoped strictly to this connection. Nil-safe.
func (s *Session) MarkCaptureLoss() {
	if s == nil {
		return
	}
	s.peerEnds.Or(captureLossBit)
}

// HasCaptureLoss reports whether the producer recorded per-connection capture
// loss on this connection (MarkCaptureLoss). Nil-safe.
func (s *Session) HasCaptureLoss() bool {
	return s != nil && s.peerEnds.Load()&captureLossBit != 0
}

// MarkLosslessRelay records that this session is fed by a forwarding relay
// that does not silently drop responses (any tee-level capture drop on this
// connection still calls MarkCaptureLoss). Nil-safe.
func (s *Session) MarkLosslessRelay() {
	if s == nil {
		return
	}
	s.peerEnds.Or(losslessRelayBit)
}

// IsLosslessRelay reports whether this session was marked by a lossless relay
// producer (MarkLosslessRelay). Nil-safe.
func (s *Session) IsLosslessRelay() bool {
	return s != nil && s.peerEnds.Load()&losslessRelayBit != 0
}

// EndFollowedStop reports whether the first end of the connection
// (FirstPeerEnded) was the application's stop, which records no fault
// (MarkPeerEndedBy; ClientEndNoFault says which, of the client's end): read
// after the recording's
// stop had begun (keploy stops the application only once it has told the
// agent), the client's end as its process exited, or the client's end where
// the hooks cannot say how the application released it (the proxy's
// peerEndMarker).
// The call it had in flight ended in no fault of the upstream's or the
// application's. An end read before the stop began while the client's process
// ran on (the application's own timeout, the upstream's reset) is not one,
// however late the stop. Nil-safe.
func (s *Session) EndFollowedStop() bool {
	return s != nil && s.peerEnds.Load()&endFollowedStopBit != 0
}

// NoFaultEnd is which end that records no fault an end of a connection was
// (MarkPeerEndedBy, ClientEndNoFault), as the relay read it.
type NoFaultEnd uint32

const (
	// EndMayBeFault: the end is none of the ones below (the application's
	// giving up, the upstream's fault), or none has come.
	EndMayBeFault NoFaultEnd = iota
	// EndAtStop: an end read once the recording's stop had begun.
	EndAtStop
	// EndAtExit: the client's end as its process exited on its own, ended
	// by no signal (agent.AppConnEnd).
	EndAtExit
	// EndUnjudged: the client's end where the hooks make no record of how
	// the application releases its connections (not an agent.ConnEndInfo:
	// the macOS and Windows hooks). Nothing tells its giving up from its
	// process's exit, so no fault is recorded, and nothing tells an answer
	// it had whole from one it closed partway through.
	EndUnjudged
)

// clientEndShift: peerEnds holds, from this bit, the client's own end's
// NoFaultEnd in two bits, past MarkEndedWithConnection's bits.
const clientEndShift = endedWithConnectionShift + 2

// ClientEndNoFault reports which end that records no fault the client's own
// end was (MarkPeerEndedBy, FromClient), whether or not it was the
// connection's first: EndMayBeFault where it may be a fault, and while the
// relay has not read it (PeerEnded(FromClient) is PeerOpen). A call the client
// stopped taking is the client's to judge, by its own end, whichever end the
// relay read first: an upstream that closes once it has sent its last bytes
// (keep-alives off) closes on its own, and its forwarder can read that close
// before the client's forwarder reads the client's FIN, which came before it.
// Nil-safe.
func (s *Session) ClientEndNoFault() NoFaultEnd {
	if s == nil {
		return EndMayBeFault
	}
	return NoFaultEnd(s.peerEnds.Load() >> clientEndShift & 3)
}

// ServerSpokeUnasked reports whether the server sent bytes that answer no
// request before the current request's first chunk was captured: the floor
// the request set (NextRequest) dropped a run of the server's stream that is
// not an answer the capture lacks (dropped). An HTTP server's 408, or its
// close after one, on a keep-alive connection that idled out as the client
// sent this request is such a run. An end of the connection that follows,
// with no answer to the request, is the server's idle close, not its answer.
// It is set as the parser reads the server's stream for the request, and
// cleared as the parser starts the next one. Nil-safe.
func (s *Session) ServerSpokeUnasked() bool {
	return s != nil && s.peerEnds.Load()&spokeUnaskedBit != 0
}

// MarkPeerEnded says dir's side of the connection ended, by a reset or by a FIN
// (PeerReset, PeerClosed), as the relay's read of it found
// (relay.Config.PeerEnded): the client's for FromClient,
// the destination's for FromDest. The first mark of a direction is kept, and
// so is which direction was marked first: the side that ended the exchange.
// The relay marks it as its read returns, before it forwards the end to the
// other side, so the other side's end, which can come only after, is marked
// after it. The caller marks it before the stream ends, so a parser that
// reaches the end sees it. It marks an end that may be a fault
// (EndMayBeFault): the proxy marks each end with its kind (MarkPeerEndedBy).
// Nil-safe.
func (s *Session) MarkPeerEnded(dir fakeconn.Direction, reset bool) {
	s.MarkPeerEndedBy(dir, reset, EndMayBeFault)
}

// MarkPeerEndedBy is MarkPeerEnded for a relay that knows which end that
// records no fault the end it read is, if it is one (why): the recording's
// stop had begun (EndAtStop: keploy record and keploy mock record tell the
// agent before they stop the application), the client's process was exiting
// as its end was read (EndAtExit), or the hooks cannot say how the client
// released its end (EndUnjudged), as the proxy's peerEndMarker reads it. Such
// an end is not a fault: the first end's says so (EndFollowedStop), and the
// client's, first or not, says which it was (ClientEndNoFault). Nil-safe.
func (s *Session) MarkPeerEndedBy(dir fakeconn.Direction, reset bool, why NoFaultEnd) {
	if s == nil || dir > fakeconn.FromDest {
		return
	}
	end := PeerClosed
	if reset {
		end = PeerReset
	}
	shift := 2 * uint32(dir)
	if dir == fakeconn.FromClient && (why == EndAtStop || why == EndAtExit) && (s.peerEnds.Load()>>shift)&3 == 0 {
		s.madeStops().clientEndAt.CompareAndSwap(0, time.Now().UnixNano())
	}
	for {
		old := s.peerEnds.Load()
		if (old>>shift)&3 != 0 {
			return
		}
		next := old | uint32(end)<<shift
		if dir == fakeconn.FromClient {
			next |= uint32(why) << clientEndShift
		}
		if (old>>peerEndFirstShift)&3 == 0 {
			next |= (uint32(dir) + 1) << peerEndFirstShift
			if why != EndMayBeFault {
				next |= endFollowedStopBit
			}
		}
		if s.peerEnds.CompareAndSwap(old, next) {
			return
		}
	}
}

// ClientEndAt reports the capture instant when MarkPeerEndedBy first marked
// the client's end (FromClient) as EndAtStop or EndAtExit, or the zero time if
// not marked. Nil-safe.
func (s *Session) ClientEndAt() time.Time {
	if s == nil {
		return time.Time{}
	}
	st := s.stops.Load()
	if st == nil {
		return time.Time{}
	}
	ns := st.clientEndAt.Load()
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns)
}

// PeerEnded reports how dir's side of the connection ended (MarkPeerEnded):
// PeerOpen while it has not been marked. Nil-safe.
func (s *Session) PeerEnded(dir fakeconn.Direction) PeerEnd {
	if s == nil || dir > fakeconn.FromDest {
		return PeerOpen
	}
	return PeerEnd(s.peerEnds.Load() >> (2 * uint32(dir)) & 3)
}

// FirstPeerEnded reports which side of the connection ended its side first
// (MarkPeerEnded), and ok false while neither has. Nil-safe.
func (s *Session) FirstPeerEnded() (dir fakeconn.Direction, ok bool) {
	if s == nil {
		return 0, false
	}
	first := (s.peerEnds.Load() >> peerEndFirstShift) & 3
	if first == 0 {
		return 0, false
	}
	return fakeconn.Direction(first - 1), true
}

// MarkEndedAtHole says dir's stream ended at a capture hole: a chunk of it was
// lost, for reason (a relay drop reason, such as relay.DropPerConnCap), and the
// capture delivers nothing after it, while the connection may go on. The stream
// carries every byte captured before the hole. The caller calls it before it
// ends the stream (closes its chunk channel), so a parser that reaches the end
// of the stream sees it. The first reason is kept. Nil-safe.
//
// Like MarkEndedWithConnection, it is tied to the end of the stream, the one
// place a parser that runs behind its capture can be sure of. A mark of the
// incomplete-mock flag (MarkMockIncomplete) is set when the chunk is lost, and
// the parser takes it, or EmitMock does, at its next chunk or mock, which can
// be a full queue of chunks captured before the hole later. The relay calls it
// for a parser that asks for it (relay.Config.EndAtHole,
// integrations.EndAtHoleCapable), and marks no mock incomplete for the hole.
func (s *Session) MarkEndedAtHole(dir fakeconn.Direction, reason string) {
	if s == nil || int(dir) >= len(sessionStops{}.endedAtHole) {
		return
	}
	r := reason
	s.madeStops().endedAtHole[dir].CompareAndSwap(nil, &r)
}

// EndedAtHole reports whether dir's stream ended at a capture hole, and why
// (MarkEndedAtHole). A parser asks it once the stream has ended: an end with no
// hole is the connection's, or the capture's. Nil-safe.
func (s *Session) EndedAtHole(dir fakeconn.Direction) (reason string, ok bool) {
	if s == nil || int(dir) >= len(sessionStops{}.endedAtHole) {
		return "", false
	}
	p := s.stops.Load()
	if p == nil {
		return "", false
	}
	r := p.endedAtHole[dir].Load()
	if r == nil {
		return "", false
	}
	return *r, true
}

// MarkMockComplete clears the incomplete-mock flag, and with it the mark that
// set it. A parser calls it when it ends an exchange it records nothing for (a
// passthrough request, say), so a mark set during that exchange does not leave
// out the next exchange's mock. Idempotent.
//
// It is never called after EmitMock. EmitMock has taken the flag already, so a
// mark set since (by the relay, while EmitMock delivered) is the next mock's:
// clearing it records that mock with nothing reporting it. A parser that drops
// a mock for the flag calls LeaveOutIfIncomplete instead, which reports it.
//
// A retired parser's mark (retire) stays: nothing that parser records after
// its retirement is whole.
func (s *Session) MarkMockComplete() {
	if s == nil {
		return
	}
	for {
		m := s.incomplete.Load()
		if m == nil || m.retired || s.incomplete.CompareAndSwap(m, nil) {
			return
		}
	}
}

// IsMockIncomplete reports whether the session's active mock has been
// marked incomplete. Parsers may use this to short-circuit expensive
// encoding work they know will be dropped. A parser that then drops its
// mock without emitting it must say so: LeaveOutIfIncomplete takes the flag
// and reports the mock in one call. Clearing the flag itself instead
// (MarkMockComplete) loses the mock with nothing reporting it, and loses a
// mark set between the check and the clear as well.
func (s *Session) IsMockIncomplete() bool {
	if s == nil {
		return false
	}
	return s.incomplete.Load() != nil
}

// TakeMockIncomplete takes the incomplete-mock flag: it clears the flag and
// returns the reason that set it, or ok false if the flag was clear. It is one
// atomic step, so a mark set while it runs is either taken with it or left set
// for the next mock, never lost, unlike IsMockIncomplete followed by
// MarkMockComplete.
//
// It is for a parser that decides itself which exchanges a mark hits, instead
// of leaving out the next mock it emits: one that carries several exchanges at
// once on a connection, say, and drops the ones in flight when a chunk was
// lost. Whoever takes the flag takes the duty to report what it leaves out:
// such a parser calls ReportLeftOut once for each exchange it leaves out for
// the mark, passing the reason it took, and emits nothing for it. A retired
// parser's mark (retire) is taken and left set, so each take after it finds it
// again: from its retirement on, nothing the parser has in flight is whole.
// RecordOrphanWindow alone is not enough: it records the span, but nothing
// counts the mock or says why it is missing. A parser that leaves out one mock
// for the flag calls LeaveOutIfIncomplete. Nil-safe.
func (s *Session) TakeMockIncomplete() (reason string, ok bool) {
	// EmitMock takes the flag for every mock, and it is nearly always clear:
	// read it before writing it, so the usual call does not write the word the
	// relay reads on every chunk it drops.
	if s == nil {
		return "", false
	}
	for {
		m := s.incomplete.Load()
		if m == nil {
			return "", false
		}
		// A retired parser's mark is taken and left set: it marks every
		// mock after it (retire).
		if m.retired || s.incomplete.CompareAndSwap(m, nil) {
			return m.reason, true
		}
	}
}

// incompleteMark is a mark of the incomplete-mock flag: why it was set, and
// whether it marks every mock from then on (retire) rather than the next one.
type incompleteMark struct {
	reason  string
	retired bool
}

// leftOutParserHung is the reason a hung parser's mocks are left out from its
// retirement on (retire). The text before its colon is the cause its WARN is
// limited by.
const leftOutParserHung = "parser_hung: the supervisor retired this connection's parser, which made no progress within " +
	"its hang budget with an exchange in hand, and closed its streams under it: what it read of an exchange in " +
	"flight ends where they were closed, not where the exchange did"

// retire marks every mock this session's parser hands over from now on as
// incomplete, for reason: the supervisor calls it as it retires a parser that
// goes on running, before the abort closes the parser's streams (SessionOnAbort).
// A parser reading a closed stream gets fakeconn.ErrClosed once it has taken
// what was delivered before the close, and its context is cancelled only after
// the close: what it then builds of an exchange in flight ends where the
// streams were closed, not where the exchange did. The HTTP/1 recorder takes a
// close-delimited body read up to the close for a whole response, and a parser
// that flushes what it holds once its context ends (EmitMockOnShutdown, which
// skips the context check) records it as well. So the mark is set before the
// close, and for good: EmitMock and EmitMockOnShutdown leave out and report
// each mock after it (LeaveOutIfIncomplete), and a parser that takes the flag
// itself (TakeMockIncomplete) leaves out what it has in flight, each time it
// takes it. MarkMockComplete does not clear it. A mark already set is replaced:
// the retirement leaves out what that mark would have, and every mock after
// it. A Supervisor runs one session once, and retires it at most once. Nil-safe.
func (s *Session) retire(reason string) {
	if s == nil {
		return
	}
	s.incomplete.Store(&incompleteMark{reason: reason, retired: true})
}

// LeaveOutIfIncomplete takes the incomplete-mock flag (TakeMockIncomplete)
// and, if it was set, leaves m out and says so (ReportLeftOut): m's exchange,
// [ReqTimestampMock, ResTimestampMock], is reported as one the connection
// could not record, which leaves out the test cases recorded over it that the
// recording has not saved yet (ReportLeftOut says when one may have been); it
// is counted for the recording's summary and logged with why the flag was set;
// and the session's pending work is cleared, since the parser has consumed its
// input. It reports whether m was left out: the caller must not emit m then. A
// caller that keeps its own spans (Session.Orphans: a DaemonSet agent, per
// pod) checks that pod's test cases against them instead.
//
// EmitMock calls it first, so a parser that emits every mock it builds need
// not. A parser that checks the flag itself, to drop a mock without building
// or emitting it, calls this instead of IsMockIncomplete and
// MarkMockComplete, passing what it knows of the mock: its kind and its
// exchange's times are enough. Its flag is cleared as it is taken, so the
// next mock gets a fresh chance, except on a retired session (retire): its
// mark stays set as it is taken, and leaves out every mock after it too.
//
// A nil m is a no-op that leaves the flag alone, like EmitMock's. Nil-safe.
func (s *Session) LeaveOutIfIncomplete(m *models.Mock) bool {
	if s == nil || m == nil {
		return false
	}
	reason, ok := s.TakeMockIncomplete()
	if !ok {
		return false
	}
	s.ReportLeftOut(m, reason)
	return true
}

// RecordOrphanWindow marks a [start,end] interval over which this connection
// carried an exchange that was not recorded as a mock. It is called for:
//
//   - a hole a parser reports once it knows its width: the mongo/v2 parser's
//     reassembly resync hole (a dropped chunk desyncs the framer, so a message
//     delivered during the hole is never turned into a mock);
//   - every mock the incomplete-mock flag leaves out (LeaveOutIfIncomplete,
//     ReportLeftOut), whatever set the flag: a decode failure, a short or
//     failed write, a chunk the relay's tee gated (memory pressure
//     included), or a hang's retirement (retire), which leaves out every
//     mock after it. That covers each exchange a parser that takes the flag
//     itself leaves out for it, such as the half a generic-parser split
//     carries out of an exchange the flag left out;
//   - each exchange a parser reports it cannot record, without the flag
//     (ReportLeftOut): the MySQL recorder's leaveOut, say, for a command that
//     does not decode, a cursor's fetch, a packet of 16 MiB or more, or a
//     response it cannot frame, after which it goes on from the client's
//     next command;
//   - the exchange a parser stops on as it returns (ReportStoppedOn): the
//     HTTP/1 recorder's request or response that does not decode, or the
//     command the MySQL recorder was in when it stopped recording a
//     connection (lost framing of the client's stream, or a response it
//     cannot frame and cannot take the connection up again after, as from a
//     client that pipelines its commands).
//
// So a recording under memory pressure records orphan spans as well as
// pressure spans: an orphan span says a connection lost an exchange, not that
// something other than pressure lost it (SyncMockManager.OrphanRangeCount).
//
// It routes to Orphans when set, else to the session's manager
// (Session.manager: the per-app s.Mgr, or the package singleton), the one
// EmitMock adds the session's mocks to, so record.go's TC-suppression treats
// the span like a memory-pressure interval and suppresses every TC whose window
// overlaps it, instead of shipping that TC mock-less (replay would then report
// match_phase=no_mocks). It reaches only the TCs record.go checks after the
// span is recorded: one it streamed before is saved without the mock
// (ReportLeftOut). The keploy/integrations parsers call this session's methods
// directly, not through an interface they probe for: mongo/v2 calls
// RecordOrphanWindow, for its resync holes, and ReportLeftOut, and http2 calls
// TakeMockIncomplete, ReportLeftOut and EndedAtHole (their tests also call
// ResetLeftOutWarningsForTest and SyncMockManager.MocksLeftOut). So the names
// and signatures of those methods are an API across the two repositories:
// renaming one, or changing its signature, breaks the integrations build.
// RecordOrphanWindow itself no-ops on a zero start and a nil manager.
//
// Reader/writer symmetry: the suppressor (routes/record.go) must query
// WasMockOrphanedInWindow on the SAME manager this writes to. In OSS that always
// holds — nothing calls syncMock.NewContext, so s.Mgr is always nil and both the
// write here and the read there resolve to syncMock.Get(). A multi-app composer
// that sets a per-app s.Mgr must likewise give its suppressor a per-app reader;
// there is no global fan-out for orphan windows (unlike memory pressure).
func (s *Session) RecordOrphanWindow(start, end time.Time) {
	if s == nil || s.WholeConnPassThroughSkip() {
		return
	}
	if s.Orphans != nil {
		s.Orphans.Record(start, end)
		return
	}
	s.manager().RecordOrphanWindow(start, end)
}

const (
	sessionWholeConnSkipBit      uint32 = 1 << 0
	sessionCurrentCallSkippedBit uint32 = 1 << 1
)

// NoteWholeConnPassThroughSkip marks that an unconditional host/port
// PassThroughPorts rule (with no narrower non-skip override) skips every call
// on this HTTP-family connection for its entire lifetime. Nil-safe.
func (s *Session) NoteWholeConnPassThroughSkip() {
	if s != nil {
		s.passThroughFlags.Or(sessionWholeConnSkipBit)
	}
}

// WholeConnPassThroughSkip reports whether an unconditional whole-connection
// pass-through skip rule covers every call on this connection. Nil-safe.
func (s *Session) WholeConnPassThroughSkip() bool {
	if s == nil {
		return false
	}
	return s.passThroughFlags.Load()&sessionWholeConnSkipBit != 0
}

// NoteCurrentCallSkipped records that the active request currently being
// parsed was classified as pass-through skipped right after its header
// section. If the parser retires while blocked on this skipped call, the
// retirement uses StopFromNextBytes so the skipped call suppresses nothing
// while any later bytes on a pooled connection still open an orphan window.
// Nil-safe.
func (s *Session) NoteCurrentCallSkipped() {
	if s != nil {
		s.passThroughFlags.Or(sessionCurrentCallSkippedBit)
	}
}

// NoteRecordableCall clears the per-request skipped mark so any retirement,
// decode error, or capture hole on the active request opens an orphan window.
// Nil-safe.
func (s *Session) NoteRecordableCall() {
	if s != nil {
		s.passThroughFlags.And(^sessionCurrentCallSkippedBit)
	}
}

// ClearPassThroughSkip clears both whole-connection and per-request skip marks
// once a request on the connection is classified as recordable or fails to
// parse, ensuring any retirement or capture hole on it opens an orphan window.
// Nil-safe.
func (s *Session) ClearPassThroughSkip() {
	if s != nil {
		s.passThroughFlags.Store(0)
	}
}

// StoppedOnSkippedCall reports whether the active call (or the entire
// connection) is known to be pass-through skipped. Nil-safe.
func (s *Session) StoppedOnSkippedCall() bool {
	if s == nil {
		return false
	}
	return s.passThroughFlags.Load()&(sessionWholeConnSkipBit|sessionCurrentCallSkippedBit) != 0
}

// RecordStopCutWindow records [start, end] as a span of requests the
// session's parser never read because the recording's stop cut it short: the
// hang watchdog found it making no progress after the stop on what its
// connection carried before the stop. It is an orphan span, as
// RecordOrphanWindow records one, and on the session's manager a stop cut's
// too (SyncMockManager.RecordStopCutWindow), by which routes/record.go names
// at WARN the test cases it leaves out. A caller that keeps its own spans
// (Orphans: a DaemonSet agent, per pod) gets it as an orphan span alone: it
// leaves out the same test cases, which are not named by test case there.
func (s *Session) RecordStopCutWindow(start, end time.Time) {
	if s == nil || s.WholeConnPassThroughSkip() {
		return
	}
	if s.Orphans != nil {
		s.Orphans.Record(start, end)
		return
	}
	s.manager().RecordStopCutWindow(start, end)
}

// manager is the SyncMockManager this session's mocks, counts and spans go to:
// Mgr, the per-app manager a multi-app caller sets, or the package-global one
// (syncMock.Get) when Mgr is nil, the single-session default. It is the one
// rule for that choice: every use of the session's manager goes through it, so
// a mock, its left-out count (ReportLeftOut) and its span (RecordOrphanWindow,
// OpenOrphanWindow) cannot reach different managers. Never nil.
func (s *Session) manager() *syncMock.SyncMockManager {
	if s.Mgr != nil {
		return s.Mgr
	}
	return syncMock.Get()
}

// RecordingStop returns the stop signal of this session's sync-mock manager
// (SyncMockManager.RecordingStop) for a call requested at reqAt, or nil when
// the session has no manager (a direct-channel test session with Mgr == nil).
// Nil-safe.
func (s *Session) RecordingStop(reqAt time.Time) <-chan struct{} {
	if s == nil {
		return nil
	}
	if s.Mgr != nil {
		return s.Mgr.RecordingStop(reqAt)
	}
	if s.RouteMocksViaSyncMock {
		return syncMock.Get().RecordingStop(reqAt)
	}
	return nil
}

// RecordingStopAt reports the stop instant of this session's sync-mock manager
// (SyncMockManager.RecordingStopAt) and whether NoteStop has fired. Nil-safe.
func (s *Session) RecordingStopAt() (time.Time, bool) {
	if s == nil {
		return time.Time{}, false
	}
	if s.Mgr != nil {
		return s.Mgr.RecordingStopAt()
	}
	if s.RouteMocksViaSyncMock {
		return syncMock.Get().RecordingStopAt()
	}
	return time.Time{}, false
}

// SetStopBegunAt installs a callback returning the capture-clock instant at
// which the recording began stopping, even before SyncMockManager.NoteStop
// fires (for example during a DaemonSet stop drain while parsers stay open to
// finish pre-stop calls). The callback returns the zero time while recording
// is live. Stored out of line on sessionStops so Session stays in its 640 B
// size class. Nil-safe; passing nil clears any installed callback without
// allocating.
func (s *Session) SetStopBegunAt(fn func() time.Time) {
	if s == nil {
		return
	}
	if fn == nil {
		if p := s.stops.Load(); p != nil {
			p.stopBegunAt.Store(nil)
		}
		return
	}
	s.madeStops().stopBegunAt.Store(&fn)
}

// StopBegunInstant reports the capture-clock stop instant from SetStopBegunAt
// when the producer has noted a recording stop, or (zero, false) when none
// was installed or the callback returns the zero time. Nil-safe.
func (s *Session) StopBegunInstant() (time.Time, bool) {
	if s == nil {
		return time.Time{}, false
	}
	p := s.stops.Load()
	if p == nil {
		return time.Time{}, false
	}
	fp := p.stopBegunAt.Load()
	if fp == nil {
		return time.Time{}, false
	}
	at := (*fp)()
	return at, !at.IsZero()
}

func isNilObserver(obs any) bool {
	if obs == nil {
		return true
	}
	rv := reflect.ValueOf(obs)
	switch rv.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}

// SetOpenHTTPObserver installs an observer notified by the HTTP/1.1 V2
// recorder when a response head is whole and when that exchange finishes.
// Stored out of line on sessionStops so Session stays in its 640 B size class.
// Nil-safe; passing nil or a typed-nil value clears any installed observer
// without allocating.
func (s *Session) SetOpenHTTPObserver(obs any) {
	if s == nil {
		return
	}
	if isNilObserver(obs) {
		if p := s.stops.Load(); p != nil {
			p.openHTTPObserver.Store(nil)
		}
		return
	}
	s.madeStops().openHTTPObserver.Store(&obs)
}

// OpenHTTPObserver returns the observer installed via SetOpenHTTPObserver,
// or nil when none was set. Nil-safe.
func (s *Session) OpenHTTPObserver() any {
	if s == nil {
		return nil
	}
	p := s.stops.Load()
	if p == nil {
		return nil
	}
	op := p.openHTTPObserver.Load()
	if op == nil {
		return nil
	}
	return *op
}

// OrphanSpans is where a Session's unrecordable spans go instead of its manager
// (Session.Orphans). *syncMock.Spans is one.
type OrphanSpans interface {
	Record(start, end time.Time)
	Open(start time.Time) func()
}

// OpenOrphanWindow is the open-ended twin of RecordOrphanWindow, for a hole
// whose end is not yet known. It routes the same way (Orphans when set, else
// Session.manager) and returns the closer; see
// SyncMockManager.OpenOrphanWindow.
//
// The caller is the V2 dispatcher on a passthrough fallthrough: once a parser
// is retired the relay raw-forwards the rest of that connection, so nothing
// more of it is recorded (a hung parser that goes on running has every later
// mock left out: Session.retire), and every test case recorded against it
// would otherwise ship mock-less and replay as match_phase=no_mocks.
func (s *Session) OpenOrphanWindow(start time.Time) func() {
	if s == nil || s.WholeConnPassThroughSkip() {
		return func() {}
	}
	if s.Orphans != nil {
		return s.Orphans.Open(start)
	}
	return s.manager().OpenOrphanWindow(start)
}

// EmitMock sends m to the mocks channel. If the session's active mock
// is marked incomplete, EmitMock returns nil without sending (the mock
// is left out and the incomplete flag is cleared, matching the "partial
// mocks are dropped" invariant; a retired session's mark stays set, so
// every mock after it is left out too: retire), and reports the mock's
// exchange as one the connection could not record (LeaveOutIfIncomplete),
// which leaves out the test cases recorded over it that the recording has
// not saved yet (ReportLeftOut says when one may have been). A caller that
// keeps its own spans (Session.Orphans: a DaemonSet agent, per pod) checks
// that pod's test cases against them instead.
//
// Context cancellation semantics differ between the two delivery paths:
//
//   - Direct-channel path (RouteMocksViaSyncMock=false, s.Mocks bound):
//     EmitMock selects between `s.Mocks <- m` and `<-ctx.Done()`. While
//     the send is not yet ready, cancellation causes EmitMock to report
//     the refused mock as left out (ReportLeftOut, LeftOutRefusedAtStop:
//     counted, spanned, warned, pending cleared) and return ctx.Err(). If
//     ctx is ALREADY cancelled AND the send is also ready (e.g. s.Mocks
//     is buffered with spare capacity), Go's select is free to pick
//     either case — the outcome is non-deterministic: EmitMock may emit
//     the mock and return nil, OR it may pick the ctx.Done() arm, report
//     it left out, and return ctx.Err() without emitting. Once the send
//     case wins, delivery is guaranteed; callers that want a strict "no
//     emit past cancel" barrier must probe ctx.Err() themselves before
//     calling EmitMock.
//
//   - SyncMock path (RouteMocksViaSyncMock=true): ctx is checked ONCE
//     before calling mgr.AddMock. If ctx was already cancelled,
//     EmitMock reports the refused mock as left out (ReportLeftOut,
//     LeftOutRefusedAtStop: counted, spanned, warned, pending cleared)
//     and returns ctx.Err() without touching the manager. If ctx cancels
//     AFTER the AddMock call starts, AddMock runs to completion
//     (buffers the mock, or hands it to the manager's out queue, which
//     never blocks it) and EmitMock returns nil. AddMock may also
//     drop the mock as it is handed over (memory pressure, the output
//     closed or at its byte bound): the manager counts it and says which
//     mock and why, and EmitMockOutcome tells the caller (lost), but
//     EmitMock returns nil for it, as the mock was not refused. This is
//     a deliberate asymmetry: the syncMock manager owns its own
//     lifecycle so best-effort delivery with ctx-probe
//     on entry is the cleanest fit; forcing ctx through would
//     require threading it into every AddMock call site in the legacy
//     record path too.
//
// Caller's post-record hook chain (OnMockRecorded) runs synchronously
// before either delivery branch so wrappers can annotate.
//
// It is safe to call EmitMock with a nil session (returns nil); this
// matches the defensive shape of RecordSession call sites. A nil m is
// a programming error and treated as a no-op returning nil.
func (s *Session) EmitMock(m *models.Mock) error {
	_, err := s.emitMockCore(m, false)
	return err
}

// LeftOutChannelFullAtStop is the reason EmitMockOnShutdown leaves out a
// mock that found the session's channel (Session.Mocks) full.
const LeftOutChannelFullAtStop = "the recording stopped with the session's mock channel full as this mock was handed over"

// LeftOutRefusedAtStop is the reason EmitMock leaves out a mock it refused
// because the session's context had ended.
const LeftOutRefusedAtStop = "the recording stopped as the mock of an exchange read whole was handed over"

// LeftOutNoMocksChannel is the reason EmitMock leaves out a mock on the
// direct-channel path when the session has no mock channel (Session.Mocks == nil).
const LeftOutNoMocksChannel = "the session has no mock channel to deliver this mock to"

// EmitMockOnShutdown is the shutdown-time variant of EmitMock used by
// parsers that have just reconstructed an in-flight invocation from
// chunks the relay observed BEFORE ctx cancelled. The standard EmitMock
// short-circuits via the SyncMock-path ctx pre-check (and the direct-
// channel select-against-ctx) which would discard exactly the work
// the shutdown drain just recovered.
//
// Semantics relative to EmitMock:
//
//   - SyncMock path: skip the s.Ctx pre-check and call mgr.AddMock
//     unconditionally. AddMock owns its own lifecycle (memory-pause,
//     drop accounting, its out queue's bounds) and remains the right
//     place to enforce shutdown-time backpressure.
//
//   - Direct-channel path: replace the select-against-ctx with a
//     non-blocking send. A mock that finds the channel full at shutdown
//     is left out with its reason (ReportLeftOut,
//     LeftOutChannelFullAtStop): counted, spanned and logged, never
//     dropped with nothing said. Blocking on a channel whose consumer is
//     itself shutting down would deadlock the parser. Callers that need
//     stricter delivery semantics during shutdown should serialise
//     through the SyncMock manager.
//
// All other invariants (incomplete-mock gate, ClientConnID
// propagation, ReqTimestampMock monotonicity, OnMockRecorded hook
// chain, OnPendingCleared) match EmitMock byte-for-byte.
func (s *Session) EmitMockOnShutdown(m *models.Mock) error {
	_, err := s.emitMockCore(m, true)
	return err
}

// EmitMockOutcome is EmitMock, or EmitMockOnShutdown when shutdown is set,
// saying also whether m was lost instead of taken by the recording: the
// session left it out (ReportLeftOut), for the capture's incomplete flag
// (LeaveOutIfIncomplete), for a refusal on an ended context
// (LeftOutRefusedAtStop, with err set), for a missing direct channel
// (LeftOutNoMocksChannel, when RouteMocksViaSyncMock is false and Mocks is
// nil), or at shutdown for a full channel (LeftOutChannelFullAtStop), or the
// session's manager dropped it as it was handed over
// (syncMock.SyncMockManager.AddMock's MockDrop: memory pressure, the output
// closed or at its byte bound), which the manager counts and says, naming the
// mock and why. Either way m is counted once, and spanned: a mock the manager
// dropped is not counted again as left out, and the session spans it as it
// spans one left out, unless memory pressure's spans cover it already or the
// client never read it. A span leaves out only the test cases that overlap it
// (syncMock.MockDrop says what that leaves). A mock refused (err set) is
// already reported left out (lost is true), so callers never need to call
// ReportLeftOut again and a direct caller of EmitMock cannot drop a mock
// silently. A parser that says it kept a mock says so only when this says it
// was not lost, and one that reports the rest of an exchange as left out
// unless the exchange itself was lost asks this, so it counts the exchange
// once.
//
// So not lost means taken, and no more: what befalls m after (a drop on its way
// out, memory pressure letting it go) is decided after this returns, and a
// claim to have kept m holds as of the hand-over (syncMock.MockDrop says what
// the manager counts and says of each).
func (s *Session) EmitMockOutcome(m *models.Mock, shutdown bool) (lost bool, err error) {
	return s.emitMockCore(m, shutdown)
}

// MockHeld tells the session its parser holds a mock it made instead of
// emitting it now, to emit it once it knows what the mock is: the parser has
// consumed the input, so the session's pending work is cleared
// (OnPendingCleared), as an emitted mock clears it. Work left pending through
// the next idle spell is taken for a hung parser. Nil-safe.
func (s *Session) MockHeld() {
	s.handedOver()
	if s != nil && s.OnPendingCleared != nil {
		s.OnPendingCleared()
	}
}

// handedOver notes that the parser made progress on what it has read: it
// handed a mock over (taken, left out or refused: emitMockCore), reported an
// exchange or a part of one left out (ReportLeftOut, ReportLeftOutPart, and so
// ReportStoppedOn), held a mock it made (MockHeld), or folded bytes it read
// (Folded). At the recording's stop, once the parser has read both its
// streams to their end, the supervisor waits for it for as long as it makes
// such progress (Supervisor.Run). Nil-safe.
func (s *Session) handedOver() {
	if s != nil {
		s.progressed.Store(true)
	}
}

// takeHandedOver reports whether the parser made progress (handedOver) since
// the last take, and clears the mark.
func (s *Session) takeHandedOver() bool {
	return s.progressed.Swap(false)
}

// Folded tells the session its parser folded bytes it had read into what it
// will hand over, with nothing to hand over yet. At the recording's stop that
// is progress, as a hand-over is: the supervisor waits for a parser that has
// read both its streams to their end for as long as it makes progress
// (Supervisor.Run). A parser that folds a long stretch of what it read between
// two hand-overs calls it as it goes. Nil-safe.
func (s *Session) Folded() { s.handedOver() }

func (s *Session) emitMockCore(m *models.Mock, shutdown bool) (bool, error) {
	if s == nil || m == nil {
		return false, nil
	}
	s.passThroughFlags.Store(0)
	s.handedOver()
	if s.LeaveOutIfIncomplete(m) {
		// Left out, and the flag reset, so the next mock in this cycle
		// gets a fresh chance; a retired session's mark stays set, and
		// leaves out every mock after it (retire). Matches invariant I4
		// in PLAN.md.
		//
		// Pending work is still cleared: the parser has consumed the
		// input even though the mock is abandoned. Leaving it armed
		// would make the hang watchdog fire once the connection goes
		// idle, a spurious abort after a benign drop (memory pressure,
		// chunk gate, short write).
		return true, nil
	}

	// Propagate the session's ClientConnID onto the mock when the
	// parser didn't already set it. This matches the documented
	// contract on Session.ClientConnID and removes a common source
	// of per-parser boilerplate. Parsers that want to override (e.g.
	// a wrapper tagging a composite connection ID) can still assign
	// m.ConnectionID before calling EmitMock.
	if m.ConnectionID == "" && s.ClientConnID != "" {
		m.ConnectionID = s.ClientConnID
	}

	// A mock its parser stamped answered before it was asked is left out of
	// the replay: said here, as it is recorded (warnAnsweredBeforeAsked).
	s.warnAnsweredBeforeAsked(m)

	// Enforce per-session ReqTimestampMock monotonicity (I5). In
	// debug builds, a regression panics the test so parser bugs
	// surface immediately; in prod the timestamp is clamped up to
	// lastReq + 1ns so the matcher's ordering invariant still holds.
	// The clamp is strictly within the same connection; sessions
	// across connections are independent.
	raisedFrom := s.enforceReqMonotonic(m)

	s.emitMu.Lock()
	hook := s.OnMockRecorded
	s.emitMu.Unlock()
	if hook != nil {
		hook(m)
	}
	// Whether the clamp left the mock answered before it was asked is known
	// only now: a hook may move its stamps (zookeeper's carries its response
	// stamp up to the clamped request's).
	s.countClampedOut(m, raisedFrom)

	// Route through the session's SyncMockManager (Session.manager)
	// when the caller opts in. Legacy parsers (http, mysql, generic, etc.)
	// call (*SyncMockManager).AddMock — obtained via syncMock.Get() —
	// because it does:
	//
	//   1. Lifetime derivation from Metadata["type"] (session vs
	//      per-test), stamped onto TestModeInfo.Lifetime.
	//   2. firstReqSeen buffering — mocks captured BEFORE the first
	//      app test request are treated as "session" scope and
	//      re-delivered on every replay; mocks after belong to the
	//      currently-active test window. Dispatchers that skip this
	//      will emit per-test mocks even for startup-phase traffic,
	//      and replay against a recording loses them because the
	//      session window is empty.
	//   3. Memory-pause gating and drop counters.
	//
	// Tests that wire a bare s.Mocks channel and want to observe
	// emitted mocks directly leave RouteMocksViaSyncMock false so
	// the direct-channel fallback below runs. Production
	// recordViaSupervisor sets it true.
	if s.RouteMocksViaSyncMock {
		mgr := s.manager()
		// Best-effort ctx probe. mgr.AddMock doesn't observe
		// s.Ctx — it takes its own mutex and hands the mock
		// on without signalling cancellation back to us. A
		// pre-check at least catches the "already cancelled"
		// case so we don't spend mgr.AddMock's work on a mock
		// the parser already abandoned.
		// Post-call cancellation during mgr.AddMock's send is
		// documented as a semantic difference from the
		// direct-channel branch (see the EmitMock doc comment
		// above); forcing full ctx-honoring into AddMock would
		// require threading ctx through every legacy
		// record-path call site too.
		//
		// Shutdown variant SKIPS this pre-check: the parser has
		// just reconstructed an invocation from chunks captured
		// before ctx cancelled, and discarding that work because
		// ctx is now done would lose the very last mock on a
		// connection in flight at SIGINT.
		if !shutdown {
			if ctx := s.Ctx; ctx != nil {
				if err := ctx.Err(); err != nil {
					mgr.NotePostRecordRefusedAtStop(m)
					s.ReportLeftOut(m, LeftOutRefusedAtStop)
					return true, err
				}
			}
		}
		drop := mgr.AddMock(m)
		// Pending work is cleared for a mock the manager dropped too: the
		// parser has consumed its input.
		if s.OnPendingCleared != nil {
			s.OnPendingCleared()
		}
		if !drop.Dropped() {
			return false, nil
		}
		// Counted and said by the manager, and lost to the caller
		// (EmitMockOutcome). A drop for the output has no owner yet, so
		// nothing else leaves out a test case over it: spanned here, as a
		// mock left out is, and here so it goes where the session's spans
		// go (RecordOrphanWindow). Pressure's own spans cover its drops,
		// and an answer the client never read costs no test case.
		if drop != syncMock.MockDroppedUnderPressure && !m.IsUndelivered() {
			s.spanLeftOut(m.Spec.ReqTimestampMock, m.Spec.ResTimestampMock)
		}
		return true, nil
	}

	if s.Mocks == nil {
		s.ReportLeftOut(m, LeftOutNoMocksChannel)
		return true, nil
	}
	ctx := s.Ctx
	if ctx == nil {
		// A session without a bound ctx can still send; we just
		// don't gate on cancellation.
		s.Mocks <- m
		if s.OnPendingCleared != nil {
			s.OnPendingCleared()
		}
		return false, nil
	}
	if shutdown {
		// Non-blocking send: at shutdown the consumer is also
		// winding down so a blocked send would deadlock the
		// parser. A mock that finds the channel full is left out,
		// reported, as any mock the session could not record;
		// callers that want stricter delivery during shutdown
		// should route via SyncMock.
		select {
		case s.Mocks <- m:
			if s.OnPendingCleared != nil {
				s.OnPendingCleared()
			}
		default:
			s.ReportLeftOut(m, LeftOutChannelFullAtStop)
			return true, nil
		}
		return false, nil
	}
	select {
	case s.Mocks <- m:
		if s.OnPendingCleared != nil {
			s.OnPendingCleared()
		}
		return false, nil
	case <-ctx.Done():
		s.ReportLeftOut(m, LeftOutRefusedAtStop)
		return true, ctx.Err()
	}
}

// leftOutWarnEvery is how often ReportLeftOut's WARN may be logged for each
// cause (leftOutCause).
const leftOutWarnEvery = 10 * time.Second

// leftOutWarns limits ReportLeftOut's WARN, process-wide, keyed by
// leftOutCause, or past maxOpenKinds causes by leftOutClass.
var leftOutWarns = NewWarnLimiters(leftOutWarnEvery)

// ResetLeftOutWarningsForTest forgets every left-out WARN, and every tunnel
// WARN (ReportTunnel), let through and held back so far, so a test in another
// package (a parser's) can count the ones it causes: the limits are
// process-wide. Production code never calls it.
func ResetLeftOutWarningsForTest() { leftOutWarns.Reset(); tunnelWarns.Reset() }

// ReportLeftOut reports m as a mock left out of the recording, for reason: an
// exchange its connection could not record. It has five callers, and each
// emits nothing for the exchange it reports:
//   - LeaveOutIfIncomplete (and so EmitMock), for the mock it leaves out for
//     the incomplete-mock flag, with the reason that set the flag;
//   - a parser that takes the flag itself (TakeMockIncomplete), once for each
//     exchange it leaves out for the mark, with the reason it took;
//   - a parser that knows which exchange it cannot record, with its own
//     reason, instead of marking the flag (MarkMockIncomplete);
//   - ReportStoppedOn, for the exchange a parser stops on as it returns;
//   - NextRequest's floor (dropped), for the server bytes at the start of a
//     connection the capture joined mid-way that answer a request the
//     capture does not have.
//
// Each reports its exchange whenever the parser gets to it, after the
// recording stopped too: its bytes were captured, and it is not recorded.
// RecordingStopping decides only what follows a stop (the span after it, and
// the WARNs that say every later test case is left out), never whether such
// an exchange is reported.
//
// m needs only the mock's Kind and its exchange's Spec.ReqTimestampMock and
// Spec.ResTimestampMock: a minimal mock is enough. It does not touch the flag:
// a mark set since it was taken, or by the relay meanwhile, is the next
// mock's.
//
// m's exchange, [ReqTimestampMock, ResTimestampMock], is one the connection
// could not record. It goes where the session's unrecordable spans go
// (RecordOrphanWindow), and the recording leaves out each test case over it
// that it checks from then on. A test case is checked when it is saved: in
// proxy mode as routes/record.go streams it; with a watermark
// (syncMock.Watermark), once its verdict is final, or when the hold's bound
// lets it go. The span is reported when the parser gets to the exchange, and
// a parser runs behind the traffic (in proxy mode, by up to its connection's
// capture buffer): by a full buffer when the reason is per_conn_cap, and the
// mock the flag leaves out is then the next one it parses, which can be from
// an exchange before the chunk the relay lost. So a test case recorded over
// the exchange can have been saved already: it lacks the mock, and its replay
// fails with no_mocks. The WARN says so, and must not promise more. A caller
// that keeps its own spans (Session.Orphans: a DaemonSet agent, per pod)
// checks that pod's test cases against them instead.
//
// The mock is counted on the manager its session's mocks go to
// (Session.manager, SyncMockManager.NoteMockLeftOut), for the recording's
// summary, and the session's pending work is cleared (OnPendingCleared), as an
// emitted mock clears it: the parser has consumed the input, and work left
// pending through the next idle spell is taken for a hung parser. It is logged:
// at WARN once per leftOutWarnEvery for each cause (leftOutCause),
// process-wide, with why the flag was set, the setting that fits its class
// (leftOutNextStep), and how many of its cause were held back since the last
// such WARN (sameWarningsHeldBack); each one held back at Debug. Each is a mock
// missing from the recording, so no cause of them may be silent, nor wait
// behind another cause's WARN; and a connection that loses a chunk per request
// must not log a line per request.
//
// The span is the mock's own times, one rule: [ReqTimestampMock,
// ResTimestampMock], ending where it starts when the mock has no response
// time or one before its request's. A mock with no request time gets no span:
// no time is invented for it. The moment it is reported is not its
// exchange's (the parser runs behind the traffic, by up to a full capture
// buffer), so a span there would leave out test cases in flight then, which
// did not use the exchange, and miss the ones that did. Such a mock is still
// counted and logged, with spanRecorded false, and its next_step says that no
// test case was left out for it. So a span handed to RecordOrphanWindow, and
// so to a Session.Orphans the caller implements, always has a start and never
// ends before it. An answer the client never read (models.Mock.IsUndelivered)
// gets no span either: no replay serves it and no test case needs it, so its
// loss leaves out none. It is counted and logged the same way, with
// spanRecorded false and a next_step that says so (leftOutUnreadNextStep). A
// nil m is reported as a mock with no times: the flag it was left out for has
// been taken, so it must still be counted. Nil-safe.
func (s *Session) ReportLeftOut(m *models.Mock, reason string) {
	s.ReportLeftOutNamed(m, exchangeNameFromMock(m), reason)
}

// ReportLeftOutNamed is ReportLeftOut that also records a sanitized exchange
// identity (such as "METHOD host/path", never query parameters, credentials,
// headers, or body payload) in the log entry and forwards it to any
// WithLeftOutHook attached to Session.Ctx. Nil-safe.
func (s *Session) ReportLeftOutNamed(m *models.Mock, exchange, reason string) {
	if s == nil {
		return
	}
	s.handedOver()
	if m == nil {
		m = &models.Mock{}
	}
	exchange = SanitizeExchangeName(exchange)
	if exchange == "" {
		exchange = exchangeNameFromMock(m)
	}
	unread := m.IsUndelivered()
	spanned := !unread && s.spanLeftOut(m.Spec.ReqTimestampMock, m.Spec.ResTimestampMock)
	s.manager().NoteMockLeftOut()
	if s.OnPendingCleared != nil {
		s.OnPendingCleared()
	}
	if hook := LeftOutHook(s.Ctx); hook != nil {
		hook(m.Kind, exchange, reason)
	}
	if s.Logger == nil {
		return
	}
	fields := []zap.Field{zap.String("connID", s.ClientConnID), zap.String("mockName", m.Name),
		zap.String("kind", string(m.Kind)), zap.String("reason", reason), zap.Bool("spanRecorded", spanned)}
	if exchange != "" {
		fields = append(fields, zap.String("exchange", exchange))
	}
	cause := leftOutCause(reason)
	class := leftOutClass(cause)
	ok, held, _ := leftOutWarns.AllowOr(cause, class)
	if !ok {
		s.Logger.Debug(LeftOutDebugMsg, fields...)
		return
	}
	if held > 0 {
		fields = append(fields, zap.Uint64("sameWarningsHeldBack", held))
	}
	next := leftOutNextStep(class, spanned)
	if unread {
		next = leftOutUnreadNextStep(class)
	}
	s.Logger.Warn(LeftOutWarnMsg, append(fields, zap.String("next_step", next))...)
}

// ReportLeftOutPart reports a part of an exchange already reported left out
// (ReportLeftOut) that the parser took after it, from start to end: its span,
// by ReportLeftOut's rule, and nothing else. The exchange is counted and
// logged once, however many parts of it come after: the Generic recorder's
// rest of an answer the recording's stop cut short, in more than one chunk,
// is one exchange lost, not one per chunk. Each part is spanned as the parser
// takes it, so a test case over it is left out, not checked and kept before
// the span exists. It does not touch the session's pending work: the report
// of the exchange the part belongs to dealt with it. Nil-safe.
func (s *Session) ReportLeftOutPart(start, end time.Time) {
	s.handedOver()
	s.spanLeftOut(start, end)
}

// spanLeftOut records the span of a mock left out, the one rule for it
// (ReportLeftOut): [start, end], ending where it starts when end is before
// it, and none for a zero start. It reports whether it recorded one.
// Nil-safe (RecordOrphanWindow).
func (s *Session) spanLeftOut(start, end time.Time) bool {
	if start.IsZero() {
		return false
	}
	if end.Before(start) {
		end = start
	}
	s.RecordOrphanWindow(start, end)
	return true
}

// tunnelWarnEvery is how often ReportTunnel's WARN may be logged for each
// host.
const tunnelWarnEvery = 10 * time.Second

// tunnelWarns limits ReportTunnel's WARN, process-wide, keyed by the tunnel's
// host, or, past the hosts AllowOr keeps apart, by tunnelWarnOverflow.
var tunnelWarns = NewWarnLimiters(tunnelWarnEvery)

// tunnelWarnOverflow is the kind tunnelWarns limits a host under once it
// keeps no more hosts apart.
const tunnelWarnOverflow = "tunnel"

// TunnelWarnMsg is ReportTunnel's line, at WARN, and at Debug for one the
// limit holds back or one reported as the recording stops. Exported for a
// parser's tests.
const TunnelWarnMsg = "a CONNECT opened a tunnel on a recorded connection: the calls through the tunnel are not recorded"

// tunnelNextStep is ReportTunnel's next_step. It promises the test cases' fate
// only where it holds: keploy's proxy follows a connection whose parser has
// returned, and leaves out the test cases recorded while it carries traffic
// (syncMock.UnrecordedConn); a capture that does not follow it saves them.
const tunnelNextStep = "the app's traffic is unaffected. From the CONNECT's 2xx answer on, the connection carries the " +
	"tunnel's own protocol (TLS to the host, most often), which is no HTTP/1 exchange, so its recording ends at that " +
	"answer and no call through the tunnel is recorded as a mock. keploy's proxy leaves out the test cases recorded " +
	"while the connection carries the tunnel's traffic; a capture that does not follow the connection once its " +
	"parser has returned saves them without these mocks, and their replay fails with no_mocks. keploy's proxy " +
	"records the calls through a tunnel when the CONNECT is its connection's first request, as an app using an " +
	"HTTP proxy sends it"

// ReportTunnel reports that the connection's recording ends at a CONNECT's
// 2xx, which opened a tunnel to host (the CONNECT's request-target): the
// calls the tunnel carries are no HTTP/1 exchange its parser can record, and
// it returns there, so a connection reports it once. It is logged at WARN once
// per tunnelWarnEvery for each host, process-wide, with how many of that
// host's were held back since the last such WARN (sameWarningsHeldBack), and
// each one held back at Debug: a call that is not recorded must not be
// silent, and an app that opens a tunnel per call must not log a line per
// call. As the recording itself stops (RecordingStopping), the connection is
// torn down with it, and no span opens for what it carries after: it is
// logged at Debug, and the limit is not spent on it. Nil-safe.
func (s *Session) ReportTunnel(host string) {
	if s == nil || s.Logger == nil {
		return
	}
	fields := []zap.Field{zap.String("connID", s.ClientConnID), zap.String("host", host)}
	if s.RecordingStopping() {
		s.Logger.Debug(TunnelWarnMsg, append(fields, zap.Bool("recordingStopping", true))...)
		return
	}
	ok, held, _ := tunnelWarns.AllowOr(host, tunnelWarnOverflow)
	if !ok {
		s.Logger.Debug(TunnelWarnMsg, fields...)
		return
	}
	if held > 0 {
		fields = append(fields, zap.Uint64("sameWarningsHeldBack", held))
	}
	s.Logger.Warn(TunnelWarnMsg, append(fields, zap.String("next_step", tunnelNextStep))...)
}

// ReportStoppedOn reports the exchange a parser stops on, as it returns
// without recording it, as a mock left out (ReportLeftOut): the exchange of
// kind whose request reached the parser at reqTs, for reason. It is the one
// rule for that event, whichever parser stops: the HTTP/1 recorder on a request
// or response that does not decode, the MySQL recorder on a command in whose
// exchange it stops recording the connection (lost framing of the client's
// stream, or a response it cannot frame and cannot take the connection up
// again after, as from a client that pipelines its commands; a response it
// cannot frame otherwise costs that exchange alone, which it reports with
// ReportLeftOut, and its recording goes on). So the count, the span and the
// WARN do not depend on which parser stopped.
//
//   - Its span runs from its request to the stop: the session's stop instant
//     (StoppedAt), or reqTs when that reads earlier than a chunk's stamp
//     (ReportLeftOut ends a span no earlier than it starts). Not to the last
//     byte the parser read of the exchange: a parser runs behind its
//     connection, and the bytes the connection carried between that one and
//     the stop are in its capture buffer, unread, and lost with it. The span
//     of what the connection carries after the stop starts at the same
//     instant, and is open from it (OnStop): from this call, before it
//     reports the exchange and before the parser logs its error and
//     returns, unless the parser's retirement or a capture hole came first
//     and stamped the stop then. So the two spans meet: no test case
//     recorded between them is saved without its mocks, and one checked
//     after the stop overlaps the span after it.
//   - A mark on the incomplete-mock flag is taken with it. The parser returns,
//     so no later EmitMock takes the mark, and nothing would report it. A mark
//     is a chunk the relay lost on the connection, the likelier cause of what
//     the parser could not read, so the exchange is reported under the mark's
//     cause (the text before the first colon keys the WARN's limit and picks
//     its next_step), with reason after it.
//
// A zero reqTs is reported with no span, as ReportLeftOut reports any mock with
// no request time. The connection's stop is logged apart from it: by the
// dispatcher (its "parser retired" WARN), or by the parser, when the error it
// returns wraps ErrReported. Neither the end of a stream nor a recording's
// stop (ctx done) is in itself an exchange stopped on: a parser that returns
// on either reports nothing. At the stop the HTTP/1 recorder reads on to its
// streams' end, and reports an exchange the end cut as it would before the
// stop. Nil-safe.
func (s *Session) ReportStoppedOn(kind models.Kind, reqTs time.Time, reason string) {
	s.ReportStoppedOnNamed(kind, reqTs, "", reason)
}

// ReportStoppedOnNamed is ReportStoppedOn that also carries the sanitized
// exchange identity (e.g. "METHOD host/path") of the exchange the parser
// stopped on. Nil-safe.
func (s *Session) ReportStoppedOnNamed(kind models.Kind, reqTs time.Time, exchange, reason string) {
	if s == nil {
		return
	}
	stop := s.StoppedAt()
	if mark, ok := s.TakeMockIncomplete(); ok {
		reason = mark + ": " + reason
	}
	s.ReportLeftOutNamed(&models.Mock{
		Kind: kind,
		Spec: models.MockSpec{ReqTimestampMock: reqTs, ResTimestampMock: stop},
	}, exchange, reason)
}

// StoppedAt is the instant this connection stopped being recorded: the first of
// the parser's stop on an exchange, its death or retirement, and a capture
// hole. It is the clock, read once, at the first call, and that same instant
// at every call after it, from any goroutine; the first call tells OnStop
// before it returns. Each event calls it as it happens, before it logs
// anything: the parser as it reports the exchange it stops on
// (ReportStoppedOn, whose span ends at it); the supervisor as it learns that
// the parser panicked or returned with an error (Supervisor.Run); the
// dispatcher's abort as it pauses the capture of a parser it retires that is
// still running, hung or cancelled (before the pause, so every chunk the pause
// drops is after it); and the relay's callback for a hole in the capture
// (OnCaptureDesync). The span of what the connection carries after the stop
// starts at it, and OnStop opens it there and then. Each event read the clock
// itself before, and the span after the stop was opened only once the parser
// had returned and its retirement was logged: the spans were apart, by the
// time the parser took to return and the dispatcher to log its retirement (or
// the supervisor a panic, with its stack), or by the time the connection took
// to fill the capture queue of a parser that had stopped reading, up to a
// hole, and a test case checked before the span opened overlapped none. The
// traffic in between, more of it the more starved the agent, was in no span:
// a test case recorded over it was saved without its mocks. A later event gets
// the earlier instant: an exchange a parser reports after its retirement (one
// that hung, say) is spanned up to the retirement, and a hole after the
// parser's stop opens its span at the stop. A nil Session's is the zero time.
//
// What a parser had captured and not yet recorded when it stops was captured
// before the stop, and is lost with it: the exchange it was in, and every
// exchange queued behind it in its capture buffer. A parser that reports the
// exchange (ReportStoppedOn) spans it from its request to the stop, which
// covers those behind it too. One that stops without reporting it (it
// panics, hangs, or returns an error without ReportStoppedOn) leaves them in
// no span and uncounted: a test case over them that ended before the stop, or
// was checked before it, is saved without its mocks.
func (s *Session) StoppedAt() time.Time {
	if s == nil {
		return time.Time{}
	}
	if p := s.stops.Load(); p != nil {
		if n := p.at.Load(); n != 0 {
			return time.Unix(0, n)
		}
	}
	p := s.madeStops()
	now := time.Now().UnixNano()
	if !p.at.CompareAndSwap(0, now) {
		return time.Unix(0, p.at.Load())
	}
	at := time.Unix(0, now)
	if s.OnStop != nil {
		s.OnStop(at)
	}
	return at
}

// RecordingStopping reports whether the recording this connection is captured
// for is stopping: RecordingDone is closed. A stop of the connection's
// recording then (StoppedAt), whatever stamps it and however the parser ends,
// is the end of the connection, not a loss: the connection is torn down with
// the recording, and nothing it would carry is left to lose. It is the one
// rule for every consequence of such a stop, each read as it happens, not
// where the stop was armed: whether a span of what the connection carries
// after the stop opens (the open func the dispatcher gives its
// syncMock.UnrecordedConn), and whether a WARN that says every test case
// recorded from then on is left out goes out. Those are the relay's for a
// capture hole (OnCaptureDesync answers whether it costs the recording
// anything), the dispatcher's "parser retired", and the one a parser that
// reports its own stop (ErrReported) logs in its place: the MySQL recorder's
// for lost framing. The requests a parser never read by the time its Run
// returned are judged by the instant the recording stopped instead
// (pkg/agent/proxy's parserReads): those captured before it are a loss,
// however late the return (their spans cover the test cases not streamed by
// then). A recording that has stopped does not resume. A
// nil Session's is false.
func (s *Session) RecordingStopping() bool {
	if s == nil {
		return false
	}
	select {
	case <-s.RecordingDone:
		return true
	default:
		return false
	}
}

// ReportLeftOut's log lines: at WARN, and at Debug for one the limit holds
// back. They say only that the exchange was not recorded. Their reason field
// says why: the flag's (a lost chunk, a short write), or the parser's own (a
// capture cut short, a message that does not decode, an HTTP/2 stream reset
// before it completed), and only some of those are a capture that was
// incomplete. They are exported for a parser's tests, which find the lines a
// mock left out logs by them.
const (
	LeftOutWarnMsg  = "a captured exchange was not recorded as a mock"
	LeftOutDebugMsg = "left out a mock"
)

// The causes (leftOutCause) an HTTP/2 parser leaves a stream out for when it
// was reset (RST_STREAM) before it completed: its reason is one of them, then
// a colon, the reset's code and which half of the call had not ended. Neither
// is a capture loss: the call itself did not complete, so there is no whole
// exchange to record. Both are of class leftOutReset.
const (
	LeftOutResetByClient = "http2 stream reset by the client"
	LeftOutResetByServer = "http2 stream reset by the server"
)

// LeftOutClientClosedPartway is the cause an HTTP/1 recorder leaves an
// exchange out for when the client closed the connection partway through its
// response and what it read is not recorded: it closed before the response's
// head came whole (no response to record), the capture lost a chunk of it
// (the mark comes before the reason), or the stream ended where the client
// stopped taking it (EndedWhereClientStopped) with no fault of the client's
// to record it with (a capture hole, or the recording's stop read on the
// server's side where the relay never read the client's end). A response the
// client read past its head, and
// stopped reading, is recorded as far as it read it, with the fault
// models.FaultStoppedReading, instead. The call itself did not complete, so
// there is no whole exchange to record. Of class leftOutClientClosed.
const LeftOutClientClosedPartway = "the client closed the connection partway through the response"

// The reasons an HTTP/1 recorder leaves an exchange out for when the client's
// own end, partway through the response, was an end that records no fault
// (ClientEndNoFault), whichever end the relay read first, where the client's
// end came first or the destination's stream ended where the client stopped
// taking it: the response is not known to be whole (its
// framing had not ended, or its body is framed by the upstream's close, which
// had not come), and no fault is known to record it with. Each is
// LeftOutClientClosedPartway with a detail after its colon, so of its cause
// and class.
const (
	// LeftOutPartwayAtStop: EndAtStop, the recording's stop closed the
	// application with the call in flight.
	LeftOutPartwayAtStop = LeftOutClientClosedPartway + ": the recording's stop closed the application"
	// LeftOutPartwayAtExit: EndAtExit, the application's process exited on
	// its own with the call in flight.
	LeftOutPartwayAtExit = LeftOutClientClosedPartway + ": its process exited"
	// LeftOutPartwayUnjudged: EndUnjudged, the hooks cannot say whether the
	// application gave up on the call or exited.
	LeftOutPartwayUnjudged = LeftOutClientClosedPartway + ": the client's end cannot be judged on this platform " +
		"(its hooks do not say how the application released the connection), so keploy cannot tell a whole answer from a cut one"
)

// LeftOutCloseNotRead is the reason an HTTP/1 recorder leaves an exchange out
// for whose response's body ends where the upstream closes the connection (no
// Content-Length, not chunked), when its read did not end at that close: the
// response is not known to be whole, and no fault is known to record it with.
// The stream was closed under the read (the supervisor's abort), or ended with
// no side's end (the relay ends the stream so at the recording's stop, and
// when its read of a side fails otherwise, as at a TLS record cut short), or
// at the upstream's reset once the recording's stop had begun, which is not
// the close that ends such a body. In an observe-only capture
// (Opts.SkipTLSMITM), with no relay to see the upstream's close, it is a
// stream that ended without the connection's end marked on it
// (Session.EndedWithConnection): a capture whose close can overtake its
// stream's tail does not mark it, so no close-delimited body such a capture
// carries is recorded. Recorded as far as it came, replay would serve a
// complete-looking shorter response. The text before its colon is its cause,
// of class leftOutCloseNotRead.
const LeftOutCloseNotRead = leftOutCloseNotReadCause + ": the response's body ends at that close, and its read ended before it"

// leftOutCloseNotReadCause is LeftOutCloseNotRead's cause (leftOutCause).
const leftOutCloseNotReadCause = "the upstream's close was not read"

// LeftOutReadAborted is the reason an HTTP/1 recorder leaves an exchange out
// whose response's stream the session closed under its read (the supervisor's
// abort, once the parser's context has ended or the parser is retired) before
// the response's end, as its Content-Length, its chunked framing or its head's
// end sets it, came: what was read does not parse whole because the read was
// cut there, which is no decode error, and it is not known to be whole.
const LeftOutReadAborted = "the response's read was aborted partway through it: keploy closed the connection's capture " +
	"before the response's end came"

// maxLeftOutCause is the longest cause leftOutCause keeps of a reason.
const maxLeftOutCause = 64

// leftOutCause is the cause a reason the incomplete-mock flag was set for
// names, which keys ReportLeftOut's WARN limit: the reason up to its first
// colon, trimmed, and at most maxLeftOutCause bytes. The relay's reasons are
// fixed tokens (memory_pressure, per_conn_cap, desynced, short_write,
// client_hold_cap), so each is a cause of its own. A parser's reason can carry
// an error's text after a colon ("http decode error: " + err.Error()), which
// the cause leaves off: one error must not get a WARN per text it carries. An
// empty reason is of class other.
func leftOutCause(reason string) string {
	if i := strings.IndexByte(reason, ':'); i >= 0 {
		reason = reason[:i]
	}
	reason = strings.TrimSpace(reason)
	if len(reason) > maxLeftOutCause {
		reason = reason[:maxLeftOutCause]
	}
	if reason == "" {
		return leftOutOther
	}
	return reason
}

// The classes of cause a mock is left out for, each with its own next_step
// (leftOutNextStep). The first three are the relay's drop reasons
// (relay.DropMemoryPressure, relay.DropPerConnCap, relay.DropDesynced), which
// it hands MarkMockIncomplete verbatim; the fourth is NextRequest's.
// leftOutReset is an HTTP/2 stream's reset (LeftOutResetByClient,
// LeftOutResetByServer), and leftOutClientClosed an HTTP/1 response its client
// closed the connection partway through (LeftOutClientClosedPartway). A class
// also keys the WARN limit for a cause past the first maxOpenKinds
// (WarnLimiters.AllowOr).
const (
	leftOutMemoryPressure = "memory_pressure"
	leftOutPerConnCap     = "per_conn_cap"
	// leftOutDesynced is the consequence of one of the two above, not a
	// cause of its own: a direction that lost a chunk to either, whose
	// parser cannot resync, is no longer fed to its parser, and the relay
	// refuses each later chunk on it with this reason. Each refusal marks
	// the flag, and the parser goes on emitting mocks from what it captured
	// before the loss: the next one is left out for it. Its knob is the
	// loss's, which a re-run with --debug does not show.
	leftOutDesynced = "desynced"
	// leftOutUnansweredCause is the cause of the server bytes the floor drops
	// where the server stream of a connection the capture joined mid-way
	// (JoinedMidConnection) starts, before its first request (NextRequest):
	// the answer to a request the capture does not have. Nothing about the
	// recording's settings caused it.
	leftOutUnansweredCause = "server bytes that answer no captured request"
	leftOutReset           = "reset"
	// leftOutClientClosed is an exchange whose client closed the connection
	// partway through the response (LeftOutClientClosedPartway).
	leftOutClientClosed = "client_closed"
	// leftOutCloseNotRead is an exchange whose response's body ends at the
	// upstream's close, which its read did not reach (LeftOutCloseNotRead).
	leftOutCloseNotRead = "close_not_read"
	leftOutOther        = "other"
)

// leftOutClass is the class of a cause (leftOutCause) a mock was left out
// for: the knob that fits it.
func leftOutClass(cause string) string {
	switch cause {
	case leftOutMemoryPressure, leftOutPerConnCap, leftOutDesynced, leftOutUnansweredCause:
		return cause
	case LeftOutResetByClient, LeftOutResetByServer:
		return leftOutReset
	case LeftOutClientClosedPartway:
		return leftOutClientClosed
	case leftOutCloseNotReadCause:
		return leftOutCloseNotRead
	}
	return leftOutOther
}

// leftOutNextStep is ReportLeftOut's next_step for a mock left out for a
// cause of class (leftOutClass), whose span was recorded or not (spanned):
// what was and was not lost, and the knob that fits the class. The WARN is
// rate-limited per cause, so the reason it carries is one mock's; --debug
// shows each.
//
// It says only what holds of the test cases over the exchange. With its span
// recorded, the ones not saved yet are left out, and one saved before the
// parser got to the exchange lacks the mock. With none (a mock with no request
// time), none is left out for it, and each one lacks the mock (ReportLeftOut).
func leftOutNextStep(class string, spanned bool) string {
	if !spanned {
		return "the app's traffic is unaffected. This mock carries no request time, so no span was recorded for it and no " +
			"test case is left out for it: each test case recorded over this exchange lacks this mock, and its replay " +
			"fails with no_mocks. " + leftOutKnob(class)
	}
	return "the app's traffic is unaffected. Test cases recorded over this exchange that were not saved yet when the agent " +
		"parsed it are left out of the recording; one saved before then (this connection's parser was behind the " +
		"traffic) lacks this mock, and its replay fails with no_mocks. " + leftOutKnob(class)
}

// leftOutUnreadNextStep is ReportLeftOut's next_step for an answer the client
// never read (models.Mock.IsUndelivered) left out for a cause of class: no
// replay serves it and no test case needs it, so no span was recorded for it,
// and no test case is left out for it or lacks it.
func leftOutUnreadNextStep(class string) string {
	return "the app's traffic is unaffected. This mock is an answer the client never read (tagged undelivered): no " +
		"replay serves it and no test case needs it, so no span was recorded for it, and no test case is left out " +
		"for it or lacks it. " + leftOutKnob(class)
}

// leftOutKnob is the part of a left-out mock's next_step that fits the class
// of its cause (leftOutClass): why it could not be recorded, and the setting to
// change, if any.
func leftOutKnob(class string) string {
	switch class {
	case leftOutMemoryPressure:
		return "reason=memory_pressure: the agent ran short of memory and dropped capture; give it more memory " +
			"(raise --memory-limit), or lower the recorded traffic (enable sampling, reduce request concurrency)"
	case leftOutPerConnCap:
		return "reason=per_conn_cap: this connection's capture buffer was full, so its parser was a full buffer " +
			"behind the traffic, and the mock left out is the next one it parsed, which can be from an exchange before " +
			"the lost chunk: test cases over it may have been saved already. Raise " +
			"record.recordBuffer.maxMemoryPerConnection (env KEPLOY_RECORD_MAX_MEMORY_PER_CONN)"
	case leftOutDesynced:
		return "reason=desynced: this connection lost a chunk earlier, to per_conn_cap or memory_pressure, and its " +
			"parser cannot re-align after a hole, so its capture stopped there in that direction: every later chunk in it " +
			"is refused, and each mock its parser still emits after a refused chunk is left out, including ones from " +
			"exchanges captured whole before the loss. The setting to change is that loss's (its left-out WARN and the " +
			"relay's \"capture dropped a chunk\" WARN carry reason=per_conn_cap or reason=memory_pressure): for " +
			"per_conn_cap, raise record.recordBuffer.maxMemoryPerConnection (env KEPLOY_RECORD_MAX_MEMORY_PER_CONN); for " +
			"memory_pressure, give the agent more memory (raise --memory-limit)"
	case leftOutUnansweredCause:
		return "The request these bytes answer was in flight when the capture of this already open connection " +
			"began (the recording started, a TLS hook attached, or the agent restarted, while it was sent), so it was never " +
			"captured: there is no setting to change, and the connection's later exchanges are recorded each with its own answer"
	case leftOutReset:
		return "reason=http2 stream reset: the call was reset (RST_STREAM) before it completed, so there is no " +
			"whole exchange to record, and a replay cannot reproduce the reset; the capture lost nothing. The reason " +
			"says who reset the call, with the code, and which half of it had not ended. A client's CANCEL is usually " +
			"its deadline: raise it and re-record. A server's reset is a call it failed or abandoned: its logs say why"
	case leftOutClientClosed:
		return "reason=the client closed partway: the app closed the connection before it had read the whole " +
			"response (its timeout, a cancelled call, or it wanted only the start; or its process exited, or the " +
			"recording's stop closed it, with the call in flight), so there is no whole exchange to " +
			"record, and a replay cannot reproduce the cut; the capture lost nothing. If the call timed out, raise the " +
			"app's timeout for it and re-record"
	case leftOutCloseNotRead:
		return "reason=the upstream's close was not read: the response has no Content-Length and is not chunked, " +
			"so only the upstream's close ends its body, and its read ended before that close (the recording stopped, " +
			"the upstream reset the connection, keploy's read of it broke or was aborted, or, in an observe-only " +
			"capture, the capture's stream ended without the connection's end marked on it), so the body is not known " +
			"to be whole and the exchange was left out to keep the recording true. No setting changes this: an " +
			"exchange whose upstream closes the connection after the whole body is recorded where the capture sees " +
			"that close, as keploy's proxy does, and an observe-only capture only where it marks the connection's end"
	}
	return "Re-run with --debug to see each mock left out and why it could not be recorded"
}

// emitOrder is what enforceReqMonotonic keeps of a session's mocks
// (Session.order), under emitMu.
type emitOrder struct {
	// lastReq is the latest ReqTimestampMock emitted on the session.
	lastReq time.Time
	// clampedOut is how many of its mocks the clamp left answered before they
	// were asked (countClampedOut); first names the first of them, and most is
	// the largest such inversion.
	clampedOut int
	first      string
	most       time.Duration
}

// enforceReqMonotonic clamps m.Spec.ReqTimestampMock to at least the
// session's latest request stamp + 1ns when a regression is detected, and
// updates the session's latest stamp. In debug builds we panic instead so
// regressions surface during testing. Thread-safe: holds emitMu while
// comparing + writing back. When it raises m's request stamp it returns the
// stamp m's parser gave it, and otherwise the zero time.
//
// Zero-valued ReqTimestampMock values pass through untouched
// (parsers that haven't populated them, e.g. tests with pre-built
// minimal mocks, shouldn't trigger the clamp).
//
// Raising the request stamp can push it PAST the response stamp on a mock
// that arrived perfectly well-ordered, and a replay without the proven switch
// leaves out a mock answered before it was asked
// (pkg.LeaveOutAnsweredBeforeAsked). Measured: a pair (req 17.820597769, res
// 17.607310086) leaves EmitMock inverted by 79.4ms. Whether it does is known
// only once the post-record hooks have run, so countClampedOut decides it
// after them, and ReportClampedOut says it once for the connection.
//
// The clamp does not repair the response stamp, deliberately. Two attempts to
// repair it by adjusting ResTimestampMock both regressed
// go-memory-load-mongo, and the second one narrowly:
//
//   - clamping every inverted window resurrected mocks the filter had been
//     discarding, and they were consumed ahead of the real ones: the lane
//     went from green to 52 "no matching mock" failures.
//   - carrying the response stamp along ONLY for the inversion introduced
//     here still broke record_build_replay_latest with candidates=0, while
//     record_build_replay_build passed. Same recording, different replay
//     binary, different outcome -- i.e. it produced recordings the
//     RELEASED replayer cannot consume. Those lanes exist to catch exactly
//     that.
//
// So ResTimestampMock is load-bearing at replay in ways this call site
// cannot see, and mutating it here is the wrong lever; a parser that knows
// its stamps may (zookeeper's hook does).
func (s *Session) enforceReqMonotonic(m *models.Mock) (raisedFrom time.Time) {
	req := m.Spec.ReqTimestampMock
	if req.IsZero() {
		return time.Time{}
	}
	s.emitMu.Lock()
	defer s.emitMu.Unlock()
	if s.order == nil {
		s.order = &emitOrder{lastReq: req}
		return time.Time{}
	}
	if req.Before(s.order.lastReq) {
		clamped := s.order.lastReq.Add(time.Nanosecond)
		if debugMonotonic.Load() {
			panic("supervisor.Session.EmitMock: out-of-order ReqTimestampMock detected; parser emitted a mock with a timestamp earlier than a previously-emitted mock on the same session — this violates I5 in PLAN.md and would cause wrong-mock selection at replay time")
		}
		m.Spec.ReqTimestampMock = clamped
		raisedFrom = req
		req = clamped
	}
	s.order.lastReq = req
	return raisedFrom
}

// countClampedOut counts m, after the post-record hooks, when the clamp
// raised its request stamp (enforceReqMonotonic, which gave raisedFrom, the
// stamp its parser gave it) and left it answered before it was asked: its
// parser stamped it well-ordered, and it is not any more. A replay without the
// proven switch leaves such a mock out (pkg.LeaveOutAnsweredBeforeAsked),
// unless its kind is placed by its window alone (models.WindowBound), which
// that rule never asks of. One its parser stamped answered before asked is
// warnAnsweredBeforeAsked's, said as it is recorded; one a hook carried back
// into order loses nothing.
func (s *Session) countClampedOut(m *models.Mock, raisedFrom time.Time) {
	// A mock the clamp did not raise is not its to count, whatever a hook
	// stamped on it since. One it raised has a session order to count in: the
	// clamp raises a stamp only past one it keeps there.
	if raisedFrom.IsZero() {
		return
	}
	req, res := m.Spec.ReqTimestampMock, m.Spec.ResTimestampMock
	if !res.Before(req) || res.Before(raisedFrom) || models.WindowBound(m.Kind) {
		return
	}
	s.emitMu.Lock()
	defer s.emitMu.Unlock()
	o := s.order
	if o.clampedOut == 0 {
		o.first = m.Name
	}
	o.clampedOut++
	o.most = max(o.most, req.Sub(res))
}

// ClampedOutMsg is the warning ReportClampedOut logs.
const ClampedOutMsg = "keeping this connection's requests in order left mocks answered before they were asked: a replay without KEPLOY_PROVEN leaves them out"

// ReportClampedOut says, once for the session, how many of its mocks the
// request clamp left answered before they were asked (countClampedOut), and
// nothing when it left none. The supervisor calls it as the session's parser
// returns: nothing is emitted on the session after that.
func (s *Session) ReportClampedOut() {
	if s == nil || s.Logger == nil {
		return
	}
	s.emitMu.Lock()
	o := s.order
	var n int
	var first string
	var most time.Duration
	if o != nil {
		n, first, most = o.clampedOut, o.first, o.most
		o.clampedOut = 0
	}
	s.emitMu.Unlock()
	if n == 0 {
		return
	}
	s.Logger.Warn(ClampedOutMsg,
		zap.String("connID", s.ClientConnID),
		zap.Int("mocks", n),
		zap.String("firstMock", first),
		zap.Duration("mostAnsweredBeforeAskedBy", most),
		zap.String("next_step", "the parser emitted these mocks out of their requests' order, and raising each one's request stamp "+
			"to keep the order put it after its response; a replay with KEPLOY_PROVEN=1 keeps them. Report the kind with this line"))
}

// AnsweredBeforeAskedMsg is the warning EmitMock logs for a mock its parser
// stamped answered before it was asked (warnAnsweredBeforeAsked).
const AnsweredBeforeAskedMsg = "a parser recorded a mock answered before it was asked: it stamped the mock's response before its request"

// answeredBeforeAskedWarnEvery is how often warnAnsweredBeforeAsked's WARN
// may be logged for each kind.
const answeredBeforeAskedWarnEvery = 10 * time.Second

// answeredBeforeAskedWarns limits warnAnsweredBeforeAsked's WARN,
// process-wide, keyed by the mock's kind: a parser that stamps its requests
// from the wrong clock does it on every connection.
var answeredBeforeAskedWarns = NewWarnLimiters(answeredBeforeAskedWarnEvery)

// warnAnsweredBeforeAsked says, as m is recorded, that its parser stamped it
// answered before it was asked: its response time before its request time. A
// correct parser never does: its request is read before its answer is
// written. The stamps are the parser's (an inversion enforceReqMonotonic, which
// runs after, makes itself is countClampedOut's). What it costs depends on the replay:
// one without the proven switch leaves a per-test mock like this out
// (pkg.LeaveOutAnsweredBeforeAsked), so a call it recorded is answered by
// another mock or by none, and said only there it is found as a miss, a
// recording later, far from the parser that stamped it.
func (s *Session) warnAnsweredBeforeAsked(m *models.Mock) {
	req, res := m.Spec.ReqTimestampMock, m.Spec.ResTimestampMock
	if s.Logger == nil || req.IsZero() || res.IsZero() || !res.Before(req) {
		return
	}
	fields := []zap.Field{zap.String("connID", s.ClientConnID), zap.String("mockName", m.Name),
		zap.String("kind", string(m.Kind)), zap.Time("reqTimestampMock", req), zap.Time("resTimestampMock", res),
		zap.Duration("answeredBeforeAskedBy", req.Sub(res))}
	ok, held := answeredBeforeAskedWarns.Allow(string(m.Kind))
	if !ok {
		s.Logger.Debug(AnsweredBeforeAskedMsg, fields...)
		return
	}
	if held > 0 {
		fields = append(fields, zap.Uint64("sameWarningsHeldBack", held))
	}
	s.Logger.Warn(AnsweredBeforeAskedMsg, append(fields, zap.String("next_step",
		"this kind's recorder stamped the request after its answer, a keploy bug: report it with this line. A replay without KEPLOY_PROVEN leaves a per-test mock like this out, and answers the call it recorded with another mock or with none"))...)
}

// debugMonotonic, when true, causes enforceReqMonotonic to panic on
// an out-of-order emission instead of clamping — surfacing parser
// bugs loudly in test binaries. Production builds leave this false
// so a timestamp regression silently clamps rather than crashing
// the agent; the clamp preserves matcher correctness either way.
// Tests that want strict checking set it via SetDebugMonotonic.
var debugMonotonic atomic.Bool

// SetDebugMonotonic toggles debug-build monotonicity enforcement.
// When enabled, EmitMock panics on an out-of-order ReqTimestampMock
// instead of clamping. Intended for test binaries; production should
// leave it disabled.
func SetDebugMonotonic(v bool) { debugMonotonic.Store(v) }
