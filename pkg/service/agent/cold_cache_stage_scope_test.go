package agent

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	coreAgent "go.keploy.io/server/v3/pkg/agent"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/starts"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// coldStageProxy wraps a real MockManager and forwards every staging, scope,
// exact, and cold-cache capability that proxy.Proxy implements.
type coldStageProxy struct {
	coreAgent.Proxy
	settledProxy
	mm       *proxyPkg.MockManager
	statsErr error
}

func (p *coldStageProxy) SetMocksWithWindow(_ context.Context, f, u []*models.Mock, start, end time.Time) error {
	p.mm.SetMocksWithWindow(f, u, start, end)
	return nil
}

func (p *coldStageProxy) SetScopeMocks(_ context.Context, f, u []*models.Mock, open bool) error {
	p.mm.SetScopeMocks(f, u, open)
	return nil
}

func (p *coldStageProxy) SetScopeMocksWithReplaced(_ context.Context, f, u []*models.Mock, open bool, replaced map[string]struct{}) error {
	p.mm.SetScopeMocksWithReplaced(f, u, open, replaced)
	return nil
}

func (p *coldStageProxy) SetScopeOpenTest(test string) {
	p.mm.SetScopeOpenTest(test)
}

func (p *coldStageProxy) SetExactMatching(on bool) bool {
	return p.mm.SetExactMatching(on)
}

func (p *coldStageProxy) SetColdCacheSource(src coreAgent.ColdCacheSource) error {
	p.mm.SetColdCacheSource(src)
	return nil
}

func (p *coldStageProxy) SetColdCacheOwners(owners map[string]string, order []string, workers []string, firstRecordedFirst bool) error {
	p.mm.SetColdCacheOwners(owners, order, workers, firstRecordedFirst)
	return nil
}

func (p *coldStageProxy) SetColdCacheProcessOwners(owners map[string]string) error {
	p.mm.SetColdCacheProcessOwners(owners)
	return nil
}

func (p *coldStageProxy) SetPoolNames(names []string, owners map[string]string, tests map[string][]string) error {
	p.mm.SetPoolOwners(owners)
	p.mm.SetPoolTests(tests)
	p.mm.SetPoolNames(names)
	return nil
}

func (p *coldStageProxy) ColdCacheStats() ([]string, []models.ColdCacheNotice, error) {
	if p.statsErr != nil {
		return nil, nil, p.statsErr
	}
	served, notices := p.mm.ColdCacheStats()
	return served, notices, nil
}

func (p *coldStageProxy) SeedRecordedWindows(ws []models.TestWindow) {
	p.mm.SeedRecordedWindows(ws)
}

func (p *coldStageProxy) SetRecordedOfKind(src func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error) error {
	p.mm.SetRecordedOfKind(src)
	return nil
}

func (p *coldStageProxy) SetRecordedAll(src func(visit func(name string, load func() (*models.Mock, error)) bool) error) error {
	p.mm.SetRecordedAll(src)
	return nil
}

func (p *coldStageProxy) SetRecordingSource(src func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error) error {
	p.mm.SetRecordingSource(src)
	return nil
}

func (p *coldStageProxy) StageExactBackground(rules string) error {
	p.mm.StageExactBackground(rules)
	return nil
}

func (p *coldStageProxy) ServeExactBackground(rules string, pool, worker []string) error {
	p.mm.ServeExactBackground(rules, pool, worker)
	return nil
}

func (p *coldStageProxy) ServeExactWorker(names []string) error {
	p.mm.ServeExactWorker(names)
	return nil
}

func (p *coldStageProxy) ServeExactPool(key string, names []string) error {
	p.mm.ServeExactPool(key, names)
	return nil
}

func (p *coldStageProxy) ServeExactTest(test string, owned []*models.Mock) error {
	p.mm.ServeExactTest(test, owned)
	return nil
}

func (p *coldStageProxy) ExactTestOutcome() (string, []string, []string, bool) {
	return p.mm.ExactTestOutcome()
}

func (p *coldStageProxy) SetMappedUniverse([]string)      {}
func (p *coldStageProxy) FirstTestWindowStart() time.Time { return p.mm.FirstTestWindowStart() }
func (p *coldStageProxy) GetPersistentConsumed() map[string]models.MockState {
	return p.mm.GetPersistentConsumed()
}
func (p *coldStageProxy) SeedRunPlaceWindows(ws []models.TestWindow) { p.mm.SeedRunPlaceWindows(ws) }
func (p *coldStageProxy) ReachRunTest(test string, open bool)        { p.mm.ReachRunTest(test, open) }
func (p *coldStageProxy) EndRunSet()                                 { p.mm.EndRunSet() }
func (p *coldStageProxy) RefuseWorker(uint32, string)                {}
func (p *coldStageProxy) GetMockErrors(context.Context) ([]models.UnmatchedCall, error) {
	return nil, nil
}

var (
	_ coreAgent.ScopeStager                  = (*coldStageProxy)(nil)
	_ coreAgent.ScopeReplacedStager          = (*coldStageProxy)(nil)
	_ coreAgent.ScopeOpenTestSetter          = (*coldStageProxy)(nil)
	_ coreAgent.ExactMatchingSetter          = (*coldStageProxy)(nil)
	_ coreAgent.ColdCacheSourceSetter        = (*coldStageProxy)(nil)
	_ coreAgent.ColdCacheOwnersSetter        = (*coldStageProxy)(nil)
	_ coreAgent.ColdCacheProcessOwnersSetter = (*coldStageProxy)(nil)
	_ coreAgent.ColdCacheStatsReader         = (*coldStageProxy)(nil)
	_ coreAgent.PoolNamesSetter              = (*coldStageProxy)(nil)
	_ coreAgent.ExactServer                  = (*coldStageProxy)(nil)
)

// TestColdCacheReadPool_MockReplayThroughStageScope drives real Agent.stageScope
// (keploy mock replay) and verifies:
//  1. FirstRecordedFirst=true so test-1 beats test-9 (matching released order);
//  2. Rev (RecordedSetGen) does NOT move and the cold-cache source is NOT
//     re-scanned when tests open or close via stageScope;
//  3. RecordColdCacheRead flows through Agent.MockStats so notices and keep
//     names reach the mock replay summary.
func TestColdCacheReadPool_MockReplayThroughStageScope(t *testing.T) {
	t.Cleanup(models.RegisterRequestKeys(models.HTTP, func(m *models.Mock) []string {
		if m == nil || m.Spec.HTTPReq == nil {
			return nil
		}
		return []string{string(m.Spec.HTTPReq.Method) + " " + m.Spec.HTTPReq.URL}
	}))

	ctx := context.Background()
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	url := "http://api/cfg"
	key := "GET " + url

	mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	p := &coldStageProxy{mm: mm}

	a := &Agent{
		logger: zap.NewNop(),
		Proxy:  p,
		Hooks:  &uncountedHooks{},
		config: &config.Config{Agent: config.Agent{Mode: models.MODE_TEST}},
	}

	m1 := stageMock("mock-t1", "/cfg", base.Add(10*time.Second))
	m2 := stageMock("mock-t2", "/other", base.Add(20*time.Second))
	m3 := stageMock("mock-t3", "/third", base.Add(30*time.Second))
	m9 := stageMock("mock-t9", "/cfg", base.Add(90*time.Second))

	if err := a.StoreMocks(ctx, []*models.Mock{m1, m2, m3, m9}, nil); err != nil {
		t.Fatalf("StoreMocks: %v", err)
	}
	if err := a.SetRecordedWindows(ctx, []models.TestWindow{
		{TestCase: "test-1", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
		{TestCase: "test-2", Start: base.Add(20 * time.Second), End: base.Add(25 * time.Second)},
		{TestCase: "test-3", Start: base.Add(30 * time.Second), End: base.Add(35 * time.Second)},
		{TestCase: "test-9", Start: base.Add(90 * time.Second), End: base.Add(95 * time.Second)},
	}); err != nil {
		t.Fatalf("SetRecordedWindows: %v", err)
	}
	if err := a.SetScopeTable(ctx, map[string][]string{
		"test-1": {"mock-t1"},
		"test-2": {"mock-t2"},
		"test-3": {"mock-t3"},
		"test-9": {"mock-t9"},
	}); err != nil {
		t.Fatalf("SetScopeTable: %v", err)
	}
	if err := a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:     models.BaseTime,
		BeforeTime:    base.Add(time.Hour),
		ExactMatching: true,
	}); err != nil {
		t.Fatalf("initial UpdateMockParams: %v", err)
	}

	initialGen := mm.RecordedSetGen()
	if initialGen == 0 {
		t.Fatal("initial RecordedSetGen = 0, want > 0")
	}

	// Open test-2 via real stageScope: test-1 (first recorded) MUST beat test-9.
	if err := a.stageScope(ctx, []string{"mock-t2"}, true); err != nil {
		t.Fatalf("stageScope(test-2 open): %v", err)
	}
	set2, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{key})
	if !ok {
		t.Fatal("ColdCacheReadPool inside test-2 stageScope = false, want true")
	}
	if !set2.FirstRecordedFirst {
		t.Fatal("FirstRecordedFirst = false in keploy mock replay, want true")
	}
	if set2.Rev != initialGen {
		t.Fatalf("Rev moved on stageScope(open): got %d, want %d", set2.Rev, initialGen)
	}
	var winner integrations.ColdCacheCandidate
	set2.ForEachOrdered(func(c integrations.ColdCacheCandidate) bool {
		winner = c
		return false
	})
	if winner.Name != "mock-t1" || winner.OwnerTest != "test-1" {
		t.Fatalf("mock replay winner = (%q, owner=%q), want (mock-t1, test-1) — first recorded must beat test-9",
			winner.Name, winner.OwnerTest)
	}
	loaded, err := winner.Load()
	if err != nil || loaded == nil || loaded.Spec.HTTPResp == nil || loaded.Spec.HTTPResp.Body != "mock-t1" {
		t.Fatalf("winner.Load() = (%+v, %v), want body mock-t1", loaded, err)
	}

	// Record cold-cache read notice and verify it reaches Agent.MockStats.
	if !integrations.RecordColdCacheRead(mm, models.HTTP, "GET /cfg", winner.OwnerTest, winner.Name) {
		t.Fatal("RecordColdCacheRead = false, want true")
	}

	// Close test-2 via real stageScope: Rev MUST NOT move, and outside a test
	// ColdCacheReadPool returns ok=false.
	if err := a.stageScope(ctx, nil, false); err != nil {
		t.Fatalf("stageScope(test-2 close): %v", err)
	}
	if mm.RecordedSetGen() != initialGen {
		t.Fatalf("Rev moved on stageScope(close): got %d, want %d", mm.RecordedSetGen(), initialGen)
	}
	if _, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{key}); ok {
		t.Fatal("ColdCacheReadPool outside test after stageScope(close) = true, want false")
	}

	// Open test-3 via real stageScope: Rev MUST stay identical to initialGen.
	if err := a.stageScope(ctx, []string{"mock-t3"}, true); err != nil {
		t.Fatalf("stageScope(test-3 open): %v", err)
	}
	set3, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{key})
	if !ok || set3.Rev != initialGen {
		t.Fatalf("ColdCacheReadPool in test-3 = (Rev=%d, ok=%v), want (Rev=%d, true)", set3.Rev, ok, initialGen)
	}

	stats, err := a.MockStats(ctx)
	if err != nil {
		t.Fatalf("Agent.MockStats: %v", err)
	}
	if !stats.ColdCacheCounted {
		t.Fatal("MockStats.ColdCacheCounted = false, want true")
	}
	if !slices.Equal(stats.ColdCacheServed, []string{"mock-t1"}) {
		t.Fatalf("MockStats.ColdCacheServed = %v, want [mock-t1]", stats.ColdCacheServed)
	}
	if len(stats.ColdCacheNotices) != 1 || stats.ColdCacheNotices[0].Message != "answered from the recording of test test-1" {
		t.Fatalf("MockStats.ColdCacheNotices = %+v, want notice for test-1", stats.ColdCacheNotices)
	}
}

// TestColdCacheReadPool_OlderStrictReplayerWithoutOwnersReturnsFalse verifies
// through real Agent.serveKeployTestExactly that a staging call with no
// ExactServing.Owners fails closed (ColdCacheReadPool returns ok=false).
func TestColdCacheReadPool_OlderStrictReplayerWithoutOwnersReturnsFalse(t *testing.T) {
	t.Cleanup(models.RegisterRequestKeys(models.HTTP, func(m *models.Mock) []string {
		if m == nil || m.Spec.HTTPReq == nil {
			return nil
		}
		return []string{string(m.Spec.HTTPReq.Method) + " " + m.Spec.HTTPReq.URL}
	}))

	ctx := context.Background()
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	p := &coldStageProxy{mm: mm}

	a := &Agent{
		logger: zap.NewNop(),
		Proxy:  p,
		Hooks:  &uncountedHooks{},
		config: &config.Config{Agent: config.Agent{Mode: models.MODE_TEST}},
	}
	m1 := stageMock("mock-t1", "/cfg", base.Add(10*time.Second))
	if err := a.StoreMocks(ctx, []*models.Mock{m1}, nil); err != nil {
		t.Fatalf("StoreMocks: %v", err)
	}

	// Stage WITHOUT Owners (simulating an older strict replayer).
	if err := a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:  models.BaseTime,
		BeforeTime: base.Add(time.Hour),
		Exact:      &models.ExactServing{Stage: true},
	}); err != nil {
		t.Fatalf("stage without Owners: %v", err)
	}
	if err := a.UpdateMockParams(ctx, models.MockFilterParams{
		Exact: &models.ExactServing{Test: "test-2"},
	}); err != nil {
		t.Fatalf("open test-2: %v", err)
	}
	if set, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{"GET http://api/cfg"}); ok || len(set.Candidates) != 0 {
		t.Fatalf("ColdCacheReadPool without Owners = (%+v, %v), want (zero, false)", set, ok)
	}
}

// TestColdCacheReadPool_SetScopePoolIsolatesTwoProcessesAndSurfacesStatsError
// verifies through real Agent.SetScopeTable + Agent.SetScopePool that:
//  1. Unowned per-process pool mocks (pool["svc2"]) and svc2 test-owned mocks
//     NEVER leak to svc1 even when svc1's open test owns 0 mocks.
//  2. Proxy ColdCacheStats() errors surface in MockStats.ColdCacheError
//     with ColdCacheCounted=false so --remove-unused-mocks fails closed.
func TestColdCacheReadPool_SetScopePoolIsolatesTwoProcessesAndSurfacesStatsError(t *testing.T) {
	t.Cleanup(models.RegisterRequestKeys(models.HTTP, func(m *models.Mock) []string {
		if m == nil || m.Spec.HTTPReq == nil {
			return nil
		}
		return []string{string(m.Spec.HTTPReq.Method) + " " + m.Spec.HTTPReq.URL}
	}))

	ctx := context.Background()
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	key := "GET http://api/cfg"

	mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	p := &coldStageProxy{mm: mm}

	a := &Agent{
		logger: zap.NewNop(),
		Proxy:  p,
		Hooks:  &uncountedHooks{},
		config: &config.Config{Agent: config.Agent{Mode: models.MODE_TEST}},
	}

	mSvc1Boot := stageMock("svc1-boot", "/cfg", base.Add(1*time.Second))
	mSvc2Boot := stageMock("svc2-boot", "/cfg", base.Add(2*time.Second))
	mSvc1T1 := stageMock("svc1-t1", "/cfg", base.Add(10*time.Second))
	mSvc2T1 := stageMock("svc2-t1", "/cfg", base.Add(20*time.Second))

	if err := a.StoreMocks(ctx, []*models.Mock{mSvc1Boot, mSvc2Boot, mSvc1T1, mSvc2T1}, nil); err != nil {
		t.Fatalf("StoreMocks: %v", err)
	}
	if err := a.SetScopeTable(ctx, map[string][]string{
		"svc1::TestA": {"svc1-t1"},
		"svc1::TestB": {},
		"svc2::TestA": {"svc2-t1"},
		"svc2::TestB": {},
	}); err != nil {
		t.Fatalf("SetScopeTable: %v", err)
	}
	if err := a.SetScopePool(ctx, map[string][]string{
		"svc1": {"svc1-boot"},
		"svc2": {"svc2-boot"},
	}); err != nil {
		t.Fatalf("SetScopePool: %v", err)
	}
	if err := a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:     models.BaseTime,
		BeforeTime:    base.Add(time.Hour),
		ExactMatching: true,
	}); err != nil {
		t.Fatalf("UpdateMockParams: %v", err)
	}

	// Open svc1::TestB (0 own mocks) without calling ServeExactPool("svc1"):
	// must see ONLY svc1-boot and svc1-t1, NEVER svc2-boot or svc2-t1.
	mm.ServeExactTest("svc1::TestB", nil)
	set1, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{key})
	if !ok {
		t.Fatal("ColdCacheReadPool(svc1::TestB) = false, want true")
	}
	got1 := make([]string, len(set1.Candidates))
	for i, c := range set1.Candidates {
		got1[i] = c.Name
	}
	if !slices.Equal(got1, []string{"svc1-boot", "svc1-t1"}) {
		t.Fatalf("svc1::TestB candidates = %v, want [svc1-boot svc1-t1] (no svc2 leak)", got1)
	}

	// Open svc2::TestB (0 own mocks): must see ONLY svc2-boot and svc2-t1.
	mm.ServeExactTest("svc2::TestB", nil)
	set2, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{key})
	if !ok {
		t.Fatal("ColdCacheReadPool(svc2::TestB) = false, want true")
	}
	got2 := make([]string, len(set2.Candidates))
	for i, c := range set2.Candidates {
		got2[i] = c.Name
	}
	if !slices.Equal(got2, []string{"svc2-boot", "svc2-t1"}) {
		t.Fatalf("svc2::TestB candidates = %v, want [svc2-boot svc2-t1] (no svc1 leak)", got2)
	}

	// Proxy ColdCacheStats error surfaces in MockStats.ColdCacheError with ColdCacheCounted=false.
	p.statsErr = errors.New("no active mock manager")
	stats, err := a.MockStats(ctx)
	if err != nil {
		t.Fatalf("MockStats returned err %v, want HTTP 200 with ColdCacheError populated", err)
	}
	if stats.ColdCacheCounted {
		t.Fatal("MockStats.ColdCacheCounted = true on proxy error, want false")
	}
	if stats.ColdCacheError == "" {
		t.Fatal("MockStats.ColdCacheError = \"\", want error string from proxy")
	}
}

func coldCandidateNames(set integrations.ColdCacheSet) []string {
	out := make([]string, len(set.Candidates))
	for i, c := range set.Candidates {
		out[i] = c.Name
	}
	return out
}

// TestColdCacheReadPool_StageScopeZeroOwnMockAfterSetScopePool verifies that a
// test with 0 own mocks opened via BeginScopeAt(pid=0) after SetScopeTable +
// SetScopePool still receives its own process's boot and sibling-test
// recordings and NEVER another process's, both with KEPLOY_PROVEN unset
// (stageScope) and with KEPLOY_PROVEN=1 (serveTestExactly), in both orders.
func TestColdCacheReadPool_StageScopeZeroOwnMockAfterSetScopePool(t *testing.T) {
	t.Cleanup(models.RegisterRequestKeys(models.HTTP, func(m *models.Mock) []string {
		if m == nil || m.Spec.HTTPReq == nil {
			return nil
		}
		return []string{string(m.Spec.HTTPReq.Method) + " " + m.Spec.HTTPReq.URL}
	}))

	ctx := context.Background()
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	key := "GET http://api/cfg"

	for _, mode := range []struct {
		name  string
		value string
	}{
		{name: "unset_stageScope", value: ""},
		{name: "proven_exact", value: "1"},
	} {
		t.Run(mode.name, func(t *testing.T) {
			t.Setenv(provenswitch.Env, mode.value)
			for _, runOrder := range [][]string{{"svc1", "svc2"}, {"svc2", "svc1"}} {
				t.Run(runOrder[0]+"_then_"+runOrder[1], func(t *testing.T) {
					mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
					t.Cleanup(mm.Close)
					p := &coldStageProxy{mm: mm}
					a := &Agent{
						logger: zap.NewNop(),
						Proxy:  p,
						Hooks:  &uncountedHooks{},
						config: &config.Config{Agent: config.Agent{Mode: models.MODE_TEST}},
					}

					mocks := []*models.Mock{
						stageMock("svc1-boot", "/cfg", base.Add(1*time.Second)),
						stageMock("svc2-boot", "/cfg", base.Add(2*time.Second)),
						stageMock("svc1-t1", "/cfg", base.Add(10*time.Second)),
						stageMock("svc2-t1", "/cfg", base.Add(20*time.Second)),
					}
					if err := a.StoreMocks(ctx, mocks, nil); err != nil {
						t.Fatalf("StoreMocks: %v", err)
					}
					if err := a.SetScopeTable(ctx, map[string][]string{
						"svc1::TestA":    {"svc1-t1"},
						"svc1::TestZero": {},
						"svc2::TestA":    {"svc2-t1"},
						"svc2::TestZero": {},
					}); err != nil {
						t.Fatalf("SetScopeTable: %v", err)
					}
					if err := a.SetScopePool(ctx, map[string][]string{
						"svc1": {"svc1-boot"},
						"svc2": {"svc2-boot"},
					}); err != nil {
						t.Fatalf("SetScopePool: %v", err)
					}
					if err := a.UpdateMockParams(ctx, models.MockFilterParams{
						AfterTime:     models.BaseTime,
						BeforeTime:    base.Add(time.Hour),
						ExactMatching: true,
					}); err != nil {
						t.Fatalf("UpdateMockParams: %v", err)
					}

					for idx, proc := range runOrder {
						testID := proc + "::TestZero"
						at := base.Add(time.Duration(100+idx*10) * time.Second)
						if err := a.BeginScopeAt(ctx, testID, 0, at); err != nil {
							t.Fatalf("BeginScopeAt(%s): %v", testID, err)
						}
						set, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{key})
						if !ok {
							t.Fatalf("%s: ColdCacheReadPool = false, want true", testID)
						}
						got := coldCandidateNames(set)
						want := []string{proc + "-boot", proc + "-t1"}
						if !slices.Equal(got, want) {
							t.Fatalf("%s: candidates = %v, want %v", testID, got, want)
						}
						if err := a.EndScopeAt(ctx, testID, 0, at.Add(time.Second)); err != nil {
							t.Fatalf("EndScopeAt(%s): %v", testID, err)
						}
					}
				})
			}

			t.Run("single_process_bare_zero_mock_test_with_root_pool", func(t *testing.T) {
				mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				p := &coldStageProxy{mm: mm}
				a := &Agent{
					logger: zap.NewNop(),
					Proxy:  p,
					Hooks:  &uncountedHooks{},
					config: &config.Config{Agent: config.Agent{Mode: models.MODE_TEST}},
				}
				if err := a.StoreMocks(ctx, []*models.Mock{
					stageMock("root-boot", "/cfg", base.Add(1*time.Second)),
					stageMock("root-t1", "/cfg", base.Add(10*time.Second)),
				}, nil); err != nil {
					t.Fatalf("StoreMocks: %v", err)
				}
				if err := a.SetScopeTable(ctx, map[string][]string{
					"TestA":    {"root-t1"},
					"TestZero": {},
				}); err != nil {
					t.Fatalf("SetScopeTable: %v", err)
				}
				if err := a.SetScopePool(ctx, map[string][]string{
					".": {"root-boot"},
				}); err != nil {
					t.Fatalf("SetScopePool: %v", err)
				}
				if err := a.UpdateMockParams(ctx, models.MockFilterParams{
					AfterTime:     models.BaseTime,
					BeforeTime:    base.Add(time.Hour),
					ExactMatching: true,
				}); err != nil {
					t.Fatalf("UpdateMockParams: %v", err)
				}
				if err := a.BeginScopeAt(ctx, "TestZero", 0, base.Add(30*time.Second)); err != nil {
					t.Fatalf("BeginScopeAt(TestZero): %v", err)
				}
				set, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{key})
				if !ok {
					t.Fatal("TestZero: ColdCacheReadPool = false, want true")
				}
				got := coldCandidateNames(set)
				if !slices.Equal(got, []string{"root-boot", "root-t1"}) {
					t.Fatalf("TestZero candidates = %v, want [root-boot root-t1]", got)
				}
				if err := a.EndScopeAt(ctx, "TestZero", 0, base.Add(31*time.Second)); err != nil {
					t.Fatalf("EndScopeAt(TestZero): %v", err)
				}
			})
		})
	}
}

// TestColdCacheReadPool_TwoProcessesPoolLessAsymmetricAndFilePathIDs verifies
// two-process isolation in both orders (svc1->svc2 and svc2->svc1) across:
//  1. Two processes with NO SetScopePool entries at all;
//  2. Asymmetric pool (svc1 has a pool entry, svc2 has none);
//  3. File-path test IDs ("svc1/foo_test.go::TestA", "svc2/bar_test.go::TestA")
//     with directory pool keys, asymmetric pool, and starts.Default sets;
//  4. Clearing stale processOwnersInfo when a later table/pool has no process owners.
func TestColdCacheReadPool_TwoProcessesPoolLessAsymmetricAndFilePathIDs(t *testing.T) {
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

	type procCase struct {
		name       string
		pool       map[string][]string
		startSets  map[string]models.SetTable
		table      map[string][]string
		openByProc map[string]string
		wantByProc map[string][]string
	}

	cases := []procCase{
		{
			name: "no_pool_entries_at_all",
			table: map[string][]string{
				"svc1::TestA":    {"svc1-t1"},
				"svc1::TestZero": {},
				"svc2::TestA":    {"svc2-t1"},
				"svc2::TestZero": {},
			},
			openByProc: map[string]string{
				"svc1": "svc1::TestZero",
				"svc2": "svc2::TestZero",
			},
			wantByProc: map[string][]string{
				"svc1": {"common-boot", "svc1-t1"},
				"svc2": {"common-boot", "svc2-t1"},
			},
		},
		{
			name: "asymmetric_pool_svc1_only",
			pool: map[string][]string{
				"svc1":             {"svc1-boot"},
				models.PoolKeyNone: {"common-boot"},
			},
			table: map[string][]string{
				"svc1::TestA":    {"svc1-t1"},
				"svc1::TestZero": {},
				"svc2::TestA":    {"svc2-t1"},
				"svc2::TestZero": {},
			},
			openByProc: map[string]string{
				"svc1": "svc1::TestZero",
				"svc2": "svc2::TestZero",
			},
			wantByProc: map[string][]string{
				"svc1": {"common-boot", "svc1-boot", "svc1-t1"},
				"svc2": {"common-boot", "svc2-t1"},
			},
		},
		{
			name: "file_path_test_ids_with_directory_pool_keys",
			pool: map[string][]string{
				"svc1":             {"svc1-boot"},
				"svc2":             {"svc2-boot"},
				models.PoolKeyNone: {"common-boot"},
			},
			table: map[string][]string{
				"svc1/foo_test.go::TestA":   {"svc1-t1"},
				"svc1/other_test.go::TestB": {},
				"svc2/bar_test.go::TestA":   {"svc2-t1"},
				"svc2/other_test.go::TestB": {},
			},
			openByProc: map[string]string{
				"svc1": "svc1/other_test.go::TestB",
				"svc2": "svc2/other_test.go::TestB",
			},
			wantByProc: map[string][]string{
				"svc1": {"common-boot", "svc1-boot", "svc1-t1"},
				"svc2": {"common-boot", "svc2-boot", "svc2-t1"},
			},
		},
		{
			name: "file_path_test_ids_asymmetric_pool_svc1_only",
			pool: map[string][]string{
				"svc1":             {"svc1-boot"},
				models.PoolKeyNone: {"common-boot"},
			},
			table: map[string][]string{
				"svc1/foo_test.go::TestA":   {"svc1-t1"},
				"svc1/other_test.go::TestB": {},
				"svc2/a_test.go::TestA":     {"svc2-t1"},
				"svc2/b_test.go::TestB":     {},
			},
			openByProc: map[string]string{
				"svc1": "svc1/other_test.go::TestB",
				"svc2": "svc2/b_test.go::TestB",
			},
			wantByProc: map[string][]string{
				"svc1": {"common-boot", "svc1-boot", "svc1-t1"},
				"svc2": {"common-boot", "svc2-t1"},
			},
		},
		{
			name: "file_path_test_ids_no_pool_with_starts_sets",
			startSets: map[string]models.SetTable{
				"svc1": {},
				"svc2": {},
			},
			table: map[string][]string{
				"svc1/foo_test.go::TestA":   {"svc1-t1"},
				"svc1/other_test.go::TestB": {},
				"svc2/bar_test.go::TestA":   {"svc2-t1"},
				"svc2/other_test.go::TestB": {},
			},
			openByProc: map[string]string{
				"svc1": "svc1/other_test.go::TestB",
				"svc2": "svc2/other_test.go::TestB",
			},
			wantByProc: map[string][]string{
				"svc1": {"common-boot", "svc1-t1"},
				"svc2": {"common-boot", "svc2-t1"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, runOrder := range [][]string{{"svc1", "svc2"}, {"svc2", "svc1"}} {
				t.Run(runOrder[0]+"_then_"+runOrder[1], func(t *testing.T) {
					starts.Default.Reset()
					t.Cleanup(starts.Default.Reset)
					if len(tc.startSets) > 0 {
						starts.Default.SetTable("", tc.startSets)
					}

					mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
					t.Cleanup(mm.Close)
					p := &coldStageProxy{mm: mm}
					a := &Agent{
						logger: zap.NewNop(),
						Proxy:  p,
						Hooks:  &uncountedHooks{},
						config: &config.Config{Agent: config.Agent{Mode: models.MODE_TEST}},
					}

					mocks := []*models.Mock{
						stageMock("common-boot", "/cfg", base.Add(500*time.Millisecond)),
						stageMock("svc1-t1", "/cfg", base.Add(10*time.Second)),
						stageMock("svc2-t1", "/cfg", base.Add(20*time.Second)),
					}
					if _, hasSvc1 := tc.pool["svc1"]; hasSvc1 {
						mocks = append(mocks, stageMock("svc1-boot", "/cfg", base.Add(1*time.Second)))
					}
					if _, hasSvc2 := tc.pool["svc2"]; hasSvc2 {
						mocks = append(mocks, stageMock("svc2-boot", "/cfg", base.Add(2*time.Second)))
					}
					if err := a.StoreMocks(ctx, mocks, nil); err != nil {
						t.Fatalf("StoreMocks: %v", err)
					}
					if err := a.SetScopeTable(ctx, tc.table); err != nil {
						t.Fatalf("SetScopeTable: %v", err)
					}
					if tc.pool != nil {
						if err := a.SetScopePool(ctx, tc.pool); err != nil {
							t.Fatalf("SetScopePool: %v", err)
						}
					}
					if err := a.UpdateMockParams(ctx, models.MockFilterParams{
						AfterTime:     models.BaseTime,
						BeforeTime:    base.Add(time.Hour),
						ExactMatching: true,
					}); err != nil {
						t.Fatalf("UpdateMockParams: %v", err)
					}

					for idx, proc := range runOrder {
						testID := tc.openByProc[proc]
						at := base.Add(time.Duration(100+idx*10) * time.Second)
						if err := a.BeginScopeAt(ctx, testID, 0, at); err != nil {
							t.Fatalf("BeginScopeAt(%s): %v", testID, err)
						}
						set, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{key})
						if !ok {
							t.Fatalf("%s: ColdCacheReadPool = false, want true", testID)
						}
						got := coldCandidateNames(set)
						want := tc.wantByProc[proc]
						if !slices.Equal(got, want) {
							t.Fatalf("%s: candidates = %v, want %v", testID, got, want)
						}
						if err := a.EndScopeAt(ctx, testID, 0, at.Add(time.Second)); err != nil {
							t.Fatalf("EndScopeAt(%s): %v", testID, err)
						}
					}
				})
			}
		})
	}

	t.Run("clears_stale_process_owners_on_empty_next_table", func(t *testing.T) {
		starts.Default.Reset()
		t.Cleanup(starts.Default.Reset)

		mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		p := &coldStageProxy{mm: mm}
		a := &Agent{
			logger: zap.NewNop(),
			Proxy:  p,
			Hooks:  &uncountedHooks{},
			config: &config.Config{Agent: config.Agent{Mode: models.MODE_TEST}},
		}
		if err := a.StoreMocks(ctx, []*models.Mock{
			stageMock("m1", "/cfg", base.Add(10*time.Second)),
			stageMock("m2", "/cfg", base.Add(20*time.Second)),
		}, nil); err != nil {
			t.Fatalf("StoreMocks: %v", err)
		}
		// Set 1 installs multi-process owners for m1 ("svc1") and m2 ("svc2").
		if err := a.SetScopeTable(ctx, map[string][]string{
			"svc1::TestA": {"m1"},
			"svc2::TestB": {"m2"},
		}); err != nil {
			t.Fatalf("SetScopeTable(set1): %v", err)
		}
		// Set 2 replaces with bare single-process tests and no pool (no process owners).
		if err := a.SetScopeTable(ctx, map[string][]string{
			"TestA":    {"m1"},
			"TestB":    {"m2"},
			"TestZero": {},
		}); err != nil {
			t.Fatalf("SetScopeTable(set2): %v", err)
		}
		if err := a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime:     models.BaseTime,
			BeforeTime:    base.Add(time.Hour),
			ExactMatching: true,
		}); err != nil {
			t.Fatalf("UpdateMockParams: %v", err)
		}
		if err := a.BeginScopeAt(ctx, "TestZero", 0, base.Add(40*time.Second)); err != nil {
			t.Fatalf("BeginScopeAt(TestZero): %v", err)
		}
		set, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{key})
		if !ok {
			t.Fatal("TestZero: ColdCacheReadPool = false, want true")
		}
		got := coldCandidateNames(set)
		if !slices.Equal(got, []string{"m1", "m2"}) {
			t.Fatalf("after clearing stale process owners, TestZero candidates = %v, want [m1 m2]", got)
		}
	})
}

// TestColdCacheReadPool_RootPoolNestedAndMultiFileSingleProcess verifies:
//  1. Root pool "." covers nested relative test files ("tests/users_test.py",
//     "tests/orders_test.py", "orders/x_test.go") while yielding to more
//     specific directory keys (e.g. "svc1") via longest-prefix matching;
//  2. Single-process multi-file suites without SetScopePool (pytest, Jest/TS,
//     Go packages) share cold-cache READs across files;
//  3. Asymmetric pools ("svc1" pooled, "svc2" unpooled with multiple files)
//     share internally across "svc2"'s files while remaining strictly isolated
//     from "svc1" in both orders.
func TestColdCacheReadPool_RootPoolNestedAndMultiFileSingleProcess(t *testing.T) {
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

	newAgent := func(t *testing.T, mocks []*models.Mock) (*Agent, *proxyPkg.MockManager) {
		t.Helper()
		starts.Default.Reset()
		t.Cleanup(starts.Default.Reset)
		mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		p := &coldStageProxy{mm: mm}
		a := &Agent{
			logger: zap.NewNop(),
			Proxy:  p,
			Hooks:  &uncountedHooks{},
			config: &config.Config{Agent: config.Agent{Mode: models.MODE_TEST}},
		}
		if err := a.StoreMocks(ctx, mocks, nil); err != nil {
			t.Fatalf("StoreMocks: %v", err)
		}
		return a, mm
	}

	t.Run("root_pool_dot_nested_file_paths", func(t *testing.T) {
		a, mm := newAgent(t, []*models.Mock{
			stageMock("root-boot", "/cfg", base.Add(1*time.Second)),
			stageMock("m1", "/cfg", base.Add(10*time.Second)),
		})
		if err := a.SetScopeTable(ctx, map[string][]string{
			"tests/users_test.py::test_a":  {"m1"},
			"tests/users_test.py::test_b":  {},
			"tests/orders_test.py::test_c": {},
			"orders/x_test.go::TestA":      {},
		}); err != nil {
			t.Fatalf("SetScopeTable: %v", err)
		}
		if err := a.SetScopePool(ctx, map[string][]string{
			".": {"root-boot"},
		}); err != nil {
			t.Fatalf("SetScopePool: %v", err)
		}
		if err := a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime:     models.BaseTime,
			BeforeTime:    base.Add(time.Hour),
			ExactMatching: true,
		}); err != nil {
			t.Fatalf("UpdateMockParams: %v", err)
		}

		for i, testID := range []string{
			"tests/users_test.py::test_b",
			"tests/orders_test.py::test_c",
			"orders/x_test.go::TestA",
		} {
			at := base.Add(time.Duration(30+i*10) * time.Second)
			if err := a.BeginScopeAt(ctx, testID, 0, at); err != nil {
				t.Fatalf("BeginScopeAt(%s): %v", testID, err)
			}
			set, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{key})
			if !ok {
				t.Fatalf("%s: ColdCacheReadPool = false, want true", testID)
			}
			got := coldCandidateNames(set)
			if !slices.Equal(got, []string{"root-boot", "m1"}) {
				t.Fatalf("%s: candidates = %v, want [root-boot m1]", testID, got)
			}
			if err := a.EndScopeAt(ctx, testID, 0, at.Add(time.Second)); err != nil {
				t.Fatalf("EndScopeAt(%s): %v", testID, err)
			}
		}
	})

	t.Run("root_pool_dot_yields_to_more_specific_dir", func(t *testing.T) {
		for _, order := range [][]string{{"root", "svc1"}, {"svc1", "root"}} {
			t.Run(order[0]+"_then_"+order[1], func(t *testing.T) {
				a, mm := newAgent(t, []*models.Mock{
					stageMock("root-boot", "/cfg", base.Add(1*time.Second)),
					stageMock("svc1-boot", "/cfg", base.Add(2*time.Second)),
					stageMock("root-t1", "/cfg", base.Add(10*time.Second)),
					stageMock("svc1-t1", "/cfg", base.Add(20*time.Second)),
				})
				if err := a.SetScopeTable(ctx, map[string][]string{
					"tests/users_test.py::test_a":  {"root-t1"},
					"tests/orders_test.py::test_b": {},
					"svc1/foo_test.go::TestA":      {"svc1-t1"},
					"svc1/bar_test.go::TestB":      {},
				}); err != nil {
					t.Fatalf("SetScopeTable: %v", err)
				}
				if err := a.SetScopePool(ctx, map[string][]string{
					".":    {"root-boot"},
					"svc1": {"svc1-boot"},
				}); err != nil {
					t.Fatalf("SetScopePool: %v", err)
				}
				if err := a.UpdateMockParams(ctx, models.MockFilterParams{
					AfterTime:     models.BaseTime,
					BeforeTime:    base.Add(time.Hour),
					ExactMatching: true,
				}); err != nil {
					t.Fatalf("UpdateMockParams: %v", err)
				}

				openByKey := map[string]string{
					"root": "tests/orders_test.py::test_b",
					"svc1": "svc1/bar_test.go::TestB",
				}
				wantByKey := map[string][]string{
					"root": {"root-boot", "root-t1"},
					"svc1": {"svc1-boot", "svc1-t1"},
				}
				for i, k := range order {
					testID := openByKey[k]
					at := base.Add(time.Duration(40+i*10) * time.Second)
					if err := a.BeginScopeAt(ctx, testID, 0, at); err != nil {
						t.Fatalf("BeginScopeAt(%s): %v", testID, err)
					}
					set, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{key})
					if !ok {
						t.Fatalf("%s: ColdCacheReadPool = false, want true", testID)
					}
					got := coldCandidateNames(set)
					if !slices.Equal(got, wantByKey[k]) {
						t.Fatalf("%s: candidates = %v, want %v", testID, got, wantByKey[k])
					}
					if err := a.EndScopeAt(ctx, testID, 0, at.Add(time.Second)); err != nil {
						t.Fatalf("EndScopeAt(%s): %v", testID, err)
					}
				}
			})
		}
	})

	for _, suite := range []struct {
		name   string
		first  string
		second string
	}{
		{
			name:   "single_process_multifile_no_pool_pytest",
			first:  "tests/users_test.py::test_a",
			second: "tests/orders_test.py::test_b",
		},
		{
			name:   "single_process_multifile_no_pool_ts_nested",
			first:  "src/users/a.test.ts::testA",
			second: "src/orders/b.test.ts::testB",
		},
		{
			name:   "single_process_multifile_no_pool_go_packages",
			first:  "users/a_test.go::TestA",
			second: "orders/b_test.go::TestB",
		},
	} {
		t.Run(suite.name, func(t *testing.T) {
			a, mm := newAgent(t, []*models.Mock{
				stageMock("boot-1", "/cfg", base.Add(1*time.Second)),
				stageMock("m1", "/cfg", base.Add(10*time.Second)),
			})
			if err := a.SetScopeTable(ctx, map[string][]string{
				suite.first:  {"m1"},
				suite.second: {},
			}); err != nil {
				t.Fatalf("SetScopeTable: %v", err)
			}
			if err := a.UpdateMockParams(ctx, models.MockFilterParams{
				AfterTime:     models.BaseTime,
				BeforeTime:    base.Add(time.Hour),
				ExactMatching: true,
			}); err != nil {
				t.Fatalf("UpdateMockParams: %v", err)
			}
			if err := a.BeginScopeAt(ctx, suite.second, 0, base.Add(30*time.Second)); err != nil {
				t.Fatalf("BeginScopeAt(%s): %v", suite.second, err)
			}
			set, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{key})
			if !ok {
				t.Fatalf("%s: ColdCacheReadPool = false, want true", suite.second)
			}
			got := coldCandidateNames(set)
			if !slices.Equal(got, []string{"boot-1", "m1"}) {
				t.Fatalf("%s: candidates = %v, want [boot-1 m1]", suite.second, got)
			}
			if err := a.EndScopeAt(ctx, suite.second, 0, base.Add(31*time.Second)); err != nil {
				t.Fatalf("EndScopeAt(%s): %v", suite.second, err)
			}
		})
	}

	t.Run("asymmetric_pool_multifile_unpooled_process", func(t *testing.T) {
		for _, order := range [][]string{{"svc1", "svc2"}, {"svc2", "svc1"}} {
			t.Run(order[0]+"_then_"+order[1], func(t *testing.T) {
				a, mm := newAgent(t, []*models.Mock{
					stageMock("common-boot", "/cfg", base.Add(500*time.Millisecond)),
					stageMock("svc1-boot", "/cfg", base.Add(1*time.Second)),
					stageMock("svc1-t1", "/cfg", base.Add(10*time.Second)),
					stageMock("svc2-a", "/cfg", base.Add(20*time.Second)),
					stageMock("svc2-sub", "/cfg", base.Add(25*time.Second)),
				})
				if err := a.SetScopeTable(ctx, map[string][]string{
					"svc1/foo_test.go::TestA":   {"svc1-t1"},
					"svc1/other_test.go::TestB": {},
					"svc2/a_test.go::TestA":     {"svc2-a"},
					"svc2/sub/c_test.go::TestC": {"svc2-sub"},
					"svc2/b_test.go::TestB":     {},
				}); err != nil {
					t.Fatalf("SetScopeTable: %v", err)
				}
				if err := a.SetScopePool(ctx, map[string][]string{
					"svc1":             {"svc1-boot"},
					models.PoolKeyNone: {"common-boot"},
				}); err != nil {
					t.Fatalf("SetScopePool: %v", err)
				}
				if err := a.UpdateMockParams(ctx, models.MockFilterParams{
					AfterTime:     models.BaseTime,
					BeforeTime:    base.Add(time.Hour),
					ExactMatching: true,
				}); err != nil {
					t.Fatalf("UpdateMockParams: %v", err)
				}

				openByProc := map[string]string{
					"svc1": "svc1/other_test.go::TestB",
					"svc2": "svc2/b_test.go::TestB",
				}
				wantByProc := map[string][]string{
					"svc1": {"common-boot", "svc1-boot", "svc1-t1"},
					"svc2": {"common-boot", "svc2-a", "svc2-sub"},
				}
				for i, proc := range order {
					testID := openByProc[proc]
					at := base.Add(time.Duration(50+i*10) * time.Second)
					if err := a.BeginScopeAt(ctx, testID, 0, at); err != nil {
						t.Fatalf("BeginScopeAt(%s): %v", testID, err)
					}
					set, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{key})
					if !ok {
						t.Fatalf("%s: ColdCacheReadPool = false, want true", testID)
					}
					got := coldCandidateNames(set)
					if !slices.Equal(got, wantByProc[proc]) {
						t.Fatalf("%s: candidates = %v, want %v", testID, got, wantByProc[proc])
					}
					if err := a.EndScopeAt(ctx, testID, 0, at.Add(time.Second)); err != nil {
						t.Fatalf("EndScopeAt(%s): %v", testID, err)
					}
				}
			})
		}
	})
}

// TestColdCacheReadPool_SetScopeSetsSingleAndTwoProcesses verifies that
// Agent.SetScopeSets wires cold-cache ownership and process isolation for
// per-start SetTable payloads through live Proxy.WorkerViewForTest views.
func TestColdCacheReadPool_SetScopeSetsSingleAndTwoProcesses(t *testing.T) {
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

	t.Run("single_process_root_set_with_boots_and_nested_tests", func(t *testing.T) {
		starts.Default.Reset()
		t.Cleanup(starts.Default.Reset)

		mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		liveProxy := proxyPkg.New(zap.NewNop(), nil, &config.Config{})
		p := &coldStageProxy{mm: mm}
		a := &Agent{
			logger: zap.NewNop(),
			Proxy:  p,
			Hooks:  &uncountedHooks{},
			config: &config.Config{Agent: config.Agent{Mode: models.MODE_TEST}},
		}

		if err := a.StoreMocks(ctx, []*models.Mock{
			stageMock("root-boot", "/cfg", base.Add(1*time.Second)),
			stageMock("root-runner", "/cfg", base.Add(2*time.Second)),
			stageMock("root-t1", "/cfg", base.Add(10*time.Second)),
		}, nil); err != nil {
			t.Fatalf("StoreMocks: %v", err)
		}
		sets := map[string]models.SetTable{
			".": {
				Start:  base,
				Boots:  map[string][]string{"app#1": {"root-boot"}},
				Runner: []string{"root-runner"},
				Tests: map[string][]models.Owned{
					"tests/users_test.py::test_a":  {{Name: "root-t1"}},
					"tests/orders_test.py::test_b": nil,
				},
			},
		}
		starts.Default.SetTable("/repo", sets)
		if err := a.SetScopeSets(ctx, sets); err != nil {
			t.Fatalf("SetScopeSets: %v", err)
		}
		if err := a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime:     models.BaseTime,
			BeforeTime:    base.Add(time.Hour),
			ExactMatching: true,
		}); err != nil {
			t.Fatalf("UpdateMockParams: %v", err)
		}

		const pid uint32 = 43001
		starts.Default.Begin(pid, "tests/orders_test.py::test_b", "/repo", false, base.Add(30*time.Second))
		view := liveProxy.WorkerViewForTest(pid, mm)
		set, ok := integrations.ColdCacheReadPool(view, models.HTTP, []string{key})
		if !ok || set.Rev != 0 || !set.FirstRecordedFirst {
			t.Fatalf("live root view = (Rev=%d, FirstRecordedFirst=%v, ok=%v), want (0, true, true)",
				set.Rev, set.FirstRecordedFirst, ok)
		}
		got := coldCandidateNames(set)
		if !slices.Equal(got, []string{"root-boot", "root-runner", "root-t1"}) {
			t.Fatalf("live root view candidates = %v, want [root-boot root-runner root-t1]", got)
		}
	})

	for _, runOrder := range [][]string{{"svc1", "svc2"}, {"svc2", "svc1"}} {
		t.Run("two_processes_"+runOrder[0]+"_then_"+runOrder[1], func(t *testing.T) {
			starts.Default.Reset()
			t.Cleanup(starts.Default.Reset)

			mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			liveProxy := proxyPkg.New(zap.NewNop(), nil, &config.Config{})
			p := &coldStageProxy{mm: mm}
			a := &Agent{
				logger: zap.NewNop(),
				Proxy:  p,
				Hooks:  &uncountedHooks{},
				config: &config.Config{Agent: config.Agent{Mode: models.MODE_TEST}},
			}

			if err := a.StoreMocks(ctx, []*models.Mock{
				stageMock("common-boot", "/cfg", base.Add(500*time.Millisecond)),
				stageMock("svc1-boot", "/cfg", base.Add(1*time.Second)),
				stageMock("svc2-boot", "/cfg", base.Add(2*time.Second)),
				stageMock("svc1-runner", "/cfg", base.Add(3*time.Second)),
				stageMock("svc2-runner", "/cfg", base.Add(4*time.Second)),
				stageMock("svc1-t1", "/cfg", base.Add(10*time.Second)),
				stageMock("svc2-t1", "/cfg", base.Add(20*time.Second)),
			}, nil); err != nil {
				t.Fatalf("StoreMocks: %v", err)
			}
			sets := map[string]models.SetTable{
				"svc1": {
					Start:  base,
					Boots:  map[string][]string{"app#1": {"svc1-boot"}},
					Runner: []string{"svc1-runner"},
					Tests: map[string][]models.Owned{
						"TestA": {{Name: "svc1-t1"}},
						"TestB": nil,
					},
				},
				"svc2": {
					Start:  base.Add(time.Second),
					Boots:  map[string][]string{"app#1": {"svc2-boot"}},
					Runner: []string{"svc2-runner"},
					Tests: map[string][]models.Owned{
						"TestA": {{Name: "svc2-t1"}},
						"TestB": nil,
					},
				},
			}
			starts.Default.SetTable("/repo", sets)
			if err := a.SetScopeSets(ctx, sets); err != nil {
				t.Fatalf("SetScopeSets: %v", err)
			}
			if err := a.UpdateMockParams(ctx, models.MockFilterParams{
				AfterTime:     models.BaseTime,
				BeforeTime:    base.Add(time.Hour),
				ExactMatching: true,
			}); err != nil {
				t.Fatalf("UpdateMockParams: %v", err)
			}

			pidByProc := map[string]uint32{"svc1": 43101, "svc2": 43102}
			dirByProc := map[string]string{"svc1": "/repo/svc1", "svc2": "/repo/svc2"}
			wantByProc := map[string][]string{
				"svc1": {"common-boot", "svc1-boot", "svc1-runner", "svc1-t1"},
				"svc2": {"common-boot", "svc2-boot", "svc2-runner", "svc2-t1"},
			}
			for i, proc := range runOrder {
				pid := pidByProc[proc]
				at := base.Add(time.Duration(40+i*10) * time.Second)
				starts.Default.Begin(pid, "TestB", dirByProc[proc], false, at)
				view := liveProxy.WorkerViewForTest(pid, mm)
				set, ok := integrations.ColdCacheReadPool(view, models.HTTP, []string{key})
				if !ok || set.Rev != 0 || !set.FirstRecordedFirst {
					t.Fatalf("%s: live view = (Rev=%d, FirstRecordedFirst=%v, ok=%v), want (0, true, true)",
						proc, set.Rev, set.FirstRecordedFirst, ok)
				}
				got := coldCandidateNames(set)
				if !slices.Equal(got, wantByProc[proc]) {
					t.Fatalf("%s: candidates = %v, want %v", proc, got, wantByProc[proc])
				}
				starts.Default.End(pid, "TestB", false, at.Add(time.Second))
			}
		})
	}
}

// TestColdCacheReadPool_TwoProcessWorkerIsolation verifies that:
//  1. A keploy test staging with an ahead between-test worker READ (recorded
//     between tests 20 and 21, placed in ExactServing.Worker with Place=test-20)
//     exposes that recording via ColdCacheReadPool while test 5 is open.
//  2. Per-process between-test worker recordings staged via
//     pushMockReplayColdCacheOwners stay available to their own process and
//     never leak across processes.
func TestColdCacheReadPool_TwoProcessWorkerIsolation(t *testing.T) {
	t.Cleanup(models.RegisterRequestKeys(models.HTTP, func(m *models.Mock) []string {
		if m == nil || m.Spec.HTTPReq == nil {
			return nil
		}
		return []string{string(m.Spec.HTTPReq.Method) + " " + m.Spec.HTTPReq.URL}
	}))
	starts.Default.Reset()
	t.Cleanup(starts.Default.Reset)

	ctx := context.Background()
	base := time.Date(2026, 12, 27, 4, 0, 0, 0, time.UTC)
	key := "GET http://svc.local/cfg"

	stageMock := func(name, url string, at time.Time) *models.Mock {
		return &models.Mock{
			Version: "api.keploy.io/v1beta1",
			Name:    name,
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:          &models.HTTPReq{Method: "GET", URL: url, ProtoMajor: 1, ProtoMinor: 1},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: name},
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
		}
	}

	t.Run("agent_exact_stage_ahead_between_tests_worker_read_while_test5_open", func(t *testing.T) {
		mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		p := &coldStageProxy{mm: mm}
		a := &Agent{
			logger: zap.NewNop(),
			Proxy:  p,
			Hooks:  &uncountedHooks{},
			config: &config.Config{Agent: config.Agent{Mode: models.MODE_TEST}},
		}

		windows := make([]models.TestWindow, 0, 25)
		order := make([]string, 0, 25)
		for i := 1; i <= 25; i++ {
			id := "test-" + string(rune('a'+i-1))
			order = append(order, id)
			start := base.Add(time.Duration(i*10) * time.Second)
			windows = append(windows, models.TestWindow{
				TestCase: id,
				Start:    start,
				End:      start.Add(5 * time.Second),
			})
		}
		t5ID := order[4]
		t20ID := order[19]
		ownT5 := stageMock("own-t5", "http://svc.local/own/5", base.Add(52*time.Second))
		aheadURL := "http://svc.local/own/2005890"
		aheadGap20 := stageMock("gap-20-read", aheadURL, base.Add(207*time.Second))

		if err := a.StoreMocks(ctx, []*models.Mock{ownT5, aheadGap20}, nil); err != nil {
			t.Fatalf("StoreMocks: %v", err)
		}
		if err := a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime:       models.BaseTime,
			BeforeTime:      base.Add(time.Hour),
			RecordedWindows: windows,
			Exact: &models.ExactServing{
				Stage:  true,
				Order:  order,
				Owners: map[string]string{ownT5.Name: t5ID},
				Worker: []models.MockEntry{{Name: aheadGap20.Name, Place: t20ID}},
			},
		}); err != nil {
			t.Fatalf("UpdateMockParams(stage): %v", err)
		}
		if err := a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime:  models.BaseTime,
			BeforeTime: base.Add(time.Hour),
			Exact: &models.ExactServing{
				Test:  t5ID,
				Owned: []string{ownT5.Name},
			},
		}); err != nil {
			t.Fatalf("UpdateMockParams(open test-5): %v", err)
		}

		set, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{"GET " + aheadURL})
		if !ok {
			t.Fatal("ColdCacheReadPool(test-5, ahead gap-20) = false, want true")
		}
		var got []integrations.ColdCacheCandidate
		set.ForEachOrdered(func(c integrations.ColdCacheCandidate) bool {
			got = append(got, c)
			return true
		})
		if len(got) != 1 || got[0].Name != aheadGap20.Name || got[0].OwnerTest != integrations.ColdCacheBetweenTests {
			t.Fatalf("ahead candidates = %+v, want only (%q, owner=%q)", got, aheadGap20.Name, integrations.ColdCacheBetweenTests)
		}
	})

	t.Run("two_process_worker_isolation", func(t *testing.T) {
		mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		p := &coldStageProxy{mm: mm}
		a := &Agent{
			logger: zap.NewNop(),
			Proxy:  p,
			Hooks:  &uncountedHooks{},
			config: &config.Config{Agent: config.Agent{Mode: models.MODE_TEST}},
		}
		if err := a.StoreMocks(ctx, []*models.Mock{
			stageMock("svc1-t1", "http://svc.local/cfg", base.Add(10*time.Second)),
			stageMock("svc1-w-ahead", "http://svc.local/cfg", base.Add(25*time.Second)),
			stageMock("svc2-t1", "http://svc.local/cfg", base.Add(15*time.Second)),
			stageMock("svc2-w-ahead", "http://svc.local/cfg", base.Add(35*time.Second)),
		}, nil); err != nil {
			t.Fatalf("StoreMocks: %v", err)
		}
		if err := a.SetScopeTable(ctx, map[string][]string{
			"svc1/a_test.go::TestA": {"svc1-t1"},
			"svc1/b_test.go::TestB": {},
			"svc2/a_test.go::TestA": {"svc2-t1"},
			"svc2/b_test.go::TestB": {},
		}); err != nil {
			t.Fatalf("SetScopeTable: %v", err)
		}
		if err := a.SetScopePool(ctx, map[string][]string{
			"svc1": {"svc1-boot"},
			"svc2": {"svc2-boot"},
		}); err != nil {
			t.Fatalf("SetScopePool: %v", err)
		}
		if err := a.SetRecordedWindows(ctx, []models.TestWindow{
			{TestCase: "svc1/a_test.go::TestA", Start: base.Add(9 * time.Second), End: base.Add(14 * time.Second)},
			{TestCase: "svc2/a_test.go::TestA", Start: base.Add(14 * time.Second), End: base.Add(19 * time.Second)},
		}); err != nil {
			t.Fatalf("SetRecordedWindows: %v", err)
		}
		a.provenMu.Lock()
		a.proven.worker = map[string][]string{"svc1": {"svc1-w-ahead"}, "svc2": {"svc2-w-ahead"}}
		a.provenMu.Unlock()
		a.pushMockReplayColdCacheOwners()

		if err := a.UpdateMockParams(ctx, models.MockFilterParams{
			AfterTime:     models.BaseTime,
			BeforeTime:    base.Add(time.Hour),
			ExactMatching: true,
		}); err != nil {
			t.Fatalf("UpdateMockParams: %v", err)
		}

		for i, tc := range []struct {
			proc   string
			testID string
			want   []string
		}{
			{"svc1", "svc1/b_test.go::TestB", []string{"svc1-t1", "svc1-w-ahead"}},
			{"svc2", "svc2/b_test.go::TestB", []string{"svc2-t1", "svc2-w-ahead"}},
		} {
			at := base.Add(time.Duration(50+i*10) * time.Second)
			if err := a.BeginScopeAt(ctx, tc.testID, 0, at); err != nil {
				t.Fatalf("BeginScopeAt(%s): %v", tc.testID, err)
			}
			set, ok := integrations.ColdCacheReadPool(mm, models.HTTP, []string{key})
			if !ok {
				t.Fatalf("%s: ColdCacheReadPool = false, want true", tc.proc)
			}
			got := coldCandidateNames(set)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("%s: candidates = %v, want %v", tc.proc, got, tc.want)
			}
			if err := a.EndScopeAt(ctx, tc.testID, 0, at.Add(time.Second)); err != nil {
				t.Fatalf("EndScopeAt(%s): %v", tc.testID, err)
			}
		}
	})
}
