package replay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/internal/testnet"
	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/routes"
	"go.keploy.io/server/v3/pkg/models"
	agentClient "go.keploy.io/server/v3/pkg/platform/http"
	"go.keploy.io/server/v3/pkg/provenswitch"
	agentsvc "go.keploy.io/server/v3/pkg/service/agent"
	"go.uber.org/zap"
	"google.golang.org/grpc"
)

type sendWindowTestInst struct {
	bpNoAgent
	beforeDelay   time.Duration
	beforeRealErr error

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
	return s.beforeRealErr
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
			var handlerAtMu sync.Mutex
			var handlerAt time.Time
			getHandlerAt := func() time.Time {
				handlerAtMu.Lock()
				defer handlerAtMu.Unlock()
				return handlerAt
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				handlerAtMu.Lock()
				handlerAt = time.Now()
				handlerAtMu.Unlock()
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
			var reanchorAt time.Time
			h2.SetBeforeRequestWrite(func(_ context.Context, gotTC *models.TestCase, at *time.Time, setID string, sinceFreeze time.Duration) (time.Time, bool, error) {
				hookCalled.Add(1)
				seenLag = sinceFreeze
				require.Equal(t, "get-check-time-3", gotTC.Name)
				require.Equal(t, "test-set-3", setID)
				require.NotNil(t, at)
				reanchorAt = time.Now()
				return reanchorAt, true, nil
			})
			_, err = h2.SimulateRequest(context.Background(), tc, "test-set-3")
			require.NoError(t, err)
			require.Equal(t, int32(1), hookCalled.Load())
			require.True(t, hookRanBeforeHandler.Load(), "BeforeRequestWrite must run before server handles request")
			require.GreaterOrEqual(t, seenLag, 100*time.Millisecond)
			require.Len(t, inst2.afterLags, 1)
			require.LessOrEqual(t, inst2.afterLags[0], getHandlerAt().Sub(reanchorAt), "post-reanchor SendLag must be bounded by elapsed time from reanchor to server handler")
			require.Less(t, inst2.afterLags[0], seenLag, "post-reanchor SendLag must reflect refreshed anchor")

			// 2b. With BeforeRequestWrite hook that refuses re-anchor (ok=false, even
			//     with a non-zero timestamp): must NOT reset lag origin so full stall
			//     lag is preserved in AfterSimulateWithLag.
			instRefused := &sendWindowTestInst{beforeDelay: 120 * time.Millisecond}
			hRefused := newHooks(zap.NewNop(), cfg, instRefused, true)
			hRefused.SetBeforeRequestWrite(func(_ context.Context, _ *models.TestCase, _ *time.Time, _ string, _ time.Duration) (time.Time, bool, error) {
				return time.Now(), false, nil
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
			hZero.SetBeforeRequestWrite(func(_ context.Context, _ *models.TestCase, _ *time.Time, _ string, _ time.Duration) (time.Time, bool, error) {
				return time.Time{}, true, nil
			})
			_, err = hZero.SimulateRequest(context.Background(), tc, "test-set-3")
			require.NoError(t, err)
			require.Len(t, instZero.afterLags, 1)
			require.GreaterOrEqual(t, instZero.afterLags[0], 100*time.Millisecond, "zero anchor must preserve original lag origin")
			require.Less(t, instZero.afterLags[0], 10*time.Second, "zero anchor must not replace lag origin with time.Time{}")

			// 3. mock.real test cases skip send-window tracking only under
			//    KEPLOY_PROVEN=1; when proven mode is unset, mock.real is
			//    ignored and the test runs on the frozen clock, so
			//    BeforeRequestWrite and send-window lag reporting stay active.
			hookCalled.Store(0)
			inst3 := &sendWindowTestInst{beforeDelay: 60 * time.Millisecond}
			h3 := newHooks(zap.NewNop(), cfg, inst3, true)
			h3.SetBeforeRequestWrite(func(_ context.Context, _ *models.TestCase, _ *time.Time, _ string, _ time.Duration) (time.Time, bool, error) {
				hookCalled.Add(1)
				return time.Now(), false, nil
			})
			realTC := *tc
			realTC.Real = []string{"db:5432"}
			_, err = h3.SimulateRequest(context.Background(), &realTC, "test-set-3")
			require.NoError(t, err)
			if proven == "1" {
				require.Equal(t, int32(0), hookCalled.Load(), "mock.real case must not trigger clock reanchor hook under proven mode")
				require.Equal(t, 1, inst3.realCalls)
				require.Empty(t, inst3.afterLags, "mock.real case must not report send-window lag under proven mode")
				require.Equal(t, 1, inst3.afterPlain, "mock.real case must call plain AfterSimulate under proven mode")
			} else {
				require.Equal(t, int32(1), hookCalled.Load(), "mock.real case must still trigger clock reanchor hook when proven mode is unset")
				require.Equal(t, 0, inst3.realCalls, "mock.real case must not call BeforeSimulateReal when proven mode is unset")
				require.Len(t, inst3.afterLags, 1, "mock.real case must report send-window lag when proven mode is unset")
				require.GreaterOrEqual(t, inst3.afterLags[0], 50*time.Millisecond, "mock.real case lag must capture BeforeSimulate stall when proven mode is unset")
				require.Equal(t, 0, inst3.afterPlain, "mock.real case must report lag via AfterSimulateWithLag when proven mode is unset")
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

type composedAgentSvc struct{ agentsvc.Service }

type composedSendWindowAgentHooks struct {
	agentsvc.AgentHook
	hold   time.Duration
	refuse bool

	mu        sync.Mutex
	reanchors int
	lags      []time.Duration
	plain     int
}

func (h *composedSendWindowAgentHooks) BeforeSimulate(context.Context, time.Time, string, string) error {
	time.Sleep(h.hold)
	return nil
}

func (h *composedSendWindowAgentHooks) ReanchorSimulate(context.Context, time.Time, string, string) (bool, error) {
	h.mu.Lock()
	h.reanchors++
	h.mu.Unlock()
	return !h.refuse, nil
}

func (h *composedSendWindowAgentHooks) AfterSimulate(context.Context, string, string) error {
	h.mu.Lock()
	h.plain++
	h.mu.Unlock()
	return nil
}

func (h *composedSendWindowAgentHooks) AfterSimulateWithLag(_ context.Context, _, _ string, lag time.Duration) error {
	h.mu.Lock()
	h.lags = append(h.lags, lag)
	h.mu.Unlock()
	return nil
}

type composedWireInst struct {
	bpNoAgent
	cli *agentClient.AgentClient
}

func (i *composedWireInst) BeforeSimulate(ctx context.Context, at *time.Time, set, tc string) error {
	return i.cli.BeforeSimulate(ctx, at, set, tc)
}

func (i *composedWireInst) AfterSimulate(ctx context.Context, tc, set string) error {
	return i.cli.AfterSimulate(ctx, tc, set)
}

func (i *composedWireInst) AfterSimulateWithLag(ctx context.Context, tc, set string, lag time.Duration) error {
	return i.cli.AfterSimulateWithLag(ctx, tc, set, lag)
}

func (i *composedWireInst) BeforeSimulateReanchor(ctx context.Context, at *time.Time, set, tc string) (bool, error) {
	return i.cli.BeforeSimulateReanchor(ctx, at, set, tc)
}

func startComposedAgentServer(t *testing.T, hooks agentsvc.AgentHooks) *agentClient.AgentClient {
	t.Helper()
	prev := agentsvc.ActiveHooks
	agentsvc.RegisterHooks(hooks)
	t.Cleanup(func() { agentsvc.RegisterHooks(prev) })
	r := chi.NewRouter()
	routes.DefaultRoutes{}.New(r, &composedAgentSvc{}, zap.NewNop())
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return agentClient.New(zap.NewNop(), nil, &config.Config{
		Agent: config.Agent{SetupOptions: models.SetupOptions{AgentURI: srv.URL + "/agent"}},
	})
}

func TestHooksSimulateRequest_ComposedRefusalKeepsLagOrigin(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		mode := "proven=unset"
		if proven == "1" {
			mode = "proven=1"
		}
		t.Run(mode, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			var handlerAtMu sync.Mutex
			var handlerAt time.Time
			getHandlerAt := func() time.Time {
				handlerAtMu.Lock()
				defer handlerAtMu.Unlock()
				return handlerAt
			}
			app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				handlerAtMu.Lock()
				handlerAt = time.Now()
				handlerAtMu.Unlock()
				w.WriteHeader(http.StatusOK)
			}))
			defer app.Close()

			cfg := config.New()
			cfg.Test.BasePath = app.URL
			cfg.Test.APITimeout = 10

			tc := &models.TestCase{
				Name: "get-check-time-3",
				Kind: models.HTTP,
				HTTPReq: models.HTTPReq{
					Method:     models.Method("GET"),
					URL:        app.URL + "/check-time",
					ProtoMajor: 1,
					ProtoMinor: 1,
					Timestamp:  time.Date(2026, 12, 8, 16, 10, 21, 0, time.UTC),
				},
			}

			for _, refuse := range []bool{true, false} {
				ah := &composedSendWindowAgentHooks{hold: 300 * time.Millisecond, refuse: refuse}
				cli := startComposedAgentServer(t, ah)
				h := newHooks(zap.NewNop(), cfg, &composedWireInst{cli: cli}, true)
				var seenSince time.Duration
				var reanchorStart, reanchorDone time.Time
				h.SetBeforeRequestWrite(func(ctx context.Context, gotTC *models.TestCase, at *time.Time, set string, since time.Duration) (time.Time, bool, error) {
					seenSince = since
					if since <= 50*time.Millisecond {
						return time.Time{}, false, nil
					}
					reanchorStart = time.Now()
					applied, err := h.BeforeSimulateReanchor(ctx, at, set, gotTC.Name)
					reanchorDone = time.Now()
					if err != nil || !applied {
						return time.Time{}, false, nil
					}
					return reanchorStart, true, nil
				})
				_, err := h.SimulateRequest(context.Background(), tc, "test-set-3")
				require.NoError(t, err)

				ah.mu.Lock()
				require.Equal(t, 1, ah.reanchors, "refuse=%v", refuse)
				require.Len(t, ah.lags, 1, "refuse=%v", refuse)
				lag := ah.lags[0]
				ah.mu.Unlock()
				if refuse {
					require.GreaterOrEqual(t, lag, 280*time.Millisecond, "a refused re-anchor must not hide the 300ms stall")
				} else {
					reanchorRPC := reanchorDone.Sub(reanchorStart)
					require.GreaterOrEqual(t, lag, reanchorRPC, "an applied re-anchor must measure lag from the returned reanchor anchor")
					require.LessOrEqual(t, lag, getHandlerAt().Sub(reanchorStart), "an applied re-anchor must not exceed elapsed time from reanchor start to app handler")
					require.Less(t, lag-reanchorRPC, seenSince, "an applied re-anchor must reset the lag origin and drop the pre-reanchor stall")
				}
			}
		})
	}
}

func TestHooksSimulateRequest_GRPCSendLagAndBeforeRequestWrite(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		mode := "proven=unset"
		if proven == "1" {
			mode = "proven=1"
		}
		t.Run(mode, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			srv := grpc.NewServer(
				grpc.ForceServerCodec(bpRawCodec{}),
				grpc.UnknownServiceHandler(func(_ interface{}, stream grpc.ServerStream) error {
					var in []byte
					for stream.RecvMsg(&in) == nil {
					}
					out := []byte{0x0a, 0x02, 'o', 'k'}
					return stream.SendMsg(&out)
				}),
			)
			done := make(chan struct{})
			go func() {
				defer close(done)
				_ = srv.Serve(ln)
			}()
			t.Cleanup(func() { srv.Stop(); _ = ln.Close(); <-done })

			_, port, err := net.SplitHostPort(ln.Addr().String())
			require.NoError(t, err)
			pn, err := strconv.Atoi(port)
			require.NoError(t, err)

			cfg := config.New()
			cfg.Test.Host = "127.0.0.1"
			cfg.Test.GRPCPort = uint32(pn)
			cfg.Test.APITimeout = 10

			req := models.GrpcReq{
				Headers: models.GrpcHeaders{
					PseudoHeaders:   map[string]string{":authority": ln.Addr().String(), ":path": "/o.O/Get", ":method": "POST", ":scheme": "http"},
					OrdinaryHeaders: map[string]string{"content-type": "application/grpc"},
				},
				Timestamp: time.Date(2026, 12, 8, 16, 10, 21, 0, time.UTC),
			}
			req.SetMessages([]models.GrpcLengthPrefixedMessage{{}})
			tc := &models.TestCase{
				Version: models.GetVersion(),
				Kind:    models.GRPC_EXPORT,
				Name:    "grpc-1",
				AppPort: uint16(pn),
				GrpcReq: req,
			}

			inst := &sendWindowTestInst{beforeDelay: 150 * time.Millisecond}
			h := newHooks(zap.NewNop(), cfg, inst, true)
			var hookCalls int
			var seen time.Duration
			h.SetBeforeRequestWrite(func(_ context.Context, _ *models.TestCase, _ *time.Time, _ string, since time.Duration) (time.Time, bool, error) {
				hookCalls++
				seen = since
				return time.Time{}, false, nil
			})

			_, err = h.SimulateRequest(context.Background(), tc, "test-set-0")
			require.NoError(t, err)
			require.Equal(t, 1, hookCalls, "gRPC BeforeRequestWrite must run once")
			require.GreaterOrEqual(t, seen, 140*time.Millisecond)
			inst.mu.Lock()
			defer inst.mu.Unlock()
			require.Len(t, inst.afterLags, 1, "gRPC send lag must be reported")
			require.GreaterOrEqual(t, inst.afterLags[0], 140*time.Millisecond)
		})
	}
}

func TestHooksSimulateRequest_BeforeRequestWriteErrorAbortsWithoutSending(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		mode := "proven=unset"
		if proven == "1" {
			mode = "proven=1"
		}
		t.Run(mode, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			wantErr := errors.New("agent clock disarm failed")

			t.Run("http", func(t *testing.T) {
				var hits atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					hits.Add(1)
					w.WriteHeader(http.StatusOK)
				}))
				defer srv.Close()

				cfg := config.New()
				cfg.Test.BasePath = srv.URL
				cfg.Test.APITimeout = 5
				inst := &sendWindowTestInst{}
				h := newHooks(zap.NewNop(), cfg, inst, true)
				h.SetBeforeRequestWrite(func(_ context.Context, _ *models.TestCase, _ *time.Time, _ string, _ time.Duration) (time.Time, bool, error) {
					return time.Time{}, false, wantErr
				})
				tc := &models.TestCase{
					Name: "http-abort",
					Kind: models.HTTP,
					HTTPReq: models.HTTPReq{
						Method:     models.Method("GET"),
						URL:        srv.URL + "/aborted",
						ProtoMajor: 1,
						ProtoMinor: 1,
						Timestamp:  time.Date(2026, 12, 8, 16, 10, 21, 0, time.UTC),
					},
				}
				_, err := h.SimulateRequest(context.Background(), tc, "test-set-3")
				require.ErrorIs(t, err, wantErr)
				require.Equal(t, int32(0), hits.Load(), "aborted HTTP test must never reach app")
				inst.mu.Lock()
				defer inst.mu.Unlock()
				require.Empty(t, inst.afterLags, "aborted request must not report send lag")
				require.Equal(t, 1, inst.afterPlain, "aborted request must still close out AfterSimulate")
			})

			t.Run("grpc", func(t *testing.T) {
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				require.NoError(t, err)
				var hits atomic.Int32
				srv := grpc.NewServer(
					grpc.ForceServerCodec(bpRawCodec{}),
					grpc.UnknownServiceHandler(func(_ interface{}, stream grpc.ServerStream) error {
						hits.Add(1)
						var in []byte
						for stream.RecvMsg(&in) == nil {
						}
						out := []byte{0x0a, 0x02, 'o', 'k'}
						return stream.SendMsg(&out)
					}),
				)
				done := make(chan struct{})
				go func() {
					defer close(done)
					_ = srv.Serve(ln)
				}()
				t.Cleanup(func() { srv.Stop(); _ = ln.Close(); <-done })

				_, port, err := net.SplitHostPort(ln.Addr().String())
				require.NoError(t, err)
				pn, err := strconv.Atoi(port)
				require.NoError(t, err)

				cfg := config.New()
				cfg.Test.Host = "127.0.0.1"
				cfg.Test.GRPCPort = uint32(pn)
				cfg.Test.APITimeout = 5
				inst := &sendWindowTestInst{}
				h := newHooks(zap.NewNop(), cfg, inst, true)
				h.SetBeforeRequestWrite(func(_ context.Context, _ *models.TestCase, _ *time.Time, _ string, _ time.Duration) (time.Time, bool, error) {
					return time.Time{}, false, wantErr
				})
				req := models.GrpcReq{
					Headers: models.GrpcHeaders{
						PseudoHeaders:   map[string]string{":authority": ln.Addr().String(), ":path": "/o.O/Abort", ":method": "POST", ":scheme": "http"},
						OrdinaryHeaders: map[string]string{"content-type": "application/grpc"},
					},
					Timestamp: time.Date(2026, 12, 8, 16, 10, 21, 0, time.UTC),
				}
				req.SetMessages([]models.GrpcLengthPrefixedMessage{{}})
				tc := &models.TestCase{
					Version: models.GetVersion(),
					Kind:    models.GRPC_EXPORT,
					Name:    "grpc-abort",
					AppPort: uint16(pn),
					GrpcReq: req,
				}
				_, err = h.SimulateRequest(context.Background(), tc, "test-set-3")
				require.ErrorIs(t, err, wantErr)
				require.Equal(t, int32(0), hits.Load(), "aborted gRPC test must never reach app")
				inst.mu.Lock()
				defer inst.mu.Unlock()
				require.Empty(t, inst.afterLags, "aborted gRPC request must not report send lag")
				require.Equal(t, 1, inst.afterPlain, "aborted gRPC request must still close out AfterSimulate")
			})
		})
	}
}

type noRealSimTestInst struct {
	Instrumentation
}

func TestHooks_BeforeSimulateRealAgentErrorIsSendAborted(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	addr := testnet.RefusedAddr(t, "tcp")
	c := &http.Client{Timeout: 2 * time.Second}
	_, dialErr := c.Post("http://"+addr+"/agent/hooks/before-simulate", "application/json", strings.NewReader("{}"))
	require.Error(t, dialErr)

	cases := []struct {
		name string
		err  error
	}{
		{"agent_refused", fmt.Errorf("keploy's agent did not answer /hooks/before-simulate: %w", dialErr)},
		{"agent_reset", fmt.Errorf("keploy's agent did not answer /hooks/before-simulate: %w", syscall.ECONNRESET)},
	}

	for _, tcCase := range cases {
		t.Run(tcCase.name, func(t *testing.T) {
			var appHits atomic.Int32
			appSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				appHits.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			defer appSrv.Close()

			inst := &sendWindowTestInst{beforeRealErr: tcCase.err}
			cfg := config.New()
			cfg.Test.BasePath = appSrv.URL
			cfg.Test.APITimeout = 5
			h := newHooks(zap.NewNop(), cfg, inst, true)

			tc := &models.TestCase{
				Version: models.GetVersion(),
				Kind:    models.HTTP,
				Name:    "mock-real-agent-abort",
				Real:    []string{"upstream.example"},
				HTTPReq: models.HTTPReq{
					Method:     models.Method("GET"),
					URL:        appSrv.URL + "/check",
					ProtoMajor: 1,
					ProtoMinor: 1,
					Timestamp:  time.Date(2026, 12, 8, 16, 10, 21, 0, time.UTC),
				},
			}
			_, err := h.SimulateRequest(context.Background(), tc, "test-set-0")
			require.Error(t, err)
			require.ErrorIs(t, err, tcCase.err)
			require.True(t, pkg.IsSendAborted(err), "BeforeSimulateReal error must wrap in *pkg.SendAbortedError")
			require.True(t, pkg.IsAppNoAnswer(err), "BeforeSimulateReal abort must count as IsAppNoAnswer")
			require.False(t, pkg.IsAppConnectionError(err), "agent refusal on mock.real must not read as APP_CONNECTION_ERROR")
			require.False(t, pkg.IsTransportConnReset(err), "agent reset on mock.real must not trigger retryResetOnce")
			require.Equal(t, int32(0), appHits.Load(), "aborted mock.real request must never reach app")
			inst.mu.Lock()
			afterPlain := inst.afterPlain
			inst.mu.Unlock()
			require.Equal(t, 1, afterPlain, "AfterSimulate must still close out on BeforeSimulateReal error")

			res := failedWith(tc, err)
			require.Equal(t, []models.FailureCategory{models.InternalFailure}, res.FailureInfo.Category)
			require.Equal(t, []models.FailureCategory{models.InternalFailure}, res.Result.FailureInfo.Category)
		})
	}

	t.Run("no_real_simulator", func(t *testing.T) {
		var appHits atomic.Int32
		appSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			appHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer appSrv.Close()

		cfg := config.New()
		cfg.Test.BasePath = appSrv.URL
		cfg.Test.APITimeout = 5
		h := newHooks(zap.NewNop(), cfg, noRealSimTestInst{}, true)

		tc := &models.TestCase{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    "mock-real-unsupported-client",
			Real:    []string{"upstream.example"},
			HTTPReq: models.HTTPReq{
				Method:     models.Method("GET"),
				URL:        appSrv.URL + "/check",
				ProtoMajor: 1,
				ProtoMinor: 1,
				Timestamp:  time.Date(2026, 12, 8, 16, 10, 21, 0, time.UTC),
			},
		}
		_, err := h.SimulateRequest(context.Background(), tc, "test-set-0")
		require.Error(t, err)
		require.Contains(t, err.Error(), "cannot put it on the real clock")
		require.True(t, pkg.IsSendAborted(err), "missing realSimulator error must wrap in *pkg.SendAbortedError")
		require.True(t, pkg.IsAppNoAnswer(err), "missing realSimulator abort must count as IsAppNoAnswer")
		require.False(t, pkg.IsAppConnectionError(err))
		require.False(t, pkg.IsTransportConnReset(err))
		require.Equal(t, int32(0), appHits.Load(), "aborted mock.real request must never reach app")

		res := failedWith(tc, err)
		require.Equal(t, []models.FailureCategory{models.InternalFailure}, res.FailureInfo.Category)
		require.Equal(t, []models.FailureCategory{models.InternalFailure}, res.Result.FailureInfo.Category)
	})
}
