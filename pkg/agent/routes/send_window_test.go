package routes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/pkg/service/agent"
	"go.uber.org/zap"
)

type sendWindowHooks struct {
	agent.AgentHook
	beforeCalls    []string
	reanchorCalls  []string
	reanchorTimes  []time.Time
	reanchorResult bool
	reanchorErr    error
	afterCalls     []string
	afterLagCalls  []struct {
		set, tc string
		lag     time.Duration
	}
}

func (h *sendWindowHooks) BeforeSimulate(_ context.Context, _ time.Time, _ string, tc string) error {
	h.beforeCalls = append(h.beforeCalls, tc)
	return nil
}

func (h *sendWindowHooks) ReanchorSimulate(_ context.Context, at time.Time, _ string, tc string) (bool, error) {
	h.reanchorCalls = append(h.reanchorCalls, tc)
	h.reanchorTimes = append(h.reanchorTimes, at)
	return h.reanchorResult, h.reanchorErr
}

func (h *sendWindowHooks) AfterSimulate(_ context.Context, _ string, tc string) error {
	h.afterCalls = append(h.afterCalls, tc)
	return nil
}

func (h *sendWindowHooks) AfterSimulateWithLag(_ context.Context, set, tc string, lag time.Duration) error {
	h.afterLagCalls = append(h.afterLagCalls, struct {
		set, tc string
		lag     time.Duration
	}{set: set, tc: tc, lag: lag})
	return nil
}

func TestHandleBeforeSimulate_ReanchorDispatchAndFailClosed(t *testing.T) {
	prev := agent.ActiveHooks
	t.Cleanup(func() { agent.RegisterHooks(prev) })

	a := &Agent{logger: zap.NewNop()}
	reanchorBody := `{"timestamp":"2026-12-08T16:10:21.667482Z","testSetID":"test-set-3","testCaseName":"get-check-time-3","reanchor":true}`

	// 1. Hooks implementing SimulateReanchorHook returning true: routes ONLY to ReanchorSimulate
	//    and returns 200 {"reanchored":true}.
	h := &sendWindowHooks{reanchorResult: true}
	agent.RegisterHooks(h)
	rec := serve(a.HandleBeforeSimulate, http.MethodPost, reanchorBody)
	require.Equal(t, http.StatusOK, rec.Code)
	var resp models.BeforeSimulateResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.True(t, resp.Reanchored, "applied reanchor must return reanchored:true")
	require.Empty(t, h.beforeCalls, "reanchor must never double-invoke BeforeSimulate")
	require.Equal(t, []string{"get-check-time-3"}, h.reanchorCalls)
	require.Len(t, h.reanchorTimes, 1)
	require.Equal(t, time.Date(2026, 12, 8, 16, 10, 21, 667482000, time.UTC), h.reanchorTimes[0])

	// 1b. Hooks refusing re-anchor (reanchored=false, err=nil): returns 200 {"reanchored":false}
	//     so the CLI keeps the original lag origin instead of hiding the stall.
	h.reanchorResult = false
	recRefused := serve(a.HandleBeforeSimulate, http.MethodPost, reanchorBody)
	require.Equal(t, http.StatusOK, recRefused.Code)
	var respRefused models.BeforeSimulateResponse
	require.NoError(t, json.Unmarshal(recRefused.Body.Bytes(), &respRefused))
	require.False(t, respRefused.Reanchored, "refused reanchor must return reanchored:false")

	// 1c. Hooks returning a non-nil error: returns 500 Internal Server Error.
	h.reanchorErr = errors.New("clock write failed")
	require.Equal(t, http.StatusInternalServerError, serve(a.HandleBeforeSimulate, http.MethodPost, reanchorBody).Code)
	h.reanchorErr = nil

	// 2. Hooks without SimulateReanchorHook: fail closed with 501, never calling BeforeSimulate.
	plain := &beforeSimulateHooks{}
	agent.RegisterHooks(plain)
	require.Equal(t, http.StatusNotImplemented, serve(a.HandleBeforeSimulate, http.MethodPost, reanchorBody).Code)
	require.Empty(t, plain.frozen, "unsupported reanchor must not fall through to BeforeSimulate")

	// 3. Reanchor combined with mock.real under KEPLOY_PROVEN=1 is rejected with 400.
	t.Setenv(provenswitch.Env, "1")
	agent.RegisterHooks(h)
	h.beforeCalls, h.reanchorCalls = nil, nil
	realReanchorBody := `{"timestamp":"2026-12-08T16:10:21Z","testSetID":"s","testCaseName":"tc","real":["db:5432"],"reanchor":true}`
	require.Equal(t, http.StatusBadRequest, serve(a.HandleBeforeSimulate, http.MethodPost, realReanchorBody).Code)
	require.Empty(t, h.beforeCalls)
	require.Empty(t, h.reanchorCalls)
}

func TestHandleAfterSimulate_SendLagDispatchAndFallback(t *testing.T) {
	prev := agent.ActiveHooks
	t.Cleanup(func() { agent.RegisterHooks(prev) })

	a := &Agent{logger: zap.NewNop()}

	// 1. Hooks implementing AfterSimulateLagHook receive positive SendLagNS.
	h := &sendWindowHooks{}
	agent.RegisterHooks(h)
	lagBody := `{"testSetID":"test-set-3","testCaseName":"get-check-time-3","sendLagNs":975800000}`
	require.Equal(t, http.StatusOK, serve(a.HandleAfterSimulate, http.MethodPost, lagBody).Code)
	require.Empty(t, h.afterCalls)
	require.Len(t, h.afterLagCalls, 1)
	require.Equal(t, "test-set-3", h.afterLagCalls[0].set)
	require.Equal(t, "get-check-time-3", h.afterLagCalls[0].tc)
	require.Equal(t, 975800000*time.Nanosecond, h.afterLagCalls[0].lag)

	// 2. Zero lag routes to plain AfterSimulate.
	zeroBody := `{"testSetID":"test-set-3","testCaseName":"get-check-time-1"}`
	require.Equal(t, http.StatusOK, serve(a.HandleAfterSimulate, http.MethodPost, zeroBody).Code)
	require.Equal(t, []string{"get-check-time-1"}, h.afterCalls)

	// 3. Hooks without AfterSimulateLagHook fall back cleanly to AfterSimulate even when sendLagNs > 0.
	plain := &beforeSimulateHooks{}
	agent.RegisterHooks(plain)
	require.Equal(t, http.StatusOK, serve(a.HandleAfterSimulate, http.MethodPost, lagBody).Code)
}
