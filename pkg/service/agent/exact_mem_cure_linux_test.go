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
	_ "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	_ "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

type captureExactProxy struct {
	*servingProxy
	lastOwned []*models.Mock
	lastCands []*models.Mock
	stagedUnf []*models.Mock
	unfWin    *proxyPkg.UnfilteredWindow
	poolWin   *proxyPkg.ExactPoolWindow
}

func (p *captureExactProxy) SetUnfilteredWindow(w *proxyPkg.UnfilteredWindow) error {
	p.unfWin = w
	p.mm.SetUnfilteredWindow(w)
	return nil
}

func (p *captureExactProxy) SetExactPoolWindow(w *proxyPkg.ExactPoolWindow) error {
	p.poolWin = w
	p.mm.SetExactPoolWindow(w)
	return nil
}

func (p *captureExactProxy) SetKeptLearning(kept *learn.KeptLearning) error {
	p.mm.SetKeptLearning(kept)
	return nil
}

func (p *captureExactProxy) ResetExactPoolWindowForKeptLearning() {
	p.mm.ResetExactPoolWindowForKeptLearning()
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

func (p *captureExactProxy) SetRecordedOfKind(src func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error) error {
	p.mm.SetRecordedOfKind(src)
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

	// OutsideTestPool(HTTP) returns only staged mocks with ZERO disk reads on
	// hit; when an app-start call misses the staged pool, streaming
	// RangeRecordedSet(HTTP) finds tc1-sess-00 one by one and UpdateUnFilteredMock
	// admits and consumes only that hit.
	loadsBeforePool := unfDisk.DiskLoads()
	bootPool, _, ok := integrations.OutsideTestPool(p.mm, models.HTTP)
	require.True(t, ok)
	require.Equal(t, loadsBeforePool, unfDisk.DiskLoads(), "OutsideTestPool must not eagerly scan unfilteredDisk")
	var sawBootUnf bool
	for _, m := range bootPool {
		if m.Name == "boot-unf" {
			sawBootUnf = true
		}
		require.NotEqual(t, "tc1-sess-00", m.Name, "OutsideTestPool must not eagerly load test-owned tc1-sess-00 off disk")
	}
	require.True(t, sawBootUnf, "app-start pool must include staged boot-unf")

	var missHit *models.Mock
	whole, rangeErr := integrations.RangeRecordedSet(p.mm, models.HTTP, func(name string, load func() (*models.Mock, error)) bool {
		if name != "tc1-sess-00" {
			return true
		}
		mk, err := load()
		require.NoError(t, err)
		missHit = mk
		return false
	})
	require.NoError(t, rangeErr)
	require.True(t, whole)
	require.NotNil(t, missHit)
	require.True(t, p.mm.UpdateUnFilteredMock(missHit, missHit), "app-start miss hit found via RangeRecordedSet must consume cleanly")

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

	// Between tests after test-1 opens, test-owned session mocks are neither
	// in OutsideTestPool nor accepted by UpdateUnFilteredMock.
	require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
		StrictMockWindow: true,
		Exact:            &models.ExactServing{},
	}))
	betweenPool, _, ok := integrations.OutsideTestPool(p.mm, models.HTTP)
	require.True(t, ok)
	for _, m := range betweenPool {
		require.NotEqual(t, "tc1-sess-00", m.Name, "between-test pool after test-1 must not expose test-owned tc1-sess-00")
	}
	var lateMiss *models.Mock
	_, _ = integrations.RangeRecordedSet(p.mm, models.HTTP, func(name string, load func() (*models.Mock, error)) bool {
		if name != "tc1-sess-01" {
			return true
		}
		mk, _ := load()
		lateMiss = mk
		return false
	})
	require.NotNil(t, lateMiss)
	require.False(t, p.mm.UpdateUnFilteredMock(lateMiss, lateMiss), "between-test consume of un-staged test-owned mock must be refused")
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

	// Staged protocol-phase / startup recordings of the same kinds:
	// - Generic connection first exchange (protocol-phase, always staged)
	// - HTTP pre-first-test warmup call (startup, always staged)
	// - MySQL handshake (type:config protocol-phase, always staged)
	// Even with these staged in the startup pool, app-start calls must still
	// find later test-owned session recordings left on unfilteredDisk.
	genFirstExchange := &models.Mock{
		Version: models.GetVersion(),
		Name:    "gen-first-exchange",
		Kind:    models.GENERIC,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "config",
				models.MetadataLifetimeKey: models.MetadataLifetimeSession,
			},
			ReqTimestampMock: t0.Add(4 * time.Second),
			ResTimestampMock: t0.Add(4*time.Second + time.Millisecond),
			GenericRequests: []models.Payload{
				{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: "AMQP-header"}}},
			},
			GenericResponses: []models.Payload{
				{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: "connection-start"}}},
			},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}
	httpBootWarmup := stageMock("http-boot-warmup", "/healthz", t0.Add(-5*time.Second))
	httpBootWarmup.TestModeInfo.Lifetime = models.LifetimeSession

	mysqlHandshake := &models.Mock{
		Version: models.GetVersion(),
		Name:    "mysql-handshake",
		Kind:    models.MySQL,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "config"},
			ReqTimestampMock: t0.Add(4 * time.Second),
			ResTimestampMock: t0.Add(4*time.Second + time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeConnection},
	}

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

	require.NoError(t, unfDisk.Add(genFirstExchange))
	require.NoError(t, unfDisk.Add(httpBootWarmup))
	require.NoError(t, unfDisk.Add(mysqlHandshake))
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

	// Exact staging eagerly staged only the 3 protocol-phase/startup mocks and
	// left the 3 test-owned session mocks on unfilteredDisk.
	stagedNames := make([]string, 0, len(p.stagedUnf))
	for _, m := range p.stagedUnf {
		stagedNames = append(stagedNames, m.Name)
	}
	slices.Sort(stagedNames)
	require.Equal(t, []string{"gen-first-exchange", "http-boot-warmup", "mysql-handshake"}, stagedNames)

	// Add >1,024 extra disk-resident session mocks in a second subtest below to
	// prove there is no 1,024 cap; first verify the 3 real-form protocols here.
	// OutsideTestPool performs zero disk reads when staged mocks are present.
	loadsBefore := unfDisk.DiskLoads()
	genPool, _, ok := integrations.OutsideTestPool(p.mm, models.GENERIC)
	require.True(t, ok)
	require.Len(t, genPool, 1)
	require.Equal(t, "gen-first-exchange", genPool[0].Name)
	httpPool, _, ok := integrations.OutsideTestPool(p.mm, models.HTTP)
	require.True(t, ok)
	require.Len(t, httpPool, 1)
	require.Equal(t, "http-boot-warmup", httpPool[0].Name)
	mysqlPool, _, ok := integrations.OutsideTestPool(p.mm, models.MySQL)
	require.True(t, ok)
	require.Len(t, mysqlPool, 1)
	require.Equal(t, "mysql-handshake", mysqlPool[0].Name)
	require.Equal(t, loadsBefore, unfDisk.DiskLoads(), "OutsideTestPool must not decode unfilteredDisk before a call misses")

	// When a call misses OutsideTestPool at app start, streaming RangeRecordedSet
	// one by one finds only the matching recording on disk and UpdateUnFilteredMock
	// admits and consumes only that single hit across Generic, HTTP, and MySQL.
	findOneOnMiss := func(kind models.Kind, wantName string) *models.Mock {
		var hit *models.Mock
		whole, rErr := integrations.RangeRecordedSet(p.mm, kind, func(name string, load func() (*models.Mock, error)) bool {
			if name != wantName {
				return true
			}
			mk, lErr := load()
			require.NoError(t, lErr)
			hit = mk
			return false
		})
		require.NoError(t, rErr)
		require.True(t, whole)
		return hit
	}

	gotGen := findOneOnMiss(models.GENERIC, "gen-tc1-session")
	require.NotNil(t, gotGen, "app-start RangeRecordedSet(GENERIC) must find test-owned start-ok on unfilteredDisk even with first exchange staged")
	require.True(t, p.mm.UpdateUnFilteredMock(gotGen, gotGen), "app-start consume of disk-loaded Generic session mock must succeed")

	gotHTTP := findOneOnMiss(models.HTTP, "http-tc1-legacy-session")
	require.NotNil(t, gotHTTP, "app-start RangeRecordedSet(HTTP) must find test-owned legacy session mock even with boot warmup staged")
	require.True(t, p.mm.UpdateUnFilteredMock(gotHTTP, gotHTTP), "app-start consume of disk-loaded HTTP session mock must succeed")

	gotMySQL := findOneOnMiss(models.MySQL, "mysql-tc1-legacy-session")
	require.NotNil(t, gotMySQL, "app-start RangeRecordedSet(MySQL) must find test-owned legacy session mock even with handshake staged")
	require.True(t, p.mm.UpdateUnFilteredMock(gotMySQL, gotMySQL), "app-start consume of disk-loaded MySQL session mock must succeed")

	// Once test-1 opens, app-start ends and un-staged disk recordings are refused.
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

	// Prove no 1,024 limit on app-start call-miss RangeRecordedSet lookup:
	// with 1,300 test-owned Generic session mocks on unfilteredDisk alongside a
	// staged first exchange, recording #1,300 is still found and consumed one-by-one.
	t.Run("No1024CapOnAppStartMiss", func(t *testing.T) {
		a2, _ := wireAgent(t, models.MODE_TEST)
		p2 := &captureExactProxy{servingProxy: newServingProxy()}
		a2.Proxy = p2

		d2, err := proxyPkg.NewDiskMocks(zap.NewNop())
		require.NoError(t, err)
		t.Cleanup(func() { _ = d2.Close() })

		require.NoError(t, d2.Add(genFirstExchange))
		const totalOwned = 1300
		for i := 0; i < totalOwned; i++ {
			m := &models.Mock{
				Version: models.GetVersion(),
				Name:    fmt.Sprintf("gen-late-%04d", i),
				Kind:    models.GENERIC,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						"type":                     "config",
						models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
					},
					ReqTimestampMock: t0.Add(time.Duration(i+1) * time.Millisecond),
					ResTimestampMock: t0.Add(time.Duration(i+2) * time.Millisecond),
					GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: fmt.Sprintf("call-%04d", i)}}}},
					GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: fmt.Sprintf("resp-%04d", i)}}}},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
			}
			require.NoError(t, d2.Add(m))
		}
		d2.Finalize()

		a2.finalizeClientMocks(ctx, &ClientMockStorage{unfilteredDisk: d2})
		require.NoError(t, a2.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime:              models.BaseTime,
			BeforeTime:             t0.Add(time.Hour),
			FirstRecordedTestStart: t0,
			StrictMockWindow:       true,
			Exact:                  &models.ExactServing{Stage: true},
		}))
		require.Len(t, p2.stagedUnf, 1)
		require.Equal(t, "gen-first-exchange", p2.stagedUnf[0].Name)

		loadsBefore2 := d2.DiskLoads()
		pool2, _, ok2 := integrations.OutsideTestPool(p2.mm, models.GENERIC)
		require.True(t, ok2)
		require.Len(t, pool2, 1)
		require.Equal(t, loadsBefore2, d2.DiskLoads())

		wantLast := fmt.Sprintf("gen-late-%04d", totalOwned-1)
		var lastHit *models.Mock
		whole2, rErr2 := integrations.RangeRecordedSet(p2.mm, models.GENERIC, func(name string, load func() (*models.Mock, error)) bool {
			if name != wantLast {
				return true
			}
			mk, lErr := load()
			require.NoError(t, lErr)
			lastHit = mk
			return false
		})
		require.NoError(t, rErr2)
		require.True(t, whole2)
		require.NotNil(t, lastHit, "app-start miss past 1,024 must still find recording #1,300")
		require.True(t, p2.mm.UpdateUnFilteredMock(lastHit, lastHit), "recording #1,300 found on app-start miss must consume cleanly")
		// Only the single hit was decoded (once by RangeRecordedSet + once by verification).
		require.LessOrEqual(t, d2.DiskLoads()-loadsBefore2, int64(2), "streaming miss lookup must decode only the matching hit, not all 1,300 recordings")
	})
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

// TestExactStaging2000StartupRecordingsFindLastOne proves through the real
// exact-stage UpdateMockParams call that with 2,000 start-up recordings
// (preceding FirstRecordedTestStart) under an active 32 MiB UnfilteredWindow,
// an app asking for recording #2,000 finds and consumes it across Generic,
// Redis, HTTP, and MySQL.
func TestExactStaging2000StartupRecordingsFindLastOne(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	t.Setenv("KEPLOY_STRICT_MOCK_WINDOW", "1")

	const totalStartup = 2000
	const lastIdx = totalStartup - 1
	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	pad := strings.Repeat("x", 6000)

	cases := []struct {
		name           string
		kind           models.Kind
		windowEvictabl bool
		buildMock      func(i int, ts time.Time) *models.Mock
	}{
		{
			name:           "Generic",
			kind:           models.GENERIC,
			windowEvictabl: false,
			buildMock: func(i int, ts time.Time) *models.Mock {
				return &models.Mock{
					Version: models.GetVersion(),
					Name:    fmt.Sprintf("boot-gen-%04d", i),
					Kind:    models.GENERIC,
					Spec: models.MockSpec{
						Metadata: map[string]string{
							"type":                     "config",
							models.MetadataLifetimeKey: models.MetadataLifetimeSession,
						},
						ReqTimestampMock: ts,
						ResTimestampMock: ts.Add(time.Millisecond),
						GenericRequests: []models.Payload{
							{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: fmt.Sprintf("req-%04d", i)}}},
						},
						GenericResponses: []models.Payload{
							{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: fmt.Sprintf("resp-%04d-%s", i, pad)}}},
						},
					},
					TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
				}
			},
		},
		{
			name:           "Redis",
			kind:           models.REDIS,
			windowEvictabl: false,
			buildMock: func(i int, ts time.Time) *models.Mock {
				return &models.Mock{
					Version: models.GetVersion(),
					Name:    fmt.Sprintf("boot-redis-%04d", i),
					Kind:    models.REDIS,
					Spec: models.MockSpec{
						Metadata: map[string]string{
							"type":                     "config",
							models.MetadataLifetimeKey: models.MetadataLifetimeSession,
						},
						ReqTimestampMock: ts,
						ResTimestampMock: ts.Add(time.Millisecond),
						GenericRequests: []models.Payload{
							{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: fmt.Sprintf("*2\r\n$3\r\nGET\r\n$9\r\nboot-%04d\r\n", i)}}},
						},
						GenericResponses: []models.Payload{
							{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: fmt.Sprintf("$%d\r\n%s\r\n", len(pad), pad)}}},
						},
					},
					TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
				}
			},
		},
		{
			name:           "HTTP",
			kind:           models.HTTP,
			windowEvictabl: true,
			buildMock: func(i int, ts time.Time) *models.Mock {
				m := stageMock(fmt.Sprintf("boot-http-%04d", i), fmt.Sprintf("/boot-http-%04d", i), ts)
				m.Spec.Metadata = map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimeSession}
				m.Spec.HTTPResp.Body = pad
				m.TestModeInfo.Lifetime = models.LifetimeSession
				return m
			},
		},
		{
			name:           "MySQL",
			kind:           models.MySQL,
			windowEvictabl: true,
			buildMock: func(i int, ts time.Time) *models.Mock {
				sql := fmt.Sprintf("SELECT id FROM boot_tbl_%04d", i)
				return &models.Mock{
					Version: models.GetVersion(),
					Name:    fmt.Sprintf("boot-mysql-%04d", i),
					Kind:    models.MySQL,
					Spec: models.MockSpec{
						Metadata: map[string]string{
							"type":                     "mocks",
							"connID":                   "c1",
							"pad":                      pad,
							models.MetadataLifetimeKey: models.MetadataLifetimeSession,
						},
						MySQLRequests: []mysql.Request{{
							PacketBundle: mysql.PacketBundle{
								Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sql) + 1)}, Type: "COM_QUERY"},
								Message: &mysql.QueryPacket{Query: sql},
							},
						}},
						MySQLResponses: []mysql.Response{{
							PacketBundle: mysql.PacketBundle{
								Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16, SequenceID: 1}, Type: mysql.StatusToString(mysql.OK)},
								Message: &mysql.OKPacket{Header: mysql.OK, AffectedRows: 1, StatusFlags: 2, Info: fmt.Sprintf("boot-mysql-%04d", i)},
							},
							Payload: fmt.Sprintf("boot-mysql-%04d", i),
						}},
						ReqTimestampMock: ts,
						ResTimestampMock: ts.Add(time.Millisecond),
					},
					TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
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

			poolNames := make([]string, 0, totalStartup)
			var lastMock *models.Mock
			for i := 0; i < totalStartup; i++ {
				ts := t0.Add(-time.Duration(totalStartup-i) * time.Millisecond)
				m := tc.buildMock(i, ts)
				require.NoError(t, unfDisk.Add(m))
				poolNames = append(poolNames, m.Name)
				if i == lastIdx {
					lastMock = m
				}
			}
			unfDisk.Finalize()
			require.Greater(t, unfDisk.EstimatedDecodedBytes(), int64(32<<20), "corpus must engage exact-stage 32 MiB UnfilteredWindow")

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
			require.NotNil(t, p.unfWin, "real stage call must engage bounded UnfilteredWindow")
			require.Equal(t, int64(0), unfDisk.LoadAllCalls(), "exact staging must not call LoadAll")

			keys, pinned, _ := integrations.ExtractWindowKeys(lastMock)
			if tc.windowEvictabl {
				require.False(t, pinned, "%s recording #2000 must be window-indexed rather than unconditionally pinned", tc.name)
				require.NotEmpty(t, keys, "%s recording #2000 must carry window keys", tc.name)
				uniqueStaged := make(map[string]struct{})
				for _, m := range p.mm.StagedMocks() {
					if m != nil && m.Name != "" {
						uniqueStaged[m.Name] = struct{}{}
					}
				}
				require.Less(t, len(uniqueStaged), totalStartup, "%s initial resident set must stay bounded under 32 MiB window", tc.name)
				require.NoError(t, integrations.EnsureWindowCohort(p.mm, tc.kind, keys...))
			} else {
				require.True(t, pinned, "%s has no evictable window extractor and must remain pinned resident", tc.name)
			}

			pool, _, ok := integrations.OutsideTestPool(p.mm, tc.kind)
			require.True(t, ok, "app-start OutsideTestPool(%s) must be active", tc.name)
			var found *models.Mock
			for _, m := range pool {
				if m != nil && m.Name == lastMock.Name {
					found = m
					break
				}
			}
			require.NotNil(t, found, "app-start %s recording #2000 (%s) must be found through real stage call", tc.name, lastMock.Name)
			require.True(t, p.mm.UpdateUnFilteredMock(found, found), "app-start %s recording #2000 must consume cleanly", tc.name)
		})
	}
}

// TestExactStagingMySQL1100x100KBNoLifetimeEngagesBoundedWindow proves that
// 1,100 spilled 100 KB MySQL recordings without a stated lifetime trip the
// bounded UnfilteredWindow in UpdateMockParams (because DiskMocks counts
// respLen for default-hydrated MySQL/gRPC answers) and hold the window limit
// instead of loading all 1,100 mocks into memory.
func TestExactStagingMySQL1100x100KBNoLifetimeEngagesBoundedWindow(t *testing.T) {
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
	const poolN = 1100
	const payloadBytes = 100 * 1024
	payload := strings.Repeat("S", payloadBytes)
	poolNames := make([]string, 0, poolN)
	for i := 0; i < poolN; i++ {
		name := fmt.Sprintf("mysql-nolife-%04d", i)
		ts := t0.Add(time.Duration(i+1) * time.Millisecond)
		m := &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.MySQL,
			Spec: models.MockSpec{
				// Deliberately no lifetime metadata (legacy recording without stated lifetime).
				Metadata: map[string]string{"type": "data"},
				MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: "COM_QUERY"},
					Message: &mysql.QueryPacket{Query: fmt.Sprintf("SELECT v FROM big WHERE id = %d", i)},
				}}},
				MySQLResponses: []mysql.Response{{PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{Type: "MySQLTextResultSet"},
					Message: &mysql.TextResultSet{
						Columns: []*mysql.ColumnDefinition41{{Name: "v", Type: byte(mysql.FieldTypeString)}},
						Rows: []*mysql.TextRow{{Values: []mysql.ColumnEntry{
							{Type: mysql.FieldTypeString, Name: "v", Value: payload},
						}}},
					},
				}}},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
		}
		require.False(t, m.StatesLifetime(), "recording must not state a lifetime")
		require.NoError(t, unfDisk.Add(m))
		poolNames = append(poolNames, name)
	}
	unfDisk.Finalize()

	require.Greater(t, unfDisk.EstimatedDecodedBytes(), int64(32<<20),
		"1,100 x 100 KB spilled MySQL pool must exceed 32 MiB exact-stage window threshold")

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

	require.NotNil(t, p.unfWin, "1,100 x 100 KB MySQL pool must start bounded UnfilteredWindow")
	require.Equal(t, int64(0), unfDisk.LoadAllCalls(), "must not fall back to LoadAll")

	stats := p.unfWin.Stats()
	require.Equal(t, poolN, stats.TotalMocks)
	require.Greater(t, stats.ResidentMocks, 0)
	require.Less(t, stats.ResidentMocks, poolN/4, "window must keep resident mocks far below full 1,100-mock pool")
	require.LessOrEqual(t, stats.ResidentBytes, stats.BudgetBytes,
		"window must hold its byte limit (%d <= %d)", stats.ResidentBytes, stats.BudgetBytes)
}
