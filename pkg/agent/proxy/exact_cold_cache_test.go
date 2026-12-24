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
	win, ok := set.PickWinner(func(m *models.Mock) bool {
		return m.Name == "boot-settings-find" || m.Name == "t1-settings-find"
	})
	if !ok || win.Mock == nil || win.Mock.Name != "boot-settings-find" {
		t.Fatalf("PickWinner = (%+v, %v); want boot-settings-find", win, ok)
	}
	if win.OwnerTest != "" {
		t.Fatalf("startup winner OwnerTest = %q; want empty", win.OwnerTest)
	}
	if mm.MockSpent("boot-settings-find") {
		t.Fatal("ColdCacheReadPool must not spend startup recording")
	}
}
