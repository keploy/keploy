package http_test

import (
	"context"
	"fmt"
	nethttp "net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestBackgroundCall_FindsOffHeapOptionalHTTPGapViaExactPoolWindow proves that
// when ExactPoolWindow omits optional HTTP/1.1 gap mocks beyond the resident
// cap from MockManager.background, backgroundCall still classifies a matching
// HTTP/1.1 miss as background via key-based disk lookup (while never matching
// non-background test-owned mocks).
func TestBackgroundCall_FindsOffHeapOptionalHTTPGapViaExactPoolWindow(t *testing.T) {
	disk, err := proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 1)
	require.NoError(t, err)
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(8 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	t0 := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	cutoff := t0.Add(time.Hour)

	ownMock := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    "test-owned-http",
		Spec: models.MockSpec{
			Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
			ReqTimestampMock: cutoff.Add(time.Second),
			ResTimestampMock: cutoff.Add(time.Second + time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"),
				URL:    "http://worker.local/v1/test-only",
				Header: map[string]string{"Host": "worker.local"},
			},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: "test"},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
	}
	require.NoError(t, disk.Add(ownMock))

	poolNames := make([]string, 0, 50)
	explicitBg := make([]string, 0, 50)
	for i := 0; i < 50; i++ {
		name := fmt.Sprintf("http-opt-gap-%04d", i)
		at := cutoff.Add(time.Duration(i+10) * time.Second)
		mk := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    name,
			Spec: models.MockSpec{
				Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				HTTPReq: &models.HTTPReq{
					Method: models.Method("GET"),
					URL:    fmt.Sprintf("http://worker.local/v1/gap-poll/%d", i),
					Header: map[string]string{"Host": "worker.local"},
				},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: "ok"},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		}
		require.NoError(t, disk.Add(mk))
		poolNames = append(poolNames, name)
		explicitBg = append(explicitBg, name)
	}
	require.NoError(t, disk.Flush())
	disk.Finalize()

	pw, err := proxyPkg.NewExactPoolWindow(disk, 32<<20, poolNames, false, cutoff, zap.NewNop())
	require.NoError(t, err)

	mm := proxyPkg.NewMockManager(proxyPkg.NewTreeDb(nil), proxyPkg.NewTreeDb(nil), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactPoolWindow(pw)
	// Explicit worker/startup set is UNCUT (contains all 50 gap names), while
	// resident MockManager.background intentionally omits http-opt-gap-0049
	// (simulating the ExactPoolWindow cap on optional key-paged gap mocks).
	mm.SetExplicitWorkerStartupMocks(explicitBg)
	mm.SeedBackgroundRecordings(nil)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, cutoff.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, poolNames)

	call := mm.MarkCallRound()
	hdr := nethttp.Header{"Host": {"worker.local"}}

	// 1. Off-heap optional HTTP/1.1 gap mock MUST be classified as background.
	okGap := httpparser.CheckBackgroundCallForTest(context.Background(), "GET", "http://worker.local/v1/gap-poll/49", hdr, nil, mm, call)
	require.True(t, okGap, "off-heap optional HTTP/1.1 gap mock must be classified as background via ExactPoolWindow key lookup")

	// 2. Test-owned mock on disk (not in explicit worker/startup set) MUST NOT
	// be classified as background.
	okOwn := httpparser.CheckBackgroundCallForTest(context.Background(), "GET", "http://worker.local/v1/test-only", hdr, nil, mm, call)
	require.False(t, okOwn, "test-owned HTTP mock on disk must never be classified as background")
}

// TestBackgroundCall_OffHeapHTTPGapBeyond256OnSamePath proves that off-heap
// keyed background lookup streams past 256 recordings on one shared path
// (such as query-parameterized GET /v1/prices?sku=...) in bounded chunks
// without silently truncating recordings after index 255.
func TestBackgroundCall_OffHeapHTTPGapBeyond256OnSamePath(t *testing.T) {
	disk, err := proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 1)
	require.NoError(t, err)
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(8 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	t0 := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	cutoff := t0.Add(time.Hour)

	const total = 350
	poolNames := make([]string, 0, total)
	explicitBg := make([]string, 0, total)
	for i := 0; i < total; i++ {
		name := fmt.Sprintf("http-prices-gap-%04d", i)
		at := cutoff.Add(time.Duration(i+1) * time.Second)
		mk := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    name,
			Spec: models.MockSpec{
				Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				HTTPReq: &models.HTTPReq{
					Method: models.Method("GET"),
					URL:    fmt.Sprintf("http://worker.local/v1/prices?sku=sku-%04d", i),
					Header: map[string]string{"Host": "worker.local"},
				},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: "ok"},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		}
		require.NoError(t, disk.Add(mk))
		poolNames = append(poolNames, name)
		explicitBg = append(explicitBg, name)
	}
	require.NoError(t, disk.Flush())
	disk.Finalize()

	pw, err := proxyPkg.NewExactPoolWindow(disk, 32<<20, poolNames, false, cutoff, zap.NewNop())
	require.NoError(t, err)

	mm := proxyPkg.NewMockManager(proxyPkg.NewTreeDb(nil), proxyPkg.NewTreeDb(nil), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactPoolWindow(pw)
	mm.SetExplicitWorkerStartupMocks(explicitBg)
	mm.SeedBackgroundRecordings(nil)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, cutoff.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, poolNames)

	call := mm.MarkCallRound()
	hdr := nethttp.Header{"Host": {"worker.local"}}

	ok300 := httpparser.CheckBackgroundCallForTest(context.Background(), "GET", "http://worker.local/v1/prices?sku=sku-0300", hdr, nil, mm, call)
	require.True(t, ok300, "off-heap HTTP background recording #300 on shared path must still be classified as background")

	okMiss := httpparser.CheckBackgroundCallForTest(context.Background(), "GET", "http://worker.local/v1/prices?sku=sku-9999", hdr, nil, mm, call)
	require.False(t, okMiss, "unrecorded SKU query must not be classified as background")
}

// TestBackgroundCall_OffHeapHTTPGapBareEpochQueryLearnsFrom proves that
// off-heap keyed background lookup populates BackgroundRecording.From from
// preceding disk metadata so bgEpochsTrack classifies bare-epoch timer polls
// (e.g. GET /v1/prices?since=<epoch>).
func TestBackgroundCall_OffHeapHTTPGapBareEpochQueryLearnsFrom(t *testing.T) {
	disk, err := proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 1)
	require.NoError(t, err)
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(8 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	t0 := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	cutoff := t0.Add(time.Hour)

	// Preceding anchor mock so every poll recording has a non-zero From span.
	anchor := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    "anchor-before-polls",
		Spec: models.MockSpec{
			Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
			ReqTimestampMock: cutoff.Add(1 * time.Second),
			ResTimestampMock: cutoff.Add(1*time.Second + time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"),
				URL:    "http://worker.local/v1/anchor",
				Header: map[string]string{"Host": "worker.local"},
			},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: "ok"},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
	}
	require.NoError(t, disk.Add(anchor))

	var poolNames, explicitBg []string
	for i := 0; i < 5; i++ {
		name := fmt.Sprintf("http-epoch-poll-%d", i)
		at := cutoff.Add(time.Duration((i+1)*10) * time.Second)
		mk := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    name,
			Spec: models.MockSpec{
				Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				HTTPReq: &models.HTTPReq{
					Method: models.Method("GET"),
					URL:    fmt.Sprintf("http://worker.local/v1/prices?since=%d", at.Unix()),
					Header: map[string]string{"Host": "worker.local"},
				},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: "ok"},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		}
		require.NoError(t, disk.Add(mk))
		poolNames = append(poolNames, name)
		explicitBg = append(explicitBg, name)
	}
	require.NoError(t, disk.Flush())
	disk.Finalize()

	pw, err := proxyPkg.NewExactPoolWindow(disk, 32<<20, poolNames, false, cutoff, zap.NewNop())
	require.NoError(t, err)

	mm := proxyPkg.NewMockManager(proxyPkg.NewTreeDb(nil), proxyPkg.NewTreeDb(nil), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactPoolWindow(pw)
	mm.SetExplicitWorkerStartupMocks(explicitBg)
	mm.SeedBackgroundRecordings(nil)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, cutoff.Add(2*time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, poolNames)

	liveNow := cutoff.Add(210 * time.Second)
	realNow := time.Now()
	realSetAt := realNow.Add(-10 * time.Second)
	sc := &learn.ServeClock{}
	sc.SetClock(func(real time.Time) (time.Time, bool) {
		return liveNow.Add(real.Sub(realNow)), true
	})
	sc.NewSetAt(realSetAt)
	ctx := learn.WithServeClock(context.Background(), sc)

	call := mm.MarkCallRound()
	hdr := nethttp.Header{"Host": {"worker.local"}}
	liveURL := fmt.Sprintf("http://worker.local/v1/prices?since=%d", liveNow.Unix())

	okEpoch := httpparser.CheckBackgroundCallAtForTest(ctx, "GET", liveURL, hdr, nil, realNow, mm, call)
	require.True(t, okEpoch, "off-heap bare-epoch HTTP poll must be classified as background via populated From spans")

	staleURL := fmt.Sprintf("http://worker.local/v1/prices?since=%d", liveNow.Add(-time.Hour).Unix())
	okStale := httpparser.CheckBackgroundCallAtForTest(ctx, "GET", staleURL, hdr, nil, realNow, mm, call)
	require.False(t, okStale, "stale epoch outside live span must not be classified as background")
}

// TestBackgroundCall_OffHeapHTTPGapParallelOverlappingTicksSkipsUnansweredAndProtocolPhase
// proves that ExactPoolWindow's BackgroundRecording.From calculation matches
// the released version prevCallTracker: it skips earlier calls still unanswered when the
// poll was sent and skips protocol-phase recordings (e.g. DNS), so parallel
// millisecond-resolution timer polls still learn their epoch offset.
func TestBackgroundCall_OffHeapHTTPGapParallelOverlappingTicksSkipsUnansweredAndProtocolPhase(t *testing.T) {
	disk, err := proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 1)
	require.NoError(t, err)
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(8 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	base := time.Date(2026, 12, 27, 11, 0, 0, 0, time.UTC)

	// Completed anchor call at base+0ms..base+1ms.
	require.NoError(t, disk.Add(&models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    "anchor-completed",
		Spec: models.MockSpec{
			Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
			ReqTimestampMock: base,
			ResTimestampMock: base.Add(time.Millisecond),
			HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://worker.local/v1/anchor", Header: map[string]string{"Host": "worker.local"}},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "ok"},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
	}))

	// Tick 0: read clock at base+100ms.
	// Parallel /v1/rates sent at +101.3ms, answered at +108ms (still unanswered
	// when /v1/prices arrives at +101.6ms), plus a completed DNS protocol-phase
	// mock at +101.4ms..+101.5ms. Neither may set From for /v1/prices.
	tick0Read := base.Add(100 * time.Millisecond)
	require.NoError(t, disk.Add(&models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    "parallel-rates-tick0",
		Spec: models.MockSpec{
			Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
			ReqTimestampMock: base.Add(101*time.Millisecond + 300*time.Microsecond),
			ResTimestampMock: base.Add(108 * time.Millisecond),
			HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: fmt.Sprintf("http://worker.local/v1/rates?since=%d", tick0Read.UnixMilli()), Header: map[string]string{"Host": "worker.local"}},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "ok"},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
	}))
	require.NoError(t, disk.Add(&models.Mock{
		Version: models.GetVersion(),
		Kind:    models.DNS,
		Name:    "dns-proto-phase-tick0",
		Spec: models.MockSpec{
			ReqTimestampMock: base.Add(101*time.Millisecond + 400*time.Microsecond),
			ResTimestampMock: base.Add(101*time.Millisecond + 500*time.Microsecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
	}))

	var poolNames, explicitBg []string
	ticks := []struct {
		name string
		read time.Time
		sent time.Time
		done time.Time
	}{
		{
			name: "parallel-prices-tick0",
			read: tick0Read,
			sent: base.Add(101*time.Millisecond + 600*time.Microsecond),
			done: base.Add(102 * time.Millisecond),
		},
		{
			name: "parallel-prices-tick1",
			read: base.Add(200 * time.Millisecond),
			sent: base.Add(200*time.Millisecond + 700*time.Microsecond),
			done: base.Add(201 * time.Millisecond),
		},
		{
			name: "parallel-prices-tick2",
			read: base.Add(300 * time.Millisecond),
			sent: base.Add(300*time.Millisecond + 400*time.Microsecond),
			done: base.Add(301 * time.Millisecond),
		},
	}
	for _, tc := range ticks {
		require.NoError(t, disk.Add(&models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    tc.name,
			Spec: models.MockSpec{
				Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
				ReqTimestampMock: tc.sent,
				ResTimestampMock: tc.done,
				HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: fmt.Sprintf("http://worker.local/v1/prices?since=%d", tc.read.UnixMilli()), Header: map[string]string{"Host": "worker.local"}},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "ok"},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		}))
		poolNames = append(poolNames, tc.name)
		explicitBg = append(explicitBg, tc.name)
	}
	require.NoError(t, disk.Flush())
	disk.Finalize()

	pw, err := proxyPkg.NewExactPoolWindow(disk, 32<<20, poolNames, false, base.Add(-time.Second), zap.NewNop())
	require.NoError(t, err)

	mm := proxyPkg.NewMockManager(proxyPkg.NewTreeDb(nil), proxyPkg.NewTreeDb(nil), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactPoolWindow(pw)
	mm.SetExplicitWorkerStartupMocks(explicitBg)
	mm.SeedBackgroundRecordings(nil)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, poolNames)

	liveNow := base.Add(500 * time.Millisecond)
	realNow := time.Now()
	sc := &learn.ServeClock{}
	sc.SetClock(func(real time.Time) (time.Time, bool) {
		return liveNow.Add(real.Sub(realNow)), true
	})
	sc.NewSetAt(realNow.Add(-50 * time.Millisecond))
	ctx := learn.WithServeClock(context.Background(), sc)

	call := mm.MarkCallRound()
	hdr := nethttp.Header{"Host": {"worker.local"}}
	liveURL := fmt.Sprintf("http://worker.local/v1/prices?since=%d", liveNow.UnixMilli())

	ok := httpparser.CheckBackgroundCallAtForTest(ctx, "GET", liveURL, hdr, nil, realNow, mm, call)
	require.True(t, ok, "parallel overlapping millisecond polls must skip unanswered and protocol-phase entries when computing From")
}

// TestBackgroundCall_OffHeapHTTPGapWithURLNoiseStreamsAllKind proves that when
// urlNoise rewrites path segments so live and recorded paths differ, off-heap
// background classification still finds matching recordings via bounded
// all-kind streaming instead of looking up only the live path key.
func TestBackgroundCall_OffHeapHTTPGapWithURLNoiseStreamsAllKind(t *testing.T) {
	disk, err := proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 1)
	require.NoError(t, err)
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(8 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	t0 := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	mk := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    "http-tenant-poll-old",
		Spec: models.MockSpec{
			Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
			ReqTimestampMock: t0.Add(time.Second),
			ResTimestampMock: t0.Add(time.Second + time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"),
				URL:    "http://worker.local/v1/tenants/old-tenant/poll",
				Header: map[string]string{"Host": "worker.local"},
			},
			HTTPResp: &models.HTTPResp{StatusCode: 200, Body: "ok"},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
	}
	require.NoError(t, disk.Add(mk))
	require.NoError(t, disk.Flush())
	disk.Finalize()

	poolNames := []string{mk.Name}
	pw, err := proxyPkg.NewExactPoolWindow(disk, 32<<20, poolNames, false, t0, zap.NewNop())
	require.NoError(t, err)

	mm := proxyPkg.NewMockManager(proxyPkg.NewTreeDb(nil), proxyPkg.NewTreeDb(nil), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactPoolWindow(pw)
	mm.SetExplicitWorkerStartupMocks(poolNames)
	mm.SeedBackgroundRecordings(nil)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, poolNames)

	call := mm.MarkCallRound()
	hdr := nethttp.Header{"Host": {"worker.local"}}
	urlNoise := []string{"/v1/tenants/[a-z-]+/poll"}

	ok := httpparser.CheckBackgroundCallWithOptionsForTest(
		context.Background(), "GET", "http://worker.local/v1/tenants/new-tenant/poll",
		hdr, nil, time.Time{}, mm, call, urlNoise,
	)
	require.True(t, ok, "urlNoise path rewrite must still classify off-heap HTTP background recording")
}

// TestBackgroundCall_OffHeapHTTPGapCancelledContextStopsStreamAnd10kTiming
// proves that a cancelled context stops off-heap background streaming
// immediately and logs miss latency at 10,000 recordings on one shared path.
func TestBackgroundCall_OffHeapHTTPGapCancelledContextStopsStreamAnd10kTiming(t *testing.T) {
	disk, err := proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 1)
	require.NoError(t, err)
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(16 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	t0 := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	const total = 10000
	poolNames := make([]string, 0, total)
	explicitBg := make([]string, 0, total)
	for i := 0; i < total; i++ {
		name := fmt.Sprintf("http-cat-gap-%05d", i)
		at := t0.Add(time.Duration(i+1) * time.Millisecond)
		mk := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    name,
			Spec: models.MockSpec{
				Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Microsecond * 100),
				HTTPReq: &models.HTTPReq{
					Method: models.Method("GET"),
					URL:    fmt.Sprintf("http://worker.local/v1/catalog?item=item-%05d", i),
					Header: map[string]string{"Host": "worker.local"},
				},
				HTTPResp: &models.HTTPResp{StatusCode: 200, Body: "ok"},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		}
		require.NoError(t, disk.Add(mk))
		poolNames = append(poolNames, name)
		explicitBg = append(explicitBg, name)
	}
	require.NoError(t, disk.Flush())
	disk.Finalize()

	pw, err := proxyPkg.NewExactPoolWindow(disk, 32<<20, poolNames, false, t0, zap.NewNop())
	require.NoError(t, err)

	mm := proxyPkg.NewMockManager(proxyPkg.NewTreeDb(nil), proxyPkg.NewTreeDb(nil), zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactPoolWindow(pw)
	mm.SetExplicitWorkerStartupMocks(explicitBg)
	mm.SeedBackgroundRecordings(nil)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, poolNames)

	call := mm.MarkCallRound()
	hdr := nethttp.Header{"Host": {"worker.local"}}

	// 1. Cancelled context MUST stop streaming immediately (returns false).
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	tCancel := time.Now()
	okCancel := httpparser.CheckBackgroundCallForTest(canceledCtx, "GET", "http://worker.local/v1/catalog?item=item-09999", hdr, nil, mm, call)
	cancelDur := time.Since(tCancel)
	require.False(t, okCancel, "cancelled context must stop off-heap background stream without matching")

	// 2. Live context finds item-09999 and measures miss latency at 10,000 recordings.
	tHit := time.Now()
	okHit := httpparser.CheckBackgroundCallForTest(context.Background(), "GET", "http://worker.local/v1/catalog?item=item-09999", hdr, nil, mm, call)
	hitDur := time.Since(tHit)
	require.True(t, okHit, "live context must match item-09999 on 10,000-recording shared path")

	tMiss := time.Now()
	okMiss := httpparser.CheckBackgroundCallForTest(context.Background(), "GET", "http://worker.local/v1/catalog?item=item-99999", hdr, nil, mm, call)
	missDur := time.Since(tMiss)
	require.False(t, okMiss, "never-recorded item must return false")
	t.Logf("10k shared-path off-heap background miss: cancelDur=%s hit9999Dur=%s fullMissDur=%s", cancelDur, hitDur, missDur)
}
