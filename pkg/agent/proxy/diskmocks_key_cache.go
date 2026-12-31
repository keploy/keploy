package proxy

import (
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

const (
	// defaultDiskKeyIndexCacheBytes bounds the shared per-revision sorted
	// key-candidate cache on DiskMocks so 30,000-mock keys are scanned and
	// sorted once across all concurrent callers while RAM remains bounded.
	defaultDiskKeyIndexCacheBytes int64 = 16 << 20

	// defaultDiskDecodedCacheBytes bounds the fallback decoded-mock cache on
	// DiskMocks used when no external RecordingKeeper (learn.Tracker) is
	// installed. Dropped on SetOnLoad, Add, ShrinkCaches, and Close.
	defaultDiskDecodedCacheBytes int64 = 16 << 20

	// maxPerWalkKeeperLoads caps how many entries a single giant keyed walk
	// (> maxWholeWalkKeeperBytes estimated decoded bytes or > maxKeeperWalkCount
	// matching entries) may retain in keeper / decodedCache. Narrow lookups and
	// early-stopping cold-cache checks (first <= 64 entries) stay cached across
	// waves, while 30k full shape-index walks bypass keeper after 64 entries so
	// they never flood learn.setDerived.recs (while still coalescing concurrent
	// in-flight callers via singleflight).
	maxPerWalkKeeperLoads = 64
	maxKeeperWalkCount    = 1024
)

type diskKeyCandidate struct {
	name          string
	gIdx          int
	e             diskEntry
	origPerTest   bool
	protocolPhase bool
}

type diskKeyLookupKey struct {
	gen  uint64
	kind models.Kind
	key  string
}

type diskKeyCacheItem struct {
	cs    []diskKeyCandidate
	bytes int64
}

// diskKeyIndexCache shares sorted on-disk candidate lists per (cacheGen, kind,
// key) across all concurrent callers under singleflight, bounded strictly by
// bytes and dropped whenever DiskMocks advances its revision.
type diskKeyIndexCache struct {
	mu        sync.RWMutex
	gen       uint64
	budget    int64
	usedBytes int64
	byKey     map[diskKeyLookupKey]diskKeyCacheItem
	order     []diskKeyLookupKey
	sf        coldSingleflight[diskKeyLookupKey, []diskKeyCandidate]
	builds    atomic.Int64
}

func (c *diskKeyIndexCache) effectiveBudgetLocked() int64 {
	if c.budget > 0 {
		return c.budget
	}
	return defaultDiskKeyIndexCacheBytes
}

func (c *diskKeyIndexCache) drop(newGen uint64) {
	c.mu.Lock()
	c.gen = newGen
	c.byKey = nil
	c.order = nil
	c.usedBytes = 0
	c.mu.Unlock()
}

func (c *diskKeyIndexCache) setBudget(limit int64) {
	c.mu.Lock()
	c.budget = limit
	budget := c.effectiveBudgetLocked()
	c.evictToFitLocked(budget)
	c.mu.Unlock()
}

func (c *diskKeyIndexCache) currentUsedBytes() int64 {
	c.mu.RLock()
	n := c.usedBytes
	c.mu.RUnlock()
	return n
}

func (c *diskKeyIndexCache) evictToFitLocked(targetMax int64) {
	for c.usedBytes > targetMax && len(c.order) > 0 {
		oldest := c.order[0]
		c.order = c.order[1:]
		if item, ok := c.byKey[oldest]; ok {
			delete(c.byKey, oldest)
			c.usedBytes -= item.bytes
		}
	}
	if len(c.byKey) == 0 {
		c.order = nil
		c.usedBytes = 0
	}
}

func estDiskKeyCandidatesBytes(key string, cs []diskKeyCandidate) int64 {
	est := int64(len(key)) + 96 + int64(len(cs))*int64(unsafe.Sizeof(diskKeyCandidate{}))
	for _, item := range cs {
		est += int64(len(item.name))
	}
	return est
}

func (c *diskKeyIndexCache) lookup(gen uint64, kind models.Kind, key string) ([]diskKeyCandidate, bool) {
	lk := diskKeyLookupKey{gen: gen, kind: kind, key: key}
	c.mu.RLock()
	if c.gen == gen && c.byKey != nil {
		if item, ok := c.byKey[lk]; ok {
			c.mu.RUnlock()
			return item.cs, true
		}
	}
	c.mu.RUnlock()
	return nil, false
}

func (c *diskKeyIndexCache) store(gen uint64, kind models.Kind, key string, cs []diskKeyCandidate) {
	est := estDiskKeyCandidatesBytes(key, cs)
	lk := diskKeyLookupKey{gen: gen, kind: kind, key: key}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen != gen {
		return
	}
	budget := c.effectiveBudgetLocked()
	if est > budget {
		return
	}
	if c.byKey == nil {
		c.byKey = make(map[diskKeyLookupKey]diskKeyCacheItem, 16)
	}
	if _, exists := c.byKey[lk]; exists {
		return
	}
	if c.usedBytes+est > budget {
		c.evictToFitLocked(budget - est)
	}
	if c.usedBytes+est <= budget {
		c.byKey[lk] = diskKeyCacheItem{cs: cs, bytes: est}
		c.order = append(c.order, lk)
		c.usedBytes += est
	}
}

type diskDecodedKey struct {
	loadGen  uint64
	cacheGen uint64
	off      int64
}

type diskDecodedItem struct {
	mk    *models.Mock
	bytes int64
}

// diskDecodedCache deduplicates concurrent on-disk decodes via singleflight
// and retains a byte-bounded FIFO cache of decoded mocks when no external
// RecordingKeeper is installed. Every caller receives a ShallowCopy so
// per-caller mutations (TestModeInfo.ID, HydrateResponse) never race.
type diskDecodedCache struct {
	mu        sync.RWMutex
	gen       uint64
	budget    int64
	usedBytes int64
	byKey     map[diskDecodedKey]diskDecodedItem
	order     []diskDecodedKey
	sf        coldSingleflight[diskDecodedKey, *models.Mock]
}

func (c *diskDecodedCache) effectiveBudgetLocked() int64 {
	if c.budget > 0 {
		return c.budget
	}
	return defaultDiskDecodedCacheBytes
}

func (c *diskDecodedCache) drop(newGen uint64) {
	c.mu.Lock()
	c.gen = newGen
	c.byKey = nil
	c.order = nil
	c.usedBytes = 0
	c.mu.Unlock()
}

func (c *diskDecodedCache) setBudget(limit int64) {
	c.mu.Lock()
	c.budget = limit
	budget := c.effectiveBudgetLocked()
	c.evictToFitLocked(budget)
	c.mu.Unlock()
}

func (c *diskDecodedCache) currentUsedBytes() int64 {
	c.mu.RLock()
	n := c.usedBytes
	c.mu.RUnlock()
	return n
}

func (c *diskDecodedCache) evictToFitLocked(targetMax int64) {
	for c.usedBytes > targetMax && len(c.order) > 0 {
		oldest := c.order[0]
		c.order = c.order[1:]
		if item, ok := c.byKey[oldest]; ok {
			delete(c.byKey, oldest)
			c.usedBytes -= item.bytes
		}
	}
	if len(c.byKey) == 0 {
		c.order = nil
		c.usedBytes = 0
	}
}

func (c *diskDecodedCache) get(k diskDecodedKey) (*models.Mock, bool) {
	c.mu.RLock()
	if c.gen == k.cacheGen && c.byKey != nil {
		if item, ok := c.byKey[k]; ok {
			c.mu.RUnlock()
			return item.mk, true
		}
	}
	c.mu.RUnlock()
	return nil, false
}

func (c *diskDecodedCache) put(k diskDecodedKey, mk *models.Mock, estBytes int64) {
	if mk == nil || estBytes <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen != k.cacheGen {
		return
	}
	budget := c.effectiveBudgetLocked()
	if estBytes > budget {
		return
	}
	if c.byKey == nil {
		c.byKey = make(map[diskDecodedKey]diskDecodedItem, 32)
	}
	if _, exists := c.byKey[k]; exists {
		return
	}
	if c.usedBytes+estBytes > budget {
		c.evictToFitLocked(budget - estBytes)
	}
	if c.usedBytes+estBytes <= budget {
		c.byKey[k] = diskDecodedItem{mk: mk, bytes: estBytes}
		c.order = append(c.order, k)
		c.usedBytes += estBytes
	}
}

// SetKeyCacheBudget sets the byte budget for DiskMocks' shared keyed lookup
// and decoded-mock caches (primarily for memory-cap testing).
func (d *DiskMocks) SetKeyCacheBudget(indexBytes, decodedBytes int64) {
	if d == nil {
		return
	}
	if indexBytes > 0 {
		d.keyCache.setBudget(indexBytes)
	}
	if decodedBytes > 0 {
		d.decodedCache.setBudget(decodedBytes)
	}
}

func (d *DiskMocks) currentCacheGen() uint64 {
	return d.cacheGen.Load()
}

// ensureFinalizedAndGenLocked validates that d is open, finalizes the compact
// index if needed, and returns the current cacheGen. Caller holds d.mu.
func (d *DiskMocks) ensureFinalizedAndGenLocked() (uint64, error) {
	if d.closed {
		return 0, ErrDiskMocksClosed
	}
	if d.compact != nil && !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			return 0, err
		}
	}
	return d.kindCacheGen, nil
}

// scanSingleKeyCandidates builds and sorts the complete on-disk candidate list
// for a single (kind, key) at revision gen.
func (d *DiskMocks) scanSingleKeyCandidates(kind models.Kind, key string) ([]diskKeyCandidate, error) {
	if key == "" {
		return nil, nil
	}
	var cs []diskKeyCandidate
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, ErrDiskMocksClosed
	}
	if d.compact != nil && !d.finalize {
		if err := d.finalizeLocked(); err != nil {
			d.mu.Unlock()
			return nil, err
		}
	}
	if d.compact != nil {
		wantKindID, hasKind := d.compact.kindIDOf(kind)
		if hasKind && d.compact.keyIndex != nil {
			hasDup := d.compact.hasDupNames()
			lookupKey := diskKey(kind, key)
			if key == integrations.KeylessRequestKey {
				lookupKey = diskKeyless(kind)
			}
			idxs, err := d.compact.keyIndex.lookupGlobalIdxs(lookupKey, false)
			if err != nil {
				d.mu.Unlock()
				return nil, err
			}
			if len(idxs) > 0 {
				cs = make([]diskKeyCandidate, 0, len(idxs))
				var seen map[string]struct{}
				if len(idxs) > 1 {
					seen = make(map[string]struct{}, len(idxs))
				}
				for _, gIdx := range idxs {
					name, ce, de, err := d.compact.entryWithNameAt(int(gIdx))
					if err != nil {
						d.mu.Unlock()
						return nil, err
					}
					if ce.kindID != wantKindID {
						continue
					}
					if seen != nil {
						if _, dup := seen[name]; dup {
							continue
						}
						seen[name] = struct{}{}
					}
					idxOut := int(gIdx)
					entryCE := ce
					if hasDup {
						latIdx, latCE, latest, ok, err := d.compact.findMetaByName(name)
						if err != nil {
							d.mu.Unlock()
							return nil, err
						}
						if !ok {
							continue
						}
						de = latest
						idxOut = latIdx
						entryCE = latCE
					}
					cs = append(cs, diskKeyCandidate{
						name:          name,
						gIdx:          idxOut,
						e:             de,
						origPerTest:   entryCE.origLifetime() == models.LifetimePerTest,
						protocolPhase: entryCE.flags&compactFlagProtocolPhase != 0,
					})
				}
			}
		}
	} else {
		lookupKey := diskKey(kind, key)
		if key == integrations.KeylessRequestKey {
			lookupKey = diskKeyless(kind)
		}
		names := d.byKey[lookupKey]
		if len(names) > 0 {
			cs = make([]diskKeyCandidate, 0, len(names))
			var seen map[string]struct{}
			if len(names) > 1 {
				seen = make(map[string]struct{}, len(names))
			}
			for _, name := range names {
				if seen != nil {
					if _, dup := seen[name]; dup {
						continue
					}
					seen[name] = struct{}{}
				}
				if d.kindOf != nil {
					if k2, ok := d.kindOf[name]; ok && k2 != kind {
						continue
					}
				}
				e, ok, err := d.findByNameLocked(name)
				if err != nil {
					d.mu.Unlock()
					return nil, err
				}
				if ok {
					cs = append(cs, diskKeyCandidate{name: name, gIdx: -1, e: e})
				}
			}
		}
	}
	d.mu.Unlock()
	if len(cs) > 1 {
		slices.SortFunc(cs, func(a, b diskKeyCandidate) int { return recordedFirst(a.e, b.e, entryRequest) })
	}
	return cs[:len(cs):len(cs)], nil
}

func (d *DiskMocks) lookupSingleKeyCandidates(gen uint64, kind models.Kind, key string) ([]diskKeyCandidate, error) {
	if key == "" {
		return nil, nil
	}
	if cs, ok := d.keyCache.lookup(gen, kind, key); ok {
		return cs, nil
	}
	lk := diskKeyLookupKey{gen: gen, kind: kind, key: key}
	return d.keyCache.sf.Do(lk, func() ([]diskKeyCandidate, error) {
		if cs, ok := d.keyCache.lookup(gen, kind, key); ok {
			return cs, nil
		}
		d.keyCache.builds.Add(1)
		cs, err := d.scanSingleKeyCandidates(kind, key)
		if err != nil {
			return nil, err
		}
		if d.currentCacheGen() == gen {
			d.keyCache.store(gen, kind, key, cs)
		}
		return cs, nil
	})
}

// lookupKeyCandidatesShared returns the sorted, deduplicated, clipped slice of
// on-disk candidates matching any of keys at the current DiskMocks revision.
// Concurrent callers share one scan/merge under singleflight, bounded by bytes.
func (d *DiskMocks) lookupKeyCandidatesShared(kind models.Kind, keys []string) ([]diskKeyCandidate, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	d.mu.Lock()
	gen, err := d.ensureFinalizedAndGenLocked()
	d.mu.Unlock()
	if err != nil {
		return nil, err
	}

	// Fast zero-alloc path for a single key (the most common case).
	if len(keys) == 1 {
		if keys[0] == "" {
			return nil, nil
		}
		return d.lookupSingleKeyCandidates(gen, kind, keys[0])
	}

	nonEmpty := make([]string, 0, len(keys))
	for _, k := range keys {
		if k != "" && !slices.Contains(nonEmpty, k) {
			nonEmpty = append(nonEmpty, k)
		}
	}
	if len(nonEmpty) == 0 {
		return nil, nil
	}
	if len(nonEmpty) == 1 {
		return d.lookupSingleKeyCandidates(gen, kind, nonEmpty[0])
	}

	// Multi-key lookup: cache the merged sorted slice under a canonical key so
	// 200 concurrent multi-key callers share one merge and sort.
	sortedKeys := slices.Clone(nonEmpty)
	slices.Sort(sortedKeys)
	joinedKey := "\x00m\x00" + strings.Join(sortedKeys, "\x00")
	if cs, ok := d.keyCache.lookup(gen, kind, joinedKey); ok {
		return cs, nil
	}
	lk := diskKeyLookupKey{gen: gen, kind: kind, key: joinedKey}
	return d.keyCache.sf.Do(lk, func() ([]diskKeyCandidate, error) {
		if cs, ok := d.keyCache.lookup(gen, kind, joinedKey); ok {
			return cs, nil
		}
		var merged []diskKeyCandidate
		var seen map[string]struct{}
		for _, k := range sortedKeys {
			part, err := d.lookupSingleKeyCandidates(gen, kind, k)
			if err != nil {
				return nil, err
			}
			if len(part) == 0 {
				continue
			}
			if merged == nil {
				merged = make([]diskKeyCandidate, len(part))
				copy(merged, part)
				continue
			}
			if seen == nil {
				seen = make(map[string]struct{}, len(merged)+len(part))
				for _, existing := range merged {
					seen[existing.name] = struct{}{}
				}
			}
			for _, item := range part {
				if _, dup := seen[item.name]; dup {
					continue
				}
				seen[item.name] = struct{}{}
				merged = append(merged, item)
			}
		}
		if len(merged) > 1 {
			slices.SortFunc(merged, func(a, b diskKeyCandidate) int { return recordedFirst(a.e, b.e, entryRequest) })
		}
		merged = merged[:len(merged):len(merged)]
		if d.currentCacheGen() == gen {
			d.keyCache.store(gen, kind, joinedKey, merged)
		}
		return merged, nil
	})
}

// loadSharedRecordedAt loads entry e with per-entry singleflight across
// concurrent callers and byte-bounded caching dropped on revision change:
//   - when allowKeep is true and an external RecordingKeeper (learn.Tracker)
//     is attached, concurrent callers coalesce through singleflight before
//     calling recordedAt(e, keep) so 200 callers do 1 disk read and 1 heap
//     measurement, sharing the set-wide budget with zero double retention;
//   - when allowKeep is true and no keeper is attached, it serves from the
//     byte-bounded DiskMocks decodedCache under singleflight;
//   - when allowKeep is false (giant >8 MiB key scan past the first 64 loads),
//     it still coalesces concurrent in-flight callers via singleflight without
//     retaining decoded mocks in keeper or decodedCache.
func (d *DiskMocks) loadSharedRecordedAt(e diskEntry, allowKeep bool) (*models.Mock, error) {
	loadGen := d.loadGen.Load()
	cacheGen := d.currentCacheGen()
	dk := diskDecodedKey{loadGen: loadGen, cacheGen: cacheGen, off: e.off}
	if allowKeep && d.keeper.Load() == nil {
		if cached, ok := d.decodedCache.get(dk); ok {
			return cached.ShallowCopy(), nil
		}
	}
	mk, err := d.decodedCache.sf.Do(dk, func() (*models.Mock, error) {
		if allowKeep {
			if curKeep := d.keeper.Load(); curKeep != nil {
				return d.recordedAt(e, curKeep)
			}
			if cached, ok := d.decodedCache.get(dk); ok {
				return cached, nil
			}
		}
		d.recordedReads.Add(1)
		decoded, derr := d.readAt(e)
		if derr != nil || decoded == nil {
			return decoded, derr
		}
		if allowKeep && d.loadGen.Load() == loadGen && d.currentCacheGen() == cacheGen {
			d.decodedCache.put(dk, decoded, estDecodedBytes(e))
		}
		return decoded, nil
	})
	if err != nil || mk == nil {
		return mk, err
	}
	return mk.ShallowCopy(), nil
}

func exceedsWholeWalkKeeperBudget(cs []diskKeyCandidate) bool {
	return len(cs) > maxKeeperWalkCount
}
