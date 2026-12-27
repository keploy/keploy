package integrations

import (
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

// OutsideEveryTestRecordingChecker is an optional MockMemDb capability
// reporting whether a candidate recording mk was recorded outside every test
// (startup, pool, worker scope, between-test gap, or unowned by any test)
// rather than belonging to the open test or another test in the recording.
type OutsideEveryTestRecordingChecker interface {
	IsOutsideEveryTestRecording(mk *models.Mock) bool
}

// OpenTestChecker is an optional MockMemDb capability reporting whether the
// call's view is currently inside an open test (including per-PID worker
// scopes in scoped mock replay where the underlying manager's global window
// flag is false).
type OpenTestChecker interface {
	InOpenTest() bool
}

// BeforeFirstTestChecker is an optional MockMemDb capability reporting whether
// the call's view is strictly before the first test (or test scope) has begun
// in the current test set (app-start phase only -- never inside a test and
// never in a gap after any test has started).
type BeforeFirstTestChecker interface {
	BeforeFirstTest() bool
}

// RecordingUsedChecker is an optional MockMemDb capability reporting whether
// candidate recording mk has already been used in the current view/scope
// (through a delete door, a keeping door, or an outside-pool consume).
type RecordingUsedChecker interface {
	IsRecordingUsed(mk *models.Mock) bool
}

// StrictMockWindowOptOutChecker is an optional MockMemDb capability reporting
// whether the current test set opted out of strict mock-window containment
// (test.strictMockWindow: false or KEPLOY_STRICT_MOCK_WINDOW=0). Such a set
// keeps the legacy matching completely and bypasses this guard entrance.
type StrictMockWindowOptOutChecker interface {
	StrictMockWindowOptedOut() bool
}

// OpenTestConcurrentCandidateChecker is an optional MockMemDb capability
// reporting whether mk is present in the currently open test's view solely as a
// shared Concurrent candidate (ExactServing.Concurrent, not directly owned by
// the open test). Implemented by MockManager, heldScope, and scopedMockDb.
type OpenTestConcurrentCandidateChecker interface {
	IsOpenTestConcurrentCandidate(mk *models.Mock) bool
}

// OpenTestWindowIndexChecker is an optional MockMemDb capability reporting the
// open test's recorded window index (equal to its present pause index) and
// recorded window end time pinned to the call's read view.
type OpenTestWindowIndexChecker interface {
	OpenTestPauseContext() (pauseIdx int, winEnd time.Time, ok bool)
}

// IsOpenTestConcurrentCandidate reports whether mk is present in db's open test
// view solely as a shared Concurrent candidate (not directly owned by the open
// test). Unwraps BaseMockDb wrappers when needed.
func IsOpenTestConcurrentCandidate(db MockMemDb, mk *models.Mock) bool {
	if db == nil || mk == nil {
		return false
	}
	for cur := db; cur != nil; {
		if c, ok := cur.(OpenTestConcurrentCandidateChecker); ok {
			return c.IsOpenTestConcurrentCandidate(mk)
		}
		b, ok := cur.(interface{ BaseMockDb() MockMemDb })
		if !ok {
			break
		}
		next := b.BaseMockDb()
		if next == cur {
			break
		}
		cur = next
	}
	return mk.TestModeInfo.Concurrent && inOpenTestForOutsideGuard(db)
}

func openTestPauseContextOf(db MockMemDb) (pauseIdx int, winEnd time.Time, sched *models.WindowSchedule, ok bool) {
	if db == nil {
		return -1, time.Time{}, nil, false
	}
	_, sched, hasSched := CurrentPauseIndex(db)
	if !hasSched || sched == nil || sched.Len() == 0 {
		return -1, time.Time{}, nil, false
	}
	for cur := db; cur != nil; {
		if c, has := cur.(OpenTestWindowIndexChecker); has {
			if idx, end, okCtx := c.OpenTestPauseContext(); okCtx {
				return idx, end, sched, true
			}
			break
		}
		b, hasBase := cur.(interface{ BaseMockDb() MockMemDb })
		if !hasBase {
			break
		}
		next := b.BaseMockDb()
		if next == cur {
			break
		}
		cur = next
	}
	curPause, _, okCur := CurrentPauseIndex(db)
	if !okCur {
		return -1, time.Time{}, nil, false
	}
	var end time.Time
	if curPause >= 0 && curPause < sched.Len() {
		end = sched.Window(curPause).End
	}
	return curPause, end, sched, true
}

// IsLaterPauseConcurrentCandidate reports whether mk is present in db's open
// test view solely as a shared Concurrent candidate (not directly owned by the
// open test) AND its recorded place lies in a pause strictly later than the
// open test's recorded window.
func IsLaterPauseConcurrentCandidate(db MockMemDb, mk *models.Mock) bool {
	if db == nil || mk == nil {
		return false
	}
	if !inOpenTestForOutsideGuard(db) || !IsOpenTestConcurrentCandidate(db, mk) {
		return false
	}
	curPause, winEnd, sched, ok := openTestPauseContextOf(db)
	if !ok {
		return false
	}
	recPause, placed := RecordingPauseIndex(sched, mk)
	if !placed || recPause <= curPause {
		return false
	}
	if !winEnd.IsZero() && !models.PlaceOf(mk).After(winEnd) {
		return false
	}
	return true
}

// RefuseLaterPauseConcurrentChangedWrite reports whether a CHANGED WRITE
// arriving inside an open test must skip candidate mk because mk is only staged
// in the open test via ExactServing.Concurrent (not directly owned), belongs to
// a pause strictly later than the present one, and carries data rather than
// only a server receipt. Callers skip mk and continue searching other
// candidates; this never refuses the live call on its own.
func RefuseLaterPauseConcurrentChangedWrite(db MockMemDb, mk *models.Mock) bool {
	if mk == nil || db == nil || outsideGuardBypassed(db) {
		return false
	}
	if !IsLaterPauseConcurrentCandidate(db, mk) {
		return false
	}
	return !isReceiptOnlyWriteMock(mk)
}

func outsideGuardBypassed(db MockMemDb) bool {
	if db == nil {
		return false
	}
	if c, ok := db.(StrictMockWindowOptOutChecker); ok && c.StrictMockWindowOptedOut() {
		return true
	}
	if sup, ok := db.(ExactMatchingSuppressedReader); ok && sup.ExactMatchingSuppressed() {
		return true
	}
	return false
}

// IsOutsideEveryTestRecording reports whether mk is a recording from outside
// every test on db (startup, pool, worker scope, between-test gap, or mapped
// to no test). When db implements OutsideEveryTestRecordingChecker (such as
// MockManager, heldScope, and scopedMockDb), it asks the store authoritatively
// using the staged owner tables, background/pool/worker sets, and recorded
// test windows. Otherwise it falls back to the portable store signals
// (OwnedByOpenTest, InPool, InBackground, IsWorkerScopeMock, and derived
// lifetime).
func IsOutsideEveryTestRecording(db MockMemDb, mk *models.Mock) bool {
	if mk == nil {
		return false
	}
	if db != nil {
		if r, ok := db.(OutsideEveryTestRecordingChecker); ok {
			return r.IsOutsideEveryTestRecording(mk)
		}
		if OwnedByOpenTest(db, mk) {
			return false
		}
		if pool, known := InPool(db, mk); known {
			return pool
		}
		if InBackground(db, mk.Name) || IsWorkerScopeMock(db, mk.Name) {
			return true
		}
	}
	return outsideRecordingByLifetime(mk)
}

func outsideRecordingByLifetime(mk *models.Mock) bool {
	if mk == nil {
		return false
	}
	lt := mk.TestModeInfo.Lifetime
	return lt == models.LifetimeSession || lt == models.LifetimeConnection
}

func ownedByOpenTestForOutsideGuard(db MockMemDb, mk *models.Mock) bool {
	if db == nil || mk == nil {
		return false
	}
	if o, ok := db.(TestOwner); ok {
		return o.OwnedByOpenTest(mk)
	}
	if r, ok := db.(OutsideEveryTestRecordingChecker); ok {
		return !r.IsOutsideEveryTestRecording(mk)
	}
	return false
}

func inOpenTestForOutsideGuard(db MockMemDb) bool {
	if db == nil {
		return false
	}
	if OutsideTestView(db) {
		return false
	}
	if t, ok := db.(TrackerAheadTeller); ok && t.TrackerAhead() {
		return true
	}
	if c, ok := db.(OpenTestChecker); ok {
		return c.InOpenTest()
	}
	if v, ok := db.(OutsideTestViewer); ok {
		if outside, decided := v.OutsideTestView(); decided {
			return !outside
		}
	}
	if sv, exact := SequenceViewOf(db); exact {
		return sv.Test != ""
	}
	return db.WindowSnapshot().Active
}

// OutsideRecordingWritePolicy controls how
// AllowOutsideRecordingChangedValueWithKind handles a status-only write call
// (isWrite == true) inside an open test or ordinary gap after the first test
// against a recording from outside every test when the changed value is
// neither markedNoise nor dynamicval.VerdictAppMinted.
//
// Reads (isWrite == false) -- and writes whose answer carries another record's
// data (returned id, row, or counter value, which callers pass as
// isWrite == false) -- are always refused on VerdictUnclear / VerdictDifferent.
type OutsideRecordingWritePolicy uint8

const (
	// OutsideRecordingWriteAllow permits a status-only write call inside a test
	// against an outside-every-test recording unless the protocol's write table
	// requires refusal.
	OutsideRecordingWriteAllow OutsideRecordingWritePolicy = iota

	// OutsideRecordingWriteRefuse refuses a write call inside a test against an
	// outside-every-test recording on VerdictUnclear / VerdictDifferent,
	// identical to reads.
	OutsideRecordingWriteRefuse
)

// outsideRecordingWritePolicyFor returns the default per-protocol write policy
// for kind when the caller does not pass an explicit override.
//
// All protocols default to OutsideRecordingWriteRefuse for non-app-minted
// changed writes against outside-every-test recordings inside an open test or
// in an ordinary gap after the first test (while VerdictAppMinted and
// markedNoise always stay allowed).
func outsideRecordingWritePolicyFor(_ models.Kind) OutsideRecordingWritePolicy {
	return OutsideRecordingWriteRefuse
}

const outsideGuardKindZooKeeper models.Kind = "ZooKeeper"

// outsideGuardAllowsBootUsedRead reports whether kind preserves v3.13.23's
// behavior of allowing a changed-value read against an already-used recording
// strictly before the first test begins.
func outsideGuardAllowsBootUsedRead(kind models.Kind) bool {
	switch kind {
	case models.REDIS, models.HTTP, models.HTTP2, models.GENERIC:
		return true
	default:
		return false
	}
}

// IsRecordingUsed reports whether candidate recording mk has already been used
// on db (spent through a delete door, kept for repeats, marked used through a
// keeping door, or consumed in the outside-of-test pool). Safe on nil-embedded
// MockMemDb test stubs: invokes only optional capability interfaces that are
// not part of MockMemDb. An unnamed recording (mk.Name == "") cannot be
// tracked safely and is treated as used (fail closed).
func IsRecordingUsed(db MockMemDb, mk *models.Mock) bool {
	if db == nil || mk == nil {
		return false
	}
	if mk.Name == "" {
		return true
	}
	if r, ok := db.(RecordingUsedChecker); ok {
		return r.IsRecordingUsed(mk)
	}
	if sg, ok := db.(StagingGenerations); ok && sg.MockSpent(mk.Name) {
		return true
	}
	if sr, ok := db.(SpentReader); ok && sr.Spent(mk) {
		return true
	}
	if rk, ok := db.(RepeatKeeper); ok {
		if kept := rk.KeptForRepeats(); kept != nil && kept(mk.Name) {
			return true
		}
	}
	if IsOutsidePoolUsed(db, mk.Name) {
		return true
	}
	if OutsideUsedBetween(db, mk.Name) {
		return true
	}
	return false
}

// AllowOutsideRecordingChangedValueWithKind is the single shared entrance for
// changed (non-equal) request value checks across all replay phases (before
// the first test, inside an open test, and in gaps between tests) and all
// three recording classes:
//
//	A. Recording owned by ANOTHER test (!own && !outside, where
//	   own = inOpenTest && OwnedByOpenTest and
//	   outside = IsOutsideEveryTestRecording):
//	   Only a marked field (markedNoise == true), a moved timestamp
//	   (verdict == dynamicval.VerdictAppMinted && kind == dynamicval.KindTimestamp),
//	   or an app-made value in a status-only write (isWrite && VerdictAppMinted)
//	   is allowed. Every other changed read or write is REFUSED (whether
//	   reached in a gap, before the first test, or inside a different test).
//
//	B. Recording owned by the RUNNING open test (own == true):
//	   - Reads (isWrite == false): markedNoise and moved KindTimestamp stay
//	     allowed; ZooKeeper own unused changed reads are refused (matching
//	     v3.13.23); other kinds are allowed while UNUSED (!IsRecordingUsed);
//	     once USED, only HTTP/1.1 with VerdictAppMinted stays allowed (non-app-
//	     minted changed reads on used own HTTP/1.1 recordings are refused).
//	   - Status-only writes (isWrite == true): markedNoise, VerdictAppMinted,
//	     and own changed writes stay allowed across all protocols (including
//	     ZooKeeper content changes; path/key mismatches are passed as reads or
//	     refused by the protocol parser).
//
//	C. Recording from OUTSIDE every test (outside == true):
//	   - Reads (isWrite == false): markedNoise and moved KindTimestamp stay
//	     allowed; strictly before the first test (!inOpenTest && BeforeFirstTest),
//	     allowed only while UNUSED (!IsRecordingUsed), except Redis, HTTP/1.1,
//	     HTTP/2, and Generic (preserved as v3.13.23); everywhere else (ordinary
//	     gap, mocks set, or inside an open test) REFUSED regardless of verdict.
//	   - Status-only writes (isWrite == true): markedNoise, VerdictAppMinted,
//	     and calls strictly before the first test stay allowed; VerdictUnclear
//	     and VerdictDifferent inside an open test or in an ordinary gap after
//	     the first test follow writePolicy or outsideRecordingWritePolicyFor
//	     (default OutsideRecordingWriteRefuse across all protocols).
//
// Equal requests never reach this guard. Correlation/request headers (such as
// X-Request-Id) are not request values and should not be passed through this
// guard. Call holding no parser lock and not from inside a store walk.
//
// When db or mk is nil, returns true as a nil-safe fallback for minimal test
// stubs; production callers must pass the held store and candidate mock.
// When the active test set opted out of strict mock-window containment
// (StrictMockWindowOptOutChecker) or relaxed exact matching after a PII-masked
// answer (ExactMatchingSuppressedReader), returns true so legacy matching runs
// untouched.
func AllowOutsideRecordingChangedValueWithKind(
	db MockMemDb,
	mk *models.Mock,
	verdict dynamicval.Verdict,
	kind dynamicval.Kind,
	markedNoise bool,
	isWrite bool,
	writePolicy ...OutsideRecordingWritePolicy,
) bool {
	if mk == nil || db == nil {
		return true
	}
	if outsideGuardBypassed(db) {
		return true
	}
	if isWrite && RefuseLaterPauseConcurrentChangedWrite(db, mk) {
		return false
	}
	if markedNoise {
		return true
	}
	inTest := inOpenTestForOutsideGuard(db)
	own := inTest && ownedByOpenTestForOutsideGuard(db, mk)
	outside := IsOutsideEveryTestRecording(db, mk)
	if !own && !outside {
		return verdict == dynamicval.VerdictAppMinted &&
			(isWrite || kind == dynamicval.KindTimestamp)
	}
	if !isWrite {
		if verdict == dynamicval.VerdictAppMinted && kind == dynamicval.KindTimestamp {
			return true
		}
		if own {
			if mk.Kind == outsideGuardKindZooKeeper {
				return false
			}
			if !IsRecordingUsed(db, mk) {
				return true
			}
			return mk.Kind == models.HTTP && verdict == dynamicval.VerdictAppMinted
		}
		if !inTest && beforeFirstTestForOutside(db) {
			if outsideGuardAllowsBootUsedRead(mk.Kind) {
				return true
			}
			return !IsRecordingUsed(db, mk)
		}
		return false
	}
	if verdict == dynamicval.VerdictAppMinted {
		return true
	}
	if own {
		return true
	}
	if !inTest && beforeFirstTestForOutside(db) {
		return true
	}
	policy := outsideRecordingWritePolicyFor(mk.Kind)
	if len(writePolicy) > 0 {
		policy = writePolicy[0]
	}
	return policy != OutsideRecordingWriteRefuse
}

func beforeFirstTestForOutside(db MockMemDb) bool {
	if db == nil {
		return false
	}
	if t, ok := db.(TrackerAheadTeller); ok && t.TrackerAhead() {
		return false
	}
	if b, ok := db.(BeforeFirstTestChecker); ok {
		return b.BeforeFirstTest()
	}
	return false
}

// AllowSingleRecordedOutsideValue answers whether an outside-of-test "only one
// recorded value" fallback may serve candidate recording mk for a changed live
// value on db:
//
// Allowed ONLY when ALL THREE conditions hold:
//  1. The call is strictly before the first test (or test scope) has started
//     in the current test set (never inside a test and never in an ordinary
//     gap after a test has started);
//  2. Candidate recording mk is from outside every test on db
//     (IsOutsideEveryTestRecording(db, mk) == true -- never another test's
//     recording); AND
//  3. Candidate recording mk is still unused (neither spent through a delete
//     door nor marked used through an outside-pool keeping door).
//
// Call holding no parser lock and not from inside a store walk. Fails closed
// (false) when db or mk is nil, when the staging moved, once any test has
// started, when mk belongs to a test, or once mk has been used (unless the set
// opted out of strict mock-window containment or relaxed exact matching after
// a PII-masked answer).
func AllowSingleRecordedOutsideValue(db MockMemDb, mk *models.Mock) bool {
	if db == nil || mk == nil {
		return false
	}
	if outsideGuardBypassed(db) {
		return true
	}
	if !beforeFirstTestForOutside(db) {
		return false
	}
	if !IsOutsideEveryTestRecording(db, mk) {
		return false
	}
	return !IsRecordingUsed(db, mk)
}
