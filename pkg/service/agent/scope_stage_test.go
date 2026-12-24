package agent

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	coreAgent "go.keploy.io/server/v3/pkg/agent"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// These tests run `keploy mock replay` with the proven switch off as a test
// harness without a worker pid drives it (POST /agent/scope/begin|end
// {"name":...}): the agent's StoreMocks, SetScopeTable and set staging, then
// BeginScope/EndScope with pid 0, against a real MockManager, with the real
// HTTP parser answering the application's calls.

var stageT0 = time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)

// stageProxy is the part of the proxy the scope staging reaches, over a real
// MockManager, forwarding as proxy.Proxy does.
type stageProxy struct {
	coreAgent.Proxy
	mm *proxyPkg.MockManager
}

func (p *stageProxy) SetMocksWithWindow(_ context.Context, f, u []*models.Mock, start, end time.Time) error {
	p.mm.SetMocksWithWindow(f, u, start, end)
	return nil
}

func (p *stageProxy) SetScopeMocks(_ context.Context, f, u []*models.Mock, open bool) error {
	p.mm.SetScopeMocks(f, u, open)
	return nil
}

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
// It is classified per-test as a "mocks"-tagged mock is with
// KEPLOY_STRICT_MOCK_WINDOW set (with the default settings the lax rule files
// HTTP data mocks in the reusable tier, which a test's mapping does not
// narrow; models.Mock.DeriveLifetime). The HTTP parser stands in for any
// parser that reads the per-test and reusable tiers.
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

// newStageReplay is `keploy mock replay` up to the release of the app
// (pkg/service/mock/replay.go steps 4-6): the mocks stored, the per-test
// table, and the set staged.
func newStageReplay(t *testing.T, perTest, session []*models.Mock, table map[string][]string) (*Agent, *stageProxy) {
	t.Helper()
	t.Setenv("KEPLOY_PROVEN", "")
	mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	p := &stageProxy{mm: mm}
	cfg := &config.Config{}
	cfg.Agent.Mode = models.MODE_TEST
	a := New(zap.NewNop(), nil, p, nil, nil, cfg)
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

// callHTTP sends GET path through the real HTTP parser. It returns the
// recording that answered it, or "" when none did, and whether the parser
// handed the proxy a miss to report (with the switch off the proxy reports
// what MockOutgoing returns as models.ErrNoMockMatched).
func callHTTP(t *testing.T, mm *proxyPkg.MockManager, path string) (string, bool) {
	t.Helper()
	app, agentEnd := net.Pipe()
	// No deadline: a hang is the test binary's -timeout to report.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	returned := make(chan error, 1)
	go func() {
		returned <- httpparser.New(zap.NewNop()).MockOutgoing(ctx, agentEnd, &models.ConditionalDstCfg{}, mm, models.OutgoingOptions{})
		_ = agentEnd.Close()
	}()
	if _, err := app.Write([]byte("GET " + path + " HTTP/1.1\r\nHost: api\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	answer := ""
	if resp, err := http.ReadResponse(bufio.NewReader(app), nil); err == nil {
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			answer = string(body)
		}
	}
	_ = app.Close()
	return answer, errors.Is(<-returned, models.ErrNoMockMatched)
}

// answer is the recording that answered GET path, or "" when the call
// missed.
func answer(t *testing.T, mm *proxyPkg.MockManager, path string) string {
	t.Helper()
	got, missed := callHTTP(t, mm, path)
	if missed {
		return ""
	}
	return got
}

// expectMiss fails the test unless GET path misses and the miss is reported.
func expectMiss(t *testing.T, mm *proxyPkg.MockManager, path, what string) {
	t.Helper()
	got, missed := callHTTP(t, mm, path)
	if got != "" || !missed {
		t.Fatalf("%s: answered by %q, miss reported %v; want a reported miss", what, got, missed)
	}
}

// readable is every mock name a parser can read now, in any tier.
func readable(t *testing.T, mm *proxyPkg.MockManager) []string {
	t.Helper()
	seen := map[string]struct{}{}
	for _, read := range []func() ([]*models.Mock, error){mm.GetPerTestMocksInWindow, mm.GetSessionMocks, mm.GetUnFilteredMocks, mm.GetStartupMocks} {
		ms, err := read()
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range ms {
			seen[m.Name] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func hasName(names []string, name string) bool {
	for _, n := range names {
		if n == name {
			return true
		}
	}
	return false
}

// twoTests is a set where TestA and TestB each recorded GET /q, with
// different answers, a poller's GET /poll was recorded between them (in no
// test), and a config call is reusable.
func twoTests(t *testing.T) (*Agent, *stageProxy) {
	return newStageReplay(t,
		[]*models.Mock{
			stageMock("mock-a", "/q", stageT0),
			stageMock("mock-poll", "/poll", stageT0.Add(time.Second)),
			stageMock("mock-b", "/q", stageT0.Add(3*time.Second)),
		},
		[]*models.Mock{stageSessionMock("cfg", "/cfg")},
		map[string][]string{"TestA": {"mock-a"}, "TestB": {"mock-b"}})
}

// A test begun without a worker pid opens a test window over its own mocks:
// tier-aware parsers (Postgres v3, Mongo v2) route its calls to the test's own
// tier and report a miss as one inside a test. Before the fix the begin
// re-staged the pool at BaseTime, which opens no window, so they answered from
// the startup tier a connection had indexed earlier: another test's recording,
// with no miss.
func TestScopeBeginOpensTheTestsWindow(t *testing.T) {
	a, p := twoTests(t)
	scopeBegin(t, a, "TestB")
	if snap := p.mm.WindowSnapshot(); !snap.Active || !snap.FirstTestFired {
		t.Fatalf("TestB's begin left the window %+v; want a test window open, so its calls are routed to its own tier", snap)
	}
	per, _ := p.mm.GetPerTestMocksInWindow()
	if got := namesOf(per); len(got) != 1 || got[0] != "mock-b" {
		t.Fatalf("TestB's tier holds %v; want its own mock only, [mock-b]", got)
	}
	for _, other := range []string{"mock-a", "mock-poll"} {
		if hasName(readable(t, p.mm), other) {
			t.Fatalf("%s, not TestB's, is readable during TestB: %v", other, readable(t, p.mm))
		}
	}
	if got := answer(t, p.mm, "/q"); got != "mock-b" {
		t.Fatalf("TestB's GET /q was answered by %q, want its own recording mock-b", got)
	}
	scopeEnd(t, a, "TestB")
	if snap := p.mm.WindowSnapshot(); snap.Active || snap.FirstTestFired {
		t.Fatalf("TestB's end left the window %+v; want it closed, with calls between tests routed as before the first test", snap)
	}
}

// A scope's begin stages the test's own recording, which its mapping names
// (ExactMapping), with a staging call's window (models.BaseTime to now), no
// test's. A poll placed at its answer (models.PlaceOf) is staged for the test
// whose mapping names it alone: before, every one of the recording was
// staged as each test's own, the later tests' among them.
func TestScopeBeginStagesAPollPlacedAtItsAnswerOnlyForTheTestItsMappingNames(t *testing.T) {
	t.Cleanup(models.RegisterAnswerPlaced(models.HTTP, func(m *models.Mock) bool { return m.Spec.Metadata["poll"] == "yes" }))
	poll := func(name string, req, res time.Duration) *models.Mock {
		m := stageMock(name, "/poll", stageT0.Add(req))
		m.Spec.Metadata["poll"] = "yes"
		m.Spec.ResTimestampMock = stageT0.Add(res)
		return m
	}
	a, p := newStageReplay(t,
		[]*models.Mock{
			stageMock("mock-a", "/q", stageT0),
			poll("poll-a", 10*time.Millisecond, 2*time.Second),
			stageMock("mock-b", "/q", stageT0.Add(3*time.Second)),
			poll("poll-b", 3010*time.Millisecond, 4*time.Second),
		},
		[]*models.Mock{stageSessionMock("cfg", "/cfg")},
		map[string][]string{"TestA": {"mock-a", "poll-a"}, "TestB": {"mock-b", "poll-b"}})
	for _, tc := range []struct {
		test string
		want []string
	}{{"TestA", []string{"mock-a", "poll-a"}}, {"TestB", []string{"mock-b", "poll-b"}}} {
		scopeBegin(t, a, tc.test)
		per, err := p.mm.GetPerTestMocksInWindow()
		if err != nil {
			t.Fatal(err)
		}
		got := namesOf(per)
		sort.Strings(got)
		if !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("%s's tier holds %v; want its own recording, %v", tc.test, got, tc.want)
		}
		scopeEnd(t, a, tc.test)
	}
}

// A call in a test whose only recording was made outside every test (a
// background poller recorded between tests) misses in the test, and the miss
// is reported; between tests it is answered, as the whole pool is served
// there. No call in a test is answered with a recording the test did not
// make. This pins behaviour that already held for this HTTP parser, which
// reads its tiers live (it passes before the fix); the tier-aware parsers'
// regressions (Postgres v3, Mongo v2) are tested in keploy/integrations.
func TestScopeCallRecordedOutsideEveryTestMissesInATest(t *testing.T) {
	a, p := twoTests(t)
	scopeBegin(t, a, "TestA")
	expectMiss(t, p.mm, "/poll", "the poller's GET /poll during TestA")
	scopeEnd(t, a, "TestA")
	if got := answer(t, p.mm, "/poll"); got != "mock-poll" {
		t.Fatalf("the poller's GET /poll between tests was answered by %q, want mock-poll", got)
	}
}

// A test's extra call misses, reported in the test, instead of taking the
// next test's recording, and the next test is then served its own. Like the
// test above, this pins behaviour the HTTP parser already had; Postgres v3's
// regression (PG2) is tested in keploy/integrations.
func TestScopeExtraCallMissesInItsTest(t *testing.T) {
	a, p := twoTests(t)
	scopeBegin(t, a, "TestA")
	if got := answer(t, p.mm, "/q"); got != "mock-a" {
		t.Fatalf("TestA's GET /q was answered by %q, want mock-a", got)
	}
	expectMiss(t, p.mm, "/q", "TestA's extra GET /q")
	scopeEnd(t, a, "TestA")
	scopeBegin(t, a, "TestB")
	if got := answer(t, p.mm, "/q"); got != "mock-b" {
		t.Fatalf("TestB's GET /q was answered by %q, want mock-b", got)
	}
}

// A test's end does not re-arm what the test consumed. Before the fix the end
// re-staged the whole stored pool, so a call after the end (a background job,
// or the next test's setup before its begin) took the consumed recording
// again.
func TestScopeEndDoesNotReArmAConsumedMock(t *testing.T) {
	a, p := newStageReplay(t,
		[]*models.Mock{stageMock("mock-a", "/q", stageT0)},
		nil,
		map[string][]string{"TestA": {"mock-a"}})
	scopeBegin(t, a, "TestA")
	if got := answer(t, p.mm, "/q"); got != "mock-a" {
		t.Fatalf("TestA's GET /q was answered by %q, want mock-a", got)
	}
	scopeEnd(t, a, "TestA")
	expectMiss(t, p.mm, "/q", "a GET /q after TestA's end, whose only recording TestA consumed")
}

// A parser that records its consume by MarkMockAsUsed (Postgres v3 consumes in
// its own index) consumes a test's mapped mock as surely: it is not re-armed
// by the test's end either.
func TestScopeEndDoesNotReArmAMappedMockServedOnce(t *testing.T) {
	a, p := twoTests(t)
	scopeBegin(t, a, "TestA")
	per, _ := p.mm.GetPerTestMocksInWindow()
	for _, m := range per {
		if m.Name == "mock-a" {
			p.mm.MarkMockAsUsed(*m)
		}
	}
	scopeEnd(t, a, "TestA")
	if hasName(readable(t, p.mm), "mock-a") {
		t.Fatalf("TestA's served recording is back after its end: %v", readable(t, p.mm))
	}
	// What no test consumed stays, as between tests always served it.
	for _, want := range []string{"mock-b", "mock-poll", "cfg"} {
		if !hasName(readable(t, p.mm), want) {
			t.Fatalf("%s is gone after TestA's end: %v", want, readable(t, p.mm))
		}
	}
}

// Between tests the pool is served as it always was: a recording of no test
// consumed between tests is served again after the next test, as a BaseTime
// staging re-arms its startup tier.
func TestScopeBetweenTestsServesTheMocksOfNoTestAsBefore(t *testing.T) {
	a, p := twoTests(t)
	for _, test := range []string{"TestA", "TestB"} {
		scopeBegin(t, a, test)
		scopeEnd(t, a, test)
		if got := answer(t, p.mm, "/poll"); got != "mock-poll" {
			t.Fatalf("GET /poll after %s was answered by %q, want mock-poll", test, got)
		}
	}
}

// A test's mapped mock served before its test ran (at startup, or between
// tests) is served between tests as it always was: only what a test served
// is left out of the pool after it. Its own test is staged it afresh.
func TestScopeBetweenTestsKeepsWhatWasServedOutsideATest(t *testing.T) {
	a, p := newStageReplay(t,
		[]*models.Mock{
			stageMock("mock-a", "/a", stageT0),
			stageMock("mock-b", "/b", stageT0.Add(3*time.Second)),
			stageMock("mock-b2", "/b", stageT0.Add(4*time.Second)),
		},
		nil,
		map[string][]string{"TestA": {"mock-a"}, "TestB": {"mock-b", "mock-b2"}})
	if got := answer(t, p.mm, "/b"); got != "mock-b" {
		t.Fatalf("GET /b at startup was answered by %q, want mock-b", got)
	}
	scopeBegin(t, a, "TestA")
	scopeEnd(t, a, "TestA")
	if got := answer(t, p.mm, "/b"); got != "mock-b" {
		t.Fatalf("GET /b between tests was answered by %q, want mock-b, served again after the staging as it always was", got)
	}
	scopeBegin(t, a, "TestB")
	if got := answer(t, p.mm, "/b"); got != "mock-b" {
		t.Fatalf("TestB's GET /b was answered by %q, want its first recording mock-b, staged afresh", got)
	}
}

// A test recorded with no call is served no other test's recording: it gets a
// test window over no per-test mock of its own, so its call misses, and the
// miss is reported. Before the fix its begin left the whole pool armed with no
// window, and another test's recording answered it.
func TestScopeTestRecordedWithNoCallIsServedNoOtherTestsRecording(t *testing.T) {
	a, p := newStageReplay(t,
		[]*models.Mock{stageMock("mock-a", "/q", stageT0)},
		[]*models.Mock{stageSessionMock("cfg", "/cfg")},
		map[string][]string{"TestA": {"mock-a"}, "TestC": {}})
	scopeBegin(t, a, "TestC")
	if snap := p.mm.WindowSnapshot(); !snap.Active || !snap.FirstTestFired {
		t.Fatalf("TestC's begin left the window %+v; want a test window open", snap)
	}
	expectMiss(t, p.mm, "/q", "TestC's GET /q, whose only recording is TestA's")
	if got := answer(t, p.mm, "/cfg"); got != "cfg" {
		t.Fatalf("TestC's GET /cfg was answered by %q, want the reusable cfg", got)
	}
	scopeEnd(t, a, "TestC")
	if got := answer(t, p.mm, "/q"); got != "mock-a" {
		t.Fatalf("GET /q between tests was answered by %q, want mock-a", got)
	}
}

// Each run of a test is served its whole recording: a test run again (a retry,
// go test -count=2) is staged its own mocks afresh.
func TestScopeRerunIsServedItsRecordingAgain(t *testing.T) {
	a, p := twoTests(t)
	for run := 1; run <= 2; run++ {
		scopeBegin(t, a, "TestA")
		if got := answer(t, p.mm, "/q"); got != "mock-a" {
			t.Fatalf("run %d of TestA: GET /q was answered by %q, want mock-a", run, got)
		}
		scopeEnd(t, a, "TestA")
	}
}

// recordingProxy records what each staging hands the proxy.
type recordingProxy struct {
	coreAgent.Proxy
	windowed [][2][]string
	scoped   [][2][]string
	opens    []bool
	starts   []time.Time
}

func namesOf(ms []*models.Mock) []string {
	out := make([]string, 0, len(ms))
	for _, m := range ms {
		out = append(out, m.Name)
	}
	return out
}

func (p *recordingProxy) SetMocksWithWindow(_ context.Context, f, u []*models.Mock, start, _ time.Time) error {
	p.windowed = append(p.windowed, [2][]string{namesOf(f), namesOf(u)})
	p.starts = append(p.starts, start)
	return nil
}

func (p *recordingProxy) SetScopeMocks(_ context.Context, f, u []*models.Mock, open bool) error {
	p.scoped = append(p.scoped, [2][]string{namesOf(f), namesOf(u)})
	p.opens = append(p.opens, open)
	return nil
}

func (p *recordingProxy) SetMappedUniverse([]string) {}

// A test's end hands the proxy exactly the pool the end staged before the
// fix, the set's whole pool in the same order: what the tests served is left
// out by the proxy (MockManager.SetScopeMocks), not by the agent.
func TestScopeEndStagesThePoolTheEndAlwaysStaged(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")
	p := &recordingProxy{}
	cfg := &config.Config{}
	cfg.Agent.Mode = models.MODE_TEST
	a := New(zap.NewNop(), nil, p, nil, nil, cfg)
	ctx := context.Background()
	perTest := []*models.Mock{
		stageMock("mock-b", "/q", stageT0.Add(3*time.Second)),
		stageMock("mock-a", "/q", stageT0),
		stageMock("mock-poll", "/poll", stageT0.Add(time.Second)),
	}
	if err := a.StoreMocks(ctx, perTest, []*models.Mock{stageSessionMock("cfg", "/cfg")}); err != nil {
		t.Fatal(err)
	}
	if err := a.SetScopeTable(ctx, map[string][]string{"TestA": {"mock-a"}}); err != nil {
		t.Fatal(err)
	}
	if err := a.UpdateMockParams(ctx, models.MockFilterParams{AfterTime: models.BaseTime, BeforeTime: time.Now()}); err != nil {
		t.Fatal(err)
	}
	scopeEnd(t, a, "TestA")
	if len(p.windowed) != 1 || len(p.scoped) != 1 || p.opens[0] {
		t.Fatalf("stagings: windowed %v, scoped %v (open %v); want the set's staging, then one closing scope staging", p.windowed, p.scoped, p.opens)
	}
	if got, want := p.scoped[0], p.windowed[0]; len(got[0]) != len(want[0]) || len(got[1]) != len(want[1]) {
		t.Fatalf("the end staged %v, want what the set's BaseTime staging staged, %v", got, want)
	} else {
		for tier := range got {
			for i := range got[tier] {
				if got[tier][i] != want[tier][i] {
					t.Fatalf("the end staged %v, want what the set's BaseTime staging staged, %v", got, want)
				}
			}
		}
	}
}

// A proxy that cannot stage a scope is staged with the BaseTime sentinel, as
// it always was: the test's mapped mocks only, or none for a test recorded
// with no call.
func TestScopeWithoutAScopeStagerIsStagedAsBefore(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")
	rp := &legacyProxy{}
	cfg := &config.Config{}
	cfg.Agent.Mode = models.MODE_TEST
	a := New(zap.NewNop(), nil, rp, nil, nil, cfg)
	ctx := context.Background()
	if err := a.StoreMocks(ctx, []*models.Mock{stageMock("mock-a", "/q", stageT0), stageMock("mock-poll", "/poll", stageT0.Add(time.Second))}, nil); err != nil {
		t.Fatal(err)
	}
	if err := a.SetScopeTable(ctx, map[string][]string{"TestA": {"mock-a"}, "TestC": {}}); err != nil {
		t.Fatal(err)
	}
	scopeBegin(t, a, "TestA")
	scopeEnd(t, a, "TestA")
	scopeBegin(t, a, "TestC")
	if len(rp.starts) != 3 || !rp.starts[0].Equal(models.BaseTime) || !rp.starts[1].Equal(models.BaseTime) || !rp.starts[2].Equal(models.BaseTime) {
		t.Fatalf("stagings started at %v; want three BaseTime stagings", rp.starts)
	}
	if got := rp.windowed[0][0]; len(got) != 1 || got[0] != "mock-a" {
		t.Fatalf("the begin staged %v; want the test's mapped mocks only, as before", got)
	}
	// A test recorded with no call is staged no per-test mock: before the fix
	// its begin left the whole pool armed.
	if got := rp.windowed[2][0]; len(got) != 0 {
		t.Fatalf("TestC's begin staged %v; want no per-test mock", got)
	}
}

// workerProxy records what a worker-scoped (pid>0) begin and end ask of the
// proxy, besides the stagings.
type workerProxy struct {
	recordingProxy
	workerScopes map[uint32][]string
	cleared      []uint32
	// refused is why each worker's reads are refused (RefuseWorker).
	refused map[uint32]string
}

func (p *workerProxy) RefuseWorker(pid uint32, why string) {
	if p.refused == nil {
		p.refused = map[uint32]string{}
	}
	p.refused[pid] = why
}

func (p *workerProxy) SetWorkerScope(pid uint32, names []string) {
	if p.workerScopes == nil {
		p.workerScopes = map[uint32][]string{}
	}
	p.workerScopes[pid] = names
}

func (p *workerProxy) ClearWorkerScope(pid uint32) { p.cleared = append(p.cleared, pid) }

// A worker that reports its pid, in a run with the suite mark or an app-start mark,
// is scoped on its own view, with the switch off as before: its begin and end
// stage nothing on the global pool, whether its test recorded calls or none.
// (Without the marks its begin is refused:
// TestAPidBeginWithoutMarksIsRefusedAndFailsTheTest.)
func TestScopeWorkerScopeStagesNothingGlobal(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")
	marked(t, "TestA", "TestC")
	p := &workerProxy{}
	cfg := &config.Config{}
	cfg.Agent.Mode = models.MODE_TEST
	a := New(zap.NewNop(), nil, p, nil, nil, cfg)
	ctx := context.Background()
	if err := a.StoreMocks(ctx, []*models.Mock{stageMock("mock-a", "/q", stageT0)}, nil); err != nil {
		t.Fatal(err)
	}
	if err := a.SetScopeTable(ctx, map[string][]string{"TestA": {"mock-a"}, "TestC": {}}); err != nil {
		t.Fatal(err)
	}
	for _, test := range []string{"TestA", "TestC"} {
		if err := a.BeginScope(ctx, test, 4242); err != nil {
			t.Fatal(err)
		}
		if err := a.EndScope(ctx, test, 4242); err != nil {
			t.Fatal(err)
		}
	}
	if len(p.scoped) != 0 || len(p.windowed) != 0 {
		t.Fatalf("a worker's begins and ends staged scopes %v and windows %v on the global pool; want none", p.scoped, p.windowed)
	}
	if got := p.workerScopes[4242]; len(got) != 1 || got[0] != "mock-a" {
		t.Fatalf("the worker was scoped to %v, want TestA's [mock-a]", p.workerScopes)
	}
	if len(p.cleared) != 2 {
		t.Fatalf("the worker's view was cleared %d times, want once per end", len(p.cleared))
	}
}

// legacyProxy stages through WindowedProxy only.
type legacyProxy struct {
	coreAgent.Proxy
	windowed [][2][]string
	starts   []time.Time
}

func (p *legacyProxy) SetMocksWithWindow(_ context.Context, f, u []*models.Mock, start, _ time.Time) error {
	p.windowed = append(p.windowed, [2][]string{namesOf(f), namesOf(u)})
	p.starts = append(p.starts, start)
	return nil
}

func (p *legacyProxy) SetMappedUniverse([]string) {}

// exactProxy is a recordingProxy that also serves exactly, as the proven
// switch's begins and ends ask of the proxy.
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

// Under the proven switch a begin and an end are served exactly, as they are
// without this change: the scope staging is the switch-off path only.
func TestScopeStagingIsSwitchOffOnly(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	p := &exactProxy{}
	cfg := &config.Config{}
	cfg.Agent.Mode = models.MODE_TEST
	a := New(zap.NewNop(), nil, p, nil, nil, cfg)
	ctx := context.Background()
	if err := a.StoreMocks(ctx, []*models.Mock{stageMock("mock-a", "/q", stageT0)}, nil); err != nil {
		t.Fatal(err)
	}
	if err := a.SetScopeTable(ctx, map[string][]string{"TestA": {"mock-a"}}); err != nil {
		t.Fatal(err)
	}
	if err := a.BeginScope(ctx, "TestA", 0); err != nil {
		t.Fatal(err)
	}
	pools := p.exactPools
	if err := a.EndScope(ctx, "TestA", 0); err != nil {
		t.Fatal(err)
	}
	if len(p.scoped) != 0 {
		t.Fatalf("under the switch a begin or an end staged a scope: %v", p.scoped)
	}
	if len(p.exactTests) != 1 || p.exactTests[0] != "TestA" || p.exactPools != pools+1 {
		t.Fatalf("under the switch the begin and the end served exactly tests %v, and the end the pool %d times; want TestA, then its pool once", p.exactTests, p.exactPools-pools)
	}
	if len(p.windowed) != 1 || !p.starts[0].Equal(models.BaseTime) {
		t.Fatalf("under the switch the recording was staged %d times, starting %v; want once, whole, for exact serving", len(p.windowed), p.starts)
	}
}

// With the per-test mocks in the agent's on-disk store (strict mock window), a
// begin reads only what it serves: the test's own mocks.
func TestScopeBeginReadsOnlyItsMocksFromDisk(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")
	p := &recordingProxy{}
	a := diskAgent(t, p,
		stageMock("mock-a", "/q", stageT0),
		stageMock("mock-poll", "/poll", stageT0.Add(time.Second)),
		stageMock("mock-b", "/q", stageT0.Add(3*time.Second)))
	a.config = &config.Config{}
	a.config.Agent.Mode = models.MODE_TEST
	core, logs := observer.New(zap.DebugLevel)
	a.logger = zap.New(core)
	if err := a.SetScopeTable(context.Background(), map[string][]string{"TestA": {"mock-a"}, "TestB": {"mock-b"}}); err != nil {
		t.Fatal(err)
	}
	scopeBegin(t, a, "TestA")
	if len(p.scoped) != 1 || !p.opens[0] {
		t.Fatalf("the begin staged %v (open %v); want one open scope staging", p.scoped, p.opens)
	}
	if got := p.scoped[0][0]; len(got) != 1 || got[0] != "mock-a" {
		t.Fatalf("the begin staged %v from disk; want its own mock, [mock-a]", got)
	}
	// What was read, not only what was staged: the mapping filter would cut a
	// whole-store read down to [mock-a] too.
	reads := logs.FilterMessage("agent mock residency: loaded per-test set from disk").All()
	if len(reads) != 1 {
		t.Fatalf("the begin read the on-disk store %d times, want once", len(reads))
	}
	if f := reads[0].ContextMap(); f["mode"] != "mapping" || f["loadedFromDisk"] != int64(1) {
		t.Fatalf("the begin read %v from disk; want its own mock only (mode mapping, 1 loaded)", f)
	}
}

type windowedScopeProxy struct {
	*stageProxy
}

func (p *windowedScopeProxy) SetUnfilteredWindow(w *proxyPkg.UnfilteredWindow) error {
	p.mm.SetUnfilteredWindow(w)
	return nil
}

func (p *windowedScopeProxy) SetScopeMocksWithReplaced(_ context.Context, f, u []*models.Mock, open bool, replaced map[string]struct{}) error {
	p.mm.SetScopeMocksWithReplaced(f, u, open, replaced)
	return nil
}

func callHTTPMethod(t *testing.T, mm *proxyPkg.MockManager, method, path string) (string, bool) {
	t.Helper()
	app, agentEnd := net.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	returned := make(chan error, 1)
	go func() {
		returned <- httpparser.New(zap.NewNop()).MockOutgoing(ctx, agentEnd, &models.ConditionalDstCfg{}, mm, models.OutgoingOptions{})
		_ = agentEnd.Close()
	}()
	if _, err := app.Write([]byte(method + " " + path + " HTTP/1.1\r\nHost: api\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	answer := ""
	if resp, err := http.ReadResponse(bufio.NewReader(app), nil); err == nil {
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			answer = string(body)
		}
	}
	_ = app.Close()
	return answer, errors.Is(<-returned, models.ErrNoMockMatched)
}

// TestStageScope_WithActiveUnfilteredWindow_ServesPinnedSessionAndDropsServed
// verifies that when UpdateMockParams(BaseTime) activated UnfilteredWindow on
// an over-budget unfiltered set, Agent.stageScope(..., open=true) keeps pinned
// mocks (OPTIONS/passthrough + non-HTTP pinned kinds) and both previously
// resident and off-heap HTTP session/config mocks servable instead of wiping
// m.unfiltered empty, and Agent.stageScope(..., open=false) drops served
// per-test mocks (withoutScopeServed) without resurrecting them.
func TestStageScope_WithActiveUnfilteredWindow_ServesPinnedSessionAndDropsServed(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "")
	t.Setenv(proxyPkg.EnvMockResidentBudget, "256KiB")

	ctx := context.Background()
	mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	p := &windowedScopeProxy{stageProxy: &stageProxy{mm: mm}}
	cfg := &config.Config{}
	cfg.Agent.Mode = models.MODE_TEST
	a := New(zap.NewNop(), nil, p, nil, nil, cfg)
	t.Cleanup(func() { a.finalizeClientMocks(ctx, &ClientMockStorage{}) })

	const unfCount = 400
	pad := strings.Repeat("p", 1024)
	streamMocksViaPipe(t, a, 2, unfCount,
		func(i int) *models.Mock {
			if i == 0 {
				return stageMock("own-1", "/own-1", stageT0.Add(10*time.Second))
			}
			return stageMock("own-2", "/own-2", stageT0.Add(20*time.Second))
		},
		func(i int) *models.Mock {
			switch i {
			case 0:
				m := stageSessionMock("pinned-cors", "/cors")
				m.Spec.HTTPReq.Method = models.Method("OPTIONS")
				return m
			case 1:
				m := makeScalePinnedKindMock("pinned-mongo", models.Mongo, stageT0.Add(-50*time.Second))
				m.TestModeInfo.Lifetime = models.LifetimeSession
				m.TestModeInfo.LifetimeDerived = true
				return m
			case 2:
				return stageSessionMock("sess-early", "/sess/early")
			case 3:
				return stageMock("unf-pertest", "/unf-pertest", stageT0.Add(-40*time.Second))
			case unfCount - 1:
				m := stageSessionMock("sess-late", "/sess/late")
				m.Spec.ReqTimestampMock = stageT0.Add(10 * time.Minute)
				m.Spec.ResTimestampMock = m.Spec.ReqTimestampMock.Add(time.Millisecond)
				return m
			default:
				m := stageSessionMock(fmt.Sprintf("sess-%04d", i), fmt.Sprintf("/sess/%04d", i))
				m.Spec.HTTPResp.Body = pad
				m.Spec.ReqTimestampMock = stageT0.Add(time.Duration(i) * time.Second)
				m.Spec.ResTimestampMock = m.Spec.ReqTimestampMock.Add(time.Millisecond)
				return m
			}
		},
	)

	if err := a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime: models.BaseTime, BeforeTime: stageT0.Add(time.Hour),
	}); err != nil {
		t.Fatalf("BaseTime UpdateMockParams: %v", err)
	}
	win := mm.ActiveUnfilteredWindow()
	if win == nil {
		t.Fatal("precondition failed: expected BaseTime staging to activate UnfilteredWindow")
	}
	if st := win.Stats(); st.ResidentMocks >= unfCount {
		t.Fatalf("precondition failed: expected off-heap unfiltered mocks under 256KiB budget, got resident=%d total=%d", st.ResidentMocks, st.TotalMocks)
	}

	// Open scope: pinned mocks and both resident + off-heap session/config mocks must serve.
	if err := a.stageScope(ctx, []string{"own-1"}, true); err != nil {
		t.Fatalf("stageScope(open=true): %v", err)
	}
	if mm.ActiveUnfilteredWindow() != nil {
		t.Fatal("expected UnfilteredWindow to detach cleanly on stageScope(open=true)")
	}
	sessAfterOpen, err := mm.GetSessionMocks() //nolint:staticcheck // SA1019: the test reads the session tier the window keeps resident.
	if err != nil {
		t.Fatalf("GetSessionMocks after open: %v", err)
	}
	hasPinnedMongo := false
	for _, mk := range sessAfterOpen {
		if mk != nil && mk.Name == "pinned-mongo" {
			hasPinnedMongo = true
			break
		}
	}
	if !hasPinnedMongo {
		t.Fatalf("pinned-mongo missing from session pool during stageScope(open=true) (session len=%d)", len(sessAfterOpen))
	}
	if got, missed := callHTTPMethod(t, mm, "OPTIONS", "/cors"); missed || got != "pinned-cors" {
		t.Fatalf("pinned OPTIONS mock during open scope = (%q, missed=%v), want (\"pinned-cors\", false)", got, missed)
	}
	if got := answer(t, mm, "/sess/early"); got != "sess-early" {
		t.Fatalf("previously resident session/config mock during open scope = %q, want \"sess-early\"", got)
	}
	if got := answer(t, mm, "/sess/late"); got != "sess-late" {
		t.Fatalf("previously off-heap session/config mock during open scope = %q, want \"sess-late\"", got)
	}
	// Serve both a filtered per-test mock and an unfiltered LifetimePerTest mock while open.
	if got := answer(t, mm, "/own-1"); got != "own-1" {
		t.Fatalf("open test's own mock = %q, want \"own-1\"", got)
	}
	if got := answer(t, mm, "/unf-pertest"); got != "unf-pertest" {
		t.Fatalf("unfiltered per-test mock while open = %q, want \"unf-pertest\"", got)
	}

	// Close scope: served per-test mocks must NOT resurrect; session/config + pinned must stay servable.
	if err := a.stageScope(ctx, nil, false); err != nil {
		t.Fatalf("stageScope(open=false): %v", err)
	}
	expectMiss(t, mm, "/own-1", "served per-test mock resurrected after stageScope(open=false)")
	expectMiss(t, mm, "/unf-pertest", "served unfiltered per-test mock resurrected after stageScope(open=false)")
	if got, missed := callHTTPMethod(t, mm, "OPTIONS", "/cors"); missed || got != "pinned-cors" {
		t.Fatalf("pinned OPTIONS mock after scope close = (%q, missed=%v), want (\"pinned-cors\", false)", got, missed)
	}
	if got := answer(t, mm, "/sess/early"); got != "sess-early" {
		t.Fatalf("session/config early mock after scope close = %q, want \"sess-early\"", got)
	}
	if got := answer(t, mm, "/sess/late"); got != "sess-late" {
		t.Fatalf("session/config late mock after scope close = %q, want \"sess-late\"", got)
	}
}

// TestStageScope_CloseWithEmptyUnfilteredDoesNotReengageWindow verifies that
// closing a scope (SetScopeMocksWithReplaced with open=false) when all scope
// unfiltered mocks are already consumed (empty unfiltered slice) detaches the
// active UnfilteredWindow rather than letting windowedInitial repopulate the
// session tree from disk.
func TestStageScope_CloseWithEmptyUnfilteredDoesNotReengageWindow(t *testing.T) {
	base := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
	disk, err := proxyPkg.NewDiskMocksWithBudget(zap.NewNop(), 64<<10)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetSortByReqTime()
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	sess := &models.Mock{
		Version: models.GetVersion(),
		Name:    "disk-sess-1",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata:         map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimeSession},
			ReqTimestampMock: base,
			ResTimestampMock: base.Add(time.Millisecond),
			HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://svc/empty-close"},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "should-not-resurrect"},
		},
	}
	sess.DeriveLifetime()
	if err := disk.Add(sess); err != nil {
		t.Fatalf("disk.Add: %v", err)
	}
	disk.Finalize()

	win, err := proxyPkg.NewUnfilteredWindow(disk, 64<<10, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetUnfilteredWindow(win)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
	if mm.ActiveUnfilteredWindow() == nil {
		t.Fatal("precondition: expected UnfilteredWindow active before scope close")
	}

	// Close scope with empty unfiltered slice: allowWindow=false must keep the
	// session pool empty and detach the window instead of re-engaging windowedInitial.
	mm.SetScopeMocksWithReplaced(nil, nil, false, nil)
	if mm.ActiveUnfilteredWindow() != nil {
		t.Fatal("expected SetScopeMocksWithReplaced(open=false) with empty unfiltered to detach UnfilteredWindow")
	}
	gotSess, err := mm.GetSessionMocks() //nolint:staticcheck // SA1019: verifies session pool stays empty after scope close.
	if err != nil {
		t.Fatalf("GetSessionMocks: %v", err)
	}
	if len(gotSess) != 0 {
		t.Fatalf("expected empty session pool after closing scope with empty unfiltered, got %d mocks (%s)", len(gotSess), gotSess[0].Name)
	}
}
