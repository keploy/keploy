package integrations

import (
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

// RecordedSetRanger is an optional MockMemDb capability: the staged test
// set's recordings of a kind as recorded, whatever any read shows of them. A
// read shows a test's window, what was not consumed yet, and the tiers it
// reads, so a parser that decides what a recording is from the recordings
// made around it on its connection (a Redis MULTI ... EXEC whose commands two
// tests' windows split) reads that from the whole set, and answers each call
// from its read as before.
//
// RangeRecordedSet calls visit with each recording of kind the staged set
// holds, once each by name, in no set order, until visit returns false: its
// name, and load, which returns it (decoding it only then, for one the store
// keeps on disk). whole is false, and nothing is visited, when the store
// cannot tell the whole set (it holds only what its stagings were handed,
// which may be one test's window): the parser then decides from its reads,
// as with a store that does not implement it.
type RecordedSetRanger interface {
	RangeRecordedSet(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (whole bool, err error)
}

// RangeRecordedSet is db's RangeRecordedSet (RecordedSetRanger); whole is
// false for a store that does not implement it.
func RangeRecordedSet(db MockMemDb, kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (whole bool, err error) {
	if r, ok := db.(RecordedSetRanger); ok {
		return r.RangeRecordedSet(kind, visit)
	}
	return false, nil
}

// RecordedSetAppStartRanger is an optional MockMemDb capability for app-start
// serving and miss-memo callers. Like RecordedSetRanger, it hides later-pause
// timed per-test recordings while at app start, but returns scannedToEnd=true
// whenever the underlying recorded set was scanned cleanly to completion
// without store error or staging drift -- even when later-pause recordings
// were omitted -- so callers can safely memoize misses without falling back to
// unfiltered RangeAllRecordedSet.
//
// self is the outer MockMemDb passed by the caller so structs that embed
// *MockManager and override RangeRecordedSet are never bypassed by method
// promotion.
type RecordedSetAppStartRanger interface {
	RangeRecordedSetForAppStart(self MockMemDb, kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (scannedToEnd bool, err error)
}

// RangeRecordedSetForAppStart calls db's app-start-filtered recorded-set
// ranger when implemented, falling back to RangeRecordedSet otherwise.
func RangeRecordedSetForAppStart(db MockMemDb, kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (scannedToEnd bool, err error) {
	if r, ok := db.(RecordedSetAppStartRanger); ok {
		return r.RangeRecordedSetForAppStart(db, kind, visit)
	}
	return RangeRecordedSet(db, kind, visit)
}

// AppStartHiddenChecker is an optional MockMemDb capability reporting whether
// mk is a later-pause timed per-test recording hidden from app-start serving
// on db's active read view.
type AppStartHiddenChecker interface {
	IsAppStartHidden(mk *models.Mock) bool
}

// IsAppStartHidden reports whether mk is hidden from app-start serving on db.
func IsAppStartHidden(db MockMemDb, mk *models.Mock) bool {
	if db == nil || mk == nil {
		return false
	}
	if c, ok := db.(AppStartHiddenChecker); ok {
		return c.IsAppStartHidden(mk)
	}
	return false
}

// RecordedSetRequestsOnlyRanger is an explicit opt-in counterpart to
// RecordedSetRanger for multi-recording scan/index/proof callers that inspect
// requests or hydrate one ShallowCopy at a time, allowing on-disk stores to
// leave spilled response payloads elided on disk.
//
// self is the outer MockMemDb passed by the caller so structs that embed
// *MockManager and override RangeRecordedSet are never bypassed by method
// promotion.
type RecordedSetRequestsOnlyRanger interface {
	RangeRecordedSetRequestsOnly(self MockMemDb, kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (whole bool, err error)
}

// RangeRecordedSetRequestsOnly calls db's opt-in request-only kind ranger when
// implemented, falling back to RangeRecordedSet otherwise.
func RangeRecordedSetRequestsOnly(db MockMemDb, kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (whole bool, err error) {
	if r, ok := db.(RecordedSetRequestsOnlyRanger); ok {
		return r.RangeRecordedSetRequestsOnly(db, kind, visit)
	}
	return RangeRecordedSet(db, kind, visit)
}

// RecordedSetEntryMeta carries lightweight in-memory per-entry metadata from
// DiskMocks' compact index so scan/index callers can skip irrelevant entries
// BEFORE any disk read or gob decode.
type RecordedSetEntryMeta struct {
	Name      string
	ReqTsNano int64
	BgScope   bool
}

// RecordedSetFilteredRequestsOnlyRanger is an optional MockMemDb capability
// that ranges recordings of kind (requests-only), evaluating skipMeta against
// in-memory metadata BEFORE any disk read or gob decode. Entries skipped by
// skipMeta do NOT flip whole to false (only store/staging failure or
// view-level app-start hiding does).
type RecordedSetFilteredRequestsOnlyRanger interface {
	RangeRecordedSetFilteredRequestsOnly(self MockMemDb, kind models.Kind, skipMeta func(RecordedSetEntryMeta) bool, visit func(name string, load func() (*models.Mock, error)) bool) (whole bool, err error)
}

// RangeRecordedSetFilteredRequestsOnly calls db's metadata-filtered
// request-only kind ranger when implemented, falling back to
// RangeRecordedSetRequestsOnly otherwise.
func RangeRecordedSetFilteredRequestsOnly(db MockMemDb, kind models.Kind, skipMeta func(RecordedSetEntryMeta) bool, visit func(name string, load func() (*models.Mock, error)) bool) (whole bool, err error) {
	if r, ok := db.(RecordedSetFilteredRequestsOnlyRanger); ok {
		return r.RangeRecordedSetFilteredRequestsOnly(db, kind, skipMeta, visit)
	}
	return RangeRecordedSetRequestsOnly(db, kind, visit)
}

// RecordedHTTPWordSkelRanger is an optional MockMemDb capability that streams
// ONLY the HTTP request key fields (Name, Method, URL, Body) for the immutable
// recorded set (optionally scoped to windowKeys + pinned HTTP recordings via
// compactKeyIndex) without decoding full models.Mock structs or populating
// parsedRecordings/kindCache.
type RecordedHTTPWordSkelRanger interface {
	RangeRecordedHTTPWordSkel(self MockMemDb, windowKeys []string, visit func(name, method, rawURL string, body []byte) bool) (whole bool, err error)
}

// RangeRecordedHTTPWordSkel streams HTTP word-skeleton key fields when db
// implements RecordedHTTPWordSkelRanger; returns (false, nil) otherwise.
func RangeRecordedHTTPWordSkel(db MockMemDb, windowKeys []string, visit func(name, method, rawURL string, body []byte) bool) (whole bool, err error) {
	if r, ok := db.(RecordedHTTPWordSkelRanger); ok {
		return r.RangeRecordedHTTPWordSkel(db, windowKeys, visit)
	}
	return false, nil
}

// RecordedSetPinnedRanger is an optional MockMemDb capability that enumerates
// every resident mock of kind plus every on-disk mock of kind marked pinned
// by WindowKeyExtractor (such as MySQL handshakes, InitDB, ChangeUser, and
// StmtPrepare), skipping off-heap key-paged data mocks without decoding them.
//
// self is the outer MockMemDb passed by the caller so structs that embed
// *MockManager and override RangeRecordedSet are never bypassed.
type RecordedSetPinnedRanger interface {
	RangeRecordedSetPinned(self MockMemDb, kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (whole bool, err error)
}

// RangeRecordedSetPinned calls db's pinned-only kind ranger when supported;
// returns (false, nil) when unavailable so callers fall back to
// RangeRecordedSet cleanly.
func RangeRecordedSetPinned(db MockMemDb, kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (whole bool, err error) {
	if r, ok := db.(RecordedSetPinnedRanger); ok {
		return r.RangeRecordedSetPinned(db, kind, visit)
	}
	return false, nil
}

// AllRecordedSetRanger is an optional MockMemDb capability that enumerates the
// COMPLETE staged test set across EVERY kind (both resident and on-disk mocks,
// each once by name, whatever any test window or consume left in the trees).
// whole is false whenever the store cannot guarantee a complete set (e.g. an
// older proxy without full-set wiring, a moved staging epoch, or any load
// error).
type AllRecordedSetRanger interface {
	RangeAllRecordedSet(visit func(name string, load func() (*models.Mock, error)) bool) (whole bool, err error)
}

// RangeAllRecordedSet enumerates the complete staged test set across all kinds
// when db implements AllRecordedSetRanger; whole is false otherwise.
func RangeAllRecordedSet(db MockMemDb, visit func(name string, load func() (*models.Mock, error)) bool) (whole bool, err error) {
	if r, ok := db.(AllRecordedSetRanger); ok {
		return r.RangeAllRecordedSet(visit)
	}
	return false, nil
}

// AllRecordedSetRequestsOnlyRanger is an explicit opt-in counterpart to
// AllRecordedSetRanger for multi-recording index/proof callers that inspect
// requests or hydrate one ShallowCopy at a time, allowing on-disk stores to
// leave spilled response payloads elided on disk.
//
// self is the outer MockMemDb passed by the caller so structs that embed
// *MockManager and override RangeAllRecordedSet are never bypassed by method
// promotion.
type AllRecordedSetRequestsOnlyRanger interface {
	RangeAllRecordedSetRequestsOnly(self MockMemDb, visit func(name string, load func() (*models.Mock, error)) bool) (whole bool, err error)
}

// RangeAllRecordedSetRequestsOnly calls db's opt-in request-only all-kind
// ranger when implemented, falling back to RangeAllRecordedSet otherwise.
func RangeAllRecordedSetRequestsOnly(db MockMemDb, visit func(name string, load func() (*models.Mock, error)) bool) (whole bool, err error) {
	if r, ok := db.(AllRecordedSetRequestsOnlyRanger); ok {
		return r.RangeAllRecordedSetRequestsOnly(db, visit)
	}
	return RangeAllRecordedSet(db, visit)
}

// StagingEpochReader is an optional MockMemDb capability returning the current
// set-staging epoch. Unlike StagingGeneration (which also moves on per-test
// open/close views), StagingEpoch moves ONLY when a new set is staged or the
// manager is reset/closed, allowing set-wide indexes to be built once per
// staged set and reused across every test case in that set.
//
// Returns 0 when closed, RestagedGeneration when a held store's staging moved,
// and ElsewhereGeneration for held views that must not be cached; callers check
// KeptGeneration(epoch) before caching.
type StagingEpochReader interface {
	StagingEpoch() uint64
}

// StagingEpochOf returns db's set-staging epoch when implemented.
func StagingEpochOf(db MockMemDb) (uint64, bool) {
	if r, ok := db.(StagingEpochReader); ok {
		return r.StagingEpoch(), true
	}
	return 0, false
}

// RecordedSetGenReader is an optional MockMemDb capability returning a
// monotonic counter that advances ONLY when the staged set's recordings change
// (new set staging, session reset, or close) — NOT when per-test scopes open
// or close in keploy mock replay or when only an open test's view ends.
//
// Returns 0 when closed or not yet staged, and RestagedGeneration when a held
// scope's underlying staging has moved.
type RecordedSetGenReader interface {
	RecordedSetGen() uint64
}

// RecordedSetGenOf returns db's recorded-set generation when implemented.
func RecordedSetGenOf(db MockMemDb) (uint64, bool) {
	if r, ok := db.(RecordedSetGenReader); ok {
		return r.RecordedSetGen(), true
	}
	return 0, false
}

// InboundOriginProvider is an optional MockMemDb capability returning the
// frozen origin index of the currently open test case's inbound request
// (nil when no inbound request is known, e.g. mock replay without SDK).
// unread is true when the open test's inbound request could not be read
// (e.g. exceeded size limit) or the held staging moved, signaling fail-closed.
type InboundOriginProvider interface {
	InboundOrigin() (ks *dynamicval.KnownSet, unread bool)
}

// InboundOriginOf returns the open test's inbound origin index when db
// implements InboundOriginProvider.
func InboundOriginOf(db MockMemDb) (*dynamicval.KnownSet, bool) {
	if p, ok := db.(InboundOriginProvider); ok {
		return p.InboundOrigin()
	}
	return nil, false
}

// AppClockProvider is an optional MockMemDb capability that maps real host
// time to the application's clock (e.g. frozen or offset clock under replay).
type AppClockProvider interface {
	AppClockNow(real time.Time) (time.Time, bool)
}

// AppClockNow returns the application's clock corresponding to real when db
// supplies one, falling back to real when unavailable.
func AppClockNow(db MockMemDb, real time.Time) time.Time {
	if p, ok := db.(AppClockProvider); ok {
		if appNow, ok := p.AppClockNow(real); ok && !appNow.IsZero() {
			return appNow
		}
	}
	return real
}

// RecordedWindowScheduleReader is an optional MockMemDb capability returning
// the immutable recorded test-window schedule for the current set (every
// recorded test, selected or unselected), including under exact serving.
type RecordedWindowScheduleReader interface {
	RecordedWindowSchedule() *models.WindowSchedule
}

// RecordedWindowScheduleOf returns db's recorded test-window schedule when
// implemented, or nil otherwise.
func RecordedWindowScheduleOf(db MockMemDb) *models.WindowSchedule {
	if r, ok := db.(RecordedWindowScheduleReader); ok {
		return r.RecordedWindowSchedule()
	}
	return nil
}
