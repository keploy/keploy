//go:build linux

package agent

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	nethttp "net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	coreAgent "go.keploy.io/server/v3/pkg/agent"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// These tests run the proven wire against the proxy's real mock manager and
// the real HTTP matcher: what a replayed test is answered with, end to end.

// servingProxy is a proxy around a real mock manager. It keeps the misses the
// matcher reports, each filed as the proxy files it (models.Miss*).
type servingProxy struct {
	coreAgent.Proxy
	// The calls each test makes are answered before its end (the tests'
	// calls are synchronous): every call is in hand when a test settles.
	settledProxy
	mm     *proxyPkg.MockManager
	mu     sync.Mutex
	misses []models.UnmatchedCall
	// background, when set, marks a filed miss as its parser's background
	// mark does (the proxy's miss read keeps MismatchReport.Background).
	background func(*models.UnmatchedCall)
}

func newServingProxy() *servingProxy {
	return &servingProxy{mm: proxyPkg.NewMockManager(nil, nil, zap.NewNop())}
}

func (p *servingProxy) SetMocksWithWindow(_ context.Context, f, u []*models.Mock, s, e time.Time) error {
	p.mm.SetMocksWithWindow(f, u, s, e)
	return nil
}
func (p *servingProxy) SetScopeMocks(_ context.Context, f, u []*models.Mock, open bool) error {
	p.mm.SetScopeMocks(f, u, open)
	return nil
}
func (p *servingProxy) SetMocks(_ context.Context, f, u []*models.Mock) error {
	p.mm.SetFilteredMocks(f)
	p.mm.SetUnFilteredMocks(u)
	return nil
}
func (p *servingProxy) ServeExactTest(test string, owned []*models.Mock) error {
	p.mm.ServeExactTest(test, owned)
	return nil
}
func (p *servingProxy) ServeExactPool(key string, names []string) error {
	p.mm.ServeExactPool(key, names)
	return nil
}
func (p *servingProxy) SetExactMatching(on bool) bool        { return p.mm.SetExactMatching(on) }
func (p *servingProxy) SetMockMode(on bool)                  { p.mm.SetMockMode(on) }
func (p *servingProxy) SetStrictMockWindowOptedOut(opt bool) { p.mm.SetStrictMockWindowOptedOut(opt) }
func (p *servingProxy) StrictMockWindowOptedOut() bool       { return p.mm.StrictMockWindowOptedOut() }
func (p *servingProxy) NoteStatedKinds(kinds map[models.Kind]bool) error {
	p.mm.NoteStatedKinds(kinds)
	return nil
}
func (p *servingProxy) Mock(_ context.Context, _ models.OutgoingOptions) error {
	p.mm.ResetForReplaySession()
	return nil
}
func (p *servingProxy) ServeExactPoolAhead(key string, names []string, ahead []*models.Mock) error {
	p.mm.ServeExactPool(key, names, ahead...)
	return nil
}
func (p *servingProxy) ServeExactPoolWithTrailing(key string, names []string, ahead, trailing []*models.Mock) error {
	p.mm.ServeExactPoolWithTrailing(key, names, ahead, trailing)
	return nil
}
func (p *servingProxy) ServeExactWorker(names []string) error {
	p.mm.ServeExactWorker(names)
	return nil
}
func (p *servingProxy) ServeExactWorkerSkipped(names, skipped []string) error {
	p.mm.ServeExactWorkerSkipped(names, skipped)
	return nil
}
func (p *servingProxy) StageExactBackground(rules string) error {
	p.mm.StageExactBackground(rules)
	return nil
}
func (p *servingProxy) ServeExactBackground(rules string, pool, worker []string) error {
	p.mm.ServeExactBackground(rules, pool, worker)
	return nil
}
func (p *servingProxy) SeedBackgroundRecordings(recs []models.BackgroundRecording) {
	p.mm.SeedBackgroundRecordings(recs)
}
func (p *servingProxy) RestartExactKey(key string, names []string) error {
	p.mm.RestartExactKey(key, names)
	return nil
}
func (p *servingProxy) ExactTestOutcome() (string, []string, []string, bool) {
	return p.mm.ExactTestOutcome()
}
func (p *servingProxy) ExactTestServed() string { return p.mm.ExactTestServed() }
func (p *servingProxy) ExactTestInstalled(test string) (uint64, uint64, bool) {
	return p.mm.ExactTestInstalled(test)
}
func (p *servingProxy) ResetStatefulCursors()      { p.mm.ResetStatefulCursors() }
func (p *servingProxy) ContinueTestErrorCapture()  {}
func (p *servingProxy) WithdrawTestErrorCapture()  {}
func (p *servingProxy) SetMappedUniverse([]string) {}
func (p *servingProxy) GetMockErrors(context.Context) ([]models.UnmatchedCall, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := p.misses
	p.misses = nil
	return out, nil
}

// noteMiss files a miss the matcher reported, as the proxy does
// (sendMockNotFoundErrorFrom, GetMockErrors): by the view served when it is
// filed, or where its parser marked its call (integrations.StampMark: in a
// test or outside every test, and the round, models.MissMark), an extra call
// as its matcher found it, with the fields its report
// says differ, whether it is a recording made elsewhere, its repeat note,
// its next steps, and stamped with when its report was built.
func (p *servingProxy) noteMiss(err error) {
	uc := models.UnmatchedCall{Protocol: "HTTP", Kind: models.MissOutsideTest, At: time.Now()}
	if p.mm.WindowSnapshot().Active {
		uc.Kind = models.MissInTest
	}
	var r interface {
		MismatchReport() *models.MockMismatchReport
	}
	if errors.As(err, &r) && r.MismatchReport() != nil {
		rep := r.MismatchReport()
		uc.ActualSummary, uc.Destination, uc.Differs = rep.ActualSummary, rep.Destination, rep.Differs
		uc.ClosestMock, uc.NotOwned, uc.Repeat = rep.ClosestMock, rep.NotOwned, rep.Repeat.Clone()
		uc.NextSteps = rep.NextSteps
		// The proxy's read keeps the parser's background mark (proxy.go).
		uc.Background, uc.BackgroundBound = rep.Background, slices.Clone(rep.BackgroundBound)
		if !rep.At.IsZero() {
			uc.At = rep.At
		}
		if rep.Mark != models.RoundUnmarked {
			uc.Kind = models.MissOutsideTest
			if rep.MarkedInTest {
				uc.Kind = models.MissInTest
			}
			if rep.MarkRound {
				uc.Marked = models.MissMark{Epoch: rep.MarkEpoch, Bounds: rep.MarkBounds, Test: rep.MarkedTest, Known: true}
			}
		}
		if rep.MissKind == models.MissExtraCall {
			uc.Kind, uc.Recorded, uc.SkippedReads = models.MissExtraCall, rep.Recorded, rep.SkippedReads
		}
	}
	p.mu.Lock()
	if p.background != nil {
		p.background(&uc)
	}
	p.misses = append(p.misses, uc)
	p.mu.Unlock()
}

// call sends GET path, through the real HTTP matcher, and returns the status
// and body the app got.
func (p *servingProxy) call(t *testing.T, path string) (int, string) {
	t.Helper()
	return p.callWith(t, path, "")
}

// callWith is call with headers (each "Name: value\r\n") sent after Host.
// If path begins with "METHOD " (e.g. "POST /token"), that HTTP method is sent
// with Content-Length: 0; otherwise GET is used.
func (p *servingProxy) callWith(t *testing.T, path, headers string) (int, string) {
	t.Helper()
	method := "GET"
	if m, rest, ok := strings.Cut(path, " "); ok && strings.HasPrefix(rest, "/") {
		method, path = m, rest
		if !strings.Contains(strings.ToLower(headers), "content-length:") {
			headers += "Content-Length: 0\r\n"
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	acc := make(chan net.Conn, 1)
	go func() { c, _ := ln.Accept(); acc <- c }()
	app, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	defer app.Close()
	prox := <-acc
	defer prox.Close()
	ctx := models.WithMockMismatchReporter(context.Background(), p.noteMiss)
	go func() {
		_ = httpparser.New(zap.NewNop()).MockOutgoing(ctx, prox, &models.ConditionalDstCfg{Port: 18093}, p.mm, models.OutgoingOptions{})
	}()
	_, err = io.WriteString(app, method+" "+path+" HTTP/1.1\r\nHost: 127.0.0.1:18093\r\n"+headers+"\r\n")
	require.NoError(t, err)
	resp, err := nethttp.ReadResponse(bufio.NewReader(app), nil)
	require.NoError(t, err)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// pingMock is a recorded GET path answered body, made at at. It carries no
// recorder tag, so its kind makes it session-tier: reusable without the
// switch, a test mock with it.
func pingMock(name, path, body string, at time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(), Name: name, Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://127.0.0.1:18093" + path, Header: map[string]string{"Host": "127.0.0.1:18093"}},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: body, Header: map[string]string{"Content-Length": fmt.Sprint(len(body))}},
			ReqTimestampMock: at, ResTimestampMock: at.Add(time.Millisecond),
		},
	}
}

// exactAgent is a replaying agent on a real mock manager, holding mocks,
// with table as its per-test mappings and pool as its pool slices, claimed
// by this test process with key "o".
func exactAgent(t *testing.T, mocks []*models.Mock, table, pool map[string][]string) (*Agent, *servingProxy) {
	t.Helper()
	a, p := unclaimedExactAgent(t, mocks, table, pool)
	claimSelf(t, a)
	return a, p
}

// unclaimedExactAgent is exactAgent before any test process claimed it.
func unclaimedExactAgent(t *testing.T, mocks []*models.Mock, table, pool map[string][]string) (*Agent, *servingProxy) {
	t.Helper()
	a, _ := wireAgent(t, models.MODE_TEST)
	p := newServingProxy()
	a.Proxy = p
	ctx := context.Background()
	require.NoError(t, a.StoreMocks(ctx, nil, mocks))
	require.NoError(t, a.SetScopeTable(ctx, table))
	require.NoError(t, a.SetScopePool(ctx, pool))
	return a, p
}

// runTest begins name, makes its calls, ends it as passed, and returns what
// each call got and the end's answer.
func runTest(t *testing.T, a *Agent, p *servingProxy, name string, paths ...string) ([]string, models.ScopeEndResp) {
	t.Helper()
	ctx := context.Background()
	_, serr := a.ProvenBegin(ctx, begin(name))
	require.Nil(t, serr)
	var got []string
	for _, path := range paths {
		code, body := p.call(t, path)
		got = append(got, fmt.Sprintf("%d %s", code, strings.TrimSpace(body)))
	}
	e, serr := a.ProvenEnd(ctx, models.ScopeReq{Name: name, CanSkip: true, Outcome: models.ScopeOutcomePassed})
	require.Nil(t, serr)
	return got, e
}

// evidenceOf is the evidence of id's latest window, read without ending the
// run.
func evidenceOf(t *testing.T, a *Agent, id string) *models.ScopeEvidence {
	t.Helper()
	ws, err := a.GetScopeWindows(context.Background())
	require.NoError(t, err)
	for i := len(ws) - 1; i >= 0; i-- {
		if ws[i].Name == id {
			require.NotNil(t, ws[i].Evidence, "%s has no evidence", id)
			return ws[i].Evidence
		}
	}
	t.Fatalf("no window %q", id)
	return nil
}

var t0 = time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)

// Two tests that each made one identical call, replayed out of their
// recorded order, are each answered by their own recorded call, and pass
// (enterprise #2837's clock_runner case). Before exact serving, a test mock
// the kind made session-tier was served to every test: the first test to
// run got the other's recorded answer, and both failed for the other's mock.
func TestIdenticalCallsReplayedOutOfOrderAreEachAnsweredByTheirOwn(t *testing.T) {
	a, p := exactAgent(t,
		[]*models.Mock{pingMock("mock-1", "/ping", "first", t0), pingMock("mock-2", "/ping", "second", t0.Add(3*time.Second))},
		map[string][]string{"o::test_first": {"mock-1"}, "o::test_second": {"mock-2"}}, map[string][]string{})
	for _, tc := range []struct{ name, want string }{{"test_second", "200 second"}, {"test_first", "200 first"}} {
		got, e := runTest(t, a, p, tc.name, "/ping")
		require.Equal(t, []string{tc.want}, got, tc.name)
		require.Empty(t, e.Action, "%s failed: %s", tc.name, e.Reason)
	}
}

// A miss keploy decides only after the replay began the next test is placed
// by the round its call was marked in, on the real store: a call made in a
// test after its end's read was made, and one made between two tests, whose
// misses keploy files only once the next test's view serves, fail no test,
// and the first names the test it was made in. Filed by when keploy decided
// them, both failed the next test, which made neither call. A call the next
// test makes is still its own.
func TestAMissDecidedAfterTheNextBeginFailsNoTestThatDidNotMakeIt(t *testing.T) {
	a, p := exactAgent(t,
		[]*models.Mock{pingMock("mock-a", "/a", "a", t0), pingMock("mock-b", "/b", "b", t0.Add(time.Second))},
		map[string][]string{"o::TestA": {"mock-a"}, "o::TestB": {"mock-b"}}, map[string][]string{})
	ctx := context.Background()
	// marked is a miss's report of a call keploy marked now, as its parser
	// does at the call's first read of the round.
	marked := func(what string) *models.MockMismatchReport {
		r := &models.MockMismatchReport{Protocol: "HTTP", ActualSummary: what, Destination: "127.0.0.1:18093"}
		integrations.StampMark(r, p.mm.MarkCallRound())
		return r
	}
	_, serr := a.ProvenBegin(ctx, begin("TestA"))
	require.Nil(t, serr)
	code, _ := p.call(t, "/a")
	require.Equal(t, 200, code)
	late := marked("GET /late")
	e, serr := a.ProvenEnd(ctx, models.ScopeReq{Name: "TestA", CanSkip: true, Outcome: models.ScopeOutcomePassed})
	require.Nil(t, serr)
	require.Empty(t, e.Action, "TestA failed: %s", e.Reason)
	between := marked("DELETE /sweep")
	_, serr = a.ProvenBegin(ctx, begin("TestB"))
	require.Nil(t, serr)
	// keploy decides both calls only now, with TestB's view serving.
	p.noteMiss(models.NewMockMismatchError(models.ErrNoMockMatched, late))
	p.noteMiss(models.NewMockMismatchError(models.ErrNoMockMatched, between))
	code, _ = p.call(t, "/b")
	require.Equal(t, 200, code)
	own := marked("GET /own")
	p.noteMiss(models.NewMockMismatchError(models.ErrNoMockMatched, own))
	e, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: "TestB", CanSkip: true, Outcome: models.ScopeOutcomePassed})
	require.Nil(t, serr)
	require.Equal(t, models.ScopeActionFail, e.Action, "TestB's own call missed")
	require.Contains(t, e.Reason, "GET /own")
	require.NotContains(t, e.Reason, "/late", "TestB failed for TestA's call")
	require.NotContains(t, e.Reason, "/sweep", "TestB failed for a call made between tests")
	windows := map[string]string{}
	for _, m := range a.takeChargedMisses() {
		if m.ChargedTo == "" {
			windows[m.ActualSummary] = m.WindowOf
			continue
		}
		require.Equal(t, "o::TestB", m.ChargedTo, m.ActualSummary)
		require.Equal(t, "GET /own", m.ActualSummary)
	}
	require.Equal(t, map[string]string{"GET /late": "o::TestA", "DELETE /sweep": ""}, windows, "the misses charged to no test, and the window each names")
}

// Each test mock answers at most one request, in recorded order; one more
// identical call is a miss of its own kind, and the test fails saying how
// often it called and recorded it.
func TestOneCallMoreThanRecordedIsAnExtraCall(t *testing.T) {
	a, p := exactAgent(t,
		[]*models.Mock{pingMock("mock-1", "/n", "one", t0), pingMock("mock-2", "/n", "two", t0.Add(time.Second))},
		map[string][]string{"o::TestCounter": {"mock-2", "mock-1"}}, map[string][]string{})
	got, e := runTest(t, a, p, "TestCounter", "/n", "/n", "/n")
	require.Equal(t, "200 one", got[0], "recorded order, whatever the mapping's")
	require.Equal(t, "200 two", got[1])
	require.True(t, strings.HasPrefix(got[2], "502"), "the third call has no recorded answer: %s", got[2])
	require.Equal(t, models.ScopeActionFail, e.Action)
	require.Contains(t, e.Reason, "GET /n to 127.0.0.1:18093 was called 3 times, recorded 2")
	ev := windowOf(t, a, "o::TestCounter").Evidence
	require.NotNil(t, ev)
	require.Len(t, ev.Misses, 1)
	require.Equal(t, models.MissExtraCall, ev.Misses[0].Kind)
	require.Equal(t, 2, ev.Misses[0].Recorded)
	require.Empty(t, ev.Unconsumed)
}

// A call a test makes after the recording closest to it answered is
// diagnosed against that recording all the same (keploy S1's "(path
// differs)"): answered, the recording is in no read, and the miss named no
// recording at all ("no_mocks"; enterprise lane 2's replay-miss on keploy
// v3.6.127). The answered recording is only compared: the call is still a
// miss in the test, not an extra call, and its recording was consumed once.
func TestAMissAfterItsRecordingAnsweredNamesWhatDiffers(t *testing.T) {
	a, p := exactAgent(t,
		[]*models.Mock{pingMock("mock-1", "/stock/book", "3", t0)},
		map[string][]string{"o::TestMiss": {"mock-1"}}, map[string][]string{})
	got, e := runTest(t, a, p, "TestMiss", "/stock/book", "/reserve/book")
	require.Equal(t, "200 3", got[0])
	require.True(t, strings.HasPrefix(got[1], "502"), "the changed call has no recorded answer: %s", got[1])
	require.Equal(t, models.ScopeActionFail, e.Action)
	require.Contains(t, e.Reason, "GET /reserve/book to 127.0.0.1:18093 had no recorded answer (path differs)")
	ev := windowOf(t, a, "o::TestMiss").Evidence
	require.NotNil(t, ev)
	require.Len(t, ev.Misses, 1)
	require.Equal(t, models.MissInTest, ev.Misses[0].Kind)
	require.Equal(t, []string{"path"}, ev.Misses[0].Differs)
	require.Empty(t, ev.Unconsumed)
}

// A test ID the run has already seen (a retry, -count=2, a re-run) begins
// afresh (keploy #4761's ResetConsumedMocks, as exact serving does it): each
// begin serves the test its own mocks again, from its first recorded call,
// and ConsumeExact holds per attempt, so one call more than recorded is an
// extra call in any attempt. What an attempt left unconsumed does not carry
// into the next, and no attempt re-arms another test's consumed mock.
func TestARepeatedTestIDIsServedItsOwnMocksAfreshEachAttempt(t *testing.T) {
	a, p := exactAgent(t,
		[]*models.Mock{
			pingMock("mock-1", "/n", "one", t0),
			pingMock("mock-2", "/n", "two", t0.Add(time.Second)),
			pingMock("mock-3", "/o", "other", t0.Add(2*time.Second)),
		},
		map[string][]string{"o::TestCounter": {"mock-1", "mock-2"}, "o::TestOther": {"mock-3"}}, map[string][]string{})
	got, e := runTest(t, a, p, "TestOther", "/o")
	require.Equal(t, []string{"200 other"}, got)
	require.Empty(t, e.Action, e.Reason)

	for _, step := range []struct {
		calls []string
		want  []string
		// the attempt's end: "" passes, else the text its reason holds
		fails string
		kind  string
	}{
		{calls: []string{"/n", "/n"}, want: []string{"200 one", "200 two"}},
		{calls: []string{"/n", "/n"}, want: []string{"200 one", "200 two"}},
		{calls: []string{"/n", "/n", "/n"}, want: []string{"200 one", "200 two", "502"}, fails: "GET /n to 127.0.0.1:18093 was called 3 times, recorded 2", kind: models.MissExtraCall},
		{calls: []string{"/n"}, want: []string{"200 one"}, fails: "recorded call GET 127.0.0.1:18093/n (mock-2) was never made"},
		{calls: []string{"/n", "/n", "/o"}, want: []string{"200 one", "200 two", "502"}, fails: "GET /o to 127.0.0.1:18093 had no recorded answer", kind: models.MissInTest},
		{calls: []string{"/n", "/n", "/n"}, want: []string{"200 one", "200 two", "502"}, fails: "was called 3 times, recorded 2", kind: models.MissExtraCall},
		{calls: []string{"/n", "/n"}, want: []string{"200 one", "200 two"}},
	} {
		got, e := runTest(t, a, p, "TestCounter", step.calls...)
		require.Len(t, got, len(step.want))
		for i, w := range step.want {
			require.True(t, strings.HasPrefix(got[i], w), "calls %v: call %d got %q, want %q", step.calls, i, got[i], w)
		}
		if step.fails == "" {
			require.Empty(t, e.Action, "calls %v: %s", step.calls, e.Reason)
			continue
		}
		require.Equal(t, models.ScopeActionFail, e.Action, "calls %v", step.calls)
		require.Contains(t, e.Reason, step.fails, "calls %v", step.calls)
		if step.kind != "" {
			ev := evidenceOf(t, a, "o::TestCounter")
			require.Len(t, ev.Misses, 1, "calls %v", step.calls)
			require.Equal(t, step.kind, ev.Misses[0].Kind, "calls %v", step.calls)
		}
	}

	got, e = runTest(t, a, p, "TestOther", "/o")
	require.Equal(t, []string{"200 other"}, got, "a test run again is served its own mock again")
	require.Empty(t, e.Action, e.Reason)
}

// A test owns its own mocks only: a call only another test recorded is a
// miss in this test, and the other test's mock is still there for it.
func TestAnotherTestsMockNeverAnswers(t *testing.T) {
	a, p := exactAgent(t,
		[]*models.Mock{pingMock("mock-1", "/a", "a", t0), pingMock("mock-2", "/b", "b", t0.Add(time.Second))},
		map[string][]string{"o::TestA": {"mock-1"}, "o::TestB": {"mock-2"}}, map[string][]string{})
	got, e := runTest(t, a, p, "TestA", "/a", "/b")
	require.Equal(t, "200 a", got[0])
	require.True(t, strings.HasPrefix(got[1], "502"), got[1])
	require.Equal(t, models.ScopeActionFail, e.Action)
	require.Contains(t, e.Reason, "GET /b to 127.0.0.1:18093 had no recorded answer")
	ev := evidenceOf(t, a, "o::TestA")
	require.Equal(t, models.MissInTest, ev.Misses[0].Kind)
	got, e = runTest(t, a, p, "TestB", "/b")
	require.Equal(t, []string{"200 b"}, got)
	require.Empty(t, e.Action, e.Reason)
}

// Between tests the key's pool slice answers, as often as asked; no test's
// mock answers there, and inside a test no data-plane pool mock answers. A
// call between tests that nothing answers is charged to no test.
func TestThePoolAnswersOnlyBetweenTests(t *testing.T) {
	a, p := exactAgent(t,
		[]*models.Mock{pingMock("mock-1", "/health", "ok", t0), pingMock("mock-2", "/a", "a", t0.Add(time.Second))},
		map[string][]string{"o::TestA": {"mock-2"}}, map[string][]string{"o": {"mock-1"}})
	for i := 0; i < 2; i++ {
		code, body := p.call(t, "/health")
		require.Equal(t, 200, code)
		require.Equal(t, "ok", body)
	}
	code, _ := p.call(t, "/a")
	require.Equal(t, 502, code, "a test's mock answered between tests")
	got, e := runTest(t, a, p, "TestA", "/a", "/health")
	require.Equal(t, "200 a", got[0])
	require.True(t, strings.HasPrefix(got[1], "502"), "a data-plane pool mock answered inside a test: %s", got[1])
	require.Equal(t, models.ScopeActionFail, e.Action)
	ev := windowOf(t, a, "o::TestA").Evidence
	var kinds []string
	for _, m := range ev.Misses {
		kinds = append(kinds, m.Kind)
	}
	require.Equal(t, []string{models.MissInTest}, kinds, "a miss between tests is charged to no test, not to the next one")
}

// A worker: mock of the claiming key's (one keploy mock record listed as made
// between the tests, or one a reader moved out of a test's list, such as a
// token's first-use read) answers in a test's window too, after the test's
// own, each at most once in the set's windows, and between tests as the pool
// does, and no test is required to make it. Another key's worker scope answers none of this
// key's calls. Before, a test that made it missed: inside a test only its
// own mocks answer, and a worker: entry was served as the pool, between
// tests only.
func TestAWorkerMockAnswersInAnyTestOnceAndIsRequiredOfNone(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	p := newServingProxy()
	a.Proxy = p
	ctx := context.Background()
	tok1 := pingMock("mock-2", "/token", "first-use", t0.Add(time.Second))
	tok1.Spec.HTTPReq.Method = models.Method("PUT")
	tok2 := pingMock("mock-3", "/token", "again", t0.Add(2*time.Second))
	tok2.Spec.HTTPReq.Method = models.Method("PUT")
	require.NoError(t, a.StoreMocks(ctx, nil, []*models.Mock{
		pingMock("mock-1", "/a", "a", t0),
		tok1,
		tok2,
		pingMock("mock-4", "/never", "unused", t0.Add(3*time.Second)),
		pingMock("mock-5", "/other", "other key", t0.Add(4*time.Second)),
	}))
	require.NoError(t, a.SetScopeTable(ctx, map[string][]string{"o::TestA": {"mock-1"}, "o::TestB": {}, "o::TestC": {}}))
	require.NoError(t, a.SetScopeWorker(ctx, map[string][]string{"o": {"mock-2", "mock-3", "mock-4"}, "p": {"mock-5"}}))
	require.NoError(t, a.SetScopePool(ctx, map[string][]string{"o": {"mock-2", "mock-3", "mock-4"}, "p": {"mock-5"}}))
	claimSelf(t, a)
	got, e := runTest(t, a, p, "TestA", "/a", "PUT /token")
	require.Equal(t, []string{"200 a", "200 first-use"}, got, "a worker: PUT mock answers in a test's window, in recorded order")
	require.Empty(t, e.Action, e.Reason)
	// Between tests the calls walk their own sequence, from its first
	// recording, whatever the windows answered.
	code, body := p.call(t, "PUT /token")
	require.Equal(t, "200 first-use", fmt.Sprintf("%d %s", code, body), "and between tests, on the calls between tests' own sequence")
	_, e = runTest(t, a, p, "TestB")
	require.Empty(t, e.Action, "a worker: mock no call answered (mock-4) is required of no test: %s", e.Reason)
	// The windows' sequence goes on after TestA's mock-2, whatever the call
	// between tests answered: mock-3 answers TestC's first PUT /token, mock-2
	// wraps in recorded order for the second (N=2 recordings give at most 2
	// answers in one test), a third PUT /token in TestC is refused, and
	// another key's worker scope (/other) is refused.
	got, e = runTest(t, a, p, "TestC", "PUT /token", "PUT /token", "PUT /token", "/other")
	require.Equal(t, "200 again", got[0], "a worker: mock no window used yet answers TestC's call")
	require.Equal(t, "200 first-use", got[1], "second PUT /token in TestC wraps to mock-2 in recorded order")
	require.True(t, strings.HasPrefix(got[2], "502"), "third PUT /token in TestC must be refused: %s", got[2])
	require.True(t, strings.HasPrefix(got[3], "502"), "another key's worker scope answered: %s", got[3])
	require.Equal(t, models.ScopeActionFail, e.Action)
	// A later test (TestD) begins with the last token mock-3, continues in
	// recorded order with mock-2, and refuses a third PUT /token in TestD.
	got, _ = runTest(t, a, p, "TestD", "PUT /token", "PUT /token", "PUT /token")
	require.Equal(t, "200 again", got[0], "TestD begins with last recorded token mock-3")
	require.Equal(t, "200 first-use", got[1], "TestD continues in recorded order with mock-2")
	require.True(t, strings.HasPrefix(got[2], "502"), "third PUT /token in TestD must be refused: %s", got[2])
}

// sqsEmpty is the answer enterprise SQS's parser writes for a ReceiveMessage
// no recording answers (generateEmptySQSMock): the queue has nothing.
const sqsEmpty = "{} (the parser's own empty answer)"

// poll answers path as a parser of enterprise SQS's shape does: it reads the
// session pool, takes the first recording of the call, and consumes it
// through a delete door (DeleteUnFilteredMock), reading again when the
// consume is refused; with no recording of the call it answers its own
// empty answer (sqsEmpty).
func (p *servingProxy) poll(t *testing.T, path string) string {
	t.Helper()
	for i := 0; i < 100; i++ {
		mocks, err := p.mm.GetSessionScopedMocks()
		require.NoError(t, err)
		var hit *models.Mock
		for _, mk := range mocks {
			if mk.Spec.HTTPReq != nil && strings.HasSuffix(mk.Spec.HTTPReq.URL, path) {
				hit = mk
				break
			}
		}
		if hit == nil {
			return sqsEmpty
		}
		if p.mm.DeleteUnFilteredMock(*hit) {
			return hit.Spec.HTTPResp.Body
		}
	}
	t.Fatalf("%s: every consume was refused", path)
	return ""
}

// A recorded answer to a call made outside every test (a consumer's startup
// poll) is consumed once per staging, in recorded order (decision 31), and
// once the call's recordings are spent the parser answers it as it knows to
// (SQS: the queue is empty). It came back at every begin and end: the
// consumer received the seeded messages after every test, and the writes
// they drive, recorded once, missed (enterprise E-B4's sqs-localstack:
// ReceiveMessage mock-4 returned its 2 messages 7 times).
func TestAnAnswerOutsideEveryTestIsConsumedOncePerSet(t *testing.T) {
	a, p := exactAgent(t,
		[]*models.Mock{
			pingMock("mock-4", "/receive", "2 messages", t0),
			pingMock("mock-16", "/receive", "empty", t0.Add(time.Second)),
			pingMock("mock-17", "/receive", "empty", t0.Add(2*time.Second)),
		},
		map[string][]string{}, map[string][]string{"o": {"mock-4", "mock-16", "mock-17"}})
	got := []string{p.poll(t, "/receive"), p.poll(t, "/receive"), p.poll(t, "/receive"), p.poll(t, "/receive")}
	for _, name := range []string{"TestA", "TestB", "TestC"} {
		_, e := runTest(t, a, p, name)
		require.Empty(t, e.Action, "%s failed: %s", name, e.Reason)
		got = append(got, p.poll(t, "/receive"), p.poll(t, "/receive"))
	}
	require.Equal(t, []string{"2 messages", "empty", "empty", sqsEmpty, sqsEmpty, sqsEmpty, sqsEmpty, sqsEmpty, sqsEmpty, sqsEmpty}, got,
		"the startup poll's recordings, once each in recorded order, then the parser's empty answer, across three tests: the messages are never delivered again")
}

// The answers spent outside every test are the staging's: a new staging
// (the next set of keploy test, or the next session) answers them afresh.
func TestANewStagingAnswersOutsideTestCallsAfresh(t *testing.T) {
	a, p := exactAgent(t,
		[]*models.Mock{pingMock("mock-4", "/receive", "2 messages", t0), pingMock("mock-16", "/receive", "empty", t0.Add(time.Second))},
		map[string][]string{}, map[string][]string{"o": {"mock-4", "mock-16"}})
	require.Equal(t, "2 messages", p.poll(t, "/receive"))
	require.Equal(t, "empty", p.poll(t, "/receive"))
	require.Equal(t, sqsEmpty, p.poll(t, "/receive"), "spent for the staging")
	require.NoError(t, a.UpdateMockParams(context.Background(), models.MockFilterParams{AfterTime: models.BaseTime, BeforeTime: time.Now()}))
	require.Equal(t, "2 messages", p.poll(t, "/receive"), "a new staging starts the sequence afresh")
}

// A test process that claims its key again in the session (a retried
// package, --rerun-fails) is a new scope: its calls outside every test start
// afresh, the recordings its earlier run consumed answer again, and its
// HTTP sequences start over (decision 31, as ruled for re-runs). It found
// its startup recordings spent, and its startup calls missed. A claim the
// same process makes again starts nothing afresh.
func TestAKeyClaimedAgainStartsItsOutsideCallsAfresh(t *testing.T) {
	a, p := unclaimedExactAgent(t,
		[]*models.Mock{
			pingMock("mock-4", "/receive", "2 messages", t0),
			pingMock("mock-16", "/receive", "empty", t0.Add(time.Second)),
			pingMock("mock-1", "/n", "one", t0.Add(2*time.Second)),
			pingMock("mock-2", "/n", "two", t0.Add(3*time.Second)),
		},
		map[string][]string{}, map[string][]string{"o": {"mock-4", "mock-16", "mock-1", "mock-2"}})
	ctx := context.Background()
	first := child(t)
	_, serr := a.ClaimInstance(ctx, models.InstanceReq{Key: "o"}, first.Process.Pid)
	require.Nil(t, serr)
	call := func(path string) string {
		code, body := p.call(t, path)
		return fmt.Sprintf("%d %s", code, strings.TrimSpace(body))
	}
	require.Equal(t, []string{"2 messages", "empty", sqsEmpty}, []string{p.poll(t, "/receive"), p.poll(t, "/receive"), p.poll(t, "/receive")}, "the first run")
	require.Equal(t, []string{"200 one", "200 two"}, []string{call("/n"), call("/n")}, "the first run's HTTP sequence")
	kill(t, first)

	claimSelf(t, a) // the package run again: the same key, a new process
	require.Equal(t, []string{"2 messages", "empty"}, []string{p.poll(t, "/receive"), p.poll(t, "/receive")}, "the run again answers its startup calls afresh")
	require.Equal(t, "200 one", call("/n"), "the run again starts its HTTP sequence over")

	claimSelf(t, a) // the same process claims again: not a new scope
	require.Equal(t, sqsEmpty, p.poll(t, "/receive"), "a claim the same process repeats starts nothing afresh")
}

// HTTP's own parser saturates a call outside every test itself: its stateful
// cursor (the strict pick under the switch) answers the call's recordings
// once each in recorded order, then its last again, per endpoint and per
// claim key, across begins and ends, and starts afresh at the next staging.
// The manager gives it no last answer: the parser knows the call.
func TestHTTPOutsideEveryTestAnswersOnceThenItsLast(t *testing.T) {
	a, p := exactAgent(t,
		[]*models.Mock{
			pingMock("mock-1", "/n", "one", t0),
			pingMock("mock-2", "/n", "two", t0.Add(time.Second)),
			pingMock("mock-3", "/n", "three", t0.Add(2*time.Second)),
			pingMock("mock-4", "/m", "other", t0.Add(3*time.Second)),
		},
		map[string][]string{}, map[string][]string{"o": {"mock-1", "mock-2", "mock-3", "mock-4"}})
	var got []string
	call := func(path string) {
		code, body := p.call(t, path)
		got = append(got, fmt.Sprintf("%d %s", code, strings.TrimSpace(body)))
	}
	call("/n")
	call("/n")
	for _, name := range []string{"TestA", "TestB"} {
		_, e := runTest(t, a, p, name)
		require.Empty(t, e.Action, "%s failed: %s", name, e.Reason)
		call("/n")
		call("/m")
	}
	require.Equal(t, []string{"200 one", "200 two", "200 three", "200 other", "200 three", "200 other"}, got,
		"once each in recorded order, then the last again, across tests; another endpoint is its own")
}

// In a test, a protocol-phase mock a parser consumes through a delete door is
// gone for the rest of the test and back at the next one, as before: the
// once-per-set rule is for calls made outside every test.
func TestAProtocolPhaseMockConsumedInATestIsBackAtTheNext(t *testing.T) {
	token := pingMock("mock-1", "/token", "tok", t0)
	token.Spec.Metadata = map[string]string{"type": "config"}
	a, p := exactAgent(t, []*models.Mock{token}, map[string][]string{}, map[string][]string{})
	for _, name := range []string{"TestA", "TestB"} {
		_, serr := a.ProvenBegin(context.Background(), begin(name))
		require.Nil(t, serr)
		require.Equal(t, "tok", p.poll(t, "/token"), "%s: the handshake answers", name)
		require.Equal(t, sqsEmpty, p.poll(t, "/token"), "%s: consumed in the test, it is gone for the rest of it (no recording answers)", name)
		_, serr = a.ProvenEnd(context.Background(), models.ScopeReq{Name: name, CanSkip: true, Outcome: models.ScopeOutcomePassed})
		require.Nil(t, serr)
	}
}

// A protocol-phase mock an old mapping lists stays in the pool: every test
// is served it, as often as asked, and no test is failed for not making it.
func TestAMappedProtocolPhaseMockStaysInThePool(t *testing.T) {
	token := pingMock("mock-1", "/token", "tok", t0)
	token.Spec.Metadata = map[string]string{"type": "config"}
	a, p := exactAgent(t,
		[]*models.Mock{token, pingMock("mock-2", "/a", "a", t0.Add(time.Second))},
		map[string][]string{"o::TestA": {"mock-1", "mock-2"}, "o::TestB": {}}, map[string][]string{})
	got, e := runTest(t, a, p, "TestB", "/token", "/token")
	require.Equal(t, []string{"200 tok", "200 tok"}, got)
	require.Empty(t, e.Action, e.Reason)
	got, e = runTest(t, a, p, "TestA", "/a")
	require.Equal(t, []string{"200 a"}, got)
	require.Empty(t, e.Action, "a protocol-phase mock is no test mock: %s", e.Reason)
}

// A skipped test's recording never shifts to the next test (keploy #4745's
// F20 scenarios): the next test making the same call is answered by its own
// recording, and one call more than that is an extra call, never the
// skipped test's mock.
func TestASkippedTestsRecordingNeverShiftsToTheNextTest(t *testing.T) {
	a, p := exactAgent(t,
		[]*models.Mock{pingMock("mock-1", "/n", "skipped", t0), pingMock("mock-2", "/n", "next", t0.Add(time.Second))},
		map[string][]string{"o::TestSkipped": {"mock-1"}, "o::TestNext": {"mock-2"}}, map[string][]string{})
	require.NoError(t, a.SetScopeSkips(context.Background(), map[string]string{"o::TestSkipped": "flaky: replay_only"}, nil, nil, false))
	b, serr := a.ProvenBegin(context.Background(), begin("TestSkipped"))
	require.Nil(t, serr)
	require.Equal(t, models.ScopeActionSkip, b.Action)
	got, e := runTest(t, a, p, "TestNext", "/n", "/n")
	require.Equal(t, "200 next", got[0])
	require.True(t, strings.HasPrefix(got[1], "502"), "the skipped test's recording answered the next test: %s", got[1])
	require.Equal(t, models.ScopeActionFail, e.Action)
	require.Contains(t, e.Reason, "was called 2 times, recorded 1")
}

// A test the replay's gate skips never opens, so its recordings answer no
// call, yet each is still an unserved recording to a parser that holds a
// call while the set holds one (integrations.UnservedRecordingFinder). Such
// a call (a worker's blocking pop for a job the skipped test pushed at
// record) waits, as the server waits with nothing pushed, instead of missing
// at once in whichever test is open and failing that test for the skip. The
// next test's own recording, once it answered, is no longer one.
func TestASkippedTestsRecordingStillBoundsAHeldCall(t *testing.T) {
	a, p := exactAgent(t,
		[]*models.Mock{pingMock("mock-1", "/n", "skipped", t0), pingMock("mock-2", "/n", "next", t0.Add(time.Second))},
		map[string][]string{"o::TestSkipped": {"mock-1"}, "o::TestNext": {"mock-2"}}, map[string][]string{})
	ctx := context.Background()
	require.NoError(t, a.SetScopeSkips(ctx, map[string]string{"o::TestSkipped": "flaky: replay_only"}, nil, nil, false))
	b, serr := a.ProvenBegin(ctx, begin("TestSkipped"))
	require.Nil(t, serr)
	require.Equal(t, models.ScopeActionSkip, b.Action)
	_, serr = a.ProvenBegin(ctx, begin("TestNext"))
	require.Nil(t, serr)
	code, body := p.call(t, "/n")
	require.Equal(t, "200 next", fmt.Sprintf("%d %s", code, strings.TrimSpace(body)))
	unserved := func(name string) bool {
		found, err := p.mm.HasUnservedRecording(models.HTTP, func(m *models.Mock) bool { return m.Name == name })
		require.NoError(t, err)
		return found
	}
	require.True(t, unserved("mock-1"), "the skipped test's recording no longer bounds a held call")
	require.False(t, unserved("mock-2"), "the next test's recording that answered still bounds a held call")
	e, serr := a.ProvenEnd(ctx, models.ScopeReq{Name: "TestNext", CanSkip: true, Outcome: models.ScopeOutcomePassed})
	require.Nil(t, serr)
	require.Empty(t, e.Action, e.Reason)
}

// keploy #4745's F20 scenarios under ConsumeExact. Tests whose recorded
// windows overlap (concurrent incoming requests) each made the same call,
// recorded at 6s and 8s, inside both windows. The mapping gives each
// recording to one test: each test is answered by its own, in either order,
// never by the one the other test was served, and a second call is an extra
// call, not the last recording served again.
func TestOverlappingRecordedWindowsNeverReServe(t *testing.T) {
	for _, order := range [][]string{{"T1", "T2"}, {"T2", "T1"}} {
		t.Run(strings.Join(order, "-then-"), func(t *testing.T) {
			a, p := exactAgent(t,
				[]*models.Mock{
					pingMock("head-6s", "/bucket/set-1/mocks.yaml", "6s", t0.Add(6*time.Second)),
					pingMock("head-8s", "/bucket/set-1/mocks.yaml", "8s", t0.Add(8*time.Second)),
				},
				map[string][]string{"o::T1": {"head-6s"}, "o::T2": {"head-8s"}}, map[string][]string{})
			want := map[string]string{"T1": "200 6s", "T2": "200 8s"}
			for _, name := range order {
				got, e := runTest(t, a, p, name, "/bucket/set-1/mocks.yaml", "/bucket/set-1/mocks.yaml")
				require.Equal(t, want[name], got[0], name)
				require.True(t, strings.HasPrefix(got[1], "502"), "%s's second call was served again: %s", name, got[1])
				require.Equal(t, models.ScopeActionFail, e.Action, name)
				ev := evidenceOf(t, a, "o::"+name)
				require.Len(t, ev.Misses, 1, name)
				require.Equal(t, models.MissExtraCall, ev.Misses[0].Kind, name)
			}
		})
	}
}

// Past its own recordings a test is never served another's, the pool's, or
// its last again (keploy #4745's F20 scenarios under ConsumeExact): test2's
// third identical call is an extra call; test3, which recorded no such call,
// misses it, though the pool holds a recording made between tests; and the
// pool answers it between tests.
func TestPastItsRecordingsATestIsServedNothingElse(t *testing.T) {
	a, p := exactAgent(t,
		[]*models.Mock{
			pingMock("test1-404", "/obj", "test1", t0.Add(500*time.Millisecond)),
			pingMock("test2-a", "/obj", "test2-a", t0.Add(2200*time.Millisecond)),
			pingMock("test2-b", "/obj", "test2-b", t0.Add(2600*time.Millisecond)),
			pingMock("between-tests", "/obj", "between", t0.Add(4*time.Second)),
		},
		map[string][]string{"o::test1": {"test1-404"}, "o::test2": {"test2-a", "test2-b"}, "o::test3": {}},
		map[string][]string{"o": {"between-tests"}})
	got, e := runTest(t, a, p, "test2", "/obj", "/obj", "/obj")
	require.Equal(t, "200 test2-a", got[0], "test1 never ran; its recording is not test2's")
	require.Equal(t, "200 test2-b", got[1])
	require.True(t, strings.HasPrefix(got[2], "502"), "past its recordings test2 was served %s", got[2])
	require.Equal(t, models.ScopeActionFail, e.Action)
	require.Contains(t, e.Reason, "was called 3 times, recorded 2")
	require.Equal(t, models.MissExtraCall, evidenceOf(t, a, "o::test2").Misses[0].Kind)

	got, e = runTest(t, a, p, "test3", "/obj")
	require.True(t, strings.HasPrefix(got[0], "502"), "test3 recorded no such call and was served %s", got[0])
	require.Equal(t, models.ScopeActionFail, e.Action)
	require.Equal(t, models.MissInTest, evidenceOf(t, a, "o::test3").Misses[0].Kind)

	code, body := p.call(t, "/obj")
	require.Equal(t, 200, code, "the pool answers between tests")
	require.Equal(t, "between", body)
}

// keploy #4761's isInitialStaging finding, under exact serving. On main a
// test's begin re-staged its mocks from BaseTime, and SetMocksWithWindow,
// keying initial staging on the time alone, filed them in the startup tier:
// the per-test tier was empty, no window was active and no test had fired,
// so a tier-routing parser (Postgres v3, Mongo v2) served the test from its
// startup engine. Under exact serving a begin re-stages nothing: the test's
// per-test mocks are the per-test tier, the window is active, and a staging
// that lands mid-set while the test is open changes none of it, re-arms
// nothing the test consumed, and shows no other test's mock.
func TestAMidSetStagingLeavesTheOpenTestItsPerTestMocks(t *testing.T) {
	perTest := func(m *models.Mock) *models.Mock {
		m.Spec.Metadata = map[string]string{"type": "mocks"}
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.TestModeInfo.LifetimeDerived = true
		return m
	}
	a, p := exactAgent(t,
		[]*models.Mock{perTest(pingMock("mock-a", "/a", "a", t0)), perTest(pingMock("mock-b", "/b", "b", t0.Add(3*time.Second)))},
		map[string][]string{"o::TestA": {"mock-a"}, "o::TestB": {"mock-b"}}, map[string][]string{})
	ctx := context.Background()
	_, serr := a.ProvenBegin(ctx, begin("TestA"))
	require.Nil(t, serr)
	tier := func(when string) {
		t.Helper()
		pt, err := p.mm.GetPerTestMocksInWindow()
		require.NoError(t, err)
		require.Equal(t, []string{"mock-a"}, servedNames(pt), "%s: the per-test tier", when)
		require.True(t, p.mm.IsTestWindowActive(), "%s: no window is active while TestA is open", when)
		require.True(t, p.mm.HasFirstTestFired(), "%s: no test has fired while TestA is open", when)
	}
	tier("after the begin")
	code, body := p.call(t, "/a")
	require.Equal(t, 200, code)
	require.Equal(t, "a", body)

	// The mid-set staging main's per-test begin made, from BaseTime.
	require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{AfterTime: models.BaseTime, BeforeTime: time.Now()}))
	pt, err := p.mm.GetPerTestMocksInWindow()
	require.NoError(t, err)
	require.Empty(t, servedNames(pt), "after the staging, TestA's consumed mock is back in the per-test tier")
	require.True(t, p.mm.IsTestWindowActive(), "the staging closed TestA's window")
	code, _ = p.call(t, "/a")
	require.Equal(t, 502, code, "the staging re-armed TestA's consumed mock")
	code, _ = p.call(t, "/b")
	require.Equal(t, 502, code, "the staging showed TestB's mock inside TestA")
	e, serr := a.ProvenEnd(ctx, models.ScopeReq{Name: "TestA", CanSkip: true, Outcome: models.ScopeOutcomePassed})
	require.Nil(t, serr)
	require.Equal(t, models.ScopeActionFail, e.Action)
	ev := evidenceOf(t, a, "o::TestA")
	var kinds []string
	for _, m := range ev.Misses {
		kinds = append(kinds, m.Kind)
	}
	require.ElementsMatch(t, []string{models.MissExtraCall, models.MissInTest}, kinds)

	_, serr = a.ProvenBegin(ctx, begin("TestB"))
	require.Nil(t, serr)
	pt, err = p.mm.GetPerTestMocksInWindow()
	require.NoError(t, err)
	require.Equal(t, []string{"mock-b"}, servedNames(pt), "TestB's per-test tier after a mid-set staging")
	code, body = p.call(t, "/b")
	require.Equal(t, 200, code)
	require.Equal(t, "b", body)
	e, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: "TestB", CanSkip: true, Outcome: models.ScopeOutcomePassed})
	require.Nil(t, serr)
	require.Empty(t, e.Action, e.Reason)
}

// keployTestAgent is a keploy test replay's agent on a real mock manager,
// holding mocks, staged by the set's staging filter with pool as the set's
// pool (models.ExactServing).
func keployTestAgent(t *testing.T, mocks []*models.Mock, pool []string) (*Agent, *servingProxy) {
	t.Helper()
	a, _ := wireAgent(t, models.MODE_TEST)
	p := newServingProxy()
	a.Proxy = p
	ctx := context.Background()
	require.NoError(t, a.StoreMocks(ctx, nil, mocks))
	require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime: models.BaseTime, BeforeTime: time.Now(),
		Exact: &models.ExactServing{Stage: true, Pool: pool},
	}))
	return a, p
}

// keployTestCase opens test case name, owning owned, makes its calls, serves
// the pool again, and returns what each call got and the misses it made.
func keployTestCase(t *testing.T, a *Agent, p *servingProxy, name string, owned []string, paths ...string) ([]string, []models.UnmatchedCall) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{Exact: &models.ExactServing{Test: name, Owned: owned}}))
	var got []string
	for _, path := range paths {
		code, body := p.call(t, path)
		got = append(got, fmt.Sprintf("%d %s", code, strings.TrimSpace(body)))
	}
	misses, err := p.GetMockErrors(ctx)
	require.NoError(t, err)
	require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{Exact: &models.ExactServing{}}))
	return got, misses
}

// keploy test under the switch: each test case is served exactly its own
// mocks, out of recorded order too; one call more is an extra call; a test
// case its mapping omits owns none; and between test cases the set's pool
// answers, never a test case's mock.
func TestKeployTestServesEachTestCaseExactlyItsOwnMocks(t *testing.T) {
	a, p := keployTestAgent(t,
		[]*models.Mock{
			pingMock("mock-1", "/ping", "first", t0),
			pingMock("mock-2", "/ping", "second", t0.Add(time.Second)),
			pingMock("mock-3", "/health", "ok", t0.Add(-time.Second)),
		}, []string{"mock-3"})

	got, misses := keployTestCase(t, a, p, "test-2", []string{"mock-2"}, "/ping", "/ping")
	require.Equal(t, "200 second", got[0], "a test case run out of recorded order is answered by its own mock")
	require.True(t, strings.HasPrefix(got[1], "502"), got[1])
	require.Len(t, misses, 1)
	require.Equal(t, models.MissExtraCall, misses[0].Kind)

	got, misses = keployTestCase(t, a, p, "test-1", []string{"mock-1"}, "/ping")
	require.Equal(t, []string{"200 first"}, got)
	require.Empty(t, misses)

	got, misses = keployTestCase(t, a, p, "test-3", nil, "/ping", "/health")
	require.True(t, strings.HasPrefix(got[0], "502") && strings.HasPrefix(got[1], "502"), "a test case that owns nothing was answered: %v", got)
	require.Len(t, misses, 2)

	for i := 0; i < 2; i++ {
		code, body := p.call(t, "/health")
		require.Equal(t, 200, code, "the pool answers between test cases")
		require.Equal(t, "ok", body)
	}
	code, _ := p.call(t, "/ping")
	require.Equal(t, 502, code, "a test case's mock answered between test cases")
}

// keploy test under the switch: a call in flight when test-2 began (recorded
// in the gap before its window, answered once it had begun) is test-2's, and
// the replayed app may ask for it in the gap, as it did at record. The pool
// call before test-2 names it (models.ExactServing.Ahead): it answers there
// once, and test-2 counts it as answered when it opens. A gap call made again
// finds no mock, and so does one in test-2.
func TestKeployTestAnswersAGapCallInFlightAsTheNextTestCases(t *testing.T) {
	a, p := keployTestAgent(t,
		[]*models.Mock{
			pingMock("fetch", "/fetch", "o2", t0),
			pingMock("own-2", "/own", "two", t0.Add(time.Second)),
			pingMock("health", "/health", "ok", t0.Add(-time.Second)),
		}, []string{"health"})
	ctx := context.Background()

	require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{Exact: &models.ExactServing{Ahead: []string{"fetch"}}}))
	code, body := p.call(t, "/fetch")
	require.Equal(t, 200, code, "the call in flight when test-2 began is answered in the gap before it")
	require.Equal(t, "o2", body)
	code, _ = p.call(t, "/fetch")
	require.Equal(t, 502, code, "the call in flight answered twice in the gap")
	code, _ = p.call(t, "/health")
	require.Equal(t, 200, code, "the pool still answers beside it")

	got, _ := keployTestCase(t, a, p, "test-2", []string{"fetch", "own-2"}, "/own", "/fetch")
	require.Equal(t, "200 two", got[0])
	require.True(t, strings.HasPrefix(got[1], "502"), "the call in flight answered again in test-2: %s", got[1])
	test, consumed, unconsumed, ok := p.mm.ExactTestOutcome()
	require.True(t, ok)
	require.Equal(t, "test-2", test)
	require.Equal(t, []string{"fetch", "own-2"}, consumed, "the gap's answer counts as test-2's, first")
	require.Empty(t, unconsumed)

	code, _ = p.call(t, "/fetch")
	require.Equal(t, 502, code, "a pool call that names nothing ahead answers no test case's mock")
}

// keploy test runs a test case again (a retry) afresh: each run is served
// its own mocks from the first, and one call more than recorded is an extra
// call in any run.
func TestKeployTestRunsATestCaseAgainAfresh(t *testing.T) {
	a, p := keployTestAgent(t,
		[]*models.Mock{pingMock("mock-1", "/n", "one", t0), pingMock("mock-2", "/n", "two", t0.Add(time.Second))}, nil)
	owned := []string{"mock-1", "mock-2"}
	for run, calls := range []int{2, 3, 2, 3} {
		paths := make([]string, calls)
		for i := range paths {
			paths[i] = "/n"
		}
		got, misses := keployTestCase(t, a, p, "test-1", owned, paths...)
		require.Equal(t, []string{"200 one", "200 two"}, got[:2], "run %d", run)
		if calls == 2 {
			require.Empty(t, misses, "run %d", run)
			continue
		}
		require.True(t, strings.HasPrefix(got[2], "502"), "run %d: %s", run, got[2])
		require.Len(t, misses, 1, "run %d", run)
		require.Equal(t, models.MissExtraCall, misses[0].Kind, "run %d", run)
	}
}

// servedNames is the names of mocks, in order; never nil.
func servedNames(mocks []*models.Mock) []string {
	out := []string{}
	for _, m := range mocks {
		out = append(out, m.Name)
	}
	return out
}

// A mock the agent's store refused (variables this keploy cannot follow,
// said as it was refused) answers nothing: a test whose mapping lists it
// begins, owns the rest, the call it recorded misses, and a test that no
// longer makes that call fails for it all the same.
func TestAMockTheStoreRefusedIsOwnedByNoTest(t *testing.T) {
	a, p := exactAgent(t,
		[]*models.Mock{pingMock("mock-1", "/a", "a", t0), pingMock("mock-2", "/b", "b", t0.Add(time.Second))},
		map[string][]string{"o::TestA": {"mock-1", "mock-2"}}, map[string][]string{})
	v, _ := a.clientMocks.Load(uint64(0))
	s := v.(*ClientMockStorage)
	s.mu.Lock()
	s.unfiltered = s.unfiltered[:1]
	s.noteRefused(pingMock("mock-2", "/b", "b", t0.Add(time.Second)))
	s.mu.Unlock()
	got, e := runTest(t, a, p, "TestA", "/a", "/b")
	require.Equal(t, "200 a", got[0])
	require.True(t, strings.HasPrefix(got[1], "502"), got[1])
	require.Equal(t, models.ScopeActionFail, e.Action)
	require.Contains(t, e.Reason, "GET /b to 127.0.0.1:18093 had no recorded answer")
	got, e = runTest(t, a, p, "TestA", "/a")
	require.Equal(t, []string{"200 a"}, got)
	require.Equal(t, models.ScopeActionFail, e.Action, "a test that made no call to the refused mock passed")
	require.Equal(t, []string{"mock-2"}, evidenceOf(t, a, "o::TestA").Unconsumed)
}

// A test that recorded no call is served no other test's mock, whatever
// lifetime the mock's kind and tag derive (UM lanes, enterprise main at
// v3.6.123): keploy mock record tags its HTTP mocks HTTP_CLIENT, which the lax
// kind fallback makes session-lifetime with cursor saturation, and t2, which
// recorded nothing, was served t1's already-answered mock and passed. Under
// the switch t2's call misses and fails it, whether the mapping lists t2 with
// no mocks or not at all.
func TestATestThatRecordedNoCallIsServedNoOtherTestsMock(t *testing.T) {
	for _, tc := range []struct {
		name  string
		table map[string][]string
	}{
		{"t2 mapped with no mocks", map[string][]string{"o::t1": {"mock-0"}, "o::t2": {}}},
		{"t2 not in the mapping", map[string][]string{"o::t1": {"mock-0"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := pingMock("mock-0", "/c", "c", t0)
			m.Spec.Metadata = map[string]string{"type": "HTTP_CLIENT"}
			a, p := exactAgent(t, []*models.Mock{m}, tc.table, map[string][]string{})
			got, e := runTest(t, a, p, "t1", "/c")
			require.Equal(t, []string{"200 c"}, got)
			require.Empty(t, e.Action, e.Reason)
			got, e = runTest(t, a, p, "t2", "/c")
			require.True(t, strings.HasPrefix(got[0], "502"), "t2 recorded no call and was served %s", got[0])
			require.Equal(t, models.ScopeActionFail, e.Action)
			require.Contains(t, e.Reason, "GET /c to 127.0.0.1:18093 had no recorded answer")
			require.Equal(t, models.MissInTest, evidenceOf(t, a, "o::t2").Misses[0].Kind)
		})
	}
}

// inFlightProxy makes one more call of the open test as the end stops
// serving it: the test's last call, still in flight.
type inFlightProxy struct {
	*servingProxy
	t    *testing.T
	path string
}

func (p *inFlightProxy) ServeExactPool(key string, names []string) error {
	if err := p.servingProxy.ServeExactPool(key, names); err != nil {
		return err
	}
	if path := p.path; path != "" {
		p.path = ""
		p.call(p.t, path)
	}
	return nil
}

// A test's call that lands as its end stops serving it misses, fails the
// test, and is said to be made as the test ended, not before it began
// (round-3 review); a call made between tests is charged to no test, and
// fails neither test.
func TestACallLandingAsTheTestEndsIsSaidToBeMadeThen(t *testing.T) {
	a, rp := exactAgent(t,
		[]*models.Mock{pingMock("mock-1", "/a", "a", t0), pingMock("mock-2", "/b", "b", t0.Add(time.Second)), pingMock("mock-3", "/c", "c", t0.Add(2*time.Second))},
		map[string][]string{"o::TestA": {"mock-1", "mock-2"}, "o::TestB": {"mock-3"}}, map[string][]string{})
	p := &inFlightProxy{servingProxy: rp, t: t}
	a.Proxy = p
	ctx := context.Background()
	_, serr := a.ProvenBegin(ctx, begin("TestA"))
	require.Nil(t, serr)
	code, _ := p.call(t, "/a")
	require.Equal(t, 200, code)
	p.path = "/b"
	e, serr := a.ProvenEnd(ctx, models.ScopeReq{Name: "TestA", CanSkip: true, Outcome: models.ScopeOutcomePassed})
	require.Nil(t, serr)
	require.Equal(t, models.ScopeActionFail, e.Action)
	require.Contains(t, e.Reason, "GET /b to 127.0.0.1:18093, made as this test ended, had no recorded answer")
	require.NotContains(t, e.Reason, "before this one began")

	code, _ = p.call(t, "/zzz") // between tests
	require.Equal(t, 502, code)
	got, e := runTest(t, a, p.servingProxy, "TestB", "/c")
	require.Equal(t, []string{"200 c"}, got)
	require.Empty(t, e.Action, e.Reason)
	all, err := a.GetMockErrors(ctx)
	require.NoError(t, err)
	charged := map[string]string{}
	for _, m := range all {
		charged[m.ActualSummary] = m.ChargedTo
	}
	require.Equal(t, "o::TestA", charged["GET /b"], "the call landing as TestA ended is TestA's")
	require.Contains(t, charged, "GET /zzz", "the call between tests is the run's miss")
	require.Empty(t, charged["GET /zzz"], "the call between tests is charged to no test")
}

// lateProxy holds a miss between its report being built and its filing
// until the end has swapped to the pool: the test's own call, matched while
// the test was open, is still in flight as the end begins.
type lateProxy struct {
	*servingProxy
	built, swapped, filed chan struct{}
}

func (p *lateProxy) ServeExactPool(key string, names []string) error {
	if err := p.servingProxy.ServeExactPool(key, names); err != nil {
		return err
	}
	if p.swapped != nil {
		close(p.swapped)
		p.swapped = nil
		<-p.filed
	}
	return nil
}

func (p *lateProxy) file(err error) {
	swapped := p.swapped
	close(p.built)
	<-swapped
	p.noteMiss(err)
	close(p.filed)
}

// A test's extra call, matched while the test was open and filed only once
// its end stopped serving it, stays an extra call of that test: its reason
// says how often it was made and recorded, never that it came before the
// test began (round-4 review).
func TestAnExtraCallFiledAsTheTestEndsStaysAnExtraCall(t *testing.T) {
	a, rp := exactAgent(t,
		[]*models.Mock{pingMock("mock-1", "/a", "a", t0)},
		map[string][]string{"o::TestA": {"mock-1"}}, map[string][]string{})
	p := &lateProxy{servingProxy: rp, built: make(chan struct{}), filed: make(chan struct{})}
	a.Proxy = p
	ctx := context.Background()
	_, serr := a.ProvenBegin(ctx, begin("TestA"))
	require.Nil(t, serr)
	code, _ := rp.call(t, "/a")
	require.Equal(t, 200, code)

	p.swapped = make(chan struct{})
	done := make(chan int, 1)
	go func() {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			done <- -1
			return
		}
		defer ln.Close()
		acc := make(chan net.Conn, 1)
		go func() { c, _ := ln.Accept(); acc <- c }()
		app, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			done <- -1
			return
		}
		defer app.Close()
		prox := <-acc
		defer prox.Close()
		mctx := models.WithMockMismatchReporter(context.Background(), p.file)
		go func() {
			_ = httpparser.New(zap.NewNop()).MockOutgoing(mctx, prox, &models.ConditionalDstCfg{Port: 18093}, p.mm, models.OutgoingOptions{})
		}()
		_, _ = io.WriteString(app, "GET /a HTTP/1.1\r\nHost: 127.0.0.1:18093\r\n\r\n")
		resp, err := nethttp.ReadResponse(bufio.NewReader(app), nil)
		if err != nil {
			done <- -1
			return
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		done <- resp.StatusCode
	}()
	<-p.built
	e, serr := a.ProvenEnd(ctx, models.ScopeReq{Name: "TestA", CanSkip: true, Outcome: models.ScopeOutcomePassed})
	require.Nil(t, serr)
	require.Equal(t, 502, <-done)
	require.Equal(t, models.ScopeActionFail, e.Action)
	require.Contains(t, e.Reason, "GET /a to 127.0.0.1:18093 was called 2 times, recorded 1")
	require.NotContains(t, e.Reason, "before this one began")
}

// stageSpy notes what the session tier shows as the next set's staging
// lands.
type stageSpy struct {
	*servingProxy
	seen []string
}

func (p *stageSpy) SetMocksWithWindow(ctx context.Context, f, u []*models.Mock, s, e time.Time) error {
	if p.mm.ExactServing() {
		sess, _ := p.mm.GetSessionMocks()
		for _, m := range sess {
			p.seen = append(p.seen, m.Name+"="+m.Spec.HTTPResp.Body)
		}
	}
	return p.servingProxy.SetMocksWithWindow(ctx, f, u, s, e)
}

// keploy test's next set is staged before its pool is served: until it is,
// no mock still staged from the previous set answers under one of the new
// set's pool names (names are unique only within a set; round-4 review).
func TestTheNextSetsPoolIsServedOnlyOnceItIsStaged(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	rp := newServingProxy()
	spy := &stageSpy{servingProxy: rp}
	a.Proxy = spy
	ctx := context.Background()
	require.NoError(t, a.StoreMocks(ctx, nil, []*models.Mock{pingMock("mock-1", "/x", "set-1 test-1's", t0)}))
	require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{AfterTime: models.BaseTime, BeforeTime: time.Now(), Exact: &models.ExactServing{Stage: true}}))
	require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{Exact: &models.ExactServing{Test: "test-1", Owned: []string{"mock-1"}}}))
	require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{Exact: &models.ExactServing{}}))

	rp.mm.ResetForReplaySession()
	spy.seen = nil
	require.NoError(t, a.StoreMocks(ctx, nil, []*models.Mock{pingMock("mock-1", "/x", "set-2 pool's", t0)}))
	require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{AfterTime: models.BaseTime, BeforeTime: time.Now(), Exact: &models.ExactServing{Stage: true, Pool: []string{"mock-1"}}}))
	require.Empty(t, spy.seen, "served before set 2 was staged")
	code, body := rp.call(t, "/x")
	require.Equal(t, 200, code)
	require.Equal(t, "set-2 pool's", body)
}

// echoMock is a reusable (cursor-saturate) recording of POST /charge whose
// key the dependency echoes (#4809's served marks).
func echoMock(name, key string, at time.Time) *models.Mock {
	resp := `{"echo":"` + key + `","n":"` + name + `"}`
	m := &models.Mock{
		Version: models.GetVersion(), Name: name, Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{Method: "POST", URL: "http://127.0.0.1:18093/charge",
				Header: map[string]string{"Host": "127.0.0.1:18093", "Content-Type": "application/json"}, Body: `{"key":"` + key + `"}`},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Header: map[string]string{"Content-Type": "application/json", "Content-Length": fmt.Sprint(len(resp))}, Body: resp},
			Variables:        models.MockVariables{"key": {Recorded: key, Bind: "body.key", Answer: []string{"body.echo"}, Echo: true}},
			ReqTimestampMock: at, ResTimestampMock: at.Add(time.Millisecond),
		},
	}
	m.TestModeInfo.Lifetime, m.TestModeInfo.LifetimeDerived, m.TestModeInfo.Consume = models.LifetimeSession, true, models.ConsumeCursorSaturate
	return m
}

// postCharge sends POST /charge with key through the real HTTP matcher.
func (p *servingProxy) postCharge(t *testing.T, key string) string {
	t.Helper()
	return p.postTo(t, "/charge", key)
}

// postTo sends POST path with body {"key":key} through the real HTTP matcher.
func (p *servingProxy) postTo(t *testing.T, path, key string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	acc := make(chan net.Conn, 1)
	go func() { c, _ := ln.Accept(); acc <- c }()
	app, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	defer app.Close()
	prox := <-acc
	defer prox.Close()
	ctx := models.WithMockMismatchReporter(context.Background(), p.noteMiss)
	go func() {
		_ = httpparser.New(zap.NewNop()).MockOutgoing(ctx, prox, &models.ConditionalDstCfg{Port: 18093}, p.mm, models.OutgoingOptions{})
	}()
	body := `{"key":"` + key + `"}`
	_, err = io.WriteString(app, "POST "+path+" HTTP/1.1\r\nHost: 127.0.0.1:18093\r\nContent-Type: application/json\r\nContent-Length: "+fmt.Sprint(len(body))+"\r\n\r\n"+body)
	require.NoError(t, err)
	resp, err := nethttp.ReadResponse(bufio.NewReader(app), nil)
	require.NoError(t, err)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return fmt.Sprintf("%d %s", resp.StatusCode, b)
}

// #4809's served marks under exact serving. A test that owns two echo
// recordings of one call takes them in record order, each once, and a third
// call is one more than recorded, reported as such (the dry match follows
// the variables on a copy of the test's bindings). Between tests the pool's
// echo recordings take turns and saturate, as #4809 serves them.
func TestServedMarksComposeWithExactServing(t *testing.T) {
	t.Run("owned by the test", func(t *testing.T) {
		a, p := exactAgent(t,
			[]*models.Mock{echoMock("mock-a", "k-1", t0), echoMock("mock-b", "k-2", t0.Add(time.Second))},
			map[string][]string{"o::T": {"mock-a", "mock-b"}}, map[string][]string{})
		ctx := context.Background()
		_, serr := a.ProvenBegin(ctx, begin("T"))
		require.Nil(t, serr)
		var got []string
		for _, k := range []string{"x-1", "x-2", "x-3"} {
			got = append(got, p.postCharge(t, k))
		}
		e, serr := a.ProvenEnd(ctx, models.ScopeReq{Name: "T", CanSkip: true, Outcome: models.ScopeOutcomePassed})
		require.Nil(t, serr)
		require.Equal(t, `200 {"echo":"x-1","n":"mock-a"}`, got[0])
		require.Equal(t, `200 {"echo":"x-2","n":"mock-b"}`, got[1])
		require.True(t, strings.HasPrefix(got[2], "502"), "a third charge was answered: %s", got[2])
		require.Equal(t, models.ScopeActionFail, e.Action)
		require.Contains(t, e.Reason, "called 3 times, recorded 2")
	})
	t.Run("the pool between tests", func(t *testing.T) {
		_, p := exactAgent(t,
			[]*models.Mock{echoMock("mock-a", "k-1", t0), echoMock("mock-b", "k-2", t0.Add(time.Second))},
			map[string][]string{}, map[string][]string{"o": {"mock-a", "mock-b"}})
		var got []string
		for _, k := range []string{"x-1", "x-2", "x-3"} {
			got = append(got, p.postCharge(t, k))
		}
		require.Equal(t, []string{`200 {"echo":"x-1","n":"mock-a"}`, `200 {"echo":"x-2","n":"mock-b"}`, `200 {"echo":"x-3","n":"mock-b"}`}, got)
	})
}

// lateCall makes GET path through the real HTTP matcher and holds its miss
// between the report's build and its filing: built closes once the report
// is built, the miss is filed once release closes, filed closes after.
func (p *servingProxy) lateCall(path string) (built, release, filed chan struct{}, done chan int) {
	built, release, filed = make(chan struct{}), make(chan struct{}), make(chan struct{})
	done = make(chan int, 1)
	file := func(err error) {
		close(built)
		<-release
		p.noteMiss(err)
		close(filed)
	}
	go func() {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			done <- -1
			return
		}
		defer ln.Close()
		acc := make(chan net.Conn, 1)
		go func() { c, _ := ln.Accept(); acc <- c }()
		app, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			done <- -1
			return
		}
		defer app.Close()
		prox := <-acc
		defer prox.Close()
		mctx := models.WithMockMismatchReporter(context.Background(), file)
		go func() {
			_ = httpparser.New(zap.NewNop()).MockOutgoing(mctx, prox, &models.ConditionalDstCfg{Port: 18093}, p.mm, models.OutgoingOptions{})
		}()
		_, _ = io.WriteString(app, "GET "+path+" HTTP/1.1\r\nHost: 127.0.0.1:18093\r\n\r\n")
		resp, err := nethttp.ReadResponse(bufio.NewReader(app), nil)
		if err != nil {
			done <- -1
			return
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		done <- resp.StatusCode
	}()
	return built, release, filed, done
}

// A call an earlier test made, still in flight as that test ended, whose
// miss is filed between tests or once a later test is open, fails no test
// that did not make it: its parser marked it in the earlier test's view, so
// it is charged to no test and names the test it was made in. Filed by when
// keploy decided it, it failed the later test, which never made it. The
// later test's own calls are judged as before.
func TestAnEarlierTestsLateCallIsNotTheNextTests(t *testing.T) {
	for _, tc := range []struct {
		name string
		// path is TestA's late call: /a is one call more than it recorded,
		// /zzz a call it recorded none of.
		path string
		// duringB: filed once TestB began; else between the tests.
		duringB bool
	}{
		{"an extra call filed between tests", "/a", false},
		{"an extra call filed during the next test", "/a", true},
		{"a miss filed during the next test", "/zzz", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, rp := exactAgent(t,
				[]*models.Mock{pingMock("mock-1", "/a", "a", t0), pingMock("mock-2", "/b", "b", t0.Add(time.Second))},
				map[string][]string{"o::TestA": {"mock-1"}, "o::TestB": {"mock-2"}}, map[string][]string{})
			ctx := context.Background()
			_, serr := a.ProvenBegin(ctx, begin("TestA"))
			require.Nil(t, serr)
			code, _ := rp.call(t, "/a")
			require.Equal(t, 200, code)
			built, release, filed, done := rp.lateCall(tc.path)
			<-built
			_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: "TestA", CanSkip: true, Outcome: models.ScopeOutcomePassed})
			require.Nil(t, serr)
			if !tc.duringB {
				close(release)
				<-filed
			}
			_, serr = a.ProvenBegin(ctx, begin("TestB"))
			require.Nil(t, serr)
			if tc.duringB {
				close(release)
				<-filed
			}
			require.Equal(t, 502, <-done)
			code, _ = rp.call(t, "/b")
			require.Equal(t, 200, code)
			e, serr := a.ProvenEnd(ctx, models.ScopeReq{Name: "TestB", CanSkip: true, Outcome: models.ScopeOutcomePassed})
			require.Nil(t, serr)
			require.Empty(t, e.Action, "TestB failed for TestA's call: %s", e.Reason)
			var late []string
			for _, m := range a.takeChargedMisses() {
				require.Empty(t, m.ChargedTo, "%s was charged to a test", m.ActualSummary)
				late = append(late, m.WindowOf)
			}
			require.Equal(t, []string{"o::TestA"}, late, "TestA's late call is listed, naming the test it was made in")
			// TestB's own extra call is still counted.
			got, e := runTest(t, a, rp, "TestB", "/b", "/b")
			require.Equal(t, "200 b", got[0])
			require.Contains(t, e.Reason, "GET /b to 127.0.0.1:18093 was called 2 times, recorded 1")
		})
	}
}

// The agent serves the pool between test cases whatever becomes of the next
// test case's calls in flight: with no mocks loaded to read them from, the
// pool is still served, and the test case that ended is closed, not left open.
func TestThePoolIsServedWhenTheCallsInFlightCannotBeRead(t *testing.T) {
	p := newServingProxy()
	t.Cleanup(p.mm.Close)
	a := &Agent{logger: zap.NewNop()}
	p.mm.ServeExactTest("test-1", nil)
	if err := a.servePoolAhead(p, []string{"pool"}, []string{"fetch"}); err != nil {
		t.Fatalf("servePoolAhead = %v; want the pool served all the same", err)
	}
	if p.mm.IsTestWindowActive() {
		t.Fatal("test-1 is still open: the pool was not served")
	}
}

// keploy test with a worker scope: a worker mock answers from its place in
// the set's run on, in a test case once in the set's test cases, and between
// them as the pool does (this parser's door keeps it: every call); a test
// case begun reaches the worker mocks placed after it, and no earlier one.
// The worker mocks are staged with the pool, by name, and are not the
// pool's.
func TestKeployTestServesTheWorkerScopeFromItsPlaces(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	p := newServingProxy()
	a.Proxy = p
	ctx := context.Background()
	boot := pingMock("mock-boot", "/boot", "boot", t0.Add(time.Second))
	boot.Spec.HTTPReq.Method = models.Method("PUT")
	mocks := []*models.Mock{
		pingMock("mock-own", "/own", "own", t0),
		boot,
		pingMock("mock-late", "/late", "late", t0.Add(2*time.Second)),
	}
	require.NoError(t, a.StoreMocks(ctx, nil, mocks))
	require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime: models.BaseTime, BeforeTime: time.Now(),
		Exact: &models.ExactServing{Stage: true, Worker: []models.MockEntry{{Name: "mock-boot"}, {Name: "mock-late", Place: "test-1"}}},
	}))
	code, _ := p.call(t, "/late")
	require.Equal(t, 502, code, "a worker mock answered before its place")
	before, err := p.GetMockErrors(ctx)
	require.NoError(t, err)
	require.Len(t, before, 1)
	require.Equal(t, models.MissOutsideTest, before[0].Kind, "a call before a worker mock's place is a miss outside every test")

	got, misses := keployTestCase(t, a, p, "test-1", []string{"mock-own"}, "/own", "PUT /boot", "PUT /boot")
	require.Equal(t, "200 own", got[0])
	require.Equal(t, "200 boot", got[1], "a worker mock placed at the set's start answers in a test case")
	require.True(t, strings.HasPrefix(got[2], "502"), "a worker write mock answered twice in the same test: %v", got)
	require.Len(t, misses, 1)
	require.Equal(t, models.MissInTest, misses[0].Kind, "the worker mock's second call is a miss in the test")

	// test-1 has begun: mock-late is reached, between test cases too.
	code, body := p.call(t, "/late")
	require.Equal(t, 200, code, "a worker mock placed after a begun test case does not answer between test cases")
	require.Equal(t, "late", body)
	code, body = p.call(t, "/late")
	require.Equal(t, "200 late", fmt.Sprintf("%d %s", code, body), "between test cases a worker mock is served as the pool's: again")
	code, _ = p.call(t, "/own")
	require.Equal(t, 502, code, "a test case's mock answered between test cases")
}

// keyMock is a test's recording of POST path with body {"key":"k-1"}: its
// variable key bound at body.key (used there, bound by an earlier call, when
// use), answered at body.echo.
func keyMock(name, path string, use bool, at time.Time) *models.Mock {
	v := models.MockVariable{Recorded: "k-1", Answer: []string{"body.echo"}}
	if use {
		v.Use = []string{"body.key"}
	} else {
		v.Bind = "body.key"
	}
	resp := `{"echo":"k-1"}`
	m := &models.Mock{
		Version: models.GetVersion(), Name: name, Kind: models.HTTP,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{Method: "POST", URL: "http://127.0.0.1:18093" + path,
				Header: map[string]string{"Host": "127.0.0.1:18093", "Content-Type": "application/json"}, Body: `{"key":"k-1"}`},
			HTTPResp:         &models.HTTPResp{StatusCode: 200, Header: map[string]string{"Content-Type": "application/json", "Content-Length": fmt.Sprint(len(resp))}, Body: resp},
			Variables:        models.MockVariables{"key": v},
			ReqTimestampMock: at, ResTimestampMock: at.Add(time.Millisecond),
		},
	}
	m.TestModeInfo.Lifetime, m.TestModeInfo.LifetimeDerived = models.LifetimePerTest, true
	return m
}

// keepingProxy is exact serving's proxy whose mock manager keeps the test
// variables a replay binds, begun apart from a test's opening. served counts
// the tests it opened without them (ServeExactTest).
type keepingProxy struct {
	*servingProxy
	served int
}

func (p *keepingProxy) ServeExactTest(test string, owned []*models.Mock) error {
	p.served++
	return p.servingProxy.ServeExactTest(test, owned)
}

func (p *keepingProxy) StartVariables(given []models.VariableBinding) bool {
	p.mm.StartVariables(given)
	return true
}

func (p *keepingProxy) BoundVariables() ([]models.VariableBinding, bool) {
	return p.mm.BoundVariables(), true
}

func (p *keepingProxy) ResetVariables() { p.mm.ResetVariables() }

// openingProxy is a keepingProxy that opens a test with its variables in one
// step, as keploy's proxy does (proxy.Proxy.OpenExactTest).
type openingProxy struct {
	keepingProxy
	opened int
}

func (p *openingProxy) OpenExactTest(test string, owned []*models.Mock, given []models.VariableBinding) error {
	p.opened++
	p.mm.OpenExactTest(test, owned, given)
	return nil
}

// keyNames is the names and values of bound, in its order.
func keyNames(bound []models.VariableBinding) string {
	out := make([]string, 0, len(bound))
	for _, b := range bound {
		out = append(out, b.Name+"="+b.Value)
	}
	return strings.Join(out, ",")
}

// keploy test under the switch: a test case's filter opens the test case
// with its variables in one step (OpenTestCase), the values its request gave
// bound. What its own call binds is the test case's: the next test case,
// whose call only uses that variable, misses. A test opened in two steps (its
// mocks live, then its variables) left a call of a set's first test that was
// answered between them bound in the run's, which every later test reads.
func TestKeployTestOpensATestCaseWithItsVariablesInOneStep(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	p := &openingProxy{keepingProxy: keepingProxy{servingProxy: newServingProxy()}}
	a.Proxy = p
	ctx := context.Background()
	require.NoError(t, a.StoreMocks(ctx, nil, []*models.Mock{keyMock("own-1", "/own-1", false, t0), keyMock("use-2", "/use-2", true, t0.Add(time.Second))}))
	// The set begins (Proxy.Mock under the switch), and its staging goes in.
	p.mm.NewVariableSet()
	require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime: models.BaseTime, BeforeTime: time.Now(),
		Exact: &models.ExactServing{Stage: true},
	}))
	given := []models.VariableBinding{{Name: "id", Value: "u1", Recorded: "u0", Mock: "test case test-1", Place: "request"}}
	require.NoError(t, a.OpenTestCase(ctx, models.MockFilterParams{Exact: &models.ExactServing{Test: "test-1", Owned: []string{"own-1"}}, Variables: given}))
	bound, kept := a.TestVariables()
	require.True(t, kept)
	require.Equal(t, "id=u1", keyNames(bound), "test-1 opens with the value its request gave")
	require.Equal(t, `200 {"echo":"x-1"}`, p.postTo(t, "/own-1", "x-1"))
	bound, _ = a.TestVariables()
	require.Equal(t, "id=u1,key=x-1", keyNames(bound), "test-1 holds what its own call bound")
	require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{Exact: &models.ExactServing{}}))
	require.NoError(t, a.OpenTestCase(ctx, models.MockFilterParams{Exact: &models.ExactServing{Test: "test-2", Owned: []string{"use-2"}}}))
	bound, _ = a.TestVariables()
	require.Empty(t, bound, "test-2 begins with test-1's bindings")
	got := p.postTo(t, "/use-2", "x-1")
	require.False(t, strings.HasPrefix(got, "200 "), "test-2's call, which only uses key, was answered %s with test-1's value", got)
	require.Equal(t, 2, p.opened, "a test case opened without its variables")
	require.Zero(t, p.served, "a test case opened without its variables")
	require.Error(t, a.OpenTestCase(ctx, models.MockFilterParams{Exact: &models.ExactServing{}}), "the pool call opened a test case")
}

// A proxy that keeps a replay's variables but cannot open a test with them in
// one step does not open a keploy test case: begun apart, a call the test's
// own mock answers between the two would bind in no scope of the test's, and
// before a set's first test in the run's. It is refused before anything of
// it is settled, marked begun or served.
func TestKeployTestRefusesATestCaseItCannotOpenWithItsVariables(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	p := &keepingProxy{servingProxy: newServingProxy()}
	a.Proxy = p
	ctx := context.Background()
	require.NoError(t, a.StoreMocks(ctx, nil, []*models.Mock{keyMock("own-1", "/own-1", false, t0)}))
	p.mm.NewVariableSet()
	require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime: models.BaseTime, BeforeTime: time.Now(),
		Exact: &models.ExactServing{Stage: true},
	}))
	for _, given := range [][]models.VariableBinding{nil, {{Name: "id", Value: "u1", Recorded: "u0", Mock: "test case test-1", Place: "request"}}} {
		require.Error(t, a.OpenTestCase(ctx, models.MockFilterParams{Exact: &models.ExactServing{Test: "test-1", Owned: []string{"own-1"}}, Variables: given}))
	}
	require.Zero(t, p.served, "a test case was opened apart from its variables")
	a.scopeMu.Lock()
	begun := a.testReached["test-1"]
	a.scopeMu.Unlock()
	require.False(t, begun, "the refused test case was marked begun: it was refused after it was settled and served the worker's scope")
	got := p.postTo(t, "/own-1", "x-1")
	require.False(t, strings.HasPrefix(got, "200 "), "the refused test case's mock answered %s", got)
}

// keploy mock replay under the switch: a test begins (ProvenBegin) with its
// variables, none bound, in the step that opens it, so what its own call
// binds is the test's, and the next test, whose call only uses that variable,
// misses.
func TestKeployMockReplayOpensATestWithItsVariablesInOneStep(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	p := &openingProxy{keepingProxy: keepingProxy{servingProxy: newServingProxy()}}
	a.Proxy = p
	ctx := context.Background()
	require.NoError(t, a.StoreMocks(ctx, nil, []*models.Mock{keyMock("own-1", "/own-1", false, t0), keyMock("use-2", "/use-2", true, t0.Add(time.Second))}))
	require.NoError(t, a.SetScopeTable(ctx, map[string][]string{"o::T1": {"own-1"}, "o::T2": {"use-2"}}))
	require.NoError(t, a.SetScopePool(ctx, map[string][]string{}))
	claimSelf(t, a)
	p.mm.NewVariableSet()
	_, serr := a.ProvenBegin(ctx, begin("T1"))
	require.Nil(t, serr)
	require.Equal(t, `200 {"echo":"x-1"}`, p.postTo(t, "/own-1", "x-1"))
	bound, _ := a.TestVariables()
	require.Equal(t, "key=x-1", keyNames(bound), "T1 holds what its own call bound")
	_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: "T1", CanSkip: true, Outcome: models.ScopeOutcomePassed})
	require.Nil(t, serr)
	_, serr = a.ProvenBegin(ctx, begin("T2"))
	require.Nil(t, serr)
	bound, _ = a.TestVariables()
	require.Empty(t, bound, "T2 begins with T1's bindings")
	got := p.postTo(t, "/use-2", "x-1")
	require.False(t, strings.HasPrefix(got, "200 "), "T2's call, which only uses key, was answered %s with T1's value", got)
	require.Equal(t, 2, p.opened, "a test opened without its variables")
	require.Zero(t, p.served, "a test opened without its variables")
}

// requestServingProxy is a servingProxy whose learn step reads a test case's
// own request (coreAgent.TestRequestTaker): it notes each request it is
// given, and whose view the store showed as it was.
type requestServingProxy struct {
	*servingProxy
	given []string
}

func (p *requestServingProxy) BeginTestCaseCapture()    {}
func (p *requestServingProxy) ContinueTestCaseCapture() {}

func (p *requestServingProxy) TakeTestRequest(req *models.TestRequest) {
	name := "none"
	if req != nil {
		name = req.Test
	}
	view := "the pool's"
	if snap, ok := p.mm.RoundSnapshot(integrations.RoundQuery{}); ok && snap.Test != "" {
		view = snap.Test + "'s"
	}
	p.given = append(p.given, "request "+name+" while the store showed "+view+" view")
}

var _ coreAgent.TestRequestTaker = (*requestServingProxy)(nil)

// Under exact serving a keploy test case's opening hands its request to the
// learn step before the store installs the test's view, whatever the
// opening's outcome: the calls that waited for it in the gap since its
// capture window opened (learn.Tracker.AwaitRequest) are released, and read
// as calls made after the request. One the replay sends without a request
// (a keploy older than its agent) is handed as none, which the learn step
// reads as a request it could not read. An opening that never handed it
// left every call in the gap waiting until the window closed, then refused.
// The test's end hands nothing.
func TestAnExactOpeningGivesTheLearnStepItsRequestBeforeTheTestsView(t *testing.T) {
	for _, tc := range []struct {
		name string
		req  *models.TestRequest
		want string
	}{
		{"with its request", &models.TestRequest{Test: "test-1", Parts: []models.TestRequestPart{{Name: "url", Recorded: "/own-1", Sent: "/own-1"}}},
			"request test-1 while the store showed the pool's view"},
		{"from a keploy older than its agent", nil, "request none while the store showed the pool's view"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := wireAgent(t, models.MODE_TEST)
			p := &requestServingProxy{servingProxy: newServingProxy()}
			a.Proxy = p
			ctx := context.Background()
			require.NoError(t, a.StoreMocks(ctx, nil, []*models.Mock{keyMock("own-1", "/own-1", false, t0)}))
			require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
				AfterTime: models.BaseTime, BeforeTime: time.Now(),
				Exact: &models.ExactServing{Stage: true},
			}))
			require.Empty(t, p.given, "the set's staging handed the learn step a request")
			require.NoError(t, a.OpenTestCase(ctx, models.MockFilterParams{Exact: &models.ExactServing{Test: "test-1", Owned: []string{"own-1"}}, TestRequest: tc.req}))
			require.Equal(t, []string{tc.want}, p.given, "the exact opening's request, handed to the learn step before the test's view")
			snap, ok := p.mm.RoundSnapshot(integrations.RoundQuery{})
			require.True(t, ok)
			require.Equal(t, "test-1", snap.Test, "the opening installed test-1's view")
			require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{Exact: &models.ExactServing{}}))
			require.Equal(t, []string{tc.want}, p.given, "the test's end handed the learn step a request")
		})
	}
}

// servesLogProxy is servingProxy that logs, in order, each settle's first
// read (Accepted), each test case it serves and each pool.
type servesLogProxy struct {
	*servingProxy
	lmu    sync.Mutex
	events []string
}

func (p *servesLogProxy) log(e string) { p.lmu.Lock(); p.events = append(p.events, e); p.lmu.Unlock() }
func (p *servesLogProxy) logged() []string {
	p.lmu.Lock()
	defer p.lmu.Unlock()
	return append([]string(nil), p.events...)
}
func (p *servesLogProxy) Accepted() (uint64, error) {
	p.log("settle")
	return p.servingProxy.Accepted()
}
func (p *servesLogProxy) ServeExactTest(test string, owned []*models.Mock) error {
	p.log("serve " + test)
	return p.servingProxy.ServeExactTest(test, owned)
}
func (p *servesLogProxy) ServeExactPool(key string, names []string) error {
	p.log("pool")
	return p.servingProxy.ServeExactPool(key, names)
}

// learnEndProxy is servesLogProxy whose learn step a filter can end
// (coreAgent.LearnEndSetter), on its mock manager, logged.
type learnEndProxy struct{ servesLogProxy }

func (p *learnEndProxy) SetLearnEnded(ended bool) error {
	p.log(fmt.Sprintf("learn-ended=%v", ended))
	p.mm.SetLearnEnded(ended)
	return nil
}

// A keploy test filter says whether the set's learn step has ended (a retry
// cycle of record's full round, models.MockFilterParams.LearnEnded), and the
// agent sets it on its proxy first: before the filter settles anything or
// serves anything, so no call read after the filter is paired or learned. It
// stays ended for the set, whatever a later filter says: only the next set's
// staging takes it back up. A proxy that cannot end its learn step
// refuses a filter that asks it to, and serves nothing of it.
func TestAKeployTestFilterEndsTheLearnStepBeforeItSettlesOrServes(t *testing.T) {
	ctx := context.Background()
	mocks := []*models.Mock{pingMock("mock-1", "/ping", "ok", t0)}
	stage := models.MockFilterParams{AfterTime: models.BaseTime, BeforeTime: time.Now(), Exact: &models.ExactServing{Stage: true}}

	a, _ := wireAgent(t, models.MODE_TEST)
	p := &learnEndProxy{servesLogProxy{servingProxy: newServingProxy()}}
	a.Proxy = p
	require.NoError(t, a.StoreMocks(ctx, nil, mocks))
	require.NoError(t, a.UpdateMockParams(ctx, stage))
	require.False(t, p.mm.LearnEnded(), "the set's staging leaves the learn step on")
	for _, f := range []struct {
		params models.MockFilterParams
		served string
	}{
		{models.MockFilterParams{Exact: &models.ExactServing{Test: "test-1"}, LearnEnded: true}, "serve test-1"},
		{models.MockFilterParams{Exact: &models.ExactServing{}, LearnEnded: true}, "pool"},
	} {
		from := len(p.logged())
		require.NoError(t, a.UpdateMockParams(ctx, f.params))
		got := p.logged()[from:]
		require.NotEmpty(t, got)
		require.Equal(t, "learn-ended=true", got[0], "the learn step ends before the filter settles or serves: %v", got)
		require.Contains(t, got, "settle", "the filter settles the calls made before it: %v", got)
		require.Contains(t, got, f.served, "the filter is served: %v", got)
		require.True(t, p.mm.LearnEnded(), "the learn step stays ended for the rest of the set")
	}
	// A later filter that does not say it (an older or another client)
	// leaves it ended: only a staging takes it back up.
	require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{Exact: &models.ExactServing{Test: "test-1"}}))
	require.True(t, p.mm.LearnEnded(), "a filter that does not say the learn step ended takes it back up mid-set")
	require.NoError(t, a.UpdateMockParams(ctx, stage))
	require.False(t, p.mm.LearnEnded(), "the next set's staging takes the learn step back up")

	b, _ := wireAgent(t, models.MODE_TEST)
	q := &servesLogProxy{servingProxy: newServingProxy()}
	b.Proxy = q
	require.NoError(t, b.StoreMocks(ctx, nil, mocks))
	require.NoError(t, b.UpdateMockParams(ctx, stage))
	from := len(q.logged())
	err := b.UpdateMockParams(ctx, models.MockFilterParams{Exact: &models.ExactServing{Test: "test-1"}, LearnEnded: true})
	require.ErrorContains(t, err, "cannot stop its learn step")
	require.Empty(t, q.logged()[from:], "a refused filter settles and serves nothing")
	require.NoError(t, b.UpdateMockParams(ctx, models.MockFilterParams{Exact: &models.ExactServing{Test: "test-1"}}),
		"a filter that does not ask to end it is served as before")
}

// keptOwnedProxy is learnEndProxy that keeps, by test, the own mocks each
// test it serves is served.
type keptOwnedProxy struct {
	learnEndProxy
	owned map[string][][]*models.Mock
}

func (p *keptOwnedProxy) ServeExactTest(test string, owned []*models.Mock) error {
	p.lmu.Lock()
	p.owned[test] = append(p.owned[test], owned)
	p.lmu.Unlock()
	return p.learnEndProxy.ServeExactTest(test, owned)
}

// SetKeptLearning implements coreAgent.KeptLearningSetter on the real mock
// manager, as the proxy does.
func (p *keptOwnedProxy) SetKeptLearning(l *learn.KeptLearning) error {
	p.log("kept-learning")
	p.mm.SetKeptLearning(l)
	return nil
}

// stagedNamed is the recording named name the manager's reads hand out, of
// every tier; nil when none shows it.
func stagedNamed(t *testing.T, mm *proxyPkg.MockManager, name string) *models.Mock {
	t.Helper()
	f, err := mm.GetFilteredMocks()
	require.NoError(t, err)
	u, err := mm.GetUnFilteredMocks()
	require.NoError(t, err)
	for _, mk := range append(f, u...) {
		if mk.Name == name {
			return mk
		}
	}
	return nil
}

// A test set's retry cycles are served its recordings with what its first
// cycle learned on them (models.MockFilterParams.Learned), as the next
// keploy test reads them once it is persisted: a test that passed in the
// first cycle only through learned drift is judged with it again, never
// failed (a false red) for learning the retry cycles do not take. That holds
// for a test's own recordings whether the agent holds them resident or on
// disk, and on a copy: the store's recording is not changed. It holds for
// the recordings the proxy staged at the set's start too, the pool's: the
// pool the retry cycles are served between tests carries it, through every
// later filter of the set, each of which says the learn step ended and
// carries none: the retry cycle's test cases, or the deferred streaming
// pass's, and the pool between them. The learning comes only with the learn
// step ended: on a filter that does not end it, it is refused, and nothing
// is served. A proxy that cannot put it on its staged recordings is refused
// before anything is loaded.
func TestARetryCycleIsServedTheRecordingsWithWhatTheFirstCycleLearned(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	ctx := context.Background()
	learned := []models.MockState{
		{Name: "mock-1", ReqBodyNoise: map[string][]string{"body.at": {}}},
		{Name: "mock-pool", ReqBodyNoise: map[string][]string{"body.beat": {}}},
	}
	for _, onDisk := range []bool{false, true} {
		t.Run(fmt.Sprintf("onDisk=%v", onDisk), func(t *testing.T) {
			p := &keptOwnedProxy{learnEndProxy: learnEndProxy{servesLogProxy{servingProxy: newServingProxy()}}, owned: map[string][][]*models.Mock{}}
			mock := pingMock("mock-1", "/ping", "ok", t0)
			pool := pingMock("mock-pool", "/beat", "ok", t0.Add(-time.Minute))
			stage := models.MockFilterParams{AfterTime: models.BaseTime, BeforeTime: t0.Add(2 * time.Hour), FirstRecordedTestStart: t0, StrictMockWindow: true, Exact: &models.ExactServing{Stage: true, Pool: []string{"mock-pool"}}}
			a, _ := wireAgent(t, models.MODE_TEST)
			a.Proxy = p
			if onDisk {
				a.clientMocks.Store(uint64(0), diskAgent(t, p, mock, pool).storage())
			} else {
				require.NoError(t, a.StoreMocks(ctx, []*models.Mock{mock, pool}, nil))
			}
			require.NoError(t, a.UpdateMockParams(ctx, stage))
			first := stagedNamed(t, p.mm, "mock-pool")
			require.NotNil(t, first, "the set's pool is served between tests")
			require.NotContains(t, first.Spec.ReqBodyNoise, "body.beat", "the first cycle is served the pool's recording as recorded")
			open := models.MockFilterParams{Exact: &models.ExactServing{Test: "test-1", Owned: []string{"mock-1"}}}
			require.NoError(t, a.UpdateMockParams(ctx, open))
			require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{Exact: &models.ExactServing{}}))

			from := len(p.logged())
			err := a.UpdateMockParams(ctx, models.MockFilterParams{Exact: &models.ExactServing{}, Learned: learned})
			require.ErrorContains(t, err, "does not end its learn step")
			require.Empty(t, p.logged()[from:], "a refused filter settles and serves nothing")

			require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{Exact: &models.ExactServing{}, LearnEnded: true, Learned: learned}))
			retry := stagedNamed(t, p.mm, "mock-pool")
			require.NotNil(t, retry, "the retry cycle is served the set's pool between tests")
			require.Contains(t, retry.Spec.ReqBodyNoise, "body.beat", "the retry cycle is served the pool's recording without what the first cycle learned on it")
			require.Same(t, retry, stagedNamed(t, p.mm, "mock-pool"), "a staged recording read again is not the same learned copy")
			require.NotContains(t, first.Spec.ReqBodyNoise, "body.beat", "the staged recording itself was changed")
			open.LearnEnded = true
			require.NoError(t, a.UpdateMockParams(ctx, open))
			// Every filter after says the learn step ended, and carries no
			// learning: the test case it opens (above) and the pool after it,
			// a retry cycle's or the deferred streaming pass's, are served
			// the kept learning all the same, until the next staging.
			require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{Exact: &models.ExactServing{}, LearnEnded: true}))
			after := stagedNamed(t, p.mm, "mock-pool")
			require.NotNil(t, after, "the pool is served between test cases")
			require.Contains(t, after.Spec.ReqBodyNoise, "body.beat", "the pool after a test case opened with the learn step ended is served its recording without what the first cycle learned on it")
			served := p.owned["test-1"]
			require.Len(t, served, 2, "test-1 opened twice")
			require.Len(t, served[0], 1)
			require.NotContains(t, served[0][0].Spec.ReqBodyNoise, "body.at", "the first cycle is served the recording as recorded")
			require.Len(t, served[1], 1)
			require.Contains(t, served[1][0].Spec.ReqBodyNoise, "body.at", "the retry cycle is served test-1's own recording without what the first cycle learned on it")
			require.Nil(t, mock.Spec.ReqBodyNoise, "the store's recording itself was changed")
		})
	}
	t.Run("a proxy that cannot carry it on its staged recordings", func(t *testing.T) {
		p := &learnEndProxy{servesLogProxy{servingProxy: newServingProxy()}}
		mock := pingMock("mock-1", "/ping", "ok", t0)
		a, _ := wireAgent(t, models.MODE_TEST)
		a.Proxy = p
		require.NoError(t, a.StoreMocks(ctx, []*models.Mock{mock}, nil))
		require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{AfterTime: models.BaseTime, BeforeTime: t0.Add(2 * time.Hour), FirstRecordedTestStart: t0, StrictMockWindow: true, Exact: &models.ExactServing{Stage: true}}))
		err := a.UpdateMockParams(ctx, models.MockFilterParams{Exact: &models.ExactServing{}, LearnEnded: true, Learned: learned})
		require.ErrorContains(t, err, "cannot serve the staged recordings")
		s := a.storage()
		for _, tier := range [][]*models.Mock{s.filtered, s.unfiltered} {
			for _, mk := range tier {
				require.Same(t, mock, mk, "a refused filter loaded the learning on the agent's store")
			}
		}
	})
}

// storage is the agent's stored mocks.
func (a *Agent) storage() *ClientMockStorage {
	v, _ := a.clientMocks.Load(uint64(0))
	s, _ := v.(*ClientMockStorage)
	return s
}

func TestServePoolAheadAndTrailingSeparatesEndedTestTrailingFromAhead(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	p := newServingProxy()
	a, _ := wireAgent(t, models.MODE_TEST)
	a.Proxy = p

	mUsed := pingMock("mock-t1-used", "/used", "used-ok", t0.Add(10*time.Millisecond))
	mTrail := pingMock("mock-t1-trail", "/trail", "trail-ok", t0.Add(20*time.Millisecond))
	mAhead := pingMock("mock-bg-ahead", "/bg", "bg-ok", t0.Add(30*time.Millisecond))
	mPool := pingMock("mock-pool", "/pool", "pool-ok", t0.Add(-10*time.Millisecond))
	mPool.Spec.Metadata = map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimeSession}
	mPool.DeriveLifetime()

	require.NoError(t, a.StoreMocks(ctx, []*models.Mock{mUsed, mTrail, mAhead}, []*models.Mock{mPool}))
	require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:              models.BaseTime,
		BeforeTime:             t0.Add(2 * time.Hour),
		FirstRecordedTestStart: t0,
		StrictMockWindow:       true,
		Exact:                  &models.ExactServing{Stage: true, Pool: []string{mPool.Name}},
	}))

	// Open test-1 and consume only mUsed, leaving mTrail unconsumed.
	require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
		Exact: &models.ExactServing{Test: "test-1", Owned: []string{mUsed.Name, mTrail.Name}},
	}))
	require.True(t, p.mm.DeleteFilteredMock(*mUsed), "test-1 must consume mUsed")

	// End test-1 into pool with mAhead in Ahead and [mUsed, mTrail] in Trailing.
	require.NoError(t, a.UpdateMockParams(ctx, models.MockFilterParams{
		Exact: &models.ExactServing{
			Ahead:    []string{mAhead.Name},
			Trailing: []string{mUsed.Name, mTrail.Name},
		},
	}))

	// OutsideTestPool exposes mAhead in ahead and NEVER exposes mTrail or mUsed.
	pool, ahead, ok := integrations.OutsideTestPool(p.mm, models.HTTP)
	require.True(t, ok)
	for _, mk := range append(pool, ahead...) {
		require.NotEqual(t, mTrail.Name, mk.Name, "OutsideTestPool must not leak trailing mock")
		require.NotEqual(t, mUsed.Name, mk.Name, "OutsideTestPool must not leak consumed mock")
	}
	require.Len(t, ahead, 1)
	require.Equal(t, mAhead.Name, ahead[0].Name)

	// OutsideTrailingPool exposes ONLY unconsumed mTrail (mUsed was skipped
	// before loading via ExactTestOutcome).
	trailing, trailOK := integrations.OutsideTrailingPool(p.mm, models.HTTP)
	require.True(t, trailOK)
	require.Len(t, trailing, 1)
	require.Equal(t, mTrail.Name, trailing[0].Name)

	// Trailing recording is consumable once (including with ServedIn == 0),
	// then refused on repeat.
	rawTrail := *mTrail
	rawTrail.TestModeInfo.ServedIn = 0
	require.True(t, p.mm.DeleteFilteredMock(rawTrail), "first trailing consume must succeed")
	require.False(t, p.mm.DeleteFilteredMock(rawTrail), "second trailing consume must be refused")
}
