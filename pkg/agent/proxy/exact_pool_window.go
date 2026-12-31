package proxy

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// poolWindowSortBase places mocks lazily admitted by ExactPoolWindow strictly
// after eagerly staged startupInit mocks (which use SortOrder = 1..K) while
// preserving exact canonical ascending GlobalIdx order and avoiding key/ID
// collisions in MockManager.startup.
//
// poolWindowIDBase places admitted mocks in a disjoint ID range (1<<29 +
// globalIdx) so TreeDb.idIndex never collides with eager startupInit tier-local
// IDs (0..K-1) on insert or eviction.
const (
	poolWindowSortBase int64 = 1 << 40
	poolWindowIDBase   int   = 1 << 29

	// large-cohort bounds for admitting > giantCohortThreshold (4,096) groups of
	// equal request-key-paged recordings (HTTP/2, gRPC, PostgreSQL) into
	// resident memory while keeping distinct/mixed giant cohorts on disk and
	// preventing many giant groups from accumulating simultaneously in RAM.
	maxWayBEqualGiantCohort        = 32768
	maxWayBEqualGiantResidentBytes = 128 << 20
)

type equalGiantRef struct {
	globalIdx uint32
	name      string
}

// wayBEqualGiantDisabled is a test-only toggle used by parity
// tests to compare large-cohort ON (equal giant resident) vs large-cohort OFF (deferred
// streaming) over identical random call sequences.
var wayBEqualGiantDisabled atomic.Bool

// SetWayBEqualGiantDisabledForTest disables or re-enables large-cohort equal-giant
// residency in tests.
func SetWayBEqualGiantDisabledForTest(disabled bool) {
	wayBEqualGiantDisabled.Store(disabled)
}

type poolWindowRec struct {
	globalIdx  uint32
	name       string
	kind       models.Kind
	key        models.TestModeInfo
	estBytes   int64
	equalGiant bool
}

// ExactPoolWindow backs large exact-serving outside-test pools (Exact.Pool and
// optional promoted gap workers) stored on the per-test DiskMocks without
// decoding all recordings into RAM at stage time.
//
// Small sets (at or below the residency budget) never construct an
// ExactPoolWindow and stay on the eager staging path unchanged. When active,
// only compact metadata (name, key, timestamp, offset) lives in memory and
// matching cohorts are admitted on demand into MockManager.startup through the
// shared WindowBackstop door, with boundary LRU eviction whenever admitted
// decoded bytes exceed budgetBytes and no matcher call is in flight.
//
// Lock ordering: w.mu -> m.treesMu -> TreeDb.mu (never acquires swapMu or
// round.mu while holding w.mu).
type ExactPoolWindow struct {
	store            *DiskMocks
	budgetBytes      int64
	logger           *zap.Logger
	totalCount       int
	maxFullSortOrder int64
	bootEpochs       *bootEpochIndex
	preCutoffOffHeap bool
	cutoffNano       int64
	poolNames        map[string]struct{}

	inFlight              atomic.Int64
	published             atomic.Bool
	publishGen            atomic.Uint64
	hasPendingReset       atomic.Bool
	residentBytesAtom     atomic.Int64
	evictionDeferredCount atomic.Int64

	admitCount                      atomic.Int64
	evictCount                      atomic.Int64
	keyLookupCount                  atomic.Int64
	equalGiantDecodeCount           atomic.Int64
	equalGiantActiveDecoders        atomic.Int32
	equalGiantMaxConcurrentDecoders atomic.Int32

	mu                                sync.Mutex
	beforeResetAdmittedBumpLockedHook func() // test-only hook invoked under w.mu before publishGen bump in ResetAdmitted
	beforeEqualGiantDecodeHook        func() // test-only hook invoked after reserving equalGiantKey and before chunk decode
	pendingReset                      bool
	pendingResetMgr                   *MockManager
	pinnedKinds                       map[models.Kind]bool
	resident                          map[uint32]poolWindowRec
	residentByName                    map[string]uint32
	residentByKind                    map[models.Kind]int
	residentBytes                     int64
	admitOrder                        []uint32
	completeKeys                      map[string]struct{}
	giantKeys                         map[string]struct{}
	equalGiantKey                     string
	equalGiantReserved                bool
	equalGiantResGen                  uint64
	equalGiantResDone                 chan struct{}
	equalGiantBytes                   int64
	equalGiantEntries                 []equalGiantRef
	rejectedEqualGiantKeys            map[string]struct{}
	inflightKeys                      map[string]chan struct{}

	bgExplicitMu     sync.Mutex
	bgExplicitSrc    *map[string]struct{}
	bgExplicitByKind map[models.Kind]map[uint32]string
}

// ExactPoolWindowKeyKind reports whether kind uses WindowKeyExtractor
// window keys for ExactPoolWindow paging (HTTP/1.1, MySQL, DNS).
func ExactPoolWindowKeyKind(kind models.Kind) bool {
	if !integrations.WindowKindEvictable(kind) {
		return false
	}
	switch kind {
	case models.HTTP, models.MySQL, models.DNS:
		return true
	default:
		return false
	}
}

// ExactPoolKeyPagedKind reports whether kind may stay lazily off-heap on
// ExactPoolWindow: either a built-in window-key-paged kind (HTTP, MySQL, DNS)
// or a kind opted in via integrations.RegisterExactPoolRequestKeyKind whose
// parser registers models.RegisterRequestKeys and fetches via WindowBackstop
// using the existing request-key index (no second index).
func ExactPoolKeyPagedKind(kind models.Kind) bool {
	if ExactPoolWindowKeyKind(kind) {
		return true
	}
	return integrations.ExactPoolRequestKeyKind(kind) && models.HasRequestKeys(kind)
}

// NewExactPoolWindow builds a bounded lazy pool window over store for the
// given outside-test/worker pool names (and optionally pre-cutoff startup
// entries when preCutoffOffHeap is true). Store is finalized on creation.
func NewExactPoolWindow(store *DiskMocks, budgetBytes int64, poolNames []string, preCutoffOffHeap bool, cutoff time.Time, logger *zap.Logger) (*ExactPoolWindow, error) {
	if store == nil {
		return nil, fmt.Errorf("exact pool window: nil disk store")
	}
	store.Finalize()
	if budgetBytes <= 0 {
		budgetBytes = 32 << 20
	}
	nameSet := make(map[string]struct{}, len(poolNames))
	for _, n := range poolNames {
		if n != "" {
			nameSet[n] = struct{}{}
		}
	}
	var cutNano int64
	if preCutoffOffHeap && !cutoff.IsZero() {
		cutNano = cutoff.UnixNano()
	}
	totalCount := store.Len()
	maxSort := poolWindowMaxSortOrder(store.MaxFullSortOrder(), totalCount)
	pkg.UpdateSortCounterIfHigher(maxSort)
	return &ExactPoolWindow{
		store:                  store,
		budgetBytes:            budgetBytes,
		logger:                 logger,
		totalCount:             totalCount,
		maxFullSortOrder:       maxSort,
		bootEpochs:             store.bootEpochSnapshot(),
		preCutoffOffHeap:       preCutoffOffHeap,
		cutoffNano:             cutNano,
		poolNames:              nameSet,
		pinnedKinds:            make(map[models.Kind]bool),
		resident:               make(map[uint32]poolWindowRec),
		residentByName:         make(map[string]uint32),
		residentByKind:         make(map[models.Kind]int),
		completeKeys:           make(map[string]struct{}),
		giantKeys:              make(map[string]struct{}),
		rejectedEqualGiantKeys: make(map[string]struct{}),
	}, nil
}

// BeginCall acquires the in-flight eviction guard and returns a one-shot
// release func. When the last in-flight call finishes and a ResetAdmitted
// call was deferred while calls were in flight, the release drains it.
func (w *ExactPoolWindow) BeginCall() func() {
	w.inFlight.Add(1)
	var once sync.Once
	return func() {
		once.Do(func() {
			if w.inFlight.Add(-1) == 0 && w.hasPendingReset.Load() {
				w.drainPendingReset()
			}
		})
	}
}

func (w *ExactPoolWindow) drainPendingReset() {
	w.mu.Lock()
	if !w.pendingReset || w.inFlight.Load() > 0 {
		w.mu.Unlock()
		return
	}
	mgr := w.pendingResetMgr
	w.pendingReset = false
	w.pendingResetMgr = nil
	w.hasPendingReset.Store(false)
	w.mu.Unlock()
	if mgr != nil {
		w.ResetAdmitted(mgr)
	}
}

// InFlight returns the number of matcher calls holding the in-flight guard.
func (w *ExactPoolWindow) InFlight() int64 { return w.inFlight.Load() }

// MaxStartupBootEpoch returns the highest positive recorded boot epoch in the
// backing store before cutoff, lock-free after construction.
func (w *ExactPoolWindow) MaxStartupBootEpoch(cutoff time.Time, kind models.Kind, keys ...string) int {
	if w == nil {
		return 0
	}
	return w.bootEpochs.maxBefore(cutoff, kind, keys...)
}

// Kinds returns the mock kinds present in the backing store.
func (w *ExactPoolWindow) Kinds() []models.Kind {
	if w == nil || w.store == nil {
		return nil
	}
	return w.store.KindsPresent()
}

// KindActive reports whether kind currently has active key-paged on-demand
// windowing in this pool window.
func (w *ExactPoolWindow) KindActive(kind models.Kind) bool {
	if !w.published.Load() || !ExactPoolKeyPagedKind(kind) {
		return false
	}
	if w.store.CountByKind(kind) == 0 {
		return false
	}
	w.mu.Lock()
	pinned := w.pinnedKinds[kind]
	w.mu.Unlock()
	return !pinned
}

// TotalByKind returns the total number of mocks of kind in the backing store.
func (w *ExactPoolWindow) TotalByKind(kind models.Kind) int {
	if w == nil || w.store == nil {
		return 0
	}
	return w.store.CountByKind(kind)
}

// MissAnnotation reports loaded-vs-total counts when kind still has off-heap
// mocks in this pool window.
func (w *ExactPoolWindow) MissAnnotation(kind models.Kind) string {
	total := w.store.CountByKind(kind)
	w.mu.Lock()
	res := w.residentByKind[kind]
	w.mu.Unlock()
	if total <= 0 || res >= total {
		return ""
	}
	return fmt.Sprintf("closest among %d loaded of %d pool mocks", res, total)
}

// MissAnnotationForProtocol resolves protocol (exact models.Kind or
// case-insensitive match against active window kinds) and returns its
// loaded-vs-total pool annotation for protocol-agnostic miss logs.
func (w *ExactPoolWindow) MissAnnotationForProtocol(protocol string) string {
	if w == nil || w.store == nil || protocol == "" {
		return ""
	}
	if ann := w.MissAnnotation(models.Kind(protocol)); ann != "" {
		return ann
	}
	for _, k := range w.Kinds() {
		if strings.EqualFold(string(k), protocol) {
			return w.MissAnnotation(k)
		}
	}
	return ""
}

// ResidentEqualGiantKey returns the composite "kind\x00key" currently held
// resident in memory by large-cohort ("" when none is resident or while reserved).
func (w *ExactPoolWindow) ResidentEqualGiantKey() string {
	if w == nil || !w.published.Load() {
		return ""
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.equalGiantReserved {
		return ""
	}
	return w.equalGiantKey
}

// HasDeferredGiantCohort reports whether any of keys for kind is currently
// deferred off-heap (exceeded giantCohortThreshold and is NOT resident via
// large-cohort, including cohorts evicted by Phase B). Never returns true for a
// resident large-cohort equal-giant cohort or for a key never probed by EnsureCohort.
func (w *ExactPoolWindow) HasDeferredGiantCohort(kind models.Kind, keys ...string) bool {
	return w.HasDeferredGiantCohortIn(nil, kind, keys...)
}

// hasPartialOpenGiantLocked reports whether composite key ck is currently in
// the open-test third state ("on disk, ask by stream") on view v itself,
// validated against w and w.publishGen. Caller must hold w.mu.
func (w *ExactPoolWindow) hasPartialOpenGiantLocked(v *exactView, ck string) bool {
	if v == nil || v.test == "" {
		return false
	}
	if _, done := w.completeKeys[ck]; done {
		return false
	}
	pubGen := w.publishGen.Load()
	v.partialGiantMu.Lock()
	partial := v.partialGiantWin == w && v.partialGiantGen == pubGen && len(v.partialGiantKeys) > 0
	if partial {
		_, partial = v.partialGiantKeys[ck]
	}
	v.partialGiantMu.Unlock()
	return partial
}

// HasDeferredGiantCohortIn is the view-aware form of HasDeferredGiantCohort:
// in addition to w.giantKeys, it returns true for keys in the open-test third
// state ("on disk, ask by stream") stored on v itself.
func (w *ExactPoolWindow) HasDeferredGiantCohortIn(v *exactView, kind models.Kind, keys ...string) bool {
	if !w.published.Load() || len(keys) == 0 || !ExactPoolKeyPagedKind(kind) {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.pinnedKinds[kind] {
		return false
	}
	for _, k := range keys {
		if k == "" {
			continue
		}
		ck := string(kind) + "\x00" + k
		if _, giant := w.giantKeys[ck]; giant {
			return true
		}
		if w.hasPartialOpenGiantLocked(v, ck) {
			return true
		}
	}
	return false
}

// HasGiantCohort reports whether any of keys for kind belongs to a known giant
// cohort (> giantCohortThreshold) that is EITHER deferred/evicted off-heap OR
// currently held resident in memory by large-cohort equal-giant admission. Never
// probes keys that have not been seen by EnsureCohort, so never-loaded keys
// (such as gRPC method keys) keep answering false.
func (w *ExactPoolWindow) HasGiantCohort(kind models.Kind, keys ...string) bool {
	return w.HasGiantCohortIn(nil, kind, keys...)
}

// HasGiantCohortIn is the view-aware form of HasGiantCohort, also reporting
// true for keys in the open-test third state ("on disk, ask by stream") while
// v matches the open test view that observed the key as partly hidden.
func (w *ExactPoolWindow) HasGiantCohortIn(v *exactView, kind models.Kind, keys ...string) bool {
	if !w.published.Load() || len(keys) == 0 || !ExactPoolKeyPagedKind(kind) {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.pinnedKinds[kind] {
		return false
	}
	for _, k := range keys {
		if k == "" {
			continue
		}
		ck := string(kind) + "\x00" + k
		if _, giant := w.giantKeys[ck]; giant {
			return true
		}
		if w.hasPartialOpenGiantLocked(v, ck) {
			return true
		}
		if w.equalGiantKey == ck && !w.equalGiantReserved {
			return true
		}
	}
	return false
}

func (w *ExactPoolWindow) hasPoolEntry(name string, placeTsNano int64) bool {
	if name != "" {
		if _, ok := w.poolNames[name]; ok {
			return true
		}
	}
	if w.preCutoffOffHeap {
		return placeTsNano == 0 || placeTsNano < w.cutoffNano
	}
	return false
}

func visibleInOpenTest(v *exactView, name string) bool {
	if v == nil || v.test == "" {
		return true
	}
	if v.isWorker(name) {
		return true
	}
	if v.bg != nil && v.bg.inPool(name) {
		return true
	}
	if v.declared != nil && v.declared.has(name) {
		return true
	}
	return false
}

func startupHasName(m *MockManager, name string) bool {
	if name == "" {
		return false
	}
	m.treesMu.RLock()
	st := m.startup
	m.treesMu.RUnlock()
	if st == nil {
		return false
	}
	return st.findByName(name) != nil
}

// poolWindowMaxSortOrder computes an upper bound on every SortOrder that
// stampPoolWindowMock can assign to entries in a store with raw max sort order
// rawMax and totalCount entries. Advancing pkg.SortCounter to this bound keeps
// pkg.GetNextSortNum strictly above every lazily admitted or streamed mock so
// ConsumeReuse updates move served mocks to the back of m.startup instead of
// inverting them to the front.
func poolWindowMaxSortOrder(rawMax int64, totalCount int) int64 {
	minBase := poolWindowSortBase + int64(totalCount)
	if rawMax <= 0 {
		return minBase
	}
	if rawMax < poolWindowSortBase {
		if shifted := poolWindowSortBase + rawMax; shifted > minBase {
			return shifted
		}
		return minBase
	}
	// A store with rawMax >= poolWindowSortBase may still contain entries with
	// raw SortOrder just below poolWindowSortBase that stampPoolWindowMock
	// shifts up to at most 2*poolWindowSortBase - 1.
	maxVal := max(rawMax, minBase)
	if shiftedCap := 2*poolWindowSortBase - 1; shiftedCap > maxVal {
		return shiftedCap
	}
	return maxVal
}

func startupFindByNameAndKind(m *MockManager, name string, kind models.Kind) *models.Mock {
	if name == "" {
		return nil
	}
	m.treesMu.RLock()
	st := m.startup
	m.treesMu.RUnlock()
	if st == nil {
		return nil
	}
	mk, _ := st.findByNameAndKind(name, kind)
	return mk
}

func stampPoolWindowMock(mk *models.Mock, globalIdx int, setGen uint64) {
	mk.TestModeInfo.StagedSet = setGen
	mk.TestModeInfo.ID = poolWindowIDBase + globalIdx
	if mk.TestModeInfo.SortOrder == 0 {
		mk.TestModeInfo.SortOrder = poolWindowSortBase + int64(globalIdx) + 1
	} else if mk.TestModeInfo.SortOrder < poolWindowSortBase {
		mk.TestModeInfo.SortOrder += poolWindowSortBase
	}
	mk.MarkPooled()
}

func poolWindowRawGlobalIdx(id int) int {
	if id >= poolWindowIDBase {
		return id - poolWindowIDBase
	}
	return id
}

// isActiveFor reports whether w is still the published ExactPoolWindow
// currently attached to m. Checked before disk I/O and re-verified under
// m.treesMu.Lock so a detached window from an earlier set can never mutate a
// newer set's trees or outside-pool state.
func (w *ExactPoolWindow) isActiveFor(m *MockManager) bool {
	return w != nil && m != nil && w.published.Load() && m.poolWin.Load() == w
}

// EnsureCohort admits every off-heap outside-pool mock of kind indexed under
// keys (up to giantCohortThreshold per key) into MockManager.startup using
// m.activeReadView(). Cohorts larger than giantCohortThreshold are marked in
// giantKeys for transient streaming via StreamOffHeapCohort.
func (w *ExactPoolWindow) EnsureCohort(m *MockManager, kind models.Kind, keys ...string) error {
	if m == nil {
		return nil
	}
	return w.EnsureCohortIn(m, m.activeReadView(), kind, keys...)
}

// EnsureCohortIn admits every off-heap outside-pool mock of kind indexed under
// keys visible in v (the call's read view, such as heldScope.readView() or
// MockManager.activeReadView()) into MockManager.startup.
func (w *ExactPoolWindow) EnsureCohortIn(m *MockManager, v *exactView, kind models.Kind, keys ...string) error {
	if !w.isActiveFor(m) || len(keys) == 0 || !ExactPoolKeyPagedKind(kind) {
		return nil
	}
	if v == nil {
		return nil
	}
	pkg.UpdateSortCounterIfHigher(w.maxFullSortOrder)
	for attempt := 0; attempt < 4; attempt++ {
		retry, err := w.ensureCohortOnce(m, v, kind, keys...)
		if err != nil || !retry {
			return err
		}
	}
	return nil
}

func (w *ExactPoolWindow) ensureCohortOnce(m *MockManager, v *exactView, kind models.Kind, keys ...string) (bool, error) {
	var (
		setGen           uint64
		pubGen           uint64
		missingKeys      []string
		missingComposite []string
		ownedInflight    []string
		doneCh           chan struct{}
		waitedOnce       bool
	)
	for {
		w.mu.Lock()
		if !w.isActiveFor(m) || w.pinnedKinds[kind] {
			w.mu.Unlock()
			return false, nil
		}
		setGen = m.setGen.Load()
		pubGen = w.publishGen.Load()
		missingKeys = missingKeys[:0]
		missingComposite = missingComposite[:0]
		var waitCh chan struct{}
		waitOnReservation := false
		for _, k := range keys {
			if k == "" {
				continue
			}
			ck := string(kind) + "\x00" + k
			if _, done := w.completeKeys[ck]; done {
				continue
			}
			if _, giant := w.giantKeys[ck]; giant {
				continue
			}
			if w.hasPartialOpenGiantLocked(v, ck) {
				continue
			}
			if w.equalGiantKey == ck && w.equalGiantReserved && w.equalGiantResDone != nil {
				waitCh = w.equalGiantResDone
				waitOnReservation = true
				break
			}
			if !waitedOnce {
				ik := ck + "\x00" + v.test
				if ch, busy := w.inflightKeys[ik]; busy {
					waitCh = ch
					break
				}
			}
			missingKeys = append(missingKeys, k)
			missingComposite = append(missingComposite, ck)
		}
		if waitCh != nil {
			prevPubGen := pubGen
			if !waitOnReservation {
				waitedOnce = true
			}
			w.mu.Unlock()
			<-waitCh
			if w.publishGen.Load() != prevPubGen {
				// publishGen moved while waiting: re-enter singleflight so all
				// woken callers do not decode the same cohort side-by-side (F3).
				waitedOnce = false
			}
			continue
		}
		if len(missingKeys) == 0 {
			w.mu.Unlock()
			return false, nil
		}
		// Only register inflightKeys on the first pass; a caller that already
		// waited once and still finds missing keys (e.g. a partly visible key
		// inside an open test that cannot be marked complete) scans directly as
		// base does so concurrent callers never serialize one behind another.
		if !waitedOnce {
			if w.inflightKeys == nil {
				w.inflightKeys = make(map[string]chan struct{}, 8)
			}
			doneCh = make(chan struct{})
			ownedInflight = make([]string, 0, len(missingComposite))
			for _, ck := range missingComposite {
				ik := ck + "\x00" + v.test
				if _, exists := w.inflightKeys[ik]; !exists {
					w.inflightKeys[ik] = doneCh
					ownedInflight = append(ownedInflight, ik)
				}
			}
		}
		w.mu.Unlock()
		break
	}
	if doneCh != nil {
		defer func() {
			w.mu.Lock()
			for _, ik := range ownedInflight {
				if w.inflightKeys[ik] == doneCh {
					delete(w.inflightKeys, ik)
				}
			}
			w.mu.Unlock()
			close(doneCh)
		}()
	}

	useReqKeys := !ExactPoolWindowKeyKind(kind) && integrations.ExactPoolRequestKeyKind(kind)
	var unionIdxs []uint32
	var preDecoded []IndexedMock
	var equalGiantEligible []uint32
	var admittedComposite []string
	var admittedEqualGiant string
	var reservedEqualGiantOwned bool
	var reservedEqualGiantGen uint64
	var deferredGiant []string
	var partialOpenGiant []string
	retryAfterWait := false
	defer func() {
		if reservedEqualGiantOwned && admittedEqualGiant != "" {
			w.mu.Lock()
			if w.equalGiantKey == admittedEqualGiant && w.equalGiantReserved && w.equalGiantResGen == reservedEqualGiantGen {
				w.equalGiantKey = ""
				w.releaseEqualGiantResLocked()
			}
			w.mu.Unlock()
		}
	}()
	for i, k := range missingKeys {
		// Fast path inside an open test when no outside-pool, worker,
		// background, or declared sessionCall recordings are visible at all:
		// zero eligible pool entries exist, so never flag giant or scan disk
		// metadata (applies to BOTH request-key and window-key kinds so an
		// open test hiding the pool never marks a giant key deferred).
		if v.test != "" && len(v.pool) == 0 && v.workerCount() == 0 && v.bg == nil && v.declared == nil && !w.preCutoffOffHeap {
			continue
		}
		w.keyLookupCount.Add(1)
		var idxs []uint32
		if useReqKeys {
			var err error
			idxs, err = w.store.LookupRequestKeyGlobalIdxs(kind, []string{k})
			if err != nil {
				return false, err
			}
			if len(idxs) == 0 {
				admittedComposite = append(admittedComposite, missingComposite[i])
				continue
			}
		} else {
			sum, err := w.store.WindowKeySummary(k)
			if err != nil {
				return false, err
			}
			if sum.TotalCount == 0 {
				admittedComposite = append(admittedComposite, missingComposite[i])
				continue
			}
			idxs, err = w.store.LookupWindowKeyGlobalIdxs(k)
			if err != nil {
				return false, err
			}
		}
		// Count only outside-pool entries (never test-owned mocks) against
		// giantCohortThreshold so large test-owned routes never force the
		// giant path, while genuine >4,096 outside-pool cohorts defer once in
		// w.giantKeys without bulk-admitting thousands of gap mocks mid-test.
		keyPartial := false
		poolCount := 0
		keyGiant := false
		var keyIdxs []uint32
		for _, g := range idxs {
			meta, ok, mErr := w.store.LookupEntryMetaAt(int(g))
			if mErr != nil {
				return false, mErr
			}
			if !ok || meta.Kind != kind {
				continue
			}
			if !w.hasPoolEntry(meta.Name, meta.PlaceTsNano) {
				continue
			}
			poolCount++
			if poolCount > giantCohortThreshold {
				keyGiant = true
				break
			}
			if v.test != "" && !visibleInOpenTest(v, meta.Name) {
				keyPartial = true
				continue
			}
			if startupHasName(m, meta.Name) {
				continue
			}
			keyIdxs = append(keyIdxs, g)
		}
		if keyGiant {
			// Third state: a >4,096 key partly hidden by an open
			// test stays on disk and is marked "ask by stream" ONLY for this
			// open test view v (never in giantKeys or completeKeys).
			if v.test != "" && keyPartial {
				partialOpenGiant = append(partialOpenGiant, missingComposite[i])
				continue
			}
			if useReqKeys && admittedEqualGiant == "" {
				eqDecoded, eqEligible, eqPartial, eqWaitHandled, eqReserved, eqResGen, eqOK, eqErr := w.tryDecodeEqualGiantCohort(m, v, setGen, pubGen, kind, missingComposite[i], idxs)
				if eqErr != nil {
					return false, eqErr
				}
				if eqOK {
					preDecoded = append(preDecoded, eqDecoded...)
					equalGiantEligible = eqEligible
					admittedEqualGiant = missingComposite[i]
					reservedEqualGiantOwned = eqReserved
					reservedEqualGiantGen = eqResGen
					if !eqPartial {
						admittedComposite = append(admittedComposite, missingComposite[i])
					}
					continue
				}
				if eqPartial && v.test != "" {
					partialOpenGiant = append(partialOpenGiant, missingComposite[i])
					continue
				}
				if eqWaitHandled {
					// Waited on equalGiantResDone or saw publishGen advance:
					// re-check on a fresh attempt after releasing singleflight
					// so a gap caller never leaves the key neither loaded nor
					// marked (strict F3 / mem C).
					retryAfterWait = true
					continue
				}
			}
			deferredGiant = append(deferredGiant, missingComposite[i])
			continue
		}
		unionIdxs = append(unionIdxs, keyIdxs...)
		if !keyPartial {
			admittedComposite = append(admittedComposite, missingComposite[i])
		}
	}

	if len(partialOpenGiant) > 0 && v.test != "" {
		w.mu.Lock()
		if w.isActiveFor(m) && m.setGen.Load() == setGen && w.publishGen.Load() == pubGen {
			v.partialGiantMu.Lock()
			if v.partialGiantWin != w || v.partialGiantGen != pubGen || v.partialGiantKeys == nil {
				v.partialGiantWin = w
				v.partialGiantGen = pubGen
				v.partialGiantKeys = make(map[string]struct{}, len(partialOpenGiant))
			}
			for _, ck := range partialOpenGiant {
				if _, done := w.completeKeys[ck]; done {
					continue
				}
				if _, giant := w.giantKeys[ck]; giant {
					continue
				}
				v.partialGiantKeys[ck] = struct{}{}
			}
			v.partialGiantMu.Unlock()
		}
		w.mu.Unlock()
	}

	if len(deferredGiant) > 0 {
		w.mu.Lock()
		if w.isActiveFor(m) && m.setGen.Load() == setGen && w.publishGen.Load() == pubGen {
			for _, ck := range deferredGiant {
				// F4: never keep a key in both completeKeys and giantKeys.
				if _, done := w.completeKeys[ck]; done {
					continue
				}
				w.giantKeys[ck] = struct{}{}
			}
		}
		w.mu.Unlock()
	}
	if len(unionIdxs) > 1 {
		slices.Sort(unionIdxs)
		unionIdxs = slices.Compact(unionIdxs)
	}

	w.mu.Lock()
	if w.pinnedKinds[kind] {
		w.mu.Unlock()
		return false, nil
	}
	var toDecode []uint32
	for _, g := range unionIdxs {
		if _, ok := w.resident[g]; !ok {
			toDecode = append(toDecode, g)
		}
	}
	w.mu.Unlock()

	var decoded []IndexedMock
	if len(toDecode) > 0 {
		var err error
		decoded, err = w.store.LoadGlobalIdxsWithIdx(toDecode)
		if err != nil {
			return false, err
		}
	}
	preDecodedStart := len(decoded)
	if len(preDecoded) > 0 {
		decoded = append(decoded, preDecoded...)
	}

	w.mu.Lock()
	if !w.isActiveFor(m) || m.setGen.Load() != setGen || w.publishGen.Load() != pubGen || w.pinnedKinds[kind] {
		w.mu.Unlock()
		return retryAfterWait, nil
	}
	dropEqualGiant := admittedEqualGiant != "" && w.equalGiantKey != "" && w.equalGiantKey != admittedEqualGiant
	if dropEqualGiant {
		decoded = decoded[:preDecodedStart]
	}
	m.treesMu.Lock()
	if !w.isActiveFor(m) || m.setGen.Load() != setGen || w.publishGen.Load() != pubGen {
		m.treesMu.Unlock()
		w.mu.Unlock()
		return retryAfterWait, nil
	}
	var newEntries []treeBatchEntry
	for idx, im := range decoded {
		ug := uint32(im.GlobalIdx)
		if _, already := w.resident[ug]; already {
			continue
		}
		if im.Mock == nil || im.Mock.Kind != kind {
			continue
		}
		if im.Mock.Name != "" {
			if _, dup := w.residentByName[im.Mock.Name]; dup {
				continue
			}
		}
		stampPoolWindowMock(im.Mock, im.GlobalIdx, setGen)
		est := estimateDecodedMockBytes(im.Mock)
		w.resident[ug] = poolWindowRec{
			globalIdx:  ug,
			name:       im.Mock.Name,
			kind:       im.Mock.Kind,
			key:        im.Mock.TestModeInfo,
			estBytes:   est,
			equalGiant: !dropEqualGiant && idx >= preDecodedStart,
		}
		if im.Mock.Name != "" {
			w.residentByName[im.Mock.Name] = ug
		}
		w.residentByKind[im.Mock.Kind]++
		w.residentBytes += est
		w.residentBytesAtom.Store(w.residentBytes)
		w.admitOrder = append(w.admitOrder, ug)
		newEntries = append(newEntries, treeBatchEntry{key: im.Mock.TestModeInfo, mk: im.Mock})
	}
	if len(newEntries) > 0 {
		w.admitCount.Add(int64(len(newEntries)))
		if m.startup == nil {
			m.startup = NewTreeDb(customComparator)
		}
		if m.tierNameIndexEnabled.Load() {
			m.startup.enableNameIndex()
		}
		m.startup.insertBatchIncremental(newEntries)
		if kind != "" {
			if m.startupKinds == nil {
				m.startupKinds = make(map[models.Kind]bool, 4)
			}
			m.startupKinds[kind] = true
		}
		if kind == models.DNS {
			for _, e := range newEntries {
				m.appendStatelessDNSLocked(e.mk)
			}
		}
		m.notePoolWindowAdmitted(newEntries)
	}
	m.treesMu.Unlock()
	// Bump revisions while w.mu is still held (revMu is a leaf) and BEFORE
	// marking keys complete so any concurrent caller observing completeKeys
	// also observes the updated revision.
	if len(newEntries) > 0 {
		pkg.UpdateSortCounterIfHigher(w.maxFullSortOrder)
		m.bumpRevisionKind(kind)
		m.bumpSessionKind(kind)
		m.bumpOutsidePoolRevisionKind(kind)
	}
	if admittedEqualGiant != "" {
		if dropEqualGiant {
			if _, done := w.completeKeys[admittedEqualGiant]; !done {
				w.giantKeys[admittedEqualGiant] = struct{}{}
			}
		} else {
			// Tag every resident recording of the equal-giant group (both newly
			// decoded and already resident) and recompute exact group bytes so
			// EvictOverBudget always knows the group's full resident footprint
			// and evicts it whole or not at all.
			if len(equalGiantEligible) > 1 {
				slices.Sort(equalGiantEligible)
				equalGiantEligible = slices.Compact(equalGiantEligible)
			}
			var totalEqBytes int64
			eqEntries := make([]equalGiantRef, 0, len(equalGiantEligible))
			for _, ug := range equalGiantEligible {
				if rec, ok := w.resident[ug]; ok {
					if !rec.equalGiant {
						rec.equalGiant = true
						w.resident[ug] = rec
					}
					totalEqBytes += rec.estBytes
					eqEntries = append(eqEntries, equalGiantRef{globalIdx: ug, name: rec.name})
				}
			}
			delete(w.giantKeys, admittedEqualGiant)
			w.equalGiantKey = admittedEqualGiant
			w.equalGiantBytes = totalEqBytes
			w.equalGiantEntries = eqEntries
			w.releaseEqualGiantResLocked()
		}
		reservedEqualGiantOwned = false
	}
	for _, ck := range admittedComposite {
		if dropEqualGiant && ck == admittedEqualGiant {
			continue
		}
		// F4: delete giant mark in the exact same locked step as completeKeys.
		delete(w.giantKeys, ck)
		w.completeKeys[ck] = struct{}{}
	}
	w.mu.Unlock()
	return retryAfterWait, nil
}

// releaseEqualGiantResLocked clears equalGiantReserved and wakes any waiters
// blocked on equalGiantResDone. Caller must hold w.mu.
func (w *ExactPoolWindow) releaseEqualGiantResLocked() {
	w.equalGiantReserved = false
	if w.equalGiantResDone != nil {
		close(w.equalGiantResDone)
		w.equalGiantResDone = nil
	}
}

// tryDecodeEqualGiantCohort implements large-cohort for request-key-paged kinds
// (HTTP/2, gRPC, PostgreSQL, Redis, Memcached, Couchbase): when a cohort
// exceeds giantCohortThreshold (4,096) and every recording in the cohort
// carries the exact same request, reserve the single equal-giant slot under
// w.mu, decode, and admit the cohort into resident memory once; otherwise
// release any reservation and return ok=false so distinct/mixed/additional
// giant cohorts stay deferred on disk.
func (w *ExactPoolWindow) tryDecodeEqualGiantCohort(
	m *MockManager,
	v *exactView,
	setGen, pubGen uint64,
	kind models.Kind,
	compositeKey string,
	idxs []uint32,
) ([]IndexedMock, []uint32, bool, bool, bool, uint64, bool, error) {
	if wayBEqualGiantDisabled.Load() {
		return nil, nil, false, false, false, 0, false, nil
	}
	if len(idxs) > maxWayBEqualGiantCohort {
		w.mu.Lock()
		w.rejectedEqualGiantKeys[compositeKey] = struct{}{}
		w.mu.Unlock()
		return nil, nil, false, false, false, 0, false, nil
	}
	w.mu.Lock()
	if _, rejected := w.rejectedEqualGiantKeys[compositeKey]; rejected {
		w.mu.Unlock()
		return nil, nil, false, false, false, 0, false, nil
	}
	if w.equalGiantKey != "" && w.equalGiantKey != compositeKey {
		w.mu.Unlock()
		return nil, nil, false, false, false, 0, false, nil
	}
	if w.equalGiantKey == compositeKey && w.equalGiantReserved {
		resDone := w.equalGiantResDone
		w.mu.Unlock()
		if resDone != nil {
			<-resDone
		}
		return nil, nil, false, true, false, 0, false, nil
	}
	decodeHook := w.beforeEqualGiantDecodeHook
	w.mu.Unlock()

	admitted := false
	permanentReject := false
	markGiantOnErr := false
	reservedNow := false
	var myResGen uint64
	defer func() {
		if admitted {
			return
		}
		w.mu.Lock()
		if reservedNow && w.equalGiantKey == compositeKey && w.equalGiantReserved && w.equalGiantResGen == myResGen {
			w.equalGiantKey = ""
			w.releaseEqualGiantResLocked()
		}
		if permanentReject {
			w.rejectedEqualGiantKeys[compositeKey] = struct{}{}
		}
		if markGiantOnErr && w.isActiveFor(m) && m.setGen.Load() == setGen && w.publishGen.Load() == pubGen {
			if _, done := w.completeKeys[compositeKey]; !done {
				w.giantKeys[compositeKey] = struct{}{}
			}
		}
		w.mu.Unlock()
	}()

	// O(1) 4-sample fast reject BEFORE reserving the single equal-giant slot
	// or scanning all len(idxs) metadata rows so distinct coarse-key cohorts
	// (e.g. 30,000 distinct reads on the same SQL/RPC/path) stay on disk in
	// < 0.5 ms without ever transiently locking out a true equal-giant group.
	sampleIdxs := make([]uint32, 0, 4)
	nIdx := len(idxs)
	sampleStarts := []int{0, nIdx / 3, (2 * nIdx) / 3, nIdx - 1}
	seenSample := make(map[uint32]struct{}, 4)
	for si, startPos := range sampleStarts {
		step := 1
		if si == len(sampleStarts)-1 {
			step = -1
		}
		for probe := 0; probe < 16; probe++ {
			pos := startPos + probe*step
			if pos < 0 || pos >= nIdx {
				break
			}
			g := idxs[pos]
			if _, dup := seenSample[g]; dup {
				continue
			}
			meta, ok, mErr := w.store.LookupEntryMetaAt(int(g))
			if mErr != nil {
				markGiantOnErr = true
				return nil, nil, false, false, false, 0, false, mErr
			}
			if !ok || meta.Kind != kind || !w.hasPoolEntry(meta.Name, meta.PlaceTsNano) {
				continue
			}
			seenSample[g] = struct{}{}
			sampleIdxs = append(sampleIdxs, g)
			break
		}
	}
	var ref *models.Mock
	var avgSampleEst int64
	if len(sampleIdxs) >= 2 {
		slices.Sort(sampleIdxs)
		sampleIdxs = slices.Compact(sampleIdxs)
		samples, err := w.store.LoadGlobalIdxsWithIdx(sampleIdxs)
		if err != nil {
			markGiantOnErr = true
			return nil, nil, false, false, false, 0, false, err
		}
		if len(samples) < 2 || samples[0].Mock == nil {
			permanentReject = true
			return nil, nil, false, false, false, 0, false, nil
		}
		ref = samples[0].Mock
		var sampleEstSum int64
		for _, s := range samples {
			sampleEstSum += estimateDecodedMockBytes(s.Mock)
		}
		avgSampleEst = sampleEstSum / int64(len(samples))
		for _, s := range samples[1:] {
			if !sameEqualCohortRequest(ref, s.Mock) {
				permanentReject = true
				return nil, nil, false, false, false, 0, false, nil
			}
		}
	}

	// Atomically reserve the single equal-giant slot under w.mu only AFTER the
	// O(1) 4-sample check passed, so concurrent 20-group equal loads admit at
	// most one group while rejected mixed groups never displace an equal group.
	// If another caller already reserved compositeKey, wait on equalGiantResDone
	// instead of decoding a second copy in parallel (F3).
	w.mu.Lock()
	if !w.isActiveFor(m) || m.setGen.Load() != setGen || w.publishGen.Load() != pubGen {
		w.mu.Unlock()
		return nil, nil, false, true, false, 0, false, nil
	}
	if w.equalGiantKey != "" && w.equalGiantKey != compositeKey {
		w.mu.Unlock()
		return nil, nil, false, false, false, 0, false, nil
	}
	if w.equalGiantKey == compositeKey && w.equalGiantReserved {
		resDone := w.equalGiantResDone
		w.mu.Unlock()
		if resDone != nil {
			<-resDone
		}
		return nil, nil, false, true, false, 0, false, nil
	}
	if w.equalGiantKey == "" {
		w.equalGiantResGen++
		w.equalGiantKey = compositeKey
		w.equalGiantReserved = true
		w.equalGiantResDone = make(chan struct{})
		myResGen = w.equalGiantResGen
		reservedNow = true
	}
	w.mu.Unlock()

	keyPartial := false
	eligible := make([]uint32, 0, len(idxs))
	toDecode := make([]uint32, 0, len(idxs))
	for _, g := range idxs {
		meta, ok, mErr := w.store.LookupEntryMetaAt(int(g))
		if mErr != nil {
			markGiantOnErr = true
			return nil, nil, false, false, false, 0, false, mErr
		}
		if !ok || meta.Kind != kind {
			continue
		}
		if !w.hasPoolEntry(meta.Name, meta.PlaceTsNano) {
			continue
		}
		eligible = append(eligible, g)
		if len(eligible) > maxWayBEqualGiantCohort {
			permanentReject = true
			return nil, nil, false, false, false, 0, false, nil
		}
		if v.test != "" && !visibleInOpenTest(v, meta.Name) {
			keyPartial = true
			continue
		}
		if startupHasName(m, meta.Name) {
			continue
		}
		toDecode = append(toDecode, g)
	}
	if len(eligible) <= giantCohortThreshold || keyPartial {
		return nil, nil, keyPartial, false, false, 0, false, nil
	}
	if ref == nil {
		// Fallback 4-sample check if sparse test-owned entries prevented 2
		// pool-eligible hits in the quick probe positions above.
		fbSamples := []uint32{
			eligible[0],
			eligible[1],
			eligible[len(eligible)/2],
			eligible[len(eligible)-1],
		}
		slices.Sort(fbSamples)
		fbSamples = slices.Compact(fbSamples)
		samples, err := w.store.LoadGlobalIdxsWithIdx(fbSamples)
		if err != nil {
			markGiantOnErr = true
			return nil, nil, false, false, false, 0, false, err
		}
		if len(samples) < 2 || samples[0].Mock == nil {
			permanentReject = true
			return nil, nil, false, false, false, 0, false, nil
		}
		ref = samples[0].Mock
		var sampleEstSum int64
		for _, s := range samples {
			sampleEstSum += estimateDecodedMockBytes(s.Mock)
		}
		avgSampleEst = sampleEstSum / int64(len(samples))
		for _, s := range samples[1:] {
			if !sameEqualCohortRequest(ref, s.Mock) {
				permanentReject = true
				return nil, nil, false, false, false, 0, false, nil
			}
		}
	}
	if avgSampleEst > 0 && avgSampleEst*int64(len(eligible)) > maxWayBEqualGiantResidentBytes {
		permanentReject = true
		return nil, nil, false, false, false, 0, false, nil
	}

	// Filter out indexes already resident before bulk decode, while keeping
	// full request-equality verification on every decoded mock so a mixed
	// cohort with a different request hidden between sample points still
	// stays on disk.
	w.mu.Lock()
	var missingIdxs []uint32
	for _, g := range toDecode {
		if _, ok := w.resident[g]; !ok {
			missingIdxs = append(missingIdxs, g)
		}
	}
	w.mu.Unlock()

	if len(missingIdxs) == 0 {
		admitted = true
		return nil, eligible, keyPartial, false, reservedNow, myResGen, true, nil
	}
	slices.Sort(missingIdxs)
	missingIdxs = slices.Compact(missingIdxs)

	if decodeHook != nil {
		decodeHook()
	}
	if !w.isActiveFor(m) || m.setGen.Load() != setGen || w.publishGen.Load() != pubGen {
		return nil, nil, false, true, false, 0, false, nil
	}

	active := w.equalGiantActiveDecoders.Add(1)
	defer w.equalGiantActiveDecoders.Add(-1)
	for {
		prevMax := w.equalGiantMaxConcurrentDecoders.Load()
		if active <= prevMax || w.equalGiantMaxConcurrentDecoders.CompareAndSwap(prevMax, active) {
			break
		}
	}
	w.equalGiantDecodeCount.Add(1)

	const verifyChunk = 1024
	decoded := make([]IndexedMock, 0, len(missingIdxs))
	var estTotal int64
	for pos := 0; pos < len(missingIdxs); pos += verifyChunk {
		if !w.isActiveFor(m) || m.setGen.Load() != setGen || w.publishGen.Load() != pubGen {
			return nil, nil, false, true, false, 0, false, nil
		}
		end := pos + verifyChunk
		if end > len(missingIdxs) {
			end = len(missingIdxs)
		}
		chunk, cErr := w.store.LoadGlobalIdxsWithIdx(missingIdxs[pos:end])
		if cErr != nil {
			markGiantOnErr = true
			return nil, nil, false, false, false, 0, false, cErr
		}
		for _, im := range chunk {
			if !sameEqualCohortRequest(ref, im.Mock) {
				permanentReject = true
				return nil, nil, false, false, false, 0, false, nil
			}
			estTotal += estimateDecodedMockBytes(im.Mock)
			if estTotal > maxWayBEqualGiantResidentBytes {
				permanentReject = true
				return nil, nil, false, false, false, 0, false, nil
			}
			decoded = append(decoded, im)
		}
	}
	admitted = true
	return decoded, eligible, keyPartial, false, reservedNow, myResGen, true, nil
}

// sameEqualCohortRequest reports whether a and b carry the exact same
// wire-level request identity for request-key-paged large-cohort equal-group
// admission (ignoring mock name and timestamps).
func sameEqualCohortRequest(a, b *models.Mock) bool {
	if a == nil || b == nil || a.Kind != b.Kind {
		return false
	}
	switch a.Kind {
	case models.HTTP2:
		ra, rb := a.Spec.HTTP2Req, b.Spec.HTTP2Req
		if ra == nil || rb == nil {
			return false
		}
		return ra.Method == rb.Method &&
			ra.URL == rb.URL &&
			ra.Authority == rb.Authority &&
			ra.Scheme == rb.Scheme &&
			ra.Body == rb.Body &&
			maps.Equal(ra.Headers, rb.Headers)
	case models.GRPC_EXPORT:
		ra, rb := a.Spec.GRPCReq, b.Spec.GRPCReq
		if ra == nil || rb == nil {
			return false
		}
		if !maps.Equal(ra.Headers.PseudoHeaders, rb.Headers.PseudoHeaders) ||
			!maps.Equal(ra.Headers.OrdinaryHeaders, rb.Headers.OrdinaryHeaders) {
			return false
		}
		ma, mb := ra.AllMessages(), rb.AllMessages()
		if len(ma) != len(mb) {
			return false
		}
		for i := range ma {
			if ma[i].CompressionFlag != mb[i].CompressionFlag ||
				ma[i].MessageLength != mb[i].MessageLength ||
				ma[i].DecodedData != mb[i].DecodedData ||
				ma[i].Seq != mb[i].Seq {
				return false
			}
		}
		return true
	case models.PostgresV3:
		pa, pb := a.Spec.PostgresV3, b.Spec.PostgresV3
		if pa == nil || pb == nil || pa.Type != pb.Type || pa.Type != models.PostgresV3TypeQuery || pa.Query == nil || pb.Query == nil {
			return false
		}
		qa, qb := pa.Query, pb.Query
		return qa.SQLAstHash == qb.SQLAstHash &&
			qa.SQLNormalized == qb.SQLNormalized &&
			qa.PrecedingTxState == qb.PrecedingTxState &&
			slices.Equal(qa.BindFormats, qb.BindFormats) &&
			reflect.DeepEqual(qa.BindValues, qb.BindValues) &&
			reflect.DeepEqual(qa.Literals, qb.Literals)
	default:
		if len(a.Spec.GenericRequests) == 0 || len(a.Spec.GenericRequests) != len(b.Spec.GenericRequests) {
			return false
		}
		for i := range a.Spec.GenericRequests {
			if len(a.Spec.GenericRequests[i].Message) != len(b.Spec.GenericRequests[i].Message) {
				return false
			}
			for j := range a.Spec.GenericRequests[i].Message {
				if a.Spec.GenericRequests[i].Message[j].Type != b.Spec.GenericRequests[i].Message[j].Type ||
					a.Spec.GenericRequests[i].Message[j].Data != b.Spec.GenericRequests[i].Message[j].Data {
					return false
				}
			}
		}
		return true
	}
}

// StreamOffHeapCohort streams off-heap outside-pool mocks for deferred giant
// cohorts (or coarse-key fallback scans) in bounded chunks using
// m.activeReadView() without inserting them into m.startup.
func (w *ExactPoolWindow) StreamOffHeapCohort(m *MockManager, kind models.Kind, keys []string, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	if m == nil {
		return nil
	}
	return w.StreamOffHeapCohortIn(m, m.activeReadView(), kind, keys, chunkSize, visit)
}

// hasPoolName reports whether name belongs to this ExactPoolWindow's pool set.
func (w *ExactPoolWindow) hasPoolName(name string) bool {
	if w == nil || name == "" {
		return false
	}
	_, ok := w.poolNames[name]
	return ok
}

// NarrowestWindowKey probes keys against the compact in-memory window key
// index (zero body decodes) and returns the key with the fewest indexed
// entries within [1, maxCount], or ("", 0, false) when none qualify.
func (w *ExactPoolWindow) NarrowestWindowKey(kind models.Kind, keys []string, maxCount int) (string, int, bool) {
	if w == nil || w.store == nil || len(keys) == 0 || maxCount <= 0 || !ExactPoolWindowKeyKind(kind) {
		return "", 0, false
	}
	if !w.KindActive(kind) {
		return "", 0, false
	}
	bestKey := ""
	bestCount := maxCount + 1
	for _, k := range keys {
		if k == "" {
			continue
		}
		sum, err := w.store.WindowKeySummary(k)
		if err != nil || sum.TotalCount <= 0 || sum.TotalCount > maxCount {
			continue
		}
		if sum.TotalCount < bestCount {
			bestKey = k
			bestCount = sum.TotalCount
			if bestCount == 1 {
				break
			}
		}
	}
	if bestKey == "" {
		return "", 0, false
	}
	return bestKey, bestCount, true
}

// WindowKeyIndexCount returns the exact indexed entry count for key in the
// compact in-memory window key index (zero disk body reads). Returns (0, false)
// when the window/kind is inactive or when the key index overflowed/errored so
// callers fail closed to the full walk.
func (w *ExactPoolWindow) WindowKeyIndexCount(kind models.Kind, key string) (int, bool) {
	if w == nil || w.store == nil || key == "" || !ExactPoolWindowKeyKind(kind) || !w.KindActive(kind) {
		return 0, false
	}
	sum, err := w.store.WindowKeySummary(key)
	if err != nil {
		return 0, false
	}
	return sum.TotalCount, true
}

// StreamOffHeapCohortIn streams off-heap outside-pool mocks visible in v (the
// call's read view) for deferred giant cohorts in bounded chunks without
// inserting them into m.startup.
func (w *ExactPoolWindow) StreamOffHeapCohortIn(m *MockManager, v *exactView, kind models.Kind, keys []string, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	_, _, _, _, err := w.streamOffHeapCohortPrimaryIn(m, v, kind, keys, chunkSize, nil, visit)
	return err
}

// streamOffHeapCohortPrimaryIn streams non-deferred off-heap outside-pool mocks
// visible in v (the call's read view) in bounded chunks while recording the
// exact global indexes of any mocks whose metadata name matches deferName
// without decoding them. Returns the deferred indexes alongside the setGen and
// publishGen captured at start so phase 2 (streamOffHeapCohortIdxs) enforces
// the exact same generation fence.
func (w *ExactPoolWindow) streamOffHeapCohortPrimaryIn(
	m *MockManager,
	v *exactView,
	kind models.Kind,
	keys []string,
	chunkSize int,
	deferName func(name string) bool,
	visit func(chunk []*models.Mock) bool,
) ([]uint32, uint64, uint64, bool, error) {
	if !w.isActiveFor(m) || len(keys) == 0 || !ExactPoolKeyPagedKind(kind) {
		return nil, 0, 0, false, nil
	}
	if v == nil {
		return nil, 0, 0, false, nil
	}
	pkg.UpdateSortCounterIfHigher(w.maxFullSortOrder)
	if chunkSize <= 0 {
		chunkSize = 2048
	}
	w.mu.Lock()
	if !w.isActiveFor(m) || w.pinnedKinds[kind] {
		w.mu.Unlock()
		return nil, 0, 0, false, nil
	}
	setGen := m.setGen.Load()
	pubGen := w.publishGen.Load()
	var missingKeys []string
	var residentEqEntries []equalGiantRef
	for _, k := range keys {
		if k == "" {
			continue
		}
		ck := string(kind) + "\x00" + k
		if w.equalGiantKey == ck && !w.equalGiantReserved && len(w.equalGiantEntries) > 0 {
			residentEqEntries = w.equalGiantEntries
			continue
		}
		if _, done := w.completeKeys[ck]; !done {
			missingKeys = append(missingKeys, k)
		}
	}
	w.mu.Unlock()
	if len(missingKeys) == 0 && len(residentEqEntries) == 0 {
		return nil, 0, 0, false, nil
	}

	var deferred []uint32
	if len(residentEqEntries) > 0 {
		resBatch := make([]*models.Mock, 0, chunkSize)
		for _, ref := range residentEqEntries {
			if !w.isActiveFor(m) || m.setGen.Load() != setGen || w.publishGen.Load() != pubGen {
				return nil, 0, 0, false, nil
			}
			if v.test != "" && !visibleInOpenTest(v, ref.name) {
				continue
			}
			if deferName != nil && ref.name != "" && deferName(ref.name) {
				deferred = append(deferred, ref.globalIdx)
				continue
			}
			mk := startupFindByNameAndKind(m, ref.name, kind)
			if mk == nil {
				continue
			}
			if v.test != "" && !v.showsStaticTo(mk, true) {
				continue
			}
			if !v.isReusableWorkerMock(mk) && v.isLaterPauseAtAppStart(mk) {
				continue
			}
			resBatch = append(resBatch, mk)
			if len(resBatch) >= chunkSize {
				chunk := append([]*models.Mock(nil), resBatch...)
				resBatch = resBatch[:0]
				if !visit(chunk) {
					return deferred, setGen, pubGen, true, nil
				}
			}
		}
		if len(resBatch) > 0 {
			chunk := append([]*models.Mock(nil), resBatch...)
			if !visit(chunk) {
				return deferred, setGen, pubGen, true, nil
			}
		}
		if len(missingKeys) == 0 {
			return deferred, setGen, pubGen, false, nil
		}
	}

	useReqKeys := !ExactPoolWindowKeyKind(kind) && integrations.ExactPoolRequestKeyKind(kind)
	var unionIdxs []uint32
	if useReqKeys {
		idxs, err := w.store.LookupRequestKeyGlobalIdxs(kind, missingKeys)
		if err != nil {
			return nil, 0, 0, false, err
		}
		unionIdxs = idxs
	} else {
		for _, k := range missingKeys {
			idxs, err := w.store.LookupWindowKeyGlobalIdxs(k)
			if err != nil {
				return nil, 0, 0, false, err
			}
			unionIdxs = append(unionIdxs, idxs...)
		}
	}
	if len(unionIdxs) == 0 {
		return deferred, setGen, pubGen, false, nil
	}
	if len(unionIdxs) > 1 {
		slices.Sort(unionIdxs)
		unionIdxs = slices.Compact(unionIdxs)
	}

	w.mu.Lock()
	var offIdxs []uint32
	for _, g := range unionIdxs {
		if _, ok := w.resident[g]; !ok {
			offIdxs = append(offIdxs, g)
		}
	}
	w.mu.Unlock()
	if len(offIdxs) == 0 {
		return deferred, setGen, pubGen, false, nil
	}

	preSkipLaterPause := v.atAppStart && v.startSchedule.Len() > 0 && !models.SessionCallsDeclared()
	var firstStartNano int64
	if preSkipLaterPause {
		firstStartNano = v.startSchedule.Window(0).Start.UnixNano()
		if firstStartNano == 0 {
			preSkipLaterPause = false
		}
	}

	var batch []uint32
	for _, g := range offIdxs {
		if !w.isActiveFor(m) || m.setGen.Load() != setGen || w.publishGen.Load() != pubGen {
			return nil, 0, 0, false, nil
		}
		meta, ok, err := w.store.LookupEntryMetaAt(int(g))
		if err != nil {
			return nil, 0, 0, false, err
		}
		if !ok || meta.Kind != kind || !w.hasPoolEntry(meta.Name, meta.PlaceTsNano) {
			continue
		}
		if v.test != "" && !visibleInOpenTest(v, meta.Name) {
			continue
		}
		if preSkipLaterPause &&
			meta.OrigLifetime == models.LifetimePerTest &&
			!meta.ProtocolPhase && !meta.AppStartExempt &&
			(meta.ReqTsNano != 0 || meta.ResTsNano != 0) &&
			meta.PlaceTsNano >= firstStartNano &&
			!v.isReusableWorker(meta.Name) && !v.isReusableWorkerRule(meta.Name) {
			continue
		}
		if startupHasName(m, meta.Name) {
			continue
		}
		if deferName != nil && meta.Name != "" && deferName(meta.Name) {
			deferred = append(deferred, g)
			continue
		}
		batch = append(batch, g)
		if len(batch) >= chunkSize {
			decoded, err := w.store.LoadGlobalIdxsWithIdx(batch)
			batch = batch[:0]
			if err != nil {
				return nil, 0, 0, false, err
			}
			if !w.isActiveFor(m) || m.setGen.Load() != setGen || w.publishGen.Load() != pubGen {
				return nil, 0, 0, false, nil
			}
			chunk := make([]*models.Mock, 0, len(decoded))
			for _, im := range decoded {
				if im.Mock == nil || im.Mock.Kind != kind {
					continue
				}
				if v.test != "" && !v.showsStaticTo(im.Mock, true) {
					continue
				}
				if !v.isReusableWorkerMock(im.Mock) && v.isLaterPauseAtAppStart(im.Mock) {
					continue
				}
				stampPoolWindowMock(im.Mock, im.GlobalIdx, setGen)
				chunk = append(chunk, im.Mock)
			}
			if len(chunk) > 0 && !visit(chunk) {
				return deferred, setGen, pubGen, true, nil
			}
		}
	}
	if len(batch) > 0 {
		decoded, err := w.store.LoadGlobalIdxsWithIdx(batch)
		if err != nil {
			return nil, 0, 0, false, err
		}
		if !w.isActiveFor(m) || m.setGen.Load() != setGen || w.publishGen.Load() != pubGen {
			return nil, 0, 0, false, nil
		}
		chunk := make([]*models.Mock, 0, len(decoded))
		for _, im := range decoded {
			if im.Mock == nil || im.Mock.Kind != kind {
				continue
			}
			if v.test != "" && !v.showsStaticTo(im.Mock, true) {
				continue
			}
			if !v.isReusableWorkerMock(im.Mock) && v.isLaterPauseAtAppStart(im.Mock) {
				continue
			}
			stampPoolWindowMock(im.Mock, im.GlobalIdx, setGen)
			chunk = append(chunk, im.Mock)
		}
		if len(chunk) > 0 && !visit(chunk) {
			return deferred, setGen, pubGen, true, nil
		}
	}
	return deferred, setGen, pubGen, false, nil
}

// streamOffHeapCohortIdxs decodes and yields only the specific off-heap global
// indexes deferred by streamOffHeapCohortPrimaryIn in bounded chunks, stopping
// cleanly if the window becomes inactive or setGen/pubGen moved since phase 1.
func (w *ExactPoolWindow) streamOffHeapCohortIdxs(
	m *MockManager,
	v *exactView,
	setGen, pubGen uint64,
	kind models.Kind,
	idxs []uint32,
	chunkSize int,
	visit func(chunk []*models.Mock) bool,
) (bool, error) {
	if !w.isActiveFor(m) || m.setGen.Load() != setGen || w.publishGen.Load() != pubGen || len(idxs) == 0 || !ExactPoolKeyPagedKind(kind) {
		return false, nil
	}
	if chunkSize <= 0 {
		chunkSize = 2048
	}
	for pos := 0; pos < len(idxs); pos += chunkSize {
		if !w.isActiveFor(m) || m.setGen.Load() != setGen || w.publishGen.Load() != pubGen {
			return false, nil
		}
		end := pos + chunkSize
		if end > len(idxs) {
			end = len(idxs)
		}
		sliceIdxs := idxs[pos:end]
		resNames := make([]string, len(sliceIdxs))
		var diskBatch []uint32
		w.mu.Lock()
		for i, g := range sliceIdxs {
			if rec, ok := w.resident[g]; ok && rec.name != "" {
				resNames[i] = rec.name
			} else {
				diskBatch = append(diskBatch, g)
			}
		}
		w.mu.Unlock()
		var diskByIdx map[uint32]*models.Mock
		if len(diskBatch) > 0 {
			decoded, err := w.store.LoadGlobalIdxsWithIdx(diskBatch)
			if err != nil {
				return false, err
			}
			if !w.isActiveFor(m) || m.setGen.Load() != setGen || w.publishGen.Load() != pubGen {
				return false, nil
			}
			diskByIdx = make(map[uint32]*models.Mock, len(decoded))
			for _, im := range decoded {
				if im.Mock == nil || im.Mock.Kind != kind {
					continue
				}
				stampPoolWindowMock(im.Mock, im.GlobalIdx, setGen)
				diskByIdx[uint32(im.GlobalIdx)] = im.Mock
			}
		}
		chunk := make([]*models.Mock, 0, len(sliceIdxs))
		for i, g := range sliceIdxs {
			var mk *models.Mock
			if resNames[i] != "" {
				mk = startupFindByNameAndKind(m, resNames[i], kind)
			} else if diskByIdx != nil {
				mk = diskByIdx[g]
			}
			if mk == nil || mk.Kind != kind {
				continue
			}
			if v != nil && v.test != "" && !v.showsStaticTo(mk, true) {
				continue
			}
			if v != nil && !v.isReusableWorkerMock(mk) && v.isLaterPauseAtAppStart(mk) {
				continue
			}
			chunk = append(chunk, mk)
		}
		if len(chunk) > 0 && !visit(chunk) {
			return true, nil
		}
	}
	return false, nil
}

// loadByNameIn resolves a single off-heap recording by exact name in O(1) via
// w.store.LookupEntryMetaByName without scanning the cohort metadata, applying
// the same view visibility and stamping checks as streaming.
func (w *ExactPoolWindow) loadByNameIn(m *MockManager, v *exactView, kind models.Kind, name string) (*models.Mock, error) {
	if w == nil || w.store == nil || name == "" || !w.isActiveFor(m) {
		return nil, nil
	}
	if v != nil && v.test != "" && !visibleInOpenTest(v, name) {
		return nil, nil
	}
	pkg.UpdateSortCounterIfHigher(w.maxFullSortOrder)
	setGen := m.setGen.Load()
	pubGen := w.publishGen.Load()
	meta, ok, err := w.store.LookupEntryMetaByName(name)
	if err != nil || !ok {
		return nil, err
	}
	if (meta.Kind != "" && kind != "" && meta.Kind != kind) || !w.hasPoolEntry(meta.Name, meta.PlaceTsNano) {
		return nil, nil
	}
	mk, err := w.store.DecodeOffHeapMeta(meta)
	if err != nil || mk == nil {
		return nil, err
	}
	if !w.isActiveFor(m) || m.setGen.Load() != setGen || w.publishGen.Load() != pubGen {
		return nil, nil
	}
	if kind != "" && mk.Kind != kind {
		return nil, nil
	}
	if !exactViewShowsForHydrate(v, mk) {
		return nil, nil
	}
	if meta.GlobalIdx >= 0 {
		stampPoolWindowMock(mk, meta.GlobalIdx, setGen)
	}
	return mk, nil
}

// AdmitServedMock inserts one giant-cohort served mock into m.startup so
// consume and tracking match normal resident mocks.
func (w *ExactPoolWindow) AdmitServedMock(m *MockManager, mk *models.Mock) error {
	if !w.isActiveFor(m) || mk == nil {
		return nil
	}
	g := poolWindowRawGlobalIdx(mk.TestModeInfo.ID)
	if g < 0 || g >= w.totalCount {
		return nil
	}
	pkg.UpdateSortCounterIfHigher(w.maxFullSortOrder)
	ug := uint32(g)
	w.mu.Lock()
	if !w.isActiveFor(m) {
		w.mu.Unlock()
		return nil
	}
	setGen := m.setGen.Load()
	pubGen := w.publishGen.Load()
	if _, already := w.resident[ug]; already {
		w.mu.Unlock()
		return nil
	}
	w.mu.Unlock()

	meta, ok, err := w.store.LookupEntryMetaAt(g)
	if err != nil || !ok || meta.Name != mk.Name || meta.Kind != mk.Kind {
		return nil
	}
	if !w.hasPoolEntry(meta.Name, meta.PlaceTsNano) {
		return nil
	}

	w.mu.Lock()
	if !w.isActiveFor(m) || m.setGen.Load() != setGen || w.publishGen.Load() != pubGen {
		w.mu.Unlock()
		return nil
	}
	if _, already := w.resident[ug]; already {
		w.mu.Unlock()
		return nil
	}
	m.treesMu.Lock()
	if !w.isActiveFor(m) || m.setGen.Load() != setGen || w.publishGen.Load() != pubGen {
		m.treesMu.Unlock()
		w.mu.Unlock()
		return nil
	}
	// Stamp a shallow copy rather than mutating the caller's pointer in place:
	// concurrent callers may be reading mk.TestModeInfo.StagedSet or mk.Pooled()
	// on the shared recording while one caller admits it.
	admitted := *mk
	admittedPtr := &admitted
	stampPoolWindowMock(admittedPtr, g, setGen)
	est := estimateDecodedMockBytes(admittedPtr)
	w.resident[ug] = poolWindowRec{
		globalIdx: ug,
		name:      admittedPtr.Name,
		kind:      admittedPtr.Kind,
		key:       admittedPtr.TestModeInfo,
		estBytes:  est,
	}
	if admittedPtr.Name != "" {
		w.residentByName[admittedPtr.Name] = ug
	}
	w.residentByKind[admittedPtr.Kind]++
	w.residentBytes += est
	w.residentBytesAtom.Store(w.residentBytes)
	w.admitOrder = append(w.admitOrder, ug)
	w.admitCount.Add(1)

	entry := []treeBatchEntry{{key: admittedPtr.TestModeInfo, mk: admittedPtr}}
	if m.startup == nil {
		m.startup = NewTreeDb(customComparator)
	}
	if m.tierNameIndexEnabled.Load() {
		m.startup.enableNameIndex()
	}
	m.startup.insertBatchIncremental(entry)
	if admittedPtr.Kind != "" {
		if m.startupKinds == nil {
			m.startupKinds = make(map[models.Kind]bool, 4)
		}
		m.startupKinds[admittedPtr.Kind] = true
	}
	if admittedPtr.Kind == models.DNS {
		m.appendStatelessDNSLocked(admittedPtr)
	}
	m.notePoolWindowAdmitted(entry)
	m.treesMu.Unlock()
	// Bump outside-pool admit revision BEFORE releasing w.mu (m.revMu is a
	// leaf mutex) so no concurrent staging index build can observe ug as
	// resident in w.resident while still seeing the pre-admit revision.
	m.bumpOutsidePoolAdmitKind(mk.Kind)
	w.mu.Unlock()

	pkg.UpdateSortCounterIfHigher(w.maxFullSortOrder)
	m.bumpRevisionKind(mk.Kind)
	m.bumpSessionKind(mk.Kind)
	return nil
}

// UpdateAdmitted updates an ExactPoolWindow-admitted mock in m.startup and
// refreshes its tracked tree key in w.resident so session-lifetime updates
// succeed without leaking into m.unfiltered and future evictions stay exact.
func (w *ExactPoolWindow) UpdateAdmitted(m *MockManager, old, new *models.Mock) bool {
	if !w.isActiveFor(m) || old == nil || new == nil {
		return false
	}
	g := poolWindowRawGlobalIdx(old.TestModeInfo.ID)
	if g < 0 || g >= w.totalCount {
		return false
	}
	ug := uint32(g)
	w.mu.Lock()
	rec, ok := w.resident[ug]
	if !ok || rec.name != old.Name {
		w.mu.Unlock()
		return false
	}
	m.treesMu.Lock()
	if !w.isActiveFor(m) {
		m.treesMu.Unlock()
		w.mu.Unlock()
		return false
	}
	newStored := new
	if new.TestModeInfo.ID != poolWindowIDBase+g || (new.TestModeInfo.StagedSet == 0 && rec.key.StagedSet != 0) || !new.Pooled() {
		cp := *new
		cp.TestModeInfo.ID = poolWindowIDBase + g
		if cp.TestModeInfo.StagedSet == 0 {
			cp.TestModeInfo.StagedSet = rec.key.StagedSet
		}
		cp.MarkPooled()
		newStored = &cp
	}
	updated := false
	if m.startup != nil {
		if m.startup.update(old.TestModeInfo, newStored.TestModeInfo, newStored, *old) {
			updated = true
		} else if rec.key != old.TestModeInfo && m.startup.update(rec.key, newStored.TestModeInfo, newStored, *old) {
			updated = true
		}
	}
	if updated {
		rec.key = newStored.TestModeInfo
		rec.kind = newStored.Kind
		w.resident[ug] = rec
		if old.Kind == models.DNS {
			_ = m.swapStatelessDNSLocked(old, newStored)
		}
		if st := m.exact.outside.cur.Load(); st != nil && st.epoch == m.stagingEpoch.Load() && newStored.Name != "" {
			if st.staged[newStored.Name] == nil {
				st.storeAdmitted(newStored.Name, newStored)
			}
		}
	}
	m.treesMu.Unlock()
	w.mu.Unlock()
	return updated
}

// ResolveOffHeap verifies and decodes an off-heap pool mock for
// resolveOutsideStagedIn when a giant-cohort streamed mock is consumed before
// AdmitServedMock ran.
func (w *ExactPoolWindow) ResolveOffHeap(mk *models.Mock) (*models.Mock, bool) {
	if w == nil || !w.published.Load() || w.store == nil || mk == nil || mk.TestModeInfo.ID < 0 {
		return nil, false
	}
	g := poolWindowRawGlobalIdx(mk.TestModeInfo.ID)
	meta, ok, err := w.store.LookupEntryMetaAt(g)
	if err != nil || !ok || meta.Name != mk.Name || meta.Kind != mk.Kind {
		return nil, false
	}
	if !w.hasPoolEntry(meta.Name, meta.PlaceTsNano) {
		return nil, false
	}
	if meta.ReqTsNano != 0 && mk.Spec.ReqTimestampMock.UnixNano() != meta.ReqTsNano {
		return nil, false
	}
	decoded, err := w.store.DecodeOffHeapMeta(meta)
	if err != nil || decoded == nil {
		return nil, false
	}
	return decoded, true
}

// PinKind loads all remaining off-heap pool mocks of kind into m.startup and
// pins kind for the rest of the set (for example when urlNoise or envrewrite
// is active on HTTP/1).
func (w *ExactPoolWindow) PinKind(m *MockManager, kind models.Kind, reason string) error {
	if !w.isActiveFor(m) {
		return nil
	}
	pkg.UpdateSortCounterIfHigher(w.maxFullSortOrder)
	w.mu.Lock()
	if !w.isActiveFor(m) || w.pinnedKinds[kind] {
		w.mu.Unlock()
		return nil
	}
	setGen := m.setGen.Load()
	pubGen := w.publishGen.Load()
	w.mu.Unlock()

	allKind, err := w.store.LoadKindWithIdx(kind)
	if err != nil {
		return err
	}
	w.mu.Lock()
	if !w.isActiveFor(m) || m.setGen.Load() != setGen || w.publishGen.Load() != pubGen || w.pinnedKinds[kind] {
		w.mu.Unlock()
		return nil
	}
	m.treesMu.Lock()
	if !w.isActiveFor(m) || m.setGen.Load() != setGen || w.publishGen.Load() != pubGen {
		m.treesMu.Unlock()
		w.mu.Unlock()
		return nil
	}
	w.pinnedKinds[kind] = true
	var newEntries []treeBatchEntry
	for _, im := range allKind {
		if im.Mock == nil || im.Mock.Kind != kind {
			continue
		}
		if !w.hasPoolEntry(im.Mock.Name, models.PlaceOf(im.Mock).UnixNano()) {
			continue
		}
		ug := uint32(im.GlobalIdx)
		if _, already := w.resident[ug]; already {
			continue
		}
		if im.Mock.Name != "" {
			if _, dup := w.residentByName[im.Mock.Name]; dup {
				continue
			}
			if m.startup != nil && m.startup.findByName(im.Mock.Name) != nil {
				continue
			}
		}
		stampPoolWindowMock(im.Mock, im.GlobalIdx, setGen)
		est := estimateDecodedMockBytes(im.Mock)
		w.resident[ug] = poolWindowRec{
			globalIdx: ug,
			name:      im.Mock.Name,
			kind:      im.Mock.Kind,
			key:       im.Mock.TestModeInfo,
			estBytes:  est,
		}
		if im.Mock.Name != "" {
			w.residentByName[im.Mock.Name] = ug
		}
		w.residentByKind[im.Mock.Kind]++
		w.residentBytes += est
		w.residentBytesAtom.Store(w.residentBytes)
		newEntries = append(newEntries, treeBatchEntry{key: im.Mock.TestModeInfo, mk: im.Mock})
	}
	if len(newEntries) > 0 {
		w.admitCount.Add(int64(len(newEntries)))
		if m.startup == nil {
			m.startup = NewTreeDb(customComparator)
		}
		if m.tierNameIndexEnabled.Load() {
			m.startup.enableNameIndex()
		}
		m.startup.insertBatchIncremental(newEntries)
		if kind != "" {
			if m.startupKinds == nil {
				m.startupKinds = make(map[models.Kind]bool, 4)
			}
			m.startupKinds[kind] = true
		}
		if kind == models.DNS {
			for _, e := range newEntries {
				m.appendStatelessDNSLocked(e.mk)
			}
		}
		m.notePoolWindowAdmitted(newEntries)
	}
	m.treesMu.Unlock()
	if w.logger != nil {
		w.logger.Info("exact pool window pinned kind resident for rest of set",
			zap.String("kind", string(kind)),
			zap.String("reason", reason),
			zap.Int("admitted", len(newEntries)))
	}
	w.mu.Unlock()

	if len(newEntries) > 0 {
		pkg.UpdateSortCounterIfHigher(w.maxFullSortOrder)
		m.bumpRevisionKind(kind)
		m.bumpSessionKind(kind)
		m.bumpOutsidePoolRevisionKind(kind)
	}
	return nil
}

// resetAdmittedStateLocked clears ExactPoolWindow's resident/key caches and
// any deferred reset state. Caller must hold w.mu.
func (w *ExactPoolWindow) resetAdmittedStateLocked() {
	w.pendingReset = false
	w.pendingResetMgr = nil
	w.hasPendingReset.Store(false)
	clear(w.resident)
	clear(w.residentByName)
	clear(w.residentByKind)
	w.residentBytes = 0
	w.residentBytesAtom.Store(0)
	w.admitOrder = w.admitOrder[:0]
	clear(w.completeKeys)
	clear(w.giantKeys)
	w.equalGiantKey = ""
	w.equalGiantResGen++
	w.releaseEqualGiantResLocked()
	w.equalGiantBytes = 0
	w.equalGiantEntries = nil
	clear(w.pinnedKinds)
}

// ResetAdmittedStateOnly clears ExactPoolWindow's resident/key caches when
// MockManager replaces m.startup from its initial eager startupInit slice
// (e.g. RearmAppStart or a fresh BaseTime staging) without touching m.startup.
func (w *ExactPoolWindow) ResetAdmittedStateOnly() {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.resetAdmittedStateLocked()
	w.publishGen.Add(1)
	w.mu.Unlock()
}

// ResetAdmitted drops all lazily admitted mocks from m.startup, DNS
// statelessUnfiltered, and outsideState.admitted while keeping ExactPoolWindow
// published and active. Used by loadKeptLearning on retry cycles so subsequent
// on-demand decodes pick up disk.SetOnLoad(kept.Into) without detaching poolWin.
//
// If a matcher call is in flight (w.inFlight > 0), the reset is deferred and
// drained automatically when the last BeginCall release drops inFlight to 0 so
// active calls never see admitted mocks disappear mid-match.
func (w *ExactPoolWindow) ResetAdmitted(m *MockManager) {
	if !w.isActiveFor(m) {
		return
	}
	w.mu.Lock()
	if w.inFlight.Load() > 0 {
		w.pendingReset = true
		w.pendingResetMgr = m
		w.hasPendingReset.Store(true)
		// Re-check after publishing hasPendingReset so a concurrent BeginCall
		// release that just decremented inFlight to 0 cannot miss the flag.
		if w.inFlight.Load() > 0 {
			w.evictionDeferredCount.Add(1)
			w.mu.Unlock()
			return
		}
		w.pendingReset = false
		w.pendingResetMgr = nil
		w.hasPendingReset.Store(false)
	} else if w.pendingReset {
		w.pendingReset = false
		w.pendingResetMgr = nil
		w.hasPendingReset.Store(false)
	}
	var evictKeys []models.TestModeInfo
	var evictNames []string
	var evictDNSNames map[string]struct{}
	touched := make(map[models.Kind]struct{})
	for _, rec := range w.resident {
		evictKeys = append(evictKeys, rec.key)
		if rec.name != "" {
			evictNames = append(evictNames, rec.name)
		}
		if rec.kind == models.DNS && rec.name != "" {
			if evictDNSNames == nil {
				evictDNSNames = make(map[string]struct{})
			}
			evictDNSNames[rec.name] = struct{}{}
		}
		touched[rec.kind] = struct{}{}
	}
	if fn := w.beforeResetAdmittedBumpLockedHook; fn != nil {
		fn()
	}
	w.resetAdmittedStateLocked()
	w.publishGen.Add(1)
	removedFromMgr := false
	if len(evictKeys) > 0 && m != nil {
		m.treesMu.Lock()
		if w.isActiveFor(m) {
			if m.startup != nil {
				m.startup.removeBatchIncremental(evictKeys)
			}
			if len(evictDNSNames) > 0 {
				if km := m.statelessUnfiltered[models.DNS]; km != nil {
					for dk, list := range km {
						out := list[:0]
						for _, mk := range list {
							if mk == nil {
								continue
							}
							if _, drop := evictDNSNames[mk.Name]; drop {
								continue
							}
							out = append(out, mk)
						}
						if len(out) == 0 {
							delete(km, dk)
						} else {
							km[dk] = out
						}
					}
				}
			}
			m.forgetPoolWindowAdmitted(evictNames)
			removedFromMgr = true
		}
		m.treesMu.Unlock()
	}
	w.mu.Unlock()

	if removedFromMgr {
		for k := range touched {
			m.bumpRevisionKind(k)
			m.bumpSessionKind(k)
			m.bumpOutsidePoolRevisionKind(k)
		}
	}
}

// defaultKeyedBackgroundChunk is the bounded batch size decoded at a time when
// streaming off-heap key-paged background recordings for miss classification.
const defaultKeyedBackgroundChunk = 256

// prevReqTimeBefore returns the request timestamp of the latest prior
// non-protocol-phase entry in w.store sent strictly before cur and not
// answered after cur, using only compact metadata (zero disk mock decodes),
// matching prevCallTracker so BackgroundRecording.From spans stay accurate for
// overlapping parallel polls and bare-epoch tracking.
func (w *ExactPoolWindow) prevReqTimeBefore(globalIdx int, cur time.Time) time.Time {
	if w == nil || w.store == nil || cur.IsZero() || globalIdx <= 0 {
		return time.Time{}
	}
	curNano := cur.UnixNano()
	for prev := globalIdx - 1; prev >= 0; prev-- {
		meta, ok, err := w.store.LookupEntryMetaAt(prev)
		if err != nil || !ok {
			break
		}
		if meta.ProtocolPhase || meta.ReqTsNano == 0 || meta.ReqTsNano >= curNano {
			continue
		}
		if meta.ResTsNano != 0 && meta.ResTsNano > curNano {
			continue
		}
		return time.Unix(0, meta.ReqTsNano).UTC()
	}
	return time.Time{}
}

// StreamBackgroundRecordingsByKeys streams off-heap background recordings of
// kind matching any of keys (or all off-heap entries of kind when keys is
// empty, e.g. under urlNoise or envrewrite) whose name passes allowName in
// bounded chunks of chunkSize (default 256), populating BackgroundRecording.From
// without mutating MockManager trees or retaining decoded mocks in RAM. Stops
// immediately when ctx is cancelled or visit returns false.
func (w *ExactPoolWindow) StreamBackgroundRecordingsByKeys(ctx context.Context, kind models.Kind, keys []string, chunkSize int, allowName func(string) bool, visit func([]models.BackgroundRecording) bool) {
	if w == nil || w.store == nil || !ExactPoolKeyPagedKind(kind) || visit == nil {
		return
	}
	if ctx != nil && ctx.Err() != nil {
		return
	}
	if chunkSize <= 0 {
		chunkSize = defaultKeyedBackgroundChunk
	}
	batch := make([]uint32, 0, chunkSize)
	flush := func() bool {
		if len(batch) == 0 {
			return true
		}
		if ctx != nil && ctx.Err() != nil {
			batch = nil
			return false
		}
		slices.Sort(batch)
		decoded, err := w.store.LoadGlobalIdxsWithIdx(batch)
		batch = nil
		if err != nil || len(decoded) == 0 {
			return true
		}
		chunk := make([]models.BackgroundRecording, 0, len(decoded))
		for _, im := range decoded {
			if im.Mock == nil || im.Mock.Kind != kind {
				continue
			}
			chunk = append(chunk, models.BackgroundRecording{
				Mock: im.Mock,
				From: w.prevReqTimeBefore(im.GlobalIdx, im.Mock.Spec.ReqTimestampMock),
			})
		}
		if len(chunk) == 0 {
			return true
		}
		if ctx != nil && ctx.Err() != nil {
			return false
		}
		return visit(chunk)
	}
	if len(keys) == 0 {
		for g := 0; g < w.totalCount; g++ {
			if ctx != nil && ctx.Err() != nil {
				return
			}
			meta, ok, mErr := w.store.LookupEntryMetaAt(g)
			if mErr != nil || !ok || meta.Kind != kind {
				continue
			}
			if allowName != nil && !allowName(meta.Name) {
				continue
			}
			batch = append(batch, uint32(g))
			if len(batch) >= chunkSize {
				if !flush() {
					return
				}
			}
		}
		_ = flush()
		return
	}
	useReqKeys := !ExactPoolWindowKeyKind(kind) && integrations.ExactPoolRequestKeyKind(kind)
	seenIdx := make(map[uint32]struct{})
	for _, k := range keys {
		if ctx != nil && ctx.Err() != nil {
			return
		}
		if k == "" {
			continue
		}
		var idxs []uint32
		var err error
		if useReqKeys {
			idxs, err = w.store.LookupRequestKeyGlobalIdxs(kind, []string{k})
		} else {
			idxs, err = w.store.LookupWindowKeyGlobalIdxs(k)
		}
		if err != nil || len(idxs) == 0 {
			continue
		}
		for _, g := range idxs {
			if ctx != nil && ctx.Err() != nil {
				return
			}
			if _, dup := seenIdx[g]; dup {
				continue
			}
			meta, ok, mErr := w.store.LookupEntryMetaAt(int(g))
			if mErr != nil || !ok || meta.Kind != kind {
				continue
			}
			if allowName != nil && !allowName(meta.Name) {
				continue
			}
			seenIdx[g] = struct{}{}
			batch = append(batch, g)
			if len(batch) >= chunkSize {
				if !flush() {
					return
				}
			}
		}
	}
	_ = flush()
}

func (w *ExactPoolWindow) explicitBgMapForKind(explicitSet *map[string]struct{}, kind models.Kind) (map[uint32]string, bool) {
	if w == nil || w.store == nil {
		return nil, false
	}
	if explicitSet == nil || len(*explicitSet) == 0 {
		return nil, true
	}
	w.bgExplicitMu.Lock()
	defer w.bgExplicitMu.Unlock()
	if w.bgExplicitSrc != explicitSet {
		byKind := make(map[models.Kind]map[uint32]string)
		for name := range *explicitSet {
			meta, ok, err := w.store.LookupEntryMetaByName(name)
			if err != nil {
				return nil, false
			}
			if !ok {
				continue
			}
			if meta.GlobalIdx < 0 {
				return nil, false
			}
			km := byKind[meta.Kind]
			if km == nil {
				km = make(map[uint32]string)
				byKind[meta.Kind] = km
			}
			km[uint32(meta.GlobalIdx)] = name
		}
		w.bgExplicitSrc = explicitSet
		w.bgExplicitByKind = byKind
	}
	return w.bgExplicitByKind[kind], true
}

func (w *ExactPoolWindow) streamBackgroundRecordingsByKeysWithExplicit(
	ctx context.Context,
	kind models.Kind,
	keys []string,
	chunkSize int,
	explicitSet *map[string]struct{},
	hideStartup bool,
	startup map[string]bool,
	visit func([]models.BackgroundRecording) bool,
) {
	if w == nil || w.store == nil || !ExactPoolKeyPagedKind(kind) || visit == nil {
		return
	}
	if ctx != nil && ctx.Err() != nil {
		return
	}
	allowedByIdx, ok := w.explicitBgMapForKind(explicitSet, kind)
	if !ok {
		w.StreamBackgroundRecordingsByKeys(ctx, kind, keys, chunkSize, func(name string) bool {
			if explicitSet == nil {
				return false
			}
			if _, okName := (*explicitSet)[name]; !okName {
				return false
			}
			if hideStartup && startup[name] {
				return false
			}
			return true
		}, visit)
		return
	}
	if len(allowedByIdx) == 0 {
		return
	}
	if chunkSize <= 0 {
		chunkSize = defaultKeyedBackgroundChunk
	}
	batch := make([]uint32, 0, min(chunkSize, len(allowedByIdx)))
	flush := func() bool {
		if len(batch) == 0 {
			return true
		}
		if ctx != nil && ctx.Err() != nil {
			batch = nil
			return false
		}
		slices.Sort(batch)
		decoded, err := w.store.LoadGlobalIdxsWithIdx(batch)
		batch = nil
		if err != nil || len(decoded) == 0 {
			return true
		}
		chunk := make([]models.BackgroundRecording, 0, len(decoded))
		for _, im := range decoded {
			if im.Mock == nil || im.Mock.Kind != kind {
				continue
			}
			chunk = append(chunk, models.BackgroundRecording{
				Mock: im.Mock,
				From: w.prevReqTimeBefore(im.GlobalIdx, im.Mock.Spec.ReqTimestampMock),
			})
		}
		if len(chunk) == 0 {
			return true
		}
		if ctx != nil && ctx.Err() != nil {
			return false
		}
		return visit(chunk)
	}
	if len(keys) == 0 {
		matched := make([]uint32, 0, len(allowedByIdx))
		for g, name := range allowedByIdx {
			if hideStartup && startup[name] {
				continue
			}
			matched = append(matched, g)
		}
		slices.Sort(matched)
		for _, g := range matched {
			batch = append(batch, g)
			if len(batch) >= chunkSize {
				if !flush() {
					return
				}
			}
		}
		_ = flush()
		return
	}
	useReqKeys := !ExactPoolWindowKeyKind(kind) && integrations.ExactPoolRequestKeyKind(kind)
	seenIdx := make(map[uint32]struct{})
	for _, k := range keys {
		if ctx != nil && ctx.Err() != nil {
			return
		}
		if k == "" {
			continue
		}
		var idxs []uint32
		var err error
		if useReqKeys {
			idxs, err = w.store.LookupRequestKeyGlobalIdxs(kind, []string{k})
		} else {
			idxs, err = w.store.LookupWindowKeyGlobalIdxs(k)
		}
		if err != nil || len(idxs) == 0 {
			continue
		}
		if len(allowedByIdx)*8 < len(idxs) && slices.IsSorted(idxs) {
			var hits []uint32
			for g, name := range allowedByIdx {
				if hideStartup && startup[name] {
					continue
				}
				if _, dup := seenIdx[g]; dup {
					continue
				}
				if _, found := slices.BinarySearch(idxs, g); found {
					seenIdx[g] = struct{}{}
					hits = append(hits, g)
				}
			}
			slices.Sort(hits)
			for _, g := range hits {
				batch = append(batch, g)
				if len(batch) >= chunkSize {
					if !flush() {
						return
					}
				}
			}
			continue
		}
		for _, g := range idxs {
			if ctx != nil && ctx.Err() != nil {
				return
			}
			if _, dup := seenIdx[g]; dup {
				continue
			}
			name, okName := allowedByIdx[g]
			if !okName {
				continue
			}
			if hideStartup && startup[name] {
				continue
			}
			seenIdx[g] = struct{}{}
			batch = append(batch, g)
			if len(batch) >= chunkSize {
				if !flush() {
					return
				}
			}
		}
	}
	_ = flush()
}

// EvictOverBudget runs at view boundaries (outside round.mu) to LRU-evict
// admitted pool mocks back down to budgetBytes when no matcher call is in
// flight. Never evicts eagerly staged boot/pinned mocks or pinned kinds.
func (w *ExactPoolWindow) EvictOverBudget(m *MockManager) {
	if !w.isActiveFor(m) || w.residentBytesAtom.Load() <= w.budgetBytes || w.inFlight.Load() > 0 {
		return
	}
	w.mu.Lock()
	targetBudget := w.budgetBytes
	if w.equalGiantKey != "" && !w.equalGiantReserved && w.equalGiantBytes > 0 {
		capBytes := w.equalGiantBytes
		if capBytes > maxWayBEqualGiantResidentBytes {
			capBytes = maxWayBEqualGiantResidentBytes
		}
		targetBudget += capBytes
	}
	if !w.isActiveFor(m) || w.residentBytes <= targetBudget || w.inFlight.Load() > 0 || w.equalGiantReserved || len(w.admitOrder) == 0 {
		w.mu.Unlock()
		return
	}
	var evictKeys []models.TestModeInfo
	var evictNames []string
	var evictDNSNames map[string]struct{}
	touched := make(map[models.Kind]struct{})
	evictOne := func(g uint32, rec poolWindowRec) {
		delete(w.resident, g)
		if curG, ok := w.residentByName[rec.name]; ok && curG == g {
			delete(w.residentByName, rec.name)
		}
		w.residentByKind[rec.kind]--
		if w.residentByKind[rec.kind] <= 0 {
			delete(w.residentByKind, rec.kind)
		}
		w.residentBytes -= rec.estBytes
		evictKeys = append(evictKeys, rec.key)
		if rec.name != "" {
			evictNames = append(evictNames, rec.name)
		}
		if rec.kind == models.DNS && rec.name != "" {
			if evictDNSNames == nil {
				evictDNSNames = make(map[string]struct{})
			}
			evictDNSNames[rec.name] = struct{}{}
		}
		touched[rec.kind] = struct{}{}
	}
	// Phase A: evict non-equal-giant entries oldest-first while over budget.
	// Never cut an equal-giant group in the middle record by record.
	kept := w.admitOrder[:0]
	for _, g := range w.admitOrder {
		rec, alive := w.resident[g]
		if !alive {
			continue
		}
		if w.residentBytes > targetBudget && !w.pinnedKinds[rec.kind] && !rec.equalGiant {
			evictOne(g, rec)
			continue
		}
		kept = append(kept, g)
	}
	// Phase B: if still over targetBudget after evicting non-giant entries,
	// evict the ENTIRE equal-giant group atomically as one unit (whole or not
	// at all) so parsers never observe a resident tail with an evicted front.
	evictedGiant := false
	if w.residentBytes > targetBudget {
		kept2 := kept[:0]
		for _, g := range kept {
			rec, alive := w.resident[g]
			if !alive {
				continue
			}
			if rec.equalGiant && !w.pinnedKinds[rec.kind] {
				evictOne(g, rec)
				evictedGiant = true
				continue
			}
			kept2 = append(kept2, g)
		}
		kept = kept2
	}
	w.admitOrder = kept
	w.residentBytesAtom.Store(w.residentBytes)
	removedFromMgr := false
	if len(evictKeys) > 0 {
		w.evictCount.Add(int64(len(evictKeys)))
		keptGiantKey := ""
		if !evictedGiant && w.equalGiantKey != "" {
			if _, wasComplete := w.completeKeys[w.equalGiantKey]; wasComplete {
				keptGiantKey = w.equalGiantKey
			}
		}
		w.completeKeys = make(map[string]struct{})
		if keptGiantKey != "" {
			w.completeKeys[keptGiantKey] = struct{}{}
		}
		// Keep w.giantKeys intact across non-giant evictions (evicting resident
		// entries never shrinks an off-heap giant cohort). If Phase B evicted
		// the equal-giant group, move its key into w.giantKeys so
		// HasDeferredGiantCohort keeps answering true immediately in the gap.
		if evictedGiant {
			if w.equalGiantKey != "" {
				w.giantKeys[w.equalGiantKey] = struct{}{}
			}
			w.equalGiantKey = ""
			w.equalGiantBytes = 0
			w.equalGiantEntries = nil
		}
		m.treesMu.Lock()
		if w.isActiveFor(m) {
			if m.startup != nil {
				m.startup.removeBatchIncremental(evictKeys)
			}
			if len(evictDNSNames) > 0 {
				if km := m.statelessUnfiltered[models.DNS]; km != nil {
					for dk, list := range km {
						out := list[:0]
						for _, mk := range list {
							if mk == nil {
								continue
							}
							if _, drop := evictDNSNames[mk.Name]; drop {
								continue
							}
							out = append(out, mk)
						}
						if len(out) == 0 {
							delete(km, dk)
						} else {
							km[dk] = out
						}
					}
				}
			}
			m.forgetPoolWindowAdmitted(evictNames)
			removedFromMgr = true
		}
		m.treesMu.Unlock()
	}
	w.mu.Unlock()

	if removedFromMgr {
		for k := range touched {
			m.bumpRevisionKind(k)
			m.bumpSessionKind(k)
			m.bumpOutsidePoolRevisionKind(k)
		}
	}
}
