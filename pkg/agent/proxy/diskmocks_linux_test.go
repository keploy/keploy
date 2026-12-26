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

func TestPlanPageCacheHints_WritebackFromFirstChunkAndHighWaterEviction(t *testing.T) {
	const mib int64 = 1 << 20
	const container512 = 512 * mib
	const container1g = 1024 * mib

	// Without a container limit: no writeback and no eviction.
	p := planPageCacheHints(64*mib, 0, 0, 0, 450*mib)
	require.Zero(t, p.syncLen)
	require.Zero(t, p.evictLen)

	// Under 8 MiB step: waits for the 8 MiB chunk.
	p = planPageCacheHints(4*mib, 0, 0, container512, 300*mib)
	require.Zero(t, p.syncLen)
	require.Zero(t, p.evictLen)

	// Under 75% working-set (300 MiB <= 384 MiB in 512 MiB container):
	// neither writeback nor eviction runs so common workloads pay zero I/O stalls.
	p = planPageCacheHints(8*mib, 0, 0, container512, 300*mib)
	require.Zero(t, p.syncLen)
	require.Zero(t, p.evictLen)

	// 300 MiB set in 512 MiB container (or 250 MiB app cache + 150 MiB spill):
	// ws=140 MiB (<= 75% = 384 MiB): neither cleans nor evicts so replay stays page-cache hot.
	p = planPageCacheHints(190*mib, 182*mib, 0, container512, 140*mib)
	require.Zero(t, p.syncLen)
	require.Zero(t, p.evictLen)

	// 600 MiB app file cache + 300 MiB spill (or 700 MiB set) in 1 GiB container:
	// ws=200 MiB (<= 75% = 768 MiB): stays page-cache hot without premature cleaning or eviction.
	p = planPageCacheHints(400*mib, 392*mib, 0, container1g, 200*mib)
	require.Zero(t, p.syncLen)
	require.Zero(t, p.evictLen)

	// First crossing above 75% working-set (434 MiB > 384 MiB) with prevSynced=0:
	// starts non-blocking writeback for [0, endOff) and waits until a prior synced
	// range exists before evicting.
	p = planPageCacheHints(64*mib, 0, 0, container512, 434*mib)
	require.Equal(t, int64(0), p.syncStart)
	require.Equal(t, 64*mib, p.syncLen)
	require.Zero(t, p.evictLen)

	// Working-set memory at 434 MiB > 384 MiB (excess 50 MiB):
	// evicts already-written-out pages while leaving newest 32 MiB hot.
	p = planPageCacheHints(256*mib, 248*mib, 0, container512, 434*mib)
	require.Equal(t, 248*mib, p.syncStart)
	require.Equal(t, 8*mib, p.syncLen)
	require.Equal(t, int64(0), p.evictStart)
	require.Equal(t, 50*mib, p.evictLen)

	// Subsequent eviction re-hints up to 64 MiB before prevEvicted so pages
	// that finished async writeback since the prior call are dropped cleanly.
	p = planPageCacheHints(280*mib, 272*mib, 100*mib, container512, 424*mib)
	require.Equal(t, 36*mib, p.evictStart)
	require.Equal(t, 140*mib, p.newEvictedOff)

	// Extreme working-set pressure (480 MiB): never evicts past prevSynced or into
	// the newest 32 MiB hot tail.
	p = planPageCacheHints(64*mib, 56*mib, 0, container512, 480*mib)
	require.Equal(t, int64(56*mib), p.syncStart)
	require.Equal(t, 8*mib, p.syncLen)
	require.Equal(t, int64(0), p.evictStart)
	require.Equal(t, 32*mib, p.evictLen)
	require.Equal(t, 32*mib, p.newEvictedOff)
}

func TestReadCgroupMemorySampleFrom_SubtractsInactiveFile(t *testing.T) {
	dir := t.TempDir()
	curPath := filepath.Join(dir, "memory.current")
	statPath := filepath.Join(dir, "memory.stat")

	// 900 MiB memory.current with 700 MiB reclaimable inactive_file -> 200 MiB working set.
	const mib int64 = 1 << 20
	require.NoError(t, os.WriteFile(curPath, []byte("943718400\n"), 0o600))
	require.NoError(t, os.WriteFile(statPath, []byte("anon 180000000\nfile 734003200\ninactive_file 734003200\nactive_file 4096\n"), 0o600))
	tot, ws, ok := readCgroupMemorySampleFrom(curPath)
	require.True(t, ok)
	require.Equal(t, 900*mib, tot)
	require.Equal(t, 200*mib, ws)

	// cgroup v1 total_inactive_file fallback when inactive_file is absent.
	require.NoError(t, os.WriteFile(statPath, []byte("total_inactive_file 629145600\n"), 0o600))
	tot, ws, ok = readCgroupMemorySampleFrom(curPath)
	require.True(t, ok)
	require.Equal(t, 900*mib, tot)
	require.Equal(t, 300*mib, ws)

	// Missing memory.stat falls back conservatively to raw memory.current.
	require.NoError(t, os.Remove(statPath))
	tot, ws, ok = readCgroupMemorySampleFrom(curPath)
	require.True(t, ok)
	require.Equal(t, 900*mib, tot)
	require.Equal(t, 900*mib, ws)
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

	t.Run("Add hits 64 MiB floor then Flush and Finalize succeed with all accepted mocks readable", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("TMPDIR", tmp)
		lowSpace := false
		restore := SetDiskMocksStatfsForTest(
			func(string) (bool, int64, bool) {
				if lowSpace {
					return false, diskMocksMinFreeSpaceBytes / 2, true
				}
				return false, 1 << 30, true
			},
			func(*os.File) (int64, bool) {
				if lowSpace {
					return diskMocksMinFreeSpaceBytes / 2, true
				}
				return 1 << 30, true
			},
		)
		defer restore()

		d, err := NewDiskMocksWithBudget(zap.NewNop(), 0)
		require.NoError(t, err)
		defer func() { _ = d.Close() }()

		// Add 3 small mocks buffered in d.fileBuf while disk space is healthy.
		accepted := make([]string, 0, 3)
		for i := 0; i < 3; i++ {
			name := "add-ok-" + string(rune('a'+i))
			m := &models.Mock{
				Name: name,
				Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/" + name},
					HTTPResp: &models.HTTPResp{StatusCode: 200, Body: strings.Repeat("O", 2048)},
				},
			}
			require.NoError(t, d.Add(m))
			accepted = append(accepted, name)
		}

		// Disk drops below the 64 MiB floor while the 3 accepted mocks are still
		// sitting in d.fileBuf. Force freeSpaceCheckedOff reset by simulating a
		// >4 MiB payload or crossing the check step; here a 5 MiB mock crosses
		// diskMocksFreeSpaceCheckStep immediately.
		lowSpace = true
		bigMock := &models.Mock{
			Name: "add-refused-low-space",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:  &models.HTTPReq{Method: "GET", URL: "http://svc/big"},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: strings.Repeat("B", 5<<20)},
			},
		}
		err = d.Add(bigMock)
		require.ErrorIs(t, err, ErrDiskMocksLowDiskSpace)

		// Flush and Finalize MUST still succeed for all previously accepted
		// records even though free space is now below the soft 64 MiB floor.
		require.NoError(t, d.Flush())
		d.Finalize()

		got, err := d.LoadByNames(accepted)
		require.NoError(t, err)
		require.Len(t, got, len(accepted))
		for i, m := range got {
			require.Equal(t, accepted[i], m.Name)
			require.NoError(t, m.HydrateResponse())
			require.NotNil(t, m.Spec.HTTPResp)
			require.Equal(t, strings.Repeat("O", 2048), m.Spec.HTTPResp.Body)
		}
	})

	t.Run("no-floor index fallback prefers roomy directory over low-space /var/tmp", func(t *testing.T) {
		tmp := t.TempDir()
		cwdDir := t.TempDir()
		t.Setenv("TMPDIR", tmp)
		t.Chdir(cwdDir)

		restore := SetDiskMocksStatfsForTest(
			func(dir string) (bool, int64, bool) {
				switch filepath.Clean(dir) {
				case filepath.Clean(tmp):
					return true, 1 << 30, true // tmpfs primary
				case "/var/tmp":
					return false, diskMocksMinFreeSpaceBytes / 4, true // real disk, below floor
				case ".":
					return false, 1 << 30, true // real disk with room
				default:
					return false, 1 << 30, true
				}
			},
			nil,
		)
		defer restore()

		f, err := CreateRealDiskTempFileNoFloor("keploy-idx-prefer-roomy-*.tmp")
		require.NoError(t, err)
		name := f.Name()
		_ = f.Close()
		_ = os.Remove(name)
		absName, err := filepath.Abs(name)
		require.NoError(t, err)
		require.Equal(t, filepath.Clean(cwdDir), filepath.Clean(filepath.Dir(absName)),
			"no-floor fallback should pick roomy '.' before low-space /var/tmp, got %s", absName)

		// When all real-disk fallbacks are below the soft floor, no-floor still
		// succeeds on a real-disk directory (never tmpfs).
		restore2 := SetDiskMocksStatfsForTest(
			func(dir string) (bool, int64, bool) {
				if filepath.Clean(dir) == filepath.Clean(tmp) {
					return true, 1 << 30, true
				}
				return false, diskMocksMinFreeSpaceBytes / 4, true
			},
			nil,
		)
		defer restore2()

		f2, err := CreateRealDiskTempFileNoFloor("keploy-idx-low-fallback-*.tmp")
		require.NoError(t, err)
		name2 := f2.Name()
		_ = f2.Close()
		_ = os.Remove(name2)
		require.NotEqual(t, filepath.Clean(tmp), filepath.Clean(filepath.Dir(name2)))
	})
}
