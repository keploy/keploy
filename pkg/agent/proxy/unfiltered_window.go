package proxy

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// UnfilteredWindowBacking is attached to MockManager ONLY when the decoded
// unfiltered pool exceeds windowBudget (B - indexBytes) and
// KEPLOY_MOCK_WINDOW != off. When nil (below budget or kill-switched off),
// MockManager runs Stage 1 / today's path with zero overhead.
type UnfilteredWindowBacking interface {
	// Active reports whether any evictable-kind mock (DNS, HTTP/1, MySQL) is
	// currently non-resident on disk.
	Active() bool
	// LookupStatelessDNS resolves an evicted DNS fqdn key group whole from disk
	// (applying DiskMocks.onLoad), admits it into MockManager's DNS stateless
	// map + served LRU, and returns the admitted mocks.
	LookupStatelessDNS(fqdn string) ([]*models.Mock, error)
	// LookupSessionKey resolves an evicted HTTP/1 or MySQL key group whole from
	// disk (preserving current IsFiltered state and DiskMocks.onLoad), admits
	// the whole group into MockManager's unfiltered tier + served LRU, and
	// returns the newly admitted mocks.
	LookupSessionKey(ix *integrations.MockIndex, key string) ([]*models.Mock, error)
	// TouchServed promotes mockName's key group in the served LRU when a mock
	// is matched/served (UpdateUnFilteredMock / MarkMockAsUsed).
	TouchServed(mockName string)
	// NonResidentForKind returns the number of currently evicted mocks of kind
	// alongside (poolDecodedBytes, windowBudgetBytes) for honest mismatch
	// annotation via models.WithMockMismatchReporter.
	NonResidentForKind(kind models.Kind) (evicted int, poolBytes, budgetBytes int64)
	// RecordWindowMiss increments per-set observability counters when a miss
	// occurred while same-kind background mocks were outside the window.
	RecordWindowMiss(kind models.Kind, evicted int)
	// Detach clears the admission sink under ioMu so any in-flight admission
	// or eviction finishes before the MockManager swaps or resets its pools.
	Detach()
}

// WindowAdmissionSink is implemented by MockManager to admit and evict whole
// key groups cleanly while keeping m.unfiltered, m.unfilteredByKind,
// m.statelessUnfiltered, m.unfilteredByName, and parser revisions coherent.
type WindowAdmissionSink interface {
	AdmitWindowStatelessDNS(fqdn string, mocks []*models.Mock)
	EvictWindowStatelessDNS(fqdn string, names []string)
	AdmitWindowSessionMocks(mocks []*models.Mock)
	EvictWindowSessionMocks(kind models.Kind, names []string)
}

const (
	// defaultWindowTimeMargin pads the active test window [AfterTime, BeforeTime]
	// on both sides when selecting evictable key groups to keep resident.
	defaultWindowTimeMargin = 30 * time.Second

	// windowDecodedOverheadBytes matches the measured ~3 KB decoded footprint
	// baseline per mock when StoredSize is small or unavailable.
	windowDecodedOverheadBytes int64 = 2048

	windowKindDNS   uint8 = 0
	windowKindHTTP  uint8 = 1
	windowKindMySQL uint8 = 2

	groupFlagResident uint8 = 1 << 0
	groupFlagPinned   uint8 = 1 << 1
	groupFlagInLRU    uint8 = 1 << 2
)

func toWindowKind(k models.Kind) (uint8, bool) {
	switch k {
	case models.DNS:
		return windowKindDNS, true
	case models.HTTP:
		return windowKindHTTP, true
	case models.MySQL:
		return windowKindMySQL, true
	default:
		return 0, false
	}
}

func fromWindowKind(b uint8) models.Kind {
	switch b {
	case windowKindDNS:
		return models.DNS
	case windowKindHTTP:
		return models.HTTP
	case windowKindMySQL:
		return models.MySQL
	default:
		return ""
	}
}

// UnfilteredWindowStats summarizes Step-4 window activity for per-set INFO logs
// and test assertions.
type UnfilteredWindowStats struct {
	PoolDecodedBytes       int64
	WindowBudgetBytes      int64
	PinnedBytes            int64
	MetadataBytes          int64
	ResidentEvictableBytes int64
	EvictedTotal           int
	WindowHits             int64
	OnMissAdmissions       int64
	DiskLoads              int64
	Evictions              int64
	WindowMisses           int64
	FailSafeShrinks        int64
}

// windowMockRef is a 16-byte pointer-free reference to one evictable mock.
// SortOrder is always int64(id)+1.
type windowMockRef struct {
	nameOff  uint32 // offset in UnfilteredWindow.nameBlob
	id       int32  // stable chronological ID (SortOrder = int64(id)+1)
	groupIdx int32  // index into UnfilteredWindow.groupList (-1 if removed)
	nameLen  uint16 // byte length in nameBlob
}

// windowGroup is a 56-byte pointer-free descriptor of one whole evictable key
// group (all mocks sharing one DNS fqdn, HTTP/1 idKey, or MySQL query/stmt key).
type windowGroup struct {
	keyOff   uint32 // offset in UnfilteredWindow.keyBlob
	keyLen   uint16 // byte length in keyBlob
	kind     uint8  // windowKindDNS / windowKindHTTP / windowKindMySQL
	flags    uint8  // groupFlagResident | groupFlagPinned | groupFlagInLRU
	refStart uint32 // start index in UnfilteredWindow.mockRefs
	refCount uint32 // count in UnfilteredWindow.mockRefs
	minTs    int64  // earliest ReqTimestampMock UnixNano (0 if all untimed)
	maxTs    int64  // latest ReqTimestampMock UnixNano
	estBytes int64  // estimated decoded bytes for the whole group
	servedAt int64  // monotonic tick of last serve (0 = unserved)
	lruPrev  int32  // intrusive LRU previous group index (-1 = none)
	lruNext  int32  // intrusive LRU next group index (-1 = none)
}

func (g *windowGroup) isResident() bool { return g.flags&groupFlagResident != 0 }
func (g *windowGroup) isPinned() bool   { return g.flags&groupFlagPinned != 0 }
func (g *windowGroup) isInLRU() bool    { return g.flags&groupFlagInLRU != 0 }

func (g *windowGroup) setResident(v bool) {
	if v {
		g.flags |= groupFlagResident
	} else {
		g.flags &^= groupFlagResident
	}
}

func (g *windowGroup) setPinned(v bool) {
	if v {
		g.flags |= groupFlagPinned
	} else {
		g.flags &^= groupFlagPinned
	}
}

func (g *windowGroup) setInLRU(v bool) {
	if v {
		g.flags |= groupFlagInLRU
	} else {
		g.flags &^= groupFlagInLRU
	}
}

// UnfilteredWindow manages a byte-bounded sliding window + served LRU over
// evictable keyed kinds (DNS by fqdn, HTTP/1 keyed, MySQL keyed) backed by
// DiskMocks. All other kinds, protocol-phase/config/statement mocks, and the
// current test's mapped mocks stay pinned in memory.
//
// All per-mock and per-group index tables are flat pointer-free slices so even
// 1,000,000-mock pools add minimal RAM and zero GC pointer-scan overhead.
//
// Locking order: ioMu (serializes disk I/O + MockManager admission/eviction) ->
// mu (fast metadata lock; never performs disk I/O or calls MockManager).
type UnfilteredWindow struct {
	disk          *DiskMocks
	logger        *zap.Logger
	windowBudget  int64
	pinnedBytes   int64
	metadataBytes int64
	evictBudget   int64
	poolBytes     int64
	margin        time.Duration
	onWindowMiss  func(models.Kind, int)

	// Immutable pointer-free index tables populated once by BuildUnfilteredWindow.
	nameBlob  []byte
	keyBlob   []byte
	mockRefs  []windowMockRef
	nameSlots []uint32 // open-addressed table: refIdx+1 (0 = empty)
	keySlots  []uint32 // open-addressed table: groupIdx+1 (0 = empty)

	// isFilteredFn supplies the current IsFiltered membership for admitted
	// mocks so on-miss admission matches the current test's filter mode.
	isFilteredMu sync.RWMutex
	isFilteredFn func(mk *models.Mock) bool

	// ioMu serializes whole-group disk loads, admissions, evictions, and
	// per-test slides so concurrent on-miss lookups never double-admit a group.
	ioMu     sync.Mutex
	sink     WindowAdmissionSink // guarded by ioMu
	detached atomic.Bool

	// mu protects group residency state, intrusive LRU, and counters.
	mu                     sync.Mutex
	groupList              []windowGroup
	lruHead                int32 // most recently served (-1 if empty)
	lruTail                int32 // least recently served (-1 if empty)
	servedTick             int64
	residentEvictableBytes int64
	evictedByKind          [3]int
	evictedTotal           int
	activeCenterNano       int64
	activeStartNano        int64
	activeEndNano          int64
	warnedShrink           bool

	windowHits       atomic.Int64
	onMissAdmissions atomic.Int64
	diskLoads        atomic.Int64
	evictions        atomic.Int64
	windowMisses     atomic.Int64
	failSafeShrinks  atomic.Int64
}

// EstimateMockDecodedBytes estimates the in-memory decoded footprint of m
// (roughly 4.5x gob encoded bytes, floor 3 KB, matching DiskMocks).
func EstimateMockDecodedBytes(m *models.Mock) int64 {
	if m == nil {
		return 0
	}
	stored := m.StoredSize()
	if stored > 0 {
		est := (stored*9)/2 + windowDecodedOverheadBytes/2
		if est < 3072 {
			return 3072
		}
		return est
	}
	return 3072
}

// fnv1aString computes 64-bit FNV-1a over s without allocating.
func fnv1aString(s string) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	var h uint64 = offset64
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= prime64
	}
	return h
}

func fnv1aBytes(b []byte) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	var h uint64 = offset64
	for i := 0; i < len(b); i++ {
		h ^= uint64(b[i])
		h *= prime64
	}
	return h
}

func bytesEqualString(b []byte, s string) bool {
	if len(b) != len(s) {
		return false
	}
	for i := 0; i < len(s); i++ {
		if b[i] != s[i] {
			return false
		}
	}
	return true
}

func nextPow2Slots(count int) int {
	n := 16
	need := count*2 + 1 // <= 50% load factor for O(1) lookups
	if count > 100_000 {
		// At 100k-1M entries keep <= 66% load factor to save RAM.
		need = count + count/2 + 1
	}
	for n < need {
		n <<= 1
	}
	return n
}

// groupBuildTable is a pointer-free open-addressed hash table used during
// BuildUnfilteredWindow's single streaming pass to map groupKey -> groupIdx.
type groupBuildTable struct {
	keyBlob *[]byte
	groups  *[]windowGroup
	slots   []uint32 // groupIdx + 1 (0 = empty)
	count   int
}

func newGroupBuildTable(keyBlob *[]byte, groups *[]windowGroup) *groupBuildTable {
	return &groupBuildTable{
		keyBlob: keyBlob,
		groups:  groups,
		slots:   make([]uint32, 64),
	}
}

func (t *groupBuildTable) grow() {
	oldSlots := t.slots
	newCap := len(oldSlots) * 2
	newSlots := make([]uint32, newCap)
	mask := uint64(newCap - 1)
	kb := *t.keyBlob
	gs := *t.groups
	for _, entry := range oldSlots {
		if entry == 0 {
			continue
		}
		g := &gs[entry-1]
		h := fnv1aBytes(kb[g.keyOff : g.keyOff+uint32(g.keyLen)])
		idx := h & mask
		for newSlots[idx] != 0 {
			idx = (idx + 1) & mask
		}
		newSlots[idx] = entry
	}
	t.slots = newSlots
}

func (t *groupBuildTable) getOrAdd(key string, kind uint8) int32 {
	if (t.count+1)*3 >= len(t.slots)*2 {
		t.grow()
	}
	mask := uint64(len(t.slots) - 1)
	h := fnv1aString(key)
	idx := h & mask
	kb := *t.keyBlob
	gs := *t.groups
	for {
		entry := t.slots[idx]
		if entry == 0 {
			gIdx := int32(len(gs))
			off := uint32(len(kb))
			*t.keyBlob = append(*t.keyBlob, key...)
			*t.groups = append(*t.groups, windowGroup{
				keyOff:  off,
				keyLen:  uint16(len(key)),
				kind:    kind,
				lruPrev: -1,
				lruNext: -1,
			})
			t.slots[idx] = uint32(gIdx + 1)
			t.count++
			return gIdx
		}
		g := &gs[entry-1]
		if bytesEqualString(kb[g.keyOff:g.keyOff+uint32(g.keyLen)], key) {
			return int32(entry - 1)
		}
		idx = (idx + 1) & mask
	}
}

// BuildUnfilteredWindowOptions configures optional pinning overrides for
// BuildUnfilteredWindow.
type BuildUnfilteredWindowOptions struct {
	// PinHTTP keeps HTTP/1.x mocks pinned in memory (e.g. when non-id-shaped
	// global/per-test URL noise rules are configured).
	PinHTTP bool
}

// BuildUnfilteredWindow streams disk ONCE (zero LoadAll) to partition mocks
// into pinned vs evictable keyed groups (DNS fqdn, HTTP/1 keyed, MySQL keyed).
//
// Returns (win, initialResidentMocks, activated, err):
//   - If pinned mocks alone exceed windowBudget, logs WARN once and returns
//     (nil, nil, false, nil) so the caller falls back cleanly to today's full
//     pool path per B3.
//   - If there are no evictable groups, returns (nil, pinnedMocks, false, nil)
//     so the caller stages pinnedMocks directly with zero LoadAll.
//   - Otherwise returns the active UnfilteredWindow and the initial resident
//     mock slice (all pinned mocks + statements catalog + initial window of
//     whole evictable key groups fitting within windowBudget).
func BuildUnfilteredWindow(
	disk *DiskMocks,
	sink WindowAdmissionSink,
	windowBudget int64,
	windowMargin time.Duration,
	logger *zap.Logger,
	onWindowMiss func(models.Kind, int),
) (*UnfilteredWindow, []*models.Mock, bool, error) {
	return BuildUnfilteredWindowWithOptions(disk, sink, windowBudget, windowMargin, logger, onWindowMiss, BuildUnfilteredWindowOptions{})
}

// BuildUnfilteredWindowWithOptions is BuildUnfilteredWindow with optional
// pinning overrides.
func BuildUnfilteredWindowWithOptions(
	disk *DiskMocks,
	sink WindowAdmissionSink,
	windowBudget int64,
	windowMargin time.Duration,
	logger *zap.Logger,
	onWindowMiss func(models.Kind, int),
	opts BuildUnfilteredWindowOptions,
) (*UnfilteredWindow, []*models.Mock, bool, error) {
	if disk == nil || windowBudget <= 0 {
		return nil, nil, false, nil
	}
	if windowMargin <= 0 {
		windowMargin = defaultWindowTimeMargin
	}
	if logger == nil {
		logger = zap.NewNop()
	}

	var (
		pinnedMocks []*models.Mock
		pinnedNames = make(map[string]struct{})
		pinnedBytes int64
		poolBytes   int64
		nameBlob    []byte
		keyBlob     []byte
		rawRefs     []windowMockRef
		rawGroups   []windowGroup
		seq         int32
		earliestTs  int64
	)
	groupTab := newGroupBuildTable(&keyBlob, &rawGroups)

	err := disk.StreamRecorded(func(m *models.Mock) bool {
		if m == nil || m.Name == "" {
			return true
		}
		m.DeriveLifetime()
		est := EstimateMockDecodedBytes(m)
		poolBytes += est

		myID := seq
		mySort := int64(seq) + 1
		seq++

		tsNano := int64(0)
		if !m.Spec.ReqTimestampMock.IsZero() {
			tsNano = m.Spec.ReqTimestampMock.UnixNano()
			if earliestTs == 0 || tsNano < earliestTs {
				earliestTs = tsNano
			}
		}

		groupKey, evictable := integrations.WindowGroupKey(m)
		if opts.PinHTTP && m.Kind == models.HTTP {
			evictable = false
		}
		wk, kindOK := toWindowKind(m.Kind)
		if !evictable || !kindOK || len(groupKey) > 65535 || len(m.Name) > 65535 {
			m.TestModeInfo.SortOrder = mySort
			m.TestModeInfo.ID = int(myID)
			pinnedMocks = append(pinnedMocks, m)
			pinnedNames[m.Name] = struct{}{}
			pinnedBytes += est
			return true
		}

		gIdx := groupTab.getOrAdd(groupKey, wk)
		g := &rawGroups[gIdx]
		g.refCount++
		g.estBytes += est
		if tsNano > 0 {
			if g.minTs == 0 || tsNano < g.minTs {
				g.minTs = tsNano
			}
			if tsNano > g.maxTs {
				g.maxTs = tsNano
			}
		}

		nameOff := uint32(len(nameBlob))
		nameBlob = append(nameBlob, m.Name...)
		rawRefs = append(rawRefs, windowMockRef{
			nameOff:  nameOff,
			id:       myID,
			groupIdx: gIdx,
			nameLen:  uint16(len(m.Name)),
		})
		return true
	})
	if err != nil {
		return nil, nil, false, err
	}
	// Release temporary build hash table before statement pinning & packing.
	groupTab = nil

	// Always pin the DiskMocks statement catalog (B3: MySQL prepared statements
	// must resolve on cold pods even when data-plane queries are evicted).
	if stmts, sErr := disk.LoadStatements(); sErr == nil && len(stmts) > 0 {
		var stmtNeed map[string]*models.Mock
		for _, sm := range stmts {
			if sm == nil || sm.Name == "" {
				continue
			}
			if _, alreadyPinned := pinnedNames[sm.Name]; alreadyPinned {
				continue
			}
			if stmtNeed == nil {
				stmtNeed = make(map[string]*models.Mock)
			}
			stmtNeed[sm.Name] = sm
		}
		if len(stmtNeed) > 0 {
			// Remove any statement mock that happened to be classified evictable,
			// preserving its original chronological SortOrder/ID (O(N) map lookup).
			origID := make(map[string]int32, len(stmtNeed))
			for i := range rawRefs {
				r := &rawRefs[i]
				if r.groupIdx < 0 {
					continue
				}
				name := string(nameBlob[r.nameOff : r.nameOff+uint32(r.nameLen)])
				if sm, hit := stmtNeed[name]; hit {
					est := EstimateMockDecodedBytes(sm)
					g := &rawGroups[r.groupIdx]
					if g.refCount > 0 {
						g.refCount--
					}
					g.estBytes -= est
					if g.estBytes < 0 {
						g.estBytes = 0
					}
					origID[name] = r.id
					r.groupIdx = -1
				}
			}
			for _, sm := range stmts {
				if sm == nil || sm.Name == "" {
					continue
				}
				if _, ok := stmtNeed[sm.Name]; !ok {
					continue
				}
				if _, alreadyPinned := pinnedNames[sm.Name]; alreadyPinned {
					continue
				}
				sm.DeriveLifetime()
				est := EstimateMockDecodedBytes(sm)
				if prevID, ok := origID[sm.Name]; ok {
					sm.TestModeInfo.SortOrder = int64(prevID) + 1
					sm.TestModeInfo.ID = int(prevID)
				} else {
					sm.TestModeInfo.SortOrder = int64(seq) + 1
					sm.TestModeInfo.ID = int(seq)
					seq++
				}
				pinnedMocks = append(pinnedMocks, sm)
				pinnedNames[sm.Name] = struct{}{}
				pinnedBytes += est
			}
		}
	}

	if seq > 0 {
		pkg.UpdateSortCounterIfHigher(int64(seq))
	}

	// B3 rule: if pinned kinds alone exceed windowBudget, take today's full-pool
	// path and WARN once.
	if pinnedBytes > windowBudget {
		logger.Warn("pinned unfiltered mocks exceed resident memory budget; falling back to full unfiltered pool",
			zap.Int64("pinnedBytes", pinnedBytes),
			zap.Int64("windowBudgetBytes", windowBudget),
			zap.Int64("poolDecodedBytes", poolBytes),
			zap.Int("pinnedCount", len(pinnedMocks)),
			zap.Int("evictableGroups", len(rawGroups)))
		return nil, nil, false, nil
	}

	// Compact non-empty groups and sort deterministically (earliest minTs, then key).
	order := make([]int32, 0, len(rawGroups))
	for i := range rawGroups {
		if rawGroups[i].refCount > 0 {
			order = append(order, int32(i))
		}
	}
	if len(order) == 0 {
		return nil, pinnedMocks, false, nil
	}
	sort.Slice(order, func(i, j int) bool {
		gi, gj := &rawGroups[order[i]], &rawGroups[order[j]]
		if gi.minTs != gj.minTs {
			return gi.minTs < gj.minTs
		}
		ki := string(keyBlob[gi.keyOff : gi.keyOff+uint32(gi.keyLen)])
		kj := string(keyBlob[gj.keyOff : gj.keyOff+uint32(gj.keyLen)])
		return ki < kj
	})

	// Build final sorted groupList and old->new group index map.
	oldToNew := make([]int32, len(rawGroups))
	for i := range oldToNew {
		oldToNew[i] = -1
	}
	groupList := make([]windowGroup, len(order))
	var (
		totalEvictableRefs uint32
		evictedByKind      [3]int
		evictedTotal       int
	)
	for newIdx, oldIdx := range order {
		oldToNew[oldIdx] = int32(newIdx)
		g := rawGroups[oldIdx]
		g.refStart = totalEvictableRefs
		g.lruPrev = -1
		g.lruNext = -1
		totalEvictableRefs += g.refCount
		groupList[newIdx] = g
		evictedByKind[g.kind] += int(g.refCount)
		evictedTotal += int(g.refCount)
	}
	rawGroups = nil
	order = nil

	// Pack mockRefs contiguously by group via O(N) counting sort.
	mockRefs := make([]windowMockRef, totalEvictableRefs)
	{
		writeCursor := make([]uint32, len(groupList))
		for i := range groupList {
			writeCursor[i] = groupList[i].refStart
		}
		for _, r := range rawRefs {
			if r.groupIdx < 0 {
				continue
			}
			newG := oldToNew[r.groupIdx]
			if newG < 0 {
				continue
			}
			pos := writeCursor[newG]
			writeCursor[newG]++
			r.groupIdx = newG
			mockRefs[pos] = r
		}
	}
	rawRefs = nil

	// Build compact pointer-free open-addressed lookup tables.
	keySlots := make([]uint32, nextPow2Slots(len(groupList)))
	keyMask := uint64(len(keySlots) - 1)
	for i := range groupList {
		g := &groupList[i]
		h := fnv1aBytes(keyBlob[g.keyOff : g.keyOff+uint32(g.keyLen)])
		slot := h & keyMask
		for keySlots[slot] != 0 {
			slot = (slot + 1) & keyMask
		}
		keySlots[slot] = uint32(i + 1)
	}

	nameSlots := make([]uint32, nextPow2Slots(len(mockRefs)))
	nameMask := uint64(len(nameSlots) - 1)
	for i := range mockRefs {
		r := &mockRefs[i]
		h := fnv1aBytes(nameBlob[r.nameOff : r.nameOff+uint32(r.nameLen)])
		slot := h & nameMask
		for nameSlots[slot] != 0 {
			slot = (slot + 1) & nameMask
		}
		nameSlots[slot] = uint32(i + 1)
	}

	metadataBytes := int64(cap(nameBlob)) +
		int64(cap(keyBlob)) +
		int64(cap(mockRefs))*int64(unsafe.Sizeof(windowMockRef{})) +
		int64(cap(groupList))*int64(unsafe.Sizeof(windowGroup{})) +
		int64(cap(nameSlots))*4 +
		int64(cap(keySlots))*4

	evictBudget := windowBudget - pinnedBytes - metadataBytes
	if evictBudget < 0 {
		evictBudget = 0
	}

	w := &UnfilteredWindow{
		disk:             disk,
		sink:             sink,
		logger:           logger,
		windowBudget:     windowBudget,
		pinnedBytes:      pinnedBytes,
		metadataBytes:    metadataBytes,
		evictBudget:      evictBudget,
		poolBytes:        poolBytes,
		margin:           windowMargin,
		onWindowMiss:     onWindowMiss,
		nameBlob:         nameBlob,
		keyBlob:          keyBlob,
		mockRefs:         mockRefs,
		nameSlots:        nameSlots,
		keySlots:         keySlots,
		groupList:        groupList,
		lruHead:          -1,
		lruTail:          -1,
		evictedByKind:    evictedByKind,
		evictedTotal:     evictedTotal,
		activeCenterNano: earliestTs,
	}

	// Fill the initial resident window with whole evictable groups starting
	// from the earliest recorded timestamps until evictBudget is full.
	var initialNames []string
	for i := range w.groupList {
		g := &w.groupList[i]
		if w.residentEvictableBytes+g.estBytes > evictBudget {
			continue
		}
		g.setResident(true)
		w.residentEvictableBytes += g.estBytes
		w.evictedByKind[g.kind] -= int(g.refCount)
		w.evictedTotal -= int(g.refCount)
		end := g.refStart + g.refCount
		for pos := g.refStart; pos < end; pos++ {
			initialNames = append(initialNames, w.refName(pos))
		}
	}

	initialResident := make([]*models.Mock, 0, len(pinnedMocks)+len(initialNames))
	initialResident = append(initialResident, pinnedMocks...)
	if len(initialNames) > 0 {
		loaded, loadErr := disk.LoadByNames(initialNames)
		if loadErr != nil {
			return nil, nil, false, loadErr
		}
		w.diskLoads.Add(int64(len(loaded)))
		for _, m := range loaded {
			if m == nil {
				continue
			}
			m.DeriveLifetime()
			if refIdx, ok := w.lookupRefByName(m.Name); ok {
				r := &w.mockRefs[refIdx]
				m.TestModeInfo.SortOrder = int64(r.id) + 1
				m.TestModeInfo.ID = int(r.id)
			}
			initialResident = append(initialResident, m)
		}
	}

	// Keep initialResident in deterministic recorded SortOrder.
	sort.Slice(initialResident, func(i, j int) bool {
		if initialResident[i].TestModeInfo.SortOrder != initialResident[j].TestModeInfo.SortOrder {
			return initialResident[i].TestModeInfo.SortOrder < initialResident[j].TestModeInfo.SortOrder
		}
		return initialResident[i].TestModeInfo.ID < initialResident[j].TestModeInfo.ID
	})

	return w, initialResident, true, nil
}

func (w *UnfilteredWindow) refName(refIdx uint32) string {
	r := &w.mockRefs[refIdx]
	return string(w.nameBlob[r.nameOff : r.nameOff+uint32(r.nameLen)])
}

func (w *UnfilteredWindow) groupKeyString(g *windowGroup) string {
	return string(w.keyBlob[g.keyOff : g.keyOff+uint32(g.keyLen)])
}

func (w *UnfilteredWindow) groupDNSFQDN(g *windowGroup) string {
	if g.kind != windowKindDNS {
		return ""
	}
	return strings.TrimPrefix(w.groupKeyString(g), "dns\x00")
}

func (w *UnfilteredWindow) groupMockNames(g *windowGroup) []string {
	out := make([]string, g.refCount)
	for i := uint32(0); i < g.refCount; i++ {
		out[i] = w.refName(g.refStart + i)
	}
	return out
}

func (w *UnfilteredWindow) lookupGroupByKey(groupKey string) (int32, bool) {
	if len(w.keySlots) == 0 {
		return -1, false
	}
	mask := uint64(len(w.keySlots) - 1)
	slot := fnv1aString(groupKey) & mask
	for {
		entry := w.keySlots[slot]
		if entry == 0 {
			return -1, false
		}
		gIdx := int32(entry - 1)
		g := &w.groupList[gIdx]
		if bytesEqualString(w.keyBlob[g.keyOff:g.keyOff+uint32(g.keyLen)], groupKey) {
			return gIdx, true
		}
		slot = (slot + 1) & mask
	}
}

func (w *UnfilteredWindow) lookupRefByName(name string) (uint32, bool) {
	if len(w.nameSlots) == 0 || name == "" {
		return 0, false
	}
	mask := uint64(len(w.nameSlots) - 1)
	slot := fnv1aString(name) & mask
	for {
		entry := w.nameSlots[slot]
		if entry == 0 {
			return 0, false
		}
		refIdx := entry - 1
		r := &w.mockRefs[refIdx]
		if bytesEqualString(w.nameBlob[r.nameOff:r.nameOff+uint32(r.nameLen)], name) {
			return refIdx, true
		}
		slot = (slot + 1) & mask
	}
}

// SetSink binds or replaces the MockManager admission sink on this window.
func (w *UnfilteredWindow) SetSink(sink WindowAdmissionSink) {
	if w == nil {
		return
	}
	w.ioMu.Lock()
	w.sink = sink
	w.detached.Store(sink == nil)
	w.ioMu.Unlock()
}

// Detach clears the admission sink under ioMu so every in-flight disk load,
// admission, or eviction completes before MockManager swaps or resets its pools.
func (w *UnfilteredWindow) Detach() {
	if w == nil {
		return
	}
	w.ioMu.Lock()
	w.sink = nil
	w.detached.Store(true)
	w.ioMu.Unlock()
}

// SetIsFilteredFunc registers the callback returning whether an admitted mock
// should carry TestModeInfo.IsFiltered == true under the active test mode.
func (w *UnfilteredWindow) SetIsFilteredFunc(fn func(mk *models.Mock) bool) {
	if w == nil {
		return
	}
	w.isFilteredMu.Lock()
	w.isFilteredFn = fn
	w.isFilteredMu.Unlock()
}

func (w *UnfilteredWindow) currentIsFiltered(mk *models.Mock) bool {
	w.isFilteredMu.RLock()
	fn := w.isFilteredFn
	w.isFilteredMu.RUnlock()
	if fn == nil {
		return false
	}
	return fn(mk)
}

// Active reports whether at least one evictable mock is currently non-resident.
func (w *UnfilteredWindow) Active() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	active := w.evictedTotal > 0
	w.mu.Unlock()
	return active
}

// TouchServed marks mockName's key group hot in the served LRU so reused
// session/config/query mocks stay resident across tests.
func (w *UnfilteredWindow) TouchServed(mockName string) {
	if w == nil || mockName == "" {
		return
	}
	refIdx, ok := w.lookupRefByName(mockName)
	if !ok {
		return
	}
	gIdx := w.mockRefs[refIdx].groupIdx
	if gIdx < 0 {
		return
	}
	w.mu.Lock()
	if w.groupList[gIdx].isResident() {
		w.promoteServedLocked(gIdx)
	}
	w.mu.Unlock()
}

func (w *UnfilteredWindow) promoteServedLocked(gIdx int32) {
	w.servedTick++
	g := &w.groupList[gIdx]
	g.servedAt = w.servedTick
	if g.isInLRU() {
		if w.lruHead == gIdx {
			return
		}
		w.unlinkLRULocked(gIdx)
	}
	g.setInLRU(true)
	g.lruPrev = -1
	g.lruNext = w.lruHead
	if w.lruHead >= 0 {
		w.groupList[w.lruHead].lruPrev = gIdx
	} else {
		w.lruTail = gIdx
	}
	w.lruHead = gIdx
}

func (w *UnfilteredWindow) unlinkLRULocked(gIdx int32) {
	g := &w.groupList[gIdx]
	if !g.isInLRU() {
		return
	}
	prev, next := g.lruPrev, g.lruNext
	if prev >= 0 {
		w.groupList[prev].lruNext = next
	} else {
		w.lruHead = next
	}
	if next >= 0 {
		w.groupList[next].lruPrev = prev
	} else {
		w.lruTail = prev
	}
	g.lruPrev = -1
	g.lruNext = -1
	g.setInLRU(false)
}

// NonResidentForKind returns how many mocks of kind are currently evicted on
// disk along with (poolDecodedBytes, windowBudgetBytes).
func (w *UnfilteredWindow) NonResidentForKind(kind models.Kind) (evicted int, poolBytes, budgetBytes int64) {
	if w == nil {
		return 0, 0, 0
	}
	wk, ok := toWindowKind(kind)
	if !ok {
		return 0, w.poolBytes, w.windowBudget
	}
	w.mu.Lock()
	evicted = w.evictedByKind[wk]
	w.mu.Unlock()
	return evicted, w.poolBytes, w.windowBudget
}

// RecordWindowMiss increments window-miss observability counters.
func (w *UnfilteredWindow) RecordWindowMiss(kind models.Kind, evicted int) {
	if w == nil {
		return
	}
	w.windowMisses.Add(1)
	if w.onWindowMiss != nil {
		w.onWindowMiss(kind, evicted)
	}
}

// Stats returns a snapshot of window residency and hit/miss counters.
func (w *UnfilteredWindow) Stats() UnfilteredWindowStats {
	if w == nil {
		return UnfilteredWindowStats{}
	}
	w.mu.Lock()
	st := UnfilteredWindowStats{
		PoolDecodedBytes:       w.poolBytes,
		WindowBudgetBytes:      w.windowBudget,
		PinnedBytes:            w.pinnedBytes,
		MetadataBytes:          w.metadataBytes,
		ResidentEvictableBytes: w.residentEvictableBytes,
		EvictedTotal:           w.evictedTotal,
	}
	w.mu.Unlock()
	st.WindowHits = w.windowHits.Load()
	st.OnMissAdmissions = w.onMissAdmissions.Load()
	st.DiskLoads = w.diskLoads.Load()
	st.Evictions = w.evictions.Load()
	st.WindowMisses = w.windowMisses.Load()
	st.FailSafeShrinks = w.failSafeShrinks.Load()
	return st
}

// LookupStatelessDNS resolves an evicted DNS fqdn key group whole from disk,
// admits it into MockManager + served LRU, and returns the admitted mocks.
func (w *UnfilteredWindow) LookupStatelessDNS(fqdn string) ([]*models.Mock, error) {
	if w == nil {
		return nil, nil
	}
	groupKey, ok := integrations.DNSWindowGroupKey(fqdn)
	if !ok {
		return nil, nil
	}
	return w.lookupAndAdmitGroup(groupKey, true)
}

// LookupSessionKey resolves an evicted HTTP/1 or MySQL key group whole from
// disk, admits it into MockManager + served LRU, and returns the newly admitted
// mocks so RangeSessionMocksWithKey can visit them immediately.
func (w *UnfilteredWindow) LookupSessionKey(ix *integrations.MockIndex, key string) ([]*models.Mock, error) {
	if w == nil {
		return nil, nil
	}
	_, groupKey, ok := integrations.WindowGroupForLookup(ix, key)
	if !ok {
		return nil, nil
	}
	return w.lookupAndAdmitGroup(groupKey, false)
}

func (w *UnfilteredWindow) lookupAndAdmitGroup(groupKey string, isDNS bool) ([]*models.Mock, error) {
	gIdx, ok := w.lookupGroupByKey(groupKey)
	if !ok {
		return nil, nil
	}
	w.mu.Lock()
	if w.groupList[gIdx].isResident() {
		w.promoteServedLocked(gIdx)
		w.mu.Unlock()
		w.windowHits.Add(1)
		return nil, nil
	}
	w.mu.Unlock()

	w.ioMu.Lock()
	defer w.ioMu.Unlock()
	if w.detached.Load() {
		return nil, nil
	}

	// Re-check under ioMu + mu in case another goroutine just admitted gIdx.
	w.mu.Lock()
	g := &w.groupList[gIdx]
	if g.isResident() {
		w.promoteServedLocked(gIdx)
		w.mu.Unlock()
		w.windowHits.Add(1)
		return nil, nil
	}
	names := w.groupMockNames(g)
	fqdn := w.groupDNSFQDN(g)
	w.mu.Unlock()

	admitted, err := w.loadAndPrepareGroupMocks(names)
	if err != nil {
		return nil, err
	}

	if w.sink != nil && len(admitted) > 0 {
		if isDNS {
			w.sink.AdmitWindowStatelessDNS(fqdn, admitted)
		} else {
			w.sink.AdmitWindowSessionMocks(admitted)
		}
	}

	w.mu.Lock()
	g = &w.groupList[gIdx]
	g.setResident(true)
	w.residentEvictableBytes += g.estBytes
	w.evictedByKind[g.kind] -= int(g.refCount)
	w.evictedTotal -= int(g.refCount)
	w.promoteServedLocked(gIdx)
	w.mu.Unlock()

	w.onMissAdmissions.Add(1)
	w.evictToBudgetLocked(w.evictBudget, gIdx)
	return admitted, nil
}

func (w *UnfilteredWindow) loadAndPrepareGroupMocks(names []string) ([]*models.Mock, error) {
	loaded, err := w.disk.LoadByNames(names)
	if err != nil {
		return nil, err
	}
	w.diskLoads.Add(int64(len(loaded)))
	for _, m := range loaded {
		if m == nil {
			continue
		}
		m.DeriveLifetime()
		if refIdx, ok := w.lookupRefByName(m.Name); ok {
			r := &w.mockRefs[refIdx]
			m.TestModeInfo.SortOrder = int64(r.id) + 1
			m.TestModeInfo.ID = int(r.id)
		}
		m.TestModeInfo.IsFiltered = w.currentIsFiltered(m)
		m.MarkPooled()
	}
	return loaded, nil
}

// SlideWindow updates the resident window for a test's [afterTime, beforeTime]
// range plus margin and pins every group containing any mock in mappedNames.
// If underPressure is true (GOMEMLIMIT fail-safe), shrinks non-pinned groups
// to the served-LRU floor and logs WARN once.
func (w *UnfilteredWindow) SlideWindow(afterTime, beforeTime time.Time, mappedNames map[string]bool, underPressure bool) error {
	if w == nil {
		return nil
	}
	w.ioMu.Lock()
	defer w.ioMu.Unlock()
	if w.detached.Load() {
		return nil
	}

	var startNano, endNano, centerNano int64
	if !afterTime.IsZero() && !afterTime.Equal(models.BaseTime) {
		startNano = afterTime.Add(-w.margin).UnixNano()
		if !beforeTime.IsZero() && beforeTime.After(afterTime) {
			endNano = beforeTime.Add(w.margin).UnixNano()
			centerNano = afterTime.UnixNano() + (beforeTime.UnixNano()-afterTime.UnixNano())/2
		} else {
			endNano = afterTime.Add(w.margin).UnixNano()
			centerNano = afterTime.UnixNano()
		}
	}

	// Step 1: update test pins and collect evicted pinned groups + candidate
	// time-window groups.
	w.mu.Lock()
	w.activeStartNano = startNano
	w.activeEndNano = endNano
	if centerNano > 0 {
		w.activeCenterNano = centerNano
	}
	for i := range w.groupList {
		w.groupList[i].setPinned(false)
	}
	var mustAdmit []int32
	for name := range mappedNames {
		refIdx, ok := w.lookupRefByName(name)
		if !ok {
			continue
		}
		gIdx := w.mockRefs[refIdx].groupIdx
		if gIdx < 0 {
			continue
		}
		g := &w.groupList[gIdx]
		wasPinned := g.isPinned()
		g.setPinned(true)
		if !wasPinned && !g.isResident() {
			mustAdmit = append(mustAdmit, gIdx)
		}
	}

	var windowCandidates []int32
	if !underPressure && startNano > 0 && endNano >= startNano {
		for i := range w.groupList {
			g := &w.groupList[i]
			if g.isResident() || g.isPinned() {
				continue
			}
			// Group overlaps [startNano, endNano] (or untimed).
			if g.minTs == 0 || (g.maxTs >= startNano && g.minTs <= endNano) {
				windowCandidates = append(windowCandidates, int32(i))
			}
		}
	}
	w.mu.Unlock()

	// Step 2: batch-admit every evicted mapped group whole (every mapped mock of
	// the test is guaranteed pinned and resident).
	if len(mustAdmit) > 0 {
		if err := w.admitGroupsBatchUnderIO(mustAdmit); err != nil {
			return err
		}
	}

	// Step 3: fail-safe pressure shrink OR time-window fill.
	if underPressure {
		target := w.evictBudget / 8
		w.mu.Lock()
		overTarget := w.residentEvictableBytes > target
		w.mu.Unlock()
		if overTarget {
			w.shrinkToMinimumLocked()
		}
		return nil
	}

	if len(windowCandidates) > 0 {
		sort.Slice(windowCandidates, func(i, j int) bool {
			return groupDist(&w.groupList[windowCandidates[i]], centerNano) <
				groupDist(&w.groupList[windowCandidates[j]], centerNano)
		})

		// Build & sort outside-window unserved victims ONCE per SlideWindow
		// call (O(G log G) instead of O(C * G log G)).
		w.mu.Lock()
		var outsideVictims []int32
		for i := range w.groupList {
			g := &w.groupList[i]
			if !g.isResident() || g.isPinned() || g.isInLRU() {
				continue
			}
			if g.minTs > 0 && (g.maxTs < startNano || g.minTs > endNano) {
				outsideVictims = append(outsideVictims, int32(i))
			}
		}
		projResident := w.residentEvictableBytes
		w.mu.Unlock()

		sort.Slice(outsideVictims, func(i, j int) bool {
			gi, gj := &w.groupList[outsideVictims[i]], &w.groupList[outsideVictims[j]]
			if gi.maxTs != gj.maxTs {
				return gi.maxTs < gj.maxTs
			}
			return groupDist(gi, centerNano) > groupDist(gj, centerNano)
		})

		victimPos := 0
		var toEvict []int32
		var toAdmit []int32
		for _, gIdx := range windowCandidates {
			need := w.groupList[gIdx].estBytes
			for projResident+need > w.evictBudget && victimPos < len(outsideVictims) {
				vIdx := outsideVictims[victimPos]
				victimPos++
				toEvict = append(toEvict, vIdx)
				projResident -= w.groupList[vIdx].estBytes
			}
			if projResident+need > w.evictBudget {
				break
			}
			toAdmit = append(toAdmit, gIdx)
			projResident += need
		}

		if len(toEvict) > 0 {
			w.evictGroupsBatchUnderIO(toEvict)
		}
		if len(toAdmit) > 0 {
			if err := w.admitGroupsBatchUnderIO(toAdmit); err != nil {
				return err
			}
		}
	}

	w.evictToBudgetLocked(w.evictBudget, -1)
	return nil
}

// ShrinkToMinimum evicts non-pinned groups down to the served-LRU floor and
// logs a WARN once. Safe to call from fail-safe pressure checks.
func (w *UnfilteredWindow) ShrinkToMinimum() {
	if w == nil {
		return
	}
	w.ioMu.Lock()
	defer w.ioMu.Unlock()
	w.shrinkToMinimumLocked()
}

func (w *UnfilteredWindow) shrinkToMinimumLocked() {
	target := w.evictBudget / 8
	w.mu.Lock()
	before := w.residentEvictableBytes
	warn := !w.warnedShrink
	if warn {
		w.warnedShrink = true
	}
	w.mu.Unlock()

	w.evictToBudgetLocked(target, -1)
	w.failSafeShrinks.Add(1)

	if warn && w.logger != nil {
		w.mu.Lock()
		after := w.residentEvictableBytes
		w.mu.Unlock()
		w.logger.Warn("Go heap approaching GOMEMLIMIT; shrinking unfiltered mock window to minimum",
			zap.Int64("beforeWindowBytes", before),
			zap.Int64("afterWindowBytes", after),
			zap.Int64("windowBudgetBytes", w.windowBudget),
			zap.Int64("pinnedBytes", w.pinnedBytes))
	}
}

func (w *UnfilteredWindow) admitGroupsBatchUnderIO(groupIndices []int32) error {
	w.mu.Lock()
	var active []int32
	var allNames []string
	for _, gIdx := range groupIndices {
		g := &w.groupList[gIdx]
		if g.isResident() {
			continue
		}
		active = append(active, gIdx)
		end := g.refStart + g.refCount
		for pos := g.refStart; pos < end; pos++ {
			allNames = append(allNames, w.refName(pos))
		}
	}
	w.mu.Unlock()
	if len(active) == 0 {
		return nil
	}

	loaded, err := w.loadAndPrepareGroupMocks(allNames)
	if err != nil {
		return err
	}

	if w.sink != nil && len(loaded) > 0 {
		var sessionBatch []*models.Mock
		var dnsByFQDN map[string][]*models.Mock
		for _, m := range loaded {
			if m == nil {
				continue
			}
			if m.Kind == models.DNS {
				fqdn := dnsStatelessKey(m)
				if fqdn != "" {
					if dnsByFQDN == nil {
						dnsByFQDN = make(map[string][]*models.Mock)
					}
					dnsByFQDN[fqdn] = append(dnsByFQDN[fqdn], m)
				}
			} else {
				sessionBatch = append(sessionBatch, m)
			}
		}
		for fqdn, list := range dnsByFQDN {
			w.sink.AdmitWindowStatelessDNS(fqdn, list)
		}
		if len(sessionBatch) > 0 {
			w.sink.AdmitWindowSessionMocks(sessionBatch)
		}
	}

	w.mu.Lock()
	for _, gIdx := range active {
		g := &w.groupList[gIdx]
		if g.isResident() {
			continue
		}
		g.setResident(true)
		w.residentEvictableBytes += g.estBytes
		w.evictedByKind[g.kind] -= int(g.refCount)
		w.evictedTotal -= int(g.refCount)
	}
	w.mu.Unlock()
	return nil
}

func (w *UnfilteredWindow) evictGroupsBatchUnderIO(groupIndices []int32) {
	var namesByKind [3][]string
	var dnsGroups []struct {
		fqdn  string
		names []string
	}
	evictedCount := int64(0)

	w.mu.Lock()
	for _, gIdx := range groupIndices {
		g := &w.groupList[gIdx]
		if !g.isResident() || g.isPinned() {
			continue
		}
		names := w.groupMockNames(g)
		if g.kind == windowKindDNS {
			dnsGroups = append(dnsGroups, struct {
				fqdn  string
				names []string
			}{fqdn: w.groupDNSFQDN(g), names: names})
		} else {
			namesByKind[g.kind] = append(namesByKind[g.kind], names...)
		}
		g.setResident(false)
		g.servedAt = 0
		w.residentEvictableBytes -= g.estBytes
		w.evictedByKind[g.kind] += int(g.refCount)
		w.evictedTotal += int(g.refCount)
		w.unlinkLRULocked(gIdx)
		evictedCount++
	}
	w.mu.Unlock()

	if w.sink != nil {
		for _, dg := range dnsGroups {
			w.sink.EvictWindowStatelessDNS(dg.fqdn, dg.names)
		}
		for wk := uint8(1); wk < 3; wk++ {
			if len(namesByKind[wk]) > 0 {
				w.sink.EvictWindowSessionMocks(fromWindowKind(wk), namesByKind[wk])
			}
		}
	}
	if evictedCount > 0 {
		w.evictions.Add(evictedCount)
	}
}

func (w *UnfilteredWindow) evictToBudgetLocked(targetBytes int64, protect int32) {
	w.mu.Lock()
	if w.residentEvictableBytes <= targetBytes {
		w.mu.Unlock()
		return
	}
	// Pass 1: collect unserved (not in LRU) non-pinned resident groups, oldest first.
	var unserved []int32
	for i := range w.groupList {
		g := &w.groupList[i]
		if !g.isResident() || g.isPinned() || int32(i) == protect || g.isInLRU() {
			continue
		}
		unserved = append(unserved, int32(i))
	}
	w.mu.Unlock()

	sort.Slice(unserved, func(i, j int) bool {
		gi, gj := &w.groupList[unserved[i]], &w.groupList[unserved[j]]
		if gi.maxTs != gj.maxTs {
			return gi.maxTs < gj.maxTs
		}
		return unserved[i] < unserved[j]
	})
	for _, gIdx := range unserved {
		w.mu.Lock()
		done := w.residentEvictableBytes <= targetBytes
		w.mu.Unlock()
		if done {
			return
		}
		w.evictGroupUnderIO(gIdx)
	}

	// Pass 2: if still over targetBytes, evict least-recently-served non-pinned
	// groups from the tail of the intrusive served LRU.
	for {
		w.mu.Lock()
		if w.residentEvictableBytes <= targetBytes {
			w.mu.Unlock()
			return
		}
		victim := int32(-1)
		for cur := w.lruTail; cur >= 0; cur = w.groupList[cur].lruPrev {
			cand := &w.groupList[cur]
			if !cand.isResident() || cand.isPinned() || cur == protect {
				continue
			}
			victim = cur
			break
		}
		w.mu.Unlock()
		if victim < 0 {
			return
		}
		w.evictGroupUnderIO(victim)
	}
}

func (w *UnfilteredWindow) evictGroupUnderIO(gIdx int32) {
	w.mu.Lock()
	g := &w.groupList[gIdx]
	if !g.isResident() || g.isPinned() {
		w.mu.Unlock()
		return
	}
	names := w.groupMockNames(g)
	fqdn := w.groupDNSFQDN(g)
	kind := fromWindowKind(g.kind)
	g.setResident(false)
	g.servedAt = 0
	w.residentEvictableBytes -= g.estBytes
	w.evictedByKind[g.kind] += int(g.refCount)
	w.evictedTotal += int(g.refCount)
	w.unlinkLRULocked(gIdx)
	w.mu.Unlock()

	if w.sink != nil {
		if kind == models.DNS {
			w.sink.EvictWindowStatelessDNS(fqdn, names)
		} else {
			w.sink.EvictWindowSessionMocks(kind, names)
		}
	}
	w.evictions.Add(1)
}

func groupDist(g *windowGroup, centerNano int64) int64 {
	if g == nil || g.minTs == 0 || centerNano == 0 {
		return 0
	}
	mid := g.minTs + (g.maxTs-g.minTs)/2
	if mid >= centerNano {
		return mid - centerNano
	}
	return centerNano - mid
}

// FormatWindowMissReason returns the user-facing miss annotation whenever a
// miss occurs while same-kind background mocks are outside the active memory
// window. Uses MiB and points operators to the replay agent memory limit.
func FormatWindowMissReason(poolBytes, budgetBytes int64) string {
	poolMiB := float64(poolBytes) / (1024 * 1024)
	budgetMiB := float64(budgetBytes) / (1024 * 1024)
	return fmt.Sprintf(
		"a background mock was outside the memory window (pool %.1f MiB > budget %.1f MiB); increase the replay agent memory limit",
		poolMiB, budgetMiB,
	)
}

// kindForMismatchProtocol maps a MockMismatchReport.Protocol string (e.g.
// "HTTP", "MySQL", "DNS") to its models.Kind so sendMockNotFoundErrorFrom can
// check NonResidentForKind(kind).
func kindForMismatchProtocol(protocol string) models.Kind {
	switch strings.ToLower(strings.TrimSpace(protocol)) {
	case "http", "http/1", "http/1.1", "http1":
		return models.HTTP
	case "mysql":
		return models.MySQL
	case "dns":
		return models.DNS
	default:
		return models.Kind(protocol)
	}
}
