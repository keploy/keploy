package proxy

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/starts"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestMockManager_ColdCacheCrossTestHits_PerTestNotCollapsed(t *testing.T) {
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)

	// Two distinct tests hitting the same SQL callShape from another test's
	// recording must BOTH be captured in ColdCacheCrossTestHits (even though
	// ColdCacheNotices deduplicates once per (kind, callShape)).
	mm.ServeExactTest("get-ask-slot-read-1", nil)
	integrations.RecordColdCacheRead(mm, models.PostgresV3, "SELECT answer FROM slots WHERE team=$1 AND slot=$2", "get-ask-slot-read-2", "mock-2")
	// Startup / between-tests owners must NOT be recorded as cross-test hits.
	integrations.RecordColdCacheRead(mm, models.PostgresV3, "SELECT 1", integrations.ColdCacheBetweenTests, "mock-bg")

	mm.ServeExactTest("get-ask-slot-read-3", nil)
	integrations.RecordColdCacheRead(mm, models.PostgresV3, "SELECT answer FROM slots WHERE team=$1 AND slot=$2", "get-ask-slot-read-4", "mock-4")

	// heldScope preserves its heldIn view even after mm moves to another test.
	mm.ServeExactTest("get-ask-slot-read-5", nil)
	heldView5 := mm.exactView()
	mm.ServeExactTest("get-ask-slot-read-other", nil)
	hs := &heldScope{roundScope: roundScope{MockManager: mm}, heldIn: heldView5}
	if !integrations.RecordColdCacheRead(hs, models.HTTP, "GET /slot", "get-ask-slot-read-6", "mock-6") {
		t.Fatalf("heldScope RecordColdCacheRead returned false, want true")
	}

	// roundScope uses g.readIn even after mm moves to another test.
	mm.ServeExactTest("get-ask-slot-read-7", nil)
	readIn7 := mm.exactView()
	mm.ServeExactTest("get-ask-slot-read-other-2", nil)
	rs := &roundScope{MockManager: mm, g: roundGuard{readIn: readIn7}}
	if !integrations.RecordColdCacheRead(rs, models.MySQL, "SELECT slot", "get-ask-slot-read-8", "mock-8") {
		t.Fatalf("roundScope RecordColdCacheRead returned false, want true")
	}

	// Moved heldScope and moved roundScope refuse both direct and scoped calls
	// so late calls never leak into the next set.
	movedRS := &roundScope{MockManager: mm, g: roundGuard{moved: "set moved"}}
	if integrations.RecordColdCacheRead(movedRS, models.HTTP, "GET /late", "owner-late", "mock-late-1") {
		t.Fatalf("moved roundScope direct RecordColdCacheRead returned true, want false")
	}
	if movedRS.recordColdCacheReadScoped("late-test", models.HTTP, "GET /late", "owner-late", "mock-late-2") {
		t.Fatalf("moved roundScope recordColdCacheReadScoped returned true, want false")
	}
	movedHS := &heldScope{roundScope: roundScope{MockManager: mm, g: roundGuard{moved: "set moved"}}, heldIn: heldView5}
	if movedHS.recordColdCacheReadScoped("late-test", models.HTTP, "GET /late", "owner-late", "mock-late-3") {
		t.Fatalf("moved heldScope recordColdCacheReadScoped returned true, want false")
	}
	restagedHS := &heldScope{roundScope: roundScope{MockManager: mm, g: roundGuard{at: integrations.RoundAt{Epoch: mm.stagingEpoch.Load() + 1}}}, heldIn: heldView5}
	if restagedHS.recordColdCacheReadScoped("late-test", models.HTTP, "GET /late", "owner-late", "mock-late-4") {
		t.Fatalf("restaged heldScope recordColdCacheReadScoped returned true, want false")
	}

	// Parallel-mode MockManager (ExactServing() == false, so scopedMockDb does
	// not pass through): verify live PID-scoped and worker-allow scopedMockDb
	// attribution and fail-closed checks.
	mmParallel := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mmParallel.Close)

	// Live PID-scoped scopedMockDb resolves ServingTest from starts.Default.
	starts.Default.Reset()
	t.Cleanup(starts.Default.Reset)
	const pid uint32 = 42424
	starts.Default.Begin(pid, "live-pid-test", "svc1", false, time.Now())
	parallelRS := &roundScope{MockManager: mmParallel}
	liveScoped := &scopedMockDb{MockMemDb: parallelRS, pid: pid, live: true}
	if !integrations.RecordColdCacheRead(liveScoped, models.Mongo, "find slots", "owner-live", "mock-live") {
		t.Fatalf("live scopedMockDb RecordColdCacheRead returned false, want true")
	}

	// Live scopedMockDb wrapped around a moved scope still fails closed.
	parallelMovedHS := &heldScope{roundScope: roundScope{MockManager: mmParallel, g: roundGuard{moved: "set moved"}}}
	liveMoved := &scopedMockDb{MockMemDb: parallelMovedHS, pid: pid, live: true}
	if integrations.RecordColdCacheRead(liveMoved, models.Mongo, "find late", "owner-live-late", "mock-live-late") {
		t.Fatalf("live scopedMockDb over moved heldScope returned true, want false")
	}

	// Worker-allow scopedMockDb attributes to the worker's current scope and
	// refuses when refused != "".
	const workerPID uint32 = 51515
	p := &Proxy{
		workerScope: map[uint32]workerScopeEntry{
			workerPID: {scope: "worker-test-9"},
		},
	}
	allowScoped := &scopedMockDb{MockMemDb: mmParallel, src: p, chain: []uint32{workerPID}}
	if !integrations.RecordColdCacheRead(allowScoped, models.REDIS, "GET slot", "owner-redis", "mock-redis") {
		t.Fatalf("allow scopedMockDb RecordColdCacheRead returned false, want true")
	}
	p.workerScope[workerPID] = workerScopeEntry{scope: "worker-test-9", refused: "scope moved"}
	if integrations.RecordColdCacheRead(allowScoped, models.REDIS, "GET refused", "owner-refused", "mock-refused") {
		t.Fatalf("refused scopedMockDb RecordColdCacheRead returned true, want false")
	}

	hits := mm.ColdCacheCrossTestHits()
	if len(hits) != 4 {
		t.Fatalf("serial crossTest hits = %+v (len %d), want 4", hits, len(hits))
	}
	wantSerial := []struct {
		serving, owner, mock string
	}{
		{"get-ask-slot-read-1", "get-ask-slot-read-2", "mock-2"},
		{"get-ask-slot-read-3", "get-ask-slot-read-4", "mock-4"},
		{"get-ask-slot-read-5", "get-ask-slot-read-6", "mock-6"},
		{"get-ask-slot-read-7", "get-ask-slot-read-8", "mock-8"},
	}
	for i, w := range wantSerial {
		if hits[i].ServingTest != w.serving || hits[i].OwnerTest != w.owner || hits[i].MockName != w.mock {
			t.Fatalf("serial hit[%d] = %+v, want serving=%s owner=%s mock=%s", i, hits[i], w.serving, w.owner, w.mock)
		}
	}

	pHits := mmParallel.ColdCacheCrossTestHits()
	if len(pHits) != 2 {
		t.Fatalf("parallel crossTest hits = %+v (len %d), want 2", pHits, len(pHits))
	}
	wantParallel := []struct {
		serving, owner, mock string
	}{
		{"live-pid-test", "owner-live", "mock-live"},
		{"worker-test-9", "owner-redis", "mock-redis"},
	}
	for i, w := range wantParallel {
		if pHits[i].ServingTest != w.serving || pHits[i].OwnerTest != w.owner || pHits[i].MockName != w.mock {
			t.Fatalf("parallel hit[%d] = %+v, want serving=%s owner=%s mock=%s", i, pHits[i], w.serving, w.owner, w.mock)
		}
	}

	// dropStats clears cross-test hits for the next set.
	mm.coldCache.shared.Load().dropStats()
	if after := mm.ColdCacheCrossTestHits(); len(after) != 0 {
		t.Fatalf("after dropStats: hits = %+v, want empty", after)
	}
}

func TestMockManager_ColdCacheCrossTestHits_CapAndConcurrentRace(t *testing.T) {
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)

	const workers = 8
	const perWorker = 600 // 4800 > maxColdCacheCrossTest (4096)
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		w := w
		go func() {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				mm.recordColdCacheReadScoped(
					fmt.Sprintf("test-w%d-%d", w, i),
					models.PostgresV3,
					"SELECT slot",
					fmt.Sprintf("owner-%d", i),
					fmt.Sprintf("mock-w%d-%d", w, i),
				)
				if i%100 == 0 {
					_ = mm.ColdCacheCrossTestHits()
				}
			}
		}()
	}
	wg.Wait()

	hits := mm.ColdCacheCrossTestHits()
	if len(hits) != maxColdCacheCrossTest {
		t.Fatalf("capped crossTest hits = %d, want %d", len(hits), maxColdCacheCrossTest)
	}
}
