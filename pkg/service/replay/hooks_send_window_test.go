package replay

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	agentClient "go.keploy.io/server/v3/pkg/platform/http"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

type sendWindowTestInst struct {
	bpNoAgent
	beforeDelay time.Duration

	mu         sync.Mutex
	afterLags  []time.Duration
	afterPlain int
	realCalls  int
}

func (s *sendWindowTestInst) BeforeSimulate(_ context.Context, _ *time.Time, _, _ string) error {
	if s.beforeDelay > 0 {
		time.Sleep(s.beforeDelay)
	}
	return nil
}

func (s *sendWindowTestInst) BeforeSimulateReal(_ context.Context, _ *time.Time, _, _ string, _ []string) error {
	s.mu.Lock()
	s.realCalls++
	s.mu.Unlock()
	if s.beforeDelay > 0 {
		time.Sleep(s.beforeDelay)
	}
	return nil
}

func (s *sendWindowTestInst) AfterSimulate(_ context.Context, _, _ string) error {
	s.mu.Lock()
	s.afterPlain++
	s.mu.Unlock()
	return nil
}

func (s *sendWindowTestInst) AfterSimulateWithLag(_ context.Context, _, _ string, sendLag time.Duration) error {
	s.mu.Lock()
	s.afterLags = append(s.afterLags, sendLag)
	s.mu.Unlock()
	return nil
}

func TestHooksSimulateRequest_MeasuresSendLagAndSupportsBeforeRequestWrite(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		name := "proven=unset"
		if proven == "1" {
			name = "proven=1"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			var hookRanBeforeHandler atomic.Bool
			var hookCalled atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if hookCalled.Load() > 0 {
					hookRanBeforeHandler.Store(true)
				}
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("ok"))
			}))
			defer srv.Close()

			cfg := config.New()
			cfg.Test.BasePath = srv.URL
			cfg.Test.APITimeout = 5

			tc := &models.TestCase{
				Name: "get-check-time-3",
				Kind: models.HTTP,
				HTTPReq: models.HTTPReq{
					Method:     models.Method("GET"),
					URL:        srv.URL + "/check-time",
					ProtoMajor: 1,
					ProtoMinor: 1,
					Timestamp:  time.Date(2026, 12, 8, 16, 10, 21, 0, time.UTC),
				},
			}

			// 1. Without BeforeRequestWrite hook: 120ms stall inside BeforeSimulate
			//    is reported verbatim as SendLag in AfterSimulateWithLag.
			inst1 := &sendWindowTestInst{beforeDelay: 120 * time.Millisecond}
			h1 := newHooks(zap.NewNop(), cfg, inst1, true)
			_, err := h1.SimulateRequest(context.Background(), tc, "test-set-3")
			require.NoError(t, err)
			require.Len(t, inst1.afterLags, 1)
			require.GreaterOrEqual(t, inst1.afterLags[0], 100*time.Millisecond, "send lag must capture BeforeSimulate-to-GotConn stall")

			// 2. With BeforeRequestWrite hook that re-anchors: sees >= 100ms lag,
			//    runs before server receives request, and resets reported SendLag.
			inst2 := &sendWindowTestInst{beforeDelay: 120 * time.Millisecond}
			h2 := newHooks(zap.NewNop(), cfg, inst2, true)
			var seenLag time.Duration
			h2.SetBeforeRequestWrite(func(_ context.Context, gotTC *models.TestCase, at *time.Time, setID string, sinceFreeze time.Duration) (time.Time, bool) {
				hookCalled.Add(1)
				seenLag = sinceFreeze
				require.Equal(t, "get-check-time-3", gotTC.Name)
				require.Equal(t, "test-set-3", setID)
				require.NotNil(t, at)
				return time.Now(), true
			})
			_, err = h2.SimulateRequest(context.Background(), tc, "test-set-3")
			require.NoError(t, err)
			require.Equal(t, int32(1), hookCalled.Load())
			require.True(t, hookRanBeforeHandler.Load(), "BeforeRequestWrite must run before server handles request")
			require.GreaterOrEqual(t, seenLag, 100*time.Millisecond)
			require.Len(t, inst2.afterLags, 1)
			require.Less(t, inst2.afterLags[0], 80*time.Millisecond, "post-reanchor SendLag must reflect refreshed anchor")

			// 2b. With BeforeRequestWrite hook that refuses re-anchor (ok=false, even
			//     with a non-zero timestamp): must NOT reset lag origin so full stall
			//     lag is preserved in AfterSimulateWithLag.
			instRefused := &sendWindowTestInst{beforeDelay: 120 * time.Millisecond}
			hRefused := newHooks(zap.NewNop(), cfg, instRefused, true)
			hRefused.SetBeforeRequestWrite(func(_ context.Context, _ *models.TestCase, _ *time.Time, _ string, _ time.Duration) (time.Time, bool) {
				return time.Now(), false
			})
			_, err = hRefused.SimulateRequest(context.Background(), tc, "test-set-3")
			require.NoError(t, err)
			require.Len(t, instRefused.afterLags, 1)
			require.GreaterOrEqual(t, instRefused.afterLags[0], 100*time.Millisecond, "refused re-anchor (ok=false) must preserve original lag origin")
			require.Less(t, instRefused.afterLags[0], 10*time.Second, "refused re-anchor lag must remain bounded")

			// 2c. With BeforeRequestWrite hook returning zero anchor and ok=true:
			//     must NOT reset lag origin (resetting to zero time.Time would produce a ~292y lag).
			instZero := &sendWindowTestInst{beforeDelay: 120 * time.Millisecond}
			hZero := newHooks(zap.NewNop(), cfg, instZero, true)
			hZero.SetBeforeRequestWrite(func(_ context.Context, _ *models.TestCase, _ *time.Time, _ string, _ time.Duration) (time.Time, bool) {
				return time.Time{}, true
			})
			_, err = hZero.SimulateRequest(context.Background(), tc, "test-set-3")
			require.NoError(t, err)
			require.Len(t, instZero.afterLags, 1)
			require.GreaterOrEqual(t, instZero.afterLags[0], 100*time.Millisecond, "zero anchor must preserve original lag origin")
			require.Less(t, instZero.afterLags[0], 10*time.Second, "zero anchor must not replace lag origin with time.Time{}")

			// 3. Under KEPLOY_PROVEN=1, mock.real test cases must NOT invoke BeforeRequestWrite.
			if proven == "1" {
				hookCalled.Store(0)
				inst3 := &sendWindowTestInst{beforeDelay: 60 * time.Millisecond}
				h3 := newHooks(zap.NewNop(), cfg, inst3, true)
				h3.SetBeforeRequestWrite(func(_ context.Context, _ *models.TestCase, _ *time.Time, _ string, _ time.Duration) (time.Time, bool) {
					hookCalled.Add(1)
					return time.Now(), true
				})
				realTC := *tc
				realTC.Real = []string{"db:5432"}
				_, err = h3.SimulateRequest(context.Background(), &realTC, "test-set-3")
				require.NoError(t, err)
				require.Equal(t, int32(0), hookCalled.Load(), "mock.real case must not trigger clock reanchor hook")
				require.Equal(t, 1, inst3.realCalls)
			}
		})
	}
}

func TestHooksBeforeSimulateReanchor_ForwardsWireResult(t *testing.T) {
	at := time.Date(2026, 12, 8, 16, 10, 21, 667482000, time.UTC)

	for _, proven := range []string{"", "1"} {
		mode := "proven=unset"
		if proven == "1" {
			mode = "proven=1"
		}
		t.Run(mode, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)

			cases := []struct {
				name           string
				status         int
				body           string
				wantReanchored bool
				wantErr        bool
			}{
				{name: "applied_true", status: http.StatusOK, body: `{"reanchored":true}`, wantReanchored: true},
				{name: "refused_false", status: http.StatusOK, body: `{"reanchored":false}`, wantReanchored: false},
				{name: "refused_204", status: http.StatusNoContent, body: ``, wantReanchored: false},
				{name: "error_500", status: http.StatusInternalServerError, body: `boom`, wantReanchored: false, wantErr: true},
			}

			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					var gotReq models.BeforeSimulateRequest
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						require.Equal(t, "/hooks/before-simulate", r.URL.Path)
						require.NoError(t, json.NewDecoder(r.Body).Decode(&gotReq))
						w.WriteHeader(tc.status)
						if tc.body != "" {
							_, _ = w.Write([]byte(tc.body))
						}
					}))
					defer srv.Close()

					cfg := config.New()
					cfg.Agent.AgentURI = srv.URL
					cli := agentClient.New(zap.NewNop(), nil, cfg)
					h := NewHooks(zap.NewNop(), cfg, cli)
					rc, ok := h.(interface {
						BeforeSimulateReanchor(context.Context, *time.Time, string, string) (bool, error)
					})
					require.True(t, ok, "NewHooks must expose BeforeSimulateReanchor")

					got, err := rc.BeforeSimulateReanchor(context.Background(), &at, "test-set-3", "get-check-time-3")
					if tc.wantErr {
						require.Error(t, err)
					} else {
						require.NoError(t, err)
					}
					require.Equal(t, tc.wantReanchored, got)
					require.Equal(t, models.BeforeSimulateRequest{
						TimeStamp:    at,
						TestSetID:    "test-set-3",
						TestCaseName: "get-check-time-3",
						Reanchor:     true,
					}, gotReq)
				})
			}

			t.Run("unsupported_instrumentation_fails_closed", func(t *testing.T) {
				h := newHooks(zap.NewNop(), config.New(), &sendWindowTestInst{}, true)
				got, err := h.BeforeSimulateReanchor(context.Background(), &at, "test-set-3", "get-check-time-3")
				require.NoError(t, err)
				require.False(t, got, "instrumentation without BeforeSimulateReanchor must fail closed to false")
			})
		})
	}
}
