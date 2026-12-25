package replay

import (
	"math"
	"sort"
	"strconv"
	"strings"

	"go.keploy.io/server/v3/pkg/models"
)

// Point 49b: when overlapping tests make equal calls (or calls differing only
// in recorded app-made values such as own UUIDs or timestamps) and ownership
// was derived from recorded windows (no explicit mappings.yaml), "first open
// test owns it" is only a guess.
//
// Inside each connected overlap component, recordings are grouped by their
// compact 16-byte overlap identity (models.Mock.OverlapKeys: 8-byte shapeHash
// + 8-byte exactHash, computed once during mocks.yaml decode before payloads
// are left on disk):
//   - Exact request comes before shape: within each shape group, recordings
//     sharing the same exactHash form their own exact subgroup with its own
//     sweep-line plan (for repeated exact requests, len >= 2).
//   - The shape group's sweep-line plan is used only when no recording of the
//     group matches the live call exactly (e.g., app-minted UUID + now()).
//   - Route-aware eligibility prevents an unrelated concurrent endpoint (e.g.
//     GET /report open during a test's GET /stock -> PUT -> GET /stock) from
//     stealing the first call in the plan and reversing the test's two answers.
//   - Tier 2b ONLY orders still-to-come tests' planned recordings after Tier 1
//     and Tier 2a; it NEVER caps or drops any unconsumed in-window recording.

const (
	overlapTier3MinInWin = 8
	overlapTier3Cap      = 16
)

// overlapInboundRouteKey extracts the exact inbound route identity for a test:
//   - HTTP: method + path + shape-normalized hash of query and body (so
//     GraphQL operations, JSON-RPC methods, ?id=1 vs ?id=2, and /stock/1 vs
//     /stock/2 stay distinct, while identical endpoints with dynamic UUID/date/
//     epoch values share one route key).
//   - gRPC: :path + shape-normalized hash of request body.
func overlapInboundRouteKey(tc *models.TestCase) string {
	if tc == nil {
		return ""
	}
	if tc.Kind == models.GRPC_EXPORT || (tc.GrpcReq.Headers.PseudoHeaders != nil && tc.GrpcReq.Headers.PseudoHeaders[":path"] != "") {
		path := tc.GrpcReq.Headers.PseudoHeaders[":path"]
		if tc.GrpcReq.Body.DecodedData == "" {
			return "GRPC " + path
		}
		bh := models.OverlapInboundKeyHash(tc.GrpcReq.Body.DecodedData, tc.GrpcReq.Timestamp)
		return "GRPC " + path + "#" + strconv.FormatUint(bh, 16)
	}
	method := string(tc.HTTPReq.Method)
	raw := tc.HTTPReq.URL
	if method == "" && raw == "" {
		return ""
	}
	path := raw
	if idx := strings.IndexByte(path, '#'); idx >= 0 {
		path = path[:idx]
	}
	rawQuery := ""
	if idx := strings.IndexByte(path, '?'); idx >= 0 {
		rawQuery = path[idx+1:]
		path = path[:idx]
	}
	if idx := strings.Index(path, "://"); idx >= 0 {
		rest := path[idx+3:]
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			path = rest[slash:]
		} else {
			path = "/"
		}
	}
	base := method + " " + path
	if rawQuery == "" && tc.HTTPReq.Body == "" {
		return base
	}
	qh := models.OverlapInboundKeyHash(rawQuery+"\x1f"+tc.HTTPReq.Body, tc.HTTPReq.Timestamp)
	return base + "#" + strconv.FormatUint(qh, 16)
}

// overlapRoutePath is the method and path of a route key, without the hash of
// the query and body.
func overlapRoutePath(route string) string {
	path, _, _ := strings.Cut(route, "#")
	return path
}

type overlapShapeKey struct {
	comp int32
	hash uint64
}

type overlapShapeGroup struct {
	comp           int32
	isRead         bool
	singleExact    bool
	eligibleRoutes map[string]bool // nil => all windows in comp are eligible (fast path)
	routesByPath   bool            // eligibleRoutes holds method+path only, not the hash of query and body
	mockIdxs       []int32         // indices into op.mocks, strictly ascending (recorded order)
}

// allows reports whether a test of that route may make the calls of g.
func (g *overlapShapeGroup) allows(route string) bool {
	if g.eligibleRoutes == nil {
		return true
	}
	if g.routesByPath {
		route = overlapRoutePath(route)
	}
	return g.eligibleRoutes[route]
}

type overlapExactGroup struct {
	shapeGroup int32
	comp       int32
	isRead     bool
	mockIdxs   []int32 // indices into op.mocks, strictly ascending (recorded order)
}

type overlapShapePlanStats struct {
	overlapCount    int
	groupedCount    int
	uniqueCount     int
	noKeyCount      int
	groupCount      int
	exactGroupCount int
	reason          string
}

type overlapPlanHeapItem struct {
	wIdx  int32
	count int32
	start int64
	end   int64
}

// initOverlapShapePlan computes connected overlap components and, when
// ownership was derived from windows (fromWindows == true), groups recordings
// by shape key and partitions each shape group into exact-request subgroups,
// running one-pass sweep-line min-heap plans. Always returns explicit
// diagnostic stats so the caller logs why planning is active or inactive.
func (op *overlapPlan) initOverlapShapePlan(fromWindows bool, mockObjs []*models.Mock) overlapShapePlanStats {
	var st overlapShapePlanStats
	nW := len(op.wins)
	if nW < 2 || len(op.mocks) == 0 {
		st.reason = "no overlapping test windows"
		return st
	}

	// Build connected overlap components in one O(W) sweep over sorted windows.
	// Strict overlap: wins[i].start < compEnd. Boundary-touching (==) starts a
	// new component, so non-overlapping tests stay in size-1 components.
	compID := make([]int32, nW)
	var compWinStart, compWinEnd, compSize []int32
	var compMaxEnd []int64
	curComp := int32(0)
	compWinStart = append(compWinStart, 0)
	curEnd := op.wins[0].end
	curSz := int32(1)
	compID[0] = 0
	for i := 1; i < nW; i++ {
		if op.wins[i].start < curEnd {
			compID[i] = curComp
			curSz++
			if op.wins[i].end > curEnd {
				curEnd = op.wins[i].end
			}
		} else {
			compWinEnd = append(compWinEnd, int32(i))
			compSize = append(compSize, curSz)
			compMaxEnd = append(compMaxEnd, curEnd)
			curComp++
			compWinStart = append(compWinStart, int32(i))
			compID[i] = curComp
			curEnd = op.wins[i].end
			curSz = 1
		}
	}
	compWinEnd = append(compWinEnd, int32(nW))
	compSize = append(compSize, curSz)
	compMaxEnd = append(compMaxEnd, curEnd)

	op.compID = compID
	op.compWinStart = compWinStart
	op.compWinEnd = compWinEnd
	op.compSize = compSize

	if !fromWindows {
		st.reason = "explicit mappings.yaml owns overlapping recordings"
		return st
	}
	op.fromWindows = true
	if len(mockObjs) != len(op.mocks) {
		st.reason = "mock objects unavailable for shape planning"
		return st
	}

	// Assign each mock inside a connected overlap component (size >= 2) to its
	// component (disjoint intervals -> single forward pointer, O(M + C)).
	nM := len(op.mocks)
	nC := len(compSize)
	mockComp := make([]int32, nM)
	mockUncertain := make([]bool, nM)
	exactHashes := make([]uint64, nM)
	coarseHashes := make([]uint64, nM)
	hasCoarse := make([]bool, nM)
	for i := range mockComp {
		mockComp[i] = -1
	}

	var groups []overlapShapeGroup
	groupByKey := make(map[overlapShapeKey]int32)
	cPtr := 0
	for mIdx, m := range op.mocks {
		for cPtr < nC && compMaxEnd[cPtr] < m.at {
			cPtr++
		}
		if cPtr >= nC || op.wins[compWinStart[cPtr]].start > m.at {
			continue
		}
		if compSize[cPtr] < 2 {
			continue
		}
		st.overlapCount++
		mockComp[mIdx] = int32(cPtr)
		mockUncertain[mIdx] = op.atHasStrictOverlap(m.at)
		shapeHash, exactHash, coarseHash, isRead, ok := mockObjs[mIdx].OverlapKeysWithCoarse()
		if !ok {
			st.noKeyCount++
			continue
		}
		exactHashes[mIdx] = exactHash
		coarseHashes[mIdx] = coarseHash
		hasCoarse[mIdx] = true
		key := overlapShapeKey{comp: int32(cPtr), hash: shapeHash}
		if gID, exists := groupByKey[key]; exists {
			groups[gID].mockIdxs = append(groups[gID].mockIdxs, int32(mIdx))
		} else {
			gID = int32(len(groups))
			groupByKey[key] = gID
			groups = append(groups, overlapShapeGroup{
				comp:     int32(cPtr),
				isRead:   isRead,
				mockIdxs: []int32{int32(mIdx)},
			})
		}
	}

	op.mockComp = mockComp
	op.mockUncertain = mockUncertain

	// Pass 1: keep multi-recording fine-shape groups (len >= 2) containing at
	// least one uncertain overlapping recording. Collect singletons (len == 1)
	// for Pass 2 coarse-template fallback grouping (handles duration_ms,
	// nanoid/ULID, or non-epoch dynamic values without changing parser judges).
	var coarseGroups []overlapShapeGroup
	var coarseByKey map[overlapShapeKey]int32
	compact := groups[:0]
	for _, g := range groups {
		if len(g.mockIdxs) < 2 {
			mIdx := g.mockIdxs[0]
			if hasCoarse[mIdx] {
				if coarseByKey == nil {
					coarseByKey = make(map[overlapShapeKey]int32)
				}
				ck := overlapShapeKey{comp: g.comp, hash: coarseHashes[mIdx]}
				if cgID, exists := coarseByKey[ck]; exists {
					coarseGroups[cgID].mockIdxs = append(coarseGroups[cgID].mockIdxs, mIdx)
				} else {
					cgID = int32(len(coarseGroups))
					coarseByKey[ck] = cgID
					coarseGroups = append(coarseGroups, overlapShapeGroup{
						comp:     g.comp,
						isRead:   g.isRead,
						mockIdxs: []int32{mIdx},
					})
				}
			} else {
				st.uniqueCount++
			}
			continue
		}
		anyUncertain := false
		for _, mIdx := range g.mockIdxs {
			if mockUncertain[mIdx] {
				anyUncertain = true
				break
			}
		}
		if anyUncertain {
			st.groupedCount += len(g.mockIdxs)
			compact = append(compact, g)
		} else {
			st.uniqueCount += len(g.mockIdxs)
		}
	}
	for _, cg := range coarseGroups {
		if len(cg.mockIdxs) < 2 {
			st.uniqueCount += len(cg.mockIdxs)
			continue
		}
		anyUncertain := false
		for _, mIdx := range cg.mockIdxs {
			if mockUncertain[mIdx] {
				anyUncertain = true
				break
			}
		}
		if anyUncertain {
			sort.Slice(cg.mockIdxs, func(i, j int) bool { return cg.mockIdxs[i] < cg.mockIdxs[j] })
			st.groupedCount += len(cg.mockIdxs)
			compact = append(compact, cg)
		} else {
			st.uniqueCount += len(cg.mockIdxs)
		}
	}
	if len(compact) == 0 {
		op.markUngroupedComponentsLocked(nil)
		switch {
		case st.overlapCount == 0:
			st.reason = "no recordings inside overlap components"
		case st.noKeyCount == st.overlapCount:
			st.reason = "all overlap recordings have no call-shape key"
		default:
			st.reason = "no repeated call shapes in overlap components"
		}
		return st
	}

	// Mark multi-route components so single-route components (e.g. 5,000 tests
	// on POST /req) keep eligibleRoutes == nil for zero-overhead planning.
	compMultiRoute := make([]bool, nC)
	compMultiPath := make([]bool, nC) // several method+path in the component
	for c := 0; c < nC; c++ {
		if compSize[c] < 2 {
			continue
		}
		ws, we := int(compWinStart[c]), int(compWinEnd[c])
		firstRoute := op.wins[ws].route
		for i := ws + 1; i < we; i++ {
			if op.wins[i].route != firstRoute {
				compMultiRoute[c] = true
				if overlapRoutePath(op.wins[i].route) != overlapRoutePath(firstRoute) {
					compMultiPath[c] = true
					break
				}
			}
		}
	}

	mockGroup := make([]int32, nM)
	mockExactGroup := make([]int32, nM)
	shapePlanned := make([]int32, nM)
	exactPlanned := make([]int32, nM)
	consumedBy := make([]int32, nM)
	for i := 0; i < nM; i++ {
		mockGroup[i] = -1
		mockExactGroup[i] = -1
		shapePlanned[i] = -1
		exactPlanned[i] = -1
		consumedBy[i] = -1
	}

	// Partition each shape group into exact-request subgroups by exactHash and
	// determine route-aware eligibility for multi-route components in
	// O((|W_c| + |M_g|) * |active|) using a single forward sweep per group.
	exactGroups := make([]overlapExactGroup, 0, len(compact))
	var exactIdxByHash map[uint64]int32
	var activeWins []int32
	for gID := range compact {
		g := &compact[gID]
		if compMultiRoute[g.comp] {
			// In a multi-route component, a route is eligible for group g ONLY
			// if: (1) one of its windows is the sole covering window of a
			// recording in g (!mockUncertain), OR (2) every window covering any
			// recording of g has that same route. Merely appearing >= 2 times
			// in the component never proves an unrelated route makes calls of g.
			elig := make(map[string]bool, 2)
			ws, we := int(compWinStart[g.comp]), int(compWinEnd[g.comp])
			wPtr := ws
			activeWins = activeWins[:0]
			singleCoveringRoute := ""
			coveringMixed := false
			for _, mIdx := range g.mockIdxs {
				at := op.mocks[mIdx].at
				for wPtr < we && op.wins[wPtr].start <= at {
					if op.wins[wPtr].end >= at {
						activeWins = append(activeWins, int32(wPtr))
					}
					wPtr++
				}
				keep := 0
				for _, wi := range activeWins {
					if op.wins[wi].end < at {
						continue
					}
					activeWins[keep] = wi
					keep++
					rt := op.wins[wi].route
					if !mockUncertain[mIdx] {
						elig[rt] = true
					}
					if !coveringMixed {
						if singleCoveringRoute == "" {
							singleCoveringRoute = rt
						} else if singleCoveringRoute != rt {
							coveringMixed = true
						}
					}
				}
				activeWins = activeWins[:keep]
			}
			if !coveringMixed && singleCoveringRoute != "" {
				elig[singleCoveringRoute] = true
			}
			// The full key (with query and body) decides only when it says which
			// tests make the calls of g: some route is eligible and its windows
			// cover every recording of g. Otherwise tests that differ only in
			// query or body (parallel POST /orders with different bodies) cannot be
			// told apart by it, and method+path decides alone: with one path in the
			// component every window is eligible, with several the same rule
			// applies to the paths, so unrelated endpoints never swap calls.
			allCovered := len(elig) > 0
			if allCovered {
				wPtr = ws
				activeWins = activeWins[:0]
				for _, mIdx := range g.mockIdxs {
					at := op.mocks[mIdx].at
					for wPtr < we && op.wins[wPtr].start <= at {
						if op.wins[wPtr].end >= at {
							activeWins = append(activeWins, int32(wPtr))
						}
						wPtr++
					}
					keep := 0
					covered := false
					for _, wi := range activeWins {
						if op.wins[wi].end < at {
							continue
						}
						activeWins[keep] = wi
						keep++
						if elig[op.wins[wi].route] {
							covered = true
						}
					}
					activeWins = activeWins[:keep]
					if !covered {
						allCovered = false
						break
					}
				}
			}
			if allCovered {
				g.eligibleRoutes = elig
			} else if compMultiPath[g.comp] {
				g.eligibleRoutes, g.routesByPath = op.eligiblePaths(g, mockUncertain), true
			}
		}

		firstExact := exactHashes[g.mockIdxs[0]]
		allSame := true
		for _, mIdx := range g.mockIdxs {
			mockGroup[mIdx] = int32(gID)
			if exactHashes[mIdx] != firstExact {
				allSame = false
			}
		}
		if allSame {
			g.singleExact = true
			egID := int32(len(exactGroups))
			exactGroups = append(exactGroups, overlapExactGroup{
				shapeGroup: int32(gID),
				comp:       g.comp,
				isRead:     g.isRead,
				mockIdxs:   g.mockIdxs,
			})
			for _, mIdx := range g.mockIdxs {
				mockExactGroup[mIdx] = egID
			}
			continue
		}
		if exactIdxByHash == nil {
			exactIdxByHash = make(map[uint64]int32, len(g.mockIdxs))
		} else {
			clear(exactIdxByHash)
		}
		for _, mIdx := range g.mockIdxs {
			eh := exactHashes[mIdx]
			if egID, exists := exactIdxByHash[eh]; exists {
				exactGroups[egID].mockIdxs = append(exactGroups[egID].mockIdxs, mIdx)
				mockExactGroup[mIdx] = egID
			} else {
				egID = int32(len(exactGroups))
				exactIdxByHash[eh] = egID
				exactGroups = append(exactGroups, overlapExactGroup{
					shapeGroup: int32(gID),
					comp:       g.comp,
					isRead:     g.isRead,
					mockIdxs:   []int32{mIdx},
				})
				mockExactGroup[mIdx] = egID
			}
		}
	}

	op.hasGroups = true
	op.mockGroup = mockGroup
	op.mockExactGroup = mockExactGroup
	op.groups = compact
	op.exactGroups = exactGroups
	op.shapePlanned = shapePlanned
	op.exactPlanned = exactPlanned
	op.consumedBy = consumedBy
	op.finished = make([]bool, nW)
	op.shapeDirty = make([]bool, len(compact))
	op.exactDirty = make([]bool, len(exactGroups))
	op.planScratch = make([]overlapPlanHeapItem, 0, 64)
	op.markUngroupedComponentsLocked(mockGroup)

	for egID := range exactGroups {
		if len(exactGroups[egID].mockIdxs) >= 2 {
			op.planExactGroupLocked(int32(egID))
		}
	}
	for gID := range compact {
		if !compact[gID].singleExact {
			op.planShapeGroupLocked(int32(gID))
		}
	}
	st.groupCount = len(compact)
	st.exactGroupCount = len(exactGroups)
	st.reason = "active"
	return st
}

// eligiblePaths returns the method+path values whose tests may make the calls
// of g: those with a window that alone covers a recording of g, or the only one
// among the windows that cover any recording of g. Empty when nothing tells.
func (op *overlapPlan) eligiblePaths(g *overlapShapeGroup, mockUncertain []bool) map[string]bool {
	elig := make(map[string]bool, 2)
	wPtr, we := int(op.compWinStart[g.comp]), int(op.compWinEnd[g.comp])
	var active []int32
	only, mixed := "", false
	for _, mIdx := range g.mockIdxs {
		at := op.mocks[mIdx].at
		for wPtr < we && op.wins[wPtr].start <= at {
			active = append(active, int32(wPtr))
			wPtr++
		}
		keep := 0
		for _, wi := range active {
			if op.wins[wi].end < at {
				continue
			}
			active[keep] = wi
			keep++
			path := overlapRoutePath(op.wins[wi].route)
			if !mockUncertain[mIdx] {
				elig[path] = true
			}
			if only == "" {
				only = path
			} else if only != path {
				mixed = true
			}
		}
		active = active[:keep]
	}
	if !mixed && only != "" {
		elig[only] = true
	}
	return elig
}

// planMockSliceLocked assigns every unconsumed mock in mockIdxs (belonging to
// overlap component c) to an unfinished eligible open test in recorded order,
// preferring open tests whose own answer came AFTER the call's answer
// (w.end >= m.resAt, falling back to any eligible open window if none is
// left), picking the test with the fewest planned mocks so far. Among ties at
// the minimum count, let S be the test with earliest start and E be the test
// with earliest end: pick S when (at - S.start) < 1/4 * (E.end - resAt),
// otherwise pick E.
//
// Prunes expired windows (end < at) in-place on every step so the active slice
// never grows beyond the number of concurrently open tests (zero allocations).
func (op *overlapPlan) planMockSliceLocked(c int32, g *overlapShapeGroup, mockIdxs []int32, dst []int32) {
	wStart := int(op.compWinStart[c])
	wEnd := int(op.compWinEnd[c])

	active := op.planScratch[:0]
	wPtr := wStart

	for _, mIdx := range mockIdxs {
		if op.consumedBy[mIdx] >= 0 {
			dst[mIdx] = -1
			continue
		}
		at := op.mocks[mIdx].at
		for wPtr < wEnd && op.wins[wPtr].start <= at {
			if !op.finished[wPtr] && op.wins[wPtr].end >= at && g.allows(op.wins[wPtr].route) {
				active = append(active, overlapPlanHeapItem{
					wIdx:  int32(wPtr),
					count: 0,
					start: op.wins[wPtr].start,
					end:   op.wins[wPtr].end,
				})
			}
			wPtr++
		}
		// Prune expired windows in-place and simultaneously locate bestE / bestS
		// in both the preferred subset (end >= resAt) and the fallback subset
		// (end >= at) in one cache-local linear pass.
		resAt := op.mocks[mIdx].resAt
		wantRes := resAt > at
		keep := 0
		bestPrefE, bestPrefS := -1, -1
		bestAnyE, bestAnyS := -1, -1
		for i := 0; i < len(active); i++ {
			it := active[i]
			if it.end < at {
				continue
			}
			idx := keep
			active[idx] = it
			keep++

			if wantRes && it.end >= resAt {
				if bestPrefE < 0 || it.count < active[bestPrefE].count {
					bestPrefE, bestPrefS = idx, idx
				} else if it.count == active[bestPrefE].count {
					if it.end < active[bestPrefE].end || (it.end == active[bestPrefE].end && it.wIdx < active[bestPrefE].wIdx) {
						bestPrefE = idx
					}
					if it.start < active[bestPrefS].start || (it.start == active[bestPrefS].start && (it.end < active[bestPrefS].end || (it.end == active[bestPrefS].end && it.wIdx < active[bestPrefS].wIdx))) {
						bestPrefS = idx
					}
				}
			}
			if bestPrefE < 0 {
				if bestAnyE < 0 || it.count < active[bestAnyE].count {
					bestAnyE, bestAnyS = idx, idx
				} else if it.count == active[bestAnyE].count {
					if it.end < active[bestAnyE].end || (it.end == active[bestAnyE].end && it.wIdx < active[bestAnyE].wIdx) {
						bestAnyE = idx
					}
					if it.start < active[bestAnyS].start || (it.start == active[bestAnyS].start && (it.end < active[bestAnyS].end || (it.end == active[bestAnyS].end && it.wIdx < active[bestAnyS].wIdx))) {
						bestAnyS = idx
					}
				}
			}
		}
		active = active[:keep]
		if len(active) == 0 {
			dst[mIdx] = -1
			continue
		}
		bestE, bestS := bestAnyE, bestAnyS
		if bestPrefE >= 0 {
			bestE, bestS = bestPrefE, bestPrefS
		}
		pickIdx := bestE
		if bestS != bestE {
			endRef := resAt
			if endRef < at {
				endRef = at
			}
			dStart := at - active[bestS].start
			dEnd := active[bestE].end - endRef
			if dStart >= 0 && dEnd > 0 && dStart <= math.MaxInt64/4 && 4*dStart < dEnd {
				pickIdx = bestS
			}
		}
		dst[mIdx] = active[pickIdx].wIdx
		active[pickIdx].count++
	}
	op.planScratch = active[:0]
}

func (op *overlapPlan) planShapeGroupLocked(gID int32) {
	g := &op.groups[gID]
	op.planMockSliceLocked(g.comp, g, g.mockIdxs, op.shapePlanned)
	op.shapeDirty[gID] = false
}

func (op *overlapPlan) planExactGroupLocked(egID int32) {
	eg := &op.exactGroups[egID]
	g := &op.groups[eg.shapeGroup]
	op.planMockSliceLocked(eg.comp, g, eg.mockIdxs, op.exactPlanned)
	op.exactDirty[egID] = false
}

// noteOverlapBegin clears prior finished/consumed state when test is retried
// so a retried test receives the same deterministic plan as its first run.
func (p *exactPlan) noteOverlapBegin(name string) {
	if p == nil || p.overlap == nil || !p.overlap.hasGroups || name == "" {
		return
	}
	op := p.overlap
	op.ensureWinIndex()
	wIdx, ok := op.winIdxByTest[name]
	if !ok {
		return
	}
	op.mu.Lock()
	defer op.mu.Unlock()
	if !op.finished[wIdx] {
		return
	}
	op.finished[wIdx] = false
	for mIdx, by := range op.consumedBy {
		if by == wIdx {
			op.consumedBy[mIdx] = -1
			if egID := op.mockExactGroup[mIdx]; egID >= 0 && len(op.exactGroups[egID].mockIdxs) >= 2 {
				op.exactDirty[egID] = true
			}
			if gID := op.mockGroup[mIdx]; gID >= 0 && !op.groups[gID].singleExact {
				op.shapeDirty[gID] = true
			}
		}
	}
}

// noteOverlapDone records test completion and consumed mocks so stolen mocks
// AND unconsumed mocks left behind by a finished test trigger a lazy replan of
// their exact/shape group for remaining open tests.
func (p *exactPlan) noteOverlapDone(name string, consumed []models.MockState) {
	if p == nil || p.overlap == nil || !p.overlap.hasGroups || name == "" {
		return
	}
	op := p.overlap
	op.ensureWinIndex()
	wIdx, ok := op.winIdxByTest[name]
	if !ok {
		return
	}
	op.ensureMockIndex()
	op.mu.Lock()
	defer op.mu.Unlock()
	op.finished[wIdx] = true
	for _, st := range consumed {
		if st.Name == "" {
			continue
		}
		mIdx, found := op.mockIdxByName[st.Name]
		if !found {
			continue
		}
		op.consumedBy[mIdx] = wIdx
		if egID := op.mockExactGroup[mIdx]; egID >= 0 && len(op.exactGroups[egID].mockIdxs) >= 2 {
			if prev := op.exactPlanned[mIdx]; prev >= 0 && prev != wIdx && !op.finished[prev] {
				op.exactDirty[egID] = true
			}
		}
		if gID := op.mockGroup[mIdx]; gID >= 0 && !op.groups[gID].singleExact {
			if prev := op.shapePlanned[mIdx]; prev >= 0 && prev != wIdx && !op.finished[prev] {
				op.shapeDirty[gID] = true
			}
		}
	}
	// If wIdx finished without consuming a mock planned for wIdx inside its
	// window, mark that group dirty so remaining open tests receive it in
	// recorded order in Tier 1 rather than after later mocks.
	w := op.wins[wIdx]
	startIdx := sort.Search(len(op.mocks), func(i int) bool { return op.mocks[i].at >= w.start })
	for i := startIdx; i < len(op.mocks) && op.mocks[i].at <= w.end; i++ {
		if op.consumedBy[i] >= 0 || op.mockGroup[i] < 0 {
			continue
		}
		if egID := op.mockExactGroup[i]; egID >= 0 && len(op.exactGroups[egID].mockIdxs) >= 2 && op.exactPlanned[i] == wIdx {
			op.exactDirty[egID] = true
		}
		if gID := op.mockGroup[i]; !op.groups[gID].singleExact && op.shapePlanned[i] == wIdx {
			op.shapeDirty[gID] = true
		}
	}
}

// markUngroupedComponentsLocked marks every test window wIdx in an overlap
// component that covers at least one ungrouped uncertain recording (lying in
// >= 2 strictly overlapping windows). Once any ungrouped recording in wIdx's
// window moves to Concurrent, all of wIdx's own ungrouped recordings in the
// same overlap component also go through Concurrent in recorded order so
// Owned never jumps ahead of an earlier ungrouped recording in Concurrent.
func (op *overlapPlan) markUngroupedComponentsLocked(mockGroup []int32) {
	if !op.fromWindows || len(op.mockUncertain) == 0 {
		return
	}
	var uncertainAt []int64
	for mIdx, unc := range op.mockUncertain {
		if !unc {
			continue
		}
		if len(mockGroup) > 0 && mockGroup[mIdx] >= 0 {
			continue
		}
		uncertainAt = append(uncertainAt, op.mocks[mIdx].at)
	}
	if len(uncertainAt) == 0 {
		return
	}
	winFlag := make([]bool, len(op.wins))
	for wIdx, w := range op.wins {
		c := op.compID[wIdx]
		if op.compSize[c] < 2 {
			continue
		}
		idx := sort.Search(len(uncertainAt), func(i int) bool { return uncertainAt[i] >= w.start })
		if idx < len(uncertainAt) && uncertainAt[idx] <= w.end {
			winFlag[wIdx] = true
		}
	}
	op.winUngroupedToConcurrent = winFlag
}

// ownedServing returns test name's Owned slice for ExactServing. When
// ownership was derived from windows (fromWindows == true, no explicit
// mappings.yaml), recordings belonging to a multi-recording shape group,
// ungrouped recordings falling in >= 2 strictly overlapping windows, and any
// other ungrouped recordings of a test in the same overlap component once one
// ungrouped recording in its window moved, are all served through Concurrent
// in planned / recorded order so Owned never reverses a test's own calls.
func (p *exactPlan) ownedServing(name string) []string {
	if p == nil {
		return nil
	}
	raw := p.owned[name]
	if len(raw) == 0 {
		return nil
	}
	if p.overlap == nil || !p.overlap.fromWindows {
		return append([]string(nil), raw...)
	}
	op := p.overlap
	op.ensureWinIndex()
	op.ensureMockIndex()
	wIdx := int32(-1)
	if wi, ok := op.winIdxByTest[name]; ok {
		wIdx = wi
	}
	var out []string
	for _, n := range raw {
		if mIdx, ok := op.mockIdxByName[n]; ok && op.isMovedToConcurrentForTest(wIdx, mIdx) {
			continue
		}
		if out == nil {
			out = make([]string, 0, len(raw))
		}
		out = append(out, n)
	}
	return out
}

func (op *overlapPlan) isMovedToConcurrentForTest(wIdx, mIdx int32) bool {
	if op.hasGroups && int(mIdx) < len(op.mockGroup) && op.mockGroup[mIdx] >= 0 {
		return true
	}
	if !op.fromWindows {
		return false
	}
	if int(mIdx) < len(op.mockUncertain) && op.mockUncertain[mIdx] {
		return true
	}
	if wIdx >= 0 && int(wIdx) < len(op.winUngroupedToConcurrent) && op.winUngroupedToConcurrent[wIdx] {
		return int(mIdx) < len(op.mockComp) && op.mockComp[mIdx] == op.compID[wIdx]
	}
	return false
}

func (p *exactPlan) isServedOwnedByTest(test, mockName string) bool {
	if !p.isOwnedByTest(test, mockName) {
		return false
	}
	if p == nil || p.overlap == nil || !p.overlap.fromWindows || mockName == "" {
		return true
	}
	op := p.overlap
	op.ensureWinIndex()
	op.ensureMockIndex()
	mIdx, ok := op.mockIdxByName[mockName]
	if !ok {
		return true
	}
	wIdx := int32(-1)
	if wi, ok := op.winIdxByTest[test]; ok {
		wIdx = wi
	}
	return !op.isMovedToConcurrentForTest(wIdx, mIdx)
}

func (p *exactPlan) hasServedOwnedByTest(test string) bool {
	if p == nil || test == "" {
		return false
	}
	if len(p.ownedSet[test]) == 0 {
		return false
	}
	if p.overlap == nil || !p.overlap.fromWindows {
		return true
	}
	for _, n := range p.owned[test] {
		if p.isServedOwnedByTest(test, n) {
			return true
		}
	}
	return false
}

// overlapCandidatesPlanned computes the 49b candidate order for test wIdx when
// op.hasGroups is true:
//   - Tier 1 (uncapped):
//     (a) unique-exact recordings planned for wIdx by their shape group plan
//     (b) repeated-exact recordings planned for wIdx by their exact subgroup plan
//     Because protocol matchers try exact matches across the entire candidate
//     pool before falling back to dynamic/shape matches, exact-planned
//     recordings always win for repeated exact calls, unique exact requests
//     always find their exact recording, and shape-planned recordings win when
//     no exact recording matches.
//   - Tier 2a (uncapped): other in-window overlap recordings not planned for an
//     unfinished test (unplanned overlap mocks + finished-test leftovers).
//   - Tier 2b (UNCAPPED — ordering only, never drops any unconsumed in-window
//     recording): in-window recordings planned for a still-to-come test.
//   - Tier 3: nearest unused recordings of each low-free shape group in the
//     same connected overlap component outside [w.start, w.end].
//   - Consumed read fallback: at most 1 consumed read per repeated exact
//     subgroup plus at most 1 per shape group for unique-exact reads.
func (p *exactPlan) overlapCandidatesPlanned(name string, wIdx int32) []string {
	op := p.overlap
	w := op.wins[wIdx]

	op.mu.Lock()
	defer op.mu.Unlock()

	startIdx := sort.Search(len(op.mocks), func(i int) bool { return op.mocks[i].at >= w.start })
	endIdx := startIdx
	for endIdx < len(op.mocks) && op.mocks[endIdx].at <= w.end {
		endIdx++
	}

	type winShapeStat struct {
		gID          int32
		inWinFree    int32
		consumedRead bool
	}
	type winExactStat struct {
		egID         int32
		consumedRead bool
	}
	var shapeBuf [8]winShapeStat
	shapeStats := shapeBuf[:0]
	findShapeStat := func(gID int32) *winShapeStat {
		for k := range shapeStats {
			if shapeStats[k].gID == gID {
				return &shapeStats[k]
			}
		}
		shapeStats = append(shapeStats, winShapeStat{gID: gID})
		return &shapeStats[len(shapeStats)-1]
	}

	var exactBuf [8]winExactStat
	exactStats := exactBuf[:0]
	findExactStat := func(egID int32) *winExactStat {
		for k := range exactStats {
			if exactStats[k].egID == egID {
				return &exactStats[k]
			}
		}
		exactStats = append(exactStats, winExactStat{egID: egID})
		return &exactStats[len(exactStats)-1]
	}

	var n1Shape, n1Exact, n2a, n2b, nConsumedRead int
	for i := startIdx; i < endIdx; i++ {
		gID := op.mockGroup[i]
		if gID >= 0 {
			egID := op.mockExactGroup[i]
			repeatedExact := len(op.exactGroups[egID].mockIdxs) >= 2
			if repeatedExact {
				if op.exactDirty[egID] {
					op.planExactGroupLocked(egID)
				}
			} else if op.shapeDirty[gID] {
				op.planShapeGroupLocked(gID)
			}

			sst := findShapeStat(gID)
			if op.consumedBy[i] >= 0 {
				if op.groups[gID].isRead {
					if repeatedExact {
						est := findExactStat(egID)
						if !est.consumedRead {
							est.consumedRead = true
							nConsumedRead++
						}
					} else if !sst.consumedRead {
						sst.consumedRead = true
						nConsumedRead++
					}
				}
				continue
			}

			sst.inWinFree++
			who := op.shapePlanned[i]
			if repeatedExact {
				who = op.exactPlanned[i]
			}
			switch {
			case who == wIdx:
				if repeatedExact {
					n1Exact++
				} else {
					n1Shape++
				}
			case who < 0 || op.finished[who]:
				n2a++
			default:
				n2b++
			}
			continue
		}
		if op.fromWindows && (op.mockUncertain[i] || (int(wIdx) < len(op.winUngroupedToConcurrent) && op.winUngroupedToConcurrent[wIdx] && op.mockComp[i] == op.compID[wIdx] && p.isOwnedByTest(name, op.mocks[i].name))) {
			n2a++
			continue
		}
		if p.isOwnedByTest(name, op.mocks[i].name) {
			continue
		}
		if op.windowHasStrictOverlapAt(wIdx, op.mocks[i].at) || op.listedOwnerOverlapsWindow(p, op.mocks[i].name, w) {
			n2a++
		}
	}

	needTier3 := false
	for k := range shapeStats {
		if shapeStats[k].inWinFree < overlapTier3MinInWin {
			needTier3 = true
			break
		}
	}

	capHint := n1Shape + n1Exact + n2a + n2b + nConsumedRead
	if needTier3 {
		capHint += overlapTier3Cap
	}
	if capHint == 0 {
		return nil
	}
	out := make([]string, 0, capHint)

	// Tier 1a: unique-exact recordings shape-planned for wIdx (uncapped).
	if n1Shape > 0 {
		for i := startIdx; i < endIdx; i++ {
			if op.mockGroup[i] < 0 || op.consumedBy[i] >= 0 {
				continue
			}
			egID := op.mockExactGroup[i]
			if len(op.exactGroups[egID].mockIdxs) == 1 && op.shapePlanned[i] == wIdx {
				out = append(out, op.mocks[i].name)
			}
		}
	}

	// Tier 1b: repeated-exact recordings exact-planned for wIdx (uncapped).
	if n1Exact > 0 {
		for i := startIdx; i < endIdx; i++ {
			if op.mockGroup[i] < 0 || op.consumedBy[i] >= 0 {
				continue
			}
			egID := op.mockExactGroup[i]
			if len(op.exactGroups[egID].mockIdxs) >= 2 && op.exactPlanned[i] == wIdx {
				out = append(out, op.mocks[i].name)
			}
		}
	}

	// Tier 2a: unplanned / finished-test leftovers in window (uncapped).
	if n2a > 0 {
		for i := startIdx; i < endIdx; i++ {
			gID := op.mockGroup[i]
			if gID >= 0 {
				if op.consumedBy[i] >= 0 {
					continue
				}
				egID := op.mockExactGroup[i]
				who := op.shapePlanned[i]
				if len(op.exactGroups[egID].mockIdxs) >= 2 {
					who = op.exactPlanned[i]
				}
				if who != wIdx && (who < 0 || op.finished[who]) {
					out = append(out, op.mocks[i].name)
				}
				continue
			}
			if op.fromWindows && (op.mockUncertain[i] || (int(wIdx) < len(op.winUngroupedToConcurrent) && op.winUngroupedToConcurrent[wIdx] && op.mockComp[i] == op.compID[wIdx] && p.isOwnedByTest(name, op.mocks[i].name))) {
				out = append(out, op.mocks[i].name)
				continue
			}
			if p.isOwnedByTest(name, op.mocks[i].name) {
				continue
			}
			if op.windowHasStrictOverlapAt(wIdx, op.mocks[i].at) || op.listedOwnerOverlapsWindow(p, op.mocks[i].name, w) {
				out = append(out, op.mocks[i].name)
			}
		}
	}

	// Tier 2b: in-window recordings planned for another unfinished test
	// (UNCAPPED: ordering only, so a bulk test or any test's own recording in
	// its window is never refused while free recordings remain).
	if n2b > 0 {
		for i := startIdx; i < endIdx; i++ {
			gID := op.mockGroup[i]
			if gID < 0 || op.consumedBy[i] >= 0 {
				continue
			}
			egID := op.mockExactGroup[i]
			who := op.shapePlanned[i]
			if len(op.exactGroups[egID].mockIdxs) >= 2 {
				who = op.exactPlanned[i]
			}
			if who == wIdx || who < 0 || op.finished[who] {
				continue
			}
			out = append(out, op.mocks[i].name)
		}
	}

	// Tier 3: nearest unused recordings of low-free shape groups in the same
	// connected overlap component outside [w.start, w.end].
	if needTier3 {
		for k := range shapeStats {
			sst := &shapeStats[k]
			if sst.inWinFree >= overlapTier3MinInWin {
				continue
			}
			idxs := op.groups[sst.gID].mockIdxs
			lo := sort.Search(len(idxs), func(pos int) bool { return op.mocks[idxs[pos]].at >= w.start })
			hi := sort.Search(len(idxs), func(pos int) bool { return op.mocks[idxs[pos]].at > w.end })
			left := lo - 1
			right := hi
			want := overlapTier3Cap - int(sst.inWinFree)
			if want < 1 {
				want = 1
			}
			for added := 0; added < want && (left >= 0 || right < len(idxs)); {
				for left >= 0 && op.consumedBy[idxs[left]] >= 0 {
					left--
				}
				for right < len(idxs) && op.consumedBy[idxs[right]] >= 0 {
					right++
				}
				if left < 0 && right >= len(idxs) {
					break
				}
				pickLeft := false
				if left >= 0 && right >= len(idxs) {
					pickLeft = true
				} else if left >= 0 && right < len(idxs) {
					dl := w.start - op.mocks[idxs[left]].at
					dr := op.mocks[idxs[right]].at - w.end
					if dl <= dr {
						pickLeft = true
					}
				}
				if pickLeft {
					out = append(out, op.mocks[idxs[left]].name)
					left--
				} else {
					out = append(out, op.mocks[idxs[right]].name)
					right++
				}
				added++
			}
		}
	}

	// Consumed read fallback: at most 1 per repeated exact subgroup + 1 per
	// shape group for unique-exact reads.
	if nConsumedRead > 0 {
		for k := range shapeStats {
			shapeStats[k].consumedRead = false
		}
		for k := range exactStats {
			exactStats[k].consumedRead = false
		}
		for i := startIdx; i < endIdx; i++ {
			gID := op.mockGroup[i]
			if gID < 0 || op.consumedBy[i] < 0 || !op.groups[gID].isRead {
				continue
			}
			egID := op.mockExactGroup[i]
			if len(op.exactGroups[egID].mockIdxs) >= 2 {
				est := findExactStat(egID)
				if est.consumedRead {
					continue
				}
				est.consumedRead = true
			} else {
				sst := findShapeStat(gID)
				if sst.consumedRead {
					continue
				}
				sst.consumedRead = true
			}
			out = append(out, op.mocks[i].name)
		}
	}

	if len(out) == 0 {
		return nil
	}
	return out
}
