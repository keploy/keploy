package proxy

import (
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

func testWorkerSet(m map[string]struct{}) *reachedWorker {
	if len(m) == 0 {
		return nil
	}
	store := &workerStore{
		names: make([]string, 0, len(m)),
		order: make(map[string]int, len(m)),
	}
	for n := range m {
		if n == "" {
			continue
		}
		store.order[n] = len(store.names)
		store.names = append(store.names, n)
	}
	return &reachedWorker{store: store, limit: len(store.names)}
}

func TestExactWorkerStore_PrefixIsolationAndConcurrentGrowth(t *testing.T) {
	const total = 600
	var ses []*models.Mock
	allNames := make([]string, total)
	for i := 0; i < total; i++ {
		name := fmt.Sprintf("w-%04d", i)
		allNames[i] = name
		ses = append(ses, grpcDataMock(name, time.Duration(i+1)*time.Millisecond, models.LifetimePerTest))
	}
	mm := stagedManager(t, nil, ses)
	mm.ServeExactPool("k", nil)

	// Step 1: initial 200 names via ServeExactWorker.
	mm.ServeExactWorker(allNames[:200])
	mm.ServeExactTest("T1", nil)
	v1 := mm.exactView()
	if v1.workerCount() != 200 {
		t.Fatalf("v1 workerCount=%d; want 200", v1.workerCount())
	}

	// Step 2: append next 200 via AddExactWorker (shares backing store).
	mm.AddExactWorker(allNames[200:400], nil, nil)
	mm.ServeExactTest("T2", nil)
	v2 := mm.exactView()
	if v2.workerCount() != 400 {
		t.Fatalf("v2 workerCount=%d; want 400", v2.workerCount())
	}
	// v1 must stay isolated to its original 200-name prefix.
	if v1.isWorker("w-0200") || !v1.isWorker("w-0199") {
		t.Fatalf("v1 prefix isolation broken: has(w-0199)=%v has(w-0200)=%v", v1.isWorker("w-0199"), v1.isWorker("w-0200"))
	}
	if !v2.isWorker("w-0399") || v2.isWorker("w-0400") {
		t.Fatalf("v2 prefix broken: has(w-0399)=%v has(w-0400)=%v", v2.isWorker("w-0399"), v2.isWorker("w-0400"))
	}

	// Step 3: concurrent readers on v1/v2 while appending 400..600 via
	// ServeExactWorker prefix path and AddExactWorker, then resetting on restage.
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					if !v1.isWorker("w-0000") || v1.isWorker("w-0250") {
						t.Errorf("concurrent v1 visibility mismatch")
						return
					}
					if !v2.isWorker("w-0399") || v2.isWorker("w-0500") {
						t.Errorf("concurrent v2 visibility mismatch")
						return
					}
					_, _ = mm.GetFilteredMocksByKind(models.GRPC_EXPORT)
				}
			}
		}()
	}

	mm.ServeExactWorker(allNames[:500])
	mm.ServeExactTest("T3", nil)
	mm.AddExactWorker(allNames[500:600], []string{"w-0550"}, []string{"w-0560"})
	mm.ServeExactTest("T4", nil)
	gotNames, gotReus, gotRules := mm.ExactWorkerSnapshot()
	if !slices.Equal(gotNames, allNames) || !slices.Equal(gotReus, []string{"w-0550"}) || !slices.Equal(gotRules, []string{"w-0560"}) {
		t.Fatalf("snapshot mismatch after append: names=%d reus=%v rules=%v", len(gotNames), gotReus, gotRules)
	}

	// Reset on restage must leave v1 and v2 readable while clearing active worker.
	mm.ServeExactWorker(nil)
	mm.ServeExactPool("k", nil)
	gotNames, gotReus, gotRules = mm.ExactWorkerSnapshot()
	if len(gotNames) != 0 || len(gotReus) != 0 || len(gotRules) != 0 {
		t.Fatalf("expected empty snapshot after reset, got %d/%d/%d", len(gotNames), len(gotReus), len(gotRules))
	}

	close(stop)
	wg.Wait()
}

// TestExactWorkerStore_HTTPRepeatedWorkerGETAndPUTAcrossTwoTests verifies that
// two tests sharing an unchanged worker pointer (reusing HTTP shared views)
// allow repeated worker HTTP GET reads in both tests while enforcing per-test
// single-consume on worker HTTP PUT writes (refusing a second PUT in T1,
// allowing one PUT in T2, and refusing a second PUT in T2).
func TestExactWorkerStore_HTTPRepeatedWorkerGETAndPUTAcrossTwoTests(t *testing.T) {
	wGet := httpCall("w-get", time.Second, "/worker/read")
	wPut := httpCall("w-put", 2*time.Second, "/worker/write")
	wPut.Spec.HTTPReq.Method = models.Method("PUT")
	own1 := httpCall("own-1", 4*time.Second, "/t1")
	own2 := httpCall("own-2", 5*time.Second, "/t2")

	mm := stagedManager(t, []*models.Mock{own1, own2}, []*models.Mock{wGet, wPut})
	mm.ServeExactPool("k", nil)
	workerNames := []string{"w-get", "w-put"}
	mm.ServeExactWorker(workerNames)

	// Test 1: repeated GET answers both calls; PUT answers once and refuses the second.
	mm.ServeExactTest("T1", []*models.Mock{own1})
	w1 := mm.exactView().workerSrc
	if !mm.DeleteFilteredMock(*wGet) {
		t.Fatal("T1: first consume of worker GET refused")
	}
	if !mm.DeleteFilteredMock(*wGet) {
		t.Fatal("T1: repeated consume of worker GET refused")
	}
	if !mm.DeleteFilteredMock(*wPut) {
		t.Fatal("T1: first consume of worker PUT refused")
	}
	if mm.DeleteFilteredMock(*wPut) {
		t.Fatal("T1: second consume of worker PUT in same test succeeded")
	}

	// Test 2: unchanged worker list reuses the exact reachedWorker pointer,
	// still serves GET, and allows one fresh PUT without leaking T1's spend.
	mm.ServeExactWorker(workerNames)
	mm.ServeExactTest("T2", []*models.Mock{own2})
	if mm.exactView().workerSrc != w1 {
		t.Fatal("T2 did not reuse unchanged reachedWorker pointer")
	}
	got, err := mm.GetFilteredMocksByKind(models.HTTP)
	if err != nil {
		t.Fatalf("T2 GetFilteredMocksByKind: %v", err)
	}
	var names []string
	for _, mk := range got {
		names = append(names, mk.Name)
	}
	if !slices.Contains(names, "w-get") || !slices.Contains(names, "w-put") || !slices.Contains(names, "own-2") {
		t.Fatalf("T2 missing expected mocks (own-2, w-get, w-put): %v", names)
	}
	if !mm.DeleteFilteredMock(*wGet) {
		t.Fatal("T2: worker GET refused in second test")
	}
	if !mm.DeleteFilteredMock(*wPut) {
		t.Fatal("T2: first consume of worker PUT refused in second test")
	}
	if mm.DeleteFilteredMock(*wPut) {
		t.Fatal("T2: second consume of worker PUT in second test succeeded")
	}
}
