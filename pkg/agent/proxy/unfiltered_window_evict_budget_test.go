package proxy

import (
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func testHTTPWindowKeysWithBody(t *testing.T, method, path, body string, ts time.Time) []string {
	t.Helper()
	mk := makeTestPoolHTTPMock("probe", method, path, body, ts)
	ks, _, _ := integrations.ExtractWindowKeys(mk)
	if len(ks) == 0 {
		t.Fatalf("ExtractWindowKeys(%s %s) returned empty keys", method, path)
	}
	return ks
}

// TestUnfilteredWindow_EvictOverBudgetAtExactViewBoundary_100K verifies that
// across 40 exact tests backed by 100,000 off-heap session HTTP mocks (20 GET
// /item/it-XX cohorts + 20 POST /echo exact-body cohorts of 2,500 mocks each,
// mirroring httppass-mocks-session[x2500]), ServeExactTest evicts
// UnfilteredWindow cohorts back to budgetBytes and clears MockManager's
// outside-state admitted map so resident mocks and live heap stay bounded
// rather than accumulating all 100,000 mocks.
func TestUnfilteredWindow_EvictOverBudgetAtExactViewBoundary_100K(t *testing.T) {
	registerTestHTTPExtractor(t)
	base := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)

	const (
		numCohorts   = 40
		perCohort    = 2500
		totalMocks   = numCohorts * perCohort
		windowBudget = 16 << 20 // 16 MiB decoded budget
	)

	d, err := NewDiskMocksWithBudget(zap.NewNop(), 256<<10)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	d.SetIndexBudget(64 << 20)
	d.SetSortByReqTime()
	d.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	bodyPad := strings.Repeat("x", 220)
	idx := 0
	for c := 0; c < numCohorts; c++ {
		path := fmt.Sprintf("/item/it-%02d", c)
		method := models.Method("GET")
		body := ""
		if c%2 == 1 {
			method = models.Method("POST")
			path = "/echo"
			body = fmt.Sprintf(`{"cohort":%d,"pad":"%s"}`, c, bodyPad)
		}
		for k := 0; k < perCohort; k++ {
			ts := base.Add(time.Duration(idx) * time.Microsecond)
			mk := &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.HTTP,
				Name:    fmt.Sprintf("sess-http-%06d", idx),
				Spec: models.MockSpec{
					Metadata: map[string]string{
						"type":     "Http",
						"lifetime": "session",
					},
					HTTPReq: &models.HTTPReq{
						Method: method,
						URL:    "http://127.0.0.1:18240" + path,
						Header: map[string]string{"Host": "127.0.0.1:18240"},
						Body:   body,
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 200,
						Header:     map[string]string{"Content-Type": "application/json"},
						Body:       fmt.Sprintf(`{"ok":true,"c":%d,"k":%d}`, c, k),
					},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Microsecond),
				},
				TestModeInfo: models.TestModeInfo{
					Lifetime: models.LifetimeSession,
				},
			}
			if err := d.Add(mk); err != nil {
				t.Fatalf("DiskMocks.Add(%d): %v", idx, err)
			}
			idx++
		}
	}
	d.Finalize()

	uw, err := NewUnfilteredWindow(d, windowBudget, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetUnfilteredWindow(uw)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, nil)
	mm.prepareOutside()

	var maxResidentMocks int
	for c := 0; c < numCohorts; c++ {
		mm.ServeExactTest(fmt.Sprintf("test-%02d", c), nil)
		// Post-boundary resident bound after ServeExactTest evicted prior cohorts.
		st := uw.Stats()
		if st.ResidentBytes > windowBudget {
			t.Fatalf("test-%02d: post-boundary ResidentBytes=%d exceeds budget=%d (residentMocks=%d, evicts=%d)",
				c, st.ResidentBytes, windowBudget, st.ResidentMocks, st.EvictCount)
		}
		path := fmt.Sprintf("/item/it-%02d", c)
		method := "GET"
		body := ""
		if c%2 == 1 {
			method = "POST"
			path = "/echo"
			body = fmt.Sprintf(`{"cohort":%d,"pad":"%s"}`, c, bodyPad)
		}
		keys := testHTTPWindowKeysWithBody(t, method, path, body, base)
		if err := integrations.EnsureWindowCohort(mm, models.HTTP, keys...); err != nil {
			t.Fatalf("EnsureWindowCohort(cohort=%d): %v", c, err)
		}
		if stAfter := uw.Stats(); stAfter.ResidentMocks > maxResidentMocks {
			maxResidentMocks = stAfter.ResidentMocks
		}
	}
	// Trigger final boundary eviction.
	mm.ServeExactTest("test-final", nil)

	finalStats := uw.Stats()
	if finalStats.EvictCount == 0 {
		t.Fatalf("expected boundary evictions across 100k session cohorts, got EvictCount=0 (residentMocks=%d)", finalStats.ResidentMocks)
	}
	if finalStats.ResidentMocks >= totalMocks/2 {
		t.Fatalf("ResidentMocks=%d did not stay bounded well below total=%d (maxResident=%d)",
			finalStats.ResidentMocks, totalMocks, maxResidentMocks)
	}
	if finalStats.ResidentBytes > windowBudget {
		t.Fatalf("final ResidentBytes=%d exceeds budget=%d", finalStats.ResidentBytes, windowBudget)
	}

	// Verify MockManager's outside-state admitted sync.Map released evicted mocks.
	admittedCount := 0
	if cur := mm.exact.outside.cur.Load(); cur != nil {
		cur.admitted.Range(func(_, _ any) bool {
			admittedCount++
			return true
		})
	}
	if admittedCount > finalStats.ResidentMocks+64 {
		t.Fatalf("outside-state st.admitted leaked evicted mocks: admitted=%d, resident=%d", admittedCount, finalStats.ResidentMocks)
	}

	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	const maxLiveHeapBytes = 192 << 20
	if ms.HeapAlloc > maxLiveHeapBytes {
		t.Fatalf("HeapAlloc after GC = %d MiB exceeds %d MiB bound across 100k session mocks",
			ms.HeapAlloc>>20, maxLiveHeapBytes>>20)
	}
}

// TestUnfilteredWindow_EvictOverBudget_PreservesInFlightRunningTestAndUsedState verifies:
//   - an open call (BeginCall / inFlight > 0) defers eviction completely,
//   - a running test's owned mocks (v.index), pinned mocks, and payload-mutated
//     overlay mocks are never evicted,
//   - a sort/filter-only used session mock (UpdateUnFilteredMock) CAN be evicted
//     and comes back on re-admission with the exact same SortOrder/IsFiltered,
//   - a deleted mock (DeleteUnFilteredMock) stays deleted on re-admission,
//   - an unused mock comes back unused with its canonical SortOrder,
//   - exact outside spent state survives eviction and re-admission,
//   - concurrent EnsureWindowCohort / BeginCall / ServeExactTest passes -race.
func TestUnfilteredWindow_EvictOverBudget_PreservesInFlightRunningTestAndUsedState(t *testing.T) {
	registerTestWindowExtractor(t)
	base := time.Date(2026, 12, 27, 7, 0, 0, 0, time.UTC)

	var mocks []*models.Mock
	for c := 0; c < 12; c++ {
		for k := 0; k < 200; k++ {
			idx := c*200 + k
			meta := map[string]string{
				"wkey": fmt.Sprintf("cohort-%02d", c),
			}
			if idx == 0 {
				meta["pinned"] = "true"
			}
			m := makeTestWindowMock(fmt.Sprintf("uw-ev-%04d", idx), testWindowKind, base.Add(time.Duration(idx)*time.Millisecond), meta)
			m.TestModeInfo.Lifetime = models.LifetimeSession
			mocks = append(mocks, m)
		}
	}
	d := newTestWindowDisk(t, mocks)
	// Tiny budget (128 KiB) forces eviction once more than 1 cohort is admitted.
	uw, err := NewUnfilteredWindow(d, 128<<10, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetUnfilteredWindow(uw)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, nil)
	mm.prepareOutside()
	mm.ServeExactTest("t-0", nil)

	// Admit cohort-01 (strictly outside the initial band [bandLo, bandHi) so
	// every non-protected mock in cohort-01 enters admitOrder and is eligible
	// for EvictOverBudget).
	if err := integrations.EnsureWindowCohort(mm, testWindowKind, "cohort-01"); err != nil {
		t.Fatalf("EnsureWindowCohort(1): %v", err)
	}
	// Find live resident copies of uw-ev-0201 (payload overlay), uw-ev-0202 (sort-only used),
	// uw-ev-0203 (deleted), uw-ev-0204 (owned by next running test), uw-ev-0205 (unused).
	findLive := func(name string) *models.Mock {
		mm.treesMu.RLock()
		u := mm.unfiltered
		mm.treesMu.RUnlock()
		if u == nil {
			return nil
		}
		return u.findByName(name)
	}
	mPayload := findLive("uw-ev-0201")
	mSortUsed := findLive("uw-ev-0202")
	mDeleted := findLive("uw-ev-0203")
	mOwned := findLive("uw-ev-0204")
	mUnused := findLive("uw-ev-0205")
	mLearned := findLive("uw-ev-0207")
	mSamePtr := findLive("uw-ev-0208")
	if mPayload == nil || mSortUsed == nil || mDeleted == nil || mOwned == nil || mUnused == nil || mLearned == nil || mSamePtr == nil {
		t.Fatalf("missing expected resident mocks after cohort-01 admission")
	}
	origUnusedSort := mUnused.TestModeInfo.SortOrder

	// 1. Payload-mutating overlay (ReqBodyNoise changed) -> must stay protected.
	payloadCopy := mPayload.ShallowCopy()
	payloadCopy.Spec.ReqBodyNoise = map[string][]string{"id": {"1"}}
	payloadCopy.TestModeInfo.SortOrder = 888888
	uw.NoteUpdate(mPayload, payloadCopy)

	// 1b. Learned vars/binds overlay (unexported Spec.learned via SetLearned) ->
	//     must retain ov.postServe and NEVER be evicted (B1 regression check).
	learnedCopy := mLearned.ShallowCopy()
	learnedCopy.Spec.SetLearned(models.MockVariables{"tok": {Recorded: "abc"}}, nil)
	learnedCopy.TestModeInfo.SortOrder = 888889
	uw.NoteUpdate(mLearned, learnedCopy)

	// 1c. Same-pointer in-place update (old == next) -> conservatively retains
	//     ov.postServe and NEVER gets misclassified as sortOnly (B1 check).
	uw.NoteUpdate(mSamePtr, mSamePtr)

	// 2. SortOrder/IsFiltered-only update (standard session serve) -> evictable,
	//    must come back with exact same SortOrder and IsFiltered=false!
	const usedSortOrder int64 = 777777
	sortCopy := mSortUsed.ShallowCopy()
	sortCopy.TestModeInfo.SortOrder = usedSortOrder
	sortCopy.TestModeInfo.IsFiltered = false
	uw.NoteUpdate(mSortUsed, sortCopy)

	// 3. DeleteUnFilteredMock -> remove from unfiltered tree + NoteDelete so
	//    it must stay deleted across eviction and re-admission!
	mm.treesMu.Lock()
	mm.unfiltered.delete(mDeleted.TestModeInfo)
	if kt := mm.unfilteredByKind[mDeleted.Kind]; kt != nil {
		kt.delete(mDeleted.TestModeInfo)
	}
	mm.treesMu.Unlock()
	uw.NoteDelete(mDeleted.Name)

	// 4. Mark uw-ev-0206 spent in outsideState (exact spent map) -> must survive eviction!
	if cur := mm.exact.outside.cur.Load(); cur != nil {
		cur.spent.Store("uw-ev-0206", struct{}{})
		cur.spentN.Add(1)
	}

	// Admit cohort-02..cohort-04 so residentBytes >> 128 KiB.
	for c := 2; c <= 4; c++ {
		if err := integrations.EnsureWindowCohort(mm, testWindowKind, fmt.Sprintf("cohort-%02d", c)); err != nil {
			t.Fatalf("EnsureWindowCohort(%d): %v", c, err)
		}
	}

	// Check open-call protection: while BeginCall() is held, ServeExactTest MUST defer eviction.
	endOpen := uw.BeginCall()
	evictsBeforeOpen := uw.Stats().EvictCount
	deferredBeforeOpen := uw.Stats().EvictionDeferred
	mm.ServeExactTest("t-open-deferred", []*models.Mock{mOwned.ShallowCopy()})
	if uw.Stats().EvictCount != evictsBeforeOpen {
		t.Fatalf("EvictOverBudget evicted while open call was in flight: before=%d after=%d",
			evictsBeforeOpen, uw.Stats().EvictCount)
	}
	if uw.Stats().EvictionDeferred <= deferredBeforeOpen {
		t.Fatalf("expected EvictionDeferred to increment while open call held")
	}
	endOpen()

	// Now with inFlight == 0, open a running test owning mOwned (uw-ev-0204).
	mm.ServeExactTest("t-evict-protect-owned", []*models.Mock{mOwned.ShallowCopy()})
	if uw.Stats().EvictCount == 0 {
		t.Fatalf("expected EvictOverBudget to evict cohorts when inFlight == 0")
	}

	uw.mu.Lock()
	_, pinnedStillRes := uw.residentByName["uw-ev-0000"]
	_, payloadStillRes := uw.residentByName["uw-ev-0201"]
	_, sortUsedResAfterEvict := uw.residentByName["uw-ev-0202"]
	_, ownedStillRes := uw.residentByName["uw-ev-0204"]
	_, unusedResAfterEvict := uw.residentByName["uw-ev-0205"]
	_, learnedStillRes := uw.residentByName["uw-ev-0207"]
	_, samePtrStillRes := uw.residentByName["uw-ev-0208"]
	learnedOv := uw.overlay["uw-ev-0207"]
	samePtrOv := uw.overlay["uw-ev-0208"]
	uw.mu.Unlock()
	if !pinnedStillRes {
		t.Fatalf("pinned mock uw-ev-0000 was unexpectedly evicted")
	}
	if !payloadStillRes {
		t.Fatalf("payload-overlay mock uw-ev-0201 was unexpectedly evicted")
	}
	if !learnedStillRes || learnedOv.postServe == nil || len(learnedOv.postServe.Spec.Learned()) == 0 {
		t.Fatalf("learned-vars mock uw-ev-0207 lost overlay or was evicted (res=%v, postServe=%v)", learnedStillRes, learnedOv.postServe != nil)
	}
	if !samePtrStillRes || samePtrOv.postServe == nil {
		t.Fatalf("same-pointer update uw-ev-0208 lost overlay or was evicted (res=%v, postServe=%v)", samePtrStillRes, samePtrOv.postServe != nil)
	}
	if !ownedStillRes {
		t.Fatalf("running test's owned mock uw-ev-0204 was unexpectedly evicted")
	}
	if sortUsedResAfterEvict {
		t.Fatalf("sort-only used mock uw-ev-0202 should have been evicted to reclaim payload")
	}
	if unusedResAfterEvict {
		t.Fatalf("unused mock uw-ev-0205 should have been evicted")
	}

	// Verify an evicted mock still resolves cleanly via off-heap fallback.
	if cur := mm.exact.outside.cur.Load(); cur != nil {
		if resolved := mm.resolveOutsideStaged(cur, mocks[250]); resolved == nil || resolved.Name != mocks[250].Name {
			t.Fatalf("resolveOutsideStaged(%s) = %v, want non-nil off-heap resolution", mocks[250].Name, resolved)
		}
	}

	// Re-admit cohort-01 and verify EVERY used/unused/deleted state returned identically!
	if err := integrations.EnsureWindowCohort(mm, testWindowKind, "cohort-01"); err != nil {
		t.Fatalf("re-admit cohort-01 failed: %v", err)
	}
	reSortUsed := findLive("uw-ev-0202")
	if reSortUsed == nil {
		t.Fatalf("re-admitted sort-only used mock uw-ev-0202 missing")
	}
	if reSortUsed.TestModeInfo.SortOrder != usedSortOrder || reSortUsed.TestModeInfo.IsFiltered != false {
		t.Fatalf("re-admitted uw-ev-0202 lost used state: got SortOrder=%d IsFiltered=%v, want SortOrder=%d IsFiltered=false",
			reSortUsed.TestModeInfo.SortOrder, reSortUsed.TestModeInfo.IsFiltered, usedSortOrder)
	}
	if findLive("uw-ev-0203") != nil {
		t.Fatalf("deleted mock uw-ev-0203 was resurrected on re-admission")
	}
	reUnused := findLive("uw-ev-0205")
	if reUnused == nil || reUnused.TestModeInfo.SortOrder != origUnusedSort {
		t.Fatalf("re-admitted unused mock uw-ev-0205 sort mismatch: got %v (want SortOrder=%d)", reUnused, origUnusedSort)
	}
	if cur := mm.exact.outside.cur.Load(); cur == nil || !outsideSpent(cur, nil, nil, "uw-ev-0206", false, false) {
		t.Fatalf("outsideState.spent lost uw-ev-0206 across eviction and re-admission")
	}

	// Concurrent readers + boundary switches exercising EvictOverBudget under -race.
	var wg sync.WaitGroup
	for g := 0; g < 3; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for c := 0; c < 12; c++ {
				end := uw.BeginCall()
				_ = integrations.EnsureWindowCohort(mm, testWindowKind, fmt.Sprintf("cohort-%02d", (c+id)%12))
				end()
			}
		}(g)
	}
	for c := 1; c < 12; c++ {
		mm.ServeExactTest(fmt.Sprintf("t-race-%d", c), nil)
	}
	wg.Wait()
	mm.ServeExactTest("t-race-done", nil)
}

// TestUnfilteredWindow_EvictOverBudget_ShrinkPending verifies that when
// shrinkPending is armed with budget/2 < ResidentBytes <= budget and
// non-protected cohorts exist in admitOrder:
//   - without shrinkPending, ServeExactTest takes the under-budget fast exit,
//   - with shrinkPending armed while an open call is in flight (BeginCall),
//     eviction defers and shrinkPending stays armed (not prematurely cleared),
//   - once inFlight == 0, the next exact view boundary shrinks admitted cohorts
//     toward budget/2, increments BoundaryShrinks, and clears shrinkPending.
func TestUnfilteredWindow_EvictOverBudget_ShrinkPending(t *testing.T) {
	registerTestWindowExtractor(t)
	base := time.Date(2026, 12, 27, 8, 0, 0, 0, time.UTC)

	const (
		windowBudget = 16 << 20 // 16 MiB (> 8 MiB so shrink halves to 8 MiB)
		fillMocks    = 9000     // exceeds 16 MiB so bandHi < fillMocks
		extraMocks   = 40       // small cohort outside band keeping ResidentBytes <= budget
	)
	var mocks []*models.Mock
	for i := 0; i < fillMocks; i++ {
		meta := map[string]string{
			"wkey": fmt.Sprintf("fill-%02d", i/500),
		}
		m := makeTestWindowMock(fmt.Sprintf("uw-sh-%05d", i), testWindowKind, base.Add(time.Duration(i)*time.Millisecond), meta)
		m.TestModeInfo.Lifetime = models.LifetimeSession
		mocks = append(mocks, m)
	}
	for i := 0; i < extraMocks; i++ {
		idx := fillMocks + i
		meta := map[string]string{
			"wkey": "shrink-extra",
		}
		m := makeTestWindowMock(fmt.Sprintf("uw-sh-%05d", idx), testWindowKind, base.Add(time.Duration(idx)*time.Millisecond), meta)
		m.TestModeInfo.Lifetime = models.LifetimeSession
		mocks = append(mocks, m)
	}
	d := newTestWindowDisk(t, mocks)
	uw, err := NewUnfilteredWindow(d, windowBudget, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetUnfilteredWindow(uw)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, nil)
	mm.prepareOutside()
	mm.ServeExactTest("t-shrink-0", nil)

	// Admit the small off-band cohort so len(admitOrder) == extraMocks while
	// keeping ResidentBytes <= windowBudget (and > windowBudget/2).
	uw.mu.Lock()
	// Give headroom below windowBudget so admitting extraMocks stays <= windowBudget.
	for g := uw.bandHi - 1; g >= 0 && uw.residentBytes > windowBudget-(512<<10); g-- {
		ug := uint32(g)
		if rec, ok := uw.resident[ug]; ok && !rec.isPinned {
			delete(uw.resident, ug)
			delete(uw.residentByName, rec.name)
			uw.residentByKind[rec.kind]--
			uw.residentBytes -= rec.estBytes
			uw.bandHi = g
		}
	}
	uw.residentBytesAtom.Store(uw.residentBytes)
	uw.mu.Unlock()

	if err := integrations.EnsureWindowCohort(mm, testWindowKind, "shrink-extra"); err != nil {
		t.Fatalf("EnsureWindowCohort(shrink-extra): %v", err)
	}
	stBefore := uw.Stats()
	if stBefore.ResidentBytes <= windowBudget/2 || stBefore.ResidentBytes > windowBudget {
		t.Fatalf("setup ResidentBytes=%d not in (budget/2=%d, budget=%d]",
			stBefore.ResidentBytes, windowBudget/2, windowBudget)
	}

	// 1. Without shrinkPending, under-budget view boundary does NOT evict.
	mm.ServeExactTest("t-shrink-noop", nil)
	if uw.Stats().EvictCount != stBefore.EvictCount || uw.Stats().BoundaryShrinks != 0 {
		t.Fatalf("unexpected eviction when under budget without shrinkPending")
	}

	// 2. Arm shrinkPending and verify an open call defers shrink without losing the flag.
	uw.shrinkPending.Store(true)
	endOpen := uw.BeginCall()
	mm.ServeExactTest("t-shrink-deferred", nil)
	stDef := uw.Stats()
	if stDef.EvictCount != stBefore.EvictCount || stDef.BoundaryShrinks != 0 {
		t.Fatalf("shrink ran while open call was in flight: evicts=%d->%d shrinks=%d",
			stBefore.EvictCount, stDef.EvictCount, stDef.BoundaryShrinks)
	}
	if stDef.EvictionDeferred == 0 {
		t.Fatalf("expected EvictionDeferred > 0 when shrinkPending deferred by open call")
	}
	if !uw.shrinkPending.Load() {
		t.Fatalf("shrinkPending was cleared while eviction was deferred by open call")
	}
	endOpen()

	// 3. Now with inFlight == 0, the next view boundary must bypass the under-budget
	//    fast exit, evict the admitted extraMocks cohort, and clear shrinkPending.
	mm.ServeExactTest("t-shrink-apply", nil)
	stAfter := uw.Stats()
	if stAfter.BoundaryShrinks != 1 {
		t.Fatalf("BoundaryShrinks = %d, want 1", stAfter.BoundaryShrinks)
	}
	if stAfter.EvictCount < stBefore.EvictCount+extraMocks {
		t.Fatalf("expected all %d admitted mocks evicted during boundary shrink, got delta=%d",
			extraMocks, stAfter.EvictCount-stBefore.EvictCount)
	}
	if uw.shrinkPending.Load() {
		t.Fatalf("shrinkPending should be cleared after shrink applied")
	}
}
