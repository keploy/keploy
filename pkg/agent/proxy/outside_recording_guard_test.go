package proxy

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/starts"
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

	// 1. Outside any test (app start, before first test): outside-recording
	// guard allows unclear changed values on unused outside recordings.
	mm.ServeExactPool(models.PoolKeyNone, []string{mBootSession.Name, mBootPerTest.Name, mGapAfterFirst.Name})
	bootCall := mm.MarkCallRound()
	bootHeld, _ := mm.HoldToRound(bootCall)
	for _, cand := range []*models.Mock{mBootSession, mBootPerTest, mGapAfterFirst, mWorker} {
		if !integrations.AllowOutsideRecordingChangedValueWithKind(bootHeld, cand, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
			t.Fatalf("outside-test call blocked on %s", cand.Name)
		}
	}

	// 2. Active PreSend for test-1 (request not sent yet -> still outside test):
	// outside-recording guard does NOT block until test-1 is released.
	mm.ServeExactTestPreSend("test-1", []*models.Mock{mT1Own}, nil, false, nil, nil)
	preCall := mm.MarkCallRound()
	preHeld, _ := mm.HoldToRound(preCall)
	if !integrations.AllowOutsideRecordingChangedValueWithKind(preHeld, mBootSession, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatalf("pre-send call (outside test) blocked on %s", mBootSession.Name)
	}

	// 3. Release test-1 (call INSIDE test-1):
	// - Every recording from outside every test (before first test, after first
	//   test, session, per-test gap, worker scope) MUST be refused on
	//   VerdictUnclear, VerdictDifferent, and non-timestamp VerdictAppMinted
	//   reads when unmarked; KindTimestamp and markedNoise=true stay allowed.
	// - test-1's own unused recording is allowed; test-2's recording is another
	//   test's recording and is refused on VerdictUnclear.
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
				if integrations.AllowOutsideRecordingChangedValueWithKind(dbCase.db, outsideCand, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
					t.Fatalf("%s: in-test read unclear changed value allowed on outside recording %s", dbCase.label, outsideCand.Name)
				}
				if integrations.AllowOutsideRecordingChangedValueWithKind(dbCase.db, outsideCand, dynamicval.VerdictDifferent, dynamicval.KindNone, false, false) {
					t.Fatalf("%s: in-test read different value allowed on outside recording %s", dbCase.label, outsideCand.Name)
				}
				if integrations.AllowOutsideRecordingChangedValueWithKind(dbCase.db, outsideCand, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false) {
					t.Fatalf("%s: in-test read app-minted UUID allowed on outside recording %s", dbCase.label, outsideCand.Name)
				}
				if !integrations.AllowOutsideRecordingChangedValueWithKind(dbCase.db, outsideCand, dynamicval.VerdictAppMinted, dynamicval.KindTimestamp, false, false) {
					t.Fatalf("%s: in-test read KindTimestamp refused on outside recording %s", dbCase.label, outsideCand.Name)
				}
				if !integrations.AllowOutsideRecordingChangedValueWithKind(dbCase.db, outsideCand, dynamicval.VerdictUnclear, dynamicval.KindNone, true, false) {
					t.Fatalf("%s: in-test read markedNoise refused on outside recording %s", dbCase.label, outsideCand.Name)
				}
				if integrations.AllowOutsideRecordingChangedValueWithKind(dbCase.db, outsideCand, dynamicval.VerdictUnclear, dynamicval.KindNone, false, true) {
					t.Fatalf("%s: in-test PG write default policy allowed on outside recording %s", dbCase.label, outsideCand.Name)
				}
				if !integrations.AllowOutsideRecordingChangedValueWithKind(dbCase.db, outsideCand, dynamicval.VerdictUnclear, dynamicval.KindNone, false, true, integrations.OutsideRecordingWriteAllow) {
					t.Fatalf("%s: in-test write with explicit allow override refused on outside recording %s", dbCase.label, outsideCand.Name)
				}
			}
			if !integrations.AllowOutsideRecordingChangedValueWithKind(dbCase.db, mT1Own, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
				t.Fatalf("%s: guard wrongly blocked open test's own unused recording %s", dbCase.label, mT1Own.Name)
			}
			if integrations.AllowOutsideRecordingChangedValueWithKind(dbCase.db, mT2Own, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
				t.Fatalf("%s: guard allowed another test's recording %s on VerdictUnclear", dbCase.label, mT2Own.Name)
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
	if integrations.AllowOutsideRecordingChangedValueWithKind(held, mBefore, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatalf("window fallback allowed unclear value on pre-first-test recording")
	}
	if integrations.AllowOutsideRecordingChangedValueWithKind(held, mGapAfter, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatalf("window fallback allowed unclear value on post-test gap recording")
	}
	if !integrations.AllowOutsideRecordingChangedValueWithKind(held, mOwn, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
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

	if integrations.AllowOutsideRecordingChangedValueWithKind(inWorkerScope, mBefore, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatalf("worker open scope allowed unclear changed value on outside pool recording")
	}
	if !integrations.AllowOutsideRecordingChangedValueWithKind(inWorkerScope, mBefore, dynamicval.VerdictAppMinted, dynamicval.KindTimestamp, false, false) {
		t.Fatalf("worker open scope refused KindTimestamp on outside pool recording")
	}
	if integrations.AllowOutsideRecordingChangedValueWithKind(inWorkerScope, mBefore, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false) {
		t.Fatalf("worker open scope allowed app-minted UUID on outside pool recording")
	}
	if !integrations.AllowOutsideRecordingChangedValueWithKind(inWorkerScope, mOwn, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatalf("worker open scope blocked own recording")
	}
	// Once any worker test has begun (SetWorkerScope), an outside worker PID
	// is in the post-first-test phase (BeforeFirstTest() == false) and must
	// refuse changed reads against outside pool recordings.
	if integrations.AllowOutsideRecordingChangedValueWithKind(outsideWorkerScope, mBefore, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatalf("worker outside scope after first test allowed unclear changed read on outside pool recording")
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
		if integrations.AllowOutsideRecordingChangedValueWithKind(tc.db, mOutside, dynamicval.VerdictUnclear, dynamicval.KindNone, false, true) {
			t.Fatalf("%s: gap non-app-minted write against outside recording must refuse VerdictUnclear", tc.label)
		}
		if integrations.AllowOutsideRecordingChangedValueWithKind(tc.db, mOutside, dynamicval.VerdictDifferent, dynamicval.KindNone, false, true) {
			t.Fatalf("%s: gap non-app-minted write against outside recording must refuse VerdictDifferent", tc.label)
		}
		if integrations.AllowOutsideRecordingChangedValueWithKind(tc.db, mOutside, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
			t.Fatalf("%s: gap read against outside recording must refuse VerdictUnclear", tc.label)
		}
		if integrations.AllowOutsideRecordingChangedValueWithKind(tc.db, mOutside, dynamicval.VerdictDifferent, dynamicval.KindNone, false, false) {
			t.Fatalf("%s: gap read against outside recording must refuse VerdictDifferent", tc.label)
		}
	}
}

func TestOutsideRecordingGuard_LiveScopedViewAndPidScopes(t *testing.T) {
	starts.Default.Reset()
	t.Cleanup(starts.Default.Reset)

	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	mk := func(name string, kind models.Kind, lt models.Lifetime) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    kind,
			Name:    name,
			Spec: models.MockSpec{
				ReqTimestampMock: base.Add(time.Second),
				ResTimestampMock: base.Add(2 * time.Second),
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime:   lt,
				IsFiltered: lt == models.LifetimePerTest,
			},
		}
	}

	mBoot := mk("mock-live-boot", models.MySQL, models.LifetimeSession)
	mT1 := mk("mock-live-t1", models.MySQL, models.LifetimePerTest)
	mT2 := mk("mock-live-t2", models.MySQL, models.LifetimePerTest)

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow([]*models.Mock{mT1, mT2}, []*models.Mock{mBoot}, models.BaseTime, base.Add(time.Hour))
	mm.SetExactMatching(true)
	mm.SetScopedSuite(true)
	mm.SetPoolTests(map[string][]string{"test-1": {mT1.Name}, "test-2": {mT2.Name}})
	mm.SetPoolNames([]string{mBoot.Name})

	const workerPID, otherWorkerPID uint32 = 77101, 77102
	starts.Default.Begin(workerPID, "suite", "/app", true, base)

	liveWorker := &scopedMockDb{MockMemDb: mm, pid: workerPID, live: true}
	livePID0 := &scopedMockDb{MockMemDb: mm, pid: 0, live: true}
	liveUnattr := &scopedMockDb{MockMemDb: mm, pid: 99103, live: true}

	// Suite mark only (no non-suite test begun yet): not in open test, still
	// strictly before the first test.
	if liveWorker.InOpenTest() || livePID0.InOpenTest() {
		t.Fatal("suite mark alone must not report InOpenTest")
	}
	if !liveWorker.BeforeFirstTest() || !livePID0.BeforeFirstTest() {
		t.Fatal("suite mark alone must still report BeforeFirstTest")
	}
	if !integrations.AllowSingleRecordedOutsideValue(liveWorker, mBoot) {
		t.Fatal("before first test unused boot recording must be allowed on live view")
	}

	// Worker opens test-1: worker PID AND PID 0 both report InOpenTest=true,
	// BeforeFirstTest=false, and guard refuses outside changed values.
	starts.Default.Begin(workerPID, "test-1", "/app", false, base.Add(time.Second))
	for _, tc := range []struct {
		label string
		db    *scopedMockDb
	}{
		{"workerPID", liveWorker},
		{"pid0", livePID0},
	} {
		if !tc.db.InOpenTest() {
			t.Fatalf("%s: InOpenTest = false while test-1 is open", tc.label)
		}
		if tc.db.BeforeFirstTest() {
			t.Fatalf("%s: BeforeFirstTest = true while test-1 is open", tc.label)
		}
		if integrations.AllowOutsideRecordingChangedValueWithKind(tc.db, mBoot, dynamicval.VerdictDifferent, dynamicval.KindNone, false, false) {
			t.Fatalf("%s: allowed VerdictDifferent on outside recording inside open test", tc.label)
		}
		if integrations.AllowOutsideRecordingChangedValueWithKind(tc.db, mBoot, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false) {
			t.Fatalf("%s: allowed UUID on outside recording inside open test", tc.label)
		}
		if integrations.AllowSingleRecordedOutsideValue(tc.db, mBoot) {
			t.Fatalf("%s: allowed single-value fallback inside open test", tc.label)
		}
	}

	// Two concurrent open tests: unattributed PID also reports InOpenTest=true
	// and refuses outside changed values.
	starts.Default.Begin(otherWorkerPID, "test-2", "/app", false, base.Add(2*time.Second))
	if !liveUnattr.InOpenTest() || liveUnattr.BeforeFirstTest() {
		t.Fatal("two concurrent open tests: unattributed live view must report InOpenTest=true, BeforeFirstTest=false")
	}
	if integrations.AllowOutsideRecordingChangedValueWithKind(liveUnattr, mBoot, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatal("two concurrent open tests: unattributed live view must refuse outside changed value")
	}

	// End both tests: InOpenTest returns false, but BeforeFirstTest MUST stay
	// false in the gap after test-1/test-2!
	starts.Default.End(otherWorkerPID, "test-2", false, base.Add(3*time.Second))
	starts.Default.End(workerPID, "test-1", false, base.Add(4*time.Second))
	if liveWorker.InOpenTest() || livePID0.InOpenTest() {
		t.Fatal("after test End, InOpenTest must return false")
	}
	if liveWorker.BeforeFirstTest() || livePID0.BeforeFirstTest() {
		t.Fatal("in gap after tests ended, BeforeFirstTest must stay false")
	}
	if integrations.AllowSingleRecordedOutsideValue(liveWorker, mBoot) {
		t.Fatal("in gap after tests ended, AllowSingleRecordedOutsideValue must return false")
	}
	if integrations.AllowOutsideRecordingChangedValueWithKind(liveWorker, mBoot, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatal("in gap after tests ended, AllowOutsideRecordingChangedValueWithKind must refuse outside recording")
	}

	// Begin without a PID in a run with marks opens the store's own scope
	// (SetScopeMocks): live view MUST read the wrapped store's open scope.
	mm.SetScopeMocks([]*models.Mock{mT1}, []*models.Mock{mBoot}, true)
	if !liveWorker.InOpenTest() || !livePID0.InOpenTest() {
		t.Fatal("begin without PID (SetScopeMocks open=true) must report InOpenTest=true on live view")
	}
	if integrations.AllowOutsideRecordingChangedValueWithKind(liveWorker, mBoot, dynamicval.VerdictDifferent, dynamicval.KindNone, false, false) {
		t.Fatal("begin without PID (SetScopeMocks open=true) must refuse outside changed value on live view")
	}
	mm.SetScopeMocks([]*models.Mock{mT1}, []*models.Mock{mBoot}, false)
	if liveWorker.InOpenTest() {
		t.Fatal("after SetScopeMocks open=false, InOpenTest must return false")
	}

	// Registered-worker src view: SetWorkerScope flips sticky anyTestBegun so
	// BeforeFirstTest stays false even after ClearWorkerScope, and resets at
	// ClearAllWorkerScopes + ResetForReplaySession.
	mmSrc := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mmSrc.Close)
	mmSrc.SetMocksWithWindow([]*models.Mock{mT1}, []*models.Mock{mBoot}, models.BaseTime, base.Add(time.Hour))
	p := New(zap.NewNop(), nil, &config.Config{})
	p.setMockManager(mmSrc)
	p.SetMappedUniverse([]string{mT1.Name})
	srcView := &scopedMockDb{MockMemDb: mmSrc, src: p, chain: []uint32{workerPID}}

	if !srcView.BeforeFirstTest() {
		t.Fatal("src view before any SetWorkerScope must report BeforeFirstTest=true")
	}
	p.SetWorkerScope(workerPID, []string{mT1.Name})
	if !srcView.InOpenTest() || srcView.BeforeFirstTest() {
		t.Fatal("src view during SetWorkerScope must report InOpenTest=true, BeforeFirstTest=false")
	}
	p.ClearWorkerScope(workerPID)
	if srcView.InOpenTest() || srcView.BeforeFirstTest() {
		t.Fatal("src view after ClearWorkerScope must report InOpenTest=false, BeforeFirstTest=false")
	}
	if integrations.AllowSingleRecordedOutsideValue(srcView, mBoot) {
		t.Fatal("src view in gap after ClearWorkerScope must refuse AllowSingleRecordedOutsideValue")
	}
	// Set boundary reset restores BeforeFirstTest=true for the next set.
	p.ClearAllWorkerScopes()
	mmSrc.ResetForReplaySession()
	if !srcView.BeforeFirstTest() {
		t.Fatal("src view after set boundary reset must report BeforeFirstTest=true")
	}
}

func TestOutsideRecordingGuard_MovedRecordingOwnUsedAndPostgresPerTestGap(t *testing.T) {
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

	// 1. A test's own recording moved in from background or worker counts as
	// the test's own (NOT outside every test).
	mMovedBg := mk("mock-moved-bg", models.PostgresV3, base.Add(time.Second), models.LifetimeSession)
	mMovedWorker := mk("mock-moved-worker", models.PostgresV3, base.Add(2*time.Second), models.LifetimeSession)
	mStillBg := mk("mock-still-bg", models.PostgresV3, base.Add(3*time.Second), models.LifetimeSession)
	// 2. PostgreSQL gap recording carrying lifetime: perTest (mock-2 shape):
	// real MockManager must classify it as outside via InPool/owners/windows
	// even though outsideRecordingByLifetime would see LifetimePerTest.
	mPGGapPerTest := mk("mock-2", models.PostgresV3, base.Add(15*time.Second), models.LifetimePerTest)
	mOwnPG := mk("mock-own-pg", models.PostgresV3, base.Add(10*time.Second), models.LifetimePerTest)
	mOwnHTTP := mk("mock-own-http", models.HTTP, base.Add(10*time.Second), models.LifetimePerTest)

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow(
		[]*models.Mock{mOwnPG, mOwnHTTP, mPGGapPerTest},
		[]*models.Mock{mMovedBg, mMovedWorker, mStillBg},
		models.BaseTime,
		base.Add(time.Hour),
	)
	mm.SetPoolTests(map[string][]string{"test-1": {mOwnPG.Name, mOwnHTTP.Name, mMovedBg.Name, mMovedWorker.Name}})
	mm.SetPoolNames([]string{mPGGapPerTest.Name, mStillBg.Name})
	mm.ServeExactBackground(models.RecordedWithS12Routing, []string{mMovedBg.Name, mStillBg.Name}, nil)
	mm.ServeExactWorker([]string{mMovedWorker.Name})

	// Before first test: unused mPGGapPerTest is outside and allowed; once used
	// via keeping door, PG refuses changed values before first test too.
	mm.ServeExactPool(models.PoolKeyNone, []string{mPGGapPerTest.Name, mStillBg.Name})
	bootCall := mm.MarkCallRound()
	bootHeld, _ := mm.HoldToRound(bootCall)
	if !integrations.IsOutsideEveryTestRecording(bootHeld, mPGGapPerTest) {
		t.Fatal("PostgreSQL lifetime:perTest gap recording mock-2 must be classified as outside")
	}
	if !integrations.AllowOutsideRecordingChangedValueWithKind(bootHeld, mPGGapPerTest, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false) {
		t.Fatal("before first test unused mock-2 must be allowed")
	}
	if !bootHeld.MarkMockAsUsed(*mPGGapPerTest) {
		t.Fatal("setup: MarkMockAsUsed(mock-2) failed")
	}
	if integrations.AllowOutsideRecordingChangedValueWithKind(bootHeld, mPGGapPerTest, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false) {
		t.Fatal("before first test used PG mock-2 must refuse changed-value read")
	}

	// Inside test-1: moved recordings count as own (not outside); mStillBg and
	// mPGGapPerTest (lifetime:perTest) count as outside and are refused.
	mm.ServeExactTest("test-1", []*models.Mock{mOwnPG, mOwnHTTP, mMovedBg, mMovedWorker})
	t1Call := mm.MarkCallRound()
	t1Held, _ := mm.HoldToRound(t1Call)
	for _, moved := range []*models.Mock{mMovedBg, mMovedWorker} {
		if integrations.IsOutsideEveryTestRecording(t1Held, moved) {
			t.Fatalf("moved recording %s must NOT be classified as outside inside test-1", moved.Name)
		}
		if !integrations.AllowOutsideRecordingChangedValueWithKind(t1Held, moved, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
			t.Fatalf("unused moved recording %s must be allowed inside test-1", moved.Name)
		}
	}
	if !integrations.IsOutsideEveryTestRecording(t1Held, mStillBg) {
		t.Fatal("unmoved background recording must remain outside")
	}
	if !integrations.IsOutsideEveryTestRecording(t1Held, mPGGapPerTest) {
		t.Fatal("PostgreSQL lifetime:perTest gap mock-2 must remain outside inside test-1")
	}
	if integrations.AllowOutsideRecordingChangedValueWithKind(t1Held, mPGGapPerTest, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false) {
		t.Fatal("in-test read against PG lifetime:perTest gap mock-2 must refuse UUID")
	}

	// Own recording of test-1: unused PG allowed -> once consumed via
	// MarkMockAsUsed, changed-value read MUST be refused; HTTP/1.1 stays allowed.
	if !integrations.AllowOutsideRecordingChangedValueWithKind(t1Held, mOwnPG, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatal("unused own PG recording must be allowed")
	}
	if !t1Held.MarkMockAsUsed(*mOwnPG) {
		t.Fatal("setup: MarkMockAsUsed(mOwnPG) failed")
	}
	if !t1Held.MarkMockAsUsed(*mOwnHTTP) {
		t.Fatal("setup: MarkMockAsUsed(mOwnHTTP) failed")
	}
	if integrations.AllowOutsideRecordingChangedValueWithKind(t1Held, mOwnPG, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatal("used own PG recording must refuse changed-value read")
	}
	if integrations.AllowOutsideRecordingChangedValueWithKind(t1Held, mOwnPG, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false) {
		t.Fatal("used own PG recording must refuse changed UUID read")
	}
	if integrations.AllowOutsideRecordingChangedValueWithKind(t1Held, mOwnHTTP, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatal("used own HTTP/1.1 recording must refuse U7 -> U11 (VerdictUnclear) read")
	}
	if !integrations.AllowOutsideRecordingChangedValueWithKind(t1Held, mOwnHTTP, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false) {
		t.Fatal("used own HTTP/1.1 recording must allow own new UUID (VerdictAppMinted) read")
	}

	// Ordinary gap after test-1: PostgreSQL lifetime:perTest gap mock-2 MUST
	// be classified as outside and refused on any non-noise, non-timestamp
	// changed value.
	mm.ServeExactPool(models.PoolKeyNone, []string{mPGGapPerTest.Name, mStillBg.Name})
	gapCall := mm.MarkCallRound()
	gapHeld, _ := mm.HoldToRound(gapCall)
	if !integrations.IsOutsideEveryTestRecording(gapHeld, mPGGapPerTest) {
		t.Fatal("in gap after test-1, PG lifetime:perTest mock-2 must be classified as outside")
	}
	if integrations.AllowOutsideRecordingChangedValueWithKind(gapHeld, mPGGapPerTest, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatal("in gap after test-1, PG lifetime:perTest mock-2 must refuse VerdictUnclear")
	}
	if integrations.AllowOutsideRecordingChangedValueWithKind(gapHeld, mPGGapPerTest, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false) {
		t.Fatal("in gap after test-1, PG lifetime:perTest mock-2 must refuse KindUUID")
	}
}

func TestOutsideRecordingGuard_ThreeClassesOtherTestAndHeldCallInGap(t *testing.T) {
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	mk := func(name string, kind models.Kind, at time.Time) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    kind,
			Name:    name,
			Spec: models.MockSpec{
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime:   models.LifetimePerTest,
				IsFiltered: true,
			},
		}
	}

	mT1Own := mk("mock-t1-pg", models.PostgresV3, base.Add(10*time.Second))
	mT1OwnHTTP := mk("mock-t1-http", models.HTTP, base.Add(10*time.Second))
	mT1OwnZK := mk("mock-t1-zk", models.Kind("ZooKeeper"), base.Add(10*time.Second))
	mT2Own := mk("mock-t2-pg", models.PostgresV3, base.Add(20*time.Second))

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow([]*models.Mock{mT1Own, mT1OwnHTTP, mT1OwnZK, mT2Own}, nil, models.BaseTime, base.Add(time.Hour))
	mm.SetColdCacheOwners(map[string]string{
		mT1Own.Name:     "test-1",
		mT1OwnHTTP.Name: "test-1",
		mT1OwnZK.Name:   "test-1",
		mT2Own.Name:     "test-2",
	}, []string{"test-1", "test-2"}, nil, false)

	// Open test-1 and capture a held call that began inside test-1.
	mm.ServeExactTest("test-1", []*models.Mock{mT1Own, mT1OwnHTTP, mT1OwnZK})
	t1Call := mm.MarkCallRound()
	t1Held, _ := mm.HoldToRound(t1Call)

	// (b) Inside test-1, recording owned by test-2: U7 -> U11 read & write refused.
	if integrations.AllowOutsideRecordingChangedValueWithKind(t1Held, mT2Own, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatal("(b) inside test-1: read against test-2 recording must be refused")
	}
	if integrations.AllowOutsideRecordingChangedValueWithKind(t1Held, mT2Own, dynamicval.VerdictUnclear, dynamicval.KindNone, false, true) {
		t.Fatal("(b) inside test-1: non-app-minted write against test-2 recording must be refused")
	}

	// (f) ZooKeeper own unused changed read refused inside test-1; own changed
	// write is answered (matching v3.13.23 15/15 on content changes).
	if integrations.AllowOutsideRecordingChangedValueWithKind(t1Held, mT1OwnZK, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatal("(f) inside test-1: ZooKeeper own unused VerdictUnclear read must be refused")
	}
	if integrations.AllowOutsideRecordingChangedValueWithKind(t1Held, mT1OwnZK, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false) {
		t.Fatal("(f) inside test-1: ZooKeeper own unused UUID read must be refused")
	}
	if !integrations.AllowOutsideRecordingChangedValueWithKind(t1Held, mT1OwnZK, dynamicval.VerdictUnclear, dynamicval.KindNone, false, true) {
		t.Fatal("(f) inside test-1: ZooKeeper own unused changed write must be allowed")
	}

	// (e) HTTP own used: U7 -> U11 refused, own new UUID allowed.
	if !t1Held.MarkMockAsUsed(*mT1OwnHTTP) {
		t.Fatal("setup: MarkMockAsUsed(mT1OwnHTTP) failed")
	}
	if integrations.AllowOutsideRecordingChangedValueWithKind(t1Held, mT1OwnHTTP, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatal("(e) HTTP own used U7 -> U11 must be refused")
	}
	if !integrations.AllowOutsideRecordingChangedValueWithKind(t1Held, mT1OwnHTTP, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false) {
		t.Fatal("(e) HTTP own used own new UUID must be allowed")
	}

	// Move manager to gap after test-1 while t1Held is still in flight.
	mm.ServeExactPool(models.PoolKeyNone, nil)
	gapCall := mm.MarkCallRound()
	gapHeld, _ := mm.HoldToRound(gapCall)

	// (a) Gap after test-1, recording owned by test-2: U7 -> U11 read & write refused.
	if integrations.AllowOutsideRecordingChangedValueWithKind(gapHeld, mT2Own, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatal("(a) gap after test-1: read against test-2 recording must be refused")
	}
	if integrations.AllowOutsideRecordingChangedValueWithKind(gapHeld, mT2Own, dynamicval.VerdictUnclear, dynamicval.KindNone, false, true) {
		t.Fatal("(a) gap after test-1: non-app-minted write against test-2 recording must be refused")
	}

	// (c) Gap after test-1, recording owned by ENDED test-1: U7 -> U11 read & write refused.
	if integrations.AllowOutsideRecordingChangedValueWithKind(gapHeld, mT1Own, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatal("(c) gap after test-1: read against ended test-1 recording must be refused")
	}
	if integrations.AllowOutsideRecordingChangedValueWithKind(gapHeld, mT1Own, dynamicval.VerdictUnclear, dynamicval.KindNone, false, true) {
		t.Fatal("(c) gap after test-1: non-app-minted write against ended test-1 recording must be refused")
	}

	// (d) Counter-rows:
	// - Call that began in test-1 and arrives after manager moved to gap keeps
	//   its test-1 view (own) and stays allowed on its unused own recording.
	// - Moved timestamp stays allowed even on another test's recording in gap.
	// - Own new UUID in a status-only write stays allowed.
	if !integrations.AllowOutsideRecordingChangedValueWithKind(t1Held, mT1Own, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatal("(d) held call from test-1 arriving in gap must keep its own view")
	}
	if !integrations.AllowOutsideRecordingChangedValueWithKind(gapHeld, mT2Own, dynamicval.VerdictAppMinted, dynamicval.KindTimestamp, false, false) {
		t.Fatal("(d) moved timestamp must stay allowed in gap")
	}
	if !integrations.AllowOutsideRecordingChangedValueWithKind(gapHeld, mT2Own, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, true) {
		t.Fatal("(d) app-made UUID in a status-only write must stay allowed")
	}
	if !integrations.AllowOutsideRecordingChangedValueWithKind(t1Held, mT1Own, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, true) {
		t.Fatal("(d) own new UUID in a status-only write must stay allowed")
	}
}

func TestOutsideRecordingGuard_SetScopeMocksRerunAndStartupThenOwn(t *testing.T) {
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	mk := func(name string, lt models.Lifetime) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.PostgresV3,
			Name:    name,
			Spec: models.MockSpec{
				ReqTimestampMock: base.Add(time.Second),
				ResTimestampMock: base.Add(2 * time.Second),
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime:   lt,
				IsFiltered: lt == models.LifetimePerTest,
			},
		}
	}

	// Row 1: SetScopeMocks rerun (begin -> use -> end -> begin again).
	// Run 1 allows fresh own recording, refuses second changed read after use;
	// Run 2 stages the test afresh and MUST allow its own recording again
	// (never blocked by session-wide servedCount), on bare MockManager,
	// heldScope, and live scopedMockDb without a PID.
	r1 := mk("mock-rerun-r1", models.LifetimePerTest)
	boot := mk("mock-rerun-boot", models.LifetimeSession)

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow([]*models.Mock{r1}, []*models.Mock{boot}, models.BaseTime, base.Add(time.Hour))

	starts.Default.Reset()
	t.Cleanup(starts.Default.Reset)
	starts.Default.Begin(88001, "suite", "/app", true, base)
	liveNoPID := &scopedMockDb{MockMemDb: mm, pid: 88001, live: true}

	// Run 1.
	mm.SetScopeMocks([]*models.Mock{r1}, []*models.Mock{boot}, true)
	for _, tc := range []struct {
		label string
		db    integrations.MockMemDb
	}{
		{"MockManager", mm},
		{"liveNoPID", liveNoPID},
	} {
		if !integrations.AllowOutsideRecordingChangedValueWithKind(tc.db, r1, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false) {
			t.Fatalf("run 1 (%s): fresh own recording must be allowed", tc.label)
		}
	}
	if !mm.MarkMockAsUsed(*r1) {
		t.Fatal("setup: run 1 MarkMockAsUsed(r1) failed")
	}
	for _, tc := range []struct {
		label string
		db    integrations.MockMemDb
	}{
		{"MockManager", mm},
		{"liveNoPID", liveNoPID},
	} {
		if integrations.AllowOutsideRecordingChangedValueWithKind(tc.db, r1, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false) {
			t.Fatalf("run 1 (%s): already-used own recording must refuse second changed read", tc.label)
		}
	}
	mm.SetScopeMocks(nil, []*models.Mock{boot}, false)

	// Run 2 (same test run again with fresh SetScopeMocks staging).
	mm.SetScopeMocks([]*models.Mock{r1}, []*models.Mock{boot}, true)
	for _, tc := range []struct {
		label string
		db    integrations.MockMemDb
	}{
		{"MockManager", mm},
		{"liveNoPID", liveNoPID},
	} {
		if !integrations.AllowOutsideRecordingChangedValueWithKind(tc.db, r1, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false) {
			t.Fatalf("run 2 (%s): rerun test must be allowed its own fresh recording", tc.label)
		}
	}

	// Row 2: Recording served at start-up (before first test), then staged
	// afresh for its own test via SetScopeMocks -> MUST be allowed in its test.
	r2 := mk("mock-startup-then-own", models.LifetimePerTest)
	mm2 := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm2.Close)
	mm2.SetMocksWithWindow([]*models.Mock{r2}, []*models.Mock{boot}, models.BaseTime, base.Add(time.Hour))
	if !mm2.MarkMockAsUsed(*r2) {
		t.Fatal("setup: startup MarkMockAsUsed(r2) failed")
	}
	mm2.SetScopeMocks([]*models.Mock{r2}, []*models.Mock{boot}, true)
	liveNoPID2 := &scopedMockDb{MockMemDb: mm2, live: true, chain: []uint32{88002}}
	for _, tc := range []struct {
		label string
		db    integrations.MockMemDb
	}{
		{"MockManager", mm2},
		{"liveNoPID", liveNoPID2},
	} {
		if !integrations.AllowOutsideRecordingChangedValueWithKind(tc.db, r2, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false) {
			t.Fatalf("%s: recording served at start-up then staged afresh for its own test must be allowed", tc.label)
		}
	}
}

func TestOutsideRecordingGuard_ServeExactPoolPerTestWithoutPoolNames(t *testing.T) {
	base := time.Date(2026, 12, 27, 1, 0, 0, 0, time.UTC)
	mBootPerTest := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.PostgresV3,
		Name:    "mock-boot-pertest-pool",
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(time.Second),
			ResTimestampMock: base.Add(2 * time.Second),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:   models.LifetimePerTest,
			IsFiltered: true,
		},
	}
	mT1Own := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.PostgresV3,
		Name:    "mock-t1-own-pg",
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(10 * time.Second),
			ResTimestampMock: base.Add(11 * time.Second),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:   models.LifetimePerTest,
			IsFiltered: true,
		},
	}

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow([]*models.Mock{mBootPerTest, mT1Own}, nil, models.BaseTime, base.Add(time.Hour))
	// ServeExactPool without SetPoolNames or SetColdCacheOwners.
	mm.ServeExactPool(models.PoolKeyNone, []string{mBootPerTest.Name})

	if !mm.IsOutsideEveryTestRecording(mBootPerTest) {
		t.Fatal("ServeExactPool recording without SetPoolNames must be classified as outside-every-test")
	}
	if !integrations.AllowOutsideRecordingChangedValueWithKind(mm, mBootPerTest, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatal("before-first-test unused ServeExactPool recording must be allowed")
	}

	mm.ServeExactTest("test-1", []*models.Mock{mT1Own})
	if !mm.IsOutsideEveryTestRecording(mBootPerTest) {
		t.Fatal("lastPool ServeExactPool recording inside test-1 must stay classified as outside-every-test")
	}
	if integrations.AllowOutsideRecordingChangedValueWithKind(mm, mBootPerTest, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatal("inside test-1, ServeExactPool recording must refuse changed read")
	}
	if !integrations.AllowOutsideRecordingChangedValueWithKind(mm, mT1Own, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatal("inside test-1, own unused recording must be allowed")
	}

	mm.ServeExactPool(models.PoolKeyNone, []string{mBootPerTest.Name})
	if integrations.AllowOutsideRecordingChangedValueWithKind(mm, mBootPerTest, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatal("in post-test gap, ServeExactPool recording must refuse changed read")
	}
}

func TestOutsideRecordingGuard_UnfilteredZeroLifetimeAndRedProofBoundaries(t *testing.T) {
	base := time.Date(2026, 12, 27, 1, 15, 0, 0, time.UTC)
	mkUnf := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.PostgresV3,
		Name:    "mock-unfiltered-zero-lt",
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(time.Second),
			ResTimestampMock: base.Add(2 * time.Second),
		},
		TestModeInfo: models.TestModeInfo{SortOrder: 1},
	}
	mkFilt := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.PostgresV3,
		Name:    "mock-filtered-zero-lt",
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(3 * time.Second),
			ResTimestampMock: base.Add(4 * time.Second),
		},
		TestModeInfo: models.TestModeInfo{IsFiltered: true, SortOrder: 2},
	}

	// 1. SetUnFilteredMocks with Lifetime == 0, no view, no owners, no windows:
	// classified as outside-every-test; allowed before first test while unused,
	// refused once used or after the first test starts. SetFilteredMocks stays
	// non-outside.
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetUnFilteredMocks([]*models.Mock{mkUnf})
	mm.SetFilteredMocks([]*models.Mock{mkFilt})

	if !mm.IsOutsideEveryTestRecording(mkUnf) {
		t.Fatal("SetUnFilteredMocks Lifetime==0 without view/owners/windows must classify as outside-every-test")
	}
	if mm.IsOutsideEveryTestRecording(mkFilt) {
		t.Fatal("SetFilteredMocks Lifetime==0 must NOT classify as outside-every-test")
	}
	if !integrations.AllowOutsideRecordingChangedValueWithKind(mm, mkUnf, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatal("unused SetUnFilteredMocks Lifetime==0 recording before first test must be allowed")
	}
	if !mm.MarkMockAsUsed(*mkUnf) {
		t.Fatal("setup: MarkMockAsUsed(mkUnf) failed")
	}
	if integrations.AllowOutsideRecordingChangedValueWithKind(mm, mkUnf, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatal("used SetUnFilteredMocks Lifetime==0 recording before first test must be refused")
	}
	mm.SetScopeMocks(nil, nil, true)
	mm.SetScopeMocks(nil, nil, false)
	mkUnf2 := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.PostgresV3,
		Name:    "mock-unfiltered-zero-lt-2",
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(5 * time.Second),
			ResTimestampMock: base.Add(6 * time.Second),
		},
		TestModeInfo: models.TestModeInfo{SortOrder: 3},
	}
	mm.SetUnFilteredMocks([]*models.Mock{mkUnf2})
	if integrations.AllowOutsideRecordingChangedValueWithKind(mm, mkUnf2, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatal("after first test fired, SetUnFilteredMocks Lifetime==0 recording must refuse changed read")
	}

	// 2. Red-proof boundary: in a gap, an ended test's leftover staged only in
	// trailing (not in v.pool) is NEVER outside-every-test and refuses changed
	// reads in the gap.
	mBoot := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.PostgresV3,
		Name:    "mock-boot-pool",
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(time.Second),
			ResTimestampMock: base.Add(2 * time.Second),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession, SortOrder: 10},
	}
	mLeftover := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.PostgresV3,
		Name:    "mock-t1-leftover",
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(10 * time.Second),
			ResTimestampMock: base.Add(11 * time.Second),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: true, SortOrder: 11},
	}
	mOtherMapped := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.PostgresV3,
		Name:    "mock-t2-mapped",
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(20 * time.Second),
			ResTimestampMock: base.Add(21 * time.Second),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession, SortOrder: 12},
	}
	mm2 := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm2.Close)
	mm2.SetMocksWithWindow([]*models.Mock{mLeftover}, []*models.Mock{mBoot, mOtherMapped}, models.BaseTime, base.Add(time.Hour))
	mm2.SetColdCacheOwners(map[string]string{
		mLeftover.Name:    "test-1",
		mOtherMapped.Name: "test-2",
	}, []string{"test-1", "test-2"}, nil, false)
	mm2.ServeExactPool(models.PoolKeyNone, []string{mBoot.Name})

	// 3. Red-proof boundary: another test's mapped recording at app start
	// (BeforeFirstTest==true) is NOT outside and MUST be refused on changed read
	// (matching live v3.13.23 PostgreSQL 5/5 refusal).
	if mm2.IsOutsideEveryTestRecording(mOtherMapped) {
		t.Fatal("another test's mapped recording at start must NOT be outside-every-test")
	}
	if integrations.AllowOutsideRecordingChangedValueWithKind(mm2, mOtherMapped, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false) {
		t.Fatal("another test's mapped recording at app start must be refused on changed UUID read")
	}
	if integrations.AllowOutsideRecordingChangedValueWithKind(mm2, mOtherMapped, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatal("another test's mapped recording at app start must be refused on unclear read")
	}

	// Open test-1: mOtherMapped (owned by test-2) MUST be refused inside test-1.
	mm2.ServeExactTest("test-1", []*models.Mock{mLeftover})
	if integrations.AllowOutsideRecordingChangedValueWithKind(mm2, mOtherMapped, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatal("another test's mapped recording inside test-1 must be refused")
	}

	// End test-1, leaving mLeftover in trailing only: NEVER outside and refused
	// in the gap.
	mm2.ServeExactPoolWithTrailing(models.PoolKeyNone, []string{mBoot.Name}, nil, []*models.Mock{mLeftover})
	if mm2.IsOutsideEveryTestRecording(mLeftover) {
		t.Fatal("ended test's leftover in trailing must NEVER classify as outside-every-test")
	}
	if integrations.AllowOutsideRecordingChangedValueWithKind(mm2, mLeftover, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatal("ended test's leftover in gap must refuse changed read")
	}
}

func TestOutsideRecordingGuard_TestOwnedUsedAtStartFreshInOwnTest(t *testing.T) {
	base := time.Date(2026, 12, 27, 1, 20, 0, 0, time.UTC)
	for _, kind := range []models.Kind{models.PostgresV3, models.MySQL, models.Mongo, models.GRPC_EXPORT} {
		t.Run(string(kind), func(t *testing.T) {
			mT1 := &models.Mock{
				Version: models.GetVersion(),
				Kind:    kind,
				Name:    "mock-t1-" + string(kind),
				Spec: models.MockSpec{
					ReqTimestampMock: base.Add(10 * time.Second),
					ResTimestampMock: base.Add(11 * time.Second),
				},
				TestModeInfo: models.TestModeInfo{
					Lifetime:  models.LifetimeSession,
					SortOrder: 1,
				},
			}
			mBoot := &models.Mock{
				Version: models.GetVersion(),
				Kind:    kind,
				Name:    "mock-boot-" + string(kind),
				Spec: models.MockSpec{
					ReqTimestampMock: base.Add(time.Second),
					ResTimestampMock: base.Add(2 * time.Second),
				},
				TestModeInfo: models.TestModeInfo{
					Lifetime:  models.LifetimeSession,
					SortOrder: 0,
				},
			}

			mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetMocksWithWindow(nil, []*models.Mock{mBoot, mT1}, models.BaseTime, base.Add(time.Hour))
			mm.SetColdCacheOwners(map[string]string{mT1.Name: "test-1"}, []string{"test-1"}, nil, false)
			mm.ServeExactPool(models.PoolKeyNone, []string{mBoot.Name, mT1.Name})

			// 1. Before first test: test-1's mapped recording is refused on
			// changed UUID read, and even if an equal start-up call uses it
			// before test-1 opens, start-up use must NOT mark test-1's own
			// recording used when test-1 opens.
			if integrations.AllowOutsideRecordingChangedValueWithKind(mm, mT1, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false) {
				t.Fatalf("%s: mapped test-1 recording at start must refuse changed UUID read", kind)
			}
			if !mm.MarkMockAsUsed(*mT1) {
				t.Fatalf("%s: setup MarkMockAsUsed at start failed", kind)
			}

			// 3. Test-1 opens: start-up use must NOT mark test-1's own recording
			// used; test-1's own call with a new UUID MUST be allowed on both
			// MockManager and heldScope.
			mm.ServeExactTest("test-1", []*models.Mock{mT1})
			call := mm.MarkCallRound()
			held, _ := mm.HoldToRound(call)
			for _, tc := range []struct {
				label string
				db    integrations.MockMemDb
			}{
				{"MockManager", mm},
				{"heldScope", held},
			} {
				if !integrations.AllowOutsideRecordingChangedValueWithKind(tc.db, mT1, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false) {
					t.Fatalf("%s (%s): test-1 own call with new UUID must be allowed despite start-up use", kind, tc.label)
				}
			}

			// 4. Consume inside test-1 -> second call in test-1 with new UUID is refused.
			if !mm.MarkMockAsUsed(*mT1) {
				t.Fatalf("%s: setup MarkMockAsUsed inside test-1 failed", kind)
			}
			if integrations.AllowOutsideRecordingChangedValueWithKind(held, mT1, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false) {
				t.Fatalf("%s: second call in test-1 after own use must be refused", kind)
			}

			// 5. Gap after test-1 -> same recording is refused.
			mm.ServeExactPool(models.PoolKeyNone, []string{mBoot.Name})
			if integrations.AllowOutsideRecordingChangedValueWithKind(mm, mT1, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false) {
				t.Fatalf("%s: test-1 recording in post-test gap must be refused", kind)
			}
		})
	}
}

func TestAllowOutsideRecordingChangedValue_StrictMockWindowOptOutBypass(t *testing.T) {
	base := time.Date(2026, 12, 27, 1, 0, 0, 0, time.UTC)
	mOther := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.Mongo,
		Name:    "mock-mongo-insert-tokens",
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(20 * time.Second),
			ResTimestampMock: base.Add(20*time.Second + time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:   models.LifetimePerTest,
			IsFiltered: true,
		},
	}
	mOwn := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.Mongo,
		Name:    "mock-mongo-t1-own",
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(10 * time.Second),
			ResTimestampMock: base.Add(10*time.Second + time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:   models.LifetimePerTest,
			IsFiltered: true,
		},
	}

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow([]*models.Mock{mOwn, mOther}, nil, models.BaseTime, base.Add(time.Hour))
	mm.SetColdCacheOwners(map[string]string{mOwn.Name: "test-1", mOther.Name: "test-2"}, []string{"test-1", "test-2"}, nil, false)
	mm.ServeExactTest("test-1", []*models.Mock{mOwn})

	call := mm.MarkCallRound()
	held, _ := mm.HoldToRound(call)
	round := &roundScope{MockManager: mm}
	scoped := &scopedMockDb{MockMemDb: held}

	// Default strictMockWindow=true: another test's recording is refused on
	// non-app-minted write/read inside test-1.
	for _, tc := range []struct {
		label string
		db    integrations.MockMemDb
	}{
		{"MockManager", mm},
		{"heldScope", held},
		{"roundScope", round},
		{"scopedMockDb", scoped},
	} {
		if integrations.AllowOutsideRecordingChangedValueWithKind(tc.db, mOther, dynamicval.VerdictDifferent, dynamicval.KindNone, false, true) {
			t.Fatalf("%s: strict mode allowed another test's write", tc.label)
		}
		if integrations.AllowSingleRecordedOutsideValue(tc.db, mOther) {
			t.Fatalf("%s: strict mode allowed single recorded outside value inside test-1", tc.label)
		}
	}

	// Per-set strictMockWindow=false opt-out: entrance does not decide.
	mm.SetStrictMockWindowOptedOut(true)
	for _, tc := range []struct {
		label string
		db    integrations.MockMemDb
	}{
		{"MockManager", mm},
		{"heldScope", held},
		{"roundScope", round},
		{"scopedMockDb", scoped},
	} {
		if !integrations.AllowOutsideRecordingChangedValueWithKind(tc.db, mOther, dynamicval.VerdictDifferent, dynamicval.KindNone, false, true) {
			t.Fatalf("%s: strictMockWindow=false opt-out must bypass entrance for write", tc.label)
		}
		if !integrations.AllowOutsideRecordingChangedValueWithKind(tc.db, mOther, dynamicval.VerdictDifferent, dynamicval.KindNone, false, false) {
			t.Fatalf("%s: strictMockWindow=false opt-out must bypass entrance for read", tc.label)
		}
		if !integrations.AllowSingleRecordedOutsideValue(tc.db, mOther) {
			t.Fatalf("%s: strictMockWindow=false opt-out must bypass AllowSingleRecordedOutsideValue", tc.label)
		}
	}

	// ResetForReplaySession clears per-set opt-out so the next set stays strict.
	mm.ResetForReplaySession()
	heldOptOut, ok := held.(integrations.StrictMockWindowOptOutChecker)
	if !ok || mm.StrictMockWindowOptedOut() || heldOptOut.StrictMockWindowOptedOut() || scoped.StrictMockWindowOptedOut() {
		t.Fatal("ResetForReplaySession must clear strictMockWindowOptedOut")
	}

	// Serving a PII-masked answer relaxes exact matching for the current test
	// (ExactMatchingSuppressed() == true) and also bypasses the entrance until
	// the test closes.
	mm.SetMocksWithWindow([]*models.Mock{mOwn, mOther}, nil, models.BaseTime, base.Add(time.Hour))
	mm.SetColdCacheOwners(map[string]string{mOwn.Name: "test-1", mOther.Name: "test-2"}, []string{"test-1", "test-2"}, nil, false)
	mm.ServeExactTest("test-1", []*models.Mock{mOwn})
	mm.exactView().piiMaskedServed.Store(true)
	supCall := mm.MarkCallRound()
	supHeld, _ := mm.HoldToRound(supCall)
	supScoped := &scopedMockDb{MockMemDb: supHeld}
	for _, tc := range []struct {
		label string
		db    integrations.MockMemDb
	}{
		{"MockManager", mm},
		{"heldScope", supHeld},
		{"scopedMockDb", supScoped},
	} {
		if !integrations.AllowOutsideRecordingChangedValueWithKind(tc.db, mOther, dynamicval.VerdictDifferent, dynamicval.KindNone, false, true) {
			t.Fatalf("%s: ExactMatchingSuppressed must bypass entrance", tc.label)
		}
		if !integrations.AllowSingleRecordedOutsideValue(tc.db, mOther) {
			t.Fatalf("%s: ExactMatchingSuppressed must bypass AllowSingleRecordedOutsideValue", tc.label)
		}
	}
}

func TestAllowSingleRecordedOutsideValue_RefusesOtherTestOwnedAtAppStart(t *testing.T) {
	base := time.Date(2026, 12, 27, 2, 0, 0, 0, time.UTC)
	mOutside := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.PostgresV3,
		Name:    "mock-boot-outside",
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(time.Second),
			ResTimestampMock: base.Add(2 * time.Second),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}
	mTest3 := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.PostgresV3,
		Name:    "mock-test3-owned",
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(30 * time.Second),
			ResTimestampMock: base.Add(31 * time.Second),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: true},
	}

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow([]*models.Mock{mTest3}, []*models.Mock{mOutside}, models.BaseTime, base.Add(time.Hour))
	mm.SetColdCacheOwners(map[string]string{mTest3.Name: "test-3"}, []string{"test-1", "test-2", "test-3"}, nil, false)
	mm.ServeExactPool(models.PoolKeyNone, []string{mOutside.Name})

	call := mm.MarkCallRound()
	held, _ := mm.HoldToRound(call)
	scoped := &scopedMockDb{MockMemDb: held}

	for _, tc := range []struct {
		label string
		db    integrations.MockMemDb
	}{
		{"MockManager", mm},
		{"heldScope", held},
		{"scopedMockDb", scoped},
	} {
		if !integrations.AllowSingleRecordedOutsideValue(tc.db, mOutside) {
			t.Fatalf("%s: unused outside recording before first test must be allowed", tc.label)
		}
		if integrations.AllowSingleRecordedOutsideValue(tc.db, mTest3) {
			t.Fatalf("%s: another test's unused recording before first test must be refused", tc.label)
		}
	}
}

func TestOutsideRecordingGuard_MockReplayNoSDKAndStaleSet(t *testing.T) {
	base := time.Date(2026, 12, 27, 2, 0, 0, 0, time.UTC)
	mPerTest := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.PostgresV3,
		Name:    "mock-nosdk-pertest",
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(time.Second),
			ResTimestampMock: base.Add(2 * time.Second),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, IsFiltered: true},
	}

	// Mock replay without the SDK: staged via SetMocksWithWindow(BaseTime, now)
	// with no exact view, no owner table, no windows, and no test begun.
	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow([]*models.Mock{mPerTest}, nil, models.BaseTime, base.Add(time.Hour))

	if !integrations.IsOutsideEveryTestRecording(mm, mPerTest) {
		t.Fatal("mock replay without SDK must classify per-test-lifetime recording as outside")
	}
	if !integrations.AllowOutsideRecordingChangedValueWithKind(mm, mPerTest, dynamicval.VerdictAppMinted, dynamicval.KindUUID, false, false) {
		t.Fatal("mock replay without SDK must allow unused per-test-lifetime changed read")
	}
	if !integrations.AllowSingleRecordedOutsideValue(mm, mPerTest) {
		t.Fatal("mock replay without SDK must allow unused per-test-lifetime single outside value")
	}

	// Stale recording from set A after set B is staged (different StagedSet)
	// must not be classified as outside in set B.
	staleFromSetA := mPerTest.ShallowCopy()
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	mSetB := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.PostgresV3,
		Name:    "mock-set-b",
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(time.Second),
			ResTimestampMock: base.Add(2 * time.Second),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}
	mm.SetMocksWithWindow(nil, []*models.Mock{mSetB}, models.BaseTime, base.Add(time.Hour))
	mm.SetColdCacheOwners(map[string]string{"mock-set-b-own": "test-1"}, []string{"test-1"}, nil, false)
	if integrations.IsOutsideEveryTestRecording(mm, staleFromSetA) {
		t.Fatal("stale recording from previous set must not be classified as outside in new set")
	}
	if integrations.AllowOutsideRecordingChangedValueWithKind(mm, staleFromSetA, dynamicval.VerdictUnclear, dynamicval.KindNone, false, false) {
		t.Fatal("stale recording from previous set must be refused by main entrance")
	}
	if integrations.AllowSingleRecordedOutsideValue(mm, staleFromSetA) {
		t.Fatal("stale recording from previous set must be refused by single-value entrance")
	}
}
