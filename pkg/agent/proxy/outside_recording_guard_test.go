package proxy

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestAllowOutsideRecordingChangedValue_RealMockManagerAndWrappers(t *testing.T) {
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	mk := func(name string, at time.Time, lt models.Lifetime) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.PostgresV3,
			Name:    name,
			Spec: models.MockSpec{
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime:   lt,
				IsFiltered: lt == models.LifetimePerTest,
			},
		}
	}

	t1Start, t1End := base.Add(10*time.Second), base.Add(12*time.Second)
	t2Start, t2End := base.Add(20*time.Second), base.Add(22*time.Second)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: t1Start, End: t1End},
		{TestCase: "test-2", Start: t2Start, End: t2End},
	}

	mBootSession := mk("mock-boot-session", base.Add(time.Second), models.LifetimeSession)
	mBootPerTest := mk("mock-boot-pertest", base.Add(2*time.Second), models.LifetimePerTest)
	mT1Own := mk("mock-t1-own", t1Start.Add(200*time.Millisecond), models.LifetimePerTest)
	mGapAfterFirst := mk("mock-gap-after-t1", t1End.Add(2*time.Second), models.LifetimePerTest)
	mWorker := mk("mock-worker-bg", t1End.Add(3*time.Second), models.LifetimePerTest)
	mT2Own := mk("mock-t2-own", t2Start.Add(200*time.Millisecond), models.LifetimePerTest)

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow(
		[]*models.Mock{mBootPerTest, mT1Own, mGapAfterFirst, mWorker, mT2Own},
		[]*models.Mock{mBootSession},
		models.BaseTime,
		base.Add(time.Hour),
	)
	mm.SeedRecordedWindows(windows)
	mm.SetColdCacheOwners(map[string]string{
		mT1Own.Name: "test-1",
		mT2Own.Name: "test-2",
	}, []string{"test-1", "test-2"}, []string{mWorker.Name}, false)
	mm.ServeExactWorker([]string{mWorker.Name})

	// 1. Outside any test (app start): outside-recording guard does NOT block
	// unclear changed values.
	mm.ServeExactPool(models.PoolKeyNone, []string{mBootSession.Name, mBootPerTest.Name, mGapAfterFirst.Name})
	bootCall := mm.MarkCallRound()
	bootHeld, _ := mm.HoldToRound(bootCall)
	for _, cand := range []*models.Mock{mBootSession, mBootPerTest, mGapAfterFirst, mWorker} {
		if !integrations.AllowOutsideRecordingChangedValue(bootHeld, cand, dynamicval.VerdictUnclear, false, false) {
			t.Fatalf("outside-test call blocked on %s", cand.Name)
		}
	}

	// 2. Active PreSend for test-1 (request not sent yet -> still outside test):
	// outside-recording guard does NOT block until test-1 is released.
	mm.ServeExactTestPreSend("test-1", []*models.Mock{mT1Own}, nil, false, nil, nil)
	preCall := mm.MarkCallRound()
	preHeld, _ := mm.HoldToRound(preCall)
	if !integrations.AllowOutsideRecordingChangedValue(preHeld, mBootSession, dynamicval.VerdictUnclear, false, false) {
		t.Fatalf("pre-send call (outside test) blocked on %s", mBootSession.Name)
	}

	// 3. Release test-1 (call INSIDE test-1):
	// - Every recording from outside every test (before first test, after first
	//   test, session, per-test gap, worker scope) MUST be refused on
	//   VerdictUnclear and VerdictDifferent when unmarked.
	// - VerdictAppMinted (proven clock/app-made) and markedNoise=true MUST be
	//   allowed even on outside recordings.
	// - test-1's own recording and test-2's owned recording are NOT outside-
	//   every-test recordings (guard returns true; mapped-owner guard handles
	//   neighbour-owned recordings).
	notBefore := time.Now()
	mm.ReleaseExactTest("test-1", notBefore)
	for time.Now().Before(notBefore.Add(time.Microsecond)) {
		time.Sleep(time.Microsecond)
	}
	inCall := mm.MarkCallRound()
	inHeld, _ := mm.HoldToRound(inCall)
	inScoped := &scopedMockDb{MockMemDb: inHeld}

	for _, dbCase := range []struct {
		label string
		db    integrations.MockMemDb
	}{
		{"MockManager", mm},
		{"heldScope", inHeld},
		{"scopedMockDb", inScoped},
	} {
		t.Run(dbCase.label, func(t *testing.T) {
			for _, outsideCand := range []*models.Mock{mBootSession, mBootPerTest, mGapAfterFirst, mWorker} {
				if integrations.AllowOutsideRecordingChangedValue(dbCase.db, outsideCand, dynamicval.VerdictUnclear, false, false) {
					t.Fatalf("%s: in-test read unclear changed value allowed on outside recording %s", dbCase.label, outsideCand.Name)
				}
				if integrations.AllowOutsideRecordingChangedValue(dbCase.db, outsideCand, dynamicval.VerdictDifferent, false, false) {
					t.Fatalf("%s: in-test read different value allowed on outside recording %s", dbCase.label, outsideCand.Name)
				}
				if !integrations.AllowOutsideRecordingChangedValue(dbCase.db, outsideCand, dynamicval.VerdictAppMinted, false, false) {
					t.Fatalf("%s: in-test read VerdictAppMinted refused on outside recording %s", dbCase.label, outsideCand.Name)
				}
				if !integrations.AllowOutsideRecordingChangedValue(dbCase.db, outsideCand, dynamicval.VerdictUnclear, true, false) {
					t.Fatalf("%s: in-test read markedNoise refused on outside recording %s", dbCase.label, outsideCand.Name)
				}
				if integrations.AllowOutsideRecordingChangedValue(dbCase.db, outsideCand, dynamicval.VerdictUnclear, false, true) {
					t.Fatalf("%s: in-test PG write default policy allowed on outside recording %s", dbCase.label, outsideCand.Name)
				}
				if !integrations.AllowOutsideRecordingChangedValue(dbCase.db, outsideCand, dynamicval.VerdictUnclear, false, true, integrations.OutsideRecordingWriteAllow) {
					t.Fatalf("%s: in-test write with explicit allow override refused on outside recording %s", dbCase.label, outsideCand.Name)
				}
			}
			for _, testOwned := range []*models.Mock{mT1Own, mT2Own} {
				if !integrations.AllowOutsideRecordingChangedValue(dbCase.db, testOwned, dynamicval.VerdictUnclear, false, false) {
					t.Fatalf("%s: outside-recording guard wrongly blocked test-owned recording %s", dbCase.label, testOwned.Name)
				}
			}
		})
	}
}

func TestAllowOutsideRecordingChangedValue_WindowScheduleFallbackAndWorkerScope(t *testing.T) {
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	mk := func(name string, at time.Time, lt models.Lifetime) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    name,
			Spec: models.MockSpec{
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime:   lt,
				IsFiltered: lt == models.LifetimePerTest,
			},
		}
	}

	t1Start, t1End := base.Add(10*time.Second), base.Add(12*time.Second)
	mBefore := mk("mock-before-first", base.Add(time.Second), models.LifetimePerTest)
	mOwn := mk("mock-t1-own", t1Start.Add(100*time.Millisecond), models.LifetimePerTest)
	mGapAfter := mk("mock-gap-after", t1End.Add(500*time.Millisecond), models.LifetimePerTest)

	// WindowSchedule-only fallback (no SetColdCacheOwners, no SetPoolTests).
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow([]*models.Mock{mBefore, mOwn, mGapAfter}, nil, models.BaseTime, base.Add(time.Hour))
	mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: t1Start, End: t1End}})
	mm.ServeExactTest("test-1", []*models.Mock{mOwn})

	call := mm.MarkCallRound()
	held, _ := mm.HoldToRound(call)
	if integrations.AllowOutsideRecordingChangedValue(held, mBefore, dynamicval.VerdictUnclear, false, false) {
		t.Fatalf("window fallback allowed unclear value on pre-first-test recording")
	}
	if integrations.AllowOutsideRecordingChangedValue(held, mGapAfter, dynamicval.VerdictUnclear, false, false) {
		t.Fatalf("window fallback allowed unclear value on post-test gap recording")
	}
	if !integrations.AllowOutsideRecordingChangedValue(held, mOwn, dynamicval.VerdictUnclear, false, false) {
		t.Fatalf("window fallback blocked open test's own recording")
	}

	// Per-PID worker scopedMockDb (mock replay with open test scope vs outside scope).
	mm2 := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm2.Close)
	mm2.SetExactMatching(true)
	mm2.SetPoolTests(map[string][]string{"test-1": {mOwn.Name}})
	mm2.SetPoolNames([]string{mBefore.Name})

	p := New(zap.NewNop(), nil, &config.Config{})
	p.SetMappedUniverse([]string{mOwn.Name})
	const pidOpen, pidOutside uint32 = 42001, 42002
	p.SetWorkerScope(pidOpen, []string{mOwn.Name})

	inWorkerScope := &scopedMockDb{MockMemDb: mm2, src: p, chain: []uint32{pidOpen}}
	outsideWorkerScope := &scopedMockDb{MockMemDb: mm2, src: p, chain: []uint32{pidOutside}}

	if integrations.AllowOutsideRecordingChangedValue(inWorkerScope, mBefore, dynamicval.VerdictUnclear, false, false) {
		t.Fatalf("worker open scope allowed unclear changed value on outside pool recording")
	}
	if !integrations.AllowOutsideRecordingChangedValue(inWorkerScope, mBefore, dynamicval.VerdictAppMinted, false, false) {
		t.Fatalf("worker open scope refused VerdictAppMinted on outside pool recording")
	}
	if !integrations.AllowOutsideRecordingChangedValue(inWorkerScope, mOwn, dynamicval.VerdictUnclear, false, false) {
		t.Fatalf("worker open scope blocked own recording")
	}
	if !integrations.AllowOutsideRecordingChangedValue(outsideWorkerScope, mBefore, dynamicval.VerdictUnclear, false, false) {
		t.Fatalf("worker outside scope blocked outside pool recording")
	}
}

func TestAllowSingleRecordedOutsideValue_RealMockManagerAndWrappers(t *testing.T) {
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	mk := func(name string, at time.Time, lt models.Lifetime) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    name,
			Spec: models.MockSpec{
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime:   lt,
				IsFiltered: lt == models.LifetimePerTest,
			},
		}
	}

	mBootKept := mk("mock-boot-kept", base.Add(time.Second), models.LifetimeSession)
	mBootDel := mk("mock-boot-del", base.Add(2*time.Second), models.LifetimePerTest)
	mT1Own := mk("mock-t1-own", base.Add(10*time.Second), models.LifetimePerTest)
	mGapUnused := mk("mock-gap-unused", base.Add(15*time.Second), models.LifetimeSession)

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow(
		[]*models.Mock{mBootDel, mT1Own},
		[]*models.Mock{mBootKept, mGapUnused},
		models.BaseTime,
		base.Add(time.Hour),
	)

	// 1. Before first test: unused recordings are allowed on MockManager,
	// heldScope, and scopedMockDb.
	mm.ServeExactPool(models.PoolKeyNone, []string{mBootKept.Name, mBootDel.Name, mGapUnused.Name})
	bootCall := mm.MarkCallRound()
	bootHeld, _ := mm.HoldToRound(bootCall)
	bootScoped := &scopedMockDb{MockMemDb: bootHeld}

	for _, tc := range []struct {
		label string
		db    integrations.MockMemDb
	}{
		{"MockManager", mm},
		{"heldScope", bootHeld},
		{"scopedMockDb", bootScoped},
	} {
		if !integrations.AllowSingleRecordedOutsideValue(tc.db, mBootKept) {
			t.Fatalf("%s: before first test refused unused mBootKept", tc.label)
		}
		if !integrations.AllowSingleRecordedOutsideValue(tc.db, mBootDel) {
			t.Fatalf("%s: before first test refused unused mBootDel", tc.label)
		}
	}

	// 2. Before first test, once used via keeping door (MarkMockAsUsed) or
	// delete door (DeleteFilteredMock), the single-recorded-value exception
	// MUST return false.
	if !bootHeld.MarkMockAsUsed(*mBootKept) {
		t.Fatal("setup: MarkMockAsUsed(mBootKept) returned false")
	}
	if !bootHeld.DeleteFilteredMock(*mBootDel) {
		t.Fatal("setup: DeleteFilteredMock(mBootDel) returned false")
	}
	for _, tc := range []struct {
		label string
		db    integrations.MockMemDb
	}{
		{"MockManager", mm},
		{"heldScope", bootHeld},
		{"scopedMockDb", bootScoped},
	} {
		if integrations.AllowSingleRecordedOutsideValue(tc.db, mBootKept) {
			t.Fatalf("%s: allowed already-used (keeping door) mBootKept before first test", tc.label)
		}
		if integrations.AllowSingleRecordedOutsideValue(tc.db, mBootDel) {
			t.Fatalf("%s: allowed already-spent (delete door) mBootDel before first test", tc.label)
		}
		if !integrations.AllowSingleRecordedOutsideValue(tc.db, mGapUnused) {
			t.Fatalf("%s: refused still-unused mGapUnused before first test", tc.label)
		}
	}

	// 3. Inside test-1: MUST return false even on an unused recording.
	mm.ServeExactTest("test-1", []*models.Mock{mT1Own})
	t1Call := mm.MarkCallRound()
	t1Held, _ := mm.HoldToRound(t1Call)
	if integrations.AllowSingleRecordedOutsideValue(t1Held, mGapUnused) {
		t.Fatal("inside test-1 allowed single-recorded-value exception")
	}

	// 4. Ordinary gap after test-1: MUST return false even on an UNUSED
	// recording (no longer before the first test).
	mm.ServeExactPool(models.PoolKeyNone, []string{mBootKept.Name, mGapUnused.Name})
	gapCall := mm.MarkCallRound()
	gapHeld, _ := mm.HoldToRound(gapCall)
	gapScoped := &scopedMockDb{MockMemDb: gapHeld}
	for _, tc := range []struct {
		label string
		db    integrations.MockMemDb
	}{
		{"MockManager", mm},
		{"heldScope", gapHeld},
		{"scopedMockDb", gapScoped},
	} {
		if integrations.AllowSingleRecordedOutsideValue(tc.db, mGapUnused) {
			t.Fatalf("%s: ordinary gap after test-1 allowed single-recorded-value exception on unused mGapUnused", tc.label)
		}
	}
}

func TestAllowOutsideRecordingChangedValueWithKind_RealMockManagerAndWrappers(t *testing.T) {
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	mk := func(name string, kind models.Kind, at time.Time, lt models.Lifetime) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    kind,
			Name:    name,
			Spec: models.MockSpec{
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime:   lt,
				IsFiltered: lt == models.LifetimePerTest,
			},
		}
	}

	mOutside := mk("mock-outside-http", models.HTTP, base.Add(time.Second), models.LifetimeSession)
	mT1Own := mk("mock-t1-own", models.HTTP, base.Add(10*time.Second), models.LifetimePerTest)

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow([]*models.Mock{mT1Own}, []*models.Mock{mOutside}, models.BaseTime, base.Add(time.Hour))
	mm.SetColdCacheOwners(map[string]string{mT1Own.Name: "test-1"}, []string{"test-1"}, []string{mOutside.Name}, false)

	// 1. Before first test: app-start phase leaves UUID reads untouched.
	mm.ServeExactPool(models.PoolKeyNone, []string{mOutside.Name})
	bootCall := mm.MarkCallRound()
	bootHeld, _ := mm.HoldToRound(bootCall)
	bootScoped := &scopedMockDb{MockMemDb: bootHeld}
	for _, tc := range []struct {
		label string
		db    integrations.MockMemDb
	}{
		{"MockManager", mm},
		{"heldScope", bootHeld},
		{"scopedMockDb", bootScoped},
	} {
		if !integrations.AllowOutsideRecordingChangedValueWithKind(tc.db, mOutside, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false) {
			t.Fatalf("%s: before-first-test must leave UUID read untouched", tc.label)
		}
	}

	// 2. Inside test-1: outside recording refuses UUID/ObjectId/token reads,
	// allows KindTimestamp reads, allows status-only UUID writes, and never
	// touches test-1's own recording.
	mm.ServeExactTest("test-1", []*models.Mock{mT1Own})
	t1Call := mm.MarkCallRound()
	t1Held, _ := mm.HoldToRound(t1Call)
	t1Scoped := &scopedMockDb{MockMemDb: t1Held}
	for _, tc := range []struct {
		label string
		db    integrations.MockMemDb
	}{
		{"MockManager", mm},
		{"heldScope", t1Held},
		{"scopedMockDb", t1Scoped},
	} {
		if integrations.AllowOutsideRecordingChangedValueWithKind(tc.db, mOutside, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false) {
			t.Fatalf("%s: in-test read against outside recording must refuse KindUUID", tc.label)
		}
		if integrations.AllowOutsideRecordingChangedValueWithKind(tc.db, mOutside, dynamicval.VerdictAppMinted, dynamicval.KindObjectID, false, false) {
			t.Fatalf("%s: in-test read against outside recording must refuse KindObjectID", tc.label)
		}
		if !integrations.AllowOutsideRecordingChangedValueWithKind(tc.db, mOutside, dynamicval.VerdictAppMinted, dynamicval.KindTimestamp, false, false) {
			t.Fatalf("%s: in-test read against outside recording must keep KindTimestamp allowed", tc.label)
		}
		if !integrations.AllowOutsideRecordingChangedValueWithKind(tc.db, mOutside, dynamicval.VerdictAppMinted, dynamicval.KindUUID, true, false) {
			t.Fatalf("%s: in-test read with markedNoise must stay allowed", tc.label)
		}
		if !integrations.AllowOutsideRecordingChangedValueWithKind(tc.db, mOutside, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, true) {
			t.Fatalf("%s: in-test status-only write must keep KindUUID allowed", tc.label)
		}
		if !integrations.AllowOutsideRecordingChangedValueWithKind(tc.db, mT1Own, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false) {
			t.Fatalf("%s: in-test own recording must stay untouched", tc.label)
		}
	}

	// 3. Gap between tests after test-1: outside recording STILL refuses UUID
	// and token reads, keeps KindTimestamp reads and status-only UUID writes
	// allowed.
	mm.ServeExactPool(models.PoolKeyNone, []string{mOutside.Name})
	gapCall := mm.MarkCallRound()
	gapHeld, _ := mm.HoldToRound(gapCall)
	gapScoped := &scopedMockDb{MockMemDb: gapHeld}
	for _, tc := range []struct {
		label string
		db    integrations.MockMemDb
	}{
		{"MockManager", mm},
		{"heldScope", gapHeld},
		{"scopedMockDb", gapScoped},
	} {
		if integrations.AllowOutsideRecordingChangedValueWithKind(tc.db, mOutside, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false) {
			t.Fatalf("%s: gap read against outside recording must refuse KindUUID", tc.label)
		}
		if integrations.AllowOutsideRecordingChangedValueWithKind(tc.db, mOutside, dynamicval.VerdictAppMinted, dynamicval.KindOpaqueToken, false, false) {
			t.Fatalf("%s: gap read against outside recording must refuse KindOpaqueToken", tc.label)
		}
		if !integrations.AllowOutsideRecordingChangedValueWithKind(tc.db, mOutside, dynamicval.VerdictAppMinted, dynamicval.KindTimestamp, false, false) {
			t.Fatalf("%s: gap read against outside recording must keep KindTimestamp allowed", tc.label)
		}
		if !integrations.AllowOutsideRecordingChangedValueWithKind(tc.db, mOutside, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, true) {
			t.Fatalf("%s: gap status-only write must keep KindUUID allowed", tc.label)
		}
	}
}
