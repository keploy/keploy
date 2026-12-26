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
	if tw, ok := db.(interface{ IsTestWindowActive() bool }); ok {
		return tw.IsTestWindowActive()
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
func outsideRecordingWritePolicyFor(kind models.Kind) OutsideRecordingWritePolicy {
	switch kind {
	case models.PostgresV3, models.PostgresV2, models.Postgres, models.MySQL, models.REDIS:
		return OutsideRecordingWriteRefuse
	default:
		return OutsideRecordingWriteAllow
	}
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

// AllowOutsideRecordingChangedValueWithKind extends
// AllowOutsideRecordingChangedValue with the dynamicval.Kind returned by
// dynamicval.MatchValueVerdict:
//
//   - A field marked as noise (markedNoise == true) always stays allowed.
//   - An own recording of the running test (!IsOutsideEveryTestRecording) is
//     never touched by this guard.
//   - Calls strictly before the first test begins (app-start phase) are
//     untouched here.
//   - For reads (isWrite == false) -- and writes whose answer carries another
//     record's data (a returned id, row, or counter value) -- against a
//     recording from outside every test, both inside an open test and in a gap
//     between two tests: a changed UUID, ObjectId, token, or other identifier
//     is NEVER excused as app-minted. Only a moved timestamp
//     (dynamicval.KindTimestamp) stays allowed on dynamicval.VerdictAppMinted;
//     VerdictUnclear and VerdictDifferent remain refused inside an open test.
//   - For status-only writes (isWrite == true, answer carries no data):
//     dynamicval.VerdictAppMinted (e.g. a newly generated event UUID) stays
//     allowed both inside a test and in a gap; VerdictUnclear and
//     VerdictDifferent inside an open test follow writePolicy or
//     outsideRecordingWritePolicyFor(mk.Kind).
//
// Correlation/request headers (such as X-Request-Id) are not request values
// and should not be passed through this guard.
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
	if !IsOutsideEveryTestRecording(db, mk) {
		return true
	}
	inTest := inOpenTestForOutsideGuard(db)
	if !inTest && beforeFirstTestForOutside(db) {
		return true
	}
	if !isWrite {
		if verdict == dynamicval.VerdictAppMinted {
			return kind == dynamicval.KindTimestamp
		}
		if inTest {
			return false
		}
		return true
	}
	if verdict == dynamicval.VerdictAppMinted {
		return true
	}
	if !inTest {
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
	if inOpenTestForOutsideGuard(db) {
		return false
	}
	if tw, ok := db.(interface{ HasFirstTestFired() bool }); ok {
		return !tw.HasFirstTestFired()
	}
	return false
}

func isOutsideRecordingUsed(db MockMemDb, mk *models.Mock) bool {
	if db == nil || mk == nil || mk.Name == "" {
		return false
	}
	if sg, ok := db.(StagingGenerations); ok && sg.MockSpent(mk.Name) {
		return true
	}
	if IsOutsidePoolUsed(db, mk.Name) {
		return true
	}
	if OutsideUsedBetween(db, mk.Name) {
		return true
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
	return !isOutsideRecordingUsed(db, mk)
}
