package agent

import (
	"context"
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func runHalfTimedPass1RetainProbe(t *testing.T, halfTimed bool) int64 {
	t.Helper()
	const (
		numTests   = 30
		perTestCnt = 120
		unfCnt     = 1100 // > unfilteredResidentLimit (1024): disk tier is used
	)
	ctx := context.Background()
	p := &legacyReplayProxy{retainingMgrProxy: newRetainingMgrProxy()}
	t.Cleanup(p.mm.Close)
	cfg := &config.Config{Agent: config.Agent{Mode: models.MODE_TEST}, Test: config.Test{StrictMockWindow: true}}
	a := &Agent{logger: zap.NewNop(), Proxy: p, config: cfg}
	t.Cleanup(func() { a.finalizeClientMocks(ctx, &ClientMockStorage{}) })

	base := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	streamMocksViaPipe(t, a, perTestCnt, unfCnt,
		func(i int) *models.Mock {
			testIdx := i % numTests
			slot := i / numTests
			ts := base.Add(time.Duration(testIdx)*2*time.Second + time.Duration(slot)*15*time.Millisecond)
			return makeLegacyMongoDataMock(fmt.Sprintf("pt-mongo-%04d", i), i, 256, ts)
		},
		func(i int) *models.Mock {
			ts := base.Add(-20*time.Minute + time.Duration(i)*50*time.Millisecond)
			m := makeLegacySessionHTTPMock(i, 256, ts)
			if halfTimed && i == unfCnt-1 {
				m.Spec.ResTimestampMock = time.Time{}
			}
			return m
		},
	)
	st := loadStorage(t, a)
	if st.unfilteredDisk == nil {
		t.Fatalf("expected unfilteredDisk")
	}
	if err := a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime: models.BaseTime, BeforeTime: base.Add(2 * time.Hour), FirstRecordedTestStart: base,
		UseMappingBased: false, StrictMockWindow: true, AgentOwnsConsumed: true,
	}); err != nil {
		t.Fatalf("initial UpdateMockParams: %v", err)
	}
	for testIdx := 0; testIdx < numTests; testIdx++ {
		start := base.Add(time.Duration(testIdx) * 2 * time.Second)
		if err := a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime: start, BeforeTime: start.Add(500 * time.Millisecond),
			UseMappingBased: false, StrictMockWindow: true, AgentOwnsConsumed: true,
		}); err != nil {
			t.Fatalf("test %d UpdateMockParams: %v", testIdx, err)
		}
	}
	return st.unfilteredDisk.LoadAllCalls()
}

// TestHalfTimedPass1Retain guards against NO-SURPRISES.md B1: a single
// half-timed session mock (ReqTimestampMock set, ResTimestampMock zero) must
// NOT disable pass-1 unfiltered retention (LoadAll must stay <= 1 across 30
// timestamp-mode tests with KEPLOY_MOCK_WINDOW both unset and off).
func TestHalfTimedPass1Retain(t *testing.T) {
	prevHooks := ActiveHooks
	ActiveHooks = &captureHook{}
	t.Cleanup(func() { ActiveHooks = prevHooks })

	for _, tc := range []struct {
		name string
		env  string
	}{
		{name: "window_default", env: ""},
		{name: "window_off", env: "off"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(proxy.EnvMockWindow, tc.env)
			plain := runHalfTimedPass1RetainProbe(t, false)
			half := runHalfTimedPass1RetainProbe(t, true)
			t.Logf("pass-1 LoadAll over 30 tests (KEPLOY_MOCK_WINDOW=%q): allTimed=%d withHalfTimed=%d", tc.env, plain, half)
			if plain > 1 {
				t.Fatalf("all-timed pass-1 LoadAll=%d, want <= 1", plain)
			}
			if half > 1 {
				t.Fatalf("half-timed session mock disabled pass-1 unfiltered retain: LoadAll=%d, want <= 1", half)
			}
		})
	}
}
