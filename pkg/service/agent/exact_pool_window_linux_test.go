//go:build linux

package agent

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	_ "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

type gateAPoolWindowProxy struct {
	*f2PoolWindowProxy
}

func (p *gateAPoolWindowProxy) SeedBackgroundRecordingsWithStartupOwned(recs []models.BackgroundRecording, extraStartup []string) {
	p.mm.SeedBackgroundRecordingsWithStartupOwned(recs, extraStartup)
}

func newGateAPoolWindowProxy() *gateAPoolWindowProxy {
	return &gateAPoolWindowProxy{f2PoolWindowProxy: &f2PoolWindowProxy{servingProxy: newServingProxy()}}
}

func makeGateAHTTPMock(name, method, path, body string, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "Http",
				models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method:     models.Method(method),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://127.0.0.1:8097" + path,
				Header:     map[string]string{"Host": "127.0.0.1:8097"},
				Body:       body,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header:     map[string]string{"Content-Type": "text/plain"},
				Body:       "resp-" + name,
			},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
	}
}

func stageDiskMocksForGateA(t *testing.T, ctx context.Context, a *Agent, mocks []*models.Mock) *proxyPkg.DiskMocks {
	t.Helper()
	disk, err := proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 8<<20)
	require.NoError(t, err)
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(32 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	for _, mk := range mocks {
		require.NoError(t, disk.Add(mk))
	}
	require.NoError(t, disk.Flush())
	disk.Finalize()
	a.finalizeClientMocks(ctx, &ClientMockStorage{diskMocks: disk})
	return disk
}

// TestExactPoolWindowGateA_3300Start_27000Pause_StagingCountAndMixedKindSafety
// verifies large-startup staging bounds and mixed-protocol safety:
//   - Staging 3,300 pre-cutoff startup HTTP/1.1 recordings + 27,000 pause
//     recordings (30,300 total) with all 3,300 named in StartupMocks and
//     BackgroundMocks activates ExactPoolWindow (no pinned_names_overflow) and
//     decodes at most start pins + window budget at staging, never 30,000.
//   - Omitted plain StartupMocks still retain startupOwned identity in open
//     tests, non-key-paged startup mocks in a mixed-protocol set remain eagerly
//     loaded, and > 1,024 truly required workers still fall back cleanly.
func TestExactPoolWindowGateA_3300Start_27000Pause_StagingCountAndMixedKindSafety(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: t0.Add(10 * time.Minute), End: t0.Add(10*time.Minute + 5*time.Second)},
		{TestCase: "test-2", Start: t0.Add(20 * time.Minute), End: t0.Add(20*time.Minute + 5*time.Second)},
	}

	const (
		numStart = 3300
		numPause = 27000
	)

	t.Run("3300_http_start_plus_27000_pause_decodes_zero_at_staging", func(t *testing.T) {
		core, logs := observer.New(zapcore.DebugLevel)
		a, _ := wireAgent(t, models.MODE_TEST)
		a.logger = zap.New(core)
		p := newGateAPoolWindowProxy()
		a.Proxy = p

		all := make([]*models.Mock, 0, numStart+numPause+2)
		startupNames := make([]string, 0, numStart)
		bgNames := make([]string, 0, numStart)
		poolNames := make([]string, 0, numStart+numPause)

		// 3,300 pre-cutoff HTTP/1.1 startup mocks.
		for i := 0; i < numStart; i++ {
			name := fmt.Sprintf("http-boot-%05d", i)
			ts := t0.Add(time.Duration(i) * time.Millisecond)
			all = append(all, makeGateAHTTPMock(name, "GET", fmt.Sprintf("/boot/%d", i%32), "", ts))
			startupNames = append(startupNames, name)
			bgNames = append(bgNames, name)
			poolNames = append(poolNames, name)
		}
		// 1 own mock for test-1.
		all = append(all, makeGateAHTTPMock("own-test-1", "GET", "/own/1", "", windows[0].Start.Add(time.Second)))
		// 27,000 pause mocks (between test-1 and test-2, and after test-2).
		for i := 0; i < numPause; i++ {
			name := fmt.Sprintf("http-pause-%05d", i)
			var ts time.Time
			if i < numPause/2 {
				ts = windows[0].End.Add(time.Second + time.Duration(i)*time.Microsecond)
			} else {
				ts = windows[1].End.Add(time.Second + time.Duration(i-numPause/2)*time.Microsecond)
			}
			all = append(all, makeGateAHTTPMock(name, "GET", fmt.Sprintf("/pause/%d", i%64), "", ts))
			poolNames = append(poolNames, name)
		}

		disk := stageDiskMocksForGateA(t, ctx, a, all)
		loadsBefore := disk.DiskLoads()

		params := models.MockFilterParams{
			AfterTime:              models.BaseTime,
			BeforeTime:             windows[1].End.Add(time.Hour),
			FirstRecordedTestStart: windows[0].Start,
			RecordedWindows:        windows,
			StrictMockWindow:       true,
			BackgroundMocks:        bgNames,
			StartupMocks:           startupNames,
			ExactStaging:           true,
			Exact: &models.ExactServing{
				Stage: true,
				Pool:  poolNames,
				Order: []string{"test-1", "test-2"},
			},
		}
		require.NoError(t, a.UpdateMockParams(ctx, params))
		require.NotNil(t, p.mm.ActiveExactPoolWindow(), "3,300 startup + 27,000 pause HTTP/1.1 mocks must activate ExactPoolWindow instead of pinned_names_overflow")

		// Staging must decode at most start pins + window budget, never 30,000.
		stagedLoads := disk.DiskLoads() - loadsBefore
		require.LessOrEqual(t, stagedLoads, int64(unfilteredResidentLimit), "staging decoded %d mocks from disk (want <= %d, never 30,000)", stagedLoads, unfilteredResidentLimit)

		// Startup tier in RAM must stay empty/bounded (0 plain HTTP data mocks eagerly decoded).
		stResident, err := p.mm.GetStartupMocks()
		require.NoError(t, err)
		require.Empty(t, stResident, "plain HTTP startup mocks must stay off-heap on ExactPoolWindow")

		// No fallback warnings may have been logged.
		require.Empty(t, logs.FilterLevelExact(zapcore.WarnLevel).FilterMessage("exact pool window fell back to eager staging").All())

		// Omitted key-paged startup mocks must stay off-heap in MockManager.background.
		call := p.mm.MarkCallRound()
		require.Empty(t, integrations.BackgroundRecordingsAt(p.mm, call, models.HTTP), "key-paged StartupMocks must not be decoded into MockManager.background when preCutoffOffHeap is active")
	})

	t.Run("mixed_protocol_3300_http_plus_2_http2_keeps_http2_eager", func(t *testing.T) {
		core, logs := observer.New(zapcore.DebugLevel)
		a, _ := wireAgent(t, models.MODE_TEST)
		a.logger = zap.New(core)
		p := newGateAPoolWindowProxy()
		a.Proxy = p

		all := make([]*models.Mock, 0, numStart+2000+4)
		startupNames := make([]string, 0, numStart+2)
		bgNames := make([]string, 0, numStart+2)
		poolNames := make([]string, 0, numStart+2000+2)

		// 2 non-key-paged (HTTP/2) startup mocks first, plus 3,300 HTTP startup mocks.
		for i := 0; i < 2; i++ {
			name := fmt.Sprintf("h2-boot-%d", i)
			ts := t0.Add(time.Duration(i) * time.Millisecond)
			all = append(all, &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.HTTP2,
				Name:    name,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "Http2"},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
					HTTP2Req:         &models.HTTP2Req{Method: models.Method("GET"), URL: fmt.Sprintf("/h2/boot/%d", i)},
					HTTP2Resp:        &models.HTTP2Resp{StatusCode: 200, Body: "h2-ok"},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			})
			startupNames = append(startupNames, name)
			bgNames = append(bgNames, name)
			poolNames = append(poolNames, name)
		}
		for i := 0; i < numStart; i++ {
			name := fmt.Sprintf("http-boot-%05d", i)
			ts := t0.Add(time.Duration(i+10) * time.Millisecond)
			all = append(all, makeGateAHTTPMock(name, "GET", fmt.Sprintf("/boot/%d", i%32), "", ts))
			startupNames = append(startupNames, name)
			bgNames = append(bgNames, name)
			poolNames = append(poolNames, name)
		}
		for i := 0; i < 2000; i++ {
			name := fmt.Sprintf("http-pause-%05d", i)
			ts := windows[0].End.Add(time.Second + time.Duration(i)*time.Microsecond)
			all = append(all, makeGateAHTTPMock(name, "GET", fmt.Sprintf("/pause/%d", i%64), "", ts))
			poolNames = append(poolNames, name)
		}

		_ = stageDiskMocksForGateA(t, ctx, a, all)
		params := models.MockFilterParams{
			AfterTime:              models.BaseTime,
			BeforeTime:             windows[1].End.Add(time.Hour),
			FirstRecordedTestStart: windows[0].Start,
			RecordedWindows:        windows,
			StrictMockWindow:       true,
			BackgroundMocks:        bgNames,
			StartupMocks:           startupNames,
			ExactStaging:           true,
			Exact: &models.ExactServing{
				Stage: true,
				Pool:  poolNames,
				Order: []string{"test-1", "test-2"},
			},
		}
		require.NoError(t, a.UpdateMockParams(ctx, params))
		require.NotNil(t, p.mm.ActiveExactPoolWindow())

		stResident, err := p.mm.GetStartupMocks()
		require.NoError(t, err)
		require.Len(t, stResident, 2, "only the 2 non-key-paged HTTP/2 startup mocks must be eagerly resident")
		require.Empty(t, logs.FilterLevelExact(zapcore.WarnLevel).FilterMessage("exact pool window fell back to eager staging").All())

		call := p.mm.MarkCallRound()
		require.Empty(t, integrations.BackgroundRecordingsAt(p.mm, call, models.HTTP))
		require.Len(t, integrations.BackgroundRecordingsAt(p.mm, call, models.HTTP2), 2)
	})

	t.Run("truly_required_workers_over_limit_still_pin_and_fallback_with_warning", func(t *testing.T) {
		core, logs := observer.New(zapcore.DebugLevel)
		a, _ := wireAgent(t, models.MODE_TEST)
		a.logger = zap.New(core)
		p := newGateAPoolWindowProxy()
		a.Proxy = p

		const totalMocks = 5500
		const reqWorkers = 1050 // > unfilteredResidentLimit (1024), required (Optional=false, Place="")
		all := make([]*models.Mock, 0, totalMocks)
		workers := make([]models.MockEntry, 0, reqWorkers)
		poolNames := make([]string, 0, totalMocks)
		for i := 0; i < totalMocks; i++ {
			name := fmt.Sprintf("http-req-%05d", i)
			ts := windows[0].End.Add(time.Second + time.Duration(i)*time.Microsecond)
			all = append(all, makeGateAHTTPMock(name, "GET", fmt.Sprintf("/w/%d", i%16), "", ts))
			poolNames = append(poolNames, name)
			if i < reqWorkers {
				workers = append(workers, models.MockEntry{Name: name, Kind: string(models.HTTP)})
			}
		}

		_ = stageDiskMocksForGateA(t, ctx, a, all)
		params := models.MockFilterParams{
			AfterTime:              models.BaseTime,
			BeforeTime:             windows[1].End.Add(time.Hour),
			FirstRecordedTestStart: windows[0].Start,
			RecordedWindows:        windows,
			StrictMockWindow:       true,
			ExactStaging:           true,
			Exact: &models.ExactServing{
				Stage:  true,
				Pool:   poolNames,
				Worker: workers,
				Order:  []string{"test-1", "test-2"},
			},
		}
		require.NoError(t, a.UpdateMockParams(ctx, params))
		require.Nil(t, p.mm.ActiveExactPoolWindow(), ">1,024 truly required workers must still fall back to eager staging")

		warns := logs.FilterLevelExact(zapcore.WarnLevel).FilterMessage("exact pool window fell back to eager staging").All()
		require.Len(t, warns, 1, "fallback affecting >5,000 recordings must log at Warn level")
		require.Equal(t, "pinned_names_overflow", warns[0].ContextMap()["reason"])
		require.Greater(t, warns[0].ContextMap()["affected"], int64(5000))
	})
}

// TestExactPoolWindowGateA_FallbackLogsWarningOver5000AndDebugUnder5000
// verifies that falling back to eager staging logs a WARNING with its reason
// whenever > 5,000 recordings are affected, and stays at Debug for smaller
// sets (<= 5,000).
func TestExactPoolWindowGateA_FallbackLogsWarningOver5000AndDebugUnder5000(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: t0.Add(10 * time.Minute), End: t0.Add(10*time.Minute + 5*time.Second)},
	}

	t.Run("over_5000_mock_window_disabled_logs_warning", func(t *testing.T) {
		t.Setenv("KEPLOY_MOCK_WINDOW", "0")
		core, logs := observer.New(zapcore.DebugLevel)
		a, _ := wireAgent(t, models.MODE_TEST)
		a.logger = zap.New(core)
		p := newGateAPoolWindowProxy()
		a.Proxy = p

		const n = 5200
		all := make([]*models.Mock, 0, n)
		poolNames := make([]string, 0, n)
		for i := 0; i < n; i++ {
			name := fmt.Sprintf("http-w-%05d", i)
			ts := windows[0].End.Add(time.Second + time.Duration(i)*time.Microsecond)
			all = append(all, makeGateAHTTPMock(name, "GET", fmt.Sprintf("/w/%d", i%16), "", ts))
			poolNames = append(poolNames, name)
		}
		_ = stageDiskMocksForGateA(t, ctx, a, all)

		require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime:              models.BaseTime,
			BeforeTime:             windows[0].End.Add(time.Hour),
			FirstRecordedTestStart: windows[0].Start,
			RecordedWindows:        windows,
			ExactStaging:           true,
			Exact: &models.ExactServing{
				Stage: true,
				Pool:  poolNames,
				Order: []string{"test-1"},
			},
		}))
		warns := logs.FilterLevelExact(zapcore.WarnLevel).FilterMessage("exact pool window fell back to eager staging").All()
		require.Len(t, warns, 1)
		require.Equal(t, "mock_window_disabled", warns[0].ContextMap()["reason"])
		require.EqualValues(t, n, warns[0].ContextMap()["affected"])
	})

	t.Run("over_5000_non_key_paged_kind_logs_warning", func(t *testing.T) {
		core, logs := observer.New(zapcore.DebugLevel)
		a, _ := wireAgent(t, models.MODE_TEST)
		a.logger = zap.New(core)
		p := newGateAPoolWindowProxy()
		a.Proxy = p

		const n = 5200
		all := make([]*models.Mock, 0, n)
		poolNames := make([]string, 0, n)
		for i := 0; i < n; i++ {
			name := fmt.Sprintf("redis-w-%05d", i)
			ts := windows[0].End.Add(time.Second + time.Duration(i)*time.Microsecond)
			all = append(all, makeBetweenRedisMock(name, fmt.Sprintf("k-%d", i), ts))
			poolNames = append(poolNames, name)
		}
		_ = stageDiskMocksForGateA(t, ctx, a, all)

		require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime:              models.BaseTime,
			BeforeTime:             windows[0].End.Add(time.Hour),
			FirstRecordedTestStart: windows[0].Start,
			RecordedWindows:        windows,
			ExactStaging:           true,
			Exact: &models.ExactServing{
				Stage: true,
				Pool:  poolNames,
				Order: []string{"test-1"},
			},
		}))
		warns := logs.FilterLevelExact(zapcore.WarnLevel).FilterMessage("exact pool window fell back to eager staging").All()
		require.Len(t, warns, 1)
		require.Equal(t, "no_key_paged_kind_over_limit", warns[0].ContextMap()["reason"])
		require.EqualValues(t, n, warns[0].ContextMap()["affected"])
	})

	t.Run("under_5000_stays_debug_not_warning", func(t *testing.T) {
		t.Setenv("KEPLOY_MOCK_WINDOW", "0")
		core, logs := observer.New(zapcore.DebugLevel)
		a, _ := wireAgent(t, models.MODE_TEST)
		a.logger = zap.New(core)
		p := newGateAPoolWindowProxy()
		a.Proxy = p

		// 1,200 mocks with 16 KiB bodies -> >16 MiB decoded trigger, but <=5,000 affected.
		const n = 1200
		bigBody := strings.Repeat("a", 16*1024)
		all := make([]*models.Mock, 0, n)
		poolNames := make([]string, 0, n)
		for i := 0; i < n; i++ {
			name := fmt.Sprintf("http-small-%04d", i)
			ts := windows[0].End.Add(time.Second + time.Duration(i)*time.Microsecond)
			all = append(all, makeGateAHTTPMock(name, "GET", fmt.Sprintf("/s/%d", i%16), bigBody, ts))
			poolNames = append(poolNames, name)
		}
		_ = stageDiskMocksForGateA(t, ctx, a, all)

		require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime:              models.BaseTime,
			BeforeTime:             windows[0].End.Add(time.Hour),
			FirstRecordedTestStart: windows[0].Start,
			RecordedWindows:        windows,
			ExactStaging:           true,
			Exact: &models.ExactServing{
				Stage: true,
				Pool:  poolNames,
				Order: []string{"test-1"},
			},
		}))
		require.Empty(t, logs.FilterLevelExact(zapcore.WarnLevel).FilterMessage("exact pool window fell back to eager staging").All())
		debugs := logs.FilterLevelExact(zapcore.DebugLevel).FilterMessage("exact pool window fell back to eager staging").All()
		require.Len(t, debugs, 1)
		require.Equal(t, "mock_window_disabled", debugs[0].ContextMap()["reason"])
	})
}

// TestExactPoolWindowGateA_DerivedWorkerUnlistedListedKeployMockAndDeclarableParity
// covers the pre-cutoff off-heap ExactPoolWindow invariants:
//   - Derived pre-cutoff recordings in Exact.Worker (Place=="", Optional==false
//     from models.DeriveWindowMappingsWith) stay off-heap on ExactPoolWindow
//     whether 0, 1, or all 3,300 appear in StartupMocks, without dropping a
//     single required worker name.
//   - stageForExactServing (keploy mock path) also keeps 3,300 pre-cutoff
//     startup mocks off-heap on ExactPoolWindow.
//   - Startup-declarable parity: non-declarable HTTP (X-Amz-Target), MySQL,
//     declared sessionCalls HTTP, and unlisted derived worker mocks never
//     become startupOwned, while declarable plain HTTP StartupMocks do.
//   - Fallback logs report exact per-list pinned breakdown and never double-
//     count names appearing in both alsoLoad and pre_cutoff.
func TestExactPoolWindowGateA_DerivedWorkerUnlistedListedKeployMockAndDeclarableParity(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "test-1", Start: t0.Add(10 * time.Minute), End: t0.Add(10*time.Minute + 5*time.Second)},
		{TestCase: "test-2", Start: t0.Add(20 * time.Minute), End: t0.Add(20*time.Minute + 5*time.Second)},
	}
	const (
		numStart = 3300
		numPause = 27000
	)

	buildDerivedSet := func() ([]*models.Mock, models.WindowMappings, []string) {
		all := make([]*models.Mock, 0, numStart+numPause+2)
		wmocks := make([]models.WindowedMock, 0, numStart+numPause+2)
		startNames := make([]string, 0, numStart)
		for i := 0; i < numStart; i++ {
			name := fmt.Sprintf("drv-boot-%05d", i)
			ts := t0.Add(time.Duration(i) * time.Millisecond)
			mk := makeGateAHTTPMock(name, "GET", fmt.Sprintf("/drv/boot/%d", i%32), "", ts)
			all = append(all, mk)
			wmocks = append(wmocks, models.WindowedMock{Name: name, Kind: models.HTTP, At: ts, Res: ts.Add(time.Millisecond), Place: ts, TestMock: true})
			startNames = append(startNames, name)
		}
		for i := 0; i < numPause; i++ {
			name := fmt.Sprintf("drv-pause-%05d", i)
			ts := windows[0].End.Add(time.Second + time.Duration(i)*time.Microsecond)
			mk := makeGateAHTTPMock(name, "GET", fmt.Sprintf("/drv/pause/%d", i%64), "", ts)
			all = append(all, mk)
			wmocks = append(wmocks, models.WindowedMock{Name: name, Kind: models.HTTP, At: ts, Res: ts.Add(time.Millisecond), Place: ts, TestMock: true})
		}
		own1 := makeGateAHTTPMock("drv-own-t1", "GET", "/drv/own/1", "", windows[0].Start.Add(time.Second))
		all = append(all, own1)
		wmocks = append(wmocks, models.WindowedMock{Name: own1.Name, Kind: models.HTTP, At: own1.Spec.ReqTimestampMock, Res: own1.Spec.ResTimestampMock, Place: own1.Spec.ReqTimestampMock, TestMock: true})
		derived := models.DeriveWindowMappingsWith(windows, wmocks, models.DeriveOptions{OmitFormattedTimestamps: true})
		return all, derived, startNames
	}

	for _, tc := range []struct {
		name        string
		startupList func(all []string) []string
		wantOwned0  bool
		wantOwned10 bool
	}{
		{name: "unlisted_zero_startup_list", startupList: func(_ []string) []string { return nil }, wantOwned0: false, wantOwned10: false},
		{name: "one_of_3300_listed", startupList: func(all []string) []string { return all[:1] }, wantOwned0: true, wantOwned10: false},
		{name: "complete_3300_listed", startupList: func(all []string) []string { return all }, wantOwned0: true, wantOwned10: true},
	} {
		t.Run("derived_worker_"+tc.name, func(t *testing.T) {
			core, logs := observer.New(zapcore.DebugLevel)
			a, _ := wireAgent(t, models.MODE_TEST)
			a.logger = zap.New(core)
			p := newGateAPoolWindowProxy()
			a.Proxy = p

			all, derived, startNames := buildDerivedSet()
			// Sanity: DeriveWindowMappingsWith puts all 3,300 pre-cutoff mocks in
			// derived.Worker with Place=="" and Optional==false.
			prePlaceEmpty := 0
			for _, e := range derived.Worker {
				if e.Place == "" && !e.Optional {
					prePlaceEmpty++
				}
			}
			require.Equal(t, numStart, prePlaceEmpty)

			disk := stageDiskMocksForGateA(t, ctx, a, all)
			beforeLoads := disk.DiskLoads()

			stList := tc.startupList(startNames)
			bgList := make([]string, 0, len(derived.Worker))
			for _, e := range derived.Worker {
				bgList = append(bgList, e.Name)
			}

			require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
				AfterTime:              models.BaseTime,
				BeforeTime:             windows[1].End.Add(time.Hour),
				FirstRecordedTestStart: windows[0].Start,
				RecordedWindows:        windows,
				BackgroundMocks:        bgList,
				StartupMocks:           stList,
				StrictMockWindow:       true,
				ExactStaging:           true,
				Exact: &models.ExactServing{
					Stage:  true,
					Worker: derived.Worker,
					Order:  []string{"test-1", "test-2"},
				},
			}))

			require.NotNil(t, p.mm.ActiveExactPoolWindow(), "ExactPoolWindow must activate for derived pre-cutoff worker mocks (%s)", tc.name)
			require.Empty(t, logs.FilterMessage("exact pool window fell back to eager staging").All())
			require.Equal(t, int64(0), disk.DiskLoads()-beforeLoads, "derived pre-cutoff HTTP start mocks must not decode at staging")

			call := integrations.NewCallRound(p.mm.StagingEpoch(), nil).InView(true, true)
			require.Equal(t, tc.wantOwned0, p.mm.OwnsStartup(call, startNames[0]))
			require.Equal(t, tc.wantOwned10, p.mm.OwnsStartup(call, startNames[10]))
		})
	}

	t.Run("stage_for_exact_serving_keploy_mock_path_3300_start_offheap", func(t *testing.T) {
		core, logs := observer.New(zapcore.DebugLevel)
		a, _ := wireAgent(t, models.MODE_TEST)
		a.logger = zap.New(core)
		p := newGateAPoolWindowProxy()
		a.Proxy = p

		all := make([]*models.Mock, 0, numStart+numPause)
		startNames := make([]string, 0, numStart)
		poolNames := make([]string, 0, numStart+numPause)
		for i := 0; i < numStart; i++ {
			name := fmt.Sprintf("kmock-boot-%05d", i)
			ts := t0.Add(time.Duration(i) * time.Millisecond)
			all = append(all, makeGateAHTTPMock(name, "GET", fmt.Sprintf("/km/boot/%d", i%32), "", ts))
			startNames = append(startNames, name)
			poolNames = append(poolNames, name)
		}
		for i := 0; i < numPause; i++ {
			name := fmt.Sprintf("kmock-pause-%05d", i)
			ts := windows[0].End.Add(time.Second + time.Duration(i)*time.Microsecond)
			all = append(all, makeGateAHTTPMock(name, "GET", fmt.Sprintf("/km/pause/%d", i%64), "", ts))
			poolNames = append(poolNames, name)
		}
		disk := stageDiskMocksForGateA(t, ctx, a, all)
		beforeLoads := disk.DiskLoads()

		a.provenMu.Lock()
		a.proven.firstRecorded = windows[0].Start
		a.proven.pool = map[string][]string{models.PoolKeyNone: poolNames}
		a.proven.background = startNames
		a.provenMu.Unlock()

		staged, err := a.stageForExactServing(ctx)
		require.NoError(t, err)
		require.True(t, staged)
		require.NotNil(t, p.mm.ActiveExactPoolWindow(), "stageForExactServing (keploy mock) must activate ExactPoolWindow for 3,300 startup mocks")
		require.Empty(t, logs.FilterMessage("exact pool window fell back to eager staging").All())
		require.Equal(t, int64(0), disk.DiskLoads()-beforeLoads)
	})

	t.Run("startup_declarable_and_session_calls_parity", func(t *testing.T) {
		core, logs := observer.New(zapcore.DebugLevel)
		a, _ := wireAgent(t, models.MODE_TEST)
		a.logger = zap.New(core)
		p := newGateAPoolWindowProxy()
		a.Proxy = p

		t.Cleanup(func() { models.SetSessionCalls(nil) })

		all := make([]*models.Mock, 0, numStart+2)
		startNames := make([]string, 0, numStart+2)
		poolNames := make([]string, 0, numStart+2)
		padBody := strings.Repeat("d", 6*1024)
		for i := 0; i < numStart; i++ {
			name := fmt.Sprintf("decl-http-%05d", i)
			ts := t0.Add(time.Duration(i) * time.Millisecond)
			mk := makeGateAHTTPMock(name, "GET", fmt.Sprintf("/decl/plain/%d", i%32), padBody, ts)
			all = append(all, mk)
			startNames = append(startNames, name)
			poolNames = append(poolNames, name)
		}
		// Non-declarable HTTP mock (X-Amz-Target header -> models.StartupDeclarable == false).
		amz := makeGateAHTTPMock("decl-amz-nondecl", "POST", "/", `{"TableName":"t"}`, t0.Add(time.Second))
		amz.Spec.HTTPReq.Header["X-Amz-Target"] = "DynamoDB_20120810.GetItem"
		require.False(t, models.StartupDeclarable(amz))
		all = append(all, amz)
		startNames = append(startNames, amz.Name)
		poolNames = append(poolNames, amz.Name)

		// Declared sessionCalls HTTP mock -> ServedAsSessionCall == true -> must NOT be startupOwned.
		sessCall := makeGateAHTTPMock("decl-session-call", "GET", "/v1/config", "", t0.Add(2*time.Second))
		all = append(all, sessCall)
		startNames = append(startNames, sessCall.Name)
		poolNames = append(poolNames, sessCall.Name)

		_ = stageDiskMocksForGateA(t, ctx, a, all)

		t.Cleanup(func() { models.SetSessionCalls(nil) })
		require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime:              models.BaseTime,
			BeforeTime:             windows[1].End.Add(time.Hour),
			FirstRecordedTestStart: windows[0].Start,
			RecordedWindows:        windows,
			BackgroundMocks:        startNames,
			StartupMocks:           startNames,
			SessionCalls: &models.DeclaredSessionCalls{
				Rules: []models.SessionCallRule{{Method: "GET", Host: "127.0.0.1:8097", Path: "/v1/config"}},
			},
			StrictMockWindow: true,
			ExactStaging:     true,
			Exact: &models.ExactServing{
				Stage:      true,
				Pool:       poolNames,
				Order:      []string{"test-1"},
				Background: models.RecordedWithS12Routing,
			},
		}))
		require.NotNil(t, p.mm.ActiveExactPoolWindow())
		require.Empty(t, logs.FilterMessage("exact pool window fell back to eager staging").All())

		call := integrations.NewCallRound(p.mm.StagingEpoch(), nil).InView(true, true)
		require.True(t, p.mm.OwnsStartup(call, "decl-http-00000"), "plain declarable HTTP startup mock must be startupOwned")
		require.False(t, p.mm.OwnsStartup(call, "decl-amz-nondecl"), "non-declarable X-Amz-Target startup mock must NOT be startupOwned")
		require.False(t, p.mm.OwnsStartup(call, "decl-session-call"), "declared sessionCalls startup mock must NOT be startupOwned")
	})

	t.Run("fallback_log_includes_per_list_breakdown_and_no_double_count", func(t *testing.T) {
		core, logs := observer.New(zapcore.DebugLevel)
		a, _ := wireAgent(t, models.MODE_TEST)
		a.logger = zap.New(core)
		p := newGateAPoolWindowProxy()
		a.Proxy = p

		// 3,300 pre-cutoff mocks + 1,100 post-cutoff required workers = 4,400 total
		// (<= 5,000 affected once double-counting is avoided), with 16 KiB bodies to
		// exceed the 16 MiB decoded trigger.
		const nPostReq = 1100
		const nPre = 3300
		all := make([]*models.Mock, 0, nPre+nPostReq)
		workerEntries := make([]models.MockEntry, 0, nPre+nPostReq)
		bigBody := strings.Repeat("x", 6*1024)
		for i := 0; i < nPre; i++ {
			name := fmt.Sprintf("fb-pre-%05d", i)
			ts := t0.Add(time.Duration(i) * time.Millisecond)
			all = append(all, makeGateAHTTPMock(name, "GET", fmt.Sprintf("/fb/pre/%d", i%16), bigBody, ts))
			workerEntries = append(workerEntries, models.MockEntry{Name: name, Kind: string(models.HTTP)})
		}
		for i := 0; i < nPostReq; i++ {
			name := fmt.Sprintf("fb-post-req-%04d", i)
			ts := windows[0].End.Add(time.Second + time.Duration(i)*time.Millisecond)
			all = append(all, makeGateAHTTPMock(name, "GET", fmt.Sprintf("/fb/post/%d", i%16), bigBody, ts))
			workerEntries = append(workerEntries, models.MockEntry{Name: name, Kind: string(models.HTTP)})
		}
		_ = stageDiskMocksForGateA(t, ctx, a, all)

		require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime:              models.BaseTime,
			BeforeTime:             windows[1].End.Add(time.Hour),
			FirstRecordedTestStart: windows[0].Start,
			RecordedWindows:        windows,
			StrictMockWindow:       true,
			ExactStaging:           true,
			Exact: &models.ExactServing{
				Stage:  true,
				Worker: workerEntries,
				Order:  []string{"test-1"},
			},
		}))
		require.Nil(t, p.mm.ActiveExactPoolWindow())
		entries := logs.FilterMessage("exact pool window fell back to eager staging").All()
		require.Len(t, entries, 1)
		ctxMap := entries[0].ContextMap()
		require.Equal(t, "pinned_names_overflow", ctxMap["reason"])
		require.Equal(t, "serve_keploy_test_exactly", ctxMap["stage_path"])
		// Distinct affected count is 4,400 (NOT 4,400 + 3,300 = 7,700 double-counted!).
		require.EqualValues(t, nPre+nPostReq, ctxMap["affected"])
		require.Equal(t, zapcore.DebugLevel, entries[0].Level, "4,400 distinct affected <= 5,000 must stay Debug, not Warn")
		require.EqualValues(t, nPostReq, ctxMap["pinned_names"])
		require.EqualValues(t, nPre+nPostReq, ctxMap["pinned_required_workers"])
		require.EqualValues(t, 0, ctxMap["pinned_worker_rules"])
		require.EqualValues(t, 0, ctxMap["pinned_background"])
		require.EqualValues(t, 0, ctxMap["pinned_startup"])
	})
}
