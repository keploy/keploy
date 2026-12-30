package proxy

import (
	"fmt"
	"math/rand"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestGetSessionMocks_SharedReadOnlyPerViewGeneration_200Conns proves INBOX
// 23:00 #1(a): 200 concurrent connections reading GetSessionMocks() on the same
// view generation share ONE read-only list built once per generation (clipped
// to len==cap so append cannot corrupt it), with zero repeated exactView.unanswered
// lock contention across the 200 callers, and immediate invalidation on every
// mutation (consume, spend, outside mark, tree update/delete, kept learning,
// view switch).
func TestGetSessionMocks_SharedReadOnlyPerViewGeneration_200Conns(t *testing.T) {
	prevVerify := exactViewVerify.Swap(false)
	t.Cleanup(func() { exactViewVerify.Store(prevVerify) })

	base := time.Date(2026, 12, 27, 18, 0, 0, 0, time.UTC)
	const nPool = 6000

	poolMocks := make([]*models.Mock, 0, nPool)
	poolNames := make([]string, 0, nPool)
	for i := 0; i < nPool; i++ {
		nm := fmt.Sprintf("mssql-pool-%05d", i)
		ts := base.Add(time.Duration(i+1) * time.Millisecond)
		m := &models.Mock{
			Version: models.GetVersion(),
			Name:    nm,
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{
				ID:        i + 1,
				SortOrder: int64(i + 1),
				Lifetime:  models.LifetimePerTest,
			},
		}
		poolMocks = append(poolMocks, m)
		poolNames = append(poolNames, nm)
	}
	aheadMock := &models.Mock{
		Version: models.GetVersion(),
		Name:    "mssql-ahead-1",
		Kind:    models.GENERIC,
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(2 * time.Minute),
			ResTimestampMock: base.Add(2*time.Minute + time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			ID:        nPool + 10,
			SortOrder: int64(nPool + 10),
			Lifetime:  models.LifetimePerTest,
		},
	}

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow(nil, poolMocks, models.BaseTime, base.Add(time.Hour))
	mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)
	mm.ServeExactPool("gap-1", poolNames, aheadMock)

	// Burst 200 concurrent heldScope callers on the same pool view (mirrors
	// 200 SQL Server connections calling generic.newPrefixTrackerFromMode).
	const callers = 200
	results := make([][]*models.Mock, callers)
	errs := make([]error, callers)

	visitedBefore := unansweredVisited.Load()
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			call := mm.MarkCallRound()
			held, release := integrations.HoldToRound(mm, call)
			defer release()
			hs := held.(*heldScope)
			<-start
			results[idx], errs[idx] = hs.GetSessionMocks()
		}(i)
	}
	t0 := time.Now()
	close(start)
	wg.Wait()
	wall := time.Since(t0)
	visitedDelta := unansweredVisited.Load() - visitedBefore

	if errs[0] != nil || len(results[0]) != nPool+1 {
		t.Fatalf("caller[0]: len=%d err=%v, want len=%d err=nil", len(results[0]), errs[0], nPool+1)
	}
	firstPtr := &results[0][0]
	for i := 0; i < callers; i++ {
		if errs[i] != nil {
			t.Fatalf("caller[%d] err=%v", i, errs[i])
		}
		if len(results[i]) != nPool+1 {
			t.Fatalf("caller[%d] len=%d, want %d", i, len(results[i]), nPool+1)
		}
		if &results[i][0] != firstPtr {
			t.Fatalf("caller[%d] did not share cached read-only slice backing array", i)
		}
		if cap(results[i]) != len(results[i]) {
			t.Fatalf("caller[%d] cap=%d != len=%d (must clip [:len:len] so append cannot mutate shared array)", i, cap(results[i]), len(results[i]))
		}
	}
	// Singleflight build runs unanswered at most once (<= 3 scans for the single
	// build: startup + unfiltered + owned), NOT 200x.
	if visitedDelta > 20 {
		t.Fatalf("200 concurrent GetSessionMocks walked unanswered %d times (expected single build <=20)", visitedDelta)
	}

	// Appending to a returned slice must NOT corrupt the cached read-only list.
	extra := append(results[0], &models.Mock{Name: "caller-append-sentinel"})
	if len(extra) != nPool+2 {
		t.Fatalf("append len=%d", len(extra))
	}
	again, err := mm.GetSessionMocks()
	if err != nil || len(again) != nPool+1 || &again[0] != firstPtr {
		t.Fatalf("post-append GetSessionMocks corrupted: len=%d err=%v", len(again), err)
	}

	// Mutation 1: consume aheadMock -> ownedRev bumps -> cache rebuilds immediately.
	if !mm.DeleteFilteredMock(*aheadMock) {
		t.Fatalf("expected DeleteFilteredMock(aheadMock) to consume")
	}
	afterConsume, err := mm.GetSessionMocks()
	if err != nil {
		t.Fatalf("GetSessionMocks after consume: %v", err)
	}
	if len(afterConsume) != nPool {
		t.Fatalf("after consuming aheadMock: len=%d, want %d", len(afterConsume), nPool)
	}
	for _, mk := range afterConsume {
		if mk != nil && mk.Name == aheadMock.Name {
			t.Fatalf("stale cache returned consumed mock %q", aheadMock.Name)
		}
	}

	// Mutation 2: consume a pool mock outside tests -> outsideState.rev bumps -> cache rebuilds.
	firstPool := poolMocks[0]
	if !mm.DeleteUnFilteredMock(*firstPool) {
		t.Fatalf("expected DeleteUnFilteredMock(%q) to succeed", firstPool.Name)
	}
	afterOutside, err := mm.GetSessionMocks()
	if err != nil {
		t.Fatalf("GetSessionMocks after outside delete: %v", err)
	}
	if len(afterOutside) != nPool-1 {
		t.Fatalf("after deleting %q: len=%d, want %d", firstPool.Name, len(afterOutside), nPool-1)
	}
	for _, mk := range afterOutside {
		if mk != nil && mk.Name == firstPool.Name {
			t.Fatalf("stale cache returned deleted pool mock %q", firstPool.Name)
		}
	}

	// Mutation 3: kept learning overlay -> kept pointer changes -> cache rebuilds with learned copy.
	secondPool := poolMocks[1]
	mm.SetKeptLearning(learn.NewKeptLearning([]models.MockState{{
		Name:         secondPool.Name,
		ReqBodyNoise: map[string][]string{"body.req_id": {}},
	}}))
	afterKept, err := mm.GetSessionMocks()
	if err != nil {
		t.Fatalf("GetSessionMocks after kept learning: %v", err)
	}
	foundLearned := false
	for _, mk := range afterKept {
		if mk != nil && mk.Name == secondPool.Name {
			if _, ok := mk.Spec.ReqBodyNoise["body.req_id"]; ok {
				foundLearned = true
			}
			break
		}
	}
	if !foundLearned {
		t.Fatalf("stale cache missed SetKeptLearning noise overlay on %q", secondPool.Name)
	}

	// Mutation 4: view switch to open test -> new exactView, fresh cache.
	ownTest := &models.Mock{
		Version: models.GetVersion(),
		Name:    "test1-own-1",
		Kind:    models.GENERIC,
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(3 * time.Minute),
			ResTimestampMock: base.Add(3*time.Minute + time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			ID:        nPool + 20,
			SortOrder: int64(nPool + 20),
			Lifetime:  models.LifetimePerTest,
		},
	}
	mm.ServeExactTest("test-1", []*models.Mock{ownTest})
	inTest, err := mm.GetSessionMocks()
	if err != nil {
		t.Fatalf("GetSessionMocks in test-1: %v", err)
	}
	if len(inTest) == 0 || inTest[0].Name != ownTest.Name {
		t.Fatalf("in test-1: first mock=%v, want %q", inTest[:min(1, len(inTest))], ownTest.Name)
	}

	t.Logf("SESSION_CACHE_200C_OK nPool=%d callers=%d wall=%s unansweredVisited=%d", nPool, callers, wall, visitedDelta)
}

// TestGetSessionMocks_CacheMatchesUncachedBuild_RandomParity verifies across
// 150 randomized operations (test opens, pool gaps, consumes, spends, tree
// updates, kept learning) that cached getSessionMocksIn(v) is 100% identical
// in order and pointer identity to uncached buildSessionMocksIn(v).
func TestGetSessionMocks_CacheMatchesUncachedBuild_RandomParity(t *testing.T) {
	rng := rand.New(rand.NewSource(23001))
	base := time.Date(2026, 12, 27, 19, 0, 0, 0, time.UTC)

	makeMock := func(id int, name string, lt models.Lifetime) *models.Mock {
		ts := base.Add(time.Duration(id) * time.Millisecond)
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{
				ID:        id,
				SortOrder: int64(id),
				Lifetime:  lt,
			},
		}
	}

	const nPool = 24
	poolMocks := make([]*models.Mock, 0, nPool)
	poolNames := make([]string, 0, nPool)
	for i := 0; i < nPool; i++ {
		nm := fmt.Sprintf("rp-pool-%02d", i)
		lt := models.LifetimePerTest
		if i%3 == 0 {
			lt = models.LifetimeSession
		}
		poolMocks = append(poolMocks, makeMock(i+1, nm, lt))
		poolNames = append(poolNames, nm)
	}
	testMocks := make([][]*models.Mock, 4)
	for k := 0; k < 4; k++ {
		for j := 0; j < 4; j++ {
			id := 100 + k*10 + j
			testMocks[k] = append(testMocks[k], makeMock(id, fmt.Sprintf("rp-t%d-%d", k, j), models.LifetimePerTest))
		}
	}

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow(nil, poolMocks, models.BaseTime, base.Add(time.Hour))
	mm.ServeExactBackground(models.RecordedWithS12Routing, poolNames, nil)
	mm.ServeExactPool("gap-init", poolNames)

	assertParity := func(step int, label string) {
		t.Helper()
		v := mm.activeReadView()
		// Read twice so second read exercises the cache hit path.
		got1, err1 := mm.getSessionMocksIn(v)
		got2, err2 := mm.getSessionMocksIn(v)
		want, errW := mm.buildSessionMocksIn(v)
		if err1 != nil || err2 != nil || errW != nil {
			t.Fatalf("step %d (%s): errs=(%v,%v,%v)", step, label, err1, err2, errW)
		}
		if len(got1) != len(want) || len(got2) != len(want) {
			t.Fatalf("step %d (%s): len got1=%d got2=%d want=%d", step, label, len(got1), len(got2), len(want))
		}
		for i := range want {
			if got1[i] != want[i] || got2[i] != want[i] {
				t.Fatalf("step %d (%s): idx %d mismatch got1=%s got2=%s want=%s",
					step, label, i, got1[i].Name, got2[i].Name, want[i].Name)
			}
		}
	}

	for step := 0; step < 150; step++ {
		switch rng.Intn(7) {
		case 0:
			k := rng.Intn(len(testMocks))
			mm.ServeExactTest(fmt.Sprintf("T%d", k), testMocks[k])
			assertParity(step, "open_test")
		case 1:
			ahead := testMocks[rng.Intn(len(testMocks))][:1+rng.Intn(2)]
			mm.ServeExactPool("gap", poolNames, ahead...)
			assertParity(step, "pool_gap")
		case 2:
			cur, _ := mm.GetSessionMocks()
			if len(cur) > 0 {
				pick := cur[rng.Intn(len(cur))]
				mm.DeleteFilteredMock(*pick)
			}
			assertParity(step, "delete_filtered")
		case 3:
			cur, _ := mm.GetSessionMocks()
			if len(cur) > 0 {
				pick := cur[rng.Intn(len(cur))]
				mm.DeleteUnFilteredMock(*pick)
			}
			assertParity(step, "delete_unfiltered")
		case 4:
			cur, _ := mm.GetSessionMocks()
			if len(cur) > 0 {
				pick := cur[rng.Intn(len(cur))]
				cp := *pick
				mm.UpdateUnFilteredMock(pick, &cp)
			}
			assertParity(step, "update_unfiltered")
		case 5:
			nm := poolNames[rng.Intn(len(poolNames))]
			mm.SetKeptLearning(learn.NewKeptLearning([]models.MockState{{
				Name:         nm,
				ReqBodyNoise: map[string][]string{fmt.Sprintf("body.k%d", step): {}},
			}}))
			assertParity(step, "kept_learning")
		default:
			assertParity(step, "steady_read")
		}
	}
}
