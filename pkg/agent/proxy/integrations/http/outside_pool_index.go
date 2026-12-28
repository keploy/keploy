package http

import (
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

const maxOutsidePoolCacheStores = 16

var outsidePoolIndexBuilds atomic.Int64

// OutsidePoolIndexBuildCount returns the monotonic count of outside-of-test
// HTTP pool index builds (used by tests to prove 1,000 start-up calls build
// the index once and never rebuild on keeping-door consumes).
func OutsidePoolIndexBuildCount() int64 { return outsidePoolIndexBuilds.Load() }

// outsidePoolEntry caches the outside-of-test HTTP pool for one
// OutsidePoolRevision(models.HTTP). Multi-recording buckets are ordered by
// recordedBefore (record time ascending, tie-broken by Name) — never by the
// caller-handed list position (which is newest-first in gaps) — and entries
// are never dropped on keeping-door consumes (MarkMockAsUsed /
// UpdateUnFilteredMock). Delete-door consumes are filtered per bucket via
// filterOutsideBucket, while keeping-door serves advance keptOrder so repeated
// polls walk 1, 2, 3, 3... at start and 3, 3, 3, 3 in gaps for every mock
// lifetime (ConsumeCursorSaturate, ConsumeReuse/config, DisableStatefulMocks,
// and non-exact-body heartbeats).
type outsidePoolEntry struct {
	rev               uint64
	ok                bool
	allRaw            []*models.Mock
	ahead             []*models.Mock
	byPathOne         map[string]map[string]*models.Mock
	byPathMulti       map[string]map[string][]*models.Mock
	byRedacted        map[string][]*models.Mock
	piiMasked         []*models.Mock
	unparsed          []*models.Mock
	hasOpenAtStop     bool
	hasMultiBootEpoch bool
	indexed           bool

	// keptUsed tracks keeping-door serves (and gapOrder descending suffixes)
	// so multi-recording buckets serve un-used recordings in recordedBefore
	// order first, then keeping-door-used recordings newest-served-first
	// (1, 2, 3, 3... at app start and 3, 3, 3, 3 in gaps). Single-recording
	// buckets never lock keptMu (zero overhead on 100k distinct start-up paths).
	keptUsed      atomic.Bool
	keptMu        sync.RWMutex
	keptSeq       uint64
	keptOrder     map[string]uint64
	exactCursors  map[string]map[string]*integrations.ExactKeyCursor
	lastKeptByKey map[string]map[string]*models.Mock

	// exactPickMu guards per-bucket in-flight reservations and uniform ranking
	// header flags so 200 concurrent callers pick distinct indices in O(1)
	// without colliding on h.claim.
	exactPickMu         sync.Mutex
	exactInFlight       map[string]map[int]struct{}
	exactUniformHdrs    map[string]bool
	exactUniformConsume map[string]bool

	idOnce sync.Once
	byID   map[string][]*models.Mock

	primaryOnce sync.Once
	primaryList []*models.Mock
}

func (e *outsidePoolEntry) noteKeepingServe(db integrations.MockMemDb, m *models.Mock) {
	if e == nil || m == nil || m.Name == "" {
		return
	}
	// If the store spent m through a delete door, filterOutsideBucket drops it
	// directly; only record keeping-door serves that remain in the pool.
	if sg, ok := db.(integrations.StagingGenerations); ok && sg.MockSpent(m.Name) {
		return
	}
	if sr, ok := db.(integrations.SpentReader); ok && sr.Spent(m) {
		return
	}
	e.keptMu.Lock()
	if e.keptOrder == nil {
		e.keptOrder = make(map[string]uint64, 8)
	}
	e.keptSeq++
	e.keptOrder[m.Name] = e.keptSeq
	if method, path, ok := fastIndexedRequest(m); ok {
		if e.lastKeptByKey == nil {
			e.lastKeptByKey = make(map[string]map[string]*models.Mock, 4)
		}
		byP := e.lastKeptByKey[method]
		if byP == nil {
			byP = make(map[string]*models.Mock, 4)
			e.lastKeptByKey[method] = byP
		}
		byP[path] = m
	}
	e.keptUsed.Store(true)
	e.keptMu.Unlock()
}

// exactCursorForBucket returns the per-revision ExactKeyCursor bound to the
// immutable (method, path) slice in e.byPathMulti.
func (e *outsidePoolEntry) exactCursorForBucket(method, path string) *integrations.ExactKeyCursor {
	if e == nil {
		return nil
	}
	e.keptMu.RLock()
	if m := e.exactCursors[method]; m != nil {
		if cur := m[path]; cur != nil {
			e.keptMu.RUnlock()
			return cur
		}
	}
	e.keptMu.RUnlock()

	e.keptMu.Lock()
	defer e.keptMu.Unlock()
	if e.exactCursors == nil {
		e.exactCursors = make(map[string]map[string]*integrations.ExactKeyCursor, 4)
	}
	byP := e.exactCursors[method]
	if byP == nil {
		byP = make(map[string]*integrations.ExactKeyCursor, 4)
		e.exactCursors[method] = byP
	}
	cur := byP[path]
	if cur == nil {
		cur = &integrations.ExactKeyCursor{}
		byP[path] = cur
	}
	return cur
}

func (e *outsidePoolEntry) lastKeptForBucket(method, path string) *models.Mock {
	if e == nil || !e.keptUsed.Load() {
		return nil
	}
	e.keptMu.RLock()
	var m *models.Mock
	if byP := e.lastKeptByKey[method]; byP != nil {
		m = byP[path]
	}
	e.keptMu.RUnlock()
	return m
}

func (e *outsidePoolEntry) wasKeptServed(name string) bool {
	if e == nil || name == "" || !e.keptUsed.Load() {
		return false
	}
	e.keptMu.RLock()
	seq := e.keptOrder[name]
	e.keptMu.RUnlock()
	return seq > 0
}

func (e *outsidePoolEntry) tryReserveExactIdx(bucketKey string, idx int) bool {
	if e == nil || idx < 0 {
		return false
	}
	e.exactPickMu.Lock()
	defer e.exactPickMu.Unlock()
	if e.exactInFlight == nil {
		e.exactInFlight = make(map[string]map[int]struct{}, 4)
	}
	bm := e.exactInFlight[bucketKey]
	if bm == nil {
		bm = make(map[int]struct{}, 8)
		e.exactInFlight[bucketKey] = bm
	}
	if _, busy := bm[idx]; busy {
		return false
	}
	bm[idx] = struct{}{}
	return true
}

func (e *outsidePoolEntry) isExactIdxInFlight(bucketKey string, idx int) bool {
	if e == nil || idx < 0 {
		return false
	}
	e.exactPickMu.Lock()
	_, busy := e.exactInFlight[bucketKey][idx]
	e.exactPickMu.Unlock()
	return busy
}

func (e *outsidePoolEntry) releaseExactIdx(bucketKey string, idx int) {
	if e == nil || idx < 0 {
		return
	}
	e.exactPickMu.Lock()
	if bm := e.exactInFlight[bucketKey]; bm != nil {
		delete(bm, idx)
	}
	e.exactPickMu.Unlock()
}

// isOutsideUniformHeaderKey reports whether hk can affect exact/ranking or
// request-meaning header selection (everything except host, content-length,
// keploy* transport headers, and non-ranking trace/date headers).
func isOutsideUniformHeaderKey(hk string) (string, bool) {
	lk := strings.ToLower(hk)
	if lk == "host" || lk == "content-length" || strings.HasPrefix(lk, "keploy") || isNonRankingHeader(lk) {
		return "", false
	}
	return lk, true
}

func sameOutsideUniformHeaders(ref map[string]string, refEntries []rankingHeaderEntry, b map[string]string) bool {
	for k, bv := range b {
		lk, ok := isOutsideUniformHeaderKey(k)
		if !ok {
			continue
		}
		if rv, exists := ref[lk]; !exists || rv != bv {
			return false
		}
	}
	for _, e := range refEntries {
		if bv, ok := b[e.origKey]; ok {
			if bv != e.val {
				return false
			}
			continue
		}
		found := false
		for k, bv := range b {
			if strings.ToLower(k) == e.lower {
				if bv != e.val {
					return false
				}
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func (e *outsidePoolEntry) hasUniformRankingHeaders(bucketKey string, bucket []*models.Mock) bool {
	if e == nil || len(bucket) <= 1 {
		return true
	}
	e.exactPickMu.Lock()
	if v, ok := e.exactUniformHdrs[bucketKey]; ok {
		e.exactPickMu.Unlock()
		return v
	}
	e.exactPickMu.Unlock()

	uniform := true
	first := bucket[0]
	if first == nil || first.Spec.HTTPReq == nil {
		uniform = false
	} else {
		h0 := first.Spec.HTTPReq.Header
		ref := make(map[string]string, len(h0))
		refEntries := make([]rankingHeaderEntry, 0, len(h0))
		for k, v := range h0 {
			lk, ok := isOutsideUniformHeaderKey(k)
			if !ok {
				continue
			}
			if prev, dup := ref[lk]; dup {
				if prev != v {
					uniform = false
					break
				}
				continue
			}
			ref[lk] = v
			refEntries = append(refEntries, rankingHeaderEntry{origKey: k, lower: lk, val: v})
		}
		if uniform {
			for _, m := range bucket[1:] {
				if m == nil || m.Spec.HTTPReq == nil || !sameOutsideUniformHeaders(ref, refEntries, m.Spec.HTTPReq.Header) {
					uniform = false
					break
				}
			}
		}
	}

	e.exactPickMu.Lock()
	if e.exactUniformHdrs == nil {
		e.exactUniformHdrs = make(map[string]bool, 4)
	}
	e.exactUniformHdrs[bucketKey] = uniform
	e.exactPickMu.Unlock()
	return uniform
}

func (e *outsidePoolEntry) hasUniformConsumeMode(bucketKey string, bucket []*models.Mock) bool {
	if e == nil || len(bucket) <= 1 {
		return true
	}
	e.exactPickMu.Lock()
	if v, ok := e.exactUniformConsume[bucketKey]; ok {
		e.exactPickMu.Unlock()
		return v
	}
	e.exactPickMu.Unlock()

	uniform := true
	first := bucket[0]
	if first == nil {
		uniform = false
	} else {
		cm := first.TestModeInfo.Consume
		for _, m := range bucket[1:] {
			if m == nil || m.TestModeInfo.Consume != cm {
				uniform = false
				break
			}
		}
	}

	e.exactPickMu.Lock()
	if e.exactUniformConsume == nil {
		e.exactUniformConsume = make(map[string]bool, 4)
	}
	e.exactUniformConsume[bucketKey] = uniform
	e.exactPickMu.Unlock()
	return uniform
}

func (e *outsidePoolEntry) orderOutsideBucket(db integrations.MockMemDb, bucket []*models.Mock) []*models.Mock {
	live := filterOutsideBucket(db, bucket)
	if len(live) <= 1 || !e.keptUsed.Load() {
		return live
	}
	e.keptMu.RLock()
	if len(e.keptOrder) == 0 {
		e.keptMu.RUnlock()
		return live
	}
	anyUsed := false
	for _, m := range live {
		if m != nil && m.Name != "" && e.keptOrder[m.Name] > 0 {
			anyUsed = true
			break
		}
	}
	if !anyUsed {
		e.keptMu.RUnlock()
		return live
	}
	unused := make([]*models.Mock, 0, len(live))
	type usedItem struct {
		m   *models.Mock
		seq uint64
	}
	used := make([]usedItem, 0, len(live))
	for _, m := range live {
		if m != nil && m.Name != "" {
			if seq := e.keptOrder[m.Name]; seq > 0 {
				used = append(used, usedItem{m: m, seq: seq})
				continue
			}
		}
		unused = append(unused, m)
	}
	e.keptMu.RUnlock()
	if len(used) > 1 {
		sort.SliceStable(used, func(i, j int) bool {
			return used[i].seq > used[j].seq
		})
	}
	for _, u := range used {
		unused = append(unused, u.m)
	}
	return unused
}

func (e *outsidePoolEntry) pathBucket(method, path string) []*models.Mock {
	if m := e.byPathMulti[method]; m != nil {
		if bucket := m[path]; len(bucket) > 0 {
			return bucket
		}
	}
	if o := e.byPathOne[method]; o != nil {
		if mk := o[path]; mk != nil {
			return []*models.Mock{mk}
		}
	}
	return nil
}

func (e *outsidePoolEntry) idBucket(method, path string) []*models.Mock {
	e.idOnce.Do(func() {
		primary := e.primary()
		byID := make(map[string][]*models.Mock, len(primary))
		for _, m := range primary {
			mm, mp, parsed := fastIndexedRequest(m)
			if !parsed {
				continue
			}
			ik := idKey(mm, mp)
			byID[ik] = append(byID[ik], m)
		}
		for _, bucket := range byID {
			if len(bucket) > 1 {
				sort.SliceStable(bucket, func(i, j int) bool {
					return recordedBefore(bucket[i], bucket[j])
				})
			}
		}
		e.byID = byID
	})
	return e.byID[idKey(method, path)]
}

func (e *outsidePoolEntry) primary() []*models.Mock {
	e.primaryOnce.Do(func() {
		p := filterHTTPPrimary(e.allRaw)
		if len(p) > 1 {
			sorted := make([]*models.Mock, len(p))
			copy(sorted, p)
			sort.SliceStable(sorted, func(i, j int) bool {
				return recordedBefore(sorted[i], sorted[j])
			})
			p = sorted
		}
		e.primaryList = p
	})
	return e.primaryList
}

// fastIndexedRequest extracts (method, path) without url.Parse allocations for
// plain ASCII http(s)://host/path URLs, falling back to indexedRequest for
// URLs carrying queries, fragments, escapes, or non-standard syntax.
func fastIndexedRequest(m *models.Mock) (string, string, bool) {
	if m == nil || m.Kind != models.Kind(models.HTTP) || m.Spec.HTTPReq == nil {
		return "", "", false
	}
	raw := m.Spec.HTTPReq.URL
	if raw == "" {
		return indexedRequest(m)
	}
	start := 0
	if strings.HasPrefix(raw, "http://") {
		start = len("http://")
	} else if strings.HasPrefix(raw, "https://") {
		start = len("https://")
	} else if raw[0] != '/' {
		return indexedRequest(m)
	}
	if strings.ContainsAny(raw, "?#%\\@ \t\r\n") {
		return indexedRequest(m)
	}
	if start > 0 {
		slash := strings.IndexByte(raw[start:], '/')
		if slash < 0 {
			return string(m.Spec.HTTPReq.Method), "", true
		}
		return string(m.Spec.HTTPReq.Method), raw[start+slash:], true
	}
	return string(m.Spec.HTTPReq.Method), raw, true
}

type outsidePoolCacheKey struct {
	key        any
	structural bool
}

type outsidePoolPendingKey struct {
	key        any
	rev        uint64
	structural bool
}

type pendingOutsidePoolBuild struct {
	done  chan struct{}
	entry *outsidePoolEntry
}

type outsidePoolCache struct {
	mu      sync.RWMutex
	byDB    map[outsidePoolCacheKey]*outsidePoolEntry
	pending map[outsidePoolPendingKey]*pendingOutsidePoolBuild
}

// outsidePoolRestageSlot gives each (cache, key) pair its own WhenRestaged
// registration slot so multiple wrappers sharing one underlying store never
// overwrite each other's release hooks.
type outsidePoolRestageSlot struct {
	c   *outsidePoolCache
	key any
}

func (c *outsidePoolCache) release(key any) {
	c.mu.Lock()
	delete(c.byDB, outsidePoolCacheKey{key: key, structural: false})
	delete(c.byDB, outsidePoolCacheKey{key: key, structural: true})
	c.mu.Unlock()
}

// OutsidePoolCacheLen reports the number of stores currently cached in h's
// outside-of-test pool cache (read-only test helper for per-set drop proofs).
func (h *HTTP) OutsidePoolCacheLen() int { return h.outsidePoolIx.entryCount() }

func (c *outsidePoolCache) entryCount() int {
	c.mu.RLock()
	n := len(c.byDB)
	c.mu.RUnlock()
	return n
}

func buildOutsidePoolEntry(db, base integrations.MockMemDb, rev uint64, pool, ahead []*models.Mock, ok bool) *outsidePoolEntry {
	outsidePoolIndexBuilds.Add(1)
	e := &outsidePoolEntry{
		rev:    rev,
		ok:     ok,
		allRaw: pool,
		ahead:  ahead,
	}
	if !ok || len(pool) == 0 {
		e.indexed = true
		return e
	}
	e.byPathOne = make(map[string]map[string]*models.Mock, 4)
	for _, m := range pool {
		if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
			continue
		}
		if ep := m.Spec.Metadata[models.BootEpochMetadataKey]; ep != "" && ep != "0" {
			e.hasMultiBootEpoch = true
		}
		if isOpenAtStop(m) {
			e.hasOpenAtStop = true
			continue
		}
		if isExpectContinueRefused(m) {
			continue
		}
		method, path, parsed := fastIndexedRequest(m)
		if !parsed {
			e.unparsed = append(e.unparsed, m)
			continue
		}
		oneByPath := e.byPathOne[method]
		if oneByPath == nil {
			// Pre-size directly to len(pool) so 100,000 distinct start-up
			// endpoints avoid 7 Go map growth rehashes.
			oneByPath = make(map[string]*models.Mock, len(pool))
			e.byPathOne[method] = oneByPath
		}
		if e.byPathMulti != nil {
			if multiByPath := e.byPathMulti[method]; multiByPath != nil {
				if existing := multiByPath[path]; existing != nil {
					multiByPath[path] = append(existing, m)
					goto checkRedacted
				}
			}
		}
		if prev, exists := oneByPath[path]; exists {
			if e.byPathMulti == nil {
				e.byPathMulti = make(map[string]map[string][]*models.Mock, 4)
			}
			multiByPath := e.byPathMulti[method]
			if multiByPath == nil {
				multiByPath = make(map[string][]*models.Mock, 16)
				e.byPathMulti[method] = multiByPath
			}
			multiByPath[path] = []*models.Mock{prev, m}
			delete(oneByPath, path)
		} else {
			oneByPath[path] = m
		}
	checkRedacted:
		if hasURLRedaction() && pathHasRedactedSegment(m) {
			if e.byRedacted == nil {
				e.byRedacted = map[string][]*models.Mock{}
			}
			rk := redactedPathKey(method, strings.Count(rawURLPathOnly(m.Spec.HTTPReq.URL), "/"))
			e.byRedacted[rk] = append(e.byRedacted[rk], m)
		}
		if mockMayHaveMaskedURL(m) {
			e.piiMasked = append(e.piiMasked, m)
		}
	}
	usedReader, hasUsedReader := db.(integrations.OutsideUsedBetweenReader)
	if !hasUsedReader && base != nil {
		usedReader, hasUsedReader = base.(integrations.OutsideUsedBetweenReader)
	}
	claimedReader, hasClaimedReader := db.(integrations.PoolOwnedClaimedReader)
	if !hasClaimedReader && base != nil {
		claimedReader, hasClaimedReader = base.(integrations.PoolOwnedClaimedReader)
	}
	for _, multiByPath := range e.byPathMulti {
		for _, bucket := range multiByPath {
			// Seed keptOrder strictly from the store's consumedBetween and
			// poolOwnedClaimed state (never inferred from timestamp order)
			// BEFORE sorting bucket in ascending recordedBefore order. Because
			// gapOrder places consumedBetween entries newest-used-first, walking
			// backward assigns the highest keptSeq to the newest-used recording
			// while leaving every unused recording untouched.
			if hasUsedReader || hasClaimedReader {
				for i := len(bucket) - 1; i >= 0; i-- {
					if mk := bucket[i]; mk != nil && mk.Name != "" &&
						((hasUsedReader && usedReader.OutsideUsedBetween(mk.Name)) ||
							(hasClaimedReader && claimedReader.PoolOwnedClaimed(mk.Name))) {
						if e.keptOrder == nil {
							e.keptOrder = make(map[string]uint64, len(bucket))
						}
						e.keptSeq++
						e.keptOrder[mk.Name] = e.keptSeq
						e.keptUsed.Store(true)
					}
				}
			}
			sort.SliceStable(bucket, func(i, j int) bool {
				return recordedBefore(bucket[i], bucket[j])
			})
		}
	}
	e.indexed = true
	return e
}

// lookup returns the outside-of-test HTTP pool snapshot for db, caching by
// integrations.OutsidePoolRevision(db, models.HTTP) keyed on base (or db when
// base is nil). When db exposes no keepable revision (e.g. unit-test stubs or
// a moved heldScope), it reads OutsideTestPool directly without caching.
func (c *outsidePoolCache) lookup(base, db integrations.MockMemDb) *outsidePoolEntry {
	return c.lookupMode(base, db, false)
}

// lookupStructural is like lookup but keys on OutsidePoolStructuralRevision
// (ignoring off-heap AdmitServedMock bumps) for giant-cohort callers that only
// inspect ahead recordings and never serve the giant route from otSnap.
func (c *outsidePoolCache) lookupStructural(base, db integrations.MockMemDb) *outsidePoolEntry {
	return c.lookupMode(base, db, true)
}

func (c *outsidePoolCache) lookupMode(base, db integrations.MockMemDb, structural bool) *outsidePoolEntry {
	if db == nil {
		return nil
	}
	if t, ok := db.(integrations.TrackerAheadTeller); ok && t.TrackerAhead() {
		return &outsidePoolEntry{ok: false, indexed: true}
	}
	readRev := func() (uint64, bool) {
		if structural {
			return integrations.OutsidePoolStructuralRevision(db, models.HTTP)
		}
		return integrations.OutsidePoolRevision(db, models.HTTP)
	}
	rev, hasRev := readRev()
	if !hasRev || rev == 0 || !integrations.KeptGeneration(rev) {
		pool, ahead, ok := integrations.OutsideTestPool(db, models.HTTP)
		if !ok {
			return &outsidePoolEntry{ok: false, indexed: true}
		}
		return &outsidePoolEntry{
			ok:      true,
			allRaw:  pool,
			ahead:   ahead,
			indexed: false,
		}
	}
	key := any(base)
	if key == nil {
		key = any(db)
	}
	ckey := outsidePoolCacheKey{key: key, structural: structural}
	pkey := outsidePoolPendingKey{key: key, rev: rev, structural: structural}
	for {
		c.mu.RLock()
		cur := c.byDB[ckey]
		c.mu.RUnlock()
		if cur != nil && cur.rev == rev {
			return cur
		}

		c.mu.Lock()
		if cur = c.byDB[ckey]; cur != nil && cur.rev == rev {
			c.mu.Unlock()
			return cur
		}
		if p := c.pending[pkey]; p != nil {
			c.mu.Unlock()
			<-p.done
			if p.entry != nil {
				return p.entry
			}
			// Leader panicked or saw revision move; re-check current rev.
			afterRev, afterOK := readRev()
			if !afterOK || afterRev == 0 || !integrations.KeptGeneration(afterRev) {
				pool, ahead, ok := integrations.OutsideTestPool(db, models.HTTP)
				if !ok {
					return &outsidePoolEntry{ok: false, indexed: true}
				}
				return &outsidePoolEntry{ok: true, allRaw: pool, ahead: ahead, indexed: false}
			}
			rev = afterRev
			pkey.rev = rev
			continue
		}
		p := &pendingOutsidePoolBuild{done: make(chan struct{})}
		if c.pending == nil {
			c.pending = make(map[outsidePoolPendingKey]*pendingOutsidePoolBuild, 2)
		}
		c.pending[pkey] = p
		c.mu.Unlock()

		// Arm per-key restage / close release before reading (outside c.mu) so
		// a concurrent restage or Close cannot slip past our write without
		// dropping this entry, and multiple wrappers sharing one root store
		// never collide on the same WhenRestaged slot.
		hookTarget := base
		if hookTarget == nil {
			hookTarget = db
		}
		var evicted atomic.Bool
		integrations.WhenRestaged(hookTarget, outsidePoolRestageSlot{c: c, key: key}, func() {
			evicted.Store(true)
			c.release(key)
		})

		var entry *outsidePoolEntry
		func() {
			defer func() {
				canPublish := false
				if entry != nil && !evicted.Load() {
					if afterRev, afterOK := readRev(); afterOK && afterRev == rev {
						canPublish = true
					}
				}
				c.mu.Lock()
				if entry != nil {
					p.entry = entry
					if canPublish && !evicted.Load() {
						if c.byDB == nil || len(c.byDB) >= maxOutsidePoolCacheStores {
							c.byDB = make(map[outsidePoolCacheKey]*outsidePoolEntry, 4)
						}
						c.byDB[ckey] = entry
					}
				}
				if c.pending[pkey] == p {
					delete(c.pending, pkey)
				}
				close(p.done)
				c.mu.Unlock()
			}()
			pool, ahead, ok := integrations.OutsideTestPool(db, models.HTTP)
			entry = buildOutsidePoolEntry(db, base, rev, pool, ahead, ok)
		}()
		return entry
	}
}

func partitionByDest(mocks []*models.Mock, liveDest destination) (sameHost, otherHost []*models.Mock) {
	for _, m := range mocks {
		if sameDestination(liveDest, recordedDestination(m)) {
			sameHost = append(sameHost, m)
		} else {
			otherHost = append(otherHost, m)
		}
	}
	return sameHost, otherHost
}

// filterOutsideBucket drops recordings already consumed through a delete door
// (StagingGenerations.MockSpent) or marked spent by KeptForRepeats
// (integrations.WithoutSpent) without ever dropping keeping-door uses
// (MarkMockAsUsed / UpdateUnFilteredMock).
func filterOutsideBucket(db integrations.MockMemDb, bucket []*models.Mock) []*models.Mock {
	if len(bucket) == 0 {
		return nil
	}
	sr, hasSR := db.(integrations.SpentReader)
	sg, hasSG := db.(integrations.StagingGenerations)
	if !hasSR && !hasSG {
		return bucket
	}
	out := bucket
	for i, m := range bucket {
		spent := false
		if m != nil {
			if hasSR && sr.Spent(m) {
				spent = true
			} else if hasSG && m.Name != "" && sg.MockSpent(m.Name) {
				spent = true
			}
		}
		if !spent {
			if len(out) != len(bucket) {
				out = append(out, m)
			}
			continue
		}
		if len(out) == len(bucket) {
			out = append(make([]*models.Mock, 0, len(bucket)), bucket[:i]...)
		}
	}
	return out
}
