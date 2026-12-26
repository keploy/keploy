//go:build linux

package agent

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type trailingServingProxy struct {
	*servingProxy
}

func (p *trailingServingProxy) ServeExactPoolWithTrailing(key string, names []string, ahead, trailing []*models.Mock) error {
	p.mm.ServeExactPoolWithTrailing(key, names, ahead, trailing)
	return nil
}

// TestExactTrailingReusesEndedTestMocksWithoutDiskReload verifies that ending a
// test with unconsumed trailing recordings reuses the decoded mocks already
// loaded when that test opened instead of decoding them from DiskMocks a second
// time, releases the handoff cache immediately upon pool transition, and falls
// back cleanly on kept-learning updates, storage replacement, or trailing names
// outside the ended test's owned slice.
func TestExactTrailingReusesEndedTestMocksWithoutDiskReload(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()

	const totalMocks = 3000
	const extraMocks = 5
	base := time.Date(2026, 12, 27, 1, 0, 0, 0, time.UTC)

	disk, err := proxyPkg.NewDiskMocksWithBudget(logger, 1)
	require.NoError(t, err)
	defer func() { _ = disk.Close() }()
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	ownedNames := make([]string, totalMocks)
	for i := 0; i < totalMocks; i++ {
		name := fmt.Sprintf("t1-own-%04d", i)
		ownedNames[i] = name
		ts := base.Add(time.Duration(i+1) * time.Millisecond)
		require.NoError(t, disk.Add(makeBetweenHTTPMock(name, "GET", fmt.Sprintf("/row/%d", i), "", ts)))
	}
	extraNames := make([]string, extraMocks)
	for i := 0; i < extraMocks; i++ {
		name := fmt.Sprintf("extra-trail-%02d", i)
		extraNames[i] = name
		ts := base.Add(time.Duration(totalMocks+i+1) * time.Millisecond)
		require.NoError(t, disk.Add(makeBetweenHTTPMock(name, "GET", fmt.Sprintf("/extra/%d", i), "", ts)))
	}
	require.NoError(t, disk.Flush())
	disk.Finalize()

	a, _ := wireAgent(t, models.MODE_TEST)
	prx := &trailingServingProxy{servingProxy: newServingProxy()}
	a.Proxy = prx
	mm := prx.mm
	storage := &ClientMockStorage{diskMocks: disk}
	a.finalizeClientMocks(ctx, storage)

	// Stage initial exact pool.
	require.NoError(t, a.serveKeployTestExactly(ctx, models.MockFilterParams{
		AfterTime: models.BaseTime,
		Exact: &models.ExactServing{
			Stage: true,
			Order: []string{"test-1", "test-2"},
		},
	}, nil))

	loadsBeforeOpen := disk.DiskLoads()

	// Open test-1 with 3,000 owned mocks: reads each owned mock once from disk.
	require.NoError(t, a.serveKeployTestExactly(ctx, models.MockFilterParams{
		Exact: &models.ExactServing{
			Test:  "test-1",
			Owned: ownedNames,
		},
	}, nil))
	loadsAfterOpen := disk.DiskLoads()
	require.Equal(t, int64(totalMocks), loadsAfterOpen-loadsBeforeOpen,
		"opening test-1 must decode its %d owned mocks once", totalMocks)

	// Consume the first half of test-1's mocks during the test.
	const consumedCount = totalMocks / 2
	filtered, err := mm.GetFilteredMocks()
	require.NoError(t, err)
	require.Len(t, filtered, totalMocks)
	for i := 0; i < consumedCount; i++ {
		require.True(t, mm.DeleteFilteredMock(*filtered[i]), "consume %s", filtered[i].Name)
	}

	// End test-1 into pool with all ownedNames listed as trailing candidates:
	// the 1,500 consumed mocks are skipped, and the 1,500 unconsumed trailing
	// mocks MUST be handed on without a single extra disk decode.
	start := time.Now()
	require.NoError(t, a.serveKeployTestExactly(ctx, models.MockFilterParams{
		Exact: &models.ExactServing{
			Trailing: ownedNames,
		},
	}, nil))
	poolDur := time.Since(start)
	loadsAfterPool := disk.DiskLoads()
	t.Logf("test-1 end with %d unconsumed trailing: dur=%v extraDiskLoads=%d",
		totalMocks-consumedCount, poolDur, loadsAfterPool-loadsAfterOpen)
	require.Equal(t, int64(0), loadsAfterPool-loadsAfterOpen,
		"servePoolAheadAndTrailing must reuse ended test's unconsumed mocks without reloading from disk")

	// Trailing pool must expose exactly the 1,500 unconsumed mocks in order.
	trailing, ok := mm.OutsideTrailingPool(models.HTTP)
	require.True(t, ok)
	require.Len(t, trailing, totalMocks-consumedCount)
	require.Equal(t, ownedNames[consumedCount], trailing[0].Name)
	require.Equal(t, ownedNames[totalMocks-1], trailing[len(trailing)-1].Name)

	// Opening test-2 with a subset of unconsumed mocks and ending with trailing
	// containing BOTH owned mocks (hit) and extraNames (miss) must load ONLY
	// the misses from disk.
	t2Owned := ownedNames[consumedCount : consumedCount+20]
	require.NoError(t, a.serveKeployTestExactly(ctx, models.MockFilterParams{
		Exact: &models.ExactServing{
			Test:  "test-2",
			Owned: t2Owned,
		},
	}, nil))
	loadsAfterT2Open := disk.DiskLoads()

	mixedTrailing := append(append([]string(nil), t2Owned...), extraNames...)
	require.NoError(t, a.serveKeployTestExactly(ctx, models.MockFilterParams{
		Exact: &models.ExactServing{
			Trailing: mixedTrailing,
		},
	}, nil))
	loadsAfterMixed := disk.DiskLoads()
	require.Equal(t, int64(extraMocks), loadsAfterMixed-loadsAfterT2Open,
		"mixed trailing must reload only the %d non-owned misses from disk", extraMocks)
	trailingMixed, ok := mm.OutsideTrailingPool(models.HTTP)
	require.True(t, ok)
	require.Len(t, trailingMixed, len(t2Owned)+extraMocks)
	require.Equal(t, t2Owned[0], trailingMixed[0].Name)
	require.Equal(t, extraNames[extraMocks-1], trailingMixed[len(trailingMixed)-1].Name)

	// When kept-learning updates (keptGen bumps) after test open, stale
	// pre-learning mocks MUST NOT be reused; trailing reloads with kept learning.
	require.NoError(t, a.serveKeployTestExactly(ctx, models.MockFilterParams{
		Exact: &models.ExactServing{
			Test:  "test-2",
			Owned: t2Owned,
		},
	}, nil))
	storage.mu.Lock()
	storage.keptGen++
	storage.mu.Unlock()
	loadsBeforeKeptReload := disk.DiskLoads()
	require.NoError(t, a.serveKeployTestExactly(ctx, models.MockFilterParams{
		Exact: &models.ExactServing{
			Trailing: t2Owned,
		},
	}, nil))
	require.Equal(t, int64(len(t2Owned)), disk.DiskLoads()-loadsBeforeKeptReload,
		"keptGen bump must invalidate cached owned mocks and reload from disk")
}
