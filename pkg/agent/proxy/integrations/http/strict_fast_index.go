package http

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"reflect"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"
	"weak"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/authid"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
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

type rootMockMemDbUnwrapper interface {
	RootMockMemDb() integrations.MockMemDb
}

// cacheKeyBase unwraps per-call wrappers (such as heldScope) to the underlying
// store pointer so caches never key on ephemeral per-call scopes or unhashable
// value-typed MockMemDb wrappers (such as answeredOnly).
func cacheKeyBase(db integrations.MockMemDb) (integrations.MockMemDb, bool) {
	if db == nil {
		return nil, false
	}
	if _, isAO := db.(answeredOnly); isAO {
		return nil, false
	}
	cur := db
	for i := 0; i < 8 && cur != nil; i++ {
		if _, isAO := cur.(answeredOnly); isAO {
			return nil, false
		}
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
	if cur == nil || reflect.ValueOf(cur).Kind() != reflect.Pointer {
		return nil, false
	}
	return cur, true
}

// dynamicPoolBucketIndex caches per-(method, path) and per-(method, segCount)
// candidate buckets for a staging pool so repeated calls to the same route
// never scan unrelated recordings or reallocate per-call tracking maps.
type dynamicPoolBucketIndex struct {
	mu               sync.Mutex
	gen              uint64
	urlKey           string
	firstMock        *models.Mock
	lastMock         *models.Mock
	totalCount       int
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
	// is an identical plain recording with the same consume/lifetime settings.
	uniformPlain map[string]bool
	// noKnownLogins lazily caches whether byMethodPath[pk] contains zero
	// recordings with a known (unmasked) login identity.
	noKnownLogins map[string]bool
}

type indexedPrintEntry struct {
	order int
	mock  *models.Mock
}

type exactPrintBucket struct {
	bySum     map[uint64][]indexedPrintEntry
	unprinted []indexedPrintEntry
}

type nonExactLoginMeta struct {
	lastMock      *models.Mock
	maxLen        int
	noKnownLogins bool
}

type dynamicPoolIndexCache struct {
	mu          sync.Mutex
	byDB        map[integrations.MockMemDb]*dynamicPoolBucketIndex
	nonExactLog map[integrations.MockMemDb]*nonExactLoginMeta
}

func (c *dynamicPoolIndexCache) release(base integrations.MockMemDb) {
	c.mu.Lock()
	delete(c.byDB, base)
	delete(c.nonExactLog, base)
	c.mu.Unlock()
}

// poolHasNoKnownLogins reports whether every recording in cands has no known
// login identity (e.g. secret-masked Authorization on all recordings). On
// cached buckets it computes once per StagingGeneration; on shrinking non-exact
// pools it computes once per (base, lastMock) and reuses monotonically while
// len(cands) <= maxLen.
func (c *dynamicPoolIndexCache) poolHasNoKnownLogins(mockDb integrations.MockMemDb, cands []*models.Mock, dynIx *dynamicPoolBucketIndex, pk string, n strictNoise) bool {
	if len(cands) == 0 {
		return true
	}
	if dynIx != nil && pk != "" {
		return dynIx.bucketHasNoKnownLogins(pk, n)
	}
	base, ok := cacheKeyBase(mockDb)
	if !ok {
		return false
	}
	lastM := cands[len(cands)-1]
	c.mu.Lock()
	meta := c.nonExactLog[base]
	c.mu.Unlock()
	if meta != nil && meta.lastMock == lastM && len(cands) <= meta.maxLen {
		return meta.noKnownLogins
	}
	noKnown := true
	for _, m := range cands {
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
	integrations.WhenRestaged(base, c, func() { c.release(base) })
	c.mu.Lock()
	if c.nonExactLog == nil {
		c.nonExactLog = make(map[integrations.MockMemDb]*nonExactLoginMeta)
	}
	c.nonExactLog[base] = &nonExactLoginMeta{lastMock: lastM, maxLen: len(cands), noKnownLogins: noKnown}
	c.mu.Unlock()
	return noKnown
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
	urlKey := urlNoiseKey(n.url)
	firstM := pool[0]
	lastM := pool[len(pool)-1]

	c.mu.Lock()
	ix := c.byDB[base]
	c.mu.Unlock()

	if ix != nil {
		ix.mu.Lock()
		same := ix.gen == gen && ix.urlKey == urlKey && ix.totalCount == len(pool) && ix.firstMock == firstM && ix.lastMock == lastM
		ix.mu.Unlock()
		if same {
			return ix
		}
	}

	built := buildDynamicPoolBucketIndex(gen, urlKey, pool, n)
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
		noKnownLogins:    make(map[string]bool),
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
		pk := method + "\x00" + masked
		ix.byMethodPath[pk] = append(ix.byMethodPath[pk], m)
		sk := method + "\x00" + strconv.Itoa(countPathSegments(recPath))
		ix.byMethodSegCount[sk] = append(ix.byMethodSegCount[sk], m)
	}
	return ix
}

func countPathSegments(p string) int {
	return strings.Count(p, "/")
}

func (ix *dynamicPoolBucketIndex) exactPathBucket(method, livePath string, n strictNoise) (string, []*models.Mock) {
	if ix == nil {
		return "", nil
	}
	masked := strings.TrimPrefix(maskURLNoise(livePath, n.url), "/")
	pk := method + "\x00" + masked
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

// isUniformPlainBucket reports whether every recording in byMethodPath[pk] is
// an identical plain recording with identical consume/lifetime settings, and
// ensures the bucket is in recordedBefore order once per StagingGeneration.
func (ix *dynamicPoolBucketIndex) isUniformPlainBucket(pk string) bool {
	if ix == nil || pk == "" {
		return false
	}
	bucket := ix.byMethodPath[pk]
	if len(bucket) <= 16 {
		return false
	}
	ix.mu.Lock()
	if v, ok := ix.uniformPlain[pk]; ok {
		ix.mu.Unlock()
		return v
	}
	ix.mu.Unlock()

	uniform := true
	first := bucket[0]
	if first == nil || first.Spec.HTTPReq == nil || len(first.Noise) > 0 || len(first.Spec.Clocks) > 0 || len(first.Spec.ReqBodyNoise) > 0 ||
		isOpenAtStop(first) || isExpectContinueRefused(first) || first.Spec.Metadata[models.BootEpochMetadataKey] != "" {
		uniform = false
	}
	if uniform {
		for _, m := range bucket[1:] {
			if m == nil || m.Spec.HTTPReq == nil || len(m.Noise) > 0 || len(m.Spec.Clocks) > 0 || len(m.Spec.ReqBodyNoise) > 0 ||
				isOpenAtStop(m) || isExpectContinueRefused(m) || m.Spec.Metadata[models.BootEpochMetadataKey] != "" ||
				m.TestModeInfo.Consume != first.TestModeInfo.Consume || m.TestModeInfo.Lifetime != first.TestModeInfo.Lifetime ||
				!sameRecordedHTTPPlainRequest(first, m) {
				uniform = false
				break
			}
		}
	}
	ix.mu.Lock()
	if uniform {
		sort.SliceStable(bucket, func(i, j int) bool { return recordedBefore(bucket[i], bucket[j]) })
		ix.byMethodPath[pk] = bucket
	}
	ix.uniformPlain[pk] = uniform
	ix.mu.Unlock()
	return uniform
}

func (ix *dynamicPoolBucketIndex) bucketHasNoKnownLogins(pk string, n strictNoise) bool {
	if ix == nil || pk == "" {
		return false
	}
	ix.mu.Lock()
	if v, ok := ix.noKnownLogins[pk]; ok {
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
	ix.noKnownLogins[pk] = noKnown
	ix.mu.Unlock()
	return noKnown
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
	if len(m.Noise) == 0 {
		return false
	}
	nc := util.NewNoiseChecker(m.Noise)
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
		if models.IsRequestLoginHeader(lk) && len(lvs) == 1 && (authid.IsMasked(rv) || nc.IsNoisy(rv) || nc.IsNoisyWithin(rv)) {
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
func (ix *dynamicPoolBucketIndex) exactPrintCandidates(method, livePath string, liveBody []byte, n strictNoise, db integrations.MockMemDb) ([]*models.Mock, bool) {
	if ix == nil || len(liveBody) == 0 || integrations.DeclaresSources(db) {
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
		liveSum, liveOK = bodyPrint(liveBody, nil)
	} else {
		liveSum, liveOK = streamBodyPrintMasked(liveBody, userMask)
	}
	if !liveOK {
		return nil, false
	}
	pk, bucket := ix.exactPathBucket(method, livePath, n)
	wild := ix.wildBucket(method)
	if len(bucket) == 0 && len(wild) == 0 {
		return nil, true
	}
	cacheKey := pk + "\x00" + maskKey
	ix.mu.Lock()
	epb := ix.exactPrints[cacheKey]
	if epb == nil {
		epb = &exactPrintBucket{
			bySum: make(map[uint64][]indexedPrintEntry, len(bucket)),
		}
		for order, m := range bucket {
			if userMask == nil {
				if sum, ok := plainPrint(m); ok {
					epb.bySum[sum] = append(epb.bySum[sum], indexedPrintEntry{order: order, mock: m})
					continue
				}
			} else {
				r := m.Spec.HTTPReq
				if r != nil && !r.BodyUndecoded && len(m.Noise) == 0 && len(m.Spec.ReqBodyNoise) == 0 && !bodyClock(m.Spec.Clocks) {
					mt := mediaTypeKey(headerValue(r.Header, "Content-Type"))
					if mt != "application/x-www-form-urlencoded" && !strings.HasPrefix(mt, "multipart/") {
						recBytes := recordedBody(r)
						if jsonBodyFlatExactKeys(recBytes, bareKeys) {
							if sum, ok := streamBodyPrintMasked(recBytes, userMask); ok {
								epb.bySum[sum] = append(epb.bySum[sum], indexedPrintEntry{order: order, mock: m})
								continue
							}
						}
					}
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

	hits := epb.bySum[liveSum]
	if len(epb.unprinted) == 0 {
		out := make([]*models.Mock, len(hits))
		for i, e := range hits {
			out[i] = e.mock
		}
		return out, true
	}
	if len(hits) == 0 {
		out := make([]*models.Mock, len(epb.unprinted))
		for i, e := range epb.unprinted {
			out[i] = e.mock
		}
		return out, true
	}
	// Merge hits and unprinted in ascending original bucket order so recorded
	// order is never scrambled.
	out := make([]*models.Mock, 0, len(hits)+len(epb.unprinted))
	i, j := 0, 0
	for i < len(hits) && j < len(epb.unprinted) {
		if hits[i].order <= epb.unprinted[j].order {
			out = append(out, hits[i].mock)
			i++
		} else {
			out = append(out, epb.unprinted[j].mock)
			j++
		}
	}
	for ; i < len(hits); i++ {
		out = append(out, hits[i].mock)
	}
	for ; j < len(epb.unprinted); j++ {
		out = append(out, epb.unprinted[j].mock)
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
	if kind == authid.KindBasic {
		parts := strings.SplitN(trimmed, " ", 2)
		if len(parts) == 2 {
			if dec, err := base64.StdEncoding.DecodeString(strings.TrimSpace(parts[1])); err == nil {
				s := string(dec)
				if colon := strings.IndexByte(s, ':'); colon > 0 {
					user := strings.TrimSpace(s[:colon])
					if user != "" && !authid.IsMasked(user) && (noise == nil || !noise.IsNoisy(user)) {
						return id, kind, "basic:" + user
					}
				}
			}
		}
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

type stagedRouteSlot struct{}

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
		if m == nil || m.Spec.HTTPReq == nil || learnsURL(m) || hasVariables(m) || mockMadeWithPIIMasking(m) || len(m.Noise) > 0 {
			return nil, false
		}
	}
	rawHolder, kept := integrations.Keep(base, stagedRouteSlot{}, func() any {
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
			if learnsURL(m) || hasVariables(m) || mockMadeWithPIIMasking(m) || len(m.Noise) > 0 {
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
		integrations.WhenRestaged(base, stagedRouteSlot{}, func() { holder.clear() })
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
		entries     []*models.Mock
		pos         []int
		useOwned    bool
		getCursorFn func(uint64, string) int
		advCursorFn func(uint64, string, int)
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
	} else {
		pos = look.ix.byPath[key]
		if len(pos) <= 16 || len(look.ix.wild[sieve.method]) > 0 {
			return nil, false, nil
		}
		entries = look.ix.entries
		getCursorFn = look.ix.getFastCursor
		advCursorFn = look.ix.advanceFastCursor
	}
	// Door (b1): live repeat check in O(1).
	bindingStore, testStamp, _ := dynamicValBindingsFor(db)
	liveKey, hasLiveKey := liveCallRepeatKey(input, live)
	if _, hit := bindingStore.lookupLiveAnswer(testStamp, liveKey, hasLiveKey); hit {
		return nil, false, nil
	}
	// Door (b2): check ConsumedInCallView so an exact repeat (read or write)
	// never steals an unused look-alike or binary recording.
	if consumed, oneView := integrations.ConsumedInCallView(db); oneView && len(consumed) > 0 {
		for _, cm := range consumed {
			if cm == nil || cm.Spec.HTTPReq == nil || hasVariables(cm) {
				continue
			}
			if string(cm.Spec.HTTPReq.Method) != input.method || !sieve.mayBe(cm) {
				continue
			}
			if strictFitsMock(ctx, input, live, cm, n) {
				return nil, false, nil
			}
		}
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
	start := 0
	if testStamp != 0 || useOwned {
		start = getCursorFn(testStamp, key)
		if start > len(pos) {
			start = len(pos)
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
			if mockSpent(m.Name) || spent(m) || integrations.InBackground(db, m.Name) {
				if idx == start {
					start = idx + 1
					if testStamp != 0 || useOwned {
						advCursorFn(testStamp, key, start)
					}
				}
				continue
			}
			if mockMadeWithPIIMasking(m) {
				return nil, false, nil
			}
			isOwn := useOwned || own == nil || own(m)
			if !isOwn {
				return nil, false, nil
			}
			if statefulMocks && m.TestModeInfo.Consume == models.ConsumeCursorSaturate {
				if hasSeqView {
					return nil, false, nil
				}
				if hasCursor && cs.MockCursorIndex(servedKeyFor(m, isOwn), 2) > 0 {
					if idx == start {
						start = idx + 1
						if testStamp != 0 || useOwned {
							advCursorFn(testStamp, key, start)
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
			claimCtx := ctx
			if !provenswitch.On() && (input.method == http.MethodGet || input.method == http.MethodHead) {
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
			if idx == start && (testStamp != 0 || useOwned) {
				advCursorFn(testStamp, key, idx+1)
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

	baseOpts := integrations.DynamicValOptions(db, time.Time{})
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

	for idx := start; idx < len(pos); idx++ {
		if (idx-start)&63 == 0 && ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		m := entries[pos[idx]]
		if m == nil || m.Spec.HTTPReq == nil || hasVariables(m) {
			continue
		}
		if mockSpent(m.Name) || spent(m) || integrations.InBackground(db, m.Name) {
			if idx == start {
				start = idx + 1
				if testStamp != 0 || useOwned {
					advCursorFn(testStamp, key, start)
				}
			}
			continue
		}
		if mockMadeWithPIIMasking(m) || len(m.Spec.ReqBodyNoise) > 0 {
			return nil, false, nil
		}
		isOwn := useOwned || own == nil || own(m)
		if !isOwn {
			return nil, false, nil
		}
		if statefulMocks && m.TestModeInfo.Consume == models.ConsumeCursorSaturate {
			if hasSeqView {
				return nil, false, nil
			}
			if hasCursor && cs.MockCursorIndex(servedKeyFor(m, isOwn), 2) > 0 {
				if idx == start {
					start = idx + 1
					if testStamp != 0 || useOwned {
						advCursorFn(testStamp, key, start)
					}
				}
				continue
			}
		}
		if !sameDestination(live, recordedDestination(m)) {
			return nil, false, nil
		}
		cls, maskedUnk, _, _ := classifyLoginDetail(input, m, n)
		if cls != loginSameKnown {
			if !(cls == loginUnknown && maskedUnk) {
				return nil, false, nil
			}
			for _, p := range pos[idx:] {
				bm := entries[p]
				if bm == nil || bm.Spec.HTTPReq == nil {
					continue
				}
				var bnc *util.NoiseChecker
				if len(bm.Noise) > 0 {
					bnc = util.NewNoiseChecker(bm.Noise)
				}
				bid, bkind, _, bpres := primaryLoginIdentityFromHeaders(bm.Spec.HTTPReq.Header, bm.Noise, bnc, n)
				if bpres && bkind != authid.KindUnknown && bid != "" {
					return nil, false, nil
				}
			}
		}
		if !singleFitNoDynamicHeaderRankWorkForMock(input.header, m, n) {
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
		opts := baseOpts
		opts.RecordedAt = recordedTimestampOf(m)
		cand, ok := evalCandidateDynamicDiffs(ctx, input, livePath, liveRawQuery, liveQuery, m, n, diffs, opts, bindings)
		if !ok {
			continue
		}
		if cand.anyUnclear && (cand.anyLiveBound || cand.unclearReason == "recorded value appeared in an earlier or overlapping answer") {
			return nil, false, nil
		}
		if m.TestModeInfo.Lifetime != models.LifetimePerTest && !integrations.StartupCutoffOf(db).IsZero() {
			return nil, false, nil
		}
		claimCtx := ctx
		if !provenswitch.On() && (input.method == http.MethodGet || input.method == http.MethodHead) {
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
		if idx == start && (testStamp != 0 || useOwned) {
			advCursorFn(testStamp, key, idx+1)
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
	return nil, false, nil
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
	cs, hasCursor := mockDb.(integrations.MockCursor)
	exactServing := integrations.ExactServing(mockDb)
	eligible := make([]*models.Mock, 0, min(len(pool), maxLastDoorCandidates))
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
		eligible = append(eligible, m)
		if len(eligible) >= maxLastDoorCandidates {
			break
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
	opts := integrations.DynamicValOptions(mockDb, recordedTimestampOf(candMock))
	var cand dynamicMatchCandidate
	if len(diffs) > 0 {
		var ok bool
		cand, ok = evalCandidateDynamicDiffs(ctx, input, input.url.Path, input.url.RawQuery, input.url.Query(), candMock, n, diffs, opts, bindings)
		if !ok {
			return nil, false, nil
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
	claimCtx := ctx
	if !provenswitch.On() && !isWrite {
		claimCtx = context.WithValue(ctx, keepForRepeatsKey{}, true)
	}
	claimedMock, claimed, claimErr := h.claim(claimCtx, picked, mockDb, nil, nil)
	if claimErr != nil {
		return nil, false, claimErr
	}
	if !claimed {
		return nil, true, nil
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
