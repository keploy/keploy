package manager

import (
	"slices"
	"sort"
	"sync"
	"time"
)

const (
	// maxDiscardedSpans bounds the disjoint closed spans retained by
	// discardedSpans. Matches maxPressureRanges (8192) for O(1) memory.
	// Past roughly 1.2k disjoint discards/s, spans younger than StaleHorizon
	// are evicted before the cutoff consults them; eviction is in the
	// fail-safe direction (uncovered mocks report OnDrop immediately rather
	// than deferring).
	maxDiscardedSpans = maxPressureRanges

	// discardedSpansKeep is how many newest spans remain when the cap is
	// exceeded, so compaction runs amortized once per quarter of the cap.
	discardedSpansKeep = maxDiscardedSpans * 3 / 4

	// maxDiscardedSpanDuration bounds a single discarded span to StaleHorizon
	// (7s) so a streaming or long-poll discarded exchange cannot defer OnDrop
	// across minutes of unrelated traffic.
	maxDiscardedSpanDuration = StaleHorizon
)

// discardedSpans tracks closed [start, end] time spans of exchanges that
// deduplication, size-limiting, or filtering discarded without adding a
// keep=false window to recentWindows.
//
// Unlike Spans (which tracks unrecorded/loss intervals and joins gaps past its
// cap because widening there errs toward leaving out an incomplete test case),
// discardedSpans has the opposite fail-closed polarity: a false positive would
// defer OnDrop for an unowned mock. Therefore:
//   - Overlapping or touching spans merge exactly without bridging any gap.
//   - Spans wider than maxDiscardedSpanDuration (StaleHorizon) are ignored.
//   - Past maxDiscardedSpans, the oldest spans are evicted rather than joined,
//     so a gap between disjoint discarded exchanges is never covered; under
//     sustained >~1.2k disjoint discards/s this fails safe toward immediate
//     OnDrop.
//
// Guarded by its own leaf mutex (may be acquired under SyncMockManager.mu).
type discardedSpans struct {
	mu    sync.Mutex
	spans []pressureRange
}

// record adds the closed span [start, end] on the wall clock. Zero, inverted,
// or over-long (> maxDiscardedSpanDuration) spans make no claim and are
// ignored.
func (d *discardedSpans) record(start, end time.Time) {
	if d == nil || start.IsZero() || end.IsZero() {
		return
	}
	r := pressureRange{start: wallTime(start), end: wallTime(end)}
	if r.end.Before(r.start) || r.end.Sub(r.start) > maxDiscardedSpanDuration {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	i := sort.Search(len(d.spans), func(k int) bool { return !d.spans[k].end.Before(r.start) })
	j := i
	for ; j < len(d.spans) && !d.spans[j].start.After(r.end); j++ {
		if d.spans[j].start.Before(r.start) {
			r.start = d.spans[j].start
		}
		if d.spans[j].end.After(r.end) {
			r.end = d.spans[j].end
		}
	}
	d.spans = slices.Replace(d.spans, i, j, r)
	if len(d.spans) > maxDiscardedSpans {
		out := make([]pressureRange, discardedSpansKeep)
		copy(out, d.spans[len(d.spans)-discardedSpansKeep:])
		d.spans = out
	}
}

// reset clears all recorded discarded spans when a new recording session
// begins so spans from an earlier recording cannot classify new mocks after a
// wall-clock step-back.
func (d *discardedSpans) reset() {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.spans = nil
	d.mu.Unlock()
}

// contains reports whether at falls within any recorded discarded span
// (inclusive of both endpoints). A zero timestamp returns false.
func (d *discardedSpans) contains(at time.Time) bool {
	if d == nil || at.IsZero() {
		return false
	}
	at = wallTime(at)
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.spans) == 0 {
		return false
	}
	i := sort.Search(len(d.spans), func(k int) bool { return !d.spans[k].end.Before(at) })
	return i < len(d.spans) && !d.spans[i].start.After(at)
}

func (d *discardedSpans) count() int {
	if d == nil {
		return 0
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.spans)
}

// NoteDiscardedWindow records the closed time span [start, end] of an exchange
// that deduplication, size-limiting, or filtering discarded without resolving
// a keep=false window into recentWindows.
//
// Unlike ResolveRange(..., keep=false), this never deletes buffered mocks early
// and never enters recentWindows:
//   - Unowned mocks remain buffered for StaleHorizon so a concurrent kept
//     request whose ingress parser registers late (SetWindowsOpenLate) can
//     still claim its own mocks.
//   - The recentWindows ring stays dedicated to kept windows so high duplicate
//     rates cannot evict a kept test's window before its late-decoded mocks
//     arrive.
//
// Recorded spans are consulted only when an unowned per-test mock ages past
// StaleHorizon (or is later let go from the hold without any window taking
// it). Even when a mock's ReqTimestampMock lies inside a recorded discarded
// span, cutLost leave-out and revoke safety remain active: only OnDrop is
// deferred, and OnDrop still fires immediately if leaveOutCut revokes an
// already-sent kept test case or later if SendingTestCase / SendTestCaseOfDests
// refuses a kept test case whose window holds the mock. Zero, inverted, or
// over-long (> StaleHorizon) spans are ignored fail-closed.
func (m *SyncMockManager) NoteDiscardedWindow(start, end time.Time) {
	if m == nil {
		return
	}
	m.discarded.record(start, end)
}
