package mocknoise

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/models"
)

const (
	defaultLearnCollectMaxTotalRecordings = 50000
	defaultLearnCollectMaxShapes          = 4096
	defaultLearnCollectMaxPerShape        = 512
	defaultLearnCollectMaxValOwners       = 100000
	defaultLearnCollectMaxFieldsPerRec    = 256
	defaultLearnCollectMaxValueBytes      = maxLearnValueBytes
	defaultLearnCollectMaxBodyBytes       = 1 << 20  // 1 MiB per recording
	defaultLearnCollectMaxTotalBytes      = 32 << 20 // 32 MiB unified budget over valOwners + fieldVals + entries
	maxLearnCollectCacheEntriesPerSet     = 16
	learnCollectMapEntryOverheadBytes     = 64
	learnCollectRecEntryOverheadBytes     = 128
)

// LearnCollectSource iterates every recording in the current test set
// (used, unused, masked, off-heap, per-test, pause, session, and startup)
// without filtering by the active test window.
//
// Returning whole=false or err!=nil marks the scan incomplete (complete=false).
// Transient load or incomplete range results are never cached permanently.
type LearnCollectSource func(visit func(name string, load func() (*models.Mock, error)) bool) (whole bool, err error)

// LearnCollectFields extracts one recording's comparable request body,
// optional pre-parsed JSONBody, and field values via emitField(path, val).
// CollectForLearn trusts only the parser's own splitter here (no custom
// base64/hex/depth decoder): whatever Fields does not split is ONE value.
//
// Returning truncated=true or ok=false forces complete=false so no internal
// cap, cut value, or decode error can ever silently return complete=true.
type LearnCollectFields func(m *models.Mock, emitField func(path, val string)) (body []byte, jsonBody *JSONBody, truncated bool, ok bool)

// LearnCollectMatch classifies one same-shape recording against the live call.
// Optional: when nil, exactMatch and newIDOnlyMatch default to false and
// otherFieldVals reuses the read-only cached field values extracted during the
// set scan.
type LearnCollectMatch func(m *models.Mock, recBody []byte, recJSON *JSONBody) (exactMatch bool, newIDOnlyMatch bool, otherFieldVals map[string]string)

// LearnCollectRequest configures mocknoise.CollectForLearn so every protocol
// integration shares one placement (delegating to existing models.WindowSchedule,
// models.PlaceOf, models.IsAnswerPlaced, models.WindowBound, and
// models.Mock.RecordedAsState), singleflight scan, single unified byte budget,
// and fail-closed completeness engine while supplying only two small callbacks:
// ShapeOf ("is it my shape") and Fields ("give me its fields").
type LearnCollectRequest struct {
	// Ctx is the optional caller context. When cancelled, this caller returns
	// complete=false promptly while LearnSetCache's detached singleflight load
	// continues undisturbed for peer waiters.
	Ctx context.Context
	// Engine supplies the default per-set cache when Cache and SetCache are nil.
	Engine *Engine
	// SetCache optionally supplies the shared store-scoped LearnSetCache
	// (e.g. from integrations.LearnSetCacheFor) directly.
	SetCache *LearnSetCache
	// Cache optionally overrides Engine's cache. Backed by LearnSetCache; drops
	// all snapshots from previous sets whenever SetGen advances (or on Reset()).
	Cache *LearnCollectCache

	// SetGen identifies the current test set generation. Advancing SetGen drops
	// the previous set's snapshot immediately. SetGen == 0 performs an uncached
	// single-call scan (never shares state across calls).
	SetGen uint64
	// Kind is the protocol mock kind being collected.
	Kind models.Kind
	// CacheNamespace disambiguates distinct parsers that share a models.Kind
	// (such as models.GENERIC protocols: hbase, pulsar, aerospike, couchbase,
	// memcached, zookeeper, mssql) so their snapshots never collide.
	CacheNamespace string
	// Scope is the active replay scope (ScopeBeforeFirstTest, ScopeOpenTest,
	// ScopePresentPause). ScopeBeforeFirstTest immediately returns (nil, false).
	Scope LearnScope
	// ShapeKey is the target shape key for this live call.
	ShapeKey string

	// Recording-fact window bounds used with existing models.WindowSchedule /
	// models.PlaceOf / models.EdgeOwner placement without parser guesswork.
	WindowSchedule  *models.WindowSchedule
	CurrentStart    time.Time
	CurrentEnd      time.Time
	FirstTestStart  time.Time
	CurrentTestCase string

	// OriginMissing signals that origin/inbound data is absent; CollectForLearn
	// returns (nil, false) immediately without scanning so LearnServe returns
	// LearnServeNotMine and normal replay serves without refusing.
	OriginMissing bool

	// IsReadCall reports whether the current live call is an idempotent read.
	// Only reads may mark used recordings reusable=true; writes NEVER mark
	// used recordings from other tests or other pauses reusable.
	IsReadCall bool

	// IsUsed reports whether m has already been consumed in this replay pass.
	// When nil, recordings default to unused (false).
	IsUsed func(m *models.Mock) bool

	// Source ranges all recordings in the current set (required unless Loader is set).
	Source LearnCollectSource
	// Loader optionally supplies a context-aware LearnSetLoader (e.g. from
	// integrations.RangeAllRecordedSetLoader) executed on LearnSetCache's
	// detached context. When nil, Source is wrapped into a LearnSetLoader.
	Loader LearnSetLoader
	// ShapeOf ("is it my shape") returns the canonical shape key for m and
	// ok=true when m belongs to this parser's learnable shape space (required).
	// REQUEST-ONLY: m is a projected copy (responses and spilled hydrators
	// stripped by ProjectLearnSetMock); ShapeOf must inspect only request/metadata
	// fields (never response payloads such as Redis ECHO replies).
	ShapeOf func(m *models.Mock) (shapeKey string, ok bool)
	// Fields ("give me its fields") extracts body + fields for m (required).
	// REQUEST-ONLY: m is a projected copy with responses stripped.
	Fields LearnCollectFields
	// MatchLive optionally computes exactMatch/newIDOnlyMatch/otherFieldVals
	// for recordings in req.ShapeKey.
	// REQUEST-ONLY: m is a projected copy with responses stripped.
	MatchLive LearnCollectMatch
	// Resolve loads the real, unprojected recording (with its in-memory response
	// payloads or live spilled response hydrator preserved) by mock name lazily
	// for each candidate reaching FinalGate until one passes (and once for the
	// Tier 5 guarded-learning winner). Callers must bind Resolve to the same set
	// generation as Source/Loader/SetCache.
	//
	// Because CollectForLearn stores only request-only projected copies in
	// LearnSetCache/LearnCollectCache (including on SetGen == 0), LearnServe
	// fails closed with LearnServeRefuse (DenyResolveFailed) whenever Resolve is
	// nil or returns (nil, false) or a mock with a mismatched Name.
	Resolve func(name string) (*models.Mock, bool)

	// Optional bounded cap overrides (0 uses safe bounded defaults; negative
	// values fail closed with complete=false).
	// MaxTotalBytes (plus legacy aliases MaxTotalBodyBytes / MaxTotalFieldBytes)
	// sets ONE unified byte budget over valOwners, fieldVals, and entries
	// together; exceeding it returns complete=false and drops everything.
	MaxTotalRecordings int
	MaxShapes          int
	MaxPerShape        int
	MaxValOwners       int
	MaxFieldsPerRec    int
	MaxValueBytes      int
	MaxBodyBytes       int
	MaxTotalBytes      int
	MaxTotalBodyBytes  int
	MaxTotalFieldBytes int
}

type learnCollectCaps struct {
	maxTotal        int
	maxShapes       int
	maxPerShape     int
	maxValOwners    int
	maxFieldsPerRec int
	maxValBytes     int
	maxBodyBytes    int
	maxTotalBytes   int
}

type learnValOwner struct {
	name  string
	seq   uint32
	multi bool
}

// learnCollectEntry holds ONLY finished, unchangeable values in the per-set
// cache ((c)): never a shared mutable *JSONBody.
type learnCollectEntry struct {
	mock      *models.Mock
	body      []byte
	hasJSON   bool
	fieldVals map[string]string
}

type learnCollectBucket struct {
	entries  []learnCollectEntry
	complete bool
}

type learnCollectSnapshot struct {
	complete          bool
	valOwnersComplete bool
	shapesComplete    bool
	buckets           map[string]*learnCollectBucket
	valOwners         map[string]learnValOwner
}

type learnCollectDerivedKey struct {
	key  LearnSetCacheKey
	caps learnCollectCaps
}

type learnCollectCappedKey struct {
	key  LearnSetCacheKey
	caps learnCollectCaps
}

type learnCollectDerivedEntry struct {
	setSnap     *LearnSetSnapshot
	approxBytes int64
	once        sync.Once
	snap        *learnCollectSnapshot
}

type learnCollectGenStore struct {
	gen    uint64
	closed atomic.Bool
}

func (s *learnCollectGenStore) RecordedSetGen() (uint64, bool) {
	if s == nil || s.closed.Load() || s.gen == 0 {
		return 0, false
	}
	return s.gen, true
}

func (s *learnCollectGenStore) StagingEpoch() (uint64, bool) { return 0, false }
func (s *learnCollectGenStore) RulesGen() uint64             { return 0 }
func (s *learnCollectGenStore) KeptGen(gen uint64) bool {
	return s != nil && !s.closed.Load() && gen != 0 && gen == s.gen
}
func (s *learnCollectGenStore) WhenRestaged(any, func()) bool {
	return s != nil && !s.closed.Load()
}

type learnCollectGenSlot struct {
	gen      uint64
	store    *learnCollectGenStore
	setCache *LearnSetCache

	mu           sync.Mutex
	closed       bool
	derived      map[learnCollectDerivedKey]*learnCollectDerivedEntry
	derivedOrder []learnCollectDerivedKey
	derivedBytes int64
	reserved     map[learnCollectDerivedKey]int
	capped       map[learnCollectCappedKey]struct{}
}

func newLearnCollectGenSlot(gen uint64) *learnCollectGenSlot {
	st := &learnCollectGenStore{gen: gen}
	return &learnCollectGenSlot{
		gen:      gen,
		store:    st,
		setCache: NewLearnSetCacheWithLimits(st, LearnSetCacheLimits{MaxKeys: maxLearnCollectCacheEntriesPerSet}),
	}
}

func (s *learnCollectGenSlot) close() {
	if s == nil {
		return
	}
	s.store.closed.Store(true)
	s.mu.Lock()
	s.closed = true
	s.derived = nil
	s.derivedOrder = nil
	s.derivedBytes = 0
	s.reserved = nil
	s.capped = nil
	sc := s.setCache
	s.mu.Unlock()
	if sc != nil {
		sc.Reset()
	}
}

// reserveDerivedSlot atomically checks and reserves one namespace slot before
// calling slot.setCache.GetOrLoad so concurrent 16th/17th namespaces cannot
// both scan and evict an earlier namespace.
func (s *learnCollectGenSlot) reserveDerivedSlot(key LearnSetCacheKey, caps learnCollectCaps) (func(), bool) {
	if s == nil {
		return nil, false
	}
	dkey := learnCollectDerivedKey{key: key, caps: caps}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, false
	}
	if _, exists := s.derived[dkey]; exists {
		return func() {}, true
	}
	if s.reserved[dkey] > 0 {
		s.reserved[dkey]++
	} else {
		if len(s.derived)+len(s.reserved) >= maxLearnCollectCacheEntriesPerSet {
			return nil, false
		}
		if s.reserved == nil {
			s.reserved = make(map[learnCollectDerivedKey]int, 4)
		}
		s.reserved[dkey] = 1
	}
	released := false
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if released || s.closed || s.reserved == nil {
			return
		}
		released = true
		if n := s.reserved[dkey]; n <= 1 {
			delete(s.reserved, dkey)
		} else {
			s.reserved[dkey] = n - 1
		}
	}, true
}

func (s *learnCollectGenSlot) isCapped(key LearnSetCacheKey, caps learnCollectCaps) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	_, ok := s.capped[learnCollectCappedKey{key: key, caps: caps}]
	return ok
}

func (s *learnCollectGenSlot) markCapped(key LearnSetCacheKey, caps learnCollectCaps) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	if s.capped == nil {
		s.capped = make(map[learnCollectCappedKey]struct{}, 4)
	}
	if len(s.capped) < maxLearnCollectCacheEntriesPerSet {
		s.capped[learnCollectCappedKey{key: key, caps: caps}] = struct{}{}
	}
}

func (s *learnCollectGenSlot) getOrBuildDerived(
	key LearnSetCacheKey,
	setSnap *LearnSetSnapshot,
	req LearnCollectRequest,
	caps learnCollectCaps,
) *learnCollectSnapshot {
	if s == nil || setSnap == nil {
		return &learnCollectSnapshot{complete: false}
	}
	snapBytes := setSnap.ByteSize()
	if snapBytes < 0 {
		snapBytes = 0
	}
	dkey := learnCollectDerivedKey{key: key, caps: caps}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return &learnCollectSnapshot{complete: false}
	}
	if s.derived == nil {
		s.derived = make(map[learnCollectDerivedKey]*learnCollectDerivedEntry, 4)
	}
	entry, exists := s.derived[dkey]
	if exists && entry.setSnap == setSnap {
		s.mu.Unlock()
	} else {
		if exists {
			s.derivedBytes -= entry.approxBytes
			delete(s.derived, dkey)
			s.derivedOrder = removeDerivedOrderKey(s.derivedOrder, dkey)
		} else if len(s.derived) >= maxLearnCollectCacheEntriesPerSet {
			s.mu.Unlock()
			return &learnCollectSnapshot{complete: false}
		}
		// Keep derived retained bytes bounded by DefaultLearnSetMaxTotalBytes so
		// evicted LearnSetSnapshots are never pinned past the total byte budget.
		for len(s.derivedOrder) > 0 && s.derivedBytes+snapBytes > DefaultLearnSetMaxTotalBytes {
			oldKey := s.derivedOrder[0]
			s.derivedOrder = s.derivedOrder[1:]
			if oldEntry, ok := s.derived[oldKey]; ok {
				s.derivedBytes -= oldEntry.approxBytes
				delete(s.derived, oldKey)
			}
		}
		entry = &learnCollectDerivedEntry{
			setSnap:     setSnap,
			approxBytes: snapBytes,
		}
		s.derived[dkey] = entry
		s.derivedOrder = append(s.derivedOrder, dkey)
		s.derivedBytes += snapBytes
		s.mu.Unlock()
	}

	entry.once.Do(func() {
		srcReq := req
		srcReq.Source = setSnap.AsSource()
		srcReq.Loader = nil
		entry.snap, _ = buildLearnCollectSnapshot(srcReq, caps)
	})
	if s.store.closed.Load() || entry.snap == nil {
		return &learnCollectSnapshot{complete: false}
	}
	return entry.snap
}

func removeDerivedOrderKey(order []learnCollectDerivedKey, target learnCollectDerivedKey) []learnCollectDerivedKey {
	for i, k := range order {
		if k == target {
			return append(order[:i], order[i+1:]...)
		}
	}
	return order
}

// LearnCollectCache holds the bounded, singleflight per-set cache for
// CollectForLearn, delegating whole-set loading, detached singleflight,
// leader-cancel survival, and set-transition eviction to mocknoise.LearnSetCache.
// Each SetGen gets its own immutable generation slot so stale callers can never
// retry or cache mocks under a newer generation.
type LearnCollectCache struct {
	mu          sync.Mutex
	cur         *learnCollectGenSlot
	extSetCache *LearnSetCache
	extGen      uint64
	extRulesGen uint64
	extDerived  map[learnCollectDerivedKey]*learnCollectDerivedEntry
	extOrder    []learnCollectDerivedKey
	extBytes    int64
}

// NewLearnCollectCache constructs an empty LearnCollectCache backed by LearnSetCache.
func NewLearnCollectCache() *LearnCollectCache {
	return &LearnCollectCache{}
}

// Reset drops all cached set snapshots and cancels any in-flight loads immediately.
func (c *LearnCollectCache) Reset() {
	if c == nil {
		return
	}
	c.mu.Lock()
	old := c.cur
	c.cur = nil
	c.extSetCache = nil
	c.extGen = 0
	c.extRulesGen = 0
	c.extDerived = nil
	c.extOrder = nil
	c.extBytes = 0
	c.mu.Unlock()
	if old != nil {
		old.close()
	}
}

func (c *LearnCollectCache) slotForSetGen(gen uint64) (*learnCollectGenSlot, bool) {
	if c == nil || gen == 0 {
		return nil, false
	}
	c.mu.Lock()
	if c.cur != nil {
		if gen < c.cur.gen {
			// Stale caller from an earlier set: fail closed without disturbing the newer set.
			c.mu.Unlock()
			return nil, false
		}
		if gen == c.cur.gen {
			slot := c.cur
			c.mu.Unlock()
			return slot, true
		}
	}
	old := c.cur
	slot := newLearnCollectGenSlot(gen)
	c.cur = slot
	c.mu.Unlock()
	if old != nil {
		old.close()
	}
	return slot, true
}

func (c *LearnCollectCache) getOrBuildExtDerived(
	setCache *LearnSetCache,
	key LearnSetCacheKey,
	setSnap *LearnSetSnapshot,
	req LearnCollectRequest,
	caps learnCollectCaps,
) *learnCollectSnapshot {
	if c == nil || setSnap == nil {
		return &learnCollectSnapshot{complete: false}
	}
	snapGen := setSnap.SetGen()
	if snapGen == 0 {
		// Unkept or older-set snapshots have generation 0; never cache them or
		// disturb the live set's derived cache.
		srcReq := req
		srcReq.Source = setSnap.AsSource()
		srcReq.Loader = nil
		snap, _ := buildLearnCollectSnapshot(srcReq, caps)
		return snap
	}
	snapRules := setSnap.RulesGen()
	snapBytes := setSnap.ByteSize()
	if snapBytes < 0 {
		snapBytes = 0
	}
	dkey := learnCollectDerivedKey{key: key, caps: caps}

	c.mu.Lock()
	if c.extSetCache != setCache || c.extGen != snapGen || c.extRulesGen != snapRules {
		c.extSetCache = setCache
		c.extGen = snapGen
		c.extRulesGen = snapRules
		c.extDerived = nil
		c.extOrder = nil
		c.extBytes = 0
	}
	if c.extDerived == nil {
		c.extDerived = make(map[learnCollectDerivedKey]*learnCollectDerivedEntry, 4)
	}
	entry, exists := c.extDerived[dkey]
	if exists && entry.setSnap == setSnap {
		c.mu.Unlock()
	} else {
		if exists {
			c.extBytes -= entry.approxBytes
			delete(c.extDerived, dkey)
			c.extOrder = removeDerivedOrderKey(c.extOrder, dkey)
		}
		for len(c.extOrder) > 0 && (len(c.extDerived) >= maxLearnCollectCacheEntriesPerSet || c.extBytes+snapBytes > DefaultLearnSetMaxTotalBytes) {
			oldKey := c.extOrder[0]
			c.extOrder = c.extOrder[1:]
			if oldEntry, ok := c.extDerived[oldKey]; ok {
				c.extBytes -= oldEntry.approxBytes
				delete(c.extDerived, oldKey)
			}
		}
		entry = &learnCollectDerivedEntry{
			setSnap:     setSnap,
			approxBytes: snapBytes,
		}
		c.extDerived[dkey] = entry
		c.extOrder = append(c.extOrder, dkey)
		c.extBytes += snapBytes
		c.mu.Unlock()
	}

	entry.once.Do(func() {
		srcReq := req
		srcReq.Source = setSnap.AsSource()
		srcReq.Loader = nil
		entry.snap, _ = buildLearnCollectSnapshot(srcReq, caps)
	})
	if entry.snap == nil {
		return &learnCollectSnapshot{complete: false}
	}
	return entry.snap
}

// CollectForLearn collects all recordings of req.ShapeKey for LearnServe from
// a bounded, singleflight per-set scan (200 concurrent cold callers = 1 scan),
// classifies placement via existing models placement helpers, includes masked
// recordings, and returns complete=false on any cap, cut value, load error,
// missing origin, masked-inside-unsplit-value, or unplaceable recording.
func CollectForLearn(req LearnCollectRequest) (recordings []LearnServeRecording, complete bool) {
	recs, _, ok := CollectForLearnWithKnown(req)
	return recs, ok
}

// CollectForLearnWithKnown returns the same (recordings, complete) pair as
// CollectForLearn plus a zero-copy KnownInOther lookup backed directly by the
// same bounded singleflight set snapshot (no per-call map copy).
func CollectForLearnWithKnown(req LearnCollectRequest) (recordings []LearnServeRecording, knownInOther func(chosenMock, val string) (known bool, complete bool), complete bool) {
	incompleteKnown := func(_, _ string) (bool, bool) { return false, false }

	if req.Scope != ScopeOpenTest && req.Scope != ScopePresentPause {
		return nil, incompleteKnown, false
	}
	if req.ShapeKey == "" || req.OriginMissing || (req.Source == nil && req.Loader == nil) || req.ShapeOf == nil || req.Fields == nil {
		return nil, incompleteKnown, false
	}
	caps, capsOK := resolveLearnCollectCaps(req)
	if !capsOK {
		return nil, incompleteKnown, false
	}
	if !validateLearnCollectScopeArgs(req) {
		return nil, incompleteKnown, false
	}

	snap := acquireLearnCollectSnapshot(req, caps)
	if snap == nil {
		return nil, incompleteKnown, false
	}

	knownFn := func(chosenMock, val string) (bool, bool) {
		if !snap.valOwnersComplete || snap.valOwners == nil {
			return false, false
		}
		forms := learnValueForms(val)
		if len(forms) == 0 {
			return false, true
		}
		for _, form := range forms {
			owner, ok := snap.valOwners[form]
			if !ok {
				continue
			}
			if owner.multi || owner.name != chosenMock {
				return true, true
			}
		}
		return false, true
	}

	if !snap.complete || !snap.shapesComplete || !snap.valOwnersComplete {
		return nil, knownFn, false
	}
	bucket, ok := snap.buckets[req.ShapeKey]
	if !ok {
		// Shape has 0 recordings in a proven-complete set scan.
		return nil, knownFn, true
	}
	if !bucket.complete {
		return nil, knownFn, false
	}

	out := make([]LearnServeRecording, 0, len(bucket.entries))
	for _, e := range bucket.entries {
		placement, reusable, placeOK := classifyLearnPlacement(e.mock, req)
		if !placeOK {
			return nil, knownFn, false
		}
		used := req.IsUsed != nil && req.IsUsed(e.mock)
		concurrent := e.mock != nil && e.mock.TestModeInfo.Concurrent
		var recJSON *JSONBody
		if e.hasJSON && len(e.body) > 0 {
			// Fresh per-call wrapper over immutable cached bytes ((c)):
			// nothing parsed is shared between concurrent callers.
			recJSON = NewJSONBody(e.body)
		}
		var (
			exactMatch     bool
			newIDOnlyMatch bool
			otherVals      map[string]string
		)
		if req.MatchLive != nil {
			exactMatch, newIDOnlyMatch, otherVals = req.MatchLive(e.mock, e.body, recJSON)
		}
		if otherVals == nil {
			otherVals = e.fieldVals
		}
		mockName := ""
		if e.mock != nil {
			mockName = e.mock.Name
		}
		var resolveOne func() (*models.Mock, bool)
		if req.Resolve != nil && mockName != "" {
			resolveFn := req.Resolve
			name := mockName
			resolveOne = func() (*models.Mock, bool) {
				realMock, ok := resolveFn(name)
				if !ok || realMock == nil || realMock.Name != name {
					return nil, false
				}
				return realMock, true
			}
		}
		out = append(out, withProjectedResolver(NewLearnServeRecording(
			e.mock,
			e.body,
			recJSON,
			placement,
			used,
			reusable,
			concurrent,
			exactMatch,
			newIDOnlyMatch,
			otherVals,
		), resolveOne))
	}
	return out, knownFn, true
}

func resolveLearnCollectCaps(req LearnCollectRequest) (learnCollectCaps, bool) {
	if req.MaxTotalRecordings < 0 || req.MaxShapes < 0 || req.MaxPerShape < 0 ||
		req.MaxValOwners < 0 || req.MaxFieldsPerRec < 0 || req.MaxValueBytes < 0 ||
		req.MaxBodyBytes < 0 || req.MaxTotalBytes < 0 ||
		req.MaxTotalBodyBytes < 0 || req.MaxTotalFieldBytes < 0 {
		return learnCollectCaps{}, false
	}
	totalBudget := positiveOrDefault(req.MaxTotalBytes, defaultLearnCollectMaxTotalBytes)
	if req.MaxTotalBodyBytes > 0 && req.MaxTotalBodyBytes < totalBudget {
		totalBudget = req.MaxTotalBodyBytes
	}
	if req.MaxTotalFieldBytes > 0 && req.MaxTotalFieldBytes < totalBudget {
		totalBudget = req.MaxTotalFieldBytes
	}
	return learnCollectCaps{
		maxTotal:        positiveOrDefault(req.MaxTotalRecordings, defaultLearnCollectMaxTotalRecordings),
		maxShapes:       positiveOrDefault(req.MaxShapes, defaultLearnCollectMaxShapes),
		maxPerShape:     positiveOrDefault(req.MaxPerShape, defaultLearnCollectMaxPerShape),
		maxValOwners:    positiveOrDefault(req.MaxValOwners, defaultLearnCollectMaxValOwners),
		maxFieldsPerRec: positiveOrDefault(req.MaxFieldsPerRec, defaultLearnCollectMaxFieldsPerRec),
		maxValBytes:     positiveOrDefault(req.MaxValueBytes, defaultLearnCollectMaxValueBytes),
		maxBodyBytes:    positiveOrDefault(req.MaxBodyBytes, defaultLearnCollectMaxBodyBytes),
		maxTotalBytes:   totalBudget,
	}, true
}

func resolveOpenTestWindow(req LearnCollectRequest) (winStart, winEnd time.Time, curIdx int, ok bool) {
	sched := req.WindowSchedule
	if req.CurrentTestCase != "" && sched != nil {
		if tw, found := sched.Of(req.CurrentTestCase); found {
			idx, _ := sched.IndexOfTest(req.CurrentTestCase)
			return tw.Start, tw.End, idx, !tw.Start.IsZero() && !tw.End.Before(tw.Start)
		}
		return time.Time{}, time.Time{}, -1, false
	}
	if req.CurrentStart.IsZero() {
		return time.Time{}, time.Time{}, -1, false
	}
	if !req.CurrentEnd.IsZero() {
		if req.CurrentEnd.Before(req.CurrentStart) {
			return time.Time{}, time.Time{}, -1, false
		}
		if sched != nil && sched.Len() > 0 {
			matchIdx := -1
			matchCount := 0
			for i := 0; i < sched.Len(); i++ {
				w := sched.Window(i)
				if w.Start.Equal(req.CurrentStart) && w.End.Equal(req.CurrentEnd) {
					matchIdx = i
					matchCount++
				}
			}
			// (b): identical [Start, End] windows without
			// CurrentTestCase are ambiguous -> fail closed (complete=false).
			if matchCount > 1 {
				return time.Time{}, time.Time{}, -1, false
			}
			if matchCount == 1 {
				return req.CurrentStart, req.CurrentEnd, matchIdx, true
			}
		}
		return req.CurrentStart, req.CurrentEnd, -1, true
	}
	if sched == nil || sched.Len() == 0 {
		return time.Time{}, time.Time{}, -1, false
	}
	idx := sched.CurrentIndex(req.CurrentStart)
	if idx < 0 {
		return time.Time{}, time.Time{}, -1, false
	}
	w := sched.Window(idx)
	// Without CurrentTestCase and CurrentEnd, CurrentStart must uniquely match
	// a single window's Start (never resolve an ambiguous overlapping start or
	// an inter-test gap timestamp).
	if !w.Start.Equal(req.CurrentStart) || w.End.Before(w.Start) {
		return time.Time{}, time.Time{}, -1, false
	}
	if idx > 0 && sched.Window(idx-1).Start.Equal(req.CurrentStart) {
		return time.Time{}, time.Time{}, -1, false
	}
	return w.Start, w.End, idx, true
}

func validateLearnCollectScopeArgs(req LearnCollectRequest) bool {
	switch req.Scope {
	case ScopeOpenTest:
		_, _, _, ok := resolveOpenTestWindow(req)
		return ok
	case ScopePresentPause:
		if req.CurrentStart.IsZero() || req.WindowSchedule == nil || req.WindowSchedule.Len() == 0 {
			return false
		}
		if !req.CurrentEnd.IsZero() {
			return !req.CurrentEnd.Before(req.CurrentStart)
		}
		// Zero CurrentEnd is valid ONLY for the teardown pause strictly after
		// the last recorded test window.
		return req.WindowSchedule.After(req.CurrentStart)
	default:
		return false
	}
}

func defaultLearnCollectCaps() learnCollectCaps {
	return learnCollectCaps{
		maxTotal:        defaultLearnCollectMaxTotalRecordings,
		maxShapes:       defaultLearnCollectMaxShapes,
		maxPerShape:     defaultLearnCollectMaxPerShape,
		maxValOwners:    defaultLearnCollectMaxValOwners,
		maxFieldsPerRec: defaultLearnCollectMaxFieldsPerRec,
		maxValBytes:     defaultLearnCollectMaxValueBytes,
		maxBodyBytes:    defaultLearnCollectMaxBodyBytes,
		maxTotalBytes:   defaultLearnCollectMaxTotalBytes,
	}
}

func (c learnCollectCaps) cacheNamespace(base string) string {
	if c == defaultLearnCollectCaps() {
		return base
	}
	var b strings.Builder
	b.Grow(len(base) + 64)
	b.WriteString(base)
	b.WriteString("\x00caps=")
	b.WriteString(strconv.Itoa(c.maxTotal))
	b.WriteByte(',')
	b.WriteString(strconv.Itoa(c.maxShapes))
	b.WriteByte(',')
	b.WriteString(strconv.Itoa(c.maxPerShape))
	b.WriteByte(',')
	b.WriteString(strconv.Itoa(c.maxValOwners))
	b.WriteByte(',')
	b.WriteString(strconv.Itoa(c.maxFieldsPerRec))
	b.WriteByte(',')
	b.WriteString(strconv.Itoa(c.maxValBytes))
	b.WriteByte(',')
	b.WriteString(strconv.Itoa(c.maxBodyBytes))
	b.WriteByte(',')
	b.WriteString(strconv.Itoa(c.maxTotalBytes))
	return b.String()
}

func buildCollectLearnSetLoader(req LearnCollectRequest, caps learnCollectCaps, limits LearnSetCacheLimits) LearnSetLoader {
	if req.Loader != nil {
		return req.Loader
	}
	src := req.Source
	lim := limits.normalized()
	limitToCaps := req.SetCache == nil
	maxMocks := lim.MaxMocksPerKey
	if limitToCaps && caps.maxTotal > 0 && caps.maxTotal < maxMocks {
		maxMocks = caps.maxTotal
	}
	return func(loadCtx context.Context) ([]*models.Mock, bool, error) {
		if loadCtx != nil && loadCtx.Err() != nil {
			return nil, false, loadCtx.Err()
		}
		if src == nil {
			return nil, false, nil
		}
		var out []*models.Mock
		var loadErr error
		var overflow bool
		var minBytes int64
		totalBytes := int64(LearnSetEntryBaseBytes)
		whole, err := src(func(_ string, load func() (*models.Mock, error)) bool {
			if loadCtx != nil && loadCtx.Err() != nil {
				loadErr = loadCtx.Err()
				return false
			}
			if load == nil {
				loadErr = ErrLearnSetNilMock
				return false
			}
			m, errLoad := load()
			if errLoad != nil {
				loadErr = errLoad
				return false
			}
			if m == nil {
				loadErr = ErrLearnSetNilMock
				return false
			}
			if req.Kind != "" && m.Kind != "" && m.Kind != req.Kind {
				return true
			}
			if len(out)+1 > maxMocks {
				overflow = true
				out = nil
				return false
			}
			pm := ProjectLearnSetMock(m)
			totalBytes += EstimateLearnSetMockBytes(pm)
			if totalBytes > lim.MaxBytesPerKey || totalBytes > lim.MaxTotalBytes {
				overflow = true
				out = nil
				return false
			}
			if limitToCaps && caps.maxTotalBytes > 0 && req.ShapeOf != nil {
				if _, ok := req.ShapeOf(pm); ok {
					minBytes += learnCollectRecEntryOverheadBytes
					if minBytes > int64(caps.maxTotalBytes) {
						overflow = true
						out = nil
						return false
					}
				}
			}
			out = append(out, pm)
			return true
		})
		if err != nil {
			return nil, false, err
		}
		if loadErr != nil {
			return nil, false, loadErr
		}
		if loadCtx != nil && loadCtx.Err() != nil {
			return nil, false, loadCtx.Err()
		}
		if overflow {
			return nil, false, ErrLearnSetTooLarge
		}
		if !whole {
			return nil, false, nil
		}
		return out, true, nil
	}
}

func acquireLearnCollectSnapshot(req LearnCollectRequest, caps learnCollectCaps) *learnCollectSnapshot {
	if req.Ctx != nil && req.Ctx.Err() != nil {
		return &learnCollectSnapshot{complete: false}
	}
	cache := req.Cache
	if cache == nil && req.Engine != nil {
		cache = req.Engine.collectCache
	}

	if req.SetCache != nil {
		key := LearnSetCacheKey{
			Kind:      req.Kind,
			Namespace: req.CacheNamespace,
		}
		setSnap, ok, err := req.SetCache.GetOrLoad(req.Ctx, key, buildCollectLearnSetLoader(req, caps, req.SetCache.limits))
		if err != nil || !ok || setSnap == nil {
			return &learnCollectSnapshot{complete: false}
		}
		if cache != nil {
			return cache.getOrBuildExtDerived(req.SetCache, key, setSnap, req, caps)
		}
		srcReq := req
		srcReq.Source = setSnap.AsSource()
		srcReq.Loader = nil
		snap, _ := buildLearnCollectSnapshot(srcReq, caps)
		return snap
	}

	if cache == nil || req.SetGen == 0 {
		if req.Loader != nil {
			setSnap, ok, err := LoadLearnSetUncached(req.Ctx, req.Loader)
			if err != nil || !ok || setSnap == nil {
				return &learnCollectSnapshot{complete: false}
			}
			srcReq := req
			srcReq.Source = setSnap.AsSource()
			srcReq.Loader = nil
			snap, _ := buildLearnCollectSnapshot(srcReq, caps)
			return snap
		}
		// Project even on the uncached SetGen == 0 Source path so ShapeOf, Fields,
		// MatchLive, and LearnServe follow ONE uniform request-only + Resolve contract.
		projReq := req
		origSource := req.Source
		projReq.Source = func(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
			if origSource == nil {
				return false, nil
			}
			return origSource(func(name string, load func() (*models.Mock, error)) bool {
				if load == nil {
					return visit(name, nil)
				}
				return visit(name, func() (*models.Mock, error) {
					m, err := load()
					if err != nil || m == nil {
						return m, err
					}
					return ProjectLearnSetMock(m), nil
				})
			})
		}
		snap, _ := buildLearnCollectSnapshot(projReq, caps)
		return snap
	}

	slot, okSlot := cache.slotForSetGen(req.SetGen)
	if !okSlot || slot == nil {
		return &learnCollectSnapshot{complete: false}
	}

	key := LearnSetCacheKey{
		Kind:      req.Kind,
		Namespace: caps.cacheNamespace(req.CacheNamespace),
	}
	if slot.isCapped(key, caps) {
		return &learnCollectSnapshot{complete: false}
	}
	releaseSlot, okRoom := slot.reserveDerivedSlot(key, caps)
	if !okRoom {
		return &learnCollectSnapshot{complete: false}
	}
	defer releaseSlot()
	setSnap, ok, err := slot.setCache.GetOrLoad(req.Ctx, key, buildCollectLearnSetLoader(req, caps, slot.setCache.limits))
	if errors.Is(err, ErrLearnSetTooLarge) {
		slot.markCapped(key, caps)
		return &learnCollectSnapshot{complete: false}
	}
	if err != nil || !ok || setSnap == nil || slot.store.closed.Load() {
		return &learnCollectSnapshot{complete: false}
	}
	return slot.getOrBuildDerived(key, setSnap, req, caps)
}

func buildLearnCollectSnapshot(req LearnCollectRequest, caps learnCollectCaps) (snap *learnCollectSnapshot, transientErr bool) {
	snap = &learnCollectSnapshot{
		complete:          true,
		valOwnersComplete: true,
		shapesComplete:    true,
		buckets:           make(map[string]*learnCollectBucket),
		valOwners:         make(map[string]learnValOwner),
	}

	var recSeq uint32
	totalRecs := 0
	totalBytes := 0
	budgetExceeded := false
	stoppedByCap := false

	dropAll := func() {
		snap.complete = false
		snap.shapesComplete = false
		snap.valOwnersComplete = false
		snap.buckets = nil
		snap.valOwners = nil
	}

	// ONE unified overflow-safe byte counter across valOwners, fieldVals,
	// buckets, and entries (body + jsonBody + recName): exceeding
	// caps.maxTotalBytes marks complete=false and drops everything.
	chargeBytes := func(n int) bool {
		if budgetExceeded {
			return false
		}
		if n < 0 || n > caps.maxTotalBytes-totalBytes {
			budgetExceeded = true
			stoppedByCap = true
			dropAll()
			return false
		}
		totalBytes += n
		return true
	}

	recordOwner := func(val, recName string, seq uint32) {
		if budgetExceeded || !snap.valOwnersComplete {
			return
		}
		forms := learnValueForms(val)
		for _, form := range forms {
			if cur, exists := snap.valOwners[form]; exists {
				if cur.seq != seq {
					cur.multi = true
					snap.valOwners[form] = cur
				}
				continue
			}
			if len(snap.valOwners) >= caps.maxValOwners {
				snap.valOwnersComplete = false
				snap.complete = false
				return
			}
			if !chargeBytes(len(form) + learnCollectMapEntryOverheadBytes) {
				return
			}
			snap.valOwners[strings.Clone(form)] = learnValOwner{name: recName, seq: seq}
		}
	}

	whole, rangeErr := req.Source(func(visitName string, load func() (*models.Mock, error)) bool {
		if budgetExceeded {
			return false
		}
		totalRecs++
		if totalRecs > caps.maxTotal {
			stoppedByCap = true
			dropAll()
			return false
		}
		recSeq++
		seq := recSeq

		if load == nil {
			transientErr = true
			dropAll()
			return false
		}
		m, err := load()
		if err != nil || m == nil {
			transientErr = true
			dropAll()
			return false
		}
		if req.Kind != "" && m.Kind != "" && m.Kind != req.Kind {
			return true
		}

		recName := m.Name
		if recName == "" {
			recName = visitName
		}
		recName = strings.Clone(recName)
		if !chargeBytes(len(recName)) {
			return false
		}

		shapeKey, isMyShape := req.ShapeOf(m)
		if !isMyShape {
			shapeKey = ""
		}

		// Per-recording mask matchers ((a) + (S1)-(S2)):
		// There is NO proof from Noise or keployRedaction: any recording with any
		// mark whose place has no clear name (including empty/whitespace keys,
		// unnamed keployPIIMasked, or m.Noise without named masked places) fails
		// closed for the entire set (complete=false).
		rpm := NewRequestPlaceMatcherWithOptions(m, RequestPlaceMatcherOptions{IgnoreMockNoise: true})
		var rpmNoise *RequestPlaceMatcher
		if len(m.Noise) > 0 || len(m.Spec.ReqBodyNoise) > 0 || (m.Spec.Metadata != nil && strings.TrimSpace(m.Spec.Metadata[PIINoiseMetadataKey]) != "") {
			rpmNoise = NewRequestPlaceMatcherWithOptions(m, RequestPlaceMatcherOptions{IgnoreMockNoise: false})
		}
		hasUnnamedReqBodyNoiseKey := false
		for k := range m.Spec.ReqBodyNoise {
			if isUnnamedCollectMaskKey(k) {
				hasUnnamedReqBodyNoiseKey = true
				break
			}
		}
		hasEmptyPIIField := false
		if m.Spec.Metadata != nil {
			if rawPII, exists := m.Spec.Metadata[PIIFieldsMetadataKey]; exists && hasEmptyPIIFieldEntry(rawPII) {
				hasEmptyPIIField = true
			}
		}
		hasUnnamedPIIMasked := (models.MockHasPIIMaskedValues(m) ||
			(rpm != nil && rpm.isLegacyMasked) ||
			(m.Spec.Metadata != nil && strings.TrimSpace(m.Spec.Metadata["keployPIIMasked"]) != "")) &&
			(rpm == nil || len(rpm.piiFields) == 0)
		// Spec.ReqBodyNoise never accounts for unnamed flat m.Noise patterns;
		// m.Noise is only permitted when named keployPIIFields exist, contains
		// no empty entries, and every m.Noise pattern matches an emitted named
		// PII leaf (and matches zero unnamed leaves).
		hasEmptyNoisePat := false
		for _, pat := range m.Noise {
			if strings.TrimSpace(pat) == "" {
				hasEmptyNoisePat = true
				break
			}
		}
		hasUnnamedNoise := hasEmptyNoisePat || (len(m.Noise) > 0 && (rpm == nil || len(rpm.piiFields) == 0))
		wholeRecMasked := hasUnnamedReqBodyNoiseKey ||
			hasEmptyPIIField ||
			hasUnnamedPIIMasked ||
			hasUnnamedNoise ||
			(rpm != nil && (rpm.wholeReqUnclear ||
				rpm.hasRedaction ||
				rpm.piiTruncated ||
				rpm.hasBareKindPII())) ||
			(rpmNoise != nil && rpmNoise.hasPIINoiseProof && (!rpmNoise.hasNonEmptyNoise || rpm == nil || len(rpm.piiFields) == 0))
		if wholeRecMasked {
			stoppedByCap = true
			dropAll()
			return false
		}

		var namedMasks []string
		if rpm != nil {
			for _, entry := range rpm.piiFields {
				if !entry.bareKind && entry.rawPath != "" {
					namedMasks = append(namedMasks, entry.rawPath)
				}
			}
		}
		for k := range m.Spec.ReqBodyNoise {
			if tk := strings.TrimSpace(k); tk != "" {
				namedMasks = append(namedMasks, tk)
			}
		}
		var matchedMasks []bool
		if len(namedMasks) > 0 {
			matchedMasks = make([]bool, len(namedMasks))
		}
		var noiseMatchers []*RequestPlaceMatcher
		var noiseMatched []bool
		if len(m.Noise) > 0 {
			noiseMatchers = make([]*RequestPlaceMatcher, len(m.Noise))
			noiseMatched = make([]bool, len(m.Noise))
			for i, pat := range m.Noise {
				noiseMatchers[i] = NewRequestPlaceMatcherWithOptions(&models.Mock{
					Noise: []string{pat},
				}, RequestPlaceMatcherOptions{IgnoreMockNoise: false})
			}
		}

		isNamedPlaceMasked := func(path string) bool {
			if rpmNoise != nil && rpmNoise.hasAnyMaskMeta && rpmNoise.maybeMaskedPlace(path) {
				return true
			}
			if rpm != nil && rpm.hasAnyMaskMeta && rpm.maybeMaskedPlace(path) {
				return true
			}
			return false
		}

		isValueMasked := func(path, val string) bool {
			if rpmNoise != nil && rpmNoise.hasAnyMaskMeta && rpmNoise.IsPlaceMasked(path, val) {
				return true
			}
			if rpm != nil && rpm.hasAnyMaskMeta && rpm.IsPlaceMasked(path, val) {
				return true
			}
			return false
		}

		fieldCount := 0
		var fieldVals map[string]string
		recMaskedInside := false
		emitField := func(path, val string) {
			if budgetExceeded || stoppedByCap {
				return
			}
			fieldCount++
			if fieldCount > caps.maxFieldsPerRec {
				stoppedByCap = true
				dropAll()
				return
			}
			if len(val) > caps.maxValBytes {
				stoppedByCap = true
				dropAll()
				return
			}
			// Track whether every named masked place is emitted as a leaf of
			// the parser's splitter (not strictly inside an unsplit parent).
			if path != "" && len(namedMasks) > 0 {
				for i, mp := range namedMasks {
					if !matchedMasks[i] && !isPlaceStrictlyInside(path, mp) && MaybeSamePlace(mp, path) {
						matchedMasks[i] = true
					}
				}
			}
			if val == "" {
				return
			}
			// (a): if a masked place lies strictly inside an
			// unsplit value emitted by the parser's splitter (or path==""),
			// fail closed for the set (including cross-shape / !isMyShape).
			if (rpm != nil && rpm.hasMaskedPlaceInside(path, m.Spec.ReqBodyNoise)) ||
				(rpmNoise != nil && rpmNoise.hasMaskedPlaceInside(path, nil)) {
				recMaskedInside = true
				stoppedByCap = true
				dropAll()
				return
			}
			if isNamedPlaceMasked(path) {
				if len(noiseMatchers) > 0 {
					markNoise := func(v string) {
						for i, nm := range noiseMatchers {
							if !noiseMatched[i] && nm != nil && nm.IsPlaceMasked(path, v) {
								noiseMatched[i] = true
							}
						}
					}
					if strings.IndexByte(val, 0) >= 0 {
						for _, part := range strings.Split(val, "\x00") {
							if part != "" {
								markNoise(part)
							}
						}
					} else {
						markNoise(val)
					}
				}
				return
			}
			if isValueMasked(path, val) {
				// Value matched an unnamed m.Noise pattern or detector outside
				// all named masked places: fail closed (complete=false).
				stoppedByCap = true
				dropAll()
				return
			}
			if isMyShape && shapeKey != "" && path != "" {
				if fieldVals == nil {
					fieldVals = make(map[string]string)
				}
				if _, exists := fieldVals[path]; !exists {
					if !chargeBytes(len(path) + len(val) + learnCollectMapEntryOverheadBytes) {
						fieldVals = nil
						return
					}
					fieldVals[strings.Clone(path)] = strings.Clone(val)
				}
			}
			// (a): leaves come ONLY from the parser's own
			// splitter (no base64/hex/depth decoder here); whatever the parser
			// does not split is ONE value (split only on NUL if the parser
			// joined repeated scalars with '\x00').
			if strings.IndexByte(val, 0) >= 0 {
				for _, part := range strings.Split(val, "\x00") {
					if part == "" {
						continue
					}
					if isValueMasked(path, part) {
						stoppedByCap = true
						dropAll()
						return
					}
					recordOwner(part, recName, seq)
					if budgetExceeded {
						return
					}
				}
				return
			}
			recordOwner(val, recName, seq)
		}

		body, jsonBody, truncated, ok := req.Fields(m, emitField)
		if budgetExceeded || stoppedByCap || recMaskedInside {
			return false
		}
		if truncated || !ok {
			stoppedByCap = true
			dropAll()
			return false
		}
		// (a): every named masked place on this recording must
		// be emitted as a leaf of the parser's splitter; any unemitted mask
		// makes the shape complete=false.
		for _, matched := range matchedMasks {
			if !matched {
				stoppedByCap = true
				dropAll()
				return false
			}
		}
		// Every m.Noise pattern must correspond to an emitted named PII leaf.
		for _, matched := range noiseMatched {
			if !matched {
				stoppedByCap = true
				dropAll()
				return false
			}
		}
		// (c): extract immutable finished bytes only; never
		// cache a mutable/parsed *JSONBody across callers. For decoded-only
		// JSONBody (body == nil, jsonBody.Raw() == nil), encode via a bounded
		// non-HTML-escaping writer so memory never exceeds caps.maxBodyBytes
		// and raw vs decoded bodies have exact byte, null, and budget parity.
		var cachedBody []byte
		if len(body) > 0 {
			if len(body) > caps.maxBodyBytes {
				stoppedByCap = true
				dropAll()
				return false
			}
			if isMyShape && shapeKey != "" {
				cachedBody = bytes.Clone(body)
			}
		} else if jsonBody != nil {
			if raw := jsonBody.Raw(); len(raw) > 0 {
				if len(raw) > caps.maxBodyBytes {
					stoppedByCap = true
					dropAll()
					return false
				}
				if isMyShape && shapeKey != "" {
					cachedBody = bytes.Clone(raw)
				}
			} else if jsonBody.decoded {
				marshaled, encOK := marshalBoundedJSON(jsonBody.value, caps.maxBodyBytes)
				if !encOK {
					stoppedByCap = true
					dropAll()
					return false
				}
				if isMyShape && shapeKey != "" {
					cachedBody = marshaled
				}
			} else {
				stoppedByCap = true
				dropAll()
				return false
			}
		}

		if !isMyShape || shapeKey == "" {
			return true
		}
		hasJSON := len(cachedBody) > 0 && json.Valid(cachedBody)
		shapeKey = strings.Clone(shapeKey)

		bucket, exists := snap.buckets[shapeKey]
		if !exists {
			if len(snap.buckets) >= caps.maxShapes {
				snap.shapesComplete = false
				snap.complete = false
				return true
			}
			if !chargeBytes(len(shapeKey) + learnCollectMapEntryOverheadBytes) {
				return false
			}
			bucket = &learnCollectBucket{complete: true}
			snap.buckets[shapeKey] = bucket
		}
		if len(bucket.entries) >= caps.maxPerShape {
			bucket.complete = false
			return true
		}
		if !chargeBytes(len(cachedBody) + learnCollectRecEntryOverheadBytes) {
			return false
		}
		bucket.entries = append(bucket.entries, learnCollectEntry{
			mock:      m,
			body:      cachedBody,
			hasJSON:   hasJSON,
			fieldVals: fieldVals,
		})
		return true
	})

	if rangeErr != nil || (!whole && !stoppedByCap) {
		transientErr = true
		dropAll()
	}
	return snap, transientErr
}

var errCollectJSONTooLarge = errors.New("collect json body exceeds maxBodyBytes")

type boundedJSONBuf struct {
	buf   bytes.Buffer
	limit int
}

func (b *boundedJSONBuf) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > b.limit {
		return 0, errCollectJSONTooLarge
	}
	return b.buf.Write(p)
}

const (
	maxCollectJSONDepth = 64
	maxCollectJSONNodes = 65536
)

func consumeCollectJSONStringBudget(s string, budget *int) bool {
	if *budget < 2 {
		return false
	}
	*budget -= 2
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			cost := 1
			if c == '"' || c == '\\' || c == '\b' || c == '\f' || c == '\n' || c == '\r' || c == '\t' {
				cost = 2
			} else if c < 0x20 {
				cost = 6
			}
			if *budget < cost {
				return false
			}
			*budget -= cost
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		cost := size
		if r == utf8.RuneError && size == 1 {
			cost = 3 // encoding/json writes 3-byte UTF-8 U+FFFD for invalid byte
		} else if r == '\u2028' || r == '\u2029' {
			cost = 6 // encoding/json escapes U+2028 / U+2029 as \u2028 / \u2029
		}
		if *budget < cost {
			return false
		}
		*budget -= cost
		i += size
	}
	return true
}

func collectJSONFloatLen(f float64, bitSize int) int {
	var tmp [64]byte
	abs := math.Abs(f)
	fmtByte := byte('f')
	if abs != 0 {
		if (bitSize == 64 && (abs < 1e-6 || abs >= 1e21)) ||
			(bitSize == 32 && (float32(abs) < 1e-6 || float32(abs) >= 1e21)) {
			fmtByte = 'e'
		}
	}
	b := strconv.AppendFloat(tmp[:0], f, fmtByte, -1, bitSize)
	if fmtByte == 'e' {
		n := len(b)
		if n >= 4 && b[n-4] == 'e' && b[n-3] == '-' && b[n-2] == '0' {
			return n - 1
		}
	}
	return len(b)
}

func consumeCollectJSONNumBudget(n int, budget *int) bool {
	if *budget < n {
		return false
	}
	*budget -= n
	return true
}

func checkCollectJSONShape(v any, depth int, remaining *int, budget *int) bool {
	if depth > maxCollectJSONDepth || *remaining <= 0 || *budget <= 0 {
		return false
	}
	*remaining--
	switch x := v.(type) {
	case nil:
		if *budget < 4 {
			return false
		}
		*budget -= 4
		return true
	case bool:
		cost := 4
		if !x {
			cost = 5
		}
		if *budget < cost {
			return false
		}
		*budget -= cost
		return true
	case string:
		return consumeCollectJSONStringBudget(x, budget)
	case []byte:
		if x == nil {
			if *budget < 4 {
				return false
			}
			*budget -= 4
			return true
		}
		// Base64-encoded inside JSON quotes: 2 + ceil(len/3)*4.
		if *budget < 2 || len(x) > ((*budget-2)/4)*3 {
			return false
		}
		cost := 2 + ((len(x)+2)/3)*4
		if *budget < cost {
			return false
		}
		*budget -= cost
		return true
	case json.Number:
		cost := len(x)
		if cost == 0 {
			cost = 1
		}
		if *budget < cost {
			return false
		}
		*budget -= cost
		return true
	case int:
		var tmp [32]byte
		return consumeCollectJSONNumBudget(len(strconv.AppendInt(tmp[:0], int64(x), 10)), budget)
	case int64:
		var tmp [32]byte
		return consumeCollectJSONNumBudget(len(strconv.AppendInt(tmp[:0], x, 10)), budget)
	case int32:
		var tmp [32]byte
		return consumeCollectJSONNumBudget(len(strconv.AppendInt(tmp[:0], int64(x), 10)), budget)
	case int16:
		var tmp [32]byte
		return consumeCollectJSONNumBudget(len(strconv.AppendInt(tmp[:0], int64(x), 10)), budget)
	case int8:
		var tmp [32]byte
		return consumeCollectJSONNumBudget(len(strconv.AppendInt(tmp[:0], int64(x), 10)), budget)
	case uint:
		var tmp [32]byte
		return consumeCollectJSONNumBudget(len(strconv.AppendUint(tmp[:0], uint64(x), 10)), budget)
	case uint64:
		var tmp [32]byte
		return consumeCollectJSONNumBudget(len(strconv.AppendUint(tmp[:0], x, 10)), budget)
	case uint32:
		var tmp [32]byte
		return consumeCollectJSONNumBudget(len(strconv.AppendUint(tmp[:0], uint64(x), 10)), budget)
	case uint16:
		var tmp [32]byte
		return consumeCollectJSONNumBudget(len(strconv.AppendUint(tmp[:0], uint64(x), 10)), budget)
	case uint8:
		var tmp [32]byte
		return consumeCollectJSONNumBudget(len(strconv.AppendUint(tmp[:0], uint64(x), 10)), budget)
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return false
		}
		return consumeCollectJSONNumBudget(collectJSONFloatLen(x, 64), budget)
	case float32:
		f := float64(x)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return false
		}
		return consumeCollectJSONNumBudget(collectJSONFloatLen(f, 32), budget)
	case map[string]any:
		if x == nil {
			if *budget < 4 {
				return false
			}
			*budget -= 4
			return true
		}
		if *budget < 2 {
			return false
		}
		*budget -= 2
		first := true
		for k, val := range x {
			extra := 1 // ':'
			if !first {
				extra++ // ','
			}
			first = false
			if *budget < extra {
				return false
			}
			*budget -= extra
			if !consumeCollectJSONStringBudget(k, budget) {
				return false
			}
			if !checkCollectJSONShape(val, depth+1, remaining, budget) {
				return false
			}
		}
		return true
	case []any:
		if x == nil {
			if *budget < 4 {
				return false
			}
			*budget -= 4
			return true
		}
		if *budget < 2 {
			return false
		}
		*budget -= 2
		for i, elem := range x {
			if i > 0 {
				if *budget < 1 {
					return false
				}
				*budget--
			}
			if !checkCollectJSONShape(elem, depth+1, remaining, budget) {
				return false
			}
		}
		return true
	default:
		// Reject unknown/custom Marshaler types that could allocate unboundedly
		// inside json.Encoder before Write is invoked.
		return false
	}
}

// marshalBoundedJSON encodes v as compact non-HTML-escaped JSON after proving
// depth, node count, and exact encoded byte budget upfront so json.Encoder
// never allocates an oversized buffer before rejecting.
func marshalBoundedJSON(v any, maxBytes int) ([]byte, bool) {
	remaining := maxCollectJSONNodes
	budget := maxBytes
	if maxBytes <= 0 || !checkCollectJSONShape(v, 0, &remaining, &budget) {
		return nil, false
	}
	// +1 for json.Encoder's single trailing '\n'.
	w := boundedJSONBuf{limit: maxBytes + 1}
	enc := json.NewEncoder(&w)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, false
	}
	out := w.buf.Bytes()
	if len(out) > 0 && out[len(out)-1] == '\n' {
		out = out[:len(out)-1]
	}
	if len(out) == 0 || len(out) > maxBytes {
		return nil, false
	}
	return out, true
}

func hasEmptyPIIFieldEntry(raw string) bool {
	if strings.TrimSpace(raw) == "" {
		return true
	}
	for _, part := range strings.Split(raw, ",") {
		p := strings.TrimSpace(part)
		if p == "" {
			return true
		}
		if colon := strings.IndexByte(p, ':'); colon >= 0 {
			if isUnnamedCollectMaskKey(p[colon+1:]) {
				return true
			}
		} else if isUnnamedCollectMaskKey(p) {
			return true
		}
	}
	return false
}

func schedCountContaining(sched *models.WindowSchedule, ts time.Time) int {
	if sched == nil || ts.IsZero() {
		return 0
	}
	count := 0
	for i := 0; i < sched.Len(); i++ {
		w := sched.Window(i)
		if !ts.Before(w.Start) && !ts.After(w.End) {
			count++
			if count > 1 {
				return count
			}
		}
	}
	return count
}

func recordingTestCaseName(m *models.Mock) string {
	if m == nil || len(m.Spec.Metadata) == 0 {
		return ""
	}
	for _, k := range []string{"test_case", "testCase", "keployTestCase"} {
		if v := strings.TrimSpace(m.Spec.Metadata[k]); v != "" {
			return v
		}
	}
	return ""
}

func schedHasOverlappingWindow(sched *models.WindowSchedule, winStart, winEnd, recTS time.Time) bool {
	if sched == nil || sched.Len() <= 1 {
		return false
	}
	sameBounds := 0
	containingTS := 0
	for i := 0; i < sched.Len(); i++ {
		w := sched.Window(i)
		if w.Start.Equal(winStart) && w.End.Equal(winEnd) {
			sameBounds++
			if sameBounds > 1 {
				return true
			}
		}
		if !recTS.IsZero() && !recTS.Before(w.Start) && !recTS.After(w.End) {
			containingTS++
			if containingTS > 1 {
				return true
			}
		}
	}
	return false
}

// classifyLearnPlacement delegates placement to the existing models helpers
// (models.WindowBound, models.Mock.RecordedAsState, models.PlaceOf,
// models.IsAnswerPlaced, models.WindowSchedule.InFlightInto, and
// models.WindowSchedule.EdgeOwner / EdgeOwnedBy) and enforces (b):
// ambiguous overlapping windows, missing test names on shared windows, or
// edge-skew placements fail closed (ok=false -> complete=false).
func classifyLearnPlacement(m *models.Mock, req LearnCollectRequest) (placement LearnPlacement, reusable bool, ok bool) {
	if m == nil {
		return PlacementUnset, false, false
	}
	lt := effectiveLearnLifetime(m)
	recTS := recordingLearnTimestamp(m)
	reqTS := m.Spec.ReqTimestampMock
	resTS := m.Spec.ResTimestampMock
	sched := req.WindowSchedule
	firstTestStart := req.FirstTestStart
	if firstTestStart.IsZero() && sched != nil && sched.Len() > 0 {
		firstTestStart = sched.Window(0).Start
	}
	reusable = req.IsReadCall

	switch req.Scope {
	case ScopeOpenTest:
		// Session and connection recordings are never own-test learning
		// candidates in ScopeOpenTest.
		if lt != models.LifetimePerTest {
			return PlacementOtherTest, reusable, true
		}

		winStart, winEnd, _, winOK := resolveOpenTestWindow(req)
		if !winOK || recTS.IsZero() {
			return PlacementUnset, false, false
		}

		// Startup recordings (before FirstTestStart) are never own-test
		// candidates, even if metadata carries a test_case label.
		if !firstTestStart.IsZero() && recTS.Before(firstTestStart) {
			return PlacementOtherTest, reusable, true
		}

		inOwnWindow := !recTS.Before(winStart) && !recTS.After(winEnd)
		// (b): recording on the edge (outside [winStart, winEnd]
		// via EdgeOwner / EdgeOwnedBy skew or InFlightInto boundary crossing)
		// fails closed (complete=false).
		if !inOwnWindow && sched != nil {
			if _, isEdge := sched.EdgeOwner(m); isEdge {
				return PlacementUnset, false, false
			}
			if !winEnd.IsZero() && sched.EdgeOwnedBy(m, winStart, winEnd) {
				return PlacementUnset, false, false
			}
			if isLearnInFlightInto(sched, m, lt, recTS, reqTS, resTS, winStart) {
				return PlacementUnset, false, false
			}
		}

		// Pause recordings (outside every test window in sched) stay
		// PlacementOtherPause and are never promoted by metadata test_case;
		// boundary-crossing InFlightInto recordings fail closed (complete=false).
		if sched != nil && !sched.Contains(recTS) {
			nextIdx := sched.CurrentIndex(recTS) + 1
			if nextIdx >= 0 && nextIdx < sched.Len() && isLearnInFlightInto(sched, m, lt, recTS, reqTS, resTS, sched.Window(nextIdx).Start) {
				return PlacementUnset, false, false
			}
			return PlacementOtherPause, reusable, true
		}

		// (S4): a call that lies in the time window of more
		// than one test belongs to no test -> complete=false.
		if schedCountContaining(sched, recTS) > 1 {
			return PlacementUnset, false, false
		}

		// (b): when the recording carries an explicit test name,
		// require agreement with inOwnWindow before promoting to PlacementOwnScope
		// (a recording inside another test's window never becomes own-scope).
		if recTestName := recordingTestCaseName(m); recTestName != "" {
			if req.CurrentTestCase == "" {
				return PlacementUnset, false, false
			}
			if recTestName == req.CurrentTestCase {
				if !inOwnWindow {
					return PlacementUnset, false, false
				}
				return PlacementOwnScope, reusable, true
			}
			return PlacementOtherTest, reusable, true
		}

		// (b): same/overlapping time window with no test name in
		// the recording -> complete=false.
		if schedHasOverlappingWindow(sched, winStart, winEnd, recTS) {
			return PlacementUnset, false, false
		}

		if inOwnWindow {
			return PlacementOwnScope, reusable, true
		}
		return PlacementOtherTest, reusable, true

	case ScopePresentPause:
		// Session and connection recordings are never own-pause learning
		// candidates in ScopePresentPause.
		if lt != models.LifetimePerTest {
			return PlacementOtherTest, reusable, true
		}
		if recTS.IsZero() || sched == nil || sched.Len() == 0 {
			return PlacementUnset, false, false
		}
		if !firstTestStart.IsZero() && recTS.Before(firstTestStart) {
			// Startup recording (before first test) is never this pause.
			return PlacementOtherTest, reusable, true
		}
		// (S4): parity with ScopeOpenTest -- a recording inside
		// more than one test window belongs to no test -> complete=false.
		if schedCountContaining(sched, recTS) > 1 {
			return PlacementUnset, false, false
		}
		if sched.Contains(recTS) {
			return PlacementOtherTest, reusable, true
		}
		if _, edgeOwned := sched.EdgeOwner(m); edgeOwned {
			// (b): recording on the edge between a test window
			// and this pause fails closed (complete=false).
			return PlacementUnset, false, false
		}
		nextIdx := sched.CurrentIndex(recTS) + 1
		if nextIdx >= 0 && nextIdx < sched.Len() && isLearnInFlightInto(sched, m, lt, recTS, reqTS, resTS, sched.Window(nextIdx).Start) {
			return PlacementUnset, false, false
		}

		inPresentPause := false
		if !req.CurrentEnd.IsZero() {
			inPresentPause = !recTS.Before(req.CurrentStart) && !recTS.After(req.CurrentEnd)
		} else if sched.After(req.CurrentStart) {
			inPresentPause = !recTS.Before(req.CurrentStart) && sched.After(recTS)
		} else {
			return PlacementUnset, false, false
		}
		if inPresentPause {
			return PlacementOwnScope, reusable, true
		}
		return PlacementOtherPause, reusable, true

	default:
		return PlacementUnset, false, false
	}
}

func isLearnInFlightInto(sched *models.WindowSchedule, m *models.Mock, lt models.Lifetime, recTS, reqTS, resTS, targetStart time.Time) bool {
	if sched == nil || targetStart.IsZero() || !isLearnInFlightEligible(m, lt) {
		return false
	}
	if sched.InFlightInto(reqTS, resTS, targetStart) {
		return true
	}
	// Tied-start windows (e.g. t2.Start == t3.Start): WindowSchedule.GapBefore
	// returns false when multiple windows share targetStart. Fail closed
	// whenever a gap recording started before targetStart and finished at or
	// after targetStart with no intervening test window.
	if reqTS.IsZero() || resTS.IsZero() || !reqTS.Before(targetStart) || resTS.Before(targetStart) {
		return false
	}
	if sched.Contains(recTS) || sched.Contains(reqTS) {
		return false
	}
	nextIdx := sched.CurrentIndex(reqTS) + 1
	return nextIdx >= 0 && nextIdx < sched.Len() && sched.Window(nextIdx).Start.Equal(targetStart)
}

func isLearnInFlightEligible(m *models.Mock, lt models.Lifetime) bool {
	return m != nil && !models.WindowBound(m.Kind) && lt == models.LifetimePerTest && !models.IsCarryOver(m) && !models.IsAnswerPlaced(m)
}

func effectiveLearnLifetime(m *models.Mock) models.Lifetime {
	if m == nil || models.WindowBound(m.Kind) {
		return models.LifetimePerTest
	}
	if m.TestModeInfo.LifetimeDerived {
		return m.TestModeInfo.Lifetime
	}
	if m.TestModeInfo.Lifetime != models.LifetimePerTest {
		return m.TestModeInfo.Lifetime
	}
	if m.RecordedAsState() {
		return models.LifetimeSession
	}
	return models.LifetimePerTest
}

func recordingLearnTimestamp(m *models.Mock) time.Time {
	if m == nil {
		return time.Time{}
	}
	if ts := models.PlaceOf(m); !ts.IsZero() {
		return ts
	}
	if m.PayloadOnDisk() {
		if od := m.OnDiskView(); od != nil {
			return od.RecordedAt()
		}
	}
	return time.Time{}
}

func positiveOrDefault(v, def int) int {
	if v > 0 {
		return v
	}
	return def
}
