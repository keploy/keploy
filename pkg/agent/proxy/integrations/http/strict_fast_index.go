package http

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
	"weak"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/authid"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

const maxCachedRecordedJSONBytes = 64 << 10

type cachedRecordedJSON struct {
	req    weak.Pointer[models.HTTPReq]
	ptr    uintptr
	length int
	sample [64]byte
	doc    interface{}
	ok     bool
}

type recordedJSONCleanupKey struct {
	addr uintptr
	req  weak.Pointer[models.HTTPReq]
}

var recordedJSONDocs sync.Map // uintptr(*models.HTTPReq) -> *cachedRecordedJSON

func forgetRecordedJSON(key recordedJSONCleanupKey) {
	if v, ok := recordedJSONDocs.Load(key.addr); ok {
		if c := v.(*cachedRecordedJSON); c.req == key.req {
			recordedJSONDocs.CompareAndDelete(key.addr, c)
		}
	}
}

// recordedJSONDoc decodes a recorded HTTPReq's JSON body at most once per
// recording while validating that the underlying string bytes have not been
// mutated in place (safe across test fixtures, bounded to 64 KiB, and weakly
// referenced so recordings are collected freely).
func recordedJSONDoc(r *models.HTTPReq) (interface{}, bool) {
	if r == nil {
		return nil, false
	}
	if r.BodyUndecoded {
		return decodeJSONDoc(r.BodyRaw)
	}
	body := r.Body
	if len(body) == 0 {
		return nil, false
	}
	if len(body) > maxCachedRecordedJSONBytes {
		return decodeJSONDoc(recordedBody(r))
	}
	addr := uintptr(unsafe.Pointer(r))
	ptr := uintptr(unsafe.Pointer(unsafe.StringData(body)))
	sample := sampleStringBytes(body)
	if v, ok := recordedJSONDocs.Load(addr); ok {
		c := v.(*cachedRecordedJSON)
		if c.req.Value() == r && c.ptr == ptr && c.length == len(body) && c.sample == sample {
			return c.doc, c.ok
		}
	}
	doc, ok := decodeJSONDoc(recordedBody(r))
	wp := weak.Make(r)
	entry := &cachedRecordedJSON{
		req:    wp,
		ptr:    ptr,
		length: len(body),
		sample: sample,
		doc:    doc,
		ok:     ok,
	}
	if old, _ := recordedJSONDocs.Swap(addr, entry); old == nil || old.(*cachedRecordedJSON).req != wp {
		runtime.AddCleanup(r, forgetRecordedJSON, recordedJSONCleanupKey{addr: addr, req: wp})
	}
	return doc, ok
}

type cachedRecordedPrint struct {
	req       weak.Pointer[models.HTTPReq]
	ptr       uintptr
	length    int
	sample    [64]byte
	mu        sync.Mutex
	plainDone bool
	plainSum  uint64
	plainOK   bool
	masked    map[string]cachedMaskedPrint
}

type cachedMaskedPrint struct {
	sum uint64
	ok  bool
}

type recordedPrintCleanupKey struct {
	addr uintptr
	req  weak.Pointer[models.HTTPReq]
}

var (
	recordedBodyPrints  sync.Map // uintptr(*models.HTTPReq) -> *cachedRecordedPrint
	strictDynamicJudged atomic.Int64
	// testDisableLargeBodyFastPaths lets differential tests toggle the
	// large-body quick paths ON vs OFF to assert byte-for-byte identical choices.
	testDisableLargeBodyFastPaths atomic.Bool
)

// StrictDynamicJudgedCount returns the cumulative number of dynamic-value
// judge evaluations performed by the HTTP matcher (used by tests to verify
// step caps).
func StrictDynamicJudgedCount() int64 {
	return strictDynamicJudged.Load()
}

func forgetRecordedPrint(key recordedPrintCleanupKey) {
	if v, ok := recordedBodyPrints.Load(key.addr); ok {
		if c := v.(*cachedRecordedPrint); c.req == key.req {
			recordedBodyPrints.CompareAndDelete(key.addr, c)
		}
	}
}

// getOrBuildRecordedPrint returns the weak per-*models.HTTPReq print cache
// entry. Unlike recordedJSONDoc (which caches decoded DOM trees and caps at
// 64 KiB), cachedRecordedPrint stores only 64-bit prints and a 64-byte sample
// without retaining body bytes, so caching is safe for arbitrarily large
// bodies (e.g. 300 KiB - 2 MiB JSON payloads) and prevents repeated re-hashing
// across window/pool rebuilds.
func getOrBuildRecordedPrint(r *models.HTTPReq) *cachedRecordedPrint {
	if r == nil || r.BodyUndecoded || len(r.Body) == 0 {
		return nil
	}
	if testDisableLargeBodyFastPaths.Load() && len(r.Body) > maxCachedRecordedJSONBytes {
		return nil
	}
	body := r.Body
	addr := uintptr(unsafe.Pointer(r))
	ptr := uintptr(unsafe.Pointer(unsafe.StringData(body)))
	sample := sampleStringBytes(body)
	if v, ok := recordedBodyPrints.Load(addr); ok {
		c := v.(*cachedRecordedPrint)
		if c.req.Value() == r && c.ptr == ptr && c.length == len(body) && c.sample == sample {
			return c
		}
	}
	wp := weak.Make(r)
	entry := &cachedRecordedPrint{
		req:    wp,
		ptr:    ptr,
		length: len(body),
		sample: sample,
	}
	if actual, loaded := recordedBodyPrints.LoadOrStore(addr, entry); loaded {
		c := actual.(*cachedRecordedPrint)
		if c.req.Value() == r && c.ptr == ptr && c.length == len(body) && c.sample == sample {
			return c
		}
		if old, _ := recordedBodyPrints.Swap(addr, entry); old == nil || old.(*cachedRecordedPrint).req != wp {
			runtime.AddCleanup(r, forgetRecordedPrint, recordedPrintCleanupKey{addr: addr, req: wp})
		}
		return entry
	}
	runtime.AddCleanup(r, forgetRecordedPrint, recordedPrintCleanupKey{addr: addr, req: wp})
	return entry
}

// recordedPlainBodyPrintByReq caches bodyPrint(recordedBody(r), nil) weakly on
// *models.HTTPReq so large recorded bodies are hashed at most once across
// replay.
func recordedPlainBodyPrintByReq(r *models.HTTPReq) (uint64, bool) {
	if r == nil {
		return 0, false
	}
	if !r.BodyUndecoded {
		if c := getOrBuildRecordedPrint(r); c != nil {
			c.mu.Lock()
			if c.plainDone {
				sum, ok := c.plainSum, c.plainOK
				c.mu.Unlock()
				return sum, ok
			}
			c.mu.Unlock()
			sum, ok := bodyPrint(recordedBody(r), nil)
			c.mu.Lock()
			c.plainSum = sum
			c.plainOK = ok
			c.plainDone = true
			c.mu.Unlock()
			return sum, ok
		}
	}
	return bodyPrint(recordedBody(r), nil)
}

// recordedPlainPrint returns plainPrint(m), caching the canonical body print
// weakly per *models.HTTPReq when the recording has no noise or body clocks.
func recordedPlainPrint(m *models.Mock) (uint64, bool) {
	if m == nil || m.Spec.HTTPReq == nil {
		return 0, false
	}
	r := m.Spec.HTTPReq
	if r.BodyUndecoded || httpMockHasRequestNoise(m) || len(m.Spec.ReqBodyNoise) > 0 || bodyClock(m.Spec.Clocks) {
		return plainPrint(m)
	}
	mt := mediaTypeKey(headerValue(r.Header, "Content-Type"))
	if mt == "application/x-www-form-urlencoded" || strings.HasPrefix(mt, "multipart/") {
		return 0, false
	}
	if len(r.Body) == 0 {
		return plainPrint(m)
	}
	return recordedPlainBodyPrintByReq(r)
}

// recordedMaskedPrint returns the flat-key user-body-noise masked print of m,
// caching it weakly per (*models.HTTPReq, maskKey).
func recordedMaskedPrint(m *models.Mock, userMask *bodyNoiseMask, maskKey string, bareKeys []string) (uint64, bool) {
	if m == nil || m.Spec.HTTPReq == nil || userMask == nil {
		return 0, false
	}
	r := m.Spec.HTTPReq
	if r.BodyUndecoded || httpMockHasRequestNoise(m) || len(m.Spec.ReqBodyNoise) > 0 || bodyClock(m.Spec.Clocks) {
		return 0, false
	}
	mt := mediaTypeKey(headerValue(r.Header, "Content-Type"))
	if mt == "application/x-www-form-urlencoded" || strings.HasPrefix(mt, "multipart/") {
		return 0, false
	}
	if c := getOrBuildRecordedPrint(r); c != nil {
		c.mu.Lock()
		if v, ok := c.masked[maskKey]; ok {
			c.mu.Unlock()
			return v.sum, v.ok
		}
		c.mu.Unlock()
		recBytes := recordedBody(r)
		var res cachedMaskedPrint
		if jsonBodyFlatExactKeys(recBytes, bareKeys) {
			res.sum, res.ok = streamBodyPrintMasked(recBytes, userMask)
		}
		c.mu.Lock()
		if c.masked == nil {
			c.masked = make(map[string]cachedMaskedPrint, 2)
		}
		c.masked[maskKey] = res
		c.mu.Unlock()
		return res.sum, res.ok
	}
	recBytes := recordedBody(r)
	if !jsonBodyFlatExactKeys(recBytes, bareKeys) {
		return 0, false
	}
	return streamBodyPrintMasked(recBytes, userMask)
}

// recordedMaskedBodyPrintByReq caches streamBodyPrintMasked(recordedBody(r),
// mask) weakly on *models.HTTPReq under a strict-mask key so large recorded
// bodies are hashed at most once across the entire replay.
func recordedMaskedBodyPrintByReq(r *models.HTTPReq, mask *bodyNoiseMask) (uint64, bool) {
	if r == nil || mask == nil {
		return 0, false
	}
	if !r.BodyUndecoded {
		if c := getOrBuildRecordedPrint(r); c != nil {
			cacheKey := "sm\x00" + mask.key
			c.mu.Lock()
			if v, ok := c.masked[cacheKey]; ok {
				c.mu.Unlock()
				return v.sum, v.ok
			}
			c.mu.Unlock()
			sum, ok := streamBodyPrintMasked(recordedBody(r), mask)
			c.mu.Lock()
			if c.masked == nil {
				c.masked = make(map[string]cachedMaskedPrint, 2)
			}
			c.masked[cacheKey] = cachedMaskedPrint{sum: sum, ok: ok}
			c.mu.Unlock()
			return sum, ok
		}
	}
	return streamBodyPrintMasked(recordedBody(r), mask)
}

// recordedStrictMaskedPrint returns strictMaskedPrint(m, nil) with weak
// per-*models.HTTPReq caching of the masked body print.
func recordedStrictMaskedPrint(m *models.Mock) (*bodyNoiseMask, uint64, bool) {
	if m == nil || m.Spec.HTTPReq == nil {
		return nil, 0, false
	}
	r := m.Spec.HTTPReq
	if r.BodyUndecoded || len(m.Spec.ReqBodyNoise) == 0 || bodyClock(m.Spec.Clocks) {
		return nil, 0, false
	}
	if mt := mediaTypeKey(headerValue(r.Header, "Content-Type")); mt == "application/x-www-form-urlencoded" || strings.HasPrefix(mt, "multipart/") {
		return nil, 0, false
	}
	if httpMockHasRequestNoise(m) {
		return strictMaskedPrint(m, nil)
	}
	mask, ok := parseBodyNoiseMask(m.Spec.ReqBodyNoise, false, nil)
	if !ok {
		return nil, 0, false
	}
	if mask == nil {
		sum, ok := recordedPlainBodyPrintByReq(r)
		return nil, sum, ok
	}
	sum, ok := recordedMaskedBodyPrintByReq(r, mask)
	return mask, sum, ok
}

func uniformBucketSameOwner(bucket []*models.Mock, own func(*models.Mock) bool) bool {
	if own == nil || len(bucket) <= 1 {
		return true
	}
	firstOwn := own(bucket[0])
	for _, m := range bucket[1:] {
		if own(m) != firstOwn {
			return false
		}
	}
	return true
}

func sampleStringBytes(s string) [64]byte {
	var out [64]byte
	n := len(s)
	if n <= len(out) {
		copy(out[:], s)
		return out
	}
	copy(out[:32], s[:32])
	copy(out[32:], s[n-32:])
	return out
}

// cacheKeyBase unwraps per-call round wrappers (such as heldScope) via
// unwrapHTTPCacheKeyDb while stopping at per-connection scoped views (such as
// scopedMockDb with its own OutsidePoolRevision) and rejecting unhashable
// value-typed MockMemDb wrappers (such as answeredOnly).
func cacheKeyBase(db integrations.MockMemDb) (integrations.MockMemDb, bool) {
	if db == nil {
		return nil, false
	}
	if _, isAO := db.(answeredOnly); isAO {
		return nil, false
	}
	cur := unwrapHTTPCacheKeyDb(db)
	if cur == nil {
		return nil, false
	}
	if _, isAO := cur.(answeredOnly); isAO {
		return nil, false
	}
	if reflect.ValueOf(cur).Kind() != reflect.Pointer {
		return nil, false
	}
	return cur, true
}

// dynamicPoolBucketIndex caches per-(method, path) and per-(method, segCount)
// candidate buckets for a staging pool so repeated calls to the same route
// never scan unrelated recordings or reallocate per-call tracking maps.
type dynamicPoolBucketIndex struct {
	mu               sync.Mutex
	ownerDB          integrations.MockMemDb
	gen              uint64
	sharedGen        integrations.SharedGen
	hasSharedGen     bool
	lastGen          uint64
	lastCount        int
	urlKey           string
	firstMock        *models.Mock
	lastMock         *models.Mock
	totalCount       int
	members          map[*models.Mock]struct{}
	consumed         map[*models.Mock]struct{}
	byMethodPath     map[string][]*models.Mock
	byMethodSegCount map[string][]*models.Mock
	byMethodWild     map[string][]*models.Mock
	hasPIIMasked     bool
	hasBinaryBody    bool
	hasArrayBody     bool
	// nextUnserved holds the forward-only leading-spent cursor per bucket key
	// for sequential look-alike and binary calls within the active test.
	cursorStamp  uint64
	nextUnserved map[string]int
	// exactPrints lazily indexes byMethodPath[pk] by canonical body print
	// while preserving original bucket order.
	exactPrints map[string]*exactPrintBucket
	// uniformPlain lazily caches whether every recording in byMethodPath[pk]
	// is an identical plain recording with the same consume/lifetime settings;
	// uniformSorted holds an immutable recordedBefore-sorted copy for uniform
	// buckets so byMethodPath is never mutated after construction.
	uniformPlain  map[string]bool
	uniformSorted map[string][]*models.Mock
	// noKnownLogins lazily caches whether byMethodPath[pk] contains zero
	// recordings with a known (unmasked) login identity under a given header
	// noise set.
	noKnownLogins map[string]bool
	// exactLoginVals lazily indexes recorded login header name/value pairs per
	// bucket so renewed same-user tokens know in O(1) whether any recording in
	// the bucket carries the live call's exact login header string.
	exactLoginVals map[string]map[string]struct{}
	// noOwned lazily caches whether zero recordings in byMethodPath[pk] are
	// owned by the open test for the live window channel noOwnedWinSig.
	noOwned       map[string]bool
	noOwnedWinSig <-chan struct{}
}

// hasKnownLiveLogin reports whether input carries an unmasked, known login
// identity so large multi-user buckets prefer same-login proposals first.
func hasKnownLiveLogin(input *req, n strictNoise) bool {
	if input == nil {
		return false
	}
	id, kind, _, present := primaryLiveLoginIdentity(input.header, n)
	return present && kind != authid.KindUnknown && id != ""
}

type indexedPrintEntry struct {
	order int
	mock  *models.Mock
}

type mockReqNoisePrintGroup struct {
	mask  *bodyNoiseMask
	bySum map[uint64][]indexedPrintEntry
}

type exactPrintBucket struct {
	bySum     map[uint64][]indexedPrintEntry
	mockMasks []*mockReqNoisePrintGroup
	unprinted []indexedPrintEntry
}

type shrinkPoolLoginMeta struct {
	gen             uint64
	length          int
	headerKey       string
	firstMock       weak.Pointer[models.Mock]
	secondMock      weak.Pointer[models.Mock]
	lastMock        weak.Pointer[models.Mock]
	noKnownLogins   bool
	exactLoginVals  map[string]struct{}
	exactLoginOverf bool
}

type dynamicPoolIndexCache struct {
	mu         sync.Mutex
	byDB       map[integrations.MockMemDb]*dynamicPoolBucketIndex
	shrinkMeta map[integrations.MockMemDb]*shrinkPoolLoginMeta
}

func (c *dynamicPoolIndexCache) release(base integrations.MockMemDb) {
	c.mu.Lock()
	delete(c.byDB, base)
	delete(c.shrinkMeta, base)
	c.mu.Unlock()
}

// shrinkPoolLoginInfo returns cached login-header summary metadata for a
// shrinking non-exact ConsumeOnce pool. Monotonicity is strictly verified on
// every step: the cached summary is reused ONLY if (a) StagingGeneration,
// length, headerNoiseKey, firstMock, and lastMock are unchanged, OR (b)
// StagingGeneration advanced by exactly 1, length shrank by exactly 1,
// headerNoiseKey is unchanged, pool[0] == previous pool[1], and pool[last] ==
// previous pool[last] (exact prefix consumption of a strictly shrinking subset).
// All mock references are weak pointers so recordings are never retained.
func (c *dynamicPoolIndexCache) shrinkPoolLoginInfo(mockDb integrations.MockMemDb, pool []*models.Mock, n strictNoise) *shrinkPoolLoginMeta {
	if len(pool) <= 16 {
		return nil
	}
	base, ok := cacheKeyBase(mockDb)
	if !ok {
		return nil
	}
	gen, genOK := integrations.StagingGenerationOf(mockDb, models.HTTP)
	if !genOK || !integrations.KeptGeneration(gen) {
		return nil
	}
	hk := headerNoiseKey(n.header)
	firstM := pool[0]
	secondM := pool[1]
	lastM := pool[len(pool)-1]

	c.mu.Lock()
	meta := c.shrinkMeta[base]
	if meta != nil && meta.headerKey == hk {
		if meta.gen == gen && meta.length == len(pool) &&
			meta.firstMock.Value() == firstM && meta.lastMock.Value() == lastM {
			c.mu.Unlock()
			return meta
		}
		if gen == meta.gen+1 && len(pool) == meta.length-1 &&
			meta.secondMock.Value() == firstM && meta.lastMock.Value() == lastM {
			meta.gen = gen
			meta.length = len(pool)
			meta.firstMock = weak.Make(firstM)
			meta.secondMock = weak.Make(secondM)
			c.mu.Unlock()
			return meta
		}
	}
	c.mu.Unlock()

	noKnown := true
	exactVals := make(map[string]struct{}, 4)
	overflow := false
	for _, m := range pool {
		if m == nil || m.Spec.HTTPReq == nil {
			continue
		}
		if noKnown {
			var nc *util.NoiseChecker
			if len(m.Noise) > 0 {
				nc = util.NewNoiseChecker(m.Noise)
			}
			id, kind, _, present := primaryLoginIdentityFromHeaders(m.Spec.HTTPReq.Header, m.Noise, nc, n)
			if present && kind != authid.KindUnknown && id != "" {
				noKnown = false
			}
		}
		if !overflow {
			for k, rv := range m.Spec.HTTPReq.Header {
				lk := strings.ToLower(k)
				if !models.IsRequestLoginHeader(lk) {
					continue
				}
				if isRecordedHeaderKeyNoised(m.Noise, lk) || isRecordedHeaderMasked(m, rv) {
					continue
				}
				exactVals[lk+"\x00"+rv] = struct{}{}
				if len(exactVals) > 64 {
					overflow = true
					exactVals = nil
					break
				}
			}
		}
	}
	fresh := &shrinkPoolLoginMeta{
		gen:             gen,
		length:          len(pool),
		headerKey:       hk,
		firstMock:       weak.Make(firstM),
		secondMock:      weak.Make(secondM),
		lastMock:        weak.Make(lastM),
		noKnownLogins:   noKnown,
		exactLoginVals:  exactVals,
		exactLoginOverf: overflow,
	}
	c.mu.Lock()
	if c.shrinkMeta == nil {
		c.shrinkMeta = make(map[integrations.MockMemDb]*shrinkPoolLoginMeta, 2)
	} else if len(c.shrinkMeta) > 8 {
		clear(c.shrinkMeta)
	}
	c.shrinkMeta[base] = fresh
	c.mu.Unlock()
	return fresh
}

func (m *shrinkPoolLoginMeta) hasExactLoginValue(liveHeader http.Header, n strictNoise) bool {
	if m == nil || m.exactLoginOverf || len(m.exactLoginVals) > 1 {
		return true
	}
	if len(m.exactLoginVals) == 0 {
		return false
	}
	for hk, lvs := range liveHeader {
		lk := strings.ToLower(hk)
		if !models.IsRequestLoginHeader(lk) || n.header[lk] {
			continue
		}
		for _, lv := range lvs {
			if _, hit := m.exactLoginVals[lk+"\x00"+lv]; hit {
				return true
			}
		}
	}
	return false
}

// effectiveCursorStamp returns a non-zero generation/test stamp for forward
// bucket cursors. Under ExactServing it uses the active test stamp; otherwise
// it uses the kept HTTP StagingGeneration tagged in the high bit so cursors
// automatically reset whenever mocks are restaged.
func effectiveCursorStamp(db integrations.MockMemDb, testStamp uint64) uint64 {
	if testStamp != 0 {
		return testStamp
	}
	if gen, ok := integrations.StagingGenerationOf(db, models.HTTP); ok && integrations.KeptGeneration(gen) {
		return gen | (1 << 63)
	}
	return 0
}

func headerNoiseKey(header map[string]bool) string {
	if len(header) == 0 {
		return ""
	}
	keys := make([]string, 0, len(header))
	for k, v := range header {
		if v {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return strings.Join(keys, "\x00")
}

func sliceHasNoKnownLogins(entries []*models.Mock, pos []int, n strictNoise) bool {
	for _, p := range pos {
		m := entries[p]
		if m == nil || m.Spec.HTTPReq == nil {
			continue
		}
		var nc *util.NoiseChecker
		if len(m.Noise) > 0 {
			nc = util.NewNoiseChecker(m.Noise)
		}
		id, kind, _, present := primaryLoginIdentityFromHeaders(m.Spec.HTTPReq.Header, m.Noise, nc, n)
		if present && kind != authid.KindUnknown && id != "" {
			return false
		}
	}
	return true
}

func (ix *dynamicPoolBucketIndex) isConsumed(m *models.Mock) bool {
	if ix == nil || m == nil {
		return false
	}
	ix.mu.Lock()
	_, ok := ix.consumed[m]
	ix.mu.Unlock()
	return ok
}

func (c *dynamicPoolIndexCache) noteConsumed(mockDb integrations.MockMemDb, ix *dynamicPoolBucketIndex, m *models.Mock, poolLenBefore int) {
	if ix == nil || m == nil {
		return
	}
	afterGen, ok := integrations.StagingGenerationOf(mockDb, models.HTTP)
	if !ok || !integrations.KeptGeneration(afterGen) {
		return
	}
	ix.mu.Lock()
	if ix.consumed == nil {
		ix.consumed = make(map[*models.Mock]struct{}, 16)
	}
	ix.consumed[m] = struct{}{}
	ix.lastGen = afterGen
	if poolLenBefore > 0 {
		ix.lastCount = poolLenBefore - 1
	}
	ix.mu.Unlock()
}

func (c *dynamicPoolIndexCache) get(mockDb integrations.MockMemDb, pool []*models.Mock, n strictNoise) *dynamicPoolBucketIndex {
	if len(pool) <= 16 {
		return nil
	}
	base, ok := cacheKeyBase(mockDb)
	if !ok {
		return nil
	}
	gen, genOK := integrations.StagingGenerationOf(mockDb, models.HTTP)
	if !genOK || !integrations.KeptGeneration(gen) {
		return nil
	}
	exactServing := integrations.ExactServing(mockDb)
	var sharedGen integrations.SharedGen
	hasSharedGen := false
	if sr, okSR := mockDb.(integrations.SharedReads); okSR {
		sharedGen, hasSharedGen = sr.SharedGeneration(models.HTTP)
	}
	urlKey := urlNoiseKey(n.url)
	firstM := pool[0]
	lastM := pool[len(pool)-1]

	c.mu.Lock()
	ix := c.byDB[base]
	c.mu.Unlock()

	if ix != nil {
		ix.mu.Lock()
		same := false
		sameScope := mockDb == base || ix.ownerDB == mockDb
		if ix.urlKey == urlKey && sameScope {
			if ix.gen == gen && ix.totalCount == len(pool) && ix.firstMock == firstM && ix.lastMock == lastM {
				same = true
			} else if exactServing && mockDb == base && ix.gen == gen && ix.hasSharedGen == hasSharedGen && ix.sharedGen == sharedGen &&
				len(pool) <= ix.totalCount {
				_, okFirst := ix.members[firstM]
				_, okLast := ix.members[lastM]
				same = okFirst && okLast
			} else if !exactServing && ix.lastGen == gen && ix.lastCount == len(pool) {
				_, okFirst := ix.members[firstM]
				_, okLast := ix.members[lastM]
				same = okFirst && okLast
			}
		}
		ix.mu.Unlock()
		if same {
			return ix
		}
	}

	built := buildDynamicPoolBucketIndex(gen, urlKey, pool, n)
	built.ownerDB = mockDb
	built.sharedGen = sharedGen
	built.hasSharedGen = hasSharedGen
	built.lastGen = gen
	built.lastCount = len(pool)
	afterGen, afterOK := integrations.StagingGenerationOf(mockDb, models.HTTP)
	if !afterOK || afterGen != gen || !integrations.KeptGeneration(afterGen) {
		return built
	}
	integrations.WhenRestaged(base, c, func() { c.release(base) })
	c.mu.Lock()
	if c.byDB == nil {
		c.byDB = make(map[integrations.MockMemDb]*dynamicPoolBucketIndex)
	}
	c.byDB[base] = built
	c.mu.Unlock()
	if again, ok := integrations.StagingGenerationOf(mockDb, models.HTTP); !ok || again != gen {
		c.release(base)
	}
	return built
}

func buildDynamicPoolBucketIndex(gen uint64, urlKey string, pool []*models.Mock, n strictNoise) *dynamicPoolBucketIndex {
	ix := &dynamicPoolBucketIndex{
		gen:              gen,
		urlKey:           urlKey,
		firstMock:        pool[0],
		lastMock:         pool[len(pool)-1],
		totalCount:       len(pool),
		byMethodPath:     make(map[string][]*models.Mock),
		byMethodSegCount: make(map[string][]*models.Mock),
		byMethodWild:     make(map[string][]*models.Mock),
		nextUnserved:     make(map[string]int),
		exactPrints:      make(map[string]*exactPrintBucket),
		uniformPlain:     make(map[string]bool),
		uniformSorted:    make(map[string][]*models.Mock),
		noKnownLogins:    make(map[string]bool),
		exactLoginVals:   make(map[string]map[string]struct{}),
		noOwned:          make(map[string]bool),
	}
	seen := make(map[*models.Mock]struct{}, len(pool))
	for _, m := range pool {
		if m == nil || m.Spec.HTTPReq == nil {
			continue
		}
		if _, dup := seen[m]; dup {
			continue
		}
		seen[m] = struct{}{}
		if !ix.hasPIIMasked && mockMadeWithPIIMasking(m) {
			ix.hasPIIMasked = true
		}
		r := m.Spec.HTTPReq
		if !ix.hasArrayBody && !r.BodyUndecoded && strings.ContainsRune(r.Body, '[') {
			ix.hasArrayBody = true
		}
		if !ix.hasBinaryBody {
			ct := headerValue(r.Header, "Content-Type")
			mt := mediaTypeKey(ct)
			if isMultipartMediaType(mt) || isBinaryBody(mt, recordedBody(r)) {
				ix.hasBinaryBody = true
			}
		}
		if hasVariables(m) {
			continue
		}
		method := string(r.Method)
		if learnsURL(m) {
			ix.byMethodWild[method] = append(ix.byMethodWild[method], m)
			continue
		}
		recPath, _ := recordedStrictURL(m)
		masked := strings.TrimPrefix(maskURLNoise(recPath, n.url), "/")
		pk := dynExactBucketPathKey(method, masked)
		ix.byMethodPath[pk] = append(ix.byMethodPath[pk], m)
		sk := method + "\x00" + strconv.Itoa(countPathSegments(recPath))
		ix.byMethodSegCount[sk] = append(ix.byMethodSegCount[sk], m)
	}
	ix.members = seen
	return ix
}

func dynExactBucketPathKey(method, maskedPath string) string {
	return method + "\x00" + maskedPath
}

func dynExactBucketKey(method, maskedPath string) string {
	return "dyn:" + dynExactBucketPathKey(method, maskedPath)
}

func countPathSegments(p string) int {
	return strings.Count(p, "/")
}

func (ix *dynamicPoolBucketIndex) exactPathBucket(method, livePath string, n strictNoise) (string, []*models.Mock) {
	if ix == nil {
		return "", nil
	}
	masked := strings.TrimPrefix(maskURLNoise(livePath, n.url), "/")
	pk := dynExactBucketPathKey(method, masked)
	return pk, ix.byMethodPath[pk]
}

func (ix *dynamicPoolBucketIndex) segCountBucket(method, livePath string) []*models.Mock {
	if ix == nil {
		return nil
	}
	sk := method + "\x00" + strconv.Itoa(countPathSegments(livePath))
	return ix.byMethodSegCount[sk]
}

func (ix *dynamicPoolBucketIndex) wildBucket(method string) []*models.Mock {
	if ix == nil {
		return nil
	}
	return ix.byMethodWild[method]
}

// uniformPlainBucket reports whether every recording in byMethodPath[pk] is an
// identical plain recording with identical consume/lifetime settings, and
// returns an immutable recordedBefore-sorted copy once per StagingGeneration.
func (ix *dynamicPoolBucketIndex) uniformPlainBucket(pk string) ([]*models.Mock, bool) {
	if ix == nil || pk == "" {
		return nil, false
	}
	bucket := ix.byMethodPath[pk]
	if len(bucket) <= 16 {
		return nil, false
	}
	ix.mu.Lock()
	if v, ok := ix.uniformPlain[pk]; ok {
		sorted := ix.uniformSorted[pk]
		ix.mu.Unlock()
		return sorted, v
	}
	ix.mu.Unlock()

	uniform := true
	first := bucket[0]
	if first == nil || first.Spec.HTTPReq == nil || httpMockHasRequestNoise(first) || len(first.Spec.Clocks) > 0 || len(first.Spec.ReqBodyNoise) > 0 ||
		isOpenAtStop(first) || isExpectContinueRefused(first) || first.Spec.Metadata[models.BootEpochMetadataKey] != "" {
		uniform = false
	}
	if uniform {
		for _, m := range bucket[1:] {
			if m == nil || m.Spec.HTTPReq == nil || httpMockHasRequestNoise(m) || len(m.Spec.Clocks) > 0 || len(m.Spec.ReqBodyNoise) > 0 ||
				isOpenAtStop(m) || isExpectContinueRefused(m) || m.Spec.Metadata[models.BootEpochMetadataKey] != "" ||
				m.TestModeInfo.Consume != first.TestModeInfo.Consume || m.TestModeInfo.Lifetime != first.TestModeInfo.Lifetime ||
				!sameRecordedHTTPPlainRequest(first, m) {
				uniform = false
				break
			}
		}
	}
	var sorted []*models.Mock
	if uniform {
		sorted = make([]*models.Mock, len(bucket))
		copy(sorted, bucket)
		sort.SliceStable(sorted, func(i, j int) bool { return recordedBefore(sorted[i], sorted[j]) })
	}
	ix.mu.Lock()
	if uniform {
		ix.uniformSorted[pk] = sorted
	}
	ix.uniformPlain[pk] = uniform
	ix.mu.Unlock()
	return sorted, uniform
}

func (ix *dynamicPoolBucketIndex) bucketHasNoKnownLogins(pk string, n strictNoise) bool {
	if ix == nil || pk == "" {
		return false
	}
	cacheKey := pk + "\x00" + headerNoiseKey(n.header)
	ix.mu.Lock()
	if v, ok := ix.noKnownLogins[cacheKey]; ok {
		ix.mu.Unlock()
		return v
	}
	ix.mu.Unlock()

	bucket := ix.byMethodPath[pk]
	noKnown := true
	for _, m := range bucket {
		if m == nil || m.Spec.HTTPReq == nil {
			continue
		}
		var nc *util.NoiseChecker
		if len(m.Noise) > 0 {
			nc = util.NewNoiseChecker(m.Noise)
		}
		id, kind, _, present := primaryLoginIdentityFromHeaders(m.Spec.HTTPReq.Header, m.Noise, nc, n)
		if present && kind != authid.KindUnknown && id != "" {
			noKnown = false
			break
		}
	}
	ix.mu.Lock()
	ix.noKnownLogins[cacheKey] = noKnown
	ix.mu.Unlock()
	return noKnown
}

// isRecordedHeaderKeyNoised reports whether mockNoise explicitly lists
// "header.<lk>" (case-insensitively) as a noised header key.
func isRecordedHeaderKeyNoised(mockNoise []string, lk string) bool {
	if len(mockNoise) == 0 || lk == "" {
		return false
	}
	target := "header." + lk
	for _, mn := range mockNoise {
		if strings.EqualFold(strings.TrimSpace(mn), target) {
			return true
		}
	}
	return false
}

// bucketHasExactLoginValue reports whether any recording in byMethodPath[pk]
// carries an exact byte-equal login header value matching liveHeader, OR the
// bucket holds more than one distinct recorded login header value (in which
// case HeaderPreferencePairs must rank candidates rather than early-stopping).
func (ix *dynamicPoolBucketIndex) bucketHasExactLoginValue(pk string, liveHeader http.Header, n strictNoise) bool {
	if ix == nil || pk == "" {
		return true
	}
	ix.mu.Lock()
	vals, ok := ix.exactLoginVals[pk]
	ix.mu.Unlock()
	if !ok {
		vals = make(map[string]struct{})
		for _, m := range ix.byMethodPath[pk] {
			if m == nil || m.Spec.HTTPReq == nil {
				continue
			}
			for hk, rv := range m.Spec.HTTPReq.Header {
				lk := strings.ToLower(hk)
				if !models.IsRequestLoginHeader(lk) {
					continue
				}
				if isRecordedHeaderKeyNoised(m.Noise, lk) || isRecordedHeaderMasked(m, rv) {
					continue
				}
				vals[lk+"\x00"+rv] = struct{}{}
			}
		}
		ix.mu.Lock()
		ix.exactLoginVals[pk] = vals
		ix.mu.Unlock()
	}
	if len(vals) == 0 {
		return false
	}
	if len(vals) > 1 {
		return true
	}
	for hk, lvs := range liveHeader {
		lk := strings.ToLower(hk)
		if !models.IsRequestLoginHeader(lk) || n.header[lk] {
			continue
		}
		for _, lv := range lvs {
			if _, hit := vals[lk+"\x00"+lv]; hit {
				return true
			}
		}
	}
	return false
}

// windowSigOpen reports whether a WindowPacer WindowChanged channel is non-nil
// and still open (no SetCurrentTestWindow / SetMocksWithWindow has closed it).
func windowSigOpen(ch <-chan struct{}) bool {
	if ch == nil {
		return false
	}
	select {
	case <-ch:
		return false
	default:
		return true
	}
}

// liveWindowSig returns the active WindowPacer WindowChanged channel for db
// when it is implemented and still open.
func liveWindowSig(db integrations.MockMemDb) (<-chan struct{}, bool) {
	if db == nil {
		return nil, false
	}
	wp, ok := db.(integrations.WindowPacer)
	if !ok {
		return nil, false
	}
	ch := wp.WindowChanged()
	if !windowSigOpen(ch) {
		return nil, false
	}
	return ch, true
}

func baseStoreOf(ctx context.Context, db integrations.MockMemDb) integrations.MockMemDb {
	if ctx != nil {
		if raw := ctx.Value(storeBaseKey{}); raw != nil {
			if bs, ok := raw.(integrations.MockMemDb); ok && bs != nil {
				return bs
			}
		}
	}
	return db
}

// bucketHasNoOwned reports whether every recording in byMethodPath[pk] is NOT
// owned by the open test (own(m) == false for all m). Only cached when
// !ExactServing and the store exposes a live WindowChanged channel, clearing
// immediately whenever SetCurrentTestWindow closes the channel.
func (ix *dynamicPoolBucketIndex) bucketHasNoOwned(pk string, own func(*models.Mock) bool, db integrations.MockMemDb) bool {
	if ix == nil || pk == "" || own == nil {
		return false
	}
	winSig, canCache := liveWindowSig(db)
	if integrations.ExactServing(db) {
		canCache = false
	}
	if canCache {
		ix.mu.Lock()
		if ix.noOwnedWinSig == winSig && windowSigOpen(ix.noOwnedWinSig) {
			if v, ok := ix.noOwned[pk]; ok {
				ix.mu.Unlock()
				return v
			}
		} else {
			clear(ix.noOwned)
			ix.noOwnedWinSig = winSig
		}
		ix.mu.Unlock()
	}
	noneOwned := true
	for _, m := range ix.byMethodPath[pk] {
		if m != nil && own(m) {
			noneOwned = false
			break
		}
	}
	if canCache && windowSigOpen(winSig) {
		ix.mu.Lock()
		if ix.noOwnedWinSig == winSig {
			ix.noOwned[pk] = noneOwned
		}
		ix.mu.Unlock()
	}
	return noneOwned
}

// singleFitNoDynamicHeaderRankWorkAllowRenewedLogin reports whether every
// non-meaning header other than single-valued login headers matches byte-for-
// byte between live and m, allowing early-stop for a renewed same-user token
// when m already passed loginSameKnown and no other recorded login value in
// the bucket can beat or pair differently with live.
func singleFitNoDynamicHeaderRankWorkAllowRenewedLogin(live map[string][]string, m *models.Mock, n strictNoise) bool {
	if m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	rec := m.Spec.HTTPReq.Header
	for hk, rv := range rec {
		lk := strings.ToLower(hk)
		if lk == "host" || lk == "content-length" || strings.HasPrefix(lk, "keploy") || n.header[lk] || models.IsRequestMeaningHeader(lk) || isNonRankingHeader(lk) {
			continue
		}
		lvs := live[hk]
		if len(lvs) == 0 {
			for lhk, vs := range live {
				if strings.EqualFold(lhk, hk) {
					lvs = vs
					break
				}
			}
		}
		if len(lvs) == 1 && lvs[0] == rv {
			continue
		}
		if models.IsRequestLoginHeader(lk) && len(lvs) == 1 {
			continue
		}
		return false
	}
	for hk := range live {
		lk := strings.ToLower(hk)
		if lk == "host" || lk == "content-length" || strings.HasPrefix(lk, "keploy") || n.header[lk] || models.IsRequestMeaningHeader(lk) || isNonRankingHeader(lk) {
			continue
		}
		if !outsideHasHeaderKeyCI(rec, lk) {
			return false
		}
	}
	return true
}

// singleFitNoDynamicHeaderRankWorkForMock reports whether every non-meaning
// header (including login headers) is byte-equal between live and m, or for a
// secret-masked recording, only redacted login headers differ.
func singleFitNoDynamicHeaderRankWorkForMock(live map[string][]string, m *models.Mock, n strictNoise) bool {
	if m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	rec := m.Spec.HTTPReq.Header
	if singleFitNoDynamicHeaderRankWork(live, rec, n) {
		return true
	}
	var nc *util.NoiseChecker
	if len(m.Noise) > 0 {
		nc = util.NewNoiseChecker(m.Noise)
	}
	for hk, rv := range rec {
		lk := strings.ToLower(hk)
		if lk == "host" || lk == "content-length" || strings.HasPrefix(lk, "keploy") || n.header[lk] || models.IsRequestMeaningHeader(lk) || isNonRankingHeader(lk) {
			continue
		}
		lvs := live[hk]
		if len(lvs) == 0 {
			for lhk, vs := range live {
				if strings.EqualFold(lhk, hk) {
					lvs = vs
					break
				}
			}
		}
		if len(lvs) == 1 && lvs[0] == rv {
			continue
		}
		if models.IsRequestLoginHeader(lk) && len(lvs) == 1 && (authid.IsMasked(rv) || (nc != nil && (nc.IsNoisy(rv) || nc.IsNoisyWithin(rv)))) {
			continue
		}
		return false
	}
	for hk := range live {
		lk := strings.ToLower(hk)
		if lk == "host" || lk == "content-length" || strings.HasPrefix(lk, "keploy") || n.header[lk] || models.IsRequestMeaningHeader(lk) || isNonRankingHeader(lk) {
			continue
		}
		if _, exact := rec[hk]; exact {
			continue
		}
		if !outsideHasHeaderKeyCI(rec, lk) {
			return false
		}
	}
	return true
}

func (ix *dynamicPoolBucketIndex) getCursor(stamp uint64, bucketKey string) int {
	if ix == nil || bucketKey == "" || stamp == 0 {
		return 0
	}
	ix.mu.Lock()
	defer ix.mu.Unlock()
	if ix.cursorStamp != stamp {
		ix.cursorStamp = stamp
		clear(ix.nextUnserved)
		return 0
	}
	return ix.nextUnserved[bucketKey]
}

func (ix *dynamicPoolBucketIndex) advanceCursor(stamp uint64, bucketKey string, next int) {
	if ix == nil || bucketKey == "" || next <= 0 || stamp == 0 {
		return
	}
	ix.mu.Lock()
	defer ix.mu.Unlock()
	if ix.cursorStamp != stamp {
		ix.cursorStamp = stamp
		clear(ix.nextUnserved)
	}
	if next > ix.nextUnserved[bucketKey] {
		ix.nextUnserved[bucketKey] = next
	}
}

// buildUserBodyNoiseMask builds a streaming body-noise mask for user body noise
// ONLY when every configured key is a plain top-level body key without regex
// patterns. Because NoiseLookup matches bare keys case-insensitively at any
// nesting depth, callers MUST ALSO verify jsonBodyFlatExactKeys before pruning
// with this mask so nested or mixed-case noisy fields are never falsely pruned.
func buildUserBodyNoiseMask(n strictNoise) (mask *bodyNoiseMask, maskKey string, bareKeys []string, ok bool) {
	if n.body.Empty() {
		return nil, "", nil, true
	}
	if len(n.userBodyNoiseRaw) == 0 {
		return nil, "", nil, false
	}
	prefixed := make(map[string][]string, len(n.userBodyNoiseRaw))
	for k, pats := range n.userBodyNoiseRaw {
		if len(pats) > 0 {
			return nil, "", nil, false
		}
		if k == "body" {
			return nil, "", nil, false
		}
		if strings.HasPrefix(k, "body.") {
			rest := strings.TrimPrefix(k, "body.")
			if rest == "" || strings.ContainsAny(rest, ".[]") {
				return nil, "", nil, false
			}
			prefixed[k] = nil
			bareKeys = append(bareKeys, rest)
		} else {
			if strings.ContainsAny(k, ".[]") {
				return nil, "", nil, false
			}
			prefixed["body."+k] = nil
			bareKeys = append(bareKeys, k)
		}
	}
	m, valid := parseBodyNoiseMask(prefixed, false, nil)
	if !valid || m == nil {
		return nil, "", nil, false
	}
	return m, m.key, bareKeys, true
}

// jsonBodyFlatExactKeys reports whether body is a flat top-level JSON object
// (no nested objects or arrays) where every key that matches any entry of
// bareKeys case-insensitively matches it with exact casing. When true,
// streamBodyPrintMasked with top-level "body.<k>" masks the exact same fields
// as NoiseLookup.
func jsonBodyFlatExactKeys(body []byte, bareKeys []string) bool {
	if len(body) == 0 {
		return false
	}
	doc, ok := decodeJSONDoc(body)
	if !ok {
		return false
	}
	obj, ok := doc.(map[string]interface{})
	if !ok {
		return false
	}
	for k, v := range obj {
		switch v.(type) {
		case map[string]interface{}, []interface{}:
			return false
		}
		for _, nk := range bareKeys {
			if strings.EqualFold(k, nk) && k != nk {
				return false
			}
		}
	}
	return true
}

// exactPrintCandidates returns the O(1) candidate slice for exact-fit matching
// on (method, livePath, liveBody), lazily building the bucket's body-print
// index once per staging generation while preserving original bucket order.
func (ix *dynamicPoolBucketIndex) exactPrintCandidates(input *req, method, livePath string, liveBody []byte, n strictNoise, db integrations.MockMemDb) ([]*models.Mock, bool) {
	if ix == nil || len(liveBody) == 0 || integrations.DeclaresSources(db) || testDisableLargeBodyFastPaths.Load() {
		return nil, false
	}
	userMask, maskKey, bareKeys, maskOK := buildUserBodyNoiseMask(n)
	if !maskOK {
		return nil, false
	}
	if userMask != nil && !jsonBodyFlatExactKeys(liveBody, bareKeys) {
		return nil, false
	}
	var (
		liveSum uint64
		liveOK  bool
	)
	if userMask == nil {
		if input != nil {
			liveSum, liveOK = input.cachedPlainBodyPrint()
		} else {
			liveSum, liveOK = bodyPrint(liveBody, nil)
		}
	} else {
		if input != nil {
			liveSum, liveOK = input.cachedMaskedBodyPrint(userMask)
		} else {
			liveSum, liveOK = streamBodyPrintMasked(liveBody, userMask)
		}
	}
	if !liveOK {
		return nil, false
	}
	pk, bucket := ix.exactPathBucket(method, livePath, n)
	wild := ix.wildBucket(method)
	if len(wild) > 0 {
		// Wildcard-path recordings (e.g. url.path.*) can interleave with
		// exact-path recordings in pool order; fall back to the pool scan so
		// exact pool/tier order is never scrambled.
		return nil, false
	}
	if len(bucket) == 0 {
		return nil, true
	}
	cacheKey := pk + "\x00" + maskKey
	ix.mu.Lock()
	epb := ix.exactPrints[cacheKey]
	if epb == nil {
		epb = &exactPrintBucket{
			bySum: make(map[uint64][]indexedPrintEntry, len(bucket)),
		}
		const maxMockMaskGroups = 8
		for order, m := range bucket {
			if userMask == nil {
				if sum, ok := recordedPlainPrint(m); ok {
					epb.bySum[sum] = append(epb.bySum[sum], indexedPrintEntry{order: order, mock: m})
					continue
				}
				if mMask, mSum, mOK := recordedStrictMaskedPrint(m); mOK {
					if mMask == nil {
						epb.bySum[mSum] = append(epb.bySum[mSum], indexedPrintEntry{order: order, mock: m})
						continue
					}
					var grp *mockReqNoisePrintGroup
					for _, g := range epb.mockMasks {
						if g.mask.key == mMask.key {
							grp = g
							break
						}
					}
					if grp == nil && len(epb.mockMasks) < maxMockMaskGroups {
						grp = &mockReqNoisePrintGroup{
							mask:  mMask,
							bySum: make(map[uint64][]indexedPrintEntry, 16),
						}
						epb.mockMasks = append(epb.mockMasks, grp)
					}
					if grp != nil {
						grp.bySum[mSum] = append(grp.bySum[mSum], indexedPrintEntry{order: order, mock: m})
						continue
					}
				}
			} else {
				if sum, ok := recordedMaskedPrint(m, userMask, maskKey, bareKeys); ok {
					epb.bySum[sum] = append(epb.bySum[sum], indexedPrintEntry{order: order, mock: m})
					continue
				}
			}
			epb.unprinted = append(epb.unprinted, indexedPrintEntry{order: order, mock: m})
		}
		baseOrder := len(bucket)
		for i, m := range wild {
			epb.unprinted = append(epb.unprinted, indexedPrintEntry{order: baseOrder + i, mock: m})
		}
		ix.exactPrints[cacheKey] = epb
	}
	ix.mu.Unlock()

	mockSpent := mockSpentOf(db)
	keepCand := func(m *models.Mock) bool {
		return m != nil && !ix.isConsumed(m) && !mockSpent(m.Name)
	}

	hits := epb.bySum[liveSum]
	if len(epb.mockMasks) > 0 {
		var combined []indexedPrintEntry
		if len(hits) > 0 {
			combined = append(combined, hits...)
		}
		for _, g := range epb.mockMasks {
			var (
				mSum uint64
				mOK  bool
			)
			if input != nil {
				mSum, mOK = input.cachedMaskedBodyPrint(g.mask)
			} else {
				mSum, mOK = streamBodyPrintMasked(liveBody, g.mask)
			}
			if !mOK {
				return nil, false
			}
			if gh := g.bySum[mSum]; len(gh) > 0 {
				if len(combined) == 0 && len(epb.mockMasks) == 1 && len(epb.unprinted) == 0 {
					out := make([]*models.Mock, 0, len(gh))
					for _, e := range gh {
						if keepCand(e.mock) {
							out = append(out, e.mock)
						}
					}
					return out, true
				}
				combined = append(combined, gh...)
			}
		}
		if len(epb.unprinted) > 0 {
			combined = append(combined, epb.unprinted...)
		}
		if len(combined) > 1 {
			sort.Slice(combined, func(a, b int) bool { return combined[a].order < combined[b].order })
		}
		out := make([]*models.Mock, 0, len(combined))
		for _, e := range combined {
			if keepCand(e.mock) {
				out = append(out, e.mock)
			}
		}
		return out, true
	}
	if len(epb.unprinted) == 0 {
		out := make([]*models.Mock, 0, len(hits))
		for _, e := range hits {
			if keepCand(e.mock) {
				out = append(out, e.mock)
			}
		}
		return out, true
	}
	if len(hits) == 0 {
		out := make([]*models.Mock, 0, len(epb.unprinted))
		for _, e := range epb.unprinted {
			if keepCand(e.mock) {
				out = append(out, e.mock)
			}
		}
		return out, true
	}
	// Merge hits and unprinted in ascending original bucket order so recorded
	// order is never scrambled.
	out := make([]*models.Mock, 0, len(hits)+len(epb.unprinted))
	i, j := 0, 0
	for i < len(hits) && j < len(epb.unprinted) {
		if hits[i].order <= epb.unprinted[j].order {
			if keepCand(hits[i].mock) {
				out = append(out, hits[i].mock)
			}
			i++
		} else {
			if keepCand(epb.unprinted[j].mock) {
				out = append(out, epb.unprinted[j].mock)
			}
			j++
		}
	}
	for ; i < len(hits); i++ {
		if keepCand(hits[i].mock) {
			out = append(out, hits[i].mock)
		}
	}
	for ; j < len(epb.unprinted); j++ {
		if keepCand(epb.unprinted[j].mock) {
			out = append(out, epb.unprinted[j].mock)
		}
	}
	return out, true
}

// noticeRouteKey returns a stable "METHOD /path" suffix for per-route notice
// deduplication so notices on different endpoints never suppress one another
// while repeated calls to the same route emit at most one notice per set.
func noticeRouteKey(input *req, served *models.Mock) string {
	method := ""
	path := ""
	if input != nil {
		method = input.method
		if input.url != nil {
			path = input.url.Path
		}
	}
	if served != nil && served.Spec.HTTPReq != nil {
		if method == "" {
			method = string(served.Spec.HTTPReq.Method)
		}
		recPath, _ := recordedStrictURL(served)
		if path != "" && recPath != "" && path != recPath {
			rSegs := strings.Split(recPath, "/")
			lSegs := strings.Split(path, "/")
			if len(rSegs) == len(lSegs) {
				for i := range lSegs {
					if rSegs[i] != lSegs[i] {
						lSegs[i] = "*"
					}
				}
				path = strings.Join(lSegs, "/")
			}
		} else if path == "" {
			path = recPath
		}
	}
	if method == "" && path == "" {
		return "unknown"
	}
	return method + " " + path
}

type loginOrderClass uint8

const (
	loginSameKnown  loginOrderClass = 0
	loginUnknown    loginOrderClass = 1
	loginOtherKnown loginOrderClass = 2
)

// safeLoginLabel produces a human-readable, secret-free identifier for a login
// header value (never containing raw tokens or passwords).
func safeLoginLabel(raw string, noise *util.NoiseChecker) (id string, kind authid.Kind, label string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", authid.KindUnknown, "none"
	}
	id, kind = authid.IdentityRecorded(trimmed, noise)
	if kind == authid.KindUnknown {
		if authid.IsMasked(trimmed) || (noise != nil && (noise.IsNoisy(trimmed) || noise.IsNoisyWithin(trimmed))) {
			return "", authid.KindUnknown, "unknown"
		}
		sum := sha256.Sum256([]byte(trimmed))
		short := hex.EncodeToString(sum[:4])
		return "opaque:" + hex.EncodeToString(sum[:16]), authid.KindOpaque, "token:" + short
	}
	short := id
	if len(short) > 12 {
		short = short[:12]
	}
	return id, kind, string(kind) + ":" + short
}

func primaryLoginIdentityFromHeaders(hdr map[string]string, mockNoise []string, noise *util.NoiseChecker, n strictNoise) (id string, kind authid.Kind, label string, present bool) {
	if len(hdr) == 0 {
		return "", authid.KindUnknown, "none", false
	}
	for _, hk := range sortedStringKeys(hdr) {
		lk := strings.ToLower(hk)
		if !models.IsRequestLoginHeader(lk) || n.header[lk] {
			continue
		}
		v := strings.TrimSpace(hdr[hk])
		if v == "" {
			continue
		}
		for _, mn := range mockNoise {
			if strings.EqualFold(mn, "header."+lk) {
				return "", authid.KindUnknown, "unknown", true
			}
		}
		id, kind, label = safeLoginLabel(v, noise)
		return id, kind, label, true
	}
	return "", authid.KindUnknown, "none", false
}

func primaryLiveLoginIdentity(hdr http.Header, n strictNoise) (id string, kind authid.Kind, label string, present bool) {
	if len(hdr) == 0 {
		return "", authid.KindUnknown, "none", false
	}
	for _, hk := range sortedHeaderKeys(hdr) {
		lk := strings.ToLower(hk)
		if !models.IsRequestLoginHeader(lk) || n.header[lk] {
			continue
		}
		vs := hdr[hk]
		if len(vs) == 0 {
			continue
		}
		v := strings.TrimSpace(vs[0])
		if v == "" {
			continue
		}
		id, kind, label = safeLoginLabel(v, nil)
		return id, kind, label, true
	}
	return "", authid.KindUnknown, "none", false
}

// classifyLoginForMock classifies m's recorded login relative to live input:
//   - loginSameKnown: same known login identity (or neither side carries a login)
//   - loginUnknown: recorded or live login is masked/missing/Unknown
//   - loginOtherKnown: both sides carry distinct known login identities
func classifyLoginForMock(input *req, m *models.Mock, n strictNoise) (loginOrderClass, string, string) {
	cls, _, recLbl, liveLbl := classifyLoginDetail(input, m, n)
	return cls, recLbl, liveLbl
}

// classifyLoginDetail also reports maskedUnknown=true when a login header was
// present on the recording (or live call) and masked/unreadable (as distinct
// from an unauthenticated recording that carries no login header at all).
func classifyLoginDetail(input *req, m *models.Mock, n strictNoise) (cls loginOrderClass, maskedUnknown bool, recLabel, liveLabel string) {
	if input == nil || m == nil || m.Spec.HTTPReq == nil {
		return loginSameKnown, false, "", ""
	}
	var nc *util.NoiseChecker
	if len(m.Noise) > 0 {
		nc = util.NewNoiseChecker(m.Noise)
	}
	recID, recKind, recLbl, recPresent := primaryLoginIdentityFromHeaders(m.Spec.HTTPReq.Header, m.Noise, nc, n)
	liveID, liveKind, liveLbl, livePresent := primaryLiveLoginIdentity(input.header, n)
	if !recPresent && !livePresent {
		return loginSameKnown, false, "", ""
	}
	if !recPresent || !livePresent {
		return loginUnknown, false, recLbl, liveLbl
	}
	if recKind == authid.KindUnknown || liveKind == authid.KindUnknown {
		return loginUnknown, true, recLbl, liveLbl
	}
	if recID == liveID {
		return loginSameKnown, false, recLbl, liveLbl
	}
	return loginOtherKnown, false, recLbl, liveLbl
}

// hasMultipleKnownLogins reports whether fits contains at least two distinct
// known login identities (so login ordering applies; with at most one known
// login, masked Unknown recordings keep their recorded order).
func hasMultipleKnownLogins(fits []*models.Mock, n strictNoise) bool {
	if len(fits) <= 1 {
		return false
	}
	firstKnown := ""
	for _, m := range fits {
		if m == nil || m.Spec.HTTPReq == nil {
			continue
		}
		var nc *util.NoiseChecker
		if len(m.Noise) > 0 {
			nc = util.NewNoiseChecker(m.Noise)
		}
		id, kind, _, present := primaryLoginIdentityFromHeaders(m.Spec.HTTPReq.Header, m.Noise, nc, n)
		if !present || kind == authid.KindUnknown || id == "" {
			continue
		}
		if firstKnown == "" {
			firstKnown = id
		} else if id != firstKnown {
			return true
		}
	}
	return false
}

// rankFitsWithLoginPolicy applies the shared destination-first and login-tier
// ranking rules:
//   - Same host ALWAYS comes first (before any login tier), everywhere.
//   - Within each host group: when two distinct known logins are involved,
//     order is sameKnown -> Unknown -> otherKnown; when at most one known login
//     and a masked/Unknown login exist, recorded order is preserved.
//   - Only the highest-priority non-empty tier receives mockDb for
//     HeaderPreferencePairs binding so lower unserved tiers never pollute pairs.
func (h *HTTP) rankFitsWithLoginPolicy(input *req, live destination, fits []*models.Mock, own func(*models.Mock) bool, mockDb integrations.MockMemDb, n strictNoise) ([]*models.Mock, func(), func(*models.Mock)) {
	if len(fits) <= 1 {
		return h.rankHeaderFits(input, live, fits, own, mockDb, n)
	}
	var sameHost, otherHost []*models.Mock
	for _, m := range fits {
		if sameDestination(live, recordedDestination(m)) {
			sameHost = append(sameHost, m)
		} else {
			otherHost = append(otherHost, m)
		}
	}
	if len(sameHost) == 0 || len(otherHost) == 0 {
		return h.rankSingleHostFitsWithLoginPolicy(input, live, fits, own, mockDb, n, true)
	}
	rankedSame, rbSame, emitSame := h.rankSingleHostFitsWithLoginPolicy(input, live, sameHost, own, mockDb, n, true)
	// Never mutate HeaderPreferencePairs for the lower-priority otherHost group.
	rankedOther, _, emitOther := h.rankSingleHostFitsWithLoginPolicy(input, live, otherHost, own, nil, n, false)
	out := make([]*models.Mock, 0, len(fits))
	out = append(out, rankedSame...)
	out = append(out, rankedOther...)
	emit := emitSame
	if emit == nil {
		emit = emitOther
	}
	if emit == nil && mockDb != nil {
		pairs := h.headerPreferencePairsFor(mockDb)
		liveH := buildLiveHeaderLower(input.header)
		emit = func(served *models.Mock) {
			h.emitChangedHeadersOnce(pairs, input, live, liveH, served, n)
		}
	}
	return out, rbSame, emit
}

func (h *HTTP) rankSingleHostFitsWithLoginPolicy(input *req, live destination, fits []*models.Mock, own func(*models.Mock) bool, mockDb integrations.MockMemDb, n strictNoise, allowPairBind bool) ([]*models.Mock, func(), func(*models.Mock)) {
	if len(fits) <= 1 {
		dbForRank := mockDb
		if !allowPairBind {
			dbForRank = nil
		}
		return h.rankHeaderFits(input, live, fits, own, dbForRank, n)
	}
	if personFits, matched := h.filterMocksByRequestPerson(input, fits); matched && len(personFits) > 0 {
		fits = personFits
		if len(fits) == 1 {
			dbForRank := mockDb
			if !allowPairBind {
				dbForRank = nil
			}
			return h.rankHeaderFits(input, live, fits, own, dbForRank, n)
		}
	}
	multiKnown := hasMultipleKnownLogins(fits, n)
	var sameKnown, unknown, otherKnown []*models.Mock
	var hasMaskedUnknown bool
	for _, m := range fits {
		cls, maskedUnk, _, _ := classifyLoginDetail(input, m, n)
		switch cls {
		case loginSameKnown:
			sameKnown = append(sameKnown, m)
		case loginUnknown:
			unknown = append(unknown, m)
			if maskedUnk {
				hasMaskedUnknown = true
			}
		case loginOtherKnown:
			otherKnown = append(otherKnown, m)
		}
	}
	if multiKnown || (len(otherKnown) > 0 && (len(sameKnown) > 0 || len(unknown) > 0)) {
		nonEmpty := 0
		if len(sameKnown) > 0 {
			nonEmpty++
		}
		if len(unknown) > 0 {
			nonEmpty++
		}
		if len(otherKnown) > 0 {
			nonEmpty++
		}
		if nonEmpty > 1 {
			var firstRB func()
			var emitNotice func(*models.Mock)
			out := make([]*models.Mock, 0, len(fits))
			firstTier := true
			for _, tier := range [][]*models.Mock{sameKnown, unknown, otherKnown} {
				if len(tier) == 0 {
					continue
				}
				tierDB := integrations.MockMemDb(nil)
				if firstTier && allowPairBind {
					tierDB = mockDb
				}
				rankedTier, rb, emit := h.rankHeaderFits(input, live, tier, own, tierDB, n)
				if firstTier {
					firstRB = rb
					firstTier = false
				}
				if emitNotice == nil && emit != nil {
					emitNotice = emit
				}
				out = append(out, rankedTier...)
			}
			if emitNotice == nil && mockDb != nil {
				pairs := h.headerPreferencePairsFor(mockDb)
				liveH := buildLiveHeaderLower(input.header)
				emitNotice = func(served *models.Mock) {
					h.emitChangedHeadersOnce(pairs, input, live, liveH, served, n)
				}
			}
			return out, firstRB, emitNotice
		}
		dbForRank := mockDb
		if !allowPairBind {
			dbForRank = nil
		}
		return h.rankHeaderFits(input, live, fits, own, dbForRank, n)
	}

	if hasMaskedUnknown && len(sameKnown) > 0 {
		ordered := make([]*models.Mock, len(fits))
		copy(ordered, fits)
		sort.SliceStable(ordered, func(i, j int) bool { return recordedBefore(ordered[i], ordered[j]) })
		var emit func(*models.Mock)
		if mockDb != nil {
			pairs := h.headerPreferencePairsFor(mockDb)
			liveH := buildLiveHeaderLower(input.header)
			emit = func(served *models.Mock) {
				h.emitChangedHeadersOnce(pairs, input, live, liveH, served, n)
			}
		}
		return ordered, nil, emit
	}
	dbForRank := mockDb
	if !allowPairBind {
		dbForRank = nil
	}
	return h.rankHeaderFits(input, live, fits, own, dbForRank, n)
}

func emitCrossLoginNoticeOnce(logger *zap.Logger, pairs *models.HeaderPreferencePairs, input *req, served *models.Mock, recLabel, liveLabel string) {
	if logger == nil || pairs == nil || served == nil || recLabel == "" || liveLabel == "" || recLabel == liveLabel {
		return
	}
	key := "login_fallback:" + noticeRouteKey(input, served) + ":" + recLabel + "->" + liveLabel
	if pairs.EmitNoticeOnce(key) {
		logger.Info("HTTP replay notice: served own recording from another login (reported once per route and login pair)",
			zap.String("mock", served.Name),
			zap.String("route", noticeRouteKey(input, served)),
			zap.String("recorded_login", recLabel),
			zap.String("live_login", liveLabel))
	}
}

// stagedRouteIndex caches all staged HTTP recordings of a store by
// (method, maskedPath) and method-level wildcards once per StagingGeneration
// (stored per store via integrations.Keep and cleared on restage/Close) so
// stagedGroup never rescans 20,000 staged mocks on every stateful call.
type stagedRouteIndex struct {
	gen          uint64
	byMethodPath map[string][]*models.Mock
	byMethodWild map[string][]*models.Mock
}

type stagedRouteSlot struct{ scopeRev uint64 }

type stagedRouteHolder struct {
	mu    sync.Mutex
	byURL map[string]*stagedRouteIndex
}

func (h *stagedRouteHolder) clear() {
	h.mu.Lock()
	clear(h.byURL)
	h.mu.Unlock()
}

func stagedCandidatesForGroup(mockDb integrations.MockMemDb, live []*models.Mock, urlNoise []*regexp.Regexp) ([]*models.Mock, bool) {
	if mockDb == nil || len(live) == 0 || live[0] == nil || live[0].Spec.HTTPReq == nil {
		return nil, false
	}
	if integrations.ExactViewVerify.Load() {
		return nil, false
	}
	base, ok := cacheKeyBase(mockDb)
	if !ok {
		return nil, false
	}
	gen, genOK := integrations.StagingGenerationOf(base, models.HTTP)
	if !genOK || !integrations.KeptGeneration(gen) {
		return nil, false
	}
	for _, m := range live {
		if m == nil || m.Spec.HTTPReq == nil || learnsURL(m) || hasVariables(m) || mockMadeWithPIIMasking(m) || httpMockHasRequestNoise(m) {
			return nil, false
		}
	}
	slot := stagedRouteSlot{scopeRev: httpScopedKeepRev(mockDb)}
	rawHolder, kept := integrations.Keep(base, slot, func() any {
		return &stagedRouteHolder{byURL: make(map[string]*stagedRouteIndex)}
	})
	if !kept {
		return nil, false
	}
	holder := rawHolder.(*stagedRouteHolder)
	uKey := urlNoiseKey(urlNoise)

	holder.mu.Lock()
	ix := holder.byURL[uKey]
	holder.mu.Unlock()

	if ix == nil || ix.gen != gen {
		all := stagedOf(mockDb)
		afterGen, afterOK := integrations.StagingGenerationOf(base, models.HTTP)
		if !afterOK || afterGen != gen || !integrations.KeptGeneration(afterGen) {
			return nil, false
		}
		built := &stagedRouteIndex{
			gen:          gen,
			byMethodPath: make(map[string][]*models.Mock),
			byMethodWild: make(map[string][]*models.Mock),
		}
		for _, m := range all {
			if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
				continue
			}
			method := string(m.Spec.HTTPReq.Method)
			if learnsURL(m) || hasVariables(m) || mockMadeWithPIIMasking(m) || httpMockHasRequestNoise(m) {
				built.byMethodWild[method] = append(built.byMethodWild[method], m)
				continue
			}
			rp, _ := recordedStrictURL(m)
			masked := strings.TrimPrefix(maskURLNoise(rp, urlNoise), "/")
			pk := method + "\x00" + masked
			built.byMethodPath[pk] = append(built.byMethodPath[pk], m)
		}
		for pk, b := range built.byMethodPath {
			if len(b) > 1 {
				sort.SliceStable(b, func(i, j int) bool { return recordedBefore(b[i], b[j]) })
				built.byMethodPath[pk] = b
			}
		}
		integrations.WhenRestaged(base, slot, func() { holder.clear() })
		holder.mu.Lock()
		holder.byURL[uKey] = built
		holder.mu.Unlock()
		if again, ok := integrations.StagingGenerationOf(base, models.HTTP); !ok || again != gen {
			holder.clear()
		}
		ix = built
	}

	method := string(live[0].Spec.HTTPReq.Method)
	rp0, _ := recordedStrictURL(live[0])
	masked0 := strings.TrimPrefix(maskURLNoise(rp0, urlNoise), "/")
	for _, m := range live[1:] {
		if string(m.Spec.HTTPReq.Method) != method {
			return nil, false
		}
		rp, _ := recordedStrictURL(m)
		if strings.TrimPrefix(maskURLNoise(rp, urlNoise), "/") != masked0 {
			return nil, false
		}
	}
	bucket := ix.byMethodPath[method+"\x00"+masked0]
	wild := ix.byMethodWild[method]
	if len(wild) == 0 {
		return bucket, true
	}
	out := make([]*models.Mock, 0, len(bucket)+len(wild))
	out = append(out, bucket...)
	out = append(out, wild...)
	return out, true
}

// strictIndexedDynamicOrBinaryFast answers large homogeneous dynamic or binary
// route buckets directly from the cached strictIndex (or strictOwned under
// ExactServing) without re-reading the full store trees on every call. Door
// order is preserved: exact fits already ran, live repeats, consumed exact
// views, and exact background recordings are checked first, SequenceView walks
// are never bypassed, and any ambiguous or non-matching call falls through to
// the full matchCascade path.
func (h *HTTP) strictIndexedDynamicOrBinaryFast(
	ctx context.Context,
	input *req,
	live destination,
	db integrations.MockMemDb,
	look strictLook,
	sieve strictSieve,
	own func(*models.Mock) bool,
	n strictNoise,
	statefulMocks bool,
	mockSpent func(string) bool,
	spent func(*models.Mock) bool,
) (served *models.Mock, retry bool, err error) {
	if input == nil || input.url == nil || look.ix == nil {
		return nil, false, nil
	}
	// If the request body contains JSON arrays, fall through so
	// strictArrayOrderUniqueFits runs before dynamic matching.
	if bytes.Contains(input.body, []byte{'['}) {
		return nil, false, nil
	}
	key := sieve.method + " " + sieve.masked
	var (
		entries            []*models.Mock
		pos                []int
		useOwned           bool
		getCursorFn        func(uint64, string) int
		advCursorFn        func(uint64, string, int)
		bucketNoKnownLogin func() bool
		getEqualLeafBucket func(context.Context) (*equalLeafBucket, error)
	)
	if look.shared {
		if look.ownedIx == nil || len(look.ownedIx.byURL[sieve.method]) > 0 {
			return nil, false, nil
		}
		pos = look.ownedIx.byKey[key]
		if len(pos) <= 16 {
			return nil, false, nil
		}
		entries = look.ownedAll
		useOwned = true
		getCursorFn = func(_ uint64, k string) int { return look.ownedIx.getFastCursor(k) }
		advCursorFn = func(_ uint64, k string, next int) { look.ownedIx.advanceFastCursor(k, next) }
		bucketNoKnownLogin = func() bool { return look.ownedIx.bucketHasNoKnownLogins(key, look.ownedAll, n) }
		getEqualLeafBucket = func(bCtx context.Context) (*equalLeafBucket, error) {
			return look.ownedIx.equalLeafBucketFor(bCtx, key, look.ownedAll, n)
		}
	} else {
		pos = look.ix.byPath[key]
		if len(pos) <= 16 || len(look.ix.wild[sieve.method]) > 0 {
			return nil, false, nil
		}
		entries = look.ix.entries
		getCursorFn = look.ix.getFastCursor
		advCursorFn = look.ix.advanceFastCursor
		bucketNoKnownLogin = func() bool { return look.ix.bucketHasNoKnownLogins(key, n) }
		getEqualLeafBucket = func(bCtx context.Context) (*equalLeafBucket, error) {
			return look.ix.equalLeafBucketFor(bCtx, key, n)
		}
	}
	// Door (b1): live repeat check in O(1).
	bindingStore, testStamp, _ := dynamicValBindingsFor(db)
	servedTracker := servedInReplayFor(db)
	liveKey, hasLiveKey := liveCallRepeatKey(input, live)
	if _, hit := bindingStore.lookupLiveAnswer(testStamp, liveKey, hasLiveKey); hit {
		return nil, false, nil
	}
	if input.method != http.MethodGet && input.method != http.MethodHead && hasLiveKey && requestHasClockDateOrTime(input) && bindingStore.lookupExactWrite(testStamp, liveKey, hasLiveKey) != nil {
		return nil, false, nil
	}
	// Door (b2): check ConsumedInCallView so an exact repeat (read or write)
	// never steals an unused look-alike or binary recording.
	if h.hasConsumedExactMatch(ctx, input, live, db, sieve, n, nil) {
		return nil, false, nil
	}
	bindings := bindingStore.snapshot(testStamp)
	if bindings.hasAnyBoundLiveToken(input) {
		return nil, false, nil
	}
	// Door (c): exact background check when S12 background is active.
	if !integrations.ExactServing(db) && integrations.S12Background(db) {
		for _, bm := range integrations.Background(db, models.HTTP) {
			if bm == nil || bm.Spec.HTTPReq == nil || hasVariables(bm) {
				continue
			}
			if string(bm.Spec.HTTPReq.Method) != input.method || !sieve.mayBe(bm) {
				continue
			}
			if strictFitsMock(ctx, input, live, bm, n) {
				return nil, false, nil
			}
		}
	}

	liveCT := input.header.Get("Content-Type")
	liveMT := mediaTypeKey(liveCT)
	liveIsMultipart := isMultipartMediaType(liveMT)
	liveIsBinary := isBinaryBody(liveMT, input.body)
	if liveIsMultipart {
		return nil, false, nil
	}

	_, hasSeqView := integrations.SequenceViewOf(db)
	cs, hasCursor := db.(integrations.MockCursor)
	cursorStamp := effectiveCursorStamp(db, testStamp)
	start := 0
	if cursorStamp != 0 || useOwned {
		start = getCursorFn(cursorStamp, key)
		if start > len(pos) {
			start = len(pos)
		}
		if start > 0 && hasCursor && len(pos) > 0 {
			if m0 := entries[pos[0]]; m0 != nil && m0.TestModeInfo.Consume == models.ConsumeCursorSaturate &&
				cs.MockCursorIndex(servedKeyFor(m0, useOwned || own == nil || own(m0)), 2) == 0 {
				start = 0
			}
		}
	}

	if liveIsBinary {
		for idx := start; idx < len(pos); idx++ {
			if (idx-start)&63 == 0 && ctx.Err() != nil {
				return nil, false, ctx.Err()
			}
			m := entries[pos[idx]]
			if m == nil || m.Spec.HTTPReq == nil || hasVariables(m) {
				continue
			}
			if mockSpent(m.Name) || spent(m) || (integrations.S12Background(db) && integrations.InBackground(db, m.Name)) {
				if idx == start {
					start = idx + 1
					if cursorStamp != 0 || useOwned {
						advCursorFn(cursorStamp, key, start)
					}
				}
				continue
			}
			if mockMadeWithPIIMasking(m) || len(m.Spec.ReqBodyNoise) > 0 || httpMockHasRequestNoise(m) {
				return nil, false, nil
			}
			if servedTracker != nil && (input.method == "GET" || input.method == "HEAD") {
				if liveDateSig := liveReadDateSignature(input); liveDateSig != "" {
					if prevSig, ok := servedTracker.servedDateSigOf(m.Name); ok && prevSig != "" && prevSig != liveDateSig {
						return nil, false, nil
					}
				}
			}
			isOwn := useOwned || own == nil || own(m)
			if !isOwn {
				return nil, false, nil
			}
			if skipLaterPauseConcurrentHTTPWrite(db, input, m) {
				continue
			}
			if statefulMocks && m.TestModeInfo.Consume == models.ConsumeCursorSaturate {
				if hasSeqView {
					return nil, false, nil
				}
				if hasCursor && cs.MockCursorIndex(servedKeyFor(m, isOwn), 2) > 0 {
					if idx == start {
						start = idx + 1
						if cursorStamp != 0 || useOwned {
							advCursorFn(cursorStamp, key, start)
						}
					}
					continue
				}
			}
			if !sameDestination(live, recordedDestination(m)) {
				return nil, false, nil
			}
			if cls, _, _ := classifyLoginForMock(input, m, n); cls != loginSameKnown {
				return nil, false, nil
			}
			if !singleFitNoDynamicHeaderRankWorkForMock(input.header, m, n) {
				return nil, false, nil
			}
			if !strictBinaryBodyMatchesMock(ctx, input, live, m, n, false) {
				continue
			}
			if !httpFinalMayServe(ctx, db, input, m, nil) {
				continue
			}
			if h.hasExactCallElsewhereInSet(ctx, input, live, db, n) {
				return nil, false, nil
			}
			claimCtx := ctx
			if !provenswitch.On() && !integrations.ExactServing(db) && (input.method == http.MethodGet || input.method == http.MethodHead) {
				claimCtx = context.WithValue(ctx, keepForRepeatsKey{}, true)
			}
			claimedMock, claimed, claimErr := h.claim(claimCtx, m, db, nil, nil)
			if claimErr != nil {
				return nil, false, claimErr
			}
			if !claimed {
				return nil, true, nil
			}
			if statefulMocks && m.TestModeInfo.Consume == models.ConsumeCursorSaturate && hasCursor {
				cs.AdvanceMockCursor(servedKeyFor(m, isOwn), 0, 2)
			}
			if idx == start && (cursorStamp != 0 || useOwned) {
				advCursorFn(cursorStamp, key, idx+1)
			}
			if claimedMock != nil {
				integrations.RecordUncertainAnswer(db, models.UncertainAnswerNotice{
					Protocol: "http",
					Kind:     integrations.UncertainKindUncomparedPayload,
					MockName: claimedMock.Name,
					Field:    "body",
					Reason:   integrations.UncertainReasonUncomparedPayload,
				})
			}
			if h.Logger != nil {
				if pairs := h.headerPreferencePairsFor(db); pairs != nil {
					shape := noticeRouteKey(input, claimedMock)
					if pairs.EmitNoticeOnce("binary:" + shape) {
						h.Logger.Info("http: binary body differs, not compared",
							zap.String("route", shape),
							zap.String("mock", claimedMock.Name))
					}
				}
			}
			return claimedMock, false, nil
		}
		return nil, false, nil
	}

	baseOpts, _, inboundIdx := httpDynamicValOptions(db)
	if baseOpts.MockReplay {
		return nil, false, nil
	}
	baseOpts.AppZone = httpAppZoneOf(ctx)
	pairsTracker := h.headerPreferencePairsFor(db)
	if (baseOpts.IndexIncomplete || len(baseOpts.SkippedBodies) > 0) && pairsTracker != nil &&
		pairsTracker.EmitNoticeOnce("dynamicval_index_incomplete") && h.Logger != nil {
		h.Logger.Info("HTTP replay notice: dynamic-value origin index incomplete or skipped undecodable bodies (reported once per set)",
			zap.Bool("indexIncomplete", baseOpts.IndexIncomplete),
			zap.Strings("skippedBodies", baseOpts.SkippedBodies))
	}
	livePath := input.url.Path
	liveRawQuery := input.url.RawQuery
	liveQuery := input.url.Query()
	isRead := input.method == http.MethodGet || input.method == http.MethodHead
	ctx = withHTTPWriteColMatcher(ctx, db, look.owned, input.method, livePath, testStamp)

	// claimFastCandidate completes the exact-elsewhere check, claims m,
	// records dynamic bindings/echoes, advances the bucket cursor only after
	// a consumed claim, and emits the once-per-set notice.
	claimFastCandidate := func(m *models.Mock, isOwn bool, cand dynamicMatchCandidate, elb *equalLeafBucket) (*models.Mock, bool, error) {
		var fastDiffs []strictField
		if !cand.anyUnclear || !cand.allUnclearMeasured {
			fastDiffs = strictDiff(ctx, input, live, m, n)
		}
		if integrations.BorrowedByChangedCall(db, m.Name, httpChangedVerdictForR1(fastDiffs, cand, markedFieldChecker{})) {
			return nil, false, nil
		}
		if !cand.anyUnclear || !cand.allUnclearMeasured {
			if !allowHTTPChangedDiffInPhase(ctx, db, input, m, isOwn, fastDiffs, cand, markedFieldChecker{}, false, false, nil) {
				return nil, false, nil
			}
		} else if skipLaterPauseConcurrentHTTPWrite(db, input, m) || (isOutsideCallInGap(db) && !isHTTPDataFreeWrite(input, m)) {
			return nil, false, nil
		} else if !isOwn && !isReadOnlyHTTPInput(input) && isHTTPDataFreeWrite(input, m) && httpWriteDiffDisallowed(ctx, db, input, m, strictDiff(ctx, input, live, m, n), false) {
			return nil, false, nil
		}
		if m.TestModeInfo.Lifetime != models.LifetimePerTest && !integrations.StartupCutoffOf(db).IsZero() {
			return nil, false, nil
		}
		candPin := cand.clockZonePin
		if candPin == nil {
			candPin = baseOpts.ClockZonePin.Clone()
		}
		if outsideToInsideClockMismatchWithPin(ctx, input, m, own, db, n, candPin) {
			return nil, false, nil
		}
		exactMovedNonInbound := cand.exactTZTimeDiffs && !cand.hasClockMismatch && !hasAnyKnownDateOrTimeLiveVal(baseOpts, inboundIdx, cand.liveVals)
		if isRead {
			if (!isOwn || !cand.allTimeDiffs) && !exactMovedNonInbound && h.hasExactCallElsewhereInSet(ctx, input, live, db, n) {
				return nil, false, nil
			}
		} else if cand.anyUnclear && !cand.allUnclearMeasured && (!isOwn || !cand.allTimeDiffs) && !exactMovedNonInbound {
			if h.hasExactCallElsewhereInSet(ctx, input, live, db, n) {
				return nil, false, nil
			}
		}
		if !httpFinalMayServe(ctx, db, input, m, nil) {
			return nil, false, nil
		}
		claimCtx := ctx
		if !provenswitch.On() && !integrations.ExactServing(db) && isRead {
			claimCtx = context.WithValue(ctx, keepForRepeatsKey{}, true)
		}
		claimedMock, claimed, claimErr := h.claim(claimCtx, m, db, nil, nil)
		if claimErr != nil {
			return nil, false, claimErr
		}
		if !claimed {
			return nil, true, nil
		}
		baseOpts.ClockZonePin.CommitFrom(candPin)
		if st := servedInReplayFor(db); st != nil {
			st.recordWordClaim(ctx, db, input, m)
		}
		if statefulMocks && m.TestModeInfo.Consume == models.ConsumeCursorSaturate && hasCursor {
			cs.AdvanceMockCursor(servedKeyFor(m, isOwn), 0, 2)
		}
		notConfig := m.Spec.Metadata["type"] != "config"
		ownExactConsumed := integrations.ExactServing(db) && isOwn &&
			m.TestModeInfo.Lifetime == models.LifetimePerTest && notConfig
		consumed := ownExactConsumed ||
			(m.TestModeInfo.Lifetime == models.LifetimePerTest && m.TestModeInfo.Consume != models.ConsumeReuse && notConfig &&
				(integrations.ExactServing(db) || provenswitch.On() || !isRead)) ||
			(statefulMocks && m.TestModeInfo.Consume == models.ConsumeCursorSaturate)
		if consumed && elb != nil {
			elb.noteClaimed(cursorStamp, m)
		}
		if servedTracker != nil {
			servedTracker.recordServedByLookalikeWithDateSig(m.Name, liveReadDateSignature(input))
		}
		if bindingStore != nil && len(cand.pairs) > 0 {
			bindingStore.record(testStamp, cand.pairs)
		}
		echoed := 0
		if len(cand.pairs) > 0 {
			claimedMock, echoed = applyDynamicEchoes(h.Logger, claimedMock, cand.pairs)
		}
		if claimedMock != nil {
			bindingStore.recordLookalikeAnswer(testStamp, m.Name, liveKey, hasLiveKey, m, claimedMock, cand.pairs)
			if isRead {
				bindingStore.recordLiveServedRead(testStamp, input, live, m, claimedMock, cand.pairs, false, integrations.AppClockNow(db, time.Now().UTC()))
			}
			if cand.anyUnclear || cand.loginTokenRenewal {
				kindOverride := ""
				reasonOverride := ""
				if cand.loginTokenRenewal {
					kindOverride = integrations.UncertainKindChangedValue
					reasonOverride = "renewed login token"
				}
				recordHTTPUncertainAnswer(db, claimedMock.Name, cand, kindOverride, reasonOverride)
			}
			recordHTTPMarkedBodyFieldDiffs(db, input, claimedMock, n)
		}
		if h.Logger != nil && pairsTracker != nil && claimedMock != nil {
			route := noticeRouteKey(input, claimedMock)
			if cand.anyUnclear {
				if pairsTracker.EmitNoticeOnce("dynamicval_unclear:" + route) {
					h.Logger.Info("HTTP replay notice: served recording on unclear dynamic request value (reported once per set; values omitted)",
						zap.String("route", route),
						zap.String("mock", claimedMock.Name),
						zap.String("field", cand.unclearField),
						zap.String("reason", cand.unclearReason),
						zap.Strings("fields", cand.fields))
				}
			} else if pairsTracker.EmitNoticeOnce("dynamicval_app_minted:" + route) {
				h.Logger.Info("HTTP replay notice: served recording matching app-minted dynamic request values (reported once per set; values omitted)",
					zap.String("route", route),
					zap.String("mock", claimedMock.Name),
					zap.Strings("fields", cand.fields),
					zap.Int("echoedValues", echoed))
			}
		}
		return claimedMock, false, nil
	}

	const maxEqualLeafJudgeSteps = 64
	now := baseOpts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	elb, elbErr := getEqualLeafBucket(ctx)
	if elbErr != nil {
		return nil, false, elbErr
	}
	if elb == nil {
		return nil, false, nil
	}
	var knownFromInbound func(string) bool
	if inboundIdx != nil || baseOpts.IsKnownDate != nil {
		knownFromInbound = func(v string) bool { return isKnownDateOrTimeForHTTP(v, baseOpts, inboundIdx) }
	}
	liveLeaves := input.equalLeafHashes(n, now, knownFromInbound)
	isFree := func(m *models.Mock) bool {
		if m == nil || m.Spec.HTTPReq == nil || hasVariables(m) {
			return false
		}
		if mockSpent(m.Name) || spent(m) || (integrations.S12Background(db) && integrations.InBackground(db, m.Name)) {
			return false
		}
		if statefulMocks && m.TestModeInfo.Consume == models.ConsumeCursorSaturate && !hasSeqView && hasCursor {
			isOwn := useOwned || own == nil || own(m)
			if cs.MockCursorIndex(servedKeyFor(m, isOwn), 2) > 0 {
				return false
			}
		}
		return true
	}
	if hasGlobalNoiseMarkings(n) || h.hasCallKindNoiseFor(db, input, n) {
		return nil, false, nil
	}
	proposals, maxEqual := elb.propose(ctx, cursorStamp, liveLeaves, isFree, maxEqualLeafJudgeSteps)
	if len(proposals) == 0 {
		return nil, false, nil
	}
	type fastUnclearPick struct {
		m                  *models.Mock
		isOwn              bool
		cand               dynamicMatchCandidate
		nonDateEqualLeaves int
	}
	var bestUnclear *fastUnclearPick
	var routePathChecked, routePathRecorded bool
	hasRoutePathMemo := func() bool {
		if routePathChecked {
			return routePathRecorded
		}
		routePathRecorded = h.hasRoutePathInRecordedSet(input, livePath, db, look.owned)
		routePathChecked = true
		return routePathRecorded
	}
	for pi, prop := range proposals {
		if pi&15 == 0 && ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		m := prop.mock
		if m == nil || m.Spec.HTTPReq == nil || hasVariables(m) {
			continue
		}
		if mockMadeWithPIIMasking(m) || len(m.Spec.ReqBodyNoise) > 0 || httpMockHasRequestNoise(m) {
			return nil, false, nil
		}
		if servedTracker != nil && isRead {
			if liveDateSig := liveReadDateSignature(input); liveDateSig != "" {
				if prevSig, ok := servedTracker.servedDateSigOf(m.Name); ok && prevSig != "" && prevSig != liveDateSig {
					return nil, false, nil
				}
			}
		}
		isOwn := useOwned || own == nil || own(m)
		if !isOwn {
			return nil, false, nil
		}
		if skipLaterPauseConcurrentHTTPWrite(db, input, m) {
			continue
		}
		if statefulMocks && m.TestModeInfo.Consume == models.ConsumeCursorSaturate && hasSeqView {
			return nil, false, nil
		}
		if !sameDestination(live, recordedDestination(m)) {
			return nil, false, nil
		}
		cls, maskedUnk, _, _ := classifyLoginDetail(input, m, n)
		if cls != loginSameKnown {
			if cls != loginUnknown || !maskedUnk {
				return nil, false, nil
			}
			if !bucketNoKnownLogin() {
				return nil, false, nil
			}
		}
		if !singleFitNoDynamicHeaderRankWorkForMock(input.header, m, n) {
			return nil, false, nil
		}
		if m.TestModeInfo.Lifetime != models.LifetimePerTest && !integrations.StartupCutoffOf(db).IsZero() {
			return nil, false, nil
		}
		diffs := strictDiff(ctx, input, live, m, n)
		if len(diffs) == 0 {
			continue
		}
		onlyClockDiffs := true
		for _, f := range diffs {
			if !f.clock {
				onlyClockDiffs = false
				break
			}
		}
		if onlyClockDiffs {
			return nil, false, nil
		}
		candPin := baseOpts.ClockZonePin.Clone()
		opts := baseOpts
		opts.RecordedAt = recordedTimestampOf(m)
		opts.ClockZonePin = candPin
		strictDynamicJudged.Add(1)
		cand, ok := evalCandidateDynamicDiffs(ctx, input, livePath, liveRawQuery, liveQuery, m, n, diffs, opts, bindings)
		if !ok {
			continue
		}
		cand.clockZonePin = candPin
		cand.equalLeaves = prop.nonDateEqualLeaves
		if !cand.hasClockMismatch && requestHasClockDateOrTime(input) &&
			hasEqualNearClockDateAtWrongDistance(input, m, opts.RecordedAt, now, baseOpts, inboundIdx) {
			cand.equalClockDateWrongDist = true
		}
		if cand.hasClockMismatch || cand.equalClockDateWrongDist ||
			(cand.hasTimeDiff && !cand.allTimeDiffsExactTZ) ||
			(!cand.hasNonDateOrTimeDiff && cand.allTimeDiffs && !cand.exactTZTimeDiffs) {
			return nil, false, nil
		}
		if !httpFinalMayServe(ctx, db, input, m, nil) {
			continue
		}
		if !cand.anyUnclear || (cand.allUnclearMeasured && !cand.hasClockMismatch && !cand.anyLiveBound && !cand.anyEarlierAnswerUnclear) {
			// If this recording was already served in this replay on a reusable
			// read, fall through to full ranking so an unserved literal-date
			// recording is not overtaken by an already-served neighbor.
			if isRead && servedTracker != nil && servedTracker.wasServedInReplay(m.Name) {
				return nil, false, nil
			}
			return claimFastCandidate(m, isOwn, cand, elb)
		}
		if !isRead && cand.unclearInPath && !cand.allTimeDiffs && !cand.allUnclearMeasured {
			continue
		}
		if cand.unclearInQuery && !cand.allTimeDiffs && !cand.allUnclearMeasured {
			continue
		}
		if cand.queryCursorDiff {
			return nil, false, nil
		}
		if cand.writePathDigitsDiff {
			if !isOwn || (servedTracker != nil && servedTracker.wasServedInReplay(m.Name)) {
				continue
			}
			if hasRoutePathMemo() {
				continue
			}
		} else if cand.pathLongIDExempt && !isRead && !cand.allTimeDiffs && !cand.allUnclearMeasured {
			if rp, _ := recordedStrictURL(m); rp != livePath && hasRoutePathMemo() {
				continue
			}
		}
		if cand.anyLiveBound || cand.anyEarlierAnswerUnclear ||
			(cand.unclearInURL && !cand.allUnclearMeasured && !cand.allTimeDiffs && integrations.InBackground(db, m.Name)) {
			return nil, false, nil
		}
		// Fast accept on proposals[0] when either:
		// (a) every unclear leaf is solely due to an incomplete origin index, or
		// (b) maxEqual == 0 (no free recording shares any non-constant leaf) and
		//     every unclear leaf is a plain opaque token that cannot match any
		//     other recording as app-made or clock-moved.
		if pi == 0 &&
			((baseOpts.IndexIncomplete && cand.allUnclearIndexIncomp && (!cand.hasClockMismatch || maxEqual == 0)) ||
				(maxEqual == 0 && !cand.hasClockMismatch && cand.unclearAllPlainOpaque)) {
			if !n.noiseStrict && len(input.body) > 0 && len(input.body) <= maxWordSkeletonBodyBytes && m.Spec.HTTPReq != nil {
				liveSkel := prepareWordSkeleton(input.body)
				if elb.hasBetterWordSkeletonCandidate(ctx, db, input, &liveSkel, m, nil) {
					return nil, false, nil
				}
			}
			return claimFastCandidate(m, isOwn, cand, elb)
		}
		if bestUnclear == nil ||
			cand.unclearCount < bestUnclear.cand.unclearCount ||
			(cand.unclearCount == bestUnclear.cand.unclearCount && prop.nonDateEqualLeaves > bestUnclear.nonDateEqualLeaves) {
			bestUnclear = &fastUnclearPick{m: m, isOwn: isOwn, cand: cand, nonDateEqualLeaves: prop.nonDateEqualLeaves}
		}
	}
	if bestUnclear != nil {
		if !n.noiseStrict && len(input.body) > 0 && len(input.body) <= maxWordSkeletonBodyBytes && bestUnclear.m != nil && bestUnclear.m.Spec.HTTPReq != nil {
			liveSkel := prepareWordSkeleton(input.body)
			if elb.hasBetterWordSkeletonCandidate(ctx, db, input, &liveSkel, bestUnclear.m, nil) {
				return nil, false, nil
			}
		}
		return claimFastCandidate(bestUnclear.m, bestUnclear.isOwn, bestUnclear.cand, elb)
	}
	return nil, false, nil
}

// formatJavaDateArray recognizes Jackson-serialized Java LocalDate
// ([YYYY,M,D]) and LocalDateTime ([YYYY,M,D,h,m], [YYYY,M,D,h,m,s],
// [YYYY,M,D,h,m,s,nanos]) JSON number arrays and converts them to canonical
// ISO-8601 strings so dynamicval evaluates them under its normal clock rules.
func formatJavaDateArray(arr []interface{}) (iso string, kind int, ok bool) {
	n := len(arr)
	if n != 3 && (n < 5 || n > 7) {
		return "", 0, false
	}
	var vals [7]int64
	for i, elem := range arr {
		switch v := elem.(type) {
		case json.Number:
			s := v.String()
			if strings.ContainsAny(s, ".eE") {
				return "", 0, false
			}
			iv, err := strconv.ParseInt(s, 10, 64)
			if err != nil {
				return "", 0, false
			}
			vals[i] = iv
		case float64:
			if float64(int64(v)) != v {
				return "", 0, false
			}
			vals[i] = int64(v)
		default:
			return "", 0, false
		}
	}
	if vals[0] < 1970 || vals[0] > 2200 || vals[1] < 1 || vals[1] > 12 || vals[2] < 1 || vals[2] > 31 {
		return "", 0, false
	}
	year, month, day := int(vals[0]), int(vals[1]), int(vals[2])
	check := time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC)
	if check.Year() != year || int(check.Month()) != month || check.Day() != day {
		return "", 0, false
	}
	if n == 3 {
		return fmt.Sprintf("%04d-%02d-%02d", year, month, day), 1, true
	}
	if vals[3] < 0 || vals[3] > 23 || vals[4] < 0 || vals[4] > 59 {
		return "", 0, false
	}
	hour, minVal := int(vals[3]), int(vals[4])
	sec, nano := 0, 0
	if n >= 6 {
		if vals[5] < 0 || vals[5] > 59 {
			return "", 0, false
		}
		sec = int(vals[5])
	}
	if n == 7 {
		if vals[6] < 0 || vals[6] > 999999999 {
			return "", 0, false
		}
		nano = int(vals[6])
	}
	if nano > 0 {
		return fmt.Sprintf("%04d-%02d-%02dT%02d:%02d:%02d.%09d", year, month, day, hour, minVal, sec, nano), 2, true
	}
	return fmt.Sprintf("%04d-%02d-%02dT%02d:%02d:%02d", year, month, day, hour, minVal, sec), 2, true
}

// looksLikeSlashDate reports whether s is a slash-separated numeric calendar
// date or month (such as 2026/12/24, 12/24/2026, or 2026/12) so query-value
// path-segment splitting never splits dates into plain integers.
func looksLikeSlashDate(s string) bool {
	parts := strings.Split(strings.TrimSpace(s), "/")
	if len(parts) < 2 || len(parts) > 3 {
		return false
	}
	for _, p := range parts {
		if len(p) == 0 || len(p) > 4 {
			return false
		}
		for i := 0; i < len(p); i++ {
			if p[i] < '0' || p[i] > '9' {
				return false
			}
		}
	}
	return true
}

const maxLastDoorCandidates = 256

// strictLastDoorServe is the final safety gate before a refusal: it asks the
// released HTTP selection (SchemaMatch + PerformFuzzyMatch) which unused
// recording currently offered by the store it would have picked, and then runs
// that single pair through the closed-list judge (strictDiff +
// evalCandidateDynamicDiffs). Candidates already judged and refused by
// strictDynamicValServe are skipped without re-running strictDiff.
func (h *HTTP) strictLastDoorServe(
	ctx context.Context,
	input *req,
	live destination,
	pool []*models.Mock,
	own func(*models.Mock) bool,
	mockDb integrations.MockMemDb,
	n strictNoise,
	statefulMocks bool,
	judged map[*models.Mock]struct{},
	cachedDiffs map[*models.Mock][]strictField,
) (served *models.Mock, retry bool, err error) {
	if input == nil || input.url == nil || len(pool) == 0 || isDryMatch(ctx) {
		return nil, false, nil
	}
	isWrite := input.method != http.MethodGet && input.method != http.MethodHead
	hasEnvRewrites := envrewrite.Active(ctx)
	livePath := input.url.Path
	liveQuery := input.url.Query()
	cs, hasCursor := mockDb.(integrations.MockCursor)
	exactServing := integrations.ExactServing(mockDb)
	eligible := make([]*models.Mock, 0, min(len(pool), maxLastDoorCandidates))
	hitCap := false
	for i, m := range pool {
		if i&63 == 0 && ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		if m == nil || m.Spec.HTTPReq == nil || hasVariables(m) {
			continue
		}
		if string(m.Spec.HTTPReq.Method) != input.method {
			continue
		}
		if integrations.InBackground(mockDb, m.Name) {
			continue
		}
		isOwn := own == nil || own(m)
		if !isOwn && m.TestModeInfo.Lifetime == models.LifetimePerTest {
			continue
		}
		if isWrite && statefulMocks && m.TestModeInfo.Consume == models.ConsumeCursorSaturate && hasCursor && !exactServing {
			if cs.MockCursorIndex(servedKeyFor(m, isOwn), 2) > 0 {
				continue
			}
		}
		if !hasEnvRewrites && !mayFitDynamicRoute(livePath, liveQuery, m, n) {
			continue
		}
		eligible = append(eligible, m)
		if len(eligible) >= maxLastDoorCandidates {
			hitCap = true
			break
		}
	}
	if hitCap && h.Logger != nil {
		if pairs := h.headerPreferencePairsFor(mockDb); pairs != nil {
			route := input.method + " " + livePath
			if pairs.EmitNoticeOnce("last_door_cap:" + route) {
				h.Logger.Info("HTTP replay notice: fallback candidate pool reached per-route cap (reported once per set)",
					zap.String("route", route),
					zap.Int("limit", maxLastDoorCandidates))
			}
		}
	}
	if len(eligible) == 0 {
		return nil, false, nil
	}
	matched, sErr := h.SchemaMatch(ctx, input, eligible, nil, nil, true)
	if sErr != nil || len(matched) == 0 {
		return nil, false, sErr
	}
	candMock := matched[0]
	if len(matched) > 1 && len(input.raw) > 0 {
		if ok, fm := h.PerformFuzzyMatch(matched, input.raw); ok && fm != nil {
			candMock = fm
		}
	}
	if candMock == nil || candMock.Spec.HTTPReq == nil {
		return nil, false, nil
	}
	basePin := integrations.DynamicValClockZonePin(mockDb)
	candPin := basePin.Clone()
	if outsideToInsideClockMismatchWithPin(ctx, input, candMock, own, mockDb, n, candPin) {
		return nil, false, nil
	}
	if _, alreadyJudged := judged[candMock]; alreadyJudged {
		return nil, false, nil
	}
	diffs, hasCached := cachedDiffs[candMock]
	if !hasCached {
		diffs = strictDiff(ctx, input, live, candMock, n)
	}
	if len(diffs) > 0 {
		onlyClock := true
		for _, f := range diffs {
			if !f.clock {
				onlyClock = false
				break
			}
		}
		if onlyClock {
			return nil, false, nil
		}
	}
	bindingStore, testStamp, _ := dynamicValBindingsFor(mockDb)
	bindings := bindingStore.snapshot(testStamp)
	ctx = withHTTPWriteColMatcher(ctx, mockDb, pool, input.method, livePath, testStamp)
	ctx = withLazyHTTPRule5ForStore(ctx, mockDb, pool, input)
	opts := integrations.DynamicValOptions(mockDb, recordedTimestampOf(candMock))
	opts.ClockZonePin = candPin
	var cand dynamicMatchCandidate
	if len(diffs) > 0 {
		var ok bool
		cand, ok = evalCandidateDynamicDiffs(ctx, input, input.url.Path, input.url.RawQuery, input.url.Query(), candMock, n, diffs, opts, bindings)
		if !ok {
			if lf, okLogin := httpLoginRenewalAllowed(mockDb, input, candMock, diffs, pool); okLogin {
				cand = dynamicMatchCandidate{
					mock:              candMock,
					loginTokenRenewal: true,
					unclearField:      lf,
					unclearReason:     "renewed login token",
					fields:            []string{lf},
				}
				ok = true
			}
		}
		if !ok || cand.unclearInQuery || cand.queryCursorDiff {
			return nil, false, nil
		}
		if integrations.BorrowedByChangedCall(mockDb, candMock.Name, httpChangedVerdictForR1(diffs, cand, markedFieldChecker{})) {
			return nil, false, nil
		}
		if !cand.loginTokenRenewal {
			if cand.anyUnclear && cand.hasTimeDiff && integrations.OutsideTestView(mockDb) && !isOutsideCallInGap(mockDb) && isWrite && !isHTTPDataFreeWrite(input, candMock) && len(matched) > 1 {
				// At startup, let non-consuming Rule A second look answer
				// unrecorded plain diffs alongside a moved timestamp over a
				// multi-recording data-carrying cohort without consuming a
				// recording needed by later startup calls.
				return nil, false, nil
			}
			if !cand.anyUnclear || !cand.allUnclearMeasured {
				isOwnCand := own == nil || own(candMock)
				if !allowHTTPChangedDiffInPhase(ctx, mockDb, input, candMock, isOwnCand, diffs, cand, markedFieldChecker{}, false, false, nil) {
					if lf, okLogin := httpLoginRenewalAllowed(mockDb, input, candMock, diffs, pool); okLogin {
						cand.loginTokenRenewal = true
						if cand.unclearField == "" {
							cand.unclearField = lf
						}
						cand.unclearReason = "renewed login token"
					} else {
						return nil, false, nil
					}
				}
			} else if isOutsideCallInGap(mockDb) && !isHTTPDataFreeWrite(input, candMock) {
				return nil, false, nil
			} else if (own == nil || !own(candMock)) && !isReadOnlyHTTPInput(input) && isHTTPDataFreeWrite(input, candMock) && httpWriteDiffDisallowed(ctx, mockDb, input, candMock, diffs, false) {
				return nil, false, nil
			}
		}
		if !cand.loginTokenRenewal && !integrations.OutsideTestView(mockDb) && hasOutsideGuardPhaseInfo(mockDb) && isNarrowOutsideHTTPWrite(input) &&
			(own == nil || !own(candMock)) && integrations.IsOutsideEveryTestRecording(mockDb, candMock) &&
			!isHTTPDataFreeWrite(input, candMock) {
			if curPause, sched, hasSched := integrations.CurrentPauseIndex(mockDb); hasSched {
				if recPause, placed := integrations.RecordingPauseIndex(sched, candMock); placed && recPause != curPause {
					return nil, false, nil
				}
			}
		}
	} else {
		cand = dynamicMatchCandidate{mock: candMock}
	}
	var (
		picked   = candMock
		commit   func()
		answered *answeredSequence
	)
	if statefulMocks && candMock.TestModeInfo.Consume == models.ConsumeCursorSaturate {
		member := func(m *models.Mock) bool {
			return m != nil && m.Name == candMock.Name
		}
		picked, commit, answered = h.strictCursorPickURL([]*models.Mock{candMock}, own, mockDb, statefulMocks, n.url, member)
		if answered != nil || picked == nil {
			return nil, false, nil
		}
	}
	if !httpFinalMayServe(ctx, mockDb, input, picked, pool) {
		return nil, false, nil
	}
	claimCtx := ctx
	if !provenswitch.On() && !exactServing && !isWrite {
		claimCtx = context.WithValue(ctx, keepForRepeatsKey{}, true)
	}
	claimedMock, claimed, claimErr := h.claim(claimCtx, picked, mockDb, nil, nil)
	if claimErr != nil {
		return nil, false, claimErr
	}
	if !claimed {
		return nil, true, nil
	}
	basePin.CommitFrom(candPin)
	if st := servedInReplayFor(mockDb); st != nil {
		st.recordWordClaim(ctx, mockDb, input, picked)
	}
	if commit != nil {
		commit()
	}
	if bindingStore != nil && len(cand.pairs) > 0 {
		bindingStore.record(testStamp, cand.pairs)
	}
	if len(cand.pairs) > 0 && claimedMock != nil {
		claimedMock, _ = applyDynamicEchoes(h.Logger, claimedMock, cand.pairs)
	}
	if claimedMock != nil {
		liveKey, hasLiveKey := liveCallRepeatKey(input, live)
		bindingStore.recordLookalikeAnswer(testStamp, picked.Name, liveKey, hasLiveKey, picked, claimedMock, cand.pairs)
	}
	if claimedMock != nil && (cand.anyUnclear || cand.loginTokenRenewal) {
		kindOverride := ""
		reasonOverride := ""
		if cand.loginTokenRenewal {
			kindOverride = integrations.UncertainKindChangedValue
			reasonOverride = "renewed login token"
		}
		recordHTTPUncertainAnswer(mockDb, claimedMock.Name, cand, kindOverride, reasonOverride)
	}
	recordHTTPMarkedBodyFieldDiffs(mockDb, input, claimedMock, n)
	if h.Logger != nil && claimedMock != nil {
		if pairs := h.headerPreferencePairsFor(mockDb); pairs != nil {
			route := noticeRouteKey(input, claimedMock)
			if pairs.EmitNoticeOnce("last_door:" + route) {
				h.Logger.Info("HTTP replay notice: served recording through fallback match after value check (reported once per route)",
					zap.String("route", route),
					zap.String("mock", claimedMock.Name))
			}
		}
	}
	return claimedMock, false, nil
}

type shrinkingStrictKey struct {
	store      integrations.MockMemDb
	outsideRev uint64
	epoch      uint64
	setGen     uint64
	sessRev    uint64
	winSig     <-chan struct{}
	urlKey     string
}

type shrinkingStrictEntry struct {
	key        shrinkingStrictKey
	dynIx      *dynamicPoolBucketIndex
	perTestSet map[*models.Mock]struct{}

	mu            sync.Mutex
	consumed      map[string]struct{}
	consumedCount map[string]int
	cursors       map[string]int
}

type shrinkingStrictCache struct {
	mu    sync.Mutex
	entry *shrinkingStrictEntry
}

func shrinkingStrictKeyFor(base integrations.MockMemDb, n strictNoise) (shrinkingStrictKey, bool) {
	if base == nil {
		return shrinkingStrictKey{}, false
	}
	sr, isMgr := base.(sessionRevisionByKindReader)
	if !isMgr {
		return shrinkingStrictKey{}, false
	}
	outsideRev, okOut := integrations.OutsidePoolRevision(base, models.HTTP)
	if !okOut || !integrations.KeptGeneration(outsideRev) {
		return shrinkingStrictKey{}, false
	}
	epoch, okEp := integrations.StagingEpochOf(base)
	setGen, okSet := integrations.RecordedSetGenOf(base)
	winSig, okWin := liveWindowSig(base)
	if !okEp || !okSet || !okWin {
		return shrinkingStrictKey{}, false
	}
	return shrinkingStrictKey{
		store:      base,
		outsideRev: outsideRev,
		epoch:      epoch,
		setGen:     setGen,
		sessRev:    sr.SessionRevisionByKind(models.HTTP),
		winSig:     winSig,
		urlKey:     urlNoiseKey(n.url),
	}, true
}

func (c *shrinkingStrictCache) lookup(k shrinkingStrictKey) *shrinkingStrictEntry {
	if !windowSigOpen(k.winSig) {
		return nil
	}
	c.mu.Lock()
	e := c.entry
	if e != nil && e.key.store == k.store && (e.key != k || !windowSigOpen(e.key.winSig)) {
		c.entry = nil
		e = nil
	}
	c.mu.Unlock()
	if e != nil && e.key == k {
		return e
	}
	return nil
}

func (c *shrinkingStrictCache) release(base integrations.MockMemDb) {
	c.mu.Lock()
	if c.entry != nil && (base == nil || c.entry.key.store == base) {
		c.entry = nil
	}
	c.mu.Unlock()
}

func (c *shrinkingStrictCache) store(base integrations.MockMemDb, k shrinkingStrictKey, pool, perTest []*models.Mock, n strictNoise) *shrinkingStrictEntry {
	dynIx := buildDynamicPoolBucketIndex(k.outsideRev, k.urlKey, pool, n)
	if dynIx == nil {
		return nil
	}
	ptSet := make(map[*models.Mock]struct{}, len(perTest))
	for _, m := range perTest {
		if m != nil {
			ptSet[m] = struct{}{}
		}
	}
	curKey, ok := shrinkingStrictKeyFor(base, n)
	if !ok || curKey != k {
		return nil
	}
	entry := &shrinkingStrictEntry{
		key:           k,
		dynIx:         dynIx,
		perTestSet:    ptSet,
		consumed:      make(map[string]struct{}),
		consumedCount: make(map[string]int),
		cursors:       make(map[string]int),
	}
	integrations.WhenRestaged(base, c, func() { c.release(base) })
	c.mu.Lock()
	c.entry = entry
	c.mu.Unlock()
	if againKey, okAgain := shrinkingStrictKeyFor(base, n); !okAgain || againKey != k {
		c.mu.Lock()
		if c.entry == entry {
			c.entry = nil
		}
		c.mu.Unlock()
		return nil
	}
	return entry
}

// willDeletePerTestOnClaimForMethod mirrors consumeWith's DeleteFilteredMock
// branch, returning true only when claiming m actually deletes it from the
// filtered tier (accounting for keepForRepeatsKey on GET/HEAD and read-only
// POSTs when provenswitch is off).
func willDeletePerTestOnClaimForMethod(m *models.Mock, own func(*models.Mock) bool, method string) bool {
	if !provenswitch.On() && (method == http.MethodGet || method == http.MethodHead || isReadOnlyHTTPMock(m)) {
		return false
	}
	return willDeletePerTestOnClaim(m, own)
}

// willDeletePerTestOnClaim mirrors consumeWith's DeleteFilteredMock branch for
// non-GET/HEAD calls (where keepForRepeatsKey is never set), returning true
// only when claiming m actually deletes it from the filtered tier.
func willDeletePerTestOnClaim(m *models.Mock, own func(*models.Mock) bool) bool {
	if m == nil || m.Name == "" || m.TestModeInfo.Lifetime != models.LifetimePerTest ||
		isOpenAtStop(m) || m.TestModeInfo.Consume == models.ConsumeReuse {
		return false
	}
	if m.Spec.Metadata != nil && m.Spec.Metadata["type"] == "config" {
		return false
	}
	if m.TestModeInfo.Consume == models.ConsumeCursorSaturate && m.StatesLifetime() && !models.IsMessageDelivery(m) {
		if own != nil && !own(m) {
			return false
		}
	}
	return true
}

func (e *shrinkingStrictEntry) tailFor(pk string, bucket []*models.Mock, own func(*models.Mock) bool, mockDb integrations.MockMemDb, statefulMocks bool, mockSpent func(string) bool, spent func(*models.Mock) bool) ([]*models.Mock, bool, bool) {
	cs, hasCursor := mockDb.(integrations.MockCursor)
	e.mu.Lock()
	defer e.mu.Unlock()
	cur := e.cursors[pk]
	if cur > 0 && hasCursor && len(bucket) > 0 && bucket[0] != nil &&
		bucket[0].TestModeInfo.Consume == models.ConsumeCursorSaturate {
		if _, done := e.consumed[bucket[0].Name]; !done && !mockSpent(bucket[0].Name) && !spent(bucket[0]) {
			if cs.MockCursorIndex(servedKeyFor(bucket[0], own != nil && own(bucket[0])), 2) == 0 {
				cur = 0
			}
		}
	}
	skippedCursor := e.consumedCount[pk] < cur
	for cur < len(bucket) {
		m := bucket[cur]
		if m == nil {
			cur++
			continue
		}
		if _, done := e.consumed[m.Name]; done {
			cur++
			continue
		}
		if mockSpent(m.Name) || spent(m) {
			if m.Name != "" {
				e.consumed[m.Name] = struct{}{}
				e.consumedCount[pk]++
			}
			cur++
			continue
		}
		if statefulMocks && hasCursor && m.TestModeInfo.Consume == models.ConsumeCursorSaturate &&
			cs.MockCursorIndex(servedKeyFor(m, own != nil && own(m)), 2) > 0 {
			skippedCursor = true
			cur++
			continue
		}
		break
	}
	e.cursors[pk] = cur
	if cur >= len(bucket) {
		return nil, false, false
	}
	// If the leading unconsumed mock is not a per-test non-reuse entry (e.g.
	// session/config/open-at-stop/ConsumeReuse), fall back to the full read.
	lead := bucket[cur]
	if lead.TestModeInfo.Lifetime != models.LifetimePerTest || isOpenAtStop(lead) ||
		lead.TestModeInfo.Consume == models.ConsumeReuse ||
		(lead.Spec.Metadata != nil && lead.Spec.Metadata["type"] == "config") {
		return nil, false, false
	}
	// If any non-cursor mock after cur was already consumed out-of-order,
	// fall back to the full read so consumed mocks are never re-examined.
	if e.consumedCount[pk] > cur {
		return nil, false, false
	}
	return bucket[cur:], skippedCursor, true
}

func (e *shrinkingStrictEntry) isConsumed(m *models.Mock) bool {
	if e == nil || m == nil || m.Name == "" {
		return false
	}
	e.mu.Lock()
	_, ok := e.consumed[m.Name]
	e.mu.Unlock()
	return ok
}

func (e *shrinkingStrictEntry) markConsumedForMethod(pk string, m *models.Mock, own func(*models.Mock) bool, method string, mockSpent func(string) bool) {
	if m == nil || m.Name == "" {
		return
	}
	if !willDeletePerTestOnClaimForMethod(m, own, method) && (mockSpent == nil || !mockSpent(m.Name)) {
		return
	}
	e.mu.Lock()
	if _, already := e.consumed[m.Name]; !already {
		e.consumed[m.Name] = struct{}{}
		if pk != "" {
			e.consumedCount[pk]++
		}
	}
	e.mu.Unlock()
}

func (h *HTTP) tryShrinkingStrictFast(ctx context.Context, input *req, mockDb, base integrations.MockMemDb, n strictNoise, statefulMocks bool) (served *models.Mock, retry bool, err error) {
	if input == nil || input.url == nil {
		return nil, false, nil
	}
	if n.noiseStrict || (n.noiseEngine != nil && n.noiseEngine.DetectionEnabled()) || integrations.ExactServing(mockDb) || integrations.S12Background(mockDb) || integrations.MockReplaySession(mockDb) {
		return nil, false, nil
	}
	if (input.method == http.MethodGet || input.method == http.MethodHead) && requestHasClockDateOrTime(input) {
		return nil, false, nil
	}
	k, ok := shrinkingStrictKeyFor(base, n)
	if !ok {
		return nil, false, nil
	}
	entry := h.shrinkingStrict.lookup(k)
	if entry == nil || entry.dynIx == nil || entry.dynIx.hasPIIMasked || len(entry.dynIx.wildBucket(input.method)) > 0 {
		return nil, false, nil
	}
	if entry.dynIx.hasArrayBody && bytes.IndexByte(input.body, '[') >= 0 {
		return nil, false, nil
	}
	live := liveDestination(ctx, input)
	if h.hasConsumedExactMatch(ctx, input, live, mockDb, newStrictSieve(input, n), n, nil) {
		return nil, false, nil
	}
	bindingStore, testStamp, _ := dynamicValBindingsFor(mockDb)
	liveKey, hasLiveKey := liveCallRepeatKey(input, live)
	if _, hit := bindingStore.lookupLiveAnswer(testStamp, liveKey, hasLiveKey); hit {
		return nil, false, nil
	}
	if input.method != http.MethodGet && input.method != http.MethodHead && hasLiveKey && requestHasClockDateOrTime(input) && bindingStore.lookupExactWrite(testStamp, liveKey, hasLiveKey) != nil {
		return nil, false, nil
	}
	var own func(*models.Mock) bool
	if to, okTO := mockDb.(integrations.TestOwner); okTO {
		own = to.OwnedByOpenTest
	} else {
		own = func(m *models.Mock) bool {
			_, ok := entry.perTestSet[m]
			return ok
		}
	}
	matchCtx := context.WithValue(context.WithValue(ctx, ownedKey{}, own), storeKey{}, mockDb)
	pk, bucket := entry.dynIx.exactPathBucket(input.method, input.url.Path, n)
	if len(bucket) > 0 {
		if !integrations.MockReplaySession(mockDb) && len(input.body) > 0 && input.method != http.MethodGet && input.method != http.MethodHead {
			if tail, skippedCursor, tailOK := entry.tailFor(pk, bucket, own, mockDb, statefulMocks, mockSpentOf(mockDb), spentReaderOf(mockDb)); tailOK && len(tail) > 0 {
				skipCross := false
				if skippedCursor {
					cls, _, _ := classifyLoginForMock(input, tail[0], n)
					if cls == loginOtherKnown || !sameDestination(live, recordedDestination(tail[0])) {
						skipCross = true
					}
				}
				if !skipCross {
					if binFits, binErr := strictBinaryBodyFitsWithMeta(matchCtx, input, live, tail, own, mockDb, n, nil, entry.dynIx, pk); binErr != nil {
						return nil, false, binErr
					} else if len(binFits) > 0 && !h.hasExactCallElsewhereInSet(matchCtx, input, live, mockDb, n) {
						binServed, binAnswered, binRetry, serveErr := h.strictServeBinaryBodyFits(matchCtx, input, live, binFits, own, mockDb, n, statefulMocks)
						if serveErr != nil {
							return nil, false, serveErr
						}
						if binAnswered != nil {
							return nil, false, nil
						}
						if binRetry {
							return nil, true, nil
						}
						if binServed != nil {
							entry.markConsumedForMethod(pk, binServed, own, input.method, mockSpentOf(mockDb))
							return binServed, false, nil
						}
					}
				}
			}
		}
		var dynOut dynamicValOutcome
		dynServed, dynAnswered, dynRetry, dynErr := h.strictDynamicValServeModeWithMeta(matchCtx, input, live, bucket, own, mockDb, n, statefulMocks, nil, nil, false, &dynOut, entry.dynIx, pk, entry.isConsumed)
		if dynErr != nil {
			return nil, false, dynErr
		}
		if dynAnswered != nil {
			return nil, false, nil
		}
		if dynRetry {
			return nil, true, nil
		}
		if dynServed != nil {
			entry.markConsumedForMethod(pk, dynServed, own, input.method, mockSpentOf(mockDb))
			return dynServed, false, nil
		}
	}
	// Dynamic-path fallback (e.g. GET /orders/<new uuid>, PUT /documents/<new uuid>):
	// reuse the route-filtered segCountBucket cached on entry.dynIx so view=none
	// mock replay never reads the full pool or rebuilds equalLeafBucket.
	segCands := filterDynamicRouteCandidates(entry.dynIx.segCountBucket(input.method, input.url.Path), input.method, input.url.Path, input.url.Query(), n, false)
	if len(segCands) > 0 {
		segKey := dynSegBucketKey(input.method, input.url.Path, input.url.Query(), n)
		var dynOut dynamicValOutcome
		dynServed, dynAnswered, dynRetry, dynErr := h.strictDynamicValServeModeWithMeta(matchCtx, input, live, segCands, own, mockDb, n, statefulMocks, nil, nil, false, &dynOut, entry.dynIx, segKey, entry.isConsumed)
		if dynErr != nil {
			return nil, false, dynErr
		}
		if dynAnswered != nil {
			return nil, false, nil
		}
		if dynRetry {
			return nil, true, nil
		}
		if dynServed != nil {
			servedPK := ""
			if dynServed.Spec.HTTPReq != nil {
				rp, _ := recordedStrictURL(dynServed)
				servedPK, _ = entry.dynIx.exactPathBucket(string(dynServed.Spec.HTTPReq.Method), rp, n)
			}
			entry.markConsumedForMethod(servedPK, dynServed, own, input.method, mockSpentOf(mockDb))
			return dynServed, false, nil
		}
	}
	return nil, false, nil
}
