package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	coreAgent "go.keploy.io/server/v3/pkg/agent"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	syncMock "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.keploy.io/server/v3/pkg/agent/starts"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// The scope API lets a user's own test runner mark per-test boundaries so
// Keploy can attribute captured mocks to a test (record) and serve only that
// test's mocks (replay). A pytest fixture / go-test helper / jest hook / curl
// script calls, using the KEPLOY_MOCK_AGENT URL Keploy exports into the wrapped
// command:
//
//	POST {url}/agent/scope/begin  {"name":"<test>"}
//	POST {url}/agent/scope/end    {"name":"<test>"}
//
// The control plane is authenticated, so both calls must carry the token Keploy
// exports next to the URL:
//
//	Authorization: Bearer $KEPLOY_MOCK_AGENT_TOKEN
//
// Treat it as absent-able: a runner driven by an older Keploy will not see the
// variable, and an agent started without a token accepts either way. Send the
// header when the variable is set and omit it when it is not.
//
// A harness that knows the test's verdict sends it with the end, so a replay
// can tell the tests that pass with every dependency mocked from the rest:
//
//	POST {url}/agent/scope/end    {"name":"<test>","outcome":"passed|failed|skipped"}
//
// A replay may run only some tests (see SetScopeGate). The begin of a test it
// gated out is answered {"status":"ok","action":"skip","reason":"..."}; the
// harness then skips the test and sends no end for it, or an end whose
// outcome is skipped, which is answered ok. Only a harness that says it can
// skip is told to:
//
//	POST {url}/agent/scope/begin  {"name":"<test>","canSkip":true}
//
// Any other answer is {"status":"ok"}: run the test.
//
// Scoping is entirely optional: with no scope calls the set records/replays
// suite-level, which is still correct.

// scopeKey identifies an open record-mode scope by (reporting worker PID, test
// name). Keying by BOTH — not PID alone — keeps two things correct at once:
// parallel workers don't collide (distinct PIDs), and a single worker's nested
// or overlapping named scopes (or the legacy pid==0 path) don't clobber each
// other the way a PID-only key would.
type scopeKey struct {
	pid  uint32
	name string
}

// BeginScope opens a per-test scope. In record mode it stamps the begin time so
// captured mocks can later be bucketed to this test. In test mode it restricts
// the served pool to this test's mocks when the CLI supplied a mapping table.
//
// pid is the calling worker's PID (ScopeReq.Pid). When > 0 the scope is keyed to
// that worker, so two workers never overwrite one served view. A replay
// narrows by it only with the suite mark or an app-start mark: every connection's
// view is then resolved from the app starts on every read, and a connection
// of no test process is served the one open test's mocks, or refused while
// more than one test is open (starts.Unattributed). Without the marks a
// replay refuses a begin with a pid (pidCannotScope), which would narrow only
// the connections opened while a test is open. pid == 0 falls back to the
// single global scope, which narrows every connection (sequential runs, a
// shared app, and the suite-level default).
func (a *Agent) BeginScopeAt(ctx context.Context, name string, pid int, at time.Time) error {
	if err := a.beginScopeAt(ctx, name, pid, at, nil); err != nil {
		return err
	}
	// The run's place reaches the test's window once its pool is in.
	a.reachRunTest(name, true)
	return nil
}

// beginScopeAt is BeginScopeAt, calling onClock (when not nil) once the
// test's begin has moved the app's clock to when the test began in its
// recording and before the test's view is installed: the proven wire opens
// the test's capture window there (ProvenBegin), so the learn tracker begins
// the test on the clock the test's calls read. A begin whose clock cannot be
// moved fails before it calls onClock.
func (a *Agent) beginScopeAt(ctx context.Context, name string, pid int, at time.Time, onClock func()) error {
	if name == "" {
		return nil
	}
	if a.config != nil && a.config.Agent.Mode == models.MODE_TEST {
		if a.pidCannotScope(name, pid) {
			// The test fails, and the replay with it, whatever its harness
			// does with the refusal. A harness that runs it anyway is refused
			// every call of the worker's that keploy can tell (RefuseWorker)
			// until the test's end, which clears it (restorePool). Only with
			// the switch off, where no begin moves the clock (testClock), so
			// there is nothing to give back.
			err := fmt.Errorf("%s began with the pid %d: %w.\n%s", name, pid, ErrPidBeginWithoutMarks, PidBeginRemedy)
			a.noteScopeFailed(name, pid, at, err)
			a.RefuseWorker(uint32(pid), err.Error())
			return err
		}
		took, lost, err := a.beginTestClock(ctx, name, pid)
		if lost.key.name != "" {
			a.failLostScope(ctx, lost, at)
		}
		if err != nil {
			// The test fails whatever its harness does with the refusal: it
			// cannot run on its recording's clock.
			err = fmt.Errorf("keploy could not move the clock to when %s began in its recording: %w", name, err)
			a.noteScopeFailed(name, pid, at, err)
			return err
		}
		if onClock != nil {
			onClock()
		}
		a.openWindow(name, pid, at)
		// Under the proven switch a test is the scope of the variables
		// keploy mock replay binds: each test begins with none bound. The
		// proven wire refuses a begin while a test is open (ProvenBegin), so
		// one test is one scope, and the agent keeps one table. The scope
		// begins once the test's pool is in, at each return of a begin that
		// succeeded, so a call checked against the previous pool binds
		// nothing in it; a begin that fails narrowed nothing and begins none.
		beginVariables := func() {
			if !a.isSuiteScope(name, pid) {
				a.noteTestBegun()
			}
			if provenswitch.On() {
				a.ResetVariables()
			}
		}
		if pid >= 0 && provenswitch.On() {
			// Under the proven switch, serve the test through exact serving
			// (exact_proven.go): one with no mapping, or none in it, owns none,
			// so any data-plane call it makes is a miss unless served by exact
			// background. With KEPLOY_PROVEN unset, test-own serving always
			// stays on the legacy stageScope path below while background passes
			// alone use ServeExactBackground.
			if err := a.serveTestExactly(ctx, name); err != nil {
				return a.refuseBegin(ctx, name, pid, at, took, err)
			}
			if !a.isSuiteScope(name, pid) {
				a.noteTestBegun()
			}
			return nil
		}
		a.scopeMu.Lock()
		names, ok := a.scopeTable[name]
		a.scopeMu.Unlock()
		var params models.MockFilterParams
		// asScope: the begin is staged as a test window of its mapping
		// (stageScope), not through params.
		asScope := false
		switch {
		case pid == 0 && ok && len(names) == 0 && !provenswitch.On():
			// Recorded with no call, with the switch off: a test window over
			// no per-test mock of its own (stageScope), so a call it makes is
			// answered by the reusable tier or misses, never by another
			// test's recording.
			a.logger.Debug("scope begin: a test recorded with no call is served the reusable tier only, in a test window", zap.String("test", name))
			asScope = true
		case !ok || len(names) == 0:
			// No per-test mapping for this test — leave the whole pool armed.
			beginVariables()
			return nil
		case pid > 0:
			// Narrow ONLY this worker's served view, keyed by its PID, so two
			// workers never overwrite one shared filter. Only a run with the
			// marks reaches here (pidCannotScope): there a process the worker
			// did not start (a shared app server) is served the one open
			// test's mocks, or refused while more than one test is open
			// (proxy scopedFor, starts.Unattributed), never the whole pool.
			a.logger.Debug("scope begin: worker-scoped pool", zap.String("test", name), zap.Int("worker", pid), zap.Int("mocks", len(names)))
			a.SetWorkerScope(uint32(pid), names)
			beginVariables()
			return nil
		case !provenswitch.On():
			// No worker PID reported, with the switch off: restrict the
			// single global pool to the test, in a test window of its own
			// (stageScope).
			a.logger.Debug("scope begin: restricting served pool to test, in a test window", zap.String("test", name), zap.Int("mocks", len(names)))
			asScope = true
		default:
			// Only a negative pid under the switch, which the proven wire
			// refuses (oldWireFields), so only an in-process caller passes one:
			// any other pid under the switch was served exactly above, and with
			// the switch off case !provenswitch.On() staged it. Restrict the
			// single global pool, the pre-Design-A behavior.
			a.logger.Debug("scope begin: restricting served pool to test", zap.String("test", name), zap.Int("mocks", len(names)))
			params = models.MockFilterParams{
				MockMapping:     names,
				UseMappingBased: true,
				AfterTime:       models.BaseTime,
				BeforeTime:      time.Now(),
			}
		}
		stage := func() error { return a.UpdateMockParams(ctx, params) }
		if asScope {
			stage = func() error { return a.stageScopeForTest(ctx, name, names, true) }
		}
		if err := stage(); err != nil {
			return a.refuseBegin(ctx, name, pid, at, took, err)
		}
		beginVariables()
		return nil
	}

	if onClock != nil {
		onClock()
	}
	a.openWindow(name, pid, at)
	a.logger.Debug("scope begin (record)", zap.String("test", name), zap.Int("worker", pid))
	return nil
}

// ErrPidBeginWithoutMarks refuses a replayed test that begins with a worker
// pid in a run with neither the suite mark nor an app-start mark (pidCannotScope). The
// refusal names the test and its pid, then PidBeginRemedy.
var ErrPidBeginWithoutMarks = errors.New("keploy narrows a test to its own mocks by the pid of its test process only in a run recorded with the suite mark or an app-start mark: without one, a connection the app opened before the test began (its database pool at boot, or one opened between two tests) is served every test's mocks, so the test could pass on another test's recording")

// PidBeginRemedy is the two ways out of ErrPidBeginWithoutMarks, one line
// each: the marks, which keep the pid, or no pid and one test at a time.
const PidBeginRemedy = "Either add the suite mark, at record and at replay: begin a scope with \"suite\": true and the pid before the first test and end it after the last; when the tests start the app, also POST /agent/app/start {\"pid\": <the app's pid>} each time they do.\n" +
	"Or send the begin without a pid, and run the tests one at a time: keploy then narrows every connection to the open test."

// pidCannotScope is whether a replayed test that begins with pid would be
// served another test's mocks: it begins with a worker pid, in a run whose
// replay has a mapping for it, with neither the suite mark nor an app-start mark
// (starts.Default.Active).
//
// A pid begin narrows only the connections the proxy wraps for the worker's
// process tree (proxy scopedFor), and the proxy wraps a connection only when
// it opens while a test of the worker is open. A connection opened before
// that keeps the bare manager, which a pid begin never narrows; wrapping
// every connection instead would split, per connection, the state parsers
// keep per store (enterprise Redis, Memcached, Couchbase, HBase cursors) in
// every run, those that begin without a pid included. With the marks, every
// connection's view is resolved from the app starts on every read, whenever
// it opened. Under the proven switch every connection reads the manager's
// exact view, which a begin with any pid serves exactly the test's own
// mocks, so nothing is refused there. A test with no mapping is served the
// whole pool with a pid or without one, so its begin is not refused.
func (a *Agent) pidCannotScope(name string, pid int) bool {
	if pid <= 0 || provenswitch.On() || starts.Default.Active() {
		return false
	}
	a.scopeMu.Lock()
	_, mapped := a.scopeTable[name]
	a.scopeMu.Unlock()
	return mapped
}

// refuseBegin fails a replayed test's begin with err, after its window
// opened. A test that took the clock gives it back now, and is failed
// whatever its harness does with the refusal (an end it sends closes
// nothing), as a test refused the clock is.
func (a *Agent) refuseBegin(ctx context.Context, name string, pid int, at time.Time, took bool, err error) error {
	if !took {
		return err
	}
	a.withdrawWindow(name, pid)
	a.noteScopeFailed(name, pid, at, err)
	return errors.Join(err, a.endTestClock(ctx, name, pid))
}

// openWindow remembers when a test said it started, in either mode, so a client can read the windows later.
func (a *Agent) openWindow(name string, pid int, at time.Time) {
	k := scopeKey{pid: uint32(pid), name: name}
	var proc string
	if pid > 0 && a.config != nil && a.config.Agent.Mode == models.MODE_TEST && provenswitch.On() {
		// Which process opened it, so a lost worker's tests are told from a
		// new process's on its pid (failLostScope).
		proc = procStartTime(pid)
	}
	start := boundaryTime(at)
	a.scopeMu.Lock()
	if a.workerOpen == nil {
		a.workerOpen = make(map[scopeKey]time.Time)
	}
	a.workerOpen[k] = start
	a.openSeqLocked(k)
	a.recordScopeLocked(k, start)
	if proc != "" {
		if a.openProc == nil {
			a.openProc = make(map[scopeKey]string)
		}
		a.openProc[k] = proc
	} else {
		delete(a.openProc, k)
	}
	a.scopeMu.Unlock()
	if e, ok := a.Proxy.(coreAgent.StartupPhaseEnder); ok {
		e.EndStartupPhase()
	}
}

// failLostScope records failed a test that held the run's clock and whose
// worker exited before its end came (beginTestClock), and every other test
// that worker still had open (its subtests, a suite; not those of a new
// process on its pid): their windows close at at, the next test's begin,
// with no outcome of their harness's, since no end will ever come. The pool
// each of them narrowed is given back.
func (a *Agent) failLostScope(ctx context.Context, lost lostScope, at time.Time) {
	k := lost.key
	a.scopeMu.Lock()
	var open []scopeKey
	for o := range a.workerOpen {
		if o == k || (k.pid != 0 && o.pid == k.pid && a.openProc[o] == lost.start) {
			open = append(open, o)
		}
	}
	if a.scopeMeta == nil {
		a.scopeMeta = make(map[scopeKey]scopeMeta)
	}
	for _, o := range open {
		meta := a.scopeMeta[o]
		meta.outcome = models.ScopeOutcomeFailed
		a.scopeMeta[o] = meta
	}
	a.scopeMu.Unlock()
	for _, o := range open {
		a.closeWindow(o.name, int(o.pid), at)
		// A worker pid's scope is no test worker's (scopeInstance): the
		// wire sends a pid only with the switch off, and an in-process
		// caller's is served on the run's manager.
		if err := a.restorePool(ctx, o.name, int(o.pid), 0); err != nil {
			a.logger.Debug("could not give back the pool of a test whose worker exited", zap.String("test", o.name), zap.Error(err))
		}
	}
	if len(open) == 0 {
		a.noteScopeFailed(k.name, int(k.pid), at, nil)
	}
}

// withdrawWindow forgets a started test's window: the test failed at its
// begin, and its end must not record it as having run.
func (a *Agent) withdrawWindow(name string, pid int) {
	k := scopeKey{pid: uint32(pid), name: name}
	a.scopeMu.Lock()
	delete(a.workerOpen, k)
	delete(a.openProc, k)
	delete(a.scopeMeta, k)
	a.closeSeqLocked(k)
	a.abandonScopeLocked(k)
	a.scopeMu.Unlock()
}

// openSeqLocked gives the window k opens now an id and tells the proxy it is
// open, when the proxy can say what answered in it
// (coreAgent.TestWindowNoter): every mock it serves until the window closes
// answered in it. A window k still held is closed first: its begin was
// replaced. Caller holds scopeMu.
func (a *Agent) openSeqLocked(k scopeKey) {
	a.closeSeqLocked(k)
	n, ok := a.Proxy.(coreAgent.TestWindowNoter)
	if !ok {
		return
	}
	a.lastSeq++
	if a.openSeq == nil {
		a.openSeq = make(map[scopeKey]uint64)
	}
	a.openSeq[k] = a.lastSeq
	n.OpenTestWindow(a.lastSeq)
}

// closeSeqLocked tells the proxy k's window is closed and returns its id, 0
// when it had none. Caller holds scopeMu.
func (a *Agent) closeSeqLocked(k scopeKey) uint64 {
	seq, ok := a.openSeq[k]
	if !ok {
		return 0
	}
	delete(a.openSeq, k)
	if n, ok := a.Proxy.(coreAgent.TestWindowNoter); ok {
		n.CloseTestWindow(seq)
	}
	return seq
}

// recordScopeLocked opens, in a recording under the proven switch, the test
// scope of the window k opened at start on the recording's mock manager
// (syncMock.TestScope): keploy mock record's tests make calls and answer
// none of keploy's, so no recorder opens a window for them, and without it
// a recorder that asks what test a call was made in (the Generic recorder's
// preambleHold) is told none, and states a connection made wholly inside a
// test its preamble, served to every test. A window k already had leaves
// its scope abandoned: its begin was replaced. Nothing with the switch off,
// or in a replay. Caller holds scopeMu.
func (a *Agent) recordScopeLocked(k scopeKey, start time.Time) {
	a.abandonScopeLocked(k)
	if !provenswitch.On() || (a.config != nil && a.config.Agent.Mode == models.MODE_TEST) {
		return
	}
	mgr := a.spanMgr
	if mgr == nil {
		mgr = syncMock.Get()
	}
	s := mgr.BeginTestScope(start)
	if s == nil {
		return
	}
	if a.openScopes == nil {
		a.openScopes = make(map[scopeKey]*syncMock.TestScope)
	}
	a.openScopes[k] = s
}

// abandonScopeLocked takes k's test scope, if it has one, out of the open
// ones with no span noted: its window is no test's. Caller holds scopeMu.
func (a *Agent) abandonScopeLocked(k scopeKey) {
	if s, ok := a.openScopes[k]; ok {
		s.Abandon()
		delete(a.openScopes, k)
	}
}

// closeWindow turns a started test into a window once it says it ended, and
// reports whether there was one to close.
func (a *Agent) closeWindow(name string, pid int, at time.Time) bool {
	a.scopeMu.Lock()
	k := scopeKey{pid: uint32(pid), name: name}
	start, ok := a.workerOpen[k]
	if ok {
		end := boundaryTime(at)
		delete(a.workerOpen, k)
		delete(a.openProc, k)
		seq := a.closeSeqLocked(k)
		// Its span is the window's.
		a.openScopes[k].End(end)
		delete(a.openScopes, k)
		meta := a.scopeMeta[k]
		ev := meta.evidence
		if len(meta.unread) > 0 {
			ev = withUnread(ev, meta.unread)
		}
		// A replay's givens end with their test (ProvenGive): only a
		// record's window keeps them, for the test's mapping.
		if a.replaying() {
			meta.given = nil
		}
		a.scopeWindows = append(a.scopeWindows, models.ScopeWindow{Name: name, Start: start, End: end, PID: uint32(pid), Seq: seq, Dir: meta.dir, Suite: meta.suite, Outcome: meta.outcome, Random: meta.random, Seed: meta.seed, Evidence: ev, Real: meta.real, Given: meta.given, SkippedReads: meta.skippedReads, Instance: meta.instance})
		delete(a.scopeMeta, k)
	}
	a.scopeMu.Unlock()
	return ok
}

// BeginScope is BeginScopeAt stamped with the agent's clock.
func (a *Agent) BeginScope(ctx context.Context, name string, pid int) error {
	return a.BeginScopeAt(ctx, name, pid, time.Time{})
}

// EndScope closes a per-test scope. In record mode it records the [begin, now]
// window (tagged with the worker PID) for later correlation. In test mode it
// restores this worker's whole-pool view so a call made between tests still
// matches; with no worker PID and the switch off, the whole pool less what
// tests consumed (stageScope).
func (a *Agent) EndScopeAt(ctx context.Context, name string, pid int, at time.Time) error {
	if name == "" {
		return nil
	}
	if a.config != nil && a.config.Agent.Mode == models.MODE_TEST {
		a.noteEndOfGated(name, pid, a.takeGatedOutcome(name, pid))
		// The test worker whose pool the end serves again, read before
		// the window that names it closes.
		worker := a.scopeInstance(name)
		closed := a.closeWindow(name, pid, at)
		// Under the switch, only the end of a begin that opened a window gives
		// the pool back: a test keploy refused or withdrew at its begin, or an
		// end sent twice, narrowed nothing, and giving the pool back would
		// widen the view of the test that holds the clock. The pool is
		// restored before the clock moves back, so a clock that cannot move
		// leaves no test's view narrowed. endTestClock moves only the clock
		// this test holds, or its own move still in force.
		var err error
		if closed || !provenswitch.On() {
			err = a.restorePool(ctx, name, pid, worker)
		}
		// The test has ended: the run's place reaches its end, the pool
		// restored or not.
		a.reachRunTest(name, false)
		if cerr := a.endTestClock(ctx, name, pid); cerr != nil {
			err = errors.Join(err, fmt.Errorf("keploy could not move the clock back after %s: %w", name, cerr))
		}
		return err
	}

	a.closeWindow(name, pid, at)
	a.logger.Debug("scope end (record)", zap.String("test", name), zap.Int("worker", pid))
	return nil
}

// restorePool gives a worker, or the whole run, back the whole pool after a
// test whose mapping narrowed it (the whole run, with the switch off, less
// what tests consumed: stageScope); under the proven wire, the current key's
// pool slice after any test: of the test worker that ran it (worker), 0 in
// the run of one test process.
func (a *Agent) restorePool(ctx context.Context, name string, pid int, worker uint32) error {
	a.scopeMu.Lock()
	_, scoped := a.scopeTable[name]
	a.scopeMu.Unlock()
	// Exact serving narrowed even a test without a mapping entry, with a
	// worker pid or without one (beginScopeAt), under KEPLOY_PROVEN=1 only.
	exact := pid >= 0 && provenswitch.On()
	if !scoped && !exact {
		return nil
	}
	if exact {
		// Between tests the proven wire serves the current key's pool
		// slice (exact_proven.go), of the worker that ran the test.
		a.logger.Debug("scope end: serving the pool slice of the current key", zap.String("test", name))
		return a.servePoolExactly(ctx, worker)
	}
	if pid > 0 {
		a.logger.Debug("scope end: clearing worker scope", zap.String("test", name), zap.Int("worker", pid))
		a.ClearWorkerScope(uint32(pid))
		return nil
	}
	a.logger.Debug("scope end: restoring whole pool", zap.String("test", name))
	if !provenswitch.On() {
		// Closes the test window the begin opened, with the mocks tests
		// consumed left out (stageScope).
		return a.stageScope(ctx, nil, false)
	}
	// Only a negative pid under the switch, from an in-process caller,
	// reaches here: any other pid under the switch served its pool slice
	// exactly above.
	return a.UpdateMockParams(ctx, models.MockFilterParams{
		AfterTime:  models.BaseTime,
		BeforeTime: time.Now(),
	})
}

// EndScope is EndScopeAt stamped with the agent's clock.
func (a *Agent) EndScope(ctx context.Context, name string, pid int) error {
	return a.EndScopeAt(ctx, name, pid, time.Time{})
}

// boundaryTime is the runner's time when it gave one, else now.
func boundaryTime(at time.Time) time.Time {
	if at.IsZero() {
		return time.Now()
	}
	return at
}

// GetScopeWindows returns the per-test windows collected so far this
// session. A read at the run's end is FinalScopeWindows.
func (a *Agent) GetScopeWindows(ctx context.Context) ([]models.ScopeWindow, error) {
	return a.scopeWindowsNow(), nil
}

// FinalScopeWindows is the run's last read of its windows, once its command
// has exited: under the proven wire a test still open is failed and closed
// (so its window is among these), and the wire is closed, as nothing begun
// now would be read.
func (a *Agent) FinalScopeWindows(ctx context.Context) ([]models.ScopeWindow, error) {
	if err := a.reapOpenTest(ctx); err != nil {
		return nil, err
	}
	return a.scopeWindowsNow(), nil
}

func (a *Agent) scopeWindowsNow() []models.ScopeWindow {
	// Read before scopeMu: provenMu is never held while taking it.
	claims := a.claimWindows()
	a.scopeMu.Lock()
	defer a.scopeMu.Unlock()
	out := make([]models.ScopeWindow, len(a.scopeWindows), len(a.scopeWindows)+len(claims))
	copy(out, a.scopeWindows)
	out = append(out, claims...)
	for _, s := range starts.Default.List() {
		out = append(out, models.ScopeWindow{Name: s.Key, Start: s.First, End: s.First, Ready: s.Ready, PID: s.Root, Dir: s.Dir, App: true, Port: s.Port, Program: s.Program, Place: s.Place, N: s.N, Ref: s.Ref, Worker: s.Worker})
	}
	return out
}

// SetScopeTable installs the replay-time per-test name→mock-names table the CLI
// read from mappings.yaml.
func (a *Agent) SetScopeTable(_ context.Context, table map[string][]string) error {
	a.scopeMu.Lock()
	a.scopeTable = table
	a.scopeMu.Unlock()

	// Push the union of every test's mapped mock names to the proxy so a scoped
	// worker can tell another test's mock (hide) from a genuinely-shared,
	// unmapped recording (keep). De-duplicated across tests.
	seen := make(map[string]struct{})
	universe := make([]string, 0)
	for _, names := range table {
		for _, n := range names {
			if _, ok := seen[n]; !ok {
				seen[n] = struct{}{}
				universe = append(universe, n)
			}
		}
	}
	a.SetMappedUniverse(universe)
	a.pushMockReplayColdCacheOwners()
	return nil
}

// DrainCapturedMocks returns and clears the mocks captured on miss during a
// `--on-miss record` replay session, so the CLI can append them to the set.
func (a *Agent) DrainCapturedMocks(_ context.Context) ([]*models.Mock, error) {
	return httpparser.DrainCaptured(), nil
}

// MockStats returns a non-draining snapshot for /agent/mock/stats: loaded
// count, live outbound activity (consumed, missed, in-flight when the proxy
// reports it via withMockActivity), and declared-rule series repeats
// (withSeriesRepeats).
func (a *Agent) MockStats(_ context.Context) (models.MockStats, error) {
	a.scopeMu.Lock()
	loaded := a.loadedMocks
	a.scopeMu.Unlock()
	stats := a.withMockActivity(models.MockStats{Loaded: loaded})
	stats = a.withColdCacheStats(stats)
	return a.withSeriesRepeats(stats)
}

// withMockActivity populates stats.Consumed, stats.Missed, stats.InFlight,
// stats.ActivityCounted, and stats.InFlightCounted from a proxy implementing
// coreAgent.MockActivityReader.
func (a *Agent) withMockActivity(stats models.MockStats) models.MockStats {
	r, ok := a.Proxy.(coreAgent.MockActivityReader)
	if !ok {
		return stats
	}
	stats.Consumed, stats.Missed, stats.InFlight, stats.InFlightCounted = r.MockActivity()
	stats.ActivityCounted = true
	return stats
}

type scopeMeta struct {
	dir     string
	suite   bool
	outcome string
	// random is how the test's browser drew its random numbers, as its
	// end said, else its begin (ScopeWindow.Random).
	random string
	// seed is the seed keploy answered the test's begin with
	// (ScopeWindow.Seed).
	seed     string
	evidence *models.ScopeEvidence
	// real are the mock.real destinations the test used while open.
	real []models.RealUse
	// given are the values the test gave while open, in order (ProvenGive).
	given []models.GivenValue
	// skippedReads are, in a replay, the skipped tests' reads that answered
	// the test's calls while open, in order (ScopeWindow.SkippedReads).
	skippedReads []string
	// unread is what the test was charged while open with mocks of its
	// whose container the Docker daemon did not answer the read of
	// (unreadMock): its window says so as it closes.
	unread models.CaptureLosses
	// instance is, under the proven wire, the keploy instance of the test
	// worker that began the test (ProvenBegin), which its window carries
	// (models.ScopeWindow.Instance): 0 in a run of one worker.
	instance uint32
}

func (a *Agent) isSuiteScope(name string, pid int) bool {
	a.scopeMu.Lock()
	meta := a.scopeMeta[scopeKey{pid: uint32(pid), name: name}]
	a.scopeMu.Unlock()
	return meta.suite
}

func (a *Agent) noteTestBegun() {
	if a == nil || a.Proxy == nil {
		return
	}
	if n, ok := a.Proxy.(interface{ NoteTestBegun() }); ok {
		n.NoteTestBegun()
	}
}

func (a *Agent) NoteScope(name string, pid int, dir string, suite bool) {
	if name == "" || (dir == "" && !suite) {
		return
	}
	a.scopeMu.Lock()
	if a.scopeMeta == nil {
		a.scopeMeta = make(map[scopeKey]scopeMeta)
	}
	a.scopeMeta[scopeKey{pid: uint32(pid), name: name}] = scopeMeta{dir: dir, suite: suite}
	a.scopeMu.Unlock()
}

// noteScopeRandom records how a beginning test's browser draws its random
// numbers (ScopeWindow.Random) and the seed keploy answered its begin with
// (ScopeWindow.Seed), after NoteScope noted the test's folder: NoteScope
// starts the test's notes afresh. A begin that says nothing clears what an
// earlier begin of the test left.
func (a *Agent) noteScopeRandom(name string, pid int, random, seed string) {
	if name == "" {
		return
	}
	a.scopeMu.Lock()
	defer a.scopeMu.Unlock()
	k := scopeKey{pid: uint32(pid), name: name}
	meta, ok := a.scopeMeta[k]
	if !ok && random == "" && seed == "" {
		return
	}
	if a.scopeMeta == nil {
		a.scopeMeta = make(map[scopeKey]scopeMeta)
	}
	meta.random, meta.seed = random, seed
	a.scopeMeta[k] = meta
}

// noteScopeRandomDone records how an ending test's browser drew its random
// numbers, as its end said (ScopeWindow.Random): what its harness did
// replaces what its begin meant to do. An end that says nothing leaves the
// begin's, and an end of a test that is not open notes nothing.
func (a *Agent) noteScopeRandomDone(name string, pid int, random string) {
	if name == "" || random == "" {
		return
	}
	a.scopeMu.Lock()
	defer a.scopeMu.Unlock()
	k := scopeKey{pid: uint32(pid), name: name}
	if _, open := a.workerOpen[k]; !open {
		return
	}
	if a.scopeMeta == nil {
		a.scopeMeta = make(map[scopeKey]scopeMeta)
	}
	meta := a.scopeMeta[k]
	meta.random = random
	a.scopeMeta[k] = meta
}

// noteScopeInstance records, under the proven wire, that test name was begun
// by the test worker with keploy instance inst, for the window its end
// closes: record charges it only that worker's calls. inst 0: the test of a
// run of one worker, whose window holds the calls of no worker.
func (a *Agent) noteScopeInstance(name string, inst uint32) {
	a.scopeMu.Lock()
	defer a.scopeMu.Unlock()
	if a.scopeMeta == nil {
		a.scopeMeta = make(map[scopeKey]scopeMeta)
	}
	k := scopeKey{pid: 0, name: name}
	meta := a.scopeMeta[k]
	meta.instance = inst
	a.scopeMeta[k] = meta
}

// scopeInstance is the keploy instance of the test worker that began test
// name (noteScopeInstance), while its window is open; 0 in a run of one test
// process.
func (a *Agent) scopeInstance(name string) uint32 {
	a.scopeMu.Lock()
	defer a.scopeMu.Unlock()
	return a.scopeMeta[scopeKey{pid: 0, name: name}].instance
}

// NoteScopeOutcome records the verdict a test's harness reported as it ended
// the scope, for the window that end closes. Called before the end itself,
// and only for a scope that is open: an end with no begin closes nothing, so
// its verdict must not wait to stamp a later run of the test.
func (a *Agent) NoteScopeOutcome(name string, pid int, outcome string) {
	if name == "" || outcome == "" {
		return
	}
	a.scopeMu.Lock()
	defer a.scopeMu.Unlock()
	k := scopeKey{pid: uint32(pid), name: name}
	if _, open := a.workerOpen[k]; !open {
		// The end of a scope its harness was told to skip says what the
		// harness did with it (takeGatedOutcome).
		if _, gated := a.gatedScopes[k]; gated {
			a.gatedScopes[k] = outcome
		}
		return
	}
	if a.scopeMeta == nil {
		a.scopeMeta = make(map[scopeKey]scopeMeta)
	}
	meta := a.scopeMeta[k]
	meta.outcome = outcome
	a.scopeMeta[k] = meta
}

// NoteScopeGated records a test the replay told not to run, as a window with
// no extent and the ScopeOutcomeGated verdict, so the replay's outcome and
// receipt say it was gated rather than that it never appeared.
func (a *Agent) NoteScopeGated(name string, pid int, at time.Time) {
	a.noteScopeNotRun(name, pid, at, models.ScopeOutcomeGated)
}

// noteScopeNotRun is NoteScopeGated with the verdict that says why:
// ScopeOutcomeGated, or ScopeOutcomeUnmet for a test whose need was not met.
func (a *Agent) noteScopeNotRun(name string, pid int, at time.Time, outcome string) {
	if name == "" {
		return
	}
	t := boundaryTime(at)
	a.scopeMu.Lock()
	a.scopeWindows = append(a.scopeWindows, models.ScopeWindow{Name: name, Start: t, End: t, PID: uint32(pid), Outcome: outcome})
	if a.gatedScopes == nil {
		a.gatedScopes = make(map[scopeKey]string)
	}
	a.gatedScopes[scopeKey{pid: uint32(pid), name: name}] = ""
	a.scopeMu.Unlock()
}

// noteScopeFailed records a test keploy failed, as a window with no extent
// and the failed verdict, so the replay's outcome and receipt count it failed
// even when its harness ignores the refusal and runs it. refused is why
// keploy refused the test at its begin (models.ScopeWindow.BeginRefused),
// which fails the replay whatever the test's runner exits; nil for a test
// keploy failed after it began (failLostScope).
func (a *Agent) noteScopeFailed(name string, pid int, at time.Time, refused error) {
	t := boundaryTime(at)
	w := models.ScopeWindow{Name: name, Start: t, End: t, PID: uint32(pid), Outcome: models.ScopeOutcomeFailed}
	if refused != nil {
		w.BeginRefused = refused.Error()
	}
	a.scopeMu.Lock()
	a.scopeWindows = append(a.scopeWindows, w)
	a.scopeMu.Unlock()
}

// noteEndOfGated reads an end of a scope its harness was told to skip and
// never began, with outcome, the verdict the end sends (normalized). An end
// that says skipped confirms the skip: it reports true, at Debug, however
// often it is sent, so a harness that ends every test it meets runs on. Any
// other end of it is warned, once per session: the harness said it can skip,
// then ran the test anyway. Either way the test is recorded as gated; what it
// did is not counted.
func (a *Agent) noteEndOfGated(name string, pid int, outcome string) (confirmed bool) {
	k := scopeKey{pid: uint32(pid), name: name}
	a.scopeMu.Lock()
	_, gated := a.gatedScopes[k]
	_, open := a.workerOpen[k]
	gated = gated && !open
	confirmed = gated && outcome == models.ScopeOutcomeSkipped
	warn := gated && !confirmed && !a.gatedEndWarned
	if warn {
		a.gatedEndWarned = true
	}
	a.scopeMu.Unlock()
	if confirmed {
		a.logger.Debug("the test runner's harness confirmed a skip keploy asked for", zap.String("test", name))
	}
	if warn {
		a.logger.Warn("the test runner's harness ended a test it was told to skip; it is recorded as not run, and what it did is not counted",
			zap.String("test", name),
			zap.String("next_step", `make the harness skip a test whose /agent/scope/begin answer says "action":"skip"`))
	}
	return confirmed
}

// takeGatedOutcome is the outcome the scope end route noted
// (NoteScopeOutcome) for this end of a scope its harness was told to skip,
// "" for none. Each end notes its own, so it is cleared as it is read.
func (a *Agent) takeGatedOutcome(name string, pid int) string {
	k := scopeKey{pid: uint32(pid), name: name}
	a.scopeMu.Lock()
	defer a.scopeMu.Unlock()
	outcome, gated := a.gatedScopes[k]
	if gated {
		a.gatedScopes[k] = ""
	}
	return outcome
}

// NoteUngatable warns, once per session, that the replay gates which tests
// run but the runner's harness cannot skip one (it did not send canSkip), so
// the gate is not applied: every test runs.
func (a *Agent) NoteUngatable(name string) {
	a.scopeMu.Lock()
	warned := a.gateWarned
	a.gateWarned = true
	a.scopeMu.Unlock()
	if warned {
		return
	}
	a.logger.Warn("this replay runs only some tests, but the test runner's harness cannot skip one, so every test runs",
		zap.String("test", name),
		zap.String("next_step", `update the harness: send "canSkip":true with /agent/scope/begin and skip a test whose answer says "action":"skip"`))
}

// SetScopeGate names the only tests that should run this replay; run == nil
// lets every test run. The replay CLI installs it every session, and a new
// session (resetScopeState) clears it, so a gate never outlives its replay.
func (a *Agent) SetScopeGate(_ context.Context, run []string, reason string) error {
	var set map[string]struct{}
	if run != nil {
		set = make(map[string]struct{}, len(run))
		for _, n := range run {
			set[n] = struct{}{}
		}
	}
	a.scopeMu.Lock()
	a.gateRun, a.gateReason = set, reason
	a.scopeMu.Unlock()
	return nil
}

// ScopeRun reports whether the test named name should run under the gate, and
// why not when it should not. Only a replay is gated; a subtest of a test the
// gate names (name "TestX/case" under "TestX") runs with it.
func (a *Agent) ScopeRun(name string) (bool, string) {
	if a.config == nil || a.config.Agent.Mode != models.MODE_TEST {
		return true, ""
	}
	a.scopeMu.Lock()
	defer a.scopeMu.Unlock()
	if a.gateRun == nil {
		return true, ""
	}
	for n := name; ; {
		if _, ok := a.gateRun[n]; ok {
			return true, ""
		}
		i := strings.LastIndex(n, "/")
		if i <= 0 {
			break
		}
		n = n[:i]
	}
	return false, a.gateReason
}
