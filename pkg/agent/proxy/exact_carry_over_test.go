package proxy

import (
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func makeExactCarryMock(name string, kind models.Kind, at time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    kind,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type": "data",
			},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			IsFiltered: true,
			Lifetime:   models.LifetimePerTest,
		},
	}
}

func TestExactServing_CarryOver_ClosedTestOwnedMockServedInLaterTestAndConsumedOnce(t *testing.T) {
	const kind = models.Kind("ExactCarryTestKind")
	t.Cleanup(models.RegisterCarryOver(kind, func(m *models.Mock) bool {
		return m != nil && strings.HasPrefix(m.Name, "carry-")
	}))

	base := time.Date(2026, 12, 26, 5, 44, 23, 0, time.UTC)
	carryK07 := makeExactCarryMock("carry-k07", kind, base)
	carryK09 := makeExactCarryMock("carry-k09", kind, base.Add(10*time.Millisecond))
	normalT1 := makeExactCarryMock("normal-t1", kind, base.Add(20*time.Millisecond))
	carryK11 := makeExactCarryMock("carry-k11", kind, base.Add(200*time.Millisecond))
	poolMock := makeExactCarryMock("pool-cfg", kind, base.Add(-time.Minute))
	poolMock.TestModeInfo.IsFiltered = false
	poolMock.TestModeInfo.Lifetime = models.LifetimeSession

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow(nil, []*models.Mock{poolMock}, models.BaseTime, base.Add(time.Second))
	mm.ServeExactPool(models.PoolKeyNone, []string{"pool-cfg"})

	// Test 1 owns carry-k07, carry-k09, and normal-t1; none are consumed during test 1.
	mm.ServeExactTest("post-kick-now-k13-1", []*models.Mock{carryK07, carryK09, normalT1})

	// Test 1 closes into pool, then test 2 opens owning only carry-k11.
	mm.ServeExactPool(models.PoolKeyNone, []string{"pool-cfg"})
	mm.ServeExactTest("post-kick-now-k15-1", []*models.Mock{carryK11})

	// Both direct MockManager and heldScope must expose carry-k07 and carry-k09,
	// never normal-t1 (non-carry-over) and never carry-k11 (owned by test 2).
	carried, err := mm.GetCarryOverMocksByKind(kind)
	if err != nil {
		t.Fatalf("GetCarryOverMocksByKind: %v", err)
	}
	if len(carried) != 2 || carried[0].Name != "carry-k07" || carried[1].Name != "carry-k09" {
		t.Fatalf("GetCarryOverMocksByKind = %v, want [carry-k07, carry-k09]", carryMockNames(carried))
	}

	call := mm.MarkCallRound()
	heldDb, _ := mm.HoldToRound(call)
	heldCarry, err := heldDb.(*heldScope).GetCarryOverMocksByKind(kind)
	if err != nil {
		t.Fatalf("heldScope.GetCarryOverMocksByKind: %v", err)
	}
	if len(heldCarry) != 2 || heldCarry[0].Name != "carry-k07" || heldCarry[1].Name != "carry-k09" {
		t.Fatalf("heldScope.GetCarryOverMocksByKind = %v, want [carry-k07, carry-k09]", carryMockNames(heldCarry))
	}

	// Late follow-ups K07 & K09 consume once each via DeleteFilteredMock.
	if !heldDb.DeleteFilteredMock(*heldCarry[0]) {
		t.Fatal("DeleteFilteredMock(carry-k07) = false, want true")
	}
	if heldDb.DeleteFilteredMock(*heldCarry[0]) {
		t.Fatal("second DeleteFilteredMock(carry-k07) = true, want false")
	}
	if !mm.DeleteFilteredMock(*carried[1]) {
		t.Fatal("DeleteFilteredMock(carry-k09) = false, want true")
	}
	if mm.MarkMockAsUsed(*carried[1]) {
		t.Fatal("MarkMockAsUsed(carry-k09) after delete = true, want false")
	}

	// Non-carry-over mock from closed test 1 MUST stay refused.
	if mm.DeleteFilteredMock(*normalT1) {
		t.Fatal("DeleteFilteredMock(normal-t1) = true, want false")
	}
	if mm.MarkMockAsUsed(*normalT1) {
		t.Fatal("MarkMockAsUsed(normal-t1) = true, want false")
	}

	// Test 2's own mock carry-k11 remains consumable normally.
	if !mm.DeleteFilteredMock(*carryK11) {
		t.Fatal("DeleteFilteredMock(carry-k11) = false, want true")
	}
	rem, err := mm.GetCarryOverMocksByKind(kind)
	if err != nil {
		t.Fatalf("GetCarryOverMocksByKind after consume: %v", err)
	}
	if len(rem) != 0 {
		t.Fatalf("remaining carry-over mocks = %v, want empty", carryMockNames(rem))
	}
}

func TestExactServing_CarryOver_GapBetweenTestsRetryAndRewind(t *testing.T) {
	const kind = models.Kind("ExactCarryGapKind")
	t.Cleanup(models.RegisterCarryOver(kind, func(m *models.Mock) bool {
		return m != nil && strings.HasPrefix(m.Name, "carry-")
	}))

	base := time.Date(2026, 12, 26, 5, 45, 0, 0, time.UTC)
	carryGap := makeExactCarryMock("carry-gap", kind, base)
	carryRetry := makeExactCarryMock("carry-retry", kind, base.Add(5*time.Millisecond))
	carryPass1 := makeExactCarryMock("carry-pass1", kind, base.Add(10*time.Millisecond))

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Second))
	mm.ServeExactPool(models.PoolKeyNone, nil)

	// Test 1 closes into the gap between tests -> carry-gap is consumable in the gap.
	mm.ServeExactTest("t1", []*models.Mock{carryGap, carryRetry})
	mm.ServeExactPool(models.PoolKeyNone, nil)

	got, err := mm.GetCarryOverMocksByKind(kind)
	if err != nil {
		t.Fatalf("gap GetCarryOverMocksByKind: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("gap carry-over = %v, want [carry-gap, carry-retry]", carryMockNames(got))
	}
	if !mm.MarkMockAsUsed(*got[0]) {
		t.Fatal("gap MarkMockAsUsed(carry-gap) = false, want true")
	}
	if mm.MarkMockAsUsed(*got[0]) {
		t.Fatal("second gap MarkMockAsUsed(carry-gap) = true, want false")
	}

	// Retry of t1 owns carry-retry again: carry-retry must be evicted from m.carry
	// while t1 is open (never duplicated in both owned and carry-over).
	mm.ServeExactTest("t1", []*models.Mock{carryRetry})
	gotDuringRetry, err := mm.GetCarryOverMocksByKind(kind)
	if err != nil {
		t.Fatalf("retry GetCarryOverMocksByKind: %v", err)
	}
	if len(gotDuringRetry) != 0 {
		t.Fatalf("carry-over during retry = %v, want empty", carryMockNames(gotDuringRetry))
	}
	if !mm.DeleteFilteredMock(*carryRetry) {
		t.Fatal("DeleteFilteredMock(carry-retry) during retry = false, want true")
	}
	mm.ServeExactPool(models.PoolKeyNone, nil)

	// Unconsumed carry-pass1 enters carry-over, then SeedConsumedRewinds clears it
	// for the next retry pass over the set.
	mm.ServeExactTest("t2", []*models.Mock{carryPass1})
	mm.ServeExactPool(models.PoolKeyNone, nil)
	gotBeforeRewind, _ := mm.GetCarryOverMocksByKind(kind)
	if len(gotBeforeRewind) != 1 || gotBeforeRewind[0].Name != "carry-pass1" {
		t.Fatalf("carry-over before rewind = %v, want [carry-pass1]", carryMockNames(gotBeforeRewind))
	}
	mm.SeedConsumedRewinds(1)
	gotAfterRewind, _ := mm.GetCarryOverMocksByKind(kind)
	if len(gotAfterRewind) != 0 {
		t.Fatalf("carry-over after SeedConsumedRewinds(1) = %v, want empty", carryMockNames(gotAfterRewind))
	}
}

func TestExactServing_CarryOver_ConcurrentConsumeRace(t *testing.T) {
	const kind = models.Kind("ExactCarryRaceKind")
	t.Cleanup(models.RegisterCarryOver(kind, func(m *models.Mock) bool {
		return m != nil && strings.HasPrefix(m.Name, "carry-")
	}))

	base := time.Date(2026, 12, 26, 5, 46, 0, 0, time.UTC)
	carryRace := makeExactCarryMock("carry-race", kind, base)
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Second))
	mm.ServeExactPool(models.PoolKeyNone, nil)
	mm.ServeExactTest("t1", []*models.Mock{carryRace})
	mm.ServeExactTest("t2", nil)

	carried, err := mm.GetCarryOverMocksByKind(kind)
	if err != nil || len(carried) != 1 {
		t.Fatalf("precondition carry-race missing: len=%d err=%v", len(carried), err)
	}

	const goroutines = 8
	var wg sync.WaitGroup
	start := make(chan struct{})
	wins := make(chan bool, goroutines)
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		useMark := i%2 == 1
		go func() {
			defer wg.Done()
			<-start
			if useMark {
				wins <- mm.MarkMockAsUsed(*carried[0])
			} else {
				wins <- mm.DeleteFilteredMock(*carried[0])
			}
		}()
	}
	close(start)
	wg.Wait()
	close(wins)
	won := 0
	for ok := range wins {
		if ok {
			won++
		}
	}
	if won != 1 {
		t.Fatalf("concurrent carry-over consumes succeeded %d times, want exactly 1", won)
	}
}

func TestExactServing_CarryOver_FilteredAndStartupDoubleStaged_CarryOverFlagOnBothDoors(t *testing.T) {
	const kind = models.Kind("ExactCarryStagedKind")
	t.Cleanup(models.RegisterCarryOver(kind, func(m *models.Mock) bool {
		return m != nil && strings.HasPrefix(m.Name, "carry-")
	}))

	base := time.Date(2026, 12, 26, 5, 47, 0, 0, time.UTC)
	carryDel := makeExactCarryMock("carry-del", kind, base)
	carryMark := makeExactCarryMock("carry-mark", kind, base.Add(10*time.Millisecond))
	carryStartup := makeExactCarryMock("carry-startup", kind, base.Add(20*time.Millisecond))

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	// Stage carry-del and carry-mark in m.filtered AND carry-startup in m.startup
	// (via session/unfiltered before BaseTime) to prove DeleteFilteredMock and
	// MarkMockAsUsed consume from m.carry once and never double-consume via
	// m.filtered or m.startup.
	startupCopy := carryStartup.ShallowCopy()
	startupCopy.TestModeInfo.IsFiltered = false
	startupCopy.TestModeInfo.Lifetime = models.LifetimeSession
	mm.SetMocksWithWindow([]*models.Mock{carryDel.ShallowCopy(), carryMark.ShallowCopy()}, []*models.Mock{startupCopy}, base.Add(-time.Second), base.Add(time.Second))
	mm.ServeExactPool(models.PoolKeyNone, nil)
	mm.ServeExactTest("t1", []*models.Mock{carryDel, carryMark, carryStartup})
	mm.ServeExactTest("t2", nil)

	carried, err := mm.GetCarryOverMocksByKind(kind)
	if err != nil || len(carried) != 3 {
		t.Fatalf("GetCarryOverMocksByKind = %v (err=%v), want 3 mocks", carryMockNames(carried), err)
	}

	if !mm.DeleteFilteredMock(*carried[0]) {
		t.Fatal("DeleteFilteredMock(carry-del) = false, want true")
	}
	if mm.DeleteFilteredMock(*carried[0]) {
		t.Fatal("second DeleteFilteredMock(carry-del) = true, want false")
	}
	if !mm.MarkMockAsUsed(*carried[1]) {
		t.Fatal("MarkMockAsUsed(carry-mark) = false, want true")
	}
	if mm.MarkMockAsUsed(*carried[1]) {
		t.Fatal("second MarkMockAsUsed(carry-mark) = true, want false")
	}
	if !mm.DeleteFilteredMock(*carried[2]) {
		t.Fatal("DeleteFilteredMock(carry-startup) = false, want true")
	}
	if mm.DeleteFilteredMock(*carried[2]) {
		t.Fatal("second DeleteFilteredMock(carry-startup) = true, want false")
	}

	drained := mm.GetConsumedMocks()
	byName := make(map[string]models.MockState, len(drained))
	for _, st := range drained {
		byName[st.Name] = st
	}
	for _, want := range []struct {
		name  string
		usage models.MockUsage
	}{
		{"carry-del", models.Deleted},
		{"carry-mark", models.Updated},
		{"carry-startup", models.Deleted},
	} {
		st, ok := byName[want.name]
		if !ok {
			t.Fatalf("consumed mock %q missing from GetConsumedMocks", want.name)
		}
		if !st.CarryOver {
			t.Fatalf("consumed mock %q has CarryOver=false, want true", want.name)
		}
		if st.Usage != want.usage {
			t.Fatalf("consumed mock %q has Usage=%q, want %q", want.name, st.Usage, want.usage)
		}
	}
}

func TestExactServing_CarryOver_OverlappingSharedCandidate_ClaimAndSurvival(t *testing.T) {
	const kind = models.Kind("ExactCarryOverlapKind")
	t.Cleanup(models.RegisterCarryOver(kind, func(m *models.Mock) bool {
		return m != nil && strings.HasPrefix(m.Name, "carry-")
	}))

	base := time.Date(2026, 12, 26, 5, 48, 0, 0, time.UTC)
	carryConsumed := makeExactCarryMock("carry-consumed", kind, base)
	carrySurvives := makeExactCarryMock("carry-survives", kind, base.Add(10*time.Millisecond))

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Second))
	mm.ServeExactPool(models.PoolKeyNone, nil)

	// Test A closes without consuming either carry-over mock -> both enter m.carry.
	mm.ServeExactTest("test-a", []*models.Mock{carryConsumed, carrySurvives})
	mm.ServeExactPool(models.PoolKeyNone, nil)

	// Consume carry-consumed in the gap before Test B opens.
	carried, _ := mm.GetCarryOverMocksByKind(kind)
	if len(carried) != 2 {
		t.Fatalf("carry-over after test-a = %v, want 2", carryMockNames(carried))
	}
	if !mm.DeleteFilteredMock(*carried[0]) {
		t.Fatal("gap consume carry-consumed = false, want true")
	}

	// Test B opens with both mocks as shared candidates (ServeExactTestConcurrent).
	// carry-consumed MUST NOT be served a second time (exactClaims blocks it).
	// carry-survives is a shared candidate, so opening and closing Test B without
	// consuming it MUST NOT evict it from m.carry.
	mm.ServeExactTestConcurrent("test-b", nil, []*models.Mock{carryConsumed.ShallowCopy(), carrySurvives.ShallowCopy()})
	if mm.DeleteFilteredMock(*carryConsumed) {
		t.Fatal("test-b double-served carry-consumed after gap carry-over consume")
	}
	// Close Test B without consuming carry-survives, then open Test C.
	mm.ServeExactTest("test-c", nil)
	gotC, err := mm.GetCarryOverMocksByKind(kind)
	if err != nil {
		t.Fatalf("test-c GetCarryOverMocksByKind: %v", err)
	}
	if len(gotC) != 1 || gotC[0].Name != "carry-survives" {
		t.Fatalf("test-c carry-over = %v, want [carry-survives]", carryMockNames(gotC))
	}
	if !mm.DeleteFilteredMock(*gotC[0]) {
		t.Fatal("test-c consume carry-survives = false, want true")
	}
}

func TestExactServing_CarryOver_ResetStagingAndPassRewindIsolation(t *testing.T) {
	const kind = models.Kind("ExactCarryBoundaryKind")
	t.Cleanup(models.RegisterCarryOver(kind, func(m *models.Mock) bool {
		return m != nil && strings.HasPrefix(m.Name, "carry-")
	}))

	base := time.Date(2026, 12, 26, 5, 49, 0, 0, time.UTC)
	carryReset := makeExactCarryMock("carry-reset", kind, base)
	carryStaging := makeExactCarryMock("carry-staging", kind, base.Add(10*time.Millisecond))
	carryPass1 := makeExactCarryMock("carry-pass1", kind, base.Add(20*time.Millisecond))

	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Second))
	mm.ServeExactPool(models.PoolKeyNone, nil)

	// 1. ResetForReplaySession while a test view is open must NOT leave its
	// unconsumed carry-over mocks in m.carry.
	mm.ServeExactTest("open-before-reset", []*models.Mock{carryReset})
	mm.ResetForReplaySession()
	if got, _ := mm.GetCarryOverMocksByKind(kind); len(got) != 0 {
		t.Fatalf("carry-over after ResetForReplaySession with open test = %v, want empty", carryMockNames(got))
	}
	if mm.DeleteFilteredMock(*carryReset) {
		t.Fatal("DeleteFilteredMock(carry-reset) after ResetForReplaySession = true, want false")
	}

	// 2. While staging a replacement set (SetExactStaging(true) + ServeExactPool),
	// closing a previous-set test must not file mocks and any already-held carry-over
	// mock must be hidden and refused.
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Second))
	mm.ServeExactPool(models.PoolKeyNone, nil)
	mm.ServeExactTest("t1", []*models.Mock{carryStaging})
	mm.ServeExactPool(models.PoolKeyNone, nil)
	heldBeforeStaging, _ := mm.GetCarryOverMocksByKind(kind)
	if len(heldBeforeStaging) != 1 {
		t.Fatalf("precondition carry-staging missing: %v", carryMockNames(heldBeforeStaging))
	}
	mm.exact.staging.Store(true)
	mm.ServeExactPool(models.PoolKeyNone, nil)
	if got, _ := mm.GetCarryOverMocksByKind(kind); len(got) != 0 {
		t.Fatalf("carry-over visible during staging = %v, want empty", carryMockNames(got))
	}
	if mm.DeleteFilteredMock(*heldBeforeStaging[0]) {
		t.Fatal("DeleteFilteredMock during staging = true, want false")
	}
	if mm.MarkMockAsUsed(*heldBeforeStaging[0]) {
		t.Fatal("MarkMockAsUsed during staging = true, want false")
	}
	mm.exact.staging.Store(false)

	// 3. SeedConsumedRewinds arriving BEFORE closing pass-1's last test must NOT
	// re-file that test's unconsumed mocks into m.carry when pass-2 closes it.
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Second))
	mm.ServeExactPool(models.PoolKeyNone, nil)
	mm.ServeExactTest("pass1-last", []*models.Mock{carryPass1})
	mm.SeedConsumedRewinds(1)
	mm.ServeExactPool(models.PoolKeyNone, nil)
	if got, _ := mm.GetCarryOverMocksByKind(kind); len(got) != 0 {
		t.Fatalf("pass-1 mocks leaked into pass-2 carry-over = %v, want empty", carryMockNames(got))
	}
}

func TestNonExact_SeedConsumedRewinds_PreservesCarryOver(t *testing.T) {
	registerSends(t)
	r := newCarryRig(t,
		brokerMockAt("s1", pulsarKind, "SEND", 2050),
	)
	r.window(1)
	r.wantCarry("W1 before SeedConsumedRewinds", "s1")
	r.mm.SeedConsumedRewinds(1)
	r.wantCarry("W1 after SeedConsumedRewinds (same-start non-exact retry)", "s1")
}

func TestExactServing_CarryOver_StaleTest1CopyRefusedWhileCarriedCopyServed(t *testing.T) {
	const kind = models.Kind("ExactCarryStaleServedInKind")
	t.Cleanup(models.RegisterCarryOver(kind, func(m *models.Mock) bool {
		return m != nil && strings.HasPrefix(m.Name, "carry-")
	}))

	for _, mode := range []struct {
		name   string
		proven string
	}{
		{name: "M0", proven: ""},
		{name: "M1", proven: "1"},
	} {
		t.Run(mode.name, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", mode.proven)
			base := time.Date(2026, 12, 27, 11, 0, 0, 0, time.UTC)

			for _, door := range []string{"DeleteFilteredMock", "MarkMockAsUsed"} {
				t.Run(door, func(t *testing.T) {
					carryT1 := makeExactCarryMock("carry-t1", kind, base)
					carryT2 := makeExactCarryMock("carry-t2", kind, base.Add(100*time.Millisecond))
					poolMock := makeExactCarryMock("pool-cfg", kind, base.Add(-time.Minute))
					poolMock.TestModeInfo.IsFiltered = false
					poolMock.TestModeInfo.Lifetime = models.LifetimeSession

					mm := NewMockManager(nil, nil, zap.NewNop())
					t.Cleanup(mm.Close)
					mm.SetMocksWithWindow(nil, []*models.Mock{poolMock}, models.BaseTime, base.Add(time.Second))
					mm.ServeExactPool(models.PoolKeyNone, []string{"pool-cfg"})

					// Test 1 opens owning carry-t1; caller reads carry-t1 while test 1 is open
					// (so staleCopy carries test-1's non-zero ServedIn generation) but does not consume it yet.
					mm.ServeExactTest("test-1", []*models.Mock{carryT1})
					callBeforeT2 := mm.MarkCallRound()
					heldBeforeT2, _ := mm.HoldToRound(callBeforeT2)
					readT1, err := heldBeforeT2.GetPerTestMocksInWindow()
					if err != nil || len(readT1) != 1 || readT1[0].TestModeInfo.ServedIn == 0 {
						t.Fatalf("readT1 = %v (err=%v), want 1 mock with non-zero ServedIn", carryMockNames(readT1), err)
					}
					staleCopy := *readT1[0]

					// Test 2 opens before the caller attempts to consume staleCopy.
					mm.ServeExactTest("test-2", []*models.Mock{carryT2})

					consume := func(db interface {
						DeleteFilteredMock(models.Mock) bool
						MarkMockAsUsed(models.Mock) bool
					}, mk models.Mock) bool {
						if door == "DeleteFilteredMock" {
							return db.DeleteFilteredMock(mk)
						}
						return db.MarkMockAsUsed(mk)
					}

					// Stale copy read in test 1 MUST be refused in test 2 (via both heldScope and direct MockManager).
					if consume(heldBeforeT2, staleCopy) {
						t.Fatalf("%s(staleCopy) via heldScope = true, want false (must not consume test-1 copy in test-2)", door)
					}
					if consume(mm, staleCopy) {
						t.Fatalf("%s(staleCopy) via MockManager = true, want false (must not consume test-1 copy in test-2)", door)
					}

					// Test 2's own mock must still be served normally.
					readT2, err := mm.GetPerTestMocksInWindow()
					if err != nil || len(readT2) != 1 || readT2[0].Name != "carry-t2" {
						t.Fatalf("readT2 = %v (err=%v), want [carry-t2]", carryMockNames(readT2), err)
					}
					if !consume(mm, *readT2[0]) {
						t.Fatalf("%s(carry-t2) = false, want true", door)
					}

					// Rightly carried-over carry-t1 (read via GetCarryOverMocksByKind, ServedIn == 0)
					// MUST still be served once in test 2, and refused on a second attempt.
					carried, err := mm.GetCarryOverMocksByKind(kind)
					if err != nil || len(carried) != 1 || carried[0].Name != "carry-t1" {
						t.Fatalf("GetCarryOverMocksByKind = %v (err=%v), want [carry-t1]", carryMockNames(carried), err)
					}
					if carried[0].TestModeInfo.ServedIn != 0 {
						t.Fatalf("carried copy ServedIn = %d, want 0", carried[0].TestModeInfo.ServedIn)
					}
					if !consume(mm, *carried[0]) {
						t.Fatalf("%s(carried carry-t1) = false, want true (rightly carried over to test-2)", door)
					}
					if consume(mm, *carried[0]) {
						t.Fatalf("second %s(carried carry-t1) = true, want false", door)
					}
				})
			}
		})
	}
}

func carryMockNames(ms []*models.Mock) []string {
	out := make([]string, len(ms))
	for i, m := range ms {
		if m != nil {
			out[i] = m.Name
		}
	}
	return out
}
