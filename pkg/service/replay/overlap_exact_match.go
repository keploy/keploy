package replay

import (
	"context"
	"reflect"
	"sort"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// OverlapOpenCall describes a still-open recorded dependency call in a
// connected overlap component after Step (1) forced-owner matching.
// FitTestIdxs lists the indices into componentTests whose recorded window
// contains the call (start <= reqAt && resAt <= end) and whose remaining
// capacity (when mappings.yaml counts are active) is > 0.
type OverlapOpenCall struct {
	MockIdx     int32
	Mock        *models.Mock
	FitTestIdxs []int
}

// OverlapFixedCall describes a recorded dependency call in a connected overlap
// component whose owner has already been proven by Step (1) or an earlier
// Step (2) pass.
type OverlapFixedCall struct {
	MockIdx int32
	Mock    *models.Mock
	TestIdx int
}

// OverlapAnswerEvidenceResolver resolves still-open overlap calls using
// evidence from their recorded answers (and later fixed calls' requests)
// against the component's tests. Implementations live in their own file
// (Step 2) and return a map from open call MockIdx -> index into componentTests
// (0..len(componentTests)-1), or nil/empty when nothing is resolved. The caller
// validates every returned assignment against FitTestIdxs and remaining
// capacity, never overrides Step (1), and re-runs Step (1) after each resolved
// call until fixed point.
type OverlapAnswerEvidenceResolver func(
	openCalls []OverlapOpenCall,
	fixedCalls []OverlapFixedCall,
	componentTests []*models.TestCase,
) map[int32]int

// OverlapAnswerEvidenceFactory initializes a set-scoped Step (2a) resolver
// once per test set (allowing whole-recording checks across all overlap
// components before per-component solving without retaining bodies in memory).
type OverlapAnswerEvidenceFactory func(
	allTests []*models.TestCase,
	allMocks []*models.Mock,
) OverlapAnswerEvidenceResolver

// OverlapAnswerEvidenceSetFactory builds a whole-recording Step (2a) place
// evidence index after Pass 1 (Step 1) completes across every component
// (including single-test components and unselected tests).
type OverlapAnswerEvidenceSetFactory func(
	allTests []*models.TestCase,
	allCalls []OverlapAnswerEvidenceCallInput,
) *OverlapAnswerEvidenceSet

// Package-level Step (2) plug-in hooks:
//   - overlapAnswerEvidenceSetFactory: whole-recording Step (2a) place evidence.
//   - overlapAnswerEvidenceFactory: optional set-scoped Step (2a) initializer.
//   - overlapAnswerEvidenceResolver: Step (2a) recorded-answer evidence (runs first).
//   - overlapTokenChainResolver: Step (2b) returned token in later fixed call's
//     request (ranks after answer evidence, never overrides Step 1 or Step 2a).
var (
	overlapAnswerEvidenceSetFactory OverlapAnswerEvidenceSetFactory
	overlapAnswerEvidenceFactory    OverlapAnswerEvidenceFactory
	overlapAnswerEvidenceResolver   OverlapAnswerEvidenceResolver
	overlapTokenChainSetFactory     OverlapTokenChainSetFactory
	overlapTokenChainResolver       OverlapAnswerEvidenceResolver
)

type overlapExactMatchBounds struct {
	maxTests     int
	maxCalls     int
	maxEdges     int
	maxWorkSteps int
}

func defaultOverlapExactMatchBounds() overlapExactMatchBounds {
	return overlapExactMatchBounds{
		maxTests:     2048,
		maxCalls:     8192,
		maxEdges:     65536,
		maxWorkSteps: 2_000_000,
	}
}

type overlapExactMatchStats struct {
	componentsSolved  int
	componentsSkipped int
	forcedCount       int
}

// initOverlapExactMatchWithContext runs Step (1) window + exact mappings.yaml
// count forced-owner matching over every connected overlap component (size >= 2),
// followed by Step (2a)/(2b) evidence resolvers with Step (1) re-runs after each
// fixed call until fixed point.
//
// A call fits a test iff w.start <= m.reqAt && m.resAt <= w.end. When
// mappings.yaml lists every test in a component (including explicit 0-call
// tests) and the sum of per-test owned call counts equals the number of owned
// calls in the component, Dinic max-flow + iterative Tarjan SCC on the
// residual graph (excluding S and Sink) forces a call to its matched owner iff
// every valid assignment gives it that same owner.
//
// Bounds are purely deterministic (tests, calls, edges, and per-component work
// steps — never wall-clock time). Any missing mappings.yaml, test omitted from
// mappings.yaml, count mismatch, infeasible assignment (e.g. a call outliving
// its request), or bound leaves that component untouched (falling back to
// Step 3 as today), never refuses, logs ONCE per fallback reason at debug
// level, and emits ONE concise Info summary line per set when any component
// fell back (with zero recorded/live values).
func (op *overlapPlan) initOverlapExactMatchWithContext(
	testSetID string,
	tcByName map[string]*models.TestCase,
	mockObjs []*models.Mock,
	extraContextMocks []*models.Mock,
	mappingEntries map[string][]models.MockEntry,
	setFactory OverlapAnswerEvidenceSetFactory,
	answerResolver OverlapAnswerEvidenceResolver,
	tokenSetFactory OverlapTokenChainSetFactory,
	tokenResolver OverlapAnswerEvidenceResolver,
	bounds overlapExactMatchBounds,
	logger *zap.Logger,
) overlapExactMatchStats {
	var st overlapExactMatchStats
	if !op.fromWindows || len(op.compSize) == 0 || len(op.mocks) == 0 || len(op.mockComp) != len(op.mocks) {
		return st
	}
	if bounds.maxTests <= 0 {
		bounds = defaultOverlapExactMatchBounds()
	}

	nC := len(op.compSize)
	nM := len(op.mocks)
	nW := len(op.wins)

	ovComps := 0
	for c := 0; c < nC; c++ {
		if op.compSize[c] >= 2 {
			ovComps++
		}
	}
	if ovComps == 0 {
		return st
	}

	// Preserve per-test names from mappings.yaml even when an overlap group's
	// counts cannot be applied (e.g. a missing test or unconsumed call) so
	// cross-endpoint soft-pick promotion never jumps a recording listed under
	// another test or absent from this test's explicit file entry.
	if len(mappingEntries) > 0 {
		fileOwned := make(map[string]map[string]bool, len(mappingEntries))
		fileListed := make(map[string]bool)
		for testName, entries := range mappingEntries {
			mSet := make(map[string]bool, len(entries))
			for _, e := range entries {
				if e.Name != "" {
					mSet[e.Name] = true
					fileListed[e.Name] = true
				}
			}
			fileOwned[testName] = mSet
		}
		op.fileOwnedByTest = fileOwned
		op.fileListedMock = fileListed
	}

	compMocks := make([][]int32, nC)
	for mIdx, c := range op.mockComp {
		if c >= 0 && int(c) < nC {
			compMocks[c] = append(compMocks[c], int32(mIdx))
		}
	}

	var fallbackOrder []string
	fallbackCounts := make(map[string]int)
	noteFallbackN := func(reason string, n int) {
		if n <= 0 {
			return
		}
		st.componentsSkipped += n
		if fallbackCounts[reason] == 0 {
			fallbackOrder = append(fallbackOrder, reason)
		}
		fallbackCounts[reason] += n
	}
	noteFallback := func(reason string) {
		noteFallbackN(reason, 1)
	}

	useTokenSet := tokenResolver == nil && tokenSetFactory != nil
	hasAnswerStep := setFactory != nil || answerResolver != nil || useTokenSet || tokenResolver != nil
	hasMappingFile := len(mappingEntries) > 0
	if !hasMappingFile {
		noteFallbackN("missing_mappings", ovComps)
		if !hasAnswerStep {
			logOverlapExactMatchFallbacks(logger, testSetID, st.componentsSolved, fallbackOrder, fallbackCounts)
			return st
		}
	} else {
		// Ensure owned-mock name lookup is ready so session/startup/worker/
		// passthrough entries in mappings.yaml are excluded from counts.
		op.ensureMockIndex()
	}

	type compPass1State struct {
		active      bool
		ws          int
		nT          int
		kM          int
		mIdxs       []int32
		fitTests    [][]int
		remCap      []int
		localForced []int
		pass1Forced []bool
		possible    [][]int
		hasCounts   bool
		workBudget  int
		openCount   int
	}
	compStates := make([]compPass1State, nC)
	compSolved := make([]bool, nC)
	anyOpenComp := false
	anySkippedComp := false

	// Pass 1: run Step (1) window + exact count matching across every overlap
	// component (size >= 2).
	for c := 0; c < nC; c++ {
		if op.compSize[c] < 2 {
			continue
		}
		mIdxs := compMocks[c]
		if len(mIdxs) == 0 {
			continue
		}
		nT := int(op.compSize[c])
		kM := len(mIdxs)

		if nT > bounds.maxTests || kM > bounds.maxCalls {
			anySkippedComp = true
			if hasMappingFile || hasAnswerStep {
				noteFallback("component_size_bound")
			}
			continue
		}

		ws := int(op.compWinStart[c])

		hasCounts := false
		var caps []int
		if hasMappingFile {
			caps = make([]int, nT)
			allListed := true
			sumCap := 0
			for t := 0; t < nT; t++ {
				entries, ok := mappingEntries[op.wins[ws+t].test]
				if !ok {
					allListed = false
					break
				}
				cnt := 0
				for _, e := range entries {
					if e.Name == "" {
						continue
					}
					if _, owned := op.mockIdxByName[e.Name]; owned {
						cnt++
					}
				}
				caps[t] = cnt
				sumCap += cnt
			}
			switch {
			case !allListed:
				noteFallback("missing_test_count")
			case sumCap != kM:
				noteFallback("count_mismatch")
			default:
				hasCounts = true
			}
		}

		if !hasCounts && !hasAnswerStep {
			continue
		}

		// Build fit edges: call m fits test t iff w.start <= m.reqAt && m.resAt <= w.end.
		fitTests := make([][]int, kM)
		active := make([]int, 0, min(nT, 16))
		wPtr := 0
		totalEdges := 0
		edgeOverflow := false
		anyUnfit := false
		for lm, mIdx := range mIdxs {
			m := op.mocks[mIdx]
			for wPtr < nT && op.wins[ws+wPtr].start <= m.at {
				if op.wins[ws+wPtr].end >= m.at {
					active = append(active, wPtr)
				}
				wPtr++
			}
			keep := 0
			for _, t := range active {
				wt := op.wins[ws+t]
				if wt.end < m.at {
					continue
				}
				active[keep] = t
				keep++
				if wt.start <= m.reqAt && m.resAt <= wt.end {
					fitTests[lm] = append(fitTests[lm], t)
					totalEdges++
					if totalEdges > bounds.maxEdges {
						edgeOverflow = true
						break
					}
				}
			}
			active = active[:keep]
			if edgeOverflow {
				break
			}
			if len(fitTests[lm]) == 0 {
				anyUnfit = true
			}
		}
		if edgeOverflow {
			anySkippedComp = true
			if hasMappingFile || hasAnswerStep {
				noteFallback("edge_bound")
			}
			continue
		}

		localForced := make([]int, kM)
		possible := make([][]int, kM)
		for i := range localForced {
			localForced[i] = -1
			possible[i] = fitTests[i]
		}
		var remCap []int
		workBudget := bounds.maxWorkSteps

		if hasCounts {
			if anyUnfit {
				noteFallback("no_allowed_assignment")
				hasCounts = false
			} else {
				remCap = make([]int, nT)
				copy(remCap, caps)
				openIdxs := make([]int, kM)
				for i := range openIdxs {
					openIdxs[i] = i
				}
				forcedPairs, possOut, feasible, limitHit := solveOverlapForcedOwnersWithPossible(openIdxs, fitTests, remCap, &workBudget)
				if limitHit {
					noteFallback("work_step_bound")
					hasCounts = false
				} else if !feasible {
					noteFallback("no_allowed_assignment")
					hasCounts = false
				} else {
					st.componentsSolved++
					compSolved[c] = true
					for i, lm := range openIdxs {
						possible[lm] = possOut[i]
					}
					for _, pair := range forcedPairs {
						localForced[pair.localM] = pair.localT
						possible[pair.localM] = []int{pair.localT}
						remCap[pair.localT]--
					}
				}
			}
		}

		openCount := 0
		pass1Forced := make([]bool, kM)
		for lm, f := range localForced {
			if f < 0 {
				openCount++
			} else {
				pass1Forced[lm] = true
			}
		}
		if openCount > 0 {
			anyOpenComp = true
		}
		compStates[c] = compPass1State{
			active:      true,
			ws:          ws,
			nT:          nT,
			kM:          kM,
			mIdxs:       mIdxs,
			fitTests:    fitTests,
			remCap:      remCap,
			localForced: localForced,
			pass1Forced: pass1Forced,
			possible:    possible,
			hasCounts:   hasCounts,
			workBudget:  workBudget,
			openCount:   openCount,
		}
	}

	// Pass 2: build whole-recording Step (2a) place index AND Step (2b)
	// token-chain index ONCE across all tests (including single-test
	// components, unselected tests, outliving calls, and startup/worker/outside
	// context mocks) ONLY when at least one overlap component still has open
	// calls and no component was skipped by a size/edge bound.
	var evSet *OverlapAnswerEvidenceSet
	var tokenSet *OverlapTokenChainSet
	if anyOpenComp && anySkippedComp && (setFactory != nil || useTokenSet) {
		if setFactory != nil {
			noteFallback("answer_evidence_skipped_component")
		}
		if useTokenSet {
			noteFallback("token_chain_skipped_component")
		}
	} else if anyOpenComp && (setFactory != nil || useTokenSet) && len(mockObjs) == nM {
		allTests := make([]*models.TestCase, nW)
		winEnds := make([]int64, nW)
		for wIdx := 0; wIdx < nW; wIdx++ {
			winEnds[wIdx] = op.wins[wIdx].end
			if tcByName != nil {
				allTests[wIdx] = tcByName[op.wins[wIdx].test]
			}
		}
		// Pre-count single-test component owned mocks when mappings.yaml is
		// present so missing/mismatched single-test components carry Doubted=true.
		singleCompCount := make(map[int]int)
		singleMatches := make([]int, 0, 2)
		type singleMockAssign struct {
			mIdx int32
			ws   int
		}
		var singleAssigns []singleMockAssign
		fittedAnyWin := make([]bool, nM)
		singleCPtr := 0
		for mIdx, m := range op.mocks {
			if op.mockComp[mIdx] >= 0 {
				continue
			}
			for singleCPtr < nC && (op.compSize[singleCPtr] != 1 || op.wins[op.compWinStart[singleCPtr]].end < m.at) {
				singleCPtr++
			}
			if singleCPtr >= nC {
				break
			}
			singleMatches = singleMatches[:0]
			for scan := singleCPtr; scan < nC; scan++ {
				if op.compSize[scan] != 1 {
					continue
				}
				ws := int(op.compWinStart[scan])
				wt := op.wins[ws]
				if wt.start > m.at {
					break
				}
				if wt.start <= m.reqAt && m.resAt <= wt.end {
					singleMatches = append(singleMatches, ws)
				}
			}
			if len(singleMatches) == 1 {
				ws := singleMatches[0]
				singleCompCount[ws]++
				singleAssigns = append(singleAssigns, singleMockAssign{mIdx: int32(mIdx), ws: ws})
				fittedAnyWin[mIdx] = true
			}
		}
		singleDoubted := make(map[int]bool)
		if hasMappingFile {
			for ws, actual := range singleCompCount {
				entries, ok := mappingEntries[op.wins[ws].test]
				if !ok {
					singleDoubted[ws] = true
					continue
				}
				cnt := 0
				for _, e := range entries {
					if e.Name == "" {
						continue
					}
					if _, owned := op.mockIdxByName[e.Name]; owned {
						cnt++
					}
				}
				if cnt != actual {
					singleDoubted[ws] = true
				}
			}
		}
		allCalls := make([]OverlapAnswerEvidenceCallInput, 0, nM)
		for _, sa := range singleAssigns {
			allCalls = append(allCalls, OverlapAnswerEvidenceCallInput{
				MockIdx:       sa.mIdx,
				Mock:          mockObjs[sa.mIdx],
				FitTests:      []int{sa.ws},
				PossibleTests: []int{sa.ws},
				Doubted:       singleDoubted[sa.ws],
			})
		}
		for c := 0; c < nC; c++ {
			if op.compSize[c] < 2 {
				continue
			}
			cs := &compStates[c]
			if !cs.active {
				continue
			}
			for lm, mIdx := range cs.mIdxs {
				if len(cs.fitTests[lm]) == 0 {
					continue
				}
				fittedAnyWin[mIdx] = true
				gFit := make([]int, len(cs.fitTests[lm]))
				for i, t := range cs.fitTests[lm] {
					gFit[i] = cs.ws + t
				}
				var gPoss []int
				var isDoubted bool
				if cs.localForced[lm] >= 0 {
					gPoss = []int{cs.ws + cs.localForced[lm]}
					isDoubted = false
				} else {
					gPoss = make([]int, len(cs.possible[lm]))
					for i, t := range cs.possible[lm] {
						gPoss[i] = cs.ws + t
					}
					isDoubted = !cs.hasCounts
				}
				allCalls = append(allCalls, OverlapAnswerEvidenceCallInput{
					MockIdx:       mIdx,
					Mock:          mockObjs[mIdx],
					FitTests:      gFit,
					PossibleTests: gPoss,
					Doubted:       isDoubted,
				})
			}
		}
		var outsideMask []bool
		if useTokenSet {
			outsideMask = make([]bool, nM)
			for i := 0; i < nM; i++ {
				if !fittedAnyWin[i] {
					outsideMask[i] = true
				}
			}
		}
		useCombined := setFactory != nil && len(allCalls) > 0 && useTokenSet &&
			reflect.ValueOf(setFactory).Pointer() == reflect.ValueOf(defaultOverlapAnswerEvidenceSetFactory).Pointer() &&
			reflect.ValueOf(tokenSetFactory).Pointer() == reflect.ValueOf(newOverlapTokenChainSet).Pointer()
		if useCombined {
			evSet, tokenSet = buildOverlapEvidenceAndTokenSets(context.Background(), allTests, winEnds, allCalls, mockObjs, outsideMask, extraContextMocks)
			if evSet != nil && evSet.Aborted() {
				noteFallback("answer_evidence_work_bound")
				evSet = nil
			}
			if tokenSet != nil && tokenSet.Aborted() {
				if reason := tokenSet.FallbackReason(); reason != "" {
					noteFallback(reason)
				} else {
					noteFallback("token_chain_work_bound")
				}
				tokenSet = nil
			}
		} else {
			if setFactory != nil && len(allCalls) > 0 {
				evSet = setFactory(allTests, allCalls)
				if evSet != nil && evSet.Aborted() {
					noteFallback("answer_evidence_work_bound")
					evSet = nil
				}
			}
			if useTokenSet {
				tokenSet = tokenSetFactory(allTests, winEnds, mockObjs, outsideMask, extraContextMocks)
				if tokenSet != nil && tokenSet.Aborted() {
					if reason := tokenSet.FallbackReason(); reason != "" {
						noteFallback(reason)
					} else {
						noteFallback("token_chain_work_bound")
					}
					tokenSet = nil
				}
			}
		}
	}

	var forcedOwner []int32
	var forcedSoft []bool
	var forcedToken []bool
	var forcedComp []bool
	var winHasOpen []bool
	loggedAnswerWorkBound := false
	loggedTokenFallback := false

	// Pass 3: run Step (2a) recorded-answer evidence and Step (2b) token-chain
	// evidence until fixed point per open component, then commit results.
	for c := 0; c < nC; c++ {
		cs := &compStates[c]
		if !cs.active {
			continue
		}
		ws := cs.ws
		nT := cs.nT
		kM := cs.kM
		mIdxs := cs.mIdxs
		fitTests := cs.fitTests
		remCap := cs.remCap
		localForced := cs.localForced
		var localForcedToken []bool
		possible := cs.possible
		hasCounts := cs.hasCounts
		workBudget := cs.workBudget
		openCount := cs.openCount
		loggedWorkBound := false

		anySingleFit := false
		for lm, mIdx := range mIdxs {
			if localForced[lm] < 0 && !op.mocks[mIdx].noLend && len(fitTests[lm]) == 1 {
				anySingleFit = true
				break
			}
		}
		needEvidence := openCount > 0 && (evSet != nil || answerResolver != nil ||
			(tokenSet != nil && (openCount < kM || anySingleFit)) ||
			(tokenResolver != nil && (openCount < kM || anySingleFit)))
		if needEvidence && len(mockObjs) == nM {
			var compTests []*models.TestCase
			if answerResolver != nil || tokenResolver != nil {
				compTests = make([]*models.TestCase, nT)
				for t := 0; t < nT; t++ {
					if tcByName != nil {
						compTests[t] = tcByName[op.wins[ws+t].test]
					}
				}
			}

			runSetPlaceStep := func() bool {
				if evSet == nil {
					return false
				}
				progressedAny := false
				localByMock := make(map[int32]int, kM)
				for lm, mIdx := range mIdxs {
					localByMock[mIdx] = lm
				}
				for iter := 0; iter < kM; iter++ {
					if workBudget <= 0 {
						if !loggedWorkBound {
							noteFallback("work_step_bound")
							loggedWorkBound = true
						}
						return progressedAny
					}
					roundCalls := make([]OverlapAnswerEvidenceRoundCall, 0, kM)
					hasOpen := false
					for lm, mIdx := range mIdxs {
						if len(fitTests[lm]) == 0 {
							continue
						}
						if localForced[lm] >= 0 {
							roundCalls = append(roundCalls, OverlapAnswerEvidenceRoundCall{
								MockIdx:       mIdx,
								PossibleTests: []int{ws + localForced[lm]},
								Doubted:       false,
							})
							continue
						}
						hasOpen = true
						gPoss := make([]int, len(possible[lm]))
						for i, t := range possible[lm] {
							gPoss[i] = ws + t
						}
						roundCalls = append(roundCalls, OverlapAnswerEvidenceRoundCall{
							MockIdx:       mIdx,
							PossibleTests: gPoss,
							Doubted:       !hasCounts,
						})
					}
					if !hasOpen {
						break
					}
					picks := evSet.ResolveRound(roundCalls)
					if evSet.Aborted() {
						if !loggedAnswerWorkBound {
							noteFallback("answer_evidence_work_bound")
							loggedAnswerWorkBound = true
						}
						return progressedAny
					}
					if len(picks) == 0 {
						break
					}
					// Collect all valid picks in deterministic MockIdx order and
					// apply the whole round atomically against Step (1) counts.
					pickKeys := make([]int32, 0, len(picks))
					for mkIdx := range picks {
						pickKeys = append(pickKeys, mkIdx)
					}
					sort.Slice(pickKeys, func(i, j int) bool { return pickKeys[i] < pickKeys[j] })

					type validPick struct {
						lm   int
						tIdx int
					}
					batch := make([]validPick, 0, len(pickKeys))
					batchCapConflict := false
					for _, mkIdx := range pickKeys {
						lm, ok := localByMock[mkIdx]
						if !ok || localForced[lm] >= 0 {
							continue
						}
						// Never apply Step (2a) recorded-answer evidence picks
						// to message deliveries or answer-placed pops (noLend):
						// they stay open for the in-window answer-time delivery
						// rule so a coincidental id in another response cannot
						// hide a delivery from its real caller.
						if op.mocks[mkIdx].noLend {
							continue
						}
						localT := picks[mkIdx] - ws
						if localT < 0 || localT >= nT || !intSliceContains(fitTests[lm], localT) {
							batchCapConflict = true
							break
						}
						batch = append(batch, validPick{lm: lm, tIdx: localT})
					}
					if batchCapConflict || len(batch) == 0 {
						break
					}

					if !hasCounts {
						for _, vp := range batch {
							localForced[vp.lm] = vp.tIdx
							possible[vp.lm] = []int{vp.tIdx}
						}
						progressedAny = true
						continue
					}

					// Tentatively apply the entire round batch and re-run Step (1) ONCE.
					savedForced := append([]int(nil), localForced...)
					savedCap := append([]int(nil), remCap...)
					for _, vp := range batch {
						if remCap[vp.tIdx] <= 0 {
							batchCapConflict = true
							break
						}
						localForced[vp.lm] = vp.tIdx
						remCap[vp.tIdx]--
					}
					if batchCapConflict {
						copy(localForced, savedForced)
						copy(remCap, savedCap)
						break
					}
					var remOpen []int
					for j := 0; j < kM; j++ {
						if localForced[j] < 0 {
							remOpen = append(remOpen, j)
						}
					}
					if len(remOpen) > 0 {
						cascaded, possOut, feasible, limitHit := solveOverlapForcedOwnersWithPossible(remOpen, fitTests, remCap, &workBudget)
						cascadesDelivery := false
						if !limitHit && feasible {
							for _, pair := range cascaded {
								if op.mocks[mIdxs[pair.localM]].noLend {
									cascadesDelivery = true
									break
								}
							}
						}
						if limitHit || !feasible || cascadesDelivery {
							copy(localForced, savedForced)
							copy(remCap, savedCap)
							if limitHit && !loggedWorkBound {
								noteFallback("work_step_bound")
								loggedWorkBound = true
							}
							break
						}
						for i, lm := range remOpen {
							possible[lm] = possOut[i]
						}
						for _, pair := range cascaded {
							localForced[pair.localM] = pair.localT
							possible[pair.localM] = []int{pair.localT}
							remCap[pair.localT]--
						}
					}
					for _, vp := range batch {
						possible[vp.lm] = []int{vp.tIdx}
					}
					progressedAny = true
				}
				return progressedAny
			}

			applyAtomicPickBatch := func(picks map[int32]int, globalTestIdxs bool, isTokenStep bool) bool {
				if len(picks) == 0 {
					return false
				}
				localByMock := make(map[int32]int, kM)
				for lm, mIdx := range mIdxs {
					localByMock[mIdx] = lm
				}
				pickKeys := make([]int32, 0, len(picks))
				for mkIdx := range picks {
					pickKeys = append(pickKeys, mkIdx)
				}
				sort.Slice(pickKeys, func(i, j int) bool { return pickKeys[i] < pickKeys[j] })

				type validPick struct {
					lm   int
					tIdx int
				}
				batch := make([]validPick, 0, len(pickKeys))
				for _, mkIdx := range pickKeys {
					lm, isOpen := localByMock[mkIdx]
					if !isOpen || localForced[lm] >= 0 {
						continue
					}
					// Never apply Step (2) evidence picks to message deliveries
					// or answer-placed pops (noLend): they remain governed by
					// the in-window answer-time delivery rule.
					if op.mocks[mkIdx].noLend {
						continue
					}
					tIdx := picks[mkIdx]
					if globalTestIdxs {
						tIdx -= ws
					}
					if tIdx < 0 || tIdx >= nT || !intSliceContains(fitTests[lm], tIdx) {
						return false
					}
					batch = append(batch, validPick{lm: lm, tIdx: tIdx})
				}
				if len(batch) == 0 {
					return false
				}

				if !hasCounts {
					for _, vp := range batch {
						localForced[vp.lm] = vp.tIdx
						possible[vp.lm] = []int{vp.tIdx}
						if isTokenStep {
							if localForcedToken == nil {
								localForcedToken = make([]bool, kM)
							}
							localForcedToken[vp.lm] = true
						}
					}
					return true
				}

				// Atomic round application under exact mappings.yaml counts:
				// validate all picks together against remCap and run Step (1)
				// ONCE for the whole round, rolling back on any conflict,
				// infeasibility, work-step bound, or noLend cascade.
				savedForced := append([]int(nil), localForced...)
				savedCap := append([]int(nil), remCap...)
				for _, vp := range batch {
					if remCap[vp.tIdx] <= 0 {
						copy(localForced, savedForced)
						copy(remCap, savedCap)
						return false
					}
					localForced[vp.lm] = vp.tIdx
					remCap[vp.tIdx]--
				}
				var remOpen []int
				for j := 0; j < kM; j++ {
					if localForced[j] < 0 {
						remOpen = append(remOpen, j)
					}
				}
				if len(remOpen) > 0 {
					cascaded, possOut, feasible, limitHit := solveOverlapForcedOwnersWithPossible(remOpen, fitTests, remCap, &workBudget)
					cascadesDelivery := false
					if !limitHit && feasible {
						for _, pair := range cascaded {
							if op.mocks[mIdxs[pair.localM]].noLend {
								cascadesDelivery = true
								break
							}
						}
					}
					if limitHit || !feasible || cascadesDelivery {
						copy(localForced, savedForced)
						copy(remCap, savedCap)
						if limitHit && !loggedWorkBound {
							noteFallback("work_step_bound")
							loggedWorkBound = true
						}
						return false
					}
					for i, rlm := range remOpen {
						possible[rlm] = possOut[i]
					}
					for _, pair := range cascaded {
						localForced[pair.localM] = pair.localT
						possible[pair.localM] = []int{pair.localT}
						remCap[pair.localT]--
					}
				}
				for _, vp := range batch {
					possible[vp.lm] = []int{vp.tIdx}
					if isTokenStep {
						if localForcedToken == nil {
							localForcedToken = make([]bool, kM)
						}
						localForcedToken[vp.lm] = true
					}
				}
				return true
			}

			runTokenChainSetStep := func(singlePass bool) bool {
				if tokenSet == nil || tokenSet.Aborted() {
					return false
				}
				progressedAny := false
				for iter := 0; iter < kM; iter++ {
					if workBudget <= 0 {
						if !loggedWorkBound {
							noteFallback("work_step_bound")
							loggedWorkBound = true
						}
						return progressedAny
					}
					roundCalls := make([]OverlapTokenChainRoundCall, 0, kM)
					hasOpen := false
					hasFixed := false
					for lm, mIdx := range mIdxs {
						if localForced[lm] >= 0 {
							roundCalls = append(roundCalls, OverlapTokenChainRoundCall{
								MockIdx:   mIdx,
								FixedTest: ws + localForced[lm],
							})
							hasFixed = true
							continue
						}
						// Without mappings.yaml, a non-delivery call whose
						// [reqAt, resAt] fits ONLY ONE test window is an
						// unambiguous fixed anchor for Step (2b) even when
						// !hasCounts (without mutating localForced).
						if !op.mocks[mIdx].noLend && len(fitTests[lm]) == 1 {
							t := fitTests[lm][0]
							if !hasCounts || remCap[t] > 0 {
								roundCalls = append(roundCalls, OverlapTokenChainRoundCall{
									MockIdx:   mIdx,
									FixedTest: ws + t,
								})
								hasFixed = true
								continue
							}
						}
						var gFits []int
						for _, t := range fitTests[lm] {
							if !hasCounts || remCap[t] > 0 {
								gFits = append(gFits, ws+t)
							}
						}
						if len(gFits) == 0 {
							continue
						}
						hasOpen = true
						roundCalls = append(roundCalls, OverlapTokenChainRoundCall{
							MockIdx:     mIdx,
							FitTestIdxs: gFits,
							FixedTest:   -1,
						})
					}
					if !hasOpen || !hasFixed {
						break
					}
					picks := tokenSet.ResolveRound(roundCalls)
					if tokenSet.Aborted() {
						if !loggedTokenFallback {
							if reason := tokenSet.FallbackReason(); reason != "" {
								noteFallback(reason)
							} else {
								noteFallback("token_chain_work_bound")
							}
							loggedTokenFallback = true
						}
						return progressedAny
					}
					if !applyAtomicPickBatch(picks, true, true) {
						break
					}
					progressedAny = true
					if singlePass {
						break
					}
				}
				return progressedAny
			}

			runEvidenceStep := func(resolver OverlapAnswerEvidenceResolver, singlePass bool, allowSingleWindowAnchor bool) bool {
				if resolver == nil {
					return false
				}
				progressedAny := false
				for iter := 0; iter < kM; iter++ {
					if workBudget <= 0 {
						if !loggedWorkBound {
							noteFallback("work_step_bound")
							loggedWorkBound = true
						}
						return progressedAny
					}
					var openCalls []OverlapOpenCall
					var fixedCalls []OverlapFixedCall
					for lm, mIdx := range mIdxs {
						if localForced[lm] >= 0 {
							fixedCalls = append(fixedCalls, OverlapFixedCall{
								MockIdx: mIdx,
								Mock:    mockObjs[mIdx],
								TestIdx: localForced[lm],
							})
							continue
						}
						if allowSingleWindowAnchor && !op.mocks[mIdx].noLend && len(fitTests[lm]) == 1 {
							t := fitTests[lm][0]
							if !hasCounts || remCap[t] > 0 {
								fixedCalls = append(fixedCalls, OverlapFixedCall{
									MockIdx: mIdx,
									Mock:    mockObjs[mIdx],
									TestIdx: t,
								})
								continue
							}
						}
						var fits []int
						for _, t := range fitTests[lm] {
							if !hasCounts || remCap[t] > 0 {
								fits = append(fits, t)
							}
						}
						if len(fits) == 0 {
							continue
						}
						openCalls = append(openCalls, OverlapOpenCall{
							MockIdx:     mIdx,
							Mock:        mockObjs[mIdx],
							FitTestIdxs: fits,
						})
					}
					if len(openCalls) == 0 {
						break
					}
					picks := resolver(openCalls, fixedCalls, compTests)
					if !applyAtomicPickBatch(picks, false, allowSingleWindowAnchor) {
						break
					}
					progressedAny = true
					if singlePass {
						break
					}
				}
				return progressedAny
			}

			for outer := 0; outer < kM; outer++ {
				if workBudget <= 0 {
					break
				}
				var p1 bool
				if evSet != nil {
					p1 = runSetPlaceStep()
				} else {
					p1 = runEvidenceStep(answerResolver, false, false)
				}
				if workBudget <= 0 {
					break
				}
				var p2 bool
				if tokenSet != nil {
					p2 = runTokenChainSetStep(evSet != nil || answerResolver != nil)
				} else {
					p2 = runEvidenceStep(tokenResolver, evSet != nil || answerResolver != nil, true)
				}
				if !p1 && !p2 {
					break
				}
			}
		}

		// Commit forced assignments and track which windows still have open calls.
		compHadForced := false
		compHasOpen := false
		for lm, tIdx := range localForced {
			if tIdx < 0 {
				compHasOpen = true
				continue
			}
			if forcedOwner == nil {
				forcedOwner = make([]int32, nM)
				for i := range forcedOwner {
					forcedOwner[i] = -1
				}
				forcedComp = make([]bool, nC)
			}
			forcedOwner[mIdxs[lm]] = int32(ws + tIdx)
			if !cs.pass1Forced[lm] {
				if forcedSoft == nil {
					forcedSoft = make([]bool, nM)
				}
				forcedSoft[mIdxs[lm]] = true
			}
			if localForcedToken != nil && localForcedToken[lm] {
				if forcedToken == nil {
					forcedToken = make([]bool, nM)
				}
				forcedToken[mIdxs[lm]] = true
			}
			st.forcedCount++
			compHadForced = true
		}
		if compHadForced {
			forcedComp[c] = true
			if compHasOpen {
				if winHasOpen == nil {
					winHasOpen = make([]bool, nW)
				}
				if hasCounts {
					for t := 0; t < nT; t++ {
						if remCap[t] > 0 {
							winHasOpen[ws+t] = true
						}
					}
				} else {
					for lm, f := range localForced {
						if f >= 0 {
							continue
						}
						for _, t := range fitTests[lm] {
							winHasOpen[ws+t] = true
						}
					}
				}
			}
		}
	}

	logOverlapExactMatchFallbacks(logger, testSetID, st.componentsSolved, fallbackOrder, fallbackCounts)

	// When a component has neither Step (1) count solving nor any Step (2a)/(2b)
	// forced evidence, and no shape group in it was narrowed by alone-window
	// route proof, preserve the recording's unique mappings.yaml ownership order
	// (matching v3.13.23's order) instead of guessing via OwnerOfSpan.
	if hasMappingFile && op.hasGroups {
		compRouteFiltered := make([]bool, nC)
		for gID := range op.groups {
			if op.groups[gID].routeFiltered {
				if gc := op.groups[gID].comp; gc >= 0 && int(gc) < nC {
					compRouteFiltered[gc] = true
				}
			}
		}
		var fileUnprovenComp []bool
		var fileUnprovenOwner []int32
		for c := 0; c < nC; c++ {
			if op.compSize[c] < 2 || compSolved[c] || compRouteFiltered[c] || (forcedComp != nil && forcedComp[c]) {
				continue
			}
			ws, we := int(op.compWinStart[c]), int(op.compWinEnd[c])
			mockOwner := make(map[int32]int32, len(compMocks[c]))
			for wIdx := ws; wIdx < we; wIdx++ {
				entries := mappingEntries[op.wins[wIdx].test]
				if len(entries) == 0 {
					continue
				}
				seenInTest := make(map[int32]struct{}, len(entries))
				for _, e := range entries {
					if e.Name == "" {
						continue
					}
					mIdx, ok := op.mockIdxByName[e.Name]
					if !ok || int(mIdx) >= nM || op.mockComp[mIdx] != int32(c) {
						continue
					}
					if _, dup := seenInTest[mIdx]; dup {
						continue
					}
					seenInTest[mIdx] = struct{}{}
					if prev, exists := mockOwner[mIdx]; !exists {
						mockOwner[mIdx] = int32(wIdx)
					} else if prev != int32(wIdx) {
						mockOwner[mIdx] = -2 // listed under multiple tests
					}
				}
			}
			uniqueAssigned := 0
			for _, ownerW := range mockOwner {
				if ownerW >= 0 {
					uniqueAssigned++
				}
			}
			if uniqueAssigned == 0 {
				continue
			}
			if fileUnprovenComp == nil {
				fileUnprovenComp = make([]bool, nC)
				fileUnprovenOwner = make([]int32, nM)
				for i := range fileUnprovenOwner {
					fileUnprovenOwner[i] = -1
				}
			}
			fileUnprovenComp[c] = true
			for mIdx, ownerW := range mockOwner {
				if ownerW >= 0 {
					fileUnprovenOwner[mIdx] = ownerW
				}
			}
		}
		if fileUnprovenComp != nil {
			op.fileUnprovenComp = fileUnprovenComp
			op.fileUnprovenOwner = fileUnprovenOwner
		}
	}

	if st.forcedCount == 0 {
		return st
	}

	op.forcedOwner = forcedOwner
	op.forcedSoft = forcedSoft
	op.forcedToken = forcedToken
	if len(forcedToken) > 0 && tokenSet != nil && !tokenSet.Aborted() {
		op.tokenSet = tokenSet
	}
	op.hasForced = true
	op.winHasOpen = winHasOpen
	if op.consumedBy == nil {
		op.consumedBy = make([]int32, nM)
		for i := range op.consumedBy {
			op.consumedBy[i] = -1
		}
	}
	if op.finished == nil {
		op.finished = make([]bool, nW)
	}
	if op.winUngroupedToConcurrent == nil {
		op.winUngroupedToConcurrent = make([]bool, nW)
	}
	for c := 0; c < nC; c++ {
		if !forcedComp[c] {
			continue
		}
		ws, we := int(op.compWinStart[c]), int(op.compWinEnd[c])
		for wIdx := ws; wIdx < we; wIdx++ {
			op.winUngroupedToConcurrent[wIdx] = true
		}
	}
	return st
}

func logOverlapExactMatchFallbacks(logger *zap.Logger, testSetID string, solved int, order []string, counts map[string]int) {
	if logger == nil || len(order) == 0 {
		return
	}
	totalSkipped := 0
	nonMissing := 0
	for _, reason := range order {
		n := counts[reason]
		totalSkipped += n
		if reason != "missing_mappings" {
			nonMissing += n
		}
		logger.Debug("overlap exact-count matching fell back to default overlap handling",
			zap.String("testSetID", testSetID),
			zap.String("reason", reason),
			zap.Int("skippedComponents", n))
	}
	if nonMissing == 0 {
		return
	}
	logger.Info("overlap exact-count matching left some overlap groups on default ordering",
		zap.String("testSetID", testSetID),
		zap.Int("solvedComponents", solved),
		zap.Int("skippedComponents", totalSkipped),
		zap.Any("reasons", counts))
}

func intSliceContains(s []int, target int) bool {
	for _, v := range s {
		if v == target {
			return true
		}
	}
	return false
}

type overlapForcedPair struct {
	localM int
	localT int
}

type dinicEdge struct {
	to  int
	rev int
	cap int
}

// solveOverlapForcedOwnersWithPossible solves the capacitated bipartite
// matching over openIdxs (kM calls) and tests 0..nT-1 with exact capacities
// remCap (where sum(remCap) == kM). Returns every (localM, localT) pair that
// takes the SAME owner in EVERY allowed assignment and each open call's set of
// remaining feasible tests:
//   - Dinic max-flow finds one valid assignment of size kM (feasible iff flow == kM).
//   - Because sum(remCap) == kM, every test is saturated in every valid assignment;
//     an alternative assignment for call i exists iff matched edge (i, t) lies on a
//     directed alternating cycle in the residual graph G_res excluding S and Sink,
//     i.e., iff i and kM+t are in the same SCC of G_res.
//   - Iterative Tarjan SCC computes all SCCs in O(V + E) with zero recursion.
//   - Bounded deterministically by *workBudget (edge visits); never reads wall clock.
func solveOverlapForcedOwnersWithPossible(
	openIdxs []int,
	fitTests [][]int,
	remCap []int,
	workBudget *int,
) (forced []overlapForcedPair, possible [][]int, feasible bool, limitHit bool) {
	kM := len(openIdxs)
	nT := len(remCap)
	if kM == 0 {
		return nil, nil, true, false
	}

	src := kM + nT
	sink := src + 1
	nNodes := sink + 1

	adj := make([][]dinicEdge, nNodes)
	addEdge := func(u, v, cap int) {
		adj[u] = append(adj[u], dinicEdge{to: v, rev: len(adj[v]), cap: cap})
		adj[v] = append(adj[v], dinicEdge{to: u, rev: len(adj[u]) - 1, cap: 0})
	}

	for i, lm := range openIdxs {
		addEdge(src, i, 1)
		deg := 0
		for _, t := range fitTests[lm] {
			if remCap[t] > 0 {
				addEdge(i, kM+t, 1)
				deg++
			}
		}
		if deg == 0 {
			return nil, nil, false, false
		}
	}
	for t, c := range remCap {
		if c > 0 {
			addEdge(kM+t, sink, c)
		}
	}

	level := make([]int, nNodes)
	queue := make([]int, 0, nNodes)
	iter := make([]int, nNodes)
	budgetExhausted := false

	var dfs func(u, pushed int) int
	dfs = func(u, pushed int) int {
		if u == sink || pushed == 0 {
			return pushed
		}
		for ; iter[u] < len(adj[u]); iter[u]++ {
			if workBudget != nil {
				*workBudget--
				if *workBudget < 0 {
					budgetExhausted = true
					return 0
				}
			}
			e := &adj[u][iter[u]]
			if e.cap <= 0 || level[e.to] != level[u]+1 {
				continue
			}
			tr := dfs(e.to, min(pushed, e.cap))
			if tr > 0 {
				e.cap -= tr
				adj[e.to][e.rev].cap += tr
				return tr
			}
			if budgetExhausted {
				return 0
			}
		}
		return 0
	}

	flow := 0
	for {
		if workBudget != nil && *workBudget <= 0 {
			return nil, nil, false, true
		}
		for i := range level {
			level[i] = -1
		}
		level[src] = 0
		queue = queue[:0]
		queue = append(queue, src)
		for head := 0; head < len(queue); head++ {
			u := queue[head]
			for _, e := range adj[u] {
				if workBudget != nil {
					*workBudget--
					if *workBudget < 0 {
						return nil, nil, false, true
					}
				}
				if e.cap > 0 && level[e.to] < 0 {
					level[e.to] = level[u] + 1
					queue = append(queue, e.to)
				}
			}
		}
		if level[sink] < 0 {
			break
		}
		for i := range iter {
			iter[i] = 0
		}
		for {
			pushed := dfs(src, kM-flow)
			if budgetExhausted {
				return nil, nil, false, true
			}
			if pushed == 0 {
				break
			}
			flow += pushed
		}
		if flow == kM {
			break
		}
	}
	if flow != kM {
		return nil, nil, false, false
	}

	// Build residual directed graph on V = kM + nT (excluding src and sink).
	nV := kM + nT
	matched := make([]int, kM)
	resAdj := make([][]int, nV)
	for i := 0; i < kM; i++ {
		matched[i] = -1
		for _, e := range adj[i] {
			if e.to < kM || e.to >= nV {
				continue
			}
			if e.cap == 0 {
				matched[i] = e.to - kM
				resAdj[e.to] = append(resAdj[e.to], i)
			} else {
				resAdj[i] = append(resAdj[i], e.to)
			}
		}
	}

	// Iterative Tarjan SCC on resAdj.
	disc := make([]int, nV)
	for i := range disc {
		disc[i] = -1
	}
	low := make([]int, nV)
	onStack := make([]bool, nV)
	tarjanStack := make([]int, 0, nV)
	sccID := make([]int, nV)

	type frame struct {
		u  int
		ei int
	}
	callStack := make([]frame, 0, nV)
	curDisc := 0
	curSCC := 0

	for start := 0; start < nV; start++ {
		if disc[start] != -1 {
			continue
		}
		disc[start] = curDisc
		low[start] = curDisc
		curDisc++
		tarjanStack = append(tarjanStack, start)
		onStack[start] = true
		callStack = append(callStack, frame{u: start, ei: 0})

		for len(callStack) > 0 {
			top := &callStack[len(callStack)-1]
			u := top.u
			if top.ei < len(resAdj[u]) {
				if workBudget != nil {
					*workBudget--
					if *workBudget < 0 {
						return nil, nil, false, true
					}
				}
				w := resAdj[u][top.ei]
				top.ei++
				if disc[w] == -1 {
					disc[w] = curDisc
					low[w] = curDisc
					curDisc++
					tarjanStack = append(tarjanStack, w)
					onStack[w] = true
					callStack = append(callStack, frame{u: w, ei: 0})
				} else if onStack[w] && disc[w] < low[u] {
					low[u] = disc[w]
				}
				continue
			}
			callStack = callStack[:len(callStack)-1]
			if len(callStack) > 0 {
				parent := callStack[len(callStack)-1].u
				if low[u] < low[parent] {
					low[parent] = low[u]
				}
			}
			if low[u] == disc[u] {
				for {
					w := tarjanStack[len(tarjanStack)-1]
					tarjanStack = tarjanStack[:len(tarjanStack)-1]
					onStack[w] = false
					sccID[w] = curSCC
					if w == u {
						break
					}
				}
				curSCC++
			}
		}
	}

	forced = make([]overlapForcedPair, 0, kM)
	possible = make([][]int, kM)
	for i := 0; i < kM; i++ {
		t := matched[i]
		if t >= 0 && sccID[i] != sccID[kM+t] {
			forced = append(forced, overlapForcedPair{localM: openIdxs[i], localT: t})
			possible[i] = []int{t}
			continue
		}
		lm := openIdxs[i]
		var poss []int
		for _, u := range fitTests[lm] {
			if u == t || (remCap[u] > 0 && sccID[kM+u] == sccID[i]) {
				poss = append(poss, u)
			}
		}
		possible[i] = poss
	}
	return forced, possible, true, false
}

func (op *overlapPlan) forcedOwnerOf(mIdx int) int32 {
	if op == nil || !op.hasForced || mIdx < 0 || mIdx >= len(op.forcedOwner) {
		return -1
	}
	return op.forcedOwner[mIdx]
}

// isForcedSoft reports whether mIdx's forced owner was inferred via Step (2a)
// recorded-answer evidence or Step (2b) token-chain evidence (or cascaded from
// it) rather than proven by Step (1) counts alone. Soft owners order
// candidates first for their inferred owner but remain available dead last to
// every other in-window test.
func (op *overlapPlan) isForcedSoft(mIdx int) bool {
	return op != nil && mIdx >= 0 && mIdx < len(op.forcedSoft) && op.forcedSoft[mIdx]
}

// isForcedToken reports whether mIdx's forced owner was directly proven by
// Step (2b) token-chain evidence. Token-proven recordings stay in Tier 1 ahead
// of earlier unproven open recordings and are never promoted into another
// endpoint's Tier 1.
func (op *overlapPlan) isForcedToken(mIdx int) bool {
	return op != nil && mIdx >= 0 && mIdx < len(op.forcedToken) && op.forcedToken[mIdx]
}

func (op *overlapPlan) hasOpenForWin(wIdx int32) bool {
	return op != nil && wIdx >= 0 && int(wIdx) < len(op.winHasOpen) && op.winHasOpen[wIdx]
}
