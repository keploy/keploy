package proxy

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/miekg/dns"
	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// windowOverlayEntry captures per-test mutations or deletions applied to a
// resident unfiltered mock during the active test. Bounded to one test's
// serves and cleared/restored at every test staging boundary.
// When an UpdateUnFilteredMock only updates SortOrder/IsFiltered (standard
// session reuse consumption), hasSortOverride records the post-serve order
// without retaining a strong *models.Mock pointer so EvictOverBudget can
// reclaim the payload and restore the exact used/unused state on re-admission.
type windowOverlayEntry struct {
	deleted         bool
	postServe       *models.Mock
	hasSortOverride bool
	sortOrder       int64
	isFiltered      bool
}

type windowResidentRec struct {
	globalIdx       uint32
	name            string
	kind            models.Kind
	key             models.TestModeInfo
	preSetSortOrder int64
	origLifetime    models.Lifetime
	estBytes        int64
	isPinned        bool
}

// UnfilteredWindowStats exposes counters for differential gates, scale proofs,
// and mutant checks.
type UnfilteredWindowStats struct {
	TotalMocks        int
	ResidentMocks     int
	ResidentBytes     int64
	BudgetBytes       int64
	PinnedMocks       int
	MappedMocks       int
	BandLo            int
	BandHi            int
	FloorLo           int
	FloorHi           int
	AdmitCount        int64
	EvictCount        int64
	SlideCount        int64
	OverrunWarnCount  int64
	KeyLookupCount    int64
	BoundaryShrinks   int64
	EvictionDeferred  int64
	InFlightCalls     int64
	CompleteKeysCount int
}

// giantCohortThreshold is the maximum number of off-heap mocks admitted into
// resident trees in a single EnsureCohort call. Larger cohorts (e.g. 200k
// identical skewed queries) are streamed as transient matcher input in bounded
// chunks via StreamOffHeapCohort, and only the served member is admitted.
const giantCohortThreshold = 4096

// UnfilteredWindow manages bounded Pass-2 resident staging over a finalized
// DiskMocks store ordered by (reqTsNano, off).
//
// Core invariants:
//   - Per-set lifetime: g, completeKeys, overlay, and maxFullSortOrder belong
//     to one test set and reset at the set's first staging.
//   - Resident set ONLY grows mid-test (admissions may temporarily
//     overrun budget with at most one WARN per test). Slides, W_admit LRU
//     eviction, and 85%-GOMEMLIMIT shrink run ONLY at test boundaries.
//   - Every matcher call acquires BeginCall() (inFlight++) before
//     EnsureCohort/pool read and releases on settle/miss. Boundary eviction
//     (and RearmAppStart eviction) runs ONLY when inFlight == 0; otherwise
//     eviction defers to the next boundary with ONE structured WARN.
//   - Whenever a boundary evicts ANYTHING, completeKeys is cleared in
//     full and rebuilt lazily on the next EnsureCohort.
//   - Full active window [start-EdgeSkew, end+EdgeSkew] is an un-shrinkable
//     floor alongside Pass-1 winners' mapped mocks and pinned mocks.
//   - Every admitted mock receives deterministic {SortOrder: g+1, ID: g}
//     (preserving any non-zero pre-set SortOrder).
//   - pkg.UpdateSortCounterIfHigher(maxFullSortOrder) runs over the FULL
//     pool at every windowed staging and defensively on admission.
//   - Mid-test admissions and boundary evictions update TreeDb.win and
//     TreeDb.keyed incrementally without dropping or rebuilding them.
//   - LoadGen refresh: DiskMocks.SetOnLoad changes take effect on the next
//     test staging boundary.
//   - 85% GOMEMLIMIT shrink: mid-test checks only set shrinkPending; the
//     shrink itself runs only at a boundary under the inFlight == 0 guard.
//
// Lock ordering: swapMu -> w.mu -> treesMu -> TreeDb.mu (revMu is a leaf).
type UnfilteredWindow struct {
	store       *DiskMocks
	budgetBytes int64
	logger      *zap.Logger

	mu sync.Mutex

	totalCount       int
	maxFullSortOrder int64
	bootEpochs       *bootEpochIndex
	pinnedIdxs       map[uint32]struct{}
	pinnedKinds      map[models.Kind]bool
	pinnedNames      map[string]bool
	replacedNames    map[string]bool

	applyMapping     bool
	currentMapping   map[string]bool
	tsStart          time.Time
	tsEnd            time.Time
	tsFirstStart     time.Time
	tsStrict         bool
	stagedTsStrict   bool
	mappedIdxs       map[uint32]struct{}
	floorLo, floorHi int
	bandLo, bandHi   int

	resident          map[uint32]windowResidentRec
	residentByName    map[string]uint32
	residentByKind    map[models.Kind]int
	residentBytes     int64
	residentBytesAtom atomic.Int64

	// admitOrder tracks FIFO/LRU eviction order for non-pinned, non-mapped
	// W_admit members; evicted ONLY at test boundaries when inFlight == 0.
	admitOrder   []uint32
	completeKeys map[string]struct{}
	giantKeys    map[string]struct{}
	inflightKeys map[string]chan struct{}

	// published is true once this UnfilteredWindow has published its initial
	// resident trees onto MockManager; a brand-new window (e.g. LoadGen refresh
	// mid-set) starts false so MockManager replaces old trees cleanly instead of
	// sliding onto stale mocks.
	published atomic.Bool

	// Per-test post-serve overlay, cleared and restored at each test boundary.
	overlay map[string]windowOverlayEntry

	// Per-test one-shot WARN guard.
	overrunWarnedThisTest bool

	// In-flight call count and deferred 85% heap-pressure shrink flag.
	inFlight      atomic.Int64
	shrinkPending atomic.Bool

	// Counters for observability and tests.
	admitCount            atomic.Int64
	evictCount            atomic.Int64
	slideCount            atomic.Int64
	overrunWarnCount      atomic.Int64
	keyLookupCount        atomic.Int64
	boundaryShrinkCount   atomic.Int64
	evictionDeferredCount atomic.Int64
	// lastSlideRemoved reports whether the most recent slideForTest evicted or
	// dropped any entry from m.unfiltered (read under MockManager.swapMu).
	lastSlideRemoved bool
}

// NewUnfilteredWindow creates a Pass-2 unfiltered window backed by store with
// decoded-heap budget budgetBytes. Store must be finalized with SetIndexBudget
// and SetSortByReqTime enabled before Add.
func NewUnfilteredWindow(store *DiskMocks, budgetBytes int64, replaced map[string]bool, logger *zap.Logger) (*UnfilteredWindow, error) {
	if store == nil {
		return nil, fmt.Errorf("unfiltered window: nil disk store")
	}
	store.Finalize()
	total := store.Len()
	maxSort := store.MaxFullSortOrder()
	if budgetBytes <= 0 {
		budgetBytes = ResolveMockMemoryBudget(logger).BudgetBytes
	}
	var repl map[string]bool
	if len(replaced) > 0 {
		repl = make(map[string]bool, len(replaced))
		for k, v := range replaced {
			if v {
				repl[k] = true
			}
		}
	}
	w := &UnfilteredWindow{
		store:            store,
		budgetBytes:      budgetBytes,
		logger:           logger,
		totalCount:       total,
		bootEpochs:       store.bootEpochSnapshot(),
		maxFullSortOrder: maxSort,
		pinnedIdxs:       make(map[uint32]struct{}),
		pinnedKinds:      make(map[models.Kind]bool),
		replacedNames:    repl,
		resident:         make(map[uint32]windowResidentRec),
		residentByName:   make(map[string]uint32),
		residentByKind:   make(map[models.Kind]int),
		completeKeys:     make(map[string]struct{}),
		giantKeys:        make(map[string]struct{}),
		overlay:          make(map[string]windowOverlayEntry),
	}
	return w, nil
}

// BeginCall acquires the in-flight guard and returns a one-shot release
// function. Boundary evictions (including RearmAppStart) defer while inFlight > 0.
func (w *UnfilteredWindow) BeginCall() func() {
	w.inFlight.Add(1)
	var once sync.Once
	return func() {
		once.Do(func() {
			w.inFlight.Add(-1)
		})
	}
}

// InFlight returns the number of matcher calls currently holding the in-flight guard.
func (w *UnfilteredWindow) InFlight() int64 { return w.inFlight.Load() }

// MaxStartupBootEpoch returns the highest positive recorded boot epoch in the
// backing DiskMocks store whose earliest request timestamp precedes cutoff (or
// across all timestamps when cutoff is zero), scoped to kind and keys when
// keys are provided. Lock-free (bootEpochs is immutable after construction).
func (w *UnfilteredWindow) MaxStartupBootEpoch(cutoff time.Time, kind models.Kind, keys ...string) int {
	if w == nil {
		return 0
	}
	return w.bootEpochs.maxBefore(cutoff, kind, keys...)
}

// noteMidTestHeapPressure sets the shrinkPending flag if Go heap is at
// or above 85% of GOMEMLIMIT without performing any mid-test eviction.
func (w *UnfilteredWindow) noteMidTestHeapPressure() {
	if lim := debug.SetMemoryLimit(-1); lim > 0 && lim < (1<<60) {
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		if int64(ms.HeapAlloc) >= (lim*85)/100 {
			w.shrinkPending.Store(true)
		}
	}
}

// SetPinnedNames registers mock names that buildInitialResident must always
// load and pin in the resident window (e.g. exact-serving worker, background,
// and startup mocks when a large unowned pool engages UnfilteredWindow).
func (w *UnfilteredWindow) SetPinnedNames(names []string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(names) == 0 {
		w.pinnedNames = nil
		return
	}
	m := make(map[string]bool, len(names))
	for _, n := range names {
		if n != "" {
			m[n] = true
		}
	}
	w.pinnedNames = m
}

// SetReplaced updates the derived-mock replacement set for the next test
// boundary.
func (w *UnfilteredWindow) SetReplaced(replaced map[string]struct{}) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(replaced) == 0 {
		w.replacedNames = nil
		return
	}
	next := make(map[string]bool, len(replaced))
	for k := range replaced {
		next[k] = true
	}
	w.replacedNames = next
}

// estimateDecodedMockBytes returns a conservative Go-heap estimate for one
// decoded mock, matching DiskMocks.EstimatedDecodedBytes (~3 KiB minimum or
// 4.5x stored record size).
func estimateDecodedMockBytes(m *models.Mock) int64 {
	if m == nil {
		return 0
	}
	byRatio := (m.StoredSize() * 9) / 2
	if byRatio > 3072 {
		return byRatio
	}
	return 3072
}

// estimateAvgMockBytes estimates the average decoded bytes per mock in store.
func (w *UnfilteredWindow) estimateAvgMockBytes() int64 {
	if w.totalCount <= 0 {
		return 3072
	}
	avg := w.store.EstimatedDecodedBytes() / int64(w.totalCount)
	if avg < 3072 {
		avg = 3072
	}
	return avg
}

// boundaryTargetBudgetLocked computes the boundary eviction target, shrinking
// to 50% of B if shrinkPending was set mid-test or Go heap is at or above 85%
// of GOMEMLIMIT (runs ONLY at boundaries under the inFlight == 0 guard).
func (w *UnfilteredWindow) boundaryTargetBudgetLocked() int64 {
	target := w.budgetBytes
	pending := w.shrinkPending.Swap(false)
	var heapAlloc, lim int64
	if l := debug.SetMemoryLimit(-1); l > 0 && l < (1<<60) {
		lim = l
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		heapAlloc = int64(ms.HeapAlloc)
		if heapAlloc >= (lim*85)/100 {
			pending = true
		}
	}
	if pending {
		w.boundaryShrinkCount.Add(1)
		shrunk := target / 2
		if shrunk < 1<<20 {
			shrunk = 1 << 20
		}
		target = shrunk
		if w.logger != nil {
			w.logger.Info("mock window boundary shrink under GOMEMLIMIT pressure",
				zap.String("heapAlloc", FormatMiB(heapAlloc)),
				zap.String("goMemLimit", FormatMiB(lim)),
				zap.String("targetBudget", FormatMiB(target)))
		}
	}
	return target
}

func (w *UnfilteredWindow) warnOverrunLocked(reason string) {
	if w.overrunWarnedThisTest {
		return
	}
	w.overrunWarnedThisTest = true
	w.overrunWarnCount.Add(1)
	if w.logger != nil {
		w.logger.Warn("mock window temporarily exceeded budget (resident set grows mid-test / preserves active floor)",
			zap.String("reason", reason),
			zap.String("resident", FormatMiB(w.residentBytes)),
			zap.String("budget", FormatMiB(w.budgetBytes)),
			zap.Int("residentMocks", len(w.resident)),
			zap.Int("totalMocks", w.totalCount))
	}
}

// SetTimestampStrict sets the agentStrict flag forwarded to
// pkg.StampConfigMockForTimestampWindow during timestamp-mode staging.
func (w *UnfilteredWindow) SetTimestampStrict(strict bool) {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.tsStrict = strict
	w.mu.Unlock()
}

// stampKeyAndFilterLocked applies staging StagedSet, IsFiltered, Lifetime,
// canonical SortOrder, and ID to mk according to the active mapping or
// timestamp mode. In mapping mode, untouched mocks receive SortOrder = g+1.
// In timestamp mode, pkg.StampConfigMockForTimestampWindow mirrors
// FilterConfigMocksTierAwareNoDeepCopy: filtered-partition mocks receive
// SortOrder = g-N (in [-N, -1], sorting strictly ahead of unfiltered mocks in
// chronological GlobalIdx order), unfiltered-partition mocks receive
// SortOrder = g+1 (in [1, N]), and excluded mocks return false.
func (w *UnfilteredWindow) stampKeyAndFilterLocked(mk *models.Mock, globalIdx int, preSetSort int64, setGen uint64, applyMapping bool, mapping map[string]bool, tsStart, tsEnd, tsFirstStart time.Time, tsStrict bool) bool {
	if mk == nil {
		return false
	}
	mk.TestModeInfo.StagedSet = setGen
	filteredPartition := false
	if applyMapping {
		mk.TestModeInfo.IsFiltered = mapping[mk.Name] || mk.TestModeInfo.IsSessionMapped
	} else {
		var include bool
		include, filteredPartition = pkg.StampConfigMockForTimestampWindow(w.logger, mk, tsStart, tsEnd, tsStrict, tsFirstStart)
		if !include {
			return false
		}
	}
	if preSetSort != 0 {
		mk.TestModeInfo.SortOrder = preSetSort
	} else if !applyMapping && filteredPartition {
		mk.TestModeInfo.SortOrder = int64(globalIdx) - int64(w.totalCount)
	} else {
		mk.TestModeInfo.SortOrder = int64(globalIdx) + 1
	}
	mk.TestModeInfo.ID = globalIdx
	return true
}

// stampAdmittedMockLocked applies every required staging stamp to a freshly
// decoded IndexedMock: StagedSet, IsFiltered (according to mapping or
// timestamp mode), canonical SortOrder and ID, per-test overlay (applied
// strictly AFTER IsFiltered), and MarkPooled. Returns (mock, preSetSort,
// origLifetime, include) where origLifetime is mk's Lifetime before any
// timestamp-mode rewrite so later slides restamp cleanly.
func (w *UnfilteredWindow) stampAdmittedMockLocked(im IndexedMock, setGen uint64, applyMapping bool, mapping map[string]bool, tsStart, tsEnd, tsFirstStart time.Time, tsStrict bool, applyOverlay bool) (*models.Mock, int64, models.Lifetime, bool) {
	mk := im.Mock
	if mk == nil {
		return nil, 0, 0, false
	}
	if w.replacedNames[mk.Name] {
		return nil, 0, 0, false
	}
	preSetSort := mk.TestModeInfo.SortOrder
	origLifetime := mk.TestModeInfo.Lifetime
	if applyOverlay {
		if ov, ok := w.overlay[mk.Name]; ok {
			if ov.deleted {
				return nil, 0, 0, false
			}
			if ov.postServe != nil {
				return ov.postServe, preSetSort, origLifetime, true
			}
		}
	}
	if !w.stampKeyAndFilterLocked(mk, im.GlobalIdx, preSetSort, setGen, applyMapping, mapping, tsStart, tsEnd, tsFirstStart, tsStrict) {
		return nil, 0, 0, false
	}
	if applyOverlay {
		if ov, ok := w.overlay[mk.Name]; ok && ov.hasSortOverride {
			mk.TestModeInfo.SortOrder = ov.sortOrder
			mk.TestModeInfo.IsFiltered = ov.isFiltered
		}
	}
	mk.MarkPooled()
	return mk, preSetSort, origLifetime, true
}

// computeBandLocked expands [floorLo, floorHi) symmetrically within
// [0, totalCount) up to targetBudget bytes (accounting for already-counted
// pinned + mapped bytes). Never shrinks below [floorLo, floorHi).
func (w *UnfilteredWindow) computeBandLocked(floorLo, floorHi int, protectedBytes, targetBudget int64) (int, int) {
	if w.totalCount <= 0 {
		return 0, 0
	}
	if floorLo < 0 {
		floorLo = 0
	}
	if floorHi > w.totalCount {
		floorHi = w.totalCount
	}
	if floorHi < floorLo {
		floorHi = floorLo
	}
	avg := w.estimateAvgMockBytes()
	floorBytes := int64(floorHi-floorLo) * avg
	remaining := targetBudget - protectedBytes - floorBytes
	if remaining <= 0 {
		return floorLo, floorHi
	}
	extraMocks := int(remaining / avg)
	if extraMocks <= 0 {
		return floorLo, floorHi
	}
	bandLo, bandHi := floorLo, floorHi
	half := extraMocks / 2
	leftWant := half
	rightWant := extraMocks - leftWant
	if bandLo-leftWant < 0 {
		rightWant += leftWant - bandLo
		bandLo = 0
	} else {
		bandLo -= leftWant
	}
	if bandHi+rightWant > w.totalCount {
		leftover := (bandHi + rightWant) - w.totalCount
		bandHi = w.totalCount
		if bandLo-leftover < 0 {
			bandLo = 0
		} else {
			bandLo -= leftover
		}
	} else {
		bandHi += rightWant
	}
	return bandLo, bandHi
}

// buildInitialResident loads the initial resident set:
// {pinned} ∪ {pinnedKinds} ∪ {mapped} ∪ [bandLo, bandHi) up to budgetBytes,
// returning the stamped IndexedMocks in canonical globalIdx order (for
// buildTierIndexed + startup). Preserves any dynamically pinned kinds (e.g.
// HTTP after urlNoise) across RearmAppStart, and centers on [start, end] +
// mockMapping when called mid-set (e.g. LoadGen refresh).
// Caller holds MockManager.swapMu.
func (w *UnfilteredWindow) buildInitialResident(setGen uint64, applyMapping bool, mockMapping []string, start, end, firstStart time.Time, readThroughOut *[]readThroughStaged, memo *readThroughMemo) ([]IndexedMock, error) {
	pinned, err := w.store.LoadPinnedWithIdx()
	if err != nil {
		return nil, err
	}
	w.mu.Lock()
	var dynPinnedKinds []models.Kind
	for k, ok := range w.pinnedKinds {
		if ok {
			dynPinnedKinds = append(dynPinnedKinds, k)
		}
	}
	var pinNames map[string]bool
	if len(w.pinnedNames) > 0 {
		pinNames = make(map[string]bool, len(w.pinnedNames))
		for k, v := range w.pinnedNames {
			pinNames[k] = v
		}
	}
	w.mu.Unlock()

	var dynPinnedMocks []IndexedMock
	for _, k := range dynPinnedKinds {
		km, kErr := w.store.LoadKindWithIdx(k)
		if kErr != nil {
			return nil, kErr
		}
		dynPinnedMocks = append(dynPinnedMocks, km...)
	}
	if len(pinNames) > 0 {
		namedPinned, pErr := w.store.LoadNamesWithIdx(pinNames)
		if pErr != nil {
			return nil, pErr
		}
		dynPinnedMocks = append(dynPinnedMocks, namedPinned...)
	}

	var newMapping map[string]bool
	var mappedMocks []IndexedMock
	if applyMapping && len(mockMapping) > 0 {
		newMapping = make(map[string]bool, len(mockMapping))
		for _, name := range mockMapping {
			if name != "" {
				newMapping[name] = true
			}
		}
		mappedMocks, err = w.store.LoadNamesWithIdx(newMapping)
		if err != nil {
			return nil, err
		}
	}

	floorLo, floorHi := 0, 0
	if !start.IsZero() && !start.Equal(models.BaseTime) && !end.IsZero() {
		lo, hi, fErr := w.store.FindGlobalIdxRangeByReqTs(
			start.Add(-models.MockWindowEdgeSkew).UnixNano(),
			end.Add(models.MockWindowEdgeSkew).UnixNano(),
		)
		if fErr != nil {
			return nil, fErr
		}
		floorLo, floorHi = lo, hi
	}

	w.mu.Lock()
	w.resident = make(map[uint32]windowResidentRec, len(pinned)+len(dynPinnedMocks)+len(mappedMocks)+64)
	w.residentByName = make(map[string]uint32, len(pinned)+len(dynPinnedMocks)+len(mappedMocks)+64)
	w.residentByKind = make(map[models.Kind]int)
	w.residentBytes = 0
	w.residentBytesAtom.Store(0)
	w.pinnedIdxs = make(map[uint32]struct{}, len(pinned))
	w.mappedIdxs = make(map[uint32]struct{}, len(mappedMocks))
	w.applyMapping = applyMapping
	w.currentMapping = newMapping
	w.tsStart = start
	w.tsEnd = end
	w.tsFirstStart = firstStart
	tsStrict := w.tsStrict
	w.stagedTsStrict = tsStrict
	w.admitOrder = nil
	w.completeKeys = make(map[string]struct{})
	w.giantKeys = make(map[string]struct{})
	w.overlay = make(map[string]windowOverlayEntry)
	w.overrunWarnedThisTest = false
	w.shrinkPending.Store(false)

	protectedSeen := make(map[int]struct{}, len(pinned)+len(dynPinnedMocks)+len(mappedMocks))
	var pinnedBytes int64
	for _, im := range pinned {
		if im.Mock == nil || w.replacedNames[im.Mock.Name] {
			continue
		}
		g := uint32(im.GlobalIdx)
		w.pinnedIdxs[g] = struct{}{}
		if _, dup := protectedSeen[im.GlobalIdx]; !dup {
			protectedSeen[im.GlobalIdx] = struct{}{}
			pinnedBytes += estimateDecodedMockBytes(im.Mock)
		}
	}
	for _, im := range dynPinnedMocks {
		if im.Mock == nil || w.replacedNames[im.Mock.Name] {
			continue
		}
		w.pinnedIdxs[uint32(im.GlobalIdx)] = struct{}{}
		if _, dup := protectedSeen[im.GlobalIdx]; !dup {
			protectedSeen[im.GlobalIdx] = struct{}{}
			pinnedBytes += estimateDecodedMockBytes(im.Mock)
		}
	}
	for _, im := range mappedMocks {
		if im.Mock == nil || w.replacedNames[im.Mock.Name] {
			continue
		}
		w.mappedIdxs[uint32(im.GlobalIdx)] = struct{}{}
		if _, dup := protectedSeen[im.GlobalIdx]; !dup {
			protectedSeen[im.GlobalIdx] = struct{}{}
			pinnedBytes += estimateDecodedMockBytes(im.Mock)
		}
	}
	bandLo, bandHi := w.computeBandLocked(floorLo, floorHi, pinnedBytes, w.budgetBytes)
	w.floorLo, w.floorHi = floorLo, floorHi
	w.bandLo, w.bandHi = bandLo, bandHi
	w.mu.Unlock()

	bandMocks, err := w.store.LoadGlobalRangeWithIdx(bandLo, bandHi)
	if err != nil {
		return nil, err
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	merged := make([]IndexedMock, 0, len(pinned)+len(dynPinnedMocks)+len(mappedMocks)+len(bandMocks))
	seen := make(map[int]struct{}, len(pinned)+len(dynPinnedMocks)+len(mappedMocks)+len(bandMocks))

	addItem := func(im IndexedMock, isPinned bool) {
		if _, dup := seen[im.GlobalIdx]; dup {
			return
		}
		seen[im.GlobalIdx] = struct{}{}
		if im.Mock == nil || w.replacedNames[im.Mock.Name] {
			return
		}
		if im.Mock.IsReadThrough() {
			im.Mock.TestModeInfo.StagedSet = setGen
			single := extractReadThrough([]*models.Mock{im.Mock}, readThroughOut, memo)
			if len(single) == 0 {
				return
			}
		}
		mk, preSetSort, origLifetime, ok := w.stampAdmittedMockLocked(im, setGen, applyMapping, newMapping, start, end, firstStart, tsStrict, false)
		if !ok {
			return
		}
		im.Mock = mk
		est := estimateDecodedMockBytes(mk)
		g := uint32(im.GlobalIdx)
		w.resident[g] = windowResidentRec{
			globalIdx:       g,
			name:            mk.Name,
			kind:            mk.Kind,
			key:             mk.TestModeInfo,
			preSetSortOrder: preSetSort,
			origLifetime:    origLifetime,
			estBytes:        est,
			isPinned:        isPinned,
		}
		if mk.Name != "" {
			w.residentByName[mk.Name] = g
		}
		w.residentByKind[mk.Kind]++
		w.residentBytes += est
		merged = append(merged, im)
	}
	for _, im := range pinned {
		addItem(im, true)
	}
	for _, im := range dynPinnedMocks {
		_, isPin := w.pinnedIdxs[uint32(im.GlobalIdx)]
		addItem(im, isPin)
	}
	for _, im := range mappedMocks {
		_, isPin := w.pinnedIdxs[uint32(im.GlobalIdx)]
		addItem(im, isPin)
	}
	for _, im := range bandMocks {
		_, isPin := w.pinnedIdxs[uint32(im.GlobalIdx)]
		addItem(im, isPin)
	}
	w.residentBytesAtom.Store(w.residentBytes)
	slices.SortFunc(merged, func(a, b IndexedMock) int {
		return customComparator(a.Mock.TestModeInfo, b.Mock.TestModeInfo)
	})
	if w.residentBytes > w.budgetBytes {
		w.warnOverrunLocked("initial_staging")
	}
	w.published.Store(true)
	return merged, nil
}

// slideForTest updates the resident unfiltered set in place at a test boundary
// (slides, overlay restore, IsFiltered delta, W_admit LRU eviction, and
// 85% GOMEMLIMIT shrink run ONLY here). Returns the set of touched kinds.
// Caller holds MockManager.swapMu.
func (w *UnfilteredWindow) slideForTest(m *MockManager, applyMapping bool, mockMapping []string, start, end, firstStart time.Time, setGen uint64, readThroughOut *[]readThroughStaged) (map[models.Kind]struct{}, error) {
	w.slideCount.Add(1)
	touched := make(map[models.Kind]struct{})

	// Compute hard floor [floorLo, floorHi) = [start-EdgeSkew, end+EdgeSkew].
	var newFloorLo, newFloorHi int
	if !start.IsZero() && !end.IsZero() && !start.Equal(models.BaseTime) {
		floorStart := start.Add(-models.MockWindowEdgeSkew)
		floorEnd := end.Add(models.MockWindowEdgeSkew)
		var err error
		newFloorLo, newFloorHi, err = w.store.FindGlobalIdxRangeByReqTs(floorStart.UnixNano(), floorEnd.UnixNano())
		if err != nil {
			return nil, err
		}
	}

	// Build Pass-1 winner mapping set.
	var newMapping map[string]bool
	if applyMapping && len(mockMapping) > 0 {
		newMapping = make(map[string]bool, len(mockMapping))
		for _, name := range mockMapping {
			if name != "" {
				newMapping[name] = true
			}
		}
	}

	// Load any mapped mocks not yet resident (and find globalIdxs for all mapped mocks).
	// Also identify overlay entries that must be restored cleanly at this boundary.
	w.mu.Lock()
	// Check in-flight guard before boundary eviction/shrink.
	canEvict := w.inFlight.Load() == 0
	var targetBudget int64
	if canEvict {
		targetBudget = w.boundaryTargetBudgetLocked()
	} else {
		targetBudget = w.budgetBytes
		w.evictionDeferredCount.Add(1)
		if w.logger != nil {
			w.logger.Warn("mock window deferred boundary eviction while matcher call is in flight",
				zap.Int64("inFlight", w.inFlight.Load()),
				zap.String("resident", FormatMiB(w.residentBytes)),
				zap.String("budget", FormatMiB(w.budgetBytes)))
		}
	}
	w.overrunWarnedThisTest = false

	var missingMappedNames map[string]bool
	newMappedIdxs := make(map[uint32]struct{}, len(newMapping))
	for name := range newMapping {
		if g, ok := w.residentByName[name]; ok {
			newMappedIdxs[g] = struct{}{}
		} else {
			if missingMappedNames == nil {
				missingMappedNames = make(map[string]bool)
			}
			missingMappedNames[name] = true
		}
	}
	// Always swap and clear w.overlay at every test boundary so dirty served
	// mocks from the previous test are restored to their clean staged copies
	// even when inFlight > 0 defers memory eviction.
	prevOverlay := w.overlay
	w.overlay = make(map[string]windowOverlayEntry)

	// Calculate pinned + already-resident mapped bytes for band sizing.
	var protectedBytes int64
	for g, rec := range w.resident {
		if rec.isPinned || w.pinnedKinds[rec.kind] {
			protectedBytes += rec.estBytes
		} else if _, isMap := newMappedIdxs[g]; isMap {
			protectedBytes += rec.estBytes
		}
	}
	protectedBytes += int64(len(missingMappedNames)) * w.estimateAvgMockBytes()

	newBandLo, newBandHi := w.computeBandLocked(newFloorLo, newFloorHi, protectedBytes, targetBudget)

	prevApplyMapping := w.applyMapping
	prevTsStart := w.tsStart
	prevTsEnd := w.tsEnd
	prevTsFirstStart := w.tsFirstStart
	prevTsStrict := w.stagedTsStrict
	tsStrict := w.tsStrict
	needFullRestamp := !applyMapping || !prevApplyMapping || prevTsStrict != tsStrict
	if !applyMapping && !prevApplyMapping && prevTsStrict == tsStrict &&
		start.Equal(prevTsStart) && end.Equal(prevTsEnd) && firstStart.Equal(prevTsFirstStart) {
		needFullRestamp = false
	}

	// Collect range indices to decode that are not currently resident (or were deleted in prevOverlay).
	var needBandIdxs []uint32
	needBandSeen := make(map[uint32]struct{})
	for g := newBandLo; g < newBandHi; g++ {
		ug := uint32(g)
		if _, ok := w.resident[ug]; !ok {
			needBandIdxs = append(needBandIdxs, ug)
			needBandSeen[ug] = struct{}{}
		}
	}
	// If the previous test ran in timestamp mode, a pinned mock may have been
	// excluded by that window (e.g. window-bound); reload any missing pinned
	// globalIdxs so they re-enter when included by the new window or mapping.
	if !prevApplyMapping {
		for ug := range w.pinnedIdxs {
			if _, ok := w.resident[ug]; !ok {
				if _, dup := needBandSeen[ug]; !dup {
					needBandIdxs = append(needBandIdxs, ug)
					needBandSeen[ug] = struct{}{}
				}
			}
		}
	}
	// Collect globalIdxs of resident mocks mutated in prevOverlay that will remain
	// protected or in the new band (must be restored cleanly from store).
	var restoreIdxs []uint32
	for name, ov := range prevOverlay {
		if ov.deleted {
			// If it was in mapped or newBand, missingMappedNames / needBandIdxs already reloads it!
			// What if it was pinned or pinnedKind? Reload it too!
			if missingMappedNames == nil {
				missingMappedNames = make(map[string]bool)
			}
			missingMappedNames[name] = true
			continue
		}
		if g, ok := w.residentByName[name]; ok {
			restoreIdxs = append(restoreIdxs, g)
		}
	}
	w.mu.Unlock()

	// If slideForTest is invoked on a fresh window before buildInitialResident
	// (e.g. LoadGen refresh between retry cycles or direct per-test staging),
	// load permanently pinned mocks now so they stay resident from the first test.
	var freshPinned []IndexedMock
	w.mu.Lock()
	needInitialPinned := len(w.pinnedIdxs) == 0 && len(w.resident) == 0 && w.totalCount > 0
	w.mu.Unlock()
	if needInitialPinned {
		var pErr error
		freshPinned, pErr = w.store.LoadPinnedWithIdx()
		if pErr != nil {
			return nil, pErr
		}
		w.mu.Lock()
		for _, im := range freshPinned {
			if im.Mock != nil && !w.replacedNames[im.Mock.Name] {
				w.pinnedIdxs[uint32(im.GlobalIdx)] = struct{}{}
			}
		}
		w.mu.Unlock()
	}

	// Decode missing mapped mocks, missing band mocks, and overlay restores outside w.mu.
	decodedMapped, err := w.store.LoadNamesWithIdx(missingMappedNames)
	if err != nil {
		return nil, err
	}
	decodedBand, err := w.store.LoadGlobalIdxsWithIdx(needBandIdxs)
	if err != nil {
		return nil, err
	}
	decodedRestores, err := w.store.LoadGlobalIdxsWithIdx(restoreIdxs)
	if err != nil {
		return nil, err
	}

	w.mu.Lock()
	for _, im := range decodedMapped {
		if im.Mock != nil && newMapping[im.Mock.Name] {
			newMappedIdxs[uint32(im.GlobalIdx)] = struct{}{}
		}
	}
	// Filter decodedMapped to keep ONLY mocks that belong to mapped, pinned, pinnedKinds, or [newBandLo, newBandHi).
	keepDecoded := make([]IndexedMock, 0, len(freshPinned)+len(decodedMapped)+len(decodedBand))
	seenKeep := make(map[int]struct{}, len(freshPinned)+len(decodedMapped)+len(decodedBand))
	for _, im := range freshPinned {
		if im.Mock == nil || w.replacedNames[im.Mock.Name] {
			continue
		}
		if _, dup := seenKeep[im.GlobalIdx]; !dup {
			seenKeep[im.GlobalIdx] = struct{}{}
			keepDecoded = append(keepDecoded, im)
		}
	}
	for _, im := range decodedMapped {
		if im.Mock == nil || w.replacedNames[im.Mock.Name] {
			continue
		}
		ug := uint32(im.GlobalIdx)
		_, isPin := w.pinnedIdxs[ug]
		_, isMap := newMappedIdxs[ug]
		inBand := im.GlobalIdx >= newBandLo && im.GlobalIdx < newBandHi
		if !isPin && !w.pinnedKinds[im.Mock.Kind] && !isMap && !inBand {
			continue
		}
		if _, dup := seenKeep[im.GlobalIdx]; !dup {
			seenKeep[im.GlobalIdx] = struct{}{}
			keepDecoded = append(keepDecoded, im)
		}
	}
	for _, im := range decodedBand {
		if im.Mock == nil || w.replacedNames[im.Mock.Name] {
			continue
		}
		if _, dup := seenKeep[im.GlobalIdx]; !dup {
			seenKeep[im.GlobalIdx] = struct{}{}
			keepDecoded = append(keepDecoded, im)
		}
	}

	isProtected := func(g uint32, rec windowResidentRec) bool {
		if rec.isPinned || w.pinnedKinds[rec.kind] {
			return true
		}
		if _, ok := newMappedIdxs[g]; ok {
			return true
		}
		gi := int(g)
		return gi >= newBandLo && gi < newBandHi
	}

	// Step 1: Identify evictions (boundary-only AND inFlight == 0):
	//  (a) old band / old mapped entries no longer protected and not in admitOrder;
	//  (b) if projected residentBytes > targetBudget, LRU-evict oldest W_admit entries.
	// Re-check inFlight right before committing eviction to guard against a
	// matcher call entering while we decoded above.
	if canEvict && w.inFlight.Load() > 0 {
		canEvict = false
		w.evictionDeferredCount.Add(1)
		if w.logger != nil {
			w.logger.Warn("mock window deferred boundary eviction while matcher call is in flight",
				zap.Int64("inFlight", w.inFlight.Load()))
		}
	}
	var evictRecs []windowResidentRec
	evictSet := make(map[uint32]struct{})
	if canEvict {
		admitSet := make(map[uint32]struct{}, len(w.admitOrder))
		for _, g := range w.admitOrder {
			admitSet[g] = struct{}{}
		}
		for g, rec := range w.resident {
			if isProtected(g, rec) {
				continue
			}
			if _, isAdmit := admitSet[g]; !isAdmit {
				evictRecs = append(evictRecs, rec)
				evictSet[g] = struct{}{}
			}
		}
		projectedBytes := w.residentBytes
		for _, rec := range evictRecs {
			projectedBytes -= rec.estBytes
		}
		for _, im := range keepDecoded {
			if _, already := w.resident[uint32(im.GlobalIdx)]; !already {
				projectedBytes += estimateDecodedMockBytes(im.Mock)
			}
		}
		if projectedBytes > targetBudget && len(w.admitOrder) > 0 {
			keptAdmit := w.admitOrder[:0]
			for _, g := range w.admitOrder {
				rec, alive := w.resident[g]
				if !alive {
					continue
				}
				if isProtected(g, rec) {
					continue
				}
				if projectedBytes > targetBudget {
					evictRecs = append(evictRecs, rec)
					evictSet[g] = struct{}{}
					projectedBytes -= rec.estBytes
					continue
				}
				keptAdmit = append(keptAdmit, g)
			}
			w.admitOrder = keptAdmit
		} else if len(w.admitOrder) > 0 {
			keptAdmit := w.admitOrder[:0]
			for _, g := range w.admitOrder {
				rec, alive := w.resident[g]
				if !alive || isProtected(g, rec) {
					continue
				}
				keptAdmit = append(keptAdmit, g)
			}
			w.admitOrder = keptAdmit
		}
	}

	// Update w.resident. By construction, whenever a boundary evicts
	// ANYTHING, clear completeKeys entirely so band/floor/overlapping Q/QM/QS
	// keys rebuild lazily on the next EnsureCohort without any reverse index.
	evictKeysGlobal := make([]models.TestModeInfo, 0, len(evictRecs))
	evictNames := make([]string, 0, len(evictRecs))
	evictByKind := make(map[models.Kind][]models.TestModeInfo)
	var evictDNSNames map[string]struct{}
	for _, rec := range evictRecs {
		delete(w.resident, rec.globalIdx)
		if curG, ok := w.residentByName[rec.name]; ok && curG == rec.globalIdx {
			delete(w.residentByName, rec.name)
		}
		w.residentByKind[rec.kind]--
		if w.residentByKind[rec.kind] <= 0 {
			delete(w.residentByKind, rec.kind)
		}
		w.residentBytes -= rec.estBytes
		evictKeysGlobal = append(evictKeysGlobal, rec.key)
		if rec.name != "" {
			evictNames = append(evictNames, rec.name)
		}
		evictByKind[rec.kind] = append(evictByKind[rec.kind], rec.key)
		touched[rec.kind] = struct{}{}
		if rec.kind == models.DNS {
			if evictDNSNames == nil {
				evictDNSNames = make(map[string]struct{})
			}
			evictDNSNames[rec.name] = struct{}{}
		}
	}
	if len(evictRecs) > 0 {
		w.completeKeys = make(map[string]struct{})
		w.giantKeys = make(map[string]struct{})
		w.evictCount.Add(int64(len(evictRecs)))
	}

	// Step 2: Prepare overlay restores (for resident mocks mutated in the previous
	// test that were NOT evicted).
	var restoreEntries []treeBatchEntry
	restoreByKind := make(map[models.Kind][]treeBatchEntry)
	restoreOldKeys := make([]models.TestModeInfo, 0, len(decodedRestores))
	restoreOldByKind := make(map[models.Kind][]models.TestModeInfo)
	var restoreDNSOld map[string]struct{}
	var restoreDNSNew []*models.Mock
	restoredIdxs := make(map[uint32]struct{}, len(decodedRestores))
	for _, im := range decodedRestores {
		ug := uint32(im.GlobalIdx)
		if _, evicted := evictSet[ug]; evicted {
			continue
		}
		oldRec, alive := w.resident[ug]
		if !alive {
			continue
		}
		mk, preSetSort, origLifetime, ok := w.stampAdmittedMockLocked(im, setGen, applyMapping, newMapping, start, end, firstStart, tsStrict, false)
		if !ok {
			// Mock is excluded under the new window or replacement set; remove
			// its old resident entry cleanly rather than leaving dirty state.
			delete(w.resident, ug)
			if curG, okName := w.residentByName[oldRec.name]; okName && curG == ug {
				delete(w.residentByName, oldRec.name)
			}
			w.residentByKind[oldRec.kind]--
			if w.residentByKind[oldRec.kind] <= 0 {
				delete(w.residentByKind, oldRec.kind)
			}
			w.residentBytes -= oldRec.estBytes
			evictKeysGlobal = append(evictKeysGlobal, oldRec.key)
			if oldRec.name != "" {
				evictNames = append(evictNames, oldRec.name)
			}
			evictByKind[oldRec.kind] = append(evictByKind[oldRec.kind], oldRec.key)
			touched[oldRec.kind] = struct{}{}
			if oldRec.kind == models.DNS {
				if evictDNSNames == nil {
					evictDNSNames = make(map[string]struct{})
				}
				evictDNSNames[oldRec.name] = struct{}{}
			}
			w.completeKeys = make(map[string]struct{})
			w.giantKeys = make(map[string]struct{})
			continue
		}
		restoredIdxs[ug] = struct{}{}
		restoreOldKeys = append(restoreOldKeys, oldRec.key)
		restoreOldByKind[oldRec.kind] = append(restoreOldByKind[oldRec.kind], oldRec.key)
		restoreEntries = append(restoreEntries, treeBatchEntry{key: mk.TestModeInfo, mk: mk})
		restoreByKind[mk.Kind] = append(restoreByKind[mk.Kind], treeBatchEntry{key: mk.TestModeInfo, mk: mk})
		w.residentBytes += estimateDecodedMockBytes(mk) - oldRec.estBytes
		oldRec.key = mk.TestModeInfo
		oldRec.preSetSortOrder = preSetSort
		oldRec.origLifetime = origLifetime
		oldRec.estBytes = estimateDecodedMockBytes(mk)
		w.resident[ug] = oldRec
		touched[mk.Kind] = struct{}{}
		if mk.Kind == models.DNS {
			if restoreDNSOld == nil {
				restoreDNSOld = make(map[string]struct{})
			}
			restoreDNSOld[mk.Name] = struct{}{}
			restoreDNSNew = append(restoreDNSNew, mk)
		}
	}

	// Step 3: Prepare IsFiltered / SortOrder updates for surviving resident mocks.
	// On mapped -> mapped transitions, only oldMapping Δ newMapping can change.
	// When entering, leaving, or sliding a timestamp-mode window, every surviving
	// resident mock is checked against the active mode (bounded by budgetBytes).
	oldMapping := w.currentMapping
	flipIdxs := make([]uint32, 0)
	if needFullRestamp {
		for g := range w.resident {
			if _, done := restoredIdxs[g]; !done {
				flipIdxs = append(flipIdxs, g)
			}
		}
	} else if applyMapping {
		for name := range oldMapping {
			if !newMapping[name] {
				if g, ok := w.residentByName[name]; ok {
					if _, done := restoredIdxs[g]; !done {
						flipIdxs = append(flipIdxs, g)
					}
				}
			}
		}
		for name := range newMapping {
			if !oldMapping[name] {
				if g, ok := w.residentByName[name]; ok {
					if _, done := restoredIdxs[g]; !done {
						flipIdxs = append(flipIdxs, g)
					}
				}
			}
		}
	}

	// Step 4: Prepare new admissions (mapped + new band not yet resident).
	var admitEntries []treeBatchEntry
	admitByKind := make(map[models.Kind][]treeBatchEntry)
	var admitDNS []*models.Mock
	for _, im := range keepDecoded {
		ug := uint32(im.GlobalIdx)
		if _, already := w.resident[ug]; already {
			continue
		}
		if im.Mock != nil && im.Mock.IsReadThrough() {
			im.Mock.TestModeInfo.StagedSet = setGen
			single := extractReadThrough([]*models.Mock{im.Mock}, readThroughOut, &m.readThrough.memo)
			if len(single) == 0 {
				continue
			}
		}
		mk, preSetSort, origLifetime, ok := w.stampAdmittedMockLocked(im, setGen, applyMapping, newMapping, start, end, firstStart, tsStrict, false)
		if !ok {
			continue
		}
		_, isPin := w.pinnedIdxs[ug]
		est := estimateDecodedMockBytes(mk)
		w.resident[ug] = windowResidentRec{
			globalIdx:       ug,
			name:            mk.Name,
			kind:            mk.Kind,
			key:             mk.TestModeInfo,
			preSetSortOrder: preSetSort,
			origLifetime:    origLifetime,
			estBytes:        est,
			isPinned:        isPin,
		}
		if mk.Name != "" {
			w.residentByName[mk.Name] = ug
		}
		w.residentByKind[mk.Kind]++
		w.residentBytes += est
		admitEntries = append(admitEntries, treeBatchEntry{key: mk.TestModeInfo, mk: mk})
		admitByKind[mk.Kind] = append(admitByKind[mk.Kind], treeBatchEntry{key: mk.TestModeInfo, mk: mk})
		touched[mk.Kind] = struct{}{}
		if mk.Kind == models.DNS {
			admitDNS = append(admitDNS, mk)
		}
	}
	if len(admitEntries) > 0 {
		w.admitCount.Add(int64(len(admitEntries)))
	}

	// Commit updated boundary state.
	w.applyMapping = applyMapping
	w.currentMapping = newMapping
	w.tsStart = start
	w.tsEnd = end
	w.tsFirstStart = firstStart
	w.stagedTsStrict = tsStrict
	w.mappedIdxs = newMappedIdxs
	w.floorLo, w.floorHi = newFloorLo, newFloorHi
	w.bandLo, w.bandHi = newBandLo, newBandHi
	if w.residentBytes > w.budgetBytes {
		w.warnOverrunLocked("test_boundary_floor")
	}

	// Step 5: Apply incremental TreeDb mutations under m.treesMu (preserving
	// lock order swapMu -> w.mu -> treesMu -> TreeDb.mu).
	m.treesMu.Lock()
	if m.unfiltered == nil {
		m.unfiltered = NewTreeDb(customComparator)
	}
	if m.unfilteredByKind == nil {
		m.unfilteredByKind = make(map[models.Kind]*TreeDb)
	}
	if m.statelessUnfiltered == nil {
		m.statelessUnfiltered = make(map[models.Kind]map[string][]*models.Mock)
	}
	var dropKeysGlobal []models.TestModeInfo
	dropByKind := make(map[models.Kind][]models.TestModeInfo)
	if m.unfiltered != nil {
		if len(evictKeysGlobal) > 0 {
			m.unfiltered.removeBatchIncremental(evictKeysGlobal)
		}
		if len(restoreOldKeys) > 0 {
			m.unfiltered.removeBatchIncremental(restoreOldKeys)
			m.unfiltered.insertBatchIncremental(restoreEntries)
			m.noteWindowAdmitted(restoreEntries)
		}
		if len(admitEntries) > 0 {
			m.unfiltered.insertBatchIncremental(admitEntries)
			m.noteWindowAdmitted(admitEntries)
		}
		for _, g := range flipIdxs {
			rec, alive := w.resident[g]
			if !alive {
				continue
			}
			curObj, found := m.unfiltered.getByKeyOrID(rec.key)
			if !found {
				continue
			}
			cur, ok := curObj.(*models.Mock)
			if !ok || cur == nil {
				continue
			}
			next := cur.ShallowCopy()
			next.TestModeInfo.Lifetime = rec.origLifetime
			include := w.stampKeyAndFilterLocked(next, int(g), rec.preSetSortOrder, setGen, applyMapping, newMapping, start, end, firstStart, tsStrict)
			if !include {
				delete(w.resident, g)
				if curG, okName := w.residentByName[rec.name]; okName && curG == g {
					delete(w.residentByName, rec.name)
				}
				w.residentByKind[rec.kind]--
				if w.residentByKind[rec.kind] <= 0 {
					delete(w.residentByKind, rec.kind)
				}
				w.residentBytes -= rec.estBytes
				dropKeysGlobal = append(dropKeysGlobal, cur.TestModeInfo)
				if cur.Name != "" {
					evictNames = append(evictNames, cur.Name)
				}
				dropByKind[cur.Kind] = append(dropByKind[cur.Kind], cur.TestModeInfo)
				touched[cur.Kind] = struct{}{}
				if cur.Kind == models.DNS {
					if evictDNSNames == nil {
						evictDNSNames = make(map[string]struct{})
					}
					evictDNSNames[cur.Name] = struct{}{}
				}
				w.completeKeys = make(map[string]struct{})
				w.giantKeys = make(map[string]struct{})
				continue
			}
			if cur.TestModeInfo.IsFiltered == next.TestModeInfo.IsFiltered &&
				cur.TestModeInfo.SortOrder == next.TestModeInfo.SortOrder &&
				cur.TestModeInfo.Lifetime == next.TestModeInfo.Lifetime {
				continue
			}
			next.MarkPooled()
			m.unfiltered.updateReplacing(cur.TestModeInfo, next.TestModeInfo, next, *cur)
			if kt := m.unfilteredByKind[cur.Kind]; kt != nil {
				kt.update(cur.TestModeInfo, next.TestModeInfo, next, *cur)
			}
			if cur.Kind == models.DNS {
				m.swapStatelessDNSLocked(cur, next)
			}
			rec.key = next.TestModeInfo
			w.resident[g] = rec
			touched[cur.Kind] = struct{}{}
		}
		if len(dropKeysGlobal) > 0 {
			m.unfiltered.removeBatchIncremental(dropKeysGlobal)
		}
		if len(evictNames) > 0 {
			m.forgetPoolWindowAdmitted(evictNames)
		}
	}
	w.residentBytesAtom.Store(w.residentBytes)
	for k, keys := range dropByKind {
		if kt := m.unfilteredByKind[k]; kt != nil {
			kt.removeBatchIncremental(keys)
		}
	}
	for k, keys := range evictByKind {
		if kt := m.unfilteredByKind[k]; kt != nil {
			kt.removeBatchIncremental(keys)
		}
	}
	for k, keys := range restoreOldByKind {
		if kt := m.unfilteredByKind[k]; kt != nil {
			kt.removeBatchIncremental(keys)
		}
	}
	for k, entries := range restoreByKind {
		kt := m.unfilteredByKind[k]
		if kt == nil {
			kt = newTreeDbUnindexed(customComparator)
			m.unfilteredByKind[k] = kt
		}
		kt.insertBatchIncremental(entries)
	}
	for k, entries := range admitByKind {
		kt := m.unfilteredByKind[k]
		if kt == nil {
			kt = newTreeDbUnindexed(customComparator)
			m.unfilteredByKind[k] = kt
		}
		kt.insertBatchIncremental(entries)
	}
	if len(evictKeysGlobal) > 0 || len(dropKeysGlobal) > 0 {
		w.lastSlideRemoved = true
	} else {
		w.lastSlideRemoved = false
	}
	// Update DNS statelessUnfiltered map incrementally.
	if len(evictDNSNames) > 0 || len(restoreDNSOld) > 0 {
		if km := m.statelessUnfiltered[models.DNS]; km != nil {
			for dk, list := range km {
				kept := list[:0]
				for _, mk := range list {
					if mk == nil {
						continue
					}
					if _, drop := evictDNSNames[mk.Name]; drop {
						continue
					}
					if _, drop := restoreDNSOld[mk.Name]; drop {
						continue
					}
					kept = append(kept, mk)
				}
				if len(kept) == 0 {
					delete(km, dk)
				} else {
					km[dk] = kept
				}
			}
		}
	}
	for _, mk := range restoreDNSNew {
		m.appendStatelessDNSLocked(mk)
	}
	for _, mk := range admitDNS {
		m.appendStatelessDNSLocked(mk)
	}
	m.treesMu.Unlock()
	w.mu.Unlock()
	m.unfilteredStaged.Store(true)

	// Advance global sort counter over the FULL pool on every windowed staging.
	pkg.UpdateSortCounterIfHigher(w.maxFullSortOrder)
	return touched, nil
}

// EnsureCohort guarantees that every off-heap unfiltered mock of kind indexed
// under any of keys is resident in m's unfiltered trees before the matcher runs.
// Mid-test ONLY grows the resident set (never evicts).
func (w *UnfilteredWindow) EnsureCohort(m *MockManager, kind models.Kind, keys ...string) error {
	if !w.published.Load() || len(keys) == 0 || !integrations.WindowKindEvictable(kind) {
		return nil
	}
	var (
		missingKeys      []string
		missingComposite []string
		ownedInflight    []string
		doneCh           chan struct{}
		waitedOnce       bool
	)
	for {
		w.mu.Lock()
		if w.pinnedKinds[kind] {
			w.mu.Unlock()
			return nil
		}
		missingKeys = missingKeys[:0]
		missingComposite = missingComposite[:0]
		var waitCh chan struct{}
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
			if !waitedOnce {
				if ch, busy := w.inflightKeys[ck]; busy {
					waitCh = ch
					break
				}
			}
			missingKeys = append(missingKeys, k)
			missingComposite = append(missingComposite, ck)
		}
		if waitCh != nil {
			waitedOnce = true
			w.mu.Unlock()
			<-waitCh
			continue
		}
		if len(missingKeys) == 0 {
			w.mu.Unlock()
			return nil
		}
		if !waitedOnce {
			if w.inflightKeys == nil {
				w.inflightKeys = make(map[string]chan struct{}, 8)
			}
			doneCh = make(chan struct{})
			ownedInflight = make([]string, 0, len(missingComposite))
			for _, ck := range missingComposite {
				if _, exists := w.inflightKeys[ck]; !exists {
					w.inflightKeys[ck] = doneCh
					ownedInflight = append(ownedInflight, ck)
				}
			}
		}
		w.mu.Unlock()
		break
	}
	if doneCh != nil {
		defer func() {
			w.mu.Lock()
			for _, ck := range ownedInflight {
				if w.inflightKeys[ck] == doneCh {
					delete(w.inflightKeys, ck)
				}
			}
			w.mu.Unlock()
			close(doneCh)
		}()
	}

	// Evaluate each missing key independently using O(log bucket) WindowKeySummary
	// first: small/normal cohorts (<= giantCohortThreshold) are admitted into
	// resident trees and marked complete even when a sibling coarse key (e.g. QM
	// over an 800k-row table) is a giant cohort deferred for transient streaming
	// via StreamOffHeapCohort.
	var unionIdxs []uint32
	var admittedComposite []string
	var deferredGiant []string
	for i, k := range missingKeys {
		w.keyLookupCount.Add(1)
		sum, err := w.store.WindowKeySummary(k)
		if err != nil {
			return err
		}
		if sum.TotalCount == 0 {
			admittedComposite = append(admittedComposite, missingComposite[i])
			continue
		}
		if sum.TotalCount > giantCohortThreshold {
			deferredGiant = append(deferredGiant, missingComposite[i])
			continue
		}
		idxs, err := w.store.LookupWindowKeyGlobalIdxs(k)
		if err != nil {
			return err
		}
		unionIdxs = append(unionIdxs, idxs...)
		admittedComposite = append(admittedComposite, missingComposite[i])
	}
	if len(deferredGiant) > 0 {
		w.mu.Lock()
		for _, ck := range deferredGiant {
			w.giantKeys[ck] = struct{}{}
		}
		w.mu.Unlock()
	}
	if len(admittedComposite) == 0 {
		return nil
	}
	if len(unionIdxs) > 1 {
		slices.Sort(unionIdxs)
		unionIdxs = slices.Compact(unionIdxs)
	}

	// Filter to globalIdxs not yet resident.
	w.mu.Lock()
	if w.pinnedKinds[kind] {
		w.mu.Unlock()
		return nil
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
			return err
		}
	}

	// Re-acquire w.mu to insert newly decoded mocks incrementally and record
	// keysByIdx + completeKeys.
	setGen := m.setGen.Load()
	w.mu.Lock()
	if w.pinnedKinds[kind] {
		w.mu.Unlock()
		return nil
	}
	applyMapping := w.applyMapping
	tsStart, tsEnd, tsFirstStart, tsStrict := w.tsStart, w.tsEnd, w.tsFirstStart, w.stagedTsStrict
	var newEntries []treeBatchEntry
	var newDNS []*models.Mock
	var readThroughOut []readThroughStaged

	for _, im := range decoded {
		ug := uint32(im.GlobalIdx)
		if _, already := w.resident[ug]; already {
			continue
		}
		if im.Mock == nil || im.Mock.Kind != kind || w.replacedNames[im.Mock.Name] {
			continue
		}
		if im.Mock.IsReadThrough() {
			im.Mock.TestModeInfo.StagedSet = setGen
			single := extractReadThrough([]*models.Mock{im.Mock}, &readThroughOut, &m.readThrough.memo)
			if len(single) == 0 {
				continue
			}
		}
		mk, preSetSort, origLifetime, ok := w.stampAdmittedMockLocked(im, setGen, applyMapping, w.currentMapping, tsStart, tsEnd, tsFirstStart, tsStrict, true)
		if !ok {
			continue
		}
		_, isPin := w.pinnedIdxs[ug]
		est := estimateDecodedMockBytes(mk)
		w.resident[ug] = windowResidentRec{
			globalIdx:       ug,
			name:            mk.Name,
			kind:            mk.Kind,
			key:             mk.TestModeInfo,
			preSetSortOrder: preSetSort,
			origLifetime:    origLifetime,
			estBytes:        est,
			isPinned:        isPin,
		}
		if mk.Name != "" {
			w.residentByName[mk.Name] = ug
		}
		w.residentByKind[mk.Kind]++
		w.residentBytes += est
		if !isPin {
			_, isMap := w.mappedIdxs[ug]
			inBand := im.GlobalIdx >= w.bandLo && im.GlobalIdx < w.bandHi
			if !isMap && !inBand {
				w.admitOrder = append(w.admitOrder, ug)
			}
		}
		newEntries = append(newEntries, treeBatchEntry{key: mk.TestModeInfo, mk: mk})
		if mk.Kind == models.DNS {
			newDNS = append(newDNS, mk)
		}
	}

	// Mark only the admitted small/normal keys complete (giant keys remain
	// un-marked so StreamOffHeapCohort can stream them on demand; boundary eviction clears
	// completeKeys in full on any boundary eviction).
	for _, ck := range admittedComposite {
		w.completeKeys[ck] = struct{}{}
	}

	if len(newEntries) > 0 {
		w.residentBytesAtom.Store(w.residentBytes)
		w.admitCount.Add(int64(len(newEntries)))
		if w.residentBytes > w.budgetBytes {
			w.warnOverrunLocked("mid_test_cohort_admit")
		}
		w.noteMidTestHeapPressure()
		m.treesMu.Lock()
		if m.unfiltered != nil {
			m.unfiltered.insertBatchIncremental(newEntries)
		}
		m.noteWindowAdmitted(newEntries)
		kt := m.unfilteredByKind[kind]
		if kt == nil {
			kt = newTreeDbUnindexed(customComparator)
			m.unfilteredByKind[kind] = kt
		}
		kt.insertBatchIncremental(newEntries)
		for _, mk := range newDNS {
			m.appendStatelessDNSLocked(mk)
		}
		m.treesMu.Unlock()
	}
	w.mu.Unlock()

	if len(readThroughOut) > 0 {
		m.treesMu.Lock()
		for _, rt := range readThroughOut {
			rt.mock.MarkPooled()
			m.readThrough.upsertKeyWithDigest(rt.mock, rt.key, rt.digest, models.DefaultReadThroughMaxEntries, m.logger)
		}
		m.publishReadThroughPIIMaskedLocked()
		m.treesMu.Unlock()
	}
	if len(newEntries) > 0 {
		pkg.UpdateSortCounterIfHigher(w.maxFullSortOrder)
		// Bump ONLY the affected kind's revision — NEVER stagingEpoch!
		m.bumpRevisionKind(kind)
		m.bumpSessionKind(kind)
		m.bumpOutsidePoolRevisionKind(kind)
	}
	return nil
}

// unfilteredDeferredStream holds the exact global indexes and window snapshot
// deferred during phase 1 of a partitioned UnfilteredWindow stream.
type unfilteredDeferredStream struct {
	idxs         []uint32
	setGen       uint64
	applyMapping bool
	mappingCopy  map[string]bool
	tsStart      time.Time
	tsEnd        time.Time
	tsFirstStart time.Time
	tsStrict     bool
}

// StreamOffHeapCohort streams off-heap mocks for keys in bounded chunks of
// chunkSize as transient matcher input (never inserted into m.unfiltered) when
// EnsureCohort deferred a giant cohort (> giantCohortThreshold).
func (w *UnfilteredWindow) StreamOffHeapCohort(m *MockManager, kind models.Kind, keys []string, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	_, _, err := w.streamOffHeapCohortPrimary(m, kind, keys, chunkSize, nil, visit)
	return err
}

func (w *UnfilteredWindow) streamOffHeapCohortPrimary(
	m *MockManager,
	kind models.Kind,
	keys []string,
	chunkSize int,
	deferName func(name string) bool,
	visit func(chunk []*models.Mock) bool,
) (*unfilteredDeferredStream, bool, error) {
	if !w.published.Load() || len(keys) == 0 || !integrations.WindowKindEvictable(kind) {
		return nil, false, nil
	}
	if chunkSize <= 0 {
		chunkSize = 2048
	}
	w.mu.Lock()
	if w.pinnedKinds[kind] {
		w.mu.Unlock()
		return nil, false, nil
	}
	var missingKeys []string
	for _, k := range keys {
		if k == "" {
			continue
		}
		ck := string(kind) + "\x00" + k
		if _, done := w.completeKeys[ck]; !done {
			missingKeys = append(missingKeys, k)
		}
	}
	w.mu.Unlock()
	if len(missingKeys) == 0 {
		return nil, false, nil
	}

	var unionIdxs []uint32
	for _, k := range missingKeys {
		idxs, err := w.store.LookupWindowKeyGlobalIdxs(k)
		if err != nil {
			return nil, false, err
		}
		unionIdxs = append(unionIdxs, idxs...)
	}
	if len(unionIdxs) == 0 {
		return nil, false, nil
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
	applyMapping := w.applyMapping
	tsStart, tsEnd, tsFirstStart, tsStrict := w.tsStart, w.tsEnd, w.tsFirstStart, w.stagedTsStrict
	var mappingCopy map[string]bool
	if applyMapping {
		mappingCopy = make(map[string]bool, len(w.currentMapping))
		for k, v := range w.currentMapping {
			mappingCopy[k] = v
		}
	}
	var replacedCopy map[string]bool
	if deferName != nil && len(w.replacedNames) > 0 {
		replacedCopy = make(map[string]bool, len(w.replacedNames))
		for k, v := range w.replacedNames {
			replacedCopy[k] = v
		}
	}
	hasOverlays := len(w.overlay) > 0
	w.mu.Unlock()
	if len(offIdxs) == 0 {
		return nil, false, nil
	}
	setGen := m.setGen.Load()

	// Fast lazy single-pass path (matches ExactPoolWindow): when every entry in
	// offIdxs belongs to a single canonical SortOrder pass (either mapping mode
	// or timestamp mode with zero pass-1 filtered-partition candidates), stream
	// lazily chunk-by-chunk so early-stopping callers only inspect O(chunkSize)
	// metadata entries instead of scanning all 6,000+ entries up front.
	singlePass := applyMapping
	singleFilterPass := 0
	if !singlePass && !tsStart.IsZero() && !tsEnd.IsZero() && !models.WindowBound(kind) {
		hasPass1, err := w.store.HasAnyPass1Candidate(
			offIdxs, tsStart.UnixNano(), tsEnd.UnixNano(), !tsFirstStart.IsZero(), tsFirstStart.UnixNano(), hasOverlays,
		)
		if err != nil {
			return nil, false, err
		}
		if !hasPass1 {
			singlePass = true
			singleFilterPass = 2
		}
	}
	if singlePass {
		batch := make([]uint32, 0, chunkSize)
		var deferredIdxs []uint32
		flushBatch := func() (bool, error) {
			if len(batch) == 0 {
				return false, nil
			}
			decoded, err := w.store.LoadGlobalIdxsWithIdx(batch)
			batch = batch[:0]
			if err != nil {
				return false, err
			}
			chunk := make([]*models.Mock, 0, len(decoded))
			w.mu.Lock()
			for _, im := range decoded {
				if im.Mock == nil || im.Mock.Kind != kind || w.replacedNames[im.Mock.Name] {
					continue
				}
				mk, _, _, ok := w.stampAdmittedMockLocked(im, setGen, applyMapping, mappingCopy, tsStart, tsEnd, tsFirstStart, tsStrict, true)
				if !ok {
					continue
				}
				if singleFilterPass == 2 && mk.TestModeInfo.SortOrder < 0 {
					continue
				}
				chunk = append(chunk, mk)
			}
			w.mu.Unlock()
			if len(chunk) > 0 && !visit(chunk) {
				return true, nil
			}
			return false, nil
		}
		for _, g := range offIdxs {
			if deferName != nil {
				meta, ok, err := w.store.LookupEntryMetaAt(int(g))
				if err != nil {
					return nil, false, err
				}
				if !ok || meta.Kind != kind || replacedCopy[meta.Name] {
					continue
				}
				if meta.Name != "" && deferName(meta.Name) {
					deferredIdxs = append(deferredIdxs, g)
					continue
				}
			}
			batch = append(batch, g)
			if len(batch) >= chunkSize {
				stopped, err := flushBatch()
				if err != nil || stopped {
					return nil, stopped, err
				}
			}
		}
		stopped, err := flushBatch()
		if err != nil || stopped {
			return nil, stopped, err
		}
		var defState *unfilteredDeferredStream
		if len(deferredIdxs) > 0 {
			defState = &unfilteredDeferredStream{
				idxs:         deferredIdxs,
				setGen:       setGen,
				applyMapping: applyMapping,
				mappingCopy:  mappingCopy,
				tsStart:      tsStart,
				tsEnd:        tsEnd,
				tsFirstStart: tsFirstStart,
				tsStrict:     tsStrict,
			}
		}
		return defState, false, nil
	}

	primaryIdxs := offIdxs
	var deferredIdxs []uint32
	if deferName != nil {
		primaryIdxs = make([]uint32, 0, len(offIdxs))
		for _, g := range offIdxs {
			meta, ok, err := w.store.LookupEntryMetaAt(int(g))
			if err != nil {
				return nil, false, err
			}
			if !ok || meta.Kind != kind || replacedCopy[meta.Name] {
				continue
			}
			if meta.Name != "" && deferName(meta.Name) {
				deferredIdxs = append(deferredIdxs, g)
				continue
			}
			primaryIdxs = append(primaryIdxs, g)
		}
	}
	var defState *unfilteredDeferredStream
	if len(deferredIdxs) > 0 {
		defState = &unfilteredDeferredStream{
			idxs:         deferredIdxs,
			setGen:       setGen,
			applyMapping: applyMapping,
			mappingCopy:  mappingCopy,
			tsStart:      tsStart,
			tsEnd:        tsEnd,
			tsFirstStart: tsFirstStart,
			tsStrict:     tsStrict,
		}
	}
	stopped, err := w.streamOffHeapIdxs(kind, primaryIdxs, chunkSize, setGen, applyMapping, mappingCopy, tsStart, tsEnd, tsFirstStart, tsStrict, visit)
	if err != nil {
		return nil, false, err
	}
	return defState, stopped, nil
}

func (w *UnfilteredWindow) streamOffHeapCohortDeferred(
	kind models.Kind,
	def *unfilteredDeferredStream,
	chunkSize int,
	visit func(chunk []*models.Mock) bool,
) (bool, error) {
	if !w.published.Load() || def == nil || len(def.idxs) == 0 || !integrations.WindowKindEvictable(kind) {
		return false, nil
	}
	return w.streamOffHeapIdxs(kind, def.idxs, chunkSize, def.setGen, def.applyMapping, def.mappingCopy, def.tsStart, def.tsEnd, def.tsFirstStart, def.tsStrict, visit)
}

func (w *UnfilteredWindow) streamOffHeapIdxs(
	kind models.Kind,
	idxs []uint32,
	chunkSize int,
	setGen uint64,
	applyMapping bool,
	mappingCopy map[string]bool,
	tsStart, tsEnd, tsFirstStart time.Time,
	tsStrict bool,
	visit func(chunk []*models.Mock) bool,
) (bool, error) {
	if len(idxs) == 0 {
		return false, nil
	}
	if chunkSize <= 0 {
		chunkSize = 2048
	}
	streamPass := func(passIdxs []uint32, filterPass int) (bool, error) {
		for pos := 0; pos < len(passIdxs); pos += chunkSize {
			end := pos + chunkSize
			if end > len(passIdxs) {
				end = len(passIdxs)
			}
			decoded, err := w.store.LoadGlobalIdxsWithIdx(passIdxs[pos:end])
			if err != nil {
				return false, err
			}
			chunk := make([]*models.Mock, 0, len(decoded))
			w.mu.Lock()
			for _, im := range decoded {
				if im.Mock == nil || im.Mock.Kind != kind || w.replacedNames[im.Mock.Name] {
					continue
				}
				mk, _, _, ok := w.stampAdmittedMockLocked(im, setGen, applyMapping, mappingCopy, tsStart, tsEnd, tsFirstStart, tsStrict, true)
				if !ok {
					continue
				}
				if filterPass == 1 && mk.TestModeInfo.SortOrder >= 0 {
					continue
				}
				if filterPass == 2 && mk.TestModeInfo.SortOrder < 0 {
					continue
				}
				chunk = append(chunk, mk)
			}
			w.mu.Unlock()
			if len(chunk) > 0 && !visit(chunk) {
				return true, nil
			}
		}
		return false, nil
	}
	if applyMapping {
		return streamPass(idxs, 0)
	}
	// In timestamp mode, filtered-partition mocks carry negative SortOrder
	// (g - N) and sort strictly ahead of unfiltered-partition mocks (g + 1).
	// Pre-filter pass-1 candidates from in-memory EntryMeta before decoding so
	// giant outside-of-test cohorts (where every recording lies outside
	// [tsStart, tsEnd] and >= tsFirstStart) skip decoding 6,000+ mocks in
	// pass 1 and proceed directly to pass 2 in O(chunkSize) loads.
	pass1Idxs := idxs
	if !tsStart.IsZero() && !tsEnd.IsZero() && !models.WindowBound(kind) {
		tsStartNano := tsStart.UnixNano()
		tsEndNano := tsEnd.UnixNano()
		hasFirstStart := !tsFirstStart.IsZero()
		tsFirstStartNano := tsFirstStart.UnixNano()
		w.mu.Lock()
		hasOverlays := len(w.overlay) > 0
		var overlayNames map[string]struct{}
		if hasOverlays {
			overlayNames = make(map[string]struct{}, len(w.overlay))
			for nm := range w.overlay {
				overlayNames[nm] = struct{}{}
			}
		}
		w.mu.Unlock()
		pass1Idxs = make([]uint32, 0)
		for _, g := range idxs {
			meta, ok, err := w.store.LookupEntryMetaAt(int(g))
			if err != nil || !ok {
				pass1Idxs = append(pass1Idxs, g)
				continue
			}
			if meta.PreSetSortOrder < 0 || meta.Pinned || meta.ReqTsNano == 0 || meta.ResTsNano == 0 {
				pass1Idxs = append(pass1Idxs, g)
				continue
			}
			if hasOverlays && meta.Name != "" {
				if _, ov := overlayNames[meta.Name]; ov {
					pass1Idxs = append(pass1Idxs, g)
					continue
				}
			}
			if (meta.PlaceTsNano >= tsStartNano && meta.PlaceTsNano <= tsEndNano) ||
				(hasFirstStart && meta.PlaceTsNano < tsFirstStartNano) {
				pass1Idxs = append(pass1Idxs, g)
			}
		}
	}
	if len(pass1Idxs) > 0 {
		stopped, err := streamPass(pass1Idxs, 1)
		if err != nil || stopped {
			return stopped, err
		}
	}
	return streamPass(idxs, 2)
}

// AdmitServedMock inserts ONE served mock (selected from a transient
// giant-cohort chunk) into m.unfiltered and m.unfilteredByKind[mk.Kind] so
// consume/update/overlay tracking works identically to normal resident mocks.
func (w *UnfilteredWindow) AdmitServedMock(m *MockManager, mk *models.Mock) error {
	if !w.published.Load() || mk == nil {
		return nil
	}
	g := mk.TestModeInfo.ID
	if g < 0 || g >= w.totalCount {
		return nil
	}
	ug := uint32(g)
	w.mu.Lock()
	if _, already := w.resident[ug]; already {
		w.mu.Unlock()
		return nil
	}
	w.mu.Unlock()
	// Guard against tier-local ID collisions from m.filtered / m.startup mocks:
	// admit ONLY if (g, Name, Kind) matches the canonical off-heap entry at g.
	// Read origLifetime straight from the compact index (zero extra disk I/O).
	meta, ok, err := w.store.LookupEntryMetaAt(g)
	if err != nil || !ok || meta.Name != mk.Name || meta.Kind != mk.Kind {
		return nil
	}
	origLifetime := meta.OrigLifetime
	w.mu.Lock()
	if _, already := w.resident[ug]; already {
		w.mu.Unlock()
		return nil
	}
	_, isPin := w.pinnedIdxs[ug]
	admitted := *mk
	admittedPtr := &admitted
	admittedPtr.MarkPooled()
	est := estimateDecodedMockBytes(admittedPtr)
	w.resident[ug] = windowResidentRec{
		globalIdx:       ug,
		name:            admittedPtr.Name,
		kind:            admittedPtr.Kind,
		key:             admittedPtr.TestModeInfo,
		preSetSortOrder: meta.PreSetSortOrder,
		origLifetime:    origLifetime,
		estBytes:        est,
		isPinned:        isPin,
	}
	if admittedPtr.Name != "" {
		w.residentByName[admittedPtr.Name] = ug
	}
	w.residentByKind[admittedPtr.Kind]++
	w.residentBytes += est
	w.residentBytesAtom.Store(w.residentBytes)
	if !isPin {
		_, isMap := w.mappedIdxs[ug]
		inBand := g >= w.bandLo && g < w.bandHi
		if !isMap && !inBand {
			w.admitOrder = append(w.admitOrder, ug)
		}
	}
	w.admitCount.Add(1)
	if w.residentBytes > w.budgetBytes {
		w.warnOverrunLocked("giant_cohort_served_admit")
	}
	w.noteMidTestHeapPressure()
	entry := []treeBatchEntry{{key: admittedPtr.TestModeInfo, mk: admittedPtr}}
	m.treesMu.Lock()
	if m.unfiltered == nil {
		m.unfiltered = NewTreeDb(customComparator)
	}
	if m.unfilteredByKind == nil {
		m.unfilteredByKind = make(map[models.Kind]*TreeDb)
	}
	if m.statelessUnfiltered == nil {
		m.statelessUnfiltered = make(map[models.Kind]map[string][]*models.Mock)
	}
	if m.unfiltered != nil {
		m.unfiltered.insertBatchIncremental(entry)
	}
	m.noteWindowAdmitted(entry)
	kt := m.unfilteredByKind[admittedPtr.Kind]
	if kt == nil {
		kt = newTreeDbUnindexed(customComparator)
		m.unfilteredByKind[admittedPtr.Kind] = kt
	}
	kt.insertBatchIncremental(entry)
	if admittedPtr.Kind == models.DNS {
		m.appendStatelessDNSLocked(admittedPtr)
	}
	m.treesMu.Unlock()
	w.mu.Unlock()

	pkg.UpdateSortCounterIfHigher(w.maxFullSortOrder)
	m.bumpRevisionKind(mk.Kind)
	m.bumpSessionKind(mk.Kind)
	m.bumpOutsidePoolAdmitKind(mk.Kind)
	return nil
}

// HasDeferredGiantCohort reports whether any of keys for kind was deferred by
// EnsureCohort because its cohort exceeds giantCohortThreshold (4096).
func (w *UnfilteredWindow) HasDeferredGiantCohort(kind models.Kind, keys ...string) bool {
	if len(keys) == 0 || !integrations.WindowKindEvictable(kind) {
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
	}
	return false
}

// PinKind loads all remaining off-heap mocks of kind into resident memory and
// pins kind for the rest of the set (used when urlNoise is active on HTTP/1).
func (w *UnfilteredWindow) PinKind(m *MockManager, kind models.Kind, reason string) error {
	w.mu.Lock()
	if w.pinnedKinds[kind] {
		w.mu.Unlock()
		return nil
	}
	w.mu.Unlock()

	allKind, err := w.store.LoadKindWithIdx(kind)
	if err != nil {
		return err
	}
	setGen := m.setGen.Load()
	w.mu.Lock()
	if w.pinnedKinds[kind] {
		w.mu.Unlock()
		return nil
	}
	w.pinnedKinds[kind] = true
	applyMapping := w.applyMapping
	tsStart, tsEnd, tsFirstStart, tsStrict := w.tsStart, w.tsEnd, w.tsFirstStart, w.stagedTsStrict
	var newEntries []treeBatchEntry
	var newDNS []*models.Mock
	for _, im := range allKind {
		ug := uint32(im.GlobalIdx)
		if im.Mock != nil && !w.replacedNames[im.Mock.Name] {
			w.pinnedIdxs[ug] = struct{}{}
		}
		if rec, already := w.resident[ug]; already {
			if !rec.isPinned {
				rec.isPinned = true
				w.resident[ug] = rec
			}
			continue
		}
		mk, preSetSort, origLifetime, ok := w.stampAdmittedMockLocked(im, setGen, applyMapping, w.currentMapping, tsStart, tsEnd, tsFirstStart, tsStrict, true)
		if !ok {
			continue
		}
		est := estimateDecodedMockBytes(mk)
		w.resident[ug] = windowResidentRec{
			globalIdx:       ug,
			name:            mk.Name,
			kind:            mk.Kind,
			key:             mk.TestModeInfo,
			preSetSortOrder: preSetSort,
			origLifetime:    origLifetime,
			estBytes:        est,
			isPinned:        true,
		}
		if mk.Name != "" {
			w.residentByName[mk.Name] = ug
		}
		w.residentByKind[mk.Kind]++
		w.residentBytes += est
		newEntries = append(newEntries, treeBatchEntry{key: mk.TestModeInfo, mk: mk})
		if mk.Kind == models.DNS {
			newDNS = append(newDNS, mk)
		}
	}
	if len(newEntries) > 0 {
		w.residentBytesAtom.Store(w.residentBytes)
		w.admitCount.Add(int64(len(newEntries)))
		m.treesMu.Lock()
		if m.unfiltered != nil {
			m.unfiltered.insertBatchIncremental(newEntries)
		}
		m.noteWindowAdmitted(newEntries)
		kt := m.unfilteredByKind[kind]
		if kt == nil {
			kt = newTreeDbUnindexed(customComparator)
			m.unfilteredByKind[kind] = kt
		}
		kt.insertBatchIncremental(newEntries)
		for _, mk := range newDNS {
			m.appendStatelessDNSLocked(mk)
		}
		m.treesMu.Unlock()
	}
	if w.logger != nil {
		w.logger.Info("mock window pinned kind resident for rest of set",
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

// sameMockPayloadExceptSortAndFilter reports whether next carries the exact
// same payload and metadata as old, differing at most in TestModeInfo.SortOrder
// and TestModeInfo.IsFiltered. Same-pointer updates (old == next) and mocks
// carrying unexported Spec.Learned / Spec.LearnedBinds conservatively return
// false so in-place payload edits and learned vars/binds always retain
// ov.postServe and are never dropped on eviction.
func sameMockPayloadExceptSortAndFilter(old, next *models.Mock) bool {
	if old == nil || next == nil || old == next {
		return false
	}
	if len(next.Spec.Learned()) > 0 || len(next.Spec.LearnedBinds()) > 0 ||
		len(old.Spec.Learned()) > 0 || len(old.Spec.LearnedBinds()) > 0 {
		return false
	}
	oldTM := old.TestModeInfo
	nextTM := next.TestModeInfo
	nextTM.SortOrder = oldTM.SortOrder
	nextTM.IsFiltered = oldTM.IsFiltered
	if oldTM != nextTM {
		return false
	}
	// Compare all non-TestModeInfo fields by temporarily checking on a stack
	// shallow copy so neither pooled pointer is mutated.
	oldCopy := *old
	nextCopy := *next
	nextCopy.TestModeInfo = oldCopy.TestModeInfo
	return sameOutsideMockValue(&oldCopy, &nextCopy)
}

// NoteUpdate records a mid-test UpdateUnFilteredMock into the per-test
// overlay so the mock's full post-serve state (SortOrder, IsFiltered,
// ReqBodyNoise, Spec.Clocks, learned vars, LearnedBinds) is preserved for the
// rest of the test and cleanly restored at the next test boundary.
func (w *UnfilteredWindow) NoteUpdate(old, next *models.Mock) {
	if next == nil || next.Name == "" {
		return
	}
	sortOnly := sameMockPayloadExceptSortAndFilter(old, next)
	w.mu.Lock()
	defer w.mu.Unlock()
	if existing, ok := w.overlay[next.Name]; ok && existing.postServe != nil {
		sortOnly = false
	}
	if sortOnly {
		w.overlay[next.Name] = windowOverlayEntry{
			deleted:         false,
			hasSortOverride: true,
			sortOrder:       next.TestModeInfo.SortOrder,
			isFiltered:      next.TestModeInfo.IsFiltered,
		}
	} else {
		w.overlay[next.Name] = windowOverlayEntry{deleted: false, postServe: next}
	}
	if g, ok := w.residentByName[next.Name]; ok {
		if rec, alive := w.resident[g]; alive {
			rec.key = next.TestModeInfo
			w.resident[g] = rec
		}
	}
}

// NoteDelete records a mid-test DeleteUnFilteredMock into the per-test
// overlay so off-heap queries never resurrect the deleted mock during the same
// test, and the boundary restore cleanly brings it back if needed.
func (w *UnfilteredWindow) NoteDelete(name string) {
	if name == "" {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.overlay[name] = windowOverlayEntry{deleted: true}
	if g, ok := w.residentByName[name]; ok {
		if rec, alive := w.resident[g]; alive {
			delete(w.resident, g)
			delete(w.residentByName, name)
			w.residentByKind[rec.kind]--
			if w.residentByKind[rec.kind] <= 0 {
				delete(w.residentByKind, rec.kind)
			}
			w.residentBytes -= rec.estBytes
			w.residentBytesAtom.Store(w.residentBytes)
		}
	}
}

// EvictOverBudget runs at exact view boundaries (outside round.mu) to
// LRU-evict admitted off-heap cohorts back down to budgetBytes when no matcher
// call is in flight. Pinned mocks, pinned kinds, mapped mocks, active-band
// mocks, mocks owned/trailing in the active exact view, and mocks with
// payload-mutating overlay entries are never evicted. Mocks whose only overlay
// change is SortOrder/IsFiltered retain a compact sort/filter override in
// w.overlay so re-admission restores the exact used/unused state while letting
// Go GC reclaim their payloads and weak-pointer parse caches; exact outside
// spent/claim maps remain untouched by name.
func (w *UnfilteredWindow) EvictOverBudget(m *MockManager) {
	if w == nil || m == nil || m.activeUnfilteredWindow() != w || (w.residentBytesAtom.Load() <= w.budgetBytes && !w.shrinkPending.Load()) {
		return
	}
	if w.inFlight.Load() > 0 {
		w.evictionDeferredCount.Add(1)
		return
	}
	w.mu.Lock()
	if m.activeUnfilteredWindow() != w || len(w.admitOrder) == 0 {
		w.mu.Unlock()
		return
	}
	targetBudget := w.budgetBytes
	if w.shrinkPending.Load() && targetBudget > 8<<20 {
		targetBudget /= 2
	}
	if w.residentBytes <= targetBudget {
		w.shrinkPending.Store(false)
		w.mu.Unlock()
		return
	}
	if w.inFlight.Load() > 0 {
		w.evictionDeferredCount.Add(1)
		w.mu.Unlock()
		return
	}
	if w.shrinkPending.Swap(false) && w.budgetBytes > 8<<20 {
		w.boundaryShrinkCount.Add(1)
	}
	curView := m.exact.view.Load()
	var evictKeysGlobal []models.TestModeInfo
	var evictNames []string
	evictByKind := make(map[models.Kind][]models.TestModeInfo)
	var evictDNSNames map[string]struct{}
	touched := make(map[models.Kind]struct{})
	kept := w.admitOrder[:0]
	for _, g := range w.admitOrder {
		rec, alive := w.resident[g]
		if !alive {
			continue
		}
		_, isMap := w.mappedIdxs[g]
		inBand := int(g) >= w.bandLo && int(g) < w.bandHi
		ov := w.overlay[rec.name]
		hasPayloadOverlay := ov.postServe != nil
		inActiveView := false
		if curView != nil && rec.name != "" {
			if _, ok := curView.index[rec.name]; ok {
				inActiveView = true
			} else if _, ok := curView.trailingIndex[rec.name]; ok {
				inActiveView = true
			}
		}
		protected := rec.isPinned || w.pinnedKinds[rec.kind] || isMap || inBand || hasPayloadOverlay || inActiveView
		if w.residentBytes > targetBudget && !protected {
			delete(w.resident, g)
			if curG, ok := w.residentByName[rec.name]; ok && curG == g {
				delete(w.residentByName, rec.name)
			}
			w.residentByKind[rec.kind]--
			if w.residentByKind[rec.kind] <= 0 {
				delete(w.residentByKind, rec.kind)
			}
			w.residentBytes -= rec.estBytes
			evictKeysGlobal = append(evictKeysGlobal, rec.key)
			if rec.name != "" {
				evictNames = append(evictNames, rec.name)
			}
			evictByKind[rec.kind] = append(evictByKind[rec.kind], rec.key)
			touched[rec.kind] = struct{}{}
			if rec.kind == models.DNS && rec.name != "" {
				if evictDNSNames == nil {
					evictDNSNames = make(map[string]struct{})
				}
				evictDNSNames[rec.name] = struct{}{}
			}
			continue
		}
		kept = append(kept, g)
	}
	w.admitOrder = kept
	w.residentBytesAtom.Store(w.residentBytes)
	removedFromMgr := false
	if len(evictKeysGlobal) > 0 {
		w.evictCount.Add(int64(len(evictKeysGlobal)))
		w.completeKeys = make(map[string]struct{})
		w.overrunWarnedThisTest = false
		m.treesMu.Lock()
		if m.activeUnfilteredWindow() == w {
			if m.unfiltered != nil {
				m.unfiltered.removeBatchIncremental(evictKeysGlobal)
			}
			for k, keys := range evictByKind {
				if kt := m.unfilteredByKind[k]; kt != nil {
					kt.removeBatchIncremental(keys)
				}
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
		// Bump revisions while w.mu is still held (revMu is a pure leaf lock)
		// so concurrent EnsureCohort callers see consistent revisions.
		if removedFromMgr {
			for k := range touched {
				m.bumpRevisionKind(k)
				m.bumpSessionKind(k)
				m.bumpOutsidePoolRevisionKind(k)
			}
		}
	}
	w.mu.Unlock()
}

// KindActive reports whether kind currently has active Pass-2 windowing
// (evictable and not dynamically pinned).
func (w *UnfilteredWindow) KindActive(kind models.Kind) bool {
	if !integrations.WindowKindEvictable(kind) {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return !w.pinnedKinds[kind]
}

// TotalByKind returns the total (resident + off-heap) unfiltered count for kind.
func (w *UnfilteredWindow) TotalByKind(kind models.Kind) int {
	return w.store.CountByKind(kind)
}

// MissAnnotation returns `"closest among N loaded of M unfiltered mocks"` when
// kind has off-heap mocks (N < M), or "" when all mocks of kind are resident.
func (w *UnfilteredWindow) MissAnnotation(kind models.Kind) string {
	total := w.store.CountByKind(kind)
	w.mu.Lock()
	res := w.residentByKind[kind]
	w.mu.Unlock()
	if total <= 0 || res >= total {
		return ""
	}
	return fmt.Sprintf("closest among %d loaded of %d unfiltered mocks", res, total)
}

// Stats returns a point-in-time diagnostic snapshot of window state.
func (w *UnfilteredWindow) Stats() UnfilteredWindowStats {
	w.mu.Lock()
	defer w.mu.Unlock()
	return UnfilteredWindowStats{
		TotalMocks:        w.totalCount,
		ResidentMocks:     len(w.resident),
		ResidentBytes:     w.residentBytes,
		BudgetBytes:       w.budgetBytes,
		PinnedMocks:       len(w.pinnedIdxs),
		MappedMocks:       len(w.mappedIdxs),
		BandLo:            w.bandLo,
		BandHi:            w.bandHi,
		FloorLo:           w.floorLo,
		FloorHi:           w.floorHi,
		AdmitCount:        w.admitCount.Load(),
		EvictCount:        w.evictCount.Load(),
		SlideCount:        w.slideCount.Load(),
		OverrunWarnCount:  w.overrunWarnCount.Load(),
		KeyLookupCount:    w.keyLookupCount.Load(),
		BoundaryShrinks:   w.boundaryShrinkCount.Load(),
		EvictionDeferred:  w.evictionDeferredCount.Load(),
		InFlightCalls:     w.inFlight.Load(),
		CompleteKeysCount: len(w.completeKeys),
	}
}

// loadByNameIn resolves a single off-heap recording by exact name in O(1) via
// w.store.LookupEntryMetaByName without scanning the cohort metadata, applying
// the same overlay, stamping, and view visibility checks as streaming.
func (w *UnfilteredWindow) loadByNameIn(m *MockManager, v *exactView, kind models.Kind, name string) (*models.Mock, error) {
	if w == nil || w.store == nil || name == "" || !w.published.Load() {
		return nil, nil
	}
	if v != nil && v.test != "" && !visibleInOpenTest(v, name) {
		return nil, nil
	}
	w.mu.Lock()
	if w.replacedNames[name] {
		w.mu.Unlock()
		return nil, nil
	}
	var (
		postServe       *models.Mock
		hasSortOverride bool
		sortOrder       int64
		isFiltered      bool
	)
	if ov, ok := w.overlay[name]; ok {
		if ov.deleted {
			w.mu.Unlock()
			return nil, nil
		}
		if ov.postServe != nil {
			postServe = ov.postServe
		} else if ov.hasSortOverride {
			hasSortOverride = true
			sortOrder = ov.sortOrder
			isFiltered = ov.isFiltered
		}
	}
	applyMapping := w.applyMapping
	tsStart, tsEnd, tsFirstStart, tsStrict := w.tsStart, w.tsEnd, w.tsFirstStart, w.stagedTsStrict
	var mapped bool
	if applyMapping {
		mapped = w.currentMapping[name]
	}
	w.mu.Unlock()

	if postServe != nil {
		if kind != "" && postServe.Kind != kind {
			return nil, nil
		}
		if !exactViewShowsForHydrate(v, postServe) {
			return nil, nil
		}
		return postServe, nil
	}

	setGen := m.setGen.Load()
	meta, ok, err := w.store.LookupEntryMetaByName(name)
	if err != nil || !ok {
		return nil, err
	}
	if meta.Kind != "" && kind != "" && meta.Kind != kind {
		return nil, nil
	}
	mk, err := w.store.DecodeOffHeapMeta(meta)
	if err != nil || mk == nil {
		return nil, err
	}
	if kind != "" && mk.Kind != kind {
		return nil, nil
	}
	if meta.GlobalIdx >= 0 {
		var singleMap map[string]bool
		if applyMapping && mapped {
			singleMap = map[string]bool{name: true}
		}
		if !w.stampKeyAndFilterLocked(mk, meta.GlobalIdx, meta.PreSetSortOrder, setGen, applyMapping, singleMap, tsStart, tsEnd, tsFirstStart, tsStrict) {
			return nil, nil
		}
	}
	if hasSortOverride {
		mk.TestModeInfo.SortOrder = sortOrder
		mk.TestModeInfo.IsFiltered = isFiltered
	}
	if !exactViewShowsForHydrate(v, mk) {
		return nil, nil
	}
	return mk, nil
}

// walkMergedUnfiltered performs the two-pointer merge walk of resident
// m.unfiltered entries and off-heap unfilteredDisk entries in exact tree order
// (SortOrder, ID), skipping overlay-deleted and already-resident entries.
// When narrowKeys is non-empty, only entries matching models.RequestKeys(kind)
// are visited.
//
// cheapSkip is called BEFORE decoding an off-heap entry; returning true skips
// the decode completely. visit returns false to stop the walk early.
func (w *UnfilteredWindow) walkMergedUnfiltered(
	m *MockManager,
	tree *TreeDb,
	kind models.Kind,
	narrowKeys []string,
	cheapSkip func(name string) bool,
	visit func(mk *models.Mock) bool,
) error {
	var res []treeBatchEntry
	if tree != nil {
		if len(narrowKeys) > 0 && models.HasRequestKeys(kind) {
			res = tree.keyedEntries(requestKeyIndex, narrowKeys, kind)
		} else {
			allRes := tree.snapshotKeyedEntries()
			for _, e := range allRes {
				if kind == "" || (e.mk != nil && e.mk.Kind == kind) {
					res = append(res, e)
				}
			}
		}
	}

	// Snapshot lightweight resident/overlay state under w.mu for skipping.
	w.mu.Lock()
	resIdxs := make(map[uint32]struct{}, len(w.resident))
	for g := range w.resident {
		resIdxs[g] = struct{}{}
	}
	resNames := make(map[string]struct{}, len(w.residentByName))
	for name := range w.residentByName {
		resNames[name] = struct{}{}
	}
	deletedNames := make(map[string]struct{})
	for name, ov := range w.overlay {
		if ov.deleted {
			deletedNames[name] = struct{}{}
		}
	}
	var replacedSnap map[string]bool
	if len(w.replacedNames) > 0 {
		replacedSnap = make(map[string]bool, len(w.replacedNames))
		for k, v := range w.replacedNames {
			replacedSnap[k] = v
		}
	}
	applyMapping := w.applyMapping
	tsStart, tsEnd, tsFirstStart, tsStrict := w.tsStart, w.tsEnd, w.tsFirstStart, w.stagedTsStrict
	var mappingCopy map[string]bool
	if applyMapping {
		mappingCopy = make(map[string]bool, len(w.currentMapping))
		for k, v := range w.currentMapping {
			mappingCopy[k] = v
		}
	}
	w.mu.Unlock()
	setGen := m.setGen.Load()

	// Sparse entries carrying a non-zero pre-set SortOrder may be
	// out of GlobalIdx order; sort them once (O(1) no-op when none exist) and
	// 3-way merge with the strictly ascending default-{g+1, g} off-heap stream.
	preSetMeta, preSetIdxs, err := w.store.SortedPreSetMeta()
	if err != nil {
		return err
	}

	// Build off-heap stream cursor (either keyed idxs or chunked full scan).
	type offCursor struct {
		keyed   bool
		idxs    []uint32
		idxPos  int
		nextPos int
		chunk   []OffHeapEntryMeta
		cPos    int
		done    bool
	}
	cur := &offCursor{}
	var keyedSet map[uint32]struct{}
	if len(narrowKeys) > 0 && models.HasRequestKeys(kind) {
		idxs, err := w.store.LookupRequestKeyGlobalIdxs(kind, narrowKeys)
		if err != nil {
			return err
		}
		cur.keyed = true
		cur.idxs = idxs
		if len(preSetMeta) > 0 {
			keyedSet = make(map[uint32]struct{}, len(idxs))
			for _, g := range idxs {
				keyedSet[g] = struct{}{}
			}
		}
	}

	var preSetOff []OffHeapEntryMeta
	if len(preSetMeta) > 0 {
		for _, meta := range preSetMeta {
			if kind != "" && meta.Kind != kind {
				continue
			}
			if keyedSet != nil {
				if _, ok := keyedSet[uint32(meta.GlobalIdx)]; !ok {
					continue
				}
			}
			if _, isRes := resIdxs[uint32(meta.GlobalIdx)]; isRes {
				continue
			}
			if replacedSnap[meta.Name] {
				continue
			}
			if _, del := deletedNames[meta.Name]; del {
				continue
			}
			if _, inRes := resNames[meta.Name]; inRes {
				continue
			}
			preSetOff = append(preSetOff, meta)
		}
	}

	nextOff := func() (OffHeapEntryMeta, bool, error) {
		for {
			if cur.keyed {
				if cur.idxPos >= len(cur.idxs) {
					cur.done = true
					return OffHeapEntryMeta{}, false, nil
				}
				g := int(cur.idxs[cur.idxPos])
				cur.idxPos++
				if _, isPS := preSetIdxs[uint32(g)]; isPS {
					continue
				}
				if _, isRes := resIdxs[uint32(g)]; isRes {
					continue
				}
				meta, ok, err := w.store.LookupEntryMetaAt(g)
				if err != nil || !ok {
					if err != nil {
						return OffHeapEntryMeta{}, false, err
					}
					continue
				}
				if kind != "" && meta.Kind != kind {
					continue
				}
				if replacedSnap[meta.Name] {
					continue
				}
				if _, del := deletedNames[meta.Name]; del {
					continue
				}
				if _, inRes := resNames[meta.Name]; inRes {
					continue
				}
				return meta, true, nil
			}
			for cur.cPos >= len(cur.chunk) {
				ch, err := w.store.ReadOffHeapChunk(cur.nextPos, 256)
				if err != nil {
					return OffHeapEntryMeta{}, false, err
				}
				if len(ch) == 0 {
					cur.done = true
					return OffHeapEntryMeta{}, false, nil
				}
				cur.nextPos += len(ch)
				cur.chunk = ch
				cur.cPos = 0
			}
			meta := cur.chunk[cur.cPos]
			cur.cPos++
			if _, isPS := preSetIdxs[uint32(meta.GlobalIdx)]; isPS {
				continue
			}
			if kind != "" && meta.Kind != kind {
				continue
			}
			if _, isRes := resIdxs[uint32(meta.GlobalIdx)]; isRes {
				continue
			}
			if replacedSnap[meta.Name] {
				continue
			}
			if _, del := deletedNames[meta.Name]; del {
				continue
			}
			if _, inRes := resNames[meta.Name]; inRes {
				continue
			}
			return meta, true, nil
		}
	}

	metaKey := func(meta OffHeapEntryMeta) models.TestModeInfo {
		s := meta.PreSetSortOrder
		if s == 0 {
			s = int64(meta.GlobalIdx) + 1
		}
		return models.TestModeInfo{SortOrder: s, ID: meta.GlobalIdx}
	}

	ri, pi := 0, 0
	if !applyMapping {
		// In timestamp mode, filtered-partition mocks carry negative SortOrder
		// (g - N) and sort strictly ahead of unfiltered-partition mocks (g + 1).
		// Phase 1 streams off-heap filtered-partition entries in ascending
		// GlobalIdx (= ascending negative SortOrder) merged against resident
		// filtered-partition entries (res[ri].key.SortOrder < 0) in O(1) RAM.
		p1Cur := &offCursor{keyed: cur.keyed, idxs: cur.idxs}
		nextOffP1 := func() (OffHeapEntryMeta, bool, error) {
			for {
				if p1Cur.keyed {
					if p1Cur.idxPos >= len(p1Cur.idxs) {
						p1Cur.done = true
						return OffHeapEntryMeta{}, false, nil
					}
					g := int(p1Cur.idxs[p1Cur.idxPos])
					p1Cur.idxPos++
					if _, isPS := preSetIdxs[uint32(g)]; isPS {
						continue
					}
					if _, isRes := resIdxs[uint32(g)]; isRes {
						continue
					}
					meta, ok, err := w.store.LookupEntryMetaAt(g)
					if err != nil || !ok {
						if err != nil {
							return OffHeapEntryMeta{}, false, err
						}
						continue
					}
					if kind != "" && meta.Kind != kind {
						continue
					}
					if replacedSnap[meta.Name] {
						continue
					}
					if _, del := deletedNames[meta.Name]; del {
						continue
					}
					if _, inRes := resNames[meta.Name]; inRes {
						continue
					}
					return meta, true, nil
				}
				for p1Cur.cPos >= len(p1Cur.chunk) {
					ch, err := w.store.ReadOffHeapChunk(p1Cur.nextPos, 256)
					if err != nil {
						return OffHeapEntryMeta{}, false, err
					}
					if len(ch) == 0 {
						p1Cur.done = true
						return OffHeapEntryMeta{}, false, nil
					}
					p1Cur.nextPos += len(ch)
					p1Cur.chunk = ch
					p1Cur.cPos = 0
				}
				meta := p1Cur.chunk[p1Cur.cPos]
				p1Cur.cPos++
				if _, isPS := preSetIdxs[uint32(meta.GlobalIdx)]; isPS {
					continue
				}
				if kind != "" && meta.Kind != kind {
					continue
				}
				if _, isRes := resIdxs[uint32(meta.GlobalIdx)]; isRes {
					continue
				}
				if replacedSnap[meta.Name] {
					continue
				}
				if _, del := deletedNames[meta.Name]; del {
					continue
				}
				if _, inRes := resNames[meta.Name]; inRes {
					continue
				}
				return meta, true, nil
			}
		}
		for {
			meta, has, err := nextOffP1()
			if err != nil {
				return err
			}
			if !has {
				break
			}
			if cheapSkip != nil && cheapSkip(meta.Name) {
				continue
			}
			mk, err := w.store.DecodeOffHeapMeta(meta)
			if err != nil {
				return err
			}
			if mk == nil {
				continue
			}
			if !w.stampKeyAndFilterLocked(mk, meta.GlobalIdx, meta.PreSetSortOrder, setGen, false, nil, tsStart, tsEnd, tsFirstStart, tsStrict) {
				continue
			}
			if mk.TestModeInfo.SortOrder >= 0 {
				continue
			}
			for ri < len(res) && res[ri].key.SortOrder < 0 && customComparator(res[ri].key, mk.TestModeInfo) <= 0 {
				rmk := res[ri].mk
				ri++
				if !visit(rmk) {
					return nil
				}
			}
			if !visit(mk) {
				return nil
			}
		}
		for ri < len(res) && res[ri].key.SortOrder < 0 {
			rmk := res[ri].mk
			ri++
			if !visit(rmk) {
				return nil
			}
		}
	}

	offMeta, hasOff, err := nextOff()
	if err != nil {
		return err
	}
	for ri < len(res) || hasOff || pi < len(preSetOff) {
		// Pick the next off-heap candidate between the strictly ascending
		// default-{g+1, g} stream and the sorted preSetSortOrder slice.
		usePreSet := false
		var nextOffMeta OffHeapEntryMeta
		hasAnyOff := false
		if hasOff && pi < len(preSetOff) {
			if customComparator(metaKey(preSetOff[pi]), metaKey(offMeta)) <= 0 {
				usePreSet = true
				nextOffMeta = preSetOff[pi]
			} else {
				nextOffMeta = offMeta
			}
			hasAnyOff = true
		} else if hasOff {
			nextOffMeta = offMeta
			hasAnyOff = true
		} else if pi < len(preSetOff) {
			usePreSet = true
			nextOffMeta = preSetOff[pi]
			hasAnyOff = true
		}

		takeRes := false
		if ri < len(res) {
			if !hasAnyOff {
				takeRes = true
			} else {
				offKey := metaKey(nextOffMeta)
				if customComparator(res[ri].key, offKey) <= 0 {
					takeRes = true
				}
			}
		}
		if takeRes {
			mk := res[ri].mk
			ri++
			if !visit(mk) {
				return nil
			}
			continue
		}
		// Yield off-heap entry (decode only if cheapSkip passes).
		curMeta := nextOffMeta
		if usePreSet {
			pi++
		} else {
			offMeta, hasOff, err = nextOff()
			if err != nil {
				return err
			}
		}
		if cheapSkip != nil && cheapSkip(curMeta.Name) {
			continue
		}
		mk, err := w.store.DecodeOffHeapMeta(curMeta)
		if err != nil {
			return err
		}
		if mk == nil {
			continue
		}
		if !w.stampKeyAndFilterLocked(mk, curMeta.GlobalIdx, curMeta.PreSetSortOrder, setGen, applyMapping, mappingCopy, tsStart, tsEnd, tsFirstStart, tsStrict) {
			continue
		}
		if !applyMapping && !usePreSet && mk.TestModeInfo.SortOrder < 0 {
			continue
		}
		if !visit(mk) {
			return nil
		}
	}
	return nil
}

// rangeOffHeapRecordedBefore visits all off-heap unfiltered mocks with
// ReqTimestampMock <= t in exact (reqTsNano, off) order.
func (w *UnfilteredWindow) rangeOffHeapRecordedBefore(t time.Time, visit func(*models.Mock) bool) error {
	cutNano := t.UnixNano()
	w.mu.Lock()
	resIdxs := make(map[uint32]struct{}, len(w.resident))
	for g := range w.resident {
		resIdxs[g] = struct{}{}
	}
	deletedNames := make(map[string]struct{})
	for name, ov := range w.overlay {
		if ov.deleted {
			deletedNames[name] = struct{}{}
		}
	}
	var replacedSnap map[string]bool
	if len(w.replacedNames) > 0 {
		replacedSnap = make(map[string]bool, len(w.replacedNames))
		for k, v := range w.replacedNames {
			replacedSnap[k] = v
		}
	}
	w.mu.Unlock()

	pos := 0
	for {
		ch, err := w.store.ReadOffHeapChunk(pos, 256)
		if err != nil {
			return err
		}
		if len(ch) == 0 {
			return nil
		}
		pos += len(ch)
		for _, meta := range ch {
			if meta.ReqTsNano > cutNano {
				return nil
			}
			if _, isRes := resIdxs[uint32(meta.GlobalIdx)]; isRes {
				continue
			}
			if replacedSnap[meta.Name] {
				continue
			}
			if _, del := deletedNames[meta.Name]; del {
				continue
			}
			mk, err := w.store.DecodeOffHeapMeta(meta)
			if err != nil {
				return err
			}
			if mk == nil {
				continue
			}
			if !visit(mk) {
				return nil
			}
		}
	}
}

// appendStatelessDNSLocked inserts a DNS mock into m.statelessUnfiltered[models.DNS]
// in canonical customComparator(SortOrder, ID) order so DNS answers always
// match full-pool staging order regardless of admission/restore order.
// Caller holds m.treesMu.Lock().
func (m *MockManager) appendStatelessDNSLocked(mk *models.Mock) {
	if mk == nil || mk.Kind != models.DNS {
		return
	}
	if m.statelessUnfiltered == nil {
		m.statelessUnfiltered = make(map[models.Kind]map[string][]*models.Mock)
	}
	km := m.statelessUnfiltered[models.DNS]
	if km == nil {
		km = make(map[string][]*models.Mock)
		m.statelessUnfiltered[models.DNS] = km
	}
	key := mk.Name
	if mk.Spec.DNSReq != nil {
		key = strings.ToLower(dns.Fqdn(mk.Spec.DNSReq.Name))
	}
	list := km[key]
	for i, cur := range list {
		if cur == mk || (cur != nil && cur.TestModeInfo.ID == mk.TestModeInfo.ID && cur.Name == mk.Name) {
			list[i] = mk
			sortStatelessDNSList(list)
			km[key] = list
			return
		}
	}
	pos, _ := slices.BinarySearchFunc(list, mk, func(cur, target *models.Mock) int {
		if cur == nil {
			return 1
		}
		return customComparator(cur.TestModeInfo, target.TestModeInfo)
	})
	list = append(list, nil)
	copy(list[pos+1:], list[pos:])
	list[pos] = mk
	km[key] = list
}

func sortStatelessDNSList(list []*models.Mock) {
	if len(list) <= 1 {
		return
	}
	slices.SortStableFunc(list, func(a, b *models.Mock) int {
		if a == nil || b == nil {
			if a == b {
				return 0
			}
			if a == nil {
				return 1
			}
			return -1
		}
		return customComparator(a.TestModeInfo, b.TestModeInfo)
	})
}

// buildTierIndexed builds a TreeDb tier using each IndexedMock's canonical
// GlobalIdx as {SortOrder: g+1, ID: g}, and propagates maxFullSortOrder.
func (m *MockManager) buildTierIndexed(items []IndexedMock, filtered bool, maxFullSortOrder int64) tierBuild {
	var rootTree *TreeDb
	if m.tierNameIndexEnabled.Load() {
		rootTree = newTreeDbIndexed(customComparator, len(items))
	} else {
		rootTree = newTreeDbUnindexedWithCap(customComparator, len(items))
	}
	b := tierBuild{
		tree:         rootTree,
		byKind:       make(map[models.Kind]*TreeDb),
		stateless:    make(map[models.Kind]map[string][]*models.Mock),
		touched:      map[models.Kind]struct{}{},
		inputs:       len(items),
		maxSortOrder: maxFullSortOrder,
	}
	if !filtered && len(items) > 0 {
		b.byName = make(map[string]namedUnfilteredEntry, len(items))
	}
	for _, im := range items {
		mock := im.Mock
		if mock == nil {
			continue
		}
		if mock.TestModeInfo.SortOrder == 0 {
			mock.TestModeInfo.SortOrder = int64(im.GlobalIdx) + 1
		}
		if mock.TestModeInfo.SortOrder > b.maxSortOrder {
			b.maxSortOrder = mock.TestModeInfo.SortOrder
		}
		mock.TestModeInfo.ID = im.GlobalIdx
		b.tree.insert(mock.TestModeInfo, mock)
		k := mock.Kind
		td := b.byKind[k]
		if td == nil {
			td = newTreeDbUnindexed(customComparator)
			b.byKind[k] = td
		}
		td.insert(mock.TestModeInfo, mock)
		b.touched[k] = struct{}{}
		if mock.Name != "" && models.MockHasPIIMaskedValues(mock) {
			if entry, ok := mocknoise.ExtractAnswerFakeLiterals(mock); ok {
				if b.piiMaskedEntries == nil {
					b.piiMaskedEntries = make(map[string]mocknoise.DeliveredFakeEntry)
				}
				b.piiMaskedEntries[mock.Name] = entry
			}
		}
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
		if !filtered && mock.Name != "" {
			isUntimed := mock.IsReadThrough() || mock.Spec.ReqTimestampMock.IsZero() || mock.Spec.ResTimestampMock.IsZero()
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
	return b
}
