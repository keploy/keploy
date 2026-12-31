package agent

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/netip"
	"os"
	pathpkg "path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	coreAgent "go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/containerkey"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/realdeps"
	"go.keploy.io/server/v3/pkg/agent/starts"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// The proven model's single-worker integration wire (design v14 §6.1 and §5,
// cut to one test process per run for the first release). It is served only
// under the proven switch; the routes call it in place of the old scope
// handlers then.
//
// One run has at most one test process at a time and at most one open test.
// The run's test command runs inside keploy (keploy mock record|replay -c),
// so its processes are the ones keploy intercepts. Each test process's keploy
// integration claims the run before its first test (ClaimInstance): the
// agent reads the caller's process from the connection, refuses a caller
// outside the run's own processes, and keeps the claim's key, the path every
// test ID of that process carries. The integration then opens and closes each
// test (ProvenBegin, ProvenEnd); a test no process claimed the run for is
// refused. In a replay, a test the gate lists is answered
// skip with its reason, and a test that missed a call or left a recorded call
// of its mapping unmade is answered fail with keploy's text. Each test's
// window carries its outcome and that evidence, for the CLI's verdict.
//
// Nothing here waits on a clock. A test whose process went away without
// ending it is failed when the next claim comes, or when the run's windows
// are read at its end.

// provenWire is the wire's state, guarded by Agent.provenMu. Every wire
// operation (a claim, a begin, an end, the final reap) also holds Agent.wire
// from start to finish, so they never interleave: one test at a time is the
// design, and an operation half done is never seen. Lock order: wire, then
// provenMu, then scopeMu; provenMu is never held while taking scopeMu or
// calling into the proxy.
type provenWire struct {
	// key is the current claim's key, and dir its test process's working
	// directory.
	key string
	dir string
	// open is, by test worker's instance (0: the run's, in a run of one
	// test process), the attempt of the test that instance has open; an
	// instance with none open has no entry. Each worker runs one test at a
	// time; different workers' tests may be open at once, in a run that
	// takes its workers (workerHooks).
	open map[uint32]scopeTest
	// openFrom is, by test ID, the capture-loss counts read as a test began
	// while another worker's test was open: the test's own kinds
	// (models.PerTest) count from there (chargeCaptureLosses). A test begun
	// with none other open counts them from testLosses, which then holds
	// the counts of the last moment no test was open.
	openFrom map[string]models.CaptureLosses
	// skip is the gate: test ID -> the reason its harness skips it with.
	// needs holds a test to the tests that must begin before it
	// (models.ScopeGateReq.Needs), and began is every test opened since the
	// session began.
	skip  map[string]string
	needs map[string][]models.ScopeNeed
	began map[string]bool
	// set names the replayed set in the commands a failed test's reason
	// names (models.ScopeGateReq.SetFlags and CloudSet); set with skip.
	set scopeSet
	// charged holds the misses the ends drained from the proxy, until the
	// CLI's own end-of-run read (GetMockErrors) collects them, so charging a
	// miss to a test never hides it from the run's totals.
	charged []models.UnmatchedCall
	// lossesCharged is what the tests' ends charged of what the agent could
	// not capture since the run began (chargeCaptureLosses), kind by kind:
	// what the run lost beyond it was charged to no test
	// (UnchargedCaptureLosses).
	lossesCharged models.CaptureLosses
	// ownedRun are losses a test whose end was cut short owned
	// (coreAgent.OwnedLoss) counted after that test's end had charged
	// what it lost: the run's, naming the connection and the test, and
	// no later test's (UnchargedCaptureLosses).
	ownedRun models.CaptureLosses
	// ownedOpen are, by test ID, losses the proxy counted at a close of a
	// connection of that test's worker while the test was open
	// (coreAgent.OwnedLoss's Worker), taken at another worker's test's end:
	// that test's end charges them (chargeCaptureLosses, which every end
	// reaches, the wire held), and they are the run's when the run's
	// uncharged losses are read with that test still open
	// (UnchargedCaptureLosses).
	ownedOpen map[string]models.CaptureLosses
	// runsAt is, by kind, the count of that kind (captureCounts) read with
	// the newest loss of the kind that names what it lost and that this
	// session made the run's (runsLocked): the kind's count in the run's own
	// count takes that loss's words only while the count has not grown past
	// it (withCounted), so a count is named by its newest loss, and never by
	// a loss an earlier session counted, whose entry the reset drops.
	runsAt map[models.CaptureLossKind]uint64
	// claim is the live claim; zero when none.
	claim claimant
	// workers is, in a run whose claims declared more than one test worker,
	// each live worker's claim by its keploy instance (workers_proven.go);
	// claim is then zero.
	workers map[uint32]workerClaim
	// claims is every claim of the session, in order: from each one's time
	// on, until the next, a call made while no test is open belongs to the
	// pool slice of its key (design v14 §5.2). Record reads them with the
	// windows to tag each pool mock with its key.
	claims []models.ScopeWindow
	// pool is, in a replay, each key's pool slice (the CLI's scope table,
	// models.ScopeTableReq.Pool); nil until the CLI sent one.
	pool map[string][]string
	// worker is, in a replay, each key's worker scope (the CLI's scope
	// table, models.ScopeTableReq.Worker): names of its pool slice shown in
	// a test's window too (serveKeyWorker). nil when the table had none.
	worker map[string][]string
	// trails is, in a replay, the test each worker-scope recording trails
	// (the CLI's scope table, models.ScopeTableReq.Trails), which
	// SetScopePool hands the proxy with the table's tests. nil when the
	// table had none.
	trails map[string]string
	// series is, in a replay, the series of the worker-scope recordings a
	// declared rule placed, by series (the CLI's scope table,
	// models.ScopeTableReq.Series), which SetScopePool hands the proxy.
	// nil when the table had none.
	series map[string][]string
	// once is, in a replay, the series of series whose recordings each
	// answer once in the run (the CLI's scope table,
	// models.ScopeTableReq.Once), which SetScopePool hands the proxy before
	// the series. nil when the table had none.
	once []string
	// sources is, in a replay, by recording name, the sources rules
	// declared in keploy.yml give fields of its request (the CLI's scope
	// table, models.ScopeTableReq.Sources), which SetScopePool hands the
	// proxy. nil when the table had none.
	sources map[string][]models.DeclaredSource
	// timeForm is, in a replay, whether the learn step checks a changed
	// time by its form alone (the CLI's scope table,
	// models.ScopeTableReq.TimeForm), which SetScopePool hands the proxy.
	timeForm bool
	// notRequired is, in a replay, by test ID, the names of the test's own
	// list keploy's judging marked served, not required (the CLI's scope table,
	// models.ScopeTableReq.NotRequired): its end does not charge the test
	// for one it did not make (testEvidence). Empty when the table had none.
	notRequired map[string]map[string]bool
	// skippedReads is, in a replay, the names of the worker scope that
	// keploy mock replay moved there from the tests its gate skips, each
	// with the skipped test that lists it (models.ScopeTableReq.SkippedReads,
	// SetScopeSkippedReads): a test's extra-call line names that test
	// (evidenceReason). Empty when the table had none.
	skippedReads map[string]string
	// background is, in a replay, the names of the set's background
	// recordings (the CLI's scope table, models.ScopeTableReq.Background):
	// its worker: and startup: mocks, which the staging hands the proxy
	// (stageForExactServing, models.MockFilterParams.BackgroundMocks).
	// stagedBackground is the names the last staging handed it. nil when
	// the table had none.
	background       []string
	stagedBackground []string
	// stagedStartup is the plain startup: names the last staging handed the
	// proxy (plainStartupNames: the background less the worker scope then,
	// models.MockFilterParams.StartupMocks): a worker scope that changes
	// them stages the set again (SetScopeWorker).
	stagedStartup []string
	// startupRules is true when the replay's set carries at least one worker:
	// entry placed by a declared kind: background rule with startup: true
	// (models.ScopeTableReq.StartupRules). Plain recorded startup: entries do
	// not set this flag.
	startupRules bool
	// staged: the replay's mocks are staged on the proxy, which serves them
	// exactly (exact_proven.go). Once per session, and again when the CLI
	// sends a pool slice naming a recording the staging did not read.
	staged bool
	// stagedPool is every pool name the staging read (stageForExactServing):
	// a pool slice naming another is served only once it is staged.
	stagedPool map[string]bool
	// firstRecorded is when the set's earliest recorded test began
	// (SetRecordedWindows): the staging reads, of the on-disk store, what was
	// recorded before it, and the pool by name. Zero when the CLI sent no
	// window.
	firstRecorded time.Time
	// servedSince is where exact serving began serving each open test, by
	// its ID (serveTestExactly): when, and the round its view was installed
	// at. A miss marked, or with no mark made, before it is no call of the
	// test's.
	servedSince map[string]testBegin
	// realSaid names the recorded mocks already said to go to a mock.real
	// destination (notReal).
	realSaid map[string]bool
	// unservable are each open test's mapped mocks, by its ID, that the
	// agent's store refused (variables this keploy cannot follow): nothing
	// serves them, and its end counts each as a recorded call it did not
	// make.
	unservable map[string][]string
	// drops are the proxy listener's drops read when the window now open
	// began (a test's begin, or the previous end); dropsKnown says they were
	// read (settle); dropCarry is what the window before left unpaired
	// (chargeDrops); dropsInTest says the window open is a test's, not the
	// gap no test holds (closeDropsGap, and a claim's closeDropsGapHeld). dropsUncounted are what the gaps
	// charged, with why every drop counted, that an agent which counts no
	// capture losses keeps for the next test's end (countDrops).
	drops             models.ListenDrops
	dropsKnown        bool
	dropCarry         dropCarry
	dropsInTest       bool
	dropsUncounted    uint64
	dropsUncountedWhy string
	// owned is, by test worker's instance (0: the run's, in a run of one
	// test process), the work the worker's last window's end cut
	// (settledSince), none when it cut none (its proxy cannot, or the
	// switch is off): all that worker's next begin waits for (settleBegin).
	// Another worker's leftover calls are that worker's, never the
	// beginning test's.
	owned map[uint32]coreAgent.InFlightScope
	// refusals are what the wire refused, and what an integration refused
	// and told the agent, in order, as windows (models.ScopeWindow.Refused).
	refusals []models.ScopeWindow
	// closed: the run's windows were read at its end; nothing more is
	// claimed or begun until the next session resets the wire.
	closed bool
	// topology is where the run's calls to local listeners went (LIVE and
	// mocked-local rows, NoteLive and NoteMocked).
	topology topologyRows
	// losses is the run's capture-loss counts at its start, which each
	// test's end counts from (capture_loss.go); testLosses the counts as the
	// last test ended that left no test open, or its process claimed, which
	// a test's own kinds (models.PerTest) count from unless it began while
	// another worker's test was open (openFrom; nil before the first test's
	// end: the run's mark).
	losses     captureLossMark
	testLosses models.CaptureLosses
	// scopeTests is, by the id of the keyer's scope each test was
	// (containerkey's Scope), the attempts of the tests open in it (more
	// than one only while different workers' tests were open at once,
	// reScope): a mock stamped late, its container's read the daemon did
	// not answer, is charged to every attempt its request may have been
	// sent in (unreadMock). unreadOutside is what such
	// mocks of the time outside tests, or of an attempt whose window is
	// gone, charged no test with: the run's (UnchargedCaptureLosses).
	scopeTests    map[uint64][]scopeTest
	unreadOutside models.CaptureLosses
	// order is, in a session that runs the learn step, the recorded order of
	// its tests and how far the session's begins went in it
	// (keepRecordedOrder).
	order recordedOrder
}

// recordedOrder is what keeps a session's learn step to tests begun in their
// recorded order (keepRecordedOrder). learn: the session runs the learn step
// (models.OutgoingOptions.Learn: keploy mock record's full round). starts is,
// by test ID, where each test's recorded window starts (the scope table's
// windows, SetRecordedWindows; a window no test names, merged, is no test's):
// the order of a test with no recorded begin (recordedStart). latest is the
// latest recorded start among the tests the session began, and latestTest
// the test that began there. ended: a test began out of that order, and the
// session's learn step was ended for the rest of the session. tests, when
// not nil, are the tests whose recordings the round learns onto
// (models.OutgoingOptions.LearnTests, learnsOnto); held is the open test the
// learn step is held for (holdLearn), "" when none is. A new session starts
// a new order (resetSession).
type recordedOrder struct {
	learn      bool
	starts     map[string]time.Time
	latest     time.Time
	latestTest string
	ended      bool
	tests      map[string]bool
	held       string
}

// learnsOnto reports whether the round learns onto test id's recording:
// every test's when the session was given no list (an older CLI), else
// only a listed test's. An ID is matched whole, as the CLI keeps what was
// learned (mock's learnsOnto).
func (o recordedOrder) learnsOnto(id string) bool {
	return o.tests == nil || o.tests[id]
}

// scopeTest is one attempt of a test: its ID, and its window's start, which
// tells it from another attempt of the same test (a retry).
type scopeTest struct {
	id    string
	start time.Time
	// epoch is its worker's test epoch the proxy began it at
	// (coreAgent.PairedBytesBeginner): a close of its worker's connection
	// stamped with it is this test's (chargeCaptureLosses).
	epoch uint64
}

// openOf is the ID of the test instance inst has open, "" when none is.
func (w *provenWire) openOf(inst uint32) string { return w.open[inst].id }

// openIDs are the open tests' IDs, by instance, in order.
func (w *provenWire) openIDs() []uint32 {
	ids := make([]uint32, 0, len(w.open))
	for inst := range w.open {
		ids = append(ids, inst)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

// openBesides is the lowest instance other than inst with a test open, and
// that test's ID; ok is false when no other instance has one.
func (w *provenWire) openBesides(inst uint32) (other uint32, id string, ok bool) {
	for _, o := range w.openIDs() {
		if o != inst {
			return o, w.open[o].id, true
		}
	}
	return 0, "", false
}

// openBut says a test other than test id is open.
func (w *provenWire) openBut(id string) bool {
	for _, t := range w.open {
		if t.id != id {
			return true
		}
	}
	return false
}

// openTests are the attempts of every open test, by instance, in order.
func (w *provenWire) openTests() []scopeTest {
	var ts []scopeTest
	for _, inst := range w.openIDs() {
		ts = append(ts, w.open[inst])
	}
	return ts
}

// claimant is the process that claimed the run: a pid, and its start time,
// so a reused pid is never taken for it.
type claimant struct {
	pid   int
	start uint64
}

// missCapturer is implemented by a proxy that keeps each test's misses
// apart, carrying those made between tests into the next test. Continue opens
// a test's window, where the proxy's learn tracker begins the test; Withdraw
// takes back one opened for a test whose begin then failed, so what it holds
// is carried into the next test's as if it had never opened.
type missCapturer interface {
	ContinueTestErrorCapture()
	WithdrawTestErrorCapture()
}

// RunnableText makes the keploy commands in what the agent tells a developer
// through a test harness runnable as printed: a harness (go-sdk keploytest,
// @keploy/playwright) shows the agent's text as it stands, so nothing after
// the agent can add what a build's commands need. keploy's own commands need
// nothing, so here it changes nothing; enterprise, whose commands need its
// staging switch, sets it once, before the agent serves.
var RunnableText = func(text string) string { return text }

func scopeErr(status int, code, msg, remedy string) *models.ScopeError {
	return &models.ScopeError{Status: status, Code: code, Message: msg, Remedy: RunnableText(remedy)}
}

// wireLock serialises the wire's operations. A wait for it ends with the
// waiter's context, so a caller that went away (an interrupted CLI, a test
// process killed mid-request) leaves no waiter behind, and the CLI's final
// read is never stuck behind an operation it cannot see. The zero value is
// ready to use.
type wireLock struct {
	once sync.Once
	ch   chan struct{}
}

func (l *wireLock) lock(ctx context.Context) error {
	l.once.Do(func() { l.ch = make(chan struct{}, 1) })
	// A free lock is taken whatever the context says: only a wait ends with
	// it.
	select {
	case l.ch <- struct{}{}:
		return nil
	default:
	}
	select {
	case l.ch <- struct{}{}:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

func (l *wireLock) unlock() { <-l.ch }

// abandoned answers an operation whose caller went away while it waited.
func abandoned(err error) *models.ScopeError {
	return scopeErr(http.StatusServiceUnavailable, models.ScopeErrInternal,
		"the request ended before keploy's agent could take it: "+err.Error(), "send it again")
}

// clientRoot is the process keploy's CLI registered as its client, in this
// agent's pid namespace (utils.ClientPIDHere), or 0 with why it is not taken:
// a CLI in another pid namespace (a docker agent's own, which the app's
// containers join, beside a CLI in a CI step container) said a pid that names
// another process here, so a claimer that descends from that process is not
// the run's.
func (a *Agent) clientRoot() (int, string) {
	if a.config == nil {
		return 0, ""
	}
	here := utils.ClientPIDHere(a.config.Agent.ClientNSPID, a.config.Agent.ClientPIDNS)
	return int(here.PID), here.Why
}

// isDocker reports whether this agent was started in docker mode (--is-docker).
func (a *Agent) isDocker() bool {
	return a.config != nil && a.config.Agent.IsDocker
}

// hasRunMemberReporter reports whether either the platform hooks (a.Hooks,
// e.g. Windows's job object) or the registered service hooks (ActiveHooks,
// e.g. a Docker container membership resolver) implement a run-membership
// reporter.
func (a *Agent) hasRunMemberReporter() bool {
	return isRunMemberReporter(a.Hooks) || isRunMemberReporter(ActiveHooks)
}

func isRunMemberReporter(h any) bool {
	if h == nil {
		return false
	}
	if _, ok := h.(coreAgent.RunMemberContextReporter); ok {
		return true
	}
	_, ok := h.(coreAgent.RunMemberReporter)
	return ok
}

// hooksHoldInRun reports whether hooks that hold the run's processes
// themselves (a.Hooks such as Windows's job object, or ActiveHooks such as a
// Docker container membership resolver) hold process pid, created at start:
// one whose chain to keploy's client an exited parent cut, or whose client
// lives in another pid namespace in docker mode, is still the run's then.
func (a *Agent) hooksHoldInRun(ctx context.Context, pid int, start uint64) bool {
	if hookHoldsInRun(ctx, a.Hooks, pid, start) {
		return true
	}
	return hookHoldsInRun(ctx, ActiveHooks, pid, start)
}

func hookHoldsInRun(ctx context.Context, h any, pid int, start uint64) bool {
	if h == nil {
		return false
	}
	if r, ok := h.(coreAgent.RunMemberContextReporter); ok {
		return r.HoldsInRunContext(ctx, pid, start)
	}
	if r, ok := h.(coreAgent.RunMemberReporter); ok {
		return r.HoldsInRun(pid, start)
	}
	return false
}

// inRun reports whether process pid is one of the run's processes: it
// descends from root, keploy's client (clientRoot), by pid when root > 0, or
// the hooks hold it, created at start, in the run (hooksHoldInRun).
func (a *Agent) inRun(ctx context.Context, pid int, start uint64, root int) bool {
	if root > 0 && procDescends(pid, root) {
		return true
	}
	return a.hooksHoldInRun(ctx, pid, start)
}

// CallerSocketWhy is "" when process pid, which the kernel's tables name as
// the owner of the client socket at client connected to the agent at server,
// is the process that sends on it, as hooks that see sockets handed between
// processes (coreAgent.CallerSocketReporter: Windows's shim) read it; why
// keploy cannot tell which process called, otherwise. With any other hooks
// it is "": Linux's and macOS's tables list every holder of a socket.
func (a *Agent) CallerSocketWhy(pid int, client, server netip.AddrPort) string {
	h, ok := a.Hooks.(coreAgent.CallerSocketReporter)
	if !ok {
		return ""
	}
	return h.CallerSocketWhy(pid, client, server)
}

// agentPID is this agent's process: a claim read as its own is refused.
var agentPID = os.Getpid()

// resetSession clears the per-test scope state and the wire's for a new
// record or replay session, under one hold of the wire, so no operation in
// flight writes into the new session's state.
func (a *Agent) resetSession(ctx context.Context) error {
	if err := a.wire.lock(ctx); err != nil {
		return fmt.Errorf("start the session: %w", err)
	}
	defer a.wire.unlock()
	// The clock again, under the wire: a begin of the previous session that
	// came after the caller's release (MockOutgoing, GetOutgoing) took it,
	// and the reset below forgets that test, so nothing would end it. A
	// failure here comes after the caller's own resets (the proxy's captured
	// mocks, the app starts, the IDs), unlike the caller's release.
	if err := a.releaseTestClock(ctx); err != nil {
		return fmt.Errorf("keploy could not move the run's clock back from the previous session's last test: %w", err)
	}
	a.resetScopeState()
	// What the run's tests count their capture losses from: read before
	// provenMu, which is never held while calling into the hooks.
	losses := a.markCaptureLosses(ctx)
	// No process of this session has claimed it: a close of a connection of
	// no worker's is in the counts again, after the mark (in this session's,
	// whichever test it charges), until a run of one test process claims it
	// (ClaimInstance). One the proxy stamped as the last session's process's
	// before this is taken just below: the session before's.
	if pb, ok := a.Proxy.(coreAgent.PairedBytesBeginner); ok {
		pb.PairedBytesOneProcess(false)
	}
	// The losses the session before counted that no read of it took: a
	// cut-short end's or a close of its connections counted after its last
	// read (in its teardown), or in a session that never made one, and
	// those kept for its tests still open (ownedOpen). That session is over
	// and they came before this session's mark, so no test of a later
	// session caused them: each is logged once, with what it was, the test
	// it was counted in where keploy knows it and the session, and charges
	// no later session's run or test (leftLossesLocked). keploy test's owned
	// take reads them only within the session they were counted in, but for
	// one of a session of the same keploy test run: its next take returns it
	// as the set's that session served (keepEarlierSetLocked), a verdict of
	// that set's that came after its end.
	taken := a.takeOwnedLosses()
	a.provenMu.Lock()
	left := a.leftLossesLocked(taken)
	workers := a.workerIDs()
	a.proven = provenWire{losses: losses}
	session := a.session
	a.session++
	next := a.session
	a.noteSessionSetLocked(next, models.TestSetSessionOf(ctx))
	for _, l := range left {
		a.keepEarlierSetLocked(session, l.Test, l.Loss)
	}
	a.provenMu.Unlock()
	// The proxy stamps each loss counted from here with the session its
	// connection was used in: one the session before used is taken in this
	// one as that session's, logged and charged to nothing
	// (takeOwnedLosses).
	if ps, ok := a.Proxy.(coreAgent.PairedBytesSessioner); ok {
		ps.PairedBytesSession(next)
	}
	for _, l := range left {
		a.logEarlierSessionsLoss(session, l.Test, l.Loss, leftLoss)
	}
	// The previous session's workers are no workers of this one.
	a.endInstances(workers)
	if provenswitch.On() {
		// The listener's drops are counted from here too (openDrops).
		a.openDrops()
	}
	// A mock its stamp could not name the container of is its own test's
	// in a record, whenever it is stamped (unreadMock).
	containerkey.Default.OnUnreadMock(a.unreadMock)
	if t := a.realTracker(); t != nil {
		// A test the last session left open is no test of this one.
		t.Interrupt()
	}
	return nil
}

// ClaimInstance claims the run for caller (a process ID in the agent's PID
// namespace, read from the connection), or for the child it names
// (req.Child): a running process the caller started, its parent read from
// the kernel with both creation times (directChild). A caller outside the
// run's own processes is refused: keploy does not intercept it, so its
// tests' calls would reach real infrastructure. So is a child that is not
// the caller's running child, and one that is but is not itself one of the
// run's processes (inRun): the child is checked as the caller is, never
// taken as the run's because its parent is. A run another live process
// claimed is refused (the first release runs one test process at a time),
// and so is a second claim of the claimer while its test is open. A claim
// whose process exited is ended first: its open test, if any, fails.
//
// In a replay, the misses made before a new process claims the run are the
// run's, not a test's: they were made by the run's earlier processes (the
// previous test binary after its last test, a setup step of the command), so
// charging them to this process's first test would blame a test that never
// made them. They stay in the run's totals, where the CLI reports them as
// calls made outside every test. Misses a claimer makes between its own tests
// are still charged to its next test.
func (a *Agent) ClaimInstance(ctx context.Context, req models.InstanceReq, caller int) (models.InstanceResp, *models.ScopeError) {
	if err := a.wire.lock(ctx); err != nil {
		return models.InstanceResp{}, abandoned(err)
	}
	defer a.wire.unlock()
	key := req.Key
	// An empty key would give its tests bare IDs, which no verdicts.yaml
	// entry of the Universal Mocker names ([project::]path::name).
	if key == "" || strings.ContainsRune(key, 0) || !models.IDPart(key) || len(key) > 4096 || !filepath.IsLocal(key) || filepath.ToSlash(filepath.Clean(key)) != key {
		return models.InstanceResp{}, scopeErr(http.StatusBadRequest, models.ScopeErrBadRequest,
			"the instance key is not a clean path inside the project", `send the package directory relative to the project directory, with slashes and nothing to clean up ("." for the project's own), without "::" and neither beginning nor ending with ":"`)
	}
	if req.Dir == "" {
		// The claim of an integration written by hand names its folder by
		// its key alone (models.ScopeUpgradeRemedy): its tests run there.
		req.Dir = a.keyFolder(key)
	}
	if a.wireClosed() {
		return models.InstanceResp{}, errClosed()
	}
	root, why := a.clientRoot()
	if root <= 0 && (!a.isDocker() || !a.hasRunMemberReporter()) {
		msg := "this keploy run cannot take a test process's claim: keploy did not start its command natively (docker compose)"
		if why != "" {
			msg = "this keploy run cannot take a test process's claim: keploy's agent cannot tell its CLI's process (" + why + ")"
		}
		return models.InstanceResp{}, scopeErr(http.StatusUnprocessableEntity, models.ScopeErrNotInRun,
			msg,
			"run the test command natively, to record: keploy mock record -c \"<command>\"; to replay: keploy mock replay -c \"<command>\"")
	}
	if caller == agentPID {
		return models.InstanceResp{}, scopeErr(http.StatusInternalServerError, models.ScopeErrNoCaller,
			"keploy's agent read itself as the caller: the connection reached it through its own proxy (is the agent's port in the pass-through ports?)",
			"run the test command natively, and keep keploy's agent port out of the ports keploy intercepts")
	}
	start, alive := procStart(caller)
	if caller <= 0 || !alive {
		return models.InstanceResp{}, scopeErr(http.StatusInternalServerError, models.ScopeErrNoCaller,
			"keploy's agent could not tell which process called it", "run the test command natively, on the machine the agent runs on")
	}
	if !a.inRun(ctx, caller, start, root) {
		if ctx.Err() != nil {
			return models.InstanceResp{}, abandoned(ctx.Err())
		}
		return models.InstanceResp{}, scopeErr(http.StatusUnprocessableEntity, models.ScopeErrNotInRun,
			fmt.Sprintf("process %d is not part of this keploy run, so keploy cannot capture or mock its calls", caller),
			`run the test command through keploy, to record: keploy mock record -c "<command>"; to replay: keploy mock replay -c "<command>"`)
	}
	if req.Child != 0 {
		// A launcher that runs the test process as its child (Windows has
		// no exec that keeps the launcher's pid) claims for it before it
		// runs: from here the claim is the child's, as if it had made it.
		childStart, ok := procChildStart(req.Child, caller)
		// The child is checked as the caller was, never taken as the run's
		// because its parent is. A child the run does not hold that has
		// exited by then is answered as one that does not run: its exit, not
		// the run, is why it was not found. One that exits once it was found
		// is claimed as an exited process (directChild), which every begin
		// refuses.
		member := ok && a.inRun(ctx, req.Child, childStart, root)
		if ok && !member && ctx.Err() != nil {
			return models.InstanceResp{}, abandoned(ctx.Err())
		}
		if ok && !member {
			ok = procAlive(req.Child, childStart)
		}
		if !ok {
			return models.InstanceResp{}, scopeErr(http.StatusUnprocessableEntity, models.ScopeErrNotInRun,
				fmt.Sprintf("process %d claimed this keploy run for process %d, which is not a running process it started", caller, req.Child),
				"claim for the test process while it runs, from the process that started it, or let the test process claim for itself")
		}
		if !member {
			return models.InstanceResp{}, scopeErr(http.StatusUnprocessableEntity, models.ScopeErrNotInRun,
				fmt.Sprintf("process %d claimed this keploy run for process %d, which the system names as its child but which is not part of this keploy run, so keploy cannot capture or mock its calls", caller, req.Child),
				"start the test process inside the keploy run (on Windows, inside the run's job object)")
		}
		caller, start = req.Child, childStart
	}
	declared, serr := declaredWorkers(req.Workers, caller)
	if serr != nil {
		return models.InstanceResp{}, serr
	}
	a.endGoneWorkers(ctx)
	me := claimant{pid: caller, start: start}
	if declared > 1 {
		stamper, serr := a.workerHooks(ctx, declared)
		if serr != nil {
			return models.InstanceResp{}, serr
		}
		return a.claimWorker(ctx, req, me, declared, stamper)
	}
	a.provenMu.Lock()
	if ids := a.workerIDs(); len(ids) > 0 {
		w := a.proven.workers[ids[0]]
		a.provenMu.Unlock()
		return models.InstanceResp{}, scopeErr(http.StatusUnprocessableEntity, models.ScopeErrWorkersMismatch,
			fmt.Sprintf("process %d declared one test worker while test worker %s (process %d), which declared %d, still runs this keploy run's tests", caller, coreAgent.InstanceLabel(ids[0]), w.pid, w.declared),
			"declare the same worker count from every test process the run starts at once")
	}
	prev, open := a.proven.claim, a.proven.openOf(0)
	switch {
	case prev == me && open != "":
		a.provenMu.Unlock()
		return models.InstanceResp{}, scopeErr(http.StatusUnprocessableEntity, models.ScopeErrOneTestAtATime,
			fmt.Sprintf("process %d claimed the run again while its test %s was open", caller, open),
			"claim once per test process, before its first test")
	case prev.pid != 0 && prev != me && procAlive(prev.pid, prev.start):
		a.provenMu.Unlock()
		return models.InstanceResp{}, scopeErr(http.StatusUnprocessableEntity, models.ScopeErrOneTestProcess,
			fmt.Sprintf("process %d asked to run tests while process %d still runs this keploy run's tests: two test processes ran at once", caller, prev.pid),
			a.oneProcessRemedy(ctx, caller))
	}
	// The previous claimer is gone: a test it left open can no longer end,
	// and fails. (A test is begun only under a claim, so with no previous
	// claimer none is open.)
	stale := ""
	if prev != me {
		stale = a.proven.openOf(0)
	}
	a.provenMu.Unlock()
	if stale != "" {
		a.failOpen(ctx, stale, "the test process exited while the test was open")
	}
	// The run's misses so far are taken before the claim is made: a claim
	// whose read failed is not made, so its retry reads them again.
	if prev != me && a.replaying() && a.Proxy != nil {
		misses, err := a.Proxy.GetMockErrors(ctx)
		// What was read is the run's whether or not the read was whole, and
		// no test's.
		a.charge(misses, "")
		if err != nil {
			return models.InstanceResp{}, scopeErr(http.StatusInternalServerError, models.ScopeErrInternal,
				"keploy could not read the calls made before this test process started: "+err.Error(), "check the agent's log")
		}
	}
	if prev != me {
		// The hooks that intercept through a library each process loads
		// (macOS's shim) charge a program it is not in only when this
		// process or one of its descendants started it: told before the
		// read below, so a program this process started before its claim,
		// still running, is in the counts its first test is counted from.
		if h, ok := a.Hooks.(coreAgent.ShimReporter); ok {
			h.ShimClaimedBy(caller)
		}
		// A close of this process's connection is its open test's from
		// here, at the epoch the test began at, and the run's in the gap
		// between its tests (coreAgent.PairedBytesBeginner): told before the
		// read below, so one counted before it is in the counts read there,
		// which its first test does not count, and one after it is stamped
		// with an epoch no test began at until the first begin.
		if pb, ok := a.Proxy.(coreAgent.PairedBytesBeginner); ok {
			pb.PairedBytesOneProcess(true)
		}
		// A failed TLS handshake before this claim is the run's -- charged
		// to no test (UnchargedCaptureLosses), and in the run's own verdict,
		// which counts every loss while the command ran -- as its misses
		// are: not this process's first test's. So is what the kernel
		// dropped at the proxy's listener before it, counted now, before the
		// read below (closeDropsGapHeld: the claim holds the wire). A read
		// that fails leaves that test to count from the previous test's end.
		a.closeDropsGapHeld(ctx)
		if now, err := a.captureCounts(ctx); err == nil {
			a.provenMu.Lock()
			a.proven.testLosses = now
			a.provenMu.Unlock()
		}
	}
	a.provenMu.Lock()
	a.proven.claim = me
	newClaim := prev != me || a.proven.key != key
	if newClaim {
		now := time.Now()
		a.proven.claims = append(a.proven.claims, models.ScopeWindow{Claim: key, Start: now, End: now})
	}
	a.proven.key, a.proven.dir = key, req.Dir
	a.provenMu.Unlock()
	if newClaim {
		// The instance is a scope of its own outside its tests: two
		// containers configured the same are told apart only within one
		// (containerkey).
		containerkey.Default.BeginInstance()
	}
	if a.replaying() {
		// A new claim of the key (a test process run again: a retried
		// package, --rerun-fails) is a new scope: its calls outside every
		// test start afresh, as a test begun again does (decision 31's
		// ruling on re-runs). A first claim has consumed nothing yet.
		if newClaim {
			if err := a.restartKey(key); err != nil {
				return models.InstanceResp{}, scopeErr(http.StatusInternalServerError, models.ScopeErrInternal,
					"keploy could not start the calls of "+key+" made outside its tests afresh: "+err.Error(), "check the agent's log")
			}
		}
		// Calls made from now while no test is open are this key's.
		if err := a.applyPool(ctx); err != nil {
			return models.InstanceResp{}, scopeErr(http.StatusInternalServerError, models.ScopeErrInternal,
				"keploy could not arm the recorded calls of "+key+" made outside its tests: "+err.Error(), "check the agent's log")
		}
	}
	// The clock record the run's processes read: the integration exports it
	// as KEPLOY_TIME_FILE to what it starts ("" when the run is not frozen).
	return models.InstanceResp{V: models.ScopeProtocolVersion, Instance: models.InstanceRun, TimeFile: TimeFile()}, nil
}

// SetScopePool installs each key's pool slice for a replay (design v14 §5.2,
// U21), and serves the current key's while no test is open.
func (a *Agent) SetScopePool(ctx context.Context, pool map[string][]string) error {
	if err := a.wire.lock(ctx); err != nil {
		return err
	}
	defer a.wire.unlock()
	cp := make(map[string][]string, len(pool))
	for k, names := range pool {
		cp[k] = append([]string{}, names...)
	}
	a.provenMu.Lock()
	a.proven.pool = cp
	// A slice naming a recording the staging did not read (it reads the
	// pool by name) stages the set again before it is served: a name not
	// staged would serve nothing.
	if a.proven.staged && !covers(a.proven.stagedPool, cp) {
		a.proven.staged = false
	}
	a.provenMu.Unlock()
	// Whose a mock is, for the learn steps: the table's pool slices are what
	// says a mock was recorded while no test was open (the recorded test
	// windows the table sends, SetRecordedWindows, end at each test's last
	// recording, not at its scope's end). Whose tests list each, by key,
	// bounds each test process's teardown, and the table itself tells the
	// run, and so the clock, of a test's recording on no clock.
	if ps, ok := a.Proxy.(coreAgent.PoolNamesSetter); ok {
		var names []string
		for _, slice := range cp {
			names = append(names, slice...)
		}
		a.scopeMu.Lock()
		owners := teardownOwners(a.scopeTable, cp)
		tests := maps.Clone(a.scopeTable)
		a.scopeMu.Unlock()
		if err := ps.SetPoolNames(names, owners, tests); err != nil {
			return err
		}
	}
	// The test each worker recording trails, read with the tests above,
	// and the series of the recordings a declared rule placed.
	a.provenMu.Lock()
	trails := maps.Clone(a.proven.trails)
	series := maps.Clone(a.proven.series)
	once := slices.Clone(a.proven.once)
	sources := maps.Clone(a.proven.sources)
	timeForm := a.proven.timeForm
	a.provenMu.Unlock()
	if ts, ok := a.Proxy.(coreAgent.PoolTrailsSetter); ok {
		if err := ts.SetPoolTrails(trails); err != nil {
			return err
		}
	}
	// The once series go first: the series index the proxy builds next
	// reads them (MockManager.SetPoolOnce).
	if os, ok := a.Proxy.(coreAgent.PoolOnceSetter); ok {
		if err := os.SetPoolOnce(once); err != nil {
			return err
		}
	} else if len(once) > 0 {
		return errors.New("this keploy agent's proxy cannot serve a series of recordings once in a run")
	}
	if ss, ok := a.Proxy.(coreAgent.PoolSeriesSetter); ok {
		if err := ss.SetPoolSeries(series); err != nil {
			return err
		}
	}
	if ss, ok := a.Proxy.(coreAgent.PoolSourcesSetter); ok {
		if err := ss.SetPoolSources(sources); err != nil {
			return err
		}
	}
	if ts, ok := a.Proxy.(coreAgent.PoolTimeFormSetter); ok {
		if err := ts.SetPoolTimeForm(timeForm); err != nil {
			return err
		}
	}
	a.pushMockReplayColdCacheOwners()
	return a.applyPool(ctx)
}

// pushMockReplayColdCacheOwners installs recording ownership, test order, and
// worker-scope names on the proxy for keploy mock replay with
// firstRecordedFirst=true so ColdCacheReadPool matches released ordering and
// never rebuilds across test scope opens/closes.
func (a *Agent) pushMockReplayColdCacheOwners() {
	os, ok := a.Proxy.(coreAgent.ColdCacheOwnersSetter)
	if !ok {
		return
	}
	a.provenMu.Lock()
	orderStarts := maps.Clone(a.proven.order.starts)
	pool := make(map[string][]string, len(a.proven.pool)+len(a.proven.worker))
	for k, names := range a.proven.pool {
		pool[k] = slices.Clone(names)
	}
	var workers []string
	if len(a.proven.worker) > 0 {
		seenW := make(map[string]struct{})
		for k, ws := range a.proven.worker {
			if len(ws) > 0 {
				pool[k] = append(pool[k], ws...)
			}
			for _, w := range ws {
				if w != "" {
					if _, dup := seenW[w]; !dup {
						seenW[w] = struct{}{}
						workers = append(workers, w)
					}
				}
			}
		}
	}
	a.provenMu.Unlock()

	a.scopeMu.Lock()
	table := maps.Clone(a.scopeTable)
	a.scopeMu.Unlock()

	if ps, ok := a.Proxy.(coreAgent.ColdCacheProcessOwnersSetter); ok {
		procOwners := coldCacheProcessOwners(table, pool, starts.Default.SetKeys())
		if err := ps.SetColdCacheProcessOwners(procOwners); err != nil {
			a.logger.Debug("could not install mock-replay cold-cache process owners", zap.Error(err))
		}
	}

	if len(table) == 0 {
		if ows, ok := a.Proxy.(coreAgent.ColdCacheOwnersWithSourceSetter); ok {
			if err := ows.SetColdCacheOwnersWithSource(nil, nil, workers, true, false); err != nil {
				a.logger.Debug("could not clear mock-replay cold-cache owners", zap.Error(err))
			}
			return
		}
		if err := os.SetColdCacheOwners(nil, nil, workers, true); err != nil {
			a.logger.Debug("could not clear mock-replay cold-cache owners", zap.Error(err))
		}
		if mf, ok := a.Proxy.(coreAgent.MappingFileOwnersMarker); ok {
			if err := mf.SetOwnersFromMappingFile(false); err != nil {
				a.logger.Debug("could not clear mock-replay mapping-file owner flag", zap.Error(err))
			}
		}
		return
	}
	order := make([]string, 0, len(table))
	for id := range table {
		if id != "" {
			order = append(order, id)
		}
	}
	sort.Slice(order, func(i, j int) bool {
		ti, tj := orderStarts[order[i]], orderStarts[order[j]]
		if !ti.IsZero() && !tj.IsZero() && !ti.Equal(tj) {
			return ti.Before(tj)
		}
		if ti.IsZero() != tj.IsZero() {
			return !ti.IsZero()
		}
		return order[i] < order[j]
	})
	owners := make(map[string]string)
	for _, id := range order {
		for _, name := range table[id] {
			if name == "" {
				continue
			}
			if _, exists := owners[name]; !exists {
				owners[name] = id
			}
		}
	}
	if ows, ok := a.Proxy.(coreAgent.ColdCacheOwnersWithSourceSetter); ok {
		if err := ows.SetColdCacheOwnersWithSource(owners, order, workers, true, len(owners) > 0); err != nil {
			a.logger.Debug("could not install mock-replay cold-cache owners", zap.Error(err))
		}
		return
	}
	if err := os.SetColdCacheOwners(owners, order, workers, true); err != nil {
		a.logger.Debug("could not install mock-replay cold-cache owners", zap.Error(err))
	}
	if mf, ok := a.Proxy.(coreAgent.MappingFileOwnersMarker); ok {
		if err := mf.SetOwnersFromMappingFile(len(owners) > 0); err != nil {
			a.logger.Debug("could not install mock-replay mapping-file owner flag", zap.Error(err))
		}
	}
}

// SetScopeSets installs cold-cache recording ownership and per-set process
// isolation on the proxy from a per-start SetTable (HandleScopeTable with
// req.Sets != nil).
func (a *Agent) SetScopeSets(_ context.Context, sets map[string]models.SetTable) error {
	a.scopeMu.Lock()
	a.scopeTable = nil
	a.scopeMu.Unlock()
	a.provenMu.Lock()
	a.proven.pool = nil
	a.provenMu.Unlock()

	ownerSetter, hasOwners := a.Proxy.(coreAgent.ColdCacheOwnersSetter)
	ps, hasProc := a.Proxy.(coreAgent.ColdCacheProcessOwnersSetter)
	if !hasOwners && !hasProc {
		return nil
	}

	setKeys := make([]string, 0, len(sets))
	for k := range sets {
		setKeys = append(setKeys, k)
	}
	sort.Slice(setKeys, func(i, j int) bool {
		si, sj := sets[setKeys[i]].Start, sets[setKeys[j]].Start
		if !si.IsZero() && !sj.IsZero() && !si.Equal(sj) {
			return si.Before(sj)
		}
		if si.IsZero() != sj.IsZero() {
			return !si.IsZero()
		}
		return setKeys[i] < setKeys[j]
	})

	owners := make(map[string]string)
	var order []string
	seenTest := make(map[string]struct{})
	procOwners := make(map[string]string)
	assignProc := func(name, setKey string) {
		if name == "" {
			return
		}
		key := setKey
		if key == models.PoolKeyNone {
			key = ""
		}
		if prev, ok := procOwners[name]; ok && prev != key {
			procOwners[name] = ""
			return
		}
		procOwners[name] = key
	}

	for _, setKey := range setKeys {
		st := sets[setKey]
		bootKeys := make([]string, 0, len(st.Boots))
		for bk := range st.Boots {
			bootKeys = append(bootKeys, bk)
		}
		sort.Strings(bootKeys)
		for _, bk := range bootKeys {
			for _, name := range st.Boots[bk] {
				if name == "" {
					continue
				}
				assignProc(name, setKey)
				if _, exists := owners[name]; !exists {
					owners[name] = ""
				}
			}
		}
		for _, name := range st.Runner {
			if name == "" {
				continue
			}
			assignProc(name, setKey)
			if _, exists := owners[name]; !exists {
				owners[name] = ""
			}
		}
		testIDs := make([]string, 0, len(st.Tests))
		for id := range st.Tests {
			if id != "" {
				testIDs = append(testIDs, id)
			}
		}
		sort.Strings(testIDs)
		for _, id := range testIDs {
			if _, dup := seenTest[id]; !dup {
				seenTest[id] = struct{}{}
				order = append(order, id)
			}
			for _, owned := range st.Tests[id] {
				if owned.Name == "" {
					continue
				}
				assignProc(owned.Name, setKey)
				if prev, exists := owners[owned.Name]; !exists || prev == "" {
					owners[owned.Name] = id
				}
			}
		}
	}

	var procMap map[string]string
	for _, v := range procOwners {
		if v != "" {
			procMap = procOwners
			break
		}
	}
	if hasProc {
		if err := ps.SetColdCacheProcessOwners(procMap); err != nil {
			a.logger.Debug("could not install set-table cold-cache process owners", zap.Error(err))
		}
	}
	if hasOwners {
		if len(owners) == 0 {
			owners = nil
		}
		if ows, ok := a.Proxy.(coreAgent.ColdCacheOwnersWithSourceSetter); ok {
			if err := ows.SetColdCacheOwnersWithSource(owners, order, nil, true, len(owners) > 0); err != nil {
				a.logger.Debug("could not install set-table cold-cache owners", zap.Error(err))
			}
		} else {
			if err := ownerSetter.SetColdCacheOwners(owners, order, nil, true); err != nil {
				a.logger.Debug("could not install set-table cold-cache owners", zap.Error(err))
			}
			if mf, ok := a.Proxy.(coreAgent.MappingFileOwnersMarker); ok {
				if err := mf.SetOwnersFromMappingFile(len(owners) > 0); err != nil {
					a.logger.Debug("could not install set-table mapping-file owner flag", zap.Error(err))
				}
			}
		}
	}
	return nil
}

// isRelativeSubpath reports whether p is a non-empty relative path (not
// PoolKeyNone, not absolute, and not escaping above ".").
func isRelativeSubpath(p string) bool {
	if p == "" || p == models.PoolKeyNone || strings.HasPrefix(p, "/") {
		return false
	}
	clean := pathpkg.Clean(p)
	return clean != ".." && !strings.HasPrefix(clean, "../")
}

// isFilePathTestID reports whether a TestIDPath looks like a relative test
// file path (contains "/" or ".") rather than a bare process claim key.
func isFilePathTestID(p string) bool {
	return strings.Contains(p, "/") || strings.Contains(p, ".")
}

// topLevelProcessDir returns the top-level directory segment for a relative
// file path (e.g. "svc2/a_test.go" -> "svc2", "svc2/sub/b_test.go" -> "svc2",
// "root_test.go" -> "."), or p itself for a bare process key.
func topLevelProcessDir(p string) string {
	if !isRelativeSubpath(p) {
		return p
	}
	clean := pathpkg.Clean(p)
	if seg, _, hasSlash := strings.Cut(clean, "/"); hasSlash {
		return seg
	}
	if strings.Contains(clean, ".") {
		return "."
	}
	return clean
}

// coldCacheProcessOwners computes per-recording process ownership for
// ColdCacheReadPool isolation across processes, covering BOTH test-owned
// recordings in table and unowned per-process pool/startup recordings in pool.
// When pool or setKeys provide explicit directory/process keys, test IDs match
// via exact match, longest non-root directory prefix, root "." for any
// relative path, or the top-level process directory for an unpooled sibling
// process (so multi-file unpooled processes share internally while staying
// isolated from pooled processes). When no pool/set keys exist, file-path test
// IDs belong to the single test process so multi-file suites share cold-cache
// READs across files, while bare process claim keys ("svc1::TestA" vs
// "svc2::TestB") remain isolated per process. A recording referenced by two
// distinct process keys maps to "" (shared).
func coldCacheProcessOwners(table, pool map[string][]string, setKeys []string) map[string]string {
	dirKeys := make(map[string]bool, len(pool)+len(setKeys))
	for k := range pool {
		if k != "" && k != models.PoolKeyNone {
			dirKeys[k] = true
		}
	}
	for _, k := range setKeys {
		if k != "" && k != models.PoolKeyNone {
			dirKeys[k] = true
		}
	}

	matchDirKey := func(p string) string {
		if p == "" || p == models.PoolKeyNone {
			return ""
		}
		if len(dirKeys) == 0 {
			if isFilePathTestID(p) {
				return ""
			}
			return p
		}
		if dirKeys[p] {
			return p
		}
		clean := p
		if !strings.HasPrefix(p, "/") {
			clean = pathpkg.Clean(p)
		}
		if dirKeys[clean] {
			return clean
		}
		best := ""
		for k := range dirKeys {
			if k == "." {
				continue
			}
			if strings.HasPrefix(clean, k+"/") && len(k) > len(best) {
				best = k
			}
		}
		if best != "" {
			return best
		}
		if dirKeys["."] && isRelativeSubpath(p) {
			return "."
		}
		return topLevelProcessDir(p)
	}

	out := make(map[string]string)
	assign := func(name, key string) {
		if name == "" {
			return
		}
		if key == models.PoolKeyNone {
			key = ""
		}
		if prev, ok := out[name]; ok && prev != key {
			out[name] = ""
			return
		}
		out[name] = key
	}
	for k, names := range pool {
		key := k
		if key == models.PoolKeyNone {
			key = ""
		}
		for _, n := range names {
			assign(n, key)
		}
	}
	for id, names := range table {
		key := matchDirKey(models.TestIDPath(id))
		for _, n := range names {
			assign(n, key)
		}
	}
	for _, v := range out {
		if v != "" {
			return out
		}
	}
	return nil
}

// withColdCacheStats populates stats.ColdCacheCounted, ColdCacheError,
// ColdCacheServed, and ColdCacheNotices from a proxy implementing
// coreAgent.ColdCacheStatsReader.
func (a *Agent) withColdCacheStats(stats models.MockStats) models.MockStats {
	r, ok := a.Proxy.(coreAgent.ColdCacheStatsReader)
	if !ok {
		return stats
	}
	served, notices, err := r.ColdCacheStats()
	if err != nil {
		a.logger.Warn("could not read cold-cache stats from proxy", zap.Error(err))
		stats.ColdCacheError = err.Error()
		return stats
	}
	stats.ColdCacheCounted = true
	stats.ColdCacheServed = served
	stats.ColdCacheNotices = notices
	if xr, ok := a.Proxy.(coreAgent.ColdCacheCrossTestReader); ok {
		if hits, xerr := xr.ColdCacheCrossTestHits(); xerr == nil && len(hits) > 0 {
			stats.ColdCacheCrossTest = hits
		}
	}
	return stats
}

// withSeriesRepeats is stats with, from a proxy that serves declared rules'
// series (coreAgent.SeriesRepeatReader), how many calls each answered past
// its recorded count, and SeriesCounted set. A proxy that cannot say, or
// whose read fails (it holds no mock manager yet), leaves stats as they are,
// SeriesCounted false: no count, which the run's RULE USED line says, and
// never a reason to fail the loaded count the compose bring-up checks.
func (a *Agent) withSeriesRepeats(stats models.MockStats) (models.MockStats, error) {
	r, ok := a.Proxy.(coreAgent.SeriesRepeatReader)
	if !ok {
		return stats, nil
	}
	repeats, err := r.SeriesRepeats()
	if err != nil {
		a.logger.Debug("could not read how many calls each declared rule's series answered past its recorded count", zap.Error(err))
		return stats, nil
	}
	stats.SeriesCounted, stats.SeriesRepeats = true, repeats
	return stats, nil
}

// SetScopeTrails installs the test each worker-scope recording trails for a
// replay (models.ScopeTableReq.Trails), which the pool slices sent next hand
// the proxy (SetScopePool): its learn step reads such a call's scope by it.
// None leaves the set none, never the previous set's. A proxy that cannot
// learn by it refuses one: the CLI judges the calls on it.
func (a *Agent) SetScopeTrails(ctx context.Context, trails map[string]string) error {
	if _, ok := a.Proxy.(coreAgent.PoolTrailsSetter); !ok && len(trails) > 0 {
		return errors.New("this keploy agent's proxy cannot learn a worker: call that trails an earlier test")
	}
	if err := a.wire.lock(ctx); err != nil {
		return err
	}
	defer a.wire.unlock()
	a.provenMu.Lock()
	a.proven.trails = maps.Clone(trails)
	a.provenMu.Unlock()
	return nil
}

// SetScopeSources installs, by recording name, the sources rules declared
// in keploy.yml give fields of its request for a replay
// (models.ScopeTableReq.Sources), which the pool slices sent next hand the
// proxy (SetScopePool): its learn step decides such a field by its source.
// None leaves the set none, never the previous set's. Sources this keploy
// cannot decide a field by (models.CheckSources: a kind a newer keploy
// knows) are refused, and so are any for a proxy that cannot learn by
// them: the CLI judged the recordings with them.
func (a *Agent) SetScopeSources(ctx context.Context, sources map[string][]models.DeclaredSource) error {
	if _, ok := a.Proxy.(coreAgent.PoolSourcesSetter); !ok && len(sources) > 0 {
		return errors.New("this keploy agent's proxy cannot learn a field by the source a rule in keploy.yml declares")
	}
	for name, of := range sources {
		if err := models.CheckSources(of); err != nil {
			return fmt.Errorf("recording %s: %w", name, err)
		}
	}
	if err := a.wire.lock(ctx); err != nil {
		return err
	}
	defer a.wire.unlock()
	cp := make(map[string][]models.DeclaredSource, len(sources))
	for name, of := range sources {
		cp[name] = slices.Clone(of)
	}
	a.provenMu.Lock()
	a.proven.sources = cp
	a.provenMu.Unlock()
	return nil
}

// SetScopeTimeForm installs whether a replay's learn step checks a changed
// time by its form alone (models.ScopeTableReq.TimeForm), which the pool
// slices sent next hand the proxy (SetScopePool). Every table says it, off
// too: a set never keeps the previous set's. A proxy that cannot take it
// is handed nothing and decides times by the clock checks alone, which
// refuses more and never passes more.
func (a *Agent) SetScopeTimeForm(ctx context.Context, on bool) error {
	if err := a.wire.lock(ctx); err != nil {
		return err
	}
	defer a.wire.unlock()
	a.provenMu.Lock()
	a.proven.timeForm = on
	a.provenMu.Unlock()
	return nil
}

// SetScopeSeries installs the series of the worker-scope recordings a
// declared rule placed for a replay (models.ScopeTableReq.Series), which the
// pool slices sent next hand the proxy (SetScopePool): inside the windows a
// series' last-placed recording answers its repeats once every recording of
// it answered there. None leaves the set none, never the previous set's. A
// proxy that cannot serve a series refuses one: the CLI refuses an agent
// that does not acknowledge it.
func (a *Agent) SetScopeSeries(ctx context.Context, series map[string][]string) error {
	if _, ok := a.Proxy.(coreAgent.PoolSeriesSetter); !ok && len(series) > 0 {
		return errors.New("this keploy agent's proxy cannot serve a series of recordings a declared rule placed")
	}
	if err := a.wire.lock(ctx); err != nil {
		return err
	}
	defer a.wire.unlock()
	cp := make(map[string][]string, len(series))
	for id, names := range series {
		cp[id] = append([]string(nil), names...)
	}
	a.provenMu.Lock()
	a.proven.series = cp
	a.provenMu.Unlock()
	return nil
}

// SetScopeOnce installs the series of a replay whose recordings each answer
// once in the run (models.ScopeTableReq.Once), which the pool slices sent
// next hand the proxy (SetScopePool): in a test's window or between tests,
// and never again. None leaves the set none, never the previous set's. A
// proxy that cannot serve them refuses some: the CLI refuses an agent that
// does not acknowledge them.
func (a *Agent) SetScopeOnce(ctx context.Context, once []string) error {
	if _, ok := a.Proxy.(coreAgent.PoolOnceSetter); !ok && len(once) > 0 {
		return errors.New("this keploy agent's proxy cannot serve a series of recordings once in a run")
	}
	if err := a.wire.lock(ctx); err != nil {
		return err
	}
	defer a.wire.unlock()
	a.provenMu.Lock()
	a.proven.once = slices.Clone(once)
	a.provenMu.Unlock()
	return nil
}

// SetScopeWorker installs each key's worker scope for a replay
// (models.ScopeTableReq.Worker): the names of its pool slice the set's
// worker: lists. The pool slices sent next serve them (SetScopePool): from
// then on, whenever the key holds the claim, each answers in a test's window
// at most once in the staging's windows, and between tests as the pool
// slice's does (reused, or saturated on its last answer); no test is
// required to make it. None leaves the set none, never the previous set's.
func (a *Agent) SetScopeWorker(ctx context.Context, worker map[string][]string) error {
	if err := a.wire.lock(ctx); err != nil {
		return err
	}
	defer a.wire.unlock()
	cp := make(map[string][]string, len(worker))
	for k, names := range worker {
		cp[k] = append([]string{}, names...)
	}
	a.provenMu.Lock()
	a.proven.worker = cp
	// The staging marked the set's plain startup: recordings by the worker
	// scope it read: one that moves a recording into or out of it stages the
	// set again before it is served, so no mark outlives its scope.
	if a.proven.staged && !slices.Equal(a.proven.stagedStartup, plainStartupNames(a.proven.background, cp)) {
		a.proven.staged = false
	}
	a.provenMu.Unlock()
	a.pushMockReplayColdCacheOwners()
	return nil
}

// SetScopeSkippedReads installs, for a replay, the names of its worker scope
// (SetScopeWorker) that keploy mock replay moved there from the tests its
// gate skips (models.ScopeTableReq.SkippedReads), each with the skipped test
// that lists it: reads the app made once and kept, recorded in a skipped
// test's window. serveKeyWorker shows each to the proxy as a skipped test's
// read, which also answers a call one more than the open test's own
// recordings of it, at most once in the staging's windows; a test's
// extra-call line names the test of each that answered it (evidenceReason).
// None leaves the set none, never the previous set's.
func (a *Agent) SetScopeSkippedReads(ctx context.Context, reads map[string]string) error {
	if err := a.wire.lock(ctx); err != nil {
		return err
	}
	defer a.wire.unlock()
	reads = maps.Clone(reads)
	a.provenMu.Lock()
	a.proven.skippedReads = reads
	a.provenMu.Unlock()
	return nil
}

// SetScopeBackground installs, for a replay, the names of the set's
// background recordings (models.ScopeTableReq.Background): its worker: and
// startup: mocks. The set's staging hands them to the proxy read-only
// (stageForExactServing), so a parser marks a miss that is one more run of
// one of them (models.MockMismatchReport.Background), as keploy test's
// staging does (models.MockFilterParams.BackgroundMocks). A set already
// staged with other names is staged again before it is served, so the
// proxy never keeps the previous names. None leaves the set none, never the
// previous set's.
func (a *Agent) SetScopeBackground(ctx context.Context, names []string) error {
	if err := a.wire.lock(ctx); err != nil {
		return err
	}
	defer a.wire.unlock()
	names = slices.Clone(names)
	a.provenMu.Lock()
	a.proven.background = names
	if a.proven.staged && !slices.Equal(a.proven.stagedBackground, names) {
		a.proven.staged = false
	}
	a.provenMu.Unlock()
	return nil
}

// SetScopeStartupRules records whether the staged replay set carries a
// declared startup-capable background rule (models.ScopeTableReq.StartupRules).
// Every scope table sets it (false clears any prior set's value).
func (a *Agent) SetScopeStartupRules(ctx context.Context, on bool) error {
	if err := a.wire.lock(ctx); err != nil {
		return err
	}
	defer a.wire.unlock()
	a.provenMu.Lock()
	a.proven.startupRules = on
	a.provenMu.Unlock()
	return nil
}

// evidenceText is evidenceReason with what the agent holds for it: in a
// replay, the recordings of the calls the test never made, the skipped
// test of each read the replay's gate skips, and the set's flags; in a
// record, none.
func (a *Agent) evidenceText(id string, ev *models.ScopeEvidence, beganAt time.Time) string {
	if !a.replaying() {
		return evidenceReason(id, ev, nil, beganAt, nil, scopeSet{})
	}
	return evidenceReason(id, ev, a.mocksFound(ev.Unconsumed), beganAt, a.skippedReadTests(), a.scopeSetFlags())
}

// skippedReadTests is a copy of the skipped test of each read the replay's
// gate skips (SetScopeSkippedReads); nil when it skips none.
func (a *Agent) skippedReadTests() map[string]string {
	a.provenMu.Lock()
	defer a.provenMu.Unlock()
	return maps.Clone(a.proven.skippedReads)
}

// SetScopeNotRequired installs, for a replay, by test ID, the names of the
// test's own list keploy's judging marked served, not required
// (models.ScopeTableReq.NotRequired). They are served as the test's other
// recordings are; a test's end does not charge it for one it did not make,
// and only that test's (testEvidence). None leaves the set none, never the
// previous set's.
func (a *Agent) SetScopeNotRequired(ctx context.Context, notRequired map[string][]string) error {
	if err := a.wire.lock(ctx); err != nil {
		return err
	}
	defer a.wire.unlock()
	cp := make(map[string]map[string]bool, len(notRequired))
	for test, names := range notRequired {
		cp[test] = make(map[string]bool, len(names))
		for _, n := range names {
			cp[test][n] = true
		}
	}
	a.provenMu.Lock()
	a.proven.notRequired = cp
	a.provenMu.Unlock()
	return nil
}

// teardownOwners is, of a replay's scope table (test ID -> the mocks it
// lists) and its pool slices (key -> names), the key of the test process
// whose tests list each mock: a test's key is its ID's path
// (models.TestIDPath) where that path is a pool slice's key, which it is for
// a test whose harness names no test file (the agent builds the ID from the
// claim's key then). A mock that a test of no such key lists (its ID names
// its test file, or its process recorded no pool call), or that tests of two
// keys list, is "": it bounds every process's teardown, failing closed. A
// file path is never a key, which names a directory.
func teardownOwners(table, pool map[string][]string) map[string]string {
	keys := make(map[string]bool, len(pool))
	for k := range pool {
		if k != "" && k != models.PoolKeyNone {
			keys[k] = true
		}
	}
	out := map[string]string{}
	for id, names := range table {
		key := models.TestIDPath(id)
		if !keys[key] {
			key = ""
		}
		for _, n := range names {
			if prev, ok := out[n]; ok && prev != key {
				out[n] = ""
				continue
			}
			out[n] = key
		}
	}
	return out
}

// SetRecordedWindows installs, for a replay, the recorded window of every
// test of its set (models.ScopeTableReq.Windows): the learn step reads a
// recording inside another test's window as that test's, not as an earlier
// place of the paired one (integrations.TestWindows). The scope table sends
// them before the pool slices, whose serving may stage the set: seeded at a
// set boundary they are installed by that staging, else at once. None
// leaves the set none.
//
// The windows also say the order the set's tests were recorded in, which
// the session's learn step needs its tests begun in (keepRecordedOrder), for
// a test the recording gives no begin (recordedStart).
func (a *Agent) SetRecordedWindows(_ context.Context, ws []models.TestWindow) error {
	starts := make(map[string]time.Time, len(ws))
	var first time.Time
	for _, w := range ws {
		if w.TestCase != "" {
			starts[w.TestCase] = w.Start
		}
		if !w.Start.IsZero() && (first.IsZero() || w.Start.Before(first)) {
			first = w.Start
		}
	}
	a.provenMu.Lock()
	a.proven.order.starts = starts
	a.proven.firstRecorded = first
	a.provenMu.Unlock()
	if seeder, ok := a.Proxy.(coreAgent.RecordedWindowsSeeder); ok {
		seeder.SeedRecordedWindows(slices.Clone(ws))
	}
	a.pushMockReplayColdCacheOwners()
	return nil
}

// keepRecordedOrder ends the session's learn step, for the rest of the
// session, when test id begins out of its recorded order: when it did not
// begin in its recording after every test the session already began
// (recordedStart; the same test begun again included: go test -count=N,
// gotestsum --rerun-fails, or tests run in another order than recorded,
// those of a merged window included). It is called at id's begin, before
// anything is settled or opened.
//
// The learn step reads a recording made after the open test's recorded
// window as no earlier place of the test's (integrations.TestWindows): a
// call that exactly repeats a later-recorded test's recording is then not
// looked up there, and stays paired with the open test's own recording. In
// recorded order such a call is a late call of a test still to come, which
// cannot be. Out of it, it is a late call of a test that already ran (the
// later-recorded one ran first), and what it differs in would be learned
// onto the open test's recording as noise: a false green. Ended, the learn
// step pairs nothing and learns nothing more (Proxy.SetLearnEnded, as keploy
// test ends it for a set's retry cycles), so such a call misses, and so does
// any call of the rest of the session that needed something learned.
// What was learned before stays.
//
// A test the recording has no place for (not recorded: no begin, no
// window) neither ends it nor moves the order. Nor does a test whose
// recording the round does not learn onto (learnsOnto): it keeps an earlier
// record's recording, a partial record's test it did not run or one that
// failed against real infra, so its times are that record's, and a test
// recorded later in this record may well run before it. Its own recording
// learns nothing while it is open (holdLearn), so no late call of the test
// that ran first can be learned onto it, and the tests after it keep the
// order of the tests that learn. A proxy that cannot end the learn step
// refuses the begin: its learn step would pair and learn out of the
// recorded order.
func (a *Agent) keepRecordedOrder(id string) *models.ScopeError {
	a.provenMu.Lock()
	o := a.proven.order
	a.provenMu.Unlock()
	if !o.learn || o.ended || o.latestTest == "" || !o.learnsOnto(id) {
		return nil
	}
	if start, known := a.recordedStart(id, o.starts); !known || start.After(o.latest) {
		return nil
	}
	le, ok := a.Proxy.(coreAgent.LearnEndSetter)
	if !ok {
		return scopeErr(http.StatusInternalServerError, models.ScopeErrInternal,
			"keploy cannot judge "+id+": it began out of the order the set's tests were recorded in, and this keploy agent cannot stop its learn step for the rest of the round", "run the keploy agent of this keploy version")
	}
	if err := le.SetLearnEnded(true); err != nil {
		return scopeErr(http.StatusInternalServerError, models.ScopeErrInternal,
			"keploy cannot judge "+id+": it began out of the order the set's tests were recorded in, and keploy could not stop its learn step for the rest of the round: "+err.Error(), "check the agent's log")
	}
	a.provenMu.Lock()
	a.proven.order.ended = true
	a.provenMu.Unlock()
	a.logger.Warn("keploy stopped record's full round from learning for the rest of the round: a test began after a test recorded later than it (or began again), so a late call of the test that ran first could be paired with this test's own recording and what it differs in learned as noise; what was learned before stays, and a later call that needed learning misses",
		zap.String("test", id),
		zap.String("after", o.latestTest),
		zap.String("next_step", "run keploy mock record with a test command that runs each test once, in one order: no -count above 1, no --rerun-fails, no -shuffle"))
	return nil
}

// noteBegunInOrder moves the session's recorded order (keepRecordedOrder)
// to test id, which began: to its recorded start (recordedStart), when that
// is the latest begun. A test whose recording the round does not learn
// onto moves nothing (learnsOnto).
func (a *Agent) noteBegunInOrder(id string) {
	a.provenMu.Lock()
	starts := a.proven.order.starts
	learns := a.proven.order.learnsOnto(id)
	a.provenMu.Unlock()
	if !learns {
		return
	}
	start, known := a.recordedStart(id, starts)
	if !known {
		return
	}
	a.provenMu.Lock()
	defer a.provenMu.Unlock()
	o := &a.proven.order
	if o.latestTest == "" || !start.Before(o.latest) {
		o.latest, o.latestTest = start, id
	}
}

// holdLearn holds the session's learn step while test id is open, when the
// session runs it (record's full round) and id's recording is one the round
// does not learn onto (learnsOnto: a test that keeps an earlier record's
// recording). The round keeps nothing it would learn on such a recording
// (the CLI's learnsOnto), so learned in memory it would judge the test on
// learning no later replay has: a test that passes only here. And its times
// are the earlier record's, so a late call of a test recorded later that ran
// before it would be paired with its recording (keepRecordedOrder). Held,
// the learn step pairs nothing and learns nothing, and the test is judged on
// its recording as a later replay serves it; the test's close releases it
// (releaseLearn). It is called at id's begin, before anything is settled or
// opened. A proxy that cannot hold it refuses the begin.
func (a *Agent) holdLearn(id string) *models.ScopeError {
	a.provenMu.Lock()
	o := a.proven.order
	a.provenMu.Unlock()
	if !o.learn || o.learnsOnto(id) {
		return nil
	}
	lh, ok := a.Proxy.(coreAgent.LearnHolder)
	if !ok {
		return scopeErr(http.StatusInternalServerError, models.ScopeErrInternal,
			"keploy cannot judge "+id+": record's full round does not learn onto its recording, kept from an earlier record, and this keploy agent cannot hold its learn step while the test runs", "run the keploy agent of this keploy version")
	}
	if err := lh.SetLearnHeld(true); err != nil {
		return scopeErr(http.StatusInternalServerError, models.ScopeErrInternal,
			"keploy cannot judge "+id+": record's full round does not learn onto its recording, kept from an earlier record, and keploy could not hold its learn step while the test runs: "+err.Error(), "check the agent's log")
	}
	a.provenMu.Lock()
	a.proven.order.held = id
	a.provenMu.Unlock()
	a.logger.Debug("keploy runs this test without learning: its recording is kept from an earlier record, which this round does not learn onto", zap.String("test", id))
	return nil
}

// releaseLearn releases the learn step holdLearn held for test id, which
// closed or did not begin; a no-op when it holds none for id.
func (a *Agent) releaseLearn(id string) {
	a.provenMu.Lock()
	held := a.proven.order.held == id && id != ""
	if held {
		a.proven.order.held = ""
	}
	a.provenMu.Unlock()
	if !held {
		return
	}
	lh, ok := a.Proxy.(coreAgent.LearnHolder)
	if !ok {
		return
	}
	if err := lh.SetLearnHeld(false); err != nil {
		a.logger.Warn("keploy could not take record's full round's learn step back up after a test it held it for; the tests after it learn nothing", zap.String("test", id), zap.Error(err))
	}
}

// recordedStart is when test id began in the recording the session replays,
// which orders its begins (keepRecordedOrder): its recorded begin
// (SetTestBegins, which keploy mock replay sends for every test of the set
// under the proven switch, a test whose window was merged into one no test
// names included), else the start of its own recorded window (starts, from
// SetRecordedWindows: a test the recording gives no begin). known is false
// for a test with neither: one that was not recorded.
func (a *Agent) recordedStart(id string, starts map[string]time.Time) (start time.Time, known bool) {
	a.scopeMu.Lock()
	began := a.testBegins[id]
	a.scopeMu.Unlock()
	if !began.IsZero() {
		return began, true
	}
	start, known = starts[id]
	return start, known
}

// applyPool serves the current key's pool slice exactly (servePoolExactly),
// unless a test is open: its end serves it. In a run of test workers, each
// served worker none of whose tests is open is served its own key's slice.
func (a *Agent) applyPool(ctx context.Context) error {
	if !provenswitch.On() {
		return a.serveUnsetBackground(ctx)
	}
	a.provenMu.Lock()
	var serve []uint32
	if ids := a.workerIDs(); len(ids) == 0 {
		serve = []uint32{0}
	} else {
		serve = ids
	}
	idle := serve[:0]
	for _, w := range serve {
		if _, open := a.proven.open[w]; !open {
			idle = append(idle, w)
		}
	}
	a.provenMu.Unlock()
	for _, w := range idle {
		if err := a.servePoolExactly(ctx, w); err != nil {
			return err
		}
	}
	return nil
}

// claimWindows is the session's claims, refusals and topology rows, as
// windows (models.ScopeWindow.Claim, .Refused, .Live, .Mocked).
func (a *Agent) claimWindows() []models.ScopeWindow {
	a.provenMu.Lock()
	defer a.provenMu.Unlock()
	out := append([]models.ScopeWindow(nil), a.proven.claims...)
	out = append(out, a.proven.refusals...)
	return append(out, a.proven.topology.windows...)
}

// maxRefusals bounds the refusals a session keeps: past it, a harness that
// is refused at every test adds nothing new.
const maxRefusals = 64

// NoteRefusal records a refusal of the run (models.RunRefusal): one the wire
// answered a claim, a begin or an end with, or one an integration made and
// told the agent. The CLI's verdict names it. A refusal like one already
// kept is kept once: a harness refused at every test, by turns for its
// begin and its end, never crowds out a refusal it has not made.
func (a *Agent) NoteRefusal(r models.RunRefusal) {
	a.provenMu.Lock()
	defer a.provenMu.Unlock()
	for _, w := range a.proven.refusals {
		if *w.Refused == r {
			return
		}
	}
	if len(a.proven.refusals) >= maxRefusals {
		return
	}
	now := time.Now()
	a.proven.refusals = append(a.proven.refusals, models.ScopeWindow{Start: now, End: now, Refused: &r})
}

// SetScopeSkips installs the proven gate: the tests a replay skips, by ID,
// with their reasons, and the tests that must begin before each test that
// needs them. nil skips nothing. setFlags name the replayed set in the
// commands a failed test's reason names (evidenceReason), and cloudSet says
// that set is Keploy Cloud's recordings.
func (a *Agent) SetScopeSkips(_ context.Context, skip map[string]string, needs map[string][]models.ScopeNeed, setFlags []string, cloudSet bool) error {
	a.provenMu.Lock()
	a.proven.skip, a.proven.needs = maps.Clone(skip), maps.Clone(needs)
	a.proven.set = scopeSet{flags: slices.Clone(setFlags), cloud: cloudSet}
	a.provenMu.Unlock()
	return nil
}

// scopeSet is how the commands a failed test's reason names name the
// replayed set: flags are the flags that make them act on it, and cloud
// says it is Keploy Cloud's recordings, which keploy mock derive does not
// change (models.ScopeGateReq.CloudSet). The zero value names no set: the
// commands carry no flags, as in a record.
type scopeSet struct {
	flags []string
	cloud bool
}

// scopeSetFlags is how the replay's gate named its set (SetScopeSkips);
// the zero scopeSet in a record, and in a replay that named none.
func (a *Agent) scopeSetFlags() scopeSet {
	a.provenMu.Lock()
	defer a.provenMu.Unlock()
	return a.proven.set
}

func (a *Agent) replaying() bool {
	return a.config != nil && a.config.Agent.Mode == models.MODE_TEST
}

// giveClientCases gives the learn step, as test id begins in worker's
// window and after its proxy opened the test, the requests its client test
// sent the application in its recording (SetTestCases,
// coreAgent.ClientCasesTaker): the learn step follows the run's window alone
// (worker 0). The ingress cannot tell which test a request is of, so while
// another worker's test is open (overlaps) no request pairs: a test begun
// beside one gives none, and one begun in another worker stops the run's
// window's test pairing from then (nil). The requests already paired stay
// its places: each reached the application while its test alone was open.
//
// The agent then keeps the test's requests only where a variable is bound
// at one: the test begun again binds it again. The rest it forgets at this
// begin, so over a session it holds the requests of the tests still to
// begin and of those that bind, not the recording's: the learn step reads
// them in this run of the test alone, and a test begun again ends it
// (keepRecordedOrder).
func (a *Agent) giveClientCases(id string, worker uint32, overlaps bool) {
	a.scopeMu.Lock()
	cases := a.testCases[id]
	if !slices.ContainsFunc(cases, func(c models.ClientCase) bool { return len(c.Binds) > 0 }) {
		delete(a.testCases, id)
	}
	a.scopeMu.Unlock()
	taker, ok := a.Proxy.(coreAgent.ClientCasesTaker)
	if !ok {
		return
	}
	if worker != 0 || overlaps {
		taker.TakeClientCases(id, nil)
		return
	}
	taker.TakeClientCases(id, cases)
}

// answerAsRecorded hands worker's proxy, before test id opens, the run's
// variables the answer-only needs of id whose tests have not begun (asRecorded,
// models.ScopeNeed.Answers) name, for id's scope to answer as recorded
// (coreAgent.ExactTestAnswerer). With none, it hands none, so nothing left by
// an earlier begin of id that did not open stays. It returns the first of
// them when the proxy could not take them, which id then waits on, and nil
// otherwise. ProvenBegin says each one handed (answeredAsRecordedLine) once
// id has begun: a begin that fails after the hand opens no test to answer.
func (a *Agent) answerAsRecorded(id string, worker uint32, asRecorded []models.ScopeNeed) *models.ScopeNeed {
	var names []string
	for _, n := range asRecorded {
		names = append(names, n.Answers...)
	}
	slices.Sort(names)
	names = slices.Compact(names)
	// A worker keploy serves no mocks of its own to has no server (nil).
	es, _ := a.exactServerOf(worker)
	handed := false
	if r, ok := es.(coreAgent.ExactTestAnswerer); ok {
		handed = r.AnswerAsRecordedAtOpen(id, names) == nil
	}
	if !handed && len(asRecorded) > 0 {
		return &asRecorded[0]
	}
	return nil
}

// answeredAsRecordedLine is the line ProvenBegin says, once test id has
// begun, for id's answer-only need n: the values id receives from n.Test,
// which has not run before it, or, for a need that names no test (no
// recording in this run sends them), the values alone.
func answeredAsRecordedLine(id string, n models.ScopeNeed) string {
	values, they := fmt.Sprintf("%d values", len(n.Answers)), "they are"
	if len(n.Answers) == 1 {
		values, they = "1 value", "it is"
	}
	names := strings.Join(n.Answers, ", ")
	if n.Test == "" {
		return fmt.Sprintf("keploy: %s receives %s that no recording in this run sends (%s) only in answers, so %s answered as recorded",
			id, values, names, they)
	}
	return fmt.Sprintf("keploy: %s receives %s %s makes (%s) only in answers; %s has not run before it in this replay, so %s answered as recorded",
		id, values, n.Test, names, n.Test, they)
}

// ProvenBegin opens a test (design v14 §5.3). The run must be claimed; the
// harness must say it can skip; a second test while one is open is refused;
// in a replay a gated test is answered skip, and opens nothing.
func (a *Agent) ProvenBegin(ctx context.Context, req models.ScopeReq) (models.ScopeBeginResp, *models.ScopeError) {
	if err := a.wire.lock(ctx); err != nil {
		return models.ScopeBeginResp{}, abandoned(err)
	}
	defer a.wire.unlock()
	if req.Name == "" {
		return models.ScopeBeginResp{}, scopeErr(http.StatusBadRequest, models.ScopeErrBadRequest, "a begin names its test", "send the test's name")
	}
	if !models.IDPart(req.File) || !models.IDPart(req.Project) {
		return models.ScopeBeginResp{}, scopeErr(http.StatusBadRequest, models.ScopeErrBadRequest,
			`a test's file and project cannot hold "::", which separates the parts of its ID, or begin or end with ":"`, "send them as the framework names them")
	}
	if !req.CanSkip || req.Suite {
		return models.ScopeBeginResp{}, scopeErr(http.StatusUnprocessableEntity, models.ScopeErrUpgradeIntegration,
			"this test harness predates keploy's scope protocol v1: it cannot skip a test keploy quarantines, or it opens suite scopes",
			models.ScopeUpgradeRemedy)
	}
	if serr := oldWireFields(req); serr != nil {
		return models.ScopeBeginResp{}, serr
	}
	worker, serr := a.callerWorker(ctx, "begin", req.Name)
	if serr != nil {
		return models.ScopeBeginResp{}, serr
	}
	at := time.Now()
	a.provenMu.Lock()
	if a.proven.closed {
		a.provenMu.Unlock()
		return models.ScopeBeginResp{}, errClosed()
	}
	key, dir := a.proven.key, a.proven.dir
	if w, ok := a.proven.workers[worker]; ok {
		key, dir = w.key, w.dir
	} else if c := a.proven.claim; c.pid == 0 || !procAlive(c.pid, c.start) {
		// A claim whose process exited is no claim: its key would name
		// another process's tests.
		a.provenMu.Unlock()
		return models.ScopeBeginResp{}, scopeErr(http.StatusUnprocessableEntity, models.ScopeErrNotInRun,
			req.Name+" began before its test process claimed this keploy run, so keploy cannot tell that its calls are captured or mocked",
			"have the test process claim the run before its first test: go-sdk keploytest and @keploy/playwright do; a framework with neither claims it by hand (POST /agent/instance with its package folder, relative to the project, as key)")
	}
	id := models.TestID(req.Project, req.File, key, req.Name)
	if open := a.proven.openOf(worker); open != "" {
		a.provenMu.Unlock()
		return models.ScopeBeginResp{}, scopeErr(http.StatusUnprocessableEntity, models.ScopeErrOneTestAtATime,
			fmt.Sprintf("%s began while %s was still open: two tests ran at once in one test process", id, open),
			"run them one at a time: in Go, start parallel tests with keploytest.Parallel and subtests with keploytest.Run, which take turns; elsewhere, end each test before the next one begins")
	}
	other, otherTest, overlaps := a.proven.openBesides(worker)
	if overlaps && otherTest == id {
		a.provenMu.Unlock()
		return models.ScopeBeginResp{}, scopeErr(http.StatusUnprocessableEntity, models.ScopeErrOneTestAtATime,
			fmt.Sprintf("%s began in test worker %s while test worker %s ran the same test: one test's calls cannot be told apart from another run of it", id, coreAgent.InstanceLabel(worker), coreAgent.InstanceLabel(other)),
			"give each test worker its own key, or run each test in one worker at a time")
	}
	a.provenMu.Unlock()
	a.provenMu.Lock()
	reason, gated := a.proven.skip[id]
	outcome := models.ScopeOutcomeGated
	// A test whose call holds a value an earlier test's call sends runs
	// only after that test began in this replay. One that only receives
	// the earlier test's values, in answers, runs without it: they are
	// answered as recorded (answerAsRecorded).
	var asRecorded []models.ScopeNeed
	for _, n := range a.proven.needs[id] {
		if gated || a.proven.began[n.Test] {
			continue
		}
		if len(n.Answers) > 0 {
			asRecorded = append(asRecorded, n)
			continue
		}
		reason, gated, outcome = n.Reason, true, models.ScopeOutcomeUnmet
	}
	// The process whose hooks must carry the test is the one that claimed
	// it: its worker's, or the run's.
	claimer := a.proven.claim.pid
	if w, ok := a.proven.workers[worker]; ok {
		claimer = w.pid
	}
	a.provenMu.Unlock()
	if a.replaying() && !gated {
		// A proxy that cannot answer them as recorded would refuse each
		// answer: the test waits on those tests, as each need says.
		if n := a.answerAsRecorded(id, worker, asRecorded); n != nil {
			reason, gated, outcome = n.Reason, true, models.ScopeOutcomeUnmet
		}
	}
	if a.replaying() && gated {
		a.noteScopeNotRun(id, 0, at, outcome)
		return models.ScopeBeginResp{V: models.ScopeProtocolVersion, Status: "ok", Action: models.ScopeActionSkip, Reason: reason}, nil
	}
	if serr := a.shimRefusal(id, claimer); serr != nil {
		return models.ScopeBeginResp{}, serr
	}

	// What judging the test at its end needs is checked before anything is
	// opened: a begin that fails leaves nothing behind.
	var capture missCapturer
	if a.replaying() {
		es, err := a.exactServerOf(worker)
		if err != nil {
			return models.ScopeBeginResp{}, scopeErr(http.StatusInternalServerError, models.ScopeErrInternal,
				"keploy cannot judge "+id+": "+err.Error(), "run the keploy agent of this keploy version")
		}
		// A test worker's test's misses are its worker's window's, kept
		// on the manager that serves it.
		var src any = a.Proxy
		if worker != 0 {
			src = es
		}
		c, ok := src.(missCapturer)
		if !ok {
			return models.ScopeBeginResp{}, scopeErr(http.StatusInternalServerError, models.ScopeErrInternal,
				"keploy cannot judge "+id+": this keploy agent's proxy cannot keep each test's misses apart", "run the keploy agent of this keploy version")
		}
		capture = c
		// In record's full round, a test begun out of its recorded order
		// ends the round's learn step before anything is settled or opened,
		// and one whose recording the round does not learn onto holds it
		// until its close.
		if serr := a.keepRecordedOrder(id); serr != nil {
			return models.ScopeBeginResp{}, serr
		}
		if serr := a.holdLearn(id); serr != nil {
			return models.ScopeBeginResp{}, serr
		}
	}
	// A begin that fails from here releases what holdLearn held.
	begun := false
	defer func() {
		if !begun {
			a.releaseLearn(id)
		}
	}()
	// The previous test's calls are settled first (settleBegin): they are
	// never this test's. Calls made since its end are this test's or
	// background work, and do not hold the begin.
	// A connection whose held requests cannot be told does not stop the
	// begin: the test's end finds it, and the test is not verified.
	drops, err := a.settleBegin(ctx, a.replaying(), worker)
	if err != nil && !errors.Is(err, errHoldsUnknown) {
		return models.ScopeBeginResp{}, scopeErr(http.StatusInternalServerError, models.ScopeErrInternal,
			"keploy cannot judge "+id+": "+err.Error(), "check the agent's log")
	}
	// The test's end waits only for the requests its worker opened from
	// here.
	a.beginWindow(worker)
	// The drops read now close the gap's window, whose drops are the
	// beginning test's (markDrops), and open the test's: its end compares
	// the listener's drops with these. With another worker's test open the
	// window they close is that test's, not a gap.
	a.markDrops(ctx, drops, !overlaps)
	// Begun while another worker's test is open, the test's own kinds of
	// capture loss count from now: what came before is the open test's.
	// Not read, they count from the last moment no test was open, which
	// charges it the other test's too (chargeCaptureLosses).
	var from models.CaptureLosses
	if overlaps {
		from, _ = a.captureCounts(ctx)
	}
	a.NoteScope(id, 0, dir, false)
	seed := a.beginSeed(id, models.NormalizeScopeSeed(req.Seed))
	a.noteScopeRandom(id, 0, models.NormalizeScopeRandom(req.Random), seed)
	// The worker that begins it, whose calls alone its window holds.
	a.noteScopeInstance(id, worker)
	// opened: the test's capture window opened (open), so a begin that
	// fails after it takes the window back.
	var open func()
	opened := false
	if capture != nil {
		open = func() {
			// The learn step bounds the test's calls by when the test began
			// in its recording, the instant its begin moved the app's clock
			// to (coreAgent.RecordedBeginTaker): given before the window
			// opens, so the test begins with it.
			if r, ok := a.Proxy.(coreAgent.RecordedBeginTaker); ok {
				a.scopeMu.Lock()
				began := a.testBegins[id]
				a.scopeMu.Unlock()
				r.TakeRecordedBegin(began)
			}
			// Misses made from here are this test's; one made outside every
			// test, since the previous test ended or before the first, is
			// charged to no test (testEvidence). Opening the window is where the proxy's
			// learn tracker begins the test, so it opens once the begin has
			// moved the app's clock (beginScopeAt): a client test's call
			// reads its window on the app's clock from the tracker's begin
			// (learn.Tracker.CallWindowFrom), and a begin stamped before the
			// move would give the test's first call a span the clock did not
			// run as one, so no window (unless the hooks tell where the
			// clock's run began, AppClockRunReader: then it starts at the
			// move). It opens before the test's view is
			// installed, as keploy test's loops open it: a tracker that
			// began after the view was installed would file what the view
			// served before it as the previous test's, so the store's
			// account of the open test and the tracker's could not be of one
			// test.
			capture.ContinueTestErrorCapture()
			opened = true
			a.giveClientCases(id, worker, overlaps)
		}
	}
	if err := a.beginScopeAt(ctx, id, 0, at, open); err != nil {
		if opened {
			// The test did not begin: what its window holds is carried
			// into the next test's, as if it had never opened.
			capture.WithdrawTestErrorCapture()
		}
		a.abandonWindow(id)
		return models.ScopeBeginResp{}, scopeErr(http.StatusInternalServerError, models.ScopeErrInternal,
			"keploy's agent could not open "+id+": "+err.Error(), "check the agent's log")
	}
	if t := a.realTracker(); t != nil {
		// The mock.real destinations its worker's connections send bytes
		// to from here are this test's.
		t.BeginTestOf(worker)
	}
	// A close of its worker's connection the proxy counts from here until
	// its end's settle is done is stamped with the epoch it begins at, and
	// is its own (chargeCaptureLosses); one counted before, in the gap
	// since its worker's previous test, is stamped with an older one, and
	// is the run's. Moved after every settle of the begin's.
	var epoch uint64
	if pb, ok := a.Proxy.(coreAgent.PairedBytesBeginner); ok {
		epoch = pb.PairedBytesBegun(worker)
	}
	a.provenMu.Lock()
	if a.proven.open == nil {
		a.proven.open = map[uint32]scopeTest{}
	}
	a.proven.open[worker] = scopeTest{id: id, start: boundaryTime(at), epoch: epoch} // its window's start (BeginScopeAt)
	if from != nil {
		if a.proven.openFrom == nil {
			a.proven.openFrom = map[string]models.CaptureLosses{}
		}
		a.proven.openFrom[id] = from
	}
	if a.proven.began == nil {
		a.proven.began = map[string]bool{}
	}
	a.proven.began[id] = true
	a.provenMu.Unlock()
	a.noteBegunInOrder(id)
	// The test is a scope of its own from here (containerkey), shared with
	// the tests other workers have open; closeOpen goes back to the run's
	// however the last open test closes.
	a.reScope()
	begun = true
	// Only a test that began is answered as recorded: a begin that failed
	// after the hand says nothing of it.
	if a.replaying() {
		for _, n := range asRecorded {
			a.logger.Info(answeredAsRecordedLine(id, n))
		}
	}
	return models.ScopeBeginResp{V: models.ScopeProtocolVersion, Status: "ok", Seed: seed}, nil
}

// beginSeed is the seed a beginning test's browser draws its random numbers
// from (ScopeBeginResp.Seed), for a begin that sent one (asked; "" for one
// that sent none). In a replay it is the one the test's recording kept
// (SetTestSeeds), and none when it kept none: the browser then draws its own,
// as it did in that recording. In a record it is the one the test's earlier
// attempt in this record drew, so a retry draws the numbers the attempt did,
// and else asked: each record of a test draws new numbers.
func (a *Agent) beginSeed(id, asked string) string {
	if asked == "" {
		return ""
	}
	a.scopeMu.Lock()
	defer a.scopeMu.Unlock()
	if a.replaying() {
		return a.testSeeds[id]
	}
	for _, w := range a.scopeWindows {
		if w.Name == id && w.Seed != "" {
			return w.Seed
		}
	}
	return asked
}

// shimRefusal refuses test id's begin when the hooks intercept through a
// library each process loads (coreAgent.ShimReporter: macOS's shim) and the
// test process pid that claimed the run does not carry it: its calls are not
// captured or mocked, and on a frozen run (TimeFile) it reads another clock
// than the run's. nil with any other hooks, whose kernel hooks see every
// process.
func (a *Agent) shimRefusal(id string, pid int) *models.ScopeError {
	h, ok := a.Hooks.(coreAgent.ShimReporter)
	if !ok {
		return nil
	}
	timeFile := TimeFile()
	armed, why := h.ShimArmed(pid, timeFile)
	if armed {
		return nil
	}
	if timeFile != "" {
		return scopeErr(http.StatusUnprocessableEntity, models.ScopeErrClockNotFrozen,
			fmt.Sprintf("%s: keploy cannot tell that its test process %d runs on this keploy run's clock: %s", id, pid, why),
			"run the tests through keploy mock record or keploy mock replay with a test binary that loads keploy's shim (not hardened-runtime or restricted)")
	}
	return scopeErr(http.StatusUnprocessableEntity, models.ScopeErrNotInRun,
		fmt.Sprintf("%s: keploy cannot capture or mock the calls of its test process %d: %s", id, pid, why),
		"run the tests through keploy mock record or keploy mock replay with a test binary that loads keploy's shim (not hardened-runtime or restricted)")
}

// oldWireFields refuses a begin or an end that carries the old wire's
// fields (release1-cut §2.1: no pid on the wire). The claim names the test
// process, and the agent stamps each test's begin and end with its own
// clock, so a pid, a runner's clock, a folder or a suite scope would decide
// nothing, and a harness that sends them predates the protocol.
func oldWireFields(req models.ScopeReq) *models.ScopeError {
	var sent []string
	if req.Pid != 0 {
		sent = append(sent, "pid")
	}
	if !req.At.IsZero() {
		sent = append(sent, "at")
	}
	if req.Dir != "" {
		sent = append(sent, "dir")
	}
	if req.Suite {
		sent = append(sent, "suite")
	}
	if len(sent) == 0 {
		return nil
	}
	return scopeErr(http.StatusUnprocessableEntity, models.ScopeErrUpgradeIntegration,
		"this test harness sends "+strings.Join(sent, ", ")+", which keploy's scope protocol v1 does not use: the claim names the test process, and keploy stamps each test's begin and end itself",
		models.ScopeUpgradeRemedy)
}

// ProvenEnd closes the open test. An end without an outcome counts as
// failed. In a replay, the test's misses and the data-plane mocks of its
// mapping it did not consume fail it, with keploy's reason; a test keploy
// fails is recorded failed.
func (a *Agent) ProvenEnd(ctx context.Context, req models.ScopeReq) (models.ScopeEndResp, *models.ScopeError) {
	if err := a.wire.lock(ctx); err != nil {
		return models.ScopeEndResp{}, abandoned(err)
	}
	defer a.wire.unlock()
	if req.Name == "" {
		return models.ScopeEndResp{}, scopeErr(http.StatusBadRequest, models.ScopeErrBadRequest, "an end names its test", "send the name its begin sent")
	}
	worker, serr := a.callerWorker(ctx, "end", req.Name)
	if serr != nil {
		return models.ScopeEndResp{}, serr
	}
	at := time.Now()
	a.provenMu.Lock()
	key := a.proven.key
	if w, ok := a.proven.workers[worker]; ok {
		key = w.key
	}
	id := models.TestID(req.Project, req.File, key, req.Name)
	// Another worker's open test is no test of this worker's to end.
	open := a.proven.openOf(worker)
	a.provenMu.Unlock()
	if serr := oldWireFields(req); serr != nil {
		// The test it names is failed and closed with keploy's reason:
		// left open, it would be blamed on the next begin
		// (one_test_at_a_time).
		if open == id {
			if _, _, err := a.closeOpen(ctx, id, models.ScopeOutcomeFailed, at, serr.Message); err != nil {
				a.logger.Warn("could not judge a test whose end keploy refused", zap.String("test", id), zap.Error(err))
			}
		}
		return models.ScopeEndResp{}, serr
	}
	if open != id {
		// An end that says skipped, of a test keploy told its harness to
		// skip, confirms the skip: nothing to end, answered ok however often
		// it is sent, and the open test, if any, is not touched. A harness
		// that ends a test it was told to skip with any other outcome ran
		// it: warned, and refused below.
		if a.noteEndOfGated(id, 0, models.NormalizeScopeOutcome(req.Outcome)) {
			return models.ScopeEndResp{V: models.ScopeProtocolVersion, Status: "ok"}, nil
		}
		msg := fmt.Sprintf("%s ended, but no test is open", id)
		if open != "" {
			msg = fmt.Sprintf("%s ended while %s was the open test", id, open)
		}
		serr := scopeErr(http.StatusConflict, models.ScopeErrNotOpen, msg,
			"end a test once, with the name its begin sent; a test whose begin was answered skip is ended only with the outcome skipped, or not at all")
		// With another test open, the harness ended a test it did not
		// begin: the open test is failed and closed with keploy's reason
		// (left open, every later begin would be refused as two tests at
		// once), and the run names the cause. An end with no test open
		// refuses only that call.
		if open != "" {
			if _, _, err := a.closeOpen(ctx, open, models.ScopeOutcomeFailed, at, msg); err != nil {
				a.logger.Warn("could not judge a test another test's end left open", zap.String("test", open), zap.Error(err))
			}
			a.NoteRefusal(serr.Refusal())
		}
		return models.ScopeEndResp{}, serr
	}
	outcome := models.NormalizeScopeOutcome(req.Outcome)
	if outcome == "" {
		outcome = models.ScopeOutcomeFailed
	}
	// How the test's browser drew its random numbers, as its harness saw
	// it: it replaces what the begin meant to do.
	a.noteScopeRandomDone(id, 0, models.NormalizeScopeRandom(req.Random))
	ev, outcome, err := a.closeOpen(ctx, id, outcome, at, "")
	if err != nil {
		// A test keploy could not read is unread on its window (its
		// verdict is keploy's not-judged); a failure to end it is the run's
		// refusal already (endTest).
		return models.ScopeEndResp{}, scopeErr(http.StatusInternalServerError, models.ScopeErrInternal,
			"keploy could not judge "+id+": "+err.Error(), "check the agent's log; the test is counted failed")
	}
	// Record instances never answer fail (design v14 §5.3): a record's
	// evidence (capture losses) is for judging, on the window. Nor does a
	// replayed test that is only not judged (decision 20): its window says
	// so, and its outcome stands.
	if a.replaying() && outcome == models.ScopeOutcomeFailed && ev != nil && (!ev.Empty() || ev.Reason != "") {
		return models.ScopeEndResp{V: models.ScopeProtocolVersion, Status: "ok", Action: models.ScopeActionFail, Reason: ev.Reason}, nil
	}
	return models.ScopeEndResp{V: models.ScopeProtocolVersion, Status: "ok"}, nil
}

// closeOpen ends the open test id (endTest) and clears it, whatever happens
// on the way. With the wire held.
func (a *Agent) closeOpen(ctx context.Context, id, outcome string, at time.Time, why string) (*models.ScopeEvidence, string, error) {
	defer func() {
		a.provenMu.Lock()
		closed := false
		for inst, t := range a.proven.open {
			if t.id == id {
				delete(a.proven.open, inst)
				closed = true
			}
		}
		delete(a.proven.openFrom, id)
		a.provenMu.Unlock()
		if closed {
			// Connections from here on are the run's again, in a scope of
			// their own until the next test, or, while other workers' tests
			// are open, theirs (containerkey, reScope).
			a.reScope()
			// The learn step it held, if any, is taken back up: calls from
			// here are the next test's.
			a.releaseLearn(id)
		}
	}()
	return a.endTest(ctx, id, outcome, at, why)
}

// reScope opens the keyer's scope (containerkey) for the tests open now: a
// scope of their own, which a mock stamped in it is charged to all of
// (unreadMock), or, with none open, the run's. Called as a test begins and
// as one closes, with the wire held. In a run of one test process it opens
// the test's scope at its begin and the run's at its end, as before workers.
func (a *Agent) reScope() {
	a.provenMu.Lock()
	open := a.proven.openTests()
	a.provenMu.Unlock()
	if len(open) == 0 {
		containerkey.Default.EndTest()
		return
	}
	containerkey.Default.BeginTest()
	scope := containerkey.Default.Scope()
	a.provenMu.Lock()
	if a.proven.scopeTests == nil {
		a.proven.scopeTests = map[uint64][]scopeTest{}
	}
	a.proven.scopeTests[scope] = open
	a.provenMu.Unlock()
}

// oneProcessRemedy is the fix for a second test process that claimed the
// run, from process pid, while the first still runs its tests: run one at a
// time, or, where this run would take them (takesWorkers), declare the
// processes as the run's test workers.
func (a *Agent) oneProcessRemedy(ctx context.Context, pid int) string {
	remedy := "run one test process at a time (go test -p 1, pytest without -n, jest --runInBand)"
	if a.takesWorkers(ctx, pid) {
		remedy += ", or declare, in every test process's claim, how many test workers the run starts at once"
	}
	return remedy
}

// failOpen ends, as failed, a test whose harness can no longer end it. With
// the wire held.
func (a *Agent) failOpen(ctx context.Context, id string, why string) {
	if _, _, err := a.closeOpen(ctx, id, models.ScopeOutcomeFailed, time.Now(), why); err != nil {
		a.logger.Warn("could not judge a test whose process went away", zap.String("test", id), zap.Error(err))
	}
	a.logger.Warn("a test is counted failed: "+why, zap.String("test", id))
}

// endTest records a test's outcome and evidence and closes its window. A
// read that failed is an error, and the test is recorded failed with it: a
// test keploy could not judge never passes. One that failed after it found
// a miss is no error: the miss fails the test (seenMiss), and its reason
// names the read's error. A test that skipped itself is
// not failed for the recorded calls it then never made.
func (a *Agent) endTest(ctx context.Context, id, outcome string, at time.Time, why string) (*models.ScopeEvidence, string, error) {
	var ev *models.ScopeEvidence
	var readErr error
	// The harness failed the test before keploy's evidence did (below).
	ownFailed := false
	// The test's calls are settled before it is judged (settle_proven.go):
	// a call it made that the proxy has not yet taken or answered is its
	// own, whatever the load. One keploy cannot settle leaves the test
	// unjudged, and failed.
	settleErr := a.settledSince(ctx, a.replaying(), a.scopeInstance(id), id)
	// The mock.real destinations the test used, and the connections keploy
	// could neither capture nor relay as real while it was open: in a record
	// as in a replay (design v14 §3.2, §4).
	var real realdeps.TestEnd
	if t := a.realTracker(); t != nil {
		real = t.EndTestOf(a.scopeInstance(id))
	}
	uses, incomplete := real.Uses, real.Incomplete
	// Where exact serving began serving the test: a miss made before it is
	// no call of the test's (testEvidence, evidenceReason).
	began := a.servedBegin(id)
	beganAt := began.at
	if a.replaying() {
		// The test stops being served before what it did is read: a call
		// that lands after the read cannot consume one of its mocks, so the
		// outcome read is final (ExactTestOutcome reads the ended view).
		// A pool that cannot be served is keploy's failure to end the test,
		// not to read it: the end serves the pool again below (EndScopeAt)
		// and, failing again, makes it the run's refusal.
		if err := a.servePoolExactly(ctx, a.scopeInstance(id)); err != nil {
			a.logger.Warn("keploy could not stop serving the test before reading it; its end serves the pool again", zap.String("test", id), zap.Error(err))
		}
		ev, readErr = a.testEvidence(ctx, id, outcome != models.ScopeOutcomeSkipped, began)
	}
	if len(incomplete) > 0 {
		if ev == nil {
			ev = &models.ScopeEvidence{}
		}
		// Evidence the test's harness and the receipts keep past this
		// session: each name whole, no tag (a tag names a host only in its
		// session).
		ev.Incomplete = append(ev.Incomplete, models.UntaggedIncomplete(incomplete)...)
	}
	if readErr != nil && seenMiss(ev) {
		// The read failed part way, after it found a miss: that miss was
		// seen, and fails the test whatever the rest of the read could not
		// tell. The test keeps that verdict, with the read's error named in
		// front of its reason, as a note of keploy's (why), and its end
		// answers it failed: it is not unread.
		why = strings.TrimPrefix(why+"; keploy could not read all of what "+id+" did: "+readErr.Error(), "; ")
		readErr = nil
	}
	switch {
	case readErr != nil:
		if ev == nil {
			ev = &models.ScopeEvidence{}
		}
		ev.Reason = "keploy: keploy could not tell what " + id + " did: " + readErr.Error()
		ev.Unread = true
		outcome = models.ScopeOutcomeFailed
	case !ev.Empty() && a.replaying():
		ev.Reason = a.evidenceText(id, ev, beganAt)
		// The harness's own verdict, before keploy's evidence fails the
		// test: a failure keploy imposes (why) is not the test's own.
		ownFailed = why == "" && outcome == models.ScopeOutcomeFailed
		outcome = models.ScopeOutcomeFailed
	case !ev.Empty():
		// A record never fails a test: what keploy could not capture is
		// kept for judging, as R0's capture_incomplete (design v14 §7.4),
		// and the test's outcome is its own against real infra. Only a
		// replay's gate names set flags.
		ev.Reason = a.evidenceText(id, ev, beganAt)
	}
	if len(uses) > 0 {
		a.noteScopeReal(id, uses)
	}
	// Before why: why goes in front of whatever reason the evidence gives.
	ev, outcome = a.chargeCaptureLosses(ctx, id, ev, outcome, readErr == nil, beganAt)
	if len(real.Unattributed) > 0 {
		// A mock.real use from a process in no test worker's instance,
		// while this test was open, could have been its: it is in no
		// test's REAL row, and leaves each test open then without a
		// verdict, as the record does a mock of such a call. The hooks
		// never count it, so it is charged to no run-wide total.
		if ev == nil {
			ev = &models.ScopeEvidence{}
		}
		ev.ChargeNotJudged(real.Unattributed)
	}
	// A value the test gave that its recording does not hold checks
	// nothing, and the call that carries it misses as a plain call, or
	// leaves the recorded one unmade: said first, with the step that fixes
	// it. After the losses, whose text writes the evidence's again. Misses
	// and unmade calls are read in a replay only (testEvidence, above): a
	// record has none, so the note is a replay's.
	if readErr == nil && ev != nil && (len(ev.Misses) > 0 || len(ev.Unconsumed) > 0) {
		if note := a.givensNotRecorded(id); note != "" {
			ev.Reason = "keploy: " + note + ". " + strings.TrimPrefix(ev.Reason, "keploy: ")
		}
	}
	if settleErr != nil {
		note := "keploy could not tell that every call of " + id + " reached it: " + settleErr.Error()
		if why == "" {
			why = note
		} else {
			why += "; " + note
		}
		// Unsettled, what the test did cannot all have been read: it has
		// no verdict of its own, unless keploy saw it miss a call. That
		// miss fails it whatever else keploy could not tell, so it keeps
		// its verdict, with the note, and its end answers it failed.
		if !seenMiss(ev) {
			if readErr == nil {
				readErr = settleErr
			}
			if ev == nil {
				ev = &models.ScopeEvidence{}
			}
			ev.Unread = true
		}
	}
	if why != "" {
		if ev == nil {
			ev = &models.ScopeEvidence{}
		}
		ev.Reason = strings.TrimSpace("keploy: " + why + ". " + strings.TrimPrefix(ev.Reason, "keploy: "))
		outcome = models.ScopeOutcomeFailed
	}
	// It failed on its own only when keploy answered every call it made:
	// after the losses and the settle above (a settle keploy could not
	// finish leaves it Unread), the evidence holds nothing but the
	// recordings it did not make. A test that met keploy's error answer to
	// a call (a miss), or made one keploy could not capture, may have failed
	// on that: what it did not make stays evidence against it.
	if ownFailed {
		ev.FailedOnItsOwn = !ev.Unanswered()
	}
	a.NoteScopeOutcome(id, 0, outcome)
	if ev.Kept() {
		a.noteScopeEvidence(id, ev)
	}
	if err := a.EndScopeAt(ctx, id, 0, at); err != nil {
		// The window closed with the outcome above; a test whose end failed
		// is counted failed, as its end answer says. Its mocks or its clock
		// may not be put back, which taints every test after it: the run's
		// to name, as keploy's own failure, whoever ended the test and
		// whatever its read did.
		a.failClosedWindow(id, "keploy: keploy could not end "+id+": "+err.Error())
		a.NoteRefusal(models.RunRefusal{Code: models.ScopeErrInternal,
			Message: "keploy could not end " + id + " (its mocks or its clock may not be put back, so the tests after it may have run on them): " + err.Error(),
			Remedy:  "check the agent's log, and run the tests again"})
		if readErr == nil {
			readErr = err
		}
		outcome = models.ScopeOutcomeFailed
	}
	return ev, outcome, readErr
}

// seenMiss reports whether ev holds a call of the test that keploy answered
// with no recording: definite evidence that fails the test. Nothing keploy
// cannot tell (the rest of a read that failed after it found the miss, a
// call it cannot settle, a count it cannot read) takes it back into "not
// judged" (endTest).
func seenMiss(ev *models.ScopeEvidence) bool {
	return ev != nil && len(ev.Misses) > 0
}

// kindCount is how many of l's losses are of kind k.
func kindCount(l models.CaptureLosses, k models.CaptureLossKind) uint64 {
	var n uint64
	for _, c := range l {
		if c.Kind == k {
			n += c.Count
		}
	}
	return n
}

// chargeCaptureLosses adds to a test's evidence what the agent could not
// capture that the test is charged (design v14 §3.2): a loss since the run
// began taints the test open when it happened and every later one, but for a
// test's own kinds (models.PerTest: a failed TLS handshake), which are the
// test's they happened in. In a replay the test then fails, with the losses
// in its reason; a record keeps the evidence on the window for
// judging and answers as before (record instances never fail a test). A read
// of the losses that failed is a test keploy cannot judge: failed in a
// replay, and said on the window in a record.
//
// fromEvidence says ev's reason, if any, is keploy's text for its evidence
// (evidenceReason, with beganAt), which is then written again with the
// losses in it; any other reason (a read that failed) keeps its text, after
// the losses'.
func (a *Agent) chargeCaptureLosses(ctx context.Context, id string, ev *models.ScopeEvidence, outcome string, fromEvidence bool, beganAt time.Time) (*models.ScopeEvidence, string) {
	a.provenMu.Lock()
	mark, test := a.proven.losses, a.proven.testLosses
	if from, ok := a.proven.openFrom[id]; ok {
		test = from
	}
	// Another worker's test still open goes on counting its own kinds from
	// where it began, and so does the next test any worker begins while it
	// is open: the cursor moves only at an end that leaves no test open.
	others := a.proven.openBut(id)
	a.provenMu.Unlock()
	lost, now, err := a.captureLossesSince(ctx, mark, test)
	// What a cut-short end owned that was counted since: this test's when
	// it is the owner (its own end was cut short, and the loss counted
	// before this read), the run's otherwise. A close of a worker's
	// connection (coreAgent.OwnedLoss's Open; worker 0's in a run of one
	// test process) is the test of that worker
	// open at the epoch it was stamped with alone: this test's when it is
	// that test, kept for that test's end when another worker's test is
	// (ownedOpen), and the run's when that worker's open test began at
	// another epoch, or none is open: counted in the worker's gap between
	// tests, it is no test's, and never its next test's. None is in the
	// counts, so none is charged to this test by them, and none to another
	// worker's test.
	var mine models.CaptureLosses
	taken := a.takeOwnedLosses()
	a.provenMu.Lock()
	for _, o := range taken {
		owner := o.Test
		if o.Open {
			if t := a.proven.open[o.Worker]; t.epoch == o.Epoch {
				owner = t.id
			}
			if owner != "" && owner != id {
				if a.proven.ownedOpen == nil {
					a.proven.ownedOpen = map[string]models.CaptureLosses{}
				}
				a.proven.ownedOpen[owner] = a.proven.ownedOpen[owner].Plus(models.CaptureLosses{o.Loss})
				continue
			}
		}
		if owner == id && err == nil {
			mine = mine.Plus(models.CaptureLosses{o.Loss})
			continue
		}
		a.runsLocked(models.CaptureLosses{o.Loss}, now, err == nil)
	}
	if kept := a.proven.ownedOpen[id]; len(kept) > 0 {
		delete(a.proven.ownedOpen, id)
		if err == nil {
			mine = mine.Plus(kept)
		} else {
			a.runsLocked(kept, now, err == nil)
		}
	}
	a.provenMu.Unlock()
	if !a.replaying() {
		// A record charges a container read the daemon did not answer by
		// the mock its stamp marked (unreadMock), its own test's whenever
		// it came, not by the count, which may come after its test ended.
		lost, now = lost.Without(models.CaptureLossContainerUnread), now.Without(models.CaptureLossContainerUnread)
	}
	if err == nil && now != nil && !others {
		// The next test's own losses count from here.
		a.provenMu.Lock()
		a.proven.testLosses = now
		a.provenMu.Unlock()
	}
	if err == nil && len(lost) == 0 && len(mine) == 0 {
		return ev, outcome
	}
	if err == nil {
		// What the tests have been charged, kind by kind: a taint is
		// charged whole to every test from it on, so the most any test's
		// end saw since the run began (tests of parallel instances end
		// concurrently, and their reads land in either order); a test's
		// own kind (PerTest) only to the test it happened in, so the sum
		// of what each test was charged -- what a test process's claim
		// kept from its first test is charged to none.
		var taint, own models.CaptureLosses
		for _, c := range sinceRun(now, mark) {
			if !c.Kind.PerTest() {
				taint = append(taint, c)
			}
		}
		for _, c := range lost {
			if c.Kind.PerTest() {
				own = append(own, c)
			}
		}
		a.provenMu.Lock()
		a.proven.lossesCharged = a.proven.lossesCharged.Max(taint).Plus(own)
		a.provenMu.Unlock()
		// Charged after the counts' charge: lossesCharged follows the
		// counts, which hold none of mine.
		lost = lost.Plus(mine)
	}
	if ev == nil {
		ev = &models.ScopeEvidence{}
	}
	if err != nil {
		ev.Reason = strings.TrimSpace("keploy: keploy could not tell whether every call of " + id + " was captured: " + err.Error() + ". " + strings.TrimPrefix(ev.Reason, "keploy: "))
		// As a test whose evidence could not be read: no verdict of its
		// own, unless keploy saw it miss a call, which fails it whatever
		// else keploy could not tell.
		if !seenMiss(ev) {
			ev.Unread = true
		}
		if a.replaying() {
			outcome = models.ScopeOutcomeFailed
		}
		return ev, outcome
	}
	// A call keploy cannot capture at all (decision 20: over a Unix socket)
	// leaves the test without a verdict, never failed: it is on the window,
	// and in the reason, but the outcome stands.
	// Evidence the test's harness and the receipts keep past this session:
	// each host whole, no tag (a tag names a host only in its session).
	judged, notJudged := lost.Untagged().Split()
	if untold := kindCount(notJudged, models.CaptureLossAppBytesUntold); untold > 0 && seenMiss(ev) {
		// A close of the proxy's that keploy could not account for leaves
		// a test without a verdict only when keploy saw nothing fail it: a
		// miss keploy saw is definite, and the test stays failed on it, the
		// close named in its reason, never in what leaves it unjudged.
		notJudged = notJudged.Without(models.CaptureLossAppBytesUntold)
		ev.Reason = strings.TrimSpace(ev.Reason + "\n" + fmt.Sprintf("keploy also cannot tell whether bytes the application wrote to %d connection(s) this test used were on their way when keploy's proxy closed them; the call keploy saw miss fails the test whatever they held.", untold))
		if len(judged) == 0 && len(notJudged) == 0 {
			return ev, outcome
		}
	}
	ev.CannotCapture = notJudged
	if len(judged) == 0 {
		if ev.Reason == "" {
			ev.Reason = "keploy: " + notJudged.NotJudgedText() + "."
		} else {
			ev.Reason = strings.TrimSpace(ev.Reason + "\nAlso " + notJudged.NotJudgedText() + ".")
		}
		return ev, outcome
	}
	ev.CaptureIncomplete = judged
	switch {
	case fromEvidence:
		// keploy's text for the evidence, written again with the losses
		// first: the same text in a record (whose evidence is the
		// connections keploy could not capture) as in a replay.
		ev.Reason = a.evidenceText(id, ev, beganAt)
	default:
		ev.Reason = strings.TrimSpace("keploy: " + judged.Text() + ". " + strings.TrimPrefix(ev.Reason, "keploy: "))
	}
	if a.replaying() {
		outcome = models.ScopeOutcomeFailed
	}
	return ev, outcome
}

// unreadMock charges, in a record, the test a mock's request was sent in
// (scope: the keyer's Scope id then) with the mock, which its stamp could
// not name the container of: the Docker daemon did not answer keploy's read
// of it (what names it). Whenever the stamp came, the test's window says it
// is not judged: still open, as it closes; closed, now, until the CLI reads
// the windows at the run's end. A mock of the time outside tests is the
// run's (UnchargedCaptureLosses). In a replay a use's count charges it
// (chargeCaptureLosses): its call is answered in its test.
func (a *Agent) unreadMock(scope uint64, what string) {
	if a.replaying() {
		return
	}
	loss := models.CaptureLosses{{Kind: models.CaptureLossContainerUnread, Count: 1, What: what}}
	a.provenMu.Lock()
	open := a.proven.scopeTests[scope]
	a.provenMu.Unlock()
	charged := false
	for _, t := range open {
		if a.chargeAttempt(t, loss) {
			charged = true
		}
	}
	if charged {
		return
	}
	a.provenMu.Lock()
	a.proven.unreadOutside = a.proven.unreadOutside.Plus(loss)
	a.provenMu.Unlock()
}

// chargeAttempt charges attempt t of a test with loss: on its window, still
// open (as it closes) or closed. It reports whether t has a window: an
// attempt withdrawn at its begin has none, and another attempt of the same
// test (a retry) is not charged with it.
func (a *Agent) chargeAttempt(t scopeTest, loss models.CaptureLosses) bool {
	a.scopeMu.Lock()
	defer a.scopeMu.Unlock()
	k := scopeKey{pid: 0, name: t.id}
	if start, open := a.workerOpen[k]; open && start.Equal(t.start) {
		if a.scopeMeta == nil {
			a.scopeMeta = make(map[scopeKey]scopeMeta)
		}
		meta := a.scopeMeta[k]
		meta.unread = meta.unread.Plus(loss)
		a.scopeMeta[k] = meta
		return true
	}
	for i := len(a.scopeWindows) - 1; i >= 0; i-- {
		w := &a.scopeWindows[i]
		if w.Name == t.id && w.PID == 0 && w.Start.Equal(t.start) {
			w.Evidence = withUnread(w.Evidence, loss)
			return true
		}
	}
	return false
}

// withUnread is ev (a copy, nil for none) with loss, mocks whose container the
// Docker daemon did not answer the read of: what leaves the test not judged,
// and said in its reason, one sentence with what it was charged before
// (models.ScopeEvidence.ChargeNotJudged).
func withUnread(ev *models.ScopeEvidence, loss models.CaptureLosses) *models.ScopeEvidence {
	out := &models.ScopeEvidence{}
	if ev != nil {
		c := *ev
		out = &c
	}
	out.ChargeNotJudged(loss)
	return out
}

// failClosedWindow marks the latest closed window of id failed, with why.
func (a *Agent) failClosedWindow(id, why string) {
	a.scopeMu.Lock()
	defer a.scopeMu.Unlock()
	for i := len(a.scopeWindows) - 1; i >= 0; i-- {
		w := &a.scopeWindows[i]
		if w.Name != id || w.PID != 0 {
			continue
		}
		w.Outcome = models.ScopeOutcomeFailed
		ev := &models.ScopeEvidence{}
		if w.Evidence != nil {
			c := *w.Evidence
			ev = &c
		}
		ev.Reason = strings.TrimSpace(ev.Reason + "\n" + why)
		w.Evidence = ev
		return
	}
}

// missReader reads the misses of a test worker's test (proxy's
// instanceExact): its process tree's alone.
type missReader interface {
	GetMockErrors(ctx context.Context) ([]models.UnmatchedCall, error)
}

// missesOf reads the misses made since the last read by test worker
// worker's processes (0: the run's, the proxy's own): a worker's test is
// charged its worker's misses, never another's, which stay for that
// worker's own test.
func (a *Agent) missesOf(ctx context.Context, worker uint32) ([]models.UnmatchedCall, error) {
	if worker == 0 {
		return a.Proxy.GetMockErrors(ctx)
	}
	es, err := a.exactServerOf(worker)
	if err != nil {
		return nil, err
	}
	r, ok := es.(missReader)
	if !ok {
		return nil, fmt.Errorf("this keploy agent's proxy cannot read test worker %s's misses apart from the others'", coreAgent.InstanceLabel(worker))
	}
	return r.GetMockErrors(ctx)
}

// testEvidence is what fails the open test id at its end: its data-plane
// misses (models.UnmatchedCall.CountsAgainstTest: DNS is protocol-phase, and
// a connection that sent nothing made no call), and the test mocks it did not
// consume while it was open (exact serving tells which). A failed read is an
// error. Every miss is still charged to the run, so its next step is said.
// Its background misses (models.UnmatchedCall.Background) fail nothing: they
// are listed apart (models.ScopeEvidence.Background), never in Misses.
//
// began is where exact serving began serving the test (its time zero, and
// its round not known, when it is not known). A miss made outside every test
// before it (outsideEveryTest) is no call of the test's: the test framework
// set the test's window, and keploy does not move a call into it. It is
// charged to no test, and the run's receipt lists it
// (Receipt.UnchargedMisses), so a reader who finds it the test's own call
// edits the set's mappings rather than keploy guessing. Where its mark names
// the test whose view it was made in, it is listed under that test
// (models.UnmatchedCall.WindowOf). So is an earlier test set's test's own
// call that keploy decided only after this set's mocks were staged, which the
// proxy keeps for this set's first read naming that test
// (models.UnmatchedCall.EarlierSetTest), even where the test that read it has
// the same name.
//
// A miss marked in another test's view before this test's was installed
// (markedInAnotherTest) is that test's own call, which keploy decided only
// after that test's end was read: it is charged to no test, and names the
// test it was made in (models.UnmatchedCall.WindowOf), never failing this
// one, which did not make it. Each is placed by where its call was marked,
// never by when keploy decided it, so how fast keploy answers never moves a
// miss into another test.
//
// A miss that repeats a spent recording of the set's background
// (backgroundRepeat) is no call of the test's either: the application made
// it on its own schedule, and no recording of the test's own is that call.
// It is charged to no test the same way, and names the window it was made
// in (missWindow), so a background call keploy cannot answer never fails
// the test whose window it lands in.
//
// A miss that carries another test's kept value (trailsAnother: a trailing
// clean-up of that test, models.UnmatchedCall.TrailsOf) is charged to no
// test the same way, naming its window. It still counts against the tests,
// so the run fails on it and judging fails the trailed test, not the one
// whose window it landed in.
func (a *Agent) testEvidence(ctx context.Context, id string, unmade bool, began testBegin) (*models.ScopeEvidence, error) {
	if a.Proxy == nil {
		return nil, errors.New("no proxy")
	}
	ev := &models.ScopeEvidence{}
	all, err := a.missesOf(ctx, a.scopeInstance(id))
	var misses, outside, repeats []models.UnmatchedCall
	for _, m := range all {
		if m.EarlierSetTest != "" || m.EarlierSet > 0 {
			// An earlier set's call, which keploy decided only after this
			// set's mocks were staged: listed under the test it was made
			// in, where it names one, however its round and this test's
			// install fall, and charged to none.
			m.WindowOf = m.EarlierSetTest
			outside = append(outside, m)
			continue
		}
		if outsideEveryTest(m, began) {
			// Listed under the test whose view it was marked in, where
			// it names one.
			m.WindowOf = m.Marked.Test
			outside = append(outside, m)
			continue
		}
		if test, ok := markedInAnotherTest(m, id, began); ok {
			m.WindowOf = test
			outside = append(outside, m)
			continue
		}
		if trailsAnother(m, id) {
			m.WindowOf = missWindow(m, id, began)
			outside = append(outside, m)
			continue
		}
		if backgroundRepeat(m) {
			m.WindowOf = missWindow(m, id, began)
			outside = append(outside, m)
			if m.WindowOf == id && m.Background && m.Answer == "" {
				// Made in this test's window, with no recording left to
				// answer it: listed as the test's background miss
				// (ScopeEvidence.Background), as one the proxy did not
				// name a repeat is, so a test that failed on the answer it
				// did not get is shown the call.
				repeats = append(repeats, m)
			}
			continue
		}
		misses = append(misses, m)
	}
	a.charge(outside, "")
	for _, m := range repeats {
		ev.Background = append(ev.Background, sanitizedMiss(a.asRecorded(m)))
	}
	// Misses a read returned with its error are this test's all the same.
	a.charge(misses, id)
	for _, m := range misses {
		if !m.CountsAgainstTest() {
			// A background miss of the test's window fails nothing, and is
			// listed with its recording and next step (ScopeEvidence.
			// Background); a DNS lookup's, or a connection's that sent
			// nothing, is no call of the test's.
			if m.Background && m.Answer == "" {
				ev.Background = append(ev.Background, sanitizedMiss(a.asRecorded(m)))
			}
			continue
		}
		ev.Misses = append(ev.Misses, sanitizedMiss(a.asRecorded(m)))
	}
	if err != nil {
		return ev, fmt.Errorf("reading its misses: %w", err)
	}
	if !unmade {
		return ev, nil
	}
	// A read that fails from here keeps the misses already found: they are
	// this test's whatever else could not be told.
	es, err := a.exactServerOf(a.scopeInstance(id))
	if err != nil {
		return ev, err
	}
	test, _, unconsumed, ok := es.ExactTestOutcome()
	if !ok || test != id {
		return ev, fmt.Errorf("keploy's proxy was not serving %s exactly at its end (it was serving %q)", id, test)
	}
	a.provenMu.Lock()
	unservable := append([]string(nil), a.proven.unservable[id]...)
	marked := a.proven.notRequired[id]
	a.provenMu.Unlock()
	// A recording keploy's judging marked served, not required is this test's
	// to answer, but the test is not charged when the app did not make its
	// call. One the store refused (unservable) is still charged: nothing
	// could have served it.
	for _, n := range unconsumed {
		if !marked[n] {
			ev.Unconsumed = append(ev.Unconsumed, n)
		}
	}
	ev.Unconsumed = append(ev.Unconsumed, unservable...)
	// The skipped tests' reads that answered the test's calls go on its
	// window whatever its outcome: a test that passed on one passed on a
	// recording a replay that loads no skipped test's has not. Only the
	// ending test's: a view another test opened since is no read of its.
	if r, ok := es.(coreAgent.ExactSkippedReadsReader); ok {
		if t, reads := r.ExactTestSkippedReads(); t == id {
			a.noteScopeSkippedReads(id, reads)
		}
	}
	return ev, nil
}

// testBegin is where exact serving began serving a test (serveTestExactly):
// at is when (zero when it is not known), and epoch and bounds the staging
// and the round's boundary count its view was installed at
// (agent.ExactTestInstallReader), round false when the proxy did not say.
type testBegin struct {
	at            time.Time
	epoch, bounds uint64
	round         bool
}

// markedBefore reports whether miss m's call was marked (models.MissMark) in
// a round before the view of the test begun at b was installed; known is
// false when the mark or the install's round is not known.
func (b testBegin) markedBefore(m models.UnmatchedCall) (before, known bool) {
	if !b.round || !m.Marked.Known {
		return false, false
	}
	return m.Marked.Before(b.epoch, b.bounds), true
}

// outsideEveryTest reports whether miss m was made outside every test, before
// the test begun at b: filed while no test was open (models.MissOutsideTest)
// and marked (models.MissMark) before that test's view was installed,
// however late keploy decided it. One marked at or after the install was
// made as the test ended, and is the test's. A miss with no known mark is
// told by when it was filed, before b's time. A miss without a time, or read
// when b is not known, is not told so: it stays the ending test's, as a miss
// of another kind made before the begin does (a call of the previous test's
// still in flight as it ended, unmarked or marked in no named test), and
// fails it.
func outsideEveryTest(m models.UnmatchedCall, b testBegin) bool {
	if m.Kind != models.MissOutsideTest {
		return false
	}
	if before, known := b.markedBefore(m); known {
		return before
	}
	return !b.at.IsZero() && !m.At.IsZero() && m.At.Before(b.at)
}

// markedInAnotherTest is the test whose view miss m's call was marked in
// (models.MissMark.Test), with ok, when that is another test than id, begun
// at b, and the mark came before id's view was installed: that test's own
// call, which keploy decided after that test's end was read (its report
// reached keploy too late for it). It is no call of id's, so it never fails
// id. ok is false for a mark that names no test, names id (a call of an
// earlier opening of id's own: id's), or is not known, and when id's
// install is not known: such a miss stays id's.
func markedInAnotherTest(m models.UnmatchedCall, id string, b testBegin) (string, bool) {
	if m.Marked.Test == "" || m.Marked.Test == id {
		return "", false
	}
	// Not known, a mark is never before (markedBefore).
	if before, _ := b.markedBefore(m); !before {
		return "", false
	}
	return m.Marked.Test, true
}

// backgroundRepeat reports whether miss m repeats a spent recording of the
// set's background (models.RepeatNote.Background: the worker scope's, or
// the pool's, its startup: recordings among them) that the open test's own
// recordings never hold. The proxy notes a background repeat only on a call
// none of the test's own recordings is: none on a call one more than the
// test recorded, and none while the test holds an unconsumed recording
// under the call's request keys, which the miss then names as changed.
// Here an extra call (models.MissExtraCall) and a call that is a recording
// another test made (NotOwned, whose mapping edit judging names) stay the
// test's misses all the same: either is a call some test recorded, which
// the test that made it is judged on.
func backgroundRepeat(m models.UnmatchedCall) bool {
	return m.Repeat != nil && m.Repeat.Background != "" && m.Kind != models.MissExtraCall && !m.NotOwned
}

// trailsAnother reports whether miss m, read at test id's end, carries the
// kept value of another test it trails (models.UnmatchedCall.TrailsOf): that
// test's clean-up, landed in id's window. One that trails id itself is id's
// own call, and stays its miss.
func trailsAnother(m models.UnmatchedCall, id string) bool {
	return m.TrailsOf != "" && m.TrailsOf != id
}

// missWindow is the test whose window miss m was made in, for a miss read
// at test id's end that began being served at b. A miss with a known mark
// (models.MissMark) was made in the view its call was marked in: that view's
// test, "" for a pool view. One with none: id when m was filed at or after
// b's time, "" when it was filed before it (another test's window, or none)
// or when either time is not known (a miss without a time is before every
// begin).
func missWindow(m models.UnmatchedCall, id string, b testBegin) string {
	if m.Marked.Known {
		return m.Marked.Test
	}
	if b.at.IsZero() || m.At.Before(b.at) {
		return ""
	}
	return id
}

// mocksByName finds every stored mock named, resident or on disk. A name the
// stored set does not have is an error: the mapping names a recording that
// is not loaded, so whether the test made that call cannot be told.
func (a *Agent) mocksByName(names []string) (map[string]*models.Mock, error) {
	out := make(map[string]*models.Mock, len(names))
	v, ok := a.clientMocks.Load(uint64(0))
	s, _ := v.(*ClientMockStorage)
	if !ok || s == nil {
		return nil, errors.New("no mocks are loaded")
	}
	want := make(map[string]bool, len(names))
	s.mu.RLock()
	for _, n := range names {
		// A mock the store refused was said as it was refused: it answers
		// nothing (refusedOf).
		if _, refused := s.refused[n]; !refused {
			want[n] = true
		}
	}
	for _, pool := range [][]*models.Mock{s.filtered, s.unfiltered} {
		for _, m := range pool {
			if m != nil && want[m.Name] {
				out[m.Name] = m
			}
		}
	}
	disk := s.diskMocks
	unfDisk := s.unfilteredDisk
	s.mu.RUnlock()
	loadFrom := func(d *proxyPkg.DiskMocks) error {
		if d == nil {
			return nil
		}
		var rest []string
		for n := range want {
			if out[n] == nil {
				rest = append(rest, n)
			}
		}
		if len(rest) == 0 {
			return nil
		}
		found, err := d.LoadByNames(rest)
		if err != nil {
			return fmt.Errorf("reading mocks %s: %w", strings.Join(rest, ", "), err)
		}
		for _, m := range found {
			if m != nil {
				out[m.Name] = m
			}
		}
		return nil
	}
	if err := loadFrom(disk); err != nil {
		return nil, err
	}
	if err := loadFrom(unfDisk); err != nil {
		return nil, err
	}
	var missing []string
	for n := range want {
		if out[n] == nil {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return nil, fmt.Errorf("its mappings file (mappings.yaml, or mappings.json) names mocks the loaded recording does not have: %s; if you edited it, correct those names, otherwise record the set again", strings.Join(missing, ", "))
	}
	return out, nil
}

// servedSince is when exact serving began serving open test id; zero when
// it does not.
func (a *Agent) servedSince(id string) time.Time { return a.servedBegin(id).at }

// servedBegin is where exact serving began serving open test id: the zero
// testBegin when it does not.
func (a *Agent) servedBegin(id string) testBegin {
	a.provenMu.Lock()
	defer a.provenMu.Unlock()
	return a.proven.servedSince[id]
}

// refusedOf is, in order, the names of names the agent's store refused that
// are test mocks: a protocol-phase mock is no test's.
func (a *Agent) refusedOf(names []string) []string {
	v, ok := a.clientMocks.Load(uint64(0))
	s, _ := v.(*ClientMockStorage)
	if !ok || s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []string
	for _, n := range names {
		if s.refused[n] {
			out = append(out, n)
		}
	}
	return out
}

// mocksFound is mocksByName for rendering only: what it cannot find is left out.
func (a *Agent) mocksFound(names []string) map[string]*models.Mock {
	m, err := a.mocksByName(names)
	if err != nil {
		return map[string]*models.Mock{}
	}
	return m
}

// noteScopeEvidence attaches ev to the window id's end closes.
func (a *Agent) noteScopeEvidence(id string, ev *models.ScopeEvidence) {
	a.scopeMu.Lock()
	defer a.scopeMu.Unlock()
	k := scopeKey{pid: 0, name: id}
	if _, open := a.workerOpen[k]; !open {
		return
	}
	if a.scopeMeta == nil {
		a.scopeMeta = make(map[scopeKey]scopeMeta)
	}
	meta := a.scopeMeta[k]
	meta.evidence = ev
	a.scopeMeta[k] = meta
}

// noteScopeSkippedReads attaches the skipped tests' reads that answered a
// test's calls to the window id's end closes (ScopeWindow.SkippedReads).
func (a *Agent) noteScopeSkippedReads(id string, reads []string) {
	a.scopeMu.Lock()
	defer a.scopeMu.Unlock()
	k := scopeKey{pid: 0, name: id}
	if _, open := a.workerOpen[k]; !open {
		return
	}
	if a.scopeMeta == nil {
		a.scopeMeta = make(map[scopeKey]scopeMeta)
	}
	meta := a.scopeMeta[k]
	meta.skippedReads = reads
	a.scopeMeta[k] = meta
}

// noteScopeReal attaches the mock.real destinations a test used to the
// window id's end closes.
func (a *Agent) noteScopeReal(id string, uses []models.RealUse) {
	a.scopeMu.Lock()
	defer a.scopeMu.Unlock()
	k := scopeKey{pid: 0, name: id}
	if _, open := a.workerOpen[k]; !open {
		return
	}
	if a.scopeMeta == nil {
		a.scopeMeta = make(map[scopeKey]scopeMeta)
	}
	meta := a.scopeMeta[k]
	meta.real = uses
	a.scopeMeta[k] = meta
}

// realTracking is implemented by a proxy that relays the run's mock.real
// destinations (design v14 §4).
type realTracking interface {
	RealTracker() *realdeps.Tracker
}

// realTracker is what the run's REAL connections did; nil for a proxy that
// relays none.
func (a *Agent) realTracker() *realdeps.Tracker {
	if a.Proxy == nil {
		return nil
	}
	p, ok := a.Proxy.(realTracking)
	if !ok {
		return nil
	}
	return p.RealTracker()
}

// abandonWindow forgets a window a failed begin opened.
func (a *Agent) abandonWindow(id string) {
	a.scopeMu.Lock()
	k := scopeKey{pid: 0, name: id}
	delete(a.workerOpen, k)
	delete(a.scopeMeta, k)
	a.closeSeqLocked(k)
	a.abandonScopeLocked(k)
	a.scopeMu.Unlock()
}

// reapOpenTest fails, before the run's windows are read, a test that was
// never ended. The windows are read only at the run's end (the CLI's read
// once the run's command has exited, the agent's own as it stops), so a test
// still open then can no longer end: its process exited, or it outlived the
// command that started it. Either way keploy cannot judge it, and it fails;
// it is never left out of the windows. A caller that goes away while it waits
// ends the read with its context's error.
func (a *Agent) reapOpenTest(ctx context.Context) error {
	if err := a.wire.lock(ctx); err != nil {
		return err
	}
	defer a.wire.unlock()
	a.provenMu.Lock()
	// The run is over: what a process still running claims or begins now
	// would never be read.
	a.proven.closed = true
	// Each open test, with the process that began it: the worker's, or the
	// run's one test process.
	type stale struct {
		id string
		c  claimant
	}
	var open []stale
	for _, inst := range a.proven.openIDs() {
		c := a.proven.claim
		if w, ok := a.proven.workers[inst]; ok {
			c = w.claimant
		}
		open = append(open, stale{id: a.proven.openOf(inst), c: c})
	}
	// Nothing more is claimed: the workers' processes are no worker's.
	workers := a.workerIDs()
	a.proven.workers = nil
	a.proven.claim = claimant{}
	a.provenMu.Unlock()
	a.endInstances(workers)
	for _, t := range open {
		why := "the test process exited while the test was open"
		if procAlive(t.c.pid, t.c.start) {
			why = fmt.Sprintf("the test was still open when keploy read the run's results: its process %d outlived the test command", t.c.pid)
		}
		a.failOpen(ctx, t.id, why)
	}
	return nil
}

// sanitizedMiss is a miss as evidence keeps it (models.UnmatchedCall.Sanitized).
func sanitizedMiss(m models.UnmatchedCall) models.UnmatchedCall { return m.Sanitized() }

// nextStepOf is a miss's next step as evidence keeps it
// (models.UnmatchedCall.Sanitized).
func nextStepOf(m models.UnmatchedCall) string { return m.SanitizedNextStep() }

// charge keeps misses drained from the proxy for the CLI's end-of-run read,
// as evidence keeps them (no value the app sent in a field a receipt or a
// log is written from), with each call and its next step whole for the
// console and the misses file alone (models.UnmatchedCall.Charged): they
// are counted, named whole in the run's summary, and by their path tag in
// its log, but no full request piles up across a run.
// test is the test whose end drained them, "" for none (the claim's read of
// the calls made before the test process started): each miss that counts
// against a test is that test's, as its evidence lists it, and says so
// (models.UnmatchedCall.ChargedTo); every other is charged to no test.
func (a *Agent) charge(misses []models.UnmatchedCall, test string) {
	if len(misses) == 0 {
		return
	}
	kept := make([]models.UnmatchedCall, len(misses))
	for i, m := range misses {
		kept[i] = a.asRecorded(m).Charged()
		if test != "" && m.CountsAgainstTest() {
			kept[i].ChargedTo = test
		}
	}
	a.provenMu.Lock()
	a.proven.charged = append(a.proven.charged, kept...)
	a.provenMu.Unlock()
}

func (a *Agent) wireClosed() bool {
	a.provenMu.Lock()
	defer a.provenMu.Unlock()
	return a.proven.closed
}

func errClosed() *models.ScopeError {
	return scopeErr(http.StatusConflict, models.ScopeErrNotInRun,
		"this keploy run's results were read: the run is over, and nothing begun now would be judged", "run the tests through keploy again")
}

// takeChargedMisses returns, once, the misses the ends drained from the proxy.
func (a *Agent) takeChargedMisses() []models.UnmatchedCall {
	a.provenMu.Lock()
	defer a.provenMu.Unlock()
	out := a.proven.charged
	a.proven.charged = nil
	return out
}

// evidenceReason is keploy's text for a failed test (design v14 §5.3). It
// names calls by method, destination and URL shape (models.PathShape), never
// by a body or a query value.
// beganAt is when the test began being served: a miss filed outside every
// test whose call was made at or after it was made as the test ended (its
// last call in flight, filed once the test stopped being served); one made
// before it, before the test began, an extra call of another test's
// included. skippedOf is, in a replay, the skipped test that lists each read
// the replay's gate skips (SetScopeSkippedReads): an extra call's line names
// the test of each that answered the call (extraCallText). set's flags name
// the replayed set in each command it names (keploy mock quarantine, keploy
// mock derive --remove), so the command acts on the set that failed
// (SetScopeSkips); none, and they carry no flags. A set of Keploy Cloud's
// recordings is told no remove command (authoredFix). Each command ends its
// line, after the sentence that introduces it, so no punctuation of the
// text touches its last word: pasted as printed, a shell reads every flag
// value as the set's, not with a period or a semicolon on it.
func evidenceReason(id string, ev *models.ScopeEvidence, mocks map[string]*models.Mock, beganAt time.Time, skippedOf map[string]string, set scopeSet) string {
	var what []string
	for _, c := range ev.Incomplete {
		what = append(what, "keploy could not capture a connection to "+c.Destination+" ("+c.Why+")")
	}
	// A miss whose call was made before the test began being served is no
	// call of the test's, whatever kind it was filed with: one another test
	// made, still in flight as that test ended, filed once this one began.
	before := func(m models.UnmatchedCall) bool {
		return !beganAt.IsZero() && !m.At.IsZero() && m.At.Before(beganAt)
	}
	// One call made more often than recorded is said once: how often the
	// test made it, and how often it was recorded; and, of the calls no
	// recording of its own answered, which reads of skipped tests answered
	// (models.UnmatchedCall.SkippedReads). Each of its misses names those
	// that answered before it: the line names every one.
	extra := map[string]int{}
	skippedBy := map[string][]string{}
	for _, m := range ev.Misses {
		if m.Kind == models.MissExtraCall && !before(m) {
			call := missText(m)
			extra[call]++
			for _, n := range m.SkippedReads {
				if !slices.Contains(skippedBy[call], n) {
					skippedBy[call] = append(skippedBy[call], n)
				}
			}
		}
	}
	for _, m := range ev.Misses {
		if before(m) {
			// Where it was made is not known: a miss is filed by the view
			// served when it is filed, which may be after its own test.
			what = append(what, missText(m)+", made before this one began, had no recorded answer"+missWhyText(m, skippedOf))
			continue
		}
		switch m.Kind {
		case models.MissExtraCall:
			call := missText(m)
			if n, ok := extra[call]; ok {
				what = append(what, extraCallText(call, m.Recorded, n, skippedBy[call], skippedOf))
				delete(extra, call)
			}
		case models.MissOutsideTest:
			if !beganAt.IsZero() && !m.At.IsZero() {
				what = append(what, missText(m)+", made as this test ended, had no recorded answer"+missWhyText(m, skippedOf))
				continue
			}
			what = append(what, missText(m)+", made outside every test before this one began, had no recorded answer"+missWhyText(m, skippedOf))
		default:
			what = append(what, missText(m)+" had no recorded answer"+missWhyText(m, skippedOf))
		}
	}
	unmade := append([]string(nil), ev.Unconsumed...)
	sort.Strings(unmade)
	// An authored mock (keploy mock derive or generate) is no recording: a
	// record keeps it, so a re-record never clears it. It is named as
	// authored, with its author's reason, and its remedy is the command
	// that takes it out (authoredFix).
	var authored []string
	for _, n := range unmade {
		m := mocks[n]
		if !m.IsAuthored() {
			what = append(what, "recorded call "+mockText(n, m)+" was never made")
			continue
		}
		authored = append(authored, n)
		line := "authored call " + mockText(n, m) + " was never made"
		if a := m.Spec.Authored; a != nil && a.Reason != "" {
			line += " (" + strconv.Quote(strings.Join(strings.Fields(a.Reason), " ")) + ")"
		}
		what = append(what, line)
	}
	if t := ev.CaptureIncomplete.Text(); t != "" {
		if len(what) == 0 {
			// Failed only for what keploy could not capture: re-recording
			// or quarantining the test would hide keploy's own loss, so
			// neither is offered; the loss's text says what was lost and
			// why.
			return "keploy: " + t + "."
		}
		// First: it says why the rest of the evidence may be short.
		what = append([]string{t}, what...)
	}
	const most = 5
	if len(what) > most {
		what = append(what[:most], fmt.Sprintf("and %d more", len(what)-most))
	}
	if len(ev.Misses) == 0 && len(ev.Unconsumed) == 0 {
		// Only connections keploy could not capture: each says what to
		// change, and nothing the test did needs re-recording or quarantine.
		return "keploy: " + strings.Join(what, "; ") + "."
	}
	head := "keploy: " + strings.Join(what, "; ") + "."
	if whys := missWhys(ev.Misses, before, most); len(whys) > 0 {
		// The full round's reasons, one line each, before what to do: they
		// are what tells an intended change from a flaky one.
		head += "\n" + strings.Join(whys, "\n") + "\n"
	} else {
		head += " "
	}
	flags := quoteFlags(set.flags)
	quarantine := fmt.Sprintf("If it is flaky, not broken: keploy mock quarantine %s --reason \"<why>\"%s", shellQuote(id), flags)
	if len(ev.Misses) == 0 && len(authored) == len(ev.Unconsumed) {
		// Only authored mocks were left unmade: a re-record keeps them.
		return RunnableText(head + authoredFix(id, authored, flags, set.cloud) + "\n" + quarantine)
	}
	fix := ""
	if len(authored) > 0 {
		fix = authoredFix(id, authored, flags, set.cloud) + "\n"
	}
	return RunnableText(fmt.Sprintf("%sIf this is an intended change, re-record it: keploy mock record -c \"<your command, selecting %s>\"\n%s%s",
		head, id, fix, quarantine))
}

// authoredFix is what a test (id) that never called its authored mocks
// (names) is told: a re-record keeps them, the command that takes each out,
// with the set's flags (quoteFlags), each on a line of its own, and that a
// call the test now makes differently is authored again. A set of Keploy
// Cloud's recordings (cloud) is told no command: keploy mock derive refuses
// them, so it is told why, and its quarantine line is what it can run.
func authoredFix(id string, names []string, flags string, cloud bool) string {
	if cloud {
		return "A re-record keeps an authored mock, and keploy mock derive takes one out only of a set on disk, not of Keploy Cloud's recordings."
	}
	cmds := make([]string, 0, len(names))
	for _, n := range names {
		cmds = append(cmds, "keploy mock derive --remove "+shellQuote(id+"/"+n)+flags)
	}
	return "A re-record keeps an authored mock. If the test no longer makes its call, remove it:\n" + strings.Join(cmds, "\n") +
		"\nIf the call changed, derive or generate it again into this test."
}

// missWhys are, for a failed test's reason, why its calls missed, in the
// words of record's full round, where a miss has a Reason: the learn step's
// reason, or, for a call whose view went before keploy diagnosed it
// (models.MissViewReplaced), its next steps, which end with the line that
// says which test ended or began, or that another view was served between
// tests. One line per call, "<call> missed (<reason>): <next step>", each
// said once, at most most of them and a count of the rest. A miss made before
// the test began is no call of the test's (before), and is not explained
// here. The next step is evidence's (nextStepOf): no value of the call.
func missWhys(misses []models.UnmatchedCall, before func(models.UnmatchedCall) bool, most int) []string {
	var out []string
	seen := map[string]bool{}
	more := 0
	for _, m := range misses {
		if m.Reason == "" || before(m) {
			continue
		}
		line := missText(m) + " missed (" + m.Reason + ")"
		if next := strings.TrimSpace(m.NextSteps); next != "" {
			line += ": " + next
		}
		if seen[line] {
			continue
		}
		seen[line] = true
		if len(out) == most {
			more++
			continue
		}
		out = append(out, line)
	}
	if more > 0 {
		out = append(out, fmt.Sprintf("and %d more call(s) missed for a reason keploy record's full round gave", more))
	}
	return out
}

// quoteFlags is flags as a command's trailing words, each quoted for a
// shell and led by a space; "" for none.
func quoteFlags(flags []string) string {
	var b strings.Builder
	for _, f := range flags {
		b.WriteString(" " + shellQuote(f))
	}
	return b.String()
}

// shellQuote quotes s for a POSIX shell unless it is made of characters a
// shell reads as one plain word.
func shellQuote(s string) string {
	plain := s != "" && !strings.ContainsFunc(s, func(r rune) bool {
		return !(r == '/' || r == ':' || r == '.' || r == '_' || r == '-' || r == '+' || r == '=' || r == ',' || r == '@' ||
			(r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9'))
	})
	if plain {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// extraCallText says one call a test made more often than it recorded: how
// often it made it and how often it recorded it ("GET /x to h was called 3
// times, recorded 2"). When reads of tests the replay's gate skips answered
// it too (skipped, by name), it counts every call the test made: those its
// own recordings answered, those each skipped test's reads answered, named
// with that test (skippedOf: "a skipped test's" for one it does not know),
// and the extra calls nothing answered: "GET /x to h was called 3 times: 1
// recorded, 1 answered by o::TestCRUD's read mock-1 (that test is skipped),
// 1 extra".
func extraCallText(call string, recorded, extra int, skipped []string, skippedOf map[string]string) string {
	if len(skipped) == 0 {
		return fmt.Sprintf("%s was called %d times, recorded %d", call, recorded+extra, recorded)
	}
	var tests []string
	byTest := map[string][]string{}
	for _, n := range skipped {
		t := skippedOf[n]
		if _, ok := byTest[t]; !ok {
			tests = append(tests, t)
		}
		byTest[t] = append(byTest[t], n)
	}
	parts := []string{fmt.Sprintf("%d recorded", recorded)}
	for _, t := range tests {
		names := byTest[t]
		reads := "read"
		if len(names) > 1 {
			reads = "reads"
		}
		if t == "" {
			parts = append(parts, fmt.Sprintf("%d answered by a skipped test's %s %s", len(names), reads, strings.Join(names, ", ")))
			continue
		}
		parts = append(parts, fmt.Sprintf("%d answered by %s's %s %s (that test is skipped)", len(names), t, reads, strings.Join(names, ", ")))
	}
	parts = append(parts, fmt.Sprintf("%d extra", extra))
	return fmt.Sprintf("%s was called %d times: %s", call, recorded+len(skipped)+extra, strings.Join(parts, ", "))
}

// missText names a miss: an HTTP or gRPC call by its method and target
// shape (models.MissShape); any other protocol by itself and its destination
// only, as one line of the reason (a SQL statement's shape is in the
// evidence).
func missText(m models.UnmatchedCall) string {
	proto := strings.TrimSpace(m.Protocol)
	s := "a call"
	if proto != "" {
		s = "a " + proto + " call"
	}
	if models.IsPathProtocol(proto) {
		if shape := models.MissShape(m); shape != "" {
			s = shape
		}
	}
	if m.Destination != "" {
		s += " to " + m.Destination
		if m.LiveDestination != "" {
			s += " (live " + m.LiveDestination + ")"
		}
	}
	return s
}

// missWhyText is what a reason says after a miss's call: the fields it
// differs in (missDiffersText), and, for a call one past a skipped test's
// read that already answered one (models.RepeatNote.SkippedRead), that
// read, by the skipped test skippedOf names for it (SetScopeSkippedReads).
// keploy mock replay moves such a read to the worker scope for the replay,
// where it answers as many calls as its test recorded it: the call past
// that is the test's own miss, and the line says which read it is past.
func missWhyText(m models.UnmatchedCall, skippedOf map[string]string) string {
	t := missDiffersText(m)
	if m.Repeat == nil || !m.Repeat.SkippedRead {
		return t
	}
	read := "a skipped test's read " + m.Repeat.Mock
	if test := skippedOf[m.Repeat.Mock]; test != "" {
		read = test + "'s read " + m.Repeat.Mock + " (that test is skipped)"
	}
	return t + ": it is one call past " + read + ", which answers as many calls as that test recorded and already answered one at this replay"
}

// missDiffersText is what a reason says of the fields m differs in
// (differsText), with why a replay refused each it refused for a reason of
// its own (models.UnmatchedCall.FieldReasons: a learned read of the
// application's clock the call does not carry): " (body.since differs:
// body.since was learned as ...)", a few of them and how many more
// (models.NamedWhys). Neither names a value.
func missDiffersText(m models.UnmatchedCall) string {
	t := differsText(models.FieldShapes(m.Differs))
	var whys []string
	for _, r := range models.FieldReasonShapes(m.FieldReasons) {
		whys = append(whys, r.Why)
	}
	whys = models.NamedWhys(whys)
	switch {
	case len(whys) == 0:
		return t
	case t == "":
		return " (" + strings.Join(whys, "; ") + ")"
	}
	return strings.TrimSuffix(t, ")") + ": " + strings.Join(whys, "; ") + ")"
}

// differsText names, for a miss's reason, the fields in which the call
// differed from its closest recording: " (body.amount differs)", " (host and
// header.accept differ)", " (a, b, c and 2 more differ)"; "" for none.
func differsText(fields []string) string {
	const most = 3
	switch n := len(fields); {
	case n == 0:
		return ""
	case n == 1:
		return " (" + fields[0] + " differs)"
	case n <= most:
		return " (" + strings.Join(fields[:n-1], ", ") + " and " + fields[n-1] + " differ)"
	default:
		return fmt.Sprintf(" (%s and %d more differ)", strings.Join(fields[:most], ", "), n-most)
	}
}

func mockText(name string, m *models.Mock) string {
	if m == nil {
		return name
	}
	if (m.Kind == models.HTTP || m.Kind == models.HTTPFault) && m.Spec.HTTPReq != nil {
		return fmt.Sprintf("%s %s (%s)", m.Spec.HTTPReq.Method, models.MockURLShape(m), name)
	}
	if (m.Kind == models.HTTP2 || m.Kind == models.HTTP2Fault) && m.Spec.HTTP2Req != nil {
		return fmt.Sprintf("HTTP/2 %s %s (%s)", m.Spec.HTTP2Req.Method, models.MockURLShape(m), name)
	}
	if (m.Kind == models.GRPC_EXPORT || m.Kind == models.GRPCFault) && m.Spec.GRPCReq != nil {
		if path := m.Spec.GRPCReq.Headers.PseudoHeaders[":path"]; path != "" {
			return fmt.Sprintf("gRPC %s (%s)", path, name)
		}
	}
	return fmt.Sprintf("%s mock %s", m.Kind, name)
}
