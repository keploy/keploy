package mocknoise

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

const (
	// DefaultLearnSetMaxKeys bounds distinct (Kind, Namespace) snapshots held
	// per store so memory stays bounded across all protocols.
	DefaultLearnSetMaxKeys = 32
	// DefaultLearnSetMaxMocksPerKey bounds recordings stored in one snapshot.
	DefaultLearnSetMaxMocksPerKey = 50_000
	// DefaultLearnSetMaxBytesPerKey bounds estimated bytes for one snapshot.
	DefaultLearnSetMaxBytesPerKey = 32 << 20
	// DefaultLearnSetMaxTotalBytes bounds estimated bytes across the whole store.
	DefaultLearnSetMaxTotalBytes = 64 << 20
	// DefaultLearnSetMaxConcurrentLoads bounds parallel cold loads per store.
	DefaultLearnSetMaxConcurrentLoads = 8

	// LearnSetEntryBaseBytes is the fixed per-snapshot accounting overhead.
	LearnSetEntryBaseBytes = 128

	learnSetPerMockOverhead       = 256
	maxLearnSetWaitRetries        = 4
	maxLearnSetSyncRearms         = 4
	learnSetArmInCall       int32 = 0
	learnSetArmSuppress     int32 = 1
	learnSetArmDone         int32 = 2
)

// ErrLearnSetLoadPanicked is returned to callers if a LearnSetLoader panics.
var ErrLearnSetLoadPanicked = errors.New("learn set cache loader panicked")

// ErrLearnSetNilMock is returned when a loader produces a nil *models.Mock.
var ErrLearnSetNilMock = errors.New("learn set loader returned nil mock")

// ErrLearnSetTooLarge is returned when a key's whole-set learning snapshot
// exceeds the configured mock count or request/metadata byte limits.
// LearnSetCache remembers this error per (setGen, rulesGen, key) so oversized
// sets scan at most once per set generation rather than reloading on every call.
var ErrLearnSetTooLarge = errors.New("learn set cache snapshot exceeds limits")

// LearnSetCacheKey identifies one cached whole-set learning load inside a
// LearnSetCache. Protocols sharing models.GENERIC must supply a non-empty
// Namespace so their snapshots stay isolated.
type LearnSetCacheKey struct {
	Kind      models.Kind
	Namespace string
}

// LearnSetLoader loads all recordings of one parser's kind for the current
// recording set. LearnSetCache executes it on a context detached from the
// initiating caller so caller-1 cancellation never aborts the load for other
// waiting callers; the context is cancelled only when the set changes, the
// store closes, or Reset is called.
//
// Returning complete=false, err!=nil, or any nil element in mocks fails closed
// and ensures nothing is cached.
type LearnSetLoader func(ctx context.Context) (mocks []*models.Mock, complete bool, err error)

// LearnSetStore abstracts the underlying recording store lifecycle hooks.
// Protocol parsers normally obtain a wired cache via integrations.LearnSetCacheFor.
type LearnSetStore interface {
	RecordedSetGen() (uint64, bool)
	StagingEpoch() (uint64, bool)
	RulesGen() uint64
	KeptGen(gen uint64) bool
	WhenRestaged(slot any, release func()) bool
}

// LearnSetCacheLimits configures bounded memory and concurrency caps for a
// LearnSetCache. Non-positive fields fall back to defaults and values above
// the built-in ceilings are clamped so memory stays bounded store-wide.
type LearnSetCacheLimits struct {
	MaxKeys            int
	MaxMocksPerKey     int
	MaxBytesPerKey     int64
	MaxTotalBytes      int64
	MaxConcurrentLoads int
}

func (l LearnSetCacheLimits) normalized() LearnSetCacheLimits {
	if l.MaxKeys <= 0 || l.MaxKeys > DefaultLearnSetMaxKeys {
		l.MaxKeys = DefaultLearnSetMaxKeys
	}
	if l.MaxMocksPerKey <= 0 || l.MaxMocksPerKey > DefaultLearnSetMaxMocksPerKey {
		l.MaxMocksPerKey = DefaultLearnSetMaxMocksPerKey
	}
	if l.MaxBytesPerKey <= 0 || l.MaxBytesPerKey > DefaultLearnSetMaxBytesPerKey {
		l.MaxBytesPerKey = DefaultLearnSetMaxBytesPerKey
	}
	if l.MaxTotalBytes <= 0 || l.MaxTotalBytes > DefaultLearnSetMaxTotalBytes {
		l.MaxTotalBytes = DefaultLearnSetMaxTotalBytes
	}
	if l.MaxTotalBytes < l.MaxBytesPerKey {
		l.MaxBytesPerKey = l.MaxTotalBytes
	}
	if l.MaxConcurrentLoads <= 0 || l.MaxConcurrentLoads > DefaultLearnSetMaxConcurrentLoads {
		l.MaxConcurrentLoads = DefaultLearnSetMaxConcurrentLoads
	}
	return l
}

// LearnSetCacheStats exposes read-only diagnostics for tests and observability.
type LearnSetCacheStats struct {
	Entries         int
	TooLargeKeys    int
	TotalMocks      int
	TotalBytes      int64
	PeakTotalBytes  int64
	ActiveLoads     int
	PeakActiveLoads int
	Builds          int64
	Hits            int64
}

// LearnSetSnapshot is an immutable whole-set snapshot of recordings for one
// (setGen, rulesGen, Kind, Namespace). It exposes only read-only views and
// never copies its backing slice per caller.
type LearnSetSnapshot struct {
	mocks    []*models.Mock
	setGen   uint64
	rulesGen uint64
	byteSize int64
}

// Len returns the number of recordings in the snapshot.
func (s *LearnSetSnapshot) Len() int {
	if s == nil {
		return 0
	}
	return len(s.mocks)
}

// At returns the recording at index i, or nil if out of range.
func (s *LearnSetSnapshot) At(i int) *models.Mock {
	if s == nil || i < 0 || i >= len(s.mocks) {
		return nil
	}
	return s.mocks[i]
}

// Range iterates every recording in the snapshot in order until visit returns
// false. Returns true when every recording was visited.
func (s *LearnSetSnapshot) Range(visit func(*models.Mock) bool) bool {
	if s == nil || visit == nil {
		return s != nil
	}
	for _, m := range s.mocks {
		if !visit(m) {
			return false
		}
	}
	return true
}

// AsSource returns a zero-copy source function directly assignable to
// CollectForLearnRequest.Source.
func (s *LearnSetSnapshot) AsSource() func(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	return func(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
		if s == nil {
			return false, nil
		}
		if visit == nil {
			return true, nil
		}
		for _, m := range s.mocks {
			rec := m
			if !visit(rec.Name, func() (*models.Mock, error) { return rec, nil }) {
				return true, nil
			}
		}
		return true, nil
	}
}

// SetGen returns the recording set generation this snapshot was loaded for.
func (s *LearnSetSnapshot) SetGen() uint64 {
	if s == nil {
		return 0
	}
	return s.setGen
}

// RulesGen returns the mock rules generation this snapshot was loaded for.
func (s *LearnSetSnapshot) RulesGen() uint64 {
	if s == nil {
		return 0
	}
	return s.rulesGen
}

// ByteSize returns the estimated byte footprint accounted for this snapshot.
func (s *LearnSetSnapshot) ByteSize() int64 {
	if s == nil {
		return 0
	}
	return s.byteSize
}

type learnSetFlight struct {
	done       chan struct{}
	cancelLoad context.CancelFunc
	snap       *LearnSetSnapshot
	ok         bool
	stale      bool
	err        error
}

type learnSetRestageSlot struct{}

// LearnSetCache is a bounded, singleflight, immutable whole-set learning cache
// attached once per recording store. Snapshots survive mid-set test/pause
// window slides, drop immediately when the set generation or mock rules move
// or when the store closes, never retain failed/incomplete/panicking loads,
// and run each cold load on a detached context so caller-1 cancellation never
// stops other waiting callers.
type LearnSetCache struct {
	store     LearnSetStore
	limits    LearnSetCacheLimits
	leaderSem chan struct{}

	mu              sync.Mutex
	hooked          bool
	hasSet          bool
	setRecGen       uint64
	setRulesGen     uint64
	entries         map[LearnSetCacheKey]*LearnSetSnapshot
	order           []LearnSetCacheKey
	tooLarge        map[LearnSetCacheKey]struct{}
	tooLargeOrder   []LearnSetCacheKey
	totalMocks      int
	totalBytes      int64
	peakTotalBytes  int64
	inFlight        map[LearnSetCacheKey]*learnSetFlight
	activeLoads     int
	peakActiveLoads int
	builds          int64
	hits            int64
}

// NewLearnSetCache creates a LearnSetCache with default bounded limits.
func NewLearnSetCache(store LearnSetStore) *LearnSetCache {
	return NewLearnSetCacheWithLimits(store, LearnSetCacheLimits{})
}

// NewLearnSetCacheWithLimits creates a LearnSetCache with explicit limits.
func NewLearnSetCacheWithLimits(store LearnSetStore, limits LearnSetCacheLimits) *LearnSetCache {
	lim := limits.normalized()
	return &LearnSetCache{
		store:     store,
		limits:    lim,
		leaderSem: make(chan struct{}, lim.MaxConcurrentLoads),
	}
}

// Stats returns a point-in-time snapshot of cache counters and memory usage.
func (c *LearnSetCache) Stats() LearnSetCacheStats {
	if c == nil {
		return LearnSetCacheStats{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return LearnSetCacheStats{
		Entries:         len(c.entries),
		TooLargeKeys:    len(c.tooLarge),
		TotalMocks:      c.totalMocks,
		TotalBytes:      c.totalBytes,
		PeakTotalBytes:  c.peakTotalBytes,
		ActiveLoads:     c.activeLoads,
		PeakActiveLoads: c.peakActiveLoads,
		Builds:          c.builds,
		Hits:            c.hits,
	}
}

// Reset immediately drops all cached snapshots and cancels any in-flight loads.
func (c *LearnSetCache) Reset() {
	if c == nil {
		return
	}
	c.mu.Lock()
	cancels := c.clearLocked()
	c.mu.Unlock()
	cancelAllLearnSetLoads(cancels)
}

// LoadLearnSetUncached executes load directly without caching, enforcing ctx
// cancellation, panic recovery, nil-element rejection, and immutable snapshot
// construction under default limits.
func LoadLearnSetUncached(ctx context.Context, load LearnSetLoader) (*LearnSetSnapshot, bool, error) {
	return loadLearnSetUncachedWithLimits(ctx, load, LearnSetCacheLimits{}.normalized())
}

func loadLearnSetUncachedWithLimits(
	ctx context.Context,
	load LearnSetLoader,
	lim LearnSetCacheLimits,
) (snap *LearnSetSnapshot, ok bool, err error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	if load == nil {
		return nil, false, nil
	}
	runCtx := ctx
	if runCtx == nil {
		runCtx = context.Background()
	}
	var mocks []*models.Mock
	var complete bool
	var loadErr error
	var built *LearnSetSnapshot
	var buildErr error
	var okBuild bool
	panicked := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				panicked = true
			}
		}()
		mocks, complete, loadErr = load(runCtx)
		if loadErr != nil || !complete {
			return
		}
		if ctx != nil && ctx.Err() != nil {
			return
		}
		built, buildErr, okBuild = buildImmutableLearnSetSnapshot(mocks, 0, 0, lim)
	}()
	if panicked {
		return nil, false, ErrLearnSetLoadPanicked
	}
	if loadErr != nil || !complete {
		return nil, false, loadErr
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	if buildErr != nil {
		return nil, false, buildErr
	}
	if !okBuild {
		return nil, false, nil
	}
	return built, true, nil
}

// GetOrLoad returns the immutable whole-set snapshot for key, loading it at
// most once per (store, setGen, rulesGen, key) across concurrent callers.
func (c *LearnSetCache) GetOrLoad(ctx context.Context, key LearnSetCacheKey, load LearnSetLoader) (*LearnSetSnapshot, bool, error) {
	return c.GetOrLoadForSet(ctx, 0, key, load)
}

// GetOrLoadForSet behaves like GetOrLoad, except when pinnedRecGen != 0 it
// fails closed (nil, false, nil) if the store moves away from pinnedRecGen
// rather than retrying onto a newer recording set. Used by per-call heldScope
// wrappers so a Set-1 caller can never receive Set-2 recordings.
func (c *LearnSetCache) GetOrLoadForSet(ctx context.Context, pinnedRecGen uint64, key LearnSetCacheKey, load LearnSetLoader) (*LearnSetSnapshot, bool, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	if load == nil || (key.Kind == "" && key.Namespace == "") {
		return nil, false, nil
	}
	if c == nil {
		return LoadLearnSetUncached(ctx, load)
	}
	if c.store == nil {
		return loadLearnSetUncachedWithLimits(ctx, load, c.limits)
	}

	for waitRound := 0; waitRound <= maxLearnSetWaitRetries; waitRound++ {
		if ctx != nil && ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		recGen, hasRec, epoch, hasEpoch, rulesGen := c.readStoreState()
		if !hasRec || recGen == 0 {
			// Closed or unindexed store: fail closed without caching.
			return nil, false, nil
		}
		if pinnedRecGen != 0 && recGen != pinnedRecGen {
			// Pinned caller's set is no longer live: never serve another set.
			return nil, false, nil
		}
		if !c.store.KeptGen(recGen) || (hasEpoch && (epoch == 0 || !c.store.KeptGen(epoch))) {
			if hasEpoch && epoch == 0 {
				return nil, false, nil
			}
			// Elsewhere/unkept view: never cache or disturb the live set cache.
			return loadLearnSetUncachedWithLimits(ctx, load, c.limits)
		}
		if !c.armWhenRestaged() {
			// Store could not arm restage/close notifications (returned false,
			// panicked, or went stale during registration): fail closed rather
			// than retaining unhooked entries past Close().
			return nil, false, nil
		}

		c.mu.Lock()
		if c.isOlderSetLocked(recGen, rulesGen) {
			c.mu.Unlock()
			if pinnedRecGen != 0 {
				return nil, false, nil
			}
			return loadLearnSetUncachedWithLimits(ctx, load, c.limits)
		}
		var cancels []context.CancelFunc
		if !c.hasSet || c.setRecGen != recGen || c.setRulesGen != rulesGen {
			cancels = c.resetSetLocked(recGen, rulesGen)
		}
		if snap, ok := c.entries[key]; ok {
			c.hits++
			c.mu.Unlock()
			cancelAllLearnSetLoads(cancels)
			return snap, true, nil
		}
		if _, oversized := c.tooLarge[key]; oversized {
			c.hits++
			c.mu.Unlock()
			cancelAllLearnSetLoads(cancels)
			return nil, false, ErrLearnSetTooLarge
		}
		if existing, waiting := c.inFlight[key]; waiting {
			c.mu.Unlock()
			cancelAllLearnSetLoads(cancels)
			snap, ok, retry, err := waitLearnSetFlight(ctx, existing)
			if err != nil {
				return nil, false, err
			}
			if ok {
				if pinnedRecGen != 0 && snap.SetGen() != pinnedRecGen {
					return nil, false, nil
				}
				return snap, true, nil
			}
			if retry && pinnedRecGen == 0 && waitRound < maxLearnSetWaitRetries {
				continue
			}
			return nil, false, nil
		}

		detached := context.Background()
		if ctx != nil {
			detached = context.WithoutCancel(ctx)
		}
		loadCtx, cancelLoad := context.WithCancel(detached)
		call := &learnSetFlight{
			done:       make(chan struct{}),
			cancelLoad: cancelLoad,
		}
		if c.inFlight == nil {
			c.inFlight = make(map[LearnSetCacheKey]*learnSetFlight, 4)
		}
		c.inFlight[key] = call
		c.mu.Unlock()
		cancelAllLearnSetLoads(cancels)

		go c.runLeader(loadCtx, call, key, recGen, rulesGen, load)

		snap, ok, retry, err := waitLearnSetFlight(ctx, call)
		if err != nil {
			return nil, false, err
		}
		if ok {
			if pinnedRecGen != 0 && snap.SetGen() != pinnedRecGen {
				return nil, false, nil
			}
			return snap, true, nil
		}
		if retry && pinnedRecGen == 0 && waitRound < maxLearnSetWaitRetries {
			continue
		}
		return nil, false, nil
	}

	return nil, false, nil
}

func waitLearnSetFlight(ctx context.Context, call *learnSetFlight) (snap *LearnSetSnapshot, ok bool, retry bool, err error) {
	if ctx != nil {
		select {
		case <-call.done:
		default:
			select {
			case <-call.done:
			case <-ctx.Done():
				return nil, false, false, ctx.Err()
			}
		}
	} else {
		<-call.done
	}
	if call.ok && call.snap != nil {
		return call.snap, true, false, nil
	}
	if call.err != nil {
		return nil, false, false, call.err
	}
	return nil, false, call.stale, nil
}

func (c *LearnSetCache) runLeader(
	loadCtx context.Context,
	call *learnSetFlight,
	key LearnSetCacheKey,
	snapRecGen uint64,
	snapRulesGen uint64,
	load LearnSetLoader,
) {
	published := false
	acquiredSem := false
	countedActive := false
	defer func() {
		if r := recover(); r != nil {
			if !published {
				call.err = ErrLearnSetLoadPanicked
				call.ok = false
				call.snap = nil
			}
		}
		if countedActive {
			c.mu.Lock()
			c.activeLoads--
			c.mu.Unlock()
		}
		if acquiredSem {
			<-c.leaderSem
		}
		if !published {
			c.mu.Lock()
			if c.inFlight != nil && c.inFlight[key] == call {
				delete(c.inFlight, key)
			}
			c.mu.Unlock()
			close(call.done)
		}
		call.cancelLoad()
	}()

	if loadCtx.Err() != nil {
		call.stale = true
		return
	}
	select {
	case c.leaderSem <- struct{}{}:
		acquiredSem = true
	case <-loadCtx.Done():
		call.stale = true
		return
	}
	if loadCtx.Err() != nil {
		call.stale = true
		return
	}

	c.mu.Lock()
	c.activeLoads++
	countedActive = true
	if c.activeLoads > c.peakActiveLoads {
		c.peakActiveLoads = c.activeLoads
	}
	c.builds++
	c.mu.Unlock()

	mocks, complete, err := load(loadCtx)

	postRec, postHasRec, postEpoch, postHasEpoch, postRules := c.readStoreState()
	samePost := postHasRec && postRec == snapRecGen && c.store.KeptGen(postRec) &&
		(!postHasEpoch || (postEpoch != 0 && c.store.KeptGen(postEpoch))) &&
		postRules == snapRulesGen
	stale := !samePost || loadCtx.Err() != nil

	var snap *LearnSetSnapshot
	shareable := false
	if err == nil && complete && !stale {
		built, buildErr, okBuild := buildImmutableLearnSetSnapshot(mocks, snapRecGen, snapRulesGen, c.limits)
		if buildErr != nil {
			err = buildErr
		} else if okBuild {
			snap = built
			shareable = true
		}
	}
	tooLarge := !stale && errors.Is(err, ErrLearnSetTooLarge)

	needRearm := false
	c.mu.Lock()
	snapOK := c.hasSet && c.setRecGen == snapRecGen && c.setRulesGen == snapRulesGen
	if shareable && snapOK {
		c.putEntryLocked(key, snap)
		needRearm = !c.hooked && len(c.entries) > 0
		call.snap = snap
		call.ok = true
	} else if tooLarge && snapOK {
		c.putTooLargeLocked(key)
		needRearm = !c.hooked && len(c.tooLarge) > 0
		call.snap = nil
		call.ok = false
		call.err = ErrLearnSetTooLarge
		call.stale = false
	} else if stale || !snapOK {
		// Set or rules moved (or store closed) mid-load: mark stale so callers
		// whose own ctx is still live retry cleanly onto the new set (or fail
		// closed if the store closed) instead of seeing a synthetic cancel error.
		call.snap = nil
		call.ok = false
		call.err = nil
		call.stale = true
	} else {
		call.snap = nil
		call.ok = false
		call.err = err
		call.stale = false
	}
	if c.inFlight != nil && c.inFlight[key] == call {
		delete(c.inFlight, key)
	}
	published = true
	c.mu.Unlock()

	if needRearm {
		rearmOK := false
		defer func() {
			if !rearmOK {
				c.mu.Lock()
				var cancels []context.CancelFunc
				if c.hasSet && c.setRecGen == snapRecGen && c.setRulesGen == snapRulesGen {
					cancels = c.clearLocked()
				}
				c.mu.Unlock()
				cancelAllLearnSetLoads(cancels)
				call.snap = nil
				call.ok = false
				call.err = nil
				call.stale = true
			}
			close(call.done)
		}()
		if c.matchesLiveSet(snapRecGen, snapRulesGen) &&
			!c.clearIfSetStale() &&
			c.armWhenRestaged() &&
			c.matchesLiveSet(snapRecGen, snapRulesGen) {
			rearmOK = true
		}
		return
	}

	close(call.done)
}

func (c *LearnSetCache) matchesLiveSet(recGen, rulesGen uint64) bool {
	curRec, hasRec, curEpoch, hasEpoch, curRules := c.readStoreState()
	if !hasRec || curRec == 0 || !c.store.KeptGen(curRec) ||
		(hasEpoch && (curEpoch == 0 || !c.store.KeptGen(curEpoch))) ||
		curRec != recGen || curRules != rulesGen {
		return false
	}
	c.mu.Lock()
	ok := c.hasSet && c.setRecGen == recGen && c.setRulesGen == rulesGen
	c.mu.Unlock()
	return ok
}

func (c *LearnSetCache) readStoreState() (recGen uint64, hasRec bool, epoch uint64, hasEpoch bool, rulesGen uint64) {
	recGen, hasRec = c.store.RecordedSetGen()
	epoch, hasEpoch = c.store.StagingEpoch()
	rulesGen = c.store.RulesGen()
	return recGen, hasRec, epoch, hasEpoch, rulesGen
}

func (c *LearnSetCache) isOlderSetLocked(recGen, rulesGen uint64) bool {
	if !c.hasSet {
		return false
	}
	if recGen != c.setRecGen {
		return recGen < c.setRecGen
	}
	return rulesGen < c.setRulesGen
}

func (c *LearnSetCache) clearLocked() []context.CancelFunc {
	cancels := c.collectInFlightCancelsLocked()
	c.hooked = false
	c.hasSet = false
	c.setRecGen = 0
	c.setRulesGen = 0
	c.entries = nil
	c.order = nil
	c.tooLarge = nil
	c.tooLargeOrder = nil
	c.totalMocks = 0
	c.totalBytes = 0
	c.inFlight = nil
	return cancels
}

func (c *LearnSetCache) resetSetLocked(recGen, rulesGen uint64) []context.CancelFunc {
	cancels := c.collectInFlightCancelsLocked()
	c.hasSet = true
	c.setRecGen = recGen
	c.setRulesGen = rulesGen
	c.entries = nil
	c.order = nil
	c.tooLarge = nil
	c.tooLargeOrder = nil
	c.totalMocks = 0
	c.totalBytes = 0
	c.inFlight = nil
	return cancels
}

func (c *LearnSetCache) collectInFlightCancelsLocked() []context.CancelFunc {
	if len(c.inFlight) == 0 {
		return nil
	}
	cancels := make([]context.CancelFunc, 0, len(c.inFlight))
	for _, fl := range c.inFlight {
		if fl != nil && fl.cancelLoad != nil {
			cancels = append(cancels, fl.cancelLoad)
		}
	}
	return cancels
}

func cancelAllLearnSetLoads(cancels []context.CancelFunc) {
	for _, fn := range cancels {
		fn()
	}
}

func (c *LearnSetCache) deleteEntryLocked(key LearnSetCacheKey) {
	old, exists := c.entries[key]
	if !exists {
		return
	}
	c.totalMocks -= len(old.mocks)
	c.totalBytes -= old.byteSize
	delete(c.entries, key)
	kept := c.order[:0]
	for _, k := range c.order {
		if k != key {
			kept = append(kept, k)
		}
	}
	for i := len(kept); i < len(c.order); i++ {
		c.order[i] = LearnSetCacheKey{}
	}
	c.order = kept
	if c.totalBytes < 0 {
		c.totalBytes = 0
	}
	if c.totalMocks < 0 {
		c.totalMocks = 0
	}
	if len(c.order) == 0 {
		c.order = nil
	}
}

func (c *LearnSetCache) deleteTooLargeLocked(key LearnSetCacheKey) {
	if _, exists := c.tooLarge[key]; !exists {
		return
	}
	delete(c.tooLarge, key)
	kept := c.tooLargeOrder[:0]
	for _, k := range c.tooLargeOrder {
		if k != key {
			kept = append(kept, k)
		}
	}
	for i := len(kept); i < len(c.tooLargeOrder); i++ {
		c.tooLargeOrder[i] = LearnSetCacheKey{}
	}
	c.tooLargeOrder = kept
	if len(c.tooLargeOrder) == 0 {
		c.tooLargeOrder = nil
	}
}

func (c *LearnSetCache) putTooLargeLocked(key LearnSetCacheKey) {
	c.deleteEntryLocked(key)
	c.deleteTooLargeLocked(key)
	if c.tooLarge == nil {
		c.tooLarge = make(map[LearnSetCacheKey]struct{}, 4)
	}
	maxTooLarge := c.limits.MaxKeys * 4
	if maxTooLarge < 128 {
		maxTooLarge = 128
	}
	for len(c.tooLargeOrder) > 0 && len(c.tooLarge) >= maxTooLarge {
		oldest := c.tooLargeOrder[0]
		c.tooLargeOrder[0] = LearnSetCacheKey{}
		c.tooLargeOrder = c.tooLargeOrder[1:]
		delete(c.tooLarge, oldest)
	}
	if len(c.tooLargeOrder) == 0 {
		c.tooLargeOrder = nil
	}
	c.tooLarge[key] = struct{}{}
	c.tooLargeOrder = append(c.tooLargeOrder, key)
}

func (c *LearnSetCache) putEntryLocked(key LearnSetCacheKey, snap *LearnSetSnapshot) {
	if snap == nil || snap.byteSize > c.limits.MaxTotalBytes {
		return
	}
	c.deleteTooLargeLocked(key)
	if c.entries == nil {
		c.entries = make(map[LearnSetCacheKey]*LearnSetSnapshot, 4)
	}
	c.deleteEntryLocked(key)
	for len(c.order) > 0 && (len(c.entries) >= c.limits.MaxKeys || c.totalBytes+snap.byteSize > c.limits.MaxTotalBytes) {
		oldest := c.order[0]
		c.order[0] = LearnSetCacheKey{}
		c.order = c.order[1:]
		if prev, ok := c.entries[oldest]; ok {
			delete(c.entries, oldest)
			c.totalMocks -= len(prev.mocks)
			c.totalBytes -= prev.byteSize
		}
	}
	if c.totalBytes < 0 {
		c.totalBytes = 0
	}
	if c.totalMocks < 0 {
		c.totalMocks = 0
	}
	if len(c.order) == 0 {
		c.order = nil
	}
	c.entries[key] = snap
	c.order = append(c.order, key)
	c.totalMocks += len(snap.mocks)
	c.totalBytes += snap.byteSize
	if c.totalBytes > c.peakTotalBytes {
		c.peakTotalBytes = c.totalBytes
	}
}

func (c *LearnSetCache) onRestaged() bool {
	curRec, hasRec, curEpoch, hasEpoch, curRules := c.readStoreState()
	curValid := hasRec && curRec != 0 && c.store.KeptGen(curRec) &&
		(!hasEpoch || (curEpoch != 0 && c.store.KeptGen(curEpoch)))
	rearm := false
	var cancels []context.CancelFunc
	c.mu.Lock()
	c.hooked = false
	switch {
	case !curValid:
		cancels = c.clearLocked()
	case c.isOlderSetLocked(curRec, curRules):
		// Store already advanced past our pre-lock read; keep newer set armed.
		rearm = len(c.entries) > 0 || len(c.tooLarge) > 0 || len(c.inFlight) > 0
	case c.hasSet && curRec == c.setRecGen && curRules == c.setRulesGen:
		// Mid-set window slide within the same set: keep whole-set snapshots.
		rearm = len(c.entries) > 0 || len(c.tooLarge) > 0 || len(c.inFlight) > 0
	default:
		cancels = c.clearLocked()
	}
	c.mu.Unlock()
	cancelAllLearnSetLoads(cancels)
	return rearm
}

func (c *LearnSetCache) clearIfSetStale() bool {
	curRec, hasRec, curEpoch, hasEpoch, curRules := c.readStoreState()
	curValid := hasRec && curRec != 0 && c.store.KeptGen(curRec) &&
		(!hasEpoch || (curEpoch != 0 && c.store.KeptGen(curEpoch)))
	var cancels []context.CancelFunc
	stale := false
	c.mu.Lock()
	if !curValid {
		cancels = c.clearLocked()
		stale = true
		c.mu.Unlock()
		cancelAllLearnSetLoads(cancels)
		return stale
	}
	if !c.hasSet {
		c.mu.Unlock()
		return false
	}
	if c.isOlderSetLocked(curRec, curRules) {
		c.mu.Unlock()
		return false
	}
	if curRec != c.setRecGen || curRules != c.setRulesGen {
		cancels = c.clearLocked()
		stale = true
	}
	c.mu.Unlock()
	cancelAllLearnSetLoads(cancels)
	return stale
}

func (c *LearnSetCache) armWhenRestaged() bool {
	for attempt := 0; attempt < maxLearnSetSyncRearms; attempt++ {
		c.mu.Lock()
		if c.hooked {
			c.mu.Unlock()
			return true
		}
		c.hooked = true
		c.mu.Unlock()
		// Register WhenRestaged outside c.mu to prevent lock-order inversion
		// with store locks (e.g. MockManager.swapMu). Guard both panics and a
		// false return so c.hooked can never stay stuck true without a live hook.
		var state atomic.Int32
		registered := false
		func() {
			defer func() {
				if r := recover(); r != nil {
					registered = false
				}
				if !registered {
					c.mu.Lock()
					cancels := c.clearLocked()
					c.mu.Unlock()
					cancelAllLearnSetLoads(cancels)
				}
			}()
			registered = c.store.WhenRestaged(learnSetRestageSlot{}, func() {
				if !c.onRestaged() {
					return
				}
				// Hand re-arm back to the registering goroutine if WhenRestaged has
				// not returned yet (synchronous re-entry or async preemption race).
				if state.CompareAndSwap(learnSetArmInCall, learnSetArmSuppress) || state.Load() == learnSetArmSuppress {
					return
				}
				c.armWhenRestaged()
			})
		}()
		if !registered {
			return false
		}
		suppressed := !state.CompareAndSwap(learnSetArmInCall, learnSetArmDone)
		if c.clearIfSetStale() {
			return false
		}
		if !suppressed {
			return true
		}
	}
	// Bounded synchronous same-set re-entry exhausted: fail closed so snapshots
	// never survive unhooked across store Close().
	c.mu.Lock()
	var cancels []context.CancelFunc
	if !c.hooked {
		cancels = c.clearLocked()
	}
	c.mu.Unlock()
	cancelAllLearnSetLoads(cancels)
	return false
}

// ProjectLearnSetMock returns a lightweight shallow copy of m holding only the
// request half, metadata, noise, timestamps, and runtime identity that learning
// inspects. Response payloads, spilled-response hydrators, and on-disk parked
// byte counts are dropped so LearnSetCache never retains or charges responses.
func ProjectLearnSetMock(m *models.Mock) *models.Mock {
	if m == nil {
		return nil
	}
	return &models.Mock{
		Version:         m.Version,
		Name:            m.Name,
		Kind:            m.Kind,
		TestModeInfo:    m.TestModeInfo,
		ConnectionID:    m.ConnectionID,
		Start:           m.Start,
		StartRef:        m.StartRef,
		Origin:          m.Origin,
		OutsideRequests: m.OutsideRequests,
		Noise:           m.Noise,
		Spec: models.MockSpec{
			Metadata:           m.Spec.Metadata,
			GenericRequests:    m.Spec.GenericRequests,
			HTTPReq:            m.Spec.HTTPReq,
			Created:            m.Spec.Created,
			MongoRequests:      m.Spec.MongoRequests,
			PostgresRequestsV2: m.Spec.PostgresRequestsV2,
			GRPCReq:            m.Spec.GRPCReq,
			MySQLRequests:      m.Spec.MySQLRequests,
			DNSReq:             m.Spec.DNSReq,
			HTTP2Req:           m.Spec.HTTP2Req,
			ReqTimestampMock:   m.Spec.ReqTimestampMock,
			ResTimestampMock:   m.Spec.ResTimestampMock,
			PostgresV3:         projectPostgresV3Request(m.Spec.PostgresV3),
			ReqBodyNoise:       m.Spec.ReqBodyNoise,
			Variables:          m.Spec.Variables,
			Clocks:             m.Spec.Clocks,
		},
	}
}

func projectPostgresV3Request(pg *models.PostgresV3Spec) *models.PostgresV3Spec {
	if pg == nil {
		return nil
	}
	out := &models.PostgresV3Spec{
		Type:    pg.Type,
		Session: pg.Session,
	}
	if pg.Query != nil {
		q := *pg.Query
		q.Response = nil
		q.SideEffects = nil
		out.Query = &q
	}
	return out
}

// NewLearnSetSourceLoader wraps a streaming recording source into a
// LearnSetLoader that projects each accepted mock to its request/metadata half,
// counts mocks and estimated in-memory bytes while loading, and stops early
// returning ErrLearnSetTooLarge as soon as the configured limits are exceeded.
func NewLearnSetSourceLoader(
	source func(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error),
	accept func(*models.Mock) bool,
	limits LearnSetCacheLimits,
) LearnSetLoader {
	lim := limits.normalized()
	return func(ctx context.Context) ([]*models.Mock, bool, error) {
		if ctx != nil && ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		if source == nil {
			return nil, false, nil
		}
		var out []*models.Mock
		var loadErr error
		tooLarge := false
		totalBytes := int64(LearnSetEntryBaseBytes)
		whole, err := source(func(_ string, load func() (*models.Mock, error)) bool {
			if ctx != nil && ctx.Err() != nil {
				loadErr = ctx.Err()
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
			if accept != nil && !accept(m) {
				return true
			}
			if len(out)+1 > lim.MaxMocksPerKey {
				tooLarge = true
				out = nil
				return false
			}
			pm := ProjectLearnSetMock(m)
			totalBytes += EstimateLearnSetMockBytes(pm)
			if totalBytes > lim.MaxBytesPerKey || totalBytes > lim.MaxTotalBytes {
				tooLarge = true
				out = nil
				return false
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
		if ctx != nil && ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		if tooLarge {
			return nil, false, ErrLearnSetTooLarge
		}
		if !whole {
			return nil, false, nil
		}
		return out, true, nil
	}
}

func buildImmutableLearnSetSnapshot(
	mocks []*models.Mock,
	setGen uint64,
	rulesGen uint64,
	lim LearnSetCacheLimits,
) (*LearnSetSnapshot, error, bool) {
	if len(mocks) > lim.MaxMocksPerKey {
		return nil, ErrLearnSetTooLarge, false
	}
	totalBytes := int64(LearnSetEntryBaseBytes)
	frozen := make([]*models.Mock, len(mocks))
	for i, m := range mocks {
		if m == nil {
			return nil, ErrLearnSetNilMock, false
		}
		pm := ProjectLearnSetMock(m)
		frozen[i] = pm
		totalBytes += EstimateLearnSetMockBytes(pm)
		if totalBytes > lim.MaxBytesPerKey || totalBytes > lim.MaxTotalBytes {
			return nil, ErrLearnSetTooLarge, false
		}
	}
	return &LearnSetSnapshot{
		mocks:    frozen,
		setGen:   setGen,
		rulesGen: rulesGen,
		byteSize: totalBytes,
	}, nil, true
}

// EstimateLearnSetMockBytes estimates the in-memory footprint of what
// LearnSetCache actually retains for m: the request half, metadata, noise,
// and learning annotations. Response payloads and on-disk parked response sizes
// (m.StoredSize()) are deliberately excluded because LearnSetSnapshot strips
// response fields and never holds parked responses in memory.
func EstimateLearnSetMockBytes(m *models.Mock) int64 {
	if m == nil {
		return 0
	}
	n := int64(learnSetPerMockOverhead) + int64(len(m.Version)) + int64(len(m.Kind)) +
		int64(len(m.Name)) + int64(len(m.ConnectionID)) + int64(len(m.Start)) + int64(len(m.StartRef))
	if m.Origin != nil {
		n += 88 + int64(len(m.Origin.Clock)) + int64(len(m.Origin.Comm)) +
			int64(len(m.Origin.Exe)) + int64(len(m.Origin.Unnamed)) + int64(len(m.Origin.Cmdline))
	}
	n += estimateStringMapBytes(m.Spec.Metadata)
	n += estimateStringSliceMapBytes(m.Spec.ReqBodyNoise)
	for _, s := range m.Noise {
		n += int64(len(s)) + 16
	}
	for k, v := range m.Spec.Variables {
		n += int64(len(k)) + 32 + estimateMockVariableBytes(v)
		if n > DefaultLearnSetMaxBytesPerKey {
			return DefaultLearnSetMaxBytesPerKey + 1
		}
	}
	for k, co := range m.Spec.Clocks {
		n += int64(len(k)) + 32 + estimateClockOffsetBytes(co)
		if n > DefaultLearnSetMaxBytesPerKey {
			return DefaultLearnSetMaxBytesPerKey + 1
		}
	}

	if m.Spec.HTTPReq != nil {
		r := m.Spec.HTTPReq
		n += int64(len(r.Method)) + int64(len(r.URL)) + int64(len(r.Body)) +
			int64(len(r.BodyRaw)) + int64(len(r.Binary)) + int64(len(r.BodyRef.Path))
		n += estimateStringMapBytes(r.Header) + estimateStringMapBytes(r.URLParams)
		for k, ls := range r.HeaderLineLengths {
			n += int64(len(k)) + 56 + int64(len(ls))*8
		}
		for i := range r.Form {
			n += 136 + int64(len(r.Form[i].Key))
			for _, v := range r.Form[i].Values {
				n += 16 + int64(len(v))
			}
			for _, p := range r.Form[i].Paths {
				n += 16 + int64(len(p))
			}
			for _, fn := range r.Form[i].FileNames {
				n += 16 + int64(len(fn))
			}
			for _, fc := range r.Form[i].FileContents {
				n += 24 + int64(len(fc))
			}
			for _, capPath := range r.Form[i].Captured {
				n += 16 + int64(len(capPath))
			}
			if n > DefaultLearnSetMaxBytesPerKey {
				return DefaultLearnSetMaxBytesPerKey + 1
			}
		}
	}
	if m.Spec.HTTP2Req != nil {
		r := m.Spec.HTTP2Req
		n += int64(len(r.Method)) + int64(len(r.Scheme)) +
			int64(len(r.URL)) + int64(len(r.Authority)) + int64(len(r.Body))
		n += estimateStringMapBytes(r.Headers)
	}
	for i := range m.Spec.GenericRequests {
		n += 48 + int64(len(m.Spec.GenericRequests[i].Origin))
		for j := range m.Spec.GenericRequests[i].Message {
			n += 32 + int64(len(m.Spec.GenericRequests[i].Message[j].Type)) +
				int64(len(m.Spec.GenericRequests[i].Message[j].Data))
			if n > DefaultLearnSetMaxBytesPerKey {
				return DefaultLearnSetMaxBytesPerKey + 1
			}
		}
		if n > DefaultLearnSetMaxBytesPerKey {
			return DefaultLearnSetMaxBytesPerKey + 1
		}
	}
	if m.Spec.GRPCReq != nil {
		r := m.Spec.GRPCReq
		n += int64(len(r.Body.DecodedData))
		for i := range r.AdditionalMessages {
			n += 32 + int64(len(r.AdditionalMessages[i].DecodedData))
			if n > DefaultLearnSetMaxBytesPerKey {
				return DefaultLearnSetMaxBytesPerKey + 1
			}
		}
		n += estimateStringMapBytes(r.Headers.PseudoHeaders) + estimateStringMapBytes(r.Headers.OrdinaryHeaders)
	}
	if m.Spec.DNSReq != nil {
		n += 16 + int64(len(m.Spec.DNSReq.Name))
	}

	budget := 65536
	addReflect := func(v any) bool {
		bytes, ok := estimateReflectBytes(reflect.ValueOf(v), 0, &budget)
		if !ok {
			return false
		}
		n += bytes
		return true
	}
	for i := range m.Spec.MongoRequests {
		n += 64
		if m.Spec.MongoRequests[i].Header != nil {
			n += 32
			if m.Spec.MongoRequests[i].Header.Length > 0 {
				n += int64(m.Spec.MongoRequests[i].Header.Length)
			}
		}
		if n > DefaultLearnSetMaxBytesPerKey {
			return DefaultLearnSetMaxBytesPerKey + 1
		}
		if !addReflect(m.Spec.MongoRequests[i].Message) {
			return DefaultLearnSetMaxBytesPerKey + 1
		}
	}
	for i := range m.Spec.MySQLRequests {
		n += 64
		b := &m.Spec.MySQLRequests[i].PacketBundle
		if b.Header != nil {
			n += 32
			if b.Header.Header != nil {
				n += 32 + int64(b.Header.Header.PayloadLength)
			}
		}
		n += estimateStringMapBytes(b.Meta)
		if n > DefaultLearnSetMaxBytesPerKey {
			return DefaultLearnSetMaxBytesPerKey + 1
		}
		if !addReflect(b.Message) {
			return DefaultLearnSetMaxBytesPerKey + 1
		}
	}
	for i := range m.Spec.PostgresRequestsV2 {
		n += 64
		for j := range m.Spec.PostgresRequestsV2[i].Packets {
			n += 64
			p := &m.Spec.PostgresRequestsV2[i].Packets[j]
			if p.Header != nil {
				n += 32
				if p.Header.Header != nil {
					n += 32 + int64(p.Header.Header.PayloadLength)
				}
			}
			n += estimateStringMapBytes(p.Meta)
			if n > DefaultLearnSetMaxBytesPerKey {
				return DefaultLearnSetMaxBytesPerKey + 1
			}
			if !addReflect(p.Message) {
				return DefaultLearnSetMaxBytesPerKey + 1
			}
		}
		if n > DefaultLearnSetMaxBytesPerKey {
			return DefaultLearnSetMaxBytesPerKey + 1
		}
	}
	if pg := m.Spec.PostgresV3; pg != nil {
		n += int64(len(pg.Type)) + 32
		if pg.Session != nil {
			s := pg.Session
			n += int64(len(s.ProtocolVersion)) + int64(len(s.SSLResponse)) +
				int64(len(s.ServerVersion)) + int64(len(s.ObservedAuthMode)) +
				estimateStringMapBytes(s.ParameterStatus) + 32
		}
		if q := pg.Query; q != nil {
			n += int64(len(q.Class)) + int64(len(q.Lifetime)) +
				int64(len(q.SQLAstHash)) + int64(len(q.SQLNormalized)) +
				int64(len(q.InvocationID)) + int64(len(q.PrecedingTxState)) +
				int64(len(q.ParamOIDs))*4 + int64(len(q.VolatilePositions))*8 +
				int64(len(q.BindFormats))*8 + int64(len(q.ResultFormats))*8 + 64
			for _, rel := range q.Relations {
				n += int64(len(rel)) + 16
			}
			if len(q.BindValues) > 0 && !addReflect(q.BindValues) {
				return DefaultLearnSetMaxBytesPerKey + 1
			}
			if len(q.Literals) > 0 && !addReflect(q.Literals) {
				return DefaultLearnSetMaxBytesPerKey + 1
			}
		}
	}
	return n
}

func estimateStringMapBytes(m map[string]string) int64 {
	var n int64
	for k, v := range m {
		n += int64(len(k)) + int64(len(v)) + 32
	}
	return n
}

func estimateStringSliceMapBytes(m map[string][]string) int64 {
	var n int64
	for k, vs := range m {
		n += int64(len(k)) + 32
		for _, v := range vs {
			n += int64(len(v)) + 16
		}
	}
	return n
}

var learnSetTimeType = reflect.TypeOf(time.Time{})

func estimateMockVariableBytes(v models.MockVariable) int64 {
	n := int64(160) + int64(len(v.Recorded)) + int64(len(v.Bind)) +
		int64(len(v.Why)) + int64(len(v.Source))
	for _, s := range v.Use {
		n += 16 + int64(len(s))
	}
	for _, s := range v.Answer {
		n += 16 + int64(len(s))
	}
	n += int64(len(v.Clock)) * 40
	if v.Minted != nil {
		n += 48 + int64(len(v.Minted.Rule)) + int64(len(v.Minted.Prefix))
	}
	for k, co := range v.ByForm {
		n += 32 + int64(len(k)) + estimateClockOffsetBytes(co)
	}
	return n
}

func estimateClockWordBytes(w models.ClockWord) int64 {
	return int64(len(w.BeforeSHA256)) + int64(len(w.AfterSHA256)) + int64(len(w.Form))
}

func estimateClockOffsetBytes(co models.ClockOffset) int64 {
	return int64(312) + int64(len(co.Zone)) + int64(len(co.Layout)) +
		int64(len(co.AppZone)) + int64(len(co.Form)) + int64(len(co.FormF)) +
		int64(len(co.Claim)) + int64(len(co.Since)) + int64(len(co.Why)) +
		estimateClockWordBytes(co.Word) + estimateClockWordBytes(co.WallWord)
}

func estimateReflectBytes(rv reflect.Value, depth int, budget *int) (int64, bool) {
	if !rv.IsValid() {
		return 0, true
	}
	if depth > 24 || *budget <= 0 {
		return 0, false
	}
	*budget--
	if rv.Type() == learnSetTimeType {
		n := int64(24)
		if rv.CanInterface() {
			if t, ok := rv.Interface().(time.Time); ok && t.Location() != nil {
				n += int64(len(t.Location().String()))
			}
		}
		return n, true
	}
	switch rv.Kind() {
	case reflect.String:
		return int64(rv.Len()), true
	case reflect.Slice:
		if rv.IsNil() {
			return 0, true
		}
		if rv.Type().Elem().Kind() == reflect.Uint8 {
			return int64(rv.Len()), true
		}
		var n int64
		for i := 0; i < rv.Len(); i++ {
			sub, ok := estimateReflectBytes(rv.Index(i), depth+1, budget)
			if !ok {
				return 0, false
			}
			n += 16 + sub
		}
		return n, true
	case reflect.Array:
		if rv.Type().Elem().Kind() == reflect.Uint8 {
			return int64(rv.Len()), true
		}
		var n int64
		for i := 0; i < rv.Len(); i++ {
			sub, ok := estimateReflectBytes(rv.Index(i), depth+1, budget)
			if !ok {
				return 0, false
			}
			n += 16 + sub
		}
		return n, true
	case reflect.Map:
		if rv.IsNil() {
			return 0, true
		}
		var n int64
		iter := rv.MapRange()
		for iter.Next() {
			kSub, okK := estimateReflectBytes(iter.Key(), depth+1, budget)
			if !okK {
				return 0, false
			}
			vSub, okV := estimateReflectBytes(iter.Value(), depth+1, budget)
			if !okV {
				return 0, false
			}
			n += 32 + kSub + vSub
		}
		return n, true
	case reflect.Pointer, reflect.Interface:
		if rv.IsNil() {
			return 0, true
		}
		return estimateReflectBytes(rv.Elem(), depth+1, budget)
	case reflect.Struct:
		var n int64
		nf := rv.NumField()
		for i := 0; i < nf; i++ {
			sub, ok := estimateReflectBytes(rv.Field(i), depth+1, budget)
			if !ok {
				return 0, false
			}
			n += sub
		}
		return n, true
	default:
		return 0, true
	}
}
