package agent

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	coreAgent "go.keploy.io/server/v3/pkg/agent"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

var stageT0 = time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)

// stageProxy is the part of the proxy scope staging and run-place tests reach,
// over a real MockManager, forwarding as proxy.Proxy does.
type stageProxy struct {
	coreAgent.Proxy
	settledProxy
	mm *proxyPkg.MockManager
}

func (p *stageProxy) SetMocks(_ context.Context, f, u []*models.Mock) error {
	p.mm.SetFilteredMocks(f)
	p.mm.SetUnFilteredMocks(u)
	return nil
}

func (p *stageProxy) SetMocksWithWindow(_ context.Context, f, u []*models.Mock, start, end time.Time) error {
	p.mm.SetMocksWithWindow(f, u, start, end)
	return nil
}

func (p *stageProxy) SetScopeMocks(_ context.Context, f, u []*models.Mock, open bool) error {
	p.mm.SetScopeMocks(f, u, open)
	return nil
}

func (p *stageProxy) ServeExactTest(test string, owned []*models.Mock) error {
	p.mm.ServeExactTest(test, owned)
	return nil
}

func (p *stageProxy) ServeExactPool(key string, names []string) error {
	p.mm.ServeExactPool(key, names)
	return nil
}

func (p *stageProxy) ServeExactWorker(names []string) error {
	p.mm.ServeExactWorker(names)
	return nil
}

func (p *stageProxy) StageExactBackground(rules string) error {
	p.mm.StageExactBackground(rules)
	return nil
}

func (p *stageProxy) ServeExactBackground(rules string, pool, worker []string) error {
	p.mm.ServeExactBackground(rules, pool, worker)
	return nil
}

func (p *stageProxy) ExactTestOutcome() (string, []string, []string, bool) {
	return p.mm.ExactTestOutcome()
}

func (p *stageProxy) ExactTestServed() string { return p.mm.ExactTestServed() }

func (p *stageProxy) GetPersistentConsumed() map[string]models.MockState {
	return p.mm.GetPersistentConsumed()
}

func (p *stageProxy) RefuseWorker(uint32, string)                {}
func (p *stageProxy) SeedRunPlaceWindows(ws []models.TestWindow) { p.mm.SeedRunPlaceWindows(ws) }
func (p *stageProxy) ReachRunTest(test string, open bool)        { p.mm.ReachRunTest(test, open) }
func (p *stageProxy) EndRunSet()                                 { p.mm.EndRunSet() }

func (p *stageProxy) GetMockErrors(context.Context) ([]models.UnmatchedCall, error) {
	return nil, nil
}

func (p *stageProxy) FirstTestWindowStart() time.Time { return p.mm.FirstTestWindowStart() }
func (p *stageProxy) SetMappedUniverse([]string)      {}

// stageMock is a per-test HTTP mock: GET path, answered with its own name.
func stageMock(name, path string, at time.Time) *models.Mock {
	return &models.Mock{
		Version: "api.keploy.io/v1beta1",
		Name:    name,
		Kind:    models.Kind(models.HTTP),
		Spec: models.MockSpec{
			HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://api" + path, ProtoMajor: 1, ProtoMinor: 1},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: name, Header: map[string]string{"Content-Length": "0"}},
			Metadata:         map[string]string{"type": "mocks"},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
	}
}

// answeredAt gives m the answer's time at, written in one write: its one mark.
func answeredAt(m *models.Mock, at time.Time) *models.Mock {
	m.Spec.ResTimestampMock = at
	m.Spec.HTTPResp.Marks = &models.HTTPAnswerMarks{Head: at, Writes: []models.HTTPAnswerWrite{{Offset: len(m.Spec.HTTPResp.Body), TS: at}}}
	return m
}

func stageSessionMock(name, path string) *models.Mock {
	m := stageMock(name, path, stageT0.Add(-time.Minute))
	m.Spec.Metadata = map[string]string{"type": "config"}
	m.TestModeInfo.Lifetime = models.LifetimeSession
	return m
}

// newStageReplay sets up a replay agent over a real MockManager with exact serving.
func newStageReplay(t *testing.T, perTest, session []*models.Mock, table map[string][]string) (*Agent, *stageProxy) {
	t.Helper()
	mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	p := &stageProxy{mm: mm}
	cfg := &config.Config{}
	cfg.Agent.Mode = models.MODE_TEST
	a := New(zap.NewNop(), &countHooks{}, p, nil, nil, cfg)
	ctx := context.Background()
	if err := a.StoreMocks(ctx, perTest, session); err != nil {
		t.Fatal(err)
	}
	if err := a.SetScopeTable(ctx, table); err != nil {
		t.Fatal(err)
	}
	if err := a.UpdateMockParams(ctx, models.MockFilterParams{AfterTime: models.BaseTime, BeforeTime: time.Now()}); err != nil {
		t.Fatal(err)
	}
	return a, p
}

func scopeBegin(t *testing.T, a *Agent, name string) {
	t.Helper()
	if err := a.BeginScope(context.Background(), name, 0); err != nil {
		t.Fatal(err)
	}
}

func scopeEnd(t *testing.T, a *Agent, name string) {
	t.Helper()
	if err := a.EndScope(context.Background(), name, 0); err != nil {
		t.Fatal(err)
	}
}

// recordingProxy records every SetMocksWithWindow and SetScopeMocks call.
type recordingProxy struct {
	coreAgent.Proxy
	windowed [][2][]string
	scoped   [][2][]string
	open     []bool
}

func namesOf(ms []*models.Mock) []string {
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = m.Name
	}
	return out
}

func (p *recordingProxy) SetMocksWithWindow(_ context.Context, f, u []*models.Mock, start, _ time.Time) error {
	p.windowed = append(p.windowed, [2][]string{namesOf(f), namesOf(u)})
	return nil
}

func (p *recordingProxy) SetScopeMocks(_ context.Context, f, u []*models.Mock, open bool) error {
	p.scoped = append(p.scoped, [2][]string{namesOf(f), namesOf(u)})
	p.open = append(p.open, open)
	return nil
}

func (p *recordingProxy) SetMappedUniverse([]string) {}

// exactProxy is a recordingProxy that also serves exactly.
type exactProxy struct {
	recordingProxy
	exactTests []string
	exactPools int
}

func (p *exactProxy) ServeExactTest(test string, _ []*models.Mock) error {
	p.exactTests = append(p.exactTests, test)
	return nil
}

func (p *exactProxy) ServeExactPool(string, []string) error {
	p.exactPools++
	return nil
}

func (p *exactProxy) ExactTestOutcome() (string, []string, []string, bool) {
	return "", nil, nil, false
}
