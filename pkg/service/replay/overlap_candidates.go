package replay

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// Overlapping recorded tests: a recording made while several tests' requests
// were open is listed under one of them (typically the test whose request came
// first), which time alone cannot prove. Under ExactMatching (independent of
// KEPLOY_PROVEN, both with and without mappings.yaml), every test whose
// recorded window contains that recording receives it as a non-required
// concurrent candidate (models.ExactServing.Concurrent) after its own listed
// recordings in recorded order. Non-overlapping tests (including exact
// boundary-touching sequential tests A.End == B.Start) are untouched.

// expandSelectedOverlapMocks ensures that a --testcase subset selection under
// ExactMatching also loads mapped mocks belonging to any test whose recorded
// window strictly overlaps a selected test's window.
func expandSelectedOverlapMocks(
	testCases []*models.TestCase,
	selectedTests map[string]bool,
	expected map[string][]models.MockEntry,
	mocksWeNeed map[string]bool,
) {
	if len(selectedTests) == 0 || len(testCases) < 2 || len(expected) == 0 {
		return
	}
	wins := make([]models.TestWindow, 0, len(testCases))
	for _, tc := range testCases {
		if tc == nil || tc.Name == "" {
			continue
		}
		w := models.RecordedWindow(tc)
		if w.Start.IsZero() || w.End.IsZero() || w.End.Before(w.Start) {
			continue
		}
		wins = append(wins, w)
	}
	if len(wins) < 2 {
		return
	}
	sort.Slice(wins, func(i, j int) bool {
		if !wins[i].Start.Equal(wins[j].Start) {
			return wins[i].Start.Before(wins[j].Start)
		}
		if !wins[i].End.Equal(wins[j].End) {
			return wins[i].End.Before(wins[j].End)
		}
		return wins[i].TestCase < wins[j].TestCase
	})

	// Expand to the full connected overlap component of any selected test so
	// running a single test with --testcase builds the same overlap component
	// and call-shape plan as a full run.
	overlapSelected := make(map[string]bool)
	compStart := 0
	compEnd := wins[0].End
	compHasSel := selectedTests[wins[0].TestCase]
	flushComp := func(from, to int) {
		if !compHasSel || to-from < 2 {
			return
		}
		for j := from; j < to; j++ {
			if !selectedTests[wins[j].TestCase] {
				overlapSelected[wins[j].TestCase] = true
			}
		}
	}
	for i := 1; i < len(wins); i++ {
		w := wins[i]
		if w.Start.Before(compEnd) {
			if w.End.After(compEnd) {
				compEnd = w.End
			}
			if selectedTests[w.TestCase] {
				compHasSel = true
			}
		} else {
			flushComp(compStart, i)
			compStart = i
			compEnd = w.End
			compHasSel = selectedTests[w.TestCase]
		}
	}
	flushComp(compStart, len(wins))
	for tcID := range overlapSelected {
		for _, m := range expected[tcID] {
			if m.Name != "" {
				mocksWeNeed[m.Name] = true
			}
		}
	}
}

type overlapWinSpan struct {
	test       string
	route      string
	exactRoute string
	callerKey  uint64
	maskedAuth bool
	start      int64
	end        int64
}

type overlapTimedMock struct {
	name   string
	at     int64
	reqAt  int64
	resAt  int64
	noLend bool
}

// overlapPlan stores compact sorted test-window spans (with prefix top-2 end
// arrays for O(1) strict-overlap checks) and sorted owned mock timestamps.
// Building it allocates zero maps and runs in O((W + M) log(W + M)) (linear
// when already sorted). Lazy lookup indexes are initialized under sync.Once on
// first replay access.
type overlapPlan struct {
	wins       []overlapWinSpan
	prefixEnd1 []int64
	prefixIdx1 []int32
	prefixEnd2 []int64
	mocks      []overlapTimedMock

	// Connected overlap components and exact+shape call plan (empty when
	// ownership came from an explicit mappings.yaml or no shape repeats).
	compID                   []int32
	compWinStart             []int32
	compWinEnd               []int32
	compSize                 []int32
	fromWindows              bool
	hasGroups                bool
	hasForced                bool
	forcedOwner              []int32
	forcedSoft               []bool
	winHasOpen               []bool
	winSelected              []bool
	compUngrouped            [][]int32
	compExactGroups          [][]int32
	shapeStats               overlapShapePlanStats
	mockComp                 []int32
	mockUncertain            []bool
	winUngroupedToConcurrent []bool
	mockGroup                []int32
	mockGroupPos             []int32
	mockExactGroup           []int32
	mockExactPos             []int32
	releasedOwner            []int32
	groups                   []overlapShapeGroup
	exactGroups              []overlapExactGroup
	compFinSegOff            []int32
	compFinSegSize           []int32
	// verifiedMarkByWin maps window index -> mock name -> ReqTimestampMock
	// (UnixNano) for entries carrying a valid ExactVerified digest whose
	// timestamps match the loaded mocks and that are not claimed by more than
	// one marked test. Used solely to stably reorder candidates already chosen
	// for that test; never adds a candidate or touches Owned.
	verifiedMarkByWin map[int32]map[string]int64

	mu               sync.Mutex
	shapePlanned     []int32
	exactPlanned     []int32
	consumedBy       []int32
	egFreeBits       [][]uint64
	finished         []bool
	finEndSeg        []int64
	selUnfinEndSeg   []int64
	shapeDirty       []bool
	exactDirty       []bool
	planScratch      []overlapPlanHeapItem
	planHeapE        []overlapPlanHeapItem
	planHeapS        []overlapPlanHeapItem
	planDeferredE    []overlapPlanHeapItem
	planDeferredS    []overlapPlanHeapItem
	planCounts       []int32
	statGen          uint32
	shapeStatGen     []uint32
	shapeInWinStolen []int32
	touchedShapes    []int32

	winIdxOnce   sync.Once
	winIdxByTest map[string]int32

	mockIdxOnce   sync.Once
	mockIdxByName map[string]int32

	ownerIdxOnce sync.Once
	ownerByMock  map[string][]string
}

// planOverlapCandidates prepares compact overlap structures for recordings made
// while multiple tests' requests were open simultaneously. Returns immediately
// with zero mock work when no two test windows strictly overlap.
func (r *Replayer) planOverlapCandidates(
	testSetID string,
	testCases []*models.TestCase,
	excluded map[string]bool,
	fromWindows bool,
	stored ...[]*models.Mock,
) {
	r.planOverlapCandidatesWithCounts(testSetID, testCases, excluded, fromWindows, nil, stored...)
}

func (r *Replayer) planOverlapCandidatesWithCounts(
	testSetID string,
	testCases []*models.TestCase,
	excluded map[string]bool,
	fromWindows bool,
	mappingCounts map[string][]models.MockEntry,
	stored ...[]*models.Mock,
) {
	if r.exact == nil || len(testCases) < 2 || !r.agentServesConcurrent() {
		return
	}
	// keploy record's full round runs its own ShareConcurrent settlement.
	if r.exact.share != nil && r.exact.share.sharing {
		return
	}
	if !r.exact.ownsTestMocks {
		return
	}

	wins := make([]overlapWinSpan, 0, len(testCases))
	winsSorted := true
	for _, tc := range testCases {
		if tc == nil || tc.Name == "" {
			continue
		}
		w := models.RecordedWindow(tc)
		if w.Start.IsZero() || w.End.IsZero() || w.End.Before(w.Start) {
			continue
		}
		s := overlapWinSpan{test: tc.Name, start: w.Start.UnixNano(), end: w.End.UnixNano()}
		if winsSorted && len(wins) > 0 {
			prev := wins[len(wins)-1]
			if s.start < prev.start || (s.start == prev.start && (s.end < prev.end || (s.end == prev.end && s.test < prev.test))) {
				winsSorted = false
			}
		}
		wins = append(wins, s)
	}
	if len(wins) < 2 {
		return
	}
	if !winsSorted {
		sort.Slice(wins, func(i, j int) bool {
			if wins[i].start != wins[j].start {
				return wins[i].start < wins[j].start
			}
			if wins[i].end != wins[j].end {
				return wins[i].end < wins[j].end
			}
			return wins[i].test < wins[j].test
		})
	}

	// Fast path for non-overlapping sets: single linear check; zero mock or
	// inbound route-key work.
	anyOverlap := false
	maxEnd := wins[0].end
	for i := 1; i < len(wins); i++ {
		if wins[i].start < maxEnd {
			anyOverlap = true
			break
		}
		if wins[i].end > maxEnd {
			maxEnd = wins[i].end
		}
	}
	if !anyOverlap {
		return
	}

	// Populate inbound route keys only once strict overlap is confirmed.
	tcByName := make(map[string]*models.TestCase, len(testCases))
	for _, tc := range testCases {
		if tc != nil && tc.Name != "" {
			tcByName[tc.Name] = tc
		}
	}
	for i := range wins {
		if tc := tcByName[wins[i].test]; tc != nil {
			wins[i].route, wins[i].exactRoute, wins[i].callerKey, wins[i].maskedAuth = overlapInboundRouteInfo(tc)
		}
	}

	// Build prefix top-2 end arrays in one linear pass (O(W)).
	nW := len(wins)
	prefixEnd1 := make([]int64, nW)
	prefixIdx1 := make([]int32, nW)
	prefixEnd2 := make([]int64, nW)
	var e1, e2 int64
	var idx1 int32 = -1
	for i, w := range wins {
		if idx1 < 0 || w.end > e1 {
			e2 = e1
			e1 = w.end
			idx1 = int32(i)
		} else if i == 1 || w.end > e2 {
			e2 = w.end
		}
		prefixEnd1[i] = e1
		prefixIdx1[i] = idx1
		prefixEnd2[i] = e2
	}

	// Only recordings owned by a test participate. Outside-window, worker,
	// start-up pool, passthrough, and protocol-phase recordings stay untouched.
	var poolSet map[string]struct{}
	if len(r.exact.pool) > 0 {
		poolSet = make(map[string]struct{}, len(r.exact.pool))
		for _, n := range r.exact.pool {
			if n != "" {
				poolSet[n] = struct{}{}
			}
		}
	}
	totalStored := 0
	for _, list := range stored {
		totalStored += len(list)
	}
	type overlapMockPair struct {
		timed overlapTimedMock
		obj   *models.Mock
	}
	var pairs []overlapMockPair
	mocks := make([]overlapTimedMock, 0, totalStored)
	if fromWindows {
		pairs = make([]overlapMockPair, 0, totalStored)
	}
	// When ownership came from an explicit mappings.yaml (!fromWindows),
	// exclude recordings owned solely by tests omitted from testCases (e.g.
	// smart sets where a Failed partner test stays in mappings.yaml but is not
	// in tests/) so they never leak into surviving overlapping tests.
	var activeOwned map[string]struct{}
	if !fromWindows {
		hasOmittedOwner := false
		for owner := range r.exact.owned {
			if _, inSet := tcByName[owner]; !inSet {
				hasOmittedOwner = true
				break
			}
		}
		if hasOmittedOwner {
			activeOwned = make(map[string]struct{}, totalStored)
			for tcID := range tcByName {
				for _, n := range r.exact.owned[tcID] {
					if n != "" {
						activeOwned[n] = struct{}{}
					}
				}
			}
		}
	}
	mocksSorted := true
	hasWorker := len(r.exact.workerSet) > 0
	for _, list := range stored {
		for _, mk := range list {
			if mk == nil || mk.Name == "" {
				continue
			}
			if mk.OutsideTestScopes() || models.IsIdleAnswer(mk) {
				continue
			}
			if excluded != nil && excluded[mk.Name] {
				continue
			}
			if hasWorker && r.exact.isWorker(mk.Name) {
				continue
			}
			if poolSet != nil {
				if _, inPool := poolSet[mk.Name]; inPool {
					continue
				}
			}
			if activeOwned != nil {
				if _, ok := activeOwned[mk.Name]; !ok {
					continue
				}
			}
			ts := models.PlaceOf(mk)
			if ts.IsZero() {
				ts = mk.Spec.ReqTimestampMock
			}
			if ts.IsZero() {
				continue
			}
			at := ts.UnixNano()
			reqAt := at
			if !mk.Spec.ReqTimestampMock.IsZero() {
				reqAt = mk.Spec.ReqTimestampMock.UnixNano()
			}
			resAt := at
			if !mk.Spec.ResTimestampMock.IsZero() {
				if r := mk.Spec.ResTimestampMock.UnixNano(); r > resAt {
					resAt = r
				}
			}
			if resAt < reqAt {
				resAt = reqAt
			}
			noLend := models.IsMessageDelivery(mk) || models.IsAnswerPlaced(mk)
			if noLend {
				at = resAt
			}
			tm := overlapTimedMock{
				name:   mk.Name,
				at:     at,
				reqAt:  reqAt,
				resAt:  resAt,
				noLend: noLend,
			}
			if mocksSorted && len(mocks) > 0 {
				prev := mocks[len(mocks)-1]
				if at < prev.at {
					mocksSorted = false
				} else if at == prev.at {
					cmp := models.CompareRecordedNumbers(mk.Name, prev.name)
					if cmp < 0 || (cmp == 0 && mk.Name < prev.name) {
						mocksSorted = false
					}
				}
			}
			mocks = append(mocks, tm)
			if fromWindows {
				pairs = append(pairs, overlapMockPair{timed: tm, obj: mk})
			}
		}
	}
	if len(mocks) == 0 {
		return
	}
	var mockObjs []*models.Mock
	if fromWindows {
		if !mocksSorted {
			sort.SliceStable(pairs, func(i, j int) bool {
				a, b := pairs[i].timed, pairs[j].timed
				if a.at != b.at {
					return a.at < b.at
				}
				if c := models.CompareRecordedNumbers(a.name, b.name); c != 0 {
					return c < 0
				}
				return a.name < b.name
			})
		}
		// Deduplicate adjacent identical names in-place and split timed/obj slices.
		out := pairs[:1]
		for i := 1; i < len(pairs); i++ {
			if pairs[i].timed.name != out[len(out)-1].timed.name {
				out = append(out, pairs[i])
			}
		}
		mocks = mocks[:len(out)]
		mockObjs = make([]*models.Mock, len(out))
		for i, pair := range out {
			mocks[i] = pair.timed
			mockObjs[i] = pair.obj
		}
	} else {
		if !mocksSorted {
			sort.SliceStable(mocks, func(i, j int) bool {
				if mocks[i].at != mocks[j].at {
					return mocks[i].at < mocks[j].at
				}
				if c := models.CompareRecordedNumbers(mocks[i].name, mocks[j].name); c != 0 {
					return c < 0
				}
				return mocks[i].name < mocks[j].name
			})
		}
		// Deduplicate adjacent identical names in-place with zero allocations.
		if len(mocks) > 1 {
			out := mocks[:1]
			for i := 1; i < len(mocks); i++ {
				if mocks[i].name != out[len(out)-1].name {
					out = append(out, mocks[i])
				}
			}
			mocks = out
		}
	}

	op := &overlapPlan{
		wins:       wins,
		prefixEnd1: prefixEnd1,
		prefixIdx1: prefixIdx1,
		prefixEnd2: prefixEnd2,
		mocks:      mocks,
	}
	if r.config != nil {
		selList := r.config.Test.SelectedTests[testSetID]
		ignList := r.config.Test.IgnoredTests[testSetID]
		if len(selList) > 0 || len(ignList) > 0 {
			selMap := make(map[string]bool, len(selList))
			for _, n := range selList {
				selMap[n] = true
			}
			ignMap := make(map[string]bool, len(ignList))
			for _, n := range ignList {
				ignMap[n] = true
			}
			ws := make([]bool, len(wins))
			for i, w := range wins {
				if ignMap[w.test] {
					continue
				}
				ws[i] = len(selMap) == 0 || selMap[w.test]
			}
			op.winSelected = ws
		}
	}
	shapeStats := op.initOverlapShapePlan(fromWindows, mockObjs)
	op.shapeStats = shapeStats
	ansResolver := overlapAnswerEvidenceResolver
	setFactory := overlapAnswerEvidenceSetFactory
	if r.exact.overlapAnswerEvidenceSetFactory != nil {
		setFactory = r.exact.overlapAnswerEvidenceSetFactory
	}
	if r.exact.overlapAnswerEvidence != nil {
		ansResolver = r.exact.overlapAnswerEvidence
	} else {
		factory := overlapAnswerEvidenceFactory
		if r.exact.overlapAnswerEvidenceFactory != nil {
			factory = r.exact.overlapAnswerEvidenceFactory
		}
		if factory != nil && fromWindows {
			ansResolver = factory(testCases, mockObjs)
		}
	}
	if ansResolver != nil {
		setFactory = nil
	}
	tokResolver := overlapTokenChainResolver
	if r.exact.overlapTokenChain != nil {
		tokResolver = r.exact.overlapTokenChain
	}
	bounds := defaultOverlapExactMatchBounds()
	if r.exact.overlapExactBounds != nil {
		bounds = *r.exact.overlapExactBounds
	}
	exactStats := op.initOverlapExactMatchWithSetFactory(testSetID, tcByName, mockObjs, mappingCounts, setFactory, ansResolver, tokResolver, bounds, r.logger)
	r.exact.overlap = op
	if r.logger != nil {
		if op.hasGroups {
			logFn := r.logger.Info
			if shapeStats.noKeyCount > 0 {
				logFn = r.logger.Warn
			}
			logFn("armed overlap-window shared candidate serving with call-shape plan",
				zap.String("testSetID", testSetID),
				zap.Int("testWindows", len(wins)),
				zap.Int("ownedRecordings", len(mocks)),
				zap.Int("shapeGroups", shapeStats.groupCount),
				zap.Int("exactGroups", shapeStats.exactGroupCount),
				zap.Int("groupedRecordings", shapeStats.groupedCount),
				zap.Int("uniqueRecordings", shapeStats.uniqueCount),
				zap.Int("noKeyRecordings", shapeStats.noKeyCount),
				zap.Int("exactForcedRecordings", exactStats.forcedCount),
				zap.Int("exactSolvedComponents", exactStats.componentsSolved))
		} else {
			logFn := r.logger.Info
			if shapeStats.noKeyCount > 0 {
				logFn = r.logger.Warn
			}
			logFn("armed overlap-window shared candidate serving without call-shape plan",
				zap.String("testSetID", testSetID),
				zap.Int("testWindows", len(wins)),
				zap.Int("ownedRecordings", len(mocks)),
				zap.String("shapePlanReason", shapeStats.reason),
				zap.Int("overlapRecordings", shapeStats.overlapCount),
				zap.Int("noKeyRecordings", shapeStats.noKeyCount),
				zap.Int("exactForcedRecordings", exactStats.forcedCount),
				zap.Int("exactSolvedComponents", exactStats.componentsSolved))
		}
	}
}

func (op *overlapPlan) ensureWinIndex() {
	op.winIdxOnce.Do(func() {
		idx := make(map[string]int32, len(op.wins))
		for i, w := range op.wins {
			idx[w.test] = int32(i)
		}
		op.winIdxByTest = idx
	})
}

func (op *overlapPlan) ensureMockIndex() {
	op.mockIdxOnce.Do(func() {
		idxMap := make(map[string]int32, len(op.mocks))
		for i, m := range op.mocks {
			idxMap[m.name] = int32(i)
		}
		op.mockIdxByName = idxMap
	})
}

func (op *overlapPlan) ensureOwnerIndex(p *exactPlan) {
	op.ownerIdxOnce.Do(func() {
		owners := make(map[string][]string, len(op.mocks))
		for test, names := range p.owned {
			for _, n := range names {
				if n != "" {
					owners[n] = append(owners[n], test)
				}
			}
		}
		op.ownerByMock = owners
	})
}

// otherMaxEndIn returns the largest window End among wins[0..limit-1]
// excluding skipIdx (pass -1 to include all). Returns (0, false) if none.
func (op *overlapPlan) otherMaxEndIn(limit int, skipIdx int32) (int64, bool) {
	if limit <= 0 {
		return 0, false
	}
	if skipIdx < 0 || op.prefixIdx1[limit-1] != skipIdx {
		return op.prefixEnd1[limit-1], true
	}
	if limit == 1 {
		return 0, false
	}
	return op.prefixEnd2[limit-1], true
}

// windowHasStrictOverlapAt reports whether wins[wIdx] (known to contain at)
// strictly overlaps at least one other window in op.wins that also contains at.
func (op *overlapPlan) windowHasStrictOverlapAt(wIdx int32, at int64) bool {
	w := op.wins[wIdx]
	k := sort.Search(len(op.wins), func(i int) bool { return op.wins[i].start > at })
	if k < 2 {
		return false
	}
	otherEnd, ok := op.otherMaxEndIn(k, wIdx)
	if !ok || otherEnd < at {
		return false
	}
	if w.start < at && w.end > at {
		// Strictly interior to w: any other window covering at strictly overlaps w.
		return true
	}
	if w.end > at {
		// w.start == at < w.end: strict overlap iff some other window has end > at.
		return otherEnd > at
	}
	if w.start < at {
		// w.start < at == w.end: strict overlap iff some other window has start < at && end >= at.
		kBefore := sort.Search(k, func(i int) bool { return op.wins[i].start >= at })
		if kBefore == 0 {
			return false
		}
		oe, ok := op.otherMaxEndIn(kBefore, wIdx)
		return ok && oe >= at
	}
	// Zero-duration window [at, at]: strict overlap iff some other window has start < at < end.
	kBefore := sort.Search(k, func(i int) bool { return op.wins[i].start >= at })
	if kBefore == 0 {
		return false
	}
	oe, ok := op.otherMaxEndIn(kBefore, wIdx)
	return ok && oe > at
}

// atHasStrictOverlap reports whether at lies inside at least two strictly
// overlapping windows in op.wins.
func (op *overlapPlan) atHasStrictOverlap(at int64) bool {
	k := sort.Search(len(op.wins), func(i int) bool { return op.wins[i].start > at })
	if k < 2 {
		return false
	}
	if op.prefixEnd2[k-1] > at {
		// Two distinct windows with start <= at < end always strictly overlap.
		return true
	}
	if op.prefixEnd2[k-1] < at {
		return false
	}
	// prefixEnd2[k-1] == at: check whether a window with start < at has end > at
	// (strictly overlaps the window ending at at) or two windows with start < at
	// have end >= at.
	kBefore := sort.Search(k, func(i int) bool { return op.wins[i].start >= at })
	if kBefore == 0 {
		return false
	}
	if op.prefixEnd1[kBefore-1] > at {
		return true
	}
	return kBefore >= 2 && op.prefixEnd2[kBefore-1] >= at
}

// listedOwnerOverlapsWindow reports whether any listed owner of mockName has a
// recorded window that strictly overlaps w (handles legacy mappings.yaml
// entries attributed across overlapping windows).
func (op *overlapPlan) listedOwnerOverlapsWindow(p *exactPlan, mockName string, w overlapWinSpan) bool {
	op.ensureOwnerIndex(p)
	op.ensureWinIndex()
	for _, owner := range op.ownerByMock[mockName] {
		if owner == w.test {
			continue
		}
		if oIdx, ok := op.winIdxByTest[owner]; ok {
			ow := op.wins[oIdx]
			if ow.start < w.end && w.start < ow.end {
				return true
			}
		}
	}
	return false
}

// overlapCandidatesFor computes the non-required shared candidate recordings
// for test name on demand in O(log M + K) where K is the number of recordings
// in name's recorded window.
func (p *exactPlan) overlapCandidatesFor(name string) []string {
	if p == nil || p.overlap == nil || name == "" {
		return nil
	}
	op := p.overlap
	op.ensureWinIndex()
	wIdx, ok := op.winIdxByTest[name]
	if !ok {
		return nil
	}
	if op.hasGroups || op.hasForced {
		return p.overlapCandidatesPlanned(name, wIdx)
	}
	w := op.wins[wIdx]
	startIdx := sort.Search(len(op.mocks), func(i int) bool { return op.mocks[i].at >= w.start })
	var out []string
	for i := startIdx; i < len(op.mocks) && op.mocks[i].at <= w.end; i++ {
		m := op.mocks[i]
		if op.fromWindows && i < len(op.mockUncertain) && op.mockUncertain[i] {
			out = append(out, m.name)
			continue
		}
		if op.fromWindows && int(wIdx) < len(op.winUngroupedToConcurrent) && op.winUngroupedToConcurrent[wIdx] &&
			i < len(op.mockComp) && op.mockComp[i] == op.compID[wIdx] && p.isOwnedByTest(name, m.name) {
			out = append(out, m.name)
			continue
		}
		if p.isOwnedByTest(name, m.name) {
			continue
		}
		if op.windowHasStrictOverlapAt(wIdx, m.at) || op.listedOwnerOverlapsWindow(p, m.name, w) {
			out = append(out, m.name)
		}
	}
	return op.promoteVerifiedMarks(wIdx, out)
}

// setVerifiedOverlapMarks attaches validated per-test ExactVerified hints from
// mappings.yaml to the overlap plan. Each marked test's entries are checked
// against the loaded mocks' ReqTimestampMock (any mismatch invalidates that
// test's mark), and any mock name claimed by two different valid marked tests
// is ignored. Marks only stably reorder candidates already produced for a test.
func (p *exactPlan) setVerifiedOverlapMarks(verifiedMarks map[string][]models.MockEntry, stored ...[]*models.Mock) {
	if p == nil || p.overlap == nil || len(verifiedMarks) == 0 {
		return
	}
	op := p.overlap
	op.ensureWinIndex()
	op.ensureMockIndex()

	loadedReqAt := make(map[string]int64, len(op.mocks))
	for _, list := range stored {
		for _, mk := range list {
			if mk == nil || mk.Name == "" {
				continue
			}
			if !mk.Spec.ReqTimestampMock.IsZero() {
				loadedReqAt[mk.Name] = mk.Spec.ReqTimestampMock.UnixNano()
			}
		}
	}
	for _, m := range op.mocks {
		if _, ok := loadedReqAt[m.name]; !ok && m.reqAt != 0 {
			loadedReqAt[m.name] = m.reqAt
		}
	}

	validByTest := make(map[string][]models.MockEntry, len(verifiedMarks))
	claimCount := make(map[string]int)
	for testID, entries := range verifiedMarks {
		if len(entries) == 0 {
			continue
		}
		stale := false
		seenInTest := make(map[string]bool, len(entries))
		for _, e := range entries {
			if e.Name == "" {
				continue
			}
			if e.ReqTimestampMock != "" {
				parsed, err := time.Parse(time.RFC3339Nano, e.ReqTimestampMock)
				if err != nil {
					stale = true
					break
				}
				if loaded, ok := loadedReqAt[e.Name]; ok && loaded != 0 && parsed.UnixNano() != loaded {
					stale = true
					break
				}
			}
			seenInTest[e.Name] = true
		}
		if stale {
			continue
		}
		validByTest[testID] = entries
		for nm := range seenInTest {
			claimCount[nm]++
		}
	}
	if len(validByTest) == 0 {
		return
	}

	byWin := make(map[int32]map[string]int64, len(validByTest))
	for testID, entries := range validByTest {
		wIdx, ok := op.winIdxByTest[testID]
		if !ok {
			continue
		}
		var perWin map[string]int64
		for _, e := range entries {
			if e.Name == "" || claimCount[e.Name] > 1 {
				continue
			}
			mIdx, inOverlap := op.mockIdxByName[e.Name]
			if !inOverlap {
				continue
			}
			at := op.mocks[mIdx].reqAt
			if at == 0 {
				at = op.mocks[mIdx].at
			}
			if perWin == nil {
				perWin = make(map[string]int64, len(entries))
			}
			perWin[e.Name] = at
		}
		if len(perWin) > 0 {
			byWin[wIdx] = perWin
		}
	}
	if len(byWin) > 0 {
		op.mu.Lock()
		op.verifiedMarkByWin = byWin
		op.mu.Unlock()
	}
}

// promoteVerifiedMarks stably moves candidate names already present in out
// that belong to wIdx's validated ExactVerified set to the front of out,
// ordered by ReqTimestampMock ascending (tie-breaking on existing out order).
// Never adds a candidate name not already in out. Safe to call with or without
// op.mu held because verifiedMarkByWin is immutable once attached during setup.
func (op *overlapPlan) promoteVerifiedMarks(wIdx int32, out []string) []string {
	if len(out) <= 1 || len(op.verifiedMarkByWin) == 0 {
		return out
	}
	marks := op.verifiedMarkByWin[wIdx]
	if len(marks) == 0 {
		return out
	}
	var marked, rest []string
	for _, nm := range out {
		if _, ok := marks[nm]; ok {
			marked = append(marked, nm)
		} else {
			rest = append(rest, nm)
		}
	}
	if len(marked) == 0 {
		return out
	}
	if len(marked) > 1 {
		sort.SliceStable(marked, func(i, j int) bool {
			return marks[marked[i]] < marks[marked[j]]
		})
	}
	copy(out, marked)
	copy(out[len(marked):], rest)
	return out
}

// hasOverlapShared reports whether overlap sharing is armed for this plan.
func (p *exactPlan) hasOverlapShared() bool {
	return p != nil && p.overlap != nil && len(p.overlap.mocks) > 0
}

// isOverlapShared reports whether mockName can be offered as a shared overlap
// candidate to any test other than its listed owner. Matches the exact same
// predicate as overlapCandidatesFor so loop deferral and set-end reconciliation
// can never diverge.
func (p *exactPlan) isOverlapShared(mockName string) bool {
	if p == nil || p.overlap == nil || mockName == "" {
		return false
	}
	op := p.overlap
	op.ensureMockIndex()
	mIdx, ok := op.mockIdxByName[mockName]
	if !ok {
		return false
	}
	if op.hasForced && int(mIdx) < len(op.forcedOwner) && op.forcedOwner[mIdx] >= 0 {
		return true
	}
	if op.hasGroups && int(mIdx) < len(op.mockGroup) && op.mockGroup[mIdx] >= 0 {
		return true
	}
	if int(mIdx) < len(op.mockComp) {
		if c := op.mockComp[mIdx]; c >= 0 && int(c) < len(op.compSize) && op.compSize[c] >= 2 {
			return true
		}
	}
	at := op.mocks[mIdx].at
	if op.atHasStrictOverlap(at) {
		return true
	}
	// Case 2: walk every window covering at (stopping as soon as prefixEnd1 < at)
	// so a boundary-touching window with larger end never masks a window that
	// strictly overlaps the listed owner.
	k := sort.Search(len(op.wins), func(i int) bool { return op.wins[i].start > at })
	for i := k - 1; i >= 0 && op.prefixEnd1[i] >= at; i-- {
		w := op.wins[i]
		if w.end < at {
			continue
		}
		if !p.isOwnedByTest(w.test, mockName) && op.listedOwnerOverlapsWindow(p, mockName, w) {
			return true
		}
	}
	return false
}

// inOverlapGroup reports whether testID belongs to mockName's recorded overlap
// group (using the exact same strict-overlap / listed-owner predicate as
// overlapCandidatesFor, excluding boundary-touching non-overlapping neighbors).
func (p *exactPlan) inOverlapGroup(mockName, testID string) bool {
	if p == nil || p.overlap == nil || mockName == "" || testID == "" {
		return false
	}
	op := p.overlap
	op.ensureMockIndex()
	mIdx, ok := op.mockIdxByName[mockName]
	if !ok {
		return false
	}
	at := op.mocks[mIdx].at
	if p.isOwnedByTest(testID, mockName) {
		return true
	}
	op.ensureWinIndex()
	wIdx, ok := op.winIdxByTest[testID]
	if !ok {
		return false
	}
	if op.hasForced && int(mIdx) < len(op.forcedOwner) && op.forcedOwner[mIdx] >= 0 && op.mockComp[mIdx] >= 0 && op.compID[wIdx] == op.mockComp[mIdx] {
		return true
	}
	if op.hasGroups && int(mIdx) < len(op.mockGroup) && op.mockGroup[mIdx] >= 0 && op.mockComp[mIdx] >= 0 && op.compID[wIdx] == op.mockComp[mIdx] {
		return true
	}
	if int(mIdx) < len(op.mockComp) && op.mockComp[mIdx] >= 0 && int(op.mockComp[mIdx]) < len(op.compSize) && op.compSize[op.mockComp[mIdx]] >= 2 && op.compID[wIdx] == op.mockComp[mIdx] {
		return true
	}
	w := op.wins[wIdx]
	if at < w.start || at > w.end {
		return false
	}
	return op.windowHasStrictOverlapAt(wIdx, at) || op.listedOwnerOverlapsWindow(p, mockName, w)
}

// withoutOverlapSharedEntries returns entries with overlap-shared recordings
// removed so per-test loop checks defer them to set-end reconciliation. When
// the set has no overlapping recordings, entries is returned unchanged without
// allocating.
func (p *exactPlan) withoutOverlapSharedEntries(entries []models.MockEntry) []models.MockEntry {
	if !p.hasOverlapShared() || len(entries) == 0 {
		return entries
	}
	out := make([]models.MockEntry, 0, len(entries))
	for _, e := range entries {
		if p.isOverlapShared(e.Name) {
			continue
		}
		out = append(out, e)
	}
	return out
}

func countEligibleExpectedEntries(
	entries []models.MockEntry,
	mockKindByName map[string]models.Kind,
	reusableMockNames map[string]bool,
) int {
	return len(eligibleExpectedEntries(entries, mockKindByName, reusableMockNames))
}

// withoutOverlapSharedNames returns names with overlap-shared recordings
// removed (string-slice twin of withoutOverlapSharedEntries for streaming).
func (p *exactPlan) withoutOverlapSharedNames(names []string) []string {
	if !p.hasOverlapShared() || len(names) == 0 {
		return names
	}
	out := make([]string, 0, len(names))
	for _, n := range names {
		if p.isOverlapShared(n) {
			continue
		}
		out = append(out, n)
	}
	return out
}

type overlapTransfer struct {
	mock       string
	listedBy   string
	answeredTo string
}

// reconcileOverlapUnconsumed reconciles overlap-shared expected recordings at
// set end after all tests have run:
//   - If a test's listed overlap recording was consumed by that test itself,
//     it counts toward DepsConsumed.
//   - If it was consumed by another test in the recording's overlap group, the
//     listed test is NOT marked red for "recording not used", and the transfer
//     is summarized in ONE concise report line.
//   - If NO test in the recording's overlap group consumed it, it is charged
//     back to the listed test as genuinely unconsumed (DepResult, UnconsumedMocks,
//     depMissingTests / unexercisedMocksByTest, merged unmade outgoing calls,
//     and FAILED when assertTestMocks is enabled).
//
// mutated reports whether any TestResult row was modified and needs to be
// synced back to reportDB.
func (r *Replayer) reconcileOverlapUnconsumed(
	testSetID string,
	results []models.TestResult,
	expectedMappings map[string][]models.MockEntry,
	consumers map[string][]string,
	consumersKnown bool,
	depAssertionArmed bool,
	reusableMockNames map[string]bool,
	mockKindByName map[string]models.Kind,
	mockLookup map[string]mockDisplayInfo,
	depMissingTests map[string]models.TestStatus,
) (notice string, mutated bool) {
	if r.exact == nil || !r.exact.hasOverlapShared() || !consumersKnown || len(results) == 0 {
		return "", false
	}

	lastIdx := make(map[string]int, len(results))
	for i := range results {
		lastIdx[results[i].TestCaseID] = i
	}

	var transfers []overlapTransfer
	assertDeps := r.assertTestMocks()

	for testID, idx := range lastIdx {
		tr := &results[idx]
		if tr.Status == models.TestStatusIgnored {
			continue
		}
		eligible := eligibleExpectedEntries(expectedMappings[testID], mockKindByName, reusableMockNames)
		if len(eligible) == 0 {
			continue
		}

		var genuineMissing []models.UnconsumedMock
		var unmadeForLog []models.UnconsumedMock
		existingDepRows := len(tr.Result.DepResult)
		missingOverflow := 0

		for depIdx, m := range eligible {
			if !r.exact.isOverlapShared(m.Name) {
				continue
			}
			whoList := consumers[m.Name]
			if slices.Contains(whoList, testID) {
				if depAssertionArmed {
					tr.Result.DepsChecked = true
					tr.Result.DepsConsumed++
					mutated = true
				}
				continue
			}
			answeredBy := ""
			for _, by := range whoList {
				if by != testID && r.exact.inOverlapGroup(m.Name, by) {
					answeredBy = by
					break
				}
			}
			if answeredBy != "" {
				if depAssertionArmed && !tr.Result.DepsChecked {
					tr.Result.DepsChecked = true
					mutated = true
				}
				transfers = append(transfers, overlapTransfer{
					mock:       m.Name,
					listedBy:   testID,
					answeredTo: answeredBy,
				})
				continue
			}
			if !depAssertionArmed {
				continue
			}

			// Genuinely unconsumed by every test in the overlap group.
			tr.Result.DepsChecked = true
			mutated = true
			um := models.UnconsumedMock{Name: m.Name, Kind: m.Kind}
			genuineMissing = append(genuineMissing, um)
			unmadeForLog = append(unmadeForLog, um)

			if existingDepRows < depMissingRowCap {
				depType := depTypeFor(m, mockKindByName, mockLookup)
				target, _ := depTargetsFor(m, depKindFor(m, mockKindByName, mockLookup), mockLookup)
				tr.Result.DepResult = append(tr.Result.DepResult, models.DepResult{
					Name: models.DepRowName(depIdx, depType, target),
					Type: depType,
					Meta: []models.DepMetaResult{{
						Normal:   false,
						Key:      models.DepKeyPresence,
						Expected: models.DepPresenceConsumed,
						Actual:   models.DepPresenceMissing,
					}},
				})
				existingDepRows++
			} else {
				missingOverflow++
			}
		}

		if missingOverflow > 0 {
			tr.Result.DepResult = append(tr.Result.DepResult, models.DepMissingOverflowRow(missingOverflow))
		}
		if len(genuineMissing) == 0 {
			continue
		}

		if provenswitch.On() {
			tr.FailureInfo.UnconsumedMocks = append(tr.FailureInfo.UnconsumedMocks, genuineMissing...)
		}
		if assertDeps {
			if tr.Status == models.TestStatusPassed {
				tr.Status = models.TestStatusFailed
			}
			if tr.Status == models.TestStatusFailed || tr.Status == models.TestStatusObsolete {
				tr.FailureInfo.Category = appendCategoryUnique(slices.Clone(tr.FailureInfo.Category), models.DependencyMissing)
			}
		} else {
			if depMissingTests != nil {
				recordUnexercised(depMissingTests, testID, tr.Status, depLogDebug)
			}
			if tr.Status == models.TestStatusPassed {
				unmadeRows := buildUnmadeOutgoingCallRows(testSetID, testID, unmadeForLog, mockLookup)
				if len(unmadeRows) > 0 {
					r.mockMismatchFailures.AppendUnmadeOutgoingCalls(testSetID, testID, unmadeRows)
					if r.unexercisedMocksByTest != nil {
						for _, m := range filterTestDrivenUnconsumed(unmadeForLog, mockLookup) {
							if m.Name != "" {
								r.unexercisedMocksByTest[testID] = appendOnce(r.unexercisedMocksByTest[testID], m.Name)
							}
						}
					}
				} else if r.unexercisedMocksByTest != nil {
					for _, m := range unmadeForLog {
						if m.Name != "" {
							r.unexercisedMocksByTest[testID] = appendOnce(r.unexercisedMocksByTest[testID], m.Name)
						}
					}
				}
			} else if r.unexercisedMocksByTest != nil {
				for _, m := range unmadeForLog {
					if m.Name != "" {
						r.unexercisedMocksByTest[testID] = appendOnce(r.unexercisedMocksByTest[testID], m.Name)
					}
				}
			}
		}
	}

	if len(transfers) == 0 {
		return "", mutated
	}

	sort.Slice(transfers, func(i, j int) bool {
		if c := models.CompareRecordedNumbers(transfers[i].mock, transfers[j].mock); c != 0 {
			return c < 0
		}
		if transfers[i].mock != transfers[j].mock {
			return transfers[i].mock < transfers[j].mock
		}
		if transfers[i].listedBy != transfers[j].listedBy {
			return transfers[i].listedBy < transfers[j].listedBy
		}
		return transfers[i].answeredTo < transfers[j].answeredTo
	})

	if len(transfers) == 1 {
		t0 := transfers[0]
		notice = fmt.Sprintf("overlapping recorded tests: %s (listed under %s) was answered to %s", t0.mock, t0.listedBy, t0.answeredTo)
	} else {
		const maxExamples = 5
		examples := make([]string, 0, min(len(transfers), maxExamples))
		for i := 0; i < len(transfers) && i < maxExamples; i++ {
			examples = append(examples, fmt.Sprintf("%s: %s -> %s", transfers[i].mock, transfers[i].listedBy, transfers[i].answeredTo))
		}
		suffix := ""
		if len(transfers) > maxExamples {
			suffix = fmt.Sprintf(", +%d more", len(transfers)-maxExamples)
		}
		notice = fmt.Sprintf("overlapping recorded tests: %d listed recordings were answered to another test recorded at the same time (%s%s)",
			len(transfers), strings.Join(examples, ", "), suffix)
	}
	return notice, mutated
}
