package integrations

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

// OutsideWriteDiff describes one difference observed between a live call and a
// candidate outside-of-test recording, carrying the dynamicval judge result so
// every protocol uses one shared definition of "changed".
type OutsideWriteDiff struct {
	Verdict        dynamicval.Verdict
	Kind           dynamicval.Kind
	MarkedOrMasked bool
	ListOrderOnly  bool
}

// IsOutsideWriteDiffChanged reports whether diff counts as a real change for
// the shared outside-of-test write/pause guard.
//
// Rules:
//   - A moved clock timestamp (VerdictAppMinted with KindTimestamp), a marked
//     or masked field (MarkedOrMasked), and list-order-only differences
//     (ListOrderOnly) count as NOT changed when the shape's recorded answers
//     carry no data (heartbeats and plain acks answer as today, including N+1
//     calls), and enforce present-pause-only + no-reuse when recorded answers
//     carry data.
//   - VerdictDifferent, VerdictUnclear, and new app-made IDs/tokens
//     (VerdictAppMinted with Kind != KindTimestamp) always count as changed.
func IsOutsideWriteDiffChanged(diff OutsideWriteDiff, answerHasData bool) bool {
	if diff.MarkedOrMasked || diff.ListOrderOnly {
		return answerHasData
	}
	if diff.Verdict == dynamicval.VerdictAppMinted && diff.Kind == dynamicval.KindTimestamp {
		return answerHasData
	}
	return true
}

func hasAnyNonExemptDiff(diffs []OutsideWriteDiff) bool {
	for _, d := range diffs {
		if !d.MarkedOrMasked && !d.ListOrderOnly {
			return true
		}
	}
	return false
}

// OutsidePauseAction is the verdict returned by DecideOutsideChangedCall (and
// OutsidePauseCollector.Decide).
type OutsidePauseAction uint8

const (
	// OutsidePauseAsToday means the shared rule does not intervene: the call
	// is equal, differs only in marked/masked fields or list order, the
	// shape's recorded answers carry no data (all equal apart from times), or
	// outside-of-test strict guards are bypassed. Callers answer as today
	// (preserving repeat order "1 2 3 3 3" and N+1 heartbeats).
	OutsidePauseAsToday OutsidePauseAction = iota

	// OutsidePauseFallbackReleased means only ONE recorded answer exists for
	// this shape (so whether the answer carries data cannot be told). Callers
	// run their released (v3.13.23) choice: answer what v3.13.23 answers and
	// refuse what v3.13.23 refuses.
	OutsidePauseFallbackReleased

	// OutsidePauseServe means the shared rule selected Mock (the next unused,
	// non-ticked-off recording in the present pause in recorded order).
	//
	// Caller contract: "serve" only counts once the store has marked the
	// recording as used; if another call was faster and claimed Mock first,
	// ask the function again (at most as often as there are candidates) and
	// never hand the same recording out twice. Every protocol wiring should
	// cover two equal-shaped concurrent calls under -race.
	OutsidePauseServe

	// OutsidePauseRefuse means the call must be refused (never reusing a used
	// recording and never guessing across pauses when an earlier pause still
	// has an unused recording or no unused recording exists in the present
	// pause). Reason names the cause and TickedOff names any earlier-pause
	// recording ticked off for changed calls only.
	OutsidePauseRefuse
)

// OutsidePauseRefuseReason names why DecideOutsideChangedCall refused a call
// so refused late/extra calls are counted and named, never hidden.
type OutsidePauseRefuseReason string

const (
	OutsidePauseRefuseNone           OutsidePauseRefuseReason = ""
	OutsidePauseRefuseAllUsed        OutsidePauseRefuseReason = "all_recorded_used"
	OutsidePauseRefuseEarlierUnused  OutsidePauseRefuseReason = "earlier_pause_unused"
	OutsidePauseRefuseNoPresentPause OutsidePauseRefuseReason = "no_present_pause_unused"
)

// OutsidePauseDecision is the result of DecideOutsideChangedCall /
// OutsidePauseCollector.Decide.
type OutsidePauseDecision[T any] struct {
	Action         OutsidePauseAction
	Candidate      T
	Mock           *models.Mock
	Reason         OutsidePauseRefuseReason
	TickedOff      string
	AnswersHasData bool
	CurrentPause   int
}

// OutsideChangedCallRequest configures DecideOutsideChangedCall and
// NewOutsidePauseCollector.
type OutsideChangedCallRequest[T any] struct {
	// ShapeKey uniquely identifies the request shape within the protocol
	// (for example "http:POST:/api/jobs" or "redis:SET:jobs:*"). The shared
	// function decides once per shape whether its recorded answers carry data
	// and caches the result for the staging so later calls do zero answer
	// comparisons. Empty ShapeKey disables caching for that call.
	ShapeKey string

	// Diffs holds the dynamicval-judged differences between the live call and
	// the recorded invocation. Empty means an EQUAL call (always
	// OutsidePauseAsToday).
	Diffs []OutsideWriteDiff

	// MockOf extracts the *models.Mock from a candidate. Required for
	// DecideOutsideChangedCall; defaults to identity for []*models.Mock when
	// omitted in NewOutsidePauseCollector.
	MockOf func(T) *models.Mock

	// IsUsed optionally reports parser-local usage in addition to the store's
	// IsRecordingUsed(db, mk) check. May be nil.
	IsUsed func(T) bool

	// AnswerBytes optionally extracts canonical answer bytes for the
	// once-per-shape "differs in more than times" classification. When nil,
	// the built-in protocol-aware mock answer comparator is used.
	AnswerBytes func(T) []byte

	// State optionally supplies caller-owned per-staging state when db does
	// not implement ParserKeep (minimal unit-test stubs). Ignored whenever db
	// (or its unwrapped root) implements ParserKeep (MockManager, heldScope,
	// scopedMockDb).
	State *OutsidePauseState
}

// maxPauseUnwrapDepth bounds BaseMockDb/RootMockMemDb unwrapping so a cyclic
// test stub cannot loop forever.
const maxPauseUnwrapDepth = 16

func unwrapRunPlacer(db MockMemDb) RunPlacer {
	type baseProvider interface{ BaseMockDb() MockMemDb }
	for depth := 0; db != nil && depth < maxPauseUnwrapDepth; depth++ {
		if rp, ok := db.(RunPlacer); ok {
			return rp
		}
		var next MockMemDb
		if u, ok := db.(rootMockMemDbUnwrapper); ok {
			next = u.RootMockMemDb()
		}
		if next == nil || next == db {
			if bp, ok := db.(baseProvider); ok {
				next = bp.BaseMockDb()
			}
		}
		if next == nil || next == db {
			return nil
		}
		db = next
	}
	return nil
}

func unwrapPauseStoreRoot(db MockMemDb) MockMemDb {
	type baseProvider interface{ BaseMockDb() MockMemDb }
	cur := db
	for depth := 0; cur != nil && depth < maxPauseUnwrapDepth; depth++ {
		var next MockMemDb
		if u, ok := cur.(rootMockMemDbUnwrapper); ok {
			next = u.RootMockMemDb()
		}
		if next == nil || next == cur {
			if bp, ok := cur.(baseProvider); ok {
				next = bp.BaseMockDb()
			}
		}
		if next == nil || next == cur {
			break
		}
		cur = next
	}
	return cur
}

// CurrentPauseIndex returns the current pause index on db together with the
// store's WindowSchedule. Both in-memory stores and disk-backed
// ExactPoolWindow stores keep RunPlace's WindowSchedule and Reached anchor in
// RAM, so this works identically on memory and off-heap disk paths.
//
// Mapping (0 = start-up before Window(0); 1..N = pause after test 0..N-1):
//   - Start-up (Reached == 0): 0.
//   - Test i open (Reached == RunOpen(i) == 2*i+1): i (the pause just before
//     test i, so late calls arriving after test i opened resolve to the pause
//     immediately preceding it).
//   - Pause after test i (Reached == RunEnd(i) == 2*i+2): i+1.
//   - Set ended (SetEnd == true): N (after the last test).
//   - Non-exact fallback: when exact serving is off and the test window is
//     closed (CloseActiveTestWindow ran before EndRunTest, leaving an odd
//     Reached), returns (Reached+1)/2 (the pause after test i). This stays
//     stable even when TrackerAhead is set while announcing the next test.
//
// Returns ok=false when db is nil, exposes no RunPlacer, or has no seeded
// WindowSchedule (for example keploy mock replay without recorded windows).
func isNonExactWindowClosed(db MockMemDb) bool {
	if OutsideTestView(db) {
		return true
	}
	// In non-exact mode (KEPLOY_PROVEN off), OutsideTestView/IsOutsideTest
	// return false even after CloseActiveTestWindow (and also whenever
	// TrackerAhead is true while announcing the next test). Inspect the
	// unwrapped root store's IsTestWindowActive() when it is a real store
	// (implements ParserKeep) so the pause stays at (Reached+1)/2 instead of
	// jumping backwards by one pause.
	root := unwrapPauseStoreRoot(db)
	if root == nil {
		return false
	}
	if _, ok := root.(ParserKeep); ok {
		return !root.IsTestWindowActive()
	}
	return false
}

// nonExactActiveWindowPause resolves the active window's pause index from
// CurrentTestWindow() on a real root store (implements ParserKeep). This
// closes the brief window-opening gap in SetMocksWithWindow where the new
// window is already active before placeWindowAt advances RunPlace.Reached.
func nonExactActiveWindowPause(db MockMemDb, w *models.WindowSchedule) (int, bool) {
	root := unwrapPauseStoreRoot(db)
	if root == nil {
		return -1, false
	}
	if _, ok := root.(ParserKeep); !ok || !root.IsTestWindowActive() {
		return -1, false
	}
	winStart, _ := root.CurrentTestWindow()
	if winStart.IsZero() || winStart.Equal(models.BaseTime) {
		return -1, false
	}
	idx := w.CurrentIndex(winStart)
	if idx < 0 {
		return -1, false
	}
	return idx, true
}

func CurrentPauseIndex(db MockMemDb) (pause int, sched *models.WindowSchedule, ok bool) {
	if db == nil {
		return -1, nil, false
	}
	rp := unwrapRunPlacer(db)
	if rp == nil {
		return -1, nil, false
	}
	p := rp.RunPlace()
	w := p.Windows
	n := w.Len()
	if n == 0 {
		return -1, nil, false
	}
	if p.SetEnd {
		return n, w, true
	}
	cur := 0
	if p.Reached > 0 {
		cur = p.Reached / 2
	}
	if _, exact := SequenceViewOf(db); !exact {
		if p.Reached > 0 && p.Reached%2 == 1 && isNonExactWindowClosed(db) {
			cur = (p.Reached + 1) / 2
		} else if idx, hasWin := nonExactActiveWindowPause(db, w); hasWin && idx > cur {
			cur = idx
		}
	}
	if cur > n {
		cur = n
	}
	return cur, w, true
}

// RecordingPauseIndex maps a recorded outside-of-test mock mk to its pause
// index in sched using models.PlaceOf(mk):
//   - 0: start-up (before Window(0).Start)
//   - 1..sched.Len(): gap after test 0..sched.Len()-1
//
// Returns (-1, false) when sched is empty, mk is nil, or models.PlaceOf(mk) is
// zero.
func RecordingPauseIndex(sched *models.WindowSchedule, mk *models.Mock) (int, bool) {
	if sched.Len() == 0 || mk == nil {
		return -1, false
	}
	at := models.PlaceOf(mk)
	if at.IsZero() {
		return -1, false
	}
	return sched.CurrentIndex(at) + 1, true
}

func pauseMaxEnd(w *models.WindowSchedule, idx int) time.Time {
	var best time.Time
	for i := 0; i <= idx; i++ {
		if end := w.Window(i).End; end.After(best) {
			best = end
		}
	}
	return best
}

// CurrentPauseWindow returns the recorded time bounds (start, end) of the
// current pause on db (zero start = unbounded below at start-up; zero end =
// unbounded above after the last test). Uses CurrentPauseIndex so it works
// identically in memory and with ExactPoolWindow on disk.
func CurrentPauseWindow(db MockMemDb) (start, end time.Time, ok bool) {
	cur, w, ok := CurrentPauseIndex(db)
	if !ok {
		return time.Time{}, time.Time{}, false
	}
	n := w.Len()
	if cur == 0 {
		firstStart := w.Window(0).Start
		if firstStart.IsZero() {
			return time.Time{}, time.Time{}, false
		}
		return time.Time{}, firstStart, true
	}
	prevIdx := cur - 1
	if cur < n {
		nextStart := w.Window(cur).Start
		if nextStart.IsZero() {
			return time.Time{}, time.Time{}, false
		}
		if from, gapOK := w.GapBefore(nextStart); gapOK {
			return from, nextStart, true
		}
		tiedStart := w.Window(prevIdx).Start.Equal(nextStart) ||
			(cur+1 < n && w.Window(cur+1).Start.Equal(nextStart))
		if !tiedStart {
			return time.Time{}, time.Time{}, false
		}
		from := pauseMaxEnd(w, prevIdx)
		if from.IsZero() || !from.Before(nextStart) {
			return time.Time{}, time.Time{}, false
		}
		return from, nextStart, true
	}
	from := pauseMaxEnd(w, prevIdx)
	if from.IsZero() {
		return time.Time{}, time.Time{}, false
	}
	return from, time.Time{}, true
}

type outsidePauseSlot struct{}

type shapeAnswerCacheEntry struct {
	hasData      bool
	checkedCount int
}

// OutsidePauseState holds per-staging cached shape answer classifications
// (whether a shape's recorded answers differ in more than times) and the set
// of earlier-pause recording names ticked off for changed calls only.
//
// On real stores (MockManager, heldScope, scopedMockDb), this state is kept on
// the store root via ParserKeep and cleared automatically on restage or Close
// via WhenRestaged, so it is shared across every wrapper/path of the same
// store and never leaks across sets.
type OutsidePauseState struct {
	mu        sync.Mutex
	epoch     uint64
	hasEpoch  bool
	shapes    map[string]shapeAnswerCacheEntry
	tickedOff map[string]struct{}
}

// NewOutsidePauseState constructs standalone per-staging state for callers or
// unit-test stubs whose MockMemDb does not implement ParserKeep.
func NewOutsidePauseState() *OutsidePauseState {
	return &OutsidePauseState{}
}

func (s *OutsidePauseState) resetLocked(epoch uint64, hasEpoch bool) {
	s.epoch = epoch
	s.hasEpoch = hasEpoch
	s.shapes = nil
	s.tickedOff = nil
}

func (s *OutsidePauseState) syncEpochLocked(epoch uint64, hasEpoch bool) {
	if !hasEpoch {
		return
	}
	if !s.hasEpoch || s.epoch != epoch {
		s.resetLocked(epoch, true)
	}
}

func (s *OutsidePauseState) arm(root MockMemDb) {
	var inArm atomic.Bool
	inArm.Store(true)
	WhenRestaged(root, outsidePauseSlot{}, func() {
		curEpoch, hasEpoch := StagingEpochOf(root)
		s.mu.Lock()
		cleared := !hasEpoch || !s.hasEpoch || curEpoch != s.epoch
		if cleared {
			s.resetLocked(curEpoch, hasEpoch)
		}
		s.mu.Unlock()
		if !cleared && !inArm.Load() {
			s.arm(root)
		}
	})
	inArm.Store(false)
}

func resolveOutsidePauseState(db MockMemDb, fallback *OutsidePauseState) *OutsidePauseState {
	if db != nil {
		root := unwrapPauseStoreRoot(db)
		if root == nil {
			root = db
		}
		if raw, ok := Keep(root, outsidePauseSlot{}, func() any {
			st := &OutsidePauseState{}
			if ep, has := StagingEpochOf(root); has {
				st.epoch = ep
				st.hasEpoch = true
			}
			st.arm(root)
			return st
		}); ok {
			if st, ok := raw.(*OutsidePauseState); ok {
				if ep, has := StagingEpochOf(root); has {
					st.mu.Lock()
					st.syncEpochLocked(ep, true)
					st.mu.Unlock()
				}
				return st
			}
		}
	}
	return fallback
}

func (s *OutsidePauseState) lookupShape(shapeKey string) (shapeAnswerCacheEntry, bool) {
	if s == nil || shapeKey == "" {
		return shapeAnswerCacheEntry{}, false
	}
	s.mu.Lock()
	e, ok := s.shapes[shapeKey]
	s.mu.Unlock()
	return e, ok
}

func (s *OutsidePauseState) recordShape(shapeKey string, hasData bool, seenCount int) {
	if s == nil || shapeKey == "" || seenCount < 2 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.shapes == nil {
		s.shapes = make(map[string]shapeAnswerCacheEntry)
	}
	cur := s.shapes[shapeKey]
	if cur.hasData {
		if seenCount > cur.checkedCount {
			cur.checkedCount = seenCount
			s.shapes[shapeKey] = cur
		}
		return
	}
	if hasData || seenCount > cur.checkedCount {
		s.shapes[shapeKey] = shapeAnswerCacheEntry{
			hasData:      hasData,
			checkedCount: max(cur.checkedCount, seenCount),
		}
	}
}

func (s *OutsidePauseState) isTickedOff(name string) bool {
	if s == nil || name == "" {
		return false
	}
	s.mu.Lock()
	_, ok := s.tickedOff[name]
	s.mu.Unlock()
	return ok
}

func (s *OutsidePauseState) tryTickOff(name string) bool {
	if s == nil || name == "" {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tickedOff == nil {
		s.tickedOff = make(map[string]struct{})
	}
	if _, already := s.tickedOff[name]; already {
		return false
	}
	s.tickedOff[name] = struct{}{}
	return true
}

// IsTickedOffForChangedOutsideCalls reports whether recording name was ticked
// off by Rule 3 (earlier pause still had an unused recording) for changed
// outside-of-test calls in the current staging. Equal calls ignore this set
// and may still receive the ticked-off recording.
func IsTickedOffForChangedOutsideCalls(db MockMemDb, state *OutsidePauseState, name string) bool {
	if name == "" {
		return false
	}
	return resolveOutsidePauseState(db, state).isTickedOff(name)
}

const (
	// maxTrackedEarlierUnused bounds the in-order earlier-pause candidates kept
	// inside OutsidePauseCollector so concurrent streaming callers resolve up
	// to 16 simultaneous tick-off races in a single O(1)-memory pass without
	// re-streaming.
	maxTrackedEarlierUnused = 16
	// maxStreamRacedTickRetries caps re-stream retries when >16 concurrent
	// streaming callers exhaust all tracked earlier-pause entries at once.
	maxStreamRacedTickRetries = 64
)

type trackedEarlierMock[T any] struct {
	cand T
	mk   *models.Mock
	at   time.Time
}

// OutsidePauseCollector evaluates the unified outside-write and pause guard in a
// single O(1)-memory streaming pass over a shape's recorded outside-of-test
// candidates (including off-heap giant cohorts streamed via
// StreamWindowOffHeapCohortStaged on disk so both used and unused mocks are
// observed).
type OutsidePauseCollector[T any] struct {
	db    MockMemDb
	req   OutsideChangedCallRequest[T]
	state *OutsidePauseState

	bypass        bool
	equalLikeOnly bool
	curPause      int
	sched         *models.WindowSchedule
	hasSchedule   bool
	cachedShape   shapeAnswerCacheEntry
	hasCached     bool
	totalCount    int
	answersData   bool
	hasFirstAns   bool
	hasFirstBytes bool
	firstCand     T
	firstMock     *models.Mock
	firstAnsByte  []byte
	firstAnsTime  time.Time

	earlier         []trackedEarlierMock[T]
	earlierOverflow bool
	hasLater        bool
	racedTick       bool

	hasPresent      bool
	oldestPresent   T
	oldestPresentMk *models.Mock
	oldestPresentAt time.Time

	hasPresentEq      bool
	oldestPresentEq   T
	oldestPresentEqMk *models.Mock
	oldestPresentEqAt time.Time

	hasAnyUnused      bool
	oldestAnyUnused   T
	oldestAnyUnusedMk *models.Mock
	oldestAnyUnusedAt time.Time

	hasAnyUnusedEq      bool
	oldestAnyUnusedEq   T
	oldestAnyUnusedEqMk *models.Mock
	oldestAnyUnusedEqAt time.Time
}

// NewOutsidePauseCollector creates a streaming single-pass collector for
// DecideOutsideChangedCall. Feed every recorded outside-of-test candidate of
// the shape (both used and unused) via Add, then call Decide once.
func NewOutsidePauseCollector[T any](db MockMemDb, req OutsideChangedCallRequest[T]) *OutsidePauseCollector[T] {
	c := &OutsidePauseCollector[T]{
		db:       db,
		req:      req,
		curPause: -1,
	}
	if outsideGuardBypassed(db) || len(req.Diffs) == 0 {
		c.bypass = true
		return c
	}
	c.equalLikeOnly = !hasAnyNonExemptDiff(req.Diffs)
	c.state = resolveOutsidePauseState(db, req.State)
	if entry, ok := c.state.lookupShape(req.ShapeKey); ok {
		c.cachedShape = entry
		c.hasCached = true
		c.answersData = entry.hasData
	}
	c.curPause, c.sched, c.hasSchedule = CurrentPauseIndex(db)
	return c
}

// Add observes one recorded outside-of-test candidate of the shape (used or
// unused). Keeps O(1) memory regardless of cohort size.
func (c *OutsidePauseCollector[T]) Add(cand T) {
	if c.bypass || c.req.MockOf == nil {
		return
	}
	mk := c.req.MockOf(cand)
	if mk == nil {
		return
	}
	c.totalCount++

	// Determine whether the shape's recorded answers carry data (differ in
	// more than times). Once proven true, skip all answer comparisons.
	// Always capture candidate 1 while !c.answersData so that if a later call
	// observes a larger cohort than cachedShape.checkedCount, we compare the
	// extra candidate(s) against candidate 1 (deferring AnswerBytes(firstCand)
	// until a comparison is actually needed).
	if !c.answersData {
		if !c.hasFirstAns {
			c.hasFirstAns = true
			c.firstCand = cand
			c.firstMock = mk
			c.firstAnsTime = models.PlaceOf(mk)
		} else if !c.hasCached || c.totalCount > c.cachedShape.checkedCount {
			var equal bool
			if c.req.AnswerBytes != nil {
				if !c.hasFirstBytes {
					c.hasFirstBytes = true
					c.firstAnsByte = c.req.AnswerBytes(c.firstCand)
				}
				ans := c.req.AnswerBytes(cand)
				equal = AnswersEqualApartFromTimes(c.firstAnsByte, c.firstAnsTime, ans, models.PlaceOf(mk))
			} else {
				equal = mocksAnswerEqualApartFromTimes(c.firstMock, mk)
			}
			if !equal {
				c.answersData = true
				c.firstAnsByte = nil
				c.firstMock = nil
				var zero T
				c.firstCand = zero
			}
		}
	}

	// Rule 1: a used recording is NEVER given again,
	// whichever path used it. Unnamed recordings fail closed as used.
	if mk.Name == "" || (c.req.IsUsed != nil && c.req.IsUsed(cand)) || IsRecordingUsed(c.db, mk) {
		return
	}

	at := models.PlaceOf(mk)
	recPause := -1
	placed := false
	if c.hasSchedule {
		recPause, placed = RecordingPauseIndex(c.sched, mk)
	}

	// For equal-like calls (marked/masked or list-order-only), recordings
	// ticked off ONLY for changed calls remain eligible in the present pause
	// (and overall when no WindowSchedule exists).
	if !c.hasAnyUnusedEq || earlierRecording(at, mk.Name, c.oldestAnyUnusedEqAt, c.oldestAnyUnusedEqMk.Name) {
		c.hasAnyUnusedEq = true
		c.oldestAnyUnusedEq = cand
		c.oldestAnyUnusedEqMk = mk
		c.oldestAnyUnusedEqAt = at
	}
	if placed && recPause == c.curPause {
		if !c.hasPresentEq || earlierRecording(at, mk.Name, c.oldestPresentEqAt, c.oldestPresentEqMk.Name) {
			c.hasPresentEq = true
			c.oldestPresentEq = cand
			c.oldestPresentEqMk = mk
			c.oldestPresentEqAt = at
		}
	}

	// Rule 3: skip recordings already ticked off for changed calls.
	if c.state.isTickedOff(mk.Name) {
		return
	}

	if !c.hasAnyUnused || earlierRecording(at, mk.Name, c.oldestAnyUnusedAt, c.oldestAnyUnusedMk.Name) {
		c.hasAnyUnused = true
		c.oldestAnyUnused = cand
		c.oldestAnyUnusedMk = mk
		c.oldestAnyUnusedAt = at
	}

	if !placed {
		return
	}
	switch {
	case recPause < c.curPause:
		c.recordEarlierUnused(trackedEarlierMock[T]{cand: cand, mk: mk, at: at})
	case recPause == c.curPause:
		if !c.hasPresent || earlierRecording(at, mk.Name, c.oldestPresentAt, c.oldestPresentMk.Name) {
			c.hasPresent = true
			c.oldestPresent = cand
			c.oldestPresentMk = mk
			c.oldestPresentAt = at
		}
	default:
		c.hasLater = true
	}
}

func (c *OutsidePauseCollector[T]) recordEarlierUnused(entry trackedEarlierMock[T]) {
	// Deduplicate by recording name so repeated Add of the same mock never
	// consumes two slots in the bounded earlier-pause slice.
	for i := range c.earlier {
		if c.earlier[i].mk.Name == entry.mk.Name {
			return
		}
	}
	pos := len(c.earlier)
	for i := range c.earlier {
		if earlierRecording(entry.at, entry.mk.Name, c.earlier[i].at, c.earlier[i].mk.Name) {
			pos = i
			break
		}
	}
	if len(c.earlier) < maxTrackedEarlierUnused {
		c.earlier = append(c.earlier, trackedEarlierMock[T]{})
		copy(c.earlier[pos+1:], c.earlier[pos:])
		c.earlier[pos] = entry
		return
	}
	c.earlierOverflow = true
	if pos >= maxTrackedEarlierUnused {
		return
	}
	copy(c.earlier[pos+1:], c.earlier[pos:maxTrackedEarlierUnused-1])
	c.earlier[pos] = entry
}

// RacedTick reports whether Decide hit a concurrent tick-off race after all
// bounded tracked earlier-pause candidates were simultaneously claimed by
// other goroutines, signaling streaming callers to re-stream once.
func (c *OutsidePauseCollector[T]) RacedTick() bool {
	return c != nil && c.racedTick
}

func earlierRecording(atA time.Time, nameA string, atB time.Time, nameB string) bool {
	if !atA.Equal(atB) {
		if atA.IsZero() {
			return false
		}
		if atB.IsZero() {
			return true
		}
		return atA.Before(atB)
	}
	return nameA < nameB
}

// Decide finalizes the verdict after all recorded candidates of the shape have
// been fed via Add.
//
// Caller contract: an OutsidePauseServe verdict only counts once the store has
// marked the recording as used; if another call was faster and claimed Mock
// first, ask the function again (at most as often as there are candidates) and
// never hand the same recording out twice. Every wiring should cover two
// equal-shaped concurrent calls under -race.
func (c *OutsidePauseCollector[T]) Decide() OutsidePauseDecision[T] {
	dec, _ := c.decideInternal()
	return dec
}

func (c *OutsidePauseCollector[T]) decideInternal() (OutsidePauseDecision[T], bool) {
	if c.bypass || c.totalCount == 0 {
		return OutsidePauseDecision[T]{
			Action:       OutsidePauseAsToday,
			CurrentPause: c.curPause,
		}, false
	}

	// Single recorded answer (and no earlier observation of >=2 recordings of
	// this shape in the same staging): nobody can tell whether it carries
	// data, so delegate to released v3.13.23 behavior.
	effectiveTotal := c.totalCount
	if c.hasCached && c.cachedShape.checkedCount > effectiveTotal {
		effectiveTotal = c.cachedShape.checkedCount
	}
	if effectiveTotal < 2 {
		return OutsidePauseDecision[T]{
			Action:       OutsidePauseFallbackReleased,
			CurrentPause: c.curPause,
		}, false
	}

	// Cache shape classification once per shape per staging.
	hasData := c.answersData || (c.hasCached && c.cachedShape.hasData)
	c.state.recordShape(c.req.ShapeKey, hasData, c.totalCount)

	// Rule 4: answers without data (all equal apart from times, such as
	// heartbeats) are answered as today, including N+1 calls.
	if !hasData {
		return OutsidePauseDecision[T]{
			Action:         OutsidePauseAsToday,
			AnswersHasData: false,
			CurrentPause:   c.curPause,
		}, false
	}

	// Ruling for equal-like calls (marked/masked field or list-order-only) on
	// a data-bearing shape:
	//   (a) caller exact match in everything incl. marked field first,
	//   (b) next UNUSED recording of the present pause (no earlier-pause
	//       tick-off, never a later pause),
	//   (c) none left -> REFUSE (never a later pause, never a used one).
	// Without data: already returned OutsidePauseAsToday above.
	if c.equalLikeOnly {
		if !c.hasAnyUnusedEq {
			return OutsidePauseDecision[T]{
				Action:         OutsidePauseRefuse,
				Reason:         OutsidePauseRefuseAllUsed,
				AnswersHasData: true,
				CurrentPause:   c.curPause,
			}, false
		}
		if !c.hasSchedule {
			return OutsidePauseDecision[T]{
				Action:         OutsidePauseServe,
				Candidate:      c.oldestAnyUnusedEq,
				Mock:           c.oldestAnyUnusedEqMk,
				AnswersHasData: true,
				CurrentPause:   c.curPause,
			}, false
		}
		if c.hasPresentEq {
			return OutsidePauseDecision[T]{
				Action:         OutsidePauseServe,
				Candidate:      c.oldestPresentEq,
				Mock:           c.oldestPresentEqMk,
				AnswersHasData: true,
				CurrentPause:   c.curPause,
			}, false
		}
		return OutsidePauseDecision[T]{
			Action:         OutsidePauseRefuse,
			Reason:         OutsidePauseRefuseNoPresentPause,
			AnswersHasData: true,
			CurrentPause:   c.curPause,
		}, false
	}

	// Verify at least one diff is actually changed under the data-bearing rule
	// (includes moved timestamps when hasData == true, excludes marked/masked
	// and list-order-only diffs).
	changed := false
	for _, d := range c.req.Diffs {
		if IsOutsideWriteDiffChanged(d, true) {
			changed = true
			break
		}
	}
	if !changed {
		return OutsidePauseDecision[T]{
			Action:         OutsidePauseAsToday,
			AnswersHasData: true,
			CurrentPause:   c.curPause,
		}, false
	}

	// Rule 1: if no unused (non-ticked-off) recording remains anywhere, refuse
	// (a used data-bearing recording is never given again).
	if !c.hasAnyUnused {
		return OutsidePauseDecision[T]{
			Action:         OutsidePauseRefuse,
			Reason:         OutsidePauseRefuseAllUsed,
			AnswersHasData: true,
			CurrentPause:   c.curPause,
		}, false
	}

	// No seeded WindowSchedule (e.g. keploy mock replay without test windows):
	// still never reuse a used recording; serve the next unused recording in
	// recorded order.
	if !c.hasSchedule {
		return OutsidePauseDecision[T]{
			Action:         OutsidePauseServe,
			Candidate:      c.oldestAnyUnused,
			Mock:           c.oldestAnyUnusedMk,
			AnswersHasData: true,
			CurrentPause:   c.curPause,
		}, false
	}

	// Rule 3: an earlier pause (including start-up pause 0) still has an
	// unused recording of this shape -> refuse and tick off the oldest one
	// for changed calls only (equal calls can still get it). Walk the bounded
	// in-order earlier-pause candidates so concurrent streaming callers
	// resolve simultaneous tick-offs in one pass without falsely refusing when
	// no unticked earlier-pause recording remains.
	if len(c.earlier) > 0 {
		for i := range c.earlier {
			name := c.earlier[i].mk.Name
			if c.state.tryTickOff(name) {
				return OutsidePauseDecision[T]{
					Action:         OutsidePauseRefuse,
					Reason:         OutsidePauseRefuseEarlierUnused,
					TickedOff:      name,
					AnswersHasData: true,
					CurrentPause:   c.curPause,
				}, false
			}
		}
		if c.earlierOverflow {
			c.racedTick = true
			return OutsidePauseDecision[T]{
				Action:         OutsidePauseRefuse,
				Reason:         OutsidePauseRefuseEarlierUnused,
				AnswersHasData: true,
				CurrentPause:   c.curPause,
			}, true
		}
		// All earlier-pause unused recordings observed during this pass were
		// ticked off by concurrent goroutines; fall through to present-pause
		// serving or exact refusal reason.
		if !c.hasPresent && !c.hasLater {
			return OutsidePauseDecision[T]{
				Action:         OutsidePauseRefuse,
				Reason:         OutsidePauseRefuseAllUsed,
				AnswersHasData: true,
				CurrentPause:   c.curPause,
			}, false
		}
	}

	// Rule 2: unused recordings only in the present pause (and none in an
	// earlier pause) -> give the next one in recorded order.
	if c.hasPresent {
		return OutsidePauseDecision[T]{
			Action:         OutsidePauseServe,
			Candidate:      c.oldestPresent,
			Mock:           c.oldestPresentMk,
			AnswersHasData: true,
			CurrentPause:   c.curPause,
		}, false
	}

	// Present pause has no unused recordings left (remaining unused are only
	// in future pauses) -> refuse so we never steal a later pause's answer.
	return OutsidePauseDecision[T]{
		Action:         OutsidePauseRefuse,
		Reason:         OutsidePauseRefuseNoPresentPause,
		AnswersHasData: true,
		CurrentPause:   c.curPause,
	}, false
}

// DecideOutsideChangedCallStream runs OutsidePauseCollector over a streaming
// cohort (such as StreamWindowOffHeapCohortStaged on disk, including both used
// and unused recordings), automatically retrying if concurrent goroutines
// exhaust all bounded tracked earlier-pause candidates during a single pass.
//
// Caller contract: an OutsidePauseServe verdict only counts once the store has
// marked the recording as used; if another call was faster and claimed Mock
// first, ask the function again (at most as often as there are candidates) and
// never hand the same recording out twice. Every wiring should cover two
// equal-shaped concurrent calls under -race.
func DecideOutsideChangedCallStream[T any](
	db MockMemDb,
	req OutsideChangedCallRequest[T],
	stream func(add func(T)) error,
) (OutsidePauseDecision[T], error) {
	if stream == nil || req.MockOf == nil || outsideGuardBypassed(db) || len(req.Diffs) == 0 {
		return OutsidePauseDecision[T]{
			Action:       OutsidePauseAsToday,
			CurrentPause: -1,
		}, nil
	}
	for attempt := 0; attempt <= maxStreamRacedTickRetries; attempt++ {
		col := NewOutsidePauseCollector(db, req)
		if err := stream(col.Add); err != nil {
			return OutsidePauseDecision[T]{}, err
		}
		dec, racedTick := col.decideInternal()
		if !racedTick {
			return dec, nil
		}
	}
	col := NewOutsidePauseCollector(db, req)
	if err := stream(col.Add); err != nil {
		return OutsidePauseDecision[T]{}, err
	}
	return col.Decide(), nil
}

// DecideOutsideChangedCall is the single shared outside-write and pause decision
// function for outside-of-test calls (and late background calls arriving after
// the next test opened) after exact matching did not find an equal recording.
//
// Pass ALL recorded outside-of-test candidates of req.ShapeKey (both used and
// unused) without pre-filtering out used ones so the shape's recorded answers
// can be classified accurately. The candidates slice is never mutated in place.
//
// Caller contract: an OutsidePauseServe verdict only counts once the store has
// marked the recording as used; if another call was faster and claimed Mock
// first, ask the function again (at most as often as there are candidates) and
// never hand the same recording out twice. Every wiring should cover two
// equal-shaped concurrent calls under -race.
func DecideOutsideChangedCall[T any](
	db MockMemDb,
	req OutsideChangedCallRequest[T],
	candidates []T,
) OutsidePauseDecision[T] {
	if len(candidates) == 0 || req.MockOf == nil || outsideGuardBypassed(db) || len(req.Diffs) == 0 {
		return OutsidePauseDecision[T]{
			Action:       OutsidePauseAsToday,
			CurrentPause: -1,
		}
	}
	// Retry only if a concurrent goroutine ticked off the exact same oldest
	// earlier-pause recording between Add and tryTickOff, so concurrent calls
	// never double-tick one recording.
	for attempt := 0; attempt <= len(candidates); attempt++ {
		col := NewOutsidePauseCollector(db, req)
		for i := range candidates {
			col.Add(candidates[i])
		}
		dec, racedTick := col.decideInternal()
		if !racedTick {
			return dec
		}
	}
	col := NewOutsidePauseCollector(db, req)
	for i := range candidates {
		col.Add(candidates[i])
	}
	return col.Decide()
}

// maxAnswerCompareBytes caps structured parsing of huge answers so a 1 MB+
// payload never causes quadratic work; unequal payloads above this cap fail
// safe as carrying data.
const maxAnswerCompareBytes = 1 << 20

// AnswersEqualApartFromTimes reports whether two recorded answer payloads a
// (recorded at tA) and b (recorded at tB) are identical once clock timestamps
// are ignored.
func AnswersEqualApartFromTimes(a []byte, tA time.Time, b []byte, tB time.Time) bool {
	if bytes.Equal(a, b) {
		return true
	}
	if len(a) == 0 || len(b) == 0 || len(a) > maxAnswerCompareBytes || len(b) > maxAnswerCompareBytes {
		return false
	}
	if !utf8.Valid(a) || !utf8.Valid(b) || hasBinaryControlByte(a) || hasBinaryControlByte(b) {
		return false
	}
	ta, tb := bytes.TrimSpace(a), bytes.TrimSpace(b)
	if len(ta) > 0 && len(tb) > 0 && (ta[0] == '{' || ta[0] == '[') && ta[0] == tb[0] {
		if ja, okA := decodeJSONNumberValue(ta); okA {
			if jb, okB := decodeJSONNumberValue(tb); okB {
				return jsonValuesEqualApartFromTimes("", ja, tA, jb, tB)
			}
		}
	}
	return textEqualApartFromTimes(string(a), tA, string(b), tB)
}

func hasBinaryControlByte(b []byte) bool {
	for _, c := range b {
		if c < 0x09 || (c > 0x0d && c < 0x20) {
			return true
		}
	}
	return false
}

func decodeJSONNumberValue(b []byte) (any, bool) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, false
	}
	return v, true
}

func jsonValuesEqualApartFromTimes(field string, a any, tA time.Time, b any, tB time.Time) bool {
	switch va := a.(type) {
	case nil:
		return b == nil
	case bool:
		vb, ok := b.(bool)
		return ok && va == vb
	case string:
		vb, ok := b.(string)
		if !ok {
			return false
		}
		return stringValuesEqualApartFromTimes(field, va, tA, vb, tB)
	case json.Number:
		vb, ok := b.(json.Number)
		if !ok {
			return false
		}
		sa, sb := va.String(), vb.String()
		if sa == sb {
			return true
		}
		return isClockTimestampDiff(field, sa, tA, sb, tB)
	case []any:
		vb, ok := b.([]any)
		if !ok || len(va) != len(vb) {
			return false
		}
		for i := range va {
			if !jsonValuesEqualApartFromTimes(field, va[i], tA, vb[i], tB) {
				return false
			}
		}
		return true
	case map[string]any:
		vb, ok := b.(map[string]any)
		if !ok || len(va) != len(vb) {
			return false
		}
		for k, aval := range va {
			bval, exists := vb[k]
			if !exists {
				return false
			}
			if !jsonValuesEqualApartFromTimes(k, aval, tA, bval, tB) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(a, b)
	}
}

func stringValuesEqualApartFromTimes(field, a string, tA time.Time, b string, tB time.Time) bool {
	if a == b {
		return true
	}
	if isClockTimestampDiff(field, a, tA, b, tB) {
		return true
	}
	if decA, okA := decodePrintableBase64(a); okA {
		if decB, okB := decodePrintableBase64(b); okB {
			if AnswersEqualApartFromTimes(decA, tA, decB, tB) {
				return true
			}
		}
	}
	return textEqualApartFromTimes(a, tA, b, tB)
}

// decodePrintableBase64 decodes s when it is canonical standard base64 of
// non-empty printable UTF-8 bytes (for example JSON-marshaled Go []byte column
// values such as Postgres DataRow timestamptz payloads).
func decodePrintableBase64(s string) ([]byte, bool) {
	if len(s) < 8 || len(s)%4 != 0 || len(s) > maxAnswerCompareBytes {
		return nil, false
	}
	dec, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(dec) == 0 || !utf8.Valid(dec) || hasBinaryControlByte(dec) {
		return nil, false
	}
	if base64.StdEncoding.EncodeToString(dec) != s {
		return nil, false
	}
	return dec, true
}

// ValuesEqualApartFromTimes compares two structured protocol answer values a
// (recorded at tA) and b (recorded at tB) ignoring wall-clock timestamps.
// Handles time.Time / *time.Time, []byte, signed/unsigned/float/json.Number
// numeric epochs, strings (including Postgres timestamptz +00 offsets and
// base64-encoded []byte values), booleans, slices, and maps.
func ValuesEqualApartFromTimes(a any, tA time.Time, b any, tB time.Time) bool {
	return typedValuesEqualApartFromTimes("", a, tA, b, tB)
}

func typedValuesEqualApartFromTimes(field string, a any, tA time.Time, b any, tB time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if ta, okA := unwrapTimeValue(a); okA {
		if tb, okB := unwrapTimeValue(b); okB {
			if ta.Equal(tb) {
				return true
			}
			return isClockTimestampDiff(field, ta.Format(time.RFC3339Nano), tA, tb.Format(time.RFC3339Nano), tB)
		}
		return false
	}
	if ba, okA := a.([]byte); okA {
		bb, okB := b.([]byte)
		if !okB {
			return false
		}
		return AnswersEqualApartFromTimes(ba, tA, bb, tB)
	}
	if na, okA := formatNumericValue(a); okA {
		nb, okB := formatNumericValue(b)
		if !okB {
			return false
		}
		if na == nb {
			return true
		}
		return isClockTimestampDiff(field, na, tA, nb, tB)
	}
	switch va := a.(type) {
	case bool:
		vb, ok := b.(bool)
		return ok && va == vb
	case string:
		vb, ok := b.(string)
		if !ok {
			return false
		}
		return stringValuesEqualApartFromTimes(field, va, tA, vb, tB)
	case []any:
		vb, ok := b.([]any)
		if !ok || len(va) != len(vb) {
			return false
		}
		for i := range va {
			if !typedValuesEqualApartFromTimes(field, va[i], tA, vb[i], tB) {
				return false
			}
		}
		return true
	case map[string]any:
		vb, ok := b.(map[string]any)
		if !ok || len(va) != len(vb) {
			return false
		}
		for k, aval := range va {
			bval, exists := vb[k]
			if !exists {
				return false
			}
			if !typedValuesEqualApartFromTimes(k, aval, tA, bval, tB) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(a, b)
	}
}

func unwrapTimeValue(v any) (time.Time, bool) {
	switch t := v.(type) {
	case time.Time:
		return t, true
	case *time.Time:
		if t == nil {
			return time.Time{}, false
		}
		return *t, true
	default:
		return time.Time{}, false
	}
}

func formatNumericValue(v any) (string, bool) {
	switch n := v.(type) {
	case json.Number:
		return n.String(), true
	case int:
		return strconv.FormatInt(int64(n), 10), true
	case int8:
		return strconv.FormatInt(int64(n), 10), true
	case int16:
		return strconv.FormatInt(int64(n), 10), true
	case int32:
		return strconv.FormatInt(int64(n), 10), true
	case int64:
		return strconv.FormatInt(n, 10), true
	case uint:
		return strconv.FormatUint(uint64(n), 10), true
	case uint8:
		return strconv.FormatUint(uint64(n), 10), true
	case uint16:
		return strconv.FormatUint(uint64(n), 10), true
	case uint32:
		return strconv.FormatUint(uint64(n), 10), true
	case uint64:
		return strconv.FormatUint(n, 10), true
	case float32:
		return strconv.FormatFloat(float64(n), 'f', -1, 32), true
	case float64:
		return strconv.FormatFloat(n, 'f', -1, 64), true
	default:
		return "", false
	}
}

// normalizeShortTZOffset turns Postgres-style two-digit timezone offsets
// (for example "2026-12-27 10:00:18.123456+00" or "-05") into RFC3339-compatible
// "+00:00" / "-05:00" so dynamicval.MatchTimestamp recognizes them.
func normalizeShortTZOffset(s string) string {
	n := len(s)
	if n < 22 || n > 40 {
		return s
	}
	if (s[n-3] == '+' || s[n-3] == '-') &&
		s[n-2] >= '0' && s[n-2] <= '9' &&
		s[n-1] >= '0' && s[n-1] <= '9' &&
		s[4] == '-' && s[7] == '-' && (s[10] == ' ' || s[10] == 'T') &&
		s[13] == ':' && s[16] == ':' {
		return s + ":00"
	}
	return s
}

func isClockTimestampDiff(field, a string, tA time.Time, b string, tB time.Time) bool {
	if a == b || a == "" || b == "" {
		return false
	}
	na, nb := normalizeShortTZOffset(a), normalizeShortTZOffset(b)
	if !tA.IsZero() && !tB.IsZero() {
		opts := dynamicval.Options{
			RecordedAt: tA,
			Now:        tB,
			FieldName:  field,
		}
		if dynamicval.MatchTimestamp(na, nb, opts) {
			return true
		}
		// MatchTimestamp compares replay >= recorded; check reversed order in
		// case candidates were passed out of chronological order.
		rev := dynamicval.Options{
			RecordedAt: tB,
			Now:        tA,
			FieldName:  field,
		}
		if dynamicval.MatchTimestamp(nb, na, rev) {
			return true
		}
		if dynamicval.SameClockDistanceAcrossZones(na, tA, nb, tB) ||
			dynamicval.SameClockDistanceAcrossZones(nb, tB, na, tA) {
			return true
		}
		return false
	}
	// Without mock timestamps, accept only explicit formatted date-time
	// layouts (never bare integers) so numeric IDs are never mistaken for
	// timestamps.
	return isExplicitFormattedTimestamp(na) && isExplicitFormattedTimestamp(nb)
}

var explicitTimestampLayouts = []string{
	time.RFC3339Nano,
	time.RFC3339,
	time.RFC1123,
	time.RFC1123Z,
	time.RFC822,
	time.RFC822Z,
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02 15:04:05.999999999-0700",
	"2006-01-02 15:04:05.999999999-07",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02 15:04:05-0700",
	"2006-01-02 15:04:05-07",
	"2006-01-02 15:04:05",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02T15:04:05",
}

func isExplicitFormattedTimestamp(s string) bool {
	if len(s) < 19 || len(s) > 40 {
		return false
	}
	for _, layout := range explicitTimestampLayouts {
		if _, err := time.Parse(layout, s); err == nil {
			return true
		}
	}
	return false
}

func isTextDelimiter(b byte) bool {
	switch b {
	case ' ', '\t', '\r', '\n', ',', ';', '=', '"', '\'', '(', ')', '[', ']', '{', '}', '<', '>':
		return true
	}
	return false
}

func textEqualApartFromTimes(a string, tA time.Time, b string, tB time.Time) bool {
	if a == b {
		return true
	}
	if isClockTimestampDiff("", strings.TrimSpace(a), tA, strings.TrimSpace(b), tB) {
		return true
	}
	// Compare line-by-line first so header/value lines like
	// "Date: Sun, 27 Dec 2026 05:00:00 GMT" keep spaces inside RFC1123 dates.
	linesA := strings.Split(a, "\n")
	linesB := strings.Split(b, "\n")
	if len(linesA) != len(linesB) {
		return false
	}
	for i := range linesA {
		la, lb := strings.TrimSuffix(linesA[i], "\r"), strings.TrimSuffix(linesB[i], "\r")
		if la == lb {
			continue
		}
		if ka, va, okA := strings.Cut(la, ":"); okA {
			if kb, vb, okB := strings.Cut(lb, ":"); okB && ka == kb {
				if isClockTimestampDiff(strings.TrimSpace(ka), strings.TrimSpace(va), tA, strings.TrimSpace(vb), tB) {
					continue
				}
			}
		}
		if !lineTokensEqualApartFromTimes(la, tA, lb, tB) {
			return false
		}
	}
	return true
}

func lineTokensEqualApartFromTimes(a string, tA time.Time, b string, tB time.Time) bool {
	ia, ib := 0, 0
	for ia < len(a) && ib < len(b) {
		if isTextDelimiter(a[ia]) || isTextDelimiter(b[ib]) {
			if a[ia] != b[ib] {
				return false
			}
			ia++
			ib++
			continue
		}
		sa, sb := ia, ib
		for ia < len(a) && !isTextDelimiter(a[ia]) {
			ia++
		}
		for ib < len(b) && !isTextDelimiter(b[ib]) {
			ib++
		}
		tokA, tokB := a[sa:ia], b[sb:ib]
		if tokA == tokB {
			continue
		}
		if isClockTimestampDiff("", tokA, tA, tokB, tB) {
			continue
		}
		// Check two-token SQL datetime "YYYY-MM-DD HH:MM:SS..." separated by a single space.
		if ia < len(a) && ib < len(b) && a[ia] == ' ' && b[ib] == ' ' {
			ia2, ib2 := ia+1, ib+1
			for ia2 < len(a) && !isTextDelimiter(a[ia2]) {
				ia2++
			}
			for ib2 < len(b) && !isTextDelimiter(b[ib2]) {
				ib2++
			}
			if isClockTimestampDiff("", a[sa:ia2], tA, b[sb:ib2], tB) {
				ia, ib = ia2, ib2
				continue
			}
		}
		return false
	}
	return ia == len(a) && ib == len(b)
}

func mocksAnswerEqualApartFromTimes(a, b *models.Mock) bool {
	if a == nil || b == nil {
		return a == b
	}
	// Disk-spilled responses elide inline payload fields; fail safe as
	// carrying data rather than comparing empty inline fields as equal.
	if a.HasSpilledResponse() || b.HasSpilledResponse() {
		return false
	}
	// Compare injected Fault specs ignoring the human-readable Observed text
	// so identical connection-reset/timeout endpoints stay equal while
	// differing faults count as data.
	if a.Spec.Fault != nil || b.Spec.Fault != nil {
		if !faultEqualApartFromObserved(a.Spec.Fault, b.Spec.Fault) {
			return false
		}
	}
	tA, tB := models.PlaceOf(a), models.PlaceOf(b)

	// HTTP/1.1
	if a.Spec.HTTPResp != nil || b.Spec.HTTPResp != nil {
		return httpRespEqualApartFromTimes(a.Spec.HTTPResp, tA, b.Spec.HTTPResp, tB)
	}
	// HTTP/2
	if a.Spec.HTTP2Resp != nil || b.Spec.HTTP2Resp != nil {
		return http2RespEqualApartFromTimes(a.Spec.HTTP2Resp, tA, b.Spec.HTTP2Resp, tB)
	}
	// gRPC
	if a.Spec.GRPCResp != nil || b.Spec.GRPCResp != nil {
		return grpcRespEqualApartFromTimes(a.Spec.GRPCResp, tA, b.Spec.GRPCResp, tB)
	}
	// Generic / Redis / Kafka / Pulsar / Aerospike / Memcached / Couchbase / ZooKeeper
	if len(a.Spec.GenericResponses) > 0 || len(b.Spec.GenericResponses) > 0 {
		return genericRespEqualApartFromTimes(a.Spec.GenericResponses, tA, b.Spec.GenericResponses, tB)
	}
	// PostgresV3 (compare Response only, ignoring request-side InvocationID/BindValues).
	if a.Spec.PostgresV3 != nil || b.Spec.PostgresV3 != nil {
		return postgresV3EqualApartFromTimes(a.Spec.PostgresV3, tA, b.Spec.PostgresV3, tB)
	}
	// MongoDB (compare Message only, ignoring wire Header IDs, ReadDelay, and
	// replica-set volatile metadata keys).
	if len(a.Spec.MongoResponses) > 0 || len(b.Spec.MongoResponses) > 0 {
		return mongoRespEqualApartFromTimes(a.Spec.MongoResponses, tA, b.Spec.MongoResponses, tB)
	}
	// Structured fallback for MySQL, PostgresV2, DNS.
	ba, errA := marshalRemainingMockAnswer(a)
	bb, errB := marshalRemainingMockAnswer(b)
	if errA != nil || errB != nil {
		return false
	}
	return AnswersEqualApartFromTimes(ba, tA, bb, tB)
}

func faultEqualApartFromObserved(a, b *models.Fault) bool {
	if a == nil || b == nil {
		return a == b
	}
	ca, cb := *a, *b
	ca.Observed = ""
	cb.Observed = ""
	return ca == cb
}

var mongoVolatileResponseKeys = map[string]struct{}{
	"$clusterTime":  {},
	"operationTime": {},
	"opTime":        {},
	"electionId":    {},
}

func stripMongoVolatileKeys(v any) any {
	switch tv := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(tv))
		for k, val := range tv {
			if _, volatile := mongoVolatileResponseKeys[k]; volatile {
				continue
			}
			out[k] = stripMongoVolatileKeys(val)
		}
		return out
	case []any:
		out := make([]any, len(tv))
		for i := range tv {
			out[i] = stripMongoVolatileKeys(tv[i])
		}
		return out
	default:
		return v
	}
}

func unwrapMongoSectionEnvelope(sec string) (string, []byte, bool) {
	s := strings.TrimSpace(sec)
	if len(s) >= 2 && s[0] == '{' && s[len(s)-1] == '}' {
		inner := strings.TrimSpace(s[1 : len(s)-1])
		for _, prefix := range []string{"SectionSingle msg:", `"SectionSingle msg":`} {
			if strings.HasPrefix(inner, prefix) {
				body := strings.TrimSpace(inner[len(prefix):])
				return "SectionSingle msg", []byte(body), true
			}
		}
	}
	return "", []byte(s), false
}

func mongoSectionEqualApartFromTimes(a string, tA time.Time, b string, tB time.Time) bool {
	if a == b {
		return true
	}
	pa, ba, okA := unwrapMongoSectionEnvelope(a)
	pb, bb, okB := unwrapMongoSectionEnvelope(b)
	if okA != okB || pa != pb {
		return false
	}
	if ja, okJA := decodeJSONNumberValue(ba); okJA {
		if jb, okJB := decodeJSONNumberValue(bb); okJB {
			return jsonValuesEqualApartFromTimes("", stripMongoVolatileKeys(ja), tA, stripMongoVolatileKeys(jb), tB)
		}
	}
	return AnswersEqualApartFromTimes(ba, tA, bb, tB)
}

func mongoOpMessageValue(m any) (models.MongoOpMessage, bool) {
	switch v := m.(type) {
	case *models.MongoOpMessage:
		if v == nil {
			return models.MongoOpMessage{}, false
		}
		return *v, true
	case models.MongoOpMessage:
		return v, true
	default:
		return models.MongoOpMessage{}, false
	}
}

func mongoOpReplyValue(m any) (models.MongoOpReply, bool) {
	switch v := m.(type) {
	case *models.MongoOpReply:
		if v == nil {
			return models.MongoOpReply{}, false
		}
		return *v, true
	case models.MongoOpReply:
		return v, true
	default:
		return models.MongoOpReply{}, false
	}
}

func mongoRespEqualApartFromTimes(a []models.MongoResponse, tA time.Time, b []models.MongoResponse, tB time.Time) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if ma, okA := mongoOpMessageValue(a[i].Message); okA {
			mb, okB := mongoOpMessageValue(b[i].Message)
			if !okB || ma.FlagBits != mb.FlagBits || len(ma.Sections) != len(mb.Sections) {
				return false
			}
			for j := range ma.Sections {
				if !mongoSectionEqualApartFromTimes(ma.Sections[j], tA, mb.Sections[j], tB) {
					return false
				}
			}
			continue
		}
		if ra, okA := mongoOpReplyValue(a[i].Message); okA {
			rb, okB := mongoOpReplyValue(b[i].Message)
			if !okB || ra.ResponseFlags != rb.ResponseFlags || ra.CursorID != rb.CursorID ||
				ra.StartingFrom != rb.StartingFrom || ra.NumberReturned != rb.NumberReturned ||
				len(ra.Documents) != len(rb.Documents) {
				return false
			}
			for j := range ra.Documents {
				if !mongoSectionEqualApartFromTimes(ra.Documents[j], tA, rb.Documents[j], tB) {
					return false
				}
			}
			continue
		}
		ba, errA := json.Marshal(a[i].Message)
		bb, errB := json.Marshal(b[i].Message)
		if errA != nil || errB != nil {
			return false
		}
		if ja, okJA := decodeJSONNumberValue(ba); okJA {
			if jb, okJB := decodeJSONNumberValue(bb); okJB {
				if !jsonValuesEqualApartFromTimes("", stripMongoVolatileKeys(ja), tA, stripMongoVolatileKeys(jb), tB) {
					return false
				}
				continue
			}
		}
		if !AnswersEqualApartFromTimes(ba, tA, bb, tB) {
			return false
		}
	}
	return true
}

func postgresV3EqualApartFromTimes(a *models.PostgresV3Spec, tA time.Time, b *models.PostgresV3Spec, tB time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.Type != b.Type {
		return false
	}
	if a.Query != nil || b.Query != nil {
		if a.Query == nil || b.Query == nil {
			return false
		}
		return postgresV3RespEqualApartFromTimes(a.Query.Response, tA, b.Query.Response, tB)
	}
	ba, errA := json.Marshal(a)
	bb, errB := json.Marshal(b)
	if errA != nil || errB != nil {
		return false
	}
	return AnswersEqualApartFromTimes(ba, tA, bb, tB)
}

func postgresV3RespEqualApartFromTimes(a *models.PostgresV3Response, tA time.Time, b *models.PostgresV3Response, tB time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.CommandComplete != b.CommandComplete {
		return false
	}
	if (a.Error == nil) != (b.Error == nil) {
		return false
	}
	if a.Error != nil {
		ea, errA := json.Marshal(a.Error)
		eb, errB := json.Marshal(b.Error)
		if errA != nil || errB != nil || !AnswersEqualApartFromTimes(ea, tA, eb, tB) {
			return false
		}
	}
	if (a.CopyOut == nil) != (b.CopyOut == nil) || (a.CopyIn == nil) != (b.CopyIn == nil) {
		return false
	}
	if a.CopyOut != nil {
		ca, errA := json.Marshal(a.CopyOut)
		cb, errB := json.Marshal(b.CopyOut)
		if errA != nil || errB != nil || !AnswersEqualApartFromTimes(ca, tA, cb, tB) {
			return false
		}
	}
	if len(a.RowDescription) != len(b.RowDescription) {
		return false
	}
	for i := range a.RowDescription {
		if a.RowDescription[i].Name != b.RowDescription[i].Name || a.RowDescription[i].TypeOID != b.RowDescription[i].TypeOID {
			return false
		}
	}
	if len(a.Rows) != len(b.Rows) {
		return false
	}
	for r := range a.Rows {
		if len(a.Rows[r]) != len(b.Rows[r]) {
			return false
		}
		for c := range a.Rows[r] {
			colName := ""
			if c < len(a.RowDescription) {
				colName = a.RowDescription[c].Name
			}
			if !typedValuesEqualApartFromTimes(colName, a.Rows[r][c].Value, tA, b.Rows[r][c].Value, tB) {
				return false
			}
		}
	}
	return true
}

// isOutsideReceiptResponseHeader is the closed shared list of transport/trace
// receipt response headers ignored when deciding whether multiple recorded
// HTTP/1.1, HTTP/2, or gRPC answers carry data (union of HTTP/1.1, HTTP/2, and
// gRPC receipt lists plus standard proxy/rate-limit timing receipt headers).
func isOutsideReceiptResponseHeader(lowerKey string) bool {
	switch lowerKey {
	case "content-length",
		"date",
		"request-id",
		"x-request-id",
		"x-correlation-id",
		"x-trace-id",
		"traceparent",
		"tracestate",
		"x-amzn-requestid",
		"x-amz-request-id",
		"x-amz-id-2",
		"x-b3-traceid",
		"x-b3-spanid",
		"x-cloud-trace-context",
		"age",
		"x-served-by",
		"grpc-server-stats-bin",
		"x-runtime",
		"server-timing",
		"x-envoy-upstream-service-time",
		"cf-ray",
		"x-ratelimit-remaining",
		"x-ratelimit-reset":
		return true
	}
	return false
}

func httpHeadersEqualApartFromTimes(a map[string]string, tA time.Time, b map[string]string, tB time.Time) bool {
	norm := func(m map[string]string) map[string]string {
		out := make(map[string]string, len(m))
		for k, v := range m {
			lk := strings.ToLower(strings.TrimSpace(k))
			if isOutsideReceiptResponseHeader(lk) {
				continue
			}
			out[lk] = strings.TrimSpace(v)
		}
		return out
	}
	na, nb := norm(a), norm(b)
	if len(na) != len(nb) {
		return false
	}
	for k, va := range na {
		vb, ok := nb[k]
		if !ok {
			return false
		}
		if !stringValuesEqualApartFromTimes(k, va, tA, vb, tB) {
			return false
		}
	}
	return true
}

func httpRespEqualApartFromTimes(a *models.HTTPResp, tA time.Time, b *models.HTTPResp, tB time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.StatusCode != b.StatusCode {
		return false
	}
	// Unread >1 MiB bodies cannot be proven equal apart from times.
	if a.BodySkipped || b.BodySkipped {
		return false
	}
	if !httpHeadersEqualApartFromTimes(a.Header, tA, b.Header, tB) {
		return false
	}
	bodyA := []byte(a.Body)
	if len(a.BodyRaw) > 0 {
		bodyA = a.BodyRaw
	}
	bodyB := []byte(b.Body)
	if len(b.BodyRaw) > 0 {
		bodyB = b.BodyRaw
	}
	return AnswersEqualApartFromTimes(bodyA, tA, bodyB, tB)
}

func http2RespEqualApartFromTimes(a *models.HTTP2Resp, tA time.Time, b *models.HTTP2Resp, tB time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.StatusCode != b.StatusCode {
		return false
	}
	if !httpHeadersEqualApartFromTimes(a.Headers, tA, b.Headers, tB) {
		return false
	}
	if !httpHeadersEqualApartFromTimes(a.Trailers, tA, b.Trailers, tB) {
		return false
	}
	return AnswersEqualApartFromTimes([]byte(a.Body), tA, []byte(b.Body), tB)
}

func grpcRespEqualApartFromTimes(a *models.GrpcResp, tA time.Time, b *models.GrpcResp, tB time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.NoMessages != b.NoMessages {
		return false
	}
	if !httpHeadersEqualApartFromTimes(a.Headers.PseudoHeaders, tA, b.Headers.PseudoHeaders, tB) {
		return false
	}
	if !httpHeadersEqualApartFromTimes(a.Headers.OrdinaryHeaders, tA, b.Headers.OrdinaryHeaders, tB) {
		return false
	}
	if a.Body.CompressionFlag != b.Body.CompressionFlag {
		return false
	}
	if !AnswersEqualApartFromTimes([]byte(a.Body.DecodedData), tA, []byte(b.Body.DecodedData), tB) {
		return false
	}
	if len(a.AdditionalMessages) != len(b.AdditionalMessages) {
		return false
	}
	for i := range a.AdditionalMessages {
		ma, mb := a.AdditionalMessages[i], b.AdditionalMessages[i]
		if ma.CompressionFlag != mb.CompressionFlag {
			return false
		}
		if !AnswersEqualApartFromTimes([]byte(ma.DecodedData), tA, []byte(mb.DecodedData), tB) {
			return false
		}
	}
	return true
}

func decodePayloadBytes(m models.OutputBinary) []byte {
	if strings.EqualFold(m.Type, "binary") {
		if dec, err := base64.StdEncoding.DecodeString(m.Data); err == nil {
			return dec
		}
	}
	return []byte(m.Data)
}

func genericRespEqualApartFromTimes(a []models.Payload, tA time.Time, b []models.Payload, tB time.Time) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if len(a[i].Message) != len(b[i].Message) {
			return false
		}
		for j := range a[i].Message {
			if !AnswersEqualApartFromTimes(decodePayloadBytes(a[i].Message[j]), tA, decodePayloadBytes(b[i].Message[j]), tB) {
				return false
			}
		}
	}
	return true
}

type remainingMockAnswer struct {
	MySQL      any `json:"mysql,omitempty"`
	PostgresV2 any `json:"pgv2,omitempty"`
	DNS        any `json:"dns,omitempty"`
}

func marshalRemainingMockAnswer(m *models.Mock) ([]byte, error) {
	w := remainingMockAnswer{}
	if len(m.Spec.MySQLResponses) > 0 {
		w.MySQL = m.Spec.MySQLResponses
	}
	if len(m.Spec.PostgresResponsesV2) > 0 {
		w.PostgresV2 = m.Spec.PostgresResponsesV2
	}
	if m.Spec.DNSResp != nil {
		w.DNS = m.Spec.DNSResp
	}
	return json.Marshal(w)
}
