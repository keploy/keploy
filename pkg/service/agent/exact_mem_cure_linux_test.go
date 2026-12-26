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
