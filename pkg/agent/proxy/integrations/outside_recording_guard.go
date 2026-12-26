package integrations

import (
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
	return false
}

// OutsideRecordingWritePolicy controls how AllowOutsideRecordingChangedValue
// handles a status-only write call (isWrite == true) inside an open test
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

// AllowOutsideRecordingChangedValue answers whether a call handled on db may
// accept a changed (non-equal) request value against candidate recording mk
// when the caller does not supply a dynamicval.Kind.
//
// Callers that obtain a dynamicval.Verdict and dynamicval.Kind from
// dynamicval.MatchValueVerdict (or MatchFieldValueVerdict) should call
// AllowOutsideRecordingChangedValueWithKind so reads (isWrite == false, and
// writes whose answer carries data) never excuse a changed UUID, ObjectId,
// token, or other identifier as app-minted against an outside-every-test
// recording inside a test or in a gap between two tests.
//
// Pass isWrite == false for reads and for writes whose answer carries data
// (a returned id, row, or counter value). Pass isWrite == true for status-only
// writes (such as +OK / 1 / 201), which follow the optional writePolicy
// override or the protocol's default policy from outsideRecordingWritePolicyFor.
//
// Returns true when this rule does not forbid candidate mk; returns false when
// the parser must refuse candidate mk.
func AllowOutsideRecordingChangedValue(
	db MockMemDb,
	mk *models.Mock,
	verdict dynamicval.Verdict,
	markedNoise bool,
	isWrite bool,
	writePolicy ...OutsideRecordingWritePolicy,
) bool {
	if markedNoise || verdict == dynamicval.VerdictAppMinted {
		return true
	}
	if mk == nil || !inOpenTestForOutsideGuard(db) {
		return true
	}
	if !IsOutsideEveryTestRecording(db, mk) {
		return true
	}
	if isWrite {
		policy := outsideRecordingWritePolicyFor(mk.Kind)
		if len(writePolicy) > 0 {
			policy = writePolicy[0]
		}
		return policy != OutsideRecordingWriteRefuse
	}
	return false
}

// outsideGuardAllowsOwnUsedRead reports whether kind preserves v3.13.23's
// behavior of allowing a changed-value read against the running test's own
// already-used recording.
func outsideGuardAllowsOwnUsedRead(kind models.Kind) bool {
	return kind == models.HTTP
}

// outsideGuardAllowsBootUsedRead reports whether kind preserves v3.13.23's
// behavior of allowing a changed-value read against an already-used recording
// strictly before the first test begins.
func outsideGuardAllowsBootUsedRead(kind models.Kind) bool {
	switch kind {
	case models.REDIS, models.HTTP, models.HTTP2:
		return true
	default:
		return false
	}
}

// IsRecordingUsed reports whether candidate recording mk has already been used
// on db (spent through a delete door, kept for repeats, marked used through a
// keeping door, or consumed in the outside-of-test pool). Safe on nil-embedded
// MockMemDb test stubs: invokes only optional capability interfaces that are
// not part of MockMemDb.
func IsRecordingUsed(db MockMemDb, mk *models.Mock) bool {
	if db == nil || mk == nil || mk.Name == "" {
		return false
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
// the first test, inside an open test, and in gaps between tests):
//
// For reads (isWrite == false) -- and writes whose answer carries another
// record's data (a returned id, row, or counter value):
//  1. A field marked as noise (markedNoise == true), or a moved timestamp
//     (verdict == dynamicval.VerdictAppMinted && kind == dynamicval.KindTimestamp)
//     is always allowed.
//  2. The running test's own recording (!IsOutsideEveryTestRecording):
//     allowed only while UNUSED (!IsRecordingUsed), except kinds in
//     outsideGuardAllowsOwnUsedRead (HTTP/1.1, preserved as v3.13.23).
//  3. A recording from outside every test, strictly BEFORE the first test
//     (!inOpenTest && BeforeFirstTest): allowed only while UNUSED
//     (!IsRecordingUsed), except kinds in outsideGuardAllowsBootUsedRead
//     (Redis, HTTP/1.1, HTTP/2, preserved as v3.13.23). Callers still enforce
//     their own "only recorded value" check.
//  4. A recording from outside every test EVERYWHERE ELSE (ordinary gap, mocks
//     set, or inside an open test): REFUSED, whatever the verdict (app-minted
//     UUID/ObjectId/token/id, VerdictUnclear, or VerdictDifferent).
//
// For status-only writes (isWrite == true, answer carries no data):
//   - markedNoise and VerdictAppMinted (e.g. a newly generated event UUID)
//     stay allowed both inside a test and in a gap.
//   - Own recordings of the running test and calls strictly before the first
//     test (!inOpenTest && BeforeFirstTest) stay allowed.
//   - VerdictUnclear and VerdictDifferent against an outside-every-test
//     recording inside an open test OR in an ordinary gap after the first test
//     follow writePolicy or outsideRecordingWritePolicyFor(mk.Kind) (default
//     OutsideRecordingWriteRefuse across all protocols).
//
// Equal requests never reach this guard. Correlation/request headers (such as
// X-Request-Id) are not request values and should not be passed through this
// guard.
func AllowOutsideRecordingChangedValueWithKind(
	db MockMemDb,
	mk *models.Mock,
	verdict dynamicval.Verdict,
	kind dynamicval.Kind,
	markedNoise bool,
	isWrite bool,
	writePolicy ...OutsideRecordingWritePolicy,
) bool {
	if markedNoise {
		return true
	}
	if mk == nil || db == nil {
		return true
	}
	if !isWrite {
		if verdict == dynamicval.VerdictAppMinted && kind == dynamicval.KindTimestamp {
			return true
		}
		if !IsOutsideEveryTestRecording(db, mk) {
			if outsideGuardAllowsOwnUsedRead(mk.Kind) {
				return true
			}
			return !IsRecordingUsed(db, mk)
		}
		if !inOpenTestForOutsideGuard(db) && beforeFirstTestForOutside(db) {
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
	if !IsOutsideEveryTestRecording(db, mk) {
		return true
	}
	if !inOpenTestForOutsideGuard(db) && beforeFirstTestForOutside(db) {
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
// Allowed ONLY when BOTH conditions hold:
//  1. The call is strictly before the first test (or test scope) has started
//     in the current test set (never inside a test and never in an ordinary
//     gap after a test has started); AND
//  2. Candidate recording mk is still unused (neither spent through a delete
//     door nor marked used through an outside-pool keeping door).
//
// Fails closed (false) when db or mk is nil, when the staging moved, once any
// test has started, or once mk has been used.
func AllowSingleRecordedOutsideValue(db MockMemDb, mk *models.Mock) bool {
	if db == nil || mk == nil {
		return false
	}
	if !beforeFirstTestForOutside(db) {
		return false
	}
	return !IsRecordingUsed(db, mk)
}
