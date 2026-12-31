package integrations

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"hash"
	"math"
	"net/url"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/authid"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

const (
	maxMaskedFallbackFieldDistinct = dynamicval.DefaultRepeatValueMaxDistinct
	maxMaskedFallbackShapeBuckets  = 4096
)

// DeliveredFakesReader is an optional MockMemDb capability exposing the bounded
// set of fake personal-data values delivered to the currently open test by
// masked dependency answers. Every MockMemDb wrapper that forwards matching
// queries (heldScope, scopedMockDb) must forward it using its own test/worker
// scope so concurrent workers never observe each other's delivered fakes.
type DeliveredFakesReader interface {
	DeliveredPIIMaskedFakes() *mocknoise.DeliveredFakes
}

// DeliveredPIIMaskedFakes returns the open test's DeliveredFakes tracker, or
// nil when db does not expose one or no masked answer has been delivered to
// this test/worker scope.
func DeliveredPIIMaskedFakes(db MockMemDb) *mocknoise.DeliveredFakes {
	if db == nil {
		return nil
	}
	r, ok := db.(DeliveredFakesReader)
	if !ok {
		return nil
	}
	df := r.DeliveredPIIMaskedFakes()
	if df == nil || !df.HasAny() {
		return nil
	}
	return df
}

// ClearIDEntry represents a single (field, value) clear-text scalar extracted
// from a request (including array elements under canonical "[]" field keys).
type ClearIDEntry struct {
	Field string
	Value string
}

// SelectOwnMaskedShapeFallbackWithLookup implements the bounded masked-answer
// fallback after exact matching and delivered-fake diff matching miss, using an
// O(1) caller-supplied lookup function (such as a singleflight-shared set index)
// to test whether a clear-text value appears in this call shape:
//   - Runs ONLY inside an open test (never outside tests) and ONLY when at
//     least one masked answer has already been delivered to THIS test scope.
//   - Considers ONLY ownUnusedInOrder (the open test's own not-yet-used
//     recordings of the same call shape, in recorded order). Never returns a
//     recording belonging to another test or an already-used recording.
//   - Clear-text ID guard (no hardcoded field-name list):
//     1. For every non-empty (field, val) in liveClearIDs that is NOT itself a
//     delivered fake, if isRecordedInShape(field, val) is true (including on
//     another test's recording), then ONLY an own unused recording carrying
//     that exact (field, val) may be selected (literal-equal rows first, in
//     recorded order); otherwise the call is refused.
//     2. For a clear-text value recorded nowhere at its field in this shape
//     (isRecordedInShape == false) that is neither a delivered fake, nor a
//     cut/derived fragment of one (IsDerivedFromLiveFake), nor a moved clock
//     timestamp or measured runtime value: inspect the whole shape's recorded
//     values across the staged set (built once per set generation via
//     singleflight, never per call; incomplete scans never refuse). If the
//     shape's recorded values at that field repeat across recordings AND have
//     two or more distinct values (for example [A, A, B], own-m x5 plus 20
//     other customers elsewhere, or two repeating pods), refuse BEFORE any row
//     is taken. When every recording carries a different value (no repeats) or
//     all recordings share one single value, allow as before.
func SelectOwnMaskedShapeFallbackWithLookup(
	db MockMemDb,
	liveClearIDs []ClearIDEntry,
	ownUnusedInOrder []*models.Mock,
	isRecordedInShape func(field, val string) bool,
	extractClearIDs func(*models.Mock) []ClearIDEntry,
) (*models.Mock, bool) {
	return SelectOwnMaskedShapeFallbackWithJudge(
		db,
		liveClearIDs,
		ownUnusedInOrder,
		isRecordedInShape,
		extractClearIDs,
		nil,
	)
}

// SelectOwnMaskedShapeFallbackWithJudge is like
// SelectOwnMaskedShapeFallbackWithLookup and accepts an optional protocol
// judge callback (defaulting to exact equality when nil).
// A live value recorded in this shape (isRecordedInShape == true) prefers a
// literal-equal candidate first (in recorded order), falling back to a
// candidate where judge explicitly rules the pair VerdictAppMinted only when
// no literal-equal candidate exists.
func SelectOwnMaskedShapeFallbackWithJudge(
	db MockMemDb,
	liveClearIDs []ClearIDEntry,
	ownUnusedInOrder []*models.Mock,
	isRecordedInShape func(field, val string) bool,
	extractClearIDs func(*models.Mock) []ClearIDEntry,
	judge func(field, recVal, liveVal string) dynamicval.Verdict,
) (*models.Mock, bool) {
	return selectOwnMaskedShapeFallback(
		db,
		liveClearIDs,
		ownUnusedInOrder,
		nil,
		isRecordedInShape,
		extractClearIDs,
		judge,
	)
}

func isEligibleOwnUnusedMaskedCand(db MockMemDb, cand *models.Mock) bool {
	if cand == nil {
		return false
	}
	// Never select a start-up, outside-every-test, foreign-test, or
	// already-used recording: only the open test's own unused recordings
	// are eligible, each at most once.
	if IsOutsideEveryTestRecording(db, cand) || MappedToOtherTest(db, cand.Name) {
		return false
	}
	if o, ok := db.(TestOwner); ok && !o.OwnedByOpenTest(cand) {
		return false
	}
	return !IsRecordingUsed(db, cand)
}

func selectOwnMaskedShapeFallback(
	db MockMemDb,
	liveClearIDs []ClearIDEntry,
	ownUnusedInOrder []*models.Mock,
	shapeHintMocks []*models.Mock,
	isRecordedInShape func(field, val string) bool,
	extractClearIDs func(*models.Mock) []ClearIDEntry,
	judge func(field, recVal, liveVal string) dynamicval.Verdict,
) (*models.Mock, bool) {
	fakes := DeliveredPIIMaskedFakes(db)
	if fakes == nil || len(ownUnusedInOrder) == 0 {
		return nil, false
	}
	if IsOutsideTest(db) {
		return nil, false
	}

	var liveNonFake []ClearIDEntry
	if len(liveClearIDs) > 0 {
		for _, e := range liveClearIDs {
			if e.Field == "" || e.Value == "" {
				continue
			}
			if fakes.ContainsLiveFake(e.Value) || fakes.IsDerivedFromLiveFake(e.Value) {
				continue
			}
			liveNonFake = append(liveNonFake, e)
		}
	}

	var compoundEntries []ClearIDEntry
	if len(liveNonFake) > 0 {
		for _, e := range liveNonFake {
			if _, ok := compoundRestOf(e.Value); ok {
				compoundEntries = append(compoundEntries, e)
			}
		}
	}

	var rule5 *LearnedMarkRule5Lookup
	var rule5Built bool
	getRule5 := func() *LearnedMarkRule5Lookup {
		if rule5Built {
			return rule5
		}
		rule5Built = true
		if db == nil || extractClearIDs == nil {
			return nil
		}
		var kind models.Kind
		for _, m := range ownUnusedInOrder {
			if m != nil && m.Kind != "" {
				kind = m.Kind
				break
			}
		}
		hints := ownUnusedInOrder
		if len(shapeHintMocks) > 0 {
			hints = make([]*models.Mock, 0, len(ownUnusedInOrder)+len(shapeHintMocks))
			hints = append(hints, ownUnusedInOrder...)
			hints = append(hints, shapeHintMocks...)
		}
		rule5 = NewLearnedMarkRule5Lookup(db, kind, hints, extractClearIDs, fakes, nil)
		rule5.ensureWholeShapes()
		rule5.SetLiveEntries(liveClearIDs)
		return rule5
	}

	// Strict order invariant: if the open test still has an eligible unused
	// own recording whose readable values all equal the call's non-fake
	// readable values, serve it right away before asking "recorded nowhere"
	// or whole-shape unrecorded-value refusal.
	if len(liveNonFake) > 0 && extractClearIDs != nil {
		for _, cand := range ownUnusedInOrder {
			if !isEligibleOwnUnusedMaskedCand(db, cand) {
				continue
			}
			recEntries := extractClearIDs(cand)
			if literalOK, _ := clearIDEntriesMatchAll(recEntries, liveNonFake, nil); literalOK {
				return cand, true
			}
		}
		// Rule 6 compound rest match: if any live non-fake field mixes a
		// static identity with a structured request ID (e.g. "cust-a <uuid>"),
		// prefer an eligible unused own recording whose literal values and
		// compound rests all match liveNonFake before checking Case D or
		// falling through to unrelated own recordings. Skip when Rule 5 proves
		// the prefixed structured ID itself is a repeating customer ID
		// (Step 1 origin or Step 2 (a)-(c) on raw values).
		if len(compoundEntries) > 0 {
			for _, cand := range ownUnusedInOrder {
				if !isEligibleOwnUnusedMaskedCand(db, cand) {
					continue
				}
				recEntries := extractClearIDs(cand)
				if !clearIDEntriesMatchAllWithCompoundRest(recEntries, liveNonFake) {
					continue
				}
				if db != nil && clearIDEntriesRefusedByOpenCompoundRule(getRule5(), cand, recEntries, compoundEntries) {
					continue
				}
				return cand, true
			}
		}
	}

	var required []ClearIDEntry
	var unrecorded []ClearIDEntry
	if len(liveNonFake) > 0 && isRecordedInShape != nil {
		for _, e := range liveNonFake {
			if isRecordedInShape(e.Field, e.Value) {
				required = append(required, e)
			} else {
				unrecorded = append(unrecorded, e)
			}
		}
	}

	if len(unrecorded) > 0 && extractClearIDs != nil {
		if hasRefusedUnrecordedClearValue(
			db,
			fakes,
			liveNonFake,
			unrecorded,
			ownUnusedInOrder,
			shapeHintMocks,
			extractClearIDs,
			getRule5,
		) {
			return nil, false
		}
	}

	var compoundRefusedFields map[string]struct{}
	if extractClearIDs != nil && db == nil && len(compoundEntries) > 0 {
		compoundRefusedFields = refusedCompoundRestFields(
			db,
			compoundEntries,
			ownUnusedInOrder,
			shapeHintMocks,
			extractClearIDs,
		)
	}

	var nowClock time.Time
	var mockReplay bool
	var clockPin *dynamicval.ClockZonePin
	if len(compoundRefusedFields) > 0 {
		nowClock = AppClockNow(db, time.Now())
		mockReplay = MockReplaySession(db)
		clockPin = dynamicValClockZonePin(db).Clone()
	}

	needRecEntries := extractClearIDs != nil && (len(required) > 0 || len(compoundRefusedFields) > 0 || (db != nil && (len(unrecorded) > 0 || len(compoundEntries) > 0)))
	var judgeFallback *models.Mock
	for _, cand := range ownUnusedInOrder {
		if !isEligibleOwnUnusedMaskedCand(db, cand) {
			continue
		}
		var recEntries []ClearIDEntry
		if needRecEntries {
			if rule5Built && rule5 != nil {
				recEntries = rule5.extractCached(cand)
			} else {
				recEntries = extractClearIDs(cand)
			}
		}
		// When a store is present, skip any candidate for which RefusesField
		// refuses a live unrecorded value (e.g. two own recordings with
		// distinct inbound counterparts: cand1=cust-a->cust-b, cand2=cust-x->cust-y,
		// live cust-y must skip cand1 and take cand2).
		if db != nil && len(unrecorded) > 0 && extractClearIDs != nil {
			if clearIDEntriesRefusedByUnrecordedRule(getRule5, fakes, cand, recEntries, liveNonFake, unrecorded) {
				continue
			}
		}
		// Rule 6: when a store is present, route compound rest mismatches
		// through the shared RefusesField helper so Case D matches learned
		// marks and unmarked unclear values identically.
		if db != nil && len(compoundEntries) > 0 && extractClearIDs != nil {
			if clearIDEntriesRefusedByOpenCompoundRule(getRule5(), cand, recEntries, compoundEntries) {
				continue
			}
		} else if len(compoundRefusedFields) > 0 && extractClearIDs != nil {
			recTime := mockRecordedTime(cand)
			exemptRest := func(field, recRest, liveRest string) bool {
				return isRule6RestExempt(field, recRest, liveRest, fakes, nil, recTime, nowClock, mockReplay, clockPin)
			}
			if !clearIDEntriesMatchSelectedCompoundRests(recEntries, compoundEntries, compoundRefusedFields, exemptRest) {
				continue
			}
		}
		if len(required) == 0 || extractClearIDs == nil {
			return cand, true
		}
		literalOK, judgeOK := clearIDEntriesMatchAll(recEntries, required, judge)
		if literalOK {
			return cand, true
		}
		if judgeOK && judgeFallback == nil {
			judgeFallback = cand
		}
	}
	if judgeFallback != nil {
		return judgeFallback, true
	}
	return nil, false
}

// earliestValEntry stores the earliest usable recording timestamp (UnixNano,
// zero pointers) for a field value hash that appeared at least twice across
// the set. Unique-per-recording values (count == 1) are dropped at summary
// build time so high-cardinality UUID/nonce fields retain 0 bytes.
type earliestValEntry struct {
	h  maskedValueHash
	ts int64
}

// pauseValEntry stores one distinct value hash observed across pause/test
// buckets along with whether it appeared in 2+ distinct buckets, whether it
// still counts as repeating for bare-receipt writes after single-job
// cross-pause easing, and its earliest chronological bucket ID (zero pointers).
type pauseValEntry struct {
	h         maskedValueHash
	minBucket int64
	multi     bool
	bareMulti bool
}

const (
	maskedFieldHasFlag uint8 = 1 << iota
	maskedFieldHasShortNum
	maskedFieldHasBareID
	maskedFieldHasPodSuffix
	maskedFieldHasDateOrMeas
)

// maskedFieldSummary is the compact, immutable per-field summary retained in
// the per-(store, setGen, kind) whole-shape cache after the single set-wide
// scan finishes and temporary hash maps are discarded.
type maskedFieldSummary struct {
	earliestSorted        []earliestValEntry
	pauseVals             []pauseValEntry
	multiDistinct         bool
	hasRepeat             bool
	hasRecordedPiece      bool
	appMadePerStart       bool
	incomplete            bool
	earliestIncomplete    bool
	pauseShouldRefuse     bool
	barePauseShouldRefuse bool
	pauseValsComplete     bool
	pauseValsChrono       bool
	hasMissingField       bool
	noDedup               bool
	exemptKinds           uint8
}

// isTrivialFieldSummary reports whether s cannot cause a refusal or incomplete
// decision in any Rule 5 / Step 2 / Case D caller and therefore can be omitted
// from wholeShapeSummaryIndex.nonTrivial while keeping the shape in knownShapes.
// When hasRecordedPiece and appMadePerStart are both set, keep the entry so a
// stripped app-made rest cannot lose its appMadePerStart exemption before a
// non-trivial raw-prefixed companion field. When noDedup is set, keep the entry
// so open-test own-shape summaries inherit noDedup from earlier tests or pauses.
func isTrivialFieldSummary(s maskedFieldSummary) bool {
	if s.noDedup || s.incomplete || s.earliestIncomplete || s.pauseShouldRefuse || s.barePauseShouldRefuse ||
		len(s.earliestSorted) > 0 || len(s.pauseVals) > 0 {
		return false
	}
	if s.shouldRefuse() || s.shouldRefuseCompoundRest() {
		return false
	}
	if s.appMadePerStart && s.hasRecordedPiece {
		return false
	}
	return true
}

// fieldEntryDisablesDedup is the single predicate every shape-dedup path asks
// (whole-set, pause, earlier-test, and open-test own mocks; empty and non-empty
// values alike) before collapsing byte-identical requests to count 1:
// a WHO field, a WHO-prefixed value (e.g. cust-1.corp.internal), or a place
// masked as personal data is never counted once.
func fieldEntryDisablesDedup(field, value string, mayMaskPersonalData func(field, value string) bool) bool {
	if mocknoise.IsWHOField(field) {
		return true
	}
	if value != "" && mocknoise.IsWHOValuePrefix(value) {
		return true
	}
	if mayMaskPersonalData != nil && mayMaskPersonalData(field, value) {
		return true
	}
	return false
}

const maxShapeNoDedupPlaces = 64

// noDedupSamePlace reports whether two field spellings (with or without
// rawPrefixedIDFieldPrefix) may refer to the same request place, delegating
// solely to mocknoise.MaybeSamePlace with no local alias table.
func noDedupSamePlace(a, b string) bool {
	pa := strings.TrimPrefix(a, rawPrefixedIDFieldPrefix)
	pb := strings.TrimPrefix(b, rawPrefixedIDFieldPrefix)
	if pa == "" || pb == "" {
		return false
	}
	return mocknoise.MaybeSamePlace(pa, pb) || mocknoise.MaybeSamePlace(pb, pa)
}

func appendUniqueNoDedupPlace(dst []string, rawField string) []string {
	place := strings.TrimPrefix(rawField, rawPrefixedIDFieldPrefix)
	if place == "" {
		return dst
	}
	if len(dst) == 1 && dst[0] == "*" {
		return dst
	}
	for _, existing := range dst {
		if existing == place {
			return dst
		}
	}
	if len(dst) >= maxShapeNoDedupPlaces {
		return []string{"*"}
	}
	return append(dst, place)
}

// wholeShapeFieldDisablesDedup reports whether the whole-set or in-memory shape
// index recorded any noDedup place in shapeKey that may refer to the same place
// as field (via mocknoise.MaybeSamePlace).
func wholeShapeFieldDisablesDedup(whole *wholeShapeSummaryIndex, shapeKey, field string) bool {
	if whole == nil || shapeKey == "" || field == "" || len(whole.noDedupPlaces) == 0 {
		return false
	}
	sh := hashMaskedFieldValue(shapeKey)
	lo, hi := 0, len(whole.noDedupPlaces)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		mh := whole.noDedupPlaces[mid].shapeHash
		if mh.hi < sh.hi || (mh.hi == sh.hi && mh.lo < sh.lo) {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	for i := lo; i < len(whole.noDedupPlaces) && whole.noDedupPlaces[i].shapeHash == sh; i++ {
		if noDedupSamePlace(whole.noDedupPlaces[i].place, field) {
			return true
		}
	}
	return false
}

func maskedValueHashLess(a, b maskedValueHash) bool {
	if a.hi != b.hi {
		return a.hi < b.hi
	}
	return a.lo < b.lo
}

func sortMaskedValueHashes(s []maskedValueHash) {
	if len(s) <= 1 {
		return
	}
	sort.Slice(s, func(i, j int) bool {
		return maskedValueHashLess(s[i], s[j])
	})
}

func compactSortedMaskedValueHashes(s []maskedValueHash) []maskedValueHash {
	if len(s) == 0 {
		return nil
	}
	sortMaskedValueHashes(s)
	n := 1
	for i := 1; i < len(s); i++ {
		if s[i] != s[n-1] {
			s[n] = s[i]
			n++
		}
	}
	out := make([]maskedValueHash, n)
	copy(out, s[:n])
	return out
}

func hashInSortedSlice(h maskedValueHash, sorted []maskedValueHash) bool {
	lo, hi := 0, len(sorted)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		mh := sorted[mid]
		if mh.hi < h.hi || (mh.hi == h.hi && mh.lo < h.lo) {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo < len(sorted) && sorted[lo] == h
}

type compactFieldSummaryEntry struct {
	shapeHash maskedValueHash
	fieldHash maskedValueHash
	sum       maskedFieldSummary
}

type wholeShapeFieldView struct {
	entries []compactFieldSummaryEntry
}

func (v wholeShapeFieldView) lookup(field string) (maskedFieldSummary, bool) {
	if len(v.entries) == 0 || field == "" {
		return maskedFieldSummary{}, false
	}
	h := hashMaskedFieldValue(field)
	lo, hi := 0, len(v.entries)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		eh := v.entries[mid].fieldHash
		if eh.hi < h.hi || (eh.hi == h.hi && eh.lo < h.lo) {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < len(v.entries) && v.entries[lo].fieldHash == h {
		return v.entries[lo].sum, true
	}
	return maskedFieldSummary{}, false
}

type compactNoDedupPlace struct {
	shapeHash maskedValueHash
	place     string
}

// wholeShapeSummaryIndex is the compact, map-free, hash-keyed per-(store,
// setGen, kind) repeat summary retained after the single set-wide scan
// finishes. Neither raw shapeKey strings, field-name strings, nor mock-name
// strings are retained in nonTrivial: known shapes and visited mock names are
// stored as sorted 128-bit maskedValueHash slices (16 bytes/entry, pointer-free
// for GC), non-trivial field summaries are stored in a single flat sorted slice
// keyed by (shapeHash, fieldHash) with zero Go map overhead, and noDedupPlaces
// holds only the bounded (<=64/shape) field-path strings marked noDedup so
// open-test summaries can ask mocknoise.MaybeSamePlace without raw values.
type wholeShapeSummaryIndex struct {
	knownShapes   []maskedValueHash
	visitedNames  []maskedValueHash
	nonTrivial    []compactFieldSummaryEntry
	noDedupPlaces []compactNoDedupPlace
}

func (idx *wholeShapeSummaryIndex) shapeCount() int {
	if idx == nil {
		return 0
	}
	return len(idx.knownShapes)
}

func (idx *wholeShapeSummaryIndex) lookup(shapeKey string) (wholeShapeFieldView, bool) {
	if idx == nil || shapeKey == "" || len(idx.knownShapes) == 0 {
		return wholeShapeFieldView{}, false
	}
	sh := hashMaskedFieldValue(shapeKey)
	if !hashInSortedSlice(sh, idx.knownShapes) {
		return wholeShapeFieldView{}, false
	}
	if len(idx.nonTrivial) == 0 {
		return wholeShapeFieldView{}, true
	}
	lo, hi := 0, len(idx.nonTrivial)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		mh := idx.nonTrivial[mid].shapeHash
		if mh.hi < sh.hi || (mh.hi == sh.hi && mh.lo < sh.lo) {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo >= len(idx.nonTrivial) || idx.nonTrivial[lo].shapeHash != sh {
		return wholeShapeFieldView{}, true
	}
	end := lo + 1
	for end < len(idx.nonTrivial) && idx.nonTrivial[end].shapeHash == sh {
		end++
	}
	return wholeShapeFieldView{entries: idx.nonTrivial[lo:end]}, true
}

func (idx *wholeShapeSummaryIndex) wasVisited(mockName string) bool {
	if idx == nil || mockName == "" || len(idx.visitedNames) == 0 {
		return false
	}
	return hashInSortedSlice(hashMaskedFieldValue(mockName), idx.visitedNames)
}

func finalizeWholeShapeSummaryIndex(
	builders map[maskedValueHash]map[string]*maskedFieldRepeatTracker,
	visited []maskedValueHash,
) *wholeShapeSummaryIndex {
	return finalizeWholeShapeSummaryIndexWithCounts(builders, nil, nil, false, visited)
}

func propagateNoDedupAcrossTrackers(ft map[string]*maskedFieldRepeatTracker) []string {
	var shapeNoDedup []string
	for field, tr := range ft {
		if tr.noDedup {
			shapeNoDedup = appendUniqueNoDedupPlace(shapeNoDedup, field)
		}
	}
	if len(shapeNoDedup) > 0 {
		for field, tr := range ft {
			if tr.noDedup {
				continue
			}
			for _, nd := range shapeNoDedup {
				if noDedupSamePlace(nd, field) {
					tr.markNoDedup()
					break
				}
			}
		}
	}
	return shapeNoDedup
}

func finalizeWholeShapeSummaryIndexWithCounts(
	builders map[maskedValueHash]map[string]*maskedFieldRepeatTracker,
	shapeMockCounts map[maskedValueHash]int,
	shapeHasMaskMeta map[maskedValueHash]bool,
	disableShapeWide bool,
	visited []maskedValueHash,
) *wholeShapeSummaryIndex {
	var knownShapes []maskedValueHash
	if len(builders) > 0 {
		knownShapes = make([]maskedValueHash, 0, len(builders))
	}
	var nonTrivial []compactFieldSummaryEntry
	var noDedupPlaces []compactNoDedupPlace
	for sh, ft := range builders {
		knownShapes = append(knownShapes, sh)
		totalInShape := shapeMockCounts[sh]
		shapeMasked := shapeHasMaskMeta[sh]
		shapeNoDedup := propagateNoDedupAcrossTrackers(ft)
		for _, nd := range shapeNoDedup {
			noDedupPlaces = append(noDedupPlaces, compactNoDedupPlace{
				shapeHash: sh,
				place:     nd,
			})
		}
		var aliased map[string]struct{}
		if len(ft) > 1 {
			for field := range ft {
				for _, alt := range normalizedLearnedFieldNames(field) {
					if alt == field {
						continue
					}
					if _, exists := ft[alt]; exists {
						if aliased == nil {
							aliased = make(map[string]struct{}, 4)
						}
						aliased[field] = struct{}{}
						aliased[alt] = struct{}{}
					}
				}
			}
		}
		for field, tr := range ft {
			sum := tr.summary()
			if totalInShape > 0 && tr.mockCount < totalInShape {
				sum.hasMissingField = true
			}
			if disableShapeWide || (shapeMasked && totalInShape > 0 && tr.mockCount < totalInShape) {
				sum.pauseValsComplete = false
				sum.pauseValsChrono = false
			}
			if isTrivialFieldSummary(sum) {
				if _, keepAlias := aliased[field]; !keepAlias {
					continue
				}
			}
			nonTrivial = append(nonTrivial, compactFieldSummaryEntry{
				shapeHash: sh,
				fieldHash: hashMaskedFieldValue(field),
				sum:       sum,
			})
		}
	}
	sortMaskedValueHashes(knownShapes)
	if len(nonTrivial) > 1 {
		sort.Slice(nonTrivial, func(i, j int) bool {
			if nonTrivial[i].shapeHash != nonTrivial[j].shapeHash {
				return maskedValueHashLess(nonTrivial[i].shapeHash, nonTrivial[j].shapeHash)
			}
			return maskedValueHashLess(nonTrivial[i].fieldHash, nonTrivial[j].fieldHash)
		})
	}
	if len(nonTrivial) > 0 && cap(nonTrivial) > len(nonTrivial) {
		trimmed := make([]compactFieldSummaryEntry, len(nonTrivial))
		copy(trimmed, nonTrivial)
		nonTrivial = trimmed
	}
	if len(noDedupPlaces) > 1 {
		sort.Slice(noDedupPlaces, func(i, j int) bool {
			if noDedupPlaces[i].shapeHash != noDedupPlaces[j].shapeHash {
				return maskedValueHashLess(noDedupPlaces[i].shapeHash, noDedupPlaces[j].shapeHash)
			}
			return noDedupPlaces[i].place < noDedupPlaces[j].place
		})
	}
	if len(noDedupPlaces) > 0 && cap(noDedupPlaces) > len(noDedupPlaces) {
		trimmed := make([]compactNoDedupPlace, len(noDedupPlaces))
		copy(trimmed, noDedupPlaces)
		noDedupPlaces = trimmed
	}
	return &wholeShapeSummaryIndex{
		knownShapes:   knownShapes,
		visitedNames:  compactSortedMaskedValueHashes(visited),
		nonTrivial:    nonTrivial,
		noDedupPlaces: noDedupPlaces,
	}
}

func (s maskedFieldSummary) lookupPauseVal(h maskedValueHash) (pauseValEntry, bool) {
	lo, hi := 0, len(s.pauseVals)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		ph := s.pauseVals[mid].h
		if ph.hi < h.hi || (ph.hi == h.hi && ph.lo < h.lo) {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < len(s.pauseVals) && s.pauseVals[lo].h == h {
		return s.pauseVals[lo], true
	}
	return pauseValEntry{}, false
}

func liveStatHashForField(liveVal string, isRaw bool) maskedValueHash {
	rawTrimmed := strings.TrimSpace(liveVal)
	if isRaw {
		return hashMaskedFieldValue(rawTrimmed)
	}
	if rest, hadID, _ := dynamicval.StripStructuredIDsClassified(liveVal); hadID && rest != "" {
		return hashMaskedFieldValue(rest)
	}
	return hashMaskedFieldValue(rawTrimmed)
}

// provesLiveAbsent reports whether this summary proves that no visible
// recording (in any bucket at or before curBucket, or anywhere in the shape
// when hasCurBucket is false) carries liveVal at this field.
func (s maskedFieldSummary) provesLiveAbsent(liveVal string, isRaw bool, curBucket int64, hasCurBucket bool) bool {
	if !s.pauseValsComplete || s.incomplete || !s.pauseShouldRefuse || liveVal == "" {
		return false
	}
	h := liveStatHashForField(liveVal, isRaw)
	ent, found := s.lookupPauseVal(h)
	if !found {
		return true
	}
	return hasCurBucket && s.pauseValsChrono && ent.minBucket > curBucket
}

func (s maskedFieldSummary) lookupEarliestNano(h maskedValueHash) (int64, bool) {
	lo, hi := 0, len(s.earliestSorted)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		eh := s.earliestSorted[mid].h
		if eh.hi < h.hi || (eh.hi == h.hi && eh.lo < h.lo) {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < len(s.earliestSorted) && s.earliestSorted[lo].h == h {
		return s.earliestSorted[lo].ts, true
	}
	return 0, false
}

func (s maskedFieldSummary) shouldRefuse() bool {
	return !s.incomplete && s.multiDistinct && s.hasRepeat
}

func (s maskedFieldSummary) shouldRefuseCompoundRest() bool {
	return !s.incomplete && s.hasRecordedPiece && s.multiDistinct
}

type maskedValueHash struct {
	hi uint64
	lo uint64
}

func hashMaskedFieldValue(s string) maskedValueHash {
	const (
		fnvOffset64 uint64 = 14695981039346656037
		fnvPrime64  uint64 = 10995981039346656037
		altOffset64 uint64 = 0x9e3779b97f4a7c15
	)
	hi := fnvOffset64
	lo := altOffset64 ^ uint64(len(s))
	for i := 0; i < len(s); i++ {
		hi ^= uint64(s[i])
		hi *= fnvPrime64
		lo ^= uint64(s[len(s)-1-i])
		lo *= fnvPrime64
	}
	return maskedValueHash{hi: hi, lo: lo}
}

// maskedFieldTestAgg tracks values observed for one (shape, field, test) so
// writing the same app-made ID twice inside a single test counts as one
// occurrence across the set while a single test containing [u1, u1, u2] still
// flags a repeating multi-value slot.
type maskedFieldTestAgg struct {
	hasFirst  bool
	firstKey  maskedValueHash
	hasRepeat bool
	multi     bool
	distinct  map[maskedValueHash]struct{}
}

func (a *maskedFieldTestAgg) observe(k maskedValueHash) bool {
	if !a.hasFirst {
		a.hasFirst = true
		a.firstKey = k
		return true
	}
	if a.distinct == nil {
		if k == a.firstKey {
			a.hasRepeat = true
			return true
		}
		a.distinct = make(map[maskedValueHash]struct{}, 4)
		a.distinct[a.firstKey] = struct{}{}
		a.distinct[k] = struct{}{}
		a.multi = true
		return true
	}
	if _, seen := a.distinct[k]; seen {
		a.hasRepeat = true
		return true
	}
	if len(a.distinct) >= maxMaskedFallbackFieldDistinct {
		return false
	}
	a.distinct[k] = struct{}{}
	return true
}

type maskedFieldSimpleCounts struct {
	hasFirst   bool
	firstKey   maskedValueHash
	firstCount uint8
	hasRepeat  bool
	multi      bool
	overflow   bool
	counts     map[maskedValueHash]uint8
}

func (c *maskedFieldSimpleCounts) observe(k maskedValueHash) {
	if !c.hasFirst {
		c.hasFirst = true
		c.firstKey = k
		c.firstCount = 1
		return
	}
	if c.counts == nil {
		if k == c.firstKey {
			if c.firstCount == 1 {
				c.firstCount = 2
				c.hasRepeat = true
			}
			return
		}
		c.counts = make(map[maskedValueHash]uint8, 4)
		c.counts[c.firstKey] = c.firstCount
		c.counts[k] = 1
		c.multi = true
		return
	}
	switch c.counts[k] {
	case 0:
		if len(c.counts) < maxMaskedFallbackFieldDistinct {
			c.counts[k] = 1
		} else {
			c.overflow = true
		}
	case 1:
		c.counts[k] = 2
		c.hasRepeat = true
	}
}

func (c *maskedFieldSimpleCounts) repeatValueKind(answerHasData bool) dynamicval.RepeatValueKind {
	if c.overflow {
		return dynamicval.RepeatValueUnclassified
	}
	if !c.hasFirst {
		return dynamicval.RepeatValueUnclassified
	}
	if c.counts == nil {
		total := int(c.firstCount)
		repeated := 0
		if c.firstCount >= 2 {
			repeated = 1
		}
		return dynamicval.ClassifyRepeatValueSummary(total, 1, repeated, answerHasData)
	}
	distinct := len(c.counts)
	total := 0
	repeated := 0
	for _, cnt := range c.counts {
		total += int(cnt)
		if cnt >= 2 {
			repeated++
		}
	}
	return dynamicval.ClassifyRepeatValueSummary(total, distinct, repeated, answerHasData)
}

func (c *maskedFieldSimpleCounts) summary() maskedFieldSummary {
	if c.overflow {
		return maskedFieldSummary{incomplete: true}
	}
	return maskedFieldSummary{
		multiDistinct: c.multi,
		hasRepeat:     c.hasRepeat,
	}
}

// maskedFieldRepeatTracker streams values across recordings of one shape field
// without retaining raw strings, performing zero heap allocations when all
// recordings carry a single value and capping distinct keys at
// maxMaskedFallbackFieldDistinct (setting overflow -> incomplete so the guard
// never refuses on capped/incomplete sets).
type earliestValTrackerEntry struct {
	ts    int64
	multi bool
}

const (
	maxJobSpanPauses = 3
	maxJobSpanRests  = 6
)

// bucketValTrackerEntry stays compact (16 bytes) for every observed value of
// every field; optional cross-pause single-job span state lives in the lazy
// bucketSpan map only for eligible scheduled-pause values.
type bucketValTrackerEntry struct {
	firstBucket int64
	minBucket   int32
	multi       bool
	bareMulti   bool
}

type jobSpanTrackerEntry struct {
	pauseCount uint8
	restCount  uint8
	pauses     [maxJobSpanPauses]int64
	rests      [maxJobSpanRests]maskedValueHash
}

type maskedFieldEarliestTracker struct {
	hasFirst   bool
	incomplete bool
	firstKey   maskedValueHash
	firstEntry earliestValTrackerEntry
	byVal      map[maskedValueHash]earliestValTrackerEntry
}

func (e *maskedFieldEarliestTracker) observe(k maskedValueHash, ts time.Time, countDuplicate bool) {
	if e.incomplete {
		return
	}
	if ts.IsZero() {
		if countDuplicate {
			if e.byVal != nil {
				if prev, ok := e.byVal[k]; ok && !prev.multi {
					prev.multi = true
					e.byVal[k] = prev
				}
			} else if e.hasFirst && e.firstKey == k && !e.firstEntry.multi {
				e.firstEntry.multi = true
			}
		}
		return
	}
	ns := ts.UnixNano()
	if !e.hasFirst {
		e.hasFirst = true
		e.firstKey = k
		e.firstEntry = earliestValTrackerEntry{ts: ns}
		return
	}
	if e.byVal == nil {
		if e.firstKey == k {
			if countDuplicate {
				e.firstEntry.multi = true
			}
			if ns < e.firstEntry.ts {
				e.firstEntry.ts = ns
			}
			return
		}
		e.byVal = make(map[maskedValueHash]earliestValTrackerEntry, 4)
		e.byVal[e.firstKey] = e.firstEntry
		e.byVal[k] = earliestValTrackerEntry{ts: ns}
		return
	}
	if prev, ok := e.byVal[k]; ok {
		if countDuplicate {
			prev.multi = true
		}
		if ns < prev.ts {
			prev.ts = ns
		}
		e.byVal[k] = prev
		return
	}
	if len(e.byVal) >= maxMaskedFallbackFieldDistinct {
		e.incomplete = true
		e.byVal = nil
		return
	}
	e.byVal[k] = earliestValTrackerEntry{ts: ns}
}

type maskedFieldRepeatTracker struct {
	raw                   maskedFieldSimpleCounts
	overflow              bool
	hasRecordedPiece      bool
	hasUnbucketed         bool
	hasNonChronoBucket    bool
	hasMaskedObs          bool
	exemptKinds           uint8
	mockCount             int
	earliest              maskedFieldEarliestTracker
	bucketByVal           map[maskedValueHash]bucketValTrackerEntry
	bucketSpan            map[maskedValueHash]jobSpanTrackerEntry
	crossBucketMulti      bool
	crossBucketRepeat     bool
	crossBucketBareRepeat bool
	crossBucketIncomplete bool

	// App-made identifier tracking (when every observed value satisfies
	// IsAppMadePerStartValue):
	//   - Byte-identical requests (same full request hash) are counted ONCE so
	//     repeating background polls do not make a per-request ID field look
	//     like a repeating customer identifier in dedupApp, dedupEarliest, or
	//     dedupBucket.
	//   - When test ownership is known, multiple writes of one app-made ID
	//     within a single-value test count as one occurrence across the set.
	hasNonAppValue             bool
	noDedup                    bool
	hasFirstReqHash            bool
	firstReqHash               maskedValueHash
	seenReqHashes              map[maskedValueHash]struct{}
	dedupApp                   maskedFieldSimpleCounts
	dedupEarliest              maskedFieldEarliestTracker
	dedupBucketByVal           map[maskedValueHash]bucketValTrackerEntry
	dedupBucketSpan            map[maskedValueHash]jobSpanTrackerEntry
	dedupCrossBucketMulti      bool
	dedupCrossBucketRepeat     bool
	dedupCrossBucketBareRepeat bool
	dedupCrossBucketIncomplete bool
	hasOwnedObs                bool
	perTest                    map[string]*maskedFieldTestAgg
	unownedAppKeys             []maskedValueHash
}

func (t *maskedFieldRepeatTracker) markReqHashSeen(reqHash maskedValueHash) bool {
	if !t.hasFirstReqHash {
		t.hasFirstReqHash = true
		t.firstReqHash = reqHash
		return false
	}
	if t.seenReqHashes == nil {
		if reqHash == t.firstReqHash {
			return true
		}
		t.seenReqHashes = make(map[maskedValueHash]struct{}, 4)
		t.seenReqHashes[t.firstReqHash] = struct{}{}
		t.seenReqHashes[reqHash] = struct{}{}
		return false
	}
	if _, dup := t.seenReqHashes[reqHash]; dup {
		return true
	}
	if len(t.seenReqHashes) < maxMaskedFallbackFieldDistinct {
		t.seenReqHashes[reqHash] = struct{}{}
		return false
	}
	t.overflow = true
	return false
}

func (t *maskedFieldRepeatTracker) clearDedupState() {
	t.overflow = false
	t.hasFirstReqHash = false
	t.firstReqHash = maskedValueHash{}
	t.hasOwnedObs = false
	t.perTest = nil
	t.unownedAppKeys = nil
	t.seenReqHashes = nil
	t.dedupApp = maskedFieldSimpleCounts{}
	t.dedupEarliest = maskedFieldEarliestTracker{}
	t.dedupBucketByVal = nil
	t.dedupBucketSpan = nil
	t.dedupCrossBucketMulti = false
	t.dedupCrossBucketRepeat = false
	t.dedupCrossBucketBareRepeat = false
	t.dedupCrossBucketIncomplete = false
}

func (t *maskedFieldRepeatTracker) markNoDedup() {
	if t.noDedup {
		return
	}
	t.noDedup = true
	t.clearDedupState()
}

func (t *maskedFieldRepeatTracker) observeWithOwnerAndDedup(k maskedValueHash, isAppMade bool, ownerTest string, skipAppMade bool) {
	t.raw.observe(k)

	if !isAppMade {
		t.hasNonAppValue = true
		t.clearDedupState()
		return
	}
	if t.hasNonAppValue || t.noDedup || t.overflow || t.raw.overflow || skipAppMade {
		return
	}
	t.dedupApp.observe(k)
	if t.dedupApp.overflow {
		t.overflow = true
		return
	}
	if ownerTest == "" {
		if len(t.unownedAppKeys) < maxMaskedFallbackFieldDistinct {
			t.unownedAppKeys = append(t.unownedAppKeys, k)
		} else {
			t.overflow = true
		}
		return
	}
	t.hasOwnedObs = true
	if t.perTest == nil {
		t.perTest = make(map[string]*maskedFieldTestAgg, 4)
	}
	agg := t.perTest[ownerTest]
	if agg == nil {
		if len(t.perTest) >= maxMaskedFallbackFieldDistinct {
			t.overflow = true
			return
		}
		agg = &maskedFieldTestAgg{}
		t.perTest[ownerTest] = agg
	}
	if !agg.observe(k) {
		t.overflow = true
	}
}

func (t *maskedFieldRepeatTracker) observeEarliestTime(k maskedValueHash, ts time.Time, isAppMade, skipAppMade bool) {
	t.earliest.observe(k, ts, true)
	if isAppMade && !t.hasNonAppValue && !t.noDedup {
		t.dedupEarliest.observe(k, ts, !skipAppMade)
	}
}

// isScheduledPauseBucket reports whether bucketID is a scheduled pause between
// tests (odd bucket >= 3 assigned by pauseOrTestBucketForMock). App start (1),
// test buckets (even >= 2), and unscheduled buckets (<= 0) all return false.
func isScheduledPauseBucket(bucketID int64) bool {
	return bucketID >= 3 && bucketID%2 == 1
}

func observeBucketMap(
	byVal *map[maskedValueHash]bucketValTrackerEntry,
	spanByVal *map[maskedValueHash]jobSpanTrackerEntry,
	multi *bool,
	repeat *bool,
	bareRepeat *bool,
	incomplete *bool,
	hasUnbucketed *bool,
	hasNonChrono *bool,
	bucketID int64,
	k maskedValueHash,
	spanEligible bool,
	restHash maskedValueHash,
	hasClearRest bool,
) {
	if bucketID == 0 {
		*hasUnbucketed = true
		return
	}
	if bucketID < 0 || bucketID > math.MaxInt32 {
		*hasNonChrono = true
	}
	if *incomplete {
		return
	}
	if *byVal == nil {
		*byVal = make(map[maskedValueHash]bucketValTrackerEntry, 4)
	}
	if prev, seen := (*byVal)[k]; seen {
		changed := false
		if !prev.multi && prev.firstBucket != bucketID {
			prev.multi = true
			*repeat = true
			changed = true
		}
		if bucketID > 0 && bucketID <= math.MaxInt32 {
			b32 := int32(bucketID)
			if prev.minBucket <= 0 || b32 < prev.minBucket {
				prev.minBucket = b32
				changed = true
			}
		}
		sp, active := (*spanByVal)[k]
		if active {
			disqual := false
			if !spanEligible || !hasClearRest || !isScheduledPauseBucket(bucketID) {
				disqual = true
			} else {
				foundPause := false
				for i := uint8(0); i < sp.pauseCount; i++ {
					if sp.pauses[i] == bucketID {
						foundPause = true
						break
					}
				}
				if !foundPause {
					if int(sp.pauseCount) < len(sp.pauses) {
						sp.pauses[sp.pauseCount] = bucketID
						sp.pauseCount++
					} else {
						disqual = true
					}
				}
				if !disqual {
					dupRest := false
					for i := uint8(0); i < sp.restCount; i++ {
						if sp.rests[i] == restHash {
							dupRest = true
							break
						}
					}
					if dupRest || int(sp.restCount) >= len(sp.rests) {
						disqual = true
					} else {
						sp.rests[sp.restCount] = restHash
						sp.restCount++
					}
				}
			}
			if disqual {
				delete(*spanByVal, k)
				active = false
			} else {
				(*spanByVal)[k] = sp
			}
		}
		if prev.multi && !active && !prev.bareMulti {
			prev.bareMulti = true
			*bareRepeat = true
			changed = true
		}
		if changed {
			(*byVal)[k] = prev
		}
		return
	}
	if len(*byVal) >= maxMaskedFallbackFieldDistinct {
		*incomplete = true
		*byVal = nil
		*spanByVal = nil
		return
	}
	var minB int32
	if bucketID > 0 && bucketID <= math.MaxInt32 {
		minB = int32(bucketID)
	}
	(*byVal)[k] = bucketValTrackerEntry{firstBucket: bucketID, minBucket: minB}
	if spanEligible && hasClearRest && isScheduledPauseBucket(bucketID) {
		if *spanByVal == nil {
			*spanByVal = make(map[maskedValueHash]jobSpanTrackerEntry, 4)
		}
		var sp jobSpanTrackerEntry
		sp.pauses[0] = bucketID
		sp.pauseCount = 1
		sp.rests[0] = restHash
		sp.restCount = 1
		(*spanByVal)[k] = sp
	}
	if len(*byVal) >= 2 {
		*multi = true
	}
}

// needsBucketSpanRest reports whether at least one cross-bucket map on t can
// still consume a clear-rest hash for key k (not overflowed/incomplete and not
// already disqualified for k). Avoids computing masks, classifiers, and hashes
// past maxMaskedFallbackFieldDistinct or after a value is already disqualified.
func (t *maskedFieldRepeatTracker) needsBucketSpanRest(k maskedValueHash, isAppMade, skipAppMade bool) bool {
	if !t.crossBucketIncomplete {
		if _, seen := t.bucketByVal[k]; !seen {
			return true
		}
		if _, active := t.bucketSpan[k]; active {
			return true
		}
	}
	if isAppMade && !t.hasNonAppValue && !t.noDedup && !skipAppMade && !t.dedupCrossBucketIncomplete {
		if _, seen := t.dedupBucketByVal[k]; !seen {
			return true
		}
		if _, active := t.dedupBucketSpan[k]; active {
			return true
		}
	}
	return false
}

func (t *maskedFieldRepeatTracker) observeBucket(
	bucketID int64,
	k maskedValueHash,
	isAppMade, skipAppMade bool,
	spanEligible bool,
	restHash maskedValueHash,
	hasClearRest bool,
) {
	observeBucketMap(&t.bucketByVal, &t.bucketSpan, &t.crossBucketMulti, &t.crossBucketRepeat, &t.crossBucketBareRepeat, &t.crossBucketIncomplete, &t.hasUnbucketed, &t.hasNonChronoBucket, bucketID, k, spanEligible, restHash, hasClearRest)
	if isAppMade && !t.hasNonAppValue && !t.noDedup && !skipAppMade {
		observeBucketMap(&t.dedupBucketByVal, &t.dedupBucketSpan, &t.dedupCrossBucketMulti, &t.dedupCrossBucketRepeat, &t.dedupCrossBucketBareRepeat, &t.dedupCrossBucketIncomplete, &t.hasUnbucketed, &t.hasNonChronoBucket, bucketID, k, spanEligible, restHash, hasClearRest)
	}
}

func (t *maskedFieldRepeatTracker) buildCompactEarliestAndPauseRefuse() ([]earliestValEntry, bool, bool, bool, bool, bool, []pauseValEntry) {
	et := &t.earliest
	bucketMap := t.bucketByVal
	cbMulti, cbRepeat, cbBareRepeat, cbInc := t.crossBucketMulti, t.crossBucketRepeat, t.crossBucketBareRepeat, t.crossBucketIncomplete
	usingDedup := !t.hasNonAppValue && !t.noDedup
	if usingDedup {
		et = &t.dedupEarliest
		bucketMap = t.dedupBucketByVal
		cbMulti, cbRepeat, cbBareRepeat, cbInc = t.dedupCrossBucketMulti, t.dedupCrossBucketRepeat, t.dedupCrossBucketBareRepeat, t.dedupCrossBucketIncomplete
	}
	var earliest []earliestValEntry
	if !et.incomplete {
		if et.byVal != nil {
			for h, ent := range et.byVal {
				if !ent.multi {
					continue
				}
				earliest = append(earliest, earliestValEntry{h: h, ts: ent.ts})
			}
			if len(earliest) > 1 {
				sort.Slice(earliest, func(i, j int) bool {
					return maskedValueHashLess(earliest[i].h, earliest[j].h)
				})
			}
		} else if et.hasFirst && et.firstEntry.multi {
			earliest = []earliestValEntry{{h: et.firstKey, ts: et.firstEntry.ts}}
		}
	}
	pauseRefuse := !cbInc && cbMulti && cbRepeat
	barePauseRefuse := !cbInc && cbMulti && cbBareRepeat
	pauseValsComplete := pauseRefuse && !cbInc && !t.crossBucketIncomplete && !t.hasUnbucketed && !t.hasMaskedObs
	if usingDedup && len(t.bucketByVal) != len(bucketMap) {
		pauseValsComplete = false
	}
	pauseValsChrono := pauseValsComplete && !t.hasNonChronoBucket
	var pauseVals []pauseValEntry
	if pauseRefuse && len(bucketMap) > 0 {
		pauseVals = make([]pauseValEntry, 0, len(bucketMap))
		for h, ent := range bucketMap {
			minB := int64(ent.minBucket)
			if usingDedup && t.bucketByVal != nil {
				if rawEnt, ok := t.bucketByVal[h]; ok && rawEnt.minBucket > 0 && (minB <= 0 || int64(rawEnt.minBucket) < minB) {
					minB = int64(rawEnt.minBucket)
				}
			}
			pauseVals = append(pauseVals, pauseValEntry{
				h:         h,
				minBucket: minB,
				multi:     ent.multi,
				bareMulti: ent.bareMulti,
			})
		}
		if len(pauseVals) > 1 {
			sort.Slice(pauseVals, func(i, j int) bool {
				if pauseVals[i].h.hi != pauseVals[j].h.hi {
					return pauseVals[i].h.hi < pauseVals[j].h.hi
				}
				return pauseVals[i].h.lo < pauseVals[j].h.lo
			})
		}
	}
	return earliest, et.incomplete, pauseRefuse, barePauseRefuse, pauseValsComplete, pauseValsChrono, pauseVals
}

func (t *maskedFieldRepeatTracker) summary() maskedFieldSummary {
	if t.overflow || t.raw.overflow {
		return maskedFieldSummary{incomplete: true, earliestIncomplete: true, noDedup: t.noDedup}
	}
	earliest, earliestInc, pauseRefuse, barePauseRefuse, pauseValsComplete, pauseValsChrono, pauseVals := t.buildCompactEarliestAndPauseRefuse()
	var out maskedFieldSummary
	if t.hasNonAppValue || t.noDedup {
		out = t.raw.summary()
	} else if !t.hasOwnedObs || len(t.perTest) == 0 {
		out = t.dedupApp.summary()
	} else {
		// Every observed value at this field is an app-made ID and at least one
		// recording carried a test owner: collapse single-value tests (e.g. [u1,u1])
		// to one occurrence per test while preserving intra-test multi-value repeats
		// ([uuidA,uuidA,uuidB] in one test) and cross-test repeats ([u1] in tc-1
		// and [u1] in tc-2).
		var collapsed maskedFieldSimpleCounts
		for _, k := range t.unownedAppKeys {
			collapsed.observe(k)
		}
		for _, agg := range t.perTest {
			if agg.multi && agg.hasRepeat {
				return maskedFieldSummary{
					multiDistinct:         true,
					hasRepeat:             true,
					hasRecordedPiece:      t.hasRecordedPiece,
					appMadePerStart:       t.raw.repeatValueKind(false) == dynamicval.RepeatValueAppMadePerStart,
					earliestSorted:        earliest,
					earliestIncomplete:    earliestInc,
					pauseShouldRefuse:     pauseRefuse,
					barePauseShouldRefuse: barePauseRefuse,
					pauseValsComplete:     pauseValsComplete,
					pauseValsChrono:       pauseValsChrono,
					noDedup:               t.noDedup,
					exemptKinds:           t.exemptKinds,
					pauseVals:             pauseVals,
				}
			}
			if agg.distinct != nil {
				for k := range agg.distinct {
					collapsed.observe(k)
				}
			} else if agg.hasFirst {
				collapsed.observe(agg.firstKey)
			}
		}
		out = collapsed.summary()
	}
	if !out.incomplete {
		out.hasRecordedPiece = t.hasRecordedPiece
		if out.multiDistinct {
			out.earliestSorted = earliest
		}
		out.earliestIncomplete = earliestInc
		out.pauseShouldRefuse = pauseRefuse
		out.barePauseShouldRefuse = barePauseRefuse
		out.pauseValsComplete = pauseValsComplete
		out.pauseValsChrono = pauseValsChrono
		out.noDedup = t.noDedup
		out.exemptKinds = t.exemptKinds
		out.pauseVals = pauseVals
		if !t.hasNonAppValue {
			out.appMadePerStart = t.raw.repeatValueKind(false) == dynamicval.RepeatValueAppMadePerStart
		}
	} else {
		out.earliestIncomplete = true
		out.noDedup = t.noDedup
	}
	return out
}

type maskedShapeRepeatCacheSlot struct{}

type maskedKindCacheKey struct {
	kind        models.Kind
	extractorPC uintptr
	shapeKeyPC  uintptr
	reqHashGen  uint64
}

type maskedShapeRepeatCache struct {
	mu     sync.Mutex
	gen    uint64
	byKind map[maskedKindCacheKey]*maskedKindRepeatState
}

type maskedKindRepeatState struct {
	mu         sync.Mutex
	built      bool
	builtGen   uint64
	noSource   bool
	incomplete bool
	building   chan struct{}
	shapes     *wholeShapeSummaryIndex
}

func (c *maskedShapeRepeatCache) invalidateIfStale(db MockMemDb) bool {
	curGen, genOK := maskedFallbackSetGen(db)
	c.mu.Lock()
	defer c.mu.Unlock()
	if !genOK || curGen == 0 || (c.gen != 0 && curGen != c.gen) {
		c.byKind = nil
		c.gen = 0
		return true
	}
	return len(c.byKind) == 0
}

func (c *maskedShapeRepeatCache) armWhenRestaged(db MockMemDb) {
	target := unwrapRootMockMemDb(db)
	var inArm atomic.Bool
	inArm.Store(true)
	WhenRestaged(target, maskedShapeRepeatCacheSlot{}, func() {
		if !c.invalidateIfStale(target) && !inArm.Load() {
			c.armWhenRestaged(target)
		}
	})
	inArm.Store(false)
	c.invalidateIfStale(target)
}

func (c *maskedShapeRepeatCache) kindState(curGen uint64, kind models.Kind, extractClearIDs func(*models.Mock) []ClearIDEntry, shapeKeyFn func(*models.Mock) string) (*maskedKindRepeatState, bool) {
	var pc, skPC uintptr
	if extractClearIDs != nil {
		pc = reflect.ValueOf(extractClearIDs).Pointer()
	}
	if shapeKeyFn != nil {
		skPC = reflect.ValueOf(shapeKeyFn).Pointer()
	}
	key := maskedKindCacheKey{
		kind:        kind,
		extractorPC: pc,
		shapeKeyPC:  skPC,
		reqHashGen:  currentRequestHashPayloadGen(),
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen != curGen {
		c.gen = curGen
		c.byKind = make(map[maskedKindCacheKey]*maskedKindRepeatState, 4)
	} else if c.byKind == nil {
		c.byKind = make(map[maskedKindCacheKey]*maskedKindRepeatState, 4)
	}
	ks := c.byKind[key]
	if ks == nil {
		if len(c.byKind) >= 32 {
			return nil, false
		}
		ks = &maskedKindRepeatState{}
		c.byKind[key] = ks
	}
	return ks, true
}

func maskedFallbackSetGen(db MockMemDb) (uint64, bool) {
	if g, ok := RecordedSetGenOf(db); ok && g != 0 {
		return g, KeptGeneration(g)
	}
	if e, ok := StagingEpochOf(db); ok && e != 0 {
		return e, KeptGeneration(e)
	}
	return 0, false
}

func hasKindRecordedSetRanger(db MockMemDb) bool {
	if db == nil {
		return false
	}
	if _, ok := db.(RecordedSetRequestsOnlyRanger); ok {
		return true
	}
	if _, ok := db.(RecordedSetRanger); ok {
		return true
	}
	if _, ok := db.(AllRecordedSetRequestsOnlyRanger); ok {
		return true
	}
	_, ok := db.(AllRecordedSetRanger)
	return ok
}

// getOrBuildWholeShapeRepeatSummaries returns the immutable, compact
// hash-keyed repeat summary index for kind across the entire staged test set,
// built once per (store, setGen, kind) with singleflight deduplication across
// concurrent callers. Returns (nil, true) when the set scan is incomplete or
// uncacheable (callers must never refuse when incomplete).
func getOrBuildWholeShapeRepeatSummaries(
	db MockMemDb,
	kind models.Kind,
	extractClearIDs func(*models.Mock) []ClearIDEntry,
) (shapes *wholeShapeSummaryIndex, incomplete bool) {
	return getOrBuildWholeShapeRepeatSummariesWithShapeKey(db, kind, extractClearIDs, nil)
}

func getOrBuildWholeShapeRepeatSummariesWithShapeKey(
	db MockMemDb,
	kind models.Kind,
	extractClearIDs func(*models.Mock) []ClearIDEntry,
	shapeKeyFn func(*models.Mock) string,
) (shapes *wholeShapeSummaryIndex, incomplete bool) {
	sh, noSource, inc := getOrBuildWholeShapeRepeatSummariesWithShapeKeyStatus(db, kind, extractClearIDs, shapeKeyFn)
	return sh, noSource || inc
}

// getOrBuildWholeShapeRepeatSummariesWithShapeKeyStatus distinguishes an empty
// ranger without a backing source (noSource=true, incomplete=false) from a
// genuine scan error / overflow / generation drift (incomplete=true). Callers
// with in-memory shapeMocks fall back to those recordings when noSource is true
// instead of treating an empty ranger as incomplete.
func getOrBuildWholeShapeRepeatSummariesWithShapeKeyStatus(
	db MockMemDb,
	kind models.Kind,
	extractClearIDs func(*models.Mock) []ClearIDEntry,
	shapeKeyFn func(*models.Mock) string,
) (shapes *wholeShapeSummaryIndex, noSource bool, incomplete bool) {
	curGen, genOK := maskedFallbackSetGen(db)
	if curGen == 0 {
		return nil, true, false
	}
	if !genOK {
		return nil, false, true
	}
	raw, kept := Keep(db, maskedShapeRepeatCacheSlot{}, func() any {
		return &maskedShapeRepeatCache{}
	})
	if !kept {
		return nil, false, true
	}
	cache, ok := raw.(*maskedShapeRepeatCache)
	if !ok || cache == nil {
		return nil, false, true
	}
	ks, okSlot := cache.kindState(curGen, kind, extractClearIDs, shapeKeyFn)
	if !okSlot {
		return nil, false, true
	}

	for {
		curGen, genOK = maskedFallbackSetGen(db)
		if curGen == 0 {
			return nil, true, false
		}
		if !genOK {
			return nil, false, true
		}
		ks.mu.Lock()
		if ks.built && ks.builtGen == curGen {
			sh := ks.shapes
			ns := ks.noSource
			inc := ks.incomplete
			ks.mu.Unlock()
			return sh, ns, inc
		}
		if waitCh := ks.building; waitCh != nil {
			ks.mu.Unlock()
			<-waitCh
			continue
		}
		ch := make(chan struct{})
		ks.building = ch
		ks.mu.Unlock()

		builtShapes, builtNoSource, builtIncomplete := buildWholeShapeRepeatSummariesWithShapeKeyStatus(db, kind, extractClearIDs, shapeKeyFn)
		afterGen, afterOK := maskedFallbackSetGen(db)
		sameGen := afterOK && afterGen == curGen

		ks.mu.Lock()
		if sameGen {
			ks.built = true
			ks.builtGen = curGen
			ks.noSource = builtNoSource
			ks.incomplete = builtIncomplete
			if builtIncomplete || builtNoSource {
				ks.shapes = nil
			} else {
				ks.shapes = builtShapes
			}
		}
		if ks.building == ch {
			ks.building = nil
		}
		ks.mu.Unlock()
		close(ch)
		if sameGen {
			cache.armWhenRestaged(db)
		}
		if !sameGen {
			return nil, false, true
		}
		return builtShapes, builtNoSource, builtIncomplete
	}
}

func buildWholeShapeRepeatSummariesWithShapeKeyStatus(
	db MockMemDb,
	kind models.Kind,
	extractClearIDs func(*models.Mock) []ClearIDEntry,
	shapeKeyFn func(*models.Mock) string,
) (*wholeShapeSummaryIndex, bool, bool) {
	builders := make(map[maskedValueHash]map[string]*maskedFieldRepeatTracker, 8)
	shapeMockCounts := make(map[maskedValueHash]int, 8)
	shapeHasMaskMeta := make(map[maskedValueHash]bool, 8)
	disableShapeWide := false
	visited := make([]maskedValueHash, 0, 64)
	rpmStore := newLabelMaskRPMStore()
	incomplete := false
	visitedAny := false

	sched := safeRecordedWindows(db)
	visit := func(name string, load func() (*models.Mock, error)) bool {
		visitedAny = true
		m, err := load()
		if err != nil {
			incomplete = true
			return false
		}
		if m == nil || (kind != "" && m.Kind != kind) {
			return true
		}
		mockName := name
		if mockName == "" {
			mockName = m.Name
		}
		if mockName != "" {
			visited = append(visited, hashMaskedFieldValue(mockName))
		}
		entries := extractClearIDs(m)
		if len(entries) == 0 {
			if shapeKeyFn != nil && mockHasAnyMaskMeta(m) {
				sk := shapeKeyFn(m)
				if sk == "" {
					disableShapeWide = true
					return true
				}
				sh := hashMaskedFieldValue(sk)
				if _, seen := shapeMockCounts[sh]; !seen && len(shapeMockCounts) >= maxMaskedFallbackShapeBuckets {
					incomplete = true
					return false
				}
				shapeMockCounts[sh]++
				shapeHasMaskMeta[sh] = true
			}
			return true
		}
		var shapeKey string
		var knownShape bool
		if shapeKeyFn != nil {
			shapeKey = shapeKeyFn(m)
			knownShape = shapeKey != ""
		} else {
			shapeKey, knownShape = maskedFallbackShapeKeyOf(m, entries)
		}
		if !knownShape {
			if shapeKeyFn != nil && mockHasAnyMaskMeta(m) {
				disableShapeWide = true
			}
			return true
		}
		shapeHash := hashMaskedFieldValue(shapeKey)
		fieldTrackers := builders[shapeHash]
		if fieldTrackers == nil {
			if len(builders) >= maxMaskedFallbackShapeBuckets ||
				len(shapeMockCounts) >= maxMaskedFallbackShapeBuckets {
				if _, seen := shapeMockCounts[shapeHash]; !seen || len(builders) >= maxMaskedFallbackShapeBuckets {
					incomplete = true
					return false
				}
			}
			fieldTrackers = make(map[string]*maskedFieldRepeatTracker, 4)
			builders[shapeHash] = fieldTrackers
		}
		ownerTest := maskedMockOwnerTestKey(db, m)
		bucketID := pauseOrTestBucketForMock(sched, db, m, ownerTest)
		shapeMockCounts[shapeHash]++
		if mockHasAnyMaskMeta(m) {
			shapeHasMaskMeta[shapeHash] = true
		}
		observeMockEntriesIntoTrackersWithBucketAndRPMStore(m, entries, nil, fieldTrackers, ownerTest, bucketID, rpmStore)
		return true
	}

	whole, err := RangeRecordedSetRequestsOnly(db, kind, visit)
	if err == nil && !whole && !incomplete {
		// Resident (RAM-only) test sets expose RecordedAll without a per-kind
		// disk index, so RangeRecordedSetRequestsOnly returns (false, nil).
		// Reset builders and visited before walking the full recorded set to
		// avoid partial counts from a custom store; visit filters m.Kind != kind.
		builders = make(map[maskedValueHash]map[string]*maskedFieldRepeatTracker, 8)
		shapeMockCounts = make(map[maskedValueHash]int, 8)
		shapeHasMaskMeta = make(map[maskedValueHash]bool, 8)
		disableShapeWide = false
		visited = make([]maskedValueHash, 0, 64)
		rpmStore = newLabelMaskRPMStore()
		whole, err = RangeAllRecordedSetRequestsOnly(db, visit)
	}
	if err == nil && !whole && !incomplete && !visitedAny {
		return nil, true, false
	}
	if err != nil || !whole || incomplete {
		return nil, false, true
	}

	return finalizeWholeShapeSummaryIndexWithCounts(builders, shapeMockCounts, shapeHasMaskMeta, disableShapeWide, visited), false, false
}

func maskedMockOwnerTestKey(db MockMemDb, m *models.Mock) string {
	if m == nil {
		return ""
	}
	if wo, ok := db.(WindowOwnership); ok && wo != nil {
		if ow, owned := wo.EdgeOwnerWindow(m); owned && ow.TestCase != "" {
			return ow.TestCase
		}
		if ts := mockRecordedTime(m); !ts.IsZero() {
			if ow, inside, owned := wo.OwnerTestWindow(ts); inside && owned && ow.TestCase != "" {
				return ow.TestCase
			}
		}
	}
	if len(m.Spec.Metadata) > 0 {
		if tc := strings.TrimSpace(m.Spec.Metadata["test_case"]); tc != "" {
			return tc
		}
		if tc := strings.TrimSpace(m.Spec.Metadata["testCase"]); tc != "" {
			return tc
		}
	}
	return ""
}

func observeMockEntriesIntoTrackers(
	m *models.Mock,
	entries []ClearIDEntry,
	checkFields map[string]struct{},
	fieldTrackers map[string]*maskedFieldRepeatTracker,
	ownerTest string,
) {
	observeMockEntriesIntoTrackersWithBucket(m, entries, checkFields, fieldTrackers, ownerTest, 0)
}

func isPlausibleEpoch10Or13(s string) bool {
	if len(s) != 10 && len(s) != 13 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	const (
		minSec = 946684800  // 2000-01-01T00:00:00Z
		maxSec = 4102444800 // 2100-01-01T00:00:00Z
	)
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return false
	}
	if len(s) == 13 {
		v /= 1000
	}
	return v >= minSec && v <= maxSec
}

func isDateEpochOrMeasuredSingle(field, val string, ref time.Time) bool {
	if val == "" {
		return false
	}
	hasDigit := false
	for i := 0; i < len(val); i++ {
		if val[i] >= '0' && val[i] <= '9' {
			hasDigit = true
			break
		}
	}
	if !hasDigit {
		return false
	}
	if isPlausibleEpoch10Or13(val) {
		return true
	}
	if _, isTS := dynamicval.ClassifyTimestampShape(field, val); isTS {
		return true
	}
	if dynamicval.HasExactDateToken(val, ref) {
		return true
	}
	return dynamicval.IsMeasuredEqualValue(field, val)
}

const maskedFieldAllExemptKinds = maskedFieldHasFlag | maskedFieldHasShortNum | maskedFieldHasPodSuffix | maskedFieldHasDateOrMeas | maskedFieldHasBareID

func classifySingleValueExemptKinds(existing uint8, field, rawTrimmed, statVal string, hadID, hadNonPod bool, ref time.Time) uint8 {
	if existing == maskedFieldAllExemptKinds {
		return existing
	}
	kinds := existing
	isBareID := dynamicval.IsBareStructuredID(rawTrimmed)
	if isBareID {
		kinds |= maskedFieldHasBareID
	}
	if hadID && !hadNonPod {
		kinds |= maskedFieldHasPodSuffix
	}
	if !isBareID {
		if kinds&maskedFieldHasFlag == 0 {
			if isLearnedMarkFlag(rawTrimmed) || (hadID && statVal != "" && isLearnedMarkFlag(statVal)) {
				kinds |= maskedFieldHasFlag
			}
		}
		if kinds&maskedFieldHasShortNum == 0 {
			if isUpTo4DigitNumber(rawTrimmed) || (hadID && statVal != "" && isUpTo4DigitNumber(statVal)) {
				kinds |= maskedFieldHasShortNum
			}
		}
		if kinds&maskedFieldHasDateOrMeas == 0 {
			if isDateEpochOrMeasuredSingle(field, rawTrimmed, ref) || (hadID && statVal != "" && isDateEpochOrMeasuredSingle(field, statVal, ref)) {
				kinds |= maskedFieldHasDateOrMeas
			}
		}
	}
	return kinds
}

func mockHasNonAnchoredNoise(m *models.Mock) bool {
	if m == nil {
		return false
	}
	for _, pat := range m.Noise {
		if strings.TrimSpace(pat) == "" {
			continue
		}
		if !mocknoise.IsAnchoredMaskNoisePattern(pat) {
			return true
		}
	}
	return false
}

func mockHasAnchoredNoise(m *models.Mock) bool {
	if m == nil {
		return false
	}
	found := false
	for _, pat := range m.Noise {
		if strings.TrimSpace(pat) == "" {
			continue
		}
		if !mocknoise.IsAnchoredMaskNoisePattern(pat) {
			return false
		}
		found = true
	}
	return found
}

func isKnownPIIStampValue(v string) bool {
	v = strings.TrimSpace(v)
	if v == "" || strings.EqualFold(v, "none") || strings.EqualFold(v, "blanked") {
		return true
	}
	if strings.EqualFold(v, "v1") || v == "1" || strings.EqualFold(v, "true") {
		return true
	}
	if strings.HasPrefix(v, "v1:") && len(strings.TrimSpace(v[len("v1:"):])) > 0 {
		return true
	}
	return false
}

func isPositivePIINoiseStamp(v string) bool {
	v = strings.TrimSpace(v)
	return v == "1" || strings.EqualFold(v, "true")
}

func isKnownPIINoiseStampValue(v string) bool {
	v = strings.TrimSpace(v)
	if v == "" || strings.EqualFold(v, "none") {
		return true
	}
	return isPositivePIINoiseStamp(v)
}

func isKnownRedactionStampValue(v string) bool {
	v = strings.TrimSpace(v)
	if v == "" || strings.EqualFold(v, "none") {
		return true
	}
	if strings.EqualFold(v, "v1") || v == "1" || strings.EqualFold(v, "true") {
		return true
	}
	if strings.HasPrefix(v, "v1:") && len(strings.TrimSpace(v[len("v1:"):])) > 0 {
		return true
	}
	return false
}

func mockHasUnknownMaskStamp(m *models.Mock) bool {
	if m == nil || len(m.Spec.Metadata) == 0 {
		return false
	}
	meta := m.Spec.Metadata
	if !isKnownPIIStampValue(meta["keployPII"]) ||
		!isKnownPIINoiseStampValue(meta["keployPIINoise"]) ||
		!isKnownRedactionStampValue(meta["keployRedaction"]) {
		return true
	}
	for k, v := range meta {
		switch k {
		case "keployPII", "keployPIIFields", "keployPIINoise", "keployPIIUnmasked", "keployRedaction":
			continue
		}
		if !hasNonNoneMetaStamp(v) {
			continue
		}
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "keploy") &&
			(strings.Contains(lk, "pii") || strings.Contains(lk, "redact") ||
				strings.Contains(lk, "mask") || strings.Contains(lk, "noise")) {
			return true
		}
	}
	return false
}

func mockHasAnyMaskMeta(m *models.Mock) bool {
	if m == nil {
		return false
	}
	if len(m.Noise) > 0 || len(m.Spec.ReqBodyNoise) > 0 || mockHasUnknownMaskStamp(m) {
		return true
	}
	if meta := m.Spec.Metadata; len(meta) > 0 {
		if strings.TrimSpace(meta["keployPIIUnmasked"]) != "" ||
			strings.TrimSpace(meta["keployPIIFields"]) != "" ||
			strings.TrimSpace(meta["keployPIINoise"]) != "" ||
			hasNonNoneMetaStamp(meta["keployPII"]) ||
			hasNonNoneMetaStamp(meta["keployRedaction"]) {
			return true
		}
	}
	return false
}

func reqBodyNoiseMatchesField(noise map[string][]string, field string) bool {
	if len(noise) == 0 || field == "" {
		return false
	}
	if _, ok := noise[field]; ok {
		return true
	}
	alts := normalizedLearnedFieldNames(field)
	for _, alt := range alts {
		if _, ok := noise[alt]; ok {
			return true
		}
	}
	lowerField := strings.ToLower(field)
	collapsedField := collapseNumericPathIndices(lowerField)
	var lowerAlts, collapsedAlts []string
	if len(alts) > 0 {
		lowerAlts = make([]string, len(alts))
		collapsedAlts = make([]string, len(alts))
		for i, alt := range alts {
			la := strings.ToLower(alt)
			lowerAlts[i] = la
			collapsedAlts[i] = collapseNumericPathIndices(la)
		}
	}
	for k := range noise {
		lk := strings.ToLower(k)
		if lk == lowerField {
			return true
		}
		ck := collapseNumericPathIndices(lk)
		if collapsedField != "" && ck == collapsedField {
			return true
		}
		for _, ka := range normalizedLearnedFieldNames(k) {
			lka := strings.ToLower(ka)
			cka := collapseNumericPathIndices(lka)
			if lka == lowerField || (collapsedField != "" && cka == collapsedField) {
				return true
			}
			for i := range lowerAlts {
				if lka == lowerAlts[i] || cka == collapsedAlts[i] {
					return true
				}
			}
		}
	}
	return false
}

func collapseNumericPathIndices(p string) string {
	if p == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(p))
	i := 0
	for i < len(p) {
		if p[i] == '[' {
			j := i + 1
			for j < len(p) && p[j] >= '0' && p[j] <= '9' {
				j++
			}
			if j > i+1 && j < len(p) && p[j] == ']' {
				b.WriteString("[]")
				i = j + 1
				continue
			}
		}
		if p[i] == '.' && i+1 < len(p) {
			j := i + 1
			for j < len(p) && p[j] >= '0' && p[j] <= '9' {
				j++
			}
			if j > i+1 && (j == len(p) || p[j] == '.' || p[j] == '[') {
				b.WriteString("[]")
				i = j
				continue
			}
		}
		b.WriteByte(p[i])
		i++
	}
	return b.String()
}

func hasNonNoneMetaStamp(v string) bool {
	v = strings.TrimSpace(v)
	return v != "" && !strings.EqualFold(v, "none")
}

func hasTruncatedPIIFieldsMarker(raw string) bool {
	for _, p := range strings.Split(raw, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if strings.EqualFold(p, "and more") {
			return true
		}
		path := p
		if _, rest, ok := strings.Cut(p, ":"); ok {
			path = strings.TrimSpace(rest)
		}
		if path == "" || strings.EqualFold(path, "a field") ||
			strings.Contains(path, "...") || strings.Contains(path, "\u2026") {
			return true
		}
	}
	return false
}

// maskRPMLabelKey keys one shared read-only RequestPlaceMatcher by the FULL
// label metadata list (never a hash alone). Per-recording keployPII v1:<hash>
// suffixes and per-recording anchored Mock.Noise values are excluded so all
// recordings sharing a label list reuse one RequestPlaceMatcher while anchored
// Mock.Noise literals are checked directly without allocation.
type maskRPMLabelKey struct {
	kind        models.Kind
	piiState    uint8  // 0=none, 1=v1, 2=blanked, 3=other-non-none
	piiFields   string // full Spec.Metadata["keployPIIFields"]
	piiUnmasked string // full Spec.Metadata["keployPIIUnmasked"]
	redaction   string // full Spec.Metadata["keployRedaction"]
	hasAnchored bool   // only populated when piiFields == "" && redaction != ""
}

type labelMaskRPMEntry struct {
	rpm              *mocknoise.RequestPlaceMatcher
	pureFieldOnly    bool
	fieldMasked      map[string]bool
	exactFieldMasked map[string]bool
	alwaysMasked     bool
	needsProofCheck  bool
}

// labelMaskRPMStore caches one read-only RequestPlaceMatcher per distinct full
// label list for the lifetime of a single shape-index build.
type labelMaskRPMStore struct {
	entries map[maskRPMLabelKey]*labelMaskRPMEntry
	builds  int
}

// labelMaskRPMBuildHookForTest is an optional package-internal test hook
// invoked each time labelMaskRPMStore constructs a new RequestPlaceMatcher.
var labelMaskRPMBuildHookForTest atomic.Pointer[func()]

func newLabelMaskRPMStore() *labelMaskRPMStore {
	return &labelMaskRPMStore{
		entries: make(map[maskRPMLabelKey]*labelMaskRPMEntry, 4),
	}
}

func maskRPMLabelKeyForMock(m *models.Mock) (maskRPMLabelKey, bool) {
	if m == nil || len(m.Spec.Metadata) == 0 {
		return maskRPMLabelKey{}, false
	}
	meta := m.Spec.Metadata
	rawPII := strings.TrimSpace(meta["keployPII"])
	var piiState uint8
	switch {
	case rawPII == "" || strings.EqualFold(rawPII, "none"):
		piiState = 0
	case strings.EqualFold(rawPII, "blanked"):
		piiState = 2
	case strings.HasPrefix(rawPII, "v1:"):
		piiState = 1
	default:
		piiState = 3
	}
	piiFields := meta["keployPIIFields"]
	piiUnmasked := meta["keployPIIUnmasked"]
	redaction := meta["keployRedaction"]
	if piiState == 0 && piiFields == "" && piiUnmasked == "" && redaction == "" {
		return maskRPMLabelKey{}, false
	}
	hasAnchored := false
	if hasNonNoneMetaStamp(redaction) && len(m.Noise) > 0 {
		hasAnchored = mocknoise.HasAnchoredMaskNoisePattern(m.Noise)
	}
	return maskRPMLabelKey{
		kind:        m.Kind,
		piiState:    piiState,
		piiFields:   piiFields,
		piiUnmasked: piiUnmasked,
		redaction:   redaction,
		hasAnchored: hasAnchored,
	}, true
}

func (s *labelMaskRPMStore) get(m *models.Mock) *labelMaskRPMEntry {
	if s == nil {
		return nil
	}
	key, ok := maskRPMLabelKeyForMock(m)
	if !ok {
		return nil
	}
	if ent, hit := s.entries[key]; hit {
		return ent
	}
	md := make(map[string]string, 4)
	switch key.piiState {
	case 1:
		md["keployPII"] = "v1:shared"
	case 2:
		md["keployPII"] = "blanked"
	case 3:
		md["keployPII"] = "marked"
	}
	if key.piiFields != "" {
		md["keployPIIFields"] = key.piiFields
	}
	if key.piiUnmasked != "" {
		md["keployPIIUnmasked"] = key.piiUnmasked
	}
	if key.redaction != "" {
		md["keployRedaction"] = key.redaction
	}
	labelMock := &models.Mock{
		Kind: key.kind,
		Spec: models.MockSpec{Metadata: md},
	}
	rpm := mocknoise.NewRequestPlaceMatcherWithOptions(labelMock, mocknoise.RequestPlaceMatcherOptions{
		IgnoreMockNoise:       true,
		HasAnchoredNoiseProof: key.hasAnchored,
	})
	s.builds++
	if hook := labelMaskRPMBuildHookForTest.Load(); hook != nil && *hook != nil {
		(*hook)()
	}
	piiTrim := strings.TrimSpace(key.piiFields)
	blankedOrUnmasked := strings.TrimSpace(key.piiUnmasked) != "" || key.piiState == 2
	truncatedPII := (rpm != nil && rpm.HasTruncatedPIIFields()) || (piiTrim != "" && hasTruncatedPIIFieldsMarker(piiTrim))
	emptyPIIWithStamp := piiTrim == "" && key.piiState != 0
	hasRed := hasNonNoneMetaStamp(key.redaction)
	pureField := rpm != nil && !rpm.HasBareKindPIIField() && !rpm.HasDetectorFallback()
	var fieldMemo, exactMemo map[string]bool
	if pureField {
		fieldMemo = make(map[string]bool, 8)
		exactMemo = make(map[string]bool, 8)
	}
	ent := &labelMaskRPMEntry{
		rpm:              rpm,
		pureFieldOnly:    pureField,
		fieldMasked:      fieldMemo,
		exactFieldMasked: exactMemo,
		alwaysMasked:     blankedOrUnmasked || truncatedPII,
		needsProofCheck:  emptyPIIWithStamp || hasRed,
	}
	s.entries[key] = ent
	return ent
}

func (e *labelMaskRPMEntry) isFieldMasked(field, val string) bool {
	if e == nil || e.rpm == nil {
		return false
	}
	if e.pureFieldOnly {
		if masked, ok := e.fieldMasked[field]; ok {
			return masked
		}
		masked := e.rpm.IsPlaceMasked(field, "")
		if !masked && strings.Contains(field, "[]") {
			if stripped := strings.ReplaceAll(field, "[]", ""); stripped != "" {
				masked = e.rpm.IsPlaceMasked(stripped, "")
			}
		}
		e.fieldMasked[field] = masked
		return masked
	}
	if e.rpm.IsPlaceMasked(field, val) {
		return true
	}
	if strings.Contains(field, "[]") {
		if stripped := strings.ReplaceAll(field, "[]", ""); stripped != "" && e.rpm.IsPlaceMasked(stripped, val) {
			return true
		}
	}
	return false
}

func (e *labelMaskRPMEntry) isExactPlaceMasked(field, val string) bool {
	if e == nil || e.rpm == nil {
		return false
	}
	if e.pureFieldOnly {
		if masked, ok := e.exactFieldMasked[field]; ok {
			return masked
		}
		masked := e.rpm.IsPlaceMasked(field, "")
		e.exactFieldMasked[field] = masked
		return masked
	}
	return e.rpm.IsPlaceMasked(field, val)
}

func newClearRestPlaceMaskedChecker(
	m *models.Mock,
	store *labelMaskRPMStore,
	getFallbackRPM func() *mocknoise.RequestPlaceMatcher,
) (check func(field, val string) bool, allMasked bool) {
	if m == nil || !mocknoise.HasMaskedRequestValues(m) {
		return nil, false
	}
	if len(m.Spec.ReqBodyNoise) > 0 || !mocknoise.AllMockNoiseAnchoredLiterals(m.Noise) {
		rpm := getFallbackRPM()
		if rpm == nil {
			return nil, false
		}
		return rpm.IsPlaceMasked, false
	}
	ent := store.get(m)
	if ent != nil && ent.rpm != nil && ent.rpm.IsWholeRequestUnclear() {
		return nil, true
	}
	noise := m.Noise
	hasNoise := len(noise) > 0
	hasProof := strings.TrimSpace(m.Spec.Metadata["keployPIINoise"]) != ""
	if !hasNoise && (hasProof || ent == nil) {
		return nil, false
	}
	return func(field, val string) bool {
		if hasNoise && val != "" && mocknoise.MatchesAnchoredNoiseLiterals(noise, val) {
			return true
		}
		if hasProof || ent == nil {
			return false
		}
		return ent.isExactPlaceMasked(field, val)
	}, false
}

func clearRestPlaceMaskedWithLabelStore(
	m *models.Mock,
	store *labelMaskRPMStore,
	getFallbackRPM func() *mocknoise.RequestPlaceMatcher,
	field, val string,
) bool {
	check, allMasked := newClearRestPlaceMaskedChecker(m, store, getFallbackRPM)
	if allMasked {
		return true
	}
	if check == nil {
		return false
	}
	return check(field, val)
}

type mayMaskMockState struct {
	ready     bool
	allMasked bool
	hasNoise  bool
	hasReqBN  bool
	ent       *labelMaskRPMEntry
}

func (st *mayMaskMockState) init(m *models.Mock, store *labelMaskRPMStore) {
	st.ready = true
	if m == nil {
		return
	}
	if mockHasNonAnchoredNoise(m) || mockHasUnknownMaskStamp(m) {
		st.allMasked = true
		return
	}
	ent := store.get(m)
	if ent != nil && ent.alwaysMasked {
		st.allMasked = true
		return
	}
	posPIINoise := len(m.Spec.Metadata) > 0 && isPositivePIINoiseStamp(m.Spec.Metadata["keployPIINoise"])
	if posPIINoise || (ent != nil && ent.needsProofCheck) {
		hasProof := posPIINoise && mockHasAnchoredNoise(m)
		if !hasProof {
			st.allMasked = true
			return
		}
	}
	st.ent = ent
	st.hasNoise = len(m.Noise) > 0
	st.hasReqBN = len(m.Spec.ReqBodyNoise) > 0
}

func (st *mayMaskMockState) mayMaskPersonalData(m *models.Mock, store *labelMaskRPMStore, field, val string) bool {
	if authid.IsMasked(val) || strings.Contains(val, "KEPLOY_REDACTED") {
		return true
	}
	if !st.ready {
		st.init(m, store)
	}
	if st.allMasked {
		return true
	}
	if st.hasNoise && val != "" && mocknoise.MatchesAnchoredNoiseLiterals(m.Noise, val) {
		return true
	}
	if st.ent != nil && st.ent.isFieldMasked(field, val) {
		return true
	}
	return false
}

func (st *mayMaskMockState) mayMask(m *models.Mock, store *labelMaskRPMStore, field, val string) bool {
	if st.mayMaskPersonalData(m, store, field, val) {
		return true
	}
	if st.hasReqBN && reqBodyNoiseMatchesField(m.Spec.ReqBodyNoise, field) {
		return true
	}
	return false
}

func mockMayMaskFieldWithLabelStore(m *models.Mock, store *labelMaskRPMStore, field, val string) bool {
	var st mayMaskMockState
	return st.mayMask(m, store, field, val)
}

func mockMayMaskPersonalDataWithRPM(m *models.Mock, rpm *mocknoise.RequestPlaceMatcher, field, val string) bool {
	if authid.IsMasked(val) || strings.Contains(val, "KEPLOY_REDACTED") {
		return true
	}
	if m == nil {
		return false
	}
	if mockHasNonAnchoredNoise(m) || mockHasUnknownMaskStamp(m) {
		return true
	}
	if len(m.Noise) > 0 && val != "" && mocknoise.MatchesAnchoredNoiseLiterals(m.Noise, val) {
		return true
	}
	if rpm != nil {
		if rpm.IsPlaceMasked(field, val) {
			return true
		}
		if strings.Contains(field, "[]") {
			if stripped := strings.ReplaceAll(field, "[]", ""); stripped != "" && rpm.IsPlaceMasked(stripped, val) {
				return true
			}
		}
	}
	if meta := m.Spec.Metadata; len(meta) > 0 {
		if strings.TrimSpace(meta["keployPIIUnmasked"]) != "" ||
			strings.EqualFold(strings.TrimSpace(meta["keployPII"]), "blanked") {
			return true
		}
		pii := strings.TrimSpace(meta["keployPIIFields"])
		if (rpm != nil && rpm.HasTruncatedPIIFields()) || (pii != "" && hasTruncatedPIIFieldsMarker(pii)) {
			return true
		}
		hasProof := isPositivePIINoiseStamp(meta["keployPIINoise"]) && mockHasAnchoredNoise(m)
		if !hasProof {
			if isPositivePIINoiseStamp(meta["keployPIINoise"]) {
				return true
			}
			if pii == "" && hasNonNoneMetaStamp(meta["keployPII"]) {
				return true
			}
			if hasNonNoneMetaStamp(meta["keployRedaction"]) {
				return true
			}
		}
	}
	return false
}

func mockMayMaskFieldWithRPM(m *models.Mock, rpm *mocknoise.RequestPlaceMatcher, field, val string) bool {
	if mockMayMaskPersonalDataWithRPM(m, rpm, field, val) {
		return true
	}
	if m != nil && reqBodyNoiseMatchesField(m.Spec.ReqBodyNoise, field) {
		return true
	}
	return false
}

func observeMockEntriesIntoTrackersWithBucket(
	m *models.Mock,
	entries []ClearIDEntry,
	checkFields map[string]struct{},
	fieldTrackers map[string]*maskedFieldRepeatTracker,
	ownerTest string,
	bucketID int64,
) {
	observeMockEntriesIntoTrackersWithBucketAndRPMStore(m, entries, checkFields, fieldTrackers, ownerTest, bucketID, nil)
}

func observeMockEntriesIntoTrackersWithBucketAndRPMStore(
	m *models.Mock,
	entries []ClearIDEntry,
	checkFields map[string]struct{},
	fieldTrackers map[string]*maskedFieldRepeatTracker,
	ownerTest string,
	bucketID int64,
	rpmStore *labelMaskRPMStore,
) {
	reqHash, hasReqHash := maskedMockRequestHash(m, entries)
	observeEntriesIntoTrackersWithOwnerAndReqHash(m, entries, checkFields, fieldTrackers, ownerTest, reqHash, hasReqHash, mockRecordedTime(m), bucketID, rpmStore)
}

// isPrefixedNumberOrDateID reports whether s has an ASCII-letter prefix
// followed by a delimiter ("-", "_", ":", "/") and a numeric/date-number tail
// whose final segment is all digits (for example "ORD-20261230-1703",
// "job-4711", "JOB_4711", "run:99"). Bare plain numbers ("24567") and
// pure-letter words ("acme", "alice") return false.
func isPrefixedNumberOrDateID(s string) bool {
	s = strings.TrimSpace(s)
	if len(s) < 3 || len(s) > 128 {
		return false
	}
	firstSep := -1
	lastSep := -1
	hasDigit := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z'):
		case c >= '0' && c <= '9':
			hasDigit = true
		case c == '-' || c == '_' || c == ':' || c == '/':
			if firstSep < 0 {
				firstSep = i
			}
			lastSep = i
		default:
			return false
		}
	}
	if firstSep <= 0 || firstSep > 24 || !hasDigit || lastSep+1 >= len(s) {
		return false
	}
	// Leading segment before the first separator must be ASCII letters only.
	for i := 0; i < firstSep; i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return false
		}
	}
	// Final segment after the last separator must be all ASCII digits.
	for i := lastSep + 1; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// isJobAcrossTestEligible reports whether (field, val) satisfies the WHO and
// value-shape eligibility checks for bare-receipt cross-pause job easing:
//   - field is not a WHO/entity/credential field;
//   - val does not begin with a WHO/entity prefix;
//   - val has either an app-made/structured ID shape or a prefixed-number /
//     prefixed-date-number shape (excluding bare plain numbers and pure words).
func isJobAcrossTestEligible(field, val string) bool {
	if field == "" || val == "" {
		return false
	}
	if mocknoise.IsWHOField(field) || mocknoise.IsWHOValuePrefix(val) {
		return false
	}
	if dynamicval.IsAppMadePerStartValue(field, val) {
		return true
	}
	if _, hadID, _ := dynamicval.StripStructuredIDsClassified(val); hadID {
		return true
	}
	return isPrefixedNumberOrDateID(val)
}

// canonicalClearRestField collapses equivalent field spellings
// ("url.path.X" <-> "path.X", "url.query.X" <-> "query.X", "body.X" <-> "X",
// and "[]" array markers) to a single canonical key so O(1) per-field
// exclusion and ReqBodyNoise lookup agree with normalizedLearnedFieldNames.
func canonicalClearRestField(field string) string {
	s := field
	if strings.Contains(s, "[]") {
		s = strings.ReplaceAll(s, "[]", "")
	}
	switch {
	case strings.HasPrefix(s, "url.path."):
		return "path." + strings.TrimPrefix(s, "url.path.")
	case strings.HasPrefix(s, "url.query."):
		return "query." + strings.TrimPrefix(s, "url.query.")
	case strings.HasPrefix(s, "body."):
		return strings.TrimPrefix(s, "body.")
	default:
		return s
	}
}

func hasASCIIAlphaByte(s string) bool {
	for i := 0; i < len(s); i++ {
		if (s[i] >= 'a' && s[i] <= 'z') || (s[i] >= 'A' && s[i] <= 'Z') {
			return true
		}
	}
	return false
}

// jobSpanCleanEntryHookForTest is an optional test hook invoked once per entry
// passed to cleanClearWordRestValue so counter tests can prove O(E) linear
// entry cleaning on large multi-row recordings. Nil in production.
var jobSpanCleanEntryHookForTest func()

// cleanClearWordRestValue strips dynamic dates, timestamps, epochs, measured
// values, structured IDs, and prefixed-number IDs from val and returns the
// remaining clear word text, or "" when no ASCII-letter clear word remains.
func cleanClearWordRestValue(field, val string, recordedAt time.Time) string {
	if jobSpanCleanEntryHookForTest != nil {
		jobSpanCleanEntryHookForTest()
	}
	s := strings.TrimSpace(val)
	if s == "" {
		return ""
	}
	if dynamicval.IsAppMadePerStartValue(field, s) {
		return ""
	}
	if _, ok := dynamicval.ClassifyTimestampShape(field, s); ok {
		return ""
	}
	if _, _, ok := dynamicval.ParseExtraDateForm(s); ok {
		return ""
	}
	if dateLike, _ := dynamicval.IsDateOrEpochLikePlainNumber(field, s, dynamicval.SafeDifferentKeyOptions{}); dateLike {
		return ""
	}
	if dynamicval.IsMeasuredEqualValue(field, s) {
		return ""
	}
	if rest, hadID, _ := dynamicval.StripStructuredIDsClassified(s); hadID {
		s = strings.TrimSpace(rest)
		if s == "" {
			return ""
		}
	}
	if skel, ok := dynamicval.DatedTextStaticSkeleton(s, recordedAt); ok {
		s = strings.TrimSpace(skel)
		if s == "" {
			return ""
		}
	}
	if isPrefixedNumberOrDateID(s) {
		return ""
	}
	if !hasASCIIAlphaByte(s) {
		return ""
	}
	return s
}

// jobSpanRestHashHookForTest is an optional test hook invoked once per
// recording whenever prepareClearRestForMock runs, allowing counter tests to
// verify bounded O(1)-per-recording clear-rest preparation. Nil in production.
var jobSpanRestHashHookForTest func()

type clearRestFieldSum struct {
	field string
	hi    uint64
	lo    uint64
	count int
}

// preparedClearRest stores the O(E) pre-cleaned additive 128-bit clear-rest
// summary for a single recording so every eligible field in that recording
// obtains its exact clear-rest hash excluding itself in O(1).
type preparedClearRest struct {
	totalHi     uint64
	totalLo     uint64
	totalCount  int
	smallFields [8]clearRestFieldSum
	smallN      int
	largeFields map[string]clearRestFieldSum
}

func splitMix64(x uint64) uint64 {
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	x ^= x >> 31
	return x
}

func hashClearRestPair(canonField, cleaned string) maskedValueHash {
	const (
		fnvOffset64 uint64 = 14695981039346656037
		fnvPrime64  uint64 = 10995981039346656037
		altOffset64 uint64 = 0x9e3779b97f4a7c15
	)
	hi := fnvOffset64
	lo := altOffset64
	mixStr := func(tag byte, s string) {
		hi ^= uint64(tag)
		hi *= fnvPrime64
		hi ^= uint64(len(s))
		hi *= fnvPrime64
		lo ^= (uint64(tag) << 8) | uint64(len(s))
		lo *= fnvPrime64
		for i := 0; i < len(s); i++ {
			hi ^= uint64(s[i])
			hi *= fnvPrime64
			lo ^= uint64(s[len(s)-1-i])
			lo *= fnvPrime64
		}
	}
	mixStr('f', canonField)
	mixStr('v', cleaned)
	return maskedValueHash{
		hi: splitMix64(hi),
		lo: splitMix64(lo ^ 0x517cc1b727220a95),
	}
}

func prepareClearRestForMock(
	m *models.Mock,
	rpm *mocknoise.RequestPlaceMatcher,
	entries []ClearIDEntry,
	recordedAt time.Time,
) preparedClearRest {
	var isMasked func(field, val string) bool
	if rpm != nil {
		isMasked = rpm.IsPlaceMasked
	}
	return prepareClearRestForMockWithCheck(m, isMasked, entries, recordedAt)
}

func prepareClearRestForMockWithCheck(
	m *models.Mock,
	isPlaceMasked func(field, val string) bool,
	entries []ClearIDEntry,
	recordedAt time.Time,
) preparedClearRest {
	if jobSpanRestHashHookForTest != nil {
		jobSpanRestHashHookForTest()
	}
	var out preparedClearRest
	var markedCanon map[string]struct{}
	if m != nil && len(m.Spec.ReqBodyNoise) > 0 {
		markedCanon = make(map[string]struct{}, len(m.Spec.ReqBodyNoise))
		for k := range m.Spec.ReqBodyNoise {
			markedCanon[canonicalClearRestField(k)] = struct{}{}
		}
	}

	var smallPairs [8]ClearIDEntry
	smallPairN := 0
	var largePairs map[ClearIDEntry]struct{}

	for _, other := range entries {
		if other.Field == "" || other.Value == "" {
			continue
		}
		if isPlaceMasked != nil && isPlaceMasked(other.Field, other.Value) {
			continue
		}
		canonField := canonicalClearRestField(other.Field)
		if markedCanon != nil {
			if _, marked := markedCanon[canonField]; marked {
				continue
			}
		}
		cleaned := cleanClearWordRestValue(other.Field, other.Value, recordedAt)
		if cleaned == "" {
			continue
		}
		pair := ClearIDEntry{Field: canonField, Value: cleaned}
		if largePairs != nil {
			if _, dup := largePairs[pair]; dup {
				continue
			}
			largePairs[pair] = struct{}{}
		} else {
			dup := false
			for i := 0; i < smallPairN; i++ {
				if smallPairs[i] == pair {
					dup = true
					break
				}
			}
			if dup {
				continue
			}
			if smallPairN < len(smallPairs) {
				smallPairs[smallPairN] = pair
				smallPairN++
			} else {
				largePairs = make(map[ClearIDEntry]struct{}, 16)
				for i := 0; i < smallPairN; i++ {
					largePairs[smallPairs[i]] = struct{}{}
				}
				largePairs[pair] = struct{}{}
			}
		}

		eh := hashClearRestPair(canonField, cleaned)
		out.totalHi += eh.hi
		out.totalLo += eh.lo
		out.totalCount++

		if out.largeFields != nil {
			fs := out.largeFields[canonField]
			fs.field = canonField
			fs.hi += eh.hi
			fs.lo += eh.lo
			fs.count++
			out.largeFields[canonField] = fs
		} else {
			found := false
			for i := 0; i < out.smallN; i++ {
				if out.smallFields[i].field == canonField {
					out.smallFields[i].hi += eh.hi
					out.smallFields[i].lo += eh.lo
					out.smallFields[i].count++
					found = true
					break
				}
			}
			if !found {
				if out.smallN < len(out.smallFields) {
					out.smallFields[out.smallN] = clearRestFieldSum{
						field: canonField,
						hi:    eh.hi,
						lo:    eh.lo,
						count: 1,
					}
					out.smallN++
				} else {
					out.largeFields = make(map[string]clearRestFieldSum, 16)
					for i := 0; i < out.smallN; i++ {
						out.largeFields[out.smallFields[i].field] = out.smallFields[i]
					}
					out.largeFields[canonField] = clearRestFieldSum{
						field: canonField,
						hi:    eh.hi,
						lo:    eh.lo,
						count: 1,
					}
				}
			}
		}
	}
	return out
}

func (p *preparedClearRest) hashExcluding(selfField string) (maskedValueHash, bool) {
	if p.totalCount == 0 {
		return maskedValueHash{}, false
	}
	canonSelf := canonicalClearRestField(selfField)
	var selfSum clearRestFieldSum
	if p.largeFields != nil {
		selfSum = p.largeFields[canonSelf]
	} else {
		for i := 0; i < p.smallN; i++ {
			if p.smallFields[i].field == canonSelf {
				selfSum = p.smallFields[i]
				break
			}
		}
	}
	remCount := p.totalCount - selfSum.count
	if remCount <= 0 {
		return maskedValueHash{}, false
	}
	return maskedValueHash{
		hi: p.totalHi - selfSum.hi,
		lo: p.totalLo - selfSum.lo,
	}, true
}

// observeEntriesIntoTrackersWithOwnerAndReqHash records entries from a single
// mock into fieldTrackers, deduplicating (field, value) within that mock so
// duplicate list elements inside one recording do not count as a cross-recording
// repeat. When hasReqHash is true, byte-identical requests (same reqHash) are
// counted once per app-made field while preserving all distinct elements of a
// multi-value field inside the same accepted request.
func observeEntriesIntoTrackersWithOwnerAndReqHash(
	m *models.Mock,
	entries []ClearIDEntry,
	checkFields map[string]struct{},
	fieldTrackers map[string]*maskedFieldRepeatTracker,
	ownerTest string,
	reqHash maskedValueHash,
	hasReqHash bool,
	recordedAt time.Time,
	bucketID int64,
	rpmStore *labelMaskRPMStore,
) {
	if len(entries) == 0 {
		return
	}
	var (
		rpmBuilt       bool
		rpm            *mocknoise.RequestPlaceMatcher
		maskRPMBuilt   bool
		maskRPM        *mocknoise.RequestPlaceMatcher
		mayMaskState   mayMaskMockState
		clearRestBuilt bool
		clearRest      preparedClearRest
	)
	getRPM := func() *mocknoise.RequestPlaceMatcher {
		if !rpmBuilt {
			rpmBuilt = true
			if m != nil && mocknoise.HasMaskedRequestValues(m) {
				rpm = mocknoise.NewRequestPlaceMatcher(m)
			}
		}
		return rpm
	}
	getMaskRPM := func() *mocknoise.RequestPlaceMatcher {
		if !maskRPMBuilt {
			maskRPMBuilt = true
			if m != nil && (len(m.Spec.Metadata) > 0 || len(m.Noise) > 0) {
				maskRPM = mocknoise.NewRequestPlaceMatcherWithOptions(m, mocknoise.RequestPlaceMatcherOptions{
					IgnoreMockNoise: true,
				})
			}
		}
		return maskRPM
	}
	mayMaskPersonalData := func(field, val string) bool {
		if rpmStore != nil {
			return mayMaskState.mayMaskPersonalData(m, rpmStore, field, val)
		}
		return mockMayMaskPersonalDataWithRPM(m, getMaskRPM(), field, val)
	}
	mayMaskField := func(field, val string) bool {
		if rpmStore != nil {
			return mayMaskState.mayMask(m, rpmStore, field, val)
		}
		return mockMayMaskFieldWithRPM(m, getMaskRPM(), field, val)
	}
	clearRestForField := func(selfField string) (maskedValueHash, bool) {
		if !clearRestBuilt {
			clearRestBuilt = true
			if rpmStore != nil {
				check, allMasked := newClearRestPlaceMaskedChecker(m, rpmStore, getRPM)
				if !allMasked {
					clearRest = prepareClearRestForMockWithCheck(m, check, entries, recordedAt)
				}
			} else {
				clearRest = prepareClearRestForMock(m, getRPM(), entries, recordedAt)
			}
		}
		return clearRest.hashExcluding(selfField)
	}
	isPauseBucket := isScheduledPauseBucket(bucketID)
	var smallSeen [8]ClearIDEntry
	smallN := 0
	var largeSeen map[ClearIDEntry]struct{}
	// Per-field request-dedup state for this single mock:
	// 0 = unchecked, 1 = accepted (new reqHash), 2 = skipped (duplicate reqHash).
	var fieldDedupState map[string]uint8
	var smallFieldNames [8]string
	var smallFieldStates [8]uint8
	smallFieldN := 0
	var seenMockFieldSmall [8]string
	seenMockFieldN := 0
	var seenMockFieldLarge map[string]struct{}
	markMockFieldSeen := func(field string) bool {
		if seenMockFieldLarge != nil {
			if _, dup := seenMockFieldLarge[field]; dup {
				return false
			}
			seenMockFieldLarge[field] = struct{}{}
			return true
		}
		for i := 0; i < seenMockFieldN; i++ {
			if seenMockFieldSmall[i] == field {
				return false
			}
		}
		if seenMockFieldN < len(seenMockFieldSmall) {
			seenMockFieldSmall[seenMockFieldN] = field
			seenMockFieldN++
			return true
		}
		seenMockFieldLarge = make(map[string]struct{}, 16)
		for i := 0; i < seenMockFieldN; i++ {
			seenMockFieldLarge[seenMockFieldSmall[i]] = struct{}{}
		}
		seenMockFieldLarge[field] = struct{}{}
		return true
	}

	lookupFieldDedup := func(field string, tr *maskedFieldRepeatTracker) bool {
		if !hasReqHash || tr.hasNonAppValue || tr.noDedup || tr.overflow || tr.raw.overflow {
			return false
		}
		if fieldDedupState != nil {
			if st, ok := fieldDedupState[field]; ok {
				return st == 2
			}
			dup := tr.markReqHashSeen(reqHash)
			if dup {
				fieldDedupState[field] = 2
			} else {
				fieldDedupState[field] = 1
			}
			return dup
		}
		for i := 0; i < smallFieldN; i++ {
			if smallFieldNames[i] == field {
				return smallFieldStates[i] == 2
			}
		}
		dup := tr.markReqHashSeen(reqHash)
		var st uint8 = 1
		if dup {
			st = 2
		}
		if smallFieldN < len(smallFieldNames) {
			smallFieldNames[smallFieldN] = field
			smallFieldStates[smallFieldN] = st
			smallFieldN++
		} else {
			fieldDedupState = make(map[string]uint8, 16)
			for i := 0; i < smallFieldN; i++ {
				fieldDedupState[smallFieldNames[i]] = smallFieldStates[i]
			}
			fieldDedupState[field] = st
		}
		return dup
	}

	for _, e := range entries {
		if e.Field == "" {
			continue
		}
		if checkFields != nil {
			if _, want := checkFields[e.Field]; !want {
				if fieldEntryDisablesDedup(e.Field, e.Value, mayMaskPersonalData) {
					for cf := range checkFields {
						if !noDedupSamePlace(e.Field, cf) {
							continue
						}
						tr := fieldTrackers[cf]
						if tr == nil {
							tr = &maskedFieldRepeatTracker{}
							fieldTrackers[cf] = tr
						}
						tr.markNoDedup()
						if rawTr := fieldTrackers[rawPrefixedIDFieldPrefix+cf]; rawTr != nil {
							rawTr.markNoDedup()
						}
					}
				}
				continue
			}
		}
		if e.Value == "" {
			masked := mayMaskField(e.Field, "")
			noDedupEmpty := fieldEntryDisablesDedup(e.Field, "", mayMaskPersonalData)
			if masked || noDedupEmpty {
				tr := fieldTrackers[e.Field]
				if tr == nil {
					tr = &maskedFieldRepeatTracker{}
					fieldTrackers[e.Field] = tr
				}
				if masked {
					tr.hasMaskedObs = true
				}
				if noDedupEmpty {
					tr.markNoDedup()
					if rawTr := fieldTrackers[rawPrefixedIDFieldPrefix+e.Field]; rawTr != nil {
						rawTr.markNoDedup()
					}
				}
			}
			continue
		}
		if largeSeen != nil {
			if _, dup := largeSeen[e]; dup {
				continue
			}
			largeSeen[e] = struct{}{}
		} else {
			dup := false
			for i := 0; i < smallN; i++ {
				if smallSeen[i] == e {
					dup = true
					break
				}
			}
			if dup {
				continue
			}
			if smallN < len(smallSeen) {
				smallSeen[smallN] = e
				smallN++
			} else {
				largeSeen = make(map[ClearIDEntry]struct{}, 16)
				for i := 0; i < smallN; i++ {
					largeSeen[smallSeen[i]] = struct{}{}
				}
				largeSeen[e] = struct{}{}
			}
		}

		tr := fieldTrackers[e.Field]
		if tr == nil {
			tr = &maskedFieldRepeatTracker{}
			fieldTrackers[e.Field] = tr
		}
		// Rule 6: when a field mixes static identity text with a structured
		// request ID (e.g. "cust-a <uuid>" or "cart:cust-a:<uuid>"), count the
		// remaining REST rather than the whole string. Rest empty (only an ID)
		// keeps counting the raw value as before. When a non-pod structured ID
		// (UUID/ULID/ObjectID/KSUID/hex) was stripped alongside a non-empty
		// prefix (e.g. "cust-<uuid>"), also track the raw value under a
		// companion key so repeating prefixed customer UUIDs (A, A, B -> C)
		// satisfy Step 2 (a)-(c) while fresh per-call prefixed UUIDs
		// (req-<uuid1..3>) and same-prefix K8s Deployment pods remain allowed.
		rawTrimmed := strings.TrimSpace(e.Value)
		statVal := rawTrimmed
		trackRawPrefixed := false
		rest, hadID, hadNonPod := dynamicval.StripStructuredIDsClassified(e.Value)
		if hadID && rest != "" {
			statVal = rest
			tr.hasRecordedPiece = true
			trackRawPrefixed = hadNonPod
		}
		if markMockFieldSeen(e.Field) {
			tr.mockCount++
		}
		tr.exemptKinds = classifySingleValueExemptKinds(tr.exemptKinds, e.Field, rawTrimmed, statVal, hadID, hadNonPod, recordedAt)
		isAppMade := dynamicval.IsAppMadePerStartValue(e.Field, statVal)
		// WHO fields, WHO-prefixed values, and places masked as personal data
		// are never counted once, regardless of whether this observation is app-made.
		noDedup := fieldEntryDisablesDedup(e.Field, e.Value, mayMaskPersonalData)
		if noDedup {
			tr.markNoDedup()
			if rawTr := fieldTrackers[rawPrefixedIDFieldPrefix+e.Field]; rawTr != nil {
				rawTr.markNoDedup()
			}
		}
		skipAppMade := false
		if isAppMade && !tr.noDedup {
			skipAppMade = lookupFieldDedup(e.Field, tr)
		}
		h := hashMaskedFieldValue(statVal)
		tr.observeWithOwnerAndDedup(h, isAppMade, ownerTest, skipAppMade)
		tr.observeEarliestTime(h, recordedAt, isAppMade, skipAppMade)
		if !tr.hasMaskedObs && mayMaskField(e.Field, e.Value) {
			tr.hasMaskedObs = true
		}
		if bucketID != 0 {
			spanEligible := isPauseBucket && isJobAcrossTestEligible(e.Field, statVal)
			var rhClear maskedValueHash
			var hasRest bool
			if spanEligible && tr.needsBucketSpanRest(h, isAppMade, skipAppMade) {
				rhClear, hasRest = clearRestForField(e.Field)
			}
			tr.observeBucket(bucketID, h, isAppMade, skipAppMade, spanEligible, rhClear, hasRest)
		} else {
			tr.hasUnbucketed = true
		}
		if trackRawPrefixed {
			rawKey := rawPrefixedIDFieldPrefix + e.Field
			rawTr := fieldTrackers[rawKey]
			if rawTr == nil {
				rawTr = &maskedFieldRepeatTracker{}
				fieldTrackers[rawKey] = rawTr
			}
			if markMockFieldSeen(rawKey) {
				rawTr.mockCount++
			}
			rawTr.exemptKinds = classifySingleValueExemptKinds(rawTr.exemptKinds, e.Field, rawTrimmed, rawTrimmed, hadID, hadNonPod, recordedAt)
			rawAppMade := dynamicval.IsAppMadePerStartValue(e.Field, rawTrimmed)
			if noDedup || tr.noDedup {
				rawTr.markNoDedup()
			}
			rawSkip := false
			if rawAppMade && !rawTr.noDedup {
				rawSkip = lookupFieldDedup(rawKey, rawTr)
			}
			rh := hashMaskedFieldValue(rawTrimmed)
			rawTr.observeWithOwnerAndDedup(rh, rawAppMade, ownerTest, rawSkip)
			rawTr.observeEarliestTime(rh, recordedAt, rawAppMade, rawSkip)
			if !rawTr.hasMaskedObs && mayMaskField(e.Field, e.Value) {
				rawTr.hasMaskedObs = true
			}
			if bucketID != 0 {
				rawSpanEligible := isPauseBucket && isJobAcrossTestEligible(e.Field, rawTrimmed)
				var rhClear maskedValueHash
				var hasRest bool
				if rawSpanEligible && rawTr.needsBucketSpanRest(rh, rawAppMade, rawSkip) {
					rhClear, hasRest = clearRestForField(e.Field)
				}
				rawTr.observeBucket(bucketID, rh, rawAppMade, rawSkip, rawSpanEligible, rhClear, hasRest)
			} else {
				rawTr.hasUnbucketed = true
			}
		}
	}
}

func writeFramedString(h hash.Hash, tag byte, s string) {
	var hdr [9]byte
	hdr[0] = tag
	binary.BigEndian.PutUint64(hdr[1:9], uint64(len(s)))
	_, _ = h.Write(hdr[:])
	_, _ = h.Write([]byte(s))
}

func writeFramedBytes(h hash.Hash, tag byte, b []byte) {
	var hdr [9]byte
	hdr[0] = tag
	binary.BigEndian.PutUint64(hdr[1:9], uint64(len(b)))
	_, _ = h.Write(hdr[:])
	_, _ = h.Write(b)
}

func writeSortedStringMap(h hash.Hash, tag byte, mp map[string]string) {
	var hdr [9]byte
	hdr[0] = tag
	binary.BigEndian.PutUint64(hdr[1:9], uint64(len(mp)))
	_, _ = h.Write(hdr[:])
	if len(mp) == 0 {
		return
	}
	keys := make([]string, 0, len(mp))
	for k := range mp {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		writeFramedString(h, 'k', k)
		writeFramedString(h, 'v', mp[k])
	}
}

// RequestHashPayloadFunc returns canonical request payload bytes for m with
// protocol-specific transport counters stripped (for example, Kafka's running
// correlationId or gRPC/HTTP/2 stream IDs) while keeping every real request
// field, key, header, and body byte intact. Returning (nil, false) or an empty
// slice falls back to the default maskedMockRequestHash behavior.
type RequestHashPayloadFunc func(m *models.Mock) ([]byte, bool)

var (
	requestHashPayloadMu     sync.RWMutex
	requestHashPayloadByKind map[models.Kind]RequestHashPayloadFunc
	requestHashPayloadGen    atomic.Uint64
)

// RegisterRequestHashPayload registers an optional per-protocol hook used by
// maskedMockRequestHash to strip running transport counters before hashing.
// Passing fn == nil removes the hook for kind (restoring default hashing).
// Returns the previously registered hook for kind, if any.
func RegisterRequestHashPayload(kind models.Kind, fn RequestHashPayloadFunc) RequestHashPayloadFunc {
	if kind == "" {
		return nil
	}
	requestHashPayloadMu.Lock()
	var prev RequestHashPayloadFunc
	if requestHashPayloadByKind != nil {
		prev = requestHashPayloadByKind[kind]
	}
	if fn == nil {
		delete(requestHashPayloadByKind, kind)
	} else {
		if requestHashPayloadByKind == nil {
			requestHashPayloadByKind = make(map[models.Kind]RequestHashPayloadFunc, 4)
		}
		requestHashPayloadByKind[kind] = fn
	}
	requestHashPayloadGen.Add(1)
	requestHashPayloadMu.Unlock()
	return prev
}

func requestHashPayloadHookFor(kind models.Kind) RequestHashPayloadFunc {
	if kind == "" {
		return nil
	}
	requestHashPayloadMu.RLock()
	fn := requestHashPayloadByKind[kind]
	requestHashPayloadMu.RUnlock()
	return fn
}

func currentRequestHashPayloadGen() uint64 {
	return requestHashPayloadGen.Load()
}

// maskedMockRequestHash computes a 128-bit digest of m's full request payload
// plus its extracted clear-ID entries so byte-identical recordings share one
// hash and count once in app-made repeat statistics. Returns ok=false when
// request bytes are offloaded, undecoded, or use an unrecognized packet type.
func maskedMockRequestHash(m *models.Mock, entries []ClearIDEntry) (maskedValueHash, bool) {
	if m == nil {
		return maskedValueHash{}, false
	}
	h := sha256.New()
	writeFramedString(h, 'K', string(m.Kind))

	usedCustomPayload := false
	if hook := requestHashPayloadHookFor(m.Kind); hook != nil {
		if payload, ok := hook(m); ok && len(payload) > 0 {
			writeFramedBytes(h, 'C', payload)
			usedCustomPayload = true
		}
	}

	if !usedCustomPayload {
		switch {
		case m.Spec.HTTPReq != nil:
			r := m.Spec.HTTPReq
			if r.BodyRef != (models.BodyRef{}) || r.BodyUndecoded || r.Binary != "" {
				return maskedValueHash{}, false
			}
			if r.Body == "" && len(r.BodyRaw) == 0 && len(r.Header) == 0 && len(r.URLParams) == 0 && len(r.Form) == 0 && strings.IndexByte(r.URL, '?') < 0 {
				return maskedValueHash{}, false
			}
			writeFramedString(h, 'H', string(r.Method))
			writeFramedString(h, 'U', r.URL)
			writeFramedString(h, 'B', r.Body)
			writeFramedBytes(h, 'R', r.BodyRaw)
			writeSortedStringMap(h, 'M', r.Header)
			writeSortedStringMap(h, 'P', r.URLParams)
			for _, fd := range r.Form {
				writeFramedString(h, 'f', fd.Key)
				for _, v := range fd.Values {
					writeFramedString(h, 'a', v)
				}
				for _, p := range fd.Paths {
					writeFramedString(h, 'p', p)
				}
			}

		case m.Spec.HTTP2Req != nil:
			r := m.Spec.HTTP2Req
			writeFramedString(h, '2', string(r.Method))
			writeFramedString(h, 'A', r.Authority)
			writeFramedString(h, 'S', r.Scheme)
			writeFramedString(h, 'U', r.URL)
			writeFramedString(h, 'B', r.Body)
			writeSortedStringMap(h, 'M', r.Headers)

		case m.Spec.GRPCReq != nil:
			r := m.Spec.GRPCReq
			if r.NoMessages {
				writeFramedString(h, 'G', "empty")
			} else {
				writeFramedString(h, 'G', "msgs")
			}
			writeSortedStringMap(h, 'P', r.Headers.PseudoHeaders)
			writeSortedStringMap(h, 'O', r.Headers.OrdinaryHeaders)
			writeFramedString(h, 'D', r.Body.DecodedData)
			var buf [12]byte
			binary.BigEndian.PutUint64(buf[0:8], uint64(r.Body.CompressionFlag))
			binary.BigEndian.PutUint32(buf[8:12], r.Body.MessageLength)
			_, _ = h.Write(buf[:])
			for _, msg := range r.AdditionalMessages {
				writeFramedString(h, 'D', msg.DecodedData)
				binary.BigEndian.PutUint64(buf[0:8], uint64(msg.CompressionFlag))
				binary.BigEndian.PutUint32(buf[8:12], msg.MessageLength)
				_, _ = h.Write(buf[:])
			}

		case len(m.Spec.GenericRequests) > 0:
			writeFramedString(h, 'W', strconv.Itoa(len(m.Spec.GenericRequests)))
			for _, req := range m.Spec.GenericRequests {
				writeFramedString(h, 'L', strconv.Itoa(len(req.Message)))
				for _, msg := range req.Message {
					writeFramedString(h, 'T', msg.Type)
					writeFramedString(h, 'D', msg.Data)
				}
			}

		case len(m.Spec.MySQLRequests) > 0:
			writeFramedString(h, 'Q', strconv.Itoa(len(m.Spec.MySQLRequests)))
			for _, req := range m.Spec.MySQLRequests {
				writeFramedString(h, 'S', req.StoredQuery())
				switch pkt := req.Message.(type) {
				case *mysql.QueryPacket:
					if pkt == nil {
						return maskedValueHash{}, false
					}
					writeFramedString(h, 'q', pkt.Query)
					writeFramedString(h, 'l', pkt.LegacyQuery)
				case mysql.QueryPacket:
					writeFramedString(h, 'q', pkt.Query)
					writeFramedString(h, 'l', pkt.LegacyQuery)
				case *mysql.StmtPreparePacket:
					if pkt == nil {
						return maskedValueHash{}, false
					}
					writeFramedString(h, 'p', pkt.Query)
				case mysql.StmtPreparePacket:
					writeFramedString(h, 'p', pkt.Query)
				case *mysql.StmtExecutePacket:
					if pkt == nil {
						return maskedValueHash{}, false
					}
					b, err := json.Marshal(pkt.Parameters)
					if err != nil {
						return maskedValueHash{}, false
					}
					writeFramedBytes(h, 'e', b)
				case mysql.StmtExecutePacket:
					b, err := json.Marshal(pkt.Parameters)
					if err != nil {
						return maskedValueHash{}, false
					}
					writeFramedBytes(h, 'e', b)
				default:
					return maskedValueHash{}, false
				}
			}

		case m.Spec.PostgresV3 != nil:
			pg := m.Spec.PostgresV3
			if pg.Query == nil {
				return maskedValueHash{}, false
			}
			writeFramedString(h, '3', pg.Type)
			writeFramedString(h, 'Q', pg.Query.SQLNormalized)
			bBind, err := json.Marshal(pg.Query.BindValues)
			if err != nil {
				return maskedValueHash{}, false
			}
			writeFramedBytes(h, 'b', bBind)
			bLit, err := json.Marshal(pg.Query.Literals)
			if err != nil {
				return maskedValueHash{}, false
			}
			writeFramedBytes(h, 'l', bLit)

		case len(m.Spec.MongoRequests) > 0:
			writeFramedString(h, 'M', strconv.Itoa(len(m.Spec.MongoRequests)))
			for _, req := range m.Spec.MongoRequests {
				switch msg := req.Message.(type) {
				case *models.MongoOpMessage:
					if msg == nil {
						return maskedValueHash{}, false
					}
					writeFramedString(h, 'f', strconv.Itoa(msg.FlagBits))
					for _, sec := range msg.Sections {
						writeFramedString(h, 's', sec)
					}
				case *models.MongoOpQuery:
					if msg == nil {
						return maskedValueHash{}, false
					}
					writeFramedString(h, 'c', msg.FullCollectionName)
					writeFramedString(h, 'q', msg.Query)
					writeFramedString(h, 'r', msg.ReturnFieldsSelector)
				default:
					return maskedValueHash{}, false
				}
			}

		default:
			return maskedValueHash{}, false
		}
	}

	// Include canonical sorted extracted entries so synthetic test mocks with
	// constant stub request fields and varying Metadata entries never collide.
	if len(entries) > 0 {
		sorted := make([]ClearIDEntry, len(entries))
		copy(sorted, entries)
		sort.Slice(sorted, func(i, j int) bool {
			if sorted[i].Field != sorted[j].Field {
				return sorted[i].Field < sorted[j].Field
			}
			return sorted[i].Value < sorted[j].Value
		})
		for _, e := range sorted {
			writeFramedString(h, 'E', e.Field)
			writeFramedString(h, 'V', e.Value)
		}
	}

	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return maskedValueHash{
		hi: binary.BigEndian.Uint64(sum[0:8]),
		lo: binary.BigEndian.Uint64(sum[8:16]),
	}, true
}

// hasRefusedUnrecordedClearValue reports whether any live clear-text entry in
// unrecorded (recorded nowhere at its field in this shape, not derived from a
// delivered fake, and not a moved clock timestamp or measured runtime value)
// targets a field whose recorded values in this shape both repeat across
// recordings and contain two or more distinct values.
func hasRefusedUnrecordedClearValue(
	db MockMemDb,
	fakes *mocknoise.DeliveredFakes,
	liveNonFake []ClearIDEntry,
	unrecorded []ClearIDEntry,
	ownUnusedInOrder []*models.Mock,
	shapeHintMocks []*models.Mock,
	extractClearIDs func(*models.Mock) []ClearIDEntry,
	getRule5 func() *LearnedMarkRule5Lookup,
) bool {
	// Collect valid own mocks and a recorded sample value per field for
	// timestamp/measured classification (never touching start-up or foreign rows).
	var sample *models.Mock
	var sampleEntries []ClearIDEntry
	var validOwn []*models.Mock
	var ownSampleVals map[string]string
	var ownSampleMock map[string]*models.Mock
	var ownRestByField map[string]map[string]struct{}
	var ownStrippedRestByField map[string]map[string]struct{}
	for _, m := range ownUnusedInOrder {
		if m == nil {
			continue
		}
		if IsOutsideEveryTestRecording(db, m) || MappedToOtherTest(db, m.Name) {
			continue
		}
		if o, ok := db.(TestOwner); ok && !o.OwnedByOpenTest(m) {
			continue
		}
		validOwn = append(validOwn, m)
		if sample == nil {
			sample = m
		}
	}
	if sample == nil {
		return false
	}

	// When db is present, route Case D through the shared RefusesField helper
	// directly (deferring <=4-digit/rest exemptions until after Step 1 origin,
	// and evaluating every own candidate's recorded value at each unrecorded
	// field so a URL customer on recording 2 cannot be missed).
	if db != nil {
		// Fast skip when every unrecorded entry is a derived delivered fake so
		// we do not even build ownValsByField or LearnedMarkRule5Lookup.
		var unrecFields map[string]struct{}
		for _, e := range unrecorded {
			if e.Field == "" || fakes.IsDerivedFromLiveFake(e.Value) {
				continue
			}
			if unrecFields == nil {
				unrecFields = make(map[string]struct{}, len(unrecorded))
			}
			unrecFields[e.Field] = struct{}{}
		}
		if len(unrecFields) == 0 {
			return false
		}
		rule5 := getRule5()
		if rule5 == nil {
			return false
		}
		type ownCandVal struct {
			mock *models.Mock
			val  string
		}
		ownValsByField := make(map[string][]ownCandVal, len(unrecFields))
		var seenMulti map[string]struct{}
		for _, m := range validOwn {
			ents := rule5.extractCached(m)
			if len(ents) == 0 {
				continue
			}
			// Fast path: collect only fields present in unrecFields. Avoid heap
			// allocations when a field appears once in ents (single-value field);
			// fall back to full multiset removal only when a field appears twice.
			hasDupUnrec := false
			for i, re := range ents {
				if re.Field == "" || re.Value == "" {
					continue
				}
				if _, want := unrecFields[re.Field]; !want {
					continue
				}
				for j := i + 1; j < len(ents); j++ {
					if ents[j].Field == re.Field && ents[j].Value != "" {
						hasDupUnrec = true
						break
					}
				}
				if hasDupUnrec {
					break
				}
			}
			if !hasDupUnrec {
				for _, re := range ents {
					if re.Field == "" || re.Value == "" {
						continue
					}
					if _, want := unrecFields[re.Field]; !want {
						continue
					}
					matchedLive := false
					for _, le := range liveNonFake {
						if le.Field == re.Field && le.Value == re.Value {
							matchedLive = true
							break
						}
					}
					if !matchedLive {
						ownValsByField[re.Field] = append(ownValsByField[re.Field], ownCandVal{mock: m, val: re.Value})
					}
				}
				continue
			}
			if seenMulti == nil {
				seenMulti = make(map[string]struct{}, len(unrecFields))
			} else {
				clear(seenMulti)
			}
			for _, re := range ents {
				if re.Field == "" || re.Value == "" {
					continue
				}
				if _, want := unrecFields[re.Field]; !want {
					continue
				}
				if _, done := seenMulti[re.Field]; done {
					continue
				}
				seenMulti[re.Field] = struct{}{}
				rem, _ := unmatchedRecordedValuesForField(ents, re.Field, liveNonFake)
				for _, rv := range rem {
					ownValsByField[re.Field] = append(ownValsByField[re.Field], ownCandVal{mock: m, val: rv})
				}
			}
		}
		for _, e := range unrecorded {
			if fakes.IsDerivedFromLiveFake(e.Value) {
				continue
			}
			cands := ownValsByField[e.Field]
			if len(cands) == 0 {
				if rule5.RefusesField(sample, e.Field, "", e.Value) {
					return true
				}
				continue
			}
			// If any own candidate already shares the exact Rule 6 rest (and is
			// not refused by Rule 5's repeating prefixed-UUID raw-value guard),
			// this unrecorded live value matches an own rest (Rule 6a -> allow).
			matchedRest := false
			for _, c := range cands {
				if applies, eq := learnedMarkRestCompare([]string{e.Value}, []string{c.val}); applies && eq {
					if !rule5.RefusesField(c.mock, e.Field, c.val, e.Value) {
						matchedRest = true
						break
					}
				}
			}
			if matchedRest {
				continue
			}
			// Ask the ordinary judge and Rule 5 per candidate; refuse the whole
			// call ONLY when EVERY candidate is refused (a sibling's Step 1 or
			// plain-word refusal never blocks a candidate that fits, e.g. a
			// masked field on recording 1 beside an inbound number on recording 2).
			anyCandAllowed := false
			for _, c := range cands {
				if rpm := rule5.requestPlaceMatcherFor(c.mock); rpm != nil && rpm.IsPlaceMasked(e.Field, c.val) {
					anyCandAllowed = true
					break
				}
				if v, decided := caseDOrdinaryJudgeVerdict(rule5, fakes, c.mock, e.Field, c.val, e.Value); decided {
					if v == dynamicval.VerdictAppMinted {
						anyCandAllowed = true
						break
					}
					if v == dynamicval.VerdictDifferent {
						continue
					}
				}
				refused, s1Match := rule5.refusesFieldDetailed(c.mock, e.Field, c.val, e.Value)
				if s1Match || !refused {
					anyCandAllowed = true
					break
				}
			}
			if !anyCandAllowed {
				return true
			}
		}
		return false
	}

	// Filter unrecorded entries (nil-db fallback only): skip cut/derived
	// fragments of delivered fakes, and skip moved clock timestamps or measured
	// runtime values via the shared dynamicval classifier.
	var checkFields map[string]struct{}
	nowClock := AppClockNow(db, time.Now())
	mockReplay := MockReplaySession(db)
	clockPin := dynamicValClockZonePin(db).Clone()

	ensureOwnSamples := func() {
		if ownSampleVals != nil {
			return
		}
		ownSampleVals = make(map[string]string, 8)
		ownSampleMock = make(map[string]*models.Mock, 8)
		for idx, m := range validOwn {
			ents := extractClearIDs(m)
			if idx == 0 {
				sampleEntries = ents
			}
			for _, re := range ents {
				if re.Field == "" || re.Value == "" {
					continue
				}
				if _, exists := ownSampleVals[re.Field]; !exists {
					ownSampleVals[re.Field] = re.Value
					ownSampleMock[re.Field] = m
				}
				if rRest, rHadID := dynamicval.StripStructuredIDs(re.Value); rHadID && rRest != "" {
					if ownRestByField == nil {
						ownRestByField = make(map[string]map[string]struct{}, 4)
					}
					if ownRestByField[re.Field] == nil {
						ownRestByField[re.Field] = make(map[string]struct{}, 4)
					}
					ownRestByField[re.Field][rRest] = struct{}{}
					if ownStrippedRestByField == nil {
						ownStrippedRestByField = make(map[string]map[string]struct{}, 4)
					}
					if ownStrippedRestByField[re.Field] == nil {
						ownStrippedRestByField[re.Field] = make(map[string]struct{}, 4)
					}
					ownStrippedRestByField[re.Field][rRest] = struct{}{}
				} else {
					if ownRestByField == nil {
						ownRestByField = make(map[string]map[string]struct{}, 4)
					}
					if ownRestByField[re.Field] == nil {
						ownRestByField[re.Field] = make(map[string]struct{}, 4)
					}
					ownRestByField[re.Field][strings.TrimSpace(re.Value)] = struct{}{}
				}
			}
		}
	}

	for _, e := range unrecorded {
		if fakes.IsDerivedFromLiveFake(e.Value) {
			continue
		}
		ensureOwnSamples()
		if lRest, lHadID := dynamicval.StripStructuredIDs(e.Value); lHadID && lRest != "" {
			if rests := ownRestByField[e.Field]; rests != nil {
				if _, ok := rests[lRest]; ok {
					continue
				}
			}
		} else if rests := ownStrippedRestByField[e.Field]; rests != nil {
			if _, ok := rests[strings.TrimSpace(e.Value)]; ok {
				continue
			}
		}
		if recVal, hasRec := ownSampleVals[e.Field]; hasRec {
			recTime := mockRecordedTime(ownSampleMock[e.Field])
			if isMaskedClockOrMeasuredDiff(e.Field, recVal, e.Value, recTime, nowClock, mockReplay, clockPin) {
				continue
			}
			if appliesRule6, restEqual := learnedMarkRestCompare([]string{e.Value}, []string{recVal}); appliesRule6 {
				if restEqual || isRule6RestExempt(
					e.Field, stripRule6Rest(recVal), stripRule6Rest(e.Value),
					fakes, nil, recTime, nowClock, mockReplay, clockPin,
				) {
					continue
				}
			}
		}
		if checkFields == nil {
			checkFields = make(map[string]struct{}, len(unrecorded))
		}
		checkFields[e.Field] = struct{}{}
	}
	if len(checkFields) == 0 {
		return false
	}

	// Whole-shape path: when db supports RecordedSetRanger, consult the
	// per-(store, setGen, kind) singleflight-shared whole-shape summary map
	// built once per set generation. Incomplete scans never refuse.
	if hasKindRecordedSetRanger(db) {
		shapes, incomplete := getOrBuildWholeShapeRepeatSummaries(db, sample.Kind, extractClearIDs)
		if incomplete || shapes == nil {
			return false
		}
		// Look up the sample's shape bucket (and any distinct shape bucket
		// represented in validOwn, e.g. if an optional field was omitted on one
		// own mock). Unknown shape -> never refuse.
		checkedKey := make(map[string]struct{}, 2)
		needLocalFallback := false
		for idx, m := range validOwn {
			var ents []ClearIDEntry
			if idx == 0 && sampleEntries != nil {
				ents = sampleEntries
			} else {
				ents = extractClearIDs(m)
			}
			sk, known := maskedFallbackShapeKeyOf(m, ents)
			if !known {
				continue
			}
			if _, seen := checkedKey[sk]; seen {
				continue
			}
			checkedKey[sk] = struct{}{}
			fm, found := shapes.lookup(sk)
			if !found {
				// Fail closed ONLY on a proven wiring/extractor mismatch: the
				// mock WAS visited during the whole-set range yet its current
				// shapeKey is absent from the summary built under the same key.
				// If the mock was staged outside the ranged set (for example
				// via ServeExactTest without SetRecordedOfKind), fall back to
				// the local in-memory tracker rather than refusing valid own
				// recordings.
				if m.Name != "" && shapes.wasVisited(m.Name) {
					return true
				}
				needLocalFallback = true
				continue
			}
			for f := range checkFields {
				if sum, exists := fm.lookup(f); exists && (sum.shouldRefuse() || sum.shouldRefuseCompoundRest()) {
					return true
				}
			}
		}
		if !needLocalFallback {
			return false
		}
	}

	// Fallback path for in-memory stores without RecordedSetRanger (such as
	// minimal unit test doubles or SelectOwnMaskedShapeFallback with
	// allShapeMocks): inspect validOwn + shapeHintMocks + same-shape spent own
	// recordings from OwnedRecordings(), keeping distinct operation shapes
	// (including wants-an-answer vs fire-and-forget) strictly isolated.
	trackersByShape := make(map[string]map[string]*maskedFieldRepeatTracker, 2)
	rpmStore := newLabelMaskRPMStore()
	visitedPtr := make(map[*models.Mock]struct{}, len(validOwn)+len(shapeHintMocks))
	visitedName := make(map[string]struct{}, len(validOwn)+len(shapeHintMocks))
	markVisited := func(m *models.Mock) bool {
		if m == nil {
			return false
		}
		if _, dup := visitedPtr[m]; dup {
			return false
		}
		if m.Name != "" {
			if _, dup := visitedName[m.Name]; dup {
				return false
			}
			visitedName[m.Name] = struct{}{}
		}
		visitedPtr[m] = struct{}{}
		return true
	}
	observeInMem := func(m *models.Mock, ents []ClearIDEntry, sk string) {
		ft := trackersByShape[sk]
		if ft == nil {
			ft = make(map[string]*maskedFieldRepeatTracker, len(checkFields))
			trackersByShape[sk] = ft
		}
		observeMockEntriesIntoTrackersWithBucketAndRPMStore(m, ents, checkFields, ft, maskedMockOwnerTestKey(db, m), 0, rpmStore)
	}

	ownShapeKeys := make(map[string]struct{}, 2)
	hasUnknownOwnShape := false
	for idx, m := range validOwn {
		if !markVisited(m) {
			continue
		}
		var ents []ClearIDEntry
		if idx == 0 && sampleEntries != nil {
			ents = sampleEntries
		} else {
			ents = extractClearIDs(m)
		}
		if sk, known := maskedFallbackShapeKeyOf(m, ents); known {
			ownShapeKeys[sk] = struct{}{}
			observeInMem(m, ents, sk)
		} else {
			hasUnknownOwnShape = true
			observeInMem(m, ents, "")
		}
	}

	for _, m := range shapeHintMocks {
		if m == nil {
			continue
		}
		if !markVisited(m) {
			continue
		}
		ents := extractClearIDs(m)
		if sk, known := maskedFallbackShapeKeyOf(m, ents); known {
			if len(ownShapeKeys) > 0 {
				if _, match := ownShapeKeys[sk]; !match {
					continue
				}
			}
			observeInMem(m, ents, sk)
		} else if hasUnknownOwnShape || len(ownShapeKeys) == 0 {
			observeInMem(m, ents, "")
		}
	}

	// Recover already-used own recordings of the EXACT same shape from
	// OwnedRecordings when callers pre-filtered ownUnusedInOrder (e.g. C
	// between or C last). Unknown shape -> never count.
	if len(ownShapeKeys) > 0 {
		if ol, ok := db.(OwnedLister); ok {
			if _, owned, hasOwned := ol.OwnedRecordings(); hasOwned && len(owned) > 0 {
				for _, m := range owned {
					if m == nil {
						continue
					}
					if _, dup := visitedPtr[m]; dup {
						continue
					}
					if m.Name != "" {
						if _, dup := visitedName[m.Name]; dup {
							continue
						}
					}
					if MappedToOtherTest(db, m.Name) {
						continue
					}
					if !IsRecordingUsed(db, m) {
						continue
					}
					if m.Kind != sample.Kind {
						continue
					}
					ents := extractClearIDs(m)
					sk, known := maskedFallbackShapeKeyOf(m, ents)
					if !known {
						continue
					}
					if _, match := ownShapeKeys[sk]; !match {
						continue
					}
					if !markVisited(m) {
						continue
					}
					observeInMem(m, ents, sk)
				}
			}
		}
	}

	for _, ft := range trackersByShape {
		propagateNoDedupAcrossTrackers(ft)
		for _, tr := range ft {
			sum := tr.summary()
			if sum.shouldRefuse() || sum.shouldRefuseCompoundRest() {
				return true
			}
		}
	}
	return false
}

// refusedCompoundRestFields returns the subset of fields in compoundEntries
// whose whole-shape summary carries at least one recorded structured ID piece
// and two or more distinct rests (so compound rest mismatches must be refused).
// Incomplete statistics, zero recorded pieces, or a single rest across the
// whole shape never refuse.
func refusedCompoundRestFields(
	db MockMemDb,
	compoundEntries []ClearIDEntry,
	ownUnusedInOrder []*models.Mock,
	shapeHintMocks []*models.Mock,
	extractClearIDs func(*models.Mock) []ClearIDEntry,
) map[string]struct{} {
	if len(compoundEntries) == 0 || extractClearIDs == nil {
		return nil
	}
	var validOwn []*models.Mock
	for _, m := range ownUnusedInOrder {
		if m == nil {
			continue
		}
		if IsOutsideEveryTestRecording(db, m) || MappedToOtherTest(db, m.Name) {
			continue
		}
		if o, ok := db.(TestOwner); ok && !o.OwnedByOpenTest(m) {
			continue
		}
		validOwn = append(validOwn, m)
	}
	if len(validOwn) == 0 {
		return nil
	}
	checkFields := make(map[string]struct{}, len(compoundEntries))
	for _, e := range compoundEntries {
		if e.Field != "" {
			checkFields[e.Field] = struct{}{}
		}
	}
	if len(checkFields) == 0 {
		return nil
	}

	var refused map[string]struct{}
	addRefused := func(f string) {
		if refused == nil {
			refused = make(map[string]struct{}, len(checkFields))
		}
		refused[f] = struct{}{}
	}

	if hasKindRecordedSetRanger(db) {
		shapes, incomplete := getOrBuildWholeShapeRepeatSummaries(db, validOwn[0].Kind, extractClearIDs)
		if incomplete || shapes == nil {
			return nil
		}
		checkedKey := make(map[string]struct{}, 2)
		needLocalFallback := false
		for _, m := range validOwn {
			ents := extractClearIDs(m)
			sk, known := maskedFallbackShapeKeyOf(m, ents)
			if !known {
				continue
			}
			if _, seen := checkedKey[sk]; seen {
				continue
			}
			checkedKey[sk] = struct{}{}
			fm, found := shapes.lookup(sk)
			if !found {
				if m.Name != "" && shapes.wasVisited(m.Name) {
					for f := range checkFields {
						addRefused(f)
					}
					return refused
				}
				needLocalFallback = true
				continue
			}
			for f := range checkFields {
				if sum, exists := fm.lookup(f); exists && sum.shouldRefuseCompoundRest() {
					addRefused(f)
				}
			}
		}
		if !needLocalFallback {
			return refused
		}
	}

	trackersByShape := make(map[string]map[string]*maskedFieldRepeatTracker, 2)
	rpmStore := newLabelMaskRPMStore()
	visitedPtr := make(map[*models.Mock]struct{}, len(validOwn)+len(shapeHintMocks))
	visitedName := make(map[string]struct{}, len(validOwn)+len(shapeHintMocks))
	markVisited := func(m *models.Mock) bool {
		if m == nil {
			return false
		}
		if _, dup := visitedPtr[m]; dup {
			return false
		}
		if m.Name != "" {
			if _, dup := visitedName[m.Name]; dup {
				return false
			}
			visitedName[m.Name] = struct{}{}
		}
		visitedPtr[m] = struct{}{}
		return true
	}
	observeInMem := func(m *models.Mock, ents []ClearIDEntry, sk string) {
		ft := trackersByShape[sk]
		if ft == nil {
			ft = make(map[string]*maskedFieldRepeatTracker, len(checkFields))
			trackersByShape[sk] = ft
		}
		observeMockEntriesIntoTrackersWithBucketAndRPMStore(m, ents, checkFields, ft, maskedMockOwnerTestKey(db, m), 0, rpmStore)
	}
	ownShapeKeys := make(map[string]struct{}, 2)
	hasUnknownOwnShape := false
	for _, m := range validOwn {
		if !markVisited(m) {
			continue
		}
		ents := extractClearIDs(m)
		if sk, known := maskedFallbackShapeKeyOf(m, ents); known {
			ownShapeKeys[sk] = struct{}{}
			observeInMem(m, ents, sk)
		} else {
			hasUnknownOwnShape = true
			observeInMem(m, ents, "")
		}
	}
	for _, m := range shapeHintMocks {
		if !markVisited(m) {
			continue
		}
		ents := extractClearIDs(m)
		if sk, known := maskedFallbackShapeKeyOf(m, ents); known {
			if len(ownShapeKeys) > 0 {
				if _, match := ownShapeKeys[sk]; !match {
					continue
				}
			}
			observeInMem(m, ents, sk)
		} else if hasUnknownOwnShape || len(ownShapeKeys) == 0 {
			observeInMem(m, ents, "")
		}
	}
	for _, ft := range trackersByShape {
		propagateNoDedupAcrossTrackers(ft)
		for f, tr := range ft {
			if tr.summary().shouldRefuseCompoundRest() {
				addRefused(f)
			}
		}
	}
	return refused
}

func isMaskedClockOrMeasuredDiff(
	field, recVal, liveVal string,
	recordedAt, now time.Time,
	mockReplay bool,
	clockPin *dynamicval.ClockZonePin,
) bool {
	if recVal == "" || liveVal == "" || recVal == liveVal {
		return false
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
	verdict, kind, _ := dynamicval.MatchFieldValueVerdict(field, recVal, liveVal, opts)
	return verdict != dynamicval.VerdictDifferent &&
		(kind == dynamicval.KindTimestamp || kind == dynamicval.KindMeasured)
}

func mockRecordedTime(m *models.Mock) time.Time {
	if m == nil {
		return time.Time{}
	}
	if !m.Spec.ReqTimestampMock.IsZero() {
		return m.Spec.ReqTimestampMock
	}
	if m.Spec.HTTPReq != nil && !m.Spec.HTTPReq.Timestamp.IsZero() {
		return m.Spec.HTTPReq.Timestamp
	}
	if m.Spec.HTTP2Req != nil && !m.Spec.HTTP2Req.Timestamp.IsZero() {
		return m.Spec.HTTP2Req.Timestamp
	}
	if m.Spec.GRPCReq != nil && !m.Spec.GRPCReq.Timestamp.IsZero() {
		return m.Spec.GRPCReq.Timestamp
	}
	if m.Spec.Created > 0 {
		return time.Unix(m.Spec.Created, 0)
	}
	return time.Time{}
}

// maskedFallbackShapeKeyOf derives an exact per-statement / per-route shape key
// for m so recordings of different statements, routes, or operations never mix
// in whole-shape repeat counts. Returns ("", false) when the mock's shape
// cannot be determined safely (unknown shape = never count or mix).
func maskedFallbackShapeKeyOf(m *models.Mock, entries []ClearIDEntry) (string, bool) {
	if m == nil || len(entries) == 0 {
		return "", false
	}
	fieldSig := canonicalMaskedFieldSignature(entries)
	if fieldSig == "" {
		return "", false
	}

	var b strings.Builder
	b.WriteString(string(m.Kind))
	b.WriteByte(0)

	switch {
	case m.Spec.HTTPReq != nil:
		b.WriteString("http|")
		b.WriteString(string(m.Spec.HTTPReq.Method))
		b.WriteByte('|')
		b.WriteString(canonicalMaskedHTTPURL(m.Spec.HTTPReq.URL))
		appendMaskedHTTPRPCHeaders(&b, m.Spec.HTTPReq.Header)
		b.WriteByte(0)
		b.WriteString(fieldSig)
		return b.String(), true

	case m.Spec.HTTP2Req != nil:
		b.WriteString("h2|")
		b.WriteString(string(m.Spec.HTTP2Req.Method))
		b.WriteByte('|')
		if auth := strings.ToLower(strings.TrimSpace(m.Spec.HTTP2Req.Authority)); auth != "" {
			b.WriteString(auth)
			b.WriteByte('|')
		}
		b.WriteString(canonicalMaskedHTTPURL(m.Spec.HTTP2Req.URL))
		appendMaskedHTTPRPCHeaders(&b, m.Spec.HTTP2Req.Headers)
		b.WriteByte(0)
		b.WriteString(fieldSig)
		return b.String(), true

	case m.Spec.GRPCReq != nil:
		p := strings.TrimSpace(m.Spec.GRPCReq.Headers.PseudoHeaders[":path"])
		if p == "" {
			return "", false
		}
		b.WriteString("grpc|")
		b.WriteString(p)
		b.WriteByte(0)
		b.WriteString(fieldSig)
		return b.String(), true

	case len(m.Spec.MySQLRequests) > 0:
		skel := extractMySQLStatementSkeleton(m)
		if skel == "" {
			return "", false
		}
		b.WriteString("mysql|")
		b.WriteString(skel)
		b.WriteByte(0)
		b.WriteString(fieldSig)
		return b.String(), true

	case m.Spec.PostgresV3 != nil:
		skel := extractPostgresV3Skeleton(m)
		if skel == "" {
			return "", false
		}
		b.WriteString("pg3|")
		b.WriteString(skel)
		b.WriteByte(0)
		b.WriteString(fieldSig)
		return b.String(), true

	case len(m.Spec.PostgresRequestsV2) > 0:
		skel := extractMetadataSQLSkeleton(m.Spec.Metadata)
		if skel == "" {
			return "", false
		}
		b.WriteString("pg2|")
		b.WriteString(skel)
		b.WriteByte(0)
		b.WriteString(fieldSig)
		return b.String(), true

	case len(m.Spec.MongoRequests) > 0:
		metaSig := structuralMetadataSignature(m.Spec.Metadata)
		if metaSig == "" {
			return "", false
		}
		b.WriteString("mongo|")
		b.WriteString(metaSig)
		appendMaskedWantsAnswerTag(&b, m)
		b.WriteByte(0)
		b.WriteString(fieldSig)
		return b.String(), true

	case len(m.Spec.GenericRequests) > 0:
		disc, ok := extractGenericOrWireDiscriminator(m, entries)
		if !ok {
			return "", false
		}
		b.WriteString("wire|")
		b.WriteString(disc)
		appendMaskedWantsAnswerTag(&b, m)
		b.WriteByte(0)
		b.WriteString(fieldSig)
		return b.String(), true

	default:
		// Synthetic/metadata-only mocks (e.g. unit tests with non-positional
		// named fields): require explicit non-positional field names or
		// structural metadata so unnamed positional mocks never mix.
		metaSig := structuralMetadataSignature(m.Spec.Metadata)
		if metaSig == "" && !entriesHaveNamedField(entries) {
			return "", false
		}
		b.WriteString("meta|")
		b.WriteString(metaSig)
		appendMaskedWantsAnswerTag(&b, m)
		b.WriteByte(0)
		b.WriteString(fieldSig)
		return b.String(), true
	}
}

func appendMaskedWantsAnswerTag(b *strings.Builder, m *models.Mock) {
	if maskedMockWantsAnswer(m) {
		b.WriteString("|ans=1")
	} else {
		b.WriteString("|ans=0")
	}
}

// maskedMockWantsAnswer reports whether m's recorded request expects a reply
// from the dependency (true) or is fire-and-forget / no-reply (false:
// Memcached noreply or binary quiet opcodes, MongoDB w:0 / moreToCome / legacy
// unacknowledged writes, Kafka Produce acks=0, or explicit metadata flags).
// Derived strictly from request payload and metadata so requests-only scans
// and in-memory mocks always produce identical operation keys.
func maskedMockWantsAnswer(m *models.Mock) bool {
	if m == nil {
		return true
	}
	if meta := m.Spec.Metadata; len(meta) > 0 {
		for _, k := range [...]string{"noreply", "no_reply", "quiet", "more_to_come"} {
			v := strings.ToLower(strings.TrimSpace(meta[k]))
			if v == "true" || v == "1" || v == "yes" {
				return false
			}
		}
		for _, k := range [...]string{"expect_response", "wants_answer"} {
			v := strings.ToLower(strings.TrimSpace(meta[k]))
			if v == "false" || v == "0" || v == "no" {
				return false
			}
		}
		for _, k := range [...]string{"acks", "required_acks", "kafka_acks", "w"} {
			if strings.TrimSpace(meta[k]) == "0" {
				return false
			}
		}
		if wc := strings.ToLower(strings.ReplaceAll(meta["write_concern"], " ", "")); wc != "" {
			if strings.Contains(wc, "w:0") || strings.Contains(wc, `"w":0`) || strings.Contains(wc, "unacknowledged") {
				return false
			}
		}
		for _, k := range [...]string{"operation", "command"} {
			op := strings.ToLower(strings.TrimSpace(meta[k]))
			if isQuietProtocolCommandName(op) {
				return false
			}
		}
	}
	if len(m.Spec.MongoRequests) > 0 {
		switch msg := m.Spec.MongoRequests[0].Message.(type) {
		case *models.MongoOpMessage:
			if msg != nil {
				if msg.FlagBits&0x0002 != 0 {
					return false
				}
				for _, sec := range msg.Sections {
					if mongoSectionHasW0(sec) {
						return false
					}
				}
			}
		case *models.MongoOpInsert, *models.MongoOpUpdate, *models.MongoOpDelete:
			return false
		}
	}
	if len(m.Spec.GenericRequests) > 0 && len(m.Spec.GenericRequests[0].Message) > 0 {
		msg0 := m.Spec.GenericRequests[0].Message[0]
		var raw []byte
		if strings.EqualFold(msg0.Type, "base64") || strings.EqualFold(msg0.Type, "binary") {
			if dec, ok := decodeBase64PayloadBytes(msg0.Data); ok {
				raw = dec
			}
		} else {
			raw = []byte(msg0.Data)
		}
		if len(raw) > 0 {
			if rawWireIsMemcachedNoReply(raw) {
				return false
			}
			if rawWireIsKafkaProduceAcksZero(m.Kind, raw) {
				return false
			}
		}
	}
	return true
}

func isQuietProtocolCommandName(op string) bool {
	if op == "" {
		return false
	}
	if strings.HasSuffix(op, "_noreply") || strings.HasSuffix(op, " noreply") {
		return true
	}
	switch op {
	case "setq", "addq", "replaceq", "deleteq", "incrementq", "decrementq",
		"quitq", "appendq", "prependq", "getq", "getkq", "gatq", "gatkq":
		return true
	}
	return false
}

func mongoSectionHasW0(sec string) bool {
	if !strings.Contains(sec, "writeConcern") {
		return false
	}
	compact := strings.ReplaceAll(strings.ReplaceAll(sec, " ", ""), "\t", "")
	idx := strings.Index(compact, `"writeConcern":{`)
	if idx < 0 {
		return false
	}
	rest := compact[idx:]
	if end := strings.IndexByte(rest, '}'); end > 0 {
		rest = rest[:end+1]
	}
	return strings.Contains(rest, `"w":0,`) || strings.Contains(rest, `"w":0}`) || strings.Contains(rest, `"w":{"$numberInt":"0"}`)
}

func rawWireIsMemcachedNoReply(raw []byte) bool {
	// Memcached / Couchbase binary protocol request magic 0x80 with quiet opcode.
	if len(raw) >= 24 && raw[0] == 0x80 {
		switch raw[1] {
		case 0x09, 0x0d, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x19, 0x1a, 0x1f, 0x24:
			return true
		}
		return false
	}
	// Memcached text protocol: first command line ends with "noreply".
	line := string(raw)
	if nl := strings.IndexAny(line, "\r\n"); nl >= 0 {
		line = line[:nl]
	}
	fields := strings.Fields(line)
	if len(fields) >= 2 && strings.EqualFold(fields[len(fields)-1], "noreply") {
		return true
	}
	return false
}

func rawWireIsKafkaProduceAcksZero(kind models.Kind, raw []byte) bool {
	trimmed := strings.TrimSpace(string(raw))
	if strings.HasPrefix(trimmed, "{") && (kind == models.KAFKA || strings.Contains(trimmed, `"apiKeyName"`)) {
		var frame struct {
			APIKeyName string `json:"apiKeyName"`
			Body       struct {
				Acks *int `json:"acks"`
			} `json:"body"`
		}
		if json.Unmarshal([]byte(trimmed), &frame) == nil &&
			strings.EqualFold(strings.TrimSpace(frame.APIKeyName), "Produce") &&
			frame.Body.Acks != nil && *frame.Body.Acks == 0 {
			return true
		}
		return false
	}
	if kind != models.KAFKA || len(raw) < 14 {
		return false
	}
	// Binary Kafka TCP Produce request: [4B len][2B apiKey=0][2B apiVersion][4B corrID][2B clientIDLen][clientID]...
	apiKey := int16(binary.BigEndian.Uint16(raw[4:6]))
	if apiKey != 0 {
		return false
	}
	apiVer := int16(binary.BigEndian.Uint16(raw[6:8]))
	if apiVer < 0 || apiVer > 20 {
		return false
	}
	pos := 12
	if pos+2 > len(raw) {
		return false
	}
	cidLen := int(int16(binary.BigEndian.Uint16(raw[pos : pos+2])))
	pos += 2
	if cidLen > 0 {
		pos += cidLen
	}
	if pos > len(raw) {
		return false
	}
	if apiVer >= 9 {
		// Flexible header v2 tagged fields (uvarint count).
		tagCnt, n := binary.Uvarint(raw[pos:])
		if n <= 0 || tagCnt > 64 {
			return false
		}
		pos += n
		if tagCnt != 0 || pos >= len(raw) {
			return false
		}
		// Compact nullable string transactional_id: uvarint(len+1), 0 = null.
		txLen, n := binary.Uvarint(raw[pos:])
		if n <= 0 {
			return false
		}
		pos += n
		if txLen > 1 {
			pos += int(txLen - 1)
		}
	} else if apiVer >= 3 {
		// Nullable string transactional_id: int16 len (-1 = null).
		if pos+2 > len(raw) {
			return false
		}
		txLen := int(int16(binary.BigEndian.Uint16(raw[pos : pos+2])))
		pos += 2
		if txLen > 0 {
			pos += txLen
		}
	}
	if pos+2 > len(raw) {
		return false
	}
	acks := int16(binary.BigEndian.Uint16(raw[pos : pos+2]))
	return acks == 0
}

func canonicalMaskedFieldSignature(entries []ClearIDEntry) string {
	var fields []string
	var seen map[string]struct{}
	for _, e := range entries {
		if e.Field == "" {
			continue
		}
		if seen == nil {
			dup := false
			for _, f := range fields {
				if f == e.Field {
					dup = true
					break
				}
			}
			if dup {
				continue
			}
			if len(fields) < 8 {
				fields = append(fields, e.Field)
				continue
			}
			seen = make(map[string]struct{}, len(entries))
			for _, f := range fields {
				seen[f] = struct{}{}
			}
		}
		if _, dup := seen[e.Field]; dup {
			continue
		}
		seen[e.Field] = struct{}{}
		fields = append(fields, e.Field)
	}
	if len(fields) == 0 {
		return ""
	}
	if len(fields) == 1 {
		return fields[0]
	}
	sort.Strings(fields)
	return strings.Join(fields, "\x00")
}

func canonicalMaskedHTTPURL(rawURL string) string {
	if rawURL == "" {
		return ""
	}
	var host, path string
	if u, err := url.Parse(rawURL); err == nil {
		host = strings.ToLower(u.Host)
		path = u.Path
	} else {
		path = rawURL
		if idx := strings.IndexByte(path, '?'); idx >= 0 {
			path = path[:idx]
		}
	}
	var b strings.Builder
	b.WriteString(host)
	b.WriteByte('|')
	segs := strings.Split(path, "/")
	for _, seg := range segs {
		if seg == "" {
			continue
		}
		b.WriteByte('/')
		if isLikelyDynamicHTTPPathSegment(seg) {
			b.WriteString("{id}")
		} else {
			b.WriteString(strings.ToLower(seg))
		}
	}
	return b.String()
}

func isLikelyDynamicHTTPPathSegment(seg string) bool {
	if seg == "" {
		return false
	}
	if isAllDigitsStr(seg) {
		return true
	}
	if strings.Contains(seg, "@") || strings.Contains(seg, "%") {
		return true
	}
	// UUID or long hex/digit-heavy token segment (e.g. "cust-1001", UUID, ULID).
	hasDigit := false
	for i := 0; i < len(seg); i++ {
		if seg[i] >= '0' && seg[i] <= '9' {
			hasDigit = true
			break
		}
	}
	if !hasDigit {
		return false
	}
	// Preserve short version prefixes like "v1", "v2", "v10".
	if (seg[0] == 'v' || seg[0] == 'V') && len(seg) <= 4 && isAllDigitsStr(seg[1:]) {
		return false
	}
	return true
}

func isAllDigitsStr(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func appendMaskedHTTPRPCHeaders(b *strings.Builder, headers map[string]string) {
	if len(headers) == 0 {
		return
	}
	for _, want := range [...]string{"x-amz-target", "soapaction", "x-rpc-method", "grpc-method"} {
		for k, v := range headers {
			if strings.EqualFold(k, want) && v != "" {
				b.WriteByte('|')
				b.WriteString(want)
				b.WriteByte('=')
				b.WriteString(v)
				break
			}
		}
	}
}

func extractMySQLStatementSkeleton(m *models.Mock) string {
	if m == nil || len(m.Spec.MySQLRequests) == 0 {
		return ""
	}
	if qp, ok := m.Spec.MySQLRequests[0].Message.(*mysql.QueryPacket); ok && qp != nil && strings.TrimSpace(qp.Query) != "" {
		return normalizeMaskedSQLSkeleton(qp.Query)
	}
	if sq := m.Spec.MySQLRequests[0].StoredQuery(); sq != "" {
		return normalizeMaskedSQLSkeleton(sq)
	}
	return extractMetadataSQLSkeleton(m.Spec.Metadata)
}

func extractPostgresV3Skeleton(m *models.Mock) string {
	if m == nil || m.Spec.PostgresV3 == nil {
		return ""
	}
	if q := m.Spec.PostgresV3.Query; q != nil {
		if q.SQLAstHash != "" {
			return q.SQLAstHash
		}
		if strings.TrimSpace(q.SQLNormalized) != "" {
			return normalizeMaskedSQLSkeleton(q.SQLNormalized)
		}
	}
	return extractMetadataSQLSkeleton(m.Spec.Metadata)
}

func extractMetadataSQLSkeleton(meta map[string]string) string {
	for _, k := range [...]string{"query", "sql", "statement"} {
		if v := strings.TrimSpace(meta[k]); v != "" {
			return normalizeMaskedSQLSkeleton(v)
		}
	}
	return ""
}

func normalizeMaskedSQLSkeleton(query string) string {
	var b strings.Builder
	b.Grow(len(query))
	n := len(query)
	for i := 0; i < n; i++ {
		c := query[i]
		if c == '\'' {
			b.WriteByte('?')
			j := i + 1
			for j < n {
				if query[j] == '\\' && j+1 < n {
					j += 2
					continue
				}
				if query[j] == '\'' {
					if j+1 < n && query[j+1] == '\'' {
						j += 2
						continue
					}
					break
				}
				j++
			}
			i = j
			continue
		}
		if (c == 'N' || c == 'n') && i+4 <= n && strings.EqualFold(query[i:i+4], "NULL") &&
			(i == 0 || !isMaskedSQLIdentByte(query[i-1])) &&
			(i+4 == n || !isMaskedSQLIdentByte(query[i+4])) {
			b.WriteByte('?')
			i += 3
			continue
		}
		if c >= '0' && c <= '9' && (i == 0 || !isMaskedSQLIdentByte(query[i-1])) {
			j := i + 1
			for j < n && ((query[j] >= '0' && query[j] <= '9') || query[j] == '.') {
				j++
			}
			if j == n || !isMaskedSQLIdentByte(query[j]) {
				b.WriteByte('?')
				i = j - 1
				continue
			}
		}
		if c >= 'A' && c <= 'Z' {
			b.WriteByte(c + ('a' - 'A'))
		} else if c == '\t' || c == '\n' || c == '\r' {
			b.WriteByte(' ')
		} else {
			b.WriteByte(c)
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

func isMaskedSQLIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '$'
}

func structuralMetadataSignature(meta map[string]string) string {
	if len(meta) == 0 {
		return ""
	}
	var b strings.Builder
	for _, k := range [...]string{"operation", "command", "table", "topic", "queue", "collection", "set", "namespace", "bucket", "path", "method"} {
		if v := strings.TrimSpace(meta[k]); v != "" {
			if b.Len() > 0 {
				b.WriteByte('|')
			}
			b.WriteString(k)
			b.WriteByte('=')
			b.WriteString(v)
		}
	}
	return b.String()
}

func extractGenericOrWireDiscriminator(m *models.Mock, entries []ClearIDEntry) (string, bool) {
	if m == nil || len(m.Spec.GenericRequests) == 0 {
		return "", false
	}
	metaSig := structuralMetadataSignature(m.Spec.Metadata)
	req0 := m.Spec.GenericRequests[0]
	var wireTag string
	if len(req0.Message) > 0 {
		msg0 := req0.Message[0]
		if strings.EqualFold(msg0.Type, "base64") || strings.EqualFold(msg0.Type, "binary") {
			if dec, ok := decodeBase64PayloadBytes(msg0.Data); ok && len(dec) > 0 {
				if respCmd := extractRESPCommandTag(dec); respCmd != "" {
					wireTag = "resp:" + respCmd
				} else if tdsSkel := extractTDSSQLSkeleton(dec); tdsSkel != "" {
					wireTag = "tds:" + tdsSkel
				} else if isPrintableUTF8GenericText(dec) {
					if txtTag := extractGenericTextShapeTag(string(dec)); txtTag != "" {
						wireTag = "txt:" + txtTag
					}
				}
			}
		} else {
			if txtTag := extractGenericTextShapeTag(msg0.Data); txtTag != "" {
				wireTag = "txt:" + txtTag
			}
		}
	}

	if wireTag != "" || metaSig != "" {
		return strconv.Itoa(len(m.Spec.GenericRequests)) + "|" + metaSig + "|" + wireTag, true
	}
	// Named non-generic protocol kinds (e.g. Aerospike, Couchbase, Memcached,
	// Kafka, Pulsar, ZooKeeper) that store wire frames in GenericRequests and
	// emit named schema fields (not positional lit.N/param.N/tok.N) are
	// discriminated by their Kind + canonical named field signature.
	if m.Kind != "" && m.Kind != models.GENERIC && entriesHaveNamedField(entries) {
		return strconv.Itoa(len(m.Spec.GenericRequests)) + "|named", true
	}
	// Unknown binary Generic payload: never mix across statements.
	return "", false
}

func decodeBase64PayloadBytes(data string) ([]byte, bool) {
	trimmed := strings.TrimSpace(data)
	if trimmed == "" {
		return nil, false
	}
	if dec, err := base64.StdEncoding.DecodeString(trimmed); err == nil {
		return dec, true
	}
	if dec, err := base64.RawStdEncoding.DecodeString(trimmed); err == nil {
		return dec, true
	}
	return nil, false
}

func extractRESPCommandTag(dec []byte) string {
	// RESP array: *<count>\r\n$<len>\r\n<CMD>\r\n...
	if len(dec) < 8 || dec[0] != '*' {
		return ""
	}
	nl1 := strings.Index(string(dec[:min(len(dec), 64)]), "\r\n")
	if nl1 <= 1 {
		return ""
	}
	rest := dec[nl1+2:]
	if len(rest) < 4 || rest[0] != '$' {
		return ""
	}
	nl2 := strings.Index(string(rest[:min(len(rest), 32)]), "\r\n")
	if nl2 <= 1 {
		return ""
	}
	cmdLen, err := strconv.Atoi(string(rest[1:nl2]))
	if err != nil || cmdLen <= 0 || cmdLen > 32 || nl2+2+cmdLen > len(rest) {
		return ""
	}
	cmd := strings.ToUpper(string(rest[nl2+2 : nl2+2+cmdLen]))
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		if (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '.' && c != '_' && c != '-' {
			return ""
		}
	}
	return cmd
}

func extractTDSSQLSkeleton(dec []byte) string {
	// SQL Server TDS packet header is 8 bytes:
	// byte 0: packet type (0x01 = SQLBatch, 0x03 = RPC)
	// bytes 2..3: big-endian packet length
	if len(dec) < 12 || (dec[0] != 0x01 && dec[0] != 0x03) {
		return ""
	}
	pktLen := int(binary.BigEndian.Uint16(dec[2:4]))
	if pktLen < 12 || pktLen > len(dec) {
		return ""
	}
	payload := dec[8:pktLen]
	// TDS 7.2+ SQLBatch/RPC starts with ALL_HEADERS (4-byte total length LE).
	if len(payload) >= 4 {
		allHdrLen := int(binary.LittleEndian.Uint32(payload[:4]))
		if allHdrLen >= 4 && allHdrLen < len(payload) {
			payload = payload[allHdrLen:]
		}
	}
	if dec[0] == 0x03 {
		// MS-TDS RPC Request (sp_executesql / sp_prepare / sp_prepexec / named proc):
		// extract ONLY the SQL statement text or procedure name, NEVER the bound
		// parameter values, so different customers/IDs share one shape key.
		if rpcSQL, okRPC := extractTDSRPCSQLForShape(payload); okRPC {
			if strings.TrimSpace(rpcSQL) == "" {
				return ""
			}
			return normalizeMaskedSQLSkeleton(rpcSQL)
		}
		return ""
	}
	text := decodeTDSUTF16LE(payload)
	if strings.TrimSpace(text) == "" {
		return ""
	}
	return normalizeMaskedSQLSkeleton(text)
}

func extractTDSRPCSQLForShape(rpcBody []byte) (string, bool) {
	if len(rpcBody) < 6 {
		return "", false
	}
	var procID uint16
	var procName string
	pos := 0
	nameLen := binary.LittleEndian.Uint16(rpcBody[0:2])
	if nameLen == 0xffff {
		procID = binary.LittleEndian.Uint16(rpcBody[2:4])
		pos = 6 // 0xFFFF + procID + optionFlags
	} else {
		if nameLen == 0 || nameLen > 128 {
			return "", false
		}
		endName := 2 + int(nameLen)*2
		if endName+2 > len(rpcBody) {
			return "", false
		}
		procName = strings.ToLower(strings.TrimSpace(decodeTDSUTF16LE(rpcBody[2:endName])))
		switch procName {
		case "sp_executesql":
			procID = 10
		case "sp_prepare":
			procID = 11
		case "sp_execute":
			procID = 12
		case "sp_prepexec":
			procID = 13
		case "sp_unprepare":
			procID = 15
		}
		pos = endName + 2
	}
	var stmtParamIdx int
	switch procID {
	case 10:
		stmtParamIdx = 0
	case 11, 13:
		stmtParamIdx = 2
	case 12, 15:
		return "rpc:" + strconv.Itoa(int(procID)), true
	default:
		if procName != "" {
			return "proc:" + procName, true
		}
		return "rpc:" + strconv.Itoa(int(procID)), true
	}
	for paramIdx := 0; paramIdx <= stmtParamIdx && pos < len(rpcBody); paramIdx++ {
		pNameLen := int(rpcBody[pos])
		pos++
		if pos+pNameLen*2+2 > len(rpcBody) {
			return "", false
		}
		pos += pNameLen*2 + 1 // name + statusFlags
		typeID := rpcBody[pos]
		pos++
		var valStr string
		switch typeID {
		case 0x1f: // NULLTYPE
		case 0x26: // INTNTYPE
			if pos+1 > len(rpcBody) {
				return "", false
			}
			pos++ // maxLen
			if pos+1 > len(rpcBody) {
				return "", false
			}
			actLen := int(rpcBody[pos])
			pos++
			if pos+actLen > len(rpcBody) {
				return "", false
			}
			pos += actLen
		case 0x38: // INT4TYPE
			if pos+4 > len(rpcBody) {
				return "", false
			}
			pos += 4
		case 0xe7, 0xef, 0xa7, 0xaf: // NVARCHARTYPE, NCHARTYPE, BIGVARCHARTYPE, BIGCHARTYPE
			if pos+7 > len(rpcBody) {
				return "", false
			}
			maxLen := binary.LittleEndian.Uint16(rpcBody[pos : pos+2])
			pos += 7 // maxLen(2) + collation(5)
			isUTF16 := typeID == 0xe7 || typeID == 0xef
			if maxLen == 0xffff {
				// PLP encoding: 8-byte totalLen then length-prefixed chunks.
				if pos+8 > len(rpcBody) {
					return "", false
				}
				totalLen := binary.LittleEndian.Uint64(rpcBody[pos : pos+8])
				pos += 8
				if totalLen == 0xffffffffffffffff {
					break
				}
				var buf []byte
				for pos+4 <= len(rpcBody) {
					chunkLen := int(binary.LittleEndian.Uint32(rpcBody[pos : pos+4]))
					pos += 4
					if chunkLen == 0 {
						break
					}
					if chunkLen < 0 || pos+chunkLen > len(rpcBody) {
						return "", false
					}
					if len(buf) < 8192 {
						take := chunkLen
						if len(buf)+take > 8192 {
							take = 8192 - len(buf)
						}
						buf = append(buf, rpcBody[pos:pos+take]...)
					}
					pos += chunkLen
				}
				if paramIdx == stmtParamIdx {
					if isUTF16 {
						valStr = decodeTDSUTF16LE(buf)
					} else {
						valStr = string(buf)
					}
				}
			} else {
				if pos+2 > len(rpcBody) {
					return "", false
				}
				dLen := binary.LittleEndian.Uint16(rpcBody[pos : pos+2])
				pos += 2
				if dLen == 0xffff {
					break
				}
				if pos+int(dLen) > len(rpcBody) {
					return "", false
				}
				if paramIdx == stmtParamIdx {
					rawVal := rpcBody[pos : pos+int(dLen)]
					if isUTF16 {
						valStr = decodeTDSUTF16LE(rawVal)
					} else {
						valStr = string(rawVal)
					}
				}
				pos += int(dLen)
			}
		default:
			return "", false
		}
		if paramIdx == stmtParamIdx {
			return valStr, valStr != ""
		}
	}
	return "", false
}

func decodeTDSUTF16LE(b []byte) string {
	n := len(b) / 2
	if n == 0 {
		return ""
	}
	if n > 4096 {
		n = 4096
	}
	u := make([]uint16, 0, n)
	for i := 0; i < n; i++ {
		ch := binary.LittleEndian.Uint16(b[i*2 : i*2+2])
		if ch == 0 {
			continue
		}
		if (ch >= 0x20 && ch <= 0x7e) || ch == '\t' || ch == '\n' || ch == '\r' {
			u = append(u, ch)
		} else {
			u = append(u, ' ')
		}
	}
	if len(u) == 0 {
		return ""
	}
	return string(utf16.Decode(u))
}

func isPrintableUTF8GenericText(dec []byte) bool {
	if len(dec) == 0 || !utf8.Valid(dec) {
		return false
	}
	hasNonSpace := false
	for _, r := range string(dec) {
		if r == '\t' || r == '\n' || r == '\r' {
			continue
		}
		if !unicode.IsPrint(r) {
			return false
		}
		if !unicode.IsSpace(r) {
			hasNonSpace = true
		}
	}
	return hasNonSpace
}

func extractGenericTextShapeTag(data string) string {
	trimmed := strings.TrimSpace(data)
	if trimmed == "" {
		return ""
	}
	if trimmed[0] == '{' || trimmed[0] == '[' {
		return "json"
	}
	// Protocols such as Aerospike may store base64-encoded JSON in Message.Data
	// under a protocol-specific Type (e.g. "aerospike-frame") rather than
	// "base64". Decode single-token base64 JSON so distinct recordings share
	// the "json" shape instead of splitting on each base64 payload prefix.
	if !strings.ContainsAny(trimmed, " \t\r\n") && len(trimmed) >= 4 {
		if dec, ok := decodeBase64PayloadBytes(trimmed); ok && len(dec) > 0 {
			decTrimmed := strings.TrimSpace(string(dec))
			if len(decTrimmed) > 0 && (decTrimmed[0] == '{' || decTrimmed[0] == '[') && json.Valid([]byte(decTrimmed)) {
				return "json"
			}
		}
	}
	// Keep leading static command tokens (e.g. "WRITE sms" before JSON tail or
	// arguments) so different text commands never mix.
	fields := strings.Fields(trimmed)
	if len(fields) == 0 {
		return ""
	}
	if len(fields) >= 2 &&
		!strings.HasPrefix(fields[1], "{") &&
		!strings.HasPrefix(fields[1], "[") &&
		!strings.Contains(fields[1], "=") &&
		!isLikelyDynamicHTTPPathSegment(fields[1]) {
		return fields[0] + " " + fields[1]
	}
	return fields[0]
}

func entriesHaveNamedField(entries []ClearIDEntry) bool {
	for _, e := range entries {
		f := e.Field
		if f == "" {
			continue
		}
		if strings.HasPrefix(f, "lit.") || strings.HasPrefix(f, "param.") || strings.HasPrefix(f, "tok.") || strings.HasPrefix(f, "arg.") || strings.HasPrefix(f, "pos.") {
			continue
		}
		return true
	}
	return false
}

func clearIDEntriesMatchAll(
	have []ClearIDEntry,
	required []ClearIDEntry,
	judge func(field, recVal, liveVal string) dynamicval.Verdict,
) (literalOK, judgeOK bool) {
	literalOK = true
	judgeOK = true
	for _, want := range required {
		lit, jdg := clearIDEntriesMatchOne(have, want, judge)
		if !lit {
			literalOK = false
		}
		if !jdg {
			judgeOK = false
		}
		if !literalOK && !judgeOK {
			return false, false
		}
	}
	return literalOK, judgeOK
}

func clearIDEntriesMatchOne(
	have []ClearIDEntry,
	want ClearIDEntry,
	judge func(field, recVal, liveVal string) dynamicval.Verdict,
) (literalOK, judgeOK bool) {
	if len(have) == 0 {
		return false, false
	}
	for _, h := range have {
		if h.Field != want.Field {
			continue
		}
		if h.Value == want.Value {
			return true, true
		}
		// Only allow an explicitly non-Different protocol judge override when
		// the caller supplied one; by default a value recorded in this shape
		// (e.g. another customer's recorded ID or UUID) requires exact equality.
		if judge != nil && judge(want.Field, h.Value, want.Value) == dynamicval.VerdictAppMinted {
			judgeOK = true
		}
	}
	return false, judgeOK
}

func compoundRestOf(v string) (string, bool) {
	rest, hadID := dynamicval.StripStructuredIDs(v)
	if !hadID || rest == "" {
		return "", false
	}
	return rest, true
}

func clearIDEntriesMatchCompoundRest(have []ClearIDEntry, field, wantRest string) bool {
	if len(have) == 0 {
		return false
	}
	for _, h := range have {
		if h.Field != field {
			continue
		}
		if hRest, ok := compoundRestOf(h.Value); ok {
			if hRest == wantRest {
				return true
			}
		} else if strings.TrimSpace(h.Value) == wantRest {
			return true
		}
	}
	return false
}

func isCaseDPlainNumber(s string) bool {
	t := strings.TrimSpace(s)
	if t == "" || len(t) > 32 {
		return false
	}
	i := 0
	if t[0] == '+' || t[0] == '-' {
		i = 1
	}
	if i >= len(t) {
		return false
	}
	digits := 0
	dots := 0
	for ; i < len(t); i++ {
		c := t[i]
		if c >= '0' && c <= '9' {
			digits++
		} else if c == '.' {
			dots++
			if dots > 1 {
				return false
			}
		} else {
			return false
		}
	}
	return digits > 0
}

func isCaseDPlaceMasked(rule5 *LearnedMarkRule5Lookup, cand *models.Mock, field, recVal string) bool {
	if rule5 == nil || cand == nil || field == "" {
		return false
	}
	rpm := rule5.requestPlaceMatcherFor(cand)
	if rpm == nil || !rpm.HasRequestMask() {
		return false
	}
	if rpm.IsPlaceMasked(field, recVal) {
		return true
	}
	for _, alt := range normalizedLearnedFieldNames(field) {
		if rpm.IsPlaceMasked(alt, recVal) {
			return true
		}
	}
	return false
}

// caseDOrdinaryJudgeVerdict evaluates an unmasked, unmarked, non-derived Case D
// clear field with dynamicval.MatchFieldValueVerdict using the same options as
// an ordinary call (with a read-only ClockZonePin clone).
//
//   - Before the first test: never refuses by itself (returns VerdictUnclear, false).
//   - Masked place, learned mark, or delivered/derived fake: skipped (VerdictUnclear, false).
//   - VerdictAppMinted: allowed (VerdictAppMinted, true).
//   - VerdictDifferent: refused ONLY when neither side is a plain number and
//     the pair is not a boolean flag (true/false); plain numbers and boolean
//     flags fall through to Steps 1 & 2 (VerdictUnclear, false).
//   - VerdictUnclear: Steps 1 & 2 as today (VerdictUnclear, false).
func caseDOrdinaryJudgeVerdict(
	rule5 *LearnedMarkRule5Lookup,
	fakes *mocknoise.DeliveredFakes,
	cand *models.Mock,
	field, recVal, liveVal string,
) (dynamicval.Verdict, bool) {
	if rule5 == nil || rule5.beforeFirstTest || cand == nil || field == "" || recVal == "" || liveVal == "" || recVal == liveVal {
		return dynamicval.VerdictUnclear, false
	}
	if fakes != nil && (fakes.HasIncomplete() || fakes.ContainsLiveFake(liveVal) || fakes.IsDerivedFromLiveFake(liveVal)) {
		return dynamicval.VerdictUnclear, false
	}
	if fieldHasLearnedMark(cand.Spec.ReqBodyNoise, field) {
		return dynamicval.VerdictUnclear, false
	}
	if isCaseDPlaceMasked(rule5, cand, field, recVal) {
		return dynamicval.VerdictUnclear, false
	}
	opts := rule5.ensureBaseDVOpts(mockRecordedTime(cand))
	if rule5.inboundUnread {
		return dynamicval.VerdictUnclear, false
	}
	// Preserve Step 1 inbound-counterpart matches (including weak plain-word
	// inbound pairs such as cust-a -> cust-b) before applying ordinary-judge
	// plain-word VerdictDifferent.
	if opts.IsInboundPairMatch(recVal, liveVal) ||
		(opts.IsInboundFieldPair != nil && opts.IsInboundFieldPair(field, recVal, liveVal)) ||
		(!isUpTo4DigitNumber(recVal) && opts.IsInboundPair != nil && opts.IsInboundPair(recVal, liveVal)) {
		return dynamicval.VerdictUnclear, false
	}
	v, _, _ := dynamicval.MatchFieldValueVerdict(field, recVal, liveVal, opts)
	switch v {
	case dynamicval.VerdictAppMinted:
		return dynamicval.VerdictAppMinted, true
	case dynamicval.VerdictDifferent:
		if isCaseDPlainNumber(recVal) || isCaseDPlainNumber(liveVal) ||
			(isLearnedMarkFlag(recVal) && isLearnedMarkFlag(liveVal)) {
			return dynamicval.VerdictUnclear, false
		}
		return dynamicval.VerdictDifferent, true
	default:
		return dynamicval.VerdictUnclear, false
	}
}

// unmatchedRecordedValuesForField returns the recorded values in have at field
// after taking out items that are equal on both sides (1-for-1 multiset match
// against liveEntries at the same field). Uses a zero-map fast path for
// single-item fields.
func unmatchedRecordedValuesForField(
	have []ClearIDEntry,
	field string,
	liveEntries []ClearIDEntry,
) (rem []string, foundField bool) {
	recCount := 0
	var singleRec string
	for _, h := range have {
		if h.Field != field || h.Value == "" {
			continue
		}
		recCount++
		singleRec = h.Value
	}
	if recCount == 0 {
		return nil, false
	}
	if recCount == 1 {
		for _, le := range liveEntries {
			if le.Field == field && le.Value == singleRec {
				return nil, true
			}
		}
		return []string{singleRec}, true
	}
	liveCounts := make(map[string]int, recCount)
	for _, le := range liveEntries {
		if le.Field == field && le.Value != "" {
			liveCounts[le.Value]++
		}
	}
	rem = make([]string, 0, recCount)
	for _, h := range have {
		if h.Field != field || h.Value == "" {
			continue
		}
		if c := liveCounts[h.Value]; c > 0 {
			liveCounts[h.Value] = c - 1
			continue
		}
		rem = append(rem, h.Value)
	}
	return rem, true
}

func clearIDEntriesRefusedByUnrecordedRule(
	getRule5 func() *LearnedMarkRule5Lookup,
	fakes *mocknoise.DeliveredFakes,
	cand *models.Mock,
	have []ClearIDEntry,
	liveEntries []ClearIDEntry,
	unrecorded []ClearIDEntry,
) bool {
	if getRule5 == nil || cand == nil {
		return false
	}
	var rule5 *LearnedMarkRule5Lookup
	for _, want := range unrecorded {
		if want.Field == "" || want.Value == "" {
			continue
		}
		if fakes != nil && (fakes.ContainsLiveFake(want.Value) || fakes.IsDerivedFromLiveFake(want.Value)) {
			continue
		}
		if rule5 == nil {
			rule5 = getRule5()
			if rule5 == nil {
				return false
			}
		}
		rem, foundField := unmatchedRecordedValuesForField(have, want.Field, liveEntries)
		if !foundField || len(rem) == 0 {
			if rule5.RefusesField(cand, want.Field, "", want.Value) {
				return true
			}
			continue
		}
		matchedRest := false
		rule5Refused := false
		judgeRefusedCount := 0
		for _, hVal := range rem {
			if hVal == want.Value {
				matchedRest = true
				break
			}
			if rpm := rule5.requestPlaceMatcherFor(cand); rpm != nil && rpm.IsPlaceMasked(want.Field, hVal) {
				matchedRest = true
				break
			}
			if applies, eq := learnedMarkRestCompare([]string{want.Value}, []string{hVal}); applies && eq {
				if !rule5.RefusesField(cand, want.Field, hVal, want.Value) {
					matchedRest = true
					break
				}
				rule5Refused = true
				continue
			}
			if v, decided := caseDOrdinaryJudgeVerdict(rule5, fakes, cand, want.Field, hVal, want.Value); decided {
				if v == dynamicval.VerdictAppMinted {
					matchedRest = true
					break
				}
				if v == dynamicval.VerdictDifferent {
					judgeRefusedCount++
					continue
				}
			}
			refused, s1Match := rule5.refusesFieldDetailed(cand, want.Field, hVal, want.Value)
			if s1Match {
				matchedRest = true
				break
			}
			if refused {
				rule5Refused = true
			}
		}
		if matchedRest {
			continue
		}
		if judgeRefusedCount == len(rem) || rule5Refused {
			return true
		}
	}
	return false
}

func clearIDEntriesRefusedByOpenCompoundRule(
	rule5 *LearnedMarkRule5Lookup,
	cand *models.Mock,
	have []ClearIDEntry,
	compoundEntries []ClearIDEntry,
) bool {
	if rule5 == nil || cand == nil {
		return false
	}
	for _, want := range compoundEntries {
		wantRest, ok := compoundRestOf(want.Value)
		if !ok {
			continue
		}
		if clearIDEntriesMatchCompoundRest(have, want.Field, wantRest) {
			// Even when the stripped rest equals wantRest (e.g. "cust"),
			// prefixed non-pod structured IDs (cust-<uuidA> -> cust-<uuidC>)
			// must still ask RefusesField when no exact raw value matches.
			exactRaw := false
			recMatchRest := ""
			for _, h := range have {
				if h.Field != want.Field {
					continue
				}
				if h.Value == want.Value {
					exactRaw = true
					break
				}
				if recMatchRest == "" {
					if r, rOK := compoundRestOf(h.Value); rOK && r == wantRest {
						recMatchRest = h.Value
					}
				}
			}
			if !exactRaw && recMatchRest != "" && rule5.RefusesField(cand, want.Field, recMatchRest, want.Value) {
				return true
			}
			continue
		}
		recVal := ""
		for _, h := range have {
			if h.Field == want.Field {
				recVal = h.Value
				break
			}
		}
		if rule5.RefusesField(cand, want.Field, recVal, want.Value) {
			return true
		}
	}
	return false
}

func clearIDEntriesMatchSelectedCompoundRests(
	have []ClearIDEntry,
	compoundEntries []ClearIDEntry,
	refusedFields map[string]struct{},
	exemptRest func(field, recRest, liveRest string) bool,
) bool {
	for _, want := range compoundEntries {
		if _, mustMatch := refusedFields[want.Field]; !mustMatch {
			continue
		}
		wantRest, ok := compoundRestOf(want.Value)
		if !ok {
			continue
		}
		if clearIDEntriesMatchCompoundRest(have, want.Field, wantRest) {
			continue
		}
		if exemptRest != nil {
			exempted := false
			for _, h := range have {
				if h.Field != want.Field {
					continue
				}
				if exemptRest(want.Field, stripRule6Rest(h.Value), wantRest) {
					exempted = true
					break
				}
			}
			if exempted {
				continue
			}
		}
		return false
	}
	return true
}

func clearIDEntriesMatchAllWithCompoundRest(have []ClearIDEntry, liveNonFake []ClearIDEntry) bool {
	for _, want := range liveNonFake {
		if wantRest, ok := compoundRestOf(want.Value); ok {
			if !clearIDEntriesMatchCompoundRest(have, want.Field, wantRest) {
				return false
			}
			continue
		}
		if lit, _ := clearIDEntriesMatchOne(have, want, nil); !lit {
			return false
		}
	}
	return true
}

// SelectOwnMaskedShapeFallback is the convenience wrapper over
// SelectOwnMaskedShapeFallbackWithLookup for callers holding a small in-memory
// slice of allShapeMocks. Each mock in allShapeMocks is extracted once (never
// per field).
func SelectOwnMaskedShapeFallback(
	db MockMemDb,
	liveClearIDs map[string]string,
	ownUnusedInOrder []*models.Mock,
	allShapeMocks []*models.Mock,
	extractClearIDs func(*models.Mock) map[string]string,
) (*models.Mock, bool) {
	if len(ownUnusedInOrder) == 0 {
		return nil, false
	}
	liveList := make([]ClearIDEntry, 0, len(liveClearIDs))
	for k, v := range liveClearIDs {
		liveList = append(liveList, ClearIDEntry{Field: k, Value: v})
	}
	var recorded map[ClearIDEntry]struct{}
	if len(liveList) > 0 && extractClearIDs != nil && len(allShapeMocks) > 0 {
		recorded = make(map[ClearIDEntry]struct{}, len(allShapeMocks)*2)
		for _, m := range allShapeMocks {
			if m == nil {
				continue
			}
			for k, v := range extractClearIDs(m) {
				if k != "" && v != "" {
					recorded[ClearIDEntry{Field: k, Value: v}] = struct{}{}
				}
			}
		}
	}
	lookup := func(field, val string) bool {
		if len(recorded) == 0 {
			return false
		}
		_, ok := recorded[ClearIDEntry{Field: field, Value: val}]
		return ok
	}
	extractList := func(m *models.Mock) []ClearIDEntry {
		if extractClearIDs == nil {
			return nil
		}
		kv := extractClearIDs(m)
		out := make([]ClearIDEntry, 0, len(kv))
		for k, v := range kv {
			out = append(out, ClearIDEntry{Field: k, Value: v})
		}
		return out
	}
	return selectOwnMaskedShapeFallback(db, liveList, ownUnusedInOrder, allShapeMocks, lookup, extractList, nil)
}
