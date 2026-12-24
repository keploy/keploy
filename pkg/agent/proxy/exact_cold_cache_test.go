package proxy

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/starts"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func coldCacheMock(name string, kind models.Kind, offset time.Duration) *models.Mock {
	return outsidePoolMock(name, kind, offset, models.LifetimePerTest)
}

func TestColdCacheReadPool_OrderingTieBreakAndNonConsumption(t *testing.T) {
	bootRec := coldCacheMock("boot-mongo-1", models.Mongo, 100*time.Millisecond)
	t1Rec := coldCacheMock("t1-mongo-1", models.Mongo, 1100*time.Millisecond)
	t2Rec := coldCacheMock("t2-mongo-1", models.Mongo, 2100*time.Millisecond)
	t3Rec := coldCacheMock("t3-mongo-1", models.Mongo, 3100*time.Millisecond)
	t4Rec := coldCacheMock("t4-mongo-1", models.Mongo, 4100*time.Millisecond)
	t5Rec := coldCacheMock("t5-mongo-1", models.Mongo, 5100*time.Millisecond)
	protoRec := &models.Mock{
		Version: models.GetVersion(),
		Name:    "proto-handshake",
		Kind:    models.Mongo,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "config", "operation": "isMaster"},
			ReqTimestampMock: exactT0.Add(50 * time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeConnection},
	}

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(exactT0.Add(time.Second))
	mm.SetMocksWithWindow([]*models.Mock{bootRec, t1Rec, t2Rec, t3Rec, t4Rec, t5Rec}, []*models.Mock{protoRec}, models.BaseTime, time.Now())
	mm.SetColdCacheOwners(map[string]string{
		"t1-mongo-1": "test-1",
		"t2-mongo-1": "test-2",
		"t3-mongo-1": "test-3",
		"t4-mongo-1": "test-4",
		"t5-mongo-1": "test-5",
	}, []string{"test-1", "test-2", "test-3", "test-4", "test-5"})

	// Outside any open test (pool view): ColdCacheReadPool must return ok=false.
	mm.ServeExactPool(models.PoolKeyNone, []string{"boot-mongo-1"})
	if _, ok := integrations.ColdCacheReadPool(mm, models.Mongo); ok {
		t.Fatal("ColdCacheReadPool must return ok=false outside an open test")
	}

	// Open test-3: Pivot separates [boot, t1, t2] (before) from [t3, t4, t5] (at/after).
	mm.ServeExactTest("test-3", []*models.Mock{t3Rec})
	set3, ok := integrations.ColdCacheReadPool(mm, models.Mongo)
	if !ok {
		t.Fatal("ColdCacheReadPool returned ok=false inside open test-3")
	}
	if set3.OpenTest != "test-3" || set3.Rev == 0 {
		t.Fatalf("OpenTest=%q Rev=%d; want test-3 and non-zero Rev", set3.OpenTest, set3.Rev)
	}
	// Protocol-phase mocks must never appear in Candidates.
	for _, c := range set3.Candidates {
		if c.Mock.Name == "proto-handshake" {
			t.Fatal("protocol-phase mock must not appear in ColdCacheSet.Candidates")
		}
	}

	// Verify exact ForEachOrdered priority for test-3: t2 -> t1 -> boot -> t4 -> t5 (skipping t3).
	var visited []string
	set3.ForEachOrdered(func(c integrations.ColdCacheCandidate) bool {
		visited = append(visited, c.Mock.Name+":"+c.OwnerTest)
		return true
	})
	wantOrder := []string{
		"t2-mongo-1:test-2",
		"t1-mongo-1:test-1",
		"boot-mongo-1:",
		"t4-mongo-1:test-4",
		"t5-mongo-1:test-5",
	}
	if fmt.Sprint(visited) != fmt.Sprint(wantOrder) {
		t.Fatalf("ForEachOrdered = %v; want %v", visited, wantOrder)
	}

	// Verify PickWinner tie-breaking via index lookup:
	idxByName := make(map[string]int, len(set3.Candidates))
	for _, c := range set3.Candidates {
		idxByName[c.Mock.Name] = c.Index
	}
	// 1. Both before (t1, t2) and after (t4) match -> nearest BEFORE (t2) wins.
	w1 := set3.PickWinner([]int{idxByName["t1-mongo-1"], idxByName["t4-mongo-1"], idxByName["t2-mongo-1"], idxByName["t3-mongo-1"]})
	if w1 < 0 || set3.Candidates[w1].Mock.Name != "t2-mongo-1" {
		t.Fatalf("PickWinner(t1,t2,t3,t4) = %d; want t2-mongo-1", w1)
	}
	// 2. Only startup (boot) and after (t4) match -> startup (BEFORE) beats after.
	w2 := set3.PickWinner([]int{idxByName["t4-mongo-1"], idxByName["boot-mongo-1"]})
	if w2 < 0 || set3.Candidates[w2].Mock.Name != "boot-mongo-1" {
		t.Fatalf("PickWinner(boot,t4) = %d; want boot-mongo-1", w2)
	}
	// 3. Only after (t4, t5) match -> nearest AFTER (t4) wins.
	w3 := set3.PickWinner([]int{idxByName["t5-mongo-1"], idxByName["t4-mongo-1"]})
	if w3 < 0 || set3.Candidates[w3].Mock.Name != "t4-mongo-1" {
		t.Fatalf("PickWinner(t5,t4) = %d; want t4-mongo-1", w3)
	}
	// 4. Only own-test (t3) matches -> skipped, returns -1.
	if w4 := set3.PickWinner([]int{idxByName["t3-mongo-1"]}); w4 != -1 {
		t.Fatalf("PickWinner(own t3) = %d; want -1", w4)
	}

	// Record cold-cache notice without consuming t2-mongo-1 or t4-mongo-1.
	if !integrations.RecordColdCacheRead(mm, models.Mongo, "find on subscriptions", "test-2") {
		t.Fatal("first RecordColdCacheRead must return true")
	}
	if integrations.RecordColdCacheRead(mm, models.Mongo, "find on subscriptions", "test-2") {
		t.Fatal("duplicate RecordColdCacheRead in same set must return false")
	}
	if !integrations.RecordColdCacheRead(mm, models.Mongo, "find on clusters", "") {
		t.Fatal("first startup RecordColdCacheRead must return true")
	}
	notices := mm.ColdCacheReadNotices()
	if len(notices) != 2 {
		t.Fatalf("ColdCacheReadNotices len=%d; want 2 (%+v)", len(notices), notices)
	}
	if notices[0].CallShape != "find on clusters" || notices[0].Message != "answered from a start-up recording" || notices[0].Count != 1 {
		t.Fatalf("notice[0] = %+v; want start-up notice count=1", notices[0])
	}
	if notices[1].CallShape != "find on subscriptions" || notices[1].Message != "answered from the recording of test test-2" || notices[1].Count != 2 {
		t.Fatalf("notice[1] = %+v; want test-2 notice count=2", notices[1])
	}

	// Non-consumption proof: when test-4 later opens, t4-mongo-1 is STILL
	// unspent and answers test-4's own call.
	mm.ServeExactTest("test-4", []*models.Mock{t4Rec})
	if !mm.DeleteFilteredMock(*t4Rec) {
		t.Fatal("test-4's own recording must remain unspent after cold-cache lookup in test-3")
	}
}

func TestColdCacheReadPool_RevisionStableAcrossTestsConsumesAndIncludesDiskMocks(t *testing.T) {
	bootRec := coldCacheMock("boot-1", models.Mongo, 100*time.Millisecond)
	diskT1 := coldCacheMock("disk-t1", models.Mongo, 1100*time.Millisecond)
	diskT2 := coldCacheMock("disk-t2", models.Mongo, 2100*time.Millisecond)
	diskT3 := coldCacheMock("disk-t3", models.Mongo, 3100*time.Millisecond)

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(exactT0.Add(time.Second))

	// Stage ONLY bootRec in memory; keep diskT1/diskT2/diskT3 only on disk via SetRecordedOfKind.
	mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
		if kind != models.Mongo {
			return nil
		}
		for _, mk := range []*models.Mock{diskT1, diskT2, diskT3} {
			m := mk
			if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
				break
			}
		}
		return nil
	})
	mm.SetMocksWithWindow([]*models.Mock{bootRec}, nil, models.BaseTime, time.Now())
	mm.SetColdCacheOwners(map[string]string{
		"disk-t1": "test-1",
		"disk-t2": "test-2",
		"disk-t3": "test-3",
	}, []string{"test-1", "test-2", "test-3"})

	mm.ServeExactTest("test-1", []*models.Mock{diskT1})
	set1, ok := integrations.ColdCacheReadPool(mm, models.Mongo)
	if !ok || len(set1.Candidates) != 4 {
		t.Fatalf("test-1 ColdCacheReadPool ok=%v len=%d; want true, 4 (boot + 3 disk mocks)", ok, len(set1.Candidates))
	}
	rev1 := set1.Rev

	// Consume test-1's own mock, switch through test-2 and test-3, and verify
	// Rev stays strictly constant across test switches and consumes.
	if !mm.DeleteFilteredMock(*diskT1) {
		t.Fatal("test-1 consume failed")
	}
	mm.ServeExactTest("test-2", []*models.Mock{diskT2})
	set2, ok := integrations.ColdCacheReadPool(mm, models.Mongo)
	if !ok || set2.Rev != rev1 {
		t.Fatalf("test-2 Rev=%d (ok=%v); want unchanged Rev=%d", set2.Rev, ok, rev1)
	}
	if set2.Pivot != 2 { // [boot-1, disk-t1] before test-2
		t.Fatalf("test-2 Pivot=%d; want 2", set2.Pivot)
	}

	// Verify heldScope and scopedMockDb forwarding + fail-closed after view moves.
	call := mm.MarkCallRound()
	held, _ := mm.HoldToRound(call)
	hSet, hOK := integrations.ColdCacheReadPool(held, models.Mongo)
	if !hOK || hSet.Rev != rev1 || hSet.OpenTest != "test-2" {
		t.Fatalf("heldScope ColdCacheReadPool = (ok=%v rev=%d test=%q); want (true, %d, test-2)", hOK, hSet.Rev, hSet.OpenTest, rev1)
	}
	scoped := &scopedMockDb{MockMemDb: held}
	sSet, sOK := integrations.ColdCacheReadPool(scoped, models.Mongo)
	if !sOK || sSet.Rev != rev1 {
		t.Fatalf("scopedMockDb ColdCacheReadPool = (ok=%v rev=%d); want (true, %d)", sOK, sSet.Rev, rev1)
	}

	// Move view to test-3: held stays pinned to test-2 for an in-flight call
	// (single decision across boundary), while live manager sees test-3 at unchanged rev1.
	mm.ServeExactTest("test-3", []*models.Mock{diskT3})
	hSetAfter, hStillOK := integrations.ColdCacheReadPool(held, models.Mongo)
	if !hStillOK || hSetAfter.OpenTest != "test-2" || hSetAfter.Pivot != 2 {
		t.Fatalf("heldScope across test-3 open = (ok=%v test=%q pivot=%d); want pinned (true, test-2, 2)", hStillOK, hSetAfter.OpenTest, hSetAfter.Pivot)
	}
	set3, ok := integrations.ColdCacheReadPool(mm, models.Mongo)
	if !ok || set3.Rev != rev1 || set3.Pivot != 3 {
		t.Fatalf("test-3 ColdCacheReadPool ok=%v rev=%d pivot=%d; want true, %d, 3", ok, set3.Rev, set3.Pivot, rev1)
	}

	// Concurrent reads + notice recording under -race.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				s, ok := integrations.ColdCacheReadPool(mm, models.Mongo)
				if !ok || s.Rev != rev1 {
					t.Errorf("goroutine %d iter %d: unexpected ok=%v rev=%d", id, j, ok, s.Rev)
					return
				}
				_ = integrations.RecordColdCacheRead(mm, models.Mongo, fmt.Sprintf("find on coll_%d", j%3), "test-1")
			}
		}(g)
	}
	wg.Wait()

	// New set staging MUST bump Rev, clear notices, and fail-close the old heldScope.
	mm.ResetForReplaySession()
	if _, stillOK := integrations.ColdCacheReadPool(held, models.Mongo); stillOK {
		t.Fatal("heldScope must fail closed after ResetForReplaySession moves staging")
	}
	mm.SetMocksWithWindow([]*models.Mock{bootRec}, nil, models.BaseTime, time.Now())
	mm.ServeExactTest("test-1", []*models.Mock{diskT1})
	setNew, ok := integrations.ColdCacheReadPool(mm, models.Mongo)
	if !ok || setNew.Rev <= rev1 {
		t.Fatalf("after restage Rev=%d (ok=%v); want > %d", setNew.Rev, ok, rev1)
	}
	if len(mm.ColdCacheReadNotices()) != 0 {
		t.Fatalf("notices not cleared on ResetForReplaySession: %+v", mm.ColdCacheReadNotices())
	}
}

func TestColdCacheReadPool_NonExactStoreReturnsFalse(t *testing.T) {
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.SetExactMatching(false)
	mm.SetMocksWithWindow([]*models.Mock{coldCacheMock("m1", models.Mongo, 100*time.Millisecond)}, nil, models.BaseTime, time.Now())
	if _, ok := integrations.ColdCacheReadPool(mm, models.Mongo); ok {
		t.Fatal("non-exact store must return ok=false from ColdCacheReadPool")
	}
}

func TestColdCacheReadPool_ZeroMockOpenTestPriorityAndExplicitOwnerCutoff(t *testing.T) {
	bootRec := coldCacheMock("boot-1", models.Mongo, 100*time.Millisecond)
	t1Ahead := coldCacheMock("t1-ahead", models.Mongo, 400*time.Millisecond) // before cutoff, explicitly owned by test-1
	t3Rec := coldCacheMock("t3-rec", models.Mongo, 3100*time.Millisecond)
	t5Rec := coldCacheMock("t5-rec", models.Mongo, 5100*time.Millisecond)

	t.Run("explicit_owner_order_with_zero_mock_test2", func(t *testing.T) {
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedStartupCutoff(exactT0.Add(time.Second))
		mm.SetMocksWithWindow([]*models.Mock{bootRec, t1Ahead, t3Rec, t5Rec}, nil, models.BaseTime, time.Now())
		mm.SetColdCacheOwners(
			map[string]string{"t1-ahead": "test-1", "t3-rec": "test-3", "t5-rec": "test-5"},
			[]string{"test-1", "test-2", "test-3", "test-4", "test-5"},
		)
		// Open test-2 with ZERO recorded mocks (warm cache at record time).
		mm.ServeExactTest("test-2", nil)
		set, ok := integrations.ColdCacheReadPool(mm, models.Mongo)
		if !ok {
			t.Fatal("expected ok=true for zero-mock open test-2")
		}
		var order []string
		set.ForEachOrdered(func(c integrations.ColdCacheCandidate) bool {
			order = append(order, fmt.Sprintf("%s:%s", c.Mock.Name, c.OwnerTest))
			return true
		})
		// Nearest before (test-1, then boot) MUST precede future (test-3, test-5),
		// and explicit owner test-1 MUST NOT be overwritten to start-up by cutoff.
		want := []string{"t1-ahead:test-1", "boot-1:", "t3-rec:test-3", "t5-rec:test-5"}
		if fmt.Sprint(order) != fmt.Sprint(want) {
			t.Fatalf("order = %v; want %v (pivot=%d)", order, want, set.Pivot)
		}
	})

	t.Run("nil_testOrder_falls_back_to_SeedRecordedWindows", func(t *testing.T) {
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: exactT0.Add(1 * time.Second), End: exactT0.Add(2 * time.Second)},
			{TestCase: "test-2", Start: exactT0.Add(2 * time.Second), End: exactT0.Add(3 * time.Second)},
			{TestCase: "test-3", Start: exactT0.Add(3 * time.Second), End: exactT0.Add(4 * time.Second)},
			{TestCase: "test-5", Start: exactT0.Add(5 * time.Second), End: exactT0.Add(6 * time.Second)},
		})
		mm.SetMocksWithWindow([]*models.Mock{bootRec, t1Ahead, t3Rec, t5Rec}, nil, models.BaseTime, time.Now())
		mm.SetColdCacheOwners(
			map[string]string{"t1-ahead": "test-1", "t3-rec": "test-3", "t5-rec": "test-5"},
			nil,
		)
		mm.ServeExactTest("test-2", nil)
		set, ok := integrations.ColdCacheReadPool(mm, models.Mongo)
		if !ok {
			t.Fatal("expected ok=true for zero-mock open test-2 without testOrder")
		}
		var order []string
		set.ForEachOrdered(func(c integrations.ColdCacheCandidate) bool {
			order = append(order, c.Mock.Name)
			return true
		})
		want := []string{"t1-ahead", "boot-1", "t3-rec", "t5-rec"}
		if fmt.Sprint(order) != fmt.Sprint(want) {
			t.Fatalf("order without testOrder = %v; want %v (pivot=%d)", order, want, set.Pivot)
		}
	})
}

func TestColdCacheReadPool_ScopedMockDbLiveAllowBareAndUnattributed(t *testing.T) {
	bootRec := coldCacheMock("boot-1", models.Mongo, 100*time.Millisecond)
	t1Rec := coldCacheMock("t1-rec", models.Mongo, 1100*time.Millisecond)
	t2Rec := coldCacheMock("t2-rec", models.Mongo, 2100*time.Millisecond)

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.SetExactMatching(true)
	mm.SetScopedSuite(true)
	mm.SetMocksWithWindow([]*models.Mock{bootRec, t1Rec, t2Rec}, nil, models.BaseTime, time.Now())
	mm.SetColdCacheOwners(
		map[string]string{"t1-rec": "test-1", "t2-rec": "test-2"},
		[]string{"test-1", "test-2"},
	)

	// Bare scopedMockDb wrapper with no open global scope MUST fail closed.
	bare := &scopedMockDb{MockMemDb: mm}
	if _, ok := integrations.ColdCacheReadPool(bare, models.Mongo); ok {
		t.Fatal("bare scopedMockDb must return ok=false when no scope is open")
	}

	// Worker-allow scopedMockDb: outside -> ok=false; open -> skips v.allow via
	// SkipNames while keeping Candidates & Rev immutable across Test 1 -> Test 2;
	// refused -> ok=false.
	p := &Proxy{}
	p.SetMappedUniverse([]string{"t1-rec", "t2-rec"})
	scopedSrc := &scopedMockDb{MockMemDb: mm, src: p, chain: []uint32{5001}, born: p.scopeSeq}
	if _, ok := integrations.ColdCacheReadPool(scopedSrc, models.Mongo); ok {
		t.Fatal("worker-allow scopedMockDb outside test must return ok=false")
	}
	p.SetWorkerScope(5001, []string{"t1-rec"})
	setSrc1, ok := integrations.ColdCacheReadPool(scopedSrc, models.Mongo)
	if !ok {
		t.Fatal("worker-allow scopedMockDb inside test-1 must return ok=true")
	}
	p.SetWorkerScope(5001, []string{"t2-rec"})
	setSrc2, ok := integrations.ColdCacheReadPool(scopedSrc, models.Mongo)
	if !ok {
		t.Fatal("worker-allow scopedMockDb inside test-2 must return ok=true")
	}
	if setSrc2.Rev != setSrc1.Rev || len(setSrc2.Candidates) != len(setSrc1.Candidates) {
		t.Fatalf("scopedSrc Rev/Candidates mutated across tests: (%d,%d) -> (%d,%d)", setSrc1.Rev, len(setSrc1.Candidates), setSrc2.Rev, len(setSrc2.Candidates))
	}
	var visitedSrc2 []string
	setSrc2.ForEachOrdered(func(c integrations.ColdCacheCandidate) bool {
		visitedSrc2 = append(visitedSrc2, c.Mock.Name)
		return true
	})
	for _, n := range visitedSrc2 {
		if n == "t2-rec" {
			t.Fatalf("worker-allow scopedMockDb leaked own mock t2-rec: %v", visitedSrc2)
		}
	}
	p.RefuseWorker(5001, "ambiguous")
	if _, ok := integrations.ColdCacheReadPool(scopedSrc, models.Mongo); ok {
		t.Fatal("refused worker-allow scopedMockDb must fail closed")
	}
	p.ClearWorkerScope(5001)

	// Live starts.Default scopedMockDb:
	//   - before Begin, during suite setup, after End, and on 2-test unattributed -> false;
	//   - inside test-2 -> real OpenTest="test-2" with nearest-before (test-1, boot) ahead of future (test-3),
	//     immutable Rev/Candidates across test-1 -> test-2, and own-test skipped via SkipNames.
	t3Rec := coldCacheMock("t3-rec", models.Mongo, 3100*time.Millisecond)
	mmLive := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mmLive.Close)
	mmLive.ResetForReplaySession()
	mmLive.SetExactMatching(true)
	mmLive.SetScopedSuite(true)
	mmLive.SetMocksWithWindow([]*models.Mock{bootRec, t1Rec, t2Rec, t3Rec}, nil, models.BaseTime, time.Now())
	mmLive.SetColdCacheOwners(
		map[string]string{"t1-rec": "test-1", "t2-rec": "test-2", "t3-rec": "test-3"},
		[]string{"test-1", "test-2", "test-3"},
	)
	starts.Default.Reset()
	t.Cleanup(starts.Default.Reset)
	starts.Default.SetTable("/suite", map[string]models.SetTable{
		"set-1": {Tests: map[string][]models.Owned{
			"test-1": {{Name: "t1-rec"}},
			"test-2": {{Name: "t2-rec"}},
			"test-3": {{Name: "t3-rec"}},
		}},
	})
	scopedLive := &scopedMockDb{MockMemDb: mmLive, pid: 8001, live: true}
	if _, ok := integrations.ColdCacheReadPool(scopedLive, models.Mongo); ok {
		t.Fatal("live scopedMockDb before Begin must return ok=false")
	}
	// Suite setup (Begin with suite=true): NOT inside a test -> must fail closed.
	starts.Default.Begin(8001, "suite-1", "/suite/set-1", true, time.Now())
	if _, ok := integrations.ColdCacheReadPool(scopedLive, models.Mongo); ok {
		t.Fatal("live scopedMockDb during suite setup must return ok=false")
	}
	starts.Default.Begin(8001, "test-1", "/suite/set-1", false, time.Now())
	setLive1, ok := integrations.ColdCacheReadPool(scopedLive, models.Mongo)
	if !ok || setLive1.OpenTest != "test-1" {
		t.Fatalf("live scopedMockDb inside test-1 = (ok=%v open=%q); want (true, test-1)", ok, setLive1.OpenTest)
	}
	starts.Default.End(8001, "test-1", false, time.Now())
	// Between tests (after End): registered worker has a.w != nil, a.f == nil -> MUST fail closed.
	if _, ok := integrations.ColdCacheReadPool(scopedLive, models.Mongo); ok {
		t.Fatal("live scopedMockDb after End (between tests) must return ok=false")
	}
	starts.Default.Begin(8001, "test-2", "/suite/set-1", false, time.Now())
	setLive2, ok := integrations.ColdCacheReadPool(scopedLive, models.Mongo)
	if !ok || setLive2.OpenTest != "test-2" {
		t.Fatalf("live scopedMockDb inside test-2 = (ok=%v open=%q); want (true, test-2)", ok, setLive2.OpenTest)
	}
	if setLive2.Rev != setLive1.Rev || len(setLive2.Candidates) != len(setLive1.Candidates) {
		t.Fatalf("live scopedMockDb Rev/Candidates mutated across test-1 -> test-2: (%d,%d) -> (%d,%d)", setLive1.Rev, len(setLive1.Candidates), setLive2.Rev, len(setLive2.Candidates))
	}
	var orderLive2 []string
	setLive2.ForEachOrdered(func(c integrations.ColdCacheCandidate) bool {
		orderLive2 = append(orderLive2, c.Mock.Name)
		return true
	})
	// Nearest-before (test-1, then boot-1) MUST precede future (test-3), and own t2-rec MUST be skipped.
	wantLive2 := []string{"t1-rec", "boot-1", "t3-rec"}
	if fmt.Sprint(orderLive2) != fmt.Sprint(wantLive2) {
		t.Fatalf("live test-2 order = %v; want %v (pivot=%d)", orderLive2, wantLive2, setLive2.Pivot)
	}
	// Open a second concurrent test on another worker and query from an unattributed PID -> must fail closed.
	starts.Default.Begin(8002, "test-3", "/suite/set-1", false, time.Now())
	scopedUnattr := &scopedMockDb{MockMemDb: mmLive, pid: 9999, live: true}
	if _, ok := integrations.ColdCacheReadPool(scopedUnattr, models.Mongo); ok {
		t.Fatal("unattributed live scopedMockDb with 2 concurrent open tests must fail closed")
	}
	starts.Default.End(8002, "test-3", false, time.Now())
	starts.Default.End(8001, "test-2", false, time.Now())
	if _, ok := integrations.ColdCacheReadPool(scopedLive, models.Mongo); ok {
		t.Fatal("live scopedMockDb after test-2 End must return ok=false")
	}
}

func TestColdCacheReadPool_ProxyWorkersNoticesAndPerSetCacheDropped(t *testing.T) {
	// Verify Proxy.SetColdCacheOwners propagates to existing and newly created
	// worker managers, and Proxy.ColdCacheReadNotices aggregates across all.
	p := &Proxy{logger: zap.NewNop()}
	run := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(run.Close)
	p.mockManager = run

	bootRec := coldCacheMock("boot-1", models.Mongo, 100*time.Millisecond)
	t1Rec := coldCacheMock("t1-rec", models.Mongo, 1100*time.Millisecond)
	run.ResetForReplaySession()
	run.ArmSetFence()
	run.SetMocksWithWindow([]*models.Mock{bootRec, t1Rec}, nil, models.BaseTime, time.Now())
	if err := p.SetColdCacheOwners(map[string]string{"t1-rec": "test-1"}, []string{"test-1", "test-2"}); err != nil {
		t.Fatalf("SetColdCacheOwners: %v", err)
	}
	if _, err := p.ServeInstance(101); err != nil {
		t.Fatalf("ServeInstance(101): %v", err)
	}
	t.Cleanup(func() { _ = p.StopServingInstance(101) })

	run.RecordColdCacheRead(models.Mongo, "find on users", "test-1")
	p.instances.mu.RLock()
	wm := p.instances.mgrs[101]
	p.instances.mu.RUnlock()
	if wm == nil {
		t.Fatal("expected worker manager 101")
	}
	wm.RecordColdCacheRead(models.Mongo, "find on users", "test-1")
	wm.RecordColdCacheRead(models.Mongo, "find on roles", "")

	notices, err := p.ColdCacheReadNotices()
	if err != nil {
		t.Fatalf("ColdCacheReadNotices: %v", err)
	}
	if len(notices) != 2 || notices[0].CallShape != "find on roles" || notices[0].Count != 1 || notices[1].CallShape != "find on users" || notices[1].Count != 2 {
		t.Fatalf("unexpected aggregated notices: %+v", notices)
	}

	// Verify 1,000 calls across 50 tests build Candidates ONCE (Rev constant),
	// and ResetForReplaySession drops all per-set caches across Sets 1 -> 2 -> 3.
	const numTests = 50
	const callsPerTest = 20
	for setNum := 1; setNum <= 3; setNum++ {
		run.ResetForReplaySession()
		run.exact.coldCache.mu.Lock()
		if len(run.exact.coldCache.byKind) != 0 || len(run.exact.coldCache.ownerByMock) != 0 || len(run.exact.coldCache.ownedByTest) != 0 || len(run.exact.coldCache.testOrderIdx) != 0 {
			run.exact.coldCache.mu.Unlock()
			t.Fatalf("set %d: ResetForReplaySession failed to drop per-set coldCache maps", setNum)
		}
		run.exact.coldCache.mu.Unlock()
		if len(run.ColdCacheReadNotices()) != 0 {
			t.Fatalf("set %d: ResetForReplaySession failed to drop notices", setNum)
		}

		mocks := make([]*models.Mock, 0, numTests)
		owners := make(map[string]string, numTests)
		order := make([]string, 0, numTests)
		for i := 0; i < numTests; i++ {
			tName := fmt.Sprintf("set%d-test-%02d", setNum, i)
			mName := fmt.Sprintf("set%d-mock-%02d", setNum, i)
			mocks = append(mocks, coldCacheMock(mName, models.Mongo, time.Duration(i+1)*time.Millisecond))
			owners[mName] = tName
			order = append(order, tName)
		}
		run.ArmSetFence()
		run.SetMocksWithWindow(mocks, nil, models.BaseTime, time.Now())
		run.SetColdCacheOwners(owners, order)

		var pinnedRev uint64
		rebuilds := 0
		for i := 0; i < numTests; i++ {
			run.ServeExactTest(order[i], []*models.Mock{mocks[i]})
			for c := 0; c < callsPerTest; c++ {
				s, ok := integrations.ColdCacheReadPool(run, models.Mongo)
				if !ok {
					t.Fatalf("set %d test %d call %d: ok=false", setNum, i, c)
				}
				if pinnedRev == 0 {
					pinnedRev = s.Rev
				} else if s.Rev != pinnedRev {
					rebuilds++
				}
			}
		}
		if rebuilds != 0 {
			t.Fatalf("set %d: Rev changed %d times across %d calls; want 0", setNum, rebuilds, numTests*callsPerTest)
		}
	}
}

// TestColdCacheReadPool_RepeatedReadOnSetWithoutBackgroundRouting verifies
// that an ordinary set recorded without background routing (no
// ServeExactBackground call) still answers a repeated read inside a test via
// ColdCacheReadPool from the set's startup recording after the test spends its
// own copy, without mutating or consuming the startup recording.
func TestColdCacheReadPool_RepeatedReadOnSetWithoutBackgroundRouting(t *testing.T) {
	startupSettings := coldCacheMock("boot-settings-find", models.Mongo, 100*time.Millisecond)
	test1Settings := coldCacheMock("t1-settings-find", models.Mongo, 1100*time.Millisecond)

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SetMocksWithWindow([]*models.Mock{startupSettings, test1Settings}, nil, models.BaseTime, time.Now())
	mm.SetColdCacheOwners(map[string]string{
		"t1-settings-find": "test-1",
	}, []string{"test-1"})

	// Open test-1 with NO ServeExactBackground installed.
	mm.ServeExactTest("test-1", []*models.Mock{test1Settings})

	// First read spends test-1's own copy.
	pt, _ := mm.GetFilteredMocksByKind(models.Mongo)
	if len(pt) != 1 || pt[0].Name != "t1-settings-find" || !mm.DeleteFilteredMock(*pt[0]) {
		t.Fatalf("first read did not consume test-1 own recording: pt=%v", pt)
	}

	// Second read misses test-1's own slice and falls back to ColdCacheReadPool:
	// must pick startupSettings (owner ""), never t1-settings-find (own test),
	// and leave startupSettings unconsumed.
	set, ok := integrations.ColdCacheReadPool(mm, models.Mongo)
	if !ok {
		t.Fatal("ColdCacheReadPool returned ok=false inside open test without background routing")
	}
	var matching []int
	for _, c := range set.Candidates {
		if c.Mock != nil && (c.Mock.Name == "boot-settings-find" || c.Mock.Name == "t1-settings-find") {
			matching = append(matching, c.Index)
		}
	}
	winIdx := set.PickWinner(matching)
	if winIdx < 0 || set.Candidates[winIdx].Mock == nil || set.Candidates[winIdx].Mock.Name != "boot-settings-find" {
		t.Fatalf("PickWinner = %d (%+v); want boot-settings-find", winIdx, set.Candidates)
	}
	if set.Candidates[winIdx].OwnerTest != "" {
		t.Fatalf("startup winner OwnerTest = %q; want empty", set.Candidates[winIdx].OwnerTest)
	}
	if mm.MockSpent("boot-settings-find") {
		t.Fatal("ColdCacheReadPool must not spend startup recording")
	}
}

// TestColdCacheReadPool_ConcurrentRestageNoStaleRevPoisoning verifies that
// concurrent restaging or SetColdCacheOwners while coldCacheSetFor builds
// candidates retries cleanly and never stamps stale candidates with a newer
// Rev (or poisons byKind under bounded-retry exhaustion).
func TestColdCacheReadPool_ConcurrentRestageNoStaleRevPoisoning(t *testing.T) {
	t.Run("deterministic_single_race_retries_to_fresh_rev", func(t *testing.T) {
		set1Mock := coldCacheMock("set1-mongo", models.Mongo, 100*time.Millisecond)
		set2Mock := coldCacheMock("set2-mongo", models.Mongo, 200*time.Millisecond)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetMocksWithWindow([]*models.Mock{set1Mock}, nil, models.BaseTime, time.Now())
		mm.SetColdCacheOwners(map[string]string{"set1-mongo": "test-1"}, []string{"test-1", "test-2"})
		mm.ServeExactTest("test-2", nil)

		var hookFired atomic.Int32
		mm.exact.coldCache.mu.Lock()
		mm.exact.coldCache.onBuild = func() {
			if hookFired.Add(1) == 1 {
				// Simulate a concurrent restage + owner update mid-build.
				mm.SetMocksWithWindow([]*models.Mock{set2Mock}, nil, models.BaseTime, time.Now())
				mm.SetColdCacheOwners(map[string]string{"set2-mongo": "test-1"}, []string{"test-1", "test-2"})
			}
		}
		mm.exact.coldCache.mu.Unlock()

		set, ok := integrations.ColdCacheReadPool(mm, models.Mongo)
		if !ok {
			t.Fatal("expected ok=true after bounded retry")
		}
		if hookFired.Load() != 2 {
			t.Fatalf("expected 2 build attempts (1 raced + 1 clean retry), got %d", hookFired.Load())
		}
		if set.Rev == 0 {
			t.Fatal("expected non-zero Rev after clean retry")
		}
		if len(set.Candidates) != 1 || set.Candidates[0].Mock.Name != "set2-mongo" {
			t.Fatalf("stale candidates returned after concurrent restage: %+v; want [set2-mongo]", set.Candidates)
		}
		// Cache must hold set2-mongo at set.Rev (never set1-mongo).
		setAgain, ok := integrations.ColdCacheReadPool(mm, models.Mongo)
		if !ok || setAgain.Rev != set.Rev || len(setAgain.Candidates) != 1 || setAgain.Candidates[0].Mock.Name != "set2-mongo" {
			t.Fatalf("cached snapshot poisoned: rev=%d want=%d cands=%+v", setAgain.Rev, set.Rev, setAgain.Candidates)
		}
	})

	t.Run("bounded_retry_exhaustion_returns_uncached_rev_zero", func(t *testing.T) {
		m1 := coldCacheMock("m1", models.Mongo, 100*time.Millisecond)
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetMocksWithWindow([]*models.Mock{m1}, nil, models.BaseTime, time.Now())
		mm.ServeExactTest("test-1", nil)

		var calls atomic.Int32
		mm.exact.coldCache.mu.Lock()
		mm.exact.coldCache.onBuild = func() {
			calls.Add(1)
			mm.exact.coldCache.invalidateCache()
		}
		mm.exact.coldCache.mu.Unlock()

		set, ok := integrations.ColdCacheReadPool(mm, models.Mongo)
		if !ok {
			t.Fatal("expected ok=true on bounded retry exhaustion")
		}
		if calls.Load() != maxColdCacheBuildAttempts {
			t.Fatalf("build attempts=%d; want %d", calls.Load(), maxColdCacheBuildAttempts)
		}
		if set.Rev != 0 {
			t.Fatalf("exhausted build must return Rev=0 so callers never cache stale candidates; got Rev=%d", set.Rev)
		}
		mm.exact.coldCache.mu.Lock()
		cached := len(mm.exact.coldCache.byKind)
		mm.exact.coldCache.onBuild = nil
		mm.exact.coldCache.mu.Unlock()
		if cached != 0 {
			t.Fatalf("exhausted build must not poison byKind cache, got len=%d", cached)
		}
	})

	t.Run("concurrent_restage_and_readers_under_race", func(t *testing.T) {
		setAMocks := []*models.Mock{
			coldCacheMock("setA-boot", models.Mongo, 100*time.Millisecond),
			coldCacheMock("setA-t1", models.Mongo, 1100*time.Millisecond),
		}
		setBMocks := []*models.Mock{
			coldCacheMock("setB-boot", models.Mongo, 100*time.Millisecond),
			coldCacheMock("setB-t1", models.Mongo, 1100*time.Millisecond),
		}

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetMocksWithWindow(setAMocks, nil, models.BaseTime, time.Now())
		mm.SetColdCacheOwners(map[string]string{"setA-t1": "test-1"}, []string{"test-1", "test-2"})
		mm.ServeExactTest("test-2", nil)

		var (
			stop   atomic.Bool
			wg     sync.WaitGroup
			revMu  sync.Mutex
			byRev  = make(map[uint64]string)
			errMsg atomic.Value
		)
		recordErr := func(msg string) {
			errMsg.CompareAndSwap(nil, msg)
		}

		for r := 0; r < 6; r++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for !stop.Load() {
					set, ok := integrations.ColdCacheReadPool(mm, models.Mongo)
					if !ok || set.Rev == 0 {
						continue
					}
					var names []string
					hasA, hasB := false, false
					for _, c := range set.Candidates {
						n := c.Mock.Name
						names = append(names, n+":"+c.OwnerTest)
						if strings.HasPrefix(n, "setA-") {
							hasA = true
						}
						if strings.HasPrefix(n, "setB-") {
							hasB = true
						}
					}
					if hasA && hasB {
						recordErr(fmt.Sprintf("torn snapshot with Rev=%d mixed setA and setB: %v", set.Rev, names))
						return
					}
					sig := strings.Join(names, ",")
					revMu.Lock()
					if prev, exists := byRev[set.Rev]; exists && prev != sig {
						revMu.Unlock()
						recordErr(fmt.Sprintf("Rev=%d aliased two different snapshots: %q vs %q", set.Rev, prev, sig))
						return
					}
					byRev[set.Rev] = sig
					revMu.Unlock()
				}
			}()
		}

		for i := 0; i < 40; i++ {
			if i%2 == 0 {
				mm.SetMocksWithWindow(setBMocks, nil, models.BaseTime, time.Now())
				mm.SetColdCacheOwners(map[string]string{"setB-t1": "test-1"}, []string{"test-1", "test-2"})
			} else {
				mm.SetMocksWithWindow(setAMocks, nil, models.BaseTime, time.Now())
				mm.SetColdCacheOwners(map[string]string{"setA-t1": "test-1"}, []string{"test-1", "test-2"})
			}
			mm.ServeExactTest("test-2", nil)
		}
		stop.Store(true)
		wg.Wait()
		if v := errMsg.Load(); v != nil {
			t.Fatal(v.(string))
		}
	})
}

// TestColdCacheReadPool_PerSetCachesDroppedOnResetAndSetOwners verifies that
// per-set caches (ownedByTest, testStart, byKind, notices) are completely
// dropped on ResetForReplaySession, SetColdCacheOwners (retry cycle & new-set
// staging without reset), and full BaseTime restaging.
func TestColdCacheReadPool_PerSetCachesDroppedOnResetAndSetOwners(t *testing.T) {
	t.Run("retry_cycle_setOwners_drops_ownedByTest_and_testStart", func(t *testing.T) {
		cycle1Mock := coldCacheMock("shared-m1", models.Mongo, 5000*time.Millisecond)
		cycle1Mock.Spec.Metadata["cycle"] = "1"
		cycle2Mock := coldCacheMock("shared-m1", models.Mongo, 1000*time.Millisecond)
		cycle2Mock.Spec.Metadata["cycle"] = "2"

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetMocksWithWindow([]*models.Mock{cycle1Mock}, nil, models.BaseTime, time.Now())
		mm.SetColdCacheOwners(map[string]string{"shared-m1": "test-1"}, []string{"test-1", "test-2"})
		mm.ServeExactTest("test-1", []*models.Mock{cycle1Mock})
		if _, ok := integrations.ColdCacheReadPool(mm, models.Mongo); !ok {
			t.Fatal("cycle 1 ColdCacheReadPool returned false")
		}
		mm.RecordColdCacheRead(models.Mongo, "find on users", "test-1")

		// Calling SetColdCacheOwners alone (before any BaseTime restage) must
		// drop ownedByTest, testStart, byKind, and notices.
		mm.SetColdCacheOwners(map[string]string{"shared-m1": "test-1"}, []string{"test-1", "test-2"})
		mm.exact.coldCache.mu.Lock()
		ownedAlone := len(mm.exact.coldCache.ownedByTest)
		startAlone := len(mm.exact.coldCache.testStart)
		byKindAlone := len(mm.exact.coldCache.byKind)
		mm.exact.coldCache.mu.Unlock()
		if ownedAlone != 0 || startAlone != 0 || byKindAlone != 0 {
			t.Fatalf("SetColdCacheOwners alone left stale maps: ownedByTest=%d testStart=%d byKind=%d", ownedAlone, startAlone, byKindAlone)
		}

		// Cycle 2 restage WITHOUT ResetForReplaySession: update on-disk / staged mock + SetColdCacheOwners.
		mm.SetMocksWithWindow([]*models.Mock{cycle2Mock}, nil, models.BaseTime, time.Now())
		mm.SetColdCacheOwners(map[string]string{"shared-m1": "test-1"}, []string{"test-1", "test-2"})

		mm.exact.coldCache.mu.Lock()
		ownedLen := len(mm.exact.coldCache.ownedByTest)
		startLen := len(mm.exact.coldCache.testStart)
		byKindLen := len(mm.exact.coldCache.byKind)
		mm.exact.coldCache.mu.Unlock()
		if ownedLen != 0 || startLen != 0 || byKindLen != 0 {
			t.Fatalf("SetColdCacheOwners left stale maps: ownedByTest=%d testStart=%d byKind=%d", ownedLen, startLen, byKindLen)
		}
		if len(mm.ColdCacheReadNotices()) != 0 {
			t.Fatalf("SetColdCacheOwners failed to clear notices: %+v", mm.ColdCacheReadNotices())
		}

		mm.ServeExactTest("test-2", nil)
		set2, ok := integrations.ColdCacheReadPool(mm, models.Mongo)
		if !ok || len(set2.Candidates) != 1 {
			t.Fatalf("cycle 2 ColdCacheReadPool = (ok=%v len=%d); want (true, 1)", ok, len(set2.Candidates))
		}
		if got := set2.Candidates[0].Mock.Spec.Metadata["cycle"]; got != "2" {
			t.Fatalf("cycle 1 pointer shadowed cycle 2 mock: cycle=%q; want \"2\"", got)
		}
	})

	t.Run("new_set_without_reset_has_no_cross_set_leak_or_corrupt_pivot", func(t *testing.T) {
		set1T1 := coldCacheMock("set1-only", models.Mongo, 10*time.Second)
		set2T1 := coldCacheMock("set2-t1", models.Mongo, 1*time.Second)
		set2T2 := coldCacheMock("set2-t2", models.Mongo, 2*time.Second)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetMocksWithWindow([]*models.Mock{set1T1}, nil, models.BaseTime, time.Now())
		mm.ServeExactTest("test-1", []*models.Mock{set1T1})
		if _, ok := integrations.ColdCacheReadPool(mm, models.Mongo); !ok {
			t.Fatal("set 1 ColdCacheReadPool returned false")
		}

		// Restage Set 2 via full BaseTime SetMocksWithWindow WITHOUT ResetForReplaySession
		// and WITHOUT SetColdCacheOwners: BaseTime restage alone must drop ownedByTest & testStart.
		mm.SetMocksWithWindow([]*models.Mock{set2T1, set2T2}, nil, models.BaseTime, time.Now())
		mm.exact.coldCache.mu.Lock()
		ownedAfterBase := len(mm.exact.coldCache.ownedByTest)
		startAfterBase := len(mm.exact.coldCache.testStart)
		mm.exact.coldCache.mu.Unlock()
		if ownedAfterBase != 0 || startAfterBase != 0 {
			t.Fatalf("BaseTime restage left ownedByTest=%d testStart=%d; want 0, 0", ownedAfterBase, startAfterBase)
		}

		mm.SetColdCacheOwners(map[string]string{"set2-t1": "test-1", "set2-t2": "test-2"}, nil)
		mm.ServeExactTest("test-1", []*models.Mock{set2T1})
		set, ok := integrations.ColdCacheReadPool(mm, models.Mongo)
		if !ok {
			t.Fatal("set 2 ColdCacheReadPool returned false")
		}
		for _, c := range set.Candidates {
			if c.Mock.Name == "set1-only" {
				t.Fatalf("set 1 mock leaked into set 2 Candidates: %+v", set.Candidates)
			}
		}
		// test-1 at T=1s must have Pivot=0 so set2-t2 (T=2s) is AFTER test-1 (not corrupted by set1's T=10s).
		if set.Pivot != 0 {
			t.Fatalf("set 2 test-1 Pivot=%d; want 0 (set1 testStart leaked)", set.Pivot)
		}
	})

	t.Run("reset_for_replay_session_drops_all_per_set_caches", func(t *testing.T) {
		m1 := coldCacheMock("m1", models.Mongo, 100*time.Millisecond)
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetMocksWithWindow([]*models.Mock{m1}, nil, models.BaseTime, time.Now())
		mm.SetColdCacheOwners(map[string]string{"m1": "test-1"}, []string{"test-1"})
		mm.ServeExactTest("test-1", []*models.Mock{m1})
		_, _ = integrations.ColdCacheReadPool(mm, models.Mongo)
		mm.RecordColdCacheRead(models.Mongo, "find on x", "test-1")

		mm.ResetForReplaySession()

		mm.exact.coldCache.mu.Lock()
		okEmpty := mm.exact.coldCache.ownerByMock == nil &&
			mm.exact.coldCache.testOrder == nil &&
			mm.exact.coldCache.testOrderIdx == nil &&
			mm.exact.coldCache.testStart == nil &&
			mm.exact.coldCache.ownedByTest == nil &&
			mm.exact.coldCache.byKind == nil &&
			mm.exact.coldCache.cacheRev == 0
		mm.exact.coldCache.mu.Unlock()
		if !okEmpty {
			t.Fatal("ResetForReplaySession did not drop all per-set coldCache state")
		}
		mm.exact.coldCache.noticesMu.Lock()
		nEmpty := mm.exact.coldCache.notices == nil && mm.exact.coldCache.distinctNotices == 0
		mm.exact.coldCache.noticesMu.Unlock()
		if !nEmpty {
			t.Fatal("ResetForReplaySession did not drop coldCache notices")
		}
	})
}

// TestColdCacheReadPool_SetScopeMocksExcludesOwnSpentMocks verifies that
// in global-scope SetScopeMocks mode (v == nil && scopeIsOpen()), own-test
// mocks in m.scopeOwned are excluded via SkipNames even after consumption.
func TestColdCacheReadPool_SetScopeMocksExcludesOwnSpentMocks(t *testing.T) {
	bootRec := coldCacheMock("boot-cfg", models.Mongo, 100*time.Millisecond)
	ownRec := coldCacheMock("own-t1", models.Mongo, 1100*time.Millisecond)
	otherRec := coldCacheMock("other-t2", models.Mongo, 2100*time.Millisecond)

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.SetExactMatching(true)
	// Also keep ownRec in the on-disk recorded set so even after DeleteFilteredMock
	// removes it from m.filtered, it remains in Candidates and MUST be skipped via SkipNames.
	mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
		if kind != models.Mongo {
			return nil
		}
		for _, mk := range []*models.Mock{bootRec, ownRec, otherRec} {
			m := mk
			if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
				break
			}
		}
		return nil
	})
	mm.SetScopeMocks([]*models.Mock{ownRec}, []*models.Mock{bootRec, otherRec}, true)

	setBefore, ok := integrations.ColdCacheReadPool(mm, models.Mongo)
	if !ok {
		t.Fatal("expected ColdCacheReadPool ok=true while SetScopeMocks is open")
	}
	if _, skipped := setBefore.SkipNames["own-t1"]; !skipped {
		t.Fatalf("expected SkipNames to contain own-t1, got %v", setBefore.SkipNames)
	}
	revBefore := setBefore.Rev

	// Spend ownRec; an extra READ must NOT resurrect own-t1 via ColdCacheReadPool.
	if !mm.DeleteFilteredMock(*ownRec) {
		t.Fatal("failed to consume own-t1")
	}
	setAfter, ok := integrations.ColdCacheReadPool(mm, models.Mongo)
	if !ok {
		t.Fatal("expected ColdCacheReadPool ok=true after spending own mock")
	}
	if setAfter.Rev != revBefore {
		t.Fatalf("Rev mutated on consume: %d -> %d", revBefore, setAfter.Rev)
	}
	var visited []string
	ownIdx := -1
	for _, c := range setAfter.Candidates {
		if c.Mock.Name == "own-t1" {
			ownIdx = c.Index
		}
	}
	setAfter.ForEachOrdered(func(c integrations.ColdCacheCandidate) bool {
		visited = append(visited, c.Mock.Name)
		return true
	})
	for _, n := range visited {
		if n == "own-t1" {
			t.Fatalf("spent own-test mock own-t1 leaked in SetScopeMocks mode: visited=%v", visited)
		}
	}
	if ownIdx >= 0 {
		if win := setAfter.PickWinner([]int{ownIdx}); win != -1 {
			t.Fatalf("PickWinner resurrected spent own-t1 (idx=%d): got %d", ownIdx, win)
		}
	}
	if len(visited) != 2 {
		t.Fatalf("expected boot-cfg and other-t2 to remain eligible, got %v", visited)
	}

	// Closing global scope must fail closed.
	mm.SetScopeMocks(nil, []*models.Mock{bootRec, otherRec}, false)
	if _, ok := integrations.ColdCacheReadPool(mm, models.Mongo); ok {
		t.Fatal("ColdCacheReadPool must return ok=false after SetScopeMocks(open=false)")
	}
}

// TestColdCacheReadPool_NoticeCardinalityCapAndOverflow verifies that
// RecordColdCacheRead caps distinct (kind, callShape) keys at
// maxColdCacheNoticeKeys, keeps incrementing existing keys, and folds overflow
// keys into one per-kind summary entry.
func TestColdCacheReadPool_NoticeCardinalityCapAndOverflow(t *testing.T) {
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()

	for i := 0; i < maxColdCacheNoticeKeys; i++ {
		shape := fmt.Sprintf("find on coll_%04d", i)
		if !mm.RecordColdCacheRead(models.Mongo, shape, "test-1") {
			t.Fatalf("key %d within cap must return first=true", i)
		}
	}
	// Existing key still increments its count without tripping overflow.
	if mm.RecordColdCacheRead(models.Mongo, "find on coll_0000", "test-1") {
		t.Fatal("existing key must return first=false")
	}
	if mm.RecordColdCacheRead(models.Mongo, "find on coll_0000", "test-1") {
		t.Fatal("existing key second repeat must return first=false")
	}
	// Overflow keys for Mongo (50) and Postgres (10) fold into per-kind summary entries.
	for i := 0; i < 50; i++ {
		if mm.RecordColdCacheRead(models.Mongo, fmt.Sprintf("overflow_mongo_%d", i), "test-2") {
			t.Fatalf("overflow mongo key %d must return first=false", i)
		}
	}
	for i := 0; i < 10; i++ {
		if mm.RecordColdCacheRead(models.Postgres, fmt.Sprintf("overflow_pg_%d", i), "test-3") {
			t.Fatalf("overflow postgres key %d must return first=false", i)
		}
	}

	notices := mm.ColdCacheReadNotices()
	if len(notices) != maxColdCacheNoticeKeys+2 {
		t.Fatalf("notices len=%d; want %d (cap + 2 per-kind overflow summaries)", len(notices), maxColdCacheNoticeKeys+2)
	}
	var coll0Count, mongoOverflow, pgOverflow int
	for _, n := range notices {
		switch {
		case n.Kind == models.Mongo && n.CallShape == "find on coll_0000":
			coll0Count = n.Count
		case n.Kind == models.Mongo && n.CallShape == coldCacheNoticeOverflowShape:
			mongoOverflow = n.Count
		case n.Kind == models.Postgres && n.CallShape == coldCacheNoticeOverflowShape:
			pgOverflow = n.Count
		}
	}
	if coll0Count != 3 {
		t.Fatalf("existing key coll_0000 Count=%d; want 3", coll0Count)
	}
	if mongoOverflow != 50 {
		t.Fatalf("Mongo overflow Count=%d; want 50", mongoOverflow)
	}
	if pgOverflow != 10 {
		t.Fatalf("Postgres overflow Count=%d; want 10", pgOverflow)
	}

	// SetColdCacheOwners must reset both notices and the distinct cap counter.
	mm.SetColdCacheOwners(nil, nil)
	if !mm.RecordColdCacheRead(models.Mongo, "fresh_after_reset", "test-1") {
		t.Fatal("expected cap counter to reset after SetColdCacheOwners")
	}
}

// TestColdCacheReadPool_RetiredWorkerNoticesPreservedAndSorted verifies that
// StopServingInstance preserves a retired worker's ColdCacheReadNotices in
// Proxy.ColdCacheReadNotices(), merges workers in deterministic sorted ID
// order, and clears retired notices on SetColdCacheOwners / endInstances.
func TestColdCacheReadPool_RetiredWorkerNoticesPreservedAndSorted(t *testing.T) {
	p := &Proxy{logger: zap.NewNop()}
	run := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(run.Close)
	p.mockManager = run
	run.ResetForReplaySession()

	// Start workers in non-sorted order: 103, 101, 102.
	for _, id := range []uint32{103, 101, 102} {
		if _, err := p.ServeInstance(id); err != nil {
			t.Fatalf("ServeInstance(%d): %v", id, err)
		}
	}
	t.Cleanup(p.endInstances)

	p.instances.mu.RLock()
	wm101 := p.instances.mgrs[101]
	wm102 := p.instances.mgrs[102]
	wm103 := p.instances.mgrs[103]
	p.instances.mu.RUnlock()

	run.RecordColdCacheRead(models.Mongo, "find on run_only", "test-run")
	wm101.RecordColdCacheRead(models.Mongo, "find on retired_101", "test-101")
	wm101.RecordColdCacheRead(models.Mongo, "find on shared_active", "test-101")
	wm102.RecordColdCacheRead(models.Mongo, "find on shared_workers", "test-102")
	wm103.RecordColdCacheRead(models.Mongo, "find on shared_workers", "test-103")
	wm103.RecordColdCacheRead(models.Mongo, "find on retired_103", "test-103")

	// Retire worker 101 BEFORE reading Proxy.ColdCacheReadNotices.
	if err := p.StopServingInstance(101); err != nil {
		t.Fatalf("StopServingInstance(101): %v", err)
	}

	// Query repeatedly to verify deterministic worker-ID merge order (102 before 103).
	for iter := 0; iter < 20; iter++ {
		notices, err := p.ColdCacheReadNotices()
		if err != nil {
			t.Fatalf("ColdCacheReadNotices iter %d: %v", iter, err)
		}
		byShape := make(map[string]models.ColdCacheReadNotice, len(notices))
		for _, n := range notices {
			byShape[n.CallShape] = n
		}
		if len(byShape) != 5 {
			t.Fatalf("iter %d: got %d notices (%+v); want 5", iter, len(byShape), notices)
		}
		if byShape["find on retired_101"].Count != 1 || byShape["find on retired_101"].OwnerTest != "test-101" {
			t.Fatalf("retired worker 101 notice lost: %+v", byShape["find on retired_101"])
		}
		if byShape["find on shared_workers"].Count != 2 || byShape["find on shared_workers"].OwnerTest != "test-102" {
			t.Fatalf("iter %d: non-deterministic active worker merge: %+v; want OwnerTest=test-102 Count=2", iter, byShape["find on shared_workers"])
		}
	}

	// Retire worker 103 as well and verify its notice stays preserved too.
	if err := p.StopServingInstance(103); err != nil {
		t.Fatalf("StopServingInstance(103): %v", err)
	}
	noticesAfter103, err := p.ColdCacheReadNotices()
	if err != nil {
		t.Fatalf("ColdCacheReadNotices after 103 retired: %v", err)
	}
	found103 := false
	for _, n := range noticesAfter103 {
		if n.CallShape == "find on retired_103" && n.Count == 1 {
			found103 = true
		}
	}
	if !found103 {
		t.Fatalf("retired worker 103 notice lost after StopServingInstance: %+v", noticesAfter103)
	}

	// SetColdCacheOwners must clear retired + active notices.
	if err := p.SetColdCacheOwners(nil, nil); err != nil {
		t.Fatalf("SetColdCacheOwners: %v", err)
	}
	if cleared, err := p.ColdCacheReadNotices(); err != nil || len(cleared) != 0 {
		t.Fatalf("SetColdCacheOwners did not clear retired notices: err=%v notices=%+v", err, cleared)
	}

	// Verify endInstances also clears retired notices.
	wm102.RecordColdCacheRead(models.Mongo, "find on wm102_late", "test-102")
	if err := p.StopServingInstance(102); err != nil {
		t.Fatalf("StopServingInstance(102): %v", err)
	}
	if got, _ := p.ColdCacheReadNotices(); len(got) != 1 {
		t.Fatalf("expected 1 retired notice from 102, got %+v", got)
	}
	p.endInstances()
	if got, _ := p.ColdCacheReadNotices(); len(got) != 0 {
		t.Fatalf("endInstances did not clear retired notices: %+v", got)
	}
}

// TestColdCacheReadPool_OpenTestOwnedNonAliasedSkipNamesUnnamedAndRoundScope
// verifies atomic OpenTestOwned snapshots, non-aliased SkipNames across all
// read paths, OwnerTest retention for unnamed mocks, and roundScope
// (ServingFor) forwarding.
func TestColdCacheReadPool_OpenTestOwnedNonAliasedSkipNamesUnnamedAndRoundScope(t *testing.T) {
	t.Run("non_aliased_skip_names_across_worker_allow_live_and_scope", func(t *testing.T) {
		bootRec := coldCacheMock("boot-1", models.Mongo, 100*time.Millisecond)
		t1Rec := coldCacheMock("t1-rec", models.Mongo, 1100*time.Millisecond)
		t2Rec := coldCacheMock("t2-rec", models.Mongo, 2100*time.Millisecond)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.SetExactMatching(true)
		mm.SetScopedSuite(true)
		mm.SetMocksWithWindow([]*models.Mock{bootRec, t1Rec, t2Rec}, nil, models.BaseTime, time.Now())

		// Worker-allow SkipNames must not alias p.workerScope[pid].allow.
		p := &Proxy{}
		p.SetMappedUniverse([]string{"t1-rec", "t2-rec"})
		p.SetWorkerScope(6001, []string{"t1-rec"})
		scopedSrc := &scopedMockDb{MockMemDb: mm, src: p, chain: []uint32{6001}, born: p.scopeSeq}
		s1, ok := integrations.ColdCacheReadPool(scopedSrc, models.Mongo)
		if !ok {
			t.Fatal("scopedSrc ColdCacheReadPool returned false")
		}
		delete(s1.SkipNames, "t1-rec")
		s1.SkipNames["boot-1"] = struct{}{}

		s2, ok := integrations.ColdCacheReadPool(scopedSrc, models.Mongo)
		if !ok {
			t.Fatal("scopedSrc second ColdCacheReadPool returned false")
		}
		if _, hasT1 := s2.SkipNames["t1-rec"]; !hasT1 {
			t.Fatalf("mutating returned SkipNames corrupted Proxy.workerScope.allow: %v", s2.SkipNames)
		}
		if _, hasBoot := s2.SkipNames["boot-1"]; hasBoot {
			t.Fatalf("mutating returned SkipNames injected boot-1 into Proxy.workerScope.allow: %v", s2.SkipNames)
		}

		// Live OpenTestOwned SkipNames must not alias starts.Default.
		starts.Default.Reset()
		t.Cleanup(starts.Default.Reset)
		starts.Default.SetTable("/suite", map[string]models.SetTable{
			"set-1": {Tests: map[string][]models.Owned{
				"test-1": {{Name: "t1-rec"}},
			}},
		})
		starts.Default.Begin(6002, "test-1", "/suite/set-1", false, time.Now())
		scopedLive := &scopedMockDb{MockMemDb: mm, pid: 6002, live: true}
		l1, ok := integrations.ColdCacheReadPool(scopedLive, models.Mongo)
		if !ok {
			t.Fatal("scopedLive ColdCacheReadPool returned false")
		}
		delete(l1.SkipNames, "t1-rec")
		l2, ok := integrations.ColdCacheReadPool(scopedLive, models.Mongo)
		if !ok {
			t.Fatal("scopedLive second ColdCacheReadPool returned false")
		}
		if _, hasT1 := l2.SkipNames["t1-rec"]; !hasT1 {
			t.Fatalf("mutating live SkipNames corrupted starts.Default: %v", l2.SkipNames)
		}
		starts.Default.End(6002, "test-1", false, time.Now())

		// SetScopeMocks SkipNames must not alias m.scopeOwned.
		mm.SetScopeMocks([]*models.Mock{t1Rec}, []*models.Mock{bootRec, t2Rec}, true)
		g1, ok := integrations.ColdCacheReadPool(mm, models.Mongo)
		if !ok {
			t.Fatal("SetScopeMocks ColdCacheReadPool returned false")
		}
		delete(g1.SkipNames, "t1-rec")
		g2, ok := integrations.ColdCacheReadPool(mm, models.Mongo)
		if !ok {
			t.Fatal("SetScopeMocks second ColdCacheReadPool returned false")
		}
		if _, hasT1 := g2.SkipNames["t1-rec"]; !hasT1 {
			t.Fatalf("mutating SetScopeMocks SkipNames corrupted m.scopeOwned: %v", g2.SkipNames)
		}
	})

	t.Run("unnamed_mocks_preserve_owner_test", func(t *testing.T) {
		unnamedT1 := coldCacheMock("", models.Mongo, 1100*time.Millisecond)
		unnamedT1.Spec.Metadata["tag"] = "from-t1"
		unnamedT2 := coldCacheMock("", models.Mongo, 2100*time.Millisecond)
		unnamedT2.Spec.Metadata["tag"] = "from-t2"

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, time.Now())

		// Open test-1 with unnamed mock, populate cache, then open test-2 with another unnamed mock.
		mm.ServeExactTest("test-1", []*models.Mock{unnamedT1})
		if _, ok := integrations.ColdCacheReadPool(mm, models.Mongo); !ok {
			t.Fatal("test-1 ColdCacheReadPool returned false")
		}
		mm.ServeExactTest("test-2", []*models.Mock{unnamedT2})
		set2, ok := integrations.ColdCacheReadPool(mm, models.Mongo)
		if !ok {
			t.Fatal("test-2 ColdCacheReadPool returned false")
		}
		var visited []string
		set2.ForEachOrdered(func(c integrations.ColdCacheCandidate) bool {
			visited = append(visited, c.Mock.Spec.Metadata["tag"]+":"+c.OwnerTest)
			return true
		})
		if fmt.Sprint(visited) != "[from-t1:test-1]" {
			t.Fatalf("unnamed mocks in test-2 visited=%v; want [from-t1:test-1] (own unnamed mock skipped, prior unnamed preserves OwnerTest)", visited)
		}
	})

	t.Run("roundScope_ServingFor_forwarding", func(t *testing.T) {
		bootRec := coldCacheMock("boot-1", models.Mongo, 100*time.Millisecond)
		t1Rec := coldCacheMock("t1-rec", models.Mongo, 1100*time.Millisecond)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetMocksWithWindow([]*models.Mock{bootRec, t1Rec}, nil, models.BaseTime, time.Now())
		mm.SetColdCacheOwners(map[string]string{"t1-rec": "test-1"}, []string{"test-1"})
		mm.ServeExactTest("test-1", []*models.Mock{t1Rec})

		rs := mm.ServingFor(nil)
		setRS, ok := integrations.ColdCacheReadPool(rs, models.Mongo)
		if !ok || setRS.OpenTest != "test-1" || setRS.Rev == 0 {
			t.Fatalf("roundScope ColdCacheReadPool = (ok=%v open=%q rev=%d); want (true, test-1, >0)", ok, setRS.OpenTest, setRS.Rev)
		}
		if !integrations.RecordColdCacheRead(rs, models.Mongo, "find via roundScope", "") {
			t.Fatal("roundScope RecordColdCacheRead first call must return true")
		}

		// heldScope.ServingFor and scopedMockDb.ServingFor must also forward cleanly.
		call := mm.MarkCallRound()
		held, _ := mm.HoldToRound(call)
		heldServing := held.(integrations.ServeTeller).ServingFor(nil)
		setHS, ok := integrations.ColdCacheReadPool(heldServing, models.Mongo)
		if !ok || setHS.Rev != setRS.Rev {
			t.Fatalf("heldScope.ServingFor ColdCacheReadPool = (ok=%v rev=%d); want (true, %d)", ok, setHS.Rev, setRS.Rev)
		}

		scoped := &scopedMockDb{MockMemDb: mm}
		scopedServing := scoped.ServingFor(nil)
		setSS, ok := integrations.ColdCacheReadPool(scopedServing, models.Mongo)
		if !ok || setSS.Rev != setRS.Rev {
			t.Fatalf("scopedMockDb.ServingFor ColdCacheReadPool = (ok=%v rev=%d); want (true, %d)", ok, setSS.Rev, setRS.Rev)
		}
		if notices := mm.ColdCacheReadNotices(); len(notices) != 1 || notices[0].CallShape != "find via roundScope" {
			t.Fatalf("roundScope notice not recorded on MockManager: %+v", notices)
		}
	})
}
