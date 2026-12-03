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
	maxDiscardedSpans = maxPressureRanges

	// discardedSpansKeep is how many newest spans remain when the cap is
	// exceeded, so compaction runs amortized once per quarter of the cap.
	discardedSpansKeep = maxDiscardedSpans * 3 / 4
)

// discardedSpans tracks closed [start, end] time spans of exchanges that
// deduplication, size-limiting, or filtering discarded without adding a
// keep=false window to recentWindows.
//
// Unlike Spans (which tracks unrecorded/loss intervals and joins gaps past its
// cap because widening there errs toward leaving out an incomplete test case),
// discardedSpans has the opposite fail-closed polarity: a false positive would
// silently suppress OnDrop for a genuine unowned mock. Therefore:
//   - Overlapping or touching spans merge exactly without bridging any gap.
//   - Past maxDiscardedSpans, the oldest spans are evicted rather than joined,
//     so a gap between disjoint discarded exchanges is never covered.
//
// Guarded by its own leaf mutex (may be acquired under SyncMockManager.mu).
type discardedSpans struct {
	mu    sync.Mutex
	spans []pressureRange
}

// record adds the closed span [start, end] on the wall clock. Zero or inverted
// spans make no claim and are ignored.
func (d *discardedSpans) record(start, end time.Time) {
	if d == nil || start.IsZero() || end.IsZero() {
		return
	}
	r := pressureRange{start: wallTime(start), end: wallTime(end)}
	if r.end.Before(r.start) {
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
// it): a mock whose ReqTimestampMock lies inside a recorded discarded span is
// classified as droppedDuplicateLeftover rather than an unexplained stale-cut
// drop, so OnDrop is not invoked for it. Zero or inverted spans are ignored.
func (m *SyncMockManager) NoteDiscardedWindow(start, end time.Time) {
	if m == nil {
		return
	}
	m.discarded.record(start, end)
}
