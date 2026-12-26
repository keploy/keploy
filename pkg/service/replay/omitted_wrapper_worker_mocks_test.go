package replay

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	httpInt "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// nonConcurrentWrapperInstr mirrors k8s-proxy's *instrumentation.Instrumentation:
// it implements replay.Instrumentation (forwarding StoreMocks and UpdateMockParams
// verbatim to the underlying agent) without implementing the optional
// concurrentServer (ServesConcurrent) interface.
type nonConcurrentWrapperInstr struct {
	Instrumentation
}

type wm11MockDB struct {
	*prMockDB
	unfiltered []*models.Mock
}

func (m *wm11MockDB) GetUnFilteredMocks(context.Context, string, time.Time, time.Time, map[string]bool, map[string]bool) ([]*models.Mock, error) {
	return m.unfiltered, nil
}

// reusableRuleExactInstr extends realExactHTTPInstr so worker-rule entries
// staged on ExactServing.Worker are wired through ServeExactWorkerReusableRules
// just as pkg/service/agent/exact_proven.go does in production.
type reusableRuleExactInstr struct {
	*realExactHTTPInstr
	workerNames []string
	placedByTC  map[string][]string
	lastTest    string
}

func (a *reusableRuleExactInstr) UpdateMockParams(ctx context.Context, p models.MockFilterParams) error {
	if ex := p.Exact; ex != nil {
		if ex.Stage && len(ex.Worker) > 0 {
			var bootWorker, ruleReusable []string
			placed := make(map[string][]string)
			for _, e := range ex.Worker {
				if e.Name == "" {
					continue
				}
				if e.Place != "" {
					placed[e.Place] = append(placed[e.Place], e.Name)
					continue
				}
				bootWorker = append(bootWorker, e.Name)
				if models.IsWorkerRuleEntry(e) {
					ruleReusable = append(ruleReusable, e.Name)
				}
			}
			a.workerNames = append([]string(nil), bootWorker...)
			a.placedByTC = placed
			if len(ruleReusable) > 0 {
				a.mm.ServeExactWorkerReusableRules(bootWorker, nil, ruleReusable)
			} else if len(bootWorker) > 0 {
				a.mm.ServeExactWorker(bootWorker)
			}
			// Copy ex without Worker so the embedded realExactHTTPInstr does not
			// overwrite ServeExactWorkerReusableRules with ServeExactWorker.
			cp := *ex
			cp.Worker = nil
			p.Exact = &cp
			if a.enableColdCache {
				a.mm.SetColdCacheOwners(ex.Owners, ex.Order, bootWorker, false)
			}
			a.mm.ServeExactPool(models.PoolKeyNone, append([]string(nil), ex.Pool...))
			a.mu.Lock()
			a.poolNames = append([]string(nil), ex.Pool...)
			a.mu.Unlock()
			return a.prInstr.UpdateMockParams(ctx, p)
		}
		if ex.Test != "" {
			a.lastTest = ex.Test
		} else if a.lastTest != "" {
			if unlocked := a.placedByTC[a.lastTest]; len(unlocked) > 0 {
				a.workerNames = append(a.workerNames, unlocked...)
				delete(a.placedByTC, a.lastTest)
				a.mm.ServeExactWorker(append([]string(nil), a.workerNames...))
			}
			a.lastTest = ""
		}
	}
	return a.realExactHTTPInstr.UpdateMockParams(ctx, p)
}

func (a *reusableRuleExactInstr) callPOSTUpstreamThroughStrictHTTP(ctx context.Context, host, path, reqBody string) (int, string, error) {
	clientConn, serverConn := net.Pipe()
	defer func() { _ = clientConn.Close() }()

	dst := &models.ConditionalDstCfg{Addr: host, Port: 18082}
	errCh := make(chan error, 1)
	go func() {
		defer func() { _ = serverConn.Close() }()
		errCh <- httpInt.New(zap.NewNop()).MockOutgoing(ctx, serverConn, dst, a.mm, models.OutgoingOptions{})
	}()

	_ = clientConn.SetDeadline(time.Now().Add(5 * time.Second))
	rawReq := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\nUser-Agent: Go-http-client/1.1\r\nConnection: close\r\n\r\n%s",
		path, host, len(reqBody), reqBody)
	if _, err := io.WriteString(clientConn, rawReq); err != nil {
		return 0, "", err
	}
	resp, err := http.ReadResponse(bufio.NewReader(clientConn), nil)
	if err != nil {
		<-errCh
		return 0, "", err
	}
	bodyBytes, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	_ = clientConn.Close()
	<-errCh
	if readErr != nil {
		return resp.StatusCode, "", readErr
	}
	return resp.StatusCode, string(bodyBytes), nil
}

func recordedPOSTHTTPMock(name, host, path, reqBody, respBody string, reqAt time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":      "HTTP_CLIENT",
				"operation": "POST",
				"name":      "Http",
				"destAddr":  host,
				"lifetime":  "perTest",
			},
			HTTPReq: &models.HTTPReq{
				Method:     models.Method("POST"),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        path,
				Header: map[string]string{
					"Host":           host,
					"Content-Type":   "application/json",
					"Content-Length": fmt.Sprintf("%d", len(reqBody)),
					"User-Agent":     "Go-http-client/1.1",
					"Connection":     "close",
				},
				Body: reqBody,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Header: map[string]string{
					"Content-Type":   "application/json",
					"Content-Length": fmt.Sprintf("%d", len(respBody)),
				},
				Body: respBody,
			},
			ReqTimestampMock: reqAt,
			ResTimestampMock: reqAt.Add(2 * time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:        models.LifetimePerTest,
			LifetimeDerived: true,
		},
	}
}

// TestRunTestSet_OmittedTestWithNonConcurrentWrapperServesWriteAndGuardsStrict
// reproduces the worker-mocks-e2e case 11 Retry failure:
//  1. Pass 1/2 curation saved a partial mappings.yaml listing only passing tests
//     (get-health-1 with mocks:[], get-me-1 with mock-me) and omitting failed
//     tests (get-reports-1, post-signin-1).
//  2. The user marked mock-6 (POST /worker/session) in mappings.yaml worker:
//     with worker-rule:r-session.
//  3. Retry replays all 4 tests through a wrapper Instrumentation (like
//     k8s-proxy's *instrumentation.Instrumentation) that does NOT implement
//     concurrentServer (ServesConcurrent).
//  4. Without owned-window fallback for omitted tests, get-reports-1 is rescued
//     only because its unmapped call is a read (ColdCacheReadPool), while
//     post-signin-1 fails because its unmapped write is refused by
//     ColdCacheReadPool and has neither Owned nor Concurrent entries.
func TestRunTestSet_OmittedTestWithNonConcurrentWrapperServesWriteAndGuardsStrict(t *testing.T) {
	const upstreamHost = "127.0.0.1:18082"

	runCase := func(t *testing.T, provenEnv string, signinWriteBody string, extraHealthMock bool) (*tmplHarness, *realExactHTTPInstr) {
		t.Helper()
		t.Setenv(provenswitch.Env, provenEnv)

		var inner *reusableRuleExactInstr
		app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
			mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
				a.record(r)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, `{"ok":true}`)
			})
			mux.HandleFunc("/me", func(w http.ResponseWriter, r *http.Request) {
				a.record(r)
				if code, _, err := inner.callPOSTUpstreamThroughStrictHTTP(r.Context(), upstreamHost, "/worker/session", `{"worker":"init"}`); err != nil || code != http.StatusOK {
					http.Error(w, "worker session failed", http.StatusUnauthorized)
					return
				}
				code, body, err := inner.callUpstreamThroughStrictHTTP(r.Context(), upstreamHost, "/upstream/me")
				if err != nil || code != http.StatusOK {
					http.Error(w, "me upstream failed", http.StatusInternalServerError)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, body)
			})
			mux.HandleFunc("/reports", func(w http.ResponseWriter, r *http.Request) {
				a.record(r)
				if code, _, err := inner.callPOSTUpstreamThroughStrictHTTP(r.Context(), upstreamHost, "/worker/session", `{"worker":"init"}`); err != nil || code != http.StatusOK {
					http.Error(w, "worker session failed", http.StatusUnauthorized)
					return
				}
				code, body, err := inner.callUpstreamThroughStrictHTTP(r.Context(), upstreamHost, "/upstream/reports")
				if err != nil || code != http.StatusOK {
					http.Error(w, "reports upstream failed", http.StatusInternalServerError)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, body)
			})
			mux.HandleFunc("/signin", func(w http.ResponseWriter, r *http.Request) {
				a.record(r)
				if code, _, err := inner.callPOSTUpstreamThroughStrictHTTP(r.Context(), upstreamHost, "/worker/session", `{"worker":"init"}`); err != nil || code != http.StatusOK {
					http.Error(w, "worker session failed", http.StatusUnauthorized)
					return
				}
				code, body, err := inner.callPOSTUpstreamThroughStrictHTTP(r.Context(), upstreamHost, "/upstream/signin-write", signinWriteBody)
				if err != nil || code != http.StatusOK {
					http.Error(w, "signin write failed", http.StatusInternalServerError)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, body)
			})
		})

		base := time.Date(2026, 12, 26, 22, 0, 0, 0, time.UTC)
		tcHealth := recordedHTTPTestCase("get-health-1", app.addr, "/health", `{"ok":true}`, base, base.Add(10*time.Millisecond))
		tcMe := recordedHTTPTestCase("get-me-1", app.addr, "/me", `{"id":1}`, base.Add(100*time.Millisecond), base.Add(120*time.Millisecond))
		tcReports := recordedHTTPTestCase("get-reports-1", app.addr, "/reports", `{"reports":[1]}`, base.Add(200*time.Millisecond), base.Add(220*time.Millisecond))
		tcSignin := recordedHTTPTestCase("post-signin-1", app.addr, "/signin", `{"id":1,"signed_in":true}`, base.Add(300*time.Millisecond), base.Add(320*time.Millisecond))
		cases := []*models.TestCase{tcHealth, tcMe, tcReports, tcSignin}

		mockSession := recordedPOSTHTTPMock("mock-6", upstreamHost, "/worker/session", `{"worker":"init"}`, `{"worker_session":"ok"}`, base.Add(105*time.Millisecond))
		mockMe := recordedHTTPMock("mock-me", upstreamHost, "/upstream/me", `{"id":1}`, base.Add(110*time.Millisecond))
		mockReports := recordedHTTPMock("mock-reports", upstreamHost, "/upstream/reports", `{"reports":[1]}`, base.Add(210*time.Millisecond))
		mockSigninWrite := recordedPOSTHTTPMock("mock-signin-write", upstreamHost, "/upstream/signin-write", `{"user":1}`, `{"id":1,"signed_in":true}`, base.Add(310*time.Millisecond))
		mocks := []*models.Mock{mockSession, mockMe, mockReports, mockSigninWrite}
		if extraHealthMock {
			mocks = append(mocks, recordedHTTPMock("mock-health-bg", upstreamHost, "/upstream/bg", `{"bg":true}`, base.Add(5*time.Millisecond)))
		}

		h := newTmplHarness(t, &tmplConf{}, cases, nil)
		h.r.mockDB = &prMockDB{filtered: mocks}
		h.r.mappingDB = &shMappingDB{
			prMappingDB: &prMappingDB{},
			mapping: &models.Mapping{
				TestSetID: "test-set-0",
				TestCases: []models.MappedTestCase{
					{ID: "get-health-1", Mocks: []models.MockEntry{}},
					{ID: "get-me-1", Mocks: []models.MockEntry{{Name: "mock-me", Kind: string(models.HTTP)}}},
				},
				Worker: []models.MockEntry{
					{Name: "mock-6", Kind: string(models.HTTP), Reason: models.WorkerRuleReason("r-session"), Owner: "get-me-1"},
				},
			},
		}

		baseInstr := newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
		baseInstr.enableColdCache = true
		baseInstr.cases = cases
		inner = &reusableRuleExactInstr{realExactHTTPInstr: baseInstr}
		// Wrap without exposing ServesConcurrent(), mirroring k8s-proxy.
		wrapper := &nonConcurrentWrapperInstr{Instrumentation: inner}
		if _, ok := any(wrapper).(concurrentServer); ok {
			t.Fatal("test setup bug: wrapper must not implement concurrentServer")
		}
		h.r.instrumentation = wrapper
		h.r.hookImpl = &seenHooks{TestHooks: newHooks(prLogger(), h.r.config, wrapper, false)}
		h.run(t)
		return h, baseInstr
	}

	for _, proven := range []string{"", "1"} {
		t.Run("retry_omitted_write_passes/proven="+proven, func(t *testing.T) {
			h, instr := runCase(t, proven, `{"user":1}`, true)
			assertStatus(t, h, "get-health-1", models.TestStatusPassed, "mapped empty test must pass")
			assertStatus(t, h, "get-me-1", models.TestStatusPassed, "mapped test must pass")
			assertStatus(t, h, "get-reports-1", models.TestStatusPassed, "omitted read test must pass")
			assertStatus(t, h, "post-signin-1", models.TestStatusPassed, "omitted write test must pass with its in-window write owned")

			// Never send ex.Concurrent through a wrapper that cannot report ServesConcurrent.
			for _, tc := range []string{"get-health-1", "get-me-1", "get-reports-1", "post-signin-1"} {
				if got := instr.sentConcByTC[tc]; len(got) != 0 {
					t.Fatalf("%s received ex.Concurrent=%v on non-concurrent wrapper, want empty", tc, got)
				}
			}
			// Explicit empty entry get-health-1 must NOT inherit unrelated in-window mocks.
			if got := instr.sentOwnedByTC["get-health-1"]; len(got) != 0 {
				t.Fatalf("explicit empty get-health-1 received Owned=%v, want empty", got)
			}
			if got := instr.sentOwnedByTC["post-signin-1"]; len(got) != 1 || got[0] != "mock-signin-write" {
				t.Fatalf("omitted post-signin-1 Owned=%v, want [mock-signin-write]", got)
			}
		})

		t.Run("retry_omitted_write_drifted_body_refused/proven="+proven, func(t *testing.T) {
			h, _ := runCase(t, proven, `{"user":999}`, false)
			assertStatus(t, h, "post-signin-1", models.TestStatusFailed, "omitted write with drifted body must stay refused under strict matching")
			assertStatus(t, h, "get-reports-1", models.TestStatusPassed, "other omitted test must stay green")
		})

		t.Run("omitted_zero_call_leaves_mock_in_pool/proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/mapped", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, `{"ok":true}`)
				})
				mux.HandleFunc("/zero", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, `{"zero":true}`)
				})
			})
			base := time.Date(2026, 12, 26, 22, 5, 0, 0, time.UTC)
			tcMapped := recordedHTTPTestCase("mapped-1", app.addr, "/mapped", `{"ok":true}`, base, base.Add(10*time.Millisecond))
			tcZero := recordedHTTPTestCase("omitted-zero", app.addr, "/zero", `{"zero":true}`, base.Add(50*time.Millisecond), base.Add(70*time.Millisecond))
			cases := []*models.TestCase{tcMapped, tcZero}
			mockBg := recordedHTTPMock("mock-bg-in-window", upstreamHost, "/upstream/bg-in-window", `{"bg":"pool"}`, base.Add(60*time.Millisecond))

			h := newTmplHarness(t, &tmplConf{}, cases, nil)
			h.r.mockDB = &prMockDB{filtered: []*models.Mock{mockBg}}
			h.r.mappingDB = &shMappingDB{
				prMappingDB: &prMappingDB{},
				mapping: &models.Mapping{
					TestSetID: "test-set-0",
					TestCases: []models.MappedTestCase{{ID: "mapped-1", Mocks: []models.MockEntry{}}},
				},
			}
			baseInstr := newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
			baseInstr.cases = cases
			inner := &reusableRuleExactInstr{realExactHTTPInstr: baseInstr}
			wrapper := &nonConcurrentWrapperInstr{Instrumentation: inner}
			h.r.instrumentation = wrapper
			h.r.hookImpl = &seenHooks{TestHooks: newHooks(prLogger(), h.r.config, wrapper, false)}
			h.run(t)

			assertStatus(t, h, "mapped-1", models.TestStatusPassed, "mapped test must pass")
			assertStatus(t, h, "omitted-zero", models.TestStatusPassed, "omitted zero-call test must stay green")
			// Wrapper twin of OmittedZeroCallTestPassesAndLeavesMockInPool:
			// after the set closes into the pool view, the unconsumed in-window
			// recording must still be in exactPlan.pool and answer a gap call.
			code, body, err := baseInstr.callUpstreamThroughStrictHTTP(context.Background(), upstreamHost, "/upstream/bg-in-window")
			if err != nil || code != http.StatusOK || !strings.Contains(body, `"bg":"pool"`) {
				t.Fatalf("post-test pool call for unconsumed mock-bg-in-window failed: code=%d body=%q err=%v", code, body, err)
			}
		})

		t.Run("omitted_consumed_write_not_served_first_in_gap/proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			var inner *reusableRuleExactInstr
			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/mapped", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, `{"ok":true}`)
				})
				mux.HandleFunc("/write", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					code, body, err := inner.callPOSTUpstreamThroughStrictHTTP(r.Context(), upstreamHost, "/upstream/audit", `{"event":"login"}`)
					if err != nil || code != http.StatusOK {
						http.Error(w, "write miss", http.StatusInternalServerError)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, body)
				})
			})
			base := time.Date(2026, 12, 26, 22, 5, 0, 0, time.UTC)
			tcMapped := recordedHTTPTestCase("mapped-1", app.addr, "/mapped", `{"ok":true}`, base, base.Add(10*time.Millisecond))
			tcWrite := recordedHTTPTestCase("omitted-write", app.addr, "/write", `{"seq":1}`, base.Add(50*time.Millisecond), base.Add(80*time.Millisecond))
			tcMapped2 := recordedHTTPTestCase("mapped-2", app.addr, "/mapped", `{"ok":true}`, base.Add(150*time.Millisecond), base.Add(160*time.Millisecond))
			cases := []*models.TestCase{tcMapped, tcWrite, tcMapped2}
			mockFirst := recordedPOSTHTTPMock("mock-audit-1", upstreamHost, "/upstream/audit", `{"event":"login"}`, `{"seq":1}`, base.Add(60*time.Millisecond))
			mockGap := recordedPOSTHTTPMock("mock-audit-2", upstreamHost, "/upstream/audit", `{"event":"login"}`, `{"seq":2}`, base.Add(120*time.Millisecond))

			h := newTmplHarness(t, &tmplConf{}, cases, nil)
			h.r.mockDB = &wm11MockDB{
				prMockDB:   &prMockDB{filtered: []*models.Mock{mockFirst}},
				unfiltered: []*models.Mock{mockGap},
			}
			h.r.mappingDB = &shMappingDB{
				prMappingDB: &prMappingDB{},
				mapping: &models.Mapping{
					TestSetID: "test-set-0",
					TestCases: []models.MappedTestCase{
						{ID: "mapped-1", Mocks: []models.MockEntry{}},
						{ID: "mapped-2", Mocks: []models.MockEntry{}},
					},
				},
			}
			baseInstr := newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
			baseInstr.cases = cases
			inner = &reusableRuleExactInstr{realExactHTTPInstr: baseInstr}
			wrapper := &nonConcurrentWrapperInstr{Instrumentation: inner}
			h.r.instrumentation = wrapper
			h.r.hookImpl = &seenHooks{TestHooks: newHooks(prLogger(), h.r.config, wrapper, false)}
			h.run(t)

			assertStatus(t, h, "mapped-1", models.TestStatusPassed, "mapped test 1 must pass")
			assertStatus(t, h, "omitted-write", models.TestStatusPassed, "omitted write test must consume mock-audit-1")
			assertStatus(t, h, "mapped-2", models.TestStatusPassed, "mapped test 2 must pass")
			// After omitted-write consumed mock-audit-1, a post-test gap call
			// must get the unclaimed mock-audit-2 rather than re-serving mock-audit-1 first.
			code, body, err := inner.callPOSTUpstreamThroughStrictHTTP(context.Background(), upstreamHost, "/upstream/audit", `{"event":"login"}`)
			if err != nil || code != http.StatusOK || !strings.Contains(body, `"seq":2`) {
				t.Fatalf("gap call 1 after omitted-write consumed mock-audit-1 got code=%d body=%q err=%v, want seq:2", code, body, err)
			}
			// Once mock-audit-2 is also spent, a second gap call must NOT fall
			// back to omitted-write's already-consumed mock-audit-1.
			if code2, body2, err2 := inner.callPOSTUpstreamThroughStrictHTTP(context.Background(), upstreamHost, "/upstream/audit", `{"event":"login"}`); err2 == nil && code2 == http.StatusOK && strings.Contains(body2, `"seq":1`) {
				t.Fatalf("gap call 2 unexpectedly re-served omitted-write's spent mock-audit-1: code=%d body=%q", code2, body2)
			}
		})

		t.Run("overlapping_omitted_two_writes_both_pass/proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			var inner *reusableRuleExactInstr
			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/mapped", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, `{"ok":true}`)
				})
				mux.HandleFunc("/write-a", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					code, body, err := inner.callPOSTUpstreamThroughStrictHTTP(r.Context(), upstreamHost, "/upstream/write-a", `{"op":"a"}`)
					if err != nil || code != http.StatusOK {
						http.Error(w, "write-a miss", http.StatusInternalServerError)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, body)
				})
				mux.HandleFunc("/write-b", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					code, body, err := inner.callPOSTUpstreamThroughStrictHTTP(r.Context(), upstreamHost, "/upstream/write-b", `{"op":"b"}`)
					if err != nil || code != http.StatusOK {
						http.Error(w, "write-b miss", http.StatusInternalServerError)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, body)
				})
			})
			base := time.Date(2026, 12, 26, 22, 5, 0, 0, time.UTC)
			tcMapped := recordedHTTPTestCase("mapped-1", app.addr, "/mapped", `{"ok":true}`, base, base.Add(10*time.Millisecond))
			tcA := recordedHTTPTestCase("omitted-a", app.addr, "/write-a", `{"res":"a"}`, base.Add(100*time.Millisecond), base.Add(130*time.Millisecond))
			tcB := recordedHTTPTestCase("omitted-b", app.addr, "/write-b", `{"res":"b"}`, base.Add(105*time.Millisecond), base.Add(135*time.Millisecond))
			cases := []*models.TestCase{tcMapped, tcA, tcB}
			mockA := recordedPOSTHTTPMock("mock-write-a", upstreamHost, "/upstream/write-a", `{"op":"a"}`, `{"res":"a"}`, base.Add(110*time.Millisecond))
			mockB := recordedPOSTHTTPMock("mock-write-b", upstreamHost, "/upstream/write-b", `{"op":"b"}`, `{"res":"b"}`, base.Add(115*time.Millisecond))

			h := newTmplHarness(t, &tmplConf{}, cases, nil)
			h.r.mockDB = &prMockDB{filtered: []*models.Mock{mockA, mockB}}
			h.r.mappingDB = &shMappingDB{
				prMappingDB: &prMappingDB{},
				mapping: &models.Mapping{
					TestSetID: "test-set-0",
					TestCases: []models.MappedTestCase{{ID: "mapped-1", Mocks: []models.MockEntry{}}},
				},
			}
			baseInstr := newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
			baseInstr.cases = cases
			inner = &reusableRuleExactInstr{realExactHTTPInstr: baseInstr}
			wrapper := &nonConcurrentWrapperInstr{Instrumentation: inner}
			h.r.instrumentation = wrapper
			h.r.hookImpl = &seenHooks{TestHooks: newHooks(prLogger(), h.r.config, wrapper, false)}
			h.run(t)

			assertStatus(t, h, "mapped-1", models.TestStatusPassed, "mapped test must pass")
			assertStatus(t, h, "omitted-a", models.TestStatusPassed, "overlapping omitted-a must get mock-write-a")
			assertStatus(t, h, "omitted-b", models.TestStatusPassed, "overlapping omitted-b must get mock-write-b")
			if got := baseInstr.sentOwnedByTC["omitted-a"]; len(got) != 1 || got[0] != "mock-write-a" {
				t.Fatalf("omitted-a Owned=%v, want [mock-write-a]", got)
			}
			if got := baseInstr.sentOwnedByTC["omitted-b"]; len(got) != 1 || got[0] != "mock-write-b" {
				t.Fatalf("omitted-b Owned=%v, want [mock-write-b]", got)
			}
		})

		t.Run("overlapping_omitted_only_b_selected_gets_own_write/proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			var inner *reusableRuleExactInstr
			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/mapped", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, `{"ok":true}`)
				})
				mux.HandleFunc("/write-b", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					code, body, err := inner.callPOSTUpstreamThroughStrictHTTP(r.Context(), upstreamHost, "/upstream/write-b", `{"op":"b"}`)
					if err != nil || code != http.StatusOK {
						http.Error(w, "write-b miss", http.StatusInternalServerError)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, body)
				})
			})
			base := time.Date(2026, 12, 26, 22, 5, 0, 0, time.UTC)
			tcMapped := recordedHTTPTestCase("mapped-1", app.addr, "/mapped", `{"ok":true}`, base, base.Add(10*time.Millisecond))
			tcA := recordedHTTPTestCase("omitted-a", app.addr, "/write-a", `{"res":"a"}`, base.Add(100*time.Millisecond), base.Add(130*time.Millisecond))
			tcB := recordedHTTPTestCase("omitted-b", app.addr, "/write-b", `{"res":"b"}`, base.Add(105*time.Millisecond), base.Add(135*time.Millisecond))
			cases := []*models.TestCase{tcMapped, tcA, tcB}
			mockB := recordedPOSTHTTPMock("mock-write-b", upstreamHost, "/upstream/write-b", `{"op":"b"}`, `{"res":"b"}`, base.Add(115*time.Millisecond))

			h := newTmplHarness(t, &tmplConf{}, cases, nil)
			h.r.config.Test.SelectedTests = map[string][]string{"test-set-0": {"omitted-b"}}
			h.r.mockDB = &prMockDB{filtered: []*models.Mock{mockB}}
			h.r.mappingDB = &shMappingDB{
				prMappingDB: &prMappingDB{},
				mapping: &models.Mapping{
					TestSetID: "test-set-0",
					TestCases: []models.MappedTestCase{{ID: "mapped-1", Mocks: []models.MockEntry{}}},
				},
			}
			baseInstr := newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
			baseInstr.cases = cases
			inner = &reusableRuleExactInstr{realExactHTTPInstr: baseInstr}
			wrapper := &nonConcurrentWrapperInstr{Instrumentation: inner}
			h.r.instrumentation = wrapper
			h.r.hookImpl = &seenHooks{TestHooks: newHooks(prLogger(), h.r.config, wrapper, false)}
			h.run(t)

			assertStatus(t, h, "omitted-b", models.TestStatusPassed, "selected omitted-b must not lose mock-write-b to unselected omitted-a")
			if got := baseInstr.sentOwnedByTC["omitted-b"]; len(got) != 1 || got[0] != "mock-write-b" {
				t.Fatalf("selected omitted-b Owned=%v, want [mock-write-b]", got)
			}
		})

		t.Run("omitted_overlapping_single_recording_exclusive/proven="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			var inner *reusableRuleExactInstr
			app := newTmplApp(t, func(a *tmplApp, mux *http.ServeMux) {
				mux.HandleFunc("/mapped", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, `{"ok":true}`)
				})
				mux.HandleFunc("/overlap", func(w http.ResponseWriter, r *http.Request) {
					a.record(r)
					code, body, err := inner.callPOSTUpstreamThroughStrictHTTP(r.Context(), upstreamHost, "/upstream/once-write", `{"k":1}`)
					if err != nil || code != http.StatusOK {
						http.Error(w, "write miss", http.StatusInternalServerError)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, body)
				})
			})
			base := time.Date(2026, 12, 26, 22, 5, 0, 0, time.UTC)
			tcMapped := recordedHTTPTestCase("mapped-1", app.addr, "/mapped", `{"ok":true}`, base, base.Add(10*time.Millisecond))
			tcA := recordedHTTPTestCase("omitted-a", app.addr, "/overlap", `{"once":1}`, base.Add(100*time.Millisecond), base.Add(130*time.Millisecond))
			tcB := recordedHTTPTestCase("omitted-b", app.addr, "/overlap", `{"once":1}`, base.Add(105*time.Millisecond), base.Add(135*time.Millisecond))
			cases := []*models.TestCase{tcMapped, tcA, tcB}
			mockOnce := recordedPOSTHTTPMock("mock-once-write", upstreamHost, "/upstream/once-write", `{"k":1}`, `{"once":1}`, base.Add(110*time.Millisecond))

			h := newTmplHarness(t, &tmplConf{}, cases, nil)
			h.r.mockDB = &prMockDB{filtered: []*models.Mock{mockOnce}}
			h.r.mappingDB = &shMappingDB{
				prMappingDB: &prMappingDB{},
				mapping: &models.Mapping{
					TestSetID: "test-set-0",
					TestCases: []models.MappedTestCase{{ID: "mapped-1", Mocks: []models.MockEntry{}}},
				},
			}
			baseInstr := newRealExactHTTPInstr(h.r.instrumentation.(*prInstr), true)
			baseInstr.cases = cases
			inner = &reusableRuleExactInstr{realExactHTTPInstr: baseInstr}
			wrapper := &nonConcurrentWrapperInstr{Instrumentation: inner}
			h.r.instrumentation = wrapper
			h.r.hookImpl = &seenHooks{TestHooks: newHooks(prLogger(), h.r.config, wrapper, false)}
			h.run(t)

			assertStatus(t, h, "mapped-1", models.TestStatusPassed, "mapped test must pass")
			assertStatus(t, h, "omitted-a", models.TestStatusPassed, "first overlapping omitted test owns mock-once-write")
			assertStatus(t, h, "omitted-b", models.TestStatusFailed, "second overlapping omitted test must not double-own mock-once-write")
			if got := baseInstr.sentOwnedByTC["omitted-a"]; len(got) != 1 || got[0] != "mock-once-write" {
				t.Fatalf("omitted-a Owned=%v, want [mock-once-write]", got)
			}
			if got := baseInstr.sentOwnedByTC["omitted-b"]; len(got) != 0 {
				t.Fatalf("omitted-b Owned=%v, want empty (exclusive assignment)", got)
			}
		})
	}
}
