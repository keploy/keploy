package manager

import (
	"slices"
	"sort"
	"sync"
	"time"

	"go.keploy.io/server/v3/pkg/models"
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
//   - Spans of any positive length are retained for the active recording,
//     bounded by span count (maxDiscardedSpans) and cleared when the recording
//     ends (EndStoppedRecording) or a new session starts (StartRecordSession).
//   - Past maxDiscardedSpans, the oldest spans are evicted rather than joined,
//     so a gap between disjoint discarded exchanges is never covered; under
//     sustained high discard rates this fails safe toward immediate OnDrop.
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

// reset clears all recorded discarded spans when a recording ends or a new
// recording session begins so spans from an earlier recording cannot classify
// mocks from a later recording.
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
	return d.containsRange(at, at)
}

// containsRange reports whether the closed span [start, end] lies completely
// within a single recorded discarded span (inclusive of both endpoints). When
// end is zero, falls back to point containment of start. Zero start or an
// inverted range (end < start) returns false.
func (d *discardedSpans) containsRange(start, end time.Time) bool {
	if d == nil || start.IsZero() {
		return false
	}
	s := wallTime(start)
	e := s
	if !end.IsZero() {
		e = wallTime(end)
		if e.Before(s) {
			return false
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.spans) == 0 {
		return false
	}
	i := sort.Search(len(d.spans), func(k int) bool { return !d.spans[k].end.Before(s) })
	return i < len(d.spans) && !d.spans[i].start.After(s) && !d.spans[i].end.Before(e)
}

// containsMock reports whether mk's full [ReqTimestampMock, ResTimestampMock]
// span is contained within a single recorded discarded span. Calls that began
// before or finished after the discarded exchange (for example, background
// calls overlapping a slow discarded request) return false so OnDrop fires
// normally instead of suppressing downstream background rescue.
func (d *discardedSpans) containsMock(mk *models.Mock) bool {
	if mk == nil || mk.OutsideRequests {
		return false
	}
	return d.containsRange(mk.Spec.ReqTimestampMock, mk.Spec.ResTimestampMock)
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
// it). Even when a mock lies inside a recorded discarded span, cutLost
// leave-out and revoke safety remain active: only OnDrop is deferred, and
// OnDrop still fires immediately if leaveOutCut revokes an already-sent kept
// test case or later if SendingTestCase / SendTestCaseOfDests refuses a kept
// test case whose window holds the mock. Zero or inverted spans are ignored
// fail-closed; valid spans of any duration are bounded by span count and
// cleared when the recording ends.
func (m *SyncMockManager) NoteDiscardedWindow(start, end time.Time) {
	if m == nil {
		return
	}
	m.discarded.record(start, end)
}
