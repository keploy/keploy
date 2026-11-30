package replay

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/config"
	coreAgent "go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/routes"
	"go.keploy.io/server/v3/pkg/models"
	httpclient "go.keploy.io/server/v3/pkg/platform/http"
	agentsvc "go.keploy.io/server/v3/pkg/service/agent"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// refusalRecordingHooks wraps prHooks and captures the SetRefusal value seen
// by AfterTestSetRun for each test set.
type refusalRecordingHooks struct {
	prHooks
	mu       sync.Mutex
	refusals map[string]*models.MockPayloadRefusal
	seen     []string
}

func (h *refusalRecordingHooks) AfterTestSetRun(ctx context.Context, testSetID string, status bool) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.refusals == nil {
		h.refusals = map[string]*models.MockPayloadRefusal{}
	}
	h.seen = append(h.seen, testSetID)
	if r, ok := SetRefusal(ctx); ok {
		h.refusals[testSetID] = r
	}
	return h.prHooks.AfterTestSetRun(ctx, testSetID, status)
}

// realAgentInstr routes StoreMocks, GetMockStats, and SetStoreMocksPrelude to a
// real httpclient.AgentClient talking to an httptest agent server.
type realAgentInstr struct {
	*prInstr
	client          *httpclient.AgentClient
	overrideStatsFn func() (models.MockStats, bool)
	mockOutCalls    atomic.Int32
}

func (i *realAgentInstr) StoreMocks(ctx context.Context, f, u []*models.Mock) error {
	if err := i.prInstr.StoreMocks(ctx, f, u); err != nil {
		return err
	}
	return i.client.StoreMocks(ctx, f, u)
}

func (i *realAgentInstr) GetMockStats(ctx context.Context) (models.MockStats, error) {
	if i.overrideStatsFn != nil {
		if st, ok := i.overrideStatsFn(); ok {
			return st, nil
		}
	}
	return i.client.GetMockStats(ctx)
}

func (i *realAgentInstr) SetStoreMocksPrelude(p models.StoreMocksPrelude) {
	i.client.SetStoreMocksPrelude(p)
}

func (i *realAgentInstr) MockOutgoing(ctx context.Context, opts models.OutgoingOptions) error {
	i.mockOutCalls.Add(1)
	return i.prInstr.MockOutgoing(ctx, opts)
}

type stripHealthHeaderRW struct {
	http.ResponseWriter
	strip string
}

func (w *stripHealthHeaderRW) WriteHeader(code int) {
	w.Header().Del(w.strip)
	w.ResponseWriter.WriteHeader(code)
}

func (w *stripHealthHeaderRW) Write(b []byte) (int, error) {
	w.Header().Del(w.strip)
	return w.ResponseWriter.Write(b)
}

func wireRealAgent(t *testing.T, h *prRun, batched bool) (*realAgentInstr, *agentsvc.Agent) {
	t.Helper()
	ag := agentsvc.New(zap.NewNop(), nil, nil, nil, nil, config.New())
	r := chi.NewRouter()
	if !batched {
		r.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path == "/agent/health" {
					rw := &stripHealthHeaderRW{ResponseWriter: w, strip: models.StoreMocksProtocolHeader}
					next.ServeHTTP(rw, req)
					return
				}
				next.ServeHTTP(w, req)
			})
		})
	}
	routes.DefaultRoutes{}.New(r, ag, zap.NewNop())
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)

	h.replayer.config.Agent.AgentURI = srv.URL + "/agent"
	client := httpclient.New(zap.NewNop(), nil, h.replayer.config)
	instr := &realAgentInstr{prInstr: h.instr, client: client}
	h.replayer.instrumentation = instr
	return instr, ag
}

// TestWithSetRefusal_ContextRoundTrip verifies WithSetRefusal / SetRefusal
// semantics independently of the set loop.
func TestWithSetRefusal_ContextRoundTrip(t *testing.T) {
	if got, ok := SetRefusal(context.Background()); ok || got != nil {
		t.Fatalf("bare context: SetRefusal = (%v, %v), want (nil, false)", got, ok)
	}
	if got, ok := SetRefusal(WithSetRefusal(context.Background(), nil)); ok || got != nil {
		t.Fatalf("nil refusal: SetRefusal = (%v, %v), want (nil, false)", got, ok)
	}
	want := &models.MockPayloadRefusal{
		Mock: "mock-7",
		Code: "redaction_key_absent",
		Err:  errors.New("key absent"),
	}
	require.Equal(t, `keploy's agent refused mock "mock-7" (redaction_key_absent): key absent`, want.Error())
	noCode := &models.MockPayloadRefusal{Mock: "mock-7", Err: errors.New("sealed")}
	require.Equal(t, `the mock payload hook failed on mock "mock-7": sealed`, noCode.Error())
	got, ok := SetRefusal(WithSetRefusal(context.Background(), want))
	require.True(t, ok)
	require.Same(t, want, got)
}

// TestReplayer_SetStoreMocksPrelude_ForwardingAndUnsupported verifies
// Replayer.SetStoreMocksPrelude forwards to instrumentation implementing
// models.StoreMocksPreludeSetter and returns ErrStoreMocksPreludeUnsupported
// otherwise.
func TestReplayer_SetStoreMocksPrelude_ForwardingAndUnsupported(t *testing.T) {
	h := newPartialRunHarness(t, 1, 0)
	// prInstr does not implement StoreMocksPreludeSetter.
	err := h.replayer.SetStoreMocksPrelude(func(context.Context, models.AgentCaller, []*models.Mock, []*models.Mock) error {
		return nil
	})
	require.ErrorIs(t, err, models.ErrStoreMocksPreludeUnsupported)

	// Nil instrumentation also returns ErrStoreMocksPreludeUnsupported safely.
	nilReplayer := &Replayer{}
	require.ErrorIs(t, nilReplayer.SetStoreMocksPrelude(nil), models.ErrStoreMocksPreludeUnsupported)

	// Instrumentation implementing StoreMocksPreludeSetter receives the prelude.
	wireRealAgent(t, h, true)
	var called atomic.Int32
	require.NoError(t, h.replayer.SetStoreMocksPrelude(func(context.Context, models.AgentCaller, []*models.Mock, []*models.Mock) error {
		called.Add(1)
		return nil
	}))
	require.NoError(t, h.replayer.instrumentation.StoreMocks(context.Background(), nil, nil))
	require.Equal(t, int32(1), called.Load())
}

// TestAdmission422FailsOneSetAndReachesAfterTestSetRun verifies the OSS side of
// T25 on both stream and batched protocols: a 422 admission refusal fails only
// that set, the run continues to the next set, and SetRefusal reaches
// AfterTestSetRun with Mock, Code, and Err intact (and never leaks to other sets).
func TestAdmission422FailsOneSetAndReachesAfterTestSetRun(t *testing.T) {
	t.Cleanup(func() { coreAgent.RegisterMockAdmission(nil) })

	for _, batched := range []bool{false, true} {
		proto := "stream"
		if batched {
			proto = "batched"
		}
		t.Run(proto, func(t *testing.T) {
			h := newPartialRunHarness(t, 3, 0)
			mocksPerSet(t, h, false)
			wireRealAgent(t, h, batched)

			coreAgent.RegisterMockAdmission(func(m *models.Mock) error {
				if m.Spec.HTTPReq != nil && m.Spec.HTTPReq.URL == setMockURL("test-set-1") {
					return &coreAgent.MockAdmissionError{
						Mock: m.Name,
						Code: "redaction_key_absent",
						Err:  errors.New("agent has no key for test-set-1"),
					}
				}
				return nil
			})

			hooks := &refusalRecordingHooks{}
			h.replayer.hookImpl = hooks
			reports := &reportsBySet{prReportDB: h.report, bySet: map[string]*models.TestReport{}}
			h.replayer.reportDB = reports

			ran, _, code, logs := startSetsLogged(t, h, threeSets, nil)
			require.Equal(t, strings.Join(threeSets, ","), strings.Join(ran, ","),
				"a 422 admission refusal must fail its set alone and let the run continue")
			require.Equal(t, 1, code)
			refusedLogs := logs.FilterMessageSnippet("refused this test set").All()
			require.Len(t, refusedLogs, 1)
			require.Contains(t, refusedLogs[0].ContextMap()["next_step"], "upgrade keploy")

			require.Equal(t, string(models.TestSetStatusPassed), reports.of("test-set-0").Status)
			require.Equal(t, string(models.TestSetStatusFailed), reports.of("test-set-1").Status)
			require.Equal(t, string(models.TestSetStatusPassed), reports.of("test-set-2").Status)

			hooks.mu.Lock()
			defer hooks.mu.Unlock()
			require.Equal(t, threeSets, hooks.seen)
			require.Nil(t, hooks.refusals["test-set-0"], "passing set 0 must not carry a refusal")
			ref := hooks.refusals["test-set-1"]
			require.NotNil(t, ref, "AfterTestSetRun must receive SetRefusal for the refused set")
			require.Equal(t, "mock-0", ref.Mock)
			require.Equal(t, "redaction_key_absent", ref.Code)
			require.EqualError(t, ref.Err, "agent has no key for test-set-1")
			require.Nil(t, hooks.refusals["test-set-2"], "refusal must not leak to the following set")
		})
	}
}

// TestComposeRepairSite_PreludeRunsAndRefusalFailsOneSetOnly verifies that:
//  1. When compose brings up a replacement agent (GetMockStats reports 0 loaded),
//     ensureAgentHoldsStoredMocks runs StoreMocks and therefore invokes the
//     StoreMocksPrelude on the replacement agent.
//  2. If the replacement agent refuses a mock (422 or prelude MockPayloadRefusal),
//     the compose repair site checks mockRefusal, fails ONLY that test set,
//     delivers SetRefusal to AfterTestSetRun, and lets the run continue to the
//     remaining sets.
func TestComposeRepairSite_PreludeRunsAndRefusalFailsOneSetOnly(t *testing.T) {
	t.Cleanup(func() { coreAgent.RegisterMockAdmission(nil) })

	for _, cause := range []string{"admission_422", "prelude_refusal"} {
		t.Run(cause, func(t *testing.T) {
			coreAgent.RegisterMockAdmission(nil)

			h := newPartialRunHarness(t, 3, 0)
			mocksPerSet(t, h, false)
			h.replayer.config.Command = "docker compose up"
			h.replayer.config.CommandType = string(utils.DockerCompose)

			instr, _ := wireRealAgent(t, h, true)

			// For test-set-1 ONLY, report loaded=0 on the first GetMockStats call
			// so ensureAgentHoldsStoredMocks triggers the compose repair path.
			var set1StatsZeroed atomic.Bool
			var inSet1Repair atomic.Bool
			var preludeCalls atomic.Int32

			instr.overrideStatsFn = func() (models.MockStats, bool) {
				// Each test set calls StoreMocks once before GetMockStats. When we
				// are on test-set-1 (2nd set -> 2nd StoreMocks) and haven't forced
				// the repair yet, pretend the agent was replaced and holds 0 mocks.
				if preludeCalls.Load() == 2 && set1StatsZeroed.CompareAndSwap(false, true) {
					inSet1Repair.Store(true)
					return models.MockStats{Loaded: 0}, true
				}
				return models.MockStats{}, false
			}

			if cause == "admission_422" {
				coreAgent.RegisterMockAdmission(func(m *models.Mock) error {
					if inSet1Repair.Load() && m.Spec.HTTPReq != nil && m.Spec.HTTPReq.URL == setMockURL("test-set-1") {
						return &coreAgent.MockAdmissionError{
							Mock: m.Name,
							Code: "redaction_key_absent",
							Err:  errors.New("replacement agent missing key"),
						}
					}
					return nil
				})
			}

			require.NoError(t, h.replayer.SetStoreMocksPrelude(func(_ context.Context, _ models.AgentCaller, _, unfiltered []*models.Mock) error {
				preludeCalls.Add(1)
				if cause == "prelude_refusal" && inSet1Repair.CompareAndSwap(true, false) {
					return &models.MockPayloadRefusal{
						Mock: unfiltered[0].Name,
						Code: "redaction_key_unavailable",
						Err:  errors.New("prelude failed on replacement agent"),
					}
				}
				return nil
			}))

			hooks := &refusalRecordingHooks{}
			h.replayer.hookImpl = hooks
			reports := &reportsBySet{prReportDB: h.report, bySet: map[string]*models.TestReport{}}
			h.replayer.reportDB = reports

			ran, _, code, _ := startSetsLogged(t, h, threeSets, nil)
			require.Equal(t, strings.Join(threeSets, ","), strings.Join(ran, ","),
				"a refusal on the compose repair path must fail only that set and let the run continue")
			require.Equal(t, 1, code)
			// 3 setup calls + 1 repair call on test-set-1 = 4 prelude invocations.
			require.Equal(t, int32(4), preludeCalls.Load(), "prelude must run on setup for all 3 sets plus the compose repair of test-set-1")

			require.Equal(t, string(models.TestSetStatusPassed), reports.of("test-set-0").Status)
			require.Equal(t, string(models.TestSetStatusFailed), reports.of("test-set-1").Status)
			require.Equal(t, string(models.TestSetStatusPassed), reports.of("test-set-2").Status)

			hooks.mu.Lock()
			defer hooks.mu.Unlock()
			require.Nil(t, hooks.refusals["test-set-0"])
			ref := hooks.refusals["test-set-1"]
			require.NotNil(t, ref, "AfterTestSetRun must receive SetRefusal for a repair-refused set")
			require.Equal(t, "mock-0", ref.Mock)
			if cause == "admission_422" {
				require.Equal(t, "redaction_key_absent", ref.Code)
			} else {
				require.Equal(t, "redaction_key_unavailable", ref.Code)
			}
			require.Nil(t, hooks.refusals["test-set-2"])
		})
	}
}
