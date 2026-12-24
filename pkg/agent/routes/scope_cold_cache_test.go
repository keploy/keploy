package routes

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	coreAgent "go.keploy.io/server/v3/pkg/agent"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/starts"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/pkg/service/agent"
	"go.uber.org/zap"
)

type coldRouteProxy struct {
	coreAgent.Proxy
	mm *proxyPkg.MockManager
}

func (*coldRouteProxy) InFlightChanged() <-chan struct{}               { return make(chan struct{}) }
func (*coldRouteProxy) InFlightPendingProgress(bool) map[uint64]uint64 { return nil }
func (*coldRouteProxy) InFlightState(bool) (int, []string)             { return 0, nil }
func (*coldRouteProxy) Accepted() (uint64, error)                      { return 0, nil }
func (*coldRouteProxy) WaitAccepted(context.Context, uint64) error     { return nil }
func (*coldRouteProxy) ListenDrops() (models.ListenDrops, error)       { return models.ListenDrops{}, nil }
func (*coldRouteProxy) WaitPairedBytes(context.Context, uint64) error  { return nil }
func (*coldRouteProxy) PairedBytesProgress() uint64                    { return 0 }
func (*coldRouteProxy) SetMappedUniverse([]string)                     {}
func (*coldRouteProxy) RefuseWorker(uint32, string)                    {}
func (*coldRouteProxy) GetMockErrors(context.Context) ([]models.UnmatchedCall, error) {
	return nil, nil
}

func (p *coldRouteProxy) SetMocksWithWindow(_ context.Context, f, u []*models.Mock, start, end time.Time) error {
	p.mm.SetMocksWithWindow(f, u, start, end)
	return nil
}

func (p *coldRouteProxy) SetScopeMocks(_ context.Context, f, u []*models.Mock, open bool) error {
	p.mm.SetScopeMocks(f, u, open)
	return nil
}

func (p *coldRouteProxy) SetScopeMocksWithReplaced(_ context.Context, f, u []*models.Mock, open bool, replaced map[string]struct{}) error {
	p.mm.SetScopeMocksWithReplaced(f, u, open, replaced)
	return nil
}

func (p *coldRouteProxy) SetScopeOpenTest(test string) {
	p.mm.SetScopeOpenTest(test)
}

func (p *coldRouteProxy) SetExactMatching(on bool) bool {
	return p.mm.SetExactMatching(on)
}

func (p *coldRouteProxy) SetColdCacheSource(src coreAgent.ColdCacheSource) error {
	p.mm.SetColdCacheSource(src)
	return nil
}

func (p *coldRouteProxy) SetColdCacheOwners(owners map[string]string, order []string, workers []string, firstRecordedFirst bool) error {
	p.mm.SetColdCacheOwners(owners, order, workers, firstRecordedFirst)
	return nil
}

func (p *coldRouteProxy) SetColdCacheProcessOwners(owners map[string]string) error {
	p.mm.SetColdCacheProcessOwners(owners)
	return nil
}

func (p *coldRouteProxy) SetPoolNames(names []string, owners map[string]string, tests map[string][]string) error {
	p.mm.SetPoolOwners(owners)
	p.mm.SetPoolTests(tests)
	p.mm.SetPoolNames(names)
	return nil
}

func (p *coldRouteProxy) ColdCacheStats() ([]string, []models.ColdCacheNotice, error) {
	served, notices := p.mm.ColdCacheStats()
	return served, notices, nil
}

func (p *coldRouteProxy) SeedRecordedWindows(ws []models.TestWindow) {
	p.mm.SeedRecordedWindows(ws)
}

func (p *coldRouteProxy) SetRecordedOfKind(src func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error) error {
	p.mm.SetRecordedOfKind(src)
	return nil
}

func (p *coldRouteProxy) SetRecordedAll(src func(visit func(name string, load func() (*models.Mock, error)) bool) error) error {
	p.mm.SetRecordedAll(src)
	return nil
}

func (p *coldRouteProxy) SetRecordingSource(src func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error) error {
	p.mm.SetRecordingSource(src)
	return nil
}

func (p *coldRouteProxy) FirstTestWindowStart() time.Time { return p.mm.FirstTestWindowStart() }
func (p *coldRouteProxy) GetPersistentConsumed() map[string]models.MockState {
	return p.mm.GetPersistentConsumed()
}
func (p *coldRouteProxy) SeedRunPlaceWindows(ws []models.TestWindow) { p.mm.SeedRunPlaceWindows(ws) }
func (p *coldRouteProxy) ReachRunTest(test string, open bool)        { p.mm.ReachRunTest(test, open) }
func (p *coldRouteProxy) EndRunSet()                                 { p.mm.EndRunSet() }

var (
	_ coreAgent.ScopeStager                  = (*coldRouteProxy)(nil)
	_ coreAgent.ScopeReplacedStager          = (*coldRouteProxy)(nil)
	_ coreAgent.ScopeOpenTestSetter          = (*coldRouteProxy)(nil)
	_ coreAgent.ExactMatchingSetter          = (*coldRouteProxy)(nil)
	_ coreAgent.ColdCacheSourceSetter        = (*coldRouteProxy)(nil)
	_ coreAgent.ColdCacheOwnersSetter        = (*coldRouteProxy)(nil)
	_ coreAgent.ColdCacheProcessOwnersSetter = (*coldRouteProxy)(nil)
	_ coreAgent.ColdCacheStatsReader         = (*coldRouteProxy)(nil)
	_ coreAgent.PoolNamesSetter              = (*coldRouteProxy)(nil)
)

func routeColdHTTPMock(name, path string, at time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
			HTTPReq: &models.HTTPReq{
				Method: models.Method("GET"),
				URL:    "http://api" + path,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				Body:       name,
			},
		},
	}
}

func postScopeJSON(t *testing.T, h http.HandlerFunc, path string, payload any) {
	t.Helper()
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal %s: %v", path, err)
	}
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(b))))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST %s status %d: %s", path, rec.Code, rec.Body.String())
	}
}

func collectColdCandidateNames(set integrations.ColdCacheSet) []string {
	var out []string
	set.ForEachOrdered(func(c integrations.ColdCacheCandidate) bool {
		out = append(out, c.Name)
		return true
	})
	return out
}

// TestHandleScopeTableSetsWiresColdCacheLiveViews exercises the real HTTP
// HandleScopeTable -> HandleScopeBegin -> Proxy.WorkerViewForTest (scopedMockDb
// live view) -> integrations.ColdCacheReadPool path with ZERO manual calls to
// SetColdCacheOwners or SetColdCacheProcessOwners.
func TestHandleScopeTableSetsWiresColdCacheLiveViews(t *testing.T) {
	t.Cleanup(models.RegisterRequestKeys(models.HTTP, func(m *models.Mock) []string {
		if m == nil || m.Spec.HTTPReq == nil {
			return nil
		}
		return []string{string(m.Spec.HTTPReq.Method) + " " + m.Spec.HTTPReq.URL}
	}))
	t.Setenv(provenswitch.Env, "")

	ctx := context.Background()
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	key := "GET http://api/cfg"

	newStack := func(t *testing.T, mocks []*models.Mock) (*Agent, *agent.Agent, *proxyPkg.Proxy, *proxyPkg.MockManager) {
		t.Helper()
		starts.Default.Reset()
		t.Cleanup(starts.Default.Reset)

		mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		liveProxy := proxyPkg.New(zap.NewNop(), nil, &config.Config{})
		rp := &coldRouteProxy{mm: mm}
		svc := agent.New(zap.NewNop(), noConnsHooks{}, rp, nil, nil, &config.Config{
			Agent: config.Agent{Mode: models.MODE_TEST},
		})
		routeAgent := &Agent{logger: zap.NewNop(), svc: svc}
		if err := svc.StoreMocks(ctx, mocks, nil); err != nil {
			t.Fatalf("StoreMocks: %v", err)
		}
		return routeAgent, svc, liveProxy, mm
	}

	t.Run("single_process_root_set_via_http_route", func(t *testing.T) {
		routeAgent, svc, liveProxy, mm := newStack(t, []*models.Mock{
			routeColdHTTPMock("root-boot", "/cfg", base.Add(1*time.Second)),
			routeColdHTTPMock("root-runner", "/cfg", base.Add(2*time.Second)),
			routeColdHTTPMock("root-t1", "/cfg", base.Add(10*time.Second)),
		})
		postScopeJSON(t, routeAgent.HandleScopeTable, "/agent/scope/table", models.ScopeTableReq{
			Root: "/repo",
			Sets: map[string]models.SetTable{
				".": {
					Start:  base,
					Boots:  map[string][]string{"app#1": {"root-boot"}},
					Runner: []string{"root-runner"},
					Tests: map[string][]models.Owned{
						"tests/users_test.py::test_a":  {{Name: "root-t1"}},
						"tests/orders_test.py::test_b": nil,
					},
				},
			},
		})
		if err := svc.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime:     models.BaseTime,
			BeforeTime:    base.Add(time.Hour),
			ExactMatching: true,
		}); err != nil {
			t.Fatalf("UpdateMockParams: %v", err)
		}

		const pid = 44001
		postScopeJSON(t, routeAgent.HandleScopeBegin, "/agent/scope/begin", models.ScopeReq{
			Name: "tests/orders_test.py::test_b",
			Pid:  pid,
			Dir:  "/repo",
			At:   base.Add(30 * time.Second),
		})
		view := liveProxy.WorkerViewForTest(pid, mm)
		set, ok := integrations.ColdCacheReadPool(view, models.HTTP, []string{key})
		if !ok || set.Rev != 0 || !set.FirstRecordedFirst {
			t.Fatalf("root live view = (Rev=%d, FirstRecordedFirst=%v, ok=%v), want (0, true, true)",
				set.Rev, set.FirstRecordedFirst, ok)
		}
		got := collectColdCandidateNames(set)
		if !slices.Equal(got, []string{"root-boot", "root-runner", "root-t1"}) {
			t.Fatalf("root live view candidates = %v, want [root-boot root-runner root-t1]", got)
		}
		postScopeJSON(t, routeAgent.HandleScopeEnd, "/agent/scope/end", models.ScopeReq{
			Name: "tests/orders_test.py::test_b",
			Pid:  pid,
			At:   base.Add(31 * time.Second),
		})
	})

	for _, runOrder := range [][]string{{"svc1", "svc2"}, {"svc2", "svc1"}} {
		t.Run("two_processes_via_http_route_"+runOrder[0]+"_then_"+runOrder[1], func(t *testing.T) {
			routeAgent, svc, liveProxy, mm := newStack(t, []*models.Mock{
				routeColdHTTPMock("common-boot", "/cfg", base.Add(500*time.Millisecond)),
				routeColdHTTPMock("shared-boot", "/cfg", base.Add(750*time.Millisecond)),
				routeColdHTTPMock("svc1-boot", "/cfg", base.Add(1*time.Second)),
				routeColdHTTPMock("svc2-boot", "/cfg", base.Add(2*time.Second)),
				routeColdHTTPMock("svc1-runner", "/cfg", base.Add(3*time.Second)),
				routeColdHTTPMock("svc2-runner", "/cfg", base.Add(4*time.Second)),
				routeColdHTTPMock("svc1-t1", "/cfg", base.Add(10*time.Second)),
				routeColdHTTPMock("svc2-t1", "/cfg", base.Add(20*time.Second)),
			})
			postScopeJSON(t, routeAgent.HandleScopeTable, "/agent/scope/table", models.ScopeTableReq{
				Root: "/repo",
				Sets: map[string]models.SetTable{
					"svc1": {
						Start:  base,
						Boots:  map[string][]string{"app#1": {"shared-boot", "svc1-boot"}},
						Runner: []string{"svc1-runner"},
						Tests: map[string][]models.Owned{
							"TestA": {{Name: "svc1-t1"}},
							"TestB": nil,
						},
					},
					"svc2": {
						Start:  base.Add(time.Second),
						Boots:  map[string][]string{"app#1": {"shared-boot", "svc2-boot"}},
						Runner: []string{"svc2-runner"},
						Tests: map[string][]models.Owned{
							"TestA": {{Name: "svc2-t1"}},
							"TestB": nil,
						},
					},
				},
			})
			if err := svc.UpdateMockParams(ctx, models.MockFilterParams{
				AfterTime:     models.BaseTime,
				BeforeTime:    base.Add(time.Hour),
				ExactMatching: true,
			}); err != nil {
				t.Fatalf("UpdateMockParams: %v", err)
			}

			pidByProc := map[string]int{"svc1": 44101, "svc2": 44102}
			dirByProc := map[string]string{"svc1": "/repo/svc1", "svc2": "/repo/svc2"}
			wantByProc := map[string][]string{
				"svc1": {"common-boot", "shared-boot", "svc1-boot", "svc1-runner", "svc1-t1"},
				"svc2": {"common-boot", "shared-boot", "svc2-boot", "svc2-runner", "svc2-t1"},
			}
			for i, proc := range runOrder {
				pid := pidByProc[proc]
				at := base.Add(time.Duration(40+i*10) * time.Second)
				postScopeJSON(t, routeAgent.HandleScopeBegin, "/agent/scope/begin", models.ScopeReq{
					Name: "TestB",
					Pid:  pid,
					Dir:  dirByProc[proc],
					At:   at,
				})
				view := liveProxy.WorkerViewForTest(uint32(pid), mm)
				set, ok := integrations.ColdCacheReadPool(view, models.HTTP, []string{key})
				if !ok || set.Rev != 0 || !set.FirstRecordedFirst {
					t.Fatalf("%s: live view = (Rev=%d, FirstRecordedFirst=%v, ok=%v), want (0, true, true)",
						proc, set.Rev, set.FirstRecordedFirst, ok)
				}
				got := collectColdCandidateNames(set)
				if !slices.Equal(got, wantByProc[proc]) {
					t.Fatalf("%s: candidates = %v, want %v", proc, got, wantByProc[proc])
				}
				postScopeJSON(t, routeAgent.HandleScopeEnd, "/agent/scope/end", models.ScopeReq{
					Name: "TestB",
					Pid:  pid,
					At:   at.Add(time.Second),
				})
			}
		})
	}

	t.Run("switching_from_sets_to_legacy_table_clears_stale_owners", func(t *testing.T) {
		routeAgent, svc, _, mm := newStack(t, []*models.Mock{
			routeColdHTTPMock("m1", "/cfg", base.Add(10*time.Second)),
			routeColdHTTPMock("m2", "/cfg", base.Add(20*time.Second)),
		})
		postScopeJSON(t, routeAgent.HandleScopeTable, "/agent/scope/table", models.ScopeTableReq{
			Root: "/repo",
			Sets: map[string]models.SetTable{
				"svc1": {Tests: map[string][]models.Owned{"TestA": {{Name: "m1"}}}},
				"svc2": {Tests: map[string][]models.Owned{"TestB": {{Name: "m2"}}}},
			},
		})
		if err := svc.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime:     models.BaseTime,
			BeforeTime:    base.Add(time.Hour),
			ExactMatching: true,
		}); err != nil {
			t.Fatalf("UpdateMockParams: %v", err)
		}

		// Switch to an empty legacy table: starts.Default must clear and stale
		// owners must fail closed even inside an open test scope.
		postScopeJSON(t, routeAgent.HandleScopeTable, "/agent/scope/table", models.ScopeTableReq{
			Mappings: map[string][]string{},
		})
		if starts.Default.Active() {
			t.Fatal("starts.Default.Active() = true after legacy HandleScopeTable, want false")
		}
		postScopeJSON(t, routeAgent.HandleScopeTable, "/agent/scope/table", models.ScopeTableReq{
			Mappings: map[string][]string{
				"TestEmpty": {},
			},
		})
		if err := svc.BeginScopeAt(ctx, "TestEmpty", 0, base.Add(30*time.Second)); err != nil {
			t.Fatalf("BeginScopeAt(TestEmpty): %v", err)
		}
		if set, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{key}); ok || len(set.Candidates) != 0 {
			t.Fatalf("after empty-owner legacy table, ColdCacheReadPool = (%+v, %v), want (zero, false)", set, ok)
		}
		if err := svc.EndScopeAt(ctx, "TestEmpty", 0, base.Add(31*time.Second)); err != nil {
			t.Fatalf("EndScopeAt(TestEmpty): %v", err)
		}

		// Switch to a single-process multi-file legacy table: cross-file reads
		// work with zero leftover svc1/svc2 process isolation.
		postScopeJSON(t, routeAgent.HandleScopeTable, "/agent/scope/table", models.ScopeTableReq{
			Mappings: map[string][]string{
				"tests/a_users_test.py::test_a":   {"m1"},
				"tests/b_orders_test.py::test_b":  {},
				"tests/c_billing_test.py::test_c": {"m2"},
			},
		})
		if err := svc.BeginScopeAt(ctx, "tests/b_orders_test.py::test_b", 0, base.Add(40*time.Second)); err != nil {
			t.Fatalf("BeginScopeAt(test_b): %v", err)
		}
		set, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{key})
		if !ok {
			t.Fatal("after legacy multi-file table, ColdCacheReadPool = false, want true")
		}
		got := collectColdCandidateNames(set)
		if !slices.Equal(got, []string{"m1", "m2"}) {
			t.Fatalf("after legacy multi-file table, candidates = %v, want [m1 m2]", got)
		}
		if err := svc.EndScopeAt(ctx, "tests/b_orders_test.py::test_b", 0, base.Add(41*time.Second)); err != nil {
			t.Fatalf("EndScopeAt(test_b): %v", err)
		}
	})
}
