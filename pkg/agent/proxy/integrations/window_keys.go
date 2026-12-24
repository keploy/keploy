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
	windowStreamingKinds = map[models.Kind]bool{}
)

// WindowIngestAccumulator aggregates immutable per-kind metadata across ALL
// unfiltered mocks during DiskMocks.Add (for example MySQL's global poolPlaces
// redaction bitmask) so resident-only subsets never lose global metadata.
type WindowIngestAccumulator interface {
	Add(m *models.Mock)
	Result() any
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

// RegisterWindowStreamingKind declares that the matcher for kind consumes
// HasDeferredGiantCohort + StreamWindowOffHeapCohort + AdmitWindowMock, so
// UnfilteredWindow may transiently stream large cohorts that would exceed the
// resident byte budget instead of materializing every member onto the heap.
func RegisterWindowStreamingKind(kind models.Kind) {
	windowKeyMu.Lock()
	windowStreamingKinds[kind] = true
	windowKeyMu.Unlock()
}

// WindowKindStreaming reports whether kind has registered transient off-heap
// cohort streaming support.
func WindowKindStreaming(kind models.Kind) bool {
	windowKeyMu.RLock()
	ok := windowStreamingKinds[kind]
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

// ExtractWindowKeys classifies m for the Pass-2 unfiltered disk window.
// Mocks that are read-through, undated, odd-timestamped, matched by a
// models.RegisterWindowPin predicate, or of a kind without a registered
// WindowKeyExtractor are unconditionally pinned resident.
func ExtractWindowKeys(m *models.Mock) (windowKeys []string, pinned bool, protoFlags uint8) {
	if m == nil {
		return nil, true, 0
	}
	if m.IsReadThrough() || m.Spec.ReqTimestampMock.IsZero() || IsOddWindowTimestamp(m.Spec.ReqTimestampMock) || models.IsWindowPinned(m) {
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

// WindowReqTimeStreamer is optionally implemented alongside WindowBackstop to
// stream off-heap giant cohorts in monotonic chronological (ReqTimestampMock)
// order rather than canonical (SortOrder, ID) partition order.
type WindowReqTimeStreamer interface {
	StreamWindowOffHeapCohortByReqTime(kind models.Kind, keys []string, chunkSize int, visit func(chunk []*models.Mock) bool) error
}

// WindowInWindowStreamer is optionally implemented alongside WindowBackstop to
// stream the off-heap recordings of the staged timestamp window: those a
// truncated Pass-1 floor leaves out of the resident trees.
type WindowInWindowStreamer interface {
	StreamWindowOffHeapInWindow(kind models.Kind, chunkSize int, visit func(chunk []*models.Mock) bool) error
}

// WindowInWindowCohortStreamer is optionally implemented alongside
// WindowBackstop to stream only the off-heap cohort members of (kind, keys)
// whose ReqTimestampMock falls inside the staged Pass-1 timestamp window.
type WindowInWindowCohortStreamer interface {
	StreamWindowOffHeapCohortInWindow(kind models.Kind, keys []string, chunkSize int, visit func(chunk []*models.Mock) bool) error
}

// WindowCohortStampFunc stamps a shallow copy of a cached cohort stub using
// the active window's live resident set, overlay, replaced names, and mapping
// or timestamp staging state. Returns (postServe, include): when include is
// false the entry is already resident or deleted/excluded; when postServe is
// non-nil the caller should yield postServe instead of cand.
type WindowCohortStampFunc func(cand *models.Mock, globalIdx int, preSetSort int64, origLifetime models.Lifetime) (postServe *models.Mock, include bool)

// WindowCohortCache is optionally implemented alongside WindowBackstop to
// support decode-once cohort indexes scoped to the active UnfilteredWindow:
// bounded index caching, raw disk cohort streaming (independent of current
// residency), per-command live window stamping, and single-mock disk decode by
// GlobalIdx.
type WindowCohortCache interface {
	WindowCohortIndexGet(key string) (any, bool)
	WindowCohortIndexPut(key string, val any, estBytes int64)
	StreamWindowDiskCohortRaw(kind models.Kind, keys []string, chunkSize int, visit func(globalIdx int, mk *models.Mock) bool) error
	WindowCohortStamp() (WindowCohortStampFunc, bool)
	WindowDecodeOffHeapAt(globalIdx int) (*models.Mock, error)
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

func unwrapWindowReqTimeStreamer(db MockMemDb) WindowReqTimeStreamer {
	if db == nil {
		return nil
	}
	if rs, ok := db.(WindowReqTimeStreamer); ok {
		return rs
	}
	type baseProvider interface{ BaseMockDb() MockMemDb }
	if bp, ok := db.(baseProvider); ok {
		if b := bp.BaseMockDb(); b != nil && b != db {
			return unwrapWindowReqTimeStreamer(b)
		}
	}
	return nil
}

func unwrapWindowInWindowStreamer(db MockMemDb) WindowInWindowStreamer {
	if db == nil {
		return nil
	}
	if ws, ok := db.(WindowInWindowStreamer); ok {
		return ws
	}
	type baseProvider interface{ BaseMockDb() MockMemDb }
	if bp, ok := db.(baseProvider); ok {
		if b := bp.BaseMockDb(); b != nil && b != db {
			return unwrapWindowInWindowStreamer(b)
		}
	}
	return nil
}

func unwrapWindowInWindowCohortStreamer(db MockMemDb) WindowInWindowCohortStreamer {
	if db == nil {
		return nil
	}
	if ws, ok := db.(WindowInWindowCohortStreamer); ok {
		return ws
	}
	type baseProvider interface{ BaseMockDb() MockMemDb }
	if bp, ok := db.(baseProvider); ok {
		if b := bp.BaseMockDb(); b != nil && b != db {
			return unwrapWindowInWindowCohortStreamer(b)
		}
	}
	return nil
}

func unwrapWindowCohortCache(db MockMemDb) WindowCohortCache {
	if db == nil {
		return nil
	}
	if cc, ok := db.(WindowCohortCache); ok {
		return cc
	}
	type baseProvider interface{ BaseMockDb() MockMemDb }
	if bp, ok := db.(baseProvider); ok {
		if b := bp.BaseMockDb(); b != nil && b != db {
			return unwrapWindowCohortCache(b)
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

// StreamWindowOffHeapCohortByReqTime streams off-heap mocks for a giant cohort
// in monotonic chronological (ReqTimestampMock) order, filtering each chunk
// through db's WindowChunkFilter chain. Falls back to StreamWindowOffHeapCohort
// when db does not implement WindowReqTimeStreamer.
func StreamWindowOffHeapCohortByReqTime(db MockMemDb, kind models.Kind, keys []string, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	rs := unwrapWindowReqTimeStreamer(db)
	if rs == nil {
		return StreamWindowOffHeapCohort(db, kind, keys, chunkSize, visit)
	}
	filter, hasFilter := db.(WindowChunkFilter)
	return rs.StreamWindowOffHeapCohortByReqTime(kind, keys, chunkSize, func(chunk []*models.Mock) bool {
		if hasFilter && len(chunk) > 0 {
			chunk = filter.FilterWindowChunk(chunk)
			if len(chunk) == 0 {
				return true
			}
		}
		return visit(chunk)
	})
}

// StreamWindowOffHeapInWindow streams, in recorded order and bounded chunks,
// the off-heap recordings of kind inside db's staged timestamp window (the
// part of the window a truncated Pass-1 floor keeps off the heap), each chunk
// filtered through db's WindowChunkFilter chain as the resident read is.
// Readers that need every recording of the open window, not one key's cohort
// (the MySQL transaction span), read the resident window and this. No-op
// when windowing is inactive or db streams no window.
func StreamWindowOffHeapInWindow(db MockMemDb, kind models.Kind, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	ws := unwrapWindowInWindowStreamer(db)
	if ws == nil {
		return nil
	}
	filter, hasFilter := db.(WindowChunkFilter)
	return ws.StreamWindowOffHeapInWindow(kind, chunkSize, func(chunk []*models.Mock) bool {
		if hasFilter && len(chunk) > 0 {
			chunk = filter.FilterWindowChunk(chunk)
			if len(chunk) == 0 {
				return true
			}
		}
		return visit(chunk)
	})
}

// StreamWindowOffHeapCohortInWindow streams only the off-heap cohort members
// of (kind, keys) inside the staged Pass-1 timestamp window [tsStart-EdgeSkew,
// tsEnd+EdgeSkew], filtered through WindowChunkFilter. No-op in Pass-2 mapping
// mode (entire window resident) or when no cohort members are off-heap in window.
func StreamWindowOffHeapCohortInWindow(db MockMemDb, kind models.Kind, keys []string, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	ws := unwrapWindowInWindowCohortStreamer(db)
	if ws == nil {
		return nil
	}
	filter, hasFilter := db.(WindowChunkFilter)
	return ws.StreamWindowOffHeapCohortInWindow(kind, keys, chunkSize, func(chunk []*models.Mock) bool {
		if hasFilter && len(chunk) > 0 {
			chunk = filter.FilterWindowChunk(chunk)
			if len(chunk) == 0 {
				return true
			}
		}
		return visit(chunk)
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

// StreamWindowOffHeapCohortStagedByReqTime streams raw off-heap staged mocks
// for a giant cohort WITHOUT applying WindowChunkFilter in monotonic
// chronological (ReqTimestampMock) order.
func StreamWindowOffHeapCohortStagedByReqTime(db MockMemDb, kind models.Kind, keys []string, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	rs := unwrapWindowReqTimeStreamer(db)
	if rs == nil {
		return StreamWindowOffHeapCohortStaged(db, kind, keys, chunkSize, visit)
	}
	return rs.StreamWindowOffHeapCohortByReqTime(kind, keys, chunkSize, visit)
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

// WindowCohortIndexGet fetches a cached decode-once cohort index scoped to
// db's active UnfilteredWindow.
func WindowCohortIndexGet(db MockMemDb, key string) (any, bool) {
	cc := unwrapWindowCohortCache(db)
	if cc == nil {
		return nil, false
	}
	return cc.WindowCohortIndexGet(key)
}

// WindowCohortIndexPut stores a decode-once cohort index scoped to db's active
// UnfilteredWindow under a hard byte cap.
func WindowCohortIndexPut(db MockMemDb, key string, val any, estBytes int64) {
	if cc := unwrapWindowCohortCache(db); cc != nil {
		cc.WindowCohortIndexPut(key, val, estBytes)
	}
}

// StreamWindowDiskCohortRaw streams all raw disk mocks of (kind, keys) in
// ascending GlobalIdx order in bounded chunks, independent of current
// residency, so a decode-once cohort index covers every member across slides.
func StreamWindowDiskCohortRaw(db MockMemDb, kind models.Kind, keys []string, chunkSize int, visit func(globalIdx int, mk *models.Mock) bool) error {
	cc := unwrapWindowCohortCache(db)
	if cc == nil {
		return nil
	}
	return cc.StreamWindowDiskCohortRaw(kind, keys, chunkSize, visit)
}

// WindowCohortStamp returns a per-command snapshot stamper and whether Pass-2
// mapping mode is active, or (nil, false) when cohort caching is unavailable.
func WindowCohortStamp(db MockMemDb) (WindowCohortStampFunc, bool) {
	cc := unwrapWindowCohortCache(db)
	if cc == nil {
		return nil, false
	}
	return cc.WindowCohortStamp()
}

// WindowDecodeOffHeapAt decodes and stamps ONE off-heap mock at globalIdx from
// disk, honoring db's WindowChunkFilter chain.
func WindowDecodeOffHeapAt(db MockMemDb, globalIdx int) (*models.Mock, error) {
	cc := unwrapWindowCohortCache(db)
	if cc == nil {
		return nil, nil
	}
	mk, err := cc.WindowDecodeOffHeapAt(globalIdx)
	if err != nil || mk == nil {
		return nil, err
	}
	if filter, ok := db.(WindowChunkFilter); ok {
		kept := filter.FilterWindowChunk([]*models.Mock{mk})
		if len(kept) == 0 {
			return nil, nil
		}
		return kept[0], nil
	}
	return mk, nil
}

// WindowFilterMock checks a single candidate mock against db's
// WindowChunkFilter chain when present.
func WindowFilterMock(db MockMemDb, mk *models.Mock) bool {
	if mk == nil {
		return false
	}
	if filter, ok := db.(WindowChunkFilter); ok {
		return len(filter.FilterWindowChunk([]*models.Mock{mk})) > 0
	}
	return true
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
