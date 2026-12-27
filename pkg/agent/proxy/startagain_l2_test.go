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

// TestAppStartDiskKeyCache_1000EqualSequentialClaimsHitCache verifies that
// when 1,000 equal recordings lie on disk before the first test and are asked
// 1,000 times sequentially at app start, appStartPreAdmit admits each
// non-LifetimePerTest disk recording without invalidating diskKeyCache, so
// calls 2..1001 hit the cache, call 1001 repeats the last recording from
// resident admitted memory, and results + consumed sets match the full
// uncached path identically.
func TestAppStartDiskKeyCache_1000EqualSequentialClaimsHitCache(t *testing.T) {
	t.Cleanup(func() { bootEarlyStopDisabled.Store(false) })
	t.Cleanup(models.RegisterAnswerPlaced(models.PostgresV3, func(*models.Mock) bool { return false }))
	t.Cleanup(models.RegisterRequestKeys(models.PostgresV3, func(mk *models.Mock) []string {
		if mk != nil && mk.Spec.Metadata != nil {
			if k := mk.Spec.Metadata["pg_key"]; k != "" {
				return []string{k}
			}
		}
		return nil
	}))

	base := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	cutoff := base.Add(10 * time.Second)
	wins := []models.TestWindow{{TestCase: "test-1", Start: cutoff, End: cutoff.Add(5 * time.Second)}}

	const nEq = 1000
	run := func(t *testing.T, disableFast bool) ([]string, []string, int64) {
		t.Helper()
		bootEarlyStopDisabled.Store(disableFast)
		defer bootEarlyStopDisabled.Store(false)

		disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
		require.NoError(t, err)
		defer func() { _ = disk.Close() }()
		disk.SetIndexBudget(8 << 20)

		names := make([]string, 0, nEq)
		for i := 0; i < nEq; i++ {
			ts := base.Add(time.Duration(i+1) * time.Millisecond)
			nm := fmt.Sprintf("l2-eq-%04d", i)
			names = append(names, nm)
			require.NoError(t, disk.Add(&models.Mock{
				Version: models.GetVersion(),
				Kind:    models.PostgresV3,
				Name:    nm,
				Spec: models.MockSpec{
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(100 * time.Microsecond),
					Metadata:         map[string]string{"type": "mocks", "pg_key": "k-l2-eq", "body": "SELECT 1"},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession, LifetimeDerived: true},
			}))
		}
		require.NoError(t, disk.Flush())
		disk.Finalize()

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedRecordedWindows(wins)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SetAppStartDiskSource(func(kind models.Kind, keys []string, isResident func(string) bool, visit func(name string, load func() (*models.Mock, error)) bool) error {
			return disk.RangeKeysAppStartTimed(kind, keys, true, isResident, func(name string, _ int64, load func() (*models.Mock, error)) bool {
				return visit(name, load)
			})
		}, true)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, cutoff.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, names)

		hitsBefore := appStartDiskKeyCacheHits.Load()
		got := make([]string, 0, nEq+1)
		for i := 0; i < nEq+1; i++ {
			mk, lerr := integrations.FindExactAppStartDiskMock(
				mm,
				integrations.AppStartDiskLookup{
					Kind:   models.PostgresV3,
					Keys:   []string{"k-l2-eq"},
					IsRead: true,
					Equal: func(cand *models.Mock) bool {
						return cand != nil && cand.Spec.Metadata != nil && cand.Spec.Metadata["body"] == "SELECT 1"
					},
				},
			)
			require.NoError(t, lerr)
			require.NotNil(t, mk, "call %d must match", i)
			got = append(got, mk.Name)
		}
		hitsDelta := int64(appStartDiskKeyCacheHits.Load() - hitsBefore)

		var used []string
		for _, nm := range names {
			if mm.IsOutsidePoolUsed(nm) {
				used = append(used, nm)
			}
		}
		return got, used, hitsDelta
	}

	fastGot, fastUsed, fastHits := run(t, false)
	fullGot, fullUsed, fullHits := run(t, true)
	require.Equal(t, fullGot, fastGot, "fast diskKeyCache path must match full disk walk on all 1001 calls")
	require.Equal(t, fullUsed, fastUsed, "fast diskKeyCache path must consume the exact same set as full disk walk")
	require.Equal(t, nEq, len(fastUsed), "all 1000 distinct recordings must be marked used")
	for i := 0; i < nEq; i++ {
		require.Equal(t, fmt.Sprintf("l2-eq-%04d", i), fastGot[i])
	}
	require.Equal(t, fmt.Sprintf("l2-eq-%04d", nEq-1), fastGot[nEq], "call 1001 must repeat last recording")
	require.GreaterOrEqual(t, fastHits, int64(nEq), "calls 2..1001 must hit diskKeyCache (got %d hits)", fastHits)
	require.Equal(t, int64(0), fullHits, "disabled fast path must not hit diskKeyCache")
}
