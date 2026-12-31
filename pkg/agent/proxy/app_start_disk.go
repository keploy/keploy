package proxy

import (
	"cmp"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

// appStartDiskMeta is the lightweight metadata remembered on outsideState when
// MockManager's own disk rangers decode a non-LifetimePerTest recording outside
// any lock. It retains zero payload pointers.
type appStartDiskMeta struct {
	kind      models.Kind
	reqTsNano int64
	resTsNano int64
	lifetime  models.Lifetime
}

func (st *outsideState) noteDiskVerified(mk *models.Mock) {
	if st == nil || mk == nil || mk.Name == "" || mk.Kind == "" || mk.TestModeInfo.Lifetime == models.LifetimePerTest {
		return
	}
	st.verifiedDisk.Store(mk.Name, appStartDiskMeta{
		kind:      mk.Kind,
		reqTsNano: mk.Spec.ReqTimestampMock.UnixNano(),
		resTsNano: mk.Spec.ResTimestampMock.UnixNano(),
		lifetime:  mk.TestModeInfo.Lifetime,
	})
}

func (st *outsideState) matchDiskVerified(mk *models.Mock) bool {
	if st == nil || mk == nil || mk.Name == "" || mk.Kind == "" || mk.TestModeInfo.Lifetime == models.LifetimePerTest {
		return false
	}
	v, ok := st.verifiedDisk.Load(mk.Name)
	if !ok {
		return false
	}
	meta, ok := v.(appStartDiskMeta)
	if !ok {
		return false
	}
	return meta.kind == mk.Kind &&
		meta.lifetime != models.LifetimePerTest &&
		meta.reqTsNano == mk.Spec.ReqTimestampMock.UnixNano() &&
		meta.resTsNano == mk.Spec.ResTimestampMock.UnixNano()
}

func (m *MockManager) noteAppStartDiskVerified(mk *models.Mock) {
	if m == nil || mk == nil || mk.Name == "" || mk.TestModeInfo.Lifetime == models.LifetimePerTest {
		return
	}
	v := m.exactView()
	if v == nil || !v.atAppStart {
		return
	}
	if st := m.outsideNow(); st != nil {
		st.noteDiskVerified(mk)
	}
}

// appStartResidentKindIndex indexes a kind's resident staged recordings once
// per (stagingEpoch, recordedSetGen) so repeated RangeRecordedSetByKeys calls
// do O(1) key lookups instead of re-computing models.RequestKeys over every
// resident recording on every call. Single-recording keys live in a flat map
// without per-key slice allocations; only multi-recording keys spill to multi.
type appStartResidentKindIndex struct {
	single  map[string]*models.Mock
	multi   map[string][]*models.Mock
	keyless []*models.Mock
}

type appStartResidentCache struct {
	mu     sync.Mutex
	epoch  uint64
	setGen uint64
	byKind map[models.Kind]*appStartResidentKindIndex
}

const (
	maxAppStartDiskKeyCacheEntries = 256
	maxAppStartDiskKeySliceLen     = 4096
)

type appStartDiskKeyCacheKey struct {
	kind            models.Kind
	keys            [4]string
	keyCount        uint8
	wantKeyless     bool
	hasCutoff       bool
	kindOffHeap     bool
	startCutoffSec  int64
	startCutoffNSec int32
	rulesGen        uint64
	reusableViewID  uint64
}

type appStartDiskKeyEntry struct {
	name    string
	resLoad func() (*models.Mock, error)
	load    func() (*models.Mock, error)
}

type appStartDiskKeyCache struct {
	mu          sync.RWMutex
	epoch       uint64
	setGen      uint64
	admittedGen uint64
	entries     map[appStartDiskKeyCacheKey][]appStartDiskKeyEntry
	overflow    map[appStartDiskKeyCacheKey]struct{}
	probing     map[appStartDiskKeyCacheKey]chan struct{}
}

// appStartDiskKeyCacheHits counts O(1) cached RangeAppStartByKeys hits for
// unit tests and benchmarks.
var appStartDiskKeyCacheHits atomic.Uint64

func (m *MockManager) lookupOrClaimAppStartDiskKeyCache(epoch, setGen, admittedGen uint64, key appStartDiskKeyCacheKey) ([]appStartDiskKeyEntry, bool, *appStartDiskKeyCache, chan struct{}) {
	for {
		m.exact.recorded.mu.Lock()
		cache := m.exact.recorded.diskKeyCache
		if cache != nil && cache.epoch == epoch && cache.setGen == setGen && cache.admittedGen == admittedGen {
			m.exact.recorded.mu.Unlock()
			cache.mu.RLock()
			if entries, ok := cache.entries[key]; ok {
				cache.mu.RUnlock()
				return entries, true, nil, nil
			}
			if _, overflowed := cache.overflow[key]; overflowed {
				cache.mu.RUnlock()
				return nil, false, nil, nil
			}
			if waitCh := cache.probing[key]; waitCh != nil {
				cache.mu.RUnlock()
				<-waitCh
				continue
			}
			cache.mu.RUnlock()
		} else {
			cache = &appStartDiskKeyCache{
				epoch:       epoch,
				setGen:      setGen,
				admittedGen: admittedGen,
				entries:     make(map[appStartDiskKeyCacheKey][]appStartDiskKeyEntry, 16),
				overflow:    make(map[appStartDiskKeyCacheKey]struct{}, 4),
				probing:     make(map[appStartDiskKeyCacheKey]chan struct{}, 4),
			}
			m.exact.recorded.diskKeyCache = cache
			m.exact.recorded.mu.Unlock()
		}

		cache.mu.Lock()
		if entries, ok := cache.entries[key]; ok {
			cache.mu.Unlock()
			return entries, true, nil, nil
		}
		if _, overflowed := cache.overflow[key]; overflowed {
			cache.mu.Unlock()
			return nil, false, nil, nil
		}
		if waitCh := cache.probing[key]; waitCh != nil {
			cache.mu.Unlock()
			<-waitCh
			continue
		}
		if len(cache.probing) >= maxAppStartDiskKeyCacheEntries {
			cache.mu.Unlock()
			return nil, false, nil, nil
		}
		if cache.probing == nil {
			cache.probing = make(map[appStartDiskKeyCacheKey]chan struct{}, 4)
		}
		ownCh := make(chan struct{})
		cache.probing[key] = ownCh
		cache.mu.Unlock()
		return nil, false, cache, ownCh
	}
}

func releaseAppStartDiskKeyProbe(cache *appStartDiskKeyCache, key appStartDiskKeyCacheKey, ownCh chan struct{}) {
	if cache == nil || ownCh == nil {
		return
	}
	cache.mu.Lock()
	if cache.probing[key] == ownCh {
		delete(cache.probing, key)
		cache.mu.Unlock()
		close(ownCh)
		return
	}
	cache.mu.Unlock()
}

func (m *MockManager) markAppStartDiskKeyOverflow(epoch, setGen, admittedGen uint64, key appStartDiskKeyCacheKey) {
	m.exact.recorded.mu.Lock()
	cache := m.exact.recorded.diskKeyCache
	if cache == nil || cache.epoch != epoch || cache.setGen != setGen || cache.admittedGen != admittedGen {
		cache = &appStartDiskKeyCache{
			epoch:       epoch,
			setGen:      setGen,
			admittedGen: admittedGen,
			entries:     make(map[appStartDiskKeyCacheKey][]appStartDiskKeyEntry, 16),
			overflow:    make(map[appStartDiskKeyCacheKey]struct{}, 4),
		}
		m.exact.recorded.diskKeyCache = cache
	}
	m.exact.recorded.mu.Unlock()

	cache.mu.Lock()
	if cache.overflow == nil {
		cache.overflow = make(map[appStartDiskKeyCacheKey]struct{}, 4)
	} else if len(cache.overflow) >= maxAppStartDiskKeyCacheEntries {
		clear(cache.overflow)
	}
	cache.overflow[key] = struct{}{}
	cache.mu.Unlock()
}

func (m *MockManager) storeAppStartDiskKeyCache(epoch, setGen, admittedGen uint64, key appStartDiskKeyCacheKey, entries []appStartDiskKeyEntry) {
	if len(entries) > maxAppStartDiskKeySliceLen {
		return
	}
	m.exact.recorded.mu.Lock()
	cache := m.exact.recorded.diskKeyCache
	if cache == nil || cache.epoch != epoch || cache.setGen != setGen || cache.admittedGen != admittedGen {
		cache = &appStartDiskKeyCache{
			epoch:       epoch,
			setGen:      setGen,
			admittedGen: admittedGen,
			entries:     make(map[appStartDiskKeyCacheKey][]appStartDiskKeyEntry, 16),
		}
		m.exact.recorded.diskKeyCache = cache
	}
	m.exact.recorded.mu.Unlock()

	cache.mu.Lock()
	if len(cache.entries) >= maxAppStartDiskKeyCacheEntries {
		clear(cache.entries)
	}
	cache.entries[key] = entries
	cache.mu.Unlock()
}

func (m *MockManager) lookupCachedResidentIndex(kind models.Kind, epoch, setGen uint64) *appStartResidentKindIndex {
	m.exact.recorded.mu.Lock()
	cache := m.exact.recorded.resIdx
	m.exact.recorded.mu.Unlock()
	if cache == nil || cache.epoch != epoch || cache.setGen != setGen {
		return nil
	}
	cache.mu.Lock()
	idx := cache.byKind[kind]
	cache.mu.Unlock()
	return idx
}

func (m *MockManager) residentIndexForKind(kind models.Kind, epoch, setGen uint64, staged []*models.Mock) *appStartResidentKindIndex {
	m.exact.recorded.mu.Lock()
	cache := m.exact.recorded.resIdx
	if cache == nil || cache.epoch != epoch || cache.setGen != setGen {
		cache = &appStartResidentCache{
			epoch:  epoch,
			setGen: setGen,
			byKind: make(map[models.Kind]*appStartResidentKindIndex, 4),
		}
		m.exact.recorded.resIdx = cache
	}
	m.exact.recorded.mu.Unlock()

	cache.mu.Lock()
	defer cache.mu.Unlock()
	if idx := cache.byKind[kind]; idx != nil {
		return idx
	}
	idx := buildAppStartResidentKindIndex(staged)
	cache.byKind[kind] = idx
	return idx
}

func buildAppStartResidentKindIndex(mocks []*models.Mock) *appStartResidentKindIndex {
	idx := &appStartResidentKindIndex{
		single: make(map[string]*models.Mock, len(mocks)),
	}
	seenName := make(map[string]struct{}, len(mocks))
	for _, mk := range mocks {
		if mk == nil || mk.Name == "" {
			continue
		}
		if _, dup := seenName[mk.Name]; dup {
			continue
		}
		seenName[mk.Name] = struct{}{}
		ks := models.RequestKeys(mk)
		hasKey := false
		var seenLarge map[string]struct{}
		if len(ks) > 4 {
			seenLarge = make(map[string]struct{}, len(ks))
		}
		for i, k := range ks {
			if k == "" {
				continue
			}
			hasKey = true
			if seenLarge != nil {
				if _, dup := seenLarge[k]; dup {
					continue
				}
				seenLarge[k] = struct{}{}
			} else {
				dup := false
				for j := 0; j < i; j++ {
					if ks[j] == k {
						dup = true
						break
					}
				}
				if dup {
					continue
				}
			}
			if idx.multi != nil {
				if b, isMulti := idx.multi[k]; isMulti {
					idx.multi[k] = append(b, mk)
					continue
				}
			}
			if first, exists := idx.single[k]; exists {
				if idx.multi == nil {
					idx.multi = make(map[string][]*models.Mock)
				}
				delete(idx.single, k)
				idx.multi[k] = []*models.Mock{first, mk}
			} else {
				idx.single[k] = mk
			}
		}
		if !hasKey {
			idx.keyless = append(idx.keyless, mk)
		}
	}
	return idx
}

// ownedKeyIndex returns the per-view key index for kind, built at most once
// per exactView. Only consulted when !allOnDisk so own recordings that live
// neither on disk nor in agent memory resolve in O(1) without scanning v.owned
// on every call.
func (v *exactView) ownedKeyIndex(kind models.Kind) *appStartResidentKindIndex {
	if v == nil || len(v.owned) == 0 {
		return nil
	}
	v.ownedKeyOnce.Do(func() {
		byKind := make(map[models.Kind][]*models.Mock)
		for _, mk := range v.owned {
			if mk != nil && mk.Name != "" && models.HasRequestKeys(mk.Kind) {
				byKind[mk.Kind] = append(byKind[mk.Kind], mk)
			}
		}
		if len(byKind) == 0 {
			return
		}
		idx := make(map[models.Kind]*appStartResidentKindIndex, len(byKind))
		for k, mocks := range byKind {
			idx[k] = buildAppStartResidentKindIndex(mocks)
		}
		v.ownedKeyByKind = idx
	})
	if v.ownedKeyByKind == nil {
		return nil
	}
	return v.ownedKeyByKind[kind]
}

func appendMatchingFromResidentIndex(idx *appStartResidentKindIndex, cleanKeys []string, wantKeyless bool, add func(*models.Mock)) {
	if idx == nil {
		return
	}
	for _, k := range cleanKeys {
		if idx.multi != nil {
			if list, ok := idx.multi[k]; ok {
				for _, mk := range list {
					add(mk)
				}
				continue
			}
		}
		if mk := idx.single[k]; mk != nil {
			add(mk)
		}
	}
	if wantKeyless && len(idx.keyless) > 0 {
		for _, mk := range idx.keyless {
			add(mk)
		}
	}
}

func appStartMockOrderCmp(a, b *models.Mock) int {
	if a == nil || b == nil {
		if a == b {
			return 0
		}
		if a != nil {
			return -1
		}
		return 1
	}
	ta, tb := a.Spec.ReqTimestampMock, b.Spec.ReqTimestampMock
	if !ta.Equal(tb) {
		if ta.Before(tb) {
			return -1
		}
		return 1
	}
	if c := cmp.Compare(a.TestModeInfo.SortOrder, b.TestModeInfo.SortOrder); c != 0 {
		return c
	}
	return cmp.Compare(a.Name, b.Name)
}

// cleanAppStartKeys deduplicates keys and separates KeylessRequestKey.
func cleanAppStartKeys(keys []string) (cleanKeys []string, wantKeyless bool) {
	seenReqKey := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		if k == "" {
			continue
		}
		if k == integrations.KeylessRequestKey {
			wantKeyless = true
			continue
		}
		if _, dup := seenReqKey[k]; dup {
			continue
		}
		seenReqKey[k] = struct{}{}
		cleanKeys = append(cleanKeys, k)
	}
	return cleanKeys, wantKeyless
}

// lookupLiveMockByName resolves a live copy of (name, kind) from the open
// test's view, outsideState's staged map (only when its epoch matches), or the
// manager's trees via their O(1) byName index without decoding from disk.
func (m *MockManager) lookupLiveMockByName(v *exactView, st *outsideState, epoch uint64, kind models.Kind, name string) *models.Mock {
	if name == "" {
		return nil
	}
	if v != nil && v.index != nil {
		if pos, ok := v.index[name]; ok && pos >= 0 && pos < len(v.owned) {
			if mk := v.owned[pos]; mk != nil && mk.Kind == kind {
				return mk
			}
		}
	}
	if st != nil && st.epoch == epoch {
		if res := st.lookupStaged(name); res != nil && res.Kind == kind {
			return res
		}
	}
	for _, tr := range []*TreeDb{m.filteredTree(), m.unfilteredTree(), m.startupTree()} {
		if mk, indexed := tr.findByNameAndKind(name, kind); indexed && mk != nil {
			return mk
		}
	}
	return nil
}

// RangeRecordedSetByKeys implements integrations.RecordedSetKeyRanger on
// MockManager: visits EVERY recording of kind in the staged set matching any
// of keys (models.RequestKeys) across the complete keyed source (both per-test
// and session/unfiltered on-disk stores plus any agent-memory-only recordings)
// and live views/trees, deduplicated by name.
//
// Unlike RangeAppStartByKeys, RangeRecordedSetByKeys NEVER skips non-resident
// per-test recordings (it ignores stagedDisk and always reads the complete
// staged source). If no complete keyed source is installed, or if staging
// epoch / recorded-set generation drifts during the walk, it returns
// usedIndex=false so callers never treat an incomplete walk as complete.
func (m *MockManager) RangeRecordedSetByKeys(self integrations.MockMemDb, kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(m) {
		return false, nil
	}
	return m.rangeRecordedSetByKeys(kind, keys, visit)
}

func (m *MockManager) rangeRecordedSetByKeys(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	return m.rangeRecordedSetByKeysIn(m.activeReadView(), kind, keys, visit)
}

func (m *MockManager) rangeRecordedSetByKeysIn(v *exactView, kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	var skipped atomic.Bool
	sourceOK, err := m.rangeRecordedSetByKeysTracked(v, kind, keys, visit, true, &skipped)
	return sourceOK && !skipped.Load(), err
}

// RangeAllRecordedSetByKeys implements integrations.AllRecordedSetKeyRanger on
// MockManager: enumerates EVERY recording of kind in the staged set matching
// keys without hiding later-pause recordings at app start (for set-wide
// knowledge queries such as DB existence checks and login proofs).
func (m *MockManager) RangeAllRecordedSetByKeys(self integrations.MockMemDb, kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(m) {
		return false, nil
	}
	var skipped atomic.Bool
	return m.rangeRecordedSetByKeysTracked(m.activeReadView(), kind, keys, visit, false, &skipped)
}

// RangeAllRecordedSetByKeysFilteredRequestsOnly implements
// integrations.AllRecordedSetKeyFilteredRequestsOnlyRanger on MockManager:
// enumerates recordings of kind in the complete staged set matching keys
// (requests-only, hiding nothing at app start), evaluating skipMeta against
// compact in-memory metadata BEFORE any disk read or gob decode. Falls back
// to RangeAllRecordedSetByKeys when no filtered keyed source is staged.
func (m *MockManager) RangeAllRecordedSetByKeysFilteredRequestsOnly(self integrations.MockMemDb, kind models.Kind, keys []string, skipMeta func(integrations.RecordedSetEntryMeta) bool, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(m) {
		return false, nil
	}
	return m.rangeAllRecordedSetByKeysFilteredRequestsOnly(m.activeReadView(), kind, keys, skipMeta, visit)
}

func (m *MockManager) rangeAllRecordedSetByKeysFilteredRequestsOnly(v *exactView, kind models.Kind, keys []string, skipMeta func(integrations.RecordedSetEntryMeta) bool, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if m == nil || m.closed.Load() || len(keys) == 0 || !models.HasRequestKeys(kind) || !diskListsKind(kind) {
		return false, nil
	}
	cleanKeys, wantKeyless := cleanAppStartKeys(keys)
	if len(cleanKeys) == 0 && !wantKeyless {
		return false, nil
	}

	m.swapMu.RLock()
	m.exact.recorded.mu.Lock()
	fsrc := m.exact.recorded.stagedByKeysFilteredReqOnly
	allOnDisk := m.exact.recorded.stagedAllOnDisk
	m.exact.recorded.mu.Unlock()
	epoch := m.stagingEpoch.Load()
	setGen := m.recordedSetGen.Load()
	st := m.outsideNow()
	if v == nil {
		v = m.exact.view.Load()
	}
	var resIdx *appStartResidentKindIndex
	var staged []*models.Mock
	if fsrc != nil && !allOnDisk {
		resIdx = m.lookupCachedResidentIndex(kind, epoch, setGen)
		if resIdx == nil {
			staged = m.stagedOfKind(kind)
		}
	}
	m.swapMu.RUnlock()
	if fsrc == nil {
		var skipped atomic.Bool
		return m.rangeRecordedSetByKeysTracked(v, kind, keys, visit, false, &skipped)
	}
	if m.closed.Load() || m.stagingEpoch.Load() != epoch || m.recordedSetGen.Load() != setGen {
		return false, nil
	}

	var residentMatching []*models.Mock
	var residentByName map[string]*models.Mock
	addResidentOne := func(mk *models.Mock) {
		if mk == nil || mk.Name == "" || mk.Kind != kind {
			return
		}
		if residentByName == nil {
			residentByName = make(map[string]*models.Mock, 4)
		}
		if _, dup := residentByName[mk.Name]; dup {
			return
		}
		residentByName[mk.Name] = mk
		residentMatching = append(residentMatching, mk)
	}
	if !allOnDisk {
		if v != nil && len(v.owned) > 0 {
			appendMatchingFromResidentIndex(v.ownedKeyIndex(kind), cleanKeys, wantKeyless, addResidentOne)
		}
		if resIdx == nil {
			resIdx = m.residentIndexForKind(kind, epoch, setGen, staged)
		}
		appendMatchingFromResidentIndex(resIdx, cleanKeys, wantKeyless, addResidentOne)
	}
	if len(residentMatching) > 1 {
		slices.SortFunc(residentMatching, appStartMockOrderCmp)
	}

	skipMock := func(mk *models.Mock) bool {
		if skipMeta == nil || mk == nil {
			return false
		}
		var reqTsNano int64
		if !mk.Spec.ReqTimestampMock.IsZero() {
			reqTsNano = mk.Spec.ReqTimestampMock.UnixNano()
		}
		bgScope := mk.Spec.Metadata["scope"] == "startup" || mk.Spec.Metadata["scope"] == "worker"
		return skipMeta(integrations.RecordedSetEntryMeta{
			Name:      mk.Name,
			ReqTsNano: reqTsNano,
			BgScope:   bgScope,
		})
	}
	var diskSkipMeta func(OffHeapEntryMeta) bool
	if skipMeta != nil {
		diskSkipMeta = func(meta OffHeapEntryMeta) bool {
			return skipMeta(integrations.RecordedSetEntryMeta{
				Name:      meta.Name,
				ReqTsNano: meta.ReqTsNano,
				BgScope:   meta.BgScope,
			})
		}
	}

	var seen map[string]struct{}
	stopped := false
	err := fsrc(kind, keys, diskSkipMeta, func(name string, _ int64, load func() (*models.Mock, error)) bool {
		if name != "" {
			if seen == nil {
				seen = make(map[string]struct{}, 8)
			}
			if _, dup := seen[name]; dup {
				return true
			}
			seen[name] = struct{}{}
			if res := residentByName[name]; res != nil {
				if skipMock(res) {
					return true
				}
				cur := res
				if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
					stopped = true
					return false
				}
				return true
			}
			if live := m.lookupLiveMockByName(v, st, epoch, kind, name); live != nil {
				if skipMock(live) {
					return true
				}
				cur := live
				if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
					stopped = true
					return false
				}
				return true
			}
		}
		if !visit(name, load) {
			stopped = true
			return false
		}
		return true
	})
	if err != nil {
		return false, err
	}
	if !stopped {
		for _, mk := range residentMatching {
			if seen != nil {
				if _, dup := seen[mk.Name]; dup {
					continue
				}
			}
			if skipMock(mk) {
				continue
			}
			if seen == nil {
				seen = make(map[string]struct{}, len(residentMatching))
			}
			seen[mk.Name] = struct{}{}
			cur := mk
			if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
				break
			}
		}
	}
	if m.closed.Load() || m.stagingEpoch.Load() != epoch || m.recordedSetGen.Load() != setGen {
		return false, nil
	}
	return true, nil
}

func (m *MockManager) rangeRecordedSetByKeysTracked(v *exactView, kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool, hideAtAppStart bool, skipped *atomic.Bool) (bool, error) {
	if m == nil || m.closed.Load() || len(keys) == 0 || !models.HasRequestKeys(kind) || !diskListsKind(kind) {
		return false, nil
	}
	cleanKeys, wantKeyless := cleanAppStartKeys(keys)
	if len(cleanKeys) == 0 && !wantKeyless {
		return false, nil
	}

	m.swapMu.RLock()
	m.exact.recorded.mu.Lock()
	src := m.exact.recorded.staged
	allOnDisk := m.exact.recorded.stagedAllOnDisk
	m.exact.recorded.mu.Unlock()
	epoch := m.stagingEpoch.Load()
	setGen := m.recordedSetGen.Load()
	st := m.outsideNow()
	if v == nil {
		v = m.exact.view.Load()
	}
	var resIdx *appStartResidentKindIndex
	var staged []*models.Mock
	if src != nil && !allOnDisk {
		resIdx = m.lookupCachedResidentIndex(kind, epoch, setGen)
		if resIdx == nil {
			staged = m.stagedOfKind(kind)
		}
	}
	m.swapMu.RUnlock()
	if src == nil {
		return false, nil
	}
	if m.closed.Load() || m.stagingEpoch.Load() != epoch || m.recordedSetGen.Load() != setGen {
		return false, nil
	}

	var residentMatching []*models.Mock
	var residentByName map[string]*models.Mock
	addResidentOne := func(mk *models.Mock) {
		if mk == nil || mk.Name == "" || mk.Kind != kind {
			return
		}
		if residentByName == nil {
			residentByName = make(map[string]*models.Mock, 4)
		}
		if _, dup := residentByName[mk.Name]; dup {
			return
		}
		residentByName[mk.Name] = mk
		residentMatching = append(residentMatching, mk)
	}
	if !allOnDisk {
		if v != nil && len(v.owned) > 0 {
			appendMatchingFromResidentIndex(v.ownedKeyIndex(kind), cleanKeys, wantKeyless, addResidentOne)
		}
		if resIdx == nil {
			resIdx = m.residentIndexForKind(kind, epoch, setGen, staged)
		}
		appendMatchingFromResidentIndex(resIdx, cleanKeys, wantKeyless, addResidentOne)
	}
	if len(residentMatching) > 1 {
		slices.SortFunc(residentMatching, appStartMockOrderCmp)
	}

	atAppStart := hideAtAppStart && v != nil && v.atAppStart
	skipAtAppStart := func(mk *models.Mock) bool {
		return atAppStart && mk != nil && !v.isReusableWorkerMock(mk) && v.isLaterPauseAtAppStart(mk)
	}
	var seen map[string]struct{}
	stopped := false
	err := src(kind, keys, func(name string, load func() (*models.Mock, error)) bool {
		if name != "" {
			if seen == nil {
				seen = make(map[string]struct{}, 8)
			}
			if _, dup := seen[name]; dup {
				return true
			}
			seen[name] = struct{}{}
			if res := residentByName[name]; res != nil {
				if skipAtAppStart(res) {
					skipped.Store(true)
					return true
				}
				cur := res
				if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
					stopped = true
					return false
				}
				return true
			}
			if live := m.lookupLiveMockByName(v, st, epoch, kind, name); live != nil {
				if skipAtAppStart(live) {
					skipped.Store(true)
					return true
				}
				cur := live
				if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
					stopped = true
					return false
				}
				return true
			}
		}
		wrappedLoad := load
		if atAppStart {
			wrappedLoad = func() (*models.Mock, error) {
				mk, lerr := load()
				if lerr == nil && mk != nil {
					if skipAtAppStart(mk) {
						skipped.Store(true)
						return nil, nil
					}
					m.noteAppStartDiskVerified(mk)
				}
				return mk, lerr
			}
		}
		if !visit(name, wrappedLoad) {
			stopped = true
			return false
		}
		return true
	})
	if err != nil {
		return false, err
	}
	if !stopped {
		for _, mk := range residentMatching {
			if seen != nil {
				if _, dup := seen[mk.Name]; dup {
					continue
				}
			}
			if skipAtAppStart(mk) {
				skipped.Store(true)
				continue
			}
			if seen == nil {
				seen = make(map[string]struct{}, len(residentMatching))
			}
			seen[mk.Name] = struct{}{}
			cur := mk
			if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
				break
			}
		}
	}
	if m.closed.Load() || m.stagingEpoch.Load() != epoch || m.recordedSetGen.Load() != setGen {
		return false, nil
	}
	return true, nil
}

// RangeAppStartByKeys implements integrations.AppStartKeyRanger on
// MockManager: app-start-only keyed lookup used exclusively by
// FindExactAppStartDiskMock before the first test. Uses stagedDisk (when
// installed) so large resident between-tests sets resolve matching keys in
// O(1) via outsideState.lookupStaged with zero disk decodes of non-resident
// per-test entries, zero stagedOfKind scans, and zero residentIndexForKind
// builds. Returns usedIndex=false if not at app start, if outsideState is nil
// or stale on the fast path, or if staging epoch / recorded-set generation
// changes during the walk.
func (m *MockManager) RangeAppStartByKeys(self integrations.MockMemDb, kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(m) {
		return false, nil
	}
	return m.rangeAppStartByKeys(kind, keys, visit)
}

func (m *MockManager) rangeAppStartByKeys(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	return m.rangeAppStartByKeysIn(m.activeReadView(), kind, keys, visit)
}

func (m *MockManager) rangeAppStartByKeysIn(v *exactView, kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if m == nil || m.closed.Load() || len(keys) == 0 || !models.HasRequestKeys(kind) || !diskListsKind(kind) {
		return false, nil
	}
	cleanKeys, wantKeyless := cleanAppStartKeys(keys)
	if len(cleanKeys) == 0 && !wantKeyless {
		return false, nil
	}
	m.prepareOutside()
	m.swapMu.RLock()
	m.exact.recorded.mu.Lock()
	src := m.exact.recorded.staged
	diskSrc := m.exact.recorded.stagedDisk
	diskMetaSrc := m.exact.recorded.stagedDiskMeta
	allOnDisk := m.exact.recorded.stagedAllOnDisk
	m.exact.recorded.mu.Unlock()
	epoch := m.stagingEpoch.Load()
	setGen := m.recordedSetGen.Load()
	st := m.outsideNow()
	if v == nil {
		v = m.exact.view.Load()
	}
	var resIdx *appStartResidentKindIndex
	var staged []*models.Mock
	hasDiskSrc := diskMetaSrc != nil || diskSrc != nil
	needResidentTail := (src != nil || hasDiskSrc) && (!hasDiskSrc || !allOnDisk)
	if needResidentTail {
		resIdx = m.lookupCachedResidentIndex(kind, epoch, setGen)
		if resIdx == nil {
			staged = m.stagedOfKind(kind)
		}
	}
	m.swapMu.RUnlock()
	if v != nil && !v.atAppStart {
		return false, integrations.ErrNotAtAppStart
	}
	if src == nil && !hasDiskSrc {
		return false, nil
	}
	if m.closed.Load() || m.stagingEpoch.Load() != epoch || m.recordedSetGen.Load() != setGen {
		return false, nil
	}
	pw := m.activeExactPoolWindow()
	kindOffHeap := pw != nil && pw.KindActive(kind)
	skipMeta := m.appStartSkipMetaFunc(v)
	walkDiskSrc := func(isResFn func(string) bool, visitDisk func(name string, load func() (*models.Mock, error)) bool) error {
		if diskMetaSrc != nil {
			return diskMetaSrc(kind, keys, kindOffHeap, isResFn, skipMeta, visitDisk)
		}
		return diskSrc(kind, keys, isResFn, visitDisk)
	}

	lookupResident := func(name string) *models.Mock {
		if st == nil || st.epoch != epoch || name == "" {
			return nil
		}
		if res := st.lookupStaged(name); res != nil && res.Kind == kind {
			return res
		}
		return nil
	}

	var startCutoff time.Time
	var hasSessionCalls, hasStagedAtStaging, hasCarryOver, hasReusable bool
	if v != nil && v.atAppStart && v.startSchedule.Len() > 0 {
		startCutoff = v.startSchedule.Window(0).Start
		hasSessionCalls = models.SessionCallsDeclared()
		hasStagedAtStaging = models.StagedAtStagingRegistered()
		hasCarryOver = models.CarryOverRegistered()
		hasReusable = len(v.reusableWorker) > 0 || len(v.reusableWorkerRules) > 0
	}
	skipAtAppStart := func(mk *models.Mock) bool {
		if startCutoff.IsZero() || mk == nil {
			return false
		}
		if hasReusable && v.isReusableWorkerMock(mk) {
			return false
		}
		return isLaterPauseAtCutoffWithAck(mk, startCutoff, hasSessionCalls, hasStagedAtStaging, hasCarryOver, v.allowsAppStartNoDataAck(mk))
	}
	// Fast path: when every recording of the set is indexed in diskSrc
	// (the common disk-spilled case, including 100k resident between-tests
	// pools), resolve matching keys directly through diskSrc and serve any
	// already-resident copy in O(1) via outsideState.lookupStaged -- avoiding
	// any full-tree stagedOfKind scan or resident key-index rebuild.
	if hasDiskSrc && allOnDisk {
		if st == nil || st.epoch != epoch {
			return false, nil
		}
		admittedGen := st.admittedGen.Load()
		useFast := !bootEarlyStopDisabled.Load()
		needsViewID := hasReusable || kind == "" || kind == models.HTTP || kind == models.HTTP2
		canCache := useFast && len(cleanKeys) <= 4 && (!needsViewID || (v != nil && v.viewID != 0))
		var cacheKey appStartDiskKeyCacheKey
		var probeCache *appStartDiskKeyCache
		var probeCh chan struct{}
		if canCache {
			cacheKey = appStartDiskKeyCacheKey{
				kind:        kind,
				keyCount:    uint8(len(cleanKeys)),
				wantKeyless: wantKeyless,
				kindOffHeap: kindOffHeap,
				rulesGen:    models.MockRulesGeneration(),
			}
			copy(cacheKey.keys[:], cleanKeys)
			if !startCutoff.IsZero() {
				cacheKey.hasCutoff = true
				cacheKey.startCutoffSec = startCutoff.Unix()
				cacheKey.startCutoffNSec = int32(startCutoff.Nanosecond())
			}
			if needsViewID && v != nil {
				cacheKey.reusableViewID = v.viewID
			}
			cached, hit, claimCache, claimedCh := m.lookupOrClaimAppStartDiskKeyCache(epoch, setGen, admittedGen, cacheKey)
			if hit {
				appStartDiskKeyCacheHits.Add(1)
				for _, entry := range cached {
					if entry.resLoad != nil {
						if !visit(entry.name, entry.resLoad) {
							break
						}
						continue
					}
					entryName := entry.name
					loadFn := entry.load
					wrappedLoad := func() (*models.Mock, error) {
						if entryName != "" {
							if res := lookupResident(entryName); res != nil {
								if skipAtAppStart(res) {
									return nil, nil
								}
								return res, nil
							}
						}
						mk, lerr := loadFn()
						if lerr == nil && mk != nil {
							if skipAtAppStart(mk) {
								return nil, nil
							}
							m.noteAppStartDiskVerified(mk)
						}
						return mk, lerr
					}
					if !visit(entry.name, wrappedLoad) {
						break
					}
				}
				if m.closed.Load() || m.stagingEpoch.Load() != epoch || m.recordedSetGen.Load() != setGen {
					return false, nil
				}
				return true, nil
			}
			if claimedCh != nil {
				probeCache = claimCache
				probeCh = claimedCh
			} else {
				canCache = false
			}
		}

		isResFn := func(name string) bool {
			res := lookupResident(name)
			if res == nil {
				return false
			}
			if useFast && skipAtAppStart(res) {
				return false
			}
			return true
		}

		if canCache {
			releaseProbe := func() {
				releaseAppStartDiskKeyProbe(probeCache, cacheKey, probeCh)
			}
			defer releaseProbe()
			seen := make(map[string]struct{})
			var collected []appStartDiskKeyEntry
			overflow := false
			stopped := false
			emitEntry := func(entry appStartDiskKeyEntry) bool {
				if entry.resLoad != nil {
					return visit(entry.name, entry.resLoad)
				}
				loadFn := entry.load
				wrappedLoad := func() (*models.Mock, error) {
					mk, lerr := loadFn()
					if lerr == nil && mk != nil {
						if skipAtAppStart(mk) {
							return nil, nil
						}
						m.noteAppStartDiskVerified(mk)
					}
					return mk, lerr
				}
				return visit(entry.name, wrappedLoad)
			}
			err := walkDiskSrc(isResFn, func(name string, load func() (*models.Mock, error)) bool {
				if name != "" {
					if _, dup := seen[name]; dup {
						return true
					}
					seen[name] = struct{}{}
				}
				var entry appStartDiskKeyEntry
				if name != "" {
					if res := lookupResident(name); res != nil {
						if skipAtAppStart(res) {
							return true
						}
						cur := res
						entry = appStartDiskKeyEntry{
							name:    cur.Name,
							resLoad: func() (*models.Mock, error) { return cur, nil },
						}
					} else {
						entry = appStartDiskKeyEntry{name: name, load: load}
					}
				} else {
					entry = appStartDiskKeyEntry{name: name, load: load}
				}
				if !overflow {
					if len(collected) < maxAppStartDiskKeySliceLen {
						collected = append(collected, entry)
						return true
					}
					overflow = true
					if st.admittedGen.Load() == admittedGen {
						m.markAppStartDiskKeyOverflow(epoch, setGen, admittedGen, cacheKey)
					}
					releaseProbe()
					for _, prev := range collected {
						if !emitEntry(prev) {
							stopped = true
							collected = nil
							return false
						}
					}
					collected = nil
				}
				if !emitEntry(entry) {
					stopped = true
					return false
				}
				return true
			})
			if err != nil {
				return false, err
			}
			if m.closed.Load() || m.stagingEpoch.Load() != epoch || m.recordedSetGen.Load() != setGen {
				return false, nil
			}
			if !overflow {
				if st.admittedGen.Load() == admittedGen {
					m.storeAppStartDiskKeyCache(epoch, setGen, admittedGen, cacheKey, collected)
				}
				releaseProbe()
				for _, entry := range collected {
					if !emitEntry(entry) {
						break
					}
				}
			} else if stopped {
				if m.closed.Load() || m.stagingEpoch.Load() != epoch || m.recordedSetGen.Load() != setGen {
					return false, nil
				}
			}
			if m.closed.Load() || m.stagingEpoch.Load() != epoch || m.recordedSetGen.Load() != setGen {
				return false, nil
			}
			return true, nil
		}

		seen := make(map[string]struct{})
		err := walkDiskSrc(isResFn, func(name string, load func() (*models.Mock, error)) bool {
			if name != "" {
				if _, dup := seen[name]; dup {
					return true
				}
				seen[name] = struct{}{}
				if res := lookupResident(name); res != nil {
					if skipAtAppStart(res) {
						return true
					}
					cur := res
					return visit(cur.Name, func() (*models.Mock, error) { return cur, nil })
				}
			}
			wrappedLoad := func() (*models.Mock, error) {
				mk, lerr := load()
				if lerr == nil && mk != nil {
					if skipAtAppStart(mk) {
						return nil, nil
					}
					m.noteAppStartDiskVerified(mk)
				}
				return mk, lerr
			}
			return visit(name, wrappedLoad)
		})
		if err != nil {
			return false, err
		}
		if m.closed.Load() || m.stagingEpoch.Load() != epoch || m.recordedSetGen.Load() != setGen {
			return false, nil
		}
		return true, nil
	}

	if resIdx == nil {
		resIdx = m.residentIndexForKind(kind, epoch, setGen, staged)
	}
	var stagedMatching []*models.Mock
	var stagedByName map[string]*models.Mock
	addStagedOne := func(mk *models.Mock) {
		if mk == nil || mk.Name == "" {
			return
		}
		if stagedByName == nil {
			stagedByName = make(map[string]*models.Mock, 4)
		}
		if _, dup := stagedByName[mk.Name]; dup {
			return
		}
		stagedByName[mk.Name] = mk
		stagedMatching = append(stagedMatching, mk)
	}
	for _, k := range cleanKeys {
		if resIdx.multi != nil {
			if list, ok := resIdx.multi[k]; ok {
				for _, mk := range list {
					addStagedOne(mk)
				}
				continue
			}
		}
		if mk := resIdx.single[k]; mk != nil {
			addStagedOne(mk)
		}
	}
	if wantKeyless && len(resIdx.keyless) > 0 {
		for _, mk := range resIdx.keyless {
			addStagedOne(mk)
		}
	}
	if len(stagedMatching) > 1 {
		slices.SortFunc(stagedMatching, appStartMockOrderCmp)
	}

	seen := make(map[string]struct{})
	stopped := false
	visitEntry := func(name string, load func() (*models.Mock, error)) bool {
		if name != "" {
			if _, dup := seen[name]; dup {
				return true
			}
			seen[name] = struct{}{}
			if res := stagedByName[name]; res != nil {
				if skipAtAppStart(res) {
					return true
				}
				cur := res
				if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
					stopped = true
					return false
				}
				return true
			}
		}
		wrappedLoad := func() (*models.Mock, error) {
			mk, lerr := load()
			if lerr == nil && mk != nil {
				if skipAtAppStart(mk) {
					return nil, nil
				}
				m.noteAppStartDiskVerified(mk)
			}
			return mk, lerr
		}
		if !visit(name, wrappedLoad) {
			stopped = true
			return false
		}
		return true
	}
	var err error
	if hasDiskSrc {
		err = walkDiskSrc(func(name string) bool {
			return stagedByName[name] != nil || lookupResident(name) != nil
		}, visitEntry)
	} else {
		err = src(kind, keys, visitEntry)
	}
	if err != nil {
		return false, err
	}
	if !stopped {
		for _, mk := range stagedMatching {
			if _, dup := seen[mk.Name]; dup {
				continue
			}
			if skipAtAppStart(mk) {
				continue
			}
			seen[mk.Name] = struct{}{}
			cur := mk
			if !visit(cur.Name, func() (*models.Mock, error) { return cur, nil }) {
				break
			}
		}
	}
	if m.closed.Load() || m.stagingEpoch.Load() != epoch || m.recordedSetGen.Load() != setGen {
		return false, nil
	}
	return true, nil
}

// appStartPreAdmit verifies and admits a disk-backed app-start candidate into
// st.admitted OUTSIDE round.mu so MarkMockAsUsed never performs disk I/O or a
// linear name scan while holding the round lock.
func (m *MockManager) appStartPreAdmit(v *exactView, st *outsideState, mk *models.Mock) bool {
	if v == nil || !v.atAppStart || st == nil || mk == nil || mk.Name == "" || mk.Kind == "" {
		return false
	}
	if !v.isReusableWorkerMock(mk) && v.isLaterPauseAtAppStart(mk) {
		return false
	}
	if m.lookupLiveOutsideMock(mk) != nil || st.lookupStaged(mk.Name) != nil {
		return true
	}
	if v.holds(mk.Name) || v.spentIn(mk.Name) || v.spentOutsideIn(mk.Name, false) || m.bootConsumed(mk) {
		return false
	}
	if _, replaced := v.sourcesReplaced[mk.Name]; replaced {
		return false
	}
	if mk.TestModeInfo.Lifetime == models.LifetimePerTest {
		pw := m.activeExactPoolWindow()
		if pw == nil || pw.store == nil || !pw.KindActive(mk.Kind) || v.startSchedule.Len() == 0 {
			return false
		}
		firstStartNano := v.startSchedule.Window(0).Start.UnixNano()
		if firstStartNano <= 0 || !pw.hasPoolName(mk.Name) {
			return false
		}
		var meta OffHeapEntryMeta
		var ok bool
		var err error
		if mk.TestModeInfo.ID >= 0 {
			meta, ok, err = pw.store.LookupEntryMetaAt(mk.TestModeInfo.ID)
		}
		if err != nil || !ok || meta.Name != mk.Name || (meta.Kind != "" && meta.Kind != mk.Kind) {
			meta, ok, err = pw.store.LookupEntryMetaByName(mk.Name)
		}
		if err != nil || !ok || meta.Name != mk.Name || (meta.Kind != "" && meta.Kind != mk.Kind) {
			return false
		}
		if meta.PlaceTsNano <= 0 || meta.PlaceTsNano >= firstStartNano {
			return false
		}
		if meta.ReqTsNano != 0 && mk.Spec.ReqTimestampMock.UnixNano() != meta.ReqTsNano {
			return false
		}
		st.loadOrStoreAdmittedExistingDisk(mk.Name, mk)
		return true
	}
	if w := m.activeUnfilteredWindow(); w != nil && w.store != nil {
		var meta OffHeapEntryMeta
		var ok bool
		var err error
		if mk.TestModeInfo.ID >= 0 {
			meta, ok, err = w.store.LookupEntryMetaAt(mk.TestModeInfo.ID)
		}
		if err != nil || !ok || meta.Name != mk.Name || (meta.Kind != "" && meta.Kind != mk.Kind) {
			meta, ok, err = w.store.LookupEntryMetaByName(mk.Name)
		}
		if err != nil || !ok || meta.Name != mk.Name || (meta.Kind != "" && meta.Kind != mk.Kind) || (meta.GlobalIdx >= 0 && meta.OrigLifetime == models.LifetimePerTest) {
			return false
		}
		if meta.ReqTsNano != 0 && mk.Spec.ReqTimestampMock.UnixNano() != meta.ReqTsNano {
			return false
		}
		st.loadOrStoreAdmittedExistingDisk(mk.Name, mk)
		return true
	}
	if st.matchDiskVerified(mk) {
		st.loadOrStoreAdmittedExistingDisk(mk.Name, mk)
		return true
	}
	return m.resolveAppStartDiskMock(v, st, mk) != nil
}

// ClaimAppStartDiskMock implements integrations.AppStartDiskClaimer on
// MockManager.
func (m *MockManager) ClaimAppStartDiskMock(mk *models.Mock, unusedOnly bool) (claimed, firstUse, refused bool) {
	return m.claimAppStartDiskMock(mk, unusedOnly, m, m.MarkMockAsUsed)
}

func (m *MockManager) claimAppStartDiskMock(mk *models.Mock, unusedOnly bool, poolDB integrations.MockMemDb, markFn func(models.Mock) bool) (claimed, firstUse, refused bool) {
	if m == nil || m.closed.Load() || mk == nil || mk.Name == "" || mk.Kind == "" {
		return false, false, true
	}
	m.prepareOutside()
	v := m.exactView()
	st := m.outsideNow()
	if v == nil || !v.atAppStart || st == nil {
		return false, false, true
	}
	if !m.appStartPreAdmit(v, st, mk) {
		return false, false, true
	}
	if unusedOnly {
		st.spendMu.Lock()
		_, inKept := st.keptBetween.Load(mk.Name)
		_, inBet := st.between.Load(mk.Name)
		_, inSpent := st.spent.Load(mk.Name)
		_, inAfter := st.usedAfterStart.Load(mk.Name)
		_, inClaimed := st.appStartClaimed.Load(mk.Name)
		if inKept || inBet || inSpent || inAfter || inClaimed {
			st.spendMu.Unlock()
			return false, false, false
		}
		st.appStartClaimed.Store(mk.Name, true)
		st.spendMu.Unlock()
	}

	ok := markFn(*mk)
	if !ok {
		// Prime OutsideTestPool once so bootStagedVisible knows the kind was
		// offered at app start even if the caller did not call OutsideTestPool first.
		if _, _, poolOK := integrations.OutsideTestPool(poolDB, mk.Kind); poolOK {
			ok = markFn(*mk)
		}
	}
	if ok {
		return true, unusedOnly, false
	}
	if unusedOnly {
		st.appStartClaimed.Delete(mk.Name)
		integrations.InvalidateStartHerdMissKind(m, mk.Kind)
	}
	return false, false, true
}

// streamVisitByKeys wraps visit for heldScope so every keyed walk streams
// entries directly while walking (no store locks are held during visit),
// checks h.moved() before each visit, stops immediately when visit returns
// false or h.moved() becomes true, and reports whether h moved mid-walk.
func (h *heldScope) streamVisitByKeys(visit func(name string, load func() (*models.Mock, error)) bool) (wrapped func(name string, load func() (*models.Mock, error)) bool, movedMid *bool) {
	var moved bool
	return func(name string, load func() (*models.Mock, error)) bool {
		if h.moved() {
			moved = true
			return false
		}
		return visit(name, load)
	}, &moved
}

// RangeRecordedSetByKeys forwards keyed recorded-set lookup on heldScope while
// h's staging epoch has not moved, streaming directly into visit so an early
// false stops the underlying walk immediately and failing closed
// (usedIndex=false) if h moves mid-walk or if any matching later-pause
// recording was hidden at app start.
func (h *heldScope) RangeRecordedSetByKeys(self integrations.MockMemDb, kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(h) {
		return false, nil
	}
	if h == nil || h.MockManager == nil || h.moved() {
		return false, nil
	}
	h.noteStartRead()
	var skipped atomic.Bool
	streamVisit, movedMid := h.streamVisitByKeys(visit)
	sourceOK, err := h.rangeRecordedSetByKeysTracked(h.readView(), kind, keys, streamVisit, true, &skipped)
	if !sourceOK || *movedMid || h.moved() {
		return false, err
	}
	return !skipped.Load(), nil
}

// RangeAllRecordedSetByKeys forwards unfiltered keyed recorded-set lookup on
// heldScope while h's staging epoch has not moved, streaming directly into
// visit and hiding nothing at app start.
func (h *heldScope) RangeAllRecordedSetByKeys(self integrations.MockMemDb, kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(h) {
		return false, nil
	}
	if h == nil || h.MockManager == nil || h.moved() {
		return false, nil
	}
	var skipped atomic.Bool
	streamVisit, movedMid := h.streamVisitByKeys(visit)
	sourceOK, err := h.rangeRecordedSetByKeysTracked(h.readView(), kind, keys, streamVisit, false, &skipped)
	if !sourceOK || *movedMid || h.moved() {
		return false, err
	}
	return true, nil
}

// RangeAllRecordedSetByKeysFilteredRequestsOnly forwards metadata-filtered,
// requests-only keyed recorded-set lookup on heldScope while h's staging epoch
// has not moved.
func (h *heldScope) RangeAllRecordedSetByKeysFilteredRequestsOnly(self integrations.MockMemDb, kind models.Kind, keys []string, skipMeta func(integrations.RecordedSetEntryMeta) bool, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(h) {
		return false, nil
	}
	if h == nil || h.MockManager == nil || h.moved() {
		return false, nil
	}
	streamVisit, movedMid := h.streamVisitByKeys(visit)
	sourceOK, err := h.rangeAllRecordedSetByKeysFilteredRequestsOnly(h.readView(), kind, keys, skipMeta, streamVisit)
	if !sourceOK || *movedMid || h.moved() {
		return false, err
	}
	return true, nil
}

// RangeAppStartByKeys forwards app-start-only keyed lookup on heldScope while
// h's staging epoch has not moved, streaming directly into visit and failing
// closed (usedIndex=false) if h moves mid-walk.
func (h *heldScope) RangeAppStartByKeys(self integrations.MockMemDb, kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(h) {
		return false, nil
	}
	if h == nil || h.MockManager == nil || h.moved() {
		return false, nil
	}
	h.noteStartRead()
	streamVisit, movedMid := h.streamVisitByKeys(visit)
	used, err := h.rangeAppStartByKeysIn(h.readView(), kind, keys, streamVisit)
	if !used || *movedMid || h.moved() {
		return false, err
	}
	return true, nil
}

// ClaimAppStartDiskMock implements integrations.AppStartDiskClaimer on heldScope.
func (h *heldScope) ClaimAppStartDiskMock(mk *models.Mock, unusedOnly bool) (claimed, firstUse, refused bool) {
	if h == nil || h.MockManager == nil || h.moved() || h.refuses(mk) {
		return false, false, true
	}
	claimed, firstUse, refused = h.MockManager.claimAppStartDiskMock(mk, unusedOnly, h, h.MarkMockAsUsed)
	if refused {
		h.settled(false)
	}
	return claimed, firstUse, refused
}

// RangeRecordedSetByKeys forwards complete keyed recorded-set lookup on
// roundScope without a worker filter; callers check visibility before serving.
func (s *roundScope) RangeRecordedSetByKeys(self integrations.MockMemDb, kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(s) {
		return false, nil
	}
	if s == nil || s.MockManager == nil {
		return false, nil
	}
	return s.rangeRecordedSetByKeysIn(s.activeReadView(), kind, keys, visit)
}

// RangeAllRecordedSetByKeys forwards unfiltered keyed recorded-set lookup on
// roundScope without hiding later-pause recordings at app start.
func (s *roundScope) RangeAllRecordedSetByKeys(self integrations.MockMemDb, kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(s) {
		return false, nil
	}
	if s == nil || s.MockManager == nil {
		return false, nil
	}
	var skipped atomic.Bool
	return s.rangeRecordedSetByKeysTracked(s.activeReadView(), kind, keys, visit, false, &skipped)
}

// RangeAllRecordedSetByKeysFilteredRequestsOnly forwards metadata-filtered,
// requests-only keyed recorded-set lookup on roundScope.
func (s *roundScope) RangeAllRecordedSetByKeysFilteredRequestsOnly(self integrations.MockMemDb, kind models.Kind, keys []string, skipMeta func(integrations.RecordedSetEntryMeta) bool, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(s) {
		return false, nil
	}
	if s == nil || s.MockManager == nil {
		return false, nil
	}
	return s.rangeAllRecordedSetByKeysFilteredRequestsOnly(s.activeReadView(), kind, keys, skipMeta, visit)
}

// RangeAppStartByKeys forwards app-start-only keyed lookup on roundScope
// without a worker filter; callers check visibility before serving.
func (s *roundScope) RangeAppStartByKeys(self integrations.MockMemDb, kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(s) {
		return false, nil
	}
	if s == nil || s.MockManager == nil {
		return false, nil
	}
	return s.rangeAppStartByKeysIn(s.activeReadView(), kind, keys, visit)
}

// ClaimAppStartDiskMock implements integrations.AppStartDiskClaimer on roundScope.
func (s *roundScope) ClaimAppStartDiskMock(mk *models.Mock, unusedOnly bool) (claimed, firstUse, refused bool) {
	if s == nil || s.MockManager == nil {
		return false, false, true
	}
	return s.MockManager.claimAppStartDiskMock(mk, unusedOnly, s, s.MarkMockAsUsed)
}

// RangeRecordedSetByKeys forwards complete keyed recorded-set lookup on
// scopedMockDb without a worker filter; callers check visibility before serving.
func (s *scopedMockDb) RangeRecordedSetByKeys(self integrations.MockMemDb, kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(s) {
		return false, nil
	}
	if s == nil {
		return false, nil
	}
	return integrations.RangeRecordedSetByKeys(s.MockMemDb, kind, keys, visit)
}

// RangeAllRecordedSetByKeys forwards unfiltered keyed recorded-set lookup on
// scopedMockDb without hiding later-pause recordings at app start.
func (s *scopedMockDb) RangeAllRecordedSetByKeys(self integrations.MockMemDb, kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(s) {
		return false, nil
	}
	if s == nil {
		return false, nil
	}
	return integrations.RangeAllRecordedSetByKeys(s.MockMemDb, kind, keys, visit)
}

// RangeAllRecordedSetByKeysFilteredRequestsOnly forwards metadata-filtered,
// requests-only keyed recorded-set lookup on scopedMockDb.
func (s *scopedMockDb) RangeAllRecordedSetByKeysFilteredRequestsOnly(self integrations.MockMemDb, kind models.Kind, keys []string, skipMeta func(integrations.RecordedSetEntryMeta) bool, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(s) {
		return false, nil
	}
	if s == nil {
		return false, nil
	}
	return integrations.RangeAllRecordedSetByKeysFilteredRequestsOnly(s.MockMemDb, kind, keys, skipMeta, visit)
}

// RangeAppStartByKeys forwards app-start-only keyed lookup on scopedMockDb
// without a worker filter; callers check visibility before serving.
func (s *scopedMockDb) RangeAppStartByKeys(self integrations.MockMemDb, kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(s) {
		return false, nil
	}
	if s == nil {
		return false, nil
	}
	return integrations.RangeAppStartByKeys(s.MockMemDb, kind, keys, visit)
}

// ClaimAppStartDiskMock implements integrations.AppStartDiskClaimer on scopedMockDb.
func (s *scopedMockDb) ClaimAppStartDiskMock(mk *models.Mock, unusedOnly bool) (claimed, firstUse, refused bool) {
	if s == nil {
		return false, false, true
	}
	if cl, ok := s.MockMemDb.(integrations.AppStartDiskClaimer); ok {
		return cl.ClaimAppStartDiskMock(mk, unusedOnly)
	}
	return false, false, true
}

var (
	_ integrations.RecordedSetKeyRanger = (*MockManager)(nil)
	_ integrations.RecordedSetKeyRanger = (*heldScope)(nil)
	_ integrations.RecordedSetKeyRanger = (*roundScope)(nil)
	_ integrations.RecordedSetKeyRanger = (*scopedMockDb)(nil)

	_ integrations.AllRecordedSetKeyRanger = (*MockManager)(nil)
	_ integrations.AllRecordedSetKeyRanger = (*heldScope)(nil)
	_ integrations.AllRecordedSetKeyRanger = (*roundScope)(nil)
	_ integrations.AllRecordedSetKeyRanger = (*scopedMockDb)(nil)

	_ integrations.AppStartKeyRanger = (*MockManager)(nil)
	_ integrations.AppStartKeyRanger = (*heldScope)(nil)
	_ integrations.AppStartKeyRanger = (*roundScope)(nil)
	_ integrations.AppStartKeyRanger = (*scopedMockDb)(nil)

	_ integrations.AppStartDiskClaimer = (*MockManager)(nil)
	_ integrations.AppStartDiskClaimer = (*heldScope)(nil)
	_ integrations.AppStartDiskClaimer = (*roundScope)(nil)
	_ integrations.AppStartDiskClaimer = (*scopedMockDb)(nil)
)
