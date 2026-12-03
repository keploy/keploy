package mock

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/config"
	coreAgent "go.keploy.io/server/v3/pkg/agent"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/agent/routes"
	"go.keploy.io/server/v3/pkg/models"
	agentclient "go.keploy.io/server/v3/pkg/platform/http"
	"go.keploy.io/server/v3/pkg/provenswitch"
	agentSvc "go.keploy.io/server/v3/pkg/service/agent"
	"go.uber.org/zap"
)

func TestChainSeriesExtractsServedChainedSeries(t *testing.T) {
	mp := &models.Mapping{
		Worker: []models.MockEntry{
			{Name: "m1", Rule: "b@11111111", Series: "b/-/1:chain"},
			{Name: "m2", Rule: "b@11111111", Series: "b/-/1:chain"},
			{Name: "m3", Rule: "a@22222222", Series: "a/-/1:chain"},
			{Name: "m4", Rule: "u@33333333", Series: "unserved/-/1:chain"},
			{Name: "m5", Rule: "p@44444444", Series: "plain/-/1"},
			{Name: "m6", Series: "trail/TestA/GET host/path:chain"}, // no Rule -> not a declared chain
		},
	}
	worker := map[string][]string{"o": {"m1", "m2", "m3", "m5", "m6"}}
	require.Equal(t, []string{"a/-/1:chain", "b/-/1:chain"}, chainSeries(mp, worker))
	require.Nil(t, chainSeries(mp, map[string][]string{"o": {"m5", "m6"}}))
	require.Nil(t, chainSeries(nil, worker))
	require.False(t, models.IsChainSeries(":chain"))
	require.False(t, models.IsChainSeries("plain/-/1"))
	require.True(t, models.IsChainSeries("a/-/1:chain"))
}

// startupOnlyProvenPusher implements ProvenTablePusher and
// ProvenTableWithStartupRulesPusher, but NOT ProvenTableWithChainsPusher.
type startupOnlyProvenPusher struct {
	Instrumentation
	pushed bool
}

func (p *startupOnlyProvenPusher) PushProvenTable(context.Context, map[string][]string, map[string][]string, map[string][]string, map[string]string, map[string]string, []models.TestWindow, map[string][]models.GivenValue, map[string][]models.RepeatRead, map[string][]string, []string, map[string][]string, map[string][]models.DeclaredSource, []string, bool) error {
	p.pushed = true
	return nil
}

func (p *startupOnlyProvenPusher) PushProvenTableWithStartupRules(context.Context, map[string][]string, map[string][]string, map[string][]string, map[string]string, map[string]string, []models.TestWindow, map[string][]models.GivenValue, map[string][]models.RepeatRead, map[string][]string, []string, map[string][]string, map[string][]models.DeclaredSource, []string, bool, bool) error {
	p.pushed = true
	return nil
}

func TestPushProvenTableRefusesChainsWithoutChainsPusher(t *testing.T) {
	t0 := time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)
	decoded := []*models.Mock{
		windowMock("a-1", t0, 1, 2),
		windowMock("c-1", t0, 3, 4),
		windowMock("c-2", t0, 5, 6),
	}
	mp := &models.Mapping{
		TestCases: []models.MappedTestCase{
			{ID: "o::TestA", At: t0, Mocks: []models.MockEntry{{Name: "a-1"}}},
		},
		Worker: []models.MockEntry{
			{Name: "c-1", Rule: "touch@11111111", Series: "touch/-/1:chain"},
			{Name: "c-2", Rule: "touch@11111111", Series: "touch/-/1:chain"},
		},
	}
	p := &startupOnlyProvenPusher{}
	svc := &mockService{
		logger:          zap.NewNop(),
		config:          &config.Config{},
		instrumentation: p,
		mappingDB:       scopeTableDB{mapping: mp},
	}
	err := svc.pushProvenTable(context.Background(), "rec", decoded, decoded, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot send chained background series")
	require.False(t, p.pushed, "must refuse before calling fallback pusher")
}

func TestPushScopeTableRefusesChainedSeriesWhenProvenOff(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	t0 := time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)
	decoded := []*models.Mock{
		windowMock("a-1", t0, 1, 2),
		windowMock("c-1", t0, 3, 4),
		windowMock("c-2", t0, 5, 6),
	}
	mp := &models.Mapping{
		TestCases: []models.MappedTestCase{
			{ID: "o::TestA", At: t0, Mocks: []models.MockEntry{{Name: "a-1"}}},
		},
		Worker: []models.MockEntry{
			{Name: "c-1", Rule: "touch@11111111", Series: "touch/-/1:chain"},
			{Name: "c-2", Rule: "touch@11111111", Series: "touch/-/1:chain"},
		},
	}
	p := &scopeTablePusher{}
	svc := &mockService{
		logger:          zap.NewNop(),
		config:          &config.Config{},
		instrumentation: p,
		mappingDB:       scopeTableDB{mapping: mp},
	}
	err := svc.pushScopeTable(context.Background(), "rec", decoded, nil, decoded, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), provenswitch.Env)
	require.Nil(t, p.table, "must refuse before pushing a plain scope table")

	// Control: plain non-chain series still succeeds when KEPLOY_PROVEN is off.
	plainMP := &models.Mapping{
		TestCases: []models.MappedTestCase{
			{ID: "o::TestA", At: t0, Mocks: []models.MockEntry{{Name: "a-1"}}},
		},
		Worker: []models.MockEntry{
			{Name: "c-1", Rule: "plain@11111111", Series: "plain/-/1"},
		},
	}
	svc.mappingDB = scopeTableDB{mapping: plainMP}
	require.NoError(t, svc.pushScopeTable(context.Background(), "rec", decoded, nil, decoded, nil))
}

func TestRuleNotMadeAndNotDueStripChainSuffix(t *testing.T) {
	n := RequiredNotMade{
		Series: "touch/-/1:chain",
		Rule:   "touch@11111111",
		Names:  []string{"c-1", "c-2"},
		Due:    "10s",
	}
	notMade := RuleNotMadeLine(n)
	require.Contains(t, notMade, "background series 1 (c-1, c-2)")
	require.NotContains(t, notMade, "background series 1:chain")
	require.Contains(t, notMade, `"series":"touch/-/1:chain"`)

	notDue := RuleNotDueLine(n, appLife{lived: 2 * time.Second, from: lifeFirstCall})
	require.Contains(t, notDue, "background series 1 (c-1, c-2)")
	require.NotContains(t, notDue, "background series 1:chain")
	require.Contains(t, notDue, `"series":"touch/-/1:chain"`)
}

// e2eChainProxy bridges service/agent.Agent to a real proxy.MockManager for
// the full mappings -> CLI -> HTTP wire -> routes -> agent -> proxy -> parser
// pipeline test.
type e2eChainProxy struct {
	coreAgent.Proxy
	mm *proxyPkg.MockManager
}

func (p *e2eChainProxy) SetMocksWithWindow(_ context.Context, f, u []*models.Mock, start, end time.Time) error {
	p.mm.SetMocksWithWindow(f, u, start, end)
	return nil
}
func (p *e2eChainProxy) SetScopeMocks(_ context.Context, f, u []*models.Mock, open bool) error {
	p.mm.SetScopeMocks(f, u, open)
	return nil
}
func (p *e2eChainProxy) SetMocks(_ context.Context, f, u []*models.Mock) error {
	p.mm.SetFilteredMocks(f)
	p.mm.SetUnFilteredMocks(u)
	return nil
}
func (p *e2eChainProxy) ServeExactPool(key string, names []string) error {
	p.mm.ServeExactPool(key, names)
	return nil
}
func (p *e2eChainProxy) ServeExactPoolAhead(key string, names []string, ahead []*models.Mock) error {
	p.mm.ServeExactPool(key, names, ahead...)
	return nil
}
func (p *e2eChainProxy) ServeExactWorker(names []string) error {
	p.mm.ServeExactWorker(names)
	return nil
}
func (p *e2eChainProxy) ServeExactWorkerSkipped(names, skipped []string) error {
	p.mm.ServeExactWorkerSkipped(names, skipped)
	return nil
}
func (p *e2eChainProxy) StageExactBackground(rules string) error {
	p.mm.StageExactBackground(rules)
	return nil
}
func (p *e2eChainProxy) SeedBackgroundRecordings(recs []models.BackgroundRecording) {
	p.mm.SeedBackgroundRecordings(recs)
}
func (p *e2eChainProxy) RestartExactKey(key string, names []string) error {
	p.mm.RestartExactKey(key, names)
	return nil
}
func (p *e2eChainProxy) ServeExactTest(test string, mocks []*models.Mock) error {
	p.mm.ServeExactTest(test, mocks)
	return nil
}
func (p *e2eChainProxy) ExactTestOutcome() (string, []string, []string, bool) {
	return p.mm.ExactTestOutcome()
}
func (p *e2eChainProxy) ExactTestServed() string { return p.mm.ExactTestServed() }
func (p *e2eChainProxy) ExactTestInstalled(test string) (uint64, uint64, bool) {
	return p.mm.ExactTestInstalled(test)
}
func (p *e2eChainProxy) ResetStatefulCursors()           { p.mm.ResetStatefulCursors() }
func (p *e2eChainProxy) ContinueTestErrorCapture()       {}
func (p *e2eChainProxy) WithdrawTestErrorCapture()       {}
func (p *e2eChainProxy) SetWorkerScope(uint32, []string) {}
func (p *e2eChainProxy) ClearWorkerScope(uint32)         {}
func (p *e2eChainProxy) ClearAllWorkerScopes()           {}
func (p *e2eChainProxy) SetMappedUniverse([]string)      {}
func (p *e2eChainProxy) SetPoolNames(names []string) error {
	p.mm.SetPoolNames(names)
	return nil
}
func (p *e2eChainProxy) SetPoolOwners(owners map[string]string) error {
	p.mm.SetPoolOwners(owners)
	return nil
}
func (p *e2eChainProxy) SetPoolTests(table map[string][]string) error {
	p.mm.SetPoolTests(table)
	return nil
}
func (p *e2eChainProxy) SetPoolTrails(trails map[string]string) error {
	p.mm.SetPoolTrails(trails)
	return nil
}
func (p *e2eChainProxy) SeedRecordedWindows(ws []models.TestWindow) {
	p.mm.SeedRecordedWindows(ws)
}
func (p *e2eChainProxy) SeedRunPlaceWindows(ws []models.TestWindow) {
	p.mm.SeedRunPlaceWindows(ws)
}
func (p *e2eChainProxy) SetPoolSeries(s map[string][]string) error {
	p.mm.SetPoolSeries(s)
	return nil
}
func (p *e2eChainProxy) SetPoolOnce(once []string) error {
	p.mm.SetPoolOnce(once)
	return nil
}
func (p *e2eChainProxy) SetPoolChains(chains []string) error {
	p.mm.SetPoolChains(chains)
	return nil
}
func (p *e2eChainProxy) SetPoolSources(s map[string][]models.DeclaredSource) error {
	p.mm.SetPoolSources(s)
	return nil
}
func (p *e2eChainProxy) SetPoolTimeForm(on bool) error {
	p.mm.SetPoolTimeForm(on)
	return nil
}
func (p *e2eChainProxy) ServeExactBackground(rules string, startup, worker []string) error {
	p.mm.ServeExactBackground(rules, startup, worker)
	return nil
}
func (p *e2eChainProxy) RefuseWorker(uint32, string)         {}
func (p *e2eChainProxy) ReachRunTest(test string, open bool) { p.mm.ReachRunTest(test, open) }
func (p *e2eChainProxy) EndRunSet()                          { p.mm.EndRunSet() }
func (p *e2eChainProxy) GetPersistentConsumed() map[string]models.MockState {
	return p.mm.GetPersistentConsumed()
}
func (p *e2eChainProxy) GetMockErrors(context.Context) ([]models.UnmatchedCall, error) {
	return nil, nil
}

func e2eHTTPMock(name string, at time.Time, method, path, body string) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "Http"},
			HTTPReq: &models.HTTPReq{
				Method:     models.Method(method),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://deps" + path,
				Header:     map[string]string{"Host": "deps"},
			},
			HTTPResp: &models.HTTPResp{
				StatusCode:    200,
				StatusMessage: "OK",
				ProtoMajor:    1,
				ProtoMinor:    1,
				Header:        map[string]string{"Content-Type": "application/json", "Content-Length": strconv.Itoa(len(body))},
				Body:          body,
			},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(10 * time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime: models.LifetimeSession,
			Consume:  models.ConsumeCursorSaturate,
		},
	}
}

// End-to-end pipeline test across mappings -> mockService.pushProvenTable ->
// AgentClient.PushProvenTableWithChains -> HTTP /agent/scope/table ->
// routes.HandleScopeTable -> agent.Agent -> proxy.MockManager -> HTTP parser,
// exercising both a single-tick repeatable chain (touch/-/1:chain) and a
// multi-tick once-head + repeatable-tail chain (multi/-/1 + multi/-/2:chain).
func TestChainSeriesEndToEndPipeline(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	t0 := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }

	// Single-tick repeatable chain (touch/-/1:chain): s1 -> s2.
	s1 := e2eHTTPMock("s1", at(2), "GET", "/v1/single/id", `{"single":"id"}`)
	s2 := e2eHTTPMock("s2", at(3), "GET", "/v1/single/data", `{"single":"v1"}`)

	// Multi-tick: tick 0 is once (m1a -> m1b), tick 1 is repeatable chain (m2a -> m2b).
	m1a := e2eHTTPMock("m1a", at(4), "GET", "/v1/multi/id", `{"multi":"tick0-id"}`)
	m1b := e2eHTTPMock("m1b", at(5), "GET", "/v1/multi/data", `{"multi":"tick0-data"}`)
	m2a := e2eHTTPMock("m2a", at(6), "GET", "/v1/multi/id", `{"multi":"tick1-id"}`)
	m2b := e2eHTTPMock("m2b", at(7), "GET", "/v1/multi/data", `{"multi":"tick1-data"}`)

	// TestAlpha owns a different answer for /v1/single/data, proving chain
	// followers steer ahead of the open test without stealing the test's own.
	alphaOwn := e2eHTTPMock("alpha-own", at(11), "GET", "/v1/single/data", `{"single":"alpha-own"}`)
	betaOwn := e2eHTTPMock("beta-own", at(21), "GET", "/v1/single/data", `{"single":"beta-own"}`)

	allMocks := []*models.Mock{s1, s2, m1a, m1b, m2a, m2b, alphaOwn, betaOwn}

	mp := &models.Mapping{
		TestCases: []models.MappedTestCase{
			{ID: "o::TestAlpha", At: at(10), Mocks: []models.MockEntry{{Name: "alpha-own"}}},
			{ID: "o::TestBeta", At: at(20), Mocks: []models.MockEntry{{Name: "beta-own"}}},
		},
		Worker: []models.MockEntry{
			{Name: "s1", Rule: "touch@11111111", Series: "touch/-/1:chain", Optional: true},
			{Name: "s2", Rule: "touch@11111111", Series: "touch/-/1:chain", Optional: true},
			{Name: "m1a", Rule: "multi@22222222", Series: "multi/-/1", Once: true},
			{Name: "m1b", Rule: "multi@22222222", Series: "multi/-/1", Once: true},
			{Name: "m2a", Rule: "multi@22222222", Series: "multi/-/2:chain", Optional: true},
			{Name: "m2b", Rule: "multi@22222222", Series: "multi/-/2:chain", Optional: true},
		},
	}

	lg := zap.NewNop()
	mm := proxyPkg.NewMockManager(nil, nil, lg)
	t.Cleanup(mm.Close)
	ep := &e2eChainProxy{mm: mm}

	agConf := config.New()
	agConf.InDocker = false
	agConf.Agent.Mode = models.MODE_TEST
	ag := agentSvc.New(lg, nil, ep, nil, nil, agConf)
	require.NoError(t, ag.StoreMocks(context.Background(), nil, allMocks))

	r := chi.NewRouter()
	routes.DefaultRoutes{}.New(r, ag, lg)
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)

	cliConf := config.New()
	cliConf.Agent.AgentURI = srv.URL + "/agent"
	client := agentclient.New(lg, nil, cliConf)

	svc := &mockService{
		logger:          lg,
		config:          cliConf,
		instrumentation: client,
		mappingDB:       scopeTableDB{mapping: mp},
	}
	require.NoError(t, svc.pushProvenTable(context.Background(), "rec", allMocks, allMocks, nil))

	// Open a live HTTP parser connection against the staged MockManager.
	sendReq := func(t *testing.T, conn net.Conn, br *bufio.Reader, path string) (int, string) {
		t.Helper()
		_, err := conn.Write([]byte("GET " + path + " HTTP/1.1\r\nHost: deps\r\n\r\n"))
		require.NoError(t, err)
		resp, err := http.ReadResponse(br, nil)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, string(b)
	}

	openConn := func(t *testing.T) (net.Conn, *bufio.Reader) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		app, agentEnd := net.Pipe()
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = httpint.New(lg).MockOutgoing(ctx, agentEnd, &models.ConditionalDstCfg{}, mm, models.OutgoingOptions{})
			_ = agentEnd.Close()
		}()
		t.Cleanup(func() {
			_ = app.Close()
			cancel()
			<-done
		})
		return app, bufio.NewReader(app)
	}

	// Verify the HTTP wire push installed repeatable chain links (and kept
	// multi-tick tick 0 single-use once) on MockManager without any manual setup.
	lS1, okS1 := mm.OnceLink("s1")
	require.True(t, okS1 && lS1.First && lS1.Repeatable && lS1.Next == "s2", "s1 link = (%+v, %v)", lS1, okS1)
	lM1, okM1 := mm.OnceLink("m1a")
	require.True(t, okM1 && lM1.First && !lM1.Repeatable && lM1.Next == "m1b", "m1a link = (%+v, %v)", lM1, okM1)
	lM2, okM2 := mm.OnceLink("m2a")
	require.True(t, okM2 && lM2.First && lM2.Repeatable && lM2.Next == "m2b", "m2a link = (%+v, %v)", lM2, okM2)

	// Stage TestAlpha on the wire-configured MockManager.
	mm.ServeExactTest("o::TestAlpha", []*models.Mock{alphaOwn})
	// Direct follower without step 1 must NOT steal s2 (it answers alpha-own once, then misses).
	appDirect, brDirect := openConn(t)
	code, body := sendReq(t, appDirect, brDirect, "/v1/single/data")
	require.Equal(t, 200, code)
	require.Equal(t, `{"single":"alpha-own"}`, body)
	code, _ = sendReq(t, appDirect, brDirect, "/v1/single/data")
	require.Equal(t, 502, code)

	// Single-tick repeatable chain works in TestAlpha (fresh connection after the 502 miss).
	appA, brA := openConn(t)
	var got []string
	for _, p := range []string{"/v1/single/id", "/v1/single/data"} {
		c, b := sendReq(t, appA, brA, p)
		require.Equal(t, 200, c)
		got = append(got, b)
	}
	require.True(t, slices.Equal(got, []string{`{"single":"id"}`, `{"single":"v1"}`}), "got %v", got)

	// Multi-tick tick 0 (once) answers first, then tick 1 (repeatable) answers on invocation #2.
	var multi1 []string
	for _, p := range []string{"/v1/multi/id", "/v1/multi/data"} {
		c, b := sendReq(t, appA, brA, p)
		require.Equal(t, 200, c)
		multi1 = append(multi1, b)
	}
	require.Equal(t, []string{`{"multi":"tick0-id"}`, `{"multi":"tick0-data"}`}, multi1)
	mm.ServeExactPool(models.PoolKeyNone, nil)

	// Stage TestBeta: single-tick repeats, multi-tick repeats tick 1, and beta-own stays intact.
	mm.ServeExactTest("o::TestBeta", []*models.Mock{betaOwn})
	appB, brB := openConn(t)
	var betaSingle []string
	for _, p := range []string{"/v1/single/id", "/v1/single/data", "/v1/single/data"} {
		c, b := sendReq(t, appB, brB, p)
		require.Equal(t, 200, c)
		betaSingle = append(betaSingle, b)
	}
	require.Equal(t, []string{`{"single":"id"}`, `{"single":"v1"}`, `{"single":"beta-own"}`}, betaSingle)

	for inv := 0; inv < 2; inv++ {
		var multiRep []string
		for _, p := range []string{"/v1/multi/id", "/v1/multi/data"} {
			c, b := sendReq(t, appB, brB, p)
			require.Equal(t, 200, c)
			multiRep = append(multiRep, b)
		}
		require.Equal(t, []string{`{"multi":"tick1-id"}`, `{"multi":"tick1-data"}`}, multiRep, "multi-tick repeat #%d", inv+1)
	}
	mm.ServeExactPool(models.PoolKeyNone, nil)
}
