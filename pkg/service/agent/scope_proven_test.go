//go:build linux

package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/keploy/shlex"
	"github.com/stretchr/testify/require"
	"go.keploy.io/server/v3/config"
	coreAgent "go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// The tests' agent is this test process, which also claims as the test
// process: the agent's refusal of its own claims is tested by itself.
func init() { agentPID = -1 }

// wireProxy is the part of the proxy the proven wire reads: the misses, the
// per-test capture window, the staging, and exact serving, whose consumption
// a test drives by counting answers in served.
type wireProxy struct {
	coreAgent.Proxy
	// Every call is in hand and answered when a test settles.
	settledProxy
	mu        sync.Mutex
	misses    []models.UnmatchedCall
	missErr   error
	served    map[string]uint64
	continues int
	// withdraws counts the windows taken back; order is what the capture
	// window and exact serving were told, in order: "continue", "withdraw",
	// "serve <test>".
	withdraws int
	order     []string
	// exactTest and exactNames are what exact serving was last told to
	// serve: an open test and its test mocks, or ("", the pool slice);
	// atServe is served when the test opened. setErr fails serving.
	exactTest  string
	exactNames []string
	// lastTest and lastNames are the latest test opened, open or ended: its
	// outcome is read after it stops being served.
	lastTest  string
	lastNames []string
	atServe   map[string]uint64
	setErr    error
	// poolNames are the names the agent last handed the proxy as the pool's
	// (SetPoolNames), nil until it did.
	poolNames []string
	// poolOwners are the owners handed with them (the key of each test-listed
	// mock's process), nil until they were.
	poolOwners map[string]string
	// poolTests is the scope table handed with them (the mocks each test
	// lists), nil until it was.
	poolTests map[string][]string
	// failPools fails that many pool serves, then serves again.
	failPools int
	// staged counts the stagings (SetMocks).
	staged int
	// skippedReads are the skipped tests' reads that answered the latest
	// test opened (ExactTestSkippedReads); skippedOf, when set, is the test
	// it names instead of that one.
	skippedReads []string
	skippedOf    string
	// seeded are the recorded test windows last seeded
	// (SeedRecordedWindows), and seededAt the stagings made before.
	seeded   []models.TestWindow
	seededAt int
	// appClock is the app clock the agent last handed the proxy
	// (SetAppClock), nil until it did.
	appClock func(time.Time) (time.Time, bool)
	// learnEnded is what the agent last said of the learn step
	// (SetLearnEnded), learnErr fails saying it, and sessions are the
	// sessions started (Mock).
	learnEnded bool
	learnErr   error
	sessions   []models.OutgoingOptions
	// learnHeld is what the agent last said of the learn step's hold
	// (SetLearnHeld), and holdErr fails saying it.
	learnHeld bool
	holdErr   error
}

// Mock starts a mock-serving session.
func (p *wireProxy) Mock(_ context.Context, opts models.OutgoingOptions) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sessions = append(p.sessions, opts)
	p.learnEnded = false
	p.learnHeld = false
	return nil
}

// SetLearnHeld takes whether the session's learn step is held.
func (p *wireProxy) SetLearnHeld(held bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.holdErr != nil {
		return p.holdErr
	}
	p.learnHeld = held
	p.order = append(p.order, fmt.Sprintf("learn held %v", held))
	return nil
}

// SetLearnEnded takes whether the session's learn step has ended.
func (p *wireProxy) SetLearnEnded(ended bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.learnErr != nil {
		return p.learnErr
	}
	p.learnEnded = ended
	p.order = append(p.order, fmt.Sprintf("learn ended %v", ended))
	return nil
}

func (p *wireProxy) SetAppClock(f func(time.Time) (time.Time, bool)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.appClock = f
}

func (p *wireProxy) GetMockErrors(context.Context) ([]models.UnmatchedCall, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.missErr != nil {
		return nil, p.missErr
	}
	out := p.misses
	p.misses = nil
	return out, nil
}

func (p *wireProxy) ContinueTestErrorCapture() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.continues++
	p.order = append(p.order, "continue")
}

func (p *wireProxy) WithdrawTestErrorCapture() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.withdraws++
	p.order = append(p.order, "withdraw")
}

// SeedRecordedWindows takes the set's recorded test windows.
func (p *wireProxy) SeedRecordedWindows(ws []models.TestWindow) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seeded, p.seededAt = ws, p.staged
}

// SetMocks takes a staging of the replay's mocks.
func (p *wireProxy) SetMocks(_ context.Context, _, _ []*models.Mock) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.staged++
	return nil
}

func (p *wireProxy) ServeExactTest(test string, owned []*models.Mock) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.setErr != nil {
		return p.setErr
	}
	p.exactTest, p.exactNames = test, nil
	p.order = append(p.order, "serve "+test)
	for _, m := range owned {
		p.exactNames = append(p.exactNames, m.Name)
	}
	p.lastTest, p.lastNames = test, append([]string(nil), p.exactNames...)
	p.atServe = make(map[string]uint64, len(p.served))
	for k, v := range p.served {
		p.atServe[k] = v
	}
	return nil
}

// The agent finds the capability by a type assertion: a signature that
// drifts from it would leave the pool unnamed with no build error.
var _ coreAgent.PoolNamesSetter = (*wireProxy)(nil)

func (p *wireProxy) SetPoolNames(names []string, owners map[string]string, tests map[string][]string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.poolNames = append([]string{}, names...)
	sort.Strings(p.poolNames)
	p.poolOwners = owners
	p.poolTests = tests
	return nil
}

func (p *wireProxy) ServeExactPool(_ string, names []string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.setErr != nil {
		return p.setErr
	}
	if p.failPools > 0 {
		p.failPools--
		return errors.New("the proxy refused the pool")
	}
	p.exactTest, p.exactNames = "", append([]string(nil), names...)
	return nil
}

// ExactTestOutcome: of the latest test opened, a test mock answered when
// served moved since that test opened.
func (p *wireProxy) ExactTestOutcome() (string, []string, []string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.lastTest == "" {
		return "", nil, nil, true
	}
	var consumed, unconsumed []string
	for _, n := range p.lastNames {
		if p.served[n] > p.atServe[n] {
			consumed = append(consumed, n)
		} else {
			unconsumed = append(unconsumed, n)
		}
	}
	return p.lastTest, consumed, unconsumed, true
}

var _ coreAgent.ExactSkippedReadsReader = (*wireProxy)(nil)

// ExactTestSkippedReads names the latest test opened, or skippedOf, with
// skippedReads.
func (p *wireProxy) ExactTestSkippedReads() (string, []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	test := p.lastTest
	if p.skippedOf != "" {
		test = p.skippedOf
	}
	return test, append([]string(nil), p.skippedReads...)
}

// exactless cannot serve each test exactly.
type exactless struct{ coreAgent.Proxy }

func (exactless) GetMockErrors(context.Context) ([]models.UnmatchedCall, error) { return nil, nil }

// captureless serves exactly but cannot keep each test's misses apart.
type captureless struct{ coreAgent.Proxy }

func (captureless) ServeExactTest(string, []*models.Mock) error { return nil }
func (captureless) ServeExactPool(string, []string) error       { return nil }
func (captureless) ExactTestOutcome() (string, []string, []string, bool) {
	return "", nil, nil, true
}

// wireAgent is an agent whose CLI (its registered client) is this test
// process's parent, so the test process and its children are the run's. The
// proven switch is on: the wire is served only under it.
func wireAgent(t *testing.T, mode models.Mode) (*Agent, *wireProxy) {
	t.Setenv(provenswitch.Env, "1")
	p := &wireProxy{served: map[string]uint64{}}
	cfg := &config.Config{}
	cfg.Agent.Mode = mode
	cfg.Agent.ClientNSPID = uint32(os.Getppid())
	// Hooks that count capture losses and have lost nothing, marked as a
	// session start marks them (resetSession), and that count the
	// connections completed to the proxy (settle_proven.go).
	a := &Agent{logger: zap.NewNop(), Proxy: p, config: cfg, Hooks: &countHooks{}}
	a.proven.losses = a.markCaptureLosses(context.Background())
	return a, p
}

func begin(name string) models.ScopeReq { return models.ScopeReq{Name: name, CanSkip: true} }

// claimSelf claims the run for this test process with key "o", so its
// tests' IDs are o::<name>.
func claimSelf(t *testing.T, a *Agent) {
	t.Helper()
	_, serr := a.ClaimInstance(context.Background(), models.InstanceReq{Key: "o"}, os.Getpid())
	require.Nil(t, serr)
}

func windowOf(t *testing.T, a *Agent, id string) models.ScopeWindow {
	t.Helper()
	ws, err := a.FinalScopeWindows(context.Background())
	require.NoError(t, err)
	for _, w := range ws {
		if w.Name == id {
			return w
		}
	}
	t.Fatalf("no window %q in %+v", id, ws)
	return models.ScopeWindow{}
}

// child starts a process that runs until killed: another test process.
func child(t *testing.T) *exec.Cmd {
	t.Helper()
	c := exec.Command("sleep", "3600")
	require.NoError(t, c.Start())
	t.Cleanup(func() {
		_ = c.Process.Kill()
		_, _ = c.Process.Wait()
	})
	return c
}

func kill(t *testing.T, c *exec.Cmd) {
	t.Helper()
	require.NoError(t, c.Process.Kill())
	_, _ = c.Process.Wait() // reaped: no zombie left to look alive
}

// One test process at a time: a claim while another claimer runs is
// refused, whether or not a test is open.
func TestAClaimWhileAnotherClaimerRunsIsRefused(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_RECORD)
	ctx := context.Background()
	other := child(t)
	_, serr := a.ClaimInstance(ctx, models.InstanceReq{Key: "a"}, other.Process.Pid)
	require.Nil(t, serr)
	_, serr = a.ClaimInstance(ctx, models.InstanceReq{Key: "b"}, os.Getpid())
	require.NotNil(t, serr)
	require.Equal(t, models.ScopeErrOneTestProcess, serr.Code)
	require.Equal(t, http.StatusUnprocessableEntity, serr.Status)
	require.Equal(t, "run one test process at a time (go test -p 1, pytest without -n, jest --runInBand)", serr.Remedy,
		"this keploy runs one test worker: the fix names no worker count it would refuse")
}

// A claimer that exited with a test open: the test fails, and the next claim
// is accepted.
func TestAClaimerThatExitedFailsItsOpenTestAndFreesTheRun(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_RECORD)
	ctx := context.Background()
	gone := child(t)
	_, serr := a.ClaimInstance(ctx, models.InstanceReq{Key: "a"}, gone.Process.Pid)
	require.Nil(t, serr)
	_, serr = a.ProvenBegin(ctx, begin("TestCrash"))
	require.Nil(t, serr)
	kill(t, gone)

	_, serr = a.ClaimInstance(ctx, models.InstanceReq{Key: "b"}, os.Getpid())
	require.Nil(t, serr, "the run is free once its claimer exited")
	w := windowOf(t, a, "a::TestCrash")
	require.Equal(t, models.ScopeOutcomeFailed, w.Outcome)
	require.NotNil(t, w.Evidence)
	require.Contains(t, w.Evidence.Reason, "exited while the test was open")
}

// The run's windows, read after its test process exited mid-test, report
// the test failed.
func TestTheWindowsReportATestWhoseProcessExitedAsFailed(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	ctx := context.Background()
	proc := child(t)
	_, serr := a.ClaimInstance(ctx, models.InstanceReq{Key: "k"}, proc.Process.Pid)
	require.Nil(t, serr)
	_, serr = a.ProvenBegin(ctx, begin("TestRunning"))
	require.Nil(t, serr)
	kill(t, proc)
	w := windowOf(t, a, "k::TestRunning")
	require.Equal(t, models.ScopeOutcomeFailed, w.Outcome)
	require.Contains(t, w.Evidence.Reason, "exited while the test was open")
}

// The windows are read at the run's end: a test whose process outlived the
// test command and never ended it fails too, never left out of them.
func TestATestStillOpenAtTheFinalReadFails(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	ctx := context.Background()
	proc := child(t)
	_, serr := a.ClaimInstance(ctx, models.InstanceReq{Key: "k"}, proc.Process.Pid)
	require.Nil(t, serr)
	_, serr = a.ProvenBegin(ctx, begin("TestLingering"))
	require.Nil(t, serr)
	w := windowOf(t, a, "k::TestLingering")
	require.Equal(t, models.ScopeOutcomeFailed, w.Outcome)
	require.Contains(t, w.Evidence.Reason, "outlived the test command")
}

// A test begun before its process claimed the run is refused: keploy cannot
// tell that the caller's calls are captured or mocked. The remedy names only
// the integrations that exist. Mutation: name keploy-pytest or @keploy/jest
// in it, or drop the by-hand claim or its key.
func TestABeginWithoutAClaimIsRefused(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	_, serr := a.ProvenBegin(context.Background(), begin("TestOrphan"))
	require.NotNil(t, serr)
	require.Equal(t, models.ScopeErrNotInRun, serr.Code)
	require.Equal(t, http.StatusUnprocessableEntity, serr.Status)
	// The remedy says how to claim, with or without an integration.
	require.Contains(t, serr.Remedy, "go-sdk keploytest and @keploy/playwright do; a framework with neither claims it by hand (POST /agent/instance with its package folder, relative to the project, as key)")
	for _, never := range []string{"keploy-pytest", "@keploy/jest"} {
		require.NotContains(t, serr.Remedy, never)
	}
	ws, err := a.FinalScopeWindows(context.Background())
	require.NoError(t, err)
	require.Empty(t, ws, "the refused begin opened nothing")
}

// Misses made before a new test process claims the run were made by the
// run's earlier processes: they stay in the run's misses and are charged to
// none of the new process's tests.
func TestMissesMadeBeforeAClaimAreTheRunsNotATests(t *testing.T) {
	a, p := wireAgent(t, models.MODE_TEST)
	ctx := context.Background()
	first := child(t)
	_, serr := a.ClaimInstance(ctx, models.InstanceReq{Key: "a"}, first.Process.Pid)
	require.Nil(t, serr)
	_, serr = a.ProvenBegin(ctx, begin("TestA"))
	require.Nil(t, serr)
	_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: "TestA", Outcome: "passed"})
	require.Nil(t, serr)
	p.misses = []models.UnmatchedCall{{Protocol: "HTTP", ActualSummary: "GET /teardown"}}
	kill(t, first)

	_, serr = a.ClaimInstance(ctx, models.InstanceReq{Key: "b"}, os.Getpid())
	require.Nil(t, serr)
	_, serr = a.ProvenBegin(ctx, begin("TestB"))
	require.Nil(t, serr)
	e, serr := a.ProvenEnd(ctx, models.ScopeReq{Name: "TestB", Outcome: "passed"})
	require.Nil(t, serr)
	require.Empty(t, e.Action, "a miss the earlier process made failed the new process's test")
	require.Equal(t, models.ScopeOutcomePassed, windowOf(t, a, "b::TestB").Outcome)
	all, err := a.GetMockErrors(ctx)
	require.NoError(t, err)
	require.Len(t, all, 1, "the miss stays in the run's misses")
}

// A begin judged at its end against the counts it began with: a mapped mock
// that answered before the test began, and not during it, was not made by it.
func TestAnEndJudgesAgainstTheCountsAtItsBegin(t *testing.T) {
	a, p := wireAgent(t, models.MODE_TEST)
	ctx := context.Background()
	storeMocks(a, httpMock("mock-1", "POST", "http://127.0.0.1:18282/audit"))
	a.scopeTable = map[string][]string{"o::TestA": {"mock-1"}}
	p.served = map[string]uint64{"mock-1": 1} // answered an earlier test
	claimSelf(t, a)
	_, serr := a.ProvenBegin(ctx, begin("TestA"))
	require.Nil(t, serr)
	e, serr := a.ProvenEnd(ctx, models.ScopeReq{Name: "TestA", Outcome: "passed"})
	require.Nil(t, serr)
	require.Equal(t, models.ScopeActionFail, e.Action)
	require.Contains(t, e.Reason, "recorded call POST 127.0.0.1:18282/audit (mock-1) was never made")
}

// A replayed test keploy fails for a recorded call it never made says, on its
// evidence, whether its own harness had failed it already: such a call may be
// one it never reached. A failure keploy imposes (a test the run cut) is not
// the test's own.
func TestAnEndSaysWhetherTheTestFailedOnItsOwn(t *testing.T) {
	for _, c := range []struct {
		outcome string
		own     bool
	}{{"failed", true}, {"passed", false}} {
		t.Run(c.outcome, func(t *testing.T) {
			a, _ := wireAgent(t, models.MODE_TEST)
			ctx := context.Background()
			storeMocks(a, httpMock("mock-1", "POST", "http://127.0.0.1:18282/audit"))
			a.scopeTable = map[string][]string{"o::TestA": {"mock-1"}}
			claimSelf(t, a)
			_, serr := a.ProvenBegin(ctx, begin("TestA"))
			require.Nil(t, serr)
			e, serr := a.ProvenEnd(ctx, models.ScopeReq{Name: "TestA", Outcome: c.outcome})
			require.Nil(t, serr)
			require.Equal(t, models.ScopeActionFail, e.Action)
			w := windowOf(t, a, "o::TestA")
			require.NotNil(t, w.Evidence)
			require.Equal(t, []string{"mock-1"}, w.Evidence.Unconsumed)
			require.Equal(t, c.own, w.Evidence.FailedOnItsOwn)
		})
	}
	// A test that met keploy's error answer to a call (a miss) may have failed
	// on that answer, so its harness's failure is not its own, and the
	// recorded call it did not make stays its evidence.
	t.Run("failed beside a miss", func(t *testing.T) {
		a, p := wireAgent(t, models.MODE_TEST)
		ctx := context.Background()
		storeMocks(a, httpMock("mock-1", "POST", "http://127.0.0.1:18282/audit"))
		a.scopeTable = map[string][]string{"o::TestA": {"mock-1"}}
		claimSelf(t, a)
		_, serr := a.ProvenBegin(ctx, begin("TestA"))
		require.Nil(t, serr)
		p.misses = []models.UnmatchedCall{{Protocol: "HTTP", ActualSummary: "POST /audit", Destination: "127.0.0.1:18282"}}
		e, serr := a.ProvenEnd(ctx, models.ScopeReq{Name: "TestA", Outcome: "failed"})
		require.Nil(t, serr)
		require.Equal(t, models.ScopeActionFail, e.Action)
		w := windowOf(t, a, "o::TestA")
		require.NotNil(t, w.Evidence)
		require.Len(t, w.Evidence.Misses, 1)
		require.Equal(t, []string{"mock-1"}, w.Evidence.Unconsumed)
		require.False(t, w.Evidence.FailedOnItsOwn, "a test keploy failed a call of did not fail on its own")
	})
	// keploy's own failure of a test it closes (why) is not the test's.
	a, _ := wireAgent(t, models.MODE_TEST)
	ctx := context.Background()
	storeMocks(a, httpMock("mock-1", "POST", "http://127.0.0.1:18282/audit"))
	a.scopeTable = map[string][]string{"o::TestA": {"mock-1"}}
	claimSelf(t, a)
	_, serr := a.ProvenBegin(ctx, begin("TestA"))
	require.Nil(t, serr)
	ev, outcome, err := a.closeOpen(ctx, "o::TestA", models.ScopeOutcomeFailed, time.Now(), "the test process exited")
	require.NoError(t, err)
	require.Equal(t, models.ScopeOutcomeFailed, outcome)
	require.NotNil(t, ev)
	require.Equal(t, []string{"mock-1"}, ev.Unconsumed)
	require.False(t, ev.FailedOnItsOwn)
}

// A recording keploy's judging marked served, not required is not charged when
// the test that lists it did not make its call; a mark another test's table
// carries charges this one as before, and so does a mark on another name.
func TestARecordingMarkedNotRequiredIsNotChargedInItsOwnTestOnly(t *testing.T) {
	for _, c := range []struct {
		name    string
		marked  map[string][]string
		charged bool
	}{
		{"marked in its own test", map[string][]string{"o::TestA": {"mock-1"}}, false},
		{"marked in another test", map[string][]string{"o::TestB": {"mock-1"}}, true},
		{"another name marked", map[string][]string{"o::TestA": {"mock-2"}}, true},
		{"none marked", nil, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			a, p := wireAgent(t, models.MODE_TEST)
			ctx := context.Background()
			storeMocks(a, httpMock("mock-1", "POST", "http://127.0.0.1:18282/audit"))
			a.scopeTable = map[string][]string{"o::TestA": {"mock-1"}}
			p.served = map[string]uint64{"mock-1": 1} // answered an earlier test
			require.NoError(t, a.SetScopeNotRequired(ctx, c.marked))
			claimSelf(t, a)
			_, serr := a.ProvenBegin(ctx, begin("TestA"))
			require.Nil(t, serr)
			e, serr := a.ProvenEnd(ctx, models.ScopeReq{Name: "TestA", Outcome: "passed"})
			require.Nil(t, serr)
			if !c.charged {
				require.Empty(t, e.Action, "a recording marked served, not required failed its test: %s", e.Reason)
				require.Equal(t, models.ScopeOutcomePassed, windowOf(t, a, "o::TestA").Outcome)
				return
			}
			require.Equal(t, models.ScopeActionFail, e.Action)
			require.Contains(t, e.Reason, "recorded call POST 127.0.0.1:18282/audit (mock-1) was never made")
		})
	}
}

// One scope table carries the skipped tests' reads and the marks, installed
// one after the other (the route: the reads, then the marks); neither install
// clears the other. The marked recording is still not charged after the
// reads are installed again, and the reads are still the skipped test's
// after the marks are installed.
func TestTheSkippedReadsAndTheMarksSurviveEachOthersInstall(t *testing.T) {
	a, p := wireAgent(t, models.MODE_TEST)
	ctx := context.Background()
	storeMocks(a, httpMock("mock-1", "POST", "http://127.0.0.1:18282/audit"))
	a.scopeTable = map[string][]string{"o::TestA": {"mock-1"}}
	p.served = map[string]uint64{"mock-1": 1} // answered an earlier test
	require.NoError(t, a.SetScopeSkippedReads(ctx, map[string]string{"mock-pat": "o::TestCRUD"}))
	require.NoError(t, a.SetScopeNotRequired(ctx, map[string][]string{"o::TestA": {"mock-1"}}))
	require.Equal(t, map[string]string{"mock-pat": "o::TestCRUD"}, a.skippedReadTests(), "installing the marks cleared the skipped reads")
	require.NoError(t, a.SetScopeSkippedReads(ctx, map[string]string{"mock-pat": "o::TestCRUD"}))
	claimSelf(t, a)
	_, serr := a.ProvenBegin(ctx, begin("TestA"))
	require.Nil(t, serr)
	e, serr := a.ProvenEnd(ctx, models.ScopeReq{Name: "TestA", Outcome: "passed"})
	require.Nil(t, serr)
	require.Empty(t, e.Action, "installing the skipped reads cleared the marks: %s", e.Reason)
}

// A wire operation waiting for another ends with its caller's context: the
// CLI's final read is never stuck behind an operation it cannot see.
func TestAWaitForTheWireEndsWithItsContext(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	require.NoError(t, a.wire.lock(context.Background()))
	defer a.wire.unlock()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := a.FinalScopeWindows(ctx)
	require.ErrorIs(t, err, context.Canceled)
	_, serr := a.ClaimInstance(ctx, models.InstanceReq{Key: "o"}, os.Getpid())
	require.NotNil(t, serr)
	require.Equal(t, http.StatusServiceUnavailable, serr.Status)
	_, serr = a.ProvenBegin(ctx, begin("TestA"))
	require.NotNil(t, serr)
	_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: "TestA"})
	require.NotNil(t, serr)
}

// A claim from a process outside the run's own processes is refused: keploy
// does not intercept it.
func TestAClaimFromOutsideTheRunIsRefused(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	a.config.Agent.ClientNSPID = uint32(os.Getpid()) // the run is this process's own children
	stranger := os.Getppid()
	_, serr := a.ClaimInstance(context.Background(), models.InstanceReq{Key: "a"}, stranger)
	require.NotNil(t, serr)
	require.Equal(t, models.ScopeErrNotInRun, serr.Code)
	require.Contains(t, serr.Remedy, "keploy mock replay -c")
	_, serr = a.ClaimInstance(context.Background(), models.InstanceReq{Key: "a"}, child(t).Process.Pid)
	require.Nil(t, serr, "a child of the run's root is the run's")
}

func TestAClaimKeyWithTheIDSeparatorIsRefused(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	for _, key := range []string{"", "a::b", ":a", "a:", "/abs", "..", "../up", "a/../../b", "x/../..", "a/b/../../..", "a\x00b", "./orders", "orders/", "a//b"} {
		_, serr := a.ClaimInstance(context.Background(), models.InstanceReq{Key: key}, os.Getpid())
		require.NotNil(t, serr, key)
		require.Equal(t, models.ScopeErrBadRequest, serr.Code, key)
	}
}

func TestBeginWithoutCanSkipNeedsANewIntegration(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	_, serr := a.ProvenBegin(context.Background(), models.ScopeReq{Name: "TestA"})
	require.NotNil(t, serr)
	require.Equal(t, models.ScopeErrUpgradeIntegration, serr.Code)
	_, serr = a.ProvenBegin(context.Background(), models.ScopeReq{Name: "suite", CanSkip: true, Suite: true})
	require.NotNil(t, serr)
	require.Equal(t, models.ScopeErrUpgradeIntegration, serr.Code)
}

// Each upgrade_integration refusal of a harness that predates the wire (its
// begin, or the old wire's fields) names only the integrations of the wire
// that exist, go-sdk keploytest and @keploy/playwright, and what a framework
// with none does: one test process at a time, its calls made by hand. It
// used to tell users to upgrade keploy-pytest and @keploy/jest, which were
// never published. Mutation: put the old remedy back at any one refusal
// (the begin of a harness older than the wire, or the old wire's fields),
// or in models.ScopeUpgradeRemedy.
func TestAnUpgradeRefusalNamesOnlyIntegrationsThatExist(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	ctx := context.Background()
	claimSelf(t, a)
	for _, tc := range []struct {
		what string
		req  models.ScopeReq
	}{
		{"a begin without canSkip", models.ScopeReq{Name: "TestA"}},
		{"a suite begin", models.ScopeReq{Name: "suite", CanSkip: true, Suite: true}},
		{"a begin with a pid", models.ScopeReq{Name: "TestA", CanSkip: true, Pid: 4242}},
	} {
		_, serr := a.ProvenBegin(ctx, tc.req)
		require.NotNil(t, serr, tc.what)
		require.Equal(t, models.ScopeErrUpgradeIntegration, serr.Code, tc.what)
		requireOnlyRealIntegrations(t, serr.Remedy, tc.what)
	}
	_, serr := a.ProvenBegin(ctx, begin("TestA"))
	require.Nil(t, serr)
	_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: "TestA", Outcome: "passed", Dir: "/repo/o"})
	require.NotNil(t, serr)
	require.Equal(t, models.ScopeErrUpgradeIntegration, serr.Code)
	requireOnlyRealIntegrations(t, serr.Remedy, "an end with a dir")
}

func requireOnlyRealIntegrations(t *testing.T, remedy, what string) {
	t.Helper()
	for _, want := range []string{
		"go-sdk keploytest for go test", "@keploy/playwright for Playwright",
		"run one test process at a time", "makes the calls by hand",
		"claims the run (POST /agent/instance with its package folder, relative to the project, as key) before its first test",
		"begin with canSkip true, skips the test when the begin answers action skip",
		"never with pid, at, dir or suite",
	} {
		require.Contains(t, remedy, want, what)
	}
	for _, never := range []string{"keploy-pytest", "@keploy/jest"} {
		require.NotContains(t, remedy, never, what)
	}
}

func TestASecondOpenTestIsRefused(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	ctx := context.Background()
	claimSelf(t, a)
	_, serr := a.ProvenBegin(ctx, begin("TestA"))
	require.Nil(t, serr)
	_, serr = a.ProvenBegin(ctx, begin("TestB"))
	require.NotNil(t, serr)
	require.Equal(t, models.ScopeErrOneTestAtATime, serr.Code)
	require.Contains(t, serr.Message, "o::TestB began while o::TestA was still open")
	// The remedy names what exists: keploytest's Parallel and Run, never
	// the keploy mock codemod go command, which no keploy release has.
	// Mutation: put the codemod back in the remedy.
	require.Contains(t, serr.Remedy, "in Go, start parallel tests with keploytest.Parallel and subtests with keploytest.Run, which take turns; elsewhere, end each test before the next one begins")
	require.NotContains(t, serr.Remedy, "codemod")
	_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: "TestA", Outcome: "passed"})
	require.Nil(t, serr)
	_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: "TestA", Outcome: "passed"})
	require.NotNil(t, serr, "a test ends once")
	require.Equal(t, models.ScopeErrNotOpen, serr.Code)
}

func TestAReplayedListedTestIsSkippedWithItsReason(t *testing.T) {
	a, p := wireAgent(t, models.MODE_TEST)
	ctx := context.Background()
	_, serr := a.ClaimInstance(ctx, models.InstanceReq{Key: "orders"}, os.Getpid())
	require.Nil(t, serr)
	require.NoError(t, a.SetScopeSkips(ctx, map[string]string{"orders::TestToken": "flaky: replay_only"}, nil, nil, false, ""))

	b, serr := a.ProvenBegin(ctx, begin("TestToken"))
	require.Nil(t, serr)
	require.Equal(t, models.ScopeBeginResp{V: 1, Status: "ok", Action: models.ScopeActionSkip, Reason: "flaky: replay_only"}, b)
	require.Zero(t, p.continues, "a skipped test opens nothing")

	// Deny list: a test it does not name runs, and nothing is open after the skip.
	b, serr = a.ProvenBegin(ctx, begin("TestOther"))
	require.Nil(t, serr)
	require.Empty(t, b.Action)
	require.Equal(t, models.ScopeOutcomeGated, windowOf(t, a, "orders::TestToken").Outcome)
}

// A harness that ends a test it was told to skip with the outcome skipped
// confirms the skip: the end is answered ok, as often as it is sent, at
// Debug, and nothing else changes. A harness that crashes on an error answer
// (urllib raises on 409) would otherwise exit before its next test. Ending it
// with any other outcome is still refused: the harness ran a test keploy
// told it to skip.
func TestASkippedEndOfAGatedTestIsAccepted(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	core, logs := observer.New(zapcore.DebugLevel)
	a.logger = zap.New(core)
	ctx := context.Background()
	_, serr := a.ClaimInstance(ctx, models.InstanceReq{Key: "orders"}, os.Getpid())
	require.Nil(t, serr)
	require.NoError(t, a.SetScopeSkips(ctx, map[string]string{
		"orders::TestToken": "flaky: replay_only",
		"orders::TestRan":   "flaky: replay_only",
	}, nil, nil, false, ""))
	b, serr := a.ProvenBegin(ctx, begin("TestToken"))
	require.Nil(t, serr)
	require.Equal(t, models.ScopeActionSkip, b.Action)

	for i := 0; i < 2; i++ {
		e, serr := a.ProvenEnd(ctx, models.ScopeReq{Name: "TestToken", Outcome: "skipped"})
		require.Nil(t, serr, "end %d of a skipped test, said skipped", i+1)
		require.Equal(t, models.ScopeEndResp{V: models.ScopeProtocolVersion, Status: "ok"}, e)
	}
	// A runner's own spelling of skipped is skipped.
	_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: "TestToken", Outcome: "skip"})
	require.Nil(t, serr)
	require.Zero(t, logs.FilterLevelExact(zapcore.WarnLevel).Len(), "the harness did as it was told")
	require.Equal(t, 3, logs.FilterMessageSnippet("confirmed a skip").FilterLevelExact(zapcore.DebugLevel).Len())
	require.Empty(t, refusalCodes(a))

	// Every test that comes after runs as before.
	b, serr = a.ProvenBegin(ctx, begin("TestOther"))
	require.Nil(t, serr)
	require.Empty(t, b.Action)
	_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: "TestOther", Outcome: "passed"})
	require.Nil(t, serr)

	// Ran anyway: refused and warned, as before.
	b, serr = a.ProvenBegin(ctx, begin("TestRan"))
	require.Nil(t, serr)
	require.Equal(t, models.ScopeActionSkip, b.Action)
	for _, outcome := range []string{"passed", "failed", ""} {
		_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: "TestRan", Outcome: outcome})
		require.NotNil(t, serr, "outcome %q", outcome)
		require.Equal(t, models.ScopeErrNotOpen, serr.Code)
	}
	require.Equal(t, 1, logs.FilterMessageSnippet("told to skip").FilterLevelExact(zapcore.WarnLevel).Len())

	// Said skipped, for a test keploy never told to skip: refused, as before.
	_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: "TestNever", Outcome: "skipped"})
	require.NotNil(t, serr)
	require.Equal(t, models.ScopeErrNotOpen, serr.Code)
	require.Equal(t, models.ScopeOutcomeGated, windowOf(t, a, "orders::TestToken").Outcome, "still recorded not run")
}

// A skipped end of a gated test is the skip's confirmation while another
// test of the same worker is open: that test stays open, and its end judges
// it as usual.
func TestASkippedEndOfAGatedTestLeavesTheOpenTestOpen(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	ctx := context.Background()
	_, serr := a.ClaimInstance(ctx, models.InstanceReq{Key: "orders"}, os.Getpid())
	require.Nil(t, serr)
	require.NoError(t, a.SetScopeSkips(ctx, map[string]string{"orders::TestToken": "flaky: replay_only"}, nil, nil, false, ""))
	b, serr := a.ProvenBegin(ctx, begin("TestToken"))
	require.Nil(t, serr)
	require.Equal(t, models.ScopeActionSkip, b.Action)
	_, serr = a.ProvenBegin(ctx, begin("TestOther"))
	require.Nil(t, serr)
	_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: "TestToken", Outcome: "skipped"})
	require.Nil(t, serr)
	e, serr := a.ProvenEnd(ctx, models.ScopeReq{Name: "TestOther", Outcome: "passed"})
	require.Nil(t, serr, "TestOther was still open")
	require.Equal(t, models.ScopeEndResp{V: models.ScopeProtocolVersion, Status: "ok"}, e)
	require.Equal(t, models.ScopeOutcomePassed, windowOf(t, a, "orders::TestOther").Outcome)
}

// A test whose call holds a value an earlier test's call sends runs only
// once that test began in this replay: begun first, it is skipped with the
// need's reason (a replay that selects it alone, or runs it first), and,
// once the test it needs began, in any test process of the run, it runs. A
// test that needs one the gate skipped is skipped too: that test never
// began. A test that needs none runs, and a record never skips.
func TestATestThatNeedsAnotherRunsOnlyAfterItBegan(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	ctx := context.Background()
	claimSelf(t, a)
	why := "keploy: set aside: o::TestUse uses a value o::TestMake sends (run-body.id, 24 characters)"
	require.NoError(t, a.SetScopeSkips(ctx, map[string]string{"o::TestGated": "listed"}, map[string][]models.ScopeNeed{
		"o::TestUse":     {{Test: "o::TestMake", Reason: why}},
		"o::TestGated":   {{Test: "o::TestNever", Reason: "never"}},
		"o::TestOfGated": {{Test: "o::TestMake", Reason: "make"}, {Test: "o::TestGated", Reason: "gated"}, {Test: "o::TestNever", Reason: "never"}},
	}, nil, false, ""))
	run := func(name string) models.ScopeBeginResp {
		t.Helper()
		b, serr := a.ProvenBegin(ctx, begin(name))
		require.Nil(t, serr)
		if b.Action == "" {
			_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: name, Outcome: "passed"})
			require.Nil(t, serr)
		}
		return b
	}
	require.Equal(t, models.ScopeBeginResp{V: 1, Status: "ok", Action: models.ScopeActionSkip, Reason: why}, run("TestUse"), "begun before the test it needs")
	require.Empty(t, run("TestFree").Action, "a test that needs none runs")
	require.Empty(t, run("TestMake").Action)
	require.Equal(t, "listed", run("TestGated").Reason, "the list's reason comes first")

	_, serr := a.ClaimInstance(ctx, models.InstanceReq{Key: "o"}, os.Getpid())
	require.Nil(t, serr)
	require.Empty(t, run("TestUse").Action, "the test it needs began earlier in the run")
	b := run("TestOfGated")
	require.Equal(t, models.ScopeActionSkip, b.Action)
	require.Equal(t, "gated", b.Reason, "a test the gate skipped never began, and the first need not met is the one named")
	require.Equal(t, models.ScopeOutcomeUnmet, windowOf(t, a, "o::TestOfGated").Outcome, "a need not met is not the list's skip")
	require.Equal(t, models.ScopeOutcomeGated, windowOf(t, a, "o::TestGated").Outcome, "the list's skip")

	r, _ := wireAgent(t, models.MODE_RECORD)
	claimSelf(t, r)
	require.NoError(t, r.SetScopeSkips(ctx, nil, map[string][]models.ScopeNeed{"o::TestUse": {{Test: "o::TestMake", Reason: why}}}, nil, false, ""))
	b, serr = r.ProvenBegin(ctx, begin("TestUse"))
	require.Nil(t, serr)
	require.Empty(t, b.Action, "a record never skips")
}

// A new session forgets which tests began in the last: a test that needs one
// only the last session ran is set aside again until it begins in this one.
func TestANewSessionForgetsWhichTestsBegan(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	ctx := context.Background()
	why := "keploy: set aside: o::TestUse uses a value o::TestMake sends (run-body.id, 24 characters)"
	session := func() {
		t.Helper()
		claimSelf(t, a)
		require.NoError(t, a.SetScopeSkips(ctx, nil, map[string][]models.ScopeNeed{"o::TestUse": {{Test: "o::TestMake", Reason: why}}}, nil, false, ""))
	}
	session()
	b, serr := a.ProvenBegin(ctx, begin("TestMake"))
	require.Nil(t, serr)
	require.Empty(t, b.Action)
	_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: "TestMake", Outcome: "passed"})
	require.Nil(t, serr)

	require.NoError(t, a.resetSession(ctx))
	session()
	b, serr = a.ProvenBegin(ctx, begin("TestUse"))
	require.Nil(t, serr)
	require.Equal(t, models.ScopeBeginResp{V: 1, Status: "ok", Action: models.ScopeActionSkip, Reason: why}, b, "TestMake began in the last session, not this one")
}

func TestARecordNeverSkips(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_RECORD)
	ctx := context.Background()
	claimSelf(t, a)
	require.NoError(t, a.SetScopeSkips(ctx, map[string]string{"o::TestToken": "listed"}, nil, nil, false, ""))
	b, serr := a.ProvenBegin(ctx, begin("TestToken"))
	require.Nil(t, serr)
	require.Empty(t, b.Action)
}

func TestAnEndWithoutAnOutcomeCountsAsFailed(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_RECORD)
	ctx := context.Background()
	claimSelf(t, a)
	_, serr := a.ProvenBegin(ctx, begin("TestA"))
	require.Nil(t, serr)
	_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: "TestA"})
	require.Nil(t, serr)
	require.Equal(t, models.ScopeOutcomeFailed, windowOf(t, a, "o::TestA").Outcome)
}

// A test's window keeps how its browser drew its random numbers, as its end
// said, else its begin (ScopeWindow.Random), normalized: a judge that finds
// the test's calls vary between runs then tells a draw the seeding reaches
// from one it does not. The claim names a folder, as @keploy/playwright's
// does: NoteScope then starts the test's notes, and what the begin noted must
// come after it.
func TestATestsWindowKeepsHowItsBrowserDrewItsRandomNumbers(t *testing.T) {
	for _, tc := range []struct{ began, ended, kept string }{
		{"seeded", "", models.ScopeRandomSeeded},
		{" OWN ", "", models.ScopeRandomOwn},
		{"", "", ""},
		{"dice", "", ""}, // a word keploy does not know says nothing
		// What the harness did replaces what it meant to do.
		{"seeded", "own", models.ScopeRandomOwn},
		{"", "Seeded", models.ScopeRandomSeeded},
		{"seeded", "dice", models.ScopeRandomSeeded},
	} {
		t.Run("began "+tc.began+" ended "+tc.ended, func(t *testing.T) {
			for _, mode := range []models.Mode{models.MODE_RECORD, models.MODE_TEST} {
				a, _ := wireAgent(t, mode)
				ctx := context.Background()
				_, serr := a.ClaimInstance(ctx, models.InstanceReq{Key: "ui", Dir: t.TempDir()}, os.Getpid())
				require.Nil(t, serr)
				req := begin("tr renders the case list")
				req.Random = tc.began
				_, serr = a.ProvenBegin(ctx, req)
				require.Nil(t, serr)
				_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: "tr renders the case list", Outcome: "passed", Random: tc.ended})
				require.Nil(t, serr)
				require.Equal(t, tc.kept, windowOf(t, a, "ui::tr renders the case list").Random, mode)
			}
		})
	}
}

// seededBegin is a begin that asks for a seed for its browser, as
// @keploy/playwright's does.
func seededBegin(name, seed string) models.ScopeReq {
	req := begin(name)
	req.Random, req.Seed = models.ScopeRandomSeeded, seed
	return req
}

// runSeeded begins and ends name with seed, and returns the seed keploy
// answered the begin with.
func runSeeded(t *testing.T, a *Agent, name, seed string) string {
	t.Helper()
	ctx := context.Background()
	b, serr := a.ProvenBegin(ctx, seededBegin(name, seed))
	require.Nil(t, serr)
	_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: name, Outcome: "passed"})
	require.Nil(t, serr)
	return b.Seed
}

// A record answers a begin with the seed it sent, and keeps it on the test's
// window for the test's mapping: each record of a test draws new numbers. A
// retry of the test in the same record draws the first attempt's, so its
// calls are the ones the attempt made. A seed keploy could not write back as
// it came is none.
func TestARecordAnswersABeginWithItsOwnSeedAndARetryWithTheFirstAttempts(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_RECORD)
	ctx := context.Background()
	_, serr := a.ClaimInstance(ctx, models.InstanceReq{Key: "ui", Dir: t.TempDir()}, os.Getpid())
	require.Nil(t, serr)
	require.Equal(t, "0123456789abcdef", runSeeded(t, a, "tr", "0123456789ABCDEF"))
	require.Equal(t, "0123456789abcdef", runSeeded(t, a, "tr", "fedcba9876543210"), "a retry draws the first attempt's numbers")
	require.Equal(t, "fedcba9876543210", runSeeded(t, a, "deep link", "fedcba9876543210"))
	require.Empty(t, runSeeded(t, a, "history", "not hex!"))
	require.Empty(t, runSeeded(t, a, "schema", ""), "a begin that asks for no seed gets none")
	require.Empty(t, runSeeded(t, a, "tr", ""), "a retry with seeding off gets none")
	ws, err := a.FinalScopeWindows(ctx)
	require.NoError(t, err)
	seeds := map[string][]string{}
	for _, w := range ws {
		if strings.HasPrefix(w.Name, "ui::") { // not the claim's own window
			seeds[w.Name] = append(seeds[w.Name], w.Seed)
		}
	}
	require.Equal(t, map[string][]string{
		"ui::tr":        {"0123456789abcdef", "0123456789abcdef", ""},
		"ui::deep link": {"fedcba9876543210"},
		"ui::history":   {""},
		"ui::schema":    {""},
	}, seeds)

	// The next record of the test is a new session: it draws new numbers.
	b, _ := wireAgent(t, models.MODE_RECORD)
	_, serr = b.ClaimInstance(ctx, models.InstanceReq{Key: "ui", Dir: t.TempDir()}, os.Getpid())
	require.Nil(t, serr)
	require.Equal(t, "1111222233334444", runSeeded(t, b, "tr", "1111222233334444"))
}

// A replay answers a begin with the seed the test's recording kept, whatever
// seed the begin sent, so its pages draw what the recording's drew; a test
// whose recording kept none (recorded before keploy kept seeds, or with
// seeding off) gets none, and its browser draws its own. A seed is the
// recording's entry's, not its name's: an entry renamed keeps it.
func TestAReplayAnswersABeginWithTheSeedItsRecordingKept(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	ctx := context.Background()
	a.SetTestSeeds(ctx, map[string]string{"ui::tr renamed": "0123456789abcdef", "ui::history": "not hex!"})
	_, serr := a.ClaimInstance(ctx, models.InstanceReq{Key: "ui", Dir: t.TempDir()}, os.Getpid())
	require.Nil(t, serr)
	require.Equal(t, "0123456789abcdef", runSeeded(t, a, "tr renamed", "fedcba9876543210"))
	require.Empty(t, runSeeded(t, a, "deep link", "fedcba9876543210"), "an older recording kept no seed")
	require.Empty(t, runSeeded(t, a, "history", "fedcba9876543210"), "a seed keploy cannot write back is none")
	require.Empty(t, runSeeded(t, a, "tr renamed", ""), "a begin with seeding off is answered none")
	require.Equal(t, "0123456789abcdef", windowOf(t, a, "ui::tr renamed").Seed)

	// A second install (the next test set's begins) replaces the first: a
	// test the new set's recordings name no seed for draws its own, never an
	// earlier set's recording's numbers.
	b, _ := wireAgent(t, models.MODE_TEST)
	b.SetTestSeeds(ctx, map[string]string{"ui::tr renamed": "0123456789abcdef"})
	_, serr = b.ClaimInstance(ctx, models.InstanceReq{Key: "ui", Dir: t.TempDir()}, os.Getpid())
	require.Nil(t, serr)
	require.Equal(t, "0123456789abcdef", runSeeded(t, b, "tr renamed", "fedcba9876543210"))
	b.SetTestSeeds(ctx, map[string]string{"ui::deep link": "1111222233334444"})
	require.Empty(t, runSeeded(t, b, "tr renamed", "fedcba9876543210"), "the first install's seed is gone")
	require.Equal(t, "1111222233334444", runSeeded(t, b, "deep link", "fedcba9876543210"))
	b.SetTestSeeds(ctx, nil)
	require.Empty(t, runSeeded(t, b, "deep link", "fedcba9876543210"), "an install of none clears them all")
}

func TestAnEndOfATestThatIsNotOpenIsRefused(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	_, serr := a.ProvenEnd(context.Background(), models.ScopeReq{Name: "TestA", Outcome: "passed"})
	require.NotNil(t, serr)
	require.Equal(t, models.ScopeErrNotOpen, serr.Code)
	require.Equal(t, http.StatusConflict, serr.Status)
	_, serr = a.ProvenEnd(context.Background(), models.ScopeReq{})
	require.NotNil(t, serr)
	require.Equal(t, http.StatusBadRequest, serr.Status)
	require.Empty(t, refusalCodes(a), "an end with no test open refuses only that call")

	// With another test open, the harness ended a test it did not begin:
	// the open test is failed and closed, so the next test begins, and the
	// run names the cause, once.
	claimSelf(t, a)
	_, serr = a.ProvenBegin(context.Background(), begin("TestB"))
	require.Nil(t, serr)
	_, serr = a.ProvenEnd(context.Background(), models.ScopeReq{Name: "TestA", Outcome: "passed"})
	require.NotNil(t, serr)
	require.Equal(t, models.ScopeErrNotOpen, serr.Code)
	require.Contains(t, serr.Message, "o::TestA ended while o::TestB was the open test")
	_, serr = a.ProvenBegin(context.Background(), begin("TestC"))
	require.Nil(t, serr, "TestB was closed: TestC begins")
	require.Equal(t, []string{models.ScopeErrNotOpen}, refusalCodes(a))
	w := windowOf(t, a, "o::TestB")
	require.Equal(t, models.ScopeOutcomeFailed, w.Outcome)
	require.Contains(t, w.Evidence.Reason, "ended while o::TestB was the open test")
}

// A miss fails the replayed test, which is recorded failed, and the run's own
// read of the misses still counts it, once.
func TestAMissFailsTheReplayedTestAndStaysInTheRunsMisses(t *testing.T) {
	a, p := wireAgent(t, models.MODE_TEST)
	ctx := context.Background()
	require.NoError(t, a.SetScopeSkips(ctx, nil, nil, nil, false, "keploy/reports/r1/replay.yaml"))
	_, serr := a.ClaimInstance(ctx, models.InstanceReq{Key: "orders"}, os.Getpid())
	require.Nil(t, serr)
	_, serr = a.ProvenBegin(ctx, begin("TestPlaceOrder"))
	require.Nil(t, serr)
	require.Equal(t, 1, p.continues, "begin opens the test's capture window, carrying the misses made since the last test")
	p.misses = []models.UnmatchedCall{
		{Protocol: "HTTP", ActualSummary: "POST /audit/42?x=secret", Destination: "127.0.0.1:18282", ReceivedReq: "body with a value"},
		{Protocol: "MySQL", ActualSummary: "SELECT * FROM users WHERE token='secret'", Destination: "db:3306"},
		{Protocol: "DNS", ActualSummary: "A example.com"},
	}
	e, serr := a.ProvenEnd(ctx, models.ScopeReq{Name: "TestPlaceOrder", Outcome: "passed"})
	require.Nil(t, serr)
	require.Equal(t, models.ScopeActionFail, e.Action)
	require.True(t, strings.HasPrefix(e.Reason, "keploy: "), e.Reason)
	require.Contains(t, e.Reason, "POST /audit/{}?x={} to 127.0.0.1:18282 had no recorded answer")
	require.Contains(t, e.Reason, "a MySQL call to db:3306 had no recorded answer")
	require.True(t, strings.HasSuffix(e.Reason, ". Details: keploy/reports/r1/replay.yaml"), e.Reason)
	require.NotContains(t, e.Reason, "secret", "no value the app sent is rendered")
	require.NotContains(t, e.Reason, "example.com", "a DNS miss is protocol-phase")

	w := windowOf(t, a, "orders::TestPlaceOrder")
	require.Equal(t, models.ScopeOutcomeFailed, w.Outcome, "a test keploy fails is recorded failed")
	require.NotNil(t, w.Evidence)
	require.Len(t, w.Evidence.Misses, 2)
	require.Empty(t, w.Evidence.Misses[0].ReceivedReq, "evidence keeps summaries only")
	require.Equal(t, "POST /audit/{}?x={}", w.Evidence.Misses[0].ActualSummary, "an HTTP miss keeps its method and URL shape: its query names, never their values")
	require.Equal(t, "SELECT * FROM users WHERE token=?", w.Evidence.Misses[1].ActualSummary, "a query's literals never reach the evidence: it keeps the statement's shape")

	all, err := a.GetMockErrors(ctx)
	require.NoError(t, err)
	require.Len(t, all, 3)
	again, err := a.GetMockErrors(ctx)
	require.NoError(t, err)
	require.Empty(t, again, "charged misses are returned once")
}

// A test keploy cannot judge never passes: a failed read of its misses fails
// the end, and the test is recorded failed.
func TestAnUnreadableMissListFailsTheTest(t *testing.T) {
	a, p := wireAgent(t, models.MODE_TEST)
	ctx := context.Background()
	claimSelf(t, a)
	_, serr := a.ProvenBegin(ctx, begin("TestA"))
	require.Nil(t, serr)
	p.missErr = errors.New("the drain did not finish")
	_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: "TestA", Outcome: "passed"})
	require.NotNil(t, serr)
	require.Equal(t, http.StatusInternalServerError, serr.Status)
	w := windowOf(t, a, "o::TestA")
	require.Equal(t, models.ScopeOutcomeFailed, w.Outcome)
	require.Contains(t, w.Evidence.Reason, "the drain did not finish")
	require.True(t, w.Evidence.Unread, "keploy could not read what the test did: the CLI's verdict is not judged, not the test's fault")
}

// A test keploy could not read is unread on its window, and that alone: it
// is not also the run's refusal (the CLI would read it as an agent failure
// and lose the test's own row).
func TestAnUnreadTestIsNotTheRunsRefusal(t *testing.T) {
	a, p := wireAgent(t, models.MODE_TEST)
	ctx := context.Background()
	claimSelf(t, a)
	_, serr := a.ProvenBegin(ctx, begin("TestA"))
	require.Nil(t, serr)
	p.missErr = errors.New("the drain did not finish")
	_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: "TestA", Outcome: "passed"})
	require.NotNil(t, serr)
	require.Empty(t, refusalCodes(a))
}

// A test keploy could neither read nor end: unread on its window, and its
// end's failure (its mocks or clock not put back) is the run's, once.
func TestAnUnreadTestKeployCouldNotEndIsTheRunsRefusal(t *testing.T) {
	a, p := wireAgent(t, models.MODE_TEST)
	ctx := context.Background()
	storeMocks(a, httpMock("mock-1", "GET", "http://h/x"))
	a.scopeTable = map[string][]string{"o::TestA": {"mock-1"}}
	p.served = map[string]uint64{}
	claimSelf(t, a)
	_, serr := a.ProvenBegin(ctx, begin("TestA"))
	require.Nil(t, serr)
	p.mu.Lock()
	p.missErr = errors.New("the drain did not finish")
	p.setErr = errors.New("the proxy refused the pool")
	p.mu.Unlock()
	_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: "TestA", Outcome: "passed"})
	require.NotNil(t, serr)
	p.mu.Lock()
	p.setErr = nil
	p.mu.Unlock()
	require.Equal(t, []string{models.ScopeErrInternal}, refusalCodes(a))
	var msg string
	for _, w := range a.claimWindows() {
		if w.Refused != nil {
			msg = w.Refused.Message
		}
	}
	require.Contains(t, msg, "keploy could not end o::TestA (its mocks or its clock may not be put back")
	w := windowOf(t, a, "o::TestA")
	require.True(t, w.Evidence.Unread)
}

// Keploy's failure to end a test is the run's whoever ends it: here the
// next claim, once the test's process exited with it open.
func TestAFailedEndAtAClaimHandoffIsTheRunsRefusal(t *testing.T) {
	a, p := wireAgent(t, models.MODE_TEST)
	ctx := context.Background()
	storeMocks(a, httpMock("mock-1", "GET", "http://h/x"))
	a.scopeTable = map[string][]string{"a::TestCrash": {"mock-1"}}
	p.served = map[string]uint64{}
	gone := child(t)
	_, serr := a.ClaimInstance(ctx, models.InstanceReq{Key: "a"}, gone.Process.Pid)
	require.Nil(t, serr)
	_, serr = a.ProvenBegin(ctx, begin("TestCrash"))
	require.Nil(t, serr)
	kill(t, gone)
	p.mu.Lock()
	// The end serves the pool twice, and fails both: to stop serving the
	// test before it reads it, and to restore it as the test's window
	// closes. The new claim's pool is served.
	p.failPools = 2
	p.mu.Unlock()
	_, serr = a.ClaimInstance(ctx, models.InstanceReq{Key: "b"}, os.Getpid())
	require.Nil(t, serr, "the run is free once its claimer exited")
	require.Equal(t, []string{models.ScopeErrInternal}, refusalCodes(a))
}

// In a replay a proxy that cannot serve each test exactly its own mocks
// cannot judge a test, so the begin fails and leaves nothing open.
func TestABeginKeployCannotJudgeOpensNothing(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	ctx := context.Background()
	claimSelf(t, a)
	a.Proxy = exactless{}
	_, serr := a.ProvenBegin(ctx, begin("TestA"))
	require.NotNil(t, serr)
	require.Equal(t, http.StatusInternalServerError, serr.Status)
	a.scopeMu.Lock()
	require.Empty(t, a.workerOpen, "the failed begin opened a window")
	a.scopeMu.Unlock()
	a.Proxy = captureless{}
	_, serr = a.ProvenBegin(ctx, begin("TestA"))
	require.NotNil(t, serr)
	require.Contains(t, serr.Message, "keep each test's misses apart")
	a.Proxy = &wireProxy{served: map[string]uint64{}}
	_, serr = a.ProvenBegin(ctx, begin("TestB"))
	require.Nil(t, serr, "the failed begins left no open test behind")
}

// A begin serves its test exactly its test mocks: the data-plane mocks of
// its mapping, in recorded order; a mapped protocol-phase mock stays in the
// pool, and an end serves the pool slice again.
func TestABeginServesItsTestExactlyItsTestMocks(t *testing.T) {
	a, p := wireAgent(t, models.MODE_TEST)
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	later := httpMock("mock-1", "GET", "http://h/later")
	later.Spec.ReqTimestampMock = t0.Add(time.Second)
	earlier := httpMock("mock-2", "GET", "http://h/earlier")
	earlier.Spec.ReqTimestampMock = t0
	handshake := httpMock("mock-3", "GET", "http://h/token")
	handshake.Spec.Metadata = map[string]string{"type": "config"}
	storeMocks(a, later, earlier, handshake, httpMock("mock-4", "GET", "http://h/pool"))
	a.scopeTable = map[string][]string{"o::TestA": {"mock-1", "mock-2", "mock-3"}}
	ctx := context.Background()
	require.NoError(t, a.SetScopePool(ctx, map[string][]string{"o": {"mock-4"}}))
	claimSelf(t, a)
	_, serr := a.ProvenBegin(ctx, begin("TestA"))
	require.Nil(t, serr)
	p.mu.Lock()
	require.Equal(t, "o::TestA", p.exactTest)
	require.Equal(t, []string{"mock-2", "mock-1"}, p.exactNames, "recorded order; the handshake is no test mock")
	require.Equal(t, 1, p.staged, "the recording is staged once")
	p.served["mock-1"], p.served["mock-2"] = 1, 1
	p.mu.Unlock()
	e, serr := a.ProvenEnd(ctx, models.ScopeReq{Name: "TestA", Outcome: "passed"})
	require.Nil(t, serr)
	require.Empty(t, e.Action, e.Reason)
	require.Equal(t, []string{"mock-4"}, p.filteredNames())
	p.mu.Lock()
	require.Equal(t, 1, p.staged, "an end stages nothing again")
	p.mu.Unlock()
}

// keploy mock replay's recorded test windows (the scope table's) reach the
// proxy before the pool's serving stages the set, so the staging installs
// them with it (MockManager.SeedRecordedWindows parks them at a set
// boundary): the learn step knows each test's window from the first call.
func TestTheRecordedWindowsAreSeededBeforeThePoolStagesTheSet(t *testing.T) {
	a, p := wireAgent(t, models.MODE_TEST)
	storeMocks(a, httpMock("mock-1", "GET", "http://h/a"), httpMock("mock-4", "GET", "http://h/pool"))
	a.scopeTable = map[string][]string{"o::TestA": {"mock-1"}}
	ctx := context.Background()
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	ws := []models.TestWindow{{TestCase: "o::TestA", Start: t0, End: t0.Add(time.Second)}}
	require.NoError(t, a.SetRecordedWindows(ctx, ws))
	require.NoError(t, a.SetScopePool(ctx, map[string][]string{"o": {"mock-4"}}))
	p.mu.Lock()
	defer p.mu.Unlock()
	require.Equal(t, ws, p.seeded)
	require.Equal(t, 0, p.seededAt, "seeded before the set was staged")
	require.Equal(t, 1, p.staged, "the pool's serving staged the set")
}

// In record's full round (a session with the learn step), a test begun out
// of the order the set's tests were recorded in ends the learn step for the
// rest of the round, before its window opens, and says so once, naming the
// test and the one begun before it. A late call of the test that ran first,
// landing in it, would otherwise be paired with its own recording and what
// it differs in learned as noise (the proxy's row:
// TestAnOutOfOrderBeginEndsLearningSoALaterRecordedTestsLateCallMisses, a
// merged window's test included). The order is when each test began in its
// recording (SetTestBegins, which keploy mock replay sends whenever it
// learns), which names the tests of a merged window too, else its own
// window's start. In
// recorded order the learn step stays on, and so it does for a test the
// recording has no place for (not recorded), in a session with no learn
// step (keploy mock test), and with neither windows nor begins (an older
// CLI).
func TestATestBegunOutOfItsRecordedOrderEndsTheRoundsLearnStep(t *testing.T) {
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	recorded := []models.TestWindow{
		{TestCase: "o::TestA", Start: t0, End: t0.Add(time.Second)},
		{TestCase: "o::TestB", Start: t0.Add(2 * time.Second), End: t0.Add(3 * time.Second)},
		{TestCase: "o::TestC", Start: t0.Add(4 * time.Second), End: t0.Add(5 * time.Second)},
		// TestU and TestV ran at once in the recording, or touched: one
		// window no test names.
		{Start: t0.Add(6 * time.Second), End: t0.Add(9 * time.Second)},
	}
	// When each test began in its recording, as keploy mock replay sends it
	// beside the windows (pushTestBegins): the merged window's tests too.
	began := map[string]time.Time{
		"o::TestA": t0, "o::TestB": t0.Add(2 * time.Second), "o::TestC": t0.Add(4 * time.Second),
		"o::TestU": t0.Add(6 * time.Second), "o::TestV": t0.Add(7 * time.Second),
	}
	for _, c := range []struct {
		name    string
		learn   bool
		windows []models.TestWindow
		began   map[string]time.Time
		begins  []string
		// endsAt is the begin, by its index, that ends the learn step; -1
		// for none. after is the test the WARN names as begun before.
		endsAt int
		after  string
	}{
		{"begun again: A, B, then A again (go test -count=2, --rerun-fails)", true, recorded, began, []string{"TestA", "TestB", "TestA"}, 2, "o::TestB"},
		{"the same test twice: A, A", true, recorded, began, []string{"TestA", "TestA"}, 1, "o::TestA"},
		{"shuffled: B, then A", true, recorded, began, []string{"TestB", "TestA", "TestC"}, 1, "o::TestB"},
		{"a merged window's test recorded later runs first: U, then A", true, recorded, began, []string{"TestU", "TestA"}, 1, "o::TestU"},
		{"within a merged window: V, then U", true, recorded, began, []string{"TestV", "TestU"}, 1, "o::TestV"},
		{"a merged window's test begun again: U, V, then U again", true, recorded, began, []string{"TestU", "TestV", "TestU"}, 2, "o::TestV"},
		{"out of order after the last begun, not the first: A, C, then B", true, recorded, began, []string{"TestA", "TestC", "TestB"}, 2, "o::TestC"},
		{"two begins out of order, said once: C, A, then B", true, recorded, began, []string{"TestC", "TestA", "TestB"}, 1, "o::TestC"},
		{"recorded order: A, B, C, U, V", true, recorded, began, []string{"TestA", "TestB", "TestC", "TestU", "TestV"}, -1, ""},
		{"a test the recording has no place for does not move the order: C, D (not recorded), D", true, recorded, began, []string{"TestC", "TestD", "TestD"}, -1, ""},
		{"skipping a test keeps the order: A, C", true, recorded, began, []string{"TestA", "TestC"}, -1, ""},
		{"keploy mock test runs no learn step: B, A", false, recorded, began, []string{"TestB", "TestA"}, -1, ""},
		{"windows and no begins: the windows order it: B, then A", true, recorded, nil, []string{"TestB", "TestA"}, 1, "o::TestB"},
		{"windows and no begins: a merged window's test has no place: U, A", true, recorded, nil, []string{"TestU", "TestA"}, -1, ""},
		{"an older CLI sends neither: B, A", true, nil, nil, []string{"TestB", "TestA"}, -1, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			a, p := wireAgent(t, models.MODE_TEST)
			core, logs := observer.New(zap.WarnLevel)
			a.logger = zap.New(core)
			ctx := context.Background()
			require.NoError(t, a.MockOutgoing(ctx, models.OutgoingOptions{Learn: c.learn}))
			require.NoError(t, a.SetRecordedWindows(ctx, c.windows))
			require.NoError(t, a.SetTestBegins(ctx, c.began, nil))
			claimSelf(t, a)
			for i, name := range c.begins {
				p.mu.Lock()
				p.order = nil
				p.mu.Unlock()
				_, serr := a.ProvenBegin(ctx, begin(name))
				require.Nil(t, serr)
				p.mu.Lock()
				order, ended := p.order, p.learnEnded
				p.mu.Unlock()
				switch {
				case i == c.endsAt:
					require.True(t, ended, "begin %d (%s) ends the learn step", i, name)
					require.Equal(t, "learn ended true", order[0], "ended before the test's window opens: %v", order)
					require.Contains(t, order, "continue")
				case c.endsAt < 0 || i < c.endsAt:
					require.False(t, ended, "begin %d (%s) keeps the learn step", i, name)
					require.NotContains(t, order, "learn ended true")
				default:
					require.True(t, ended, "ended for the rest of the round")
					require.NotContains(t, order, "learn ended true", "said once")
				}
				_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: name, Outcome: "passed"})
				require.Nil(t, serr)
			}
			warns := logs.FilterMessageSnippet("stopped record's full round from learning").All()
			if c.endsAt < 0 {
				require.Empty(t, warns)
				return
			}
			require.Len(t, warns, 1, "said once")
			fields := warns[0].ContextMap()
			require.Equal(t, "o::"+c.begins[c.endsAt], fields["test"])
			require.Equal(t, c.after, fields["after"])
			require.Contains(t, fields["next_step"], "--rerun-fails")
		})
	}

	// The next session (another set, or the next round) learns again, in
	// its own order, and ends its learn step again at a begin out of it:
	// the order and its end are the session's (resetSession).
	t.Run("a new session learns again, and ends again out of order", func(t *testing.T) {
		a, p := wireAgent(t, models.MODE_TEST)
		ctx := context.Background()
		session := func() {
			require.NoError(t, a.MockOutgoing(ctx, models.OutgoingOptions{Learn: true}))
			require.NoError(t, a.SetRecordedWindows(ctx, recorded))
			require.NoError(t, a.SetTestBegins(ctx, began, nil))
			claimSelf(t, a)
		}
		run := func(name string) {
			_, serr := a.ProvenBegin(ctx, begin(name))
			require.Nil(t, serr)
			_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: name, Outcome: "passed"})
			require.Nil(t, serr)
		}
		session()
		run("TestB")
		run("TestA")
		require.True(t, p.learnEnded)
		session()
		require.False(t, p.learnEnded, "the session's start takes it back up (Proxy.Mock)")
		run("TestB")
		require.False(t, p.learnEnded, "the new session's first test is in its order")
		run("TestA")
		require.True(t, p.learnEnded, "the new session's own out-of-order begin ends its learn step again")
	})

	// A proxy that cannot end the learn step refuses the begin, which opens
	// nothing; the next begin out of order asks again.
	t.Run("a proxy that cannot end it refuses the begin", func(t *testing.T) {
		a, p := wireAgent(t, models.MODE_TEST)
		ctx := context.Background()
		require.NoError(t, a.MockOutgoing(ctx, models.OutgoingOptions{Learn: true}))
		require.NoError(t, a.SetRecordedWindows(ctx, recorded))
		claimSelf(t, a)
		_, serr := a.ProvenBegin(ctx, begin("TestB"))
		require.Nil(t, serr)
		_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: "TestB", Outcome: "passed"})
		require.Nil(t, serr)
		p.mu.Lock()
		p.learnErr, p.order = errors.New("no mock manager"), nil
		p.mu.Unlock()
		_, serr = a.ProvenBegin(ctx, begin("TestA"))
		require.NotNil(t, serr)
		require.Equal(t, models.ScopeErrInternal, serr.Code)
		require.Contains(t, serr.Message, "no mock manager")
		p.mu.Lock()
		require.NotContains(t, p.order, "continue", "nothing opened")
		p.learnErr = nil
		p.mu.Unlock()
		_, serr = a.ProvenBegin(ctx, begin("TestA"))
		require.Nil(t, serr)
		require.True(t, p.learnEnded)
	})
}

// In record's full round of a record that keeps some tests' recordings from
// an earlier record (a partial record's tests it did not run, or a test that
// failed against real infra: models.OutgoingOptions.LearnTests names the
// others), a kept test holds that record's times, so it may run after a test
// recorded later in this record. Its begin neither ends the round's learn
// step nor moves the recorded order: the fresh tests after it still learn,
// and a fresh test begun out of the fresh tests' order still ends it. While
// it is open the learn step is held (before its window opens, released at
// its close), so nothing is paired or learned onto its recording, which the
// round never keeps learning on: judged on learning no later replay has, it
// would pass only here. Without a list (an older CLI) every test learns and
// the guard is as before; outside record's full round nothing is held.
func TestAKeptTestNeitherEndsNorMovesTheRecordedOrderAndLearnsNothing(t *testing.T) {
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	recorded := []models.TestWindow{
		{TestCase: "o::TestA", Start: t0, End: t0.Add(time.Second)},
		{TestCase: "o::TestB", Start: t0.Add(2 * time.Second), End: t0.Add(3 * time.Second)},
		{TestCase: "o::TestC", Start: t0.Add(4 * time.Second), End: t0.Add(5 * time.Second)},
	}
	began := map[string]time.Time{"o::TestA": t0, "o::TestB": t0.Add(2 * time.Second), "o::TestC": t0.Add(4 * time.Second)}
	fresh := func(names ...string) map[string]bool {
		m := map[string]bool{}
		for _, n := range names {
			m["o::"+n] = true
		}
		return m
	}
	for _, c := range []struct {
		name   string
		learn  bool
		tests  map[string]bool
		begins []string
		// endsAt is the begin, by its index, that ends the learn step (-1:
		// none), after the test the WARN names; held are the begins it is
		// held for.
		endsAt int
		after  string
		held   []string
	}{
		{"a fresh test after an older kept test still learns: B, A (kept), C", true, fresh("TestB", "TestC"), []string{"TestB", "TestA", "TestC"}, -1, "", []string{"TestA"}},
		{"a kept test recorded later runs first: C (kept), A, B", true, fresh("TestA", "TestB"), []string{"TestC", "TestA", "TestB"}, -1, "", []string{"TestC"}},
		{"a kept test begun again: A (kept), B, A (kept), C", true, fresh("TestB", "TestC"), []string{"TestA", "TestB", "TestA", "TestC"}, -1, "", []string{"TestA"}},
		{"a reordered fresh test still ends it: C, A (kept), B", true, fresh("TestB", "TestC"), []string{"TestC", "TestA", "TestB"}, 2, "o::TestC", []string{"TestA"}},
		{"a fresh test begun again still ends it: B, A (kept), B", true, fresh("TestB", "TestC"), []string{"TestB", "TestA", "TestB"}, 2, "o::TestB", []string{"TestA"}},
		{"no test learns: C, A, B, each held", true, map[string]bool{}, []string{"TestC", "TestA", "TestB"}, -1, "", []string{"TestC", "TestA", "TestB"}},
		{"an older CLI sends no list: B, A ends it", true, nil, []string{"TestB", "TestA"}, 1, "o::TestB", nil},
		{"keploy mock test holds nothing: B, A", false, fresh("TestB"), []string{"TestB", "TestA"}, -1, "", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			a, p := wireAgent(t, models.MODE_TEST)
			core, logs := observer.New(zap.WarnLevel)
			a.logger = zap.New(core)
			ctx := context.Background()
			require.NoError(t, a.MockOutgoing(ctx, models.OutgoingOptions{Learn: c.learn, LearnTests: c.tests}))
			require.NoError(t, a.SetRecordedWindows(ctx, recorded))
			require.NoError(t, a.SetTestBegins(ctx, began, nil))
			claimSelf(t, a)
			for i, name := range c.begins {
				p.mu.Lock()
				p.order = nil
				p.mu.Unlock()
				_, serr := a.ProvenBegin(ctx, begin(name))
				require.Nil(t, serr)
				p.mu.Lock()
				order, ended, held := p.order, p.learnEnded, p.learnHeld
				p.mu.Unlock()
				wantHeld := slices.Contains(c.held, name)
				require.Equal(t, wantHeld, held, "begin %d (%s) holds the learn step: %v", i, name, order)
				if wantHeld {
					require.Equal(t, "learn held true", order[0], "held before the test's window opens: %v", order)
					require.Contains(t, order, "continue")
				} else {
					require.NotContains(t, order, "learn held true")
				}
				switch {
				case i == c.endsAt:
					require.True(t, ended, "begin %d (%s) ends the learn step", i, name)
				case c.endsAt < 0 || i < c.endsAt:
					require.False(t, ended, "begin %d (%s) keeps the learn step", i, name)
				}
				_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: name, Outcome: "passed"})
				require.Nil(t, serr)
				p.mu.Lock()
				held = p.learnHeld
				p.mu.Unlock()
				require.False(t, held, "%s's close releases the learn step", name)
			}
			warns := logs.FilterMessageSnippet("stopped record's full round from learning").All()
			if c.endsAt < 0 {
				require.Empty(t, warns)
				return
			}
			require.Len(t, warns, 1)
			require.Equal(t, "o::"+c.begins[c.endsAt], warns[0].ContextMap()["test"])
			require.Equal(t, c.after, warns[0].ContextMap()["after"])
		})
	}

	// A proxy that cannot hold the learn step refuses the kept test's
	// begin, which opens nothing; the next begin asks again.
	t.Run("a proxy that cannot hold it refuses the begin", func(t *testing.T) {
		a, p := wireAgent(t, models.MODE_TEST)
		ctx := context.Background()
		require.NoError(t, a.MockOutgoing(ctx, models.OutgoingOptions{Learn: true, LearnTests: fresh("TestB")}))
		require.NoError(t, a.SetRecordedWindows(ctx, recorded))
		claimSelf(t, a)
		p.mu.Lock()
		p.holdErr, p.order = errors.New("no mock manager"), nil
		p.mu.Unlock()
		_, serr := a.ProvenBegin(ctx, begin("TestA"))
		require.NotNil(t, serr)
		require.Equal(t, models.ScopeErrInternal, serr.Code)
		require.Contains(t, serr.Message, "no mock manager")
		p.mu.Lock()
		require.NotContains(t, p.order, "continue", "nothing opened")
		p.holdErr = nil
		p.mu.Unlock()
		_, serr = a.ProvenBegin(ctx, begin("TestA"))
		require.Nil(t, serr)
		require.True(t, p.learnHeld)
	})

	// A kept test whose begin fails after its hold (the proxy refuses to
	// serve its mocks) did not begin: the failed begin releases the hold, so
	// the fresh test begun next learns, and a close of the kept test that
	// never began has nothing of its own to release.
	t.Run("a failed begin releases its hold", func(t *testing.T) {
		a, p := wireAgent(t, models.MODE_TEST)
		ctx := context.Background()
		require.NoError(t, a.MockOutgoing(ctx, models.OutgoingOptions{Learn: true, LearnTests: fresh("TestB")}))
		require.NoError(t, a.SetRecordedWindows(ctx, recorded))
		claimSelf(t, a)
		p.mu.Lock()
		p.setErr, p.order = errors.New("the proxy refused the test's mocks"), nil
		p.mu.Unlock()
		_, serr := a.ProvenBegin(ctx, begin("TestA"))
		require.NotNil(t, serr, "the kept test's begin did not fail")
		require.Contains(t, serr.Message, "the proxy refused the test's mocks")
		p.mu.Lock()
		order, held := p.order, p.learnHeld
		p.setErr, p.order = nil, nil
		p.mu.Unlock()
		require.Equal(t, "learn held true", order[0], "the failed begin is one past the hold: %v", order)
		require.False(t, held, "the failed begin left its hold: %v", order)
		_, serr = a.ProvenBegin(ctx, begin("TestB"))
		require.Nil(t, serr)
		p.mu.Lock()
		require.False(t, p.learnHeld, "the fresh test after the failed begin learns nothing: %v", p.order)
		p.mu.Unlock()
		_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: "TestB", Outcome: "passed"})
		require.Nil(t, serr)
	})

	// A session that starts while a kept test holds the learn step (its
	// process went away, the set ended) starts with it released: the hold
	// is the open test's, and the next session's fresh test learns.
	t.Run("a new session starts with the learn step released", func(t *testing.T) {
		a, p := wireAgent(t, models.MODE_TEST)
		ctx := context.Background()
		opts := models.OutgoingOptions{Learn: true, LearnTests: fresh("TestB")}
		require.NoError(t, a.MockOutgoing(ctx, opts))
		require.NoError(t, a.SetRecordedWindows(ctx, recorded))
		claimSelf(t, a)
		_, serr := a.ProvenBegin(ctx, begin("TestA"))
		require.Nil(t, serr)
		require.True(t, p.learnHeld)
		require.NoError(t, a.MockOutgoing(ctx, opts))
		require.False(t, p.learnHeld)
		require.NoError(t, a.SetRecordedWindows(ctx, recorded))
		claimSelf(t, a)
		p.mu.Lock()
		p.order = nil
		p.mu.Unlock()
		_, serr = a.ProvenBegin(ctx, begin("TestB"))
		require.Nil(t, serr)
		_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: "TestB", Outcome: "passed"})
		require.Nil(t, serr)
		p.mu.Lock()
		defer p.mu.Unlock()
		require.False(t, p.learnHeld)
		require.NotContains(t, p.order, "learn held false", "the previous session's test holds nothing in this one")
	})
}

// A test that skipped itself is not failed for the recorded calls it then
// never made; a miss still fails it.
func TestASelfSkippedTestIsNotFailedForCallsItNeverMade(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	storeMocks(a, httpMock("mock-1", "POST", "http://h/audit"))
	a.scopeTable = map[string][]string{"t": {"mock-1"}}
	ev, err := a.testEvidence(context.Background(), "t", false, testBegin{})
	require.NoError(t, err)
	require.True(t, ev.Empty())
}

// The same test process claiming again while its test is open is refused;
// between tests it is a claim like any other.
func TestARepeatedClaimWhileATestIsOpenIsRefused(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_RECORD)
	ctx := context.Background()
	_, serr := a.ClaimInstance(ctx, models.InstanceReq{Key: "a"}, os.Getpid())
	require.Nil(t, serr)
	_, serr = a.ClaimInstance(ctx, models.InstanceReq{Key: "a"}, os.Getpid())
	require.Nil(t, serr, "between tests")
	_, serr = a.ProvenBegin(ctx, begin("TestA"))
	require.Nil(t, serr)
	_, serr = a.ClaimInstance(ctx, models.InstanceReq{Key: "b"}, os.Getpid())
	require.NotNil(t, serr)
	require.Equal(t, models.ScopeErrOneTestAtATime, serr.Code)
	_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: "TestA", Outcome: "passed"})
	require.Nil(t, serr, "the open test still ends under its own key")
}

// A run keploy did not start natively (docker compose: no client) cannot
// take a claim, and says so.
func TestAClaimInARunWithoutAClientSaysWhy(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	a.config.Agent.ClientNSPID = 0
	_, serr := a.ClaimInstance(context.Background(), models.InstanceReq{Key: "a"}, os.Getpid())
	require.NotNil(t, serr)
	require.Equal(t, models.ScopeErrNotInRun, serr.Code)
	require.Contains(t, serr.Message, "docker compose")
}

// A CLI in another pid namespace than the agent's (a CI step container's,
// beside a docker agent's own, which the app's containers join) said a pid
// that names another process here: a claimer that descends from that process
// is not the run's, and the claim says why. The CLI said in the agent's own
// namespace, or by an older CLI that says none, keeps its claim.
func TestAClaimUnderACLIOfAnotherPIDNamespaceIsRefused(t *testing.T) {
	own := utils.OwnPIDNamespace()
	ino, boot, ok := strings.Cut(own, "@")
	if !ok {
		t.Skipf("this process cannot say its pid namespace with a boot id (%q)", own)
	}
	n, err := strconv.ParseUint(ino, 10, 64)
	require.NoError(t, err)
	other := strconv.FormatUint(n+1, 10) + "@" + boot
	for _, c := range []struct {
		name, ns string
		taken    bool
	}{
		{"another namespace on this kernel", other, false},
		{"the agent's namespace on another kernel", ino + "@another-boot", false},
		{"a CLI in no Linux namespace", utils.ClientPIDNSNone, false},
		{"the agent's own namespace", own, true},
		{"an older CLI that says none", "", true},
	} {
		a, _ := wireAgent(t, models.MODE_TEST)
		a.config.Agent.ClientPIDNS = c.ns
		_, serr := a.ClaimInstance(context.Background(), models.InstanceReq{Key: "a"}, os.Getpid())
		if c.taken {
			require.Nil(t, serr, c.name)
			continue
		}
		require.NotNil(t, serr, "%s: the claim of a descendant of the process at the CLI's pid", c.name)
		require.Equal(t, models.ScopeErrNotInRun, serr.Code, c.name)
		require.Contains(t, serr.Message, "cannot tell its CLI's process", c.name)
		require.NotContains(t, serr.Message, "docker compose", c.name)
	}
}

func TestABeginRefusesAnIDSeparatorInItsFile(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	for _, req := range []models.ScopeReq{
		{Name: "t", File: "a::b", CanSkip: true},
		{Name: "t", File: ":a", CanSkip: true},
		{Name: "t", File: "a:", CanSkip: true},
		{Name: "t", Project: "p:", CanSkip: true},
		{Name: "t", Project: ":p", CanSkip: true},
	} {
		_, serr := a.ProvenBegin(context.Background(), req)
		require.NotNil(t, serr, "%+v", req)
		require.Equal(t, models.ScopeErrBadRequest, serr.Code, "%+v", req)
	}
}

func TestARecordedTestNeverFails(t *testing.T) {
	a, p := wireAgent(t, models.MODE_RECORD)
	ctx := context.Background()
	claimSelf(t, a)
	_, serr := a.ProvenBegin(ctx, begin("TestA"))
	require.Nil(t, serr)
	p.misses = []models.UnmatchedCall{{Protocol: "HTTP", ActualSummary: "GET /x"}}
	e, serr := a.ProvenEnd(ctx, models.ScopeReq{Name: "TestA", Outcome: "passed"})
	require.Nil(t, serr)
	require.Empty(t, e.Action)
	require.Nil(t, windowOf(t, a, "o::TestA").Evidence)
}

func storeMocks(a *Agent, mocks ...*models.Mock) {
	a.clientMocks.Store(uint64(0), &ClientMockStorage{filtered: mocks})
}

func httpMock(name, method, url string) *models.Mock {
	return &models.Mock{Name: name, Kind: models.HTTP, Spec: models.MockSpec{HTTPReq: &models.HTTPReq{Method: models.Method(method), URL: url}}}
}

// A test mock that did not answer while the test was open is an unmade
// call; one that answered during it, though it had answered before it, was
// made; a protocol-phase mock is no test mock.
func TestAnUnmadeRecordedCallIsEvidence(t *testing.T) {
	a, p := wireAgent(t, models.MODE_TEST)
	audit := httpMock("mock-1", "POST", "http://127.0.0.1:18282/audit")
	user := httpMock("mock-2", "GET", "http://127.0.0.1:18282/users/1")
	dns := &models.Mock{Name: "mock-3", Kind: models.DNS}
	storeMocks(a, audit, user, dns)
	a.scopeTable = map[string][]string{"orders::TestPlaceOrder": {"mock-1", "mock-2", "mock-3"}}
	p.served = map[string]uint64{"mock-1": 1, "mock-2": 1}
	require.NoError(t, a.serveTestExactly(context.Background(), "orders::TestPlaceOrder"))
	p.served["mock-2"]++

	ev, err := a.testEvidence(context.Background(), "orders::TestPlaceOrder", true, testBegin{})
	require.NoError(t, err)
	require.Equal(t, []string{"mock-1"}, ev.Unconsumed, "the audit call was not made; DNS is protocol-phase")

	reason := evidenceReason("orders::TestPlaceOrder", ev, a.mocksFound(ev.Unconsumed), time.Time{}, nil, scopeSet{}, "")
	require.Contains(t, reason, "recorded call POST 127.0.0.1:18282/audit (mock-1) was never made")
}

// A mapping that names a mock the loaded recording lacks cannot be served
// exactly: the begin refuses, and opens nothing.
func TestAMappedMockThatIsNotLoadedIsAnError(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	storeMocks(a, httpMock("mock-1", "GET", "http://h/x"))
	a.scopeTable = map[string][]string{"o::TestA": {"mock-1", "mock-9"}}
	claimSelf(t, a)
	_, serr := a.ProvenBegin(context.Background(), begin("TestA"))
	require.NotNil(t, serr)
	require.Contains(t, serr.Message, "mock-9")
	a.provenMu.Lock()
	defer a.provenMu.Unlock()
	require.Empty(t, a.proven.open)
}

func TestTheWireResetsWithTheSession(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	ctx := context.Background()
	require.NoError(t, a.SetScopeSkips(ctx, map[string]string{"o::TestA": "listed"}, nil, nil, false, ""))
	claimSelf(t, a)
	_, serr := a.ProvenBegin(ctx, begin("TestB"))
	require.Nil(t, serr)
	require.NoError(t, a.resetSession(context.Background()))
	_, serr = a.ProvenBegin(ctx, begin("TestA"))
	require.NotNil(t, serr, "the claim belongs to the session that took it")
	claimSelf(t, a)
	b, serr := a.ProvenBegin(ctx, begin("TestA"))
	require.Nil(t, serr, "nothing is open after a reset")
	require.Empty(t, b.Action, "the gate belongs to the session that installed it")
}

// A session start that waits on a wire operation ends with its caller: a
// stuck operation never holds the record or replay request forever.
func TestASessionStartEndsWithItsCaller(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	require.NoError(t, a.wire.lock(context.Background()))
	defer a.wire.unlock()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.resetSession(ctx) }()
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
}

// Evidence keeps a miss's shape and the matcher's advice, never a value:
// an HTTP path's IDs and query, a SQL statement's literals.
func TestSanitizedMissKeepsTheShapeAndTheAdvice(t *testing.T) {
	m := sanitizedMiss(models.UnmatchedCall{
		Protocol: "MySQL", Destination: "db:3306", MatchPhase: "body_mismatch",
		ActualSummary: "COM_QUERY SELECT * FROM users WHERE email = 'a@b.c' AND id = 42 AND t = \"x\"",
		ClosestMock:   "mock-7", NextSteps: "Re-record mocks if the SQL query has changed.",
		Diff: "actual: secret", ClosestMockReq: "secret", ReceivedReq: "secret",
	})
	require.Equal(t, "COM_QUERY SELECT * FROM users WHERE email = ? AND id = ? AND t = ?", m.ActualSummary)
	require.Equal(t, "mock-7", m.ClosestMock)
	require.Equal(t, "Re-record mocks if the SQL query has changed.", m.NextSteps)
	require.Empty(t, m.Diff)
	require.Empty(t, m.ClosestMockReq)
	require.Empty(t, m.ReceivedReq)

	// The matcher's next step names the fields that differed; a map's keys
	// can be values, so a path keeps its shape, and the advice stays.
	drift := sanitizedMiss(models.UnmatchedCall{Protocol: "HTTP", ActualSummary: "POST /x",
		NextSteps:  "Only values drifted (body.users.alice@example.com.score, body.items[3].sku_7c01d2e9). Re-record.",
		FieldDiffs: []models.MockFieldDiff{{Path: "body.users.alice@example.com.score"}, {Path: "body.items[3].sku_7c01d2e9"}}})
	require.Equal(t, "Only values drifted (body.users.{}.com.score, body.items[3].{}). Re-record.", drift.NextSteps)
	fixed := sanitizedMiss(models.UnmatchedCall{Protocol: "MySQL", NextSteps: "Re-record mocks if the SQL query has changed."})
	require.Equal(t, "Re-record mocks if the SQL query has changed.", fixed.NextSteps, "fixed advice is kept")
	pg := sanitizedMiss(models.UnmatchedCall{Protocol: "PostgresV2", ActualSummary: "SELECT 1"})
	require.Equal(t, "SELECT ?", pg.ActualSummary)
	redis := sanitizedMiss(models.UnmatchedCall{Protocol: "Redis", ActualSummary: "GET session:abc"})
	require.Empty(t, redis.ActualSummary, "a protocol keploy has no shape for keeps no call text")
	// A MongoDB miss keeps its command, the namespace and its filter's keys,
	// from the request the matcher rendered, which evidence does not keep:
	// the call keploy's miss line names.
	mongo := sanitizedMiss(models.UnmatchedCall{Protocol: "MongoDB", ActualSummary: "find on app_config_audits",
		ReceivedReq: `{"cmd":{"$db":"api","find":"app_config_audits","filter":{"appId":"6720b1c2e4b0a1b2c3d4e5f6"}}}`})
	require.Equal(t, "find on api.app_config_audits filter appId", mongo.ActualSummary)
	require.Empty(t, mongo.ReceivedReq)

	// A repeat note names recordings, a test and times, never a value the app
	// sent: it is kept, on a copy, so judging can name the earlier test.
	note := &models.RepeatNote{Mock: "mock-54", Test: "get-by-id-1", ReplayGapSeconds: 8, ReplayGapFromStart: true, RecordGapSeconds: 2.95, RecordGapKnown: true, RecordedLast: "mock-54"}
	rep := sanitizedMiss(models.UnmatchedCall{Protocol: "HTTP", ActualSummary: "GET /bp/202", ClosestMock: "mock-54", Repeat: note})
	require.NotNil(t, rep.Repeat, "the repeat note was dropped")
	require.Equal(t, *note, *rep.Repeat)
	require.NotSame(t, note, rep.Repeat, "the note is the miss's own: written on a copy")
}

// A miss of record's full round keeps the learn step's reason: its code and
// its words, with every field path they name in its shape, so a test's
// reason, the round's log and its evidence say why the call missed. (The
// words were once replaced whole by a count of the differing fields
// whenever they named one, which every learn step's reason does.)
func TestAMissKeepsTheLearnStepsReason(t *testing.T) {
	why := "The record round's replay of the same build saw this request differ from its recording in a way keploy does not learn as noise: " +
		"body.docs.msgs.0.appId carries a value a recording of the test set holds earlier (in mock-1006), which keploy cannot follow into a Mongo request yet; " +
		"body.docs.msgs.0.prefs.bob@example.org.on was recorded with it too. If the field is a time the application reads from its own clock, declare it noise in keploy.yml."
	m := sanitizedMiss(models.UnmatchedCall{Protocol: "Mongo", Destination: "mongo:27017", MatchPhase: "body_mismatch", Reason: models.MissRequestChanged,
		NextSteps: why, FieldDiffs: []models.MockFieldDiff{{Path: "body.docs.msgs.0.appId", Expected: "x-48d1", Actual: "x-6c7d"}}})
	require.Equal(t, models.MissRequestChanged, m.Reason)
	require.Equal(t, "The record round's replay of the same build saw this request differ from its recording in a way keploy does not learn as noise: "+
		"body.docs.msgs.{}.appId carries a value a recording of the test set holds earlier (in mock-1006), which keploy cannot follow into a Mongo request yet; "+
		"body.docs.msgs.{}.prefs.{}.org.on was recorded with it too. If the field is a time the application reads from its own clock, declare it noise in keploy.yml.", m.NextSteps,
		"the reason stays, each body path in its shape, a path the diff does not list included")
	require.NotContains(t, m.NextSteps, "bob", "a key that may be a value is {}")

	// A path named without its "body." (as a learn step may name one) is
	// shaped as the diff's path is; a header keeps its name.
	short := sanitizedMiss(models.UnmatchedCall{Protocol: "HTTP", NextSteps: "keploy's learn step: users.alice@example.com.score moved; header.X-Trace changed.",
		FieldDiffs: []models.MockFieldDiff{{Path: "body.users.alice@example.com.score"}, {Path: "header.X-Trace"}}})
	require.Equal(t, "keploy's learn step: users.{}.com.score moved; header.X-Trace changed.", short.NextSteps)
	require.Equal(t, short.NextSteps, nextStepOf(short), "a shaped next step is its own shape")
}

// A test failed in record's full round says, in its reason (what keploy's
// test harness integrations print as the test's error), why each of its
// calls missed in the learn step's words; a test whose misses have no
// reason reads as before, and a miss made before the test began is not
// explained as one of its calls.
func TestAFailedTestsReasonSaysWhyEachCallMissed(t *testing.T) {
	learned := sanitizedMiss(models.UnmatchedCall{Protocol: "Mongo", Destination: "mongo:27017", Reason: models.MissRequestChanged, Differs: []string{"body.docs.msgs.0.appId"},
		NextSteps: "The record round's replay saw body.docs.msgs.0.appId differ: it carries a value keploy cannot follow yet.", FieldDiffs: []models.MockFieldDiff{{Path: "body.docs.msgs.0.appId"}}})
	r := evidenceReason("api::TestSlowStep", &models.ScopeEvidence{Misses: []models.UnmatchedCall{learned, learned}}, nil, time.Time{}, nil, scopeSet{}, "")
	require.Equal(t, "keploy: a Mongo call to mongo:27017 had no recorded answer (body.docs.msgs.{}.appId differs); a Mongo call to mongo:27017 had no recorded answer (body.docs.msgs.{}.appId differs).\n"+
		"a Mongo call to mongo:27017 missed (request_changed): The record round's replay saw body.docs.msgs.{}.appId differ: it carries a value keploy cannot follow yet.", r, "one line per reason, said once")

	plain := evidenceReason("t", &models.ScopeEvidence{Misses: []models.UnmatchedCall{{Protocol: "HTTP", ActualSummary: "GET /x", NextSteps: "Re-record."}}}, nil, time.Time{}, nil, scopeSet{}, "")
	require.Equal(t, "keploy: GET /x had no recorded answer.", plain, "a miss without the learn step's reason reads as it did")

	began := time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC)
	early := learned
	early.At = began.Add(-time.Second)
	r = evidenceReason("t", &models.ScopeEvidence{Misses: []models.UnmatchedCall{early}}, nil, began, nil, scopeSet{}, "")
	require.NotContains(t, r, "missed (request_changed)", "a call made before the test began is not explained as the test's")

	var many []models.UnmatchedCall
	for i := 0; i < 7; i++ {
		c := learned
		c.Destination = fmt.Sprintf("mongo-%d:27017", i)
		many = append(many, c)
	}
	r = evidenceReason("t", &models.ScopeEvidence{Misses: many}, nil, time.Time{}, nil, scopeSet{}, "")
	require.Equal(t, 5, strings.Count(r, "missed (request_changed)"))
	require.Contains(t, r, "and 2 more call(s) missed for a reason keploy record's full round gave")
}

// A miss of record's full round whose view a test's begin or end replaced
// before keploy diagnosed it (view_replaced) says why in the failed test's
// reason: its code and the line its next steps carry. With no code it read
// only that the call had no recorded answer.
func TestAFailedTestsReasonSaysWhyAMissWhoseViewWentMissed(t *testing.T) {
	const gone = "keploy record's full round decided this request in test-2, and the replay ended test-2 before keploy diagnosed its miss, so no recording is named for it: keploy reads nothing of a view a test's begin or end replaced."
	ev := &models.ScopeEvidence{Misses: []models.UnmatchedCall{{Protocol: "HTTP", ActualSummary: "POST /orders", Reason: models.MissViewReplaced, NextSteps: gone}}}
	require.Equal(t, "keploy: POST /orders had no recorded answer.\n"+
		"POST /orders missed (view_replaced): "+gone, evidenceReason("test-2", ev, nil, time.Time{}, nil, scopeSet{}, ""))
}

// End to end on the agent: the test's end answers fail with the learn
// step's reason, and the run's miss list (the CLI's round log) keeps it.
// The run's miss list says which test each miss was charged to: a call that
// counts against a test and that a test's end read is that test's (its
// evidence lists it); a call made before the test process claimed the run, a
// DNS lookup a test's end read, and a call after the last test's end are
// charged to no test, so keploy mock's receipt can name them.
func TestTheRunsMissesSayWhichTestEachWasChargedTo(t *testing.T) {
	a, p := wireAgent(t, models.MODE_TEST)
	ctx := context.Background()
	p.misses = []models.UnmatchedCall{{Protocol: "HTTP", ActualSummary: "GET /startup", Destination: "startup:80", Kind: models.MissOutsideTest}}
	claimSelf(t, a)
	_, serr := a.ProvenBegin(ctx, begin("TestA"))
	require.Nil(t, serr)
	p.misses = []models.UnmatchedCall{{Protocol: "HTTP", ActualSummary: "GET /in-test", Destination: "in-test:80", Kind: models.MissInTest},
		{Protocol: "DNS", ActualSummary: "A dep", Destination: "dns:53"}}
	_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: "TestA", Outcome: "passed"})
	require.Nil(t, serr)
	p.misses = []models.UnmatchedCall{{Protocol: "HTTP", ActualSummary: "POST /teardown", Destination: "teardown:80", Kind: models.MissOutsideTest}}
	all, err := a.GetMockErrors(ctx)
	require.NoError(t, err)
	charged := map[string]string{}
	for _, m := range all {
		charged[m.Destination] = m.ChargedTo
	}
	require.Equal(t, map[string]string{"startup:80": "", "in-test:80": "o::TestA", "dns:53": "", "teardown:80": ""}, charged)
	ev := windowOf(t, a, "o::TestA").Evidence
	require.Len(t, ev.Misses, 1, "the test's evidence lists the data miss charged to it")
	require.Equal(t, "in-test:80", ev.Misses[0].Destination)
}

func TestATestsEndAndTheRunsMissesCarryTheLearnStepsReason(t *testing.T) {
	a, p := wireAgent(t, models.MODE_TEST)
	ctx := context.Background()
	claimSelf(t, a)
	_, serr := a.ProvenBegin(ctx, begin("TestA"))
	require.Nil(t, serr)
	p.misses = []models.UnmatchedCall{{Protocol: "Mongo", Destination: "mongo:27017", Kind: models.MissInTest, Reason: models.MissRequestChanged,
		NextSteps: "body.cmd.filter.appId changed, and keploy cannot follow it yet.", FieldDiffs: []models.MockFieldDiff{{Path: "body.cmd.filter.appId", Expected: "a", Actual: "b"}}}}
	e, serr := a.ProvenEnd(ctx, models.ScopeReq{Name: "TestA", Outcome: "passed"})
	require.Nil(t, serr)
	require.Equal(t, models.ScopeActionFail, e.Action)
	require.Contains(t, e.Reason, "a Mongo call to mongo:27017 missed (request_changed): body.cmd.filter.appId changed, and keploy cannot follow it yet.")
	all, err := a.GetMockErrors(ctx)
	require.NoError(t, err)
	require.Len(t, all, 1)
	require.Equal(t, models.MissRequestChanged, all[0].Reason)
	require.Equal(t, "body.cmd.filter.appId changed, and keploy cannot follow it yet.", all[0].NextSteps)
	require.Empty(t, all[0].FieldDiffs, "no value: evidence keeps no field diff")
}

// A miss, its reason text and a recorded mock's name keep an HTTP call's
// method and its URL's shape (models.PathShape): no value in the URL that
// its look, or a test variable's place, marks.
func TestEvidenceKeepsAnHTTPCallsShape(t *testing.T) {
	miss := models.UnmatchedCall{Protocol: "HTTP", ActualSummary: "GET /users/alice@example.com/orders/ord_9f8e7d?token=s3cret", Destination: "api.internal:8080"}
	require.Equal(t, "GET /users/{}/orders/{}?token={}", sanitizedMiss(miss).ActualSummary)
	require.Equal(t, "GET /users/{}/orders/{}?token={} to api.internal:8080", missText(miss))
	mock := &models.Mock{Kind: models.HTTP, Spec: models.MockSpec{HTTPReq: &models.HTTPReq{Method: "DELETE", URL: "http://pay.internal:8443/carts/507f1f77bcf86cd799439011?force=true"}}}
	require.Equal(t, "DELETE pay.internal:8443/carts/{}?force={} (mock-3)", mockText("mock-3", mock))
	grpc := models.UnmatchedCall{Protocol: "gRPC", ActualSummary: "/orders.v1.OrderService/PlaceOrder", Destination: "orders:9090"}
	require.Equal(t, "/orders.v1.OrderService/PlaceOrder to orders:9090", missText(sanitizedMiss(grpc)), "a gRPC miss names its RPC")
	// A test variable's place names a path segment that holds the app's
	// value: it is {}, whatever its look.
	variable := sanitizedMiss(models.UnmatchedCall{Protocol: "HTTP", ActualSummary: "GET /orders/kqzxwv", MatchPhase: models.MatchPhaseVariable, ClosestMock: "mock-1",
		FieldDiffs: []models.MockFieldDiff{{Path: "url.path[1]", Expected: "kqzxwv", Actual: "kqzxwv"}}})
	require.Equal(t, "GET /orders/{}", variable.ActualSummary)
	require.Equal(t, "GET /orders/{}", missText(variable))
	kept := sanitizedMiss(models.UnmatchedCall{Protocol: "HTTP", ActualSummary: "GET /orders/kqzxwv", MatchPhase: models.MatchPhaseVariable,
		VariablePlaces: []string{"url.path[1]", "body.users.alice@example.com"}})
	require.Equal(t, "GET /orders/{}", kept.ActualSummary)
	require.Equal(t, []string{"url.path[1]"}, kept.VariablePlaces, "a body place can name a JSON key that is a value: evidence keeps path places only")
	declared := &models.Mock{Kind: models.HTTP, Spec: models.MockSpec{HTTPReq: &models.HTTPReq{Method: "GET", URL: "http://store/orders/kqzxwv"},
		Variables: models.MockVariables{"orderId": {Recorded: "kqzxwv", Bind: "url.path[1]"}}}}
	require.Equal(t, "GET store/orders/{} (mock-1)", mockText("mock-1", declared), "a mock's declared variable place holds a recorded value")
	r := evidenceReason("orders::TestA", &models.ScopeEvidence{Misses: []models.UnmatchedCall{sanitizedMiss(miss)}, Unconsumed: []string{"mock-3"}}, map[string]*models.Mock{"mock-3": mock}, time.Time{}, nil, scopeSet{}, "")
	for _, v := range []string{"alice@example.com", "ord_9f8e7d", "s3cret", "507f1f77bcf86cd799439011", "true"} {
		require.NotContains(t, r, v)
	}
}

// A failed test's reason states what keploy saw, and names the file the
// replay writes its report to: no command that presumes the change was
// intended (re-record it) or that the test is flaky (quarantine it). What to
// do is the end of the replay's output, which knows every test's evidence.
func TestTheReasonNamesTheReportAndNoRemedy(t *testing.T) {
	ev := &models.ScopeEvidence{Misses: []models.UnmatchedCall{{Protocol: "HTTP", ActualSummary: "GET /x", Destination: "h:80", Differs: []string{"header.accept"}}},
		Unconsumed: []string{"m"}}
	r := evidenceReason("tests/a.py::test_x[1-2] y", ev, nil, time.Time{}, nil, scopeSet{}, "keploy/reports/20261027T112439Z-1-abcdef/replay.yaml")
	require.Equal(t, "keploy: GET /x to h:80 had no recorded answer (header.accept differs); recorded call m was never made. Details: keploy/reports/20261027T112439Z-1-abcdef/replay.yaml", r)
	for _, advice := range []string{"intended", "re-record", "keploy mock record", "flaky", "quarantine"} {
		require.NotContains(t, r, advice)
	}
	// With no report named (a CLI that writes none), the facts alone.
	require.Equal(t, "keploy: recorded call m was never made.", evidenceReason("t", &models.ScopeEvidence{Unconsumed: []string{"m"}}, nil, time.Time{}, nil, scopeSet{}, ""))
}

// The reason a failed test is given names the report the CLI pushed with the
// gate; a session that pushed none names none.
func TestTheGatePushNamesTheReport(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	require.Equal(t, "", a.reportFile())
	require.NoError(t, a.SetScopeSkips(context.Background(), nil, nil, nil, false, "keploy/reports/r1/replay.yaml"))
	require.Equal(t, "keploy/reports/r1/replay.yaml", a.reportFile())
	require.NoError(t, a.SetScopeSkips(context.Background(), nil, nil, nil, false, ""))
	require.Equal(t, "", a.reportFile())
}

// A harness shows the agent's text as it stands, so a build whose commands
// need more than keploy's sets RunnableText, and both of the agent's answers
// that print a command go through it: the reason of the test it failed, and a
// refusal's remedy. Left as it is, it changes neither (the rows above pin that
// text word for word).
func TestWhatTheAgentTellsAHarnessGoesThroughRunnableText(t *testing.T) {
	kept := RunnableText
	t.Cleanup(func() { RunnableText = kept })
	RunnableText = func(text string) string { return "[" + text + "]" }

	a, p := wireAgent(t, models.MODE_TEST)
	ctx := context.Background()
	_, serr := a.ClaimInstance(ctx, models.InstanceReq{Key: "orders"}, os.Getpid())
	require.Nil(t, serr)
	_, serr = a.ProvenBegin(ctx, begin("TestPlaceOrder"))
	require.Nil(t, serr)
	p.misses = []models.UnmatchedCall{{Protocol: "HTTP", ActualSummary: "GET /x", Destination: "127.0.0.1:18282"}}
	e, serr := a.ProvenEnd(ctx, models.ScopeReq{Name: "TestPlaceOrder", Outcome: "passed"})
	require.Nil(t, serr)
	require.Equal(t, models.ScopeActionFail, e.Action)
	require.Equal(t, "[keploy: GET /x to 127.0.0.1:18282 had no recorded answer.]", e.Reason)

	refused := scopeErr(http.StatusConflict, models.ScopeErrNotInRun, "not in a run", "run it through keploy")
	require.Equal(t, "not in a run", refused.Message)
	require.Equal(t, "[run it through keploy]", refused.Remedy)
}

// A claim whose process exited is no claim: a begin under it is refused, so
// a test is never given another process's key.
func TestABeginUnderADeadClaimIsRefused(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	ctx := context.Background()
	gone := child(t)
	_, serr := a.ClaimInstance(ctx, models.InstanceReq{Key: "pkg1"}, gone.Process.Pid)
	require.Nil(t, serr)
	kill(t, gone)
	_, serr = a.ProvenBegin(ctx, begin("TestFromPkg2"))
	require.NotNil(t, serr)
	require.Equal(t, models.ScopeErrNotInRun, serr.Code)
}

// A claim whose read of the run's misses failed is not made: its retry
// reads them again, so they are never charged to its first test.
func TestAClaimWhoseMissReadFailedIsNotMade(t *testing.T) {
	a, p := wireAgent(t, models.MODE_TEST)
	ctx := context.Background()
	p.missErr = errors.New("the drain did not finish")
	_, serr := a.ClaimInstance(ctx, models.InstanceReq{Key: "o"}, os.Getpid())
	require.NotNil(t, serr)
	a.provenMu.Lock()
	require.Zero(t, a.proven.claim.pid, "the claim was made")
	a.provenMu.Unlock()
	p.missErr = nil
	p.misses = []models.UnmatchedCall{{Protocol: "HTTP", ActualSummary: "GET /before"}}
	claimSelf(t, a)
	_, serr = a.ProvenBegin(ctx, begin("TestA"))
	require.Nil(t, serr)
	e, serr := a.ProvenEnd(ctx, models.ScopeReq{Name: "TestA", Outcome: "passed"})
	require.Nil(t, serr)
	require.Empty(t, e.Action, "the miss made before the claim failed the first test")
}

// Once the run's windows are read the run is over: a claim or a begin then
// is refused, as nothing it does would be read.
func TestNothingIsBegunAfterTheFinalRead(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	ctx := context.Background()
	claimSelf(t, a)
	_, err := a.FinalScopeWindows(ctx)
	require.NoError(t, err)
	_, serr := a.ProvenBegin(ctx, begin("TestLate"))
	require.NotNil(t, serr)
	require.Equal(t, http.StatusConflict, serr.Status)
	_, serr = a.ClaimInstance(ctx, models.InstanceReq{Key: "o"}, os.Getpid())
	require.NotNil(t, serr)
	require.NoError(t, a.resetSession(context.Background()))
	claimSelf(t, a)
	_, serr = a.ProvenBegin(ctx, begin("TestNextSession"))
	require.Nil(t, serr, "a new session opens the wire again")
}

// A read that fails after the test's misses were found keeps them: they are
// its whatever else could not be told. Here the proxy was not serving the
// test exactly at its end.
func TestAFailedConsumptionReadKeepsTheTestsMisses(t *testing.T) {
	a, p := wireAgent(t, models.MODE_TEST)
	storeMocks(a, httpMock("mock-1", "GET", "http://h/x"))
	a.scopeTable = map[string][]string{"o::TestA": {"mock-1"}}
	p.misses = []models.UnmatchedCall{{Protocol: "HTTP", ActualSummary: "POST /audit"}}
	ev, err := a.testEvidence(context.Background(), "o::TestA", true, testBegin{})
	require.ErrorContains(t, err, "was not serving o::TestA exactly")
	require.NotNil(t, ev)
	require.Len(t, ev.Misses, 1)
}

// A call made outside every test, before the test that ends began, is no
// call of that test's: the test framework set its window. It is charged to
// no test (the run's receipt lists it), and the test's evidence holds only
// what it made. A miss without a time, one filed while a test was open
// (the previous test's call still in flight), and any miss read when the
// test's begin is not known stay the ending test's.
func TestAMissOutsideEveryTestIsChargedToNoTest(t *testing.T) {
	began := time.Now()
	misses := []models.UnmatchedCall{
		{Protocol: "HTTP", ActualSummary: "GET /tick", Destination: "between:80", Kind: models.MissOutsideTest, At: began.Add(-time.Second)},
		{Protocol: "HTTP", ActualSummary: "GET /late", Destination: "late:80", Kind: models.MissInTest, At: began.Add(-time.Second)},
		{Protocol: "HTTP", ActualSummary: "GET /untimed", Destination: "untimed:80", Kind: models.MissOutsideTest},
		{Protocol: "HTTP", ActualSummary: "GET /ending", Destination: "ending:80", Kind: models.MissOutsideTest, At: began.Add(time.Second)},
		{Protocol: "HTTP", ActualSummary: "GET /own", Destination: "own:80", Kind: models.MissInTest, At: began.Add(time.Second)},
	}
	for _, c := range []struct {
		name      string
		beganAt   time.Time
		uncharged []string
	}{
		{"begin known", began, []string{"between:80"}},
		{"begin not known", time.Time{}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			a, p := wireAgent(t, models.MODE_TEST)
			p.misses = append([]models.UnmatchedCall(nil), misses...)
			ev, err := a.testEvidence(context.Background(), "o::TestA", false, testBegin{at: c.beganAt})
			require.NoError(t, err)
			var listed, uncharged []string
			for _, m := range ev.Misses {
				listed = append(listed, m.Destination)
			}
			for _, m := range a.takeChargedMisses() {
				if m.ChargedTo == "" {
					uncharged = append(uncharged, m.Destination)
				} else {
					require.Equal(t, "o::TestA", m.ChargedTo)
				}
			}
			require.Equal(t, c.uncharged, uncharged, "the misses charged to no test")
			var want []string
			for _, m := range misses {
				if !slices.Contains(c.uncharged, m.Destination) {
					want = append(want, m.Destination)
				}
			}
			require.Equal(t, want, listed, "the misses the ending test's evidence lists")
		})
	}
}

// A miss is placed by the round its call was marked in (models.MissMark),
// never by when keploy decided it: under load keploy answers a call after
// the replay began the next test, and that test, which never made the call,
// must not fail for it. The rows are the shapes of a loaded replay: a
// delete the application made between two tests, decided 3 ms after the next
// test's view was installed, is charged to no test; a call of the previous
// test's, read after that test's end was read and decided after the next
// one's install, is charged to no test and names the test it was made in. A
// call marked in the ending test's own view, one marked in the pool view
// after it (made as it ended), one of an earlier opening of the same test,
// one marked in a later staging, and an in-test one whose mark names no test
// stay its own. A call the last test of the set before made, which keploy
// decided only after this set's mocks were staged (the proxy keeps it for
// this set's first read naming that test as an earlier set's,
// EarlierSetTest), is charged to no test and names the test it was made in,
// also when that test has the ending test's name, with or without its round,
// and whether or not the install or the begin is known; one of that set made
// while no test's view named one (EarlierSet, no test) is charged to no test
// and names none, the same way. A call made before
// the set's first test whose mark names a test is listed under it where the
// install is known. A miss with no mark, and every other miss read when the
// install's round is not known, keep the time rule.
func TestAMissIsChargedByTheRoundItsCallWasMarkedIn(t *testing.T) {
	const ending, previous, lastOfSetBefore = "o::TestUnauthenticated", "o::TestDashboardAppOperations", "o::TestAppSearchFilter"
	began := time.Now()
	installed := testBegin{at: began, epoch: 3, bounds: 10, round: true}
	late := began.Add(3200 * time.Microsecond)
	pool := func(bounds uint64) models.MissMark { return models.MissMark{Epoch: 3, Bounds: bounds, Known: true} }
	of := func(test string, epoch, bounds uint64) models.MissMark {
		return models.MissMark{Epoch: epoch, Bounds: bounds, Test: test, Known: true}
	}
	misses := []models.UnmatchedCall{
		{Protocol: "Mongo", ActualSummary: "delete on api-server.{}", Destination: "between:27017", Kind: models.MissOutsideTest, At: late, Marked: pool(9)},
		{Protocol: "Mongo", ActualSummary: "delete on {}", Destination: "earlier-set:27017", Kind: models.MissOutsideTest, At: late, Marked: models.MissMark{Epoch: 2, Bounds: 40, Known: true}},
		{Protocol: "Mongo", ActualSummary: "find on api-server.{}", Destination: "set-before-last:27017", Kind: models.MissOutsideTest, EarlierSetTest: lastOfSetBefore, At: late, Marked: of(lastOfSetBefore, 2, 40)},
		{Protocol: "Mongo", ActualSummary: "find on api-server.{}", Destination: "set-before-same-name:27017", Kind: models.MissOutsideTest, EarlierSetTest: ending, At: late, Marked: of(ending, 2, 40)},
		{Protocol: "Mongo", ActualSummary: "find on api-server.{}", Destination: "set-before-unrounded:27017", Kind: models.MissOutsideTest, EarlierSetTest: lastOfSetBefore, At: late},
		{Protocol: "Mongo", ActualSummary: "find on api-server.{}", Destination: "set-before-no-test:27017", Kind: models.MissOutsideTest, EarlierSet: 1, At: late},
		{Protocol: "Mongo", ActualSummary: "find on api-server.{}", Destination: "before-set-named:27017", Kind: models.MissOutsideTest, BeforeSet: true, At: late, Marked: of(previous, 3, 8)},
		{Protocol: "Mongo", ActualSummary: "find on api-server.{}", Destination: "previous:27017", Kind: models.MissInTest, At: late, Marked: of(previous, 3, 8)},
		{Protocol: "Mongo", ActualSummary: "find on api-server.{}", Destination: "previous-extra:27017", Kind: models.MissExtraCall, At: late, Marked: of(previous, 3, 8)},
		{Protocol: "Mongo", ActualSummary: "find on api-server.{}", Destination: "own:27017", Kind: models.MissInTest, At: late, Marked: of(ending, 3, 10)},
		{Protocol: "Mongo", ActualSummary: "find on api-server.{}", Destination: "own-earlier-opening:27017", Kind: models.MissInTest, At: late, Marked: of(ending, 3, 6)},
		{Protocol: "Mongo", ActualSummary: "delete on api-server.{}", Destination: "as-it-ended:27017", Kind: models.MissOutsideTest, At: late, Marked: pool(11)},
		{Protocol: "Mongo", ActualSummary: "find on api-server.{}", Destination: "another-after:27017", Kind: models.MissInTest, At: late, Marked: of(previous, 3, 10)},
		{Protocol: "Mongo", ActualSummary: "find on api-server.{}", Destination: "unnamed:27017", Kind: models.MissInTest, At: late, Marked: of("", 3, 8)},
		{Protocol: "Mongo", ActualSummary: "delete on api-server.{}", Destination: "next-staging:27017", Kind: models.MissOutsideTest, At: late, Marked: models.MissMark{Epoch: 4, Bounds: 5, Known: true}},
		{Protocol: "Mongo", ActualSummary: "delete on api-server.{}", Destination: "filed-early:27017", Kind: models.MissOutsideTest, At: began.Add(-time.Millisecond), Marked: pool(9)},
		{Protocol: "HTTP", ActualSummary: "GET /tick", Destination: "unmarked-before:80", Kind: models.MissOutsideTest, At: began.Add(-time.Millisecond)},
		{Protocol: "HTTP", ActualSummary: "GET /tick", Destination: "unmarked-late:80", Kind: models.MissOutsideTest, At: late},
	}
	for _, c := range []struct {
		name  string
		began testBegin
		// uncharged is, by destination, each miss charged to no test, with
		// the window it names.
		uncharged map[string]string
	}{
		{"install known", installed, map[string]string{
			"between:27017": "", "earlier-set:27017": "", "set-before-last:27017": lastOfSetBefore, "set-before-same-name:27017": ending, "set-before-unrounded:27017": lastOfSetBefore, "set-before-no-test:27017": "", "before-set-named:27017": previous, "previous:27017": previous, "previous-extra:27017": previous, "filed-early:27017": "", "unmarked-before:80": "",
		}},
		{"install not known", testBegin{at: began}, map[string]string{"set-before-last:27017": lastOfSetBefore, "set-before-same-name:27017": ending, "set-before-unrounded:27017": lastOfSetBefore, "set-before-no-test:27017": "", "filed-early:27017": "", "unmarked-before:80": ""}},
		{"begin not known", testBegin{}, map[string]string{"set-before-last:27017": lastOfSetBefore, "set-before-same-name:27017": ending, "set-before-unrounded:27017": lastOfSetBefore, "set-before-no-test:27017": ""}},
	} {
		t.Run(c.name, func(t *testing.T) {
			a, p := wireAgent(t, models.MODE_TEST)
			p.misses = append([]models.UnmatchedCall(nil), misses...)
			ev, err := a.testEvidence(context.Background(), ending, false, c.began)
			require.NoError(t, err)
			var listed []string
			for _, m := range ev.Misses {
				listed = append(listed, m.Destination)
			}
			uncharged := map[string]string{}
			for _, m := range a.takeChargedMisses() {
				if m.ChargedTo == "" {
					uncharged[m.Destination] = m.WindowOf
				} else {
					require.Equal(t, ending, m.ChargedTo)
				}
			}
			require.Equal(t, c.uncharged, uncharged, "the misses charged to no test, and the window each names")
			var want []string
			for _, m := range misses {
				if _, ok := c.uncharged[m.Destination]; !ok {
					want = append(want, m.Destination)
				}
			}
			require.Equal(t, want, listed, "the misses the ending test's evidence lists")
		})
	}
}

// A test recorded with no call, or one the mapping omits, owns no test mock:
// no other test's mock answers it.
func TestATestRecordedWithNoCallIsServedNoPerTestMock(t *testing.T) {
	a, p := wireAgent(t, models.MODE_TEST)
	storeMocks(a, httpMock("mock-1", "GET", "http://h/other-tests-call"))
	a.scopeTable = map[string][]string{"o::TestPure": {}, "o::TestOther": {"mock-1"}}
	claimSelf(t, a)
	ctx := context.Background()
	for _, name := range []string{"TestPure", "TestUnmapped"} {
		_, serr := a.ProvenBegin(ctx, begin(name))
		require.Nil(t, serr)
		p.mu.Lock()
		require.Equal(t, "o::"+name, p.exactTest)
		require.Empty(t, p.exactNames, "another test's mock was served to %s", name)
		p.mu.Unlock()
		e, serr := a.ProvenEnd(ctx, models.ScopeReq{Name: name, Outcome: "passed"})
		require.Nil(t, serr)
		require.Empty(t, e.Action, "a test that owns nothing and called nothing passes")
	}
}

// A test whose end could not restore the pool is counted failed, in its
// window as in its answer.
func TestATestWhoseEndFailedIsCountedFailed(t *testing.T) {
	a, p := wireAgent(t, models.MODE_TEST)
	storeMocks(a, httpMock("mock-1", "GET", "http://h/x"))
	a.scopeTable = map[string][]string{"o::TestA": {"mock-1"}}
	p.served = map[string]uint64{}
	claimSelf(t, a)
	_, serr := a.ProvenBegin(context.Background(), begin("TestA"))
	require.Nil(t, serr)
	p.mu.Lock()
	p.served["mock-1"] = 1
	p.setErr = errors.New("the proxy refused the pool")
	p.mu.Unlock()
	_, serr = a.ProvenEnd(context.Background(), models.ScopeReq{Name: "TestA", Outcome: "passed"})
	require.NotNil(t, serr)
	p.mu.Lock()
	p.setErr = nil
	p.mu.Unlock()
	refusals := refusalCodes(a)
	w := windowOf(t, a, "o::TestA")
	require.Equal(t, models.ScopeOutcomeFailed, w.Outcome)
	require.Contains(t, w.Evidence.Reason, "could not end o::TestA")
	require.False(t, w.Evidence.Unread, "keploy read what the test did")
	require.Equal(t, []string{models.ScopeErrInternal}, refusals, "keploy could not end the test: the run's, never the test's evidence")
}

// refusalCodes are the codes of the refusals the run has kept.
func refusalCodes(a *Agent) []string {
	var out []string
	for _, w := range a.claimWindows() {
		if w.Refused != nil {
			out = append(out, w.Refused.Code)
		}
	}
	return out
}

// A test whose name holds "::" (a subtest named after an IPv6 address) runs;
// its ID escapes the name, so the ID's last "::" still ends its path.
func TestATestNamedWithTheIDSeparatorRuns(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_RECORD)
	ctx := context.Background()
	claimSelf(t, a)
	_, serr := a.ProvenBegin(ctx, begin("TestDial/[::1]:8080"))
	require.Nil(t, serr)
	_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: "TestDial/[::1]:8080", Outcome: "passed"})
	require.Nil(t, serr)
	require.Equal(t, models.ScopeOutcomePassed, windowOf(t, a, "o::TestDial/[%3A%3A1]:8080").Outcome)
}

// A claim the agent reads as its own (its port went through its own proxy)
// is refused, saying why.
func TestTheAgentRefusesItsOwnClaim(t *testing.T) {
	was := agentPID
	agentPID = os.Getpid()
	t.Cleanup(func() { agentPID = was })
	a, _ := wireAgent(t, models.MODE_TEST)
	_, serr := a.ClaimInstance(context.Background(), models.InstanceReq{Key: "o"}, os.Getpid())
	require.NotNil(t, serr)
	require.Contains(t, serr.Message, "read itself as the caller")
}

// A read that returns misses together with an error keeps them: they fail
// the test, whose end answers it failed and names the read's error, and
// they stay in the run's misses.
func TestMissesReadWithAnErrorAreKept(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	p := &partialProxy{wireProxy: &wireProxy{served: map[string]uint64{}}}
	a.Proxy = p
	ctx := context.Background()
	claimSelf(t, a)
	_, serr := a.ProvenBegin(ctx, begin("TestA"))
	require.Nil(t, serr)
	p.misses = []models.UnmatchedCall{{Protocol: "HTTP", ActualSummary: "POST /audit"}}
	p.err = errors.New("some misses were not read")
	e, serr := a.ProvenEnd(ctx, models.ScopeReq{Name: "TestA", Outcome: "passed"})
	require.Nil(t, serr, "a miss keploy saw is judged: the end answers, not keploy's error")
	require.Equal(t, models.ScopeActionFail, e.Action)
	require.Contains(t, e.Reason, "keploy could not read all of what o::TestA did: ")
	require.Contains(t, e.Reason, "some misses were not read")
	w := windowOf(t, a, "o::TestA")
	require.Equal(t, models.ScopeOutcomeFailed, w.Outcome)
	require.False(t, w.Evidence.Unread)
	require.Len(t, w.Evidence.Misses, 1)
	_, err := a.GetMockErrors(ctx)
	require.Error(t, err, "the read still fails")
	p.err = nil
	all, err := a.GetMockErrors(ctx)
	require.NoError(t, err)
	require.Len(t, all, 1, "the run's misses lost the test's")
}

// partialProxy returns its misses together with an error, as a proxy whose
// read was not whole does.
type partialProxy struct {
	*wireProxy
	misses []models.UnmatchedCall
	err    error
}

func (p *partialProxy) GetMockErrors(context.Context) ([]models.UnmatchedCall, error) {
	m, err := p.misses, p.err
	p.misses = nil
	return m, err
}

// A read that could not vouch for every miss (ErrUnmatchedCallsUnread) is
// answered with what it read, the misses already charged to tests included:
// the run's last read may be one, and nothing reads after it.
func TestAnUnreadReadKeepsTheChargedMisses(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	p := &partialProxy{wireProxy: &wireProxy{served: map[string]uint64{}}}
	a.Proxy = p
	ctx := context.Background()
	claimSelf(t, a)
	_, serr := a.ProvenBegin(ctx, begin("TestA"))
	require.Nil(t, serr)
	p.misses = []models.UnmatchedCall{{Protocol: "HTTP", ActualSummary: "POST /audit"}}
	_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: "TestA", Outcome: "passed"})
	require.Nil(t, serr)
	p.misses = []models.UnmatchedCall{{Protocol: "HTTP", ActualSummary: "GET /late"}}
	p.err = fmt.Errorf("%w: the drain stopped", models.ErrUnmatchedCallsUnread)
	all, err := a.GetMockErrors(ctx)
	require.ErrorIs(t, err, models.ErrUnmatchedCallsUnread)
	require.Len(t, all, 2, "the charged miss and the partial read")
}

// filteredNames is what exact serving was last told to serve: the open
// test's test mocks, or the pool slice between tests.
func (p *wireProxy) filteredNames() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.exactNames...)
}

// Between tests the agent serves the pool slice of the current claim's key
// (design v14 §5.2, U21): before any claim the keyless slice, after a claim
// its key's, during a test the test's own mocks, and after it the key's
// slice again. Another key's pool mock never answers.
func TestBetweenTestsTheCurrentKeysPoolSliceIsServed(t *testing.T) {
	a, p := wireAgent(t, models.MODE_TEST)
	storeMocks(a,
		httpMock("mock-1", "GET", "http://h/orders-setup"),
		httpMock("mock-2", "GET", "http://h/before-any-claim"),
		httpMock("mock-3", "GET", "http://h/test-a"),
		httpMock("mock-4", "GET", "http://h/users-setup"))
	ctx := context.Background()
	a.scopeTable = map[string][]string{"o::TestA": {"mock-3"}}
	require.NoError(t, a.SetScopePool(ctx, map[string][]string{"o": {"mock-1"}, models.PoolKeyNone: {"mock-2"}, "users": {"mock-4"}}))
	require.Equal(t, []string{"mock-2"}, p.filteredNames(), "before any claim: the keyless slice")
	claimSelf(t, a)
	require.Equal(t, []string{"mock-1"}, p.filteredNames(), "after the claim: its key's slice")
	_, serr := a.ProvenBegin(ctx, begin("TestA"))
	require.Nil(t, serr)
	require.Equal(t, []string{"mock-3"}, p.filteredNames(), "during the test: its own mocks")
	p.served["mock-3"] = 1
	_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: "TestA", Outcome: "passed"})
	require.Nil(t, serr)
	require.Equal(t, []string{"mock-1"}, p.filteredNames(), "after the test: the key's slice again")
}

// The proxy is told every name the table's pool slices hold, of every key:
// what the learn steps read as the pool's when the replay sends no recorded
// windows. An empty table tells it no mock is the pool's.
func TestTheScopePoolTellsTheProxyWhatIsThePools(t *testing.T) {
	a, p := wireAgent(t, models.MODE_TEST)
	storeMocks(a, httpMock("mock-1", "GET", "http://h/a"), httpMock("mock-2", "GET", "http://h/b"), httpMock("mock-4", "GET", "http://h/c"))
	ctx := context.Background()
	require.NoError(t, a.SetScopePool(ctx, map[string][]string{"o": {"mock-1"}, models.PoolKeyNone: {"mock-2"}, "users": {"mock-4"}}))
	require.Equal(t, []string{"mock-1", "mock-2", "mock-4"}, p.poolNames)
	require.NoError(t, a.SetScopePool(ctx, map[string][]string{}))
	require.NotNil(t, p.poolNames)
	require.Empty(t, p.poolNames)
}

// With the pool names, the proxy is told the key of the test process whose
// tests list each mock (teardownOwners), which bounds each process's
// teardown: a test's key is its ID's path where that path is a pool slice's
// key. A test whose ID names its test file, a test of a key with no pool
// slice (or the keyless one), and a mock tests of two keys list give "":
// such a mock bounds every process's teardown.
func TestTheScopePoolTellsTheProxyWhoseTestsListEachMock(t *testing.T) {
	a, p := wireAgent(t, models.MODE_TEST)
	storeMocks(a, httpMock("mock-1", "GET", "http://h/a"), httpMock("mock-2", "GET", "http://h/b"))
	a.scopeTable = map[string][]string{
		"a::TestA1":             {"m-a1", "m-shared"},
		"proj::a::TestA2":       {"m-a2"},
		"b::TestB":              {"m-b", "m-shared"},
		"a/a_test.go::TestFile": {"m-file"},
		"c::TestC":              {"m-c"},
		"-::TestNone":           {"m-none"},
		"TestBare":              {"m-bare"},
		"b::TestB/[%3A%3A1]":    {"m-b2"},
	}
	require.NoError(t, a.SetScopePool(context.Background(), map[string][]string{"a": {"mock-1"}, "b": {"mock-2"}, models.PoolKeyNone: {}}))
	require.Equal(t, map[string]string{
		"m-a1": "a", "m-a2": "a", "m-b": "b", "m-b2": "b",
		"m-shared": "", "m-file": "", "m-c": "", "m-none": "", "m-bare": "",
	}, p.poolOwners)
	// And the table itself, which tells the run of a test's recording on no
	// clock (the clock its other recordings are on): a copy, so a later
	// table the agent installs never changes the one the proxy holds.
	require.Equal(t, a.scopeTable, p.poolTests)
	a.scopeTable["a::TestA1"] = []string{"m-later"}
	require.Equal(t, []string{"m-a1", "m-shared"}, p.poolTests["a::TestA1"])
}

// Without the slices (a CLI that sent none) no data-plane pool mock answers
// between tests: the whole pool is never armed.
func TestWithoutPoolSlicesNoPoolMockIsServed(t *testing.T) {
	a, p := wireAgent(t, models.MODE_TEST)
	storeMocks(a, httpMock("mock-1", "GET", "http://h/x"), httpMock("mock-3", "GET", "http://h/test-a"))
	ctx := context.Background()
	a.scopeTable = map[string][]string{"o::TestA": {"mock-3"}}
	claimSelf(t, a)
	_, serr := a.ProvenBegin(ctx, begin("TestA"))
	require.Nil(t, serr)
	p.served["mock-3"] = 1
	_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: "TestA", Outcome: "passed"})
	require.Nil(t, serr)
	require.Empty(t, p.filteredNames())
	p.mu.Lock()
	defer p.mu.Unlock()
	require.Empty(t, p.exactTest)
}

// Each claim is in the run's windows, in order, so a record tags each pool
// mock with the key it was made under; a re-claim by the claimer with the
// same key adds none.
func TestTheClaimsAreInTheWindows(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_RECORD)
	claimSelf(t, a)
	claimSelf(t, a)
	ws, err := a.GetScopeWindows(context.Background())
	require.NoError(t, err)
	var claims []string
	for _, w := range ws {
		if w.Claim != "" {
			claims = append(claims, w.Claim)
			require.False(t, w.Start.IsZero())
		}
	}
	require.Equal(t, []string{"o"}, claims)
	require.NoError(t, a.resetSession(context.Background()))
	ws, err = a.GetScopeWindows(context.Background())
	require.NoError(t, err)
	for _, w := range ws {
		require.Empty(t, w.Claim, "the claims belong to the session that made them")
	}
}

// An empty pool (a recording with no start-up mock) is a pool: between
// tests no pool mock answers, and no test's own mock.
func TestAnEmptyPoolServesNoPoolMock(t *testing.T) {
	a, p := wireAgent(t, models.MODE_TEST)
	storeMocks(a, httpMock("mock-1", "GET", "http://h/test-a"), httpMock("mock-2", "GET", "http://h/test-b"))
	ctx := context.Background()
	a.scopeTable = map[string][]string{"o::TestA": {"mock-1"}, "o::TestB": {"mock-2"}}
	require.NoError(t, a.SetScopePool(ctx, map[string][]string{}))
	require.Empty(t, p.filteredNames(), "before any claim: armed with no pool mock")
	claimSelf(t, a)
	_, serr := a.ProvenBegin(ctx, begin("TestA"))
	require.Nil(t, serr)
	p.served["mock-1"] = 1
	_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: "TestA", Outcome: "passed"})
	require.Nil(t, serr)
	require.Empty(t, p.filteredNames(), "between tests no test's mock answers")
}

// A refusal is in the run's windows, once when repeated, and the session
// keeps a bounded number of them.
func TestRefusalsAreInTheWindows(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	r := models.RunRefusal{Code: models.ScopeErrOneTestProcess, Message: "a second test process"}
	a.NoteRefusal(r)
	a.NoteRefusal(r)
	a.NoteRefusal(models.RunRefusal{Code: "go_test_parallel", Message: "go test -p 2"})
	ws, err := a.GetScopeWindows(context.Background())
	require.NoError(t, err)
	var got []string
	for _, w := range ws {
		if w.Refused != nil {
			got = append(got, w.Refused.Code)
		}
	}
	require.Equal(t, []string{models.ScopeErrOneTestProcess, "go_test_parallel"}, got)
	for i := 0; i < 2*maxRefusals; i++ {
		a.NoteRefusal(models.RunRefusal{Code: "c", Message: fmt.Sprint(i)})
	}
	require.Len(t, a.claimWindows(), maxRefusals)
	require.NoError(t, a.resetSession(context.Background()))
	require.Empty(t, a.claimWindows(), "the refusals belong to their session")
}

// A variable that did not hold keeps, as evidence, the place it did not hold
// at, never a value.
func TestSanitizedMissKeepsTheVariablesPlaceNotItsValues(t *testing.T) {
	m := sanitizedMiss(models.UnmatchedCall{Protocol: "HTTP", ActualSummary: "GET /orders/o9abc", ClosestMock: "mock-2",
		MatchPhase: models.MatchPhaseVariable, Diff: `variable orderId is "o1abc" ...`,
		NextSteps:  "the application sent another value at url.path[1] than the one it made in this test",
		FieldDiffs: []models.MockFieldDiff{{Path: "url.path[1]", Kind: models.DiffKindVariable, Expected: "o1abc", Actual: "o9abc"}}})
	if len(m.FieldDiffs) != 1 || m.FieldDiffs[0].Path != "url.path[1]" || m.FieldDiffs[0].Expected != "" || m.FieldDiffs[0].Actual != "" {
		t.Fatalf("field diffs %+v", m.FieldDiffs)
	}
	if m.Diff != "" || strings.Contains(m.NextSteps, "o1abc") || strings.Contains(m.NextSteps, "o9abc") || !strings.Contains(m.NextSteps, "mock-2") {
		t.Fatalf("evidence %+v", m)
	}
	// A body place keeps only that it is in the body: a JSON key can be a
	// value the app sent.
	b := sanitizedMiss(models.UnmatchedCall{Protocol: "HTTP", ActualSummary: "POST /x", ClosestMock: "mock-3", MatchPhase: models.MatchPhaseVariable,
		FieldDiffs: []models.MockFieldDiff{
			{Path: `body.users["alice@x.com"].id`, Kind: models.DiffKindTypeChanged, Expected: `"1"`, Actual: "1"},
			{Path: `body[0]["bob@x.com"]`, Kind: models.DiffKindVariable, Expected: "a", Actual: "b"},
		}})
	if len(b.FieldDiffs) != 2 || b.FieldDiffs[0].Path != "body" || b.FieldDiffs[0].Kind != models.DiffKindTypeChanged || b.FieldDiffs[0].Expected != "" || b.FieldDiffs[1].Path != "body" {
		t.Fatalf("body places kept as %+v", b.FieldDiffs)
	}
}

// The proven wire carries no pid, runner clock, folder or suite: a begin
// or an end that sends one predates the protocol, and is refused, naming
// them: a refused begin opens nothing, and a refused end fails and closes
// the test it names. A v1 body runs.
func TestTheWireRefusesThePidClockAndFolderOfTheOldWire(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	ctx := context.Background()
	claimSelf(t, a)
	for _, tc := range []struct {
		req  models.ScopeReq
		sent string
	}{
		{models.ScopeReq{Name: "TestA", CanSkip: true, Pid: 4242}, "pid"},
		{models.ScopeReq{Name: "TestA", CanSkip: true, At: time.Unix(1_800_000_000, 0)}, "at"},
		{models.ScopeReq{Name: "TestA", CanSkip: true, Dir: "/repo/o"}, "dir"},
		{models.ScopeReq{Name: "TestA", CanSkip: true, Pid: 1, Dir: "/repo/o"}, "pid, dir"},
	} {
		_, serr := a.ProvenBegin(ctx, tc.req)
		require.NotNil(t, serr, tc.sent)
		require.Equal(t, models.ScopeErrUpgradeIntegration, serr.Code, tc.sent)
		require.Contains(t, serr.Message, "sends "+tc.sent+", which keploy's scope protocol v1 does not use", tc.sent)
	}
	_, serr := a.ProvenBegin(ctx, begin("TestA"))
	require.Nil(t, serr, "nothing was opened by a refused begin")
	_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: "TestA", Outcome: "passed", Pid: 4242})
	require.NotNil(t, serr)
	require.Equal(t, models.ScopeErrUpgradeIntegration, serr.Code)
	_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: "TestA", Outcome: "passed", Suite: true})
	require.NotNil(t, serr)
	require.Contains(t, serr.Message, "sends suite")
	_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: "TestA", Outcome: "passed"})
	require.NotNil(t, serr, "the refused end failed and closed the test it named")
	require.Equal(t, models.ScopeErrNotOpen, serr.Code)
}

// An end the wire refuses for the old wire's fields fails and closes the
// test it names, with keploy's reason: left open, the next begin would be
// refused one_test_at_a_time and the run blamed for two tests at once.
func TestAnEndWithTheOldWiresFieldsFailsTheOpenTest(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	ctx := context.Background()
	claimSelf(t, a)
	_, serr := a.ProvenBegin(ctx, begin("TestA"))
	require.Nil(t, serr)
	_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: "TestA", Outcome: "passed", Pid: 4242})
	require.NotNil(t, serr)
	require.Equal(t, models.ScopeErrUpgradeIntegration, serr.Code)
	_, serr = a.ProvenBegin(ctx, begin("TestB"))
	require.Nil(t, serr, "the refused end closed TestA: TestB begins")
	w := windowOf(t, a, "o::TestA")
	require.Equal(t, models.ScopeOutcomeFailed, w.Outcome)
	require.NotNil(t, w.Evidence)
	require.Contains(t, w.Evidence.Reason, "sends pid")
}

// A harness refused at every test, by turns at its begin and its end, adds
// each refusal once, and a refusal it has not made is still kept.
func TestARefusalIsKeptOnceWhateverCameBetween(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	begin := models.RunRefusal{Code: models.ScopeErrUpgradeIntegration, Message: "predates protocol v1"}
	end := models.RunRefusal{Code: models.ScopeErrUpgradeIntegration, Message: "sends pid"}
	for i := 0; i < 2*maxRefusals; i++ {
		a.NoteRefusal(begin)
		a.NoteRefusal(end)
	}
	process := models.RunRefusal{Code: models.ScopeErrOneTestProcess, Message: "a second test process"}
	a.NoteRefusal(process)
	ws := a.claimWindows()
	var got []models.RunRefusal
	for _, w := range ws {
		if w.Refused != nil {
			got = append(got, *w.Refused)
		}
	}
	require.Equal(t, []models.RunRefusal{begin, end, process}, got)
}

// A miss's reason names the fields in which the call differed from its
// closest recording (row S1: "GET /users/{} had no recorded answer
// (body.role differs)"), and never a value: a map key the app sent (an ID,
// an email address) becomes {}, as a path's segments do.
func TestAMissNamesWhatDiffersWithoutValues(t *testing.T) {
	// The matcher names fields so already (it shapes each key); the
	// evidence shapes each part again, for a field named by any other means.
	miss := sanitizedMiss(models.UnmatchedCall{Protocol: "HTTP", ActualSummary: "POST /charge", Destination: "pay.internal",
		Differs: []string{"body.amount", "body.users.alice@example.role", "body.orders.123456.total", "header.authorization", "body.items[].sku9X0001234[]", "header.x-b3-traceid"}})
	// A header's name is the protocol's: never written {}.
	require.Equal(t, []string{"body.amount", "body.users.{}.role", "body.orders.{}.total", "header.authorization", "body.items[].{}[]", "header.x-b3-traceid"}, miss.Differs)
	reason := evidenceReason("orders::TestCharge", &models.ScopeEvidence{Misses: []models.UnmatchedCall{miss}}, nil, time.Time{}, nil, scopeSet{}, "")
	// Every field is named: when two changes are in one call, the one left
	// out could be the one that matters.
	require.Contains(t, reason, "POST /charge to pay.internal had no recorded answer (body.amount, body.users.{}.role, body.orders.{}.total, header.authorization, body.items[].{}[] and header.x-b3-traceid differ)")
	require.NotContains(t, reason, "alice")

	// The path-shape rule names both the call and its differing fields: no
	// ID, token or random key the app sent reaches the reason.
	shaped := sanitizedMiss(models.UnmatchedCall{Protocol: "HTTP", ActualSummary: "POST /charge/a1b2", Destination: "pay.internal",
		Differs: []string{"body.users.kqzx9w.role", "body.keys.NffrFeUfNVaHib", "query.ord_9f8e"}})
	shapedReason := evidenceReason("orders::TestCharge", &models.ScopeEvidence{Misses: []models.UnmatchedCall{shaped}}, nil, time.Time{}, nil, scopeSet{}, "")
	require.Contains(t, shapedReason, "POST /charge/{} to pay.internal had no recorded answer (body.users.{}.role, body.keys.{} and query.{} differ)")
	for _, v := range []string{"a1b2", "kqzx9w", "NffrFeUfNVaHib", "ord_9f8e"} {
		require.NotContains(t, shapedReason, v)
	}
	// The reason shapes what differs itself, part by part, for a miss not
	// shaped before (a backstop: the strict comparison shapes each key).
	raw := evidenceReason("t", &models.ScopeEvidence{Misses: []models.UnmatchedCall{{Protocol: "HTTP", ActualSummary: "POST /charge",
		Differs: []string{"body.users.kqzx9w.role"}}}}, nil, time.Time{}, nil, scopeSet{}, "")
	require.Contains(t, raw, "POST /charge had no recorded answer (body.users.{}.role differs)")

	// A call that differs in more than maxDiffersInline fields names that
	// many, and how many more the report names, when the reason names the
	// report; without one, every field.
	var many []string
	for i := 0; i < maxDiffersInline+3; i++ {
		name := string(rune('a' + i%26))
		if i >= 26 {
			name += name
		}
		many = append(many, "body."+name)
	}
	wide := models.UnmatchedCall{Protocol: "HTTP", ActualSummary: "POST /charge", Differs: many}
	bounded := evidenceReason("t", &models.ScopeEvidence{Misses: []models.UnmatchedCall{wide}}, nil, time.Time{}, nil, scopeSet{}, "keploy/reports/r/replay.yaml")
	require.Contains(t, bounded, "body.y and 3 more differ; all in Details). Details: keploy/reports/r/replay.yaml")
	require.NotContains(t, bounded, "body.z")
	require.Contains(t, evidenceReason("t", &models.ScopeEvidence{Misses: []models.UnmatchedCall{wide}}, nil, time.Time{}, nil, scopeSet{}, ""), "body.aa and body.bb differ)")

	one := evidenceReason("t", &models.ScopeEvidence{Misses: []models.UnmatchedCall{{Protocol: "HTTP", ActualSummary: "POST /charge", Differs: []string{"body.amount"}}}}, nil, time.Time{}, nil, scopeSet{}, "")
	require.Contains(t, one, "POST /charge had no recorded answer (body.amount differs)")
	two := evidenceReason("t", &models.ScopeEvidence{Misses: []models.UnmatchedCall{{Protocol: "HTTP", ActualSummary: "GET /x", Differs: []string{"host", "header.accept"}}}}, nil, time.Time{}, nil, scopeSet{}, "")
	require.Contains(t, two, "GET /x had no recorded answer (host and header.accept differ)")
	none := evidenceReason("t", &models.ScopeEvidence{Misses: []models.UnmatchedCall{{Protocol: "HTTP", ActualSummary: "GET /x"}}}, nil, time.Time{}, nil, scopeSet{}, "")
	require.Contains(t, none, "GET /x had no recorded answer.")
}

// A miss's reason says why a replay refused a field for a reason of its own
// (models.UnmatchedCall.FieldReasons: a learned read of the application's
// clock the call does not carry), the field and why, after the fields that
// differ, wherever the miss was made; never a value: the evidence keeps only
// a reason whose field is its own shape (an object key the app sent may be
// a value its why quotes), once.
func TestAMissSaysWhyAFieldWasRefused(t *testing.T) {
	since := "body.since was learned as a read of the application's clock, and the value this call carries is not a read of the application's clock made in this call's window: it changed"
	ttl := "body.expires was learned as clock + 30m, a read of the application's clock plus that offset, and the value this call carries is not a read of the application's clock plus that offset made in this call's window: it changed"
	miss := sanitizedMiss(models.UnmatchedCall{Protocol: "HTTP", ActualSummary: "GET /v1/usage", Destination: "api.internal",
		Differs:      []string{"body.since", "body.users.kqzx9w.since"},
		FieldReasons: []models.FieldReason{{Field: "body.since", Why: since}, {Field: "body.users.kqzx9w.since", Why: "body.users.kqzx9w.since was learned as a read of the application's clock"}, {Field: "body.since", Why: since}}})
	require.Equal(t, []models.FieldReason{{Field: "body.since", Why: since}}, miss.FieldReasons)
	began := time.Date(2026, 10, 27, 1, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name    string
		kind    string
		at      time.Time
		beganAt time.Time
		where   string
	}{
		{"in the test", models.MissInTest, began.Add(time.Second), began, " had no recorded answer"},
		{"before it began", models.MissInTest, began.Add(-time.Second), began, ", made before this one began, had no recorded answer"},
		{"as it ended", models.MissOutsideTest, began.Add(time.Second), began, ", made as this test ended, had no recorded answer"},
		{"outside every test", models.MissOutsideTest, time.Time{}, time.Time{}, ", made outside every test before this one began, had no recorded answer"},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := miss
			m.Kind, m.At = c.kind, c.at
			reason := evidenceReason("usage::TestUsage", &models.ScopeEvidence{Misses: []models.UnmatchedCall{m}}, nil, c.beganAt, nil, scopeSet{}, "")
			require.Contains(t, reason, "GET /v1/usage to api.internal"+c.where+" (body.since and body.users.{}.since differ: "+since+")")
			require.NotContains(t, reason, "kqzx9w")
		})
	}
	// Not sanitized first, the reason still drops a why its field may quote
	// a value in; with no field named as differing it gives the why alone,
	// and two are joined.
	two := evidenceReason("t", &models.ScopeEvidence{Misses: []models.UnmatchedCall{{Protocol: "HTTP", ActualSummary: "GET /x",
		FieldReasons: []models.FieldReason{{Field: "body.since", Why: since}, {Field: "body.users.kqzx9w.since", Why: "kqzx9w"}, {Field: "body.expires", Why: ttl}}}}}, nil, time.Time{}, nil, scopeSet{}, "")
	require.Contains(t, two, "GET /x had no recorded answer ("+since+"; "+ttl+")")
	require.NotContains(t, two, "kqzx9w")
	plain := evidenceReason("t", &models.ScopeEvidence{Misses: []models.UnmatchedCall{{Protocol: "HTTP", ActualSummary: "GET /x", Differs: []string{"body.q"}}}}, nil, time.Time{}, nil, scopeSet{}, "")
	require.Contains(t, plain, "GET /x had no recorded answer (body.q differs).")

	// The run's summary shows a miss's next step as evidence keeps it
	// (nextStepOf): a next step that names a field the call differs in keeps
	// its words with each path in its shape, and the why still reaches the
	// summary, with no value; the matcher's own advice keeps it too, once.
	advice := "fields differ: body.since, body.users.{}.since"
	mongo := sanitizedMiss(models.UnmatchedCall{Protocol: "MongoDB", Destination: "127.0.0.1:27017", MatchPhase: "body_mismatch", ClosestMock: "mock-12",
		NextSteps:    "fields differ: body.since, body.users.kqzx9w.since",
		FieldDiffs:   []models.MockFieldDiff{{Path: "body.since"}, {Path: "body.users.kqzx9w.since"}},
		FieldReasons: []models.FieldReason{{Field: "body.since", Why: since}, {Field: "body.users.kqzx9w.since", Why: "kqzx9w"}}})
	require.Equal(t, advice+" ("+since+")", mongo.NextSteps)
	require.NotContains(t, mongo.NextSteps, "kqzx9w")
	own := sanitizedMiss(models.UnmatchedCall{Protocol: "HTTP", NextSteps: "re-record the test",
		FieldReasons: []models.FieldReason{{Field: "body.since", Why: since}, {Field: "body.expires", Why: ttl}}})
	require.Equal(t, "re-record the test ("+since+"; "+ttl+")", own.NextSteps)
	said := sanitizedMiss(models.UnmatchedCall{Protocol: "HTTP", NextSteps: since, FieldReasons: []models.FieldReason{{Field: "body.since", Why: since}}})
	require.Equal(t, since, said.NextSteps, "a why the advice says already is not said twice")
	bare := sanitizedMiss(models.UnmatchedCall{Protocol: "HTTP", FieldReasons: []models.FieldReason{{Field: "body.since", Why: since}}})
	require.Equal(t, since, bare.NextSteps)

	// However many fields a replay refused, the test's reason and the
	// next step name the first three reasons and count the rest, so each
	// stays small.
	var many []models.FieldReason
	for i := 0; i < 60; i++ {
		f := "header.x-f" + strconv.Itoa(i)
		many = append(many, models.FieldReason{Field: f, Why: "keploy.yml's noise lets " + f + " vary only within \"^x$\"; the live value (a string of 2 bytes) is outside it, so it is compared"})
	}
	whys := many[0].Why + "; " + many[1].Why + "; " + many[2].Why + "; and 57 more reasons"
	sixty := evidenceReason("t", &models.ScopeEvidence{Misses: []models.UnmatchedCall{{Protocol: "HTTP", ActualSummary: "GET /x", FieldReasons: many}}}, nil, time.Time{}, nil, scopeSet{}, "")
	require.Contains(t, sixty, "GET /x had no recorded answer ("+whys+")")
	require.NotContains(t, sixty, many[3].Why)
	capped := sanitizedMiss(models.UnmatchedCall{Protocol: "HTTP", NextSteps: "re-record the test", FieldReasons: many})
	require.Equal(t, "re-record the test ("+whys+")", capped.NextSteps)
	require.Len(t, capped.FieldReasons, 60, "the evidence keeps every reason; the text names a few")

	// A Postgres miss's place names (bind.$N, literal.N) are positions, not
	// values: its why reaches the test's reason, with the place it names.
	bound := "bind.$1 was learned as clock, a read of the application's clock, and the call sends no value there: it changed"
	pg := sanitizedMiss(models.UnmatchedCall{Protocol: "Postgres", ActualSummary: "INSERT INTO audit (at) VALUES ($1)", Destination: "db:5432",
		Differs: []string{"bind.$1"}, FieldReasons: []models.FieldReason{{Field: "bind.$1", Why: bound}}})
	require.Equal(t, []models.FieldReason{{Field: "bind.$1", Why: bound}}, pg.FieldReasons)
	require.Equal(t, []string{"bind.$1"}, pg.Differs)
	pgReason := evidenceReason("t", &models.ScopeEvidence{Misses: []models.UnmatchedCall{pg}}, nil, time.Time{}, nil, scopeSet{}, "")
	require.Contains(t, pgReason, " (bind.$1 differs: "+bound+")")
}

// endOrderProxy notes when the test stops being served and when its outcome
// is read.
type endOrderProxy struct {
	*wireProxy
	events []string
}

func (p *endOrderProxy) ServeExactPool(key string, names []string) error {
	p.events = append(p.events, "pool")
	return p.wireProxy.ServeExactPool(key, names)
}

func (p *endOrderProxy) ExactTestOutcome() (string, []string, []string, bool) {
	p.events = append(p.events, "outcome")
	return p.wireProxy.ExactTestOutcome()
}

// A test's end stops serving it before it reads what the test did: a call
// that lands after the read cannot consume one of its mocks (round-2 review).
func TestAnEndStopsServingTheTestBeforeItReadsTheOutcome(t *testing.T) {
	a, wp := wireAgent(t, models.MODE_TEST)
	p := &endOrderProxy{wireProxy: wp}
	a.Proxy = p
	storeMocks(a, httpMock("mock-1", "GET", "http://h/a"))
	ctx := context.Background()
	a.scopeTable = map[string][]string{"o::TestA": {"mock-1"}}
	require.NoError(t, a.SetScopePool(ctx, map[string][]string{}))
	claimSelf(t, a)
	_, serr := a.ProvenBegin(ctx, begin("TestA"))
	require.Nil(t, serr)
	wp.served["mock-1"] = 1
	p.events = nil
	e, serr := a.ProvenEnd(ctx, models.ScopeReq{Name: "TestA", CanSkip: true, Outcome: models.ScopeOutcomePassed})
	require.Nil(t, serr)
	require.Empty(t, e.Action, e.Reason)
	require.GreaterOrEqual(t, len(p.events), 2)
	require.Equal(t, []string{"pool", "outcome"}, p.events[:2], "the outcome was read while the test was still served")
}

// A connection whose client sent nothing (models.MatchPhaseNoRequest) made no
// call: it fails no test, and the run still reads it, for its next step.
func TestAConnectionThatSentNothingFailsNoTest(t *testing.T) {
	a, p := wireAgent(t, models.MODE_TEST)
	ctx := context.Background()
	_, serr := a.ClaimInstance(ctx, models.InstanceReq{Key: "orders"}, os.Getpid())
	require.Nil(t, serr)
	_, serr = a.ProvenBegin(ctx, begin("TestPlaceOrder"))
	require.Nil(t, serr)
	p.misses = []models.UnmatchedCall{{Protocol: "MySQL", Destination: "10.9.9.9:13306", MatchPhase: models.MatchPhaseNoRequest}}
	e, serr := a.ProvenEnd(ctx, models.ScopeReq{Name: "TestPlaceOrder", Outcome: "passed"})
	require.Nil(t, serr)
	require.Empty(t, e.Action, e.Reason)
	all, err := a.GetMockErrors(ctx)
	require.NoError(t, err)
	require.Len(t, all, 1, "the run still reads it, for its next step")
}

// clockHook is the no-op hooks with an app clock that runs offset past the
// real one (AppClockReader).
type clockHook struct {
	AgentHook
	offset time.Duration
}

func (h *clockHook) AppClock(real time.Time) (time.Time, bool) { return real.Add(h.offset), true }

// otherHooks are hooks of another build that report no app clock: they may
// move it, so keploy cannot tell which clock the app reads.
type otherHooks struct{ AgentHook }

// Once the mocks are stored, the proxy reads the app's clock as the hooks
// move it. Under the proven switch this build's own hooks, which move no
// clock, hand it the real clock; hooks of another build that report none
// hand it nothing (keploy cannot tell), and nor does any hook with the switch
// off, as before it.
func TestStoredMocksHandTheProxyTheHooksAppClock(t *testing.T) {
	prev := ActiveHooks
	t.Cleanup(func() { ActiveHooks = prev })
	at := time.Date(2026, 10, 20, 15, 50, 35, 0, time.UTC)

	ActiveHooks = &AgentHook{}
	a, p := wireAgent(t, models.MODE_TEST)
	t.Setenv(provenswitch.Env, "")
	a.finalizeClientMocks(context.Background(), &ClientMockStorage{})
	require.Nil(t, p.appClock, "the switch off: no app clock, as before")

	t.Setenv(provenswitch.Env, "1")
	ActiveHooks = &otherHooks{}
	a, p = wireAgent(t, models.MODE_TEST)
	a.finalizeClientMocks(context.Background(), &ClientMockStorage{})
	require.Nil(t, p.appClock, "another build's hooks that report no app clock: keploy cannot tell it")

	ActiveHooks = &AgentHook{}
	a.finalizeClientMocks(context.Background(), &ClientMockStorage{})
	require.NotNil(t, p.appClock, "this build's own hooks move no clock: the app reads the real one")
	got, ok := p.appClock(at)
	require.True(t, ok)
	require.Equal(t, at, got)

	ActiveHooks = &clockHook{offset: 21 * time.Second}
	a.finalizeClientMocks(context.Background(), &ClientMockStorage{})
	require.NotNil(t, p.appClock)
	got, ok = p.appClock(at)
	require.True(t, ok)
	require.Equal(t, at.Add(21*time.Second), got)
}

// runClockHook is clockHook that also tells where the app's clock's run to
// an instant began (AppClockRunReader).
type runClockHook struct {
	clockHook
	began time.Time
}

func (h *runClockHook) AppClockRunBegan(time.Time) (time.Time, bool) { return h.began, true }

// runProxy is a wireProxy that takes the run's begin
// (coreAgent.AppClockRunSetter).
type runProxy struct {
	*wireProxy
	set bool
	run func(time.Time) (time.Time, bool)
}

func (p *runProxy) SetAppClockRun(f func(time.Time) (time.Time, bool)) { p.set, p.run = true, f }

// Once the mocks are stored, the proxy is handed where the app's clock's
// run began, from hooks that report the app's clock and tell it, and under
// the proven switch from this build's own hooks, whose real clock's run
// began nowhere keploy reads; hooks that do not tell it, or report no app
// clock, hand it none, replacing any handed before.
func TestStoredMocksHandTheProxyWhereTheAppsClocksRunBegan(t *testing.T) {
	prev := ActiveHooks
	t.Cleanup(func() { ActiveHooks = prev })
	t.Setenv(provenswitch.Env, "1")
	at := time.Date(2026, 10, 28, 9, 0, 0, 0, time.UTC)

	ActiveHooks = &runClockHook{clockHook: clockHook{offset: time.Second}, began: at}
	a, wp := wireAgent(t, models.MODE_TEST)
	p := &runProxy{wireProxy: wp}
	a.Proxy = p
	a.finalizeClientMocks(context.Background(), &ClientMockStorage{})
	require.NotNil(t, wp.appClock, "the hooks' clock")
	require.NotNil(t, p.run, "the hooks' run of the clock")
	got, ok := p.run(at.Add(time.Minute))
	require.True(t, ok)
	require.Equal(t, at, got)

	ActiveHooks = &clockHook{offset: time.Second}
	a.finalizeClientMocks(context.Background(), &ClientMockStorage{})
	require.NotNil(t, wp.appClock)
	require.True(t, p.set)
	require.Nil(t, p.run, "hooks that tell no run: none, replacing the earlier")

	p.run = (&runClockHook{began: at}).AppClockRunBegan
	ActiveHooks = &otherHooks{}
	a.finalizeClientMocks(context.Background(), &ClientMockStorage{})
	require.Nil(t, p.run, "hooks that report no app clock: no run")

	// This build's own hooks move no clock: the real clock's run began
	// nowhere keploy reads, so a span starts at its own bound (a set's
	// first server test's call at the set's begin). The switch off hands
	// none, as it hands no clock.
	ActiveHooks = &AgentHook{}
	a.finalizeClientMocks(context.Background(), &ClientMockStorage{})
	require.NotNil(t, wp.appClock, "the real clock")
	require.NotNil(t, p.run, "the real clock's run")
	got, ok = p.run(at)
	require.True(t, ok)
	require.True(t, got.IsZero(), "the real clock's run began at %v; want the zero instant", got)

	t.Setenv(provenswitch.Env, "")
	a.finalizeClientMocks(context.Background(), &ClientMockStorage{})
	require.Nil(t, p.run, "the switch off: no run")
}

// shownClockHook is runClockHook that also tells what the app's clock
// showed between two real instants (AppClockShownReader).
type shownClockHook struct {
	runClockHook
}

func (h *shownClockHook) AppClockShown(from, to time.Time) ([]learn.Span, bool) {
	return []learn.Span{{From: from.Add(h.offset), To: to.Add(h.offset)}}, true
}

// shownOnlyHooks tell what the app's clock showed but report no app clock
// (no AppClockReader).
type shownOnlyHooks struct{ otherHooks }

func (h *shownOnlyHooks) AppClockShown(from, to time.Time) ([]learn.Span, bool) {
	return []learn.Span{{From: from, To: to}}, true
}

// shownProxy is a wireProxy that takes what the app's clock showed
// (coreAgent.AppClockShownSetter).
type shownProxy struct {
	*wireProxy
	set   bool
	shown func(from, to time.Time) ([]learn.Span, bool)
}

func (p *shownProxy) SetAppClockShown(f func(from, to time.Time) ([]learn.Span, bool)) {
	p.set, p.shown = true, f
}

type testClockHook struct {
	shownClockHook
}

func (h *testClockHook) TestClockShown(from, to time.Time) ([]learn.Span, bool) {
	return []learn.Span{{From: from.Add(h.offset), To: to.Add(h.offset)}}, true
}

type testClockProxy struct {
	*shownProxy
	testSet   bool
	testShown func(from, to time.Time) ([]learn.Span, bool)
}

func (p *testClockProxy) SetTestClockShown(f func(from, to time.Time) ([]learn.Span, bool)) {
	p.testSet, p.testShown = true, f
}

func TestStoredMocksHandTheProxyWhatTheTestsPatchedClockShowed(t *testing.T) {
	prev := ActiveHooks
	t.Cleanup(func() { ActiveHooks = prev })
	t.Setenv(provenswitch.Env, "1")
	at := time.Date(2026, 11, 28, 16, 23, 41, 0, time.UTC)

	ActiveHooks = &testClockHook{shownClockHook{runClockHook{clockHook: clockHook{offset: time.Second}, began: at}}}
	a, wp := wireAgent(t, models.MODE_TEST)
	p := &testClockProxy{shownProxy: &shownProxy{wireProxy: wp}}
	a.Proxy = p
	a.finalizeClientMocks(context.Background(), &ClientMockStorage{})
	require.True(t, p.testSet)
	require.NotNil(t, p.testShown, "hooks implementing TestClockShownReader must wire SetTestClockShown")
	got, ok := p.testShown(at, at.Add(time.Minute))
	require.True(t, ok)
	require.Equal(t, []learn.Span{{From: at.Add(time.Second), To: at.Add(time.Minute + time.Second)}}, got)

	ActiveHooks = &AgentHook{}
	a.finalizeClientMocks(context.Background(), &ClientMockStorage{})
	require.Nil(t, p.testShown, "default AgentHook without patched test clock must clear SetTestClockShown")
}

// Once the mocks are stored, the proxy is handed what the app's clock
// showed, from hooks that report the app's clock and tell it; hooks that do
// not tell it, or report no app clock, hand it none, replacing any handed
// before, and so do this build's own hooks, whose real clock never moved.
func TestStoredMocksHandTheProxyWhatTheAppsClockShowed(t *testing.T) {
	prev := ActiveHooks
	t.Cleanup(func() { ActiveHooks = prev })
	t.Setenv(provenswitch.Env, "1")
	at := time.Date(2026, 11, 16, 9, 0, 0, 0, time.UTC)

	ActiveHooks = &shownClockHook{runClockHook{clockHook: clockHook{offset: time.Second}, began: at}}
	a, wp := wireAgent(t, models.MODE_TEST)
	p := &shownProxy{wireProxy: wp}
	a.Proxy = p
	a.finalizeClientMocks(context.Background(), &ClientMockStorage{})
	require.NotNil(t, p.shown, "the hooks' shown clock")
	got, ok := p.shown(at, at.Add(time.Minute))
	require.True(t, ok)
	require.Equal(t, []learn.Span{{From: at.Add(time.Second), To: at.Add(time.Minute + time.Second)}}, got)

	ActiveHooks = &runClockHook{clockHook: clockHook{offset: time.Second}, began: at}
	a.finalizeClientMocks(context.Background(), &ClientMockStorage{})
	require.True(t, p.set)
	require.Nil(t, p.shown, "hooks that tell no shown clock: none, replacing the earlier")

	p.shown = (&shownClockHook{}).AppClockShown
	ActiveHooks = &otherHooks{}
	a.finalizeClientMocks(context.Background(), &ClientMockStorage{})
	require.Nil(t, p.shown, "hooks that report no app clock: none")

	p.shown = (&shownClockHook{}).AppClockShown
	ActiveHooks = &shownOnlyHooks{}
	a.finalizeClientMocks(context.Background(), &ClientMockStorage{})
	require.Nil(t, p.shown, "hooks that tell what the clock showed but report no app clock: none")

	p.shown = (&shownClockHook{}).AppClockShown
	ActiveHooks = &AgentHook{}
	a.finalizeClientMocks(context.Background(), &ClientMockStorage{})
	require.Nil(t, p.shown, "the real clock never moved: none")
}

// recBeginProxy is a wireProxy that takes a test's recorded begin
// (coreAgent.RecordedBeginTaker), and says in which order it was given it and
// opened the test's capture window.
type recBeginProxy struct {
	*wireProxy
	order []string
	taken []time.Time
}

func (p *recBeginProxy) TakeRecordedBegin(at time.Time) {
	p.order, p.taken = append(p.order, "recorded begin"), append(p.taken, at)
}

func (p *recBeginProxy) ContinueTestErrorCapture() {
	p.order = append(p.order, "open")
	p.wireProxy.ContinueTestErrorCapture()
}

// A replayed test's begin gives the proxy's learn step the instant the test
// began at in its recording, before the test's capture window opens (the
// tracker begins the test with it): a test the recording lists no begin of
// gives none.
func TestABeginGivesTheLearnStepItsRecordedBegin(t *testing.T) {
	a, wp := wireAgent(t, models.MODE_TEST)
	p := &recBeginProxy{wireProxy: wp}
	a.Proxy = p
	ctx := context.Background()
	claimSelf(t, a)
	at := time.Date(2026, 10, 22, 11, 14, 15, 0, time.UTC)
	require.NoError(t, a.SetTestBegins(ctx, map[string]time.Time{"o::TestA": at}, nil))
	_, serr := a.ProvenBegin(ctx, begin("TestA"))
	require.Nil(t, serr)
	_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: "TestA", Outcome: models.ScopeOutcomePassed})
	require.Nil(t, serr)
	_, serr = a.ProvenBegin(ctx, begin("TestB"))
	require.Nil(t, serr)
	require.Equal(t, []string{"recorded begin", "open", "recorded begin", "open"}, p.order)
	require.Equal(t, []time.Time{at, {}}, p.taken)
}

// A begin opens the test's capture window, where the proxy's learn tracker
// begins the test, before it installs the test's view: a tracker that began
// after it would file what the view served first as the previous test's. A
// begin whose view the proxy refuses takes the window back, so what it held
// is carried into the next test's, and is served nothing.
func TestABeginOpensItsCaptureWindowBeforeItsView(t *testing.T) {
	a, p := wireAgent(t, models.MODE_TEST)
	storeMocks(a, httpMock("mock-1", "GET", "http://h/a"), httpMock("mock-2", "GET", "http://h/b"), httpMock("mock-4", "GET", "http://h/pool"))
	a.scopeTable = map[string][]string{"o::TestA": {"mock-1"}, "o::TestB": {"mock-2"}}
	ctx := context.Background()
	require.NoError(t, a.SetScopePool(ctx, map[string][]string{"o": {"mock-4"}}))
	claimSelf(t, a)
	p.mu.Lock()
	p.setErr = errors.New("the proxy refused the test's view")
	p.order = nil
	p.mu.Unlock()
	_, serr := a.ProvenBegin(ctx, begin("TestA"))
	require.NotNil(t, serr, "a begin whose view the proxy refused")
	p.mu.Lock()
	require.Equal(t, []string{"continue", "withdraw"}, p.order, "the refused begin's window is taken back, and nothing is served")
	p.setErr = nil
	p.order = nil
	p.mu.Unlock()
	_, serr = a.ProvenBegin(ctx, begin("TestB"))
	require.Nil(t, serr)
	p.mu.Lock()
	require.Equal(t, []string{"continue", "serve o::TestB"}, p.order, "the window opens before the view")
	p.mu.Unlock()
}

// movingClock is the no-op hooks with a run's clock that a test's begin
// moves to when the test began in its recording (TestClock), read as the
// app reads it (AppClockReader): at a real instant, the offset in force then.
type movingClock struct {
	AgentHook
	mu    sync.Mutex
	moved time.Time     // the real instant of the latest move
	off   time.Duration // the offset in force from then
}

func (h *movingClock) BeginTestClock(_ context.Context, _ string, at time.Time) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.moved = time.Now()
	h.off = at.Sub(h.moved)
	return nil
}

func (h *movingClock) EndTestClock(context.Context, string) error { return nil }

func (h *movingClock) AppClock(real time.Time) (time.Time, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.moved.IsZero() || real.Before(h.moved) {
		return real, true
	}
	return real.Add(h.off), true
}

// trackerProxy is a wireProxy whose capture window begins a learn tracker's
// test, as the proxy's does (openTestErrorCapture), with the test's
// recorded begin given first (coreAgent.RecordedBeginTaker).
type trackerProxy struct {
	*wireProxy
	tracker *learn.Tracker
}

func (p *trackerProxy) TakeRecordedBegin(at time.Time) { p.tracker.RecordedBegin(at) }

func (p *trackerProxy) ContinueTestErrorCapture() {
	p.tracker.Begin()
	p.wireProxy.ContinueTestErrorCapture()
}

// A client test's begin moves the app's clock to when the test began in its
// recording, and the learn tracker begins the test on the moved clock: the
// test's first call, which no earlier call bounds, reads its window on the
// app's clock from the tracker's begin, so a test that stamps its own time
// (pg-learn-e2e's TestStampAnEvent) is read as a read of the app's clock.
// A tracker begun before the move gives that call a span the clock did not
// run as one, so no window, and keploy mock record refuses the test (unless
// the hooks tell where the clock's run began, AppClockRunReader: then the
// window starts at the move).
func TestAClientTestsFirstCallHasAWindowOnTheClockItsBeginMoved(t *testing.T) {
	prev := ActiveHooks
	t.Cleanup(func() { ActiveHooks = prev })
	clock := &movingClock{}
	ActiveHooks = clock
	a, wp := wireAgent(t, models.MODE_TEST)
	tr := learn.NewTracker()
	tr.SetClientTests(true)
	tr.SetAppClock(clock.AppClock)
	a.Proxy = &trackerProxy{wireProxy: wp, tracker: tr}
	ctx := context.Background()
	claimSelf(t, a)
	recBegan := time.Date(2026, 10, 22, 11, 14, 15, 0, time.UTC)
	require.NoError(t, a.SetTestBegins(ctx, map[string]time.Time{"o::TestStampAnEvent": recBegan}, nil))
	_, serr := a.ProvenBegin(ctx, begin("TestStampAnEvent"))
	require.Nil(t, serr)
	wp.mu.Lock()
	require.Equal(t, []string{"continue", "serve o::TestStampAnEvent"}, wp.order, "the window opens before the view")
	wp.mu.Unlock()

	paired := &models.Mock{Spec: models.MockSpec{ReqTimestampMock: recBegan.Add(40 * time.Millisecond)}}
	w := tr.CallWindowFrom(time.Time{}, paired, time.Now())
	require.NotNil(t, w, "the test's first call has a window on the clock its begin moved")
	require.Equal(t, recBegan, w.Rec.From, "in the recording, from the test's recorded begin")
	require.False(t, w.F.From.Before(recBegan), "in this run, from the tracker's begin on the moved clock: %s", w.F.From)
}

// A begin whose clock cannot be moved fails before the test's capture window
// opens, so it takes back no window: the previous test's window, and the
// misses carried since it closed, stay as they were, for the next test.
func TestABeginWhoseClockCannotMoveOpensNoWindow(t *testing.T) {
	prev := ActiveHooks
	t.Cleanup(func() { ActiveHooks = prev })
	ActiveHooks = &clockHooks{err: errors.New("the clock file is read-only")}
	a, p := wireAgent(t, models.MODE_TEST)
	ctx := context.Background()
	claimSelf(t, a)
	require.NoError(t, a.SetTestBegins(ctx, map[string]time.Time{"o::TestA": time.Date(2026, 10, 22, 11, 14, 15, 0, time.UTC)}, nil))
	_, serr := a.ProvenBegin(ctx, begin("TestA"))
	require.NotNil(t, serr, "a begin whose clock cannot move")
	p.mu.Lock()
	defer p.mu.Unlock()
	require.Empty(t, p.order, "no window opened, none taken back, nothing served")
}

// A miss names its destination as the recording does (the mocks' destAddr):
// the app reached [::1]:27017 where the recording has 127.0.0.1:27017, the
// same loopback port, so the evidence says 127.0.0.1:27017 and adds the live
// address, labelled. A destination the recording names as reached, one that
// is not loopback, another address of 127.0.0.0/8 (another listener's), one
// named by its host's name (localhost: the name the app gave, which an HTTP
// recording keeps in its Host header), or a loopback port the recording
// names two ways, is kept as it was. Only the evidence a test is charged
// with renames it: the run's misses (GetMockErrors) report the address the
// app dialled.
func TestAMissNamesItsDestinationAsTheRecordingDoes(t *testing.T) {
	a, _ := wireAgent(t, models.MODE_TEST)
	mongo := &models.Mock{Name: "mock-1", Kind: models.Mongo, Spec: models.MockSpec{Metadata: map[string]string{"destAddr": "127.0.0.1:27017"}}}
	bao := &models.Mock{Name: "mock-2", Kind: models.HTTP, Spec: models.MockSpec{Metadata: map[string]string{"destAddr": "127.0.0.1:8200"}}}
	pg4 := &models.Mock{Name: "mock-3", Kind: models.Postgres, Spec: models.MockSpec{Metadata: map[string]string{"destAddr": "127.0.0.1:5432"}}}
	pg6 := &models.Mock{Name: "mock-4", Kind: models.Postgres, Spec: models.MockSpec{Metadata: map[string]string{"destAddr": "[::1]:5432"}}}
	storeMocks(a, mongo, bao, pg4, pg6)
	for _, c := range []struct{ live, dest, liveLabel string }{
		{"[::1]:27017", "127.0.0.1:27017", "[::1]:27017"},
		{"localhost:8200", "localhost:8200", ""},
		{"127.0.0.1:27017", "127.0.0.1:27017", ""},
		{"10.0.0.7:27017", "10.0.0.7:27017", ""},
		{"127.0.0.2:5432", "127.0.0.2:5432", ""},
		{"127.0.0.2:27017", "127.0.0.2:27017", ""},
		{"api.internal", "api.internal", ""},
	} {
		got := sanitizedMiss(a.asRecorded(models.UnmatchedCall{Protocol: "MongoDB", Destination: c.live}))
		require.Equal(t, c.dest, got.Destination, c.live)
		require.Equal(t, c.liveLabel, got.LiveDestination, c.live)
	}
	m := sanitizedMiss(a.asRecorded(models.UnmatchedCall{Protocol: "MongoDB", Destination: "[::1]:27017"}))
	require.Equal(t, "a MongoDB call to 127.0.0.1:27017 (live [::1]:27017)", missText(m))

	// The run's misses report the address the app dialled, unrenamed.
	p := a.Proxy.(*wireProxy)
	p.misses = []models.UnmatchedCall{{Protocol: "MongoDB", Destination: "[::1]:27017"}}
	all, err := a.GetMockErrors(context.Background())
	require.NoError(t, err)
	require.Len(t, all, 1)
	require.Equal(t, "[::1]:27017", all[0].Destination)
	require.Empty(t, all[0].LiveDestination)
}

// Only the proven paths read the recording's destinations, so storing a set
// notes them only under the switch, through either path and from both pools
// (a destination only an unfiltered mock names is noted too): with it off, a
// stored set notes none.
func TestStoringASetNotesItsDestinationsOnlyUnderTheSwitch(t *testing.T) {
	for _, on := range []string{"0", "1"} {
		for _, path := range []string{"StoreMocks", "StoreMocksStream"} {
			t.Run(path+"/KEPLOY_PROVEN="+on, func(t *testing.T) {
				t.Setenv(provenswitch.Env, on)
				m := &models.Mock{Name: "mock-1", Kind: models.HTTP, Spec: models.MockSpec{Metadata: map[string]string{"destAddr": "127.0.0.1:27017"}}}
				u := &models.Mock{Name: "mock-2", Kind: models.HTTP, Spec: models.MockSpec{Metadata: map[string]string{"destAddr": "127.0.0.1:5432"}}}
				a := newTestAgent()
				if path == "StoreMocks" {
					require.NoError(t, a.StoreMocks(context.Background(), []*models.Mock{m}, []*models.Mock{u}))
				} else {
					header, dec := readHeaderAndDecoder(t, encodeStreamBody(t, []*models.Mock{m}, []*models.Mock{u}))
					require.NoError(t, a.StoreMocksStream(context.Background(), header, dec))
				}
				v, _ := a.clientMocks.Load(uint64(0))
				s, _ := v.(*ClientMockStorage)
				require.NotNil(t, s)
				if on == "0" {
					require.Nil(t, s.dests, "with the switch off, storing a set noted destinations")
					return
				}
				require.Equal(t, recordedDests{"27017": {"127.0.0.1:27017"}, "5432": {"127.0.0.1:5432"}}, s.dests)
			})
		}
	}
}

// A test's extra-call line counts every call it made of the call: those its
// own recordings answered, those reads of tests the replay's gate skips
// answered (each miss names those that answered before it: the line names
// every one once, with its skipped test, grouped by test in the order they
// answered), and the extra calls nothing answered. A read the agent knows no
// test of is still counted and named. With no skipped read the line reads
// as before.
func TestAnExtraCallLineCountsTheSkippedReadsThatAnsweredIt(t *testing.T) {
	x := models.UnmatchedCall{Protocol: "HTTP", ActualSummary: "GET /x", Destination: "h:80", Kind: models.MissExtraCall, Recorded: 1}
	first, second := x, x
	first.SkippedReads = []string{"mock-1", "mock-9"}
	second.SkippedReads = []string{"mock-1", "mock-9", "mock-6"}
	skippedOf := map[string]string{"mock-1": "o::TestCRUD", "mock-6": "o::TestCRUD"}
	r := evidenceReason("o::TestA", &models.ScopeEvidence{Misses: []models.UnmatchedCall{first, second}}, nil, time.Time{}, skippedOf, scopeSet{}, "")
	require.Contains(t, r, "GET /x to h:80 was called 6 times: 1 recorded, 2 answered by o::TestCRUD's reads mock-1, mock-6 (that test is skipped), 1 answered by a skipped test's read mock-9, 2 extra.")

	r = evidenceReason("o::TestA", &models.ScopeEvidence{Misses: []models.UnmatchedCall{x, x}}, nil, time.Time{}, skippedOf, scopeSet{}, "")
	require.Contains(t, r, "GET /x to h:80 was called 3 times, recorded 1.", "no skipped read answered it: the line reads as before")
}

// A miss's line names the skipped test's read it is one call past only for
// a note that says the call repeats one (models.RepeatNote.SkippedRead), by
// the test the replay names for it, or as a skipped test's when it names
// none; a repeat of another test's own recording, and a miss with no note,
// say only what differs.
func TestAMissNamesASkippedTestsReadOnlyWhenItRepeatsOne(t *testing.T) {
	skippedOf := map[string]string{"mock-1": "o::TestCRUD"}
	differs := models.UnmatchedCall{Differs: []string{"body.cas"}}
	require.Equal(t, " (body.cas differs)", missWhyText(differs, skippedOf, ""))
	plain := models.UnmatchedCall{Repeat: &models.RepeatNote{Mock: "mock-1"}}
	require.Empty(t, missWhyText(plain, skippedOf, ""), "a repeat that is no skipped test's read is named one")
	skipped := models.UnmatchedCall{Repeat: &models.RepeatNote{Mock: "mock-1", SkippedRead: true}}
	require.Equal(t, ": it is one call past o::TestCRUD's read mock-1 (that test is skipped), which answers as many calls as that test recorded and already answered one at this replay", missWhyText(skipped, skippedOf, ""))
	require.Equal(t, ": it is one call past a skipped test's read mock-1, which answers as many calls as that test recorded and already answered one at this replay", missWhyText(skipped, nil, ""))
}

// A replayed test's window names the skipped tests' reads that answered its
// calls (models.ScopeWindow.SkippedReads), whatever its outcome: a test that
// passed on one passed on a recording keploy's CI replay of the published
// set never loads. A test no such read answered names none; reads the proxy
// names for a test opened since are no reads of the ending test's; and a
// note made once a test's window closed reaches no later run of it.
func TestAReplayedTestsWindowNamesTheSkippedReadsThatAnsweredIt(t *testing.T) {
	a, p := wireAgent(t, models.MODE_TEST)
	ctx := context.Background()
	claimSelf(t, a)
	runs := []struct {
		test, outcome, of string
		reads, want       []string
	}{
		{test: "TestA", outcome: "passed", reads: []string{"mock-9", "mock-4"}, want: []string{"mock-9", "mock-4"}},
		{test: "TestB", outcome: "passed"},
		{test: "TestC", outcome: "failed", reads: []string{"mock-9"}, want: []string{"mock-9"}},
		{test: "TestD", outcome: "passed", reads: []string{"mock-9"}, of: "o::TestE"},
		{test: "TestB", outcome: "passed", of: "o::TestE"},
	}
	for i, c := range runs {
		if i == len(runs)-1 {
			a.noteScopeSkippedReads("o::TestB", []string{"mock-stale"})
		}
		_, serr := a.ProvenBegin(ctx, begin(c.test))
		require.Nil(t, serr)
		p.mu.Lock()
		p.skippedReads, p.skippedOf = c.reads, c.of
		p.mu.Unlock()
		_, serr = a.ProvenEnd(ctx, models.ScopeReq{Name: c.test, Outcome: c.outcome})
		require.Nil(t, serr)
	}
	ws, err := a.FinalScopeWindows(ctx)
	require.NoError(t, err)
	var got []models.ScopeWindow
	for _, w := range ws {
		if w.Name != "" {
			got = append(got, w)
		}
	}
	require.Len(t, got, len(runs))
	for i, c := range runs {
		w := got[i]
		require.Equal(t, "o::"+c.test, w.Name)
		require.Equal(t, c.want, w.SkippedReads, "run %d, %s's window", i, c.test)
		if c.outcome == "passed" {
			require.Equal(t, models.ScopeOutcomePassed, w.Outcome, "a skipped read that answered %s does not fail it here: judging reads it", c.test)
		}
	}
}

// An authored mock (keploy mock derive or generate) the test never called
// is no recording a re-record replaces: a record keeps a test's authored
// mocks. Its reason says it is authored, with its author's reason, and
// gives the exact command that takes it out. No re-record or quarantine is
// offered, for an authored mock or a recorded one: what to do is the end of
// the replay's output.
func TestANeverMadeAuthoredMockIsGivenItsRemoveCommand(t *testing.T) {
	derived := &models.Mock{Kind: models.HTTP, Spec: models.MockSpec{
		HTTPReq:  &models.HTTPReq{Method: "POST", URL: "http://pay.internal/charge"},
		Authored: &models.Authored{How: models.AuthoredDerived, Reason: "card\ndeclined", Source: "checkout::TestCheckout/mock-1"}}}
	generated := &models.Mock{Kind: models.HTTPFault, Spec: models.MockSpec{
		HTTPReq:  &models.HTTPReq{Method: "POST", URL: "http://pay.internal/charge"},
		Authored: &models.Authored{How: models.AuthoredGenerated, Reason: "payments hangs"}}}
	recorded := &models.Mock{Kind: models.HTTP, Spec: models.MockSpec{HTTPReq: &models.HTTPReq{Method: "GET", URL: "http://pay.internal/rates"}}}
	mocks := map[string]*models.Mock{"mock-12": derived, "mock-13": generated, "mock-2": recorded}

	only := evidenceReason("checkout::TestCheckoutDeclined", &models.ScopeEvidence{Unconsumed: []string{"mock-13", "mock-12"}}, mocks, time.Time{}, nil, scopeSet{}, "")
	require.Contains(t, only, `authored call POST pay.internal/charge (mock-12) was never made ("card declined")`)
	require.Contains(t, only, `authored call POST pay.internal/charge (mock-13) was never made ("payments hangs")`, "a fault mock is named by its request too")
	require.NotContains(t, only, "recorded call")
	require.Contains(t, only, "A re-record keeps an authored mock. If the test no longer makes its call, remove it:\n"+
		"keploy mock derive --remove checkout::TestCheckoutDeclined/mock-12\n"+
		"keploy mock derive --remove checkout::TestCheckoutDeclined/mock-13\n"+
		"If the call changed, derive or generate it again into this test.")
	require.NotContains(t, only, "re-record it", "a re-record keeps the authored mocks, so it cannot clear this test")
	require.NotContains(t, only, "quarantine")

	mixed := evidenceReason("checkout::TestCheckoutDeclined", &models.ScopeEvidence{Unconsumed: []string{"mock-12", "mock-2"}}, mocks, time.Time{}, nil, scopeSet{}, "")
	require.Contains(t, mixed, "recorded call GET pay.internal/rates (mock-2) was never made")
	require.NotContains(t, mixed, "re-record it", "a failed test's reason states what keploy saw")
	require.Contains(t, mixed, "\nkeploy mock derive --remove checkout::TestCheckoutDeclined/mock-12\nIf the call changed")
	require.NotContains(t, mixed, "derive --remove checkout::TestCheckoutDeclined/mock-2", "a recorded mock is not authored")

	missed := evidenceReason("checkout::TestCheckoutDeclined", &models.ScopeEvidence{Unconsumed: []string{"mock-12"},
		Misses: []models.UnmatchedCall{{Protocol: "HTTP", ActualSummary: "POST /charge", Destination: "pay.internal"}}}, mocks, time.Time{}, nil, scopeSet{}, "")
	require.NotContains(t, missed, "re-record it", "a failed test's reason states what keploy saw")
	require.Contains(t, missed, "keploy mock derive --remove checkout::TestCheckoutDeclined/mock-12")

	plain := evidenceReason("t", &models.ScopeEvidence{Unconsumed: []string{"mock-2"}}, mocks, time.Time{}, nil, scopeSet{}, "")
	require.NotContains(t, plain, "authored")
	require.NotContains(t, plain, "derive")

	// A mock with no reason gets no empty quotes.
	unexplained := &models.Mock{Kind: models.HTTP, Spec: models.MockSpec{
		HTTPReq:  &models.HTTPReq{Method: "POST", URL: "http://pay.internal/charge"},
		Authored: &models.Authored{How: models.AuthoredGenerated}}}
	bare := evidenceReason("t", &models.ScopeEvidence{Unconsumed: []string{"mock-14"}}, map[string]*models.Mock{"mock-14": unexplained}, time.Time{}, nil, scopeSet{}, "")
	require.Contains(t, bare, "authored call POST pay.internal/charge (mock-14) was never made.")
	require.NotContains(t, bare, `("")`)

	// A replay that left an authored mock's payload on disk holds no
	// authored block in memory: the mock is still named as authored and
	// given its remove command, and the line names no reason, as none was
	// read.
	lazy := &models.Mock{Name: "mock-15", Kind: models.HTTP, Spec: models.MockSpec{
		HTTPReq:  &models.HTTPReq{Method: "POST", URL: "http://pay.internal/charge"},
		Authored: &models.Authored{How: models.AuthoredDerived, Reason: "card declined"}}}
	lazy.LeavePayloadOnDisk(noPayloadSource{}, models.PayloadAt{Name: "mock-15"})
	require.Nil(t, lazy.Spec.Authored, "the row needs a mock whose authored block is on disk")
	onDisk := evidenceReason("t", &models.ScopeEvidence{Unconsumed: []string{"mock-15"}}, map[string]*models.Mock{"mock-15": lazy}, time.Time{}, nil, scopeSet{}, "")
	require.Contains(t, onDisk, "authored call ")
	require.Contains(t, onDisk, "keploy mock derive --remove t/mock-15")
	require.NotContains(t, onDisk, "re-record it")
	require.NotContains(t, onDisk, `was never made (`, "a block left on disk is not read, so no reason is named")
}

// The commands a failed test's reason names act on the set the replay
// serves: each remove line of an authored mock the test never called ends
// in the flags the replay's gate named the set with, each quoted for a
// shell. None, and they carry no flags.
func TestAFailedTestsCommandsCarryTheSetsFlags(t *testing.T) {
	authored := &models.Mock{Kind: models.HTTP, Spec: models.MockSpec{
		HTTPReq:  &models.HTTPReq{Method: "POST", URL: "http://pay.internal/charge"},
		Authored: &models.Authored{How: models.AuthoredDerived, Reason: "card declined", Source: "checkout::TestCheckout/mock-1"}}}
	recorded := &models.Mock{Kind: models.HTTP, Spec: models.MockSpec{HTTPReq: &models.HTTPReq{Method: "GET", URL: "http://pay.internal/rates"}}}
	mocks := map[string]*models.Mock{"mock-12": authored, "mock-2": recorded}
	flags := []string{"--local", "--name", "checkout", "--path", "/srv/my app"}
	const named = ` --local --name checkout --path '/srv/my app'`

	only := evidenceReason("checkout::TestDeclined", &models.ScopeEvidence{Unconsumed: []string{"mock-12"}}, mocks, time.Time{}, nil, scopeSet{flags: flags}, "")
	require.Contains(t, only, "remove it:\nkeploy mock derive --remove checkout::TestDeclined/mock-12"+named+"\nIf the call changed")

	mixed := evidenceReason("checkout::TestDeclined", &models.ScopeEvidence{Unconsumed: []string{"mock-12", "mock-2"}}, mocks, time.Time{}, nil, scopeSet{flags: flags}, "")
	require.Contains(t, mixed, "\nkeploy mock derive --remove checkout::TestDeclined/mock-12"+named+"\nIf the call changed")

	none := evidenceReason("checkout::TestDeclined", &models.ScopeEvidence{Unconsumed: []string{"mock-12"}}, mocks, time.Time{}, nil, scopeSet{}, "")
	require.Contains(t, none, "\nkeploy mock derive --remove checkout::TestDeclined/mock-12\nIf the call changed")

	// An ID a shell would split is quoted in the command.
	split := evidenceReason("tests/a.py::test_x[1-2] y", &models.ScopeEvidence{Unconsumed: []string{"mock-12"}}, mocks, time.Time{}, nil, scopeSet{}, "")
	require.Contains(t, split, "keploy mock derive --remove 'tests/a.py::test_x[1-2] y/mock-12'")
	require.Equal(t, "orders::TestA", shellQuote("orders::TestA"))

	// A set of Keploy Cloud's recordings: keploy mock derive refuses it, so
	// no remove (or derive-again) command is named, and the reason says why.
	cloud := scopeSet{flags: []string{"--name", "checkout", "--branch", "feat x"}, cloud: true}
	for _, unmade := range [][]string{{"mock-12"}, {"mock-12", "mock-2"}} {
		r := evidenceReason("checkout::TestDeclined", &models.ScopeEvidence{Unconsumed: unmade}, mocks, time.Time{}, nil, cloud, "")
		require.NotContains(t, r, "derive --remove", unmade)
		require.NotContains(t, r, "derive or generate it again", unmade)
		require.Contains(t, r, "authored call POST pay.internal/charge (mock-12) was never made", unmade)
		require.Contains(t, r, "A re-record keeps an authored mock, and keploy mock derive takes one out only of a set on disk, not of Keploy Cloud's recordings.", unmade)
		require.NotContains(t, r, "quarantine", unmade)
	}
}

// Each command a failed test's reason names is read by a shell, pasted as
// printed, as exactly its words: the set's last flag value is the set's
// name, with no period, semicolon or other punctuation of the sentence
// around it. Before, the remove commands were joined by "; " and ended the
// sentence's period ("--name t2-go." named set "t2-go."). A reason states
// what keploy saw, so the only command it names is an authored mock's remove.
func TestAFailedTestsCommandsParseAsPrinted(t *testing.T) {
	authored := &models.Mock{Kind: models.HTTP, Spec: models.MockSpec{
		HTTPReq:  &models.HTTPReq{Method: "POST", URL: "http://pay.internal/charge"},
		Authored: &models.Authored{How: models.AuthoredDerived, Reason: "card declined"}}}
	recorded := &models.Mock{Kind: models.HTTP, Spec: models.MockSpec{HTTPReq: &models.HTTPReq{Method: "GET", URL: "http://pay.internal/rates"}}}
	mocks := map[string]*models.Mock{"mock-12": authored, "mock-13": authored, "mock-2": recorded}
	const id = "checkout::TestDeclined"
	flags := []string{"--local", "--path", "/srv/my app", "--branch", "it's", "--name", "t2-go"}
	cmd := func(words ...string) []string { return append(words, flags...) }
	remove := func(n string) []string { return cmd("keploy", "mock", "derive", "--remove", id+"/"+n) }

	for _, c := range []struct {
		name string
		ev   *models.ScopeEvidence
		set  scopeSet
		want [][]string
	}{
		{"authored mocks only", &models.ScopeEvidence{Unconsumed: []string{"mock-12", "mock-13"}}, scopeSet{flags: flags},
			[][]string{remove("mock-12"), remove("mock-13")}},
		{"authored and recorded", &models.ScopeEvidence{Unconsumed: []string{"mock-12", "mock-2"}}, scopeSet{flags: flags},
			[][]string{remove("mock-12")}},
		{"a call with no answer", &models.ScopeEvidence{Misses: []models.UnmatchedCall{{Protocol: "HTTP", ActualSummary: "POST /charge", Destination: "pay.internal"}}}, scopeSet{flags: flags},
			nil},
		{"Keploy Cloud's set", &models.ScopeEvidence{Unconsumed: []string{"mock-12"}}, scopeSet{flags: flags, cloud: true},
			nil},
		{"no set named", &models.ScopeEvidence{Unconsumed: []string{"mock-12", "mock-2"}}, scopeSet{},
			[][]string{{"keploy", "mock", "derive", "--remove", id + "/mock-12"}}},
	} {
		r := evidenceReason(id, c.ev, mocks, time.Time{}, nil, c.set, "")
		require.Equal(t, c.want, commandsIn(t, r), "%s:\n%s", c.name, r)

		// What keploy could not judge, said after the reason, goes on a
		// line of its own: the reason's last command keeps its words.
		ev := &models.ScopeEvidence{Reason: r}
		ev.ChargeNotJudged(models.CaptureLosses{{Kind: models.CaptureLossUnattributed, Count: 1, What: "the latest: mock m3, from process 9"}})
		require.Contains(t, ev.Reason, "\nAlso not judged: ", c.name)
		require.Equal(t, c.want, commandsIn(t, ev.Reason), "%s, a loss not judged added:\n%s", c.name, ev.Reason)
	}
}

// A test keploy saw miss a call, beside a call over a Unix socket that
// keploy cannot capture, stays failed, and its reason says the call it could
// not judge on a line of its own, and names no command: it states what keploy saw.
func TestAFailedTestsCommandsKeepTheirWordsBesideALossNotJudged(t *testing.T) {
	a, p := wireAgent(t, models.MODE_TEST)
	a.Hooks = unixHooks{losses: models.CaptureLosses{{Kind: models.CaptureLossUnixSocket, Count: 1, What: "/var/run/postgresql/.s.PGSQL.5432"}}}
	require.NoError(t, a.SetScopeSkips(context.Background(), nil, nil, []string{"--local", "--name", "t2-go"}, false, ""))
	claimSelf(t, a)
	ctx := context.Background()
	_, serr := a.ProvenBegin(ctx, begin("TestA"))
	require.Nil(t, serr)
	p.misses = []models.UnmatchedCall{{Protocol: "HTTP", ActualSummary: "POST /charge", Destination: "pay.internal"}}
	e, serr := a.ProvenEnd(ctx, models.ScopeReq{Name: "TestA", Outcome: "passed"})
	require.Nil(t, serr)
	require.Equal(t, models.ScopeActionFail, e.Action)
	r := windowOf(t, a, "o::TestA").Evidence.Reason
	require.Contains(t, r, "\nAlso not judged: ", r)
	require.Empty(t, commandsIn(t, r), r)
}

// commandsIn is each keploy mock command in text, as a shell splits it,
// where a command starts: at the start of a line, or after a word that ends
// in ":" and a blank ("quarantine it: keploy mock ..."), as a build that
// rewrites the commands finds them (RunnableText). A command runs to the end
// of its line, which is how a developer copies it. "keploy mock" in prose
// ("and keploy mock derive takes ...") is no command.
func commandsIn(t *testing.T, text string) [][]string {
	t.Helper()
	const name = "keploy mock "
	var out [][]string
	for _, line := range strings.Split(text, "\n") {
		i := -1
		if strings.HasPrefix(line, name) {
			i = 0
		} else if j := strings.Index(line, ": "+name); j >= 0 {
			i = j + 2
		}
		if i < 0 {
			continue
		}
		words, err := shlex.Split(line[i:])
		require.NoError(t, err, line)
		out = append(out, words)
	}
	return out
}

// The flags the replay's gate names its set with (SetScopeSkips) are the
// agent's own copy, and the report it names goes into the reason of each
// test the replay fails: one failed for a call with no answer, and one whose
// reason is written again with what keploy could not capture. A new session
// forgets both.
func TestTheReplaysSetFlagsReachEachFailedTestsReason(t *testing.T) {
	a, p := wireAgent(t, models.MODE_TEST)
	ctx := context.Background()
	flags := []string{"--local", "--name", "checkout"}
	const report = ".keploy-run/runs/r1/replay.yaml"
	require.NoError(t, a.SetScopeSkips(ctx, nil, nil, flags, false, report))
	flags[2] = "other"
	require.Equal(t, scopeSet{flags: []string{"--local", "--name", "checkout"}}, a.scopeSetFlags(), "the agent keeps its own copy of the flags")
	claimSelf(t, a)
	fail := func(name string) string {
		t.Helper()
		_, serr := a.ProvenBegin(ctx, begin(name))
		require.Nil(t, serr)
		p.misses = []models.UnmatchedCall{{Protocol: "HTTP", ActualSummary: "POST /charge", Destination: "pay.internal"}}
		e, serr := a.ProvenEnd(ctx, models.ScopeReq{Name: name, Outcome: "passed"})
		require.Nil(t, serr)
		require.Equal(t, models.ScopeActionFail, e.Action)
		return e.Reason
	}
	require.True(t, strings.HasSuffix(fail("TestA"), " Details: "+report), "the reason ends by naming the report")

	a.Hooks = countingHooks{refusals: models.PIDMapRefusals{Excluded: 1}}
	lost := fail("TestB")
	require.Contains(t, lost, "excluded_pids", "the reason is written again with the loss")
	require.Contains(t, lost, "Details: "+report)

	require.NoError(t, a.resetSession(ctx))
	require.Equal(t, scopeSet{}, a.scopeSetFlags(), "the flags belong to the session whose gate named them")
	claimSelf(t, a)
	require.NotContains(t, fail("TestC"), "Details:", "the report belongs to the session whose gate named it")
	require.Equal(t, scopeSet{}, a.scopeSetFlags(), "a new session forgets the set")

	// A gate that names a set of Keploy Cloud's recordings: the agent keeps that it is Keploy Cloud's.
	require.NoError(t, a.SetScopeSkips(ctx, nil, nil, []string{"--name", "checkout", "--app", "pay"}, true, ""))
	require.Equal(t, scopeSet{flags: []string{"--name", "checkout", "--app", "pay"}, cloud: true}, a.scopeSetFlags())
}

// noPayloadSource is a PayloadSource that reads nothing back.
type noPayloadSource struct{}

func (noPayloadSource) LoadPayload(context.Context, models.PayloadAt) (*models.Mock, error) {
	return nil, errors.New("no payload")
}
func (noPayloadSource) SetPayloadMutator(models.PayloadMutator) {}
func (noPayloadSource) PayloadMutator() models.PayloadMutator   { return nil }
