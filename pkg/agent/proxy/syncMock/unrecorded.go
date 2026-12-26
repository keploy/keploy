package manager

import (
	"container/heap"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// unrecorded.go is the one rule for traffic a recording could not capture.
//
// A connection stops being recorded when its parser can no longer follow it: a
// hole in its captured bytes that its protocol cannot re-align across (MySQL,
// Postgres, HTTP), or a parser that failed or was retired partway. The app keeps
// using the connection, and nothing it carries from then on becomes a mock. A
// test case recorded meanwhile would be saved without its mocks and fail replay,
// so it is left out of the recording instead: every test case whose window
// overlaps a span in which the connection carried traffic after it stopped.
// Which test cases used the connection cannot be told from the traffic, so the
// spans follow the connection's activity, not the test cases.
//
// A hole that the parser does re-align across (mongo v2) is followed the same
// way. The parser re-aligns at some later message, but when is known only once
// it gets there, and it can be a full queue behind the traffic: the test cases
// in between would already have been streamed. Such a parser also records the
// hole's own span once it knows its width (Spans.Record).
//
// Proxy mode applies the rule to the manager of the recording
// (pkg/agent/proxy/proxy_v2.go). A DaemonSet agent records many pods, whose
// test cases can only ride their own pod's connections, so it keeps one Spans
// per pod. Both follow a stopped connection with an UnrecordedConn.

const (
	// UnrecordedIdleGrace is how long a stopped connection must carry no bytes
	// before its span is closed. Longer than any plausible gap within one app
	// request (the span must never close mid-request and let a half-covered
	// test case through), short enough that a connection idling between
	// bursts stops suppressing quickly.
	UnrecordedIdleGrace = 1 * time.Second

	// UnrecordedIdleCheck is how often idleness is re-evaluated. A span can
	// therefore run up to this long past the true idle point, which errs
	// toward leaving a test case out: the safe direction.
	UnrecordedIdleCheck = 250 * time.Millisecond
)

// Spans is a set of time spans over which traffic could not be recorded. A test
// case whose window overlaps one must be left out of the recording rather than
// saved without its mocks. The zero value is ready to use; every method is
// nil-safe.
//
// A span is either closed, with both ends known when it is recorded (Record), or
// opened with its end still unknown (Open) and closed later by the func Open
// returns. An open span extends to the moment it is queried.
//
// Closed spans are kept sorted and disjoint: a span that overlaps or touches
// another joins it, so Overlaps is a binary search. That needs every span to
// start no later than it ends, and every time in one order: a span that would
// end before it starts (Open's closer reads the clock, and the start it was
// given can be a little ahead of it) ends at its start, and every time is kept
// on the wall clock alone (a comparison of two times that both carry a
// monotonic reading uses that, and one with a time that does not uses the wall
// clock, so a mix can be ordered two ways once the wall clock is stepped).
//
// Their number is bounded (maxPressureRanges), and spans are never evicted: a
// DaemonSet agent records a span per mock its stream drops, thousands a second
// under load, and the test cases they cover are checked up to half a minute
// later (their verdict is held, settle.go); with the oldest evicted to make
// room, those test cases were saved without their mocks. Past the cap, spans
// are joined until a quarter of the room is free again, which only widens what
// is covered: it can leave out a test case that fell in a joined gap, never
// let one through that overlaps a span. What is joined is chosen to cover the
// least of the test cases still to be checked:
//   - first, the spans that end before every test case the consumer still
//     holds (CheckedBefore), into one: no test case it holds overlaps them;
//   - then, the spans with the smallest gaps between them, which covers the
//     least time.
//
// Open spans are bounded the same way: past the cap, a new one joins the open
// span whose start is nearest, which then stays open from the earlier start
// until every closer of the pair has run.
//
// A span's WIDTH is not bounded here: keeping it to the traffic that really
// went unrecorded is the caller's job.
type Spans struct {
	mu sync.Mutex
	// closed is sorted by start, and no two overlap or touch.
	closed []pressureRange
	// open holds the spans Open returned a closer for and that are still
	// open, as pointers so the closer can find its own. Closing one moves it
	// to closed.
	open []*openSpan
	// recorded is how many spans Record and Open were given, before any was
	// joined to another.
	recorded int
	// checked is where the consumer's test cases still to be checked start
	// (CheckedBefore): none before it.
	checked time.Time
}

// openSpan is a span whose end is not known yet. refs is how many closers must
// still run before it closes: more than one once a span opened past the cap
// joined it (into, on the joined one).
type openSpan struct {
	start time.Time
	refs  int
	into  *openSpan
}

// spansKeepOnJoin is how many closed spans are left once the cap forces a join:
// three quarters of it, so a join comes once per quarter of the cap's spans
// added, not once per span.
const spansKeepOnJoin = maxPressureRanges * 3 / 4

// wallTime is t on the wall clock alone (see Spans).
func wallTime(t time.Time) time.Time { return t.Round(0) }

// Record adds the closed span [start, end]. A zero start makes no claim and is
// ignored; an end before start is clamped to start.
func (s *Spans) Record(start, end time.Time) {
	if s == nil || start.IsZero() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recorded++
	s.addClosedLocked(start, end)
}

// addClosedLocked adds the closed span [start, end], on the wall clock, ending
// no earlier than it starts.
func (s *Spans) addClosedLocked(start, end time.Time) {
	r := pressureRange{start: wallTime(start), end: wallTime(end)}
	if r.end.Before(r.start) {
		r.end = r.start
	}
	// Every span before i ends before r starts; from i on, those that start
	// no later than r ends overlap or touch it, and join it.
	i := sort.Search(len(s.closed), func(k int) bool { return !s.closed[k].end.Before(r.start) })
	j := i
	for ; j < len(s.closed) && !s.closed[j].start.After(r.end); j++ {
		if s.closed[j].start.Before(r.start) {
			r.start = s.closed[j].start
		}
		if s.closed[j].end.After(r.end) {
			r.end = s.closed[j].end
		}
	}
	s.closed = slices.Replace(s.closed, i, j, r)
	if len(s.closed) > maxPressureRanges {
		s.closed = joinForRoom(s.closed, spansKeepOnJoin, s.checked)
	}
}

// CheckedBefore says that every test case still to be checked against these
// spans starts at or after t: its consumer has checked those that started
// before it (a TestCaseHold's earliest held start, once it has released the
// rest). Past the cap, the spans that end before it are joined first (Spans).
// It only moves forward. A test case that comes later with an earlier start
// (it was still on its way to the consumer) is checked against the joined
// span: it can be left out for a gap, never let through over a span.
func (s *Spans) CheckedBefore(t time.Time) {
	if s == nil || t.IsZero() {
		return
	}
	t = wallTime(t)
	s.mu.Lock()
	defer s.mu.Unlock()
	if t.After(s.checked) {
		s.checked = t
	}
}

// reset clears all recorded spans under s.mu without copying or overwriting
// the mutex.
func (s *Spans) reset() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.closed = nil
	s.open = nil
	s.recorded = 0
	s.checked = time.Time{}
	s.mu.Unlock()
}

// takeOverlapping removes and returns all closed spans overlapping [from, to]
// (wall clock; zero from means unbounded below; zero to returns nil). Used for
// deferredCutSpans so each evicted span emits a fail-closed OnDrop stub at
// most once across overlapping kept test cases and FlushDeferredCutDrops.
func (s *Spans) takeOverlapping(from, to time.Time) []pressureRange {
	if s == nil || to.IsZero() {
		return nil
	}
	fromW, toW := wallTime(from), wallTime(to)
	if !fromW.IsZero() && toW.Before(fromW) {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.closed) == 0 {
		return nil
	}
	lo := 0
	if !fromW.IsZero() {
		lo = sort.Search(len(s.closed), func(k int) bool { return !s.closed[k].end.Before(fromW) })
	}
	hi := lo
	for hi < len(s.closed) && !s.closed[hi].start.After(toW) {
		hi++
	}
	if lo == hi {
		return nil
	}
	taken := make([]pressureRange, hi-lo)
	copy(taken, s.closed[lo:hi])
	s.closed = slices.Delete(s.closed, lo, hi)
	return taken
}

// joinForRoom joins spans (sorted, disjoint) until keep remain: first those
// that end before checked, into one, then those with the smallest gaps between
// them (joinNearest). It returns them in a new slice, so the old array is not
// kept.
func joinForRoom(spans []pressureRange, keep int, checked time.Time) []pressureRange {
	if keep < 1 || len(spans) <= keep {
		return spans
	}
	// spans[:done] end before checked: no test case still to be checked
	// overlaps them.
	done := sort.Search(len(spans), func(k int) bool { return !spans[k].end.Before(checked) })
	if done >= 2 {
		out := make([]pressureRange, 0, len(spans)-done+1)
		out = append(out, pressureRange{start: spans[0].start, end: spans[done-1].end})
		spans = append(out, spans[done:]...)
	}
	return joinNearest(spans, keep)
}

// joinNearest joins the spans (sorted, disjoint) with the smallest gaps between
// them until keep remain, and returns them in a new slice, so the old array is
// not kept.
func joinNearest(spans []pressureRange, keep int) []pressureRange {
	n := len(spans)
	if keep < 1 || n <= keep {
		return spans
	}
	gaps := make([]time.Duration, n-1)
	for k := range gaps {
		gaps[k] = spans[k+1].start.Sub(spans[k].end)
	}
	sorted := slices.Clone(gaps)
	slices.Sort(sorted)
	joins := n - keep
	limit := sorted[joins-1]
	// Every gap below limit is closed, and as many at it as it takes.
	atLimit := joins - sort.Search(len(sorted), func(k int) bool { return sorted[k] >= limit })
	out := make([]pressureRange, 0, keep)
	cur := spans[0]
	for k, g := range gaps {
		if g < limit || (g == limit && atLimit > 0) {
			if g == limit {
				atLimit--
			}
			cur.end = spans[k+1].end
			continue
		}
		out = append(out, cur)
		cur = spans[k+1]
	}
	return append(out, cur)
}

// Open adds a span from start whose end is not yet known, and returns the func
// that ends it. The func is idempotent and safe to call from any goroutine; not
// calling it leaves the span open, which is right for traffic that stays
// unrecorded until the recording ends. A zero start is ignored (a no-op closer).
func (s *Spans) Open(start time.Time) func() {
	if s == nil || start.IsZero() {
		return func() {}
	}
	start = wallTime(start)
	r := &openSpan{start: start, refs: 1}
	s.mu.Lock()
	s.recorded++
	if len(s.open) < maxPressureRanges {
		s.open = append(s.open, r)
	} else {
		// Past the cap: join the open span whose start is nearest. It covers
		// both from the earlier start until both closers have run.
		host := s.open[0]
		for _, o := range s.open[1:] {
			if absDuration(o.start.Sub(start)) < absDuration(host.start.Sub(start)) {
				host = o
			}
		}
		if start.Before(host.start) {
			host.start = start
		}
		host.refs++
		r.into = host
	}
	s.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			root := r
			if r.into != nil {
				root = r.into
			}
			if root.refs--; root.refs > 0 {
				return
			}
			for i, o := range s.open {
				if o == root {
					last := len(s.open) - 1
					s.open[i], s.open[last] = s.open[last], nil
					s.open = s.open[:last]
					break
				}
			}
			s.addClosedLocked(root.start, time.Now())
		})
	}
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// Overlaps reports whether any span overlaps [start, end], and how many do.
// An open span extends to now. Zero bounds make no claim: (false, 0). Spans
// that were joined count as one.
func (s *Spans) Overlaps(start, end time.Time) (bool, int) {
	if s == nil || start.IsZero() || end.IsZero() {
		return false, 0
	}
	start, end = wallTime(start), wallTime(end)
	s.mu.Lock()
	defer s.mu.Unlock()
	count := 0
	i := sort.Search(len(s.closed), func(k int) bool { return !s.closed[k].end.Before(start) })
	for ; i < len(s.closed) && !s.closed[i].start.After(end); i++ {
		count++
	}
	now := wallTime(time.Now())
	for _, r := range s.open { // still open: to now
		if !r.start.After(end) && !now.Before(start) {
			count++
		}
	}
	return count > 0, count
}

// Counts reports how many spans are closed and how many are still open, after
// joining. A span Open returned has been closed once its closer ran (every
// closer, for spans joined past the cap), so it counts as closed.
func (s *Spans) Counts() (closed, open int) {
	if s == nil {
		return 0, 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.closed), len(s.open)
}

// Recorded reports how many spans Record and Open have been given, however
// many of them were joined since: how often what they stand for happened.
func (s *Spans) Recorded() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recorded
}

// UnrecordedConn follows one connection that has stopped being recorded, and
// keeps a span open (through open) for as long as the connection carries
// traffic afterwards. It closes the span once the connection has been idle for
// idleGrace, and opens a new one, from the first byte, when traffic resumes. So
// a connection that sat idle after it stopped costs nothing, and one that stays
// busy is covered without a gap.
//
// Nothing runs until Stop. While a span is open one goroutine follows the
// connection; while it is idle none does. End ends it for good.
type UnrecordedConn struct {
	open                  func(start time.Time) func()
	idleGrace, checkEvery time.Duration

	stopped atomic.Bool
	ended   atomic.Bool
	// running: a span is open and a goroutine follows the connection with it.
	// Set once the span is open, and cleared before an idle close closes it,
	// so bytes seen with it set are inside a span, and bytes seen with it
	// clear open their own. spanMu orders those opens: the first start opens
	// the span, and one behind it finds it open. The idle close takes it too,
	// only so that the next span opens once this one closed (a connection
	// has one span open at a time); covering the bytes needs only the clear
	// before the close.
	running atomic.Bool
	spanMu  sync.Mutex
	// seen is when bytes were last observed on this process's clock (UnixNano),
	// the clock idleness is judged on.
	seen atomic.Int64

	// ticks, set only by tests, stands in for the follower's ticker: each
	// check of idleness is then one the test sent, as of the instant it names.
	ticks <-chan time.Time

	endCh   chan struct{}
	endOnce sync.Once
}

// NewUnrecordedConn prepares to follow a connection whose spans open is given.
// idleGrace and checkEvery are UnrecordedIdleGrace and UnrecordedIdleCheck in
// production; tests pass milliseconds.
func NewUnrecordedConn(open func(start time.Time) func(), idleGrace, checkEvery time.Duration) *UnrecordedConn {
	u := &UnrecordedConn{open: open, idleGrace: idleGrace, checkEvery: checkEvery, endCh: make(chan struct{})}
	u.seen.Store(time.Now().UnixNano())
	return u
}

// Note records that the connection carried bytes, observed now, that were on
// the wire at `at` (zero: now). A capture path may call it for every chunk; until
// Stop it costs two atomic operations.
func (u *UnrecordedConn) Note(at time.Time) {
	if u == nil {
		return
	}
	u.seen.Store(time.Now().UnixNano())
	if !u.stopped.Load() {
		return
	}
	if u.running.Load() || u.ended.Load() {
		return
	}
	if at.IsZero() {
		at = time.Now()
	}
	u.start(at)
}

// Stop says the connection stopped being recorded at `at` (zero: now): a span
// opens there and follows the connection's traffic from then on. Only the first
// call counts; it reports whether this was it.
func (u *UnrecordedConn) Stop(at time.Time) bool {
	if u == nil || u.ended.Load() || !u.stopped.CompareAndSwap(false, true) {
		return false
	}
	if at.IsZero() {
		at = time.Now()
	}
	u.start(at)
	return true
}

// StopFromNextBytes says the connection is no longer recorded, with nothing it
// carried so far lost: its parser returned, having recorded what it read. No
// span opens now; the next bytes the connection carries (Note) open one, from
// where they were, and it follows the traffic from then on as after Stop. A
// connection that carries nothing more, the usual end of a parser that
// returned at its connection's end, leaves no span. Only the first Stop or
// StopFromNextBytes counts; it reports whether this was it.
func (u *UnrecordedConn) StopFromNextBytes() bool {
	return u != nil && !u.ended.Load() && u.stopped.CompareAndSwap(false, true)
}

// Stopped reports whether Stop (or StopFromNextBytes) has been called.
func (u *UnrecordedConn) Stopped() bool { return u != nil && u.stopped.Load() }

// End says the connection has ended: an open span is closed now, and none opens
// again. Idempotent.
func (u *UnrecordedConn) End() {
	if u == nil {
		return
	}
	u.endOnce.Do(func() {
		u.ended.Store(true)
		close(u.endCh)
	})
}

// start opens a span from `from` and follows the connection with it, unless a
// span is open already. Either way one is open when start returns, so a test
// case checked as soon as the stop or the traffic has been seen is already
// covered; only closing it waits for the follower.
func (u *UnrecordedConn) start(from time.Time) {
	u.spanMu.Lock()
	defer u.spanMu.Unlock()
	if u.running.Load() {
		return
	}
	closeSpan := u.open(from)
	u.running.Store(true)
	go u.follow(closeSpan)
}

// follow keeps closeSpan's span open until the connection ends or falls idle.
func (u *UnrecordedConn) follow(closeSpan func()) {
	ticks := u.ticks
	if ticks == nil {
		t := time.NewTicker(u.checkEvery)
		defer t.Stop()
		ticks = t.C
	}
	for {
		select {
		case <-u.endCh:
			closeSpan()
			return
		case now := <-ticks:
			if now.UnixNano()-u.seen.Load() <= int64(u.idleGrace) {
				continue
			}
			// Idle: the span ends here. A Note that saw running set came before
			// the close, inside this span. The first one to see it clear
			// opens the next span from its own bytes (start), once this close
			// is over.
			u.spanMu.Lock()
			u.running.Store(false)
			closeSpan()
			u.spanMu.Unlock()
			return
		}
	}
}

const (
	// maxPendingPruneEntries caps the compact pending-prune ledger per manager
	// (~320 KiB fixed, zero hold-pool charge). Past this cap, the closest
	// adjacent entries are joined into counted ranges down to pendingPruneKeep,
	// failing closed: any kept test overlapping a joined range sends its entire
	// count to OnDrop.
	maxPendingPruneEntries = 4096
	pendingPruneKeep       = maxPendingPruneEntries * 3 / 4

	// maxPendingPruneEntryPods bounds distinct per-pod count buckets kept
	// inside a joined pendingPruneEntry. Additional distinct pods past this cap
	// remain counted in pendingPruneEntry.count as unattributed remainder.
	maxPendingPruneEntryPods = 8
)

type pendingPrunePodCount struct {
	key   string
	pod   string
	count uint64
}

type pendingPruneEntry struct {
	start     time.Time // wall clock
	end       time.Time // wall clock (>= start)
	count     uint64    // >= 1
	podKey    string    // homogeneous pod metadata key, or "" if mixed/absent
	pod       string    // homogeneous pod value, or "" if mixed/absent
	podCounts []pendingPrunePodCount
}

func (e *pendingPruneEntry) addPodCount(key, pod string, n uint64) {
	if key == "" || pod == "" || n == 0 {
		return
	}
	for i := range e.podCounts {
		if e.podCounts[i].key == key && e.podCounts[i].pod == pod {
			e.podCounts[i].count += n
			return
		}
	}
	if len(e.podCounts) < maxPendingPruneEntryPods {
		e.podCounts = append(e.podCounts, pendingPrunePodCount{key: key, pod: pod, count: n})
	}
}

func (e *pendingPruneEntry) addPod(key, pod string, n uint64) {
	if n == 0 {
		return
	}
	if key == "" || pod == "" {
		key, pod = "", ""
	}
	// Zero-alloc homogeneous fast path.
	if len(e.podCounts) == 0 && e.podKey == key && e.pod == pod {
		e.count += n
		return
	}
	if len(e.podCounts) == 0 && e.podKey != "" && e.pod != "" && e.count > 0 {
		e.podCounts = make([]pendingPrunePodCount, 1, 2)
		e.podCounts[0] = pendingPrunePodCount{key: e.podKey, pod: e.pod, count: e.count}
		e.podKey, e.pod = "", ""
	}
	e.count += n
	e.addPodCount(key, pod, n)
}

func (e *pendingPruneEntry) mergeFrom(other pendingPruneEntry) {
	if other.end.After(e.end) {
		e.end = other.end
	}
	// Zero-alloc homogeneous fast path.
	if len(e.podCounts) == 0 && len(other.podCounts) == 0 && e.podKey == other.podKey && e.pod == other.pod {
		e.count += other.count
		return
	}
	if len(e.podCounts) == 0 && e.podKey != "" && e.pod != "" && e.count > 0 {
		e.podCounts = make([]pendingPrunePodCount, 1, 2)
		e.podCounts[0] = pendingPrunePodCount{key: e.podKey, pod: e.pod, count: e.count}
		e.podKey, e.pod = "", ""
	}
	e.count += other.count
	if len(other.podCounts) > 0 {
		for _, pc := range other.podCounts {
			e.addPodCount(pc.key, pc.pod, pc.count)
		}
	} else if other.podKey != "" && other.pod != "" {
		e.addPodCount(other.podKey, other.pod, other.count)
	}
}

// pendingPruneLedger stores deferred non-givenUp stale-cut timestamps moved out
// of deferredCutMocks at CheckedBefore, memory pressure, or budget/count-cap
// eviction when OnPrune is set. Entries are kept sorted and non-overlapping.
// Caller holds sharedLossMu.
type pendingPruneLedger struct {
	entries []pendingPruneEntry
	total   uint64
}

func (l *pendingPruneLedger) add(at time.Time, podKey, pod string) {
	if l == nil || at.IsZero() {
		return
	}
	if podKey == "" || pod == "" {
		podKey, pod = "", ""
	}
	w := wallTime(at)
	i := sort.Search(len(l.entries), func(k int) bool { return !l.entries[k].end.Before(w) })
	if i < len(l.entries) && !w.Before(l.entries[i].start) {
		l.entries[i].addPod(podKey, pod, 1)
		l.total++
		return
	}
	entry := pendingPruneEntry{start: w, end: w, count: 1, podKey: podKey, pod: pod}
	if i == len(l.entries) {
		l.entries = append(l.entries, entry)
	} else {
		l.entries = slices.Insert(l.entries, i, entry)
	}
	l.total++
	if len(l.entries) > maxPendingPruneEntries {
		l.compact()
	}
}

type pruneMergeCand struct {
	left     int
	right    int
	leftVer  uint32
	rightVer uint32
	span     time.Duration
	count    uint64
}

type pruneMergeHeap []pruneMergeCand

func (h pruneMergeHeap) Len() int { return len(h) }
func (h pruneMergeHeap) Less(i, j int) bool {
	if h[i].span != h[j].span {
		return h[i].span < h[j].span
	}
	if h[i].count != h[j].count {
		return h[i].count < h[j].count
	}
	return h[i].left < h[j].left
}
func (h pruneMergeHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *pruneMergeHeap) Push(x any)   { *h = append(*h, x.(pruneMergeCand)) }
func (h *pruneMergeHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

func (l *pendingPruneLedger) compact() {
	n := len(l.entries)
	dropN := n - pendingPruneKeep
	if dropN <= 0 || n < 2 {
		return
	}
	prev := make([]int, n)
	next := make([]int, n)
	alive := make([]bool, n)
	ver := make([]uint32, n)
	h := make(pruneMergeHeap, 0, n-1)
	for i := 0; i < n; i++ {
		prev[i] = i - 1
		if i+1 < n {
			next[i] = i + 1
			h = append(h, pruneMergeCand{
				left:  i,
				right: i + 1,
				span:  l.entries[i+1].end.Sub(l.entries[i].start),
				count: l.entries[i].count + l.entries[i+1].count,
			})
		} else {
			next[i] = -1
		}
		alive[i] = true
	}
	heap.Init(&h)

	merged := 0
	for merged < dropN && len(h) > 0 {
		cand := heap.Pop(&h).(pruneMergeCand)
		if !alive[cand.left] || !alive[cand.right] ||
			next[cand.left] != cand.right ||
			ver[cand.left] != cand.leftVer || ver[cand.right] != cand.rightVer {
			continue
		}
		l.entries[cand.left].mergeFrom(l.entries[cand.right])
		alive[cand.right] = false
		ver[cand.left]++
		rn := next[cand.right]
		next[cand.left] = rn
		if rn >= 0 {
			prev[rn] = cand.left
			heap.Push(&h, pruneMergeCand{
				left:     cand.left,
				right:    rn,
				leftVer:  ver[cand.left],
				rightVer: ver[rn],
				span:     l.entries[rn].end.Sub(l.entries[cand.left].start),
				count:    l.entries[cand.left].count + l.entries[rn].count,
			})
		}
		if lp := prev[cand.left]; lp >= 0 {
			heap.Push(&h, pruneMergeCand{
				left:     lp,
				right:    cand.left,
				leftVer:  ver[lp],
				rightVer: ver[cand.left],
				span:     l.entries[cand.left].end.Sub(l.entries[lp].start),
				count:    l.entries[lp].count + l.entries[cand.left].count,
			})
		}
		merged++
	}

	out := l.entries[:0]
	for i := 0; i < n; i++ {
		if alive[i] {
			out = append(out, l.entries[i])
		}
	}
	clear(l.entries[len(out):])
	l.entries = out
}

func (l *pendingPruneLedger) takeOverlapping(from, to time.Time) []pendingPruneEntry {
	if l == nil || len(l.entries) == 0 || to.IsZero() {
		return nil
	}
	fromW, toW := wallTime(from), wallTime(to)
	if !fromW.IsZero() && toW.Before(fromW) {
		return nil
	}
	lo := 0
	if !fromW.IsZero() {
		lo = sort.Search(len(l.entries), func(k int) bool { return !l.entries[k].end.Before(fromW) })
	}
	hi := lo
	for hi < len(l.entries) && !l.entries[hi].start.After(toW) {
		hi++
	}
	if lo == hi {
		return nil
	}
	taken := make([]pendingPruneEntry, hi-lo)
	copy(taken, l.entries[lo:hi])
	for _, e := range taken {
		if l.total >= e.count {
			l.total -= e.count
		} else {
			l.total = 0
		}
	}
	l.entries = slices.Delete(l.entries, lo, hi)
	return taken
}

func (l *pendingPruneLedger) drainAll() []pendingPruneEntry {
	if l == nil || len(l.entries) == 0 {
		return nil
	}
	out := l.entries
	l.entries = nil
	l.total = 0
	return out
}

func (l *pendingPruneLedger) totalCount() uint64 {
	if l == nil {
		return 0
	}
	return l.total
}

func (l *pendingPruneLedger) reset() {
	if l == nil {
		return
	}
	clear(l.entries)
	l.entries = nil
	l.total = 0
}

// OrphanSource labels an orphan span opened or recorded because a connection's
// recorder retired, so the end-of-recording summary can report protocol,
// destination, and retirement reason without mislabeling capture holes or
// left-out exchanges.
type OrphanSource struct {
	Protocol string
	Dest     string
	Reason   string
}

const maxLabeledOrphanSources = 64

// labeledSpans tracks orphan spans grouped by OrphanSource, bounded to
// maxLabeledOrphanSources distinct labels. The zero value is ready to use and
// allocates nothing until the first labeled span is added.
type labeledSpans struct {
	mu      sync.Mutex
	order   []OrphanSource
	byLabel map[OrphanSource]*Spans
}

func (l *labeledSpans) spansFor(src OrphanSource) *Spans {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.byLabel == nil {
		l.byLabel = make(map[OrphanSource]*Spans)
	}
	if sp, ok := l.byLabel[src]; ok {
		return sp
	}
	if len(l.order) >= maxLabeledOrphanSources {
		// Drop label attribution past the cap rather than misattributing to an
		// unrelated source; m.orphans still suppresses overlapping test cases.
		return nil
	}
	sp := &Spans{}
	l.order = append(l.order, src)
	l.byLabel[src] = sp
	return sp
}

func (l *labeledSpans) Open(start time.Time, src OrphanSource) func() {
	if l == nil || start.IsZero() || src == (OrphanSource{}) {
		return func() {}
	}
	return l.spansFor(src).Open(start)
}

func (l *labeledSpans) Record(start, end time.Time, src OrphanSource) {
	if l == nil || start.IsZero() || src == (OrphanSource{}) {
		return
	}
	l.spansFor(src).Record(start, end)
}

func (l *labeledSpans) Overlapping(start, end time.Time) []OrphanSource {
	if l == nil || start.IsZero() || end.IsZero() {
		return nil
	}
	l.mu.Lock()
	if len(l.order) == 0 {
		l.mu.Unlock()
		return nil
	}
	type entry struct {
		src OrphanSource
		sp  *Spans
	}
	entries := make([]entry, len(l.order))
	for i, src := range l.order {
		entries[i] = entry{src: src, sp: l.byLabel[src]}
	}
	l.mu.Unlock()

	var matched []OrphanSource
	for _, e := range entries {
		if over, _ := e.sp.Overlaps(start, end); over {
			matched = append(matched, e.src)
		}
	}
	return matched
}

func (l *labeledSpans) CheckedBefore(t time.Time) {
	if l == nil || t.IsZero() {
		return
	}
	l.mu.Lock()
	if len(l.order) == 0 {
		l.mu.Unlock()
		return
	}
	spans := make([]*Spans, 0, len(l.order))
	for _, src := range l.order {
		spans = append(spans, l.byLabel[src])
	}
	l.mu.Unlock()
	for _, sp := range spans {
		sp.CheckedBefore(t)
	}
}
