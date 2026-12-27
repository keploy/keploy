package proxy

import (
	"errors"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// A test set is served to one start of the application: its staging stages
// the set's start (the recordings made before its first test, and the rest
// of its pool), and what the application's start-up consumes of it is spent
// for the set. That holds wherever keploy starts the application for each
// set. It does not hold where something else starts it again within a set: a
// replay pod whose application container dies as it boots and is restarted
// by the kubelet. Its next instance makes the same start-up calls, and found
// them spent: every one a miss, and the instance died of it too.
//
// RearmAppStart serves the set's start again to such an instance, and
// BeforeServing is how a build that can tell a new instance of the
// application from the processes it sees asks for it, on the connection that
// shows it, before anything on that connection is served.

// appStartStaging is a set's start as its staging staged it (appStart).
type appStartStaging struct {
	filtered, unfiltered, startup []*models.Mock
	end                           time.Time
	windowed                      bool
	poolWindowed                  bool
}

// ErrNoSetStart says RearmAppStart found no set's start to serve again: no
// test set is staged (or only by a staging that stages no set's start), or
// the next set's session began.
var ErrNoSetStart = errors.New("no test set's start is staged")

// ErrSetStarted says RearmAppStart found a test of the set run: the set's
// start is served again only to an instance of the application that starts
// before the set's first test, whose recordings nothing but the start-up has
// consumed. What a test consumed is that test's, and is never served again.
var ErrSetStarted = errors.New("a test of the set has run: keploy serves the set's start again only to an instance of the application that starts before the set's first test")

type startupNotMultiBootError struct{}

func (startupNotMultiBootError) Error() string {
	return "test set start carries no positive keploy.boot_epoch tag: re-arm is gated to multi-boot tagged startup bands"
}

// StartupNotMultiBoot marks ErrStartupNotMultiBoot so callers that do not
// import the sentinel directly can distinguish a boot-epoch gate skip via
// errors.As.
func (startupNotMultiBootError) StartupNotMultiBoot() bool { return true }

// ErrStartupNotMultiBoot says RearmAppStart skipped re-arming because
// boot-epoch gating is enabled (SetRearmRequiresBootEpoch) and the staged
// startup band has no positive keploy.boot_epoch tag (max startup boot epoch
// <= 0). Untagged recordings and single-boot epoch-0 bands keep their normal
// progression so a recorded crash-then-recover sequence is not turned into a
// crash loop.
var ErrStartupNotMultiBoot error = startupNotMultiBootError{}

var rearmRequiresBootEpoch atomic.Bool

// SetRearmRequiresBootEpoch configures whether RearmAppStart requires a
// positive keploy.boot_epoch tag in the staged startup band before re-arming.
// Safe to call on a typed-nil *MockManager so enterprise hooks can probe this
// capability through an interface assertion.
func (*MockManager) SetRearmRequiresBootEpoch(required bool) {
	rearmRequiresBootEpoch.Store(required)
}

// noteAppStartLocked keeps what a staging stages as the set's start when
// atStart (a models.BaseTime staging, not a scope's, while no test of the set
// has run), and forgets it otherwise: once a test has run the set's start is
// not served again (RearmAppStart), and the trees a test's window replaces it
// with are what is in force. The slices are kept, not the mocks copied: a
// staged mock is not written after it is pooled (ownForStaging), and they are
// the mocks the trees hold. A staging the replay makes again before any test
// (its re-registration with an agent it took for replaced) replaces it with
// what it stages then. Caller holds swapMu.
func (m *MockManager) noteAppStartLocked(filtered, unfiltered, startup []*models.Mock, end time.Time, atStart bool) {
	if !atStart {
		m.appStart = nil
		return
	}
	m.appStart = &appStartStaging{
		filtered:     append([]*models.Mock(nil), filtered...),
		unfiltered:   append([]*models.Mock(nil), unfiltered...),
		startup:      append([]*models.Mock(nil), startup...),
		end:          end,
		windowed:     m.activeUnfilteredWindow() != nil,
		poolWindowed: m.activeExactPoolWindow() != nil,
	}
}

// appStartRearmableInLocked is appStartRearmableLocked for a re-arm decided
// in test set set (0: whichever): ErrNoSetStart once the manager's set is
// another. Caller holds swapMu.
func (m *MockManager) appStartRearmableInLocked(set uint64) error {
	if set != 0 && m.setGen.Load() != set {
		return ErrNoSetStart
	}
	return m.appStartRearmableLocked()
}

// appStartRearmableLocked says why the set's start cannot be served again
// now, nil when it can (RearmAppStart). Caller holds swapMu.
func (m *MockManager) appStartRearmableLocked() error {
	if m.boundaryPending {
		return ErrNoSetStart
	}
	if m.testFiredThisSet || m.scopeFiredThisSet || m.exact.fired.Load() {
		return ErrSetStarted
	}
	if m.appStart == nil {
		return ErrNoSetStart
	}
	if rearmRequiresBootEpoch.Load() && m.MaxStartupBootEpoch(m.StartupCutoff(), "") <= 0 {
		return ErrStartupNotMultiBoot
	}
	return nil
}

// RearmAppStart serves the set's start again to a new instance of the
// application, which starts before any test of the set has run: as the
// set's staging served it, every one of its recordings unspent. It stages
// again, from models.BaseTime, what the set's staging staged (appStart),
// through that staging's own code: the trees are built afresh, a new staging
// epoch starts (so whatever the earlier instance consumed, outside every test
// under exact serving or out of its tier without it, is spent no more: the
// take log, the outside answers and the once-claims are the staging's), and
// every stateful cursor starts over, as the agent starts them over at the
// set's staging (ResetStatefulCursors). What it consumed as it started of the
// carry-over mocks is forgotten (bootTaken), and so are its serves
// (servedCount, the round's takes), which HasUnservedRecording reads, and,
// with the switch off, its spends of the set's background
// (consumeUnsetBackground). What the set's staging installed beside the
// trees stays as it is: the startup cutoff and the recorded windows, the
// exact view the agent installed and the pool it names, the background
// rules, the worker scope, the recording sources. Under the proven switch,
// what the earlier instance's start-up bound and served is not the new one's:
// as the set's own Mock does before its staging, the learn step begins a new
// set (the Proxy's re-arm hands that step, rearmAppStart), and a new variable
// set begins. What the earlier instance consumed stays in the consumed
// history the replay drains: the new instance consumes the same.
//
// It refuses once a test of the set has run (ErrSetStarted): the test's
// recordings are that test's, served once, and a set's start served again
// then would serve the start-up recordings in the window of the next test.
// ErrNoSetStart when no set's start is staged, or the next set's session
// began meanwhile. No test of the set opens while it runs: a test's window is
// staged, and an exact test opened, holding rearmMu, which it holds from its
// check to its staging.
func (m *MockManager) RearmAppStart() error { return m.rearmAppStart(nil, 0) }

// rearmAppStart is RearmAppStart, with learnNewSet, when not nil, the learn
// step's new set it begins under the proven switch before the variables'
// (the Proxy's, for the run's manager alone: the learn step is the run's).
// learnNewSet refuses (ErrSetStarted) once a test of the set began on the
// learn step: the replay begins a test there before it stages the test's
// mocks, so no flag of the manager's says it yet. Then nothing is re-armed.
// set, when not 0, is the test set the caller decided about
// (BeforeServing's): another set's start is not re-armed for it
// (ErrNoSetStart).
func (m *MockManager) rearmAppStart(learnNewSet func() error, set uint64) error {
	m.rearmMu.Lock()
	defer m.rearmMu.Unlock()
	m.swapMu.RLock()
	err := m.appStartRearmableInLocked(set)
	m.swapMu.RUnlock()
	if err != nil {
		return err
	}
	if provenswitch.ExactMatching() {
		if learnNewSet != nil {
			if err := learnNewSet(); err != nil {
				return err
			}
		}
		m.NewVariableSet()
	}
	m.keepRunOnlyForAnExactStartUp(models.BaseTime)
	if m.testHookRearm != nil {
		m.testHookRearm()
	}
	// Hold rearmConsumeMu exclusively across the consumption snapshot and tree
	// swap (strictly after rearmMu, before swapMu) so no in-flight consume can
	// race between the snapshot and the replacement staging.
	m.rearmConsumeMu.Lock()
	m.swapMu.Lock()
	// A test cannot have run since the check (rearmMu), but the next set's
	// session may have begun (ResetForReplaySession, which takes swapMu):
	// the set's start is that session's to stage then.
	if err := m.appStartRearmableInLocked(set); err != nil {
		m.swapMu.Unlock()
		m.rearmConsumeMu.Unlock()
		return err
	}
	start := m.appStart
	gated := rearmRequiresBootEpoch.Load()
	var evictedBefore, markedBefore map[string]struct{}
	if gated {
		addEvicted := func(name string) {
			if name == "" {
				return
			}
			if evictedBefore == nil {
				evictedBefore = make(map[string]struct{})
			}
			evictedBefore[name] = struct{}{}
		}
		m.startupRestorableMu.Lock()
		for _, e := range m.startupRestorable {
			if e.mock != nil {
				addEvicted(e.mock.Name)
			}
		}
		m.startupRestorableMu.Unlock()
		if st := m.exact.outside.cur.Load(); st != nil && st.epoch == m.stagingEpoch.Load() {
			st.spent.Range(func(k, _ any) bool {
				if name, ok := k.(string); ok {
					addEvicted(name)
				}
				return true
			})
			st.trailUsed.Range(func(k, _ any) bool {
				if name, ok := k.(string); ok {
					addEvicted(name)
				}
				return true
			})
			st.deliveryUsed.Range(func(k, _ any) bool {
				if name, ok := k.(string); ok {
					addEvicted(name)
				}
				return true
			})
		}
		if v := m.exactView(); v != nil {
			v.spent.Range(func(k, _ any) bool {
				if name, ok := k.(string); ok {
					addEvicted(name)
				}
				return true
			})
		}
	}
	m.consumedMu.Lock()
	if gated {
		usageOf := func(name string) (models.MockUsage, bool) {
			if st, ok := m.consumedPersistent[name]; ok {
				return st.Usage, true
			}
			if idx, ok := m.consumedIndex[name]; ok && idx >= 0 && idx < len(m.consumedList) {
				return m.consumedList[idx].Usage, true
			}
			return "", false
		}
		recordConsumed := func(name string) {
			if _, alreadyEvicted := evictedBefore[name]; alreadyEvicted {
				return
			}
			if u, ok := usageOf(name); ok && u == models.Deleted {
				if evictedBefore == nil {
					evictedBefore = make(map[string]struct{})
				}
				evictedBefore[name] = struct{}{}
				return
			}
			if markedBefore == nil {
				markedBefore = make(map[string]struct{})
			}
			markedBefore[name] = struct{}{}
		}
		for name, n := range m.servedCount {
			if n > 0 {
				recordConsumed(name)
			}
		}
		for name := range m.takenThisSession {
			recordConsumed(name)
		}
	}
	if m.servedCount != nil {
		m.servedCount = make(map[string]uint64)
	}
	m.setServed = nil
	m.takenThisSession = nil
	m.consumedMu.Unlock()

	var filtered, startup []*models.Mock
	if gated {
		cutoff := m.StartupCutoff()
		cursorSummary := buildCursorSeqSummary(evictedBefore, markedBefore, start.filtered, start.startup)
		filtered = m.filterRearmSliceLocked(start.filtered, evictedBefore, markedBefore, cursorSummary, cutoff)
		startup = m.filterRearmSliceLocked(start.startup, evictedBefore, markedBefore, cursorSummary, cutoff)
		m.forgetBootTakenFor(filtered, startup)
	} else {
		filtered = append([]*models.Mock(nil), start.filtered...)
		startup = append([]*models.Mock(nil), start.startup...)
		m.forgetAllBootTaken()
	}
	// With the switch off, a pool recording of the set's background that the
	// earlier instance consumed as it started is spent for the background
	// (consumeUnsetBackground): a call of the new instance that races into
	// the first test would be refused it. The background stays as the set
	// named it, every one of its recordings unspent.
	m.exact.bg.Load().forgetSpends()
	m.ownership.resetCounts()
	m.ResetStatefulCursors()
	// The earlier instance's startup counts end here, before the new one's
	// start is staged, so the two never mix; signalWindowChange writes them.
	m.takeStartupSummary(startupEndRestart, false)
	var unfiltered []*models.Mock
	if !start.windowed {
		unfiltered = append([]*models.Mock(nil), start.unfiltered...)
	}
	ownForStaging(&filtered, &unfiltered, &startup)
	if start.windowed || start.poolWindowed {
		var stageErr error
		retainUnf := false
		if w := m.activeUnfilteredWindow(); w != nil && w.InFlight() > 0 {
			// RearmAppStart respects the same in-flight guard as boundary
			// eviction — defer evicting active resident mocks while a matcher
			// call is in flight and log one structured WARN.
			w.evictionDeferredCount.Add(1)
			if m.logger != nil {
				m.logger.Warn("RearmAppStart deferred window eviction while matcher call is in flight",
					zap.Int64("inFlight", w.InFlight()))
			}
			retainUnf = true
		}
		if retainUnf {
			unfiltered = nil
		}
		// Never pass retainStartup=true at models.BaseTime: canRetainStartupLocked
		// unconditionally rejects BaseTime, and m.startup is replaced atomically
		// with a fresh TreeDb under treesMu so any in-flight call on the old
		// snapshot stays intact while ExactPoolWindow clears its admitted cache
		// for the restarted instance's boot.
		stageErr = m.setMocksWithWindowLockedRetainingOptionsMapping(filtered, unfiltered, startup, models.BaseTime, start.end, false, retainUnf, false, false, nil)
		if stageErr != nil {
			m.swapMu.Unlock()
			m.rearmConsumeMu.Unlock()
			if m.logger != nil {
				m.logger.Error("RearmAppStart failed to re-stage windowed app start", zap.Error(stageErr))
			}
			return stageErr
		}
	} else {
		m.setMocksWithWindowLocked(filtered, unfiltered, startup, models.BaseTime, start.end, false)
	}
	m.swapMu.Unlock()
	m.rearmConsumeMu.Unlock()
	m.signalWindowChange()
	m.placeWindowAt(models.BaseTime)
	if m.logger != nil {
		m.logger.Info("a new instance of the application started before the test set's first test: its start is served again, as the set's staging served it",
			zap.Int("stagedMocks", len(filtered)+len(startup)), zap.Int("sessionMocks", len(unfiltered)))
	}
	return nil
}

// forgetAllBootTaken forgets every carry-over mock the application consumed
// as it started (bootTaken): a new instance of it starts again
// (RearmAppStart).
func (m *MockManager) forgetAllBootTaken() {
	m.bootTakenMu.Lock()
	m.bootTaken = nil
	m.bootTakenMu.Unlock()
}

// forgetBootTakenFor forgets carry-over boot takes for mocks being re-staged,
// leaving any retired single-boot carry-over takes intact across restarts.
func (m *MockManager) forgetBootTakenFor(slices ...[]*models.Mock) {
	m.bootTakenMu.Lock()
	if len(m.bootTaken) > 0 {
		for _, list := range slices {
			for _, mk := range list {
				if mk != nil {
					delete(m.bootTaken, carryKeyOf(mk))
				}
			}
		}
	}
	m.bootTakenMu.Unlock()
}

type cursorSeqSummary struct {
	hasUnmarked bool
	keep        *models.Mock
}

func isSingleBootPerTestCandidate(mk *models.Mock) bool {
	if mk == nil || mk.Name == "" || !mk.TestModeInfo.IsFiltered {
		return false
	}
	if mk.TestModeInfo.Lifetime == models.LifetimeSession || mk.TestModeInfo.Lifetime == models.LifetimeConnection {
		return false
	}
	if mk.Spec.Metadata != nil && mk.Spec.Metadata["type"] == "config" {
		return false
	}
	return true
}

func buildCursorSeqSummary(evictedBefore, markedBefore map[string]struct{}, slices ...[]*models.Mock) map[string]cursorSeqSummary {
	if len(markedBefore) == 0 {
		return nil
	}
	summary := make(map[string]cursorSeqSummary)
	for _, list := range slices {
		for _, mk := range list {
			if !isSingleBootPerTestCandidate(mk) {
				continue
			}
			if _, evicted := evictedBefore[mk.Name]; evicted {
				continue
			}
			seqKey, ok := models.StatefulSequenceKey(mk)
			if !ok {
				continue
			}
			s := summary[seqKey]
			if _, marked := markedBefore[mk.Name]; !marked {
				s.hasUnmarked = true
			}
			if s.keep == nil || !mk.Spec.ReqTimestampMock.Before(s.keep.Spec.ReqTimestampMock) {
				s.keep = mk
			}
			summary[seqKey] = s
		}
	}
	return summary
}

// filterRearmSliceLocked copies list for a boot-epoch-gated re-arm, omitting
// mocks already consumed in an earlier boot of this set whose recording key
// carries no positive keploy.boot_epoch before cutoff. Re-staging updates
// m.appStart with the filtered slices so omitted mocks stay retired across
// further restarts of the same set.
//
// Evicted or spent single-consume mocks (evictedBefore: deleted from per-test
// or startup trees, or spent in exact serving) on single-boot keys are always
// retired. Cursor-saturate per-test mocks served via MarkMockAsUsed
// (markedBefore) are retired only when another mock remains for the same
// stateful sequence key, preserving the final saturation entry (and single-mock
// reusable entries) across restarts. Session, connection, config, unfiltered,
// and ConsumeReuse mocks are never retired. Caller holds swapMu.
func (m *MockManager) filterRearmSliceLocked(
	list []*models.Mock,
	evictedBefore, markedBefore map[string]struct{},
	cursorSummary map[string]cursorSeqSummary,
	cutoff time.Time,
) []*models.Mock {
	if len(list) == 0 {
		return nil
	}
	out := make([]*models.Mock, 0, len(list))
	for _, mk := range list {
		if mk == nil {
			continue
		}
		if isSingleBootPerTestCandidate(mk) {
			if _, evicted := evictedBefore[mk.Name]; evicted {
				if !m.mockKeyHasMultiBootLocked(cutoff, mk) {
					continue
				}
			} else if _, marked := markedBefore[mk.Name]; marked {
				if seqKey, ok := models.StatefulSequenceKey(mk); ok {
					s := cursorSummary[seqKey]
					keepLast := !s.hasUnmarked && s.keep == mk
					if !keepLast && !m.mockKeyHasMultiBootLocked(cutoff, mk) {
						continue
					}
				}
			}
		}
		out = append(out, mk)
	}
	return out
}

func (m *MockManager) mockKeyHasMultiBootLocked(cutoff time.Time, mk *models.Mock) bool {
	if mk == nil {
		return false
	}
	wks, _, _ := integrations.ExtractWindowKeys(mk)
	return m.MaxStartupBootEpoch(cutoff, mk.Kind, wks...) > 0
}

// BeforeServing, when a build sets it, is handed the process of each
// connection the proxy accepts in a replay (keploy test), the test worker
// and test set it is served in, and rearm, in either state of the proven switch, on the
// connection's own goroutine, before anything on the connection is served.
// A build that tells from it that the process is a new instance of the
// application, started again within the test set (its earlier instance, one
// that started in the same set, gone), calls rearm before it returns: the
// set's start is served again (MockManager.RearmAppStart) on the manager that
// serves the connection, and every call on the connection is served from it.
// It returns what RearmAppStart returned (ErrSetStarted, ErrNoSetStart), or
// why the connection has no manager.
//
// set is the serving manager's test set: its set generation, which moves at
// the first staging of each test set whose session the client began as a set
// (models.OutgoingOptions.StartsTestSet, ArmSetFence), and nowhere else (a
// re-registration of the set's mocks, a re-arm); 0 when the connection has no
// manager. It is the manager's own count: worker is the test worker instance
// whose manager serves the connection (0: the run's), and a worker's manager
// counts from its own start, so a build compares sets of the same worker
// alone (a worker served again counts afresh too). An
// instance of the application that started in an earlier set started on that
// set's start, not this one's: where keploy starts the application again for
// each set (a docker run app joins the agent's PID namespace), the next set's
// instance is no restart, and its set's staging served it the set's start
// already. A CLI that sends no StartsTestSet (one before 2026-10-17) leaves it
// at one number for the whole run: a build then reads such an instance as a
// restart, and re-arms the set's start it was just staged, before its first
// test. A connection made between a set's Mock and its staging is handed the
// set before's number while its instance's start-up is served from the new
// set's start: a build records an instance under the latest set any of its
// connections was handed. rearm re-arms only that set's start, on that
// manager: once the manager moved to another set, or another manager serves
// the connection, it returns ErrNoSetStart; once a worker began to be served,
// or the connection's worker ended, why the connection has no manager
// (connManager).
//
// The connections of the new instance must wait for the decision: a build
// that lets one of them be served before rearm returned has it served from
// the set's start as the earlier instance left it. A build decides under a
// lock of its own, so a second connection of the instance waits for the
// first's rearm.
//
// Set it before the proxy starts: it is read without synchronisation.
var BeforeServing func(proc Process, worker uint32, set uint64, rearm func() error)

// beforeServing hands BeforeServing the process proc of a connection served
// from the manager of the test worker instance inst (connManager).
func (p *Proxy) beforeServing(proc Process, inst uint32) {
	f := BeforeServing
	if f == nil {
		return
	}
	m, err := p.connManager(inst)
	if err == nil && m == nil {
		err = errNoMockManager
	}
	var set uint64
	if err == nil {
		set = m.setGen.Load()
	}
	f(proc, inst, set, func() error {
		if err != nil {
			return err
		}
		// The manager that serves the connection now: the build may have
		// waited (on another connection's re-arm) while a worker was served
		// or ended, or the run's manager was replaced. Its decision was about
		// m's set; another manager's is not re-armed for it.
		cur, curErr := p.connManager(inst)
		if curErr != nil {
			return curErr
		}
		if cur != m {
			return ErrNoSetStart
		}
		if m != p.getMockManager() {
			// A test worker's manager: the learn step is the run's, and
			// follows no worker's tests.
			return m.rearmAppStart(nil, set)
		}
		return m.rearmAppStart(p.learnNewSetForRearm, set)
	})
}

// learnNewSetForRearm begins the learn step's new set for a re-arm of the
// run's manager (rearmAppStart), as the set's Mock begins it, in one step
// with its check: refused (ErrSetStarted) once a test of the set began on the
// learn step (the replay's capture window opens a test there before its mocks
// are staged), so a re-arm never ends a test that has begun.
func (p *Proxy) learnNewSetForRearm() error {
	var err error
	p.learnBoundary(func(t *learn.Tracker) {
		if t == nil {
			return
		}
		if _, _, began := t.State(); began {
			err = ErrSetStarted
			return
		}
		t.NewSet()
	})
	return err
}
