//go:build linux

package agent

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/starts"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type scopeBeginMarkingProxy struct {
	*servingProxy
}

func (p *scopeBeginMarkingProxy) MarkTestScopeBegun() {
	p.mm.MarkTestScopeBegun()
}

func (p *scopeBeginMarkingProxy) SetWorkerScope(pid uint32, names []string) {
	p.mm.MarkTestScopeBegun()
}

func (p *scopeBeginMarkingProxy) ClearWorkerScope(pid uint32) {}

func TestBeginScope_UnmappedAndPIDScopeMarkBeforeFirstTestFalse(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")
	starts.Default.Reset()
	t.Cleanup(starts.Default.Reset)

	ctx := context.Background()
	at := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	boot := stageMock("mock-boot-scope", "/boot", at)
	t1 := stageMock("mock-t1-scope", "/t1", at.Add(10*time.Second))

	t.Run("unmapped_test_begin_flips_BeforeFirstTest_false", func(t *testing.T) {
		p := &scopeBeginMarkingProxy{servingProxy: newServingProxy()}
		t.Cleanup(p.mm.Close)
		cfg := &config.Config{}
		cfg.Agent.Mode = models.MODE_TEST
		cfg.Agent.MockMode = true
		a := New(zap.NewNop(), nil, p, nil, nil, cfg)

		require.NoError(t, a.StoreMocks(ctx, []*models.Mock{t1}, []*models.Mock{boot}))
		require.NoError(t, a.SetScopeTable(ctx, map[string][]string{"TestMapped": {"mock-t1-scope"}}))
		require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime:  models.BaseTime,
			BeforeTime: at.Add(time.Hour),
		}))

		require.True(t, p.mm.BeforeFirstTest(), "before any test begins, BeforeFirstTest must be true")
		require.True(t, integrations.AllowSingleRecordedOutsideValue(p.mm, boot))

		// Begin a test with NO entry in scopeTable (scope.go case !ok || len(names) == 0).
		require.NoError(t, a.BeginScope(ctx, "TestUnmapped", 0))
		require.False(t, p.mm.BeforeFirstTest(), "unmapped non-suite BeginScope must flip BeforeFirstTest to false")
		require.False(t, integrations.AllowSingleRecordedOutsideValue(p.mm, boot))
		require.False(t, p.mm.HasAnyTestOrScopeFired(), "unmapped BeginScope must not disturb RearmAppStart scopeFiredThisSet")
	})

	t.Run("pid_begin_and_end_keeps_BeforeFirstTest_false_in_gap", func(t *testing.T) {
		starts.Default.Reset()
		t.Cleanup(starts.Default.Reset)
		marked(t, "TestMapped")

		p := &scopeBeginMarkingProxy{servingProxy: newServingProxy()}
		t.Cleanup(p.mm.Close)
		cfg := &config.Config{}
		cfg.Agent.Mode = models.MODE_TEST
		cfg.Agent.MockMode = true
		a := New(zap.NewNop(), nil, p, nil, nil, cfg)

		require.NoError(t, a.StoreMocks(ctx, []*models.Mock{t1}, []*models.Mock{boot}))
		require.NoError(t, a.SetScopeTable(ctx, map[string][]string{"TestMapped": {"mock-t1-scope"}}))
		require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime:  models.BaseTime,
			BeforeTime: at.Add(time.Hour),
		}))

		require.True(t, p.mm.BeforeFirstTest())
		require.NoError(t, a.BeginScope(ctx, "TestMapped", 88055))
		require.False(t, p.mm.BeforeFirstTest())
		require.NoError(t, a.EndScope(ctx, "TestMapped", 88055))
		require.False(t, p.mm.BeforeFirstTest(), "gap after PID EndScope must keep BeforeFirstTest=false")
		require.False(t, integrations.AllowSingleRecordedOutsideValue(p.mm, boot))
		require.False(t, p.mm.HasAnyTestOrScopeFired(), "PID BeginScope/EndScope must not set scopeFiredThisSet")
	})
}
