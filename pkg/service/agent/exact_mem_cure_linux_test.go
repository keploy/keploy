//go:build linux

package agent

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	coreAgent "go.keploy.io/server/v3/pkg/agent"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type captureExactProxy struct {
	*servingProxy
	lastOwned []*models.Mock
	lastCands []*models.Mock
	stagedUnf []*models.Mock
	unfWin    *proxyPkg.UnfilteredWindow
}

func (p *captureExactProxy) SetUnfilteredWindow(w *proxyPkg.UnfilteredWindow) error {
	p.unfWin = w
	p.mm.SetUnfilteredWindow(w)
	return nil
}

func (p *captureExactProxy) SetMocksWithWindow(ctx context.Context, filtered, unfiltered []*models.Mock, after, before time.Time) error {
	p.stagedUnf = append([]*models.Mock(nil), unfiltered...)
	return p.servingProxy.SetMocksWithWindow(ctx, filtered, unfiltered, after, before)
}

func (p *captureExactProxy) SetFilteredMocksWithWindow(_ context.Context, filtered []*models.Mock, after, before time.Time) error {
	if !p.mm.SetFilteredMocksWithWindow(filtered, after, before) {
		return coreAgent.ErrUnfilteredNotRetained
	}
	return nil
}

func (p *captureExactProxy) OpenTestFilteredWithWindow(_ context.Context, filtered []*models.Mock, after, before time.Time, _ []models.VariableBinding) error {
	if !p.mm.SetFilteredMocksWithWindow(filtered, after, before) {
		return coreAgent.ErrUnfilteredNotRetained
	}
	return nil
}

func (p *captureExactProxy) CanRetainUnfiltered() bool { return true }

func (p *captureExactProxy) SetRecordedUnfilteredOfKind(src func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error) error {
	if s, ok := any(p.mm).(interface {
		SetRecordedUnfilteredOfKind(func(models.Kind, func(string, func() (*models.Mock, error)) bool) error)
	}); ok {
		s.SetRecordedUnfilteredOfKind(src)
	}
	return nil
}

func (p *captureExactProxy) ServeExactTest(test string, owned []*models.Mock) error {
	p.lastOwned = owned
	p.lastCands = nil
	return p.servingProxy.ServeExactTest(test, owned)
}

func (p *captureExactProxy) ServeExactTestConcurrent(test string, owned, cands []*models.Mock) error {
	p.lastOwned = owned
	p.lastCands = cands
	return p.servingProxy.ServeExactTestConcurrent(test, owned, cands)
}

func TestExactStagingLeavesTestOwnedUnfilteredMocksOnDisk(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", "1")

	ctx := context.Background()
	a, _ := wireAgent(t, models.MODE_TEST)
	p := &captureExactProxy{servingProxy: newServingProxy()}
	a.Proxy = p

	unfDisk, err := proxyPkg.NewDiskMocks(zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = unfDisk.Close() })

	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	bootUnf := stageMock("boot-unf", "/boot", t0.Add(-10*time.Second))
	bootUnf.TestModeInfo.Lifetime = models.LifetimeSession

	protoDNS := &models.Mock{
		Version: models.GetVersion(),
		Name:    "proto-dns",
		Kind:    models.DNS,
		Spec: models.MockSpec{
			ReqTimestampMock: t0.Add(30 * time.Second),
			ResTimestampMock: t0.Add(30*time.Second + time.Millisecond),
			DNSReq:           &models.DNSReq{Name: "api.local.", Qtype: 1},
			DNSResp:          &models.DNSResp{Rcode: 0},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeConnection},
	}

	poolUnf := stageMock("pool-unf", "/pool", t0.Add(20*time.Second))
	poolUnf.TestModeInfo.Lifetime = models.LifetimeSession

	workerUnf := stageMock("worker-unf", "/worker", t0.Add(40*time.Second))
	workerUnf.TestModeInfo.Lifetime = models.LifetimeSession

	require.NoError(t, unfDisk.Add(bootUnf))
	require.NoError(t, unfDisk.Add(protoDNS))
	require.NoError(t, unfDisk.Add(poolUnf))
	require.NoError(t, unfDisk.Add(workerUnf))

	const numOwned = 50
	ownedNames := make([]string, 0, numOwned)
	for i := 0; i < numOwned; i++ {
		name := fmt.Sprintf("tc1-sess-%02d", i)
		m := stageMock(name, fmt.Sprintf("/item/%d", i), t0.Add(time.Duration(i+1)*time.Millisecond))
		m.TestModeInfo.Lifetime = models.LifetimeSession
		require.NoError(t, unfDisk.Add(m))
		ownedNames = append(ownedNames, name)
	}
	unfDisk.Finalize()

	st := &ClientMockStorage{unfilteredDisk: unfDisk}
	a.finalizeClientMocks(ctx, st)

	err = a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:              models.BaseTime,
		BeforeTime:             t0.Add(time.Hour),
		FirstRecordedTestStart: t0,
		StrictMockWindow:       true,
		Exact: &models.ExactServing{
			Stage:  true,
			Pool:   []string{"pool-unf"},
			Worker: []models.MockEntry{{Name: "worker-unf"}},
		},
	})
	require.NoError(t, err)

	require.Equal(t, int64(0), unfDisk.LoadAllCalls(), "exact staging must not decode the entire unfilteredDisk via LoadAll")
	st.decodedUnfMu.Lock()
	require.Nil(t, st.decodedUnf, "exact staging must not retain a full decodedUnf snapshot")
	st.decodedUnfMu.Unlock()

	gotStaged := make([]string, 0, len(p.stagedUnf))
	for _, m := range p.stagedUnf {
		gotStaged = append(gotStaged, m.Name)
	}
	slices.Sort(gotStaged)
	require.Equal(t, []string{"boot-unf", "pool-unf", "proto-dns", "worker-unf"}, gotStaged)

	// Because staged trees already hold HTTP startup/pool/worker recordings,
	// app-start OutsideTestPool(HTTP) serves them without scanning unfilteredDisk
	// for the 50 test-owned HTTP session mocks.
	bootPool, _, ok := integrations.OutsideTestPool(p.mm, models.HTTP)
	require.True(t, ok)
	for _, m := range bootPool {
		require.NotEqual(t, "tc1-sess-00", m.Name, "when staged trees already hold HTTP startup mocks, app-start must not scan test-owned HTTP mocks off disk")
	}

	// Opening test-1 loads its owned session mocks on demand from unfilteredDisk.
	err = a.UpdateMockParams(ctx, models.MockFilterParams{
		StrictMockWindow: true,
		Exact: &models.ExactServing{
			Test:  "test-1",
			Owned: ownedNames[:5],
		},
	})
	require.NoError(t, err)
	require.Len(t, p.lastOwned, 5)
	require.Equal(t, int64(0), unfDisk.LoadAllCalls())
}

func TestConcurrentTestMocksReuseDecodedPayloadsAcrossOverlapGroup(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", "1")

	ctx := context.Background()
	a, _ := wireAgent(t, models.MODE_TEST)
	p := &captureExactProxy{servingProxy: newServingProxy()}
	a.Proxy = p

	disk, err := proxyPkg.NewDiskMocks(zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = disk.Close() })

	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	names := make([]string, 0, 8)
	for i := 0; i < 8; i++ {
		name := fmt.Sprintf("ov-mock-%d", i)
		require.NoError(t, disk.Add(stageMock(name, fmt.Sprintf("/k/%d", i), t0.Add(time.Duration(i+1)*time.Millisecond))))
		names = append(names, name)
	}
	disk.Finalize()

	st := &ClientMockStorage{diskMocks: disk}
	a.finalizeClientMocks(ctx, st)

	require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:              models.BaseTime,
		BeforeTime:             t0.Add(time.Hour),
		FirstRecordedTestStart: t0,
		StrictMockWindow:       true,
		Exact:                  &models.ExactServing{Stage: true},
	}))
	loadsAfterStage := disk.DiskLoads()

	// Open 5 overlapping tests sharing the same 8 mocks; DiskMocks should only
	// decode the group once (8 decodes, not 5 * 8 = 40).
	for i := 0; i < 5; i++ {
		owned := []string{names[i]}
		conc := append([]string(nil), names...)
		require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
			StrictMockWindow: true,
			Exact: &models.ExactServing{
				Test:       fmt.Sprintf("test-%d", i+1),
				Owned:      owned,
				Concurrent: conc,
			},
		}))
		require.Len(t, p.lastOwned, 1)
		require.Len(t, p.lastCands, 8)
		// Mutating TestModeInfo on a delivered copy must not leak into subsequent tests.
		if i == 0 {
			p.lastCands[0].TestModeInfo.SortOrder = 999999
		} else {
			require.NotEqual(t, int64(999999), p.lastCands[0].TestModeInfo.SortOrder)
		}
		// Between-test pool view must keep the overlap handoff warm.
		require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
			StrictMockWindow: true,
			Exact:            &models.ExactServing{},
		}))
	}

	require.Equal(t, loadsAfterStage+8, disk.DiskLoads(), "overlapping concurrent tests must reuse decoded mocks instead of re-decoding every test")

	// Opening a non-concurrent test drops the overlap handoff cache.
	require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
		StrictMockWindow: true,
		Exact: &models.ExactServing{
			Test:  "test-solo",
			Owned: []string{names[0]},
		},
	}))
	a.concurrentMocksMu.Lock()
	require.Nil(t, a.concurrentMocks, "non-concurrent test must clear overlap handoff cache")
	a.concurrentMocksMu.Unlock()

	// Race-check: concurrent readers of delivered shared mocks across back-to-back
	// test opens must never race on shared payload fields or per-test TestModeInfo.
	var readersErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		for iter := 0; iter < 20; iter++ {
			if err := a.UpdateMockParams(ctx, models.MockFilterParams{
				StrictMockWindow: true,
				Exact: &models.ExactServing{
					Test:       fmt.Sprintf("race-test-%d", iter),
					Owned:      []string{names[iter%len(names)]},
					Concurrent: names,
				},
			}); err != nil {
				readersErr = err
				return
			}
			for _, m := range p.lastCands {
				_ = m.Name
				_ = m.Spec.HTTPReq.URL
				m.TestModeInfo.SortOrder = int64(iter + 1)
			}
		}
	}()
	<-done
	require.NoError(t, readersErr)
}

func TestExactStagingHugePoolEngagesBoundedUnfilteredWindowAndPinsRequired(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", "1")

	ctx := context.Background()
	a, _ := wireAgent(t, models.MODE_TEST)
	p := &captureExactProxy{servingProxy: newServingProxy()}
	a.Proxy = p

	unfDisk, err := proxyPkg.NewDiskMocks(zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = unfDisk.Close() })
	unfDisk.SetIndexBudget(16 << 20)
	unfDisk.SetSortByReqTime()
	unfDisk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	padBody := strings.Repeat("a", 6000)
	const numPool = 1400
	poolNames := make([]string, 0, numPool)
	for i := 0; i < numPool; i++ {
		name := fmt.Sprintf("pool-sess-%04d", i)
		m := stageMock(name, fmt.Sprintf("/item/%d", i%20), t0.Add(time.Duration(i+1)*time.Millisecond))
		m.Spec.HTTPResp.Body = padBody
		m.TestModeInfo.Lifetime = models.LifetimeSession
		require.NoError(t, unfDisk.Add(m))
		poolNames = append(poolNames, name)
	}
	// Place a worker-scope mock at the very end so it is outside any initial
	// prefix band and must be pinned explicitly via SetPinnedNames.
	workerUnf := stageMock("worker-tail-unf", "/worker/tail", t0.Add(10*time.Minute))
	workerUnf.TestModeInfo.Lifetime = models.LifetimeSession
	require.NoError(t, unfDisk.Add(workerUnf))
	unfDisk.Finalize()

	require.Greater(t, unfDisk.EstimatedDecodedBytes(), int64(32<<20), "test corpus must exceed exact-stage window threshold")

	st := &ClientMockStorage{unfilteredDisk: unfDisk}
	a.finalizeClientMocks(ctx, st)

	err = a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:              models.BaseTime,
		BeforeTime:             t0.Add(time.Hour),
		FirstRecordedTestStart: t0,
		StrictMockWindow:       true,
		Exact: &models.ExactServing{
			Stage:  true,
			Pool:   poolNames,
			Worker: []models.MockEntry{{Name: "worker-tail-unf"}},
		},
	})
	require.NoError(t, err)

	require.NotNil(t, p.unfWin, "huge unowned exact pool must engage bounded UnfilteredWindow")
	require.Equal(t, int64(0), unfDisk.LoadAllCalls(), "exact staging must not call LoadAll")

	// Verify the worker-scope mock at the tail is resident in BOTH m.unfiltered and m.startup.
	var foundInUnf, foundInStartup bool
	for _, m := range p.mm.StagedMocks() {
		if m != nil && m.Name == "worker-tail-unf" {
			foundInUnf = true
		}
	}
	startupMocks, err := p.mm.GetStartupMocks()
	require.NoError(t, err)
	for _, m := range startupMocks {
		if m != nil && m.Name == "worker-tail-unf" {
			foundInStartup = true
		}
	}
	require.True(t, foundInUnf, "pinned worker mock must be resident in staged mocks")
	require.True(t, foundInStartup, "pinned worker mock must be visible via GetStartupMocks")
}

// TestExactStagingSubsetDoesNotPoisonNonExactStageCache proves that an exact
// staging subset load (which omits test-owned unfiltered mocks) does not mark
// stagedUnfilteredState valid for a subsequent non-exact staging call.
func TestExactStagingSubsetDoesNotPoisonNonExactStageCache(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", "1")

	ctx := context.Background()
	a, _ := wireAgent(t, models.MODE_TEST)
	p := &captureExactProxy{servingProxy: newServingProxy()}
	a.Proxy = p

	unfDisk, err := proxyPkg.NewDiskMocks(zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = unfDisk.Close() })

	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	boot := stageMock("boot-unf", "/boot", t0.Add(-5*time.Second))
	boot.TestModeInfo.Lifetime = models.LifetimeSession
	owned := stageMock("tc1-owned-unf", "/owned", t0.Add(10*time.Second))
	owned.TestModeInfo.Lifetime = models.LifetimeSession
	require.NoError(t, unfDisk.Add(boot))
	require.NoError(t, unfDisk.Add(owned))
	unfDisk.Finalize()

	st := &ClientMockStorage{unfilteredDisk: unfDisk}
	a.finalizeClientMocks(ctx, st)

	// 1. Exact staging loads only the subset (boot-unf), leaving tc1-owned-unf on disk.
	require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:              models.BaseTime,
		BeforeTime:             t0.Add(time.Hour),
		FirstRecordedTestStart: t0,
		StrictMockWindow:       false,
		Exact:                  &models.ExactServing{Stage: true},
	}))
	require.Equal(t, int64(0), unfDisk.LoadAllCalls())
	require.Len(t, p.stagedUnf, 1)
	require.Equal(t, "boot-unf", p.stagedUnf[0].Name)

	// 2. Subsequent non-exact staging with AfterTime != BaseTime must NOT reuse
	//    the partial exact subset; it must load tc1-owned-unf as well.
	require.NoError(t, a.stageMocks(ctx, models.MockFilterParams{
		AfterTime:              t0,
		BeforeTime:             t0.Add(time.Hour),
		FirstRecordedTestStart: t0,
		StrictMockWindow:       false,
	}, nil, nil))
	got := make([]string, 0, len(p.stagedUnf))
	for _, m := range p.stagedUnf {
		got = append(got, m.Name)
	}
	slices.Sort(got)
	require.Equal(t, []string{"boot-unf", "tc1-owned-unf"}, got, "non-exact staging must not inherit partial exact-stage subset cache")
}

// TestExactStagingHugePoolPinsPreFirstTestAndIsolatesWindow proves that when
// exact staging engages the bounded 32 MiB UnfilteredWindow, pre-first-test
// startup mocks and protocol-phase mocks are pinned alongside worker mocks, and
// a subsequent non-exact Pass-2 staging does not reuse the exact-stage window.
func TestExactStagingHugePoolPinsPreFirstTestAndIsolatesWindow(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", "1")
	t.Setenv(proxyPkg.EnvMockResidentBudget, "36MiB")

	ctx := context.Background()
	a, _ := wireAgent(t, models.MODE_TEST)
	p := &captureExactProxy{servingProxy: newServingProxy()}
	a.Proxy = p

	unfDisk, err := proxyPkg.NewDiskMocks(zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = unfDisk.Close() })
	unfDisk.SetIndexBudget(16 << 20)
	unfDisk.SetSortByReqTime()
	unfDisk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	bootPre := stageMock("boot-pre-t0", "/boot", t0.Add(-30*time.Second))
	bootPre.TestModeInfo.Lifetime = models.LifetimeSession
	require.NoError(t, unfDisk.Add(bootPre))

	protoDNS := &models.Mock{
		Version: models.GetVersion(),
		Name:    "proto-dns-tail",
		Kind:    models.DNS,
		Spec: models.MockSpec{
			ReqTimestampMock: t0.Add(15 * time.Minute),
			ResTimestampMock: t0.Add(15*time.Minute + time.Millisecond),
			DNSReq:           &models.DNSReq{Name: "svc.local.", Qtype: 1},
			DNSResp:          &models.DNSResp{Rcode: 0},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeConnection},
	}
	require.NoError(t, unfDisk.Add(protoDNS))

	const poolN = 1800
	poolNames := make([]string, 0, poolN)
	padBody := strings.Repeat("a", 6000)
	for i := 0; i < poolN; i++ {
		name := fmt.Sprintf("pool-b2-%04d", i)
		m := stageMock(name, fmt.Sprintf("/b2/%d", i%20), t0.Add(time.Duration(i+1)*time.Millisecond))
		m.Spec.HTTPResp.Body = padBody
		m.TestModeInfo.Lifetime = models.LifetimeSession
		require.NoError(t, unfDisk.Add(m))
		poolNames = append(poolNames, name)
	}
	unfDisk.Finalize()
	require.Greater(t, unfDisk.EstimatedDecodedBytes(), int64(36<<20))

	st := &ClientMockStorage{unfilteredDisk: unfDisk}
	a.finalizeClientMocks(ctx, st)

	require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:              models.BaseTime,
		BeforeTime:             t0.Add(time.Hour),
		FirstRecordedTestStart: t0,
		StrictMockWindow:       true,
		Exact: &models.ExactServing{
			Stage: true,
			Pool:  poolNames,
		},
	}))
	exactWin := p.unfWin
	require.NotNil(t, exactWin)

	// Slide the window well past t0; pinned pre-first-test startup and
	// protocol-phase mocks must remain resident and never be evicted.
	require.NoError(t, p.SetMocksWithWindow(ctx, nil, nil, t0.Add(10*time.Minute), t0.Add(12*time.Minute)))
	stagedNames := make(map[string]bool)
	for _, m := range p.mm.StagedMocks() {
		if m != nil {
			stagedNames[m.Name] = true
		}
	}
	require.True(t, stagedNames["boot-pre-t0"], "pre-first-test startup mock must be pinned in exact-stage window")
	require.True(t, stagedNames["proto-dns-tail"], "protocol-phase mock must be pinned in exact-stage window")

	// A subsequent non-exact Pass-2 staging with the 36 MiB container budget
	// must allocate a fresh UnfilteredWindow rather than reusing the 32 MiB
	// exact-stage window instance.
	require.NoError(t, a.stageMocks(ctx, models.MockFilterParams{
		AfterTime:              t0,
		BeforeTime:             t0.Add(time.Hour),
		FirstRecordedTestStart: t0,
		UseMappingBased:        true,
		StrictMockWindow:       true,
	}, nil, nil))
	require.NotNil(t, p.unfWin)
	require.NotSame(t, exactWin, p.unfWin, "non-exact Pass-2 staging must not reuse exact-stage window")
}

// TestExactStagingAppStartServesTestOwnedSessionMocksFromDisk proves that even
// though exact staging leaves test-owned session mocks (e.g. Generic exchanges
// after connection handshake or legacy HTTP recordings without lifetime) on
// unfilteredDisk, an app start-up call arriving before the first test opens
// still finds and consumes them via OutsideTestPool, and opening test-1 drops
// the temporary boot-disk cache.
func TestExactStagingAppStartServesTestOwnedSessionMocksFromDisk(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", "1")

	ctx := context.Background()
	a, _ := wireAgent(t, models.MODE_TEST)
	p := &captureExactProxy{servingProxy: newServingProxy()}
	a.Proxy = p

	unfDisk, err := proxyPkg.NewDiskMocks(zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = unfDisk.Close() })

	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	genOwned := &models.Mock{
		Version: models.GetVersion(),
		Name:    "gen-tc1-session",
		Kind:    models.GENERIC,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "config",
				models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
			},
			ReqTimestampMock: t0.Add(5 * time.Second),
			ResTimestampMock: t0.Add(5*time.Second + time.Millisecond),
			GenericRequests: []models.Payload{
				{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: "start-ok"}}},
			},
			GenericResponses: []models.Payload{
				{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: "tune"}}},
			},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}
	httpLegacyOwned := stageMock("http-tc1-legacy-session", "/warmup", t0.Add(6*time.Second))
	httpLegacyOwned.TestModeInfo.Lifetime = models.LifetimeSession

	mysqlLegacyOwned := &models.Mock{
		Version: models.GetVersion(),
		Name:    "mysql-tc1-legacy-session",
		Kind:    models.MySQL,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks"},
			ReqTimestampMock: t0.Add(7 * time.Second),
			ResTimestampMock: t0.Add(7*time.Second + time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}

	require.NoError(t, unfDisk.Add(genOwned))
	require.NoError(t, unfDisk.Add(httpLegacyOwned))
	require.NoError(t, unfDisk.Add(mysqlLegacyOwned))
	unfDisk.Finalize()

	st := &ClientMockStorage{unfilteredDisk: unfDisk}
	a.finalizeClientMocks(ctx, st)

	require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:              models.BaseTime,
		BeforeTime:             t0.Add(time.Hour),
		FirstRecordedTestStart: t0,
		StrictMockWindow:       true,
		Exact:                  &models.ExactServing{Stage: true},
	}))

	// Exact staging left both test-owned session mocks on disk (not in p.stagedUnf).
	require.Empty(t, p.stagedUnf, "test-owned session mocks must remain off the eager stage slice")

	// Before test-1 opens (app start), OutsideTestPool lazily exposes them by kind.
	genPool, _, ok := integrations.OutsideTestPool(p.mm, models.GENERIC)
	require.True(t, ok)
	var gotGen *models.Mock
	for _, m := range genPool {
		if m != nil && m.Name == "gen-tc1-session" {
			gotGen = m
		}
	}
	require.NotNil(t, gotGen, "app-start OutsideTestPool(GENERIC) must expose test-owned session recording from unfilteredDisk")
	require.True(t, p.mm.UpdateUnFilteredMock(gotGen, gotGen), "app-start consume of disk-loaded Generic session mock must succeed")

	httpPool, _, ok := integrations.OutsideTestPool(p.mm, models.HTTP)
	require.True(t, ok)
	var gotHTTP *models.Mock
	for _, m := range httpPool {
		if m != nil && m.Name == "http-tc1-legacy-session" {
			gotHTTP = m
		}
	}
	require.NotNil(t, gotHTTP, "app-start OutsideTestPool(HTTP) must expose test-owned legacy session recording from unfilteredDisk")
	require.True(t, p.mm.UpdateUnFilteredMock(gotHTTP, gotHTTP), "app-start consume of disk-loaded HTTP session mock must succeed")

	mysqlPool, _, ok := integrations.OutsideTestPool(p.mm, models.MySQL)
	require.True(t, ok)
	var gotMySQL *models.Mock
	for _, m := range mysqlPool {
		if m != nil && m.Name == "mysql-tc1-legacy-session" {
			gotMySQL = m
		}
	}
	require.NotNil(t, gotMySQL, "app-start OutsideTestPool(MySQL) must expose test-owned legacy session recording from unfilteredDisk")
	require.True(t, p.mm.UpdateUnFilteredMock(gotMySQL, gotMySQL), "app-start consume of disk-loaded MySQL session mock must succeed")

	// Once test-1 opens, app-start ends and the pool no longer exposes test-owned mocks.
	require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
		Exact: &models.ExactServing{
			Test:  "tc-1",
			Owned: []string{"gen-tc1-session", "http-tc1-legacy-session", "mysql-tc1-legacy-session"},
		},
	}))
	require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
		Exact: &models.ExactServing{},
	}))
	betweenPool, _, ok := integrations.OutsideTestPool(p.mm, models.GENERIC)
	require.True(t, ok)
	for _, m := range betweenPool {
		require.NotEqual(t, "gen-tc1-session", m.Name, "after test-1 opens, test-owned session mocks must not stay in outside pool")
	}
}

// TestExactStagingHugePreCutoffPoolStaysBoundedInWindow proves that when a
// stress corpus places > unfilteredResidentLimit session mocks before
// FirstRecordedTestStart, exactStageWindowPinnedNames does not pin the entire
// corpus into RAM (keeping the 32 MiB UnfilteredWindow bounded).
func TestExactStagingHugePreCutoffPoolStaysBoundedInWindow(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", "1")

	ctx := context.Background()
	a, _ := wireAgent(t, models.MODE_TEST)
	p := &captureExactProxy{servingProxy: newServingProxy()}
	a.Proxy = p

	unfDisk, err := proxyPkg.NewDiskMocks(zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = unfDisk.Close() })
	unfDisk.SetIndexBudget(16 << 20)
	unfDisk.SetSortByReqTime()
	unfDisk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	const poolN = 2000
	poolNames := make([]string, 0, poolN)
	padBody := strings.Repeat("a", 6000)
	for i := 0; i < poolN; i++ {
		name := fmt.Sprintf("pre-pool-%04d", i)
		// Every mock precedes FirstRecordedTestStart (t0) AND carries stated
		// lifetime:session (protocolPhase=true in DiskMocks.RangeTimes).
		m := stageMock(name, fmt.Sprintf("/pre/%d", i%20), t0.Add(-time.Duration(poolN-i)*time.Millisecond))
		m.Spec.Metadata = map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimeSession}
		m.Spec.HTTPResp.Body = padBody
		m.TestModeInfo.Lifetime = models.LifetimeSession
		require.NoError(t, unfDisk.Add(m))
		poolNames = append(poolNames, name)
	}
	unfDisk.Finalize()
	require.Greater(t, unfDisk.EstimatedDecodedBytes(), int64(32<<20))

	st := &ClientMockStorage{unfilteredDisk: unfDisk}
	a.finalizeClientMocks(ctx, st)

	require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:              models.BaseTime,
		BeforeTime:             t0.Add(time.Hour),
		FirstRecordedTestStart: t0,
		StrictMockWindow:       true,
		Exact: &models.ExactServing{
			Stage: true,
			Pool:  poolNames,
		},
	}))
	require.NotNil(t, p.unfWin)
	uniqueStaged := make(map[string]struct{})
	for _, m := range p.mm.StagedMocks() {
		if m != nil && m.Name != "" {
			uniqueStaged[m.Name] = struct{}{}
		}
	}
	require.Less(t, len(uniqueStaged), poolN, "huge pre-cutoff pool must stay bounded by 32 MiB window, not all pinned")
}
