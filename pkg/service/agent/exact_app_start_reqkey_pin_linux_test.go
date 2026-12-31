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

func TestAppStart_RequestKeyKindNotPinnedOver1024AndReachableByKey(t *testing.T) {
	cutoff := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	mkStartupMock := func(name string, kind models.Kind, ts time.Time, meta map[string]string) *models.Mock {
		return &models.Mock{
			Version: models.V1Beta1,
			Name:    name,
			Kind:    kind,
			Spec: models.MockSpec{
				Metadata:         meta,
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{
				Lifetime: models.LifetimePerTest,
			},
		}
	}

	t.Run("request_key_kind_without_window_extractor_stays_off_heap_and_found_by_key", func(t *testing.T) {
		// Simulates gRPC / HTTP/2 / Kafka / SQS: registered with
		// RegisterRequestKeys + RegisterExactPoolRequestKeyKind, NO WindowKeyExtractor.
		const kind models.Kind = "AppStartReqKeyOnlyProto"
		unregRK := models.RegisterRequestKeys(kind, func(m *models.Mock) []string {
			if m == nil {
				return nil
			}
			if k := m.Spec.Metadata["rk"]; k != "" {
				return []string{k}
			}
			return nil
		})
		defer unregRK()
		unregEP := integrations.RegisterExactPoolRequestKeyKind(kind)
		defer unregEP()
		unregWP := models.RegisterWindowPin(kind, func(m *models.Mock) bool {
			return m != nil && m.Spec.Metadata["force_pin"] == "true"
		})
		defer unregWP()

		disk, err := proxyPkg.NewDiskMocks(zap.NewNop())
		require.NoError(t, err)
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		disk.SetSortByReqTime()
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		const startupN = 1300 // exceeds unfilteredResidentLimit (1024)
		exactPinned := make([]string, 0, startupN+10)
		startupNames := make([]string, 0, startupN+10)
		for i := 0; i < startupN; i++ {
			name := fmt.Sprintf("start-rk-%04d", i)
			ts := cutoff.Add(-time.Duration(startupN-i+10) * time.Millisecond)
			key := fmt.Sprintf("op/%d", i%50)
			require.NoError(t, disk.Add(mkStartupMock(name, kind, ts, map[string]string{"rk": key})))
			exactPinned = append(exactPinned, name)
			startupNames = append(startupNames, name)
		}
		// Special recordings that MUST remain pinned resident:
		keyless := mkStartupMock("start-keyless", kind, cutoff.Add(-5*time.Millisecond), map[string]string{})
		oddTime := mkStartupMock("start-oddtime", kind, time.Date(2300, 1, 1, 0, 0, 0, 0, time.UTC), map[string]string{"rk": "op/odd"})
		undated := mkStartupMock("start-undated", kind, time.Time{}, map[string]string{"rk": "op/undated"})
		winPinned := mkStartupMock("start-winpinned", kind, cutoff.Add(-3*time.Millisecond), map[string]string{
			"rk":        "op/wp",
			"force_pin": "true",
		})
		protoPhase := mkStartupMock("start-protophase", kind, cutoff.Add(-2*time.Millisecond), map[string]string{
			"rk":   "op/proto",
			"type": "config",
		})
		require.True(t, protoPhase.IsProtocolPhase())
		for _, m := range []*models.Mock{keyless, oddTime, undated, winPinned, protoPhase} {
			require.NoError(t, disk.Add(m))
			exactPinned = append(exactPinned, m.Name)
			startupNames = append(startupNames, m.Name)
		}
		// Later-pause per-test recordings after cutoff (must NOT be served at app start,
		// yet MUST remain visible in RangeRecordedSetByKeys so nothing counts as never recorded).
		const postN = 50
		for i := 0; i < postN; i++ {
			name := fmt.Sprintf("post-test-%04d", i)
			ts := cutoff.Add(time.Duration(i+1) * time.Second)
			key := fmt.Sprintf("op/%d", i%50)
			require.NoError(t, disk.Add(mkStartupMock(name, kind, ts, map[string]string{"rk": key})))
		}
		disk.Finalize()

		a := &Agent{logger: zap.NewNop()}
		params := models.MockFilterParams{
			AfterTime:              models.BaseTime,
			BeforeTime:             cutoff.Add(time.Hour),
			FirstRecordedTestStart: cutoff,
			StartupMocks:           startupNames,
			BackgroundMocks:        startupNames,
		}
		loaded, reason, effPinned, protoCount, err := a.loadExactStagePoolPinned(disk, params, exactPinned, nil, true)
		require.NoError(t, err)
		require.Empty(t, reason, "request-key-paged kind must not trigger pinned_names_overflow")
		require.Equal(t, 5, effPinned, "only keyless, odd-time, undated, window-pinned, and protocol-phase stay pinned")
		require.Equal(t, 1, protoCount)

		loadedSet := make(map[string]bool, len(loaded))
		for _, m := range loaded {
			loadedSet[m.Name] = true
		}
		for _, mustPin := range []string{"start-keyless", "start-oddtime", "start-undated", "start-winpinned", "start-protophase"} {
			require.True(t, loadedSet[mustPin], "required special mock %s must be eagerly loaded", mustPin)
		}
		require.Less(t, len(loaded), 20, "the 1,300 keyed startup mocks must stay off-heap")

		// Background filter must also omit the 1,300 keyed startup mocks while keeping pinned ones.
		bgOut, _ := filterBackgroundNamesForExactPoolWindow(
			startupNames, nil, startupNames, nil, true, cutoff, unfilteredResidentLimit, disk, nil, nil, nil,
		)
		require.Less(t, len(bgOut), 20, "filterBackgroundNamesForExactPoolWindow must keep keyed startup mocks off-heap")

		// Wire ExactPoolWindow + MockManager and verify EVERY off-heap start recording
		// is reachable via RangeAppStartByKeys and RangeRecordedSetByKeys.
		st := &ClientMockStorage{diskMocks: disk}
		a.finalizeClientMocks(context.Background(), st)
		poolWin, err := proxyPkg.NewExactPoolWindow(disk, 32<<20, startupNames, true, cutoff, zap.NewNop())
		require.NoError(t, err)

		mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SeedStartupCutoff(cutoff)
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: cutoff, End: cutoff.Add(10 * time.Minute)},
		})
		mm.SetExactPoolWindow(poolWin)
		mm.SetRecordedOfKind(a.diskRecordedOfKind())
		mm.SetRecordedByKeysFilteredRequestsOnly(a.recordedSetByKeysFilteredRequestsOnlySource())
		metaSrc, allOnDisk := a.appStartDiskMetaSource()
		require.True(t, allOnDisk)
		mm.SetAppStartDiskMetaSource(metaSrc, allOnDisk)
		mm.SetAppStartRecordingSource(a.recordedSetByKeysSource())
		mm.SeedBackgroundRecordingsWithStartupOwned(nil, startupNames)
		mm.SetExplicitWorkerStartupMocks(startupNames)
		mm.SetMocksWithWindow(loaded, nil, models.BaseTime, cutoff.Add(time.Hour))
		mm.ServeExactBackground(models.RecordedWithS12Routing, startupNames, nil)
		mm.ServeExactPool(models.PoolKeyNone, startupNames)

		foundStart := make(map[string]bool, startupN)
		for bucket := 0; bucket < 50; bucket++ {
			k := fmt.Sprintf("op/%d", bucket)
			usedIdx, rerr := integrations.RangeAppStartByKeys(mm, kind, []string{k}, func(name string, load func() (*models.Mock, error)) bool {
				mk, lerr := load()
				require.NoError(t, lerr)
				if mk != nil {
					foundStart[mk.Name] = true
				}
				return true
			})
			require.NoError(t, rerr)
			require.True(t, usedIdx, "RangeAppStartByKeys must use key index for %s", k)
		}
		require.Equal(t, startupN, len(foundStart), "all 1,300 off-heap start recordings must be found via RangeAppStartByKeys (no post-cutoff leak)")
		for i := 0; i < startupN; i++ {
			require.True(t, foundStart[fmt.Sprintf("start-rk-%04d", i)])
		}
		for i := 0; i < postN; i++ {
			require.False(t, foundStart[fmt.Sprintf("post-test-%04d", i)], "later-pause recording must not appear at app start")
		}

		// RangeAllRecordedSetByKeys must see BOTH startup and post-cutoff recordings on disk
		// so nothing ever counts as never recorded because it stays off-heap.
		foundAll := make(map[string]bool, startupN+postN)
		for bucket := 0; bucket < 50; bucket++ {
			k := fmt.Sprintf("op/%d", bucket)
			usedIdx, rerr := integrations.RangeAllRecordedSetByKeys(mm, kind, []string{k}, func(name string, load func() (*models.Mock, error)) bool {
				mk, lerr := load()
				require.NoError(t, lerr)
				if mk != nil {
					foundAll[mk.Name] = true
				}
				return true
			})
			require.NoError(t, rerr)
			require.True(t, usedIdx)
		}
		require.Equal(t, startupN+postN, len(foundAll), "every on-disk recording must be visible to RangeAllRecordedSetByKeys")
	})

	t.Run("request_key_kind_with_curated_read_window_extractor_stays_off_heap", func(t *testing.T) {
		// Simulates PostgreSQL, MongoDB, and Redis: WindowKeyExtractor returns
		// pinned=true for writes/non-curated mocks, while RegisterRequestKeys +
		// RegisterExactPoolRequestKeyKind handle ExactPoolWindow paging.
		const kind models.Kind = "AppStartCuratedROProto"
		unregRK := models.RegisterRequestKeys(kind, func(m *models.Mock) []string {
			if m != nil && m.Spec.Metadata["rk"] != "" {
				return []string{m.Spec.Metadata["rk"]}
			}
			return nil
		})
		defer unregRK()
		unregEP := integrations.RegisterExactPoolRequestKeyKind(kind)
		defer unregEP()
		unregWE := integrations.RegisterWindowKeyExtractor(kind, func(m *models.Mock) ([]string, bool, uint8) {
			if m != nil && m.Spec.Metadata["curated_ro"] == "true" {
				return []string{"ro:" + m.Spec.Metadata["rk"]}, false, 0
			}
			return nil, true, 0
		})
		defer unregWE()

		disk, err := proxyPkg.NewDiskMocks(zap.NewNop())
		require.NoError(t, err)
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		disk.SetSortByReqTime()
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		const startupN = 1300
		exactPinned := make([]string, 0, startupN+2)
		for i := 0; i < startupN; i++ {
			name := fmt.Sprintf("pg-write-%04d", i)
			ts := cutoff.Add(-time.Duration(startupN-i+5) * time.Millisecond)
			require.NoError(t, disk.Add(mkStartupMock(name, kind, ts, map[string]string{"rk": fmt.Sprintf("tbl/%d", i%20)})))
			exactPinned = append(exactPinned, name)
		}
		require.NoError(t, disk.Add(mkStartupMock("pg-keyless-auth", kind, cutoff.Add(-2*time.Millisecond), map[string]string{})))
		exactPinned = append(exactPinned, "pg-keyless-auth")
		disk.Finalize()

		// Verify Pass-2 ExtractWindowKeys bit stays Pinned=true while ReqKeyPinned=false.
		meta0, ok, err := disk.LookupEntryMetaByName("pg-write-0000")
		require.NoError(t, err)
		require.True(t, ok)
		require.True(t, meta0.Pinned, "Pass-2 window pin must remain intact for UnfilteredWindow")
		require.False(t, meta0.ReqKeyPinned, "keyed dated startup mock must not be ReqKeyPinned")

		a := &Agent{logger: zap.NewNop()}
		params := models.MockFilterParams{
			AfterTime:              models.BaseTime,
			BeforeTime:             cutoff.Add(time.Hour),
			FirstRecordedTestStart: cutoff,
			StartupMocks:           exactPinned,
		}
		loaded, reason, effPinned, _, err := a.loadExactStagePoolPinned(disk, params, exactPinned, nil, true)
		require.NoError(t, err)
		require.Empty(t, reason)
		require.Equal(t, 1, effPinned, "only keyless auth stays pinned")
		require.Len(t, loaded, 1)
		require.Equal(t, "pg-keyless-auth", loaded[0].Name)
	})

	t.Run("unregistered_kind_stays_pinned_as_today", func(t *testing.T) {
		// Kind registered with RegisterRequestKeys ONLY (no RegisterExactPoolRequestKeyKind)
		// must stay pinned and hit pinned_names_overflow over 1,024.
		const kind models.Kind = "AppStartUnoptedProto"
		unregRK := models.RegisterRequestKeys(kind, func(m *models.Mock) []string {
			if m != nil && m.Spec.Metadata["rk"] != "" {
				return []string{m.Spec.Metadata["rk"]}
			}
			return nil
		})
		defer unregRK()

		disk, err := proxyPkg.NewDiskMocks(zap.NewNop())
		require.NoError(t, err)
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		disk.SetSortByReqTime()
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		const startupN = 1100
		exactPinned := make([]string, 0, startupN)
		for i := 0; i < startupN; i++ {
			name := fmt.Sprintf("unopt-%04d", i)
			ts := cutoff.Add(-time.Duration(startupN-i+5) * time.Millisecond)
			require.NoError(t, disk.Add(mkStartupMock(name, kind, ts, map[string]string{"rk": "k1"})))
			exactPinned = append(exactPinned, name)
		}
		disk.Finalize()

		a := &Agent{logger: zap.NewNop()}
		params := models.MockFilterParams{
			AfterTime:              models.BaseTime,
			BeforeTime:             cutoff.Add(time.Hour),
			FirstRecordedTestStart: cutoff,
			StartupMocks:           exactPinned,
		}
		_, reason, effPinned, _, err := a.loadExactStagePoolPinned(disk, params, exactPinned, nil, true)
		require.NoError(t, err)
		require.Equal(t, "pinned_names_overflow", reason)
		require.Equal(t, startupN, effPinned)
	})

	t.Run("unlisted_universally_pinned_overflow_falls_back_cleanly", func(t *testing.T) {
		const kind models.Kind = "AppStartReqKeyOverflowProto"
		unregRK := models.RegisterRequestKeys(kind, func(m *models.Mock) []string {
			if m != nil && m.Spec.Metadata["rk"] != "" {
				return []string{m.Spec.Metadata["rk"]}
			}
			return nil
		})
		defer unregRK()
		unregEP := integrations.RegisterExactPoolRequestKeyKind(kind)
		defer unregEP()
		unregWP := models.RegisterWindowPin(kind, func(m *models.Mock) bool {
			return m != nil && m.Spec.Metadata["force_pin"] == "true"
		})
		defer unregWP()

		disk, err := proxyPkg.NewDiskMocks(zap.NewNop())
		require.NoError(t, err)
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		disk.SetSortByReqTime()
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		for i := 0; i < unfilteredResidentLimit+5; i++ {
			name := fmt.Sprintf("wp-%04d", i)
			ts := cutoff.Add(-time.Duration(i+1) * time.Millisecond)
			require.NoError(t, disk.Add(mkStartupMock(name, kind, ts, map[string]string{
				"rk":        "op/wp",
				"force_pin": "true",
			})))
		}
		disk.Finalize()

		a := &Agent{logger: zap.NewNop()}
		params := models.MockFilterParams{
			AfterTime:              models.BaseTime,
			BeforeTime:             cutoff.Add(time.Hour),
			FirstRecordedTestStart: cutoff,
		}
		_, reason, _, _, err := a.loadExactStagePoolPinned(disk, params, nil, nil, true)
		require.NoError(t, err)
		require.Equal(t, "reqkey_pinned_overflow", reason)
	})
}
