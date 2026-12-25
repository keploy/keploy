package http

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/authid"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

const maxCachedRecordedJSONBytes = 64 << 10

type cachedRecordedJSON struct {
	req    *models.HTTPReq
	ptr    uintptr
	length int
	sample [64]byte
	doc    interface{}
	ok     bool
}

var recordedJSONDocs sync.Map // uintptr(*models.HTTPReq) -> *cachedRecordedJSON

// recordedJSONDoc decodes a recorded HTTPReq's JSON body at most once per
// recording while validating that the underlying string bytes have not been
// mutated in place (safe across test fixtures and bounded to 64 KiB).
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
		if c.req == r && c.ptr == ptr && c.length == len(body) && c.sample == sample {
			return c.doc, c.ok
		}
	}
	doc, ok := decodeJSONDoc(recordedBody(r))
	entry := &cachedRecordedJSON{
		req:    r,
		ptr:    ptr,
		length: len(body),
		sample: sample,
		doc:    doc,
		ok:     ok,
	}
	if old, _ := recordedJSONDocs.Swap(addr, entry); old == nil || old.(*cachedRecordedJSON).req != r {
		runtime.AddCleanup(r, func(key uintptr) {
			if cur, ok := recordedJSONDocs.Load(key); ok && cur.(*cachedRecordedJSON).req == nil {
				recordedJSONDocs.CompareAndDelete(key, cur)
			} else if ok {
				// Only remove if this address still points to the collected entry.
				if cur == entry {
					recordedJSONDocs.CompareAndDelete(key, cur)
				}
			}
		}, addr)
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
	// nextUnserved holds the forward-only first-unused cursor per bucket key
	// for sequential look-alike and binary calls within the active test.
	cursorStamp  uint64
	nextUnserved map[string]int
	// exactPrints lazily indexes byMethodPath[pk] by canonical body print
	// (plain or user-body-noise-masked) for O(1) exact-fit lookups.
	exactPrints map[string]*exactPrintBucket
}

type exactPrintBucket struct {
	bySum     map[uint64][]*models.Mock
	unprinted []*models.Mock
}

type dynamicPoolIndexCache struct {
	mu    sync.Mutex
	byDB  map[integrations.MockMemDb]*dynamicPoolBucketIndex
	hooks map[integrations.MockMemDb]bool
}

func (c *dynamicPoolIndexCache) get(mockDb integrations.MockMemDb, pool []*models.Mock, n strictNoise) *dynamicPoolBucketIndex {
	if len(pool) <= 16 {
		return nil
	}
	gen, _ := integrations.StagingGenerationOf(mockDb, models.HTTP)
	urlKey := urlNoiseKey(n.url)
	firstM := pool[0]
	lastM := pool[len(pool)-1]

	c.mu.Lock()
	if c.byDB == nil {
		c.byDB = make(map[integrations.MockMemDb]*dynamicPoolBucketIndex)
		c.hooks = make(map[integrations.MockMemDb]bool)
	}
	if !c.hooks[mockDb] && mockDb != nil {
		c.hooks[mockDb] = true
		if restager, ok := mockDb.(interface{ WhenRestaged(func()) }); ok {
			dbRef := mockDb
			restager.WhenRestaged(func() {
				c.mu.Lock()
				delete(c.byDB, dbRef)
				c.mu.Unlock()
			})
		}
	}
	ix := c.byDB[mockDb]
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
	c.mu.Lock()
	c.byDB[mockDb] = built
	c.mu.Unlock()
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

func (ix *dynamicPoolBucketIndex) getCursor(stamp uint64, bucketKey string) int {
	if ix == nil || bucketKey == "" {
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
	if ix == nil || bucketKey == "" || next <= 0 {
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

func buildUserBodyNoiseMask(n strictNoise) (mask *bodyNoiseMask, maskKey string, ok bool) {
	if n.body.Empty() {
		return nil, "", true
	}
	if len(n.userBodyNoiseRaw) == 0 {
		return nil, "", false
	}
	prefixed := make(map[string][]string, len(n.userBodyNoiseRaw))
	for k, pats := range n.userBodyNoiseRaw {
		if len(pats) > 0 {
			return nil, "", false
		}
		if k == "body" || strings.HasPrefix(k, "body.") {
			prefixed[k] = nil
		} else {
			prefixed["body."+k] = nil
		}
	}
	m, valid := parseBodyNoiseMask(prefixed, false, nil)
	if !valid || m == nil {
		return nil, "", false
	}
	return m, m.key, true
}

// exactPrintCandidates returns the O(1) candidate slice for exact-fit matching
// on (method, livePath, liveBody), lazily building the bucket's body-print
// index once per staging generation.
func (ix *dynamicPoolBucketIndex) exactPrintCandidates(method, livePath string, liveBody []byte, n strictNoise, db integrations.MockMemDb) ([]*models.Mock, bool) {
	if ix == nil || len(liveBody) == 0 || integrations.DeclaresSources(db) {
		return nil, false
	}
	userMask, maskKey, maskOK := buildUserBodyNoiseMask(n)
	if !maskOK {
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
			bySum: make(map[uint64][]*models.Mock, len(bucket)),
		}
		for _, m := range bucket {
			if userMask == nil {
				if sum, ok := plainPrint(m); ok {
					epb.bySum[sum] = append(epb.bySum[sum], m)
					continue
				}
			} else {
				r := m.Spec.HTTPReq
				if r != nil && !r.BodyUndecoded && len(m.Spec.ReqBodyNoise) == 0 && !bodyClock(m.Spec.Clocks) {
					mt := mediaTypeKey(headerValue(r.Header, "Content-Type"))
					if mt != "application/x-www-form-urlencoded" && !strings.HasPrefix(mt, "multipart/") {
						redacted := false
						if len(m.Noise) > 0 {
							k := strictKnown{values: util.NewNoiseChecker(m.Noise)}
							redacted = k.redacted(r.Body)
						}
						if !redacted {
							if sum, ok := streamBodyPrintMasked(recordedBody(r), userMask); ok {
								epb.bySum[sum] = append(epb.bySum[sum], m)
								continue
							}
						}
					}
				}
			}
			epb.unprinted = append(epb.unprinted, m)
		}
		if len(wild) > 0 {
			epb.unprinted = append(epb.unprinted, wild...)
		}
		ix.exactPrints[cacheKey] = epb
	}
	ix.mu.Unlock()

	hits := epb.bySum[liveSum]
	if len(epb.unprinted) == 0 {
		return hits, true
	}
	if len(hits) == 0 {
		return epb.unprinted, true
	}
	out := make([]*models.Mock, 0, len(hits)+len(epb.unprinted))
	out = append(out, hits...)
	out = append(out, epb.unprinted...)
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
			// Normalize differing dynamic path segments to "*" so repeated
			// calls to /v1/orders/<uuid> share one notice key per route shape.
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
		// If the text is clearly masked or noisy, treat as Unknown.
		if authid.IsMasked(trimmed) || (noise != nil && (noise.IsNoisy(trimmed) || noise.IsNoisyWithin(trimmed))) {
			return "", authid.KindUnknown, "unknown"
		}
		// Plain opaque bearer/api-key: hash deterministically without leaking.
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
	if input == nil || m == nil || m.Spec.HTTPReq == nil {
		return loginSameKnown, "", ""
	}
	var nc *util.NoiseChecker
	if len(m.Noise) > 0 {
		nc = util.NewNoiseChecker(m.Noise)
	}
	recID, recKind, recLabel, recPresent := primaryLoginIdentityFromHeaders(m.Spec.HTTPReq.Header, m.Noise, nc, n)
	liveID, liveKind, liveLabel, livePresent := primaryLiveLoginIdentity(input.header, n)
	if !recPresent && !livePresent {
		return loginSameKnown, "", ""
	}
	if !recPresent || !livePresent || recKind == authid.KindUnknown || liveKind == authid.KindUnknown {
		return loginUnknown, recLabel, liveLabel
	}
	if recID == liveID {
		return loginSameKnown, recLabel, liveLabel
	}
	return loginOtherKnown, recLabel, liveLabel
}

// hasMultipleKnownLogins reports whether fits contains at least two distinct
// known login identities (so login ordering applies; with at most one known
// login, Unknown recordings keep their recorded order).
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
// (method, path) and method-level wildcards once per StagingGeneration so
// stagedGroup never scans the full 20,000-mock staged set on every start-up
// or stateful call.
type stagedRouteIndex struct {
	gen          uint64
	byMethodPath map[string][]*models.Mock
	byMethodWild map[string][]*models.Mock
	hasDynamic   bool
}

var stagedRouteCache struct {
	mu    sync.Mutex
	byDB  map[integrations.MockMemDb]*stagedRouteIndex
	hooks map[integrations.MockMemDb]bool
}

func stagedCandidatesForGroup(mockDb integrations.MockMemDb, live []*models.Mock) ([]*models.Mock, bool) {
	if mockDb == nil || len(live) == 0 || live[0] == nil || live[0].Spec.HTTPReq == nil {
		return nil, false
	}
	if integrations.ExactViewVerify.Load() {
		return nil, false
	}
	gen, ok := integrations.StagingGenerationOf(mockDb, models.HTTP)
	if !ok {
		return nil, false
	}
	// If any live mock uses learned URLs, variables, or PII-masked paths,
	// fall back to full stagedOf scan for exact parity.
	for _, m := range live {
		if m == nil || m.Spec.HTTPReq == nil || learnsURL(m) || hasVariables(m) || mockMadeWithPIIMasking(m) || len(m.Noise) > 0 {
			return nil, false
		}
	}
	stagedRouteCache.mu.Lock()
	if stagedRouteCache.byDB == nil {
		stagedRouteCache.byDB = make(map[integrations.MockMemDb]*stagedRouteIndex)
		stagedRouteCache.hooks = make(map[integrations.MockMemDb]bool)
	}
	if !stagedRouteCache.hooks[mockDb] {
		stagedRouteCache.hooks[mockDb] = true
		if restager, ok := mockDb.(interface{ WhenRestaged(func()) }); ok {
			dbRef := mockDb
			restager.WhenRestaged(func() {
				stagedRouteCache.mu.Lock()
				delete(stagedRouteCache.byDB, dbRef)
				stagedRouteCache.mu.Unlock()
			})
		}
	}
	ix := stagedRouteCache.byDB[mockDb]
	stagedRouteCache.mu.Unlock()

	if ix == nil || ix.gen != gen {
		all := stagedOf(mockDb)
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
			pk := method + "\x00" + rp
			built.byMethodPath[pk] = append(built.byMethodPath[pk], m)
		}
		stagedRouteCache.mu.Lock()
		stagedRouteCache.byDB[mockDb] = built
		stagedRouteCache.mu.Unlock()
		ix = built
	}

	method := string(live[0].Spec.HTTPReq.Method)
	recPath, _ := recordedStrictURL(live[0])
	// Verify all live items share the same (method, recPath); if urlNoise
	// matched multiple paths in live, fall back to full scan.
	for _, m := range live[1:] {
		if string(m.Spec.HTTPReq.Method) != method {
			return nil, false
		}
		if rp, _ := recordedStrictURL(m); rp != recPath {
			return nil, false
		}
	}
	bucket := ix.byMethodPath[method+"\x00"+recPath]
	wild := ix.byMethodWild[method]
	if len(wild) == 0 {
		return bucket, true
	}
	out := make([]*models.Mock, 0, len(bucket)+len(wild))
	out = append(out, bucket...)
	out = append(out, wild...)
	return out, true
}

// nonExactStrictIndexCache caches a strictIndex per (base, OutsidePoolRevision,
// urlNoiseKey) for SetExactMatching stores without an installed exactView, so
// repeated calls skip per-call GetPerTestMocksInWindow / GetSessionMocks /
// filterHTTPPrimary scans while automatically invalidating on any mutation.
type nonExactStrictIndexCache struct {
	mu    sync.Mutex
	byDB  map[integrations.MockMemDb]*nonExactStrictEntry
	hooks map[integrations.MockMemDb]bool
}

type nonExactStrictEntry struct {
	rev    uint64
	urlKey string
	ix     *strictIndex
}

func (c *nonExactStrictIndexCache) of(base, db integrations.MockMemDb, n strictNoise) (*strictIndex, bool) {
	if base == nil || db == nil {
		return nil, false
	}
	rev, ok := integrations.OutsidePoolRevision(db, models.HTTP)
	if !ok {
		return nil, false
	}
	urlKey := urlNoiseKey(n.url)
	c.mu.Lock()
	if c.byDB == nil {
		c.byDB = make(map[integrations.MockMemDb]*nonExactStrictEntry)
		c.hooks = make(map[integrations.MockMemDb]bool)
	}
	if !c.hooks[base] {
		c.hooks[base] = true
		if restager, ok := base.(interface{ WhenRestaged(func()) }); ok {
			bRef := base
			restager.WhenRestaged(func() {
				c.mu.Lock()
				delete(c.byDB, bRef)
				c.mu.Unlock()
			})
		}
	}
	if ent := c.byDB[base]; ent != nil && ent.rev == rev && ent.urlKey == urlKey {
		ix := ent.ix
		c.mu.Unlock()
		return ix, true
	}
	c.mu.Unlock()

	perTest, session, _, err := storeReads(db)
	if err != nil {
		return nil, false
	}
	afterRev, afterOK := integrations.OutsidePoolRevision(db, models.HTTP)
	if !afterOK || afterRev != rev {
		return nil, false
	}
	gen, _ := integrations.StagingGenerationOf(db, models.HTTP)
	built := buildStrictIndex(gen, perTest, session, n)
	c.mu.Lock()
	c.byDB[base] = &nonExactStrictEntry{rev: rev, urlKey: urlKey, ix: built}
	c.mu.Unlock()
	return built, true
}

// strictIndexedDynamicOrBinaryFast answers large homogeneous dynamic or binary
// route buckets directly from the cached strictIndex (or strictOwned under
// ExactServing) without re-reading the full store trees on every call. Door
// order is preserved: exact fits already ran, live repeats and exact background
// recordings are checked first, and any ambiguous or non-matching call falls
// through to the full matchCascade path.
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
	// Door (b): live repeat check in O(1).
	bindingStore, testStamp, _ := dynamicValBindingsFor(db)
	liveKey, hasLiveKey := liveCallRepeatKey(input, live)
	if _, hit := bindingStore.lookupLiveAnswer(testStamp, liveKey, hasLiveKey); hit {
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

	cs, hasCursor := db.(integrations.MockCursor)
	start := getCursorFn(testStamp, key)
	if start > len(pos) {
		start = len(pos)
	}

	if liveIsBinary {
		for idx := start; idx < len(pos); idx++ {
			if (idx-start)&63 == 0 && ctx.Err() != nil {
				return nil, false, ctx.Err()
			}
			m := entries[pos[idx]]
			if m == nil || m.Spec.HTTPReq == nil || hasVariables(m) || mockMadeWithPIIMasking(m) {
				continue
			}
			if mockSpent(m.Name) || spent(m) || integrations.InBackground(db, m.Name) {
				if idx == start {
					start = idx + 1
					advCursorFn(testStamp, key, start)
				}
				continue
			}
			isOwn := useOwned || own == nil || own(m)
			if !(isOwn || (!integrations.ExactServing(db) && m.TestModeInfo.Lifetime == models.LifetimePerTest)) {
				continue
			}
			if statefulMocks && m.TestModeInfo.Consume == models.ConsumeCursorSaturate && hasCursor {
				if cs.MockCursorIndex(servedKeyFor(m, isOwn), 2) > 0 {
					if idx == start {
						start = idx + 1
						advCursorFn(testStamp, key, start)
					}
					continue
				}
			}
			if !sameDestination(live, recordedDestination(m)) {
				continue
			}
			if cls, _, _ := classifyLoginForMock(input, m, n); cls == loginOtherKnown {
				continue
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
			advCursorFn(testStamp, key, idx+1)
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
	livePath := input.url.Path
	liveRawQuery := input.url.RawQuery
	liveQuery := input.url.Query()

	for idx := start; idx < len(pos); idx++ {
		if (idx-start)&63 == 0 && ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		m := entries[pos[idx]]
		if m == nil || m.Spec.HTTPReq == nil || hasVariables(m) || mockMadeWithPIIMasking(m) {
			continue
		}
		if mockSpent(m.Name) || spent(m) || integrations.InBackground(db, m.Name) {
			if idx == start {
				start = idx + 1
				advCursorFn(testStamp, key, start)
			}
			continue
		}
		isOwn := useOwned || own == nil || own(m)
		if !(isOwn || (!integrations.ExactServing(db) && m.TestModeInfo.Lifetime == models.LifetimePerTest)) {
			continue
		}
		if statefulMocks && m.TestModeInfo.Consume == models.ConsumeCursorSaturate && hasCursor {
			if cs.MockCursorIndex(servedKeyFor(m, isOwn), 2) > 0 {
				if idx == start {
					start = idx + 1
					advCursorFn(testStamp, key, start)
				}
				continue
			}
		}
		if !sameDestination(live, recordedDestination(m)) {
			continue
		}
		if cls, _, _ := classifyLoginForMock(input, m, n); cls == loginOtherKnown {
			continue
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
		if !(m.TestModeInfo.Lifetime == models.LifetimePerTest || integrations.StartupCutoffOf(db).IsZero()) {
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
		advCursorFn(testStamp, key, idx+1)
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
					h.Logger.Info("HTTP replay notice: served recording on unclear dynamic request value (reported once per route; values omitted)",
						zap.String("route", route),
						zap.String("mock", claimedMock.Name),
						zap.String("field", cand.unclearField),
						zap.String("reason", cand.unclearReason),
						zap.Strings("fields", cand.fields))
				}
			} else if pairsTracker.EmitNoticeOnce("dynamicval_app_minted:" + route) {
				h.Logger.Info("HTTP replay notice: served recording matching app-minted dynamic request values (reported once per route; values omitted)",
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

// suppress unused url import check if needed
var _ url.Values

const maxLastDoorCandidates = 256

// strictLastDoorServe is the final safety gate before a refusal: it asks the
// released HTTP selection (SchemaMatch + PerformFuzzyMatch) which unused
// recording currently offered by the store it would have picked, and then runs
// that single pair through the closed-list judge (strictDiff +
// evalCandidateDynamicDiffs). Only a closed-list reason refuses; if no closed
// reason applies, the recording is served with one route-scoped notice.
func (h *HTTP) strictLastDoorServe(
	ctx context.Context,
	input *req,
	live destination,
	pool []*models.Mock,
	own func(*models.Mock) bool,
	mockDb integrations.MockMemDb,
	n strictNoise,
	statefulMocks bool,
) (served *models.Mock, retry bool, err error) {
	if input == nil || input.url == nil || len(pool) == 0 || isDryMatch(ctx) {
		return nil, false, nil
	}
	cs, hasCursor := mockDb.(integrations.MockCursor)
	isWrite := input.method != http.MethodGet && input.method != http.MethodHead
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
		if !isOwn && m.TestModeInfo.Lifetime == models.LifetimePerTest && integrations.ExactServing(mockDb) {
			continue
		}
		if isWrite && statefulMocks && m.TestModeInfo.Consume == models.ConsumeCursorSaturate && hasCursor {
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
	diffs := strictDiff(ctx, input, live, candMock, n)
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
	claimCtx := ctx
	if !provenswitch.On() && !isWrite {
		claimCtx = context.WithValue(ctx, keepForRepeatsKey{}, true)
	}
	claimedMock, claimed, claimErr := h.claim(claimCtx, candMock, mockDb, nil, nil)
	if claimErr != nil {
		return nil, false, claimErr
	}
	if !claimed {
		return nil, true, nil
	}
	if statefulMocks && candMock.TestModeInfo.Consume == models.ConsumeCursorSaturate && hasCursor {
		isOwn := own == nil || own(candMock)
		cs.AdvanceMockCursor(servedKeyFor(candMock, isOwn), 0, 2)
	}
	if bindingStore != nil && len(cand.pairs) > 0 {
		bindingStore.record(testStamp, cand.pairs)
	}
	if len(cand.pairs) > 0 && claimedMock != nil {
		claimedMock, _ = applyDynamicEchoes(h.Logger, claimedMock, cand.pairs)
	}
	if claimedMock != nil {
		liveKey, hasLiveKey := liveCallRepeatKey(input, live)
		bindingStore.recordLookalikeAnswer(testStamp, candMock.Name, liveKey, hasLiveKey, candMock, claimedMock, cand.pairs)
	}
	if h.Logger != nil && claimedMock != nil {
		if pairs := h.headerPreferencePairsFor(mockDb); pairs != nil {
			route := noticeRouteKey(input, claimedMock)
			if pairs.EmitNoticeOnce("last_door:" + route) {
				h.Logger.Info("HTTP replay notice: served recording through released-selection fallback after closed-list check (reported once per route)",
					zap.String("route", route),
					zap.String("mock", claimedMock.Name))
			}
		}
	}
	return claimedMock, false, nil
}
