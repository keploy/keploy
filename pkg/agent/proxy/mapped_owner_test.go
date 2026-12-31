package proxy

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestMappedToOtherTest_RealMockManagerWithWorkerNames(t *testing.T) {
	t.Parallel()

	mk := func(name string) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    name,
			Spec: models.MockSpec{
				ReqTimestampMock: time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC),
				ResTimestampMock: time.Date(2026, 12, 26, 10, 0, 0, 1000000, time.UTC),
			},
		}
	}

	m1 := mk("mock-t1")
	m2 := mk("mock-t2")
	mShared := mk("mock-shared")
	wBoot := mk("worker-boot")
	wSkip := mk("worker-skipped")
	wReuse := mk("worker-reusable")
	wRule := mk("worker-rule")
	wCfgOnly := mk("worker-cfg-only")
	pGap := mk("pool-gap")

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)

	all := []*models.Mock{m1, m2, mShared, wBoot, wSkip, wReuse, wRule, wCfgOnly, pGap}
	mm.SetMocksWithWindow(all, nil, models.BaseTime, time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC))

	// Stage explicit mapping-file owners atomically: mock-t1 -> test-1,
	// mock-t2 -> test-2, mock-shared -> test-1 (also listed under test-2).
	owners := map[string]string{
		m1.Name:      "test-1",
		m2.Name:      "test-2",
		mShared.Name: "test-1",
	}
	order := []string{"test-1", "test-2", "test-3"}
	mm.SetColdCacheOwnersWithSource(owners, order, []string{wCfgOnly.Name}, false, true)

	// Install worker-scope names across all worker doors (ServeExactWorker,
	// ServeExactWorkerSkipped, ServeExactWorkerReusable, ServeExactWorkerReusableRules).
	mm.ServeExactWorkerSkipped([]string{wBoot.Name, wSkip.Name}, []string{wSkip.Name})
	mm.ServeExactWorkerReusableRules(
		[]string{wBoot.Name, wSkip.Name, wReuse.Name, wRule.Name},
		[]string{wReuse.Name},
		[]string{wRule.Name},
	)

	// 1. Outside every test (ServeExactPool, boot/gap): no test is open so
	// outside-test rules decide and MappedToOtherTest always returns false.
	mm.ServeExactPool(models.PoolKeyNone, []string{pGap.Name})
	for _, tc := range []struct {
		name string
		want bool
	}{
		{m1.Name, false},
		{m2.Name, false},
		{mShared.Name, false},
		{wBoot.Name, false},
		{wSkip.Name, false},
		{wReuse.Name, false},
		{wRule.Name, false},
		{wCfgOnly.Name, false},
		{pGap.Name, false},
		{"", false},
	} {
		if got := integrations.MappedToOtherTest(mm, tc.name); got != tc.want {
			t.Errorf("outside test MappedToOtherTest(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}

	// 2. Inside test-1 with mock-t2 staged as a shared Concurrent candidate:
	// mock-t2 must still report as mapped to another test (test-2), while
	// mock-t1, mock-shared, worker names, and pool names return false.
	mm.ServeExactTestConcurrent("test-1", []*models.Mock{m1, mShared}, []*models.Mock{m2})
	for _, tc := range []struct {
		name string
		want bool
	}{
		{m1.Name, false},
		{m2.Name, true},
		{mShared.Name, false},
		{wBoot.Name, false},
		{wSkip.Name, false},
		{wReuse.Name, false},
		{wRule.Name, false},
		{wCfgOnly.Name, false},
		{pGap.Name, false},
	} {
		if got := integrations.MappedToOtherTest(mm, tc.name); got != tc.want {
			t.Errorf("in test-1 MappedToOtherTest(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}

	// 3. HoldToRound captures test-1's view; at test begin/end edges within
	// the same set (test-1 -> gap pool -> pre-send test-2 -> released test-2),
	// stagingEpoch does NOT advance so heldScope never falsely refuses calls
	// and stays pinned to test-1's view.
	call := mm.MarkCallRound()
	held, _ := mm.HoldToRound(call)

	// Test-end edge into gap pool: held stays pinned to test-1 (not moved).
	mm.ServeExactPool(models.PoolKeyNone, []string{pGap.Name})
	if integrations.MappedToOtherTest(held, m1.Name) {
		t.Errorf("heldScope(test-1) across pool edge: MappedToOtherTest(%q) = true, want false", m1.Name)
	}
	if !integrations.MappedToOtherTest(held, m2.Name) {
		t.Errorf("heldScope(test-1) across pool edge: MappedToOtherTest(%q) = false, want true", m2.Name)
	}
	if integrations.UnheldWhy(held) != "" {
		t.Errorf("heldScope(test-1) across pool edge unexpectedly refused: %q", integrations.UnheldWhy(held))
	}

	// Pre-send gap for test-2: live bare MockManager reads preSendPool
	// (openTest=""), so no test is open and MappedToOtherTest returns false.
	mm.ServeExactTestPreSend("test-2", []*models.Mock{m2, mShared}, []*models.Mock{m1}, true, nil, []string{pGap.Name})
	if integrations.MappedToOtherTest(mm, m2.Name) {
		t.Errorf("live mm in pre-send(test-2): MappedToOtherTest(%q) = true, want false", m2.Name)
	}
	if integrations.MappedToOtherTest(mm, m1.Name) {
		t.Errorf("live mm in pre-send(test-2): MappedToOtherTest(%q) = true, want false", m1.Name)
	}
	if integrations.MappedToOtherTest(mm, pGap.Name) {
		t.Errorf("live mm in pre-send(test-2): MappedToOtherTest(%q) = true, want false", pGap.Name)
	}
	if integrations.MappedToOtherTest(mm, wBoot.Name) {
		t.Errorf("live mm in pre-send(test-2): MappedToOtherTest(%q) = true, want false", wBoot.Name)
	}

	// Release test-2: live mm now owns m2 and mShared; held stays on test-1.
	mm.ReleaseExactTest("test-2", time.Now().Add(-time.Second))
	if !integrations.MappedToOtherTest(mm, m1.Name) {
		t.Errorf("live mm in test-2: MappedToOtherTest(%q) = false, want true", m1.Name)
	}
	if integrations.MappedToOtherTest(mm, m2.Name) {
		t.Errorf("live mm in test-2: MappedToOtherTest(%q) = true, want false", m2.Name)
	}
	if integrations.MappedToOtherTest(mm, mShared.Name) {
		t.Errorf("live mm in test-2: MappedToOtherTest(%q) = true, want false (owned by test-2 too)", mShared.Name)
	}
	// heldScope stays on test-1's view without false refusal:
	if integrations.MappedToOtherTest(held, m1.Name) {
		t.Errorf("heldScope(test-1): MappedToOtherTest(%q) = true, want false", m1.Name)
	}
	if !integrations.MappedToOtherTest(held, m2.Name) {
		t.Errorf("heldScope(test-1): MappedToOtherTest(%q) = false, want true", m2.Name)
	}
	if integrations.MappedToOtherTest(held, wBoot.Name) {
		t.Errorf("heldScope(test-1): MappedToOtherTest(%q) = true, want false", wBoot.Name)
	}
	if integrations.UnheldWhy(held) != "" {
		t.Errorf("heldScope(test-1) across test-2 edge unexpectedly refused: %q", integrations.UnheldWhy(held))
	}

	// Zero-epoch CallRound on a staged MockManager must not trigger moved()
	// or poison heldScope with restagedWhy.
	zeroHeld, _ := mm.HoldToRound(integrations.CallRound{})
	if integrations.MappedToOtherTest(zeroHeld, m2.Name) {
		t.Errorf("zero-epoch heldScope(test-2): MappedToOtherTest(%q) = true, want false", m2.Name)
	}
	if !integrations.MappedToOtherTest(zeroHeld, m1.Name) {
		t.Errorf("zero-epoch heldScope(test-2): MappedToOtherTest(%q) = false, want true", m1.Name)
	}
	if integrations.UnheldWhy(zeroHeld) != "" {
		t.Errorf("zero-epoch heldScope unexpectedly refused: %q", integrations.UnheldWhy(zeroHeld))
	}

	// 4. Scoped pass-through wrapper forwards cleanly to MockManager.
	passThroughWrap := &scopedMockDb{MockMemDb: mm}
	if !integrations.MappedToOtherTest(passThroughWrap, m1.Name) {
		t.Errorf("scopedMockDb passThrough: MappedToOtherTest(%q) = false, want true", m1.Name)
	}
	if integrations.MappedToOtherTest(passThroughWrap, m2.Name) {
		t.Errorf("scopedMockDb passThrough: MappedToOtherTest(%q) = true, want false", m2.Name)
	}
	if integrations.MappedToOtherTest(passThroughWrap, wBoot.Name) {
		t.Errorf("scopedMockDb passThrough: MappedToOtherTest(%q) = true, want false", wBoot.Name)
	}

	// 5. Set-to-set reset: restaging a second set WITHOUT a mapping file
	// (window-derived ownership) clears fromMappingFile and invalidates
	// heldScope, which fails closed (true) once stagingEpoch moves.
	mm.SetMocksWithWindow(all, nil, models.BaseTime, time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC))
	mm.SetColdCacheOwnersWithSource(owners, order, []string{wCfgOnly.Name}, false, false)
	mm.ServeExactTestConcurrent("test-1", []*models.Mock{m1}, []*models.Mock{m2})
	if integrations.MappedToOtherTest(mm, m2.Name) {
		t.Errorf("window-derived set: MappedToOtherTest(%q) = true, want false", m2.Name)
	}
	if !integrations.MappedToOtherTest(held, m2.Name) {
		t.Errorf("restaged heldScope: MappedToOtherTest(%q) = false, want true (fail closed)", m2.Name)
	}
	if !integrations.MappedToOtherTest(held, m1.Name) {
		t.Errorf("restaged heldScope: MappedToOtherTest(%q) = false, want true (fail closed)", m1.Name)
	}
}

func TestMappedToOtherTest_MockReplayPoolTestsAndScopedWorker(t *testing.T) {
	t.Parallel()

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)

	// Multi-owner mapping table via SetPoolTests (keploy mock replay):
	// mock-shared belongs to both test-1 and test-2; mock-t2 belongs only to test-2.
	mm.SetPoolTests(map[string][]string{
		"test-1": {"mock-t1", "mock-shared"},
		"test-2": {"mock-t2", "mock-shared"},
	})
	mm.ServeExactWorker([]string{"worker-1"})

	// Outside any open test: outside-test rules decide, so always false.
	if integrations.MappedToOtherTest(mm, "mock-t1") {
		t.Errorf("mock-replay outside test: MappedToOtherTest(mock-t1) = true, want false")
	}
	if integrations.MappedToOtherTest(mm, "mock-shared") {
		t.Errorf("mock-replay outside test: MappedToOtherTest(mock-shared) = true, want false")
	}
	if integrations.MappedToOtherTest(mm, "worker-1") {
		t.Errorf("mock-replay outside test: MappedToOtherTest(worker-1) = true, want false")
	}
	if integrations.MappedToOtherTest(mm, "unowned-pool") {
		t.Errorf("mock-replay outside test: MappedToOtherTest(unowned-pool) = true, want false")
	}

	// Open test-2: mock-shared is owned by test-2 too -> false; mock-t1 -> true.
	mm.ServeExactTest("test-2", nil)
	if !integrations.MappedToOtherTest(mm, "mock-t1") {
		t.Errorf("mock-replay in test-2: MappedToOtherTest(mock-t1) = false, want true")
	}
	if integrations.MappedToOtherTest(mm, "mock-t2") {
		t.Errorf("mock-replay in test-2: MappedToOtherTest(mock-t2) = true, want false")
	}
	if integrations.MappedToOtherTest(mm, "mock-shared") {
		t.Errorf("mock-replay in test-2: MappedToOtherTest(mock-shared) = true, want false")
	}
	if integrations.MappedToOtherTest(mm, "worker-1") {
		t.Errorf("mock-replay in test-2: MappedToOtherTest(worker-1) = true, want false")
	}

	// Non-exact scopedMockDb with per-worker allowlist and universe.
	p := &Proxy{}
	p.SetMappedUniverse([]string{"mock-t1", "mock-t2", "mock-shared"})
	p.SetWorkerScope(42, []string{"mock-t1", "mock-shared"})
	mmNonExact := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mmNonExact.Close)
	scoped := &scopedMockDb{
		MockMemDb: mmNonExact,
		src:       p,
		chain:     []uint32{42},
	}
	if integrations.MappedToOtherTest(scoped, "mock-t1") {
		t.Errorf("scoped worker(test-1): MappedToOtherTest(mock-t1) = true, want false")
	}
	if integrations.MappedToOtherTest(scoped, "mock-shared") {
		t.Errorf("scoped worker(test-1): MappedToOtherTest(mock-shared) = true, want false")
	}
	if !integrations.MappedToOtherTest(scoped, "mock-t2") {
		t.Errorf("scoped worker(test-1): MappedToOtherTest(mock-t2) = false, want true")
	}
	if integrations.MappedToOtherTest(scoped, "worker-1") {
		t.Errorf("scoped worker(test-1): MappedToOtherTest(worker-1) = true, want false")
	}

	// SetScopeMocks + SetScopeOpenTest mode (exactView == nil while
	// SetColdCacheOwnersWithSource + SetPoolTests are installed): the open
	// test's own recordings must return false while neighbour recordings
	// return true, and closing the scope flips them back to true.
	mmScope := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mmScope.Close)
	mT1 := &models.Mock{Version: models.GetVersion(), Kind: models.HTTP, Name: "mock-t1"}
	mShared := &models.Mock{Version: models.GetVersion(), Kind: models.HTTP, Name: "mock-shared"}
	mmScope.SetPoolTests(map[string][]string{
		"test-1": {"mock-t1", "mock-shared"},
		"test-2": {"mock-t2", "mock-shared"},
	})
	mmScope.SetColdCacheOwnersWithSource(
		map[string]string{"mock-t1": "test-1", "mock-shared": "test-1", "mock-t2": "test-2"},
		[]string{"test-1", "test-2"},
		[]string{"worker-1"},
		true,
		true,
	)
	mmScope.SetScopeMocks([]*models.Mock{mT1, mShared}, nil, true)
	mmScope.SetScopeOpenTest("test-1")
	if integrations.MappedToOtherTest(mmScope, "mock-t1") {
		t.Errorf("SetScopeMocks(test-1): MappedToOtherTest(mock-t1) = true, want false")
	}
	if integrations.MappedToOtherTest(mmScope, "mock-shared") {
		t.Errorf("SetScopeMocks(test-1): MappedToOtherTest(mock-shared) = true, want false")
	}
	if !integrations.MappedToOtherTest(mmScope, "mock-t2") {
		t.Errorf("SetScopeMocks(test-1): MappedToOtherTest(mock-t2) = false, want true")
	}
	if integrations.MappedToOtherTest(mmScope, "worker-1") {
		t.Errorf("SetScopeMocks(test-1): MappedToOtherTest(worker-1) = true, want false")
	}
	// Closing the scope returns to outside-test: no test is open, so
	// outside-test rules decide and MappedToOtherTest returns false.
	mmScope.SetScopeOpenTest("")
	mmScope.SetScopeMocks(nil, nil, false)
	if integrations.MappedToOtherTest(mmScope, "mock-t1") {
		t.Errorf("SetScopeMocks(closed): MappedToOtherTest(mock-t1) = true, want false")
	}
	if integrations.MappedToOtherTest(mmScope, "mock-t2") {
		t.Errorf("SetScopeMocks(closed): MappedToOtherTest(mock-t2) = true, want false")
	}
}
