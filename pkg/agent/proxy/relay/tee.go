package relay

import (
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/fakeconn"
	"go.keploy.io/server/v3/utils/stall"
	"go.uber.org/zap"
)

// KNOWN LIMITATION: the byte budget counts PAYLOAD only, so the real heap a
// connection can retain is a MULTIPLE of the configured cap. Each queued entry
// also costs a fakeconn.Chunk (88 B by unsafe.Sizeof: a slice header, two
// time.Times, a direction and a sequence number), and that is not charged.
//
// Measured retained heap at a saturated 64 MiB budget, by chunk size:
//
//	  16 B ->  449.5 MiB  (7.0x)
//	  64 B ->  165   MiB  (2.6x)
//	 256 B ->   90   MiB  (1.4x)
//	1448 B ->   72   MiB  (1.1x)   // MTU
//
// So maxMemoryPerConnection: 67108864 can retain ~450 MiB per direction per
// connection against a small-chunk peer. The fixed-slot channel this replaced
// bounded entries implicitly at 1024, so this is a real narrowing.
//
// It is left as-is deliberately, but note the honest reason: the overhead is
// ~10% at MTU and only falls under 1% above roughly 8.8 KB per chunk, so this
// is NOT negligible for small chunks — and small chunks are exactly the boot
// burst this rewrite exists to stop dropping. Charging per-entry overhead was
// implemented and reverted because it broke byte-precise cap enforcement at
// small caps (two existing cap tests failed) and the empty-queue exemption
// needed to compensate made the cap unenforceable in the other direction.
// A real fix needs both halves plus re-baselined cap tests.

// Drop-reason constants. Kept as exported strings so callers can
// branch on them in tests and assertions without importing internal
// types. Also forwarded verbatim into OnMarkMockIncomplete.
const (
	// DropMemoryPressure is no longer emitted. The tee used to refuse every
	// chunk while the memory guard paused recording, which cut the parser's
	// byte stream mid-frame: a framed parser (MySQL, Postgres, Mongo) that
	// cannot re-anchor after a hole then desynced for good, and a pause of
	// half a second ended capture on every pooled connection for the rest of
	// the recording. A pause is temporary, so the stream is now always
	// delivered whole; the mock manager drops, and counts, the mocks whose
	// request fell inside a pause (syncMock.SyncMockManager.AddMock), and the
	// recording suppresses the test cases that overlap one. Retained so
	// existing callers and dashboards that reference the string still compile.
	//
	// Deprecated: no longer produced.
	DropMemoryPressure = "memory_pressure"

	// DropPerConnCap — the per-connection byte cap would be exceeded
	// by admitting this chunk. This is the only backpressure drop the
	// tee reports: the queue is bounded by bytes, not by slot count.
	DropPerConnCap = "per_conn_cap"

	// DropChannelFull is no longer emitted. The tee used to stage chunks
	// in a fixed-slot channel and drop when it filled, which lost response
	// chunks during a boot burst and stranded their mocks. The queue is now
	// bounded solely by the per-connection byte cap, so a burst that fits
	// the cap is never dropped and one that does not is reported as
	// [DropPerConnCap]. Retained so existing callers and dashboards that
	// reference the string still compile.
	//
	// Deprecated: no longer produced; see [DropPerConnCap].
	DropChannelFull = "channel_full"

	// DropPaused — the direction was paused via KindPauseDir or a
	// TLS upgrade was in flight.
	DropPaused = "paused"

	// DropConsumerGone — the parser stopped reading its FakeConn, so
	// chunks already recorded could not be handed over. Reported once per
	// connection with the whole undelivered remainder, rather than silently,
	// so a lost tail is visible the way a BPF ring buffer's lost-sample
	// count is.
	DropConsumerGone = "consumer_gone"

	// DropDesynced — the tee had already desynced permanently (see
	// [isDesyncingDrop]) and the parser on the other end cannot re-anchor
	// its framer after a hole, so there is nothing left worth delivering.
	//
	// This is a CONSEQUENCE reason, not a cause: the loss that mattered was
	// reported once as [DropPerConnCap], and
	// [tee.onDesync] already fired for it. Everything after that would be
	// framed from the wrong offset — a length header read out of the middle
	// of a body — which yields no mocks and, in the postgres case that
	// motivated this, an attempted multi-gigabyte allocation from four bytes
	// of misread row data. So the chunk is refused instead of admitted.
	//
	// Deliberately NOT part of [isDesyncingDrop]: treating it as a desync
	// would re-enter the very branch that produced it. The desync latch is
	// one-shot so onDesync could not double-fire, but excluding it keeps the
	// predicate honest — this reason reports a connection that is ALREADY
	// desynced, it never establishes one.
	//
	// The forward path is untouched. A chunk refused here has already been
	// written to the real peer; only capture stops.
	DropDesynced = "desynced"
)

// tee is the accounting buffer between the forwarder goroutines and the
// FakeConn. For each direction the forwarder calls push(c), which appends
// to an in-memory queue and returns immediately; a drain goroutine pops
// from that queue and delivers to the FakeConn-facing channel.
//
// The indirection exists because fakeconn.FakeConn is the sole consumer
// of its read channel and we cannot instrument its Read path from here;
// the drain goroutine is the point where we learn that a chunk has
// moved out of relay-owned memory and into the FakeConn's internal
// buffer.
//
// # Why a queue and not a channel
//
// A buffered channel bounds by SLOT COUNT, but the resource that actually
// needs bounding is BYTES, and the two disagree badly: a boot burst of many
// small handshake chunks exhausts slots while using almost no memory, and a
// single large response does the reverse. When slots ran out the tee had no
// choice but to drop, and a dropped RESPONSE chunk strands its request so the
// mock is never emitted — the non-deterministic boot "no_mocks" loss.
//
// A single byte-bounded queue removes that failure mode outright rather than
// absorbing it in a second buffer: there is one FIFO, so wire order holds by
// construction; one counter, so the cap is exact rather than approximate; and
// one reason a chunk can ever be refused (the cap). push still never blocks,
// which is the load-bearing invariant for I1 — the forwarder must be free to
// return to Read immediately, since real traffic must never wait on recording.
//
// Lifetime: created by [newTee], started by [tee.start], stopped by
// [tee.close]. close is idempotent; callers typically defer it in Run.
type tee struct {
	dir    fakeconn.Direction
	logger *zap.Logger
	cap    int64
	onDrop func(reason string)

	// onDesync fires exactly once per tee, on the first dropped chunk.
	// Set by [New] from [Config.OnCaptureDesync]; nil is safe.
	//
	// A drop is not a lost mock, it is a lost STREAM POSITION. The parsers
	// downstream frame a byte stream (mongo, mysql, postgres all read a
	// length header and then that many bytes), so a hole does not cost one
	// message — the next header is read from the middle of a body and every
	// subsequent frame on that connection is garbage. onDrop's per-mock
	// [Session.MarkMockIncomplete] is therefore not enough: the next mock
	// emitted takes it (Session.EmitMock), while the damage is permanent and
	// connection-scoped. This hook exists so the owner can mark the span and
	// suppress the test cases recorded in it, instead of shipping them
	// mock-less for replay to fail on. It returns whether the hole costs the
	// owner's recording anything, and the tee warns of the hole only then
	// (see [Config.OnCaptureDesync]).
	onDesync func(reason string) bool
	// desynced is the latch push consults for [DropDesynced], and a stream
	// ended at its hole ends on (drain): it is set for good on the first
	// desyncing drop, once onDesync has returned, and never cleared, which
	// is exactly right — the stream position is lost permanently, so there
	// is no event that could legitimately clear it.
	desynced atomic.Bool

	// parserCanResync records whether the parser consuming this tee can
	// re-anchor its framer after a hole (integrations.GapResyncCapable).
	// Set by [New] from [Config.ParserCanResyncAfterGap]; the zero value is
	// the SAFE one — "cannot resync" — so a tee built without the answer
	// stops feeding rather than feeding garbage.
	//
	// Read-only after construction, so a plain bool rather than an atomic:
	// [New] sets it before the forwarder goroutines that call push exist,
	// and the relay never changes it mid-connection.
	parserCanResync bool

	// endAtHole, set by [New] from [Config.EndAtHole] for this direction,
	// ends the stream at its hole when the parser cannot re-align
	// (endsAtHole): drain ends out once desynced is set and every chunk
	// queued before the hole is delivered, calling it first with holeReason.
	// The tee then marks no mock incomplete for the hole (drop). Nil keeps
	// the stream open, fed nothing, until close. Read-only after
	// construction, like parserCanResync.
	endAtHole func(reason string)
	// holeReason is why the chunk that desynced this tee was lost: the
	// reason of its first desyncing drop. Storing it is what makes that drop
	// the first, so onDesync and the WARN fire once, not once per chunk. It
	// is stored before desynced is set, so a drain that sees desynced sees
	// it.
	holeReason atomic.Pointer[string]

	// mu guards q, qBytes and closed. It is never held across a send on
	// out, so a stalled consumer cannot block push.
	mu sync.Mutex
	// q is the pending-chunk FIFO. Order is the order push saw, which is
	// wire order.
	q []fakeconn.Chunk
	// qBytes is the exact number of bytes queued. Compared against cap
	// under mu, so unlike a lazily-updated counter the cap is a hard limit
	// rather than one that can be overshot by a chunk.
	qBytes int64
	// closed is set by close(); push refuses afterwards and drain exits
	// once q is empty.
	closed bool
	// awaiting is the destination chunks the forwarder wrote to a client
	// after its FIN that wait for the client's answer before they are
	// pushed or refused (client_took.go), oldest first. They are newer than
	// every chunk on q, and count as unconsumed for the capture watermark
	// (oldestUnconsumed). They are not counted against the tee's cap or
	// memory check until they are pushed, which is where a chunk dropped for
	// either is stamped: when the client's answer came. What waits is
	// bounded by what the client's socket takes before the client answers:
	// a client that reads acknowledges within a delayed acknowledgement
	// (sooner for bulk data), a closed one resets on the first chunk, and
	// for one that answers nothing the forwarder's Write blocks once the
	// socket's send buffer is full.
	awaiting []fakeconn.Chunk

	// wake is a capacity-1 doorbell. push signals it non-blockingly after
	// appending; drain waits on it when q is empty. A signal can be
	// coalesced or arrive spuriously — drain always re-reads q under mu,
	// so neither loses a chunk.
	wake chan struct{}

	// out is the FakeConn-facing channel. The drain goroutine sends
	// into it; the FakeConn reads from it.
	out chan fakeconn.Chunk

	// stallGrace bounds how long drain waits on a FULL out channel before
	// concluding the consumer is gone. Supplied by the caller via
	// [Config.ConsumerStallGrace]; see DefaultConsumerStallGrace for why it
	// bounds stalled time rather than total teardown time.
	stallGrace time.Duration
	// clock measures the stall window (stall.Meter): nil, the process's own
	// runnable clock, outside tests.
	clock stall.Clock

	// consumerGone is the FakeConn's close signal, supplied to [tee.start].
	// It fires only when the parser itself abandons the connection, which
	// is the sole condition under which a fully recorded chunk may be
	// thrown away.
	consumerGone <-chan struct{}

	// paused is set by the directive processor to suspend tee delivery
	// while still forwarding real bytes.
	paused atomic.Bool

	// drops counts dropped chunks for this direction. Exposed via
	// [tee.dropCount] for diagnostics and tests.
	drops atomic.Uint64

	// accepted is the running total of PAYLOAD BYTES this tee has
	// accepted, i.e. the absolute length of the byte stream the
	// consuming FakeConn will see. Incremented only on a successful
	// push, so a dropped chunk does not advance it.
	//
	// [tee.abandon] does skew it: chunks counted here are thrown away
	// undelivered, so accepted can end up permanently ahead of what the
	// FakeConn received. That is safe in the only way that matters —
	// abandon returns from drain, which ends the stream (endStream): its
	// reader reads io.EOF there, or fakeconn.ErrClosed if it was closed
	// first, so a discard watermark left stranded above the delivered total
	// ends the read rather than stalling it, and no byte ABOVE the
	// watermark can be lost to it (everything delivered is below it by
	// construction).
	//
	// It exists so the relay can name a position in the parser's stream
	// — "the parser must not see anything below offset N" — when it
	// consumes bytes it has already teed (see
	// fakeconn.FakeConn.DiscardBefore). A count of "chunks pending
	// somewhere in the pipeline" could not express that: the pipeline
	// spans a queue, a goroutine, a channel and a buffer, and the
	// answer has to hold across all four without quiescing any of them.
	accepted atomic.Int64

	// closedFlag mirrors closed for a lock-free fast path in push.
	closedFlag atomic.Bool
	// closeOnce guards the single shutdown.
	closeOnce sync.Once
	// done is closed once the drain goroutine has exited so tests and the
	// relay can wait for it deterministically.
	done chan struct{}
	// shutdown is closed by close() to wake a drain goroutine parked on an
	// empty queue. It is deliberately NOT consulted when delivering a
	// chunk: it is closed at teardown, so selecting on it there would pick
	// at random between delivering and discarding an already-recorded
	// chunk.
	shutdown chan struct{}

	// progress is how far this direction's capture has got, for the
	// capture watermark (watermark.go).
	progress teeProgress

	// consumed is how many bytes of this direction's stream have left the
	// FakeConn its parser reads (fakeconn.FakeConn.Consumed). Set by [New]
	// before the drain starts.
	consumed func() int64

	// readerLag, when positive, delays each chunk's delivery to the parser
	// until this long after it was read ([Config.ReaderLag]). Read-only
	// after construction.
	readerLag time.Duration

	// pushStart, when set, runs as push begins to admit a chunk: a test's
	// view of the tee at that instant. Nil outside tests. Read-only after
	// construction.
	pushStart func()

	// endingStream, when set, runs as endStream begins, before it decides
	// the stream's end: a test's view of the tee at that instant. It runs on
	// the drain goroutine, before done is signalled, so it must return. Nil
	// outside tests. Read-only after construction.
	endingStream func()
}

// newTee builds a tee. The drain goroutine does not run until [tee.start]
// is called with the consumer's close signal — the FakeConn that consumes
// readCh cannot be constructed until this tee exists, so binding the two
// is necessarily a second step.
func newTee(dir fakeconn.Direction, capBytes int64, chanBuf int, stallGrace time.Duration, onDrop func(reason string), logger *zap.Logger) *tee {
	return &tee{
		dir:        dir,
		logger:     logger,
		cap:        capBytes,
		stallGrace: stallGrace,
		onDrop:     onDrop,
		out:        make(chan fakeconn.Chunk, chanBuf),
		wake:       make(chan struct{}, 1),
		done:       make(chan struct{}),
		shutdown:   make(chan struct{}),
	}
}

// start launches the drain goroutine. consumerGone must be the close
// signal of the FakeConn reading [tee.readCh] (see fakeconn.FakeConn.Done);
// it is the only thing that permits drain to abandon a queued chunk, so a
// nil value means "deliver unconditionally" and a stopped consumer would
// then park the drain goroutine until close. Call exactly once.
func (t *tee) start(consumerGone <-chan struct{}) {
	t.consumerGone = consumerGone
	go t.drain()
}

// readCh returns the FakeConn-facing receive channel. Exposed so the
// relay can wrap it in a [fakeconn.FakeConn].
func (t *tee) readCh() <-chan fakeconn.Chunk { return t.out }

// dropCount returns the number of chunks dropped since construction.
// Safe to call concurrently.
func (t *tee) dropCount() uint64 { return t.drops.Load() }

// acceptedBytes returns how many payload bytes this tee has accepted —
// the absolute length of the stream its FakeConn will deliver. See the
// [tee.accepted] field comment for why the relay needs a stream
// position rather than a pending-chunk count.
func (t *tee) acceptedBytes() int64 { return t.accepted.Load() }

// setPaused toggles delivery. When paused, push immediately drops with
// reason [DropPaused] without consuming capacity.
func (t *tee) setPaused(p bool) { t.paused.Store(p) }

// push queues a chunk. Returns true on success, false on drop. A drop
// invokes onDrop with the reason string and does not alter the byte
// counter.
//
// push never blocks. It takes mu only to append, and mu is never held
// across a send on out, so a parser that has stopped reading cannot stall
// the forwarder — it can only fill the queue until the per-connection cap
// refuses further chunks.
//
// push also refuses a chunk once the tee has DESYNCED permanently and the
// parser cannot re-anchor after a hole — reason [DropDesynced]. This changes
// only what is captured: the forwarder has already written the payload to
// the real peer by the time it calls push, so the application sees the same
// bytes at the same time either way.
//
// Once the tee has been closed push silently returns false without
// invoking onDrop: the mock is already abandoned at that point, so
// additional "drop" notifications would just add noise. The same applies
// after [tee.abandon] has given up on the connection — it reports the loss
// once, with the total, and marks the tee closed so later pushes are
// refused rather than accepted into a queue no drain is left to serve.
// Returning false (not true) is what matters there: the caller uses it to
// decide whether the chunk was teed, and a false "yes" would both lose the
// chunk silently and keep re-arming the supervisor's pending-work watchdog.
func (t *tee) push(c fakeconn.Chunk) bool {
	return t.pushChunk(c, false)
}

// pushFromForwarder queues a chunk the forwarder held and releases the
// forwarder's held/heldSeq marks atomically with the append under t.mu, before
// unlocking and waking drain. That preserves the zero-gap handoff (the chunk
// is on t.q and counted in t.accepted before held clears) while guaranteeing
// that once drain delivers the chunk to the parser, the watermark never sees
// the already-consumed chunk still pinned in the forwarder's hand.
func (t *tee) pushFromForwarder(c fakeconn.Chunk) bool {
	return t.pushChunk(c, true)
}

func (t *tee) pushChunk(c fakeconn.Chunk, releaseHeld bool) bool {
	if t.closedFlag.Load() {
		if releaseHeld {
			t.noteReleased()
		}
		return false
	}
	if t.paused.Load() {
		t.drop(DropPaused)
		if releaseHeld {
			t.noteReleased()
		}
		return false
	}
	// Permanently desynced AND the parser has no way back. Refuse.
	//
	// Ordered AFTER the pause check so a paused tee keeps reporting
	// DropPaused exactly as before — a pause is requested, and the
	// SessionOnAbort path depends on that cheap reason — and BEFORE the
	// cap check so the remainder of a dead connection is attributed to the
	// desync that killed it instead of re-reporting per_conn_cap for every
	// later chunk.
	//
	// The check is per DIRECTION, because a tee is: a hole in C2D corrupts
	// only the request framer, and the response direction of the same
	// connection may still be framing perfectly. Gating both on either
	// would throw away capture that is still good.
	if !t.parserCanResync && t.desynced.Load() {
		t.drop(DropDesynced)
		if releaseHeld {
			t.noteReleased()
		}
		return false
	}
	if t.pushStart != nil {
		t.pushStart()
	}
	// No memory-pressure check here, on purpose: a pause is temporary, and
	// a chunk refused during one would be a hole in a framed stream that
	// most parsers cannot step over, ending the connection's capture for
	// the rest of the recording (see [DropMemoryPressure]). The cap below
	// bounds what one connection can queue whatever the pressure.
	n := int64(len(c.Bytes))

	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		if releaseHeld {
			t.noteReleased()
		}
		return false
	}
	if t.qBytes+n > t.cap {
		t.mu.Unlock()
		t.drop(DropPerConnCap)
		if releaseHeld {
			t.noteReleased()
		}
		return false
	}
	t.q = append(t.q, c)
	t.qBytes += n
	// Counted under mu, with the append that makes the chunk visible.
	// Outside the lock there is a window where a chunk is queued but
	// uncounted, and a reader of acceptedBytes that lands in it would
	// name a stream position short of what the FakeConn will deliver.
	t.accepted.Add(n)
	if releaseHeld {
		t.progress.held.Store(0)
		t.progress.heldSeq.Store(0)
	}
	t.mu.Unlock()
	if releaseHeld {
		t.progress.changed.wake()
	}

	// Doorbell. Non-blocking: a pending token already tells drain there is
	// work, and drain re-checks the queue under mu, so coalescing is safe.
	select {
	case t.wake <- struct{}{}:
	default:
	}
	return true
}

// drop bumps counters and notifies. Kept small so push stays inlineable.
//
// Logging cadence is exponential (drops_total ∈ {1, 2, 4, 8, ...}) at
// Debug so the first drop on a connection surfaces when --debug is on
// while sustained backpressure produces O(log N) emissions instead of
// O(N). Drops are an internal-pipeline signal, not a user-facing
// problem (the forward path is unaffected; only mock recording is
// impacted), so the level is Debug — operators investigating
// "incomplete mock" enable --debug to see them, normal runs stay
// quiet. Subsequent drops still increment drops_total and fire onDrop
// unchanged — only the log emission is rate-limited.
// isDesyncingDrop reports whether losing a chunk for this reason leaves the
// downstream parser stranded mid-frame.
//
// The test is "did the capture pipeline lose bytes the parser was going to
// need", not "was a mock affected". [DropPerConnCap] is unilateral: the
// parser is mid-stream and simply never receives those bytes. [DropPaused] is not — see the caller.
// Nor is [DropDesynced]: that one is emitted BECAUSE the tee is already
// desynced, so counting it here would make the predicate self-feeding.
func isDesyncingDrop(reason string) bool {
	return reason == DropPerConnCap
}

// capturesCut counts the tees whose first hole cost the recording something
// (Config.OnCaptureDesync), process-wide: each is one direction of one
// connection, counted once. The hole's WARN carries it, so dozens of
// connections cut for one cause read as dozens, not as one line.
var capturesCut atomic.Uint64

// firstHole reports whether a drop for reason is this tee's hole: its first
// desyncing drop. It stores the reason (holeReason) when it is.
func (t *tee) firstHole(reason string) bool {
	if !isDesyncingDrop(reason) || t.desynced.Load() {
		return false
	}
	r := reason
	return t.holeReason.CompareAndSwap(nil, &r)
}

func (t *tee) drop(reason string) {
	n := t.drops.Add(1)
	// A stream ended at its hole tells its parser where the hole is (see
	// [Config.EndAtHole]): a mark would void whichever mock the parser emits
	// next, which is one from before the hole, since it runs behind its
	// capture. So neither the chunk lost at the hole nor those refused after
	// it mark one.
	hole := isDesyncingDrop(reason) || reason == DropDesynced
	if t.onDrop != nil && !(hole && t.endsAtHole()) {
		t.onDrop(reason)
	}
	// The first UNINTENDED drop desyncs this connection's capture
	// permanently — see the onDesync field comment. Report it ONCE at Warn,
	// not Debug: from here on, every mock this connection would have
	// produced is silently absent, and a test case recorded against it
	// replays as match_phase=no_mocks. That is the one thing this package
	// promises never to do quietly.
	//
	// DropPaused is excluded deliberately. A pause is requested by the
	// parser (to suspend capture while still forwarding) and by
	// SessionOnAbort, which pauses precisely so teardown chunks take the
	// cheap drop path — the parser either knows about the gap or the
	// connection is already ending. Treating that as a desync would fire
	// this warning on every normal abort and cancel a relay that is already
	// shutting down.
	if t.firstHole(reason) {
		// Report the hole first, so the owner can suppress the test cases
		// that overlap it instead of shipping them mock-less: the owner
		// stops the connection's recording at the hole, and the span of
		// what it carries from then on is open before push refuses what
		// follows the hole (desynced), before a stream ended at its hole
		// ends and its parser can return, and before the WARN below is
		// written. Reported after them, the traffic in between was in no
		// span.
		costs := true
		if t.onDesync != nil {
			costs = t.onDesync(reason)
		}
		t.desynced.Store(true)
		// Warned of only when it costs the recording something: a hole as
		// the owner's recording stops is the end of the connection, and the
		// WARN would say that every test case recorded from then on is left
		// out when none is.
		var cut uint64
		if costs {
			cut = capturesCut.Add(1)
		}
		if costs && t.logger != nil {
			// Say what the owner actually does: onDesync starts suppression
			// that follows the connection's ACTIVITY
			// (syncMock.UnrecordedConn), not the test cases that used it.
			// Also for a parser that re-aligns: when it re-aligns is known
			// only once it gets there, and it can be a full queue behind.
			msg := "relay: capture dropped a chunk; this direction is no longer fed to the parser, so the connection records no further mocks"
			next := "the app's traffic is unaffected. From here on, every test case recorded while this connection carries traffic is left out of the recording rather than saved without its mocks: all of them, not only the ones that used this connection, so on a busy pooled connection that can be every later test case"
			if t.parserCanResync {
				msg = "relay: capture dropped a chunk; the parser re-aligns on the next message it can frame, and the exchanges the hole cut are not recorded"
			}
			if reason == DropPerConnCap {
				next += ". reason=per_conn_cap: record.recordBuffer.maxMemoryPerConnection bounds this connection's capture buffer"
			}
			t.logger.Warn(msg,
				zap.String("dir", t.dir.String()),
				zap.String("reason", reason),
				zap.Uint64("capturesCut", cut),
				zap.String("next_step", next+". capturesCut counts the connection directions a capture hole has cut so far in this process"),
			)
		}
		// Wake a drain parked on an empty queue: a stream ended at its hole
		// ends now if nothing before the hole is left to deliver.
		if t.endsAtHole() {
			select {
			case t.wake <- struct{}{}:
			default:
			}
		}
	}
	if t.logger != nil && n&(n-1) == 0 {
		// n is a power of two (1, 2, 4, 8, ...) — log this drop.
		t.logger.Debug("relay: tee drop",
			zap.String("dir", t.dir.String()),
			zap.String("reason", reason),
			zap.Uint64("drops_total", n),
		)
	}
}

// drain moves chunks from the queue to the FakeConn-facing channel in FIFO
// order, then ends the stream (endStream) and signals done.
//
// Delivery is a blocking send. That is the point: a parser that is merely
// slow — the boot burst this path exists for, or a node under load — must
// not cost a recorded chunk, and no deadline can tell "slow" apart from
// "gone".
//
// There are exactly two escapes, and they differ by phase:
//
//   - consumerGone, always. It fires when the parser closes its FakeConn,
//     i.e. when it has genuinely stopped reading, so delivery is pointless.
//     This is the precise signal and the only one available mid-connection.
//   - the stall timer, ONLY after close(). Mid-connection there is no bound
//     at all: the parser is alive, the relay keeps forwarding real bytes
//     regardless, and backpressure is already expressed by the byte cap.
//     Bounding a live connection would throw its recording away and close
//     out under a reader that is still going, handing it a premature EOF.
//     After close() something must terminate the drain, because relay
//     teardown waits on waitDone — hence the bound, and hence its scope.
//
// Either escape is a verdict about the CONNECTION, not the chunk in hand, so
// both go through abandon: it drops the whole remaining queue, reports the
// loss once with the total, and marks the tee closed so no later push is
// accepted into a queue that no drain is left to serve.
func (t *tee) drain() {
	// End the stream, then signal done, in that order: the relay's teardown
	// waits on done and then closes the FakeConns, so that close comes after
	// endStream has read consumerGone. Signalled first, it could land before
	// that read and leave open a stream that ended normally (ErrClosed).
	// look is the drain's look at a parser that takes none of what it was
	// handed while its connection is open (parserLook): it is not abandoned
	// for that, but the process's stacks are written down once
	// (parserStalled). Armed as the drain waits, on an empty queue or a full
	// channel, it goes on across chunks, so it measures from when the parser
	// last took anything, however few bytes wait.
	var look parserLook
	defer func() {
		look.stop()
		t.endStream()
		close(t.done)
	}()
	for {
		t.mu.Lock()
		if len(t.q) == 0 {
			// A stream ended at its hole ends here: push queues nothing
			// after the hole, so every chunk teed before it is delivered.
			// Checked under mu, and before closed: a chunk queued before the
			// hole is in q by the time desynced is set (the forwarder
			// queues, then loses the next chunk), and a connection that
			// closes after the hole still ends at it.
			if t.endsAtHole() && t.desynced.Load() {
				t.mu.Unlock()
				reason := DropDesynced
				if r := t.holeReason.Load(); r != nil {
					reason = *r
				}
				t.endAtHole(reason)
				return
			}
			if t.closed {
				t.mu.Unlock()
				return
			}
			t.mu.Unlock()
			select {
			case <-t.wake:
			case <-t.shutdown:
			case <-t.armLook(&look):
				t.lookedAt(&look, len(t.out))
			}
			continue
		}
		c := t.q[0]
		t.q[0] = fakeconn.Chunk{} // release the reference for GC
		t.q = t.q[1:]
		t.qBytes -= int64(len(c.Bytes))
		if len(t.q) == 0 {
			// Drop the backing array so a connection that burst once does
			// not pin its high-water-mark allocation for its whole life.
			t.q = nil
		}
		// Off the queue and not yet consumed by the parser: the watermark
		// follows it from here (teeProgress.delivered), under the same
		// lock, so no look finds it in neither place.
		t.noteDeliveringLocked(c)
		t.mu.Unlock()

		if t.readerLag > 0 && !t.lagDelivery(c) {
			return
		}

		// Fast path: deliver without blocking whenever out has room. This
		// is the overwhelmingly common case, and doing it first means the
		// escapes below are only ever reached when out is genuinely full —
		// so a chunk we could have delivered is never abandoned in a race
		// against a teardown signal.
		select {
		case t.out <- c:
			continue
		default:
		}

		// out is full, so the consumer is behind. Wait for it.
		//
		// The bound here is a STALL bound, not a flush budget: the timer is
		// per chunk, and the send completes the moment the consumer frees a
		// single slot. So a consumer that is merely slow — the boot burst
		// this path exists for, or a loaded node — always gets every chunk
		// no matter how long the connection's teardown takes in total; only
		// one that frees NO slot for the whole window is abandoned. Bounding
		// the whole flush instead, as a single deadline across all remaining
		// chunks would, is what makes a timeout fire under stress and drop
		// exactly the data this path exists to keep.
		//
		// consumerGone is the precise signal and is preferred whenever it is
		// available: a parser that closed its FakeConn is released instantly
		// rather than after a stall window. The timer only covers the case
		// consumerGone cannot — a parser that stopped reading WITHOUT
		// closing, where the relay is already blocked in waitDone and will
		// not reach its own stream Close. Without it that is a deadlock.
		// Mid-connection, blocking here is the CORRECT answer and the only
		// safe one. The parser is alive, just behind; the relay keeps
		// forwarding real bytes regardless, and backpressure is already
		// expressed by the byte cap — push keeps queueing until PerConnCap
		// and then refuses with DropPerConnCap. Abandoning here instead would
		// throw away a live connection's recording AND close out underneath a
		// parser that is still reading, handing it a premature io.EOF.
		//
		// So the stall bound applies ONLY once close() has been called, where
		// something must eventually terminate the drain or relay teardown
		// (which waits on waitDone) would hang.
		//
		// The window is counted in time this process could RUN, not wall
		// time. A process that gets no CPU for a while (an overloaded node, a
		// CPU-throttled container, a frozen one) is not a consumer that
		// stopped reading: its consumer cannot run either, and when the CPU
		// comes back a wall-clock timer has long expired and wins the race
		// against a consumer that is about to take the chunk. That abandoned
		// a live consumer's chunks (TestTee_SlowConsumerLosesNothing, at
		// host load 9). See utils/stall for how the time is measured.
		//
		// look watches the parser here too: a look armed before close() goes
		// on; a drain that first waits after close() has the stall bound's
		// own verdict to say it.
	deliver:
		for {
			var meter *stall.Meter
			var stallC <-chan time.Time
			var closing <-chan struct{}
			if t.closedFlag.Load() {
				meter = stall.NewMeter(t.clock, t.stallGrace)
				stallC = meter.Wait()
			} else {
				// Still open, so no bound — but a drain parked here must still
				// learn that close() happened, or it would block forever and
				// hang the relay teardown that waits on waitDone.
				closing = t.shutdown
			}

			for {
				select {
				case t.out <- c:
					meter.Stop()
					break deliver

				case <-t.consumerGone:
					// The parser closed its FakeConn: nothing will read this,
					// and the verdict covers the whole connection, not just
					// the chunk in hand.
					meter.Stop()
					t.abandon(c)
					return

				case <-t.armLook(&look):
					t.lookedAt(&look, len(t.out)+1)
					continue

				case <-stallC:
					if !meter.Expired() {
						stallC = meter.Wait()
						continue
					}
					// Out full, and the consumer freed nothing, for a whole
					// window of time the process could run, after close().
					// Conclude once and act on it — re-deciding per chunk
					// would pay the window N times over and turn teardown
					// into minutes, which is what made bounding the whole
					// flush tempting in the first place. Deciding once gets
					// both: a progressing consumer never trips the window, a
					// stopped one costs one window total.
					stalled := meter.Stalled()
					meter.Stop()
					look.stop()
					_, waiting := t.parserWaiting()
					parserStalled(t.logger, t.dir, stalled, len(t.out)+1, waiting)
					t.abandon(c)
					return

				case <-closing:
					// close() fired while we were parked. Loop once to re-arm
					// with the stall bound now that one is required. At most
					// two iterations (open -> closed), so this cannot spin.
				}
				continue deliver
			}
		}
	}
}

// abandon gives up on a chunk that could not be delivered plus everything
// still queued behind it, and reports the loss.
//
// Loss must be visible: the kernel's BPF ring buffer exports a lost-sample
// count for exactly this reason, and a capture pipeline that discards
// silently is indistinguishable from one that recorded nothing. So this
// reports through onDrop — once, with the total — rather than only bumping
// an internal counter.
func (t *tee) abandon(held fakeconn.Chunk) {
	_ = held // counted below along with the queue; named for the reader

	t.mu.Lock()
	lost := len(t.q) + 1
	// Dropping the slice releases the whole backing array; zeroing each entry
	// first would only add an O(n) pass under the same mutex push contends on.
	t.q = nil
	t.qBytes = 0
	// Nothing will consume what was delivered either: its parser is gone.
	t.progress.delivered = nil
	// Mark the tee dead. drain is about to return, so from here on NOTHING
	// will deliver a queued chunk — a push that kept succeeding would append
	// to a queue with no consumer and report success for a chunk that is
	// already lost, which is worse than the leak this whole path fixes. It
	// would also keep arming the supervisor's pending-work watchdog, whose
	// eventual hang verdict abandons the connection's recording wholesale.
	t.closed = true
	t.mu.Unlock()
	t.closedFlag.Store(true)

	t.drops.Add(uint64(lost))
	if t.onDrop != nil {
		t.onDrop(DropConsumerGone)
	}
	if t.logger != nil {
		t.logger.Debug("relay: tee abandoned undelivered chunks",
			zap.String("dir", t.dir.String()),
			zap.Int("chunks", lost),
		)
	}
}

// endStream ends the FakeConn's stream as drain returns: it closes out, so
// its reader reads io.EOF once it has taken what out holds, unless the reader
// was closed first (consumerGone). That stream is left open, so its reader
// reads fakeconn.ErrClosed there instead: the session closed it (the
// supervisor's abort, or the dispatcher once its parser has returned) while
// the capture could still send, and what the connection did after is not the
// stream's. Closing it would make the session's close read as the
// connection's end to a reader behind its capture, one that gets to the end
// only after the connection has ended, while a reader that waited there read
// ErrClosed: the HTTP parser records a call that got no answer with the fault
// its end says the upstream gave (noAnswerFault). The two events are ordered
// here, on the one goroutine that ends the stream: a close seen before the
// end leaves the stream open, and one that comes after the end finds it
// ended, and its reader reads io.EOF, as a reader closed by the relay's
// teardown does. A closed FakeConn never waits on its channel, so nothing
// blocks on one left open.
func (t *tee) endStream() {
	if t.endingStream != nil {
		t.endingStream()
	}
	select {
	case <-t.consumerGone:
	default:
		close(t.out)
	}
}

// close stops the tee. After close returns push is a no-op (returns
// false) and the drain goroutine finishes once the queue is empty.
// close is idempotent.
func (t *tee) close() {
	t.closeOnce.Do(func() {
		t.mu.Lock()
		t.closed = true
		t.mu.Unlock()
		t.closedFlag.Store(true)
		// Wake a drain parked on an empty queue so it can observe closed.
		close(t.shutdown)
	})
}

// await sets c aside until the client's answer decides it (client_took.go):
// it is neither queued nor refused yet, and the capture watermark counts it as
// unconsumed. Called on the forwarder, which hands c directly from held into
// awaiting under t.mu so a look never misses it and an immediate settle cannot
// leave a stale held stamp behind.
func (t *tee) await(c fakeconn.Chunk) {
	t.mu.Lock()
	t.awaiting = append(t.awaiting, c)
	t.progress.held.Store(0)
	t.progress.heldSeq.Store(0)
	t.mu.Unlock()
}

// awaitingLen is how many chunks wait for the client's answer.
func (t *tee) awaitingLen() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.awaiting)
}

// firstAwaiting is the oldest chunk waiting for the client's answer; ok is
// false when none is.
func (t *tee) firstAwaiting() (c fakeconn.Chunk, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.awaiting) == 0 {
		return fakeconn.Chunk{}, false
	}
	return t.awaiting[0], true
}

// doneAwaiting lets go of the oldest chunk waiting for the client's answer,
// once it was pushed (it is on the queue now) or refused. The backing array
// is let go of with the last one. One refused never comes on the stream, so a
// reader waiting on it is told (Relay.StreamedBefore). The wake runs after
// t.mu is let go of (deferred first, it runs last): waker.woken runs on this
// goroutine inside the wake, and a test's look there
// (TestTee_AwaitingBeforeAndToldWhenLetGo, through seenAsTold, looks with
// awaitingBefore) takes t.mu. Were the wake under t.mu, a reader on another
// goroutine would only wait for the unlock; the order is there for the look
// on this goroutine.
func (t *tee) doneAwaiting() {
	defer t.progress.changed.wake()
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.awaiting) == 0 {
		return
	}
	t.awaiting[0] = fakeconn.Chunk{}
	t.awaiting = t.awaiting[1:]
	if len(t.awaiting) == 0 {
		t.awaiting = nil
	}
}

// waitDone blocks until the drain goroutine has exited. Used by the relay
// teardown and by tests.
func (t *tee) waitDone() { <-t.done }

// endsAtHole reports whether this tee ends its stream at its hole (see
// [Config.EndAtHole]): its parser asked for it and cannot re-align, so it is
// fed nothing after the hole.
func (t *tee) endsAtHole() bool { return t.endAtHole != nil && !t.parserCanResync }
