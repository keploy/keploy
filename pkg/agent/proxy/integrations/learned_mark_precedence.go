package integrations

import (
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

// LearnedMarkMatchKind classifies how a candidate recording matches a live call
// with respect to learned request noise marks.
type LearnedMarkMatchKind uint8

const (
	// LearnedMarkNoMatch means the candidate does not match the live call even
	// when its learned noise marks and masked-place allowances are applied, or
	// a learned mark on a repeating customer field was refused by Rule 5.
	LearnedMarkNoMatch LearnedMarkMatchKind = iota

	// LearnedMarkUnmarkedMatch means every readable non-masked place on the
	// candidate equals the live call without relying on any learned noise mark.
	// A learned mark on a masked or derived-fake place changes nothing.
	LearnedMarkUnmarkedMatch

	// LearnedMarkOnlyByMark means the candidate matches the live call only
	// because a learned noise mark excused at least one differing readable
	// non-masked place.
	LearnedMarkOnlyByMark
)

// LearnedMarkCandidate pairs an unused candidate recording with its
// LearnedMarkMatchKind for SelectByLearnedMarkPrecedence.
type LearnedMarkCandidate struct {
	Mock *models.Mock
	Kind LearnedMarkMatchKind
}

// SelectByLearnedMarkPrecedence implements the shared learned-mark precedence
// rule over unused candidates and full-set unmarked presence:
//
//  1. Every unused candidate that equals the call without relying on a learned
//     mark on a non-masked place (LearnedMarkUnmarkedMatch) wins first, in
//     caller order. Only when none exists may a mark-only candidate
//     (LearnedMarkOnlyByMark) be considered.
//  2. If ANY recording in the set (used up or unused, including the open
//     test's own recordings) equals the call without relying on a learned
//     mark on a non-masked place (anyUnmarkedInSet == true), then a mark-only
//     candidate is never selected (returns nil, false).
//  3. A learned mark on a place that is masked anyway changes nothing: both
//     marked and unmarked recordings of the same customer classify as
//     LearnedMarkUnmarkedMatch under ClassifyLearnedMarkMatch.
//  4. When a live call carries a fresh value (such as a new request ID) at a
//     marked place recorded nowhere in the set, anyUnmarkedInSet is false and
//     the mark-only candidate is selected in caller order.
func SelectByLearnedMarkPrecedence(
	unused []LearnedMarkCandidate,
	anyUnmarkedInSet bool,
) (*models.Mock, bool) {
	var firstMarkOnly *models.Mock
	for _, c := range unused {
		if c.Mock == nil {
			continue
		}
		switch c.Kind {
		case LearnedMarkUnmarkedMatch:
			return c.Mock, true
		case LearnedMarkOnlyByMark:
			if firstMarkOnly == nil {
				firstMarkOnly = c.Mock
			}
		}
	}
	if firstMarkOnly == nil || anyUnmarkedInSet {
		return nil, false
	}
	return firstMarkOnly, true
}

// IsLearnedMarkRule5Exempt reports whether a differing value pair at a
// learned-marked field is exempt from Rule 5 refusal:
//   - a masked place (isMaskedPlace or delivered/derived fake),
//   - an integer of up to 4 digits,
//   - a boolean/toggle flag value,
//   - a moved clock timestamp, date, or measured runtime value.
//
// Noise configured by the user in keploy.yml or the console is never governed
// by Rules 1 to 5 and is excluded by callers before consulting this helper.
func IsLearnedMarkRule5Exempt(
	field, recVal, liveVal string,
	fakes *mocknoise.DeliveredFakes,
	isMaskedPlace func(string) bool,
	recordedAt, now time.Time,
	mockReplay bool,
	clockPin *dynamicval.ClockZonePin,
) bool {
	if isMaskedPlace != nil && isMaskedPlace(field) {
		return true
	}
	if liveVal != "" && fakes != nil && fakes.HasAny() &&
		(fakes.ContainsLiveFake(liveVal) || fakes.IsDerivedFromLiveFake(liveVal)) {
		return true
	}
	if isUpTo4DigitNumber(liveVal) && (recVal == "" || isUpTo4DigitNumber(recVal)) {
		return true
	}
	if isLearnedMarkFlag(liveVal) && (recVal == "" || isLearnedMarkFlag(recVal)) {
		return true
	}
	if recVal != "" && liveVal != "" &&
		isMaskedClockOrMeasuredDiff(field, recVal, liveVal, recordedAt, now, mockReplay, clockPin) {
		return true
	}
	return false
}

const rawPrefixedIDFieldPrefix = "\x00raw:"

type openTestOwnValCount struct {
	h     maskedValueHash
	count int
}

type openTestOwnFieldSummary struct {
	valCounts []openTestOwnValCount
	hasRepeat bool
}

func hashMaskedStatValue(raw string) maskedValueHash {
	statVal := strings.TrimSpace(raw)
	if rest, hadID := dynamicval.StripStructuredIDs(raw); hadID && rest != "" {
		statVal = rest
	}
	return hashMaskedFieldValue(statVal)
}

func hashInSlice(h maskedValueHash, list []maskedValueHash) bool {
	for _, x := range list {
		if x == h {
			return true
		}
	}
	return false
}

func learnedFieldNameMatches(a, b string) bool {
	if a == b {
		return true
	}
	if a == "" || b == "" {
		return false
	}
	for _, alt := range normalizedLearnedFieldNames(b) {
		if a == alt {
			return true
		}
	}
	for _, alt := range normalizedLearnedFieldNames(a) {
		if alt == b {
			return true
		}
	}
	return false
}

// LearnedMarkRule5Lookup caches shape field statistics for one live call so
// multiple candidates and differing fields evaluate the unified two-step
// changed-value rule (in open tests and pauses) in O(1) per field without
// repeated set scans. Incomplete statistics never refuse.
type LearnedMarkRule5Lookup struct {
	db            MockMemDb
	kind          models.Kind
	extract       func(*models.Mock) []ClearIDEntry
	shapeKey      func(*models.Mock) string
	fakes         *mocknoise.DeliveredFakes
	isMaskedPlace func(string) bool
	now           time.Time
	mockReplay    bool
	clockPin      *dynamicval.ClockZonePin

	openTest         bool
	outsideTest      bool
	beforeFirstTest  bool
	bareReceiptWrite bool
	inboundUnread    bool
	step1OptsBuilt   bool
	step1BaseOpts    dynamicval.Options
	openOwnBuilt     bool
	openStart        time.Time
	openOwnShapes    map[string]map[string]openTestOwnFieldSummary
	openMockShapeKey map[*models.Mock]string

	useWholeSet  bool
	wholeBuilt   bool
	incomplete   bool
	wholeShapes  map[string]map[string]maskedFieldSummary
	wholeVisited map[maskedValueHash]struct{}

	inMemBuilt       bool
	inMemMocks       []*models.Mock
	inMemShapes      map[string]map[string]maskedFieldSummary
	rpmByMock        map[*models.Mock]*mocknoise.RequestPlaceMatcher
	piiOnlyRPMByMock map[*models.Mock]*mocknoise.RequestPlaceMatcher
	entriesByMock    map[*models.Mock][]ClearIDEntry
	liveFieldHashes  map[string][]maskedValueHash
}

// SetShapeKey installs an optional per-parser shape key function overriding
// the default maskedFallbackShapeKeyOf (e.g. ZooKeeper normalizing dynamic
// znode paths). Call before evaluating candidates; resets cached summaries on
// this lookup instance.
func (l *LearnedMarkRule5Lookup) SetShapeKey(fn func(*models.Mock) string) {
	if l == nil {
		return
	}
	l.shapeKey = fn
	l.wholeBuilt = false
	l.wholeShapes = nil
	l.wholeVisited = nil
	l.openOwnBuilt = false
	l.openOwnShapes = nil
	l.openMockShapeKey = nil
	l.inMemBuilt = false
	l.inMemShapes = nil
}

// SetBareReceiptWrite marks whether candidates judged by this lookup are
// bare-receipt writes in a parser using dynamicval's shared repeat-value rule.
func (l *LearnedMarkRule5Lookup) SetBareReceiptWrite(v bool) {
	if l == nil {
		return
	}
	l.bareReceiptWrite = v
}

func (l *LearnedMarkRule5Lookup) isRepeatValueAppMadePerStart(candidate *models.Mock, field, liveVal string) bool {
	if l == nil || !l.bareReceiptWrite || candidate == nil || field == "" || liveVal == "" {
		return false
	}
	if !dynamicval.IsAppMadePerStartValue(field, liveVal) {
		return false
	}
	fm, _, _, mismatch := l.lookupShapeFieldMap(candidate)
	if mismatch || fm == nil {
		return false
	}
	sum, ok := lookupFieldSummaryNormalized(fm, field)
	return ok && !sum.incomplete && sum.appMadePerStart
}

func (l *LearnedMarkRule5Lookup) shapeKeyForMock(m *models.Mock, entries []ClearIDEntry) (string, bool) {
	if m == nil {
		return "", false
	}
	if l != nil && l.shapeKey != nil {
		sk := l.shapeKey(m)
		return sk, sk != ""
	}
	return maskedFallbackShapeKeyOf(m, entries)
}

func (l *LearnedMarkRule5Lookup) shapeKeyPC() uintptr {
	if l == nil || l.shapeKey == nil {
		return 0
	}
	return reflect.ValueOf(l.shapeKey).Pointer()
}

func (l *LearnedMarkRule5Lookup) extractCached(m *models.Mock) []ClearIDEntry {
	if l == nil || l.extract == nil || m == nil {
		return nil
	}
	if l.entriesByMock != nil {
		if ents, ok := l.entriesByMock[m]; ok {
			return ents
		}
	}
	ents := l.extract(m)
	if l.entriesByMock == nil {
		l.entriesByMock = make(map[*models.Mock][]ClearIDEntry, 8)
	}
	l.entriesByMock[m] = ents
	return ents
}

// SetLiveEntries records the live call's extracted entries per field so Step 2
// (open test and pause) leaves out recorded values that the live call still
// carries in the SAME field before counting (a) distinct values, (b) repeats,
// and (c) earlier-test presence.
func (l *LearnedMarkRule5Lookup) SetLiveEntries(entries []ClearIDEntry) {
	if l == nil {
		return
	}
	l.liveFieldHashes = nil
	if len(entries) == 0 {
		return
	}
	m := make(map[string][]maskedValueHash, len(entries))
	for _, e := range entries {
		if e.Field == "" || e.Value == "" {
			continue
		}
		h := hashMaskedStatValue(e.Value)
		if !hashInSlice(h, m[e.Field]) {
			m[e.Field] = append(m[e.Field], h)
		}
		if rest, hadID, hadNonPod := dynamicval.StripStructuredIDsClassified(e.Value); hadID && rest != "" && hadNonPod {
			rawKey := rawPrefixedIDFieldPrefix + e.Field
			rh := hashMaskedFieldValue(strings.TrimSpace(e.Value))
			if !hashInSlice(rh, m[rawKey]) {
				m[rawKey] = append(m[rawKey], rh)
			}
		}
	}
	if len(m) > 0 {
		l.liveFieldHashes = m
	}
}

func (l *LearnedMarkRule5Lookup) liveHashesForField(field string) []maskedValueHash {
	if l == nil || len(l.liveFieldHashes) == 0 || field == "" {
		return nil
	}
	if hs := l.liveFieldHashes[field]; len(hs) > 0 {
		return hs
	}
	for _, c := range normalizedLearnedFieldNames(field) {
		if hs := l.liveFieldHashes[c]; len(hs) > 0 {
			return hs
		}
	}
	return nil
}

// step2SkipHashes returns the values in field that appear in BOTH the live call
// and candidate (live intersect cand), ONLY when candidate also carries at
// least one value in field that the live call does not have (cand \ live != 0).
// Otherwise returns nil so Step 2 leaves out nothing.
func (l *LearnedMarkRule5Lookup) step2SkipHashes(candidate *models.Mock, field string, candEntries []ClearIDEntry) []maskedValueHash {
	liveHashes := l.liveHashesForField(field)
	if len(liveHashes) == 0 || candidate == nil || len(candEntries) == 0 {
		return nil
	}
	isRaw := strings.HasPrefix(field, rawPrefixedIDFieldPrefix)
	matchField := field
	if isRaw {
		matchField = strings.TrimPrefix(field, rawPrefixedIDFieldPrefix)
	}
	var shared []maskedValueHash
	hasCandOnly := false
	for _, ce := range candEntries {
		if ce.Field == "" || ce.Value == "" || !learnedFieldNameMatches(ce.Field, matchField) {
			continue
		}
		var h maskedValueHash
		if isRaw {
			h = hashMaskedFieldValue(strings.TrimSpace(ce.Value))
		} else {
			h = hashMaskedStatValue(ce.Value)
		}
		if hashInSlice(h, liveHashes) {
			if !hashInSlice(h, shared) {
				shared = append(shared, h)
			}
		} else {
			hasCandOnly = true
		}
	}
	if !hasCandOnly || len(shared) == 0 {
		return nil
	}
	return shared
}

func safeCurrentTestWindowStart(db MockMemDb) (start time.Time) {
	wa, ok := db.(interface{ CurrentTestWindow() (time.Time, time.Time) })
	if !ok || wa == nil {
		return time.Time{}
	}
	defer func() {
		if recover() != nil {
			start = time.Time{}
		}
	}()
	start, _ = wa.CurrentTestWindow()
	return start
}

// safeBeforeFirstTest reports whether db explicitly indicates that replay is
// still at app start (before the first test window has fired). Returns false
// when db does not track first-test firing (e.g. minimal pause test doubles).
func safeBeforeFirstTest(db MockMemDb) bool {
	if db == nil {
		return false
	}
	if ws, ok := db.(interface{ WindowSnapshot() models.WindowSnapshot }); ok && ws != nil {
		if snap, called := func() (s models.WindowSnapshot, ok bool) {
			defer func() {
				if recover() != nil {
					ok = false
				}
			}()
			return ws.WindowSnapshot(), true
		}(); called {
			return !snap.Active && !snap.FirstTestFired
		}
	}
	if wa, ok := db.(interface{ HasFirstTestFired() bool }); ok && wa != nil {
		if fired, called := func() (f bool, ok bool) {
			defer func() {
				if recover() != nil {
					ok = false
				}
			}()
			return wa.HasFirstTestFired(), true
		}(); called {
			return !fired
		}
	}
	return false
}

func safeRecordedWindows(db MockMemDb) (sched *models.WindowSchedule) {
	if db == nil {
		return nil
	}
	if r, ok := db.(RecordedWindowScheduleReader); ok && r != nil {
		defer func() {
			if recover() != nil {
				sched = nil
			}
		}()
		if s := r.RecordedWindowSchedule(); s != nil {
			return s
		}
	}
	if r, ok := db.(RecordedWindowsReader); ok && r != nil {
		defer func() {
			if recover() != nil {
				sched = nil
			}
		}()
		return r.RecordedWindows()
	}
	return nil
}

func safeGetPerTestMocksInWindow(db MockMemDb) (mocks []*models.Mock) {
	if db == nil {
		return nil
	}
	defer func() {
		if recover() != nil {
			mocks = nil
		}
	}()
	ms, err := db.GetPerTestMocksInWindow()
	if err != nil {
		return nil
	}
	return ms
}

// pauseOrTestBucketForMock assigns a non-zero bucket ID identifying which
// recorded test or pause m belongs to so pause Step 2 counts each field value
// once per pause/test:
//   - With WindowSchedule and usable timestamp:
//     app start (before test 0) -> 1, test i -> 2*i+2, pause after test i -> 2*i+3.
//   - Without WindowSchedule: distinct non-zero hash per ownerTest, or -1 for
//     unowned pause/startup recordings.
func pauseOrTestBucketForMock(sched *models.WindowSchedule, db MockMemDb, m *models.Mock, ownerTest string) int64 {
	if m == nil {
		return 0
	}
	if sched != nil && sched.Len() > 0 {
		ts := mockRecordedTime(m)
		if ts.IsZero() {
			return 0
		}
		ri := sched.ReleaseIndex(ts)
		if ri < 0 {
			return 1 // app start bucket
		}
		if w := sched.Window(ri); !w.End.IsZero() && !ts.After(w.End) {
			return int64(2*ri + 2) // test ri bucket
		}
		return int64(2*ri + 3) // pause after test ri
	}
	if ownerTest != "" {
		h := hashMaskedFieldValue(ownerTest)
		v := int64(h.hi & 0x7fffffffffffffff)
		if v == 0 {
			v = 1
		}
		return -v
	}
	if db != nil {
		if wo, ok := db.(WindowOwnership); ok && wo != nil {
			if ow, owned := wo.EdgeOwnerWindow(m); owned && ow.TestCase != "" {
				h := hashMaskedFieldValue(ow.TestCase)
				v := int64(h.hi & 0x7fffffffffffffff)
				if v == 0 {
					v = 1
				}
				return -v
			}
		}
		// Unowned pause recording when no schedule is present.
		return -1
	}
	return 0
}

// NewLearnedMarkRule5Lookup constructs a lookup for kind over db (using the
// per-(store, setGen, kind) cached whole-shape summary when db supports
// RecordedSetRanger, or shapeMocks for in-memory stores).
func NewLearnedMarkRule5Lookup(
	db MockMemDb,
	kind models.Kind,
	shapeMocks []*models.Mock,
	extract func(*models.Mock) []ClearIDEntry,
	fakes *mocknoise.DeliveredFakes,
	isMaskedPlace func(string) bool,
) *LearnedMarkRule5Lookup {
	outside := db != nil && IsOutsideTest(db)
	l := &LearnedMarkRule5Lookup{
		db:              db,
		kind:            kind,
		extract:         extract,
		fakes:           fakes,
		isMaskedPlace:   isMaskedPlace,
		now:             AppClockNow(db, time.Now()),
		mockReplay:      MockReplaySession(db),
		clockPin:        dynamicValClockZonePin(db).Clone(),
		openTest:        db != nil && !outside,
		outsideTest:     outside,
		beforeFirstTest: outside && safeBeforeFirstTest(db),
	}
	if extract == nil {
		l.incomplete = true
		return l
	}
	l.inMemMocks = shapeMocks
	if hasKindRecordedSetRanger(db) {
		l.useWholeSet = true
	}
	return l
}

func (l *LearnedMarkRule5Lookup) ensureWholeShapes() {
	if l == nil || !l.useWholeSet || l.wholeBuilt || l.incomplete {
		return
	}
	l.wholeBuilt = true
	shapes, visitedNames, noSource, incomplete := getOrBuildWholeShapeRepeatSummariesWithShapeKeyStatus(l.db, l.kind, l.extract, l.shapeKey)
	if noSource {
		// An empty ranger without a backing source (e.g. a RAM-only
		// MockManager with SetRecordedOfKind/SetRecordedAll unset) falls back
		// to the caller's in-memory shapeMocks rather than marking statistics
		// incomplete.
		l.useWholeSet = false
		return
	}
	if incomplete || shapes == nil {
		l.incomplete = true
		return
	}
	l.wholeShapes = shapes
	l.wholeVisited = visitedNames
}

// RefusesField reports whether a differing value recVal -> liveVal at field on
// candidate must be refused.
//
// With a test open or in a pause between tests:
//   - App start (before the first test) never refuses by itself.
//   - Masked places, delivered/derived live fakes, equal Rule 6 rests, and
//     dates/times/epoch/measured/flag exemptions (including on Rule 6 rests)
//     are never refused.
//   - Step 1 (origin via DynamicValOptions: IsKnownValueAt / IsKnownValue /
//     IsInboundFieldValue / IsInboundPair / IsInboundPairMatch /
//     IsDeliveredFake / IsCredentialRotation): if candidate's recorded value
//     (or its Rule 6 rest) came into its test or pause from outside (inbound
//     request or earlier answer not preceded by an outgoing request; <=4-digit
//     numbers only when the same field name came in), serve if liveVal is its
//     live counterpart or rotated credential from the same endpoint, and refuse
//     otherwise (runs before request-ID and <=4-digit exemptions).
//   - After Step 1 (origin NO): <=4-digit numbers and bare request-ID forms
//     (UUID, ULID, long hex) are never refused.
//   - Step 2 (app-made):
//     Before counting, leave out only the values that stand in BOTH the live
//     call and the candidate being judged in the SAME field (when live entries
//     are provided via SetLiveEntries), and ONLY when the candidate also holds
//     a value in that field that the live call does not have.
//     In an open test, refuse ONLY when complete statistics prove ALL THREE
//     on the remaining values for this field in this shape: (a) this test's
//     own recordings (used + unused, byte-identical requests once) hold 2+
//     distinct values; (b) one of them repeats inside this test; (c) one of
//     its own values also stands in an earlier test or pause recorded before
//     this test started.
//     In a pause between tests, count each value ONCE per pause/test and
//     refuse ONLY when complete statistics show 2+ distinct remaining values
//     in the set AND at least one remaining value appears in 2+ different
//     pauses/tests.
//
// Incomplete data never refuses.
func (l *LearnedMarkRule5Lookup) RefusesField(candidate *models.Mock, field, recVal, liveVal string) bool {
	refused, _ := l.refusesFieldDetailed(candidate, field, recVal, liveVal)
	return refused
}

func (l *LearnedMarkRule5Lookup) refusesFieldDetailed(candidate *models.Mock, field, recVal, liveVal string) (refused bool, step1Matched bool) {
	if l == nil || candidate == nil || field == "" || recVal == liveVal {
		return false, false
	}
	// App start never refuses by itself.
	if l.beforeFirstTest {
		return false, false
	}
	recordedAt := mockRecordedTime(candidate)
	if l.isMaskedPlace != nil && l.isMaskedPlace(field) {
		return false, false
	}
	if l.fakes != nil && l.fakes.HasIncomplete() {
		return false, false
	}
	if liveVal != "" && l.fakes != nil && l.fakes.HasAny() &&
		(l.fakes.ContainsLiveFake(liveVal) || l.fakes.IsDerivedFromLiveFake(liveVal)) {
		return false, false
	}

	// When Step 1 has no usable origin index (no inbound/answer index or unread
	// inbound), RefusesField can only refuse via Step 2. Check the O(1) Step 2
	// summary before running expensive dynamicval clock/rest classifiers ONLY
	// when doing so does not trigger a cold whole-set disk scan (open-test own
	// recordings check openOwnShapes first; pauses check early only once
	// wholeShapes is already built in RAM) so date/flag/epoch diffs in pauses
	// exit via isExemptBeforeStep1 with 0 disk loads.
	var step2Checked, step2Refuses bool
	if l.openTest || l.outsideTest {
		opts := l.ensureBaseDVOpts(recordedAt)
		hasOrigin := !l.inboundUnread && (opts.IsKnownValue != nil || opts.IsInboundFieldValue != nil)
		canPreCheckStep2 := (l.openTest && !l.isPauseCandidateDuringOpenTest(candidate)) ||
			!l.useWholeSet || l.wholeBuilt
		if !hasOrigin && canPreCheckStep2 {
			if l.incomplete {
				return false, false
			}
			step2Checked = true
			if l.openTest {
				step2Refuses = l.evalStep2OpenTest(candidate, field)
			} else {
				step2Refuses = l.evalStep2Pause(candidate, field)
			}
			if step2Refuses && l.isRepeatValueAppMadePerStart(candidate, field, liveVal) {
				step2Refuses = false
			}
			if !step2Refuses && !l.hasRawPrefixedSummary(candidate, field) {
				return false, false
			}
		}
	}

	appliesRule6, restEqual := learnedMarkRestCompare([]string{liveVal}, []string{recVal})
	if appliesRule6 && restEqual {
		// Same-prefix Kubernetes Deployment pod suffixes (-HASH-SUFFIX) stay
		// allowed. Prefixed non-pod structured IDs (e.g. cust-<uuid>) still
		// run the existing Step 1 origin check and Step 2 (a)-(c) / pause
		// check on the raw value so repeating prefixed customer UUIDs
		// (A, A, B -> C) refuse while fresh per-call prefixed UUIDs
		// (req-<uuid1..3>) and single-test session/job IDs remain allowed.
		_, _, recNonPod := dynamicval.StripStructuredIDsClassified(recVal)
		_, _, liveNonPod := dynamicval.StripStructuredIDsClassified(liveVal)
		if !recNonPod && !liveNonPod {
			return false, false
		}
		if l.openTest || l.outsideTest {
			if !step2Checked {
				if step1Refuses, step1Decided := l.evalStep1Origin(field, recVal, liveVal, false, "", "", recordedAt); step1Decided {
					return step1Refuses, !step1Refuses
				}
			}
			if l.incomplete {
				return false, false
			}
			rawField := rawPrefixedIDFieldPrefix + field
			if l.openTest {
				return l.evalStep2OpenTest(candidate, rawField), false
			}
			return l.evalStep2Pause(candidate, rawField), false
		}
		return false, false
	}

	// Exemptions that always apply before Step 1: flags, dates, times, epoch
	// s/ms, measured values (both on whole values and on Rule 6 rests).
	if isExemptBeforeStep1(field, recVal, liveVal, recordedAt, l.now, l.mockReplay, l.clockPin) {
		return false, false
	}
	var recRest, liveRest string
	if appliesRule6 {
		recRest = stripRule6Rest(recVal)
		liveRest = stripRule6Rest(liveVal)
		if isExemptBeforeStep1(field, recRest, liveRest, recordedAt, l.now, l.mockReplay, l.clockPin) {
			return false, false
		}
	}

	if l.openTest || l.outsideTest {
		if !step2Checked {
			if step1Refuses, step1Decided := l.evalStep1Origin(field, recVal, liveVal, appliesRule6, recRest, liveRest, recordedAt); step1Decided {
				return step1Refuses, !step1Refuses
			}
		}
		if isUpTo4DigitNumber(liveVal) && (recVal == "" || isUpTo4DigitNumber(recVal)) {
			return false, false
		}
		if appliesRule6 && isUpTo4DigitNumber(liveRest) && (recRest == "" || isUpTo4DigitNumber(recRest)) {
			return false, false
		}
		// Bare request-ID exemption (UUID, ULID, long hex) applies ONLY to own
		// recordings with a test open; in a pause -- or when judging a pause
		// candidate while a test is open -- evalStep2Pause decides (unique UUIDs
		// never repeat across 2 pauses, while repeating customer UUIDs refuse).
		if l.openTest && !l.isPauseCandidateDuringOpenTest(candidate) && !appliesRule6 && dynamicval.IsBareStructuredID(recVal) && dynamicval.IsBareStructuredID(liveVal) {
			return false, false
		}
		if l.isRepeatValueAppMadePerStart(candidate, field, liveVal) {
			return false, false
		}
		return l.evalStep2WithRawFallback(candidate, field, recVal, step2Checked, step2Refuses), false
	}

	// Legacy nil-db path (standalone unit tests with no store).
	if isUpTo4DigitNumber(liveVal) && (recVal == "" || isUpTo4DigitNumber(recVal)) {
		return false, false
	}
	if appliesRule6 && isUpTo4DigitNumber(liveRest) && (recRest == "" || isUpTo4DigitNumber(recRest)) {
		return false, false
	}
	if l.incomplete {
		return false, false
	}
	fm, _, _, mismatch := l.lookupShapeFieldMap(candidate)
	if mismatch || fm == nil {
		return false, false
	}
	sum, ok := lookupFieldSummaryNormalized(fm, field)
	if !ok || sum.incomplete {
		return false, false
	}
	if appliesRule6 && sum.hasRecordedPiece {
		if sum.multiDistinct {
			return true, false
		}
	} else if sum.shouldRefuse() {
		return true, false
	}
	if rawSum, rawOK := lookupFieldSummaryNormalized(fm, rawPrefixedIDFieldPrefix+field); rawOK && !rawSum.incomplete {
		_, recHadID, recNonPod := dynamicval.StripStructuredIDsClassified(recVal)
		if !recHadID || recNonPod {
			return rawSum.shouldRefuse(), false
		}
	}
	return false, false
}

// evalStep2WithRawFallback runs Step 2 on the stripped field summary and, when
// that does not refuse because all recorded values collapsed to one prefix
// (e.g. repeating cust-<uuidA> / cust-<uuidB> collapsing to "cust"), falls back
// to the companion rawPrefixedIDFieldPrefix summary so a live stranger with a
// different prefix ("vip-<uuidC>") or no UUID ("cust-99999") cannot bypass
// Step 2 while same-prefix K8s Deployment pods remain allowed.
func (l *LearnedMarkRule5Lookup) evalStep2WithRawFallback(candidate *models.Mock, field, recVal string, prechecked, preRefuses bool) bool {
	if prechecked && preRefuses {
		return true
	}
	if l.incomplete {
		return false
	}
	refuses := preRefuses
	if !prechecked {
		if l.openTest {
			refuses = l.evalStep2OpenTest(candidate, field)
		} else {
			refuses = l.evalStep2Pause(candidate, field)
		}
	}
	if refuses {
		return true
	}
	if !l.hasRawPrefixedSummary(candidate, field) {
		return false
	}
	_, recHadID, recNonPod := dynamicval.StripStructuredIDsClassified(recVal)
	if recHadID && !recNonPod {
		return false
	}
	rawField := rawPrefixedIDFieldPrefix + field
	if l.openTest {
		return l.evalStep2OpenTest(candidate, rawField)
	}
	return l.evalStep2Pause(candidate, rawField)
}

func (l *LearnedMarkRule5Lookup) lookupShapeFieldMap(candidate *models.Mock) (fm map[string]maskedFieldSummary, sk string, entries []ClearIDEntry, mismatch bool) {
	if l == nil || l.extract == nil || candidate == nil {
		return nil, "", nil, false
	}
	if l.openMockShapeKey != nil {
		if cachedSK, ok := l.openMockShapeKey[candidate]; ok && cachedSK != "" {
			sk = cachedSK
		}
	}
	if sk == "" {
		entries = l.extractCached(candidate)
		var known bool
		sk, known = l.shapeKeyForMock(candidate, entries)
		if !known {
			return nil, "", entries, false
		}
	}
	if l.useWholeSet {
		l.ensureWholeShapes()
		if l.useWholeSet {
			if l.incomplete || l.wholeShapes == nil {
				return nil, sk, entries, false
			}
			fm = l.wholeShapes[sk]
			if fm == nil {
				// Fail closed ONLY on a proven wiring/extractor mismatch where
				// candidate WAS visited by the whole-set scan yet its current
				// shapeKey is absent. If candidate was staged outside the ranged
				// set (e.g. ServeExactTest outside SetRecordedOfKind), fall back
				// to the local in-memory summary rather than refusing valid own
				// recordings.
				if candidate.Name != "" && l.wholeVisited != nil {
					if _, wasRanged := l.wholeVisited[hashMaskedFieldValue(candidate.Name)]; wasRanged {
						return nil, sk, entries, true
					}
				}
				l.ensureInMemShapes()
				fm = l.inMemShapes[sk]
			}
			return fm, sk, entries, false
		}
	}
	l.ensureInMemShapes()
	return l.inMemShapes[sk], sk, entries, false
}

func (l *LearnedMarkRule5Lookup) ensureBaseDVOpts(recordedAt time.Time) dynamicval.Options {
	if !l.step1OptsBuilt {
		l.step1OptsBuilt = true
		opts := DynamicValOptions(l.db, recordedAt)
		opts.ClockZonePin = opts.ClockZonePin.Clone()
		opts.ClockZonePinReadOnly = true
		if inIdx, unread := InboundOriginOf(l.db); unread {
			l.inboundUnread = true
			opts.IndexIncomplete = true
		} else if inIdx != nil && opts.IsKnownValue == nil && opts.IsInboundFieldValue == nil {
			opts.IsKnownValue = inIdx.FromOutside
			if inIdx.HasInboundFieldValues() {
				opts.IsInboundFieldValue = inIdx.HasInboundFieldValue
			}
			if inIdx.HasInboundPairs() {
				opts.IsInboundPair = inIdx.HasInboundPair
				opts.IsInboundFieldPair = inIdx.HasInboundFieldPair
				opts.LookupInboundLiveHashes = inIdx.LookupInboundLiveHashes
				opts.LookupInboundRecHashes = inIdx.LookupInboundRecHashes
			}
		}
		l.step1BaseOpts = opts
	}
	opts := l.step1BaseOpts
	opts.RecordedAt = recordedAt
	opts.ClockZonePin = l.step1BaseOpts.ClockZonePin.Clone()
	opts.ClockZonePinReadOnly = true
	return opts
}

func (l *LearnedMarkRule5Lookup) hasRawPrefixedSummary(candidate *models.Mock, field string) bool {
	if l == nil || candidate == nil || field == "" || strings.HasPrefix(field, rawPrefixedIDFieldPrefix) {
		return false
	}
	rawField := rawPrefixedIDFieldPrefix + field
	if l.openTest && !l.isPauseCandidateDuringOpenTest(candidate) {
		l.ensureOpenOwnShapes()
		if l.openStart.IsZero() || len(l.openOwnShapes) == 0 {
			return false
		}
		sk := ""
		if l.openMockShapeKey != nil {
			sk = l.openMockShapeKey[candidate]
		}
		if sk == "" {
			var known bool
			sk, known = l.shapeKeyForMock(candidate, l.extractCached(candidate))
			if !known {
				return false
			}
		}
		ownSum, okOwn := lookupOpenOwnSummaryNormalized(l.openOwnShapes[sk], rawField)
		return okOwn && len(ownSum.valCounts) >= 2
	}
	fm, _, _, mismatch := l.lookupShapeFieldMap(candidate)
	if mismatch || fm == nil {
		return false
	}
	_, ok := lookupFieldSummaryNormalized(fm, rawField)
	return ok
}

func (l *LearnedMarkRule5Lookup) piiOnlyRequestPlaceMatcherFor(candidate *models.Mock) *mocknoise.RequestPlaceMatcher {
	if l == nil || candidate == nil {
		return nil
	}
	if l.piiOnlyRPMByMock == nil {
		l.piiOnlyRPMByMock = make(map[*models.Mock]*mocknoise.RequestPlaceMatcher, 4)
	}
	if rpm, ok := l.piiOnlyRPMByMock[candidate]; ok {
		return rpm
	}
	if l.db != nil && candidate.Name != "" {
		if c := openOwnShapesCacheFor(l.db); c != nil {
			rpm := c.getOrBuildPIIOnlyRPM(candidate, safeCurrentTestWindowStart(l.db))
			l.piiOnlyRPMByMock[candidate] = rpm
			return rpm
		}
	}
	rpm := mocknoise.NewRequestPlaceMatcherWithOptions(candidate, mocknoise.RequestPlaceMatcherOptions{
		IgnoreMockNoise: true,
	})
	l.piiOnlyRPMByMock[candidate] = rpm
	return rpm
}

func (l *LearnedMarkRule5Lookup) requestPlaceMatcherFor(candidate *models.Mock) *mocknoise.RequestPlaceMatcher {
	if l == nil || candidate == nil {
		return nil
	}
	if l.rpmByMock == nil {
		l.rpmByMock = make(map[*models.Mock]*mocknoise.RequestPlaceMatcher, 4)
	}
	if rpm, ok := l.rpmByMock[candidate]; ok {
		return rpm
	}
	if l.db != nil && candidate.Name != "" {
		if c := openOwnShapesCacheFor(l.db); c != nil {
			rpm := c.getOrBuildRPM(candidate, safeCurrentTestWindowStart(l.db))
			l.rpmByMock[candidate] = rpm
			return rpm
		}
	}
	rpm := mocknoise.NewRequestPlaceMatcher(candidate)
	l.rpmByMock[candidate] = rpm
	return rpm
}

func (l *LearnedMarkRule5Lookup) evalStep1Origin(
	field, recVal, liveVal string,
	appliesRule6 bool,
	recRest, liveRest string,
	recordedAt time.Time,
) (refuses bool, decided bool) {
	opts := l.ensureBaseDVOpts(recordedAt)
	if l.inboundUnread || (opts.IsKnownValue == nil && opts.IsInboundFieldValue == nil) {
		return false, false
	}

	checkOne := func(rv, lv string) (bool, bool) {
		if rv == "" {
			return false, false
		}
		shortNum := isUpTo4DigitNumber(rv)
		var cameIn bool
		if shortNum {
			// Numbers up to 4 digits check Step 1 ONLY when the same field name
			// came in (IsInboundFieldValue), never by bare value match.
			cameIn = opts.IsInboundFieldValue != nil && opts.IsInboundFieldValue(field, rv)
		} else {
			// Use time-aware IsKnownValueAt when available (inbound request or
			// answer at or before recordedAt) so an app-minted ID sent at t=0
			// and echoed in a later response at t+1s stays app-made at t=0
			// while the reverse (answered at t=0, sent at t+1s) refuses.
			if opts.IsKnownValueAt != nil && !recordedAt.IsZero() {
				cameIn = opts.IsKnownValueAt(rv, recordedAt) ||
					(opts.IsInboundFieldValue != nil && opts.IsInboundFieldValue(field, rv))
			} else {
				cameIn = (opts.IsKnownValue != nil && opts.IsKnownValue(rv)) ||
					(opts.IsInboundFieldValue != nil && opts.IsInboundFieldValue(field, rv))
			}
		}
		if !cameIn {
			return false, false
		}
		if lv != "" {
			if opts.IsDeliveredFake != nil && opts.IsDeliveredFake(rv, lv) {
				return false, true
			}
			if opts.IsCredentialRotation != nil && opts.IsCredentialRotation(rv, lv) {
				return false, true
			}
			if opts.IsInboundPairMatch(rv, lv) {
				return false, true
			}
			if opts.IsInboundFieldPair != nil && opts.IsInboundFieldPair(field, rv, lv) {
				return false, true
			}
			// Weak inbound URL-path pairs (e.g. /cust/12345 -> /cust/67890 or
			// /u/alice -> /u/bob) have no field name and are not classified as
			// strong pairs, yet still carry a valid live counterpart.
			if !shortNum && opts.IsInboundPair != nil && opts.IsInboundPair(rv, lv) {
				return false, true
			}
		}
		return true, true
	}

	if r, d := checkOne(recVal, liveVal); d {
		return r, true
	}
	if appliesRule6 && recRest != "" && recRest != recVal {
		if r, d := checkOne(recRest, liveRest); d {
			return r, true
		}
	}
	return false, false
}

type openOwnShapesCacheSlot struct{}

type openOwnShapesCacheKey struct {
	gen               uint64
	kind              models.Kind
	extractorPC       uintptr
	shapeKeyPC        uintptr
	explicitStartNano int64
	ownLen            int
	firstMock         *models.Mock
	lastMock          *models.Mock
}

type openOwnShapesCacheEntry struct {
	openStart      time.Time
	shapes         map[string]map[string]openTestOwnFieldSummary
	shapeKeyByM    map[*models.Mock]string
	probeMock      *models.Mock
	probeShapeKey  string
	probeEntryHash maskedValueHash
}

type inMemShapesCacheKey struct {
	gen         uint64
	kind        models.Kind
	extractorPC uintptr
	shapeKeyPC  uintptr
	mocksLen    int
	firstMock   *models.Mock
	midMock     *models.Mock
	lastMock    *models.Mock
	schedLen    int
}

type inMemShapesCacheEntry struct {
	shapes         map[string]map[string]maskedFieldSummary
	probeMock      *models.Mock
	probeKnown     bool
	probeShapeKey  string
	probeEntryHash maskedValueHash
}

const maxInMemShapesCacheEntries = 16

func hashClearIDEntries(ents []ClearIDEntry) maskedValueHash {
	const (
		fnvOffset64 uint64 = 14695981039346656037
		fnvPrime64  uint64 = 10995981039346656037
		altOffset64 uint64 = 0x9e3779b97f4a7c15
	)
	hi := fnvOffset64 ^ uint64(len(ents))
	lo := altOffset64
	for _, e := range ents {
		fh := hashMaskedFieldValue(e.Field)
		vh := hashMaskedFieldValue(e.Value)
		hi ^= fh.hi ^ (vh.lo * fnvPrime64)
		hi *= fnvPrime64
		lo ^= fh.lo ^ (vh.hi * fnvPrime64)
		lo *= fnvPrime64
	}
	return maskedValueHash{hi: hi, lo: lo}
}

func (l *LearnedMarkRule5Lookup) openOwnCacheEntryMatches(ent *openOwnShapesCacheEntry) bool {
	if ent == nil || ent.probeMock == nil {
		return false
	}
	ents := l.extractCached(ent.probeMock)
	sk, known := l.shapeKeyForMock(ent.probeMock, ents)
	return known && sk == ent.probeShapeKey && hashClearIDEntries(ents) == ent.probeEntryHash
}

func (l *LearnedMarkRule5Lookup) inMemCacheEntryMatches(ent *inMemShapesCacheEntry) bool {
	if ent == nil || ent.probeMock == nil {
		return false
	}
	ents := l.extractCached(ent.probeMock)
	if len(ents) == 0 {
		return !ent.probeKnown
	}
	sk, known := l.shapeKeyForMock(ent.probeMock, ents)
	return known == ent.probeKnown && (!known || sk == ent.probeShapeKey) && hashClearIDEntries(ents) == ent.probeEntryHash
}

const maxOpenOwnRPMCacheEntries = 4096

type openOwnShapesCache struct {
	mu               sync.Mutex
	armed            atomic.Bool
	restageEpoch     atomic.Uint64
	key              openOwnShapesCacheKey
	entry            *openOwnShapesCacheEntry
	inMemEntries     map[inMemShapesCacheKey]*inMemShapesCacheEntry
	rpmWinStart      time.Time
	rpmByName        map[string]*mocknoise.RequestPlaceMatcher
	piiOnlyRPMByName map[string]*mocknoise.RequestPlaceMatcher
}

func (c *openOwnShapesCache) invalidate() {
	c.mu.Lock()
	c.restageEpoch.Add(1)
	c.entry = nil
	c.key = openOwnShapesCacheKey{}
	c.inMemEntries = nil
	c.rpmWinStart = time.Time{}
	c.rpmByName = nil
	c.piiOnlyRPMByName = nil
	c.armed.Store(false)
	c.mu.Unlock()
}

func (c *openOwnShapesCache) ensureArmed(target MockMemDb) {
	if c.armed.CompareAndSwap(false, true) {
		WhenRestaged(target, openOwnShapesCacheSlot{}, c.invalidate)
	}
}

func (c *openOwnShapesCache) clearRPMOnTestChangeLocked(winStart time.Time) {
	if !winStart.IsZero() && !c.rpmWinStart.IsZero() && !c.rpmWinStart.Equal(winStart) {
		c.rpmByName = nil
		c.piiOnlyRPMByName = nil
	}
	if !winStart.IsZero() {
		c.rpmWinStart = winStart
	}
}

func (c *openOwnShapesCache) getOrBuildPIIOnlyRPM(candidate *models.Mock, winStart time.Time) *mocknoise.RequestPlaceMatcher {
	epochBefore := c.restageEpoch.Load()
	name := candidate.Name
	c.mu.Lock()
	c.clearRPMOnTestChangeLocked(winStart)
	if rpm, ok := c.piiOnlyRPMByName[name]; ok {
		c.mu.Unlock()
		return rpm
	}
	c.mu.Unlock()
	rpm := mocknoise.NewRequestPlaceMatcherWithOptions(candidate, mocknoise.RequestPlaceMatcherOptions{
		IgnoreMockNoise: true,
	})
	c.mu.Lock()
	if c.restageEpoch.Load() == epochBefore && c.armed.Load() {
		c.clearRPMOnTestChangeLocked(winStart)
		if c.piiOnlyRPMByName == nil {
			c.piiOnlyRPMByName = make(map[string]*mocknoise.RequestPlaceMatcher, 8)
		}
		if existing, ok := c.piiOnlyRPMByName[name]; ok {
			c.mu.Unlock()
			return existing
		}
		if len(c.piiOnlyRPMByName) < maxOpenOwnRPMCacheEntries {
			c.piiOnlyRPMByName[name] = rpm
		}
	}
	c.mu.Unlock()
	return rpm
}

func (c *openOwnShapesCache) getOrBuildRPM(candidate *models.Mock, winStart time.Time) *mocknoise.RequestPlaceMatcher {
	epochBefore := c.restageEpoch.Load()
	name := candidate.Name
	c.mu.Lock()
	c.clearRPMOnTestChangeLocked(winStart)
	if rpm, ok := c.rpmByName[name]; ok {
		c.mu.Unlock()
		return rpm
	}
	c.mu.Unlock()
	rpm := mocknoise.NewRequestPlaceMatcher(candidate)
	c.mu.Lock()
	if c.restageEpoch.Load() == epochBefore && c.armed.Load() {
		c.clearRPMOnTestChangeLocked(winStart)
		if c.rpmByName == nil {
			c.rpmByName = make(map[string]*mocknoise.RequestPlaceMatcher, 8)
		}
		if existing, ok := c.rpmByName[name]; ok {
			c.mu.Unlock()
			return existing
		}
		if len(c.rpmByName) < maxOpenOwnRPMCacheEntries {
			c.rpmByName[name] = rpm
		}
	}
	c.mu.Unlock()
	return rpm
}

func openOwnShapesCacheFor(db MockMemDb) *openOwnShapesCache {
	if db == nil {
		return nil
	}
	target := unwrapRootMockMemDb(db)
	v, ok := Keep(target, openOwnShapesCacheSlot{}, func() any {
		return &openOwnShapesCache{}
	})
	if !ok {
		return nil
	}
	c, _ := v.(*openOwnShapesCache)
	if c != nil {
		c.ensureArmed(target)
	}
	return c
}

func (l *LearnedMarkRule5Lookup) ensureOpenOwnShapes() {
	if l.openOwnBuilt {
		return
	}
	l.openOwnBuilt = true
	if l.extract == nil || l.db == nil {
		return
	}

	var rawOwn []*models.Mock
	ownComplete := false
	if ol, ok := l.db.(OwnedLister); ok && ol != nil {
		if _, owned, hasOwned := ol.OwnedRecordings(); hasOwned && len(owned) > 0 {
			rawOwn = owned
			ownComplete = true
		}
	}
	if len(rawOwn) == 0 {
		if rp, ok := l.db.(interface{ OpenTestRecordings() []*models.Mock }); ok && rp != nil {
			if staged := rp.OpenTestRecordings(); len(staged) > 0 {
				rawOwn = staged
				ownComplete = true
			}
		}
	}
	if len(rawOwn) == 0 {
		if winMocks := safeGetPerTestMocksInWindow(l.db); len(winMocks) > 0 {
			rawOwn = winMocks
		}
	}
	if len(rawOwn) == 0 {
		rawOwn = l.inMemMocks
	}

	explicitStart := safeCurrentTestWindowStart(l.db)
	if !explicitStart.IsZero() {
		l.openStart = explicitStart
	}

	var cache *openOwnShapesCache
	var cacheKey openOwnShapesCacheKey
	var cacheEpoch uint64
	canCache := false
	if ownComplete && len(rawOwn) > 0 {
		if curGen, genOK := maskedFallbackSetGen(l.db); genOK && curGen != 0 {
			if c := openOwnShapesCacheFor(l.db); c != nil {
				cache = c
				cacheEpoch = c.restageEpoch.Load()
				cacheKey = openOwnShapesCacheKey{
					gen:               curGen,
					kind:              l.kind,
					extractorPC:       reflect.ValueOf(l.extract).Pointer(),
					shapeKeyPC:        l.shapeKeyPC(),
					explicitStartNano: explicitStart.UnixNano(),
					ownLen:            len(rawOwn),
					firstMock:         rawOwn[0],
					lastMock:          rawOwn[len(rawOwn)-1],
				}
				canCache = true
				c.mu.Lock()
				var ent *openOwnShapesCacheEntry
				if c.entry != nil && c.key == cacheKey {
					ent = c.entry
				}
				c.mu.Unlock()
				if ent != nil && l.openOwnCacheEntryMatches(ent) {
					l.openStart = ent.openStart
					l.openOwnShapes = ent.shapes
					l.openMockShapeKey = ent.shapeKeyByM
					return
				}
			}
		}
	}

	to, hasOwner := l.db.(TestOwner)
	seenPtr := make(map[*models.Mock]struct{}, len(rawOwn))
	seenName := make(map[string]struct{}, len(rawOwn))
	shapeKeyByM := make(map[*models.Mock]string, len(rawOwn))
	var probeMock *models.Mock
	var probeShapeKey string
	var probeEntryHash maskedValueHash

	type fieldAcc struct {
		counts        map[maskedValueHash]int
		seenReqHashes map[maskedValueHash]struct{}
	}
	builders := make(map[string]map[string]*fieldAcc, 4)

	for _, m := range rawOwn {
		if m == nil {
			continue
		}
		if l.kind != "" && m.Kind != "" && m.Kind != l.kind {
			continue
		}
		if IsOutsideEveryTestRecording(l.db, m) || MappedToOtherTest(l.db, m.Name) {
			continue
		}
		if hasOwner && !to.OwnedByOpenTest(m) {
			continue
		}
		if _, dup := seenPtr[m]; dup {
			continue
		}
		if m.Name != "" {
			if _, dup := seenName[m.Name]; dup {
				continue
			}
			seenName[m.Name] = struct{}{}
		}
		seenPtr[m] = struct{}{}

		// Only derive openStart from own mock timestamps when either an explicit
		// test window start was provided or ownComplete guarantees spent own
		// recordings are not missing from rawOwn.
		if !explicitStart.IsZero() || ownComplete {
			if ts := mockRecordedTime(m); !ts.IsZero() {
				if l.openStart.IsZero() || ts.Before(l.openStart) {
					l.openStart = ts
				}
			}
		}

		ents := l.extractCached(m)
		if len(ents) == 0 {
			continue
		}
		sk, known := l.shapeKeyForMock(m, ents)
		if !known {
			continue
		}
		if probeMock == nil {
			probeMock = m
			probeShapeKey = sk
			probeEntryHash = hashClearIDEntries(ents)
		}
		shapeKeyByM[m] = sk
		ft := builders[sk]
		if ft == nil {
			ft = make(map[string]*fieldAcc, 4)
			builders[sk] = ft
		}
		reqHash, hasReqHash := maskedMockRequestHash(m, ents)
		fieldDedup := make(map[string]bool, 4)
		for _, e := range ents {
			if e.Field == "" || e.Value == "" {
				continue
			}

			rawTrimmed := strings.TrimSpace(e.Value)
			statVal := rawTrimmed
			trackRawPrefixed := false
			if rest, hadID, hadNonPod := dynamicval.StripStructuredIDsClassified(e.Value); hadID && rest != "" {
				statVal = rest
				trackRawPrefixed = hadNonPod
			}
			observeOpenField := func(fieldKey, val, origField string) {
				acc := ft[fieldKey]
				if acc == nil {
					acc = &fieldAcc{counts: make(map[maskedValueHash]int, 4)}
					ft[fieldKey] = acc
				}
				if hasReqHash && dynamicval.IsAppMadePerStartValue(origField, val) {
					if dup, checked := fieldDedup[fieldKey]; checked {
						if dup {
							return
						}
					} else {
						if acc.seenReqHashes == nil {
							acc.seenReqHashes = make(map[maskedValueHash]struct{}, 4)
						}
						_, isDup := acc.seenReqHashes[reqHash]
						if !isDup {
							acc.seenReqHashes[reqHash] = struct{}{}
						}
						fieldDedup[fieldKey] = isDup
						if isDup {
							return
						}
					}
				}
				h := hashMaskedFieldValue(val)
				acc.counts[h]++
			}
			observeOpenField(e.Field, statVal, e.Field)
			if trackRawPrefixed {
				observeOpenField(rawPrefixedIDFieldPrefix+e.Field, rawTrimmed, e.Field)
			}
		}
	}

	out := make(map[string]map[string]openTestOwnFieldSummary, len(builders))
	for sk, ft := range builders {
		fm := make(map[string]openTestOwnFieldSummary, len(ft))
		for field, acc := range ft {
			vcs := make([]openTestOwnValCount, 0, len(acc.counts))
			hasRepeat := false
			for h, cnt := range acc.counts {
				if cnt >= 2 {
					hasRepeat = true
				}
				vcs = append(vcs, openTestOwnValCount{h: h, count: cnt})
			}
			fm[field] = openTestOwnFieldSummary{
				valCounts: vcs,
				hasRepeat: hasRepeat,
			}
		}
		out[sk] = fm
	}
	l.openOwnShapes = out
	l.openMockShapeKey = shapeKeyByM
	if canCache && cache != nil && probeMock != nil {
		cache.mu.Lock()
		if cache.restageEpoch.Load() == cacheEpoch && cache.armed.Load() {
			cache.key = cacheKey
			cache.entry = &openOwnShapesCacheEntry{
				openStart:      l.openStart,
				shapes:         out,
				shapeKeyByM:    shapeKeyByM,
				probeMock:      probeMock,
				probeShapeKey:  probeShapeKey,
				probeEntryHash: probeEntryHash,
			}
		}
		cache.mu.Unlock()
	}
}

func (l *LearnedMarkRule5Lookup) isPauseCandidateDuringOpenTest(candidate *models.Mock) bool {
	if l == nil || !l.openTest || l.db == nil || candidate == nil {
		return false
	}
	if IsOutsideEveryTestRecording(l.db, candidate) {
		return true
	}
	if to, ok := l.db.(TestOwner); ok && to != nil && !to.OwnedByOpenTest(candidate) && !MappedToOtherTest(l.db, candidate.Name) {
		return true
	}
	return false
}

func (l *LearnedMarkRule5Lookup) evalStep2OpenTest(candidate *models.Mock, field string) bool {
	if l.isPauseCandidateDuringOpenTest(candidate) {
		return l.evalStep2Pause(candidate, field)
	}
	l.ensureOpenOwnShapes()
	if l.openStart.IsZero() || len(l.openOwnShapes) == 0 {
		return false
	}
	sk := ""
	if l.openMockShapeKey != nil {
		sk = l.openMockShapeKey[candidate]
	}
	var entries []ClearIDEntry
	if sk == "" {
		entries = l.extractCached(candidate)
		var known bool
		sk, known = l.shapeKeyForMock(candidate, entries)
		if !known {
			return false
		}
	}
	ownFM := l.openOwnShapes[sk]
	ownSum, okOwn := lookupOpenOwnSummaryNormalized(ownFM, field)
	if !okOwn || len(ownSum.valCounts) < 2 || !ownSum.hasRepeat {
		return false
	}
	fm, _, lookupEntries, mismatch := l.lookupShapeFieldMap(candidate)
	if mismatch || fm == nil {
		return false
	}
	sum, okSet := lookupFieldSummaryNormalized(fm, field)
	if !okSet || sum.incomplete || sum.earliestIncomplete || len(sum.earliestSorted) == 0 {
		return false
	}
	if len(entries) == 0 {
		entries = lookupEntries
	}
	if len(entries) == 0 && len(l.liveFieldHashes) > 0 {
		entries = l.extractCached(candidate)
	}
	liveSkip := l.step2SkipHashes(candidate, field, entries)
	openStartNano := l.openStart.UnixNano()
	distinct := 0
	hasRepeat := false
	hasEarlier := false
	for _, vc := range ownSum.valCounts {
		if len(liveSkip) > 0 && hashInSlice(vc.h, liveSkip) {
			continue
		}
		distinct++
		if vc.count >= 2 {
			hasRepeat = true
		}
		if !hasEarlier {
			if earliest, ok := sum.lookupEarliestNano(vc.h); ok && earliest < openStartNano {
				hasEarlier = true
			}
		}
	}
	return distinct >= 2 && hasRepeat && hasEarlier
}

func (l *LearnedMarkRule5Lookup) evalStep2Pause(candidate *models.Mock, field string) bool {
	fm, _, entries, mismatch := l.lookupShapeFieldMap(candidate)
	if mismatch || fm == nil {
		return false
	}
	sum, okSet := lookupFieldSummaryNormalized(fm, field)
	if !okSet || sum.incomplete || !sum.pauseShouldRefuse {
		return false
	}
	if len(l.liveFieldHashes) == 0 {
		return true
	}
	liveSkip := l.step2SkipHashes(candidate, field, entries)
	if len(liveSkip) == 0 {
		return true
	}
	distinct := 0
	hasMulti := false
	for _, pv := range sum.pauseVals {
		if hashInSlice(pv.h, liveSkip) {
			continue
		}
		distinct++
		if pv.multi {
			hasMulti = true
		}
		if distinct >= 2 && hasMulti {
			return true
		}
	}
	return false
}

func lookupOpenOwnSummaryNormalized(fm map[string]openTestOwnFieldSummary, field string) (openTestOwnFieldSummary, bool) {
	if len(fm) == 0 || field == "" {
		return openTestOwnFieldSummary{}, false
	}
	if sum, ok := fm[field]; ok {
		return sum, true
	}
	for _, c := range normalizedLearnedFieldNames(field) {
		if sum, ok := fm[c]; ok {
			return sum, true
		}
	}
	return openTestOwnFieldSummary{}, false
}

func isExemptBeforeStep1(
	field, recVal, liveVal string,
	recordedAt, now time.Time,
	mockReplay bool,
	clockPin *dynamicval.ClockZonePin,
) bool {
	if recVal == liveVal {
		return true
	}
	if isLearnedMarkFlag(liveVal) && (recVal == "" || isLearnedMarkFlag(recVal)) {
		return true
	}
	if recVal != "" && liveVal != "" && !mockReplay {
		if isMaskedClockOrMeasuredDiff(field, recVal, liveVal, recordedAt, now, mockReplay, clockPin) {
			return true
		}
		opts := dynamicval.Options{
			RecordedAt:           recordedAt,
			Now:                  now,
			MockReplay:           mockReplay,
			ClockZonePin:         clockPin.Clone(),
			ClockZonePinReadOnly: true,
		}
		if dynamicval.DiffersOnlyByDate(recVal, liveVal, opts) {
			return true
		}
		if isEpochSecondsOrMillisRestPair(recVal, liveVal, recordedAt, now) {
			return true
		}
	}
	return false
}

func (l *LearnedMarkRule5Lookup) ensureInMemShapes() {
	if l.inMemBuilt {
		return
	}
	l.inMemBuilt = true
	if len(l.inMemMocks) == 0 || l.extract == nil {
		return
	}
	sched := safeRecordedWindows(l.db)
	schedLen := 0
	if sched != nil {
		schedLen = sched.Len()
	}

	var cache *openOwnShapesCache
	var cacheKey inMemShapesCacheKey
	var cacheEpoch uint64
	canCache := false
	if l.db != nil {
		if curGen, genOK := maskedFallbackSetGen(l.db); genOK && curGen != 0 {
			if c := openOwnShapesCacheFor(l.db); c != nil {
				cache = c
				cacheEpoch = c.restageEpoch.Load()
				cacheKey = inMemShapesCacheKey{
					gen:         curGen,
					kind:        l.kind,
					extractorPC: reflect.ValueOf(l.extract).Pointer(),
					shapeKeyPC:  l.shapeKeyPC(),
					mocksLen:    len(l.inMemMocks),
					firstMock:   l.inMemMocks[0],
					midMock:     l.inMemMocks[len(l.inMemMocks)/2],
					lastMock:    l.inMemMocks[len(l.inMemMocks)-1],
					schedLen:    schedLen,
				}
				canCache = true
				c.mu.Lock()
				var ent *inMemShapesCacheEntry
				if c.inMemEntries != nil {
					ent = c.inMemEntries[cacheKey]
				}
				c.mu.Unlock()
				if ent != nil && l.inMemCacheEntryMatches(ent) {
					l.inMemShapes = ent.shapes
					return
				}
			}
		}
	}

	builders := make(map[string]map[string]*maskedFieldRepeatTracker, 4)
	seenPtr := make(map[*models.Mock]struct{}, len(l.inMemMocks))
	seenName := make(map[string]struct{}, len(l.inMemMocks))
	var probeMock *models.Mock
	var probeKnown bool
	var probeShapeKey string
	var probeEntryHash maskedValueHash
	for _, m := range l.inMemMocks {
		if m == nil {
			continue
		}
		if l.kind != "" && m.Kind != "" && m.Kind != l.kind {
			continue
		}
		if _, dup := seenPtr[m]; dup {
			continue
		}
		if m.Name != "" {
			if _, dup := seenName[m.Name]; dup {
				continue
			}
			seenName[m.Name] = struct{}{}
		}
		seenPtr[m] = struct{}{}
		ents := l.extractCached(m)
		if len(ents) == 0 {
			if probeMock == nil {
				probeMock = m
			}
			continue
		}
		sk, known := l.shapeKeyForMock(m, ents)
		if !known {
			if probeMock == nil {
				probeMock = m
				probeEntryHash = hashClearIDEntries(ents)
			}
			continue
		}
		if !probeKnown {
			probeMock = m
			probeKnown = true
			probeShapeKey = sk
			probeEntryHash = hashClearIDEntries(ents)
		}
		ft := builders[sk]
		if ft == nil {
			ft = make(map[string]*maskedFieldRepeatTracker, 4)
			builders[sk] = ft
		}
		ownerTest := maskedMockOwnerTestKey(l.db, m)
		bucketID := pauseOrTestBucketForMock(sched, l.db, m, ownerTest)
		observeMockEntriesIntoTrackersWithBucket(m, ents, nil, ft, ownerTest, bucketID)
	}
	out := make(map[string]map[string]maskedFieldSummary, len(builders))
	for sk, ft := range builders {
		fm := make(map[string]maskedFieldSummary, len(ft))
		for field, tr := range ft {
			fm[field] = tr.summary()
		}
		out[sk] = fm
	}
	l.inMemShapes = out
	if canCache && cache != nil && probeMock != nil {
		cache.mu.Lock()
		if cache.restageEpoch.Load() == cacheEpoch && cache.armed.Load() {
			if cache.inMemEntries == nil || len(cache.inMemEntries) >= maxInMemShapesCacheEntries {
				cache.inMemEntries = make(map[inMemShapesCacheKey]*inMemShapesCacheEntry, 4)
			}
			cache.inMemEntries[cacheKey] = &inMemShapesCacheEntry{
				shapes:         out,
				probeMock:      probeMock,
				probeKnown:     probeKnown,
				probeShapeKey:  probeShapeKey,
				probeEntryHash: probeEntryHash,
			}
		}
		cache.mu.Unlock()
	}
}

// ClassifyLearnedMarkMatch classifies whether recEntries matches liveEntries
// without relying on learned marks (LearnedMarkUnmarkedMatch), only by relying
// on a learned mark in learnedMarks (LearnedMarkOnlyByMark), or not at all
// (LearnedMarkNoMatch).
//
// Places whose live value is a delivered fake or derived from one (when fakes
// is non-nil) or where isMaskedPlace(field) returns true are treated as masked
// places: a learned mark on a masked place changes nothing, so a marked and an
// unmarked recording of the same customer both classify as
// LearnedMarkUnmarkedMatch. Works identically with or without masks.
func ClassifyLearnedMarkMatch(
	liveEntries []ClearIDEntry,
	recEntries []ClearIDEntry,
	learnedMarks map[string][]string,
	fakes *mocknoise.DeliveredFakes,
	isMaskedPlace func(field string) bool,
) LearnedMarkMatchKind {
	kind, _ := ClassifyLearnedMarkMatchDetailed(liveEntries, recEntries, learnedMarks, fakes, isMaskedPlace, nil)
	return kind
}

// ClassifyLearnedMarkMatchDetailed extends ClassifyLearnedMarkMatch by
// returning the sorted list of non-masked fields whose differing value relied
// on a learned mark and optionally rejecting any learned-marked field refused
// by refuseLearnedField (Rule 5).
func ClassifyLearnedMarkMatchDetailed(
	liveEntries []ClearIDEntry,
	recEntries []ClearIDEntry,
	learnedMarks map[string][]string,
	fakes *mocknoise.DeliveredFakes,
	isMaskedPlace func(field string) bool,
	refuseLearnedField func(field, recVal, liveVal string) bool,
) (LearnedMarkMatchKind, []string) {
	return classifyLearnedMarkMatchDetailedWithOpts(
		liveEntries, recEntries, learnedMarks, fakes, isMaskedPlace, refuseLearnedField, dynamicval.Options{}, len(learnedMarks) > 0,
	)
}

func classifyLearnedMarkMatchDetailedWithOpts(
	liveEntries []ClearIDEntry,
	recEntries []ClearIDEntry,
	learnedMarks map[string][]string,
	fakes *mocknoise.DeliveredFakes,
	isMaskedPlace func(field string) bool,
	refuseLearnedField func(field, recVal, liveVal string) bool,
	dvOpts dynamicval.Options,
	allowUnmarkedDynamicVal bool,
) (LearnedMarkMatchKind, []string) {
	if len(liveEntries) == 0 && len(recEntries) == 0 {
		return LearnedMarkUnmarkedMatch, nil
	}
	recByField := make(map[string][]string, len(recEntries))
	for _, re := range recEntries {
		if re.Field == "" {
			continue
		}
		recByField[re.Field] = append(recByField[re.Field], re.Value)
	}
	liveByField := make(map[string][]string, len(liveEntries))
	for _, le := range liveEntries {
		if le.Field == "" {
			continue
		}
		liveByField[le.Field] = append(liveByField[le.Field], le.Value)
	}

	var usedMarkFields []string

	for field, liveVals := range liveByField {
		recVals, exists := recByField[field]
		if stringSlicesMatchBag(liveVals, recVals) {
			continue
		}
		if isMaskedClearField(field, liveVals, fakes, isMaskedPlace) {
			continue
		}
		if !fieldHasLearnedMark(learnedMarks, field) {
			if allowUnmarkedDynamicVal && exists && unmarkedFieldAcceptedByDynamicVal(field, recVals, liveVals, dvOpts) {
				continue
			}
			return LearnedMarkNoMatch, nil
		}
		// A measured value, timestamp, date, or epoch difference is the same
		// request even under a learned mark (do not classify as OnlyByMark).
		if allowUnmarkedDynamicVal && exists && unmarkedFieldMatchesDynamicVal(field, recVals, liveVals, dvOpts, true) {
			continue
		}
		// Rule 6: for a field with a learned mark, strip structured ID pieces
		// and compare the rest. Rest equal counts as equal without a mark
		// (Rules 1 and 2). When rests differ and Rule 5 lookup is supplied
		// (refuseLearnedField != nil), delegate to refuseLearnedField so it
		// counts rests across all recordings of the shape (1 rest = serve,
		// >=2 rests = refuse, 0 recorded pieces = Rule 5, incomplete = never
		// refuse). Without Rule 5 lookup, rest mismatch rejects the mark.
		if applies, restEqual := learnedMarkRestCompare(liveVals, recVals); applies {
			if restEqual {
				continue
			}
			if refuseLearnedField == nil {
				return LearnedMarkNoMatch, nil
			}
		}
		if refuseLearnedField != nil {
			recSample := ""
			if exists && len(recVals) > 0 {
				recSample = recVals[0]
			}
			for _, lv := range liveVals {
				if exists && sliceContainsString(recVals, lv) {
					continue
				}
				if refuseLearnedField(field, recSample, lv) {
					return LearnedMarkNoMatch, nil
				}
			}
		}
		usedMarkFields = append(usedMarkFields, field)
	}

	// Check recorded fields absent from live: an omitted non-masked field is
	// excused only if marked (or masked).
	for field, recVals := range recByField {
		if _, present := liveByField[field]; present {
			continue
		}
		if isMaskedPlace != nil && isMaskedPlace(field) {
			continue
		}
		if !fieldHasLearnedMark(learnedMarks, field) {
			return LearnedMarkNoMatch, nil
		}
		if refuseLearnedField != nil && len(recVals) > 0 {
			if refuseLearnedField(field, recVals[0], "") {
				return LearnedMarkNoMatch, nil
			}
		}
		usedMarkFields = append(usedMarkFields, field)
	}

	if len(usedMarkFields) > 0 {
		sort.Strings(usedMarkFields)
		return LearnedMarkOnlyByMark, usedMarkFields
	}
	return LearnedMarkUnmarkedMatch, nil
}

// SelectByLearnedMarkPrecedenceWithSet evaluates unused candidates and the
// full set of recordings (allSetMocks, explicitly including the open test's
// own recordings, whether used up or still unused) with
// ClassifyLearnedMarkMatch and applies SelectByLearnedMarkPrecedence.
//
// Callers that also maintain an out-of-slice set index (for example disk-backed
// recordings of other tests) may pass hasUnmarkedElsewhere to signal an
// unmarked match anywhere else in the set without scanning allSetMocks twice.
func SelectByLearnedMarkPrecedenceWithSet(
	liveEntries []ClearIDEntry,
	unused []*models.Mock,
	allSetMocks []*models.Mock,
	fakes *mocknoise.DeliveredFakes,
	extract func(*models.Mock) []ClearIDEntry,
	learnedMarksOf func(*models.Mock) map[string][]string,
	isMaskedPlace func(field string) bool,
	hasUnmarkedElsewhere func() bool,
) (*models.Mock, bool) {
	winners := filterByLearnedMarkPrecedence(
		nil, false, liveEntries, unused, allSetMocks, fakes,
		extract, learnedMarksOf, isMaskedPlace, hasUnmarkedElsewhere, nil,
	)
	if len(winners) == 0 {
		return nil, false
	}
	return winners[0], true
}

// SelectByLearnedMarkPrecedenceWithRule5 enforces all five learned-mark rules:
//   - Rule 1: unused candidates needing no learned mark (or strictly fewer
//     learned-marked fields) win before mark-only candidates.
//   - Rule 2: if ANY recording in allSetMocks (including spent own recordings
//     of the open test) or hasUnmarkedElsewhere matched without needing a
//     learned mark (or with a strict subset of a candidate's marked fields),
//     the mark-only candidate is refused.
//   - Rule 3: learned marks on masked places change nothing.
//   - Rule 4: fresh values at request-ID or single-value app-made learned
//     marks remain allowed when Rule 2 does not block them.
//   - Rule 5: values differing at a learned-marked repeating customer field
//     across the whole shape are refused (using up nothing), while <=4-digit
//     numbers, flags, clocks/dates, measured values, user noise, and incomplete
//     statistics never refuse.
func SelectByLearnedMarkPrecedenceWithRule5(
	db MockMemDb,
	liveEntries []ClearIDEntry,
	unused []*models.Mock,
	allSetMocks []*models.Mock,
	fakes *mocknoise.DeliveredFakes,
	extract func(*models.Mock) []ClearIDEntry,
	learnedMarksOf func(*models.Mock) map[string][]string,
	isMaskedPlace func(field string) bool,
	hasUnmarkedElsewhere func() bool,
) (*models.Mock, bool) {
	winners := FilterByLearnedMarkPrecedenceWithRule5(
		db, liveEntries, unused, allSetMocks, fakes,
		extract, learnedMarksOf, isMaskedPlace, hasUnmarkedElsewhere,
	)
	if len(winners) == 0 {
		return nil, false
	}
	return winners[0], true
}

// FilterByLearnedMarkPrecedenceWithRule5 returns all surviving unused
// candidates in the highest-precedence non-blocked tier under Rules 1 to 5,
// preserving caller order.
func FilterByLearnedMarkPrecedenceWithRule5(
	db MockMemDb,
	liveEntries []ClearIDEntry,
	unused []*models.Mock,
	allSetMocks []*models.Mock,
	fakes *mocknoise.DeliveredFakes,
	extract func(*models.Mock) []ClearIDEntry,
	learnedMarksOf func(*models.Mock) map[string][]string,
	isMaskedPlace func(field string) bool,
	hasUnmarkedElsewhere func() bool,
) []*models.Mock {
	return filterByLearnedMarkPrecedence(
		db, true, liveEntries, unused, allSetMocks, fakes,
		extract, learnedMarksOf, isMaskedPlace, hasUnmarkedElsewhere, nil,
	)
}

// FilterByLearnedMarkPrecedenceWithRule5BareReceipt behaves like
// FilterByLearnedMarkPrecedenceWithRule5 while additionally consulting
// isBareReceipt(cand) per candidate to opt bare-receipt writes into
// dynamicval's repeat-value app-made-per-start rule (e.g. multi-pod bare-UUID
// heartbeats) without ever relaxing reads or data-bearing answers.
func FilterByLearnedMarkPrecedenceWithRule5BareReceipt(
	db MockMemDb,
	liveEntries []ClearIDEntry,
	unused []*models.Mock,
	allSetMocks []*models.Mock,
	fakes *mocknoise.DeliveredFakes,
	extract func(*models.Mock) []ClearIDEntry,
	learnedMarksOf func(*models.Mock) map[string][]string,
	isMaskedPlace func(field string) bool,
	hasUnmarkedElsewhere func() bool,
	isBareReceipt func(*models.Mock) bool,
) []*models.Mock {
	return filterByLearnedMarkPrecedence(
		db, true, liveEntries, unused, allSetMocks, fakes,
		extract, learnedMarksOf, isMaskedPlace, hasUnmarkedElsewhere, isBareReceipt,
	)
}

func filterByLearnedMarkPrecedence(
	db MockMemDb,
	applyRule5 bool,
	liveEntries []ClearIDEntry,
	unused []*models.Mock,
	allSetMocks []*models.Mock,
	fakes *mocknoise.DeliveredFakes,
	extract func(*models.Mock) []ClearIDEntry,
	learnedMarksOf func(*models.Mock) map[string][]string,
	isMaskedPlace func(field string) bool,
	hasUnmarkedElsewhere func() bool,
	isBareReceipt func(*models.Mock) bool,
) []*models.Mock {
	if len(unused) == 0 || extract == nil {
		return nil
	}
	marksOf := func(m *models.Mock) map[string][]string {
		if learnedMarksOf != nil {
			return learnedMarksOf(m)
		}
		if m == nil {
			return nil
		}
		return m.Spec.ReqBodyNoise
	}

	var rule5 *LearnedMarkRule5Lookup
	if applyRule5 {
		var kind models.Kind
		for _, m := range unused {
			if m != nil && m.Kind != "" {
				kind = m.Kind
				break
			}
		}
		shapeHints := allSetMocks
		if len(shapeHints) == 0 {
			shapeHints = unused
		}
		rule5 = NewLearnedMarkRule5Lookup(db, kind, shapeHints, extract, fakes, isMaskedPlace)
		rule5.SetLiveEntries(liveEntries)
	}

	var baseDVOptsBuilt bool
	var baseDVOpts dynamicval.Options
	dvOptsFor := func(m *models.Mock) dynamicval.Options {
		if !baseDVOptsBuilt {
			baseDVOptsBuilt = true
			if db != nil {
				baseDVOpts = DynamicValOptions(db, mockRecordedTime(m))
				baseDVOpts.ClockZonePin = baseDVOpts.ClockZonePin.Clone()
				baseDVOpts.ClockZonePinReadOnly = true
			} else {
				baseDVOpts = dynamicval.Options{
					Now:        AppClockNow(db, time.Now()),
					MockReplay: MockReplaySession(db),
				}
			}
		}
		opts := baseDVOpts
		opts.RecordedAt = mockRecordedTime(m)
		return opts
	}

	type evaluated struct {
		mock   *models.Mock
		kind   LearnedMarkMatchKind
		fields []string
	}
	var unmarked []*models.Mock
	var marked []evaluated

	for _, m := range unused {
		if m == nil {
			continue
		}
		var refuseFn func(field, recVal, liveVal string) bool
		if rule5 != nil {
			cand := m
			if isBareReceipt != nil {
				rule5.SetBareReceiptWrite(isBareReceipt(cand))
			}
			refuseFn = func(field, recVal, liveVal string) bool {
				return rule5.RefusesField(cand, field, recVal, liveVal)
			}
		}
		kind, usedFields := classifyLearnedMarkMatchDetailedWithOpts(
			liveEntries, extract(m), marksOf(m), fakes, isMaskedPlace, refuseFn, dvOptsFor(m), true,
		)
		switch kind {
		case LearnedMarkUnmarkedMatch:
			unmarked = append(unmarked, m)
		case LearnedMarkOnlyByMark:
			marked = append(marked, evaluated{mock: m, kind: kind, fields: usedFields})
		}
	}

	// Rule 1: unmarked matches always win over mark-only matches.
	if len(unmarked) > 0 {
		return unmarked
	}
	if len(marked) == 0 {
		return nil
	}

	// Rule 2: collect all matching recordings across allSetMocks (including
	// spent own recordings of the open test) so any recording matching without
	// a learned mark, or with a strict subset of a candidate's marked fields,
	// blocks the mark-only candidate.
	anyUnmarkedInSet := false
	var setMarkedSubsets [][]string
	for _, m := range allSetMocks {
		if m == nil {
			continue
		}
		var refuseFn func(field, recVal, liveVal string) bool
		if rule5 != nil {
			cand := m
			if isBareReceipt != nil {
				rule5.SetBareReceiptWrite(isBareReceipt(cand))
			}
			refuseFn = func(field, recVal, liveVal string) bool {
				return rule5.RefusesField(cand, field, recVal, liveVal)
			}
		}
		kind, usedFields := classifyLearnedMarkMatchDetailedWithOpts(
			liveEntries, extract(m), marksOf(m), fakes, isMaskedPlace, refuseFn, dvOptsFor(m), true,
		)
		switch kind {
		case LearnedMarkUnmarkedMatch:
			anyUnmarkedInSet = true
		case LearnedMarkOnlyByMark:
			setMarkedSubsets = append(setMarkedSubsets, usedFields)
		}
		if anyUnmarkedInSet {
			break
		}
	}
	if !anyUnmarkedInSet && hasUnmarkedElsewhere != nil && hasUnmarkedElsewhere() {
		anyUnmarkedInSet = true
	}
	if anyUnmarkedInSet {
		return nil
	}

	// Filter out any candidate dominated by a strict subset in either unused
	// marked candidates or allSetMocks (e.g. a spent recording that matched
	// customer literally and only needed a mark on request_id blocks a free
	// recording needing marks on both customer and request_id).
	var surviving []evaluated
	minFields := -1
	for i, c := range marked {
		dominated := false
		for j, other := range marked {
			if i == j {
				continue
			}
			if isStrictSortedSubset(other.fields, c.fields) {
				dominated = true
				break
			}
		}
		if !dominated {
			for _, sf := range setMarkedSubsets {
				if isStrictSortedSubset(sf, c.fields) {
					dominated = true
					break
				}
			}
		}
		if dominated {
			continue
		}
		if minFields < 0 || len(c.fields) < minFields {
			minFields = len(c.fields)
		}
		surviving = append(surviving, c)
	}
	if len(surviving) == 0 {
		return nil
	}
	out := make([]*models.Mock, 0, len(surviving))
	for _, c := range surviving {
		if len(c.fields) == minFields {
			out = append(out, c.mock)
		}
	}
	return out
}

func isStrictSortedSubset(sub, sup []string) bool {
	if len(sub) >= len(sup) {
		return false
	}
	i := 0
	for j := 0; j < len(sup) && i < len(sub); j++ {
		if sub[i] == sup[j] {
			i++
		} else if sub[i] < sup[j] {
			return false
		}
	}
	return i == len(sub)
}

func lookupFieldSummaryNormalized(fm map[string]maskedFieldSummary, field string) (maskedFieldSummary, bool) {
	if len(fm) == 0 || field == "" {
		return maskedFieldSummary{}, false
	}
	if sum, ok := fm[field]; ok {
		return sum, true
	}
	candidates := normalizedLearnedFieldNames(field)
	for _, c := range candidates {
		if sum, ok := fm[c]; ok {
			return sum, true
		}
	}
	return maskedFieldSummary{}, false
}

func normalizedLearnedFieldNames(field string) []string {
	if strings.HasPrefix(field, rawPrefixedIDFieldPrefix) {
		base := strings.TrimPrefix(field, rawPrefixedIDFieldPrefix)
		baseCands := normalizedLearnedFieldNames(base)
		if len(baseCands) == 0 {
			return nil
		}
		out := make([]string, len(baseCands))
		for i, c := range baseCands {
			out[i] = rawPrefixedIDFieldPrefix + c
		}
		return out
	}
	var out []string
	add := func(s string) {
		if s != "" && s != field {
			out = append(out, s)
		}
	}
	if strings.HasPrefix(field, "url.path.") {
		add("path." + strings.TrimPrefix(field, "url.path."))
	} else if strings.HasPrefix(field, "url.query.") {
		add("query." + strings.TrimPrefix(field, "url.query."))
	} else if strings.HasPrefix(field, "body.") {
		add(strings.TrimPrefix(field, "body."))
	} else if !strings.HasPrefix(field, "path.") && !strings.HasPrefix(field, "query.") && !strings.HasPrefix(field, "header.") {
		add("body." + field)
	}
	if strings.Contains(field, "[]") {
		noArr := strings.ReplaceAll(field, "[]", "")
		add(noArr)
		if strings.HasPrefix(noArr, "body.") {
			add(strings.TrimPrefix(noArr, "body."))
		} else {
			add("body." + noArr)
		}
	}
	return out
}

func isUpTo4DigitNumber(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	if s[0] == '-' || s[0] == '+' {
		s = s[1:]
	}
	if len(s) == 0 || len(s) > 4 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isLearnedMarkFlag(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "true", "false", "yes", "no", "on", "off", "y", "n", "t", "f", "0", "1":
		return true
	default:
		return false
	}
}

func sliceContainsString(xs []string, target string) bool {
	for _, x := range xs {
		if x == target {
			return true
		}
	}
	return false
}

func isMaskedClearField(
	field string,
	liveVals []string,
	fakes *mocknoise.DeliveredFakes,
	isMaskedPlace func(field string) bool,
) bool {
	if isMaskedPlace != nil && isMaskedPlace(field) {
		return true
	}
	if fakes == nil || !fakes.HasAny() || len(liveVals) == 0 {
		return false
	}
	for _, v := range liveVals {
		if v == "" {
			continue
		}
		if !fakes.ContainsLiveFake(v) && !fakes.IsDerivedFromLiveFake(v) {
			return false
		}
	}
	return true
}

func fieldHasLearnedMark(marks map[string][]string, field string) bool {
	if len(marks) == 0 || field == "" {
		return false
	}
	if _, ok := marks[field]; ok {
		return true
	}
	if strings.HasPrefix(field, "path.") {
		if _, ok := marks["url."+field]; ok {
			return true
		}
	} else if strings.HasPrefix(field, "query.") {
		if _, ok := marks["url."+field]; ok {
			return true
		}
	}
	if strings.HasPrefix(field, "body.") {
		bare := strings.TrimPrefix(field, "body.")
		if _, ok := marks[bare]; ok {
			return true
		}
	} else if !strings.HasPrefix(field, "path.") && !strings.HasPrefix(field, "query.") && !strings.HasPrefix(field, "header.") {
		if _, ok := marks["body."+field]; ok {
			return true
		}
	}
	// Strip array suffix "[]" for JSON array field marks.
	if strings.Contains(field, "[]") {
		noArr := strings.ReplaceAll(field, "[]", "")
		if _, ok := marks[noArr]; ok {
			return true
		}
		if strings.HasPrefix(noArr, "body.") {
			if _, ok := marks[strings.TrimPrefix(noArr, "body.")]; ok {
				return true
			}
		} else {
			if _, ok := marks["body."+noArr]; ok {
				return true
			}
		}
	}
	return false
}

func stringSlicesMatchBag(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	if len(a) == 1 {
		return a[0] == b[0]
	}
	counts := make(map[string]int, len(a))
	for _, s := range a {
		counts[s]++
	}
	for _, s := range b {
		n := counts[s]
		if n == 0 {
			return false
		}
		if n == 1 {
			delete(counts, s)
		} else {
			counts[s] = n - 1
		}
	}
	return len(counts) == 0
}

// learnedMarkRestCompare implements Rule 6 for a learned-marked field:
// it strips structured request-ID tokens (UUID, ULID, ObjectID, KSUID,
// 16..32-char hex ID) via dynamicval.StripStructuredIDs. When at least one
// value on either side carries both a structured ID and non-empty remaining
// text ("rest"), applies is true and equal reports whether the multisets of
// remaining rests match. When no value has a non-empty rest (no ID present, or
// only bare IDs with empty rest), applies is false so callers keep existing
// Rules 1 to 5 behaviour unchanged.
func learnedMarkRestCompare(liveVals, recVals []string) (applies bool, equal bool) {
	if len(liveVals) == 0 || len(recVals) == 0 {
		return false, false
	}
	hasCompound := false
	normalize := func(vs []string) []string {
		out := make([]string, len(vs))
		for i, v := range vs {
			rest, hadID := dynamicval.StripStructuredIDs(v)
			if hadID {
				if rest != "" {
					hasCompound = true
				}
				out[i] = rest
			} else {
				out[i] = strings.TrimSpace(v)
			}
		}
		return out
	}
	liveRests := normalize(liveVals)
	recRests := normalize(recVals)
	if !hasCompound {
		return false, false
	}
	return true, stringSlicesMatchBag(liveRests, recRests)
}

func stripRule6Rest(v string) string {
	if rest, hadID := dynamicval.StripStructuredIDs(v); hadID {
		return rest
	}
	return strings.TrimSpace(v)
}

// isEpochSecondsOrMillisRestPair reports whether recVal and liveVal are both
// valid Unix epoch seconds (10 digits, requiring recordedAt within 400 days)
// or Unix epoch milliseconds (13 digits in [2000-01-01..2100-01-01], and within
// 400 days of their own clocks when recordedAt is non-zero).
func isEpochSecondsOrMillisRestPair(recVal, liveVal string, recordedAt, now time.Time) bool {
	if len(recVal) != len(liveVal) || (len(recVal) != 10 && len(recVal) != 13) {
		return false
	}
	for i := 0; i < len(recVal); i++ {
		if recVal[i] < '0' || recVal[i] > '9' || liveVal[i] < '0' || liveVal[i] > '9' {
			return false
		}
	}
	const (
		minSec = 946684800  // 2000-01-01T00:00:00Z
		maxSec = 4102444800 // 2100-01-01T00:00:00Z
		maxWin = 400 * 24 * time.Hour
	)
	rn, err1 := strconv.ParseInt(recVal, 10, 64)
	ln, err2 := strconv.ParseInt(liveVal, 10, 64)
	if err1 != nil || err2 != nil {
		return false
	}
	var rt, lt time.Time
	if len(recVal) == 10 {
		if recordedAt.IsZero() || rn < minSec || rn > maxSec || ln < minSec || ln > maxSec {
			return false
		}
		rt = time.Unix(rn, 0).UTC()
		lt = time.Unix(ln, 0).UTC()
	} else {
		if rn < minSec*1000 || rn > maxSec*1000 || ln < minSec*1000 || ln > maxSec*1000 {
			return false
		}
		rt = time.UnixMilli(rn).UTC()
		lt = time.UnixMilli(ln).UTC()
	}
	if !recordedAt.IsZero() {
		if now.IsZero() {
			now = time.Now().UTC()
		}
		d1 := rt.Sub(recordedAt)
		if d1 < 0 {
			d1 = -d1
		}
		d2 := lt.Sub(now)
		if d2 < 0 {
			d2 = -d2
		}
		return d1 <= maxWin && d2 <= maxWin
	}
	return true
}

// isRule6RestExempt reports whether two differing Rule 6 rests (after
// stripping structured ID pieces) are exempt before they count as different:
// dates (DiffersOnlyByDate), times and epoch s/ms, measured values, numbers
// up to 4 digits, flags, and masked/delivered-fake places.
func isRule6RestExempt(
	field, recRest, liveRest string,
	fakes *mocknoise.DeliveredFakes,
	isMaskedPlace func(string) bool,
	recordedAt, now time.Time,
	mockReplay bool,
	clockPin *dynamicval.ClockZonePin,
) bool {
	if recRest == liveRest {
		return true
	}
	if IsLearnedMarkRule5Exempt(
		field, recRest, liveRest,
		fakes, isMaskedPlace,
		recordedAt, now, mockReplay, clockPin,
	) {
		return true
	}
	if recRest != "" && liveRest != "" && !mockReplay {
		opts := dynamicval.Options{
			RecordedAt:           recordedAt,
			Now:                  now,
			MockReplay:           mockReplay,
			ClockZonePin:         clockPin.Clone(),
			ClockZonePinReadOnly: true,
		}
		if dynamicval.DiffersOnlyByDate(recRest, liveRest, opts) {
			return true
		}
		if isEpochSecondsOrMillisRestPair(recRest, liveRest, recordedAt, now) {
			return true
		}
	}
	return false
}

// isUnmarkedDynamicValAccepted reports whether an unmarked field whose value
// differs between recorded and live is accepted by dynamicval (measured runtime
// value, date-only diff, epoch s/ms, timestamp, or -- when origin/known lookup
// is wired via DynamicValOptions -- a recognized app-minted ID/token), so Rules
// 1 to 6 treat it as equal rather than rejecting the recording. When no origin
// is wired (opts.IsKnownValue == nil && opts.RecordedAt.IsZero()), ID/token
// kinds are not blindly accepted so foreign customer UUIDs cannot slip past.
func isUnmarkedDynamicValAccepted(field, recVal, liveVal string, opts dynamicval.Options) bool {
	return isDynamicValAcceptedForLearnedMark(field, recVal, liveVal, opts, false)
}

func isDynamicValAcceptedForLearnedMark(field, recVal, liveVal string, opts dynamicval.Options, measuredOrTimeOnly bool) bool {
	if recVal == liveVal {
		return true
	}
	if opts.MockReplay || recVal == "" || liveVal == "" {
		return false
	}
	hasClockContext := !opts.RecordedAt.IsZero() || !opts.Now.IsZero()
	if (!measuredOrTimeOnly || hasClockContext) && dynamicval.DiffersOnlyByDate(recVal, liveVal, opts) {
		return true
	}
	verdict, kind, _ := dynamicval.MatchFieldValueVerdict(field, recVal, liveVal, opts)
	if verdict != dynamicval.VerdictDifferent {
		if kind == dynamicval.KindMeasured {
			return true
		}
		if kind == dynamicval.KindTimestamp && (!measuredOrTimeOnly || hasClockContext) {
			return true
		}
	}
	if !measuredOrTimeOnly && verdict == dynamicval.VerdictAppMinted && opts.IsKnownValue != nil {
		return true
	}
	if (!measuredOrTimeOnly || hasClockContext) && isEpochSecondsOrMillisRestPair(recVal, liveVal, opts.RecordedAt, opts.Now) {
		return true
	}
	return false
}

func unmarkedFieldAcceptedByDynamicVal(field string, recVals, liveVals []string, opts dynamicval.Options) bool {
	return unmarkedFieldMatchesDynamicVal(field, recVals, liveVals, opts, false)
}

func unmarkedFieldMatchesDynamicVal(field string, recVals, liveVals []string, opts dynamicval.Options, measuredOrTimeOnly bool) bool {
	if len(recVals) == 0 || len(recVals) != len(liveVals) {
		return false
	}
	if len(recVals) == 1 {
		return isDynamicValAcceptedForLearnedMark(field, recVals[0], liveVals[0], opts, measuredOrTimeOnly)
	}
	counts := make(map[string]int, len(recVals))
	for _, r := range recVals {
		counts[r]++
	}
	var remLive []string
	for _, l := range liveVals {
		if n := counts[l]; n > 0 {
			if n == 1 {
				delete(counts, l)
			} else {
				counts[l] = n - 1
			}
			continue
		}
		remLive = append(remLive, l)
	}
	var remRec []string
	for _, r := range recVals {
		if n := counts[r]; n > 0 {
			remRec = append(remRec, r)
			if n == 1 {
				delete(counts, r)
			} else {
				counts[r] = n - 1
			}
		}
	}
	if len(remRec) != len(remLive) {
		return false
	}
	for i := range remLive {
		if !isDynamicValAcceptedForLearnedMark(field, remRec[i], remLive[i], opts, measuredOrTimeOnly) {
			return false
		}
	}
	return true
}
