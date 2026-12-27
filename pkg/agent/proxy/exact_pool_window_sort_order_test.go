package proxy

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func buildConsumeReusePoolFixtures(t *testing.T, count int, preSetSort func(i int) int64) ([]*models.Mock, []string, time.Time) {
	t.Helper()
	t0 := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	mocks := make([]*models.Mock, 0, count)
	names := make([]string, 0, count)
	for i := 0; i < count; i++ {
		nm := fmt.Sprintf("s0008-r%02d", i)
		mk := makeTestPoolHTTPMock(nm, "POST", "/v1/events", `{"k":0}`, t0.Add(time.Duration(i)*time.Millisecond))
		mk.TestModeInfo.Lifetime = models.LifetimePerTest
		mk.TestModeInfo.LifetimeDerived = true
		if preSetSort != nil {
			mk.TestModeInfo.SortOrder = preSetSort(i)
		}
		mocks = append(mocks, mk)
		names = append(names, nm)
	}
	return mocks, names, t0
}

func cloneMockSlice(src []*models.Mock) []*models.Mock {
	out := make([]*models.Mock, len(src))
	for i, m := range src {
		if m == nil {
			continue
		}
		cp := *m
		if m.Spec.Metadata != nil {
			cp.Spec.Metadata = make(map[string]string, len(m.Spec.Metadata))
			for k, v := range m.Spec.Metadata {
				cp.Spec.Metadata[k] = v
			}
		}
		out[i] = &cp
	}
	return out
}

// pickLowestSortOrder mimics a ConsumeReuse matcher selecting the first
// matching recording in canonical SortOrder across resident m.startup plus any
// off-heap giant-cohort chunks streamed from ExactPoolWindow.
func pickLowestSortOrder(mm *MockManager, pw *ExactPoolWindow, key string) *models.Mock {
	var best *models.Mock
	consider := func(mk *models.Mock) {
		if mk == nil || mk.Kind != models.HTTP {
			return
		}
		if best == nil || mk.TestModeInfo.SortOrder < best.TestModeInfo.SortOrder ||
			(mk.TestModeInfo.SortOrder == best.TestModeInfo.SortOrder && mk.TestModeInfo.ID < best.TestModeInfo.ID) {
			best = mk
		}
	}
	if pool, _, ok := mm.OutsideTestPool(models.HTTP); ok {
		for _, mk := range pool {
			consider(mk)
		}
	}
	if pw != nil {
		_ = pw.StreamOffHeapCohort(mm, models.HTTP, []string{key}, 64, func(chunk []*models.Mock) bool {
			for _, mk := range chunk {
				consider(mk)
			}
			return true
		})
	}
	return best
}

// TestExactPoolWindow_AdmitServedMock_SortCounterAbovePoolWindowSortBase proves
// that every ExactPoolWindow admission and stream entry point advances
// pkg.SortCounter above the highest stamped SortOrder (>= poolWindowSortBase)
// so subsequent pkg.GetNextSortNum calls never invert sort order below
// poolWindowSortBase.
func TestExactPoolWindow_AdmitServedMock_SortCounterAbovePoolWindowSortBase(t *testing.T) {
	registerTestHTTPExtractor(t)

	cases := []struct {
		name       string
		preSetSort func(i int) int64
	}{
		{name: "zero_preset_sort", preSetSort: nil},
		{name: "small_preset_sort", preSetSort: func(i int) int64 { return int64(500000 + i) }},
		{name: "boundary_and_above_base", preSetSort: func(i int) int64 {
			if i == 0 {
				return poolWindowSortBase - 1
			}
			if i == 1 {
				return poolWindowSortBase + 5
			}
			return int64(i + 1)
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mocks, names, t0 := buildConsumeReusePoolFixtures(t, 25, tc.preSetSort)

			disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
			require.NoError(t, err)
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(8 << 20)
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
			for _, mk := range mocks {
				require.NoError(t, disk.Add(mk))
			}
			require.NoError(t, disk.Flush())
			disk.Finalize()

			// Compute the highest stamped SortOrder that stampPoolWindowMock
			// produces for any entry in this store.
			var highestStamped int64
			for i, mk := range mocks {
				cp := *mk
				stampPoolWindowMock(&cp, i, 1)
				if cp.TestModeInfo.SortOrder > highestStamped {
					highestStamped = cp.TestModeInfo.SortOrder
				}
			}

			pkg.InitSortCounter(0)
			pw, err := NewExactPoolWindow(disk, 1<<20, names, true, t0.Add(time.Hour), zap.NewNop())
			require.NoError(t, err)
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactPoolWindow(pw)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
			mm.ServeExactPool(models.PoolKeyNone, names)

			key, _, _ := integrations.ExtractWindowKeys(mocks[0])
			require.NotEmpty(t, key)

			// 1. StreamOffHeapCohort + AdmitServedMock after InitSortCounter(0).
			pkg.InitSortCounter(0)
			var streamed []*models.Mock
			require.NoError(t, pw.StreamOffHeapCohort(mm, models.HTTP, key, 64, func(chunk []*models.Mock) bool {
				streamed = append(streamed, chunk...)
				return true
			}))
			require.Len(t, streamed, len(mocks))
			require.Greater(t, pkg.GetNextSortNum(), highestStamped,
				"StreamOffHeapCohort must leave SortCounter strictly above highest stamped SortOrder")

			pkg.InitSortCounter(0)
			require.NoError(t, pw.AdmitServedMock(mm, streamed[0]))
			require.Greater(t, pkg.GetNextSortNum(), highestStamped,
				"AdmitServedMock (first admit) must advance SortCounter strictly above highest stamped SortOrder")

			// 2. Already-resident AdmitServedMock after a mid-session reset.
			pkg.InitSortCounter(0)
			require.NoError(t, pw.AdmitServedMock(mm, streamed[0]))
			require.Greater(t, pkg.GetNextSortNum(), highestStamped,
				"AdmitServedMock (already resident) must advance SortCounter strictly above highest stamped SortOrder")

			// 3. EnsureCohortIn after reset.
			pkg.InitSortCounter(0)
			require.NoError(t, pw.EnsureCohort(mm, models.HTTP, key[0]))
			require.Greater(t, pkg.GetNextSortNum(), highestStamped,
				"EnsureCohort must advance SortCounter strictly above highest stamped SortOrder")

			// 4. PinKind after reset.
			pkg.InitSortCounter(0)
			require.NoError(t, pw.PinKind(mm, models.HTTP, "sort-counter-test"))
			require.Greater(t, pkg.GetNextSortNum(), highestStamped,
				"PinKind must advance SortCounter strictly above highest stamped SortOrder")
		})
	}
}

// TestExactPoolWindow_ConsumeReuseRotationMatchesResidentMemory reproduces
// Bug #3: serving ConsumeReuse mocks through ExactPoolWindow.AdmitServedMock
// followed by UpdateUnFilteredMock(SortOrder = pkg.GetNextSortNum()) must move
// each served mock to the BACK of m.startup and rotate identically to resident
// memory across multiple full passes (never inverting SortOrder to the front).
func TestExactPoolWindow_ConsumeReuseRotationMatchesResidentMemory(t *testing.T) {
	registerTestHTTPExtractor(t)

	for _, tc := range []struct {
		name     string
		lifetime models.Lifetime
	}{
		{name: "session_reuse", lifetime: models.LifetimeSession},
		{name: "per_test_reuse_gap_pool", lifetime: models.LifetimePerTest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const (
				poolSize   = 25
				totalCalls = 60
			)
			baseMocks, names, t0 := buildConsumeReusePoolFixtures(t, poolSize, nil)
			for _, mk := range baseMocks {
				mk.TestModeInfo.Lifetime = tc.lifetime
				mk.TestModeInfo.Consume = models.ConsumeReuse
			}
			keys, _, _ := integrations.ExtractWindowKeys(baseMocks[0])
			require.NotEmpty(t, keys)
			key := keys[0]

			// Run 1: eager resident memory baseline.
			pkg.InitSortCounter(0)
			memMM := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(memMM.Close)
			memMM.SetMocksWithWindow(nil, cloneMockSlice(baseMocks), models.BaseTime, t0.Add(time.Hour))
			memMM.ServeExactPool("gap-0", names)

			memSeq := make([]string, 0, totalCalls)
			for call := 0; call < totalCalls; call++ {
				picked := pickLowestSortOrder(memMM, nil, key)
				require.NotNil(t, picked, "resident call %d returned nil", call)
				memSeq = append(memSeq, picked.Name)
				upd := *picked
				upd.TestModeInfo.IsFiltered = false
				upd.TestModeInfo.SortOrder = pkg.GetNextSortNum()
				require.True(t, memMM.UpdateUnFilteredMock(picked, &upd), "resident update failed on call %d", call)
			}

			// Run 2: off-heap ExactPoolWindow path (matching giant-cohort stream +
			// AdmitServedMock + UpdateUnFilteredMock with pkg.GetNextSortNum).
			pkg.InitSortCounter(0)
			disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1)
			require.NoError(t, err)
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(8 << 20)
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
			for _, mk := range cloneMockSlice(baseMocks) {
				require.NoError(t, disk.Add(mk))
			}
			require.NoError(t, disk.Flush())
			disk.Finalize()

			pw, err := NewExactPoolWindow(disk, 1<<20, names, true, t0.Add(time.Hour), zap.NewNop())
			require.NoError(t, err)
			diskMM := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(diskMM.Close)
			diskMM.SetExactPoolWindow(pw)
			diskMM.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
			diskMM.ServeExactPool("gap-0", names)

			// Reset SortCounter just like replay.go / runner.go does per test set.
			pkg.InitSortCounter(0)

			diskSeq := make([]string, 0, totalCalls)
			for call := 0; call < totalCalls; call++ {
				picked := pickLowestSortOrder(diskMM, pw, key)
				require.NotNil(t, picked, "disk call %d returned nil", call)
				diskSeq = append(diskSeq, picked.Name)
				require.NoError(t, diskMM.AdmitWindowMock(picked))
				upd := *picked
				upd.TestModeInfo.IsFiltered = false
				upd.TestModeInfo.SortOrder = pkg.GetNextSortNum()
				require.True(t, diskMM.UpdateUnFilteredMock(picked, &upd), "disk update failed on call %d", call)
			}

			require.Equal(t, memSeq, diskSeq,
				"ExactPoolWindow ConsumeReuse rotation must match resident memory on every call")
		})
	}
}
