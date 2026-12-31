package proxy

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// Exact serving: what a parser may answer a request with, under the proven
// switch (design v14 §5.2). It is the one path that decides what a
// parser sees there, whatever tier a mock was staged in and whatever lifetime
// its kind derives; the agent turns it on for a replay and moves it at every
// begin and end of a test.
//
//   - While a test is open, the test's own mocks (the data-plane mocks of its
//     mapping) answer, each at most one request, in recorded order, and the
//     pool answers only protocol-phase requests (handshakes, session
//     settings, DNS). One more request identical to one a test mock already
//     answered finds no test mock: a miss (models.MissExtraCall). Under the
//     proven switch no worker-scope mock (below) answers it either
//     (integrations.OwnRepeatRead), but a skipped test's read keploy mock
//     replay moved there (ServeExactWorkerSkipped), once; with the switch
//     off, one the run has reached that is that request does.
//   - While no test is open, the current key's pool slice answers, with
//     reuse or cursor-saturate as its mocks were recorded, beside the
//     protocol-phase mocks. Its stateful cursors are the key's own.
//   - Whether a test is open or not, the set's worker-scope mocks its run
//     has reached the place of answer (ServeExactWorker,
//     models.Mapping.Worker): no test owns them. The test windows and the
//     calls between tests read them apart, each on its own spends and its
//     own stateful cursor, so neither's count moves what the other is
//     answered. In a test they come after the test's own, and each answers
//     at most one request in the windows of the staging, through whichever
//     door a parser consumes it, walked by placement on the windows' cursor
//     (windowsCursor) whatever the calls between tests spent or walked.
//     Outside every test each answers again, of any lifetime, through any
//     door, whatever a test's window spent: a call between tests spends
//     none, and orders the next ones' reads alone (gapOrder), so a parser
//     that takes the first recording it reads walks a request's recordings
//     by placement and stays on its last, as HTTP's cursor saturates. A
//     call the app makes more often between tests when replay is slower (a
//     poller, a retry, a heartbeat) is then answered every time, and no
//     test window's answers depend on how many such calls came before it.
//     One rule for every lifetime and protocol: a
//     worker: recording answers at most once inside the test windows, and
//     again outside every window. Under the background rules
//     (exact_background.go) one of the pool's is spent through a door that
//     keeps it too, and the worker scope, staged apart from the pool, is
//     not.
//   - A series of the worker scope (SetPoolSeries: recordings a rule the
//     user declared in keploy.yml placed, every one answering one request
//     with one answer) keeps that rule, with one change inside the windows:
//     once every recording of the series has answered there, its
//     last-placed recording answers each repeat of the request. A clean-up
//     the application repeats on a timer then never misses when the replay
//     is slower than the record, and the count of repeats moves nothing.
//     Each repeat must still be the request itself: the parser matches it
//     as any other. A trail move's answer-once rule does not hold a series,
//     but for a once series (SetPoolOnce: a call the application makes once
//     per process, for whichever test needs it first): each of its
//     recordings answers one call in the staging, in a window or between
//     tests, and its last-placed recording answers no repeat, so a second
//     call of the request misses.
//
// A data-plane recording a parser consumes through a delete door while no
// test is open (a call before the first test or between tests) is consumed
// for the staging, not for the view (founder decision 31): no begin or end
// brings it back, and the next staging (stagingEpoch) does. The worker
// scope's alone answers again, above. The manager gives a pool recording no
// last answer to repeat: which recordings are one call's sequence
// is the parser's to know (its matching), so a parser that has one
// saturates itself (HTTP's stateful cursor; SQS answers a drained
// ReceiveMessage with its empty answer), and an exhausted call of any other
// misses. A protocol-phase recording (a handshake, ZooKeeper's connect, an
// SQS config call) stays reusable as before: one consumed through a delete
// door is gone until the view changes. In a test, a consume through a
// delete door is gone for the rest of the test, as before.
//
// The staged trees keep every mock of the set. Each read a parser makes is
// narrowed to what the view shows, and the open test's mocks are read from
// the view itself, as per-test mocks (the manager's copies, consumed through
// whichever door a parser uses: DeleteFilteredMock, DeleteUnFilteredMock,
// DeleteStartupMock, UpdateUnFilteredMock or MarkMockAsUsed). A consume of a
// test mock that already answered, or of a mock the view does not show,
// fails, so two requests that read the same snapshot cannot both be answered
// by one test mock. Each change of what the view shows (a begin, an end, a
// test mock answering) bumps the revisions, so a parser that keeps an index
// of what it read reads again.

// poolSlice is the names of a pool view's pool slice, as a test's view that
// shows its declared session calls reads them (exactView.declared). A pool
// view that serves the names the last one served keeps its poolSlice
// (installExactWith), so two test views with such a pool view between them
// share one, and with it their shared part (sharedIdent): what a test view
// shows of it is read by name alone (declaredInPool).
type poolSlice struct {
	names map[string]struct{}
	raw   []string
}

// has reports whether name is one of the slice's.
func (p *poolSlice) has(name string) bool {
	if p == nil {
		return false
	}
	_, ok := p.names[name]
	return ok
}

// exactView is what exact serving shows. It is replaced, never changed,
// except for which of its test mocks have answered and what its open test
// was served (mu).
type exactView struct {
	// viewID uniquely identifies this view across the process without
	// requiring callers to retain a strong *exactView pointer as a cache key.
	viewID uint64
	// test is the open test's ID; "" while no test is open.
	test string
	// atAppStart is stamped once when the view is installed: true only for a
	// pool view (test == "") installed before the first test has fired,
	// so a heldScope holding this view keeps one rule even if test-1 opens mid-call.
	atAppStart bool
	// startSchedule is stamped once alongside atAppStart with the manager's
	// recorded test window schedule (nil when atAppStart is false or no
	// windows were seeded): immutable for the life of the view so app-start
	// reads never offer later-pause or test-window data recordings.
	startSchedule *models.WindowSchedule
	// scope is the number of the variable scope in force while the view
	// serves (variables.Table.InScope), scoped whether it was stamped (a
	// view installed by serveExactTest or ServeExactPool): a test's view,
	// its test's scope; a pool view after a test, that test's, which runs
	// until the next test's begins. A call marked in the view reads that
	// scope's bindings as its own test's however late keploy decides it
	// (integrations.CallRound.VariableScope).
	scope  uint64
	scoped bool
	// gen is the test view's own number: each copy it serves carries it
	// (TestModeInfo.ServedIn), so a copy read in an earlier view, a previous
	// attempt of the same test, cannot answer for this one.
	gen uint64
	// pass is the round pass counter (roundState.pass) when the view was
	// installed; a closing view from an earlier pass does not file mocks into
	// m.carry after startPassLocked reset it.
	pass uint64
	// owned are the open test's test mocks, the manager's own copies, in
	// recorded order; index is each one's position, by name. session marks
	// those staged in the session tier (their kind derives a reusable
	// lifetime): a parser that reads only that tier finds them there too.
	owned   []*models.Mock
	index   map[string]int
	session []bool
	// ownedKeyOnce lazily builds ownedKeyByKind at most once per exactView
	// when RangeRecordedSetByKeys runs with !allOnDisk (for recordings present
	// only in v.owned and neither on disk nor in agent memory).
	ownedKeyOnce   sync.Once
	ownedKeyByKind map[models.Kind]*appStartResidentKindIndex
	// trailing are, on a pool view (or preSendPool), the ended test's unused
	// eligible recordings, kept strictly separate from owned (ahead) so
	// OutsideTestPool's ahead and GetFilteredMocks never expose them to
	// mark-based or single-slot fallback. Each answers at most once in the
	// staging via exactClaims and is never carried into the next test.
	trailing         []*models.Mock
	trailingIndex    map[string]int
	trailingConsumed []bool
	// served is, on a pool view (no test open), the copy each owned mock
	// answered with, by position: what its consume says (noise, variables)
	// when it is flagged consumed, as the next test opens (ServeExactTest),
	// not when it answered, so the ended test's drain never reads it.
	served []*models.Mock
	// carried names, on a test view, its mocks the pool view before it
	// answered (ServeExactPool's ahead): the variables their answers bound
	// are this test's (MockManager.StartVariables).
	carried map[string]bool
	// inFlight names, on a test view, its mocks the pool view before it
	// served as its calls in flight when it began, answered or not: recorded
	// in the gap before its window, and its own (InFlightIntoOpenTest).
	inFlight map[string]bool
	// pool is, while no test is open, the names of the pool slice served.
	// poolShared, when non-nil, is the exact *poolSlice whose names map pool
	// aliases (avoiding repeated O(N) maps.Equal scans across test gaps).
	// poolRaw keeps the cloned input slice so installExactWith can store it on
	// lastPool for duplicate-safe O(N) slice reuse.
	pool       map[string]struct{}
	poolShared *poolSlice
	poolRaw    []string
	// declared is, on a view installed while keploy.yaml declares session
	// calls (models.SessionCallsDeclared), the pool slice of the pool view
	// installed last (a pool view's own): in a test, its recordings a
	// declared session call names (models.Mock.DeclaredSessionCall),
	// recorded outside every test, are shown too (sharesRest). A pool view
	// shows none of them so, and carries it for its ident (sharedIdent).
	// Either view tells the declared ones to a stateful walk
	// (sequenceViewOf: integrations.SequenceView.Declared). nil otherwise.
	declared *poolSlice
	// sourcesReplaced names, on a test view, the recordings the open test's
	// derived mocks replace in it (models.ReplacedBy): the view never shows
	// them, wherever they are staged, and every other view does.
	sourcesReplaced map[string]struct{}
	// workerSrc is the set's worker-scope mocks the run has reached the place
	// of, as ServeExactWorker / AddExactWorker last said when the view was
	// installed: shown whether a test is open or not.
	workerSrc *reachedWorker
	poolSrc   *poolSlice
	bgPtr     *atomic.Pointer[backgroundInstall]
	// skippedReads is, of worker, the reads keploy mock replay moved there
	// from a test its gate skips (ServeExactWorkerSkipped): each also
	// answers a call one more than the open test's own recordings of it.
	skippedReads map[string]struct{}
	// reusableWorker is, of worker, the read-only two-pass curated background
	// mocks (ServeExactWorkerReusable): each may answer any number of test
	// windows in the staging without being spent on the first window's consume.
	reusableWorker map[string]struct{}
	// reusableWorkerRules is, of worker, the user record.workerMocks rule
	// entries (ServeExactWorkerReusableRules): each non-delivery mock may
	// answer any number of test windows in the staging on exact match only.
	reusableWorkerRules map[string]struct{}
	// poolKey is the key of that slice: its stateful cursors are its own.
	// winStart and winEnd are, on a test view, the test's recorded window
	// (the staging's recorded windows, by its name), where its sequences
	// start (SequenceView); zero for a test the replay sent none of.
	poolKey          string
	winStart, winEnd time.Time
	// cand marks, by position in owned, the recordings the open test shares
	// with the tests whose requests were open beside its own at record time
	// (ServeExactTestConcurrent): filed after every one of its own, each
	// answers at most once in the staging, for whichever of those tests
	// makes its call first (claims), and none is required of the test. nil
	// for a view with none.
	cand []bool
	// taken snapshots the positions of owned already claimed by another test
	// when this view was installed (valid while v.epoch matches
	// v.installed.Epoch; nil when none). Allows liveList.firstLive to skip
	// already-claimed entries in O(1) amortized without acquiring claims.mu on
	// every read.
	taken []bool
	// undatedClaimed snapshots undated recordings (ReqTimestampMock.IsZero())
	// already claimed by a test when a pool view was installed (nil with zero
	// allocations on all dated sets). Used by orderUsedLastWithCursorHint so
	// gap-pool ordering never copies claims per call and never alters dated
	// recordings.
	undatedClaimed map[string]struct{}
	// poolOwnedClaimed snapshots recordings present in v.pool that were
	// already claimed by a test when this pool view was installed (nil with
	// zero allocations on sets whose pool and test-owned recordings are
	// disjoint). Used by orderUsedLastWithCursorHint so a test-claimed pool
	// recording is ordered last between tests instead of hidden.
	poolOwnedClaimed map[string]struct{}
	// claims is the manager's claims on the shared recordings.
	claims *exactClaims
	// follow says which of the view's recordings a parser answered for
	// elsewhere (integrations.SetFollower); nil on a view no test serves.
	follow *setFollow
	// bg is the set's background under the background rules (ServeExactBackground)
	// when the view was installed; nil for today's rules.
	bg *backgroundState
	// staging is whether the view was installed while a set's mocks were
	// being staged (StageExactBackground until ServeExactBackground): a miss
	// it refuses says so (stagingMissNote).
	staging bool
	// piiMaskedServed records whether this test's view has served an answer
	// carrying masked personal-data values (for replay report attribution).
	// It never disables exact matching.
	piiMaskedServed atomic.Bool
	// deliveredFakes holds fake personal-data values delivered to this test's
	// view by masked answers (lazily allocated only when a masked answer is
	// served inside an open test).
	deliveredFakes atomic.Pointer[mocknoise.DeliveredFakes]
	// startupCutoffFn is MockManager.StartupCutoff (lock-free), guarding
	// boot-epoch ranking in backgroundOrder so only pre-first-test startup
	// mocks rank by descending boot epoch while post-cutoff session mocks
	// remain in chronological order behind them.
	startupCutoffFn func() time.Time

	mu sync.Mutex
	// closed: another view replaces this one; nothing consumes in it after
	// (closeAhead, installExact), so what it says it consumed is final.
	closed bool
	// replaced: the view that replaces this one is installed and the
	// revisions moved (installExact). A consume or a spend that finds this
	// view closed waits for it (closedWait), then settles against the view
	// in force: a view's close is never what refuses a call (settleExact).
	// replacedCh is closed once replaced is set; made by the first reader
	// that waits.
	replaced   bool
	replacedCh chan struct{}
	// consumed says which owned mock has answered; order lists their
	// positions in the order they did.
	consumed []bool
	order    []int
	// repeats are the test's repeated reads the replay names
	// (models.TestModeInfo.RepeatRead) that exact serving honours, by mark:
	// the positions of their recordings, in recorded order
	// (exactView.repeatReads). Set at install, never changed. answeredAgain
	// holds those a call one more than recorded was answered again, under
	// mu (MockManager.AnswerRepeatRead).
	repeats       map[models.RepeatReadMark][]int
	answeredAgain map[models.RepeatReadMark]bool
	// skippedSpent are, on a test view, the skipped tests' reads
	// (skippedReads) that answered a call in its window, in the order they
	// did (SkippedReadsAnswered). Written under mu.
	skippedSpent []*models.Mock
	// partialGiantMu guards partialGiantWin / partialGiantGen / partialGiantKeys
	// as a strict leaf lock (no other lock is ever acquired while held). These
	// hold ExactPoolWindow's open-test third-state marks ("on disk, ask by stream")
	// for keys with >4,096 outside recordings partly hidden by this open test
	// view v, tagged with partialGiantWin's publishGen so ResetAdmitted
	// invalidates stale marks in O(1) without ExactPoolWindow retaining *exactView
	// or overwriting another concurrent view.
	partialGiantMu   sync.Mutex
	partialGiantWin  *ExactPoolWindow
	partialGiantGen  uint64
	partialGiantKeys map[string]struct{}
	// stood marks, by position in owned, the open test's own recordings a
	// read answered from before a write the replay had not made stood in
	// for (StandIn): each still answers a call made later, once; one none
	// took counts as answered as the view closes (standInsLocked). nil for
	// a view with none.
	stood []bool
	// atEnd are what parsers kept for this view alone, to forget when it
	// ends (AtViewEnd); ended says the view has ended (endLocked): they
	// ran, and nothing more is filed.
	atEnd []func()
	ended bool
	// spent are the staged mocks this view shows that a parser consumed
	// through a delete door in its test, or a protocol-phase mock one
	// evicted outside every test: gone until the view changes. The staged
	// trees keep them. A data-plane recording consumed outside every test is
	// the staging's (outside), not the view's. Keyed by name; written under mu
	// (exactConsumeIn), read without it, so a read of a tier takes no lock
	// per mock (unspentNow).
	spent sync.Map
	// unknownSeen tracks unknown-class start-up/worker recordings already
	// served once in this test view so the repeat-without-refusal notice is
	// logged only when a recording actually repeats inside the test.
	unknownSeen sync.Map
	// cursorUsed maps cursor-continuation recording names (OutsideCallCursor)
	// consumed in THIS test view to their last windowUseSeq, so a new test
	// always starts from pages unused in that test (in recorded order) even if
	// an earlier test stopped mid-chain.
	cursorUsed sync.Map
	// bootOfferedKinds marks which models.Kind values OutsideTestPool offered
	// at app start (before the first test fired) on THIS view, so
	// exactConsumeIn accepts their consume only on this view without allocating
	// a 100k-entry map. bootHeld records the small set of startup mocks that
	// stTree.serves(mk) excluded during that offer.
	bootOfferedMu    sync.RWMutex
	bootOfferedKinds map[models.Kind]bool
	bootHeld         map[string]struct{}
	// outside is the manager's outsideAnswers, and epoch its stagingEpoch.
	outside *outsideAnswers
	epoch   *atomic.Uint64
	// trails is the manager's poolTrails: the worker scope's recordings a
	// trail move put there, each answering at most once in the staging
	// (outsideState.trailUsed). nil on a view no manager installed.
	trails *atomic.Pointer[map[string]string]
	// series is the manager's poolSeries: a series' last-placed recording
	// shows again in the windows once every recording of its series
	// answered there (seriesIndex.againIn). nil on a view no manager
	// installed.
	series *atomic.Pointer[seriesIndex]
	// kept is the manager's kept learning (SetKeptLearning): each staged
	// recording the view hands out carries it (learned). nil on a view no
	// manager installed.
	kept *keptOverlay

	// round is the round's generation this view was installed at
	// (roundState.gen), set holding the round lock before the view is
	// visible. learnNumber is, on a test's view, the learn tracker's test
	// it is bound to (learnBound: the tracker's boundaries reach this
	// manager, LearnBoundary): a tracker whose open test is another is at a
	// boundary (integrations.RoundBoundary). Set once, holding the round
	// lock: at the install (roundState.bindLocked), or at the tracker's
	// begin after it.
	round       uint64
	learnNumber uint64
	learnBound  bool
	// installed is the staging and the round's boundary count this view was
	// installed at (ExactTestInstalled), set with round: a call marked in a
	// view before this one carries a lower one (integrations.CallRound.Round).
	installed integrations.RoundAt
	// shared is the view's SharedGen's View, which a test's view reports:
	// what it shows of the trees beyond the protocol-phase recordings, the
	// last view's number when that view's was the same (sharedViews.of).
	// Set holding the round lock before the view is visible.
	shared uint64

	// heard is every mock a parser was served while the view was installed,
	// as the served observer was told of it (observeServed): of any lifetime
	// (the test's own, a protocol-phase or reusable one, one spent through a
	// delete door, a worker-scope one), through any door, once each by
	// identity (learn.MockID, heardIDs), in the order they came. A consume
	// the view or the tier refused is not one (exactConsumeAt): nothing
	// served it. Kept only while there is an
	// observer (the proven switch), and read only of a test view
	// (ServedInOpenTest).
	heard    []*models.Mock
	heardIDs map[string]bool

	// keyed files, for each integrations.MockIndex a keyed read used
	// (RangeSessionMocksWithKey), the positions in owned of the copies the
	// index files under each key, in recorded order. owned never changes
	// once the view is installed, so each copy's keys are computed once per
	// view and index (ownedKeys), never on a call. Built on the first keyed
	// read of each index, under keyedMu, and never changed after: read
	// without the lock.
	keyedMu sync.Mutex
	keyed   map[*integrations.MockIndex]map[string][]int
	// live is, for each kind (every kind for "") and session filter a
	// per-test read used (unanswered, rangeUnanswered), and each MockIndex
	// and key a keyed read used (rangeUnansweredWithKey), the positions in
	// owned it reads, with links forward past the consumed ones
	// (liveList). Built on the first read of each, under mu.
	live map[liveKey]*liveList
	// shown is, for each tree, MockIndex and key a keyed read walked
	// (rangeShownKeyed), the entries of the tree's split under the key
	// (keyPart.rest) the view shows, at the tree's generation they were
	// filed at: rebuilt only when that moves, never on a call. Under
	// shownMu.
	shownMu       sync.Mutex
	shown         map[shownAt]*shownExtra
	reusableUnion map[reusableUnionKey]reusableUnionEntry
	spentMu       sync.RWMutex
	spentNames    map[string]struct{}
	spentMapN     atomic.Int64
	// walked is, in the verify mode only, the walk recomputeShownLocked
	// made of each tree, MockIndex and key, at the version of the tree's
	// key index it made it at. Under shownMu.
	walked map[shownAt]*verifyWalk
	// coldSkipOnce / coldSkipNames / coldAllowNames lazily caches the sets of
	// recording names for ColdCacheSet.SkipNames and ColdCacheSet.AllowNames
	// (once per view).
	coldSkipOnce   sync.Once
	coldSkipNames  map[string]struct{}
	coldAllowNames map[string]struct{}
	// stamp is the learn tracker's open test (learn.Tracker.OpenEpoch) as
	// the test's view was installed (exactState.stampTest), set before the
	// view is published and never changed: 0 for a pool view, with no
	// tracker (SetOpenTestEpoch), when the tracker had no test open, and in
	// a tracker test another test's view was installed in too.
	stamp uint64
	// Pre-send gate: while preSend is true, or for any call
	// whose arrival timestamp is strictly before notBefore (UnixNano), reads
	// and consumes use preSendPool (the ended test's leftovers and the pool,
	// test == "") rather than this test's own recordings. consumedAt tracks
	// each owned slot's call arrival timestamp under mu so ReleaseExactTest
	// can reclaim any recording taken strictly before notBefore.
	preSend       atomic.Bool
	notBefore     atomic.Int64
	preSendPool   *exactView
	preSendGen    uint64
	isPreSendPool bool
	consumedAt    []time.Time

	// ownedRev / cursorRev track per-view mutations of consumed and cursorUsed
	// atomically so tier reads can serve shared read-only lists per view and
	// state (clipped to [:len:len]) without re-walking exactView.owned or
	// TreeDb.shownOf on every call.
	ownedRev       atomic.Uint64
	cursorRev      atomic.Uint64
	mutating       atomic.Int64 // >0 while a lock-free view map (spent/cursorUsed) is mid-update before its rev/count bumps
	sessionBuildMu sync.Mutex
	sessionCache   atomic.Pointer[sessionMocksSnap]

	ownedAllCache       atomic.Pointer[ownedReadSnap]
	ownedSessionCache   atomic.Pointer[ownedReadSnap]
	ownedCollecting     atomic.Uint32
	ownedCacheMu        sync.RWMutex
	ownedByKindCache    map[ownedKindSlot]*ownedReadSnap
	tierBuildMu         sync.Mutex
	perTestRestAllCache atomic.Pointer[tierReadSnap]
	perTestAllCache     atomic.Pointer[tierReadSnap]
	unfilteredAllCache  atomic.Pointer[tierReadSnap]
	startupAllCache     atomic.Pointer[tierReadSnap]
	tierCacheMu         sync.RWMutex
	tierByKindCache     map[tierKindSlot]*tierReadSnap
}

type sessionMocksKey struct {
	setGen       uint64
	epoch        uint64
	ownedRev     uint64
	claimsRev    uint64
	spentN       int64
	cursorRev    uint64
	bgRev        uint64
	outside      *outsideState
	outsideRev   uint64
	viewBusy     bool
	outsideBusy  bool
	kept         *keptLoad
	series       *seriesIndex
	trails       *map[string]string
	startupTree  *TreeDb
	startupMod   uint64
	unfiltTree   *TreeDb
	unfiltMod    uint64
	mockRulesGen uint64
}

type sessionMocksSnap struct {
	key   sessionMocksKey
	mocks []*models.Mock
}

func (m *MockManager) sessionMocksKeyFor(v *exactView) sessionMocksKey {
	var epoch uint64
	if v.epoch != nil {
		epoch = v.epoch.Load()
	}
	var claimsRev uint64
	if v.claims != nil {
		claimsRev = v.claims.rev.Load()
	}
	var st *outsideState
	var outsideRev uint64
	var outsideBusy bool
	if v.outside != nil {
		if cur := v.outside.cur.Load(); cur != nil && cur.epoch == epoch {
			st = cur
			outsideRev = cur.rev.Load()
			outsideBusy = cur.mutating.Load() != 0
		}
	}
	var kept *keptLoad
	if v.kept != nil {
		kept = v.kept.cur.Load()
	}
	var series *seriesIndex
	if v.series != nil {
		series = v.series.Load()
	}
	var trails *map[string]string
	if v.trails != nil {
		trails = v.trails.Load()
	}
	m.treesMu.RLock()
	startupTree := m.startup
	unfiltTree := m.unfiltered
	m.treesMu.RUnlock()
	return sessionMocksKey{
		setGen:       m.setGen.Load(),
		epoch:        epoch,
		ownedRev:     v.ownedRev.Load(),
		claimsRev:    claimsRev,
		spentN:       v.spentMapN.Load(),
		cursorRev:    v.cursorRev.Load(),
		bgRev:        v.bg.revLoad(),
		outside:      st,
		outsideRev:   outsideRev,
		viewBusy:     v.mutating.Load() != 0,
		outsideBusy:  outsideBusy,
		kept:         kept,
		series:       series,
		trails:       trails,
		startupTree:  startupTree,
		startupMod:   startupTree.modGenLoad(),
		unfiltTree:   unfiltTree,
		unfiltMod:    unfiltTree.modGenLoad(),
		mockRulesGen: models.MockRulesGeneration(),
	}
}

// isBeforeReqSent reports whether a call arriving at instant at is proven
// before this test view's request was sent (either still held in preSend mode
// or strictly before notBefore).
func (v *exactView) isBeforeReqSent(at time.Time) bool {
	if v == nil || v.preSendPool == nil {
		return false
	}
	if v.preSend.Load() {
		return true
	}
	nb := v.notBefore.Load()
	return nb > 0 && !at.IsZero() && at.UnixNano() < nb
}

// activeReadView returns the exactView visible to a call arriving now:
// v.preSendPool while the open test is in preSend or before notBefore, else v.
func (m *MockManager) activeReadView() *exactView {
	v := m.exact.view.Load()
	if v != nil && v.isBeforeReqSent(time.Now()) {
		return v.preSendPool
	}
	return v
}

// hear files mk in v's account of what its open test was served (heard),
// once by identity (learn.MockID, the tracker's). A pool view files nothing:
// its account would be read by no one (ServedInOpenTest reads a test view's
// only), and the start-up's and the gaps' serves would each build an entry
// kept until the view is replaced. A replaced view's account is read by no
// one either; a serve read in it before it was replaced is filed there.
type reusableUnionKey struct {
	kind models.Kind
	p0   **models.Mock
	n0   int
	p1   **models.Mock
	n1   int
}

type reusableUnionEntry struct {
	mocks     []*models.Mock
	hasCursor bool
}

func (v *exactView) markSpent(name string) bool {
	v.spentMu.Lock()
	if _, dup := v.spent.Load(name); dup {
		v.spentMu.Unlock()
		return false
	}
	v.mutating.Add(1)
	v.spent.Store(name, true)
	if v.spentNames == nil {
		v.spentNames = make(map[string]struct{}, 32)
	}
	v.spentNames[name] = struct{}{}
	v.spentMapN.Add(1)
	v.mutating.Add(-1)
	v.spentMu.Unlock()
	return true
}

func (v *exactView) cachedReusableUnion(kind models.Kind, s0, s1 []*models.Mock) ([]*models.Mock, bool) {
	key := reusableUnionKey{
		kind: kind,
		p0:   &s0[0],
		n0:   len(s0),
		p1:   &s1[0],
		n1:   len(s1),
	}
	v.shownMu.Lock()
	if cached, ok := v.reusableUnion[key]; ok {
		v.shownMu.Unlock()
		return cached.mocks, cached.hasCursor
	}
	v.shownMu.Unlock()

	seen := make(map[*models.Mock]struct{}, len(s0))
	dedup := make([]*models.Mock, 0, len(s0))
	hasCursor := false
	for _, list := range [2][]*models.Mock{s0, s1} {
		for _, mk := range list {
			if kind != "" && mk.Kind != kind {
				continue
			}
			if _, dup := seen[mk]; dup {
				continue
			}
			seen[mk] = struct{}{}
			dedup = append(dedup, mk)
			if !hasCursor && models.MayBeOutsideCursor(mk) {
				hasCursor = true
			}
		}
	}
	dedup = dedup[:len(dedup):len(dedup)]
	v.shownMu.Lock()
	if v.reusableUnion == nil || len(v.reusableUnion) >= 16 {
		v.reusableUnion = make(map[reusableUnionKey]reusableUnionEntry, 4)
	}
	v.reusableUnion[key] = reusableUnionEntry{mocks: dedup, hasCursor: hasCursor}
	v.shownMu.Unlock()
	return dedup, hasCursor
}

func (v *exactView) shownSliceMeta(s []*models.Mock) (matched, hasCursor bool) {
	matched, hasCursor, _ = v.shownSliceMetaEntry(s)
	return matched, hasCursor
}

func (v *exactView) shownSliceMetaEntry(s []*models.Mock) (matched, hasCursor bool, entry *treeShownEntry) {
	if len(s) == 0 {
		return false, false, nil
	}
	p0 := &s[0]
	n := len(s)
	v.shownMu.Lock()
	for _, se := range v.shown {
		if se != nil && len(se.merged) == n && len(se.merged) > 0 && &se.merged[0] == p0 {
			hc := se.hasCursor
			ent := se.sharedEntry
			v.shownMu.Unlock()
			return true, hc, ent
		}
	}
	v.shownMu.Unlock()
	return false, true, nil
}

func (v *exactView) hear(mk *models.Mock) {
	if v == nil || v.test == "" {
		return
	}
	id := learn.MockID(mk)
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.heardIDs[id] {
		return
	}
	if v.heardIDs == nil {
		v.heardIDs = map[string]bool{}
	}
	v.heardIDs[id] = true
	v.heard = append(v.heard, mk)
}

// exactState is a manager's exact serving: off until the agent turns it on
// for a replay session (view nil), off again at the next one.
type exactState struct {
	view atomic.Pointer[exactView]
	// piiMaskedServed tracks whether a masked answer was served when exact
	// matching is armed without an exactView. It never disables exact matching.
	piiMaskedServed atomic.Bool
	// deliveredFakes holds fake personal-data values delivered to the open test
	// when exact matching is armed without an exactView.
	deliveredFakes atomic.Pointer[mocknoise.DeliveredFakes]
	// piiMaskedFiltered, piiMaskedUnfiltered, piiMaskedStartup,
	// piiMaskedReadThrough, and piiMaskedCarry hold per-tier maps of lightweight
	// extracted fake literals (never *models.Mock pointers, so consumed bodies
	// remain GC-eligible) for staged mocks carrying masked personal-data values
	// (nil when a tier has none, so plain sets pay zero allocations). Updated
	// atomically inside publishFiltered, publishUnfiltered, publishStartupLocked,
	// read-through publish, and carry-over filing, and cleared on
	// ResetForReplaySession.
	piiMaskedFiltered    atomic.Pointer[map[string]mocknoise.DeliveredFakeEntry]
	piiMaskedUnfiltered  atomic.Pointer[map[string]mocknoise.DeliveredFakeEntry]
	piiMaskedStartup     atomic.Pointer[map[string]mocknoise.DeliveredFakeEntry]
	piiMaskedReadThrough atomic.Pointer[map[string]mocknoise.DeliveredFakeEntry]
	piiMaskedCarry       atomic.Pointer[map[string]mocknoise.DeliveredFakeEntry]
	// workerPIIRelaxed tracks per-worker-scope delivered fake values for
	// parallel-worker scopedMockDb (keyed by immutable worker scope string)
	// so one worker's masked answer never contaminates a concurrent worker.
	// Bounded to maxWorkerPIIRelaxedEntries (FIFO eviction) so long
	// starts.Default runs cannot grow the map without bound.
	workerPIIRelaxedMu    sync.RWMutex
	workerPIIRelaxed      map[string]*mocknoise.DeliveredFakes
	workerPIIRelaxedRing  []string
	workerPIIRelaxedHead  int
	workerPIIRelaxedCount atomic.Int32
	// beforePublish, set only by tests and before the install it is to see,
	// is called with each view as installExact is about to publish it in
	// view: it sees the view as a reader loading view first will.
	beforePublish func(*exactView)
	// startKeepSeq advances monotonically each time an app-start recording is
	// first kept via a delete door (consumeOutsideOptAtStartSeq), after
	// bumpGapOrder and bumpOutsidePoolRevisionKind have moved so parallel
	// callers racing on the same first recording lose and advance to the next
	// unused recording. lastBareReadSeq tracks startKeepSeq observed by direct
	// (non-heldScope) MockManager read doors at app start.
	startKeepSeq    atomic.Uint64
	lastBareReadSeq atomic.Uint64
	// afterPublish, set only by tests and before the install it is to see,
	// is called with each view as installExact's last step before it
	// returns: the view published, the view before it closed, every kind's
	// revision and the window signal moved. It sees what a reader the signal
	// woke reads.
	// It runs with no view's lock held; on a test's view the install lock is
	// held, and on the open doors the variables' lock too.
	afterPublish func(*exactView)
	// aheadLocked, set only by tests and before the install it is to see, is
	// called with the pool view closeAhead closes and reads, at the end of
	// the hold of that view's lock in which it does both. The lock is still
	// held, so it must not take it, nor read or consume through the manager
	// (each takes the view's lock). No install lock is held.
	aheadLocked func(*exactView)
	// aheadRead, set only by tests and before the install it is to see, is
	// called with the pool view closeAhead closed and read, as closeAhead
	// returns: the view's lock released, before the door builds its view
	// from what it read. It runs with no view's lock and no install lock
	// held.
	aheadRead func(*exactView)
	// poolNames are the names the replay's scope table puts in a pool slice,
	// of every key (SetPoolNames): nil until a replay sent one.
	poolNames atomic.Pointer[map[string]struct{}]
	// poolOwners is, of the same scope table, the key of the test process
	// whose tests list each mock a test lists (SetPoolOwners), "" where no
	// one key is known: what bounds each test process's teardown
	// (teardownAfter). nil until a replay sent one.
	poolOwners atomic.Pointer[map[string]string]
	// poolTests is, of the same scope table, the mocks each test lists and
	// the tests that list each mock (SetPoolTests): what tells the run of a
	// test's recording on no clock (teardownBy). nil until a replay sent one.
	poolTests atomic.Pointer[poolTests]
	// poolTrails is, of the same scope table, the test each worker-scope
	// recording trails (SetPoolTrails): what the learn step reads such a
	// call's scope by (TrailOf). nil until a replay sent one.
	poolTrails atomic.Pointer[map[string]string]
	// poolSources is, of the same scope table, by recording name, the
	// sources rules declared in keploy.yml give fields of its request
	// (SetPoolSources): what the learn step decides such a field by
	// (SourcesOf). nil until a replay sent one.
	poolSources atomic.Pointer[map[string][]models.DeclaredSource]
	// poolTimeForm is, of the same scope table, whether the learn step
	// checks a changed time by its form alone (SetPoolTimeForm, TimeForm).
	// false until a replay sent it on.
	poolTimeForm atomic.Bool
	// poolSeries is, of the same scope table, the series the worker-scope
	// recordings a declared rule placed belong to (SetPoolSeries): what
	// answers a series' repeats past its recorded count in the windows
	// (seriesIndex.againIn). nil until a replay sent one.
	poolSeries atomic.Pointer[seriesIndex]
	// poolOnce is, of the same scope table, the series whose recordings
	// each answer once in the run (SetPoolOnce): what SetPoolSeries marks
	// once on the index it builds (seriesMember.once). nil until a replay
	// sent one.
	poolOnce atomic.Pointer[map[string]bool]
	// teardownLast is keploy mock replay's teardown bound (teardownAfter),
	// cached for one staging generation of the trees (StagingGeneration: an
	// exact serve does not move it), one scope table, one recording's times
	// and one key.
	teardownLast atomic.Pointer[teardownBound]
	// times is where the teardown bound reads the times of the set's
	// recordings the trees do not hold (SetRecordingTimes): nil until the
	// agent set one.
	times atomic.Pointer[recordingTimes]
	// fired: a test has begun since exact serving was turned on. It is what
	// tells a tier-routing parser (Postgres v3) "between tests" from
	// "before the first test".
	fired atomic.Bool
	// matching arms exact request matching across parsers without installing
	// an exact view (armed when keploy mock replay stages a set; preserved
	// across ResetForReplaySession so outgoing session trees stay exact until
	// a replacement set stages without ExactMatching).
	matching atomic.Bool
	// scopedSuite records whether the current mock-replay session uses per-test
	// SDK scoping (SetMappedUniverse with a non-empty table or SetScopeMocks).
	// Suites with the SDK get OutsideTestPool (released outside-test handling)
	// when no scope is open; suites without the SDK stay exact.
	scopedSuite atomic.Bool
	// unscopedSpent tracks single-use recordings (delete doors and message
	// deliveries) consumed outside any open scope in unscoped/scoped mock
	// replay (v == nil) so every read door omits them until the next staging
	// or session reset. unscopedSpentMu guards all writes/clears together with
	// unscopedSpentN so reads can fast-path on unscopedSpentN == 0 without races.
	unscopedSpentMu   sync.RWMutex
	unscopedSpent     map[string]struct{}
	unscopedSpentN    atomic.Int64
	unscopedKeptUsed  map[string]uint64
	unscopedKeptSeq   uint64
	unscopedKeptUsedN atomic.Int64
	// last is the latest test view while it is in force: its outcome is
	// read after the test stops being served (ExactTestOutcome). Once
	// another view replaces it, its outcome is kept by name (ended), and
	// the view goes, with the recordings it holds: kept until the next
	// test's open, it held a closed test's recordings between tests.
	last atomic.Pointer[exactView]
	// ended is the outcome of the latest test view, kept as it was replaced.
	ended atomic.Pointer[testOutcome]
	// gen numbers the test views.
	gen atomic.Uint64
	// outside is what the calls made outside every test consumed in the
	// current staging (outsideAnswers).
	outside outsideAnswers
	// worker is the worker scope's reachable mocks (ServeExactWorker /
	// AddExactWorker), which each view installed after it shows, with their
	// order in it: one value, so a view never pairs one call's set with
	// another's order. workerMu serializes writers updating worker.
	workerMu sync.Mutex
	worker   atomic.Pointer[reachedWorker]
	// bg is the staged set's background under the background rules
	// (ServeExactBackground), nil for today's (exact_background.go).
	bg atomic.Pointer[backgroundState]
	// shared numbers the test views' shared parts (exactView.shared); held
	// under the round lock.
	shared sharedViews
	// staging is set while a set's mocks are staged: from its staging's
	// StageExactBackground to its ServeExactBackground (exact_background.go).
	// A view installed meanwhile is a staging view (exactView.staging).
	staging atomic.Bool
	// mockReplay says the active replay session is `keploy mock replay`
	// (SetMockReplaySession). Set from the session (never from an env var).
	mockReplay atomic.Bool
	// poolCursor is the key of the pool view installed last: the cursors
	// the calls between tests advance are under it (cursorSlotIn), and so
	// are the background's (BackgroundCursor) and, in a test, the worker
	// scope's (SequenceView.Between).
	poolCursor atomic.Pointer[string]
	// lastPool is the pool slice of the pool view installed last (its
	// pool; one that serves the same names as the one before keeps that
	// one's): a test's view installed while keploy.yaml declares session
	// calls shows those of them it holds (exactView.declared).
	lastPool atomic.Pointer[poolSlice]
	// pairs says the session pairs (SetPairing); replayNoLearn says
	// SetPairing(false) was explicitly called for a non-learning replay
	// session; claimed, the recordings a pairing claimed in the current
	// staging; ofKind, where the pairing reads recordings of a kind the
	// trees do not hold.
	pairs         atomic.Bool
	replayNoLearn atomic.Bool
	// learnEnded says the set's learn step ended (SetLearnEnded): a retry
	// cycle of record's full round, served and judged, learns nothing and
	// pairs nothing.
	learnEnded atomic.Bool
	// learnHeld says the learn step is held while a test whose recording
	// the round does not learn onto is open (SetLearnHeld): it pairs nothing
	// and learns nothing until the hold is released.
	learnHeld atomic.Bool
	// kept is what keploy record keeps of the set's first-cycle learning,
	// put on the staged recordings its retry cycles are served
	// (SetKeptLearning).
	kept    keptOverlay
	claimed stagingNames
	ofKind  recordedOfKindSource
	origin  originIndexHooks
	// follow is what a parser that follows a set reads of it (SetFollower).
	follow setFollow
	// begun is the mocks the tests begun in the current staging own
	// (StagedOwnerBegun); named, those a miss's diagnosis named
	// (FindStagedNotOwned), each once.
	begun, named stagingNames
	// genericPerTestDigests caches the set of exact SHA-256 request byte
	// digests across all staged per-test Generic mocks in one staging epoch so
	// concurrent misses on never-recorded calls avoid re-walking unfiltered
	// pools.
	genericPerTestDigests genericPerTestDigestCache
	// onMarked runs right after a call's round is marked (MarkCallRound),
	// onNaming right before a lookup checks the staging and spends a name,
	// and onNamed right after it spent one (findNotOwned): seams a test
	// changes the round at.
	onMarked, onNaming, onNamed func()
	// recorded is where a miss's diagnosis reads the set's recordings the
	// trees do not hold (SetRecordingSource).
	recorded recordingSource
	// before is where RecordedBefore reads what the trees do not hold.
	before recordedBeforeSource
	// claims are the shared recordings the tests of the current staging
	// answered with (exactClaims).
	claims exactClaims
	// round is what exact serving's round changes holding its one lock
	// (exact_round.go): the generation, the take log, the learn tracker's
	// boundaries.
	round roundState
	// beforeInstall, beforeBump and onClosedWait are test seams, nil outside
	// tests: beforeInstall runs after a view is closed (closeAhead) and
	// before its replacement is installed; beforeBump once installExact has
	// swapped the new view in and closed the one it replaced (prev), before
	// the revisions move; onClosedWait as a reader starts to wait on a closed
	// view (closedWait). A test drives the steps' interleaving with them,
	// never with sleeps.
	beforeInstall    func()
	beforeBump       func(prev *exactView)
	onMidOutsideSwap func()
	onClosedWait     func()

	// installMu orders the installs of tests' views (serveExactTest): each
	// reads the learn tracker's open test, stamps its view (stampTest) and
	// makes it the view served under it, so the stamps' order is the order
	// the views start serving in, and no other test's view is installed
	// between an install's read of the tracker and its view's start.
	installMu sync.Mutex
	// stamped is, under installMu, the learn tracker's open test the latest
	// test's view was installed in, and which tests' views were (stampTest).
	stamped *stampedTest
}

// stampedTest is, of the learn tracker's open test epoch, the test whose
// view was installed last in it, and whether another test's view was too.
type stampedTest struct {
	epoch uint64
	test  string
	mixed bool
}

// stampTest is the stamp of test's view as it is installed (exactView.stamp),
// called under installMu and the round lock: the learn tracker's open test (open,
// learn.Tracker.OpenEpoch; nil when the manager has none), so a reader
// compares the view's test with the tracker's by number. It is 0 when there
// is no tracker, when no test is open in it (the view was installed before
// the tracker's test began, or after it ended), and once two tests' views
// were installed in one open tracker test, for every view installed in it
// after that: the tracker began no test for the second, and files the serves
// of both in the one test. A test's view installed again with no other
// test's between keeps the stamp. The reads are made in installMu's order and
// the tracker's numbers only grow, so a read is never older than the stamp
// before it, unless it is of no open test (0).
// What the stamp does not see is a tracker test that begins while a test's
// view is served: the tracker files that view's serves in the test until the
// next view is installed. The replay begins each test case only over the
// pool (replay poolBeforeBegin).
func (e *exactState) stampTest(open *func() uint64, test string) uint64 {
	if open == nil {
		return 0
	}
	n := (*open)()
	next := &stampedTest{epoch: n, test: test}
	if prev := e.stamped; prev != nil && prev.epoch == n {
		next.mixed = prev.mixed || prev.test != test
	}
	e.stamped = next
	if next.mixed {
		return 0
	}
	return n
}

// exactClaim records which test consumed a recording in one staging and
// whether it was consumed as a shared candidate (models.ExactServing.Concurrent)
// or as an owned recording. Tracking both under one lock ensures a recording
// shared across overlapping recorded tests answers at most once in the staging
// regardless of which test (listed owner or overlapping sibling) runs first.
type exactClaim struct {
	test   string
	shared bool
}

// exactClaims are, in one staging (stagingEpoch), the recordings the tests
// answered calls with, each by the test that did: a recording shared across
// overlapping tests answers at most once in the staging, whichever of the
// tests it belongs to makes its call first. A staging after it starts afresh.
type exactClaims struct {
	mu           sync.Mutex
	epoch        uint64
	by           map[string]exactClaim
	undated      map[string]struct{}
	activeEpoch  atomic.Uint64
	undatedEpoch atomic.Uint64
	rev          atomic.Uint64
}

// in is the claims of staging epoch, with mu held: emptied when they were
// another staging's.
func (c *exactClaims) in(epoch uint64) map[string]exactClaim {
	if c.by == nil || c.epoch != epoch {
		c.epoch, c.by, c.undated = epoch, map[string]exactClaim{}, nil
		c.undatedEpoch.Store(0)
		c.rev.Add(1)
	}
	return c.by
}

// claimant is the test that answered with name as a shared candidate in staging
// epoch, if one did.
func (c *exactClaims) claimant(epoch uint64, name string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.epoch != epoch {
		return "", false
	}
	cl, ok := c.by[name]
	if !ok || !cl.shared {
		return "", false
	}
	return cl.test, true
}

// claim gives shared recording name to test in staging epoch, and reports
// whether it is test's now: it was no test's (neither owned nor shared), or
// test's already.
func (c *exactClaims) claim(epoch uint64, name, test string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	by := c.in(epoch)
	if cl, ok := by[name]; ok {
		return cl.test == test
	}
	by[name] = exactClaim{test: test, shared: true}
	c.activeEpoch.Store(epoch)
	c.rev.Add(1)
	return true
}

// claimOwned records that test consumed its own listed recording name in
// staging epoch, refusing if another test already claimed name as a shared
// candidate. Overwriting a prior non-shared owned claim is intentional to
// preserve legacy non-overlapping multi-owner test fixtures while preventing
// any double-serve across overlapping tests' shared candidates.
func (c *exactClaims) claimOwned(epoch uint64, name, test string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	by := c.in(epoch)
	if cl, ok := by[name]; ok {
		if cl.shared && cl.test != test {
			return false
		}
		if cl.test == test {
			return true
		}
	}
	by[name] = exactClaim{test: test, shared: false}
	c.activeEpoch.Store(epoch)
	c.rev.Add(1)
	return true
}

// isClaimed reports whether name was already consumed by any test (owned or
// shared) in staging epoch. Used by pool-view Ahead consumes and gap-pool
// ordering so a recording already served to an earlier test is ordered last
// between tests and never re-served ahead of unclaimed recordings.
func (c *exactClaims) isClaimed(epoch uint64, name string) bool {
	if c == nil || c.activeEpoch.Load() != epoch {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.epoch != epoch {
		return false
	}
	_, ok := c.by[name]
	return ok
}

// releaseName removes a single recording claim owned by test in staging epoch
// when ReleaseExactTest reclaims an owned recording taken before reqSentAt.
func (c *exactClaims) releaseName(epoch uint64, name, test string) {
	if c == nil || name == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.epoch != epoch || len(c.by) == 0 {
		return
	}
	if cl, ok := c.by[name]; ok && cl.test == test {
		delete(c.by, name)
		delete(c.undated, name)
		if len(c.undated) == 0 && c.undatedEpoch.Load() == epoch {
			c.undatedEpoch.Store(0)
		}
		if len(c.by) == 0 && c.activeEpoch.Load() == epoch {
			c.activeEpoch.Store(0)
		}
		c.rev.Add(1)
	}
}

// markUndated records that the claimed recording name in staging epoch has no
// recorded timestamp (ReqTimestampMock.IsZero()). Only undated claims affect
// between-test pool ordering so dated recordings keep their exact existing
// ordering with zero per-call overhead.
func (c *exactClaims) markUndated(epoch uint64, name string) {
	if c == nil || name == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.epoch != epoch {
		return
	}
	if _, ok := c.by[name]; !ok {
		return
	}
	if c.undated == nil {
		c.undated = map[string]struct{}{}
	}
	c.undated[name] = struct{}{}
	c.undatedEpoch.Store(epoch)
	c.rev.Add(1)
}

// isUndatedClaimed reports whether an undated recording name was claimed by
// any test in staging epoch. Lock-free O(1) false on all dated sets.
func (c *exactClaims) isUndatedClaimed(epoch uint64, name string) bool {
	if c == nil || c.undatedEpoch.Load() != epoch {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.epoch != epoch || len(c.undated) == 0 {
		return false
	}
	_, ok := c.undated[name]
	return ok
}

// snapshotUndatedClaimed returns a snapshot of undated recording names claimed
// by any test in staging epoch, or nil with zero allocations when none are
// claimed (all normal dated sets). Snapshotted once per pool view at install.
func (c *exactClaims) snapshotUndatedClaimed(epoch uint64) map[string]struct{} {
	if c == nil || c.undatedEpoch.Load() != epoch {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.epoch != epoch || len(c.undated) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(c.undated))
	for name := range c.undated {
		out[name] = struct{}{}
	}
	return out
}

// snapshotPoolOwnedClaimed returns the subset of pool already claimed by any
// test in staging epoch, or nil with zero allocations when pool and claims are
// disjoint (all normal sets). Snapshotted once per pool view under lockRound.
func (c *exactClaims) snapshotPoolOwnedClaimed(epoch uint64, pool map[string]struct{}) map[string]struct{} {
	if c == nil || len(pool) == 0 || c.activeEpoch.Load() != epoch {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.epoch != epoch || len(c.by) == 0 {
		return nil
	}
	var out map[string]struct{}
	if len(c.by) <= len(pool) {
		for name := range c.by {
			if _, inPool := pool[name]; inPool {
				if out == nil {
					out = make(map[string]struct{}, 4)
				}
				out[name] = struct{}{}
			}
		}
	} else {
		for name := range pool {
			if _, claimed := c.by[name]; claimed {
				if out == nil {
					out = make(map[string]struct{}, 4)
				}
				out[name] = struct{}{}
			}
		}
	}
	return out
}

// snapshotTaken returns a per-position slice marking entries of owned already
// claimed by another test in staging epoch, taking claims.mu once at view
// install. When test == "" (a pool view serving ahead recordings), any prior
// claim in epoch hides the entry. Returns nil (zero allocations) when no entry
// in owned is taken.
func (c *exactClaims) snapshotTaken(epoch uint64, test string, owned []*models.Mock, cand []bool) []bool {
	if c == nil || len(owned) == 0 {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.epoch != epoch || len(c.by) == 0 {
		return nil
	}
	var taken []bool
	for i, mk := range owned {
		if mk == nil || mk.Name == "" {
			continue
		}
		cl, ok := c.by[mk.Name]
		if !ok || (test != "" && cl.test == test) {
			continue
		}
		asCand := test == "" || (i < len(cand) && cand[i])
		if asCand || cl.shared {
			if taken == nil {
				taken = make([]bool, len(owned))
			}
			taken[i] = true
		}
	}
	return taken
}

// release gives back every recording test answered with in staging epoch:
// a test opened again (a retry) starts afresh, as with its own.
func (c *exactClaims) release(epoch uint64, test string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	by := c.in(epoch)
	removed := false
	for n, cl := range by {
		if cl.test == test {
			delete(by, n)
			if c.undated != nil {
				delete(c.undated, n)
			}
			removed = true
		}
	}
	if len(c.undated) == 0 && c.undatedEpoch.Load() == epoch {
		c.undatedEpoch.Store(0)
	}
	if len(by) == 0 && c.activeEpoch.Load() == epoch {
		c.activeEpoch.Store(0)
	}
	if removed {
		c.rev.Add(1)
	}
}

// takenByOther reports whether name was already consumed in staging epoch by a
// test other than test. When asCand is true (a shared candidate slot) or
// test == "" (a pool view serving ahead recordings), any prior consume by
// another test (owned or shared) hides it. When asCand is false on a test view
// (an owned slot), only a prior shared claim by another test hides it.
func (c *exactClaims) takenByOther(epoch uint64, name, test string, asCand bool) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.epoch != epoch {
		return false
	}
	cl, ok := c.by[name]
	if !ok || (test != "" && cl.test == test) {
		return false
	}
	if asCand || test == "" {
		return true
	}
	return cl.shared
}

// workerStore holds an append-only index of reached worker names shared across
// cumulative ServeExactWorker / AddExactWorker snapshots. Readers holding an
// older reachedWorker read under mu.RLock and treat only indices < limit as
// present, so appending newly reached names never copies earlier entries and
// never mutates what older views observe.
type workerStore struct {
	mu      sync.RWMutex
	names   []string
	order   map[string]int
	keyedMu sync.Mutex
	keyed   map[workerKeyedKey]*workerKeyIndex
}

// reachedWorker is what ServeExactWorker / AddExactWorker last said: the
// worker-scope mocks the run has reached (names[:limit] in store), each one's
// position in the order it gave (store.order[name] < limit), and the skipped /
// reusable subsets.
type reachedWorker struct {
	store         *workerStore
	limit         int
	skippedReads  map[string]struct{}
	reusable      map[string]struct{}
	reusableRules map[string]struct{}
}

func (w *reachedWorker) len() int {
	if w == nil {
		return 0
	}
	return w.limit
}

func (w *reachedWorker) has(name string) bool {
	if w == nil || w.limit == 0 || w.store == nil {
		return false
	}
	w.store.mu.RLock()
	idx, ok := w.store.order[name]
	w.store.mu.RUnlock()
	return ok && idx < w.limit
}

func (w *reachedWorker) forEach(fn func(name string) bool) {
	if w == nil || w.limit == 0 || w.store == nil {
		return
	}
	w.store.mu.RLock()
	for i := 0; i < w.limit; i++ {
		if !fn(w.store.names[i]) {
			break
		}
	}
	w.store.mu.RUnlock()
}

// stagingNames is a set of mock names that belongs to one staging
// (stagingEpoch): a staging after it starts afresh.
type stagingNames struct {
	mu    sync.Mutex
	epoch uint64
	names map[string]struct{}
}

// in is the set of staging epoch, with mu held: emptied when it was another
// staging's.
func (s *stagingNames) in(epoch uint64) map[string]struct{} {
	if s.names == nil || s.epoch != epoch {
		s.epoch, s.names = epoch, map[string]struct{}{}
	}
	return s.names
}

// add puts the named mocks of mocks in the set of staging epoch.
func (s *stagingNames) add(epoch uint64, mocks []*models.Mock) {
	s.mu.Lock()
	defer s.mu.Unlock()
	set := s.in(epoch)
	for _, mk := range mocks {
		if mk != nil && mk.Name != "" {
			set[mk.Name] = struct{}{}
		}
	}
}

// claimIn is claim for a staging the store may have left: holding the set's
// lock, it claims name in the set of staging epoch only while now (the
// store's staging) is still epoch, and otherwise claims nothing (moved). A
// staging after epoch claims under the lock only once it began (now moved
// first), so no claim of a staging left behind empties the set of the one
// in force.
func (s *stagingNames) claimIn(epoch uint64, now func() uint64, name string) (claimed, moved bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if now() != epoch {
		return false, true
	}
	set := s.in(epoch)
	if _, ok := set[name]; ok {
		return false, false
	}
	set[name] = struct{}{}
	return true, false
}

// claim puts name in the set of staging epoch, reporting whether it was not
// there yet.
func (s *stagingNames) claim(epoch uint64, name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	set := s.in(epoch)
	if _, ok := set[name]; ok {
		return false
	}
	set[name] = struct{}{}
	return true
}

// has reports whether name is in the set of staging epoch.
func (s *stagingNames) has(epoch uint64, name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.names[name]
	return ok && s.epoch == epoch
}

// snapshot returns a read-only copy of the names claimed in staging epoch,
// or nil when none are claimed so callers can skip per-mock lock acquisitions
// during large unfiltered scans.
func (s *stagingNames) snapshot(epoch uint64) map[string]struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.epoch != epoch || len(s.names) == 0 {
		return nil
	}
	cp := make(map[string]struct{}, len(s.names))
	for k := range s.names {
		cp[k] = struct{}{}
	}
	return cp
}

// StagedOwnerBegun reports whether name, a staged mock, is owned by a test
// that has begun in the current staging (integrations.BegunOwnerReader): a
// call made after its test began, where that test's view no longer shows it,
// is the recording made later than recorded. A poll whose answer depends on
// what a test caused (a queue's message) is told so from one made before the
// test that caused it, which rightly finds nothing.
func (m *MockManager) StagedOwnerBegun(name string) bool {
	return m.exact.begun.has(m.stagingEpoch.Load(), name)
}

var _ integrations.BegunOwnerReader = (*MockManager)(nil)

// outsideAnswers is the staged data-plane recordings a parser consumed
// through a delete door while no test was open, in one staging
// (stagingEpoch): hidden from every read of exact serving until the next
// staging.
type outsideAnswers struct {
	// mu serializes building cur; reads and spends need no lock. It is taken
	// under swapMu, never the other way round.
	mu  sync.Mutex
	cur atomic.Pointer[outsideState]
	// onPrepared is a test seam, nil outside tests: it runs as a named read
	// (MockManager.servedAsNamed) has prepared the outside answers and is
	// about to read them. A test lands a staging between the two with it.
	onPrepared func()
	// onLetGo is a test seam, nil outside tests: it runs as a staging has
	// let the past staging's answers go and is about to start its epoch
	// (MockManager.bumpStagingEpoch). A test reads the answers there.
	onLetGo func()
}

// outsideClassCache caches models.ClassifyOutsideCall results per *models.Mock
// for one models.MockRulesGeneration() so hot-path reads (e.g. orderUsedLast
// on MongoDB recordings) do not re-parse mock payloads on every call, while
// invalidating automatically whenever mock rules or read/write registrations
// change.
type outsideClassCache struct {
	gen uint64
	by  sync.Map // *models.Mock -> models.OutsideCallClass
}

// outsideState is outsideAnswers for one staging.
type outsideState struct {
	epoch      uint64
	classMu    sync.Mutex
	classCache atomic.Pointer[outsideClassCache]
	// staged is the recordings staged at the start of this stagingEpoch, by
	// name, immutable after prepareOutside. Mid-epoch additions to the live
	// trees are resolved directly from the live trees (lookupLiveOutsideMock);
	// a mid-epoch same-name replacement takes precedence over staged so a stale
	// copy is refused. Any live hit resolved during this epoch is also recorded
	// in admitted so a subsequent late commit after that recording leaves the
	// live trees still resolves in this epoch (a mid-epoch addition removed
	// before anything resolved it is refused, matching the epoch-snapshot rule).
	staged      map[string]*models.Mock
	admitted    sync.Map
	admittedGen atomic.Uint64
	// verifiedDisk caches lightweight immutable metadata (no payload pointers)
	// for non-LifetimePerTest recordings decoded by MockManager's own on-disk
	// rangers during this staging epoch, so app-start admission verifies in
	// O(1) RAM without re-walking or re-decoding under round.mu.
	verifiedDisk sync.Map
	// appStartClaimed serializes atomic first-use claims by
	// ClaimAppStartDiskMock under spendMu so concurrent app-start calls never
	// claim the same unused recording twice.
	appStartClaimed sync.Map
	// spendMu serializes check-then-commit in consumeOutside, consumeBetween,
	// and RestartExactKey so a refused consume never leaves a partial store in
	// trailUsed or deliveryUsed. Readers inspect the sync.Maps lock-free.
	spendMu sync.Mutex
	// spent holds the names consumed: the first consume of one wins.
	spent  sync.Map
	spentN atomic.Int64
	// startupRestorable holds the names of reusable startup recordings
	// consumed through DeleteStartupMock while no test was open, restored at
	// the next test staging to match the released deleteStartupMockFrom rule.
	startupRestorable sync.Map
	// inTests holds the names of the worker scope's recordings consumed in
	// a test's window: each answers at most one call in the windows of the
	// staging. The windows read it alone for the worker scope (spent does
	// not hide one there), and a view with no test open does not read it:
	// outside every test the worker scope is served by the pool slice's
	// rule (exactView.spentOutside).
	inTests  sync.Map
	inTestsN atomic.Int64
	// between holds the names of the worker scope's recordings a call read
	// with no test open consumed, through any door, and betweenN counts
	// them. It hides none: outside every window a worker: recording answers
	// again, whatever door consumes it, so a gap's answers never run out
	// because the app called more often between tests than it recorded. It
	// orders the calls between tests' reads only (gapOrder): the recordings
	// no gap call consumed yet first, then the consumed ones, the latest
	// placed first, so a parser that takes the first recording it reads
	// walks a request's recordings by placement and then stays on its last.
	// The windows never read it (inTests is theirs).
	between  sync.Map
	betweenN atomic.Int64
	// windowUsed holds the names of non-HTTP/DNS start-up and worker recordings
	// that answered before the first test opened or inside any test window of
	// this staging (values are monotonically increasing uint64 use sequence
	// numbers from windowUseSeq), and windowUsedN counts them. For list-ordered
	// kinds (such as MySQL and Mongo), orderUsedLast places unused recordings
	// first, then used cursor continuations oldest-last-used first, then used
	// writes in recorded order (r1..rN), and used reads/unknowns latest-first
	// so rN repeats.
	windowUsed       sync.Map
	windowUsedN      atomic.Int64
	windowUseSeq     atomic.Uint64
	usedMu           sync.RWMutex
	usedNames        map[string]struct{}
	betweenNames     map[string]struct{}
	keptBetweenNames map[string]struct{}
	// unknownNoticed deduplicates the one-time warning emitted per staging
	// epoch when a start-up/worker recording of unknown read/write class
	// repeats its last answer inside a test.
	unknownNoticed sync.Map
	// keptBetween holds the names of non-worker pool recordings answered through
	// a keeping door (MarkMockAsUsed / UpdateUnFilteredMock) outside any test,
	// and keptBetweenN counts them. Unlike between (which reorders
	// GetSessionMocks/GetUnFilteredMocks/GetStartupMocks via gapOrder and bumps
	// StagingGeneration), keptBetween orders OutsideTestPool only (outsidePoolOrder)
	// so StagingGeneration stays flat across outside-test keeping uses.
	keptBetween  sync.Map
	keptBetweenN atomic.Int64
	// keptAtSeq records the startKeepSeq value when a recording was first kept
	// via an app-start delete door (guarded by spendMu; lazy-allocated). Any
	// concurrent caller whose read predates keptAtSeq[name] is refused so it
	// re-reads and takes the next unused Pause 0 recording.
	keptAtSeq map[string]uint64
	// usedAfterStart holds the names of recordings consumed outside any test
	// after the first test opened (atAppStart == false), and usedAfterStartN
	// counts them. Pre-first-test (app start / readiness gate) consumes do not
	// enter usedAfterStart, so orderUndatedCandsUsedOutsideLast can keep
	// non-delivery LifetimePerTest recordings in recorded order when they were
	// only touched before the first test while still moving them behind unused
	// candidates once consumed between tests.
	usedAfterStart  sync.Map
	usedAfterStartN atomic.Int64
	// trailUsed holds the names of answersOnce recordings (a trailing write
	// with no series, or a once series' member) that answered a call in the
	// staging, in a test's window or between tests, through any door: such a
	// recording answers once per staging while it remains an answersOnce
	// recording.
	trailUsed  sync.Map
	trailUsedN atomic.Int64
	// deliveryUsed holds the names of non-series broker message deliveries
	// that answered once in the staging (either consumed outside a test or
	// claimed by a test as a pool/candidate delivery). Values are deliveryMark
	// so lock-free readers can distinguish outside-consumed deliveries from a
	// specific test's claim, and retries only unmark deliveries owned by that
	// test's claim (never an outside pause consume). Kept separate from
	// trailUsed so a non-delivery once-series or trail recording that is later
	// dropped from its series/trails (SetPoolSeries / SetPoolTrails) is not
	// falsely hidden or refused, and without consulting staged snapshots on reads.
	deliveryUsed       sync.Map
	deliveryUsedN      atomic.Int64
	deliveryOutside    map[string]struct{} // guarded by spendMu
	deliveryClaimOwner map[string]string   // guarded by spendMu: mock name -> claiming test name ("" for pool-ahead)
	// seriesRepeats counts, by series (poolSeries), the calls in the
	// windows its last-placed recording answered again once every recording
	// of the series had answered there (seriesIndex.againIn): each a
	// *atomic.Int64.
	seriesRepeats sync.Map
	// unstaged holds the names of the recordings a door named that staged
	// does not hold, once each is said (MockManager.servedAsNamed).
	unstaged sync.Map
	// rev increments monotonically on every outsideState consumption/order
	// mutation so exactView.sessionCache invalidates in O(1) without locking.
	// mutating is >0 while any lock-free outsideState sync.Map write is in
	// flight before rev bumps, so lock-free cache stores and exactViewVerify
	// checks never observe a half-published mutation.
	rev      atomic.Uint64
	mutating atomic.Int64
}

// markWindowUsed records name as used in st's outside-window set, keeping
// windowUsed, windowUsedN, and usedNames in lockstep under usedMu.
func (st *outsideState) markWindowUsed(name string, seq uint64, updateExisting bool) bool {
	st.usedMu.Lock()
	st.mutating.Add(1)
	_, was := st.windowUsed.LoadOrStore(name, seq)
	if !was {
		st.windowUsedN.Add(1)
		if st.usedNames == nil {
			st.usedNames = make(map[string]struct{}, 64)
		}
		st.usedNames[name] = struct{}{}
		st.rev.Add(1)
		st.mutating.Add(-1)
		st.usedMu.Unlock()
		return true
	}
	if updateExisting {
		st.windowUsed.Store(name, seq)
		st.rev.Add(1)
		st.mutating.Add(-1)
		st.usedMu.Unlock()
		return true
	}
	st.mutating.Add(-1)
	st.usedMu.Unlock()
	return false
}

func (st *outsideState) unmarkWindowUsed(name string) {
	st.usedMu.Lock()
	st.mutating.Add(1)
	if _, was := st.windowUsed.LoadAndDelete(name); was {
		st.windowUsedN.Add(-1)
		delete(st.usedNames, name)
		st.rev.Add(1)
	}
	st.mutating.Add(-1)
	st.usedMu.Unlock()
}

func (st *outsideState) markBetween(name string) bool {
	st.usedMu.Lock()
	st.mutating.Add(1)
	_, was := st.between.LoadOrStore(name, true)
	if !was {
		st.betweenN.Add(1)
		if st.betweenNames == nil {
			st.betweenNames = make(map[string]struct{}, 64)
		}
		st.betweenNames[name] = struct{}{}
		st.rev.Add(1)
	}
	st.mutating.Add(-1)
	st.usedMu.Unlock()
	return !was
}

func (st *outsideState) unmarkBetween(name string) {
	st.usedMu.Lock()
	st.mutating.Add(1)
	if _, was := st.between.LoadAndDelete(name); was {
		st.betweenN.Add(-1)
		delete(st.betweenNames, name)
		st.rev.Add(1)
	}
	st.mutating.Add(-1)
	st.usedMu.Unlock()
}

func (st *outsideState) markKeptBetween(name string) bool {
	st.usedMu.Lock()
	st.mutating.Add(1)
	_, was := st.keptBetween.LoadOrStore(name, true)
	if !was {
		st.keptBetweenN.Add(1)
		if st.keptBetweenNames == nil {
			st.keptBetweenNames = make(map[string]struct{}, 64)
		}
		st.keptBetweenNames[name] = struct{}{}
		st.rev.Add(1)
	}
	st.mutating.Add(-1)
	st.usedMu.Unlock()
	return !was
}

func (st *outsideState) unmarkKeptBetween(name string) {
	st.usedMu.Lock()
	st.mutating.Add(1)
	if _, was := st.keptBetween.LoadAndDelete(name); was {
		st.keptBetweenN.Add(-1)
		delete(st.keptBetweenNames, name)
		st.rev.Add(1)
	}
	st.mutating.Add(-1)
	st.usedMu.Unlock()
}

func (st *outsideState) markSpent(name string) {
	st.mutating.Add(1)
	if _, was := st.spent.LoadOrStore(name, true); !was {
		st.spentN.Add(1)
		st.rev.Add(1)
	}
	st.mutating.Add(-1)
}

func (st *outsideState) unmarkSpent(name string) bool {
	st.mutating.Add(1)
	if _, was := st.spent.LoadAndDelete(name); was {
		st.spentN.Add(-1)
		st.rev.Add(1)
		st.mutating.Add(-1)
		return true
	}
	st.mutating.Add(-1)
	return false
}

func (st *outsideState) markInTests(name string) bool {
	st.mutating.Add(1)
	_, already := st.inTests.LoadOrStore(name, true)
	if !already {
		st.inTestsN.Add(1)
		st.rev.Add(1)
	}
	st.mutating.Add(-1)
	return already
}

func (st *outsideState) unmarkInTests(name string) {
	st.mutating.Add(1)
	if _, was := st.inTests.LoadAndDelete(name); was {
		st.inTestsN.Add(-1)
		st.rev.Add(1)
	}
	st.mutating.Add(-1)
}

func (st *outsideState) markTrailUsed(name string) {
	st.mutating.Add(1)
	if _, was := st.trailUsed.LoadOrStore(name, true); !was {
		st.trailUsedN.Add(1)
		st.rev.Add(1)
	}
	st.mutating.Add(-1)
}

func (st *outsideState) unmarkTrailUsed(name string) {
	st.mutating.Add(1)
	if _, was := st.trailUsed.LoadAndDelete(name); was {
		st.trailUsedN.Add(-1)
		st.rev.Add(1)
	}
	st.mutating.Add(-1)
}

type deliveryMark struct {
	outside bool
	owner   string
}

// markDeliveryUsed records an outside-of-test consume of delivery name.
// Caller holds st.spendMu.
func (st *outsideState) markDeliveryUsed(name string) {
	if st.deliveryOutside == nil {
		st.deliveryOutside = make(map[string]struct{}, 4)
	}
	st.mutating.Add(1)
	st.deliveryOutside[name] = struct{}{}
	delete(st.deliveryClaimOwner, name)
	_, existed := st.deliveryUsed.Load(name)
	st.deliveryUsed.Store(name, deliveryMark{outside: true})
	if !existed {
		st.deliveryUsedN.Add(1)
	}
	st.rev.Add(1)
	st.mutating.Add(-1)
}

// unmarkDeliveryUsed clears any deliveryUsed mark (outside or test-claim) for
// name. Caller holds st.spendMu (used by RestartExactKey).
func (st *outsideState) unmarkDeliveryUsed(name string) {
	st.mutating.Add(1)
	delete(st.deliveryOutside, name)
	delete(st.deliveryClaimOwner, name)
	if _, was := st.deliveryUsed.LoadAndDelete(name); was {
		st.deliveryUsedN.Add(-1)
		st.rev.Add(1)
	}
	st.mutating.Add(-1)
}

// deliveryUsedByOther reports whether name is held in deliveryUsed by an
// outside pause consume or by a test other than test. Lock-free.
func (st *outsideState) deliveryUsedByOther(name, test string) bool {
	if st == nil || name == "" || st.deliveryUsedN.Load() == 0 {
		return false
	}
	raw, ok := st.deliveryUsed.Load(name)
	if !ok {
		return false
	}
	if mk, isMark := raw.(deliveryMark); isMark {
		if !mk.outside && test != "" && mk.owner == test {
			return false
		}
	}
	return true
}

// claimDeliveryUsed atomically records that test claimed delivery name in st's
// epoch, refusing if an outside pause or another test already holds it.
func (st *outsideState) claimDeliveryUsed(name, test string) bool {
	if st == nil || name == "" {
		return true
	}
	st.spendMu.Lock()
	defer st.spendMu.Unlock()
	if _, outside := st.deliveryOutside[name]; outside {
		return false
	}
	if owner, claimed := st.deliveryClaimOwner[name]; claimed {
		return test != "" && owner == test
	}
	if raw, exists := st.deliveryUsed.Load(name); exists {
		if mk, isMark := raw.(deliveryMark); !isMark || mk.outside || test == "" || mk.owner != test {
			return false
		}
		return true
	}
	if st.deliveryClaimOwner == nil {
		st.deliveryClaimOwner = make(map[string]string, 4)
	}
	st.mutating.Add(1)
	st.deliveryClaimOwner[name] = test
	st.deliveryUsed.Store(name, deliveryMark{owner: test})
	st.deliveryUsedN.Add(1)
	st.rev.Add(1)
	st.mutating.Add(-1)
	return true
}

// releaseDeliveryUsedByTest removes deliveryUsed marks owned solely by test's
// claims (on test retry). Never clears a mark set by an outside pause consume
// or by another test. Returns true if any mark was removed.
func (st *outsideState) releaseDeliveryUsedByTest(test string) bool {
	if st == nil || test == "" || st.deliveryUsedN.Load() == 0 {
		return false
	}
	st.spendMu.Lock()
	defer st.spendMu.Unlock()
	released := false
	mutOpen := false
	for name, owner := range st.deliveryClaimOwner {
		if owner != test {
			continue
		}
		delete(st.deliveryClaimOwner, name)
		if _, outside := st.deliveryOutside[name]; !outside {
			if !mutOpen {
				st.mutating.Add(1)
				mutOpen = true
			}
			if _, was := st.deliveryUsed.LoadAndDelete(name); was {
				st.deliveryUsedN.Add(-1)
				released = true
			}
		}
	}
	if released {
		st.rev.Add(1)
	}
	if mutOpen {
		st.mutating.Add(-1)
	}
	return released
}

// releaseDeliveryUsedByName removes the deliveryUsed mark for name if owned
// solely by test's claim (e.g. ReleaseExactTest pre-send reclaim). Never
// clears an outside pause consume. Returns true if removed.
func (st *outsideState) releaseDeliveryUsedByName(name, test string) bool {
	if st == nil || name == "" || test == "" || st.deliveryUsedN.Load() == 0 {
		return false
	}
	st.spendMu.Lock()
	defer st.spendMu.Unlock()
	owner, ok := st.deliveryClaimOwner[name]
	if !ok || owner != test {
		return false
	}
	st.mutating.Add(1)
	delete(st.deliveryClaimOwner, name)
	removed := false
	if _, outside := st.deliveryOutside[name]; !outside {
		if _, was := st.deliveryUsed.LoadAndDelete(name); was {
			st.deliveryUsedN.Add(-1)
			st.rev.Add(1)
			removed = true
		}
	}
	st.mutating.Add(-1)
	return removed
}

// transferDeliveryClaimOwner moves an unowned pool-ahead delivery claim ("")
// to test when ServeExactTest carries that ahead answer into test.
func (st *outsideState) transferDeliveryClaimOwner(name, test string) {
	if st == nil || name == "" || test == "" || st.deliveryUsedN.Load() == 0 {
		return
	}
	st.spendMu.Lock()
	defer st.spendMu.Unlock()
	if _, outside := st.deliveryOutside[name]; outside {
		return
	}
	if owner, ok := st.deliveryClaimOwner[name]; ok && owner == "" {
		st.mutating.Add(1)
		st.deliveryClaimOwner[name] = test
		st.deliveryUsed.Store(name, deliveryMark{owner: test})
		st.rev.Add(1)
		st.mutating.Add(-1)
	}
}

// markUsedAfterStart records name as consumed outside any test after the first
// test opened. Caller holds st.spendMu.
func (st *outsideState) markUsedAfterStart(name string) {
	if name == "" {
		return
	}
	st.mutating.Add(1)
	if _, was := st.usedAfterStart.LoadOrStore(name, true); !was {
		st.usedAfterStartN.Add(1)
		st.rev.Add(1)
	}
	st.mutating.Add(-1)
}

func syncMapNonEmpty(m *sync.Map) bool {
	nonEmpty := false
	m.Range(func(_, _ any) bool {
		nonEmpty = true
		return false
	})
	return nonEmpty
}

func (st *outsideState) anySpent() bool {
	if st == nil {
		return false
	}
	return st.inTestsN.Load() > 0 ||
		st.spentN.Load() > 0 ||
		st.trailUsedN.Load() > 0 ||
		st.deliveryUsedN.Load() > 0
}

func outsideSpent(st *outsideState, series *seriesIndex, trails *map[string]string, name string, isWorker, windowed bool) bool {
	if st == nil {
		return false
	}
	if st.trailUsedN.Load() > 0 && answersOnceIn(trails, series, name) {
		if _, used := st.trailUsed.Load(name); used {
			return true
		}
	}
	if st.deliveryUsedN.Load() > 0 && !series.has(name) {
		if _, used := st.deliveryUsed.Load(name); used {
			return true
		}
	}
	if isWorker {
		if !windowed {
			// Between tests, a worker-scope recording answers again unless
			// already spent above as answersOnce or a non-series delivery.
			return false
		}
		if st.inTestsN.Load() > 0 {
			if _, spent := st.inTests.Load(name); spent {
				return !series.againIn(st, name)
			}
		}
		return false
	}
	if st.spentN.Load() > 0 {
		if _, spent := st.spent.Load(name); spent {
			return true
		}
	}
	return false
}

func (st *outsideState) lookupStaged(name string) *models.Mock {
	if st == nil {
		return nil
	}
	if mk := st.staged[name]; mk != nil {
		return mk
	}
	if v, ok := st.admitted.Load(name); ok {
		return v.(*models.Mock)
	}
	return nil
}

func (st *outsideState) storeAdmitted(name string, mk *models.Mock) {
	if st == nil || name == "" || mk == nil {
		return
	}
	if prev, loaded := st.admitted.Swap(name, mk); !loaded || prev != mk {
		st.admittedGen.Add(1)
	}
}

func (st *outsideState) loadOrStoreAdmitted(name string, mk *models.Mock) (*models.Mock, bool) {
	if st == nil || name == "" || mk == nil {
		return mk, false
	}
	actual, loaded := st.admitted.LoadOrStore(name, mk)
	if !loaded {
		st.admittedGen.Add(1)
	}
	return actual.(*models.Mock), loaded
}

// loadOrStoreAdmittedExistingDisk admits a non-LifetimePerTest recording that
// is already indexed on disk (and therefore already listed as a disk entry in
// diskKeyCache) without bumping admittedGen, avoiding thrashing diskKeyCache on
// sequential new-recording claims while keeping live used-state checks intact.
func (st *outsideState) loadOrStoreAdmittedExistingDisk(name string, mk *models.Mock) (*models.Mock, bool) {
	if st == nil || name == "" || mk == nil {
		return mk, false
	}
	actual, loaded := st.admitted.LoadOrStore(name, mk)
	return actual.(*models.Mock), loaded
}

func (st *outsideState) deleteAdmitted(name string) {
	if st == nil || name == "" {
		return
	}
	if _, loaded := st.admitted.LoadAndDelete(name); loaded {
		st.admittedGen.Add(1)
	}
}

// noteWindowAdmitted registers mocks inserted into m.unfiltered by
// UnfilteredWindow (Slide, EnsureCohort, PinKind, AdmitServedMock) into the
// current staging epoch's admitted set so late commits after a window slide
// still recognize them without acquiring round.mu/swapMu.
func (m *MockManager) noteWindowAdmitted(entries []treeBatchEntry) {
	if len(entries) == 0 {
		return
	}
	m.addUnfilteredPIIMaskedLocked(entries)
	st := m.exact.outside.cur.Load()
	if st == nil || st.epoch != m.stagingEpoch.Load() {
		return
	}
	for _, e := range entries {
		if e.mk == nil || e.mk.Name == "" {
			continue
		}
		if st.staged[e.mk.Name] == nil {
			st.loadOrStoreAdmitted(e.mk.Name, e.mk)
		}
	}
}

// notePoolWindowAdmitted registers mocks inserted into m.startup by
// ExactPoolWindow into the current staging epoch's admitted set without
// acquiring round.mu or swapMu.
func (m *MockManager) notePoolWindowAdmitted(entries []treeBatchEntry) {
	if len(entries) == 0 {
		return
	}
	st := m.exact.outside.cur.Load()
	if st == nil || st.epoch != m.stagingEpoch.Load() {
		return
	}
	for _, e := range entries {
		if e.mk == nil || e.mk.Name == "" {
			continue
		}
		if st.staged[e.mk.Name] == nil {
			st.loadOrStoreAdmitted(e.mk.Name, e.mk)
		}
	}
}

// forgetPoolWindowAdmitted removes evicted ExactPoolWindow mocks from the
// current staging epoch's admitted map so Go GC can reclaim their payloads once
// removed from m.startup. Subsequent consumes still resolve cleanly via
// ExactPoolWindow.ResolveOffHeap.
func (m *MockManager) forgetPoolWindowAdmitted(names []string) {
	if len(names) == 0 {
		return
	}
	st := m.exact.outside.cur.Load()
	if st == nil || st.epoch != m.stagingEpoch.Load() {
		return
	}
	for _, name := range names {
		if name != "" {
			st.deleteAdmitted(name)
		}
	}
}

// lookupLiveOutsideMock checks the exact live trees (filtered, unfiltered,
// startup) and carry-over pool that reads walk, using an O(log N) key/ID fast
// path on the trees, then an O(1) carry-over lookup, then O(1) incrementally
// maintained per-tree name lookups. Takes only leaf locks (treesMu, tree.mu,
// carry.mu) one at a time, with no write-lock rebuilds.
func (m *MockManager) lookupLiveOutsideMock(mk *models.Mock) *models.Mock {
	if mk == nil || mk.Name == "" {
		return nil
	}
	m.treesMu.RLock()
	filtered, unfiltered, startup := m.filtered, m.unfiltered, m.startup
	m.treesMu.RUnlock()

	if live := filtered.findByKeyOrID(mk); live != nil {
		return live
	}
	if live := unfiltered.findByKeyOrID(mk); live != nil {
		return live
	}
	if live := startup.findByKeyOrID(mk); live != nil {
		return live
	}
	if m.carry != nil {
		if live := m.carry.lookupByName(mk.Name); live != nil {
			return live
		}
	}
	if live := filtered.findByName(mk.Name); live != nil {
		return live
	}
	if live := unfiltered.findByName(mk.Name); live != nil {
		return live
	}
	if live := startup.findByName(mk.Name); live != nil {
		return live
	}
	return nil
}

// resolveOutsideStaged resolves mk for consumeOutside, consumeBetween,
// stagedRecording, and servedAsIn:
//  1. Checks the live staged trees and carry-over pool directly (the same
//     source reads walk), so any recording visible on a read is structurally
//     visible on consume with O(log N) key/ID and O(1) incremental name lookup
//     cost and no mid-epoch snapshot rebuilds, and a mid-epoch same-name
//     replacement takes precedence over an older epoch snapshot entry.
//  2. Falls back to the current stagingEpoch's snapshot (st.staged and
//     st.admitted) so an in-flight call whose window was restaged within the
//     same epoch still commits ("a test's call that commits after its end is
//     still the window's"), while a new stagingEpoch replaces st and refuses
//     recordings from any prior epoch.
//  3. On a miss at app start (v.atAppStart) when no UnfilteredWindow is active,
//     verifies a single session-tier recording found via RangeRecordedSet on
//     disk (one by one, no entry cap, warning on read error) and admits only
//     that hit into st.admitted.
//  4. On a miss while an UnfilteredWindow is active, verifies against the
//     window's off-heap DiskMocks index.
func (m *MockManager) resolveOutsideStaged(st *outsideState, mk *models.Mock) *models.Mock {
	return m.resolveOutsideStagedIn(m.exact.view.Load(), st, mk)
}

func (m *MockManager) resolveOutsideStagedIn(v *exactView, st *outsideState, mk *models.Mock) *models.Mock {
	if mk == nil || mk.Name == "" {
		return nil
	}
	if live := m.lookupLiveOutsideMock(mk); live != nil {
		if st != nil && st.staged[live.Name] == nil {
			st.storeAdmitted(live.Name, live)
		}
		return live
	}
	if staged := st.lookupStaged(mk.Name); staged != nil {
		return staged
	}
	if admitted := m.resolveAppStartDiskMock(v, st, mk); admitted != nil {
		return admitted
	}
	if w := m.activeUnfilteredWindow(); w != nil && w.store != nil {
		var meta OffHeapEntryMeta
		var ok bool
		var err error
		if mk.TestModeInfo.ID >= 0 {
			meta, ok, err = w.store.LookupEntryMetaAt(mk.TestModeInfo.ID)
		}
		if err != nil || !ok || meta.Name != mk.Name || (meta.Kind != "" && meta.Kind != mk.Kind) {
			meta, ok, err = w.store.LookupEntryMetaByName(mk.Name)
		}
		if err == nil && ok && meta.Name == mk.Name && (meta.Kind == "" || meta.Kind == mk.Kind) &&
			(v == nil || !v.atAppStart || ((meta.OrigLifetime != models.LifetimePerTest || meta.GlobalIdx < 0) && mk.TestModeInfo.Lifetime != models.LifetimePerTest)) &&
			(meta.ReqTsNano == 0 || mk.Spec.ReqTimestampMock.UnixNano() == meta.ReqTsNano) {
			if st != nil && st.matchDiskVerified(mk) {
				if v != nil && v.atAppStart && mk.TestModeInfo.Lifetime != models.LifetimePerTest {
					actual, _ := st.loadOrStoreAdmittedExistingDisk(mk.Name, mk)
					return actual
				}
				actual, _ := st.loadOrStoreAdmitted(mk.Name, mk)
				return actual
			}
			if decoded, decErr := w.store.DecodeOffHeapMeta(meta); decErr == nil && decoded != nil {
				if st != nil {
					if v != nil && v.atAppStart && decoded.TestModeInfo.Lifetime != models.LifetimePerTest {
						actual, _ := st.loadOrStoreAdmittedExistingDisk(decoded.Name, decoded)
						return actual
					}
					actual, _ := st.loadOrStoreAdmitted(decoded.Name, decoded)
					return actual
				}
				return decoded
			}
		}
	}
	if pw := m.activeExactPoolWindow(); pw != nil {
		if decoded, ok := pw.ResolveOffHeap(mk); ok {
			if st != nil {
				if v != nil && v.atAppStart && decoded.TestModeInfo.Lifetime != models.LifetimePerTest {
					actual, _ := st.loadOrStoreAdmittedExistingDisk(decoded.Name, decoded)
					return actual
				}
				actual, _ := st.loadOrStoreAdmitted(decoded.Name, decoded)
				return actual
			}
			return decoded
		}
	}
	return nil
}

// enableTierNameIndexes arms incremental byName indexing on the manager's
// three tier root trees (filtered, unfiltered, startup) and upgrades any
// already-staged unindexed trees in place. Paired with the treesMu publish
// check in publishFiltered, publishUnfiltered, and publishStartupLocked
// (called from setMocksWithWindowLockedRetainingOptionsMapping), no
// unindexed tier root can be observed after this returns.
func (m *MockManager) enableTierNameIndexes() {
	m.tierNameIndexEnabled.Store(true)
	m.treesMu.RLock()
	f, u, s := m.filtered, m.unfiltered, m.startup
	m.treesMu.RUnlock()
	f.enableNameIndex()
	u.enableNameIndex()
	s.enableNameIndex()
}

// prepareOutside builds the outside answers of the current staging, once per
// stagingEpoch: the staged recordings by name, read with the staging lock
// held, so no staging is ever half read. It runs before any view's lock is
// taken. Every door after the learn step ended calls it (a mark, a spend). In
// the steady state, the answers built, it takes no lock, and it waits behind
// no staging until that staging starts its epoch (bumpStagingEpoch); a door
// after that waits for the staging to land, as there is nothing to read before
// it does. Mid-epoch tree changes are read directly by resolveOutsideStaged
// without rebuilding the snapshot.
func (m *MockManager) prepareOutside() {
	if m.outsideNow() != nil {
		return
	}
	m.swapMu.RLock()
	defer m.swapMu.RUnlock()
	o := &m.exact.outside
	o.mu.Lock()
	defer o.mu.Unlock()
	epoch := m.stagingEpoch.Load()
	if st := o.cur.Load(); st != nil && st.epoch == epoch {
		return
	}
	m.enableTierNameIndexes()
	byName := map[string]*models.Mock{}
	m.treesMu.RLock()
	trees := []*TreeDb{m.filtered, m.unfiltered, m.startup}
	m.treesMu.RUnlock()
	for _, tree := range trees {
		for _, mk := range m.treeValues(tree, "") {
			if _, dup := byName[mk.Name]; !dup {
				byName[mk.Name] = mk
			}
		}
	}
	if m.carry != nil {
		for _, mk := range m.carry.snapshot("") {
			if mk != nil {
				if _, dup := byName[mk.Name]; !dup {
					byName[mk.Name] = mk
				}
			}
		}
	}
	o.cur.Store(&outsideState{epoch: epoch, staged: byName})
}

// RestartExactKey starts key's calls outside every test afresh: a test
// process that claims key again in the session (a retried package,
// --rerun-fails) is a new scope, as a test begun again is. The recordings of
// names, key's pool slice, that calls outside every test consumed in the
// staging answer again, and key's stateful cursors (cursorSlotIn) start
// over. No other key's are touched: pool slices name disjoint recordings.
func (m *MockManager) RestartExactKey(key string, names []string) {
	// One step of the round (exact_round.go): a snapshot reads each name
	// spent and in the take log, or answering again and given back there,
	// never shown and taken both.
	m.lockRound()
	if st := m.exact.outside.cur.Load(); st != nil {
		st.spendMu.Lock()
		for _, n := range names {
			st.unmarkSpent(n)
			st.unmarkInTests(n)
			st.unmarkTrailUsed(n)
			st.unmarkDeliveryUsed(n)
			st.unmarkBetween(n)
			st.unmarkWindowUsed(n)
			st.unmarkKeptBetween(n)
			st.mutating.Add(1)
			if _, was := st.usedAfterStart.LoadAndDelete(n); was {
				st.usedAfterStartN.Add(-1)
				st.rev.Add(1)
			}
			st.mutating.Add(-1)
			st.appStartClaimed.Delete(n)
		}
		st.spendMu.Unlock()
	}
	m.restoreLocked(names)
	// Parsers that keep an index of what they read (including per-kind
	// staging-generation indexes and pool cursors) must see the bumped
	// generation atomically with the post-restart round generation.
	for k := range m.stagedKinds() {
		m.bumpViewKind(k)
	}
	m.exact.round.mu.Unlock()
	// A carry-over mock of the pool the app consumed as it started is the
	// retried package's to consume again.
	m.forgetBootTaken(names)
	prefix := key + "\x00"
	m.cursorMu.Lock()
	for k := range m.cursors {
		if strings.HasPrefix(k, prefix) {
			delete(m.cursors, k)
		}
	}
	m.cursorMu.Unlock()
	m.bumpRevisionAll()
	m.bumpOutsidePoolRevision()
}

// consumeOutside settles a delete-door consume of a data-plane recording mk
// while no test is open (decision 31), once prepareOutside has run. The
// first consume of a recording in the staging is served and spends it. A
// recording another call consumed since it was read is refused, and so is
// one that is not the staging's own (read before the staging landed, under
// a name the staging stages too or none it stages) and any consume while a
// staging lands: the parser reads again.
//
// inTest is a consume of one of the worker scope's in a test's window
// (spendsInTests): it is spent for the windows of the staging alone
// (outsideState.inTests), whatever the calls outside every test consumed, so
// no window's answer depends on how many calls landed between tests. A
// worker-scope consume between tests never comes here (consumeBetween).
// outsideRestoreDoor identifies which delete door consumed a recording outside
// a test so startup restoration matches released behavior precisely: DeleteStartupMock
// always restores reusable pre-cutoff startup mocks, DeleteFilteredMock restores
// reusable pre-cutoff LifetimePerTest startup mocks, and DeleteUnFilteredMock
// never marks session-tier deletions as startup-restorable.
type outsideRestoreDoor uint8

const (
	restoreDoorNone outsideRestoreDoor = iota
	restoreDoorFiltered
	restoreDoorStartup
	restoreDoorUsage
	restoreDoorUpdate
)

func (m *MockManager) consumeOutside(mk *models.Mock, inTest bool) exactVerdict {
	return m.consumeOutsideOpt(mk, inTest, restoreDoorNone)
}

func (m *MockManager) consumeOutsideOpt(mk *models.Mock, inTest bool, door outsideRestoreDoor) exactVerdict {
	verdict, _ := m.consumeOutsideOptAtStart(mk, inTest, door, !m.exact.fired.Load())
	return verdict
}

// startKeepBeforeBumpHook is a test-only seam invoked on app-start first-keep
// right before bumpGapOrder so concurrency tests can deterministically force
// out-of-order publication across concurrent first-keepers.
var startKeepBeforeBumpHook atomic.Pointer[func(string)]

func (m *MockManager) consumeOutsideOptAtStart(mk *models.Mock, inTest bool, door outsideRestoreDoor, atAppStart bool) (exactVerdict, bool) {
	verdict, firstWindow, _, _ := m.consumeOutsideOptAtStartSeq(mk, inTest, door, atAppStart, false, false, 0)
	return verdict, firstWindow
}

func isSQSRequestHost(rawHost string) bool {
	h := strings.TrimSpace(rawHost)
	if h == "" {
		return false
	}
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	} else {
		h = strings.Trim(h, "[]")
	}
	h = strings.ToLower(strings.TrimSuffix(h, "."))
	return h == "sqs" ||
		strings.HasPrefix(h, "sqs.") ||
		strings.HasPrefix(h, "sqs-") ||
		strings.Contains(h, ".sqs.") ||
		strings.HasPrefix(h, "elasticmq")
}

func hasSQSAccountQueuePath(rawPath string) bool {
	p := strings.Trim(strings.TrimSpace(rawPath), "/")
	if p == "" {
		return false
	}
	seg, rest, ok := strings.Cut(p, "/")
	if !ok || rest == "" {
		return false
	}
	if strings.EqualFold(seg, "queue") {
		return true
	}
	if len(seg) != 12 {
		return false
	}
	for i := 0; i < 12; i++ {
		if seg[i] < '0' || seg[i] > '9' {
			return false
		}
	}
	return true
}

func isSQSQueueURL(raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return false
	}
	if u, err := url.Parse(raw); err == nil {
		if isSQSRequestHost(u.Host) || hasSQSAccountQueuePath(u.Path) {
			return true
		}
	}
	return hasSQSAccountQueuePath(raw)
}

func isSQSRequestSignals(headers map[string]string, rawURL string, queryVals, bodyVals url.Values) bool {
	for k, v := range headers {
		switch {
		case strings.EqualFold(strings.TrimSpace(k), "host"):
			if isSQSRequestHost(v) {
				return true
			}
		case strings.EqualFold(strings.TrimSpace(k), "authorization"):
			if strings.Contains(v, "/sqs/aws4_request") {
				return true
			}
		}
	}
	if rawURL != "" {
		if u, err := url.Parse(strings.TrimSpace(rawURL)); err == nil {
			if isSQSRequestHost(u.Host) || hasSQSAccountQueuePath(u.Path) {
				return true
			}
		}
	}
	if queryVals != nil {
		if q := queryVals.Get("QueueUrl"); isSQSQueueURL(q) {
			return true
		}
	}
	if bodyVals != nil {
		if q := bodyVals.Get("QueueUrl"); isSQSQueueURL(q) {
			return true
		}
	}
	return false
}

// sqsAppStartOp extracts the AWS SQS action name from an HTTP/HTTP2/SQS mock
// only when models.IsSQSAction accepts the operation AND the request carries
// SQS signals (X-Amz-Target: AmazonSQS.*, SQS host, SigV4 /sqs/aws4_request,
// AWS 12-digit account queue path, SQS QueueUrl, or Kind("SQS")). Returns ""
// for non-SQS AWS calls (SNS, SES, CloudWatch) and ordinary app forms with an
// Action= field.
func sqsAppStartOp(mk *models.Mock) string {
	if mk == nil {
		return ""
	}
	switch mk.Kind {
	case models.HTTP, models.HTTP2, models.Kind("SQS"):
	default:
		return ""
	}
	var headers map[string]string
	var rawURL, body string
	hasHTTP := false
	if mk.Spec.HTTPReq != nil {
		hasHTTP = true
		headers = mk.Spec.HTTPReq.Header
		rawURL = mk.Spec.HTTPReq.URL
		body = mk.Spec.HTTPReq.Body
	} else if mk.Spec.HTTP2Req != nil {
		hasHTTP = true
		headers = mk.Spec.HTTP2Req.Headers
		rawURL = mk.Spec.HTTP2Req.URL
		body = mk.Spec.HTTP2Req.Body
	}
	for k, v := range headers {
		if strings.EqualFold(strings.TrimSpace(k), "x-amz-target") {
			val := strings.TrimSpace(v)
			if strings.HasPrefix(val, "AmazonSQS.") {
				op := strings.TrimPrefix(val, "AmazonSQS.")
				if models.IsSQSAction(op) {
					return op
				}
				return ""
			}
		}
	}
	var bodyVals, queryVals url.Values
	var candOp string
	if strings.Contains(body, "Action=") {
		if vals, err := url.ParseQuery(body); err == nil {
			bodyVals = vals
			if a := strings.TrimSpace(vals.Get("Action")); models.IsSQSAction(a) {
				candOp = a
			}
		}
	}
	if candOp == "" {
		if idx := strings.IndexByte(rawURL, '?'); idx >= 0 && strings.Contains(rawURL[idx+1:], "Action=") {
			if vals, err := url.ParseQuery(rawURL[idx+1:]); err == nil {
				queryVals = vals
				if a := strings.TrimSpace(vals.Get("Action")); models.IsSQSAction(a) {
					candOp = a
				}
			}
		}
	}
	if candOp != "" && (mk.Kind == models.Kind("SQS") || isSQSRequestSignals(headers, rawURL, queryVals, bodyVals)) {
		return candOp
	}
	if !hasHTTP {
		if key := models.MockCallKey(mk); strings.HasPrefix(key, "sqs|") {
			rest := strings.TrimPrefix(key, "sqs|")
			if sep := strings.IndexByte(rest, '|'); sep > 0 {
				return rest[:sep]
			}
		}
	}
	return ""
}

func sqsResponseStatusAndBody(mk *models.Mock) (status int, body string, hasResp bool) {
	if mk == nil {
		return 0, "", false
	}
	if mk.Spec.HTTPResp != nil {
		return mk.Spec.HTTPResp.StatusCode, mk.Spec.HTTPResp.Body, true
	}
	if mk.Spec.HTTP2Resp != nil {
		return mk.Spec.HTTP2Resp.StatusCode, mk.Spec.HTTP2Resp.Body, true
	}
	return 0, "", false
}

// sqsBatchResponseHasFailed reports whether an SQS batch response carries any
// Failed entry (JSON "Failed":[...] non-empty, XML <BatchResultErrorEntry>,
// XML <Error>, or HTTP status >= 400).
func sqsBatchResponseHasFailed(mk *models.Mock) bool {
	status, body, hasResp := sqsResponseStatusAndBody(mk)
	if !hasResp {
		return false
	}
	if status >= 400 {
		return true
	}
	if strings.Contains(body, "<BatchResultErrorEntry") || strings.Contains(body, "<Error>") {
		return true
	}
	if strings.Contains(body, `"Failed"`) {
		var parsed struct {
			Failed []json.RawMessage `json:"Failed"`
		}
		if err := json.Unmarshal([]byte(body), &parsed); err != nil {
			return true
		}
		if len(parsed.Failed) > 0 {
			return true
		}
	}
	return false
}

// isAppStartNoDataAck reports whether mk's recorded answer carries no
// application data (AWS SQS DeleteMessage, ChangeMessageVisibility, and
// DeleteMessageBatch / ChangeMessageVisibilityBatch without Failed entries).
// Data-free acks are never hidden at app start and never refused on extra
// repeats. SendMessage / SendMessageBatch carry MessageId receipts so later
// pauses stay hidden at app start while Pause 0 repeats its own receipt.
func isAppStartNoDataAck(mk *models.Mock) bool {
	if mk == nil || models.IsMessageDelivery(mk) {
		return false
	}
	op := sqsAppStartOp(mk)
	if op == "" {
		return false
	}
	switch strings.ToLower(op) {
	case "deletemessage", "changemessagevisibility":
		status, body, hasResp := sqsResponseStatusAndBody(mk)
		return !hasResp || (status < 400 && !strings.Contains(body, "<Error>"))
	case "deletemessagebatch", "changemessagevisibilitybatch":
		return !sqsBatchResponseHasFailed(mk)
	default:
		return false
	}
}

// isSQSAppStartRefusedWrite reports whether mk is a state-mutating AWS SQS
// write whose extra repeat is refused at app start (e.g. PurgeQueue,
// SetQueueAttributes). SQS send receipts (SendMessage, SendMessageBatch) and
// data-free acks (DeleteMessage, DeleteMessageBatch, ChangeMessageVisibility,
// ChangeMessageVisibilityBatch) stay answered on extra Pause 0 repeats.
func isSQSAppStartRefusedWrite(mk *models.Mock) bool {
	op := sqsAppStartOp(mk)
	if op == "" {
		return false
	}
	switch strings.ToLower(op) {
	case "sendmessage", "sendmessagebatch",
		"deletemessage", "deletemessagebatch",
		"changemessagevisibility", "changemessagevisibilitybatch":
		return false
	default:
		return true
	}
}

// isAppStartRefusedWrite reports whether mk is a known write on one of the
// protocols that refuses an extra repeat at app start (matching the released version:
// MySQL, MongoDB, PostgreSQL, gRPC, ZooKeeper, and non-send SQS writes).
// Reads, unknown-class calls (including HTTP POST /login), SQS send receipts,
// and writes on repeat protocols (HTTP/1.1 non-SQS, HTTP/2 non-SQS, Redis,
// Memcached, Couchbase, Aerospike, Generic/SQL Server, Kafka) return false so
// Pause 0 repeats its own last answer once all Pause 0 copies have been used.
func isAppStartRefusedWrite(st *outsideState, mk *models.Mock) bool {
	if mk == nil {
		return true
	}
	if st.classifyOutside(mk) != models.OutsideCallWrite {
		return false
	}
	switch mk.Kind {
	case models.MySQL, models.Mongo, models.Postgres, models.PostgresV2, models.PostgresV3, models.GRPC_EXPORT, models.Kind("ZooKeeper"):
		return true
	case models.HTTP, models.HTTP2, models.Kind("SQS"):
		return isSQSAppStartRefusedWrite(mk)
	default:
		return false
	}
}

func (m *MockManager) consumeOutsideOptAtStartSeq(mk *models.Mock, inTest bool, door outsideRestoreDoor, atAppStart, repeatAtStart, hasCallerSeq bool, callerSeq uint64) (exactVerdict, bool, *outsideState, bool) {
	st := m.outsideNow()
	if st == nil {
		return exactRefused, false, nil, false
	}
	staged := m.resolveOutsideStaged(st, mk)
	if staged == nil || staged.Kind != mk.Kind || !staged.Spec.ReqTimestampMock.Equal(mk.Spec.ReqTimestampMock) ||
		!staged.Spec.ResTimestampMock.Equal(mk.Spec.ResTimestampMock) {
		return exactRefused, false, nil, false
	}
	// Evaluate the exact same spent predicate used by reads (outsideSpent)
	// under spendMu and commit spend sets ONLY once the verdict is served, so
	// a refused consume never spends. Load series and poolTrails once so check
	// and commit see a single consistent snapshot.
	series := m.exact.poolSeries.Load()
	trails := m.exact.poolTrails.Load()
	once := answersOnceIn(trails, series, mk.Name)
	deliv := !series.has(mk.Name) && (models.IsMessageDelivery(staged) || models.IsMessageDelivery(mk))
	st.spendMu.Lock()
	if outsideSpent(st, series, trails, mk.Name, inTest, inTest) {
		st.spendMu.Unlock()
		return exactRefused, false, nil, false
	}
	var keptSt *outsideState
	alreadyKept := false
	if !inTest && repeatAtStart && !once && !deliv && !isBootSingleConsume(staged) && !isAppStartRefusedWrite(st, staged) {
		if keptSeq, wasKept := st.keptAtSeq[mk.Name]; wasKept {
			if keptSeq == 0 || (hasCallerSeq && callerSeq < keptSeq) {
				st.spendMu.Unlock()
				return exactRefused, false, nil, false
			}
			alreadyKept = true
		} else {
			if st.keptAtSeq == nil {
				st.keptAtSeq = make(map[string]uint64, 8)
			}
			// Sentinel 0 blocks repeats until bumpGapOrder +
			// bumpOutsidePoolRevisionKind finish and publish a monotonic
			// sequence via startKeepSeq.Add(1).
			st.keptAtSeq[mk.Name] = 0
			keptSt = st
		}
	}
	if once {
		st.markTrailUsed(mk.Name)
	}
	if deliv {
		st.markDeliveryUsed(mk.Name)
	}
	firstWindow := false
	if inTest {
		if st.markInTests(mk.Name) {
			st.countRepeat(series.of[mk.Name].id)
		}
	} else {
		if repeatAtStart && !once && !deliv && !isBootSingleConsume(staged) && !isAppStartRefusedWrite(st, staged) {
			st.markKeptBetween(mk.Name)
		} else {
			st.markSpent(mk.Name)
		}
		if !atAppStart {
			st.markUsedAfterStart(mk.Name)
		}
		if !once && !deliv && atAppStart && staged.Kind != models.HTTP && staged.Kind != models.DNS {
			seq := st.windowUseSeq.Add(1)
			if st.markWindowUsed(mk.Name, seq, false) {
				firstWindow = true
			} else if st.classifyOutside(staged) == models.OutsideCallCursor {
				st.markWindowUsed(mk.Name, seq, true)
				firstWindow = true
			}
		}
		if door != restoreDoorNone && !once && !deliv && !isBootSingleConsume(staged) && !models.IsMessageDelivery(staged) {
			cutoff := m.StartupCutoff()
			var startupNames map[string]struct{}
			if sn := m.startupNames.Load(); sn != nil {
				startupNames = *sn
			}
			inStartupBand := isStartupBandMock(staged, cutoff, startupNames, door == restoreDoorStartup || atAppStart)
			switch door {
			case restoreDoorStartup:
				if cutoff.IsZero() || inStartupBand {
					st.startupRestorable.Store(mk.Name, door)
				}
			case restoreDoorFiltered, restoreDoorUsage:
				if inStartupBand || (cutoff.IsZero() && atAppStart) {
					st.startupRestorable.Store(mk.Name, door)
				}
			}
		}
	}
	st.spendMu.Unlock()
	return exactServed, firstWindow, keptSt, alreadyKept
}

// isStartupBandMock reports whether mk belongs to the set's reusable startup
// band given cutoff and startupNames. Untimed legacy recordings
// (ReqTimestampMock.IsZero()) are treated as startup-band when allowUntimed is
// true (startup door or initial app-start window) and !cutoff.IsZero().
func isStartupBandMock(mk *models.Mock, cutoff time.Time, startupNames map[string]struct{}, allowUntimed bool) bool {
	if mk == nil {
		return false
	}
	if startupNames != nil {
		if _, ok := startupNames[mk.Name]; ok {
			return true
		}
	}
	if !cutoff.IsZero() {
		if mk.Spec.ReqTimestampMock.IsZero() {
			return allowUntimed
		}
		return mk.Spec.ReqTimestampMock.Before(cutoff)
	}
	return false
}

// restoreStartupOutsideLocked un-spends reusable startup-band recordings from
// outsideState.spent at each test staging boundary so startup recordings
// consumed at app start or in an earlier gap are available again between tests,
// matching released restoreStartupRestorableLocked behavior. Caller holds
// round.mu (and never needs swapMu).
func (m *MockManager) restoreStartupOutsideLocked() {
	st := m.exact.outside.cur.Load()
	if st == nil || st.epoch != m.stagingEpoch.Load() {
		return
	}
	series := m.exact.poolSeries.Load()
	trails := m.exact.poolTrails.Load()
	cutoff := m.StartupCutoff()
	var startupNames map[string]struct{}
	if sn := m.startupNames.Load(); sn != nil {
		startupNames = *sn
	}
	var restored []string
	var kinds map[models.Kind]struct{}
	st.spendMu.Lock()
	st.startupRestorable.Range(func(k, val any) bool {
		name, ok := k.(string)
		st.startupRestorable.Delete(k)
		if !ok || name == "" {
			return true
		}
		door, _ := val.(outsideRestoreDoor)
		mk := st.lookupStaged(name)
		if mk != nil {
			if isBootSingleConsume(mk) || models.IsMessageDelivery(mk) || m.bootConsumed(mk) || answersOnceIn(trails, series, name) {
				return true
			}
			// Re-check against the current cutoff / startupNames so a post-cutoff
			// mock consumed at app start before FirstRecordedTestStart arrived is
			// NOT resurrected once the cutoff is known. When no cutoff or startup
			// name set was ever seeded, only explicit startup-tree deletions
			// restore; filtered/usage consumes stay spent.
			if door != restoreDoorStartup {
				if (cutoff.IsZero() && len(startupNames) == 0) || !isStartupBandMock(mk, cutoff, startupNames, true) {
					return true
				}
			} else if (!cutoff.IsZero() || len(startupNames) > 0) && !isStartupBandMock(mk, cutoff, startupNames, true) {
				return true
			}
		} else if answersOnceIn(trails, series, name) {
			return true
		}
		if st.unmarkSpent(name) {
			restored = append(restored, name)
			if mk != nil && mk.Kind != "" {
				if kinds == nil {
					kinds = map[models.Kind]struct{}{}
				}
				kinds[mk.Kind] = struct{}{}
			}
		}
		return true
	})
	st.spendMu.Unlock()
	if len(restored) == 0 {
		return
	}
	m.restoreLocked(restored)
	if len(kinds) == 0 {
		m.bumpOutsidePoolRevision()
		return
	}
	for k := range kinds {
		m.bumpViewKind(k)
		m.bumpOutsidePoolRevisionKind(k)
	}
}

// checkOutsideKeeping validates a keeping-door consume (MarkMockAsUsed /
// UpdateUnFilteredMock) of a non-protocol-phase, non-delivery pool recording
// outside any test and returns a commit closure that records usage in
// st.keptBetween (for OutsideTestPool ordering) once the tier accepts. When
// advanceGapOrder is true (mutating or fallback UpdateUnFilteredMock), it also
// records usage in st.between so GetSessionMocks advances through startup and
// per-test recordings in recorded order and repeats the last answer. It fails
// closed when outside state is absent or does not match mk's kind/timestamps.
func (m *MockManager) checkOutsideKeeping(mk *models.Mock, atAppStart bool) (verdict exactVerdict, commit func(advanceGapOrder bool) bool) {
	return m.checkOutsideKeepingSeq(mk, atAppStart, false, 0)
}

func (m *MockManager) checkOutsideKeepingSeq(mk *models.Mock, atAppStart, hasCallerSeq bool, callerSeq uint64) (verdict exactVerdict, commit func(advanceGapOrder bool) bool) {
	st := m.outsideNow()
	if st == nil || mk == nil || mk.Name == "" {
		return exactRefused, nil
	}
	staged := m.resolveOutsideStaged(st, mk)
	if staged == nil || staged.Kind != mk.Kind || !staged.Spec.ReqTimestampMock.Equal(mk.Spec.ReqTimestampMock) ||
		!staged.Spec.ResTimestampMock.Equal(mk.Spec.ResTimestampMock) {
		return exactRefused, nil
	}
	series := m.exact.poolSeries.Load()
	trails := m.exact.poolTrails.Load()
	once := answersOnceIn(trails, series, mk.Name)
	deliv := !series.has(mk.Name) && (models.IsMessageDelivery(staged) || models.IsMessageDelivery(mk))
	st.spendMu.Lock()
	if outsideSpent(st, series, trails, mk.Name, true, false) {
		st.spendMu.Unlock()
		return exactRefused, nil
	}
	if keptSeq, ok := st.keptAtSeq[mk.Name]; ok {
		if keptSeq == 0 || (hasCallerSeq && callerSeq < keptSeq) {
			st.spendMu.Unlock()
			return exactRefused, nil
		}
	}
	st.spendMu.Unlock()
	name := mk.Name
	trackStart := atAppStart && staged.Kind != models.HTTP && staged.Kind != models.DNS
	return exactServed, func(advanceGapOrder bool) bool {
		st.spendMu.Lock()
		if once {
			st.markTrailUsed(name)
		}
		if deliv {
			st.markDeliveryUsed(name)
		}
		st.markKeptBetween(name)
		if !atAppStart {
			st.markUsedAfterStart(name)
		}
		if trackStart {
			seq := st.windowUseSeq.Add(1)
			if !st.markWindowUsed(name, seq, false) && st.classifyOutside(staged) == models.OutsideCallCursor {
				st.markWindowUsed(name, seq, true)
			}
		}
		firstBetween := false
		if advanceGapOrder {
			firstBetween = st.markBetween(name)
		}
		st.spendMu.Unlock()
		return firstBetween
	}
}

// consumeBetween settles a consume of mk, one of the worker scope's, whose
// call was read with no test open (spendsBetween), through any door, once
// prepareOutside has run: served while mk is the staging's own, refused
// otherwise, as consumeOutside refuses. It is never spent: it is noted in
// outsideState.between, which orders the calls between tests' reads alone,
// and answers the next call outside every window again. first reports the
// first such consume of mk in the staging: the reads between tests hand it
// out after the rest from then on, so the caller moves the staging
// generations (bumpGapOrder).
func (m *MockManager) consumeBetween(mk *models.Mock) (verdict exactVerdict, first bool) {
	v, fb, fw := m.consumeBetweenIn(mk, false)
	return v, fb || fw
}

func (m *MockManager) consumeBetweenIn(mk *models.Mock, atAppStart bool) (verdict exactVerdict, firstBetween, firstWindow bool) {
	st := m.outsideNow()
	if st == nil {
		return exactRefused, false, false
	}
	staged := m.resolveOutsideStaged(st, mk)
	if staged == nil || staged.Kind != mk.Kind || !staged.Spec.ReqTimestampMock.Equal(mk.Spec.ReqTimestampMock) ||
		!staged.Spec.ResTimestampMock.Equal(mk.Spec.ResTimestampMock) {
		return exactRefused, false, false
	}
	series := m.exact.poolSeries.Load()
	trails := m.exact.poolTrails.Load()
	once := answersOnceIn(trails, series, mk.Name)
	deliv := !series.has(mk.Name) && (models.IsMessageDelivery(staged) || models.IsMessageDelivery(mk))
	st.spendMu.Lock()
	if outsideSpent(st, series, trails, mk.Name, true, false) {
		st.spendMu.Unlock()
		return exactRefused, false, false
	}
	if once {
		st.markTrailUsed(mk.Name)
	}
	if deliv {
		st.markDeliveryUsed(mk.Name)
	}
	firstBetween = st.markBetween(mk.Name)
	if !atAppStart {
		st.markUsedAfterStart(mk.Name)
	}
	if atAppStart && staged.Kind != models.HTTP && staged.Kind != models.DNS {
		seq := st.windowUseSeq.Add(1)
		if st.markWindowUsed(mk.Name, seq, false) {
			firstWindow = true
		} else if st.classifyOutside(staged) == models.OutsideCallCursor {
			st.markWindowUsed(mk.Name, seq, true)
			firstWindow = true
		}
	}
	st.spendMu.Unlock()
	return exactServed, firstBetween, firstWindow
}

// bumpBetween moves the revisions for a consume between tests of one of the
// worker scope's recordings of kind through a door that keeps it, and the
// staging generations too for its first in the staging (first,
// bumpGapOrder).
func (m *MockManager) bumpBetween(kind models.Kind, first bool) {
	if first {
		m.bumpGapOrder(kind)
		return
	}
	m.bumpConsumed(kind)
}

// consumedBetween reports whether name, one of the worker scope's, answered
// a call read with no test open in the staging epoch is
// (outsideState.between).
func (o *outsideAnswers) consumedBetween(name string, epoch uint64) bool {
	st := o.cur.Load()
	if st == nil || st.epoch != epoch || st.betweenN.Load() == 0 {
		return false
	}
	_, ok := st.between.Load(name)
	return ok
}

// anyBetween reports whether a call read with no test open consumed any of
// the worker scope's recordings in the staging epoch is.
func (o *outsideAnswers) anyBetween(epoch uint64) bool {
	st := o.cur.Load()
	return st != nil && st.epoch == epoch && st.betweenN.Load() > 0
}

func (o *outsideAnswers) consumedInWindow(name string, epoch uint64) bool {
	st := o.cur.Load()
	if st == nil || st.epoch != epoch || st.windowUsedN.Load() == 0 {
		return false
	}
	_, ok := st.windowUsed.Load(name)
	return ok
}

func (o *outsideAnswers) anyWindowUsed(epoch uint64) bool {
	st := o.cur.Load()
	return st != nil && st.epoch == epoch && st.windowUsedN.Load() > 0
}

func (o *outsideAnswers) consumedOutsidePool(name string, epoch uint64) bool {
	st := o.cur.Load()
	if st == nil || st.epoch != epoch {
		return false
	}
	if st.betweenN.Load() > 0 {
		if _, ok := st.between.Load(name); ok {
			return true
		}
	}
	if st.keptBetweenN.Load() > 0 {
		if _, ok := st.keptBetween.Load(name); ok {
			return true
		}
	}
	return false
}

func (o *outsideAnswers) anyOutsidePoolUsed(epoch uint64) bool {
	st := o.cur.Load()
	return st != nil && st.epoch == epoch && (st.betweenN.Load() > 0 || st.keptBetweenN.Load() > 0)
}

func (o *outsideAnswers) anyUsedOutsideForOrder(epoch uint64) bool {
	st := o.cur.Load()
	if st == nil || st.epoch != epoch {
		return false
	}
	return st.betweenN.Load() > 0 || st.keptBetweenN.Load() > 0 || st.windowUsedN.Load() > 0 || st.usedAfterStartN.Load() > 0 || st.spentN.Load() > 0
}

func (o *outsideAnswers) usedOutsideForOrder(name string, epoch uint64) bool {
	st := o.cur.Load()
	if st == nil || st.epoch != epoch || name == "" {
		return false
	}
	if st.keptBetweenN.Load() > 0 {
		if _, ok := st.keptBetween.Load(name); ok {
			return true
		}
	}
	if st.betweenN.Load() > 0 {
		if _, ok := st.between.Load(name); ok {
			return true
		}
	}
	if st.windowUsedN.Load() > 0 {
		if _, ok := st.windowUsed.Load(name); ok {
			return true
		}
	}
	if st.usedAfterStartN.Load() > 0 {
		if _, ok := st.usedAfterStart.Load(name); ok {
			return true
		}
	}
	_, spent := st.spent.Load(name)
	return spent
}

func (o *outsideAnswers) usedAfterStartForOrder(name string, epoch uint64) bool {
	st := o.cur.Load()
	if st == nil || st.epoch != epoch || name == "" || st.usedAfterStartN.Load() == 0 {
		return false
	}
	_, ok := st.usedAfterStart.Load(name)
	return ok
}

func (v *exactView) gapOrder(in []*models.Mock) []*models.Mock {
	return v.orderUsedLastWithCursorHint(in, v.atAppStart && v.startSchedule.Len() > 0, true)
}

func (v *exactView) outsidePoolOrder(in []*models.Mock) []*models.Mock {
	return v.orderUsedLastWithCursorHint(in, true, true)
}

func (st *outsideState) classifyOutside(mk *models.Mock) models.OutsideCallClass {
	if st == nil || mk == nil {
		return models.ClassifyOutsideCall(mk)
	}
	if mk.Kind == models.HTTP && mk.Spec.HTTPReq != nil {
		switch mk.Spec.HTTPReq.Method {
		case "GET", "HEAD", "OPTIONS":
			if !models.IsMessageDelivery(mk) {
				if _, isWrite := models.WriteKindOf(mk); !isWrite {
					return models.OutsideCallRead
				}
			}
		}
	}
	gen := models.MockRulesGeneration()
	c := st.classCache.Load()
	if c == nil || c.gen != gen {
		st.classMu.Lock()
		c = st.classCache.Load()
		if c == nil || c.gen != gen {
			c = &outsideClassCache{gen: gen}
			st.classCache.Store(c)
		}
		st.classMu.Unlock()
	}
	if v, ok := c.by.Load(mk); ok {
		return v.(models.OutsideCallClass)
	}
	cls := models.ClassifyOutsideCall(mk)
	c.by.Store(mk, cls)
	return cls
}

func (v *exactView) orderUsedLast(in []*models.Mock, includeKept bool) []*models.Mock {
	return v.orderUsedLastWithCursorHint(in, includeKept, true)
}

func (v *exactView) orderUsedLastWithCursorHint(in []*models.Mock, includeKept bool, mayHaveCursor bool) []*models.Mock {
	if len(in) < 2 || v.epoch == nil {
		return in
	}
	if v.atAppStart && v.startSchedule.Len() > 0 {
		hasPause0, hasLater, misordered := false, false, false
		for _, mk := range in {
			if v.isPostStartAtAppStart(mk) {
				hasLater = true
			} else {
				hasPause0 = true
				if hasLater {
					misordered = true
				}
			}
		}
		e := v.epoch.Load()
		hasUsed := false
		if v.outside != nil {
			if st := v.outside.cur.Load(); st != nil && st.epoch == e {
				if st.betweenN.Load() > 0 || (includeKept && st.keptBetweenN.Load() > 0) {
					hasUsed = true
				}
			}
		}
		if !hasUsed && v.installed.Epoch == e && (len(v.undatedClaimed) > 0 || len(v.poolOwnedClaimed) > 0) {
			hasUsed = true
		}
		// Fast O(1)-alloc return ONLY when nothing is used/claimed AND no
		// post-start exempt mock precedes a Pause-0 mock.
		if !hasUsed && !misordered {
			return in
		}
		if hasPause0 && hasLater {
			pause0 := make([]*models.Mock, 0, len(in))
			var later []*models.Mock
			for _, mk := range in {
				if v.isPostStartAtAppStart(mk) {
					later = append(later, mk)
				} else {
					pause0 = append(pause0, mk)
				}
			}
			p0 := v.orderUsedLastBand(pause0, includeKept, mayHaveCursor)
			l1 := v.orderUsedLastBand(later, includeKept, mayHaveCursor)
			out := make([]*models.Mock, 0, len(p0)+len(l1))
			out = append(out, p0...)
			out = append(out, l1...)
			return out
		}
		if !hasUsed {
			return in
		}
	}
	return v.orderUsedLastBand(in, includeKept, mayHaveCursor)
}

func (v *exactView) orderUsedLastBand(in []*models.Mock, includeKept bool, mayHaveCursor bool) []*models.Mock {
	if len(in) < 2 || v.epoch == nil {
		return in
	}
	e := v.epoch.Load()
	var st *outsideState
	if v.outside != nil {
		if cur := v.outside.cur.Load(); cur != nil && cur.epoch == e {
			st = cur
		}
	}
	inTest := v.test != ""
	var hasBetween, hasKept bool
	var claimed map[string]struct{}
	var poolClaimed map[string]struct{}
	if inTest {
		if st == nil || st.windowUsedN.Load() == 0 {
			return in
		}
	} else {
		if st != nil {
			hasBetween = st.betweenN.Load() > 0
			if includeKept {
				hasKept = st.keptBetweenN.Load() > 0
			}
		}
		if v.installed.Epoch == e {
			if len(v.undatedClaimed) > 0 {
				claimed = v.undatedClaimed
			}
			if len(v.poolOwnedClaimed) > 0 {
				poolClaimed = v.poolOwnedClaimed
			}
		}
		if !hasBetween && !hasKept && len(claimed) == 0 && len(poolClaimed) == 0 {
			return in
		}
	}
	var workerOrder map[string]int
	var workerLimit int
	if v.bg != nil && v.workerSrc != nil && v.workerSrc.limit > 0 && v.workerSrc.store != nil {
		v.workerSrc.store.mu.RLock()
		defer v.workerSrc.store.mu.RUnlock()
		workerOrder = v.workerSrc.store.order
		workerLimit = v.workerSrc.limit
	}
	earlier := func(a, b *models.Mock) bool {
		if workerLimit > 0 {
			oa, okA := workerOrder[a.Name]
			ob, okB := workerOrder[b.Name]
			if okA && okB && oa < workerLimit && ob < workerLimit && oa != ob {
				return oa < ob
			}
		}
		ta, tb := a.Spec.ReqTimestampMock, b.Spec.ReqTimestampMock
		if !ta.Equal(tb) {
			return ta.Before(tb)
		}
		return a.TestModeInfo.SortOrder < b.TestModeInfo.SortOrder
	}
	type cursorEntry struct {
		mk         *models.Mock
		inThisTest bool
		seq        uint64
	}
	var rest []*models.Mock
	var usedWrites []*models.Mock
	var usedCursors []cursorEntry
	var usedNonWrites []*models.Mock
	var usedNames map[string]struct{}
	var betweenNames map[string]struct{}
	var keptBetweenNames map[string]struct{}
	usedCapHint := 0
	holdUsedRLock := false
	if inTest {
		st.usedMu.RLock()
		holdUsedRLock = true
		usedNames = st.usedNames
		usedCapHint = int(st.windowUsedN.Load())
	} else if hasBetween || hasKept {
		st.usedMu.RLock()
		holdUsedRLock = true
		if hasBetween {
			betweenNames = st.betweenNames
		}
		if hasKept {
			keptBetweenNames = st.keptBetweenNames
		}
	}
	for idx, mk := range in {
		used := false
		unusedCursor := false
		if mk != nil {
			if inTest {
				if _, own := v.index[mk.Name]; !own {
					if _, ok := usedNames[mk.Name]; ok {
						used = true
					} else if mayHaveCursor && models.MayBeOutsideCursor(mk) &&
						st.classifyOutside(mk) == models.OutsideCallCursor {
						unusedCursor = true
					}
				}
			} else {
				if len(betweenNames) > 0 {
					_, used = betweenNames[mk.Name]
				}
				if !used && len(keptBetweenNames) > 0 {
					_, used = keptBetweenNames[mk.Name]
				}
				if !used && len(claimed) > 0 {
					_, used = claimed[mk.Name]
				}
				if !used && len(poolClaimed) > 0 {
					_, used = poolClaimed[mk.Name]
				}
			}
		}
		if unusedCursor {
			if rest == nil {
				rest = make([]*models.Mock, idx, len(in))
				copy(rest, in[:idx])
			}
			usedCursors = append(usedCursors, cursorEntry{mk: mk})
			continue
		}
		if used {
			if rest == nil {
				rest = make([]*models.Mock, idx, len(in))
				copy(rest, in[:idx])
			}
			if inTest {
				switch st.classifyOutside(mk) {
				case models.OutsideCallWrite:
					if usedWrites == nil {
						capW := len(in) - idx
						if capW > 64 {
							capW = 64
						}
						usedWrites = make([]*models.Mock, 0, capW)
					}
					usedWrites = append(usedWrites, mk)
				case models.OutsideCallCursor:
					var ce cursorEntry
					ce.mk = mk
					if val, ok := v.cursorUsed.Load(mk.Name); ok {
						ce.inThisTest = true
						ce.seq, _ = val.(uint64)
					}
					usedCursors = append(usedCursors, ce)
				default:
					if usedNonWrites == nil {
						capNW := usedCapHint
						if capNW <= 0 || capNW > len(in)-idx {
							capNW = len(in) - idx
						}
						usedNonWrites = make([]*models.Mock, 0, capNW)
					}
					usedNonWrites = append(usedNonWrites, mk)
				}
			} else {
				if usedNonWrites == nil {
					usedNonWrites = make([]*models.Mock, 0, len(in)-idx)
				}
				usedNonWrites = append(usedNonWrites, mk)
			}
			continue
		}
		if rest != nil {
			rest = append(rest, mk)
		}
	}
	if holdUsedRLock {
		st.usedMu.RUnlock()
	}
	if rest == nil {
		return in
	}
	if len(usedCursors) > 0 {
		// Cursor continuations (e.g. MongoDB getMore) offer pages not yet
		// consumed in this test first (in recorded order), followed by pages
		// already consumed in this test oldest-last-used first, so a partial
		// chain in an earlier test never truncates the next test's chain and
		// repeated reloads within one test drain [page 2, page 3, ...] in order.
		sort.SliceStable(usedCursors, func(i, j int) bool {
			if usedCursors[i].inThisTest != usedCursors[j].inThisTest {
				return !usedCursors[i].inThisTest
			}
			if usedCursors[i].inThisTest && usedCursors[i].seq != usedCursors[j].seq {
				return usedCursors[i].seq < usedCursors[j].seq
			}
			return earlier(usedCursors[i].mk, usedCursors[j].mk)
		})
		for _, c := range usedCursors {
			rest = append(rest, c.mk)
		}
	}
	if len(usedWrites) > 0 {
		writesSorted := true
		for i := 1; i < len(usedWrites); i++ {
			if earlier(usedWrites[i], usedWrites[i-1]) {
				writesSorted = false
				break
			}
		}
		if !writesSorted {
			sort.SliceStable(usedWrites, func(i, j int) bool { return earlier(usedWrites[i], usedWrites[j]) })
		}
		models.VisitOutsideOrder(len(usedWrites), func(int) bool { return true }, true, false, func(i int) bool {
			rest = append(rest, usedWrites[i])
			return false
		})
	}
	if len(usedNonWrites) > 0 {
		// Reads and unknown-class outside calls are never spent per test, so
		// placing used non-writes latest-first ensures every call shape picks
		// and repeats its last recording (rN) without walking in falling order.
		ascSorted := true
		for i := 1; i < len(usedNonWrites); i++ {
			if earlier(usedNonWrites[i], usedNonWrites[i-1]) {
				ascSorted = false
				break
			}
		}
		if ascSorted {
			for i := len(usedNonWrites) - 1; i >= 0; i-- {
				rest = append(rest, usedNonWrites[i])
			}
		} else {
			sort.SliceStable(usedNonWrites, func(i, j int) bool { return earlier(usedNonWrites[j], usedNonWrites[i]) })
			rest = append(rest, usedNonWrites...)
		}
	}
	return rest
}

// outsideWindowOutcome classifies how a start-up or worker recording settles
// when consumed inside a test window.
type outsideWindowOutcome uint8

const (
	outsideWindowRefused outsideWindowOutcome = iota
	// outsideWindowStaging spent the recording staging-wide (message delivery,
	// answersOnce trail/once series, declared pool series, or skipped read).
	outsideWindowStaging
	// outsideWindowPerTest spent the recording once for the open test's view
	// (start-up/worker write or non-read, e.g. POST token refresh).
	outsideWindowPerTest
	// outsideWindowRead served a read-only start-up/worker recording without
	// spending it, so repeated equal reads in the same test and later tests
	// continue to answer.
	outsideWindowRead
)

// isOutsideReadMock reports whether a start-up or worker recording mk is
// recognized as a read-only call (delegating to models.ClassifyOutsideCall).
func isOutsideReadMock(mk *models.Mock) bool {
	return models.ClassifyOutsideCall(mk) == models.OutsideCallRead
}

// isGraphQLReadBody reports whether an HTTP POST body is a single GraphQL
// query document (delegating to models.IsGraphQLReadBody).
func isGraphQLReadBody(body string) bool {
	return models.IsGraphQLReadBody(body)
}

func (m *MockManager) noteOutsideUnknownReuse(st *outsideState, mk *models.Mock) {
	if st == nil || mk == nil {
		return
	}
	key := string(mk.Kind) + "\x00" + mk.Name
	if _, already := st.unknownNoticed.LoadOrStore(key, true); already {
		return
	}
	if m.logger != nil {
		m.logger.Warn("start-up or worker recording has unknown read/write class; repeating its last answer inside test without refusing",
			zap.String("kind", string(mk.Kind)),
			zap.String("mock", mk.Name))
	}
}

// consumeOutsideInWindow settles an in-test consume of a start-up or worker
// recording mk against target (the test view in which the call was read).
// Message deliveries, answersOnce recordings, declared pool series, and
// skipped-test reads stay staging-wide via consumeOutsideOpt; known reads
// answer repeatedly without spending; recordings whose read/write class is
// unknown answer repeatedly with one notice and are never refused; known
// writes spend once per test in target.spent so N recordings give at most N
// answers in one test and the next equal write is refused.
func (m *MockManager) consumeOutsideInWindow(target *exactView, mk *models.Mock, worker, allowReadReuse bool) (outsideWindowOutcome, *models.Mock, bool) {
	if target == nil || mk == nil {
		return outsideWindowRefused, nil, false
	}
	st := m.outsideNow()
	if st == nil {
		return outsideWindowRefused, nil, false
	}
	staged := m.resolveOutsideStaged(st, mk)
	if staged == nil || staged.Kind != mk.Kind || !staged.Spec.ReqTimestampMock.Equal(mk.Spec.ReqTimestampMock) ||
		!staged.Spec.ResTimestampMock.Equal(mk.Spec.ResTimestampMock) {
		return outsideWindowRefused, nil, false
	}
	series := m.exact.poolSeries.Load()
	trails := m.exact.poolTrails.Load()
	once := answersOnceIn(trails, series, mk.Name)
	deliv := !series.has(mk.Name) && (models.IsMessageDelivery(staged) || models.IsMessageDelivery(mk))
	if once || deliv || (worker && (series.has(mk.Name) || target.isSkippedRead(mk.Name))) {
		if m.consumeOutsideOpt(mk, worker, restoreDoorNone) != exactServed {
			return outsideWindowRefused, nil, false
		}
		return outsideWindowStaging, staged, false
	}
	if outsideSpent(st, series, trails, mk.Name, true, true) {
		return outsideWindowRefused, nil, false
	}
	// HTTP and DNS walk start-up/worker recordings by cursor (or do not use
	// list order), so never track them in st.windowUsed or bump generations.
	trackOrder := staged.Kind != models.HTTP && staged.Kind != models.DNS
	if allowReadReuse {
		switch st.classifyOutside(staged) {
		case models.OutsideCallRead:
			firstWindowUse := false
			if trackOrder {
				seq := st.windowUseSeq.Add(1)
				firstWindowUse = st.markWindowUsed(mk.Name, seq, false)
			}
			return outsideWindowRead, staged, firstWindowUse
		case models.OutsideCallCursor:
			movedOrder := false
			if trackOrder {
				seq := st.windowUseSeq.Add(1)
				st.markWindowUsed(mk.Name, seq, true)
				target.mutating.Add(1)
				target.cursorUsed.Store(mk.Name, seq)
				target.cursorRev.Add(1)
				target.mutating.Add(-1)
				movedOrder = true
			}
			return outsideWindowRead, staged, movedOrder
		case models.OutsideCallUnknown:
			firstWindowUse := false
			if trackOrder {
				seq := st.windowUseSeq.Add(1)
				firstWindowUse = st.markWindowUsed(mk.Name, seq, false)
			}
			if _, dup := target.unknownSeen.LoadOrStore(mk.Name, true); dup {
				m.noteOutsideUnknownReuse(st, staged)
			}
			return outsideWindowRead, staged, firstWindowUse
		}
	}
	if !target.markSpent(mk.Name) {
		return outsideWindowRefused, nil, false
	}
	firstWindowUse := false
	if trackOrder {
		seq := st.windowUseSeq.Add(1)
		firstWindowUse = st.markWindowUsed(mk.Name, seq, false)
	}
	return outsideWindowPerTest, staged, firstWindowUse
}

// spendsInTests reports whether a consume of mk settled in v belongs to the
// worker scope inside a test window (windowed: its call was read in a test's
// view, roundGuard.windowed), excluding reusable curated/rule worker mocks
// (isReusableWorkerMock) and protocol-phase recordings. Outside every test
// the worker scope answers again (spendsBetween, consumeBetween). Inside a
// test window, consumeOutsideInWindow keeps deliveries, answersOnce, pool
// series, and skipped reads staging-wide, serves read-only recordings
// repeatedly, and spends writes/non-reads once per test view.
func (v *exactView) spendsInTests(mk *models.Mock, windowed bool) bool {
	return windowed && v.isWorker(mk.Name) && !v.isReusableWorkerMock(mk) && !mk.IsProtocolPhase()
}

// reusableInTests reports whether a consume of mk settled in v is an eligible
// reusable worker recording (read-only curated-background or non-delivery
// record.workerMocks via ServeExactWorkerReusableRules) answering inside a
// test window: it records consumption without spending mk for other test
// windows or deleting it from its tier.
func (v *exactView) reusableInTests(mk *models.Mock, windowed bool) bool {
	return windowed && v.isReusableWorkerMock(mk) && !mk.IsProtocolPhase()
}

// spendsBetween reports whether a consume of mk settled in v is one of the
// calls' between tests of the worker scope: mk is one of the worker scope's,
// not protocol-phase, and its call was read with no test open, whatever view
// is in force as it settles (roundGuard.windowed). Such a consume spends
// nothing (consumeBetween): it orders the gap's next reads alone.
func (v *exactView) spendsBetween(mk *models.Mock, windowed bool) bool {
	return !windowed && v.isWorker(mk.Name) && !mk.IsProtocolPhase()
}

// exactView returns the view exact serving shows, nil when it is off.
func (m *MockManager) exactView() *exactView { return m.exact.view.Load() }

// SetExactMatching arms or clears exact request matching on this manager
// without installing an exact view, and returns the previous flag state.
func (m *MockManager) SetExactMatching(on bool) bool {
	m.exact.piiMaskedServed.Store(false)
	m.exact.deliveredFakes.Store(nil)
	m.clearAllWorkerPIIRelaxed()
	prev := m.exact.matching.Swap(on)
	if prev != on {
		m.bumpOutsidePoolRevision()
	}
	return prev
}

// SetScopedSuite marks whether the current replay session uses per-test SDK
// scoping (SetMappedUniverse / SetScopeMocks), controlling OutsideTestPool
// when ExactMatching is armed without an exact view.
func (m *MockManager) SetScopedSuite(on bool) bool {
	prev := m.exact.scopedSuite.Swap(on)
	if prev != on {
		m.bumpOutsidePoolRevision()
	}
	return prev
}

// IsScopedSuite implements integrations.ScopedSuiteReader, reporting whether
// this manager is running an SDK-scoped mock-replay suite.
func (m *MockManager) IsScopedSuite() bool {
	return m != nil && m.exact.scopedSuite.Load()
}

var _ integrations.ScopedSuiteReader = (*MockManager)(nil)

// ExactMatchingSuppressed always reports false: serving a masked dependency
// answer never disables exact request matching.
func (m *MockManager) ExactMatchingSuppressed() bool {
	return false
}

// ExactMatchingArmed reports whether the manager enforces exact request
// matching (either via an installed exact view or via SetExactMatching).
// Serving a masked dependency answer never disables exact matching.
func (m *MockManager) ExactMatchingArmed() bool {
	return m.exactView() != nil || m.exact.matching.Load()
}

// DeliveredPIIMaskedFakes implements integrations.DeliveredFakesReader,
// returning the bounded set of fake personal-data values delivered to the
// currently open test (or nil when none were delivered).
func (m *MockManager) DeliveredPIIMaskedFakes() *mocknoise.DeliveredFakes {
	if m == nil {
		return nil
	}
	if v := m.exactView(); v != nil {
		if v.test == "" {
			return nil
		}
		return v.deliveredFakes.Load()
	}
	return m.exact.deliveredFakes.Load()
}

var _ integrations.DeliveredFakesReader = (*MockManager)(nil)

// ExactServing reports whether an exact view is currently installed on this
// manager (ServeExactPool/ServeExactTest). A parser that keeps an index across
// reads reads it at each dispatch: exact serving can begin after a connection
// opened.
func (m *MockManager) ExactServing() bool { return m.exactView() != nil }

// SetMockReplaySession marks whether the active session on this manager is
// `keploy mock replay`, returning the previous flag state.
func (m *MockManager) SetMockReplaySession(on bool) bool {
	if m == nil {
		return false
	}
	return m.exact.mockReplay.Swap(on)
}

// MockReplaySession implements integrations.MockReplaySessionReader.
func (m *MockManager) MockReplaySession() bool {
	return m != nil && m.exact.mockReplay.Load()
}

// MappedToOtherTest implements integrations.MappedOwnerReader: reports whether
// the active test set's mapping file explicitly assigns mockName to a test
// other than the currently open test.
func (m *MockManager) MappedToOtherTest(mockName string) bool {
	if m == nil || mockName == "" {
		return false
	}
	return m.mappedToOtherTestInView(m.activeReadView(), mockName)
}

func (m *MockManager) mappedToOtherTestInView(v *exactView, mockName string) bool {
	if m == nil || mockName == "" {
		return false
	}
	if v != nil {
		if v.isWorker(mockName) {
			return false
		}
	}
	cfg := m.coldCache.cfg.Load()
	if m.isColdCacheWorkerName(cfg, mockName) {
		return false
	}
	var openTest string
	if v != nil && v.test != "" {
		openTest = v.test
		// Directly owned by the open test (not a shared Concurrent candidate).
		if pos, ok := v.index[mockName]; ok && (pos >= len(v.cand) || !v.cand[pos]) {
			return false
		}
	} else if v == nil {
		// In keploy mock replay SetScopeMocks + SetScopeOpenTest mode,
		// exactView is nil while mapping-file ownership is staged via
		// SetColdCacheOwners / SetPoolTests. Resolve the open test and
		// directly owned set so the owning test's own recordings stay allowed.
		var scopeOwned map[string]struct{}
		openTest, scopeOwned = m.scopeColdCacheIdentity(cfg)
		if _, own := scopeOwned[mockName]; own {
			return false
		}
	}
	// Outside any open test (app start, between tests, pre-send, or after a
	// test closed): outside-test rules decide, never mapping ownership.
	if openTest == "" {
		return false
	}
	// When the active staging explicitly marked ownership as window-derived
	// (no mappings.yaml), do not treat recordings as file-mapped.
	if cfg != nil && cfg.ownersPresent && !cfg.fromMappingFile {
		return false
	}
	ownerInSet := func(owner string) bool {
		if cfg != nil && len(cfg.orderSlot) > 0 {
			_, ok := cfg.orderSlot[owner]
			return ok
		}
		return true
	}
	// Multi-owner mapping table (keploy mock replay SetPoolTests) takes
	// precedence over single-owner coldCache.cfg so recordings shared by
	// multiple tests in the file remain owned by each listed test.
	if pt := m.exact.poolTests.Load(); pt != nil && len(pt.of) > 0 {
		if owners := pt.of[mockName]; len(owners) > 0 {
			otherInSet := false
			for _, owner := range owners {
				if owner == openTest {
					return false
				}
				if ownerInSet(owner) {
					otherInSet = true
				}
			}
			return otherInSet
		}
	}
	if cfg != nil && cfg.ownersPresent && cfg.fromMappingFile {
		if owner, _, ok := cfg.ownerOf(mockName); ok && owner != "" {
			if owner == openTest {
				return false
			}
			return ownerInSet(owner)
		}
	}
	return false
}

var (
	_ integrations.ExactServingReader            = (*MockManager)(nil)
	_ integrations.ExactMatchingReader           = (*MockManager)(nil)
	_ integrations.ExactMatchingSuppressedReader = (*MockManager)(nil)
	_ integrations.MockReplaySessionReader       = (*MockManager)(nil)
	_ integrations.MappedOwnerReader             = (*MockManager)(nil)
)

// unscopedRelaxMode controls PII-masked relaxation when exactView() == nil.
type unscopedRelaxMode uint8

const (
	relaxModeDefault unscopedRelaxMode = iota // bare MockManager: relax when matching && !isOutsideTestUnscoped(false)
	relaxModeWorker                           // parallel worker inside open test: flag PIIMaskedRelaxed without flipping manager-wide piiMaskedServed
	relaxModeOutside                          // parallel worker outside test: never relax
)

// exactMatchingBaseArmed reports whether exact matching is armed on this
// manager, ignoring manager-wide piiMaskedServed suppression so a scoped
// parallel worker can evaluate its own per-worker relaxation independently.
func (m *MockManager) exactMatchingBaseArmed() bool {
	return m != nil && (m.exactView() != nil || m.exact.matching.Load())
}

func (m *MockManager) isPIIMaskedName(mk *models.Mock) bool {
	return m.isPIIMaskedAnswer(nil, mk)
}

const maxWorkerPIIRelaxedEntries = 4096

func (m *MockManager) recordDeliveredFakesOnView(v *exactView, mocks ...*models.Mock) {
	if v == nil || v.test == "" {
		return
	}
	var df *mocknoise.DeliveredFakes
	for _, mk := range mocks {
		entry, ok := m.resolvePIIMaskedEntry(v, mk)
		if !ok {
			continue
		}
		if df == nil {
			df = v.deliveredFakes.Load()
			if df == nil {
				cand := mocknoise.NewDeliveredFakes()
				if v.deliveredFakes.CompareAndSwap(nil, cand) {
					df = cand
				} else {
					df = v.deliveredFakes.Load()
				}
			}
		}
		df.AddEntry(entry)
	}
}

func (m *MockManager) recordDeliveredFakesOnManager(mocks ...*models.Mock) {
	if m == nil {
		return
	}
	var df *mocknoise.DeliveredFakes
	for _, mk := range mocks {
		entry, ok := m.resolvePIIMaskedEntry(nil, mk)
		if !ok {
			continue
		}
		if df == nil {
			df = m.exact.deliveredFakes.Load()
			if df == nil {
				cand := mocknoise.NewDeliveredFakes()
				if m.exact.deliveredFakes.CompareAndSwap(nil, cand) {
					df = cand
				} else {
					df = m.exact.deliveredFakes.Load()
				}
			}
		}
		df.AddEntry(entry)
	}
}

func (m *MockManager) recordWorkerDeliveredFakes(scope string, mocks ...*models.Mock) {
	if m == nil || scope == "" || !m.exact.matching.Load() {
		return
	}
	var entries []mocknoise.DeliveredFakeEntry
	for _, mk := range mocks {
		if ent, ok := m.resolvePIIMaskedEntry(nil, mk); ok {
			entries = append(entries, ent)
		}
	}
	if len(entries) == 0 {
		return
	}
	m.exact.workerPIIRelaxedMu.Lock()
	if m.exact.workerPIIRelaxed == nil {
		m.exact.workerPIIRelaxed = make(map[string]*mocknoise.DeliveredFakes)
	}
	df, exists := m.exact.workerPIIRelaxed[scope]
	if !exists {
		if len(m.exact.workerPIIRelaxedRing) >= maxWorkerPIIRelaxedEntries*2 {
			dst := 0
			for _, s := range m.exact.workerPIIRelaxedRing[m.exact.workerPIIRelaxedHead:] {
				if _, live := m.exact.workerPIIRelaxed[s]; live {
					m.exact.workerPIIRelaxedRing[dst] = s
					dst++
				}
			}
			clear(m.exact.workerPIIRelaxedRing[dst:])
			m.exact.workerPIIRelaxedRing = m.exact.workerPIIRelaxedRing[:dst]
			m.exact.workerPIIRelaxedHead = 0
		}
		for m.exact.workerPIIRelaxedHead < len(m.exact.workerPIIRelaxedRing) {
			oldest := m.exact.workerPIIRelaxedRing[m.exact.workerPIIRelaxedHead]
			if _, live := m.exact.workerPIIRelaxed[oldest]; live && len(m.exact.workerPIIRelaxed) < maxWorkerPIIRelaxedEntries {
				break
			}
			m.exact.workerPIIRelaxedRing[m.exact.workerPIIRelaxedHead] = ""
			m.exact.workerPIIRelaxedHead++
			delete(m.exact.workerPIIRelaxed, oldest)
		}
		if m.exact.workerPIIRelaxedHead > 0 && m.exact.workerPIIRelaxedHead*2 >= len(m.exact.workerPIIRelaxedRing) {
			remaining := copy(m.exact.workerPIIRelaxedRing, m.exact.workerPIIRelaxedRing[m.exact.workerPIIRelaxedHead:])
			clear(m.exact.workerPIIRelaxedRing[remaining:])
			m.exact.workerPIIRelaxedRing = m.exact.workerPIIRelaxedRing[:remaining]
			m.exact.workerPIIRelaxedHead = 0
		}
		df = mocknoise.NewDeliveredFakes()
		m.exact.workerPIIRelaxed[scope] = df
		m.exact.workerPIIRelaxedRing = append(m.exact.workerPIIRelaxedRing, scope)
		m.exact.workerPIIRelaxedCount.Store(int32(len(m.exact.workerPIIRelaxed)))
	}
	m.exact.workerPIIRelaxedMu.Unlock()
	for _, ent := range entries {
		df.AddEntry(ent)
	}
}

func (m *MockManager) workerDeliveredFakesFor(scope string) *mocknoise.DeliveredFakes {
	if m == nil || scope == "" || m.exact.workerPIIRelaxedCount.Load() == 0 {
		return nil
	}
	m.exact.workerPIIRelaxedMu.RLock()
	df := m.exact.workerPIIRelaxed[scope]
	m.exact.workerPIIRelaxedMu.RUnlock()
	return df
}

func (m *MockManager) clearWorkerPIIRelaxed(scope string) {
	if m == nil || scope == "" || m.exact.workerPIIRelaxedCount.Load() == 0 {
		return
	}
	m.exact.workerPIIRelaxedMu.Lock()
	delete(m.exact.workerPIIRelaxed, scope)
	m.exact.workerPIIRelaxedCount.Store(int32(len(m.exact.workerPIIRelaxed)))
	m.exact.workerPIIRelaxedMu.Unlock()
}

func (m *MockManager) clearAllWorkerPIIRelaxed() {
	if m == nil || m.exact.workerPIIRelaxedCount.Load() == 0 {
		return
	}
	m.exact.workerPIIRelaxedMu.Lock()
	m.exact.workerPIIRelaxed = nil
	m.exact.workerPIIRelaxedRing = nil
	m.exact.workerPIIRelaxedHead = 0
	m.exact.workerPIIRelaxedCount.Store(0)
	m.exact.workerPIIRelaxedMu.Unlock()
}

// relaxationTarget returns the open-test view that should be relaxed when a
// non-owned mock settles against v under guard g. When g records the view in
// which the call was read (g.readIn), relaxation targets that view rather than
// a later test view that opened before the call settled; a pool view
// (test == "") returns nil so outside-test calls never relax an open test.
func relaxationTarget(v *exactView, g *roundGuard) *exactView {
	target := v
	if g != nil && g.readIn != nil {
		target = g.readIn
	}
	if target == nil || target.test == "" {
		return nil
	}
	return target
}

func piiRelaxedTestName(relaxed bool, target *exactView) string {
	if !relaxed || target == nil {
		return ""
	}
	return target.test
}

func piiRelaxedTestIf(relaxed bool, test string) string {
	if !relaxed {
		return ""
	}
	return test
}

func piiRelaxedTestsOf(test string) []string {
	if test == "" {
		return nil
	}
	return []string{test}
}

func unionTestNames(existing, added []string) []string {
	if len(added) == 0 {
		return existing
	}
	out := make([]string, len(existing), len(existing)+len(added))
	copy(out, existing)
	for _, name := range added {
		if name == "" || slices.Contains(out, name) {
			continue
		}
		out = append(out, name)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// isOutsideTestForPIIRelax is the single funnel deciding whether an unscoped
// consume (exactView == nil, relaxModeDefault) occurs outside any open test.
// It delegates directly to isOutsideTestUnscoped(false) so suite-scoped
// outside-test calls and closed-window default-mode keploy test gaps share
// one predicate while keeping non-SDK `keploy mock replay` able to relax.
func (m *MockManager) isOutsideTestForPIIRelax() bool {
	return m.isOutsideTestUnscoped(false)
}

// resolvePIIMaskedEntry returns the extracted lightweight DeliveredFakeEntry
// for mk (or its staged entry in v or m's published tiers, in case a parser
// passes a metadata-stripped Mock by name), plus whether mk is a PII-masked
// answer. O(1) lock-free, retaining zero *models.Mock pointers.
func (m *MockManager) resolvePIIMaskedEntry(v *exactView, mk *models.Mock) (mocknoise.DeliveredFakeEntry, bool) {
	if models.MockHasPIIMaskedValues(mk) {
		entry, ok := mocknoise.ExtractAnswerFakeLiterals(mk)
		if ok && len(entry.Literals) > 0 {
			return entry, true
		}
		if mk.Name != "" {
			if staged, found := m.lookupStagedPIIMaskedEntry(v, mk.Name); found {
				if len(staged.Literals) > 0 || staged.Legacy {
					return staged, true
				}
			}
		}
		return entry, ok
	}
	if mk == nil || mk.Name == "" {
		return mocknoise.DeliveredFakeEntry{}, false
	}
	return m.lookupStagedPIIMaskedEntry(v, mk.Name)
}

func (m *MockManager) lookupStagedPIIMaskedEntry(v *exactView, name string) (mocknoise.DeliveredFakeEntry, bool) {
	if name == "" {
		return mocknoise.DeliveredFakeEntry{}, false
	}
	if v != nil {
		if i, ok := v.index[name]; ok && models.MockHasPIIMaskedValues(v.owned[i]) {
			if entry, okEntry := mocknoise.ExtractAnswerFakeLiterals(v.owned[i]); okEntry {
				return entry, true
			}
			return mocknoise.DeliveredFakeEntry{}, false
		}
	}
	if m != nil {
		if entries := m.exact.piiMaskedFiltered.Load(); entries != nil {
			if found, ok := (*entries)[name]; ok {
				return found, true
			}
		}
		if entries := m.exact.piiMaskedUnfiltered.Load(); entries != nil {
			if found, ok := (*entries)[name]; ok {
				return found, true
			}
		}
		if entries := m.exact.piiMaskedStartup.Load(); entries != nil {
			if found, ok := (*entries)[name]; ok {
				return found, true
			}
		}
		if entries := m.exact.piiMaskedReadThrough.Load(); entries != nil {
			if found, ok := (*entries)[name]; ok {
				return found, true
			}
		}
		if entries := m.exact.piiMaskedCarry.Load(); entries != nil {
			if found, ok := (*entries)[name]; ok {
				return found, true
			}
		}
	}
	return mocknoise.DeliveredFakeEntry{}, false
}

// isPIIMaskedAnswer reports whether the served mock mk (or its staged entry in
// v or m's published tiers, in case a parser passes a metadata-stripped Mock
// by name) carries PII-masked personal-data values in its answer. O(1) lock-free.
func (m *MockManager) isPIIMaskedAnswer(v *exactView, mk *models.Mock) bool {
	if models.MockHasPIIMaskedValues(mk) {
		_, ok := mocknoise.ExtractAnswerFakeLiterals(mk)
		return ok
	}
	if mk == nil || mk.Name == "" {
		return false
	}
	_, ok := m.lookupStagedPIIMaskedEntry(v, mk.Name)
	return ok
}

// MarkCallRound is, under exact serving, the call's round as it is now
// (integrations.StagedFinder): the staging and the view in force, read
// together under the round lock, in O(1). The view is kept, never copied: a
// view is not changed once installed, and tells its own by name later, for
// a miss's lookup, and whether it is a staging's (exactView.staging), for
// the miss to say so (integrations.StampMark), a test's (exactView.test),
// for the miss to be filed in it, and one of a set served by proven routing
// (exactView.bg). The zero CallRound without exact serving.
//
// Marked where the store no longer shows the view of the test the learn
// tracker still has open (roundState.endedLocked: its pool view, or another
// test's, installed before the tracker ended the test), the call may be that
// test's late one: the recordings that test's view held are held as the
// call's own too, as a round snapshot's CallRound holds them, so no lookup
// names one as made elsewhere (record's judging would bake a test's own
// recording into the worker scope), nor pairs the call with one as another
// test's. Marked where the tracker began a test whose view the store has not
// installed (integrations.RoundSnapshot.TrackerAhead), every recording is
// held: nothing tells which are that test's own. Marked where the tracker
// began a test set the store has not staged
// (integrations.RoundSnapshot.SetUnstaged), the mark is a staging's, outside
// every test, holding every recording.
//
// The mark carries the round's generation and boundary count, read under the
// round lock with the staging and the view (integrations.CallRound.Round): a
// learn step whose first read of the round comes after the mark tells from
// it whether the round moved between the two
// (integrations.CallRound.MovedSince), a test's end or the next one's
// begin, which no epoch tells.
func (m *MockManager) MarkCallRound() integrations.CallRound {
	markedAt := time.Now()
	r := &m.exact.round
	r.mu.Lock()
	v := m.exact.view.Load()
	preSend := v != nil && v.isBeforeReqSent(markedAt)
	if preSend {
		v = v.preSendPool
	}
	fired := m.exact.fired.Load()
	at := integrations.RoundAt{Epoch: m.stagingEpoch.Load(), Gen: r.gen, Bounds: r.bounds}
	reads := m.windowReads.Load()
	var ended *exactView
	ahead, unstaged := false, false
	if v != nil && r.learn.routed && !preSend {
		ended = r.endedLocked(v, r.learn.number, r.learn.open)
		l := integrations.LearnRead{Bound: true, Number: r.learn.number, Open: r.learn.open, SetAhead: r.learn.set != r.stagedSet}
		phase, _, _ := m.phaseLocked(v, l)
		s := integrations.RoundSnapshot{Phase: phase, Learn: l, Ended: endedName(ended)}
		ahead, unstaged = s.TrackerAhead(), s.SetUnstaged()
		// Second half of "between tests": when keploy test opened the next
		// test's capture window via BeginAwaiting while the store still shows
		// its pool view (v.test == "") and the test's request has not gone out
		// yet, calls arriving before ServeExactTestPreSend stay "between tests"
		// (pinned to v, not TrackerAhead). Non-awaiting Begin() keeps
		// ahead=true so the read-twice race cure stays intact, and once
		// ServeExactTest / ReleaseExactTest installs the opening test's view,
		// post-release calls read v.test != "" as in-test.
		if ahead && v.test == "" && r.learn.fromAwaiting && !unstaged && ended == nil {
			ahead = false
		}
	}
	r.mu.Unlock()
	if f := m.exact.onMarked; f != nil {
		f()
	}
	if v == nil {
		return integrations.CallRound{}
	}
	if unstaged {
		// The tracker began a test set the store has not staged
		// (integrations.RoundSnapshot.SetUnstaged): the call the staging
		// note describes, outside every test, its miss naming none made
		// elsewhere.
		return v.inVariableScope(integrations.NewCallRound(at.Epoch, nil).HoldingEvery().ReadAt(at).InStaging(true).InView(false, v.bg != nil).WithSequence(m.sequenceViewOf(v)).AfterReads(reads).WithAt(markedAt))
	}
	held := v.holds
	if ended != nil {
		held = func(name string) bool { return v.holds(name) || ended.holds(name) }
	}
	c := v.inVariableScope(integrations.NewCallRound(at.Epoch, held).ReadAt(at).InStaging(v.staging).InView(v.test != "", v.bg != nil).WithSequence(m.sequenceViewOf(v)).AfterReads(reads).WithAt(markedAt))
	if ahead {
		// The tracker began a test whose view the store has not
		// installed (integrations.RoundSnapshot.TrackerAhead): nothing
		// tells which recordings are that test's own, so every one is
		// held, and the call's miss names none made elsewhere. Nor does
		// it name the test whose view is in force: the call is the pool's
		// or the tracker's test's, never that one's, so a test's end
		// charges its miss by the view it was read in (fails closed).
		return c.HoldingEvery().WithTrackerAhead(true)
	}
	return c.OfTest(v.test).WithTrackerAhead(false).WithBeforeFirstTest((!fired || v.atAppStart) && v.test == "")
}

// inVariableScope is c, a mark made in v, in the variable scope v was
// stamped with (exactView.scope); c unchanged for a view not stamped, whose
// mark reads the scope of the test it names (integrations.BoundNow).
func (v *exactView) inVariableScope(c integrations.CallRound) integrations.CallRound {
	if !v.scoped {
		return c
	}
	return c.InVariableScope(v.scope)
}

// endedName is the test of v, the view the store ended while the learn
// tracker kept its test open (roundState.endedLocked), "" for none.
func endedName(v *exactView) string {
	if v == nil {
		return ""
	}
	return v.test
}

// holds reports whether the view holds the recording name as its own (the
// open test's, in flight into it, shared with it, a pool view's ahead): a
// name its index has. Read only once the view is installed, when it is
// never written again.
func (v *exactView) holds(name string) bool {
	_, own := v.index[name]
	return own
}

// holdsTrailing reports whether the view holds name in its separate ended-test
// trailing list. Read only once the view is installed.
func (v *exactView) holdsTrailing(name string) bool {
	_, tr := v.trailingIndex[name]
	return tr
}

// FindStagedNotOwned is, under exact serving, the name of the first mock of
// kind staged in the manager's trees (per-test, session, startup, in that
// order) that the open view does not show, that no call of the set has
// consumed, that no earlier miss of the staging was named as, and that match
// accepts (integrations.StagedFinder); "" for none. Each recording is named
// for one miss at most, as it answers one call at most: two identical calls
// made elsewhere name two recordings of it, in recorded order.
// With a test open that is a mock the test does not own: another test's, or
// a worker-scope mock (models.Mapping.Worker) whose place the run has not
// reached. With none open, it is any test's. Such a miss is the call a
// recording elsewhere holds, made where it was not recorded, which record's
// judging reads to bake the recording into the worker scope (a2). For a
// miss's diagnosis only: the mock is never handed out, nor served.
//
// It is asked of call, the round the call was made in: a recording call's
// view held as its own is never named, nor any once the replay staged
// another set (restaged), checked right before a name is spent, which is
// spent in call's staging, and again before it is returned. The zero
// CallRound names nothing.
func (m *MockManager) FindStagedNotOwned(kind models.Kind, call integrations.CallRound, match func(*models.Mock) bool) (string, bool) {
	return m.findNotOwned(kind, call, nil, match)
}

// FindStagedNotOwnedByKeys is FindStagedNotOwned, looking also, when the
// trees hold no recording that is the call, in the recordings the agent keeps
// on disk of kind indexed under any of keys (models.RequestKeys): with the
// on-disk store a test's own are staged only as it opens, so a call made
// before its test would find none (integrations.StagedKeyFinder). Only those
// keys' recordings are decoded, on each such miss, and none is kept. No keys
// looks in the trees alone.
func (m *MockManager) FindStagedNotOwnedByKeys(kind models.Kind, call integrations.CallRound, keys []string, match func(*models.Mock) bool) (string, bool) {
	return m.findNotOwned(kind, call, keys, match)
}

var _ integrations.StagedKeyFinder = (*MockManager)(nil)

// FindOutsideOwnExact searches the staged test set (resident trees and
// streaming on-disk recordings) for an exact or clock-moved counterpart of a
// refused in-test call outside the open test's own recordings, restricted
// strictly to recordings belonging to NO test (pool/unowned/background) or to
// a test that has already begun (StagedOwnerBegun) -- never an unstarted test
// and never an owned recording of the open test. Read-only: consumes nothing
// and mutates no staging state.
func (m *MockManager) FindOutsideOwnExact(kind models.Kind, call integrations.CallRound, match func(*models.Mock) bool) (string, bool) {
	v := m.exactView()
	if v == nil || match == nil {
		return "", false
	}
	epoch := m.stagingEpoch.Load()
	if call.Read() {
		epoch = call.Epoch()
	}
	moved := func() bool { return m.stagingEpoch.Load() != epoch }
	if moved() {
		return "", true
	}
	poolSet := m.exact.poolNames.Load()
	poolTests := m.exact.poolTests.Load()
	coldCfg := m.coldCache.cfg.Load()
	sched := m.testWindows.Load()
	// ownedByTest reports whether the staged ownership tables assign name to a
	// test. When known is true and owned is false, no test owns name, so it is
	// eligible even when it lies in a gap after an unstarted test, carries
	// LifetimePerTest/IsFiltered, or is absent from poolSet/InBackground.
	ownedByTest := func(name string) (owned, known bool) {
		if coldCfg != nil && coldCfg.ownersPresent {
			known = true
			if owner, _, ok := coldCfg.ownerOf(name); ok && owner != "" {
				return true, true
			}
		}
		if poolTests != nil && len(poolTests.lists) > 0 {
			known = true
			if len(poolTests.of[name]) > 0 {
				return true, true
			}
		}
		return false, known
	}
	// inUnownedGap reports whether mk lies strictly outside every recorded test
	// window (neither inside a window, edge-owned within MockWindowEdgeSkew, nor
	// in flight into the next window). Used only when no explicit owner table is
	// installed and a window schedule is available.
	inUnownedGap := func(mk *models.Mock) bool {
		if sched == nil || sched.Len() == 0 || mk == nil {
			return false
		}
		place := models.PlaceOf(mk)
		if place.IsZero() {
			return false
		}
		if !place.Before(sched.Window(0).Start) {
			if _, _, owned := sched.OwnerOf(place, models.MockWindowEdgeSkew); owned {
				return false
			}
		}
		if next := sched.CurrentIndex(place) + 1; next < sched.Len() &&
			sched.InFlightInto(mk.Spec.ReqTimestampMock, mk.Spec.ResTimestampMock, sched.Window(next).Start) {
			return false
		}
		return true
	}
	nameAllowed := func(name string) bool {
		if name == "" {
			return false
		}
		if _, own := v.index[name]; own || (call.Read() && call.Held(name)) {
			return false
		}
		if m.exact.begun.has(epoch, name) {
			return true
		}
		if poolSet != nil {
			if _, inPool := (*poolSet)[name]; inPool {
				return true
			}
		}
		if m.InBackground(name) {
			return true
		}
		if owned, known := ownedByTest(name); known {
			return !owned
		}
		if poolSet != nil {
			return sched != nil && sched.Len() > 0
		}
		return true
	}
	mockAllowed := func(mk *models.Mock) bool {
		if mk == nil || mk.Kind != kind || mk.Name == "" {
			return false
		}
		if _, own := v.index[mk.Name]; own || (call.Read() && call.Held(mk.Name)) {
			return false
		}
		if m.exact.begun.has(epoch, mk.Name) {
			return true
		}
		if poolSet != nil {
			if _, inPool := (*poolSet)[mk.Name]; inPool {
				return true
			}
		}
		if m.InBackground(mk.Name) {
			return true
		}
		if owned, known := ownedByTest(mk.Name); known {
			return !owned
		}
		if inUnownedGap(mk) {
			return true
		}
		if poolSet != nil {
			return false
		}
		if mk.TestModeInfo.Lifetime == models.LifetimePerTest || mk.TestModeInfo.IsFiltered {
			return false
		}
		return true
	}

	m.treesMu.RLock()
	unfTree := m.unfiltered
	trees := []*TreeDb{m.filtered, unfTree, m.startup}
	m.treesMu.RUnlock()

	found := ""
	seen := map[string]bool{}
	try := func(mk *models.Mock) bool {
		if mk == nil || mk.Kind != kind || mk.Name == "" || seen[mk.Name] {
			return false
		}
		seen[mk.Name] = true
		if !mockAllowed(mk) || !match(mk) {
			return false
		}
		found = mk.Name
		return true
	}

	unfWin := m.activeUnfilteredWindow()
	for _, t := range trees {
		if found != "" || moved() {
			break
		}
		if t == unfTree && unfWin != nil {
			_ = unfWin.walkMergedUnfiltered(m, t, kind, nil, func(name string) bool {
				return seen[name] || !nameAllowed(name)
			}, func(mk *models.Mock) bool {
				if found != "" || moved() {
					return false
				}
				try(mk)
				return found == "" && !moved()
			})
			continue
		}
		for _, mk := range m.treeValues(t, kind) {
			if found != "" || moved() {
				break
			}
			try(mk)
		}
	}
	if found == "" && !moved() {
		_, _ = m.RangeRecordedSet(kind, func(name string, load func() (*models.Mock, error)) bool {
			if found != "" || moved() {
				return false
			}
			if seen[name] || !nameAllowed(name) {
				return true
			}
			mk, err := load()
			if err != nil || mk == nil {
				return true
			}
			return !try(mk)
		})
	}
	if moved() {
		return "", true
	}
	return found, false
}

var _ integrations.OutsideOwnExactFinder = (*MockManager)(nil)

// requestKeyIndex files staged mocks under their request keys
// (models.RequestKeys), for a miss's diagnosis by keys (findNotOwned). A
// recording's keys are its parser's, of what it recorded.
var requestKeyIndex = &integrations.MockIndex{Keys: models.RequestKeys}

// notOwnedTried counts the staged mocks a miss's diagnosis took up
// (findNotOwned's try), each checked by name and then by the parser's match:
// what one costs, read by the rows that pin it.
var notOwnedTried atomic.Uint64

// findNotOwned is FindStagedNotOwned, and with keys FindStagedNotOwnedByKeys.
// The staging only moves on, and moves before the trees change (a staging
// bumps it first, holding swapMu), so a recording read from the trees while
// the staging is still call's is of call's set.
//
// With keys, of a kind whose parser files its recordings under request keys
// (models.HasRequestKeys), each tree hands only its recordings filed under
// one of keys (TreeDb.keyedValues), in tree order: a parser declares its keys
// so that every call its match accepts asks by a key the recording is under
// (models.RegisterRequestKeys), so the others are recordings match refuses.
// The tree's index is built once, on the first such miss after it is staged,
// so a miss costs what the call's keys file, not every recording of kind.
func (m *MockManager) findNotOwned(kind models.Kind, call integrations.CallRound, keys []string, match func(*models.Mock) bool) (string, bool) {
	v := m.exactView()
	if v == nil || match == nil || !call.Read() {
		return "", false
	}
	epoch := call.Epoch()
	moved := func() bool { return m.stagingEpoch.Load() != epoch }
	if moved() {
		return "", true
	}
	m.treesMu.RLock()
	unfTree := m.unfiltered
	trees := []*TreeDb{m.filtered, unfTree, m.startup}
	m.treesMu.RUnlock()
	// Snapshot consumed and named sets once per findNotOwned call so large
	// unfiltered walks do not acquire consumedMu / named.mu on every mock.
	// Both sets grow monotonically within a staging epoch; any mock accepted
	// by match(mk) is re-checked live right before claimIn.
	consumedSnap := m.consumedSnapshot()
	namedSnap := m.exact.named.snapshot(epoch)
	inSnap := func(set map[string]struct{}, name string) bool {
		if len(set) == 0 {
			return false
		}
		_, ok := set[name]
		return ok
	}
	found, restaged := "", false
	seen := map[string]bool{}
	try := func(mk *models.Mock) bool {
		notOwnedTried.Add(1)
		if mk == nil || mk.Kind != kind || seen[mk.Name] {
			return false
		}
		seen[mk.Name] = true
		// The view's own: the open test's, or, in a pool view, the next
		// test's calls in flight (ServeExactPool's ahead), answered in the
		// gap as that test's and flagged consumed only once it opens. And
		// the call's first read's own: the replay ended the call's test
		// under it, whose recordings are no other test's for the call.
		if _, own := v.index[mk.Name]; own || call.Held(mk.Name) {
			return false
		}
		if v.shows(mk) || inSnap(consumedSnap, mk.Name) || inSnap(namedSnap, mk.Name) || !match(mk) {
			return false
		}
		if m.consumedInSet(mk.Name) || m.exact.named.has(epoch, mk.Name) {
			return false
		}
		if f := m.exact.onNaming; f != nil {
			f()
		}
		claimed, stop := m.exact.named.claimIn(epoch, m.stagingEpoch.Load, mk.Name)
		if stop {
			restaged = true
			return true
		}
		if claimed {
			found = mk.Name
			if f := m.exact.onNamed; f != nil {
				f()
			}
			return true
		}
		return false
	}
	// Each tree's values are read first, and tried with no tree's lock held:
	// match is the parser's.
	narrow := len(keys) > 0 && models.HasRequestKeys(kind)
	var narrowKeys []string
	if narrow {
		narrowKeys = keys
	}
	unfWin := m.activeUnfilteredWindow()
	for _, t := range trees {
		if found != "" || restaged {
			break
		}
		if t == unfTree && unfWin != nil {
			_ = unfWin.walkMergedUnfiltered(m, t, kind, narrowKeys, func(name string) bool {
				if seen[name] || inSnap(consumedSnap, name) || inSnap(namedSnap, name) || call.Held(name) {
					return true
				}
				_, own := v.index[name]
				return own
			}, func(mk *models.Mock) bool {
				if found != "" || restaged {
					return false
				}
				try(mk)
				return found == "" && !restaged
			})
			continue
		}
		var values []*models.Mock
		if narrow {
			values = t.keyedValues(requestKeyIndex, keys, kind)
		} else {
			values = m.treeValues(t, kind)
		}
		for _, mk := range values {
			if found != "" || restaged {
				break
			}
			try(mk)
		}
	}
	if found == "" && !restaged && len(keys) > 0 {
		// The recordings kept on disk, in recorded order, each decoded only
		// once the checks by name have passed it, and none after the first
		// that is the call.
		m.rangeRecorded(kind, keys, func(name string, load func() (*models.Mock, error)) bool {
			if seen[name] || inSnap(consumedSnap, name) || inSnap(namedSnap, name) || call.Held(name) {
				return true
			}
			if _, own := v.index[name]; own {
				return true
			}
			mk, err := load()
			if err != nil {
				if m.logger != nil {
					m.logger.Debug("a miss's diagnosis could not read a recording kept on disk; it names none of them", zap.String("mock", name), zap.Error(err))
				}
				return false
			}
			return !try(mk)
		})
	}
	if restaged || moved() {
		// Named in call's staging, if at all, and the replay staged the
		// next set before the miss is told: it is no longer call's round.
		return "", true
	}
	return found, false
}

const maxGenericPerTestDigestEntries = 65536

type genericPerTestDigestKey struct {
	epoch      uint64
	recSetGen  uint64
	unfWin     *UnfilteredWindow
	filtered   *TreeDb
	unfiltered *TreeDb
	startup    *TreeDb
}

type genericPerTestDigestIndex struct {
	key      genericPerTestDigestKey
	complete bool
	digests  map[[32]byte]struct{}
}

type genericPerTestDigestBuild struct {
	key  genericPerTestDigestKey
	done chan struct{}
	idx  *genericPerTestDigestIndex
}

type genericPerTestDigestCache struct {
	mu       sync.Mutex
	cur      *genericPerTestDigestIndex
	inFlight *genericPerTestDigestBuild
}

func computeGenericMockReqDigest(mk *models.Mock, seenSingle map[string][32]byte) ([32]byte, bool) {
	var zero [32]byte
	if mk == nil || len(mk.Noise) > 0 {
		return zero, false
	}
	reqs := mk.Spec.GenericRequests
	if len(reqs) == 0 {
		return sha256.Sum256(nil), true
	}
	singleKey := ""
	if len(reqs) == 1 && len(reqs[0].Message) == 1 {
		msg := reqs[0].Message[0]
		singleKey = string(msg.Type) + "\x00" + msg.Data
		if d, ok := seenSingle[singleKey]; ok {
			return d, true
		}
	}
	h := sha256.New()
	for _, p := range reqs {
		if len(p.Message) != 1 {
			return zero, false
		}
		msg := p.Message[0]
		switch msg.Type {
		case models.String:
			_, _ = io.WriteString(h, msg.Data)
		case "binary":
			dec := base64.NewDecoder(base64.StdEncoding, strings.NewReader(msg.Data))
			if _, err := io.Copy(h, dec); err != nil {
				return zero, false
			}
		default:
			return zero, false
		}
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	if singleKey != "" && len(seenSingle) < maxGenericPerTestDigestEntries {
		seenSingle[singleKey] = out
	}
	return out, true
}

// HasStagedGenericPerTestDigest implements
// integrations.StagedGenericPerTestDigestChecker: singleflight-builds a
// per-staging set of exact SHA-256 request byte digests across staged per-test
// Generic mocks so bursts of never-recorded calls avoid re-walking large
// unfiltered windows.
func (m *MockManager) HasStagedGenericPerTestDigest(call integrations.CallRound, digest [32]byte) (present, known, restaged bool) {
	if m == nil || m.exactView() == nil || !call.Read() {
		return false, false, false
	}
	epoch := call.Epoch()
	if m.stagingEpoch.Load() != epoch {
		return false, true, true
	}
	m.treesMu.RLock()
	filt, unf, start := m.filtered, m.unfiltered, m.startup
	m.treesMu.RUnlock()
	unfWin := m.activeUnfilteredWindow()
	key := genericPerTestDigestKey{
		epoch:      epoch,
		recSetGen:  m.recordedSetGen.Load(),
		unfWin:     unfWin,
		filtered:   filt,
		unfiltered: unf,
		startup:    start,
	}

	c := &m.exact.genericPerTestDigests
	var idx *genericPerTestDigestIndex
	for {
		if m.stagingEpoch.Load() != epoch {
			return false, true, true
		}
		c.mu.Lock()
		if c.cur != nil && c.cur.key == key {
			idx = c.cur
			c.mu.Unlock()
			break
		}
		if c.inFlight != nil && c.inFlight.key == key {
			wait := c.inFlight
			c.mu.Unlock()
			<-wait.done
			if wait.idx != nil && wait.idx.key == key {
				idx = wait.idx
				break
			}
			continue
		}
		build := &genericPerTestDigestBuild{key: key, done: make(chan struct{})}
		c.inFlight = build
		c.mu.Unlock()

		built := m.buildGenericPerTestDigestIndex(key)

		c.mu.Lock()
		build.idx = built
		if c.inFlight == build {
			c.inFlight = nil
		}
		if m.stagingEpoch.Load() == epoch {
			c.cur = built
		}
		close(build.done)
		c.mu.Unlock()
		idx = built
		break
	}
	if m.stagingEpoch.Load() != epoch {
		return false, true, true
	}
	if idx == nil || !idx.complete {
		return false, false, false
	}
	_, ok := idx.digests[digest]
	return ok, true, false
}

func (m *MockManager) buildGenericPerTestDigestIndex(key genericPerTestDigestKey) *genericPerTestDigestIndex {
	digests := make(map[[32]byte]struct{}, 32)
	seenSingle := make(map[string][32]byte, 32)
	complete := true
	addMock := func(mk *models.Mock) bool {
		if mk == nil || mk.Kind != models.GENERIC {
			return true
		}
		if mk.Spec.Metadata[models.MetadataLifetimeKey] != models.MetadataLifetimePerTest {
			return true
		}
		d, ok := computeGenericMockReqDigest(mk, seenSingle)
		if !ok {
			complete = false
			return false
		}
		if _, exists := digests[d]; !exists {
			if len(digests) >= maxGenericPerTestDigestEntries {
				complete = false
				return false
			}
			digests[d] = struct{}{}
		}
		return true
	}

	trees := []*TreeDb{key.filtered, key.unfiltered, key.startup}
	for _, t := range trees {
		if !complete || m.stagingEpoch.Load() != key.epoch {
			break
		}
		if t == key.unfiltered && key.unfWin != nil {
			_ = key.unfWin.walkMergedUnfiltered(m, t, models.GENERIC, nil, nil, func(mk *models.Mock) bool {
				return addMock(mk)
			})
			continue
		}
		for _, mk := range m.treeValues(t, models.GENERIC) {
			if !addMock(mk) {
				break
			}
		}
	}
	if !complete {
		digests = nil
	}
	return &genericPerTestDigestIndex{
		key:      key,
		complete: complete,
		digests:  digests,
	}
}

var _ integrations.StagedGenericPerTestDigestChecker = (*MockManager)(nil)

// RecordingSource visits, of the test set staged, every recorded mock of kind
// indexed under any of keys (models.RequestKeys) that the agent keeps out of
// the manager's trees (its on-disk store of per-test mocks), once each, in
// recorded order, until visit returns false: its name, and load, which decodes
// it (DiskMocks.RangeKeys). For a miss's diagnosis only
// (FindStagedNotOwnedByKeys): what it reads is never served.
type RecordingSource func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error

// AppStartDiskSource is a residency-aware keyed disk source for exact
// app-start lookup: isResident reports whether a mock name is already staged
// in RAM, allowing per-test stores to resolve resident entries by key without
// decoding non-resident per-test entries or scanning large resident trees.
type AppStartDiskSource func(kind models.Kind, keys []string, isResident func(string) bool, visit func(name string, load func() (*models.Mock, error)) bool) error

// AppStartDiskMetaSource is the metadata-aware counterpart to
// AppStartDiskSource: it lets RangeAppStartByKeys include off-heap
// LifetimePerTest entries when ExactPoolWindow holds kind off-heap and filter
// out later-pause entries from compact in-memory metadata (skipMeta) BEFORE
// any disk decode.
type AppStartDiskMetaSource func(kind models.Kind, keys []string, includeOffHeapPerTest bool, isResident func(string) bool, skipMeta func(OffHeapEntryMeta) bool, visit func(name string, load func() (*models.Mock, error)) bool) error

// RecordedByKeysFilteredRequestsOnlySource enumerates on-disk recordings of
// kind matching any of keys (requests-only, zero keeper retention), evaluating
// skipMeta against compact in-memory metadata BEFORE any disk decode.
type RecordedByKeysFilteredRequestsOnlySource func(kind models.Kind, keys []string, skipMeta func(OffHeapEntryMeta) bool, visit func(name string, reqTsNano int64, load func() (*models.Mock, error)) bool) error

// recordingSource is the manager's RecordingSource for the current staging:
// src as handed by SetRecordingSource (for miss diagnosis), appStartSrc as
// handed by SetAppStartRecordingSource (for app-start keyed disk lookup on
// every disk staging path), appStartDiskSrc / appStartAllOnDisk as handed by
// SetAppStartDiskSource (for O(1) key-indexed resolution across resident and
// on-disk stores), and staged / stagedDisk / stagedAllOnDisk as installed
// atomically under swapMu by installRecordedOfKindLocked / syncRecordedSources.
type recordingSource struct {
	mu                               sync.Mutex
	src                              RecordingSource
	appStartSrc                      RecordingSource
	appStartByKeysFilteredReqOnlySrc RecordedByKeysFilteredRequestsOnlySource
	appStartDiskSrc                  AppStartDiskSource
	appStartDiskMetaSrc              AppStartDiskMetaSource
	appStartAllOnDisk                bool
	staged                           RecordingSource
	stagedByKeysFilteredReqOnly      RecordedByKeysFilteredRequestsOnlySource
	stagedDisk                       AppStartDiskSource
	stagedDiskMeta                   AppStartDiskMetaSource
	stagedAllOnDisk                  bool
	resIdx                           *appStartResidentCache
	diskKeyCache                     *appStartDiskKeyCache
}

func (r *recordingSource) pendingStagedLocked() RecordingSource {
	if r.appStartSrc != nil {
		return r.appStartSrc
	}
	return r.src
}

// SetRecordingSource sets where a miss's diagnosis reads the staged set's
// recordings the trees do not hold (FindStagedNotOwnedByKeys); nil for none,
// when every one is in the trees. The agent sets it as it stages a set.
func (m *MockManager) SetRecordingSource(src RecordingSource) {
	m.exact.recorded.mu.Lock()
	defer m.exact.recorded.mu.Unlock()
	m.exact.recorded.src = src
}

// SetAppStartRecordingSource sets the complete keyed source staged atomically
// into recorded.staged on the next staging for RangeRecordedSetByKeys (all
// on-disk stores plus any agent-memory-only recordings, skipping nothing)
// without modifying miss-diagnosis recorded.src.
func (m *MockManager) SetAppStartRecordingSource(src RecordingSource) {
	m.exact.recorded.mu.Lock()
	defer m.exact.recorded.mu.Unlock()
	m.exact.recorded.appStartSrc = src
	m.exact.recorded.appStartByKeysFilteredReqOnlySrc = nil
	m.exact.recorded.appStartDiskSrc = nil
	m.exact.recorded.appStartDiskMetaSrc = nil
	m.exact.recorded.appStartAllOnDisk = false
}

// SetRecordedByKeysFilteredRequestsOnly sets the metadata-filtered,
// requests-only keyed disk source staged atomically on the next staging for
// RangeAllRecordedSetByKeysFilteredRequestsOnly. Must be called after
// SetAppStartRecordingSource for the same staging.
func (m *MockManager) SetRecordedByKeysFilteredRequestsOnly(src RecordedByKeysFilteredRequestsOnlySource) {
	m.exact.recorded.mu.Lock()
	defer m.exact.recorded.mu.Unlock()
	m.exact.recorded.appStartByKeysFilteredReqOnlySrc = src
}

// SetAppStartDiskSource sets an app-start-only residency-aware keyed disk
// source staged atomically on the next staging for RangeAppStartByKeys
// (FindExactAppStartDiskMock only; never used by RangeRecordedSetByKeys). When
// allStagedOnDisk is true, every recording in the set is indexed in src so
// app-start lookup resolves resident copies in O(1) via
// outsideState.lookupStaged without scanning resident trees. Must be called
// after SetAppStartRecordingSource for the same staging.
func (m *MockManager) SetAppStartDiskSource(src AppStartDiskSource, allStagedOnDisk bool) {
	m.exact.recorded.mu.Lock()
	defer m.exact.recorded.mu.Unlock()
	m.exact.recorded.appStartDiskSrc = src
	m.exact.recorded.appStartAllOnDisk = src != nil && allStagedOnDisk
}

// SetAppStartDiskMetaSource installs the metadata-aware app-start keyed disk
// source so RangeAppStartByKeys can visit off-heap ExactPoolWindow start
// recordings and filter out post-cutoff later-pause recordings in compact
// metadata BEFORE any disk decode.
func (m *MockManager) SetAppStartDiskMetaSource(src AppStartDiskMetaSource, allStagedOnDisk bool) {
	m.exact.recorded.mu.Lock()
	defer m.exact.recorded.mu.Unlock()
	m.exact.recorded.appStartDiskMetaSrc = src
	if src != nil && allStagedOnDisk {
		m.exact.recorded.appStartAllOnDisk = true
	}
}

// rangeRecorded visits what the recording source holds of kind under keys
// (RecordingSource): decoded only as visit loads it, kept by nobody; nothing
// when there is no source, or it fails.
func (m *MockManager) rangeRecorded(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) {
	m.exact.recorded.mu.Lock()
	src := m.exact.recorded.src
	m.exact.recorded.mu.Unlock()
	if src == nil {
		return
	}
	if err := src(kind, keys, visit); err != nil && m.logger != nil {
		m.logger.Debug("a miss's diagnosis could not read the set's recordings kept on disk; it names none of them", zap.String("kind", string(kind)), zap.Error(err))
	}
}

// consumedInSet reports whether a call of the current test set consumed the
// mock named name (flagMockAsUsed's history, reset as a set is staged).
func (m *MockManager) consumedInSet(name string) bool {
	m.consumedMu.Lock()
	defer m.consumedMu.Unlock()
	_, ok := m.consumedPersistent[name]
	return ok
}

// consumedSnapshot returns a read-only copy of the names currently in
// consumedPersistent, or nil when empty.
func (m *MockManager) consumedSnapshot() map[string]struct{} {
	m.consumedMu.Lock()
	defer m.consumedMu.Unlock()
	if len(m.consumedPersistent) == 0 {
		return nil
	}
	cp := make(map[string]struct{}, len(m.consumedPersistent))
	for k := range m.consumedPersistent {
		cp[k] = struct{}{}
	}
	return cp
}

// recordedBeforeSource is where RangeRecordedBefore reads the staged set's
// recordings the trees do not hold, by request time (SetRecordedBefore).
type recordedBeforeSource struct {
	mu  sync.Mutex
	src func(t time.Time, visit func(*models.Mock) bool) error
}

// SetRecordedBefore sets where RangeRecordedBefore reads the staged set's
// recordings the trees do not hold (the agent's on-disk store of per-test
// mocks: DiskMocks.RangeRecordedBefore, which decodes one at a time); nil for
// none, when every one is in the trees. The agent sets it as it stages a
// set.
func (m *MockManager) SetRecordedBefore(src func(t time.Time, visit func(*models.Mock) bool) error) {
	m.exact.before.mu.Lock()
	defer m.exact.before.mu.Unlock()
	m.exact.before.src = src
}

// RangeRecordedBefore visits every recording of the staged set made before
// t, or at t's own instant, by request time, of any kind
// (integrations.RecordedBeforeReader): those
// in the manager's trees (StagedMocks), then those the agent keeps on disk
// (SetRecordedBefore), each once, until visit returns false. A recording a
// tree holds a copy of (the open test's own, loaded from disk) is visited
// from the tree. The disk's are visited as the source decodes them, one at a
// time: the manager keeps none of them, only which it visited.
func (m *MockManager) RangeRecordedBefore(t time.Time, visit func(*models.Mock) bool) error {
	seen := map[string]bool{}
	id := recordingID
	for _, mk := range m.StagedMocks() {
		if mk == nil || mk.Spec.ReqTimestampMock.After(t) || seen[id(mk)] {
			continue
		}
		seen[id(mk)] = true
		if !visit(mk) {
			return nil
		}
	}
	if unfWin := m.activeUnfilteredWindow(); unfWin != nil {
		stopped := false
		if err := unfWin.rangeOffHeapRecordedBefore(t, func(mk *models.Mock) bool {
			if mk == nil || mk.Spec.ReqTimestampMock.After(t) || seen[id(mk)] {
				return true
			}
			seen[id(mk)] = true
			if !visit(mk) {
				stopped = true
				return false
			}
			return true
		}); err != nil {
			return err
		}
		if stopped {
			return nil
		}
	}
	m.exact.before.mu.Lock()
	src := m.exact.before.src
	m.exact.before.mu.Unlock()
	if src == nil {
		return nil
	}
	return src(t, func(mk *models.Mock) bool {
		if mk == nil || mk.Spec.ReqTimestampMock.After(t) || seen[id(mk)] {
			return true
		}
		seen[id(mk)] = true
		return visit(mk)
	})
}

var _ integrations.RecordedBeforeReader = (*MockManager)(nil)

// recordingID names a recording across the manager's trees and the disk:
// a tree's copy of one the disk keeps (the open test's own, loaded from
// disk) has the disk's name, kind and request time.
func recordingID(mk *models.Mock) string {
	return mk.Name + "\x00" + string(mk.Kind) + "\x00" + strconv.FormatInt(mk.Spec.ReqTimestampMock.UnixNano(), 10)
}

// rangeRecordedInOrder visits what RangeRecordedBefore visits, each once,
// in recorded order across the trees and the disk: the trees' recordings
// (StagedMocks: the open test's own, and the set's session and startup
// recordings, made through all of its tests) sorted by request time and
// merged into the disk's, which its source visits by request time. A
// recording of an earlier test is visited before any of a later test's,
// whichever store holds it. For the learn step's calls, which read every
// recording before them before they decide, the order is no matter, and
// RangeRecordedBefore visits the trees' first. For the set's staging
// (warmLearnSet), whose readers take recordings as they are visited, it
// is: visited trees first, the last test's session recordings were read
// before the first test's own on disk, so with few readers (an agent of
// two CPUs) a test could open before the recordings its calls read were.
func (m *MockManager) rangeRecordedInOrder(t time.Time, visit func(*models.Mock) bool) error {
	seen := map[string]bool{}
	var trees []*models.Mock
	for _, mk := range m.StagedMocks() {
		if mk == nil || mk.Spec.ReqTimestampMock.After(t) || seen[recordingID(mk)] {
			continue
		}
		seen[recordingID(mk)] = true
		trees = append(trees, mk)
	}
	sort.SliceStable(trees, func(i, j int) bool {
		return trees[i].Spec.ReqTimestampMock.Before(trees[j].Spec.ReqTimestampMock)
	})
	next, stopped := 0, false
	unfWin := m.activeUnfilteredWindow()
	var (
		offChunk    []OffHeapEntryMeta
		offChunkI   int
		offNextPos  int
		offDone     = unfWin == nil
		offCutNano  = t.UnixNano()
		offResIdxs  map[uint32]struct{}
		offDel      map[string]struct{}
		offReplaced map[string]bool
		offCur      OffHeapEntryMeta
		offHasCur   bool
		offErr      error
	)
	if unfWin != nil {
		unfWin.mu.Lock()
		offResIdxs = make(map[uint32]struct{}, len(unfWin.resident))
		for g := range unfWin.resident {
			offResIdxs[g] = struct{}{}
		}
		offDel = make(map[string]struct{})
		for name, ov := range unfWin.overlay {
			if ov.deleted {
				offDel[name] = struct{}{}
			}
		}
		if len(unfWin.replacedNames) > 0 {
			offReplaced = make(map[string]bool, len(unfWin.replacedNames))
			for k, v := range unfWin.replacedNames {
				offReplaced[k] = v
			}
		}
		unfWin.mu.Unlock()
	}
	advanceOff := func() {
		offHasCur = false
		if offDone || unfWin == nil {
			return
		}
		for {
			for offChunkI >= len(offChunk) {
				ch, err := unfWin.store.ReadOffHeapChunk(offNextPos, 256)
				if err != nil {
					offErr = err
					offDone = true
					return
				}
				if len(ch) == 0 {
					offDone = true
					return
				}
				offNextPos += len(ch)
				offChunk = ch
				offChunkI = 0
			}
			meta := offChunk[offChunkI]
			offChunkI++
			if meta.ReqTsNano > offCutNano {
				offDone = true
				return
			}
			if _, isRes := offResIdxs[uint32(meta.GlobalIdx)]; isRes {
				continue
			}
			if offReplaced[meta.Name] {
				continue
			}
			if _, del := offDel[meta.Name]; del {
				continue
			}
			offCur = meta
			offHasCur = true
			return
		}
	}
	if !offDone {
		advanceOff()
	}
	// upTo visits the trees' and off-heap unfiltered recordings made at or
	// before at (every one left, where all), in (reqTsNano, off) order, until
	// visit returns false.
	upTo := func(at time.Time, all bool) bool {
		atNano := at.UnixNano()
		for {
			treeAvail := next < len(trees) && (all || !trees[next].Spec.ReqTimestampMock.After(at))
			offAvail := offHasCur && (all || offCur.ReqTsNano <= atNano)
			if !treeAvail && !offAvail {
				return true
			}
			takeTree := false
			if treeAvail {
				if !offAvail {
					takeTree = true
				} else if trees[next].Spec.ReqTimestampMock.UnixNano() <= offCur.ReqTsNano {
					takeTree = true
				}
			}
			if takeTree {
				mk := trees[next]
				next++
				if !visit(mk) {
					stopped = true
					return false
				}
				continue
			}
			meta := offCur
			advanceOff()
			mk, err := unfWin.store.DecodeOffHeapMeta(meta)
			if err != nil {
				offErr = err
				continue
			}
			if mk == nil || mk.Spec.ReqTimestampMock.After(t) || seen[recordingID(mk)] {
				continue
			}
			seen[recordingID(mk)] = true
			if !visit(mk) {
				stopped = true
				return false
			}
		}
	}
	m.exact.before.mu.Lock()
	src := m.exact.before.src
	m.exact.before.mu.Unlock()
	if src != nil {
		err := src(t, func(mk *models.Mock) bool {
			if mk == nil || mk.Spec.ReqTimestampMock.After(t) {
				return true
			}
			if !upTo(mk.Spec.ReqTimestampMock, false) {
				return false
			}
			if seen[recordingID(mk)] {
				return true
			}
			seen[recordingID(mk)] = true
			if !visit(mk) {
				stopped = true
				return false
			}
			return true
		})
		if stopped {
			if err != nil {
				return err
			}
			return offErr
		}
		// A disk that fails mid-read leaves the trees' recordings readable:
		// they are visited still, and the disk's error returned.
		upTo(time.Time{}, true)
		if err != nil {
			return err
		}
		return offErr
	}
	upTo(time.Time{}, true)
	return offErr
}

// StagedMocks is every mock staged in the manager's trees (per-test, session,
// startup, in that order), whatever the open view shows: exact serving spends
// a served mock without taking it out of its tree, so a recording served or
// not is here (integrations.StagedReader). For the learn step's earlier
// places only: the mocks are never handed out, nor served.
func (m *MockManager) StagedMocks() []*models.Mock {
	m.treesMu.RLock()
	trees := []*TreeDb{m.filtered, m.unfiltered, m.startup}
	m.treesMu.RUnlock()
	var out []*models.Mock
	for _, t := range trees {
		out = append(out, m.treeValues(t, "")...)
	}
	return out
}

var _ integrations.StagedReader = (*MockManager)(nil)

// RangeStagedRecordings implements integrations.StagedRecordingReader: the
// recordings of kind the trees hold (StagedMocks, of kind), then those of
// kind the agent keeps on disk under any of keys (SetRecordingSource), each
// decoded only once the trees showed no recording of its name. No keys
// visits the trees alone. Nothing visited is handed out, and no name is
// claimed (FindStagedNotOwned's naming is the miss's): a call that is
// exactly a recording is told so however many calls are.
func (m *MockManager) RangeStagedRecordings(kind models.Kind, keys []string, visit func(*models.Mock) bool) error {
	m.treesMu.RLock()
	unfTree := m.unfiltered
	trees := []*TreeDb{m.filtered, unfTree, m.startup}
	m.treesMu.RUnlock()
	seen := map[string]bool{}
	var narrowKeys []string
	if len(keys) > 0 && models.HasRequestKeys(kind) {
		narrowKeys = keys
	}
	unfWin := m.activeUnfilteredWindow()
	for _, t := range trees {
		if t == unfTree && unfWin != nil {
			stopped := false
			err := unfWin.walkMergedUnfiltered(m, t, kind, narrowKeys, func(name string) bool {
				return seen[name]
			}, func(mk *models.Mock) bool {
				if mk == nil || mk.Kind != kind || seen[mk.Name] {
					return true
				}
				seen[mk.Name] = true
				if !visit(mk) {
					stopped = true
					return false
				}
				return true
			})
			if err != nil {
				return err
			}
			if stopped {
				return nil
			}
			continue
		}
		for _, mk := range m.treeValues(t, kind) {
			if mk == nil || mk.Kind != kind || seen[mk.Name] {
				continue
			}
			seen[mk.Name] = true
			if !visit(mk) {
				return nil
			}
		}
	}
	if len(keys) == 0 {
		return nil
	}
	m.exact.recorded.mu.Lock()
	src := m.exact.recorded.src
	m.exact.recorded.mu.Unlock()
	if src == nil {
		return nil
	}
	var loadErr error
	err := src(kind, keys, func(name string, load func() (*models.Mock, error)) bool {
		if seen[name] {
			return true
		}
		seen[name] = true
		mk, err := load()
		if err != nil {
			loadErr = fmt.Errorf("read the recording %s kept on disk: %w", name, err)
			return false
		}
		return mk == nil || visit(mk)
	})
	if err != nil {
		return err
	}
	return loadErr
}

var _ integrations.StagedRecordingReader = (*MockManager)(nil)

// ServeExactTest opens test under exact serving: from now its test mocks,
// owned (the data-plane mocks of its mapping, in recorded order), each answer
// at most one request, and the pool answers only protocol-phase requests.
// The manager serves copies of them; owned is not written. A test opened
// again (a retry) starts with all its test mocks unanswered, but for those the
// pool view just before it answered as the test's mocks in flight when it
// began (ServeExactPool's ahead): those count as answered, first, in the order
// they did.
//
// It begins none of the test's variables: begun after, a call the test's own
// mock answers between the two binds in no scope of the test's
// (OpenExactTest).
func (m *MockManager) ServeExactTest(test string, owned []*models.Mock) {
	m.serveExactTest(test, owned, nil, false, nil)
}

// OpenExactTest opens test as ServeExactTest does, and begins its variables
// (StartVariables) with given bound, in the same step (variables.Table.
// StartOpening): no call its mocks answer binds before them. Opened in two
// steps, a call of a set's first test answered between them bound in the
// run's, which every later test of the set reads (NewVariableSet): another
// test's value answered as this one's, a false pass.
func (m *MockManager) OpenExactTest(test string, owned []*models.Mock, given []models.VariableBinding) {
	m.serveExactTest(test, owned, nil, true, given)
}

// GiveExactTest binds b, a value the open test gave, as a given variable of
// its scope (variables.Table.Give): test must be the test the view serves,
// and b's name not bound yet.
func (m *MockManager) GiveExactTest(test string, b models.VariableBinding) error {
	if v := m.exactView(); v == nil || v.test != test || test == "" {
		return fmt.Errorf("%s is not the test keploy serves now", test)
	}
	if have, ok := m.vars.Give(b); !ok {
		if have.Name == "" {
			return fmt.Errorf("no scope of %s's variables has begun", test)
		}
		// Its size, never the value: a variable holds what the app sent or
		// was sent (a session's token), and the error is logged
		// (warnCaseBind) and answered to the caller.
		return fmt.Errorf("variable %s is bound already in %s, to another value (%d bytes)", b.Name, test, len(have.Value))
	}
	return nil
}

// NoteExactTest notes, in the open test's scope, why its variable name is
// not bound (variables.Table.Note): test must be the test the view serves.
func (m *MockManager) NoteExactTest(test, name, why string) error {
	if v := m.exactView(); v == nil || v.test != test || test == "" {
		return fmt.Errorf("%s is not the test keploy serves now", test)
	}
	if !m.vars.Note(name, why) {
		return fmt.Errorf("no scope of %s's variables has begun", test)
	}
	return nil
}

// NoteExactTestAtOpen leaves notes, by variable name, for the scope of test's
// variables to begin with, as its variables begin (OpenExactTest,
// OpenExactTestConcurrent; variables.Table.StartOpeningTest), in the same
// step: each says why the variable is not bound (variables.Table.Note). A
// client test's begin gives the test's cases before it opens the test's view
// (the agent's ProvenBegin), so a note taken into the scope in force then
// would be refused, or forgotten by the open. The next call replaces them,
// and the next open of any test's variables takes them: another test's drops
// them.
func (m *MockManager) NoteExactTestAtOpen(test string, notes map[string]string) {
	m.caseNotesMu.Lock()
	defer m.caseNotesMu.Unlock()
	m.caseNotes = pendingNotes{test: test, notes: maps.Clone(notes)}
}

// takeCaseNotes returns the notes left for test's scope
// (NoteExactTestAtOpen), and leaves none for any.
func (m *MockManager) takeCaseNotes(test string) map[string]string {
	m.caseNotesMu.Lock()
	defer m.caseNotesMu.Unlock()
	n := m.caseNotes
	m.caseNotes = pendingNotes{}
	if n.test != test {
		return nil
	}
	return n.notes
}

// pendingNotes are the notes the scope of test's variables begins with
// (NoteExactTestAtOpen).
type pendingNotes struct {
	test  string
	notes map[string]string
}

// AnswerAsRecordedAtOpen leaves, for the scope of test's variables to begin
// with as its variables begin (OpenExactTest, OpenExactTestConcurrent), the
// run's variables test receives from earlier tests only in answers, which
// this replay did not run before it: while one is not bound in that scope,
// its answer places are answered with its recorded value
// (variables.Table.AnsweredAsRecorded). The agent gives them before it opens
// the test's view (the agent's ProvenBegin), as it gives a client test's
// cases (NoteExactTestAtOpen), which set notes apart from these. The next
// call replaces them, and the next open of any test's variables takes them:
// another test's drops them.
func (m *MockManager) AnswerAsRecordedAtOpen(test string, names []string) {
	m.caseNotesMu.Lock()
	defer m.caseNotesMu.Unlock()
	m.asRecorded = pendingAnswers{test: test, names: slices.Clone(names)}
}

// takeAsRecorded returns the variables left for test's scope to answer as
// recorded (AnswerAsRecordedAtOpen), and leaves none for any.
func (m *MockManager) takeAsRecorded(test string) []string {
	m.caseNotesMu.Lock()
	defer m.caseNotesMu.Unlock()
	a := m.asRecorded
	m.asRecorded = pendingAnswers{}
	if a.test != test {
		return nil
	}
	return a.names
}

// pendingAnswers are the variables the scope of test's variables answers as
// recorded (AnswerAsRecordedAtOpen).
type pendingAnswers struct {
	test  string
	names []string
}

// ServeExactTestConcurrent is ServeExactTest for a test that shares
// recordings with the tests whose requests were open beside its own at
// record time (keploy record's full round, models.ExactServing.Concurrent):
// after its own test mocks, the view shows cands (in recorded order), each
// answering at most once in the staging, for whichever of those tests makes
// its call first. Each copy says it is shared (TestModeInfo.Concurrent), so a
// parser's learn step never learns against it. A
// shared recording another test answered with is not shown, and a consume of
// it is refused. None is required of the test: ExactTestOutcome and the
// mocks of the tests begun (StagedOwnerBegun) hold only its own. A shared
// recording owned names too is its own. A test opened again (a retry) gives
// back every shared recording it answered with, as it starts its own afresh.
func (m *MockManager) ServeExactTestConcurrent(test string, owned, cands []*models.Mock) {
	m.serveExactTest(test, owned, cands, false, nil)
}

// OpenExactTestConcurrent opens test as ServeExactTestConcurrent does, and
// begins its variables with given bound in the same step, as OpenExactTest
// does.
func (m *MockManager) OpenExactTestConcurrent(test string, owned, cands []*models.Mock, given []models.VariableBinding) {
	m.serveExactTest(test, owned, cands, true, given)
}

// ServeExactTestPreSend installs test's view held in pre-send mode until
// ReleaseExactTest is called right before sending test's request.
func (m *MockManager) ServeExactTestPreSend(test string, owned, cands []*models.Mock, begin bool, given []models.VariableBinding, preSendKeep []string) {
	m.serveExactTestWithPreSend(test, owned, cands, begin, given, true, preSendKeep)
}

// ReleaseExactTest releases test's pre-send gate with the request-send cutoff
// notBefore and reclaims any owned recording of test whose call arrival was
// strictly before notBefore.
func (m *MockManager) ReleaseExactTest(test string, notBefore time.Time) {
	m.lockRound()
	r := &m.exact.round
	v := m.exact.view.Load()
	if v == nil || v.test == "" || (test != "" && v.test != test) {
		r.mu.Unlock()
		return
	}
	if !notBefore.IsZero() {
		if now := time.Now(); notBefore.After(now) {
			notBefore = now
		}
		v.notBefore.Store(notBefore.UnixNano())
	}
	wasPreSend := v.preSend.Load()
	if wasPreSend {
		// Bracket the pre-send -> open-test flip with the outside-pool seqlock
		// and pre/post revision bumps so no concurrent reader can cache a torn
		// (preSendPool, open-test rev) or (open-test view, preSend rev) pair.
		m.outsidePoolSwapping.Add(1)
		m.bumpOutsidePoolRevision()
		m.bumpViewAll()
		m.bumpExistingViewKinds()
		v.preSend.Store(false)
		m.bumpOutsidePoolRevision()
		m.bumpViewAll()
		m.bumpExistingViewKinds()
		m.outsidePoolSwapping.Add(-1)
	}
	var reclaimed []string
	var reclaimedDelivery bool
	if !notBefore.IsZero() && len(v.consumedAt) == len(v.owned) {
		epoch := v.installed.Epoch
		st := m.outsideNow()
		v.mu.Lock()
		for i, mk := range v.owned {
			if !v.consumed[i] || mk == nil || mk.Name == "" || v.carried[mk.Name] {
				continue
			}
			at := v.consumedAt[i]
			if !at.IsZero() && at.Before(notBefore) {
				v.consumed[i] = false
				v.ownedRev.Add(1)
				v.consumedAt[i] = time.Time{}
				m.exact.claims.releaseName(epoch, mk.Name, v.test)
				if st != nil && st.releaseDeliveryUsedByName(mk.Name, v.test) {
					reclaimedDelivery = true
				}
				delete(r.log.taken, mk.Name)
				reclaimed = append(reclaimed, mk.Name)
			}
		}
		if len(reclaimed) > 0 {
			v.order = slices.DeleteFunc(v.order, func(idx int) bool {
				return !v.consumed[idx]
			})
			v.live = nil
		}
		v.mu.Unlock()
	}
	if len(reclaimed) > 0 && !wasPreSend {
		m.bumpViewAll()
		m.bumpExistingViewKinds()
	}
	if wasPreSend || len(reclaimed) > 0 {
		r.bump("test request released")
	}
	r.mu.Unlock()
	if reclaimedDelivery || len(reclaimed) > 0 {
		m.bumpOutsidePoolRevision()
	}
	if len(reclaimed) > 0 {
		m.unflagConsumed(reclaimed)
	}
	if wasPreSend || len(reclaimed) > 0 {
		kinds := m.stagedKinds()
		for _, mk := range v.owned {
			if mk != nil {
				kinds[mk.Kind] = struct{}{}
			}
		}
		for k := range kinds {
			m.bumpViewKind(k)
		}
		m.bumpViewAll()
		m.signalWindowChange()
	}
}

// serveExactTest is ServeExactTest and ServeExactTestConcurrent, and, with
// begin, OpenExactTest and OpenExactTestConcurrent.
func (m *MockManager) serveExactTest(test string, owned, cands []*models.Mock, begin bool, given []models.VariableBinding) {
	m.serveExactTestWithPreSend(test, owned, cands, begin, given, false, nil)
}

func (m *MockManager) serveExactTestWithPreSend(test string, owned, cands []*models.Mock, begin bool, given []models.VariableBinding, preSend bool, preSendKeep []string) {
	m.enableTierNameIndexes()
	// No test opens while the set's start is staged again (rearmMu).
	m.rearmMu.Lock()
	defer m.rearmMu.Unlock()
	// The run's place reaches test's window once its view is in force.
	defer m.reachTest(test, true)
	prevBeforeClose := m.exact.view.Load()
	answered, ahead := m.closeAhead()
	if m.exact.beforeInstall != nil {
		m.exact.beforeInstall()
	}
	// Clear any prior test's inbound origin before installing the new test's
	// view so direct test-to-test transitions never leak stale inbound state.
	m.ClearInboundOrigin()
	// Drop any app-start background notice index as soon as a test opens so its
	// memory is reclaimed for the rest of the run.
	m.appStartBgIdx.Store(nil)
	m.exact.follow.opened(m.stagingEpoch.Load(), test)
	// A derived mock of test's own replaces in it the recording it was
	// derived from: test is served the derived answer, never the source,
	// whether the source is staged for every test or shared with test.
	replaced := models.ReplacedBy(owned)
	owned, cands = models.WithoutReplaced(owned, replaced), models.WithoutReplaced(cands, replaced)
	m.noteStatedLifetimesIfMissing(owned, cands)
	poolKey := m.resolveTestPoolKey(test)
	v := &exactView{test: test, poolKey: poolKey, gen: m.exact.gen.Add(1), index: make(map[string]int, len(owned)+len(cands)), sourcesReplaced: replaced}
	if w, ok := m.testWindows.Load().Of(test); ok {
		v.winStart, v.winEnd = w.Start, w.End
	}
	v.addOwned(owned)
	if n := len(v.owned); len(cands) > 0 {
		v.addShared(m.orderUndatedCandsUsedOutsideLast(cands))
		if len(v.owned) > n {
			v.cand = make([]bool, len(v.owned))
			for i := n; i < len(v.owned); i++ {
				v.cand[i] = true
			}
		}
	}
	v.claims = &m.exact.claims
	v.follow = &m.exact.follow
	v.consumed = make([]bool, len(v.owned))
	v.consumedAt = make([]time.Time, len(v.owned))
	v.repeats = v.repeatReads(m.provingNoise())
	if preSend {
		var keepSet map[string]bool
		if len(preSendKeep) > 0 {
			keepSet = make(map[string]bool, len(preSendKeep))
			for _, n := range preSendKeep {
				if n != "" {
					keepSet[n] = true
				}
			}
		}
		psp := &exactView{poolKey: poolKey, isPreSendPool: true}
		if prevBeforeClose != nil && prevBeforeClose.test == "" && len(prevBeforeClose.pool) > 0 {
			// pool maps are immutable once published on an exactView.
			psp.pool = prevBeforeClose.pool
		} else if last := m.exact.lastPool.Load(); last != nil && len(last.names) > 0 {
			psp.pool = last.names
		}
		if prevBeforeClose != nil && prevBeforeClose.test == "" && len(prevBeforeClose.owned) > 0 {
			prevBeforeClose.mu.Lock()
			var leftovers []*models.Mock
			for i, mk := range prevBeforeClose.owned {
				if mk == nil || mk.Name == "" || prevBeforeClose.consumed[i] {
					continue
				}
				if _, ownedByNew := v.index[mk.Name]; ownedByNew && !keepSet[mk.Name] {
					continue
				}
				leftovers = append(leftovers, mk)
			}
			prevBeforeClose.mu.Unlock()
			if len(leftovers) > 0 {
				psp.gen = m.exact.gen.Add(1)
				psp.index = make(map[string]int, len(leftovers))
				psp.addOwned(leftovers)
				psp.consumed = make([]bool, len(psp.owned))
				psp.served = make([]*models.Mock, len(psp.owned))
			}
		}
		if prevBeforeClose != nil && prevBeforeClose.test == "" && len(prevBeforeClose.trailing) > 0 {
			prevBeforeClose.mu.Lock()
			var trailingLeft []*models.Mock
			for i, mk := range prevBeforeClose.trailing {
				if mk == nil || mk.Name == "" || prevBeforeClose.trailingConsumed[i] {
					continue
				}
				if _, ownedByNew := v.index[mk.Name]; ownedByNew && !keepSet[mk.Name] {
					continue
				}
				trailingLeft = append(trailingLeft, mk)
			}
			prevBeforeClose.mu.Unlock()
			if len(trailingLeft) > 0 {
				if psp.gen == 0 {
					psp.gen = m.exact.gen.Add(1)
				}
				psp.addTrailing(trailingLeft)
				psp.trailingConsumed = make([]bool, len(psp.trailing))
			}
		}
		psp.claims = &m.exact.claims
		psp.follow = &m.exact.follow
		v.preSendPool = psp
		v.preSendGen = integrations.ElsewhereGeneration + elsewhereGens.Add(1)*elsewhereStride
		v.preSend.Store(true)
	}
	for _, name := range ahead {
		if i, ok := v.index[name]; ok && !v.isCand(i) {
			if v.inFlight == nil {
				v.inFlight = map[string]bool{}
			}
			v.inFlight[name] = true
		}
	}
	var carriedPII map[string]bool
	for _, a := range answered {
		i, ok := v.index[a.owned.Name]
		if !ok || v.consumed[i] || v.isCand(i) {
			continue
		}
		v.consumed[i] = true
		v.ownedRev.Add(1)
		v.order = append(v.order, i)
		if v.carried == nil {
			v.carried = map[string]bool{}
		}
		v.carried[a.owned.Name] = true
		if m.isPIIMaskedAnswer(v, v.owned[i]) || m.isPIIMaskedAnswer(v, a.owned) || m.isPIIMaskedAnswer(v, a.served) {
			v.piiMaskedServed.Store(true)
			m.recordDeliveredFakesOnView(v, v.owned[i], a.owned, a.served)
			if carriedPII == nil {
				carriedPII = map[string]bool{}
			}
			carriedPII[a.owned.Name] = true
		}
	}
	firstExactTest := false
	install := func(scope uint64) {
		// The install lock is taken here, on every door, under the
		// variables' lock (the open doors, OpenExactTest and
		// OpenExactTestConcurrent, begin the test's scope in the step; the
		// others read the scope in force, variables.Table.InScope); the
		// round lock the install takes is taken under it. The view is
		// stamped with that scope before it serves (exactView.scope).
		v.scope, v.scoped = scope, true
		m.exact.installMu.Lock()
		defer m.exact.installMu.Unlock()
		// One step with the swap, holding the round lock: no snapshot sees
		// the claims of a retried test released, what its earlier view
		// answered given back, its mocks begun, or its carried answers,
		// before the view that holds them.
		m.installExactWith(v, func(r *roundState) {
			// Stamped as it is installed: what the tracker's open test is
			// when the view starts serving, read holding the round lock
			// with the view's binding to the tracker's test
			// (roundState.bindLocked), so no snapshot reads the tracker
			// between the stamp's read and the view's start.
			v.stamp = m.exact.stampTest(m.openTestEpoch.Load(), test)
			epoch := v.installed.Epoch
			m.exact.claims.release(epoch, test)
			st := m.outsideNow()
			if st != nil && st.releaseDeliveryUsedByTest(test) {
				m.bumpOutsidePoolRevision()
			}
			var rolledBack bool
			for _, a := range answered {
				if v.carried[a.owned.Name] {
					if !m.exact.claims.claimOwned(epoch, a.owned.Name, test) {
						if idx, ok := v.index[a.owned.Name]; ok {
							v.consumed[idx] = false
							v.ownedRev.Add(1)
						}
						delete(v.carried, a.owned.Name)
						rolledBack = true
					} else if st != nil {
						st.transferDeliveryClaimOwner(a.owned.Name, test)
					}
				} else {
					m.exact.claims.claimOwned(epoch, a.owned.Name, "")
				}
			}
			if rolledBack {
				v.order = slices.DeleteFunc(v.order, func(idx int) bool {
					return !v.consumed[idx]
				})
			}
			v.taken = m.exact.claims.snapshotTaken(epoch, test, v.owned, v.cand)
			m.reopenLocked(v)
			m.exact.begun.add(epoch, owned)
			m.restoreStartupOutsideLocked()
			if !m.exact.fired.Swap(true) {
				firstExactTest = true
				m.bootPhase.Store(false)
				m.bumpOutsidePoolRevision()
			}
			m.exact.last.Store(v)
			m.settleAheadLocked(r, answered, v, func(name string) (bool, bool) { return v.carried[name], false })
		})
	}
	if begin {
		// What the test's calls in flight bound is read before the
		// variables' lock is taken: the scope they bound in reads the run's
		// of vars, and so locks vars first (variables.Table.ReadRunOf).
		// The scope is test's: what it binds itself is test's once the next
		// begins (variables.Table.EndedOf). It begins with the notes left
		// for it (NoteExactTestAtOpen), and the variables it answers as
		// recorded (AnswerAsRecordedAtOpen).
		m.vars.StartOpeningScope(test, install, given, m.carriedInto(v), m.takeCaseNotes(test), m.takeAsRecorded(test))
		m.aheadVars.Reset()
	} else {
		m.vars.InScope(install)
	}
	if firstExactTest {
		m.endStartupPhase()
		m.writeStartupSummary()
	}
	// Their consumes are flagged now, as this test's: the test before it was
	// drained since (the replay drains it after the pool call), and this
	// test's drain reads them. One this test does not own was answered for
	// a test that did not open next (one the replay could not open): it is
	// no consume of this test's, and is not flagged as one.
	for _, a := range answered {
		if v.carried[a.owned.Name] {
			carried := carriedPII[a.owned.Name]
			m.noteExactServedRelaxed(a.owned, a.served, carried, piiRelaxedTestIf(carried, test))
		} else if m.logger != nil {
			m.logger.Debug("a call answered in the gap as the next test's is not this test's, which opened instead",
				zap.String("mock", a.owned.Name), zap.String("test", test))
		}
	}
}

// aheadAnswer is a mock a pool view answered as the next test's (its ahead):
// the view's copy and the copy it answered with.
type aheadAnswer struct{ owned, served *models.Mock }

// closeAhead closes the view being served, if it is a pool view that answers
// the next test's mocks in flight when it began (ServeExactPool's ahead), and
// returns those that answered, in the order they did, and the names of all of
// them. It closes the view whatever of its ahead the view answered, all, some
// or none, in the same hold of its lock as the read, so no consume lands
// between the read and the next view: one that comes in between waits for the
// next view (closedWait), and is settled there.
func (m *MockManager) closeAhead() (answered []aheadAnswer, ahead []string) {
	// A close changes nothing a snapshot of the round reads (its answers are
	// final under the view's own lock, which every consume checks closed
	// under): what moves the round is the install that follows.
	prev := m.exact.view.Load()
	if prev == nil || prev.test != "" || len(prev.owned) == 0 {
		return nil, nil
	}
	// One hold, released by its defer even if a test's seam in it stops
	// the goroutine.
	func() {
		prev.mu.Lock()
		defer prev.mu.Unlock()
		prev.closed = true
		answered = make([]aheadAnswer, 0, len(prev.order))
		for _, i := range prev.order {
			answered = append(answered, aheadAnswer{owned: prev.owned[i], served: prev.served[i]})
		}
		ahead = make([]string, 0, len(prev.owned))
		for _, mk := range prev.owned {
			ahead = append(ahead, mk.Name)
		}
		if m.exact.aheadLocked != nil {
			m.exact.aheadLocked(prev)
		}
	}()
	if m.exact.aheadRead != nil {
		m.exact.aheadRead(prev)
	}
	return answered, ahead
}

// addOwned files owned into v as the mocks it answers, each at most once:
// the manager's copies, in owned's order.
func (v *exactView) addOwned(owned []*models.Mock) {
	v.add(owned, false)
}

// addShared files cands into v after its own, as the shared recordings it
// answers (exactView.cand): each copy says so (TestModeInfo.Concurrent). One v
// files already is left as it is.
func (v *exactView) addShared(cands []*models.Mock) {
	v.add(cands, true)
}

// orderUndatedCandsUsedOutsideLast places undated candidate recordings already
// served outside tests (app start or between tests) after unused candidates
// without removing them, so a test prefers an unused undated recording while a
// single recording shared across app start and a test still answers both.
// Non-delivery LifetimePerTest recordings consumed only before the first test
// (e.g. by a readiness gate or app-start probe) stay in recorded order so the
// first test receives them first; between-test consumes after the first test
// opened still move behind unused candidates. Used candidates remain in
// recorded order.
func (m *MockManager) orderUndatedCandsUsedOutsideLast(cands []*models.Mock) []*models.Mock {
	if len(cands) < 2 {
		return cands
	}
	epoch := m.stagingEpoch.Load()
	if !m.exact.outside.anyUsedOutsideForOrder(epoch) {
		return cands
	}
	var unused, usedOutside []*models.Mock
	for idx, mk := range cands {
		if mk != nil && mk.Name != "" && mk.Spec.ReqTimestampMock.IsZero() &&
			m.shouldMoveUndatedCandUsedOutside(mk, epoch) {
			if unused == nil {
				unused = make([]*models.Mock, idx, len(cands))
				copy(unused, cands[:idx])
			}
			usedOutside = append(usedOutside, mk)
			continue
		}
		if unused != nil {
			unused = append(unused, mk)
		}
	}
	if len(usedOutside) == 0 {
		return cands
	}
	return append(unused, usedOutside...)
}

func (m *MockManager) shouldMoveUndatedCandUsedOutside(mk *models.Mock, epoch uint64) bool {
	if mk.TestModeInfo.Lifetime == models.LifetimePerTest && !models.IsMessageDelivery(mk) {
		return m.exact.outside.usedAfterStartForOrder(mk.Name, epoch)
	}
	return m.exact.outside.usedOutsideForOrder(mk.Name, epoch)
}

// isCand reports whether owned position i is a shared recording.
func (v *exactView) isCand(i int) bool {
	return i < len(v.cand) && v.cand[i]
}

// isConcurrentCandName reports whether name is held in this open test view
// solely as a shared Concurrent candidate (v.cand[pos] == true), not directly
// owned by v.test.
func (v *exactView) isConcurrentCandName(name string) bool {
	if v == nil || v.test == "" || name == "" {
		return false
	}
	pos, ok := v.index[name]
	return ok && v.isCand(pos)
}

// takenValid reports whether the install-time v.taken snapshot is still valid
// for the current staging epoch (false once stagingEpoch advances).
func (v *exactView) takenValid() bool {
	return v.taken != nil && (v.epoch == nil || v.epoch.Load() == v.installed.Epoch)
}

// takenByOther reports whether owned position i was already consumed by
// another test in the current staging, or is a non-series message delivery
// already spent in outsideState.deliveryUsed (by an earlier pause or another
// test's claim). Checks the install-time snapshot first (lock-free while the
// staging epoch matches install), then live claims and deliveryUsed.
func (v *exactView) takenByOther(i int) bool {
	if v.takenValid() && i >= 0 && i < len(v.taken) && v.taken[i] {
		return true
	}
	if v.epoch != nil && v.claims.takenByOther(v.epoch.Load(), v.owned[i].Name, v.test, v.isCand(i)) {
		return true
	}
	return v.deliveryTakenOutside(i)
}

// deliveryTakenOutside reports whether owned position i is a non-series
// message delivery already held in outsideState.deliveryUsed by an outside
// pause consume or by another test's claim in the current staging epoch.
func (v *exactView) deliveryTakenOutside(i int) bool {
	if i < 0 || i >= len(v.owned) || v.outside == nil || v.epoch == nil {
		return false
	}
	e := v.epoch.Load()
	st := v.outside.cur.Load()
	if st == nil || st.epoch != e || st.deliveryUsedN.Load() == 0 {
		return false
	}
	mk := v.owned[i]
	if mk == nil || mk.Name == "" || !models.IsMessageDelivery(mk) {
		return false
	}
	if v.series != nil && v.series.Load().has(mk.Name) {
		return false
	}
	return st.deliveryUsedByOther(mk.Name, v.test)
}

// add files mocks into v as the mocks it answers, each at most once: the
// manager's copies, in mocks' order, marked shared when shared is set.
func (v *exactView) add(owned []*models.Mock, shared bool) {
	for _, mk := range owned {
		if mk == nil || mk.Name == "" {
			continue
		}
		if _, dup := v.index[mk.Name]; dup {
			continue
		}
		v.session = append(v.session, mk.TestModeInfo.Lifetime == models.LifetimeSession)
		c := mk.ShallowCopy()
		// Served as a per-test mock, consumed once, whatever lifetime its
		// kind derives: every parser consumes a per-test mock through one
		// of the doors exact serving holds.
		c.TestModeInfo.Lifetime = models.LifetimePerTest
		c.TestModeInfo.LifetimeDerived = true
		c.TestModeInfo.Consume = models.ConsumeReuse
		c.TestModeInfo.IsFiltered = true
		c.TestModeInfo.ID = len(v.owned)
		c.TestModeInfo.SortOrder = int64(len(v.owned)) + 1
		c.TestModeInfo.ServedIn = v.gen
		c.TestModeInfo.Concurrent = shared
		c.MarkPooled()
		v.index[c.Name] = len(v.owned)
		v.owned = append(v.owned, c)
	}
}

// addTrailing files trailing into v's separate ended-test trailing list,
// skipping nil entries, duplicates, and any name already held in v.owned.
func (v *exactView) addTrailing(trailing []*models.Mock) {
	for _, mk := range trailing {
		if mk == nil || mk.Name == "" {
			continue
		}
		if _, dup := v.index[mk.Name]; dup {
			continue
		}
		if _, dup := v.trailingIndex[mk.Name]; dup {
			continue
		}
		c := mk.ShallowCopy()
		c.TestModeInfo.Lifetime = models.LifetimePerTest
		c.TestModeInfo.LifetimeDerived = true
		c.TestModeInfo.Consume = models.ConsumeReuse
		c.TestModeInfo.IsFiltered = true
		c.TestModeInfo.ID = len(v.trailing)
		c.TestModeInfo.SortOrder = int64(len(v.trailing)) + 1
		c.TestModeInfo.ServedIn = v.gen
		c.MarkPooled()
		if v.trailingIndex == nil {
			v.trailingIndex = make(map[string]int, len(trailing))
		}
		v.trailingIndex[c.Name] = len(v.trailing)
		v.trailing = append(v.trailing, c)
	}
}

// SetPoolNames installs the names the replay's scope table puts in a pool
// slice, of every key (keploy mock replay under the proven switch: the mocks
// its recording made while no test was open). InPool reads them; a replay
// that sends an empty table installs an empty set, which says no mock is the
// pool's.
func (m *MockManager) SetPoolNames(names []string) {
	set := make(map[string]struct{}, len(names))
	for _, n := range names {
		if n != "" {
			set[n] = struct{}{}
		}
	}
	m.exact.poolNames.Store(&set)
}

// SetRecordingTimes sets where the teardown bound (teardownAfter) reads the
// staged set's recordings the trees do not hold: src visits every recording
// the agent keeps on disk, staged or not, with its name, its place
// (models.PlaceOf), whether it is protocol-phase and its clock
// (models.Origin.Clock, "" for none), decoding none
// (DiskMocks.RangeTimes); nil for none, when every one is in the trees.
// keploy mock replay's staging reads no test's own recording (each test
// reads its own as it opens), and the bound is the latest of them: from the
// trees alone it is told by none. The agent sets it as it stages a set.
func (m *MockManager) SetRecordingTimes(src func(visit func(name string, place time.Time, protocolPhase bool, clock string) bool) error) {
	m.exact.times.Store(&recordingTimes{src: src})
}

// recordingTimes is where the teardown bound reads the times of the set's
// recordings the trees do not hold (SetRecordingTimes). A new one is stored
// on every set, so the bound cached under an older one is read again.
type recordingTimes struct {
	src func(visit func(name string, place time.Time, protocolPhase bool, clock string) bool) error
}

// SetPoolOwners installs, of the replay's scope table, the key of the test
// process whose tests list each mock (keploy mock replay under the proven
// switch): a test's key is its ID's path where that path is the key of a
// pool slice (the agent's teardownOwners), and a mock no one known key's
// tests list is "". It bounds each test process's teardown (teardownAfter):
// a recording only another process's tests list is no bound of this one's.
// The agent installs it before the pool names of the same table.
func (m *MockManager) SetPoolOwners(owners map[string]string) {
	cp := make(map[string]string, len(owners))
	for n, k := range owners {
		if n != "" {
			cp[n] = k
		}
	}
	m.exact.poolOwners.Store(&cp)
	m.setColdPoolOwners(cp)
}

// SetPoolTests installs, of the replay's scope table, the mocks each test
// lists (test ID -> names; keploy mock replay under the proven switch). It
// tells the teardown bound (teardownBy) the run of a test's recording on no
// clock: the run that recorded the test, whose clock its other recordings
// are on. The agent installs it with the owners, before the pool names.
func (m *MockManager) SetPoolTests(table map[string][]string) {
	t := &poolTests{lists: make(map[string][]string, len(table)), of: map[string][]string{}}
	for id, names := range table {
		t.lists[id] = append([]string(nil), names...)
		for _, n := range names {
			t.of[n] = append(t.of[n], id)
		}
	}
	m.exact.poolTests.Store(t)
}

// SetPoolTrails installs, of the replay's scope table, the test each
// worker-scope recording trails (models.ScopeTableReq.Trails: recording name
// -> test ID; keploy mock replay under the proven switch). The learn step
// reads it through TrailOf. The agent installs it with the scope table's
// tests (SetPoolTests); none leaves the set none, never the previous set's.
func (m *MockManager) SetPoolTrails(trails map[string]string) {
	cp := make(map[string]string, len(trails))
	for n, test := range trails {
		if n != "" {
			cp[n] = test
		}
	}
	m.exact.poolTrails.Store(&cp)
}

// SetPoolSources installs, of the replay's scope table, by recording name,
// the sources rules declared in keploy.yml give fields of its request
// (models.ScopeTableReq.Sources; keploy mock replay under the proven
// switch). The learn step reads them through SourcesOf. None leaves the set
// none, never the previous set's.
func (m *MockManager) SetPoolSources(sources map[string][]models.DeclaredSource) {
	cp := make(map[string][]models.DeclaredSource, len(sources))
	for n, of := range sources {
		if n != "" && len(of) > 0 {
			cp[n] = slices.Clone(of)
		}
	}
	m.exact.poolSources.Store(&cp)
}

var _ integrations.DeclaredSourcesOf = (*MockManager)(nil)

// SourcesOf implements integrations.DeclaredSourcesOf: the sources rules
// declared in keploy.yml give fields of the request of the recording named
// mock (SetPoolSources), a copy; none for a recording no rule declares one
// of, and until a replay sent them.
func (m *MockManager) SourcesOf(mock string) []models.DeclaredSource {
	sources := m.exact.poolSources.Load()
	if sources == nil {
		return nil
	}
	return slices.Clone((*sources)[mock])
}

var _ integrations.SourcesDeclarer = (*MockManager)(nil)

// DeclaresSources implements integrations.SourcesDeclarer: whether the
// replay's scope table gives any recording a declared source
// (SetPoolSources, which keeps only names with one); false until a replay
// sent them.
func (m *MockManager) DeclaresSources() bool {
	sources := m.exact.poolSources.Load()
	return sources != nil && len(*sources) > 0
}

// SetPoolTimeForm installs, of the replay's scope table, whether the learn
// step checks a changed time by its form alone, the time default
// (models.ScopeTableReq.TimeForm; keploy mock replay under the proven
// switch). The learn step reads it through TimeForm. Every table sets it,
// off too: a set never keeps the previous set's.
func (m *MockManager) SetPoolTimeForm(on bool) {
	m.exact.poolTimeForm.Store(on)
}

var _ integrations.TimeFormReader = (*MockManager)(nil)

// TimeForm implements integrations.TimeFormReader: whether the replay's
// scope table turned the time default on (SetPoolTimeForm); off until a
// replay did.
func (m *MockManager) TimeForm() bool {
	return m.exact.poolTimeForm.Load()
}

// seriesIndex is a replay's series of worker-scope recordings a declared
// rule placed (models.ScopeTableReq.Series): every recording of one series
// answers one request with one answer.
type seriesIndex struct {
	// of is each recording's series and whether it is the series'
	// last-placed recording.
	of map[string]seriesMember
	// members is, by series, its recordings in placement order.
	members map[string][]string
}

type seriesMember struct {
	id   string
	last bool
	// once is that the member's series answers once in a run (SetPoolOnce):
	// each recording once in the staging, wherever its call lands
	// (answersOnce), so its last-placed recording answers no repeat: the
	// answer-once check refuses a second consume, and hides the recording
	// from the reads, before againIn is asked.
	once bool
}

// SetPoolSeries installs, of the replay's scope table, the series the
// worker-scope recordings a declared rule placed belong to
// (models.ScopeTableReq.Series: series -> recording names in placement
// order). Inside the windows each recording answers at most once, as the
// rest of the worker scope does, until every recording of its series has
// answered there; from then on the series' last-placed recording answers
// each repeat of the call (seriesIndex.againIn). Between tests they answer
// again, as the rest of the worker scope does, and a trail move's
// answer-once rule (outsideState.trailUsed) does not hold them. A name in
// two series is held by the first in series order; an empty name is
// skipped. None leaves the set none, never the previous set's.
func (m *MockManager) SetPoolSeries(series map[string][]string) {
	idx := &seriesIndex{of: map[string]seriesMember{}, members: map[string][]string{}}
	var once map[string]bool
	if p := m.exact.poolOnce.Load(); p != nil {
		once = *p
	}
	ids := make([]string, 0, len(series))
	for id := range series {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		var names []string
		for _, n := range series[id] {
			if _, dup := idx.of[n]; n == "" || dup {
				continue
			}
			idx.of[n] = seriesMember{id: id, once: once[id]}
			names = append(names, n)
		}
		if len(names) == 0 {
			continue
		}
		idx.of[names[len(names)-1]] = seriesMember{id: id, last: true, once: once[id]}
		idx.members[id] = names
	}
	m.exact.poolSeries.Store(idx)
}

// SetPoolOnce installs, of the replay's scope table, the series whose
// recordings each answer once in the run (models.ScopeTableReq.Once): the
// next SetPoolSeries marks their members once (seriesMember.once), so the
// agent sends these first. Each such recording answers one call in the
// staging, in a test's window or between tests, through any door, and never
// again; no last-placed recording answers a repeat. None leaves the set
// none, never the previous set's.
func (m *MockManager) SetPoolOnce(once []string) {
	set := make(map[string]bool, len(once))
	for _, id := range once {
		if id != "" {
			set[id] = true
		}
	}
	m.exact.poolOnce.Store(&set)
}

// answersOnceIn is answersOnce evaluated against an already-loaded poolTrails
// map so callers that check and commit see one consistent snapshot.
func answersOnceIn(trails *map[string]string, series *seriesIndex, name string) bool {
	if series.once(name) {
		return true
	}
	if trails == nil {
		return false
	}
	_, ok := (*trails)[name]
	return ok && !series.has(name)
}

// answersOnce reports whether name answers one call in the staging,
// wherever it lands (outsideState.trailUsed): a recording a trail move put
// in the worker scope that no declared rule's series holds, or a recording
// of a once series (seriesMember.once).
func answersOnce(trails *atomic.Pointer[map[string]string], series *seriesIndex, name string) bool {
	if trails == nil {
		return series.once(name)
	}
	return answersOnceIn(trails.Load(), series, name)
}

// once reports whether name is a recording of a once series of s.
func (s *seriesIndex) once(name string) bool {
	return s != nil && s.of[name].once
}

var _ integrations.OnceChains = (*MockManager)(nil)

// OnceLink implements integrations.OnceChains: where the recording named
// name stands in its once series (SetPoolOnce, SetPoolSeries), in
// placement order, which is a declared chain's order on its connection and
// then the covered call's. false for a recording of no once series.
func (m *MockManager) OnceLink(name string) (integrations.OnceLink, bool) {
	return m.exact.poolSeries.Load().link(name)
}

// link is OnceLink of s.
func (s *seriesIndex) link(name string) (integrations.OnceLink, bool) {
	if !s.once(name) {
		return integrations.OnceLink{}, false
	}
	// SetPoolSeries files a name in of only with its series' members.
	id := s.of[name].id
	names := s.members[id]
	i := slices.Index(names, name)
	l := integrations.OnceLink{Series: id, First: i == 0}
	if i+1 < len(names) {
		l.Next = names[i+1]
	}
	return l, true
}

// has reports whether name is a recording of a series of s.
func (s *seriesIndex) has(name string) bool {
	if s == nil {
		return false
	}
	_, ok := s.of[name]
	return ok
}

// againIn reports whether name is its series' last-placed recording and
// every recording of the series answered a call in the windows of st
// (outsideState.inTests): name then answers each repeat of the call there.
// Its answer is the series' one answer (a series of two answers is never
// placed), so a repeat the application makes because the replay is slower
// than the record never misses, and how many it makes does not move what
// a window is answered.
func (s *seriesIndex) againIn(st *outsideState, name string) bool {
	if s == nil || st == nil {
		return false
	}
	mem := s.of[name] // a name of no series is the zero member, never the last
	if !mem.last || mem.once {
		return false
	}
	for _, n := range s.members[mem.id] {
		if _, used := st.inTests.Load(n); !used {
			return false
		}
	}
	return true
}

// countRepeat counts one call series' last-placed recording answered again
// (outsideState.seriesRepeats).
func (st *outsideState) countRepeat(series string) {
	n, _ := st.seriesRepeats.LoadOrStore(series, new(atomic.Int64))
	n.(*atomic.Int64).Add(1)
}

// SeriesRepeats is, by series, how many calls in the windows of the
// current staging its last-placed recording answered past the series'
// recorded count (SetPoolSeries). nil when none did.
func (m *MockManager) SeriesRepeats() map[string]int64 {
	st := m.exact.outside.cur.Load()
	if st == nil || st.epoch != m.stagingEpoch.Load() {
		return nil
	}
	var out map[string]int64
	st.seriesRepeats.Range(func(k, v any) bool {
		if out == nil {
			out = map[string]int64{}
		}
		out[k.(string)] = v.(*atomic.Int64).Load()
		return true
	})
	return out
}

var _ integrations.TrailedTests = (*MockManager)(nil)

// TrailOf implements integrations.TrailedTests: the test the recording
// named mock trails (SetPoolTrails) and the mocks that test lists in the
// same scope table (SetPoolTests). The zero Trail for a recording that
// trails no test, for a test the table does not list, and until a replay
// sent both: such a call reads only its own test's places.
func (m *MockManager) TrailOf(mock string) learn.Trail {
	return trailIn(scopeTrails{trails: m.exact.poolTrails.Load(), tests: m.exact.poolTests.Load()}, mock)
}

// trailIn is the test the recording named mock trails by s, with the mocks
// that test lists there (TrailOf); the zero Trail where s tells none.
func trailIn(s scopeTrails, mock string) learn.Trail {
	trails, tests := s.trails, s.tests
	if trails == nil || tests == nil {
		return learn.Trail{}
	}
	test := (*trails)[mock]
	names, ok := tests.lists[test]
	if test == "" || !ok {
		return learn.Trail{}
	}
	return learn.Trail{Test: test, Mocks: append([]string(nil), names...)}
}

// poolTests is a scope table as the teardown bound reads it
// (SetPoolTests): the names each test lists (lists) and the tests that list
// each name (of).
type poolTests struct {
	lists map[string][]string
	of    map[string][]string
}

// isPoolRecording reports whether name belongs to any pool or worker slice
// known to m or v (SetPoolNames, lastPool, v.pool, v.preSendPool.pool, or
// v.workerSrc).
func (m *MockManager) isPoolRecording(v *exactView, name string) bool {
	if name == "" {
		return false
	}
	if set := m.exact.poolNames.Load(); set != nil {
		if _, ok := (*set)[name]; ok {
			return true
		}
	}
	if last := m.exact.lastPool.Load(); last != nil && last.has(name) {
		return true
	}
	if v != nil {
		if _, ok := v.pool[name]; ok {
			return true
		}
		if v.preSendPool != nil {
			if _, ok := v.preSendPool.pool[name]; ok {
				return true
			}
		}
		if v.workerSrc.has(name) {
			return true
		}
	}
	return false
}

// InPool reports whether mk is the pool's by the scope table SetPoolNames
// installed (integrations.PoolMembership); known is false until one was. A
// mock is named once in a recording, and the table is the running
// recording's.
func (m *MockManager) InPool(mk *models.Mock) (pool, known bool) {
	return m.inPoolIn(m.activeReadView(), mk)
}

// resolveMockForAppStartCheck resolves a name-only probe (zero timestamps,
// e.g. &models.Mock{Name: name}) to its real staged recording across live
// views, outsideState, resident trees, and off-heap disk windows so app-start
// visibility checks (InPool, IsAppStartHidden) never treat a later-pause
// per-test recording as untimed.
func (m *MockManager) resolveMockForAppStartCheck(v *exactView, mk *models.Mock) *models.Mock {
	if m == nil || mk == nil || mk.Name == "" {
		return nil
	}
	name := mk.Name
	kind := mk.Kind
	if v != nil && v.index != nil {
		if pos, ok := v.index[name]; ok && pos >= 0 && pos < len(v.owned) {
			if cand := v.owned[pos]; cand != nil && (kind == "" || cand.Kind == kind) {
				return cand
			}
		}
	}
	if st := m.outsideNow(); st != nil && st.epoch == m.stagingEpoch.Load() {
		if cand := st.lookupStaged(name); cand != nil && (kind == "" || cand.Kind == kind) {
			return cand
		}
	}
	for _, tr := range []*TreeDb{m.startupTree(), m.filteredTree(), m.unfilteredTree()} {
		if tr == nil {
			continue
		}
		if cand, indexed := tr.findByNameAndKind(name, kind); indexed {
			if cand != nil {
				return cand
			}
			continue
		}
		for _, cand := range m.treeValues(tr, kind) {
			if cand != nil && cand.Name == name && (kind == "" || cand.Kind == kind) {
				return cand
			}
		}
	}
	if pw := m.activeExactPoolWindow(); pw != nil && pw.store != nil {
		if meta, ok, err := pw.store.LookupEntryMetaByName(name); err == nil && ok && (kind == "" || meta.Kind == kind) {
			if decoded, derr := pw.store.DecodeOffHeapMeta(meta); derr == nil && decoded != nil {
				return decoded
			}
		}
	}
	if w := m.activeUnfilteredWindow(); w != nil && w.store != nil {
		if meta, ok, err := w.store.LookupEntryMetaByName(name); err == nil && ok && (kind == "" || meta.Kind == kind) {
			if decoded, derr := w.store.DecodeOffHeapMeta(meta); derr == nil && decoded != nil {
				return decoded
			}
		}
	}
	return nil
}

func (m *MockManager) inPoolIn(v *exactView, mk *models.Mock) (pool, known bool) {
	set := m.exact.poolNames.Load()
	if set == nil || mk == nil {
		return false, false
	}
	_, pool = (*set)[mk.Name]
	if pool && v != nil && v.atAppStart && v.startSchedule.Len() > 0 {
		check := mk
		if check.Spec.ReqTimestampMock.IsZero() && check.Spec.ResTimestampMock.IsZero() && check.Name != "" {
			if resolved := m.resolveMockForAppStartCheck(v, check); resolved != nil {
				check = resolved
			}
		}
		if !v.isReusableWorkerMock(check) && v.isLaterPauseAtAppStart(check) {
			return false, true
		}
	}
	return pool, true
}

var _ integrations.PoolMembership = (*MockManager)(nil)

// ServeExactPool turns exact serving on, or keeps it on, with no test open:
// the pool slice names, of key, answers beside the protocol-phase mocks.
// ahead, when given, is the next test's mocks that were in flight when it
// began (models.ExactServing.Ahead): recorded in the gap before its window,
// answered once it had begun. They answer now too, each at most once, as that
// test's mocks: one answered so counts as answered when the test opens
// (ServeExactTest), and the replay judges it with the test.
//
// A pool view that replaces one which already answered some of its ahead
// keeps those it names too answered, and what they bound: no call is answered
// twice. One it does not name was answered for a test that did not open next
// (one the replay could not open): it is no consume of the next test's, and is
// not flagged as one (ServeExactTest).
func (m *MockManager) ServeExactPool(key string, names []string, ahead ...*models.Mock) {
	m.ServeExactPoolWithTrailing(key, names, ahead, nil)
}

// ServeExactPoolWithTrailing is ServeExactPool with trailing carrying the
// ended test's unused eligible recordings in a list separate from ahead.
// Trailing recordings are never returned by OutsideTestPool's ahead or
// GetFilteredMocks; they are exposed only via OutsideTrailingPool and each
// answers at most once in the staging via exactClaims without being carried
// into the next test.
func (m *MockManager) ServeExactPoolWithTrailing(key string, names []string, ahead, trailing []*models.Mock) {
	m.ClearInboundOrigin()
	m.enableTierNameIndexes()
	// The pool served after a test's view: that test has ended, and the
	// run's place reaches its end once the pool's view is in force.
	if v := m.exactView(); v != nil && v.test != "" {
		defer m.reachTest(v.test, false)
	}
	answered, _ := m.closeAhead()
	if m.exact.beforeInstall != nil {
		m.exact.beforeInstall()
	}
	var poolMap map[string]struct{}
	var shared *poolSlice
	var poolRaw []string
	if last := m.exact.lastPool.Load(); last != nil && (len(last.raw) > 0 || len(last.names) == 0) && len(last.raw) == len(names) && slices.Equal(last.raw, names) {
		poolMap = last.names
		shared = last
	}
	if poolMap == nil {
		poolMap = make(map[string]struct{}, len(names))
		for _, n := range names {
			poolMap[n] = struct{}{}
		}
		if len(names) > 0 {
			poolRaw = slices.Clone(names)
		}
	}
	v := &exactView{poolKey: key, pool: poolMap, poolShared: shared, poolRaw: poolRaw}
	kept := map[string]bool{}
	if len(ahead) > 0 || len(trailing) > 0 {
		v.gen = m.exact.gen.Add(1)
		v.claims = &m.exact.claims
	}
	if len(ahead) > 0 {
		v.index = make(map[string]int, len(ahead))
		v.addOwned(ahead)
		v.consumed = make([]bool, len(v.owned))
		v.served = make([]*models.Mock, len(v.owned))
		for _, a := range answered {
			if i, ok := v.index[a.owned.Name]; ok && !v.consumed[i] {
				v.consumed[i] = true
				v.ownedRev.Add(1)
				v.order = append(v.order, i)
				v.served[i] = a.served
				kept[a.owned.Name] = true
			}
		}
	}
	if len(trailing) > 0 {
		v.addTrailing(trailing)
		if len(v.trailing) > 0 {
			v.trailingConsumed = make([]bool, len(v.trailing))
		}
	}
	// The scope the next test's calls in flight bind in (AheadVariables)
	// starts over with what the answers kept bound.
	var bound []models.VariableBinding
	for _, b := range m.aheadVars.Snapshot() {
		if kept[b.Mock] {
			bound = append(bound, b)
		}
	}
	m.aheadVars.StartCarrying(nil, bound)
	// Installed in the variable scope in force, which the view is stamped
	// with (exactView.scope): the ended test's, which runs until the next
	// test's begins, so a call made in the pool view reads that test's
	// bindings as its own however late keploy decides it, as at zero
	// latency. No scope begins between the read and the install
	// (variables.Table.InScope holds the variables' lock, which an open
	// door's install takes first too).
	m.vars.InScope(func(scope uint64) {
		v.scope, v.scoped = scope, true
		m.installExactWith(v, func(r *roundState) {
			for _, a := range answered {
				if !kept[a.owned.Name] {
					m.exact.claims.claimOwned(v.installed.Epoch, a.owned.Name, "")
				}
			}
			if len(v.owned) > 0 {
				v.taken = m.exact.claims.snapshotTaken(v.installed.Epoch, "", v.owned, nil)
			}
			m.settleAheadLocked(r, answered, v, func(name string) (bool, bool) { return false, kept[name] })
		})
	})
	for _, a := range answered {
		if !kept[a.owned.Name] && m.logger != nil {
			m.logger.Debug("a call answered in the gap as the next test's is not the next test's: the one named did not open",
				zap.String("mock", a.owned.Name))
		}
	}
}

// ServeExactWorker names the set's worker-scope mocks its run has reached the
// place of (models.Mapping.Worker), cumulative: each view installed after it
// shows them, whether a test is open or not (agent.ExactWorkerServer). It
// installs no view itself: the next ServeExactTest or ServeExactPool does.
func (m *MockManager) ServeExactWorker(names []string) {
	m.ServeExactWorkerSkipped(names, nil)
}

// ServeExactWorkerSkipped is ServeExactWorker, with skipped the names of
// names that keploy mock replay moved to the worker scope from a test its
// gate skips: a read the app made once and kept (a token it looks up and
// caches), recorded in the skipped test's window and made now in the window
// of whichever test runs first (models.ScopeTableReq.SkippedReads). Each
// still answers at most one call in the windows of the staging, after the
// open test's own; unlike the rest of the worker scope, it also answers a
// call one more than the open test's own recordings of it (heldScope's
// background): the test that holds its own recording of the read makes the
// skipped test's too. So a read answers at most as many calls in the windows
// as the skipped test recorded it, by construction, and a call past them
// misses as one more than the test recorded. A name of skipped that names
// does not hold is no read of the worker scope.
func (m *MockManager) ServeExactWorkerSkipped(names, skipped []string) {
	m.setExactWorker(names, skipped, nil, nil)
}

// ServeExactWorkerReusable is ServeExactWorker, with reusable those names of
// names that are read-only curated-background mocks (models.CuratedBackgroundRule)
// which may serve any number of test windows in the staging without being spent
// on the first window's consume. A name in reusable that names does not hold
// is ignored.
func (m *MockManager) ServeExactWorkerReusable(names, reusable []string) {
	m.setExactWorker(names, nil, reusable, nil)
}

// ServeExactWorkerReusableRules is ServeExactWorkerReusable, with ruleReusable
// those names of names marked by user record.workerMocks rules
// (models.IsWorkerRuleEntry): each non-delivery mock may answer any number of
// test windows in the staging on exact match only.
func (m *MockManager) ServeExactWorkerReusableRules(names, curatedReusable, ruleReusable []string) {
	m.setExactWorker(names, nil, curatedReusable, ruleReusable)
}

// ExactWorkerSnapshot returns a copy of the currently active worker-scope
// names in recorded/background order plus the sorted curated-reusable and
// rule-reusable subsets. Intended for verification and diagnostics.
func (m *MockManager) ExactWorkerSnapshot() (names, reusable, ruleReusable []string) {
	rw := m.exact.worker.Load()
	if rw == nil || rw.limit == 0 || rw.store == nil {
		return nil, nil, nil
	}
	rw.store.mu.RLock()
	names = append(make([]string, 0, rw.limit), rw.store.names[:rw.limit]...)
	rw.store.mu.RUnlock()
	if len(rw.reusable) > 0 {
		reusable = slices.Sorted(maps.Keys(rw.reusable))
	}
	if len(rw.reusableRules) > 0 {
		ruleReusable = slices.Sorted(maps.Keys(rw.reusableRules))
	}
	return names, reusable, ruleReusable
}

// AddExactWorker appends newly reached worker-scope mocks onto the current
// staging's cumulative worker store without re-allocating or copying previously
// reached names.
func (m *MockManager) AddExactWorker(names, curatedReusable, ruleReusable []string) {
	if len(names) == 0 && len(curatedReusable) == 0 && len(ruleReusable) == 0 {
		return
	}
	m.enableTierNameIndexes()
	m.exact.workerMu.Lock()
	defer m.exact.workerMu.Unlock()

	prev := m.exact.worker.Load()
	var store *workerStore
	prevLimit := 0
	if prev != nil && prev.store != nil {
		store = prev.store
		prevLimit = prev.limit
	}
	if store == nil || prevLimit != len(store.names) {
		store = &workerStore{
			names: make([]string, 0, prevLimit+len(names)),
			order: make(map[string]int, prevLimit+len(names)),
		}
		if prev != nil && prev.store != nil && prevLimit > 0 {
			prev.store.mu.RLock()
			for i := 0; i < prevLimit; i++ {
				n := prev.store.names[i]
				store.order[n] = len(store.names)
				store.names = append(store.names, n)
			}
			prev.store.mu.RUnlock()
		}
	}

	store.mu.Lock()
	for _, n := range names {
		if n == "" {
			continue
		}
		if _, dup := store.order[n]; !dup {
			store.order[n] = len(store.names)
			store.names = append(store.names, n)
		}
	}
	newLimit := len(store.names)
	store.mu.Unlock()

	extendSet := func(base map[string]struct{}, added []string) (map[string]struct{}, bool) {
		if len(added) == 0 {
			return base, false
		}
		var out map[string]struct{}
		changed := false
		store.mu.RLock()
		for _, n := range added {
			idx, ok := store.order[n]
			if !ok || idx >= newLimit {
				continue
			}
			if _, exists := base[n]; exists {
				continue
			}
			if out == nil {
				out = make(map[string]struct{}, len(base)+len(added))
				for k := range base {
					out[k] = struct{}{}
				}
			}
			out[n] = struct{}{}
			changed = true
		}
		store.mu.RUnlock()
		if !changed {
			return base, false
		}
		return out, true
	}

	var prevSkipped, prevReus, prevRules map[string]struct{}
	if prev != nil {
		prevSkipped, prevReus, prevRules = prev.skippedReads, prev.reusable, prev.reusableRules
	}
	reus, reusChanged := extendSet(prevReus, curatedReusable)
	rules, rulesChanged := extendSet(prevRules, ruleReusable)
	if prev != nil && newLimit == prevLimit && !reusChanged && !rulesChanged {
		return
	}
	m.exact.worker.Store(&reachedWorker{
		store:         store,
		limit:         newLimit,
		skippedReads:  prevSkipped,
		reusable:      reus,
		reusableRules: rules,
	})
}

func sameWorkerSetStore(m map[string]struct{}, names []string, order map[string]int, limit int) bool {
	if len(m) == 0 && len(names) == 0 {
		return true
	}
	var seen map[string]struct{}
	for _, n := range names {
		idx, ok := order[n]
		if !ok || idx >= limit {
			continue
		}
		if _, ok := m[n]; !ok {
			return false
		}
		if seen == nil {
			seen = make(map[string]struct{}, len(m))
		}
		seen[n] = struct{}{}
	}
	return len(seen) == len(m)
}

func filterWorkerSubset(names []string, order map[string]int, limit int) map[string]struct{} {
	if len(names) == 0 || limit == 0 {
		return nil
	}
	var out map[string]struct{}
	for _, n := range names {
		if idx, ok := order[n]; ok && idx < limit {
			if out == nil {
				out = make(map[string]struct{}, len(names))
			}
			out[n] = struct{}{}
		}
	}
	return out
}

func (m *MockManager) setExactWorker(names, skipped, reusable, ruleReusable []string) {
	m.enableTierNameIndexes()
	m.exact.workerMu.Lock()
	defer m.exact.workerMu.Unlock()

	prev := m.exact.worker.Load()
	if prev != nil && prev.store != nil && len(names) >= prev.limit && prev.limit == len(prev.store.names) {
		prev.store.mu.RLock()
		prefixMatch := true
		for i := 0; i < prev.limit; i++ {
			if prev.store.names[i] != names[i] {
				prefixMatch = false
				break
			}
		}
		if prefixMatch && len(names) == prev.limit &&
			sameWorkerSetStore(prev.skippedReads, skipped, prev.store.order, prev.limit) &&
			sameWorkerSetStore(prev.reusable, reusable, prev.store.order, prev.limit) &&
			sameWorkerSetStore(prev.reusableRules, ruleReusable, prev.store.order, prev.limit) {
			prev.store.mu.RUnlock()
			return
		}
		prev.store.mu.RUnlock()

		if prefixMatch && prev.limit > 0 {
			store := prev.store
			store.mu.Lock()
			for i := prev.limit; i < len(names); i++ {
				n := names[i]
				if n == "" {
					continue
				}
				if _, dup := store.order[n]; !dup {
					store.order[n] = len(store.names)
					store.names = append(store.names, n)
				}
			}
			newLimit := len(store.names)
			var reads, reus, rules map[string]struct{}
			if sameWorkerSetStore(prev.skippedReads, skipped, store.order, newLimit) {
				reads = prev.skippedReads
			} else {
				reads = filterWorkerSubset(skipped, store.order, newLimit)
			}
			if sameWorkerSetStore(prev.reusable, reusable, store.order, newLimit) {
				reus = prev.reusable
			} else {
				reus = filterWorkerSubset(reusable, store.order, newLimit)
			}
			if sameWorkerSetStore(prev.reusableRules, ruleReusable, store.order, newLimit) {
				rules = prev.reusableRules
			} else {
				rules = filterWorkerSubset(ruleReusable, store.order, newLimit)
			}
			store.mu.Unlock()
			if newLimit == prev.limit &&
				maps.Equal(prev.skippedReads, reads) &&
				maps.Equal(prev.reusable, reus) &&
				maps.Equal(prev.reusableRules, rules) {
				return
			}
			m.exact.worker.Store(&reachedWorker{
				store:         store,
				limit:         newLimit,
				skippedReads:  reads,
				reusable:      reus,
				reusableRules: rules,
			})
			return
		}
	}
	if len(names) == 0 {
		if prev == nil || prev.limit == 0 {
			return
		}
		m.exact.worker.Store(&reachedWorker{})
		return
	}

	store := &workerStore{
		names: make([]string, 0, len(names)),
		order: make(map[string]int, len(names)),
	}
	for _, n := range names {
		if n == "" {
			continue
		}
		if _, dup := store.order[n]; !dup {
			store.order[n] = len(store.names)
			store.names = append(store.names, n)
		}
	}
	limit := len(store.names)
	reads := filterWorkerSubset(skipped, store.order, limit)
	reus := filterWorkerSubset(reusable, store.order, limit)
	rules := filterWorkerSubset(ruleReusable, store.order, limit)
	if prev != nil && prev.limit == limit && prev.store != nil {
		prev.store.mu.RLock()
		sameNames := limit == len(prev.store.names) && slices.Equal(prev.store.names, store.names)
		prev.store.mu.RUnlock()
		if sameNames &&
			maps.Equal(prev.skippedReads, reads) &&
			maps.Equal(prev.reusable, reus) &&
			maps.Equal(prev.reusableRules, rules) {
			return
		}
	}
	m.exact.worker.Store(&reachedWorker{
		store:         store,
		limit:         limit,
		skippedReads:  reads,
		reusable:      reus,
		reusableRules: rules,
	})
}

// installExact makes v the view, then tells every parser that keeps an index
// of what it read that what it may read changed: every kind's revision moves,
// and so does the window signal. v is complete as it is published: what the
// door installing it gives it (its test and its mocks; on a test's view,
// its stamp, the claims a shared recording is answered under, its mocks the
// pool view before it answered in the gap (consumed, order, carried) and its
// mocks that pool view served as its calls in flight, answered or not
// (inFlight); on a concurrent door's view, which of its mocks are shared; on
// a pool view, its pool names, and, when it replaces a pool view that
// answered some of the calls in flight it names too, those kept answered
// (consumed, order, served)) and what this gives it from the manager (the
// outside answers, the staging epoch, the worker set and the round's
// generation) are all set before the swap that publishes it.
func (m *MockManager) installExact(v *exactView) { m.installExactWith(v, nil) }

// installExactWith is installExact that runs under, when not nil, holding the
// round lock in the step that moves the round's generation and swaps v in:
// what it changes is seen by a snapshot with v, never before it.
func (m *MockManager) installExactWith(v *exactView, under func(r *roundState)) {
	v.outside, v.epoch, v.kept, v.trails = &m.exact.outside, &m.stagingEpoch, &m.exact.kept, &m.exact.poolTrails
	v.claims = &m.exact.claims
	v.series = &m.exact.poolSeries
	v.startupCutoffFn = m.StartupCutoff
	v.bgPtr = &m.background
	if v.test == "" {
		key := v.poolKey
		m.exact.poolCursor.Store(&key)
		last := m.exact.lastPool.Load()
		if last == nil || (last != v.poolShared && !maps.Equal(last.names, v.pool)) {
			last = &poolSlice{names: v.pool, raw: v.poolRaw}
			m.exact.lastPool.Store(last)
		}
		v.poolSrc = last
	} else if v.poolKey == "" {
		if p := m.exact.poolCursor.Load(); p != nil {
			v.poolKey = *p
		}
	}
	// A pool view carries the slice the tests after it show too: it shows
	// none of it in a test's way (sharesRest reads it in a test alone), but
	// its ident is then theirs, so it leaves their shared number to the next
	// test (sharedViews).
	if models.SessionCallsDeclared() {
		v.declared = m.exact.lastPool.Load()
	}
	w := m.exact.worker.Load()
	v.workerSrc = w
	if w != nil {
		v.skippedReads, v.reusableWorker, v.reusableWorkerRules = w.skippedReads, w.reusable, w.reusableRules
	}
	// A test's view is never a staging's: a test opens once its set is staged.
	v.staging = v.test == "" && m.exact.staging.Load()
	// Under the background rules the view orders its worker scope as the
	// agent placed it, and shows the pool in a test (exact_background.go).
	// servedBackground decides whether the view serves them.
	if bg, _ := m.servedBackground(v); bg != nil {
		v.bg = bg
	}
	// Sample the set's app-start window schedule before lockRound so swapMu
	// always precedes round.mu (exact_round.go lock order). Mock replay
	// (non-default poolKey) and strictMockWindow opt-out leave startSchedule nil.
	var startSched *models.WindowSchedule
	if !m.exact.fired.Load() && ((v.test == "" && isDefaultPoolKey(v.poolKey)) || v.preSendPool != nil) && !m.StrictMockWindowOptedOut() {
		startSched = m.startPlaceSchedule(v.preSendPool != nil)
	}
	// The generation moves, and the learn tracker's open test is bound to a
	// test's view, before the view is visible: holding the round lock, which
	// every snapshot reads under.
	m.lockRound()
	r := &m.exact.round
	r.boundary("a view was installed")
	wasFired := m.exact.fired.Load()
	v.atAppStart = v.test == "" && !wasFired
	if v.atAppStart && isDefaultPoolKey(v.poolKey) {
		v.startSchedule = startSched
	}
	v.round = r.gen
	v.viewID = nextExactViewID.Add(1)
	v.pass = r.pass
	v.installed = integrations.RoundAt{Epoch: m.stagingEpoch.Load(), Gen: r.gen, Bounds: r.bounds}
	m.exact.shared.of(v, w, m.background.Load().at(v.installed.Epoch))
	if v.test != "" {
		r.bindLocked(v)
	}
	if under != nil {
		under(r)
	}
	if v.test == "" {
		v.undatedClaimed = m.exact.claims.snapshotUndatedClaimed(v.installed.Epoch)
		v.poolOwnedClaimed = m.exact.claims.snapshotPoolOwnedClaimed(v.installed.Epoch, v.pool)
	}
	if psp := v.preSendPool; psp != nil {
		psp.viewID = nextExactViewID.Add(1)
		psp.outside, psp.epoch, psp.kept, psp.trails = v.outside, v.epoch, v.kept, v.trails
		psp.series, psp.startupCutoffFn = v.series, v.startupCutoffFn
		psp.bgPtr = v.bgPtr
		psp.declared = v.declared
		psp.workerSrc = v.workerSrc
		psp.skippedReads, psp.reusableWorker, psp.reusableWorkerRules = v.skippedReads, v.reusableWorker, v.reusableWorkerRules
		if len(psp.pool) > 0 {
			if last := m.exact.lastPool.Load(); last != nil && maps.Equal(last.names, psp.pool) {
				psp.poolSrc = last
			}
		}
		psp.bg = v.bg
		psp.round, psp.installed = v.round, v.installed
		psp.scope, psp.scoped = v.scope, v.scoped
		psp.atAppStart = !wasFired
		if psp.atAppStart && isDefaultPoolKey(psp.poolKey) {
			psp.startSchedule = startSched
		}
		if len(psp.owned) > 0 {
			psp.taken = m.exact.claims.snapshotTaken(v.installed.Epoch, "", psp.owned, nil)
		}
		psp.undatedClaimed = m.exact.claims.snapshotUndatedClaimed(v.installed.Epoch)
		psp.poolOwnedClaimed = m.exact.claims.snapshotPoolOwnedClaimed(v.installed.Epoch, psp.pool)
	}
	if m.exact.beforePublish != nil {
		m.exact.beforePublish(v)
	}
	// The test's cursors exist before its view is published, so a call
	// that reads the new view never has its commit refused for want of
	// them (a lost served mark would answer its recording again). No row
	// pins this order: it needs a hook between the two steps, and a call
	// reading the view between them is concurrency only.
	if v.test != "" {
		m.openTestCursors(v.gen)
	}
	m.exact.piiMaskedServed.Store(false)
	m.exact.deliveredFakes.Store(nil)
	swapOutside := v.test == "" || v.preSendPool != nil
	if swapOutside {
		// Bracket the view swap with a non-cacheable seqlock
		// (outsidePoolSwapping -> RestagedGeneration) and pre/post bumps so no
		// concurrent reader can cache a torn view/revision pair in the swap
		// window or reuse the previous gap's revision once v is visible.
		m.outsidePoolSwapping.Add(1)
		m.bumpOutsidePoolRevision()
		if v.preSendPool != nil {
			m.bumpViewAll()
			m.bumpExistingViewKinds()
		}
		if m.exact.onMidOutsideSwap != nil {
			m.exact.onMidOutsideSwap()
		}
	}
	prev := m.swapExactViewAndResetLearnWindow(v)
	if swapOutside {
		m.bumpOutsidePoolRevision()
		if v.preSendPool != nil {
			m.bumpViewAll()
			m.bumpExistingViewKinds()
		}
		m.outsidePoolSwapping.Add(-1)
	}
	var stoodIn []*models.Mock
	var ends []func()
	var carryOut []*models.Mock
	var prevOwner string
	if prev != nil {
		prev.mu.Lock()
		prev.closed = true
		// Final with the close: no consume reaches prev after it.
		// Stand-ins settle BEFORE outcomeLocked so they count as answered
		// in the outcome snapshot.
		stoodIn = prev.standInsLocked()
		ends = prev.endLocked()
		if !v.staging && prev.test != "" && prev.pass == r.pass && models.CarryOverRegistered() && m.carry != nil {
			prevOwner = prev.test
			for i, mk := range prev.owned {
				if prev.consumed[i] || prev.isCand(i) || mk == nil || !models.IsCarryOver(mk) {
					continue
				}
				if m.exact.claims.isClaimed(prev.installed.Epoch, mk.Name) || m.bootConsumed(mk) {
					continue
				}
				cp := mk.ShallowCopy()
				cp.TestModeInfo.ServedIn = 0
				carryOut = append(carryOut, cp)
			}
		}
		if prev.test != "" && m.exact.last.Load() == prev {
			m.exact.ended.Store(prev.outcomeLocked())
			m.exact.last.Store(nil)
		}
		prev.mu.Unlock()
	}
	var carryRes fileResult
	if !v.staging && models.CarryOverRegistered() && m.carry != nil {
		var inTree map[carryKey]struct{}
		for i, mk := range v.owned {
			if mk != nil && !v.isCand(i) && models.IsCarryOver(mk) {
				if inTree == nil {
					inTree = make(map[carryKey]struct{})
				}
				inTree[carryKeyOf(mk)] = struct{}{}
			}
		}
		if len(carryOut) > 0 || len(inTree) > 0 {
			carryRes = m.carry.fileWithOwner(carryOut, inTree, prevOwner)
		}
	}
	r.mu.Unlock()
	if pw := m.activeExactPoolWindow(); pw != nil {
		pw.EvictOverBudget(m)
	}
	if uw := m.activeUnfilteredWindow(); uw != nil && (prev == nil || prev.test == "" || v == nil || prev.test != v.test) {
		uw.EvictOverBudget(m)
	}
	if len(carryRes.kinds) > 0 || carryRes.leftOut > 0 {
		m.refreshCarryPIIMasked()
		if carryRes.leftOut > 0 {
			runTotal := m.carryRunCounter().Add(int64(carryRes.leftOut))
			if m.logger != nil {
				m.logger.Debug("carry-over tier is full; mocks left out",
					zap.Int("leftOut", carryRes.leftOut),
					zap.Int("leftOutThisSet", carryRes.leftOutTotal),
					zap.Int64("leftOutRunTotal", runTotal),
					zap.Int("heldCount", carryRes.heldCount),
					zap.Int("heldBytes", carryRes.heldBytes),
					zap.Int("capBytes", effectiveCarryOverCapBytes()))
			}
		}
	}
	for _, mk := range stoodIn {
		m.noteExactStoodIn(mk)
	}
	for _, f := range ends {
		f()
	}
	if m.exact.beforeBump != nil {
		m.exact.beforeBump(prev)
	}
	kinds := m.stagedKinds()
	for k := range carryRes.kinds {
		kinds[k] = struct{}{}
	}
	for _, list := range [][]*models.Mock{v.owned, ownedOf(prev)} {
		for _, mk := range list {
			kinds[mk.Kind] = struct{}{}
		}
	}
	// The trees did not change: the stored generations stay (SharedGen).
	for k := range kinds {
		m.bumpViewKind(k)
	}
	m.bumpViewAll()
	m.signalWindowChange()
	// Only now, with v in force and the revisions moved, do the consumes
	// and spends that found prev closed go on, against v.
	if prev != nil {
		prev.markReplaced()
		if prev.test != "" {
			m.closeTestCursors(prev.gen)
		}
	}
	if m.exact.afterPublish != nil {
		m.exact.afterPublish(v)
	}
	if m.logger != nil {
		m.logger.Debug("exact serving", zap.String("test", v.test), zap.Int("test_mocks", len(v.owned)),
			zap.String("pool_key", v.poolKey), zap.Int("pool_mocks", len(v.pool)))
	}
}

func ownedOf(v *exactView) []*models.Mock {
	if v == nil {
		return nil
	}
	return v.owned
}

// stagedKinds is every kind the staged trees hold or have held. It never
// walks the startup tier: an install runs at every test's open and close,
// and a walk there cost each test the size of the whole staged set (an
// initial staging files the session pool in the startup tier too). Each
// kind the startup tier holds has a revision of its own (revByKind): the
// staging that filed a mock there moved its kind's (setMocksWithWindowLocked
// moves every kind it files, the startup tier's included), and a session
// update mirrored there (mirrorStartup) moves its new kind's.
func (m *MockManager) stagedKinds() map[models.Kind]struct{} {
	kinds := map[models.Kind]struct{}{}
	m.treesMu.RLock()
	for k := range m.filteredByKind {
		kinds[k] = struct{}{}
	}
	for k := range m.unfilteredByKind {
		kinds[k] = struct{}{}
	}
	m.treesMu.RUnlock()
	m.revMu.RLock()
	for k := range m.revByKind {
		kinds[k] = struct{}{}
	}
	m.revMu.RUnlock()
	if pw := m.activeExactPoolWindow(); pw != nil {
		for _, k := range pw.Kinds() {
			kinds[k] = struct{}{}
		}
	}
	return kinds
}

// ExactTestOutcome is, under exact serving, the latest test opened, open or
// ended, and which of its test mocks have answered (in the order they did)
// and which have not (in recorded order). Read once the test stops being
// served, it is final: no consume reaches a view that is not served. test is
// "" when no test has been opened; ok is false when exact serving is off.
func (m *MockManager) ExactTestOutcome() (test string, consumed, unconsumed []string, ok bool) {
	if m.exactView() == nil {
		return "", nil, nil, false
	}
	var o *testOutcome
	if v := m.exact.last.Load(); v != nil {
		v.mu.Lock()
		o = v.outcomeLocked()
		v.mu.Unlock()
	} else if o = m.exact.ended.Load(); o == nil {
		return "", nil, nil, true
	}
	return o.test, append([]string(nil), o.consumed...), append([]string(nil), o.unconsumed...), true
}

// ExactTestSkippedReads implements agent.ExactSkippedReadsReader: under
// exact serving, the latest test opened, open or ended (ExactTestOutcome),
// and the reads of the tests the replay's gate skips (isSkippedRead) that
// answered a call in its window, in the order they did. Read once the test
// stops being served, it is final, as ExactTestOutcome is. test is "" when
// no test has been opened this session.
func (m *MockManager) ExactTestSkippedReads() (test string, reads []string) {
	var o *testOutcome
	if v := m.exact.last.Load(); v != nil {
		v.mu.Lock()
		o = v.outcomeLocked()
		v.mu.Unlock()
	} else if o = m.exact.ended.Load(); o == nil {
		return "", nil
	}
	return o.test, append([]string(nil), o.skipped...)
}

// ExactTestServed is, under exact serving, the test whose view is in force
// now: "" when none is, the pool being served, before a set's first test or
// after a test ended (agent.ExactTestServedReader). It reads the published
// view itself, not the latest test opened (exact.last), which an install
// stores before it publishes the view: a test is named only once its view
// serves, and the one before it until then.
func (m *MockManager) ExactTestServed() string {
	if v := m.exactView(); v != nil {
		return v.test
	}
	return ""
}

// ExactTestInstalled is, under exact serving, the staging and the round's
// boundary count the view in force was installed at, when it is test's view
// (agent.ExactTestInstallReader): ok is false when no view of test's is in
// force. They are read under the round lock with the install, as a call's
// mark reads them (MarkCallRound), so a call marked in any view before this
// one carries an earlier round (models.MissMark.Before), and one marked in
// this view or after it never does.
func (m *MockManager) ExactTestInstalled(test string) (epoch, bounds uint64, ok bool) {
	v := m.exactView()
	if v == nil || test == "" || v.test != test {
		return 0, 0, false
	}
	return v.installed.Epoch, v.installed.Bounds, true
}

// testOutcome is a test view's outcome, by name (ExactTestOutcome).
type testOutcome struct {
	test                 string
	consumed, unconsumed []string
	// skipped are the skipped tests' reads that answered a call in the
	// view's window (skippedSpent), in the order they did
	// (ExactTestSkippedReads).
	skipped []string
}

// outcomeLocked is v's outcome, v.mu held: which of its test mocks have
// answered (in the order they did) and which have not (in recorded order).
// Only the test's own: a shared recording is never required of it. When v is
// read before it closes (for example, on the servePoolExactly error path at
// test end), stand-ins filed on v still count as answered in recorded order
// after those that answered, matching standInsLocked without mutating v.
func (v *exactView) outcomeLocked() *testOutcome {
	o := &testOutcome{test: v.test}
	for _, i := range v.order {
		if !v.isCand(i) {
			o.consumed = append(o.consumed, v.owned[i].Name)
		}
	}
	for i, stood := range v.stood {
		if stood && !v.consumed[i] && !v.isCand(i) {
			o.consumed = append(o.consumed, v.owned[i].Name)
		}
	}
	excused := v.oneFewerLocked()
	for i, done := range v.consumed {
		stood := i < len(v.stood) && v.stood[i]
		if !done && !stood && !v.isCand(i) && !excused[i] && !v.follow.excused(v.owned[i].Name) {
			o.unconsumed = append(o.unconsumed, v.owned[i].Name)
		}
	}
	for _, mk := range v.skippedSpent {
		o.skipped = append(o.skipped, mk.Name)
	}
	return o
}

// ConsumedTestMocks implements integrations.ExactConsumedReader: the open
// test's mocks that have answered, in the order they did.
func (m *MockManager) ConsumedTestMocks() []*models.Mock {
	return consumedTestMocksIn(m.exactView())
}

// consumedTestMocksIn is the test mocks of v that have answered, in the order
// they did: none for no view or a pool view.
func consumedTestMocksIn(v *exactView) []*models.Mock {
	if v == nil || v.test == "" {
		return nil
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	out := make([]*models.Mock, 0, len(v.order))
	for _, i := range v.order {
		out = append(out, v.owned[i])
	}
	return out
}

// consumedTestMocksSinceIn returns v's view generation, total answered count,
// and only the newly answered mocks starting at from (clamping out-of-range
// from to 0 so callers detect resets cleanly).
func consumedTestMocksSinceIn(v *exactView, from int) (uint64, int, []*models.Mock, bool) {
	if v == nil || v.test == "" {
		return 0, 0, nil, true
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	total := len(v.order)
	if from < 0 || from > total {
		from = 0
	}
	if from == total {
		return v.gen, total, nil, true
	}
	out := make([]*models.Mock, 0, total-from)
	for _, i := range v.order[from:] {
		out = append(out, v.owned[i])
	}
	return v.gen, total, out, true
}

// ConsumedTestMocksSince implements integrations.ExactConsumedSinceReader.
func (m *MockManager) ConsumedTestMocksSince(from int) (uint64, int, []*models.Mock, bool) {
	return consumedTestMocksSinceIn(m.exactView(), from)
}

var (
	_ integrations.ExactConsumedReader      = (*MockManager)(nil)
	_ integrations.ExactConsumedSinceReader = (*MockManager)(nil)
)

// SkippedReadsAnswered implements integrations.ExactSkippedReadsReader: the
// skipped tests' reads that answered a call in the open test's window, in
// the order they did; none while no test is open.
func (m *MockManager) SkippedReadsAnswered() []*models.Mock {
	v := m.exactView()
	if v == nil || v.test == "" {
		return nil
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]*models.Mock(nil), v.skippedSpent...)
}

var _ integrations.ExactSkippedReadsReader = (*MockManager)(nil)

// ServedInOpenTest implements integrations.ExactServedReader: the open
// test's view's stamp (exactView.stamp) and every mock a parser was served
// while the view was installed, of any lifetime and through any door, once
// each, in the order they came (see exactView.heard), both of the one view
// loaded once; 0 and none while no test is open, and none with no served
// observer. The observer is told of a serve before the serve is filed here,
// and the view a serve is filed in is the one installed before the observer
// was told: a mock this returns is one the observer has heard of, and one
// served while this view was the open one.
func (m *MockManager) ServedInOpenTest() (uint64, []*models.Mock) {
	v := m.exactView()
	if v == nil || v.test == "" {
		return 0, nil
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.stamp, append([]*models.Mock(nil), v.heard...)
}

var _ integrations.ExactServedReader = (*MockManager)(nil)

// ClaimantOf implements integrations.ExactConcurrentReader: the test that
// answered a call with the shared recording name in the current staging.
func (m *MockManager) ClaimantOf(name string) (string, bool) {
	return m.exact.claims.claimant(m.stagingEpoch.Load(), name)
}

// ExactTakenCandidates implements integrations.ExactConcurrentReader: the open
// test's shared recordings of kind another test answered with.
func (m *MockManager) ExactTakenCandidates(kind models.Kind) []*models.Mock {
	v := m.exactView()
	if v == nil || v.test == "" || len(v.cand) == 0 {
		return nil
	}
	var out []*models.Mock
	for i, mk := range v.owned {
		if (kind == "" || mk.Kind == kind) && v.isCand(i) && v.takenByOther(i) {
			out = append(out, mk)
		}
	}
	return out
}

var _ integrations.ExactConcurrentReader = (*MockManager)(nil)

// exactMissKind is where the miss of report r, reported now, was made: in
// a test, or outside every test. A parser that marked the call's round says
// it (models.MockMismatchReport.MarkedInTest): the call was made where its
// first read found it, and the view serving as the report reaches the proxy
// can be the pool view after the call's test ended, or the next test's. A
// marked call was made under exact serving. For a miss of a parser that
// marks no round, the view serving now: "" when exact serving is off.
func (m *MockManager) exactMissKind(r *models.MockMismatchReport) string {
	if r != nil && r.Mark != models.RoundUnmarked {
		if r.MarkedInTest {
			return models.MissInTest
		}
		return models.MissOutsideTest
	}
	v := m.activeReadView()
	switch {
	case v == nil:
		return ""
	case v.test != "":
		return models.MissInTest
	default:
		return models.MissOutsideTest
	}
}

// exactMissStaging reports whether a miss reaching the proxy now was made
// while a set's mocks were being staged: the view serving is a staging view
// (exactView.staging), which no test's recording answers.
func (m *MockManager) exactMissStaging() bool {
	v := m.exactView()
	return v != nil && v.staging
}

// missMadeInStaging reports whether the miss of report r was made while a
// set's mocks were being staged. A parser that marked the call's round says
// it (models.MockMismatchReport.Mark): the miss was decided where the call
// was marked, and the view serving as the report reaches the proxy can be
// the next staging's (a call decided under a staged set's view) or a staged
// set's (a call decided under the staging before it). For a miss of a parser
// that marks no round, the view serving now (exactMissStaging).
func (m *MockManager) missMadeInStaging(r *models.MockMismatchReport) bool {
	if r != nil {
		switch r.Mark {
		case models.RoundMarkedStaging:
			return true
		case models.RoundMarkedSettled:
			return false
		}
	}
	return m.exactMissStaging()
}

// takenForLiveLocked returns v.taken when still valid for the current staging
// epoch, or clears l.skip once if stagingEpoch advanced since install. Under v.mu.
func (v *exactView) takenForLiveLocked(l *liveList) []bool {
	if v.takenValid() {
		return v.taken
	}
	if l.hasTaken {
		clear(l.skip)
		l.hasTaken = false
	}
	return nil
}

// unanswered is the view's test mocks that have not answered, of kind (every
// kind for ""), in recorded order; with sessionOnly, those staged in the
// session tier. A pool view's are the next test's mocks in flight when it
// began (ServeExactPool's ahead). It walks only the positions not consumed
// (liveList), so a test's read never walks again the mocks it answered.
func (v *exactView) unanswered(kind models.Kind, sessionOnly ...bool) []*models.Mock {
	only := len(sessionOnly) > 0 && sessionOnly[0]
	out, _ := v.unansweredOwned(kind, only, true)
	return out
}

func (v *exactView) unansweredOwned(kind models.Kind, only, storeOnMiss bool) ([]*models.Mock, bool) {
	if len(v.owned) == 0 {
		return nil, false
	}
	useCache := !tierReadsWalk.Load() && !liveReadsWalk.Load()
	var key ownedReadKey
	if useCache {
		key = v.ownedReadKeyFor(kind, only)
		if snap, ok := v.loadOwnedCache(key); ok {
			if exactViewVerify.Load() && key.stable() {
				k := liveKey{kind: kind, session: only}
				v.mu.Lock()
				var want []*models.Mock
				same := v.ownedReadKeyFor(kind, only) == key
				if same {
					want = v.unansweredWalkLocked(k, 0, len(v.owned))
					same = v.ownedReadKeyFor(kind, only) == key
				}
				v.mu.Unlock()
				if same {
					verifyExactRead(k.what()+" cached", want, snap.mocks)
				}
			}
			return snap.mocks, true
		}
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	preKey := v.ownedReadKeyFor(kind, only)
	k := liveKey{kind: kind, session: only}
	l := v.liveListLocked(k)
	taken := v.takenForLiveLocked(l)
	var out []*models.Mock
	visited := 0
	for j := l.firstLive(0, v.consumed, taken, &visited); j < len(l.at); j = l.firstLive(j+1, v.consumed, taken, &visited) {
		visited++
		if i := l.at[j]; !v.takenByOther(i) {
			out = append(out, v.owned[i])
		}
	}
	unansweredVisited.Add(uint64(visited))
	if exactViewVerify.Load() && preKey.stable() && v.ownedReadKeyFor(kind, only) == preKey {
		want := v.unansweredWalkLocked(k, 0, len(v.owned))
		if v.ownedReadKeyFor(kind, only) == preKey {
			verifyExactRead(k.what(), want, out)
		}
	}
	out = clipMockSlice(out)
	if useCache && storeOnMiss && preKey.stable() && v.ownedReadKeyFor(kind, only) == preKey {
		v.storeOwnedCache(preKey, out)
		return out, true
	}
	return out, false
}

// unansweredTrailing returns the view's unconsumed, unclaimed ended-test
// trailing mocks of kind (every kind for ""), in recorded order.
func (v *exactView) unansweredTrailing(kind models.Kind) []*models.Mock {
	if len(v.trailing) == 0 {
		return nil
	}
	var epoch uint64
	if v.epoch != nil {
		epoch = v.epoch.Load()
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	var out []*models.Mock
	for i, mk := range v.trailing {
		if mk == nil || v.trailingConsumed[i] {
			continue
		}
		if kind != "" && mk.Kind != kind {
			continue
		}
		if v.claims != nil && v.epoch != nil && v.claims.isClaimed(epoch, mk.Name) {
			continue
		}
		out = append(out, mk)
	}
	return out
}

// rangeUnanswered calls fn with each of unanswered(kind, sessionOnly) in
// order until fn returns false, and reports whether fn never did. It reads
// them a few at a time (unansweredChunk) under mu and calls fn without it, so fn may call back
// into the view (a consume); each later few are read as the view is by then,
// as successive reads would be. A read that stops at the test's next
// unanswered mock visits only it: the consumed ones before it are skipped by
// their links (liveList), not walked.
func (v *exactView) rangeUnanswered(kind models.Kind, only bool, fn func(*models.Mock) bool) bool {
	return v.rangeLive(liveKey{kind: kind, session: only}, fn)
}

// rangeUnansweredWithKey is rangeUnanswered("") narrowed to the owned mocks
// ix files under key, in the same order, read the same way: a few at a time,
// past the answered ones by their links. The positions come from the view's
// own index of its copies' keys (ownedKeys), so a keyed read never calls Keys
// on a call, and a read that stops at the key's next unanswered mock visits
// only it, however many of the key's mocks answered before it (a statement
// the test ran thousands of times).
func (v *exactView) rangeUnansweredWithKey(ix *integrations.MockIndex, key string, fn func(*models.Mock) bool) bool {
	if len(v.owned) == 0 {
		return true
	}
	// Built outside mu: the first keyed read of a view keys every copy. No
	// copy filed under key (an index whose OwnedKeys files none, MySQL's)
	// reads nothing: no lock, no list kept for it. The verify mode still
	// reads it, so a copy the index lost is caught by the walk.
	if len(v.ownedKeys(ix)[key]) == 0 && !exactViewVerify.Load() {
		return true
	}
	return v.rangeLive(liveKey{ix: ix, key: key}, fn)
}

// rangeLive calls fn with each unanswered mock of the liveList k names, in
// its order, until fn returns false, and reports whether fn never did
// (rangeUnanswered, rangeUnansweredWithKey).
func (v *exactView) rangeLive(k liveKey, fn func(*models.Mock) bool) bool {
	if len(v.owned) == 0 {
		return true
	}
	var buf [unansweredChunk]*models.Mock
	j, size := 0, 1
	for {
		got, next, end := v.liveChunk(k, j, size, buf[:0])
		for _, mk := range got {
			if !fn(mk) {
				return false
			}
		}
		if end {
			return true
		}
		j, size = next, min(2*size, len(buf))
	}
}

// liveChunk appends to got, under mu, up to size unanswered mocks of the
// liveList k names, read from its position j on, and returns them, the
// position after the last one it looked at, and whether that is the list's
// end. The lock is released however it returns: a verify-mode panic leaves
// the view readable.
func (v *exactView) liveChunk(k liveKey, j, size int, got []*models.Mock) ([]*models.Mock, int, bool) {
	visited := 0
	v.mu.Lock()
	defer v.mu.Unlock()
	var preKey ownedReadKey
	verify := exactViewVerify.Load()
	if verify {
		preKey = v.ownedReadKeyFor(k.kind, k.session)
	}
	l := v.liveListLocked(k)
	from := 0
	if j < len(l.at) {
		from = l.at[j]
	}
	taken := v.takenForLiveLocked(l)
	for len(got) < size {
		if j = l.firstLive(j, v.consumed, taken, &visited); j >= len(l.at) {
			break
		}
		visited++
		if i := l.at[j]; !v.takenByOther(i) {
			got = append(got, v.owned[i])
		}
		j++
	}
	unansweredVisited.Add(uint64(visited))
	if verify && preKey.stable() && v.ownedReadKeyFor(k.kind, k.session) == preKey {
		// What a walk of these positions gives, in the same hold of the
		// lock: no consume, claim, or deliveryUsed change falls between the two.
		to := len(v.owned)
		if j < len(l.at) {
			to = l.at[j]
		}
		want := v.unansweredWalkLocked(k, from, to)
		if v.ownedReadKeyFor(k.kind, k.session) == preKey {
			verifyExactRead(k.what()+" read a few at a time", want, got)
		}
	}
	return got, j, j >= len(l.at)
}

// unansweredChunk is the most unanswered mocks rangeUnanswered reads in one
// hold of the view's lock: it reads one, then twice as many each time, so a
// read that stops at the first looks at no more, and a whole read takes the
// lock once per unansweredChunk.
const unansweredChunk = 64

// unansweredWalkLocked is the answer of the read k names for the owned
// positions in [from, to), by a walk of each, the keys of a keyed read
// computed again: what the verify mode compares the kept read with. Under
// v.mu.
func (v *exactView) unansweredWalkLocked(k liveKey, from, to int) []*models.Mock {
	var out []*models.Mock
	for i := from; i < to; i++ {
		if mk := v.owned[i]; !v.consumed[i] && k.reads(mk, v.session[i]) && !v.takenByOther(i) {
			out = append(out, mk)
		}
	}
	return out
}

// liveKey names one of a view's liveLists: the kind (every kind for "") and
// whether the session tier's alone; or, with ix set, the owned mocks ix files
// under key (a keyed read, rangeUnansweredWithKey), of every kind and tier.
type liveKey struct {
	kind    models.Kind
	session bool
	ix      *integrations.MockIndex
	key     string
}

// reads reports whether the read k names reads mk, staged in the session
// tier when session is set, by mk's fields and keys alone (no index).
func (k liveKey) reads(mk *models.Mock, session bool) bool {
	if k.ix != nil {
		return slices.Contains(ownedKeysOf(k.ix, mk), k.key)
	}
	return (k.kind == "" || mk.Kind == k.kind) && (!k.session || session)
}

// what names the read k names, for the verify mode's report.
func (k liveKey) what() string {
	if k.ix != nil {
		return "the open test's mocks under key " + strconv.Quote(k.key)
	}
	return "the open test's unanswered mocks of kind " + strconv.Quote(string(k.kind))
}

// liveList is the positions in a view's owned that one per-test read reads
// (liveKey), in recorded order, each linked forward past consumed ones. A
// view's consumed only ever turns true, so a link, once set, stays true: a
// walk skips each run of consumed positions in one step, and shortens the
// links it followed to where it stopped. A test that answers in recorded
// order so finds its next unanswered mock without walking the ones before.
type liveList struct {
	at []int
	// skip[j] > j says each of at[j:skip[j]] is consumed (or taken while
	// stagingEpoch matches install, flagged by hasTaken); 0 says nothing.
	skip     []int32
	hasTaken bool
}

// liveListLocked is v's liveList for k, built on its first use. A keyed
// one's positions are the view's index of its copies' keys under k.key
// (ownedKeys), shared, not copied. Under v.mu.
func (v *exactView) liveListLocked(k liveKey) *liveList {
	if l, ok := v.live[k]; ok {
		return l
	}
	l := &liveList{}
	if k.ix != nil {
		l.at = v.ownedKeys(k.ix)[k.key]
	} else {
		for i, mk := range v.owned {
			if k.reads(mk, v.session[i]) {
				l.at = append(l.at, i)
			}
		}
	}
	l.skip = make([]int32, len(l.at))
	if v.live == nil {
		v.live = map[liveKey]*liveList{}
	}
	v.live[k] = l
	return l
}

// firstLive is the first j at or after from whose position neither consumed
// nor taken marks, or len(at); it adds each skipped position it looks at to
// *visited. Under the view's lock.
func (l *liveList) firstLive(from int, consumed, taken []bool, visited *int) int {
	r := from
	for r < len(l.at) {
		pos := l.at[r]
		if !consumed[pos] && (taken == nil || !taken[pos]) {
			break
		}
		if taken != nil && !consumed[pos] && taken[pos] {
			l.hasTaken = true
		}
		*visited++
		if s := int(l.skip[r]); s > r && !liveReadsWalk.Load() {
			r = s
		} else {
			r++
		}
	}
	if liveReadsWalk.Load() {
		return r
	}
	for x := from; x < r; {
		next := int(l.skip[x])
		if next <= x {
			next = x + 1
		}
		l.skip[x] = int32(r)
		x = next
	}
	return r
}

// unansweredAt is the positions of at, in owned, whose mocks have not
// answered and no other test took (unanswered's rule), in at's order: a
// parser that indexed the view's owned mocks (OwnedRecordings) reads what
// is left of one bucket, never the whole owned list. Each position of at
// counts one visit.
func (v *exactView) unansweredAt(at []int) []int {
	if len(at) == 0 {
		return nil
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	out := make([]int, 0, len(at))
	for _, i := range at {
		if i >= 0 && i < len(v.owned) && !v.consumed[i] && !v.takenByOther(i) {
			out = append(out, i)
		}
	}
	unansweredVisited.Add(uint64(len(at)))
	return out
}

// unspentFrom scans positions[from:] under v.mu for the first position whose
// owned recording is neither consumed nor claimed by another test. nextFrom
// advances only across leading permanently-consumed positions (v.consumed[p]
// never transitions back to false in v), so callers can amortise repeated
// lookups of identical-request buckets to O(1) without skipping transiently
// unconsumed or shared-claimed entries.
func (v *exactView) unspentFrom(posMap, positions []int, from int) (idx, nextFrom int, ok bool) {
	if from < 0 {
		from = 0
	}
	n := len(positions)
	if positions == nil {
		n = len(v.owned)
	}
	if from >= n {
		return 0, n, false
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	nextFrom = from
	leading := true
	for i := from; i < n; i++ {
		p := i
		if positions != nil {
			p = positions[i]
			if posMap != nil {
				if p < 0 || p >= len(posMap) {
					if leading {
						nextFrom = i + 1
					}
					continue
				}
				p = posMap[p]
			}
		}
		if p < 0 || p >= len(v.owned) || v.consumed[p] {
			if leading {
				nextFrom = i + 1
			}
			continue
		}
		leading = false
		if v.takenByOther(p) {
			continue
		}
		return i, nextFrom, true
	}
	return 0, nextFrom, false
}

// ownedKeys is the view's index of its owned copies' keys under ix (keyed,
// ownedKeysOf), built on its first use.
func (v *exactView) ownedKeys(ix *integrations.MockIndex) map[string][]int {
	v.keyedMu.Lock()
	defer v.keyedMu.Unlock()
	if lists, ok := v.keyed[ix]; ok {
		return lists
	}
	lists := map[string][]int{}
	for i, mk := range v.owned {
		for _, k := range ownedKeysOf(ix, mk) {
			lists[k] = append(lists[k], i)
		}
	}
	if v.keyed == nil {
		v.keyed = map[*integrations.MockIndex]map[string][]int{}
	}
	v.keyed[ix] = lists
	return lists
}

// ownedKeysOf returns, each once, the keys ix files the open test's own mock
// mk under: OwnedKeys when ix sets it, Keys otherwise. The staged mocks are
// filed by Keys alone (the trees' key indexes).
func ownedKeysOf(ix *integrations.MockIndex, mk *models.Mock) []string {
	if ix.OwnedKeys == nil {
		return distinctKeys(ix, mk)
	}
	var out []string
	for _, k := range ix.OwnedKeys(mk) {
		if !slices.Contains(out, k) {
			out = append(out, k)
		}
	}
	return out
}

// shows reports whether the view shows mk among the staged mocks: a
// protocol-phase mock always; a worker-scope mock the run has reached the
// place of, whether a test is open or not; any other data-plane mock only
// between tests, and only in the pool slice served, or, under the
// background rules, in a test too when it is the pool's. The open test's own
// mocks are read from the view itself (unanswered), never from the staged
// trees.
func (v *exactView) shows(mk *models.Mock) bool {
	return v.showsTo(mk, v.test != "")
}

// showsTo is shows to a call read in a test's view (windowed) or between
// tests, whatever view is in force (roundGuard.windowed): the worker scope's
// spends it reads are that read's (spentOutsideIn).
func (v *exactView) showsTo(mk *models.Mock, windowed bool) bool {
	if mk == nil {
		return false
	}
	return !((v.test == "" || windowed) && v.spentIn(mk.Name)) && !v.spentOutsideIn(mk.Name, windowed) && v.showsStaticTo(mk, windowed)
}

// inBackgroundPool reports whether mk, consumed in an open test, is one of
// the pool's data-plane recordings the background rules show there.
func (v *exactView) inBackgroundPool(mk *models.Mock) bool {
	return v.test != "" && v.spendsAsPool(mk)
}

// spendsAsPool reports whether mk is one of the pool's data-plane recordings
// under the background rules, in a test or between tests: one answers at
// most one call in the staging, through whichever door a parser consumes it
// (exactConsumeIn). An async lane's recording keeps today's rules, and so
// does one a keploy.yaml sessionCalls entry names served to every test
// (models.Mock.DeclaredSessionCall): spent once, it would answer one test.
func (v *exactView) spendsAsPool(mk *models.Mock) bool {
	return v.bg.inPool(mk.Name) && !mk.IsProtocolPhase() && !mk.IsAsync() && !mk.ServedAsSessionCall()
}

// isWorker reports whether name is one of the set's worker-scope mocks the
// view shows (ServeExactWorker / AddExactWorker).
func (v *exactView) isWorker(name string) bool {
	return v.workerSrc.has(name)
}

func (v *exactView) workerCount() int {
	return v.workerSrc.len()
}

func (v *exactView) workerHasFn() func(string) bool {
	if v == nil || v.workerSrc == nil || v.workerSrc.limit == 0 {
		return nil
	}
	return v.workerSrc.has
}

// isSkippedRead reports whether name is one of the worker-scope mocks the
// view shows that is a skipped test's read (ServeExactWorkerSkipped).
func (v *exactView) isSkippedRead(name string) bool {
	_, ok := v.skippedReads[name]
	return ok
}

// isReusableWorker reports whether name is one of the worker-scope mocks the
// view shows as reusable across test windows (ServeExactWorkerReusable).
func (v *exactView) isReusableWorker(name string) bool {
	_, ok := v.reusableWorker[name]
	return ok
}

// isReusableWorkerRule reports whether name is listed in the set's explicit
// worker-rule mock set.
func (v *exactView) isReusableWorkerRule(name string) bool {
	if v == nil || name == "" || len(v.reusableWorkerRules) == 0 {
		return false
	}
	_, ok := v.reusableWorkerRules[name]
	return ok
}

// isReusableWorkerMock reports whether mk is safe to reuse across test windows:
//   - a user worker-rule mock (reusableWorkerRules) must not be a broker
//     message delivery (IsMessageDelivery);
//   - a curated-background mock (reusableWorker) must carry the read-only
//     curation marker (IsCuratedReadOnlyMock) and must not be a message
//     delivery (CanServeCuratedAsSession).
//
// Any other mock fails closed to one-shot worker spending.
func (v *exactView) isReusableWorkerMock(mk *models.Mock) bool {
	if mk == nil || models.IsMessageDelivery(mk) {
		return false
	}
	if _, ok := v.reusableWorkerRules[mk.Name]; ok {
		return true
	}
	if v.isReusableWorker(mk.Name) {
		return models.IsCuratedReadOnlyMock(mk)
	}
	return false
}

// spentOutside reports whether name, a data-plane recording, was spent for
// the staging in the current staging (outsideAnswers): consumed outside
// every test; or, in a test's view, one of the worker scope's a test's
// window consumed (outsideState.inTests). The two never mix for the worker
// scope: a test's view reads only what the windows spent of it, so a call
// between tests never hides one from a window, and a view with no test
// open shows the worker scope whatever a window or a call between tests
// consumed: outside every window it answers again (consumeBetween).
func (v *exactView) spentOutside(name string) bool {
	return v.spentOutsideIn(name, v.test != "")
}

// spentOutsideIn is spentOutside read for a call read in a test's view
// (windowed) or between tests, whatever view is in force
// (roundGuard.windowed): it differs from spentOutside for the worker scope
// alone.
func (v *exactView) spentOutsideIn(name string, windowed bool) bool {
	if v.outside == nil {
		return false
	}
	e := v.epoch.Load()
	st := v.outside.cur.Load()
	if st == nil || st.epoch != e {
		return false
	}
	var series *seriesIndex
	if v.series != nil {
		series = v.series.Load()
	}
	var trails *map[string]string
	if v.trails != nil {
		trails = v.trails.Load()
	}
	return outsideSpent(st, series, trails, name, v.isWorker(name) || (windowed && v.bg.inPool(name)), windowed)
}

var _ integrations.StagingGenerations = (*MockManager)(nil)

// OutsideUsed reports whether name has already been served outside a test in
// the current staging (through either a keeping door or a delete door), so
// giant off-heap cohort merges place already-used resident recordings after
// unused off-heap recordings, matching OutsideTestPool's unused-first order.
func (m *MockManager) OutsideUsed(name string) bool {
	if name == "" {
		return false
	}
	if m.MockSpent(name) {
		return true
	}
	if st := m.outsideNow(); st != nil {
		if st.betweenN.Load() > 0 {
			if _, ok := st.between.Load(name); ok {
				return true
			}
		}
		if st.keptBetweenN.Load() > 0 {
			if _, ok := st.keptBetween.Load(name); ok {
				return true
			}
		}
		if st.windowUsedN.Load() > 0 {
			if _, ok := st.windowUsed.Load(name); ok {
				return true
			}
		}
	}
	if m.exact.unscopedKeptUsedN.Load() > 0 {
		m.exact.unscopedSpentMu.RLock()
		_, used := m.exact.unscopedKeptUsed[name]
		m.exact.unscopedSpentMu.RUnlock()
		if used {
			return true
		}
	}
	return false
}

// spentNow reports whether name has answered in a way that drops it from the
// reads while v is in force (MockManager.MockSpent): one of v's own (the open
// test's, or a pool view's ahead) consumed or taken by another test, as
// unanswered drops it; a staged mock spent in v, or consumed outside every
// test in the staging, as shows and unspent drop it.
func (v *exactView) spentNow(name string) bool {
	_, gone := v.spent.Load(name)
	v.mu.Lock()
	if i, own := v.index[name]; own && !gone {
		gone = v.consumed[i] || v.takenByOther(i)
	}
	if i, tr := v.trailingIndex[name]; tr && !gone {
		gone = v.trailingConsumed[i] || (v.claims != nil && v.epoch != nil && v.claims.isClaimed(v.epoch.Load(), name))
	}
	v.mu.Unlock()
	return gone || v.spentOutside(name)
}

// unspent is in less the mocks a parser consumed through a delete door in
// this view, or outside every test in the staging; in itself when there are
// none.
func (v *exactView) unspent(in []*models.Mock) []*models.Mock {
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(in) == 0 {
		return in
	}
	var out []*models.Mock
	for i, mk := range in {
		gone := mk != nil && (v.spentIn(mk.Name) || v.spentOutside(mk.Name))
		if gone && out == nil {
			out = append(make([]*models.Mock, 0, len(in)), in[:i]...)
		}
		if !gone && out != nil {
			out = append(out, mk)
		}
	}
	if out == nil {
		return in
	}
	return out
}

// keep narrows staged mocks to those the view shows, in their order, each
// as the view hands it out (learned).
func (v *exactView) keep(in []*models.Mock) []*models.Mock {
	return v.keepWith(in, v.shows)
}

// keepWith is keep with show in place of shows: showsStatic gives what the
// view shows of in whatever it spent (SharedMocks).
func (v *exactView) keepWith(in []*models.Mock, show func(*models.Mock) bool) []*models.Mock {
	viewNarrowed.Add(uint64(len(in)))
	out := make([]*models.Mock, 0, len(in))
	if v.bg != nil {
		return v.gapOrder(v.backgroundOrder(out, in, show))
	}
	for _, mk := range in {
		if show(mk) {
			out = append(out, v.learned(mk))
		}
	}
	return v.gapOrder(out)
}

// effectiveStartupCutoff returns the manager's startup cutoff when wired on v,
// or zero otherwise.
func (v *exactView) effectiveStartupCutoff() time.Time {
	if v.startupCutoffFn != nil {
		return v.startupCutoffFn()
	}
	return time.Time{}
}

// backgroundOrder appends to out what the view shows of in, in the
// background order: what is not background first (the
// protocol-phase mocks), in their order; then the worker scope, the earlier
// place first, delivering before idle, then recorded order (workerOrder);
// then the pool, in recorded order, whichever trees in came from. Each is
// as the view hands it out (learned).
func (v *exactView) backgroundOrder(out, in []*models.Mock, show func(*models.Mock) bool) []*models.Mock {
	var worker, pool []*models.Mock
	for _, mk := range in {
		if !show(mk) {
			continue
		}
		l := v.learned(mk)
		switch {
		case mk.IsProtocolPhase():
			out = append(out, l)
		case v.isWorker(mk.Name):
			worker = append(worker, l)
		default:
			pool = append(pool, l)
		}
	}
	if len(worker) > 1 && v.workerSrc != nil && v.workerSrc.limit > 0 && v.workerSrc.store != nil {
		v.workerSrc.store.mu.RLock()
		order := v.workerSrc.store.order
		sort.SliceStable(worker, func(i, j int) bool {
			return order[worker[i].Name] < order[worker[j].Name]
		})
		v.workerSrc.store.mu.RUnlock()
	}
	cutoff := v.effectiveStartupCutoff()
	isPre := func(mk *models.Mock) bool {
		if cutoff.IsZero() {
			return true
		}
		return !mk.Spec.ReqTimestampMock.IsZero() && mk.Spec.ReqTimestampMock.Before(cutoff)
	}
	hasMultiBoot := false
	for _, mk := range pool {
		if isPre(mk) && models.BootEpochOf(mk) > 0 {
			hasMultiBoot = true
			break
		}
	}
	if !hasMultiBoot {
		sort.SliceStable(pool, func(i, j int) bool {
			return pool[i].Spec.ReqTimestampMock.Before(pool[j].Spec.ReqTimestampMock)
		})
	} else {
		sort.SliceStable(pool, func(i, j int) bool {
			pi, pj := isPre(pool[i]), isPre(pool[j])
			if pi != pj {
				return pi
			}
			if pi {
				if ei, ej := models.BootEpochOf(pool[i]), models.BootEpochOf(pool[j]); ei != ej {
					return ei > ej
				}
			}
			return pool[i].Spec.ReqTimestampMock.Before(pool[j].Spec.ReqTimestampMock)
		})
	}
	return append(append(out, worker...), pool...)
}

// perTest is a per-test read under exact serving: the open test's unanswered
// mocks of kind (between tests, the next test's ahead), then what the view
// shows of the per-test tree's values (staged) and of teardown.
//
// teardown is what the read takes of the startup tree (perTestFromStartup):
// in a test's window the worker scope's recordings (windowWorker); between
// tests the set's teardown recordings (MockManager.teardown), which the
// callers (exactPerTest, the round snapshot) pass only while no test is open
// after the first test fired (afterTests). The staging files every per-test
// recording in the startup tree alone, so a call recorded after the set's
// last test (a Go mongo-driver's endSessions at client.Disconnect) is in no
// per-test tree, and Mongo's index reads the startup tier only until the
// first test fires: from then on it reads such a call's recording only
// through a per-test read, and without teardown the call missed though the
// view shows its recording. What the view does not show is never added (a
// recording outside the pool slice and the reached worker scope), and a pool
// recording consumed through a delete door (Mongo's per-test consume) is spent
// outside every test and shown no more, so the same call made once more
// misses, as a call with no recording does.
func (v *exactView) perTest(kind models.Kind, staged, teardown []*models.Mock) []*models.Mock {
	return append(v.unanswered(kind), v.keepPerTest(staged, teardown)...)
}

// keepPerTest is what perTest hands after the test's own mocks: what v shows
// of staged, then of teardown.
func (v *exactView) keepPerTest(staged, teardown []*models.Mock) []*models.Mock {
	all := staged
	if len(teardown) > 0 {
		all = append(append(make([]*models.Mock, 0, len(staged)+len(teardown)), staged...), teardown...)
	}
	return v.keep(all)
}

// keepPerTestFromShown is keepPerTest when staged and teardown already come
// from shownOf / shownWorkerDataOf (so every element already passed
// showsStatic): it checks only dynamic per-test state (spent, outsideSpent,
// kept learning, and used-last ordering) without re-evaluating IsProtocolPhase
// or showsStatic on every element.
func (v *exactView) keepPerTestFromShown(staged, teardown []*models.Mock, teardownHasCursor, teardownBGOrdered, cloneForCaller bool) []*models.Mock {
	if len(staged) == 0 && len(teardown) == 0 {
		return nil
	}
	if tierReadsWalk.Load() {
		return v.keepPerTest(staged, teardown)
	}
	// When background rules are active, only the worker-only startup path
	// (len(staged)==0 && teardownBGOrdered) is pre-ordered in backgroundOrder.
	if v.bg != nil && (len(staged) != 0 || !teardownBGOrdered) {
		return v.keepPerTest(staged, teardown)
	}
	var all []*models.Mock
	mayHaveCursor := true
	switch {
	case len(staged) == 0:
		all = teardown
		mayHaveCursor = teardownHasCursor
	case len(teardown) == 0:
		all = staged
		if ok, hc := v.shownSliceMeta(staged); ok {
			mayHaveCursor = hc
		}
	default:
		all = append(append(make([]*models.Mock, 0, len(staged)+len(teardown)), staged...), teardown...)
		if ok, hc := v.shownSliceMeta(staged); ok {
			mayHaveCursor = hc || teardownHasCursor
		}
	}
	viewNarrowed.Add(uint64(len(all)))
	spentMapN := v.spentMapN.Load()
	hasSpent := spentMapN > 0 || syncMapNonEmpty(&v.spent)
	useSpentMap := spentMapN > 0
	var st *outsideState
	if v.outside != nil && v.epoch != nil {
		if cur := v.outside.cur.Load(); cur != nil && cur.epoch == v.epoch.Load() {
			st = cur
		}
	}
	hasOutsideSpent := st.anySpent()
	hasLearned := v.kept != nil && v.kept.cur.Load() != nil
	if !hasSpent && !hasOutsideSpent && !hasLearned {
		res := v.orderUsedLastWithCursorHint(all, v.atAppStart && v.startSchedule.Len() > 0, mayHaveCursor)
		if cloneForCaller && len(res) > 0 && ((len(staged) > 0 && &res[0] == &staged[0]) || (len(teardown) > 0 && &res[0] == &teardown[0])) {
			cp := make([]*models.Mock, len(res))
			copy(cp, res)
			return cp
		}
		return res
	}
	windowed := v.test != ""
	var series *seriesIndex
	var trails *map[string]string
	if hasOutsideSpent {
		if v.series != nil {
			series = v.series.Load()
		}
		if v.trails != nil {
			trails = v.trails.Load()
		}
	}
	out := make([]*models.Mock, 0, len(all))
	if useSpentMap {
		v.spentMu.RLock()
	}
	for _, mk := range all {
		if mk == nil {
			continue
		}
		if hasSpent {
			if useSpentMap {
				if _, spent := v.spentNames[mk.Name]; spent {
					continue
				}
			} else if v.spentIn(mk.Name) {
				continue
			}
		}
		if hasOutsideSpent && outsideSpent(st, series, trails, mk.Name, v.isWorker(mk.Name) || (windowed && v.bg.inPool(mk.Name)), windowed) {
			continue
		}
		if hasLearned {
			mk = v.learned(mk)
		}
		out = append(out, mk)
	}
	if useSpentMap {
		v.spentMu.RUnlock()
	}
	return v.orderUsedLastWithCursorHint(out, v.atAppStart && v.startSchedule.Len() > 0, mayHaveCursor)
}

// afterTests reports whether a per-test read in v reads the set's teardown
// recordings too (perTest): while no test is open, once the first test fired.
func (v *exactView) afterTests(fired bool) bool { return v.test == "" && fired }

// teardown is, of startup (the startup tree's values), the per-test
// recordings sent after every test of the set's recording, or under keploy
// mock replay after every test of the test process of key (the view's pool
// key): the teardown (teardownAfter). Those alone, never a pool recording
// made before the first test or in a gap between two tests: a late call
// paired with such a recording, made before another test's own, would learn
// as noise a value that test's answer gave the application, which the learn
// step's earlier places (every recording made before the paired one) do not
// hold. Every recording of the calling process's tests is an earlier place
// of a teardown recording. A set whose tests' place nothing tells gets none,
// and such a call misses.
func (m *MockManager) teardown(key string, startup []*models.Mock) []*models.Mock {
	on := m.teardownBy(key)
	if on == nil {
		return nil
	}
	return m.teardownWithOn(on, startup)
}

func (m *MockManager) teardownWithOn(on func(clock string) func(time.Time) bool, startup []*models.Mock) []*models.Mock {
	if on == nil {
		return nil
	}
	viewNarrowed.Add(uint64(len(startup)))
	var out []*models.Mock
	for _, mk := range startup {
		if mk == nil || mk.TestModeInfo.Lifetime != models.LifetimePerTest {
			continue
		}
		if after := on(mockClock(mk)); after != nil && after(mk.Spec.ReqTimestampMock) {
			out = append(out, mk)
		}
	}
	return out
}

func (m *MockManager) teardownKeyAndOn(key string) (treeAfterTestsKey, func(clock string) func(time.Time) bool) {
	pool := m.exact.poolNames.Load()
	proven := provenswitch.ExactMatching()
	if pool == nil {
		s := m.testWindows.Load()
		if s.Len() == 0 {
			return treeAfterTestsKey{}, nil
		}
		return treeAfterTestsKey{windows: s, proven: proven}, func(string) func(time.Time) bool { return s.After }
	}
	b := m.teardownBoundFor(key, pool)
	if b == nil {
		return treeAfterTestsKey{}, nil
	}
	return treeAfterTestsKey{bound: b, proven: proven}, b.on()
}

// teardownAfter is what tells a request sent after every test of the set's
// recording, or under keploy mock replay of the test process of key, nil
// when nothing does. keploy test's staging names no pool and sends the
// recorded windows of every test of the set, the unselected ones included:
// after every window's end (models.WindowSchedule.After); its application is
// one process. keploy mock replay names the pool's recordings (SetPoolNames)
// and the key of each test's (SetPoolOwners): after the place
// (models.PlaceOf) of every data-plane recording of the set outside the
// pool, but one that only another key's tests list. That counts every
// recording a test of key owns, and any other one outside the pool too (one
// no test owns, or one a test of no known key owns): a later bound, never an
// earlier one. The bound is each recording's place, where record charged it
// to its test (correlateScopes), never its answer's time: an answer is
// stamped once the relay's write of it to the application returns, and the
// application can read it, end its test and make its next call before that.
// Bounded by answers, a loaded host's Go Mongo suite's endSessions, sent at
// client.Disconnect after its last test on the connection that test's last
// call was answered on, read as sent before that answer: no teardown, so the
// call missed outside every test and the record failed with every test
// passing. The learn step's earlier places of a teardown recording are every
// recording sent before it (RangeRecordedBefore), so every recording of the
// calling process's tests still is one. The
// recordings are the staged trees' and, of a set the agent keeps on disk,
// every one the store holds (SetRecordingTimes), staged or not: the staging
// reads no test's own (each test reads its own as it opens), so the trees
// alone hold no recording of a test that has not opened, and a bound read
// from them would fall before the last test (its call after the last test
// would miss) or before a gap between two tests (a gap's recording would be
// the teardown). A recording the bound reads from neither is no bound: one
// the store cannot be read for gives none, and the call after the last test
// misses, failing closed. Under the proven switch keploy mock replay
// sends the recorded windows too; the pool's names still decide its bound,
// so the windows serve the learn step and a test's stateful sequence only:
// another process's tests' windows never move this process's bound.
//
// So of a suite of several test processes (go test ./..., one test binary
// per package, run at once by go test's default -p, or one after another),
// each process's teardown is its own: the calls a binary makes after its
// own last test (a Go mongo-driver's endSessions at client.Disconnect) are
// answered by its pool slice's recordings of them, which only the process
// of that key is served. A recording another process's tests list is no bound of this
// one's: whether or not that process ran at the same time, none of its
// answers ever reached this one. Where a test's key is not known (its ID's
// path names its test file, not a pool slice's key; or its process recorded
// no pool call), its recordings bound every process, as the whole
// recording's bound did; two processes of one key share one bound, the
// later's, so the earlier's call after its last test misses.
//
// Once the first test fired, the teardown is shown in every gap, not only
// after the last test, and in a later process's start-up: a call made there
// may be answered by a teardown recording, and the teardown's own call then
// misses, failing closed.
//
// Under keploy mock replay the bound is per clock (models.Origin.Clock), as
// fakeconn.SetClockID's contract orders stamps: only two on one clock may be
// ordered against each other. A set may hold recordings of several record
// runs, each on its own clock: a partial record keeps the tests it did not
// record anew, with the pool of the run that recorded them, beside the tests
// it did. Of a recording on a clock, the bound is the latest recording on
// that clock and on none; a recording on another clock is no bound of it.
// So a newer run's test, though recorded later, never moves an older run's
// call after its own last test (a Go mongo-driver's endSessions) out of the
// teardown, and that call is answered. keploy's HTTP recorder and
// protocol integration recorders (such as Mongo v2) name the clock of each call's stamp.
// A recording on no clock ("", an untrusted stamp: one whose parser names
// none, or one recorded before its parser named one) is bounded by every
// recording, whatever its clock, as before. One a test lists bounds the
// clock of the run that recorded that test, the clock its other recordings
// are on (runClocks), and no other: a partial record's calls on no clock in
// the tests it recorded anew never hide the older run's teardown. Any other
// bounds every clock: an untrusted time of no known run widens the bound,
// failing closed. Each of a run's recordings is on that run's one clock (the
// proxy's, or proxyless capture's ktime, which has no relay) or on none, so
// the bound of a set recorded in one run is the whole set's, as it was. Its
// limits: a clock none of whose tests' recordings remain (every test of that
// run was recorded anew) tells no teardown of it, and its call after the last
// test misses (fail closed); and where the test recorded anew was its run's
// last, that run's pool calls made between its previous test and it are after
// every recording left on its clock, so they are its teardown too. keploy
// test's staging (the recorded windows alone) reads no clock: it never stages
// two record runs' recordings as one set.
func (m *MockManager) teardownAfter(key, clock string) func(time.Time) bool {
	on := m.teardownBy(key)
	if on == nil {
		return nil
	}
	return on(clock)
}

// mockClock is mk's clock (models.Origin.Clock) as the teardown bound reads
// it: "" for none, and for every mock without the proven switch, which uses
// no origin (models.Origin): there every recording bounds every other, as
// before.
func mockClock(mk *models.Mock) string {
	if mk.Origin == nil || !provenswitch.ExactMatching() {
		return ""
	}
	return mk.Origin.Clock
}

// teardownBy is teardownAfter of every clock at once: the bound of a
// recording on a clock, nil when nothing tells a teardown of any.
func (m *MockManager) teardownBy(key string) func(clock string) func(time.Time) bool {
	pool := m.exact.poolNames.Load()
	if pool == nil {
		if s := m.testWindows.Load(); s.Len() > 0 {
			return func(string) func(time.Time) bool { return s.After }
		}
		return nil
	}
	b := m.teardownBoundFor(key, pool)
	if b == nil {
		return nil
	}
	return b.on()
}

func (m *MockManager) teardownBoundFor(key string, pool *map[string]struct{}) *teardownBound {
	owners := m.exact.poolOwners.Load()
	tests := m.exact.poolTests.Load()
	// The generation first, then the trees (the revision's sample-read-install
	// idiom): a bound read from trees a staging swaps meanwhile is cached
	// under a generation that is already old. The staging generation, not
	// Revision: the bound reads the trees, the pool's names and its owners
	// alone, which no consume under exact serving changes, so a read between
	// tests after each call's consume does not walk the whole staged set
	// again.
	rev := m.StagingGeneration()
	times := m.exact.times.Load()
	if c := m.exact.teardownLast.Load(); c != nil && c.rev == rev && c.pool == pool && c.owners == owners && c.tests == tests && c.times == times && c.key == key {
		return c
	}
	b := &teardownBound{rev: rev, pool: pool, owners: owners, tests: tests, times: times, key: key}
	runs := newRunClocks(tests)
	// bounds reports whether a recording named name bounds key's process.
	bounds := func(name string, protocolPhase bool) bool {
		if _, inPool := (*pool)[name]; inPool || protocolPhase {
			return false
		}
		if owners != nil && key != "" && key != models.PoolKeyNone {
			if k := (*owners)[name]; k != "" && k != key {
				return false
			}
		}
		return true
	}
	m.treesMu.RLock()
	trees := []*TreeDb{m.filtered, m.unfiltered, m.startup}
	m.treesMu.RUnlock()
	// visit moves the bound by one recording: a test's recording on no
	// clock once every recording's clock is read (runClocks).
	visit := func(name string, place time.Time, protocolPhase bool, clock string) {
		runs.note(name, clock)
		if !bounds(name, protocolPhase) {
			return
		}
		if clock == "" && runs.hold(name, place) {
			return
		}
		b.add(clock, place)
	}
	for _, tree := range trees {
		for _, mk := range m.treeValues(tree, "") {
			visit(mk.Name, models.PlaceOf(mk), mk.IsProtocolPhase(), mockClock(mk))
		}
	}
	if times != nil && times.src != nil {
		err := times.src(func(name string, place time.Time, protocolPhase bool, clock string) bool {
			visit(name, place, protocolPhase, clock)
			return true
		})
		if err != nil {
			// The bound is not known: no teardown, not cached, so the
			// next read tries again.
			m.logger.Debug("the set's teardown bound could not read the recording's times", zap.Error(err))
			return nil
		}
	}
	runs.addTo(b)
	m.exact.teardownLast.Store(b)
	return b
}

// runClocks tells, under keploy mock replay, the run of a test's recording
// on no clock (teardownBy), from the scope table (SetPoolTests): a test is
// recorded by one record run, and each of a run's recordings is on that
// run's one clock or on none, so a test's recording on no clock is of the
// run whose clock the same test's other recordings are on. It bounds that
// clock, not every one: a partial record's recordings on no clock of the
// tests it recorded anew (a call whose parser names no clock) never move
// the teardown of the older run whose tests it kept. A recording on no
// clock that no test lists, or that a test lists whose recordings are on no
// clock, bounds every clock (fail closed), and one whose tests' recordings
// are on several clocks bounds each of them. nil, with no scope table, holds
// none: every recording on no clock bounds every clock.
type runClocks struct {
	tests *poolTests
	// clockOf is the clock of each recording a test lists that is on one.
	clockOf map[string]string
	// held are the bounding recordings on no clock a test lists, in the
	// order read, bounded once every clock is read (addTo).
	held []heldPlace
}

// heldPlace is a recording on no clock that runClocks holds: its name and
// its place (models.PlaceOf).
type heldPlace struct {
	name  string
	place time.Time
}

// newRunClocks is the run reading of tests, nil for none.
func newRunClocks(tests *poolTests) *runClocks {
	if tests == nil {
		return nil
	}
	return &runClocks{tests: tests, clockOf: map[string]string{}}
}

// note notes the clock of the recording named name, where a test lists it.
func (r *runClocks) note(name, clock string) {
	if r == nil || clock == "" || !r.listed(name) {
		return
	}
	r.clockOf[name] = clock
}

// listed reports whether a test lists the recording named name.
func (r *runClocks) listed(name string) bool {
	return r != nil && len(r.tests.of[name]) > 0
}

// hold keeps a test's recording on no clock until every clock is read,
// and reports whether it did: false for one no test lists.
func (r *runClocks) hold(name string, place time.Time) bool {
	if r == nil || !r.listed(name) {
		return false
	}
	r.held = append(r.held, heldPlace{name: name, place: place})
	return true
}

// addTo moves b by every held recording: on the clocks of its tests' runs
// (clocksOf), or on no clock where they name none.
func (r *runClocks) addTo(b *teardownBound) {
	if r == nil {
		return
	}
	byTest := map[string][]string{}
	for _, h := range r.held {
		clocks := r.clocksOf(h.name, byTest)
		if len(clocks) == 0 {
			b.add("", h.place)
			continue
		}
		for _, c := range clocks {
			b.add(c, h.place)
		}
	}
}

// clocksOf is the clocks of every test that lists the recording named name:
// of each, the clocks of the recordings it lists; nil when one of them lists
// none on a clock, whose run is then not known. byTest caches each test's.
func (r *runClocks) clocksOf(name string, byTest map[string][]string) []string {
	var out []string
	for _, id := range r.tests.of[name] {
		cs, ok := byTest[id]
		if !ok {
			for _, n := range r.tests.lists[id] {
				if c := r.clockOf[n]; c != "" && !slices.Contains(cs, c) {
					cs = append(cs, c)
				}
			}
			byTest[id] = cs
		}
		if len(cs) == 0 {
			return nil
		}
		for _, c := range cs {
			if !slices.Contains(out, c) {
				out = append(out, c)
			}
		}
	}
	return out
}

// teardownBound is teardownAfter's bound for keploy mock replay: the latest
// place (models.PlaceOf) of the data-plane recordings of the set outside the
// pool that bound key's process, of every clock (last), of those on no clock
// (unclocked) and of those on each clock (clocks), as the trees stood at
// generation rev (MockManager.StagingGeneration) under the scope table pool
// and owners, with the set's recordings on disk read from times: the
// per-test reads after the tests read it once per staging generation, not
// every recording at every read. An exact serve moves Revision but
// not the staging generation: exact serving hides what it serves rather
// than deleting it from the trees, so the bound stands.
type teardownBound struct {
	rev       uint64
	pool      *map[string]struct{}
	owners    *map[string]string
	tests     *poolTests
	times     *recordingTimes
	key       string
	last      time.Time
	unclocked time.Time
	clocks    map[string]time.Time
}

// add moves the bound to at, the place of a recording on clock, where it is
// later.
func (b *teardownBound) add(clock string, at time.Time) {
	if at.After(b.last) {
		b.last = at
	}
	if clock == "" {
		if at.After(b.unclocked) {
			b.unclocked = at
		}
		return
	}
	if at.After(b.clocks[clock]) {
		if b.clocks == nil {
			b.clocks = make(map[string]time.Time)
		}
		b.clocks[clock] = at
	}
}

// on is the bound's teardownBy: nil when no recording bounds key's process.
func (b *teardownBound) on() func(clock string) func(time.Time) bool {
	if b.last.IsZero() {
		return nil
	}
	return b.after
}

// after is the bound of a recording on clock: the latest recording on that
// clock or on none, and of one on no clock, the latest of every clock; nil
// for a zero bound.
func (b *teardownBound) after(clock string) func(time.Time) bool {
	last := b.last
	if clock != "" {
		last = b.clocks[clock]
		if b.unclocked.After(last) {
			last = b.unclocked
		}
	}
	if last.IsZero() {
		return nil
	}
	return last.Before
}

// exactPerTest is v's per-test read of staged, of kind (exactView.perTest),
// with the startup tree's recordings of kind the read takes (exactFromStartup).
func (m *MockManager) exactPerTest(v *exactView, kind models.Kind, staged []*models.Mock) []*models.Mock {
	if tierReadsWalk.Load() {
		return v.perTest(kind, staged, m.exactFromStartup(v, kind))
	}
	teardown, tdCursor, tdBG := m.exactFromStartupForPerTest(v, kind)
	own := v.unanswered(kind)
	rest := v.keepPerTestFromShown(staged, teardown, tdCursor, tdBG, len(own) == 0)
	if len(rest) == 0 {
		return own
	}
	if len(own) == 0 {
		return rest
	}
	return append(own, rest...)
}

// exactFromStartup is what v's per-test read of kind takes of the startup
// tree (perTestFromStartup), nil when it takes none.
func (m *MockManager) exactFromStartup(v *exactView, kind models.Kind) []*models.Mock {
	fired := m.exact.fired.Load()
	if v.test == "" && !v.afterTests(fired) {
		return nil
	}
	if v.test != "" && !tierReadsWalk.Load() {
		w, _, _ := v.shownWorkerDataOf(m.startupTree(), kind, false)
		return w
	}
	// What the view shows of the startup tier: perTest keeps only those.
	return m.perTestFromStartup(v, v.shownOf(m.startupTree(), kind), fired)
}

// exactFromStartupForPerTest is exactFromStartup returning cursor and
// backgroundOrder metadata so keepPerTestFromShown avoids redundant passes.
func (m *MockManager) exactFromStartupForPerTest(v *exactView, kind models.Kind) (mocks []*models.Mock, hasCursor, bgOrdered bool) {
	fired := m.exact.fired.Load()
	if v.test == "" && !v.afterTests(fired) {
		return nil, false, false
	}
	if !tierReadsWalk.Load() {
		if v.test != "" {
			return v.shownWorkerDataOf(m.startupTree(), kind, v.bg != nil)
		}
		if res, hc, ok := m.shownAfterTestsOf(v, m.startupTree(), kind); ok {
			return res, hc, false
		}
	}
	return m.perTestFromStartup(v, v.shownOf(m.startupTree(), kind), fired), true, false
}

func (m *MockManager) exactFromStartupKeyed(v *exactView, ix *integrations.MockIndex, key string) []*models.Mock {
	fired := m.exact.fired.Load()
	if v.test == "" && !v.afterTests(fired) {
		return nil
	}
	if v.test != "" {
		return v.shownWorkerDataKeyed(m.startupTree(), ix, key)
	}
	return m.shownAfterTestsKeyed(v, m.startupTree(), ix, key)
}

// perTestFromStartup is what a per-test read in v takes of startup (what v
// shows of the startup tree) after the per-test tier: in a test's window the
// worker scope's data-plane recordings (windowWorker); between tests, once
// the first test fired (fired), the set's teardown (teardown), then the rest
// of the worker scope's; else nothing.
// Every per-test read (exactPerTest, the round snapshot, SharedMocks) takes
// it through here, so they read one set.
func (m *MockManager) perTestFromStartup(v *exactView, startup []*models.Mock, fired bool) []*models.Mock {
	if v.test != "" {
		return v.windowWorker(startup)
	}
	if !v.afterTests(fired) {
		return nil
	}
	// The worker scope too: a parser that reads per-test-lifetime
	// recordings through its per-test reads alone once a test fired (Mongo)
	// would else answer a worker: one between tests only until the first
	// test fired. Each once, the teardown's first.
	td := m.teardown(v.poolKey, startup)
	w := v.windowWorker(startup)
	if len(w) == 0 {
		return td
	}
	if len(td) == 0 {
		return w
	}
	seen := make(map[*models.Mock]struct{}, len(td))
	for _, mk := range td {
		seen[mk] = struct{}{}
	}
	out := append(make([]*models.Mock, 0, len(td)+len(w)), td...)
	for _, mk := range w {
		if _, dup := seen[mk]; !dup {
			out = append(out, mk)
		}
	}
	return out
}

// windowWorker is, of startup, the worker scope's recordings that are not
// protocol-phase: a test's per-test read takes them, so a worker: recording
// answers in a test's window whatever tier a parser reads it from. The
// staging files a per-test-lifetime recording in the startup tree alone, and
// a parser that serves only session-lifetime recordings from its session
// tier (Postgres) reads per-test-lifetime ones from its per-test tier only:
// without this, a recording a mapping edit moved to worker: answered no call
// in any window. Each answers at most one call in the windows of the staging
// (spendsInTests), whichever read offered it.
func (v *exactView) windowWorker(startup []*models.Mock) []*models.Mock {
	var out []*models.Mock
	for _, mk := range startup {
		if mk != nil && v.isWorker(mk.Name) && !mk.IsProtocolPhase() {
			out = append(out, mk)
		}
	}
	return out
}

// rangeExactPerTest calls fn with each mock of exactPerTest(v, kind, staged
// of tree) in order until fn returns false. The test's own unanswered mocks
// are read first, a few at a time (rangeUnanswered); the tier is read only
// when fn has not stopped by then, so a parser that stops at the test's next
// recording reads neither the tier nor the mocks the test answered.
func (m *MockManager) rangeExactPerTest(v *exactView, kind models.Kind, tree *TreeDb, fn func(*models.Mock) bool) {
	if !v.rangeUnansweredCached(kind, false, fn) {
		return
	}
	for _, mk := range m.exactPerTestRestIn(v, kind, tree, kind) {
		if !fn(mk) {
			return
		}
	}
}

// reusable is a session-tier read under exact serving: the open test's
// unanswered mocks staged in that tier, then what the view shows of the
// session and the startup trees (each mock once). The reusable tiers show
// one set, whichever a parser reads: the staging filed the pool in both, a
// per-test-lifetime mock in the startup tree only, and a parser that reads
// one tier alone (enterprise SQS reads the session tier, Kafka never the
// startup tier) finds everything the view shows it.
func (v *exactView) reusable(kind models.Kind, staged ...[]*models.Mock) []*models.Mock {
	// Between tests a pool view's ahead (per-test mocks, in flight when the
	// next test began) is in every reusable read too: a tier-routing parser
	// reads only the reusable tiers while no test is open.
	return v.reusableWithMode(kind, v.unanswered(kind, v.test != ""), v.shows, true, staged...)
}

// reusableWith is reusable led by out, with show in place of shows
// (keepWith): SharedMocks reads it led by nothing, with showsStatic.
func (v *exactView) reusableWith(kind models.Kind, out []*models.Mock, show func(*models.Mock) bool, staged ...[]*models.Mock) []*models.Mock {
	return v.reusableWithMode(kind, out, show, false, staged...)
}

func (v *exactView) reusableWithMode(kind models.Kind, out []*models.Mock, show func(*models.Mock) bool, fromShownShows bool, staged ...[]*models.Mock) []*models.Mock {
	if v.bg == nil && (len(out) == 0 || (v.test != "" && fromShownShows && !tierReadsWalk.Load())) {
		var nonEmptyLists [2][]*models.Mock
		nonEmpty := 0
		for _, list := range staged {
			if len(list) > 0 {
				if nonEmpty < 2 {
					nonEmptyLists[nonEmpty] = list
				}
				nonEmpty++
			}
		}
		if nonEmpty == 0 {
			if len(out) == 0 {
				return nil
			}
			return out
		}
		if nonEmpty == 1 || (nonEmpty == 2 && fromShownShows && !tierReadsWalk.Load()) {
			var only []*models.Mock
			var kindFiltered bool
			verifiedShown := false
			mayHaveCursor := true
			if nonEmpty == 1 {
				only = nonEmptyLists[0]
				if fromShownShows && !tierReadsWalk.Load() {
					verifiedShown, mayHaveCursor = v.shownSliceMeta(only)
				}
				if verifiedShown {
					viewNarrowed.Add(uint64(len(only)))
				}
			} else {
				ok0, _, e0 := v.shownSliceMetaEntry(nonEmptyLists[0])
				ok1, _, e1 := v.shownSliceMetaEntry(nonEmptyLists[1])
				if ok0 && ok1 {
					verifiedShown = true
					viewNarrowed.Add(uint64(len(nonEmptyLists[0]) + len(nonEmptyLists[1])))
					if e0 != nil && e1 != nil {
						only, mayHaveCursor = cachedSharedUnion(kind, e0, e1)
					} else {
						only, mayHaveCursor = v.cachedReusableUnion(kind, nonEmptyLists[0], nonEmptyLists[1])
					}
					kindFiltered = true
				}
			}
			if verifiedShown {
				spentMapN := v.spentMapN.Load()
				hasSpent := spentMapN > 0 || syncMapNonEmpty(&v.spent)
				useSpentMap := spentMapN > 0
				var st *outsideState
				if v.outside != nil && v.epoch != nil {
					if cur := v.outside.cur.Load(); cur != nil && cur.epoch == v.epoch.Load() {
						st = cur
					}
				}
				hasOutsideSpent := st.anySpent()
				hasLearned := v.kept != nil && v.kept.cur.Load() != nil
				var outSeen map[*models.Mock]struct{}
				if len(out) > 0 {
					outSeen = make(map[*models.Mock]struct{}, len(out))
					for _, mk := range out {
						outSeen[mk] = struct{}{}
					}
				}
				if !hasSpent && !hasOutsideSpent && !hasLearned && (kind == "" || kindFiltered) {
					stagedRes := only
					if len(outSeen) > 0 {
						var filtered []*models.Mock
						for idx, mk := range only {
							if _, dup := outSeen[mk]; dup {
								if filtered == nil {
									filtered = append(make([]*models.Mock, 0, len(only)-1), only[:idx]...)
								}
								continue
							}
							if filtered != nil {
								filtered = append(filtered, mk)
							}
						}
						if filtered != nil {
							stagedRes = filtered
						}
					}
					res := v.orderUsedLastWithCursorHint(stagedRes, v.atAppStart && v.startSchedule.Len() > 0, mayHaveCursor)
					if len(out) > 0 {
						return append(out, res...)
					}
					if len(res) > 0 && &res[0] == &only[0] {
						cp := make([]*models.Mock, len(res))
						copy(cp, res)
						return cp
					}
					return res
				}
				windowed := v.test != ""
				var series *seriesIndex
				var trails *map[string]string
				if hasOutsideSpent {
					if v.series != nil {
						series = v.series.Load()
					}
					if v.trails != nil {
						trails = v.trails.Load()
					}
				}
				stagedOut := make([]*models.Mock, 0, len(only))
				if useSpentMap {
					v.spentMu.RLock()
				}
				for _, mk := range only {
					if !kindFiltered && kind != "" && mk.Kind != kind {
						continue
					}
					if hasSpent {
						if useSpentMap {
							if _, spent := v.spentNames[mk.Name]; spent {
								continue
							}
						} else if v.spentIn(mk.Name) {
							continue
						}
					}
					if hasOutsideSpent && outsideSpent(st, series, trails, mk.Name, v.isWorker(mk.Name), windowed) {
						continue
					}
					if hasLearned {
						mk = v.learned(mk)
					}
					if len(outSeen) > 0 {
						if _, dup := outSeen[mk]; dup {
							continue
						}
					}
					stagedOut = append(stagedOut, mk)
				}
				if useSpentMap {
					v.spentMu.RUnlock()
				}
				res := v.orderUsedLastWithCursorHint(stagedOut, v.atAppStart && v.startSchedule.Len() > 0, mayHaveCursor)
				if len(out) > 0 {
					return append(out, res...)
				}
				return res
			}
			if nonEmpty == 1 && len(out) == 0 {
				viewNarrowed.Add(uint64(len(only)))
				out = make([]*models.Mock, 0, len(only))
				for _, mk := range only {
					if !show(mk) {
						continue
					}
					mk = v.learned(mk)
					if kind != "" && mk.Kind != kind {
						continue
					}
					out = append(out, mk)
				}
				return v.gapOrder(out)
			}
		}
	}
	seen := make(map[*models.Mock]struct{}, len(out))
	if v.bg != nil {
		// One order across the tiers (backgroundOrder), each mock once.
		var all []*models.Mock
		for _, list := range staged {
			viewNarrowed.Add(uint64(len(list)))
			for _, mk := range list {
				if _, dup := seen[mk]; dup || (kind != "" && mk.Kind != kind) {
					continue
				}
				seen[mk] = struct{}{}
				all = append(all, mk)
			}
		}
		return v.gapOrder(v.backgroundOrder(out, all, show))
	}
	for _, list := range staged {
		viewNarrowed.Add(uint64(len(list)))
		for _, mk := range list {
			if !show(mk) {
				continue
			}
			mk = v.learned(mk)
			if _, dup := seen[mk]; dup || (kind != "" && mk.Kind != kind) {
				continue
			}
			seen[mk] = struct{}{}
			out = append(out, mk)
		}
	}
	return v.gapOrder(out)
}

// OutsideTestPool implements integrations.OutsideTestPoolReader: while no test
// is open under exact serving, returns the outside-of-test candidate pool
// separated from the next test's unanswered in-flight ("ahead") recordings.
func (m *MockManager) OutsideTestPool(kind models.Kind) (pool, ahead []*models.Mock, ok bool) {
	return m.outsideTestPoolIn(m.activeReadView(), kind)
}

var _ integrations.OutsideTestPoolReader = (*MockManager)(nil)

// RangeResidentOutsideStaged implements integrations.ResidentOutsideStagedRanger:
// visits all staged resident outside-pool recordings of kind (including
// already-used recordings and background-pool / worker recordings visible
// inside an open test) without promoting off-heap recordings into memory.
func (m *MockManager) RangeResidentOutsideStaged(kind models.Kind, visit func(*models.Mock) bool) {
	m.rangeResidentOutsideStagedIn(m.activeReadView(), kind, visit)
}

var _ integrations.ResidentOutsideStagedRanger = (*MockManager)(nil)

func (m *MockManager) rangeResidentOutsideStagedIn(v *exactView, kind models.Kind, visit func(*models.Mock) bool) {
	if visit == nil {
		return
	}
	stTree := m.startupTree()
	var held map[string]struct{}
	seenName := make(map[string]struct{}, 16)
	var seenPtr map[*models.Mock]struct{}
	// Per-test recordings are placed in m.filteredTree() with IsFiltered=true;
	// outside-of-test data-plane writes legitimately have LifetimePerTest with
	// IsFiltered=false in m.startup/m.unfiltered, so only IsFiltered marks a
	// per-test mock here (and m.filteredTree() is never scanned for v==nil or
	// v.atAppStart).
	isPerTestMock := func(mk *models.Mock) bool {
		return mk.TestModeInfo.IsFiltered
	}
	emit := func(mk *models.Mock, checkServes bool) bool {
		if mk == nil || (kind != "" && mk.Kind != kind) {
			return true
		}
		if v == nil {
			if isPerTestMock(mk) {
				return true
			}
			if checkServes && stTree != nil && !stTree.serves(mk) {
				if mk.Name != "" {
					if held == nil {
						held = make(map[string]struct{}, 8)
					}
					held[mk.Name] = struct{}{}
				}
				return true
			}
		} else {
			if v.holds(mk.Name) || v.holdsTrailing(mk.Name) {
				return true
			}
			if _, rep := v.sourcesReplaced[mk.Name]; rep {
				return true
			}
			if v.atAppStart {
				if isPerTestMock(mk) && !mk.IsProtocolPhase() && !v.isWorker(mk.Name) && !v.isReusableWorkerMock(mk) && (v.bg == nil || !v.bg.inPool(mk.Name)) {
					return true
				}
				if checkServes && stTree != nil && !stTree.serves(mk) {
					if mk.Name != "" {
						if held == nil {
							held = make(map[string]struct{}, 8)
						}
						held[mk.Name] = struct{}{}
					}
					return true
				}
				if !v.isReusableWorkerMock(mk) && v.isLaterPauseAtAppStart(mk) {
					return true
				}
			} else if !v.showsStaticTo(mk, v.test != "") {
				return true
			}
		}
		if mk.Name != "" {
			if held != nil {
				if _, isHeld := held[mk.Name]; isHeld {
					return true
				}
			}
			if _, dup := seenName[mk.Name]; dup {
				return true
			}
			seenName[mk.Name] = struct{}{}
		} else {
			if seenPtr == nil {
				seenPtr = make(map[*models.Mock]struct{}, 8)
			}
			if _, dup := seenPtr[mk]; dup {
				return true
			}
			seenPtr[mk] = struct{}{}
		}
		if v != nil {
			return visit(v.learned(mk))
		}
		return visit(mk)
	}
	if stTree != nil {
		for _, mk := range m.treeValues(stTree, kind) {
			if !emit(mk, true) {
				return
			}
		}
	}
	// Never scan filteredTree in default unscoped mode (v == nil) or at app
	// start (v.atAppStart): filteredTree holds per-test LifetimePerTest
	// recordings that must never leak into outside-of-test fallback walks.
	if v != nil && !v.atAppStart {
		for _, mk := range m.treeValues(m.filteredTree(), kind) {
			if !emit(mk, false) {
				return
			}
		}
	}
	for _, mk := range m.treeValues(m.unfilteredTree(), kind) {
		if !emit(mk, false) {
			return
		}
	}
}

// OutsideTrailingPool implements integrations.OutsideTrailingPoolReader: while
// no test is open under exact serving, returns the ended test's unconsumed
// trailing recordings of kind in a list strictly separate from OutsideTestPool.
func (m *MockManager) OutsideTrailingPool(kind models.Kind) ([]*models.Mock, bool) {
	return m.outsideTrailingPoolIn(m.activeReadView(), kind)
}

func (m *MockManager) outsideTrailingPoolIn(v *exactView, kind models.Kind) ([]*models.Mock, bool) {
	if v == nil || v.test != "" {
		return nil, false
	}
	return v.unansweredTrailing(kind), true
}

var _ integrations.OutsideTrailingPoolReader = (*MockManager)(nil)

// IsOutsideTest implements integrations.IsOutsideTestReader with zero
// allocations, matching the ok result of OutsideTestPool.
func (m *MockManager) IsOutsideTest() bool {
	return m.isOutsideTestIn(m.activeReadView())
}

var _ integrations.IsOutsideTestReader = (*MockManager)(nil)

// isOutsideTestUnscoped is the zero-allocation eligibility gate matching
// outsideTestPoolUnscoped when no exact view is installed:
//   - Any open test scope or active test window returns false.
//   - SDK-scoped keploy mock replay (exact.matching && (suiteScoped || scopedSuite))
//     returns true outside any open scope/window.
//   - Default-mode keploy test (exactView == nil) returns true outside any
//     active test window when either a real test window has already fired
//     (closed-window gap after CloseActiveTestWindow) or a recorded test-window
//     schedule is installed for the set (SeedRecordedWindows -> testWindows).
//   - Non-SDK unscoped keploy mock replay and bare SetMocks have neither and
//     keep returning false.
func (m *MockManager) isOutsideTestUnscoped(suiteScoped bool) bool {
	m.windowMu.RLock()
	open := m.scopeOpen
	active := m.windowActiveLocked()
	m.windowMu.RUnlock()
	if open {
		return false
	}
	if m.exact.matching.Load() && (suiteScoped || m.exact.scopedSuite.Load()) {
		return true
	}
	if active {
		return false
	}
	return m.testFiredAtomic.Load() || m.testWindows.Load().Len() > 0
}

// isOutsideTestIn computes IsOutsideTest against v (the view in force, or the
// call's held view in heldScope) with zero allocations.
func (m *MockManager) isOutsideTestIn(v *exactView) bool {
	if v == nil {
		return m.isOutsideTestUnscoped(false)
	}
	return v.test == ""
}

// outsideTestPoolUnscoped is the single eligibility gate for OutsideTestPool
// when no exact view is installed:
//   - SDK-scoped mock replay (exact.matching && (suiteScoped || scopedSuite)):
//     return ok=true with the unspent staged pool while no scope is open, and
//     ok=false while a global test scope is open.
//   - Default-mode windowed keploy test (testFiredAtomic || testWindows.Len() > 0):
//     return ok=true outside any active test window or open scope, and ok=false
//     while a test window or scope is active.
//   - Non-SDK unscoped mock replay and bare SetMocks: return ok=false.
func (m *MockManager) outsideTestPoolUnscoped(kind models.Kind, suiteScoped bool) ([]*models.Mock, bool) {
	if !m.isOutsideTestUnscoped(suiteScoped) {
		return nil, false
	}
	return m.unscopedOutsidePool(kind), true
}

func (m *MockManager) noteBareStartRead(v *exactView) {
	if v != nil && v.atAppStart && v.startSchedule.Len() > 0 {
		m.exact.lastBareReadSeq.Store(m.exact.startKeepSeq.Load())
	}
}

// outsideTestPoolIn computes OutsideTestPool against v (the view in force, or
// the call's held view in heldScope).
func (m *MockManager) outsideTestPoolIn(v *exactView, kind models.Kind) (pool, ahead []*models.Mock, ok bool) {
	if v == nil {
		pool, ok = m.outsideTestPoolUnscoped(kind, false)
		return pool, nil, ok
	}
	if v.test != "" {
		return nil, nil, false
	}
	m.noteBareStartRead(v)
	ahead = v.unanswered(kind)
	if v.atAppStart {
		// App startup before the first test: match the released initial
		// staging startup pool by exposing every unspent staged recording of
		// kind across startup, filtered, and unfiltered trees, excluding any
		// held post-boot answer-placed mocks and any ahead recordings.
		stTree := m.startupTree()
		filtTree := m.filteredTree()
		unfiltTree := m.unfilteredTree()
		var startCutoff time.Time
		var hasSessionCalls, hasStagedAtStaging, hasCarryOver, hasReusable bool
		if v.startSchedule.Len() > 0 {
			startCutoff = v.startSchedule.Window(0).Start
			hasSessionCalls = models.SessionCallsDeclared()
			hasStagedAtStaging = models.StagedAtStagingRegistered()
			hasCarryOver = models.CarryOverRegistered()
			hasReusable = len(v.reusableWorker) > 0 || len(v.reusableWorkerRules) > 0
		}
		var stVals, filtVals, unfiltVals []*models.Mock
		preFiltered := !bootEarlyStopDisabled.Load()
		if preFiltered {
			rulesGen := models.MockRulesGeneration()
			var reusableFn func(*models.Mock) bool
			var ackAllowFn func(*models.Mock) bool
			var bootViewID uint64
			if hasReusable {
				reusableFn = v.isReusableWorkerMock
				bootViewID = v.viewID
			}
			if kind == "" || kind == models.HTTP || kind == models.HTTP2 {
				ackAllowFn = v.allowsAppStartNoDataAck
				bootViewID = v.viewID
			}
			if stTree != nil {
				stVals = stTree.bootAppStartValues(kind, startCutoff, hasSessionCalls, hasStagedAtStaging, hasCarryOver, rulesGen, bootViewID, reusableFn, ackAllowFn)
			}
			if filtTree != nil {
				filtVals = filtTree.bootAppStartValues(kind, startCutoff, hasSessionCalls, hasStagedAtStaging, hasCarryOver, rulesGen, bootViewID, reusableFn, ackAllowFn)
			}
			if unfiltTree != nil {
				unfiltVals = unfiltTree.bootAppStartValues(kind, startCutoff, hasSessionCalls, hasStagedAtStaging, hasCarryOver, rulesGen, bootViewID, reusableFn, ackAllowFn)
			}
		} else {
			if stTree != nil {
				stVals = m.treeValues(stTree, kind)
			}
			filtVals = m.treeValues(filtTree, kind)
			unfiltVals = m.treeValues(unfiltTree, kind)
		}
		est := len(stVals) + len(filtVals) + len(unfiltVals)
		var onlyTree *TreeDb
		nonEmptyTrees := 0
		if len(stVals) > 0 {
			nonEmptyTrees++
			onlyTree = stTree
		}
		if len(filtVals) > 0 {
			nonEmptyTrees++
			onlyTree = filtTree
		}
		if len(unfiltVals) > 0 {
			nonEmptyTrees++
			onlyTree = unfiltTree
		}
		var held map[string]struct{}
		var seenName map[string]struct{}
		if nonEmptyTrees > 1 || (onlyTree != nil && onlyTree.hasDuplicateNames()) {
			seenName = make(map[string]struct{}, est)
		}
		var seenPtr map[*models.Mock]struct{}
		pool = make([]*models.Mock, 0, est)
		appendBoot := func(mk *models.Mock, checkServes bool) {
			if mk == nil || (kind != "" && mk.Kind != kind) {
				return
			}
			if !preFiltered && !startCutoff.IsZero() && (!hasReusable || !v.isReusableWorkerMock(mk)) &&
				isLaterPauseAtCutoffWithAck(mk, startCutoff, hasSessionCalls, hasStagedAtStaging, hasCarryOver, v.allowsAppStartNoDataAck(mk)) {
				return
			}
			if checkServes && stTree != nil && !stTree.serves(mk) {
				if mk.Name != "" {
					if held == nil {
						held = make(map[string]struct{}, 8)
					}
					held[mk.Name] = struct{}{}
				}
				return
			}
			if mk.Name != "" {
				if held != nil {
					if _, isHeld := held[mk.Name]; isHeld {
						return
					}
				}
				if v.holds(mk.Name) {
					return
				}
				if _, rep := v.sourcesReplaced[mk.Name]; rep {
					return
				}
				if v.spentIn(mk.Name) || v.spentOutsideIn(mk.Name, false) {
					return
				}
				if seenName != nil {
					if _, dup := seenName[mk.Name]; dup {
						return
					}
					seenName[mk.Name] = struct{}{}
				}
			} else {
				if seenPtr == nil {
					seenPtr = make(map[*models.Mock]struct{}, 8)
				}
				if _, dup := seenPtr[mk]; dup {
					return
				}
				seenPtr[mk] = struct{}{}
			}
			if m.bootConsumed(mk) {
				return
			}
			pool = append(pool, v.learned(mk))
		}
		for _, mk := range stVals {
			appendBoot(mk, true)
		}
		for _, mk := range filtVals {
			appendBoot(mk, false)
		}
		for _, mk := range unfiltVals {
			appendBoot(mk, false)
		}
		v.bootOfferedMu.Lock()
		if v.bootOfferedKinds == nil {
			v.bootOfferedKinds = make(map[models.Kind]bool, 4)
		}
		v.bootOfferedKinds[kind] = true
		if len(held) > 0 {
			if v.bootHeld == nil {
				v.bootHeld = make(map[string]struct{}, len(held))
			}
			for name := range held {
				v.bootHeld[name] = struct{}{}
			}
		}
		v.bootOfferedMu.Unlock()
		return v.outsidePoolOrder(pool), ahead, true
	}

	// Between tests after the first test has fired: return the pool
	// recordings v shows across all staged trees, strictly excluding ahead
	// (v.holds) and trailing (v.holdsTrailing) and deduplicated by recording name.
	show := func(mk *models.Mock) bool {
		return mk != nil && !v.holds(mk.Name) && !v.holdsTrailing(mk.Name) && v.shows(mk)
	}
	raw := v.reusableWithMode(kind, nil, show, len(v.index) == 0 && len(v.trailing) == 0,
		v.shownOf(m.startupTree(), kind),
		v.shownOf(m.unfilteredTree(), kind),
		v.shownOf(m.filteredTree(), kind),
	)
	if len(raw) == 0 {
		return nil, ahead, true
	}
	seenName := make(map[string]struct{}, len(raw))
	seenPtr := make(map[*models.Mock]struct{}, len(raw))
	pool = make([]*models.Mock, 0, len(raw))
	for _, mk := range raw {
		if mk == nil {
			continue
		}
		if mk.Name != "" {
			if _, dup := seenName[mk.Name]; dup {
				continue
			}
			seenName[mk.Name] = struct{}{}
		} else {
			if _, dup := seenPtr[mk]; dup {
				continue
			}
			seenPtr[mk] = struct{}{}
		}
		pool = append(pool, mk)
	}
	return v.outsidePoolOrder(pool), ahead, true
}

// unscopedOutsidePool collects all unspent staged recordings of kind across
// startup, filtered, and unfiltered trees when no exact view is installed
// (scoped mock replay outside any open test scope).
func (m *MockManager) unscopedOutsidePool(kind models.Kind) []*models.Mock {
	stTree := m.startupTree()
	held := map[string]struct{}{}
	seenName := map[string]struct{}{}
	seenPtr := map[*models.Mock]struct{}{}
	var pool []*models.Mock
	appendMock := func(mk *models.Mock, checkServes bool) {
		if mk == nil || (kind != "" && mk.Kind != kind) {
			return
		}
		if checkServes && stTree != nil && !stTree.serves(mk) {
			if mk.Name != "" {
				held[mk.Name] = struct{}{}
			}
			return
		}
		if mk.Name != "" {
			if _, isHeld := held[mk.Name]; isHeld {
				return
			}
			if _, dup := seenName[mk.Name]; dup {
				return
			}
			seenName[mk.Name] = struct{}{}
		} else {
			if _, dup := seenPtr[mk]; dup {
				return
			}
			seenPtr[mk] = struct{}{}
		}
		if m.bootConsumed(mk) {
			return
		}
		if mk.Name != "" && m.isUnscopedSpent(mk.Name) {
			return
		}
		pool = append(pool, mk)
	}
	if stTree != nil {
		for _, mk := range m.treeValues(stTree, kind) {
			appendMock(mk, true)
		}
	}
	for _, mk := range m.treeValues(m.filteredTree(), kind) {
		appendMock(mk, false)
	}
	for _, mk := range m.treeValues(m.unfilteredTree(), kind) {
		appendMock(mk, false)
	}
	if len(pool) < 2 || m.exact.unscopedKeptUsedN.Load() == 0 {
		return pool
	}
	return m.orderUnscopedUsedLast(pool)
}

func (m *MockManager) orderUnscopedUsedLast(in []*models.Mock) []*models.Mock {
	type usedEntry struct {
		mk      *models.Mock
		usedSeq uint64
		origIdx int
	}
	var rest []*models.Mock
	var used []usedEntry
	m.exact.unscopedSpentMu.RLock()
	for idx, mk := range in {
		if mk != nil && mk.Name != "" {
			if seq, ok := m.exact.unscopedKeptUsed[mk.Name]; ok {
				used = append(used, usedEntry{mk: mk, usedSeq: seq, origIdx: idx})
				continue
			}
		}
		rest = append(rest, mk)
	}
	m.exact.unscopedSpentMu.RUnlock()
	if len(used) == 0 {
		return in
	}
	sort.SliceStable(used, func(i, j int) bool {
		a, b := used[i], used[j]
		ta, tb := a.mk.Spec.ReqTimestampMock, b.mk.Spec.ReqTimestampMock
		if !ta.Equal(tb) {
			return ta.After(tb)
		}
		if a.mk.TestModeInfo.SortOrder != b.mk.TestModeInfo.SortOrder {
			return a.mk.TestModeInfo.SortOrder > b.mk.TestModeInfo.SortOrder
		}
		if a.usedSeq != b.usedSeq {
			return a.usedSeq > b.usedSeq
		}
		return a.origIdx > b.origIdx
	})
	for _, u := range used {
		rest = append(rest, u.mk)
	}
	return rest
}

// isDefaultPoolKey reports whether key is the default (non-mock-replay) pool
// key (either empty or models.PoolKeyNone).
func isDefaultPoolKey(key string) bool {
	return key == "" || key == models.PoolKeyNone
}

// isLaterPauseAtCutoffFast is isLaterPauseAtCutoff with pre-hoisted global
// registry flags so hot loops avoid acquiring global RWMutex locks per mock.
func isLaterPauseAtCutoffFast(mk *models.Mock, firstWindowStart time.Time, hasSessionCalls, hasStagedAtStaging, hasCarryOver bool) bool {
	return isLaterPauseAtCutoffWithAck(mk, firstWindowStart, hasSessionCalls, hasStagedAtStaging, hasCarryOver, true)
}

// isLaterPauseAtCutoffWithAck is isLaterPauseAtCutoffFast where allowNoDataAck
// controls whether a post-cutoff data-free SQS ack (isAppStartNoDataAck) is
// exempted from later-pause hiding.
func isLaterPauseAtCutoffWithAck(mk *models.Mock, firstWindowStart time.Time, hasSessionCalls, hasStagedAtStaging, hasCarryOver, allowNoDataAck bool) bool {
	if mk == nil || firstWindowStart.IsZero() {
		return false
	}
	if mk.TestModeInfo.Lifetime != models.LifetimePerTest || mk.IsProtocolPhase() {
		return false
	}
	if f := mk.Spec.Fault; f != nil && f.OpenAtStop {
		return false
	}
	// Fast path before consulting HTTP headers/bodies or hook registries:
	// untimed mocks and mocks placed before firstWindowStart can never be
	// hidden as later-pause recordings.
	reqT := mk.Spec.ReqTimestampMock
	resT := mk.Spec.ResTimestampMock
	if reqT.IsZero() && resT.IsZero() {
		return false
	}
	if !reqT.IsZero() && reqT.Before(firstWindowStart) && (resT.IsZero() || resT.Before(firstWindowStart)) {
		return false
	}
	if reqT.IsZero() || reqT.Before(firstWindowStart) || resT.IsZero() || resT.Before(firstWindowStart) {
		at := models.PlaceOf(mk)
		if at.IsZero() || at.Before(firstWindowStart) {
			return false
		}
	}
	if allowNoDataAck && isAppStartNoDataAck(mk) {
		return false
	}
	if hasSessionCalls && mk.ServedAsSessionCall() {
		return false
	}
	if hasStagedAtStaging && models.IsStagedAtStaging(mk) {
		return false
	}
	if hasCarryOver && models.IsCarryOver(mk) {
		return false
	}
	return true
}

// allowsAppStartNoDataAck reports whether v reaches mk at app start so a
// post-cutoff data-free SQS ack (isAppStartNoDataAck) may use the app-start
// exemption. Recordings excluded from the app-start view (such as an unreached
// placed worker entry whose place test has not opened yet, or a test's own
// recording) are neither in v.workerSrc nor in v.pool nor in v.bg, so they
// must remain hidden and refused at app start.
func (v *exactView) allowsAppStartNoDataAck(mk *models.Mock) bool {
	if v == nil || mk == nil || mk.Name == "" {
		return false
	}
	if v.isWorker(mk.Name) {
		return true
	}
	if _, ok := v.pool[mk.Name]; ok {
		return true
	}
	return v.bg != nil && v.bg.inPool(mk.Name) && !mk.IsAsync()
}

// isLaterPauseAtCutoff reports whether mk is a timed per-test data recording
// placed at or after firstWindowStart that the released version does not load at app start.
// Exempts protocol-phase, non-per-test lifetimes (connection/session), declared
// sessionCalls, staged-at-staging recordings (such as OpenAtStop boot watches),
// carry-over recordings (such as Pulsar sends near startup), and untimed mocks.
func isLaterPauseAtCutoff(mk *models.Mock, firstWindowStart time.Time) bool {
	if mk == nil || firstWindowStart.IsZero() {
		return false
	}
	return isLaterPauseAtCutoffFast(mk, firstWindowStart,
		models.SessionCallsDeclared(),
		models.StagedAtStagingRegistered(),
		models.CarryOverRegistered())
}

// isLaterPauseAtAppStart reports whether mk is a timed per-test data recording
// placed at or after the first recorded test window's start while v is the
// app-start view (before any test has opened). Under the released version initial staging,
// per-test mocks at or after the first test window are never staged at app
// start, while protocol-phase, connection-lifetime, session-lifetime (such as
// Generic/SQL Server and Pulsar), declared sessionCalls, OpenAtStop watches,
// carry-over mocks, untimed legacy mocks, Pause 0 recordings, lax-window sets,
// mock-replay sessions, and sets without a recorded window schedule remain
// visible so startonlylater never refuses more than the released version.
func (v *exactView) isLaterPauseAtAppStart(mk *models.Mock) bool {
	if v == nil || !v.atAppStart || mk == nil || v.startSchedule.Len() == 0 {
		return false
	}
	return isLaterPauseAtCutoffWithAck(mk, v.startSchedule.Window(0).Start,
		models.SessionCallsDeclared(),
		models.StagedAtStagingRegistered(),
		models.CarryOverRegistered(),
		v.allowsAppStartNoDataAck(mk))
}

// isPostStartAtAppStart reports whether mk is a timed non-protocol-phase
// recording placed at or after the first recorded test window's start while v
// is the app-start view (regardless of lifetime). Used to keep Pause 0
// recordings (unused and used) strictly ahead of later-pause and test-window
// session recordings at app start so startagain repeats Pause 0 while
// startonlylater still finds later session recordings as in the released version.
func (v *exactView) isPostStartAtAppStart(mk *models.Mock) bool {
	if v == nil || !v.atAppStart || mk == nil || v.startSchedule.Len() == 0 {
		return false
	}
	if mk.IsProtocolPhase() || mk.TestModeInfo.Lifetime == models.LifetimeConnection || mk.ServedAsSessionCall() {
		return false
	}
	at := models.PlaceOf(mk)
	if at.IsZero() {
		return false
	}
	return !at.Before(v.startSchedule.Window(0).Start)
}

// isBootOffered reports whether OutsideTestPool explicitly offered mk on
// this app-start view.
func (v *exactView) isBootOffered(mk *models.Mock) bool {
	if v == nil || mk == nil || mk.Name == "" || !v.atAppStart {
		return false
	}
	if !v.isReusableWorkerMock(mk) && v.isLaterPauseAtAppStart(mk) {
		return false
	}
	v.bootOfferedMu.RLock()
	offered := v.bootOfferedKinds[mk.Kind] || v.bootOfferedKinds[""]
	_, isHeld := v.bootHeld[mk.Name]
	v.bootOfferedMu.RUnlock()
	if !offered || isHeld {
		return false
	}
	if v.holds(mk.Name) || v.shows(mk) {
		return false
	}
	return true
}

// OutsideUsedBetween implements integrations.OutsideUsedBetweenReader,
// reporting whether name was already served outside tests or claimed by a test
// in the current staging epoch so gap-pool ordering prefers unused recordings.
func (m *MockManager) OutsideUsedBetween(name string) bool {
	if m == nil || name == "" {
		return false
	}
	v := m.exact.view.Load()
	if v == nil || v.epoch == nil {
		return false
	}
	e := v.epoch.Load()
	if v.outside != nil && v.outside.consumedOutsidePool(name, e) {
		return true
	}
	return v.claims != nil && v.claims.isUndatedClaimed(e, name)
}

// PoolOwnedClaimed implements integrations.PoolOwnedClaimedReader, reporting
// whether name is in the active pool view's immutable test-claimed snapshot.
func (m *MockManager) PoolOwnedClaimed(name string) bool {
	if m == nil || name == "" {
		return false
	}
	v := m.activeReadView()
	if v == nil || len(v.poolOwnedClaimed) == 0 || v.epoch == nil {
		return false
	}
	if v.installed.Epoch != v.epoch.Load() {
		return false
	}
	_, ok := v.poolOwnedClaimed[name]
	return ok
}

var _ integrations.PoolOwnedClaimedReader = (*MockManager)(nil)

// bootStagedVisible reports whether mk is a staged recording explicitly
// offered at app start (before the first test fires) through OutsideTestPool
// on v, so a parser's consume door accepts any boot recording that
// OutsideTestPool returned on v without relaxing ServeExactPool consume rules
// for views where OutsideTestPool was not consulted.
func (m *MockManager) bootStagedVisible(v *exactView, mk *models.Mock) bool {
	if v == nil || !v.atAppStart || mk == nil {
		return false
	}
	if !v.isReusableWorkerMock(mk) && v.isLaterPauseAtAppStart(mk) {
		return false
	}
	if !v.isBootOffered(mk) {
		return false
	}
	if v.holds(mk.Name) {
		return false
	}
	if _, replaced := v.sourcesReplaced[mk.Name]; replaced {
		return false
	}
	if v.spentIn(mk.Name) || v.spentOutsideIn(mk.Name, false) || m.bootConsumed(mk) {
		return false
	}
	staged := m.resolveOutsideStagedIn(v, m.outsideNow(), mk)
	if staged == nil || staged.Kind != mk.Kind {
		return false
	}
	if stTree := m.startupTree(); stTree != nil && !stTree.serves(staged) {
		return false
	}
	return true
}

// resolveAppStartDiskMock verifies and admits a single session-tier recording
// left on unfilteredDisk by exact staging when an app-start call misses the
// staged OutsideTestPool and finds the recording via RangeRecordedSet. It scans
// metadata names without decoding non-matching entries, has no entry cap, logs
// a warning on any read error, and admits only the single winning hit into
// st.admitted.
func (m *MockManager) resolveAppStartDiskMock(v *exactView, st *outsideState, mk *models.Mock) *models.Mock {
	if v == nil || !v.atAppStart || mk == nil || mk.Name == "" || mk.Kind == "" {
		return nil
	}
	if !v.isReusableWorkerMock(mk) && v.isLaterPauseAtAppStart(mk) {
		return nil
	}
	if mk.TestModeInfo.Lifetime == models.LifetimePerTest || m.activeUnfilteredWindow() != nil {
		return nil
	}
	if v.holds(mk.Name) || v.spentIn(mk.Name) || v.spentOutsideIn(mk.Name, false) || m.bootConsumed(mk) {
		return nil
	}
	if _, replaced := v.sourcesReplaced[mk.Name]; replaced {
		return nil
	}
	if st != nil && st.matchDiskVerified(mk) {
		actual, _ := st.loadOrStoreAdmittedExistingDisk(mk.Name, mk)
		return actual
	}
	m.exact.ofKind.mu.Lock()
	src := m.exact.ofKind.staged
	m.exact.ofKind.mu.Unlock()
	if src == nil {
		return nil
	}
	var found *models.Mock
	var loadErr error
	srcErr := src(mk.Kind, func(name string, load func() (*models.Mock, error)) bool {
		if name != mk.Name {
			return true
		}
		decoded, err := load()
		if err != nil {
			loadErr = err
			return false
		}
		if decoded != nil && decoded.TestModeInfo.Lifetime != models.LifetimePerTest {
			found = decoded
		}
		return false
	})
	if (srcErr != nil || loadErr != nil) && m.logger != nil {
		err := loadErr
		if err == nil {
			err = srcErr
		}
		m.logger.Warn("app-start disk verification of session recording hit a read error",
			zap.String("kind", string(mk.Kind)),
			zap.String("mock", mk.Name),
			zap.Error(err))
	}
	if found == nil {
		return nil
	}
	if st != nil {
		actual, _ := st.loadOrStoreAdmittedExistingDisk(found.Name, found)
		return actual
	}
	return found
}

// exactVerdict is how exact serving settles a consume a parser reports.
type exactVerdict int

const (
	// exactPass: a mock the view shows from the staged trees (protocol-phase,
	// or the pool slice between tests): consumed through its tier, as
	// without exact serving.
	exactPass exactVerdict = iota
	// exactServed: one of the open test's mocks, answering for the first
	// time; it answers nothing more until the test begins again.
	exactServed
	// exactRefused: a test mock that already answered, or a mock the view
	// does not show now (a parser that read before a begin or an end).
	exactRefused
)

// exactConsume settles a parser's consume of mk under exact serving. evicts
// is a delete door (DeleteFilteredMock, DeleteUnFilteredMock,
// DeleteStartupMock): a staged mock the view shows is then spent, and the
// staged trees keep it. A data-plane recording consumed with no test open is
// spent for the staging (consumeOutside); any other, until the view changes.
// One of the worker scope's consumed in a test's window is spent for the
// windows of the staging, and under the background rules one of the pool's
// is spent for the staging in a test or between tests, through a door that
// does not evict too.
//
// A consume that finds its view closed (a begin or an end replacing it) is no
// refusal: it waits until the replacing view is installed and the revisions
// moved, and is settled against that one (closedWait), as one that came a
// moment later would be.
func (m *MockManager) exactConsume(mk *models.Mock, evicts bool) exactVerdict {
	return m.exactConsumeAt(mk, evicts, nil, nil, nil)
}

// consumeAt is the one way through a consume door, and the one place that
// tells the served observer (observe, when not nil): only of a consume that
// went through, the view settling it as a serve or, passed to mk's tier, tier
// taking it. tier reports whether it did. With exact serving off the tier
// alone decides, and with g nothing is settled, since no round is read
// without it.
func (m *MockManager) consumeAt(mk *models.Mock, evicts bool, g *roundGuard, tier func() bool, observe func()) bool {
	var wrapped func(bool, string) bool
	if tier != nil {
		wrapped = func(bool, string) bool { return tier() }
	}
	return m.consumeAtOptEpoch(mk, evicts, restoreDoorNone, g, 0, false, relaxModeDefault, wrapped, observe)
}

func (m *MockManager) consumeAtOptEpoch(mk *models.Mock, evicts bool, door outsideRestoreDoor, g *roundGuard, epochAtEntry uint64, forcePII bool, mode unscopedRelaxMode, tier func(bool, string) bool, observe func()) bool {
	m.rearmConsumeMu.RLock()
	defer m.rearmConsumeMu.RUnlock()
	if m.exactView() != nil {
		return m.exactConsumeAtOpt(mk, evicts, door, g, epochAtEntry, forcePII, tier, observe) != exactRefused
	}
	relaxed := false
	flipManager := false
	if m.exact.matching.Load() && mode != relaxModeOutside && (forcePII || m.isPIIMaskedAnswer(nil, mk)) {
		switch mode {
		case relaxModeWorker:
			relaxed = true
		case relaxModeDefault:
			if !m.isOutsideTestForPIIRelax() {
				relaxed = true
				flipManager = true
			}
		}
	}
	var rawTier func() bool
	if tier != nil {
		rawTier = func() bool { return tier(relaxed, "") }
	}
	if handled, ok := m.consumeUnsetBackground(mk, evicts, g, relaxed, rawTier, observe); handled {
		if ok {
			if flipManager {
				m.exact.piiMaskedServed.Store(true)
				m.recordDeliveredFakesOnManager(mk)
			}
			if mk != nil && mk.Name != "" && m.IsTestWindowActive() {
				m.noteScopeUsed(mk.Name)
			}
		}
		return ok
	}
	if g.checks() {
		g.refuse("exact serving is off")
		return false
	}
	if !tier(relaxed, "") {
		return false
	}
	if mk != nil && mk.Name != "" && m.IsTestWindowActive() {
		m.noteScopeUsed(mk.Name)
	}
	if flipManager {
		m.exact.piiMaskedServed.Store(true)
		m.recordDeliveredFakesOnManager(mk)
	}
	if observe != nil {
		observe()
	}
	return true
}

// exactConsumeAt is exactConsume that tells the served observer (observe,
// when not nil, once) in the step that settles the consume, once it settled
// as a serve (exactServed, or exactPass and tier, when not nil, took it from
// its tier in that step), and, with g, settles it only while the store is
// still at g's round (roundGuard): a consume decided on a snapshot never
// lands in another staging, view or learn test. A consume refused (exactRefused:
// a mock the view does not show now, one that answered already, another test's
// claim, one the tier refused) tells the observer nothing, as one refused for
// g's round does: nothing served the mock, so the learn tracker neither
// numbers it nor counts its request as a serve (learn.Flight), and the open
// test's account (ServedInOpenTest) does not hold it. Each settle holds the
// round lock (exact_round.go), as every snapshot does, so a snapshot sees a
// consume, its take and the observer's account of it all, or none of them.
//
// tier runs at most once, holding the round lock, so it takes no lock that
// must come before it (swapMu): what it reads of the staging its door
// prepared before it (learnedAfterEndPrepared). Only UpdateUnFilteredMock's
// and MarkMockAsUsed's tiers run here: a view never passes a delete door's
// consume (exactConsumeIn settles those itself), so a delete tier, which
// reads the staging under swapMu, runs only with exact serving off.
func (m *MockManager) exactConsumeAt(mk *models.Mock, evicts bool, g *roundGuard, tier func(bool, string) bool, observe func()) exactVerdict {
	return m.exactConsumeAtOpt(mk, evicts, restoreDoorNone, g, 0, false, tier, observe)
}

func (m *MockManager) exactConsumeAtOpt(mk *models.Mock, evicts bool, door outsideRestoreDoor, g *roundGuard, epochAtEntry uint64, forcePII bool, tier func(bool, string) bool, observe func()) exactVerdict {
	if f := m.exact.round.onConsume.Load(); f != nil && mk != nil {
		(*f)(mk.Name)
	}
	attempts := 0
	callAt := time.Now()
	if g != nil && !g.callAt.IsZero() {
		callAt = g.callAt
	}
	return settleInForce(m, exactRefused, func(v *exactView) (exactVerdict, <-chan struct{}) {
		if g != nil && g.readIn != nil && g.readIn.isPreSendPool {
			v = g.readIn
		} else if v != nil && v.isBeforeReqSent(callAt) {
			v = v.preSendPool
		}
		retried := attempts > 0
		attempts++
		openAtStop := mk != nil && mk.FaultOf() != nil && mk.FaultOf().OpenAtStop
		sameEpochOutside := v != nil && v.test == "" && !g.windowed(v) && mk != nil && !mk.IsProtocolPhase() &&
			((retried && (epochAtEntry == 0 || m.stagingEpoch.Load() == epochAtEntry)) ||
				(epochAtEntry != 0 && m.stagingEpoch.Load() == epochAtEntry))
		checkView := v
		if target := relaxationTarget(v, g); target != nil {
			checkView = target
		}
		ownPoolDeliv := false
		if v != nil && mk != nil && len(v.owned) > 0 {
			if idx, own := v.index[mk.Name]; own {
				if (models.IsMessageDelivery(mk) || models.IsMessageDelivery(v.owned[idx])) &&
					(v.isCand(idx) || m.isPoolRecording(v, mk.Name)) {
					ownPoolDeliv = true
				}
			}
		}
		if ownPoolDeliv {
			// Prepare outsideState before taking round.mu so claiming a pool
			// or candidate message delivery can mark outsideState.deliveryUsed
			// under round.mu without violating swapMu -> round.mu lock order.
			m.prepareOutside()
		} else if v != nil && mk != nil && (openAtStop || evicts || sameEpochOutside || (v.atAppStart && v.isBootOffered(mk)) || checkView.spendsInTests(mk, g.windowed(v)) || checkView.spendsBetween(mk, g.windowed(v)) || checkView.spendsAsPool(mk) || (v.test == "" && !mk.IsProtocolPhase() && models.IsMessageDelivery(mk))) {
			_, own := v.index[mk.Name]
			_, tr := v.trailingIndex[mk.Name]
			if (!own && !tr) || (openAtStop && provenswitch.ExactMatching() && m.exact.learnEnded.Load()) {
				// What a spend reads (consumeOutside), and the staged
				// recording its take names (stagedRecording), before the
				// round lock: it reads the staging under swapMu.
				m.prepareOutside()
			}
		}
		m.lockRound()
		// A take the round moved under is refused, or waits for the install
		// its closing view announces and is settled again in the view that
		// follows (where the round moved): either way the served observer
		// is told nothing, of a mock nothing served.
		if ok, wait := m.guardLocked(g, v); !ok {
			return exactRefused, wait
		}
		verdict, wait, after := func() (exactVerdict, <-chan struct{}, func()) {
			// Let go however this step ends. A parser's goroutine recovers
			// a panic and loses its connection; one that held the round
			// lock past it would leave every consume, snapshot and boundary
			// after it waiting for good, with no error.
			defer m.exact.round.mu.Unlock()
			if g == nil && epochAtEntry != 0 && m.stagingEpoch.Load() != epochAtEntry {
				return exactRefused, nil, nil
			}
			var commitLocked func(advanceGapOrder bool) bool
			verdict, wait, after := m.exactConsumeInOpt(v, mk, evicts, door, g, forcePII, &commitLocked)
			// One the view passes is its tier's to take, in this step: a
			// tier that refuses it refuses the consume. For an outside-test
			// keeping UpdateUnFilteredMock on a startup-only or filtered-only
			// mock not present in m.unfiltered, record usage without refusing.
			advanceGapOrder := false
			fallbackBumpGap := false
			if wait == nil && verdict == exactPass && tier != nil {
				genBefore := m.StagingGeneration()
				target := relaxationTarget(v, g)
				passRelaxed := target != nil && (forcePII || m.isPIIMaskedAnswer(target, mk))
				if !tier(passRelaxed, piiRelaxedTestName(passRelaxed, target)) {
					if v != nil && v.test == "" && !g.windowed(v) && door == restoreDoorUpdate && mk != nil && !mk.IsProtocolPhase() && !m.stalePooled(mk) && (v.isBootOffered(mk) || mk.TestModeInfo.Lifetime == models.LifetimePerTest) {
						verdict = exactServed
						advanceGapOrder = true
						fallbackBumpGap = true
						prevAfter := after
						after = func() {
							if prevAfter != nil {
								prevAfter()
							}
							m.noteExactSpent(mk)
						}
					} else {
						verdict = exactRefused
						commitLocked = nil
						after = nil
					}
				} else {
					if passRelaxed {
						target.piiMaskedServed.Store(true)
						m.recordDeliveredFakesOnView(target, mk)
					}
					if door == restoreDoorUpdate && m.StagingGeneration() != genBefore {
						advanceGapOrder = true
					}
				}
			}
			// Commit outside keeping state (trailUsed, deliveryUsed, keptBetween,
			// and st.between when UpdateUnFilteredMock mutated session order)
			// atomically while round.mu is still held so concurrent callers cannot
			// race past outsideSpent before the commit lands.
			if wait == nil && verdict != exactRefused && commitLocked != nil {
				firstBetween := commitLocked(advanceGapOrder)
				if fallbackBumpGap && firstBetween {
					prevAfter := after
					after = func() {
						if prevAfter != nil {
							prevAfter()
						}
						m.bumpGapOrder(mk.Kind)
					}
				}
			}
			// Told once the consume went through, in this step, still
			// holding the round lock: never of one refused. One that found
			// this view closed (wait) is told once, as it settles as a
			// serve in the view that replaces it.
			if wait == nil && verdict != exactRefused && observe != nil {
				observe()
				observe = nil
			}
			return verdict, wait, after
		}()
		if f := m.exact.round.onSettled.Load(); f != nil && verdict == exactServed {
			(*f)(mk.Name)
		}
		if after != nil {
			after()
		}
		return verdict, wait
	})
}

// settleInForce settles a consume or a spend (settle) against the view in
// force, and, while the view it finds is closed (settle's wait), again
// against the view that replaces it, once that is installed and the
// revisions moved. A view that was waited on and is in force again has no
// replacement to wait for: what it says it settled is final, and the settle
// is refused (refused), never a wait that spins.
func settleInForce[T any](m *MockManager, refused T, settle func(v *exactView) (T, <-chan struct{})) T {
	var waited *exactView
	for {
		v := m.exactView()
		if v != nil && v == waited {
			return refused
		}
		out, wait := settle(v)
		if wait == nil {
			return out
		}
		m.waitReplaced(wait)
		waited = v
	}
}

// exactConsumeIn is exactConsume settled against v, holding the round lock:
// what it takes is written to the staging's take log in the same step. g,
// when not nil, is the consume's guard: a worker-scope recording is read and
// spent for the view g's call was read in (roundGuard.windowed).
// wait, when not nil, says v is closed: nothing was settled, and the consume
// is to be settled again once wait is closed. after, when not nil, is what
// the consume tells the replay and the parsers' indexes, to run once the
// round lock is let go.
func (m *MockManager) exactConsumeIn(v *exactView, mk *models.Mock, evicts bool, g *roundGuard) (exactVerdict, <-chan struct{}, func()) {
	var commitLocked func(bool) bool
	verdict, wait, after := m.exactConsumeInOpt(v, mk, evicts, restoreDoorNone, g, false, &commitLocked)
	if commitLocked != nil {
		commitLocked(false)
	}
	return verdict, wait, after
}

func (m *MockManager) exactConsumeInOpt(v *exactView, mk *models.Mock, evicts bool, door outsideRestoreDoor, g *roundGuard, forcePII bool, commitOut *func(bool) bool) (exactVerdict, <-chan struct{}, func()) {
	if v == nil || mk == nil {
		return exactPass, nil, nil
	}
	// An open-at-stop hold mock is never evicted or spent by exact views so a
	// watch that times out and re-arms during the same test or a later test
	// still matches and holds. Non-evicting doors (MarkMockAsUsed /
	// UpdateUnFilteredMock) pass to their own tier; evicting doors
	// (DeleteFilteredMock / DeleteUnFilteredMock / DeleteStartupMock) record
	// consumption via markUsedTier (for --remove-unused-mocks and FaultsServed)
	// without evicting the mock or running a delete tier under round.mu.
	if f := mk.FaultOf(); f != nil && f.OpenAtStop {
		if !evicts {
			return exactPass, nil, nil
		}
		target := relaxationTarget(v, g)
		relaxed := target != nil && (forcePII || m.isPIIMaskedAnswer(target, mk))
		if !m.markUsedTierWithTrack(*mk, m.isOutsideTestUnscoped(false), m.exact.learnEnded.Load(), relaxed, piiRelaxedTestName(relaxed, target)) {
			return exactRefused, nil, nil
		}
		if relaxed {
			target.piiMaskedServed.Store(true)
			m.recordDeliveredFakesOnView(target, mk)
		}
		return exactServed, nil, nil
	}
	readV := v
	if g != nil && g.readIn != nil {
		readV = g.readIn
	}
	if readV.atAppStart && !readV.holds(mk.Name) && !readV.isReusableWorkerMock(mk) && readV.isLaterPauseAtAppStart(mk) {
		return exactRefused, nil, nil
	}
	// The open test's mocks, or a pool view's ahead (the next test's mocks
	// in flight when it began): each answers once.
	if len(v.owned) > 0 {
		if i, ok := v.index[mk.Name]; ok {
			// A copy an earlier view served (a previous attempt's, read
			// before this begin) answers for nothing now. A mock a parser
			// built by name carries no view, and is the open test's.
			if g := mk.TestModeInfo.ServedIn; g != 0 && g != v.gen {
				return exactRefused, nil, nil
			}
			v.mu.Lock()
			if wait := v.closedWait(); wait != nil {
				v.mu.Unlock()
				return exactRefused, wait, nil
			}
			if v.consumed[i] {
				v.mu.Unlock()
				return exactRefused, nil, nil
			}
			// A recording shared across overlapping tests answers once in the
			// staging: for whichever test (listed owner, overlapping sibling, or
			// pool-view Ahead call) makes its call first. When a non-series
			// message delivery is also in the pool or served as a candidate,
			// coordinate with outsideState.deliveryUsed so pause-first and
			// test-first never double-deliver.
			owned := v.owned[i]
			epoch := m.stagingEpoch.Load()
			series := m.exact.poolSeries.Load()
			isDelivery := !series.has(mk.Name) && (models.IsMessageDelivery(owned) || models.IsMessageDelivery(mk))
			trackDelivery := isDelivery && (v.isCand(i) || m.isPoolRecording(v, mk.Name))
			var st *outsideState
			if isDelivery {
				st = m.outsideNow()
				if st != nil && st.deliveryUsedByOther(mk.Name, v.test) {
					v.mu.Unlock()
					return exactRefused, nil, nil
				}
			}
			claimedByTest := false
			claimedByPreSend := false
			if v.isCand(i) {
				if !m.exact.claims.claim(epoch, mk.Name, v.test) {
					v.mu.Unlock()
					return exactRefused, nil, nil
				}
				claimedByTest = true
				if owned.Spec.ReqTimestampMock.IsZero() {
					m.exact.claims.markUndated(epoch, mk.Name)
				}
			} else if v.test != "" {
				if !m.exact.claims.claimOwned(epoch, mk.Name, v.test) {
					v.mu.Unlock()
					return exactRefused, nil, nil
				}
				claimedByTest = true
				if owned.Spec.ReqTimestampMock.IsZero() {
					m.exact.claims.markUndated(epoch, mk.Name)
				}
			} else if v.isPreSendPool {
				if !m.exact.claims.claimOwned(epoch, mk.Name, "") {
					v.mu.Unlock()
					return exactRefused, nil, nil
				}
				claimedByPreSend = true
				if owned.Spec.ReqTimestampMock.IsZero() {
					m.exact.claims.markUndated(epoch, mk.Name)
				}
			} else if m.exact.claims.isClaimed(epoch, mk.Name) {
				v.mu.Unlock()
				return exactRefused, nil, nil
			}
			markedDelivery := false
			if trackDelivery && st != nil {
				if !st.claimDeliveryUsed(mk.Name, v.test) {
					if claimedByTest {
						m.exact.claims.releaseName(epoch, mk.Name, v.test)
					} else if claimedByPreSend {
						m.exact.claims.releaseName(epoch, mk.Name, "")
					}
					v.mu.Unlock()
					return exactRefused, nil, nil
				}
				markedDelivery = true
			}
			v.consumed[i] = true
			v.ownedRev.Add(1)
			if i < len(v.consumedAt) {
				if g != nil && !g.callAt.IsZero() {
					v.consumedAt[i] = g.callAt
				} else {
					v.consumedAt[i] = time.Now()
				}
			}
			v.order = append(v.order, i)
			if v.test == "" {
				// A pool view's ahead: its consume is flagged as the
				// next test opens (ServeExactTest), not now, so the
				// ended test's drain does not read it.
				v.served[i] = mk.ShallowCopy()
				v.mu.Unlock()
				m.takeLocked(integrations.Take{Mock: owned, How: integrations.TakeConsumed, Gen: v.round, Ahead: true})
				return exactServed, nil, func() {
					if markedDelivery {
						m.bumpOutsidePoolRevision()
					}
					m.bumpConsumed(owned.Kind)
				}
			}
			v.mu.Unlock()
			m.takeLocked(integrations.Take{Mock: owned, How: integrations.TakeConsumed, Gen: v.round, Test: v.test})
			ownedRelax := forcePII || models.MockHasPIIMaskedValues(owned) || models.MockHasPIIMaskedValues(mk)
			if ownedRelax {
				v.piiMaskedServed.Store(true)
				m.recordDeliveredFakesOnView(v, owned, mk)
			}
			ownedTest := piiRelaxedTestIf(ownedRelax, v.test)
			return exactServed, nil, func() {
				if markedDelivery {
					m.bumpOutsidePoolRevision()
				}
				m.noteExactServedRelaxed(owned, mk, ownedRelax, ownedTest)
			}
		}
	}
	// Ended-test trailing recordings on a pool view (or preSendPool): each
	// answers at most once in the staging via exactClaims and is never carried
	// into the next test.
	if len(v.trailing) > 0 {
		if i, ok := v.trailingIndex[mk.Name]; ok {
			if sg := mk.TestModeInfo.ServedIn; sg != 0 && sg != v.gen {
				return exactRefused, nil, nil
			}
			v.mu.Lock()
			if wait := v.closedWait(); wait != nil {
				v.mu.Unlock()
				return exactRefused, wait, nil
			}
			if v.trailingConsumed[i] {
				v.mu.Unlock()
				return exactRefused, nil, nil
			}
			epoch := m.stagingEpoch.Load()
			if m.exact.claims.isClaimed(epoch, mk.Name) {
				v.mu.Unlock()
				return exactRefused, nil, nil
			}
			if !m.exact.claims.claimOwned(epoch, mk.Name, "") {
				v.mu.Unlock()
				return exactRefused, nil, nil
			}
			if v.trailing[i].Spec.ReqTimestampMock.IsZero() {
				m.exact.claims.markUndated(epoch, mk.Name)
			}
			v.trailingConsumed[i] = true
			owned := v.trailing[i]
			v.mu.Unlock()
			m.takeLocked(integrations.Take{Mock: owned, How: integrations.TakeConsumed, Gen: v.round})
			return exactServed, nil, func() {
				m.noteExactSpent(owned)
			}
		}
	}
	// Deduplicated session read-through mocks are strictly read-only and
	// reusable across tests on a cold replay pod: allow serving them without
	// spending them in v.spent or outsideAnswers, while recording usage.
	// observe=false because exactConsumeAt already invokes observe().
	if m.isReadThroughMock(mk) {
		if _, replaced := v.sourcesReplaced[mk.Name]; replaced {
			return exactRefused, nil, nil
		}
		if !evicts {
			return exactPass, nil, nil
		}
		target := relaxationTarget(v, g)
		relaxed := target != nil && (forcePII || m.isPIIMaskedAnswer(target, mk))
		if relaxed {
			target.piiMaskedServed.Store(true)
			m.recordDeliveredFakesOnView(target, mk)
		}
		rtTest := piiRelaxedTestName(relaxed, target)
		return exactServed, nil, func() { m.recordReadThroughHit(mk, false, relaxed, rtTest) }
	}
	windowed := g.windowed(v)
	target := relaxationTarget(v, g)
	checkView := v
	if target != nil {
		checkView = target
	}
	if !checkView.showsTo(mk, windowed) && !(!windowed && m.bootStagedVisible(v, mk)) {
		// Unconsumed carry-over mocks (models.RegisterCarryOver, e.g. delayed
		// Pulsar SEND follow-ups) filed when an earlier exact test closed stay
		// consumable once across later tests and gaps while held in m.carry.
		// Copies filed into m.carry carry ServedIn == 0 (installExactWith);
		// refuse a stale copy read while the earlier test was still open
		// (ServedIn != 0) so the parser re-reads the new test's own mocks
		// before falling back to carry-over.
		// Settle directly as exactServed under round.mu so both DeleteFilteredMock
		// and MarkMockAsUsed atomically remove from m.carry, record an exactClaims
		// entry blocking overlapping siblings, and flag CarryOver: true without
		// touching m.filtered/m.startup.
		if !v.staging && !checkView.staging && mk.TestModeInfo.ServedIn == 0 && models.IsCarryOver(mk) && m.carry != nil {
			if _, replaced := checkView.sourcesReplaced[mk.Name]; !replaced {
				if carryOwner, inCarry := m.carry.lookupHeld(mk); inCarry {
					v.mu.Lock()
					if wait := v.closedWait(); wait != nil {
						v.mu.Unlock()
						return exactRefused, wait, nil
					}
					v.mu.Unlock()
					epoch := v.installed.Epoch
					if epoch == 0 {
						epoch = m.stagingEpoch.Load()
					}
					if m.exact.claims.isClaimed(epoch, mk.Name) || m.bootConsumed(mk) ||
						checkView.spentIn(mk.Name) || checkView.spentOutsideIn(mk.Name, windowed) {
						return exactRefused, nil, nil
					}
					taken, ok := m.carry.take(*mk)
					if !ok {
						return exactRefused, nil, nil
					}
					claimOwner := carryOwner
					if claimOwner == "" {
						claimOwner = v.test
					}
					m.exact.claims.claim(epoch, taken.Name, claimOwner)
					relaxed := target != nil && (forcePII || m.isPIIMaskedAnswer(target, mk))
					if relaxed {
						target.piiMaskedServed.Store(true)
						m.recordDeliveredFakesOnView(target, taken, mk)
					}
					carryTest := piiRelaxedTestName(relaxed, target)
					return exactServed, nil, func() {
						m.noteExactCarryOverServed(taken, mk, evicts, relaxed, carryTest)
					}
				}
			}
		}
		return exactRefused, nil, nil
	}
	// Outside every test window, a worker-scope recording answers again through
	// any door (consumeBetween): a call read with no test open spends nothing,
	// whatever view is in force as it settles, and only orders the next gap
	// reads (gapOrder). Inside a test window, start-up and worker recordings
	// follow per-test outside spending (consumeOutsideInWindow): message deliveries,
	// answersOnce recordings, declared pool series, and skipped-test reads
	// remain staging-wide; read-only recordings answer repeatedly within the
	// test and across tests; writes and other non-reads (e.g. POST token
	// refresh) answer once per test view (target.spent) so later tests and
	// concurrent tests each get a fresh answer while a second equal write in
	// the same test is refused.
	if checkView.spendsBetween(mk, windowed) {
		v.mu.Lock()
		if wait := v.closedWait(); wait != nil {
			v.mu.Unlock()
			return exactRefused, wait, nil
		}
		verdict, firstBetween, firstWindow := m.consumeBetweenIn(mk, g.readAtAppStart(v))
		v.mu.Unlock()
		if verdict != exactServed {
			return verdict, nil, nil
		}
		if !evicts {
			return exactPass, nil, func() {
				if firstWindow {
					m.bumpWindowOrder(mk.Kind)
					return
				}
				m.bumpBetween(mk.Kind, firstBetween)
			}
		}
		return exactServed, nil, func() {
			m.noteExactSpent(mk)
			if firstWindow {
				m.bumpWindowOrder(mk.Kind)
			} else if firstBetween {
				m.bumpGapOrder(mk.Kind)
			}
		}
	}
	if checkView.reusableInTests(mk, windowed) {
		v.mu.Lock()
		if wait := v.closedWait(); wait != nil {
			v.mu.Unlock()
			return exactRefused, wait, nil
		}
		v.mu.Unlock()
		if !evicts {
			return exactPass, nil, nil
		}
		relaxed := target != nil && (forcePII || m.isPIIMaskedAnswer(target, mk))
		if relaxed {
			target.piiMaskedServed.Store(true)
			m.recordDeliveredFakesOnView(target, mk)
		}
		reusableTest := piiRelaxedTestName(relaxed, target)
		return exactServed, nil, func() { m.noteExactReusableUsedRelaxed(mk, relaxed, reusableTest) }
	}
	worker := checkView.spendsInTests(mk, windowed)
	inBgPool := checkView.inBackgroundPool(mk)
	bootDelivery := v.test == "" && !mk.IsProtocolPhase() && models.IsMessageDelivery(mk)
	if !evicts && !worker && !checkView.spendsAsPool(mk) && !bootDelivery {
		if v.test == "" && !windowed && !mk.IsProtocolPhase() {
			v.mu.Lock()
			if wait := v.closedWait(); wait != nil {
				v.mu.Unlock()
				return exactRefused, wait, nil
			}
			hasCallerSeq := false
			var callerSeq uint64
			if g != nil && g.hasStartKeepSeq {
				hasCallerSeq = true
				callerSeq = g.startKeepSeq
			} else if readV.atAppStart && isDefaultPoolKey(readV.poolKey) && readV.startSchedule.Len() > 0 {
				hasCallerSeq = true
				callerSeq = m.exact.lastBareReadSeq.Load()
			}
			verdict, commit := m.checkOutsideKeepingSeq(mk, g.readAtAppStart(v), hasCallerSeq, callerSeq)
			v.mu.Unlock()
			if verdict != exactServed {
				return verdict, nil, nil
			}
			if commitOut != nil {
				*commitOut = commit
			} else if commit != nil {
				commit(false)
			}
			// Keep StagingGeneration stable across outside-test keeping uses.
			return exactPass, nil, func() { m.bumpConsumed(mk.Kind) }
		}
		if v.test == "" && !windowed && mk.IsProtocolPhase() && mk != nil && mk.Name != "" {
			if st := m.outsideNow(); st != nil {
				name := mk.Name
				atStart := g.readAtAppStart(v)
				commit := func(_ bool) bool {
					st.markKeptBetween(name)
					if !atStart {
						st.spendMu.Lock()
						st.markUsedAfterStart(name)
						st.spendMu.Unlock()
					}
					return false
				}
				if commitOut != nil {
					*commitOut = commit
				} else {
					commit(false)
				}
			}
		}
		return exactPass, nil, nil
	}
	if windowed && target != nil && (worker || inBgPool) && !mk.IsProtocolPhase() {
		v.mu.Lock()
		if wait := v.closedWait(); wait != nil {
			v.mu.Unlock()
			return exactRefused, wait, nil
		}
		outcome, staged, firstWindowUse := m.consumeOutsideInWindow(target, mk, worker, true)
		skipped := outcome == outsideWindowStaging && target.isSkippedRead(mk.Name)
		if skipped && target == v {
			v.skippedSpent = append(v.skippedSpent, mk)
		}
		v.mu.Unlock()
		if skipped && target != v {
			target.mu.Lock()
			target.skippedSpent = append(target.skippedSpent, mk)
			target.mu.Unlock()
		}
		bumpOrder := firstWindowUse
		switch outcome {
		case outsideWindowRefused:
			return exactRefused, nil, nil
		case outsideWindowRead:
			if !evicts {
				if bumpOrder {
					return exactPass, nil, func() { m.bumpWindowOrder(mk.Kind) }
				}
				return exactPass, nil, nil
			}
			relaxed := forcePII || m.isPIIMaskedAnswer(target, mk)
			if relaxed {
				target.piiMaskedServed.Store(true)
				m.recordDeliveredFakesOnView(target, staged, mk)
			}
			readTest := piiRelaxedTestName(relaxed, target)
			return exactServed, nil, func() {
				m.noteExactReusableUsedRelaxed(mk, relaxed, readTest)
				if bumpOrder {
					m.bumpWindowOrder(mk.Kind)
				}
			}
		}
		if staged == nil {
			staged = m.stagedRecording(mk)
		}
		m.takeLocked(integrations.Take{Mock: staged, How: integrations.TakeSpent, Gen: target.round, Test: target.test, ForView: outcome == outsideWindowPerTest})
		background := models.RepeatBackgroundPool
		if worker {
			background = models.RepeatBackgroundWorker
		}
		relaxed := forcePII || m.isPIIMaskedAnswer(target, mk)
		if relaxed {
			target.piiMaskedServed.Store(true)
			m.recordDeliveredFakesOnView(target, staged, mk)
		}
		bgTest := piiRelaxedTestName(relaxed, target)
		return exactServed, nil, func() {
			m.noteExactSpentRelaxed(mk, relaxed, bgTest)
			if bumpOrder {
				m.bumpWindowOrder(mk.Kind)
			}
			if skipped {
				m.noteSkippedReadSpent(mk)
				return
			}
			m.noteBackgroundSpent(mk, background)
		}
	}
	// A data-plane recording consumed through a delete door with no test
	// open (or a background-pool recording read between tests that settles
	// after the next test opened) is spent for the staging: it answers at
	// most one request in the set (unless restored as startup-band at the
	// next staging boundary).
	if (v.test == "" || (!windowed && v.inBackgroundPool(mk))) && !mk.IsProtocolPhase() {
		// The view's closed check and the spend are one step: no begin or
		// end lands between them.
		v.mu.Lock()
		if wait := v.closedWait(); wait != nil {
			v.mu.Unlock()
			return exactRefused, wait, nil
		}
		outsideDoor := restoreDoorNone
		if !windowed && !v.spendsAsPool(mk) {
			outsideDoor = door
		}
		repeatAtStart := readV.atAppStart && isDefaultPoolKey(readV.poolKey) && readV.startSchedule.Len() > 0 &&
			(!v.spendsAsPool(mk) || mk.Kind != models.GENERIC)
		hasCallerSeq := false
		var callerSeq uint64
		if g != nil && g.hasStartKeepSeq {
			hasCallerSeq = true
			callerSeq = g.startKeepSeq
		} else if repeatAtStart {
			hasCallerSeq = true
			callerSeq = m.exact.lastBareReadSeq.Load()
		}
		verdict, firstWindow, keptSt, alreadyKept := m.consumeOutsideOptAtStartSeq(mk, false, outsideDoor, readV.atAppStart, repeatAtStart, hasCallerSeq, callerSeq)
		v.mu.Unlock()
		if verdict != exactServed {
			return verdict, nil, nil
		}
		if !alreadyKept {
			m.takeLocked(integrations.Take{Mock: m.stagedRecording(mk), How: integrations.TakeSpent, Gen: v.round, Test: v.test})
		}
		return verdict, nil, func() {
			if keptSt != nil {
				if hook := startKeepBeforeBumpHook.Load(); hook != nil {
					(*hook)(mk.Name)
				}
				// Advance gap order and outside-pool revisions BEFORE publishing
				// startKeepSeq so no concurrent reader can observe the new
				// sequence with a stale cached pool order. Allocating pubSeq
				// via Add(1) under spendMu guarantees strictly monotonic
				// startKeepSeq (never regresses) and strict happens-before of
				// bumpGapOrder before any caller can repeat mk.
				m.bumpGapOrder(mk.Kind)
				m.bumpOutsidePoolAdmitKind(mk.Kind)
				keptSt.spendMu.Lock()
				pubSeq := m.exact.startKeepSeq.Add(1)
				if cur, ok := keptSt.keptAtSeq[mk.Name]; ok && cur == 0 {
					keptSt.keptAtSeq[mk.Name] = pubSeq
				}
				keptSt.spendMu.Unlock()
			}
			m.noteExactSpentRelaxed(mk, false, "")
			if firstWindow {
				m.bumpWindowOrder(mk.Kind)
			}
			m.noteBackgroundSpent(mk, models.RepeatBackgroundPool)
		}
	}
	v.mu.Lock()
	if wait := v.closedWait(); wait != nil {
		v.mu.Unlock()
		return exactRefused, wait, nil
	}
	if !v.markSpent(mk.Name) {
		v.mu.Unlock()
		return exactRefused, nil, nil
	}
	v.mu.Unlock()
	m.takeLocked(integrations.Take{Mock: m.stagedRecording(mk), How: integrations.TakeSpent, Gen: v.round, Test: v.test, ForView: true})
	relaxed := target != nil && (forcePII || m.isPIIMaskedAnswer(target, mk))
	if relaxed {
		target.piiMaskedServed.Store(true)
		m.recordDeliveredFakesOnView(target, mk)
	}
	spentTest := piiRelaxedTestName(relaxed, target)
	return exactServed, nil, func() { m.noteExactSpentRelaxed(mk, relaxed, spentTest) }
}

// closedWait is, with v.mu held, nil while v is open, else a channel that is
// closed once the view replacing v is installed and the revisions moved
// (markReplaced): closed already when it is.
func (v *exactView) closedWait() <-chan struct{} {
	if !v.closed {
		return nil
	}
	if v.replacedCh == nil {
		v.replacedCh = make(chan struct{})
		if v.replaced {
			close(v.replacedCh)
		}
	}
	return v.replacedCh
}

// markReplaced says the view replacing v is installed and the revisions
// moved: v is closed, and every consume and spend waiting on it goes on
// against the view in force.
func (v *exactView) markReplaced() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.closed = true
	if v.replaced {
		return
	}
	v.replaced = true
	if v.replacedCh != nil {
		close(v.replacedCh)
	}
}

// waitReplaced waits until wait (closedWait) is closed: the closed view's
// replacement is in force.
func (m *MockManager) waitReplaced(wait <-chan struct{}) {
	if m.exact.onClosedWait != nil {
		m.exact.onClosedWait()
	}
	<-wait
}

// consumeValueAt is consumeAt for a door that takes the mock by value, which
// tells the served observer of a copy of its own when observe is set. Its copy
// is made only under exact serving: a door taking the mock's address would
// move every consume's mock to the heap, switch on or off.
func (m *MockManager) consumeValueAt(mock models.Mock, evicts bool, g *roundGuard, observe bool, mode unscopedRelaxMode, tier func(models.Mock, bool, string) bool) bool {
	return m.consumeValueAtOpt(mock, evicts, restoreDoorNone, g, observe, mode, tier)
}

func (m *MockManager) consumeValueAtOpt(mock models.Mock, evicts bool, door outsideRestoreDoor, g *roundGuard, observe bool, mode unscopedRelaxMode, tier func(models.Mock, bool, string) bool) bool {
	return m.consumeValueAtOptEpoch(mock, evicts, door, g, 0, observe, mode, tier)
}

func (m *MockManager) consumeValueAtOptEpoch(mock models.Mock, evicts bool, door outsideRestoreDoor, g *roundGuard, epochAtEntry uint64, observe bool, mode unscopedRelaxMode, tier func(models.Mock, bool, string) bool) bool {
	m.rearmConsumeMu.RLock()
	defer m.rearmConsumeMu.RUnlock()
	if m.exactView() != nil {
		mk := mock
		var tell func()
		if observe {
			tell = func() { m.observeServedCopy(mk, g.flight()) }
		}
		return m.exactConsumeAtOpt(&mk, evicts, door, g, epochAtEntry, false, func(piiRelaxed bool, piiTest string) bool { return tier(mk, piiRelaxed, piiTest) }, tell) != exactRefused
	}
	// An open-at-stop hold mock is never evicted even when exact serving is off
	// and a parser reaches it through a delete door: record usage as
	// MarkMockAsUsed does and keep it in its tier.
	if evicts && mock.FaultOf() != nil && mock.FaultOf().OpenAtStop {
		evicts = false
		tier = func(mk models.Mock, piiRelaxed bool, piiTest string) bool {
			return m.markUsedTierWithTrack(mk, m.isOutsideTestUnscoped(false), m.exact.learnEnded.Load(), piiRelaxed, piiTest)
		}
	}
	var tell func()
	if observe {
		tell = func() { m.observeServedCopy(mock, g.flight()) }
	}
	relaxed := false
	flipManager := false
	if m.exact.matching.Load() && mode != relaxModeOutside && m.isPIIMaskedAnswer(nil, &mock) {
		switch mode {
		case relaxModeWorker:
			relaxed = true
		case relaxModeDefault:
			if !m.isOutsideTestForPIIRelax() {
				relaxed = true
				flipManager = true
			}
		}
	}
	if handled, ok := m.consumeUnsetBackground(&mock, evicts, g, relaxed, func() bool { return tier(mock, relaxed, "") }, tell); handled {
		if ok {
			if flipManager {
				m.exact.piiMaskedServed.Store(true)
				m.recordDeliveredFakesOnManager(&mock)
			}
			if mock.Name != "" && m.IsTestWindowActive() {
				m.noteScopeUsed(mock.Name)
			}
		}
		return ok
	}
	if g.checks() {
		g.refuse("exact serving is off")
		return false
	}
	if !tier(mock, relaxed, "") {
		return false
	}
	if mock.Name != "" && m.IsTestWindowActive() {
		m.noteScopeUsed(mock.Name)
	}
	if flipManager {
		m.exact.piiMaskedServed.Store(true)
		m.recordDeliveredFakesOnManager(&mock)
	}
	if observe {
		m.observeServedCopy(mock, g.flight())
	}
	return true
}

// dataPlaneTyped is MockState.DataPlane for mk: a test mock whose type tag
// says protocol-phase (a Generic exchange its recorder stated per-test).
func dataPlaneTyped(mk *models.Mock) bool {
	switch mk.Spec.Metadata["type"] {
	case "config", "connection":
		return !mk.IsProtocolPhase()
	}
	return false
}

// noteExactSpent records that a staged mock answered through a delete door,
// and tells the parsers that keep an index that it is gone: until the view
// changes, or for a data-plane recording consumed outside every test, until
// the next staging.
func (m *MockManager) noteExactSpent(mk *models.Mock) {
	m.noteExactSpentRelaxed(mk, false, "")
}

func (m *MockManager) noteExactSpentRelaxed(mk *models.Mock, piiRelaxed bool, piiTest string) {
	m.noteExactReusableUsedRelaxed(mk, piiRelaxed, piiTest)
	m.bumpConsumed(mk.Kind)
}

// noteExactReusableUsed records consumption of a reusable curated-background
// mock in MockStates without bumping the kind's consumed revision, because the
// mock stays in the view (no parser index rebuild or re-decode is needed).
func (m *MockManager) noteExactReusableUsed(mk *models.Mock) {
	m.noteExactReusableUsedRelaxed(mk, false, "")
}

func (m *MockManager) noteExactReusableUsedRelaxed(mk *models.Mock, piiRelaxed bool, piiTest string) {
	if err := m.flagMockAsUsed(models.MockState{
		Name:                  mk.Name,
		Kind:                  mk.Kind,
		Usage:                 models.Updated,
		IsFiltered:            mk.TestModeInfo.IsFiltered,
		SortOrder:             mk.TestModeInfo.SortOrder,
		Type:                  mk.Spec.Metadata["type"],
		DataPlane:             dataPlaneTyped(mk),
		Lifetime:              mk.TestModeInfo.Lifetime,
		ReqTimestampMock:      models.FormatMockTimestamp(mk.Spec.ReqTimestampMock),
		ResTimestampMock:      models.FormatMockTimestamp(mk.Spec.ResTimestampMock),
		AnswerPlaced:          models.IsAnswerPlaced(mk),
		ReqBodyNoise:          reqBodyNoiseOf(mk.Spec),
		AutoLearnedNoise:      autoLearnedNoiseOf(mk.Spec),
		Variables:             variablesOf(mk.Spec),
		Clocks:                clocksOf(mk.Spec),
		Binds:                 bindsOf(mk.Spec),
		LearnedAfterEnd:       m.learnedAfterEndNamed(mk),
		PIIMaskedRelaxed:      piiRelaxed,
		PIIMaskedRelaxedTests: piiRelaxedTestsOf(piiTest),
	}, 0); err != nil && m.logger != nil {
		m.logger.Error("failed to flag mock as used", zap.Error(err))
	}
}

// noteExactServed records that test mock owned answered (consumed, served
// once) and tells the parsers that keep an index that it is gone. served is
// the copy the parser reported, which carries the request-body noise it
// detected, if any, and under the proven switch what record's full round
// learned onto it (its variables and the binds it carries onto earlier
// calls), as the other doors' states do.
func (m *MockManager) noteExactServed(owned, served *models.Mock) {
	m.noteExactServedRelaxed(owned, served, false, "")
}

func (m *MockManager) noteExactServedRelaxed(owned, served *models.Mock, piiRelaxed bool, piiTest string) {
	state := exactUsedState(owned)
	state.ReqBodyNoise = reqBodyNoiseOf(served.Spec)
	state.AutoLearnedNoise = autoLearnedNoiseOf(served.Spec)
	state.Variables = variablesOf(served.Spec)
	state.Clocks = clocksOf(served.Spec)
	state.Binds = bindsOf(served.Spec)
	state.LearnedAfterEnd = m.learnedAfterEnd(m.servedAs(owned), served)
	state.PIIMaskedRelaxed = piiRelaxed
	state.PIIMaskedRelaxedTests = piiRelaxedTestsOf(piiTest)
	if err := m.flagMockAsUsed(state, 0); err != nil && m.logger != nil {
		m.logger.Error("failed to flag mock as used", zap.Error(err))
	}
	// Whichever door the parser consumed it through, the test's recording
	// answered a call of the set (FindAnsweredEarlier).
	m.noteAnswered(*owned)
	m.bumpConsumed(owned.Kind)
}

func (m *MockManager) noteExactCarryOverServed(taken, served *models.Mock, evicts, piiRelaxed bool, piiTest string) {
	if !evicts {
		m.bumpHitCount(taken.Name, taken.Kind)
	}
	state := exactUsedState(taken)
	state.IsFiltered = taken.TestModeInfo.IsFiltered
	if !evicts {
		state.Usage = models.Updated
	}
	state.CarryOver = true
	state.ReqBodyNoise = reqBodyNoiseOf(served.Spec)
	state.AutoLearnedNoise = autoLearnedNoiseOf(served.Spec)
	state.Variables = variablesOf(served.Spec)
	state.Clocks = clocksOf(served.Spec)
	state.Binds = bindsOf(served.Spec)
	state.LearnedAfterEnd = m.learnedAfterEnd(m.servedAs(taken), served)
	state.PIIMaskedRelaxed = piiRelaxed
	state.PIIMaskedRelaxedTests = piiRelaxedTestsOf(piiTest)
	if err := m.flagMockAsUsed(state, taken.TestModeInfo.StagedSet); err != nil && !errors.Is(err, errPreviousSet) && m.logger != nil {
		m.logger.Error("failed to flag carry-over mock as used", zap.Error(err))
	}
	m.noteAnswered(*taken)
	m.refreshCarryPIIMasked()
	m.bumpRevisionKind(taken.Kind)
	m.bumpRevisionAll()
}

// exactUsedState is how a consumed test mock of an exact view, owned, is
// flagged as used, before what the copy that answered learned (noise,
// variables, clocks, binds).
func exactUsedState(owned *models.Mock) models.MockState {
	return models.MockState{
		Name:             owned.Name,
		Kind:             owned.Kind,
		Usage:            models.Deleted,
		IsFiltered:       true,
		SortOrder:        owned.TestModeInfo.SortOrder,
		Type:             owned.Spec.Metadata["type"],
		DataPlane:        dataPlaneTyped(owned),
		Lifetime:         owned.TestModeInfo.Lifetime,
		ReqTimestampMock: models.FormatMockTimestamp(owned.Spec.ReqTimestampMock),
		ResTimestampMock: models.FormatMockTimestamp(owned.Spec.ResTimestampMock),
		AnswerPlaced:     models.IsAnswerPlaced(owned),
		Concurrent:       owned.TestModeInfo.Concurrent,
	}
}

// cursorSlot is where a stateful cursor key is kept (cursorSlotIn): in the
// store-wide map under key, or, for gen > 0, in the cursors of the test view
// numbered gen (openTestCursors), which only calls read in that view reach,
// in force or ended (closeTestCursors).
type cursorSlot struct {
	key string
	gen uint64
}

// cursorSlotIn is the stateful cursor key names under the view v: with exact
// serving off (v nil) key itself, one sequence for the set; between tests the
// served pool slice's own, so two keys' calls never share a sequence; in a
// test the test view's own, so a reusable request recorded more than once
// answers in record order in the test, and a test opened again (a retry, or
// the next test) starts its sequences over. Where in its recordings a test's
// sequence starts is the test's recorded window (SequenceView.Span). Under the
// background rules a background recording that answers a call in a test is
// picked with the background's cursor (BackgroundCursor), the one this gives
// the calls between tests.
func cursorSlotIn(v *exactView, key string) cursorSlot {
	switch {
	case v == nil:
		return cursorSlot{key: key}
	case v.test != "":
		return cursorSlot{key: key, gen: v.gen}
	default:
		return cursorSlot{key: v.poolKey + "\x00" + key}
	}
}

// openTestCursors gives the test view numbered gen its cursors, empty, before
// the view is published (installExactWith): a call that reads the view finds
// them there.
func (m *MockManager) openTestCursors(gen uint64) {
	m.cursorMu.Lock()
	defer m.cursorMu.Unlock()
	if m.testCursors == nil {
		m.testCursors = make(map[uint64]map[string]int, 2)
	}
	m.testCursors[gen] = make(map[string]int)
}

// closeTestCursors closes the cursors of the test view numbered gen once
// another view replaced it, and keeps them: no other view reads them (a
// retry or the next test gets a view of its own number), so only a call
// read in the test (a held store's sequence view, one SequenceView) reaches
// them. Such a call walked after the test ended reads the position the
// test's calls reached and moves it (cursorIndexAt, advanceCursorAt), so
// its answer never depends on when the end lands. The next staging drops
// them (ResetStatefulCursors).
func (m *MockManager) closeTestCursors(gen uint64) {
	m.cursorMu.Lock()
	defer m.cursorMu.Unlock()
	if _, open := m.testCursors[gen]; !open {
		return
	}
	if m.closedTests == nil {
		m.closedTests = make(map[uint64]struct{}, 2)
	}
	m.closedTests[gen] = struct{}{}
}

// SequenceView is, under exact serving, the stateful cursor of the view in
// force now, resolved once, with the open test's recorded window
// (integrations.SequenceViewer): a peek and the commit after it through it
// move that view's sequence whichever view is in force when the commit lands.
// False with exact serving off.
func (m *MockManager) SequenceView() (integrations.SequenceView, bool) {
	v := m.activeReadView()
	if v == nil {
		return integrations.SequenceView{}, false
	}
	return m.sequenceViewOf(v), true
}

// sequenceViewOf is the sequence view of v (SequenceView), the view in force
// now or the one a call was read in (MarkCallRound). In a test that shows
// worker-scope mocks it tells them (Worker) with the windows' cursor
// (Between: windowsCursor), so a worker-scope request is one sequence across
// the test windows seeded from what calls before the first test used while
// the app started. Calls between tests after the first test walk only the
// pool view's cursor, so a window's answers never depend on how many calls
// landed between tests. In a view that may serve declared session calls it
// tells them too (Declared: declaredInPool), with every recording the view
// offers (Offers: those it holds, and those it shows), so a declared call's
// sequence is walked over what the view offers alone: a recording it never
// offers (another test's; another pool slice's, but in a test under the
// background rules, which offers it the whole pool) never fixes what the
// declaration serves.
func (m *MockManager) sequenceViewOf(v *exactView) integrations.SequenceView {
	sv := integrations.SequenceView{Cursor: viewCursor{m: m, v: v}, Test: v.test, Start: v.winStart, End: v.winEnd}
	if v.test != "" && v.workerCount() > 0 {
		sv.Worker = func(mk *models.Mock) bool { return mk != nil && !mk.IsProtocolPhase() && v.isWorker(mk.Name) }
		sv.Between = windowsCursor{m: m, v: v}
	}
	if v.declared != nil && len(v.declared.names) > 0 {
		sv.Declared = func(mk *models.Mock) bool { return mk != nil && !mk.IsProtocolPhase() && v.declaredInPool(mk) }
		sv.Offers = func(mk *models.Mock) bool { return mk != nil && (v.holds(mk.Name) || v.showsStatic(mk)) }
	}
	return sv
}

var nextExactViewID atomic.Uint64

// viewCursor is one view's stateful cursor (SequenceView).
type viewCursor struct {
	m *MockManager
	v *exactView
}

// ExactViewID returns a unique opaque identifier for the cursor's view so
// per-view caches can key on a uint64 instead of pinning *exactView pointers.
func (c viewCursor) ExactViewID() uint64 {
	if c.v == nil {
		return 0
	}
	return c.v.viewID
}

const servedCursorPrefix = "served\x00"

// cursorIndexInView reads key's stateful cursor under view v. On a pool view
// (between tests), a per-recording served mark ("served\x00"+name) for a
// recording already claimed by a test in the current staging epoch reports
// served (1) so stateful cursor walks advance to unclaimed recordings first
// and still fall back to the last recording when all have been used.
func (m *MockManager) cursorIndexInView(v *exactView, key string, n int) int {
	if idx := m.cursorIndexAt(cursorSlotIn(v, key), n); idx > 0 {
		return idx
	}
	if v != nil && v.test == "" && n == 2 && v.claims != nil && v.epoch != nil {
		if name, ok := strings.CutPrefix(key, servedCursorPrefix); ok && name != "" {
			if v.claims.isUndatedClaimed(v.epoch.Load(), name) {
				return 1
			}
		}
	}
	return 0
}

func (c viewCursor) MockCursorIndex(key string, n int) int {
	return c.m.cursorIndexInView(c.v, key, n)
}

func (c viewCursor) AdvanceMockCursor(key string, servedIdx, n int) {
	c.m.advanceCursorAt(cursorSlotIn(c.v, key), servedIdx, n)
	if c.v != nil && c.v.atAppStart {
		c.m.advanceCursorAt(windowsCursor{m: c.m, v: c.v}.slot(key), servedIdx, n)
	}
}

var _ integrations.SequenceViewer = (*MockManager)(nil)

// startupTree and unfilteredTree are the staged reusable trees now.
func (m *MockManager) startupTree() *TreeDb {
	m.treesMu.RLock()
	defer m.treesMu.RUnlock()
	return m.startup
}

func (m *MockManager) unfilteredTree() *TreeDb {
	m.treesMu.RLock()
	defer m.treesMu.RUnlock()
	return m.unfiltered
}

func (m *MockManager) filteredTree() *TreeDb {
	m.treesMu.RLock()
	defer m.treesMu.RUnlock()
	return m.filtered
}

// treeValues is what tree holds, of kind (every kind for ""), in order.
func (m *MockManager) treeValues(tree *TreeDb, kind models.Kind) []*models.Mock {
	if tree == nil {
		return nil
	}
	out := make([]*models.Mock, 0, 32)
	tree.rangeValues(func(v interface{}) bool {
		if mk, ok := v.(*models.Mock); ok && mk != nil && (kind == "" || mk.Kind == kind) {
			out = append(out, mk)
		}
		return true
	})
	return out
}
