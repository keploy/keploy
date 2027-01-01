package manager

import (
	"slices"
	"sort"
	"sync"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

const (
	// maxDiscardedSpans bounds the spans retained by discardedSpans per tier
	// (short merged spans and long unmerged individual spans). Matches
	// maxPressureRanges (8192) for O(1) memory. Eviction drops the oldest spans
	// in the fail-safe direction (uncovered mocks report OnDrop immediately
	// rather than deferring).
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
// defer OnDrop for an unowned mock. It maintains two tiers:
//   - Short spans (duration <= StaleHorizon): overlapping or touching spans
//     merge exactly without bridging any gap, and containment checks
//     ReqTimestampMock so short duplicates with brief post-response work remain
//     silent.
//   - Long spans (duration > StaleHorizon): stored as maximal individual spans
//     without merging non-nested overlaps, and containment requires the mock's
//     full [ReqTimestampMock, ResTimestampMock] span to lie inside a single
//     recorded long span so overlapping slow discards cannot swallow a
//     background call that outlives each individual request.
//
// Both tiers are bounded by span count (maxDiscardedSpans, evicting oldest
// fail-safe without bridging gaps) and cleared when the recording ends
// (EndStoppedRecording) or a new session starts (StartRecordSession).
//
// Guarded by its own leaf mutex (may be acquired under SyncMockManager.mu).
type discardedSpans struct {
	mu        sync.Mutex
	spans     []pressureRange // merged short spans (duration <= StaleHorizon)
	longSpans []pressureRange // unmerged maximal individual spans (duration > StaleHorizon)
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
	if r.end.Sub(r.start) <= StaleHorizon {
		d.recordShortLocked(r)
	} else {
		d.recordLongLocked(r)
	}
}

func (d *discardedSpans) recordShortLocked(r pressureRange) {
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

// recordLongLocked inserts an individual long discarded span [start, end]
// without merging non-nested overlaps. Spans strictly contained within another
// recorded long span are dominated and dropped, preserving strictly increasing
// start and end so containment queries run in O(log N) while never fusing two
// overlapping long discards into a wider union.
func (d *discardedSpans) recordLongLocked(r pressureRange) {
	n := len(d.longSpans)
	pos := sort.Search(n, func(i int) bool {
		return d.longSpans[i].start.After(r.start)
	})
	if pos > 0 && !d.longSpans[pos-1].end.Before(r.end) {
		return
	}
	lo := pos
	if lo > 0 && d.longSpans[lo-1].start.Equal(r.start) {
		lo--
	}
	hi := pos
	for hi < n && !d.longSpans[hi].end.After(r.end) {
		hi++
	}
	d.longSpans = slices.Replace(d.longSpans, lo, hi, r)
	if len(d.longSpans) > maxDiscardedSpans {
		out := make([]pressureRange, discardedSpansKeep)
		copy(out, d.longSpans[len(d.longSpans)-discardedSpansKeep:])
		d.longSpans = out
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
	d.longSpans = nil
	d.mu.Unlock()
}

func (d *discardedSpans) containsShortLocked(at time.Time) bool {
	if len(d.spans) == 0 {
		return false
	}
	i := sort.Search(len(d.spans), func(k int) bool { return !d.spans[k].end.Before(at) })
	return i < len(d.spans) && !d.spans[i].start.After(at)
}

func (d *discardedSpans) containsLongLocked(start, end time.Time) bool {
	if len(d.longSpans) == 0 {
		return false
	}
	i := sort.Search(len(d.longSpans), func(k int) bool { return !d.longSpans[k].end.Before(end) })
	return i < len(d.longSpans) && !d.longSpans[i].start.After(start)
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
	return d.containsShortLocked(at) || d.containsLongLocked(at, at)
}

// containsMock reports whether mk belongs to a recorded discarded exchange:
//   - For short discarded spans (<= StaleHorizon), matches by ReqTimestampMock
//     (preserving deferral for short duplicates with post-response work).
//   - For long discarded spans (> StaleHorizon), requires mk's full
//     [ReqTimestampMock, ResTimestampMock] span to lie inside a single
//     individual recorded long span (or point containment of ReqTimestampMock
//     when ResTimestampMock is zero), so background calls overlapping one or
//     more long discards still fire OnDrop.
func (d *discardedSpans) containsMock(mk *models.Mock) bool {
	if d == nil || mk == nil || mk.OutsideRequests {
		return false
	}
	req := mk.Spec.ReqTimestampMock
	if req.IsZero() {
		return false
	}
	req = wallTime(req)
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.containsShortLocked(req) {
		return true
	}
	if len(d.longSpans) == 0 {
		return false
	}
	res := req
	if !mk.Spec.ResTimestampMock.IsZero() {
		res = wallTime(mk.Spec.ResTimestampMock)
		if res.Before(req) {
			return false
		}
	}
	return d.containsLongLocked(req, res)
}

func (d *discardedSpans) count() int {
	if d == nil {
		return 0
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.spans) + len(d.longSpans)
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
// it). Even when a mock matches a recorded discarded span, cutLost leave-out
// and revoke safety remain active: only OnDrop is deferred, and OnDrop still
// fires immediately if leaveOutCut revokes an already-sent kept test case or
// later if SendingTestCase / SendTestCaseOfDests refuses a kept test case whose
// window holds the mock. Zero or inverted spans are ignored fail-closed; valid
// spans of any duration are bounded by span count and cleared when the
// recording ends.
func (m *SyncMockManager) NoteDiscardedWindow(start, end time.Time) {
	if m == nil {
		return
	}
	m.discarded.record(start, end)
}
