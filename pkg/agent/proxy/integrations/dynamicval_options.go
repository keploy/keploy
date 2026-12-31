package integrations

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/url"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// DynamicValKnownProvider is an optional MockMemDb capability supplying known
// values from the open test's inbound request and the staged mock set (Rule 1).
// Stores that implement this interface (such as test doubles) provide O(1)
// known-value lookups directly into DynamicValOptions.
type DynamicValKnownProvider interface {
	// DynamicValKnownValue reports whether v came from outside (any recorded
	// answer or the open test's inbound request).
	DynamicValKnownValue(v string) bool
	// DynamicValRecordedValue reports whether v appears anywhere in the
	// recorded set of mocks (any mock, count >= 1).
	DynamicValRecordedValue(v string) bool
}

// DynamicValObservedChangingProvider is an optional MockMemDb capability
// reporting whether an explicit multi-round observation proved fieldName
// changing (Rule 3).
type DynamicValObservedChangingProvider interface {
	DynamicValObservedChanging(fieldName string) bool
}

// DynamicValLoggerProvider is an optional MockMemDb capability supplying the
// host proxy's *zap.Logger so set-level origin index notices (e.g. when a work
// limit disables generated-phrase indexing) reach the real proxy logger instead
// of relying on zap.L().
type DynamicValLoggerProvider interface {
	DynamicValLogger() *zap.Logger
}

func resolveOriginLogger(db MockMemDb) *zap.Logger {
	if lp, ok := db.(DynamicValLoggerProvider); ok {
		if l := lp.DynamicValLogger(); l != nil {
			return l
		}
	}
	if root := unwrapRootMockMemDb(db); root != nil && root != db {
		if lp, ok := root.(DynamicValLoggerProvider); ok {
			if l := lp.DynamicValLogger(); l != nil {
				return l
			}
		}
	}
	return zap.L()
}

type dynamicValCacheSlot struct{}

type originBuildResult struct {
	known          *dynamicval.KnownSet
	skippedBodies  []string
	incomplete     bool
	budgetExceeded bool
}

type originBuildFlight struct {
	done chan struct{}
	res  originBuildResult
}

// originIndexKey returns the set-change counter used to key the origin index
// cache: RecordedSetGenOf(db) when non-zero (so keploy mock replay per-test
// scopes and test-view changes do not trigger rebuilds), falling back to
// StagingEpochOf(db) for stores that do not implement RecordedSetGenReader or
// have not bumped RecordedSetGen yet.
func originIndexKey(db MockMemDb) (uint64, bool) {
	if gen, ok := RecordedSetGenOf(db); ok && gen != 0 {
		return gen, true
	}
	return StagingEpochOf(db)
}

// dynamicValSetCache caches the frozen hash-only origin index once per staged
// set (keyed by originIndexKey(db)), with single-flight deduplication across
// concurrent goroutines, caching of incomplete/failed builds to avoid repeated
// rescans, and per-build WhenRestaged invalidation so every restaging drops
// the previous index cleanly.
type dynamicValSetCache struct {
	mu             sync.Mutex
	epoch          uint64
	built          bool
	known          *dynamicval.KnownSet
	skippedBodies  []string
	incomplete     bool
	budgetExceeded bool
	clockZoneEpoch uint64
	clockZonePin   *dynamicval.ClockZonePin
	inFlight       map[uint64]*originBuildFlight
}

// invalidateIfStale clears the cached KnownSet whenever db's live set key has
// moved, closed (0), or become uncacheable. Returns true if the cache was
// cleared (or is not currently built), and false if the cache is still valid
// for db's current set key (e.g. a mid-set window slide or mock-replay scope
// transition that called letDerivedGo without changing RecordedSetGen).
func (c *dynamicValSetCache) invalidateIfStale(db MockMemDb) bool {
	cur, ok := originIndexKey(db)
	c.mu.Lock()
	if !c.built {
		c.mu.Unlock()
		return true
	}
	if !ok || cur == 0 || !KeptGeneration(cur) || cur != c.epoch {
		c.built = false
		c.known = nil
		c.skippedBodies = nil
		c.incomplete = false
		c.budgetExceeded = false
		c.clockZoneEpoch = 0
		c.clockZonePin = nil
		c.mu.Unlock()
		return true
	}
	c.mu.Unlock()
	return false
}

type rootMockMemDbUnwrapper interface {
	RootMockMemDb() MockMemDb
}

func unwrapRootMockMemDb(db MockMemDb) MockMemDb {
	cur := db
	for i := 0; i < 8 && cur != nil; i++ {
		u, ok := cur.(rootMockMemDbUnwrapper)
		if !ok {
			break
		}
		next := u.RootMockMemDb()
		if next == nil || next == cur {
			break
		}
		cur = next
	}
	return cur
}

// armWhenRestaged registers a WhenRestaged callback that releases the cached
// KnownSet when the set key advances or closes, and re-arms itself if a
// mid-set letDerivedGo (e.g. per-test window slide or mock-replay scope
// open/close) consumed the callback while the set key stayed valid. Unwraps
// per-call wrappers (heldScope) to the underlying store so callbacks never
// retain per-call scopes, and guards against synchronous re-entrant re-arm
// inside WhenRestaged.
func (c *dynamicValSetCache) armWhenRestaged(db MockMemDb) {
	target := unwrapRootMockMemDb(db)
	var inArm atomic.Bool
	inArm.Store(true)
	WhenRestaged(target, dynamicValCacheSlot{}, func() {
		if !c.invalidateIfStale(target) && !inArm.Load() {
			c.armWhenRestaged(target)
		}
	})
	inArm.Store(false)
	c.invalidateIfStale(target)
}

func (c *dynamicValSetCache) getOrBuild(db MockMemDb) (*dynamicval.KnownSet, bool) {
	res := c.getOrBuildResult(db)
	return res.known, res.known != nil && !res.incomplete
}

func (c *dynamicValSetCache) getOrBuildResult(db MockMemDb) originBuildResult {
	epoch, hasEpoch := originIndexKey(db)
	if !hasEpoch || epoch == 0 || !KeptGeneration(epoch) {
		// Uncacheable key (closed, moved heldScope, or elsewhere view):
		// report incomplete rather than caching a partial/stale index.
		return originBuildResult{incomplete: true}
	}

	c.mu.Lock()
	if c.built && c.epoch == epoch {
		res := originBuildResult{
			known:          c.known,
			skippedBodies:  c.skippedBodies,
			incomplete:     c.incomplete,
			budgetExceeded: c.budgetExceeded,
		}
		c.mu.Unlock()
		return res
	}
	if c.inFlight == nil {
		c.inFlight = make(map[uint64]*originBuildFlight)
	}
	if f, waiting := c.inFlight[epoch]; waiting {
		c.mu.Unlock()
		<-f.done
		return f.res
	}
	f := &originBuildFlight{done: make(chan struct{})}
	c.inFlight[epoch] = f
	c.mu.Unlock()

	completed := false
	defer func() {
		if !completed {
			c.mu.Lock()
			f.res = originBuildResult{incomplete: true}
			delete(c.inFlight, epoch)
			close(f.done)
			c.mu.Unlock()
		}
	}()

	res := buildOriginIndex(db)
	epochAfter, okAfter := originIndexKey(db)
	staleKey := !okAfter || epochAfter != epoch || !KeptGeneration(epochAfter)
	if staleKey {
		res = originBuildResult{incomplete: true}
	}

	stored := false
	c.mu.Lock()
	f.res = res
	delete(c.inFlight, epoch)
	// Store ONLY if epoch is strictly greater than c.epoch (valid keys start
	// at 1 and increase monotonically) so a lagging build can never regress
	// c.epoch backwards even after a newer key was already invalidated.
	// Cache BOTH successful and incomplete/failed builds so subsequent calls
	// on the same set key never re-scan a failing set.
	if !staleKey && epoch > c.epoch {
		c.epoch = epoch
		c.built = true
		c.known = res.known
		c.skippedBodies = res.skippedBodies
		c.incomplete = res.incomplete
		c.budgetExceeded = res.budgetExceeded
		stored = true
	}
	close(f.done)
	completed = true
	c.mu.Unlock()

	if stored {
		// Re-register WhenRestaged on EVERY stored build (never sync.Once)
		// because MockManager.letDerivedGo clears registered callbacks on each
		// restaging. armWhenRestaged uses invalidateIfStale and re-arms across
		// mid-set window slides and scope transitions so subsequent set
		// changes and Close() always release the cached KnownSet.
		c.armWhenRestaged(db)
	}
	return res
}

func dynamicValOriginState(db MockMemDb) (res originBuildResult, inboundIdx *dynamicval.KnownSet, unread bool, okExact bool) {
	if db == nil || !ExactMatching(db) {
		return originBuildResult{incomplete: true}, nil, false, false
	}
	inbound, isUnread := InboundOriginOf(db)
	if v, ok := Keep(db, dynamicValCacheSlot{}, func() any { return &dynamicValSetCache{} }); ok {
		if cache, ok := v.(*dynamicValSetCache); ok && cache != nil {
			return cache.getOrBuildResult(db), inbound, isUnread, true
		}
	}
	// Store does not implement ParserKeep: build once without caching.
	return buildOriginIndex(db), inbound, isUnread, true
}

// DynamicValOriginIndex returns the frozen set-wide origin index and the open
// test's inbound origin index for db, along with whether a complete exact-mode
// index with zero skipped bodies is available (in either exact serving or
// armed mock-replay exact matching).
func DynamicValOriginIndex(db MockMemDb) (setIdx *dynamicval.KnownSet, inboundIdx *dynamicval.KnownSet, complete bool) {
	res, inbound, unread, okExact := dynamicValOriginState(db)
	if !okExact || unread || res.incomplete || res.known == nil {
		return nil, nil, false
	}
	return res.known, inbound, len(res.skippedBodies) == 0
}

// DynamicValClockZonePin returns the per-staging ClockZonePin for db without
// building the set-wide dynamicval origin index. Callers that only need to
// clone or commit a clock-zone pin use this instead of DynamicValOptions.
func DynamicValClockZonePin(db MockMemDb) *dynamicval.ClockZonePin {
	return dynamicValClockZonePin(db)
}

// dynamicValClockZonePin returns the per-test-set ClockZonePin cached on db,
// resetting whenever the origin-index epoch advances.
func dynamicValClockZonePin(db MockMemDb) *dynamicval.ClockZonePin {
	if db == nil {
		return nil
	}
	v, ok := Keep(db, dynamicValCacheSlot{}, func() any { return &dynamicValSetCache{} })
	if !ok {
		return nil
	}
	cache, ok := v.(*dynamicValSetCache)
	if !ok || cache == nil {
		return nil
	}
	epoch, hasEpoch := originIndexKey(db)
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if hasEpoch {
		if epoch == 0 || !KeptGeneration(epoch) {
			cache.clockZonePin = nil
			cache.clockZoneEpoch = 0
			return nil
		}
		if cache.clockZonePin == nil || cache.clockZoneEpoch != epoch {
			cache.clockZonePin = dynamicval.NewClockZonePin()
			cache.clockZoneEpoch = epoch
		}
		return cache.clockZonePin
	}
	if cache.clockZonePin == nil {
		cache.clockZonePin = dynamicval.NewClockZonePin()
	}
	return cache.clockZonePin
}

// DynamicValOptions builds dynamicval.Options for a single parser match call
// from db and the candidate recording's recordedAt timestamp.
//
// In exact mode with a built set index (even if individual unreadable bodies
// were skipped and reported in opts.SkippedBodies):
//   - IsKnownValue(v) returns true iff v came from outside (an earlier
//     recorded ANSWER or the open test's INBOUND request). Values seen only in
//     outgoing requests -- or only listed by a LATER answer -- return false
//     ("made by the app").
//   - IsKnownRecordedValue(v) returns true iff v appeared anywhere in the
//     recorded set (any recorded request or answer, count >= 1).
//   - Now is read from the application's clock (and zone) at call arrival,
//     falling back to host wall time when unset.
//   - IsObservedChanging is populated ONLY when db explicitly implements
//     DynamicValObservedChangingProvider (no cross-call guessing).
//
// When no set index can be built (nil db, store not in exact mode, older proxy
// without SetRecordedAll, moved staging, unread inbound request, or disk load
// error), opts.IndexIncomplete is set to true (retaining any available partial
// index rather than replacing with an always-known stub) so MatchValue refuses
// and MatchValueVerdict returns VerdictUnclear for unknown tokens while still
// rejecting plain words, plain numbers, and known values.
func DynamicValOptions(db MockMemDb, recordedAt time.Time) dynamicval.Options {
	opts := dynamicval.Options{
		RecordedAt: recordedAt,
		Now:        AppClockNow(db, time.Now()),
		MockReplay: MockReplaySession(db),
	}
	if db == nil {
		opts.IndexIncomplete = true
		return opts
	}
	if !opts.MockReplay && IsOutsideTest(db) && beforeFirstTestForOutside(db) {
		opts.BeforeFirstTest, opts.IsWHOField, opts.IsWHOValuePrefix = true, mocknoise.IsWHOField, mocknoise.IsWHOValuePrefix
	}
	opts.ClockZonePin = dynamicValClockZonePin(db)
	if df := DeliveredPIIMaskedFakes(db); df != nil {
		opts.IsDeliveredFake = df.MatchLiveDiff
	}

	if ocp, ok := db.(DynamicValObservedChangingProvider); ok {
		opts.IsObservedChanging = ocp.DynamicValObservedChanging
	}

	if kp, ok := db.(DynamicValKnownProvider); ok {
		opts.IsKnownValue = kp.DynamicValKnownValue
		opts.IsKnownRecordedValue = kp.DynamicValRecordedValue
		return opts
	}

	res, inboundIdx, unread, okExact := dynamicValOriginState(db)
	if len(res.skippedBodies) > 0 {
		opts.SkippedBodies = res.skippedBodies
	}
	if !okExact || res.incomplete || res.known == nil {
		partial := res.known
		if res.budgetExceeded && okExact && !unread {
			opts.IndexBudgetCapped = true
			if IsOutsideTest(db) {
				// Outside every test, stopping at the build-table cap must
				// never cause a refusal that baseline does not make: judge as
				// if complete while keeping any value found in the frozen
				// partial index marked known.
				opts.IndexIncomplete = false
				if partial != nil {
					if inboundIdx != nil {
						opts.IsKnownValue = func(v string) bool {
							return inboundIdx.FromOutside(v) || partial.FromOutside(v)
						}
						opts.IsKnownValueAt = func(v string, at time.Time) bool {
							return inboundIdx.FromOutside(v) || partial.FromOutsideAt(v, at)
						}
					} else {
						opts.IsKnownValue = partial.FromOutside
						opts.IsKnownValueAt = partial.FromOutsideAt
					}
					opts.IsKnownRecordedValue = partial.InRecordedSet
					opts.IsCredentialRotation = partial.SameTokenAnswerOrigin
					opts.HasTokenAnswerOrigins = partial.HasTokenAnswerOrigins
					opts.WasAnsweredBefore = partial.AnsweredBefore
					opts.WasAnsweredWordBefore = partial.HasOutsideWordOrPhraseAt
				} else if inboundIdx != nil {
					opts.IsKnownValue = inboundIdx.FromOutside
				}
				return opts
			}
		}
		opts.IndexIncomplete = true
		if !unread && inboundIdx != nil {
			opts.IsKnownValue = inboundIdx.FromOutside
			opts.IsKnownWordOrPhrase = inboundIdx.HasOutsideWordOrPhrase
			opts.AnyKnownWordOrPhraseIn = inboundIdx.AnyOutsideWordOrPhraseIn
			if inboundIdx.HasInboundFieldValues() {
				opts.IsInboundFieldValue = inboundIdx.HasInboundFieldValue
			}
			if inboundIdx.HasInboundPairs() {
				opts.IsInboundPair = inboundIdx.HasInboundPair
				opts.IsInboundFieldPair = inboundIdx.HasInboundFieldPair
				opts.LookupInboundLiveHashes = inboundIdx.LookupInboundLiveHashes
				opts.LookupInboundRecHashes = inboundIdx.LookupInboundRecHashes
				opts.LiveContainsInboundLive = inboundIdx.LiveContainsInboundLive
				opts.InboundLiveCount = inboundIdx.InboundLiveCount
			}
			if inboundIdx.HasInboundDays() {
				opts.HasInboundDay = inboundIdx.HasInboundDay
			}
		}
		return opts
	}

	setIdx := res.known
	if unread {
		// Inbound test request could not be read: keep the set-wide index for
		// known-value refusal while marking IndexIncomplete so unknown tokens
		// return VerdictUnclear instead of VerdictAppMinted.
		opts.IndexIncomplete = true
		opts.IsKnownValue = setIdx.FromOutside
		opts.IsKnownRecordedValue = setIdx.InRecordedSet
		opts.IsKnownWordOrPhrase = setIdx.HasOutsideWordOrPhrase
		opts.IsKnownRecordedPhrase = setIdx.HasRecordedPhrase
		opts.AnyKnownWordOrPhraseIn = setIdx.AnyOutsideWordOrPhraseIn
		return opts
	}

	if inboundIdx != nil {
		opts.PhraseScopeOwner = inboundIdx
		opts.IsKnownValue = func(v string) bool {
			return inboundIdx.FromOutside(v) || setIdx.FromOutside(v)
		}
		opts.IsKnownValueAt = func(v string, at time.Time) bool {
			return inboundIdx.FromOutside(v) || setIdx.FromOutsideAt(v, at)
		}
		opts.IsKnownWordOrPhrase = func(v string) bool {
			return inboundIdx.HasOutsideWordOrPhrase(v) || setIdx.HasOutsideWordOrPhraseAt(v, recordedAt)
		}
		opts.AnyKnownWordOrPhraseIn = func(hashes []uint64) bool {
			return inboundIdx.AnyOutsideWordOrPhraseIn(hashes) || setIdx.AnyOutsideWordOrPhraseInAt(hashes, recordedAt)
		}
		if inboundIdx.HasInboundFieldValues() {
			opts.IsInboundFieldValue = inboundIdx.HasInboundFieldValue
		}
		if inboundIdx.HasInboundPairs() {
			opts.IsInboundPair = inboundIdx.HasInboundPair
			opts.IsInboundFieldPair = inboundIdx.HasInboundFieldPair
			opts.LookupInboundLiveHashes = inboundIdx.LookupInboundLiveHashes
			opts.LookupInboundRecHashes = inboundIdx.LookupInboundRecHashes
			opts.LiveContainsInboundLive = inboundIdx.LiveContainsInboundLive
			opts.InboundLiveCount = inboundIdx.InboundLiveCount
		}
		if inboundIdx.HasInboundDays() {
			opts.HasInboundDay = inboundIdx.HasInboundDay
		}
		opts.IsCredentialRotation = func(recVal, liveVal string) bool {
			// A live credential copied from the open test's inbound request
			// must NEVER bypass Rule 1 during token rotation.
			if inboundIdx.FromOutside(liveVal) {
				return false
			}
			return setIdx.SameTokenAnswerOrigin(recVal, liveVal)
		}
		opts.HasTokenAnswerOrigins = setIdx.HasTokenAnswerOrigins
	} else {
		opts.IsKnownValue = setIdx.FromOutside
		opts.IsKnownValueAt = setIdx.FromOutsideAt
		// No inbound index (e.g. keploy mock replay or pool serving with no
		// open test): leave IsKnownWordOrPhrase and AnyKnownWordOrPhraseIn nil
		// so generated-phrase promotion fails closed whenever there is no
		// inbound request index. Set-wide PrepareGeneratedPhraseColumn callers
		// use DynamicValSetPhraseOptions explicitly.
		opts.IsCredentialRotation = setIdx.SameTokenAnswerOrigin
		opts.HasTokenAnswerOrigins = setIdx.HasTokenAnswerOrigins
	}
	opts.IsKnownRecordedValue = setIdx.InRecordedSet
	opts.IsKnownRecordedPhrase = setIdx.HasRecordedPhrase
	opts.WasAnsweredBefore = setIdx.AnsweredBefore
	opts.WasAnsweredWordBefore = setIdx.HasOutsideWordOrPhraseAt
	return opts
}

// DynamicValSetPhraseOptions builds set-wide dynamicval.Options exclusively
// for PrepareGeneratedPhraseColumn (prior to per-test ForTest specialization
// with DynamicValOptions). It checks recorded answers started at or before at
// (failing closed when at is zero, any answer is untimed, the set index is
// incomplete, or any mock body was skipped). Callers MUST specialize the
// prepared column per open test with DynamicValOptions (which requires an
// inbound request index) before judging live writes.
func DynamicValSetPhraseOptions(db MockMemDb, fieldName string, at time.Time) dynamicval.Options {
	opts := dynamicval.Options{
		FieldName:         fieldName,
		RecordedAt:        at,
		Now:               AppClockNow(db, time.Now()),
		SetWidePhraseOnly: true,
	}
	if db == nil {
		opts.IndexIncomplete = true
		return opts
	}
	res, _, _, okExact := dynamicValOriginState(db)
	if len(res.skippedBodies) > 0 {
		opts.SkippedBodies = res.skippedBodies
	}
	if !okExact || res.incomplete || res.known == nil || len(res.skippedBodies) > 0 {
		opts.IndexIncomplete = true
		return opts
	}
	setIdx := res.known
	opts.IsKnownValue = setIdx.FromOutside
	opts.IsKnownRecordedValue = setIdx.InRecordedSet
	opts.IsKnownRecordedPhrase = setIdx.HasRecordedPhrase
	opts.IsKnownWordOrPhrase = func(v string) bool {
		return setIdx.HasOutsideWordOrPhraseAt(v, at)
	}
	opts.AnyKnownWordOrPhraseIn = func(hashes []uint64) bool {
		return setIdx.AnyOutsideWordOrPhraseInAt(hashes, at)
	}
	return opts
}

const (
	untimedOriginOrderBase int64 = -(1 << 60)
	maxSkippedBodyNames          = 32
	maxScratchKnownSetLen        = 16384
)

func mockOriginOrders(m *models.Mock, seq int64) (reqOrder, respOrder int64) {
	if m != nil {
		reqTS := m.Spec.ReqTimestampMock
		resTS := m.Spec.ResTimestampMock
		if reqTS.IsZero() && m.Spec.HTTPReq != nil {
			reqTS = m.Spec.HTTPReq.Timestamp
		}
		if reqTS.IsZero() && m.Spec.GRPCReq != nil {
			reqTS = m.Spec.GRPCReq.Timestamp
		}
		if resTS.IsZero() && m.Spec.HTTPResp != nil {
			resTS = m.Spec.HTTPResp.Timestamp
		}
		if resTS.IsZero() && m.Spec.GRPCResp != nil {
			resTS = m.Spec.GRPCResp.Timestamp
		}
		if !reqTS.IsZero() {
			reqOrder = reqTS.UnixNano()
			if !resTS.IsZero() && resTS.UnixNano() >= reqOrder {
				respOrder = resTS.UnixNano()
			} else {
				respOrder = reqOrder
			}
			return reqOrder, respOrder
		}
		if !resTS.IsZero() {
			ts := resTS.UnixNano()
			return ts, ts
		}
	}
	ord := untimedOriginOrderBase + seq
	return ord, ord
}

// PrebuiltOriginIndexState describes the availability of a set-wide origin
// index pre-built during mock ingest.
type PrebuiltOriginIndexState uint8

const (
	// PrebuiltOriginIndexAbsent means the store has no pre-built origin index
	// wired for the current staging; callers fall back to scanning
	// RangeAllRecordedSetRequestsOnly.
	PrebuiltOriginIndexAbsent PrebuiltOriginIndexState = iota
	// PrebuiltOriginIndexReady means a complete, frozen OriginIndexSnapshot is
	// available for the current staging.
	PrebuiltOriginIndexReady
	// PrebuiltOriginIndexIncomplete means a pre-built origin index was
	// expected for the current staging but failed, moved, or is not yet
	// frozen; callers must fail closed (IndexIncomplete = true) and must never
	// read a half-built index.
	PrebuiltOriginIndexIncomplete
)

// PrebuiltOriginIndexProvider is an optional MockMemDb capability supplying a
// frozen set-wide OriginIndexSnapshot built while decoded recordings passed
// through ingest, eliminating full-set disk scans on the first unknown call.
type PrebuiltOriginIndexProvider interface {
	PrebuiltOriginIndex() (*OriginIndexSnapshot, PrebuiltOriginIndexState)
}

// OriginIndexComplete reports whether the origin index backing db is complete
// (neither missing/failed, unread-inbound, nor stopped early at
// MaxOriginIndexBuildBytes). It is the single shared completeness check matching
// DynamicValOptions(db, ...).OriginIndexComplete(): when false, parsers outside
// every test must not refuse a call solely because the origin index could not
// classify a value as app-made (fall back to the released choice with one
// notice; only a proven other login or known customer value may refuse).
func OriginIndexComplete(db MockMemDb) bool {
	if db == nil {
		return false
	}
	if _, ok := db.(DynamicValKnownProvider); ok {
		return true
	}
	res, _, unread, okExact := dynamicValOriginState(db)
	return okExact && !res.incomplete && res.known != nil && !unread
}

// MaxOriginIndexBuildBytes caps the mutable build-time tables held by
// OriginIndexBuilder (both during mock ingest and on-demand full-set scans) at
// 64 MiB. When exceeded, the builder immediately stops indexing, releases all
// mutable build tables, and reports an incomplete (budget-exceeded) snapshot so
// callers fail closed with VerdictUnclear ("I don't know") instead of claiming
// a value was not recorded or exhausting heap.
const MaxOriginIndexBuildBytes int64 = 64 << 20

// OriginIndexSnapshot is an immutable, frozen set-wide origin index produced
// by OriginIndexBuilder.Freeze. Once created, it holds only frozen sorted
// fingerprint tables (no raw strings) and is safe for concurrent lock-free
// reads.
type OriginIndexSnapshot struct {
	known                *dynamicval.KnownSet
	skippedBodies        []string
	incomplete           bool
	budgetExceeded       bool
	buildLimitBytes      int64
	firstPhraseCutMock   string
	firstPhraseCutReason string
	phraseNoticeLogged   atomic.Bool
	budgetNoticeLogged   atomic.Bool
}

// Ready reports whether s holds a usable frozen snapshot (either complete with
// a frozen KnownSet, or explicitly marked incomplete).
func (s *OriginIndexSnapshot) Ready() bool {
	if s == nil {
		return false
	}
	if s.incomplete {
		return true
	}
	return s.known != nil && s.known.Frozen()
}

// Incomplete reports whether the snapshot could not be built completely.
func (s *OriginIndexSnapshot) Incomplete() bool {
	return s == nil || s.incomplete || s.known == nil || !s.known.Frozen()
}

// BudgetExceeded reports whether index construction stopped early because its
// mutable build tables reached MaxOriginIndexBuildBytes (or the builder's
// configured limit).
func (s *OriginIndexSnapshot) BudgetExceeded() bool {
	return s != nil && s.budgetExceeded
}

// KnownSet returns the frozen KnownSet when complete, or nil when incomplete.
func (s *OriginIndexSnapshot) KnownSet() *dynamicval.KnownSet {
	if s == nil || s.incomplete || s.known == nil || !s.known.Frozen() {
		return nil
	}
	return s.known
}

// SkippedBodies returns a copy of the recorded mock names whose bodies could
// not be decoded while indexing.
func (s *OriginIndexSnapshot) SkippedBodies() []string {
	if s == nil || len(s.skippedBodies) == 0 {
		return nil
	}
	return append([]string(nil), s.skippedBodies...)
}

// PhraseCutReason returns the reason generated-phrase indexing was disabled
// for the set, or "" when phrase indexing stayed enabled.
func (s *OriginIndexSnapshot) PhraseCutReason() string {
	if s == nil {
		return ""
	}
	return s.firstPhraseCutReason
}

type originExtractSlot struct {
	reqKS       *dynamicval.KnownSet
	respKS      *dynamicval.KnownSet
	bodySkipped bool
	hydrateErr  error
}

type originBatchWorker struct {
	memo  *dynamicval.ScalarTokenMemo
	slots []originExtractSlot
}

const (
	originNameBufInitCap  = 32
	originNameBufMaxCap   = 2048
	originNameBufFlushLen = 1024
)

// originNameSet deduplicates 128-bit mock name digests using a pointer-free
// open-addressing buffer flushed into 100%-dense sorted runs (16 B/entry vs
// ~42 B/entry for map[[16]byte]struct{}), keeping live build memory lean on
// large mock sets.
type originNameSet struct {
	buf    [][16]byte
	used   []bool
	bufLen int
	runs   [][][16]byte
	total  int
}

func compareOriginNameKey(a, b [16]byte) int {
	return bytes.Compare(a[:], b[:])
}

func (s *originNameSet) add(key [16]byte) (dup bool) {
	for i := range s.runs {
		if _, found := slices.BinarySearchFunc(s.runs[i], key, compareOriginNameKey); found {
			return true
		}
	}
	if len(s.buf) == 0 {
		s.buf = make([][16]byte, originNameBufInitCap)
		s.used = make([]bool, originNameBufInitCap)
	}
	mask := uint64(len(s.buf) - 1)
	idx := int(binary.LittleEndian.Uint64(key[:8]) & mask)
	for s.used[idx] {
		if s.buf[idx] == key {
			return true
		}
		idx = (idx + 1) & int(mask)
	}
	s.buf[idx] = key
	s.used[idx] = true
	s.bufLen++
	s.total++
	if s.bufLen >= originNameBufFlushLen {
		s.flush()
	} else if s.bufLen*2 >= len(s.buf) && len(s.buf) < originNameBufMaxCap {
		s.growBuf(len(s.buf) * 2)
	}
	return false
}

func (s *originNameSet) growBuf(newCap int) {
	oldBuf, oldUsed := s.buf, s.used
	s.buf = make([][16]byte, newCap)
	s.used = make([]bool, newCap)
	mask := uint64(newCap - 1)
	for i, u := range oldUsed {
		if !u {
			continue
		}
		k := oldBuf[i]
		idx := int(binary.LittleEndian.Uint64(k[:8]) & mask)
		for s.used[idx] {
			idx = (idx + 1) & int(mask)
		}
		s.buf[idx] = k
		s.used[idx] = true
	}
}

func (s *originNameSet) flush() {
	if s.bufLen == 0 {
		return
	}
	run := make([][16]byte, 0, s.bufLen)
	for i, u := range s.used {
		if u {
			run = append(run, s.buf[i])
		}
	}
	slices.SortFunc(run, compareOriginNameKey)
	s.runs = append(s.runs, run)
	clear(s.used)
	s.bufLen = 0
}

func (s *originNameSet) estimatedBytes() int64 {
	if s == nil {
		return 0
	}
	return int64(cap(s.buf))*17 + int64(s.total)*16
}

// OriginIndexBuilder incrementally constructs a set-wide origin index as
// decoded recordings pass through ingest (StoreMocks, StoreMocksStream,
// StoreMocksBatch/CommitStoreMocks) or a fallback RangeAllRecordedSet scan.
// Concurrent readers querying Snapshot or Wait never observe the mutable
// KnownSet before Freeze completes.
type OriginIndexBuilder struct {
	mu                   sync.Mutex
	ks                   *dynamicval.KnownSet
	reqScratch           *dynamicval.KnownSet
	respScratch          *dynamicval.KnownSet
	headerMemo           *dynamicval.ScalarTokenMemo
	batchWorkers         []originBatchWorker
	seenNames            *originNameSet
	seq                  int64
	skippedBodies        []string
	skippedOverflow      int
	firstPhraseCutMock   string
	firstPhraseCutReason string
	maxBuildBytes        int64
	budgetExceeded       bool
	failed               bool
	frozen               bool
	done                 chan struct{}
	snap                 atomic.Pointer[OriginIndexSnapshot]
}

// NewOriginIndexBuilder creates a fresh mutable OriginIndexBuilder bounded by
// MaxOriginIndexBuildBytes (64 MiB) ready to accept decoded mocks via AddMock
// or AddBatch and finalize via Freeze.
func NewOriginIndexBuilder() *OriginIndexBuilder {
	return NewOriginIndexBuilderWithLimit(MaxOriginIndexBuildBytes)
}

// NewOriginIndexBuilderWithLimit creates a fresh mutable OriginIndexBuilder
// with the given build-table byte cap (non-positive values fall back to
// MaxOriginIndexBuildBytes).
func NewOriginIndexBuilderWithLimit(maxBuildBytes int64) *OriginIndexBuilder {
	if maxBuildBytes <= 0 {
		maxBuildBytes = MaxOriginIndexBuildBytes
	}
	return &OriginIndexBuilder{
		ks:            dynamicval.NewKnownSet(),
		reqScratch:    dynamicval.NewKnownSet(),
		respScratch:   dynamicval.NewKnownSet(),
		headerMemo:    dynamicval.NewScalarTokenMemo(),
		maxBuildBytes: maxBuildBytes,
		done:          make(chan struct{}),
	}
}

func (b *OriginIndexBuilder) limitLocked() int64 {
	if b.maxBuildBytes > 0 {
		return b.maxBuildBytes
	}
	return MaxOriginIndexBuildBytes
}

func (b *OriginIndexBuilder) estimatedBuildBytesLocked() int64 {
	var n int64
	if b.ks != nil {
		n += b.ks.EstimatedBuildBytes()
	}
	if b.headerMemo != nil {
		n += b.headerMemo.EstimatedBytes()
	}
	n += b.seenNames.estimatedBytes()
	n += int64(cap(b.skippedBodies)) * 16
	return n
}

func (b *OriginIndexBuilder) exceedsBuildBudgetLocked() bool {
	return b.estimatedBuildBytesLocked() > b.limitLocked()
}

func (b *OriginIndexBuilder) releaseBuildTablesLocked() {
	b.ks = nil
	b.reqScratch = nil
	b.respScratch = nil
	b.headerMemo = nil
	b.batchWorkers = nil
	b.seenNames = nil
	b.skippedBodies = nil
}

func (b *OriginIndexBuilder) tripBudgetExceededLocked() {
	b.failed = true
	b.budgetExceeded = true
	// Freeze the partial KnownSet immediately so all mutable build maps are
	// released right away while keeping the compact frozen hash tables for
	// known-value checks on values indexed before the cap tripped.
	b.reqScratch = nil
	b.respScratch = nil
	b.headerMemo = nil
	b.batchWorkers = nil
	b.seenNames = nil
	b.skippedBodies = nil
	if b.ks != nil {
		b.ks.Freeze()
	}
}

func originMockNameKey(name string) [16]byte {
	var sum [32]byte
	if len(name) <= 128 {
		var buf [128]byte
		n := copy(buf[:], name)
		sum = sha256.Sum256(buf[:n])
	} else {
		sum = sha256.Sum256([]byte(name))
	}
	var out [16]byte
	copy(out[:], sum[:16])
	return out
}

// AddMock indexes one decoded recording into the builder. Duplicate non-empty
// mock names are ignored (keeping the first seen, matching allRecorded). Any
// mock whose response is already spilled is hydrated onto a ShallowCopy so
// shared resident mocks are never mutated; a hydration error marks the builder
// incomplete. No-op after Freeze or Abort.
func (b *OriginIndexBuilder) AddMock(m *models.Mock, visitName string) {
	if b == nil || m == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.addMockLocked(m, visitName)
}

func (b *OriginIndexBuilder) addMockLocked(m *models.Mock, visitName string) {
	if b.frozen || b.failed || m == nil {
		return
	}
	if m.Name != "" {
		key := originMockNameKey(m.Name)
		if b.seenNames == nil {
			b.seenNames = &originNameSet{}
		}
		if b.seenNames.add(key) {
			return
		}
	}
	// Spilled responses (>= 8 KiB on DiskMocks) elide large answer payloads
	// until HydrateResponse runs. Hydrate one ShallowCopy at a time so shared
	// resident mocks are never mutated, every listed value of any size stays
	// known in the origin index, and the hydrated copy is immediately
	// GC-eligible after indexMockOriginSplit returns.
	if m.HasSpilledResponse() {
		cp := m.ShallowCopy()
		if herr := cp.HydrateResponse(); herr != nil {
			b.failed = true
			b.releaseBuildTablesLocked()
			return
		}
		m = cp
	}
	b.seq++
	reqOrd, respOrd := mockOriginOrders(m, b.seq)
	name := m.Name
	if name == "" {
		name = visitName
	}
	if name == "" {
		name = "(unnamed)"
	}
	bodySkipped := indexMockOriginSplitWithMemo(b.reqScratch, b.respScratch, m, b.headerMemo)
	b.mergeScratchLocked(m, name, reqOrd, respOrd, bodySkipped, b.reqScratch, b.respScratch)
	if b.exceedsBuildBudgetLocked() {
		b.tripBudgetExceededLocked()
		return
	}
	if b.reqScratch.Len()+b.reqScratch.PhraseLen() > maxScratchKnownSetLen {
		b.reqScratch = dynamicval.NewKnownSet()
	} else {
		b.reqScratch.Reset()
	}
	if b.respScratch.Len()+b.respScratch.PhraseLen() > maxScratchKnownSetLen {
		b.respScratch = dynamicval.NewKnownSet()
	} else {
		b.respScratch.Reset()
	}
}

func (b *OriginIndexBuilder) mergeScratchLocked(m *models.Mock, name string, reqOrd, respOrd int64, bodySkipped bool, reqScratch, respScratch *dynamicval.KnownSet) {
	if bodySkipped {
		if len(b.skippedBodies) < maxSkippedBodyNames {
			b.skippedBodies = append(b.skippedBodies, name)
		} else {
			b.skippedOverflow++
		}
		b.ks.MarkPhraseCut("skipped or undecodable body")
		if b.firstPhraseCutMock == "" {
			b.firstPhraseCutMock = name
			b.firstPhraseCutReason = "skipped or undecodable body"
		}
	}
	b.ks.MergeMockOriginAtStream(reqScratch, respScratch, reqOrd, respOrd, isStreamingAnswerMock(m))
	if b.firstPhraseCutMock == "" {
		if cutReason := b.ks.PhraseCutReason(); cutReason != "" {
			b.firstPhraseCutMock = name
			b.firstPhraseCutReason = cutReason
		}
	}
}

func estimateMockOriginTextBytes(m *models.Mock) int {
	if m == nil {
		return 0
	}
	n := 0
	if m.Spec.HTTPReq != nil {
		n += len(m.Spec.HTTPReq.Body)
	}
	if m.Spec.HTTPResp != nil {
		n += len(m.Spec.HTTPResp.Body)
	}
	if m.Spec.HTTP2Req != nil {
		n += len(m.Spec.HTTP2Req.Body)
	}
	if m.Spec.HTTP2Resp != nil {
		n += len(m.Spec.HTTP2Resp.Body)
	}
	if m.Spec.GRPCReq != nil {
		n += len(m.Spec.GRPCReq.Body.DecodedData)
	}
	if m.Spec.GRPCResp != nil {
		n += len(m.Spec.GRPCResp.Body.DecodedData)
	}
	for i := range m.Spec.MongoRequests {
		if msg, ok := m.Spec.MongoRequests[i].Message.(*models.MongoOpMessage); ok && msg != nil {
			for _, sec := range msg.Sections {
				n += len(sec)
			}
		}
	}
	for i := range m.Spec.MongoResponses {
		if msg, ok := m.Spec.MongoResponses[i].Message.(*models.MongoOpMessage); ok && msg != nil {
			for _, sec := range msg.Sections {
				n += len(sec)
			}
		}
	}
	return n
}

const (
	originParallelMinBatchBytes  = 64 * 1024
	originParallelMaxWorkers     = 4
	originParallelItemsPerWorker = 16
)

// AddBatch indexes a slice of decoded mocks in exact input order. When
// multiple mocks carry >= 64 KiB of payload text and multiple CPUs are
// available, per-mock token extraction runs in bounded parallel windows (at
// most 4 workers, up to 16 items per worker per barrier) while merging into
// KnownSet in strict sequential order so the frozen snapshot is bit-for-bit
// identical to sequential AddMock calls.
func (b *OriginIndexBuilder) AddBatch(mocks []*models.Mock, visitNames []string) {
	if b == nil || len(mocks) == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.frozen || b.failed {
		return
	}
	workers := runtime.GOMAXPROCS(0)
	if workers > originParallelMaxWorkers {
		workers = originParallelMaxWorkers
	}
	totalBytes := 0
	if workers > 1 && len(mocks) > 1 {
		for _, m := range mocks {
			totalBytes += estimateMockOriginTextBytes(m)
			if totalBytes >= originParallelMinBatchBytes {
				break
			}
		}
	}
	if workers <= 1 || len(mocks) <= 1 || totalBytes < originParallelMinBatchBytes {
		for i, m := range mocks {
			if m == nil || b.failed {
				continue
			}
			vn := ""
			if i < len(visitNames) {
				vn = visitNames[i]
			}
			b.addMockLocked(m, vn)
		}
		return
	}

	type batchItem struct {
		m       *models.Mock
		name    string
		reqOrd  int64
		respOrd int64
	}
	items := make([]batchItem, 0, len(mocks))
	for i, m := range mocks {
		if m == nil {
			continue
		}
		if m.Name != "" {
			key := originMockNameKey(m.Name)
			if b.seenNames == nil {
				b.seenNames = &originNameSet{}
			}
			if b.seenNames.add(key) {
				continue
			}
		}
		b.seq++
		reqOrd, respOrd := mockOriginOrders(m, b.seq)
		name := m.Name
		if name == "" && i < len(visitNames) {
			name = visitNames[i]
		}
		if name == "" {
			name = "(unnamed)"
		}
		items = append(items, batchItem{m: m, name: name, reqOrd: reqOrd, respOrd: respOrd})
	}
	if b.exceedsBuildBudgetLocked() {
		b.tripBudgetExceededLocked()
		return
	}
	if len(items) == 0 {
		return
	}
	if workers > len(items) {
		workers = len(items)
	}
	// Ensure reusable worker scratch pools are sized for this batch. They are
	// dropped on Freeze/Abort/budget trip so zero memory is retained after build.
	if len(b.batchWorkers) < workers {
		prev := len(b.batchWorkers)
		grown := make([]originBatchWorker, workers)
		copy(grown, b.batchWorkers)
		for i := prev; i < workers; i++ {
			grown[i].memo = dynamicval.NewScalarTokenMemo()
		}
		b.batchWorkers = grown
	}

	windowSize := workers * originParallelItemsPerWorker
	for off := 0; off < len(items); off += windowSize {
		end := off + windowSize
		if end > len(items) {
			end = len(items)
		}
		win := items[off:end]
		activeWorkers := workers
		if activeWorkers > len(win) {
			activeWorkers = len(win)
		}
		perWorker := (len(win) + activeWorkers - 1) / activeWorkers
		activeWorkers = (len(win) + perWorker - 1) / perWorker
		for w := 0; w < activeWorkers; w++ {
			if len(b.batchWorkers[w].slots) < perWorker {
				prev := len(b.batchWorkers[w].slots)
				grown := make([]originExtractSlot, perWorker)
				copy(grown, b.batchWorkers[w].slots)
				for s := prev; s < perWorker; s++ {
					grown[s].reqKS = dynamicval.NewKnownSet()
					grown[s].respKS = dynamicval.NewKnownSet()
				}
				b.batchWorkers[w].slots = grown
			}
		}

		var wg sync.WaitGroup
		wg.Add(activeWorkers)
		for w := 0; w < activeWorkers; w++ {
			lo := w * perWorker
			hi := lo + perWorker
			if hi > len(win) {
				hi = len(win)
			}
			go func(workerIdx, start, stop int) {
				defer wg.Done()
				bw := &b.batchWorkers[workerIdx]
				for k := start; k < stop; k++ {
					sl := &bw.slots[k-start]
					m := win[k].m
					if m.HasSpilledResponse() {
						cp := m.ShallowCopy()
						if herr := cp.HydrateResponse(); herr != nil {
							sl.hydrateErr = herr
							continue
						}
						m = cp
					}
					sl.hydrateErr = nil
					sl.bodySkipped = indexMockOriginSplitWithMemo(sl.reqKS, sl.respKS, m, bw.memo)
				}
			}(w, lo, hi)
		}
		wg.Wait()

		for w := 0; w < activeWorkers; w++ {
			lo := w * perWorker
			hi := lo + perWorker
			if hi > len(win) {
				hi = len(win)
			}
			bw := &b.batchWorkers[w]
			for k := lo; k < hi; k++ {
				sl := &bw.slots[k-lo]
				it := win[k]
				if sl.hydrateErr != nil {
					b.failed = true
					b.releaseBuildTablesLocked()
					return
				}
				b.mergeScratchLocked(it.m, it.name, it.reqOrd, it.respOrd, sl.bodySkipped, sl.reqKS, sl.respKS)
				if b.exceedsBuildBudgetLocked() {
					b.tripBudgetExceededLocked()
					return
				}
				if sl.reqKS.Len()+sl.reqKS.PhraseLen() > maxScratchKnownSetLen {
					sl.reqKS = dynamicval.NewKnownSet()
				} else {
					sl.reqKS.Reset()
				}
				if sl.respKS.Len()+sl.respKS.PhraseLen() > maxScratchKnownSetLen {
					sl.respKS = dynamicval.NewKnownSet()
				} else {
					sl.respKS.Reset()
				}
			}
		}
	}
}

// Failed reports whether an error or the build-table memory limit marked the
// builder incomplete.
func (b *OriginIndexBuilder) Failed() bool {
	if b == nil {
		return true
	}
	b.mu.Lock()
	failed := b.failed
	b.mu.Unlock()
	return failed
}

// BudgetExceeded reports whether the builder stopped early because its mutable
// build tables exceeded MaxOriginIndexBuildBytes (or its configured limit).
func (b *OriginIndexBuilder) BudgetExceeded() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	exceeded := b.budgetExceeded
	b.mu.Unlock()
	return exceeded
}

// MaxBuildBytes returns the build-table byte limit enforced by b.
func (b *OriginIndexBuilder) MaxBuildBytes() int64 {
	if b == nil {
		return MaxOriginIndexBuildBytes
	}
	b.mu.Lock()
	lim := b.limitLocked()
	b.mu.Unlock()
	return lim
}

// EstimatedBuildBytes returns the current estimated mutable build-table size
// in bytes (0 once frozen, aborted, or budget-exceeded).
func (b *OriginIndexBuilder) EstimatedBuildBytes() int64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	n := b.estimatedBuildBytesLocked()
	b.mu.Unlock()
	return n
}

// MarkIncomplete marks the builder incomplete so Freeze returns an incomplete
// snapshot instead of a partial index.
func (b *OriginIndexBuilder) MarkIncomplete() {
	if b == nil {
		return
	}
	b.mu.Lock()
	if !b.frozen {
		b.failed = true
	}
	b.mu.Unlock()
}

// Abort terminates an unfrozen builder as incomplete, releases all mutable
// build tables immediately, and wakes any Wait callers with an incomplete
// snapshot. No-op if already frozen.
func (b *OriginIndexBuilder) Abort() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.frozen {
		return
	}
	b.failed = true
	b.frozen = true
	b.ks = nil
	b.reqScratch = nil
	b.respScratch = nil
	b.headerMemo = nil
	b.batchWorkers = nil
	b.seenNames = nil
	b.skippedBodies = nil
	snap := &OriginIndexSnapshot{incomplete: true}
	b.snap.Store(snap)
	close(b.done)
}

// Freeze compacts the accumulated fingerprint tables into an immutable
// OriginIndexSnapshot, releases all mutable build maps and scratch buffers,
// and unblocks any concurrent Wait callers. Idempotent.
func (b *OriginIndexBuilder) Freeze() *OriginIndexSnapshot {
	if b == nil {
		return &OriginIndexSnapshot{incomplete: true}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.frozen {
		return b.snap.Load()
	}
	b.frozen = true
	// Release scratch sets and name dedup table before Freeze sorts slices so
	// peak memory stays lean.
	b.reqScratch = nil
	b.respScratch = nil
	b.headerMemo = nil
	b.batchWorkers = nil
	b.seenNames = nil
	if b.failed || b.ks == nil {
		var partial *dynamicval.KnownSet
		if b.budgetExceeded && b.ks != nil {
			b.ks.Freeze()
			partial = b.ks
		}
		b.ks = nil
		b.skippedBodies = nil
		snap := &OriginIndexSnapshot{
			known:           partial,
			incomplete:      true,
			budgetExceeded:  b.budgetExceeded,
			buildLimitBytes: b.limitLocked(),
		}
		b.snap.Store(snap)
		close(b.done)
		return snap
	}
	b.ks.Freeze()
	if b.skippedOverflow > 0 {
		b.skippedBodies = append(b.skippedBodies, fmt.Sprintf("... (+%d more)", b.skippedOverflow))
	}
	snap := &OriginIndexSnapshot{
		known:                b.ks,
		skippedBodies:        b.skippedBodies,
		incomplete:           false,
		firstPhraseCutMock:   b.firstPhraseCutMock,
		firstPhraseCutReason: b.firstPhraseCutReason,
	}
	b.ks = nil
	b.skippedBodies = nil
	b.snap.Store(snap)
	close(b.done)
	return snap
}

// Snapshot returns the frozen OriginIndexSnapshot if Freeze has completed, or
// (nil, false) while still building. Never exposes an unfrozen KnownSet.
func (b *OriginIndexBuilder) Snapshot() (*OriginIndexSnapshot, bool) {
	if b == nil {
		return nil, false
	}
	snap := b.snap.Load()
	if snap == nil {
		return nil, false
	}
	return snap, true
}

// Wait blocks until Freeze or Abort completes (or ctx expires) and returns the
// frozen OriginIndexSnapshot. Returns (nil, false) if ctx expires first.
func (b *OriginIndexBuilder) Wait(ctx context.Context) (*OriginIndexSnapshot, bool) {
	if b == nil {
		return nil, false
	}
	if snap := b.snap.Load(); snap != nil {
		return snap, true
	}
	if ctx == nil {
		<-b.done
		snap := b.snap.Load()
		return snap, snap != nil
	}
	select {
	case <-b.done:
		snap := b.snap.Load()
		return snap, snap != nil
	case <-ctx.Done():
		return nil, false
	}
}

func buildOriginIndex(db MockMemDb) originBuildResult {
	if p, ok := db.(PrebuiltOriginIndexProvider); ok {
		snap, state := p.PrebuiltOriginIndex()
		switch state {
		case PrebuiltOriginIndexReady:
			if snap == nil || !snap.Ready() || snap.incomplete {
				return originBuildResult{incomplete: true}
			}
			if snap.firstPhraseCutReason != "" && snap.phraseNoticeLogged.CompareAndSwap(false, true) {
				resolveOriginLogger(db).Info("generated phrase index disabled for test set due to indexing limit",
					zap.String("mock", snap.firstPhraseCutMock),
					zap.String("reason", snap.firstPhraseCutReason),
				)
			}
			return originBuildResult{
				known:         snap.known,
				skippedBodies: snap.skippedBodies,
				incomplete:    false,
			}
		case PrebuiltOriginIndexIncomplete:
			var partial *dynamicval.KnownSet
			budgetExceeded := false
			if snap != nil && snap.budgetExceeded {
				budgetExceeded = true
				if snap.known != nil && snap.known.Frozen() {
					partial = snap.known
				}
				if snap.budgetNoticeLogged.CompareAndSwap(false, true) {
					resolveOriginLogger(db).Info("origin index build stopped at memory limit; using partial index",
						zap.Int64("limit_bytes", snap.buildLimitBytes),
					)
				}
			}
			return originBuildResult{known: partial, incomplete: true, budgetExceeded: budgetExceeded}
		}
	}
	b := NewOriginIndexBuilder()
	var loadErr error
	whole, err := RangeAllRecordedSetRequestsOnly(db, func(visitName string, load func() (*models.Mock, error)) bool {
		m, lerr := load()
		if lerr != nil {
			loadErr = lerr
			return false
		}
		b.AddMock(m, visitName)
		return !b.Failed()
	})
	if err != nil || loadErr != nil || !whole || b.Failed() {
		if b.BudgetExceeded() {
			resolveOriginLogger(db).Info("origin index build stopped at memory limit; using partial index",
				zap.Int64("limit_bytes", b.MaxBuildBytes()),
			)
			snap := b.Freeze()
			return originBuildResult{
				known:          snap.known,
				incomplete:     true,
				budgetExceeded: true,
			}
		}
		b.Abort()
		return originBuildResult{incomplete: true}
	}
	snap := b.Freeze()
	if snap.firstPhraseCutReason != "" && snap.phraseNoticeLogged.CompareAndSwap(false, true) {
		resolveOriginLogger(db).Info("generated phrase index disabled for test set due to indexing limit",
			zap.String("mock", snap.firstPhraseCutMock),
			zap.String("reason", snap.firstPhraseCutReason),
		)
	}
	return originBuildResult{
		known:         snap.known,
		skippedBodies: snap.skippedBodies,
		incomplete:    snap.incomplete,
	}
}

// isStreamingAnswerMock reports whether m represents a true streaming answer
// that can deliver tokens incrementally before its response closes
// (text/event-stream, ndjson, stream+json, HTTP StreamBody, multi-message gRPC
// stream, Kafka). Single-piece answers (including HTTP long polls, SQS
// ReceiveMessage, and unary gRPC calls with 1 answer message) return false
// because they cannot have delivered a token before ending.
func isStreamingAnswerMock(m *models.Mock) bool {
	if m == nil {
		return false
	}
	switch m.Kind {
	case models.KAFKA:
		return true
	case models.GRPC_EXPORT:
		return m.Spec.GRPCResp != nil &&
			(len(m.Spec.GRPCResp.AdditionalMessages) > 0 || m.Spec.GRPCResp.OmittedMessages > 0)
	}
	if m.Spec.HTTPResp != nil {
		if len(m.Spec.HTTPResp.StreamBody) > 0 {
			return true
		}
		for k, v := range m.Spec.HTTPResp.Header {
			if strings.EqualFold(k, "Content-Type") && isStreamingContentType(v) {
				return true
			}
		}
	}
	if m.Spec.HTTP2Resp != nil {
		for k, v := range m.Spec.HTTP2Resp.Headers {
			if strings.EqualFold(k, "content-type") && isStreamingContentType(v) {
				return true
			}
		}
	}
	return false
}

func isStreamingContentType(ct string) bool {
	return containsFoldASCII(ct, "text/event-stream") ||
		containsFoldASCII(ct, "application/x-ndjson") ||
		containsFoldASCII(ct, "application/ndjson") ||
		containsFoldASCII(ct, "application/stream+json") ||
		containsFoldASCII(ct, "application/grpc")
}

// indexMockOriginSplit indexes a single mock's request and response fields
// into reqKS and respKS. Returns true iff at least one body on m could not be
// decoded (skipped body, offloaded BodyRef, or unsupported Content-Encoding);
// all remaining readable fields on m and on all other mocks are still indexed.
func indexMockOriginSplit(reqKS, respKS *dynamicval.KnownSet, m *models.Mock) (bodySkipped bool) {
	return indexMockOriginSplitWithMemo(reqKS, respKS, m, nil)
}

func indexMockOriginSplitWithMemo(reqKS, respKS *dynamicval.KnownSet, m *models.Mock, memo *dynamicval.ScalarTokenMemo) (bodySkipped bool) {
	if m == nil {
		return false
	}
	spec := &m.Spec

	// 1. HTTP/1.x
	if req := spec.HTTPReq; req != nil {
		if indexHTTPRequestWithMemo(reqKS, req, memo) {
			bodySkipped = true
		}
	}
	if resp := spec.HTTPResp; resp != nil {
		epKey := httpEndpointKey(spec.HTTPReq)
		if indexHTTPResponseWithMemo(respKS, epKey, resp, memo) {
			bodySkipped = true
		}
	}

	// 2. HTTP/2
	if req := spec.HTTP2Req; req != nil {
		indexHTTP2RequestWithMemo(reqKS, req, memo)
	}
	if resp := spec.HTTP2Resp; resp != nil {
		epKey := http2EndpointKey(spec.HTTP2Req)
		indexHTTP2ResponseWithMemo(respKS, epKey, resp, memo)
	}

	// 3. gRPC
	if req := spec.GRPCReq; req != nil {
		indexGRPCRequestWithMemo(reqKS, req, memo)
	}
	if resp := spec.GRPCResp; resp != nil {
		epKey := grpcEndpointKey(spec.GRPCReq)
		if indexGRPCResponseWithMemo(respKS, epKey, resp, memo) {
			bodySkipped = true
		}
	}

	// 4. Generic / Redis / Kafka / Aerospike / Pulsar / Couchbase / Memcached / HBase / ZooKeeper
	for i := range spec.GenericRequests {
		indexGenericPayload(reqKS, &spec.GenericRequests[i], false)
	}
	for i := range spec.GenericResponses {
		indexGenericPayload(respKS, &spec.GenericResponses[i], true)
	}

	// 5. MongoDB (direct decoded wire structures — no json.Marshal escaping)
	for i := range spec.MongoRequests {
		indexMongoMessage(reqKS, spec.MongoRequests[i].Message, false)
	}
	for i := range spec.MongoResponses {
		indexMongoMessage(respKS, spec.MongoResponses[i].Message, true)
	}

	// 6. MySQL (direct decoded packet structures — no json.Marshal escaping)
	for i := range spec.MySQLRequests {
		indexMySQLMessage(reqKS, spec.MySQLRequests[i].Message, false)
	}
	for i := range spec.MySQLResponses {
		if spec.MySQLResponses[i].Payload != "" {
			indexMaybeBase64(respKS, spec.MySQLResponses[i].Payload, true)
		}
		indexMySQLMessage(respKS, spec.MySQLResponses[i].Message, true)
	}

	// 7. Postgres V1/V2 (direct decoded packet structures — no json.Marshal escaping)
	for i := range spec.PostgresRequestsV2 {
		for j := range spec.PostgresRequestsV2[i].Packets {
			indexAnyDecoded(reqKS, spec.PostgresRequestsV2[i].Packets[j].Message, false, 0)
		}
	}
	for i := range spec.PostgresResponsesV2 {
		if spec.PostgresResponsesV2[i].Payload != "" {
			indexMaybeBase64(respKS, spec.PostgresResponsesV2[i].Payload, true)
		}
		for j := range spec.PostgresResponsesV2[i].Packets {
			indexAnyDecoded(respKS, spec.PostgresResponsesV2[i].Packets[j].Message, true, 0)
		}
	}

	// 8. Postgres V3 (separated request SQL/binds/literals vs response rows/data/catalog/session)
	if pg3 := spec.PostgresV3; pg3 != nil {
		indexPostgresV3(reqKS, respKS, pg3)
	}

	// 9. DNS
	if req := spec.DNSReq; req != nil && req.Name != "" {
		reqKS.AddRequestScalar(req.Name)
		reqKS.AddRequestTokensFromText(req.Name)
	}
	if resp := spec.DNSResp; resp != nil {
		for _, a := range resp.Answers {
			respKS.AddAnswerScalar(a)
			respKS.AddAnswerTokensFromText(a)
		}
		for _, ns := range resp.Ns {
			respKS.AddAnswerScalar(ns)
			respKS.AddAnswerTokensFromText(ns)
		}
		for _, ex := range resp.Extra {
			respKS.AddAnswerScalar(ex)
			respKS.AddAnswerTokensFromText(ex)
		}
	}
	return bodySkipped
}

func asciiEqualFoldLower(s, lower string) bool {
	if len(s) != len(lower) {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lower[i] {
			return false
		}
	}
	return true
}

func isTimeResponseHeader(name string) bool {
	s := strings.TrimSpace(name)
	switch len(s) {
	case 4:
		return asciiEqualFoldLower(s, "date")
	case 7:
		return asciiEqualFoldLower(s, "expires")
	case 13:
		return asciiEqualFoldLower(s, "last-modified")
	case 17:
		return asciiEqualFoldLower(s, "if-modified-since")
	case 19:
		return asciiEqualFoldLower(s, "if-unmodified-since")
	default:
		return false
	}
}

// indexHTTPRequest indexes req into ks and returns bodySkipped == true iff the
// request body itself could not be decoded (offloaded BodyRef or unsupported
// Content-Encoding); URL, query params, headers, and form fields are always
// indexed.
func indexHTTPRequest(ks *dynamicval.KnownSet, req *models.HTTPReq) (bodySkipped bool) {
	return indexHTTPRequestWithMemo(ks, req, nil)
}

func indexHTTPRequestWithMemo(ks *dynamicval.KnownSet, req *models.HTTPReq, memo *dynamicval.ScalarTokenMemo) (bodySkipped bool) {
	ks.AddRequestTokensFromText(req.URL)
	for _, v := range req.URLParams {
		memo.AddRequestScalarAndTokens(ks, v)
	}
	for _, v := range req.Header {
		memo.AddRequestScalarAndTokens(ks, v)
	}
	for _, f := range req.Form {
		for _, v := range f.Values {
			memo.AddRequestScalarAndTokens(ks, v)
		}
		for _, fc := range f.FileContents {
			if len(fc) > 0 {
				ks.AddRequestTokensFromText(string(fc))
			}
		}
	}
	if req.Binary != "" {
		indexMaybeBase64(ks, req.Binary, false)
	}
	if req.BodyRef.Path != "" {
		return true
	}
	if req.BodyUndecoded && isNonIdentityContentEncoding(req.Header) {
		if isAWSChunkedOnly(req.Header) {
			raw := req.BodyRaw
			if len(raw) == 0 && req.Body != "" {
				raw = []byte(req.Body)
			}
			if decoded, ok := DecodeAWSChunked(raw); ok {
				if len(decoded) > 0 {
					ks.AddRequestTokensFromText(string(decoded))
				}
				return false
			}
		}
		return true
	}
	if req.Body != "" {
		ks.AddRequestTokensFromText(req.Body)
	}
	if len(req.BodyRaw) > 0 {
		ks.AddRequestTokensFromText(string(req.BodyRaw))
	}
	return false
}

func isNonIdentityContentEncoding(headers map[string]string) bool {
	for k, v := range headers {
		if strings.EqualFold(k, "Content-Encoding") {
			enc := strings.ToLower(strings.TrimSpace(v))
			if enc != "" && enc != "identity" {
				return true
			}
		}
	}
	return false
}

func isAWSChunkedOnly(headers map[string]string) bool {
	found := false
	for k, v := range headers {
		if strings.EqualFold(k, "Content-Encoding") {
			enc := strings.ToLower(strings.TrimSpace(v))
			if enc == "" || enc == "identity" {
				continue
			}
			if enc != "aws-chunked" {
				return false
			}
			found = true
		}
	}
	return found
}

// HasAWSChunkedEncoding reports whether the Content-Encoding header names
// aws-chunked framing.
func HasAWSChunkedEncoding(headers map[string]string) bool {
	if isAWSChunkedOnly(headers) {
		return true
	}
	for k, v := range headers {
		if !strings.EqualFold(k, "Content-Encoding") {
			continue
		}
		for _, part := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), "aws-chunked") {
				return true
			}
		}
	}
	return false
}

// DecodeAWSChunked strips AWS SigV4 aws-chunked payload framing
// ("<hex>[;chunk-signature=...]\r\n<payload>\r\n...0[;...]\r\n[trailers]")
// and returns the concatenated plain payload bytes.
func DecodeAWSChunked(raw []byte) ([]byte, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	rem := raw
	var out []byte
	for len(rem) > 0 {
		eol := bytes.Index(rem, []byte("\r\n"))
		if eol <= 0 {
			return nil, false
		}
		sizeLine := rem[:eol]
		if semi := bytes.IndexByte(sizeLine, ';'); semi >= 0 {
			sizeLine = sizeLine[:semi]
		}
		sizeStr := strings.TrimSpace(string(sizeLine))
		if sizeStr == "" {
			return nil, false
		}
		chunkSize, err := strconv.ParseInt(sizeStr, 16, 64)
		if err != nil || chunkSize < 0 {
			return nil, false
		}
		rem = rem[eol+2:]
		if chunkSize == 0 {
			return out, true
		}
		if int64(len(rem)) < 2 || chunkSize > int64(len(rem))-2 {
			return nil, false
		}
		if rem[chunkSize] != '\r' || rem[chunkSize+1] != '\n' {
			return nil, false
		}
		out = append(out, rem[:chunkSize]...)
		rem = rem[chunkSize+2:]
	}
	return nil, false
}

// indexHTTPResponse indexes resp into ks and returns bodySkipped == true iff
// the response body itself was skipped or stored with an unsupported
// Content-Encoding; response headers, stream chunks, and binary payloads are
// always indexed.
func indexHTTPResponse(ks *dynamicval.KnownSet, epKey string, resp *models.HTTPResp) (bodySkipped bool) {
	return indexHTTPResponseWithMemo(ks, epKey, resp, nil)
}

func indexHTTPResponseWithMemo(ks *dynamicval.KnownSet, epKey string, resp *models.HTTPResp, memo *dynamicval.ScalarTokenMemo) (bodySkipped bool) {
	for k, v := range resp.Header {
		if isTimeResponseHeader(k) {
			continue
		}
		memo.AddAnswerScalarAndTokens(ks, v)
		indexResponseHeaderToken(ks, epKey, k, v)
	}
	for _, chunk := range resp.StreamBody {
		for _, field := range chunk.Data {
			if field.Value != "" {
				ks.AddAnswerScalarAndTokens(field.Value)
				indexTokenAnswerJSON(ks, epKey, field.Value)
			}
		}
	}
	if resp.Binary != "" {
		indexMaybeBase64(ks, resp.Binary, true)
	}
	if resp.BodySkipped {
		return true
	}
	if resp.BodyUndecoded && isNonIdentityContentEncoding(resp.Header) {
		if isAWSChunkedOnly(resp.Header) {
			raw := resp.BodyRaw
			if len(raw) == 0 && resp.Body != "" {
				raw = []byte(resp.Body)
			}
			if decoded, ok := DecodeAWSChunked(raw); ok {
				if len(decoded) > 0 {
					bodyStr := string(decoded)
					ks.AddAnswerTokensFromText(bodyStr)
					indexTokenAnswerJSON(ks, epKey, bodyStr)
				}
				return false
			}
		}
		return true
	}
	if resp.Body != "" {
		ks.AddAnswerTokensFromText(resp.Body)
		indexTokenAnswerJSON(ks, epKey, resp.Body)
	}
	if len(resp.BodyRaw) > 0 {
		bodyStr := string(resp.BodyRaw)
		ks.AddAnswerTokensFromText(bodyStr)
		indexTokenAnswerJSON(ks, epKey, bodyStr)
	}
	return false
}

func indexHTTP2Request(ks *dynamicval.KnownSet, req *models.HTTP2Req) {
	indexHTTP2RequestWithMemo(ks, req, nil)
}

func indexHTTP2RequestWithMemo(ks *dynamicval.KnownSet, req *models.HTTP2Req, memo *dynamicval.ScalarTokenMemo) {
	ks.AddRequestTokensFromText(req.URL)
	if req.Authority != "" {
		ks.AddRequestScalar(req.Authority)
	}
	for _, v := range req.Headers {
		memo.AddRequestScalarAndTokens(ks, v)
	}
	if req.Body != "" {
		ks.AddRequestTokensFromText(req.Body)
	}
}

func indexHTTP2Response(ks *dynamicval.KnownSet, epKey string, resp *models.HTTP2Resp) {
	indexHTTP2ResponseWithMemo(ks, epKey, resp, nil)
}

func indexHTTP2ResponseWithMemo(ks *dynamicval.KnownSet, epKey string, resp *models.HTTP2Resp, memo *dynamicval.ScalarTokenMemo) {
	for k, v := range resp.Headers {
		if isTimeResponseHeader(k) {
			continue
		}
		memo.AddAnswerScalarAndTokens(ks, v)
		indexResponseHeaderToken(ks, epKey, k, v)
	}
	for k, v := range resp.Trailers {
		if isTimeResponseHeader(k) {
			continue
		}
		memo.AddAnswerScalarAndTokens(ks, v)
		indexResponseHeaderToken(ks, epKey, k, v)
	}
	if resp.Body != "" {
		ks.AddAnswerTokensFromText(resp.Body)
		indexTokenAnswerJSON(ks, epKey, resp.Body)
	}
}

func indexGRPCRequest(ks *dynamicval.KnownSet, req *models.GrpcReq) {
	indexGRPCRequestWithMemo(ks, req, nil)
}

func indexGRPCRequestWithMemo(ks *dynamicval.KnownSet, req *models.GrpcReq, memo *dynamicval.ScalarTokenMemo) {
	for _, v := range req.Headers.PseudoHeaders {
		memo.AddRequestScalarAndTokens(ks, v)
	}
	for _, v := range req.Headers.OrdinaryHeaders {
		memo.AddRequestScalarAndTokens(ks, v)
	}
	if req.Body.DecodedData != "" {
		ks.AddRequestTokensFromText(req.Body.DecodedData)
	}
	for i := range req.AdditionalMessages {
		if req.AdditionalMessages[i].DecodedData != "" {
			ks.AddRequestTokensFromText(req.AdditionalMessages[i].DecodedData)
		}
	}
}

func indexGRPCResponse(ks *dynamicval.KnownSet, epKey string, resp *models.GrpcResp) (bodySkipped bool) {
	return indexGRPCResponseWithMemo(ks, epKey, resp, nil)
}

func indexGRPCResponseWithMemo(ks *dynamicval.KnownSet, epKey string, resp *models.GrpcResp, memo *dynamicval.ScalarTokenMemo) (bodySkipped bool) {
	for k, v := range resp.Headers.PseudoHeaders {
		if isTimeResponseHeader(k) {
			continue
		}
		memo.AddAnswerScalarAndTokens(ks, v)
		indexResponseHeaderToken(ks, epKey, k, v)
	}
	for k, v := range resp.Headers.OrdinaryHeaders {
		if isTimeResponseHeader(k) {
			continue
		}
		memo.AddAnswerScalarAndTokens(ks, v)
		indexResponseHeaderToken(ks, epKey, k, v)
	}
	for k, v := range resp.Trailers.PseudoHeaders {
		if isTimeResponseHeader(k) {
			continue
		}
		memo.AddAnswerScalarAndTokens(ks, v)
		indexResponseHeaderToken(ks, epKey, k, v)
	}
	for k, v := range resp.Trailers.OrdinaryHeaders {
		if isTimeResponseHeader(k) {
			continue
		}
		memo.AddAnswerScalarAndTokens(ks, v)
		indexResponseHeaderToken(ks, epKey, k, v)
	}
	if resp.Body.DecodedData != "" {
		ks.AddAnswerTokensFromText(resp.Body.DecodedData)
		indexTokenAnswerJSON(ks, epKey, resp.Body.DecodedData)
	}
	for i := range resp.AdditionalMessages {
		if d := resp.AdditionalMessages[i].DecodedData; d != "" {
			ks.AddAnswerTokensFromText(d)
			indexTokenAnswerJSON(ks, epKey, d)
		}
	}
	return resp.BodySkipped || resp.OmittedMessages > 0
}

func indexGenericPayload(ks *dynamicval.KnownSet, p *models.Payload, isAnswer bool) {
	if p == nil {
		return
	}
	for i := range p.Message {
		msg := &p.Message[i]
		if msg.Data == "" {
			continue
		}
		// Keploy's real binary recorder writes Type == "binary" (with base64
		// payload data); also accept "base64" for explicit fixtures.
		if strings.EqualFold(msg.Type, "binary") || strings.EqualFold(msg.Type, "base64") {
			indexMaybeBase64(ks, msg.Data, isAnswer)
			continue
		}
		if isAnswer {
			ks.AddAnswerTokensFromText(msg.Data)
		} else {
			ks.AddRequestTokensFromText(msg.Data)
		}
	}
}

func indexMaybeBase64(ks *dynamicval.KnownSet, raw string, isAnswer bool) {
	if raw == "" {
		return
	}
	decoded, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		decoded, err = base64.RawStdEncoding.DecodeString(raw)
	}
	if err == nil && len(decoded) > 0 {
		text := string(decoded)
		if isAnswer {
			ks.AddAnswerTokensFromText(text)
		} else {
			ks.AddRequestTokensFromText(text)
		}
		return
	}
	if isAnswer {
		ks.AddAnswerTokensFromText(raw)
	} else {
		ks.AddRequestTokensFromText(raw)
	}
}

func indexMongoMessage(ks *dynamicval.KnownSet, msg interface{}, isAnswer bool) {
	if msg == nil {
		return
	}
	addText := func(s string) {
		if s == "" {
			return
		}
		if isAnswer {
			ks.AddAnswerTokensFromText(s)
		} else {
			ks.AddRequestTokensFromText(s)
		}
		indexMongoBinaryUUIDs(ks, s, isAnswer)
	}
	switch v := msg.(type) {
	case *models.MongoOpMessage:
		if v == nil {
			return
		}
		for _, sec := range v.Sections {
			addText(sec)
		}
	case models.MongoOpMessage:
		for _, sec := range v.Sections {
			addText(sec)
		}
	case *models.MongoOpQuery:
		if v == nil {
			return
		}
		addText(v.Query)
		addText(v.ReturnFieldsSelector)
	case models.MongoOpQuery:
		addText(v.Query)
		addText(v.ReturnFieldsSelector)
	case *models.MongoOpReply:
		if v == nil {
			return
		}
		for _, doc := range v.Documents {
			addText(doc)
		}
	case models.MongoOpReply:
		for _, doc := range v.Documents {
			addText(doc)
		}
	case *models.MongoOpUpdate:
		if v == nil {
			return
		}
		addText(v.Selector)
		addText(v.Update)
	case models.MongoOpUpdate:
		addText(v.Selector)
		addText(v.Update)
	case *models.MongoOpInsert:
		if v == nil {
			return
		}
		for _, doc := range v.Documents {
			addText(doc)
		}
	case models.MongoOpInsert:
		for _, doc := range v.Documents {
			addText(doc)
		}
	case *models.MongoOpDelete:
		if v == nil {
			return
		}
		addText(v.Selector)
	case models.MongoOpDelete:
		addText(v.Selector)
	case *models.MongoOpUnknown:
		if v != nil && len(v.Data) > 0 {
			addText(string(v.Data))
		}
	case models.MongoOpUnknown:
		if len(v.Data) > 0 {
			addText(string(v.Data))
		}
	default:
		indexAnyDecoded(ks, msg, isAnswer, 0)
	}
}

func indexMySQLMessage(ks *dynamicval.KnownSet, msg interface{}, isAnswer bool) {
	if msg == nil {
		return
	}
	addText := ks.AddRequestTokensFromText
	addVal := ks.AddRequestScalar
	if isAnswer {
		addText = ks.AddAnswerTokensFromText
		addVal = ks.AddAnswerScalar
	}
	switch v := msg.(type) {
	case *mysql.QueryPacket:
		if v == nil {
			return
		}
		addText(v.Query)
		for _, p := range v.Parameters {
			indexMySQLParamValue(ks, p, isAnswer)
		}
	case mysql.QueryPacket:
		addText(v.Query)
		for _, p := range v.Parameters {
			indexMySQLParamValue(ks, p, isAnswer)
		}
	case *mysql.StmtPreparePacket:
		if v != nil {
			addText(v.Query)
		}
	case mysql.StmtPreparePacket:
		addText(v.Query)
	case *mysql.StmtExecutePacket:
		if v == nil {
			return
		}
		for _, p := range v.Parameters {
			indexMySQLParamValue(ks, p, isAnswer)
		}
	case mysql.StmtExecutePacket:
		for _, p := range v.Parameters {
			indexMySQLParamValue(ks, p, isAnswer)
		}
	case *mysql.StmtSendLongDataPacket:
		if v != nil && len(v.Data) > 0 {
			if len(v.Data) == 16 {
				indexBinaryUUID16(ks, v.Data, 3, isAnswer)
			}
			addText(string(v.Data))
		}
	case *mysql.TextResultSet:
		if v == nil {
			return
		}
		for _, row := range v.Rows {
			if row == nil {
				continue
			}
			for i, col := range row.Values {
				var colDef *mysql.ColumnDefinition41
				if i < len(v.Columns) {
					colDef = v.Columns[i]
				}
				indexMySQLColumnValue(ks, col, colDef, isAnswer)
			}
		}
	case mysql.TextResultSet:
		for _, row := range v.Rows {
			if row == nil {
				continue
			}
			for i, col := range row.Values {
				var colDef *mysql.ColumnDefinition41
				if i < len(v.Columns) {
					colDef = v.Columns[i]
				}
				indexMySQLColumnValue(ks, col, colDef, isAnswer)
			}
		}
	case *mysql.BinaryProtocolResultSet:
		if v == nil {
			return
		}
		for _, row := range v.Rows {
			if row == nil {
				continue
			}
			for i, col := range row.Values {
				var colDef *mysql.ColumnDefinition41
				if i < len(v.Columns) {
					colDef = v.Columns[i]
				}
				indexMySQLColumnValue(ks, col, colDef, isAnswer)
			}
		}
	case mysql.BinaryProtocolResultSet:
		for _, row := range v.Rows {
			if row == nil {
				continue
			}
			for i, col := range row.Values {
				var colDef *mysql.ColumnDefinition41
				if i < len(v.Columns) {
					colDef = v.Columns[i]
				}
				indexMySQLColumnValue(ks, col, colDef, isAnswer)
			}
		}
	case *mysql.OKPacket:
		if v != nil && v.Info != "" {
			addVal(v.Info)
			addText(v.Info)
		}
	case *mysql.ERRPacket:
		if v != nil && v.ErrorMessage != "" {
			addText(v.ErrorMessage)
		}
	default:
		indexAnyDecoded(ks, msg, isAnswer, 0)
	}
}

func hasNonPrintableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] >= 0x7f {
			return true
		}
	}
	return false
}

func isMySQLBinaryFieldType(ft mysql.FieldType) bool {
	switch ft {
	case mysql.FieldTypeBLOB, mysql.FieldTypeTinyBLOB, mysql.FieldTypeMediumBLOB, mysql.FieldTypeLongBLOB,
		mysql.FieldTypeBit, mysql.FieldTypeGeometry:
		return true
	}
	return false
}

func isMySQLBinaryColumn(colEntry mysql.ColumnEntry, colDef *mysql.ColumnDefinition41) bool {
	if isMySQLBinaryFieldType(colEntry.Type) {
		return true
	}
	if colDef != nil {
		// MySQL BINARY(16) / VARBINARY(16) sets BINARY_FLAG (128) and/or
		// binary collation CharacterSet == 63.
		if colDef.Flags&mysql.BINARY_FLAG != 0 || colDef.Flags&mysql.BLOB_FLAG != 0 || colDef.CharacterSet == 63 {
			return true
		}
		if isMySQLBinaryFieldType(mysql.FieldType(colDef.Type)) {
			return true
		}
	}
	return false
}

func indexMySQLColumnValue(ks *dynamicval.KnownSet, colEntry mysql.ColumnEntry, colDef *mysql.ColumnDefinition41, isAnswer bool) {
	if colEntry.Value == nil {
		return
	}
	if s, ok := colEntry.Value.(string); ok {
		// MySQL binary/text row decoders store BINARY(16)/VARBINARY(16)/BLOB
		// cells as a Go string (and YAML !!binary decodes into interface{} as a
		// Go string). Index any 16-byte string in a binary column or containing
		// non-printable bytes as a 16-byte UUID.
		if len(s) == 16 && (isMySQLBinaryColumn(colEntry, colDef) || hasNonPrintableASCII(s)) {
			indexBinaryUUID16(ks, []byte(s), 3, isAnswer)
		}
	}
	indexAnyDecoded(ks, colEntry.Value, isAnswer, 0)
}

func indexMySQLParamValue(ks *dynamicval.KnownSet, p mysql.Parameter, isAnswer bool) {
	if p.Value == nil {
		return
	}
	if s, ok := p.Value.(string); ok {
		// COM_STMT_EXECUTE stores ASCII length-encoded strings verbatim and
		// non-ASCII bytes (including BINARY(16) UUIDs) as base64 text.
		if len(s) == 16 && (isMySQLBinaryFieldType(mysql.FieldType(p.Type)) || hasNonPrintableASCII(s)) {
			indexBinaryUUID16(ks, []byte(s), 3, isAnswer)
		} else if raw, okDec := decodeBase64Exact16(s); okDec {
			indexBinaryUUID16(ks, raw, 3, isAnswer)
		}
	}
	indexAnyDecoded(ks, p.Value, isAnswer, 0)
}

func indexPostgresV3(reqKS, respKS *dynamicval.KnownSet, pg3 *models.PostgresV3Spec) {
	if pg3 == nil {
		return
	}
	if q := pg3.Query; q != nil {
		if q.SQLNormalized != "" {
			reqKS.AddRequestTokensFromText(q.SQLNormalized)
		}
		for _, cell := range q.BindValues {
			indexAnyDecoded(reqKS, cell.Value, false, 0)
		}
		for _, cell := range q.Literals {
			indexAnyDecoded(reqKS, cell.Value, false, 0)
		}
		if resp := q.Response; resp != nil {
			for _, row := range resp.Rows {
				for _, cell := range row {
					indexAnyDecoded(respKS, cell.Value, true, 0)
				}
			}
			if resp.CommandComplete != "" {
				respKS.AddAnswerTokensFromText(resp.CommandComplete)
			}
			if resp.Error != nil {
				indexAnyDecoded(respKS, resp.Error, true, 0)
			}
			if resp.CopyOut != nil {
				for _, chunk := range resp.CopyOut.Data {
					if len(chunk) > 0 {
						respKS.AddAnswerTokensFromText(string(chunk))
					}
				}
			}
		}
	}
	if d := pg3.Data; d != nil {
		for _, row := range d.Rows {
			for _, cell := range row {
				indexAnyDecoded(respKS, cell.Value, true, 0)
			}
		}
	}
	if c := pg3.Catalog; c != nil {
		for _, mt := range c.MigrationState {
			for _, row := range mt.Rows {
				for _, cell := range row {
					indexAnyDecoded(respKS, cell.Value, true, 0)
				}
			}
		}
	}
	if s := pg3.Session; s != nil {
		for _, v := range s.ParameterStatus {
			respKS.AddAnswerScalarAndTokens(v)
		}
	}
}

// indexAnyDecoded recursively walks decoded Go values (strings, byte slices,
// numbers, maps, slices, structs) without json.Marshal escaping.
func indexAnyDecoded(ks *dynamicval.KnownSet, v interface{}, isAnswer bool, depth int) {
	if v == nil || depth > 16 {
		return
	}
	addScalar := func(s string) {
		if s == "" {
			return
		}
		if isAnswer {
			ks.AddAnswerScalarAndTokens(s)
		} else {
			ks.AddRequestScalarAndTokens(s)
		}
	}
	switch x := v.(type) {
	case time.Time, *time.Time:
		// Skip time.Time and *time.Time (including typed-nil *time.Time) so
		// recorded timestamps never panic or poison KnownSet.
		return
	case string:
		if len(x) == 16 && hasNonPrintableASCII(x) {
			indexBinaryUUID16(ks, []byte(x), 3, isAnswer)
		}
		addScalar(x)
		indexMongoBinaryUUIDs(ks, x, isAnswer)
		return
	case []byte:
		if len(x) == 16 {
			indexBinaryUUID16(ks, x, 4, isAnswer)
		}
		if len(x) > 0 {
			addScalar(string(x))
		}
		return
	case [16]byte:
		indexBinaryUUID16(ks, x[:], 4, isAnswer)
		addScalar(string(x[:]))
		return
	case int:
		addScalar(strconv.Itoa(x))
		return
	case int32:
		addScalar(strconv.FormatInt(int64(x), 10))
		return
	case int64:
		addScalar(strconv.FormatInt(x, 10))
		return
	case uint32:
		addScalar(strconv.FormatUint(uint64(x), 10))
		return
	case uint64:
		addScalar(strconv.FormatUint(x, 10))
		return
	case float64:
		addScalar(strconv.FormatFloat(x, 'f', -1, 64))
		return
	case json.Number:
		addScalar(x.String())
		return
	case fmt.Stringer:
		// Guard typed-nil pointers implementing fmt.Stringer before calling
		// String() so nil pointers inside decoded structs never panic.
		rv := reflect.ValueOf(v)
		if rv.Kind() == reflect.Pointer && rv.IsNil() {
			return
		}
		addScalar(x.String())
		return
	case map[string]interface{}:
		indexMongoBinaryMap(ks, x, isAnswer)
		for mk, mv := range x {
			addScalar(mk)
			indexAnyDecoded(ks, mv, isAnswer, depth+1)
		}
		return
	case []interface{}:
		for _, elem := range x {
			indexAnyDecoded(ks, elem, isAnswer, depth+1)
		}
		return
	case []string:
		for _, s := range x {
			addScalar(s)
		}
		return
	}

	rv := reflect.ValueOf(v)
	for rv.Kind() == reflect.Pointer || rv.Kind() == reflect.Interface {
		if rv.IsNil() {
			return
		}
		rv = rv.Elem()
	}
	switch rv.Kind() {
	case reflect.String:
		addScalar(rv.String())
	case reflect.Slice, reflect.Array:
		if rv.Type().Elem().Kind() == reflect.Uint8 {
			if rv.Kind() == reflect.Slice {
				bs := rv.Bytes()
				if len(bs) == 16 {
					indexBinaryUUID16(ks, bs, 4, isAnswer)
				}
				if len(bs) > 0 {
					addScalar(string(bs))
				}
				return
			}
			n := rv.Len()
			if n == 16 {
				var buf [16]byte
				for i := 0; i < 16; i++ {
					buf[i] = byte(rv.Index(i).Uint())
				}
				indexBinaryUUID16(ks, buf[:], 4, isAnswer)
				addScalar(string(buf[:]))
				return
			}
			if n > 0 && n <= 65536 {
				buf := make([]byte, n)
				for i := 0; i < n; i++ {
					buf[i] = byte(rv.Index(i).Uint())
				}
				addScalar(string(buf))
			}
			return
		}
		n := rv.Len()
		for i := 0; i < n; i++ {
			indexAnyDecoded(ks, rv.Index(i).Interface(), isAnswer, depth+1)
		}
	case reflect.Map:
		iter := rv.MapRange()
		for iter.Next() {
			indexAnyDecoded(ks, iter.Key().Interface(), isAnswer, depth+1)
			indexAnyDecoded(ks, iter.Value().Interface(), isAnswer, depth+1)
		}
	case reflect.Struct:
		if rv.Type() == reflect.TypeOf(time.Time{}) {
			return
		}
		// Detect BSON Binary structs (Subtype byte/uint8 == 3|4, Data []byte len 16).
		if subField := rv.FieldByName("Subtype"); subField.IsValid() && subField.Kind() == reflect.Uint8 {
			if dataField := rv.FieldByName("Data"); dataField.IsValid() && dataField.Kind() == reflect.Slice && dataField.Type().Elem().Kind() == reflect.Uint8 {
				sub := byte(subField.Uint())
				if (sub == 3 || sub == 4) && dataField.Len() == 16 {
					indexBinaryUUID16(ks, dataField.Bytes(), sub, isAnswer)
				}
			}
		}
		nf := rv.NumField()
		for i := 0; i < nf; i++ {
			f := rv.Field(i)
			if !f.CanInterface() {
				continue
			}
			indexAnyDecoded(ks, f.Interface(), isAnswer, depth+1)
		}
	}
}

func formatUUID16(b []byte) string {
	const hexDigits = "0123456789abcdef"
	var buf [36]byte
	dst := 0
	for i := 0; i < 16; i++ {
		if i == 4 || i == 6 || i == 8 || i == 10 {
			buf[dst] = '-'
			dst++
		}
		buf[dst] = hexDigits[b[i]>>4]
		buf[dst+1] = hexDigits[b[i]&0x0f]
		dst += 2
	}
	return string(buf[:])
}

func indexBinaryUUID16(ks *dynamicval.KnownSet, raw []byte, subType byte, isAnswer bool) {
	if len(raw) != 16 {
		return
	}
	addUUID := ks.AddRequest
	if isAnswer {
		addUUID = ks.AddAnswer
	}
	// Standard RFC 4122 big-endian order (subtype 04, Python/Node/Go legacy 03,
	// MySQL BINARY(16), Postgres uuid / uuid[]).
	addUUID(formatUUID16(raw))
	if subType == 3 {
		// C#/.NET legacy UUID (CSUUID): swap bytes [0..3], [4..5], [6..7].
		var cs [16]byte
		cs[0], cs[1], cs[2], cs[3] = raw[3], raw[2], raw[1], raw[0]
		cs[4], cs[5] = raw[5], raw[4]
		cs[6], cs[7] = raw[7], raw[6]
		copy(cs[8:], raw[8:])
		addUUID(formatUUID16(cs[:]))

		// Java legacy UUID (JUUID): reverse MSB [0..7] and LSB [8..15].
		var jv [16]byte
		for i := 0; i < 8; i++ {
			jv[i] = raw[7-i]
			jv[8+i] = raw[15-i]
		}
		addUUID(formatUUID16(jv[:]))
	}
}

func decodeBase64Exact16(s string) ([]byte, bool) {
	s = strings.TrimSpace(s)
	if len(s) < 20 || len(s) > 32 {
		return nil, false
	}
	dec, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		dec, err = base64.RawStdEncoding.DecodeString(s)
	}
	if err != nil {
		dec, err = base64.RawURLEncoding.DecodeString(s)
	}
	if err != nil || len(dec) != 16 {
		return nil, false
	}
	return dec, true
}

func parseMongoUUIDSubType(s string) (byte, bool) {
	v, err := strconv.ParseUint(strings.TrimSpace(s), 16, 8)
	if err != nil || (v != 3 && v != 4) {
		return 0, false
	}
	return byte(v), true
}

func indexMongoBinaryMap(ks *dynamicval.KnownSet, m map[string]interface{}, isAnswer bool) {
	rawBin, ok := m["$binary"]
	if !ok {
		return
	}
	switch v := rawBin.(type) {
	case map[string]interface{}:
		b64, _ := v["base64"].(string)
		subStr, _ := v["subType"].(string)
		if subStr == "" {
			subStr, _ = v["subtype"].(string)
		}
		if sub, okSub := parseMongoUUIDSubType(subStr); okSub {
			if raw, okDec := decodeBase64Exact16(b64); okDec {
				indexBinaryUUID16(ks, raw, sub, isAnswer)
			}
		}
	case string:
		subStr, _ := m["$type"].(string)
		if sub, okSub := parseMongoUUIDSubType(subStr); okSub {
			if raw, okDec := decodeBase64Exact16(v); okDec {
				indexBinaryUUID16(ks, raw, sub, isAnswer)
			}
		}
	}
}

// indexMongoBinaryUUIDs scans MongoDB Extended JSON text for $binary objects
// with subtype 03 (legacy byte-swapped UUID) or 04 (standard RFC 4122 UUID)
// in both canonical v2 ({"$binary":{"base64":"...","subType":"04"}}) and
// legacy v1 ({"$binary":"...","$type":"04"}) forms and indexes their canonical
// UUID text form.
func indexMongoBinaryUUIDs(ks *dynamicval.KnownSet, text string, isAnswer bool) {
	if !strings.Contains(text, "$binary") {
		return
	}
	const needle = `"$binary"`
	pos := 0
	for pos < len(text) {
		idx := strings.Index(text[pos:], needle)
		if idx < 0 {
			return
		}
		keyPos := pos + idx
		afterKey := keyPos + len(needle)
		if b64Val, subType, ok := parseMongoBinaryAt(text, keyPos, afterKey); ok {
			if raw, okDec := decodeBase64Exact16(b64Val); okDec {
				indexBinaryUUID16(ks, raw, subType, isAnswer)
			}
		}
		pos = afterKey
	}
}

func parseMongoBinaryAt(text string, keyPos, afterKey int) (string, byte, bool) {
	end := afterKey + 220
	if end > len(text) {
		end = len(text)
	}
	w := text[afterKey:end]
	i := 0
	for i < len(w) && (w[i] == ' ' || w[i] == '\t' || w[i] == '\r' || w[i] == '\n') {
		i++
	}
	if i >= len(w) || w[i] != ':' {
		return "", 0, false
	}
	i++
	for i < len(w) && (w[i] == ' ' || w[i] == '\t' || w[i] == '\r' || w[i] == '\n') {
		i++
	}
	if i >= len(w) {
		return "", 0, false
	}
	// Extended JSON v2: {"$binary":{"base64":"...","subType":"04"}}
	if w[i] == '{' {
		closeIdx := strings.IndexByte(w[i:], '}')
		if closeIdx < 0 {
			return "", 0, false
		}
		var parsed struct {
			Base64  string `json:"base64"`
			SubType string `json:"subType"`
		}
		if err := json.Unmarshal([]byte(w[i:i+closeIdx+1]), &parsed); err != nil {
			return "", 0, false
		}
		sub, ok := parseMongoUUIDSubType(parsed.SubType)
		if !ok {
			return "", 0, false
		}
		return parsed.Base64, sub, true
	}
	// Extended JSON v1: {"$binary":"<b64>","$type":"04"} (either key order).
	if w[i] == '"' {
		openObj := -1
		lookBack := keyPos - 80
		if lookBack < 0 {
			lookBack = 0
		}
		if rel := strings.LastIndexByte(text[lookBack:keyPos], '{'); rel >= 0 {
			openObj = lookBack + rel
		}
		closeRel := strings.IndexByte(w[i:], '}')
		if openObj < 0 || closeRel < 0 {
			return "", 0, false
		}
		obj := text[openObj : afterKey+i+closeRel+1]
		var parsed struct {
			Binary string `json:"$binary"`
			Type   string `json:"$type"`
		}
		if err := json.Unmarshal([]byte(obj), &parsed); err != nil {
			return "", 0, false
		}
		sub, ok := parseMongoUUIDSubType(parsed.Type)
		if !ok {
			return "", 0, false
		}
		return parsed.Binary, sub, true
	}
	return "", 0, false
}

func httpEndpointKey(req *models.HTTPReq) string {
	if req == nil {
		return ""
	}
	host := ""
	path := stripQuery(req.URL)
	if u, err := url.Parse(req.URL); err == nil {
		host = u.Host
		if u.Path != "" {
			path = u.Path
		}
	}
	if host == "" {
		for k, v := range req.Header {
			if strings.EqualFold(k, "host") {
				host = v
				break
			}
		}
	}
	return "http:" + strings.ToUpper(string(req.Method)) + ":" + strings.ToLower(strings.TrimSpace(host)) + ":" + path
}

func http2EndpointKey(req *models.HTTP2Req) string {
	if req == nil {
		return ""
	}
	return "http2:" + strings.ToUpper(string(req.Method)) + ":" + strings.ToLower(strings.TrimSpace(req.Authority)) + ":" + stripQuery(req.URL)
}

func grpcEndpointKey(req *models.GrpcReq) string {
	if req == nil {
		return ""
	}
	auth := req.Headers.PseudoHeaders[":authority"]
	path := req.Headers.PseudoHeaders[":path"]
	return "grpc:" + strings.ToLower(strings.TrimSpace(auth)) + ":" + stripQuery(path)
}

func stripQuery(rawURL string) string {
	if idx := strings.IndexByte(rawURL, '?'); idx >= 0 {
		return rawURL[:idx]
	}
	return rawURL
}

func isTokenAnswerFieldName(name string) bool {
	low := strings.ToLower(strings.TrimSpace(name))
	switch low {
	case "access_token", "accesstoken", "refresh_token", "refreshtoken",
		"id_token", "idtoken", "session_token", "sessiontoken",
		"security_token", "securitytoken", "auth_token", "authtoken",
		"bearer_token", "bearertoken", "token", "jwt", "accesskeyid",
		"secretaccesskey", "x-amz-security-token":
		return true
	}
	return false
}

func indexResponseHeaderToken(ks *dynamicval.KnownSet, epKey, headerName, value string) {
	if epKey == "" || value == "" {
		return
	}
	h := strings.TrimSpace(headerName)
	switch len(h) {
	case 10:
		if asciiEqualFoldLower(h, "set-cookie") {
			// Extract cookie value before the first ';', then after '='.
			part := value
			if semi := strings.IndexByte(part, ';'); semi >= 0 {
				part = part[:semi]
			}
			if eq := strings.IndexByte(part, '='); eq >= 0 {
				tok := strings.Trim(strings.TrimSpace(part[eq+1:]), `"`)
				if len(tok) >= 6 {
					ks.AddTokenAnswer(epKey, tok)
				}
			}
		}
	case 12:
		if asciiEqualFoldLower(h, "x-auth-token") {
			tok := strings.TrimSpace(value)
			if sp := strings.IndexByte(tok, ' '); sp > 0 {
				tok = strings.TrimSpace(tok[sp+1:])
			}
			if len(tok) >= 6 {
				ks.AddTokenAnswer(epKey, tok)
			}
		}
	case 13:
		if asciiEqualFoldLower(h, "authorization") {
			tok := strings.TrimSpace(value)
			if sp := strings.IndexByte(tok, ' '); sp > 0 {
				tok = strings.TrimSpace(tok[sp+1:])
			}
			if len(tok) >= 6 {
				ks.AddTokenAnswer(epKey, tok)
			}
		}
	case 14:
		if asciiEqualFoldLower(h, "x-access-token") {
			tok := strings.TrimSpace(value)
			if sp := strings.IndexByte(tok, ' '); sp > 0 {
				tok = strings.TrimSpace(tok[sp+1:])
			}
			if len(tok) >= 6 {
				ks.AddTokenAnswer(epKey, tok)
			}
		}
	case 15:
		if asciiEqualFoldLower(h, "x-session-token") {
			tok := strings.TrimSpace(value)
			if sp := strings.IndexByte(tok, ' '); sp > 0 {
				tok = strings.TrimSpace(tok[sp+1:])
			}
			if len(tok) >= 6 {
				ks.AddTokenAnswer(epKey, tok)
			}
		}
	}
}

func containsFoldASCII(s, lowerNeedle string) bool {
	n := len(lowerNeedle)
	if n == 0 || len(s) < n {
		return false
	}
	first := lowerNeedle[0]
	firstUpper := first
	if first >= 'a' && first <= 'z' {
		firstUpper = first - ('a' - 'A')
	}
	limit := len(s) - n
	for i := 0; i <= limit; i++ {
		c := s[i]
		if c != first && c != firstUpper {
			continue
		}
		match := true
		for j := 1; j < n; j++ {
			sc := s[i+j]
			if sc >= 'A' && sc <= 'Z' {
				sc += 'a' - 'A'
			}
			if sc != lowerNeedle[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func indexTokenAnswerJSON(ks *dynamicval.KnownSet, epKey, body string) {
	if epKey == "" || len(body) < 10 {
		return
	}
	trimmed := strings.TrimSpace(body)
	if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '[') {
		return
	}
	// Zero-allocation ASCII pre-check so non-token responses (including 16 MiB
	// payloads) return immediately without allocating or parsing JSON.
	if !containsFoldASCII(trimmed, "token") && !containsFoldASCII(trimmed, "jwt") && !containsFoldASCII(trimmed, "accesskey") {
		return
	}
	// Stream tokens via json.NewDecoder (zero full-document map allocation on
	// multi-MB bodies) while matching object key -> string value pairs at any
	// nesting depth without overflowing a fixed stack.
	dec := json.NewDecoder(strings.NewReader(trimmed))
	type frame struct {
		isObj    bool
		expectK  bool
		lastKey  string
		isTokKey bool
	}
	var stackBuf [16]frame
	stack := stackBuf[:0]
	for {
		tok, err := dec.Token()
		if err != nil {
			return
		}
		switch v := tok.(type) {
		case json.Delim:
			switch v {
			case '{':
				if n := len(stack); n > 0 && stack[n-1].isObj {
					stack[n-1].expectK = true
					stack[n-1].isTokKey = false
				}
				stack = append(stack, frame{isObj: true, expectK: true})
			case '[':
				if n := len(stack); n > 0 && stack[n-1].isObj {
					stack[n-1].expectK = true
					stack[n-1].isTokKey = false
				}
				stack = append(stack, frame{isObj: false})
			case '}', ']':
				if n := len(stack); n > 0 {
					stack = stack[:n-1]
				}
			}
		case string:
			if n := len(stack); n > 0 && stack[n-1].isObj {
				top := &stack[n-1]
				if top.expectK {
					top.lastKey = v
					top.isTokKey = isTokenAnswerFieldName(v)
					top.expectK = false
				} else {
					if top.isTokKey && len(v) >= 6 {
						ks.AddTokenAnswer(epKey, v)
					}
					top.expectK = true
					top.isTokKey = false
				}
			}
		default:
			if n := len(stack); n > 0 && stack[n-1].isObj && !stack[n-1].expectK {
				stack[n-1].expectK = true
				stack[n-1].isTokKey = false
			}
		}
	}
}
