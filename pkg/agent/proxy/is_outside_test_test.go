package proxy

import (
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/starts"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// plainMockMemDb implements neither IsOutsideTestReader nor OutsideTestPoolReader.
type plainMockMemDb struct {
	integrations.MockMemDb
}

// poolOnlyStub implements OutsideTestPoolReader without IsOutsideTestReader
// so integrations.IsOutsideTest's fallback path is exercised.
type poolOnlyStub struct {
	integrations.MockMemDb
	ok    bool
	armed bool
}

func (p *poolOnlyStub) OutsideTestPool(models.Kind) ([]*models.Mock, []*models.Mock, bool) {
	return nil, nil, p.ok
}

func (p *poolOnlyStub) ExactMatchingArmed() bool { return p.armed }

// assertOutsideFlagParity verifies that integrations.IsOutsideTest(db) matches
// OutsideTestPool(db, kind)'s ok result for every queried kind.
func assertOutsideFlagParity(t *testing.T, label string, db integrations.MockMemDb, want bool) {
	t.Helper()
	got := integrations.IsOutsideTest(db)
	_, _, poolOK := integrations.OutsideTestPool(db, models.HTTP)
	_, _, grpcOK := integrations.OutsideTestPool(db, models.GRPC_EXPORT)
	_, _, allOK := integrations.OutsideTestPool(db, "")
	if got != want {
		t.Fatalf("%s: IsOutsideTest = %v; want %v", label, got, want)
	}
	if got != poolOK || got != grpcOK || got != allOK {
		t.Fatalf("%s: IsOutsideTest (%v) disagreed with OutsideTestPool ok (http=%v, grpc=%v, all=%v)",
			label, got, poolOK, grpcOK, allOK)
	}
}

// recorderShapedHTTPMock builds an HTTP mock with recorder-derived lifetime
// (models.DeriveLifetime) and realistic host/header metadata.
func recorderShapedHTTPMock(name, host, path string, offset time.Duration, session bool) *models.Mock {
	ts := exactT0.Add(offset)
	meta := map[string]string{
		"name": "http",
		"type": "mocks",
	}
	if session {
		meta["type"] = "config"
	}
	mk := &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata:         meta,
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(5 * time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"),
				URL:    "http://" + host + path,
				Header: map[string]string{"Host": host},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Body:       `{"host":"` + host + `"}`,
			},
		},
	}
	mk.DeriveLifetime()
	return mk
}

// TestIsOutsideTest_ParityAcrossAllStoreModesAndWrappers verifies that
// integrations.IsOutsideTest(db) returns the exact same boolean as
// integrations.OutsideTestPool(db, kind)'s ok across nil stores, custom
// OutsideTestPoolReader-only stubs, non-exact managers, exact serving (app
// start, open test, between tests, cleared), heldScope across mid-call test
// opens and restagings, roundScope, unscoped mock replay, global-scoped SDK
// mock replay, multi-worker scopedMockDb (allow mode and live starts mode)
// with two workers and two hosts/scopes, and OwnRepeatRead wrappers.
func TestIsOutsideTest_ParityAcrossAllStoreModesAndWrappers(t *testing.T) {
	t.Run("nil_and_fallback_stubs", func(t *testing.T) {
		assertOutsideFlagParity(t, "nil", nil, false)
		assertOutsideFlagParity(t, "plainMockMemDb", &plainMockMemDb{}, false)
		assertOutsideFlagParity(t, "poolOnlyStub(false)", &poolOnlyStub{ok: false}, false)
		assertOutsideFlagParity(t, "poolOnlyStub(true)", &poolOnlyStub{ok: true}, true)
		// scopedMockDb over a custom OutsideTestPoolReader-only stub:
		// !ExactMatchingArmed -> false; ExactMatchingArmed -> fallback IsOutsideTest(stub).
		assertOutsideFlagParity(t, "scoped(poolOnlyStub,unarmed)", &scopedMockDb{MockMemDb: &poolOnlyStub{ok: true, armed: false}}, false)
		assertOutsideFlagParity(t, "scoped(poolOnlyStub,armed,ok=true)", &scopedMockDb{MockMemDb: &poolOnlyStub{ok: true, armed: true}}, true)
		assertOutsideFlagParity(t, "scoped(poolOnlyStub,armed,ok=false)", &scopedMockDb{MockMemDb: &poolOnlyStub{ok: false, armed: true}}, false)
	})

	t.Run("exact_serving_lifecycle_and_heldScope_and_roundScope", func(t *testing.T) {
		// Two hosts and recorder-derived lifetimes.
		bootA := recorderShapedHTTPMock("boot-host-a", "svc-a.internal", "/health", 100*time.Millisecond, true)
		bootB := recorderShapedHTTPMock("boot-host-b", "svc-b.internal", "/health", 150*time.Millisecond, true)
		t1A := recorderShapedHTTPMock("t1-host-a", "svc-a.internal", "/orders", 2*time.Second, false)
		t2B := recorderShapedHTTPMock("t2-host-b", "svc-b.internal", "/orders", 4*time.Second, false)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedStartupCutoff(exactT0.Add(time.Second))
		mm.SetMocksWithWindow([]*models.Mock{t1A, t2B}, []*models.Mock{bootA, bootB}, models.BaseTime, time.Now())

		// Non-exact (neither ServeExactPool nor SetExactMatching).
		assertOutsideFlagParity(t, "non-exact", mm, false)

		// App start exact pool.
		mm.ServeExactPool(models.PoolKeyNone, []string{"boot-host-a", "boot-host-b"})
		assertOutsideFlagParity(t, "app-start", mm, true)
		assertOutsideFlagParity(t, "app-start/roundScope", mm.ServingFor(nil), true)

		// Pin a heldScope during app start before test-1 opens.
		callOutside := mm.MarkCallRound()
		heldOutside, _ := mm.HoldToRound(callOutside)
		assertOutsideFlagParity(t, "heldOutside/before-test", heldOutside, true)

		// Open test-1: live manager is inside test, pinned heldOutside stays true.
		mm.ServeExactTest("test-1", []*models.Mock{t1A})
		assertOutsideFlagParity(t, "test-1/open", mm, false)
		assertOutsideFlagParity(t, "test-1/roundScope", mm.ServingFor(nil), false)
		assertOutsideFlagParity(t, "heldOutside/while-test-1-open", heldOutside, true)

		// Pin a heldScope inside test-1 and genuinely wrap it with OwnRepeatRead
		// (proven switch pinned + worker scope active so HideBackgroundWhen runs).
		provenswitch.Pin(true)
		t.Cleanup(provenswitch.Unpin)
		mm.ServeExactWorker([]string{"boot-host-a"})
		mm.ServeExactTest("test-1", []*models.Mock{t1A})
		callInside := mm.MarkCallRound()
		heldInside, _ := mm.HoldToRound(callInside)
		ownRepeatInside := integrations.OwnRepeatRead(heldInside, callInside, func() bool { return true })
		if !integrations.OwnRepeat(ownRepeatInside) {
			t.Fatal("OwnRepeatRead did not arm OwnRepeat when worker scope was active")
		}
		assertOutsideFlagParity(t, "heldInside/while-test-1-open", heldInside, false)
		assertOutsideFlagParity(t, "ownRepeatInside/while-test-1-open", ownRepeatInside, false)

		// Close test-1 (between tests): live manager is outside again, pinned heldInside stays false.
		mm.ServeExactPool(models.PoolKeyNone, []string{"boot-host-a", "boot-host-b"})
		assertOutsideFlagParity(t, "between-tests", mm, true)
		assertOutsideFlagParity(t, "heldInside/after-test-1-closed", heldInside, false)
		assertOutsideFlagParity(t, "ownRepeatInside/after-test-1-closed", ownRepeatInside, false)

		// Restage mid-call: heldOutside stays classified as outside (matches OutsideTestPool ok=true).
		mm.SetMocksWithWindow([]*models.Mock{t2B}, []*models.Mock{bootA, bootB}, models.BaseTime, time.Now())
		assertOutsideFlagParity(t, "heldOutside/after-restage", heldOutside, true)

		// Clearing the exact view restores non-exact mode (false).
		mm.exact.view.Store(nil)
		assertOutsideFlagParity(t, "cleared-exact-serving", mm, false)
	})

	t.Run("mock_replay_unscoped_global_and_two_workers_scopedMockDb", func(t *testing.T) {
		bootA := recorderShapedHTTPMock("boot-host-a", "svc-a.internal", "/config", 100*time.Millisecond, true)
		t1A := recorderShapedHTTPMock("t1-host-a", "svc-a.internal", "/items", 2*time.Second, false)
		t2B := recorderShapedHTTPMock("t2-host-b", "svc-b.internal", "/items", 3*time.Second, false)

		p := &Proxy{logger: zap.NewNop()}
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ArmSetFence()
		mm.SetMocksWithWindow([]*models.Mock{t1A, t2B}, []*models.Mock{bootA}, models.BaseTime, time.Now())
		p.setMockManager(mm)
		p.SetExactMatching(true)

		// Unscoped suite (no SDK): false.
		assertOutsideFlagParity(t, "mock-replay/unscoped", mm, false)
		workerA := &scopedMockDb{MockMemDb: mm, src: p, chain: []uint32{5001}}
		workerB := &scopedMockDb{MockMemDb: mm, src: p, chain: []uint32{5002}}
		assertOutsideFlagParity(t, "mock-replay/unscoped/workerA", workerA, false)
		assertOutsideFlagParity(t, "mock-replay/unscoped/workerB", workerB, false)

		// SDK suite via SetMappedUniverse: both workers outside any test -> true.
		p.SetMappedUniverse([]string{"t1-host-a", "t2-host-b"})
		assertOutsideFlagParity(t, "mock-replay/sdk/mm", mm, true)
		assertOutsideFlagParity(t, "mock-replay/sdk/workerA-idle", workerA, true)
		assertOutsideFlagParity(t, "mock-replay/sdk/workerB-idle", workerB, true)

		// Global scope open: both workers and mm -> false.
		mm.SetScopeMocks([]*models.Mock{t1A}, []*models.Mock{bootA}, true)
		assertOutsideFlagParity(t, "mock-replay/global-open/mm", mm, false)
		assertOutsideFlagParity(t, "mock-replay/global-open/workerA", workerA, false)
		assertOutsideFlagParity(t, "mock-replay/global-open/workerB", workerB, false)
		mm.SetScopeMocks([]*models.Mock{t1A}, []*models.Mock{bootA}, false)

		// Worker A opens scope, Worker B stays outside (two workers, independent states).
		p.SetWorkerScope(5001, []string{"t1-host-a"})
		assertOutsideFlagParity(t, "mock-replay/workerA-open/workerA", workerA, false)
		assertOutsideFlagParity(t, "mock-replay/workerA-open/workerB", workerB, true)

		// Worker B also opens scope -> both false.
		p.SetWorkerScope(5002, []string{"t2-host-b"})
		assertOutsideFlagParity(t, "mock-replay/both-open/workerA", workerA, false)
		assertOutsideFlagParity(t, "mock-replay/both-open/workerB", workerB, false)

		// Worker A closes scope -> Worker A true, Worker B still false (order swapped).
		p.ClearWorkerScope(5001)
		assertOutsideFlagParity(t, "mock-replay/workerA-closed/workerA", workerA, true)
		assertOutsideFlagParity(t, "mock-replay/workerA-closed/workerB", workerB, false)

		// Refused worker -> false.
		p.RefuseWorker(5001, "refused test")
		assertOutsideFlagParity(t, "mock-replay/workerA-refused/workerA", workerA, false)
		p.ClearWorkerScope(5001)
		p.ClearWorkerScope(5002)

		// Bare scopedMockDb (!s.live && s.src == nil) honors mm's scopedSuite.
		bareScoped := &scopedMockDb{MockMemDb: mm}
		assertOutsideFlagParity(t, "mock-replay/bare-scoped", bareScoped, true)

		// Direct heldScope on mock-replay (v == nil): Epoch == 0 toggles cleanly
		// across global SetScopeMocks; Epoch != 0 turns false once staging moves.
		heldNoEpoch, _ := mm.HoldToRound(integrations.CallRound{})
		assertOutsideFlagParity(t, "mock-replay/direct-heldScope(Epoch=0)", heldNoEpoch, true)
		mm.SetScopeMocks([]*models.Mock{t1A}, []*models.Mock{bootA}, true)
		assertOutsideFlagParity(t, "mock-replay/direct-heldScope(global-open)", heldNoEpoch, false)
		mm.SetScopeMocks([]*models.Mock{t1A}, []*models.Mock{bootA}, false)
		assertOutsideFlagParity(t, "mock-replay/direct-heldScope(global-closed)", heldNoEpoch, true)
		heldEpoch, _ := mm.HoldToRound(integrations.NewCallRound(mm.StagingEpoch(), nil))
		assertOutsideFlagParity(t, "mock-replay/direct-heldScope(Epoch!=0)", heldEpoch, true)

		// HoldToRound / ServingFor over scopedMockDb preserve true and drop cleanly when a held staging epoch moves.
		wrappedA := workerA.ServingFor(nil)
		assertOutsideFlagParity(t, "mock-replay/ServingFor(workerA)", wrappedA, true)
		heldA, _ := workerA.HoldToRound(integrations.NewCallRound(mm.StagingEpoch(), nil))
		assertOutsideFlagParity(t, "mock-replay/HoldToRound(workerA)", heldA, true)
		mm.SetMocksWithWindow([]*models.Mock{t1A}, []*models.Mock{bootA}, models.BaseTime, time.Now())
		assertOutsideFlagParity(t, "mock-replay/direct-heldScope-restaged", heldEpoch, false)
		assertOutsideFlagParity(t, "mock-replay/HoldToRound(workerA)-restaged", heldA, false)

		// Exact-serving pass-through through scopedMockDb.
		mm.ServeExactPool(models.PoolKeyNone, []string{"boot-host-a"})
		assertOutsideFlagParity(t, "exact-passthrough/pool", workerA, true)
		mm.ServeExactTest("t1", []*models.Mock{t1A})
		assertOutsideFlagParity(t, "exact-passthrough/test", workerA, false)
	})

	t.Run("mock_replay_live_starts_registry_two_workers", func(t *testing.T) {
		starts.Default.Reset()
		t.Cleanup(starts.Default.Reset)

		boot := recorderShapedHTTPMock("boot-live", "svc-a.internal", "/ready", 100*time.Millisecond, true)
		t1 := recorderShapedHTTPMock("t1-live", "svc-a.internal", "/run", 2*time.Second, false)
		t2 := recorderShapedHTTPMock("t2-live", "svc-b.internal", "/run", 3*time.Second, false)

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetMocksWithWindow([]*models.Mock{t1, t2}, []*models.Mock{boot}, models.BaseTime, time.Now())
		mm.SetExactMatching(true)

		now := time.Now()
		starts.Default.SetTable("/app", map[string]models.SetTable{
			"set-1": {Runner: []string{"boot-live"}},
		})
		starts.Default.Begin(7001, "suite-a", "/app", true, now)
		starts.Default.Begin(7002, "suite-b", "/app", true, now)
		liveA := &scopedMockDb{MockMemDb: mm, live: true, pid: 7001}
		liveB := &scopedMockDb{MockMemDb: mm, live: true, pid: 7002}
		liveOther := &scopedMockDb{MockMemDb: mm, live: true, pid: 9999}

		// Before any test begins: SDK table registered -> outside test -> true.
		assertOutsideFlagParity(t, "live/before-begin/A", liveA, true)
		assertOutsideFlagParity(t, "live/before-begin/B", liveB, true)

		// Worker A begins test-1 -> A false; with one test open, idle worker B
		// falls back to that single open test frame (matches OutsideTestPool).
		starts.Default.Begin(7001, "test-1", "/app", false, now.Add(time.Millisecond))
		assertOutsideFlagParity(t, "live/A-open/A", liveA, false)
		assertOutsideFlagParity(t, "live/A-open/B", liveB, false)

		// Worker B also begins test-2 -> A, B, and unattributed PID all false.
		starts.Default.Begin(7002, "test-2", "/app", false, now.Add(2*time.Millisecond))
		assertOutsideFlagParity(t, "live/both-open/A", liveA, false)
		assertOutsideFlagParity(t, "live/both-open/B", liveB, false)
		assertOutsideFlagParity(t, "live/both-open/unattributed", liveOther, false)

		// End both tests -> outside again -> true.
		starts.Default.End(7001, "test-1", false, now.Add(3*time.Millisecond))
		starts.Default.End(7002, "test-2", false, now.Add(4*time.Millisecond))
		assertOutsideFlagParity(t, "live/after-end/A", liveA, true)
		assertOutsideFlagParity(t, "live/after-end/B", liveB, true)

		// External pid == 0 with r.sets != nil: outside when 0 tests open, inside when 1 open.
		liveZero := &scopedMockDb{MockMemDb: mm, live: true, pid: 0}
		assertOutsideFlagParity(t, "live/pid0-no-open", liveZero, true)
		starts.Default.Begin(7001, "test-1", "/app", false, now.Add(5*time.Millisecond))
		assertOutsideFlagParity(t, "live/pid0-one-open", liveZero, false)
		starts.Default.End(7001, "test-1", false, now.Add(6*time.Millisecond))

		// s.live with r.sets == nil and unregistered pid: suiteScoped == false -> false.
		starts.Default.Reset()
		assertOutsideFlagParity(t, "live/no-sets-pid0", liveZero, false)
	})
}

// TestIsOutsideTest_ZeroAllocationsOnPopulatedStore verifies that
// integrations.IsOutsideTest allocates zero objects per call even when the
// store holds hundreds of recordings (unlike OutsideTestPool which builds the
// candidate slice).
func TestIsOutsideTest_ZeroAllocationsOnPopulatedStore(t *testing.T) {
	const poolSize = 200
	filtered := make([]*models.Mock, 0, poolSize)
	unfiltered := make([]*models.Mock, 0, poolSize)
	poolNames := make([]string, 0, poolSize)
	for i := 0; i < poolSize; i++ {
		host := "svc-a.internal"
		if i%2 == 1 {
			host = "svc-b.internal"
		}
		fName := fmt.Sprintf("req-%03d", i)
		uName := fmt.Sprintf("boot-%03d", i)
		filtered = append(filtered, recorderShapedHTTPMock(fName, host, fmt.Sprintf("/items/%d", i), time.Duration(i+200)*time.Millisecond, false))
		unfiltered = append(unfiltered, recorderShapedHTTPMock(uName, host, fmt.Sprintf("/poll/%d", i), time.Duration(i+1)*time.Millisecond, true))
		poolNames = append(poolNames, uName)
	}

	p := &Proxy{logger: zap.NewNop()}
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mm.SeedStartupCutoff(exactT0.Add(time.Second))
	mm.SetMocksWithWindow(filtered, unfiltered, models.BaseTime, time.Now())
	p.setMockManager(mm)

	checkZeroAllocs := func(name string, db integrations.MockMemDb, want bool) {
		t.Helper()
		if got := integrations.IsOutsideTest(db); got != want {
			t.Fatalf("%s: IsOutsideTest = %v; want %v", name, got, want)
		}
		allocs := testing.AllocsPerRun(200, func() {
			if integrations.IsOutsideTest(db) != want {
				panic("unexpected IsOutsideTest result")
			}
		})
		if allocs != 0 {
			t.Fatalf("%s: IsOutsideTest allocated %.1f allocs/op; want 0", name, allocs)
		}
	}

	// Exact serving app-start pool.
	mm.ServeExactPool(models.PoolKeyNone, poolNames)
	checkZeroAllocs("MockManager/app-start", mm, true)
	heldOut, _ := mm.HoldToRound(mm.MarkCallRound())
	checkZeroAllocs("heldScope/app-start", heldOut, true)
	workerView := &scopedMockDb{MockMemDb: mm, src: p, chain: []uint32{8001}}
	checkZeroAllocs("scopedMockDb/exact-passthrough-pool", workerView, true)

	// Exact serving open test.
	mm.ServeExactTest("test-1", filtered[:10])
	checkZeroAllocs("MockManager/open-test", mm, false)
	heldIn, _ := mm.HoldToRound(mm.MarkCallRound())
	checkZeroAllocs("heldScope/open-test", heldIn, false)
	checkZeroAllocs("scopedMockDb/exact-passthrough-test", workerView, false)

	// Exact serving between tests.
	mm.ServeExactPool(models.PoolKeyNone, poolNames)
	checkZeroAllocs("MockManager/between-tests", mm, true)

	// Mock replay with SDK scoping (no exact view).
	mm.exact.view.Store(nil)
	p.SetExactMatching(true)
	p.SetMappedUniverse([]string{"req-000", "req-001"})
	checkZeroAllocs("MockManager/mock-replay-outside", mm, true)
	checkZeroAllocs("scopedMockDb/mock-replay-outside", workerView, true)
	p.SetWorkerScope(8001, []string{"req-000"})
	checkZeroAllocs("scopedMockDb/mock-replay-inside", workerView, false)
	p.ClearWorkerScope(8001)

	// Live starts registry (s.live == true): registered worker PID and pid == 0
	// must allocate zero objects per call.
	starts.Default.Reset()
	t.Cleanup(starts.Default.Reset)
	now := time.Now()
	starts.Default.SetTable("/app", map[string]models.SetTable{"set-1": {Runner: []string{"boot-000"}}})
	starts.Default.Begin(8101, "suite-live", "/app", true, now)
	liveWorker := &scopedMockDb{MockMemDb: mm, live: true, pid: 8101}
	liveZero := &scopedMockDb{MockMemDb: mm, live: true, pid: 0}
	checkZeroAllocs("scopedMockDb/live-worker-outside", liveWorker, true)
	checkZeroAllocs("scopedMockDb/live-pid0-outside", liveZero, true)
	starts.Default.Begin(8101, "test-1", "/app", false, now.Add(time.Millisecond))
	checkZeroAllocs("scopedMockDb/live-worker-inside", liveWorker, false)
	starts.Default.End(8101, "test-1", false, now.Add(2*time.Millisecond))
}
