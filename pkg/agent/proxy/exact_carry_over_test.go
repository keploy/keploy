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

func carryMockNames(ms []*models.Mock) []string {
	out := make([]string, len(ms))
	for i, m := range ms {
		if m != nil {
			out[i] = m.Name
		}
	}
	return out
}
