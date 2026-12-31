package proxy

import (
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestSeedBackgroundRecordingsWithStartupOwned_AtomicBoundaryAndClear verifies
// that off-heap declarable startup names seeded atomically via
// SeedBackgroundRecordingsWithStartupOwned preserve exactView.startupOwned and
// OwnsStartup across both immediate and boundary-pending stagings, preserve
// earlier-set marks across set boundaries, and clear cleanly on nil.
func TestSeedBackgroundRecordingsWithStartupOwned_AtomicBoundaryAndClear(t *testing.T) {
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)

	base := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)

	// Immediate atomic install (outside boundaryPending).
	mm.SeedBackgroundRecordingsWithStartupOwned(nil, []string{"boot-offheap-1", "boot-offheap-2"})
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
	mm.ServeExactBackground(models.RecordedWithS12Routing, []string{"boot-offheap-1", "boot-offheap-2"}, nil)
	mm.ServeExactTest("t1", nil)
	v1 := mm.exactView()
	call1 := integrations.NewCallRound(mm.StagingEpoch(), nil).InView(true, true)
	if !v1.startupOwned("boot-offheap-1") || !v1.startupOwned("boot-offheap-2") {
		t.Fatalf("expected immediate atomic seed to mark boot-offheap-{1,2} startupOwned")
	}
	if !mm.OwnsStartup(call1, "boot-offheap-1") || !mm.OwnsStartup(call1, "boot-offheap-2") {
		t.Fatalf("expected immediate atomic seed to mark boot-offheap-{1,2} OwnsStartup")
	}
	if v1.startupOwned("other-mock") || mm.OwnsStartup(call1, "other-mock") {
		t.Fatalf("unexpected startupOwned=true for unseeded mock")
	}

	// Boundary-pending atomic parking: names seeded during a set boundary take
	// effect atomically on SetMocksWithWindow and preserve set 1's marks for
	// earlier calls/views.
	mm.ResetForReplaySession()
	mm.SeedBackgroundRecordingsWithStartupOwned(nil, []string{"boot-set2-1"})
	if !v1.startupOwned("boot-offheap-1") || !mm.OwnsStartup(call1, "boot-offheap-1") {
		t.Fatalf("boundary-pending seed mutated prior set's background install prematurely")
	}
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
	mm.ServeExactBackground(models.RecordedWithS12Routing, []string{"boot-set2-1"}, nil)
	mm.ServeExactTest("t2", nil)
	v2 := mm.exactView()
	call2 := integrations.NewCallRound(mm.StagingEpoch(), nil).InView(true, true)
	if !v2.startupOwned("boot-set2-1") || !mm.OwnsStartup(call2, "boot-set2-1") {
		t.Fatalf("expected boundary-parked atomic seed to mark boot-set2-1 startupOwned")
	}
	if v2.startupOwned("boot-offheap-1") || mm.OwnsStartup(call2, "boot-offheap-1") {
		t.Fatalf("prior set's startupOwned name leaked across set boundary")
	}
	if !v1.startupOwned("boot-offheap-1") || !mm.OwnsStartup(call1, "boot-offheap-1") {
		t.Fatalf("earlier set lost its startupOwned marks after next set installed")
	}

	// Clearing via nil removes all startupOwned names on the next staging.
	mm.ResetForReplaySession()
	mm.SeedBackgroundRecordingsWithStartupOwned(nil, nil)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
	mm.ServeExactBackground(models.RecordedWithS12Routing, []string{"boot-set2-1"}, nil)
	mm.ServeExactTest("t3", nil)
	call3 := integrations.NewCallRound(mm.StagingEpoch(), nil).InView(true, true)
	if mm.exactView().startupOwned("boot-set2-1") || mm.OwnsStartup(call3, "boot-set2-1") {
		t.Fatalf("nil SeedBackgroundRecordingsWithStartupOwned did not clear prior startupOwned names")
	}
}
