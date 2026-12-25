package dynamicval

import (
	"math/bits"
	"strings"
	"sync"
	"time"
)

const (
	// ReasonMostlyDifferentText marks a fitting free-text comparison whose
	// multi-word text differed substantially without sharing a clock template.
	// Note: when merged alongside dynamicval.go's const declarations,
	// dynamicval.go is the single const declaration for both reason strings.
	ReasonMostlyDifferentText = "mostly different text"

	// ReasonSameTemplateDifferentEmbeddedDates marks a fitting free-text
	// comparison that shares the same surrounding template and differs only
	// in embedded dates or timestamps. Matches dynamicval.go Step 1c exactly;
	// when merged alongside dynamicval.go's const declarations, dynamicval.go
	// is the single const declaration so there is zero spelling mismatch.
	ReasonSameTemplateDifferentEmbeddedDates = "same template with different embedded dates"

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
//   - Repeat handling (re-serving an identical repeat read vs. refusing a
//     repeated one-shot write) must be performed by the caller before calling
//     PickBestCandidate.
//   - Noise marks ONLY remove refusal; in ranking, a marked field counts like
//     any other field.
//   - Eligibility & consumption: non-refused beats refused; unserved beats
//     already served (always ahead of clock jitter and equal leaves).
//   - Tier 1 (fewest differing values, marked ones included): inbound known
//     exact dates, marked differing leaves, metadata diffs (Aerospike CAS
//     generation / ZooKeeper version/TTL), repeating-text / unclear leaves,
//     DifferingValues (excused/app-minted/missing-vs-present differences), and
//     wrong-clock timestamps.
//   - Tier 2 (owner): MappedToOpenTest, then OwnTest.
//   - Tier 3 (elapsed time): ElapsedDistance from test start, quantized in
//     1ms buckets (under 1ms = equal). Decides ONLY which test a recording
//     comes from (cross-test tie-break when !OwnTest && !MappedToOpenTest &&
//     OwnerTest != ""), never which of several recordings of the same test or
//     an unowned background stream; within one test or background stream,
//     recorded order decides.
//   - Tier 4 (fit tie-breakers & order): KnownPairMatches, equal/clock date
//     fit (equal dates stand level with moved dates), guarded exact literal
//     match (Literal when repeating-text order is inactive and all equal dates
//     are inbound-known), EqualLeaves + MarkedEqualLeaves, optional
//     pre-computed OrderedCommonWords, then RecordedIndex.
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

	// Literal marks an exact literal match (0 differing/unclear/metadata
	// fields). Evaluated in Tier 4 right after date fit, and only when
	// repeating-text order is inactive and every equal date is inbound-known
	// (EqualDateMatches+MarkedEqualDateMatches <= InboundKnownDateExact) so a
	// non-inbound equal date stays level with a same-clock moved date.
	Literal bool

	// Tier 1: Fewest differing values (marked ones included).
	InboundKnownDateExact int
	MarkedDifferentLeaves int
	// MetadataDiff counts non-equal protocol metadata values (e.g. Aerospike
	// CAS generation or ZooKeeper version/TTL) so exact-metadata candidates
	// beat differing-metadata candidates.
	MetadataDiff             int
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
	// OwnerTest optionally identifies which recorded test owns this candidate
	// so PickBestCandidate treats ElapsedDistance strictly as a per-test
	// selector (never reordering multiple recordings of the same test).
	OwnerTest string

	// Tier 3: Distance of the call's time since the test's start. Values under
	// ElapsedDistanceEqualThreshold (1ms) are equal; larger values are
	// compared in 1ms buckets. Used only to choose which test a recording
	// comes from (ignored when OwnTest, MappedToOpenTest, or OwnerTest == "",
	// and collapsed per OwnerTest in PickBestCandidate) so within one test or
	// background stream recorded order always decides while
	// CompareCandidateRank stays a strict weak ordering.
	ElapsedDistance time.Duration

	// Tier 4: Secondary fit tie-breakers (known-pair matches, equal/clock date
	// fit, guarded literal tie-break, equal non-date leaves, optional
	// pre-computed ordered common word count). EqualDateMatches and
	// MarkedEqualDateMatches stand at the same tier as SameClockDateMatches so
	// RecordedIndex breaks ties cleanly when neither candidate matched an
	// inbound known date.
	KnownPairMatches       int
	SameClockDateMatches   int
	MarkedSameClockDates   int
	SameClockTemplateDates int
	EqualDateMatches       int
	MarkedEqualDateMatches int
	EqualLeaves            int
	MarkedEqualLeaves      int
	// OrderedCommonWords is an optional pre-computed ordered common word count
	// supplied by the judge so unclear multi-word text ties prefer higher
	// ordered word overlap without running an extra pass inside the comparator.
	// Callers on repeating-text streams must leave OrderedCommonWords == 0 so
	// Call #1 (TextOccurrenceCount == 0) never reorders on incidental word
	// overlap.
	OrderedCommonWords int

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

	// OrderedCommonWords is an optional pre-computed ordered common word count
	// supplied by the judge for unclear multi-word text leaves.
	OrderedCommonWords int
}

// ObserveLeaf folds one leaf comparison into r in place with zero allocations.
func (r *CandidateRank) ObserveLeaf(obs LeafComparison) {
	// Measured durations (e.g. duration_ms) never affect unclear or equal
	// counts so coinciding measurements never reorder recordings.
	if obs.Kind == KindMeasured {
		return
	}

	if obs.OrderedCommonWords > 0 {
		r.OrderedCommonWords += obs.OrderedCommonWords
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

// effectiveElapsedBucket returns the Tier 3 elapsed-time bucket for r.
// Within the open test (OwnTest or MappedToOpenTest) or when no recorded test
// owns the candidate (OwnerTest == "", e.g. background polls with no open
// test), elapsed distance is always 0 so timing never reorders calls of the
// same test or unowned background streams. Because this is a pure function of
// r alone, CompareCandidateRank remains a strict weak order.
func effectiveElapsedBucket(r *CandidateRank) int64 {
	if r.OwnTest || r.MappedToOpenTest || r.OwnerTest == "" {
		return 0
	}
	return elapsedDistanceBucket(r.ElapsedDistance)
}

func compareCandidateRankTier012Ptr(a, b *CandidateRank) int {
	// 0. Eligibility and consumption: non-refused beats refused; unserved beats
	//    already served (always before clock distance, elapsed jitter, and
	//    equal-leaf tie-breaks).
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

	aUsesText := a.TextMode == TextOrderRecordedOrder || a.TextOccurrenceCount > 0
	bUsesText := b.TextMode == TextOrderRecordedOrder || b.TextOccurrenceCount > 0

	// 1. Fewest differing values, marked ones included:
	//    - Inbound-request known-date exact match wins over clock-shifted.
	//    - Non-refusing marked differences (fewer wins).
	//    - Protocol metadata differences such as Aerospike CAS generation or
	//      ZooKeeper version/TTL (fewer wins).
	//    - Unique exact text (when active), mostly-different text, unclear leaves.
	//    - DifferingValues (fewer wins: excused/app-minted/missing-vs-present).
	//    - Wrong-clock timestamps (fewer wins).
	if a.InboundKnownDateExact != b.InboundKnownDateExact {
		return compareIntDesc(a.InboundKnownDateExact, b.InboundKnownDateExact)
	}
	if a.MarkedDifferentLeaves != b.MarkedDifferentLeaves {
		return compareIntAsc(a.MarkedDifferentLeaves, b.MarkedDifferentLeaves)
	}
	if a.MetadataDiff != b.MetadataDiff {
		return compareIntAsc(a.MetadataDiff, b.MetadataDiff)
	}
	aUnique := a.TextMode == TextOrderUniqueEqualFirst && a.ExactTextEqual && a.TextOccurrenceCount == 1
	bUnique := b.TextMode == TextOrderUniqueEqualFirst && b.ExactTextEqual && b.TextOccurrenceCount == 1
	if aUnique != bUnique {
		if aUnique {
			return -1
		}
		return 1
	}

	aMostly, bMostly := a.MostlyDifferentTextCount, b.MostlyDifferentTextCount
	aUnclear, bUnclear := a.UnclearLeaves+a.MarkedUnclearLeaves, b.UnclearLeaves+b.MarkedUnclearLeaves
	if aUsesText {
		aMostly = 0
		aUnclear = 0
	}
	if bUsesText {
		bMostly = 0
		bUnclear = 0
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
	return 0
}

func compareCandidateRankTier4Ptr(a, b *CandidateRank) int {
	aUsesText := a.TextMode == TextOrderRecordedOrder || a.TextOccurrenceCount > 0
	bUsesText := b.TextMode == TextOrderRecordedOrder || b.TextOccurrenceCount > 0

	// 4. Secondary fit tie-breakers: known-pair matches, equal/clock date fit,
	//    equal non-date leaves, and optional pre-computed ordered common word
	//    count for unclear multi-word text ties.
	if a.KnownPairMatches != b.KnownPairMatches {
		return compareIntDesc(a.KnownPairMatches, b.KnownPairMatches)
	}
	aDateFit := a.SameClockDateMatches + a.MarkedSameClockDates + a.SameClockTemplateDates + a.EqualDateMatches + a.MarkedEqualDateMatches
	bDateFit := b.SameClockDateMatches + b.MarkedSameClockDates + b.SameClockTemplateDates + b.EqualDateMatches + b.MarkedEqualDateMatches
	if aDateFit != bDateFit {
		return compareIntDesc(aDateFit, bDateFit)
	}
	aLit := a.Literal && !aUsesText &&
		a.EqualDateMatches+a.MarkedEqualDateMatches <= a.InboundKnownDateExact
	bLit := b.Literal && !bUsesText &&
		b.EqualDateMatches+b.MarkedEqualDateMatches <= b.InboundKnownDateExact
	if aLit != bLit {
		if aLit {
			return -1
		}
		return 1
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
	aWords, bWords := a.OrderedCommonWords, b.OrderedCommonWords
	if aUsesText {
		aWords = 0
	}
	if bUsesText {
		bWords = 0
	}
	if aWords != bWords {
		return compareIntDesc(aWords, bWords)
	}
	return 0
}

func compareCandidateRankBeforeOrderPtr(a, b *CandidateRank) int {
	if c := compareCandidateRankTier012Ptr(a, b); c != 0 {
		return c
	}

	// 3. Distance of time since the test's start (under 1ms = equal), deciding
	//    only which test a recording comes from (0 for OwnTest/MappedToOpenTest).
	aElapsed := effectiveElapsedBucket(a)
	bElapsed := effectiveElapsedBucket(b)
	if aElapsed != bElapsed {
		return compareInt64Asc(aElapsed, bElapsed)
	}

	return compareCandidateRankTier4Ptr(a, b)
}

// CompareCandidateRank compares two fitting candidate ranks and returns:
//   - -1 if a beats b,
//   - +1 if b beats a,
//   - 0 if a and b are tied.
//
// It allocates zero heap memory and defines a strict weak ordering.
// Foreign-test pools with populated OwnerTest labels must use
// PickBestCandidate (not slices.SortFunc(..., CompareCandidateRank)), because
// PickBestCandidate collapses per-test elapsed buckets so multiple recordings
// of the same foreign test are never reordered by per-call timing.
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
// candidates using CompareCandidateRank, with zero heap allocations on the
// common path. When foreign-test candidates (!OwnTest && !MappedToOpenTest)
// carry OwnerTest labels, ElapsedDistance selects only which test wins
// (by each test's minimum elapsed bucket); within a winning test, recorded
// order and Tier 4 decide without per-call timing reordering.
//
// Callers must perform repeat handling (re-serving an identical repeat read
// vs. refusing a repeated one-shot write) before calling PickBestCandidate.
func PickBestCandidate(candidates []CandidateRank) PickResult {
	hasForeignOwner := false
	for i := range candidates {
		c := &candidates[i]
		if !c.Refused && !c.OwnTest && !c.MappedToOpenTest && c.OwnerTest != "" {
			hasForeignOwner = true
			break
		}
	}
	if hasForeignOwner {
		return pickBestCandidateWithOwnerTests(candidates)
	}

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

func pickBestCandidateWithOwnerTests(candidates []CandidateRank) PickResult {
	// Pass 1: find the winning Tier 0+1+2 equivalence class.
	refIdx := -1
	for i := range candidates {
		cand := &candidates[i]
		if cand.Refused {
			continue
		}
		if refIdx < 0 || compareCandidateRankTier012Ptr(cand, &candidates[refIdx]) < 0 {
			refIdx = i
		}
	}
	if refIdx < 0 {
		return PickResult{Index: -1, Found: false}
	}
	ref := &candidates[refIdx]

	// If the winning Tier 0+1+2 class is OwnTest or MappedToOpenTest, all
	// candidates in it share the open test (effectiveElapsedBucket == 0).
	if ref.OwnTest || ref.MappedToOpenTest {
		bestIdx := refIdx
		for i := range candidates {
			if i == bestIdx {
				continue
			}
			cand := &candidates[i]
			if cand.Refused || compareCandidateRankTier012Ptr(cand, ref) != 0 {
				continue
			}
			best := &candidates[bestIdx]
			c := compareCandidateRankTier4Ptr(cand, best)
			if c == 0 {
				c = compareIntAsc(cand.RecordedIndex, best.RecordedIndex)
			}
			if c < 0 {
				bestIdx = i
			}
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
				if other.Refused || compareCandidateRankTier012Ptr(other, ref) != 0 {
					continue
				}
				if isEqualVsClockPairPtr(best, other) && compareCandidateRankTier4Ptr(best, other) == 0 {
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

	// Pass 2: among foreign-test candidates in the winning Tier 0+1+2 class,
	// find the minimum elapsed-time bucket and the test(s) that achieve it.
	minBucket := int64(-1)
	winOwner := ""
	var winOwners map[string]struct{}
	anyEmptyAtMin := false

	for i := range candidates {
		cand := &candidates[i]
		if cand.Refused || compareCandidateRankTier012Ptr(cand, ref) != 0 {
			continue
		}
		b := effectiveElapsedBucket(cand)
		if minBucket < 0 || b < minBucket {
			minBucket = b
			winOwner = cand.OwnerTest
			winOwners = nil
			anyEmptyAtMin = cand.OwnerTest == ""
			continue
		}
		if b == minBucket {
			if cand.OwnerTest == "" {
				anyEmptyAtMin = true
			} else if winOwner == "" {
				winOwner = cand.OwnerTest
			} else if cand.OwnerTest != winOwner {
				if winOwners == nil {
					winOwners = map[string]struct{}{winOwner: {}}
				}
				winOwners[cand.OwnerTest] = struct{}{}
			}
		}
	}

	qualifies := func(c *CandidateRank) bool {
		if c.Refused || compareCandidateRankTier012Ptr(c, ref) != 0 {
			return false
		}
		if c.OwnerTest == "" {
			return anyEmptyAtMin && effectiveElapsedBucket(c) == minBucket
		}
		if winOwners != nil {
			_, ok := winOwners[c.OwnerTest]
			return ok
		}
		return c.OwnerTest == winOwner
	}

	// Pass 3: within the winning test(s), ignore per-call ElapsedDistance and
	// decide by Tier 4 and RecordedIndex (recorded order).
	bestIdx := -1
	for i := range candidates {
		cand := &candidates[i]
		if !qualifies(cand) {
			continue
		}
		if bestIdx < 0 {
			bestIdx = i
			continue
		}
		best := &candidates[bestIdx]
		c := compareCandidateRankTier4Ptr(cand, best)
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
			if !qualifies(other) {
				continue
			}
			if isEqualVsClockPairPtr(best, other) && compareCandidateRankTier4Ptr(best, other) == 0 {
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

// ---------------------------------------------------------------------------
// Call-kind scoping for noise marks (GraphQL operation / SQL shape / Redis op)
// ---------------------------------------------------------------------------

// FieldMaskKindKey builds a canonical call-kind key for scoping noise marks
// under the one-door rule. A field marked on any recording of a call kind
// removes refusal ONLY for recordings of that same call kind, never across
// unrelated operations sharing a transport endpoint (e.g. POST /graphql
// CreateOrder vs GetUser, SQL INSERT vs SELECT, or Redis SET vs GET).
func FieldMaskKindKey(protocol, endpoint, operation string) string {
	proto := strings.ToLower(strings.TrimSpace(protocol))
	ep := strings.TrimSpace(endpoint)
	op := strings.TrimSpace(operation)
	var b strings.Builder
	b.Grow(len(proto) + len(ep) + len(op) + 2)
	b.WriteString(proto)
	b.WriteByte(0x1f)
	b.WriteString(ep)
	b.WriteByte(0x1f)
	b.WriteString(op)
	return b.String()
}

// FieldMaskUnion tracks the union of noise-marked fields scoped strictly by
// FieldMaskKindKey. Safe for concurrent reads after population or via its
// internal RWMutex.
type FieldMaskUnion struct {
	mu     sync.RWMutex
	byKind map[string]map[string]struct{}
}

// NewFieldMaskUnion creates an empty FieldMaskUnion.
func NewFieldMaskUnion() *FieldMaskUnion {
	return &FieldMaskUnion{
		byKind: make(map[string]map[string]struct{}),
	}
}

func normalizeFieldMaskName(field string) string {
	return strings.ToLower(strings.TrimSpace(field))
}

// Add merges one or more noise-marked field names into kindKey.
func (u *FieldMaskUnion) Add(kindKey string, fields ...string) {
	if u == nil || kindKey == "" || len(fields) == 0 {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.byKind == nil {
		u.byKind = make(map[string]map[string]struct{})
	}
	set := u.byKind[kindKey]
	if set == nil {
		set = make(map[string]struct{}, len(fields))
		u.byKind[kindKey] = set
	}
	for _, f := range fields {
		nf := normalizeFieldMaskName(f)
		if nf != "" {
			set[nf] = struct{}{}
		}
	}
}

// IsMarked reports whether field carries a noise mark for kindKey.
func (u *FieldMaskUnion) IsMarked(kindKey, field string) bool {
	if u == nil || kindKey == "" {
		return false
	}
	nf := normalizeFieldMaskName(field)
	if nf == "" {
		return false
	}
	u.mu.RLock()
	set := u.byKind[kindKey]
	_, ok := set[nf]
	u.mu.RUnlock()
	return ok
}

// ---------------------------------------------------------------------------
// Fast exact bit-parallel ordered common word count (up to 1,024 words)
// ---------------------------------------------------------------------------

const (
	maxWordOverlapWords = 1024
	wordOverlapLanes    = maxWordOverlapWords / 64 // 16 uint64 lanes
	wordOverlapTabSize  = 2048
	wordOverlapTabMask  = wordOverlapTabSize - 1
)

type wordOverlapSlot struct {
	hash    uint64
	maskIdx uint16 // 1-based index into masks; 0 = empty slot
}

// WordOverlapIndex pre-indexes up to 1,024 ASCII/UTF-8 lowercase words of a
// live prompt so OrderedCommonWords can score thousands of candidates with
// zero heap allocations per candidate via exact bit-parallel LCS.
type WordOverlapIndex struct {
	numWords int
	numLanes int
	table    [wordOverlapTabSize]wordOverlapSlot
	masks    [][wordOverlapLanes]uint64
}

func isWordOverlapByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b >= 0x80
}

func lowerASCIIByte(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

// NewWordOverlapIndex builds a reusable bit-parallel LCS index for up to 1,024
// words of live.
func NewWordOverlapIndex(live string) *WordOverlapIndex {
	idx := &WordOverlapIndex{}
	n := len(live)
	wordPos := 0
	for i := 0; i < n && wordPos < maxWordOverlapWords; {
		for i < n && !isWordOverlapByte(live[i]) {
			i++
		}
		if i >= n {
			break
		}
		h := fnvOffset64
		for i < n && isWordOverlapByte(live[i]) {
			h ^= uint64(lowerASCIIByte(live[i]))
			h *= fnvPrime64
			i++
		}
		slot := int(h & wordOverlapTabMask)
		var mIdx uint16
		for {
			cur := idx.table[slot]
			if cur.maskIdx == 0 {
				mIdx = uint16(len(idx.masks) + 1)
				idx.masks = append(idx.masks, [wordOverlapLanes]uint64{})
				idx.table[slot] = wordOverlapSlot{hash: h, maskIdx: mIdx}
				break
			}
			if cur.hash == h {
				mIdx = cur.maskIdx
				break
			}
			slot = (slot + 1) & wordOverlapTabMask
		}
		idx.masks[mIdx-1][wordPos>>6] |= 1 << uint(wordPos&63)
		wordPos++
	}
	idx.numWords = wordPos
	idx.numLanes = (wordPos + 63) >> 6
	return idx
}

// OrderedCommonWords returns the exact longest common subsequence length (in
// words, up to 1,024 words per side) between rec and the indexed live text.
// Allocates zero heap memory.
func (idx *WordOverlapIndex) OrderedCommonWords(rec string) int {
	if idx == nil || idx.numLanes == 0 || rec == "" {
		return 0
	}
	var v [wordOverlapLanes]uint64
	numLanes := idx.numLanes
	n := len(rec)
	wordPos := 0

	for i := 0; i < n && wordPos < maxWordOverlapWords; {
		for i < n && !isWordOverlapByte(rec[i]) {
			i++
		}
		if i >= n {
			break
		}
		h := fnvOffset64
		for i < n && isWordOverlapByte(rec[i]) {
			h ^= uint64(lowerASCIIByte(rec[i]))
			h *= fnvPrime64
			i++
		}
		wordPos++

		// O(1) probe into live word table; skip immediately if absent.
		slot := int(h & wordOverlapTabMask)
		var mIdx uint16
		for {
			cur := idx.table[slot]
			if cur.maskIdx == 0 {
				break
			}
			if cur.hash == h {
				mIdx = cur.maskIdx
				break
			}
			slot = (slot + 1) & wordOverlapTabMask
		}
		if mIdx == 0 {
			continue
		}

		// Exact Allison-Dix / Crochemore bit-parallel LCS step across lanes.
		m := &idx.masks[mIdx-1]
		shiftCarry := uint64(1)
		var borrow uint64
		for lane := 0; lane < numLanes; lane++ {
			vl := v[lane]
			u := vl | m[lane]
			x := (vl << 1) | shiftCarry
			shiftCarry = vl >> 63
			var diff uint64
			diff, borrow = bits.Sub64(u, x, borrow)
			v[lane] = u &^ diff
		}
	}

	total := 0
	for lane := 0; lane < numLanes; lane++ {
		total += bits.OnesCount64(v[lane])
	}
	return total
}

// RankOrderedCommonWordCount returns the exact ordered common word count (LCS
// over up to 1,024 words per side) between rec and live for CandidateRank
// tie-breaking. For scoring many candidates against one live prompt, build a
// single WordOverlapIndex once.
func RankOrderedCommonWordCount(rec, live string) int {
	if rec == "" || live == "" {
		return 0
	}
	return NewWordOverlapIndex(live).OrderedCommonWords(rec)
}
