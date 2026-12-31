package proxy

import (
	"context"
	"sort"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
)

// THE ROUND LOCK (integrations.RoundReader).
//
// Exact serving's round is what a learn step decides a call from: the view
// and the staging it is of, the learn tracker's test, what the view's own
// answered, and what the staging consumed, spent and claimed. Each change of
// it is made holding one lock, roundState.mu, and a snapshot reads every
// part of it holding the same lock, so it reads them of one instant:
//
//   - a consume's or a spend's settle, every delete door's,
//     UpdateUnFilteredMock's and MarkMockAsUsed's, with the tier's take of
//     one the view passes and the served observer told of it in the same
//     step (exactConsumeAt), and a spend by kind (spendByKindAt);
//   - a pairing's claim (claimPairingAt);
//   - a view's install, with the claims a retried test gives back, the
//     mocks of the tests begun, and the ahead answers it carries or voids
//     (installExactWith). The close before it (closeAhead) changes nothing
//     a snapshot reads: consumes check it under the view's own lock, and a
//     take checked against a snapshot waits for the install it announces,
//     then is refused for it (movedLocked);
//   - the learn tracker's begin, end and new set (LearnBoundary);
//   - a staging's new epoch (bumpStagingEpoch).
//
// Lock order: swapMu (read) before the round lock; the round lock before a
// view's mu and the leaves (claims, staging names, the tracker, the disk
// store's, and what a consume's tier takes in the settle: mirrorMu, hitMu,
// treesMu, connMu read, a tree's, carry.mu, outsideState.spendMu, windowMu
// read, consumedMu, revMu, answeredLog.mu, the kept learning's filedBases.mu
// and keptLoad.mu).
// Nothing holding it takes swapMu, a variables table's lock or a consume door:
// prepareOutside, which takes swapMu, runs before it. A view install that
// begins variables takes the variables' lock and then this one
// (variables.Table.StartOpening runs the install).
//
// What the replay drains (flagMockAsUsed), the revisions and the window
// signal move after a view's own serve, as before: a parser that keeps an
// index reads again. That the take answered this session
// (HasUnservedRecording) moves with the take, in the step (takeLocked): a
// view installed before the drain no longer shows the take spent. A
// consume the view passes goes through its tier inside the step, since the
// tier decides whether it is a serve at all.

// roundState is the round's state that changes holding mu alone.
type roundState struct {
	mu roundMutex
	// gen is the round's generation (integrations.RoundAt.Gen), and moved
	// what moved it last; bounds its boundary count
	// (integrations.RoundAt.Bounds), which moves with gen at a view's
	// install and a boundary of the learn tracker alone (boundary).
	gen    uint64
	bounds uint64
	moved  string
	// log is the current staging's take log.
	log roundLog
	// learn is what the learn tracker's boundaries (LearnBoundary) last
	// said; bound the test view bound to the tracker's current test number
	// while that test is open (nil: none since the number last moved, or
	// the tracker ended the test). One view per number: a
	// test's view installed while the tracker's open test is another
	// view's is not that test's (the previous test's end never reached the
	// tracker), and the tracker's next begin binds it.
	learn learnBinding
	bound *exactView
	// stagedSet is the learn tracker's set as the last staging found it
	// (bumpStagingEpoch): the tracker's own (MockManager.SetTrackerSetAt),
	// else learnBinding.set. One the tracker began after it is a set the
	// store has not staged (integrations.LearnRead.SetAhead).
	stagedSet uint64
	// onceClaims holds the keys claimed in the current pass over the set
	// (MockManager.ClaimOnce), reset under mu as each pass starts
	// (MockManager.startPassLocked). pass increments on each pass start so
	// a closing test view from an earlier pass never re-files mocks into
	// m.carry after a pass rewind.
	onceClaims map[string]struct{}
	pass       uint64
	// seededRewinds is the count of consumed-history rewinds last handed to
	// the manager (MockManager.SeedConsumedRewinds), and passRewinds the
	// highest one handed since the last staging, set to seededRewinds by
	// each staging (bumpStagingEpoch): a count above it is a retry cycle,
	// which starts a pass. Within a staging the count only rises, so a lower
	// one (a filter that carries none) starts nothing.
	seededRewinds uint64
	passRewinds   uint64
	// onWait and onRead are test seams, nil outside tests: onWait runs as a
	// change is about to take the lock (lockRound), onRead inside a
	// snapshot after each of its reads, with that read's name, and in
	// HasUnservedRecording between a recording's view read and its note
	// read (answeredIn). A test drives a change between any two reads with
	// them, never with sleeps. Only _test.go files assign them, so no
	// build that ships ever runs either.
	onWait func()
	onRead func(step string)
	// onTake is a test seam too: it runs as a take of any kind is written
	// to the take log (takeLocked), holding the round lock, with the take,
	// before the log reads it. For a consume or a spend, the step that
	// settles it has marked the recording spent in its view and has not
	// noted it taken (noteTakenLocked).
	onTake func(t integrations.Take)
	// onAnswerAgain is a test seam too: it runs as a held call is about to
	// be answered once more (heldScope.AnswerRepeatRead), its staging
	// checked, holding the round lock.
	onAnswerAgain func()
	// onSettled is a test seam too (MockManager.OnSettled): it runs once a
	// consume has settled as a serve and let the round lock go, before what
	// it tells the replay (flagMockAsUsed), with the recording's name.
	onSettled atomic.Pointer[func(name string)]
	// onConsume is a test seam too (MockManager.OnConsume): it runs as a
	// consume is about to be settled, no lock held.
	onConsume atomic.Pointer[func(name string)]
	// moveCh is closed, and dropped, as the round moves (bump, a staging,
	// the manager's Close): a call waiting for the store to open the test
	// the learn tracker began (AwaitRoundMove) wakes on it. Made by the
	// first waiter; nil while none waits. closed: the manager was closed,
	// so no move is told any more.
	moveCh chan struct{}
	closed bool
	// onAwaitMove is a test seam, nil outside tests: it runs as a call
	// starts to wait in AwaitRoundMove, the round lock not held, so a test
	// moves the round after the call waits through no clock.
	onAwaitMove func()
}

// learnBinding is the learn tracker as its last boundary left it.
type learnBinding struct {
	// routed: a boundary of the tracker reached this manager.
	routed bool
	number uint64
	open   bool
	// set is the test number the tracker's running set began at
	// (learn.Tracker.SetAt).
	set uint64
	// fromAwaiting is true when LearnBoundary observed BeginAwaiting for this
	// open test number (keploy test's /test-capture/begin before
	// ServeExactTestPreSend / ReleaseExactTest; the test's request has not
	// gone out yet, so calls arriving while the store still shows its pool
	// view stay "between tests").
	fromAwaiting bool
}

// roundLog is one staging's take log (integrations.Take): appended to,
// never written again, so a snapshot shares it.
type roundLog struct {
	epoch uint64
	takes []integrations.Take
	// ahead is, by name, the entry of each ahead answer no view has
	// carried or voided yet; taken, the names of the recordings consumed or
	// spent in the staging and not given back since. A pairing's claims
	// are the staging's claimed set's (exactClaimed).
	ahead map[string]int
	taken map[string]bool
	// byTest is, by test, the entries of what its views answered in the
	// staging that a view of it installed again gives back (reopenLocked):
	// its own and the shared recordings it consumed, and the ahead answers
	// carried into it (their TakeConsumed entries).
	byTest map[string][]int
	// voided holds the names of TakeVoided entries in takes as a copy-on-write
	// immutable map so RoundMeta can share it in O(1) with zero copies.
	voided map[string]struct{}
	// lastStagingSpend maps mock name -> index in takes of its latest
	// non-ForView TakeSpent entry not yet restored, so restoreLocked costs
	// O(len(names)) instead of scanning all takes.
	lastStagingSpend map[string]int
}

// lockRound takes the round lock for a change (onWait first).
func (m *MockManager) lockRound() {
	if f := m.exact.round.onWait; f != nil {
		f()
	}
	m.exact.round.mu.Lock()
}

// boundary moves the round's boundary count and its generation, holding its
// lock: a view's install, a boundary of the learn tracker. A call marked
// before it is moved (integrations.CallRound.MovedSince).
func (r *roundState) boundary(why string) {
	r.bounds++
	r.bump(why)
}

// bump moves the round's generation, holding its lock, and wakes every call
// waiting for it to move (AwaitRoundMove).
func (r *roundState) bump(why string) {
	r.gen++
	r.moved = why
	r.wakeLocked()
}

// wakeLocked wakes every call waiting for the round to move
// (AwaitRoundMove), holding the round lock.
func (r *roundState) wakeLocked() {
	if r.moveCh != nil {
		close(r.moveCh)
		r.moveCh = nil
	}
}

// AwaitRoundMove implements integrations.RoundWaiter: it waits until the
// round moves from at, its generation (a view's install, a boundary of the
// learn tracker: a test's begin or end on it, a new set) or its staging, or
// ctx ends, whose error it returns. moved is true once it moved, at once
// where it moved already; false, at once, where this manager cannot tell
// the move a call waits for: no exact serving, a learn tracker whose
// boundaries never reached it (its begins and ends then move no
// generation), or a manager closed (Close wakes its waiters so). It holds no
// lock while it waits, so a boundary, an install or a staging takes the
// round lock as ever. No clock: a waiter wakes on the move alone. A waiter
// scheduled only after the store ended the test it waited for reads the
// round moved on, and its call gets the moved miss: accepted as
// fail-closed, the same class as learn.Tracker.AwaitRequest's.
func (m *MockManager) AwaitRoundMove(ctx context.Context, at integrations.RoundAt) (moved bool, err error) {
	r := &m.exact.round
	r.mu.Lock()
	switch {
	case r.closed || !r.learn.routed || m.exactView() == nil:
		r.mu.Unlock()
		return false, nil
	case r.gen != at.Gen || m.stagingEpoch.Load() != at.Epoch:
		r.mu.Unlock()
		return true, nil
	}
	if r.moveCh == nil {
		r.moveCh = make(chan struct{})
	}
	ch, hook := r.moveCh, r.onAwaitMove
	r.mu.Unlock()
	if hook != nil {
		hook()
	}
	select {
	case <-ch:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	r.mu.Lock()
	closed := r.closed
	r.mu.Unlock()
	return !closed, nil
}

// OnAwaitRoundMove makes the manager call f as a call starts to wait in
// AwaitRoundMove, the round lock not held: the agent's tests order the
// round's moves, and keploy test's settle, after a waiting call through no
// clock. nil calls nothing.
func (m *MockManager) OnAwaitRoundMove(f func()) {
	r := &m.exact.round
	r.mu.Lock()
	r.onAwaitMove = f
	r.mu.Unlock()
}

// closeRound wakes every call waiting for the round to move, for good: the
// manager is closed (Close), and its round moves no more.
func (m *MockManager) closeRound() {
	r := &m.exact.round
	r.mu.Lock()
	r.closed = true
	r.wakeLocked()
	r.mu.Unlock()
}

// logLocked is the current staging's take log, holding the round lock: a
// staging after the one it was of starts it afresh.
func (m *MockManager) logLocked() *roundLog {
	l := &m.exact.round.log
	if e := m.stagingEpoch.Load(); l.epoch != e {
		*l = roundLog{epoch: e}
	}
	return l
}

// lightweightServedStub returns a payload-free *models.Mock preserving identity
// and classification fields (Name, Kind, TestModeInfo, ReqTimestampMock,
// ResTimestampMock, plus fresh per-stub copies of any classification metadata
// keys and AsyncMeta present on mk) so long-lived take logs do not pin served
// request/response payloads or weak-pointer caches keyed on the original
// *models.Mock pointer. No metadata key is fabricated and no map or AsyncMeta
// is shared across stubs.
func lightweightServedStub(mk *models.Mock) *models.Mock {
	if mk == nil {
		return nil
	}
	stub := &models.Mock{
		Name:         mk.Name,
		Kind:         mk.Kind,
		TestModeInfo: mk.TestModeInfo,
		Spec: models.MockSpec{
			ReqTimestampMock: mk.Spec.ReqTimestampMock,
			ResTimestampMock: mk.Spec.ResTimestampMock,
		},
	}
	if len(mk.Spec.Metadata) > 0 {
		var meta map[string]string
		for _, key := range [3]string{models.MetadataLifetimeKey, "type", "connID"} {
			if v, ok := mk.Spec.Metadata[key]; ok {
				if meta == nil {
					meta = make(map[string]string, 2)
				}
				meta[key] = v
			}
		}
		stub.Spec.Metadata = meta
	}
	if mk.Spec.Async != nil {
		cp := *mk.Spec.Async
		stub.Spec.Async = &cp
	}
	return stub
}

// takeMockRef returns the *models.Mock to store in roundLog.takes. Only HTTP
// non-voided takes are stubbed: audited across keploy, integrations, and
// enterprise, every reader of roundLog.takes / RoundSnapshot.Taken for HTTP
// reads only Name, Kind, and lifecycle flags, except RoundSnapshot.Voided()
// (which http.learnScopeIn reads for TakeVoided entries). Every other kind
// and every TakeVoided entry keep the original pointer untouched.
func takeMockRef(t integrations.Take) *models.Mock {
	mk := t.Mock
	if mk == nil || mk.Kind != models.HTTP || t.How == integrations.TakeVoided {
		return mk
	}
	return lightweightServedStub(mk)
}

// takeLocked writes t to the current staging's take log, holding the round
// lock, and returns its index.
func (m *MockManager) takeLocked(t integrations.Take) int {
	if f := m.exact.round.onTake; f != nil {
		f(t)
	}
	t.Mock = takeMockRef(t)
	l := m.logLocked()
	switch t.How {
	case integrations.TakeCarried, integrations.TakeVoided, integrations.TakeRestored:
	default:
		t.Of = -1
	}
	l.takes = append(l.takes, t)
	i := len(l.takes) - 1
	if t.Mock == nil {
		return i
	}
	byTest := func(test string, at int) {
		if l.byTest == nil {
			l.byTest = map[string][]int{}
		}
		l.byTest[test] = append(l.byTest[test], at)
	}
	switch t.How {
	case integrations.TakeRestored:
		delete(l.taken, t.Mock.Name)
		if at, ok := l.lastStagingSpend[t.Mock.Name]; ok && at == t.Of {
			delete(l.lastStagingSpend, t.Mock.Name)
		}
	case integrations.TakeVoided:
		if _, exists := l.voided[t.Mock.Name]; !exists {
			next := make(map[string]struct{}, len(l.voided)+1)
			for k := range l.voided {
				next[k] = struct{}{}
			}
			next[t.Mock.Name] = struct{}{}
			l.voided = next
		}
		m.forgetVoidedLocked(t.Mock.Name)
	case integrations.TakeCarried:
		if t.Of >= 0 {
			byTest(t.Test, t.Of)
		}
	case integrations.TakeConsumed, integrations.TakeSpent:
		if l.taken == nil {
			l.taken = map[string]bool{}
		}
		l.taken[t.Mock.Name] = true
		m.noteTakenLocked(t.Mock.Name)
		if t.How == integrations.TakeSpent && !t.ForView {
			if l.lastStagingSpend == nil {
				l.lastStagingSpend = map[string]int{}
			}
			l.lastStagingSpend[t.Mock.Name] = i
		}
		switch {
		case t.Ahead:
			if l.ahead == nil {
				l.ahead = map[string]int{}
			}
			l.ahead[t.Mock.Name] = i
		case t.How == integrations.TakeConsumed && t.Test != "":
			byTest(t.Test, i)
		}
	}
	return i
}

// noteTakenLocked counts the recording named name as one that answered this
// session (servedThisSession), holding the round lock, in the step that
// takes it. What the replay counts of the serve (flagMockAsUsed) is written
// only once the round lock is let go, a pool view's ahead only as the next
// test opens: a view installed before then, the next test's or the pool's,
// no longer reports the take spent (MockSpent), and a call held for a
// recording no call took yet (integrations.UnservedRecordingFinder) would
// read the taken one as unserved until a window change no test may bring.
// The note is that count ahead of it, and reads as the count does once
// the take is settled: a take given back later (TakeRestored) answered all
// the same, as the replay's count of it stays, and a pool view's ahead
// voided did not (forgetVoidedLocked).
func (m *MockManager) noteTakenLocked(name string) {
	m.consumedMu.Lock()
	if m.takenThisSession == nil {
		m.takenThisSession = map[string]bool{}
	}
	m.takenThisSession[name] = true
	m.consumedMu.Unlock()
}

// forgetVoidedLocked takes back, holding the round lock, the note of a pool
// view's ahead answer of the recording named name that a view install
// voided (TakeVoided: the test it was answered for did not open next). The
// replay never counts that answer (ServeExactTest flags a carried one
// alone), so the recording answered no request of this session's, as it
// reads with no note. No other take of it is noted in between: the pool
// view holds it as its own, consumed, from the take to the install that
// voids it, and refuses every other door's take of it.
func (m *MockManager) forgetVoidedLocked(name string) {
	m.consumedMu.Lock()
	delete(m.takenThisSession, name)
	m.consumedMu.Unlock()
}

// takenInStagingLocked reports whether name was consumed or spent in the
// current staging (the take log), and not given back since, holding the
// round lock.
func (m *MockManager) takenInStagingLocked(name string) bool {
	return m.logLocked().taken[name]
}

// reopenLocked writes, holding the round lock as v, a test's view, is
// installed, that what an earlier view of the same test answered in the
// staging answers again: a test opened again (a retry) starts its own, the
// shared recordings it answered with (exactClaims.release) and the ahead
// answers carried into it afresh, as v shows them unconsumed. One
// TakeRestored entry per answer of a recording v holds (Of: its
// TakeConsumed entry), each given back once.
func (m *MockManager) reopenLocked(v *exactView) {
	l := m.logLocked()
	given := l.byTest[v.test]
	if len(given) == 0 {
		return
	}
	delete(l.byTest, v.test)
	for _, i := range given {
		mk := l.takes[i].Mock
		if _, held := v.index[mk.Name]; !held {
			continue
		}
		m.takeLocked(integrations.Take{Mock: mk, How: integrations.TakeRestored, Gen: v.round, Test: v.test, Of: i})
	}
}

// settleAheadLocked writes, holding the round lock as into is installed,
// what became of each ahead answer of the pool view into replaces
// (answered): carried into into's test, kept by a pool view that names it
// again, or voided (carriedTo).
func (m *MockManager) settleAheadLocked(r *roundState, answered []aheadAnswer, into *exactView, carriedTo func(name string) (carried, kept bool)) {
	for _, a := range answered {
		name := a.owned.Name
		carried, kept := carriedTo(name)
		if kept {
			continue
		}
		l := m.logLocked()
		of, ok := l.ahead[name]
		if !ok {
			of = -1
		}
		delete(l.ahead, name)
		how := integrations.TakeVoided
		if carried {
			how = integrations.TakeCarried
		}
		m.takeLocked(integrations.Take{Mock: a.owned, How: how, Gen: r.gen, Test: into.test, Of: of})
	}
}

// restoreLocked writes, holding the round lock, that each of names the
// staging spent, and did not give back since, answers again
// (RestartExactKey: a TakeRestored entry of its last spend), and moves the
// round's generation: a take decided on a snapshot before it is refused.
func (m *MockManager) restoreLocked(names []string) {
	r := &m.exact.round
	l := m.logLocked()
	r.bump("a test process claimed its key again: what it spent answers again")
	test := ""
	if v := m.exact.view.Load(); v != nil {
		test = v.test
	}
	seen := make(map[string]struct{}, len(names))
	for _, n := range names {
		if _, dup := seen[n]; dup {
			continue
		}
		seen[n] = struct{}{}
		if i, ok := l.lastStagingSpend[n]; ok && i >= 0 && i < len(l.takes) {
			m.takeLocked(integrations.Take{Mock: l.takes[i].Mock, How: integrations.TakeRestored, Gen: r.gen, Test: test, Of: i})
		}
	}
}

// stagedRecording is the staging's own recording of mk's name (what a
// spend for the staging is checked against), or mk.
func (m *MockManager) stagedRecording(mk *models.Mock) *models.Mock {
	if st := m.exact.outside.cur.Load(); st != nil && st.epoch == m.stagingEpoch.Load() {
		if r := m.resolveOutsideStaged(st, mk); r != nil {
			return r
		}
	}
	return mk
}

// bumpStagingEpoch starts a new staging epoch, holding the round lock: a
// snapshot reads one staging's take log and epoch together. Called holding
// swapMu, which comes before it.
func (m *MockManager) bumpStagingEpoch() {
	m.lockRound()
	// The outside answers of the staging before (prepareOutside) hold every
	// recording it staged: let them go with that staging's trees, not at the
	// next call outside every test, which may come only well into this
	// staging, or never. They go before the epoch moves on, and they are
	// built only under swapMu, which this staging holds, with the epoch read
	// there: so the outside answers are, at every instant, none or the
	// current staging's, and no read that takes no lock (outsideNow) ever
	// sees a past staging's answers under the new epoch.
	m.exact.outside.cur.Store(nil)
	if f := m.exact.outside.onLetGo; f != nil {
		f()
	}
	m.stagingEpoch.Add(1)
	m.startPassLocked()
	m.exact.round.passRewinds = m.exact.round.seededRewinds
	// The set the tracker began last is staged now, whichever it is: the
	// tracker's own (SetTrackerSetAt), as its set may have begun before any
	// of its boundaries reached this manager.
	if f := m.trackerSetAt.Load(); f != nil {
		m.exact.round.stagedSet = (*f)()
	} else {
		m.exact.round.stagedSet = m.exact.round.learn.set
	}
	m.exact.round.wakeLocked()
	m.exact.round.mu.Unlock()
}

// startPassLocked starts a new pass over the set on m: what the pass before
// claimed (ClaimOnce) is not this pass's, so a recorded occurrence is
// delivered once in each pass. Every pass start calls it, holding the round
// lock: a staging (bumpStagingEpoch), a replay session
// (ResetForReplaySession), and a retry cycle of keploy test, which the agent
// hands the manager as a higher count of the set's consumed-history rewinds
// (SeedConsumedRewinds) before the cycle's first test is served. A staging is
// a set's (keploy test's, or an attempt of it), and with the proven switch
// off also each begin and end of a keploy mock replay test that has no worker
// pid (SetScopeMocks): those stage the pool again, so what it carries is
// delivered once per such test. The deferred streaming tests going back to
// an earlier window start no pass: they run the test cases the pass left for
// last, once each, so what the pass claimed stays claimed.
func (m *MockManager) startPassLocked() {
	m.exact.round.onceClaims = nil
	m.exact.round.pass++
	if m.exact.view.Load() != nil && m.carry != nil {
		m.carry.reset()
	}
}

// ClaimOnce atomically records key in this manager's current pass over the
// set and returns true only for the first caller. The claimed set is reset
// under the round lock as each pass starts (startPassLocked), so separate
// managers stay independent and per-connection wrappers delegating here share
// one per-pass claim set.
func (m *MockManager) ClaimOnce(key string) bool {
	if m == nil {
		return true
	}
	m.lockRound()
	defer m.exact.round.mu.Unlock()
	if m.exact.round.onceClaims == nil {
		m.exact.round.onceClaims = make(map[string]struct{})
	}
	if _, exists := m.exact.round.onceClaims[key]; exists {
		return false
	}
	m.exact.round.onceClaims[key] = struct{}{}
	return true
}

var (
	_ integrations.MockMemDb            = (*MockManager)(nil)
	_ integrations.MockMemDb            = (*roundScope)(nil)
	_ integrations.MockMemDb            = (*heldScope)(nil)
	_ integrations.StartupServeTracker  = (*MockManager)(nil)
	_ integrations.StartupWireDigestOpt = (*MockManager)(nil)
)

// roundGuard is a take checked against a snapshot's round (at): refused, and
// why kept, once the store moved from it. in is the request the take serves,
// as its parser said (integrations.ServingIn), told to the served observer;
// free: a guard of ServingFor that checks no round. staging: a guard of a
// call's mark (HoldToRound) that checks the staging alone (at.Epoch): a view
// replaced within it, at a test's begin or end, is still the call's set, and
// a consume that finds its view closed is settled in the view that replaces
// it, as one with no guard is. restaged: a staging guard found the staging
// moved. readIn: the view a staging guard's call was read in (its mark's),
// in which the call's reads, walk and worker spend are made
// (heldScope.readView, heldScope.SequenceView, windowed); nil when they are
// made in the view in force (heldScope.readView says when).
type roundGuard struct {
	at              integrations.RoundAt
	moved           string
	in              *learn.Flight
	free            bool
	staging         bool
	restaged        bool
	readIn          *exactView
	callAt          time.Time
	startKeepSeq    uint64
	hasStartKeepSeq bool
}

// readAtAppStart reports whether the call guarded by g was read before the
// first test fired (on an app-start pool view), even if it commits after the
// first test opened.
func (g *roundGuard) readAtAppStart(v *exactView) bool {
	if g != nil && g.readIn != nil {
		return g.readIn.atAppStart
	}
	return v != nil && v.atAppStart
}

// windowed reports whether a consume settled in v is a test window's: made
// by a call read in a test's view. It decides which spend of the worker
// scope the consume reads and makes (exactView.spendsInTests,
// spentOutsideIn): the windows' or the calls' between tests. A staging
// guard's call (HoldToRound) settles in the view in force, which a test's
// begin or end may have installed since its read; its spend is made in the
// view its reads are (heldScope.readView), as its walk is
// (heldScope.SequenceView): the view it was read in (readIn) while it reads
// there. So a call read between tests that commits after the next test
// opened never spends a worker recording for the windows, nor one read in a
// test that commits after its end for the calls between tests: a window's
// answers never move with when a call's commit lands. A call that reads the
// view in force (one marked where the learn tracker was ahead of the store,
// decided in the test the store opens next) spends there too, so a worker
// recording it is answered in a window is spent for the windows. Any other
// consume settles in the view it was read in (a guard of the round refuses
// one the round moved under), or tells no read: v's.
func (g *roundGuard) windowed(v *exactView) bool {
	if g != nil && g.readIn != nil {
		return g.readIn.test != ""
	}
	return v.test != ""
}

// checks says g checks its take against a round: a guard, not ServingFor's.
func (g *roundGuard) checks() bool { return g != nil && !g.free }

// flight is the request g's take serves; nil for none said, or no g.
func (g *roundGuard) flight() *learn.Flight {
	if g == nil {
		return nil
	}
	return g.in
}

// refuse keeps why the first move refused a take.
func (g *roundGuard) refuse(why string) {
	if g.moved == "" {
		g.moved = why
	}
}

// movedLocked says, holding the round lock, what moved since at was read
// with v in force: "" when nothing did. wait, when not nil, says v is
// closed, its replacement not installed yet: the round is about to move.
// The take is to wait for it (outside the round lock), then be checked
// again, and refused for the install: a caller that read the round again
// at once would read the closing view, and take, be refused and read
// again, until the install lands.
func (m *MockManager) movedLocked(at integrations.RoundAt, v *exactView) (why string, wait <-chan struct{}) {
	r := &m.exact.round
	switch {
	case m.exactView() == nil:
		return "exact serving ended", nil
	case m.stagingEpoch.Load() != at.Epoch:
		return restagedWhy, nil
	case r.gen != at.Gen:
		return "the round moved since it was read: " + r.moved, nil
	}
	if v != nil {
		v.mu.Lock()
		wait = v.closedWait()
		v.mu.Unlock()
	}
	return "", wait
}

// guardLocked checks a take against g's round, holding the round lock:
// refused, the lock let go and why kept in g, when the round moved; wait,
// the lock let go, when it is about to (movedLocked). ok: the take goes on,
// holding the lock. With no g, every take goes on.
func (m *MockManager) guardLocked(g *roundGuard, v *exactView) (ok bool, wait <-chan struct{}) {
	if !g.checks() {
		return true, nil
	}
	if g.staging {
		if m.stagingEpoch.Load() == g.at.Epoch {
			return true, nil
		}
		m.exact.round.mu.Unlock()
		g.restaged = true
		g.refuse(restagedWhy)
		return false, nil
	}
	why, wait := m.movedLocked(g.at, v)
	if why == "" && wait == nil {
		return true, nil
	}
	m.exact.round.mu.Unlock()
	if why != "" {
		g.refuse(why)
	}
	return false, wait
}

// LearnBoundary runs step (the learn tracker's Begin, End or NewSet) on t
// holding the round lock, and moves the round's generation: a snapshot reads
// the tracker and the store's view of one instant, and a test's view is
// bound to the tracker's open test (the agent's proxy routes every boundary
// of its tracker here). A test's view installed with the tracker's test open
// is that test's, unless a view is bound to that test already (the previous
// test's end never reached the tracker); one installed with none open, or
// after another view was bound to the open test, is the test the tracker
// begins next. A view of a tracker whose boundaries never reach this
// manager is bound to none (integrations.RoundSnapshot.Phase then reads a
// test's view with the tracker open as in the test).
func (m *MockManager) LearnBoundary(t *learn.Tracker, step func(*learn.Tracker)) {
	if t == nil {
		// No tracker: nothing for a view to be bound to.
		step(t)
		return
	}
	m.lockRound()
	defer m.exact.round.mu.Unlock()
	step(t)
	r := &m.exact.round
	n, open, _ := t.State()
	awaiting := t.Awaiting()
	if !r.learn.routed || n != r.learn.number {
		// A new test number: no view is its yet.
		r.bound = nil
	}
	r.learn = learnBinding{
		routed:       true,
		number:       n,
		open:         open,
		set:          t.SetAt(),
		fromAwaiting: open && awaiting,
	}
	if !open {
		// The bound view is read only while its test is open
		// (endedLocked), and a number the tracker ended never opens
		// again (each begin moves it): let the ended test's view, and
		// the recordings it holds, go now, not at the next begin.
		r.bound = nil
		r.boundary("the learn tracker ended its test")
		return
	}
	r.boundary("the learn tracker began a test")
	// A test's view the store installed before the tracker began this test
	// (it opened the test first), and bound to none, is the test the
	// tracker begins now.
	if v := m.exact.view.Load(); v != nil && v.test != "" && !v.learnBound && r.bound == nil {
		v.learnNumber, v.learnBound = n, true
		r.bound = v
	}
}

// bindLocked binds v, a test's view being installed, to the learn tracker's
// open test, holding the round lock: when the tracker's boundaries reach
// this manager, a test is open on it, and no view is bound to that test
// yet. A second view installed under one open test is bound to none: the
// open test is the first's, and the tracker's next begin binds the second.
func (r *roundState) bindLocked(v *exactView) {
	if !r.learn.routed || !r.learn.open || r.bound != nil {
		return
	}
	v.learnNumber, v.learnBound = r.learn.number, true
	r.bound = v
}

// endedLocked is, holding the round lock, the view bound to the test the
// learn tracker has open (number, open) where v, the view in force, is not
// it: the store installed its pool view, or a test's view bound to none,
// after that test's, while the tracker kept the test open
// (integrations.RoundSnapshot.Ended). nil otherwise. It is the view last
// bound to that number (roundState.bound): an older test's view where a view
// was opened and ended without its test's begin reaching the tracker, and
// one that survives a staging of the set again until the tracker ends that
// test. Held as a call's own, it fails closed either way.
func (r *roundState) endedLocked(v *exactView, number uint64, open bool) *exactView {
	if b := r.bound; open && b != nil && !v.learnBound && b.learnNumber == number {
		return b
	}
	return nil
}

// phaseLocked is where the round is (integrations.RoundPhase), from v and
// the tracker read l, holding the round lock, with which side moved at a
// boundary, and the test the store ended that the tracker still has open
// (integrations.RoundSnapshot.Ended).
func (m *MockManager) phaseLocked(v *exactView, l integrations.LearnRead) (phase integrations.RoundPhase, boundary, ended string) {
	open := l.Open
	if !l.Bound {
		// No tracker read: the store's view alone.
		open = v.test != ""
	}
	if l.Bound && l.SetAhead {
		// The tracker began a set the store has not staged: whatever view
		// the store shows, its pool's or a test's, is the set before's.
		return integrations.RoundBoundary, "the learn tracker began a test set the store has not staged", ""
	}
	if v.test != "" {
		switch {
		case !open:
			return integrations.RoundBoundary, "the store shows " + v.test + "'s view and the learn tracker has no test open", ""
		case l.Bound && v.learnBound && v.learnNumber != l.Number:
			return integrations.RoundBoundary, "the learn tracker began another test than " + v.test + ", whose view the store still shows", ""
		}
		if l.Bound {
			if b := m.exact.round.endedLocked(v, l.Number, true); b != nil {
				return integrations.RoundBoundary, "the learn tracker's open test is " + b.test + "'s, and the store shows " + v.test + "'s view", b.test
			}
		}
		return integrations.RoundInTest, "", ""
	}
	if !open {
		if !m.exact.fired.Load() {
			return integrations.RoundStartUp, "", ""
		}
		return integrations.RoundBetween, "", ""
	}
	if b := m.exact.round.endedLocked(v, l.Number, open); b != nil {
		return integrations.RoundBoundary, "the store ended " + b.test + ", which the learn tracker still has open", b.test
	}
	return integrations.RoundBoundary, "the learn tracker began a test the store has not opened", ""
}

// RoundSnapshot implements integrations.RoundReader: every part read holding
// swapMu (read) and the round lock, which every change of the round takes.
func (m *MockManager) RoundSnapshot(q integrations.RoundQuery) (integrations.RoundSnapshot, bool) {
	markedAt := time.Now()
	m.swapMu.RLock()
	defer m.swapMu.RUnlock()
	r := &m.exact.round
	r.mu.Lock()
	defer r.mu.Unlock()
	v := m.exact.view.Load()
	preSend := v != nil && v.isBeforeReqSent(markedAt)
	if preSend {
		v = v.preSendPool
	}
	if v == nil {
		bg, exact := m.servedBackground(nil)
		if !exact || q.Kind == "" {
			return integrations.RoundSnapshot{}, false
		}
		epoch := m.stagingEpoch.Load()
		// Phase stays zero (not RoundStartUp) because no exact view is
		// installed here (unset background serving, e.g. inside an open
		// keploy-mock scope), so CallRound().BeforeFirstTest() stays false.
		s := integrations.RoundSnapshot{
			At:               integrations.RoundAt{Epoch: epoch, Gen: r.gen, Bounds: r.bounds},
			Reads:            m.windowReads.Load(),
			Open:             exact,
			Background:       true,
			BackgroundUnused: m.unsetBackground(q.Kind, bg),
			BackgroundSpent:  m.unsetSpentBackground(q.Kind, bg),
			MarkedAt:         markedAt,
		}
		parts := integrations.RoundParts{
			Windows:          m.testWindows.Load(),
			PoolNames:        m.exact.poolNames.Load(),
			BackgroundPool:   bg.pool,
			BackgroundWorker: bg.worker,
		}
		m.windowMu.RLock()
		parts.WindowStart, parts.WindowEnd = m.windowStart, m.windowEnd
		m.windowMu.RUnlock()
		return s.WithParts(parts), true
	}
	read := func(step string) {
		if r.onRead != nil {
			r.onRead(step)
		}
	}
	l := m.logLocked()
	n := len(l.takes)
	s := integrations.RoundSnapshot{
		At:         integrations.RoundAt{Epoch: l.epoch, Gen: r.gen, Bounds: r.bounds, Taken: n},
		Reads:      m.windowReads.Load(),
		Test:       v.test,
		Ahead:      v.test == "" && len(v.owned) > 0,
		Fired:      m.exact.fired.Load(),
		Background: v.bg != nil,
		Staging:    v.staging,
		Taken:      l.takes[:n:n],
		MarkedAt:   markedAt,
	}
	read("view")

	if t := q.Tracker; t != nil {
		// One read of the tracker: the test's number and openness of the
		// same instant as its places and whether it awaits its request,
		// which a call's learn step holds its later passes to.
		p := t.Placed()
		s.Learn = integrations.LearnRead{Bound: true, Number: p.Test, Open: p.Open, Begun: p.Begun}
		s.Learn.SetAhead = r.learn.routed && p.SetAt != r.stagedSet
		s.Learn.Earlier, s.Learn.Served, s.Learn.Before, s.Learn.Awaiting = p.Earlier, p.Served, p.Before, p.Awaiting
		s.Learn.Set, s.Learn.Order = p.Set, p.Order
		s.Learn.Answered = t.AnsweredMocks()
	}
	if preSend {
		s.Phase, s.Boundary, s.Ended = integrations.RoundBetween, "", ""
	} else {
		s.Phase, s.Boundary, s.Ended = m.phaseLocked(v, s.Learn)
	}
	s.Open = s.Phase == integrations.RoundInTest
	read("learn")

	m.treesMu.RLock()
	filtered, unfiltered, startup := m.filtered, m.unfiltered, m.startup
	m.treesMu.RUnlock()
	// What the view shows of each tier (shownOf): perTest and reusable keep
	// only those, so the snapshot never walks every test's recordings.
	filteredVals, unfilteredVals, startupVals := v.shownOf(filtered, ""), v.shownOf(unfiltered, ""), v.shownOf(startup, "")
	s.PerTest = v.perTest("", filteredVals, m.perTestFromStartup(v, startupVals, s.Fired))
	read("per-test")
	s.Startup = v.reusable("", startupVals, unfilteredVals)
	s.SessionScoped = v.reusable("", unfilteredVals, startupVals)
	s.Session = sessionUnion(v.unanswered(""), s.Startup, s.SessionScoped)
	read("session")

	owners := make(map[string]integrations.RoundOwner, len(v.owned))
	claimants := map[string]string{}
	v.mu.Lock()
	s.Consumed = make([]*models.Mock, 0, len(v.order))
	for _, i := range v.order {
		s.Consumed = append(s.Consumed, v.owned[i])
	}
	v.mu.Unlock()
	epoch := m.stagingEpoch.Load()
	for i, mk := range v.owned {
		switch {
		case v.test == "":
			owners[mk.Name] = integrations.OwnerAhead
		case v.isCand(i):
			if t, ok := v.claims.claimant(epoch, mk.Name); ok && t != v.test {
				owners[mk.Name], claimants[mk.Name] = integrations.OwnerSharedTaken, t
			} else {
				owners[mk.Name] = integrations.OwnerShared
			}
		case v.inFlight[mk.Name]:
			owners[mk.Name] = integrations.OwnerInFlight
		default:
			owners[mk.Name] = integrations.OwnerTest
		}
	}
	read("consumed")

	if q.Kind != "" && v.bg != nil {
		// A call marked from the snapshot is read in v: in a test's
		// window, the set's plain startup: recordings are none of its
		// background (isBackgroundRecordingTo).
		for _, mk := range m.stagedOfKind(q.Kind) {
			if !v.isBackgroundRecordingTo(mk, v.test != "") {
				continue
			}
			if v.spentBackground(mk.Name) {
				s.BackgroundSpent = append(s.BackgroundSpent, mk)
			} else {
				s.BackgroundUnused = append(s.BackgroundUnused, mk)
			}
		}
		byRecorded(s.BackgroundUnused)
		byRecorded(s.BackgroundSpent)
	}
	read("background")

	if q.Pairing && q.Kind != "" {
		s.Candidates, s.OnDisk, s.OnDiskErr = m.pairingCandidatesLocked(q.Kind)
	}
	read("candidates")

	parts := integrations.RoundParts{
		Owners: owners, Claimants: claimants, WorkerHas: v.workerHasFn(), WorkerLen: v.workerCount(), Pool: v.pool,
		Windows: m.testWindows.Load(), PoolNames: m.exact.poolNames.Load(),
		ViewGen: v.round, View: viewCursor{m: m, v: v},
	}
	if b := r.bound; s.Ended != "" && b != nil {
		// A call read here may be the ended test's late one: its
		// recordings are no other test's for it (CallRound).
		parts.EndedOwn = make(map[string]struct{}, len(b.owned))
		for _, mk := range b.owned {
			parts.EndedOwn[mk.Name] = struct{}{}
		}
	}
	if v.bg != nil {
		parts.BackgroundPool, parts.BackgroundWorker = v.bg.pool, v.bg.worker
	}
	m.windowMu.RLock()
	parts.WindowStart, parts.WindowEnd = m.windowStart, m.windowEnd
	m.windowMu.RUnlock()
	return s.WithParts(parts), true
}

// sessionUnion is GetSessionMocks under exact serving, of the reads it
// unites: the view's unanswered own, then the start-up tier, then the
// session tier, each mock once.
func sessionUnion(owned, startup, session []*models.Mock) []*models.Mock {
	if len(owned) > 0 {
		startup = append(append(make([]*models.Mock, 0, len(owned)+len(startup)), owned...), startup...)
	}
	if len(startup) == 0 {
		return session
	}
	out := make([]*models.Mock, 0, len(startup)+len(session))
	seen := make(map[*models.Mock]struct{}, len(startup)+len(session))
	for _, list := range [][]*models.Mock{startup, session} {
		for _, mk := range list {
			if mk == nil {
				continue
			}
			if _, dup := seen[mk]; dup {
				continue
			}
			seen[mk] = struct{}{}
			out = append(out, mk)
		}
	}
	return out
}

// byRecorded sorts ms by recorded request time, stably.
func byRecorded(ms []*models.Mock) {
	sort.SliceStable(ms, func(i, j int) bool {
		return ms[i].Spec.ReqTimestampMock.Before(ms[j].Spec.ReqTimestampMock)
	})
}

// pairingCandidatesLocked is PairingCandidates of kind holding the round
// lock: those the trees hold, in recorded order, and those the agent keeps
// on disk by name, not decoded (integrations.RoundSnapshot.LoadCandidates
// decodes them outside the lock), with what the disk store's read of their
// names returned.
func (m *MockManager) pairingCandidatesLocked(kind models.Kind) ([]*models.Mock, []integrations.DiskCandidate, error) {
	v, epoch := m.pairing()
	if v == nil {
		return nil, nil, nil
	}
	seen := map[string]bool{}
	var mem []*models.Mock
	// What the staging took is no candidate, though the replay's account
	// of it (consumedInSet) is written only after the take.
	for _, mk := range m.stagedOfKind(kind) {
		seen[mk.Name] = true
		if m.pairable(v, epoch, mk) && !m.takenInStagingLocked(mk.Name) {
			mem = append(mem, mk)
		}
	}
	byRecorded(mem)
	m.exact.ofKind.mu.Lock()
	src := m.exact.ofKind.src
	m.exact.ofKind.mu.Unlock()
	var disk []integrations.DiskCandidate
	var err error
	if src != nil {
		err = src(kind, func(name string, load func() (*models.Mock, error)) bool {
			if seen[name] {
				return true
			}
			seen[name] = true
			// A recording only the disk holds is taken in the staging by a
			// claim alone, which pairableName reads.
			if m.pairableName(v, epoch, name) {
				disk = append(disk, integrations.DiskCandidate{Name: name, Load: load})
			}
			return true
		})
	}
	return mem, disk, err
}

// ClaimPairingIn implements integrations.RoundReader.
func (m *MockManager) ClaimPairingIn(mk *models.Mock, at integrations.RoundAt) (claimed, moved bool, why string) {
	g := &roundGuard{at: at}
	claimed, why = m.claimPairingAt(mk, g)
	return claimed, g.moved != "", why
}

// SpendByKindIn implements integrations.RoundReader.
func (m *MockManager) SpendByKindIn(mk *models.Mock, at integrations.RoundAt) (spent, moved bool, why string) {
	g := &roundGuard{at: at}
	spent, why = m.spendByKindAt(mk, g)
	return spent, g.moved != "", why
}

// TakenLog implements integrations.RoundReader: entries [from, to) of
// staging epoch's take log, clipped to it; nil for a staging the store
// left.
func (m *MockManager) TakenLog(epoch uint64, from, to int) []integrations.Take {
	m.exact.round.mu.Lock()
	defer m.exact.round.mu.Unlock()
	l := m.logLocked()
	if l.epoch != epoch {
		return nil
	}
	to = min(to, len(l.takes))
	if from < 0 || from >= to {
		return nil
	}
	return l.takes[from:to:to]
}

// WithinRound implements integrations.RoundReader: the manager, with its
// consume doors settled only while it is at at.
func (m *MockManager) WithinRound(at integrations.RoundAt) integrations.RoundScope {
	return &roundScope{MockManager: m, g: roundGuard{at: at}}
}

// RoundMeta implements integrations.ExactRoundReader: an O(1) read of the
// round's state and view identity under swapMu (read) and the round lock,
// copying no mock or tracker slices. Returns false when exact serving is off
// or when the onRead test seam is installed (so interleaving tests continue to
// drive the full RoundSnapshot path).
func (m *MockManager) RoundMeta(tracker *learn.Tracker) (integrations.RoundMeta, bool) {
	markedAt := time.Now()
	m.swapMu.RLock()
	defer m.swapMu.RUnlock()
	r := &m.exact.round
	r.mu.Lock()
	defer r.mu.Unlock()
	v := m.exact.view.Load()
	preSend := v != nil && v.isBeforeReqSent(markedAt)
	if preSend {
		v = v.preSendPool
	}
	if v == nil || r.onRead != nil {
		return integrations.RoundMeta{}, false
	}
	l := m.logLocked()
	meta := integrations.RoundMeta{
		At:         integrations.RoundAt{Epoch: l.epoch, Gen: r.gen, Bounds: r.bounds, Taken: len(l.takes)},
		Reads:      m.windowReads.Load(),
		Test:       v.test,
		Ahead:      v.test == "" && len(v.owned) > 0,
		Fired:      m.exact.fired.Load(),
		Background: v.bg != nil,
		Staging:    v.staging,
		OwnedGen:   v.gen,
		Owned:      v.owned,
		MarkedAt:   markedAt,
	}
	var learnRead integrations.LearnRead
	if tracker != nil {
		ps := tracker.PlacedState()
		setAhead := r.learn.routed && ps.SetAt != r.stagedSet
		learnRead = integrations.LearnRead{
			Bound:    true,
			Number:   ps.Test,
			Open:     ps.Open,
			Begun:    ps.Begun,
			SetAhead: setAhead,
			Awaiting: ps.Awaiting,
		}
		meta.Learn = learnRead
		meta.LearnHasHTTPPut = ps.HasHTTPPut
	}
	if preSend {
		meta.Phase, meta.Boundary, meta.Ended = integrations.RoundBetween, "", ""
	} else {
		meta.Phase, meta.Boundary, meta.Ended = m.phaseLocked(v, learnRead)
	}
	meta.Open = meta.Phase == integrations.RoundInTest

	// Read HTTP stored/staging generations in O(1).
	m.revMu.RLock()
	storedPtr := m.storedByKind[models.HTTP]
	genPtr := m.stagedByKind[models.HTTP]
	m.revMu.RUnlock()
	var stored uint64
	if storedPtr != nil {
		stored = atomic.LoadUint64(storedPtr)
	}
	if genPtr != nil {
		meta.StagingGen = atomic.LoadUint64(genPtr)
	}
	if v.test != "" {
		meta.HasShared = true
		meta.SharedGen = integrations.SharedGen{View: v.shared, Store: stored}
	}

	parts := integrations.RoundMetaParts{
		ViewGen:    v.round,
		OwnedIndex: v.index,
		Voided:     l.voided,
		InFlight: func(mk *models.Mock) bool {
			if mk == nil || v.test == "" {
				return false
			}
			i, ok := v.index[mk.Name]
			return ok && !v.isCand(i) && v.inFlight[mk.Name]
		},
		Unspent:   v.unspentFrom,
		Spent:     v.spentNow,
		Pool:      v.pool,
		WorkerHas: v.workerHasFn(),
		WorkerLen: v.workerCount(),
		Windows:   m.testWindows.Load(),
		PoolNames: m.exact.poolNames.Load(),
		View:      viewCursor{m: m, v: v},
	}
	if b := r.bound; meta.Ended != "" && b != nil {
		parts.EndedIndex = b.index
	}
	if v.bg != nil {
		parts.BGPool, parts.BGWorker = v.bg.pool, v.bg.worker
	}
	m.windowMu.RLock()
	parts.WindowStart, parts.WindowEnd = m.windowStart, m.windowEnd
	m.windowMu.RUnlock()
	return meta.WithMetaParts(parts), true
}

var (
	_ integrations.RoundReader      = (*MockManager)(nil)
	_ integrations.RoundWaiter      = (*MockManager)(nil)
	_ integrations.ExactRoundReader = (*MockManager)(nil)
)

// roundScope is the manager whose consume doors settle only while it is at
// one snapshot's round (WithinRound); every other method is the manager's.
// One call's: not for sharing between goroutines.
type roundScope struct {
	*MockManager
	g roundGuard
}

var (
	_ integrations.MockReplaySessionReader = (*roundScope)(nil)
	_ integrations.MockReplaySessionReader = (*heldScope)(nil)
)

// Moved implements integrations.RoundScope.
func (s *roundScope) Moved() string { return s.g.moved }

func (s *roundScope) DeleteFilteredMock(mock models.Mock) bool {
	return s.deleteFilteredMock(mock, &s.g)
}

func (s *roundScope) deleteFilteredMockTracked(mock models.Mock, outside, suiteScoped bool, mode unscopedRelaxMode) bool {
	return s.deleteFilteredMockWithTrack(mock, &s.g, outside && s.isOutsideTestUnscoped(suiteScoped), mode)
}

func (s *roundScope) DeleteUnFilteredMock(mock models.Mock) bool {
	return s.deleteUnFilteredMock(mock, &s.g)
}

func (s *roundScope) deleteUnFilteredMockTracked(mock models.Mock, outside, suiteScoped bool, mode unscopedRelaxMode) bool {
	return s.deleteUnFilteredMockWithTrack(mock, &s.g, outside && s.isOutsideTestUnscoped(suiteScoped), mode)
}

func (s *roundScope) DeleteStartupMock(mock models.Mock) bool {
	return s.deleteStartupMock(mock, &s.g, true)
}

func (s *roundScope) deleteStartupMockTracked(mock models.Mock, outside, suiteScoped bool, mode unscopedRelaxMode) bool {
	return s.deleteStartupMockWithTrack(mock, &s.g, true, outside && s.isOutsideTestUnscoped(suiteScoped), mode)
}

func (s *roundScope) UpdateUnFilteredMock(old, new *models.Mock) bool {
	return s.updateUnFilteredMock(old, new, &s.g)
}

func (s *roundScope) updateUnFilteredMockTracked(old, new *models.Mock, outside, suiteScoped bool, mode unscopedRelaxMode) bool {
	return s.updateUnFilteredMockWithTrack(old, new, &s.g, outside && s.isOutsideTestUnscoped(suiteScoped), mode)
}

func (s *roundScope) MarkMockAsUsed(mock models.Mock) bool {
	return s.markMockAsUsed(mock, &s.g)
}

func (s *roundScope) markMockAsUsedTracked(mock models.Mock, outside, suiteScoped bool, mode unscopedRelaxMode) bool {
	return s.markMockAsUsedWithTrack(mock, &s.g, outside && s.isOutsideTestUnscoped(suiteScoped), mode)
}

// RecordUncertainAnswer implements integrations.UncertainAnswerRecorder on
// roundScope, attributing the notice to the test view this round was read in
// before delegating to MockManager.
func (s *roundScope) RecordUncertainAnswer(notice models.UncertainAnswerNotice) {
	s.RecordUncertainAnswerWithRefTimes(notice, nil)
}

// RecordUncertainAnswerWithRefTimes implements
// integrations.UncertainAnswerRecorderWithRefTimes on roundScope.
func (s *roundScope) RecordUncertainAnswerWithRefTimes(notice models.UncertainAnswerNotice, refTimes []time.Time) {
	if notice.TestName == "" && s.g.readIn != nil && s.g.readIn.test != "" {
		notice.TestName = s.g.readIn.test
	}
	s.MockManager.RecordUncertainAnswerWithRefTimes(notice, refTimes)
}

var (
	_ integrations.RoundScope                          = (*roundScope)(nil)
	_ integrations.StartupServeTracker                 = (*roundScope)(nil)
	_ integrations.StartupWireDigestOpt                = (*roundScope)(nil)
	_ integrations.UncertainAnswerRecorder             = (*roundScope)(nil)
	_ integrations.UncertainAnswerRecorderWithRefTimes = (*roundScope)(nil)
)

// ServingFor implements integrations.ServeTeller: the manager, whose consume
// doors tell the served observer that what they serve is served in the
// request f, and check no round.
func (m *MockManager) ServingFor(f *learn.Flight) integrations.MockMemDb {
	return &roundScope{MockManager: m, g: roundGuard{in: f, free: true}}
}

// ServingFor implements integrations.ServeTeller: s, whose consume doors tell
// the served observer that what they serve is served in the request f. s is
// one call's, so it is told in place.
func (s *roundScope) ServingFor(f *learn.Flight) integrations.MockMemDb {
	s.g.in = f
	return s
}

var (
	_ integrations.ServeTeller = (*MockManager)(nil)
	_ integrations.ServeTeller = (*roundScope)(nil)
)

// restagedWhy is what a guard keeps when the staging moved under its take.
const restagedWhy = "the staging moved: the test set was staged again"

// HoldToRound implements integrations.RoundHolder: the manager held to the
// staging call was marked in (heldScope). restaged reports whether a read or
// a consume door of it found the staging moved since.
func (m *MockManager) HoldToRound(call integrations.CallRound) (integrations.MockMemDb, func() bool) {
	callAt := call.At()
	h := &heldScope{
		roundScope: roundScope{
			MockManager: m,
			g: roundGuard{
				at:              integrations.RoundAt{Epoch: call.Epoch()},
				staging:         true,
				callAt:          callAt,
				startKeepSeq:    m.exact.startKeepSeq.Load(),
				hasStartKeepSeq: true,
			},
		},
		heldIn:        m.activeReadView(),
		loginPairsGen: m.loginPairsGen.Load(),
		trackerAhead:  call.TrackerAhead(),
		callAt:        callAt,
	}
	h.read.at, h.read.known = call.Round()
	snapped := false
	if c, mine := call.StoreView().(viewCursor); mine && c.m == m {
		// Marked from a round snapshot (integrations.RoundSnapshot.CallRound:
		// record's full round, its learn step's read), which reads and walks
		// in the view in force: held to the view that snapshot read, so a
		// view installed after it, before this hold or between two holds of
		// the call, is a move to every hold (CallViewMoved), and no verdict
		// joins a read of one view with a read of the next.
		h.heldIn, snapped = c.v, true
	}
	if call.TrackerAhead() {
		// Decided in the test the store opens next: the call reads, walks
		// and spends in the view in force (readView).
		return h, h.restaged
	}
	if seq, ok := call.Sequence(); ok {
		if c, mine := seq.Cursor.(viewCursor); mine && c.m == m {
			// Read in the view its mark kept: held there too, so a read in
			// any other is a move (CallViewMoved), even when a test's begin
			// or end installed the view in force between the mark and here.
			h.seq, h.g.readIn, h.heldIn = seq, c.v, c.v
		}
	}
	h.snapped = snapped
	return h, h.restaged
}

var (
	_ integrations.RoundHolder = (*MockManager)(nil)
	_ integrations.ServeTeller = (*heldScope)(nil)
	// A parser's per-generation index serves only a store that tells whose
	// a recording is (the HTTP strict index).
	_ integrations.TestOwner = (*heldScope)(nil)
	// A call held to its round reads keyed only while the manager's
	// replay declares no sources (the manager's, promoted).
	_ integrations.SourcesDeclarer         = (*heldScope)(nil)
	_ integrations.AbsentPropagatedMatcher = (*heldScope)(nil)
	_ integrations.AbsentVerdictMatcher    = (*heldScope)(nil)
	_ integrations.AbsentNamesMatcher      = (*heldScope)(nil)
)

// heldScope is the manager held to one call's staging (HoldToRound): its
// consume doors (roundScope's, and the background spend and claim) settle
// only while the staging is still the call's, and each read that serves or
// diagnoses a call finds nothing once the staging moved, checked after the
// read is made: a staging moves its epoch before it changes the trees or
// installs a view, so a read the staging is still the call's after was of
// the call's set. A miss of a call marked from a round snapshot finds
// nothing, too, once its view was replaced (viewGone). One call's: not for
// sharing between goroutines.
type heldScope struct {
	roundScope
	// seq is the sequence view of the view the call was read in
	// (integrations.CallRound.Sequence, the view g.readIn), which h walks
	// while it reads there (SequenceView).
	seq integrations.SequenceView
	// owns is the call's decision whether it is one of the open test's own
	// calls (HideBackgroundWhen), until a door or HidesBackground asks it.
	owns func() bool
	// read is the round the call was read in (CallRound.Round), so what it
	// teaches across windows names that window only while the round is
	// still there (learnElsewhereAt).
	read callRead
	// loginPairsGen snapshots MockManager.loginPairsGen when HoldToRound
	// creates h so ResetForReplaySession immediately fences h off from the
	// next session's HeaderPreferencePairs table.
	loginPairsGen uint64
	// trackerAhead records call.TrackerAhead() when HoldToRound creates h so
	// integrations.OutsideTestView(h) returns false even while MockManager's
	// live view has not yet transitioned from the pool view to the opening
	// test (eliminating the TrackerAhead TOCTOU split-brain).
	trackerAhead bool
	// callAt records the call's arrival timestamp from CallRound.At() so
	// calls proven before a test view's request-send cutoff always read its
	// preSendPool rather than the newly opened test's own recordings.
	callAt time.Time
	// hideBg says the call is one of them (HidesBackground): the set's
	// background is in none of h's reads but KindBackground's, and its doors
	// refuse it (hides).
	hideBg bool
	// allowStartupRepeat is set for repeated read calls (HideBackgroundForCall
	// with isWrite == false): an equal start-up pool recording may answer the
	// repeat while worker-scope recordings stay hidden.
	allowStartupRepeat bool
	// ownGen is the generation h reports while it reads elsewhere
	// (elsewhereGen), 0 until then.
	ownGen uint64
	// heldIn is the view h's call was read in: its mark's (readIn) when the
	// mark kept one, the round snapshot's its mark was made from
	// (integrations.CallRound.StoreView), else the view in force as h was
	// held (HoldToRound). A call that reads the view in force (readIn nil:
	// from its hold on, or since a refused consume, settled) is told it
	// moved from it (CallViewMoved). Views are installed new and never
	// again, so one still in force is the one the call was read in.
	heldIn *exactView
	// snapped says h's call was marked from a round snapshot, not one
	// decided in the test the store opens next: it reads, walks and spends
	// in the view in force, its miss diagnosed in the view that snapshot
	// read (DiagnoseInCallView).
	snapped bool
	// diagnosing says h reads for its call's miss only in the view its
	// round snapshot read (DiagnoseInCallView), nothing once a test's begin
	// or end replaced it (viewGone).
	diagnosing bool
}

// DiagnoseInCallView implements integrations.CallViewDiagnoser: h, told in
// place (one call's), reads from now on for its call's miss. A call marked
// from a round snapshot (record's full round's learn step) reads only in
// the view that snapshot read: nothing once a test's begin or end replaced
// it (viewGone), so its miss names no recording of the view in force (the
// next test's, or the pool's) as its closest, nor diffs the call against
// one. The snapshot kept no walk of its view to read that view in. Any
// other call reads as before: its mark's view (readIn), or the view in
// force for one decided in the test the store opens next, where it is
// decided.
func (h *heldScope) DiagnoseInCallView() integrations.MockMemDb {
	h.diagnosing = h.snapped
	return h
}

// CallViewGoneWhy implements integrations.CallViewGoneTeller: once h reads
// nothing for its call's miss because a test's begin or end replaced the
// view its round snapshot read (viewGone), which test the replay ended or
// began, and that the miss therefore names no recording; "" otherwise.
func (h *heldScope) CallViewGoneWhy() string {
	if !h.viewGone() {
		return ""
	}
	// heldIn is a round snapshot's view (diagnosing: snapped), never nil.
	was, now := h.heldIn.test, h.exactView().testName()
	where, what := "between tests", "served another view of its recordings between tests"
	switch {
	case was != "" && now != "":
		where, what = "in "+was, "ended "+was+" and began "+now
	case was != "":
		where, what = "in "+was, "ended "+was
	case now != "":
		what = "began " + now
	}
	return "keploy record's full round decided this request " + where + ", and the replay " + what + " before keploy diagnosed its miss, so no recording is named for it: keploy reads nothing of a view a test's begin or end replaced."
}

// testName is v's open test, "" for none or no v.
func (v *exactView) testName() string {
	if v == nil {
		return ""
	}
	return v.test
}

var (
	_ integrations.CallViewDiagnoser    = (*heldScope)(nil)
	_ integrations.CallViewGoneTeller   = (*heldScope)(nil)
	_ integrations.StartupServeTracker  = (*heldScope)(nil)
	_ integrations.StartupWireDigestOpt = (*heldScope)(nil)
)

// SequenceView implements integrations.SequenceViewer: the sequence view of
// the view h's call was read in, so a call read in one view and walked after
// the next one is installed (a test opening or ending between the read and
// the walk) walks the view it was read in, its cursor and its window, never
// the next view's; while h reads in the view in force (readView), that
// view's.
func (h *heldScope) callAtOrNow() time.Time {
	if !h.callAt.IsZero() {
		return h.callAt
	}
	return time.Now()
}

func (h *heldScope) SequenceView() (integrations.SequenceView, bool) {
	if h.g.readIn != nil {
		return h.seq, true
	}
	if v := h.exactView(); v != nil && v.isBeforeReqSent(h.callAtOrNow()) {
		return h.MockManager.sequenceViewOf(v.preSendPool), true
	}
	return h.MockManager.SequenceView()
}

// readView is the view h's reads of the staged recordings are made in: the
// view the call was read in, as its walk is (SequenceView) and its worker
// scope's spend (roundGuard.windowed), never one a test's begin or end
// installed after the read. So a read that lands late is answered as one
// that landed on time: a call read between tests reads the worker scope in
// gap order and whatever a window spent of it, a test's call what the windows
// left, and neither reads the recordings of a test whose view came or went
// meanwhile. Its consumes settle in the view in force (roundGuard): one the
// view in force refuses is a miss, as a consume that lands after a test's
// begin or end is. A call marked where the learn tracker had begun a test
// the store had not opened is decided in the test the store opens next
// (integrations.CallRound.TrackerAhead): it reads the view in force, and
// walks and spends the worker scope there too, as does a call whose mark
// kept no view, and one whose consume the view in force refused (settled).
// One rule for the three, so one worker recording never answers two calls
// in the windows, wherever a test's begin lands between a call's mark and
// its read.
func (h *heldScope) readView() *exactView {
	if h.g.readIn != nil {
		return h.g.readIn
	}
	v := h.exactView()
	if v != nil && v.isBeforeReqSent(h.callAtOrNow()) {
		return v.preSendPool
	}
	return v
}

// IsTestWindowActive implements integrations.TestWindows' question for h's
// call: whether a test was open in the view its reads are made in
// (readView), which tells a parser that routes by it which tier serves it.
func (h *heldScope) IsTestWindowActive() bool {
	if v := h.readView(); v != nil {
		return v.test != ""
	}
	return h.MockManager.IsTestWindowActive()
}

// ExactMatchingSuppressed always reports false: serving a masked dependency
// answer never disables exact request matching.
func (h *heldScope) ExactMatchingSuppressed() bool {
	return false
}

// ExactMatchingArmed reports whether exact request matching is armed in h's
// held view. Serving a masked dependency answer never disables exact matching.
func (h *heldScope) ExactMatchingArmed() bool {
	return h.readView() != nil || h.exact.matching.Load()
}

// DeliveredPIIMaskedFakes implements integrations.DeliveredFakesReader on
// heldScope, reading the delivered fake values from h's held view and failing
// closed (nil) once the staging has moved.
func (h *heldScope) DeliveredPIIMaskedFakes() *mocknoise.DeliveredFakes {
	if h == nil {
		return nil
	}
	if h.g.at.Epoch != 0 && h.moved() {
		return nil
	}
	if v := h.readView(); v != nil {
		if v.test == "" {
			return nil
		}
		return v.deliveredFakes.Load()
	}
	return h.MockManager.DeliveredPIIMaskedFakes()
}

var _ integrations.DeliveredFakesReader = (*heldScope)(nil)

// MappedToOtherTest implements integrations.MappedOwnerReader on heldScope,
// evaluating mapping-file ownership against the call's held view rather than
// the live view and failing closed (true) once the staging has moved.
func (h *heldScope) MappedToOtherTest(mockName string) bool {
	if h == nil || mockName == "" {
		return false
	}
	if h.g.at.Epoch != 0 && h.moved() {
		return true
	}
	return h.MockManager.mappedToOtherTestInView(h.readView(), mockName)
}

var _ integrations.MappedOwnerReader = (*heldScope)(nil)

// restaged reports whether a read or a consume door of h found the staging
// moved since its call's mark.
func (h *heldScope) restaged() bool { return h.g.restaged }

// moved reports whether the staging moved since h's call's mark, h then
// restaged.
func (h *heldScope) moved() bool {
	if h.stagingEpoch.Load() == h.g.at.Epoch {
		return false
	}
	h.g.restaged = true
	h.g.refuse(restagedWhy)
	return true
}

// StagingGeneration, StagingGenerationByKind, Revision and RevisionByKind are
// the manager's while the staging is still h's call's after they were
// sampled, and integrations.RestagedGeneration once it moved
// (integrations.StagingGenerations): h reads nothing then, so the generation
// it reports must not be the one of the set staged after the call, or a
// parser that keyed what it read on it would keep that nothing for the next
// set and miss each later call of it. Each is sampled before the check, as a
// read is made before held's: a staging moves its epoch before it changes the
// trees or a generation, so a sample the staging is still the call's after
// is of the call's set. While h reads in a view other than the one in force
// (elsewhere) each is h's own (elsewhereGen): h's reads are not the view in
// force's, so a parser must neither answer the call from its index of the
// view in force, nor file what h read under that view's generation for the
// view's own calls to be answered from.
func (h *heldScope) noteStartRead() {
	h.g.startKeepSeq = h.exact.startKeepSeq.Load()
	h.g.hasStartKeepSeq = true
}

func (h *heldScope) StagingGeneration() uint64 {
	return h.generation(h.MockManager.StagingGeneration())
}

func (h *heldScope) StagingGenerationByKind(kind models.Kind) uint64 {
	return h.generation(h.MockManager.StagingGenerationByKind(kind))
}

func (h *heldScope) Revision() uint64 {
	return h.generation(h.MockManager.Revision())
}

// AbsentOK implements integrations.AbsentPropagatedMatcher on heldScope,
// failing closed (returning nil) once the staging has moved.
func (h *heldScope) AbsentOK(mk *models.Mock) func(key, recVal string) bool {
	if h.moved() {
		return nil
	}
	return h.MockManager.AbsentOK(mk)
}

// RecordServedAbsentExcused implements integrations.AbsentPropagatedMatcher on
// heldScope, ignoring calls after the staging has moved.
func (h *heldScope) RecordServedAbsentExcused(mk *models.Mock, keys []string) {
	if h.moved() {
		return
	}
	h.MockManager.RecordServedAbsentExcused(mk, keys)
}

// AbsentVerdict implements integrations.AbsentVerdictMatcher on heldScope,
// failing closed (returning nil) once the staging has moved.
func (h *heldScope) AbsentVerdict(mk *models.Mock) func(key, recVal string) integrations.AbsentHeaderVerdict {
	if h.moved() {
		return nil
	}
	return h.MockManager.AbsentVerdict(mk)
}

// HasAbsentNames implements integrations.AbsentNamesMatcher on heldScope,
// failing closed (returning false) once the staging has moved.
func (h *heldScope) HasAbsentNames() bool {
	if h.moved() {
		return false
	}
	return h.MockManager.HasAbsentNames()
}

// AbsentNameOK implements integrations.AbsentNamesMatcher on heldScope,
// failing closed (returning false) once the staging has moved.
func (h *heldScope) AbsentNameOK(key string) bool {
	if h.moved() {
		return false
	}
	return h.MockManager.AbsentNameOK(key)
}

// RecordExcusedAbsentHeaderNames implements integrations.AbsentNamesMatcher on
// heldScope, ignoring calls after the staging has moved.
func (h *heldScope) RecordExcusedAbsentHeaderNames(mk *models.Mock, excusals []models.ExcusedAbsentHeader) {
	if h.moved() {
		return
	}
	h.MockManager.RecordExcusedAbsentHeaderNames(mk, excusals)
}

// RecordUncertainAnswer implements integrations.UncertainAnswerRecorder on
// heldScope, ignoring calls after the staging has moved and attributing the
// notice to the held call's exact test view (readIn or heldIn) so late or
// transitioning serves never land on the next test or vanish in a gap.
func (h *heldScope) RecordUncertainAnswer(notice models.UncertainAnswerNotice) {
	h.RecordUncertainAnswerWithRefTimes(notice, nil)
}

// RecordUncertainAnswerWithRefTimes implements
// integrations.UncertainAnswerRecorderWithRefTimes on heldScope.
func (h *heldScope) RecordUncertainAnswerWithRefTimes(notice models.UncertainAnswerNotice, refTimes []time.Time) {
	if h.moved() {
		return
	}
	if notice.TestName == "" {
		switch {
		case h.g.readIn != nil && h.g.readIn.test != "":
			notice.TestName = h.g.readIn.test
		case h.heldIn != nil && h.heldIn.test != "":
			notice.TestName = h.heldIn.test
		}
	}
	h.MockManager.RecordUncertainAnswerWithRefTimes(notice, refTimes)
}

var (
	_ integrations.UncertainAnswerRecorder             = (*heldScope)(nil)
	_ integrations.UncertainAnswerRecorderWithRefTimes = (*heldScope)(nil)
)

// TolerateAbsentHeaderKeys implements integrations.Pass1AbsentTolerator on
// heldScope, failing closed (returning false) once the staging has moved.
func (h *heldScope) TolerateAbsentHeaderKeys() bool {
	if h.moved() {
		return false
	}
	return h.MockManager.TolerateAbsentHeaderKeys()
}

// IsExplicitWorkerOrStartup implements integrations.Pass1AbsentTolerator on
// heldScope, failing closed (returning false) once the staging has moved.
func (h *heldScope) IsExplicitWorkerOrStartup(name string) bool {
	if h.moved() {
		return false
	}
	return h.MockManager.IsExplicitWorkerOrStartup(name)
}

var _ integrations.Pass1AbsentTolerator = (*heldScope)(nil)

// HeaderPreferencePairs implements integrations.HeaderPreferencePairStore on
// heldScope, failing closed (returning nil) once either staging has moved or
// ResetForReplaySession has rotated the session's HeaderPreferencePairs table.
func (h *heldScope) HeaderPreferencePairs() *models.HeaderPreferencePairs {
	p := h.MockManager.HeaderPreferencePairs()
	if h.moved() || h.MockManager.loginPairsGen.Load() != h.loginPairsGen {
		return nil
	}
	return p
}

// TrackerAhead implements integrations.TrackerAheadTeller so
// integrations.OutsideTestView returns false for calls marked while the learn
// tracker had already opened the next test ahead of the store's view, unless
// the call's arrival is proven before that test's request-send cutoff.
func (h *heldScope) TrackerAhead() bool {
	if h.g.readIn == nil {
		if v := h.exactView(); v != nil && v.isBeforeReqSent(h.callAtOrNow()) {
			return false
		}
	}
	return h.trackerAhead
}

// OutsideTestView implements integrations.OutsideTestViewer using the
// immutable heldIn view and trackerAhead flag captured once at HoldToRound, so
// a mid-call test open/close (settled(false) clearing h.g.readIn) never flips
// the call's outside-of-test decision. When heldIn is nil (no exact view, e.g.
// keploy mock replay), return (false, false) so OutsideTestView falls through
// to ask OutsideTestPool.
func (h *heldScope) OutsideTestView() (bool, bool) {
	if h.g.readIn == nil {
		if v := h.exactView(); v != nil && v.isBeforeReqSent(h.callAtOrNow()) {
			return true, true
		}
	}
	if h.heldIn == nil {
		return false, false
	}
	return !h.trackerAhead && h.heldIn.test == "", true
}

// OutsideUsedBetween implements integrations.OutsideUsedBetweenReader using
// the held view captured at HoldToRound when present.
func (h *heldScope) OutsideUsedBetween(name string) bool {
	if name == "" {
		return false
	}
	if h.heldIn != nil && h.heldIn.epoch != nil {
		e := h.heldIn.epoch.Load()
		if h.heldIn.outside != nil && h.heldIn.outside.consumedOutsidePool(name, e) {
			return true
		}
		return h.heldIn.claims != nil && h.heldIn.claims.isUndatedClaimed(e, name)
	}
	return h.MockManager.OutsideUsedBetween(name)
}

// PoolOwnedClaimed implements integrations.PoolOwnedClaimedReader using the
// held view captured at HoldToRound when present (or preSendPool for
// pre-request stragglers, matching OutsideTestView and readView).
func (h *heldScope) PoolOwnedClaimed(name string) bool {
	if name == "" {
		return false
	}
	v := h.heldIn
	if h.g.readIn == nil {
		if cur := h.exactView(); cur != nil && cur.isBeforeReqSent(h.callAtOrNow()) {
			v = cur.preSendPool
		}
	}
	if v != nil {
		if len(v.poolOwnedClaimed) == 0 || v.epoch == nil {
			return false
		}
		if v.installed.Epoch != v.epoch.Load() {
			return false
		}
		_, ok := v.poolOwnedClaimed[name]
		return ok
	}
	return h.MockManager.PoolOwnedClaimed(name)
}

var (
	_ integrations.HeaderPreferencePairStore = (*heldScope)(nil)
	_ integrations.TrackerAheadTeller        = (*heldScope)(nil)
	_ integrations.OutsideTestViewer         = (*heldScope)(nil)
	_ integrations.OutsideUsedBetweenReader  = (*heldScope)(nil)
	_ integrations.PoolOwnedClaimedReader    = (*heldScope)(nil)
	_ integrations.ExactMatchingReader       = (*heldScope)(nil)
)

func (h *heldScope) RevisionByKind(kind models.Kind) uint64 {
	return h.generation(h.MockManager.RevisionByKind(kind))
}

// generation is g, sampled before the call, while the staging is still h's
// call's and h reads in the view in force; integrations.RestagedGeneration
// once the staging moved; h's own while it reads in another view.
func (h *heldScope) generation(g uint64) uint64 {
	if h.moved() {
		return integrations.RestagedGeneration
	}
	if h.elsewhere() {
		return h.elsewhereGen()
	}
	return g
}

// elsewhere reports whether h reads in a view other than the one in force:
// the view its call was read in (readIn), or the round snapshot's its call
// was marked from (viewGone), which a test's begin or end has since
// replaced. While the live view is held in pre-send mode (v.preSend is true),
// v.preSendPool IS the active live gap view, so calls reading v.preSendPool
// keep their real OutsidePoolRevision / RevisionByKind instead of falling back
// to ElsewhereGeneration; once ReleaseExactTest clears v.preSend, stragglers
// reading v.preSendPool become elsewhere so they never poison the open test's
// caches.
func (h *heldScope) elsewhere() bool {
	v := h.exactView()
	if h.g.readIn != nil {
		if h.g.readIn == v {
			return h.viewGone()
		}
		if v != nil && v.preSend.Load() && h.g.readIn == v.preSendPool {
			return h.viewGone()
		}
		return true
	}
	if v != nil && v.isBeforeReqSent(h.callAtOrNow()) {
		if v.preSend.Load() {
			return h.viewGone()
		}
		return true
	}
	return h.viewGone()
}

// viewGone reports whether h reads for the miss of a call marked from a
// round snapshot (diagnosing) whose view is no longer in force: a test's
// begin or end installed another since. h reads nothing then, checked after
// each read, as a staging's move is (held), so no text the miss prints (its
// closest recording, its diff) is of another view than the one its learn
// step read. Views are installed new and never again, so one still in force
// after a read was in force for all of it.
func (h *heldScope) viewGone() bool {
	if !h.diagnosing {
		return false
	}
	v := h.exactView()
	if v == h.heldIn {
		return false
	}
	if v != nil && v.preSend.Load() && h.heldIn == v.preSendPool {
		return false
	}
	return true
}

// elsewhereStride parts the generations held stores report while they read
// elsewhere: wider than any version a view over the store adds to them
// (scopedMockDb.viewVersion), so no two stores' meet.
const elsewhereStride = 1 << 20

// elsewhereGens counts the held stores that read elsewhere.
var elsewhereGens atomic.Uint64

// elsewhereGen is h's own generation while it reads elsewhere
// (integrations.ElsewhereGeneration): the same at each sample, and no other
// store's.
func (h *heldScope) elsewhereGen() uint64 {
	if h.ownGen == 0 {
		h.ownGen = integrations.ElsewhereGeneration + elsewhereGens.Add(1)*elsewhereStride
	}
	return h.ownGen
}

var _ integrations.StagingGenerations = (*heldScope)(nil)

// held is mocks when the staging is still h's call's after they were read;
// none once it moved, nor once the view a round snapshot's call is
// diagnosed in was replaced (viewGone).
func (h *heldScope) held(mocks []*models.Mock, err error) ([]*models.Mock, error) {
	if h.moved() || h.viewGone() {
		return nil, nil
	}
	return h.unhidden(mocks), err
}

// heldOf is held for a read that returns no error.
func (h *heldScope) heldOf(mocks []*models.Mock) []*models.Mock {
	out, _ := h.held(mocks, nil)
	return out
}

// ServingFor implements integrations.ServeTeller: h, whose consume doors
// also tell the served observer that what they serve is served in the
// request f. h is one call's, so it is told in place.
func (h *heldScope) ServingFor(f *learn.Flight) integrations.MockMemDb {
	h.g.in = f
	return h
}

func (h *heldScope) GetFilteredMocks() ([]*models.Mock, error) {
	h.noteStartRead()
	return h.held(h.getFilteredMocksIn(h.readView()))
}

func (h *heldScope) GetFilteredMocksInWindow() ([]*models.Mock, error) {
	h.noteStartRead()
	return h.held(h.getFilteredMocksInWindowIn(h.readView()))
}

func (h *heldScope) GetUnFilteredMocks() ([]*models.Mock, error) {
	h.noteStartRead()
	return h.held(h.getUnFilteredMocksIn(h.readView()))
}

func (h *heldScope) GetPerTestMocksInWindow() ([]*models.Mock, error) {
	h.noteStartRead()
	return h.held(h.getPerTestMocksInWindowIn(h.readView()))
}

// RangePerTestMocksInWindow is the manager's per-test walk
// (integrations.PerTestRanger), each mock checked after it is read: the walk
// stops once the staging moved, or the call's view was replaced (viewGone).
func (h *heldScope) RangePerTestMocksInWindow(fn func(*models.Mock) bool) error {
	h.noteStartRead()
	if h.moved() {
		return nil
	}
	return h.rangePerTestMocksInWindowIn(h.readView(), func(mk *models.Mock) bool {
		return !h.moved() && !h.viewGone() && (h.hides(mk) || fn(mk))
	})
}

func (h *heldScope) BaseMockDb() integrations.MockMemDb { return h.MockManager }

// FilterWindowChunk implements integrations.WindowChunkFilter so transient
// giant-cohort chunks streamed off-heap honor h's round-hold, exactView.shows,
// unspent, and learned-state visibility filters identically to GetUnFilteredMocks.
func (h *heldScope) FilterWindowChunk(chunk []*models.Mock) []*models.Mock {
	out, _ := h.held(chunk, nil)
	return h.filterWindowChunkIn(h.readView(), out)
}

// EnsureWindowCohort implements integrations.WindowBackstop against h.readView
// so calls marked in a pause view or pre-send phase admit their outside-pool
// cohort even when an open test's raw view hides pool entries.
func (h *heldScope) EnsureWindowCohort(kind models.Kind, keys ...string) error {
	return h.ensureWindowCohortIn(h.readView(), kind, keys...)
}

// HasDeferredGiantCohort implements integrations.WindowBackstop against
// h.readView so giant-cohort detection matches the view the call reads.
func (h *heldScope) HasDeferredGiantCohort(kind models.Kind, keys ...string) bool {
	return h.hasDeferredGiantCohortIn(h.readView(), kind, keys...)
}

// HasGiantCohort implements integrations.GiantCohortDetector against
// h.readView so giant-cohort detection (deferred or resident large-cohort) matches
// the view the call reads.
func (h *heldScope) HasGiantCohort(kind models.Kind, keys ...string) bool {
	return h.hasGiantCohortIn(h.readView(), kind, keys...)
}

// StreamWindowOffHeapCohort implements integrations.WindowBackstop against
// h.readView so giant-cohort streaming matches the view the call reads.
func (h *heldScope) StreamWindowOffHeapCohort(kind models.Kind, keys []string, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	h.noteStartRead()
	return h.streamWindowOffHeapCohortIn(h.readView(), kind, keys, chunkSize, visit)
}

// NarrowestWindowKey implements integrations.WindowNarrowKeyLookup on
// heldScope, forwarding to the underlying MockManager's active ExactPoolWindow.
func (h *heldScope) NarrowestWindowKey(kind models.Kind, keys []string, maxCount int) (string, int, bool) {
	h.noteStartRead()
	return h.MockManager.NarrowestWindowKey(kind, keys, maxCount)
}

// WindowKeyIndexCount implements integrations.WindowNarrowKeyLookup on
// heldScope, forwarding to the underlying MockManager's active ExactPoolWindow.
func (h *heldScope) WindowKeyIndexCount(kind models.Kind, key string) (int, bool) {
	h.noteStartRead()
	return h.MockManager.WindowKeyIndexCount(kind, key)
}

// StreamWindowOffHeapCohortPartitioned implements
// integrations.WindowOffHeapPartitionedStreamer against h.readView so
// partitioned giant-cohort streaming matches the view the call reads.
func (h *heldScope) StreamWindowOffHeapCohortPartitioned(
	kind models.Kind,
	keys []string,
	chunkSize int,
	deferName func(name string) bool,
	visitPrimary func(chunk []*models.Mock) bool,
	between func() bool,
	visitDeferred func(chunk []*models.Mock) bool,
) error {
	h.noteStartRead()
	return h.streamWindowOffHeapCohortPartitionedIn(h.readView(), kind, keys, chunkSize, deferName, visitPrimary, between, visitDeferred)
}

// BackgroundRecordings filters the current set's background recordings against
// h.readView so app-start filtering stays pinned even if test 1 opens mid-call.
func (h *heldScope) BackgroundRecordings(kind models.Kind) []models.BackgroundRecording {
	h.noteStartRead()
	return h.backgroundRecordingsInView(h.readView(), kind)
}

// BackgroundRecordingsIn pins app-start background filtering to h.readView.
func (h *heldScope) BackgroundRecordingsIn(call integrations.CallRound, kind models.Kind) []models.BackgroundRecording {
	h.noteStartRead()
	return h.backgroundRecordingsIn(h.readView(), call, kind)
}

// StreamBackgroundRecordingsForKeysIn pins app-start keyed background streaming
// to h.readView.
func (h *heldScope) StreamBackgroundRecordingsForKeysIn(ctx context.Context, call integrations.CallRound, kind models.Kind, keys []string, chunkSize int, visit func([]models.BackgroundRecording) bool) {
	h.noteStartRead()
	h.streamBackgroundRecordingsForKeysIn(h.readView(), ctx, call, kind, keys, chunkSize, visit)
}

// InPool evaluates pool membership against h.readView so app-start callers
// (including whole-set fallback checks) never treat later-pause per-test
// recordings as part of the app-start pool.
func (h *heldScope) InPool(mk *models.Mock) (pool, known bool) {
	return h.inPoolIn(h.readView(), mk)
}

// LoadWindowMockByName implements integrations.WindowMockByNameLoader against
// h.readView so O(1) name hydration honors h's round view and OwnRepeat hiding.
func (h *heldScope) LoadWindowMockByName(kind models.Kind, name string) (*models.Mock, error) {
	h.noteStartRead()
	if h.moved() || h.viewGone() {
		return nil, nil
	}
	mk, err := h.loadWindowMockByNameIn(h.readView(), kind, name)
	if err != nil || mk == nil {
		return nil, err
	}
	if h.hides(mk) {
		return nil, nil
	}
	return mk, nil
}

var (
	_ integrations.WindowBackstop                   = (*heldScope)(nil)
	_ integrations.WindowMockByNameLoader           = (*heldScope)(nil)
	_ integrations.WindowOffHeapPartitionedStreamer = (*heldScope)(nil)
	_ integrations.RoundBackgroundReader            = (*heldScope)(nil)
	_ integrations.RoundKeyedBackgroundReader       = (*heldScope)(nil)
	_ integrations.PoolMembership                   = (*heldScope)(nil)
)

func (h *heldScope) GetSessionMocks() ([]*models.Mock, error) {
	h.noteStartRead()
	return h.held(h.getSessionMocksIn(h.readView()))
}

func (h *heldScope) GetSessionMocksInWindow(start, end time.Time) ([]*models.Mock, error) {
	h.noteStartRead()
	return h.held(h.getSessionMocksInWindowIn(h.readView(), start, end))
}

func (h *heldScope) GetSessionScopedMocks() ([]*models.Mock, error) {
	h.noteStartRead()
	return h.held(h.getSessionScopedMocksIn(h.readView()))
}

func (h *heldScope) GetStartupMocks() ([]*models.Mock, error) {
	h.noteStartRead()
	return h.held(h.getStartupMocksIn(h.readView()))
}

func (h *heldScope) GetStartupMocksByKind(kind models.Kind) ([]*models.Mock, error) {
	h.noteStartRead()
	return h.held(h.getStartupMocksByKindIn(h.readView(), kind))
}

func (h *heldScope) GetStagedStartupMocksByKind(kind models.Kind) ([]*models.Mock, error) {
	h.noteStartRead()
	return h.held(h.MockManager.GetStagedStartupMocksByKind(kind))
}

// OutsideTestPool implements integrations.OutsideTestPoolReader on the view
// h's call was read in (readView), preserving one rule for the call's whole
// life even if a test opens mid-call, and delegating armed non-view
// mock-replay stores (v == nil) cleanly.
func (h *heldScope) OutsideTestPool(kind models.Kind) (pool, ahead []*models.Mock, ok bool) {
	h.noteStartRead()
	v := h.readView()
	if v != nil && v.test != "" {
		return nil, nil, false
	}
	if v == nil && h.g.at.Epoch == 0 {
		return h.outsideTestPoolIn(nil, kind)
	}
	if h.moved() || h.viewGone() {
		return nil, nil, v != nil
	}
	pool, ahead, ok = h.outsideTestPoolIn(v, kind)
	if !ok {
		return nil, nil, false
	}
	if h.moved() || h.viewGone() {
		return nil, nil, v != nil
	}
	return h.unhidden(pool), h.unhidden(ahead), true
}

// outsideTestPoolUnscoped implements the unexported unscoped mock-replay
// lookup on heldScope, preserving moved()/viewGone()/unhidden() guards when
// wrapped inside scopedMockDb (e.g. HoldToRound over scopedMockDb).
func (h *heldScope) outsideTestPoolUnscoped(kind models.Kind, suiteScoped bool) ([]*models.Mock, bool) {
	if h.g.at.Epoch != 0 && (h.moved() || h.viewGone()) {
		return nil, false
	}
	raw, ok := h.MockManager.outsideTestPoolUnscoped(kind, suiteScoped)
	if !ok {
		return nil, false
	}
	if h.g.at.Epoch != 0 && (h.moved() || h.viewGone()) {
		return nil, false
	}
	return h.unhidden(raw), true
}

var _ integrations.OutsideTestPoolReader = (*heldScope)(nil)

// RangeResidentOutsideStaged implements integrations.ResidentOutsideStagedRanger
// on the view h's call was read in (readView), honoring h.hides (hidden
// background / othersOwn) and stopping immediately if the round moves or its
// view closes.
func (h *heldScope) RangeResidentOutsideStaged(kind models.Kind, visit func(*models.Mock) bool) {
	if visit == nil {
		return
	}
	v := h.readView()
	if v == nil && h.g.at.Epoch == 0 {
		h.rangeResidentOutsideStagedIn(nil, kind, func(mk *models.Mock) bool {
			if h.hides(mk) {
				return true
			}
			return visit(mk)
		})
		return
	}
	if h.moved() || h.viewGone() {
		return
	}
	h.rangeResidentOutsideStagedIn(v, kind, func(mk *models.Mock) bool {
		if h.moved() || h.viewGone() {
			return false
		}
		if h.hides(mk) {
			return true
		}
		return visit(mk)
	})
}

var _ integrations.ResidentOutsideStagedRanger = (*heldScope)(nil)

// OutsideTrailingPool implements integrations.OutsideTrailingPoolReader on the
// view h's call was read in (readView), keeping ended-test trailing recordings
// strictly separate from OutsideTestPool's pool and ahead slices.
func (h *heldScope) OutsideTrailingPool(kind models.Kind) ([]*models.Mock, bool) {
	v := h.readView()
	if v == nil || v.test != "" {
		return nil, false
	}
	if h.moved() || h.viewGone() {
		return nil, true
	}
	trailing, ok := h.outsideTrailingPoolIn(v, kind)
	if !ok {
		return nil, false
	}
	if h.moved() || h.viewGone() {
		return nil, true
	}
	return h.unhidden(trailing), true
}

var _ integrations.OutsideTrailingPoolReader = (*heldScope)(nil)

// IsOutsideTest implements integrations.IsOutsideTestReader on the view h's
// call was read in (readView), matching heldScope.OutsideTestPool's ok result
// with zero allocations. For v != nil with v.test == "", OutsideTestPool
// returns ok=true whether or not the staging moved, so IsOutsideTest returns
// true directly without mutating h.g.restaged.
func (h *heldScope) IsOutsideTest() bool {
	v := h.readView()
	if v != nil {
		return v.test == ""
	}
	if h.g.at.Epoch == 0 {
		return h.isOutsideTestIn(nil)
	}
	if h.moved() || h.viewGone() {
		return false
	}
	if !h.isOutsideTestIn(nil) {
		return false
	}
	return !h.moved() && !h.viewGone()
}

// isOutsideTestUnscoped implements the unexported zero-allocation unscoped
// mock-replay check on heldScope, matching outsideTestPoolUnscoped's ok result.
func (h *heldScope) isOutsideTestUnscoped(suiteScoped bool) bool {
	if h.g.at.Epoch != 0 && (h.moved() || h.viewGone()) {
		return false
	}
	if !h.MockManager.isOutsideTestUnscoped(suiteScoped) {
		return false
	}
	if h.g.at.Epoch != 0 && (h.moved() || h.viewGone()) {
		return false
	}
	return true
}

var _ integrations.IsOutsideTestReader = (*heldScope)(nil)

// OutsidePoolRevision implements integrations.OutsidePoolRevisionReader on
// the held scope: returns integrations.RestagedGeneration once the held
// staging has moved, and an integrations.ElsewhereGeneration-range value once
// the held view has been replaced (via h.generation).
func (h *heldScope) OutsidePoolRevision(kind models.Kind) uint64 {
	if h.g.at.Epoch == 0 {
		return h.MockManager.OutsidePoolRevision(kind)
	}
	return h.generation(h.MockManager.OutsidePoolRevision(kind))
}

var _ integrations.OutsidePoolRevisionReader = (*heldScope)(nil)

func (h *heldScope) OutsidePoolStructuralRevision(kind models.Kind) uint64 {
	if h.g.at.Epoch == 0 {
		return h.MockManager.OutsidePoolStructuralRevision(kind)
	}
	return h.generation(h.MockManager.OutsidePoolStructuralRevision(kind))
}

var _ integrations.OutsidePoolStructuralRevisionReader = (*heldScope)(nil)

func (h *heldScope) StructuralStagingGeneration() uint64 {
	if h.g.at.Epoch == 0 {
		return h.MockManager.StructuralStagingGeneration()
	}
	return h.generation(h.MockManager.StructuralStagingGeneration())
}

func (h *heldScope) StagedStartupGeneration() uint64 {
	return h.generation(h.MockManager.StagedStartupGeneration())
}

var _ integrations.StagedStartupReader = (*heldScope)(nil)

// RangeSessionMocksWithKey is the manager's keyed walk of the session tier
// (integrations.SessionKeyReader), each mock checked after it is read: the
// walk stops once the staging moved, or the call's view was replaced
// (viewGone).
func (h *heldScope) RangeSessionMocksWithKey(ix *integrations.MockIndex, key string, fn func(*models.Mock) bool) error {
	h.noteStartRead()
	if h.moved() {
		return nil
	}
	return h.rangeSessionMocksWithKeyIn(h.readView(), ix, key, func(mk *models.Mock) bool {
		return !h.moved() && !h.viewGone() && (h.hides(mk) || fn(mk))
	})
}

func (h *heldScope) GetConnectionMocks(connID string) ([]*models.Mock, error) {
	return h.held(h.getConnectionMocksIn(h.readView(), connID))
}

func (h *heldScope) GetFilteredMocksByKind(kind models.Kind) ([]*models.Mock, error) {
	h.noteStartRead()
	return h.held(h.getFilteredMocksByKindIn(h.readView(), kind))
}

func (h *heldScope) GetUnFilteredMocksByKind(kind models.Kind) ([]*models.Mock, error) {
	h.noteStartRead()
	return h.held(h.getUnFilteredMocksByKindIn(h.readView(), kind))
}

func (h *heldScope) GetCarryOverMocks() ([]*models.Mock, error) {
	return h.held(h.getCarryOverMocksIn(h.readView()))
}

func (h *heldScope) GetCarryOverMocksByKind(kind models.Kind) ([]*models.Mock, error) {
	return h.held(h.getCarryOverMocksByKindIn(h.readView(), kind))
}

// Background is the manager's to h's call, read in a test's window or
// between tests (roundGuard.windowed): to one read between tests the set's
// plain startup: recordings are the pool's though the next test opened
// before it read them, and to one read in a test's window they are none
// (backgroundTo).
func (h *heldScope) Background(kind models.Kind) []*models.Mock {
	if v := h.exactView(); v != nil {
		return h.heldOf(h.backgroundTo(v, h.g.windowed(v), kind))
	}
	return h.heldOf(h.MockManager.Background(kind))
}

// SpentBackground is the manager's to h's call, read in a test's window or
// between tests (roundGuard.windowed): to one read in a test's window, none
// of the set's plain startup: recordings (isBackgroundRecordingTo).
func (h *heldScope) SpentBackground(kind models.Kind) []*models.Mock {
	if v := h.exactView(); v != nil {
		return h.heldOf(h.spentBackgroundTo(v, h.g.windowed(v), kind))
	}
	return h.heldOf(h.MockManager.SpentBackground(kind))
}

// KindBackground is the manager's to h's call, read in a test's window or
// between tests (roundGuard.windowed), what h hides kept: no parser reads it
// from a call's held store (answering by kind reads the round,
// integrations.SnapshotRound), and SpendByKind's door refuses a recording h
// hides all the same.
func (h *heldScope) KindBackground(kind models.Kind) (unused, spent []*models.Mock) {
	if v := h.exactView(); v != nil {
		unused, spent = h.kindBackgroundTo(v, h.g.windowed(v), kind)
	}
	if h.moved() || h.viewGone() {
		return nil, nil
	}
	return unused, spent
}

func (h *heldScope) PairingCandidates(kind models.Kind) []*models.Mock {
	return h.heldOf(h.MockManager.PairingCandidates(kind))
}

// ConsumedTestMocks implements integrations.ExactConsumedReader for h's
// call: the test mocks that have answered in the view h's reads are made in
// (readView), in the order they did, as its other reads are. So a call read
// in a test's view is told that test's answered recordings, which none of
// its reads shows any more, even once the test ended before it asks; never
// those of the view in force since. None once the staging moved.
func (h *heldScope) ConsumedTestMocks() []*models.Mock {
	return h.heldOf(consumedTestMocksIn(h.readView()))
}

// ConsumedTestMocksSince implements integrations.ExactConsumedSinceReader for
// h's call when no movedTo per-call hiding filter applies. hideBg only hides
// background recordings and never hides an own recording, so incremental reads
// remain exact under hideBg; when movedTo filtering is active it reports
// ok=false so callers use ConsumedTestMocks without sharing state.
func (h *heldScope) ConsumedTestMocksSince(from int) (uint64, int, []*models.Mock, bool) {
	if h.movedTo() != nil {
		return 0, 0, nil, false
	}
	gen, total, delta, ok := consumedTestMocksSinceIn(h.readView(), from)
	if h.moved() || h.viewGone() {
		return 0, 0, nil, true
	}
	return gen, total, delta, ok
}

// AnswerRepeatRead is the manager's (integrations.RepeatReadAnswerer) while
// the staging is still h's call's: a call of a set the replay staged another
// under is answered by no recording of it. The check and the answer are one
// step under the round lock, which a staging holds as it moves its epoch
// (bumpStagingEpoch), as a by-kind spend's are (spendByKindAt): a staging
// lands before the check, and the call is refused, or after the answer.
func (h *heldScope) AnswerRepeatRead(matched []*models.Mock) (integrations.RepeatReadAnswer, bool) {
	m := h.MockManager
	m.lockRound()
	if ok, _ := m.guardLocked(&h.g, nil); !ok {
		return integrations.RepeatReadAnswer{}, false
	}
	defer m.exact.round.mu.Unlock()
	if f := m.exact.round.onAnswerAgain; f != nil {
		f()
	}
	return m.AnswerRepeatRead(matched)
}

// CallViewMoved implements integrations.CallViewTeller: whether h's call
// reads the view in force (readView: one marked from a round snapshot, one
// decided in the test the store opens next,
// integrations.CallRound.TrackerAhead, or one whose consume the view in force
// refused, settled) and that view is not the one the call was read in
// (heldIn: its mark's, its round snapshot's, or the one in force as it was
// held), so two of its reads may have been made in two views. A call that
// still reads the view it was read in (readIn) makes every read there: false.
func (h *heldScope) CallViewMoved() bool {
	if h.g.readIn != nil {
		return false
	}
	v := h.exactView()
	if v == h.heldIn {
		return false
	}
	if v != nil && v.preSend.Load() && h.heldIn == v.preSendPool {
		return false
	}
	return true
}

var _ integrations.CallViewTeller = (*heldScope)(nil)

func (h *heldScope) SkippedReadsAnswered() []*models.Mock {
	return h.heldOf(h.MockManager.SkippedReadsAnswered())
}

// FindAnsweredEarlier is the manager's (integrations.AnsweredFinder) for h's
// call, read in the view its reads are (readView), while the staging is
// still h's call's after the lookup: the answered log is the staged set's,
// and recordings' names restart in each set, so a call of one set is never
// named a repeat of a recording another set staged under it answered.
func (h *heldScope) FindAnsweredEarlier(kind models.Kind, keys []string, match func(*models.Mock) bool) (integrations.AnsweredCall, bool) {
	a, ok := h.findAnsweredEarlierIn(h.readView(), kind, keys, match)
	if h.moved() {
		return integrations.AnsweredCall{}, false
	}
	return a, ok
}

// AnsweredRedacting is the manager's (integrations.AnsweredRedactingReader)
// while the staging is still h's call's after the read; once another set was
// staged under the call, the log is that set's, and the call's recordings are
// not known: none, and not complete, so the miss is redacted by every place.
// So too for the miss of a call marked from a round snapshot once its view
// was replaced (viewGone): h then reads none of the pool its places are
// summed from.
func (h *heldScope) AnsweredRedacting(kind models.Kind) ([]*models.Mock, bool) {
	mocks, complete := h.MockManager.AnsweredRedacting(kind)
	if h.moved() || h.viewGone() {
		return nil, false
	}
	return mocks, complete
}

func (h *heldScope) ExactTakenCandidates(kind models.Kind) []*models.Mock {
	return h.heldOf(h.MockManager.ExactTakenCandidates(kind))
}

func (h *heldScope) SpendByKind(mk *models.Mock) bool {
	if h.refuses(mk) {
		return false
	}
	ok, _ := h.spendByKindAt(mk, &h.g)
	return ok
}

func (h *heldScope) ClaimPairing(mk *models.Mock) bool {
	ok, _ := h.claimPairingAt(mk, &h.g)
	return ok
}

// LearnElsewhereCandidates is the manager's while the store is still at h's
// round; LearnElsewhere keeps what a call taught only while it is
// (learnElsewhereAt): a recording of a later staging that shares a name is
// taught nothing by a call of h's.
func (h *heldScope) LearnElsewhereCandidates(kind models.Kind, keys []string) []*models.Mock {
	return h.heldOf(h.MockManager.LearnElsewhereCandidates(kind, keys))
}

func (h *heldScope) LearnElsewhere(mk *models.Mock, clocks map[string]models.ClockOffset) bool {
	return h.learnElsewhereAt(mk, clocks, &h.g, &h.read)
}
