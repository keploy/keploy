//go:build linux

package proxy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestPlanPageCacheHints_WritebackFromFirstChunkAnd75PctEviction(t *testing.T) {
	const mib int64 = 1 << 20
	const container512 = 512 * mib

	// Without a container limit: no writeback and no eviction.
	p := planPageCacheHints(64*mib, 0, 0, 0, 450*mib)
	require.Zero(t, p.syncLen)
	require.Zero(t, p.evictLen)

	// Under 8 MiB step: waits for the 8 MiB chunk.
	p = planPageCacheHints(4*mib, 0, 0, container512, 300*mib)
	require.Zero(t, p.syncLen)
	require.Zero(t, p.evictLen)

	// First 8 MiB written: starts async writeback immediately, no eviction under 75% (384 MiB).
	p = planPageCacheHints(8*mib, 0, 0, container512, 300*mib)
	require.Equal(t, int64(0), p.syncStart)
	require.Equal(t, 8*mib, p.syncLen)
	require.Zero(t, p.evictLen)

	// Combined resident + file memory at 370 MiB < 384 MiB (75%): writes out without evicting.
	p = planPageCacheHints(190*mib, 182*mib, 0, container512, 370*mib)
	require.Equal(t, 182*mib, p.syncStart)
	require.Equal(t, 8*mib, p.syncLen)
	require.Zero(t, p.evictLen)

	// Combined memory at 456 MiB > 384 MiB (excess 72 MiB):
	// evicts [0, 72 MiB) which is already written out (<= 248 MiB) and leaves newest 32 MiB hot.
	p = planPageCacheHints(256*mib, 248*mib, 0, container512, 456*mib)
	require.Equal(t, 248*mib, p.syncStart)
	require.Equal(t, 8*mib, p.syncLen)
	require.Equal(t, int64(0), p.evictStart)
	require.Equal(t, 72*mib, p.evictLen)
	require.Equal(t, 72*mib, p.newEvictedOff)

	// Subsequent eviction re-hints up to 64 MiB before prevEvicted so pages
	// that finished async writeback since the prior call are dropped cleanly.
	p = planPageCacheHints(280*mib, 272*mib, 100*mib, container512, 424*mib)
	require.Equal(t, 36*mib, p.evictStart)
	require.Equal(t, 104*mib, p.evictLen)
	require.Equal(t, 140*mib, p.newEvictedOff)

	// Extreme memory pressure (500 MiB): never evicts past prevSynced or into
	// the newest 32 MiB hot tail.
	p = planPageCacheHints(64*mib, 56*mib, 0, container512, 500*mib)
	require.Equal(t, int64(56*mib), p.syncStart)
	require.Equal(t, 8*mib, p.syncLen)
	require.Equal(t, int64(0), p.evictStart)
	require.Equal(t, 32*mib, p.evictLen)
	require.Equal(t, 32*mib, p.newEvictedOff)
}

func TestDiskMocks_NeverUsesTmpfsAndEnforcesFreeSpaceFloor(t *testing.T) {
	t.Run("all tmpfs candidates refuse to open spill file", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("TMPDIR", tmp)
		restore := SetDiskMocksStatfsForTest(
			func(string) (bool, int64, bool) { return true, 1 << 30, true },
			nil,
		)
		defer restore()

		d, err := NewDiskMocksWithBudget(zap.NewNop(), 4<<20)
		require.Nil(t, d)
		require.ErrorIs(t, err, ErrDiskMocksTmpfsUnavailable)
	})

	t.Run("tmpfs primary falls back to real disk directory", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("TMPDIR", tmp)
		restore := SetDiskMocksStatfsForTest(
			func(dir string) (bool, int64, bool) {
				if filepath.Clean(dir) == filepath.Clean(tmp) {
					return true, 1 << 30, true
				}
				return false, 1 << 30, true
			},
			func(*os.File) (int64, bool) { return 1 << 30, true },
		)
		defer restore()

		d, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
		require.NoError(t, err)
		defer func() { _ = d.Close() }()
		require.NotNil(t, d)
	})

	t.Run("low free space at open refuses with ErrDiskMocksLowDiskSpace", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("TMPDIR", tmp)
		restore := SetDiskMocksStatfsForTest(
			func(string) (bool, int64, bool) { return false, diskMocksMinFreeSpaceBytes - 1, true },
			nil,
		)
		defer restore()

		d, err := NewDiskMocksWithBudget(zap.NewNop(), 4<<20)
		require.Nil(t, d)
		require.ErrorIs(t, err, ErrDiskMocksLowDiskSpace)
	})

	t.Run("mid-stream free space drop fails write without losing mock response", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("TMPDIR", tmp)
		restore := SetDiskMocksStatfsForTest(
			func(string) (bool, int64, bool) { return false, 1 << 30, true },
			func(*os.File) (int64, bool) { return diskMocksMinFreeSpaceBytes / 2, true },
		)
		defer restore()

		d, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
		require.NoError(t, err)
		defer func() { _ = d.Close() }()

		body := strings.Repeat("L", 32*1024)
		m := &models.Mock{
			Name: "low-space-http",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/low"},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: body},
			},
		}
		_, _, sErr := d.SpillResponseDeferred(m)
		if sErr == nil {
			_, sErr = d.FlushPendingSpills()
		}
		require.ErrorIs(t, sErr, ErrDiskMocksLowDiskSpace)
		require.NotNil(t, m.Spec.HTTPResp, "mock response must stay intact in RAM when free-space floor aborts write")
		require.Equal(t, body, m.Spec.HTTPResp.Body)

		// A subsequent small write MUST still re-check fstatfs (failed check
		// must not advance freeSpaceCheckedOff and bypass the floor for 4 MiB).
		m2 := &models.Mock{
			Name: "low-space-http-second",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/low2"},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: strings.Repeat("S", 16*1024)},
			},
		}
		_, _, sErr2 := d.SpillResponseDeferred(m2)
		if sErr2 == nil {
			_, sErr2 = d.FlushPendingSpills()
		}
		require.ErrorIs(t, sErr2, ErrDiskMocksLowDiskSpace)
		require.NotNil(t, m2.Spec.HTTPResp)
	})
}
