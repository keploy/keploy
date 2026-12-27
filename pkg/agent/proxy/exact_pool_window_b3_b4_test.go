package proxy

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func setupRearmAndResetPoolWindow(t *testing.T) (*MockManager, *ExactPoolWindow, string) {
	t.Helper()
	registerTestHTTPExtractor(t)
	disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
	require.NoError(t, err)
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(8 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	t0 := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	cutoff := t0.Add(time.Hour)
	bootMocks := make([]*models.Mock, 0, 3)
	for i := 0; i < 3; i++ {
		mk := makeTestPoolHTTPMock(fmt.Sprintf("rearm-boot-%d", i), "GET", fmt.Sprintf("/boot/%d", i), "", t0.Add(time.Duration(i)*time.Second))
		mk.Spec.Metadata["keploy.boot_epoch"] = "1"
		bootMocks = append(bootMocks, mk)
		require.NoError(t, disk.Add(mk))
	}
	poolNames := make([]string, 0, 20)
	for i := 0; i < 20; i++ {
		name := fmt.Sprintf("rearm-pool-%02d", i)
		mk := makeTestPoolHTTPMock(name, "GET", fmt.Sprintf("/rearm/%d", i), "", cutoff.Add(time.Duration(i+1)*time.Second))
		require.NoError(t, disk.Add(mk))
		poolNames = append(poolNames, name)
	}
	require.NoError(t, disk.Flush())
	disk.Finalize()

	pw, err := NewExactPoolWindow(disk, 32<<20, poolNames, false, cutoff, zap.NewNop())
	require.NoError(t, err)

	mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactPoolWindow(pw)
	mm.SetMocksWithWindow(bootMocks, nil, models.BaseTime, cutoff.Add(time.Hour))
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: cutoff, End: cutoff.Add(500 * time.Millisecond)},
	})
	mm.ServeExactPool(models.PoolKeyNone, poolNames)

	ks, _, _ := integrations.ExtractWindowKeys(makeTestPoolHTTPMock("probe", "GET", "/rearm/0", "", t0))
	require.NotEmpty(t, ks)
	return mm, pw, ks[0]
}

// TestExactPoolWindow_RearmAppStartSucceedsWithInFlightWindowCall proves that
// RearmAppStart succeeds even when a matcher call holds BeginWindowCall on the
// active ExactPoolWindow (never asking canRetainStartupLocked to retain at
// models.BaseTime), cleanly re-stages the boot tree, and allows boot #2 to
// re-admit pool cohorts from disk.
func TestExactPoolWindow_RearmAppStartSucceedsWithInFlightWindowCall(t *testing.T) {
	mm, pw, key0 := setupRearmAndResetPoolWindow(t)

	// Boot #1 admits rearm-pool-00.
	require.NoError(t, mm.EnsureWindowCohort(models.HTTP, key0))
	p1, _, ok1 := mm.OutsideTestPool(models.HTTP)
	require.True(t, ok1)
	require.Len(t, p1, 4, "boot #1 should have 3 eager boots + 1 admitted pool mock")

	// Hold BeginWindowCall to simulate a dead-instance matcher call still in
	// flight when the new instance triggers RearmAppStart.
	endInFlight := mm.BeginWindowCall()
	require.Equal(t, int64(1), pw.InFlight())

	err := mm.RearmAppStart()
	endInFlight()
	require.NoError(t, err, "RearmAppStart must not fail with ErrStartupNotRetained while a call is in flight")
	require.Equal(t, int64(0), pw.InFlight())

	// Boot #2 must re-admit rearm-pool-00 cleanly after the re-arm.
	require.NoError(t, mm.EnsureWindowCohort(models.HTTP, key0))
	p2, _, ok2 := mm.OutsideTestPool(models.HTTP)
	require.True(t, ok2)
	found := false
	for _, mk := range p2 {
		if mk != nil && mk.Name == "rearm-pool-00" {
			found = true
		}
	}
	require.True(t, found, "boot #2 after RearmAppStart must re-admit rearm-pool-00")
}

// TestExactPoolWindow_ResetAdmittedDefersWhileCallInFlightAndDrainsOnEnd proves
// that ResetAdmitted (called by loadKeptLearning on retry cycles) does not drop
// resident mocks from m.startup while a matcher call holds BeginWindowCall, and
// executes the deferred reset as soon as the last in-flight call finishes.
func TestExactPoolWindow_ResetAdmittedDefersWhileCallInFlightAndDrainsOnEnd(t *testing.T) {
	mm, pw, key0 := setupRearmAndResetPoolWindow(t)

	// Admit rearm-pool-00 and hold BeginWindowCall (between EnsureWindowCohort
	// and pool read).
	endInFlight := mm.BeginWindowCall()
	require.NoError(t, mm.EnsureWindowCohort(models.HTTP, key0))
	require.Equal(t, int64(1), pw.InFlight())

	// Trigger kept-learning reset while the call is in flight: resident mocks
	// MUST remain visible to the active call.
	mm.ResetExactPoolWindowForKeptLearning()
	pDuring, _, okDuring := mm.OutsideTestPool(models.HTTP)
	require.True(t, okDuring)
	require.Len(t, pDuring, 4, "in-flight call must still see admitted rearm-pool-00 until BeginWindowCall ends")

	// Once the last in-flight call finishes, the deferred reset MUST drain so
	// admitted mocks are evicted and subsequent calls re-decode with new kept
	// learning.
	endInFlight()
	require.Equal(t, int64(0), pw.InFlight())
	pAfterEnd, _, okAfterEnd := mm.OutsideTestPool(models.HTTP)
	require.True(t, okAfterEnd)
	require.Len(t, pAfterEnd, 3, "deferred ResetAdmitted must drain once inFlight drops to 0, keeping only the 3 eager boots")

	// Subsequent EnsureWindowCohort re-admits cleanly.
	require.NoError(t, mm.EnsureWindowCohort(models.HTTP, key0))
	pReload, _, okReload := mm.OutsideTestPool(models.HTTP)
	require.True(t, okReload)
	require.Len(t, pReload, 4, "subsequent call after deferred reset must re-admit rearm-pool-00 cleanly")
}
