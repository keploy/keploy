package integrations

import "go.keploy.io/server/v3/pkg/models"

// OutsideTestView reports whether db is currently serving NO test's view
// (before the first test, between tests, or after the last test).
//
// All parsers share this single predicate so outside-of-test fallback
// selection never fires while an open test's view is being served (sv.Test != "")
// and never fires on a non-exact store.
func OutsideTestView(db MockMemDb) bool {
	if db == nil {
		return false
	}
	sv, exact := SequenceViewOf(db)
	return exact && sv.Test == ""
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
	r, has := db.(OutsideTestPoolReader)
	if !has {
		return nil, nil, false
	}
	return r.OutsideTestPool(kind)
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
