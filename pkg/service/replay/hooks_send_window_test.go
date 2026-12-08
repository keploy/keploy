package replay

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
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
