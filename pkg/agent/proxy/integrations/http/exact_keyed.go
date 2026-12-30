package http

import (
	"context"
	"encoding/binary"
	"hash/maphash"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

const maxUniformExactOutsideStores = 16

type uniformExactOutsideRestageSlot struct {
	c   *uniformExactOutsideCache
	key any
}

type uniformExactOutsidePendingKey struct {
	store   any
	key     string
	sessRev uint64
}

type uniformExactOutsidePending struct {
	done  chan struct{}
	entry *uniformExactOutsideEntry
}

type uniformExactOutsideEntry struct {
	sessRev   uint64
	uniform   bool
	sorted    []*models.Mock
	consume   models.ConsumeMode
	cursorKey string

	pickMu    sync.Mutex
	inFlight  map[int]struct{}
	servedIdx map[int]struct{}
	nextRR    int
}

type uniformExactOutsideStore struct {
	mu      sync.RWMutex
	sessRev uint64
	byKey   map[string]*uniformExactOutsideEntry
}

type uniformExactOutsideCache struct {
	mu      sync.Mutex
	byStore map[any]*uniformExactOutsideStore
	pending map[uniformExactOutsidePendingKey]*uniformExactOutsidePending
}

func (c *uniformExactOutsideCache) release(store any) {
	c.mu.Lock()
	delete(c.byStore, store)
	c.mu.Unlock()
}

func (c *uniformExactOutsideCache) entryCount() int {
	c.mu.Lock()
	n := len(c.byStore)
	c.mu.Unlock()
	return n
}

// UniformExactOutsideCacheLen reports the number of stores cached in h's
// legacy outside-of-test uniform exact session cache (read-only test helper).
func (h *HTTP) UniformExactOutsideCacheLen() int { return h.uniformExactOutside.entryCount() }

func (c *uniformExactOutsideCache) lookupOrBegin(store any, key string, sessRev uint64) (cached *uniformExactOutsideEntry, leader *uniformExactOutsidePending, wait *uniformExactOutsidePending) {
	c.mu.Lock()
	st := c.byStore[store]
	if st != nil {
		st.mu.RLock()
		if st.sessRev == sessRev {
			if e := st.byKey[key]; e != nil {
				st.mu.RUnlock()
				c.mu.Unlock()
				return e, nil, nil
			}
		}
		st.mu.RUnlock()
	}
	pk := uniformExactOutsidePendingKey{store: store, key: key, sessRev: sessRev}
	if p := c.pending[pk]; p != nil {
		c.mu.Unlock()
		return nil, nil, p
	}
	p := &uniformExactOutsidePending{done: make(chan struct{})}
	if c.pending == nil {
		c.pending = make(map[uniformExactOutsidePendingKey]*uniformExactOutsidePending, 4)
	}
	c.pending[pk] = p
	c.mu.Unlock()
	return nil, p, nil
}

func (c *uniformExactOutsideCache) finishBuild(store any, key string, sessRev uint64, p *uniformExactOutsidePending, entry *uniformExactOutsideEntry, save bool) {
	c.mu.Lock()
	if save && entry != nil {
		if c.byStore == nil || len(c.byStore) >= maxUniformExactOutsideStores {
			c.byStore = make(map[any]*uniformExactOutsideStore, 4)
		}
		st := c.byStore[store]
		if st == nil {
			st = &uniformExactOutsideStore{
				sessRev: sessRev,
				byKey:   make(map[string]*uniformExactOutsideEntry, 4),
			}
			c.byStore[store] = st
		}
		st.mu.Lock()
		if st.sessRev != sessRev {
			st.sessRev = sessRev
			st.byKey = make(map[string]*uniformExactOutsideEntry, 4)
		}
		if len(st.byKey) >= 64 {
			st.byKey = make(map[string]*uniformExactOutsideEntry, 4)
		}
		st.byKey[key] = entry
		st.mu.Unlock()
	}
	pk := uniformExactOutsidePendingKey{store: store, key: key, sessRev: sessRev}
	if c.pending[pk] == p {
		delete(c.pending, pk)
	}
	p.entry = entry
	close(p.done)
	c.mu.Unlock()
}

var keyedExactOutsideFastHits atomic.Int64

// KeyedExactOutsideFastHitCount reports how many legacy outside-of-test calls
// were served via keyedExactBodyOutsideFast (read-only test helper).
func KeyedExactOutsideFastHitCount() int64 { return keyedExactOutsideFastHits.Load() }

// requestIndex files each HTTP recording under its request: its method, its
// recorded path and its body (requestKey). With the proven switch off, the
// exact-body pass of a call (keyedExactBody) reads the recordings filed under
// the call's own request, not the whole pool, so a call costs the same in a
// set of ten recordings or of ten thousand.
var requestIndex = &integrations.MockIndex{Keys: requestKeys}

// requestSeed seeds requestKey's body hash. Keys live as long as the process,
// as the stores' indexes do.
var requestSeed = maphash.MakeSeed()

// requestKeys is requestIndex's key of m: none for a mock that is not an HTTP
// recording, or whose URL does not parse, which no call's path matches
// (MatchURLPath).
func requestKeys(m *models.Mock) []string {
	if m == nil || m.Kind != models.Kind(models.HTTP) || m.Spec.HTTPReq == nil {
		return nil
	}
	path, ok := recordedURLPath(m.Spec.HTTPReq.URL)
	if !ok {
		return nil
	}
	return []string{requestKey(string(m.Spec.HTTPReq.Method), path, maphash.String(requestSeed, m.Spec.HTTPReq.EffectiveBody()))}
}

// requestKey is the key of a request by its method, its path and its body's
// hash. A method holds no space and the hash is the last 8 bytes, so no two
// requests that differ in any of the three share a key unless their bodies'
// hashes do; a reader compares the bodies themselves.
func requestKey(method, path string, body uint64) string {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], body)
	return method + " " + path + "\x00" + string(b[:])
}

// keyedHit is what a call's keyed exact-body pass (keyedExactBody) did.
type keyedHit struct {
	// ctx is the call's context from the pass on, and end, when not nil,
	// gives back the turn the pass took (admit).
	ctx context.Context
	end func()
	// found: a recording of the call's very request answers it. served is
	// what the claim served, nil when another call took the recording
	// first: the call then reads the store again.
	found  bool
	served *models.Mock
	// holdRearm: an open-at-stop recording of this same method and path
	// strictly outranks every answered recording on a differing non-noise
	// header, query parameter, or body, so primary matching must yield a miss
	// for decodeHTTP's open-at-stop fallback to hold the re-armed watch.
	holdRearm bool
}

// keyedExactBody is matchCascade's first answer with the proven switch off,
// its exact-body pass, read through requestIndex instead of the whole pool:
// the per-test recordings, then the session ones, that the store files under
// the call's method, path and body hash, in the pool's order, less what is
// spent, through the same schema match. That pass serves the pool's first
// schema-matched recording whose body is the call's, byte for byte; such a
// recording has the call's method, path and body and so its key, and the
// schema match keeps or drops each recording on its own, so it is the first
// of these too. The stateful cursor's group (cursorGroup) is the recordings of
// that one method, URL and body, all filed under the key, in the same order,
// so the cursor serves the same one of them. The claim is the pass's.
//
// found is false, and the cascade reads the whole pool as before, when no
// recording filed under the key is byte-equal to the call; when the call's
// url noise lets another path match; under exact serving, which reads by the
// test's mapping; or when the store reads no key. So each call is answered as
// the whole read answers it. The pass takes a turn (admit) only when the
// recordings it reads weigh over the bound, which the whole read then also
// does; mayAdmit is false once the call holds one.
func (h *HTTP) keyedExactBody(ctx context.Context, input *req, mockDb integrations.MockMemDb, headerNoise map[string][]string, urlNoise []string, statefulMocks, mayAdmit bool) (keyedHit, error) {
	hit := keyedHit{ctx: ctx}
	if exactMatchingForCtx(ctx, mockDb) || len(urlNoise) > 0 || integrations.ExactServing(mockDb) {
		return hit, nil
	}
	if _, exact := integrations.SequenceViewOf(mockDb); exact {
		return hit, nil
	}
	pr, ok := mockDb.(integrations.PerTestKeyRanger)
	if !ok {
		return hit, nil
	}
	sr, ok := mockDb.(integrations.SessionKeyReader)
	if !ok {
		return hit, nil
	}
	// If a URL redaction callback is registered and any unspent recording for
	// this method and segment count carries a secret-redacted URL path segment,
	// defer to matchCascade/keyedLaxRead so redacted-path tiering, ambiguity
	// checks, and open-at-stop rearm all observe it consistently.
	if httpSetMayHaveRedactedURL(mockDb) {
		redKey := redactedPathKey(input.method, strings.Count(input.url.EscapedPath(), "/"))
		var redactedKeyed []*models.Mock
		addRedacted := func(mk *models.Mock) bool {
			redactedKeyed = append(redactedKeyed, mk)
			return true
		}
		if err := pr.RangePerTestMocksWithKey(pathIndex, redKey, addRedacted); err != nil {
			return hit, nil
		}
		if err := sr.RangeSessionMocksWithKey(pathIndex, redKey, addRedacted); err != nil {
			return hit, nil
		}
		if len(integrations.WithoutSpent(mockDb, redactedKeyed)) > 0 {
			return hit, nil
		}
	}
	key := requestKey(input.method, input.url.Path, maphash.Bytes(requestSeed, input.body))
	var keyed []*models.Mock
	add := func(mk *models.Mock) bool {
		keyed = append(keyed, mk)
		return true
	}
	if !httpCompareBypassFastPaths.Load() && !h.verifying() && !isDryMatch(ctx) {
		baseDB, _ := ctx.Value(storeBaseKey{}).(integrations.MockMemDb)
		if uHit, okU, uErr := h.tryUniformExactOutsideSession(ctx, input, mockDb, baseDB, pr, sr, key, headerNoise, statefulMocks); uErr != nil {
			return uHit, uErr
		} else if okU {
			return uHit, nil
		}
		if fHit, okFast, fErr := h.tryFastKeyedExactEarlyStop(ctx, input, mockDb, pr, sr, key, headerNoise, statefulMocks, false); fErr != nil {
			return fHit, fErr
		} else if okFast {
			return fHit, nil
		}
	}
	// A read that fails is the whole read's to report.
	if err := pr.RangePerTestMocksWithKey(requestIndex, key, add); err != nil {
		return hit, nil
	}
	perTest := keyed[:len(keyed):len(keyed)]
	if err := sr.RangeSessionMocksWithKey(requestIndex, key, add); err != nil {
		return hit, nil
	}
	liveKeyed := integrations.WithoutSpent(mockDb, keyed)
	if shouldHoldOpenAtStopRearmFor(input, liveKeyed, headerNoise, exactMatchingForCtx(ctx, mockDb)) {
		hit.holdRearm = true
		return hit, nil
	}
	pool := filterHTTPPrimary(liveKeyed)
	if len(pool) == 0 {
		return hit, nil
	}
	own := openTestOwner(mockDb, perTest)
	ctx = context.WithValue(ctx, ownedKey{}, own)
	ctx = context.WithValue(ctx, storeKey{}, mockDb)
	if weight := int64(len(input.body)) + recordedBytes(pool, models.Method(input.method)); mayAdmit && weight > heavyCallBytes {
		turn, end, err := admit(ctx, input.client, weight)
		if err != nil {
			return hit, err
		}
		ctx, hit.ctx, hit.end = turn, turn, end
	}
	schemaMatched, err := h.SchemaMatch(ctx, input, pool, headerNoise, nil, false)
	if err != nil {
		return hit, err
	}
	schemaMatched = preferLatestStartupBoot(schemaMatched, own, integrations.StartupCutoffOf(mockDb))
	sortByRedactedURLSlots(input, schemaMatched, nil)
	byteEq := h.byteEqualBodyMatches(input.body, schemaMatched)
	if len(byteEq) == 0 {
		return hit, nil
	}
	if len(byteEq) > 1 {
		if personCands, personMatched := h.filterMocksByRequestPerson(input, byteEq); personMatched && len(personCands) > 0 {
			byteEq = personCands
		}
		liveH := buildLiveHeaderLower(input.header)
		if len(byteEq) > 1 && anyFitHasExactLogin(byteEq, liveH) {
			sameLoginCands := make([]*models.Mock, 0, len(byteEq))
			for _, m := range byteEq {
				if anyFitHasExactLogin([]*models.Mock{m}, liveH) {
					sameLoginCands = append(sameLoginCands, m)
				}
			}
			if len(sameLoginCands) > 0 {
				byteEq = sameLoginCands
			}
		}
	}
	best := byteEq[0]
	if len(byteEq) < len(schemaMatched) {
		schemaMatched = byteEq
	}
	if httpSetMayHaveRedactedURL(mockDb) {
		// If the best byte-equal hit still relies on URL redaction (>0 slots),
		// defer to keyedLaxRead/laxPasses so any 0-slot literal-URL mock on the
		// same (method, path) matching via ReqBodyNoise/userBodyNoise/Correlations/
		// Mock.Noise/canonical JSON can preempt it and ambiguity is checked over
		// the full pool.
		if httpURLRedactedSlots(input, best, nil) > 0 {
			return hit, nil
		}
		if len(schemaMatched) > 1 {
			zeroTier := make([]*models.Mock, 0, len(schemaMatched))
			for _, m := range schemaMatched {
				if httpURLRedactedSlots(input, m, nil) == 0 {
					zeroTier = append(zeroTier, m)
				}
			}
			if len(zeroTier) > 0 {
				schemaMatched = zeroTier
			}
		}
	}
	best, commitCursor, answered := h.cursorPick(best, schemaMatched, own, mockDb, statefulMocks)
	if answered != nil {
		return hit, nil
	}
	if ce := h.Logger.Check(zap.DebugLevel, "exact body match found"); ce != nil {
		ce.Write(zap.String("mock name", best.Name))
	}
	served, claimed, err := h.claim(context.WithValue(ctx, keepForRepeatsKey{}, true), best, mockDb, nil, nil)
	if err != nil {
		return hit, err
	}
	hit.found = true
	if !claimed {
		return hit, nil
	}
	recordServedAbsentExcusedForHTTP(ctx, mockDb, best, input, headerNoise, false)
	if commitCursor != nil {
		commitCursor()
	}
	hit.served = served
	return hit, nil
}

func (h *HTTP) tryReserveKeyedExact(name string) bool {
	if name == "" {
		return true
	}
	h.keyedExactMu.Lock()
	if h.keyedExactInFlight == nil {
		h.keyedExactInFlight = make(map[string]struct{}, 16)
	}
	if _, busy := h.keyedExactInFlight[name]; busy {
		h.keyedExactMu.Unlock()
		return false
	}
	h.keyedExactInFlight[name] = struct{}{}
	h.keyedExactMu.Unlock()
	return true
}

func (h *HTTP) releaseKeyedExact(name string) {
	if name == "" {
		return
	}
	h.keyedExactMu.Lock()
	delete(h.keyedExactInFlight, name)
	h.keyedExactMu.Unlock()
}

// keyedExactBodyOutsideFast serves an exact, read-only outside-of-test call on
// legacy recordings (no OutsideTestPool / no lifetime tags) via singleflight
// uniform session caching (supporting ConsumeCursorSaturate from DeriveLifetime
// rule #5 and ConsumeReuse) or tryFastKeyedExactEarlyStop without copying all N
// mocks in m.filtered / m.unfiltered. Callers must still invoke
// noteOutsideTestServe on a served hit.
func (h *HTTP) keyedExactBodyOutsideFast(ctx context.Context, input *req, mockDb, base integrations.MockMemDb, headerNoise map[string][]string, statefulMocks bool) (keyedHit, error) {
	hit := keyedHit{ctx: ctx}
	if input == nil || input.url == nil || mockDb == nil {
		return hit, nil
	}
	if exactMatchingForCtx(ctx, mockDb) || integrations.ExactServing(mockDb) {
		return hit, nil
	}
	if _, exact := integrations.SequenceViewOf(mockDb); exact {
		return hit, nil
	}
	pr, ok := mockDb.(integrations.PerTestKeyRanger)
	if !ok {
		return hit, nil
	}
	sr, ok := mockDb.(integrations.SessionKeyReader)
	if !ok {
		return hit, nil
	}
	if httpSetMayHaveRedactedURL(mockDb) {
		redKey := redactedPathKey(input.method, strings.Count(input.url.EscapedPath(), "/"))
		hasRedacted := false
		sg, hasSG := mockDb.(integrations.StagingGenerations)
		spentR, hasSR := mockDb.(integrations.SpentReader)
		checkRedacted := func(mk *models.Mock) bool {
			if mk == nil {
				return true
			}
			if hasSR && spentR.Spent(mk) {
				return true
			}
			if hasSG && mk.Name != "" && sg.MockSpent(mk.Name) {
				return true
			}
			hasRedacted = true
			return false
		}
		if err := pr.RangePerTestMocksWithKey(pathIndex, redKey, checkRedacted); err != nil || hasRedacted {
			return hit, nil
		}
		if err := sr.RangeSessionMocksWithKey(pathIndex, redKey, checkRedacted); err != nil || hasRedacted {
			return hit, nil
		}
	}
	key := requestKey(input.method, input.url.Path, maphash.Bytes(requestSeed, input.body))
	if uHit, okU, uErr := h.tryUniformExactOutsideSession(ctx, input, mockDb, base, pr, sr, key, headerNoise, statefulMocks); uErr != nil {
		return uHit, uErr
	} else if okU {
		if uHit.served != nil {
			keyedExactOutsideFastHits.Add(1)
		}
		return uHit, nil
	}
	fHit, okFast, fErr := h.tryFastKeyedExactEarlyStop(ctx, input, mockDb, pr, sr, key, headerNoise, statefulMocks, true)
	if fErr != nil {
		return fHit, fErr
	}
	if okFast {
		if fHit.served != nil {
			keyedExactOutsideFastHits.Add(1)
		}
		return fHit, nil
	}
	return hit, nil
}

// tryUniformExactOutsideSession serves large (>16) uniform legacy session
// buckets (including DeriveLifetime rule #5 ConsumeCursorSaturate mocks on
// recordings without lifetime lines) in O(1) time and O(1) memory per caller.
// One singleflight leader inspects and sorts the bucket once per
// SessionStructuralRevisionByKind(models.HTTP); all 200 concurrent callers
// pick distinct cursor indices without copying the full pool or colliding.
func (h *HTTP) tryUniformExactOutsideSession(
	ctx context.Context,
	input *req,
	mockDb, base integrations.MockMemDb,
	pr integrations.PerTestKeyRanger,
	sr integrations.SessionKeyReader,
	key string,
	headerNoise map[string][]string,
	statefulMocks bool,
) (keyedHit, bool, error) {
	hit := keyedHit{ctx: ctx}
	if !isReadOnlyHTTPInput(input) || isNarrowOutsideHTTPWrite(input) || isOutsideLoginBodyRoute(input) {
		return hit, false, nil
	}
	if h.hasOpenAtStopHTTPMocks(mockDb) {
		return hit, false, nil
	}
	if ep, epOK := integrations.MaxStartupBootEpochOf(mockDb, integrations.StartupCutoffOf(mockDb), models.HTTP); epOK && ep > 0 {
		return hit, false, nil
	}
	liveH := buildLiveHeaderLower(input.header)
	if models.RequestPersonIdentity(liveH, string(input.body)) != "" || liveHasOutsideLoginHeader(input.header) || liveHasHTTPSelectorHeader(input.header, headerNoise) {
		return hit, false, nil
	}
	target := base
	if target == nil {
		target = mockDb
	}
	srStruct, isStruct := target.(sessionStructuralRevisionByKindReader)
	if !isStruct {
		if srStruct2, ok2 := mockDb.(sessionStructuralRevisionByKindReader); ok2 {
			srStruct = srStruct2
			target = mockDb
		} else {
			return hit, false, nil
		}
	}
	sessRev := srStruct.SessionStructuralRevisionByKind(models.HTTP)
	if sessRev == 0 {
		return hit, false, nil
	}
	sg, hasSG := mockDb.(integrations.StagingGenerations)
	spentR, hasSR := mockDb.(integrations.SpentReader)
	isSpent := func(mk *models.Mock) bool {
		if mk == nil {
			return true
		}
		if hasSR && spentR.Spent(mk) {
			return true
		}
		if hasSG && mk.Name != "" && sg.MockSpent(mk.Name) {
			return true
		}
		return false
	}
	// Quick O(1) check: if any live per-test mock exists under this key, defer
	// to per-test-first paths.
	hasLivePT := false
	if rErr := pr.RangePerTestMocksWithKey(requestIndex, key, func(mk *models.Mock) bool {
		if mk == nil || mk.Spec.HTTPReq == nil || isSpent(mk) || isOpenAtStop(mk) || isExpectContinueRefused(mk) {
			return true
		}
		hasLivePT = true
		return false
	}); rErr != nil || hasLivePT {
		return hit, false, nil
	}

	cacheStoreKey := any(target)
	entry, leader, wait := h.uniformExactOutside.lookupOrBegin(cacheStoreKey, key, sessRev)
	if wait != nil {
		select {
		case <-wait.done:
		case <-ctx.Done():
			return hit, false, ctx.Err()
		}
		entry = wait.entry
	} else if leader != nil {
		// Arm WhenRestaged strictly outside cache locks (zero store hooks under locks).
		var evicted atomic.Bool
		built := &uniformExactOutsideEntry{sessRev: sessRev}
		save := false
		defer func() {
			h.uniformExactOutside.finishBuild(cacheStoreKey, key, sessRev, leader, built, save)
		}()
		integrations.WhenRestaged(target, uniformExactOutsideRestageSlot{c: &h.uniformExactOutside, key: cacheStoreKey}, func() {
			evicted.Store(true)
			h.uniformExactOutside.release(cacheStoreKey)
		})
		var bucket []*models.Mock
		rErr := sr.RangeSessionMocksWithKey(requestIndex, key, func(mk *models.Mock) bool {
			if mk == nil || mk.Kind != models.HTTP || mk.Spec.HTTPReq == nil || isSpent(mk) || isOpenAtStop(mk) || isExpectContinueRefused(mk) {
				return true
			}
			bucket = append(bucket, mk)
			return true
		})
		if rErr == nil && len(bucket) > 16 && !evicted.Load() && srStruct.SessionStructuralRevisionByKind(models.HTTP) == sessRev {
			first := bucket[0]
			uniform := first.Name != "" &&
				first.TestModeInfo.Lifetime == models.LifetimeSession &&
				(first.TestModeInfo.Consume == models.ConsumeReuse || first.TestModeInfo.Consume == models.ConsumeCursorSaturate) &&
				!models.IsMessageDelivery(first) &&
				!httpMockHasRequestNoise(first) && len(first.Spec.ReqBodyNoise) == 0 && len(first.Spec.Clocks) == 0 &&
				!hasVariables(first) && !mockHasOutsideLoginHeader(first) && !mockHasRedactedURLSlot(first) &&
				(first.Spec.Metadata[models.BootEpochMetadataKey] == "" || first.Spec.Metadata[models.BootEpochMetadataKey] == "0") &&
				!pathHasRedactedSegment(first) && !mockMayHaveMaskedURL(first) &&
				integrations.AbsentVerdictFor(mockDb, first) == nil &&
				!integrations.BorrowedByChangedCall(mockDb, first.Name, dynamicval.VerdictUnclear) &&
				h.cachedMockPerson(first) == ""
			firstDest := recordedDestination(first)
			if uniform {
				for _, m := range bucket[1:] {
					if m.Name == "" || m.TestModeInfo.Lifetime != models.LifetimeSession ||
						m.TestModeInfo.Consume != first.TestModeInfo.Consume || models.IsMessageDelivery(m) ||
						httpMockHasRequestNoise(m) || len(m.Spec.ReqBodyNoise) > 0 || len(m.Spec.Clocks) > 0 ||
						hasVariables(m) || mockHasOutsideLoginHeader(m) || mockHasRedactedURLSlot(m) ||
						(m.Spec.Metadata[models.BootEpochMetadataKey] != "" && m.Spec.Metadata[models.BootEpochMetadataKey] != "0") ||
						pathHasRedactedSegment(m) || mockMayHaveMaskedURL(m) ||
						integrations.AbsentVerdictFor(mockDb, m) != nil ||
						integrations.BorrowedByChangedCall(mockDb, m.Name, dynamicval.VerdictUnclear) ||
						h.cachedMockPerson(m) != "" ||
						!sameDestination(firstDest, recordedDestination(m)) ||
						!sameRecordedHTTPPlainRequest(first, m) {
						uniform = false
						break
					}
				}
			}
			if uniform {
				if first.TestModeInfo.Consume == models.ConsumeReuse {
					// Order reusable recordings by canonical SortOrder so any
					// rebuild continues from the least-recently-used mock,
					// matching the full path.
					needSort := false
					for i := 1; i < len(bucket); i++ {
						if mockOrderLess(bucket[i], bucket[i-1]) {
							needSort = true
							break
						}
					}
					if needSort {
						sort.SliceStable(bucket, func(i, j int) bool { return mockOrderLess(bucket[i], bucket[j]) })
					}
				} else {
					needSort := false
					for i := 1; i < len(bucket); i++ {
						if recordedBefore(bucket[i], bucket[i-1]) {
							needSort = true
							break
						}
					}
					if needSort {
						sort.SliceStable(bucket, func(i, j int) bool { return recordedBefore(bucket[i], bucket[j]) })
					}
				}
				ck, okCK := models.StatefulSequenceKey(bucket[0])
				if !okCK {
					ck = cursorKey(string(bucket[0].Spec.HTTPReq.Method), bucket[0].Spec.HTTPReq.URL, bucket[0].Spec.HTTPReq.EffectiveBody())
				}
				built.uniform = true
				built.sorted = bucket
				built.consume = first.TestModeInfo.Consume
				built.cursorKey = ck
				built.inFlight = make(map[int]struct{}, 16)
				built.servedIdx = make(map[int]struct{}, 16)
			}
		}
		save = !evicted.Load() && srStruct.SessionStructuralRevisionByKind(models.HTTP) == sessRev
		entry = built
	}
	if entry == nil || !entry.uniform || len(entry.sorted) <= 16 {
		return hit, false, nil
	}
	if srStruct.SessionStructuralRevisionByKind(models.HTTP) != sessRev {
		return hit, false, nil
	}

	e0 := entry.sorted[0]
	liveDest := liveDestination(ctx, input)
	if (liveDest.host != "" || liveDest.key != "") && !sameDestination(liveDest, recordedDestination(e0)) {
		return hit, false, nil
	}
	if string(e0.Spec.HTTPReq.Method) != input.method {
		return hit, false, nil
	}
	if mm, mp, okP := fastIndexedRequest(e0); !okP || mm != input.method || mp != input.url.Path {
		return hit, false, nil
	}
	recBody := e0.Spec.HTTPReq.EffectiveBody()
	if len(recBody) != len(input.body) || recBody != string(input.body) {
		return hit, false, nil
	}
	if !h.queryParamsMatchWithNoiseOpts(ctx, e0.Spec.HTTPReq.URLParams, input.url.Query(), nil, nil, nil, false, false, dynamicval.Options{}, nil) {
		return hit, false, nil
	}
	if okH, _ := h.headersContainKeysWithAbsentCtx(ctx, e0.Spec.HTTPReq.Header, input.header, headerNoise, e0.Spec.Metadata, nil, nil, models.RequestHeaderAbsentNoise{}, liveDest.host); !okH {
		return hit, false, nil
	}
	if !outsideRawRequestExact(input, e0) {
		return hit, false, nil
	}
	for k, rv := range e0.Spec.HTTPReq.Header {
		lk := strings.ToLower(k)
		if !models.IsRequestMeaningHeader(lk) {
			continue
		}
		if lv, okL := liveH[lk]; !okL || lv != rv {
			return hit, false, nil
		}
	}

	cs, hasCS := mockDb.(integrations.MockCursor)
	useCursor := statefulMocks && entry.consume == models.ConsumeCursorSaturate
	if useCursor && !hasCS {
		return hit, false, nil
	}
	n := len(entry.sorted)
	own := openTestOwner(mockDb, nil)
	claimCtx := context.WithValue(context.WithValue(ctx, ownedKey{}, own), storeKey{}, mockDb)

	for attempt := 0; attempt < 4; attempt++ {
		var (
			pickedIdx int
			picked    *models.Mock
			reserved  bool
		)
		if useCursor {
			// Read store cursor strictly outside entry.pickMu (zero store calls under cache locks).
			startIdx := cs.MockCursorIndex(entry.cursorKey, n)
			if startIdx < 0 {
				return hit, false, nil
			}
			if startIdx >= n {
				startIdx = n - 1
			}
			idx := startIdx
			for idx < n {
				entry.pickMu.Lock()
				for idx < n-1 {
					_, busy := entry.inFlight[idx]
					_, done := entry.servedIdx[idx]
					if !busy && !done {
						break
					}
					idx++
				}
				cand := entry.sorted[idx]
				res := false
				if idx < n-1 {
					entry.inFlight[idx] = struct{}{}
					res = true
				}
				entry.pickMu.Unlock()
				if !isSpent(cand) {
					pickedIdx = idx
					picked = cand
					reserved = res
					break
				}
				if res {
					entry.pickMu.Lock()
					delete(entry.inFlight, idx)
					entry.pickMu.Unlock()
				}
				idx++
			}
		} else {
			for step := 0; step < n; step++ {
				entry.pickMu.Lock()
				start := entry.nextRR % n
				candIdx := -1
				for off := 0; off < n; off++ {
					i := (start + off) % n
					if _, busy := entry.inFlight[i]; busy {
						continue
					}
					entry.inFlight[i] = struct{}{}
					entry.nextRR = (i + 1) % n
					candIdx = i
					break
				}
				entry.pickMu.Unlock()
				if candIdx < 0 {
					break
				}
				cand := entry.sorted[candIdx]
				if !isSpent(cand) {
					pickedIdx = candIdx
					picked = cand
					reserved = true
					break
				}
				entry.pickMu.Lock()
				delete(entry.inFlight, candIdx)
				entry.pickMu.Unlock()
			}
		}
		if picked == nil {
			return hit, false, nil
		}

		if ce := h.Logger.Check(zap.DebugLevel, "exact body match found"); ce != nil {
			ce.Write(zap.String("mock name", picked.Name))
		}
		served, claimed, err := h.claim(context.WithValue(claimCtx, keepForRepeatsKey{}, true), picked, mockDb, nil, nil)
		if err != nil {
			if reserved {
				entry.pickMu.Lock()
				delete(entry.inFlight, pickedIdx)
				entry.pickMu.Unlock()
			}
			return hit, false, err
		}
		if claimed {
			if useCursor {
				cs.AdvanceMockCursor(entry.cursorKey, pickedIdx, n)
			}
			if reserved {
				entry.pickMu.Lock()
				delete(entry.inFlight, pickedIdx)
				if useCursor && entry.servedIdx != nil {
					entry.servedIdx[pickedIdx] = struct{}{}
				}
				entry.pickMu.Unlock()
			}
			hit.ctx = claimCtx
			hit.found = true
			recordServedAbsentExcusedForHTTP(claimCtx, mockDb, picked, input, headerNoise, false)
			hit.served = served
			return hit, true, nil
		}
		if reserved {
			entry.pickMu.Lock()
			delete(entry.inFlight, pickedIdx)
			entry.pickMu.Unlock()
		}
		if attempt == 3 {
			hit.ctx = claimCtx
			hit.found = true
			return hit, true, nil
		}
	}
	return hit, false, nil
}

// tryFastKeyedExactEarlyStop stops RangePerTestMocksWithKey (first, preserving
// per-test-before-session precedence) or RangeSessionMocksWithKey on the first
// eligible exact-matching mock (batch size 16) instead of copying and running
// SchemaMatch over all N recordings (e.g. 6,003 legacy mocks without lifetime
// lines under 200 concurrent callers). Any non-trivial mock (noise, clocks,
// variables, login/person identity, redacted URLs, multi-boot-epoch,
// open-at-stop mocks, ConsumeCursorSaturate, differing request-meaning
// headers, or mixed hosts when outsideFast is true) bails out cleanly to full
// matching so fast == full holds.
func (h *HTTP) tryFastKeyedExactEarlyStop(
	ctx context.Context,
	input *req,
	mockDb integrations.MockMemDb,
	pr integrations.PerTestKeyRanger,
	sr integrations.SessionKeyReader,
	key string,
	headerNoise map[string][]string,
	statefulMocks bool,
	outsideFast bool,
) (keyedHit, bool, error) {
	hit := keyedHit{ctx: ctx}
	if input == nil || input.url == nil || mockDb == nil || pr == nil || sr == nil {
		return hit, false, nil
	}
	if outsideFast && (!isReadOnlyHTTPInput(input) || isNarrowOutsideHTTPWrite(input) || isOutsideLoginBodyRoute(input)) {
		return hit, false, nil
	}
	if h.hasOpenAtStopHTTPMocks(mockDb) {
		return hit, false, nil
	}
	if ep, epOK := integrations.MaxStartupBootEpochOf(mockDb, integrations.StartupCutoffOf(mockDb), models.HTTP); epOK && ep > 0 {
		return hit, false, nil
	}
	liveH := buildLiveHeaderLower(input.header)
	if models.RequestPersonIdentity(liveH, string(input.body)) != "" {
		return hit, false, nil
	}
	if liveHasOutsideLoginHeader(input.header) || liveHasHTTPSelectorHeader(input.header, headerNoise) {
		return hit, false, nil
	}

	liveDest := liveDestination(ctx, input)
	reqQuery := input.url.Query()
	method := input.method
	path := input.url.Path
	sg, hasSG := mockDb.(integrations.StagingGenerations)
	spentR, hasSR := mockDb.(integrations.SpentReader)

	const maxScan = 512
	scanTier := func(rangeFn func(*integrations.MockIndex, string, func(*models.Mock) bool) error) (picked *models.Mock, reserved string, sawAnyLive bool, bail bool, err error) {
		scanned := 0
		rErr := rangeFn(requestIndex, key, func(mk *models.Mock) bool {
			scanned++
			if scanned > maxScan {
				bail = true
				return false
			}
			if mk == nil || mk.Spec.HTTPReq == nil {
				return true
			}
			if hasSR && spentR.Spent(mk) {
				return true
			}
			if hasSG && mk.Name != "" && sg.MockSpent(mk.Name) {
				return true
			}
			if isOpenAtStop(mk) || isExpectContinueRefused(mk) {
				return true
			}
			sawAnyLive = true
			if httpMockHasRequestNoise(mk) || len(mk.Spec.ReqBodyNoise) > 0 || len(mk.Spec.Clocks) > 0 ||
				hasVariables(mk) || mockHasOutsideLoginHeader(mk) || mockHasRedactedURLSlot(mk) ||
				pathHasRedactedSegment(mk) || mockMayHaveMaskedURL(mk) ||
				integrations.AbsentVerdictFor(mockDb, mk) != nil ||
				integrations.BorrowedByChangedCall(mockDb, mk.Name, dynamicval.VerdictUnclear) {
				bail = true
				return false
			}
			if statefulMocks && mk.TestModeInfo.Consume == models.ConsumeCursorSaturate {
				bail = true
				return false
			}
			if outsideFast && (liveDest.host != "" || liveDest.key != "") && !sameDestination(liveDest, recordedDestination(mk)) {
				bail = true
				return false
			}
			if string(mk.Spec.HTTPReq.Method) != method {
				return true
			}
			if mm, mp, okP := fastIndexedRequest(mk); !okP || mm != method || mp != path {
				return true
			}
			recBody := mk.Spec.HTTPReq.EffectiveBody()
			if len(recBody) != len(input.body) || recBody != string(input.body) {
				return true
			}
			if !h.queryParamsMatchWithNoiseOpts(ctx, mk.Spec.HTTPReq.URLParams, reqQuery, nil, nil, nil, false, false, dynamicval.Options{}, nil) {
				return true
			}
			if okH, _ := h.headersContainKeysWithAbsentCtx(ctx, mk.Spec.HTTPReq.Header, input.header, headerNoise, mk.Spec.Metadata, nil, nil, models.RequestHeaderAbsentNoise{}, liveDest.host); !okH {
				return true
			}
			if outsideFast && !outsideRawRequestExact(input, mk) {
				bail = true
				return false
			}
			for k, rv := range mk.Spec.HTTPReq.Header {
				lk := strings.ToLower(k)
				if !models.IsRequestMeaningHeader(lk) {
					continue
				}
				if lv, okL := liveH[lk]; !okL || lv != rv {
					bail = true
					return false
				}
			}
			if !h.tryReserveKeyedExact(mk.Name) {
				return true
			}
			picked = mk
			reserved = mk.Name
			return false
		})
		return picked, reserved, sawAnyLive, bail, rErr
	}

	for attempt := 0; attempt < 4; attempt++ {
		picked, reserved, sawPT, bail, rErr := scanTier(pr.RangePerTestMocksWithKey)
		fromPerTest := picked != nil
		if rErr != nil || bail {
			if reserved != "" {
				h.releaseKeyedExact(reserved)
			}
			return hit, false, nil
		}
		if picked == nil {
			if sawPT {
				// Per-test mocks exist under this key but none matched early; let
				// full matching evaluate per-test before session.
				return hit, false, nil
			}
			picked, reserved, _, bail, rErr = scanTier(sr.RangeSessionMocksWithKey)
			if rErr != nil || bail || picked == nil {
				if reserved != "" {
					h.releaseKeyedExact(reserved)
				}
				return hit, false, nil
			}
		}

		var own func(*models.Mock) bool
		if fromPerTest {
			own = openTestOwner(mockDb, []*models.Mock{picked})
		} else {
			own = openTestOwner(mockDb, nil)
		}
		claimCtx := context.WithValue(context.WithValue(ctx, ownedKey{}, own), storeKey{}, mockDb)

		if ce := h.Logger.Check(zap.DebugLevel, "exact body match found"); ce != nil {
			ce.Write(zap.String("mock name", picked.Name))
		}
		served, claimed, err := h.claim(context.WithValue(claimCtx, keepForRepeatsKey{}, true), picked, mockDb, nil, nil)
		h.releaseKeyedExact(reserved)
		if err != nil {
			return hit, false, err
		}
		if claimed {
			hit.ctx = claimCtx
			hit.found = true
			recordServedAbsentExcusedForHTTP(claimCtx, mockDb, picked, input, headerNoise, false)
			hit.served = served
			return hit, true, nil
		}
		if attempt == 3 {
			hit.ctx = claimCtx
			hit.found = true
			return hit, true, nil
		}
	}
	return hit, false, nil
}
