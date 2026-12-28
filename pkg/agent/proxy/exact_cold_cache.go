package proxy

import (
	"cmp"
	pathpkg "path"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

const (
	// maxColdCacheKeys caps the number of distinct (gen, processKey, kind, key)
	// candidate metadata buckets retained per staged set. Entries carry only
	// lightweight metadata (zero decoded bodies); lookups beyond the cap still
	// succeed directly without growing memory unboundedly.
	maxColdCacheKeys = 8192

	// maxColdCacheEntries bounds total cached candidate entries across all
	// retained buckets per staged set (36,000 covers 30k-scale single/multi-key
	// cohorts while still rejecting unbounded keys).
	maxColdCacheEntries = 36000

	// maxColdCacheBytes bounds total estimated RAM across all retained
	// single-key and multi-key candidate buckets per staged set.
	maxColdCacheBytes int64 = 16 << 20

	// maxColdPivotEntries caps cached (gen, processKey, kind, key, openTest)
	// pivot positions per staged set.
	maxColdPivotEntries = 32768

	// maxColdCacheNotices bounds the report/console notice list per set.
	// ColdCacheServed (the --remove-unused-mocks keep set) is NEVER capped.
	maxColdCacheNotices = 500
)

// coldCacheOwnersConfig is an immutable snapshot of ownership, test order,
// worker-scope names, and ordering mode for a staged set.
// ownerIdx maps each recording name to an index into ownerNames (interned
// test IDs with order[0..len(order)-1] first) so the map carries zero pointer
// values and classifyColdCandidate needs only one map lookup.
type coldCacheOwnersConfig struct {
	ownerIdx           map[string]int32
	ownerNames         []string
	order              []string
	orderSlot          map[string]int
	workers            map[string]struct{}
	firstRecordedFirst bool
	ownersPresent      bool
	fromMappingFile    bool
}

func (cfg *coldCacheOwnersConfig) ownerOf(name string) (string, int, bool) {
	if cfg == nil || len(cfg.ownerIdx) == 0 {
		return "", 0, false
	}
	idx, ok := cfg.ownerIdx[name]
	if !ok || idx < 0 || int(idx) >= len(cfg.ownerNames) {
		return "", 0, false
	}
	owner := cfg.ownerNames[idx]
	if int(idx) < len(cfg.order) {
		return owner, 2*int(idx) + 2, true
	}
	return owner, 2*len(cfg.order) + 2, true
}

type coldWindowSlot struct {
	start    time.Time
	end      time.Time
	orderIdx int
}

type coldSetKey struct {
	gen  uint64
	kind models.Kind
}

type coldSFSetKey struct {
	coldSetKey
	dropSeq uint64
}

type coldLookupKey struct {
	gen        uint64
	processKey string
	kind       models.Kind
	key        string
	multi      bool
}

type coldSFKey struct {
	coldLookupKey
	dropSeq uint64
}

type coldPivotKey struct {
	gen        uint64
	processKey string
	kind       models.Kind
	key        string
	openTest   string
}

type coldNoticeKey struct {
	kind      models.Kind
	callShape string
}

// coldResidentMeta holds lightweight metadata for a resident staged mock
// without retaining its *models.Mock pointer.
type coldResidentMeta struct {
	name       string
	recordedAt time.Time
	key        string
}

// coldSetMeta holds per-(gen, kind) set metadata built ONCE under singleflight.
type coldSetMeta struct {
	residentByKey map[string][]coldResidentMeta
	residentNames map[string]struct{}
	windows       []coldWindowSlot
	firstStart    time.Time
}

// coldKeyBucket holds pre-sorted lightweight candidates for one request key
// (or merged multi-key set). It never retains any *models.Mock pointer.
type coldKeyBucket struct {
	candidates []integrations.ColdCacheCandidate
	slots      []int
	estBytes   int64
}

// coldSFCall coordinates concurrent callers building the same key.
type coldSFCall[V any] struct {
	wg  sync.WaitGroup
	val V
	err error
}

// coldSingleflight deduplicates concurrent builds of the same key without
// holding its mutex across fn.
type coldSingleflight[K comparable, V any] struct {
	mu sync.Mutex
	m  map[K]*coldSFCall[V]
}

func (g *coldSingleflight[K, V]) Do(key K, fn func() (V, error)) (V, error) {
	g.mu.Lock()
	if g.m == nil {
		g.m = make(map[K]*coldSFCall[V])
	}
	if c, ok := g.m[key]; ok {
		g.mu.Unlock()
		c.wg.Wait()
		return c.val, c.err
	}
	c := &coldSFCall[V]{}
	c.wg.Add(1)
	g.m[key] = c
	g.mu.Unlock()

	defer func() {
		g.mu.Lock()
		delete(g.m, key)
		g.mu.Unlock()
		c.wg.Done()
	}()
	c.val, c.err = fn()
	return c.val, c.err
}

// coldCacheShared is shared across Proxy's run MockManager and all worker
// MockManagers (Proxy.ServeInstance) so index builds and cold-cache stats are
// shared across workers and dropped together at set end and Close.
type coldCacheShared struct {
	refs atomic.Int32

	mu             sync.RWMutex
	dropSeq        uint64
	cacheGen       uint64
	setMetaByKind  map[models.Kind]*coldSetMeta
	byKey          map[coldLookupKey]*coldKeyBucket
	keyOrder       []coldLookupKey
	cachedEntries  int
	cachedBytes    int64
	pivots         map[coldPivotKey]int
	errLoggedGen   uint64
	errLoggedKinds map[models.Kind]bool

	sfSet coldSingleflight[coldSFSetKey, *coldSetMeta]
	sfKey coldSingleflight[coldSFKey, *coldKeyBucket]

	indexBuilds atomic.Int64

	statsMu       sync.Mutex
	servedNames   map[string]struct{}
	noticeSeen    map[coldNoticeKey]struct{}
	notices       []models.ColdCacheNotice
	crossTestSeen map[coldCrossTestKey]struct{}
	crossTest     []models.ColdCacheNotice
}

type coldCrossTestKey struct {
	servingTest string
	kind        models.Kind
	callShape   string
	ownerTest   string
	mockName    string
}

const maxColdCacheCrossTest = 4096

func newColdCacheShared() *coldCacheShared {
	s := &coldCacheShared{}
	s.refs.Store(1)
	return s
}

func (s *coldCacheShared) currentDropSeq() uint64 {
	if s == nil {
		return 0
	}
	s.mu.RLock()
	seq := s.dropSeq
	s.mu.RUnlock()
	return seq
}

func (s *coldCacheShared) dropIndex() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.dropSeq++
	s.cacheGen = 0
	s.setMetaByKind = nil
	s.byKey = nil
	s.keyOrder = nil
	s.cachedEntries = 0
	s.cachedBytes = 0
	s.pivots = nil
	s.errLoggedGen = 0
	s.errLoggedKinds = nil
	s.mu.Unlock()
}

func (s *coldCacheShared) dropStats() {
	if s == nil {
		return
	}
	s.statsMu.Lock()
	s.servedNames = nil
	s.noticeSeen = nil
	s.notices = nil
	s.crossTestSeen = nil
	s.crossTest = nil
	s.statsMu.Unlock()
}

func (s *coldCacheShared) dropAll() {
	if s == nil {
		return
	}
	s.dropIndex()
	s.dropStats()
}

// coldProcessOwnersInfo is an immutable snapshot of per-recording process
// ownership (both test-owned and per-process pool/startup recordings).
type coldProcessOwnersInfo struct {
	byMock   map[string]string
	knownKey map[string]struct{}
}

func buildColdProcessOwnersInfo(owners map[string]string) *coldProcessOwnersInfo {
	if len(owners) == 0 {
		return nil
	}
	byMock := make(map[string]string, len(owners))
	var knownKey map[string]struct{}
	for name, pk := range owners {
		if name == "" {
			continue
		}
		byMock[name] = pk
		if pk != "" && pk != models.PoolKeyNone {
			if knownKey == nil {
				knownKey = make(map[string]struct{})
			}
			knownKey[pk] = struct{}{}
		}
	}
	if len(byMock) == 0 {
		return nil
	}
	return &coldProcessOwnersInfo{
		byMock:   byMock,
		knownKey: knownKey,
	}
}

// coldCacheState lives on MockManager.
type coldCacheState struct {
	shared            atomic.Pointer[coldCacheShared]
	cfgMu             sync.Mutex
	cfg               atomic.Pointer[coldCacheOwnersConfig]
	source            atomic.Pointer[agent.ColdCacheSource]
	poolOwnersInfo    atomic.Pointer[coldProcessOwnersInfo]
	processOwnersInfo atomic.Pointer[coldProcessOwnersInfo]

	scopeSkipMu       sync.Mutex
	scopeSkipGen      uint64
	scopeSkipOpenTest string
	scopeSkipNames    map[string]struct{}
}

func (c *coldCacheState) init() {
	c.shared.Store(newColdCacheShared())
}

func (c *coldCacheState) getShared() *coldCacheShared {
	if s := c.shared.Load(); s != nil {
		return s
	}
	s := newColdCacheShared()
	if c.shared.CompareAndSwap(nil, s) {
		return s
	}
	return c.shared.Load()
}

// isSharedColdCacheWorker reports whether m is a test worker manager sharing
// run's cold-cache store and recordedSetGen (bound by Proxy.ServeInstance).
func (m *MockManager) isSharedColdCacheWorker() bool {
	return m != nil && m.sharedRecordedSetGen.Load() != nil
}

func (m *MockManager) lookupColdProcessOwners() *coldProcessOwnersInfo {
	if m == nil {
		return nil
	}
	if info := m.coldCache.processOwnersInfo.Load(); info != nil {
		return info
	}
	return m.coldCache.poolOwnersInfo.Load()
}

// isRelativeSubpath reports whether p is a non-empty relative path (not
// PoolKeyNone, not absolute, and not escaping above ".").
func isRelativeSubpath(p string) bool {
	if p == "" || p == models.PoolKeyNone || strings.HasPrefix(p, "/") {
		return false
	}
	clean := pathpkg.Clean(p)
	return clean != ".." && !strings.HasPrefix(clean, "../")
}

// coldKeyMatchesPath reports whether process/directory key covers test ID path
// (exact match, directory prefix "key/...", or root "." for any relative path).
func coldKeyMatchesPath(key, path string) bool {
	if key == "" || key == models.PoolKeyNone || path == "" || path == models.PoolKeyNone {
		return false
	}
	if key == path {
		return true
	}
	if key == "." {
		return isRelativeSubpath(path)
	}
	clean := path
	if !strings.HasPrefix(path, "/") {
		clean = pathpkg.Clean(path)
	}
	return clean == key || strings.HasPrefix(clean, key+"/")
}

// matchColdProcessKey resolves a test ID path (directory/set key or file path)
// against known process keys using exact match, then longest directory prefix,
// then root "." for any relative path.
func matchColdProcessKey(known map[string]struct{}, path string) string {
	if path == "" || path == models.PoolKeyNone || len(known) == 0 {
		return ""
	}
	if _, ok := known[path]; ok {
		return path
	}
	best := ""
	for k := range known {
		if k == "." || !coldKeyMatchesPath(k, path) {
			continue
		}
		if len(k) > len(best) {
			best = k
		}
	}
	if best != "" {
		return best
	}
	if _, hasRoot := known["."]; hasRoot && coldKeyMatchesPath(".", path) {
		return "."
	}
	return ""
}

// coldCursorMatchesPath reports whether an explicit poolCursor (which may
// carry an instance suffix such as "svc1#1") is compatible with openTest's
// path.
func coldCursorMatchesPath(cursor, path string) bool {
	if path == "" || coldKeyMatchesPath(cursor, path) {
		return true
	}
	if base, _, hasHash := strings.Cut(cursor, "#"); hasHash && base != "" {
		return coldKeyMatchesPath(base, path)
	}
	return false
}

// resolveTestPoolKey determines the process/pool key for a test view opened by
// serveExactTest, preferring models.TestIDPath(test) when it matches a known
// process key and falling back to the manager's active poolCursor only when
// the test has no conflicting process path.
func (m *MockManager) resolveTestPoolKey(test string) string {
	if m == nil {
		return ""
	}
	path := models.TestIDPath(test)
	if path == models.PoolKeyNone {
		path = ""
	}
	if path != "" {
		if info := m.lookupColdProcessOwners(); info != nil {
			if k := matchColdProcessKey(info.knownKey, path); k != "" {
				return k
			}
		}
	}
	if pk := m.exact.poolCursor.Load(); pk != nil && *pk != "" && *pk != models.PoolKeyNone {
		if coldCursorMatchesPath(*pk, path) {
			return *pk
		}
	}
	return ""
}

func (m *MockManager) setColdPoolOwners(owners map[string]string) {
	if m == nil {
		return
	}
	m.coldCache.poolOwnersInfo.Store(buildColdProcessOwnersInfo(owners))
	if !m.isSharedColdCacheWorker() {
		if s := m.coldCache.shared.Load(); s != nil {
			s.dropIndex()
		}
	}
}

// SetColdCacheProcessOwners installs per-recording process ownership (both
// test-owned and per-process pool/startup recordings) for ColdCacheReadPool.
func (m *MockManager) SetColdCacheProcessOwners(owners map[string]string) {
	if m == nil {
		return
	}
	m.coldCache.processOwnersInfo.Store(buildColdProcessOwnersInfo(owners))
	if !m.isSharedColdCacheWorker() {
		if s := m.coldCache.shared.Load(); s != nil {
			s.dropIndex()
		}
	}
}

// shareColdCache points m at run's shared cold-cache index, stats, and
// recordedSetGen so all worker MockManagers share one singleflight metadata
// index and report every served recording name to the run's prune keep set.
func (m *MockManager) shareColdCache(run *MockManager) {
	if m == nil || run == nil || m == run {
		return
	}
	rs := run.coldCache.getShared()
	rs.refs.Add(1)
	if prev := m.coldCache.shared.Swap(rs); prev != nil && prev != rs {
		if prev.refs.Add(-1) <= 0 {
			prev.dropAll()
		}
	}
	m.sharedRecordedSetGen.Store(&run.recordedSetGen)
	if cfg := run.coldCache.cfg.Load(); cfg != nil {
		m.coldCache.cfg.Store(cfg)
	}
	if src := run.coldCache.source.Load(); src != nil {
		m.coldCache.source.Store(src)
	}
	if po := run.coldCache.poolOwnersInfo.Load(); po != nil {
		m.coldCache.poolOwnersInfo.Store(po)
	}
	if pro := run.coldCache.processOwnersInfo.Load(); pro != nil {
		m.coldCache.processOwnersInfo.Store(pro)
	}
}

func (m *MockManager) invalidateColdCacheIndex(clearStats bool) {
	if m == nil {
		return
	}
	if !m.isSharedColdCacheWorker() {
		if s := m.coldCache.shared.Load(); s != nil {
			s.dropIndex()
			if clearStats {
				s.dropStats()
			}
		}
	}
	m.coldCache.scopeSkipMu.Lock()
	m.coldCache.scopeSkipGen = 0
	m.coldCache.scopeSkipOpenTest = ""
	m.coldCache.scopeSkipNames = nil
	m.coldCache.scopeSkipMu.Unlock()
}

func (m *MockManager) resetColdCache() {
	if m == nil {
		return
	}
	m.coldCache.cfgMu.Lock()
	m.coldCache.cfg.Store(nil)
	m.coldCache.cfgMu.Unlock()
	m.coldCache.source.Store(nil)
	m.coldCache.poolOwnersInfo.Store(nil)
	m.coldCache.processOwnersInfo.Store(nil)
	if !m.isSharedColdCacheWorker() {
		if s := m.coldCache.shared.Load(); s != nil {
			s.dropAll()
		}
	}
	m.coldCache.scopeSkipMu.Lock()
	m.coldCache.scopeSkipGen = 0
	m.coldCache.scopeSkipOpenTest = ""
	m.coldCache.scopeSkipNames = nil
	m.coldCache.scopeSkipMu.Unlock()
}

func (m *MockManager) closeColdCache() {
	if m == nil {
		return
	}
	m.coldCache.cfgMu.Lock()
	m.coldCache.cfg.Store(nil)
	m.coldCache.cfgMu.Unlock()
	m.coldCache.source.Store(nil)
	m.coldCache.poolOwnersInfo.Store(nil)
	m.coldCache.processOwnersInfo.Store(nil)
	m.sharedRecordedSetGen.Store(nil)
	m.coldCache.scopeSkipMu.Lock()
	m.coldCache.scopeSkipGen = 0
	m.coldCache.scopeSkipOpenTest = ""
	m.coldCache.scopeSkipNames = nil
	m.coldCache.scopeSkipMu.Unlock()
	if s := m.coldCache.shared.Swap(nil); s != nil {
		if s.refs.Add(-1) <= 0 {
			s.dropAll()
		}
	}
}

// SetColdCacheSource installs the key-indexed metadata source for
// ColdCacheReadPool (nil clears it).
func (m *MockManager) SetColdCacheSource(src agent.ColdCacheSource) {
	if m == nil {
		return
	}
	if src == nil {
		m.coldCache.source.Store(nil)
	} else {
		cp := src
		m.coldCache.source.Store(&cp)
	}
	if !m.isSharedColdCacheWorker() {
		if s := m.coldCache.shared.Load(); s != nil {
			s.dropIndex()
		}
	}
}

// SetColdCacheOwners installs the recording-to-test ownership map, test order,
// worker-scope recording names, and ordering mode for the staged set.
// Worker-scope names are tracked so MappedToOtherTest never treats between-test
// or worker recordings as owned by another test, while eligible non-excluded
// between-test READ recordings remain available in ColdCacheReadPool placed
// chronologically by recorded time.
// Passing an empty/nil owners map marks ownership absent so ColdCacheReadPool
// fails closed (ok=false).
func (m *MockManager) SetColdCacheOwners(owners map[string]string, order []string, workers []string, firstRecordedFirst bool) {
	m.SetColdCacheOwnersWithSource(owners, order, workers, firstRecordedFirst, false)
}

// SetColdCacheOwnersWithSource atomically installs the recording-to-test
// ownership map, test order, worker-scope recording names, ordering mode, and
// whether the owner map came from an explicit mappings.yaml file rather than
// window-derived ownership.
func (m *MockManager) SetColdCacheOwnersWithSource(owners map[string]string, order []string, workers []string, firstRecordedFirst bool, fromMappingFile bool) {
	if m == nil {
		return
	}
	if len(owners) == 0 {
		m.coldCache.cfgMu.Lock()
		m.coldCache.cfg.Store(&coldCacheOwnersConfig{
			firstRecordedFirst: firstRecordedFirst,
			ownersPresent:      false,
			fromMappingFile:    false,
		})
		m.coldCache.cfgMu.Unlock()
		if !m.isSharedColdCacheWorker() {
			if s := m.coldCache.shared.Load(); s != nil {
				s.dropIndex()
			}
		}
		return
	}
	orderCp := make([]string, 0, len(order))
	orderSlot := make(map[string]int, len(order))
	ownerToIdx := make(map[string]int32, len(order))
	ownerNames := make([]string, 0, len(order))
	for _, t := range order {
		if t == "" {
			continue
		}
		if _, dup := orderSlot[t]; dup {
			continue
		}
		ownerToIdx[t] = int32(len(ownerNames))
		ownerNames = append(ownerNames, t)
		orderSlot[t] = 2*len(orderCp) + 2
		orderCp = append(orderCp, t)
	}
	ownerIdx := make(map[string]int32, len(owners))
	hasAnyEntry := false
	for k, v := range owners {
		if k == "" {
			continue
		}
		hasAnyEntry = true
		if v == "" {
			continue
		}
		idx, ok := ownerToIdx[v]
		if !ok {
			idx = int32(len(ownerNames))
			ownerToIdx[v] = idx
			ownerNames = append(ownerNames, v)
		}
		ownerIdx[k] = idx
	}
	var workerSet map[string]struct{}
	if len(workers) > 0 {
		workerSet = make(map[string]struct{}, len(workers))
		for _, w := range workers {
			if w != "" {
				workerSet[w] = struct{}{}
			}
		}
	}
	m.coldCache.cfgMu.Lock()
	m.coldCache.cfg.Store(&coldCacheOwnersConfig{
		ownerIdx:           ownerIdx,
		ownerNames:         ownerNames,
		order:              orderCp,
		orderSlot:          orderSlot,
		workers:            workerSet,
		firstRecordedFirst: firstRecordedFirst,
		ownersPresent:      hasAnyEntry,
		fromMappingFile:    fromMappingFile && hasAnyEntry,
	})
	m.coldCache.cfgMu.Unlock()
	if !m.isSharedColdCacheWorker() {
		if s := m.coldCache.shared.Load(); s != nil {
			s.dropIndex()
		}
	}
	m.coldCache.scopeSkipMu.Lock()
	m.coldCache.scopeSkipGen = 0
	m.coldCache.scopeSkipOpenTest = ""
	m.coldCache.scopeSkipNames = nil
	m.coldCache.scopeSkipMu.Unlock()
}

// SetOwnersFromMappingFile records whether the currently staged cold-cache
// owner table came from an explicit mappings.yaml file rather than
// window-derived ownership.
func (m *MockManager) SetOwnersFromMappingFile(fromFile bool) {
	if m == nil {
		return
	}
	m.coldCache.cfgMu.Lock()
	defer m.coldCache.cfgMu.Unlock()
	cur := m.coldCache.cfg.Load()
	if cur == nil {
		if !fromFile {
			return
		}
		m.coldCache.cfg.Store(&coldCacheOwnersConfig{fromMappingFile: true})
		return
	}
	cp := *cur
	cp.fromMappingFile = fromFile
	m.coldCache.cfg.Store(&cp)
}

// isColdCacheExcludedMock reports whether m must never be offered as a
// cold-cache READ candidate (protocol-phase, undelivered, message delivery,
// async, or unnamed).
func isColdCacheExcludedMock(m *models.Mock) bool {
	if m == nil || m.Name == "" {
		return true
	}
	return m.IsProtocolPhase() ||
		m.IsUndelivered() ||
		models.IsMessageDelivery(m) ||
		m.IsAsync() ||
		m.TestModeInfo.IsAsyncLane
}

func (m *MockManager) isColdCacheWorkerName(cfg *coldCacheOwnersConfig, name string) bool {
	if name == "" {
		return true
	}
	if cfg != nil && len(cfg.workers) > 0 {
		if _, ok := cfg.workers[name]; ok {
			return true
		}
	}
	if rw := m.exact.worker.Load(); rw != nil {
		if rw.has(name) {
			return true
		}
	}
	if bg := m.exact.bg.Load(); bg != nil && bg.inWorker(name) {
		return true
	}
	return false
}

// coldNameSets returns the immutable skip-name and allow-name sets for v's
// open test, constructed once per test view. Because tests replay sequentially
// under exact serving, takenByOther(i) (captured in v.taken at install) does
// not change while v is open, so caching via sync.Once is exact. Any recording
// in v already taken by another test of an overlap group is placed in allow
// (never skip) so ColdCacheReadPool can still answer a read repeat in both
// forward and reverse replay orders.
func (v *exactView) coldNameSets() (skip, allow map[string]struct{}) {
	if v == nil || len(v.owned) == 0 {
		return nil, nil
	}
	v.coldSkipOnce.Do(func() {
		skipMap := make(map[string]struct{}, len(v.owned))
		var allowMap map[string]struct{}
		for i, mk := range v.owned {
			if mk == nil || mk.Name == "" {
				continue
			}
			if v.takenByOther(i) {
				if allowMap == nil {
					allowMap = make(map[string]struct{})
				}
				allowMap[mk.Name] = struct{}{}
				continue
			}
			skipMap[mk.Name] = struct{}{}
		}
		v.coldSkipNames = skipMap
		v.coldAllowNames = allowMap
	})
	return v.coldSkipNames, v.coldAllowNames
}

// scopeColdCacheIdentity returns the open test ID (explicitly set by
// SetScopeOpenTest or inferred from scopeOwned) and skip-name set for an open
// SetScopeMocks scope, cached per scopeOwnedGen.
func (m *MockManager) scopeColdCacheIdentity(cfg *coldCacheOwnersConfig) (string, map[string]struct{}) {
	m.scopeOwnedMu.Lock()
	gen := m.scopeOwnedGen
	owned := m.scopeOwned
	explicitOpen := m.scopeOpenTest
	m.scopeOwnedMu.Unlock()

	m.coldCache.scopeSkipMu.Lock()
	defer m.coldCache.scopeSkipMu.Unlock()
	if m.coldCache.scopeSkipGen == gen && gen != 0 {
		return m.coldCache.scopeSkipOpenTest, m.coldCache.scopeSkipNames
	}
	var skip map[string]struct{}
	openTest := explicitOpen
	if len(owned) > 0 {
		skip = make(map[string]struct{}, len(owned))
		for _, mk := range owned {
			if mk == nil || mk.Name == "" {
				continue
			}
			skip[mk.Name] = struct{}{}
			if openTest == "" && cfg != nil {
				if owner, _, ok := cfg.ownerOf(mk.Name); ok && owner != "" {
					openTest = owner
				}
			}
		}
	}
	m.coldCache.scopeSkipGen = gen
	m.coldCache.scopeSkipOpenTest = openTest
	m.coldCache.scopeSkipNames = skip
	return openTest, skip
}

// buildColdWindows builds sorted test-window slots aligned with cfg.order and
// computes the earliest recorded test start time (firstStart).
func (m *MockManager) buildColdWindows(cfg *coldCacheOwnersConfig) ([]coldWindowSlot, time.Time) {
	var firstStart time.Time
	if p := m.firstWindowStartAtomic.Load(); p != nil && !p.IsZero() {
		firstStart = *p
	}
	tw := m.testWindows.Load()
	if tw == nil || tw.Len() == 0 {
		return nil, firstStart
	}
	n := tw.Len()
	wins := make([]coldWindowSlot, 0, n)
	for i := 0; i < n; i++ {
		w := tw.Window(i)
		if w.Start.IsZero() {
			continue
		}
		if firstStart.IsZero() || w.Start.Before(firstStart) {
			firstStart = w.Start
		}
		orderIdx := i
		if cfg != nil && len(cfg.orderSlot) > 0 {
			if w.TestCase != "" {
				if slot, ok := cfg.orderSlot[w.TestCase]; ok {
					orderIdx = (slot - 2) / 2
				} else {
					orderIdx = len(cfg.order)
				}
			} else {
				orderIdx = len(cfg.order)
			}
		}
		wins = append(wins, coldWindowSlot{
			start:    w.Start,
			end:      w.End,
			orderIdx: orderIdx,
		})
	}
	slices.SortFunc(wins, func(a, b coldWindowSlot) int {
		if c := a.start.Compare(b.start); c != 0 {
			return c
		}
		if c := a.end.Compare(b.end); c != 0 {
			return c
		}
		return cmp.Compare(a.orderIdx, b.orderIdx)
	})
	return wins, firstStart
}

// classifyColdCandidate computes (OwnerTest, slot) for one candidate.
// Owned recordings take their test's even slot (2*orderIdx + 2).
// Unowned recordings strictly before firstStart are start-up (OwnerTest="", slot=0).
// Unowned recordings at or after firstStart are placed chronologically among
// the test windows with OwnerTest=integrations.ColdCacheBetweenTests:
//   - during window w (w.start <= at < w.end): slot = 2*w.orderIdx + 2 (tie-broken by RecordedAt)
//   - in the gap after w ended (at >= w.end):  slot = 2*w.orderIdx + 3
func classifyColdCandidate(cfg *coldCacheOwnersConfig, wins []coldWindowSlot, firstStart time.Time, name string, recordedAt time.Time) (string, int) {
	if owner, slot, ok := cfg.ownerOf(name); ok && owner != "" {
		return owner, slot
	}
	if recordedAt.IsZero() || firstStart.IsZero() || recordedAt.Before(firstStart) {
		return "", 0
	}
	if len(wins) == 0 {
		// firstStart is known, recordedAt >= firstStart, but no per-test windows:
		// treat as between tests placed after start-up.
		return integrations.ColdCacheBetweenTests, 1
	}
	k := sort.Search(len(wins), func(i int) bool {
		return wins[i].start.After(recordedAt)
	})
	if k == 0 {
		return "", 0
	}
	w := wins[k-1]
	if !w.end.IsZero() && !recordedAt.Before(w.end) {
		return integrations.ColdCacheBetweenTests, 2*w.orderIdx + 3
	}
	return integrations.ColdCacheBetweenTests, 2*w.orderIdx + 2
}

// buildSetMeta collects lightweight resident key metadata (no *models.Mock
// pointers retained) and aligned test windows for (rev, kind).
func (m *MockManager) buildSetMeta(kind models.Kind, cfg *coldCacheOwnersConfig) *coldSetMeta {
	wins, firstStart := m.buildColdWindows(cfg)
	meta := &coldSetMeta{
		windows:    wins,
		firstStart: firstStart,
	}
	// Index only resident mocks currently in trees (in disk-backed keploy test
	// runs, trees hold only startup/pool + open test, never the 100k disk set).
	// Retain ONLY lightweight {name, recordedAt, key} — zero *models.Mock refs.
	staged := m.stagedOfKind(kind)
	if len(staged) == 0 {
		return meta
	}
	// Arm incremental byName indexing on the tier trees whenever resident
	// recordings are indexed for cold-cache reads so Load() resolves resident
	// entries in O(1) instead of scanning the tree on every call.
	m.enableTierNameIndexes()
	byKey := make(map[string][]coldResidentMeta)
	names := make(map[string]struct{}, len(staged))
	for _, mk := range staged {
		if isColdCacheExcludedMock(mk) {
			continue
		}
		keys := models.RequestKeys(mk)
		if len(keys) == 0 {
			continue
		}
		names[mk.Name] = struct{}{}
		seenK := make(map[string]struct{}, len(keys))
		for _, k := range keys {
			if k == "" {
				continue
			}
			if _, dup := seenK[k]; dup {
				continue
			}
			seenK[k] = struct{}{}
			byKey[k] = append(byKey[k], coldResidentMeta{
				name:       mk.Name,
				recordedAt: mk.Spec.ReqTimestampMock,
				key:        k,
			})
		}
	}
	meta.residentByKey = byKey
	meta.residentNames = names
	return meta
}

// findResidentMockByName resolves a single resident mock by (kind, name) on
// demand when Load() is called for a resident-only candidate, so the cold-cache
// index never retains *models.Mock pointers across calls.
func (m *MockManager) findResidentMockByName(kind models.Kind, name string) (*models.Mock, error) {
	if m == nil || m.closed.Load() || name == "" {
		return nil, nil
	}
	m.treesMu.RLock()
	trees := []*TreeDb{m.filtered, m.unfiltered, m.startup}
	m.treesMu.RUnlock()
	for _, t := range trees {
		if t == nil {
			continue
		}
		if mk, indexed := t.findByNameAndKind(name, kind); indexed {
			if mk != nil {
				return mk, nil
			}
			continue
		}
		var found *models.Mock
		t.rangeValues(func(v interface{}) bool {
			if mk, ok := v.(*models.Mock); ok && mk != nil && mk.Name == name && (kind == "" || mk.Kind == kind) {
				found = mk
				return false
			}
			return true
		})
		if found != nil {
			return found, nil
		}
	}
	return nil, nil
}

func (m *MockManager) logColdCacheReadErrorOnce(s *coldCacheShared, rev, startDropSeq uint64, kind models.Kind, key string, err error) {
	if m.logger == nil || err == nil {
		return
	}
	shouldLog := true
	if s != nil {
		s.mu.Lock()
		if !m.coldCacheWriteAllowedLocked(s, rev, startDropSeq) {
			shouldLog = false
		} else if s.errLoggedGen == rev && s.errLoggedKinds != nil && s.errLoggedKinds[kind] {
			shouldLog = false
		} else {
			if s.errLoggedGen != rev {
				s.errLoggedGen = rev
				s.errLoggedKinds = make(map[models.Kind]bool)
			}
			s.errLoggedKinds[kind] = true
		}
		s.mu.Unlock()
	}
	if shouldLog {
		m.logger.Warn("cold-cache read pool could not read recordings from disk; refusing cold-cache fallback for this set",
			zap.String("kind", string(kind)),
			zap.String("key", key),
			zap.Error(err))
	}
}

// coldCacheWriteAllowedLocked reports whether an in-flight build for (rev,
// startDropSeq) may still write into s. Caller holds s.mu.Lock().
func (m *MockManager) coldCacheWriteAllowedLocked(s *coldCacheShared, rev, startDropSeq uint64) bool {
	if m == nil || s == nil || m.closed.Load() || m.coldCache.shared.Load() != s {
		return false
	}
	if m.RecordedSetGen() != rev || s.dropSeq != startDropSeq || s.cacheGen > rev {
		return false
	}
	return true
}

func (m *MockManager) getOrBuildSetMeta(s *coldCacheShared, rev, startDropSeq uint64, canCache bool, kind models.Kind, cfg *coldCacheOwnersConfig) *coldSetMeta {
	if !canCache || s == nil {
		return m.buildSetMeta(kind, cfg)
	}
	s.mu.RLock()
	if s.cacheGen == rev && s.dropSeq == startDropSeq && s.setMetaByKind != nil {
		if meta, ok := s.setMetaByKind[kind]; ok {
			s.mu.RUnlock()
			return meta
		}
	}
	s.mu.RUnlock()

	sfKey := coldSFSetKey{
		coldSetKey: coldSetKey{gen: rev, kind: kind},
		dropSeq:    startDropSeq,
	}
	meta, _ := s.sfSet.Do(sfKey, func() (*coldSetMeta, error) {
		s.mu.RLock()
		if s.cacheGen == rev && s.dropSeq == startDropSeq && s.setMetaByKind != nil {
			if existing, ok := s.setMetaByKind[kind]; ok {
				s.mu.RUnlock()
				return existing, nil
			}
		}
		s.mu.RUnlock()

		built := m.buildSetMeta(kind, cfg)

		s.mu.Lock()
		if m.coldCacheWriteAllowedLocked(s, rev, startDropSeq) {
			s.indexBuilds.Add(1)
			if s.cacheGen != rev {
				s.cacheGen = rev
				s.setMetaByKind = make(map[models.Kind]*coldSetMeta)
				s.byKey = make(map[coldLookupKey]*coldKeyBucket)
				s.keyOrder = nil
				s.cachedEntries = 0
				s.cachedBytes = 0
				s.pivots = make(map[coldPivotKey]int)
			}
			if s.setMetaByKind == nil {
				s.setMetaByKind = make(map[models.Kind]*coldSetMeta)
			}
			s.setMetaByKind[kind] = built
		}
		s.mu.Unlock()
		return built, nil
	})
	return meta
}

type coldRankedCandidate struct {
	cand integrations.ColdCacheCandidate
	slot int
}

func compareColdRanked(a, b coldRankedCandidate) int {
	if c := cmp.Compare(a.slot, b.slot); c != 0 {
		return c
	}
	if c := a.cand.RecordedAt.Compare(b.cand.RecordedAt); c != 0 {
		return c
	}
	return cmp.Compare(a.cand.Name, b.cand.Name)
}

func (m *MockManager) buildKeyBucket(s *coldCacheShared, rev, startDropSeq uint64, processKey string, kind models.Kind, key string, cfg *coldCacheOwnersConfig, meta *coldSetMeta) (*coldKeyBucket, error) {
	var residentForKey []coldResidentMeta
	if meta != nil && len(meta.residentByKey) > 0 {
		residentForKey = meta.residentByKey[key]
	}
	var seen map[string]struct{}
	if len(residentForKey) > 0 {
		seen = make(map[string]struct{})
	}
	ranked := make([]coldRankedCandidate, 0, 32)
	procOwners := m.lookupColdProcessOwners()
	// Fail closed in multi-process sets: whenever any recording has a known
	// process owner, reject recordings owned by a different process (including
	// when processKey == "", which only admits unowned/common recordings).
	checkProcess := procOwners != nil && len(procOwners.knownKey) > 0

	addCandidate := func(name string, recordedAt time.Time, matchKey string, load func() (*models.Mock, error)) {
		if name == "" || load == nil {
			return
		}
		if seen != nil {
			if _, dup := seen[name]; dup {
				return
			}
		}
		if checkProcess {
			if ownerProc, has := procOwners.byMock[name]; has && ownerProc != "" && ownerProc != models.PoolKeyNone && ownerProc != processKey {
				return
			}
		}
		if seen != nil {
			seen[name] = struct{}{}
		}
		owner, slot := classifyColdCandidate(cfg, meta.windows, meta.firstStart, name, recordedAt)
		ranked = append(ranked, coldRankedCandidate{
			cand: integrations.ColdCacheCandidate{
				Name:       name,
				OwnerTest:  owner,
				RecordedAt: recordedAt,
				Key:        matchKey,
				Load:       load,
			},
			slot: slot,
		})
	}

	// 1. Primary path: key-indexed disk + resident metadata source (zero body decoding).
	if sp := m.coldCache.source.Load(); sp != nil && *sp != nil {
		err := (*sp)(kind, []string{key}, func(e agent.ColdCacheEntry) bool {
			if e.ColdExcluded || e.Name == "" || e.Load == nil {
				return true
			}
			addCandidate(e.Name, e.RecordedAt, e.Key, e.Load)
			return true
		})
		if err != nil {
			m.logColdCacheReadErrorOnce(s, rev, startDropSeq, kind, key, err)
			return nil, err
		}
	} else {
		// Fallback when only SetRecordingSource (DiskMocks.RangeKeys) was wired.
		m.exact.recorded.mu.Lock()
		recSrc := m.exact.recorded.src
		m.exact.recorded.mu.Unlock()
		if recSrc != nil {
			if seen == nil {
				seen = make(map[string]struct{})
			}
			var firstLoadErr error
			err := recSrc(kind, []string{key}, func(name string, load func() (*models.Mock, error)) bool {
				if name == "" || load == nil {
					return true
				}
				if _, dup := seen[name]; dup {
					return true
				}
				if checkProcess {
					if ownerProc, has := procOwners.byMock[name]; has && ownerProc != "" && ownerProc != models.PoolKeyNone && ownerProc != processKey {
						return true
					}
				}
				// RecordingSource does not supply metadata separately; decode this
				// single key-matched entry to read RecordedAt and exclusion flags,
				// without retaining the decoded body.
				mk, loadErr := load()
				if loadErr != nil {
					firstLoadErr = loadErr
					return false
				}
				if isColdCacheExcludedMock(mk) {
					return true
				}
				addCandidate(name, mk.Spec.ReqTimestampMock, key, load)
				return true
			})
			if err == nil && firstLoadErr != nil {
				err = firstLoadErr
			}
			if err != nil {
				m.logColdCacheReadErrorOnce(s, rev, startDropSeq, kind, key, err)
				return nil, err
			}
		}
	}

	// 2. Merge lightweight resident tree entries not already present from coldSource.
	for _, rm := range residentForKey {
		if _, dup := seen[rm.name]; dup {
			continue
		}
		rName := rm.name
		rKind := kind
		addCandidate(rName, rm.recordedAt, rm.key, func() (*models.Mock, error) {
			return m.findResidentMockByName(rKind, rName)
		})
	}

	slices.SortFunc(ranked, compareColdRanked)
	cands := make([]integrations.ColdCacheCandidate, len(ranked))
	slots := make([]int, len(ranked))
	for i, r := range ranked {
		r.cand.Index = i
		cands[i] = r.cand
		slots[i] = r.slot
	}
	return &coldKeyBucket{
		candidates: cands[:len(cands):len(cands)],
		slots:      slots[:len(slots):len(slots)],
		estBytes:   estColdBucketBytes(key, cands),
	}, nil
}

func estColdBucketBytes(key string, cands []integrations.ColdCacheCandidate) int64 {
	est := int64(len(key)) + 128 + int64(len(cands))*112
	for _, c := range cands {
		est += int64(len(c.Name)) + int64(len(c.Key))
	}
	return est
}

func (s *coldCacheShared) storeBucketLocked(lk coldLookupKey, b *coldKeyBucket) {
	if b == nil {
		return
	}
	if len(b.candidates) > maxColdCacheEntries || b.estBytes > maxColdCacheBytes {
		return
	}
	if s.byKey == nil {
		s.byKey = make(map[coldLookupKey]*coldKeyBucket)
	}
	if _, exists := s.byKey[lk]; exists {
		return
	}
	// Evict oldest buckets FIFO if needed so hot 30k-scale keys fit within
	// both entry and byte caps without ever exceeding either bound.
	for (len(s.byKey) >= maxColdCacheKeys ||
		s.cachedEntries+len(b.candidates) > maxColdCacheEntries ||
		s.cachedBytes+b.estBytes > maxColdCacheBytes) && len(s.keyOrder) > 0 {
		oldest := s.keyOrder[0]
		s.keyOrder = s.keyOrder[1:]
		if prev, ok := s.byKey[oldest]; ok {
			delete(s.byKey, oldest)
			s.cachedEntries -= len(prev.candidates)
			s.cachedBytes -= prev.estBytes
		}
	}
	if len(s.byKey) == 0 {
		s.keyOrder = nil
		s.cachedEntries = 0
		s.cachedBytes = 0
	}
	if len(s.byKey) < maxColdCacheKeys &&
		s.cachedEntries+len(b.candidates) <= maxColdCacheEntries &&
		s.cachedBytes+b.estBytes <= maxColdCacheBytes {
		s.byKey[lk] = b
		s.keyOrder = append(s.keyOrder, lk)
		s.cachedEntries += len(b.candidates)
		s.cachedBytes += b.estBytes
	}
}

func (m *MockManager) getOrBuildKeyBucket(s *coldCacheShared, rev, startDropSeq uint64, canCache bool, processKey string, kind models.Kind, key string, cfg *coldCacheOwnersConfig, meta *coldSetMeta) (*coldKeyBucket, error) {
	if !canCache || s == nil {
		return m.buildKeyBucket(s, rev, startDropSeq, processKey, kind, key, cfg, meta)
	}
	lk := coldLookupKey{gen: rev, processKey: processKey, kind: kind, key: key}
	s.mu.RLock()
	if s.cacheGen == rev && s.dropSeq == startDropSeq && s.byKey != nil {
		if b, ok := s.byKey[lk]; ok {
			s.mu.RUnlock()
			return b, nil
		}
	}
	s.mu.RUnlock()

	sfk := coldSFKey{coldLookupKey: lk, dropSeq: startDropSeq}
	return s.sfKey.Do(sfk, func() (*coldKeyBucket, error) {
		s.mu.RLock()
		if s.cacheGen == rev && s.dropSeq == startDropSeq && s.byKey != nil {
			if b, ok := s.byKey[lk]; ok {
				s.mu.RUnlock()
				return b, nil
			}
		}
		s.mu.RUnlock()

		b, err := m.buildKeyBucket(s, rev, startDropSeq, processKey, kind, key, cfg, meta)
		if err != nil {
			// Never cache an incomplete list on read error.
			return nil, err
		}
		s.mu.Lock()
		if m.coldCacheWriteAllowedLocked(s, rev, startDropSeq) && s.cacheGen == rev {
			s.storeBucketLocked(lk, b)
		}
		s.mu.Unlock()
		return b, nil
	})
}

func (m *MockManager) buildMultiKeyBucket(s *coldCacheShared, rev, startDropSeq uint64, canCache bool, processKey string, kind models.Kind, nonEmpty []string, multiKey string, cfg *coldCacheOwnersConfig, meta *coldSetMeta) (*coldKeyBucket, error) {
	seen := make(map[string]struct{})
	var merged []coldRankedCandidate
	for _, k := range nonEmpty {
		b, err := m.getOrBuildKeyBucket(s, rev, startDropSeq, canCache, processKey, kind, k, cfg, meta)
		if err != nil {
			return nil, err
		}
		for i, c := range b.candidates {
			if _, dup := seen[c.Name]; dup {
				continue
			}
			seen[c.Name] = struct{}{}
			merged = append(merged, coldRankedCandidate{cand: c, slot: b.slots[i]})
		}
	}
	slices.SortFunc(merged, compareColdRanked)
	cands := make([]integrations.ColdCacheCandidate, len(merged))
	slots := make([]int, len(merged))
	for i, r := range merged {
		r.cand.Index = i
		cands[i] = r.cand
		slots[i] = r.slot
	}
	return &coldKeyBucket{
		candidates: cands[:len(cands):len(cands)],
		slots:      slots[:len(slots):len(slots)],
		estBytes:   estColdBucketBytes(multiKey, cands),
	}, nil
}

func (m *MockManager) getOrBuildMultiKeyBucket(s *coldCacheShared, rev, startDropSeq uint64, canCache bool, processKey string, kind models.Kind, nonEmpty []string, multiKey string, cfg *coldCacheOwnersConfig, meta *coldSetMeta) (*coldKeyBucket, error) {
	if !canCache || s == nil {
		return m.buildMultiKeyBucket(s, rev, startDropSeq, canCache, processKey, kind, nonEmpty, multiKey, cfg, meta)
	}
	lk := coldLookupKey{gen: rev, processKey: processKey, kind: kind, key: multiKey, multi: true}
	s.mu.RLock()
	if s.cacheGen == rev && s.dropSeq == startDropSeq && s.byKey != nil {
		if b, ok := s.byKey[lk]; ok {
			s.mu.RUnlock()
			return b, nil
		}
	}
	s.mu.RUnlock()

	sfk := coldSFKey{coldLookupKey: lk, dropSeq: startDropSeq}
	return s.sfKey.Do(sfk, func() (*coldKeyBucket, error) {
		s.mu.RLock()
		if s.cacheGen == rev && s.dropSeq == startDropSeq && s.byKey != nil {
			if b, ok := s.byKey[lk]; ok {
				s.mu.RUnlock()
				return b, nil
			}
		}
		s.mu.RUnlock()

		b, err := m.buildMultiKeyBucket(s, rev, startDropSeq, canCache, processKey, kind, nonEmpty, multiKey, cfg, meta)
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		if m.coldCacheWriteAllowedLocked(s, rev, startDropSeq) && s.cacheGen == rev {
			s.storeBucketLocked(lk, b)
		}
		s.mu.Unlock()
		return b, nil
	})
}

func computeColdPivot(slots []int, cfg *coldCacheOwnersConfig, openTest string) int {
	n := len(slots)
	if n == 0 || openTest == "" || cfg == nil {
		return n
	}
	openSlot, ok := cfg.orderSlot[openTest]
	if !ok {
		return n
	}
	return sort.Search(n, func(i int) bool {
		return slots[i] >= openSlot
	})
}

func (m *MockManager) getOrComputePivot(s *coldCacheShared, rev, startDropSeq uint64, canCache bool, processKey string, kind models.Kind, key string, openTest string, slots []int, cfg *coldCacheOwnersConfig) int {
	if cfg != nil && cfg.firstRecordedFirst {
		return 0
	}
	if !canCache || s == nil || key == "" {
		return computeColdPivot(slots, cfg, openTest)
	}
	pk := coldPivotKey{gen: rev, processKey: processKey, kind: kind, key: key, openTest: openTest}
	s.mu.RLock()
	if s.cacheGen == rev && s.dropSeq == startDropSeq && s.pivots != nil {
		if p, ok := s.pivots[pk]; ok {
			s.mu.RUnlock()
			return p
		}
	}
	s.mu.RUnlock()

	p := computeColdPivot(slots, cfg, openTest)
	s.mu.Lock()
	if m.coldCacheWriteAllowedLocked(s, rev, startDropSeq) && s.cacheGen == rev {
		if s.pivots == nil {
			s.pivots = make(map[coldPivotKey]int)
		}
		if len(s.pivots) < maxColdPivotEntries {
			s.pivots[pk] = p
		}
	}
	s.mu.Unlock()
	return p
}

// resolveColdProcessKey resolves the active process key in one place from:
//  1. explicitKey (exactView.poolKey or starts.Registry.ColdCacheScope),
//  2. models.TestIDPath(openTest) matched against known process keys (exact or
//     longest directory prefix),
//  3. skipNames lookup in procOwners,
//  4. fallbackCursor (only when non-empty, != PoolKeyNone, and compatible with
//     openTest's path),
//  5. sole known process key for a bare openTest (no path) in a single-process set.
func resolveColdProcessKey(procOwners *coldProcessOwnersInfo, explicitKey, openTest string, skipNames map[string]struct{}, fallbackCursor string) string {
	if explicitKey != "" && explicitKey != models.PoolKeyNone {
		if procOwners != nil && len(procOwners.knownKey) > 0 {
			if k := matchColdProcessKey(procOwners.knownKey, explicitKey); k != "" {
				return k
			}
		}
		return explicitKey
	}
	path := ""
	if openTest != "" {
		path = models.TestIDPath(openTest)
		if path == models.PoolKeyNone {
			path = ""
		}
	}
	if path != "" && procOwners != nil && len(procOwners.knownKey) > 0 {
		if k := matchColdProcessKey(procOwners.knownKey, path); k != "" {
			return k
		}
	}
	if procOwners != nil && len(procOwners.byMock) > 0 && len(skipNames) > 0 {
		for name := range skipNames {
			if pk, ok := procOwners.byMock[name]; ok && pk != "" && pk != models.PoolKeyNone {
				return pk
			}
		}
	}
	if fallbackCursor != "" && fallbackCursor != models.PoolKeyNone {
		if coldCursorMatchesPath(fallbackCursor, path) {
			return fallbackCursor
		}
	}
	if openTest != "" && path == "" && procOwners != nil && len(procOwners.knownKey) == 1 {
		for k := range procOwners.knownKey {
			return k
		}
	}
	return ""
}

// ColdCacheReadPool implements integrations.ColdCacheReadPoolReader on
// MockManager.
func (m *MockManager) ColdCacheReadPool(kind models.Kind, keys []string) (integrations.ColdCacheSet, bool) {
	if m == nil || m.closed.Load() || len(keys) == 0 || integrations.IsColdCacheDisallowedKind(kind) {
		return integrations.ColdCacheSet{}, false
	}
	rev := m.RecordedSetGen()
	return m.coldCachePoolWithView(m.exactView(), kind, keys, rev, rev, "", "", nil, false)
}

func (m *MockManager) coldCachePoolWithView(v *exactView, kind models.Kind, keys []string, indexRev, returnRev uint64, overrideOpenTest, overrideProcessKey string, overrideSkip map[string]struct{}, hasOverride bool) (integrations.ColdCacheSet, bool) {
	if m == nil || m.closed.Load() || m.MockReplaySession() || len(keys) == 0 || integrations.IsColdCacheDisallowedKind(kind) {
		return integrations.ColdCacheSet{}, false
	}
	// Capture the shared cache handle and dropSeq BEFORE reading cfg or
	// processOwners. Writers store updated config/source snapshots before
	// calling s.dropIndex() (which acquires s.mu.Lock and bumps s.dropSeq), so
	// reading startDropSeq under s.mu.RLock first guarantees any mid-call
	// config/source/drop update either advances s.dropSeq past startDropSeq or
	// is already visible to the config/processOwners loads below.
	canCache := indexRev != 0 && integrations.KeptGeneration(indexRev)
	s := m.coldCache.shared.Load()
	var startDropSeq uint64
	if canCache && s != nil {
		startDropSeq = s.currentDropSeq()
		if m.closed.Load() || m.RecordedSetGen() != indexRev {
			return integrations.ColdCacheSet{}, false
		}
	}
	cfg := m.coldCache.cfg.Load()
	if cfg == nil || !cfg.ownersPresent {
		// Absent ExactServing.Owners fails closed.
		return integrations.ColdCacheSet{}, false
	}

	var openTest string
	var skipNames map[string]struct{}
	var allowNames map[string]struct{}
	var explicitProcessKey string
	var fallbackCursor string

	switch {
	case hasOverride:
		openTest = overrideOpenTest
		skipNames = overrideSkip
		explicitProcessKey = overrideProcessKey
		if _, inOrder := cfg.orderSlot[openTest]; !inOrder {
			if len(overrideSkip) == 0 {
				// Live mock replay for a test absent from the recorded test
				// order and owning no recordings must not borrow another
				// test's recording from cold-cache.
				return integrations.ColdCacheSet{}, false
			}
			resolved := false
			for name := range overrideSkip {
				if owner, _, ok := cfg.ownerOf(name); ok && owner != "" {
					openTest = owner
					resolved = true
					break
				}
			}
			if !resolved {
				return integrations.ColdCacheSet{}, false
			}
		}
	case v != nil:
		if v.test == "" {
			// Outside a test: OutsideTestPool applies, never ColdCacheReadPool.
			return integrations.ColdCacheSet{}, false
		}
		openTest = v.test
		skipNames, allowNames = v.coldNameSets()
		explicitProcessKey = v.poolKey
		if pk := m.exact.poolCursor.Load(); pk != nil {
			fallbackCursor = *pk
		}
	case m.exact.matching.Load():
		if !m.scopeIsOpen() {
			return integrations.ColdCacheSet{}, false
		}
		openTest, skipNames = m.scopeColdCacheIdentity(cfg)
		if _, inOrder := cfg.orderSlot[openTest]; !inOrder {
			if len(skipNames) == 0 {
				return integrations.ColdCacheSet{}, false
			}
			resolved := false
			for name := range skipNames {
				if owner, _, ok := cfg.ownerOf(name); ok && owner != "" {
					openTest = owner
					resolved = true
					break
				}
			}
			if !resolved {
				return integrations.ColdCacheSet{}, false
			}
		}
	default:
		return integrations.ColdCacheSet{}, false
	}

	processKey := resolveColdProcessKey(m.lookupColdProcessOwners(), explicitProcessKey, openTest, skipNames, fallbackCursor)
	meta := m.getOrBuildSetMeta(s, indexRev, startDropSeq, canCache, kind, cfg)

	// Deduplicate requested keys while preserving order.
	nonEmpty := make([]string, 0, len(keys))
	for _, k := range keys {
		if k != "" && !slices.Contains(nonEmpty, k) {
			nonEmpty = append(nonEmpty, k)
		}
	}
	if len(nonEmpty) == 0 {
		return integrations.ColdCacheSet{}, false
	}

	if len(nonEmpty) == 1 {
		b, err := m.getOrBuildKeyBucket(s, indexRev, startDropSeq, canCache, processKey, kind, nonEmpty[0], cfg, meta)
		if err != nil {
			return integrations.ColdCacheSet{}, false
		}
		// Scoped callers keep Pivot per call while reusing the process-keyed bucket.
		pivot := m.getOrComputePivot(s, indexRev, startDropSeq, canCache && !hasOverride, processKey, kind, nonEmpty[0], openTest, b.slots, cfg)
		if canCache && (m.closed.Load() || m.coldCache.shared.Load() != s || m.RecordedSetGen() != indexRev || (s != nil && s.currentDropSeq() != startDropSeq)) {
			return integrations.ColdCacheSet{}, false
		}
		return integrations.ColdCacheSet{
			Candidates:         b.candidates,
			Rev:                returnRev,
			OpenTest:           openTest,
			Pivot:              pivot,
			SkipNames:          skipNames,
			AllowNames:         allowNames,
			FirstRecordedFirst: cfg.firstRecordedFirst,
		}, true
	}

	// Multi-key lookup: share the merged deduplicated sorted bucket and pivot
	// across concurrent callers under singleflight + byte/entry budgets.
	multiKey := "\x00m\x00" + strings.Join(nonEmpty, "\x00")
	b, err := m.getOrBuildMultiKeyBucket(s, indexRev, startDropSeq, canCache, processKey, kind, nonEmpty, multiKey, cfg, meta)
	if err != nil {
		return integrations.ColdCacheSet{}, false
	}
	pivot := m.getOrComputePivot(s, indexRev, startDropSeq, canCache && !hasOverride, processKey, kind, multiKey, openTest, b.slots, cfg)
	if canCache && (m.closed.Load() || m.coldCache.shared.Load() != s || m.RecordedSetGen() != indexRev || (s != nil && s.currentDropSeq() != startDropSeq)) {
		return integrations.ColdCacheSet{}, false
	}
	return integrations.ColdCacheSet{
		Candidates:         b.candidates,
		Rev:                returnRev,
		OpenTest:           openTest,
		Pivot:              pivot,
		SkipNames:          skipNames,
		AllowNames:         allowNames,
		FirstRecordedFirst: cfg.firstRecordedFirst,
	}, true
}

// RecordColdCacheRead implements integrations.ColdCacheReadRecorder on
// MockManager. It adds mockName to the unbounded --remove-unused-mocks keep
// set without counting it as consumed, records per-test cross-test hits when
// another test's recording answered a call, and records at most one notice per
// (kind, callShape) up to maxColdCacheNotices.
func (m *MockManager) RecordColdCacheRead(kind models.Kind, callShape, ownerTest, mockName string) bool {
	if m == nil {
		return false
	}
	return m.recordColdCacheReadFor(m.exactView(), "", kind, callShape, ownerTest, mockName)
}

func (m *MockManager) resolveColdCacheServingTest(v *exactView, overrideOpenTest string) string {
	if overrideOpenTest != "" {
		return overrideOpenTest
	}
	if v != nil && v.test != "" {
		return v.test
	}
	if m.exact.matching.Load() && m.scopeIsOpen() {
		if cfg := m.coldCache.cfg.Load(); cfg != nil {
			if openTest, _ := m.scopeColdCacheIdentity(cfg); openTest != "" {
				return openTest
			}
		}
	}
	return ""
}

func (m *MockManager) recordColdCacheReadFor(v *exactView, overrideOpenTest string, kind models.Kind, callShape, ownerTest, mockName string) bool {
	if m == nil || m.closed.Load() || (callShape == "" && mockName == "") {
		return false
	}
	s := m.coldCache.shared.Load()
	if s == nil {
		return false
	}
	servingTest := m.resolveColdCacheServingTest(v, overrideOpenTest)
	s.statsMu.Lock()
	defer s.statsMu.Unlock()
	if mockName != "" {
		if s.servedNames == nil {
			s.servedNames = make(map[string]struct{})
		}
		s.servedNames[mockName] = struct{}{}
	}
	if servingTest != "" && ownerTest != "" && ownerTest != integrations.ColdCacheBetweenTests && ownerTest != servingTest {
		ck := coldCrossTestKey{
			servingTest: servingTest,
			kind:        kind,
			callShape:   callShape,
			ownerTest:   ownerTest,
			mockName:    mockName,
		}
		if _, dup := s.crossTestSeen[ck]; !dup && len(s.crossTest) < maxColdCacheCrossTest {
			if s.crossTestSeen == nil {
				s.crossTestSeen = make(map[coldCrossTestKey]struct{})
			}
			s.crossTestSeen[ck] = struct{}{}
			s.crossTest = append(s.crossTest, models.ColdCacheNotice{
				Kind:        kind,
				CallShape:   callShape,
				OwnerTest:   ownerTest,
				ServingTest: servingTest,
				MockName:    mockName,
				Message:     integrations.FormatColdCacheReadMessage(ownerTest),
			})
		}
	}
	if callShape == "" {
		return false
	}
	nk := coldNoticeKey{kind: kind, callShape: callShape}
	if _, dup := s.noticeSeen[nk]; dup {
		return false
	}
	if len(s.notices) >= maxColdCacheNotices {
		return false
	}
	if s.noticeSeen == nil {
		s.noticeSeen = make(map[coldNoticeKey]struct{})
	}
	s.noticeSeen[nk] = struct{}{}
	s.notices = append(s.notices, models.ColdCacheNotice{
		Kind:        kind,
		CallShape:   callShape,
		OwnerTest:   ownerTest,
		ServingTest: servingTest,
		MockName:    mockName,
		Message:     integrations.FormatColdCacheReadMessage(ownerTest),
	})
	return true
}

// ColdCacheCrossTestHits returns a snapshot of per-test cross-test cold-cache
// READ hits recorded in the current set.
func (m *MockManager) ColdCacheCrossTestHits() []models.ColdCacheNotice {
	if m == nil {
		return nil
	}
	s := m.coldCache.shared.Load()
	if s == nil {
		return nil
	}
	s.statsMu.Lock()
	defer s.statsMu.Unlock()
	if len(s.crossTest) == 0 {
		return nil
	}
	return append([]models.ColdCacheNotice(nil), s.crossTest...)
}

func (m *MockManager) recordColdCacheReadScoped(openTest string, kind models.Kind, callShape, ownerTest, mockName string) bool {
	if m == nil {
		return false
	}
	return m.recordColdCacheReadFor(m.exactView(), openTest, kind, callShape, ownerTest, mockName)
}

// ColdCacheStats returns a deterministic snapshot of all recording names that
// answered cold-cache READs in the current set (for --remove-unused-mocks) and
// the deduplicated notices for reporting.
func (m *MockManager) ColdCacheStats() ([]string, []models.ColdCacheNotice) {
	if m == nil {
		return nil, nil
	}
	s := m.coldCache.shared.Load()
	if s == nil {
		return nil, nil
	}
	s.statsMu.Lock()
	defer s.statsMu.Unlock()
	var served []string
	if len(s.servedNames) > 0 {
		served = make([]string, 0, len(s.servedNames))
		for name := range s.servedNames {
			served = append(served, name)
		}
		slices.Sort(served)
	}
	var notices []models.ColdCacheNotice
	if len(s.notices) > 0 {
		notices = append([]models.ColdCacheNotice(nil), s.notices...)
	}
	return served, notices
}

// coldCacheIndexBuilds returns how many set-level metadata builds have run on
// this manager's shared cold-cache store (diagnostics / tests).
func (m *MockManager) coldCacheIndexBuilds() int64 {
	if m == nil {
		return 0
	}
	if s := m.coldCache.shared.Load(); s != nil {
		return s.indexBuilds.Load()
	}
	return 0
}

// coldCacheCachedKeyCount returns how many key buckets are currently held in
// the shared cold-cache store (diagnostics / tests).
func (m *MockManager) coldCacheCachedKeyCount() int {
	if m == nil {
		return 0
	}
	s := m.coldCache.shared.Load()
	if s == nil {
		return 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.byKey)
}

// coldCacheCachedEntryCount returns how many candidate entries are currently
// held across cached buckets in the shared cold-cache store (diagnostics / tests).
func (m *MockManager) coldCacheCachedEntryCount() int {
	if m == nil {
		return 0
	}
	s := m.coldCache.shared.Load()
	if s == nil {
		return 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cachedEntries
}

// coldCacheCachedPivotCount returns how many pivot entries are currently held
// in the shared cold-cache store (diagnostics / tests).
func (m *MockManager) coldCacheCachedPivotCount() int {
	if m == nil {
		return 0
	}
	s := m.coldCache.shared.Load()
	if s == nil {
		return 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.pivots)
}

// ColdCacheReadPool on heldScope respects the held staging epoch and view.
// When the staging has moved, it returns (ColdCacheSet{}, false).
// When reading in an earlier view (elsewhere), Rev is non-kept so no shared
// index is read or written.
func (h *heldScope) ColdCacheReadPool(kind models.Kind, keys []string) (integrations.ColdCacheSet, bool) {
	if h == nil || h.MockManager == nil || h.moved() || len(keys) == 0 || integrations.IsColdCacheDisallowedKind(kind) {
		return integrations.ColdCacheSet{}, false
	}
	rev := h.MockManager.RecordedSetGen()
	if h.elsewhere() {
		rev = h.elsewhereGen()
	}
	set, ok := h.coldCachePoolWithView(h.readView(), kind, keys, rev, rev, "", "", nil, false)
	if !ok || h.moved() {
		return integrations.ColdCacheSet{}, false
	}
	return set, true
}

// coldCacheView resolves the exact test view for a heldScope cold-cache
// attribution: prefer the round's active readIn view, then the held test's
// heldIn view, falling back to the manager's current exactView.
func (h *heldScope) coldCacheView() *exactView {
	if h == nil {
		return nil
	}
	if h.g.readIn != nil {
		return h.g.readIn
	}
	if h.heldIn != nil {
		return h.heldIn
	}
	if h.MockManager != nil {
		return h.MockManager.exactView()
	}
	return nil
}

// RecordColdCacheRead on heldScope returns false immediately when the staging
// has moved so a late call never attaches a notice or keep-name to the next set.
func (h *heldScope) RecordColdCacheRead(kind models.Kind, callShape, ownerTest, mockName string) bool {
	if h == nil || h.MockManager == nil || h.moved() || h.g.moved != "" {
		return false
	}
	return h.MockManager.recordColdCacheReadFor(h.coldCacheView(), "", kind, callShape, ownerTest, mockName)
}

func (h *heldScope) recordColdCacheReadScoped(openTest string, kind models.Kind, callShape, ownerTest, mockName string) bool {
	if h == nil || h.MockManager == nil || h.moved() || h.g.moved != "" {
		return false
	}
	return h.MockManager.recordColdCacheReadFor(h.coldCacheView(), openTest, kind, callShape, ownerTest, mockName)
}

// ColdCacheReadPool on roundScope guards against lookups after the round moved.
func (s *roundScope) ColdCacheReadPool(kind models.Kind, keys []string) (integrations.ColdCacheSet, bool) {
	if s == nil || s.MockManager == nil || s.g.moved != "" || len(keys) == 0 || integrations.IsColdCacheDisallowedKind(kind) {
		return integrations.ColdCacheSet{}, false
	}
	set, ok := s.MockManager.ColdCacheReadPool(kind, keys)
	if !ok || s.g.moved != "" {
		return integrations.ColdCacheSet{}, false
	}
	return set, true
}

func (s *roundScope) coldCacheView() *exactView {
	if s == nil {
		return nil
	}
	if s.g.readIn != nil {
		return s.g.readIn
	}
	if s.MockManager != nil {
		return s.MockManager.exactView()
	}
	return nil
}

// RecordColdCacheRead on roundScope guards against recording after the round moved.
func (s *roundScope) RecordColdCacheRead(kind models.Kind, callShape, ownerTest, mockName string) bool {
	if s == nil || s.MockManager == nil || s.g.moved != "" {
		return false
	}
	return s.MockManager.recordColdCacheReadFor(s.coldCacheView(), "", kind, callShape, ownerTest, mockName)
}

func (s *roundScope) recordColdCacheReadScoped(openTest string, kind models.Kind, callShape, ownerTest, mockName string) bool {
	if s == nil || s.MockManager == nil || s.g.moved != "" {
		return false
	}
	return s.MockManager.recordColdCacheReadFor(s.coldCacheView(), openTest, kind, callShape, ownerTest, mockName)
}

var (
	_ scopedColdCacheRecorder = (*MockManager)(nil)
	_ scopedColdCacheRecorder = (*roundScope)(nil)
	_ scopedColdCacheRecorder = (*heldScope)(nil)
)

type scopedColdCacheReader interface {
	coldCachePoolScoped(kind models.Kind, keys []string, openTest, processKey string, skipNames map[string]struct{}) (integrations.ColdCacheSet, bool)
}

type scopedColdCacheRecorder interface {
	recordColdCacheReadScoped(openTest string, kind models.Kind, callShape, ownerTest, mockName string) bool
}

func (m *MockManager) coldCachePoolScoped(kind models.Kind, keys []string, openTest, processKey string, skipNames map[string]struct{}) (integrations.ColdCacheSet, bool) {
	// Reuse the manager's RecordedSetGen for the store's own set metadata and
	// process-keyed buckets while handing the parser Rev=0; Pivot and SkipNames
	// stay per call.
	return m.coldCachePoolWithView(nil, kind, keys, m.RecordedSetGen(), 0, openTest, processKey, skipNames, true)
}

func (s *roundScope) coldCachePoolScoped(kind models.Kind, keys []string, openTest, processKey string, skipNames map[string]struct{}) (integrations.ColdCacheSet, bool) {
	if s == nil || s.MockManager == nil || s.g.moved != "" {
		return integrations.ColdCacheSet{}, false
	}
	set, ok := s.MockManager.coldCachePoolScoped(kind, keys, openTest, processKey, skipNames)
	if !ok || s.g.moved != "" {
		return integrations.ColdCacheSet{}, false
	}
	return set, true
}

func (h *heldScope) coldCachePoolScoped(kind models.Kind, keys []string, openTest, processKey string, skipNames map[string]struct{}) (integrations.ColdCacheSet, bool) {
	if h == nil || h.MockManager == nil || h.moved() {
		return integrations.ColdCacheSet{}, false
	}
	indexRev := h.MockManager.RecordedSetGen()
	if h.elsewhere() {
		indexRev = h.elsewhereGen()
	}
	set, ok := h.coldCachePoolWithView(nil, kind, keys, indexRev, 0, openTest, processKey, skipNames, true)
	if !ok || h.moved() {
		return integrations.ColdCacheSet{}, false
	}
	return set, true
}

var (
	_ integrations.ColdCacheReadPoolReader = (*MockManager)(nil)
	_ integrations.ColdCacheReadRecorder   = (*MockManager)(nil)
	_ integrations.ColdCacheReadPoolReader = (*roundScope)(nil)
	_ integrations.ColdCacheReadRecorder   = (*roundScope)(nil)
	_ integrations.ColdCacheReadPoolReader = (*heldScope)(nil)
	_ integrations.ColdCacheReadRecorder   = (*heldScope)(nil)
)
