package agent

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type recordedByNameCaptureProxy struct {
	*proxyPkg.Proxy
	mm             *proxyPkg.MockManager
	byNameSetCalls int
}

func (p *recordedByNameCaptureProxy) SetRecordedByName(src func(name string) (*models.Mock, error)) error {
	p.byNameSetCalls++
	p.mm.SetRecordedByName(src)
	return nil
}

func TestReadKindFromDisk_WiresRecordedByNameAcrossBothDiskStores(t *testing.T) {
	t0 := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)

	filtDisk, err := proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = filtDisk.Close() })

	unfDisk, err := proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = unfDisk.Close() })

	const perStore = 1200
	for i := 0; i < perStore; i++ {
		ts := t0.Add(time.Duration(i+1) * time.Millisecond)
		require.NoError(t, filtDisk.Add(&models.Mock{
			Version: models.GetVersion(),
			Name:    fmt.Sprintf("sqls-filt-%04d", i),
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
		}))
		require.NoError(t, unfDisk.Add(&models.Mock{
			Version: models.GetVersion(),
			Name:    fmt.Sprintf("sqls-unf-%04d", i),
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
		}))
	}
	filtDisk.Finalize()
	unfDisk.Finalize()

	mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)

	p := &recordedByNameCaptureProxy{Proxy: &proxyPkg.Proxy{}, mm: mm}
	a := &Agent{Proxy: p}
	a.clientMocks.Store(uint64(0), &ClientMockStorage{
		diskMocks:      filtDisk,
		unfilteredDisk: unfDisk,
	})

	a.readKindFromDisk()
	require.Equal(t, 1, p.byNameSetCalls, "readKindFromDisk must wire SetRecordedByName")

	// Stage empty resident trees to install byNameSrc -> byNameStaged atomically.
	mm.SetUnFilteredMocks(nil)

	// 1. O(1) lookup from filtered DiskMocks (1 disk decode, no linear scan).
	filtBefore := filtDisk.DiskLoads()
	gotFilt, ok, err := integrations.LoadRecordedSetMockByName(mm, models.GENERIC, "sqls-filt-1199")
	require.NoError(t, err)
	require.True(t, ok)
	require.NotNil(t, gotFilt)
	require.Equal(t, "sqls-filt-1199", gotFilt.Name)
	require.LessOrEqual(t, filtDisk.DiskLoads()-filtBefore, int64(1), "filtered disk by-name lookup must be O(1)")

	// 2. O(1) lookup from unfiltered DiskMocks (1 disk decode, no linear scan).
	unfBefore := unfDisk.DiskLoads()
	gotUnf, ok, err := integrations.LoadRecordedSetMockByName(mm, models.GENERIC, "sqls-unf-1199")
	require.NoError(t, err)
	require.True(t, ok)
	require.NotNil(t, gotUnf)
	require.Equal(t, "sqls-unf-1199", gotUnf.Name)
	require.LessOrEqual(t, unfDisk.DiskLoads()-unfBefore, int64(1), "unfiltered disk by-name lookup must be O(1)")

	// 3. Kind mismatch returns nil without error.
	wrongKind, ok, err := integrations.LoadRecordedSetMockByName(mm, models.HTTP, "sqls-unf-1199")
	require.NoError(t, err)
	require.True(t, ok)
	require.Nil(t, wrongKind)

	// 4. Closed disk propagates error fail-closed.
	require.NoError(t, filtDisk.Close())
	_, ok, err = integrations.LoadRecordedSetMockByName(mm, models.GENERIC, "sqls-filt-0001")
	require.True(t, ok)
	require.Error(t, err)

	// 5. Resident-only storage clears byName source to nil.
	a.clientMocks.Store(uint64(0), &ClientMockStorage{})
	a.readKindFromDisk()
	require.Equal(t, 2, p.byNameSetCalls)
	mm.SetUnFilteredMocks(nil)
	gotNil, ok, err := integrations.LoadRecordedSetMockByName(mm, models.GENERIC, "sqls-unf-1199")
	require.NoError(t, err)
	require.True(t, ok)
	require.Nil(t, gotNil)
}
