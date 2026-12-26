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

var (
	_ coreAgent.RecordingSourceSetter         = (*appStartWiringProxy)(nil)
	_ coreAgent.AppStartRecordingSourceSetter = (*appStartWiringProxy)(nil)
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
