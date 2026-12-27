package proxy

import (
	"fmt"
	"math/rand"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

// TestExactPerTestKeyed_ColdFirstInsertBetweenAndInsideTestsAt12000And30000
// verifies that a cold keyed per-test lookup on the first call between tests
// and the first call inside a test never keys unreached startup recordings,
// never triggers a full TreeDb keyIndex build, extends incrementally on
// AddExactWorker deltas, and stays well under 10 ms at 12,000 recordings.
func TestExactPerTestKeyed_ColdFirstInsertBetweenAndInsideTestsAt12000And30000(t *testing.T) {
	prevVerify := exactViewVerify.Swap(false)
	defer exactViewVerify.Store(prevVerify)

	for _, total := range []int{12000, 30000} {
		t.Run(fmt.Sprintf("n=%d", total), func(t *testing.T) {
			var keysCalls atomic.Int64
			ix := &integrations.MockIndex{Keys: func(mk *models.Mock) []string {
				keysCalls.Add(1)
				if mk == nil || mk.Spec.HTTPReq == nil {
					return nil
				}
				return []string{string(mk.Spec.HTTPReq.Method) + " " + mk.Spec.HTTPReq.URL}
			}}

			base := time.Unix(1_700_000_000, 0).UTC()
			startup := make([]*models.Mock, 0, total+5)
			workerNames := make([]string, 0, 300)
			poolNames := make([]string, 0, total+5)
			for i := 0; i < total; i++ {
				name := fmt.Sprintf("pool-%05d", i)
				ts := base.Add(time.Duration(i+1) * time.Millisecond)
				mk := httpCall(name, ts.Sub(time.Unix(0, 0)), fmt.Sprintf("/items/%d", i%500))
				mk.Spec.HTTPReq.Method = models.Method("POST")
				mk.Spec.ReqTimestampMock = ts
				mk.TestModeInfo.Lifetime = models.LifetimePerTest
				startup = append(startup, mk)
				poolNames = append(poolNames, name)
				if i < 300 {
					workerNames = append(workerNames, name)
				}
			}
			// Test window ends after all 12k/30k pool recordings (no teardown
			// mocks yet, matching between-tests 1..N-1).
			testEnd := base.Add(time.Duration(total+1000) * time.Millisecond)

			own1 := httpCall("own-1", testEnd.Sub(time.Unix(0, 0))-500*time.Millisecond, "/own/1")
			own1.Spec.HTTPReq.Method = models.Method("POST")
			own1.Spec.ReqTimestampMock = testEnd.Add(-500 * time.Millisecond)

			mm := stagedManager(t, []*models.Mock{own1}, startup)
			mm.testWindows.Store(models.NewWindowSchedule([]models.TestWindow{{TestCase: "T1", Start: testEnd.Add(-time.Second), End: testEnd}}))

			// Initial pool view and first test open so fired=true and
			// workerStore holds only the first 100 reached worker mocks.
			mm.ServeExactPool("k", poolNames)
			mm.ServeExactWorker(workerNames[:100])
			mm.ServeExactTest("T1", []*models.Mock{own1})

			buildsBefore := KeyIndexBuilds()
			keysCalls.Store(0)

			// 1. Cold first insert inside a test.
			startIn := time.Now()
			var gotIn []*models.Mock
			if err := mm.RangePerTestMocksWithKey(ix, "POST /items/7", func(mk *models.Mock) bool {
				gotIn = append(gotIn, mk)
				return true
			}); err != nil {
				t.Fatalf("inside test keyed lookup: %v", err)
			}
			durIn := time.Since(startIn)
			inCalls := keysCalls.Load()
			if len(gotIn) != 1 || gotIn[0].Name != "pool-00007" {
				t.Fatalf("inside test got=%v; want [pool-00007]", lazyMockNames(gotIn))
			}
			if inCalls > 105 {
				t.Fatalf("inside test keyed %d mocks (total=%d); must only key reached worker prefix", inCalls, total)
			}
			if total == 12000 && durIn > 10*time.Millisecond {
				t.Fatalf("n=12000 cold inside-test lookup took %v; bar is <=10ms", durIn)
			}

			// 2. Truly cold first insert between tests on a fresh MockManager
			// (no prior inside-test keyed lookup has warmed workerKeyIndex).
			mmGap := stagedManager(t, []*models.Mock{own1}, startup)
			mmGap.testWindows.Store(models.NewWindowSchedule([]models.TestWindow{{TestCase: "T1", Start: testEnd.Add(-time.Second), End: testEnd}}))
			mmGap.ServeExactPool("k", poolNames)
			mmGap.ServeExactWorker(workerNames[:100])
			mmGap.ServeExactTest("T1", []*models.Mock{own1})
			mmGap.ServeExactPool("k", poolNames)

			keysCalls.Store(0)
			startColdGap := time.Now()
			var gotColdGap []*models.Mock
			if err := mmGap.RangePerTestMocksWithKey(ix, "POST /items/7", func(mk *models.Mock) bool {
				gotColdGap = append(gotColdGap, mk)
				return true
			}); err != nil {
				t.Fatalf("cold between tests keyed lookup: %v", err)
			}
			durColdGap := time.Since(startColdGap)
			coldGapCalls := keysCalls.Load()
			if len(gotColdGap) != 1 || gotColdGap[0].Name != "pool-00007" {
				t.Fatalf("cold between tests got=%v; want [pool-00007]", lazyMockNames(gotColdGap))
			}
			if coldGapCalls > 105 {
				t.Fatalf("cold between tests keyed %d mocks (total=%d); must only key reached worker prefix", coldGapCalls, total)
			}
			if total == 12000 && durColdGap > 10*time.Millisecond {
				t.Fatalf("n=12000 cold between-tests lookup took %v; bar is <=10ms", durColdGap)
			}

			// 3. Warm between-tests lookup reuses workerKeyIndex with 0 keys.
			mm.ServeExactPool("k", poolNames)
			keysCalls.Store(0)
			startGap := time.Now()
			var gotGap []*models.Mock
			if err := mm.RangePerTestMocksWithKey(ix, "POST /items/7", func(mk *models.Mock) bool {
				gotGap = append(gotGap, mk)
				return true
			}); err != nil {
				t.Fatalf("between tests keyed lookup: %v", err)
			}
			durGap := time.Since(startGap)
			gapCalls := keysCalls.Load()
			if len(gotGap) != 1 || gotGap[0].Name != "pool-00007" {
				t.Fatalf("between tests got=%v; want [pool-00007]", lazyMockNames(gotGap))
			}
			if gapCalls > 5 {
				t.Fatalf("between tests keyed %d mocks (total=%d); must reuse already-keyed worker prefix with 0 unreached keys", gapCalls, total)
			}
			if total == 12000 && durGap > 10*time.Millisecond {
				t.Fatalf("n=12000 warm between-tests lookup took %v; bar is <=10ms", durGap)
			}

			// 4. Cold between-tests lookup with teardown mocks present:
			// teardown mocks must be returned before worker mocks with the same
			// key, without triggering a full TreeDb keyIndex build.
			tdMocks := make([]*models.Mock, 0, total+3)
			tdMocks = append(tdMocks, startup...)
			tdPoolNames := make([]string, 0, total+3)
			tdPoolNames = append(tdPoolNames, poolNames...)
			for i := 0; i < 3; i++ {
				name := fmt.Sprintf("td-%02d", i)
				ts := testEnd.Add(time.Duration(i+1) * time.Millisecond)
				mk := httpCall(name, ts.Sub(time.Unix(0, 0)), "/items/7")
				mk.Spec.HTTPReq.Method = models.Method("POST")
				mk.Spec.ReqTimestampMock = ts
				mk.TestModeInfo.Lifetime = models.LifetimePerTest
				tdMocks = append(tdMocks, mk)
				tdPoolNames = append(tdPoolNames, name)
			}
			mmTD := stagedManager(t, []*models.Mock{own1}, tdMocks)
			mmTD.testWindows.Store(models.NewWindowSchedule([]models.TestWindow{{TestCase: "T1", Start: testEnd.Add(-time.Second), End: testEnd}}))
			mmTD.ServeExactPool("k", tdPoolNames)
			mmTD.ServeExactWorker(workerNames[:100])
			mmTD.ServeExactTest("T1", []*models.Mock{own1})
			mmTD.ServeExactPool("k", tdPoolNames)

			keysCalls.Store(0)
			var gotTD []*models.Mock
			if err := mmTD.RangePerTestMocksWithKey(ix, "POST /items/7", func(mk *models.Mock) bool {
				gotTD = append(gotTD, mk)
				return true
			}); err != nil {
				t.Fatalf("teardown between tests keyed lookup: %v", err)
			}
			tdCalls := keysCalls.Load()
			wantTD := []string{"td-00", "td-01", "td-02", "pool-00007"}
			if !slices.Equal(lazyMockNames(gotTD), wantTD) {
				t.Fatalf("teardown+worker order got=%v; want %v", lazyMockNames(gotTD), wantTD)
			}
			if tdCalls > 110 {
				t.Fatalf("teardown between tests keyed %d mocks (total=%d); must only key teardown + reached workers", tdCalls, total)
			}

			// 5. Grow worker list incrementally (+100 via AddExactWorker):
			// only the 100 newly reached mocks should be keyed.
			mm.AddExactWorker(workerNames[100:200], nil, nil)
			mm.ServeExactTest("T2", nil)
			keysCalls.Store(0)
			var gotDelta []*models.Mock
			if err := mm.RangePerTestMocksWithKey(ix, "POST /items/150", func(mk *models.Mock) bool {
				gotDelta = append(gotDelta, mk)
				return true
			}); err != nil {
				t.Fatalf("delta worker keyed lookup: %v", err)
			}
			deltaCalls := keysCalls.Load()
			if len(gotDelta) != 1 || gotDelta[0].Name != "pool-00150" {
				t.Fatalf("delta got=%v; want [pool-00150]", lazyMockNames(gotDelta))
			}
			if deltaCalls != 100 {
				t.Fatalf("delta keyed %d mocks; want exactly 100 newly reached mocks", deltaCalls)
			}

			// 6. Unreached future-pause mocks after testEnd (not in v.pool and
			// not yet reached in v.workerSrc) must NOT be keyed on earlier
			// pauses, and in-place swapValue on m.startup must key at most 2
			// calls (old+next of the 1 swapped mock), never rebuilding workerN.
			futureMocks := make([]*models.Mock, 0, total+1200)
			futureMocks = append(futureMocks, startup...)
			for i := 0; i < 1200; i++ {
				name := fmt.Sprintf("pause10-%04d", i)
				ts := testEnd.Add(time.Duration(i+1) * time.Millisecond)
				mk := httpCall(name, ts.Sub(time.Unix(0, 0)), fmt.Sprintf("/items/%d", i%500))
				mk.Spec.HTTPReq.Method = models.Method("POST")
				mk.Spec.ReqTimestampMock = ts
				mk.TestModeInfo.Lifetime = models.LifetimePerTest
				futureMocks = append(futureMocks, mk)
			}
			mmFut := stagedManager(t, []*models.Mock{own1}, futureMocks)
			mmFut.testWindows.Store(models.NewWindowSchedule([]models.TestWindow{{TestCase: "T1", Start: testEnd.Add(-time.Second), End: testEnd}}))
			mmFut.ServeExactPool("k", nil)
			mmFut.ServeExactWorker(workerNames[:100])
			mmFut.ServeExactTest("T1", []*models.Mock{own1})
			mmFut.ServeExactPool("k", nil)

			keysCalls.Store(0)
			var gotFut []*models.Mock
			if err := mmFut.RangePerTestMocksWithKey(ix, "POST /items/7", func(mk *models.Mock) bool {
				gotFut = append(gotFut, mk)
				return true
			}); err != nil {
				t.Fatalf("future-pause between tests lookup: %v", err)
			}
			futCalls := keysCalls.Load()
			if len(gotFut) != 1 || gotFut[0].Name != "pool-00007" {
				t.Fatalf("future-pause got=%v; want [pool-00007]", lazyMockNames(gotFut))
			}
			if futCalls > 105 {
				t.Fatalf("future-pause keyed %d mocks; must not key 1200 unreached pause-10 mocks", futCalls)
			}

			// In-place swapValue on a reached worker mock must update only that
			// mock in O(1), never re-keying all 100 reached workers.
			stTree := mmFut.startupTree()
			stTree.mu.RLock()
			curEntry := stTree.byName["pool-00007"]
			stTree.mu.RUnlock()
			if curEntry.mk == nil {
				t.Fatalf("missing pool-00007 in startup tree")
			}
			swapped := curEntry.mk.ShallowCopy()
			if !stTree.swapValue(curEntry.key.(models.TestModeInfo), curEntry.mk, swapped) {
				t.Fatalf("swapValue(pool-00007) returned false")
			}
			keysCalls.Store(0)
			var gotSwapped []*models.Mock
			if err := mmFut.RangePerTestMocksWithKey(ix, "POST /items/7", func(mk *models.Mock) bool {
				gotSwapped = append(gotSwapped, mk)
				return true
			}); err != nil {
				t.Fatalf("after swapValue lookup: %v", err)
			}
			swapCalls := keysCalls.Load()
			if len(gotSwapped) != 1 || gotSwapped[0] != swapped {
				t.Fatalf("after swapValue expected updated mock pointer; got %v", lazyMockNames(gotSwapped))
			}
			if swapCalls > 4 {
				t.Fatalf("swapValue keyed %d mocks; must only re-key the single swapped mock", swapCalls)
			}

			if buildsAfter := KeyIndexBuilds(); buildsAfter != buildsBefore {
				t.Fatalf("full TreeDb keyIndexBuilds increased from %d to %d; must stay 0", buildsBefore, buildsAfter)
			}
			t.Logf("n=%d cold_inside=%v (keysCalls=%d) cold_between=%v (keysCalls=%d) warm_between=%v (keysCalls=%d) td_keysCalls=%d delta100_keysCalls=%d fut_keysCalls=%d swap_keysCalls=%d",
				total, durIn, inCalls, durColdGap, coldGapCalls, durGap, gapCalls, tdCalls, deltaCalls, futCalls, swapCalls)
		})
	}
}

// TestExactPerTestKeyed_RandomizedParityWithDeletesRestageAndTeardown checks
// that the lazy/incremental keyed per-test path matches the unkeyed oracle
// (tierReadsWalk=true) across random sequences of inside-test and
// between-tests views, AddExactWorker growth, deletions, inserts, and
// teardown recordings.
func TestExactPerTestKeyed_RandomizedParityWithDeletesRestageAndTeardown(t *testing.T) {
	ix := &integrations.MockIndex{Keys: func(mk *models.Mock) []string {
		if mk == nil || mk.Spec.HTTPReq == nil {
			return nil
		}
		return []string{
			string(mk.Spec.HTTPReq.Method) + " " + mk.Spec.HTTPReq.URL,
			"any:" + string(mk.Spec.HTTPReq.Method),
		}
	}}

	rng := rand.New(rand.NewSource(42))
	base := time.Unix(1_700_000_000, 0).UTC()
	const nStartup = 80
	const nFiltered = 20
	startup := make([]*models.Mock, 0, nStartup)
	filtered := make([]*models.Mock, 0, nFiltered)
	workerOrder := make([]string, 0, nStartup)

	testEnd := base.Add(60 * time.Millisecond)
	for i := 0; i < nStartup; i++ {
		name := fmt.Sprintf("st-%03d", i)
		ts := base.Add(time.Duration(i+1) * time.Millisecond)
		mk := httpCall(name, ts.Sub(time.Unix(0, 0)), fmt.Sprintf("/r/%d", i%12))
		if i%2 == 0 {
			mk.Spec.HTTPReq.Method = models.Method("POST")
		}
		mk.Spec.ReqTimestampMock = ts
		mk.TestModeInfo.Lifetime = models.LifetimePerTest
		startup = append(startup, mk)
		if i < 50 {
			workerOrder = append(workerOrder, name)
		}
	}
	for i := 0; i < nFiltered; i++ {
		name := fmt.Sprintf("fl-%03d", i)
		ts := base.Add(time.Duration(i+1) * time.Millisecond)
		mk := httpCall(name, ts.Sub(time.Unix(0, 0)), fmt.Sprintf("/r/%d", i%12))
		mk.Spec.ReqTimestampMock = ts
		filtered = append(filtered, mk)
	}

	mm := stagedManager(t, filtered, startup)
	mm.testWindows.Store(models.NewWindowSchedule([]models.TestWindow{{TestCase: "T0", Start: base, End: testEnd}}))
	mm.ServeExactPool("k", nil)

	reached := 0
	keys := []string{"GET /r/0", "POST /r/2", "GET /r/5", "POST /r/10", "any:POST", "GET /missing"}

	for step := 0; step < 200; step++ {
		switch rng.Intn(7) {
		case 0:
			// Grow worker list incrementally.
			if reached < len(workerOrder) {
				next := min(reached+1+rng.Intn(5), len(workerOrder))
				if reached == 0 {
					mm.ServeExactWorker(workerOrder[:next])
				} else {
					mm.AddExactWorker(workerOrder[reached:next], nil, nil)
				}
				reached = next
			}
		case 1:
			// Open a test with a subset of filtered mocks.
			lo := rng.Intn(nFiltered - 4)
			mm.ServeExactTest(fmt.Sprintf("T%d", step), filtered[lo:lo+3])
		case 2:
			// Switch to between-tests pool view.
			mm.ServeExactPool("k", nil)
		case 3:
			// Delete one mock from startup to exercise hasDeletes / delGen.
			idx := rng.Intn(nStartup)
			mm.DeleteFilteredMock(*startup[idx])
		case 4:
			// Insert a fresh mock into startup to bump TreeDb.gen.
			name := fmt.Sprintf("ins-%03d", step)
			ts := testEnd.Add(time.Duration(step+1) * time.Millisecond)
			mk := httpCall(name, ts.Sub(time.Unix(0, 0)), fmt.Sprintf("/r/%d", step%12))
			mk.Spec.ReqTimestampMock = ts
			mk.TestModeInfo.Lifetime = models.LifetimePerTest
			mm.treesMu.Lock()
			mm.startup.insert(mk.TestModeInfo, mk)
			mm.treesMu.Unlock()
			workerOrder = append(workerOrder, name)
		case 5:
			// Reset worker scope occasionally.
			if rng.Intn(4) == 0 {
				mm.ServeExactWorker(nil)
				reached = 0
			}
		case 6:
			// In-place swapValue on a startup mock (simulating a between-tests
			// write marking a mock used or updating response metadata).
			idx := rng.Intn(nStartup)
			stTree := mm.startupTree()
			stTree.mu.RLock()
			curEntry := stTree.byName[startup[idx].Name]
			stTree.mu.RUnlock()
			if curEntry.mk != nil {
				if info, ok := curEntry.key.(models.TestModeInfo); ok {
					next := curEntry.mk.ShallowCopy()
					if rng.Intn(3) == 0 {
						// Occasionally mutate URL so swapValue exercises key move.
						reqCopy := *next.Spec.HTTPReq
						reqCopy.URL = fmt.Sprintf("/r/%d", rng.Intn(12))
						next.Spec.HTTPReq = &reqCopy
					}
					stTree.swapValue(info, curEntry.mk, next)
				}
			}
		}

		for _, k := range keys {
			var gotFast []*models.Mock
			if err := mm.RangePerTestMocksWithKey(ix, k, func(mk *models.Mock) bool {
				gotFast = append(gotFast, mk)
				return true
			}); err != nil {
				t.Fatalf("step %d key %q fast: %v", step, k, err)
			}

			tierReadsWalk.Store(true)
			var gotOracle []*models.Mock
			err := mm.RangePerTestMocksWithKey(ix, k, func(mk *models.Mock) bool {
				gotOracle = append(gotOracle, mk)
				return true
			})
			tierReadsWalk.Store(false)
			if err != nil {
				t.Fatalf("step %d key %q oracle: %v", step, k, err)
			}

			if !slices.Equal(lazyMockNames(gotFast), lazyMockNames(gotOracle)) {
				t.Fatalf("step %d key %q mismatch:\n fast:   %v\n oracle: %v",
					step, k, lazyMockNames(gotFast), lazyMockNames(gotOracle))
			}
		}
	}
}

// TestExactPerTestKeyed_ConcurrentGrowthAndOverlappingViews stresses concurrent
// RangePerTestMocksWithKey readers on overlapping views while AddExactWorker
// grows the worker store and verifies two overlapping views do not thrash each
// other's TreeDb.sharedShown cache.
func TestExactPerTestKeyed_ConcurrentGrowthAndOverlappingViews(t *testing.T) {
	ix := &integrations.MockIndex{Keys: func(mk *models.Mock) []string {
		if mk == nil || mk.Spec.HTTPReq == nil {
			return nil
		}
		return []string{mk.Spec.HTTPReq.URL}
	}}

	const total = 400
	base := time.Unix(1_700_000_000, 0).UTC()
	startup := make([]*models.Mock, 0, total)
	names := make([]string, 0, total)
	for i := 0; i < total; i++ {
		name := fmt.Sprintf("cw-%04d", i)
		ts := base.Add(time.Duration(i+1) * time.Millisecond)
		mk := httpCall(name, ts.Sub(time.Unix(0, 0)), fmt.Sprintf("/k/%d", i%20))
		mk.Spec.ReqTimestampMock = ts
		mk.TestModeInfo.Lifetime = models.LifetimePerTest
		startup = append(startup, mk)
		names = append(names, name)
	}
	mm := stagedManager(t, nil, startup)
	mm.ServeExactPool("k", nil)
	mm.ServeExactWorker(names[:100])
	mm.ServeExactTest("T1", nil)
	v1 := mm.exactView()

	mm.AddExactWorker(names[100:200], nil, nil)
	mm.ServeExactTest("T2", nil)
	v2 := mm.exactView()

	// Verify two overlapping views do not evict each other's sharedShown entry.
	_ = v1.shownOf(mm.startupTree(), "")
	_ = v2.shownOf(mm.startupTree(), "")
	buildsBefore := ShownBuilds()
	for i := 0; i < 20; i++ {
		_ = v1.shownOf(mm.startupTree(), "")
		_ = v2.shownOf(mm.startupTree(), "")
	}
	if buildsAfter := ShownBuilds(); buildsAfter != buildsBefore {
		t.Fatalf("two overlapping views thrashed sharedShown: buildsBefore=%d buildsAfter=%d", buildsBefore, buildsAfter)
	}

	var wg sync.WaitGroup
	stop := make(chan struct{})
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					key := fmt.Sprintf("/k/%d", id%20)
					_ = mm.rangePerTestMocksWithKeyIn(v1, ix, key, func(*models.Mock) bool { return true })
					_ = mm.rangePerTestMocksWithKeyIn(v2, ix, key, func(*models.Mock) bool { return true })
					_ = mm.RangePerTestMocksWithKey(ix, key, func(*models.Mock) bool { return true })
				}
			}
		}(g)
	}

	for step := 200; step < total; step += 25 {
		mm.AddExactWorker(names[step:step+25], nil, nil)
		if step%50 == 0 {
			mm.ServeExactPool("k", nil)
		} else {
			mm.ServeExactTest(fmt.Sprintf("T-%d", step), nil)
		}
	}
	close(stop)
	wg.Wait()
}

func lazyMockNames(ms []*models.Mock) []string {
	out := make([]string, len(ms))
	for i, m := range ms {
		if m != nil {
			out[i] = m.Name
		}
	}
	return out
}

// TestSyncWorkerKeyIndex_ConcurrentGrowthDoesNotDropSwap reproduces the
// interleaving where two readers snapshot wki before worker growth, reader B
// commits the pre-swap entry for a newly reached recording, the recording is
// swapped in place, and reader A must NOT advance wki.swapSeq past the swap
// while skipping its own fresher copy (nor hide the recording when deletes
// exist on the tree).
func TestSyncWorkerKeyIndex_ConcurrentGrowthDoesNotDropSwap(t *testing.T) {
	prevVerify := exactViewVerify.Swap(false)
	defer exactViewVerify.Store(prevVerify)

	ix := &integrations.MockIndex{Keys: func(mk *models.Mock) []string {
		if mk == nil || mk.Spec.HTTPReq == nil {
			return nil
		}
		return []string{mk.Spec.HTTPReq.URL}
	}}

	base := time.Unix(1_700_000_000, 0).UTC()
	mkAt := func(name string, ms int, url, body string) *models.Mock {
		ts := base.Add(time.Duration(ms) * time.Millisecond)
		m := httpCall(name, ts.Sub(time.Unix(0, 0)), url)
		m.Spec.ReqTimestampMock = ts
		m.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: body}
		m.TestModeInfo.Lifetime = models.LifetimeSession
		return m
	}

	m0 := mkAt("w-0", 1, "/shared", "v0")
	m1 := mkAt("w-1", 2, "/shared", "v1")
	m2Old := mkAt("w-2", 3, "/shared", "v2-old")
	mDel := mkAt("w-del", 4, "/del", "del")

	mm := stagedManager(t, nil, []*models.Mock{m0, m1, m2Old, mDel})
	mm.ServeExactPool("k", nil)
	mm.ServeExactWorker([]string{"w-0"})
	mm.ServeExactTest("T1", nil)

	// Mark hasDeletes on the tree (real delete of an unrelated mock) so stale
	// pointers would also be hidden by liveLocked.
	if !mm.startupTree().delete(mDel.TestModeInfo) {
		t.Fatal("failed to delete mDel")
	}

	// Prime wki at indexedLen=1 (only w-0).
	var got []*models.Mock
	if err := mm.RangePerTestMocksWithKey(ix, "/shared", func(mk *models.Mock) bool {
		got = append(got, mk)
		return true
	}); err != nil {
		t.Fatalf("prime lookup: %v", err)
	}
	if len(got) != 1 || got[0] != m0 {
		t.Fatalf("prime got=%v, want [w-0]", lazyMockNames(got))
	}

	// Grow worker scope to include w-1 and w-2 (workerN=3) and open T2 so the
	// active view reaches all 3 worker mocks.
	mm.AddExactWorker([]string{"w-1", "w-2"}, nil, nil)
	mm.ServeExactTest("T2", nil)
	v := mm.exactView()
	db := mm.startupTree()
	ws := v.workerSrc.store
	wki := ws.keyIndexFor(db, ix)

	// Both reader A and reader B snapshot wki at indexedLen=1, swapSeq=0.
	wki.mu.RLock()
	snapReady, snapStructGen, snapSwapSeq, snapLen := wki.ready, wki.structGen, wki.swapSeq, wki.indexedLen
	wki.mu.RUnlock()
	if !snapReady || snapLen != 1 {
		t.Fatalf("unexpected initial wki snapshot: ready=%v len=%d", snapReady, snapLen)
	}

	// Reader B syncs from snapshot before the swap, committing m2Old and
	// advancing wki.indexedLen to 3 (swapSeq stays snapSwapSeq).
	v.syncWorkerKeyIndex(db, ws, wki, ix, 3, snapReady, snapStructGen, snapSwapSeq, snapLen)

	// Now swap m2Old -> m2New in place (as Mongo session mock update does).
	m2New := mkAt("w-2", 3, "/shared", "v2-new")
	m2New.TestModeInfo = m2Old.TestModeInfo
	if !db.swapValue(m2Old.TestModeInfo, m2Old, m2New) {
		t.Fatal("swapValue(m2Old -> m2New) failed")
	}

	// Reader A now runs syncWorkerKeyIndex with its stale snapshot (snapLen=1,
	// snapSwapSeq=0). Because idx(w-2)=2 >= snapLen(1), Reader A drops the swap
	// from swaps; when it locks wki.mu it sees wki.indexedLen=3 != snapLen=1
	// and MUST NOT mark wki.swapSeq as applied while skipping m2New.
	v.syncWorkerKeyIndex(db, ws, wki, ix, 3, snapReady, snapStructGen, snapSwapSeq, snapLen)

	got = nil
	if err := mm.RangePerTestMocksWithKey(ix, "/shared", func(mk *models.Mock) bool {
		got = append(got, mk)
		return true
	}); err != nil {
		t.Fatalf("post-race lookup: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("post-race len=%d (%v), want 3 including swapped w-2 (v2-new)", len(got), lazyMockNames(got))
	}
	if got[2] != m2New || got[2].Spec.HTTPResp.Body != "v2-new" {
		t.Fatalf("post-race got[2] = %p (%q), want m2New %p (\"v2-new\"): swap was dropped", got[2], got[2].Spec.HTTPResp.Body, m2New)
	}
}

// TestSyncWorkerKeyIndex_KeyChangingSwapAndGrowthSameSyncKeepsTreeOrder
// reproduces the ordering bug where a swap moves an earlier recording onto a
// looser key in the same sync that also appends newer recordings to that same
// key; the resulting keyed list must remain strictly in tree order.
func TestSyncWorkerKeyIndex_KeyChangingSwapAndGrowthSameSyncKeepsTreeOrder(t *testing.T) {
	prevVerify := exactViewVerify.Swap(false)
	defer exactViewVerify.Store(prevVerify)

	ix := &integrations.MockIndex{Keys: func(mk *models.Mock) []string {
		if mk == nil || mk.Spec.HTTPReq == nil {
			return nil
		}
		return []string{mk.Spec.HTTPReq.URL}
	}}

	base := time.Unix(1_700_000_000, 0).UTC()
	mkAt := func(name string, ms int, url string) *models.Mock {
		ts := base.Add(time.Duration(ms) * time.Millisecond)
		m := httpCall(name, ts.Sub(time.Unix(0, 0)), url)
		m.Spec.ReqTimestampMock = ts
		m.TestModeInfo.Lifetime = models.LifetimeSession
		return m
	}

	// m0 has the earliest timestamp (t=1ms) and initially lives under /strict.
	// m1 (t=2ms) and m2 (t=3ms) live under /loose. m3 (t=4ms) also lives under
	// /loose and will be reached by growth in the same sync as m0's key swap.
	m0Old := mkAt("w-0", 1, "/strict")
	m1 := mkAt("w-1", 2, "/loose")
	m2 := mkAt("w-2", 3, "/loose")
	m3 := mkAt("w-3", 4, "/loose")

	mm := stagedManager(t, nil, []*models.Mock{m0Old, m1, m2, m3})
	mm.ServeExactPool("k", nil)
	mm.ServeExactWorker([]string{"w-0", "w-1", "w-2"})
	mm.ServeExactTest("T1", nil)

	// Prime wki at indexedLen=3: /loose has [w-1, w-2], /strict has [w-0].
	var got []*models.Mock
	if err := mm.RangePerTestMocksWithKey(ix, "/loose", func(mk *models.Mock) bool {
		got = append(got, mk)
		return true
	}); err != nil {
		t.Fatalf("prime lookup: %v", err)
	}
	if !slices.Equal(lazyMockNames(got), []string{"w-1", "w-2"}) {
		t.Fatalf("prime /loose got=%v, want [w-1 w-2]", lazyMockNames(got))
	}

	// Before the next keyed read: (1) swap m0 from /strict -> /loose (learning
	// looser key while keeping earliest tree key t=1ms), AND (2) grow worker
	// scope to include m3 (t=4ms, /loose) in the same sync.
	m0New := mkAt("w-0", 1, "/loose")
	m0New.TestModeInfo = m0Old.TestModeInfo
	if !mm.startupTree().swapValue(m0Old.TestModeInfo, m0Old, m0New) {
		t.Fatal("swapValue(m0Old -> m0New) failed")
	}
	mm.AddExactWorker([]string{"w-3"}, nil, nil)
	mm.ServeExactTest("T2", nil)

	got = nil
	if err := mm.RangePerTestMocksWithKey(ix, "/loose", func(mk *models.Mock) bool {
		got = append(got, mk)
		return true
	}); err != nil {
		t.Fatalf("post-swap+growth lookup: %v", err)
	}
	want := []string{"w-0", "w-1", "w-2", "w-3"}
	if !slices.Equal(lazyMockNames(got), want) {
		t.Fatalf("post-swap+growth /loose order = %v, want %v (tree order)", lazyMockNames(got), want)
	}
}
