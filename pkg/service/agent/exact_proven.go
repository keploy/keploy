package agent

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	coreAgent "go.keploy.io/server/v3/pkg/agent"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// Ownership and exact consumption under the proven switch (design v14
// §5.2): the agent drives the proxy's exact serving (coreAgent.ExactServer),
// the one path that decides what a replay's parsers may answer with.
//
//   - A test owns exactly the test mocks its mapping lists: the data-plane
//     mocks among them. A test the mapping omits, or lists with none, owns
//     none, and any data-plane call it makes is a miss. A mapped
//     protocol-phase mock (an old mapping that listed a handshake) is not
//     owned: it stays in the pool, which serves it to every test.
//   - While a test is open, each of its test mocks answers at most one
//     request, in recorded order; one more identical request is a miss
//     (models.MissExtraCall). Each begin starts the test's consumption
//     afresh, so a retry replays from its first recorded call.
//   - While no test is open, the current key's pool slice answers, with
//     reuse or cursor-saturate as recorded. The stateful cursors start afresh
//     with the session and are each key's own.
//   - The current key's worker scope (the names of its slice the set's
//     worker: lists, SetScopeWorker) answers whether a test is open or not,
//     after the open test's own, and is required of no test
//     (serveKeyWorker). In a test's window each answers at most once in
//     the staging's windows; between tests each answers again, of any
//     lifetime, through any door (walked by placement, then saturated on
//     its last answer), so a poller that calls more often when replay is
//     slower moves no verdict.
//   - At its end, each test mock the test did not consume is evidence.
//
// The replay's mocks are staged on the proxy once per session, whole; exact
// serving narrows every read to what it shows, so nothing staged widens what
// a test is served.

// exactServer is the proxy's exact serving; an agent whose proxy has none
// cannot judge a test under the switch.
func (a *Agent) exactServer() (coreAgent.ExactServer, error) {
	es, ok := a.Proxy.(coreAgent.ExactServer)
	if !ok || a.Proxy == nil {
		return nil, errors.New("this keploy agent's proxy cannot serve each test exactly its own mocks")
	}
	return es, nil
}

// exactServerOf is how worker's tests are served exactly: the proxy's own
// (exactServer) for worker 0, the run of one test process, and for a test
// worker its own manager's, served at its claim (serveWorker). A worker that
// is not served has none: one manager's serving cannot stand in for
// another's.
func (a *Agent) exactServerOf(worker uint32) (coreAgent.ExactServer, error) {
	if worker == 0 {
		return a.exactServer()
	}
	a.provenMu.Lock()
	w, ok := a.proven.workers[worker]
	a.provenMu.Unlock()
	if !ok || w.es == nil {
		return nil, fmt.Errorf("keploy does not serve test worker %s from mocks of its own: it ended, or its claim served none", coreAgent.InstanceLabel(worker))
	}
	return w.es, nil
}

// servePoolExactly serves worker's claim's key's pool slice (before any
// claim, models.PoolKeyNone's) while none of its tests is open; worker 0 is
// the run of one test process, served on the proxy's own manager. It stages
// the replay's mocks on the proxy the first time in a session, under exact
// serving with no pool, so no staged mock is ever served outside it, and no
// mock still staged from the previous session answers under one of this
// session's pool names (names are unique only within a recording). A staging
// reaches every worker's manager too. Until the CLI sent the pool slices,
// the slice is empty: no data-plane pool mock answers.
func (a *Agent) servePoolExactly(ctx context.Context, worker uint32) error {
	es, err := a.exactServerOf(worker)
	if err != nil {
		return err
	}
	a.provenMu.Lock()
	key, slice, staged := a.proven.key, a.proven.pool, a.proven.staged
	if worker != 0 {
		key = a.proven.workers[worker].key
	}
	a.provenMu.Unlock()
	if key == "" {
		key = models.PoolKeyNone
	}
	if !staged {
		// The staging's view shows nothing staged: clear any previous
		// background rules and worker scope first, and open staging under
		// the set's background rules so every view during staging reads it.
		if err := a.stageBackgroundExactly(es, a.mockBackgroundRules()); err != nil {
			return err
		}
		if err := showWorker(es, nil, nil); err != nil {
			return err
		}
		if err := es.ServeExactPool(key, nil); err != nil {
			return err
		}
		staged, err = a.stageForExactServing(ctx)
		if err != nil {
			return err
		}
		if staged {
			a.provenMu.Lock()
			a.proven.staged = true
			a.provenMu.Unlock()
		}
	}
	if err := a.serveKeyBackground(es, key); err != nil {
		return err
	}
	if err := a.serveKeyWorker(es, key); err != nil {
		return err
	}
	return es.ServeExactPool(key, append([]string(nil), slice[key]...))
}

// mockBackgroundRules is the background serving mode for keploy mock replay's
// staging: models.RecordedWithS12Routing when the scope table named background
// recordings (startup: or worker:) in either KEPLOY_PROVEN mode, else "".
func (a *Agent) mockBackgroundRules() string {
	a.provenMu.Lock()
	has := len(a.proven.background) > 0
	a.provenMu.Unlock()
	if !has {
		return ""
	}
	return models.RecordedWithS12Routing
}

// plainStartupNames is, of the set's background recordings (background: its
// worker: and startup: mocks, as the CLI's table names them), its plain
// startup: mocks under the proven switch (models.MockFilterParams.
// StartupMocks): the ones in no worker scope of any key. A declared
// startup: true rule's recording is placed in worker: (mapdb's MoveToWorker),
// and a recording made between tests is learned there, so neither is one.
// nil with the switch off: every background recording is then the
// background's in a test's window too, as before. Caller holds a.provenMu.
func plainStartupNames(background []string, worker map[string][]string) []string {
	if !provenswitch.ExactMatching() || len(background) == 0 {
		return nil
	}
	inWorker := map[string]bool{}
	for _, ws := range worker {
		for _, n := range ws {
			inWorker[n] = true
		}
	}
	var out []string
	for _, n := range background {
		if n != "" && !inWorker[n] {
			out = append(out, n)
		}
	}
	return out
}

// serveUnsetBackground arms ONLY the shared ServeExactBackground engine (and
// seeds the background recordings on the proxy) when KEPLOY_PROVEN is unset.
// It never calls ServeExactPool or ServeExactTest, so m.exactView() stays nil
// and a test's own calls continue to run through main's exact legacy scope
// path (stageScope / SetScopeMocks / UpdateMockParams).
func (a *Agent) serveUnsetBackground(_ context.Context) error {
	es, err := a.exactServer()
	if err != nil {
		return nil
	}
	a.provenMu.Lock()
	bgNames := slices.Clone(a.proven.background)
	a.provenMu.Unlock()
	if len(bgNames) == 0 {
		return a.serveBackgroundExactly(es, "", nil, nil)
	}
	if err := a.stageBackgroundExactly(es, models.RecordedWithS12Routing); err != nil {
		return err
	}
	if err := a.serveKeyBackground(es, models.PoolKeyNone); err != nil {
		return err
	}
	if storageInterface, exists := a.clientMocks.Load(uint64(0)); exists {
		storage := storageInterface.(*ClientMockStorage)
		storage.mu.RLock()
		residentFiltered := make([]*models.Mock, len(storage.filtered))
		originalUnfiltered := make([]*models.Mock, len(storage.unfiltered))
		copy(residentFiltered, storage.filtered)
		copy(originalUnfiltered, storage.unfiltered)
		disk := storage.diskMocks
		unfDisk := storage.unfilteredDisk
		storage.mu.RUnlock()
		a.seedBackgroundRecordings(models.MockFilterParams{BackgroundMocks: bgNames}, [][]*models.Mock{residentFiltered, originalUnfiltered}, disk, unfDisk)
	}
	return nil
}

// hasDeclaredStartupRule reports whether the staged replay set carries a
// declared kind: background rule with startup: true (SetScopeStartupRules).
// Plain recorded startup: entries written by keploy mock record do NOT set
// this flag, so parallel-worker replay of sets without declared startup rules
// continues to behave identically to main.
func (a *Agent) hasDeclaredStartupRule() bool {
	a.provenMu.Lock()
	defer a.provenMu.Unlock()
	return a.proven.startupRules
}

// backgroundKeysLocked returns the pool/worker keys to read for key. Under
// KEPLOY_PROVEN=1 (or when a process key was claimed), it returns key and
// models.PoolKeyNone while keeping other package keys isolated. In an
// unclaimed KEPLOY_PROVEN-unset single-process run, it returns all keys in
// sorted order so recordings captured under any key remain reachable.
// Caller holds a.provenMu.
func (a *Agent) backgroundKeysLocked(key string) []string {
	if !provenswitch.On() && a.proven.key == "" {
		kset := make(map[string]struct{}, len(a.proven.pool)+len(a.proven.worker)+1)
		kset[models.PoolKeyNone] = struct{}{}
		for k := range a.proven.pool {
			kset[k] = struct{}{}
		}
		for k := range a.proven.worker {
			kset[k] = struct{}{}
		}
		return slices.Sorted(maps.Keys(kset))
	}
	keys := []string{key}
	if key != models.PoolKeyNone {
		keys = append(keys, models.PoolKeyNone)
	}
	return keys
}

// serveKeyBackground installs the proxy's background rules (ServeExactBackground)
// for keploy mock replay using the exact same engine keploy test uses in both
// KEPLOY_PROVEN modes: worker: entries in worker order and @startup pool
// entries in recorded order, so @startup background calls arriving inside an
// open test window are served in strict order (test's own -> worker -> @startup)
// without being required of any test, and never for a repeat of the open test's
// own recording. App-boot recordings with no process key (models.PoolKeyNone)
// are included alongside key's own slice while other package keys remain isolated.
func (a *Agent) serveKeyBackground(es coreAgent.ExactServer, key string) error {
	a.provenMu.Lock()
	if len(a.proven.background) == 0 {
		a.provenMu.Unlock()
		return a.serveBackgroundExactly(es, "", nil, nil)
	}
	bgSet := make(map[string]struct{}, len(a.proven.background))
	for _, n := range a.proven.background {
		if n != "" {
			bgSet[n] = struct{}{}
		}
	}
	allWorkers := make(map[string]struct{})
	for _, ws := range a.proven.worker {
		for _, n := range ws {
			allWorkers[n] = struct{}{}
		}
	}
	keys := a.backgroundKeysLocked(key)
	var bgWorker, bgPool []string
	seenWorker := make(map[string]struct{})
	seenPool := make(map[string]struct{})
	for _, k := range keys {
		inSlice := make(map[string]bool, len(a.proven.pool[k]))
		for _, n := range a.proven.pool[k] {
			inSlice[n] = true
		}
		for _, n := range a.proven.worker[k] {
			if !inSlice[n] {
				continue
			}
			if _, inBG := bgSet[n]; !inBG {
				continue
			}
			if _, dup := seenWorker[n]; !dup {
				seenWorker[n] = struct{}{}
				bgWorker = append(bgWorker, n)
			}
		}
		for _, n := range a.proven.pool[k] {
			if _, inBG := bgSet[n]; !inBG {
				continue
			}
			if _, isW := allWorkers[n]; isW {
				continue
			}
			if _, dup := seenPool[n]; !dup {
				seenPool[n] = struct{}{}
				bgPool = append(bgPool, n)
			}
		}
	}
	a.provenMu.Unlock()
	if len(bgPool) == 0 && len(bgWorker) == 0 {
		return a.serveBackgroundExactly(es, "", nil, nil)
	}
	return a.serveBackgroundExactly(es, models.RecordedWithS12Routing, bgPool, bgWorker)
}

// serveKeyWorker tells the proxy, before the proven wire installs a view,
// which recordings it shows whether a test is open or not: key's worker
// scope (SetScopeWorker), each name of it that key's pool slice holds, and
// so staged. App-level worker entries with no process key (models.PoolKeyNone,
// such as a startup-capable declared background rule placed out of startup:)
// are included alongside key's own slice while other keys remain isolated.
// In a test's window the proxy answers each at most one request
// in the staging's windows, after the open test's own; between tests each
// answers again, through any door (walked by placement, then saturated on
// its last answer). No test's end requires it
// (ExactTestOutcome reads a test's own mocks only). A test process claimed
// again starts them afresh with the rest of its slice (restartKey). An
// empty scope clears what the previous key or set showed.
func (a *Agent) serveKeyWorker(es coreAgent.ExactServer, key string) error {
	a.provenMu.Lock()
	var names, skipped []string
	seen := make(map[string]struct{})
	keys := a.backgroundKeysLocked(key)
	for _, k := range keys {
		w := a.proven.worker[k]
		if len(w) == 0 {
			continue
		}
		inSlice := make(map[string]bool, len(a.proven.pool[k]))
		for _, n := range a.proven.pool[k] {
			inSlice[n] = true
		}
		for _, n := range w {
			if !inSlice[n] {
				continue
			}
			if _, dup := seen[n]; dup {
				continue
			}
			seen[n] = struct{}{}
			names = append(names, n)
			if _, ok := a.proven.skippedReads[n]; ok {
				skipped = append(skipped, n)
			}
		}
	}
	a.provenMu.Unlock()
	return showWorker(es, names, skipped)
}

// showWorker has the proxy show names as the worker scope from its next view
// on (coreAgent.ExactWorkerServer), skipped of them as the reads of tests the
// replay's gate skips (coreAgent.ExactWorkerSkippedServer). A proxy that has
// no worker scope shows none, and cannot serve a set that has one. A proxy
// that cannot tell a skipped test's read shows it as the rest of the worker
// scope: it then answers no call one more than the open test recorded, and
// that call misses, failing closed.
func showWorker(es coreAgent.ExactServer, names, skipped []string) error {
	ws, ok := es.(coreAgent.ExactWorkerServer)
	if !ok {
		if len(names) > 0 {
			return errors.New("this keploy agent's proxy cannot serve a set's worker: calls in a test's window")
		}
		return nil
	}
	if ss, ok := es.(coreAgent.ExactWorkerSkippedServer); ok {
		return ss.ServeExactWorkerSkipped(names, skipped)
	}
	return ws.ServeExactWorker(names)
}

// stageForExactServing stages the replay's mocks on the proxy, as keploy
// test stages a set: exact serving decides what each read shows. A new
// session's stateful cursors start afresh (two rounds never share one). It
// reports whether it staged: with no recording stored yet there is nothing
// to stage.
//
// Of the on-disk store it reads what was recorded before the set's earliest
// recorded test (stagingStartupCutoff) and every key's pool slice by name:
// what no test owns. Each test reads its own as it opens (serveTestExactly),
// and lets them go as it closes, so the agent never holds every test's
// recordings at once (a replay of a long recording held them all for its
// whole session). With no recorded window (a CLI that sends none) the
// staging reads the whole window, as before. The reads of the recordings
// the trees then do not hold go to the on-disk store (readUnstagedFromDisk).
// The set's background recordings the CLI's table named
// (SetScopeBackground) are handed to the proxy with the staging.
func (a *Agent) stageForExactServing(ctx context.Context) (bool, error) {
	if _, stored := a.clientMocks.Load(uint64(0)); !stored {
		// Nothing to stage yet: the CLI stores the recording before it
		// sends the table, and the next serve stages it.
		return false, nil
	}
	if r, ok := a.Proxy.(coreAgent.StatefulCursorResetter); ok {
		r.ResetStatefulCursors()
	}
	a.provenMu.Lock()
	first, pool, background := a.proven.firstRecorded, a.proven.pool, a.proven.background
	startup := plainStartupNames(background, a.proven.worker)
	a.provenMu.Unlock()
	names := poolNames(pool)
	// The set's background recordings (its worker: and startup: mocks, as
	// the CLI's table names them) go with the staging, as keploy test's
	// staging sends them: the proxy keeps them read-only, so a parser can
	// tell a miss is one more run of one of them.
	params := models.MockFilterParams{
		AfterTime:              models.BaseTime,
		BeforeTime:             time.Now(),
		StrictMockWindow:       true,
		ExactStaging:           true,
		FirstRecordedTestStart: first,
		BackgroundMocks:        background,
		StartupMocks:           startup,
	}
	a.clearConcurrentMocks()
	a.clearLastOwnedMocks()
	nonPoolBg := nonPoolBackgroundNames(nonStartupBackgroundNames(params.BackgroundMocks, params.StartupMocks), names)
	pinnedNames := exactStagePinnedNames(nil, params.WorkerRuleMocks, nonPoolBg)
	pinnedInfo := exactPinnedBreakdown{
		stagePath:   "stage_for_exact_serving",
		workerRules: len(params.WorkerRuleMocks),
		background:  len(nonPoolBg),
		startup:     len(params.StartupMocks),
	}
	if err := a.stageMocksWithMode(ctx, params, names, nil, true, pinnedNames, pinnedInfo, nil); err != nil {
		return false, fmt.Errorf("stage the recording's mocks: %w", err)
	}
	if err := a.readUnstagedFromDisk(); err != nil {
		return false, err
	}
	staged := make(map[string]bool, len(names))
	for _, n := range names {
		staged[n] = true
	}
	a.provenMu.Lock()
	a.proven.stagedPool = staged
	a.proven.stagedBackground = background
	a.proven.stagedStartup = startup
	a.provenMu.Unlock()
	// The learn step reads the set's recordings now, in the background, not
	// on its first drifted call's answer path: keploy mock's replay of
	// record's full round stages its set here, before the test command
	// runs, and never by keploy test's stage filter (serveKeployTestExactly).
	// The proxy reads them only while the set's learn step is on.
	if w, ok := a.Proxy.(coreAgent.LearnSetWarmer); ok {
		if err := w.WarmLearnSet(); err != nil {
			return false, fmt.Errorf("read the recording's mocks for the learn step: %w", err)
		}
	}
	return true, nil
}

// poolNames is every name of pool's slices, once each, in a fixed order.
func poolNames(pool map[string][]string) []string {
	seen := map[string]bool{}
	var out []string
	for _, key := range slices.Sorted(maps.Keys(pool)) {
		for _, n := range pool[key] {
			if !seen[n] {
				seen[n] = true
				out = append(out, n)
			}
		}
	}
	return out
}

// covers reports whether staged holds every name of pool's slices.
func covers(staged map[string]bool, pool map[string][]string) bool {
	for _, names := range pool {
		for _, n := range names {
			if !staged[n] {
				return false
			}
		}
	}
	return true
}

// readUnstagedFromDisk points the proxy's reads of the staged set's
// recordings its trees do not hold (a test's own are staged only as it
// opens) at the on-disk store: a miss on a call that is the recording of a
// test not begun yet (a worker's call made early) is told from it; the learn
// step's earlier places of a pool recording are every recording made before
// it, a test's own on disk too; record's full round pairs with the
// recordings of tests not begun yet; and under keploy mock replay a test
// process's teardown (the calls after its own last test) is bounded by its
// tests' recordings, which no staging reads. A set kept all resident sets
// none: its trees hold every recording.
func (a *Agent) readUnstagedFromDisk() error {
	if rs, ok := a.Proxy.(coreAgent.RecordingSourceSetter); ok {
		if err := rs.SetRecordingSource(a.diskRecordingSource()); err != nil {
			return fmt.Errorf("set the test set's recording source: %w", err)
		}
	}
	if rb, ok := a.Proxy.(coreAgent.RecordedBeforeSetter); ok {
		if rk, ok := a.Proxy.(coreAgent.RecordingKeeper); ok {
			for _, disk := range a.stagedDisks() {
				disk.SetRecordingKeeper(rk.KeepRecording)
			}
		}
		if err := rb.SetRecordedBefore(a.diskRecordedBefore()); err != nil {
			return fmt.Errorf("set the test set's recordings before an instant: %w", err)
		}
	}
	if rk, ok := a.Proxy.(coreAgent.RecordedOfKindSetter); ok {
		if err := rk.SetRecordedOfKind(a.diskRecordedOfKind()); err != nil {
			return fmt.Errorf("set the test set's recordings of a kind: %w", err)
		}
	}
	if cs, ok := a.Proxy.(coreAgent.ColdCacheSourceSetter); ok {
		if err := cs.SetColdCacheSource(a.coldCacheSource()); err != nil {
			return fmt.Errorf("set the test set's cold-cache source: %w", err)
		}
	}
	if rt, ok := a.Proxy.(coreAgent.RecordingTimesSetter); ok {
		if err := rt.SetRecordingTimes(a.diskRecordingTimes()); err != nil {
			return fmt.Errorf("set the test set's recording times: %w", err)
		}
	}
	if rr, ok := a.Proxy.(coreAgent.RecordingsReadableMarker); ok {
		if err := rr.MarkRecordingsReadable(); err != nil {
			return fmt.Errorf("say the test set's recordings can be read: %w", err)
		}
	}
	return nil
}

// diskRecordingTimes visits, of the set staged, every on-disk mock's name,
// place, protocol phase and clock (DiskMocks.RangeTimes), nil
// when the set's mocks are all resident, and so all staged in the proxy's
// trees.
func (a *Agent) diskRecordingTimes() func(visit func(name string, place time.Time, protocolPhase bool, clock string) bool) error {
	disks := a.stagedDisks()
	if len(disks) == 0 {
		return nil
	}
	if len(disks) == 1 {
		return disks[0].RangeTimes
	}
	return func(visit func(name string, place time.Time, protocolPhase bool, clock string) bool) error {
		seen := make(map[string]struct{})
		stopped := false
		for _, d := range disks {
			if stopped {
				break
			}
			err := d.RangeTimes(func(name string, place time.Time, protocolPhase bool, clock string) bool {
				if _, dup := seen[name]; dup {
					return true
				}
				seen[name] = struct{}{}
				if !visit(name, place, protocolPhase, clock) {
					stopped = true
					return false
				}
				return true
			})
			if err != nil {
				return err
			}
		}
		return nil
	}
}

// restartKey starts key's calls outside every test afresh on the proxy
// (coreAgent.ExactKeyRestarter), when the proxy can: one that cannot keeps
// what they consumed.
func (a *Agent) restartKey(key string) error {
	r, ok := a.Proxy.(coreAgent.ExactKeyRestarter)
	if !ok {
		return nil
	}
	a.provenMu.Lock()
	names := append([]string(nil), a.proven.pool[key]...)
	a.provenMu.Unlock()
	return r.RestartExactKey(key, names)
}

// serveTestExactly opens test id under exact serving: its test mocks, the
// data-plane mocks of its mapping, in recorded order, and its variables, with
// none bound, in the same step (openExactTest). A mapping that names a mock
// the loaded recording does not have refuses: what the test owns cannot be
// told.
//
// A test worker's test is served on its worker's manager (exactServerOf).
func (a *Agent) serveTestExactly(ctx context.Context, id string) error {
	worker := a.scopeInstance(id)
	es, err := a.exactServerOf(worker)
	if err != nil {
		return err
	}
	a.provenMu.Lock()
	staged := a.proven.staged
	a.provenMu.Unlock()
	if !staged {
		// A begin before the CLI sent its table: nothing is staged, and the
		// pool serves nothing; the test owns what its mapping (none yet)
		// lists.
		if err := a.servePoolExactly(ctx, worker); err != nil {
			return err
		}
	}
	a.scopeMu.Lock()
	names := append([]string(nil), a.scopeTable[id]...)
	reads := a.testRepeats[id]
	a.scopeMu.Unlock()
	var owned []*models.Mock
	if len(names) > 0 {
		mocks, err := a.mocksByName(names)
		if err != nil {
			return err
		}
		owned = models.MarkRepeatReads(a.notReal(id, testMocks(names, mocks)), reads)
	}
	// What the store refused of the test's mapping serves nothing; its end
	// counts each as a recorded call the test did not make.
	unservable := a.refusedOf(names)
	a.provenMu.Lock()
	if a.proven.unservable == nil {
		a.proven.unservable = map[string][]string{}
	}
	a.proven.unservable[id] = unservable
	a.provenMu.Unlock()
	// The key's worker scope answers in the test's window too: the last
	// pool serve showed it (servePoolExactly). Every change of key serves
	// the pool again, at its claim or, when a test is open then, at that
	// test's end, and a new worker table comes in the same request as the
	// pool slices it serves with (SetScopeWorker, then SetScopePool), so
	// the view the test opens on already shows it.
	//
	// A test is the scope of the variables keploy mock replay binds: it
	// begins with none bound, as it opens.
	if err := a.openExactTest(es, id, owned, nil); err != nil {
		return err
	}
	// When the test began being served, and the round its view was
	// installed at, read once the view is in force: its end files a miss
	// marked before that install as no call of the test's, whenever keploy
	// decided it (testEvidence).
	began := testBegin{at: time.Now()}
	if r, ok := es.(coreAgent.ExactTestInstallReader); ok {
		began.epoch, began.bounds, began.round = r.ExactTestInstalled(id)
	}
	a.provenMu.Lock()
	if a.proven.servedSince == nil {
		a.proven.servedSince = map[string]testBegin{}
	}
	a.proven.servedSince[id] = began
	a.provenMu.Unlock()
	return nil
}

// endingTestCase names what a keploy test call that serves the pool settles:
// the test case whose view is in force, which the call ends (a set's test
// cases run one at a time), or the gap between test cases when none is
// (coreAgent.BetweenTestCases): a pool call before the set's first test case
// or after one ended, which is no test case's. "the test case" from a proxy
// that cannot say which view is in force.
func endingTestCase(es coreAgent.ExactServer) string {
	r, ok := es.(coreAgent.ExactTestServedReader)
	if !ok {
		return "the test case"
	}
	if test := r.ExactTestServed(); test != "" {
		return test
	}
	return coreAgent.BetweenTestCases
}

// openExactTest opens test under exact serving, served exactly owned, and
// begins its variables with given bound, in one step (coreAgent.
// ExactTestOpener): no call the test's mocks answer binds before its
// variables begin. A proxy that cannot opens it only when it keeps no
// variables, and none were given (opensWithoutVariables).
func (a *Agent) openExactTest(es coreAgent.ExactServer, test string, owned []*models.Mock, given []models.VariableBinding) error {
	if o, ok := es.(coreAgent.ExactTestOpener); ok {
		return o.OpenExactTest(test, owned, given)
	}
	if err := a.opensWithoutVariables(given); err != nil {
		return err
	}
	return es.ServeExactTest(test, owned)
}

// testMocksInOrder filters names to the data-plane test mocks in byName,
// each once, skipping OutsideTestScopes, while preserving the caller's exact
// slice order (used for ExactServing.Concurrent so the overlap planner's
// candidate priority order is not destroyed by a timestamp sort).
func testMocksInOrder(names []string, byName map[string]*models.Mock) []*models.Mock {
	out := make([]*models.Mock, 0, len(names))
	seen := make(map[string]bool, len(names))
	for _, n := range names {
		mk := byName[n]
		if mk == nil || seen[n] || mk.OutsideTestScopes() {
			continue
		}
		seen[n] = true
		out = append(out, mk)
	}
	return out
}

// testMocks is the test mocks among a test's mapped names: the data-plane
// mocks but the answers the client never read (models.Mock.OutsideTestScopes:
// a mapping written before the tag, or by another writer, may list one, and
// no replay serves it), each once, in recorded order (by request time; a mapping lists a
// test's mocks in recorded order, which keeps ties, and an undated mock
// before the dated ones).
func testMocks(names []string, byName map[string]*models.Mock) []*models.Mock {
	out := testMocksInOrder(names, byName)
	sort.SliceStable(out, func(i, j int) bool {
		ti, tj := out[i].Spec.ReqTimestampMock, out[j].Spec.ReqTimestampMock
		if ti.IsZero() || tj.IsZero() {
			return ti.IsZero() && !tj.IsZero()
		}
		return ti.Before(tj)
	})
	return out
}

// serveKeployTestExactly is a keploy test filter under the proven switch
// (models.ExactServing): the set's staging call stages every mock once and
// serves the set's pool; a test case's call serves it exactly its own mocks,
// and with open begins its variables as it opens (OpenTestCase); any other
// call serves the pool again, between test cases. A keploy test run has one
// key, models.PoolKeyNone.
func (a *Agent) serveKeployTestExactly(ctx context.Context, params models.MockFilterParams, open *opening) error {
	es, err := a.exactServer()
	if err != nil {
		return err
	}
	ex := params.Exact
	// The set's learn step ends (a retry cycle of record's full round,
	// models.MockFilterParams.LearnEnded) before anything is settled or
	// served: a request a parser's learn step takes up after this is no
	// longer paired, nor learned (one it took up before keeps its decision).
	// Once ended it stays ended for the set: only the next set's staging
	// takes it back up (as a new session does, Proxy.Mock), so a later
	// filter that does not say it, from an older or another client, never
	// turns learning back on mid-set. A proxy that cannot end it refuses
	// the filter that asks to: its learn step would pair and learn in an
	// order that is not the recorded one.
	if le, ok := a.Proxy.(coreAgent.LearnEndSetter); ok {
		if params.LearnEnded || ex.Stage {
			if err := le.SetLearnEnded(params.LearnEnded); err != nil {
				return err
			}
		}
	} else if params.LearnEnded {
		return errors.New("this keploy agent cannot stop its learn step for the test set's retry cycle")
	}
	// What the set's first cycle learned is on every recording the agent
	// serves the set from here on, its retry cycles (models.MockFilterParams.
	// Learned): only with the learn step ended, which would otherwise read
	// a learned recording as the one recorded.
	if len(params.Learned) > 0 {
		if !params.LearnEnded {
			return errors.New("the test set's learning came on a filter that does not end its learn step: keploy sends it only with its retry cycles' learn step ended; run the keploy agent of this keploy version")
		}
		if err := a.loadKeptLearning(params.Learned); err != nil {
			return fmt.Errorf("serve the test set's retry cycles what its first cycle learned: %w", err)
		}
	}
	// A test case opens, or ends, once the calls made before are settled
	// (settle_proven.go): they are the pool's, or the test case's own. A
	// connection whose held requests cannot be told does not stop either:
	// a test case opens all the same, and one that ends is served the pool
	// and told it is not verified (its consumption read fails).
	var unknown error
	switch {
	case ex.Stage:
	case ex.Test != "":
		// A test case opens all the same with a connection whose held
		// requests cannot be told: its end finds it. The listener's drops
		// read now close the gap's window, whose drops are this test case's
		// (markDrops), and open its own: they are what its end compares.
		drops, err := a.settle(ctx, true)
		if err != nil && !errors.Is(err, errHoldsUnknown) {
			return err
		}
		// Its end waits only for the requests opened from here.
		a.beginWindow(0)
		a.markDrops(ctx, drops, true)
	default:
		// A test case that ends is served the pool whatever its settling
		// found, and told it is not verified when keploy cannot tell its
		// calls settled: the calls after it are the pool's either way.
		// One cut short marks what it could not see reached with the test
		// case's name, or the gap's for a pool call between test cases
		// (endingTestCase, settledSince), which its owned losses then say.
		unknown = a.settledSince(ctx, true, 0, endingTestCase(es))
	}
	// A retry cycle's filters carry the rewinds of its consumed history, as
	// the windows' do: the cycle is a new pass over the set, whose test cases
	// are served again from its first filter on (seedConsumedRewinds). Handed
	// once the calls made before are settled, which are the pass before's,
	// and before anything the filter asks is served.
	a.seedConsumedRewinds(params)
	switch {
	case ex.Stage:
		a.setOpenTestAbsentHeaders("", nil, nil, nil, nil, false)
		staging := params
		staging.Exact = nil
		// Exact serving goes on, with no pool, before the stage lands: no
		// staged mock is ever served outside it, and none still staged from
		// the previous set answers under one of this set's pool names
		// (names are unique only within a set). The set's pool is served
		// once its mocks are in. The previous set's worker scope goes for
		// the same reason, before that view is installed.
		a.scopeMu.Lock()
		a.testWorker, a.testBg = nil, nil
		a.forgetReached()
		a.scopeMu.Unlock()
		// The previous set's background rules go too, and the set's own
		// rules come first: every view this staging installs reads the set
		// as served by the rules it was recorded under (a marked set's
		// background names no recording until its mocks are staged), so a
		// call one of them refuses is never told the set was recorded
		// without proven routing.
		if err := a.stageBackgroundExactly(es, a.stagingRules(ex)); err != nil {
			return err
		}
		if err := a.serveWorkerExactly(es); err != nil {
			return err
		}
		if err := es.ServeExactPool(models.PoolKeyNone, nil); err != nil {
			return err
		}
		if r, ok := a.Proxy.(coreAgent.StatefulCursorResetter); ok {
			r.ResetStatefulCursors()
		}
		// The pool's per-test mocks are staged with the set's startup
		// traffic: the staging call reads, of the on-disk store, only what
		// was recorded before the set's first test (stagingStartupCutoff),
		// and each test reads its own as it opens (ServeExactTest). A call
		// recorded while no test was open, between tests or after the last
		// one, is the pool's, served by name from the staged mocks; were it
		// not staged, its replay would find no mock. The pool is what no
		// test owns, never the whole recording.
		//
		// The set's worker scope (models.Mapping.Worker) is staged by name
		// with the pool: its mocks answer from their places on.
		a.clearConcurrentMocks()
		a.clearLastOwnedMocks()
		workerNames := entryNames(ex.Worker)
		nonOptBg := nonOptionalBackgroundNames(params.BackgroundMocks, ex.Worker)
		optBg := lazyWorkerNameSet(ex.Worker)
		// Required pins (required workers, worker-rule mocks, and non-startup
		// non-lazy background mocks) always stay pinned. Plain StartupMocks
		// are appended inside loadExactStagePoolPinned ONLY when
		// !preCutoffOffHeap so large startup bands (> unfilteredResidentLimit)
		// stay lazily off-heap on ExactPoolWindow instead of triggering
		// pinned_names_overflow.
		reqWorkers := requiredWorkerNames(ex.Worker)
		nonLazyBg := nonLazyPoolBackgroundNames(nonStartupBackgroundNames(nonOptBg, params.StartupMocks), ex.Worker, ex.Pool)
		pinnedNames := exactStagePinnedNames(
			reqWorkers,
			params.WorkerRuleMocks,
			nonLazyBg,
		)
		pinnedInfo := exactPinnedBreakdown{
			stagePath:       "serve_keploy_test_exactly",
			requiredWorkers: len(reqWorkers),
			workerRules:     len(params.WorkerRuleMocks),
			background:      len(nonLazyBg),
			startup:         len(params.StartupMocks),
		}
		if err := a.stageMocksWithMode(ctx, staging, append(append([]string(nil), ex.Pool...), workerNames...), nil, true, pinnedNames, pinnedInfo, optBg); err != nil {
			return fmt.Errorf("stage the test set's mocks: %w", err)
		}
		// A test's own are staged only as it opens: what reads them before
		// reads the on-disk store.
		if err := a.readUnstagedFromDisk(); err != nil {
			return err
		}
		if ows, ok := a.Proxy.(coreAgent.ColdCacheOwnersWithSourceSetter); ok {
			order := ex.OwnerOrder
			if len(order) == 0 {
				order = ex.Order
			}
			var workers []string
			if len(ex.Owners) > 0 {
				if len(params.WorkerRuleMocks) == 0 {
					workers = workerNames
				} else if n := len(workerNames) + len(params.WorkerRuleMocks); n > 0 {
					workers = make([]string, 0, n)
					workers = append(workers, workerNames...)
					workers = append(workers, params.WorkerRuleMocks...)
				}
			}
			if err := ows.SetColdCacheOwnersWithSource(ex.Owners, order, workers, false, ex.OwnersFromMappingFile); err != nil {
				return fmt.Errorf("set cold-cache owners: %w", err)
			}
		} else if os, ok := a.Proxy.(coreAgent.ColdCacheOwnersSetter); ok {
			order := ex.OwnerOrder
			if len(order) == 0 {
				order = ex.Order
			}
			var workers []string
			if len(ex.Owners) > 0 {
				if len(params.WorkerRuleMocks) == 0 {
					workers = workerNames
				} else if n := len(workerNames) + len(params.WorkerRuleMocks); n > 0 {
					workers = make([]string, 0, n)
					workers = append(workers, workerNames...)
					workers = append(workers, params.WorkerRuleMocks...)
				}
			}
			if err := os.SetColdCacheOwners(ex.Owners, order, workers, false); err != nil {
				return fmt.Errorf("set cold-cache owners: %w", err)
			}
			if mf, ok := a.Proxy.(coreAgent.MappingFileOwnersMarker); ok {
				if err := mf.SetOwnersFromMappingFile(ex.OwnersFromMappingFile); err != nil {
					return fmt.Errorf("set mapping-file owner flag: %w", err)
				}
			}
		}
		// The learn step reads the set's recordings now, in the background,
		// not on its first call's answer path (record's full round alone).
		if w, ok := a.Proxy.(coreAgent.LearnSetWarmer); ok {
			if err := w.WarmLearnSet(); err != nil {
				return fmt.Errorf("read the test set's recordings for the learn step: %w", err)
			}
		}
		bg := a.settleBackground(ex)
		if _, can := es.(coreAgent.ExactBackgroundServer); bg != nil && !can {
			// A proxy that cannot serve the background rules serves the set as
			// one recorded without proven routing, and the agent says so
			// (ServedBackground): the replay checks it as such a set.
			a.logger.Info("this keploy agent's proxy cannot serve a test set by the proven routing it was recorded under: its background is served as in a set recorded without proven routing, its worker scope checked at the set's end",
				zap.String("next_step", "nothing to do for this run: it is checked as a set recorded without proven routing, and its verdicts hold. This agent's proxy (a mode or a build that predates proven routing) serves no set by proven routing; replay with one that does to have the set served by it"))
			bg = nil
		}
		a.scopeMu.Lock()
		a.testPool = append([]string(nil), ex.Pool...)
		a.testWorker = compactTestWorkerScope(ex.Worker)
		a.forgetReached()
		a.testOrder = append([]string(nil), ex.Order...)
		a.testOrderAt = make(map[string]int, len(ex.Order))
		// From the end, so a name the order holds twice keeps its first
		// index: its opening passes the fewer test cases.
		for i := len(ex.Order) - 1; i >= 0; i-- {
			a.testOrderAt[ex.Order[i]] = i
		}
		a.testBg = bg
		a.scopeMu.Unlock()
		// the background rules with the set's pool and whole worker scope; today's
		// with neither (they name nothing). Either settles the staging the
		// proxy opened (stageBackgroundExactly): the views from here on are
		// no staging's.
		if bg != nil {
			if err := a.serveBackgroundExactly(es, models.RecordedWithS12Routing, ex.Pool, workerNames); err != nil {
				return err
			}
		} else if err := a.serveBackgroundExactly(es, "", nil, nil); err != nil {
			return err
		}
		if err := a.serveWorkerExactly(es); err != nil {
			return err
		}
		if len(ex.Ahead) > 0 {
			return a.servePoolAhead(es, append([]string(nil), ex.Pool...), ex.Ahead)
		}
		return es.ServeExactPool(models.PoolKeyNone, append([]string(nil), ex.Pool...))
	case ex.Test != "":
		a.clearLastOwnedMocks()
		ownedStorageID, ownedKeptGen, hasOwnedStamp := a.activeStorageStamp()
		var owned []*models.Mock
		var concurrentCands []*models.Mock
		if len(ex.Concurrent) > 0 {
			if _, ok := es.(coreAgent.ExactConcurrentServer); !ok {
				return fmt.Errorf("this keploy agent's proxy cannot serve %s the recordings it shares with the tests that ran beside it", ex.Test)
			}
			var err error
			owned, concurrentCands, err = a.loadConcurrentTestMocks(ex.Test, ex.Owned, ex.Concurrent)
			if err != nil {
				return err
			}
		} else {
			a.clearConcurrentMocks()
			if len(ex.Owned) > 0 {
				mocks, err := a.mocksByName(ex.Owned)
				if err != nil {
					return fmt.Errorf("serve %s its own mocks: %w", ex.Test, err)
				}
				owned = testMocks(ex.Owned, mocks)
			}
		}
		a.scopeMu.Lock()
		a.reachTest(ex.Test)
		a.scopeMu.Unlock()
		if err := a.serveWorkerExactly(es); err != nil {
			return err
		}
		// Clear any previous test's absent-header rules and Pass-1 tolerance
		// BEFORE swapping the exact view so no in-flight call on the outgoing
		// view observes the incoming test's rules; install the incoming rules
		// only after the swap succeeds (mirroring stageMocks).
		a.setOpenTestAbsentHeaders("", nil, nil, nil, nil, false)
		// Clear any prior test's inbound origin BEFORE swapping the view, then
		// install the incoming test's request (TestRequest or OpenTestRequest)
		// AFTER the swap so in-flight pool-view calls never observe the incoming
		// test's inbound values and serveExactTest's own clear never wipes it.
		// Prefer the worker-scoped ExactServer (es) when it implements
		// InboundTestRequestSetter so concurrent workers never cross-contaminate.
		inbSetter, _ := es.(coreAgent.InboundTestRequestSetter)
		if inbSetter == nil {
			inbSetter, _ = a.Proxy.(coreAgent.InboundTestRequestSetter)
		}
		if inbSetter != nil {
			inbSetter.SetInboundTestRequest(nil)
		}
		var err error
		if ex.PreSend {
			if pr, ok := es.(coreAgent.ExactTestPreSendReleaser); ok {
				var given []models.VariableBinding
				begin := open != nil
				if begin {
					given = open.given
				}
				err = pr.ServeExactTestPreSend(ex.Test, owned, concurrentCands, begin, given, ex.PreSendKeep)
			} else if len(ex.Concurrent) > 0 {
				err = a.serveTestConcurrentlyPreloaded(es, ex, owned, concurrentCands, open)
			} else if open != nil {
				err = a.openExactTest(es, ex.Test, owned, open.given)
			} else {
				err = es.ServeExactTest(ex.Test, owned)
			}
		} else if len(ex.Concurrent) > 0 {
			err = a.serveTestConcurrentlyPreloaded(es, ex, owned, concurrentCands, open)
		} else if open != nil {
			err = a.openExactTest(es, ex.Test, owned, open.given)
		} else {
			err = es.ServeExactTest(ex.Test, owned)
		}
		if err != nil {
			return err
		}
		if hasOwnedStamp && len(owned) > 0 {
			if curID, curGen, ok := a.activeStorageStamp(); ok && curID == ownedStorageID && curGen == ownedKeptGen {
				a.setLastOwnedMocks(ownedStorageID, ownedKeptGen, owned)
			}
		}
		a.setOpenTestAbsentHeaders(openTestIDOf(params), params.AbsentPropagatedHeaders, params.AbsentHopMintedHeaders, params.AbsentMintedAgentKeys, params.ExcusedAbsentHeaderNames, params.TolerateAbsentHeaderKeys && !provenswitch.On())
		inbReq := params.TestRequest
		if inbReq == nil {
			inbReq = params.OpenTestRequest
		}
		if inbReq != nil && inbSetter != nil {
			inbSetter.SetInboundTestRequest(inbReq)
		}
		return nil
	default:
		cachedOwned, refusedOwned := a.takeLastOwnedMocks()
		a.scopeMu.Lock()
		// A pass of the set's run that ended passed the test cases it
		// skipped after the last one it opened (models.ExactServing.Passed).
		a.passTests(ex.Passed)
		pool := append([]string(nil), a.testPool...)
		a.scopeMu.Unlock()
		if err := a.serveWorkerExactly(es); err != nil {
			return err
		}
		// Exact serving's pool call begins no test: replace the active absent
		// agent-header sets with nil before pool/ahead mocks go live so
		// the previous test's values never leak into between-test calls.
		a.setOpenTestAbsentHeaders("", nil, nil, nil, nil, false)
		if err := a.servePoolAheadAndTrailing(es, pool, ex.Ahead, ex.Trailing, cachedOwned, refusedOwned); err != nil {
			return err
		}
		return unknown
	}
}

// ReleaseExactTest releases test's pre-send gate on the proxy with the
// request-send cutoff notBefore and reclaims any owned recording of test
// claimed strictly before notBefore.
func (a *Agent) ReleaseExactTest(ctx context.Context, test string, notBefore time.Time) error {
	es, err := a.exactServer()
	if err != nil {
		return nil
	}
	if pr, ok := es.(coreAgent.ExactTestPreSendReleaser); ok {
		return pr.ReleaseExactTest(test, notBefore)
	}
	return nil
}

// loadKeptLearning puts what the replay keeps of the set's first-cycle
// learning (states, models.MockFilterParams.Learned) on every recording the
// agent's store hands out from now on: each resident one it holds learning
// for is replaced by a merged copy (learn.KeptLearning.Onto), and each read
// from the on-disk store is merged as it is decoded (DiskMocks.SetOnLoad).
// A test's own recordings, read by name as it opens (mocksByName), are so
// served as the next keploy test reads them once the learning is persisted.
// The recordings the proxy staged at the set's start (the pool's, the worker
// scope's) carry it as the proxy hands them out (KeptLearningSetter). A
// proxy that cannot is refused before anything is loaded: the retry cycles
// would be served the staged recordings without what was learned on them.
// The next set's store (StoreMocks) comes without it, and so does the
// proxy's next staging (SetLearnEnded(false)).
func (a *Agent) loadKeptLearning(states []models.MockState) error {
	kept := learn.NewKeptLearning(states)
	if kept == nil {
		return nil
	}
	ks, ok := a.Proxy.(coreAgent.KeptLearningSetter)
	if !ok {
		return errors.New("this keploy agent's proxy cannot serve the staged recordings (the pool's, the worker scope's) what the first cycle learned: it has no kept-learning capability; run the keploy agent of this keploy version")
	}
	v, ok := a.clientMocks.Load(uint64(0))
	s, _ := v.(*ClientMockStorage)
	if !ok || s == nil {
		return errors.New("no mocks are loaded")
	}
	if err := ks.SetKeptLearning(kept); err != nil {
		return err
	}
	s.mu.Lock()
	for _, tier := range [][]*models.Mock{s.filtered, s.unfiltered} {
		for i, m := range tier {
			tier[i] = kept.Onto(m)
		}
	}
	disk := s.diskMocks
	unfDisk := s.unfilteredDisk
	s.keptGen++
	s.mu.Unlock()
	if disk != nil {
		disk.SetOnLoad(kept.Into)
	}
	if unfDisk != nil {
		unfDisk.SetOnLoad(kept.Into)
	}
	a.invalidateStagedUnfiltered()
	if r, ok := a.Proxy.(exactPoolWindowKeptResetter); ok {
		r.ResetExactPoolWindowForKeptLearning()
	}
	a.clearConcurrentMocks()
	a.clearLastOwnedMocks()
	return nil
}

func (a *Agent) clearConcurrentMocks() {
	a.concurrentMocksMu.Lock()
	a.concurrentMocks = nil
	a.concurrentMocksStorageID = 0
	a.concurrentMocksKeptGen = 0
	a.concurrentMocksMu.Unlock()
}

func (a *Agent) activeStorageStamp() (storageID, keptGen uint64, ok bool) {
	v, loaded := a.clientMocks.Load(uint64(0))
	s, _ := v.(*ClientMockStorage)
	if !loaded || s == nil {
		return 0, 0, false
	}
	s.mu.RLock()
	storageID, keptGen = s.id, s.keptGen
	s.mu.RUnlock()
	return storageID, keptGen, true
}

func (a *Agent) clearLastOwnedMocks() {
	a.lastOwnedMu.Lock()
	a.lastOwnedMocks = nil
	a.lastOwnedStorageID = 0
	a.lastOwnedKeptGen = 0
	a.lastOwnedMu.Unlock()
}

func (a *Agent) setLastOwnedMocks(storageID, keptGen uint64, owned []*models.Mock) {
	m := make(map[string]*models.Mock, len(owned))
	for _, mk := range owned {
		if mk != nil && mk.Name != "" {
			if _, exists := m[mk.Name]; !exists {
				m[mk.Name] = mk
			}
		}
	}
	a.lastOwnedMu.Lock()
	a.lastOwnedStorageID = storageID
	a.lastOwnedKeptGen = keptGen
	a.lastOwnedMocks = m
	a.lastOwnedMu.Unlock()
}

func (a *Agent) takeLastOwnedMocks() (cached map[string]*models.Mock, refused map[string]struct{}) {
	a.lastOwnedMu.Lock()
	prev := a.lastOwnedMocks
	prevID := a.lastOwnedStorageID
	prevGen := a.lastOwnedKeptGen
	a.lastOwnedMocks = nil
	a.lastOwnedStorageID = 0
	a.lastOwnedKeptGen = 0
	a.lastOwnedMu.Unlock()
	if len(prev) == 0 {
		return nil, nil
	}
	v, ok := a.clientMocks.Load(uint64(0))
	s, _ := v.(*ClientMockStorage)
	if !ok || s == nil {
		return nil, nil
	}
	s.mu.RLock()
	match := s.id == prevID && s.keptGen == prevGen
	if match && len(s.refused) > 0 {
		refused = make(map[string]struct{}, len(s.refused))
		for n := range s.refused {
			refused[n] = struct{}{}
		}
	}
	s.mu.RUnlock()
	if !match {
		return nil, nil
	}
	return prev, refused
}

func requiredWorkerNames(entries []models.MockEntry) []string {
	if len(entries) == 0 {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.Name == "" {
			continue
		}
		// Optional workers (both placed gap entries and Place=="" legacy
		// optional entries) and placed between-test gap entries (Place != "",
		// e.g. DeriveWindowMappings) are already in ExactPoolWindow's alsoLoad
		// set: key-paged kinds load lazily on demand, non-key-paged kinds load
		// 100% eagerly via the per-kind loop, and protocol-phase/window-pinned/
		// keyless entries load eagerly via their bounded passes. Keeping them
		// out of exactPinnedNames prevents large outside-test sets from falling
		// back to eager RAM.
		if e.Optional || e.Place != "" {
			continue
		}
		out = append(out, e.Name)
	}
	return out
}

// nonLazyPoolBackgroundNames excludes background names that are already covered
// by ExactPoolWindow's lazy poolNames set (ex.Pool entries and optional or
// placed ex.Worker entries).
func nonLazyPoolBackgroundNames(bg []string, worker []models.MockEntry, pool []string) []string {
	if len(bg) == 0 || (len(worker) == 0 && len(pool) == 0) {
		return bg
	}
	var lazy map[string]struct{}
	for _, e := range worker {
		if e.Name != "" && (e.Optional || e.Place != "") {
			if lazy == nil {
				lazy = make(map[string]struct{}, len(worker)+len(pool))
			}
			lazy[e.Name] = struct{}{}
		}
	}
	for _, n := range pool {
		if n != "" {
			if lazy == nil {
				lazy = make(map[string]struct{}, len(pool))
			}
			lazy[n] = struct{}{}
		}
	}
	if len(lazy) == 0 {
		return bg
	}
	out := make([]string, 0, len(bg))
	for _, n := range bg {
		if _, skip := lazy[n]; skip {
			continue
		}
		out = append(out, n)
	}
	return out
}

func nonPoolBackgroundNames(bg, pool []string) []string {
	return nonLazyPoolBackgroundNames(bg, nil, pool)
}

// nonOptionalBackgroundNames filters out optional worker entries (both placed
// promoted gap entries and legacy Optional:true boot entries) that replay's
// BackgroundMocks echoes alongside ex.Worker, so large optional pools stay lazy
// on ExactPoolWindow instead of bloating MockManager.background.
func nonOptionalBackgroundNames(bg []string, worker []models.MockEntry) []string {
	if len(bg) == 0 || len(worker) == 0 {
		return bg
	}
	var optional map[string]struct{}
	for _, e := range worker {
		if e.Name != "" && e.Optional {
			if optional == nil {
				optional = make(map[string]struct{}, len(worker))
			}
			optional[e.Name] = struct{}{}
		}
	}
	if len(optional) == 0 {
		return bg
	}
	out := make([]string, 0, len(bg))
	for _, n := range bg {
		if _, skip := optional[n]; skip {
			continue
		}
		out = append(out, n)
	}
	return out
}

// lazyWorkerNameSet returns the set of worker mock names that stay lazy on
// ExactPoolWindow (optional promoted gap entries and placed between-test gap
// entries where Place != ""), or nil when none are present.
func lazyWorkerNameSet(worker []models.MockEntry) map[string]struct{} {
	var lazy map[string]struct{}
	for _, e := range worker {
		if e.Name != "" && (e.Optional || e.Place != "") {
			if lazy == nil {
				lazy = make(map[string]struct{}, len(worker))
			}
			lazy[e.Name] = struct{}{}
		}
	}
	return lazy
}

// optionalWorkerNameSet returns the set of optional promoted gap worker mock
// names in worker, or nil when none are marked Optional.
func optionalWorkerNameSet(worker []models.MockEntry) map[string]struct{} {
	var optional map[string]struct{}
	for _, e := range worker {
		if e.Name != "" && e.Optional {
			if optional == nil {
				optional = make(map[string]struct{}, len(worker))
			}
			optional[e.Name] = struct{}{}
		}
	}
	return optional
}

// nonStartupBackgroundNames removes names that appear solely as plain
// StartupMocks from bg so required background pins stay distinct from large
// pre-cutoff startup bands (> unfilteredResidentLimit) kept off-heap on
// ExactPoolWindow.
func nonStartupBackgroundNames(bg, startup []string) []string {
	if len(bg) == 0 || len(startup) == 0 {
		return bg
	}
	st := make(map[string]struct{}, len(startup))
	for _, n := range startup {
		if n != "" {
			st[n] = struct{}{}
		}
	}
	if len(st) == 0 {
		return bg
	}
	out := make([]string, 0, len(bg))
	for _, n := range bg {
		if _, isStart := st[n]; isStart {
			continue
		}
		out = append(out, n)
	}
	return out
}

// filterBackgroundNamesForExactPoolWindow narrows BackgroundMocks seeded into
// MockManager.background when ExactPoolWindow is active. Every required
// background name (!optionalBg and, when !preCutoffOffHeap, !startup) and every
// optional/startup background mock whose kind is not ExactPoolKeyPagedKind (for
// example HTTP/2, MongoDB, gRPC, Redis, or Generic) stays intact, while
// optional key-paged gap mocks and (when preCutoffOffHeap is true) key-paged
// non-pinned StartupMocks are omitted from the in-memory background slice and
// served/classified on demand via ExactPoolWindow's keyed disk index. The
// second return value lists omitted StartupMocks names so
// exactView.startupOwned stays byte-identical in open tests without decoding
// their bodies into RAM.
// exactPoolEntryPinned reports whether an on-disk entry must stay eagerly
// pinned resident on ExactPoolWindow rather than paged off-heap.
//   - Window-key-paged kinds (HTTP, MySQL, DNS) honor WindowKeyExtractor's Pinned bit.
//   - Request-key-paged kinds (RegisterExactPoolRequestKeyKind + RegisterRequestKeys)
//     honor ReqKeyPinned (universally pinned: read-through, undated, odd-time,
//     models.IsWindowPinned; or keyless), NOT WindowKeyExtractor's curated-read pin.
//   - All other kinds stay eagerly pinned.
func exactPoolEntryPinned(meta proxyPkg.OffHeapEntryMeta, hasWindowKeyIndex bool) bool {
	if meta.ProtocolPhase {
		return true
	}
	if proxyPkg.ExactPoolWindowKeyKind(meta.Kind) {
		return meta.Pinned || !hasWindowKeyIndex
	}
	if integrations.ExactPoolRequestKeyKind(meta.Kind) && models.HasRequestKeys(meta.Kind) {
		return meta.ReqKeyPinned
	}
	return true
}

func filterBackgroundNamesForExactPoolWindow(
	allBg []string,
	optionalBg map[string]struct{},
	startup []string,
	workerRules []string,
	preCutoffOffHeap bool,
	cutoff time.Time,
	limit int,
	disk, unfDisk *proxyPkg.DiskMocks,
	residentFiltered, residentUnfiltered []*models.Mock,
) ([]string, []string) {
	if limit <= 0 || len(allBg) <= limit || (len(optionalBg) == 0 && !preCutoffOffHeap) {
		return allBg, nil
	}
	var startupSet map[string]struct{}
	if preCutoffOffHeap && len(startup) > 0 {
		startupSet = make(map[string]struct{}, len(startup))
		for _, n := range startup {
			if n != "" {
				startupSet[n] = struct{}{}
			}
		}
	}
	var workerRuleSet map[string]struct{}
	if len(workerRules) > 0 {
		workerRuleSet = make(map[string]struct{}, len(workerRules))
		for _, n := range workerRules {
			if n != "" {
				workerRuleSet[n] = struct{}{}
			}
		}
	}
	var cutoffNano int64
	hasCutoff := preCutoffOffHeap && !cutoff.IsZero()
	if hasCutoff {
		cutoffNano = cutoff.UnixNano()
	}
	var resKind map[string]models.Kind
	if len(residentFiltered) > 0 || len(residentUnfiltered) > 0 {
		resKind = make(map[string]models.Kind, len(residentFiltered)+len(residentUnfiltered))
		for _, list := range [][]*models.Mock{residentFiltered, residentUnfiltered} {
			for _, mk := range list {
				if mk != nil && mk.Name != "" && mk.Kind != "" {
					if _, exists := resKind[mk.Name]; !exists {
						resKind[mk.Name] = mk.Kind
					}
				}
			}
		}
	}
	type bgMeta struct {
		kind              models.Kind
		pinned            bool
		preCutoff         bool
		startupDeclarable bool
		store             *proxyPkg.DiskMocks
	}
	lookupMeta := func(name string) bgMeta {
		if disk != nil {
			if meta, ok, err := disk.LookupEntryMetaByName(name); err == nil && ok && meta.Kind != "" {
				pinned := exactPoolEntryPinned(meta, disk.HasWindowKeyIndex())
				pre := hasCutoff && (meta.PlaceTsNano == 0 || meta.PlaceTsNano < cutoffNano)
				return bgMeta{kind: meta.Kind, pinned: pinned, preCutoff: pre, startupDeclarable: meta.StartupDeclarable, store: disk}
			}
		}
		if unfDisk != nil {
			if meta, ok, err := unfDisk.LookupEntryMetaByName(name); err == nil && ok && meta.Kind != "" {
				pinned := exactPoolEntryPinned(meta, unfDisk.HasWindowKeyIndex())
				pre := hasCutoff && (meta.PlaceTsNano == 0 || meta.PlaceTsNano < cutoffNano)
				return bgMeta{kind: meta.Kind, pinned: pinned, preCutoff: pre, startupDeclarable: meta.StartupDeclarable, store: unfDisk}
			}
		}
		if resKind != nil {
			if k, ok := resKind[name]; ok {
				return bgMeta{kind: k, pinned: true}
			}
		}
		return bgMeta{pinned: true}
	}

	sessionCallsOn := models.SessionCallsDeclared()
	initCap := len(allBg)
	if initCap > limit {
		initCap = limit
	}
	seen := make(map[string]struct{}, initCap)
	out := make([]string, 0, initCap)
	var omittedStartup []string
	add := func(name string) {
		if name == "" {
			return
		}
		if _, dup := seen[name]; dup {
			return
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	var sessionCallCheckByStore map[*proxyPkg.DiskMocks][]string
	for _, n := range allBg {
		if n == "" {
			continue
		}
		if _, isRule := workerRuleSet[n]; isRule {
			add(n)
			continue
		}
		_, isOpt := optionalBg[n]
		_, isStart := startupSet[n]
		bm := lookupMeta(n)
		eligibleOffHeap := isOpt || isStart || bm.preCutoff
		if !eligibleOffHeap || bm.kind == "" || !proxyPkg.ExactPoolKeyPagedKind(bm.kind) || bm.pinned {
			add(n)
			continue
		}
		// Only plain startup: recordings whose kind/shape is StartupDeclarable
		// and not served as a declared sessionCall become startupOwned in open
		// tests (matching backgroundRecordingsOf's Startup bit). Never mark
		// unlisted derived pre-cutoff worker entries as startupOwned.
		if isStart && bm.startupDeclarable {
			if sessionCallsOn && bm.store != nil {
				if sessionCallCheckByStore == nil {
					sessionCallCheckByStore = make(map[*proxyPkg.DiskMocks][]string, 2)
				}
				sessionCallCheckByStore[bm.store] = append(sessionCallCheckByStore[bm.store], n)
				continue
			}
			omittedStartup = append(omittedStartup, n)
		}
	}
	if len(sessionCallCheckByStore) > 0 {
		for st, names := range sessionCallCheckByStore {
			mks, err := st.LoadByNames(names)
			if err != nil {
				omittedStartup = append(omittedStartup, names...)
				continue
			}
			servedAsSession := make(map[string]struct{}, len(mks))
			for _, mk := range mks {
				if mk != nil && mk.ServedAsSessionCall() {
					servedAsSession[mk.Name] = struct{}{}
				}
			}
			for _, n := range names {
				if _, skip := servedAsSession[n]; !skip {
					omittedStartup = append(omittedStartup, n)
				}
			}
		}
	}
	if !preCutoffOffHeap {
		for _, n := range startup {
			if len(out) >= limit {
				break
			}
			add(n)
		}
	}
	return out, omittedStartup
}

func exactStagePinnedNames(nameLists ...[]string) []string {
	total := 0
	for _, list := range nameLists {
		total += len(list)
	}
	if total == 0 {
		return nil
	}
	seen := make(map[string]struct{}, total)
	out := make([]string, 0, total)
	for _, list := range nameLists {
		for _, n := range list {
			if n == "" {
				continue
			}
			if _, dup := seen[n]; dup {
				continue
			}
			seen[n] = struct{}{}
			out = append(out, n)
		}
	}
	return out
}

// exactStageWindowPinnedNames expands the base exact-stage pinned names
// (worker, worker-rule, background, startup) with protocol-phase, declared
// staged-at-staging, and bounded pre-first-test startup mocks from unfDisk
// using metadata-only RangeTimes (no full body decode), so none of them can
// fall outside or be evicted from a bounded UnfilteredWindow while large
// pre-cutoff stress pools (> unfilteredResidentLimit) stay bounded by the
// 32 MiB window.
func exactStageWindowPinnedNames(unfDisk *proxyPkg.DiskMocks, params models.MockFilterParams, basePinned []string) ([]string, error) {
	seen := make(map[string]struct{}, len(basePinned))
	out := make([]string, 0, len(basePinned))
	add := func(name string) {
		if name == "" {
			return
		}
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	for _, n := range basePinned {
		add(n)
	}
	if len(params.StartupMocks) <= unfilteredResidentLimit {
		for _, n := range params.StartupMocks {
			add(n)
		}
	}
	cutoff, hasCutoff := stagingStartupCutoff(params)
	if unfDisk != nil {
		// Bound both protocolPhase (which models.IsProtocolPhase sets true for
		// every stated lifetime:session HTTP mock) and non-zero pre-cutoff
		// startup names by unfilteredResidentLimit (1024). Non-windowed kinds
		// (DNS, DBs, Redis, gRPC, Generic) and undated/read-through mocks are
		// already pinned unconditionally by integrations.ExtractWindowKeys,
		// while huge lifetime:session HTTP stress pools (>1024) stay bounded by
		// the 32 MiB UnfilteredWindow instead of pinning the entire corpus.
		var extra []string
		extraOverflow := false
		if err := unfDisk.RangeTimes(func(name string, place time.Time, protocolPhase bool, _ string) bool {
			if protocolPhase || (hasCutoff && !place.IsZero() && place.Before(cutoff)) {
				if !extraOverflow {
					if len(extra) >= unfilteredResidentLimit {
						extra = nil
						extraOverflow = true
					} else {
						extra = append(extra, name)
					}
				}
			}
			return true
		}); err != nil {
			return nil, err
		}
		for _, n := range extra {
			add(n)
		}
		if hasCutoff && models.StagedAtStagingRegistered() {
			staged, err := unfDisk.LoadStaged(cutoff, params.BeforeTime)
			if err != nil {
				return nil, err
			}
			for _, m := range staged {
				if m != nil {
					add(m.Name)
				}
			}
		}
	}
	return out, nil
}

// loadExactStagePoolPinned loads only the bounded resident slice from per-test
// disk when ExactPoolWindow keeps a large outside-test pool lazily on disk:
// pre-cutoff boot mocks (when <= unfilteredResidentLimit), declared
// staged-at-staging mocks, explicit pinned names (required workers, startup,
// background, worker-rules), bounded protocol-phase entries, and bounded
// window-pinned entries of window-evictable kinds (such as HTTP variables,
// learned URLs, OpenAtStop, ExpectContinueRefused, SQS, and MySQL handshakes).
// exactPinnedBreakdown records the per-source counts contributing to
// exactPinnedNames so eager-staging fallback logs identify which list
// caused any pinned_names_overflow or protocol_phase_overflow without guessing.
type exactPinnedBreakdown struct {
	stagePath       string
	requiredWorkers int
	workerRules     int
	background      int
	startup         int
}

func (a *Agent) loadExactStagePoolPinned(disk *proxyPkg.DiskMocks, params models.MockFilterParams, exactPinnedNames, alsoLoad []string, preCutoffOffHeap bool) ([]*models.Mock, string, int, int, error) {
	// Never silently discard required pins (post-cutoff required workers,
	// worker-rules, non-startup background mocks, and -- when !preCutoffOffHeap --
	// plain StartupMocks): if they exceed the residency limit, fall back to
	// eager staging cleanly with an explicit reason. When preCutoffOffHeap is
	// true (> unfilteredResidentLimit pre-cutoff startup mocks), pre-cutoff
	// recordings of key-paged kinds keep their names required in ex.Worker and
	// poolNames while only their decoded bodies stay off-heap on ExactPoolWindow
	// (decided by on-disk timestamp/lifetime, whether listed in StartupMocks,
	// derived in Exact.Worker with Place=="", or unlisted), while explicit
	// WorkerRuleMocks, post-cutoff required workers, protocol-phase,
	// window-pinned/keyless, and non-key-paged mocks stay eagerly pinned.
	cutoff, hasCutoff := stagingStartupCutoff(params)
	var effectivePinned []string
	if preCutoffOffHeap && hasCutoff {
		cutoffNano := cutoff.UnixNano()
		var workerRuleSet map[string]struct{}
		if len(params.WorkerRuleMocks) > 0 {
			workerRuleSet = make(map[string]struct{}, len(params.WorkerRuleMocks))
			for _, n := range params.WorkerRuleMocks {
				if n != "" {
					workerRuleSet[n] = struct{}{}
				}
			}
		}
		effectivePinned = make([]string, 0, len(exactPinnedNames))
		for _, n := range exactPinnedNames {
			if n == "" {
				continue
			}
			if _, isRule := workerRuleSet[n]; isRule {
				effectivePinned = append(effectivePinned, n)
				continue
			}
			meta, ok, metaErr := disk.LookupEntryMetaByName(n)
			if metaErr != nil {
				return nil, "", 0, 0, metaErr
			}
			if !ok || meta.Kind == "" || !proxyPkg.ExactPoolKeyPagedKind(meta.Kind) ||
				exactPoolEntryPinned(meta, disk.HasWindowKeyIndex()) ||
				(meta.PlaceTsNano != 0 && meta.PlaceTsNano >= cutoffNano) {
				effectivePinned = append(effectivePinned, n)
			}
		}
	} else {
		effectivePinned = exactPinnedNames
		if !preCutoffOffHeap && len(params.StartupMocks) > 0 {
			effectivePinned = exactStagePinnedNames(exactPinnedNames, params.StartupMocks)
		}
	}
	if len(effectivePinned) > unfilteredResidentLimit {
		return nil, "pinned_names_overflow", len(effectivePinned), 0, nil
	}
	var loaded []*models.Mock
	if hasCutoff {
		if !preCutoffOffHeap {
			startup, err := disk.LoadBefore(cutoff)
			if err != nil {
				return nil, "", len(effectivePinned), 0, err
			}
			loaded = append(loaded, startup...)
		}
		if models.StagedAtStagingRegistered() {
			staged, err := disk.LoadStaged(cutoff, params.BeforeTime)
			if err != nil {
				return nil, "", len(effectivePinned), 0, err
			}
			loaded = append(loaded, staged...)
		}
	}
	have := make(map[string]struct{}, len(loaded))
	for _, m := range loaded {
		if m != nil && m.Name != "" {
			have[m.Name] = struct{}{}
		}
	}
	var want []string
	seenWant := make(map[string]struct{})
	addWant := func(name string) {
		if name == "" {
			return
		}
		if _, ok := have[name]; ok {
			return
		}
		if _, ok := seenWant[name]; ok {
			return
		}
		seenWant[name] = struct{}{}
		want = append(want, name)
	}
	for _, n := range effectivePinned {
		addWant(n)
	}
	var protoNames []string
	protoOverflow := false
	if err := disk.RangeTimes(func(name string, _ time.Time, protocolPhase bool, _ string) bool {
		if protocolPhase {
			if len(protoNames) >= unfilteredResidentLimit {
				protoOverflow = true
				return false
			}
			protoNames = append(protoNames, name)
		}
		return true
	}); err != nil {
		return nil, "", len(effectivePinned), 0, err
	}
	// Never silently drop protocol-phase mocks (handshakes/auth/prepares).
	if protoOverflow {
		return nil, "protocol_phase_overflow", len(effectivePinned), len(protoNames) + 1, nil
	}
	for _, n := range protoNames {
		addWant(n)
	}
	if len(want) > 0 {
		named, err := disk.LoadByNames(want)
		if err != nil {
			return nil, "", len(effectivePinned), len(protoNames), err
		}
		for _, m := range named {
			if m != nil && m.Name != "" {
				have[m.Name] = struct{}{}
			}
		}
		loaded = append(loaded, named...)
	}
	// Load window-pinned entries ONLY for window-key-paged kinds (HTTP, MySQL, DNS).
	// If pinned entries exceed the limit, fall back to eager staging rather
	// than silently dropping pinned mocks (HTTP variables, OpenAtStop, MySQL
	// handshakes, SQS, etc.).
	evictablePinned, overflow, err := disk.LoadPinnedForKindsWithIdx(proxyPkg.ExactPoolWindowKeyKind, unfilteredResidentLimit)
	if err != nil {
		return nil, "", len(effectivePinned), len(protoNames), err
	}
	if overflow {
		return nil, "window_pinned_overflow", len(effectivePinned), len(protoNames), nil
	}
	for _, im := range evictablePinned {
		if im.Mock == nil {
			continue
		}
		if im.Mock.Name != "" {
			if _, dup := have[im.Mock.Name]; dup {
				continue
			}
			have[im.Mock.Name] = struct{}{}
		}
		loaded = append(loaded, im.Mock)
	}
	// For kinds opted into request-key paging (RegisterExactPoolRequestKeyKind),
	// load every keyless recording (diskKeyless: handshakes, auth, pings, etc.)
	// eagerly; fall back to eager staging on > 1,024 overflow.
	keylessPinned, kOverflow, err := disk.LoadKeylessForKindsWithIdx(integrations.ExactPoolRequestKeyKind, unfilteredResidentLimit)
	if err != nil {
		return nil, "", len(effectivePinned), len(protoNames), err
	}
	if kOverflow {
		return nil, "keyless_pinned_overflow", len(effectivePinned), len(protoNames), nil
	}
	for _, im := range keylessPinned {
		if im.Mock == nil {
			continue
		}
		if im.Mock.Name != "" {
			if _, dup := have[im.Mock.Name]; dup {
				continue
			}
			have[im.Mock.Name] = struct{}{}
		}
		loaded = append(loaded, im.Mock)
	}
	reqKeyPinned, rkOverflow, err := disk.LoadReqKeyPinnedForKindsWithIdx(func(k models.Kind) bool {
		return !proxyPkg.ExactPoolWindowKeyKind(k) && integrations.ExactPoolRequestKeyKind(k) && models.HasRequestKeys(k)
	}, unfilteredResidentLimit)
	if err != nil {
		return nil, "", len(effectivePinned), len(protoNames), err
	}
	if rkOverflow {
		return nil, "reqkey_pinned_overflow", len(effectivePinned), len(protoNames), nil
	}
	for _, im := range reqKeyPinned {
		if im.Mock == nil {
			continue
		}
		if im.Mock.Name != "" {
			if _, dup := have[im.Mock.Name]; dup {
				continue
			}
			have[im.Mock.Name] = struct{}{}
		}
		loaded = append(loaded, im.Mock)
	}
	// Per-kind safety: ONLY key-paged kinds (HTTP, MySQL, DNS, and opted-in
	// request-key kinds) stay off-heap on ExactPoolWindow. Every non-key-paged
	// kind (PostgreSQL, MongoDB, Redis/Generic, HTTP/2, gRPC, Kafka, etc.)
	// stays 100% eagerly loaded for all pool/worker/pre-cutoff entries so zero
	// outside recordings can ever be dropped in mixed-protocol sets.
	var alsoSet map[string]struct{}
	var startupSet map[string]struct{}
	var cutoffNano int64
	if preCutoffOffHeap && hasCutoff {
		cutoffNano = cutoff.UnixNano()
	}
	for _, k := range disk.KindsPresent() {
		if proxyPkg.ExactPoolKeyPagedKind(k) || disk.CountByKind(k) <= 0 {
			continue
		}
		if alsoSet == nil && len(alsoLoad) > 0 {
			alsoSet = make(map[string]struct{}, len(alsoLoad))
			for _, n := range alsoLoad {
				if n != "" {
					alsoSet[n] = struct{}{}
				}
			}
		}
		if startupSet == nil && preCutoffOffHeap && len(params.StartupMocks) > 0 {
			startupSet = make(map[string]struct{}, len(params.StartupMocks))
			for _, n := range params.StartupMocks {
				if n != "" {
					startupSet[n] = struct{}{}
				}
			}
		}
		kindMocks, kerr := disk.LoadKindMatchingWithIdx(k, func(_ int, name string, placeTsNano int64) bool {
			if name != "" {
				if _, already := have[name]; already {
					return false
				}
				if _, inAlso := alsoSet[name]; inAlso {
					return true
				}
				if _, inStartup := startupSet[name]; inStartup {
					return true
				}
			}
			return preCutoffOffHeap && (placeTsNano == 0 || placeTsNano < cutoffNano)
		})
		if kerr != nil {
			return nil, "", len(effectivePinned), len(protoNames), kerr
		}
		for _, im := range kindMocks {
			if im.Mock == nil {
				continue
			}
			if im.Mock.Name != "" {
				if _, dup := have[im.Mock.Name]; dup {
					continue
				}
				have[im.Mock.Name] = struct{}{}
			}
			loaded = append(loaded, im.Mock)
		}
	}
	return loaded, "", len(effectivePinned), len(protoNames), nil
}

// loadExactStageUnfiltered reads from unfDisk only what exact serving stages
// eagerly into memory: pre-first-test startup mocks, declared
// staged-at-staging mocks, every protocol-phase mock, and the set's pool,
// worker-scope, and background names. Test-owned session mocks stay on
// unfDisk until their owning test opens (mocksByName); if an app start-up
// call misses the staged OutsideTestPool before test-1 opens and no
// UnfilteredWindow is active, the caller streams RangeRecordedSet(kind, visit)
// one recording at a time (no entry cap, warning on read error) and
// resolveOutsideStagedIn admits only the single winning hit into st.admitted.
// When a huge pool engages the 32 MiB UnfilteredWindow,
// exactStageWindowPinnedNames caps protocol-phase and pre-first-test pins at
// 1,024 while non-windowed kinds remain pinned via ExtractWindowKeys and
// windowed kinds admit on demand via EnsureWindowCohort.
func (a *Agent) loadExactStageUnfiltered(unfDisk *proxyPkg.DiskMocks, resident []*models.Mock, params models.MockFilterParams, alsoLoad []string) ([]*models.Mock, error) {
	var loaded []*models.Mock
	if cutoff, ok := stagingStartupCutoff(params); ok {
		startup, err := unfDisk.LoadBefore(cutoff)
		if err != nil {
			return nil, err
		}
		loaded = append(loaded, startup...)
		if models.StagedAtStagingRegistered() {
			staged, err := unfDisk.LoadStaged(cutoff, params.BeforeTime)
			if err != nil {
				return nil, err
			}
			loaded = append(loaded, staged...)
		}
	}
	have := make(map[string]struct{}, len(resident)+len(loaded))
	for _, list := range [][]*models.Mock{resident, loaded} {
		for _, m := range list {
			if m != nil && m.Name != "" {
				have[m.Name] = struct{}{}
			}
		}
	}
	var want []string
	seenWant := make(map[string]struct{})
	addWant := func(name string) {
		if name == "" {
			return
		}
		if _, ok := have[name]; ok {
			return
		}
		if _, ok := seenWant[name]; ok {
			return
		}
		seenWant[name] = struct{}{}
		want = append(want, name)
	}
	if err := unfDisk.RangeTimes(func(name string, _ time.Time, protocolPhase bool, _ string) bool {
		if protocolPhase {
			addWant(name)
		}
		return true
	}); err != nil {
		return nil, err
	}
	for _, list := range [][]string{alsoLoad, params.WorkerRuleMocks, params.BackgroundMocks, params.StartupMocks} {
		for _, n := range list {
			addWant(n)
		}
	}
	if len(want) > 0 {
		named, err := unfDisk.LoadByNames(want)
		if err != nil {
			return nil, err
		}
		loaded = append(loaded, named...)
	}
	return loaded, nil
}

// loadConcurrentTestMocks loads owned and shared concurrent recordings for a
// concurrent test, reusing decoded mocks from the previous concurrent test in
// the same staging epoch (storageID + keptGen) via ShallowCopy so overlapping
// large payloads are not repeatedly gob-decoded on every test open.
func (a *Agent) loadConcurrentTestMocks(testName string, ownedNames, concNames []string) (owned, cands []*models.Mock, err error) {
	v, ok := a.clientMocks.Load(uint64(0))
	s, _ := v.(*ClientMockStorage)
	if !ok || s == nil {
		return nil, nil, fmt.Errorf("serve %s its own mocks: no mocks are loaded", testName)
	}
	s.mu.RLock()
	storageID := s.id
	keptGen := s.keptGen
	refused := make(map[string]struct{}, len(s.refused))
	for n := range s.refused {
		refused[n] = struct{}{}
	}
	s.mu.RUnlock()

	a.concurrentMocksMu.Lock()
	var prev map[string]*models.Mock
	if a.concurrentMocksStorageID == storageID && a.concurrentMocksKeptGen == keptGen {
		prev = a.concurrentMocks
	}
	a.concurrentMocksMu.Unlock()

	resolve := func(names []string, extra map[string]*models.Mock, errPrefix string) (map[string]*models.Mock, map[string]*models.Mock, error) {
		if len(names) == 0 {
			return nil, nil, nil
		}
		base := make(map[string]*models.Mock, len(names))
		var misses []string
		seenMiss := make(map[string]struct{})
		for _, n := range names {
			if _, isRef := refused[n]; isRef {
				continue
			}
			if _, ok := base[n]; ok {
				continue
			}
			if extra != nil {
				if mk := extra[n]; mk != nil {
					base[n] = mk
					continue
				}
			}
			if prev != nil {
				if mk := prev[n]; mk != nil {
					base[n] = mk
					continue
				}
			}
			if _, dup := seenMiss[n]; !dup {
				seenMiss[n] = struct{}{}
				misses = append(misses, n)
			}
		}
		if len(misses) > 0 {
			loaded, loadErr := a.mocksByName(misses)
			if loadErr != nil {
				return nil, nil, fmt.Errorf("%s: %w", errPrefix, loadErr)
			}
			for n, mk := range loaded {
				if mk != nil {
					base[n] = mk
				}
			}
		}
		copies := make(map[string]*models.Mock, len(base))
		for n, mk := range base {
			copies[n] = mk.ShallowCopy()
		}
		return base, copies, nil
	}

	ownedBase, ownedCopies, err := resolve(ownedNames, nil, fmt.Sprintf("serve %s its own mocks", testName))
	if err != nil {
		return nil, nil, err
	}
	concBase, concCopies, err := resolve(concNames, ownedBase, fmt.Sprintf("serve %s the recordings it shares", testName))
	if err != nil {
		return nil, nil, err
	}

	next := make(map[string]*models.Mock, len(ownedBase)+len(concBase))
	for n, mk := range ownedBase {
		next[n] = mk
	}
	for n, mk := range concBase {
		next[n] = mk
	}
	a.concurrentMocksMu.Lock()
	// Only publish if storage was not replaced underneath us.
	if cur, ok := a.clientMocks.Load(uint64(0)); ok {
		if cs, _ := cur.(*ClientMockStorage); cs == s {
			s.mu.RLock()
			sameGen := s.keptGen == keptGen
			s.mu.RUnlock()
			if sameGen {
				a.concurrentMocksStorageID = storageID
				a.concurrentMocksKeptGen = keptGen
				a.concurrentMocks = next
			}
		}
	}
	a.concurrentMocksMu.Unlock()

	if len(ownedNames) > 0 {
		owned = testMocks(ownedNames, ownedCopies)
	}
	if len(concNames) > 0 {
		cands = testMocksInOrder(concNames, concCopies)
	}
	return owned, cands, nil
}

func (a *Agent) serveTestConcurrentlyPreloaded(es coreAgent.ExactServer, ex *models.ExactServing, owned, cands []*models.Mock, open *opening) error {
	cs, ok := es.(coreAgent.ExactConcurrentServer)
	if !ok {
		return fmt.Errorf("this keploy agent's proxy cannot serve %s the recordings it shares with the tests that ran beside it", ex.Test)
	}
	if open != nil {
		return cs.OpenExactTestConcurrent(ex.Test, owned, cands, open.given)
	}
	return cs.ServeExactTestConcurrent(ex.Test, owned, cands)
}

// serveTestConcurrently opens ex.Test with owned and the recordings it shares
// with the tests that ran beside it at record time (ex.Concurrent, keploy
// record's full round), when the proxy serves them
// (coreAgent.ExactConcurrentServer), and with open begins its variables in
// the same step (OpenExactTestConcurrent), as openExactTest does. The CLI
// sends them only to an agent that said it does (ServesExactConcurrent); a
// proxy that does not is refused, so a test is never served less than its
// plan says without a word.
func (a *Agent) serveTestConcurrently(es coreAgent.ExactServer, ex *models.ExactServing, owned []*models.Mock, open *opening) error {
	cs, ok := es.(coreAgent.ExactConcurrentServer)
	if !ok {
		return fmt.Errorf("this keploy agent's proxy cannot serve %s the recordings it shares with the tests that ran beside it", ex.Test)
	}
	mocks, err := a.mocksByName(ex.Concurrent)
	if err != nil {
		return fmt.Errorf("serve %s the recordings it shares: %w", ex.Test, err)
	}
	cands := testMocksInOrder(ex.Concurrent, mocks)
	if open != nil {
		return cs.OpenExactTestConcurrent(ex.Test, owned, cands, open.given)
	}
	return cs.ServeExactTestConcurrent(ex.Test, owned, cands)
}

// ServesExactConcurrent reports whether this agent serves a test the
// recordings it shares with the tests that ran beside it at record time
// (coreAgent.ExactConcurrentServer): what /storemocks says under the proven
// switch (models.ExactConcurrentHeader).
func (a *Agent) ServesExactConcurrent() bool {
	_, ok := a.Proxy.(coreAgent.ExactConcurrentServer)
	return ok && a.Proxy != nil
}

// servePoolAhead serves the set's pool between test cases and, beside it, the
// next test case's mocks that were in flight when it began (ahead,
// models.ExactServing.Ahead), each answering once as that test case's, when
// the proxy can (coreAgent.ExactAheadServer). A proxy that cannot serves the
// pool alone, as before: those calls answer only once their test case opens.
func (a *Agent) servePoolAhead(es coreAgent.ExactServer, pool, ahead []string) error {
	as, ok := es.(coreAgent.ExactAheadServer)
	if len(ahead) == 0 || !ok {
		return es.ServeExactPool(models.PoolKeyNone, pool)
	}
	mocks, err := a.mocksByName(ahead)
	if err != nil {
		// The pool is served all the same: the test case that ended is
		// over, and its consumption is read next. The next test case's
		// calls in flight answer once it opens.
		utils.LogError(a.logger, err, "could not read the next test case's calls in flight when it begins; they answer only once it opens")
		return es.ServeExactPool(models.PoolKeyNone, pool)
	}
	return as.ServeExactPoolAhead(models.PoolKeyNone, pool, testMocks(ahead, mocks))
}

// servePoolAheadAndTrailing serves the pool along with ahead and ended-test
// trailing recordings kept strictly separate when the proxy implements
// ExactTrailingPoolServer, falling back to servePoolAhead otherwise.
func (a *Agent) servePoolAheadAndTrailing(es coreAgent.ExactServer, pool, ahead, trailing []string, cachedOwned map[string]*models.Mock, refusedOwned map[string]struct{}) error {
	if len(trailing) == 0 {
		return a.servePoolAhead(es, pool, ahead)
	}
	ts, ok := es.(coreAgent.ExactTrailingPoolServer)
	if !ok {
		return a.servePoolAhead(es, pool, ahead)
	}
	// Skip names already consumed by the ended test before loading from disk
	// so answered recordings are never decoded again on pool transitions.
	if _, consumed, _, ok := es.ExactTestOutcome(); ok && len(consumed) > 0 {
		consumedSet := make(map[string]struct{}, len(consumed))
		for _, n := range consumed {
			consumedSet[n] = struct{}{}
		}
		unconsumed := make([]string, 0, len(trailing))
		for _, n := range trailing {
			if _, used := consumedSet[n]; !used {
				unconsumed = append(unconsumed, n)
			}
		}
		trailing = unconsumed
		if len(trailing) == 0 {
			return a.servePoolAhead(es, pool, ahead)
		}
	}
	var aheadMocks []*models.Mock
	if len(ahead) > 0 {
		mocks, err := a.mocksByName(ahead)
		if err != nil {
			utils.LogError(a.logger, err, "could not read the next test case's calls in flight when it begins; they answer only once it opens")
		} else {
			aheadMocks = testMocks(ahead, mocks)
		}
	}
	var trailingMap map[string]*models.Mock
	var err error
	if len(cachedOwned) > 0 {
		trailingMap = make(map[string]*models.Mock, len(trailing))
		var misses []string
		for _, n := range trailing {
			if n == "" {
				continue
			}
			if _, isRef := refusedOwned[n]; isRef {
				continue
			}
			if mk := cachedOwned[n]; mk != nil {
				trailingMap[n] = mk
			} else {
				misses = append(misses, n)
			}
		}
		if len(misses) > 0 {
			var loaded map[string]*models.Mock
			loaded, err = a.mocksByName(misses)
			if err == nil {
				for k, v := range loaded {
					trailingMap[k] = v
				}
			}
		}
	} else {
		trailingMap, err = a.mocksByName(trailing)
	}
	if err != nil {
		utils.LogError(a.logger, err, "could not read the ended test case's trailing recordings; serving pool and ahead without trailing")
		if len(aheadMocks) > 0 {
			if as, ok := es.(coreAgent.ExactAheadServer); ok {
				return as.ServeExactPoolAhead(models.PoolKeyNone, pool, aheadMocks)
			}
		}
		return es.ServeExactPool(models.PoolKeyNone, pool)
	}
	return ts.ServeExactPoolWithTrailing(models.PoolKeyNone, pool, aheadMocks, testMocks(trailing, trailingMap))
}

// diskRecordingSource visits, of the set staged, the on-disk mocks of a kind
// under request keys (DiskMocks.RangeKeys); nil when the set's mocks are all
// resident, and so all staged in the proxy's trees.
func (a *Agent) diskRecordingSource() func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
	disks := a.stagedDisks()
	if len(disks) == 0 {
		return nil
	}
	if len(disks) == 1 {
		return disks[0].RangeKeys
	}
	return func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
		seen := make(map[string]struct{})
		stopped := false
		for _, d := range disks {
			if stopped {
				break
			}
			err := d.RangeKeys(kind, keys, func(name string, load func() (*models.Mock, error)) bool {
				if _, dup := seen[name]; dup {
					return true
				}
				seen[name] = struct{}{}
				if !visit(name, load) {
					stopped = true
					return false
				}
				return true
			})
			if err != nil {
				return err
			}
		}
		return nil
	}
}

// buildAgentResidentKeyIndex indexes agent-memory-only recordings (filtered +
// unfiltered slices that stayed in memory due to missing timestamps or failed
// disk writes) by (kind, RequestKeys) including KeylessRequestKey.
func buildAgentResidentKeyIndex(resident []*models.Mock) map[models.Kind]map[string][]*models.Mock {
	idx := make(map[models.Kind]map[string][]*models.Mock, 4)
	seenName := make(map[string]struct{}, len(resident))
	for _, mk := range resident {
		if mk == nil || mk.Kind == "" || !models.HasRequestKeys(mk.Kind) {
			continue
		}
		if mk.Name != "" {
			if _, dup := seenName[mk.Name]; dup {
				continue
			}
			seenName[mk.Name] = struct{}{}
		}
		byKey := idx[mk.Kind]
		if byKey == nil {
			byKey = make(map[string][]*models.Mock, 8)
			idx[mk.Kind] = byKey
		}
		ks := models.RequestKeys(mk)
		hasKey := false
		for i, k := range ks {
			if k == "" {
				continue
			}
			hasKey = true
			dupKey := false
			for j := 0; j < i; j++ {
				if ks[j] == k {
					dupKey = true
					break
				}
			}
			if dupKey {
				continue
			}
			byKey[k] = append(byKey[k], mk)
		}
		if !hasKey {
			byKey[integrations.KeylessRequestKey] = append(byKey[integrations.KeylessRequestKey], mk)
		}
	}
	return idx
}

// appStartDiskSource returns a residency-aware keyed disk source for exact
// app-start lookup (RangeAppStartByKeys / FindExactAppStartDiskMock only)
// together with whether every recording of the staged set is indexed in the
// on-disk stores (allOnDisk = len(filtered)==0 && len(unfiltered)==0).
//   - unfilteredDisk yields session/connection entries and any resident entry,
//     skipping non-resident LifetimePerTest entries before decoding;
//   - per-test diskMocks yields ONLY entries already resident in RAM (e.g.
//     boot or between-tests pool mocks loaded into MockManager), skipping all
//     non-resident per-test entries before decoding;
//   - any agent-memory-only recordings (missing timestamps or failed disk
//     writes in filtered/unfiltered) are also indexed lazily and merged when
//     present so no app-start recording held only in agent memory is missed.
//
// Matching candidates across stores are merged stably in ascending
// ReqTimestampMock order without decoding.
func (a *Agent) appStartDiskSource() (func(kind models.Kind, keys []string, isResident func(string) bool, visit func(name string, load func() (*models.Mock, error)) bool) error, bool) {
	v, ok := a.clientMocks.Load(uint64(0))
	s, _ := v.(*ClientMockStorage)
	if !ok || s == nil {
		return nil, false
	}
	s.mu.RLock()
	disk := s.diskMocks
	unf := s.unfilteredDisk
	var resident []*models.Mock
	if n := len(s.filtered) + len(s.unfiltered); n > 0 {
		resident = make([]*models.Mock, 0, n)
		resident = append(resident, s.filtered...)
		resident = append(resident, s.unfiltered...)
	}
	allOnDisk := (disk != nil || unf != nil) && len(resident) == 0
	s.mu.RUnlock()
	if disk == nil && unf == nil && len(resident) == 0 {
		return nil, false
	}
	if disk == nil && len(resident) == 0 {
		return func(kind models.Kind, keys []string, isResident func(string) bool, visit func(name string, load func() (*models.Mock, error)) bool) error {
			return unf.RangeKeysAppStartTimed(kind, keys, true, isResident, func(name string, _ int64, load func() (*models.Mock, error)) bool {
				return visit(name, load)
			})
		}, allOnDisk
	}
	if unf == nil && len(resident) == 0 {
		return func(kind models.Kind, keys []string, isResident func(string) bool, visit func(name string, load func() (*models.Mock, error)) bool) error {
			return disk.RangeKeysAppStartTimed(kind, keys, false, isResident, func(name string, _ int64, load func() (*models.Mock, error)) bool {
				return visit(name, load)
			})
		}, allOnDisk
	}
	var resOnce sync.Once
	var resIdx map[models.Kind]map[string][]*models.Mock
	return func(kind models.Kind, keys []string, isResident func(string) bool, visit func(name string, load func() (*models.Mock, error)) bool) error {
		type entry struct {
			name      string
			reqTsNano int64
			load      func() (*models.Mock, error)
		}
		var merged []entry
		seen := make(map[string]struct{})
		collect := func(d *proxyPkg.DiskMocks, includeSession bool) error {
			if d == nil {
				return nil
			}
			return d.RangeKeysAppStartTimed(kind, keys, includeSession, isResident, func(name string, reqTsNano int64, load func() (*models.Mock, error)) bool {
				if name != "" {
					if _, dup := seen[name]; dup {
						return true
					}
					seen[name] = struct{}{}
				}
				merged = append(merged, entry{name: name, reqTsNano: reqTsNano, load: load})
				return true
			})
		}
		if err := collect(unf, true); err != nil {
			return err
		}
		if err := collect(disk, false); err != nil {
			return err
		}
		if len(resident) > 0 {
			resOnce.Do(func() { resIdx = buildAgentResidentKeyIndex(resident) })
			if byKey := resIdx[kind]; len(byKey) > 0 {
				for _, k := range keys {
					if k == "" {
						continue
					}
					for _, mk := range byKey[k] {
						if mk == nil {
							continue
						}
						if mk.TestModeInfo.Lifetime == models.LifetimePerTest && (isResident == nil || !isResident(mk.Name)) {
							continue
						}
						if mk.Name != "" {
							if _, dup := seen[mk.Name]; dup {
								continue
							}
							seen[mk.Name] = struct{}{}
						}
						m := mk
						merged = append(merged, entry{
							name:      m.Name,
							reqTsNano: m.Spec.ReqTimestampMock.UnixNano(),
							load:      func() (*models.Mock, error) { return m, nil },
						})
					}
				}
			}
		}
		if len(merged) > 1 {
			slices.SortStableFunc(merged, func(a, b entry) int {
				if a.reqTsNano != b.reqTsNano {
					if a.reqTsNano < b.reqTsNano {
						return -1
					}
					return 1
				}
				return 0
			})
		}
		for _, e := range merged {
			if !visit(e.name, e.load) {
				return nil
			}
		}
		return nil
	}, allOnDisk
}

// recordedSetByKeysSource returns a COMPLETE keyed source over the entire
// staged set (both unfilteredDisk and per-test diskMocks via RangeKeysTimed
// skipping no per-test entries, plus any agent-memory-only recordings kept in
// filtered/unfiltered due to missing timestamps or failed disk writes),
// merged stably in ascending ReqTimestampMock order. Used by
// MockManager.RangeRecordedSetByKeys.
func (a *Agent) recordedSetByKeysSource() func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
	v, ok := a.clientMocks.Load(uint64(0))
	s, _ := v.(*ClientMockStorage)
	if !ok || s == nil {
		return nil
	}
	s.mu.RLock()
	disk := s.diskMocks
	unf := s.unfilteredDisk
	var resident []*models.Mock
	if n := len(s.filtered) + len(s.unfiltered); n > 0 {
		resident = make([]*models.Mock, 0, n)
		resident = append(resident, s.filtered...)
		resident = append(resident, s.unfiltered...)
	}
	s.mu.RUnlock()
	if disk == nil && unf == nil && len(resident) == 0 {
		return nil
	}
	if disk == nil && len(resident) == 0 {
		return unf.RangeKeys
	}
	if unf == nil && len(resident) == 0 {
		return disk.RangeKeys
	}
	var resOnce sync.Once
	var resIdx map[models.Kind]map[string][]*models.Mock
	return func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
		type entry struct {
			name      string
			reqTsNano int64
			load      func() (*models.Mock, error)
		}
		var merged []entry
		seen := make(map[string]struct{})
		collect := func(d *proxyPkg.DiskMocks) error {
			if d == nil {
				return nil
			}
			return d.RangeKeysTimed(kind, keys, func(name string, reqTsNano int64, load func() (*models.Mock, error)) bool {
				if name != "" {
					if _, dup := seen[name]; dup {
						return true
					}
					seen[name] = struct{}{}
				}
				merged = append(merged, entry{name: name, reqTsNano: reqTsNano, load: load})
				return true
			})
		}
		if err := collect(unf); err != nil {
			return err
		}
		if err := collect(disk); err != nil {
			return err
		}
		if len(resident) > 0 {
			resOnce.Do(func() { resIdx = buildAgentResidentKeyIndex(resident) })
			if byKey := resIdx[kind]; len(byKey) > 0 {
				for _, k := range keys {
					if k == "" {
						continue
					}
					for _, mk := range byKey[k] {
						if mk == nil {
							continue
						}
						if mk.Name != "" {
							if _, dup := seen[mk.Name]; dup {
								continue
							}
							seen[mk.Name] = struct{}{}
						}
						m := mk
						merged = append(merged, entry{
							name:      m.Name,
							reqTsNano: m.Spec.ReqTimestampMock.UnixNano(),
							load:      func() (*models.Mock, error) { return m, nil },
						})
					}
				}
			}
		}
		if len(merged) > 1 {
			slices.SortStableFunc(merged, func(a, b entry) int {
				if a.reqTsNano != b.reqTsNano {
					if a.reqTsNano < b.reqTsNano {
						return -1
					}
					return 1
				}
				return 0
			})
		}
		for _, e := range merged {
			if !visit(e.name, e.load) {
				return nil
			}
		}
		return nil
	}
}

// recordedSetByKeysFilteredRequestsOnlySource returns a metadata-filtered,
// requests-only keyed source over the complete staged set (unfilteredDisk,
// per-test diskMocks, and any agent-memory-only resident slices), merged
// stably in ascending ReqTimestampMock order without decoding spilled
// responses or polluting keeper caches.
func (a *Agent) recordedSetByKeysFilteredRequestsOnlySource() proxyPkg.RecordedByKeysFilteredRequestsOnlySource {
	v, ok := a.clientMocks.Load(uint64(0))
	s, _ := v.(*ClientMockStorage)
	if !ok || s == nil {
		return nil
	}
	s.mu.RLock()
	disk := s.diskMocks
	unf := s.unfilteredDisk
	var resident []*models.Mock
	if n := len(s.filtered) + len(s.unfiltered); n > 0 {
		resident = make([]*models.Mock, 0, n)
		resident = append(resident, s.filtered...)
		resident = append(resident, s.unfiltered...)
	}
	s.mu.RUnlock()
	if disk == nil && unf == nil && len(resident) == 0 {
		return nil
	}
	if disk == nil && len(resident) == 0 {
		return unf.RangeKeysFilteredRequestsOnly
	}
	if unf == nil && len(resident) == 0 {
		return disk.RangeKeysFilteredRequestsOnly
	}
	var resOnce sync.Once
	var resIdx map[models.Kind]map[string][]*models.Mock
	return func(kind models.Kind, keys []string, skipMeta func(proxyPkg.OffHeapEntryMeta) bool, visit func(name string, reqTsNano int64, load func() (*models.Mock, error)) bool) error {
		type entry struct {
			name      string
			reqTsNano int64
			load      func() (*models.Mock, error)
		}
		var merged []entry
		seen := make(map[string]struct{})
		collect := func(d *proxyPkg.DiskMocks) error {
			if d == nil {
				return nil
			}
			return d.RangeKeysFilteredRequestsOnly(kind, keys, skipMeta, func(name string, reqTsNano int64, load func() (*models.Mock, error)) bool {
				if name != "" {
					if _, dup := seen[name]; dup {
						return true
					}
					seen[name] = struct{}{}
				}
				merged = append(merged, entry{name: name, reqTsNano: reqTsNano, load: load})
				return true
			})
		}
		if err := collect(unf); err != nil {
			return err
		}
		if err := collect(disk); err != nil {
			return err
		}
		if len(resident) > 0 {
			resOnce.Do(func() { resIdx = buildAgentResidentKeyIndex(resident) })
			if byKey := resIdx[kind]; len(byKey) > 0 {
				for _, k := range keys {
					if k == "" {
						continue
					}
					for _, mk := range byKey[k] {
						if mk == nil {
							continue
						}
						if mk.Name != "" {
							if _, dup := seen[mk.Name]; dup {
								continue
							}
							seen[mk.Name] = struct{}{}
						}
						var reqTsNano int64
						if !mk.Spec.ReqTimestampMock.IsZero() {
							reqTsNano = mk.Spec.ReqTimestampMock.UnixNano()
						}
						if skipMeta != nil {
							bgScope := mk.Spec.Metadata["scope"] == "startup" || mk.Spec.Metadata["scope"] == "worker"
							if skipMeta(proxyPkg.OffHeapEntryMeta{
								Name:      mk.Name,
								Kind:      kind,
								ReqTsNano: reqTsNano,
								BgScope:   bgScope,
							}) {
								continue
							}
						}
						m := mk
						merged = append(merged, entry{
							name:      m.Name,
							reqTsNano: reqTsNano,
							load:      func() (*models.Mock, error) { return m, nil },
						})
					}
				}
			}
		}
		if len(merged) > 1 {
			slices.SortStableFunc(merged, func(a, b entry) int {
				if a.reqTsNano != b.reqTsNano {
					if a.reqTsNano < b.reqTsNano {
						return -1
					}
					return 1
				}
				return 0
			})
		}
		for _, e := range merged {
			if !visit(e.name, e.reqTsNano, e.load) {
				return nil
			}
		}
		return nil
	}
}

// stagedDisks returns every non-nil on-disk store of the staged set (per-test
// diskMocks and/or unfilteredDisk), empty when all mocks are resident.
func (a *Agent) stagedDisks() []*proxyPkg.DiskMocks {
	v, ok := a.clientMocks.Load(uint64(0))
	s, _ := v.(*ClientMockStorage)
	if !ok || s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []*proxyPkg.DiskMocks
	if s.diskMocks != nil {
		out = append(out, s.diskMocks)
	}
	if s.unfilteredDisk != nil {
		out = append(out, s.unfilteredDisk)
	}
	return out
}

// diskRecordedBefore is the on-disk stores' reader of the staged set's
// recordings made before an instant (DiskMocks.RangeRecordedBefore), nil
// when the set keeps none on disk. When multiple stores are active (e.g.
// filtered diskMocks and unfilteredDisk), it merges them in ascending
// ReqTimestampMock order with cross-disk name deduplication while preserving
// RangeRecordedBefore's RecordingKeeper population.
func (a *Agent) diskRecordedBefore() func(t time.Time, visit func(*models.Mock) bool) error {
	disks := a.stagedDisks()
	if len(disks) == 0 {
		return nil
	}
	if len(disks) == 1 {
		return disks[0].RangeRecordedBefore
	}
	return func(t time.Time, visit func(*models.Mock) bool) error {
		type diskPullStream struct {
			next func() (*models.Mock, bool)
			stop func()
			err  *error
			cur  *models.Mock
			ok   bool
		}
		streams := make([]diskPullStream, 0, len(disks))
		defer func() {
			for i := range streams {
				streams[i].stop()
			}
		}()
		for _, d := range disks {
			var streamErr error
			diskRef := d
			next, stop := iter.Pull(func(yield func(*models.Mock) bool) {
				streamErr = diskRef.RangeRecordedBefore(t, func(dm *models.Mock) bool {
					if dm == nil {
						return true
					}
					return yield(dm)
				})
			})
			cur, ok := next()
			if !ok && streamErr != nil {
				stop()
				return streamErr
			}
			streams = append(streams, diskPullStream{
				next: next,
				stop: stop,
				err:  &streamErr,
				cur:  cur,
				ok:   ok,
			})
		}

		seen := make(map[string]struct{})
		for {
			bestIdx := -1
			for i := range streams {
				if !streams[i].ok {
					continue
				}
				if bestIdx < 0 || streams[i].cur.Spec.ReqTimestampMock.Before(streams[bestIdx].cur.Spec.ReqTimestampMock) {
					bestIdx = i
				}
			}
			if bestIdx < 0 {
				return nil
			}
			mk := streams[bestIdx].cur
			skip := false
			if mk.Name != "" {
				if _, dup := seen[mk.Name]; dup {
					skip = true
				} else {
					seen[mk.Name] = struct{}{}
				}
			}
			if !skip && !visit(mk) {
				return nil
			}
			streams[bestIdx].cur = nil
			cur, ok := streams[bestIdx].next()
			if !ok && *streams[bestIdx].err != nil {
				return *streams[bestIdx].err
			}
			streams[bestIdx].cur = cur
			streams[bestIdx].ok = ok
		}
	}
}

// serveWorkerExactly tells the proxy which of the set's worker-scope mocks
// (testWorker) the set's run has reached the place of: those placed at the
// set's start, and those placed after a test case the run has reached since
// the staging (testReached: begun, or passed over, reachTest). It is said
// before each view is installed, so the view shows them. A proxy that has no
// worker scope (coreAgent.ExactWorkerServer) cannot serve a set that has one.
//
// Under the background rules (testBg) a worker-scope mock
// with no identical sibling among the set's background answers from the set's
// start, wherever it is placed (testBackground.noSibling), and the reachable
// ones are said in the order the view serves them in: the earlier place first
// (the set's start, then each test case's in the order they began), within
// one place a delivering answer before an idle one, then recorded order.
// Identical siblings stay gated by their places.
//
// A recording of a once series (the replay's scope table: SetScopeOnce,
// SetScopeSeries) answers one call in the run wherever it lands, so its
// place does not gate it either: a call the application makes once per
// process, as a start-up job's lease, lands in whichever test it falls in,
// which need not be the one the recording was placed after. Before its
// place it comes after every place the run reached (onceMembers).
const (
	workerEntryCurated uint8 = 1 << iota
	workerEntryRule
)

// testWorkerScope retains only the three attributes of a staged set's worker
// scope that serveWorkerExactly reads (mock name, deduplicated place, and
// curated/rule flags) instead of keeping a copy of full models.MockEntry
// structs live for the whole set. All names are packed into one immutable
// string with uint32 end offsets so nameAt allocates zero heap bytes and the
// per-entry arrays hold zero GC pointers.
type testWorkerScope struct {
	names      string
	nameEnds   []uint32
	placeNames []string // 1-based: placeIdx[i] == 0 means "" (set start)
	placeIdx   []uint32 // nil when every entry has Place == ""
	flags      []uint8  // nil when no entry is curated or worker-rule marked
}

func compactTestWorkerScope(entries []models.MockEntry) *testWorkerScope {
	if len(entries) == 0 {
		return nil
	}
	var totalBytes int
	hasPlace := false
	hasFlags := false
	for i := range entries {
		totalBytes += len(entries[i].Name)
		if entries[i].Place != "" {
			hasPlace = true
		}
		if entries[i].Name != "" && (models.IsWorkerRuleEntry(entries[i]) || models.IsCuratedBackgroundEntry(entries[i])) {
			hasFlags = true
		}
	}
	var b strings.Builder
	b.Grow(totalBytes)
	nameEnds := make([]uint32, len(entries))
	var placeNames []string
	var placeIdx []uint32
	var placeMap map[string]uint32
	if hasPlace {
		placeIdx = make([]uint32, len(entries))
		placeMap = make(map[string]uint32)
	}
	var flags []uint8
	if hasFlags {
		flags = make([]uint8, len(entries))
	}
	for i := range entries {
		e := entries[i]
		b.WriteString(e.Name)
		nameEnds[i] = uint32(b.Len())
		if hasPlace && e.Place != "" {
			idx, ok := placeMap[e.Place]
			if !ok {
				placeNames = append(placeNames, e.Place)
				idx = uint32(len(placeNames))
				placeMap[e.Place] = idx
			}
			placeIdx[i] = idx
		}
		if hasFlags && e.Name != "" {
			var f uint8
			if models.IsWorkerRuleEntry(e) {
				f |= workerEntryRule
			} else if models.IsCuratedBackgroundEntry(e) {
				f |= workerEntryCurated
			}
			flags[i] = f
		}
	}
	return &testWorkerScope{
		names:      b.String(),
		nameEnds:   nameEnds,
		placeNames: placeNames,
		placeIdx:   placeIdx,
		flags:      flags,
	}
}

func (s *testWorkerScope) len() int {
	if s == nil {
		return 0
	}
	return len(s.nameEnds)
}

func (s *testWorkerScope) nameAt(i int) string {
	var start uint32
	if i > 0 {
		start = s.nameEnds[i-1]
	}
	return s.names[start:s.nameEnds[i]]
}

func (s *testWorkerScope) placeAt(i int) string {
	if s.placeIdx == nil {
		return ""
	}
	p := s.placeIdx[i]
	if p == 0 {
		return ""
	}
	return s.placeNames[p-1]
}

func (s *testWorkerScope) flagsAt(i int) uint8 {
	if s.flags == nil {
		return 0
	}
	return s.flags[i]
}

// exactWorkerTracker keeps a staging's cumulative reachable worker-scope list
// across test transitions so serveWorkerExactly adds only what each newly
// reached test brings instead of scanning, sorting, and allocating the full
// worker list on every test.
type exactWorkerTracker struct {
	worker      *testWorkerScope
	bg          *testBackground
	byPlace     map[string][]int32
	curated     map[string]bool
	rules       map[string]bool
	included    []bool
	reachable   []string
	reusable    []string
	ruleReus    []string
	maxIdx      int
	onceAhead   int
	pending     []string
	sentES      coreAgent.ExactServer
	sentEmpty   bool
	lastOnce    map[string]bool
	initialized bool
}

func newExactWorkerTracker(worker *testWorkerScope, bg *testBackground) *exactWorkerTracker {
	n := worker.len()
	tr := &exactWorkerTracker{
		worker:   worker,
		bg:       bg,
		byPlace:  make(map[string][]int32),
		included: make([]bool, n),
		maxIdx:   -1,
	}
	for i := 0; i < n; i++ {
		place := worker.placeAt(i)
		tr.byPlace[place] = append(tr.byPlace[place], int32(i))
		f := worker.flagsAt(i)
		if f == 0 {
			continue
		}
		name := worker.nameAt(i)
		if name == "" {
			continue
		}
		if f&workerEntryRule != 0 {
			if tr.rules == nil {
				tr.rules = make(map[string]bool)
			}
			tr.rules[name] = true
		} else if f&workerEntryCurated != 0 {
			if tr.curated == nil {
				tr.curated = make(map[string]bool)
			}
			tr.curated[name] = true
		}
	}
	return tr
}

func (tr *exactWorkerTracker) classifyAdded(names []string) (reusable, ruleReusable []string) {
	if len(names) == 0 || (len(tr.curated) == 0 && len(tr.rules) == 0) {
		return nil, nil
	}
	for _, n := range names {
		if tr.rules[n] {
			ruleReusable = append(ruleReusable, n)
		} else if tr.curated[n] {
			reusable = append(reusable, n)
		}
	}
	return reusable, ruleReusable
}

func (a *Agent) serveWorkerExactly(es coreAgent.ExactServer) error {
	a.workerSendMu.Lock()
	defer a.workerSendMu.Unlock()

	a.provenMu.Lock()
	once := onceMembers(a.proven.series, a.proven.once)
	a.provenMu.Unlock()

	a.scopeMu.Lock()
	has := a.testWorker.len() > 0
	if !has {
		if a.testWorkerState != nil && a.testWorkerState.sentES == es && a.testWorkerState.sentEmpty {
			a.scopeMu.Unlock()
			return nil
		}
		a.scopeMu.Unlock()
		ws, ok := es.(coreAgent.ExactWorkerServer)
		if !ok {
			return nil
		}
		if err := ws.ServeExactWorker(nil); err != nil {
			return err
		}
		a.scopeMu.Lock()
		if a.testWorker.len() == 0 {
			if a.testWorkerState == nil {
				a.testWorkerState = &exactWorkerTracker{maxIdx: -1}
			}
			a.testWorkerState.sentES = es
			a.testWorkerState.sentEmpty = true
		}
		a.scopeMu.Unlock()
		return nil
	}

	ws, ok := es.(coreAgent.ExactWorkerServer)
	if !ok {
		a.scopeMu.Unlock()
		return errors.New("this keploy agent's proxy cannot serve a test set's worker scope, the calls no test case owns")
	}

	tr := a.testWorkerState
	if tr == nil || tr.worker != a.testWorker || tr.bg != a.testBg {
		tr = newExactWorkerTracker(a.testWorker, a.testBg)
		a.testWorkerState = tr
	}

	var deltaNames, deltaReus, deltaRuleReus []string
	var fullNames, fullReus, fullRuleReus []string
	sendDelta := false
	sendFull := false
	workerSnap := a.testWorker

	canIncremental := tr.initialized && tr.sentES == es && maps.Equal(tr.lastOnce, once)
	if canIncremental {
		if len(tr.pending) == 0 {
			a.scopeMu.Unlock()
			return nil
		}
		pending := tr.pending
		tr.pending = tr.pending[:0]
		if a.testBg == nil {
			appendOK := true
			prevIdx := tr.maxIdx
			var newIdxs []int
			for _, place := range pending {
				for _, idx32 := range tr.byPlace[place] {
					idx := int(idx32)
					if tr.included[idx] {
						continue
					}
					if idx <= prevIdx {
						appendOK = false
					}
					prevIdx = idx
					newIdxs = append(newIdxs, idx)
				}
			}
			if len(newIdxs) == 0 {
				a.scopeMu.Unlock()
				return nil
			}
			if appendOK {
				deltaNames = make([]string, 0, len(newIdxs))
				for _, idx := range newIdxs {
					tr.included[idx] = true
					deltaNames = append(deltaNames, a.testWorker.nameAt(idx))
				}
				tr.maxIdx = prevIdx
				tr.reachable = append(tr.reachable, deltaNames...)
				deltaReus, deltaRuleReus = tr.classifyAdded(deltaNames)
				tr.reusable = append(tr.reusable, deltaReus...)
				tr.ruleReus = append(tr.ruleReus, deltaRuleReus...)
				sendDelta = true
			} else {
				for _, idx := range newIdxs {
					tr.included[idx] = true
					if idx > tr.maxIdx {
						tr.maxIdx = idx
					}
				}
				tr.reachable = tr.reachable[:0]
				for i := 0; i < a.testWorker.len(); i++ {
					if tr.included[i] {
						tr.reachable = append(tr.reachable, a.testWorker.nameAt(i))
					}
				}
				tr.reusable, tr.ruleReus = tr.classifyAdded(tr.reachable)
				fullNames = append([]string(nil), tr.reachable...)
				fullReus = append([]string(nil), tr.reusable...)
				fullRuleReus = append([]string(nil), tr.ruleReus...)
				sendFull = true
			}
		} else if tr.onceAhead == 0 {
			for _, place := range pending {
				idxs := tr.byPlace[place]
				if len(idxs) == 0 {
					continue
				}
				var idleIdxs []int
				for _, idx32 := range idxs {
					idx := int(idx32)
					if tr.included[idx] {
						continue
					}
					tr.included[idx] = true
					if idx > tr.maxIdx {
						tr.maxIdx = idx
					}
					name := a.testWorker.nameAt(idx)
					if a.testBg.idle[name] {
						idleIdxs = append(idleIdxs, idx)
						continue
					}
					deltaNames = append(deltaNames, name)
				}
				for _, idx := range idleIdxs {
					deltaNames = append(deltaNames, a.testWorker.nameAt(idx))
				}
			}
			if len(deltaNames) == 0 {
				a.scopeMu.Unlock()
				return nil
			}
			tr.reachable = append(tr.reachable, deltaNames...)
			deltaReus, deltaRuleReus = tr.classifyAdded(deltaNames)
			tr.reusable = append(tr.reusable, deltaReus...)
			tr.ruleReus = append(tr.ruleReus, deltaRuleReus...)
			sendDelta = true
		} else {
			canIncremental = false
		}
	}

	if !canIncremental {
		tr.pending = tr.pending[:0]
		clear(tr.included)
		tr.maxIdx = -1
		tr.onceAhead = 0
		for i := 0; i < a.testWorker.len(); i++ {
			name := a.testWorker.nameAt(i)
			place := a.testWorker.placeAt(i)
			early := a.testBg != nil && a.testBg.noSibling[name]
			ahead := place != "" && !a.testReached[place]
			if ahead && !early && !once[name] {
				continue
			}
			tr.included[i] = true
			if i > tr.maxIdx {
				tr.maxIdx = i
			}
			if a.testBg != nil && ahead && !early && once[name] {
				tr.onceAhead++
			}
		}
		tr.reachable = reachableCompactWorker(a.testWorker, a.testReached, a.testReachAt, a.testBg, once)
		tr.reusable, tr.ruleReus = tr.classifyAdded(tr.reachable)
		if len(once) > 0 {
			tr.lastOnce = maps.Clone(once)
		} else {
			tr.lastOnce = nil
		}
		tr.initialized = true
		tr.sentEmpty = false
		fullNames = append([]string(nil), tr.reachable...)
		fullReus = append([]string(nil), tr.reusable...)
		fullRuleReus = append([]string(nil), tr.ruleReus...)
		sendFull = true
	}

	if sendDelta {
		if _, canAdd := es.(coreAgent.ExactWorkerAdder); !canAdd {
			sendDelta = false
			sendFull = true
			fullNames = append([]string(nil), tr.reachable...)
			fullReus = append([]string(nil), tr.reusable...)
			fullRuleReus = append([]string(nil), tr.ruleReus...)
		}
	}
	a.scopeMu.Unlock()

	var err error
	if sendDelta {
		err = es.(coreAgent.ExactWorkerAdder).AddExactWorker(deltaNames, deltaReus, deltaRuleReus)
	} else if sendFull {
		switch {
		case len(fullRuleReus) > 0:
			if rrs, ok := es.(coreAgent.ExactWorkerRuleReusableServer); ok {
				err = rrs.ServeExactWorkerReusableRules(fullNames, fullReus, fullRuleReus)
			} else if rs, ok := es.(coreAgent.ExactWorkerReusableServer); ok && len(fullReus) > 0 {
				err = rs.ServeExactWorkerReusable(fullNames, fullReus)
			} else {
				err = ws.ServeExactWorker(fullNames)
			}
		case len(fullReus) > 0:
			if rs, ok := es.(coreAgent.ExactWorkerReusableServer); ok {
				err = rs.ServeExactWorkerReusable(fullNames, fullReus)
			} else {
				err = ws.ServeExactWorker(fullNames)
			}
		default:
			err = ws.ServeExactWorker(fullNames)
		}
	}
	a.scopeMu.Lock()
	if a.testWorkerState == tr && a.testWorker == workerSnap {
		if err == nil {
			tr.sentES = es
		} else {
			tr.sentES = nil
		}
	}
	a.scopeMu.Unlock()
	return err
}

// reachTest notes, as test case name opens, that the set's run has reached
// it, and every test case before it in the run's order (testOrder,
// models.ExactServing.Order) that it has not reached yet: the run passed
// those whether they ran or not, so a test case it skipped (quarantined, left
// out by a selection, refused) reaches the worker-scope mocks placed after it
// as one that ran does. A test case after name in the order is not reached,
// and a name the order does not hold passes none: it reads index 0, the
// map's zero value, as the first test case of the order does. Each test case
// reached is given its place in the order the run reached them
// (testReachAt): the passed ones, in the run's order, before name. Called
// with scopeMu held.
func (a *Agent) reachTest(name string) {
	a.passTests(a.testOrderAt[name])
	a.reach(name)
}

// passTests notes that the set's run has passed the first n test cases of
// its order (testOrder), those it has not passed yet, in the order's turn:
// as a test case opens (reachTest), and as a pass of the run ends
// (models.ExactServing.Passed), when it has passed the test cases it skipped
// after the last one it opened too. An n no greater than what the run has
// passed passes none, and one greater than the order's length passes all of
// it. Called with scopeMu held.
func (a *Agent) passTests(n int) {
	for ; a.testPassed < n && a.testPassed < len(a.testOrder); a.testPassed++ {
		a.reach(a.testOrder[a.testPassed])
	}
}

// reach notes that the set's run has reached test case test, giving it the
// next place in the order the run reached them (testReachAt) the first time.
// Called with scopeMu held.
func (a *Agent) reach(test string) {
	if a.testReached == nil {
		a.testReached = map[string]bool{}
	}
	if a.testReachAt == nil {
		a.testReachAt = map[string]int{}
	}
	if _, again := a.testReachAt[test]; !again {
		a.testReachAt[test] = len(a.testReachAt) + 1
	}
	if !a.testReached[test] {
		a.testReached[test] = true
		if a.testWorkerState != nil {
			a.testWorkerState.pending = append(a.testWorkerState.pending, test)
		}
	}
}

// forgetReached forgets the set's run order and the test cases its run
// reached: the next staging's run starts afresh. Called with scopeMu held.
func (a *Agent) forgetReached() {
	a.testReached, a.testReachAt = nil, nil
	a.testOrder, a.testOrderAt, a.testPassed = nil, nil, 0
	a.testWorkerState = nil
}

// entryNames is the names of entries, in order.
func entryNames(entries []models.MockEntry) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.Name != "" {
			out = append(out, e.Name)
		}
	}
	return out
}

// realDestinations is implemented by a proxy that relays the run's mock.real
// destinations: which one, if any, a recorded mock's destination is.
type realDestinations interface {
	RealDestination(m *models.Mock) (string, bool)
}

// notReal is owned less the mocks whose destination mock.real now reaches
// for real: a call to one is relayed before any matcher reads it, so the
// test is neither served the mock nor judged for not making its call (its
// REAL row says what it did there). Each is said once per session, with the
// fix.
func (a *Agent) notReal(id string, owned []*models.Mock) []*models.Mock {
	rd, ok := a.Proxy.(realDestinations)
	if !ok {
		return owned
	}
	out := owned[:0:0]
	for _, m := range owned {
		label, real := rd.RealDestination(m)
		if !real {
			out = append(out, m)
			continue
		}
		a.provenMu.Lock()
		said := a.proven.realSaid[m.Name]
		if !said {
			if a.proven.realSaid == nil {
				a.proven.realSaid = map[string]bool{}
			}
			a.proven.realSaid[m.Name] = true
		}
		a.provenMu.Unlock()
		if !said {
			a.logger.Warn("a test's recorded call goes to a destination mock.real now reaches for real: it is neither served nor judged",
				zap.String("test", id), zap.String("mock", m.Name), zap.String("real", label),
				zap.String("next_step", "record the test again, so its recording holds no call to "+label))
		}
	}
	return out
}

// ServedBackground is the rules the staged set's background is served by
// (models.BackgroundRulesHeader): models.RecordedWithS12Routing when its
// staging settled the background rules, "" for today's.
func (a *Agent) ServedBackground() string {
	a.scopeMu.Lock()
	defer a.scopeMu.Unlock()
	if a.testBg == nil {
		return ""
	}
	return models.RecordedWithS12Routing
}

// testBackground is a set's background as its staging settled it under the
// background rules (models.RecordedWithS12Routing): which of its worker-scope mocks
// have no identical sibling among the set's background (its worker scope and
// its pool) by their kind's exact key (models.ExactKeyOf), and which answer
// idle (models.IsIdleAnswer).
type testBackground struct {
	noSibling map[string]bool
	idle      map[string]bool
	// keyErrs say, for each background recording two or more of its kind's
	// exact keys claim (models.ExactKeyErr), why it has no key: it counts as
	// having siblings. In recorded order of the names read.
	keyErrs []string
}

// settleBackground settles the staged set's background under the background rules, for
// a staging that names them (models.ExactServing.Background) under the proven
// switch; nil for today's rules. A mock it cannot read counts as having a
// sibling: it stays gated by its place.
func (a *Agent) settleBackground(ex *models.ExactServing) *testBackground {
	if a.stagingRules(ex) == "" {
		return nil
	}
	if len(ex.Worker) == 0 {
		return &testBackground{noSibling: map[string]bool{}, idle: map[string]bool{}}
	}
	names := append(append([]string(nil), ex.Pool...), entryNames(ex.Worker)...)
	byName, err := a.mocksByName(names)
	if err != nil {
		a.logger.Warn("could not read the test set's background to tell which worker-scope recordings have no identical sibling: each answers only from its place, and a call made before it misses",
			zap.Error(err),
			zap.String("next_step", "fix the error above, or record the test set again if its mocks cannot be read"))
		byName = nil
	}
	bg := backgroundOf(ex.Worker, ex.Pool, byName)
	for _, why := range bg.keyErrs {
		a.logger.Warn("a recording of the test set's background has no exact key: it answers only from its place, and a call made before it misses",
			zap.String("why", why),
			zap.String("next_step", "make each parser's exact key decline (ok false) the recordings it does not own"))
	}
	return bg
}

// backgroundOf is the background of a set whose worker scope is worker and
// whose pool is pool, its recordings by name in byName (testBackground): a
// worker-scope recording whose kind keys it (models.ExactSiblingKey: a key
// as the registration that gave it, so two parsers' equal strings are two
// keys) and that no other data-plane recording of the background shares the
// key of has no
// sibling; one byName lacks, or its kind cannot key, or two of its kind's
// keys claim (models.ExactKeyErr, in keyErrs), has (it stays gated).
func backgroundOf(worker []models.MockEntry, pool []string, byName map[string]*models.Mock) *testBackground {
	bg := &testBackground{noSibling: map[string]bool{}, idle: map[string]bool{}}
	names := append(append([]string(nil), pool...), entryNames(worker)...)
	// How many of the background's data-plane recordings share each exact
	// key, by kind.
	keys := map[string]int{}
	keyOf := func(mk *models.Mock) (string, bool) {
		if mk == nil || mk.IsProtocolPhase() {
			return "", false
		}
		k, ok := models.ExactSiblingKey(mk)
		if !ok {
			return "", false
		}
		return string(mk.Kind) + "\x00" + k, true
	}
	errSeen := map[string]bool{}
	for _, n := range names {
		mk := byName[n]
		if mk == nil || mk.IsProtocolPhase() || errSeen[n] {
			continue
		}
		errSeen[n] = true
		if err := models.ExactKeyErr(mk); err != nil {
			bg.keyErrs = append(bg.keyErrs, err.Error())
		}
	}
	// Each recording counts under every key its kind's keys give it, so one
	// two keys claim (and so keyless itself) is a sibling under either.
	seen := map[string]bool{}
	for _, n := range names {
		mk := byName[n]
		if seen[n] || mk == nil || mk.IsProtocolPhase() {
			continue
		}
		seen[n] = true
		for _, k := range models.ExactSiblingClaims(mk) {
			keys[string(mk.Kind)+"\x00"+k]++
		}
	}
	for _, e := range worker {
		mk := byName[e.Name]
		if mk == nil {
			continue
		}
		if models.IsIdleAnswer(mk) {
			bg.idle[e.Name] = true
		}
		if k, ok := keyOf(mk); ok && keys[k] == 1 {
			bg.noSibling[e.Name] = true
		}
	}
	return bg
}

// onceMembers is the recordings of the replay's once series (once, of
// series: series -> recording names), as the proxy holds them
// (proxy.MockManager.SetPoolSeries): a name two series hold belongs to the
// first in series order, so it is a once member only when that series is
// once, and an empty name is none.
func onceMembers(series map[string][]string, once []string) map[string]bool {
	if len(once) == 0 || len(series) == 0 {
		return nil
	}
	isOnce := make(map[string]bool, len(once))
	for _, id := range once {
		isOnce[id] = true
	}
	held := map[string]bool{}
	out := map[string]bool{}
	for _, id := range slices.Sorted(maps.Keys(series)) {
		for _, n := range series[id] {
			if n == "" || held[n] {
				continue
			}
			held[n] = true
			if isOnce[id] {
				out[n] = true
			}
		}
	}
	return out
}

// reachableWorker is the worker-scope mocks of worker (in recorded order) the
// set's run has reached: placed at the set's start, or after a test case the
// run has reached (reachedTest: begun, or passed over, reachTest); each of a
// once series (once: onceMembers), wherever it is placed; and, under the
// background rules (bg), each with no identical sibling
// (testBackground.noSibling), wherever it is placed, in the view's order: by
// place (the set's start for one with no sibling, else the order the run
// reached its place's test case in, reachedAt, and after every reached place
// for a once member whose place the run has not reached, so an identical
// recording placed where the run is answers first), then a delivering answer
// before an idle one, then recorded order. With bg nil, in recorded order.
func reachableWorker(worker []models.MockEntry, reachedTest map[string]bool, reachedAt map[string]int, bg *testBackground, once map[string]bool) []string {
	return reachableCompactWorker(compactTestWorkerScope(worker), reachedTest, reachedAt, bg, once)
}

func reachableCompactWorker(worker *testWorkerScope, reachedTest map[string]bool, reachedAt map[string]int, bg *testBackground, once map[string]bool) []string {
	n := worker.len()
	type reached struct {
		name string
		rank int
		idle bool
		at   int
	}
	var rs []reached
	for i := 0; i < n; i++ {
		name := worker.nameAt(i)
		place := worker.placeAt(i)
		early := bg != nil && bg.noSibling[name]
		ahead := place != "" && !reachedTest[place]
		if ahead && !early && !once[name] {
			continue
		}
		r := reached{name: name, at: i}
		if bg != nil {
			if place != "" && !early {
				r.rank = reachedAt[place]
				if ahead {
					r.rank = math.MaxInt
				}
			}
			r.idle = bg.idle[name]
		}
		rs = append(rs, r)
	}
	if bg != nil {
		sort.SliceStable(rs, func(i, j int) bool {
			if rs[i].rank != rs[j].rank {
				return rs[i].rank < rs[j].rank
			}
			if rs[i].idle != rs[j].idle {
				return !rs[i].idle
			}
			return rs[i].at < rs[j].at
		})
	}
	out := make([]string, 0, len(rs))
	for _, r := range rs {
		out = append(out, r.name)
	}
	return out
}

// stagingRules is the rules a staging of ex is served by, before its
// background is settled: the background rules exactly when settleBackground
// settles one (a staging that names them, under the proven switch), else
// today's ("").
func (a *Agent) stagingRules(ex *models.ExactServing) string {
	if ex == nil || ex.Background != models.RecordedWithS12Routing || !provenswitch.ExactMatching() {
		return ""
	}
	return models.RecordedWithS12Routing
}

// stageBackgroundExactly opens a set's staging in the proxy under rules
// (coreAgent.ExactBackgroundServer.StageExactBackground), before the staging
// installs any view: the previous set's background goes, and every view of
// the staging reads the set's rules. A proxy that cannot serve the background
// rules serves every set by today's, and needs nothing.
func (a *Agent) stageBackgroundExactly(es coreAgent.ExactServer, rules string) error {
	bs, ok := es.(coreAgent.ExactBackgroundServer)
	if !ok {
		return nil
	}
	return bs.StageExactBackground(rules)
}

// serveBackgroundExactly tells the proxy the rules the staged set's background
// is served by (coreAgent.ExactBackgroundServer): the background rules when rules is
// models.RecordedWithS12Routing, with the set's pool and its whole worker
// scope, else today's. A proxy that cannot serve the background rules serves every set
// by today's, which need nothing of it: the staging settles no background
// for it (testBg nil), so the agent says it serves today's and the replay
// keeps today's checks.
func (a *Agent) serveBackgroundExactly(es coreAgent.ExactServer, rules string, pool, worker []string) error {
	bs, ok := es.(coreAgent.ExactBackgroundServer)
	if !ok {
		return nil
	}
	return bs.ServeExactBackground(rules, pool, worker)
}

// diskRecordedOfKind is the on-disk store's reader of the staged set's
// recordings of a kind (DiskMocks.RangeKind), nil when the set keeps none on
// disk.
func (a *Agent) diskRecordedOfKind() func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
	return a.diskRecordedOfKindMode(false)
}

func (a *Agent) diskRecordedOfKindRequestsOnly() func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
	return a.diskRecordedOfKindMode(true)
}

func (a *Agent) diskRecordedOfKindPinned() func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	disks := a.stagedDisks()
	if len(disks) == 0 {
		return nil
	}
	return func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
		for _, d := range disks {
			if !d.HasWindowKeyIndex() {
				return false, nil
			}
		}
		if len(disks) == 1 {
			return disks[0].RangePinnedKind(kind, visit)
		}
		seen := make(map[string]struct{})
		stopped := false
		for _, d := range disks {
			if stopped {
				break
			}
			used, err := d.RangePinnedKind(kind, func(name string, load func() (*models.Mock, error)) bool {
				if _, dup := seen[name]; dup {
					return true
				}
				seen[name] = struct{}{}
				if !visit(name, load) {
					stopped = true
					return false
				}
				return true
			})
			if err != nil || !used {
				return false, err
			}
		}
		return true, nil
	}
}

func (a *Agent) diskRecordedByName() func(name string) (*models.Mock, error) {
	disks := a.stagedDisks()
	if len(disks) == 0 {
		return nil
	}
	return func(name string) (*models.Mock, error) {
		if name == "" {
			return nil, nil
		}
		for _, d := range disks {
			loaded, err := d.LoadByNames([]string{name})
			if err != nil {
				return nil, err
			}
			if len(loaded) > 0 && loaded[0] != nil {
				return loaded[0], nil
			}
		}
		return nil, nil
	}
}

func (a *Agent) appStartDiskMetaSource() (proxyPkg.AppStartDiskMetaSource, bool) {
	v, ok := a.clientMocks.Load(uint64(0))
	if !ok {
		return nil, false
	}
	s, ok := v.(*ClientMockStorage)
	if !ok || s == nil {
		return nil, false
	}
	s.mu.RLock()
	disk := s.diskMocks
	unf := s.unfilteredDisk
	var resident []*models.Mock
	if n := len(s.filtered) + len(s.unfiltered); n > 0 {
		resident = make([]*models.Mock, 0, n)
		resident = append(resident, s.filtered...)
		resident = append(resident, s.unfiltered...)
	}
	allOnDisk := (disk != nil || unf != nil) && len(resident) == 0
	s.mu.RUnlock()
	if disk == nil && unf == nil && len(resident) == 0 {
		return nil, false
	}
	if disk == nil && len(resident) == 0 {
		return func(kind models.Kind, keys []string, includeOffHeapPerTest bool, isResident func(string) bool, skipMeta func(proxyPkg.OffHeapEntryMeta) bool, visit func(name string, load func() (*models.Mock, error)) bool) error {
			return unf.RangeKeysAppStartFiltered(kind, keys, true, includeOffHeapPerTest, isResident, skipMeta, func(name string, _ int64, load func() (*models.Mock, error)) bool {
				return visit(name, load)
			})
		}, allOnDisk
	}
	if unf == nil && len(resident) == 0 {
		return func(kind models.Kind, keys []string, includeOffHeapPerTest bool, isResident func(string) bool, skipMeta func(proxyPkg.OffHeapEntryMeta) bool, visit func(name string, load func() (*models.Mock, error)) bool) error {
			return disk.RangeKeysAppStartFiltered(kind, keys, false, includeOffHeapPerTest, isResident, skipMeta, func(name string, _ int64, load func() (*models.Mock, error)) bool {
				return visit(name, load)
			})
		}, allOnDisk
	}
	var resOnce sync.Once
	var resIdx map[models.Kind]map[string][]*models.Mock
	return func(kind models.Kind, keys []string, includeOffHeapPerTest bool, isResident func(string) bool, skipMeta func(proxyPkg.OffHeapEntryMeta) bool, visit func(name string, load func() (*models.Mock, error)) bool) error {
		type entry struct {
			name      string
			reqTsNano int64
			load      func() (*models.Mock, error)
		}
		var merged []entry
		seen := make(map[string]struct{})
		collect := func(d *proxyPkg.DiskMocks, includeSession bool) error {
			if d == nil {
				return nil
			}
			return d.RangeKeysAppStartFiltered(kind, keys, includeSession, includeOffHeapPerTest, isResident, skipMeta, func(name string, reqTsNano int64, load func() (*models.Mock, error)) bool {
				if name != "" {
					if _, dup := seen[name]; dup {
						return true
					}
					seen[name] = struct{}{}
				}
				merged = append(merged, entry{name: name, reqTsNano: reqTsNano, load: load})
				return true
			})
		}
		if err := collect(unf, true); err != nil {
			return err
		}
		if err := collect(disk, false); err != nil {
			return err
		}
		if len(resident) > 0 {
			resOnce.Do(func() { resIdx = buildAgentResidentKeyIndex(resident) })
			if byKey := resIdx[kind]; len(byKey) > 0 {
				for _, k := range keys {
					if k == "" {
						continue
					}
					for _, mk := range byKey[k] {
						if mk == nil {
							continue
						}
						if mk.Name != "" {
							if _, dup := seen[mk.Name]; dup {
								continue
							}
							seen[mk.Name] = struct{}{}
						}
						cur := mk
						merged = append(merged, entry{
							name:      cur.Name,
							reqTsNano: cur.Spec.ReqTimestampMock.UnixNano(),
							load:      func() (*models.Mock, error) { return cur, nil },
						})
					}
				}
			}
		}
		if len(merged) > 1 {
			sort.SliceStable(merged, func(i, j int) bool {
				return merged[i].reqTsNano < merged[j].reqTsNano
			})
		}
		for _, e := range merged {
			if !visit(e.name, e.load) {
				break
			}
		}
		return nil
	}, allOnDisk
}

func (a *Agent) diskRecordedHTTPWordSkel() proxyPkg.RecordedHTTPWordSkelSource {
	v, ok := a.clientMocks.Load(uint64(0))
	if !ok {
		return nil
	}
	storage, _ := v.(*ClientMockStorage)
	if storage == nil {
		return nil
	}
	storage.mu.RLock()
	var resident []*models.Mock
	for _, mk := range storage.filtered {
		if mk != nil && mk.Kind == models.HTTP && mk.Spec.HTTPReq != nil {
			resident = append(resident, mk)
		}
	}
	for _, mk := range storage.unfiltered {
		if mk != nil && mk.Kind == models.HTTP && mk.Spec.HTTPReq != nil {
			resident = append(resident, mk)
		}
	}
	var disks []*proxyPkg.DiskMocks
	if storage.diskMocks != nil {
		disks = append(disks, storage.diskMocks)
	}
	if storage.unfilteredDisk != nil {
		disks = append(disks, storage.unfilteredDisk)
	}
	storage.mu.RUnlock()
	if len(disks) == 0 && len(resident) == 0 {
		return nil
	}
	return func(windowKeys []string, visit func(name, method, rawURL string, body []byte) bool) error {
		seen := make(map[string]struct{}, len(resident))
		stopped := false
		for _, mk := range resident {
			if mk.Name != "" {
				if _, dup := seen[mk.Name]; dup {
					continue
				}
				seen[mk.Name] = struct{}{}
			}
			r := mk.Spec.HTTPReq
			var body []byte
			if r.BodyUndecoded {
				body = []byte(r.BodyRaw)
			} else if r.Body != "" {
				body = []byte(r.Body)
			}
			if !visit(mk.Name, string(r.Method), r.URL, body) {
				return nil
			}
		}
		dedupVisit := func(name, method, rawURL string, body []byte) bool {
			if name != "" {
				if _, dup := seen[name]; dup {
					return true
				}
				seen[name] = struct{}{}
			}
			if !visit(name, method, rawURL, body) {
				stopped = true
				return false
			}
			return true
		}
		for _, d := range disks {
			if stopped {
				break
			}
			if len(windowKeys) > 0 {
				usedIdx, err := d.RangeHTTPWordSkelByKeys(windowKeys, dedupVisit)
				if err != nil {
					return err
				}
				if usedIdx {
					continue
				}
			}
			if err := d.RangeHTTPWordSkelAll(dedupVisit); err != nil {
				return err
			}
		}
		return nil
	}
}

func (a *Agent) diskRecordedOfKindFiltered() proxyPkg.RecordedOfKindFilteredSource {
	disks := a.stagedDisks()
	if len(disks) == 0 {
		return nil
	}
	if len(disks) == 1 {
		return disks[0].RangeKindFiltered
	}
	return func(kind models.Kind, requestsOnly bool, skipMeta func(proxyPkg.OffHeapEntryMeta) bool, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
		seen := make(map[string]struct{})
		stopped := false
		skippedAny := false
		for _, d := range disks {
			if stopped {
				break
			}
			sk, err := d.RangeKindFiltered(kind, requestsOnly, skipMeta, func(name string, load func() (*models.Mock, error)) bool {
				if _, dup := seen[name]; dup {
					return true
				}
				seen[name] = struct{}{}
				if !visit(name, load) {
					stopped = true
					return false
				}
				return true
			})
			if sk {
				skippedAny = true
			}
			if err != nil {
				return skippedAny, err
			}
		}
		return skippedAny, nil
	}
}

func (a *Agent) diskRecordedOfKindMode(requestsOnly bool) func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
	disks := a.stagedDisks()
	if len(disks) == 0 {
		return nil
	}
	if len(disks) == 1 {
		if requestsOnly {
			return disks[0].RangeKindRequestsOnly
		}
		return disks[0].RangeKind
	}
	return func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
		seen := make(map[string]struct{})
		stopped := false
		for _, d := range disks {
			if stopped {
				break
			}
			rangeFn := d.RangeKind
			if requestsOnly {
				rangeFn = d.RangeKindRequestsOnly
			}
			err := rangeFn(kind, func(name string, load func() (*models.Mock, error)) bool {
				if _, dup := seen[name]; dup {
					return true
				}
				seen[name] = struct{}{}
				if !visit(name, load) {
					stopped = true
					return false
				}
				return true
			})
			if err != nil {
				return err
			}
		}
		return nil
	}
}
