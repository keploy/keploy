package proxy

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/miekg/dns"
	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/pkg/variables"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// ---------------- MockManager (kind-aware) ----------------
//
// Lock-ordering invariant (MUST be preserved to avoid deadlock):
//
//	swapMu  →  treesMu  →  windowMu
//	swapMu  →  revMu         (staging publishes the tiers, publishFiltered /
//	                          publishUnfiltered, which bump revisions; revMu
//	                          is a leaf lock — never re-acquire
//	                          swapMu/treesMu from under it)
//	swapMu  →  consumedMu    (independent; never hold consumedMu then swapMu)
//	swapMu  →  exact.ofKind.mu  (the staging installs the set-as-recorded
//	                          source, RangeRecordedSet reads it with the
//	                          trees; a LEAF, also taken bare)
//	hitMu   →  treesMu  →  connMu  →  TreeDb.mu
//	                         (bumpHitCount's slow path; rebuildHitIndex takes
//	                          hitMu as a LEAF — never acquire treesMu from
//	                          under it, and never take hitMu while holding
//	                          treesMu)
//	swapMu  →  hitMu         (the staging calls index the staged names
//	                          with hitMu as that leaf)
//	sigMu                    (window-change signal; a LEAF — nothing is
//	                          taken under it, and it may be taken under any)
//	setEndMu                 (set-end registrations; a LEAF, released
//	                          before any registration runs)
//	swapMu  →  exact.outside.mu  →  treesMu  →  TreeDb.mu
//	                         (prepareOutside reads the staged trees under the
//	                          staging lock; nothing takes swapMu under it)
//	swapMu  →  cursorMu      (a staging drops the per-test cursors and the
//	                          recordings kept for repeats; keepOwned decides
//	                          a recording's owner and keeps it under swapMu)
//	swapMu  →  treesMu, carry.mu
//	                         (fileCarryOver, under SetMocksWithWindow;
//	                          carry.mu is a LEAF, also taken bare by
//	                          DeleteFilteredMock and the carry-over readers)
//
// Any new code path that acquires more than one of these MUST take them
// in the declared order. Readers of {mock pool, test window} as an
// atomic pair MUST go through GetFilteredMocksInWindow (which RLocks
// swapMu). Writers that swap the pool AND publish a new window MUST go
// through SetMocksWithWindow (which Locks swapMu end-to-end).
//
// SetFilteredMocks and SetUnFilteredMocks take swapMu too: they stage, and
// staging settles which mocks it may stamp under it (see mockOwner).
// SetCurrentTestWindow does NOT take swapMu — it only serializes on its
// fine-grained mutex. Callers who need whole-snapshot consistency must use
// the atomic variants above.

type MockManager struct {
	// statements is the stored set's statement catalog, by kind
	// (SeedStatementCatalog): describe-only, in no tree, never served or
	// consumed. Replaced whole when a set's mocks are stored; read under
	// statementsMu.
	statementsMu sync.RWMutex
	statements   map[models.Kind][]*models.Mock

	// Shared per-open-test / per-pause clean-learning dirty flag and
	// known-background shape registry (one shared state for all parsers).
	learnDirty            atomic.Bool
	learnDirtyMu          sync.RWMutex
	learnWinActive        bool
	learnFirstFired       bool
	startupBgShapes       map[string]struct{}
	knownBgShapes         map[string]struct{}
	openTestOwnedBgShapes map[string]struct{}
	openTestOwnedOverflow bool
	curPauseConsumed      map[string]struct{}
	mockShapeByName       map[string]string

	// servedObserver, when set, is told of every mock a parser is served
	// (consumed or reused), before the claim takes it out of the pool and
	// outside the manager's own locks: under the proven switch, the learn
	// step's earlier places of the test's recording (learn.Tracker.ServedMock).
	servedObserver atomic.Pointer[func(*models.Mock)]
	// servedInObserver, when set, is told instead of a mock a consume door
	// serves in a request its parser said (integrations.ServingIn,
	// learn.Tracker.ServedMockIn).
	servedInObserver atomic.Pointer[func(*models.Mock, *learn.Flight)]
	// serveClock, when set (the proven switch off), is told the instant of
	// every serve but a protocol phase's, as the learn tracker is under the
	// switch: a call's span for the background check (learn.CallSpanOf).
	serveClock atomic.Pointer[learn.ServeClock]
	// openTestEpoch, when set, says the learn tracker's open test
	// (learn.Tracker.OpenEpoch) as a test's view is installed: the view's
	// stamp (exactView.stamp, ServedInOpenTest).
	openTestEpoch atomic.Pointer[func() uint64]
	// trackerSetAt, when set, says the learn tracker's running set
	// (learn.Tracker.SetAt) as a staging is made: the set it stages
	// (roundState.stagedSet).
	trackerSetAt atomic.Pointer[func() uint64]

	// loginPairs holds the set-scoped bijective pairing table for explicit
	// login headers (models.RequestLoginHeaders), shared across HTTP/1.1,
	// HTTP/2, and gRPC and reset on ResetForReplaySession. loginPairsGen is an
	// explicit monotonic session fence incremented BEFORE loginPairs.Store
	// in ResetForReplaySession and checked AFTER loginPairs.Load in
	// heldScope.HeaderPreferencePairs so an in-flight Set 1 call can never
	// mutate Set 2's table even before Set 2's SetMocksWithWindow bumps
	// stagingEpoch.
	loginPairs    atomic.Pointer[models.HeaderPreferencePairs]
	loginPairsGen atomic.Uint64

	// legacy "all" trees (kept for compatibility with existing callers)
	filtered   *TreeDb
	unfiltered *TreeDb

	// startup tier (Wave 2) holds app-bootstrap traffic recorded BEFORE
	// the first test window fires — Flyway migrations, Hibernate
	// metadata-boot queries, HikariCP pool validation, driver-handshake
	// SQL. It is strictly disjoint from the session tier (`unfiltered`)
	// and from the per-test tier (`filtered`): every mock lives in
	// exactly one of the three trees.
	//
	// Populated by SetMocksWithWindow when a mock's ReqTimestampMock
	// predates firstWindowStart; queried via GetStartupMocks. The
	// deprecated GetSessionMocks union shim concatenates the startup
	// walk + the session walk so legacy parsers keep seeing startup
	// mocks in their "session" snapshot until they migrate.
	startup *TreeDb
	// startupKeys maps each mock the startup tree holds to its key there, so
	// a change made to the same mock through the session tier can follow it
	// into the startup tree (see mirrorStartup). Rebuilt with the tree; guarded
	// by treesMu. An entry whose mock DeleteStartupMock removed stays until the
	// next staging; every swap and remove is pointer-checked, so it is inert.
	startupKeys map[*models.Mock]models.TestModeInfo
	// startupNames is the names of the set's start-up recordings the startup
	// tree holds: a staging's startup-init mocks (recorded before the first
	// test window) and its explicit startup slice, never the initial
	// staging's copy of the whole pool. Rebuilt with the tree and read with
	// no lock (ServedAsOwnOrStartup, which runs while a serve holds the round
	// lock). A name DeleteStartupMock removed stays until the next staging:
	// that recording is never served again.
	startupNames atomic.Pointer[map[string]struct{}]
	// bootPhase is true while the manager has staged a set's initial
	// pre-first-test boot pool and no test or scope has fired yet in this set.
	// Read lock-free alongside startupNames so startup mock logging classifies
	// serves into "startup_section" vs "boot" phase.
	bootPhase atomic.Bool
	// startupLoggedMu is a LEAF lock guarding startup log deduplication and
	// incomplete-write cap state (keyed by stagingEpoch, also cleared on
	// ResetForReplaySession):
	//   - startupLogged: mocks permanently logged at DEBUG in this epoch (a
	//     non-HTTP "startup mock matched" line, or an HTTP/1 "startup mock
	//     served" write that finished with complete=true). Never populated
	//     when DEBUG logging is disabled.
	//   - startupWireIncomplete: total count of incomplete (complete=false)
	//     HTTP/1 wire writes observed per mock name in this epoch before the
	//     mock is sealed. Emission of complete=false WARN lines is capped at
	//     startupWireIncompleteMax (with further_incomplete_suppressed=true on
	//     the cap line), while the full count continues to accumulate so a
	//     DEBUG complete=true line reports the exact incomplete_attempts total.
	startupLoggedMu       sync.Mutex
	startupLoggedSet      bool
	startupLoggedEpoch    uint64
	startupLogged         map[string]struct{}
	startupWireIncomplete map[string]int
	// startupSummary tracks lightweight per-phase startup serve counts (total,
	// per-kind, and incomplete HTTP/1 writes) emitted as a single INFO line
	// when the startup phase ends (first test starts, ResetForReplaySession,
	// or Close / StopProxyServer). Its mutex is a pure LEAF lock.
	startupSummary startupServeSummary
	// startupShared is set while the startup tier may hold the session tier's
	// own mocks — after a staging that filed them in both (see mirrorStartup)
	// — and clear otherwise, so session updates pay for mirroring only then.
	startupShared atomic.Bool
	// mirrorMu makes a session-tier update or delete and its mirror into the
	// startup tier one step, while startupShared. Without it two matchers
	// updating the same recording at once could each mirror out of order and
	// leave the tiers holding different copies. Taken before treesMu.
	mirrorMu sync.Mutex

	// global revision (legacy)
	rev uint64
	// staged is rev less the moves a consume under exact serving makes
	// (StagingGeneration).
	staged uint64
	// stored is staged less the moves an exact view's install makes: it
	// moves on a staging, a store into a tree or a delete (SharedGeneration).
	stored uint64
	// outsidePoolRev advances ONLY when recordings are staged/added, when
	// startup recordings are restored, or when an outside-test view phase
	// changes — NEVER on individual call consumes. outsidePoolRevByKind
	// (guarded by revMu) tracks single-kind changes such as unfiltered window
	// loads or kind-scoped startup restores so another kind's index is not
	// rebuilt unnecessarily.
	outsidePoolRev         uint64
	outsidePoolSwapping    atomic.Int32
	outsidePoolStaging     atomic.Int32
	outsidePoolRevByKind   map[models.Kind]*uint64
	outsidePoolAdmitByKind map[models.Kind]*uint64

	// NEW: per-kind revisions; stagedByKind is revByKind less the moves a
	// consume under exact serving makes (StagingGenerationByKind), and
	// storedByKind stagedByKind less the moves an exact view's install makes.
	revMu              sync.RWMutex
	revByKind          map[models.Kind]*uint64
	stagedByKind       map[models.Kind]*uint64
	storedByKind       map[models.Kind]*uint64
	sessionRevByKind   map[models.Kind]*uint64
	sessionCleanByKind map[models.Kind]*uint64

	// NEW: per-kind trees (guarded by treesMu)
	treesMu             sync.RWMutex
	filteredByKind      map[models.Kind]*TreeDb
	unfilteredByKind    map[models.Kind]*TreeDb
	startupKinds        map[models.Kind]bool
	stagedStartupByKind map[models.Kind][]*models.Mock
	stagedStartupGen    uint64
	readThrough         readThroughStore

	logger *zap.Logger

	// carryRunLeftOutOwn accumulates mocks left out by the carry-over tier
	// byte cap across the entire agent run (outside carry.reset() and
	// ResetForReplaySession) so one end-of-run Warn reports the run-wide
	// total. Worker managers point carryRunLeftOutShared at the run
	// manager's counter via shareCarryOverOverflow so worker overflows fold
	// into the run total and only the run manager emits the Warn.
	carryRunLeftOutOwn    atomic.Int64
	carryRunLeftOutShared *atomic.Int64
	carryWarnEmitted      sync.Once

	// consumedMu guards consumedList and consumedIndex.
	// consumedList records MockState entries in the order they were first
	// intercepted from the network (first call to flagMockAsUsed wins the
	// position; subsequent calls for the same name update the state in-place
	// without changing order).
	consumedMu    sync.Mutex
	consumedList  []models.MockState
	consumedIndex map[string]int
	// answeredWin is, by mock name, every test window open at its serves
	// since the last consumed read, each with when it first answered there,
	// and when it first answered outside every one (noteAnsweredInLocked), drained
	// with consumedList; answeredInHeld counts the window ids it holds, at most
	// answeredInMax. Guarded by consumedMu. windows is the test windows the
	// agent holds open, the proxy's (shareWindows), else the manager's own.
	answeredWin    map[string]*answeredWins
	answeredInHeld int
	windows        *testWindows
	// consumedPersistent accumulates the LATEST MockState per mock name across
	// the whole session and is NEVER drained (unlike consumedList, which
	// GetConsumedMocks empties). It lets the agent apply filterOutDeleted from
	// its OWN consumption history instead of a copy the client re-sends every
	// testcase. Read only when MockFilterParams.AgentOwnsConsumed is set.
	consumedPersistent map[string]models.MockState
	// learnedElsewhere is what record's full round learned onto recordings
	// from calls made in other windows than theirs (LearnElsewhere), by
	// name: never consumption, so never in consumedList or
	// consumedPersistent. Reset as a new test set is staged.
	learnedElsewhere map[string]models.MockState
	// elsewhereCounts is the current test set's count of learning-only
	// pairings, by operation, then outcome (LearnElsewhereCounted);
	// elsewhereCounted is how many calls it counts, elsewhereSaid how many
	// of them the log said (unsaidElsewhereCounts). Reset with
	// learnedElsewhere.
	elsewhereCounts                 map[elsewhereOp]map[string]int
	elsewhereCounted, elsewhereSaid int
	// servedCount counts, per mock name, every call the mock is credited with
	// this session (ServedCounts), reset with consumedPersistent by a reset of
	// the replay session, and on its own as the set's start is served again
	// (RearmAppStart). A mock that may answer more than once keeps its
	// first-use timestamp and its usage in consumedPersistent, so only a count
	// tells that it answered again.
	servedCount map[string]uint64
	// totalServed is the monotonic count of served calls across this replay
	// session, read lock-free by MockActivity for /agent/mock/stats.
	totalServed atomic.Int64
	// setServed is servedCount for the per-test mocks of the test set being
	// replayed, as the set's ownership summary says it (sayOwnership, which
	// empties it); a set boundary and a re-arm of the set's start
	// (RearmAppStart) empty it too.
	setServed map[string]uint64
	// takenThisSession names each mock a take settled holding the round
	// lock answered this session (takeLocked: one of a view's own consumed,
	// a staged recording spent), less a pool view's ahead answer voided
	// since, which the replay never counts (forgetVoidedLocked); reset with
	// servedCount. So the serve is one HasUnservedRecording reads in the
	// step that takes it: servedCount moves only once the round lock is let
	// go (flagMockAsUsed), or, for a pool view's ahead, as the next test
	// opens, and a view installed before then no longer reports the take
	// spent (MockSpent).
	takenThisSession map[string]bool
	// scopeConsumed names the per-test mocks served while a test of keploy
	// mock replay begun without a worker pid was open (SetScopeMocks), in any
	// way: consumed out of its per-test tier, or used where it stays. The
	// staging that ends such a test leaves them out, so a test's recording
	// answers no call after its test ended. Reset with consumedPersistent.
	scopeConsumed map[string]struct{}
	// scopeOwned holds the open test's per-test recordings staged by
	// SetScopeMocks (KEPLOY_PROVEN unset) so repeatsOwn / OwnedRecordings can
	// keep background passes from borrowing a repeat of a test's own recording
	// without enabling exactView.
	scopeOwnedMu  sync.Mutex
	scopeOwned    []*models.Mock
	scopeOpenTest string
	scopeOwnedGen uint64
	// scopeReplaced names recordings replaced by the open test's derived mocks
	// under SetScopeMocks (KEPLOY_PROVEN unset), so unset-mode background
	// serving omits them while the test is open.
	scopeReplaced map[string]struct{}
	// answered keeps, of the per-test recordings that answered a call in this
	// test set, the request side, by request key and bounded by bytes, for a
	// miss's diagnosis (FindAnsweredEarlier).
	// Reset with consumedPersistent.
	answered answeredLog

	// openTestAbsent holds an immutable normalized snapshot of all three absent
	// agent-header excusal sets (propagated, hop-minted, and key-only
	// minted agent keys) for the currently open test, replaced atomically on
	// every accepted filter call and cleared to nil on staging, exact pool
	// calls, CloseActiveTestWindow, ResetForReplaySession, and
	// dropPreviousSetConsumes.
	openTestAbsent atomic.Pointer[openTestAbsentHeaders]
	// excusedAbsentByMock records sorted, deduplicated absent header keys that
	// actually excused a served mock, keyed by mock name. Guarded by
	// consumedMu and reset with consumedPersistent.
	excusedAbsentByMock map[string][]string
	// excusedAbsentNamesByTest records absent-header-name excusals (from the
	// per-test list or requestheader bucket) at excusal time, keyed by open
	// test ID (not cumulative consumed-mock state). Guarded by consumedMu and
	// reset with consumedPersistent.
	excusedAbsentNamesByTest map[string][]models.ExcusedAbsentHeader
	// uncertainPendingByMock buffers uncertain-answer notices recorded before
	// their mock enters consumedList in the current drain (or on repeat reads).
	// Guarded by consumedMu and cleared on GetConsumedMocks / session reset.
	uncertainPendingByMock map[string]*uncertainAnswerBucket
	// uncertainPendingUnattached buffers uncertain-answer notices without a
	// MockName for the current drain. Guarded by consumedMu and cleared on
	// GetConsumedMocks / session reset.
	uncertainPendingUnattached *uncertainAnswerBucket

	// cursorMu guards cursors: the per-request-key cursor used to serve
	// successive recorded responses for a stateful data-plane dependency
	// (ConsumeCursorSaturate). Session-scoped — reset whenever the mock set is
	// replaced (per test-set) so cursors don't bleed across test-sets.
	cursorMu sync.Mutex
	cursors  map[string]int
	// testCursors are, under exact serving, each test view's own cursors by
	// its number (cursorSlotIn): one is made as its view is installed, so a
	// test's sequences start empty. Once another view replaced it, it is
	// closed (closedTests) and kept: only a call read in that test reaches
	// it, and such a call walked after the test ended reads and moves the
	// test's sequence where the test left it. Closed ones are dropped at the
	// next staging (ResetStatefulCursors). Guarded by cursorMu.
	testCursors map[uint64]map[string]int
	// closedTests are the numbers of the test views another view replaced
	// (closeTestCursors), whose cursors the next staging drops. Guarded by
	// cursorMu.
	closedTests map[uint64]struct{}
	// kept are the per-test recordings an exact match kept for its test's
	// byte-identical repeats (integrations.RepeatKeeper), by key (a worker's
	// view prefixes its scope). Guarded by cursorMu, and dropped with the
	// per-test cursors at every staging.
	kept map[string]struct{}
	// keptGen counts the stagings that dropped kept (resetPerTestCursors). A
	// claim the store refuses to mark used takes back its keep only while
	// keptGen is the one it kept in: once a staging dropped that keep, the
	// name kept now, if any, is a later claim's. Guarded by cursorMu.
	keptGen uint64
	// testHookSetRead, testHookOwnerRead and testHookKeep, set only by a
	// test before the manager is shared, run in a claim (keepOwned): the
	// first in its set check, once that read the set generation, as it
	// returns; the second in its owner check, once that read the open test,
	// its window and its pool, as it returns; the third under cursorMu just
	// before the keep. No staging may land from the first through the third.
	// testHookMark runs in ClaimForRepeats once keepOwned kept the
	// recording, holding no lock, before the store marks it used: a staging
	// may land there.
	testHookSetRead   func()
	testHookOwnerRead func()
	testHookKeep      func()
	testHookMark      func()
	// testHookBoundRead, set only by a test before the manager is shared,
	// runs in BoundValuesIn once it read which set's bound values are kept
	// and which scope table the session reset kept, before it reads the set
	// in force; testHookSetSwitch in NewVariableSet once the table forgot the
	// ending set, before the rest of the switch. Neither holds a lock: a
	// session reset or a new set may land there.
	testHookBoundRead func()
	testHookSetSwitch func()
	// usedUp are the recordings a worker's test consumed, held for the test
	// instead of deleted, so a run of the same test again is served them
	// (scopedMockDb.DeleteFilteredMock); by its scope and the name. Guarded by
	// cursorMu, and dropped with the per-test cursors at every staging.
	usedUp map[string]struct{}

	// spent are the per-test recordings of stateful dependencies a worker's
	// test kept for its repeats, by name, once that test is over (Spend):
	// Spent hides them from every reader but a later scope of the same test
	// (scopedMockDb.Spent). Reset with the replay session.
	spentMu sync.RWMutex
	spent   map[string]struct{}

	// vars holds the test variables this replay has bound (package
	// variables): reset as each test case of keploy test and each test of
	// keploy mock replay begins. Under the proven switch each test set
	// begins it anew (NewVariableSet), and what the set's start-up binds
	// before its first test is the run's, which each of its tests reads.
	// Read only under the proven switch.
	vars variables.Table
	// aheadVars holds what the next test's calls in flight bind, answered in
	// the gap before it (ServeExactPool's ahead, exact serving): the next
	// test's scope, begun early, apart from the ended test's (vars), which
	// every other call of the gap reads and binds in. It is carried into the
	// next test's scope as it begins (StartVariables).
	aheadVars variables.Table
	// caseNotes are the notes the next scope of a test's variables begins
	// with (NoteExactTestAtOpen), under caseNotesMu.
	caseNotesMu sync.Mutex
	caseNotes   pendingNotes
	// asRecorded are the run's variables the next scope of a test's
	// variables answers as recorded (AnswerAsRecordedAtOpen), under
	// caseNotesMu.
	asRecorded pendingAnswers

	// exact is exact serving, under the proven switch (exact.go): when on,
	// it decides what every read shows and which consume succeeds.
	exact exactState

	// Optimized lookup maps
	statelessFiltered   map[models.Kind]map[string][]*models.Mock
	statelessUnfiltered map[models.Kind]map[string][]*models.Mock

	// windowMu guards windowStart/windowEnd. They bound the REQUEST-time
	// window for the outer HTTP/gRPC test currently being replayed; parsers
	// use them via GetFilteredMocksInWindow to reject non-config mocks whose
	// recorded REQUEST timestamp falls outside the window. Recorded
	// responses may legitimately extend past windowEnd (downstream async
	// completion is normal), so response containment is NOT enforced — only
	// mocks with response timestamps earlier than their request timestamps
	// (inconsistent recordings) are dropped as a sanity check.
	// Zero values mean "no window set", in which case GetFilteredMocksInWindow
	// falls back to GetFilteredMocks behaviour.
	windowMu    sync.RWMutex
	windowStart time.Time
	windowEnd   time.Time
	// scopeOpen is a test of keploy mock replay that its harness began
	// without a worker pid, while it runs (SetScopeMocks): a test window with
	// no recorded-time bounds, since such a test is served the mocks its
	// mapping names rather than the ones recorded in a span of time. It makes
	// the window active and the set's first test fired, and leaves
	// windowStart/windowEnd zero. Every window staging (SetMocksWithWindow,
	// SetMocksWithWindowThreeTier, SetScopeMocks) sets it, with the window,
	// after the trees: true only for SetScopeMocks opening a test;
	// SetCurrentTestWindow clears it with the window it sets; SetFilteredMocks
	// and SetUnFilteredMocks leave it. Guarded by windowMu; the stagings write
	// it under swapMu, so WindowSnapshot reads it with testFiredThisSet
	// tear-free.
	scopeOpen bool
	// rewinds counts the window changes that start a pass over the set again
	// (WindowRewinds); rewindFrom is the start set before, zero again at every
	// staging call. consumedRewinds is the count of retry cycles the set's
	// consumed history was rewound for, as the agent last handed it
	// (SeedConsumedRewinds), and consumedRewindsAt its value at the window
	// set last. Guarded by windowMu, written with windowStart.
	rewinds           uint64
	rewindFrom        time.Time
	consumedRewinds   uint64
	consumedRewindsAt uint64

	// firstWindowStart caches the earliest windowStart observed across
	// all SetMocksWithWindow calls for this manager's lifetime. It's
	// used by the strict pre-filter to distinguish STARTUP-INIT mocks
	// (req < firstWindowStart — app bootstrapped before the first test
	// fired, e.g. Hibernate/HikariCP pool init on Spring apps) from
	// STALE PREVIOUS-TEST mocks (firstWindowStart <= req < currentStart).
	// Wave 2: startup-init mocks are routed to the dedicated `startup`
	// tree (disjoint from session / perTest); legacy GetSessionMocks
	// surfaces them via a union shim so pre-wave-2 parsers stay working.
	// Previous-test mocks continue to be dropped to prevent cross-test
	// bleed.
	//
	// Zero until either the replayer seeds this set's cutoff (see
	// cutoffSeeded, installed by the boundary staging call) or the first
	// SetMocksWithWindow call with a non-zero start arrives — whichever comes
	// first, which in production is the seed. After that it is sticky within
	// the set (only goes earlier, never later), and the set boundary REPLACES
	// it with the next set's seeded value rather than clearing it: the clear
	// used to happen in ResetForReplaySession, then moved to staging, and
	// staging is also where the seed lands. Read under swapMu.RLock.
	firstWindowStart       time.Time
	firstWindowStartAtomic atomic.Pointer[time.Time]
	bootEpochs             bootEpochStore

	// testFiredThisSet is the TIER-ROUTING half of what firstWindowStart used
	// to answer alone. They are separate now because they are seeded at
	// different moments: SeedStartupCutoff sets the cutoff from the set's
	// earliest RECORDED test before any test has run, while routing must keep
	// reading "nothing has fired" until a real window actually arrives.
	// Deriving routing from a non-zero cutoff would make the seed itself look
	// like a fired test and send the set's bootstrap traffic to the per-test
	// engine over a tree staging just emptied. Written under swapMu; mirrored
	// into testFiredAtomic so lock-free readers (isOutsideTestUnscoped) never
	// take swapMu inside consume doors (which hold rearmConsumeMu).
	testFiredThisSet bool
	testFiredAtomic  atomic.Bool

	// boundaryPending marks that ResetForReplaySession has run and the next
	// set's mocks have not arrived yet. It is what lets the window bits be
	// cleared by staging instead of by the reset, without a stray BaseTime
	// call mid-set being able to deactivate a live test's window. Written
	// under swapMu.
	boundaryPending bool
	// epochBoundaryPending tracks whether ResetForReplaySession has run and
	// no staging (SetMocksWithWindow, SetScopeMocksWithReplaced, or direct
	// SetFilteredMocks/SetUnFilteredMocks) has bumped StagingEpoch yet. Kept
	// separate from boundaryPending so direct tier setters clear previous-set
	// outsideState without prematurely clearing windowed-staging boundary
	// state (RearmAppStart, CanRetainUnfiltered, ArmSetFence, parked seeds).
	// Written under swapMu.
	epochBoundaryPending bool

	// setFence marks that the reset before the next set boundary started a
	// test set (ArmSetFence), not a re-registration of the current one: the
	// boundary staging starts a new set generation (setGen) and drops what the
	// previous set's pool was consumed of and nobody drained. Written under
	// swapMu.
	setFence bool

	// setGen is the test-set generation: every staging stamps it on the mocks
	// it pools (TestModeInfo.StagedSet), a fenced set boundary moves it, and
	// a consume of a mock pooled under an earlier one is refused
	// (flagMockAsUsed), so no consume of the previous set's pool, however it
	// races the boundary, reaches this set's drain. Starts at 1 (0 stamps
	// nothing). Moved under consumedMu.
	setGen atomic.Uint64

	// bootTaken holds the carry-over mocks (models.IsCarryOver) the app
	// consumed as it started: from a startup tier built before any test or
	// scope of the set fired (TreeDb.bootBuilt). Each is consumed once, and the
	// replay never re-arms one (its baseline keeps them, a retry cycle
	// included), but it drains such a consume only after the next staging,
	// which reloads the startup band and the carry range and is handed it
	// again: a staging leaves them out (withoutBootCarry), and every consume
	// door refuses another consume of one (takeBootOnce, bootConsumed), a
	// copy a staging filed before the consume landed included. Emptied at a
	// fenced set boundary; RestartExactKey forgets its names. Guarded by
	// bootTakenMu, a leaf.
	bootTakenMu sync.Mutex
	bootTaken   map[carryKey]struct{}

	// scopeFiredThisSet is testFiredThisSet for keploy mock replay's scopes:
	// set by a scope that opens a test, cleared at the set boundary. It
	// stays set, unlike scopeOpen, so a startup tier a staging builds between
	// scope tests is not the app's startup (TreeDb.bootBuilt). Written under
	// swapMu.
	scopeFiredThisSet bool

	// testBegunThisSet is a sticky per-set bit set whenever any non-suite
	// test scope begins (including per-PID worker scopes and tests with no
	// mapping), cleared at set boundaries (ResetForReplaySession and
	// boundaryPending staging). Kept separate from scopeFiredThisSet so
	// app-start re-arming rules are unchanged.
	testBegunThisSet atomic.Bool

	// scopeUsed records recording names consumed via keeping doors inside a
	// scoped view (keyed by keptKey). Guarded by cursorMu and cleared with
	// per-test cursors and on session reset.
	scopeUsed map[string]struct{}

	// testStagedThisSet records whether any non-initial per-test staging has
	// run in the current test set (SetMocksWithWindow / OpenTestWithWindow
	// with start != models.BaseTime), including zero-start windows for
	// timestamp-less test cases (e.g. Postman imports, hand-written cases, or
	// non-HTTP/gRPC cases). Unlike testFiredThisSet, it does not alter
	// WindowSnapshot().FirstTestFired or timestamp-based tier routing, and it
	// stays sticky until the next test-set boundary clears it. Written under
	// swapMu.
	testStagedThisSet bool

	// anyTestOrScopeFired mirrors testFiredThisSet || testStagedThisSet ||
	// scopeFiredThisSet as an atomic so HasAnyTestOrScopeFired and
	// BeforeFirstTest never acquire swapMu.
	anyTestOrScopeFired atomic.Bool

	// appStart is the set's start as its staging staged it, while no test of
	// the set has run (noteAppStartLocked): what RearmAppStart stages again
	// for a new instance of the application. Written under swapMu.
	appStart *appStartStaging
	// rearmMu orders a re-arm of the set's start (RearmAppStart) and what
	// runs a test: a staging (SetMocksWithWindow, SetMocksWithWindowThreeTier,
	// OpenTestWithWindow, SetScopeMocksWithReplaced) and an exact test's opening
	// (serveExactTest). Each takes it first, before any other lock of the
	// manager, so no test opens between a re-arm's check and its staging.
	rearmMu sync.Mutex
	// rearmConsumeMu orders consume doors (consumeAt, consumeValueAt, taking
	// RLock) with a re-arm's consumption snapshot and tree swap (rearmAppStart,
	// taking Lock after rearmMu and before swapMu). This guarantees an
	// in-flight consume either finishes before the gated re-arm snapshots
	// consumption evidence (and is retired) or runs after the replacement
	// staging is published (consuming from the new staging once).
	rearmConsumeMu sync.RWMutex
	// testHookRearm, set only by a test before the manager is shared, runs
	// in a re-arm (rearmAppStart) once it checked and began the new variable
	// set, before it stages.
	testHookRearm func()

	// cutoffSeeded parks the startup-init cutoff the replayer supplies for the
	// NEXT set, until that set's staging call installs it.
	//
	// The seed cannot be written straight into firstWindowStart: staging clears
	// firstWindowStart at the boundary, and the replayer seeds BEFORE staging in
	// the same UpdateMockParams call (SeedStartupCutoff then
	// SetMocksWithWindow), so a directly-written seed was wiped microseconds
	// later — for every set. Parking it separately lets staging INSTALL the
	// value instead of clearing to zero, which is also what stops set N+1 from
	// inheriting set N's cutoff: sets are recorded in chronological order, so
	// the next set's cutoff is always LATER and a running-minimum guard against
	// the live value would refuse it. Written under swapMu.
	cutoffSeeded time.Time

	// recordedWindows is the current set's recorded test windows — every test
	// of the set, selected or not — as seeded by SeedRecordedWindows. nil when
	// the replayer sent none or nothing registered carry-over
	// (see SeedRecordedWindows). It changes at the same moments as the startup
	// cutoff: parked in windowsSeeded until the set's staging call installs it.
	// Stored under swapMu, read lock-free (RecordedWindows).
	recordedWindows atomic.Pointer[models.WindowSchedule]
	// testWindows is the current set's recorded test windows as seeded, kept
	// whether or not the release rule uses them: where a recorded mock falls
	// among them (InRecordedTestWindow). Like recordedWindows, a seed at a
	// set boundary is parked (testWindowsSeeded) until that set's staging
	// call installs it with the trees it describes, and a set (or a replay
	// session) that seeds none has none there, not the previous one's: a
	// keploy test session's windows would otherwise decide whose a later
	// keploy mock replay's recordings are, over its scope table.
	testWindows atomic.Pointer[models.WindowSchedule]
	// background is the current set's background recordings by kind
	// (SeedBackgroundRecordings, BackgroundRecordings). Like testWindows, a
	// seed at a set boundary is parked (backgroundSeeded) until that set's
	// staging call installs it with the trees it describes, and a set that
	// seeds none has none, not the previous one's: names are unique only
	// within a set. Each install is kept with the staging epoch it took
	// effect at, and the one before it too (backgroundInstall), for a call
	// marked in the set before to be judged by that set's
	// (BackgroundRecordingsIn). Stored under swapMu, read lock-free.
	background         atomic.Pointer[backgroundInstall]
	backgroundSeeded   map[models.Kind][]models.BackgroundRecording
	startupOwnedSeeded map[string]bool
	// appStartBgIdx caches the per-staging-generation bucket index of
	// IsAppStartHidden background recordings by (kind, command, collection) or
	// (kind, method, path) so app-start misses avoid O(N) re-parses.
	appStartBgIdxMu     sync.Mutex
	appStartBgIdx       atomic.Pointer[appStartBgIndex]
	appStartLiveParses  atomic.Int64
	appStartRecParses   atomic.Int64
	appStartIndexBuilds atomic.Int64
	// explicitWorkerStartup holds the set of mock names explicitly listed in
	// Mapping.Worker and Mapping.Startup for the current test set (never
	// derived outside-window mocks or unnamed session mocks). Like background,
	// a seed at a set boundary is parked until staging commits it.
	explicitWorkerStartup       atomic.Pointer[map[string]struct{}]
	explicitWorkerStartupSeeded *map[string]struct{}
	// boundKept is the bound values of the set whose variables the last new
	// set forgot (NewVariableSet), for that set's calls keploy decides after
	// (BoundValuesIn), and scopeEnded the scope table's trails and tests the
	// session reset cleared as that set ended (ResetForReplaySession), with
	// the staging epoch it was cleared in, until the new set keeps them
	// with its bound values. boundKept is stored under the variable table's
	// lock and swapMu, scopeEnded before the reset clears the table; both
	// are read lock-free.
	boundKept  atomic.Pointer[boundKept]
	scopeEnded atomic.Pointer[trailsCleared]
	// repeatNoise is the header noise the session's matcher compares the
	// set's calls with, which proves a test's repeated reads
	// (SetRepeatReadNoise); nil, none, until the session sets it.
	repeatNoise       atomic.Pointer[repeatReadNoise]
	testWindowsSeeded *models.WindowSchedule
	windowsSeeded     *models.WindowSchedule
	// placeWindows are the recorded test windows a replay seeded for the
	// run's place alone (SeedRunPlaceWindows), read where it seeded no
	// testWindows. Parked (placeWindowsSeeded) and installed as testWindows
	// are, under swapMu.
	placeWindows       atomic.Pointer[models.WindowSchedule]
	placeWindowsSeeded *models.WindowSchedule

	// statedKinds are the kinds of which a mock staged since the current
	// set's boundary states its lifetime (models.Mock.StatesLifetime): the
	// set's recording serves each of their per-test mocks to its own test
	// only (StatesLifetimes). A set's first staging hands over its whole
	// recording; a later one only adds. Replaced, never mutated, under
	// swapMu.
	statedKinds atomic.Pointer[map[models.Kind]bool]

	// unfilteredWin, when non-nil, activates Pass-2 bounded unfiltered windowing
	// over a finalized DiskMocks store ordered by (reqTsNano, off).
	unfilteredWin atomic.Pointer[UnfilteredWindow]

	// strictMockWindowOptedOut is true while the active test set explicitly
	// opted out of strict mock-window containment (test.strictMockWindow: false
	// or KEPLOY_STRICT_MOCK_WINDOW=0), keeping legacy matching untouched.
	strictMockWindowOptedOut atomic.Bool

	// poolWin, when non-nil, activates bounded lazy outside-pool windowing
	// over the finalized per-test DiskMocks during exact staging when the
	// outside-test pool exceeds the residency budget.
	poolWin                  atomic.Pointer[ExactPoolWindow]
	beforePublishStartupHook func() // test-only hook invoked just before publishStartupLocked

	// recordedSetMeta holds authoritative whole-set WindowIngestAccumulator
	// results merged across every backing disk store and resident slice of
	// the staged test set (installed via SetRecordedSetGlobalMeta /
	// SetRecordedDiskStores).
	recordedSetMeta atomic.Pointer[map[models.Kind]any]

	// callOutcomeSeq and callOutcomeObs record every matcher serve/miss outcome
	// in exact call order when an observer is installed (differential gates).
	callOutcomeSeq atomic.Uint64
	callOutcomeObs atomic.Pointer[func(integrations.CallOutcomeEvent)]

	// windowSig is closed, and replaced by a fresh channel, every time the
	// published test window changes (SetMocksWithWindow, SetCurrentTestWindow),
	// after the new state is visible. WindowChanged hands out the current one.
	// sigMu guards the swap and is a LEAF lock: nothing is acquired under it.
	sigMu     sync.Mutex
	windowSig chan struct{}

	// setEndFilers are the parsers' registrations to file, at a read of a
	// test set's end, the misses of the calls they hold for a test of the set
	// (AtSetEnd, FileAtSetEnd), in the order they were made. setEndMu guards
	// them and is a LEAF lock: the registrations run with it released.
	setEndMu     sync.Mutex
	setEndFilers []setEndFiler
	setEndNext   uint64
	// notAtSetEnd is set on a test worker's manager (instanceServing): no
	// set's end read asks it, so AtSetEnd registers nothing there.
	notAtSetEnd atomic.Bool
	// readsSetEnds is the replay session's client's word that it reads each
	// set's end (models.OutgoingOptions.ReadsSetEnds, SetReadsSetEnds):
	// without it AtSetEnd registers nothing.
	readsSetEnds atomic.Bool

	// place is where the replay's run is among the set's recorded windows
	// (RunPlace, run_place.go).
	place runPlace

	// stagingEpoch changes at every staging call (a SetMocksWithWindow with the
	// models.BaseTime sentinel): a new set, or the same set staged again after
	// an agent replacement. State a consumer builds from one staging snapshot
	// is valid for one epoch. Written under swapMu, read lock-free.
	stagingEpoch atomic.Uint64

	// recordedSetGen changes ONLY when the set's recordings change (initial
	// set staging, SetFilteredMocks/SetUnFilteredMocks, ResetForReplaySession,
	// StageExactBackground) — NOT when keploy mock replay opens or closes per-
	// test scopes via SetScopeMocksWithReplaced. Keys set-wide derived indexes
	// (such as dynamicval's origin index) so they build once per recorded set.
	recordedSetGen atomic.Uint64

	// sharedRecordedSetGen, when non-nil on a test worker manager created via
	// Proxy.ServeInstance, points at the run manager's recordedSetGen so run
	// and all worker managers always observe the exact same set generation.
	sharedRecordedSetGen atomic.Pointer[atomic.Uint64]

	// inScopeClose is true while SetScopeMocksWithReplaced(!open) is restoring
	// the between-tests pool via setMocksWithWindowLocked(BaseTime), so
	// recordedSetGen stays unchanged across scope close. Guarded by swapMu.
	inScopeClose bool

	// windowReads is how many reads have begun of the misses window this
	// manager's calls file their misses in (the run's, or the test worker's
	// it serves): the proxy's getMockErrorsOn moves it as each read begins,
	// and a call's mark carries it (integrations.CallRound.AfterReads), so
	// the set-start cut tells a call marked before its set's last read of
	// that window from one marked after it (missWindow.keptAsEarlierSet).
	windowReads atomic.Uint64

	// carry is the carry-over tier: carry-over mocks (models.IsCarryOver: a
	// RegisterCarryOver kind's, a StagingRelease need's) that stay reachable
	// outside their own window (carryover.go). Empty, and never touched, while
	// nothing is registered. Reset at every staging call
	// and when a pass goes back to an earlier window.
	carry *carryOverPool
	// carryLastStart is the window start of the last SetMocksWithWindow that
	// filed the carry-over tier, and carryLoadedTo the recorded time up to
	// which the agent has loaded registered mocks ahead of their window in this
	// pass (CarryOverLoadRange). Under swapMu.
	carryLastStart time.Time
	carryLoadedTo  time.Time
	// closedCarryOver preserves unconsumed carry-over mocks from m.filtered
	// when CloseActiveTestWindow empties the per-test pool in non-exact mode,
	// so the next test's fileCarryOver still files them into m.carry.
	// Guarded by swapMu.
	closedCarryOver []*models.Mock

	// swapMu guards the {filtered, unfiltered, window} swap performed by
	// SetMocksWithWindow. Writers Lock(); readers via GetFilteredMocksInWindow
	// RLock() the snapshot read so they cannot observe a torn (newMocks,
	// oldWindow) view. Legacy GetFilteredMocks/GetUnFilteredMocks do NOT
	// take this lock — they trade snapshot atomicity for back-compat with
	// callers that don't care about the window. New windowed callers should
	// use GetFilteredMocksInWindow exclusively.
	swapMu sync.RWMutex

	// droppedOutOfWindow counts mocks that GetFilteredMocksInWindow filtered
	// out because their timestamps fell outside the current test window.
	// Reset to 0 by SetMocksWithWindow / SetCurrentTestWindow so each test
	// gets a fresh count usable for "did this test drop anything?" debugging.
	droppedOutOfWindow uint64

	// connMu guards the connection-scoped pool map. Phase 2.5 of the
	// mock-lifetime unification plan: prepared-statement setup mocks
	// (Postgres Parse, MySQL COM_STMT_PREPARE) live here, keyed by the
	// connID that owns them. Visibility is bounded by the connection's
	// lifecycle rather than the outer test window — executes on the
	// same connID can reference a setup across test boundaries without
	// leaking between unrelated connections.
	//
	// Lifecycle:
	//   - Entries are lazily materialised on AddConnectionMock.
	//   - Entries are torn down by DeleteConnection(connID) on EOF/Close
	//     from the parser, OR by the idle-retention sweeper when no
	//     activity has been observed on that connID for
	//     connectionIdleRetention.
	//
	// Lock ordering: swapMu → treesMu → windowMu → connMu. connMu is a
	// leaf in the existing invariant — never re-acquire any of the
	// outer locks from under it.
	connMu           sync.RWMutex
	connectionTrees  map[string]*TreeDb
	connectionLastTs map[string]time.Time

	// sweeperStop terminates the per-MockManager idle-sweeper
	// goroutine. Closed by Close() so long-running agents that spin
	// up a new MockManager per proxy session (pkg/agent/proxy/proxy.go
	// Record / Mock paths) don't leak a ticker goroutine every time.
	// closeOnce guards the close so concurrent Close() callers don't
	// double-close the channel (which would panic). `closed` is an
	// atomic flag read by connection-pool / hit-index mutation paths
	// so a matcher racing with Close() sees a no-op rather than a
	// spurious write to a torn-down tree. Reads are stale-tolerant
	// (a matcher that reads just before Close lands will still see
	// a valid snapshot); writes that arrive after Close are silently
	// dropped.
	sweeperStop chan struct{}
	closeOnce   sync.Once
	closed      atomic.Bool

	// restaged holds, by slot, what the parsers asked to run once the
	// manager lets go of the recordings its reads handed out
	// (integrations.Restaged): run and emptied at each move of every kind's
	// stored generation (bumpRevisionAll) and at Close.
	restagedMu sync.Mutex
	restaged   map[any]func()

	// parserKept is what the parsers keep with the manager, by slot
	// (integrations.ParserKeep): it goes with the manager.
	parserKept sync.Map

	// noConnMocks is a negative cache for GetConnectionMocks's
	// fallback scan. A connID that returned zero connection-scoped
	// mocks on a full scan gets memoised here so subsequent matches
	// from the same connection don't pay the O(N) walk again.
	// Entries live until Close / explicit DeleteConnection (we also
	// drop them on AddConnectionMock so a later arrival invalidates).
	noConnMocks sync.Map // map[connID]struct{}

	// hitIdx counts matches by mock name for SessionMockHitCounts, so the
	// hot MarkMockAsUsed path bumps a counter in O(1). Each staging
	// re-indexes the names it stages (rebuildHitIndex), and a name keeps its
	// counter until a set boundary (the set's initial staging after
	// ResetForReplaySession; see boundaryPending) or a staging that leaves
	// it out. A name staged outside a staging call is seeded by
	// bumpHitCount's slow path. hitSeeds counts those seeds, so a rebuild can
	// tell whether one landed while it read the index.
	//
	// The counts live here, not on the mocks: matchers copy pooled mocks
	// whole while other connections count matches against them, so a count
	// kept on the mock raced every such copy.
	hitMu    sync.RWMutex
	hitIdx   map[string]*atomic.Uint64
	hitSeeds uint64 // written under hitMu.Lock
	// hitIndexBuilt, when set, runs between building a new hit index and
	// swapping it in. Tests only: it lets one land a seed in that gap.
	hitIndexBuilt func()
	// prevPerTestHitNames tracks per-test/startup-only mock names added to
	// hitIdx on top of a retained unfiltered tier so subsequent per-test
	// stagings update hitIdx in O(window) instead of rebuilding the whole
	// unfiltered hit index. Guarded by swapMu.
	prevPerTestHitNames map[string]struct{}

	// unfilteredStaged is set once the unfiltered tier has been published for
	// the current set (cleared on ResetForReplaySession and scope staging);
	// unfilteredDeleted is set if DeleteUnFilteredMock removes an entry or
	// UpdateUnFilteredMock performs a non-restorable mutation (cross-kind move,
	// rename, DNS update, in-place same-pointer update, or filtered->unfiltered
	// promotion), forcing the next staging to reload the unfiltered pool.
	unfilteredStaged  atomic.Bool
	unfilteredDeleted atomic.Bool

	// retainedDirty maps the latest *models.Mock pointer currently filed in
	// m.unfiltered and m.unfilteredByKind via UpdateUnFilteredMock back to the
	// original *models.Mock pointer that full staging placed there. Before
	// publishing a retained per-test window (SetFilteredMocksWithWindow /
	// OpenTestFilteredWithWindow), restoring just these O(touched) entries
	// returns the unfiltered trees to their exact freshly-staged SortOrder and
	// contents without reloading the full pool. Guarded by treesMu.
	retainedDirty map[*models.Mock]*models.Mock

	// unfilteredByName and unfilteredNameDups map mock.Name -> (key, *Mock) for
	// the currently staged unfiltered tier so mapping-mode and cross-mode
	// retention can flip TestModeInfo.IsFiltered on S_true Δ T in
	// O(|S_true|+|T|) via updateReplacing. mappedUnfiltered holds S_true (the
	// names whose unfiltered entries currently have IsFiltered == true), and
	// unfilteredUntimed holds the untimed unfiltered names (today's ruleUntimed
	// target for timestamp / empty-mapping tests). Guarded by treesMu.
	unfilteredByName        map[string]namedUnfilteredEntry
	unfilteredNameDups      map[string][]namedUnfilteredEntry
	mappedUnfiltered        map[string]struct{}
	sessionMappedUnfiltered map[string]struct{}
	sessionMappedState      sessionMappedModeState
	unfilteredUntimed       map[string]struct{}
	// hasUnnamedUntimedTrue / hasUnnamedUntimedFalse track whether the staged
	// unfiltered tier holds unnamed (Name == "") untimed mocks with
	// IsFiltered == true or false respectively. Unnamed entries cannot be
	// flipped by name in S_true Δ T, so applyMappingDeltaLocked declines
	// retention only when a mode transition would flip their IsFiltered state.
	hasUnnamedUntimedTrue  bool
	hasUnnamedUntimedFalse bool

	// startupBandCutoff is the firstWindowStart cutoff for which m.startup
	// holds the complete startup band of the current test set. Guarded by
	// swapMu. Zero when no retainable startup band is staged.
	startupBandCutoff time.Time

	// tierNameIndexEnabled gates incremental byName upkeep on tier root trees
	// (m.filtered, m.unfiltered, m.startup). False until exact serving or
	// post-learn outsideState is armed (enableTierNameIndexes), so runs that
	// never consult findByName pay zero extra staging heap or insert cost.
	tierNameIndexEnabled atomic.Bool
	// startupBootFilteredCount is the number of filtered mocks placed at the
	// front of m.startup during initial BaseTime staging (key.ID < count),
	// separating them from session/unfiltered mocks (key.ID >= count) when
	// transitioning from initial staging to the first real test window.
	// Guarded by swapMu.
	startupBootFilteredCount int
	// startupDeleted is set when DeleteStartupMock permanently removes a
	// single-consume boot mock (usage == models.Deleted).
	startupDeleted atomic.Bool
	// startupRestorable tracks reusable startup mocks removed during a test
	// via DeleteStartupMock (usage == models.Updated) so the next retained
	// window restores them in O(touched) without reloading from DiskMocks.
	// Guarded by startupRestorableMu (leaf lock; never takes any other lock).
	startupRestorableMu sync.Mutex
	startupRestorable   []startupRemovedEntry

	// reclaim tracks unconsumed equivalent alternatives recorded inside active
	// overlapping windows so a later overlapping window can reclaim a consumed
	// mock by consuming a still-unconsumed alternative instead (WindowReclaim).
	reclaim windowReclaimState
	// edgeStaged names the mocks the last staging took by the edge rule
	// (recordConsume marks a consume of one MockState.EdgeOwned); ownership
	// counts what the window ownership rules did in the set being replayed,
	// said at its end (logSetOwnership).
	edgeStaged atomic.Pointer[map[string]struct{}]
	ownership  ownershipTally
	// consumeRecorded, a test's hook, runs after each section of the drain's
	// lock that recorded consumes (recordConsumes) is left: where a drain
	// can come between two. Nil outside tests.
	consumeRecorded func()
	// coldCache holds the request-keyed cold-cache READ metadata index, owner
	// configuration, and unbounded prune keep-set / notices for the current set.
	coldCache coldCacheState
}

type startupRemovedEntry struct {
	tree *TreeDb
	key  models.TestModeInfo
	mock *models.Mock
}

// defaultConnectionIdleRetention is the baseline for how long a
// connection-scoped pool survives without activity before the idle-
// sweeper reclaims it. Generous enough to tolerate HikariCP-style
// pooled connections that bridge test boundaries without activity;
// tight enough not to hold leaked recordings between test runs.
//
// Overridable via SetConnectionIdleRetention for long-running
// integration tests that sleep between requests.
const defaultConnectionIdleRetention = 5 * time.Minute

// connectionIdleRetentionNanos is the current per-process retention
// stored as nanoseconds in an atomic so the setter and the sweeper
// goroutine can race-freely read/write it. Initialised at package-
// load to the default. Callers adjust via SetConnectionIdleRetention;
// readers go through connectionIdleRetention().
var connectionIdleRetentionNanos atomic.Int64

func init() {
	connectionIdleRetentionNanos.Store(int64(defaultConnectionIdleRetention))
}

// connectionIdleRetention reads the current retention atomically.
// Used by the idle sweeper; hot path is a single atomic load.
func connectionIdleRetention() time.Duration {
	return time.Duration(connectionIdleRetentionNanos.Load())
}

// SetConnectionIdleRetention overrides the default 5-minute
// connection-pool retention. Intended for long-running integration
// tests where a connection may sit idle between requests for more
// than five minutes.
//
// Process-wide. Safe to call concurrently with any running sweeper —
// the store is atomic, and a sweep already in flight uses the value
// loaded at its start. Zero or negative reverts to the default.
func SetConnectionIdleRetention(d time.Duration) {
	if d <= 0 {
		d = defaultConnectionIdleRetention
	}
	connectionIdleRetentionNanos.Store(int64(d))
}

func NewMockManager(filtered, unfiltered *TreeDb, logger *zap.Logger) *MockManager {
	if filtered == nil {
		filtered = NewTreeDb(customComparator)
	}
	if unfiltered == nil {
		unfiltered = NewTreeDb(customComparator)
	}
	mm := &MockManager{
		filtered:            filtered,
		unfiltered:          unfiltered,
		startup:             NewTreeDb(customComparator),
		filteredByKind:      make(map[models.Kind]*TreeDb),
		unfilteredByKind:    make(map[models.Kind]*TreeDb),
		statelessFiltered:   make(map[models.Kind]map[string][]*models.Mock),
		statelessUnfiltered: make(map[models.Kind]map[string][]*models.Mock),
		revByKind:           make(map[models.Kind]*uint64),
		stagedByKind:        make(map[models.Kind]*uint64),
		sessionRevByKind:    make(map[models.Kind]*uint64),
		consumedIndex:       make(map[string]int),
		consumedPersistent:  make(map[string]models.MockState),
		servedCount:         make(map[string]uint64),
		scopeConsumed:       make(map[string]struct{}),
		connectionTrees:     make(map[string]*TreeDb),
		connectionLastTs:    make(map[string]time.Time),
		sweeperStop:         make(chan struct{}),
		hitIdx:              make(map[string]*atomic.Uint64),
		windowSig:           make(chan struct{}),
		carry:               newCarryOverPool(),
		windows:             newTestWindows(),
		logger:              logger,
	}
	mm.setGen.Store(1)
	mm.answered.fence(1)
	mm.coldCache.init()
	mm.loginPairs.Store(models.NewHeaderPreferencePairs())
	// The test variables keep what each ended test's scope bound, for the
	// background calls the application makes for that test after it ended
	// (variables.Table.EndedOf). The scope the next test's calls in flight
	// bind in (aheadVars) is read by none of them, and keeps none.
	mm.vars.KeepEnded()
	// Start the per-connection idle sweeper. Reclaims
	// connection-scoped pools whose last activity exceeded
	// connectionIdleRetention so long-running agents don't accumulate
	// pools for closed connections the parser forgot to call
	// DeleteConnection on (net.Pipe-based tests, upstream EOF from a
	// Docker container restart, etc.). Fires on a slow ticker — the
	// sweep itself is a cheap map scan under connMu. Terminates when
	// Close() is invoked on the manager (closes sweeperStop).
	go mm.runIdleSweeper()
	return mm
}

// Close terminates background goroutines owned by this MockManager and
// marks it so connection-pool mutations become no-ops. Idempotent and
// safe under concurrent calls (sync.Once guards the channel close;
// atomic bool guards the mutation paths).
//
// Callers that rotate MockManager per session (pkg/agent/proxy/proxy.go
// Record / Mock paths) MUST call this on the outgoing manager before
// letting it go out of scope, or the idle-sweeper goroutine will leak
// for the process lifetime.
//
// Reads (GetSessionMocks / GetPerTestMocksInWindow / GetConnectionMocks)
// remain legal after Close — they just return whatever snapshot they
// can; concurrent access is memory-safe because the underlying trees
// are still live, they just don't accept new mutations.
func (m *MockManager) Close() {
	m.closeOnce.Do(func() {
		m.LogStartupServeSummary()
		m.LogCarryOverOverflowSummary()
		m.closed.Store(true)
		close(m.sweeperStop)
		// What parsers kept for the view in force alone is forgotten: no
		// view replaces it (AtViewEnd).
		m.endExactView()
		// A learn step waiting for this manager's round to move
		// (AwaitRoundMove) is told it never will.
		m.closeRound()
		// Wake anything waiting on a window change so it can see IsClosed and
		// stop. The replacement channel stays open, so a waiter that does not
		// check IsClosed blocks again instead of spinning.
		m.signalWindowChange()
		// An answer held for the run's place is written: a closed manager
		// is at the set's end (RunPlace).
		m.signalRunPlace()
		// A parser's data built from this manager's reads goes with it.
		m.letDerivedGo()
		m.recordedSetMeta.Store(nil)
		m.appStartBgIdx.Store(nil)
		// Drop cold-cache metadata caches, sources, and stats on Close.
		m.scopeOwnedMu.Lock()
		m.scopeOwned = nil
		m.scopeReplaced = nil
		m.scopeOpenTest = ""
		m.scopeOwnedGen++
		m.scopeOwnedMu.Unlock()
		m.closeColdCache()
	})
}

// IsClosed returns true once Close has been invoked. Exposed so
// higher-level callers (e.g. the agent lifecycle) can decide whether
// to invoke methods that would mutate the manager's state.
func (m *MockManager) IsClosed() bool {
	return m.closed.Load()
}

// ResetForReplaySession clears connection-scoped state and per-test
// counters so a MockManager that survives across test-set boundaries
// (Proxy.Mock reuse, see pkg/agent/proxy/proxy.go) doesn't leak the
// previous test-set's connection pools into the next one.
//
// What it clears:
//   - stagedStartupByKind: per-kind snapshot of models.StagingWithStartup
//     mocks retained across per-test refiles for StagedStartupReader; clearing
//     here ensures a subsequent window-only staging in a new replay session
//     never sees the previous set's declared startup mocks.
//   - connectionTrees / connectionLastTs: per-connID dedicated trees
//     populated by AddConnectionMock from the previous test-set's
//     LifetimeConnection mocks. SetMocksWithWindow only seeds new
//     entries via AddConnectionMock — it never evicts prior ones, so
//     without an explicit reset a long-lived connection's per-connID
//     tree would accumulate test-set-N's mocks alongside test-set-
//     N+1's, and GetConnectionMocks (which returns the cached tree
//     without consulting the freshly swapped unfiltered tree) would
//     keep matching stale entries.
//   - noConnMocks: the negative cache paired with connectionTrees;
//     stale entries from the previous test-set would suppress fallback
//     scans for connIDs that now legitimately have connection-scoped
//     mocks.
//   - droppedOutOfWindow: per-test diagnostic counter that should
//     reset at the test-set boundary so "dropped for this test-set"
//     stays meaningful in metrics.
//     (The tier-routing window and the startup-init cutoff used to be cleared
//     here too. They are now cleared by the next set's initial staging call, so
//     that the window bits and the mock trees they describe change together
//     rather than leaving a gap where the bits describe a set whose mocks have
//     not been swapped in yet. See the note in the body.)
//
// What it preserves:
//   - filtered / unfiltered / startup trees: SetMocksWithWindow swaps
//     these atomically on the next call from the orchestrator, so
//     clearing them here would just briefly serve an empty pool to
//     any parser racing the reset.
//   - hitIdx: the match counts are not cleared here; like the window
//     bits, they start afresh at the next set's initial staging.
//   - sweeperStop / closed: the idle sweeper goroutine keeps running
//     across the reset; closing it would stop the per-connection
//     idle reaping for the rest of the replay.
//
// Safe to call concurrently with active matchers — connMu guards
// the maps and noConnMocks is a sync.Map. Matchers holding stale
// references to the cleared trees still observe valid (empty) trees
// rather than panicking.
func (m *MockManager) ResetForReplaySession() {
	m.ClearInboundOrigin()
	m.ResetLearnSession()
	m.recordedSetMeta.Store(nil)
	m.bootPhase.Store(false)
	m.resetStartupSummary()
	m.startupLoggedMu.Lock()
	m.startupLoggedSet = false
	m.startupLogged = nil
	m.startupWireIncomplete = nil
	m.startupLoggedMu.Unlock()
	m.unfilteredStaged.Store(false)
	m.unfilteredDeleted.Store(false)
	m.treesMu.Lock()
	var resetUnfKinds []models.Kind
	for k := range m.unfilteredByKind {
		resetUnfKinds = append(resetUnfKinds, k)
	}
	m.retainedDirty = nil
	m.unfilteredByName = nil
	m.unfilteredNameDups = nil
	m.mappedUnfiltered = nil
	m.sessionMappedUnfiltered = nil
	m.sessionMappedState = sessionMappedUnknown
	m.unfilteredUntimed = nil
	m.hasUnnamedUntimedTrue = false
	m.hasUnnamedUntimedFalse = false
	m.stagedStartupByKind = nil
	m.stagedStartupGen++
	m.treesMu.Unlock()
	for _, k := range resetUnfKinds {
		m.bumpSessionKind(k)
	}
	m.spentMu.Lock()
	m.spent = nil
	m.spentMu.Unlock()
	m.cursorMu.Lock()
	m.scopeUsed = nil
	m.cursorMu.Unlock()
	m.treesMu.Lock()
	m.readThrough.clear()
	m.treesMu.Unlock()
	m.clearWindowReclaim()
	m.connMu.Lock()
	m.connectionTrees = make(map[string]*TreeDb)
	m.connectionLastTs = make(map[string]time.Time)
	m.connMu.Unlock()
	// sync.Map has no Clear()/Reset() — Range+Delete is the idiomatic
	// reset. Concurrent readers see the same final state as if they
	// raced a fresh-Map swap; the negative-cache contract is
	// "absence means re-probe", which is exactly what an emptied map
	// produces.
	m.noConnMocks.Range(func(k, _ interface{}) bool {
		m.noConnMocks.Delete(k)
		return true
	})
	atomic.StoreUint64(&m.droppedOutOfWindow, 0)
	// Exact serving belongs to one replay session. One that served exactly
	// goes on serving, until the agent serves the next session, only the
	// protocol-phase mocks of what is staged: no data-plane mock of the
	// previous session answers an application kept alive across them.
	m.lockRound()
	m.exact.fired.Store(false)
	m.exact.scopedSuite.Store(false)
	m.testBegunThisSet.Store(false)
	m.testFiredAtomic.Store(false)
	m.anyTestOrScopeFired.Store(false)
	m.exact.replayNoLearn.Store(false)
	m.exact.last.Store(nil)
	m.exact.ended.Store(nil)
	m.exact.round.bound = nil
	m.startPassLocked()
	// Increment loginPairsGen BEFORE installing the fresh HeaderPreferencePairs
	// table (paired with heldScope.HeaderPreferencePairs loading the table BEFORE
	// checking loginPairsGen != h.loginPairsGen) so any heldScope created
	// before ResetForReplaySession immediately fails closed (returns nil)
	// before Set 2's SetMocksWithWindow even runs.
	m.loginPairsGen.Add(1)
	m.loginPairs.Store(models.NewHeaderPreferencePairs())
	m.exact.round.mu.Unlock()
	m.clearUnscopedSpent()
	m.bumpOutsidePoolRevision()
	m.letDerivedGo()
	// Nor any of its worker scope (models.Mapping.Worker), or its recording
	// source: names are unique only within a set, and the next set names its
	// own.
	m.exact.worker.Store(nil)
	// And so do the rules its set's background is served by: the next
	// session's staging names its own (ServeExactBackground), and until it
	// does, today's serve.
	m.exact.bg.Store(nil)
	m.exact.poolCursor.Store(nil)
	m.SetRecordingSource(nil)
	m.exact.recorded.mu.Lock()
	m.exact.recorded.appStartSrc = nil
	m.exact.recorded.appStartByKeysFilteredReqOnlySrc = nil
	m.exact.recorded.appStartDiskSrc = nil
	m.exact.recorded.appStartDiskMetaSrc = nil
	m.exact.recorded.appStartAllOnDisk = false
	m.exact.recorded.staged = nil
	m.exact.recorded.stagedByKeysFilteredReqOnly = nil
	m.exact.recorded.stagedDisk = nil
	m.exact.recorded.stagedDiskMeta = nil
	m.exact.recorded.stagedAllOnDisk = false
	m.exact.recorded.resIdx = nil
	m.exact.recorded.diskKeyCache = nil
	m.exact.recorded.mu.Unlock()
	m.SetRecordedBefore(nil)
	m.SetRecordedOfKind(nil)
	m.SetRecordedOfKindRequestsOnly(nil)
	m.SetRecordedOfKindFiltered(nil)
	m.SetRecordedOfKindPinned(nil)
	m.SetRecordedByName(nil)
	m.SetRecordedHTTPWordSkel(nil)
	m.SetRecordedAll(nil)
	m.SetRecordedAllRequestsOnly(nil)
	m.SetPrebuiltOriginIndex(nil)
	m.exact.ofKind.mu.Lock()
	m.exact.ofKind.staged = nil
	m.exact.ofKind.reqOnlyStaged = nil
	m.exact.ofKind.filteredStaged = nil
	m.exact.ofKind.pinnedStaged = nil
	m.exact.ofKind.byNameStaged = nil
	m.exact.ofKind.httpWordSkelStaged = nil
	m.exact.ofKind.allStaged = nil
	m.exact.ofKind.allReqOnlyStaged = nil
	m.exact.ofKind.originStaged = nil
	m.exact.ofKind.mu.Unlock()
	m.bumpRecordedSetGen()
	m.resetColdCache()
	m.letDerivedGo()
	m.unfilteredWin.Store(nil)
	m.strictMockWindowOptedOut.Store(false)
	if old := m.poolWin.Swap(nil); old != nil {
		old.published.Store(false)
	}
	// Nor its scope table's pool names (SetPoolNames), owners
	// (SetPoolOwners) and tests (SetPoolTests): until the next session sends
	// its own, whose mock is the pool's, and whose tests list each, is not
	// known. The trails and tests the ended set's table gave are kept with
	// its bound values (NewVariableSet): a call of that set keploy decides
	// after reads its recordings' trails by them (BoundValuesIn).
	m.scopeEnded.Store(&trailsCleared{
		scopeTrails: scopeTrails{trails: m.exact.poolTrails.Load(), tests: m.exact.poolTests.Load()},
		upTo:        m.stagingEpoch.Load(),
	})
	m.exact.poolNames.Store(nil)
	m.exact.poolOwners.Store(nil)
	m.exact.poolTests.Store(nil)
	m.exact.piiMaskedServed.Store(false)
	m.exact.deliveredFakes.Store(nil)
	m.treesMu.Lock()
	m.exact.piiMaskedFiltered.Store(nil)
	m.exact.piiMaskedUnfiltered.Store(nil)
	m.exact.piiMaskedStartup.Store(nil)
	m.exact.piiMaskedReadThrough.Store(nil)
	m.exact.piiMaskedCarry.Store(nil)
	m.treesMu.Unlock()
	m.clearAllWorkerPIIRelaxed()
	if m.exact.view.Load() != nil {
		m.installExact(&exactView{poolKey: models.PoolKeyNone, pool: map[string]struct{}{}})
	}
	if m.carry != nil {
		m.carry.reset()
	}
	m.exact.piiMaskedCarry.Store(nil)

	// The never-drained per-name consumption history belongs to ONE test set.
	//
	// Mock names are only unique within a set: mockdb numbers them from a
	// per-store counter (`mock.Name = fmt.Sprint("mock-", ys.getNextID())`), and
	// each set is recorded by its own run, so every set has a mock-1, a mock-2,
	// and so on. filterOutDeleted keys purely on that name.
	//
	// Carried across a boundary, this map therefore drops the NEXT set's mock-1
	// because the PREVIOUS set's unrelated mock-1 was consumed — silently, as an
	// ordinary mock miss. It also STAMPS state: filterOutDeleted copies a
	// surviving entry's IsFiltered/SortOrder onto the mock it matched by name,
	// so a stale non-Deleted entry (MarkMockAsUsed writes Usage: Updated) would
	// put the previous set's ordering on this set's same-named mock. Clearing
	// has to be wholesale for that reason, not a sweep of Deleted entries.
	//
	// The client's map is re-allocated per test set (RunTestSet), which is why
	// the client-sent path does not degrade the same way. Not a perfect
	// contrast: that fresh map is immediately re-seeded from a GetConsumedMocks
	// drain, and consumedList is deliberately NOT cleared here, so when the app
	// survives a boundary the client could inherit a trailing few names too,
	// until the boundary was fenced (ArmSetFence). The difference was
	// magnitude, not kind — and this clear closes the agent-owned
	// path's set-boundary divergence specifically. It does not claim blanket
	// equivalence: --retry-passing-test rewinds the CLIENT's map to a baseline
	// per retry cycle and nothing rewinds this one, which is a separate defect
	// that must be closed before AgentOwnsConsumed is ever defaulted on.
	//
	// Unlike the window bits below, this genuinely belongs here rather than at
	// the next set's staging call: it is read by UpdateMockParams, which runs
	// BEFORE staging, so a late clear would still serve the previous set's
	// history to the first filter of the new one.
	//
	// This also runs MID-SET on the agent-replacement repair path, which calls
	// MockOutgoing again (pkg/service/replay). That is safe, but only because
	// the repair latches agentHistoryIncompleteForRun BEFORE that call, so every
	// later send carries the CLI's map and this (cleared) history is not
	// consulted — including on a false-positive repair, where the agent is
	// alive and its history was real. Move that latch after the MockOutgoing
	// and this clear becomes a live-history wipe; replay's own test pins the
	// ordering.
	//
	// A second, order-independent guarantee backs that up: consumedList and
	// consumedIndex are deliberately NOT cleared here, so the client's
	// post-bring-up GetConsumedMocks drain still recovers everything the app
	// consumed during bootstrap, and that is what the latched sends carry.
	// A reset that starts another test set says so (ArmSetFence), and its
	// boundary staging drops them instead: they were consumed of the previous
	// set's pool.
	m.answered.reset()
	m.openTestAbsent.Store(nil)
	m.consumedMu.Lock()
	if m.consumedPersistent != nil {
		m.consumedPersistent = make(map[string]models.MockState)
	}
	m.excusedAbsentByMock = nil
	m.excusedAbsentNamesByTest = nil
	m.uncertainPendingByMock = nil
	m.uncertainPendingUnattached = nil
	if m.servedCount != nil {
		m.servedCount = make(map[string]uint64)
	}
	m.totalServed.Store(0)
	m.takenThisSession = nil
	if m.scopeConsumed != nil {
		m.scopeConsumed = make(map[string]struct{})
	}
	m.consumedMu.Unlock()
	m.scopeOwnedMu.Lock()
	m.scopeOwned = nil
	m.scopeReplaced = nil
	m.scopeOpenTest = ""
	m.scopeOwnedGen++
	m.scopeOwnedMu.Unlock()

	m.swapMu.Lock()
	m.boundaryPending = true
	m.epochBoundaryPending = true
	// A parked cutoff belongs to the set that seeded it and must never outlive
	// it. UpdateMockParams can abort between SeedStartupCutoff and
	// SetMocksWithWindow (the "no mocks stored for client ID" bail and the
	// loadPerTestMocks error path), leaving a park with no staging call to
	// consume it — and since sets are recorded chronologically the stale value
	// is always the EARLIER one, so it would win any running-minimum guard and
	// the next set would run on the aborted set's cutoff.
	m.cutoffSeeded = time.Time{}
	// Same for a parked window seed: it belongs to the set that sent it.
	m.windowsSeeded = nil
	m.testWindowsSeeded = nil
	m.placeWindowsSeeded = nil
	m.backgroundSeeded = nil
	m.startupOwnedSeeded = nil
	m.appStartBgIdx.Store(nil)
	m.explicitWorkerStartupSeeded = nil
	m.explicitWorkerStartup.Store(nil)
	m.startupBandCutoff = time.Time{}
	m.startupBootFilteredCount = 0
	m.startupDeleted.Store(false)
	m.clearStartupRestorable()
	m.swapMu.Unlock()

	// NOTE: the window bits and the startup-init cutoff are deliberately NOT
	// cleared here. They are cleared by the next set's initial staging call
	// instead — see SetMocksWithWindow's isInitialStaging branch.
	//
	// Clearing them here left the manager half torn down for the whole gap
	// between this reset and that staging call: the bits already said "nothing
	// has fired" while the trees still held the PREVIOUS set's mocks, so a
	// query arriving in the gap was routed to the startup engine and answered
	// out of the previous set's startup tier. That gap is real whenever the
	// application survives the test-set boundary (--keep-app-alive, compose
	// reuse). Clearing the trees here instead is not the answer either: that
	// serves an empty pool to a parser racing the reset, and a hard miss
	// against a live app is what crash-loops it.
	//
	// Deferring makes the two flip TOGETHER. Through the gap the manager is
	// consistently the previous set — previous bits, previous trees — and
	// staging then replaces both. The single caller (Proxy.Mock) always
	// follows this reset with a BaseTime staging call, so the deferral cannot
	// strand the bits.
}

// runIdleSweeper is the background loop that calls SweepIdleConnections
// every connectionSweepInterval. Terminates when sweeperStop is
// closed (by Close()).
func (m *MockManager) runIdleSweeper() {
	ticker := time.NewTicker(connectionSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-m.sweeperStop:
			return
		case <-ticker.C:
			n := m.SweepIdleConnections()
			if n > 0 && m.logger != nil {
				m.logger.Debug("reclaimed idle connection-scoped mock pools",
					zap.Int("count", n),
					zap.Duration("idle_retention", connectionIdleRetention()))
			}
		}
	}
}

// connectionSweepInterval is how often runIdleSweeper walks the
// connection map. Cheap (map scan under connMu) so a minute is fine;
// longer intervals mean dead pools sit slightly longer before
// reclamation.
const connectionSweepInterval = 1 * time.Minute

func (m *MockManager) GetStatelessMocks(kind models.Kind, key string) (filtered, unfiltered []*models.Mock) {
	filtered, unfiltered, err := m.GetStatelessMocksWithErr(kind, key)
	if err != nil && m.logger != nil {
		m.logger.Error("stateless mock window lookup failed",
			zap.String("kind", string(kind)),
			zap.String("key", key),
			zap.Error(err))
	}
	return filtered, unfiltered
}

// GetStatelessMocksWithErr returns the filtered and unfiltered stateless mocks
// for (kind, key), propagating any on-disk window admission or off-heap
// streaming error fail-closed instead of silently returning empty slices.
func (m *MockManager) GetStatelessMocksWithErr(kind models.Kind, key string) (filtered, unfiltered []*models.Mock, err error) {
	filtered, unfiltered, err = m.statelessMocksWithErr(kind, key)
	if err != nil {
		return nil, nil, err
	}
	// Under exact serving a mock a parser evicted is gone, as from every
	// other read: until the next begin or end, or for a data-plane recording
	// consumed outside every test, until the next staging.
	if v := m.exactView(); v != nil {
		filtered, unfiltered = v.withLearned(v.unspent(filtered)), v.withLearned(v.unspent(unfiltered))
	} else if m.hasAnyUnscopedSpent() {
		filtered = m.filterUnscopedHidden(filtered)
		unfiltered = m.filterUnscopedHidden(unfiltered)
	}
	return filtered, unfiltered, nil
}

func (m *MockManager) filterUnscopedHidden(in []*models.Mock) []*models.Mock {
	if len(in) == 0 || !m.hidesUnscopedSpent() {
		return in
	}
	out := make([]*models.Mock, 0, len(in))
	for _, mk := range in {
		if mk == nil || !m.isUnscopedSpent(mk.Name) {
			out = append(out, mk)
		}
	}
	return out
}

func (m *MockManager) statelessMocksWithErr(kind models.Kind, key string) (filtered, unfiltered []*models.Mock, err error) {
	if kind == models.DNS {
		key = strings.ToLower(dns.Fqdn(key))
		dnsWinKey := "dns\x00" + key
		var dnsWin *UnfilteredWindow
		if w := m.activeUnfilteredWindow(); w != nil {
			dnsWin = w
			defer w.BeginCall()()
			if err := w.EnsureCohort(m, models.DNS, dnsWinKey); err != nil {
				return nil, nil, err
			}
		}
		var poolWin *ExactPoolWindow
		var poolView *exactView
		if pw := m.ActiveExactPoolWindow(); pw != nil && pw.KindActive(models.DNS) {
			poolWin = pw
			poolView = m.activeReadView()
			defer pw.BeginCall()()
			if err := pw.EnsureCohortIn(m, poolView, models.DNS, dnsWinKey); err != nil {
				return nil, nil, err
			}
		}
		m.treesMu.RLock()
		if km, ok := m.statelessFiltered[kind]; ok {
			if list := km[key]; len(list) > 0 {
				filtered = append([]*models.Mock(nil), list...)
			}
		}
		if km, ok := m.statelessUnfiltered[kind]; ok {
			if list := km[key]; len(list) > 0 {
				unfiltered = append([]*models.Mock(nil), list...)
			}
		}
		m.treesMu.RUnlock()
		if dnsWin != nil && dnsWin.HasDeferredGiantCohort(models.DNS, dnsWinKey) {
			var offDNS []*models.Mock
			seenQtypes := make(map[uint16]int)
			if err := dnsWin.StreamOffHeapCohort(m, models.DNS, []string{dnsWinKey}, 512, func(chunk []*models.Mock) bool {
				chunk = m.FilterWindowChunk(chunk)
				for _, mk := range chunk {
					if mk == nil || mk.Spec.DNSReq == nil {
						continue
					}
					// Keep up to 16 canonical visible answers per qtype (A, AAAA, SRV, ...)
					// so a giant cohort of A records never truncates an off-heap AAAA record.
					if seenQtypes[mk.Spec.DNSReq.Qtype] < 16 {
						seenQtypes[mk.Spec.DNSReq.Qtype]++
						offDNS = append(offDNS, mk)
					}
				}
				return true
			}); err != nil {
				return nil, nil, err
			}
			if len(offDNS) > 0 {
				unfiltered = mergeCanonicalMocks(unfiltered, offDNS)
			}
		}
		if poolWin != nil && poolWin.HasDeferredGiantCohortIn(poolView, models.DNS, dnsWinKey) {
			var offDNS []*models.Mock
			seenQtypes := make(map[uint16]int)
			if err := poolWin.StreamOffHeapCohortIn(m, poolView, models.DNS, []string{dnsWinKey}, 512, func(chunk []*models.Mock) bool {
				chunk = m.filterWindowChunkIn(poolView, chunk)
				for _, mk := range chunk {
					if mk == nil || mk.Spec.DNSReq == nil {
						continue
					}
					if seenQtypes[mk.Spec.DNSReq.Qtype] < 16 {
						seenQtypes[mk.Spec.DNSReq.Qtype]++
						offDNS = append(offDNS, mk)
					}
				}
				return true
			}); err != nil {
				return nil, nil, err
			}
			if len(offDNS) > 0 {
				unfiltered = mergeCanonicalMocks(unfiltered, offDNS)
			}
		}
		return filtered, unfiltered, nil
	}
	m.treesMu.RLock()
	flt := m.filteredByKind[kind]
	unf := m.unfilteredByKind[kind]
	m.treesMu.RUnlock()
	if flt != nil {
		flt.rangeValues(func(v interface{}) bool {
			if mk, ok := v.(*models.Mock); ok && mk != nil && mk.Name == key {
				filtered = append(filtered, mk)
			}
			return true
		})
	}
	if unf != nil {
		unf.rangeValues(func(v interface{}) bool {
			if mk, ok := v.(*models.Mock); ok && mk != nil && mk.Name == key {
				unfiltered = append(unfiltered, mk)
			}
			return true
		})
	}
	return filtered, unfiltered, nil
}

// ---------- revision helpers ----------

func (m *MockManager) Revision() uint64 {
	return atomic.LoadUint64(&m.rev)
}

func (m *MockManager) bumpRevisionAll() {
	atomic.AddUint64(&m.stored, 1)
	m.bumpViewAll()
}

// bumpViewAll is bumpRevisionAll for an exact view's install: the stored
// generation does not move, since what the trees hold did not change.
func (m *MockManager) bumpViewAll() {
	atomic.AddUint64(&m.staged, 1)
	atomic.AddUint64(&m.rev, 1)
}

func (m *MockManager) clearUnscopedSpent() {
	m.exact.unscopedSpentMu.Lock()
	m.exact.unscopedSpent = nil
	m.exact.unscopedSpentN.Store(0)
	m.exact.unscopedKeptUsed = nil
	m.exact.unscopedKeptSeq = 0
	m.exact.unscopedKeptUsedN.Store(0)
	m.exact.unscopedSpentMu.Unlock()
}

func (m *MockManager) markUnscopedKeptUsed(name string) {
	if name == "" {
		return
	}
	m.exact.unscopedSpentMu.Lock()
	if m.exact.unscopedKeptUsed == nil {
		m.exact.unscopedKeptUsed = make(map[string]uint64)
	}
	m.exact.unscopedKeptSeq++
	m.exact.unscopedKeptUsed[name] = m.exact.unscopedKeptSeq
	m.exact.unscopedKeptUsedN.Store(int64(len(m.exact.unscopedKeptUsed)))
	m.exact.unscopedSpentMu.Unlock()
}

func (m *MockManager) hasAnyUnscopedSpent() bool {
	return m.exact.unscopedSpentN.Load() > 0
}

func (m *MockManager) isUnscopedSpent(name string) bool {
	if name == "" || m.exact.unscopedSpentN.Load() == 0 {
		return false
	}
	m.exact.unscopedSpentMu.RLock()
	_, spent := m.exact.unscopedSpent[name]
	m.exact.unscopedSpentMu.RUnlock()
	return spent
}

func (m *MockManager) markUnscopedSpent(name string) (already bool) {
	if name == "" {
		return false
	}
	m.exact.unscopedSpentMu.Lock()
	if _, exists := m.exact.unscopedSpent[name]; exists {
		m.exact.unscopedSpentMu.Unlock()
		return true
	}
	if m.exact.unscopedSpent == nil {
		m.exact.unscopedSpent = make(map[string]struct{})
	}
	m.exact.unscopedSpent[name] = struct{}{}
	m.exact.unscopedSpentN.Store(int64(len(m.exact.unscopedSpent)))
	m.exact.unscopedSpentMu.Unlock()
	return false
}

func (m *MockManager) unmarkUnscopedSpent(name string) {
	if name == "" {
		return
	}
	m.exact.unscopedSpentMu.Lock()
	if _, exists := m.exact.unscopedSpent[name]; exists {
		delete(m.exact.unscopedSpent, name)
		m.exact.unscopedSpentN.Store(int64(len(m.exact.unscopedSpent)))
	}
	m.exact.unscopedSpentMu.Unlock()
}

// unmarkUnscopedStartup clears a restored startup-band recording from both
// unscopedSpent and unscopedKeptUsed at a test staging boundary so it is
// available afresh for the next test and later gaps (matching the released version).
func (m *MockManager) unmarkUnscopedStartup(name string) {
	if name == "" {
		return
	}
	m.exact.unscopedSpentMu.Lock()
	if _, exists := m.exact.unscopedSpent[name]; exists {
		delete(m.exact.unscopedSpent, name)
		m.exact.unscopedSpentN.Store(int64(len(m.exact.unscopedSpent)))
	}
	if _, exists := m.exact.unscopedKeptUsed[name]; exists {
		delete(m.exact.unscopedKeptUsed, name)
		m.exact.unscopedKeptUsedN.Store(int64(len(m.exact.unscopedKeptUsed)))
	}
	m.exact.unscopedSpentMu.Unlock()
}

// restoreStartupUnscopedLocked unmarks reusable startup-band recordings from
// unscopedSpent and unscopedKeptUsed at non-initial test stagings. It runs in
// O(spent) when the startup tree is retained in place and skips carry-over,
// message-delivery, and boot-consumed single-consume recordings. Caller holds
// swapMu.
func (m *MockManager) restoreStartupUnscopedLocked(startupEntries []startupEntry, cutoff time.Time) {
	if m.exact.unscopedSpentN.Load() == 0 && m.exact.unscopedKeptUsedN.Load() == 0 {
		return
	}
	for _, se := range startupEntries {
		if se.mk != nil && se.mk.Name != "" && !isBootSingleConsume(se.mk) && !models.IsMessageDelivery(se.mk) && !m.bootConsumed(se.mk) {
			m.unmarkUnscopedStartup(se.mk.Name)
		}
	}
	if m.exact.unscopedSpentN.Load() == 0 && m.exact.unscopedKeptUsedN.Load() == 0 {
		return
	}
	var startupNames map[string]struct{}
	if sn := m.startupNames.Load(); sn != nil {
		startupNames = *sn
	}
	if cutoff.IsZero() && len(startupNames) == 0 {
		return
	}
	m.exact.unscopedSpentMu.RLock()
	var names []string
	for name := range m.exact.unscopedSpent {
		names = append(names, name)
	}
	for name := range m.exact.unscopedKeptUsed {
		if _, dup := m.exact.unscopedSpent[name]; !dup {
			names = append(names, name)
		}
	}
	m.exact.unscopedSpentMu.RUnlock()
	if len(names) == 0 {
		return
	}
	m.treesMu.RLock()
	stTree := m.startup
	unfByName := m.unfilteredByName
	m.treesMu.RUnlock()
	for _, name := range names {
		var mk *models.Mock
		if stTree != nil {
			mk = stTree.findByName(name)
		}
		if mk == nil && unfByName != nil {
			if ne, ok := unfByName[name]; ok {
				mk = ne.mk
			}
		}
		if mk == nil {
			continue
		}
		if isBootSingleConsume(mk) || models.IsMessageDelivery(mk) || m.bootConsumed(mk) {
			continue
		}
		if isStartupBandMock(mk, cutoff, startupNames, false) {
			m.unmarkUnscopedStartup(name)
		}
	}
}

func (m *MockManager) hidesUnscopedSpent() bool {
	return m.exact.unscopedSpentN.Load() > 0 && m.exactView() == nil && m.isOutsideTestUnscoped(false)
}

func (m *MockManager) unscopedHidden(mk *models.Mock) bool {
	if mk == nil || mk.Name == "" || !m.hidesUnscopedSpent() {
		return false
	}
	return m.isUnscopedSpent(mk.Name)
}

func (m *MockManager) bumpOutsidePoolRevision() {
	atomic.AddUint64(&m.outsidePoolRev, 1)
}

func (m *MockManager) bumpOutsidePoolRevisionKind(kind models.Kind) {
	if kind == "" {
		m.bumpOutsidePoolRevision()
		return
	}
	m.revMu.Lock()
	if m.outsidePoolRevByKind == nil {
		m.outsidePoolRevByKind = make(map[models.Kind]*uint64)
	}
	ptr := m.outsidePoolRevByKind[kind]
	if ptr == nil {
		ptr = new(uint64)
		m.outsidePoolRevByKind[kind] = ptr
	}
	m.revMu.Unlock()
	atomic.AddUint64(ptr, 1)
}

// bumpOutsidePoolAdmitKind advances OutsidePoolRevision for kind when an
// already-served off-heap giant recording is admitted into the resident tree,
// while recording the admit bump separately so OutsidePoolStructuralRevision
// stays invariant across off-heap serves and still advances on every restage,
// restore, view transition, or phase flip.
func (m *MockManager) bumpOutsidePoolAdmitKind(kind models.Kind) {
	if kind == "" {
		m.bumpOutsidePoolRevision()
		return
	}
	m.revMu.Lock()
	if m.outsidePoolRevByKind == nil {
		m.outsidePoolRevByKind = make(map[models.Kind]*uint64)
	}
	rptr := m.outsidePoolRevByKind[kind]
	if rptr == nil {
		rptr = new(uint64)
		m.outsidePoolRevByKind[kind] = rptr
	}
	if m.outsidePoolAdmitByKind == nil {
		m.outsidePoolAdmitByKind = make(map[models.Kind]*uint64)
	}
	aptr := m.outsidePoolAdmitByKind[kind]
	if aptr == nil {
		aptr = new(uint64)
		m.outsidePoolAdmitByKind[kind] = aptr
	}
	// Increment admit first (or both under revMu) so structural rev =
	// (base + rev - admit) never observes a transient +1 bump during admit.
	atomic.AddUint64(aptr, 1)
	atomic.AddUint64(rptr, 1)
	m.revMu.Unlock()
}

// OutsidePoolStructuralRevision implements integrations.OutsidePoolStructuralRevisionReader:
// identical to OutsidePoolRevision except off-heap AdmitServedMock promotions
// do not invalidate giant off-heap chunk caches.
func (m *MockManager) OutsidePoolStructuralRevision(kind models.Kind) uint64 {
	if m.outsidePoolSwapping.Load() > 0 || m.outsidePoolStaging.Load() > 0 {
		return integrations.RestagedGeneration
	}
	base := atomic.LoadUint64(&m.outsidePoolRev) + 1
	if kind == "" {
		m.revMu.RLock()
		var sum, admits uint64
		for _, ptr := range m.outsidePoolRevByKind {
			sum += atomic.LoadUint64(ptr)
		}
		for _, ptr := range m.outsidePoolAdmitByKind {
			admits += atomic.LoadUint64(ptr)
		}
		m.revMu.RUnlock()
		if sum >= admits {
			return base + (sum - admits)
		}
		return base
	}
	m.revMu.RLock()
	rptr := m.outsidePoolRevByKind[kind]
	aptr := m.outsidePoolAdmitByKind[kind]
	var rval, aval uint64
	if rptr != nil {
		rval = atomic.LoadUint64(rptr)
	}
	if aptr != nil {
		aval = atomic.LoadUint64(aptr)
	}
	m.revMu.RUnlock()
	if rval >= aval {
		return base + (rval - aval)
	}
	return base
}

var _ integrations.OutsidePoolStructuralRevisionReader = (*MockManager)(nil)

func (m *MockManager) StructuralStagingGeneration() uint64 { return m.stagingEpoch.Load() }

// OutsidePoolRevision implements integrations.OutsidePoolRevisionReader:
// returns a monotonic non-zero revision for kind that advances when
// recordings of kind (or all kinds) are staged/added, restored, an
// outside-test view phase changes, or an app-start recording is first kept
// so concurrent callers re-order it behind unused equal start recordings.
func (m *MockManager) OutsidePoolRevision(kind models.Kind) uint64 {
	if m.outsidePoolSwapping.Load() > 0 || m.outsidePoolStaging.Load() > 0 {
		return integrations.RestagedGeneration
	}
	base := atomic.LoadUint64(&m.outsidePoolRev) + 1
	if kind == "" {
		m.revMu.RLock()
		var sum uint64
		for _, ptr := range m.outsidePoolRevByKind {
			sum += atomic.LoadUint64(ptr)
		}
		m.revMu.RUnlock()
		return base + sum
	}
	m.revMu.RLock()
	ptr := m.outsidePoolRevByKind[kind]
	m.revMu.RUnlock()
	if ptr == nil {
		return base
	}
	return base + atomic.LoadUint64(ptr)
}

var _ integrations.OutsidePoolRevisionReader = (*MockManager)(nil)

func (m *MockManager) RevisionByKind(kind models.Kind) uint64 {
	if m.outsidePoolSwapping.Load() > 0 {
		return integrations.RestagedGeneration
	}
	if v := m.exact.view.Load(); v != nil && !v.preSend.Load() && v.isBeforeReqSent(time.Now()) {
		return v.preSendGen
	}
	m.revMu.RLock()
	ptr := m.revByKind[kind]
	m.revMu.RUnlock()
	if ptr == nil {
		return 0
	}
	return atomic.LoadUint64(ptr)
}

// SessionRevisionByKind returns a monotonic generation for kind's unfiltered
// (session) tier ONLY. It advances when the unfiltered pool for kind is
// replaced, when an unfiltered mock of kind is updated/deleted/restored, or
// when UnfilteredWindow admits/evicts >=1 mock of kind. It NEVER advances on
// per-test filtered staging (when unfiltered is retained), per-test consumes
// (bumpConsumed), exact reusable curated-background hits (noteExactReusableUsed),
// or cache-hit EnsureWindowCohort calls.
func (m *MockManager) SessionRevisionByKind(kind models.Kind) uint64 {
	m.revMu.RLock()
	ptr := m.sessionRevByKind[kind]
	m.revMu.RUnlock()
	if ptr == nil {
		return 0
	}
	return atomic.LoadUint64(ptr)
}

func (m *MockManager) bumpSessionKind(kind models.Kind) {
	m.revMu.Lock()
	if m.sessionRevByKind == nil {
		m.sessionRevByKind = make(map[models.Kind]*uint64)
	}
	ptr := m.sessionRevByKind[kind]
	if ptr == nil {
		ptr = new(uint64)
		m.sessionRevByKind[kind] = ptr
	}
	m.revMu.Unlock()
	atomic.AddUint64(ptr, 1)
}

// bumpSessionCleanUpdateKind advances SessionRevisionByKind for an in-place
// keeping-door UpdateUnFilteredMock (same kind, same mock name, no promotion
// or deletion) while keeping SessionStructuralRevisionByKind invariant so
// concurrent callers sharing a uniform session bucket do not wipe and rebuild
// their cache on every serve.
func (m *MockManager) bumpSessionCleanUpdateKind(kind models.Kind) {
	m.revMu.Lock()
	if m.sessionRevByKind == nil {
		m.sessionRevByKind = make(map[models.Kind]*uint64)
	}
	rptr := m.sessionRevByKind[kind]
	if rptr == nil {
		rptr = new(uint64)
		m.sessionRevByKind[kind] = rptr
	}
	if m.sessionCleanByKind == nil {
		m.sessionCleanByKind = make(map[models.Kind]*uint64)
	}
	cptr := m.sessionCleanByKind[kind]
	if cptr == nil {
		cptr = new(uint64)
		m.sessionCleanByKind[kind] = cptr
	}
	atomic.AddUint64(cptr, 1)
	atomic.AddUint64(rptr, 1)
	m.revMu.Unlock()
}

// SessionStructuralRevisionByKind returns SessionRevisionByKind less clean
// in-place keeping-door UpdateUnFilteredMock SortOrder bumps, so structural
// changes (restage, delete, promote, admit, kind move, restore) still advance
// immediately while concurrent in-place session serves stay cache-resident.
func (m *MockManager) SessionStructuralRevisionByKind(kind models.Kind) uint64 {
	m.revMu.RLock()
	rptr := m.sessionRevByKind[kind]
	cptr := m.sessionCleanByKind[kind]
	var rval, cval uint64
	if rptr != nil {
		rval = atomic.LoadUint64(rptr)
	}
	if cptr != nil {
		cval = atomic.LoadUint64(cptr)
	}
	m.revMu.RUnlock()
	if rval >= cval {
		return rval - cval
	}
	return 0
}

func (m *MockManager) bumpRevisionKind(kind models.Kind) {
	_, _, stored := m.kindRevisions(kind)
	atomic.AddUint64(stored, 1)
	m.bumpViewKind(kind)
}

// bumpViewKind is bumpRevisionKind for an exact view's install (bumpViewAll).
func (m *MockManager) bumpViewKind(kind models.Kind) {
	rev, staged, _ := m.kindRevisions(kind)
	atomic.AddUint64(staged, 1)
	atomic.AddUint64(rev, 1)
}

// bumpExistingViewKinds advances every initialized per-kind view and staged
// revision counter under revMu.RLock without taking treesMu, matching
// bumpOutsidePoolRevision's lock order during view/pre-send swaps.
func (m *MockManager) bumpExistingViewKinds() {
	m.revMu.RLock()
	for _, ptr := range m.revByKind {
		atomic.AddUint64(ptr, 1)
	}
	for _, ptr := range m.stagedByKind {
		atomic.AddUint64(ptr, 1)
	}
	m.revMu.RUnlock()
}

// kindRevisions returns kind's revision, staging generation and stored
// generation counters, made on first use. The pointers stay valid after the
// lock is let go: the counters move by atomics.
func (m *MockManager) kindRevisions(kind models.Kind) (rev, staged, stored *uint64) {
	m.revMu.Lock()
	defer m.revMu.Unlock()
	if m.revByKind == nil {
		m.revByKind = make(map[models.Kind]*uint64)
	}
	if m.stagedByKind == nil {
		m.stagedByKind = make(map[models.Kind]*uint64)
	}
	if m.storedByKind == nil {
		m.storedByKind = make(map[models.Kind]*uint64)
	}
	rev, staged, stored = m.revByKind[kind], m.stagedByKind[kind], m.storedByKind[kind]
	if rev == nil {
		rev = new(uint64)
		m.revByKind[kind] = rev
	}
	if staged == nil {
		staged = new(uint64)
		m.stagedByKind[kind] = staged
	}
	if stored == nil {
		stored = new(uint64)
		m.storedByKind[kind] = stored
	}
	return rev, staged, stored
}

// bumpGapOrder moves the revisions and the staging generations, every
// kind's and kind's, for a call between tests that first consumed one of the
// worker scope's recordings of kind in the staging (consumeBetween): it
// spends nothing, but the reads between tests hand it out after the rest
// from now on (gapOrder), so an index built once per generation is built
// again. It moves at most once per worker recording in a staging.
func (m *MockManager) bumpGapOrder(kind models.Kind) {
	atomic.AddUint64(&m.staged, 1)
	atomic.AddUint64(&m.rev, 1)
	m.bumpViewKind(kind)
}

// bumpWindowOrder moves the revisions, staging generations, and stored
// generations for kind when a recording is first added to
// outsideState.windowUsed (or when a cursor-continuation recording advances
// its page order), keeping SharedMocks and read-order indexes in sync without
// bumping on repeated non-cursor uses or HTTP background-pool reads.
func (m *MockManager) bumpWindowOrder(kind models.Kind) {
	atomic.AddUint64(&m.staged, 1)
	atomic.AddUint64(&m.stored, 1)
	atomic.AddUint64(&m.rev, 1)
	if kind == "" {
		return
	}
	rev, staged, stored := m.kindRevisions(kind)
	atomic.AddUint64(rev, 1)
	atomic.AddUint64(staged, 1)
	atomic.AddUint64(stored, 1)
}

// bumpConsumed moves the revisions for a consume or a spend under exact
// serving of a mock of kind: Revision and RevisionByKind move, so a parser
// that keys what it read on them reads again, as before; the staging
// generations do not, since what every read gives changes then only by the
// mock MockSpent now reports.
func (m *MockManager) bumpConsumed(kind models.Kind) {
	rev, _, _ := m.kindRevisions(kind)
	atomic.AddUint64(rev, 1)
	atomic.AddUint64(&m.rev, 1)
}

// StagingGeneration is Revision less the moves a consume under exact serving
// makes. It moves when the staged set changes (a staging, a store into a
// tree, a delete; outside exact serving a consume deletes the mock from its
// tree, so it moves then too) and when exact serving installs a view (a test
// opens or ends, a key restarts), and when a call between tests first
// consumes one of the worker scope's recordings in the staging, which moves
// it after the rest in the reads between tests (gapOrder, bumpGapOrder);
// never otherwise when a parser consumes or spends a mock the view in force
// shows. So what a read gives (GetPerTestMocksInWindow,
// GetSessionMocks, GetUnFilteredMocks, GetStartupMocks, ...) while one
// generation holds is what it gave when the generation began, less the mocks
// MockSpent reports: a parser can build its index once per generation and
// skip at lookup what MockSpent reports, rather than build it again on each
// consume as Revision has it do (integrations.StagingGenerations).
func (m *MockManager) StagingGeneration() uint64 {
	return atomic.LoadUint64(&m.staged)
}

// StagingGenerationByKind is StagingGeneration for the reads of kind's mocks:
// RevisionByKind less the moves a consume under exact serving makes.
func (m *MockManager) StagingGenerationByKind(kind models.Kind) uint64 {
	m.revMu.RLock()
	ptr := m.stagedByKind[kind]
	m.revMu.RUnlock()
	if ptr == nil {
		return 0
	}
	return atomic.LoadUint64(ptr)
}

// MockSpent reports whether the staged mock named name has answered in a way
// that drops it from the reads while the view in force holds: under exact
// serving, an open test's own recording (or a pool view's ahead) consumed, or
// another test took (a shared recording), a staged mock spent through a
// delete door in the view, a data-plane recording consumed outside every test
// in the staging. Those are the only changes a consume or a spend makes to
// what the reads give, and none of them moves StagingGeneration. False with
// no view in force: outside exact serving a consume deletes the mock from its
// tree, which moves the staging generations.
func (m *MockManager) MockSpent(name string) bool {
	v := m.activeReadView()
	if v == nil {
		if name != "" && m.isOutsideTestUnscoped(false) {
			return m.isUnscopedSpent(name)
		}
		return false
	}
	return v.spentNow(name)
}

// ensureKindTrees returns per-kind trees, creating them if missing.
// It is safe for concurrent use.
func (m *MockManager) ensureKindTrees(kind models.Kind) (f *TreeDb, u *TreeDb) {
	// Fast path: read lock
	m.treesMu.RLock()
	f = m.filteredByKind[kind]
	u = m.unfilteredByKind[kind]
	m.treesMu.RUnlock()
	if f != nil && u != nil {
		return f, u
	}

	// Slow path: upgrade to write lock and double-check
	m.treesMu.Lock()
	if f = m.filteredByKind[kind]; f == nil {
		f = newTreeDbUnindexed(customComparator)
		m.filteredByKind[kind] = f
	}
	if u = m.unfilteredByKind[kind]; u == nil {
		u = newTreeDbUnindexed(customComparator)
		m.unfilteredByKind[kind] = u
	}
	m.treesMu.Unlock()
	return f, u
}

// ---------- getters ----------

func (m *MockManager) GetFilteredMocks() ([]*models.Mock, error) {
	return m.getFilteredMocksIn(m.activeReadView())
}

// getFilteredMocksIn is GetFilteredMocks read in v: the view in force, or the view a call held to
// its mark was read in (heldScope.readView); nil with exact serving off.
func (m *MockManager) getFilteredMocksIn(v *exactView) ([]*models.Mock, error) {
	m.noteBareStartRead(v)
	m.treesMu.RLock()
	tree := m.filtered
	m.treesMu.RUnlock()
	if v != nil {
		return m.exactPerTestTreeIn(v, "", tree, ""), nil
	}
	results := make([]*models.Mock, 0, 64)
	hideUnscoped := m.hidesUnscopedSpent()
	tree.rangeValues(func(v interface{}) bool {
		if mock, ok := v.(*models.Mock); ok && mock != nil && (!hideUnscoped || !m.isUnscopedSpent(mock.Name)) {
			results = append(results, mock)
		}
		return true
	})
	return results, nil
}

// SetCurrentTestWindow records the outer test's req/res timestamps so that
// GetFilteredMocksInWindow can enforce Option-1 strict containment. Pass
// zero values to clear the window (e.g., between test sets).
//
// Also resets the per-test droppedOutOfWindow counter so a new test starts
// with a fresh "this test dropped N" tally.
//
// Locking: windowMu serializes the window write, atomic.StoreUint64 is
// lock-free for the counter reset. No swapMu is needed here — window
// consistency with the mock pool is only promised by SetMocksWithWindow.
// A reader using GetFilteredMocksInWindow around a concurrent
// SetCurrentTestWindow may see the new window against the old pool, but
// that is a per-field update, not a pool replacement.
func (m *MockManager) SetCurrentTestWindow(start, end time.Time) {
	m.windowMu.Lock()
	m.windowStart = start
	m.windowEnd = end
	m.scopeOpen = false
	resetFirst := start.IsZero() && end.IsZero()
	if resetFirst {
		m.testFiredAtomic.Store(false)
	}
	m.noteWindowStartLocked(start)
	active := m.windowActiveLocked()
	firstFired := m.testFiredThisSet || m.scopeFiredThisSet || active
	m.setLearnWindowState(active, firstFired, resetFirst)
	m.windowMu.Unlock()
	m.exact.piiMaskedServed.Store(false)
	m.exact.deliveredFakes.Store(nil)
	if !start.IsZero() && !start.Equal(models.BaseTime) {
		m.bootPhase.Store(false)
		m.appStartBgIdx.Store(nil)
	}
	atomic.StoreUint64(&m.droppedOutOfWindow, 0)
	m.signalWindowChange()
}

// InTestWindow reports whether a mock recorded at t was recorded inside the
// window of the test the replay runs now (integrations.TestWindows).
func (m *MockManager) InTestWindow(t time.Time) bool {
	m.windowMu.RLock()
	defer m.windowMu.RUnlock()
	if m.windowStart.IsZero() || m.windowEnd.IsZero() || t.IsZero() {
		return false
	}
	return !t.Before(m.windowStart) && !t.After(m.windowEnd)
}

// InFlightFrom is, for the test window that starts at start, the exclusive
// start of the gap before it (models.WindowSchedule.GapBefore): the agent
// loads, beside the window's own mocks, those sent in that gap and answered at
// or after start, which were in flight when the test began. ok is false when
// the replay seeded no windows, for the first test, or with no gap.
func (m *MockManager) InFlightFrom(start time.Time) (from time.Time, ok bool) {
	return m.testWindows.Load().GapBefore(start)
}

// InRecordedTestWindow reports whether a mock recorded at t was recorded
// inside the window of some recorded test of the set (SeedRecordedWindows);
// known is false when the replay seeded none (integrations.TestWindows).
func (m *MockManager) InRecordedTestWindow(t time.Time) (inside, known bool) {
	s := m.testWindows.Load()
	if s.Len() == 0 || t.IsZero() {
		return false, false
	}
	return s.Contains(t), true
}

// RecordedWindowIndex is the index of the last recorded test window
// (SeedRecordedWindows) that starts at or before t, -1 before the first or
// for a zero t; known is false when the replay seeded none
// (integrations.RecordedWindowIndex).
func (m *MockManager) RecordedWindowIndex(t time.Time) (index int, known bool) {
	s := m.testWindows.Load()
	if s.Len() == 0 {
		return -1, false
	}
	return s.CurrentIndex(t), true
}

// OwnerTestWindow returns the recorded test window that owns t
// (models.WindowSchedule.OwnerOf with models.MockWindowEdgeSkew), whether t
// lies inside that window, and whether an owner exists
// (integrations.WindowOwnership).
func (m *MockManager) OwnerTestWindow(t time.Time) (owner models.TestWindow, inside, owned bool) {
	s := m.testWindows.Load()
	if s.Len() == 0 || t.IsZero() {
		return models.TestWindow{}, false, false
	}
	idx, in, ok := s.OwnerOf(t, models.MockWindowEdgeSkew)
	if !ok {
		return models.TestWindow{}, false, false
	}
	return s.Window(idx), in, true
}

// OwnerTestWindowSpan returns the smallest recorded test window containing the
// interval [start, end] (models.WindowSchedule.OwnerOfSpan;
// integrations.WindowOwnership).
func (m *MockManager) OwnerTestWindowSpan(start, end time.Time) (owner models.TestWindow, owned bool) {
	s := m.testWindows.Load()
	if s.Len() == 0 || start.IsZero() {
		return models.TestWindow{}, false
	}
	idx, ok := s.OwnerOfSpan(start, end)
	if !ok {
		return models.TestWindow{}, false
	}
	return s.Window(idx), true
}

// SameRecordedTestWindow reports whether a and b were recorded inside one
// recorded test's window; known is false when the replay seeded none.
func (m *MockManager) SameRecordedTestWindow(a, b time.Time) (same, known bool) {
	s := m.testWindows.Load()
	if s.Len() == 0 || a.IsZero() || b.IsZero() {
		return false, false
	}
	i := s.IndexOf(a)
	return i >= 0 && i == s.IndexOf(b), true
}

// IsTestWindowActive reports whether a non-zero test window is currently
// set on this MockManager (via SetCurrentTestWindow or SetMocksWithWindow).
// Parsers that split mocks into per-test and session tiers use this as
// the authoritative signal for which tier a live query should be routed
// to: a true result means the runner is inside a test-body window, a
// false result means session/connection-scoped traffic (startup, idle
// gap between tests, post-last-test teardown).
//
// Concurrency: acquires windowMu for read only. A racy observation is
// tolerable — callers that need strict window/pool atomicity go
// through GetPerTestMocksInWindow (which snapshots both under swapMu).
//
// A test of keploy mock replay begun without a worker pid (SetScopeMocks) is
// an active window too, one with no recorded-time bounds.
func (m *MockManager) IsTestWindowActive() bool {
	if v := m.activeReadView(); v != nil {
		return v.test != ""
	}
	m.windowMu.RLock()
	defer m.windowMu.RUnlock()
	return m.windowActiveLocked()
}

// windowActiveLocked is IsTestWindowActive with windowMu held.
func (m *MockManager) windowActiveLocked() bool {
	return m.scopeOpen || (!m.windowStart.IsZero() && !m.windowEnd.IsZero())
}

// GetFilteredMocksInWindow returns non-config filtered mocks placed inside the
// current test window (models.PlaceOf): their recorded REQUEST timestamp, or
// their answer's for a mock placed at its answer (a consumer's long poll).
// Other response timestamps may legitimately straggle outside the window
// (downstream async completion) and are not used for window containment —
// only mocks whose response timestamp is EARLIER than their request
// timestamp are dropped as a sanity check on inconsistent recordings.
//
// Also kept: a per-test mock in flight when the window's test began
// (models.InFlightEligible), sent in the gap before the window
// (models.WindowSchedule.GapBefore) and answered at or after its start. The
// staging filed it in this window's tier (setMocksWithWindowLocked), and it is
// this test's.
//
// Consumers: this method is a PUBLIC extension point on the MockMemDb
// interface consumed by OUT-OF-REPO protocol parsers (keploy/integrations,
// keploy/enterprise). Those parsers call it when strict-window matching is
// enabled to reject cross-test mock bleed at read time. There are no
// in-repo callers by design: the keploy-core agent only plumbs the window
// via SetMocksWithWindow/SetCurrentTestWindow; the parser that owns the
// replayed connection does the read-time filtering. Grepping only this
// repo will show it unused; that does not mean it is dead code.
//
// If no window is set (zero values), behaves exactly like GetFilteredMocks.
//
// Mocks lacking either timestamp are kept (defensive: legacy/incomplete
// recordings should not silently disappear; the agent-level pre-filter
// already routes them to the filtered tree).
//
// Atomicity: takes swapMu.RLock() while sampling both the mock pool and
// the window so a concurrent SetMocksWithWindow cannot expose a torn
// (newMocks, oldWindow) view. The mock-list iteration runs OUTSIDE the
// lock — we own a slice snapshot at that point.
//
// Logging: emits ONE summary debug log per call (count of dropped + count
// of timestamp-missing mocks) rather than one log per mock, to avoid
// flooding the hot path. Set zap level to Debug to see the summary.
//
// Drop count is exposed via DroppedOutOfWindow() for observability.
func (m *MockManager) GetFilteredMocksInWindow() ([]*models.Mock, error) {
	return m.getFilteredMocksInWindowIn(m.activeReadView())
}

// getFilteredMocksInWindowIn is GetFilteredMocksInWindow read in v: the view in force, or the view a call held to
// its mark was read in (heldScope.readView); nil with exact serving off.
func (m *MockManager) getFilteredMocksInWindowIn(v *exactView) ([]*models.Mock, error) {
	mocks, _, _, err := m.getFilteredMocksInWindowAt(v)
	return mocks, err
}

// GetPerTestMocksWithRewinds is GetPerTestMocksInWindow read with
// WindowRewinds in one snapshot (integrations.WindowRewindCounter): the tree,
// the window and the rewind count are taken under the one swapMu and windowMu
// hold the per-test read takes them in, so the three are one window change's.
func (m *MockManager) GetPerTestMocksWithRewinds() ([]*models.Mock, uint64, time.Time, error) {
	v := m.exactView()
	mocks, rewinds, start, err := m.getFilteredMocksInWindowAt(v)
	if v != nil {
		// What CurrentTestWindow reads under exact serving.
		start = time.Time{}
	}
	return mocks, rewinds, start, err
}

// getFilteredMocksInWindowAt is getFilteredMocksInWindowIn, also returning
// the rewind count and the window start it was read in.
func (m *MockManager) getFilteredMocksInWindowAt(v *exactView) ([]*models.Mock, uint64, time.Time, error) {
	// Atomicity contract: snapshot the per-test tree POINTER and the
	// window together under swapMu.RLock so SetMocksWithWindow can't
	// interleave a (tree, window) swap between our two reads. Once
	// both snapshots are in hand, release swapMu and let tree
	// iteration run unlocked — otherwise a long walk over a large
	// pool would block SetMocksWithWindow writers for its duration.
	// The rewind count moves with the window, under windowMu.
	m.swapMu.RLock()
	m.treesMu.RLock()
	tree := m.filtered
	m.treesMu.RUnlock()
	m.windowMu.RLock()
	start, end, rewinds := m.windowStart, m.windowEnd, m.rewinds
	m.windowMu.RUnlock()
	m.swapMu.RUnlock()

	// Under exact serving the test's mapping decides, not a recorded time,
	// over what the view shows of the tier (shownOf).
	if v != nil {
		return m.exactPerTestTreeIn(v, "", tree, ""), rewinds, start, nil
	}
	all := make([]*models.Mock, 0, 64)
	hideUnscoped := m.hidesUnscopedSpent()
	tree.rangeValues(func(v interface{}) bool {
		if mock, ok := v.(*models.Mock); ok && mock != nil && (!hideUnscoped || !m.isUnscopedSpent(mock.Name)) {
			all = append(all, mock)
		}
		return true
	})
	if start.IsZero() || end.IsZero() {
		return all, rewinds, start, nil
	}
	out := make([]*models.Mock, 0, len(all))
	var droppedOutOfWindow, droppedInvalidOrder, missingTs uint64
	gapFrom, hasGap := m.testWindows.Load().GapBefore(start)
	for _, mock := range all {
		if mock == nil {
			continue
		}
		req := mock.Spec.ReqTimestampMock
		res := mock.Spec.ResTimestampMock
		if req.IsZero() || res.IsZero() {
			missingTs++
			out = append(out, mock)
			continue
		}
		// Defensive sanity check: a mock whose response-timestamp is
		// BEFORE its request-timestamp is inconsistent (clock skew,
		// serialisation bug, or corrupted recording). Drop it — keeping
		// it would just confuse downstream scoring. Counted separately
		// from the window-containment drops so the per-test counter
		// and debug log can distinguish the two root causes, and said of
		// once for each such mock; never under the proven switch
		// (pkg.LeaveOutAnsweredBeforeAsked).
		if pkg.LeaveOutAnsweredBeforeAsked(m.logger, mock) {
			droppedInvalidOrder++
			continue
		}
		// Containment by place (models.PlaceOf): the request timestamp,
		// or the answer's for a mock placed at its answer. Responses may
		// straggle past the outer test's response timestamp (async
		// completion on downstream calls); that's not a bleed signal. The
		// bleed bug this window protects against manifests as REQUESTS
		// landing outside the window — those are always from a different
		// test.
		switch place := models.PlaceOf(mock); {
		case !place.Before(start) && !place.After(end):
			out = append(out, mock)
		case inFlightAtStart(mock, req, res, gapFrom, start, hasGap):
			// In flight when the window's test began: its own.
			out = append(out, mock)
		case m.isEdgeOwnedByWindow(mock, start, end):
			// Bounded edge skew outside every recorded window, nearest to this window.
			out = append(out, mock)
		default:
			droppedOutOfWindow++
		}
	}
	if droppedOutOfWindow > 0 {
		atomic.AddUint64(&m.droppedOutOfWindow, droppedOutOfWindow)
	}
	if (droppedOutOfWindow > 0 || droppedInvalidOrder > 0 || missingTs > 0) && m.logger != nil {
		m.logger.Debug("window filter summary",
			zap.Uint64("dropped_out_of_window", droppedOutOfWindow),
			zap.Uint64("dropped_invalid_order", droppedInvalidOrder),
			zap.Uint64("kept_missing_timestamps", missingTs),
			zap.Int("kept_total", len(out)),
			zap.Time("windowStart", start),
			zap.Time("windowEnd", end))
	}
	return out, rewinds, start, nil
}

// DroppedOutOfWindow returns the number of mocks that
// GetFilteredMocksInWindow has filtered out since the most recent
// SetMocksWithWindow / SetCurrentTestWindow call — i.e., for the
// CURRENT test. The counter resets at every test boundary.
//
// Useful for surfacing as a metric or in debug dumps when users ask
// "where did my mock go?".
func (m *MockManager) DroppedOutOfWindow() uint64 {
	return atomic.LoadUint64(&m.droppedOutOfWindow)
}

// SetMocksWithWindow atomically replaces the filtered/unfiltered mock
// trees AND updates the active test window. Readers using
// GetFilteredMocksInWindow (which RLocks swapMu) cannot observe a torn
// (newMocks, oldWindow) view; legacy GetFilteredMocks/GetUnFilteredMocks
// callers that don't take swapMu can still see partial swaps but they
// don't depend on window consistency anyway.
//
// Phase 3 specialization: when both start and end are non-zero, the
// per-test (filtered) slice is pre-filtered by request-timestamp
// containment BEFORE the tree is built. The net effect is that the
// tree stored in m.filtered only holds mocks the matcher could
// actually match for THIS test — match time drops from O(log N)
// across the whole session to O(log M) over the per-test slice, and
// the old match-loop filter-and-skip dance inside
// GetFilteredMocksInWindow becomes a no-op fast path. Mocks with a
// missing timestamp are kept defensively (legacy recordings); mocks
// whose response is earlier than request are dropped as a sanity
// check and counted into the per-test drop counter.
//
// Connection-scoped mocks landing in `unfiltered` are additionally
// seeded into their per-connID dedicated trees via AddConnectionMock
// so subsequent GetConnectionMocks lookups take the O(1) path.
//
// Also resets the per-test droppedOutOfWindow counter, and closes the channel
// WindowChanged handed out once the new trees and window are visible.
func (m *MockManager) SetMocksWithWindow(filtered, unfiltered []*models.Mock, start, end time.Time) {
	m.rearmMu.Lock()
	defer m.rearmMu.Unlock()
	m.keepRunOnlyForAnExactStartUp(start)
	m.setMocksWithWindow(filtered, unfiltered, start, end)
	m.placeWindowAt(start)
	m.RegisterRecordedBackgroundMocks(unfiltered)
}

// keepRunOnlyForAnExactStartUp, under the proven switch, decides at a
// staging from models.BaseTime whether the set's start-up binds the run's.
// Without exact serving such a staging arms every test's recordings for the
// start-up (setMocksWithWindowLocked): a start-up call one of them answers
// binds a value of that test's, which cannot be told from the run's, and
// kept as the run's, every later test of the set would read it. The set
// keeps no run's then (variables.Table.KeepNoRun): what its start-up binds
// is the first test's to forget, as before the run's were kept, and the set's
// Mock coming again (NewVariableSet, a re-registration) keeps none either,
// while those trees are staged. Exact serving serves the start-up the set's
// pool alone, what no test owns (ServeExactPool): its staging lets the next
// set keep the run's again (AllowRun). It never turns them on itself: only a
// new set does, whose gen makes every call checked before it stale. Called
// outside the variables' lock (OpenTestWithWindow), which a staging takes
// after it.
func (m *MockManager) keepRunOnlyForAnExactStartUp(start time.Time) {
	if !provenswitch.ExactMatching() || !start.Equal(models.BaseTime) {
		return
	}
	if m.exactView() == nil {
		m.vars.KeepNoRun()
		return
	}
	m.vars.AllowRun()
}

// CanRetainUnfiltered reports whether this manager already holds an intact
// unfiltered tier for the current set that can be retained across per-test
// window updates without reloading or rebuilding the unfiltered trees.
// Entries mutated by UpdateUnFilteredMock during a test are restored in place
// in O(touched) before publishing the next window so every test observes the
// exact freshly-staged unfiltered order and contents.
func (m *MockManager) CanRetainUnfiltered() bool {
	m.swapMu.RLock()
	defer m.swapMu.RUnlock()
	if m.activeUnfilteredWindow() != nil {
		return !m.boundaryPending && m.unfilteredStaged.Load()
	}
	return !m.boundaryPending && m.unfilteredStaged.Load() && !m.unfilteredDeleted.Load()
}

func (m *MockManager) clearStartupRestorable() {
	m.startupRestorableMu.Lock()
	m.startupRestorable = nil
	m.startupRestorableMu.Unlock()
}

// restoreStartupRestorableLocked re-inserts reusable startup mocks removed via
// DeleteStartupMock (usage == models.Updated) during the previous test back
// into m.startup so driver reconnects in the next test can replay bootstrap
// queries. Permanent single-consume deletions (usage == models.Deleted) are
// never placed in startupRestorable and stay removed. Caller holds swapMu.
func (m *MockManager) restoreStartupRestorableLocked() {
	m.startupRestorableMu.Lock()
	entries := m.startupRestorable
	m.startupRestorable = nil
	m.startupRestorableMu.Unlock()
	if len(entries) == 0 {
		return
	}
	m.treesMu.RLock()
	tree := m.startup
	m.treesMu.RUnlock()
	if tree == nil {
		return
	}
	for _, e := range entries {
		if e.tree == tree && e.mock != nil {
			tree.insert(e.key, e.mock)
			if e.mock.Name != "" && !isBootSingleConsume(e.mock) && !models.IsMessageDelivery(e.mock) {
				m.unmarkUnscopedStartup(e.mock.Name)
			}
		}
	}
	m.bumpOutsidePoolRevision()
}

// CanRetainStartup reports whether m already holds the complete startup band
// for firstWindowStart so the caller can skip disk.LoadBefore and retain
// m.startup across per-test windows.
func (m *MockManager) CanRetainStartup(firstWindowStart time.Time, agentOwnsConsumed bool, clientConsumed map[string]models.MockState) bool {
	if firstWindowStart.IsZero() {
		return false
	}
	m.swapMu.RLock()
	defer m.swapMu.RUnlock()
	if m.boundaryPending || !m.startupBandCutoff.Equal(firstWindowStart) {
		return false
	}
	if !agentOwnsConsumed {
		if m.startupDeleted.Load() {
			return false
		}
		if len(clientConsumed) > 0 {
			m.treesMu.RLock()
			tree := m.startup
			keys := m.startupKeys
			shared := m.startupShared.Load()
			bootCnt := m.startupBootFilteredCount
			m.treesMu.RUnlock()
			if tree != nil {
				needsSync := false
				tree.rangeValues(func(v interface{}) bool {
					mk, ok := v.(*models.Mock)
					if !ok || mk == nil || mk.Name == "" {
						return true
					}
					if shared {
						if k, has := keys[mk]; !has || k.ID >= bootCnt {
							return true
						}
					}
					if st, exists := clientConsumed[mk.Name]; exists {
						if st.Usage == models.Deleted || mk.TestModeInfo.IsFiltered != st.IsFiltered || mk.TestModeInfo.SortOrder != st.SortOrder {
							needsSync = true
							return false
						}
					}
					return true
				})
				if needsSync {
					return false
				}
			}
		}
	}
	return true
}

// SetMocksWithWindowRetainingStartup atomically updates the per-test window
// while retaining the already-staged startup tier (and optionally the
// unfiltered tier). Returns nil, agent.ErrUnfilteredNotRetained, or
// agent.ErrStartupNotRetained without mutating trees or window state on decline.
func (m *MockManager) SetMocksWithWindowRetainingStartup(filtered, unfiltered []*models.Mock, start, end time.Time, retainUnfiltered bool) error {
	m.rearmMu.Lock()
	defer m.rearmMu.Unlock()
	err := m.setMocksWithWindowRetainingOptions(filtered, unfiltered, start, end, retainUnfiltered, true)
	if err == nil {
		m.placeWindowAt(start)
		if !retainUnfiltered {
			m.RegisterRecordedBackgroundMocks(unfiltered)
		}
	}
	return err
}

// SetFilteredMocksWithWindow atomically updates the per-test and startup tiers
// and the active test window while retaining the already-staged unfiltered
// (session/connection) tier in place. Returns false without mutating trees or
// window state if retention can no longer be honored under swapMu (e.g. a
// concurrent DeleteUnFilteredMock, ResetForReplaySession, or lax session
// promotion raced after CanRetainUnfiltered).
func (m *MockManager) SetFilteredMocksWithWindow(filtered []*models.Mock, start, end time.Time) bool {
	m.rearmMu.Lock()
	defer m.rearmMu.Unlock()
	if m.setMocksWithWindowRetainingOptions(filtered, nil, start, end, true, false) != nil {
		return false
	}
	m.placeWindowAt(start)
	return true
}

// SetFilteredMocksWithMappingWindow atomically updates the per-test and startup
// tiers and active test window while retaining the already-staged unfiltered
// tier in place and updating TestModeInfo.IsFiltered only for unfiltered names
// in S_true Δ T. Returns false (marking unfilteredDeleted on mid-delta error
// so the caller falls back cleanly to a full stage) if retention cannot be
// honored.
func (m *MockManager) SetFilteredMocksWithMappingWindow(filtered []*models.Mock, mockMapping []string, start, end time.Time) bool {
	m.rearmMu.Lock()
	defer m.rearmMu.Unlock()
	if m.setMocksWithWindowRetainingOptionsMapping(filtered, nil, start, end, true, false, true, mockMapping) != nil {
		return false
	}
	m.placeWindowAt(start)
	return true
}

// CloseActiveTestWindow closes the currently active per-test mock window in
// non-exact mode once a test's simulated request returns. It clears the active
// window bounds (so IsTestWindowActive becomes false) and empties the per-test
// filtered pool while keeping the unfiltered (session/connection), startup,
// and consumed-mock state intact. HasFirstTestFired stays true so parsers do
// not re-enter initial startup routing, and filtered kind revisions are bumped
// so protocol parser caches invalidate immediately.
func (m *MockManager) CloseActiveTestWindow() {
	m.rearmMu.Lock()
	defer m.rearmMu.Unlock()
	var signaled bool
	defer func() {
		if signaled {
			m.signalWindowChange()
		}
	}()
	m.swapMu.Lock()
	defer m.swapMu.Unlock()
	m.treesMu.RLock()
	oldFiltered := m.filtered
	touched := make(map[models.Kind]struct{}, len(m.filteredByKind))
	for k := range m.filteredByKind {
		touched[k] = struct{}{}
	}
	m.treesMu.RUnlock()
	m.windowMu.RLock()
	prevStart, prevEnd := m.windowStart, m.windowEnd
	m.windowMu.RUnlock()
	m.stageRunTest(nil)
	m.windowMu.Lock()
	wasActive := m.windowActiveLocked()
	m.windowStart = time.Time{}
	m.windowEnd = time.Time{}
	m.scopeOpen = false
	if wasActive {
		m.testFiredAtomic.Store(true)
	}
	firstFired := wasActive || m.testFiredThisSet || m.scopeFiredThisSet
	m.transitionLearnWindow(false, firstFired, nil)
	m.windowMu.Unlock()
	m.exact.piiMaskedServed.Store(false)
	m.exact.deliveredFakes.Store(nil)
	m.openTestAbsent.Store(nil)
	// Publish the empty per-test tier before filing carry-over mocks (matching
	// SetMocksWithWindow) so no mock sits in both m.filtered and m.carry at
	// once and kind revisions bump once after both tiers settle.
	m.publishFiltered(m.buildTier(nil, true), false)
	if models.CarryOverRegistered() && oldFiltered != nil {
		var carried []*models.Mock
		oldFiltered.rangeValues(func(v interface{}) bool {
			if mk, ok := v.(*models.Mock); ok && mk != nil && models.IsCarryOver(mk) {
				carried = append(carried, mk)
			}
			return true
		})
		sched := m.recordedWindows.Load()
		carryOn := !prevStart.IsZero() && !prevEnd.IsZero() && sched.Len() > 0
		var toFile []*models.Mock
		for _, mk := range carried {
			// Atomically claim each mock out of oldFiltered so a concurrent
			// non-exact DeleteFilteredMock holding the old tree reference
			// cannot consume the same mock that we file or park.
			if !oldFiltered.deleteMock(mk.TestModeInfo, *mk) {
				continue
			}
			if carryOn && carryReachable(sched, mk.Spec.ReqTimestampMock, prevStart) {
				toFile = append(toFile, mk)
			} else {
				m.closedCarryOver = append(m.closedCarryOver, mk)
			}
		}
		if carryOn && len(toFile) > 0 {
			for k := range m.fileCarryOver(nil, toFile, nil, prevStart) {
				touched[k] = struct{}{}
			}
		}
	}
	for k := range touched {
		m.bumpRevisionKind(k)
	}
	m.bumpRevisionAll()
	m.bumpOutsidePoolRevision()
	m.letDerivedGo()
	signaled = wasActive
}

// setMocksWithWindow is SetMocksWithWindow but for the run's (KeepNoRun).
func (m *MockManager) setMocksWithWindow(filtered, unfiltered []*models.Mock, start, end time.Time) {
	_ = m.setMocksWithWindowRetainingOptions(filtered, unfiltered, start, end, false, false)
}

func (m *MockManager) setMocksWithWindowRetaining(filtered, unfiltered []*models.Mock, start, end time.Time, retainUnfiltered bool) bool {
	return m.setMocksWithWindowRetainingOptions(filtered, unfiltered, start, end, retainUnfiltered, false) == nil
}

func (m *MockManager) setMocksWithWindowRetainingOptions(filtered, unfiltered []*models.Mock, start, end time.Time, retainUnfiltered, retainStartup bool) error {
	return m.setMocksWithWindowRetainingOptionsMapping(filtered, unfiltered, start, end, retainUnfiltered, retainStartup, false, nil)
}

func (m *MockManager) setMocksWithWindowRetainingOptionsMapping(filtered, unfiltered []*models.Mock, start, end time.Time, retainUnfiltered, retainStartup, applyMapping bool, mockMapping []string) error {
	// Signal once the new trees and window are visible: the deferred calls
	// run last in, first out, so swapMu is released first.
	applied := false
	defer func() {
		if applied {
			m.signalWindowChange()
		}
	}()
	m.swapMu.Lock()
	defer m.swapMu.Unlock()
	if retainUnfiltered {
		if !m.canRetainUnfilteredLocked(filtered, start, end, false) {
			return agent.ErrUnfilteredNotRetained
		}
	}
	if retainStartup {
		if !m.canRetainStartupLocked(filtered, start, end, false) {
			return agent.ErrStartupNotRetained
		}
	}
	if retainUnfiltered {
		ownForStaging(&filtered)
	} else {
		ownForStaging(&filtered, &unfiltered)
	}
	err := m.setMocksWithWindowLockedRetainingOptionsMapping(filtered, unfiltered, nil, start, end, false, retainUnfiltered, retainStartup, applyMapping, mockMapping)
	applied = err == nil
	return err
}

// canRetainStartupLocked checks under swapMu whether a retained-startup staging
// can proceed without mutating any manager state.
func (m *MockManager) canRetainStartupLocked(filtered []*models.Mock, start, end time.Time, scope bool) bool {
	if start.Equal(models.BaseTime) || scope || m.boundaryPending || start.IsZero() || end.IsZero() {
		return false
	}
	firstStart := m.firstWindowStart
	if firstStart.IsZero() || start.Before(firstStart) {
		firstStart = start
	}
	if firstStart.IsZero() || !m.startupBandCutoff.Equal(firstStart) {
		return false
	}
	sw := pkg.ServeWindow{Start: start, End: end, FirstStart: firstStart, StrictPerCall: true, StrictWindow: true}
	if m.exactView() == nil {
		sw.Windows = m.testWindows.Load()
	}
	if gapFrom, hasGap := m.testWindows.Load().GapBefore(start); hasGap {
		sw.InFlightFrom = gapFrom
	}
	for _, mock := range filtered {
		if mock == nil || hasReadThroughTag(mock) || m.isReclaimConsumed(mock.Name) {
			continue
		}
		if serve, _ := pkg.StageInWindow(nil, mock, sw); serve == pkg.ServedStartup {
			return false
		}
	}
	return true
}

// canRetainUnfilteredLocked checks under swapMu whether a retained-unfiltered
// staging can proceed without mutating any manager state, including verifying
// that no mock in filtered would be lax-promoted into sessionIn.
func (m *MockManager) canRetainUnfilteredLocked(filtered []*models.Mock, start, end time.Time, scope bool) bool {
	if m.activeUnfilteredWindow() != nil {
		return !start.Equal(models.BaseTime) && !scope && !m.boundaryPending
	}
	if start.Equal(models.BaseTime) || scope || m.boundaryPending || !m.unfilteredStaged.Load() || m.unfilteredDeleted.Load() {
		return false
	}
	if !start.IsZero() && !end.IsZero() {
		firstStart := m.firstWindowStart
		if firstStart.IsZero() || start.Before(firstStart) {
			firstStart = start
		}
		sw := pkg.ServeWindow{Start: start, End: end, FirstStart: firstStart, StrictPerCall: true, StrictWindow: true}
		if m.exactView() == nil {
			sw.Windows = m.testWindows.Load()
		}
		if gapFrom, hasGap := m.testWindows.Load().GapBefore(start); hasGap {
			sw.InFlightFrom = gapFrom
		}
		for _, mock := range filtered {
			if mock == nil || hasReadThroughTag(mock) || m.isReclaimConsumed(mock.Name) {
				continue
			}
			if serve, _ := pkg.StageInWindow(nil, mock, sw); serve == pkg.ServedSession {
				return false
			}
		}
	}
	return true
}

// SetScopeMocks stages the pool of keploy mock replay, with the proven switch
// off, for a test its harness began (open) or ended (!open) without a worker
// pid. Such a test is served the mocks its mapping names, not the ones
// recorded in a span of time, so it has no recorded-time window to stage.
//
// open: filtered is the test's whole per-test pool and goes into the per-test
// tier as it is, with no window containment and no startup-init routing;
// unfiltered is the session tier; the startup tier is emptied. The test window
// is open (IsTestWindowActive, and HasFirstTestFired with it) until the next
// staging, with no time bounds: CurrentTestWindow stays zero, so nothing that
// reads time bounds (GetFilteredMocksInWindow, carry-over, matchers comparing
// recorded times) changes. Tier-aware parsers route the test's calls to the
// per-test tier and report a miss as one inside a test.
//
// !open: the pool between tests, staged exactly as a models.BaseTime staging
// stages it (everything in the startup tier), which closes the window, less
// every per-test mock served while a test was open (scopeConsumed): a test's
// recording answers no call after its test ended. Between tests is routed as
// before any test, as it was before tests opened windows, and what is served
// there is served from the startup tier, re-armed by each staging as always.
// A begin stages a test's own mocks afresh, so a test run again is served its
// whole recording.
//
// Like a models.BaseTime staging, each call starts a new staging epoch. A
// reader that takes swapMu (WindowSnapshot, GetPerTestMocksInWindow) sees the
// trees and the window of one staging; the others see each change as it
// lands, the trees before the window, as with any staging.
func (m *MockManager) SetScopeMocks(filtered, unfiltered []*models.Mock, open bool) {
	var replaced map[string]struct{}
	if open {
		replaced = models.ReplacedBy(filtered)
	}
	m.SetScopeMocksWithReplaced(filtered, unfiltered, open, replaced)
}

// SetScopeOpenTest records the active test ID for a stageScope open/close
// cycle so tests with zero own recordings still preserve their identity for
// cold-cache lookups.
func (m *MockManager) SetScopeOpenTest(test string) {
	if m == nil {
		return
	}
	m.scopeOwnedMu.Lock()
	m.scopeOpenTest = test
	m.scopeOwnedGen++
	m.scopeOwnedMu.Unlock()
}

// SetScopeMocksWithReplaced stages the scope mocks like SetScopeMocks, using
// replaced as the exact set of sources the open test's own derived mocks
// replace (so carry-over mocks belonging to other tests never leak replacements
// into the open test's background serving).
func (m *MockManager) SetScopeMocksWithReplaced(filtered, unfiltered []*models.Mock, open bool, replaced map[string]struct{}) {
	m.exact.scopedSuite.Store(true)
	m.rearmMu.Lock()
	defer m.rearmMu.Unlock()
	defer m.signalWindowChange()
	m.swapMu.Lock()
	defer m.swapMu.Unlock()
	m.exact.piiMaskedServed.Store(false)
	m.exact.deliveredFakes.Store(nil)
	if !open {
		served := m.scopeServed()
		filtered, unfiltered = withoutScopeServed(filtered, served), withoutScopeServed(unfiltered, served)
		ownForStaging(&filtered, &unfiltered)
		m.inScopeClose = true
		defer func() { m.inScopeClose = false }()
		m.setMocksWithWindowLocked(filtered, unfiltered, nil, models.BaseTime, time.Now(), false)
		m.scopeOwnedMu.Lock()
		m.scopeOwned = nil
		m.scopeReplaced = nil
		m.scopeOpenTest = ""
		m.scopeOwnedGen++
		m.scopeOwnedMu.Unlock()
		m.ClearInboundOrigin()
		return
	}
	ownForStaging(&filtered, &unfiltered)
	m.scopeOwnedMu.Lock()
	m.scopeOwned = slices.Clone(filtered)
	if len(replaced) > 0 {
		cp := make(map[string]struct{}, len(replaced))
		for k := range replaced {
			cp[k] = struct{}{}
		}
		m.scopeReplaced = cp
	} else {
		m.scopeReplaced = nil
	}
	m.scopeOwnedGen++
	m.scopeOwnedMu.Unlock()
	// The epoch and carry-over bookkeeping a BaseTime staging resets, which
	// the zero-window staging below leaves alone.
	m.epochBoundaryPending = false
	m.bumpStagingEpoch()
	m.carry.reset()
	m.exact.piiMaskedCarry.Store(nil)
	m.carryLastStart, m.carryLoadedTo = time.Time{}, time.Time{}
	m.closedCarryOver = nil
	// A zero window is no time window: the per-test tier takes filtered as
	// it is, the startup tier is rebuilt empty, and the published window
	// stays zero, published with the open scope.
	m.setMocksWithWindowLocked(filtered, unfiltered, nil, time.Time{}, time.Time{}, true)
}

// scopeIsOpen reports whether a test begun without a worker pid is open
// (SetScopeMocks).
func (m *MockManager) scopeIsOpen() bool {
	m.windowMu.RLock()
	defer m.windowMu.RUnlock()
	return m.scopeOpen
}

// scopeServed is a copy of scopeConsumed: the per-test mocks served while a
// test begun without a worker pid was open.
func (m *MockManager) scopeServed() map[string]struct{} {
	m.consumedMu.Lock()
	defer m.consumedMu.Unlock()
	out := make(map[string]struct{}, len(m.scopeConsumed))
	for name := range m.scopeConsumed {
		out[name] = struct{}{}
	}
	return out
}

// withoutScopeServed is mocks less the per-test mocks in served.
func withoutScopeServed(mocks []*models.Mock, served map[string]struct{}) []*models.Mock {
	if len(served) == 0 {
		return mocks
	}
	out := make([]*models.Mock, 0, len(mocks))
	for _, mk := range mocks {
		if mk != nil && mk.TestModeInfo.Lifetime == models.LifetimePerTest {
			if _, ok := served[mk.Name]; ok {
				continue
			}
		}
		out = append(out, mk)
	}
	return out
}

// mockOwner settles which objects a staging call may stamp.
//
// Staging stamps each mock's tree ID and, when it has none, its sort order,
// into the object it puts in a pool. A mock that is already pooled may be in a
// matcher's hands (updateMock copies every pooled mock it serves), so it is
// never written again: one a caller hands back (a mock it got from the pools)
// is replaced by a copy (Mock.ShallowCopy), one copy per object for the whole
// call, so a mock listed in two tiers of one staging call stays one object in
// the pools, which GetSessionMocks dedups by pointer. (Proxy.SetMocks stages
// its two tiers in two calls, so a mock it lists in both is copied by the
// second.) A mock no pool has held yet (the agent stages fresh copies every
// time) is taken over as it is.
//
// Mock.Pooled tells the two apart. ownForStaging marks every mock a staging
// takes, once ownership of all its slices is settled, and staging stamps every
// mock of a tier before that tier is published. Ownership is settled under
// swapMu, which every staging holds while it stamps, so two stagings handed
// the same fresh mock cannot both take it over.
type mockOwner map[*models.Mock]*models.Mock

// ownForStaging settles ownership of a staging's input slices, in place, then
// marks each mock the staging takes pooled. Marking comes after every slice is
// owned, so a fresh mock listed in two slices is taken over once rather than
// copied by the second. It is a pass of its own, rather than marking in
// buildTier, in both startup-tier loops and in the carry-over filing, so that
// one place covers every mock the staging takes.
func ownForStaging(slices ...*[]*models.Mock) {
	o := mockOwner{}
	for _, s := range slices {
		*s = o.own(*s)
	}
	for _, s := range slices {
		for _, mk := range *s {
			if mk != nil {
				mk.MarkPooled()
			}
		}
	}
}

// own returns in with every pooled mock replaced by its copy. It returns in
// itself when no mock is pooled, as when the agent stages fresh copies.
func (o mockOwner) own(in []*models.Mock) []*models.Mock {
	var out []*models.Mock
	for i, mk := range in {
		if mk == nil || !mk.Pooled() {
			continue
		}
		if out == nil {
			out = append([]*models.Mock(nil), in...)
		}
		c, ok := o[mk]
		if !ok {
			c = mk.ShallowCopy()
			o[mk] = c
		}
		out[i] = c
	}
	if out == nil {
		return in
	}
	return out
}

func (m *MockManager) setFirstWindowStartLocked(t time.Time) {
	m.firstWindowStart = t
	if t.IsZero() {
		m.firstWindowStartAtomic.Store(nil)
		return
	}
	tc := t
	m.firstWindowStartAtomic.Store(&tc)
}

// firstRecordedStartLocked is the start of the current set's first recorded
// test as far as the manager knows it: the earlier of the start-up cutoff
// (SeedStartupCutoff, or the earliest window staged) and the first recorded
// test window seeded (SeedRecordedWindows). Zero when it knows neither: an
// off-switch mock replay seeds none. The caller holds swapMu, after a set
// boundary's staging installed what was parked for the set.
func (m *MockManager) firstRecordedStartLocked() time.Time {
	first := m.firstWindowStart
	if tw := m.testWindows.Load(); tw.Len() > 0 {
		if s := tw.Window(0).Start; first.IsZero() || s.Before(first) {
			first = s
		}
	}
	return first
}

// bootPlaced reports whether the start-up tier a models.BaseTime staging
// builds, which serves before any test and between tests, serves mk without
// exact serving. Every mock but one placed at its answer
// (models.IsAnswerPlaced) is served; that one only when its answer came
// before the set's first recorded test began (cutoff): answered in a test, it
// carries what that test produced, and a window that holds its answer serves
// it (pkg.StageInWindow). With no cutoff known (zero, before every place)
// nothing tells a start-up answer from a test's, and it is held (fail
// closed): its parser holds the call until a window holds a recording that
// answers it.
func bootPlaced(mk *models.Mock, cutoff time.Time) bool {
	if models.IsAnswerPlaced(mk) {
		return models.PlaceOf(mk).Before(cutoff)
	}
	// A per-test message delivery (SQS ReceiveMessage with Messages, Kafka
	// Fetch with records) whose recorded request came at or after the set's
	// first recorded test start belongs to a test window, not app startup:
	// hold it out of the boot tier so a background consumer cannot consume
	// a later test's delivery before test 1 opens.
	if models.IsMessageDelivery(mk) && !cutoff.IsZero() && !mk.Spec.ReqTimestampMock.IsZero() && !mk.Spec.ReqTimestampMock.Before(cutoff) {
		return false
	}
	return true
}

// setMocksWithWindowLocked is SetMocksWithWindow without the window-change
// signal. The caller holds swapMu and owns the mocks (mockOwner).
//
// explicitStartup is SetMocksWithWindowThreeTier's startup slice: it joins
// the startup tier this call builds, and is stamped with the rest of the
// staging, before any tier is published.
//
// scope opens a test with no time bounds (SetScopeMocks); it is published
// with the window, and every other staging closes one.
func (m *MockManager) setMocksWithWindowLocked(filtered, unfiltered, explicitStartup []*models.Mock, start, end time.Time, scope bool) {
	_ = m.setMocksWithWindowLockedRetainingOptions(filtered, unfiltered, explicitStartup, start, end, scope, false, false)
}

func (m *MockManager) setMocksWithWindowLockedRetaining(filtered, unfiltered, explicitStartup []*models.Mock, start, end time.Time, scope, retainUnfiltered bool) bool {
	return m.setMocksWithWindowLockedRetainingOptions(filtered, unfiltered, explicitStartup, start, end, scope, retainUnfiltered, false) == nil
}

func (m *MockManager) setMocksWithWindowLockedRetainingOptions(filtered, unfiltered, explicitStartup []*models.Mock, start, end time.Time, scope, retainUnfiltered, retainStartup bool) error {
	return m.setMocksWithWindowLockedRetainingOptionsMapping(filtered, unfiltered, explicitStartup, start, end, scope, retainUnfiltered, retainStartup, false, nil)
}

func (m *MockManager) setMocksWithWindowLockedRetainingOptionsMapping(filtered, unfiltered, explicitStartup []*models.Mock, start, end time.Time, scope, retainUnfiltered, retainStartup, applyMapping bool, mockMapping []string) error {
	unfWin := m.activeUnfilteredWindow()
	// LoadGen refresh mid-set: if a brand-new UnfilteredWindow was
	// installed that has never published its trees onto MockManager, perform a
	// full initial rebuild for this window+mapping so zero mocks from the prior
	// window remain orphaned in m.unfiltered / m.unfilteredByKind.
	freshWinReplace := unfWin != nil && !scope && !unfWin.published.Load()
	windowedSlide := unfWin != nil && !scope && !freshWinReplace && !start.Equal(models.BaseTime) && !m.boundaryPending && (retainUnfiltered || len(unfiltered) == 0)
	windowedInitial := unfWin != nil && !scope && (freshWinReplace || (start.Equal(models.BaseTime) && !retainUnfiltered && len(unfiltered) == 0))
	windowedRearmKeep := unfWin != nil && !scope && !freshWinReplace && start.Equal(models.BaseTime) && retainUnfiltered && m.unfilteredStaged.Load()
	if freshWinReplace {
		retainUnfiltered = false
	}
	// If a non-windowed SetMocksWithWindow explicitly replaces m.unfiltered
	// (neither initial/slide/rearm nor retainUnfiltered nor scope), detach the
	// prior epoch's UnfilteredWindow so resolveOutsideStaged and WindowBackstop
	// never serve or accept replaced-epoch off-heap mocks.
	if unfWin != nil && !windowedInitial && !windowedSlide && !windowedRearmKeep && !retainUnfiltered && !scope {
		m.unfilteredWin.Store(nil)
		unfWin = nil
	}
	var publishPoolWin *ExactPoolWindow
	var detachPoolWin bool
	if pw := m.activeExactPoolWindow(); pw != nil {
		if start.Equal(models.BaseTime) && !scope {
			publishPoolWin = pw
		} else if !retainStartup && !scope {
			detachPoolWin = true
		}
	}

	if retainUnfiltered && !windowedSlide && !windowedRearmKeep && !m.canRetainUnfilteredLocked(filtered, start, end, scope) {
		return agent.ErrUnfilteredNotRetained
	}
	if retainStartup && !m.canRetainStartupLocked(filtered, start, end, scope) {
		return agent.ErrStartupNotRetained
	}
	// Keep outsidePoolStaging raised from disk-window unpublish through
	// bumpOutsidePoolRevision so concurrent staging-scoped index builds cannot
	// observe the new RecordedSetGen/StagingEpoch while reading unpublished or
	// outgoing pools and cache an empty/stale index under the new set's key.
	// Only OutsidePoolRevision / OutsidePoolStructuralRevision read this counter;
	// RevisionByKind stays unaffected so concurrent window cohort loads still
	// advance RevisionByKind during a staging.
	staging := true
	m.outsidePoolStaging.Add(1)
	defer func() {
		if staging {
			m.outsidePoolStaging.Add(-1)
		}
	}()
	if detachPoolWin {
		if old := m.poolWin.Swap(nil); old != nil {
			old.published.Store(false)
		}
	}
	if publishPoolWin != nil && !retainStartup {
		// Keep ExactPoolWindow unpublished while the replacement startup tree
		// is built so concurrent polls cannot mark keys complete against the
		// outgoing or placeholder tree before publishStartupLocked runs.
		publishPoolWin.published.Store(false)
	}
	var restoredKinds map[models.Kind]struct{}
	if retainUnfiltered && !windowedSlide && !windowedRearmKeep {
		var ok bool
		restoredKinds, ok = m.restoreRetainedUnfilteredLocked()
		if !ok {
			return agent.ErrUnfilteredNotRetained
		}
		deltaKinds, ok := m.applyMappingDeltaLocked(applyMapping, mockMapping)
		if !ok {
			return agent.ErrUnfilteredNotRetained
		}
		for k := range deltaKinds {
			if restoredKinds == nil {
				restoredKinds = make(map[models.Kind]struct{}, len(deltaKinds))
			}
			restoredKinds[k] = struct{}{}
		}
	}
	if windowedSlide {
		retainUnfiltered = true
	}
	// Every staging starts the per-test stateful cursors over: a test's own
	// recordings of a request advance their cursor within that test alone.
	m.resetPerTestCursors()
	// The set's recordings as recorded are the trees this staging builds and
	// the source the agent handed before it.
	m.installRecordedOfKindLocked()
	// Track the earliest window-start we've ever seen on this manager.
	// Used below to distinguish startup-init mocks (recorded before
	// any test fired) from stale previous-test mocks. Once set, only
	// moves earlier — a later test's start can never push it forward
	// because that would re-categorise genuine startup mocks as stale.
	//
	// Skip models.BaseTime (2000-01-01) — Runner/Replayer fire one
	// initial SetMocksWithWindow with [BaseTime, Now] to stage mocks
	// before any test runs; that sentinel isn't a real test start
	// and caching it would defeat the "recorded before test 1"
	// comparison below (everything is trivially after 2000).
	if !start.IsZero() && !start.Equal(models.BaseTime) {
		if m.firstWindowStart.IsZero() || start.Before(m.firstWindowStart) {
			m.setFirstWindowStartLocked(start)
		}
		m.testFiredThisSet = true
		m.testFiredAtomic.Store(true)
		m.anyTestOrScopeFired.Store(true)
	}
	firstStart := m.firstWindowStart
	// Wave 2: startup-init mocks (req < firstStart) are routed into a
	// dedicated `startup` tree instead of being promoted into the
	// session pool with a Lifetime mutation. The recorder's tag is
	// preserved intact — strict-accessor callers (v3 parser) see
	// startup/session/perTest as disjoint tiers. The legacy union shim
	// GetSessionMocks returns startup+session so pre-wave-2 parsers
	// don't notice the split.
	var startupInit []*models.Mock
	var bootCutoff time.Time
	var bootFilteredCount int
	// startupHeld is what the startup tier this staging builds stores but
	// does not serve without exact serving (TreeDb.held).
	startupHeld := map[*models.Mock]struct{}{}

	// Runner/Replayer's initial SetMocksWithWindow call fires with
	// start=models.BaseTime before any test runs — to stage mocks for
	// the app-startup window (Hibernate init, HikariCP pool warm-up,
	// JDBC driver handshake) that fires AFTER the app launches but
	// BEFORE the first test request. Wave-3 C1/C3 fix: every per-test
	// mock seen DURING this staging window is, by definition, bootstrap
	// traffic — no real test has fired yet, so there is no "per-test"
	// tier to populate. Route the whole `filtered` slice straight into
	// the startup tree. The next SetMocksWithWindow call — the first
	// real test — re-partitions: mocks with req ∈ [start, end] move
	// to filtered; mocks with req < firstWindowStart stay in startup;
	// mocks with firstWindowStart <= req < start are stale previous-
	// test bleed and get dropped.
	isInitialStaging := start.Equal(models.BaseTime)
	// A set boundary: the first staging after ResetForReplaySession. A
	// BaseTime staging without one is a mid-set stage (see boundaryPending).
	setBoundary := isInitialStaging && m.boundaryPending
	// A boundary staging that starts another test set (ArmSetFence): it
	// starts a new set generation as it publishes the new trees, and drops
	// what the previous set's pool was consumed of (dropPreviousSetConsumes).
	fenced := setBoundary && m.setFence
	if fenced {
		m.setFence = false
	}
	if scope {
		m.scopeFiredThisSet = true
		m.anyTestOrScopeFired.Store(true)
	} else if !isInitialStaging {
		m.testStagedThisSet = true
		m.anyTestOrScopeFired.Store(true)
	}
	// The set's start, as this staging stages it, while no test of the set
	// has run: what a new instance of the application is staged again
	// (RearmAppStart). Noted before a carry-over mock the app consumed is
	// left out, as that re-arm forgets those consumes.
	m.noteAppStartLocked(filtered, unfiltered, explicitStartup, end,
		isInitialStaging && !scope && (m.boundaryPending || (!m.testFiredThisSet && !m.scopeFiredThisSet)))
	if !fenced {
		// A carry-over mock or message delivery the app consumed as it started
		// is not staged again, whatever this staging was handed (bootTaken).
		// The previous set's are not this one's.
		filtered = m.withoutBootCarry(filtered)
		explicitStartup = m.withoutBootCarry(explicitStartup)
	}
	// Every mock this staging pools is of the set generation current once
	// it is published.
	gen := m.setGen.Load()
	if fenced {
		gen++
	}
	for _, list := range [][]*models.Mock{filtered, unfiltered, explicitStartup} {
		for _, mk := range list {
			if mk != nil {
				mk.TestModeInfo.StagedSet = gen
			}
		}
	}
	// Partition deduplicated session read-through mocks out of the per-test,
	// session, and explicit-startup inputs so they live exclusively in
	// m.readThrough and never pollute per-test pools or handshake trees.
	if setBoundary || fenced {
		m.readThrough.memo.clear()
	}
	var readThroughIn []readThroughStaged
	filtered = extractReadThrough(filtered, &readThroughIn, &m.readThrough.memo)
	unfiltered = extractReadThrough(unfiltered, &readThroughIn, &m.readThrough.memo)
	explicitStartup = extractReadThrough(explicitStartup, &readThroughIn, &m.readThrough.memo)
	var windowedInitialItems []IndexedMock
	tsFirstStart := firstStart
	if isInitialStaging && m.boundaryPending {
		tsFirstStart = m.cutoffSeeded
	} else if tsFirstStart.IsZero() {
		tsFirstStart = m.cutoffSeeded
	}
	if windowedInitial {
		var err error
		windowedInitialItems, err = unfWin.buildInitialResident(gen, applyMapping, mockMapping, start, end, tsFirstStart, &readThroughIn, &m.readThrough.memo)
		if err != nil {
			return err
		}
		unfiltered = make([]*models.Mock, 0, len(windowedInitialItems))
		for _, im := range windowedInitialItems {
			if im.Mock != nil {
				unfiltered = append(unfiltered, im.Mock)
			}
		}
	} else if windowedSlide {
		slideKinds, err := unfWin.slideForTest(m, applyMapping, mockMapping, start, end, tsFirstStart, gen, &readThroughIn)
		if err != nil {
			return err
		}
		for k := range slideKinds {
			if restoredKinds == nil {
				restoredKinds = make(map[models.Kind]struct{}, len(slideKinds))
			}
			restoredKinds[k] = struct{}{}
		}
		m.unfilteredDeleted.Store(false)
		if unfWin.lastSlideRemoved {
			m.refreshUnfilteredPIIMaskedLocked()
		}
	}
	for _, rt := range readThroughIn {
		rt.mock.MarkPooled()
	}
	if isInitialStaging {
		// A set boundary installs the set's background recordings as of the
		// epoch this staging starts, before it starts it: no call can be
		// marked in that epoch while the previous set's are still in force
		// there, and a call marked before it is judged by the previous
		// set's (BackgroundRecordingsIn).
		if m.boundaryPending {
			m.installBackgroundLocked(m.backgroundSeeded, m.startupOwnedSeeded, m.stagingEpoch.Load()+1)
			m.backgroundSeeded = nil
			m.startupOwnedSeeded = nil
			m.explicitWorkerStartup.Store(m.explicitWorkerStartupSeeded)
			m.explicitWorkerStartupSeeded = nil
		}
		// Every staging call starts a new epoch, boundary or not: whatever a
		// consumer built from the previous staging snapshot is stale now.
		m.epochBoundaryPending = false
		m.bumpStagingEpoch()
		if !m.inScopeClose {
			m.bumpRecordedSetGen()
			m.invalidateColdCacheIndex(setBoundary || fenced)
		}
		// The carry-over tier and its lookahead bookkeeping belong to that
		// snapshot too.
		m.carry.reset()
		m.exact.piiMaskedCarry.Store(nil)
		m.carryLastStart, m.carryLoadedTo = time.Time{}, time.Time{}
		m.closedCarryOver = nil
		m.clearWindowReclaim()
		// Staging is the set boundary as far as routing is concerned: this is
		// where the previous set's window bits and startup-init cutoff go, so
		// they are replaced in the same call that replaces the trees rather
		// than in ResetForReplaySession (see the note there). Until this
		// point the manager still describes the previous set, consistently.
		// Only when a set boundary is actually pending. A BaseTime call that
		// is NOT preceded by a reset is a mid-set stage, and deactivating a
		// live test's window there would mis-route it to the startup engine.
		if m.boundaryPending {
			m.boundaryPending = false
			m.testFiredThisSet = false
			m.testFiredAtomic.Store(false)
			m.testStagedThisSet = false
			m.scopeFiredThisSet = false
			m.anyTestOrScopeFired.Store(false)
			m.testBegunThisSet.Store(false)
			// Install this set's seeded cutoff. Zero when nothing was seeded,
			// which is exactly the historical clear.
			m.setFirstWindowStartLocked(m.cutoffSeeded)
			m.cutoffSeeded = time.Time{}
			// Install this set's recorded windows, or none: a set the replayer
			// did not seed must not inherit the previous set's.
			m.recordedWindows.Store(m.windowsSeeded)
			m.windowsSeeded = nil
			// The learn step's too (InRecordedTestWindow): a set, or a replay
			// session, that seeded none places no recording by the last one's.
			m.testWindows.Store(m.testWindowsSeeded)
			m.testWindowsSeeded = nil
			// The run's place's too (SeedRunPlaceWindows).
			m.placeWindows.Store(m.placeWindowsSeeded)
			m.placeWindowsSeeded = nil
			m.windowMu.Lock()
			m.windowStart = time.Time{}
			m.windowEnd = time.Time{}
			m.setLearnWindowState(false, false, true)
			m.windowMu.Unlock()
			// The previous set's recording is not this one's.
			m.statedKinds.Store(nil)
			if pw := m.poolWin.Load(); pw != nil && pw.store != nil {
				m.noteStatedKindsMap(pw.store.StatedKinds())
			}
			m.bootEpochs.reset()
		}
		// Wave-3 H3 fix: include BOTH filtered (per-test) and unfiltered
		// (session + connection) mocks in the startup pool during initial
		// staging. Rationale: during Runner/Replayer's pre-test staging
		// no test has fired, so tier-aware parsers (Postgres v3
		// dispatcher) route ALL live queries to the startup engine —
		// `!IsTestWindowActive && !HasFirstTestFired` falls through to
		// StartupTransactional with no fallback. If a session-tagged
		// mock (e.g. listmonk's `drop type if exists list_type cascade`
		// DDL, recorder-tagged `type: config` → LifetimeSession) fires
		// during the app's install/bootstrap phase, routing it through
		// the session tier would make it unreachable until after the
		// first test fires. Copy it into the startup pool so the
		// startup engine's index covers every bootstrap-phase query.
		//
		// The session tree is still populated below (buildTier), so once
		// the first real test fires and SetMocksWithWindow
		// re-partitions, session mocks revert to being session-tier-only
		// in the startup tree (which rebuilds from the real-window
		// firstStart cutoff, not from the unfiltered input).
		//
		// A mock placed at its answer (models.IsAnswerPlaced) that is not
		// placed before the set's first recorded test (bootPlaced) is stored
		// there as every other, and held (TreeDb.held): what the tier serves
		// without exact serving leaves it out, since it would answer the call
		// now with what a later test produced, and its parser holds the call
		// until a window holds the answer. Exact serving shows it where its
		// view places it, and every reader of the staged set (the teardown
		// bound, the views, HasUnservedRecording) still finds it.
		bootCutoff = m.firstRecordedStartLocked()
		for _, mk := range filtered {
			if mk == nil {
				continue
			}
			startupInit = append(startupInit, mk)
			if !bootPlaced(mk, bootCutoff) {
				startupHeld[mk] = struct{}{}
			}
		}
		bootFilteredCount = len(startupInit)
		for _, mk := range unfiltered {
			if mk == nil {
				continue
			}
			startupInit = append(startupInit, mk)
			if !bootPlaced(mk, bootCutoff) {
				startupHeld[mk] = struct{}{}
			}
		}
	}
	m.noteStatedLifetimes(filtered, unfiltered, explicitStartup)
	m.noteBootEpochsLocked(filtered, unfiltered, explicitStartup)
	if unfWin != nil {
		m.noteStatedKindsMap(unfWin.store.StatedKinds())
	}

	// Pre-filter per-test mocks by the outer test window. Zero start or
	// zero end means "no window" and we preserve the legacy behaviour
	// (no pre-filtering). Readers of the per-test tree can then skip
	// any window check at match time because the tree already contains
	// only in-window mocks.
	filteredForTree := filtered
	var droppedInvalid, droppedOutOfWindow uint64
	// carryIn collects the carry-over mocks (models.IsCarryOver) that this
	// window does not hold (loaded ahead of their window, or mapped to this
	// test from a gap); they are offered to the carry-over tier below instead
	// of being dropped. Nil while nothing is registered.
	// Carry-over also needs the recorded windows the replayer seeds at staging
	// (SeedRecordedWindows): without them there is no release rule to hold a
	// mock by, and a closed window's mocks are dropped as they always were.
	carryOn := models.CarryOverRegistered() && !isInitialStaging && !start.IsZero() && !end.IsZero() &&
		m.recordedWindows.Load().Len() > 0
	var carryIn []*models.Mock
	// Initial-staging skips the per-test partition entirely — everything
	// was already routed into startupInit above.
	if isInitialStaging {
		filteredForTree = nil
	}
	// sessionIn is what the per-test slice holds that lax mode promotes to
	// the session pool (KEPLOY_STRICT_MOCK_WINDOW=0: an unstated per-test mock
	// out of the window), as the agent's window filter promotes it.
	var sessionIn []*models.Mock
	// edgeNames names the mocks this staging took by the edge rule: a consume
	// of one of them is the open test's though its recorded window leaves it
	// out (MockState.EdgeOwned). Replaced at every staging.
	var edgeNames map[string]struct{}
	// Under exact serving the test's mapping says which recordings it owns:
	// the edge rule, a rule of recorded times, is off there.
	edgeOn := m.exactView() == nil
	if !isInitialStaging && !start.IsZero() && !end.IsZero() {
		m.pruneWindowReclaim(start)
		out := make([]*models.Mock, 0, len(filtered))
		// Every mock is staged by the agent's one serve decision
		// (pkg.StageInWindow, the window filter's own rule, which the
		// replayer's mock prune asks too), strict as this manager filters,
		// and by where it is placed whatever its lifetime, which the filter
		// has split the slices by:
		//
		//   - no recorded time: kept, so legacy or incomplete recordings
		//     still match;
		//   - response stamped before its request: left out, and said of once
		//     for each such mock (pkg.LeaveOutAnsweredBeforeAsked);
		//   - placed in the window (models.PlaceOf, ends included): its own.
		//     Responses may straggle past end, async downstream completion
		//     being normal;
		//   - placed before the earliest window this manager has seen: app
		//     bootstrap traffic (Flyway migrations, Hibernate init, HikariCP
		//     validation, driver handshakes), routed to the startup tree, not
		//     the session tree and with no Lifetime mutation, so tier-aware
		//     parsers see startup, session and per-test as a strict three-way
		//     partition (legacy GetSessionMocks callers see startup through
		//     the union shim). Stale previous-test mocks (firstStart <= place
		//     < start) are dropped: the bleed this machinery exists to stop;
		//   - in flight when the window's test began (sent in the gap before
		//     it, models.WindowSchedule.GapBefore, and answered at or after its
		//     start): a consumer's long poll (a Kafka fetch, an SQS
		//     ReceiveMessage, a BLPOP) the app keeps outstanding between
		//     tests, whose answer the test waits for (models.InFlightEligible);
		//   - a window-bound mock (a connection failure): its own window or
		//     the startup band, nowhere else;
		//   - after every other rule, a plain per-test timed mock placed just
		//     outside every window, within models.MockWindowEdgeSkew of this
		//     window's edge and nearer it than any other's (the edge rule,
		//     models.WindowSchedule.EdgeOwner, through sw.Windows): its own.
		//     Off under exact serving.
		//
		// A carry-over mock no rule serves here (loaded ahead of its window,
		// or mapped to this test from a gap) is offered to the carry-over
		// tier below, which serves it from its release window on
		// (models.WindowSchedule.CarryOverReachable).
		sw := pkg.ServeWindow{Start: start, End: end, FirstStart: firstStart, StrictPerCall: true, StrictWindow: true}
		if edgeOn {
			// The edge rule (pkg.StageInWindow's, as every site asks it).
			sw.Windows = m.testWindows.Load()
		}
		if gapFrom, hasGap := m.testWindows.Load().GapBefore(start); hasGap {
			sw.InFlightFrom = gapFrom
		}
		for _, mock := range filtered {
			if mock == nil {
				continue
			}
			if m.isReclaimConsumed(mock.Name) {
				continue
			}
			serve, answeredBeforeAsked := pkg.StageInWindow(m.logger, mock, sw)
			switch {
			case serve == pkg.ServedPerTest:
				out = append(out, mock)
				// Taken by the edge rule: a mock it gives this window lies
				// outside every window, so no other rule served it here.
				if edgeOn && m.isEdgeOwnedByWindow(mock, start, end) {
					if edgeNames == nil {
						edgeNames = make(map[string]struct{})
					}
					edgeNames[mock.Name] = struct{}{}
					m.ownership.edgeStaged.Add(1)
				}
			case serve == pkg.ServedStartup:
				startupInit = append(startupInit, mock)
			case serve == pkg.ServedSession:
				sessionIn = append(sessionIn, mock)
			case answeredBeforeAsked:
				droppedInvalid++
			case carryOn && models.IsCarryOver(mock):
				carryIn = append(carryIn, mock)
			default:
				droppedOutOfWindow++
				if edgeOn && m.edgeLeftInFlight(mock, start, end) {
					m.ownership.edgeLeftInFlight.Add(1)
				}
			}
		}
		filteredForTree = out
	}
	m.edgeStaged.Store(&edgeNames)

	// Wave 2/3: rebuild the dedicated startup tree from the startupInit
	// slice extracted above. The legacy GetSessionMocks shim will
	// concatenate a walk of this tree with the session walk so
	// pre-wave-2 parsers keep observing startup entries in their
	// session snapshot. Strict-accessor callers (v3 parser) go through
	// GetStartupMocks / GetSessionScopedMocks and see the partition.
	//
	// Wave-3 C3 fix: rebuild UNCONDITIONALLY with a fresh empty tree,
	// every SetMocksWithWindow call. Previously the rebuild was gated
	// on `len(startupInit) > 0 || m.startup != nil`, which meant a
	// subsequent test-set whose startupInit was empty and whose prior
	// run had left m.startup == nil would silently leak a stale pool.
	// A fresh tree here means cross-test-set bleed is structurally
	// impossible. Lock-wise we're already inside swapMu.Lock(), so the
	// pointer swap is safe; readers of startup go through a treesMu
	// RLock (see GetStartupMocks below).
	unfilteredForTree := unfiltered
	if len(sessionIn) > 0 {
		unfilteredForTree = append(append(make([]*models.Mock, 0, len(unfiltered)+len(sessionIn)), unfiltered...), sessionIn...)
	}

	keepStartupInPlace := retainStartup && !m.startupShared.Load()
	transitionBootStartup := retainStartup && m.startupShared.Load()
	if retainStartup {
		// Restore any reusable startup mocks removed during the previous test
		// via DeleteStartupMock (usage == models.Updated) while leaving
		// permanently deleted single-consume boot mocks (usage == models.Deleted)
		// removed.
		m.restoreStartupRestorableLocked()
	}
	if transitionBootStartup {
		// Initial staging -> first real test window transition with the same
		// startup cutoff: extract the surviving startup-band mocks directly
		// from initial staging's startup tree (excluding unfiltered mocks at
		// key.ID >= startupBootFilteredCount) without calling disk.LoadBefore.
		type bootItem struct {
			id int
			mk *models.Mock
		}
		var items []bootItem
		sw := pkg.ServeWindow{Start: start, End: end, FirstStart: firstStart, StrictPerCall: true, StrictWindow: true}
		if edgeOn {
			sw.Windows = m.testWindows.Load()
		}
		if gapFrom, hasGap := m.testWindows.Load().GapBefore(start); hasGap {
			sw.InFlightFrom = gapFrom
		}
		m.treesMu.RLock()
		bootTree := m.startup
		bootKeys := m.startupKeys
		m.treesMu.RUnlock()
		if bootTree != nil {
			bootTree.rangeValues(func(v interface{}) bool {
				mk, ok := v.(*models.Mock)
				if !ok || mk == nil {
					return true
				}
				k, has := bootKeys[mk]
				if !has || k.ID >= m.startupBootFilteredCount {
					return true
				}
				if m.isReclaimConsumed(mk.Name) {
					return true
				}
				if serve, _ := pkg.StageInWindow(m.logger, mk, sw); serve == pkg.ServedStartup {
					items = append(items, bootItem{id: k.ID, mk: mk})
				}
				return true
			})
		}
		slices.SortFunc(items, func(a, b bootItem) int { return a.id - b.id })
		if len(items) > 0 {
			startupInit = make([]*models.Mock, len(items))
			for i, it := range items {
				startupInit[i] = it.mk
			}
		}
	}

	// Harvest the kinds present BEFORE any tier is cleared or swapped.
	//
	// A kind that LEAVES the pool has to bump its own per-kind revision, or a
	// consumer caching an index under RevisionByKind never learns its mocks are
	// gone and keeps serving the previous set's index. Reading the by-kind maps
	// after the swaps — as this used to — reads the NEW maps, so it is exactly
	// redundant with walking the new input slices and departing kinds are
	// published nowhere.
	//
	// The old startup tree is walked too when it is being replaced: during
	// BaseTime staging filteredForTree is nil, so a kind whose mocks all live
	// in the startup tier never appears in filteredByKind either, and reading
	// only the two by-kind maps misses it in both directions.
	outgoingKinds := map[models.Kind]struct{}{}
	unfilteredOutgoingKinds := map[models.Kind]struct{}{}
	m.treesMu.RLock()
	for k := range m.filteredByKind {
		outgoingKinds[k] = struct{}{}
	}
	for k := range m.unfilteredByKind {
		outgoingKinds[k] = struct{}{}
		unfilteredOutgoingKinds[k] = struct{}{}
	}
	oldStartup := m.startup
	oldPerTest := m.filtered
	m.treesMu.RUnlock()
	if !keepStartupInPlace && oldStartup != nil {
		oldStartup.rangeValues(func(v interface{}) bool {
			if mk, ok := v.(*models.Mock); ok && mk != nil {
				outgoingKinds[mk.Kind] = struct{}{}
			}
			return true
		})
	}

	// What the test is staged with (OpenTestRecordings), kept before its
	// tier is published.
	m.stageRunTest(filteredForTree)

	// Drop our local reference to oldStartup before building replacements, and
	// on initial/boundary staging (before any test runs) release the previous
	// set's startup and unfiltered trees before allocating replacements so old
	// and new large trees never coexist simultaneously in RAM. Per-test
	// stagings build replacements first and swap them atomically under treesMu
	// so concurrent readers never observe empty tiers.
	oldStartup = nil
	if !retainUnfiltered && (isInitialStaging || setBoundary) {
		m.treesMu.Lock()
		m.startup = NewTreeDb(customComparator)
		m.startupKeys = nil
		m.startupKinds = nil
		m.unfiltered = NewTreeDb(customComparator)
		m.unfilteredByKind = make(map[models.Kind]*TreeDb)
		m.statelessUnfiltered = make(map[models.Kind]map[string][]*models.Mock)
		m.retainedDirty = nil
		m.unfilteredByName = nil
		m.unfilteredNameDups = nil
		m.mappedUnfiltered = nil
		m.sessionMappedUnfiltered = nil
		m.sessionMappedState = sessionMappedUnknown
		m.unfilteredUntimed = nil
		m.hasUnnamedUntimedTrue = false
		m.hasUnnamedUntimedFalse = false
		m.treesMu.Unlock()
	}

	var newStartup *TreeDb
	var newStartupKeys map[*models.Mock]models.TestModeInfo
	var startupEntries []startupEntry
	if !keepStartupInPlace {
		if m.tierNameIndexEnabled.Load() {
			newStartup = newTreeDbIndexed(customComparator, len(startupInit)+len(explicitStartup))
		} else {
			newStartup = newTreeDbUnindexedWithCap(customComparator, len(startupInit)+len(explicitStartup))
		}
		newStartup.bootBuilt = !m.testFiredThisSet && !m.scopeFiredThisSet
		newStartup.hold(startupHeld)
		newStartupKeys = make(map[*models.Mock]models.TestModeInfo, len(startupInit)+len(explicitStartup))
		startupEntries = make([]startupEntry, 0, len(startupInit)+len(explicitStartup))
		for idx, mk := range startupInit {
			if mk == nil {
				continue
			}
			if mk.TestModeInfo.SortOrder == 0 {
				mk.TestModeInfo.SortOrder = int64(idx) + 1
			}
			startupEntries = append(startupEntries, startupEntry{
				mk:            mk,
				id:            idx,
				baseSortOrder: mk.TestModeInfo.SortOrder,
				isSessionTail: isInitialStaging && !bootCutoff.IsZero() && idx >= bootFilteredCount &&
					(mk.Spec.ReqTimestampMock.IsZero() || !mk.Spec.ReqTimestampMock.Before(bootCutoff)),
			})
		}
	}

	// Build remaining tiers before publishing anything: building stamps
	// tree IDs and sort orders, and one staged mock can sit in more than one
	// tier (startup and session during BaseTime staging), so stamping after
	// a tier went live would write into a mock its readers may be copying.
	filteredBuild := m.buildTier(filteredForTree, true)
	var unfilteredBuild tierBuild
	if !retainUnfiltered {
		if windowedInitial {
			unfilteredBuild = m.buildTierIndexed(windowedInitialItems, false, unfWin.maxFullSortOrder)
		} else {
			unfilteredBuild = m.buildTier(unfilteredForTree, false)
		}
	}
	// The explicit startup slice of a three-tier staging joins the startup
	// tier, stamped after every other tier, as the three-tier call has always
	// stamped it.
	if !keepStartupInPlace {
		for idx, mk := range explicitStartup {
			if mk == nil {
				continue
			}
			if mk.TestModeInfo.SortOrder == 0 {
				mk.TestModeInfo.SortOrder = int64(idx) + 1
			}
			// Tier-local key with an ID offset by a large constant so it cannot
			// collide with the startup IDs above (0..N).
			startupEntries = append(startupEntries, startupEntry{
				mk:            mk,
				id:            1_000_000 + idx,
				baseSortOrder: mk.TestModeInfo.SortOrder,
			})
		}
		populateStartupTree(newStartup, newStartupKeys, startupEntries)
	}

	if fenced {
		// Right before the first tree is published, so a consume of the
		// previous pool flags before the drop or is refused after it, and a
		// parser that is refused reads the new pool on its next try.
		m.dropPreviousSetConsumes()
	}
	var startupNames map[string]struct{}
	if !keepStartupInPlace {
		// The initial staging files every recording in the startup tier, so its
		// startup-init slice names none as the start-up's (startupNames).
		startupNames = make(map[string]struct{}, len(newStartupKeys))
		if !isInitialStaging {
			for _, mk := range startupInit {
				if mk != nil && mk.Name != "" {
					startupNames[mk.Name] = struct{}{}
				}
			}
		}
		for _, mk := range explicitStartup {
			if mk != nil && mk.Name != "" {
				startupNames[mk.Name] = struct{}{}
			}
		}
	}
	var newStagedStartup map[models.Kind][]*models.Mock
	if isInitialStaging && models.StagedAtStagingRegistered() {
		seen := make(map[*models.Mock]struct{})
		for _, list := range [][]*models.Mock{filtered, unfiltered, explicitStartup} {
			for _, mk := range list {
				if mk == nil || !models.IsStagedAtStaging(mk) {
					continue
				}
				if _, dup := seen[mk]; dup {
					continue
				}
				seen[mk] = struct{}{}
				if newStagedStartup == nil {
					newStagedStartup = make(map[models.Kind][]*models.Mock)
				}
				newStagedStartup[mk.Kind] = append(newStagedStartup[mk.Kind], mk)
			}
		}
	}
	if fn := m.beforePublishStartupHook; fn != nil {
		fn()
	}
	// Acquire publishPoolWin.mu before m.treesMu (matching ExactPoolWindow's
	// lock order w.mu -> m.treesMu) so resetting admitted caches, bumping
	// publishGen, and setting published=true happen atomically with
	// publishStartupLocked.
	if publishPoolWin != nil {
		publishPoolWin.mu.Lock()
	}
	m.treesMu.Lock()
	if !keepStartupInPlace {
		// Initial staging files the session pool in the startup tier too; an
		// explicit startup slice may share mocks with it as well.
		m.publishStartupLocked(newStartup, newStartupKeys, startupNames, isInitialStaging || len(explicitStartup) > 0)
	}
	if publishPoolWin != nil && m.poolWin.Load() == publishPoolWin {
		if !keepStartupInPlace {
			publishPoolWin.resetAdmittedStateLocked()
		}
		publishPoolWin.publishGen.Add(1)
		publishPoolWin.published.Store(true)
	}
	newBootPhase := isInitialStaging && !m.testFiredThisSet && !m.scopeFiredThisSet
	endedBootPhase := m.bootPhase.Swap(newBootPhase) && !newBootPhase
	if isInitialStaging {
		m.stagedStartupByKind = newStagedStartup
		m.stagedStartupGen++
	}
	if setBoundary || fenced {
		for _, prev := range m.readThrough.order {
			if prev != nil {
				outgoingKinds[prev.Kind] = struct{}{}
			}
		}
		m.readThrough.clearTables()
	}
	for _, rt := range readThroughIn {
		m.readThrough.upsertKeyWithDigest(rt.mock, rt.key, rt.digest, models.DefaultReadThroughMaxEntries, m.logger)
		outgoingKinds[rt.mock.Kind] = struct{}{}
	}
	m.publishReadThroughPIIMaskedLocked()
	m.treesMu.Unlock()
	if publishPoolWin != nil {
		publishPoolWin.mu.Unlock()
	}
	if !isInitialStaging {
		m.lockRound()
		m.restoreStartupOutsideLocked()
		m.exact.round.mu.Unlock()
	}
	if endedBootPhase && m.exactView() == nil {
		// Written by signalWindowChange, once swapMu is released.
		m.endStartupPhase()
	}
	if !keepStartupInPlace {
		m.clearStartupRestorable()
		if !transitionBootStartup {
			m.startupDeleted.Store(false)
		}
		switch {
		case isInitialStaging:
			if !scope && len(explicitStartup) == 0 && !bootCutoff.IsZero() {
				m.startupBandCutoff = bootCutoff
				m.startupBootFilteredCount = bootFilteredCount
			} else {
				m.startupBandCutoff = time.Time{}
				m.startupBootFilteredCount = 0
			}
		case transitionBootStartup:
			m.startupBandCutoff = firstStart
			m.startupBootFilteredCount = 0
		default:
			if !scope && len(explicitStartup) == 0 && !start.IsZero() && !end.IsZero() && !firstStart.IsZero() {
				m.startupBandCutoff = firstStart
			} else {
				m.startupBandCutoff = time.Time{}
			}
			m.startupBootFilteredCount = 0
		}
	}
	if !isInitialStaging && !scope {
		m.restoreStartupUnscopedLocked(startupEntries, m.StartupCutoff())
	}
	if m.logger != nil && len(startupInit) > 0 {
		m.logger.Debug("routed startup-init mocks into startup tree",
			zap.Int("count", len(startupInit)),
			zap.Time("firstTestWindow", firstStart),
			zap.Bool("initialStaging", isInitialStaging))
	}

	// Wave-3 C1 fix: per-test input slice NEVER leaks into unfiltered.
	// The previous "initial staging" branch used to append filteredForTree
	// into unfilteredForTree so legacy matchers reading only
	// GetSessionMocks / GetUnFilteredMocks could serve bootstrap DB
	// traffic; with the startup tree now rebuilt unconditionally and the
	// GetSessionMocks union shim walking (startup ∪ session), legacy
	// matchers already see the bootstrap mocks via the startup path.
	// Routing per-test into unfiltered on top of that double-counted
	// bootstrap traffic and polluted the strict session tier seen by
	// tier-aware parsers.

	// Publish ONE revision after all three tiers have landed.
	//
	// The three swaps happen in independent treesMu sections — startup above,
	// then filtered, then unfiltered — while the by-kind readers each take
	// treesMu on their own. Bumping after each swap meant the revision
	// published midway was legitimately "current" for a torn state: a consumer
	// that samples the revision, reads the three tiers, and caches its index
	// under that revision could capture test N+1's per-test mocks alongside
	// test N's session mocks and never invalidate it, because the revision it
	// recorded really was the newest at the moment it looked. Every kind-aware
	// parser follows that sample-read-install idiom.
	//
	// Suppressing the inner bumps and publishing once at the end closes the
	// window: any revision a consumer can observe now corresponds to a state
	// where all three tiers agree. Suppression is per-call, not a flag on the
	// manager, so it cannot swallow a concurrent consumer's own bump.
	m.publishFiltered(filteredBuild, false)
	var sessionTouched map[models.Kind]struct{}
	if !retainUnfiltered {
		sessionTouched = m.publishUnfiltered(unfilteredBuild, false)
		if len(unfilteredOutgoingKinds) > 0 {
			if sessionTouched == nil {
				sessionTouched = make(map[models.Kind]struct{}, len(unfilteredOutgoingKinds))
			}
			for k := range unfilteredOutgoingKinds {
				sessionTouched[k] = struct{}{}
			}
		}
		if scope {
			m.unfilteredStaged.Store(false)
		}
	}
	if len(restoredKinds) > 0 {
		if sessionTouched == nil {
			sessionTouched = make(map[models.Kind]struct{}, len(restoredKinds))
		}
		for k := range restoredKinds {
			sessionTouched[k] = struct{}{}
		}
	}

	touchedAll := map[models.Kind]struct{}{}
	if len(m.closedCarryOver) > 0 {
		carryIn = append(carryIn, m.closedCarryOver...)
		m.closedCarryOver = nil
	}
	if carryOn {
		for k := range m.fileCarryOver(oldPerTest, carryIn, filteredForTree, start) {
			touchedAll[k] = struct{}{}
		}
	}
	for _, mk := range filteredForTree {
		if mk != nil {
			touchedAll[mk.Kind] = struct{}{}
		}
	}
	for _, mk := range unfilteredForTree {
		if mk != nil {
			touchedAll[mk.Kind] = struct{}{}
		}
	}
	// The startup tree is swapped in this function without any bump of its own,
	// so its kinds have to be published here or a startup-only kind never
	// invalidates a cached index.
	for _, list := range [][]*models.Mock{startupInit, explicitStartup} {
		for _, mk := range list {
			if mk != nil {
				touchedAll[mk.Kind] = struct{}{}
			}
		}
	}
	// Kinds that were present before this call but are absent from every input
	// slice above. Collected pre-swap; see outgoingKinds.
	for k := range outgoingKinds {
		touchedAll[k] = struct{}{}
	}
	for k := range restoredKinds {
		touchedAll[k] = struct{}{}
	}
	for k := range touchedAll {
		m.bumpRevisionKind(k)
	}
	for k := range sessionTouched {
		m.bumpSessionKind(k)
	}
	m.bumpRevisionAll()
	if !scope && (isInitialStaging || (start.IsZero() && !retainUnfiltered)) {
		m.clearUnscopedSpent()
	}
	m.bumpOutsidePoolRevision()
	if staging {
		staging = false
		m.outsidePoolStaging.Add(-1)
	}
	// What the parsers built of the trees this staging replaced goes with
	// them (WhenRestaged), once every generation moved. A store into the
	// trees or a delete from them lets nothing go: it moves every kind's
	// stored generation, but the parsers' indexes of a kind it did not touch
	// still hold, and what an index of a touched kind keeps is of this set.
	m.letDerivedGo()
	// Index the staged names for counting so MarkMockAsUsed takes the
	// O(1) fast path; a set boundary starts the counts afresh.
	// The startup tier is included: without it a startup-only mock never enters
	// hitIdx, so MarkMockAsUsed on one takes the exclusive-lock slow path,
	// walks the filtered tree, the unfiltered tree and every connection tree,
	// finds nothing and seeds nothing — repeating that walk on every call for a
	// mock whose count never moves. Session and connection mocks copied into
	// startup during BaseTime staging are already covered via unfilteredForTree;
	// the ones that miss are those the startup tier alone holds.
	if retainUnfiltered {
		m.updatePerTestHitIndex(keepStartupInPlace, startupInit, filteredForTree, explicitStartup)
	} else {
		startupForHit := startupInit
		if keepStartupInPlace {
			m.treesMu.RLock()
			stTree := m.startup
			m.treesMu.RUnlock()
			if stTree != nil {
				stTree.rangeValues(func(v interface{}) bool {
					if mk, ok := v.(*models.Mock); ok && mk != nil {
						startupForHit = append(startupForHit, mk)
					}
					return true
				})
			}
		}
		m.rebuildHitIndex(setBoundary, startupForHit, filteredForTree, unfilteredForTree, explicitStartup)
		// Seed prevPerTestHitNames with per-test/startup-only names (excluding
		// unfilteredForTree) so the next retained staging evicts stale per-test
		// entries from hitIdx without allocating an O(U) unfiltered name map.
		perTestCandidates := make(map[string]struct{}, len(filteredForTree)+len(explicitStartup))
		for _, s := range [][]*models.Mock{filteredForTree, explicitStartup} {
			for _, mk := range s {
				if mk != nil && mk.Name != "" {
					perTestCandidates[mk.Name] = struct{}{}
				}
			}
		}
		if isInitialStaging {
			// On initial staging, startupInit = filtered + unfiltered; only
			// filtered mocks are per-test/startup-only candidates.
			for _, mk := range filtered {
				if mk != nil && mk.Name != "" {
					perTestCandidates[mk.Name] = struct{}{}
				}
			}
		} else {
			for _, mk := range startupForHit {
				if mk != nil && mk.Name != "" {
					perTestCandidates[mk.Name] = struct{}{}
				}
			}
		}
		if len(perTestCandidates) > 0 {
			for _, mk := range unfilteredForTree {
				if mk != nil && mk.Name != "" {
					delete(perTestCandidates, mk.Name)
				}
			}
		}
		m.prevPerTestHitNames = perTestCandidates
		// Seed per-connID trees for connection-scoped mocks so
		// GetConnectionMocks takes the O(1) path from the first lookup.
		for _, mk := range unfilteredForTree {
			if mk != nil && mk.TestModeInfo.Lifetime == models.LifetimeConnection {
				m.AddConnectionMock(mk)
			}
		}
	}

	// Wave-3 H3 fix: do NOT publish the BaseTime sentinel as an active
	// window. Runner/Replayer's initial SetMocksWithWindow fires with
	// start=models.BaseTime BEFORE any test runs, solely to stage
	// bootstrap mocks into the startup tree. If we wrote BaseTime into
	// m.windowStart, IsTestWindowActive (which only rejects zero-time)
	// would flip true and tier-routing parsers (Postgres v3 dispatcher)
	// would mis-route bootstrap traffic to the per-test engine — whose
	// per-test tree is empty during initial staging because all filtered
	// input was routed to the startup tree above. Symptom: startup-tier
	// queries (listmonk's first `select count(*) from settings`) get
	// `candidates=0` / KP001 misses even though the mock is present in
	// the startup index.
	//
	// Keep windowStart/windowEnd at their current (zero for a fresh
	// manager) values during initial staging. The next
	// SetMocksWithWindow call — the first real test — overwrites them
	// with real timestamps, at which point IsTestWindowActive becomes
	// true and the dispatcher routes to PerTest as intended.
	//
	// A scope is closed by every staging but the one that opens it, BaseTime
	// staging included: that staging moves the pool to the startup tier, so a
	// test window left open over it would route the test's calls to an empty
	// per-test tier.
	m.windowMu.Lock()
	if !isInitialStaging {
		m.windowStart = start
		m.windowEnd = end
		m.noteWindowStartLocked(start)
	} else {
		// A staging starts what WindowRewinds compares over: the set's first
		// window does not go back from the last set's last one.
		m.rewindFrom = time.Time{}
	}
	m.scopeOpen = scope
	if scope {
		m.testFiredAtomic.Store(true)
	}
	active := m.windowActiveLocked()
	firstFired := m.testFiredThisSet || m.scopeFiredThisSet || m.scopeOpen || active
	var openOwned []*models.Mock
	if active {
		openOwned = filtered
	}
	m.transitionLearnWindow(active, firstFired, openOwned)
	m.windowMu.Unlock()
	m.exact.piiMaskedServed.Store(false)
	m.exact.deliveredFakes.Store(nil)
	// Counter reflects pre-filtering drops for THIS test; legacy
	// match-time filtering in GetFilteredMocksInWindow will add zero
	// now that the tree is pre-filtered, which keeps the semantic
	// ("how many mocks did we drop for this test?") intact across the
	// Phase 3 pre-filter migration.
	atomic.StoreUint64(&m.droppedOutOfWindow, droppedOutOfWindow)
	if (droppedOutOfWindow > 0 || droppedInvalid > 0) && m.logger != nil {
		m.logger.Debug("per-test tree pre-filter summary",
			zap.Uint64("dropped_out_of_window", droppedOutOfWindow),
			zap.Uint64("dropped_invalid_order", droppedInvalid),
			zap.Int("kept_total", len(filteredForTree)),
			zap.Time("windowStart", start),
			zap.Time("windowEnd", end))
	}
	return nil
}

func (m *MockManager) GetUnFilteredMocks() ([]*models.Mock, error) {
	return m.getUnFilteredMocksIn(m.activeReadView())
}

// getUnFilteredMocksIn is GetUnFilteredMocks read in v: the view in force, or the view a call held to
// its mark was read in (heldScope.readView); nil with exact serving off.
func (m *MockManager) getUnFilteredMocksIn(v *exactView) ([]*models.Mock, error) {
	m.noteBareStartRead(v)
	m.treesMu.RLock()
	tree := m.unfiltered
	m.treesMu.RUnlock()
	// Under exact serving only what the view shows of each tier is read
	// (shownOf): reusable narrows it as it narrowed the tier's values.
	if v != nil {
		return m.exactReusableTreeIn(v, tierSlotUnfiltered, "", tree, "", m.startupTree(), "", true), nil
	}
	results := make([]*models.Mock, 0, 128)
	hideUnscoped := m.hidesUnscopedSpent()
	tree.rangeValues(func(v interface{}) bool {
		if mock, ok := v.(*models.Mock); ok && mock != nil && (!hideUnscoped || !m.isUnscopedSpent(mock.Name)) {
			results = append(results, mock)
		}
		return true
	})
	return results, nil
}

// SetMocksWithWindowThreeTier is the three-pool variant of
// SetMocksWithWindow. It accepts an EXPLICIT startup pool (third
// argument) pre-partitioned by the core filter layer (see
// FilterByTimeStampThreeTier), in addition to the familiar
// filtered+unfiltered pair. This lets callers that have already done
// the Lifetime-aware partition avoid relying on SetMocksWithWindow's
// internal firstWindowStart/BaseTime heuristic to re-derive the
// startup tier from the union of filtered+unfiltered.
//
// Semantic equivalence to SetMocksWithWindow:
//   - `filtered` lands in the per-test tree after window containment
//     (same pre-filter the legacy entry does).
//   - `unfiltered` lands in the session (unfiltered) tree.
//   - `startup` joins the dedicated startup tree, AFTER the internal
//     BaseTime/firstWindowStart heuristic has routed `filtered` and
//     `unfiltered` into it, under keys offset so the two cannot collide.
//     The heuristic still fires so legacy callers that pass a nil
//     startup slice still get the automatic startup-preservation
//     behaviour for mocks inside `filtered` whose req < firstStart.
//
// Integrations that don't emit LifetimeConnection mocks (HTTP, generic,
// gRPC, Kafka, etc.) can pass nil for `startup` and get behaviour
// identical to SetMocksWithWindow.
func (m *MockManager) SetMocksWithWindowThreeTier(filtered, unfiltered, startup []*models.Mock, start, end time.Time) {
	m.rearmMu.Lock()
	defer m.rearmMu.Unlock()
	m.keepRunOnlyForAnExactStartUp(start)
	// The run's place moves once the window is visible.
	defer m.placeWindowAt(start)
	// Signal once everything below has landed, startup additions included.
	defer m.signalWindowChange()
	m.swapMu.Lock()
	defer m.swapMu.Unlock()
	ownForStaging(&filtered, &unfiltered, &startup)
	// The legacy staging rebuilds the startup tree with the
	// BaseTime/firstWindowStart heuristic applied to the filtered/unfiltered
	// inputs, and adds the explicit `startup` slice to it: connection-scoped
	// mocks the caller partitioned that the heuristic can't derive on its
	// own. The slice is stamped, filed and indexed for counting with the
	// rest of the staging, before any tier is published.
	m.setMocksWithWindowLocked(filtered, unfiltered, startup, start, end, false)
	m.RegisterStartupBackgroundMocks(startup)
	m.RegisterRecordedBackgroundMocks(unfiltered)
}

// GetSessionMocks returns the UNION of startup-tier and session-tier
// mocks. Wave 2 split the old "session pool" into two disjoint tiers
// (startup: recorded before the first test window fired; session:
// reusable across tests) but most parsers still call this accessor, so
// the method stays as a backward-compat shim.
//
// Deprecated: v3 and any new tier-aware parser should call
// GetStartupMocks + GetSessionScopedMocks directly. This method returns
// the union (startup + session) exclusively for parsers that have not
// yet migrated. The order is startup-first so matchers that iterate in
// order still see bootstrap traffic before regular session mocks, which
// matches pre-wave-2 behaviour.
//
// N-R1 fix: during Runner/Replayer's initial BaseTime staging call the
// startup tree is deliberately over-populated with the full unfiltered
// slice (to keep session-tagged bootstrap DDL like listmonk's
// `DROP TYPE IF EXISTS` reachable by the dispatcher's StartupTransactional
// engine before the first test fires — see the isInitialStaging branch
// in SetMocksWithWindow). That means the SAME *Mock pointer lives in
// both m.startup and m.unfiltered during the pre-first-test window, and
// a naive concat here would double-count it in the union — skewing
// consumedIndex accounting on the one replay path that
// matters most (Flyway + HikariCP + ORM boot). Dedup by pointer
// identity before returning. At steady state (post-first-test) the
// trees are disjoint and the dedup is a free no-op (zero duplicate
// insertions into the seen-set).
func (m *MockManager) GetSessionMocks() ([]*models.Mock, error) {
	return m.getSessionMocksIn(m.exactView())
}

// getSessionMocksIn is GetSessionMocks read in v: the view in force, or the view a call held to
// its mark was read in (heldScope.readView); nil with exact serving off.
//
// When exact serving is active (v != nil), the session list is built once per
// view generation under v.sessionBuildMu and shared read-only (clipped to
// [:len:len]) across concurrent callers via v.sessionCache so bursts of
// concurrent connections (e.g. generic.newPrefixTrackerFromMode) never contend
// on v.mu inside exactView.unanswered or repeatedly re-sort the full pool.
func (m *MockManager) getSessionMocksIn(v *exactView) ([]*models.Mock, error) {
	m.noteBareStartRead(v)
	if v.canUseReadCache() {
		key := m.sessionMocksKeyFor(v)
		if !key.viewBusy && !key.outsideBusy {
			if snap := v.sessionCache.Load(); snap != nil && snap.key == key {
				if exactViewVerify.Load() {
					if want, err := m.buildSessionMocksIn(v); err == nil && m.sessionMocksKeyFor(v) == key {
						verifyExactRead("sessionMocks", want, snap.mocks)
					}
				}
				return snap.mocks, nil
			}
		}
		v.sessionBuildMu.Lock()
		key = m.sessionMocksKeyFor(v)
		if !key.viewBusy && !key.outsideBusy {
			if snap := v.sessionCache.Load(); snap != nil && snap.key == key {
				v.sessionBuildMu.Unlock()
				if exactViewVerify.Load() {
					if want, err := m.buildSessionMocksIn(v); err == nil && m.sessionMocksKeyFor(v) == key {
						verifyExactRead("sessionMocks", want, snap.mocks)
					}
				}
				return snap.mocks, nil
			}
		}
		out, err := m.buildSessionMocksIn(v)
		if err == nil {
			if len(out) > 0 {
				out = out[:len(out):len(out)]
			}
			if !key.viewBusy && !key.outsideBusy && m.sessionMocksKeyFor(v) == key {
				v.sessionCache.Store(&sessionMocksSnap{key: key, mocks: out})
			}
		}
		v.sessionBuildMu.Unlock()
		return out, err
	}
	return m.buildSessionMocksIn(v)
}

func (m *MockManager) buildSessionMocksIn(v *exactView) ([]*models.Mock, error) {
	startup, err := m.getStartupMocksIn(v)
	if err != nil {
		return nil, err
	}
	// Under exact serving when the startup tree is non-nil, getStartupMocksIn
	// already computes the union of startup and unfiltered tiers (v.reusable),
	// so getSessionScopedMocksIn contains no mocks absent from startup. Skip
	// the duplicate reusable walk unless startup is empty or walk-oracle mode
	// is active.
	var session []*models.Mock
	if v == nil || tierReadsWalk.Load() || len(startup) == 0 {
		session, err = m.getSessionScopedMocksIn(v)
		if err != nil {
			return nil, err
		}
	}
	// Under exact serving the open test's unanswered mocks lead the union:
	// it is every mock a parser that reads nothing else may serve.
	if v != nil {
		if owned := v.unanswered(""); len(owned) > 0 {
			joined := make([]*models.Mock, 0, len(owned)+len(startup))
			joined = append(joined, owned...)
			joined = append(joined, startup...)
			startup = joined
		}
	}
	if len(startup) == 0 {
		return session, nil
	}
	// Pointer-identity dedup. Map-with-struct{}-value keyed on *Mock is
	// cheaper than a slice-scan per candidate because the worst case
	// (initial staging with N ~ 10^2 startup mocks, M ~ 10^2 session
	// mocks, each pointer shared) would be O(N*M) under the naive
	// form. The map keeps it O(N+M) with one allocation.
	out := make([]*models.Mock, 0, len(startup)+len(session))
	seen := make(map[*models.Mock]struct{}, len(startup)+len(session))
	for _, mk := range startup {
		if mk == nil {
			continue
		}
		if _, dup := seen[mk]; dup {
			continue
		}
		seen[mk] = struct{}{}
		out = append(out, mk)
	}
	for _, mk := range session {
		if mk == nil {
			continue
		}
		if _, dup := seen[mk]; dup {
			continue
		}
		seen[mk] = struct{}{}
		out = append(out, mk)
	}
	return out, nil
}

// MockCursorIndex returns the record-ordered position to serve for the request
// identified by key, given n recorded responses for it, WITHOUT advancing. It
// returns min(cursor, n-1), so once a request has been replayed more times than
// it was recorded it saturates on the LAST recorded response instead of missing
// — which keeps fixture re-reads (the same row read many times, recorded once)
// working while a genuine stateful sequence (1,2,3) is served in order. The
// caller advances via AdvanceMockCursor only once the response is actually
// served (a successful claim), so a failed/retried match does not skip a
// recorded response. Session-scoped: the cursor map is cleared per test-set
// (ResetStatefulCursors). Under exact serving a key's cursor is the pool
// slice's between tests and the open test's own in a test (cursorSlotIn). The
// map also keeps the HTTP walks' served marks, one per reusable recording
// under a key of its own (n = 2: served or not), which reset with the
// cursors. Satisfies the matcher's optional cursor
// interface; parsers that do not type-assert it are unaffected.
func (m *MockManager) MockCursorIndex(key string, n int) int {
	return m.cursorIndexInView(m.exactView(), key, n)
}

// cursorIndexAt is MockCursorIndex at a cursor slot already resolved
// (cursorSlotIn, backgroundCursorKey). A slot of a test view no longer in
// force reads where its test's calls left it (closeTestCursors), so a call
// read in the test and walked after it ended answers what it would have
// answered before; once the next set is staged, 0.
func (m *MockManager) cursorIndexAt(slot cursorSlot, n int) int {
	if n <= 1 {
		// Zero or one recorded response: always the first (only) one — identical
		// to the legacy reuse behaviour, no cursor state needed.
		return 0
	}
	m.cursorMu.Lock()
	defer m.cursorMu.Unlock()
	if slot.gen != 0 {
		return clampCursor(m.testCursors[slot.gen][slot.key], n)
	}
	return clampCursor(m.cursors[slot.key], n)
}

// AdvanceMockCursor moves the cursor for key one past servedIdx — the index the
// caller actually served — taking the MAX with the current cursor so it is
// monotonic and idempotent. Advancing from the served index (not current+1)
// means two concurrent identical requests that both peeked the same index and
// both served it settle the cursor to servedIdx+1 rather than jumping two,
// which would skip a recorded response. Stored value tops out at n (reads clamp
// to n-1), so a hot repeated request never grows it unbounded. Call it only
// after the chosen response was actually served. Under exact serving it
// resolves the view again: a caller that peeks and commits across a view
// install reads one view for both (SequenceView).
func (m *MockManager) AdvanceMockCursor(key string, servedIdx, n int) {
	m.advanceCursorAt(cursorSlotIn(m.exactView(), key), servedIdx, n)
}

// advanceCursorAt is AdvanceMockCursor at a cursor slot already resolved
// (cursorSlotIn, backgroundCursorKey). A commit to a test view no longer in
// force moves that test's own sequence, which only calls read in the test
// walk (closeTestCursors): two calls read in the test and walked after its
// end answer in record order, wherever the end lands between them. Once the
// next set is staged it moves nothing.
func (m *MockManager) advanceCursorAt(slot cursorSlot, servedIdx, n int) {
	if n <= 1 {
		return
	}
	m.cursorMu.Lock()
	defer m.cursorMu.Unlock()
	cursors := m.cursors
	if slot.gen != 0 {
		var open bool
		if cursors, open = m.testCursors[slot.gen]; !open {
			return
		}
	} else if cursors == nil {
		m.cursors = make(map[string]int)
		cursors = m.cursors
	}
	next := servedIdx + 1
	if cur := cursors[slot.key]; cur > next {
		next = cur
	}
	if next > n {
		next = n
	}
	cursors[slot.key] = next
}

// Spend records that the test which kept the named per-test recordings of
// stateful dependencies for its repeats is over (integrations.SpentReader).
func (m *MockManager) Spend(names ...string) {
	if len(names) == 0 {
		return
	}
	m.spentMu.Lock()
	defer m.spentMu.Unlock()
	if m.spent == nil {
		m.spent = make(map[string]struct{}, len(names))
	}
	for _, n := range names {
		m.spent[n] = struct{}{}
	}
}

// Spent reports whether mk is a per-test recording a test kept for its
// repeats and is over with (Spend), or a single-use recording spent outside
// any open test scope in mock replay.
func (m *MockManager) Spent(mk *models.Mock) bool {
	if mk == nil {
		return false
	}
	if m.unscopedHidden(mk) {
		return true
	}
	m.spentMu.RLock()
	defer m.spentMu.RUnlock()
	_, spent := m.spent[mk.Name]
	return spent
}

// resetPerTestCursors drops every per-test stateful cursor
// (models.IsPerTestSequenceKey), and keeps the reusable ones, whose
// sequences run across tests.
func (m *MockManager) resetPerTestCursors() {
	m.cursorMu.Lock()
	defer m.cursorMu.Unlock()
	for k := range m.cursors {
		if models.IsPerTestSequenceKey(k) {
			delete(m.cursors, k)
		}
	}
	m.kept = nil
	m.keptGen++
	m.usedUp = nil
	m.scopeUsed = nil
}

// NoteTestBegun records that at least one non-suite test has begun in the
// current set. Distinct from scopeFiredThisSet so app-start re-arming rules
// remain unchanged.
func (m *MockManager) NoteTestBegun() {
	if m == nil {
		return
	}
	m.testBegunThisSet.Store(true)
}

func (m *MockManager) clearTestBegun() {
	if m == nil {
		return
	}
	m.testBegunThisSet.Store(false)
}

func (m *MockManager) noteScopeUsed(key string) {
	if m == nil || key == "" {
		return
	}
	m.cursorMu.Lock()
	if m.scopeUsed == nil {
		m.scopeUsed = make(map[string]struct{})
	}
	m.scopeUsed[key] = struct{}{}
	m.cursorMu.Unlock()
}

func (m *MockManager) isScopeUsed(key string) bool {
	if m == nil || key == "" {
		return false
	}
	m.cursorMu.Lock()
	defer m.cursorMu.Unlock()
	if _, ok := m.kept[key]; ok {
		return true
	}
	if _, ok := m.usedUp[key]; ok {
		return true
	}
	if _, ok := m.scopeUsed[key]; ok {
		return true
	}
	return false
}

// holdUsedUp records that the recording key names (a scope and a name) was
// consumed in that scope, as DeleteFilteredMock records a delete: false when
// it already was. The revisions move as a delete moves them, so a parser that
// caches what it read reads again.
func (m *MockManager) holdUsedUp(key string, kind models.Kind) bool {
	m.cursorMu.Lock()
	if _, held := m.usedUp[key]; held {
		m.cursorMu.Unlock()
		return false
	}
	if m.usedUp == nil {
		m.usedUp = make(map[string]struct{})
	}
	m.usedUp[key] = struct{}{}
	m.cursorMu.Unlock()
	m.bumpRevisionKind(kind)
	m.bumpRevisionAll()
	return true
}

// usedUpKeys returns whether a recording, by key, is held used up
// (holdUsedUp): nil when none is. It reads a copy, taken under one lock.
func (m *MockManager) usedUpKeys() func(key string) bool {
	m.cursorMu.Lock()
	defer m.cursorMu.Unlock()
	return snapshotKeys(m.usedUp)
}

// spentNames returns whether a recording, by name, is spent (Spend): nil
// when none is. It reads a copy, taken under one lock.
func (m *MockManager) spentNames() func(name string) bool {
	m.spentMu.RLock()
	defer m.spentMu.RUnlock()
	return snapshotKeys(m.spent)
}

// snapshotKeys returns a lookup in a copy of set, or nil when set is empty.
func snapshotKeys(set map[string]struct{}) func(string) bool {
	if len(set) == 0 {
		return nil
	}
	cp := make(map[string]struct{}, len(set))
	for k := range set {
		cp[k] = struct{}{}
	}
	return func(k string) bool {
		_, ok := cp[k]
		return ok
	}
}

// KeepForRepeats records that an exact match kept the recording key names for
// its test's byte-identical repeats (integrations.RepeatKeeper).
func (m *MockManager) KeepForRepeats(key string) {
	m.cursorMu.Lock()
	defer m.cursorMu.Unlock()
	if m.kept == nil {
		m.kept = make(map[string]struct{})
	}
	m.kept[key] = struct{}{}
}

// KeptForRepeats returns whether an exact match kept a recording, by key, for
// its test's repeats since the last staging: nil when none is. It reads a
// copy, taken under one lock.
func (m *MockManager) KeptForRepeats() func(key string) bool {
	m.cursorMu.Lock()
	defer m.cursorMu.Unlock()
	return snapshotKeys(m.kept)
}

// ClaimForRepeats keeps mk, the open test's own per-test recording, for its
// test's byte-identical repeats and marks it used, when no consume kept it
// yet (integrations.RepeatClaimer). It is false, keeping nothing, for a mock
// of an earlier set, one that is not the open test's own (OwnedByOpenTest),
// one already kept, and one the store cannot mark used (an unnamed mock).
//
// The mark runs after the keep, outside the staging's lock (the mark door
// can take that lock for read itself, and a second read lock waits behind a
// staging queued for the write lock), so a staging may land between them:
// the store then refuses to mark the earlier staging's copy used, and the
// claim takes back only its own keep (unkeep), never a later claim's of the
// same name.
func (m *MockManager) ClaimForRepeats(mk models.Mock) bool {
	gen, ok := m.keepOwned(&mk)
	if !ok {
		return false
	}
	if m.testHookMark != nil {
		m.testHookMark()
	}
	if m.MarkMockAsUsed(mk) {
		return true
	}
	m.unkeep(mk.Name, gen)
	return false
}

// keepOwned keeps mk for its test's repeats when it is of this set, the open
// test's own, and not kept yet, and returns the kept generation (keptGen) it
// kept in. It decides holding swapMu, which every staging holds while it
// drops what was kept and swaps the trees and the window: no staging lands
// from the set check's read through the keep, so a consume of one test's
// recording that straddles the next test's staging keeps nothing for that
// test, and a copy of the previous set's pool read before the next set's
// fenced staging (ArmSetFence) keeps nothing for the new set.
func (m *MockManager) keepOwned(mk *models.Mock) (uint64, bool) {
	m.swapMu.RLock()
	defer m.swapMu.RUnlock()
	if m.stalePooledRead(mk, m.testHookSetRead) || !m.ownedByOpenTest(mk, m.testHookOwnerRead) {
		return 0, false
	}
	m.cursorMu.Lock()
	defer m.cursorMu.Unlock()
	if _, kept := m.kept[mk.Name]; kept {
		return 0, false
	}
	if m.kept == nil {
		m.kept = make(map[string]struct{})
	}
	if m.testHookKeep != nil {
		m.testHookKeep()
	}
	m.kept[mk.Name] = struct{}{}
	return m.keptGen, true
}

// unkeep takes back the keep of name a claim made in the kept generation
// gen, once the store refused to mark the recording used. It decides under
// cursorMu, which every staging holds while it drops what was kept and moves
// keptGen: in gen the name's keep is this claim's (keepOwned keeps a name
// once), and after a staging it is not this claim's to take back.
func (m *MockManager) unkeep(name string, gen uint64) {
	m.cursorMu.Lock()
	defer m.cursorMu.Unlock()
	if m.keptGen == gen {
		delete(m.kept, name)
	}
}

// OwnedByOpenTest reports whether mk is the open test's own recording
// (integrations.TestOwner): a test is open (IsTestWindowActive) and mk is in
// the per-test pool served for it: under exact serving, the test's mapping
// (ServeExactTest); else the per-test tier, by the test's recorded window when
// it has one, as GetPerTestMocksInWindow serves it: a call of the window, or
// one in flight when the test began (inFlightAtStart), or one the edge rule
// gives the window. With no test open (the
// staging before the first test, between tests, or a replay that opens none)
// no mock is.
func (m *MockManager) OwnedByOpenTest(mk *models.Mock) bool {
	return m.ownedByOpenTest(mk, nil)
}

// ownedByOpenTest is OwnedByOpenTest. read, when not nil, runs once the check
// read the open test, its window and its pool, as it returns: keepOwned's
// test hook at the point the claim's owner is decided.
func (m *MockManager) ownedByOpenTest(mk *models.Mock, read func()) bool {
	if mk == nil {
		return false
	}
	if read != nil {
		defer read()
	}
	if v := m.exactView(); v != nil {
		// The open test's test mocks (ServeExactTest), by name: its index
		// is fixed when the view is made.
		_, owned := v.index[mk.Name]
		return v.test != "" && owned
	}
	m.windowMu.RLock()
	active := m.windowActiveLocked()
	start, end := m.windowStart, m.windowEnd
	m.windowMu.RUnlock()
	if !active {
		return false
	}
	m.treesMu.RLock()
	tree := m.filtered
	m.treesMu.RUnlock()
	if !tree.holds(mk.TestModeInfo, mk) {
		return false
	}
	if start.IsZero() || end.IsZero() {
		return true
	}
	windows := m.testWindows.Load()
	gapFrom, hasGap := windows.GapBefore(start)
	return inRecordedWindow(mk, start, end, gapFrom, hasGap, windows)
}

// InFlightIntoOpenTest reports whether mk was in flight when the open test
// began: its request recorded outside the test's window, in the gap before it,
// and answered inside it (inFlightAtStart), which the windowed read serves as
// the test's own (integrations.InFlightOwner). Under exact serving, where the
// manager holds no window, it is one of the open test's mocks the pool view
// before it served as in flight (ServeExactPool's ahead, exactView.inFlight):
// its mapping gives it the test, and the replay named it so. No mock is with
// no test open, in the gap itself.
func (m *MockManager) InFlightIntoOpenTest(mk *models.Mock) bool {
	if mk == nil {
		return false
	}
	if v := m.exactView(); v != nil {
		return v.test != "" && v.inFlight[mk.Name]
	}
	m.windowMu.RLock()
	active := m.windowActiveLocked()
	start, end := m.windowStart, m.windowEnd
	m.windowMu.RUnlock()
	req, res := mk.Spec.ReqTimestampMock, mk.Spec.ResTimestampMock
	if !active || start.IsZero() || end.IsZero() || req.IsZero() || res.IsZero() {
		return false
	}
	if place := models.PlaceOf(mk); !place.Before(start) && !place.After(end) {
		return false
	}
	gapFrom, hasGap := m.testWindows.Load().GapBefore(start)
	return inFlightAtStart(mk, req, res, gapFrom, start, hasGap)
}

// inRecordedWindow is GetFilteredMocksInWindow's test of one mock against a
// test's recorded window [start, end]: placed inside it (models.PlaceOf: its
// request, or its answer for a mock placed at its answer), in flight when
// the test began (inFlightAtStart, with gapFrom and hasGap the window's
// models.WindowSchedule.GapBefore), given to it by the edge rule
// (models.WindowSchedule.EdgeOwnedBy over windows, the recorded windows;
// nil: none), or no recorded times. A mock whose response is stamped before
// its request is in no window, as that read leaves it out, but under the
// proven switch, where the read keeps it (pkg.LeaveOutAnsweredBeforeAsked).
func inRecordedWindow(mk *models.Mock, start, end, gapFrom time.Time, hasGap bool, windows *models.WindowSchedule) bool {
	req, res := mk.Spec.ReqTimestampMock, mk.Spec.ResTimestampMock
	if req.IsZero() || res.IsZero() {
		return true
	}
	if res.Before(req) && !provenswitch.On() {
		return false
	}
	if place := models.PlaceOf(mk); !place.Before(start) && !place.After(end) {
		return true
	}
	return inFlightAtStart(mk, req, res, gapFrom, start, hasGap) || windows.EdgeOwnedBy(mk, start, end)
}

// clampCursor bounds a stored cursor to the last valid index [0, n-1].
func clampCursor(cur, n int) int {
	if cur > n-1 {
		return n - 1
	}
	if cur < 0 {
		return 0
	}
	return cur
}

// ResetStatefulCursors drops every per-request stateful cursor so the next
// stateful sequence starts from its first recorded response. The agent calls it
// once per test-set (on the staging call) via the StatefulCursorResetter
// capability, so a sequence spans a whole test-set but does not carry across
// sets. An ended test's frozen cursors (closeTestCursors) are dropped. Safe
// to call when no cursors exist.
func (m *MockManager) ResetStatefulCursors() {
	m.cursorMu.Lock()
	m.cursors = nil
	for gen := range m.closedTests {
		delete(m.testCursors, gen)
	}
	m.closedTests = nil
	for gen := range m.testCursors {
		m.testCursors[gen] = make(map[string]int)
	}
	m.cursorMu.Unlock()
}

// SeedStatementCatalog replaces the stored set's statement catalog: the first
// recorded mock of each statement its on-disk store holds
// (DiskMocks.LoadStatements), none for a set with no on-disk store. They go in
// no tree: a parser reads them only to
// answer a prepare (StatementCatalog), and no match or consume ever reaches
// them, so a statement recorded inside a test is described at app start
// without its answer being served there.
func (m *MockManager) SeedStatementCatalog(mocks []*models.Mock) {
	byKind := make(map[models.Kind][]*models.Mock)
	for _, mk := range mocks {
		if mk != nil {
			byKind[mk.Kind] = append(byKind[mk.Kind], mk)
		}
	}
	m.statementsMu.Lock()
	m.statements = byKind
	m.statementsMu.Unlock()
}

// StatementCatalog returns the stored set's statement catalog's mocks of kind, in
// recorded order. Satisfies the parsers' optional
// integrations.StatementCatalog capability. The mocks are shared: a caller
// reads them and never changes them.
func (m *MockManager) StatementCatalog(kind models.Kind) []*models.Mock {
	m.statementsMu.RLock()
	defer m.statementsMu.RUnlock()
	return m.statements[kind]
}

// Variables returns the table of the test variables this replay has bound.
// Satisfies the matchers' optional integrations.VariableStore capability.
// Between tests it is the ended test's: a call of the gap reads and binds in
// it, but for the next test's calls in flight (InAheadScope).
func (m *MockManager) Variables() *variables.Table {
	return &m.vars
}

// AheadVariables is the table the next test's calls in flight bind in, when
// the gap before it answers them under exact serving (ServeExactPool's ahead):
// the next test's scope, begun early, carried into it as it begins
// (StartVariables). Satisfies integrations.VariableScopes.
func (m *MockManager) AheadVariables() *variables.Table {
	return &m.aheadVars
}

// InAheadScope reports whether a call mk answers binds in AheadVariables: mk
// is one of the next test's calls in flight the pool view answers, between
// tests under exact serving. Satisfies integrations.VariableScopes.
func (m *MockManager) InAheadScope(mk *models.Mock) bool {
	if mk == nil {
		return false
	}
	v := m.exactView()
	if v == nil || v.test != "" || len(v.owned) == 0 {
		return false
	}
	_, ahead := v.index[mk.Name]
	return ahead
}

// StartVariables begins a test's variables (variables.Table.Start) with the
// values its test case's request gave bound, and, under exact serving, the
// bindings the answers of its calls in flight made in the gap before it
// (exactView.carried, aheadVars), after the given ones: a given value wins.
//
// Begun after the test's mocks went live, a call one of them answers between
// the two binds in no scope of the test's: a replay opens a test with its
// variables in one step (OpenExactTest, OpenTestWithWindow).
func (m *MockManager) StartVariables(given []models.VariableBinding) {
	m.vars.StartCarrying(given, m.carriedInto(m.exactView()))
	m.aheadVars.Reset()
}

// carriedInto is what the answers of test view v's calls in flight bound in
// the gap before it (exactView.carried, aheadVars): the bindings its
// variables begin carrying. None for a view that is not a test's.
func (m *MockManager) carriedInto(v *exactView) []models.VariableBinding {
	if v == nil || v.test == "" || len(v.carried) == 0 {
		return nil
	}
	var carry []models.VariableBinding
	for _, b := range m.aheadVars.Snapshot() {
		if v.carried[b.Mock] {
			carry = append(carry, b)
		}
	}
	return carry
}

// OpenTestWithWindow stages a test's window as SetMocksWithWindow does, and
// begins the test's variables (StartVariables) with given bound, in the same
// step (variables.Table.StartOpening): no call the window's mocks answer
// binds before them. Opened in two steps, a call of a set's first test
// answered between them bound in the run's, which every later test of the
// set reads (NewVariableSet).
func (m *MockManager) OpenTestWithWindow(filtered, unfiltered []*models.Mock, start, end time.Time, given []models.VariableBinding) {
	m.rearmMu.Lock()
	defer m.rearmMu.Unlock()
	m.keepRunOnlyForAnExactStartUp(start)
	carry := m.carriedInto(m.exactView())
	m.vars.StartOpening(func() { m.setMocksWithWindow(filtered, unfiltered, start, end) }, given, carry)
	m.aheadVars.Reset()
}

// OpenTestFilteredWithWindow stages a test's per-test window while retaining
// the already-staged unfiltered tier and begins its variables in the same step.
// Returns false without mutating trees, window, or variables if retention can
// no longer be honored under swapMu.
func (m *MockManager) OpenTestFilteredWithWindow(filtered []*models.Mock, start, end time.Time, given []models.VariableBinding) bool {
	m.rearmMu.Lock()
	defer m.rearmMu.Unlock()
	carry := m.carriedInto(m.exactView())
	opened := m.vars.TryStartOpening(func() bool {
		return m.setMocksWithWindowRetainingOptions(filtered, nil, start, end, true, false) == nil
	}, given, carry)
	if !opened {
		return false
	}
	m.aheadVars.Reset()
	return true
}

// OpenTestFilteredWithMappingWindow stages a mapping-mode test's per-test
// window while retaining the already-staged unfiltered tier (updating only
// IsFiltered for S_true Δ T) and begins its variables in the same step.
// Returns false without opening variables (marking unfilteredDeleted on
// mid-delta error so the caller falls back cleanly to a full stage) if
// retention cannot be honored under swapMu.
func (m *MockManager) OpenTestFilteredWithMappingWindow(filtered []*models.Mock, mockMapping []string, start, end time.Time, given []models.VariableBinding) bool {
	m.rearmMu.Lock()
	defer m.rearmMu.Unlock()
	carry := m.carriedInto(m.exactView())
	opened := m.vars.TryStartOpening(func() bool {
		return m.setMocksWithWindowRetainingOptionsMapping(filtered, nil, start, end, true, false, true, mockMapping) == nil
	}, given, carry)
	if !opened {
		return false
	}
	m.aheadVars.Reset()
	return true
}

// OpenTestWithWindowRetainingStartup stages a test's per-test window while
// retaining the already-staged startup tier (and optionally the unfiltered
// tier) and begins its variables in one step.
func (m *MockManager) OpenTestWithWindowRetainingStartup(filtered, unfiltered []*models.Mock, start, end time.Time, given []models.VariableBinding, retainUnfiltered bool) error {
	m.rearmMu.Lock()
	defer m.rearmMu.Unlock()
	carry := m.carriedInto(m.exactView())
	retErr := agent.ErrStartupNotRetained
	opened := m.vars.TryStartOpening(func() bool {
		retErr = m.setMocksWithWindowRetainingOptions(filtered, unfiltered, start, end, retainUnfiltered, true)
		return retErr == nil
	}, given, carry)
	if !opened {
		return retErr
	}
	m.aheadVars.Reset()
	return nil
}

// BoundVariables is the test variables the current test (or the one that just
// ended, between tests) has bound: never what the next test's calls in flight
// bound in the gap.
func (m *MockManager) BoundVariables() []models.VariableBinding {
	return m.vars.Snapshot()
}

// ResetVariables forgets every binding of the test's scope, and the gap's.
// The run's stay (NewVariableSet).
func (m *MockManager) ResetVariables() {
	m.vars.Reset()
	m.aheadVars.Reset()
}

// NewVariableSet begins a test set's variables, as the set's mocks are set
// up (Proxy.Mock, under the proven switch, beside the learn step's
// Tracker.NewSet): every binding of the previous set is forgotten, its run's
// too, and what this set's start-up binds before its first test begins is
// the run's (variables.Table.KeepRun) when the start-up is served exactly
// (keepRunOnlyForAnExactStartUp), which every test of the set reads,
// as does the scope the next test's calls in flight bind in before it
// begins (AheadVariables). A test's own bindings stay its own: each test
// begins with none of the test before it (StartVariables, ResetVariables).
//
// What the ending set had bound is kept, with the trails and tests its
// scope table gave (scopeEnded), for its calls keploy decides after
// (BoundValuesIn): every call marked in a staging up to now is that set's.
// It is kept in the step the table forgets it (variables.Table.
// NewSetKeeping), so a call of the ending set decided while the set
// switches reads its set's, as at once. A new set begun again with no
// staging since the last (the replay's re-registration of a set's mocks
// before it stages them) keeps the set kept then: each set's first staging
// starts an epoch, so no test of the set begun since has opened, and the
// calls marked up to now are still the set's before.
func (m *MockManager) NewVariableSet() {
	m.vars.NewSetKeeping(m.keepBound)
	if m.testHookSetSwitch != nil {
		m.testHookSetSwitch()
	}
	m.vars.KeepRun()
	m.aheadVars.NewSet()
	m.aheadVars.ReadRunOf(&m.vars)
}

// keepBound keeps vars, what the ending set had bound, with the trails and
// tests its scope table gave (scopeEnded), as the set the calls marked up to
// now read (boundKept). It runs under the variable table's lock, before the
// table forgets vars (NewVariableSet).
func (m *MockManager) keepBound(vars *variables.SetBound) {
	scope := m.scopeEnded.Swap(nil)
	m.swapMu.Lock()
	defer m.swapMu.Unlock()
	k := &boundKept{vars: vars, upTo: m.stagingEpoch.Load()}
	if scope != nil {
		k.scope = scope.scopeTrails
	}
	if prev := m.boundKept.Load(); prev != nil {
		if prev.upTo == k.upTo {
			return
		}
		k.after, k.older = prev.upTo, true
	}
	m.boundKept.Store(k)
}

// trailsCleared is a scope table's trails and tests as the session reset
// cleared them (scopeEnded), and the staging epoch they were cleared in
// (upTo): the trails a call marked up to then reads (BoundValuesIn).
type trailsCleared struct {
	scopeTrails
	upTo uint64
}

// scopeTrails is a scope table's trails (SetPoolTrails) and tests
// (SetPoolTests), as TrailOf reads them; nil: none sent.
type scopeTrails struct {
	trails *map[string]string
	tests  *poolTests
}

// boundKept is the bound values of a set whose variables a new set forgot
// (NewVariableSet), as a background miss reads them (integrations.
// BoundValues, through keptFor): what its table had bound (vars) and its scope
// table's trails (scope), for the calls marked in a staging epoch after
// after (any, where older is false) and up to upTo.
type boundKept struct {
	vars        *variables.SetBound
	scope       scopeTrails
	upTo, after uint64
	older       bool
}

// keptFor is k as a call marked in test's view, with the variable scope
// numbered scope in force (scoped: the mark keeps one), reads it (Own: that
// scope's, variables.SetBound.OwnIn; test's, variables.SetBound.OwnOf, for
// a mark that keeps none).
type keptFor struct {
	k      *boundKept
	test   string
	scope  uint64
	scoped bool
}

func (r keptFor) Own() []variables.Binding {
	if r.scoped {
		return r.k.vars.OwnIn(r.scope)
	}
	return r.k.vars.OwnOf(r.test)
}

func (r keptFor) EndedOf(test string) []variables.Binding { return r.k.vars.EndedOf(test) }
func (r keptFor) TrailOf(mock string) learn.Trail         { return trailIn(r.k.scope, mock) }
func (r keptFor) LookupOf(test, name string) (variables.Binding, bool, bool) {
	return r.k.vars.LookupOf(test, name)
}

// BoundValuesIn returns the bound values of the set the call was marked in
// (integrations.RoundBoundReader): the set's in force (Variables, TrailOf)
// for a call marked after the last new set began, or of no mark; the set's
// before it (boundKept) for a call marked up to then, which keploy decides
// once the replay began the next set; nil for a call marked before both
// (no value is bound for it: its background miss counts). Each reads, as
// the call's own test's, the variable scope in force in the view the call
// was marked in (integrations.CallRound.VariableScope, variables.Table.
// OwnIn): the replay can begin the set's next test before keploy decides a
// test's call, or a pool view's call between tests (the ended test's: its
// scope runs until the next begins), and a test can run again in its set.
//
// Each is read in one step, as keploy decides the call: what the set in
// force has bound then (variables.Table.Bound), read again where a new set
// or a session reset landed while it was read, and the trails the session
// reset cleared for a call marked up to it (scopeEnded): a call of the
// ending set decided while the set switches reads its set's, as at once.
func (m *MockManager) BoundValuesIn(call integrations.CallRound) integrations.BoundValues {
	if !call.Read() {
		return integrations.BoundNow(&m.vars, m, call)
	}
	scope, scoped := call.VariableScope()
	for {
		k, cleared := m.boundKept.Load(), m.scopeEnded.Load()
		if k != nil && call.Epoch() <= k.upTo {
			if k.older && call.Epoch() <= k.after {
				return nil
			}
			return keptFor{k: k, test: call.Test(), scope: scope, scoped: scoped}
		}
		if m.testHookBoundRead != nil {
			m.testHookBoundRead()
		}
		now := &boundKept{scope: scopeTrails{trails: m.exact.poolTrails.Load(), tests: m.exact.poolTests.Load()}}
		if cleared != nil && call.Epoch() <= cleared.upTo {
			now.scope = cleared.scopeTrails
		}
		now.vars = m.vars.Bound()
		if m.boundKept.Load() == k && m.scopeEnded.Load() == cleared {
			return keptFor{k: now, test: call.Test(), scope: scope, scoped: scoped}
		}
	}
}

var _ integrations.RoundBoundReader = (*MockManager)(nil)

// GetStartupMocks returns the startup-tier mocks — exactly the set
// whose ReqTimestampMock predates the earliest test window this manager
// has seen (firstWindowStart). Strictly disjoint from
// GetSessionScopedMocks, GetConnectionMocks, and
// GetPerTestMocksInWindow: every mock lives in exactly one tree.
//
// Tier-aware parsers (the Wave 2 Postgres v3 replayer is the first and
// currently only in-tree caller) consult this pool to serve
// app-bootstrap traffic — Flyway migrations, ORM metadata boot,
// HikariCP/JDBC pool warm-up queries. Pool is rebuilt by every
// SetMocksWithWindow call using the latest firstWindowStart. Without exact
// serving it leaves out what the tree holds and does not serve
// (TreeDb.serves).
func (m *MockManager) GetStartupMocks() ([]*models.Mock, error) {
	return m.getStartupMocksIn(m.exactView())
}

// getStartupMocksIn is GetStartupMocks read in v: the view in force, or the view a call held to
// its mark was read in (heldScope.readView); nil with exact serving off.
func (m *MockManager) getStartupMocksIn(v *exactView) ([]*models.Mock, error) {
	m.noteBareStartRead(v)
	m.treesMu.RLock()
	tree := m.startup
	m.treesMu.RUnlock()
	if tree == nil {
		return nil, nil
	}
	if v != nil {
		return m.exactReusableTreeIn(v, tierSlotStartup, "", tree, "", m.unfilteredTree(), "", true), nil
	}
	results := make([]*models.Mock, 0, 32)
	hideUnscoped := m.hidesUnscopedSpent()
	tree.rangeValues(func(v interface{}) bool {
		if mock, ok := v.(*models.Mock); ok && mock != nil && tree.serves(mock) && (!hideUnscoped || !m.isUnscopedSpent(mock.Name)) {
			results = append(results, mock)
		}
		return true
	})
	return results, nil
}

// GetStartupMocksByKind returns startup-tier mocks whose Kind matches the
// given kind. Mirror of GetUnFilteredMocksByKind / GetFilteredMocksByKind
// for the startup tier.
//
// The startup tree is not partitioned by kind internally — typical startup
// pool size is ~10^2 mocks (Flyway migrations + ORM metadata boot +
// driver-handshake queries), so an in-memory filter walk is O(N) but with
// a small N and no lock-surface expansion. If the startup pool ever grows
// to a size where this is measurable, the remediation is to mirror the
// per-kind trees the session / per-test tiers maintain.
//
// Returns nil, nil when the startup tree has never been populated (fresh
// manager pre-first SetMocksWithWindow).
func (m *MockManager) GetStartupMocksByKind(kind models.Kind) ([]*models.Mock, error) {
	return m.getStartupMocksByKindIn(m.exactView(), kind)
}

// getStartupMocksByKindIn is GetStartupMocksByKind read in v: the view in force, or the view a call held to
// its mark was read in (heldScope.readView); nil with exact serving off.
func (m *MockManager) getStartupMocksByKindIn(v *exactView, kind models.Kind) ([]*models.Mock, error) {
	m.noteBareStartRead(v)
	m.treesMu.RLock()
	tree := m.startup
	m.treesMu.RUnlock()
	if tree == nil {
		return nil, nil
	}
	if v != nil {
		return m.exactReusableTreeIn(v, tierSlotStartup, kind, tree, kind, m.unfilteredTree(), kind, true), nil
	}
	results := make([]*models.Mock, 0, 16)
	hideUnscoped := m.hidesUnscopedSpent()
	tree.rangeValues(func(v interface{}) bool {
		if mock, ok := v.(*models.Mock); ok && mock != nil && mock.Kind == kind && tree.serves(mock) && (!hideUnscoped || !m.isUnscopedSpent(mock.Name)) {
			results = append(results, mock)
		}
		return true
	})
	return results, nil
}

// GetStagedStartupMocksByKind implements integrations.StagedStartupReader.
// It returns a fresh copy of the mocks of kind that a models.StagingWithStartup
// need declared and that were staged at the latest BaseTime staging.
// Retained across subsequent per-test window refiles for the lifetime of the
// staged set so lazy parser sessions opening after test 1 still see gap and
// later-window server pushes; cleared on ResetForReplaySession and replaced on
// every BaseTime staging. Ignores consumption (DeleteStartupMock /
// DeleteFilteredMock) and overlaps GetStartupMocksByKind before test 1;
// callers may cache the returned slice keyed by StagedStartupGeneration().
func (m *MockManager) GetStagedStartupMocksByKind(kind models.Kind) ([]*models.Mock, error) {
	m.treesMu.RLock()
	src := m.stagedStartupByKind[kind]
	if len(src) == 0 {
		m.treesMu.RUnlock()
		return nil, nil
	}
	out := make([]*models.Mock, len(src))
	copy(out, src)
	m.treesMu.RUnlock()
	return out, nil
}

// StagedStartupGeneration implements integrations.StagedStartupReader.
// It advances whenever stagedStartupByKind is replaced (BaseTime staging) or
// cleared (ResetForReplaySession), and remains constant across per-test window
// refiles and SetScopeMocks(open).
func (m *MockManager) StagedStartupGeneration() uint64 {
	m.treesMu.RLock()
	gen := m.stagedStartupGen
	m.treesMu.RUnlock()
	return gen
}

var _ integrations.StagedStartupReader = (*MockManager)(nil)

// GetSessionScopedMocks returns session-tier + connection-tagged mocks
// strictly — startup-tier mocks are NOT included. Parsers opting into
// tier-aware routing (Wave 2 Postgres v3) call this in preference to
// the legacy GetSessionMocks union shim.
//
// Backed by the existing `unfiltered` tree (session + connection live
// there together; connection-tagged mocks are additionally indexed in
// per-connID trees for O(1) lookup). Startup entries are in `m.startup`
// and deliberately excluded here.
func (m *MockManager) GetSessionScopedMocks() ([]*models.Mock, error) {
	return m.getSessionScopedMocksIn(m.exactView())
}

// getSessionScopedMocksIn is GetSessionScopedMocks read in v: the view in force, or the view a call held to
// its mark was read in (heldScope.readView); nil with exact serving off.
func (m *MockManager) getSessionScopedMocksIn(v *exactView) ([]*models.Mock, error) {
	m.noteBareStartRead(v)
	return m.getUnFilteredMocksIn(v)
}

// HasFirstTestFired reports whether at least one real test window has
// been set on this manager — i.e. some SetMocksWithWindow call arrived
// with a non-zero start that was NOT the models.BaseTime sentinel used
// for pre-test staging. Sticky within a test set; ResetForReplaySession
// clears it at each set boundary, so the next set reads false until its
// own first test fires.
//
// Parsers use this to distinguish "app bootstrap" from "between tests"
// when IsTestWindowActive() returns false. Before the first test fires
// all non-test traffic is bootstrap; after it, the same signal means
// the runner is in the idle gap between tests (or post-last-test
// teardown).
//
// Concurrency: firstWindowStart is written only under swapMu.Lock() — in
// SetMocksWithWindow when a real window arrives, and in
// ResetForReplaySession at the set boundary. A reader here takes
// swapMu.RLock so it cannot observe a torn time.Time or a half-applied
// reset. An inherently-racy pre-check is tolerable — a caller that needs strict window/pool atomicity
// consults GetPerTestMocksInWindow, which snapshots both under swapMu.
//
// Non-atomic-pair warning: a caller that reads IsTestWindowActive and
// HasFirstTestFired sequentially can observe an inconsistent pair
// during a SetCurrentTestWindow / SetMocksWithWindow transition
// because the two bits live under different locks (windowMu vs
// swapMu). For pair-coherent reads use WindowSnapshot, which
// takes both locks in declared order and returns a tear-free snapshot.
//
// A test of keploy mock replay begun without a worker pid has fired while it
// runs (SetScopeMocks), so WindowSnapshot never reads Active without
// FirstTestFired for it. Its end goes back to the routing before it: unlike a
// test window, a scope does not stay fired.
func (m *MockManager) HasFirstTestFired() bool {
	if m.exactView() != nil {
		return m.exact.fired.Load()
	}
	m.swapMu.RLock()
	defer m.swapMu.RUnlock()
	m.windowMu.RLock()
	defer m.windowMu.RUnlock()
	return m.testFiredThisSet || m.scopeOpen
}

// HasAnyTestOrScopeFired reports whether any test or keploy-mock scope has
// fired in the current set. Unlike WindowSnapshot().FirstTestFired and
// HasFirstTestFired, this stays true after SetScopeMocks(..., open=false)
// closes a scope test, and it also reflects non-initial per-test stagings with
// a zero-start window (such as Postman imports, hand-written cases, or
// non-HTTP/gRPC cases), so misses inside or after the first test are not
// attributed to BeforeSet.
func (m *MockManager) HasAnyTestOrScopeFired() bool {
	return m.exact.fired.Load() || m.anyTestOrScopeFired.Load()
}

// FirstTestWindowStart returns this set's startup-init cutoff: the earliest
// test window start observed, or — from the boundary staging call onward — the
// value the replayer seeded via SeedStartupCutoff.
//
// It is NOT "zero until a non-BaseTime SetMocksWithWindow lands". In production
// the seed arrives first, so this returns a non-zero cutoff throughout the
// staging window. A non-zero value here does not mean a test has fired; use
// HasFirstTestFired for that.
//
// Exposed so the agent's tier-aware strictMockWindow filter can
// distinguish:
//
//   - startup-init mocks (req < firstWindowStart) — legitimate
//     app-bootstrap traffic that predates the first test window
//     (Flyway migrations, Hibernate init, HikariCP pool warm-up,
//     listmonk's cacheUsers SELECT) and MUST be preserved so
//     MockManager.SetMocksWithWindow can route them into the
//     startup tree.
//
//   - stale previous-test mocks (firstWindowStart <= req < currentStart) —
//     cross-test bleed the strict gate exists to protect against.
//     These are DROPPED.
//
// Concurrency: read under swapMu.RLock to avoid a torn time.Time read
// against the writer inside SetMocksWithWindow. Inherently racy as a
// point-in-time sample but that's tolerable — the filter only needs
// a stable enough value to tell "before any test fired" (zero) from
// "startup cutoff is at T".
func (m *MockManager) FirstTestWindowStart() time.Time {
	m.swapMu.RLock()
	defer m.swapMu.RUnlock()
	return m.firstWindowStart
}

// WindowSnapshot returns the (IsTestWindowActive, HasFirstTestFired)
// pair under a single outer lock so callers that need BOTH bits as a
// coherent point-in-time read cannot observe the torn intermediate
// state the individual accessors admit. Takes swapMu.RLock first
// (matches the writer-side SetMocksWithWindow lock order: swapMu →
// windowMu; see mockmanager.go's lock-ordering invariant at the top)
// then windowMu.RLock, preserving the declared acquisition order.
//
// This is the accessor the v3 Postgres dispatcher's routeTransactional
// and types.TierIndex.orderForCurrentState consume — both read the
// pair on the hot path and a torn read causes a cross-tier misroute
// (a statement's Parse/Describe lands on one tier and its Execute on
// another). Legacy callers that only read one bit at a time keep
// using IsTestWindowActive / HasFirstTestFired unchanged.
//
// The individual field accessors are preserved for back-compat with
// legacy parsers and out-of-repo consumers; those callers don't need
// the pair and a single-lock read is materially cheaper per call.
func (m *MockManager) WindowSnapshot() models.WindowSnapshot {
	// Under exact serving a test is open between its begin and its end,
	// whatever the recorded times say.
	if v := m.exactView(); v != nil {
		return models.WindowSnapshot{Active: v.test != "", FirstTestFired: v.test != "" || !v.atAppStart}
	}
	m.swapMu.RLock()
	defer m.swapMu.RUnlock()
	m.windowMu.RLock()
	defer m.windowMu.RUnlock()
	return models.WindowSnapshot{
		Active:         m.windowActiveLocked(),
		FirstTestFired: m.testFiredThisSet || m.scopeOpen,
	}
}

// CurrentTestWindow returns the [start, end] request-timestamp bounds of the
// outer test currently being replayed (as set by SetCurrentTestWindow /
// SetMocksWithWindow). Both zero means no time window: none is active
// (initial staging or between tests), or the active one has no recorded-time
// bounds (SetScopeMocks), which IsTestWindowActive tells apart. Read under
// windowMu so callers see a tear-free pair.
//
// Exposed for matchers that receive data mocks in the SESSION pool (because
// the enterprise agent lax-promotes per-test data mocks to session and lets
// MockManager.SetMocksWithWindow enforce strict windowing) but still need to
// distinguish a mock recorded INSIDE the current test window from one
// recorded for an earlier test. The MySQL replayer uses this to disambiguate
// repeated identical prepared-statement reads (e.g. login's username lookup,
// register's read-back of a freshly-generated id) so each consumes the row
// recorded at that position rather than a stale earlier-test row.
//
// It takes windowMu alone, for read, and never swapMu: the MySQL replayer
// reads it under a lock of its own, also from a release a staging runs
// while it holds swapMu (WhenRestaged), so swapMu here would deadlock.
func (m *MockManager) CurrentTestWindow() (time.Time, time.Time) {
	// Under exact serving no recorded time narrows what a test is served:
	// its mapping does.
	if m.exactView() != nil {
		return time.Time{}, time.Time{}
	}
	m.windowMu.RLock()
	defer m.windowMu.RUnlock()
	return m.windowStart, m.windowEnd
}

// GetPerTestMocksInWindow is the unification-plan canonical name for
// the time-windowed per-test pool. Aliases GetFilteredMocksInWindow
// during Phase 2 migration. SetMocksWithWindow already pre-filters
// the per-test slice by request-timestamp containment (and keeps the
// calls in flight when the window's test began) BEFORE building the
// tree, so GetFilteredMocksInWindow's "iterate and window-check"
// is effectively a no-op fast path; the remaining Phase-3 work is to
// collapse this accessor into a plain tree Snapshot with no iteration
// overhead at all.
func (m *MockManager) GetPerTestMocksInWindow() ([]*models.Mock, error) {
	return m.getPerTestMocksInWindowIn(m.exactView())
}

// getPerTestMocksInWindowIn is GetPerTestMocksInWindow read in v: the view in force, or the view a call held to
// its mark was read in (heldScope.readView); nil with exact serving off.
func (m *MockManager) getPerTestMocksInWindowIn(v *exactView) ([]*models.Mock, error) {
	return m.getFilteredMocksInWindowIn(v)
}

// RangePerTestMocksInWindow is GetPerTestMocksInWindow handed to fn one mock
// at a time (integrations.PerTestRanger). Under exact serving the open test's
// unanswered mocks are read a few at a time and the tier only once fn has
// not stopped at them (rangeExactPerTest); otherwise the read is walked.
func (m *MockManager) RangePerTestMocksInWindow(fn func(*models.Mock) bool) error {
	return m.rangePerTestMocksInWindowIn(m.exactView(), fn)
}

// rangePerTestMocksInWindowIn is RangePerTestMocksInWindow read in v: the view in force, or the view a call held to
// its mark was read in (heldScope.readView); nil with exact serving off.
func (m *MockManager) rangePerTestMocksInWindowIn(v *exactView, fn func(*models.Mock) bool) error {
	m.swapMu.RLock()
	m.treesMu.RLock()
	tree := m.filtered
	m.treesMu.RUnlock()
	m.swapMu.RUnlock()
	if v != nil {
		m.rangeExactPerTest(v, "", tree, fn)
		return nil
	}
	mocks, err := m.getPerTestMocksInWindowIn(v)
	if err != nil {
		return err
	}
	for _, mk := range mocks {
		if !fn(mk) {
			break
		}
	}
	return nil
}

// StatesLifetimes reports whether the recording of the set being replayed
// states its kind mocks' lifetimes (models.Mock.StatesLifetime): a mock of the
// kind staged since the set's boundary does. Its per-test mocks are then
// served to their own test only, and a test that misses a call another test
// recorded is told how to declare it shared (keploy.yaml sessionCalls). It
// holds after the test's own mocks are consumed, which a scan of the pools
// does not. See integrations.StatesLifetimes.
func (m *MockManager) StatesLifetimes(kind models.Kind) bool {
	if kinds := m.statedKinds.Load(); kinds != nil {
		return (*kinds)[kind]
	}
	return false
}

// noteStatedLifetimes adds the kinds of which a mock of the slices states its
// lifetime to statedKinds. Under swapMu.
func (m *MockManager) noteStatedLifetimes(slices ...[]*models.Mock) {
	cur := m.statedKinds.Load()
	var next map[models.Kind]bool
	for _, ms := range slices {
		for _, mk := range ms {
			if mk == nil || !mk.StatesLifetime() {
				continue
			}
			if cur != nil && (*cur)[mk.Kind] {
				continue
			}
			if next == nil {
				next = map[models.Kind]bool{}
				if cur != nil {
					for k := range *cur {
						next[k] = true
					}
				}
			}
			next[mk.Kind] = true
		}
	}
	if next != nil {
		m.statedKinds.Store(&next)
	}
}

// noteStatedKindsMap merges kinds from an off-heap DiskMocks store into
// m.statedKinds so StatesLifetimes(kind) matches unlimited mode even when
// lifetime-stating mocks are off-heap. Under swapMu.
func (m *MockManager) noteStatedKindsMap(kinds map[models.Kind]bool) {
	if len(kinds) == 0 {
		return
	}
	cur := m.statedKinds.Load()
	var next map[models.Kind]bool
	for k, ok := range kinds {
		if !ok || (cur != nil && (*cur)[k]) {
			continue
		}
		if next == nil {
			next = map[models.Kind]bool{}
			if cur != nil {
				for ck := range *cur {
					next[ck] = true
				}
			}
		}
		next[k] = true
	}
	if next != nil {
		m.statedKinds.Store(&next)
	}
}

// NoteStatedKinds merges kinds whose mocks state metadata.lifetime into
// m.statedKinds so StatesLifetimes(kind) stays accurate even when those mocks
// remain off-heap on DiskMocks without an UnfilteredWindow.
func (m *MockManager) NoteStatedKinds(kinds map[models.Kind]bool) {
	if len(kinds) == 0 {
		return
	}
	cur := m.statedKinds.Load()
	missing := false
	for k, ok := range kinds {
		if ok && (cur == nil || !(*cur)[k]) {
			missing = true
			break
		}
	}
	if !missing {
		return
	}
	m.swapMu.Lock()
	defer m.swapMu.Unlock()
	m.noteStatedKindsMap(kinds)
}

// noteStatedLifetimesIfMissing records stated-lifetime kinds from slices into
// m.statedKinds, avoiding swapMu on the fast path when every stated kind in
// slices is already present.
func (m *MockManager) noteStatedLifetimesIfMissing(slices ...[]*models.Mock) {
	cur := m.statedKinds.Load()
	missing := false
	for _, ms := range slices {
		for _, mk := range ms {
			if mk != nil && mk.StatesLifetime() && (cur == nil || !(*cur)[mk.Kind]) {
				missing = true
				break
			}
		}
		if missing {
			break
		}
	}
	if !missing {
		return
	}
	m.swapMu.Lock()
	defer m.swapMu.Unlock()
	m.noteStatedLifetimes(slices...)
}

// SetUnfilteredWindow installs (or clears when w == nil) the Pass-2 bounded
// unfiltered window on this manager.
func (m *MockManager) SetUnfilteredWindow(w *UnfilteredWindow) {
	m.swapMu.Lock()
	defer m.swapMu.Unlock()
	m.unfilteredWin.Store(w)
	if w != nil {
		m.noteStatedKindsMap(w.store.StatedKinds())
	}
}

// ActiveUnfilteredWindow returns the active Pass-2 unfiltered window, or nil.
func (m *MockManager) ActiveUnfilteredWindow() *UnfilteredWindow {
	return m.unfilteredWin.Load()
}

func (m *MockManager) activeUnfilteredWindow() *UnfilteredWindow {
	return m.unfilteredWin.Load()
}

// SetExactPoolWindow installs (or clears when w == nil) the bounded lazy
// outside-pool window on this manager.
func (m *MockManager) SetExactPoolWindow(w *ExactPoolWindow) {
	m.swapMu.Lock()
	defer m.swapMu.Unlock()
	if old := m.poolWin.Swap(w); old != nil && old != w {
		old.published.Store(false)
	}
	if w != nil {
		m.noteStatedKindsMap(w.store.StatedKinds())
	}
}

// ActiveExactPoolWindow returns the active lazy outside-pool window, or nil.
func (m *MockManager) ActiveExactPoolWindow() *ExactPoolWindow {
	return m.poolWin.Load()
}

// ResetExactPoolWindowForKeptLearning clears lazily admitted pool mocks so
// retry cycles re-decode through disk.SetOnLoad(kept.Into) without detaching
// ExactPoolWindow.
func (m *MockManager) ResetExactPoolWindowForKeptLearning() {
	if pw := m.poolWin.Load(); pw != nil {
		pw.ResetAdmitted(m)
	}
}

func (m *MockManager) activeExactPoolWindow() *ExactPoolWindow {
	return m.poolWin.Load()
}

// BeginWindowCall implements integrations.WindowBackstop.
func (m *MockManager) BeginWindowCall() func() {
	uw := m.activeUnfilteredWindow()
	pw := m.activeExactPoolWindow()
	switch {
	case uw != nil && pw != nil:
		endU := uw.BeginCall()
		endP := pw.BeginCall()
		return func() {
			endP()
			endU()
		}
	case uw != nil:
		return uw.BeginCall()
	case pw != nil:
		return pw.BeginCall()
	default:
		return func() {}
	}
}

func (m *MockManager) ensureWindowCohortIn(v *exactView, kind models.Kind, keys ...string) error {
	if uw := m.activeUnfilteredWindow(); uw != nil {
		if err := uw.EnsureCohort(m, kind, keys...); err != nil {
			return err
		}
	}
	if pw := m.activeExactPoolWindow(); pw != nil {
		if err := pw.EnsureCohortIn(m, v, kind, keys...); err != nil {
			return err
		}
	}
	return nil
}

// EnsureWindowCohort implements integrations.WindowBackstop.
func (m *MockManager) EnsureWindowCohort(kind models.Kind, keys ...string) error {
	return m.ensureWindowCohortIn(m.activeReadView(), kind, keys...)
}

func (m *MockManager) hasDeferredGiantCohortIn(v *exactView, kind models.Kind, keys ...string) bool {
	if uw := m.activeUnfilteredWindow(); uw != nil && uw.HasDeferredGiantCohort(kind, keys...) {
		return true
	}
	if pw := m.activeExactPoolWindow(); pw != nil && pw.HasDeferredGiantCohortIn(v, kind, keys...) {
		if v != nil && v.test != "" && len(v.pool) == 0 && v.workerCount() == 0 && v.bg == nil && v.declared == nil && !pw.preCutoffOffHeap {
			return false
		}
		return true
	}
	return false
}

// HasDeferredGiantCohort implements integrations.WindowBackstop.
func (m *MockManager) HasDeferredGiantCohort(kind models.Kind, keys ...string) bool {
	return m.hasDeferredGiantCohortIn(m.activeReadView(), kind, keys...)
}

func (m *MockManager) hasGiantCohortIn(v *exactView, kind models.Kind, keys ...string) bool {
	if uw := m.activeUnfilteredWindow(); uw != nil && uw.HasDeferredGiantCohort(kind, keys...) {
		return true
	}
	if pw := m.activeExactPoolWindow(); pw != nil && pw.HasGiantCohortIn(v, kind, keys...) {
		if v != nil && v.test != "" && len(v.pool) == 0 && v.workerCount() == 0 && v.bg == nil && v.declared == nil && !pw.preCutoffOffHeap {
			return false
		}
		return true
	}
	return false
}

// HasGiantCohort implements integrations.GiantCohortDetector.
func (m *MockManager) HasGiantCohort(kind models.Kind, keys ...string) bool {
	return m.hasGiantCohortIn(m.activeReadView(), kind, keys...)
}

// filterWindowChunkIn applies exact-view visibility filtering to transient
// giant-cohort chunks streamed off-heap. Under default mode (!provenswitch.On())
// during app startup before the first test, match outsideTestPoolIn's boot-pool
// visibility (every unspent staged recording, not restricted to v.pool).
func (m *MockManager) filterWindowChunkIn(v *exactView, chunk []*models.Mock) []*models.Mock {
	if v == nil {
		return chunk
	}
	if v.test == "" && v.atAppStart && !provenswitch.On() {
		out := make([]*models.Mock, 0, len(chunk))
		for _, mk := range chunk {
			if mk == nil {
				continue
			}
			if !v.isReusableWorkerMock(mk) && v.isLaterPauseAtAppStart(mk) {
				continue
			}
			if mk.Name != "" {
				if v.holds(mk.Name) {
					continue
				}
				if _, rep := v.sourcesReplaced[mk.Name]; rep {
					continue
				}
				if v.spentIn(mk.Name) || v.spentOutsideIn(mk.Name, false) {
					continue
				}
			}
			if m.bootConsumed(mk) {
				continue
			}
			out = append(out, v.learned(mk))
		}
		return out
	}
	return v.keep(chunk)
}

// FilterWindowChunk implements integrations.WindowChunkFilter.
func (m *MockManager) FilterWindowChunk(chunk []*models.Mock) []*models.Mock {
	return m.filterWindowChunkIn(m.activeReadView(), chunk)
}

// mergeCanonicalMocks merges two slices of mocks in strict canonical
// (SortOrder, ID) order without duplicates.
func mergeCanonicalMocks(a, b []*models.Mock) []*models.Mock {
	out := make([]*models.Mock, 0, len(a)+len(b))
	seen := make(map[string]struct{}, len(a)+len(b))
	for _, mk := range a {
		if mk == nil {
			continue
		}
		if mk.Name != "" {
			if _, dup := seen[mk.Name]; dup {
				continue
			}
			seen[mk.Name] = struct{}{}
		}
		out = append(out, mk)
	}
	for _, mk := range b {
		if mk == nil {
			continue
		}
		if mk.Name != "" {
			if _, dup := seen[mk.Name]; dup {
				continue
			}
			seen[mk.Name] = struct{}{}
		}
		out = append(out, mk)
	}
	slices.SortFunc(out, func(x, y *models.Mock) int {
		return customComparator(x.TestModeInfo, y.TestModeInfo)
	})
	return out
}

func filterChunkAtAppStart(v *exactView, chunk []*models.Mock) []*models.Mock {
	if v == nil || !v.atAppStart || v.startSchedule.Len() == 0 || len(chunk) == 0 {
		return chunk
	}
	var out []*models.Mock
	for i, mk := range chunk {
		if mk != nil && !v.isReusableWorkerMock(mk) && v.isLaterPauseAtAppStart(mk) {
			if out == nil {
				out = append(make([]*models.Mock, 0, len(chunk)-1), chunk[:i]...)
			}
			continue
		}
		if out != nil {
			out = append(out, mk)
		}
	}
	if out != nil {
		return out
	}
	return chunk
}

func (m *MockManager) streamWindowOffHeapCohortIn(v *exactView, kind models.Kind, keys []string, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	stopped := false
	wrap := func(chunk []*models.Mock) bool {
		chunk = filterChunkAtAppStart(v, chunk)
		if len(chunk) == 0 {
			return true
		}
		if !visit(chunk) {
			stopped = true
			return false
		}
		return true
	}
	if uw := m.activeUnfilteredWindow(); uw != nil {
		if err := uw.StreamOffHeapCohort(m, kind, keys, chunkSize, wrap); err != nil {
			return err
		}
	}
	if !stopped {
		if pw := m.activeExactPoolWindow(); pw != nil {
			if err := pw.StreamOffHeapCohortIn(m, v, kind, keys, chunkSize, wrap); err != nil {
				return err
			}
		}
	}
	return nil
}

// StreamWindowOffHeapCohort implements integrations.WindowBackstop.
func (m *MockManager) StreamWindowOffHeapCohort(kind models.Kind, keys []string, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	return m.streamWindowOffHeapCohortIn(m.activeReadView(), kind, keys, chunkSize, visit)
}

var _ integrations.WindowOffHeapPartitionedStreamer = (*MockManager)(nil)

func (m *MockManager) streamWindowOffHeapCohortPartitionedIn(
	v *exactView,
	kind models.Kind,
	keys []string,
	chunkSize int,
	deferName func(name string) bool,
	visitPrimary func(chunk []*models.Mock) bool,
	between func() bool,
	visitDeferred func(chunk []*models.Mock) bool,
) error {
	stopped := false
	wrapPrimary := func(chunk []*models.Mock) bool {
		chunk = filterChunkAtAppStart(v, chunk)
		if len(chunk) == 0 {
			return true
		}
		if !visitPrimary(chunk) {
			stopped = true
			return false
		}
		return true
	}
	uw := m.activeUnfilteredWindow()
	var uwDef *unfilteredDeferredStream
	if uw != nil {
		var err error
		uwDef, stopped, err = uw.streamOffHeapCohortPrimary(m, kind, keys, chunkSize, deferName, wrapPrimary)
		if err != nil || stopped {
			return err
		}
	}
	pw := m.activeExactPoolWindow()
	var pwDef []uint32
	var pwSetGen, pwPubGen uint64
	if pw != nil {
		var err error
		pwDef, pwSetGen, pwPubGen, stopped, err = pw.streamOffHeapCohortPrimaryIn(m, v, kind, keys, chunkSize, deferName, wrapPrimary)
		if err != nil || stopped {
			return err
		}
	}
	if between != nil && !between() {
		return nil
	}
	if uwDef == nil && len(pwDef) == 0 {
		return nil
	}
	wrapDeferred := func(chunk []*models.Mock) bool {
		chunk = filterChunkAtAppStart(v, chunk)
		if len(chunk) == 0 {
			return true
		}
		if !visitDeferred(chunk) {
			stopped = true
			return false
		}
		return true
	}
	if uw != nil && uwDef != nil {
		var err error
		stopped, err = uw.streamOffHeapCohortDeferred(kind, uwDef, chunkSize, wrapDeferred)
		if err != nil || stopped {
			return err
		}
	}
	if pw != nil && len(pwDef) > 0 {
		if _, err := pw.streamOffHeapCohortIdxs(m, v, pwSetGen, pwPubGen, kind, pwDef, chunkSize, wrapDeferred); err != nil {
			return err
		}
	}
	return nil
}

// exactViewShowsForHydrate enforces exact-view visibility for O(1) name
// hydration across both open-test views (v.test != "") and between-tests/gap
// views (v.test == ""), matching showsStaticTo without dropping spent mocks so
// repeatable reads and released-choice fallbacks hydrate used recordings
// uniformly. Under default mode (!provenswitch.On()) at app start, mirrors
// filterWindowChunkIn's boot-pool rules.
func exactViewShowsForHydrate(v *exactView, mk *models.Mock) bool {
	if v == nil || mk == nil {
		return mk != nil
	}
	if !v.isReusableWorkerMock(mk) && v.isLaterPauseAtAppStart(mk) {
		return false
	}
	if v.test == "" && v.atAppStart && !provenswitch.On() {
		if mk.Name != "" {
			if v.holds(mk.Name) {
				return false
			}
			if _, rep := v.sourcesReplaced[mk.Name]; rep {
				return false
			}
		}
		return true
	}
	return v.showsStaticTo(mk, v.test != "")
}

// loadWindowMockByNameIn resolves one visible recording of (kind, name) in
// O(1) -- checking resident memory first (open test owned slice, staged outside
// map, and resident trees via their O(1) byName index) and then performing a
// single LookupEntryMetaByName lookup on ExactPoolWindow / UnfilteredWindow
// without walking cohort metadata. Does not drop spent mocks so repeatable
// reads and released-choice fallbacks can hydrate used recordings uniformly.
func (m *MockManager) loadWindowMockByNameIn(v *exactView, kind models.Kind, name string) (*models.Mock, error) {
	if m == nil || m.closed.Load() || name == "" {
		return nil, nil
	}
	// 1. View's owned slice (open test owned recordings or gap ahead recordings).
	if v != nil && v.index != nil {
		if pos, ok := v.index[name]; ok && pos >= 0 && pos < len(v.owned) {
			if cand := v.owned[pos]; cand != nil && (kind == "" || cand.Kind == kind) {
				return v.learned(cand), nil
			}
		}
	}

	checkVisibleResident := func(cand *models.Mock) *models.Mock {
		if cand == nil || (kind != "" && cand.Kind != kind) {
			return nil
		}
		if v != nil {
			if v.test != "" && !visibleInOpenTest(v, cand.Name) {
				return nil
			}
			if !exactViewShowsForHydrate(v, cand) {
				return nil
			}
			return v.learned(cand)
		}
		return cand
	}

	// 2. Resident outsideState staged map (O(1)).
	if st := m.outsideNow(); st != nil && st.epoch == m.stagingEpoch.Load() {
		if cand := st.lookupStaged(name); cand != nil && (kind == "" || cand.Kind == kind) {
			return checkVisibleResident(cand), nil
		}
	}

	// 3. Resident trees (O(1) via findByNameAndKind when indexed).
	// When no test is open (v.test == ""), skip filteredTree so per-test
	// recordings are never returned in either app-start or between-tests gaps.
	var trees []*TreeDb
	if v != nil && v.test == "" {
		trees = []*TreeDb{m.startupTree(), m.unfilteredTree()}
	} else {
		trees = []*TreeDb{m.startupTree(), m.filteredTree(), m.unfilteredTree()}
	}
	for _, tr := range trees {
		if tr == nil {
			continue
		}
		if cand, indexed := tr.findByNameAndKind(name, kind); indexed {
			if cand != nil {
				return checkVisibleResident(cand), nil
			}
			continue
		}
		for _, cand := range m.treeValues(tr, kind) {
			if cand != nil && cand.Name == name && (kind == "" || cand.Kind == kind) {
				return checkVisibleResident(cand), nil
			}
		}
	}

	// 4. Off-heap ExactPoolWindow (single LookupEntryMetaByName lookup).
	if pw := m.activeExactPoolWindow(); pw != nil {
		mk, err := pw.loadByNameIn(m, v, kind, name)
		if err != nil {
			return nil, err
		}
		if mk != nil {
			if v != nil {
				return v.learned(mk), nil
			}
			return mk, nil
		}
	}

	// 5. Off-heap UnfilteredWindow (single LookupEntryMetaByName lookup).
	if uw := m.activeUnfilteredWindow(); uw != nil {
		mk, err := uw.loadByNameIn(m, v, kind, name)
		if err != nil {
			return nil, err
		}
		if mk != nil {
			if v != nil {
				return v.learned(mk), nil
			}
			return mk, nil
		}
	}
	return nil, nil
}

// LoadWindowMockByName implements integrations.WindowMockByNameLoader on
// MockManager.
func (m *MockManager) LoadWindowMockByName(kind models.Kind, name string) (*models.Mock, error) {
	return m.loadWindowMockByNameIn(m.activeReadView(), kind, name)
}

var _ integrations.WindowMockByNameLoader = (*MockManager)(nil)

// NarrowestWindowKey implements integrations.WindowNarrowKeyLookup against the
// active ExactPoolWindow's compact in-memory key index (zero body decodes).
func (m *MockManager) NarrowestWindowKey(kind models.Kind, keys []string, maxCount int) (string, int, bool) {
	if pw := m.activeExactPoolWindow(); pw != nil {
		return pw.NarrowestWindowKey(kind, keys, maxCount)
	}
	return "", 0, false
}

// WindowKeyIndexCount implements integrations.WindowNarrowKeyLookup against the
// active ExactPoolWindow's compact in-memory key index (zero body decodes).
func (m *MockManager) WindowKeyIndexCount(kind models.Kind, key string) (int, bool) {
	if pw := m.activeExactPoolWindow(); pw != nil {
		return pw.WindowKeyIndexCount(kind, key)
	}
	return 0, false
}

var _ integrations.WindowNarrowKeyLookup = (*MockManager)(nil)

// StreamWindowOffHeapCohortPartitioned implements
// integrations.WindowOffHeapPartitionedStreamer so callers can stream
// non-deferred off-heap mocks first, yield resident tiers in between, and then
// decode only the exact deferred global indexes from phase 1 (<= 1x decode per
// off-heap recording).
func (m *MockManager) StreamWindowOffHeapCohortPartitioned(
	kind models.Kind,
	keys []string,
	chunkSize int,
	deferName func(name string) bool,
	visitPrimary func(chunk []*models.Mock) bool,
	between func() bool,
	visitDeferred func(chunk []*models.Mock) bool,
) error {
	return m.streamWindowOffHeapCohortPartitionedIn(m.activeReadView(), kind, keys, chunkSize, deferName, visitPrimary, between, visitDeferred)
}

// AdmitWindowMock implements integrations.WindowBackstop.
func (m *MockManager) AdmitWindowMock(mk *models.Mock) error {
	if uw := m.activeUnfilteredWindow(); uw != nil {
		if err := uw.AdmitServedMock(m, mk); err != nil {
			return err
		}
	}
	if pw := m.activeExactPoolWindow(); pw != nil {
		if err := pw.AdmitServedMock(m, mk); err != nil {
			return err
		}
	}
	return nil
}

// WindowKindActive implements integrations.WindowBackstop.
func (m *MockManager) WindowKindActive(kind models.Kind) bool {
	if uw := m.activeUnfilteredWindow(); uw != nil && uw.KindActive(kind) {
		return true
	}
	if pw := m.activeExactPoolWindow(); pw != nil && pw.KindActive(kind) {
		return true
	}
	return false
}

// WindowMissAnnotation implements integrations.WindowBackstop.
func (m *MockManager) WindowMissAnnotation(kind models.Kind) string {
	if uw := m.activeUnfilteredWindow(); uw != nil {
		if ann := uw.MissAnnotation(kind); ann != "" {
			return ann
		}
	}
	if pw := m.activeExactPoolWindow(); pw != nil {
		if ann := pw.MissAnnotation(kind); ann != "" {
			return ann
		}
	}
	return ""
}

// WindowTotalByKind implements integrations.WindowBackstop.
func (m *MockManager) WindowTotalByKind(kind models.Kind) int {
	uw := m.activeUnfilteredWindow()
	pw := m.activeExactPoolWindow()
	if uw == nil && pw == nil {
		return -1
	}
	total := 0
	if uw != nil {
		total += uw.TotalByKind(kind)
	}
	if pw != nil {
		total += pw.TotalByKind(kind)
	}
	return total
}

// SetRecordedSetGlobalMeta installs (or clears when meta == nil) the
// authoritative whole-set WindowIngestAccumulator results merged across every
// backing disk store and resident slice of the staged set.
func (m *MockManager) SetRecordedSetGlobalMeta(meta map[models.Kind]any) {
	if len(meta) == 0 {
		m.recordedSetMeta.Store(nil)
		return
	}
	cp := make(map[models.Kind]any, len(meta))
	for k, v := range meta {
		if v != nil {
			cp[k] = v
		}
	}
	m.recordedSetMeta.Store(&cp)
}

// SetRecordedDiskStores merges WindowIngestAccumulator results across stores
// and optional extra resident slices into recordedSetMeta so callers wiring
// multiple DiskMocks stores directly onto MockManager get complete whole-set
// metadata.
func (m *MockManager) SetRecordedDiskStores(stores []*DiskMocks, extra ...[]*models.Mock) {
	merged := MergeDiskStoresGlobalPoolMeta(stores, extra...)
	m.SetRecordedSetGlobalMeta(merged)
}

// MergeDiskStoresGlobalPoolMeta merges MergeableWindowMeta results across all
// non-nil DiskMocks stores and extra resident mock slices into one immutable
// per-kind map.
func MergeDiskStoresGlobalPoolMeta(stores []*DiskMocks, extra ...[]*models.Mock) map[models.Kind]any {
	fresh := integrations.NewWindowIngestAccumulators()
	if len(fresh) == 0 {
		return nil
	}
	out := make(map[models.Kind]any, len(fresh))
	for kind, emptyAcc := range fresh {
		if _, mergeable := emptyAcc.Result().(integrations.MergeableWindowMeta); !mergeable {
			continue
		}
		var cur any
		missing := false
		for _, st := range stores {
			if st == nil {
				continue
			}
			sm := st.GlobalPoolMeta(kind)
			if sm == nil {
				if st.Len() > 0 {
					missing = true
					break
				}
				continue
			}
			if cur == nil {
				cur = sm
			} else if mm, ok := cur.(integrations.MergeableWindowMeta); ok {
				cur = mm.MergeWindowMeta(sm)
			}
		}
		if missing {
			continue
		}
		if cur == nil {
			cur = emptyAcc.Result()
		}
		if mm, ok := cur.(integrations.MergeableWindowMeta); ok {
			for _, list := range extra {
				if len(list) > 0 {
					cur = mm.WithExtraMocks(list)
					mm, _ = cur.(integrations.MergeableWindowMeta)
				}
			}
		}
		if cur != nil {
			out[kind] = cur
		}
	}
	return out
}

func (m *MockManager) hasExternalRecordedSetSource() bool {
	m.exact.ofKind.mu.Lock()
	has := m.exact.ofKind.staged != nil || m.exact.ofKind.reqOnlyStaged != nil ||
		m.exact.ofKind.allStaged != nil || m.exact.ofKind.allReqOnlyStaged != nil
	m.exact.ofKind.mu.Unlock()
	return has
}

func (m *MockManager) nonWindowResidentMocksOfKind(kind models.Kind) []*models.Mock {
	staged := m.stagedOfKind(kind)
	if len(staged) == 0 {
		return nil
	}
	var out []*models.Mock
	for _, mk := range staged {
		if mk == nil || mk.Kind != kind || mk.TestModeInfo.ID >= poolWindowIDBase {
			continue
		}
		out = append(out, mk)
	}
	return out
}

// WindowGlobalPoolMeta implements integrations.WindowBackstop.
func (m *MockManager) WindowGlobalPoolMeta(kind models.Kind) any {
	if whole := m.recordedSetMeta.Load(); whole != nil {
		if meta, ok := (*whole)[kind]; ok && meta != nil {
			return meta
		}
	}
	uw := m.activeUnfilteredWindow()
	pw := m.activeExactPoolWindow()
	var uMeta, pMeta any
	if uw != nil {
		uMeta = uw.store.GlobalPoolMeta(kind)
		if uMeta == nil && uw.store.Len() > 0 {
			return nil
		}
	}
	if pw != nil && (uw == nil || pw.store != uw.store) {
		pMeta = pw.store.GlobalPoolMeta(kind)
		if pMeta == nil && pw.store.Len() > 0 {
			return nil
		}
	}
	primary := uMeta
	if primary == nil {
		primary = pMeta
	}
	if primary == nil {
		return nil
	}
	if _, mergeable := primary.(integrations.MergeableWindowMeta); !mergeable {
		return primary
	}
	// For whole-set mergeable metadata (e.g. HTTP), never trust a single
	// window's disk store as the complete recorded set when an external
	// SetRecordedOfKind / SetRecordedAll source is wired without
	// SetRecordedSetGlobalMeta / SetRecordedDiskStores.
	if m.hasExternalRecordedSetSource() {
		return nil
	}
	cur := primary
	if uMeta != nil && pMeta != nil {
		if mm, ok := cur.(integrations.MergeableWindowMeta); ok {
			cur = mm.MergeWindowMeta(pMeta)
		}
	}
	if extra := m.nonWindowResidentMocksOfKind(kind); len(extra) > 0 {
		if mm, ok := cur.(integrations.MergeableWindowMeta); ok {
			cur = mm.WithExtraMocks(extra)
		}
	}
	return cur
}

// PinWindowKind implements integrations.WindowBackstop.
func (m *MockManager) PinWindowKind(kind models.Kind, reason string) error {
	if uw := m.activeUnfilteredWindow(); uw != nil {
		if err := uw.PinKind(m, kind, reason); err != nil {
			return err
		}
	}
	if pw := m.activeExactPoolWindow(); pw != nil {
		if err := pw.PinKind(m, kind, reason); err != nil {
			return err
		}
	}
	return nil
}

// SetCallOutcomeObserver installs (or clears) a callback observing every
// matcher serve/miss decision recorded via integrations.RecordCallOutcome.
func (m *MockManager) SetCallOutcomeObserver(fn func(integrations.CallOutcomeEvent)) {
	if fn == nil {
		m.callOutcomeObs.Store(nil)
		return
	}
	m.callOutcomeObs.Store(&fn)
}

// RecordCallOutcome implements integrations.CallOutcomeRecorder.
func (m *MockManager) RecordCallOutcome(ev integrations.CallOutcomeEvent) {
	obs := m.callOutcomeObs.Load()
	if obs == nil {
		return
	}
	ev.Seq = m.callOutcomeSeq.Add(1)
	(*obs)(ev)
}

var (
	_ integrations.WindowBackstop      = (*MockManager)(nil)
	_ integrations.CallOutcomeRecorder = (*MockManager)(nil)
)

// GetConnectionMocks returns connection-scoped mocks (Lifetime ==
// LifetimeConnection) whose Spec.Metadata["connID"] matches the
// caller-supplied connID. Phase 2.5 plumbing: each connID owns its own
// TreeDb in m.connectionTrees for O(1) lookup; if the connection has
// no dedicated tree yet (legacy recordings pre-dating the tag
// convention, or mocks loaded before AddConnectionMock was wired in)
// we fall back to a filtered scan of the unfiltered tree so the result
// stays correct even on not-yet-migrated data.
//
// Semantics:
//   - Empty connID returns nil (callers that lack a connID should go
//     straight to session / per-test).
//   - An empty per-connID tree returns nil (not an error); callers
//     fall through to the session / per-test pools.
//   - Every successful read touches connectionLastTs so the
//     idle-sweeper doesn't reclaim an active connection.
func (m *MockManager) GetConnectionMocks(connID string) ([]*models.Mock, error) {
	return m.getConnectionMocksIn(m.exactView(), connID)
}

// getConnectionMocksIn is GetConnectionMocks read in v: the view in force, or the view a call held to
// its mark was read in (heldScope.readView); nil with exact serving off.
func (m *MockManager) getConnectionMocksIn(v *exactView, connID string) ([]*models.Mock, error) {
	mocks, err := m.connectionMocks(connID)
	// Under exact serving a connection mock a parser evicted is gone, as from
	// every other read (unspent).
	if v != nil && err == nil {
		mocks = v.withLearned(v.unspent(mocks))
	}
	return mocks, err
}

func (m *MockManager) connectionMocks(connID string) ([]*models.Mock, error) {
	if connID == "" {
		return nil, nil
	}
	// Post-Close no-op: honour the Close() contract so a late reader
	// (matcher still draining, delayed goroutine) doesn't mutate
	// connectionTrees / connectionLastTs / noConnMocks after the
	// manager has been logically released. Returning nil is safe:
	// matchers interpret an empty slice as "no connection-scoped
	// mocks for this connID" and fall through to the session/per-test
	// pools, which is exactly what a shut-down manager should expose.
	if m.closed.Load() {
		return nil, nil
	}
	// Negative cache: if a prior fallback scan confirmed this connID
	// has no connection-scoped mocks, skip the O(N) walk. Entries get
	// cleared by AddConnectionMock so a late arrival still seeds the
	// tree properly, and by SweepIdleConnections via the shared
	// connectionLastTs timestamp (touched here so a long-lived but
	// always-empty connID is still eligible for idle reaping rather
	// than living forever in the sync.Map).
	if _, none := m.noConnMocks.Load(connID); none {
		m.connMu.Lock()
		m.connectionLastTs[connID] = time.Now()
		m.connMu.Unlock()
		return nil, nil
	}
	m.connMu.RLock()
	tree := m.connectionTrees[connID]
	m.connMu.RUnlock()

	if tree != nil {
		results := make([]*models.Mock, 0, 8)
		tree.rangeValues(func(v interface{}) bool {
			if mock, ok := v.(*models.Mock); ok && mock != nil {
				results = append(results, mock)
			}
			return true
		})
		// Touch last-seen so the idle-sweeper leaves this connID alone.
		m.connMu.Lock()
		m.connectionLastTs[connID] = time.Now()
		m.connMu.Unlock()
		return results, nil
	}

	// Fallback path for unmigrated recordings — scan the unfiltered
	// tree and materialise matches on demand. First-time discovery
	// also seeds the dedicated tree so subsequent lookups for this
	// connID take the O(1) path.
	//
	// Checks the connID tag BEFORE the typed Lifetime so mocks that
	// somehow reach the pool without DeriveLifetime having set their
	// Lifetime (inline test constructions, legacy recordings, any
	// bypass of the standard ingest flow) still surface here as long
	// as they carry the connID tag. We additionally accept either the
	// typed Lifetime or the raw "connection" metadata tag as the
	// connection-scope signal — either alone is sufficient.
	m.treesMu.RLock()
	unf := m.unfiltered
	m.treesMu.RUnlock()
	results := make([]*models.Mock, 0, 8)
	unf.rangeValues(func(v interface{}) bool {
		mock, ok := v.(*models.Mock)
		if !ok || mock == nil {
			return true
		}
		if mock.Spec.Metadata == nil || mock.Spec.Metadata["connID"] != connID {
			return true
		}
		if mock.TestModeInfo.Lifetime != models.LifetimeConnection &&
			mock.Spec.Metadata["type"] != "connection" {
			return true
		}
		results = append(results, mock)
		return true
	})
	if len(results) > 0 {
		m.connMu.Lock()
		if m.connectionTrees[connID] == nil {
			seeded := newTreeDbUnindexed(customComparator)
			for _, mk := range results {
				seeded.insert(mk.TestModeInfo, mk)
			}
			m.connectionTrees[connID] = seeded
			m.connectionLastTs[connID] = time.Now()
		}
		m.connMu.Unlock()
	} else {
		// Seed the negative cache so a later lookup for the same
		// connID takes the fast-no-op path instead of walking the
		// unfiltered tree again. Cleared by AddConnectionMock below,
		// or reaped by SweepIdleConnections via connectionLastTs age.
		m.noConnMocks.Store(connID, struct{}{})
		m.connMu.Lock()
		m.connectionLastTs[connID] = time.Now()
		m.connMu.Unlock()
	}
	return results, nil
}

// AddConnectionMock inserts a connection-scoped mock into the dedicated
// per-connID tree. Parsers that record prepared-statement setup
// (Postgres Parse, MySQL COM_STMT_PREPARE) call this in addition to
// whatever normal recording path emits the mock, so replay has an
// O(1) lookup by connID.
//
// connID is derived from mock.Spec.Metadata["connID"]. A mock without
// a connID or without LifetimeConnection is silently dropped —
// callers are expected to check before calling.
func (m *MockManager) AddConnectionMock(mock *models.Mock) {
	if mock == nil || mock.TestModeInfo.Lifetime != models.LifetimeConnection {
		return
	}
	if m.closed.Load() {
		// Ignore mutations after Close so a matcher racing with
		// Proxy session rotation can't silently scribble into a
		// manager the agent has already retired.
		return
	}
	var connID string
	if mock.Spec.Metadata != nil {
		connID = mock.Spec.Metadata["connID"]
	}
	if connID == "" {
		return
	}
	m.connMu.Lock()
	tree := m.connectionTrees[connID]
	if tree == nil {
		tree = newTreeDbUnindexed(customComparator)
		m.connectionTrees[connID] = tree
	}
	mock.MarkPooled() // matchers can reach it from here on; see models.Mock.pooled
	tree.insert(mock.TestModeInfo, mock)
	m.connectionLastTs[connID] = time.Now()
	m.connMu.Unlock()
	// Invalidate the negative cache so a reader that previously
	// memoised "no connection mocks for this connID" revisits the
	// dedicated tree on the next GetConnectionMocks call.
	m.noConnMocks.Delete(connID)
}

// DeleteConnection tears down the per-connID pool on EOF/Close from
// the parser. Safe to call with an unknown connID (no-op). Recording
// anywhere inside the agent is expected to call this when a client
// closes its connection so the pool doesn't hold mocks for dead
// connections indefinitely.
func (m *MockManager) DeleteConnection(connID string) {
	if connID == "" {
		return
	}
	m.connMu.Lock()
	delete(m.connectionTrees, connID)
	delete(m.connectionLastTs, connID)
	m.connMu.Unlock()
	// Drop the negative-cache entry too; an identical connID
	// reassigned later should re-scan rather than stay memoised to
	// the dead connection's state.
	m.noConnMocks.Delete(connID)
}

// SweepIdleConnections reclaims connection-scoped pools whose last
// activity timestamp exceeded connectionIdleRetention. Intended to be
// called periodically from the agent main loop (cheap — one map scan
// under connMu). Returns the number of reclaimed connIDs for logging.
func (m *MockManager) SweepIdleConnections() int {
	if m.closed.Load() {
		// Post-Close the goroutine should already have exited; this
		// guard covers a paranoid caller that invokes the method
		// directly while a concurrent Close is in flight.
		return 0
	}
	cutoff := time.Now().Add(-connectionIdleRetention())
	reclaimed := 0
	var staleConnIDs []string
	m.connMu.Lock()
	for connID, ts := range m.connectionLastTs {
		if ts.Before(cutoff) {
			delete(m.connectionTrees, connID)
			delete(m.connectionLastTs, connID)
			staleConnIDs = append(staleConnIDs, connID)
			reclaimed++
		}
	}
	m.connMu.Unlock()
	// Drop negative-cache entries for reaped connIDs so the sync.Map
	// does not grow unbounded on long-running agents that see many
	// short-lived connections without any connection-scoped mocks.
	// Negative-cache hits touch connectionLastTs above, so this walk
	// finds every stale entry without requiring a second timestamp
	// keyed by noConnMocks itself.
	for _, connID := range staleConnIDs {
		m.noConnMocks.Delete(connID)
	}
	return reclaimed
}

// SessionMockHitCounts returns a snapshot of the match counts of every
// session- or connection-scoped mock currently in memory, keyed by
// mock.Name: the matches MarkMockAsUsed has counted for that name in this
// test set, summed over the mocks that share it (see hitIdx). Per-test mocks are
// excluded — they are consumed on match, so their count is 0 or 1 and adds
// no observability value.
//
// Intended for replay-report output and "which reusable mocks
// actually got reused?" debugging — non-zero values confirm tagging
// is working; zero values on long-lived session mocks hint at dead
// recordings worth re-capturing.
func (m *MockManager) SessionMockHitCounts() map[string]uint64 {
	out := make(map[string]uint64, 32)
	m.treesMu.RLock()
	tree := m.unfiltered
	m.treesMu.RUnlock()
	tree.rangeValues(func(v interface{}) bool {
		mock, ok := v.(*models.Mock)
		if !ok || mock == nil {
			return true
		}
		if mock.TestModeInfo.Lifetime == models.LifetimePerTest {
			return true
		}
		out[mock.Name] = 0
		return true
	})
	if len(out) == 0 {
		return out
	}
	m.hitMu.RLock()
	for name := range out {
		if n := m.hitIdx[name]; n != nil {
			out[name] = n.Load()
		}
	}
	m.hitMu.RUnlock()
	return out
}

// NEW: kind-scoped getters used by Redis matcher
// HasStagedKind reports whether the current staging holds at least one
// recording of kind across the resident tiers, background recordings, open
// exact view, or active disk-backed pool/unfiltered windows. O(1) and safe for
// concurrent callers.
func (m *MockManager) HasStagedKind(kind models.Kind) bool {
	if m == nil || kind == "" {
		return false
	}
	m.treesMu.RLock()
	has := m.filteredByKind[kind] != nil ||
		m.unfilteredByKind[kind] != nil ||
		m.startupKinds[kind]
	m.treesMu.RUnlock()
	if has {
		return true
	}
	if pw := m.activeExactPoolWindow(); pw != nil && pw.store != nil && pw.store.CountByKind(kind) > 0 {
		return true
	}
	if uw := m.activeUnfilteredWindow(); uw != nil && uw.store != nil && uw.store.CountByKind(kind) > 0 {
		return true
	}
	if bg := m.background.Load(); bg != nil && len(bg.byKind[kind]) > 0 {
		return true
	}
	if v := m.exactView(); v != nil {
		for _, mk := range v.owned {
			if mk != nil && mk.Kind == kind {
				return true
			}
		}
	}
	return false
}

// HasMocksByKind reports whether any loaded mock of the given kind satisfies
// match, across all tiers (unfiltered, filtered, startup, carry-over). It
// reads the live trees on every call — no caching — so it stays correct as
// the mock set is replaced between test-sets. Without exact serving it
// returns on the first match a tree serves (TreeDb.serves) and allocates
// nothing. A nil per-kind tree means
// no such mocks were set.
//
// Under exact serving (KEPLOY_PROVEN) it answers from what the open view
// shows, as every read does: the open test's own mocks that have not
// answered, which the view alone serves, then the staged and carry-over
// mocks the view shows; a staged mock the view hides (another test's) does
// not count. It then collects a tree's matches and narrows them once the
// tree's lock is released.
func (m *MockManager) HasMocksByKind(kind models.Kind, match func(*models.Mock) bool) bool {
	m.treesMu.RLock()
	flt := m.filteredByKind[kind]
	unf := m.unfilteredByKind[kind]
	startup := m.startup
	m.treesMu.RUnlock()
	v := m.exactView()
	if v != nil {
		for _, mk := range v.unanswered(kind) {
			if match(mk) {
				return true
			}
		}
	}

	anyMatch := func(tree *TreeDb, requireKind bool) bool {
		if tree == nil {
			return false
		}
		found := false
		// Under exact serving the matches are collected and narrowed to what
		// the view shows once the tree's lock is released, as every exact
		// read narrows.
		var matched []*models.Mock
		tree.rangeValues(func(val interface{}) bool {
			mock, ok := val.(*models.Mock)
			if !ok || mock == nil {
				return true
			}
			if requireKind && mock.Kind != kind {
				return true
			}
			if match(mock) {
				if v != nil {
					matched = append(matched, mock)
					return true
				}
				if !tree.serves(mock) {
					return true
				}
				found = true
				return false // stop ranging
			}
			return true
		})
		return found || (v != nil && len(v.keep(matched)) > 0)
	}

	// Per-kind trees already hold only this kind; the startup tree is mixed.
	if anyMatch(unf, false) || anyMatch(flt, false) || anyMatch(startup, true) {
		return true
	}
	if models.CarryOverKind(kind) {
		carried := m.carry.snapshot(kind)
		if v != nil {
			carried = v.keep(carried)
		}
		for _, mk := range carried {
			if match(mk) {
				return true
			}
		}
	}
	return false
}

// HasRecordedKind reports whether the manager holds any recorded mock of kind
// satisfying match across the active view's owned mocks and all staged tiers,
// without narrowing by serving state (app-start later-pause hiding, spent
// marks, or outside-test filtering). Protocol-selection queries (such as
// replay ALPN negotiation) ask what protocol a destination spoke across the
// full recorded set ("KNOWING, not SERVING").
func (m *MockManager) HasRecordedKind(kind models.Kind, match func(*models.Mock) bool) bool {
	if m == nil || match == nil {
		return false
	}
	v := m.exactView()
	if v != nil {
		for _, mk := range v.owned {
			if mk != nil && mk.Kind == kind && match(mk) {
				return true
			}
		}
	}
	m.treesMu.RLock()
	flt := m.filteredByKind[kind]
	unf := m.unfilteredByKind[kind]
	startup := m.startup
	m.treesMu.RUnlock()

	anyInTree := func(tree *TreeDb, requireKind bool) bool {
		if tree == nil {
			return false
		}
		found := false
		tree.rangeValues(func(val interface{}) bool {
			mock, ok := val.(*models.Mock)
			if !ok || mock == nil {
				return true
			}
			if requireKind && mock.Kind != kind {
				return true
			}
			if match(mock) {
				found = true
				return false
			}
			return true
		})
		return found
	}

	if anyInTree(unf, false) || anyInTree(flt, false) || anyInTree(startup, true) {
		return true
	}
	if models.CarryOverKind(kind) {
		for _, mk := range m.carry.snapshot(kind) {
			if mk != nil && match(mk) {
				return true
			}
		}
	}
	return false
}

// OpenTestOwnedProtocols reports, when a test is currently open, whether the
// test directly owns any recorded HTTP/2 or HTTP/1 mock matching matchH2 /
// matchH1, and whether any such directly owned mock is still unanswered.
//
// In exact mode (using activeReadView so pre-send pauses are not attributed
// to an unstarted test), only directly owned recordings (v.owned excluding
// shared/concurrent candidates in v.cand) count, including already-consumed
// recordings so retries stay on the owned protocol. Background, worker, and
// startup tiers are never consulted.
//
// In non-exact mode (v == nil), when a test window is active, only
// m.filteredByKind is consulted (never unfiltered or startup background tiers).
func (m *MockManager) OpenTestOwnedProtocols(matchH2, matchH1 func(*models.Mock) bool) (ownsH2, ownsH1, liveH2, liveH1 bool) {
	if m == nil {
		return false, false, false, false
	}
	if v := m.activeReadView(); v != nil {
		if v.test == "" || len(v.owned) == 0 {
			return false, false, false, false
		}
		v.mu.Lock()
		for i, mk := range v.owned {
			if mk == nil || (i < len(v.cand) && v.cand[i]) {
				continue
			}
			switch mk.Kind {
			case models.HTTP2:
				if matchH2 != nil && matchH2(mk) {
					ownsH2 = true
					if !liveH2 && (i >= len(v.consumed) || !v.consumed[i]) && !v.takenByOther(i) {
						liveH2 = true
					}
				}
			case models.HTTP:
				if matchH1 != nil && matchH1(mk) {
					ownsH1 = true
					if !liveH1 && (i >= len(v.consumed) || !v.consumed[i]) && !v.takenByOther(i) {
						liveH1 = true
					}
				}
			}
			if liveH2 && liveH1 {
				break
			}
		}
		v.mu.Unlock()
		return ownsH2, ownsH1, liveH2, liveH1
	}

	if !m.IsTestWindowActive() {
		return false, false, false, false
	}
	m.treesMu.RLock()
	fltH2 := m.filteredByKind[models.HTTP2]
	fltH1 := m.filteredByKind[models.HTTP]
	m.treesMu.RUnlock()

	if fltH2 != nil && matchH2 != nil {
		fltH2.rangeValues(func(val interface{}) bool {
			mk, ok := val.(*models.Mock)
			if !ok || mk == nil || !fltH2.serves(mk) {
				return true
			}
			if matchH2(mk) {
				ownsH2, liveH2 = true, true
				return false
			}
			return true
		})
	}
	if fltH1 != nil && matchH1 != nil {
		fltH1.rangeValues(func(val interface{}) bool {
			mk, ok := val.(*models.Mock)
			if !ok || mk == nil || !fltH1.serves(mk) {
				return true
			}
			if matchH1(mk) {
				ownsH1, liveH1 = true, true
				return false
			}
			return true
		})
	}
	return ownsH2, ownsH1, liveH2, liveH1
}

func (m *MockManager) GetFilteredMocksByKind(kind models.Kind) ([]*models.Mock, error) {
	return m.getFilteredMocksByKindIn(m.activeReadView(), kind)
}

// getFilteredMocksByKindIn is GetFilteredMocksByKind read in v: the view in force, or the view a call held to
// its mark was read in (heldScope.readView); nil with exact serving off.
func (m *MockManager) getFilteredMocksByKindIn(v *exactView, kind models.Kind) ([]*models.Mock, error) {
	// Fetch pointer safely; the tree itself is responsible for its own safety.
	m.treesMu.RLock()
	flt := m.filteredByKind[kind]
	m.treesMu.RUnlock()
	if flt == nil {
		flt, _ = m.ensureKindTrees(kind)
	}

	if v != nil {
		return m.exactPerTestTreeIn(v, kind, flt, ""), nil
	}
	results := make([]*models.Mock, 0, 64)
	hideUnscoped := m.hidesUnscopedSpent()
	flt.rangeValues(func(v interface{}) bool {
		if mock, ok := v.(*models.Mock); ok && mock != nil && (!hideUnscoped || !m.isUnscopedSpent(mock.Name)) {
			results = append(results, mock)
		}
		return true
	})
	return results, nil
}

func (m *MockManager) GetUnFilteredMocksByKind(kind models.Kind) ([]*models.Mock, error) {
	return m.getUnFilteredMocksByKindIn(m.activeReadView(), kind)
}

// getUnFilteredMocksByKindIn is GetUnFilteredMocksByKind read in v: the view in force, or the view a call held to
// its mark was read in (heldScope.readView); nil with exact serving off.
func (m *MockManager) getUnFilteredMocksByKindIn(v *exactView, kind models.Kind) ([]*models.Mock, error) {
	m.treesMu.RLock()
	unf := m.unfilteredByKind[kind]
	m.treesMu.RUnlock()
	if unf == nil {
		_, unf = m.ensureKindTrees(kind)
	}

	if v != nil {
		return m.exactReusableTreeIn(v, tierSlotUnfiltered, kind, unf, "", m.startupTree(), kind, true), nil
	}
	results := make([]*models.Mock, 0, 128)
	hideUnscoped := m.hidesUnscopedSpent()
	unf.rangeValues(func(v interface{}) bool {
		if mock, ok := v.(*models.Mock); ok && mock != nil && (!hideUnscoped || !m.isUnscopedSpent(mock.Name)) {
			results = append(results, mock)
		}
		return true
	})
	return results, nil
}

// ---------- setters (populate both legacy + per-kind) ----------

// maybeInitStagingEpochLocked advances StagingEpoch only when a direct tier
// setter (SetFilteredMocks / SetUnFilteredMocks) initializes a cold manager or
// crosses a pending ResetForReplaySession epoch boundary. Mid-epoch tier swaps
// keep StagingEpoch unchanged so exact outside-pool and worker spend state
// survives, and m.boundaryPending stays untouched for windowed-staging callers.
// Caller holds m.swapMu.
func (m *MockManager) maybeInitStagingEpochLocked() {
	if (m.stagingEpoch.Load() == 0 && m.exact.view.Load() == nil && m.exact.outside.cur.Load() == nil) || m.epochBoundaryPending {
		m.epochBoundaryPending = false
		m.bumpStagingEpoch()
	}
}

func (m *MockManager) SetFilteredMocks(mocks []*models.Mock) {
	m.swapMu.Lock()
	defer m.swapMu.Unlock()
	ownForStaging(&mocks)
	m.noteBootEpochsLocked(mocks)
	m.installRecordedOfKindLocked()
	m.maybeInitStagingEpochLocked()
	m.bumpRecordedSetGen()
	m.stampSet(mocks)
	m.publishFiltered(m.buildTier(mocks, true), true)
}

// stampSet stamps the current set generation on the mocks a bare tier setter
// pools, as a staging stamps what it pools (TestModeInfo.StagedSet), so a
// mock an earlier set's staging stamped and handed in again is this set's.
func (m *MockManager) stampSet(mocks []*models.Mock) {
	gen := m.setGen.Load()
	for _, mk := range mocks {
		if mk != nil {
			mk.TestModeInfo.StagedSet = gen
		}
	}
}

// tierBuild is a filtered or unfiltered tier built from a staged slice and
// not yet published. Building stamps the staged mocks' tree IDs and sort
// orders; publishing only swaps pointers. setMocksWithWindowLocked builds
// every tier before it publishes any, so no reader of a published tier can
// see a mock being stamped. Publishing with bump=false lets it publish one
// revision for all three tiers (see the note there).
type sessionMappedModeState uint8

const (
	sessionMappedUnknown   sessionMappedModeState = iota
	sessionMappedMapping                          // every IsSessionMapped entry has IsFiltered == true
	sessionMappedTimestamp                        // every IsSessionMapped entry has IsFiltered == untimed
)

type namedUnfilteredEntry struct {
	key     models.TestModeInfo
	mk      *models.Mock
	untimed bool
}

type tierBuild struct {
	tree                           *TreeDb
	byKind                         map[models.Kind]*TreeDb
	stateless                      map[models.Kind]map[string][]*models.Mock
	touched                        map[models.Kind]struct{}
	byName                         map[string]namedUnfilteredEntry
	nameDups                       map[string][]namedUnfilteredEntry
	mappedNames                    map[string]struct{}
	sessionMappedNames             map[string]struct{}
	sessionMappedMappingMismatch   bool
	sessionMappedTimestampMismatch bool
	untimedNames                   map[string]struct{}
	hasUnnamedUntimedTrue          bool
	hasUnnamedUntimedFalse         bool
	maxSortOrder                   int64
	inputs                         int
	v3Names                        []string // filtered tier, for the DEBUG_TRACE line
	v3Trace                        bool
	piiMaskedEntries               map[string]mocknoise.DeliveredFakeEntry
}

func (b *tierBuild) piiMaskedPtr() *map[string]mocknoise.DeliveredFakeEntry {
	if len(b.piiMaskedEntries) == 0 {
		return nil
	}
	return &b.piiMaskedEntries
}

func (m *MockManager) buildTier(mocks []*models.Mock, filtered bool) tierBuild {
	var rootTree *TreeDb
	if m.tierNameIndexEnabled.Load() {
		rootTree = newTreeDbIndexed(customComparator, len(mocks))
	} else {
		rootTree = newTreeDbUnindexedWithCap(customComparator, len(mocks))
	}
	b := tierBuild{
		tree:      rootTree,
		byKind:    make(map[models.Kind]*TreeDb),
		stateless: make(map[models.Kind]map[string][]*models.Mock),
		touched:   map[models.Kind]struct{}{},
		inputs:    len(mocks),
	}
	if !filtered && len(mocks) > 0 {
		b.byName = make(map[string]namedUnfilteredEntry, len(mocks))
	}
	// DEBUG_TRACE: collect PostgresV3 mock names in the main loop only
	// when Debug logging is enabled, so non-Debug runs don't allocate
	// the slice or do the per-mock kind check beyond what the swap
	// already does. The Check() call short-circuits below if the level
	// is filtered out.
	b.v3Trace = filtered && m.logger != nil && m.logger.Core().Enabled(zap.DebugLevel)
	if b.v3Trace {
		b.v3Names = make([]string, 0, 8)
	}
	for index, mock := range mocks {
		if mock.TestModeInfo.SortOrder == 0 {
			mock.TestModeInfo.SortOrder = int64(index) + 1
		}
		if mock.TestModeInfo.SortOrder > b.maxSortOrder {
			b.maxSortOrder = mock.TestModeInfo.SortOrder
		}
		mock.TestModeInfo.ID = index
		b.tree.insert(mock.TestModeInfo, mock)
		k := mock.Kind
		td := b.byKind[k]
		if td == nil {
			td = newTreeDbUnindexed(customComparator)
			b.byKind[k] = td
		}
		td.insert(mock.TestModeInfo, mock)
		b.touched[k] = struct{}{}
		// Only DNS uses the stateless fast-path map in production; non-DNS
		// GetStatelessMocks lookups fall back to scanning the per-kind tree,
		// avoiding an extra O(U) map+slice index per staging.
		if k == models.DNS {
			if b.stateless[k] == nil {
				b.stateless[k] = make(map[string][]*models.Mock)
			}
			key := mock.Name
			if mock.Spec.DNSReq != nil {
				key = strings.ToLower(dns.Fqdn(mock.Spec.DNSReq.Name))
			}
			b.stateless[k][key] = append(b.stateless[k][key], mock)
		}
		if b.v3Trace && mock.Kind == models.PostgresV3 {
			b.v3Names = append(b.v3Names, mock.Name)
		}
		if mock.Name != "" && models.MockHasPIIMaskedValues(mock) {
			if entry, ok := mocknoise.ExtractAnswerFakeLiterals(mock); ok {
				if b.piiMaskedEntries == nil {
					b.piiMaskedEntries = make(map[string]mocknoise.DeliveredFakeEntry)
				}
				b.piiMaskedEntries[mock.Name] = entry
			}
		}
		if !filtered {
			// Untimed / half-timed mocks (Req.IsZero() || Res.IsZero()) always take
			// ruleUntimed (IsFiltered=true) in FilterConfigMocksTierAware; read-through
			// mocks are extracted into m.readThrough before buildTier runs.
			isUntimed := mock.Spec.ReqTimestampMock.IsZero() || mock.Spec.ResTimestampMock.IsZero()
			if mock.Name == "" {
				if isUntimed {
					if mock.TestModeInfo.IsFiltered {
						b.hasUnnamedUntimedTrue = true
					} else {
						b.hasUnnamedUntimedFalse = true
					}
				}
			} else {
				ne := namedUnfilteredEntry{key: mock.TestModeInfo, mk: mock, untimed: isUntimed}
				if _, exists := b.byName[mock.Name]; !exists {
					b.byName[mock.Name] = ne
				} else {
					if b.nameDups == nil {
						b.nameDups = make(map[string][]namedUnfilteredEntry)
					}
					b.nameDups[mock.Name] = append(b.nameDups[mock.Name], ne)
				}
				if mock.TestModeInfo.IsSessionMapped {
					if b.sessionMappedNames == nil {
						b.sessionMappedNames = make(map[string]struct{})
					}
					b.sessionMappedNames[mock.Name] = struct{}{}
					if !mock.TestModeInfo.IsFiltered {
						b.sessionMappedMappingMismatch = true
					}
					if mock.TestModeInfo.IsFiltered != isUntimed {
						b.sessionMappedTimestampMismatch = true
					}
				} else if mock.TestModeInfo.IsFiltered {
					if b.mappedNames == nil {
						b.mappedNames = make(map[string]struct{})
					}
					b.mappedNames[mock.Name] = struct{}{}
				}
				if isUntimed {
					if b.untimedNames == nil {
						b.untimedNames = make(map[string]struct{})
					}
					b.untimedNames[mock.Name] = struct{}{}
				}
			}
		}
	}
	return b
}

// publishStartupLocked installs a newly built startup tier under m.treesMu,
// applying the tierNameIndexEnabled publish barrier so a tree built before
// enableTierNameIndexes cannot land unindexed after arming returns.
// Caller holds m.treesMu.Lock().
func (m *MockManager) publishStartupLocked(newStartup *TreeDb, newStartupKeys map[*models.Mock]models.TestModeInfo, startupNames map[string]struct{}, shared bool) {
	if m.tierNameIndexEnabled.Load() {
		newStartup.enableNameIndex()
	}
	m.startup = newStartup
	m.startupKeys = newStartupKeys
	m.startupNames.Store(&startupNames)
	m.startupShared.Store(shared)
	var piiStartup map[string]mocknoise.DeliveredFakeEntry
	var startupKinds map[models.Kind]bool
	for mk := range newStartupKeys {
		if mk == nil {
			continue
		}
		if mk.Kind != "" {
			if startupKinds == nil {
				startupKinds = make(map[models.Kind]bool, 4)
			}
			startupKinds[mk.Kind] = true
		}
		if mk.Name != "" && models.MockHasPIIMaskedValues(mk) {
			if entry, ok := mocknoise.ExtractAnswerFakeLiterals(mk); ok {
				if piiStartup == nil {
					piiStartup = make(map[string]mocknoise.DeliveredFakeEntry)
				}
				piiStartup[mk.Name] = entry
			}
		}
	}
	m.startupKinds = startupKinds
	if len(piiStartup) > 0 {
		m.exact.piiMaskedStartup.Store(&piiStartup)
	} else {
		m.exact.piiMaskedStartup.Store(nil)
	}
}

// publishReadThroughPIIMaskedLocked publishes the current read-through tier's
// extracted PII-masked fake literals atomically (without retaining *models.Mock
// bodies). Caller holds m.treesMu.Lock().
func (m *MockManager) publishReadThroughPIIMaskedLocked() {
	var piiRT map[string]mocknoise.DeliveredFakeEntry
	for name, mk := range m.readThrough.byName {
		if name != "" && models.MockHasPIIMaskedValues(mk) {
			if entry, ok := mocknoise.ExtractAnswerFakeLiterals(mk); ok {
				if piiRT == nil {
					piiRT = make(map[string]mocknoise.DeliveredFakeEntry)
				}
				piiRT[name] = entry
			}
		}
	}
	if len(piiRT) > 0 {
		m.exact.piiMaskedReadThrough.Store(&piiRT)
	} else {
		m.exact.piiMaskedReadThrough.Store(nil)
	}
}

// refreshUnfilteredPIIMaskedLocked rebuilds piiMaskedUnfiltered from the live
// resident m.unfiltered tree after an incremental UnfilteredWindow slide so
// both newly admitted and evicted PII-masked mocks are reflected accurately.
// Holds m.treesMu.RLock across Store so concurrent EnsureCohort / AdmitServedMock /
// PinKind writers (which hold m.treesMu.Lock) cannot suffer a lost update, and
// fast-paths O(1) when piiMaskedUnfiltered is already nil (plain non-PII sets).
func (m *MockManager) refreshUnfilteredPIIMaskedLocked() {
	m.treesMu.RLock()
	defer m.treesMu.RUnlock()
	if m.exact.piiMaskedUnfiltered.Load() == nil {
		return
	}
	var piiUnf map[string]mocknoise.DeliveredFakeEntry
	if m.unfiltered != nil {
		m.unfiltered.rangeValues(func(v interface{}) bool {
			if mk, ok := v.(*models.Mock); ok && mk != nil && mk.Name != "" && models.MockHasPIIMaskedValues(mk) {
				if entry, okEntry := mocknoise.ExtractAnswerFakeLiterals(mk); okEntry {
					if piiUnf == nil {
						piiUnf = make(map[string]mocknoise.DeliveredFakeEntry)
					}
					piiUnf[mk.Name] = entry
				}
			}
			return true
		})
	}
	if len(piiUnf) > 0 {
		m.exact.piiMaskedUnfiltered.Store(&piiUnf)
	} else {
		m.exact.piiMaskedUnfiltered.Store(nil)
	}
}

func (m *MockManager) refreshCarryPIIMasked() {
	var piiCarry map[string]mocknoise.DeliveredFakeEntry
	for _, mk := range m.carry.snapshot("") {
		if mk != nil && mk.Name != "" && models.MockHasPIIMaskedValues(mk) {
			if entry, ok := mocknoise.ExtractAnswerFakeLiterals(mk); ok {
				if piiCarry == nil {
					piiCarry = make(map[string]mocknoise.DeliveredFakeEntry)
				}
				piiCarry[mk.Name] = entry
			}
		}
	}
	if len(piiCarry) > 0 {
		m.exact.piiMaskedCarry.Store(&piiCarry)
	} else {
		m.exact.piiMaskedCarry.Store(nil)
	}
}

// addUnfilteredPIIMaskedLocked merges extracted PII-masked fake literals from
// entries admitted into m.unfiltered into piiMaskedUnfiltered via copy-on-write.
// Allocates zero bytes when none of entries carry PII-masked values.
// Caller holds m.treesMu.Lock().
func (m *MockManager) addUnfilteredPIIMaskedLocked(entries []treeBatchEntry) {
	type namedEntry struct {
		name  string
		entry mocknoise.DeliveredFakeEntry
	}
	var added []namedEntry
	for _, e := range entries {
		if e.mk != nil && e.mk.Name != "" && models.MockHasPIIMaskedValues(e.mk) {
			if ent, ok := mocknoise.ExtractAnswerFakeLiterals(e.mk); ok {
				added = append(added, namedEntry{name: e.mk.Name, entry: ent})
			}
		}
	}
	if len(added) == 0 {
		return
	}
	prev := m.exact.piiMaskedUnfiltered.Load()
	n := len(added)
	if prev != nil {
		n += len(*prev)
	}
	next := make(map[string]mocknoise.DeliveredFakeEntry, n)
	if prev != nil {
		for k, v := range *prev {
			next[k] = v
		}
	}
	for _, item := range added {
		next[item.name] = item.entry
	}
	m.exact.piiMaskedUnfiltered.Store(&next)
}

func (m *MockManager) publishFiltered(b tierBuild, bump bool) {
	if b.maxSortOrder > 0 {
		pkg.UpdateSortCounterIfHigher(b.maxSortOrder)
	}
	m.treesMu.Lock()
	// A kind that LEAVES the pool must be bumped too: `touched` is built from
	// the incoming slice only, so a kind present before and absent now keeps
	// its old revision — and a consumer caching by that revision never learns
	// its mocks are gone and keeps serving them.
	for k := range m.filteredByKind {
		b.touched[k] = struct{}{}
	}
	if m.tierNameIndexEnabled.Load() {
		b.tree.enableNameIndex()
	}
	m.filtered, m.filteredByKind, m.statelessFiltered = b.tree, b.byKind, b.stateless
	m.exact.piiMaskedFiltered.Store(b.piiMaskedPtr())
	m.treesMu.Unlock()
	if bump {
		for k := range b.touched {
			m.bumpRevisionKind(k)
		}
		m.bumpRevisionAll()
		m.clearUnscopedSpent()
		m.bumpOutsidePoolRevision()
	}
	// DEBUG_TRACE: prove what landed in m.filtered after the swap +
	// bump. Lists every PostgresV3 mock so we can correlate by mock name
	// against the failing hashes the parser later misses. Gated behind
	// logger.Check so non-Debug runs pay nothing for the fmt.Sprintf
	// + Revision() read.
	if b.v3Trace {
		if ce := m.logger.Check(zap.DebugLevel, "DEBUG_TRACE SetFilteredMocks: tree swapped + revision bumped"); ce != nil {
			ce.Write(
				zap.String("mockManagerPtr", fmt.Sprintf("%p", m)),
				zap.Int("inputMocks", b.inputs),
				zap.Int("postgresV3Mocks", len(b.v3Names)),
				zap.Strings("postgresV3MockNames", b.v3Names),
				zap.Uint64("newRevision", m.Revision()),
			)
		}
	}
}

func (m *MockManager) SetUnFilteredMocks(mocks []*models.Mock) {
	m.swapMu.Lock()
	defer m.swapMu.Unlock()
	m.unfilteredWin.Store(nil)
	ownForStaging(&mocks)
	m.noteBootEpochsLocked(mocks)
	m.installRecordedOfKindLocked()
	m.maybeInitStagingEpochLocked()
	m.bumpRecordedSetGen()
	m.stampSet(mocks)
	m.RegisterRecordedBackgroundMocks(mocks)
	m.publishUnfiltered(m.buildTier(mocks, false), true)
}

func (m *MockManager) publishUnfiltered(b tierBuild, bump bool) map[models.Kind]struct{} {
	if b.maxSortOrder > 0 {
		pkg.UpdateSortCounterIfHigher(b.maxSortOrder)
	}
	m.treesMu.Lock()
	// Same as the filtered path: bump kinds leaving the pool, not just those
	// arriving, or a consumer caches a stale index for a kind that emptied.
	for k := range m.unfilteredByKind {
		b.touched[k] = struct{}{}
	}
	if m.tierNameIndexEnabled.Load() {
		b.tree.enableNameIndex()
	}
	m.unfiltered, m.unfilteredByKind, m.statelessUnfiltered = b.tree, b.byKind, b.stateless
	m.retainedDirty = nil
	m.unfilteredByName = b.byName
	m.unfilteredNameDups = b.nameDups
	m.mappedUnfiltered = b.mappedNames
	m.sessionMappedUnfiltered = b.sessionMappedNames
	switch {
	case len(b.sessionMappedNames) == 0:
		m.sessionMappedState = sessionMappedUnknown
	case !b.sessionMappedMappingMismatch && b.sessionMappedTimestampMismatch:
		m.sessionMappedState = sessionMappedMapping
	case !b.sessionMappedTimestampMismatch && b.sessionMappedMappingMismatch:
		m.sessionMappedState = sessionMappedTimestamp
	case !b.sessionMappedMappingMismatch && !b.sessionMappedTimestampMismatch:
		m.sessionMappedState = sessionMappedMapping
	default:
		m.sessionMappedState = sessionMappedUnknown
	}
	m.unfilteredUntimed = b.untimedNames
	m.hasUnnamedUntimedTrue = b.hasUnnamedUntimedTrue
	m.hasUnnamedUntimedFalse = b.hasUnnamedUntimedFalse
	m.exact.piiMaskedUnfiltered.Store(b.piiMaskedPtr())
	m.treesMu.Unlock()
	m.unfilteredStaged.Store(true)
	m.unfilteredDeleted.Store(false)
	if bump {
		for k := range b.touched {
			m.bumpRevisionKind(k)
			m.bumpSessionKind(k)
		}
		m.clearUnscopedSpent()
		m.bumpRevisionAll()
		m.bumpOutsidePoolRevision()
	}
	return b.touched
}

func dnsStatelessKey(mk *models.Mock) string {
	if mk == nil {
		return ""
	}
	if mk.Spec.DNSReq != nil {
		return strings.ToLower(dns.Fqdn(mk.Spec.DNSReq.Name))
	}
	return mk.Name
}

// swapStatelessDNSLocked replaces from with to in m.statelessUnfiltered[models.DNS]
// under m.treesMu.Lock(). Returns false if the DNS lookup key changed or from is
// not found in the stateless slice.
func (m *MockManager) swapStatelessDNSLocked(from, to *models.Mock) bool {
	if from == nil || to == nil {
		return false
	}
	fromKey := dnsStatelessKey(from)
	toKey := dnsStatelessKey(to)
	if fromKey == "" || fromKey != toKey {
		return false
	}
	km := m.statelessUnfiltered[models.DNS]
	if km == nil {
		return false
	}
	list := km[fromKey]
	for i, cur := range list {
		if cur == from {
			list[i] = to
			if customComparator(from.TestModeInfo, to.TestModeInfo) != 0 {
				sortStatelessDNSList(list)
			}
			return true
		}
	}
	return false
}

// restoreRetainedUnfilteredLocked restores every unfiltered mock modified via
// UpdateUnFilteredMock since the last full unfiltered staging back to its
// original freshly-staged pointer and SortOrder in m.unfiltered,
// m.unfilteredByKind, and m.statelessUnfiltered (for DNS). Returns false
// (marking unfilteredDeleted so the caller falls back to full staging) if a
// concurrent update/delete raced with any tracked entry. Caller holds swapMu.
func (m *MockManager) restoreRetainedUnfilteredLocked() (map[models.Kind]struct{}, bool) {
	m.treesMu.Lock()
	defer m.treesMu.Unlock()
	if m.unfilteredDeleted.Load() || !m.unfilteredStaged.Load() {
		return nil, false
	}
	if len(m.retainedDirty) == 0 {
		return nil, true
	}
	var restoredKinds map[models.Kind]struct{}
	for cur, orig := range m.retainedDirty {
		if cur == nil || orig == nil {
			continue
		}
		okGlobal, gotReplaced := m.unfiltered.updateReplacing(cur.TestModeInfo, orig.TestModeInfo, orig, *cur)
		if !okGlobal || gotReplaced != cur {
			m.unfilteredDeleted.Store(true)
			m.retainedDirty = nil
			return nil, false
		}
		if unf := m.unfilteredByKind[orig.Kind]; unf != nil {
			if !unf.update(cur.TestModeInfo, orig.TestModeInfo, orig, *cur) {
				m.unfilteredDeleted.Store(true)
				m.retainedDirty = nil
				return nil, false
			}
		}
		if orig.Kind == models.DNS {
			if !m.swapStatelessDNSLocked(cur, orig) {
				m.unfilteredDeleted.Store(true)
				m.retainedDirty = nil
				return nil, false
			}
		}
		m.swapUnfilteredByNameLocked(cur, orig)
		if restoredKinds == nil {
			restoredKinds = make(map[models.Kind]struct{}, 2)
		}
		restoredKinds[orig.Kind] = struct{}{}
	}
	m.retainedDirty = nil
	return restoredKinds, true
}

// swapUnfilteredByNameLocked replaces from with to (and its stored key) in
// m.unfilteredByName / m.unfilteredNameDups under m.treesMu.Lock().
func (m *MockManager) swapUnfilteredByNameLocked(from, to *models.Mock) {
	if from == nil || to == nil || from.Name == "" || m.unfilteredByName == nil {
		return
	}
	if cur, ok := m.unfilteredByName[from.Name]; ok && cur.mk == from {
		m.unfilteredByName[from.Name] = namedUnfilteredEntry{key: to.TestModeInfo, mk: to, untimed: cur.untimed}
		return
	}
	if dups := m.unfilteredNameDups[from.Name]; len(dups) > 0 {
		for i, d := range dups {
			if d.mk == from {
				dups[i] = namedUnfilteredEntry{key: to.TestModeInfo, mk: to, untimed: d.untimed}
				return
			}
		}
	}
}

// applyMappingDeltaLocked updates TestModeInfo.IsFiltered ONLY for unfiltered
// mocks in S_true Δ T, where S_true is m.mappedUnfiltered and T is:
//   - mockMapping ∩ unfilteredByName when applyMapping is true (mapped test),
//   - m.unfilteredUntimed when applyMapping is false (timestamp / empty-mapping test).
//
// Each flipped mock is cloned via ShallowCopy + MarkPooled and replaced via
// updateReplacing / update (never swapValue, which would leave stale IsFiltered
// on the stored tree key). Caller holds swapMu.
func (m *MockManager) applyMappingDeltaLocked(applyMapping bool, mockMapping []string) (map[models.Kind]struct{}, bool) {
	m.treesMu.Lock()
	defer m.treesMu.Unlock()
	if m.unfilteredDeleted.Load() || !m.unfilteredStaged.Load() || m.unfiltered == nil {
		return nil, false
	}
	if (applyMapping && m.hasUnnamedUntimedTrue) || (!applyMapping && m.hasUnnamedUntimedFalse) {
		return nil, false
	}

	wantSessState := sessionMappedTimestamp
	if applyMapping {
		wantSessState = sessionMappedMapping
	}
	var target map[string]struct{}
	if applyMapping {
		if len(mockMapping) > 0 {
			for _, name := range mockMapping {
				if name == "" {
					continue
				}
				if _, isSess := m.sessionMappedUnfiltered[name]; isSess && len(m.unfilteredNameDups[name]) == 0 {
					continue
				}
				if _, inUnf := m.unfilteredByName[name]; !inUnf {
					continue
				}
				if target == nil {
					target = make(map[string]struct{}, len(mockMapping))
				}
				target[name] = struct{}{}
			}
		}
	} else {
		// Fast path: steady-state timestamp tests where S_true already equals
		// unfilteredUntimed perform zero allocations and zero tree writes,
		// provided no untimed name also has duplicate timed entries whose
		// IsFiltered flag might need resetting after a mapping test.
		if (len(m.sessionMappedUnfiltered) == 0 || m.sessionMappedState == sessionMappedTimestamp) && len(m.mappedUnfiltered) == len(m.unfilteredUntimed) {
			same := true
			for name := range m.mappedUnfiltered {
				if _, ok := m.unfilteredUntimed[name]; !ok || len(m.unfilteredNameDups[name]) > 0 {
					same = false
					break
				}
			}
			if same {
				return nil, true
			}
		}
		if len(m.unfilteredUntimed) > 0 {
			target = make(map[string]struct{}, len(m.unfilteredUntimed))
			for name := range m.unfilteredUntimed {
				if _, isSess := m.sessionMappedUnfiltered[name]; isSess && len(m.unfilteredNameDups[name]) == 0 {
					continue
				}
				target[name] = struct{}{}
			}
		}
	}

	var touched map[models.Kind]struct{}
	shared := m.startupShared.Load()

	flipEntry := func(entry namedUnfilteredEntry, wantFiltered bool) (namedUnfilteredEntry, bool) {
		cur := entry.mk
		if cur == nil || cur.TestModeInfo.IsFiltered == wantFiltered {
			return entry, true
		}
		next := cur.ShallowCopy()
		next.TestModeInfo.IsFiltered = wantFiltered
		next.MarkPooled()
		okGlobal, gotReplaced := m.unfiltered.updateReplacing(entry.key, next.TestModeInfo, next, *cur)
		if !okGlobal || gotReplaced != cur {
			m.unfilteredDeleted.Store(true)
			m.retainedDirty = nil
			return namedUnfilteredEntry{}, false
		}
		if unf := m.unfilteredByKind[cur.Kind]; unf != nil {
			if !unf.update(entry.key, next.TestModeInfo, next, *cur) {
				m.unfilteredDeleted.Store(true)
				m.retainedDirty = nil
				return namedUnfilteredEntry{}, false
			}
		}
		if cur.Kind == models.DNS {
			if !m.swapStatelessDNSLocked(cur, next) {
				m.unfilteredDeleted.Store(true)
				m.retainedDirty = nil
				return namedUnfilteredEntry{}, false
			}
		}
		if shared && m.startup != nil {
			if key, ok := m.startupKeys[cur]; ok {
				if m.startup.swapValue(key, cur, next) {
					delete(m.startupKeys, cur)
					m.startupKeys[next] = key
				}
			}
		}
		if touched == nil {
			touched = make(map[models.Kind]struct{}, 2)
		}
		touched[cur.Kind] = struct{}{}
		return namedUnfilteredEntry{key: next.TestModeInfo, mk: next, untimed: entry.untimed}, true
	}

	// flipName owns ONLY non-IsSessionMapped entries so duplicate names mixing
	// IsSessionMapped=true and IsSessionMapped=false never cross-contaminate.
	flipName := func(name string, wantFiltered bool, untimedOnly bool) bool {
		first, ok := m.unfilteredByName[name]
		if !ok {
			return true
		}
		if first.mk != nil && !first.mk.TestModeInfo.IsSessionMapped {
			targetFirst := wantFiltered && (!untimedOnly || first.untimed)
			updated, ok := flipEntry(first, targetFirst)
			if !ok {
				return false
			}
			m.unfilteredByName[name] = updated
		}
		if dups := m.unfilteredNameDups[name]; len(dups) > 0 {
			for i, d := range dups {
				if d.mk == nil || d.mk.TestModeInfo.IsSessionMapped {
					continue
				}
				targetDup := wantFiltered && (!untimedOnly || d.untimed)
				upd, ok := flipEntry(d, targetDup)
				if !ok {
					return false
				}
				dups[i] = upd
			}
		}
		return true
	}

	// Names in S_true \ T flip IsFiltered -> false.
	for name := range m.mappedUnfiltered {
		if _, keep := target[name]; !keep {
			if !flipName(name, false, false) {
				return nil, false
			}
		}
	}

	// Names in T \ S_true flip IsFiltered -> true (when applyMapping is false,
	// only untimed entries under duplicate names take IsFiltered=true).
	// When a name is already in S_true AND has duplicates (e.g., mixed untimed
	// + timed entries under the same name), re-evaluate its entries so timed
	// duplicates flip IsFiltered true <-> false when entering/leaving mapping.
	for name := range target {
		if _, already := m.mappedUnfiltered[name]; !already {
			if !flipName(name, true, !applyMapping) {
				return nil, false
			}
		} else if len(m.unfilteredNameDups[name]) > 0 {
			if !flipName(name, true, !applyMapping) {
				return nil, false
			}
		}
	}
	// Only flip session-mapped worker mocks when their 3-state mode differs
	// from wantSessState (O(1) steady state on mapped->mapped and timestamp->
	// timestamp: zero loops over C!). Touch ONLY entries with IsSessionMapped==true
	// so duplicate names mixing session-mapped and non-session-mapped entries keep
	// completely independent flags.
	if len(m.sessionMappedUnfiltered) > 0 && m.sessionMappedState != wantSessState {
		flipSessionMappedEntry := func(entry namedUnfilteredEntry, wantFiltered bool, untimedOnly bool) (namedUnfilteredEntry, bool) {
			if entry.mk == nil || !entry.mk.TestModeInfo.IsSessionMapped {
				return entry, true
			}
			return flipEntry(entry, wantFiltered && (!untimedOnly || entry.untimed))
		}
		for name := range m.sessionMappedUnfiltered {
			first, ok := m.unfilteredByName[name]
			if !ok {
				continue
			}
			want, untimedOnly := true, false
			if !applyMapping {
				_, isUntimed := m.unfilteredUntimed[name]
				want, untimedOnly = isUntimed, isUntimed
			}
			updated, ok := flipSessionMappedEntry(first, want, untimedOnly)
			if !ok {
				return nil, false
			}
			m.unfilteredByName[name] = updated
			if dups := m.unfilteredNameDups[name]; len(dups) > 0 {
				for i, d := range dups {
					upd, ok := flipSessionMappedEntry(d, want, untimedOnly)
					if !ok {
						return nil, false
					}
					dups[i] = upd
				}
			}
		}
		m.sessionMappedState = wantSessState
	}
	m.mappedUnfiltered = target
	return touched, true
}

// ---------- point updates / deletes (keep per-kind in sync) ----------

// mirrorStartup keeps the startup tier's copy of a recording in step with the
// session tier's. Staging at BaseTime files the session pool in BOTH tiers as
// one shared pointer (see SetMocksWithWindow's isInitialStaging branch), and
// GetSessionMocks — every parser's view of the reusable pool — lists the two
// tiers as one, telling them apart by pointer. When a match replaced the
// session tier's entry with an updated copy (a fresh sort order, learned
// noise) and left the startup tier holding the old pointer, every matched
// recording was listed twice from then on: a stateful dependency's cursor
// counted each duplicate as another recording and replayed a 1,2,3 sequence as
// 1,1,2,2,3, and a reader of the startup tier never saw what the match learned.
// So the startup tier now holds the same copy as the session tier: replaced is
// the copy the session tier held until this update. Called under mirrorMu.
func (m *MockManager) mirrorStartup(replaced, new *models.Mock) {
	m.treesMu.Lock()
	defer m.treesMu.Unlock()
	key, ok := m.startupKeys[replaced]
	if !ok || m.startup == nil {
		return
	}
	if m.startup.swapValue(key, replaced, new) {
		delete(m.startupKeys, replaced)
		m.startupKeys[new] = key
	}
}

// mirrorStartupDelete removes from the startup tier the mock a delete just
// took out of the session tier, when the startup tier holds it too (see
// mirrorStartup); otherwise the deleted recording stayed in the pool every
// parser reads through GetSessionMocks. Called under mirrorMu.
func (m *MockManager) mirrorStartupDelete(removed *models.Mock) {
	m.treesMu.Lock()
	defer m.treesMu.Unlock()
	key, ok := m.startupKeys[removed]
	if !ok || m.startup == nil {
		return
	}
	if m.startup.removeValue(key, removed) {
		delete(m.startupKeys, removed)
	}
}

func (m *MockManager) UpdateUnFilteredMock(old *models.Mock, new *models.Mock) bool {
	return m.updateUnFilteredMock(old, new, nil)
}

// updateUnFilteredMock is UpdateUnFilteredMock, settled under exact serving
// only while the store is at g's round when g is set (WithinRound).
func (m *MockManager) updateUnFilteredMock(old *models.Mock, new *models.Mock, g *roundGuard) bool {
	return m.updateUnFilteredMockWithTrack(old, new, g, m.isOutsideTestUnscoped(false), relaxModeDefault)
}

func (m *MockManager) updateUnFilteredMockTracked(old *models.Mock, new *models.Mock, outside, suiteScoped bool, mode unscopedRelaxMode) bool {
	return m.updateUnFilteredMockWithTrack(old, new, nil, outside && m.isOutsideTestUnscoped(suiteScoped), mode)
}

func (m *MockManager) updateUnFilteredMockWithTrack(old *models.Mock, new *models.Mock, g *roundGuard, trackUnscoped bool, mode unscopedRelaxMode) bool {
	if (old != nil && m.stalePooled(old)) || (new != nil && m.stalePooled(new)) {
		return false
	}
	epochAtEntry := m.stagingEpoch.Load()
	if m.exact.learnEnded.Load() && provenswitch.ExactMatching() {
		m.prepareOutside()
	} else if v := m.activeReadView(); v != nil && v.test == "" {
		m.prepareOutside()
	}
	// The copy the parser reports carries what it detected and what the
	// learn step learned onto the recording; the exact view knows it by
	// name, as it knows old. Preserve old's PII-masked check without touching
	// swapMu or mutating tier name maps on the consume path.
	served := new
	if served == nil {
		served = old
	}
	oldHasPII := models.MockHasPIIMaskedValues(old)
	var rolledBackUnscoped bool
	var rolledBackKind models.Kind
	ok := m.consumeAtOptEpoch(served, false, restoreDoorUpdate, g, epochAtEntry, oldHasPII, mode,
		func(piiRelaxed bool, piiTest string) bool {
			return m.updateUnFilteredTier(old, new, trackUnscoped, piiRelaxed, piiTest, &rolledBackUnscoped, &rolledBackKind)
		},
		func() { m.observeServed(new, g.flight()) })
	if rolledBackUnscoped {
		integrations.InvalidateStartHerdMissKind(m, rolledBackKind)
	}
	return ok
}

// sameOutsideMockValue reports whether new carries the exact same mock content,
// metadata, and TestModeInfo (including SortOrder) as old. When true under an
// outside-test exact view, a no-op keeping-door UpdateUnFilteredMock does not
// mutate the unfiltered tree, keeping StagingGeneration and SharedGeneration
// both accurate and flat. Callers that bump SortOrder to reorder session mocks
// take the mutating path (advancing GetSessionMocks order and StagingGeneration
// while keeping OutsidePoolRevision flat).
func sameSliceHeader[T any](a, b []T) bool {
	return len(a) == len(b) && (len(a) == 0 || &a[0] == &b[0])
}

func sameReqBodyNoise(a, b map[string][]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, av := range a {
		bv, ok := b[k]
		if !ok || !slices.Equal(av, bv) {
			return false
		}
	}
	return true
}

func sameOutsideMockValue(old, new *models.Mock) bool {
	if old == nil || new == nil {
		return false
	}
	if old == new {
		return true
	}
	if old.Version != new.Version || old.Name != new.Name || old.Kind != new.Kind ||
		old.ConnectionID != new.ConnectionID || old.Start != new.Start ||
		old.StartRef != new.StartRef ||
		old.Origin != new.Origin || old.Spec.Created != new.Spec.Created {
		return false
	}
	if !old.Spec.ReqTimestampMock.Equal(new.Spec.ReqTimestampMock) ||
		!old.Spec.ResTimestampMock.Equal(new.Spec.ResTimestampMock) {
		return false
	}
	if old.TestModeInfo != new.TestModeInfo {
		return false
	}
	if !sameSliceHeader(old.Noise, new.Noise) ||
		!maps.Equal(old.Spec.Metadata, new.Spec.Metadata) ||
		!sameReqBodyNoise(old.Spec.ReqBodyNoise, new.Spec.ReqBodyNoise) ||
		!maps.Equal(old.Spec.Clocks, new.Spec.Clocks) ||
		(len(old.Spec.Variables) != len(new.Spec.Variables) || (len(old.Spec.Variables) > 0 && !reflect.DeepEqual(old.Spec.Variables, new.Spec.Variables))) {
		return false
	}
	if old.Spec.HTTPReq != new.Spec.HTTPReq || old.Spec.HTTPResp != new.Spec.HTTPResp ||
		old.Spec.HTTP2Req != new.Spec.HTTP2Req || old.Spec.HTTP2Resp != new.Spec.HTTP2Resp ||
		old.Spec.GRPCReq != new.Spec.GRPCReq || old.Spec.GRPCResp != new.Spec.GRPCResp ||
		old.Spec.DNSReq != new.Spec.DNSReq || old.Spec.DNSResp != new.Spec.DNSResp ||
		old.Spec.PostgresV3 != new.Spec.PostgresV3 ||
		old.Spec.ConnFailure != new.Spec.ConnFailure ||
		old.Spec.Fault != new.Spec.Fault ||
		old.Spec.Authored != new.Spec.Authored ||
		old.Spec.Async != new.Spec.Async {
		return false
	}
	return sameSliceHeader(old.Spec.GenericRequests, new.Spec.GenericRequests) &&
		sameSliceHeader(old.Spec.GenericResponses, new.Spec.GenericResponses) &&
		sameSliceHeader(old.Spec.MongoRequests, new.Spec.MongoRequests) &&
		sameSliceHeader(old.Spec.MongoResponses, new.Spec.MongoResponses) &&
		sameSliceHeader(old.Spec.PostgresRequestsV2, new.Spec.PostgresRequestsV2) &&
		sameSliceHeader(old.Spec.PostgresResponsesV2, new.Spec.PostgresResponsesV2) &&
		sameSliceHeader(old.Spec.MySQLRequests, new.Spec.MySQLRequests) &&
		sameSliceHeader(old.Spec.MySQLResponses, new.Spec.MySQLResponses) &&
		sameSliceHeader(old.Spec.Correlations, new.Spec.Correlations)
}

// updateUnFilteredTier files new over old in the session tier, and reports
// whether it was consumed. It may run holding the round lock (consumeAt).
func (m *MockManager) updateUnFilteredTier(old *models.Mock, new *models.Mock, trackUnscoped, piiRelaxed bool, piiTest string, rolledBackUnscoped *bool, rolledBackKind *models.Kind) bool {
	if old != nil && m.stalePooled(old) {
		return false
	}
	// Under an outside-test exact view, a no-op keeping-door
	// UpdateUnFilteredMock whose content, metadata, and TestModeInfo (including
	// SortOrder) did not change does not mutate the unfiltered tree: verify old
	// is present, record usage, and bump SessionRevision/Consumed only so
	// StagingGeneration and SharedGeneration remain both consistent and flat.
	if v := m.activeReadView(); v != nil && v.test == "" && new != nil && !new.IsProtocolPhase() && sameOutsideMockValue(old, new) {
		m.treesMu.RLock()
		globalTree := m.unfiltered
		startupTree := m.startup
		m.treesMu.RUnlock()
		hasSame := (globalTree != nil && globalTree.hasSame(old.TestModeInfo, *old)) ||
			(m.activeExactPoolWindow() != nil && startupTree != nil && startupTree.hasSame(old.TestModeInfo, *old))
		if hasSame {
			if err := m.flagMockAsUsed(models.MockState{
				Name:                  new.Name,
				Kind:                  new.Kind,
				Usage:                 models.Updated,
				IsFiltered:            new.TestModeInfo.IsFiltered,
				SortOrder:             new.TestModeInfo.SortOrder,
				Type:                  new.Spec.Metadata["type"],
				DataPlane:             dataPlaneTyped(new),
				Lifetime:              new.TestModeInfo.Lifetime,
				ReqTimestampMock:      models.FormatMockTimestamp(new.Spec.ReqTimestampMock),
				ResTimestampMock:      models.FormatMockTimestamp(new.Spec.ResTimestampMock),
				AnswerPlaced:          models.IsAnswerPlaced(new),
				ReqBodyNoise:          reqBodyNoiseOf(new.Spec),
				AutoLearnedNoise:      autoLearnedNoiseOf(new.Spec),
				Variables:             variablesOf(new.Spec),
				Clocks:                clocksOf(new.Spec),
				Binds:                 bindsOf(new.Spec),
				LearnedAfterEnd:       m.learnedAfterEnd(old, new),
				PIIMaskedRelaxed:      piiRelaxed,
				PIIMaskedRelaxedTests: piiRelaxedTestsOf(piiTest),
			}, old.TestModeInfo.StagedSet); err != nil {
				if errors.Is(err, errPreviousSet) {
					return false
				}
				if m.logger != nil {
					m.logger.Error("failed to flag mock as used", zap.Error(err))
				}
			}
			m.noteKeptAnswer(new)
			if old.Kind == new.Kind && old.Name == new.Name && old.TestModeInfo.IsFiltered == new.TestModeInfo.IsFiltered &&
				(old == new || sameMockPayloadExceptSortAndFilter(old, new)) {
				m.bumpSessionCleanUpdateKind(new.Kind)
			} else {
				m.bumpSessionKind(new.Kind)
			}
			m.bumpConsumed(new.Kind)
			return true
		}
	}
	claimUnscoped := false
	if trackUnscoped && new != nil && new.Name != "" && m.exactView() == nil &&
		!new.IsProtocolPhase() && models.IsMessageDelivery(new) {
		if m.markUnscopedSpent(new.Name) {
			return false
		}
		claimUnscoped = true
	}
	// Snapshot the legacy tree pointer safely
	m.treesMu.RLock()
	globalTree := m.unfiltered
	m.treesMu.RUnlock()
	new.MarkPooled() // matchers can reach it from here on; see models.Mock.pooled
	shared := m.startupShared.Load()
	if shared {
		m.mirrorMu.Lock()
	}
	// Update legacy/global tree first (it keeps its window index right; see
	// TreeDb.update)
	updatedGlobal, replaced, replacedKey := globalTree.updateReplacingWithKey(old.TestModeInfo, new.TestModeInfo, new, *old)
	if updatedGlobal && replaced != nil && provenswitch.ExactMatching() && m.exactView() != nil {
		// What the staging put in the trees, before this staging's first
		// filing of a copy of it: the base its retry cycles are served
		// (keptOverlay.onto).
		m.exact.kept.filed.note(m.stagingEpoch.Load(), replaced)
	}
	if shared {
		if updatedGlobal && replaced != nil {
			// The copy the tree held, which is not always the caller's old: a
			// concurrent match of the same recording may have replaced it
			// first. Mirrored under the same lock as the update, so two
			// matches cannot mirror out of order.
			m.mirrorStartup(replaced, new)
		}
		m.mirrorMu.Unlock()
	}

	oldK, newK := old.Kind, new.Kind
	var updatedOldKind, updatedNewKind bool
	updatedPoolWindow := false
	promotedUnf := false

	if !updatedGlobal {
		if pw := m.activeExactPoolWindow(); pw != nil && pw.UpdateAdmitted(m, old, new) {
			updatedGlobal = true
			updatedPoolWindow = true
			updatedNewKind = true
			if provenswitch.ExactMatching() && m.exactView() != nil {
				m.exact.kept.filed.note(m.stagingEpoch.Load(), old)
			}
		}
	}

	if updatedPoolWindow {
		// ExactPoolWindow-admitted mocks live in m.startup (never m.unfiltered),
		// so keep per-kind unf untouched and avoid forcing full reload on next staging.
	} else if oldK == newK {
		// Same kind: update the per-kind tree under lock
		_, unf := m.ensureKindTrees(newK)
		m.treesMu.Lock()
		updatedNewKind = unf.update(old.TestModeInfo, new.TestModeInfo, new, *old)

		// Self-heal if global updated but per-kind missed.
		//
		// This is the legitimate filtered→unfiltered promotion case: a
		// parser (Postgres v2 matcher is the load-bearing caller) calls
		// UpdateUnFilteredMock on a mock that lived only in the filtered
		// pool, so the unfiltered per-kind tree was never seeded with
		// it. The insert below brings per-kind into sync with global so
		// future per-kind fast-path reads (GetMySQLCounts,
		// GetPostgresSessionMocks, etc.) see the consumed mock. Kept at
		// Debug because it fires dozens of times per normal replay and
		// is not user-actionable.
		if updatedGlobal && !updatedNewKind {
			if m.logger != nil && m.logger.Core().Enabled(zap.DebugLevel) {
				m.logger.Debug("seeding per-kind unfiltered tree from global on first update",
					zap.String("kind", string(newK)),
					zap.String("mockName", new.Name),
					zap.Any("testModeInfo", new.TestModeInfo),
				)
			}
			unf.insert(new.TestModeInfo, new)
			updatedNewKind = true
			promotedUnf = true
			// Filtered->unfiltered promotion added an entry not present at
			// initial staging; force full reload on next staging.
			m.unfilteredDeleted.Store(true)
			m.retainedDirty = nil
		} else if updatedGlobal {
			// Track O(touched) rollback back to the original staged entry so
			// SetFilteredMocksWithWindow restores exact staged order between
			// tests. Same-pointer updates whose SortOrder and IsFiltered did
			// not change are no-ops and keep retention intact; DNS updates
			// with the same lookup key update statelessUnfiltered in place and
			// roll back via retainedDirty. Non-restorable mutations (in-place
			// key edits, renames, or DNS key changes) force a full reload.
			samePtrNoOp := replaced == new &&
				replacedKey.SortOrder == new.TestModeInfo.SortOrder &&
				replacedKey.IsFiltered == new.TestModeInfo.IsFiltered &&
				old.TestModeInfo.SortOrder == new.TestModeInfo.SortOrder &&
				old.TestModeInfo.IsFiltered == new.TestModeInfo.IsFiltered
			if samePtrNoOp {
				// No pointer, SortOrder, or IsFiltered change; keep retention intact.
			} else if replaced == nil || replaced == new || replaced.Name != new.Name {
				m.unfilteredDeleted.Store(true)
				m.retainedDirty = nil
			} else if oldK == models.DNS && !m.swapStatelessDNSLocked(replaced, new) {
				m.unfilteredDeleted.Store(true)
				m.retainedDirty = nil
			} else if m.unfilteredStaged.Load() {
				if m.retainedDirty == nil {
					m.retainedDirty = make(map[*models.Mock]*models.Mock)
				}
				if orig, ok := m.retainedDirty[replaced]; ok {
					delete(m.retainedDirty, replaced)
					m.retainedDirty[new] = orig
				} else {
					m.retainedDirty[new] = replaced
				}
				m.swapUnfilteredByNameLocked(replaced, new)
			}
		}
		m.treesMu.Unlock()
	} else {
		// Kind changed: remove from old kind tree, insert/update in new kind tree under one lock
		_, oldUnf := m.ensureKindTrees(oldK)
		_, newUnf := m.ensureKindTrees(newK)
		m.treesMu.Lock()
		updatedOldKind = oldUnf.delete(old.TestModeInfo)
		updatedNewKind = newUnf.update(old.TestModeInfo, new.TestModeInfo, new, *old)
		if !updatedNewKind {
			newUnf.insert(new.TestModeInfo, new)
			updatedNewKind = true
		}
		m.retainedDirty = nil
		m.treesMu.Unlock()
		if m.logger != nil {
			m.logger.Info("moved mock across kinds",
				zap.String("mockName", new.Name),
				zap.String("fromKind", string(oldK)),
				zap.String("toKind", string(newK)),
			)
		}
		m.unfilteredDeleted.Store(true)
	}

	// Mark usage if global changed (legacy behavior)
	if updatedGlobal {
		if err := m.flagMockAsUsed(models.MockState{
			Name:                  new.Name,
			Kind:                  new.Kind,
			Usage:                 models.Updated,
			IsFiltered:            new.TestModeInfo.IsFiltered,
			SortOrder:             new.TestModeInfo.SortOrder,
			Type:                  new.Spec.Metadata["type"],
			DataPlane:             dataPlaneTyped(new),
			Lifetime:              new.TestModeInfo.Lifetime,
			ReqTimestampMock:      models.FormatMockTimestamp(new.Spec.ReqTimestampMock),
			ResTimestampMock:      models.FormatMockTimestamp(new.Spec.ResTimestampMock),
			AnswerPlaced:          models.IsAnswerPlaced(new),
			ReqBodyNoise:          reqBodyNoiseOf(new.Spec),
			AutoLearnedNoise:      autoLearnedNoiseOf(new.Spec),
			Variables:             variablesOf(new.Spec),
			Clocks:                clocksOf(new.Spec),
			Binds:                 bindsOf(new.Spec),
			LearnedAfterEnd:       m.learnedAfterEnd(old, new),
			PIIMaskedRelaxed:      piiRelaxed,
			PIIMaskedRelaxedTests: piiRelaxedTestsOf(piiTest),
		}, old.TestModeInfo.StagedSet); err != nil {
			if errors.Is(err, errPreviousSet) {
				// The previous set's pool: not this set's consume.
				updatedGlobal = false
			} else {
				m.logger.Error("failed to flag mock as used", zap.Error(err))
			}
		}
	}

	if !updatedGlobal && claimUnscoped {
		m.unmarkUnscopedSpent(new.Name)
		if rolledBackUnscoped != nil {
			*rolledBackUnscoped = true
		}
		if rolledBackKind != nil {
			k := newK
			if k == "" {
				k = oldK
			}
			*rolledBackKind = k
		}
	}
	// One of the pool's, of any lifetime, answered a call, which a test's
	// view may hide (noteKeptAnswer).
	if updatedGlobal {
		m.noteKeptAnswer(new)
		if trackUnscoped && !claimUnscoped && m.exactView() == nil {
			usedName := ""
			if new != nil && new.Name != "" {
				usedName = new.Name
			} else if old != nil {
				usedName = old.Name
			}
			m.markUnscopedKeptUsed(usedName)
		}
		if w := m.activeUnfilteredWindow(); w != nil {
			w.NoteUpdate(old, new)
		}
	}

	// Bump revisions accurately:
	// - global only if the global tree changed
	// - per-kind only for kinds whose per-kind tree changed
	if oldK != newK {
		if updatedOldKind {
			m.bumpRevisionKind(oldK)
			m.bumpSessionKind(oldK)
		}
		if updatedNewKind {
			m.bumpRevisionKind(newK)
			m.bumpSessionKind(newK)
		}
	} else if updatedNewKind {
		m.bumpRevisionKind(newK)
		samePayload := !promotedUnf && old.Name == new.Name && sameMockPayloadExceptSortAndFilter(old, new)
		cleanPayload := samePayload && old.TestModeInfo.IsFiltered == new.TestModeInfo.IsFiltered
		if cleanPayload {
			m.bumpSessionCleanUpdateKind(newK)
		} else {
			m.bumpSessionKind(newK)
		}
		if updatedPoolWindow {
			if cleanPayload {
				m.bumpOutsidePoolAdmitKind(newK)
			} else {
				m.bumpOutsidePoolRevisionKind(newK)
			}
		} else if !samePayload {
			m.bumpOutsidePoolRevisionKind(newK)
		}
	}
	if updatedGlobal {
		m.bumpRevisionAll()
	}
	return updatedGlobal
}

func (m *MockManager) DeleteFilteredMock(mock models.Mock) bool {
	return m.deleteFilteredMock(mock, nil)
}

// recordUnscopedSpent records a consumed non-protocol-phase LifetimePerTest
// recording in m.exact.unscopedSpent when consumed outside any test scope in
// scoped mock replay (v == nil), so unscopedOutsidePool omits copies living in
// another tier (e.g. m.unfiltered after DeleteFilteredMock/DeleteStartupMock
// evicted m.startup) and MockSpent immediately reports it spent.
func (m *MockManager) recordUnscopedSpent(mk *models.Mock, trackUnscoped bool) {
	if trackUnscoped && mk != nil && mk.Name != "" && m.exactView() == nil &&
		!mk.IsProtocolPhase() && mk.TestModeInfo.Lifetime == models.LifetimePerTest {
		m.markUnscopedSpent(mk.Name)
	}
}

// deleteFilteredMock is DeleteFilteredMock, settled under exact serving only
// while the store is at g's round when g is set (WithinRound).
func (m *MockManager) deleteFilteredMock(mock models.Mock, g *roundGuard) bool {
	return m.deleteFilteredMockWithTrack(mock, g, m.isOutsideTestUnscoped(false), relaxModeDefault)
}

func (m *MockManager) deleteFilteredMockTracked(mock models.Mock, outside, suiteScoped bool, mode unscopedRelaxMode) bool {
	return m.deleteFilteredMockWithTrack(mock, nil, outside && m.isOutsideTestUnscoped(suiteScoped), mode)
}

func (m *MockManager) deleteFilteredMockWithTrack(mock models.Mock, g *roundGuard, trackUnscoped bool, mode unscopedRelaxMode) bool {
	return m.consumeValueAtOpt(mock, true, restoreDoorFiltered, g, true, mode, func(mk models.Mock, piiRelaxed bool, piiTest string) bool {
		return m.deleteFilteredTierWithTrack(mk, trackUnscoped, piiRelaxed, piiTest)
	})
}

// deleteFilteredTier takes mock out of its tier, the per-test one first, and
// reports whether it was consumed.
func (m *MockManager) deleteFilteredTier(mock models.Mock) bool {
	return m.deleteFilteredTierWithTrack(mock, m.isOutsideTestUnscoped(false), false, "")
}

func (m *MockManager) deleteFilteredTierWithTrack(mock models.Mock, trackUnscoped, piiRelaxed bool, piiTest string) bool {
	if m.stalePooled(&mock) {
		return false
	}
	m.treesMu.RLock()
	globalTree := m.filtered
	m.treesMu.RUnlock()
	// Identity-checked: the key is tier-local, so a mock taken from another
	// tier addresses a DIFFERENT mock here. See TreeDb.sameMock.
	deletedGlobal, removed := globalTree.deleteMockReturning(mock.TestModeInfo, mock)

	// per-kind
	k := mock.Kind
	flt, _ := m.ensureKindTrees(k)
	m.treesMu.Lock()
	deletedKind := flt.deleteMock(mock.TestModeInfo, mock)
	m.treesMu.Unlock()

	// consumed: the per-test tree held it and the consume counts. A
	// carry-over mock or message delivery the app consumed as it started is
	// not consumed again (bootConsumed: a copy test-1's staging filed before
	// that consume landed), and a mock the previous set pooled is not this
	// set's (errPreviousSet): either leaves the tree without it and reports it
	// not consumed, so the caller matches again against the pool.
	consumed := deletedGlobal
	bootDelivery := false
	if deletedGlobal && isBootSingleConsume(&mock) {
		if m.bootConsumed(&mock) {
			consumed = false
		} else if models.IsMessageDelivery(&mock) && !m.HasFirstTestFired() {
			if !m.takeBootOnce(&mock) {
				consumed = false
			} else {
				bootDelivery = true
			}
		}
	}
	if consumed {
		if err := m.flagMockAsUsed(models.MockState{
			Name:                  mock.Name,
			Kind:                  mock.Kind,
			Usage:                 models.Deleted,
			IsFiltered:            mock.TestModeInfo.IsFiltered,
			SortOrder:             mock.TestModeInfo.SortOrder,
			Type:                  mock.Spec.Metadata["type"],
			DataPlane:             dataPlaneTyped(&mock),
			Lifetime:              mock.TestModeInfo.Lifetime,
			ReqTimestampMock:      models.FormatMockTimestamp(mock.Spec.ReqTimestampMock),
			ResTimestampMock:      models.FormatMockTimestamp(mock.Spec.ResTimestampMock),
			AnswerPlaced:          models.IsAnswerPlaced(&mock),
			ReqBodyNoise:          reqBodyNoiseOf(mock.Spec),
			AutoLearnedNoise:      autoLearnedNoiseOf(mock.Spec),
			Variables:             variablesOf(mock.Spec),
			Clocks:                clocksOf(mock.Spec),
			Binds:                 bindsOf(mock.Spec),
			LearnedAfterEnd:       m.learnedAfterEndAt(removed, &mock),
			CarryOver:             bootDelivery,
			PIIMaskedRelaxed:      piiRelaxed,
			PIIMaskedRelaxedTests: piiRelaxedTestsOf(piiTest),
		}, mock.TestModeInfo.StagedSet); err != nil {
			if errors.Is(err, errPreviousSet) {
				consumed = false
			} else {
				m.logger.Error("failed to flag mock as used", zap.Error(err))
			}
		}
		// The log refuses a mock an earlier set pooled itself, as the flag
		// does (answeredLog.note).
		m.noteAnswered(mock)
	}

	// Bump per-kind only if that tree changed; global only if global changed
	if deletedKind {
		m.bumpRevisionKind(k)
	}
	if deletedGlobal {
		m.bumpRevisionAll()
	}
	if deletedGlobal {
		if consumed {
			m.recordUnscopedSpent(&mock, trackUnscoped)
		}
		return consumed
	}

	// Not in the per-test tier. Fall back to the startup tier before reporting
	// failure, because the caller almost certainly matched this mock out of
	// GetSessionMocks — which is startup UNION session — and a startup-tier
	// mock has no other consume door: mongo v2 is the ONLY parser in the tree
	// that calls DeleteStartupMock itself.
	//
	// This matters far more than it looks. Every other consume site treats a
	// false here as "another goroutine won the race, retry against the shrunk
	// pool" and loops: http/match.go's `for {}` re-fetches the pool and
	// continues, and generic, grpcV2, http2, mongo v1, sqs and kafka all have
	// the same shape. The pool does not shrink, so the retry re-picks the same
	// mock and spins until the request context dies. Before the tier keys were
	// disambiguated the blind delete always "succeeded" — evicting the WRONG
	// mock — which is what accidentally kept those loops terminating.
	//
	// Returning true here keeps the caller contract ("consumed, stop looping")
	// exactly as it was, while the mock that actually gets consumed is now the
	// one the caller matched instead of whatever shared its key.
	//
	// Call the tier-level deleteStartupTier directly rather than the public
	// deleteStartupMock door: deleteFilteredTier may run under exactConsumeAt's
	// round lock, where re-entering consumeValueAt -> exactConsumeAt -> lockRound
	// would self-deadlock on round.mu. The outer consumeValueAt already ran
	// exact-view / background settlement and invokes observeServed once on return.
	if mock.Name != "" && m.deleteStartupTierWithTrack(mock, trackUnscoped, piiRelaxed, piiTest) {
		return true
	}
	// Last, the carry-over tier (models.CarryOverKind kinds only): a mock
	// reachable outside its own window, consumed by whichever test the
	// application happened to publish it in. Deleted, like any consumed
	// per-test mock, so the agent's next load filters it out; CarryOver, so
	// the replay attributes it to its own window.
	if models.CarryOverKind(mock.Kind) {
		if mk, ok := m.carry.take(mock); ok {
			// Not one the app consumed as it started, and only of this set's
			// pool, as at the per-test door above.
			if m.bootConsumed(mk) {
				m.bumpRevisionKind(mk.Kind)
				m.bumpRevisionAll()
				return false
			}
			if err := m.flagMockAsUsed(models.MockState{
				Name:                  mk.Name,
				Kind:                  mk.Kind,
				Usage:                 models.Deleted,
				IsFiltered:            mk.TestModeInfo.IsFiltered,
				SortOrder:             mk.TestModeInfo.SortOrder,
				Type:                  mk.Spec.Metadata["type"],
				DataPlane:             dataPlaneTyped(mk),
				Lifetime:              mk.TestModeInfo.Lifetime,
				ReqTimestampMock:      models.FormatMockTimestamp(mk.Spec.ReqTimestampMock),
				ResTimestampMock:      models.FormatMockTimestamp(mk.Spec.ResTimestampMock),
				AnswerPlaced:          models.IsAnswerPlaced(mk),
				ReqBodyNoise:          reqBodyNoiseOf(mock.Spec),
				AutoLearnedNoise:      autoLearnedNoiseOf(mock.Spec),
				Variables:             variablesOf(mock.Spec),
				Clocks:                clocksOf(mock.Spec),
				Binds:                 bindsOf(mock.Spec),
				LearnedAfterEnd:       m.learnedAfterEnd(m.servedAs(mk), &mock),
				CarryOver:             true,
				PIIMaskedRelaxed:      piiRelaxed,
				PIIMaskedRelaxedTests: piiRelaxedTestsOf(piiTest),
			}, mk.TestModeInfo.StagedSet); err != nil {
				if errors.Is(err, errPreviousSet) {
					m.bumpRevisionKind(mk.Kind)
					m.bumpRevisionAll()
					return false
				}
				m.logger.Error("failed to flag carry-over mock as used", zap.Error(err))
			}
			m.bumpRevisionKind(mk.Kind)
			m.bumpRevisionAll()
			return true
		}
	}
	return false
}

func (m *MockManager) DeleteUnFilteredMock(mock models.Mock) bool {
	return m.deleteUnFilteredMock(mock, nil)
}

// deleteUnFilteredMock is DeleteUnFilteredMock, settled under exact serving
// only while the store is at g's round when g is set (WithinRound).
func (m *MockManager) deleteUnFilteredMock(mock models.Mock, g *roundGuard) bool {
	return m.deleteUnFilteredMockWithTrack(mock, g, m.isOutsideTestUnscoped(false), relaxModeDefault)
}

func (m *MockManager) deleteUnFilteredMockTracked(mock models.Mock, outside, suiteScoped bool, mode unscopedRelaxMode) bool {
	return m.deleteUnFilteredMockWithTrack(mock, nil, outside && m.isOutsideTestUnscoped(suiteScoped), mode)
}

func (m *MockManager) deleteUnFilteredMockWithTrack(mock models.Mock, g *roundGuard, trackUnscoped bool, mode unscopedRelaxMode) bool {
	return m.consumeValueAt(mock, true, g, true, mode, func(mk models.Mock, piiRelaxed bool, piiTest string) bool {
		return m.deleteUnFilteredTierWithTrack(mk, trackUnscoped, piiRelaxed, piiTest)
	})
}

// deleteUnFilteredTier takes mock out of the session tier, and reports
// whether it was consumed.
func (m *MockManager) deleteUnFilteredTier(mock models.Mock) bool {
	return m.deleteUnFilteredTierWithTrack(mock, m.isOutsideTestUnscoped(false), false, "")
}

func (m *MockManager) deleteUnFilteredTierWithTrack(mock models.Mock, trackUnscoped, piiRelaxed bool, piiTest string) bool {
	if m.stalePooled(&mock) {
		return false
	}
	m.treesMu.RLock()
	globalTree := m.unfiltered
	m.treesMu.RUnlock()
	shared := m.startupShared.Load()
	if shared {
		m.mirrorMu.Lock()
	}
	// Identity-checked for the same reason as DeleteFilteredMock: the key is
	// tier-local, so a mock from another tier addresses a different entry here.
	deletedGlobal, removed := globalTree.deleteMockReturning(mock.TestModeInfo, mock)
	if shared {
		if deletedGlobal && removed != nil {
			m.mirrorStartupDelete(removed)
		}
		m.mirrorMu.Unlock()
	}

	// per-kind
	k := mock.Kind
	_, unf := m.ensureKindTrees(k)
	m.treesMu.Lock()
	deletedKind := unf.deleteMock(mock.TestModeInfo, mock)
	if deletedGlobal {
		m.retainedDirty = nil
	}
	m.treesMu.Unlock()

	if deletedGlobal {
		if w := m.activeUnfilteredWindow(); w != nil {
			w.NoteDelete(mock.Name)
		}
		m.unfilteredDeleted.Store(true)
		if err := m.flagMockAsUsed(models.MockState{
			Name:                  mock.Name,
			Kind:                  mock.Kind,
			Usage:                 models.Deleted,
			IsFiltered:            mock.TestModeInfo.IsFiltered,
			SortOrder:             mock.TestModeInfo.SortOrder,
			Type:                  mock.Spec.Metadata["type"],
			DataPlane:             dataPlaneTyped(&mock),
			Lifetime:              mock.TestModeInfo.Lifetime,
			ReqTimestampMock:      models.FormatMockTimestamp(mock.Spec.ReqTimestampMock),
			ResTimestampMock:      models.FormatMockTimestamp(mock.Spec.ResTimestampMock),
			AnswerPlaced:          models.IsAnswerPlaced(&mock),
			ReqBodyNoise:          reqBodyNoiseOf(mock.Spec),
			AutoLearnedNoise:      autoLearnedNoiseOf(mock.Spec),
			Variables:             variablesOf(mock.Spec),
			Clocks:                clocksOf(mock.Spec),
			Binds:                 bindsOf(mock.Spec),
			LearnedAfterEnd:       m.learnedAfterEndAt(removed, &mock),
			PIIMaskedRelaxed:      piiRelaxed,
			PIIMaskedRelaxedTests: piiRelaxedTestsOf(piiTest),
		}, mock.TestModeInfo.StagedSet); err != nil {
			if errors.Is(err, errPreviousSet) {
				// The previous set's pool: not this set's consume. The
				// tree changed all the same.
				m.bumpRevisionAll()
				deletedGlobal = false
			} else {
				m.logger.Error("failed to flag mock as used", zap.Error(err))
			}
		}
	}

	// Bump per-kind only if that tree changed; global only if global changed
	if deletedKind {
		m.bumpRevisionKind(k)
		m.bumpSessionKind(k)
	}
	if deletedGlobal {
		m.recordUnscopedSpent(&mock, trackUnscoped)
		m.bumpRevisionAll()
	}
	return deletedGlobal
}

// DeleteStartupMock removes a matched startup-tier mock from the
// startup tree so the next identical query served from that tier (at
// boot phase, or by the startup-tier rescue after a test's per-test pool
// misses) picks the next-recorded same-shape mock in chronological
// order. This is the boot-path analogue of DeleteFilteredMock for the
// startup tier.
//
// Required for boot-phase replay correctness: when an application
// issues the same query repeatedly during recording while DB state
// mutates, the recorder captures multiple same-shape mocks with
// diverging responses. The mongo/v2 matcher (keploy/integrations,
// pkg/mongo/v2/match.go) serves startup-tier candidates that score the
// same earliest-recorded first, at boot phase and in the startup-tier
// rescue; this consumer advances through that order so the booting app
// sees the same response chain it saw at record time. Without
// consumption, the matcher repeatedly picks the same earliest mock and
// follow-on revalidation queries fail.
//
// Implementation note: the startup tree is keyed by a tier-local
// TestModeInfo copy (see the comment on the SetMocksWithWindow branch
// that builds m.startup), so a direct key-based delete using
// mock.TestModeInfo from the caller would miss. Instead, scan by name
// to find the live tier-local key, then delete via that key.
//
// Returns true if the mock was found and removed; false if the mock
// was never in the startup tree (e.g. it was a filtered/session/
// connection-tier mock, or a prior DeleteStartupMock already consumed
// it).
func (m *MockManager) DeleteStartupMock(mock models.Mock) bool {
	return m.deleteStartupMock(mock, nil, true)
}

// deleteStartupMock is DeleteStartupMock, telling the served observer only
// with observe (a caller that told it already does not), and settled under
// exact serving only while the store is at g's round when g is set
// (WithinRound).
func (m *MockManager) deleteStartupMock(mock models.Mock, g *roundGuard, observe bool) bool {
	return m.deleteStartupMockWithTrack(mock, g, observe, m.isOutsideTestUnscoped(false), relaxModeDefault)
}

func (m *MockManager) deleteStartupMockTracked(mock models.Mock, outside, suiteScoped bool, mode unscopedRelaxMode) bool {
	return m.deleteStartupMockWithTrack(mock, nil, true, outside && m.isOutsideTestUnscoped(suiteScoped), mode)
}

func (m *MockManager) deleteStartupMockWithTrack(mock models.Mock, g *roundGuard, observe, trackUnscoped bool, mode unscopedRelaxMode) bool {
	if mock.Name == "" {
		// The observer is told of no unnamed mock.
		return false
	}
	return m.consumeValueAtOpt(mock, true, restoreDoorStartup, g, observe, mode, func(mk models.Mock, piiRelaxed bool, piiTest string) bool {
		return m.deleteStartupTierWithTrack(mk, trackUnscoped, piiRelaxed, piiTest)
	})
}

// deleteStartupTier takes mock out of the startup tier, and reports whether
// it was consumed.
func (m *MockManager) deleteStartupTier(mock models.Mock) bool {
	return m.deleteStartupTierWithTrack(mock, m.isOutsideTestUnscoped(false), false, "")
}

func (m *MockManager) deleteStartupTierWithTrack(mock models.Mock, trackUnscoped, piiRelaxed bool, piiTest string) bool {
	if m.stalePooled(&mock) {
		return false
	}
	// Session read-through mocks are reusable across tests on a cold replay
	// pod: record usage (Updated, ReadThrough=true) without deleting them from
	// m.readThrough. observe=false because consumeValueAt already calls observeServed.
	if m.isReadThroughMock(&mock) {
		m.recordReadThroughHit(&mock, false, piiRelaxed, piiTest)
		return true
	}
	m.treesMu.RLock()
	tree := m.startup
	m.treesMu.RUnlock()
	if !m.deleteStartupMockFromRelaxed(tree, mock, piiRelaxed, piiTest) {
		return false
	}
	m.recordUnscopedSpent(&mock, trackUnscoped)
	return true
}

// stalePooled reports whether mk was pooled for an earlier test set
// (TestModeInfo.StagedSet): a consume door refuses it before it touches a
// tree, since a door that matches by name would take this set's same-named
// mock for it.
func (m *MockManager) stalePooled(mk *models.Mock) bool {
	g := mk.TestModeInfo.StagedSet
	return g != 0 && g != m.setGen.Load()
}

// stalePooledRead is stalePooled. read, when not nil, runs once the check
// read the set generation, as it returns: keepOwned's test hook at the point
// the claim's set is decided.
func (m *MockManager) stalePooledRead(mk *models.Mock, read func()) bool {
	if read != nil {
		defer read()
	}
	return m.stalePooled(mk)
}

// deleteStartupMockFrom is deleteStartupMock on tree, the startup tier the
// caller read: a consume that read it before a staging replaced it consumes
// from it, and is judged by it (TreeDb.bootBuilt, the generation of the mock
// it holds).
func (m *MockManager) deleteStartupMockFrom(tree *TreeDb, mock models.Mock) bool {
	return m.deleteStartupMockFromRelaxed(tree, mock, false, "")
}

func (m *MockManager) deleteStartupMockFromRelaxed(tree *TreeDb, mock models.Mock, piiRelaxed bool, piiTest string) bool {
	if tree == nil {
		return false
	}

	// The startup tree is keyed off a tier-local TestModeInfo copy whose
	// ID was stamped at insert time and may not match the live mock's
	// .ID (which the session tier's build stamps too). We can't
	// look up by mock.TestModeInfo directly. Iterate the tree with key
	// access to find the entry whose value matches by name, then delete
	// via the actual stored key.
	tree.mu.Lock()
	defer tree.mu.Unlock()
	it := tree.rbt.Iterator()
	for it.Next() {
		mk, ok := it.Value().(*models.Mock)
		if !ok || mk == nil || mk.Name != mock.Name {
			continue
		}
		key := it.Key()
		tree.rbt.Remove(key)
		tree.hasDeletes = true
		tree.delGen++
		tree.byNameRemoveLocked(mk)
		if info, ok := key.(models.TestModeInfo); ok {
			delete(tree.idIndex, info.ID)
		}
		// Record the consume. Every sibling door flags, and without it a
		// startup consume is invisible to the run's consumed set — so
		// upsertActualTestMockMapping, FailureInfo.MatchedCalls and the
		// resend guard all miss it, and resetResendUnsafe will re-send a
		// request that already burned a mock.
		//
		// Usage is Updated, NOT Deleted, and that distinction is load-bearing:
		// filterOutDeleted prunes only on Deleted, and it is applied to the
		// filtered slice the startup tier is REBUILT from. Flagging Deleted
		// here would drop the boot mock permanently and break a driver
		// reconnect that legitimately replays the bootstrap chain.
		//
		// A carry-over mock (models.IsCarryOver: a registered kind's, or a
		// StagingRelease need's) is consumed once, wherever it is served
		// from: a publish, or a message the app received, happens once, and
		// the startup tier holds one only because it was recorded before the
		// first test or loaded for the app's startup ahead of its window. It
		// is Deleted, so the next load filters it out once the replay drained
		// it, and CarryOver, so the replay does not re-arm it: consumed before
		// the first test it is mapped to the startup section, later by its
		// own window. One the app consumed as it started is consumed once:
		// another consume of it (a copy a staging filed before the replay
		// drained the first) is refused, and every later staging leaves it
		// out (bootTaken).
		usage, carried := models.Updated, m.consumedOutOfWindow(*mk)
		if isBootSingleConsume(mk) || (mk.HasSpilledResponse() && models.IsMessageDelivery(&mock)) {
			usage, carried = models.Deleted, true
			if tree.bootBuilt && !m.exact.fired.Load() {
				if !m.takeBootOnce(mk) {
					return false
				}
			} else if m.bootConsumed(mk) {
				return false
			}
			m.startupDeleted.Store(true)
		} else if info, ok := key.(models.TestModeInfo); ok {
			m.startupRestorableMu.Lock()
			m.startupRestorable = append(m.startupRestorable, startupRemovedEntry{tree: tree, key: info, mock: mk})
			m.startupRestorableMu.Unlock()
		}
		if err := m.flagMockAsUsed(models.MockState{
			Name:                  mk.Name,
			Kind:                  mk.Kind,
			Usage:                 usage,
			IsFiltered:            mk.TestModeInfo.IsFiltered,
			SortOrder:             mk.TestModeInfo.SortOrder,
			Type:                  mk.Spec.Metadata["type"],
			DataPlane:             dataPlaneTyped(mk),
			Lifetime:              mk.TestModeInfo.Lifetime,
			ReqTimestampMock:      models.FormatMockTimestamp(mk.Spec.ReqTimestampMock),
			ResTimestampMock:      models.FormatMockTimestamp(mk.Spec.ResTimestampMock),
			AnswerPlaced:          models.IsAnswerPlaced(mk),
			ReqBodyNoise:          learnedNoiseOf(mk.Spec, mock.Spec),
			AutoLearnedNoise:      learnedAutoLearnedNoiseOf(mk.Spec, mock.Spec),
			Variables:             variablesOf(mock.Spec),
			Clocks:                clocksOf(mock.Spec),
			Binds:                 bindsOf(mock.Spec),
			LearnedAfterEnd:       m.learnedAfterEnd(m.servedAs(mk), &mock),
			PIIMaskedRelaxed:      piiRelaxed,
			PIIMaskedRelaxedTests: piiRelaxedTestsOf(piiTest),
			// A registered kind's startup-band mock first consumed after a
			// test fired (a startup push to a consumer created lazily, or
			// held back by its permits) is consumed outside its own window,
			// as a late push through MarkMockAsUsed is: the replay keeps it
			// whatever the running test's verdict and maps it to the
			// startup section.
			CarryOver: carried,
		}, mk.TestModeInfo.StagedSet); err != nil {
			if errors.Is(err, errPreviousSet) {
				return false
			}
			m.logger.Error("failed to flag startup mock as used", zap.Error(err))
		}
		// Bump the global revision so any cached snapshot held by a
		// matcher consumer rebuilds on next access.
		m.bumpRevisionAll()
		return true
	}
	return false
}

// SeedStartupCutoff sets the startup-init cutoff from the set's earliest
// RECORDED test, before any test of that set has run.
//
// The cutoff decides whether a mock was recorded before this set's tests began.
// Derived from the first EXECUTED window it gets that wrong whenever the first
// executed test is not the earliest recorded one — a --test-sets selection, an
// ignored test, or the streaming deferral all do that. The cutoff then lands
// late, and mocks belonging to a test that is NOT being run fall before it, get
// classified as startup-init, and are served as bootstrap traffic.
//
// The manager cannot derive this itself: the mocks it is staged with include
// the bootstrap ones, so their minimum timestamp cannot separate "recorded
// before the tests began" from "recorded during the earliest test". The caller
// supplies it — the replayer already loads test cases sorted by request
// timestamp, so it is testCases[0]'s request time.
//
// Seeds only when nothing has been recorded for this set yet, and never marks a
// test as fired: routing must still read "nothing has fired" until a real
// window arrives. A later real window that turns out to be earlier still lowers
// the cutoff through the running minimum in SetMocksWithWindow.
func (m *MockManager) SeedStartupCutoff(start time.Time) {
	if start.IsZero() || start.Equal(models.BaseTime) {
		return
	}
	m.swapMu.Lock()
	defer m.swapMu.Unlock()
	if m.boundaryPending {
		// This set has not been staged yet, so firstWindowStart still describes
		// the PREVIOUS set and comparing against it is meaningless. Park the
		// value; staging installs it.
		//
		// Unconditionally, NOT as a running minimum: the reset clears the park,
		// so anything already here belongs to this same set, and a minimum
		// would be backwards anyway — later sets always seed later, so an
		// earlier value would win every comparison.
		m.cutoffSeeded = start
		return
	}
	// Already staged: apply directly, keeping the running-minimum semantics.
	// Parking it here instead would strand the value until the NEXT boundary,
	// where it would install a cutoff belonging to the wrong set.
	if m.firstWindowStart.IsZero() || start.Before(m.firstWindowStart) {
		m.setFirstWindowStartLocked(start)
	}
}

// StartupCutoff returns the staged test set's first-recorded-test cutoff
// timestamp (zero when no test window or startup cutoff has been seeded).
// Implements integrations.StartupCutoffProvider lock-free so exact views can
// consult it under any lock ordering.
func (m *MockManager) StartupCutoff() time.Time {
	var first time.Time
	if p := m.firstWindowStartAtomic.Load(); p != nil {
		first = *p
	}
	if tw := m.testWindows.Load(); tw.Len() > 0 {
		if s := tw.Window(0).Start; first.IsZero() || s.Before(first) {
			first = s
		}
	}
	return first
}

// noteBootEpochsLocked records positive recorded boot epochs and their
// earliest request timestamps across staged slices in place under the leaf
// bootEpochStore lock (zero cloning, O(1) per mock). Caller must hold m.swapMu.
func (m *MockManager) noteBootEpochsLocked(slices ...[]*models.Mock) {
	locked := false
	for _, list := range slices {
		for _, mk := range list {
			ep := models.BootEpochOf(mk)
			if ep <= 0 {
				continue
			}
			wks, _, _ := integrations.ExtractWindowKeys(mk)
			if !locked {
				m.bootEpochs.mu.Lock()
				if m.bootEpochs.idx == nil {
					m.bootEpochs.idx = &bootEpochIndex{}
				}
				locked = true
			}
			m.bootEpochs.idx.add(ep, mk.Spec.ReqTimestampMock, mk.Kind, wks)
		}
	}
	if locked {
		m.bootEpochs.hasAny.Store(true)
		m.bootEpochs.mu.Unlock()
	}
}

// MaxStartupBootEpoch returns the highest positive recorded boot epoch
// observed in the staged test set's in-memory pools (monotonic within a set
// until the next set boundary) and active off-heap UnfilteredWindow whose
// earliest request timestamp precedes cutoff (or across all timestamps when
// cutoff is zero), scoped to kind and keys when keys are provided.
// Implements integrations.StartupBootEpochProvider (lock-free on single-boot
// sets; leaf RLock on multi-boot sets).
func (m *MockManager) MaxStartupBootEpoch(cutoff time.Time, kind models.Kind, keys ...string) int {
	if m == nil {
		return 0
	}
	maxEp := m.bootEpochs.maxBefore(cutoff, kind, keys...)
	if uw := m.activeUnfilteredWindow(); uw != nil {
		if ep := uw.MaxStartupBootEpoch(cutoff, kind, keys...); ep > maxEp {
			maxEp = ep
		}
	}
	if pw := m.activeExactPoolWindow(); pw != nil {
		if ep := pw.MaxStartupBootEpoch(cutoff, kind, keys...); ep > maxEp {
			maxEp = ep
		}
	}
	return maxEp
}

// SeedRecordedWindows installs the recorded [request, response] window of every
// test of the set being staged (MockFilterParams.RecordedWindows), the
// unselected and ignored ones included.
//
// It follows SeedStartupCutoff's rules, for the same reason: the replayer sends
// it in the staging call, before SetMocksWithWindow, so at a set boundary the
// value is parked and the staging call installs it together with the new trees.
// Seeded mid-set (no boundary pending) it applies at once. An empty ws is
// ignored.
//
// Consumers read it through RecordedWindows, to release traffic that the test
// windows do not pace by themselves at the recorded window it belongs to.
//
// It is kept only while a kind has registered a carry-over predicate or a
// StagingRelease need (models.CarryOverRegistered): every reader is the
// carry-over tier or the parser of a kind that paces by the windows, and such
// a kind registers one.
// With none registered the schedule (about 92 bytes a test, for the whole set)
// would be read by nobody, so it is not built, the staging call's windows are
// garbage once the call returns, and no schedule is left installed or parked.
func (m *MockManager) SeedRecordedWindows(ws []models.TestWindow) {
	// The learn step tells the pool's mocks from a test's by them, whatever
	// the release rule does with them (InRecordedTestWindow): parked at a
	// set boundary until the set's staging call, applied at once mid-set. A
	// set with none: the learn step knows none, not the previous set's.
	var tw *models.WindowSchedule
	if len(ws) > 0 {
		tw = models.NewWindowSchedule(ws)
	}
	m.swapMu.Lock()
	midSet := !m.boundaryPending
	if m.boundaryPending {
		m.testWindowsSeeded = tw
	} else {
		m.testWindows.Store(tw)
	}
	m.swapMu.Unlock()
	if midSet {
		m.invalidateColdCacheIndex(false)
	}
	if len(ws) == 0 {
		return
	}
	if !models.CarryOverRegistered() {
		m.swapMu.Lock()
		m.windowsSeeded = nil
		if !m.boundaryPending {
			m.recordedWindows.Store(nil)
		}
		m.swapMu.Unlock()
		if m.logger != nil {
			m.logger.Debug("recorded test windows not kept: no kind registered a carry-over predicate or a StagingRelease need",
				zap.Int("windows", len(ws)))
		}
		return
	}
	s := models.NewWindowSchedule(ws)
	m.swapMu.Lock()
	defer m.swapMu.Unlock()
	if m.boundaryPending {
		m.windowsSeeded = s
		return
	}
	m.recordedWindows.Store(s)
}

// SeedBackgroundRecordings installs the set's background recordings
// (models.MockFilterParams.BackgroundMocks, as the agent resolves them), by
// kind, in recorded order: at once, or at a set boundary when that set's
// staging call installs its trees (see testWindows). Read-only: never served,
// never consumed. nil or empty installs none.
func (m *MockManager) SeedBackgroundRecordings(recs []models.BackgroundRecording) {
	m.SeedBackgroundRecordingsWithStartupOwned(recs, nil)
}

// SeedBackgroundRecordingsWithStartupOwned atomically installs the set's
// background recordings together with additional plain startup: recording
// names whose decoded bodies stayed off-heap on ExactPoolWindow (so
// exactView.startupOwned stays byte-identical in open tests with no torn
// window for concurrent readers).
func (m *MockManager) SeedBackgroundRecordingsWithStartupOwned(recs []models.BackgroundRecording, extraStartup []string) {
	var byKind map[models.Kind][]models.BackgroundRecording
	if len(recs) > 0 {
		byKind = map[models.Kind][]models.BackgroundRecording{}
		for _, r := range recs {
			if r.Mock != nil {
				byKind[r.Mock.Kind] = append(byKind[r.Mock.Kind], r)
			}
		}
		for _, list := range byKind {
			slices.SortStableFunc(list, func(a, b models.BackgroundRecording) int {
				return a.Mock.Spec.ReqTimestampMock.Compare(b.Mock.Spec.ReqTimestampMock)
			})
		}
	}
	var extra map[string]bool
	if len(extraStartup) > 0 {
		extra = make(map[string]bool, len(extraStartup))
		for _, n := range extraStartup {
			if n != "" {
				extra[n] = true
			}
		}
		if len(extra) == 0 {
			extra = nil
		}
	}
	m.swapMu.Lock()
	defer m.swapMu.Unlock()
	if m.boundaryPending {
		m.backgroundSeeded = byKind
		m.startupOwnedSeeded = extra
		return
	}
	m.installBackgroundLocked(byKind, extra, m.stagingEpoch.Load())
}

// SetExplicitWorkerStartupMocks records the mock names explicitly listed in
// Mapping.Worker and Mapping.Startup for the current test set (at once, or
// parked at a set boundary until staging commits). Passing nil or empty clears
// the set. Never populated from derived outside-window mocks or unnamed
// lifetime-less session mocks.
func (m *MockManager) SetExplicitWorkerStartupMocks(names []string) {
	var set *map[string]struct{}
	if len(names) > 0 {
		s := make(map[string]struct{}, len(names))
		for _, n := range names {
			if n != "" {
				s[n] = struct{}{}
			}
		}
		if len(s) > 0 {
			set = &s
		}
	}
	m.swapMu.Lock()
	defer m.swapMu.Unlock()
	if m.boundaryPending {
		m.explicitWorkerStartupSeeded = set
		return
	}
	m.explicitWorkerStartup.Store(set)
}

// IsExplicitWorkerOrStartup implements integrations.Pass1AbsentTolerator.
func (m *MockManager) IsExplicitWorkerOrStartup(name string) bool {
	if name == "" {
		return false
	}
	s := m.explicitWorkerStartup.Load()
	if s == nil {
		return false
	}
	_, ok := (*s)[name]
	return ok
}

// backgroundInstall is one install of a set's background recordings by kind
// (byKind, nil: none), in force from the staging epoch from on, and the
// install it replaced (prev, which keeps none before it).
type backgroundInstall struct {
	from   uint64
	byKind map[models.Kind][]models.BackgroundRecording
	prev   *backgroundInstall
	// startup names the install's plain startup: recordings
	// (models.BackgroundRecording.Startup).
	startup map[string]bool
}

// installBackgroundLocked installs byKind as the background recordings in
// force from the staging epoch from on, keeping the install it replaces
// for the calls marked before from; one made within the epoch the install
// in force took effect at replaces it there (a call marked in that epoch
// reads the latest, as it did before). Holding swapMu.
func (m *MockManager) installBackgroundLocked(byKind map[models.Kind][]models.BackgroundRecording, extraStartup map[string]bool, from uint64) {
	in := &backgroundInstall{from: from, byKind: byKind}
	for _, list := range byKind {
		for _, r := range list {
			if r.Startup && r.Mock != nil {
				if in.startup == nil {
					in.startup = map[string]bool{}
				}
				in.startup[r.Mock.Name] = true
			}
		}
	}
	if len(extraStartup) > 0 {
		if in.startup == nil {
			in.startup = make(map[string]bool, len(extraStartup))
		}
		for n := range extraStartup {
			if n != "" {
				in.startup[n] = true
			}
		}
	}
	if cur := m.background.Load(); cur != nil {
		if cur.from < from {
			in.prev = &backgroundInstall{from: cur.from, byKind: cur.byKind, startup: cur.startup}
		} else if cur.prev != nil {
			in.prev = cur.prev
		}
	}
	m.background.Store(in)
	m.appStartBgIdx.Store(nil)
}

func filterBackgroundAtAppStart(v *exactView, recs []models.BackgroundRecording) []models.BackgroundRecording {
	if v == nil || !v.atAppStart || v.startSchedule.Len() == 0 || len(recs) == 0 {
		return recs
	}
	var filtered []models.BackgroundRecording
	for i, rec := range recs {
		if rec.Mock != nil && !v.isReusableWorkerMock(rec.Mock) && v.isLaterPauseAtAppStart(rec.Mock) {
			if filtered == nil {
				filtered = append(make([]models.BackgroundRecording, 0, len(recs)-1), recs[:i]...)
			}
			continue
		}
		if filtered != nil {
			filtered = append(filtered, rec)
		}
	}
	if filtered != nil {
		return filtered
	}
	return recs
}

func (m *MockManager) backgroundRecordingsInView(v *exactView, kind models.Kind) []models.BackgroundRecording {
	return filterBackgroundAtAppStart(v, m.background.Load().of(kind))
}

// BackgroundRecordings returns the current set's background recordings of
// kind (integrations.BackgroundRecordingReader), in recorded order, whatever
// the open view shows; nil when the set has none. The slice and its mocks
// are shared: a caller reads them and changes nothing.
func (m *MockManager) BackgroundRecordings(kind models.Kind) []models.BackgroundRecording {
	return m.backgroundRecordingsInView(m.activeReadView(), kind)
}

func (m *MockManager) backgroundRecordingsIn(v *exactView, call integrations.CallRound, kind models.Kind) []models.BackgroundRecording {
	in := m.background.Load()
	if !call.Read() {
		return filterBackgroundAtAppStart(v, in.of(kind))
	}
	in = in.at(call.Epoch())
	if call.InTest() && provenswitch.ExactMatching() && in != nil && len(in.startup) > 0 {
		return in.ofLeavingOut(kind, in.startup)
	}
	recs := in.of(kind)
	if !call.InTest() {
		return filterBackgroundAtAppStart(v, recs)
	}
	return recs
}

// BackgroundRecordingsIn returns the background recordings of kind of the
// set in force in the staging epoch call was marked in
// (integrations.RoundBackgroundReader): the current set's, or the set's
// before it for a call marked before the current set's install, which the
// replay can stage before keploy decides the call. nil for a call marked
// before both (it is read as no background call, and counts), and the
// current set's for the zero CallRound.
//
// Under the proven switch, for a call read in a test's view
// (CallRound.InTest), it leaves out the set's plain startup: recordings
// (models.BackgroundRecording.Startup): such a call is the test's own, and
// its miss counts against the test (testOwnsStartupAt).
func (m *MockManager) BackgroundRecordingsIn(call integrations.CallRound, kind models.Kind) []models.BackgroundRecording {
	return m.backgroundRecordingsIn(m.activeReadView(), call, kind)
}

func (m *MockManager) streamBackgroundRecordingsForKeysIn(v *exactView, ctx context.Context, call integrations.CallRound, kind models.Kind, keys []string, chunkSize int, visit func([]models.BackgroundRecording) bool) {
	if !ExactPoolKeyPagedKind(kind) || visit == nil || (ctx != nil && ctx.Err() != nil) {
		return
	}
	pw := m.activeExactPoolWindow()
	if !pw.isActiveFor(m) {
		return
	}
	in := m.background.Load()
	if call.Read() && in != nil && call.Epoch() < in.from {
		return
	}
	hideStartup := call.Read() && call.InTest() && provenswitch.ExactMatching() && in != nil && len(in.startup) > 0
	outVisit := visit
	if (!call.Read() || !call.InTest()) && v != nil && v.atAppStart && v.startSchedule.Len() > 0 {
		outVisit = func(chunk []models.BackgroundRecording) bool {
			filtered := filterBackgroundAtAppStart(v, chunk)
			if len(filtered) == 0 {
				return true
			}
			return visit(filtered)
		}
	}
	explicitSet := m.explicitWorkerStartup.Load()
	if explicitSet == nil || len(*explicitSet) == 0 {
		return
	}
	var startup map[string]bool
	if in != nil {
		startup = in.startup
	}
	pw.streamBackgroundRecordingsByKeysWithExplicit(ctx, kind, keys, chunkSize, explicitSet, hideStartup, startup, outVisit)
}

// StreamBackgroundRecordingsForKeysIn implements
// integrations.RoundKeyedBackgroundReader: when ExactPoolWindow is active for
// the call's set epoch and kind is key-paged, it streams matching off-heap
// background recordings in bounded chunks (filtered to explicit worker/startup
// names and respecting plain startup: ownership under the proven switch).
func (m *MockManager) StreamBackgroundRecordingsForKeysIn(ctx context.Context, call integrations.CallRound, kind models.Kind, keys []string, chunkSize int, visit func([]models.BackgroundRecording) bool) {
	m.streamBackgroundRecordingsForKeysIn(m.activeReadView(), ctx, call, kind, keys, chunkSize, visit)
}

var _ integrations.RoundKeyedBackgroundReader = (*MockManager)(nil)

// at is the install in force in the staging epoch epoch: in, or the first of
// the installs it replaced that took effect at or before epoch. nil for an
// epoch before them all.
func (in *backgroundInstall) at(epoch uint64) *backgroundInstall {
	for ; in != nil; in = in.prev {
		if in.from <= epoch {
			return in
		}
	}
	return nil
}

// ofLeavingOut is of(kind) without the recordings out names.
func (in *backgroundInstall) ofLeavingOut(kind models.Kind, out map[string]bool) []models.BackgroundRecording {
	var keep []models.BackgroundRecording
	for _, r := range in.of(kind) {
		if r.Mock != nil && out[r.Mock.Name] {
			continue
		}
		keep = append(keep, r)
	}
	return keep
}

// testOwnsStartupAt reports whether name, a recording of the background in
// force in the staging epoch epoch (backgroundInstall.at), is one a test's
// call identical to it is the test's own call in: one of a keploy mock
// replay's or keploy test's set's plain startup: recordings
// (models.BackgroundRecording.Startup), made before the first test and
// covered by no declared rule (keploy.yaml sessionCalls, a startup: true
// rule). The agent marks them under the proven switch alone
// (models.MockFilterParams.StartupMocks). Recordings' names restart in each
// set, so it reads the install of the epoch the asking view was installed
// in (exactView.startupOwned), never the latest: a call of one set is never
// judged by the next set's marks. Such a recording is not shown to a call
// read in a test's window (exactView.sharesRestTo), is no background of
// one (BackgroundRecordingsIn, exactView.isBackgroundRecordingTo), and such
// a call identical to it after it answered outside every test is the
// test's miss, saying how to declare it (findAnsweredEarlierIn:
// models.RepeatNote.OutsideTests). A learned background recording (worker:)
// or a declared one stays the background's in a test's window too.
func (m *MockManager) testOwnsStartupAt(epoch uint64, name string) bool {
	in := m.background.Load().at(epoch)
	return in != nil && in.startup[name]
}

// OwnsStartup implements integrations.StartupOwner: name is one of the plain
// startup: recordings of the set call was marked in (testOwnsStartupAt), and
// call was read in a test's window.
func (m *MockManager) OwnsStartup(call integrations.CallRound, name string) bool {
	return call.Read() && call.InTest() && m.testOwnsStartupAt(call.Epoch(), name)
}

var _ integrations.StartupOwner = (*MockManager)(nil)

func (in *backgroundInstall) of(kind models.Kind) []models.BackgroundRecording {
	if in == nil {
		return nil
	}
	return in.byKind[kind]
}

var (
	_ integrations.BackgroundRecordingReader = (*MockManager)(nil)
	_ integrations.RoundBackgroundReader     = (*MockManager)(nil)
)

// RecordedWindows returns the current set's recorded test windows, or nil when
// the replayer sent none (mock replay, an older CLI, SetFilteredMocks-only
// callers) or no kind registered a carry-over predicate: consumers then treat
// everything as released, as before. The returned schedule is immutable.
func (m *MockManager) RecordedWindows() *models.WindowSchedule {
	// Under exact serving what the view shows is due: a test's push is its
	// own mocks, served while it is open, and the pool's is served between
	// tests. No recorded window paces it (CurrentTestWindow is zero).
	if m.exactView() != nil {
		return nil
	}
	return m.recordedWindows.Load()
}

// WindowChanged returns a channel that is closed at the next change of the
// published test window — every SetMocksWithWindow (per-test and staging) and
// SetCurrentTestWindow — once the new trees and window are visible, and at
// Close. Each change hands out a fresh channel.
//
// Take the channel BEFORE reading the state it guards, or a change that lands
// between the read and the wait is missed:
//
//	for {
//		ch := db.WindowChanged()
//		start, _ := db.CurrentTestWindow()
//		serveWhatIsDue(start, db.StagingEpoch())
//		select {
//		case <-ch:
//		case <-connDone:
//			return
//		}
//	}
func (m *MockManager) WindowChanged() <-chan struct{} {
	m.sigMu.Lock()
	defer m.sigMu.Unlock()
	return m.windowSig
}

// StagingEpoch identifies the current staging snapshot. It changes at every
// staging call (SetMocksWithWindow with models.BaseTime): a new test set, or the
// same set staged again for a replacement agent; and at every SetScopeMocks,
// which re-stages the pool as a test of keploy mock replay begins or ends. Anything a consumer derived
// from a staging snapshot — a per-set delivery queue — must be rebuilt when it
// changes. Zero until the first staging call.
func (m *MockManager) StagingEpoch() uint64 {
	if m == nil || m.closed.Load() {
		return 0
	}
	return m.stagingEpoch.Load()
}

// RecordedSetGen returns the set-change counter (integrations.RecordedSetGenReader).
// Unlike StagingEpoch, it does not advance on keploy mock replay per-test scope
// open/close transitions. Returns 0 when nil or closed.
func (m *MockManager) RecordedSetGen() uint64 {
	if m == nil || m.closed.Load() {
		return 0
	}
	if g := m.sharedRecordedSetGen.Load(); g != nil {
		return g.Load()
	}
	return m.recordedSetGen.Load()
}

func (m *MockManager) bumpRecordedSetGen() {
	if m.sharedRecordedSetGen.Load() != nil {
		return
	}
	m.recordedSetGen.Add(1)
}

// WindowRewinds counts the test-window changes, over the manager's life, that
// start a pass over the set again (integrations.WindowRewindCounter): a window
// whose start went back to before the start set before it in the same staging
// (a retry cycle, or the deferred streaming tests, going back to an earlier
// recorded window), and the first window set after the set's consumed history
// was rewound for a retry cycle (SeedConsumedRewinds), at whatever start, the
// same one included. Every SetMocksWithWindow, SetMocksWithWindowThreeTier,
// OpenTestWithWindow and SetCurrentTestWindow that sets a non-zero start is
// compared, and counts one at most; a staging call (models.BaseTime) starts
// the comparison over. A window set again at the same start with no rewind of
// the history (a test's window loaded again within the pass) is not counted.
// The count never goes down, and it moves under windowMu with the window it
// compares, in the same staging step as the trees, before WindowChanged's
// channel closes. It is returned with start, the window start set with it,
// read under the same windowMu hold, so the pair never mixes two window
// changes; start is what CurrentTestWindow reads: zero under exact serving.
// GetPerTestMocksWithRewinds reads the pair with the per-test tier.
func (m *MockManager) WindowRewinds() (uint64, time.Time) {
	exact := m.exactView() != nil
	m.windowMu.RLock()
	defer m.windowMu.RUnlock()
	if exact {
		return m.rewinds, time.Time{}
	}
	return m.rewinds, m.windowStart
}

// SeedConsumedRewinds hands the manager the count of retry cycles the consumed
// history of the set being served was rewound for
// (models.MockFilterParams.ConsumedRewinds), before the call that carries it
// sets its window or serves its test: the next window set counts a change of
// it as a rewind (WindowRewinds), and a count above the highest one handed
// since the last staging, or before it (the count the staging carries), starts
// a new pass over the set (startPassLocked), as a retry cycle runs the set's
// test cases again. The two locks are taken one after the other, never one
// inside the other.
func (m *MockManager) SeedConsumedRewinds(n uint64) {
	m.windowMu.Lock()
	changed := n != m.consumedRewinds
	m.consumedRewinds = n
	m.windowMu.Unlock()
	if changed {
		m.clearWindowReclaim()
	}
	m.lockRound()
	defer m.exact.round.mu.Unlock()
	r := &m.exact.round
	r.seededRewinds = n
	if n > r.passRewinds {
		r.passRewinds = n
		m.startPassLocked()
	}
}

// noteWindowStartLocked counts start, the window start being set, when it
// went back or the consumed history was rewound since the last window set
// (WindowRewinds). Caller holds windowMu for write.
func (m *MockManager) noteWindowStartLocked(start time.Time) {
	if start.IsZero() {
		return
	}
	// Neither counts while rewindFrom is zero: the set's first window, after
	// its staging, starts its first pass.
	wentBack := start.Before(m.rewindFrom)
	replayed := !m.rewindFrom.IsZero() && m.consumedRewinds != m.consumedRewindsAt
	if wentBack || replayed {
		m.rewinds++
	}
	m.rewindFrom = start
	m.consumedRewindsAt = m.consumedRewinds
}

// signalWindowChange wakes every WindowChanged waiter and arms a fresh channel,
// then writes the startup phase's line if the staging it follows ended it.
func (m *MockManager) signalWindowChange() {
	m.sigMu.Lock()
	old := m.windowSig
	m.windowSig = make(chan struct{})
	m.sigMu.Unlock()
	close(old)
	m.writeStartupSummary()
}

// setEndFiler is one AtSetEnd registration.
type setEndFiler struct {
	id   uint64
	kind models.Kind
	file func(context.Context)
}

// setEndFilingBeat is how often a read of a set's end says, of a
// registration it runs (FileAtSetEnd), that it has not returned yet
// (watchSetEndFiling). A run files misses in-band and returns at once, or
// once the read's context is done: a run still going after a beat holds the
// read, and nothing else would say which parser does.
var setEndFilingBeat = 5 * time.Second

// newSetEndFilingTicker makes a watch's ticker (watchSetEndFiling), at the
// beat: a test ticks it by hand.
var newSetEndFilingTicker = time.NewTicker

var _ integrations.SetEndFiler = (*MockManager)(nil)

// SetReadsSetEnds says whether the replay session's client reads each of
// its test sets' end with a set's end read (models.OutgoingOptions
// .ReadsSetEnds). Proxy.Mock sets it on the run's manager alone, at each
// session; a registration AtSetEnd took in an earlier session stays.
func (m *MockManager) SetReadsSetEnds(reads bool) {
	m.readsSetEnds.Store(reads)
}

// AtSetEnd implements integrations.SetEndFiler: file runs at each read of a
// test set's end (FileAtSetEnd) until cancel. It registers nothing and says
// !ok where no read of a set's end will run it: on a test worker's manager,
// which no such read asks; in a session whose client makes no such read
// (SetReadsSetEnds); on a closed manager; and for a nil file. It takes none
// with an empty kind either: the log names the parser by it.
func (m *MockManager) AtSetEnd(kind models.Kind, file func(ctx context.Context)) (cancel func(), ok bool) {
	if file == nil || kind == "" || m.notAtSetEnd.Load() || !m.readsSetEnds.Load() || m.IsClosed() {
		return func() {}, false
	}
	m.setEndMu.Lock()
	defer m.setEndMu.Unlock()
	m.setEndNext++
	id := m.setEndNext
	m.setEndFilers = append(m.setEndFilers, setEndFiler{id: id, kind: kind, file: file})
	return func() {
		m.setEndMu.Lock()
		defer m.setEndMu.Unlock()
		m.setEndFilers = slices.DeleteFunc(m.setEndFilers, func(f setEndFiler) bool { return f.id == id })
	}, true
}

// FileAtSetEnd runs, once each and in the order they were made, the
// registrations AtSetEnd held when it began, and returns once all have
// returned: each has filed the misses of the calls its connection holds for
// a test of the set, so a read of the misses made after it takes them. It
// runs them with setEndMu released, so a registration may file in-band and
// cancel itself or another. One cancelled before this read reaches it is
// not run by it; one made while they run is not run by this read. Each is
// handed ctx, the read's, and stops waiting once it is done. Nothing here
// makes one return: while one runs, a warning at each beat it has not
// returned through names its parser (watchSetEndFiling).
//
// The error says the read cannot take every such miss: a registration
// panicked (recovered here, so the others still run and the read says why,
// naming its parser, not a dropped connection), or ctx was done by the time
// those it ran returned, and one may have returned before it filed. With
// none run, nothing is left unfiled: nil.
func (m *MockManager) FileAtSetEnd(ctx context.Context) error {
	m.setEndMu.Lock()
	filers := slices.Clone(m.setEndFilers)
	m.setEndMu.Unlock()
	var panicked []string
	ran := false
	for _, f := range filers {
		if !m.setEndRegistered(f.id) {
			continue
		}
		ran = true
		if p := m.runSetEndFiler(ctx, f); p != nil {
			panicked = append(panicked, fmt.Sprintf("%s: %v", f.kind, p))
		}
	}
	if len(panicked) > 0 {
		return fmt.Errorf("a parser panicked filing the calls it holds for a test of the set: %s", strings.Join(panicked, "; "))
	}
	if !ran {
		return nil
	}
	return ctx.Err()
}

// runSetEndFiler runs one registration, recovering its panic: what it
// panicked with, or nil.
func (m *MockManager) runSetEndFiler(ctx context.Context, f setEndFiler) (panicked any) {
	defer m.watchSetEndFiling(ctx, f.kind)()
	defer func() {
		if p := recover(); p != nil {
			m.logger.Error("a parser panicked filing, at the test set's end read, the calls it holds for a test of the set; the read is not judged",
				zap.String("kind", string(f.kind)), zap.Any("panic", p), zap.Stack("stack"))
			panicked = p
		}
	}()
	f.file(ctx)
	return nil
}

// watchSetEndFiling warns, at each beat (setEndFilingBeat) until the
// returned stop is called, that kind's registration has not returned: how
// many beats it has run through, and whether the read's context is done by
// then (a parser that ignores it holds the read on). It is a count of beats,
// not a verdict: it changes nothing of the read, which waits as it would
// without it. stop returns once the watch has ended, so no warning follows
// it.
func (m *MockManager) watchSetEndFiling(ctx context.Context, kind models.Kind) (stop func()) {
	done := make(chan struct{})
	ended := make(chan struct{})
	beat := setEndFilingBeat
	ticker := newSetEndFilingTicker(beat)
	go func() {
		defer close(ended)
		defer ticker.Stop()
		for beats := 1; ; beats++ {
			select {
			case <-done:
				return
			case <-ticker.C:
			}
			m.logger.Warn(fmt.Sprintf("set-end filing for %s has not returned after %s", kind, time.Duration(beats)*beat),
				zap.String("kind", string(kind)), zap.Int("beats", beats), zap.Duration("beat", beat),
				zap.Bool("readContextDone", ctx.Err() != nil))
		}
	}()
	return func() {
		close(done)
		<-ended
	}
}

// setEndRegistered reports whether registration id is not cancelled yet.
func (m *MockManager) setEndRegistered(id uint64) bool {
	m.setEndMu.Lock()
	defer m.setEndMu.Unlock()
	return slices.ContainsFunc(m.setEndFilers, func(f setEndFiler) bool { return f.id == id })
}

// MarkMockAsUsed marks the given mock as used (consumed) without modifying
// its sort order or removing it from any tree. This is intended for parsers
// (e.g. mongo v2) that need to record mock usage without changing mock ordering.
//
// Unification observability: also counts the match against the mock's name
// (see bumpHitCount). For session- and connection-scoped mocks that's the
// reuse telemetry surfaced by SessionMockHitCounts; for per-test mocks it
// stays at 0 or 1 since they're consumed on match so the bump has no
// semantic meaning but is harmless.
func (m *MockManager) MarkMockAsUsed(mock models.Mock) bool {
	return m.markMockAsUsed(mock, nil)
}

// markMockAsUsed is MarkMockAsUsed, settled under exact serving only while
// the store is at g's round when g is set (WithinRound).
func (m *MockManager) markMockAsUsed(mock models.Mock, g *roundGuard) bool {
	return m.markMockAsUsedWithTrack(mock, g, m.isOutsideTestUnscoped(false), relaxModeDefault)
}

func (m *MockManager) markMockAsUsedTracked(mock models.Mock, outside, suiteScoped bool, mode unscopedRelaxMode) bool {
	return m.markMockAsUsedWithTrack(mock, nil, outside && m.isOutsideTestUnscoped(suiteScoped), mode)
}

func (m *MockManager) markMockAsUsedWithTrack(mock models.Mock, g *roundGuard, trackUnscoped bool, mode unscopedRelaxMode) bool {
	if mock.Name == "" {
		// The observer is told of no unnamed mock.
		return false
	}
	// What the tier reads of the staging (learnedAfterEndPrepared), prepared
	// before the door: that takes swapMu, which nothing holding the round
	// lock takes, and the tier may run holding it. Outside a test window
	// (v.test == ""), prepareOutside also seeds the outside state for boot
	// consumption/restoration without building it on in-test reusable calls.
	learnEndedAtEntry := m.exact.learnEnded.Load()
	epochAtEntry := m.stagingEpoch.Load()
	if learnEndedAtEntry && provenswitch.ExactMatching() {
		m.prepareOutside()
	} else if v := m.activeReadView(); v != nil && v.test == "" {
		m.prepareOutside()
	}
	var rolledBackUnscoped bool
	ok := m.consumeValueAtOptEpoch(mock, false, restoreDoorUsage, g, epochAtEntry, true, mode, func(mk models.Mock, piiRelaxed bool, piiTest string) bool {
		return m.markUsedTierWithTrackUnmark(mk, trackUnscoped, learnEndedAtEntry, piiRelaxed, piiTest, &rolledBackUnscoped)
	})
	if rolledBackUnscoped {
		integrations.InvalidateStartHerdMissKind(m, mock.Kind)
	}
	return ok
}

// markUsedTier records mock's use, and reports whether it was consumed. It
// may run holding the round lock (consumeAt). A consume a view settles itself
// never gets here, so a test's own mock, which the staging does not hold, is
// never read against the staging.
func (m *MockManager) markUsedTier(mock models.Mock) bool {
	return m.markUsedTierWithTrack(mock, m.isOutsideTestUnscoped(false), m.exact.learnEnded.Load(), false, "")
}

func (m *MockManager) markUsedTierWithTrack(mock models.Mock, trackUnscoped, learnEndedAtEntry, piiRelaxed bool, piiTest string) bool {
	return m.markUsedTierWithTrackUnmark(mock, trackUnscoped, learnEndedAtEntry, piiRelaxed, piiTest, nil)
}

func (m *MockManager) markUsedTierWithTrackUnmark(mock models.Mock, trackUnscoped, learnEndedAtEntry, piiRelaxed bool, piiTest string, rolledBackUnscoped *bool) bool {
	if mock.Name == "" {
		return false
	}
	if m.stalePooled(&mock) {
		return false
	}
	if !learnEndedAtEntry && provenswitch.ExactMatching() && m.exact.learnEnded.Load() {
		return false
	}
	learned, ok := m.learnedAfterEndPrepared(&mock)
	if !ok {
		return false
	}
	claimUnscoped := false
	if trackUnscoped && m.exactView() == nil &&
		!mock.IsProtocolPhase() && models.IsMessageDelivery(&mock) {
		if m.markUnscopedSpent(mock.Name) {
			return false
		}
		claimUnscoped = true
	}
	m.bumpHitCount(mock.Name, mock.Kind)
	if err := m.flagMockAsUsed(models.MockState{
		Name:             mock.Name,
		Kind:             mock.Kind,
		Usage:            models.Updated,
		IsFiltered:       mock.TestModeInfo.IsFiltered,
		SortOrder:        mock.TestModeInfo.SortOrder,
		Type:             mock.Spec.Metadata["type"],
		DataPlane:        dataPlaneTyped(&mock),
		Lifetime:         mock.TestModeInfo.Lifetime,
		ReqTimestampMock: models.FormatMockTimestamp(mock.Spec.ReqTimestampMock),
		ResTimestampMock: models.FormatMockTimestamp(mock.Spec.ResTimestampMock),
		AnswerPlaced:     models.IsAnswerPlaced(&mock),
		// Carry schema-detected request noise for non-HTTP integrations
		// (e.g. Pulsar) that consume via MarkMockAsUsed rather than the
		// Delete*/Update* paths, so UpdateMocks can persist it back to disk.
		ReqBodyNoise:     reqBodyNoiseOf(mock.Spec),
		AutoLearnedNoise: autoLearnedNoiseOf(mock.Spec),
		// What record's full round learned onto a mock this door keeps (a
		// reusable stateful recording, a scoped worker's held own mock), as
		// the other doors carry it (nil with the switch off).
		Variables: variablesOf(mock.Spec),
		Clocks:    clocksOf(mock.Spec),
		Binds:     bindsOf(mock.Spec),
		// Learning the consume carries beyond what exact serving handed
		// the parser out, once the set's learn step ended.
		LearnedAfterEnd:       learned,
		PIIMaskedRelaxed:      piiRelaxed,
		PIIMaskedRelaxedTests: piiRelaxedTestsOf(piiTest),
		// A registered kind's per-test mock consumed outside the current
		// window (a server push delivered late) belongs to its own window.
		CarryOver: m.consumedOutOfWindow(mock),
	}, mock.TestModeInfo.StagedSet); err != nil {
		if claimUnscoped {
			m.unmarkUnscopedSpent(mock.Name)
			if rolledBackUnscoped != nil {
				*rolledBackUnscoped = true
			}
		}
		if m.logger != nil {
			m.logger.Error("failed to flag mock as used", zap.Error(err))
		}
		return false
	}
	// A per-test recording this door keeps (HTTP's stateful one, kept for
	// its test's repeats) answered a call too (FindAnsweredEarlier), and so
	// did one of the pool's of any other lifetime, which a test's view may
	// hide (noteKeptAnswer).
	if mock.TestModeInfo.Lifetime == models.LifetimePerTest {
		m.noteAnswered(mock)
	} else {
		m.noteKeptAnswer(&mock)
	}
	if trackUnscoped && !claimUnscoped && m.exactView() == nil {
		m.markUnscopedKeptUsed(mock.Name)
	}
	return true
}

// bumpHitCount counts a match against name in the hit index. O(1) when the
// last staging indexed the name — MarkMockAsUsed sits on the match hot path,
// so a tree scan per call would be a measurable CPU cost on large pools. A
// name it did not index is seeded on its first match, if the per-test,
// session or connection pools hold a mock of that name (not the startup
// tier, which every staging indexes).
//
// Race handling: the slow path (hitIdx miss) takes the index write
// lock for the WHOLE discover-and-seed sequence. A concurrent fast-
// path bump during the slow-path tree walk can't double-increment
// because the fast path holds a read lock while the slow path is
// trying to upgrade — one of them wins the mutex-acquisition order
// and the loser sees the already-seeded entry on re-check.
//
// No error on miss — telemetry is best-effort; the caller's primary
// action (match / consume) is orthogonal.
func (m *MockManager) bumpHitCount(name string, kind models.Kind) {
	if name == "" {
		return
	}
	// Honour the Close contract: post-Close mutations are no-ops so a
	// late caller (matcher still draining on the way down, delayed
	// goroutine completion, etc.) doesn't race with teardown by
	// touching hitIdx for a pool the manager has logically released.
	if m.closed.Load() {
		return
	}
	// Fast path: O(1) index lookup under RLock.
	m.hitMu.RLock()
	n, fastHit := m.hitIdx[name]
	m.hitMu.RUnlock()
	if fastHit {
		n.Add(1)
		return
	}

	// Slow path: hold the write lock across the discover-and-seed
	// sequence so a concurrent slow-path caller for the same name
	// re-checks and sees the seeded entry instead of walking the
	// tree again (and double-incrementing).
	m.hitMu.Lock()
	defer m.hitMu.Unlock()
	if n2, ok := m.hitIdx[name]; ok {
		n2.Add(1)
		return
	}

	m.treesMu.RLock()
	flt := m.filteredByKind[kind]
	unf := m.unfilteredByKind[kind]
	m.treesMu.RUnlock()
	findFirstByName := func(tree *TreeDb) *models.Mock {
		if tree == nil {
			return nil
		}
		var found *models.Mock
		tree.rangeValues(func(v interface{}) bool {
			mk, ok := v.(*models.Mock)
			if !ok || mk == nil || mk.Name != name {
				return true
			}
			found = mk
			return false
		})
		return found
	}
	var target *models.Mock
	if target = findFirstByName(unf); target == nil {
		if target = findFirstByName(flt); target == nil {
			m.connMu.RLock()
			for _, tree := range m.connectionTrees {
				if target = findFirstByName(tree); target != nil {
					break
				}
			}
			m.connMu.RUnlock()
		}
	}
	if target != nil {
		n := new(atomic.Uint64)
		n.Store(1)
		m.hitIdx[name] = n
		m.hitSeeds++
	}
}

// startupEntry holds one mock destined for the startup tier along with its
// tier-local ID and base sort order before boot-epoch ranking is applied.
type startupEntry struct {
	mk            *models.Mock
	id            int
	baseSortOrder int64
	isSessionTail bool
}

// populateStartupTree inserts entries into tree and records each mock's
// tier-local key in keys. When any entry carries a non-zero recorded boot
// epoch (models.BootEpochOf > 0), the startup tier prefers the LAST recorded
// boot first (descending BootEpoch, preserving chronological order within each
// boot epoch) and falls back to earlier boots only when no later-boot mock
// matches. Each mock's tier-local ID is preserved unchanged (for
// transitionBootStartup's bootFilteredCount split), and mk.TestModeInfo is
// never re-ranked in place so shared session-tier pointers keep their own
// SortOrder space.
func populateStartupTree(tree *TreeDb, keys map[*models.Mock]models.TestModeInfo, entries []startupEntry) {
	if len(entries) == 0 {
		return
	}
	hasMultiBoot := false
	for _, e := range entries {
		if !e.isSessionTail && models.BootEpochOf(e.mk) > 0 {
			hasMultiBoot = true
			break
		}
	}
	if !hasMultiBoot {
		for _, e := range entries {
			key := tierKey(e.mk, e.id)
			key.SortOrder = e.baseSortOrder
			tree.insert(key, e.mk)
			keys[e.mk] = key
		}
		return
	}
	order := make([]int, len(entries))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int {
		ea, eb := entries[a], entries[b]
		if ea.isSessionTail != eb.isSessionTail {
			if !ea.isSessionTail {
				return -1
			}
			return 1
		}
		if !ea.isSessionTail {
			bootA, bootB := models.BootEpochOf(ea.mk), models.BootEpochOf(eb.mk)
			if bootA != bootB {
				if bootA > bootB {
					return -1
				}
				return 1
			}
		}
		if ea.baseSortOrder != eb.baseSortOrder {
			if ea.baseSortOrder < eb.baseSortOrder {
				return -1
			}
			return 1
		}
		if ea.id != eb.id {
			if ea.id < eb.id {
				return -1
			}
			return 1
		}
		return 0
	})
	for rank, idx := range order {
		e := entries[idx]
		key := tierKey(e.mk, e.id)
		key.SortOrder = int64(rank) + 1
		tree.insert(key, e.mk)
		keys[e.mk] = key
	}
}

// tierKey builds a mock's tier-local tree key: its TestModeInfo with an
// explicit ID.
func tierKey(mk *models.Mock, id int) models.TestModeInfo {
	k := mk.TestModeInfo
	k.ID = id
	return k
}

// rebuildHitIndex replaces hitIdx with a counter for every name in the given
// slices; mocks that share a name share its counter. A name the previous index
// held keeps its counter, so a session mock's count spans the set although the
// agent stages fresh copies of the mocks for every test; a name this staging
// leaves out (a consumed per-test mock's) is dropped, so the index holds the
// staged pool and no more. At a set boundary every count starts afresh: names
// are only unique within a set (mockdb numbers them per set), so one set's
// mock-1 is not the next's.
//
// Its sole caller is the staging call, after all three tier swaps, so the
// fast-path bump sees the new pool. The explicit startup slice of
// SetMocksWithWindowThreeTier is passed in too: its mocks need not be in the
// other slices, and those that are not would never reach the index otherwise.
//
// The new index is built under the read lock and swapped in under the write
// lock, so matches counted meanwhile are not held up: they land on the
// counters the rebuild keeps. Only a slow-path seed in between (hitSeeds)
// sends it back over the names under the write lock, to keep that counter.
//
// At a set boundary nothing is kept: the trees are swapped before this runs,
// so a match against the new set's mocks counted in between lands on the
// previous set's counters and is dropped with them.
//
// NOTE: a bare SetFilteredMocks / SetUnFilteredMocks swaps its tree WITHOUT
// indexing here, leaving its new names to bumpHitCount's slow path.
func (m *MockManager) rebuildHitIndex(setBoundary bool, slices ...[]*models.Mock) {
	total := 0
	for _, s := range slices {
		total += len(s)
	}
	idx := make(map[string]*atomic.Uint64, total)
	keep := func() {
		for _, s := range slices {
			for _, mk := range s {
				if mk == nil || mk.Name == "" {
					continue
				}
				if n := m.hitIdx[mk.Name]; n != nil && !setBoundary {
					idx[mk.Name] = n
				} else if idx[mk.Name] == nil {
					idx[mk.Name] = new(atomic.Uint64)
				}
			}
		}
	}
	m.hitMu.RLock()
	seeds := m.hitSeeds
	keep()
	m.hitMu.RUnlock()
	if m.hitIndexBuilt != nil {
		m.hitIndexBuilt()
	}
	m.hitMu.Lock()
	defer m.hitMu.Unlock()
	if !setBoundary && m.hitSeeds != seeds {
		keep()
	}
	m.hitIdx = idx
}

// updatePerTestHitIndex updates hitIdx in place for the newly staged per-test
// and startup slices while keeping every counter belonging to the retained
// unfiltered tier (and retained startup tier, when retainStartup is true)
// untouched, avoiding an O(U) map rebuild on every test.
// Caller holds swapMu; hitMu is taken as a leaf lock.
func (m *MockManager) updatePerTestHitIndex(retainStartup bool, slices ...[]*models.Mock) {
	want := make(map[string]struct{})
	for _, s := range slices {
		for _, mk := range s {
			if mk != nil && mk.Name != "" {
				want[mk.Name] = struct{}{}
			}
		}
	}
	var keepStartup map[string]struct{}
	if retainStartup {
		if sn := m.startupNames.Load(); sn != nil {
			keepStartup = *sn
		}
	}
	nextPerTest := make(map[string]struct{}, len(want))
	m.hitMu.Lock()
	defer m.hitMu.Unlock()
	if m.hitIdx == nil {
		m.hitIdx = make(map[string]*atomic.Uint64, len(want))
	}
	for name := range m.prevPerTestHitNames {
		if _, keep := want[name]; keep {
			nextPerTest[name] = struct{}{}
		} else if _, keep := keepStartup[name]; keep {
			nextPerTest[name] = struct{}{}
		} else {
			delete(m.hitIdx, name)
		}
	}
	for name := range want {
		if _, ok := m.hitIdx[name]; !ok {
			m.hitIdx[name] = new(atomic.Uint64)
			nextPerTest[name] = struct{}{}
		}
	}
	m.prevPerTestHitNames = nextPerTest
}

// ---------- bookkeeping ----------

// SetServedObserver makes f told of every mock a parser is served, from now
// on (nil: none). Under exact serving f runs in the step that settles the
// consume, holding the round lock (exact_round.go), so a snapshot of the
// round reads the consume and f's account of it together: f must not call
// back into the manager (a consume door, a snapshot, a claim or a spend,
// LearnBoundary), or it waits on the lock it runs under. The learn
// tracker's ServedMock takes only its own lock.
func (m *MockManager) SetServedObserver(f func(*models.Mock)) {
	if f == nil {
		m.servedObserver.Store(nil)
		return
	}
	m.servedObserver.Store(&f)
}

// ServedAsOwnOrStartup reports whether mk is the open test's own recording in
// the view in force (one its view holds as its own: its mapping's, in flight
// into it, shared with it; never its worker: scope's or the background
// pool's; and none while a pool view, which is no test's, is in force, even
// one holding the next test's recordings ahead) or one of the set's start-up
// recordings (startupNames), whatever the view. It is ServeOwnerOf's
// learn.OwnerTest, which the learn tracker files each serve by
// (learn.Tracker.SetServeOwnerOf); judging and a replay check a call against
// such a recording in a span those serves start (learn.Tracker.LiveSpanOf).
// It runs while a serve holds the round lock and reads the view and the
// names atomically: it takes no lock and never calls back into the manager.
func (m *MockManager) ServedAsOwnOrStartup(mk *models.Mock) bool {
	return m.ServeOwnerOf(mk) == learn.OwnerTest
}

// ServeOwnerOf is ServedAsOwnOrStartup with what the store cannot say told
// apart from what it says no to (learn.Tracker.SetServeOwnerOf):
// learn.OwnerTest where that says yes (a start-up recording whatever the
// view); learn.OwnerOther where a test's view is in force and does not hold
// mk as its own (a worker: scope's, the background's, another test's);
// learn.OwnerUnknown where no test's view is in force (none yet, or a pool
// view) and mk is no start-up recording, or mk has no name. It reads the
// view once, under the same rules.
func (m *MockManager) ServeOwnerOf(mk *models.Mock) learn.ServeOwner {
	if m == nil || mk == nil || mk.Name == "" {
		return learn.OwnerUnknown
	}
	if names := m.startupNames.Load(); names != nil {
		if _, ok := (*names)[mk.Name]; ok {
			return learn.OwnerTest
		}
	}
	v := m.exactView()
	switch {
	case v == nil || v.test == "":
		return learn.OwnerUnknown
	case v.holds(mk.Name) && !v.isWorker(mk.Name) && !v.bg.has(mk.Name):
		return learn.OwnerTest
	}
	return learn.OwnerOther
}

// SetServedInObserver sets the observer told, instead of the served
// observer, of a mock served in a request its parser said (ServingFor);
// nil clears it. The same rules as SetServedObserver's hold.
func (m *MockManager) SetServedInObserver(f func(*models.Mock, *learn.Flight)) {
	if f == nil {
		m.servedInObserver.Store(nil)
		return
	}
	m.servedInObserver.Store(&f)
}

// SetOpenTestEpoch makes f say the learn tracker's open test
// (learn.Tracker.OpenEpoch) as each test's view is installed, from now on
// (nil: none). The view carries what it said (exactView.stamp), and
// ServedInOpenTest returns it with the view's account, so a reader compares
// test numbers, not what the two accounts hold. Without it every view
// carries 0. f runs as the view is installed, holding the install lock and
// the round lock (exact_round.go), so no snapshot reads the tracker between
// the stamp and the view's start: f must not call back into the manager (an
// install, a consume door, a snapshot, a claim or a spend, LearnBoundary), or
// it waits on a lock it runs under. learn.Tracker.OpenEpoch takes only the
// tracker's own lock.
func (m *MockManager) SetOpenTestEpoch(f func() uint64) {
	if f == nil {
		m.openTestEpoch.Store(nil)
		return
	}
	m.openTestEpoch.Store(&f)
}

// SetTrackerSetAt makes f say the learn tracker's running set
// (learn.Tracker.SetAt) as each staging is made, from now on (nil: none):
// the set the staging stages is the tracker's own, whether or not the
// boundary that began it reached this manager. keploy test's Mock begins
// a fresh agent's first set on the tracker before the proxy holds a
// manager (Proxy.learnBoundary then runs on the tracker alone), so this
// manager's account of the tracker's boundaries (LearnBoundary) does not
// hold it. Without f a staging stages the set that account last held. f
// runs holding swapMu (written) and the round lock (bumpStagingEpoch):
// it must not call back into the manager (a staging, an install, a consume
// door, a snapshot, a claim or a spend, LearnBoundary), or it waits on a
// lock it runs under. learn.Tracker.SetAt takes only the tracker's own lock.
func (m *MockManager) SetTrackerSetAt(f func() uint64) {
	if f == nil {
		m.trackerSetAt.Store(nil)
		return
	}
	m.trackerSetAt.Store(&f)
}

// servedObserverMock returns the *models.Mock passed to the served observer
// (learn.Tracker) and exactView.hear. During a non-learning replay session
// (SetPairing(false)) or after the learn step has ended (SetLearnEnded(true)),
// HTTP serves only need identity, timestamps, and classification metadata for
// serve ordering, clock spans, and ServedInOpenTest; returning a payload-free
// stub prevents learn.Tracker and exactView.heard from pinning every served
// HTTP request and response payload for the entire test set.
func (m *MockManager) servedObserverMock(mk *models.Mock) *models.Mock {
	if mk == nil || mk.Kind != models.HTTP {
		return mk
	}
	if !m.exact.replayNoLearn.Load() && !m.exact.learnEnded.Load() {
		return mk
	}
	return lightweightServedStub(mk)
}

// observeServed tells the served observer of mock, a consume that went
// through: its consume door calls it only once the consume succeeded
// (consumeAt), never for one the view or the tier refused, since nothing
// served that one. A parser asks again after a refusal, and the learn tracker
// numbers every serve it hears in F's order of the set, so one told early
// reads as a serve the application never got. Under exact serving it is told
// in the step that settles the consume, holding the round lock, with the take
// before it, so only a reader that reads both under that lock (RoundSnapshot)
// never finds the mock in neither; no reader reads them without it, and none
// may. in is the request it is served in, as its parser said (nil: not said).
//
// With an observer (the served-in observer for a said request, else the
// served observer), the serve is then filed in the open test's view
// (exactView.hear, ServedInOpenTest), the view read before the observer is
// told: the replay (keploy test's loops, the agent's scope begin) begins the
// learn tracker's test before it installs the test's view, and serves the
// pool before the next test begins, so a mock a test view holds is one the
// tracker heard of in that test, and a reader that reads the view's account
// before the tracker's never finds there a serve the tracker has not heard
// of. The view's stamp (SetOpenTestEpoch) says which tracker test that is.
// Without one (the switch off) nothing is filed.
func (m *MockManager) observeServed(mock *models.Mock, in *learn.Flight) {
	if mock == nil || mock.Name == "" {
		return
	}
	m.logStartupMockMatched(mock)
	m.noteServe(mock)
	if in != nil {
		if f := m.servedInObserver.Load(); f != nil {
			obs := m.servedObserverMock(mock)
			v := m.exactView()
			(*f)(obs, in)
			v.hear(obs)
			return
		}
	}
	if f := m.servedObserver.Load(); f != nil {
		obs := m.servedObserverMock(mock)
		v := m.exactView()
		(*f)(obs)
		v.hear(obs)
	}
}

const (
	startupPhaseSection = "startup_section"
	startupPhaseBoot    = "boot"
	// startupDigestMinBytes omits SHA-256 digests for small payloads (< 1 KiB)
	// to avoid creating a confirmation oracle for tokens, OTPs, DNS answers, or
	// auth payloads. Byte lengths are always logged.
	startupDigestMinBytes int64 = 1024
	// startupWireIncompleteMax caps how many incomplete (complete=false) HTTP/1
	// wire WARN logs are emitted per (staging epoch, mock name) so a client
	// reset storm cannot flood logs while still allowing a later complete=true
	// retry to log at DEBUG.
	startupWireIncompleteMax = 3
)

// startupServeSummary accumulates lightweight per-phase startup serve counts.
// Its mutex is a pure leaf lock (never takes another lock and is released
// before calling the logger). closed is set as the phase ends (its first test
// begins, or a shutdown), so a call that read the phase before it ended counts
// in no second line, and cleared by ResetForReplaySession and RearmAppStart.
type startupServeSummary struct {
	mu     sync.Mutex
	closed bool
	startupCounts
	// due is the ended phase's counts until signalWindowChange writes them:
	// a staging ends the phase holding swapMu, and no line is written under it.
	due *startupCounts
}

// startupCounts is what one startup phase served, and how it ended.
type startupCounts struct {
	served     int
	incomplete int
	byKind     map[string]int
	end        startupEnd
}

// startupEnd is what ended a startup phase.
type startupEnd int

const (
	// startupEndRun: the test set or the run ended with no test begun, as far
	// as keploy was told. keploy mock's test command may have run its tests
	// without telling keploy of one, so its calls are not called startup's.
	startupEndRun startupEnd = iota
	// startupEndTest: the first test began.
	startupEndTest
	// startupEndRestart: the application was started again (RearmAppStart).
	startupEndRestart
)

// startupKindCounts marshals per-kind startup serve counts in sorted key order
// for deterministic structured logging.
type startupKindCounts map[string]int

func (c startupKindCounts) MarshalLogObject(enc zapcore.ObjectEncoder) error {
	keys := make([]string, 0, len(c))
	for k := range c {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		enc.AddInt(k, c[k])
	}
	return nil
}

// inStartupPhase reports whether the manager is currently in the pre-first-test
// startup phase (before the first test opens in this set), under both
// KEPLOY_PROVEN=0 and KEPLOY_PROVEN=1. Lock-free (atomic loads only).
func (m *MockManager) inStartupPhase() bool {
	if m == nil {
		return false
	}
	if m.exactView() != nil {
		return !m.exact.fired.Load()
	}
	return m.bootPhase.Load()
}

// recordStartupServe increments the startup phase's summary counters. Called
// only during the pre-first-test startup phase; allocates at most one small
// per-kind map per phase (never keyed by mock name).
func (m *MockManager) recordStartupServe(kind string, complete bool) {
	if m == nil {
		return
	}
	m.startupSummary.mu.Lock()
	if m.startupSummary.closed {
		m.startupSummary.mu.Unlock()
		return
	}
	if complete {
		m.startupSummary.served++
		if kind == "" {
			kind = "unknown"
		}
		if m.startupSummary.byKind == nil {
			m.startupSummary.byKind = make(map[string]int, 4)
		}
		m.startupSummary.byKind[kind]++
	} else {
		m.startupSummary.incomplete++
	}
	m.startupSummary.mu.Unlock()
}

// endStartupPhase ends the startup phase as its first test begins: nothing
// counts in it from now, and its line is written by writeStartupSummary.
func (m *MockManager) endStartupPhase() {
	m.takeStartupSummary(startupEndTest, true)
}

// resetStartupSummary writes what the ending test set's phase still holds (no
// test of it began) and opens the next set's.
func (m *MockManager) resetStartupSummary() {
	m.takeStartupSummary(startupEndRun, false)
	m.writeStartupSummary()
}

// takeStartupSummary takes the phase's counts, so that what is served from now
// is no part of them, and leaves the phase closed or open. A phase that served
// nothing leaves nothing to write. It writes no line: safe under any lock.
func (m *MockManager) takeStartupSummary(end startupEnd, closed bool) {
	if m == nil {
		return
	}
	m.startupSummary.mu.Lock()
	defer m.startupSummary.mu.Unlock()
	c := m.startupSummary.startupCounts
	m.startupSummary.startupCounts = startupCounts{}
	m.startupSummary.closed = closed
	if c.served > 0 || c.incomplete > 0 {
		c.end = end
		m.startupSummary.due = &c
	}
}

// writeStartupSummary writes the ended phase's one INFO line, if it is not
// written yet. The caller holds none of the manager's staging locks.
func (m *MockManager) writeStartupSummary() {
	if m == nil {
		return
	}
	m.startupSummary.mu.Lock()
	c := m.startupSummary.due
	m.startupSummary.due = nil
	m.startupSummary.mu.Unlock()
	if c == nil || m.logger == nil {
		return
	}
	// A recording may answer more than one call, so the count is of calls
	// answered, never of recordings.
	calls := "calls were"
	if c.served == 1 {
		calls = "call was"
	}
	msg := fmt.Sprintf("startup: %d %s answered from the recording before the first test", c.served, calls)
	switch c.end {
	case startupEndRun:
		msg = fmt.Sprintf("keploy was told of no test: %d %s answered from the recording", c.served, calls)
	case startupEndRestart:
		msg = fmt.Sprintf("startup: %d %s answered from the recording before the application was started again", c.served, calls)
	}
	if c.incomplete > 0 {
		msg += fmt.Sprintf(" (%d incomplete)", c.incomplete)
	}
	ce := m.logger.Check(zap.InfoLevel, msg)
	if ce == nil {
		return
	}
	fields := []zap.Field{zap.Int("served", c.served)}
	if len(c.byKind) > 0 {
		fields = append(fields, zap.Object("by_kind", startupKindCounts(c.byKind)))
	}
	ce.Write(append(fields, zap.Int("incomplete", c.incomplete))...)
}

// LogStartupServeSummary writes the startup phase's line when the run ends
// before its first test, and counts nothing more until the next
// ResetForReplaySession, without mutating bootPhase or exact-serving state.
// Safe and idempotent to call on SetGracefulShutdown, StartProxy teardown,
// Close, or StopProxyServer.
func (m *MockManager) LogStartupServeSummary() {
	m.takeStartupSummary(startupEndRun, true)
	m.writeStartupSummary()
}

// startupServePhase reports whether a serve of the named mock belongs to the
// staged startup section ("startup_section") or occurred during the
// pre-first-test boot window ("boot"), under both KEPLOY_PROVEN=0 and
// KEPLOY_PROVEN=1. Lock-free (atomic loads only), so it is safe to call even
// while exact serving holds roundLock.
func (m *MockManager) startupServePhase(name string) (string, bool) {
	if m == nil || name == "" {
		return "", false
	}
	if names := m.startupNames.Load(); names != nil {
		if _, ok := (*names)[name]; ok {
			return startupPhaseSection, true
		}
	}
	if v := m.exactView(); v != nil {
		if !m.exact.fired.Load() {
			return startupPhaseBoot, true
		}
		return "", false
	}
	if m.bootPhase.Load() {
		return startupPhaseBoot, true
	}
	return "", false
}

// resetStartupLogEpochLocked resets per-epoch DEBUG seal and incomplete-cap
// maps when the staging epoch advances or after ResetForReplaySession. Caller
// must hold m.startupLoggedMu. Maps are created lazily only when needed.
func (m *MockManager) resetStartupLogEpochLocked(epoch uint64) {
	m.startupLoggedSet = true
	m.startupLoggedEpoch = epoch
	m.startupLogged = nil
	m.startupWireIncomplete = nil
}

// claimStartupLog atomically claims the once-per-(staging epoch, name) DEBUG
// log slot when name is a startup serve for non-HTTP/1 mocks ("startup mock
// matched"). Uses startupLoggedMu (a pure leaf lock) so it is safe to invoke
// from observeServed/observeServedCopy even while exact serving holds roundLock.
// Callers must check zap.DebugLevel before calling so INFO-level runs allocate
// no claim map.
func (m *MockManager) claimStartupLog(name string) (string, bool) {
	phase, isStartup := m.startupServePhase(name)
	if !isStartup {
		return "", false
	}
	epoch := m.stagingEpoch.Load()
	m.startupLoggedMu.Lock()
	defer m.startupLoggedMu.Unlock()
	if !m.startupLoggedSet || m.startupLoggedEpoch != epoch {
		m.resetStartupLogEpochLocked(epoch)
	}
	if _, already := m.startupLogged[name]; already {
		return "", false
	}
	if m.startupLogged == nil {
		m.startupLogged = make(map[string]struct{})
	}
	m.startupLogged[name] = struct{}{}
	return phase, true
}

// WantStartupWireDigest implements integrations.StartupWireDigestOpt: returns
// true only when DEBUG logging is enabled and name has not yet sealed its
// once-per-epoch DEBUG line. At INFO level (DEBUG disabled), takes no lock and
// allocates no claim map, so INFO-level runs skip SHA-256 wire hashing.
func (m *MockManager) WantStartupWireDigest(name string) bool {
	if m == nil || name == "" || m.logger == nil || !m.logger.Core().Enabled(zap.DebugLevel) {
		return false
	}
	epoch := m.stagingEpoch.Load()
	m.startupLoggedMu.Lock()
	sealed := m.startupLoggedSet && m.startupLoggedEpoch == epoch && m.startupLogged != nil
	if sealed {
		_, sealed = m.startupLogged[name]
	}
	m.startupLoggedMu.Unlock()
	return !sealed
}

// ClaimStartupWireLog implements integrations.StartupServeTracker: checks
// whether name is a startup serve in the current staging epoch that should
// report write completion to LogStartupWireServed. Lock-free and allocates no
// claim map at both INFO and DEBUG levels so every HTTP/1 startup serve reports
// honest wire completion for summary counts and incomplete-write WARN logs;
// SHA-256 hashing is gated separately by WantStartupWireDigest.
func (m *MockManager) ClaimStartupWireLog(name string) (string, bool) {
	if m == nil || m.logger == nil || !m.logger.Core().Enabled(zap.WarnLevel) {
		return "", false
	}
	return m.startupServePhase(name)
}

// LogStartupWireServed implements integrations.StartupServeTracker: records the
// HTTP/1 startup serve for the phase-end INFO summary and emits "startup mock
// served" at DEBUG (complete=true) or WARN (complete=false) with exact wire
// byte count, completion status, and (when DEBUG hashing is enabled and
// writtenBytes >= 1 KiB) the wire SHA-256 digest.
//
// At INFO level (DEBUG disabled), complete=true writes return after updating
// the summary counter with zero claim-map, digest, or field work. Incomplete
// (complete=false) writes always emit WARN up to startupWireIncompleteMax per
// (staging epoch, name) with further_incomplete_suppressed=true on the cap
// line (consistent between INFO and DEBUG). At DEBUG level, the first
// complete=true write permanently seals name for the current staging epoch
// (suppressing duplicate DEBUG lines) and reports the total
// incomplete_attempts observed before sealing when > 0.
func (m *MockManager) LogStartupWireServed(name, kind, phase string, writtenBytes int64, wireDigest string, complete bool) {
	if m == nil || name == "" {
		return
	}
	if kind == "" {
		kind = string(models.HTTP)
	}
	if m.inStartupPhase() {
		m.recordStartupServe(kind, complete)
	}
	if m.logger == nil {
		return
	}
	if complete {
		if !m.logger.Core().Enabled(zap.DebugLevel) {
			return
		}
		shouldEmit := true
		incompleteAttempts := 0
		epoch := m.stagingEpoch.Load()
		m.startupLoggedMu.Lock()
		if !m.startupLoggedSet || m.startupLoggedEpoch != epoch {
			m.resetStartupLogEpochLocked(epoch)
		}
		if _, already := m.startupLogged[name]; already {
			shouldEmit = false
		} else {
			if m.startupLogged == nil {
				m.startupLogged = make(map[string]struct{})
			}
			m.startupLogged[name] = struct{}{}
			incompleteAttempts = m.startupWireIncomplete[name]
		}
		m.startupLoggedMu.Unlock()
		if !shouldEmit {
			return
		}
		ce := m.logger.Check(zap.DebugLevel, "startup mock served")
		if ce == nil {
			return
		}
		var fields [7]zap.Field
		nFields := 0
		add := func(f zap.Field) {
			fields[nFields] = f
			nFields++
		}
		add(zap.String("name", name))
		add(zap.String("kind", kind))
		add(zap.String("phase", phase))
		add(zap.Int64("written_bytes", writtenBytes))
		if writtenBytes >= startupDigestMinBytes && wireDigest != "" {
			add(zap.String("wire_digest", wireDigest))
		}
		add(zap.Bool("complete", true))
		if incompleteAttempts > 0 {
			add(zap.Int("incomplete_attempts", incompleteAttempts))
		}
		ce.Write(fields[:nFields]...)
		return
	}

	if !m.logger.Core().Enabled(zap.WarnLevel) {
		return
	}
	shouldEmit := true
	incompleteAttempts := 0
	furtherSuppressed := false
	epoch := m.stagingEpoch.Load()
	m.startupLoggedMu.Lock()
	if !m.startupLoggedSet || m.startupLoggedEpoch != epoch {
		m.resetStartupLogEpochLocked(epoch)
	}
	if m.startupWireIncomplete == nil {
		m.startupWireIncomplete = make(map[string]int)
	}
	n := m.startupWireIncomplete[name] + 1
	m.startupWireIncomplete[name] = n
	incompleteAttempts = n
	if n == startupWireIncompleteMax {
		furtherSuppressed = true
	} else if n > startupWireIncompleteMax {
		shouldEmit = false
	}
	m.startupLoggedMu.Unlock()
	if !shouldEmit {
		return
	}
	ce := m.logger.Check(zap.WarnLevel, "startup mock served")
	if ce == nil {
		return
	}
	var fields [8]zap.Field
	nFields := 0
	add := func(f zap.Field) {
		fields[nFields] = f
		nFields++
	}
	add(zap.String("name", name))
	add(zap.String("kind", kind))
	add(zap.String("phase", phase))
	add(zap.Int64("written_bytes", writtenBytes))
	if writtenBytes >= startupDigestMinBytes && wireDigest != "" {
		add(zap.String("wire_digest", wireDigest))
	}
	add(zap.Bool("complete", false))
	if incompleteAttempts > 0 {
		add(zap.Int("incomplete_attempts", incompleteAttempts))
	}
	if furtherSuppressed {
		add(zap.Bool("further_incomplete_suppressed", true))
	}
	ce.Write(fields[:nFields]...)
}

// logStartupMockMatched counts non-HTTP/1 startup serves for the phase-end INFO
// summary and (when DEBUG is enabled) emits at most one structured DEBUG line
// ("startup mock matched") per (staging epoch, mock name). HTTP/1 mocks
// (models.HTTP) are tracked via StartupServeTracker at wire write completion.
//
// At INFO level (DEBUG disabled), returns immediately after updating the
// phase counter with zero claim-map, digest, or field work per mock.
func (m *MockManager) logStartupMockMatched(mock *models.Mock) {
	if m == nil || mock == nil || mock.Name == "" || mock.Kind == models.HTTP {
		return
	}
	if m.logger == nil || !m.logger.Core().Enabled(zap.InfoLevel) {
		return
	}
	if m.inStartupPhase() {
		m.recordStartupServe(string(mock.Kind), true)
	}
	if !m.logger.Core().Enabled(zap.DebugLevel) {
		return
	}
	phase, ok := m.claimStartupLog(mock.Name)
	if !ok {
		return
	}
	m.emitStartupMockMatched(mock, phase)
}

func (m *MockManager) emitStartupMockMatched(mock *models.Mock, phase string) {
	ce := m.logger.Check(zap.DebugLevel, "startup mock matched")
	if ce == nil {
		return
	}
	if recordedBytes, sum, hasMeta := mock.ResponseDigest(); hasMeta {
		if recordedBytes >= startupDigestMinBytes {
			ce.Write(
				zap.String("name", mock.Name),
				zap.String("kind", string(mock.Kind)),
				zap.String("phase", phase),
				zap.Int64("recorded_body_bytes", recordedBytes),
				zap.String("recorded_body_digest", "sha256:"+hex.EncodeToString(sum[:])),
			)
			return
		}
		ce.Write(
			zap.String("name", mock.Name),
			zap.String("kind", string(mock.Kind)),
			zap.String("phase", phase),
			zap.Int64("recorded_body_bytes", recordedBytes),
		)
		return
	}
	recordedBytes, known := models.RecordedResponseBytes(mock)
	switch {
	case known && recordedBytes < startupDigestMinBytes:
		ce.Write(
			zap.String("name", mock.Name),
			zap.String("kind", string(mock.Kind)),
			zap.String("phase", phase),
			zap.Int64("recorded_body_bytes", recordedBytes),
		)
	case known:
		ce.Write(
			zap.String("name", mock.Name),
			zap.String("kind", string(mock.Kind)),
			zap.String("phase", phase),
			zap.Int64("recorded_body_bytes", recordedBytes),
			zap.Bool("digest_pending", true),
		)
	default:
		ce.Write(
			zap.String("name", mock.Name),
			zap.String("kind", string(mock.Kind)),
			zap.String("phase", phase),
			zap.Bool("digest_pending", true),
		)
	}
}

var _ integrations.StartupServeTracker = (*MockManager)(nil)

// SetServeClock makes m note every serve to c from now on (nil: none),
// with the proven switch off: a call's span for the background check
// (learn.CallSpanOf, learn.ServeClock). The proxy sets it on every manager
// it serves with, the switch off.
func (m *MockManager) SetServeClock(c *learn.ServeClock) {
	m.serveClock.Store(c)
}

// noteServe notes a serve of mock to the serve clock, where one is set
// (SetServeClock), but not a protocol phase's (a connection's handshake):
// the call that opened the connection read its clock before the handshake
// was served, so the handshake starts no call's span, as the learn tracker
// files no protocol phase's serve.
func (m *MockManager) noteServe(mock *models.Mock) {
	if c := m.serveClock.Load(); c != nil && !mock.IsProtocolPhase() {
		c.Served()
	}
}

// observeServedCopy is observeServed of a mock a door took by value: the
// observer keeps a copy of its own, made only when there is an observer (the
// proven switch), so the door's mock does not move to the heap without one.
func (m *MockManager) observeServedCopy(mock models.Mock, in *learn.Flight) {
	if mock.Name == "" {
		return
	}
	if mock.Kind != models.HTTP && m.logger != nil && m.logger.Core().Enabled(zap.InfoLevel) {
		if m.inStartupPhase() {
			m.recordStartupServe(string(mock.Kind), true)
		}
		if m.logger.Core().Enabled(zap.DebugLevel) {
			if phase, ok := m.claimStartupLog(mock.Name); ok {
				cp := mock
				m.emitStartupMockMatched(&cp, phase)
			}
		}
	}
	// The serve clock (the switch off) reads a copy of its own, made only
	// when it is set: reading the door's mock would move it to the heap.
	if c := m.serveClock.Load(); c != nil {
		if cp := mock; !cp.IsProtocolPhase() {
			c.Served()
		}
	}
	if in != nil {
		if f := m.servedInObserver.Load(); f != nil {
			var obs *models.Mock
			if mock.Kind == models.HTTP && (m.exact.replayNoLearn.Load() || m.exact.learnEnded.Load()) {
				obs = lightweightServedStub(&mock)
			} else {
				c := mock
				obs = &c
			}
			v := m.exactView()
			(*f)(obs, in)
			v.hear(obs)
			return
		}
	}
	if f := m.servedObserver.Load(); f != nil {
		var obs *models.Mock
		if mock.Kind == models.HTTP && (m.exact.replayNoLearn.Load() || m.exact.learnEnded.Load()) {
			obs = lightweightServedStub(&mock)
		} else {
			c := mock
			obs = &c
		}
		v := m.exactView()
		(*f)(obs)
		v.hear(obs)
	}
}

// reqBodyNoiseOf returns the field-path request-body noise detected on a mock's
// request (nil when none was detected). Used to carry schema-detected noise out
// on MockState so UpdateMocks can persist it. Every parser — HTTP and non-HTTP
// alike — stores it on the kind-agnostic MockSpec.ReqBodyNoise field.
func reqBodyNoiseOf(spec models.MockSpec) map[string][]string {
	return spec.ReqBodyNoise
}

func autoLearnedNoiseOf(spec models.MockSpec) string {
	if len(spec.Metadata) == 0 {
		return ""
	}
	return spec.Metadata[models.AutoLearnedNoiseMetaKey]
}

func learnedAutoLearnedNoiseOf(tree, caller models.MockSpec) string {
	if provenswitch.ExactMatching() {
		return autoLearnedNoiseOf(caller)
	}
	return autoLearnedNoiseOf(tree)
}

// learnedNoiseOf is the request noise a consumed start-up mock's state
// carries: the tree's copy's, as before the proven switch, and under it the
// caller's (the copy the learn step attached what it learned to).
func learnedNoiseOf(tree, caller models.MockSpec) map[string][]string {
	if provenswitch.ExactMatching() {
		return caller.ReqBodyNoise
	}
	return tree.ReqBodyNoise
}

// variablesOf is what a consumed mock's state carries of its variables:
// under the proven switch, its own (MockSpec.Variables) and the ones the
// learn step learned on it (MockSpec.Learned), which record's full round
// writes onto the recording. Without the switch nothing, as before it.
func variablesOf(spec models.MockSpec) models.MockVariables {
	if !provenswitch.ExactMatching() {
		return nil
	}
	out := spec.Variables.Clone()
	for name, v := range spec.Learned().Clone() {
		if out == nil {
			out = models.MockVariables{}
		}
		out[name] = v
	}
	return out
}

// clocksOf is what a consumed mock's state carries of the places its call's
// learn step learned as reads of the application's clock (MockSpec.Clocks):
// under the proven switch its own, which record's full round writes onto the
// recording. Without the switch nothing, as before it.
func clocksOf(spec models.MockSpec) map[string]models.ClockOffset {
	if !provenswitch.ExactMatching() {
		return nil
	}
	return maps.Clone(spec.Clocks)
}

// bindsOf is what a consumed mock's state carries of the variables the learn
// step learned while answering it that are bound at an earlier mock
// (MockSpec.LearnedBinds): under the proven switch only.
func bindsOf(spec models.MockSpec) map[string]models.MockVariables {
	binds := spec.LearnedBinds()
	if !provenswitch.ExactMatching() || len(binds) == 0 {
		return nil
	}
	out := make(map[string]models.MockVariables, len(binds))
	for m, v := range binds {
		out[m] = v.Clone()
	}
	return out
}

// flagMockAsUsed records that a mock was consumed from the network.
// The first call for a given name establishes its position in the consumption
// order; subsequent calls for the same name update the stored state in-place
// without changing its position. This preserves true network call order in
// GetConsumedMocks.
// errPreviousSet is flagMockAsUsed refusing a consume of a mock an earlier
// set's staging pooled (TestModeInfo.StagedSet): the consume door that asked
// reports it not consumed.
var errPreviousSet = errors.New("the mock was pooled for an earlier test set")

// flagMockAsUsed records a consume. staged is the consumed mock's
// TestModeInfo.StagedSet: a consume of a mock pooled under an earlier set
// generation is refused with errPreviousSet, checked under consumedMu with
// the record, as the fence moves the generation with its drop (zero: not
// checked).
func (m *MockManager) flagMockAsUsed(mock models.MockState, staged uint64) error {
	return m.recordConsume(mock, staged, true)
}

// recordConsume is flagMockAsUsed, which counts the consume as a serve of
// mock (servedCount) when served is set. A window reclaim's re-credit
// (CommitWindowReclaim) records a recording that served a call before under
// another test, or one that takes over a call served before, and counts only
// the latter: each call is one serve. A state credited to another test
// (MockState.CreditTo) answered no call of the open test, so no window is
// noted for it (noteAnsweredInLocked). A per-test mock the open window's
// staging took by the edge rule (models.WindowSchedule.EdgeOwner) is said to
// be (MockState.EdgeOwned), so the replay lists it under the open test.
func (m *MockManager) recordConsume(mock models.MockState, staged uint64, served bool) error {
	return m.recordConsumes([]consumeRecord{{state: mock, staged: staged, served: served}})
}

// consumeRecord is one state recordConsumes records: recordConsume's
// arguments.
type consumeRecord struct {
	state  models.MockState
	staged uint64
	served bool
}

// recordConsumes is recordConsume for each of recs, in order, in one section
// of the drain's lock (consumedMu), so a drain (GetConsumedMocks) takes all
// of them or none: a window reclaim's states (CommitWindowReclaim) are one
// move of credits, which a drain between two of them would split. It returns
// the first error; a state that errs is not recorded, the others are.
func (m *MockManager) recordConsumes(recs []consumeRecord) error {
	var first error
	keep := make([]consumeRecord, 0, len(recs))
	inScope := make([]bool, 0, len(recs))
	for _, r := range recs {
		mock := r.state
		if mock.Name == "" {
			if first == nil {
				first = fmt.Errorf("mock is empty")
			}
			continue
		}
		if mock.CreditTo == "" && !mock.EdgeOwned && m.edgeStagedNow(mock.Name) {
			mock.EdgeOwned = true
		}
		if mock.Timestamp == 0 {
			mock.Timestamp = time.Now().UnixNano() // when it was first served, so a client can tell which test used it
		}
		r.state = mock
		keep = append(keep, r)
		inScope = append(inScope, mock.Lifetime == models.LifetimePerTest && m.scopeIsOpen())
	}
	m.consumedMu.Lock()
	for i, r := range keep {
		if err := m.recordConsumeLocked(r.state, r.staged, r.served, inScope[i]); err != nil && first == nil {
			first = err
		}
	}
	m.consumedMu.Unlock()
	if hook := m.consumeRecorded; hook != nil {
		hook()
	}
	return first
}

// recordConsumeLocked is recordConsume's record of mock, with consumedMu
// held; inScope is whether it is a per-test mock consumed while a scope is
// open (scopeIsOpen, read before the lock).
func (m *MockManager) recordConsumeLocked(mock models.MockState, staged uint64, served, inScope bool) error {
	if staged != 0 && staged != m.setGen.Load() {
		return errPreviousSet
	}
	// What a reusable mock learns is cumulative across its states, because the
	// match path can pair it more than once and some doors hand the later
	// pairing the pool's copy (as MarkMockAsUsed does) rather than one carrying
	// the earlier pairing's learning — so a later, emptier state would otherwise
	// overwrite and drop it.
	var prev models.MockState
	var havePrev bool
	if m.consumedPersistent != nil {
		prev, havePrev = m.consumedPersistent[mock.Name]
	} else if idx, exists := m.consumedIndex[mock.Name]; exists {
		prev, havePrev = m.consumedList[idx], true
	}
	// Request-body noise merges regardless of the proven switch: HTTP/2 and gRPC
	// both reach here through the pool-copy door, so without this a second clean
	// hit on a reusable stream loses the noise an earlier drifting hit learned
	// (Mongo is unaffected — it writes noise through UpdateUnFilteredMock first).
	// The new state's own learning wins on conflicting paths; prior-only paths
	// are carried forward.
	//
	// Defensive guard: HTTP matchers suppress req_body_noise detection before
	// consume whenever a header excusal was used, and RecordExcusedAbsentHeaderNames
	// sets ServedWithHeaderExcusal on the drained entry afterward. If a caller
	// passes a MockState already carrying ServedWithHeaderExcusal into consume,
	// retain only prior strict serves' noise and discard this serve's.
	// ServedWithHeaderExcusal is per-drain only (OR'd with consumedList below,
	// never copied from consumedPersistent).
	if mock.ServedWithHeaderExcusal {
		if havePrev && len(prev.ReqBodyNoise) > 0 {
			mock.ReqBodyNoise = cloneNoiseMap(prev.ReqBodyNoise)
		} else {
			mock.ReqBodyNoise = nil
		}
		if havePrev && prev.AutoLearnedNoise != "" {
			mock.AutoLearnedNoise = prev.AutoLearnedNoise
		} else {
			mock.AutoLearnedNoise = ""
		}
	} else {
		if havePrev && len(prev.ReqBodyNoise) > 0 {
			mock.ReqBodyNoise = mocknoise.MergeLearned(mock.ReqBodyNoise, prev.ReqBodyNoise)
		}
		if havePrev && prev.AutoLearnedNoise != "" {
			mock.AutoLearnedNoise = models.MergeAutoLearnedNoiseStamp(prev.AutoLearnedNoise, mock.AutoLearnedNoise)
		}
	}
	m.noteConsumeForLearnLocked(&mock)
	if havePrev && len(prev.ExcusedAbsentHeaders) > 0 {
		mock.ExcusedAbsentHeaders = integrations.MergeExcusedAbsentHeaders(prev.ExcusedAbsentHeaders, mock.ExcusedAbsentHeaders)
	}
	if exc := m.excusedAbsentByMock[mock.Name]; len(exc) > 0 {
		mock.ExcusedAbsentHeaders = integrations.MergeExcusedAbsentHeaders(exc, mock.ExcusedAbsentHeaders)
	}
	if pend := m.uncertainPendingByMock[mock.Name]; pend != nil {
		attachUncertainBucketToMockState(&mock, pend)
		delete(m.uncertainPendingByMock, mock.Name)
	}
	// Variables/clocks/binds stay proven-switch-gated: that is where record's
	// full-round learning accumulates them across a reusable recording's pairings.
	if provenswitch.ExactMatching() && havePrev {
		mock.Variables = models.MergeVariables(prev.Variables, mock.Variables)
		mock.Clocks = models.MergeClocks(prev.Clocks, mock.Clocks)
		mock.Binds = models.MergeBinds(prev.Binds, mock.Binds)
	}
	if inScope && m.scopeConsumed != nil {
		m.scopeConsumed[mock.Name] = struct{}{}
	}
	// A credit off a recording this drain already credits to the same test
	// (an earlier reclaim of the open test moved that test's call onto it,
	// in place of the recording its entry lists): the drain keeps one state
	// per name, so that credit is overwritten in this reclaim (the recording
	// it moved off is the open test's or the next holder's now), and this
	// credit takes the place of what that one replaced. A reclaim's states
	// are recorded in one section of the drain's lock (recordConsumes), so no
	// drain splits this credit from the state that overwrites that one.
	if mock.CreditTo != "" && mock.CreditReplaces != "" {
		if idx, exists := m.consumedIndex[mock.CreditReplaces]; exists {
			if via := m.consumedList[idx]; via.CreditTo == mock.CreditTo && via.CreditReplaces != "" {
				mock.CreditReplaces = via.CreditReplaces
			}
		}
	}
	if idx, exists := m.consumedIndex[mock.Name]; exists {
		mock.Timestamp = m.consumedList[idx].Timestamp
		// A consume in this drain that learned after the learn step ended
		// is not hidden by a later one that did not: the drain's consumers
		// were served through it. Only the drain's: another drain's
		// consumers were not.
		mock.LearnedAfterEnd = mock.LearnedAfterEnd || m.consumedList[idx].LearnedAfterEnd
		// ServedWithHeaderExcusal is similarly scoped to this drain only:
		// sticky across multiple serves within the same drain, and never
		// carried into a later drain's strict serves.
		mock.ServedWithHeaderExcusal = mock.ServedWithHeaderExcusal || m.consumedList[idx].ServedWithHeaderExcusal
		mock.PIIMaskedRelaxed = mock.PIIMaskedRelaxed || m.consumedList[idx].PIIMaskedRelaxed
		mock.PIIMaskedRelaxedTests = unionTestNames(m.consumedList[idx].PIIMaskedRelaxedTests, mock.PIIMaskedRelaxedTests)
		if len(m.consumedList[idx].UncertainAnswers) > 0 || m.consumedList[idx].UncertainAnswerCount > 0 || len(m.consumedList[idx].UncertainAnswerCounts) > 0 {
			prevCount := m.consumedList[idx].UncertainAnswerCount
			if s := models.SumUncertainNoticeCounts(m.consumedList[idx].UncertainAnswers); prevCount < s {
				prevCount = s
			}
			curCount := mock.UncertainAnswerCount
			if s := models.SumUncertainNoticeCounts(mock.UncertainAnswers); curCount < s {
				curCount = s
			}
			mock.UncertainAnswers = models.MergeUncertainAnswersCapped(
				m.consumedList[idx].UncertainAnswers,
				mock.UncertainAnswers,
				models.MaxUncertainAnswersPerTest,
			)
			mock.UncertainAnswerCount = prevCount + curCount
			mock.UncertainAnswerCounts = mergeUncertainCountsMap(m.consumedList[idx].UncertainAnswerCounts, mock.UncertainAnswerCounts)
		}
		// A consume of the open test's that the edge rule gave it stays said
		// so (MockState.EdgeOwned) when a later state for it, recorded after
		// a staging that no longer holds it, does not say it; a credit to
		// another test replaces it whole.
		if mock.CreditTo == "" && m.consumedList[idx].CreditTo == "" {
			mock.EdgeOwned = mock.EdgeOwned || m.consumedList[idx].EdgeOwned
		}
		m.consumedList[idx] = mock // update state, preserve position and first use
	} else {
		m.consumedIndex[mock.Name] = len(m.consumedList)
		m.consumedList = append(m.consumedList, mock)
	}
	// Never-drained accumulation (latest state per name) mirroring exactly what
	// the client builds from successive GetConsumedMocks drains — so the agent
	// can self-apply filterOutDeleted with no client round-trip. Per-drain
	// ServedWithHeaderExcusal is intentionally omitted from consumedPersistent.
	if m.consumedPersistent != nil {
		persist := mock
		persist.ServedWithHeaderExcusal = false
		persist.PIIMaskedRelaxed = false
		persist.PIIMaskedRelaxedTests = nil
		persist.UncertainAnswers = nil
		persist.UncertainAnswerCount = 0
		persist.UncertainAnswerCounts = nil
		m.consumedPersistent[mock.Name] = persist
	}
	if served && m.servedCount != nil {
		m.servedCount[mock.Name]++
	}
	if served {
		m.totalServed.Add(1)
	}
	if served && mock.Lifetime == models.LifetimePerTest && !mock.ReadThrough {
		if m.setServed == nil {
			m.setServed = make(map[string]uint64)
		}
		m.setServed[mock.Name]++
	}
	if mock.CreditTo == "" {
		m.noteAnsweredInLocked(mock.Name, time.Now().UnixNano())
	}
	return nil
}

// TotalServed returns the non-draining count of calls answered by mocks in
// this replay session (never drained, lock-free).
func (m *MockManager) TotalServed() int {
	return int(m.totalServed.Load())
}

// ServedCounts returns a copy of how many calls each mock is credited with
// this session: each time it answered a request, except that after a window
// reclaim (CommitWindowReclaim) the copy an earlier call is credited with
// counts that call, and the recording reclaimed for the open test does not
// count it again. Never drained.
func (m *MockManager) ServedCounts() map[string]uint64 {
	m.consumedMu.Lock()
	defer m.consumedMu.Unlock()
	out := make(map[string]uint64, len(m.servedCount))
	for k, v := range m.servedCount {
		out[k] = v
	}
	return out
}

// GetConsumedMocks returns and drains the list of mocks that were consumed
// since the last call, in the order they were first intercepted from the
// network, each with every test window it answered in since then
// (models.MockState.AnsweredIn).
func (m *MockManager) GetConsumedMocks() []models.MockState {
	m.consumedMu.Lock()
	out := make([]models.MockState, len(m.consumedList))
	for i, s := range m.consumedList {
		out[i] = m.withAnsweredInLocked(s)
	}
	if len(m.uncertainPendingByMock) > 0 {
		names := make([]string, 0, len(m.uncertainPendingByMock))
		for name := range m.uncertainPendingByMock {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			pend := m.uncertainPendingByMock[name]
			if pend == nil || (len(pend.notices) == 0 && pend.total <= 0) {
				continue
			}
			if idx, ok := m.consumedIndex[name]; ok && idx < len(out) {
				attachUncertainBucketToMockState(&out[idx], pend)
				continue
			}
			// Pending notices for a mock not re-added to consumedList in this
			// drain (e.g. repeat read or pre-consume notice): synthesize a
			// NoticeOnly carrier so notices are never silently dropped while
			// consumption/mapping/subset accounting ignores it.
			synth := models.MockState{Name: name, Usage: models.Updated, NoticeOnly: true}
			attachUncertainBucketToMockState(&synth, pend)
			out = append(out, synth)
		}
	}
	if m.uncertainPendingUnattached != nil && (len(m.uncertainPendingUnattached.notices) > 0 || m.uncertainPendingUnattached.total > 0) {
		if len(out) > 0 {
			attachUncertainBucketToMockState(&out[len(out)-1], m.uncertainPendingUnattached)
		} else {
			synth := models.MockState{Usage: models.Updated, NoticeOnly: true}
			attachUncertainBucketToMockState(&synth, m.uncertainPendingUnattached)
			out = append(out, synth)
		}
	}
	m.consumedList = m.consumedList[:0]
	m.consumedIndex = make(map[string]int)
	m.uncertainPendingByMock = nil
	m.uncertainPendingUnattached = nil
	m.dropAnsweredInLocked()
	m.consumedMu.Unlock()
	return out
}

// unflagConsumed removes reclaimed mock names from the pending drain list
// when ReleaseExactTest gives back recordings taken before reqSentAt.
func (m *MockManager) unflagConsumed(names []string) {
	if len(names) == 0 {
		return
	}
	drop := make(map[string]bool, len(names))
	for _, n := range names {
		if n != "" {
			drop[n] = true
		}
	}
	m.consumedMu.Lock()
	defer m.consumedMu.Unlock()
	if len(m.consumedList) == 0 {
		return
	}
	kept := m.consumedList[:0]
	for _, st := range m.consumedList {
		if drop[st.Name] {
			continue
		}
		kept = append(kept, st)
	}
	m.consumedList = kept
	m.consumedIndex = make(map[string]int, len(kept))
	for i, st := range kept {
		m.consumedIndex[st.Name] = i
	}
}

// GetPersistentConsumed returns a COPY of the never-drained per-name
// consumption map (latest MockState per mock name for the whole session).
// Unlike GetConsumedMocks it does NOT drain. It is the agent-side equivalent of
// the client's accumulated totalConsumedMocks, used to apply filterOutDeleted
// from the agent's own history when MockFilterParams.AgentOwnsConsumed is set.
func (m *MockManager) GetPersistentConsumed() map[string]models.MockState {
	m.consumedMu.Lock()
	defer m.consumedMu.Unlock()
	out := make(map[string]models.MockState, len(m.consumedPersistent))
	for k, v := range m.consumedPersistent {
		out[k] = v
	}
	return out
}

var _ integrations.AbsentPropagatedMatcher = (*MockManager)(nil)
var _ integrations.AbsentVerdictMatcher = (*MockManager)(nil)
var _ integrations.AbsentNamesMatcher = (*MockManager)(nil)
var _ integrations.UncertainAnswerRecorder = (*MockManager)(nil)

type uncertainAnswerBucket struct {
	notices []models.UncertainAnswerNotice
	total   int
	byTest  map[string]int
}

func (b *uncertainAnswerBucket) add(n models.UncertainAnswerNotice) {
	b.total++
	if n.TestName != "" {
		if b.byTest == nil {
			b.byTest = make(map[string]int)
		}
		b.byTest[n.TestName]++
	}
	b.notices = models.AppendUncertainAnswerCapped(b.notices, n, models.MaxUncertainAnswersPerTest)
}

func mergeUncertainCountsMap(a, b map[string]int) map[string]int {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	out := make(map[string]int, len(a)+len(b))
	for k, v := range a {
		if v > 0 {
			out[k] += v
		}
	}
	for k, v := range b {
		if v > 0 {
			out[k] += v
		}
	}
	return out
}

func attachUncertainBucketToMockState(st *models.MockState, b *uncertainAnswerBucket) {
	if st == nil || b == nil || (len(b.notices) == 0 && b.total <= 0) {
		return
	}
	st.UncertainAnswers = models.MergeUncertainAnswersCapped(st.UncertainAnswers, b.notices, models.MaxUncertainAnswersPerTest)
	count := b.total
	if s := models.SumUncertainNoticeCounts(b.notices); count < s {
		count = s
	}
	st.UncertainAnswerCount += count
	if len(b.byTest) > 0 {
		st.UncertainAnswerCounts = mergeUncertainCountsMap(st.UncertainAnswerCounts, b.byTest)
	}
}

func attachUncertainSingleToMockState(st *models.MockState, n models.UncertainAnswerNotice) {
	if st == nil {
		return
	}
	addCnt := models.UncertainNoticeCount(n)
	st.UncertainAnswers = models.AppendUncertainAnswerCapped(st.UncertainAnswers, n, models.MaxUncertainAnswersPerTest)
	st.UncertainAnswerCount += addCnt
	if n.TestName != "" {
		if st.UncertainAnswerCounts == nil {
			st.UncertainAnswerCounts = make(map[string]int)
		}
		st.UncertainAnswerCounts[n.TestName] += addCnt
	}
}

func (m *MockManager) currentOpenTestID() string {
	if snap := m.openTestAbsent.Load(); snap != nil && snap.testID != "" {
		return snap.testID
	}
	if v := m.exactView(); v != nil && v.test != "" {
		return v.test
	}
	return ""
}

// RecordUncertainAnswer implements integrations.UncertainAnswerRecorder.
// Notices are sanitized defensively before storage and attached to the current
// drain's MockState trail so they travel via GetConsumedMocks without bleeding
// into later tests or retaining unbounded per-test state.
func (m *MockManager) RecordUncertainAnswer(notice models.UncertainAnswerNotice) {
	m.RecordUncertainAnswerWithRefTimes(notice, nil)
}

// RecordUncertainAnswerWithRefTimes implements
// integrations.UncertainAnswerRecorderWithRefTimes, preserving caller
// recording reference timestamps during defense-in-depth date sanitization.
func (m *MockManager) RecordUncertainAnswerWithRefTimes(notice models.UncertainAnswerNotice, refTimes []time.Time) {
	clean := integrations.SanitizeUncertainAnswerNoticeAt(notice, refTimes)
	if clean.Field == "" && clean.Reason == "" && clean.Kind == "" && clean.Recorded == "" && clean.Live == "" {
		return
	}
	if clean.TestName == "" {
		clean.TestName = m.currentOpenTestID()
	}
	m.consumedMu.Lock()
	defer m.consumedMu.Unlock()

	if clean.MockName != "" {
		if idx, exists := m.consumedIndex[clean.MockName]; exists {
			attachUncertainSingleToMockState(&m.consumedList[idx], clean)
			return
		}
		if m.uncertainPendingByMock == nil {
			m.uncertainPendingByMock = make(map[string]*uncertainAnswerBucket)
		}
		pb := m.uncertainPendingByMock[clean.MockName]
		if pb == nil {
			pb = &uncertainAnswerBucket{}
			m.uncertainPendingByMock[clean.MockName] = pb
		}
		pb.add(clean)
		return
	}
	if m.uncertainPendingUnattached == nil {
		m.uncertainPendingUnattached = &uncertainAnswerBucket{}
	}
	m.uncertainPendingUnattached.add(clean)
}

// openTestAbsentHeaders is the immutable normalized snapshot of absent
// agent-header and per-test absent-name excusal rules installed for the
// currently open test.
type openTestAbsentHeaders struct {
	testID             string              // open test ID for per-test excusal attribution
	propagated         map[string]string   // propagated: lowercased key -> normalized incoming value
	hopMinted          map[string]string   // hop-minted: lowercased key -> normalized test-response value
	mintedKeys         map[string]struct{} // minted agent keys: lowercased key-only set
	excusedNames       map[string]struct{} // per-test ExcusedAbsentHeaderNames: lowercased key-only set
	tolerateAbsentKeys bool                // Pass-1 guarded absent-header-key fallback tier opt-in (non-proven only)
}

func cloneNoiseMap(src map[string][]string) map[string][]string {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string][]string, len(src))
	for k, v := range src {
		out[k] = slices.Clone(v)
	}
	return out
}

func normalizeAbsentHeaderMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	norm := make(map[string]string, len(in))
	for k, v := range in {
		lk := strings.ToLower(strings.TrimSpace(k))
		nv := integrations.NormalizePropagatedHeaderValue(v)
		if lk == "" || nv == "" || models.IsProtectedHeader(lk) {
			continue
		}
		norm[lk] = nv
	}
	if len(norm) == 0 {
		return nil
	}
	return norm
}

func normalizeAbsentHeaderKeys(in []string) map[string]struct{} {
	if len(in) == 0 {
		return nil
	}
	norm := make(map[string]struct{}, len(in))
	for _, k := range in {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "" || models.IsProtectedHeader(lk) {
			continue
		}
		norm[lk] = struct{}{}
	}
	if len(norm) == 0 {
		return nil
	}
	return norm
}

// SetOpenTestAbsentPropagated replaces the active open-test absent header
// snapshot with only propagated headers (clearing hop-minted and minted agent
// keys). Passing an empty or nil map clears the active snapshot so no absences
// are excused. Protected headers (models.IsProtectedHeader) are always
// dropped fail-closed.
func (m *MockManager) SetOpenTestAbsentPropagated(headers map[string]string) {
	m.SetOpenTestAbsentAgentHeaders(headers, nil, nil)
}

// SetOpenTestAbsentAgentHeaders atomically replaces all three active open-test
// absent agent-header excusal sets (propagated, hop-minted, and key-only minted
// agent keys) and clears any per-test ExcusedAbsentHeaderNames. Passing all
// empty/nil clears the active snapshot so no absences are excused. Protected
// headers (models.IsProtectedHeader) are always dropped fail-closed.
func (m *MockManager) SetOpenTestAbsentAgentHeaders(propagated, hopMinted map[string]string, mintedKeys []string) {
	m.SetOpenTestAbsentHeaderNames("", propagated, hopMinted, mintedKeys, nil)
}

func normalizeExcusedAbsentHeaderNames(in []string) map[string]struct{} {
	if len(in) == 0 {
		return nil
	}
	norm := make(map[string]struct{}, len(in))
	for _, k := range in {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "" || !models.AllowsAbsentHeaderName(lk, nil) {
			continue
		}
		norm[lk] = struct{}{}
	}
	if len(norm) == 0 {
		return nil
	}
	return norm
}

// SetOpenTestAbsentHeaderNames atomically replaces the open test ID, all three
// Rule 1 absent agent-header sets, and the per-test ExcusedAbsentHeaderNames
// set, leaving TolerateAbsentHeaderKeys disabled. Passing empty testID and all
// empty/nil clears the active snapshot. Rule 1 fields drop
// models.IsProtectedHeader fail-closed; per-test ExcusedAbsentHeaderNames
// drops any name refused by models.AllowsAbsentHeaderName fail-closed.
func (m *MockManager) SetOpenTestAbsentHeaderNames(testID string, propagated, hopMinted map[string]string, mintedKeys, excusedNames []string) {
	m.SetOpenTestAbsentHeaderRules(testID, propagated, hopMinted, mintedKeys, excusedNames, false)
}

// SetOpenTestAbsentHeaderRules atomically replaces the open test ID, all three
// Rule 1 absent agent-header sets, per-test ExcusedAbsentHeaderNames, and
// TolerateAbsentHeaderKeys (always forced false when KEPLOY_PROVEN=1).
// Passing empty testID, all empty/nil, and tolerateAbsentKeys=false clears the
// active snapshot. Rule 1 fields drop models.IsProtectedHeader fail-closed;
// per-test ExcusedAbsentHeaderNames drops any name refused by
// models.AllowsAbsentHeaderName fail-closed.
func (m *MockManager) SetOpenTestAbsentHeaderRules(testID string, propagated, hopMinted map[string]string, mintedKeys, excusedNames []string, tolerateAbsentKeys bool) {
	testID = strings.TrimSpace(testID)
	prop := normalizeAbsentHeaderMap(propagated)
	hop := normalizeAbsentHeaderMap(hopMinted)
	minted := normalizeAbsentHeaderKeys(mintedKeys)
	excused := normalizeExcusedAbsentHeaderNames(excusedNames)
	tolerate := tolerateAbsentKeys && !provenswitch.On()
	if testID != "" {
		m.consumedMu.Lock()
		delete(m.excusedAbsentNamesByTest, testID)
		m.consumedMu.Unlock()
	}
	if testID == "" && len(prop) == 0 && len(hop) == 0 && len(minted) == 0 && len(excused) == 0 && !tolerate {
		m.openTestAbsent.Store(nil)
		return
	}
	m.openTestAbsent.Store(&openTestAbsentHeaders{
		testID:             testID,
		propagated:         prop,
		hopMinted:          hop,
		mintedKeys:         minted,
		excusedNames:       excused,
		tolerateAbsentKeys: tolerate,
	})
}

// TolerateAbsentHeaderKeys implements integrations.Pass1AbsentTolerator.
// Pure read: returns true only when KEPLOY_PROVEN is off, the open test
// snapshot opted into TolerateAbsentHeaderKeys, and a test window is active.
func (m *MockManager) TolerateAbsentHeaderKeys() bool {
	if provenswitch.On() {
		return false
	}
	snap := m.openTestAbsent.Load()
	if snap == nil || !snap.tolerateAbsentKeys {
		return false
	}
	return m.IsTestWindowActive()
}

var _ integrations.Pass1AbsentTolerator = (*MockManager)(nil)

// HeaderPreferencePairs implements integrations.HeaderPreferencePairStore,
// returning the set-scoped models.HeaderPreferencePairs table shared across
// HTTP/1.1, HTTP/2, and gRPC.
func (m *MockManager) HeaderPreferencePairs() *models.HeaderPreferencePairs {
	if p := m.loginPairs.Load(); p != nil {
		return p
	}
	fresh := models.NewHeaderPreferencePairs()
	if m.loginPairs.CompareAndSwap(nil, fresh) {
		return fresh
	}
	return m.loginPairs.Load()
}

var _ integrations.HeaderPreferencePairStore = (*MockManager)(nil)

// AbsentVerdict implements integrations.AbsentVerdictMatcher.
// Pure read: never mutates MockState and enforces models.IsProtectedHeader
// fail-closed. A key marked in mk.Spec.Metadata["propagated_headers"] or
// mk.Spec.Metadata["hop_minted_headers"] that is NOT excused by Rule 1 returns
// AbsentVerdictRefused so downstream per-test or requestheader bucket excusals
// never override Rule 1's refusal.
func (m *MockManager) AbsentVerdict(mk *models.Mock) func(key, recVal string) integrations.AbsentHeaderVerdict {
	if mk == nil {
		return nil
	}
	snap := m.openTestAbsent.Load()
	hasRule1Snap := snap != nil && (len(snap.propagated) > 0 || len(snap.hopMinted) > 0 || len(snap.mintedKeys) > 0)
	var rawProp, rawHop string
	if mk.Spec.Metadata != nil {
		rawProp = mk.Spec.Metadata[models.MetadataPropagatedHeaders]
		rawHop = mk.Spec.Metadata[models.MetadataHopMintedHeaders]
	}
	if rawProp == "" && rawHop == "" && !hasRule1Snap {
		return nil
	}
	var markedProp, markedHop map[string]struct{}
	if rawProp != "" {
		markedProp = integrations.ParsePropagatedHeaderKeys(rawProp)
	}
	if rawHop != "" {
		markedHop = integrations.ParsePropagatedHeaderKeys(rawHop)
	}
	if len(markedProp) == 0 && len(markedHop) == 0 && !hasRule1Snap {
		return nil
	}
	return func(key, recVal string) integrations.AbsentHeaderVerdict {
		lk := strings.ToLower(strings.TrimSpace(key))
		if lk == "" {
			return integrations.AbsentVerdictNotGoverned
		}
		_, isProp := markedProp[lk]
		_, isHop := markedHop[lk]
		if models.IsProtectedHeader(lk) {
			if isProp || isHop {
				return integrations.AbsentVerdictRefused
			}
			return integrations.AbsentVerdictNotGoverned
		}
		if snap != nil {
			if isProp && len(snap.propagated) > 0 {
				if openVal, ok := snap.propagated[lk]; ok && openVal == integrations.NormalizePropagatedHeaderValue(recVal) {
					return integrations.AbsentVerdictExcused
				}
			}
			if isHop && len(snap.hopMinted) > 0 {
				if openVal, ok := snap.hopMinted[lk]; ok && openVal == integrations.NormalizePropagatedHeaderValue(recVal) {
					return integrations.AbsentVerdictExcused
				}
			}
			if len(snap.mintedKeys) > 0 {
				if _, ok := snap.mintedKeys[lk]; ok {
					return integrations.AbsentVerdictExcused
				}
			}
		}
		if isProp || isHop {
			return integrations.AbsentVerdictRefused
		}
		return integrations.AbsentVerdictNotGoverned
	}
}

// HasAbsentNames implements integrations.AbsentNamesMatcher.
// Cheap atomic check so the default path skips absent-name lookups entirely.
func (m *MockManager) HasAbsentNames() bool {
	snap := m.openTestAbsent.Load()
	return snap != nil && len(snap.excusedNames) > 0
}

// AbsentNameOK implements integrations.AbsentNamesMatcher.
// Pure read: never mutates state and enforces models.AllowsAbsentHeaderName
// fail-closed.
func (m *MockManager) AbsentNameOK(key string) bool {
	snap := m.openTestAbsent.Load()
	if snap == nil || len(snap.excusedNames) == 0 {
		return false
	}
	lk := strings.ToLower(strings.TrimSpace(key))
	if lk == "" || !models.AllowsAbsentHeaderName(lk, nil) {
		return false
	}
	_, ok := snap.excusedNames[lk]
	return ok
}

// RecordExcusedAbsentHeaderNames implements integrations.AbsentNamesMatcher.
// Records excusals at serve time keyed by the open test's ID (not cumulative
// consumed-mock state) and flags the served mock ServedWithHeaderExcusal.
func (m *MockManager) RecordExcusedAbsentHeaderNames(mk *models.Mock, excusals []models.ExcusedAbsentHeader) {
	clean := integrations.MergeExcusedAbsentHeaderEntries(nil, excusals)
	if len(clean) == 0 {
		return
	}
	testID := ""
	if snap := m.openTestAbsent.Load(); snap != nil {
		testID = snap.testID
	}
	m.consumedMu.Lock()
	defer m.consumedMu.Unlock()
	if m.excusedAbsentNamesByTest == nil {
		m.excusedAbsentNamesByTest = make(map[string][]models.ExcusedAbsentHeader)
	}
	m.excusedAbsentNamesByTest[testID] = integrations.MergeExcusedAbsentHeaderEntries(m.excusedAbsentNamesByTest[testID], clean)
	if mk == nil || mk.Name == "" {
		return
	}
	if idx, exists := m.consumedIndex[mk.Name]; exists {
		m.consumedList[idx].ServedWithHeaderExcusal = true
	}
}

// DrainExcusedAbsentHeaderNames returns and deletes the absent-header-name
// excusals recorded for testID at excusal time.
func (m *MockManager) DrainExcusedAbsentHeaderNames(testID string) []models.ExcusedAbsentHeader {
	testID = strings.TrimSpace(testID)
	m.consumedMu.Lock()
	defer m.consumedMu.Unlock()
	if len(m.excusedAbsentNamesByTest) == 0 {
		return nil
	}
	entries := m.excusedAbsentNamesByTest[testID]
	delete(m.excusedAbsentNamesByTest, testID)
	if len(entries) == 0 {
		return nil
	}
	return slices.Clone(entries)
}

// AbsentOK implements integrations.AbsentPropagatedMatcher.
// Pure read: never mutates MockState and enforces models.IsProtectedHeader
// fail-closed. Returns true for an absent recorded header (inRec && !inLive)
// when it is not protected and satisfies any of:
//   - marked in mk.Spec.Metadata["propagated_headers"] and value-matches
//     openTestAbsent.propagated;
//   - marked in mk.Spec.Metadata["hop_minted_headers"] and value-matches
//     openTestAbsent.hopMinted;
//   - key is present in openTestAbsent.mintedKeys (key-only minted agent key).
func (m *MockManager) AbsentOK(mk *models.Mock) func(key, recVal string) bool {
	if mk == nil {
		return nil
	}
	snap := m.openTestAbsent.Load()
	if snap == nil || (len(snap.propagated) == 0 && len(snap.hopMinted) == 0 && len(snap.mintedKeys) == 0) {
		return nil
	}
	var markedProp, markedHop map[string]struct{}
	if mk.Spec.Metadata != nil {
		if len(snap.propagated) > 0 {
			markedProp = integrations.ParsePropagatedHeaderKeys(mk.Spec.Metadata[models.MetadataPropagatedHeaders])
		}
		if len(snap.hopMinted) > 0 {
			markedHop = integrations.ParsePropagatedHeaderKeys(mk.Spec.Metadata[models.MetadataHopMintedHeaders])
		}
	}
	if len(markedProp) == 0 && len(markedHop) == 0 && len(snap.mintedKeys) == 0 {
		return nil
	}
	return func(key, recVal string) bool {
		lk := strings.ToLower(strings.TrimSpace(key))
		if lk == "" || models.IsProtectedHeader(lk) {
			return false
		}
		if len(markedProp) > 0 {
			if _, marked := markedProp[lk]; marked {
				if openVal, ok := snap.propagated[lk]; ok && openVal == integrations.NormalizePropagatedHeaderValue(recVal) {
					return true
				}
			}
		}
		if len(markedHop) > 0 {
			if _, marked := markedHop[lk]; marked {
				if openVal, ok := snap.hopMinted[lk]; ok && openVal == integrations.NormalizePropagatedHeaderValue(recVal) {
					return true
				}
			}
		}
		if len(snap.mintedKeys) > 0 {
			if _, ok := snap.mintedKeys[lk]; ok {
				return true
			}
		}
		return false
	}
}

// RecordServedAbsentExcused implements integrations.AbsentPropagatedMatcher.
// It deduplicates and sorts keys and attaches them to the MockState trail for
// the served mock (reflected in both GetConsumedMocks and GET /mock/served).
func (m *MockManager) RecordServedAbsentExcused(mk *models.Mock, keys []string) {
	if mk == nil || mk.Name == "" || len(keys) == 0 {
		return
	}
	clean := integrations.MergeExcusedAbsentHeaders(nil, keys)
	if len(clean) == 0 {
		return
	}
	m.consumedMu.Lock()
	defer m.consumedMu.Unlock()
	if m.excusedAbsentByMock == nil {
		m.excusedAbsentByMock = make(map[string][]string)
	}
	merged := integrations.MergeExcusedAbsentHeaders(m.excusedAbsentByMock[mk.Name], clean)
	m.excusedAbsentByMock[mk.Name] = merged
	if idx, exists := m.consumedIndex[mk.Name]; exists {
		m.consumedList[idx].ExcusedAbsentHeaders = slices.Clone(merged)
	}
	if m.consumedPersistent != nil {
		if st, exists := m.consumedPersistent[mk.Name]; exists {
			st.ExcusedAbsentHeaders = slices.Clone(merged)
			m.consumedPersistent[mk.Name] = st
		}
	}
}

// GetMySQLCounts computes counts of MySQL mocks.
// Uses the per-kind unfiltered tree if available, otherwise falls back
// to scanning the legacy unfiltered tree.
func (m *MockManager) GetMySQLCounts() (total, config, data int) {
	// Fast path: snapshot the per-kind tree pointer under lock
	m.treesMu.RLock()
	tree := m.unfilteredByKind[models.MySQL]
	m.treesMu.RUnlock()

	if tree != nil {
		tree.rangeValues(func(v interface{}) bool {
			mock, ok := v.(*models.Mock)
			if !ok || mock == nil {
				return true
			}
			total++
			// Read the typed Lifetime with a raw-tag fallback so
			// mocks that reach the pool without DeriveLifetime
			// populating Lifetime still classify correctly. Same
			// semantic as the pre-unification "type == config" read.
			isSession := mock.TestModeInfo.Lifetime == models.LifetimeSession ||
				(mock.TestModeInfo.Lifetime == models.LifetimePerTest &&
					mock.Spec.Metadata != nil &&
					mock.Spec.Metadata["type"] == "config")
			if isSession {
				config++
			} else {
				data++
			}
			return true
		})
		return
	}

	// Fallback: legacy scan of the combined tree
	m.treesMu.RLock()
	legacyTree := m.unfiltered
	m.treesMu.RUnlock()
	legacyTree.rangeValues(func(v interface{}) bool {
		mock, ok := v.(*models.Mock)
		if !ok || mock == nil || mock.Kind != models.MySQL {
			return true
		}
		total++
		if mock.Spec.Metadata != nil && mock.Spec.Metadata["type"] == "config" {
			config++
		} else {
			data++
		}
		return true
	})
	return
}

// fileCarryOver updates the carry-over tier for the window that starts at
// start, right after the per-test and session trees were swapped. Caller holds
// swapMu. Returns the kinds whose carry-over contents changed.
//
//   - A pass that goes back to an earlier window (a retry cycle, the deferred
//     streaming tests) starts the tier over: CarryOverLoadRange has told the
//     agent to reload from the set's start, and the reload is filtered by what
//     was consumed.
//   - The registered mocks the closing window's per-test tree still holds
//     (unconsumed) and those the agent passed outside this window (carryIn)
//     are offered, if reachable from this window: the release window of their
//     recorded time minus models.CarryOverLookahead has started.
//   - A mock the new per-test tree holds is served from there, so it leaves
//     (or never enters) the tier.
//   - A mock the session tree also holds (lax mode promotes out-of-window
//     per-test mocks there) is reachable already and is not duplicated.
func (m *MockManager) fileCarryOver(oldPerTest *TreeDb, carryIn, newPerTest []*models.Mock, start time.Time) map[models.Kind]struct{} {
	changed := map[models.Kind]struct{}{}
	if !m.carryLastStart.IsZero() && start.Before(m.carryLastStart) {
		for _, mk := range m.carry.snapshot("") {
			changed[mk.Kind] = struct{}{}
		}
		m.carry.reset()
		m.exact.piiMaskedCarry.Store(nil)
		m.carryLoadedTo = time.Time{}
	}
	sched := m.recordedWindows.Load()
	defer func() {
		m.carryLastStart = start
		if sched.Len() > 0 {
			m.carryLoadedTo = carryLoadHorizon(sched, start)
		}
	}()

	var candidates []*models.Mock
	offer := func(mk *models.Mock) {
		if mk == nil || !models.IsCarryOver(mk) {
			return
		}
		if carryReachable(sched, mk.Spec.ReqTimestampMock, start) {
			candidates = append(candidates, mk)
		}
	}
	if oldPerTest != nil {
		oldPerTest.rangeValues(func(v interface{}) bool {
			if mk, ok := v.(*models.Mock); ok {
				offer(mk)
			}
			return true
		})
	}
	for _, mk := range carryIn {
		offer(mk)
	}

	inTree := map[carryKey]struct{}{}
	for _, mk := range newPerTest {
		if mk != nil && models.IsCarryOver(mk) {
			inTree[carryKeyOf(mk)] = struct{}{}
		}
	}
	if len(candidates) > 0 {
		// Lax mode: skip what the session tree already serves.
		kinds := map[models.Kind]struct{}{}
		for _, mk := range candidates {
			kinds[mk.Kind] = struct{}{}
		}
		m.treesMu.RLock()
		for k := range kinds {
			if tree := m.unfilteredByKind[k]; tree != nil {
				tree.rangeValues(func(v interface{}) bool {
					if mk, ok := v.(*models.Mock); ok && mk != nil && mk.TestModeInfo.Lifetime == models.LifetimePerTest {
						inTree[carryKeyOf(mk)] = struct{}{}
					}
					return true
				})
			}
		}
		m.treesMu.RUnlock()
	}
	if len(candidates) == 0 && len(inTree) == 0 {
		return changed
	}

	res := m.carry.file(candidates, inTree)
	m.refreshCarryPIIMasked()
	for k := range res.kinds {
		changed[k] = struct{}{}
	}
	if res.leftOut > 0 {
		runTotal := m.carryRunCounter().Add(int64(res.leftOut))
		if m.logger != nil {
			m.logger.Debug("carry-over tier is full; mocks left out",
				zap.Int("leftOut", res.leftOut),
				zap.Int("leftOutThisSet", res.leftOutTotal),
				zap.Int64("leftOutRunTotal", runTotal),
				zap.Int("held", res.heldCount),
				zap.Int("heldBytes", res.heldBytes),
				zap.Int("capBytes", effectiveCarryOverCapBytes()),
				zap.Time("windowStart", start),
			)
		}
	}
	return changed
}

func (m *MockManager) carryRunCounter() *atomic.Int64 {
	if m.carryRunLeftOutShared != nil {
		return m.carryRunLeftOutShared
	}
	return &m.carryRunLeftOutOwn
}

// shareCarryOverOverflow points a worker manager at parent's run-wide
// carry-over overflow counter so worker overflows accumulate into parent and
// only parent emits the single end-of-run Warn. Must be called before staging
// or publishing the worker manager.
func (m *MockManager) shareCarryOverOverflow(parent *MockManager) {
	if m == nil || parent == nil || m == parent {
		return
	}
	m.carryRunLeftOutShared = parent.carryRunCounter()
}

// LogCarryOverOverflowSummary emits at most one Warn per agent run when the
// carry-over tier byte cap left mocks out during the run, reporting the
// run-wide total and the env var that raises the cap. Worker managers that
// share the run manager's counter (shareCarryOverOverflow) suppress their own
// Warn so closing workers never splits or duplicates the run-end summary.
func (m *MockManager) LogCarryOverOverflowSummary() {
	if m == nil || m.logger == nil || m.carryRunLeftOutShared != nil {
		return
	}
	counter := m.carryRunCounter()
	if counter.Load() <= 0 {
		return
	}
	m.carryWarnEmitted.Do(func() {
		m.logger.Warn("carry-over tier is full: mocks the application may publish outside their own test window "+
			"were left out in recorded order during this run; a test that consumes one late may miss it. "+
			"The held mocks are ones earlier tests left unconsumed",
			zap.Int64("leftOut", counter.Load()),
			zap.Int("capBytes", effectiveCarryOverCapBytes()),
			zap.String("next_step", "check why earlier tests left carry-over mocks unconsumed, or set "+carryOverCapEnv+" (default 16) to raise the carry-over tier cap"))
	})
}

// findEvictedCarryOver returns the exact evicted mock ID from the carry-over
// tier when r.ClosestMock matches an entry in the eviction record.
func (m *MockManager) findEvictedCarryOver(r *models.MockMismatchReport) string {
	if m == nil || m.carry == nil {
		return ""
	}
	return m.carry.matchEvicted(r)
}

// isCarryOverCandidate reports whether a mock mismatch report's closest
// candidate is a carry-over mock currently held in the carry-over tier or
// already consumed from it via carry.take in the current staging epoch.
// Because only mocks satisfying models.IsCarryOver enter the carry-over tier,
// this is strictly mock-level (unlike kind-level MockState.CarryOver). In
// non-exact mode, an asynchronous carry-over publish (such as a Pulsar
// follow-up SEND triggered by a pushed MESSAGE) that misses in the gap after
// CloseActiveTestWindow stays attributed to the next running test rather than
// being reclassified as a cut-off post-response tail.
func (m *MockManager) isCarryOverCandidate(r *models.MockMismatchReport) bool {
	if m == nil || r == nil || r.ClosestMock == "" || !models.CarryOverRegistered() || m.carry == nil {
		return false
	}
	return m.carry.hasOrTakenName(r.ClosestMock)
}

// ArmSetFence tells the manager that the session ResetForReplaySession just
// reset starts a test set of the replay (models.OutgoingOptions.StartsTestSet),
// not a re-registration of the current set with an agent the replay took for
// replaced. The set's boundary staging then drops what was consumed before it
// and not drained: the previous set's pool's consumes, under that set's mock
// names, which every set numbers afresh, so a drain must never hand them to
// this one (a Deleted mock-7 there drops this set's unrelated mock-7 from
// every load). Until that staging installs the set's pool, whatever the app
// consumes is still of the previous one. A re-registration arms nothing: it
// comes before any of the set's tests, and what the app consumed as it
// started is the set's own.
func (m *MockManager) ArmSetFence() {
	m.swapMu.Lock()
	m.setFence = true
	m.swapMu.Unlock()
}

// dropPreviousSetConsumes starts a new set generation and empties what the
// previous set's pool was consumed of and nobody drained, at a fenced set
// boundary (ArmSetFence), right before the staging publishes the new trees:
// the consumes not drained yet, the agent-owned history a session that
// outlived the reset kept adding to, and bootTaken. The generation moves
// under consumedMu, with the drop, so a consume of the previous set's pool
// flags before both or is refused after (flagMockAsUsed). Caller holds
// swapMu; consumedMu and bootTakenMu are leaves.
func (m *MockManager) dropPreviousSetConsumes() {
	// The previous set's ownership summary, if its end read never said it,
	// and the next set's counts from nothing.
	m.sayOwnership(true)
	m.consumedMu.Lock()
	// The answered log follows the generation (answeredLog.fence); its
	// lock is a leaf.
	m.answered.fence(m.setGen.Add(1))
	// What was kept of the previous set's learning is not this set's.
	m.exact.kept.set(nil, false)
	dropped := len(m.consumedList)
	m.consumedList = m.consumedList[:0]
	m.consumedIndex = make(map[string]int)
	m.dropAnsweredInLocked()
	if m.consumedPersistent != nil {
		m.consumedPersistent = make(map[string]models.MockState)
	}
	m.excusedAbsentByMock = nil
	m.excusedAbsentNamesByTest = nil
	m.uncertainPendingByMock = nil
	m.uncertainPendingUnattached = nil
	m.openTestAbsent.Store(nil)
	// What the previous set's calls taught its recordings is not this
	// set's: recordings' names restart in each set. Its count is said
	// first, if no read of the round's learning said it.
	m.learnedElsewhere = nil
	unsaid := m.unsaidElsewhereCounts()
	m.elsewhereCounts, m.elsewhereCounted, m.elsewhereSaid = nil, 0, 0
	m.consumedMu.Unlock()
	m.sayElsewhereCounts(unsaid)
	m.bootTakenMu.Lock()
	m.bootTaken = nil
	m.bootTakenMu.Unlock()
	if dropped > 0 && m.logger != nil {
		m.logger.Debug("a new test set's staging dropped the consumes the previous set's pool was not drained of; they were the previous set's",
			zap.Int("dropped", dropped))
	}
}

// takeBootOnce records the consume of a carry-over mock the app made as it
// started (bootTaken), and reports whether it is the first: another is
// refused, and so is one of a mock pooled for an earlier set.
func (m *MockManager) takeBootOnce(mk *models.Mock) bool {
	k := carryKeyOf(mk)
	m.bootTakenMu.Lock()
	defer m.bootTakenMu.Unlock()
	// One pooled for an earlier set records nothing: the fence moves the
	// generation before it empties bootTaken.
	if g := mk.TestModeInfo.StagedSet; g != 0 && g != m.setGen.Load() {
		return false
	}
	if _, taken := m.bootTaken[k]; taken {
		return false
	}
	if m.bootTaken == nil {
		m.bootTaken = make(map[carryKey]struct{})
	}
	m.bootTaken[k] = struct{}{}
	return true
}

// bootConsumed reports whether the app consumed mk, a carry-over mock, as it
// started (bootTaken).
func (m *MockManager) bootConsumed(mk *models.Mock) bool {
	m.bootTakenMu.Lock()
	defer m.bootTakenMu.Unlock()
	_, taken := m.bootTaken[carryKeyOf(mk)]
	return taken
}

// forgetBootTaken forgets the startup consumes of the named mocks
// (RestartExactKey: a retried package's pool is served afresh).
func (m *MockManager) forgetBootTaken(names []string) {
	if len(names) == 0 {
		return
	}
	set := make(map[string]struct{}, len(names))
	for _, n := range names {
		set[n] = struct{}{}
	}
	m.bootTakenMu.Lock()
	for k := range m.bootTaken {
		if _, ok := set[k.name]; ok {
			delete(m.bootTaken, k)
		}
	}
	m.bootTakenMu.Unlock()
}

// isBootSingleConsume reports whether mk is a per-test mock that the
// application must consume at most once when served before the first test:
// registered carry-over mocks (models.IsCarryOver) and broker message
// deliveries (models.IsMessageDelivery, e.g. SQS ReceiveMessage with Messages,
// Kafka Fetch with records).
func isBootSingleConsume(mk *models.Mock) bool {
	return models.IsCarryOver(mk) || models.IsMessageDelivery(mk)
}

// withoutBootCarry is mocks less the carry-over mocks and message deliveries
// the app consumed as it started (bootTaken); mocks itself when there are none.
func (m *MockManager) withoutBootCarry(mocks []*models.Mock) []*models.Mock {
	m.bootTakenMu.Lock()
	defer m.bootTakenMu.Unlock()
	if len(m.bootTaken) == 0 {
		return mocks
	}
	out := make([]*models.Mock, 0, len(mocks))
	for _, mk := range mocks {
		if mk != nil && isBootSingleConsume(mk) {
			if _, taken := m.bootTaken[carryKeyOf(mk)]; taken {
				continue
			}
		}
		out = append(out, mk)
	}
	return out
}

// stagingCarryOverRange is CarryOverLoadRange for a set's staging call, before
// its app starts: the app's startup is the window then. A carry-over mock
// recorded at t is reachable from it while the release window of
// t - models.CarryOverLookahead is the startup band, before the set's first
// recorded window: up to carryLoadHorizon of a start before every window,
// the first window's start plus the lookahead, that end excluded. It is
// loaded from the startup cutoff on: those recorded before the cutoff are in
// the startup band the staging reads anyway. The cutoff and windows are the
// set's as seeded for it (cutoffSeeded, windowsSeeded) while its staging has
// not installed them, else the installed ones (a set staged again). ok is
// false with no recorded windows, no cutoff, or an empty range.
func (m *MockManager) stagingCarryOverRange() (from, to time.Time, ok bool) {
	m.swapMu.RLock()
	cutoff, sched := m.firstWindowStart, m.recordedWindows.Load()
	if m.boundaryPending {
		cutoff, sched = m.cutoffSeeded, m.windowsSeeded
	}
	m.swapMu.RUnlock()
	if sched.Len() == 0 || cutoff.IsZero() {
		return time.Time{}, time.Time{}, false
	}
	to = carryLoadHorizon(sched, models.BaseTime)
	if to.Before(cutoff) {
		return time.Time{}, time.Time{}, false
	}
	return cutoff, to, true
}

// carryLoadHorizon is the latest recorded time a registered mock can have and
// still be reachable while the window that starts at start is current.
func carryLoadHorizon(sched *models.WindowSchedule, start time.Time) time.Time {
	h, bounded := sched.ReleaseHorizon(start)
	if !bounded {
		return maxRecordedTime
	}
	return h.Add(models.CarryOverLookahead)
}

// maxRecordedTime stands for "no upper bound" in a load range; its UnixNano is
// representable.
var maxRecordedTime = time.Unix(0, math.MaxInt64)

// CarryOverLoadRange tells the agent which recorded-time range of carry-over
// mocks (models.IsCarryOver: RegisterCarryOver, a StagingRelease need) to load, beside the window's own mocks,
// for the window that starts at start: from where the previous window's load
// ended (or from the set's start, on the first window of a pass or when a
// pass goes back to an earlier window) up to the latest recorded time this
// window makes reachable. The loaded mocks are passed to SetMocksWithWindow
// in the filtered slice like any other; this manager files the out-of-window
// ones into the carry-over tier and advances the range.
//
// ok is false when there is nothing to load: no registered kind, no recorded
// windows (the replayer did not send them), or an empty range. A staging call
// (start at models.BaseTime) loads what the app's startup reaches
// (stagingCarryOverRange).
func (m *MockManager) CarryOverLoadRange(start time.Time) (from, to time.Time, ok bool) {
	if !models.CarryOverRegistered() || start.IsZero() {
		return time.Time{}, time.Time{}, false
	}
	if start.Equal(models.BaseTime) {
		return m.stagingCarryOverRange()
	}
	sched := m.recordedWindows.Load()
	if sched.Len() == 0 {
		return time.Time{}, time.Time{}, false
	}
	m.swapMu.RLock()
	cutoff, last, loaded := m.firstWindowStart, m.carryLastStart, m.carryLoadedTo
	m.swapMu.RUnlock()
	switch {
	case !loaded.IsZero() && !start.Before(last):
		from = loaded
	case !cutoff.IsZero():
		from = cutoff
	default:
		from = sched.Window(0).Start
	}
	to = carryLoadHorizon(sched, start)
	if to.Before(from) {
		return time.Time{}, time.Time{}, false
	}
	return from, to, true
}

// GetCarryOverMocks returns the carry-over tier (see RegisterCarryOver and
// models.StagingRelease) in recorded order: carry-over mocks reachable outside
// their own window. A parser serves them after the running test's own mocks
// and consumes them through DeleteFilteredMock. Empty while nothing is
// registered.
func (m *MockManager) GetCarryOverMocks() ([]*models.Mock, error) {
	return m.getCarryOverMocksIn(m.exactView())
}

// getCarryOverMocksIn is GetCarryOverMocks read in v: the view in force, or the view a call held to
// its mark was read in (heldScope.readView); nil with exact serving off.
func (m *MockManager) getCarryOverMocksIn(v *exactView) ([]*models.Mock, error) {
	return m.filterCarryOverForView(v, m.carry.snapshot("")), nil
}

// GetCarryOverMocksByKind is GetCarryOverMocks for one kind.
func (m *MockManager) GetCarryOverMocksByKind(kind models.Kind) ([]*models.Mock, error) {
	return m.getCarryOverMocksByKindIn(m.exactView(), kind)
}

// getCarryOverMocksByKindIn is GetCarryOverMocksByKind read in v: the view in force, or the view a call held to
// its mark was read in (heldScope.readView); nil with exact serving off.
func (m *MockManager) getCarryOverMocksByKindIn(v *exactView, kind models.Kind) ([]*models.Mock, error) {
	return m.filterCarryOverForView(v, m.carry.snapshot(kind)), nil
}

// filterCarryOverForView keeps carried-over mocks visible to v: entries v
// shows directly (ordered through v.keep for background/gap ordering) plus
// unconsumed models.IsCarryOver mocks carried forward from earlier closed
// exact tests, excluding mocks owned by v itself, replaced, claimed, or
// already spent.
func (m *MockManager) filterCarryOverForView(v *exactView, in []*models.Mock) []*models.Mock {
	if v == nil || len(in) == 0 {
		return in
	}
	out := v.keep(in)
	if v.staging {
		return out
	}
	windowed := v.test != ""
	for _, mk := range in {
		if mk == nil || v.shows(mk) || !models.IsCarryOver(mk) {
			continue
		}
		if _, own := v.index[mk.Name]; own {
			continue
		}
		if _, replaced := v.sourcesReplaced[mk.Name]; replaced {
			continue
		}
		if m.exact.claims.isClaimed(v.installed.Epoch, mk.Name) || m.bootConsumed(mk) {
			continue
		}
		if v.spentIn(mk.Name) || v.spentOutsideIn(mk.Name, windowed) {
			continue
		}
		out = append(out, v.learned(mk))
	}
	return out
}

// consumedOutOfWindow reports whether a per-test mock that marks so
// (models.MarksOutOfWindow: any of a RegisterCarryOver kind, those a
// StagingRelease need declares) is being consumed while a window that does not
// contain it is current — a server push delivered after its window, consumed
// through MarkMockAsUsed. A call in flight when the current window's test
// began (models.InFlightEligible, sent in the gap before it and answered at
// or after its start) is that window's, as its tier holds it: whichever door
// consumes it, it is mapped to that test.
func (m *MockManager) consumedOutOfWindow(mock models.Mock) bool {
	if !models.MarksOutOfWindow(&mock) {
		return false
	}
	req := mock.Spec.ReqTimestampMock
	if req.IsZero() {
		return false
	}
	start, end := m.CurrentTestWindow()
	if start.IsZero() || end.IsZero() {
		return false
	}
	if place := models.PlaceOf(&mock); !place.Before(start) && !place.After(end) {
		return false
	}
	from, ok := m.testWindows.Load().GapBefore(start)
	return !inFlightAtStart(&mock, req, mock.Spec.ResTimestampMock, from, start, ok)
}

// inFlightAtStart reports whether mk, its request recorded at req and its
// response at res, was in flight when the test whose window starts at start
// began: a per-test call the in-flight rule is for (models.InFlightEligible),
// sent in the gap before the window (gapFrom, hasGap: the recorded windows'
// models.WindowSchedule.GapBefore(start)) and answered at or after its start
// (models.SentInGapAnsweredBy). It is that test's own. One rule for what the
// windowed read serves (GetFilteredMocksInWindow), what the open test owns
// (OwnedByOpenTest) and what consumes out of no window (consumedOutOfWindow);
// the staging files the window's tier by the agent's serve decision
// (pkg.StageInWindow), whose in-flight rule is this one.
//
// The times are looked at first: a reader asks of every mock it holds, and
// InFlightEligible may derive a copy's lifetime.
func inFlightAtStart(mk *models.Mock, req, res, gapFrom, start time.Time, hasGap bool) bool {
	return hasGap && models.SentInGapAnsweredBy(req, res, gapFrom, start) && models.InFlightEligible(mk)
}
