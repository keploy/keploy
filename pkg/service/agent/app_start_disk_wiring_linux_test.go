//go:build linux

package agent

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	coreAgent "go.keploy.io/server/v3/pkg/agent"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type appStartWiringProxy struct {
	*captureExactProxy
	recordingSourceCalls int
	appStartSourceCalls  int
	appStartDiskCalls    int
	lastAllOnDisk        bool
}

func (p *appStartWiringProxy) SetRecordingSource(src func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error) error {
	p.recordingSourceCalls++
	p.mm.SetRecordingSource(src)
	return nil
}

func (p *appStartWiringProxy) SetAppStartRecordingSource(src func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error) error {
	p.appStartSourceCalls++
	p.mm.SetAppStartRecordingSource(src)
	return nil
}

func (p *appStartWiringProxy) SetAppStartDiskSource(src func(kind models.Kind, keys []string, isResident func(string) bool, visit func(name string, load func() (*models.Mock, error)) bool) error, allStagedOnDisk bool) error {
	p.appStartDiskCalls++
	p.lastAllOnDisk = allStagedOnDisk
	p.mm.SetAppStartDiskSource(src, allStagedOnDisk)
	return nil
}

var (
	_ coreAgent.RecordingSourceSetter         = (*appStartWiringProxy)(nil)
	_ coreAgent.AppStartRecordingSourceSetter = (*appStartWiringProxy)(nil)
	_ coreAgent.AppStartDiskSourceSetter      = (*appStartWiringProxy)(nil)
)

// TestReadKindFromDiskWiresAppStartKeyedLookupPast1024 verifies end-to-end
// through Agent.UpdateMockParams that:
//  1. Agent.readKindFromDisk wires SetAppStartRecordingSource (and does NOT
//     call miss-diagnosis SetRecordingSource on non-exact staging paths).
//  2. FindExactAppStartDiskMock finds recording #2,499 (past the 1,024 bound)
//     in <= 2 disk decodes with 0 warnings using the Agent-installed keyed
//     source, without any manual SetRecordingSource call in the test.
//  3. ResetForReplaySession clears the staged keyed source so a lookup before
//     the next staging cannot read the previous session's disk store.
func TestReadKindFromDiskWiresAppStartKeyedLookupPast1024(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	cleanupKeys := models.RegisterRequestKeys(models.GENERIC, func(m *models.Mock) []string {
		if m == nil || len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericRequests[0].Message) == 0 {
			return nil
		}
		return []string{m.Spec.GenericRequests[0].Message[0].Data}
	})
	t.Cleanup(cleanupKeys)

	ctx := context.Background()
	a, _ := wireAgent(t, models.MODE_TEST)
	core, logs := observer.New(zap.WarnLevel)
	logger := zap.New(core)
	p := &appStartWiringProxy{captureExactProxy: &captureExactProxy{servingProxy: newServingProxy()}}
	a.Proxy = p

	unfDisk, err := proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = unfDisk.Close() })
	unfDisk.SetIndexBudget(4 << 20)

	const total = 2500
	const targetIdx = 2499
	poolNames := make([]string, 0, total)
	for i := 0; i < total; i++ {
		name := fmt.Sprintf("agent-wired-%04d", i)
		ts := t0.Add(time.Duration(i+1) * time.Millisecond)
		m := &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":                     "config",
					models.MetadataLifetimeKey: models.MetadataLifetimeSession,
				},
				GenericRequests: []models.Payload{{
					Origin:  models.FromClient,
					Message: []models.OutputBinary{{Type: models.String, Data: fmt.Sprintf("get k:%d", i)}},
				}},
				GenericResponses: []models.Payload{{
					Origin:  models.FromServer,
					Message: []models.OutputBinary{{Type: models.String, Data: fmt.Sprintf("val:%d", i)}},
				}},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
		}
		require.NoError(t, unfDisk.Add(m))
		poolNames = append(poolNames, name)
	}
	unfDisk.Finalize()

	st := &ClientMockStorage{unfilteredDisk: unfDisk}
	a.finalizeClientMocks(ctx, st)

	// 1. Non-exact UpdateMockParams (e.g. sandbox replay) must wire ONLY
	// SetAppStartRecordingSource, never SetRecordingSource.
	require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:  models.BaseTime,
		BeforeTime: t0.Add(time.Hour),
	}))
	require.Equal(t, 0, p.recordingSourceCalls, "readKindFromDisk must not call miss-diagnosis SetRecordingSource on non-exact path")
	require.GreaterOrEqual(t, p.appStartSourceCalls, 1, "readKindFromDisk must wire SetAppStartRecordingSource")

	// 2. Exact-stage UpdateMockParams at app start: keyed lookup finds #2,499
	// in <= 2 decodes with 0 warnings using only Agent's own wiring.
	p.recordingSourceCalls = 0
	p.appStartSourceCalls = 0
	require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:              models.BaseTime,
		BeforeTime:             t0.Add(time.Hour),
		FirstRecordedTestStart: t0,
		Exact: &models.ExactServing{
			Stage: true,
			Pool:  poolNames,
		},
	}))
	require.GreaterOrEqual(t, p.appStartSourceCalls, 1)

	targetReq := fmt.Sprintf("get k:%d", targetIdx)
	targetName := fmt.Sprintf("agent-wired-%04d", targetIdx)
	before := unfDisk.DiskLoads()
	hit, herr := integrations.FindExactAppStartDiskMock(p.mm, integrations.AppStartDiskLookup{
		Kind:       models.GENERIC,
		Keys:       []string{targetReq},
		RequestKey: targetReq,
		IsRead:     true,
		Equal: func(c *models.Mock) bool {
			return c != nil && len(c.Spec.GenericRequests) > 0 && len(c.Spec.GenericRequests[0].Message) > 0 &&
				c.Spec.GenericRequests[0].Message[0].Data == targetReq
		},
		Logger: logger,
	})
	require.NoError(t, herr)
	require.NotNil(t, hit, "Agent-wired keyed lookup must find #2,499 past 1,024")
	require.Equal(t, targetName, hit.Name)
	require.LessOrEqual(t, unfDisk.DiskLoads()-before, int64(2), "keyed lookup must decode <= 2 entries for #2,499")
	require.Equal(t, 0, logs.Len(), "keyed lookup must emit 0 warnings")

	// 3. ResetForReplaySession clears recorded.staged so a lookup before next
	// staging cannot read the previous session's disk store.
	p.mm.ResetForReplaySession()
	usedIdx, rerr := integrations.RangeRecordedSetByKeys(p.mm, models.GENERIC, []string{targetReq}, func(string, func() (*models.Mock, error)) bool {
		return true
	})
	require.NoError(t, rerr)
	require.False(t, usedIdx, "ResetForReplaySession must clear staged keyed recording source")
}

// TestReadKindFromDiskWiresAppStartDiskSource_PerTestOnlyAndMixedOrder proves
// Agent.appStartDiskSource() and readKindFromDisk() end-to-end for:
//  1. per-test diskMocks only: serves resident boot recordings with 0 disk
//     decodes while skipping 200 non-resident per-test entries on disk;
//  2. both diskMocks + unfilteredDisk: merges resident per-test boot entries
//     and on-disk session entries in exact ascending recorded order (r1, r2,
//     r3, r3) with 0 decodes of non-resident per-test entries.
func TestReadKindFromDiskWiresAppStartDiskSource_PerTestOnlyAndMixedOrder(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	cleanupKeys := models.RegisterRequestKeys(models.GENERIC, func(m *models.Mock) []string {
		if m == nil || len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericRequests[0].Message) == 0 {
			return nil
		}
		return []string{m.Spec.GenericRequests[0].Message[0].Data}
	})
	t.Cleanup(cleanupKeys)

	mkMock := func(name, req, resp string, ts time.Time, lt models.Lifetime) *models.Mock {
		ltTag := models.MetadataLifetimePerTest
		typ := "mocks"
		if lt == models.LifetimeSession {
			ltTag = models.MetadataLifetimeSession
			typ = "config"
		}
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":                     typ,
					models.MetadataLifetimeKey: ltTag,
				},
				GenericRequests: []models.Payload{{
					Origin:  models.FromClient,
					Message: []models.OutputBinary{{Type: models.String, Data: req}},
				}},
				GenericResponses: []models.Payload{{
					Origin:  models.FromServer,
					Message: []models.OutputBinary{{Type: models.String, Data: resp}},
				}},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: lt},
		}
	}
	eq := func(want string) func(*models.Mock) bool {
		return func(c *models.Mock) bool {
			return c != nil && len(c.Spec.GenericRequests) > 0 && len(c.Spec.GenericRequests[0].Message) > 0 &&
				c.Spec.GenericRequests[0].Message[0].Data == want
		}
	}

	t.Run("per_test_disk_only_zero_decodes", func(t *testing.T) {
		ctx := context.Background()
		a, _ := wireAgent(t, models.MODE_TEST)
		p := &appStartWiringProxy{captureExactProxy: &captureExactProxy{servingProxy: newServingProxy()}}
		a.Proxy = p

		ptDisk, err := proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 0)
		require.NoError(t, err)
		t.Cleanup(func() { _ = ptDisk.Close() })
		ptDisk.SetIndexBudget(4 << 20)

		b1 := mkMock("pt-boot-1", "GET boot", "v1", t0.Add(1*time.Millisecond), models.LifetimePerTest)
		b2 := mkMock("pt-boot-2", "GET boot", "v2", t0.Add(2*time.Millisecond), models.LifetimePerTest)
		require.NoError(t, ptDisk.Add(b1))
		require.NoError(t, ptDisk.Add(b2))
		for i := 0; i < 200; i++ {
			require.NoError(t, ptDisk.Add(mkMock(
				fmt.Sprintf("pt-test-%03d", i),
				"GET boot",
				fmt.Sprintf("t%d", i),
				t0.Add(time.Duration(10+i)*time.Second),
				models.LifetimePerTest,
			)))
		}
		ptDisk.Finalize()

		a.finalizeClientMocks(ctx, &ClientMockStorage{diskMocks: ptDisk})
		require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime:              models.BaseTime,
			BeforeTime:             t0.Add(time.Hour),
			FirstRecordedTestStart: t0.Add(5 * time.Second),
			StrictMockWindow:       true,
			Exact: &models.ExactServing{
				Stage: true,
				Pool:  []string{"pt-boot-1", "pt-boot-2"},
			},
		}))
		require.True(t, p.lastAllOnDisk)
		before := ptDisk.DiskLoads()
		for _, want := range []string{"pt-boot-1", "pt-boot-2", "pt-boot-2"} {
			hit, herr := integrations.FindExactAppStartDiskMock(p.mm, integrations.AppStartDiskLookup{
				Kind:       models.GENERIC,
				Keys:       []string{"GET boot"},
				RequestKey: "GET boot",
				IsRead:     true,
				Equal:      eq("GET boot"),
			})
			require.NoError(t, herr)
			require.NotNil(t, hit)
			require.Equal(t, want, hit.Name)
		}
		require.Equal(t, int64(0), ptDisk.DiskLoads()-before, "must decode 0 non-resident per-test entries")
	})

	t.Run("both_disks_mixed_lifetimes_recorded_order", func(t *testing.T) {
		ctx := context.Background()
		a, _ := wireAgent(t, models.MODE_TEST)
		p := &appStartWiringProxy{captureExactProxy: &captureExactProxy{servingProxy: newServingProxy()}}
		a.Proxy = p

		ptDisk, err := proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 0)
		require.NoError(t, err)
		t.Cleanup(func() { _ = ptDisk.Close() })
		ptDisk.SetIndexBudget(4 << 20)

		unfDisk, err := proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 0)
		require.NoError(t, err)
		t.Cleanup(func() { _ = unfDisk.Close() })
		unfDisk.SetIndexBudget(4 << 20)
		unfDisk.SetSortByReqTime()

		// r1 (per-test boot, t+1ms), r2 (session on unfDisk, t+2ms), r3 (per-test boot, t+3ms).
		r1 := mkMock("mix-1", "GET mix", "v1", t0.Add(1*time.Millisecond), models.LifetimePerTest)
		r2 := mkMock("mix-2", "GET mix", "v2", t0.Add(2*time.Millisecond), models.LifetimeSession)
		r3 := mkMock("mix-3", "GET mix", "v3", t0.Add(3*time.Millisecond), models.LifetimePerTest)
		require.NoError(t, ptDisk.Add(r3))
		require.NoError(t, ptDisk.Add(r1))
		for i := 0; i < 200; i++ {
			require.NoError(t, ptDisk.Add(mkMock(
				fmt.Sprintf("mix-pt-%03d", i),
				"GET mix",
				fmt.Sprintf("t%d", i),
				t0.Add(time.Duration(20+i)*time.Second),
				models.LifetimePerTest,
			)))
		}
		ptDisk.Finalize()
		require.NoError(t, unfDisk.Add(r2))
		unfDisk.Finalize()

		a.finalizeClientMocks(ctx, &ClientMockStorage{diskMocks: ptDisk, unfilteredDisk: unfDisk})
		require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime:              models.BaseTime,
			BeforeTime:             t0.Add(time.Hour),
			FirstRecordedTestStart: t0.Add(5 * time.Second),
			StrictMockWindow:       true,
			Exact: &models.ExactServing{
				Stage: true,
				Pool:  []string{"mix-1", "mix-2", "mix-3"},
			},
		}))
		require.True(t, p.lastAllOnDisk)
		ptBefore := ptDisk.DiskLoads()
		for _, want := range []string{"mix-1", "mix-2", "mix-3", "mix-3"} {
			hit, herr := integrations.FindExactAppStartDiskMock(p.mm, integrations.AppStartDiskLookup{
				Kind:       models.GENERIC,
				Keys:       []string{"GET mix"},
				RequestKey: "GET mix",
				IsRead:     true,
				Equal:      eq("GET mix"),
			})
			require.NoError(t, herr)
			require.NotNil(t, hit)
			require.Equal(t, want, hit.Name)
		}
		require.Equal(t, int64(0), ptDisk.DiskLoads()-ptBefore, "must decode 0 non-resident per-test entries")
	})
}
