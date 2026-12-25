package dynamicval

import (
	"sync"
	"time"
)

const (
	// ReasonMostlyDifferentText marks a fitting free-text comparison whose
	// multi-word text differed substantially without sharing a clock template.
	ReasonMostlyDifferentText = "mostly different text"

	// ReasonSameTemplateDifferentEmbeddedDates marks a fitting free-text
	// comparison that shares the same surrounding template and differs only
	// in embedded dates or timestamps.
	ReasonSameTemplateDifferentEmbeddedDates = "same template different embedded dates"

	// DefaultRepeatingTextSwitchThreshold is the default number of consecutive
	// non-equal-text serves before a repeating-text call switches from
	// TextOrderUniqueEqualFirst to TextOrderRecordedOrder.
	DefaultRepeatingTextSwitchThreshold = 1

	// ElapsedDistanceEqualThreshold is the time-since-test-start distance below
	// which two candidates are treated as equal in timing (1ms buckets preserve
	// strict weak ordering).
	ElapsedDistanceEqualThreshold = time.Millisecond
)

// TextOrderMode controls how repeating-text candidates are ranked for a
// (testKey, callShape) stream.
type TextOrderMode uint8

const (
	// TextOrderUniqueEqualFirst prefers a fitting recording whose text matches
	// literally and appears exactly once in the candidate pool, while prior
	// serves for this stream have not crossed SwitchThreshold consecutive
	// non-equal-text serves.
	TextOrderUniqueEqualFirst TextOrderMode = iota

	// TextOrderRecordedOrder prefers the next unused fitting recording in
	// recorded order once consecutive non-equal-text serves reach
	// SwitchThreshold, even if a later recording happens to contain the exact
	// same text literally.
	TextOrderRecordedOrder
)

// String returns the canonical lowercase label for a TextOrderMode.
func (m TextOrderMode) String() string {
	switch m {
	case TextOrderRecordedOrder:
		return "recorded_order"
	default:
		return "unique_equal_first"
	}
}

// RepeatingTextState tracks the repeating-text ordering state machine for one
// (testKey, callShape) stream. It is safe for concurrent use by multiple
// goroutines. The zero value is ready to use with SwitchThreshold defaulting
// to DefaultRepeatingTextSwitchThreshold (1).
type RepeatingTextState struct {
	// SwitchThreshold is the number of consecutive non-equal-text serves
	// required before switching from TextOrderUniqueEqualFirst to
	// TextOrderRecordedOrder. Values <= 0 default to 1.
	SwitchThreshold int

	mu                   sync.Mutex
	mode                 TextOrderMode
	consecutiveDifferent int
}

// NewRepeatingTextState creates a RepeatingTextState with the given threshold
// (values <= 0 default to DefaultRepeatingTextSwitchThreshold).
func NewRepeatingTextState(switchThreshold int) *RepeatingTextState {
	if switchThreshold <= 0 {
		switchThreshold = DefaultRepeatingTextSwitchThreshold
	}
	return &RepeatingTextState{SwitchThreshold: switchThreshold}
}

func (s *RepeatingTextState) effectiveThresholdLocked() int {
	if s.SwitchThreshold <= 0 {
		return DefaultRepeatingTextSwitchThreshold
	}
	return s.SwitchThreshold
}

// Mode returns the current TextOrderMode for this stream.
func (s *RepeatingTextState) Mode() TextOrderMode {
	if s == nil {
		return TextOrderUniqueEqualFirst
	}
	s.mu.Lock()
	mode := s.mode
	s.mu.Unlock()
	return mode
}

// ConsecutiveDifferentTextServes returns the current streak of consecutive
// non-equal-text serves observed since the last equal-text serve or Reset.
func (s *RepeatingTextState) ConsecutiveDifferentTextServes() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	n := s.consecutiveDifferent
	s.mu.Unlock()
	return n
}

// ObserveServe updates the state machine after serving one recording. Once the
// mode switches to TextOrderRecordedOrder, it stays in TextOrderRecordedOrder
// until Reset is called.
func (s *RepeatingTextState) ObserveServe(exactTextEqual bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.mode == TextOrderRecordedOrder {
		if exactTextEqual {
			s.consecutiveDifferent = 0
		} else {
			s.consecutiveDifferent++
		}
		return
	}

	if exactTextEqual {
		s.consecutiveDifferent = 0
		return
	}

	s.consecutiveDifferent++
	if s.consecutiveDifferent >= s.effectiveThresholdLocked() {
		s.mode = TextOrderRecordedOrder
	}
}

// Reset returns the state machine to TextOrderUniqueEqualFirst and clears the
// consecutive non-equal-text streak.
func (s *RepeatingTextState) Reset() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.mode = TextOrderUniqueEqualFirst
	s.consecutiveDifferent = 0
	s.mu.Unlock()
}

// RepeatingTextKey identifies one repeating-text state bucket for an open test
// and normalized call shape.
type RepeatingTextKey struct {
	TestKey   string
	CallShape string
}

// RepeatingTextTracker manages concurrency-safe RepeatingTextState instances
// keyed by (testKey, callShape).
type RepeatingTextTracker struct {
	// SwitchThreshold is applied to every newly created RepeatingTextState.
	// Values <= 0 default to DefaultRepeatingTextSwitchThreshold (1).
	SwitchThreshold int

	mu     sync.RWMutex
	states map[RepeatingTextKey]*RepeatingTextState
}

// NewRepeatingTextTracker creates a RepeatingTextTracker using switchThreshold
// for all per-(testKey, callShape) states.
func NewRepeatingTextTracker(switchThreshold int) *RepeatingTextTracker {
	if switchThreshold <= 0 {
		switchThreshold = DefaultRepeatingTextSwitchThreshold
	}
	return &RepeatingTextTracker{
		SwitchThreshold: switchThreshold,
		states:          make(map[RepeatingTextKey]*RepeatingTextState),
	}
}

// State returns the RepeatingTextState for (testKey, callShape), creating one
// on first access.
func (t *RepeatingTextTracker) State(testKey, callShape string) *RepeatingTextState {
	key := RepeatingTextKey{TestKey: testKey, CallShape: callShape}

	t.mu.RLock()
	st := t.states[key]
	t.mu.RUnlock()
	if st != nil {
		return st
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.states == nil {
		t.states = make(map[RepeatingTextKey]*RepeatingTextState)
	}
	if st = t.states[key]; st != nil {
		return st
	}
	st = NewRepeatingTextState(t.SwitchThreshold)
	t.states[key] = st
	return st
}

// Mode returns the current TextOrderMode for (testKey, callShape) without
// allocating state if none exists yet.
func (t *RepeatingTextTracker) Mode(testKey, callShape string) TextOrderMode {
	if t == nil {
		return TextOrderUniqueEqualFirst
	}
	key := RepeatingTextKey{TestKey: testKey, CallShape: callShape}
	t.mu.RLock()
	st := t.states[key]
	t.mu.RUnlock()
	if st == nil {
		return TextOrderUniqueEqualFirst
	}
	return st.Mode()
}

// ObserveServe records a served call outcome for (testKey, callShape).
func (t *RepeatingTextTracker) ObserveServe(testKey, callShape string, exactTextEqual bool) {
	if t == nil {
		return
	}
	t.State(testKey, callShape).ObserveServe(exactTextEqual)
}

// Reset resets the state for one (testKey, callShape) if present.
func (t *RepeatingTextTracker) Reset(testKey, callShape string) {
	if t == nil {
		return
	}
	key := RepeatingTextKey{TestKey: testKey, CallShape: callShape}
	t.mu.RLock()
	st := t.states[key]
	t.mu.RUnlock()
	if st != nil {
		st.Reset()
	}
}

// ResetTest removes all call-shape states associated with testKey.
func (t *RepeatingTextTracker) ResetTest(testKey string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	for k := range t.states {
		if k.TestKey == testKey {
			delete(t.states, k)
		}
	}
	t.mu.Unlock()
}

// ResetAll removes all tracked states.
func (t *RepeatingTextTracker) ResetAll() {
	if t == nil {
		return
	}
	t.mu.Lock()
	clear(t.states)
	t.mu.Unlock()
}

// CandidateRank is a lightweight value struct filled by any protocol parser
// from its field-by-field comparison against one candidate recording.
//
// One-door ranking rule:
//   - Noise marks ONLY remove refusal; in ranking, a marked field counts like
//     any other field.
//   - Eligibility & consumption: non-refused beats refused; unserved beats
//     already served.
//   - Tier 1 (fewest differing values, marked ones included): inbound known
//     exact dates, marked differing leaves, repeating-text / unclear leaves,
//     DifferingValues (excused/app-minted/missing-vs-present differences), and
//     wrong-clock timestamps.
//   - Tier 2 (owner): MappedToOpenTest, then OwnTest.
//   - Tier 3 (elapsed time, cross-test only): ElapsedDistance decides ONLY
//     which test a recording comes from (never which of several recordings of
//     the same test; within one test recorded order decides). Quantized in
//     1ms buckets (under 1ms = equal). Skipped when MappedToOpenTest || OwnTest.
//   - Tier 4 (fit tie-breakers & order): KnownPairMatches, equal/clock date
//     fit, EqualLeaves + MarkedEqualLeaves, then RecordedIndex.
//
// KindMeasured leaves (such as duration_ms) must be excluded from both
// UnclearLeaves and EqualLeaves so coinciding measured durations never reorder
// recordings.
type CandidateRank struct {
	// Refused marks a candidate rejected by the judge on an unmarked field.
	// A refused candidate never wins, even if MappedToOpenTest is true.
	Refused bool

	// Consumption state: unserved recordings always beat already-served ones.
	AlreadyServed bool

	// Tier 1: Fewest differing values (marked ones included).
	InboundKnownDateExact    int
	MarkedDifferentLeaves    int
	MostlyDifferentTextCount int
	UnclearLeaves            int
	MarkedUnclearLeaves      int
	// DifferingValues counts additional non-equal field values (excused marked
	// or app-minted values, or an ID present in one recording and missing in
	// another). New-every-run IDs/times that differ in every candidate add +1
	// to all equally without disturbing order.
	DifferingValues      int
	WrongClockTimestamps int

	// Tier 2: Owner affinity (recording owned by / mapped to the open test).
	MappedToOpenTest bool
	OwnTest          bool

	// Tier 3: Distance of time since the test's start (cross-test only).
	// Decides ONLY which test a recording comes from, never which of several
	// recordings of the same test (within one test recorded order decides).
	// Values under ElapsedDistanceEqualThreshold (1ms) are equal; larger values
	// are compared in 1ms buckets so CompareCandidateRank stays transitive.
	// Ignored when MappedToOpenTest || OwnTest; for foreign tests, callers
	// supply the recording's test-level distance so recordings from the same
	// foreign test always tie here and fall through to recorded order.
	ElapsedDistance time.Duration

	// Tier 4: Secondary fit tie-breakers (known-pair matches, equal/clock date
	// fit, equal non-date leaves). EqualDateMatches and MarkedEqualDateMatches
	// stand at the same tier as SameClockDateMatches so RecordedIndex breaks
	// ties cleanly when neither candidate matched an inbound known date.
	KnownPairMatches       int
	SameClockDateMatches   int
	MarkedSameClockDates   int
	SameClockTemplateDates int
	EqualDateMatches       int
	MarkedEqualDateMatches int
	EqualLeaves            int
	MarkedEqualLeaves      int

	// Repeating-text ordering metadata.
	TextMode            TextOrderMode
	ExactTextEqual      bool
	TextOccurrenceCount int

	// Final deterministic tie-breaker (position in recorded pool).
	RecordedIndex int
}

// LeafComparison describes one recorded/live leaf comparison as evaluated
// unmarked, together with whether the leaf carried a noise mark.
type LeafComparison struct {
	// Marked is true when the leaf carries a noise mark. A marked leaf never
	// sets CandidateRank.Refused.
	Marked bool

	// Equal is true when recorded and live values are literally equal.
	Equal bool

	// Verdict is the unmarked dynamicval verdict when Equal is false.
	Verdict Verdict

	// Kind is the matched dynamicval kind (such as KindTimestamp or KindMeasured).
	Kind Kind

	// Reason is an optional matcher reason such as ReasonMostlyDifferentText
	// or ReasonSameTemplateDifferentEmbeddedDates.
	Reason string

	// IsDateOrTime marks calendar date or timestamp leaves so equal dates stay
	// in Step 6 (EqualDateMatches) instead of Step 7 (EqualLeaves).
	IsDateOrTime bool

	// InboundKnownDate is true when an equal date/time leaf matches a date
	// known from the open test's inbound request.
	InboundKnownDate bool

	// KnownPairMatch is true when the leaf matched an inbound templatized pair
	// or known-value pair.
	KnownPairMatch bool

	// SameClockDistance is true when a differing date/time leaf or embedded
	// date template sits at the same clock distance.
	SameClockDistance bool

	// WrongClockTimestamp is true when a differing date/time leaf or embedded
	// date failed clock-distance validation.
	WrongClockTimestamp bool
}

// ObserveLeaf folds one leaf comparison into r in place with zero allocations.
func (r *CandidateRank) ObserveLeaf(obs LeafComparison) {
	// Measured durations (e.g. duration_ms) never affect unclear or equal
	// counts so coinciding measurements never reorder recordings.
	if obs.Kind == KindMeasured {
		return
	}

	if obs.KnownPairMatch {
		r.KnownPairMatches++
	}

	if obs.Equal {
		if obs.IsDateOrTime || obs.Kind == KindTimestamp {
			if obs.InboundKnownDate {
				r.InboundKnownDateExact++
			}
			if obs.Marked {
				r.MarkedEqualDateMatches++
			} else {
				r.EqualDateMatches++
			}
			return
		}
		if obs.Marked {
			r.MarkedEqualLeaves++
		} else {
			r.EqualLeaves++
		}
		return
	}

	switch obs.Reason {
	case ReasonSameTemplateDifferentEmbeddedDates:
		if obs.SameClockDistance {
			r.SameClockTemplateDates++
			return
		}
		if obs.WrongClockTimestamp {
			r.WrongClockTimestamps++
		}
		r.recordNonEqualVerdict(obs.Marked, obs.Verdict)
		return

	case ReasonMostlyDifferentText:
		r.MostlyDifferentTextCount++
		r.recordNonEqualVerdict(obs.Marked, obs.Verdict)
		return
	}

	if obs.SameClockDistance {
		if obs.Marked {
			r.MarkedSameClockDates++
		} else {
			r.SameClockDateMatches++
		}
		if obs.Verdict == VerdictDifferent && !obs.Marked {
			r.Refused = true
		}
		return
	}

	if obs.WrongClockTimestamp {
		r.WrongClockTimestamps++
	}
	r.recordNonEqualVerdict(obs.Marked, obs.Verdict)
}

func (r *CandidateRank) recordNonEqualVerdict(marked bool, verdict Verdict) {
	switch verdict {
	case VerdictDifferent:
		if marked {
			r.MarkedDifferentLeaves++
		} else {
			r.Refused = true
		}
	case VerdictUnclear:
		if marked {
			r.MarkedUnclearLeaves++
		} else {
			r.UnclearLeaves++
		}
	case VerdictAppMinted:
		r.DifferingValues++
	}
}

// PickResult reports the winning candidate chosen by PickBestCandidate.
type PickResult struct {
	// Index is the index of the winning candidate in the input slice, or -1 if
	// no non-refused candidate exists.
	Index int

	// Found is true when at least one non-refused candidate existed.
	Found bool

	// AmbiguousEqualVsClock is true when the winner and at least one other
	// unserved candidate tied on every ranking criterion before RecordedIndex
	// while competing between literal equal date and SameClockDistance.
	AmbiguousEqualVsClock bool
}

func compareIntAsc(a, b int) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

func compareIntDesc(a, b int) int {
	if a > b {
		return -1
	}
	if a < b {
		return 1
	}
	return 0
}

func compareInt64Asc(a, b int64) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

func elapsedDistanceBucket(d time.Duration) int64 {
	if d < ElapsedDistanceEqualThreshold {
		return 0
	}
	return int64(d / ElapsedDistanceEqualThreshold)
}

func compareCandidateRankBeforeOrderPtr(a, b *CandidateRank) int {
	// 0. Eligibility and consumption: non-refused beats refused; unserved beats
	//    already served.
	if a.Refused != b.Refused {
		if !a.Refused {
			return -1
		}
		return 1
	}
	if a.AlreadyServed != b.AlreadyServed {
		if !a.AlreadyServed {
			return -1
		}
		return 1
	}

	// 1. Fewest differing values, marked ones included:
	//    - Inbound-request known-date exact match wins over clock-shifted.
	//    - Non-refusing marked differences (fewer wins).
	//    - Unique exact text (when active), mostly-different text, unclear leaves.
	//    - DifferingValues (fewer wins: excused/app-minted/missing-vs-present).
	//    - Wrong-clock timestamps (fewer wins).
	if a.InboundKnownDateExact != b.InboundKnownDateExact {
		return compareIntDesc(a.InboundKnownDateExact, b.InboundKnownDateExact)
	}
	if a.MarkedDifferentLeaves != b.MarkedDifferentLeaves {
		return compareIntAsc(a.MarkedDifferentLeaves, b.MarkedDifferentLeaves)
	}
	aUnique := a.TextMode == TextOrderUniqueEqualFirst && a.ExactTextEqual && a.TextOccurrenceCount == 1
	bUnique := b.TextMode == TextOrderUniqueEqualFirst && b.ExactTextEqual && b.TextOccurrenceCount == 1
	if aUnique != bUnique {
		if aUnique {
			return -1
		}
		return 1
	}

	aUsesText := a.TextMode == TextOrderRecordedOrder || a.TextOccurrenceCount > 0
	bUsesText := b.TextMode == TextOrderRecordedOrder || b.TextOccurrenceCount > 0
	aMostly, bMostly := a.MostlyDifferentTextCount, b.MostlyDifferentTextCount
	aUnclear, bUnclear := a.UnclearLeaves+a.MarkedUnclearLeaves, b.UnclearLeaves+b.MarkedUnclearLeaves
	if aUsesText {
		// Repeating-text mode excuses ONLY the repeating-text unclear leaves,
		// keeping any other unclear leaves counted in candidate ranking.
		if aUnclear > aMostly {
			aUnclear -= aMostly
		} else {
			aUnclear = 0
		}
		aMostly = 0
	}
	if bUsesText {
		if bUnclear > bMostly {
			bUnclear -= bMostly
		} else {
			bUnclear = 0
		}
		bMostly = 0
	}
	if aMostly != bMostly {
		return compareIntAsc(aMostly, bMostly)
	}
	if aUnclear != bUnclear {
		return compareIntAsc(aUnclear, bUnclear)
	}
	if a.DifferingValues != b.DifferingValues {
		return compareIntAsc(a.DifferingValues, b.DifferingValues)
	}
	if a.WrongClockTimestamps != b.WrongClockTimestamps {
		return compareIntAsc(a.WrongClockTimestamps, b.WrongClockTimestamps)
	}

	// 2. Owner: recording mapped to / owned by this open test.
	if a.MappedToOpenTest != b.MappedToOpenTest {
		if a.MappedToOpenTest {
			return -1
		}
		return 1
	}
	if a.OwnTest != b.OwnTest {
		if a.OwnTest {
			return -1
		}
		return 1
	}

	// 3. Distance of time since the test's start (under 1ms = equal): decides
	//    ONLY which test a recording comes from, never which of several
	//    recordings of the same test (within one test recorded order decides).
	//    Rule 2 above guarantees both candidates agree on MappedToOpenTest and
	//    OwnTest, so skipping Tier 3 for own-test candidates preserves strict
	//    weak ordering with zero allocations.
	if !a.MappedToOpenTest && !a.OwnTest {
		aElapsed := elapsedDistanceBucket(a.ElapsedDistance)
		bElapsed := elapsedDistanceBucket(b.ElapsedDistance)
		if aElapsed != bElapsed {
			return compareInt64Asc(aElapsed, bElapsed)
		}
	}

	// 4. Secondary fit tie-breakers: known-pair matches, equal/clock date fit,
	//    and equal non-date leaves.
	if a.KnownPairMatches != b.KnownPairMatches {
		return compareIntDesc(a.KnownPairMatches, b.KnownPairMatches)
	}
	aDateFit := a.SameClockDateMatches + a.MarkedSameClockDates + a.SameClockTemplateDates + a.EqualDateMatches + a.MarkedEqualDateMatches
	bDateFit := b.SameClockDateMatches + b.MarkedSameClockDates + b.SameClockTemplateDates + b.EqualDateMatches + b.MarkedEqualDateMatches
	if aDateFit != bDateFit {
		return compareIntDesc(aDateFit, bDateFit)
	}
	aEq, bEq := a.EqualLeaves+a.MarkedEqualLeaves, b.EqualLeaves+b.MarkedEqualLeaves
	if aUsesText {
		aEq = 0
	}
	if bUsesText {
		bEq = 0
	}
	if aEq != bEq {
		return compareIntDesc(aEq, bEq)
	}
	return 0
}

// CompareCandidateRank compares two fitting candidate ranks and returns:
//   - -1 if a beats b,
//   - +1 if b beats a,
//   - 0 if a and b are tied.
//
// It allocates zero heap memory and defines a strict weak ordering.
func CompareCandidateRank(a, b CandidateRank) int {
	if c := compareCandidateRankBeforeOrderPtr(&a, &b); c != 0 {
		return c
	}
	// 8. Deterministic final tie-breaker: recorded order.
	return compareIntAsc(a.RecordedIndex, b.RecordedIndex)
}

func isEqualVsClockPairPtr(a, b *CandidateRank) bool {
	if a.Refused || b.Refused || a.AlreadyServed || b.AlreadyServed {
		return false
	}
	aEq := a.EqualDateMatches + a.MarkedEqualDateMatches
	bEq := b.EqualDateMatches + b.MarkedEqualDateMatches
	aClk := a.SameClockDateMatches + a.MarkedSameClockDates + a.SameClockTemplateDates
	bClk := b.SameClockDateMatches + b.MarkedSameClockDates + b.SameClockTemplateDates
	return aEq != bEq && aClk != bClk
}

// IsAmbiguousEqualVsClock reports whether two non-refused unserved candidates
// tie on every ranking criterion prior to RecordedIndex while one relies on a
// literal equal date and the other relies on SameClockDistance.
func IsAmbiguousEqualVsClock(a, b CandidateRank) bool {
	if !isEqualVsClockPairPtr(&a, &b) {
		return false
	}
	return compareCandidateRankBeforeOrderPtr(&a, &b) == 0
}

// PickBestCandidate selects the single best non-refused candidate from
// candidates using CompareCandidateRank, with zero heap allocations.
func PickBestCandidate(candidates []CandidateRank) PickResult {
	bestIdx := -1

	for i := range candidates {
		cand := &candidates[i]
		if cand.Refused {
			continue
		}
		if bestIdx < 0 {
			bestIdx = i
			continue
		}
		best := &candidates[bestIdx]
		c := compareCandidateRankBeforeOrderPtr(cand, best)
		if c == 0 {
			c = compareIntAsc(cand.RecordedIndex, best.RecordedIndex)
		}
		if c < 0 {
			bestIdx = i
		}
	}

	if bestIdx < 0 {
		return PickResult{Index: -1, Found: false}
	}

	ambiguous := false
	best := &candidates[bestIdx]
	bestDateFit := best.SameClockDateMatches + best.MarkedSameClockDates + best.SameClockTemplateDates + best.EqualDateMatches + best.MarkedEqualDateMatches
	if !best.AlreadyServed && bestDateFit > 0 {
		for i := range candidates {
			if i == bestIdx {
				continue
			}
			other := &candidates[i]
			if !isEqualVsClockPairPtr(best, other) {
				continue
			}
			if compareCandidateRankBeforeOrderPtr(best, other) == 0 {
				ambiguous = true
				break
			}
		}
	}

	return PickResult{
		Index:                 bestIdx,
		Found:                 true,
		AmbiguousEqualVsClock: ambiguous,
	}
}
