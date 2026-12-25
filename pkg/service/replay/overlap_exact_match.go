package replay

import (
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

// Package-level Step (2) plug-in hooks:
//   - overlapAnswerEvidenceFactory: optional set-scoped Step (2a) initializer.
//   - overlapAnswerEvidenceResolver: Step (2a) recorded-answer evidence (runs first).
//   - overlapTokenChainResolver: Step (2b) returned token in later fixed call's
//     request (ranks after answer evidence, never overrides Step 1 or Step 2a).
var (
	overlapAnswerEvidenceFactory  OverlapAnswerEvidenceFactory
	overlapAnswerEvidenceResolver OverlapAnswerEvidenceResolver
	overlapTokenChainResolver     OverlapAnswerEvidenceResolver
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

// initOverlapExactMatch runs Step (1) window + exact mappings.yaml count
// forced-owner matching over every connected overlap component (size >= 2),
// followed by any registered Step (2a)/(2b) evidence resolvers with Step (1)
// re-runs after each fixed call until fixed point.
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
func (op *overlapPlan) initOverlapExactMatch(
	testSetID string,
	tcByName map[string]*models.TestCase,
	mockObjs []*models.Mock,
	mappingEntries map[string][]models.MockEntry,
	answerResolver OverlapAnswerEvidenceResolver,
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

	compMocks := make([][]int32, nC)
	for mIdx, c := range op.mockComp {
		if c >= 0 && int(c) < nC && op.compSize[c] >= 2 {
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

	hasMappingFile := len(mappingEntries) > 0
	if !hasMappingFile {
		noteFallbackN("missing_mappings", ovComps)
		if answerResolver == nil {
			logOverlapExactMatchFallbacks(logger, testSetID, st.componentsSolved, fallbackOrder, fallbackCounts)
			return st
		}
	} else {
		// Ensure owned-mock name lookup is ready so session/startup/worker/
		// passthrough entries in mappings.yaml are excluded from counts.
		op.ensureMockIndex()
	}

	var forcedOwner []int32
	var forcedComp []bool
	var winHasOpen []bool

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
			noteFallback("component_size_bound")
			continue
		}

		ws := int(op.compWinStart[c])

		// Determine per-test exact counts when mappings.yaml is present.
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

		if !hasCounts && answerResolver == nil {
			continue
		}

		// Build fit edges: call m fits test t iff w.start <= m.reqAt && m.resAt <= w.end.
		// Sweep active windows in O(kM * concurrency) using sorted op.wins[ws:we].
		// Because m.reqAt <= m.at <= m.resAt, advancing wPtr up to m.at admits
		// every window with start <= m.reqAt.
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
			noteFallback("edge_bound")
			continue
		}

		localForced := make([]int, kM)
		for i := range localForced {
			localForced[i] = -1
		}
		var remCap []int
		workBudget := bounds.maxWorkSteps
		loggedWorkBound := false
		noteWorkBound := func() {
			if !loggedWorkBound {
				noteFallback("work_step_bound")
				loggedWorkBound = true
			}
		}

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
				forcedPairs, feasible, limitHit := solveOverlapForcedOwners(openIdxs, fitTests, remCap, &workBudget)
				if limitHit {
					noteWorkBound()
					hasCounts = false
				} else if !feasible {
					noteFallback("no_allowed_assignment")
					hasCounts = false
				} else {
					st.componentsSolved++
					for _, pair := range forcedPairs {
						localForced[pair.localM] = pair.localT
						remCap[pair.localT]--
					}
				}
			}
		}

		// Step (2a) answer evidence, then Step (2b) token-in-later-request
		// evidence, each re-running Step (1) after every accepted call until
		// fixed point. Never overrides Step (1) or an earlier Step (2) pick.
		openCount := 0
		for _, f := range localForced {
			if f < 0 {
				openCount++
			}
		}
		needEvidence := openCount > 0 && (answerResolver != nil || (tokenResolver != nil && openCount < kM))
		if needEvidence && len(mockObjs) == nM {
			compTests := make([]*models.TestCase, nT)
			for t := 0; t < nT; t++ {
				if tcByName != nil {
					compTests[t] = tcByName[op.wins[ws+t].test]
				}
			}
			runEvidenceStep := func(resolver OverlapAnswerEvidenceResolver, singlePass bool) bool {
				if resolver == nil {
					return false
				}
				progressedAny := false
				for iter := 0; iter < kM; iter++ {
					if workBudget <= 0 {
						noteWorkBound()
						return progressedAny
					}
					var openCalls []OverlapOpenCall
					var fixedCalls []OverlapFixedCall
					localByMock := make(map[int32]int, kM)
					for lm, mIdx := range mIdxs {
						if localForced[lm] >= 0 {
							fixedCalls = append(fixedCalls, OverlapFixedCall{
								MockIdx: mIdx,
								Mock:    mockObjs[mIdx],
								TestIdx: localForced[lm],
							})
							continue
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
						localByMock[mIdx] = lm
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
					if len(picks) == 0 {
						break
					}
					pickKeys := make([]int32, 0, len(picks))
					for mkIdx := range picks {
						pickKeys = append(pickKeys, mkIdx)
					}
					sort.Slice(pickKeys, func(i, j int) bool { return pickKeys[i] < pickKeys[j] })

					appliedInPass := false
					for _, mkIdx := range pickKeys {
						lm, isOpen := localByMock[mkIdx]
						if !isOpen || localForced[lm] >= 0 {
							continue
						}
						tIdx := picks[mkIdx]
						if tIdx < 0 || tIdx >= nT {
							continue
						}
						if !intSliceContains(fitTests[lm], tIdx) {
							continue
						}
						if hasCounts {
							if remCap[tIdx] <= 0 {
								continue
							}
							localForced[lm] = tIdx
							remCap[tIdx]--
							var remOpen []int
							for j := 0; j < kM; j++ {
								if localForced[j] < 0 {
									remOpen = append(remOpen, j)
								}
							}
							if len(remOpen) > 0 {
								cascaded, feasible, limitHit := solveOverlapForcedOwners(remOpen, fitTests, remCap, &workBudget)
								if limitHit || !feasible {
									localForced[lm] = -1
									remCap[tIdx]++
									if limitHit {
										noteWorkBound()
										return progressedAny
									}
									continue
								}
								for _, pair := range cascaded {
									localForced[pair.localM] = pair.localT
									remCap[pair.localT]--
								}
							}
							appliedInPass = true
							progressedAny = true
						} else {
							localForced[lm] = tIdx
							appliedInPass = true
							progressedAny = true
						}
					}
					if !appliedInPass || singlePass {
						break
					}
				}
				return progressedAny
			}

			for outer := 0; outer < kM; outer++ {
				p1 := runEvidenceStep(answerResolver, false)
				// When answerResolver is active, run at most one token-chain
				// pass before re-entering higher-priority answer evidence.
				p2 := runEvidenceStep(tokenResolver, answerResolver != nil)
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

	if st.forcedCount == 0 {
		return st
	}

	op.forcedOwner = forcedOwner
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

// solveOverlapForcedOwners solves the capacitated bipartite matching over
// openIdxs (kM calls) and tests 0..nT-1 with exact capacities remCap (where
// sum(remCap) == kM). Returns every (localM, localT) pair that takes the SAME
// owner in EVERY allowed assignment:
//   - Dinic max-flow finds one valid assignment of size kM (feasible iff flow == kM).
//   - Because sum(remCap) == kM, every test is saturated in every valid assignment;
//     an alternative assignment for call i exists iff matched edge (i, t) lies on a
//     directed alternating cycle in the residual graph G_res excluding S and Sink,
//     i.e., iff i and kM+t are in the same SCC of G_res.
//   - Iterative Tarjan SCC computes all SCCs in O(V + E) with zero recursion.
//   - Bounded deterministically by *workBudget (edge visits); never reads wall clock.
func solveOverlapForcedOwners(
	openIdxs []int,
	fitTests [][]int,
	remCap []int,
	workBudget *int,
) (forced []overlapForcedPair, feasible bool, limitHit bool) {
	kM := len(openIdxs)
	nT := len(remCap)
	if kM == 0 {
		return nil, true, false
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
			return nil, false, false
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
			return nil, false, true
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
						return nil, false, true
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
				return nil, false, true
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
		return nil, false, false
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
						return nil, false, true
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
	for i := 0; i < kM; i++ {
		t := matched[i]
		if t >= 0 && sccID[i] != sccID[kM+t] {
			forced = append(forced, overlapForcedPair{localM: openIdxs[i], localT: t})
		}
	}
	return forced, true, false
}

func (op *overlapPlan) forcedOwnerOf(mIdx int) int32 {
	if op == nil || !op.hasForced || mIdx < 0 || mIdx >= len(op.forcedOwner) {
		return -1
	}
	return op.forcedOwner[mIdx]
}

func (op *overlapPlan) hasOpenForWin(wIdx int32) bool {
	return op != nil && wIdx >= 0 && int(wIdx) < len(op.winHasOpen) && op.winHasOpen[wIdx]
}
