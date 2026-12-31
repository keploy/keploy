package integrations

import (
	"math"
	"sync"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// WindowKeyExtractor extracts window backstop keys, whether a mock must stay
// permanently resident (pinned), and up to 8 bits of protocol mini-flags for
// compactEntry at DiskMocks.Add time.
type WindowKeyExtractor func(m *models.Mock) (windowKeys []string, pinned bool, protoFlags uint8)

var (
	windowKeyMu          sync.RWMutex
	windowKeyExtractors  = map[models.Kind]WindowKeyExtractor{}
	windowIngestHooks    = map[models.Kind]func() WindowIngestAccumulator{}
	exactPoolReqKeyKinds = map[models.Kind]bool{}
)

// WindowIngestAccumulator aggregates immutable per-kind metadata across ALL
// unfiltered mocks during DiskMocks.Add (for example MySQL's global poolPlaces
// redaction bitmask) so resident-only subsets never lose global metadata.
type WindowIngestAccumulator interface {
	Add(m *models.Mock)
	Result() any
}

// MergeableWindowMeta is optionally implemented by a WindowIngestAccumulator
// result so multi-store staging (per-test DiskMocks, session DiskMocks, and
// resident off-disk mocks) can combine immutable per-store metadata into a
// single authoritative whole-set snapshot.
type MergeableWindowMeta interface {
	MergeWindowMeta(other any) any
	WithExtraMocks(mocks []*models.Mock) any
}

// RegisterWindowKeyExtractor registers the Pass-2 unfiltered window key
// extractor for kind. Kinds without a registered extractor stay fully resident
// (pinned) by default whenever the unfiltered window is active.
func RegisterWindowKeyExtractor(kind models.Kind, fn WindowKeyExtractor) (unregister func()) {
	if fn == nil {
		panic("integrations.RegisterWindowKeyExtractor(" + string(kind) + "): nil extractor")
	}
	windowKeyMu.Lock()
	prev, had := windowKeyExtractors[kind]
	windowKeyExtractors[kind] = fn
	windowKeyMu.Unlock()
	return func() {
		windowKeyMu.Lock()
		if had {
			windowKeyExtractors[kind] = prev
		} else {
			delete(windowKeyExtractors, kind)
		}
		windowKeyMu.Unlock()
	}
}

// RegisterWindowIngestAccumulator registers a factory for a per-store ingest
// accumulator for kind (called once per DiskMocks store).
func RegisterWindowIngestAccumulator(kind models.Kind, factory func() WindowIngestAccumulator) {
	if factory == nil {
		panic("integrations.RegisterWindowIngestAccumulator(" + string(kind) + "): nil factory")
	}
	windowKeyMu.Lock()
	windowIngestHooks[kind] = factory
	windowKeyMu.Unlock()
}

// NewWindowIngestAccumulators instantiates fresh accumulators for all
// registered kinds.
func NewWindowIngestAccumulators() map[models.Kind]WindowIngestAccumulator {
	windowKeyMu.RLock()
	defer windowKeyMu.RUnlock()
	if len(windowIngestHooks) == 0 {
		return nil
	}
	out := make(map[models.Kind]WindowIngestAccumulator, len(windowIngestHooks))
	for k, fn := range windowIngestHooks {
		out[k] = fn()
	}
	return out
}

// WindowKindEvictable reports whether kind has a registered window key
// extractor (all unregistered kinds stay fully resident when windowed).
func WindowKindEvictable(kind models.Kind) bool {
	windowKeyMu.RLock()
	_, ok := windowKeyExtractors[kind]
	windowKeyMu.RUnlock()
	return ok
}

// RegisterExactPoolRequestKeyKind opts kind into ExactPoolWindow's lazy
// on-disk outside-test pool using kind's existing models.RegisterRequestKeys
// index (no second index). A kind MUST only opt in once its parser calls
// WindowBackstop (BeginWindowCall / EnsureWindowCohort / StreamWindowOffHeapCohort
// or PinWindowKind) before reading OutsideTestPool or startup pools for kind.
// Returns an unregister func for tests.
func RegisterExactPoolRequestKeyKind(kind models.Kind) (unregister func()) {
	windowKeyMu.Lock()
	prev := exactPoolReqKeyKinds[kind]
	exactPoolReqKeyKinds[kind] = true
	windowKeyMu.Unlock()
	return func() {
		windowKeyMu.Lock()
		if prev {
			exactPoolReqKeyKinds[kind] = true
		} else {
			delete(exactPoolReqKeyKinds, kind)
		}
		windowKeyMu.Unlock()
	}
}

// ExactPoolRequestKeyKind reports whether kind opted into ExactPoolWindow
// paging via its models.RegisterRequestKeys index.
func ExactPoolRequestKeyKind(kind models.Kind) bool {
	windowKeyMu.RLock()
	ok := exactPoolReqKeyKinds[kind]
	windowKeyMu.RUnlock()
	return ok
}

var (
	windowMinNsTime = time.Unix(0, math.MinInt64)
	windowMaxNsTime = time.Unix(0, math.MaxInt64)
)

// IsOddWindowTimestamp reports whether t is non-zero and outside int64 Unix
// nanosecond bounds (matching session_window.go's odd bucket).
func IsOddWindowTimestamp(t time.Time) bool {
	return !t.IsZero() && (t.Before(windowMinNsTime) || t.After(windowMaxNsTime))
}

// IsUniversallyWindowPinned reports whether m must stay resident regardless of
// protocol key extractor (nil, read-through, undated, odd-timestamped, or
// matched by a models.RegisterWindowPin predicate).
func IsUniversallyWindowPinned(m *models.Mock) bool {
	if m == nil {
		return true
	}
	return m.IsReadThrough() ||
		m.Spec.ReqTimestampMock.IsZero() ||
		IsOddWindowTimestamp(m.Spec.ReqTimestampMock) ||
		models.IsWindowPinned(m)
}

// ExtractWindowKeys classifies m for the Pass-2 unfiltered disk window.
// Mocks that are read-through, undated, odd-timestamped, matched by a
// models.RegisterWindowPin predicate, or of a kind without a registered
// WindowKeyExtractor are unconditionally pinned resident.
func ExtractWindowKeys(m *models.Mock) (windowKeys []string, pinned bool, protoFlags uint8) {
	if IsUniversallyWindowPinned(m) {
		return nil, true, 0
	}
	windowKeyMu.RLock()
	fn := windowKeyExtractors[m.Kind]
	windowKeyMu.RUnlock()
	if fn == nil {
		return nil, true, 0
	}
	return fn(m)
}

// WindowBackstop is the optional capability implemented by MockManager when
// Pass-2 unfiltered windowing is active. Matchers call the package-level helper
// functions below so test doubles that do not implement WindowBackstop are
// unaffected.
type WindowBackstop interface {
	BeginWindowCall() func()
	EnsureWindowCohort(kind models.Kind, keys ...string) error
	HasDeferredGiantCohort(kind models.Kind, keys ...string) bool
	StreamWindowOffHeapCohort(kind models.Kind, keys []string, chunkSize int, visit func(chunk []*models.Mock) bool) error
	AdmitWindowMock(mk *models.Mock) error
	WindowKindActive(kind models.Kind) bool
	WindowMissAnnotation(kind models.Kind) string
	WindowTotalByKind(kind models.Kind) int
	WindowGlobalPoolMeta(kind models.Kind) any
	PinWindowKind(kind models.Kind, reason string) error
}

// WindowChunkFilter is optionally implemented by MockMemDb wrappers
// (*scopedMockDb, *heldScope, *MockManager) so giant-cohort off-heap chunks
// streamed via StreamWindowOffHeapCohort honour the caller's exact scope,
// round-hold, unspent, and learned-state visibility filters.
type WindowChunkFilter interface {
	FilterWindowChunk(chunk []*models.Mock) []*models.Mock
}

// CallOutcomeEvent records one matcher decision (serve or miss) in exact call
// order for differential invariant verification.
type CallOutcomeEvent struct {
	Seq                 uint64
	Kind                models.Kind
	MockName            string
	Matched             bool
	ClosestMock         string
	ClosestResidentOnly bool
}

// CallOutcomeRecorder is implemented by MockManager to capture every matcher's
// final serve or miss outcome alongside SetServedObserver.
type CallOutcomeRecorder interface {
	RecordCallOutcome(ev CallOutcomeEvent)
}

func unwrapWindowBackstop(db MockMemDb) WindowBackstop {
	if db == nil {
		return nil
	}
	if wb, ok := db.(WindowBackstop); ok {
		return wb
	}
	type baseProvider interface{ BaseMockDb() MockMemDb }
	if bp, ok := db.(baseProvider); ok {
		if b := bp.BaseMockDb(); b != nil && b != db {
			return unwrapWindowBackstop(b)
		}
	}
	return nil
}

func unwrapCallOutcomeRecorder(db MockMemDb) CallOutcomeRecorder {
	if db == nil {
		return nil
	}
	if r, ok := db.(CallOutcomeRecorder); ok {
		return r
	}
	type baseProvider interface{ BaseMockDb() MockMemDb }
	if bp, ok := db.(baseProvider); ok {
		if b := bp.BaseMockDb(); b != nil && b != db {
			return unwrapCallOutcomeRecorder(b)
		}
	}
	return nil
}

// noopWindowEnd is a shared zero-allocation release func returned by
// BeginWindowCall when windowing is inactive.
var noopWindowEnd = func() {}

// BeginWindowCall acquires the in-flight window guard on db from before
// EnsureWindowCohort / pool read until the matcher's consume settles or misses.
// Returns a shared no-op function when windowing is inactive.
func BeginWindowCall(db MockMemDb) func() {
	wb := unwrapWindowBackstop(db)
	if wb == nil {
		return noopWindowEnd
	}
	return wb.BeginWindowCall()
}

// EnsureWindowCohort guarantees that every off-heap unfiltered mock of kind
// indexed under any of keys is resident in db before the matcher evaluates its
// pool (for normal cohorts <= giantCohortThreshold). No-op when windowing is
// inactive for kind.
func EnsureWindowCohort(db MockMemDb, kind models.Kind, keys ...string) error {
	wb := unwrapWindowBackstop(db)
	if wb == nil {
		return nil
	}
	return wb.EnsureWindowCohort(kind, keys...)
}

// HasDeferredGiantCohort reports whether any of keys for kind was deferred by
// EnsureWindowCohort because its cohort exceeds giantCohortThreshold (4096) and
// therefore requires transient streaming via StreamWindowOffHeapCohort.
func HasDeferredGiantCohort(db MockMemDb, kind models.Kind, keys ...string) bool {
	wb := unwrapWindowBackstop(db)
	return wb != nil && wb.HasDeferredGiantCohort(kind, keys...)
}

// GiantCohortDetector is an optional extension of WindowBackstop reporting
// whether any of keys for kind belongs to a giant cohort (>4,096 outside-pool
// entries) that is EITHER deferred off-heap OR currently held resident in
// memory by large-cohort equal-giant admission (use StreamWindowOffHeapCohortPartitioned
// to stop at the first unused recording with zero disk loads when resident).
// Only parsers with partitioned stop-at-first-unused streaming (HTTP/2, gRPC,
// PostgreSQL) ask HasGiantCohort; parsers that use HasDeferredGiantCohort to
// decide whether off-heap admission/streaming is needed (Memcached, Couchbase,
// MongoDB, Redis, Aerospike, HTTP/1.1, MySQL, DNS) keep calling
// HasDeferredGiantCohort.
type GiantCohortDetector interface {
	HasGiantCohort(kind models.Kind, keys ...string) bool
}

func unwrapGiantCohortDetector(db MockMemDb) GiantCohortDetector {
	type baseProvider interface{ BaseMockDb() MockMemDb }
	type unwrapper interface{ UnwrapMockMemDb() MockMemDb }
	for depth := 0; db != nil && depth < 16; depth++ {
		if gd, ok := db.(GiantCohortDetector); ok {
			return gd
		}
		var next MockMemDb
		if bp, ok := db.(baseProvider); ok {
			next = bp.BaseMockDb()
		}
		if next == nil || next == db {
			if u, ok := db.(unwrapper); ok {
				next = u.UnwrapMockMemDb()
			}
		}
		if next == nil || next == db {
			return nil
		}
		db = next
	}
	return nil
}

// HasGiantCohort reports whether any of keys for kind belongs to a giant
// cohort (>4,096 outside-pool entries) that is either deferred/evicted on disk
// OR resident in memory via large-cohort equal-giant admission. Never probes never-
// loaded keys on disk. Falls back to HasDeferredGiantCohort on stubs that do
// not implement GiantCohortDetector.
func HasGiantCohort(db MockMemDb, kind models.Kind, keys ...string) bool {
	if gd := unwrapGiantCohortDetector(db); gd != nil {
		return gd.HasGiantCohort(kind, keys...)
	}
	return HasDeferredGiantCohort(db, kind, keys...)
}

// StreamWindowOffHeapCohort streams off-heap mocks for a giant cohort
// (> giantCohortThreshold) in bounded chunks as transient matcher input without
// inserting them into resident trees. Every chunk is filtered through db's
// WindowChunkFilter chain (scopedMockDb / heldScope / MockManager exact view)
// before reaching visit. No-op when no giant cohort is pending.
func StreamWindowOffHeapCohort(db MockMemDb, kind models.Kind, keys []string, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	wb := unwrapWindowBackstop(db)
	if wb == nil {
		return nil
	}
	filter, hasFilter := db.(WindowChunkFilter)
	return wb.StreamWindowOffHeapCohort(kind, keys, chunkSize, func(chunk []*models.Mock) bool {
		if hasFilter && len(chunk) > 0 {
			chunk = filter.FilterWindowChunk(chunk)
			if len(chunk) == 0 {
				return true
			}
		}
		return visit(chunk)
	})
}

// WindowMockByNameLoader is an optional capability implemented by MockManager,
// heldScope, and scopedMockDb to resolve one visible recording by (kind, name)
// in O(1) -- checking resident memory first and then performing a single
// LookupEntryMetaByName disk lookup without scanning the cohort metadata.
type WindowMockByNameLoader interface {
	LoadWindowMockByName(kind models.Kind, name string) (*models.Mock, error)
}

// RecordedSetMockByNameLoader resolves one recording by (kind, name) in O(1)
// across the complete staged set (resident trees + on-disk DiskMocks) without
// active-view filtering or linear scans.
type RecordedSetMockByNameLoader interface {
	LoadRecordedSetMockByName(kind models.Kind, name string) (*models.Mock, error)
}

// LoadRecordedSetMockByName resolves one recording of kind by exact name in
// O(1) across the complete staged set when db (or its unwrapped base)
// implements RecordedSetMockByNameLoader. Returns (mock, supported, err).
func LoadRecordedSetMockByName(db MockMemDb, kind models.Kind, name string) (*models.Mock, bool, error) {
	if db == nil || kind == "" || name == "" {
		return nil, false, nil
	}
	if l, ok := db.(RecordedSetMockByNameLoader); ok {
		mk, err := l.LoadRecordedSetMockByName(kind, name)
		return mk, true, err
	}
	type baseProvider interface{ BaseMockDb() MockMemDb }
	seen := make(map[MockMemDb]struct{}, 4)
	cur := db
	for cur != nil {
		if _, dup := seen[cur]; dup {
			break
		}
		seen[cur] = struct{}{}
		bp, ok := cur.(baseProvider)
		if !ok {
			break
		}
		next := bp.BaseMockDb()
		if next == nil || next == cur {
			break
		}
		if l, ok := next.(RecordedSetMockByNameLoader); ok {
			mk, err := l.LoadRecordedSetMockByName(kind, name)
			return mk, true, err
		}
		cur = next
	}
	return nil, false, nil
}

// LoadWindowMockByName resolves one visible recording of kind by exact name in
// O(1) when db (or its unwrapped base) implements WindowMockByNameLoader.
// Returns (mock, supported, err).
func LoadWindowMockByName(db MockMemDb, kind models.Kind, name string) (*models.Mock, bool, error) {
	if db == nil || kind == "" || name == "" {
		return nil, false, nil
	}
	if l, ok := db.(WindowMockByNameLoader); ok {
		mk, err := l.LoadWindowMockByName(kind, name)
		return mk, true, err
	}
	type baseProvider interface{ BaseMockDb() MockMemDb }
	seen := make(map[MockMemDb]struct{}, 4)
	cur := db
	for cur != nil {
		if _, dup := seen[cur]; dup {
			break
		}
		seen[cur] = struct{}{}
		bp, ok := cur.(baseProvider)
		if !ok {
			break
		}
		next := bp.BaseMockDb()
		if next == nil || next == cur {
			break
		}
		if l, ok := next.(WindowMockByNameLoader); ok {
			mk, err := l.LoadWindowMockByName(kind, name)
			return mk, true, err
		}
		cur = next
	}
	return nil, false, nil
}

// WindowNarrowKeyLookup is an optional WindowBackstop capability that probes
// candidate window keys against the compact in-memory key index (zero body
// decodes), returning the narrowest key within [1, maxCount] or the exact
// indexed entry count for a single key (failing closed when unavailable or
// overflowed).
type WindowNarrowKeyLookup interface {
	NarrowestWindowKey(kind models.Kind, keys []string, maxCount int) (string, int, bool)
	WindowKeyIndexCount(kind models.Kind, key string) (int, bool)
}

// NarrowestWindowKey probes keys against the active off-heap window's compact
// in-memory key index (zero disk body reads) and returns the narrowest key
// whose indexed entry count lies in [1, maxCount].
func NarrowestWindowKey(db MockMemDb, kind models.Kind, keys []string, maxCount int) (string, int, bool) {
	if len(keys) == 0 || maxCount <= 0 {
		return "", 0, false
	}
	wb := unwrapWindowBackstop(db)
	if wb == nil {
		return "", 0, false
	}
	if nl, ok := wb.(WindowNarrowKeyLookup); ok {
		return nl.NarrowestWindowKey(kind, keys, maxCount)
	}
	return "", 0, false
}

// WindowKeyIndexCount returns the exact indexed entry count for key in the
// active off-heap window's compact in-memory key index (zero disk body reads),
// returning (0, false) when unavailable or when the key index overflowed.
func WindowKeyIndexCount(db MockMemDb, kind models.Kind, key string) (int, bool) {
	if key == "" {
		return 0, false
	}
	wb := unwrapWindowBackstop(db)
	if wb == nil {
		return 0, false
	}
	if nl, ok := wb.(WindowNarrowKeyLookup); ok {
		return nl.WindowKeyIndexCount(kind, key)
	}
	return 0, false
}

// SelectNarrowWindowKeys probes every key in keys against the active off-heap
// window's compact in-memory key index (zero disk body reads). It records ALL
// keys with >=1 indexed entry in present (even when count > maxCount) and
// returns the narrowest key whose count lies in [1, maxCount]. Fails closed
// (ok=false) when the index is unavailable, overflowed, or no key qualifies.
// Shared by HTTP, MySQL, MongoDB, and gRPC app-start narrow-key probes.
func SelectNarrowWindowKeys(db MockMemDb, kind models.Kind, keys []string, maxCount int) (narrowKey string, present map[string]struct{}, ok bool) {
	if len(keys) == 0 || maxCount <= 0 {
		return "", nil, false
	}
	wb := unwrapWindowBackstop(db)
	if wb == nil {
		return "", nil, false
	}
	nl, okNL := wb.(WindowNarrowKeyLookup)
	if !okNL {
		return "", nil, false
	}
	bestKey := ""
	bestCount := maxCount + 1
	for _, k := range keys {
		if k == "" {
			continue
		}
		cnt, okCnt := nl.WindowKeyIndexCount(kind, k)
		if !okCnt {
			return "", nil, false
		}
		if cnt > 0 {
			if present == nil {
				present = make(map[string]struct{}, len(keys))
			}
			present[k] = struct{}{}
			if cnt <= maxCount && cnt < bestCount {
				bestKey = k
				bestCount = cnt
			}
		}
	}
	if bestKey == "" {
		return "", nil, false
	}
	return bestKey, present, true
}

// WindowOffHeapPartitionedStreamer is an optional extension of WindowBackstop
// implemented by MockManager to stream a deferred giant cohort in two
// single-decode phases: first off-heap mocks whose name does not satisfy
// deferName, then (only if between returns true) the exact off-heap global
// indexes skipped during phase 1. Each off-heap recording is decoded at most
// once, with O(chunkSize) decoded RAM and O(len(deferred)) uint32 indexes.
type WindowOffHeapPartitionedStreamer interface {
	StreamWindowOffHeapCohortPartitioned(
		kind models.Kind,
		keys []string,
		chunkSize int,
		deferName func(name string) bool,
		visitPrimary func(chunk []*models.Mock) bool,
		between func() bool,
		visitDeferred func(chunk []*models.Mock) bool,
	) error
}

// StreamWindowOffHeapCohortPartitioned streams off-heap mocks for a giant
// cohort in two single-decode phases partitioned by deferName (evaluated on
// mock name metadata before decoding when the backing store supports
// WindowOffHeapPartitionedStreamer). Phase 1 visits non-deferred mocks, then
// between runs (if phase 1 did not stop early), and if between returns true,
// phase 2 visits the exact mocks deferred in phase 1 without re-decoding
// non-deferred entries.
func StreamWindowOffHeapCohortPartitioned(
	db MockMemDb,
	kind models.Kind,
	keys []string,
	chunkSize int,
	deferName func(name string) bool,
	visitPrimary func(chunk []*models.Mock) bool,
	between func() bool,
	visitDeferred func(chunk []*models.Mock) bool,
) error {
	wb := unwrapWindowBackstop(db)
	if wb == nil {
		if between != nil {
			between()
		}
		return nil
	}
	filter, hasFilter := db.(WindowChunkFilter)
	wrapChunk := func(fn func([]*models.Mock) bool) func([]*models.Mock) bool {
		if fn == nil {
			return func([]*models.Mock) bool { return true }
		}
		if !hasFilter {
			return fn
		}
		return func(chunk []*models.Mock) bool {
			if len(chunk) > 0 {
				chunk = filter.FilterWindowChunk(chunk)
				if len(chunk) == 0 {
					return true
				}
			}
			return fn(chunk)
		}
	}
	wp := wrapChunk(visitPrimary)
	wd := wrapChunk(visitDeferred)
	if ps, ok := wb.(WindowOffHeapPartitionedStreamer); ok {
		return ps.StreamWindowOffHeapCohortPartitioned(kind, keys, chunkSize, deferName, wp, between, wd)
	}
	// Fallback for test doubles implementing WindowBackstop without
	// WindowOffHeapPartitionedStreamer.
	stopped := false
	sawDeferred := false
	if err := wb.StreamWindowOffHeapCohort(kind, keys, chunkSize, func(chunk []*models.Mock) bool {
		if hasFilter && len(chunk) > 0 {
			chunk = filter.FilterWindowChunk(chunk)
		}
		if len(chunk) == 0 {
			return true
		}
		var primary []*models.Mock
		for _, m := range chunk {
			if m != nil && deferName != nil && m.Name != "" && deferName(m.Name) {
				sawDeferred = true
				continue
			}
			primary = append(primary, m)
		}
		if len(primary) > 0 && visitPrimary != nil && !visitPrimary(primary) {
			stopped = true
			return false
		}
		return true
	}); err != nil || stopped {
		return err
	}
	if between != nil && !between() {
		return nil
	}
	if !sawDeferred || visitDeferred == nil {
		return nil
	}
	return wb.StreamWindowOffHeapCohort(kind, keys, chunkSize, func(chunk []*models.Mock) bool {
		if hasFilter && len(chunk) > 0 {
			chunk = filter.FilterWindowChunk(chunk)
		}
		if len(chunk) == 0 {
			return true
		}
		var deferred []*models.Mock
		for _, m := range chunk {
			if m != nil && deferName != nil && m.Name != "" && deferName(m.Name) {
				deferred = append(deferred, m)
			}
		}
		if len(deferred) > 0 && !visitDeferred(deferred) {
			return false
		}
		return true
	})
}

// StreamWindowOffHeapCohortStaged streams raw off-heap staged mocks for a giant
// cohort WITHOUT applying WindowChunkFilter (exactView.keep), for exact-serving
// stateful sequence walks (servedWalk / stagedGroup) that must compute Span
// over every staged recording (spent or unoffered included) while evaluating
// liveness per member.
func StreamWindowOffHeapCohortStaged(db MockMemDb, kind models.Kind, keys []string, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	wb := unwrapWindowBackstop(db)
	if wb == nil {
		return nil
	}
	return wb.StreamWindowOffHeapCohort(kind, keys, chunkSize, visit)
}

// AdmitWindowMock admits a single served mock (e.g. selected from a transient
// giant-cohort chunk) into the resident unfiltered trees before consume.
func AdmitWindowMock(db MockMemDb, mk *models.Mock) error {
	wb := unwrapWindowBackstop(db)
	if wb == nil || mk == nil {
		return nil
	}
	return wb.AdmitWindowMock(mk)
}

// WindowKindActive reports whether db currently has off-heap unfiltered mocks
// (or an active Pass-2 window) for kind.
func WindowKindActive(db MockMemDb, kind models.Kind) bool {
	wb := unwrapWindowBackstop(db)
	return wb != nil && wb.WindowKindActive(kind)
}

// WindowMissAnnotation returns `"closest among N loaded of M unfiltered mocks"`
// when kind is windowed with N < M, or "" otherwise.
func WindowMissAnnotation(db MockMemDb, kind models.Kind) string {
	wb := unwrapWindowBackstop(db)
	if wb == nil {
		return ""
	}
	return wb.WindowMissAnnotation(kind)
}

// WindowTotalByKind returns the total (resident + off-heap) unfiltered count
// for kind when windowed, or -1 when not windowed.
func WindowTotalByKind(db MockMemDb, kind models.Kind) int {
	wb := unwrapWindowBackstop(db)
	if wb == nil {
		return -1
	}
	return wb.WindowTotalByKind(kind)
}

// WindowGlobalPoolMeta returns the precomputed global ingest metadata for kind
// (e.g. MySQL poolPlaces bitmask) when windowed, or nil otherwise.
func WindowGlobalPoolMeta(db MockMemDb, kind models.Kind) any {
	wb := unwrapWindowBackstop(db)
	if wb == nil {
		return nil
	}
	return wb.WindowGlobalPoolMeta(kind)
}

// PinWindowKind forces all remaining off-heap mocks of kind resident for the
// rest of the set (used when urlNoise is active on HTTP/1).
func PinWindowKind(db MockMemDb, kind models.Kind, reason string) error {
	wb := unwrapWindowBackstop(db)
	if wb == nil {
		return nil
	}
	return wb.PinWindowKind(kind, reason)
}

// HasCallOutcomeRecorder reports whether db carries a CallOutcomeRecorder
// so matchers can skip building CallOutcomeEvent structs on the hot path
// when no observer is installed.
func HasCallOutcomeRecorder(db MockMemDb) bool {
	return unwrapCallOutcomeRecorder(db) != nil
}

// RecordCallOutcome reports one matcher outcome (serve or miss) when a
// CallOutcomeObserver is installed on db.
func RecordCallOutcome(db MockMemDb, ev CallOutcomeEvent) {
	if r := unwrapCallOutcomeRecorder(db); r != nil {
		r.RecordCallOutcome(ev)
	}
}
