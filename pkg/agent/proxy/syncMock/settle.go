package manager

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils/stall"
)

// settle.go holds a test case until its verdict under the rule for unrecorded
// traffic (unrecorded.go) is final.
//
// The rule leaves out a test case whose window overlaps a span in which one of
// its connections could not be recorded. Some of those spans are only known
// late. A parser that fails stops its connection from where it had got to,
// which it learns only when it fails, and it runs behind the traffic (in RCA
// #2, by ten minutes). And a capture reader sharded by NUMA node can hand the
// response of a test case over before another shard's refused push of that
// test case's query. A test case checked as it completes is then saved without
// its mocks.
//
// So a capture that can tell when a verdict is final (a Watermark) has its test
// cases held until it is, and checked then. The hold is bounded, in time and in
// bytes: a parser minutes behind must not cost the agent its memory, nor hold
// the recording back for minutes. What the bound releases is checked against
// what is known by then, and counted (Held.Unsettled).

// Watermark tells when the rule's verdict for a test case is final: every span
// that could still overlap its window is known.
type Watermark interface {
	// Settled reports whether the verdict for a test case of pod (namespace
	// and pod; either "" when not known) recorded over [start, end] is final.
	Settled(namespace, pod string, start, end time.Time) bool
}

// Fenced is a Watermark whose settled verdict needs one more barrier: the
// mocks handed on before it settled must have got to where a drop of theirs is
// told (a DaemonSet agent streams its mocks on through a channel, and the
// stream can still drop one). The hold opens a fence for a test case once
// Settled says so, and releases it when the fence has been passed.
type Fenced interface {
	// Fence opens a barrier behind every mock handed on so far, and returns
	// its token (never 0).
	Fence() uint64
	// Passed reports whether every mock handed on before the token's Fence
	// has got through.
	Passed(token uint64) bool
}

// Explainer is a Watermark that can say what keeps a verdict from being final,
// for a test case the hold's bound lets go (Held.HeldBy).
type Explainer interface {
	// HeldBy says what keeps the verdict for a test case of pod recorded over
	// [start, end] from being final, once it waits on the fence with token
	// fence (Fenced; 0 when none was opened): nil when nothing does. What it
	// returns is formatted only when it is told.
	HeldBy(namespace, pod string, start, end time.Time, fence uint64) fmt.Stringer
}

// Backlog is a Watermark that can also tell whether the capture may still
// emit a test case or a mock captured before a time: a reader or a parser has
// not got past it. A recording's stop drains the agent's streams until it
// cannot (the agent's /record/pending, the CLI's drain).
type Backlog interface {
	PendingBefore(before time.Time) bool
}

// HeldProgressor is a Watermark that can count the progress of what keeps the
// verdict for a test case of pod recorded over [start, end] from being final:
// a count that moves whenever it gets further (a parser behind its window
// consumes bytes or returns, the queue a mock of its window waits in moves),
// and not for what does not hold it (another connection's parser, a capture
// that is busy elsewhere). The hold lets a test case go unsettled only once
// that has not moved for its bound.
type HeldProgressor interface {
	HeldProgress(namespace, pod string, start, end time.Time) uint64
}

const (
	// TestCaseHoldMax bounds how long a test case is held for its verdict
	// while what keeps it from being final makes no progress (HeldProgressor,
	// else since it came), in the time the process could run (utils/stall):
	// a busy capture working through its backlog, or one starved of CPU, does
	// not have its test cases let go unsettled for taking long.
	//
	// It outlasts the mock stream's own bound (outChanStall, looked at every
	// stall.CheckEvery of it): a test case held for a mock of its window
	// queued for a consumer that took nothing since the last hand-on is let
	// go once the queue has given that mock up and recorded its test as
	// dropped (it is then left out), not just before, saved without it. Both
	// stalls start at that hand-on (HandOnProgress).
	TestCaseHoldMax = outChanStall + 2*time.Second
	// TestCaseHoldBytes bounds the bytes of test cases held at once: past
	// it, the oldest are released first.
	TestCaseHoldBytes int64 = 32 << 20
	// TestCaseHoldTick is how often held test cases are looked at again.
	TestCaseHoldTick = 20 * time.Millisecond
)

// Held is a test case the hold releases.
type Held struct {
	TC             *models.TestCase
	Namespace, Pod string
	// Unsettled: released by the hold's bound before its verdict was final.
	// It is checked against what is known, and may lack mocks.
	Unsettled bool
	// HeldBy is, for one Unsettled, what kept its verdict from being final
	// when the bound let it go (Explainer): nil when the watermark cannot say.
	HeldBy fmt.Stringer
}

type heldEntry struct {
	Held
	// stallFrom is the hold's clock (Runnable) when what keeps the verdict
	// from being final last moved (progress, counted: it was read), or when
	// the test case came, or, while it waits behind an earlier one of its
	// pod, when what holds that one last moved.
	stallFrom time.Duration
	progress  uint64
	counted   bool
	size      int64
	// fence is the token of the barrier opened once its verdict settled
	// (Fenced); 0 until then.
	fence uint64
}

// TestCaseHold holds test cases until their verdict is final (Watermark), in
// the order they came per pod. Not safe for concurrent use: the one loop that
// takes the test cases owns it.
type TestCaseHold struct {
	w        Watermark
	maxAge   time.Duration
	maxBytes int64
	q        []heldEntry
	bytes    int64
	// clk measures maxAge (utils/stall). hold holds the process clock while
	// any test case is held, so it costs no sampling while none is (release
	// lets it go); nil for a test's clock.
	clk     stall.Clock
	hold    func() func()
	release func()
}

// NewTestCaseHold holds test cases for w, for at most maxAge each without
// progress (TestCaseHoldMax) and maxBytes in all (TestCaseHoldBytes).
func NewTestCaseHold(w Watermark, maxAge time.Duration, maxBytes int64) *TestCaseHold {
	return &TestCaseHold{w: w, maxAge: maxAge, maxBytes: maxBytes, clk: stall.ProcessClock(), hold: stall.Hold}
}

// Add holds tc, of pod (namespace, pod; either "" when not known). Release
// hands it back, at once when its verdict is final already.
func (h *TestCaseHold) Add(tc *models.TestCase, namespace, pod string) {
	if h.hold != nil && h.release == nil {
		h.release = h.hold()
	}
	size := testCaseSize(tc)
	h.q = append(h.q, heldEntry{Held: Held{TC: tc, Namespace: namespace, Pod: pod}, stallFrom: h.clk.Runnable(), size: size})
	h.bytes += size
}

// idle lets the process clock go once nothing is held.
func (h *TestCaseHold) idle() {
	if len(h.q) == 0 && h.release != nil {
		h.release()
		h.release = nil
	}
}

// Len is how many test cases are held.
func (h *TestCaseHold) Len() int { return len(h.q) }

// Drain hands back every test case still held, settled or not, and holds none
// after: what its stream had taken when it ended without sending them.
func (h *TestCaseHold) Drain() []*models.TestCase {
	out := make([]*models.TestCase, 0, len(h.q))
	for _, e := range h.q {
		out = append(out, e.TC)
	}
	h.q, h.bytes = nil, 0
	h.idle()
	return out
}

// EarliestStarts calls fn once for each pod it holds test cases of, with the
// earliest request time among them: every test case of the pod still to be
// checked that has come to the hold starts no earlier (Spans.CheckedBefore).
func (h *TestCaseHold) EarliestStarts(fn func(namespace, pod string, start time.Time)) {
	type podKey struct{ ns, pod string }
	earliest := make(map[podKey]time.Time, 1)
	for _, e := range h.q {
		k := podKey{e.Namespace, e.Pod}
		if at, ok := earliest[k]; !ok || e.TC.HTTPReq.Timestamp.Before(at) {
			earliest[k] = e.TC.HTTPReq.Timestamp
		}
	}
	for k, at := range earliest {
		fn(k.ns, k.pod, at)
	}
}

// Bytes is about how many bytes the held test cases take.
func (h *TestCaseHold) Bytes() int64 { return h.bytes }

// Oldest is the earliest end of a test case held (TestCase.CompletedAt: a
// gRPC one's is its response's), zero when none is. A stop waits while it is
// at or before the stop (NoteHeld). One with no wire time at all says
// nothing of when it ran and is skipped: taken as zero, it would say that
// nothing is held.
func (h *TestCaseHold) Oldest() time.Time {
	var oldest time.Time
	for _, e := range h.q {
		end := e.TC.CompletedAt()
		if end.IsZero() {
			continue
		}
		if oldest.IsZero() || end.Before(oldest) {
			oldest = end
		}
	}
	return oldest
}

// Release returns the test cases whose verdict is final, and those the bounds
// release, in the order they came per pod: one waits behind an earlier one of
// its pod that is still held (a pod's test cases are named in that order).
//
// When the watermark is Fenced, all settled entries that still need a fence
// (including contiguous settled entries queued behind a fence-waiting entry of
// the same pod) are checked first and then share a single Fence() call opened
// strictly AFTER every Settled check in the batch returned true. That preserves
// the barrier invariant (every mock of every batched test case is already ahead
// of the fence marker) while lifting per-pod throughput from 1 TC per tick
// (50 TC/s) to unbounded batches per tick.
func (h *TestCaseHold) Release() []Held {
	if len(h.q) == 0 {
		return nil
	}
	now := h.clk.Runnable()
	over := h.bytes - h.maxBytes
	f, fenced := h.w.(Fenced)
	type podKey struct{ ns, pod string }
	type blockState struct {
		from      time.Duration
		fenceOnly bool
	}
	// blocked is, for each pod whose first held test case stays, where that
	// one's stall began (stalled) and whether every earlier held entry of that
	// pod is already settled (waiting only on its fence).
	var blocked map[podKey]blockState
	var needFence []int
	var out []Held
	keep := h.q[:0]
	for _, e := range h.q {
		k := podKey{e.Namespace, e.Pod}
		bs, behind := blocked[k]
		release := false
		switch {
		case over > 0:
			// Past the byte budget: the oldest go first, settled or not.
			release = true
			e.Unsettled = !h.final(&e)
		case behind:
			// Held behind an earlier one of its pod, it is held by what
			// holds that one: its stall runs from that one's, not from when
			// it came, or it would be let go the moment that one goes, for
			// the time it waited behind it.
			e.stallFrom = max(e.stallFrom, bs.from)
			// When every earlier entry of this pod is blocked only on its
			// fence, pre-check Settled so contiguous settled entries share one
			// batch fence opened after this loop (stopping at the first
			// unsettled entry so a stalled parser never causes O(Q) watermark
			// checks). Order is unchanged: release stays false while behind.
			if fenced && bs.fenceOnly && e.fence == 0 {
				if h.w.Settled(e.Namespace, e.Pod, e.TC.HTTPReq.Timestamp, e.TC.HTTPResp.Timestamp) {
					needFence = append(needFence, len(keep))
				} else {
					bs.fenceOnly = false
					blocked[k] = bs
				}
			}
		default:
			settled := h.w.Settled(e.Namespace, e.Pod, e.TC.HTTPReq.Timestamp, e.TC.HTTPResp.Timestamp)
			switch {
			case settled && !fenced:
				release = true
			case settled && fenced && e.fence != 0 && f.Passed(e.fence):
				release = true
			case h.stalled(&e, now) >= h.maxAge:
				if settled && fenced {
					if e.fence == 0 {
						e.fence = f.Fence()
					}
					if f.Passed(e.fence) {
						release = true
						break
					}
				}
				release, e.Unsettled = true, true
			default:
				if blocked == nil {
					blocked = make(map[podKey]blockState)
				}
				if settled && fenced {
					if e.fence == 0 {
						needFence = append(needFence, len(keep))
					}
					blocked[k] = blockState{from: e.stallFrom, fenceOnly: true}
				} else {
					blocked[k] = blockState{from: e.stallFrom, fenceOnly: false}
				}
			}
		}
		if release {
			if e.Unsettled {
				e.HeldBy = h.heldBy(&e)
			}
			out = append(out, e.Held)
			h.bytes -= e.size
			over -= e.size
			continue
		}
		keep = append(keep, e)
	}
	if len(needFence) > 0 {
		// Opened strictly after every entry in needFence returned Settled == true,
		// so every mock of every batched entry precedes tok on the stream channel.
		tok := f.Fence()
		for _, idx := range needFence {
			keep[idx].fence = tok
		}
		if f.Passed(tok) {
			// Synchronous pass (e.g., no consuming mock drain): release the
			// contiguous newly-passed prefix per pod immediately in order.
			var blocked2 map[podKey]bool
			keep2 := keep[:0]
			for _, e := range keep {
				k := podKey{e.Namespace, e.Pod}
				if !blocked2[k] && e.fence == tok {
					out = append(out, e.Held)
					h.bytes -= e.size
					continue
				}
				if blocked2 == nil {
					blocked2 = make(map[podKey]bool)
				}
				blocked2[k] = true
				keep2 = append(keep2, e)
			}
			keep = keep2
		}
	}
	clear(h.q[len(keep):])
	h.q = keep
	if len(h.q) == 0 {
		h.q = nil // do not keep a burst's backing array
	}
	h.idle()
	return out
}

// stalled is how long, on the hold's clock, what keeps e's verdict from
// being final has made no progress: since it last moved (HeldProgressor), or,
// when the watermark cannot count it, since e came. A capture's Progressor is
// not taken for it: it moves with every parser of the capture, and a busy
// capture would keep a test case whose own blocker has stopped held for as
// long as anything else moves. A count read for the first time does not move
// stallFrom: the stall runs from when e came, or from where Release carried
// it while e waited behind an earlier one of its pod.
func (h *TestCaseHold) stalled(e *heldEntry, now time.Duration) time.Duration {
	w, ok := h.w.(HeldProgressor)
	var p uint64
	if ok {
		p = w.HeldProgress(e.Namespace, e.Pod, e.TC.HTTPReq.Timestamp, e.TC.HTTPResp.Timestamp)
	}
	if ok && (!e.counted || p != e.progress) {
		if e.counted {
			e.stallFrom = now
		}
		e.progress, e.counted = p, true
	}
	return max(now-e.stallFrom, 0)
}

// final reports whether e's verdict is final: settled, and past its fence
// when the watermark has one (Fenced), which it opens the first time.
func (h *TestCaseHold) final(e *heldEntry) bool {
	if !h.w.Settled(e.Namespace, e.Pod, e.TC.HTTPReq.Timestamp, e.TC.HTTPResp.Timestamp) {
		return false
	}
	f, ok := h.w.(Fenced)
	if !ok {
		return true
	}
	if e.fence == 0 {
		e.fence = f.Fence()
	}
	return f.Passed(e.fence)
}

// heldBy is what keeps e's verdict from being final, as the watermark tells
// it (Explainer): asked only for a test case the bound lets go.
func (h *TestCaseHold) heldBy(e *heldEntry) fmt.Stringer {
	x, ok := h.w.(Explainer)
	if !ok {
		return nil
	}
	return x.HeldBy(e.Namespace, e.Pod, e.TC.HTTPReq.Timestamp, e.TC.HTTPResp.Timestamp, e.fence)
}

// testCaseSize is about how many bytes a test case holds: a body kept as its
// bytes (BodyRaw) is counted with the text one, as a binary upload holds its
// whole payload there.
func testCaseSize(tc *models.TestCase) int64 {
	if tc == nil {
		return 0
	}
	n := int64(512 + len(tc.HTTPReq.URL) + len(tc.HTTPReq.Body) + len(tc.HTTPReq.BodyRaw) + len(tc.HTTPResp.Body) + len(tc.HTTPResp.BodyRaw))
	for k, v := range tc.HTTPReq.Header {
		n += int64(len(k) + len(v))
	}
	for k, v := range tc.HTTPResp.Header {
		n += int64(len(k) + len(v))
	}
	return n
}

// watermarkBox lets a Watermark sit in an atomic.Pointer.
type watermarkBox struct{ w Watermark }

// SetWatermark says when the verdict for a test case of this recording is
// final (see Watermark); nil: at once, as when no capture can tell. It replaces
// the one it set before; the watermarks AddWatermark added stay.
func (m *SyncMockManager) SetWatermark(w Watermark) {
	if m == nil {
		return
	}
	if w == nil {
		m.watermark.Store(nil)
		return
	}
	m.watermark.Store(&watermarkBox{w})
}

// AddWatermark adds a capture's watermark beside the one SetWatermark set: the
// verdict for a test case is final once every one of them says so, and the
// recording may still hand over something from before a time while any one of
// them says it may. A capture that runs beside another one, and does not see
// that one's connections, adds its own here: proxy mode's relays (the proxy
// adds theirs as it starts) beside an embedder's capture, which it replaces
// with SetWatermark as its recordings come and go. It returns the func that
// removes w; the func is idempotent. A nil w adds nothing.
func (m *SyncMockManager) AddWatermark(w Watermark) (remove func()) {
	if m == nil || w == nil {
		return func() {}
	}
	// Each addition is its own box, and is removed by it: a watermark need
	// not be comparable, and one added twice is two.
	box := &watermarkBox{w}
	m.addedMu.Lock()
	var next []*watermarkBox
	if cur := m.added.Load(); cur != nil {
		next = append(next, *cur...)
	}
	next = append(next, box)
	m.added.Store(&next)
	m.addedMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			m.addedMu.Lock()
			defer m.addedMu.Unlock()
			cur := m.added.Load()
			if cur == nil {
				return
			}
			next := make([]*watermarkBox, 0, len(*cur))
			for _, o := range *cur {
				if o != box {
					next = append(next, o)
				}
			}
			m.added.Store(&next)
		})
	}
}

// watermarks is every watermark of the recording: the one SetWatermark set,
// then those AddWatermark added. Nil when there is none.
func (m *SyncMockManager) watermarks() []Watermark {
	if m == nil {
		return nil
	}
	var out []Watermark
	if b := m.watermark.Load(); b != nil {
		out = append(out, b.w)
	}
	if a := m.added.Load(); a != nil {
		for _, b := range *a {
			out = append(out, b.w)
		}
	}
	return out
}

// NoteHeld says the earliest end of a test case the recorder's stream still
// holds (TestCaseHold.Oldest), zero when it holds none.
func (m *SyncMockManager) NoteHeld(oldest time.Time) {
	if m == nil {
		return
	}
	var ns int64
	if !oldest.IsZero() {
		ns = oldest.UnixNano()
	}
	m.heldOldest.Store(ns)
}

// PendingBefore reports whether this recording may still hand over a test case
// or a mock captured before `before`, and whether that can be told at all (a
// capture with a Backlog watermark): a test case held for its verdict, or
// still being built or queued for the stream, or a capture reader or parser
// that has not got past it. See BacklogBefore.
func (m *SyncMockManager) PendingBefore(before time.Time) (pending, known bool) {
	st := m.BacklogBefore(before)
	return st.Pending, st.Known
}

// BacklogState is what a recording's stop learns of what the agent may still
// hand over from before a time (BacklogBefore).
type BacklogState struct {
	// Known: a capture can tell (a Backlog watermark is set). When it is
	// false the rest says nothing.
	Known bool
	// Pending: the agent may still hand over a test case or a mock captured
	// before the time.
	Pending bool
	// Progress is a count that moves whenever the capture makes progress
	// (Progressor): a stop that waits on a pending backlog can tell one that
	// is being worked through from one that is not moving.
	Progress uint64
	// WaitingOn says what is pending, when Pending and it can be told.
	WaitingOn string
}

// Progressor is a Backlog that can also count its progress: a count that
// moves whenever it gets further (a parser consumes bytes, or returns).
type Progressor interface {
	Progress() uint64
}

// PendingExplainer is a Backlog that can say what it may still hand over from
// before a time: nil when nothing.
type PendingExplainer interface {
	PendingOn(before time.Time) fmt.Stringer
}

// BacklogBefore is what this recording may still hand over from before
// `before` (BacklogState): a test case the recorder's stream holds for its
// verdict that ended by then, one the ingress is still building or has queued
// for the stream, a mock requested by then that the manager has yet to hand on
// (handOnPendingBefore), a mapping of a test from before it that the manager
// has decided and not yet put on the mapping stream (mappingOwedBefore),
// exchanges from before it a parser holds (holdsPendingBefore), or, as each
// Backlog watermark tells, a capture reader or parser that has not got past
// it. Known only when a Backlog watermark is set: without one nothing can
// tell whether a parser is behind. It is the recording's stop that asks: from
// the first ask on, a parser holding exchanges decides them (HoldExchanges).
func (m *SyncMockManager) BacklogBefore(before time.Time) BacklogState {
	var st BacklogState
	if m == nil {
		return st
	}
	// Asked, the recording is stopping: a parser holding exchanges decides
	// them now (HoldExchanges), and they are pending until it has; the
	// requests in flight that began by the stop's instant are the ones this
	// stop found (NoteStop).
	m.stopHolds()
	m.NoteStop(before)
	// Its streams' closing ends the recording from here (StopWasAsked).
	m.ended.stopAsked.Store(true)
	var backlogs []Backlog
	for _, w := range m.watermarks() {
		if b, ok := w.(Backlog); ok {
			backlogs = append(backlogs, b)
		}
	}
	if len(backlogs) == 0 {
		return st
	}
	st.Known = true
	st.Progress = m.incoming.progress()
	for _, b := range backlogs {
		if p, ok := b.(Progressor); ok {
			st.Progress += p.Progress()
		}
	}
	pending := func(why string) {
		if !st.Pending {
			st.Pending, st.WaitingOn = true, why
		}
	}
	// Check stages in upstream-to-downstream handover order so work moving
	// between stages concurrently (capture reader -> held exchange ->
	// buffered/sending mock, or ingress building/queue -> held test case ->
	// flush/mapping) cannot slip between two checks and make BacklogBefore
	// report Pending: false while an exchange from before `before` is still
	// undelivered. Always call incoming.pendingBefore so StopAsked records
	// `before` even when an upstream stage already set Pending.
	for _, b := range backlogs {
		if st.Pending {
			break
		}
		if x, ok := b.(PendingExplainer); ok {
			if on := x.PendingOn(before); on != nil {
				pending(on.String())
			}
			continue
		}
		if b.PendingBefore(before) {
			pending("the capture has not got past it")
		}
	}
	if !st.Pending {
		if why := m.holdsPendingBefore(before); why != "" {
			pending(why)
		}
	}
	if why := m.incoming.pendingBefore(before); why != "" {
		pending(why)
	}
	if !st.Pending {
		if h := m.heldOldest.Load(); h != 0 && h <= before.UnixNano() {
			pending("a test case held for its verdict ended before it")
		}
	}
	if !st.Pending {
		if why := m.handOnPendingBefore(before); why != "" {
			pending(why)
		}
	}
	if !st.Pending && m.mappingOwedBefore(before) {
		pending("a test's mapping from before it is not yet on the agent's mapping stream")
	}
	return st
}

// handOnPendingBefore says why the manager may still hand on a mock requested
// at or before `before`, "" when it may not: one in its buffer that the next
// flush takes out of it (flushTakeLocked: a parser that ran behind its traffic
// handed it over after its window resolved, or it is a session or startup mock
// no window owns), one owed back to a resolved window, which that flush hands
// on, or one on its way to the stream. The flush runs on a ticker, which a
// starved agent runs late: until it has, the mock is the agent's, not in
// transit. A mock no window can take yet stays buffered for a request that may
// still claim it, and is not counted: such a request is one the ingress is
// still building, which is pending already, or one that ended after `before`.
func (m *SyncMockManager) handOnPendingBefore(before time.Time) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, mk := range m.buffer {
		if mk == nil || mk.Spec.ReqTimestampMock.After(before) {
			continue
		}
		if take, _, _, _ := m.flushTakeLocked(mk); take != flushKeep {
			return "a mock requested before it waits in the agent's mock buffer for the next flush"
		}
	}
	for _, o := range m.owed {
		if !o.mock.Spec.ReqTimestampMock.After(before) {
			return "a mock requested before it is owed back to its test, at the next flush"
		}
	}
	for _, u := range m.undecided {
		if !u.mock.Spec.ReqTimestampMock.After(before) {
			return "a mock requested before it waits for its source's first request to be known"
		}
	}
	m.sendingMu.Lock()
	defer m.sendingMu.Unlock()
	for _, at := range m.sending {
		if !at.After(before) {
			return "a mock requested before it is being sent on the agent's mock stream"
		}
	}
	return ""
}

// Watermark is what tells when the verdict for a test case of this recording
// is final: the one SetWatermark set, the ones AddWatermark added, or, when
// there are several, all of them together (each must say so). Nil when none.
func (m *SyncMockManager) Watermark() Watermark {
	ws := m.watermarks()
	switch len(ws) {
	case 0:
		return nil
	case 1:
		return ws[0]
	}
	return allWatermarks(ws)
}

// allWatermarks is several watermarks as one: a verdict is final when each
// says so (Settled); the first that can say what keeps one from being final
// says it (Explainer). It is not Fenced: a watermark with a fence holds its own
// test cases (a DaemonSet agent's), and is never added beside another.
type allWatermarks []Watermark

var (
	_ Explainer      = allWatermarks(nil)
	_ HeldProgressor = allWatermarks(nil)
)

func (a allWatermarks) Settled(namespace, pod string, start, end time.Time) bool {
	for _, w := range a {
		if !w.Settled(namespace, pod, start, end) {
			return false
		}
	}
	return true
}

// HeldProgress sums what the watermarks that hold the verdict (those that do
// not say it is Settled) count of their progress (HeldProgressor). One that
// does not hold it says nothing of what does. When one that holds it cannot
// count it, nothing can tell its progress, and another's must not stand for
// it: the count does not move, and the test case goes once the bound has
// passed since it came (or since the count last moved).
func (a allWatermarks) HeldProgress(namespace, pod string, start, end time.Time) uint64 {
	var n uint64
	for _, w := range a {
		if w.Settled(namespace, pod, start, end) {
			continue
		}
		p, ok := w.(HeldProgressor)
		if !ok {
			return 0
		}
		n += p.HeldProgress(namespace, pod, start, end)
	}
	return n
}

func (a allWatermarks) HeldBy(namespace, pod string, start, end time.Time, fence uint64) fmt.Stringer {
	for _, w := range a {
		if w.Settled(namespace, pod, start, end) {
			continue
		}
		if x, ok := w.(Explainer); ok {
			if why := x.HeldBy(namespace, pod, start, end, fence); why != nil {
				return why
			}
		}
	}
	return nil
}

// incomingBacklog is what the ingress has yet to hand the recorder's stream:
// the test cases it is building, by the time their response came, and the
// queues built test cases wait in until the stream takes them.
type incomingBacklog struct {
	mu       sync.Mutex
	next     uint64
	building map[uint64]time.Time
	queues   map[uint64]func() int
	// built counts the test cases built (or given up) that a stop waits on:
	// progress. Once a stop has asked (asked), only those from before the
	// time it asked about count: what the app serves after the stop says
	// nothing of that backlog, and counted, a docker compose app's steady
	// traffic would keep a stop waiting on a backlog that does not move.
	built atomic.Uint64
	// asked is the latest time a stop asked about (pendingBefore), in Unix
	// nanoseconds; 0 before any did.
	asked atomic.Int64
}

// pendingBefore says why a test case from before `before` may still come from
// the ingress: one whose response came by then is still being built, or a
// queue holds test cases (whose times it cannot tell). "" when none may.
func (b *incomingBacklog) pendingBefore(before time.Time) string {
	b.asked.Store(before.UnixNano())
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, resp := range b.building {
		if !resp.After(before) {
			return "a test case whose response came before it is still being built"
		}
	}
	for _, n := range b.queues {
		if n() > 0 {
			return "test cases wait in the ingress queue for the recorder's stream"
		}
	}
	return ""
}

func (b *incomingBacklog) progress() uint64 { return b.built.Load() }

// StopAsked is the latest instant a recording's stop asked about
// (BacklogBefore), the zero time before any did. What is noted as being
// built after a stop asked (BuildingTestCase) was not told to it: a test case
// from that instant or before it that comes after the stop heard "clear" is
// lost once the stop has ended its stream. So the gRPC ingress stamps a read
// that ends a call after this instant, when its clock is within its wait's
// bound of it.
func (m *SyncMockManager) StopAsked() time.Time {
	if m == nil {
		return time.Time{}
	}
	if n := m.incoming.asked.Load(); n != 0 {
		return time.Unix(0, n)
	}
	return time.Time{}
}

// BuildingTestCase notes a test case whose response came at resp being built
// by the ingress, and returns the func that says it is done: handed to the
// stream's queue, or given up. A recording's stop waits on it
// (BacklogBefore). The func is idempotent.
func (m *SyncMockManager) BuildingTestCase(resp time.Time) (done func()) {
	if m == nil {
		return func() {}
	}
	b := &m.incoming
	b.mu.Lock()
	if b.building == nil {
		b.building = make(map[uint64]time.Time)
	}
	b.next++
	id := b.next
	b.building[id] = resp
	b.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			delete(b.building, id)
			b.mu.Unlock()
			if asked := b.asked.Load(); asked == 0 || resp.UnixNano() <= asked {
				b.built.Add(1)
			}
		})
	}
}

// WatchTestCaseQueue notes a queue built test cases wait in for the
// recorder's stream, by its length, and returns the func that stops watching
// it. While it holds any, a recording's stop takes it that the agent may still
// hand over a test case from before it (BacklogBefore).
func (m *SyncMockManager) WatchTestCaseQueue(length func() int) (stop func()) {
	if m == nil || length == nil {
		return func() {}
	}
	b := &m.incoming
	b.mu.Lock()
	if b.queues == nil {
		b.queues = make(map[uint64]func() int)
	}
	b.next++
	id := b.next
	b.queues[id] = length
	b.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			delete(b.queues, id)
			b.mu.Unlock()
		})
	}
}
