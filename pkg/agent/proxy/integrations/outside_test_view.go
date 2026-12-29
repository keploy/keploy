package integrations

import "go.keploy.io/server/v3/pkg/models"

// TrackerAheadTeller is an optional MockMemDb extension implemented by
// heldScope (and forwarded by scopedMockDb) reporting whether the call was
// marked while the learn tracker had already opened the next test ahead of the
// store's exact view (CallRound.TrackerAhead).
type TrackerAheadTeller interface {
	TrackerAhead() bool
}

// OutsideTestViewer is an optional MockMemDb extension implemented by
// heldScope (and forwarded by scopedMockDb) that freezes the outside-of-test
// decision captured once at call start (HoldToRound) on its immutable held
// view, so a mid-call test open/close that triggers settled(false) cannot flip
// OutsideTestView mid-call.
type OutsideTestViewer interface {
	OutsideTestView() (outside, ok bool)
}

// ScopedSuiteReader is an optional MockMemDb extension reporting whether the
// store is running an SDK-scoped mock-replay suite (SetScopedSuite /
// SetScopeMocks / per-worker scoping) rather than a windowed keploy test run.
type ScopedSuiteReader interface {
	IsScopedSuite() bool
}

// IsScopedSuite reports whether db (or an underlying store unwrapped via
// BaseMockDb) is an SDK-scoped mock-replay suite.
func IsScopedSuite(db MockMemDb) bool {
	type baseProvider interface{ BaseMockDb() MockMemDb }
	for depth := 0; db != nil && depth < maxPauseUnwrapDepth; depth++ {
		if r, ok := db.(ScopedSuiteReader); ok {
			return r.IsScopedSuite()
		}
		bp, ok := db.(baseProvider)
		if !ok {
			return false
		}
		next := bp.BaseMockDb()
		if next == nil || next == db {
			return false
		}
		db = next
	}
	return false
}

// OutsideTestView reports whether db is currently serving NO test's view
// (before the first test, between tests, after the last test, in a closed
// test-window gap of default-mode keploy test, or in a scoped SDK mock-replay
// suite outside any open test scope where OutsideTestPool returns ok=true).
//
// All parsers share this single predicate so outside-of-test fallback
// selection never fires while an open test's view is being served (sv.Test != ""),
// never fires when the call belongs to an opening test (TrackerAhead == true),
// never flips mid-call on a held scope (OutsideTestViewer), and never fires on
// an unscoped/non-exact store.
func OutsideTestView(db MockMemDb) bool {
	if db == nil {
		return false
	}
	if t, ok := db.(TrackerAheadTeller); ok && t.TrackerAhead() {
		return false
	}
	if v, ok := db.(OutsideTestViewer); ok {
		if outside, decided := v.OutsideTestView(); decided {
			return outside
		}
	}
	sv, exact := SequenceViewOf(db)
	if exact {
		return sv.Test == ""
	}
	return IsOutsideTest(db)
}

// OutsideUsedBetweenReader is an optional MockMemDb extension reporting
// whether a recording name was already served outside tests in the current
// staging epoch (exactView.gapOrder's consumedBetween set), so cached
// outside-pool indexes read exact used-vs-unused state from the store instead
// of inferring it from timestamps.
type OutsideUsedBetweenReader interface {
	OutsideUsedBetween(name string) bool
}

// OutsideUsedBetween reports whether db recorded name as served outside tests
// in the current staging epoch.
func OutsideUsedBetween(db MockMemDb, name string) bool {
	if db == nil || name == "" {
		return false
	}
	if r, ok := db.(OutsideUsedBetweenReader); ok {
		return r.OutsideUsedBetween(name)
	}
	return false
}

// PoolOwnedClaimedReader is an optional MockMemDb extension reporting whether
// a pool recording name was already claimed by a test in the active pool
// view's staging epoch, so cached outside-pool indexes order it last without
// hiding it or altering OutsideUsedBetween semantics.
type PoolOwnedClaimedReader interface {
	PoolOwnedClaimed(name string) bool
}

// PoolOwnedClaimed reports whether db's active pool view marks name as claimed
// by a test in the current staging epoch.
func PoolOwnedClaimed(db MockMemDb, name string) bool {
	if db == nil || name == "" {
		return false
	}
	if r, ok := db.(PoolOwnedClaimedReader); ok {
		return r.PoolOwnedClaimed(name)
	}
	return false
}

// OutsideTestPoolReader is implemented by MockMemDb stores that expose the
// outside-of-test candidate pool separated from the next test's in-flight
// ("ahead") recordings.
type OutsideTestPoolReader interface {
	OutsideTestPool(kind models.Kind) (pool, ahead []*models.Mock, ok bool)
}

// IsOutsideTestReader is implemented by MockMemDb stores that can report
// whether the current call is outside any open test without constructing the
// outside-of-test candidate pool.
type IsOutsideTestReader interface {
	IsOutsideTest() bool
}

// IsOutsideTest reports whether db is currently outside any open test (the
// exact same condition as OutsideTestPool(db, kind)'s ok result) without
// allocating or building the candidate pool:
//   - true under exact serving while no test is open (sv.Test == ""), OR
//   - true under keploy mock replay on a scoped SDK suite while no test scope
//     is open.
//   - false when db is nil, inside an open test/scope, not armed for exact
//     matching, or running an unscoped suite without the SDK.
//
// When a custom MockMemDb implements OutsideTestPoolReader without
// IsOutsideTestReader, IsOutsideTest falls back to OutsideTestPool(db, "").
func IsOutsideTest(db MockMemDb) bool {
	if db == nil {
		return false
	}
	if r, has := db.(IsOutsideTestReader); has {
		return r.IsOutsideTest()
	}
	if r, has := db.(OutsideTestPoolReader); has {
		_, _, ok := r.OutsideTestPool("")
		return ok
	}
	return false
}

// OutsideTestPool returns the candidate pool and next-test in-flight ("ahead")
// recordings visible while db is outside any open test:
//   - Under exact serving (exact view with sv.Test == "", i.e. OutsideTestView(db)), OR
//   - Under keploy mock replay on a scoped SDK suite (ExactMatching armed without
//     an exact view, while no test scope is currently open).
//
// When ok is false, db is either inside an open test/scope, not armed for
// exact matching, or running an unscoped suite without the SDK (where no test
// scope ever opens, so mock replay keeps exact matching active with changing
// values excused); parsers must NOT run outside-of-test fallback when ok is false.
//
// When ok is true:
//   - ahead holds the next test's unanswered in-flight recordings of kind
//     (empty before the first test, in mock replay, or when no ahead
//     recordings were staged). Parsers must check ahead ONLY for exact
//     equality and must NEVER pass ahead into released/lenient selection or
//     consume ahead on a non-exact match.
//   - pool holds the outside-of-test candidate recordings of kind WITHOUT
//     ahead, matching what the released store exposes at that moment:
//   - Before the first test starts (app startup): every unspent staged
//     recording of kind in the set (startup, filtered, unfiltered),
//     excluding held post-boot answer-placed mocks and already-spent
//     single-consume/boot mocks.
//   - Between tests: the outside-of-test pool/session/worker/
//     protocol-phase recordings of kind without ahead, with reusable
//     startup-band recordings restored at each test staging.
//   - In scoped mock replay outside any open test scope: the unspent
//     staged recordings of kind visible outside the scope.
//   - Passing kind == "" returns recordings of every kind.
func OutsideTestPool(db MockMemDb, kind models.Kind) (pool, ahead []*models.Mock, ok bool) {
	if db == nil {
		return nil, nil, false
	}
	if t, has := db.(TrackerAheadTeller); has && t.TrackerAhead() {
		return nil, nil, false
	}
	r, has := db.(OutsideTestPoolReader)
	if !has {
		return nil, nil, false
	}
	return r.OutsideTestPool(kind)
}

// OutsideTrailingPoolReader is implemented by MockMemDb stores that expose the
// ended test's unused eligible recordings ("trailing") in a separate list next
// to OutsideTestPool's ahead recordings while no test is open. Parsers must
// treat trailing recordings as candidates ONLY on strict exact equality
// including marked/noise fields, never through noise marks or single-slot
// fallback.
type OutsideTrailingPoolReader interface {
	OutsideTrailingPool(kind models.Kind) ([]*models.Mock, bool)
}

// OutsideTrailingPool returns the ended test's unconsumed trailing recordings
// of kind while db is outside any open test (separate from OutsideTestPool's
// pool and ahead lists). Passing kind == "" returns trailing recordings of
// every kind.
func OutsideTrailingPool(db MockMemDb, kind models.Kind) ([]*models.Mock, bool) {
	if db == nil {
		return nil, false
	}
	if t, has := db.(TrackerAheadTeller); has && t.TrackerAhead() {
		return nil, false
	}
	r, has := db.(OutsideTrailingPoolReader)
	if !has {
		return nil, false
	}
	return r.OutsideTrailingPool(kind)
}

// OutsidePoolRevisionReader reports a monotonic revision for the store's
// outside-of-test candidate pool that advances ONLY when recordings are
// staged/added, when the outside-test phase changes (app start -> between
// tests, or a new pool view is installed), or when startup recordings are
// restored — NEVER when an individual call consumes a recording.
//
// Parsers caching their outside-of-test pool by OutsidePoolRevision(kind) must
// follow the caching and door semantics:
//   - Cache or use a store-shared outside-of-test index ONLY when
//     rev != 0 && KeptGeneration(rev) is true. When rev == 0 or
//     !KeptGeneration(rev) (for example RestagedGeneration or the per-view
//     non-kept ElsewhereGeneration+ values returned by live per-process and
//     parallel-worker views in `keploy mock replay`), read OutsideTestPool per
//     call and keep nothing on the store.
//   - After a delete door (DeleteFilteredMock, DeleteUnFilteredMock,
//     DeleteStartupMock) or a message delivery, drop the consumed recording
//     locally (MockSpent reports it).
//   - After a keeping door (MarkMockAsUsed, UpdateUnFilteredMock), NEVER drop
//     the recording locally: keeping doors remove nothing from the pool, only
//     noting usage so subsequent store reads place unused recordings first and
//     already-used recordings last (newest used first), repeating the last
//     recorded answer once all copies have been used.
//   - Order the cached list inside the parser itself (by record time or
//     recording name), NEVER by position in the slice returned by
//     OutsideTestPool.
//
// Passing kind == "" returns the global revision plus all per-kind revisions,
// advancing whenever any kind's outside pool changes.
type OutsidePoolRevisionReader interface {
	OutsidePoolRevision(kind models.Kind) uint64
}

// OutsidePoolRevision returns the store's outside-of-test pool revision for
// kind and true when db implements OutsidePoolRevisionReader.
func OutsidePoolRevision(db MockMemDb, kind models.Kind) (uint64, bool) {
	if db == nil {
		return 0, false
	}
	r, has := db.(OutsidePoolRevisionReader)
	if !has {
		return 0, false
	}
	return r.OutsidePoolRevision(kind), true
}

// OutsidePoolStructuralRevisionReader is an optional store interface returning
// an OutsidePoolRevision that excludes off-heap AdmitServedMock promotions
// while still advancing on every restage, restore, view switch, or phase flip.
type OutsidePoolStructuralRevisionReader interface {
	OutsidePoolStructuralRevision(kind models.Kind) uint64
}

// OutsidePoolStructuralRevision returns db's structural outside-pool revision
// (falling back to OutsidePoolRevision when the store does not separate admits).
func OutsidePoolStructuralRevision(db MockMemDb, kind models.Kind) (uint64, bool) {
	if db == nil {
		return 0, false
	}
	if r, has := db.(OutsidePoolStructuralRevisionReader); has {
		return r.OutsidePoolStructuralRevision(kind), true
	}
	return OutsidePoolRevision(db, kind)
}

// StructuralStagingGenerationReader returns a real-staging generation
// invariant across served-mark admits and order bumps.
type StructuralStagingGenerationReader interface {
	StructuralStagingGeneration() uint64
}
