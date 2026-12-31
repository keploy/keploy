package http

import (
	"context"
	"hash/fnv"
	"net/netip"
	"net/url"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"
	"weak"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

const (
	piiMetadataKey         = "keployPII"
	piiFieldsMetadataKey   = "keployPIIFields"
	piiNoiseMetadataKey    = "keployPIINoise"
	piiUnmaskedMetadataKey = "keployPIIUnmasked"
	redactionMetadataKey   = "keployRedaction"

	httpMockMaskFlagPII      uint8 = 1 << 0
	httpMockMaskFlagReqNoise uint8 = 1 << 1
	httpMockMaskCacheMax           = 65536
)

var (
	httpMockMaskCachePtr  atomic.Pointer[sync.Map]
	httpMockMaskCacheSize atomic.Int64
)

func init() {
	httpMockMaskCachePtr.Store(&sync.Map{})
}

func httpMockMaskFingerprint(m *models.Mock) [2]uint64 {
	h1 := fnv.New64a()
	h2 := fnv.New64()
	writePair := func(s string) {
		_, _ = h1.Write([]byte(s))
		_, _ = h1.Write([]byte{0})
		_, _ = h2.Write([]byte(s))
		_, _ = h2.Write([]byte{1})
	}
	writePair(m.Name)
	writePair(strconv.Itoa(len(m.Noise)))
	for _, pat := range m.Noise {
		writePair(pat)
	}
	if len(m.Spec.Metadata) > 0 {
		writePair(m.Spec.Metadata[piiMetadataKey])
		writePair(m.Spec.Metadata[piiFieldsMetadataKey])
		writePair(m.Spec.Metadata[redactionMetadataKey])
		writePair(m.Spec.Metadata[piiNoiseMetadataKey])
		writePair(m.Spec.Metadata[piiUnmaskedMetadataKey])
	}
	if m.HasSpilledResponse() {
		writePair("spilled:1")
	} else {
		writePair("spilled:0")
	}
	if r := m.Spec.HTTPReq; r != nil {
		writePair(string(r.Method))
		writePair(r.URL)
		if len(r.URLParams) > 0 {
			pkeys := make([]string, 0, len(r.URLParams))
			for k := range r.URLParams {
				pkeys = append(pkeys, k)
			}
			sort.Strings(pkeys)
			for _, k := range pkeys {
				writePair(k)
				writePair(r.URLParams[k])
			}
		}
		writePair(strconv.Itoa(len(r.Body)))
		writePair(r.Body)
		if len(r.Header) > 0 {
			keys := make([]string, 0, len(r.Header))
			for k := range r.Header {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				writePair(k)
				writePair(r.Header[k])
			}
		}
	}
	if resp := m.Spec.HTTPResp; resp != nil {
		writePair(strconv.Itoa(resp.StatusCode))
		writePair(strconv.Itoa(len(resp.Body)))
		if len(resp.Body) <= 256 {
			writePair(resp.Body)
		} else {
			writePair(resp.Body[:128])
			writePair(resp.Body[len(resp.Body)-128:])
		}
	}
	return [2]uint64{h1.Sum64(), h2.Sum64()}
}

// httpMockAnchoredNoiseHitsRequest reports whether any anchored ^...$ pattern
// in m.Noise matches m.Spec.HTTPReq's URL, URLParams, or Body (ignoring
// request login headers such as Authorization and ignoring HTTPResp). Used
// when Spec.Metadata has no PII/redaction stamp (e.g. URL redaction tests or
// bearer-token-only Noise).
func httpMockAnchoredNoiseHitsRequest(m *models.Mock, anchored []string) bool {
	if m == nil || m.Spec.HTTPReq == nil || len(anchored) == 0 {
		return false
	}
	r := m.Spec.HTTPReq
	nc := util.NewNoiseChecker(anchored)
	if nc == nil {
		return false
	}
	if r.URL != "" {
		if nc.IsNoisyWithin(r.URL) {
			return true
		}
		if u, err := url.Parse(r.URL); err == nil && u != nil {
			if u.Path != "" && nc.IsNoisyWithin(u.Path) {
				return true
			}
			for _, vals := range u.Query() {
				for _, v := range vals {
					if v != "" && nc.IsNoisyWithin(v) {
						return true
					}
				}
			}
		}
	}
	for _, v := range r.URLParams {
		if v != "" && nc.IsNoisyWithin(v) {
			return true
		}
	}
	if r.Body != "" && nc.IsNoisyWithin(r.Body) {
		return true
	}
	return false
}

// httpMockMaskFlags evaluates and memoizes (hasPIIMasks, hasReqNoise) per
// recording fingerprint using a strictly bounded value-keyed map (zero
// *models.Mock pointers retained), so hot call-time loops evaluate each
// recording at most once across all concurrent callers.
func httpMockMaskFlags(m *models.Mock) (bool, bool) {
	if m == nil {
		return false, false
	}
	if len(m.Noise) == 0 {
		md := m.Spec.Metadata
		if len(md) == 0 || (md[piiMetadataKey] == "" && md[piiFieldsMetadataKey] == "" &&
			md[redactionMetadataKey] == "" && md[piiNoiseMetadataKey] == "" && md[piiUnmaskedMetadataKey] == "") {
			return false, false
		}
	}
	fp := httpMockMaskFingerprint(m)
	cache := httpMockMaskCachePtr.Load()
	if v, ok := cache.Load(fp); ok {
		flags := v.(uint8)
		return flags&httpMockMaskFlagPII != 0, flags&httpMockMaskFlagReqNoise != 0
	}
	rpm := mocknoise.NewRequestPlaceMatcher(m)
	hasPII := rpm.HasRequestMask()
	if hasPII && len(m.Spec.ReqBodyNoise) == 0 && strings.TrimSpace(m.Spec.Metadata[redactionMetadataKey]) == "" &&
		httpPIIFieldsAllResponseOnly(m, m.Spec.Metadata[piiFieldsMetadataKey]) {
		hasPII = false
	}
	hasReqNoise := false
	if len(m.Noise) > 0 {
		var anchored []string
		for _, raw := range m.Noise {
			pat := strings.TrimSpace(raw)
			if pat == "" {
				continue
			}
			lk := strings.ToLower(pat)
			if strings.HasPrefix(lk, "header.") || strings.HasPrefix(lk, "response.") || strings.HasPrefix(lk, "resp.") {
				continue
			}
			if len(pat) >= 3 && pat[0] == '^' && pat[len(pat)-1] == '$' {
				anchored = append(anchored, pat)
				continue
			}
			hasReqNoise = true
			break
		}
		if !hasReqNoise && len(anchored) > 0 {
			hasReqNoise = httpMockAnchoredNoiseHitsRequest(m, anchored)
		}
	}
	var flags uint8
	if hasPII {
		flags |= httpMockMaskFlagPII
	}
	if hasReqNoise {
		flags |= httpMockMaskFlagReqNoise
	}
	if _, loaded := cache.LoadOrStore(fp, flags); !loaded {
		if httpMockMaskCacheSize.Add(1) > httpMockMaskCacheMax {
			if httpMockMaskCachePtr.CompareAndSwap(cache, &sync.Map{}) {
				httpMockMaskCacheSize.Store(0)
			}
		}
	}
	return hasPII, hasReqNoise
}

// httpPIIFieldsAllResponseOnly reports whether every entry in keployPIIFields
// is a literal unprefixed HTTP/1.1 "response.*" place (never "resp." or
// "http.response.") and no Noise pattern matches the recorded request.
func httpPIIFieldsAllResponseOnly(m *models.Mock, raw string) bool {
	if m == nil || strings.TrimSpace(raw) == "" {
		return false
	}
	var anchored []string
	for _, rawPat := range m.Noise {
		pat := strings.TrimSpace(rawPat)
		if pat == "" {
			continue
		}
		lk := strings.ToLower(pat)
		if strings.HasPrefix(lk, "header.") || strings.HasPrefix(lk, "response.") || strings.HasPrefix(lk, "resp.") {
			continue
		}
		if len(pat) >= 3 && pat[0] == '^' && pat[len(pat)-1] == '$' {
			anchored = append(anchored, pat)
			continue
		}
		return false
	}
	if len(anchored) > 0 && httpMockAnchoredNoiseHitsRequest(m, anchored) {
		return false
	}
	seen := false
	for _, part := range strings.Split(raw, ",") {
		entry := strings.ToLower(strings.TrimSpace(part))
		if entry == "" {
			return false
		}
		if entry == "and more" || entry == "a field" || entry == "unknown" ||
			strings.Contains(entry, "...") || strings.Contains(entry, "\u2026") {
			return false
		}
		if colon := strings.IndexByte(entry, ':'); colon >= 0 {
			entry = strings.TrimSpace(entry[colon+1:])
			if entry == "" {
				return false
			}
		}
		if strings.ContainsAny(entry, " \t\r\n*?[]()\\") {
			return false
		}
		if !strings.HasPrefix(entry, "response.") || len(entry) <= len("response.") {
			return false
		}
		seen = true
	}
	return seen
}

// httpPIIFieldsAllSpecificNamedPlaces reports whether every entry in a
// keployPIIFields metadata list is a non-truncated, concrete named HTTP place
// (never a bare kind, bare protocol, bare envelope such as "request.body", or
// wildcard/indexed expression) AND every request-side entry is actually
// recognized as masked by rpm.IsPlaceMasked. Answer-only entries must begin
// literally with "response." without any protocol prefix (never
// "http.response." or "resp.") and are accepted only when no anchored m.Noise
// pattern matches the recorded request.
func httpPIIFieldsAllSpecificNamedPlaces(m *models.Mock, raw string, rpm *mocknoise.RequestPlaceMatcher) bool {
	if rpm == nil || strings.TrimSpace(raw) == "" {
		return false
	}
	parts := strings.Split(raw, ",")
	seenValid := false
	reqNoiseChecked := false
	reqHasAnchoredNoise := false
	for _, part := range parts {
		entry := strings.ToLower(strings.TrimSpace(part))
		if entry == "" {
			return false
		}
		if entry == "and more" || entry == "a field" || entry == "unknown" ||
			strings.Contains(entry, "...") || strings.Contains(entry, "\u2026") {
			return false
		}
		if colon := strings.IndexByte(entry, ':'); colon >= 0 {
			entry = strings.TrimSpace(entry[colon+1:])
			if entry == "" {
				return false
			}
		}
		if strings.ContainsAny(entry, " \t\r\n*?[]()\\") {
			return false
		}
		if strings.HasPrefix(entry, "response.") {
			rest := strings.TrimPrefix(entry, "response.")
			if rest == "" {
				return false
			}
			if !reqNoiseChecked {
				reqNoiseChecked = true
				var anchored []string
				for _, np := range m.Noise {
					p := strings.TrimSpace(np)
					if len(p) >= 3 && p[0] == '^' && p[len(p)-1] == '$' {
						anchored = append(anchored, p)
					}
				}
				if len(anchored) > 0 {
					reqHasAnchoredNoise = httpMockAnchoredNoiseHitsRequest(m, anchored)
				}
			}
			if reqHasAnchoredNoise {
				return false
			}
			seenValid = true
			continue
		}
		entry = strings.TrimPrefix(entry, "http.")
		entry = strings.TrimPrefix(entry, "request.")
		entry = strings.TrimPrefix(entry, "req.")
		var canonical string
		switch {
		case strings.HasPrefix(entry, "body."):
			sub := strings.TrimPrefix(entry, "body.")
			if sub == "" || strings.HasPrefix(sub, ".") || strings.HasSuffix(sub, ".") {
				return false
			}
			canonical = "body." + sub
		case strings.HasPrefix(entry, "url.query."):
			sub := strings.TrimPrefix(entry, "url.query.")
			if sub == "" || strings.HasPrefix(sub, ".") || strings.HasSuffix(sub, ".") {
				return false
			}
			canonical = "query." + sub
		case strings.HasPrefix(entry, "query."):
			sub := strings.TrimPrefix(entry, "query.")
			if sub == "" || strings.HasPrefix(sub, ".") || strings.HasSuffix(sub, ".") {
				return false
			}
			canonical = "query." + sub
		case strings.HasPrefix(entry, "header."):
			sub := strings.TrimPrefix(entry, "header.")
			if sub == "" || strings.HasPrefix(sub, ".") || strings.HasSuffix(sub, ".") {
				return false
			}
			canonical = "header." + sub
		case strings.HasPrefix(entry, "headers."):
			sub := strings.TrimPrefix(entry, "headers.")
			if sub == "" || strings.HasPrefix(sub, ".") || strings.HasSuffix(sub, ".") {
				return false
			}
			canonical = "header." + sub
		default:
			// Reject bare protocols ("http", "generic"), bare kinds ("email"),
			// bare envelopes ("body", "query", "header", "path", "url.path"),
			// and any other non-specific token that IsPlaceMasked cannot tie
			// to a concrete HTTP slot.
			return false
		}
		if !rpm.IsPlaceMasked(canonical, "") {
			return false
		}
		seenValid = true
	}
	return seenValid
}

// httpMockCanIndexPerPlace reports whether HTTP/1.1's named-field indexers
// (scalar ShapeBucketIndex and array httpArrayRouteIndex) may classify
// individual places via mocknoise.RequestPlaceMatcher.IsPlaceMasked while
// keeping unmasked sibling identity fields (such as customer / customer_id)
// O(1)-indexed and quick-refused.
//
// Returns (nil, true) when m carries no request mask metadata at all (plain or
// bare keployPII stamp). Returns (rpm, true) when m is neither blanked nor
// dropped, has no non-anchored request field-path noise, and either
// rpm.AllowsPerPlaceIndexing() holds OR keployPIIFields names only concrete,
// non-truncated HTTP places recognized by rpm.IsPlaceMasked without
// keployRedaction. Returns (rpm, false) when the whole recording must fail
// closed into the coalesced shared pass.
type httpPerPlaceCacheEntry struct {
	mock       weak.Pointer[models.Mock]
	req        weak.Pointer[models.HTTPReq]
	metaHash   uint64
	rpm        *mocknoise.RequestPlaceMatcher
	perPlaceOK bool
}

type httpPerPlaceCleanupKey struct {
	addr uintptr
	mock weak.Pointer[models.Mock]
}

var httpPerPlaceCache sync.Map // uintptr -> *httpPerPlaceCacheEntry

func httpPerPlaceMetaHash(m *models.Mock) uint64 {
	h := fnv.New64a()
	write := func(s string) {
		_, _ = h.Write([]byte(s))
		_, _ = h.Write([]byte{0})
	}
	write(strconv.Itoa(len(m.Noise)))
	for _, p := range m.Noise {
		write(p)
	}
	write(strconv.Itoa(len(m.Spec.ReqBodyNoise)))
	if len(m.Spec.Metadata) > 0 {
		write(m.Spec.Metadata[piiMetadataKey])
		write(m.Spec.Metadata[piiFieldsMetadataKey])
		write(m.Spec.Metadata[redactionMetadataKey])
		write(m.Spec.Metadata[piiNoiseMetadataKey])
		write(m.Spec.Metadata[piiUnmaskedMetadataKey])
	}
	if r := m.Spec.HTTPReq; r != nil {
		write(r.URL)
		write(strconv.Itoa(len(r.Body)))
	}
	return h.Sum64()
}

func httpMockCanIndexPerPlace(m *models.Mock) (*mocknoise.RequestPlaceMatcher, bool) {
	if m == nil {
		return nil, true
	}
	md := m.Spec.Metadata
	if len(m.Noise) == 0 && (len(md) == 0 || (md[piiMetadataKey] == "" && md[piiFieldsMetadataKey] == "" &&
		md[redactionMetadataKey] == "" && md[piiNoiseMetadataKey] == "" && md[piiUnmaskedMetadataKey] == "")) {
		return nil, true
	}
	addr := uintptr(unsafe.Pointer(m))
	mh := httpPerPlaceMetaHash(m)
	if v, ok := httpPerPlaceCache.Load(addr); ok {
		e := v.(*httpPerPlaceCacheEntry)
		if e.mock.Value() == m && e.req.Value() == m.Spec.HTTPReq && e.metaHash == mh {
			return e.rpm, e.perPlaceOK
		}
	}
	rpm, perPlaceOK := computeHTTPMockCanIndexPerPlace(m, md)
	wm := weak.Make(m)
	entry := &httpPerPlaceCacheEntry{
		mock:       wm,
		req:        weak.Make(m.Spec.HTTPReq),
		metaHash:   mh,
		rpm:        rpm,
		perPlaceOK: perPlaceOK,
	}
	prev, loaded := httpPerPlaceCache.LoadOrStore(addr, entry)
	needCleanup := !loaded
	if loaded {
		httpPerPlaceCache.Store(addr, entry)
		if prev.(*httpPerPlaceCacheEntry).mock != wm {
			needCleanup = true
		}
	}
	if needCleanup {
		runtime.AddCleanup(m, func(k httpPerPlaceCleanupKey) {
			if cur, ok := httpPerPlaceCache.Load(k.addr); ok && cur.(*httpPerPlaceCacheEntry).mock == k.mock {
				httpPerPlaceCache.Delete(k.addr)
			}
		}, httpPerPlaceCleanupKey{addr: addr, mock: wm})
	}
	return rpm, perPlaceOK
}

func computeHTTPMockCanIndexPerPlace(m *models.Mock, md map[string]string) (*mocknoise.RequestPlaceMatcher, bool) {
	for _, raw := range m.Noise {
		pat := strings.TrimSpace(raw)
		if pat == "" {
			continue
		}
		lk := strings.ToLower(pat)
		if strings.HasPrefix(lk, "header.") || strings.HasPrefix(lk, "response.") || strings.HasPrefix(lk, "resp.") {
			continue
		}
		if len(pat) >= 3 && pat[0] == '^' && pat[len(pat)-1] == '$' {
			continue
		}
		return nil, false
	}
	rpm := mocknoise.NewRequestPlaceMatcher(m)
	if !rpm.HasRequestMask() {
		return nil, true
	}
	if rpm.IsWholeRequestUnclear() {
		return rpm, false
	}
	if rpm.AllowsPerPlaceIndexing() {
		return rpm, true
	}
	if len(m.Spec.ReqBodyNoise) == 0 && strings.TrimSpace(md[redactionMetadataKey]) == "" {
		rawFields := strings.TrimSpace(md[piiFieldsMetadataKey])
		if httpPIIFieldsAllSpecificNamedPlaces(m, rawFields, rpm) {
			return rpm, true
		}
	}
	return rpm, false
}

// httpMockPerPlaceNoiseChecker builds a NoiseChecker for m.Noise when present
// so login-header hashing skips masked Authorization/secret header values.
func httpMockPerPlaceNoiseChecker(m *models.Mock) *util.NoiseChecker {
	if m == nil || len(m.Noise) == 0 {
		return nil
	}
	return util.NewNoiseChecker(m.Noise)
}

// mockMadeWithPIIMasking reports whether m carries PII/redaction mask metadata
// (never triggered by a bare keployPII stamp).
func mockMadeWithPIIMasking(m *models.Mock) bool {
	hasPII, _ := httpMockMaskFlags(m)
	return hasPII
}

// httpMockHasRequestNoise reports whether m.Noise can affect request matching.
// Header-only and response-only field paths are ignored, and anchored exact
// value masks (^...$ written by PII masking or secret redaction) return true
// only when they actually match a value in the request.
func httpMockHasRequestNoise(m *models.Mock) bool {
	_, hasReqNoise := httpMockMaskFlags(m)
	return hasReqNoise
}

// httpMockNoiseCoversField reports whether m.Noise explicitly names fieldPath
// as a body/query field path (e.g. "body.email" or "email", not an anchored
// ^...$ value pattern).
func httpMockNoiseCoversField(noise []string, fieldPath string) bool {
	if len(noise) == 0 || fieldPath == "" {
		return false
	}
	target := strings.ToLower(strings.TrimSpace(fieldPath))
	bare := strings.TrimPrefix(target, "body.")
	bare = strings.TrimPrefix(bare, "query.")
	for _, raw := range noise {
		pat := strings.TrimSpace(raw)
		if pat == "" || (len(pat) >= 3 && pat[0] == '^' && pat[len(pat)-1] == '$') {
			continue
		}
		lp := strings.ToLower(pat)
		if lp == target || lp == bare || lp == "body."+bare || lp == "body" {
			return true
		}
		lpBare := strings.TrimPrefix(lp, "body.")
		if strings.HasPrefix(bare, lpBare+".") || strings.HasPrefix(bare, lpBare+"[") {
			return true
		}
	}
	return false
}

func anyMockMayHaveMaskedURL(pool []*models.Mock) bool {
	for _, m := range pool {
		if mockMayHaveMaskedURL(m) {
			return true
		}
	}
	return false
}

// mockMayHaveMaskedURL reports whether m was recorded with PII masking that
// may have altered its URL path or query. Real recorder labels use the form
// "<kind>: <place>" (for example "phone: request.url" or
// "email: request.header.X"), so this fails open (returns true) unless every
// listed entry is a known non-URL location.
func mockMayHaveMaskedURL(m *models.Mock) bool {
	if m == nil || !models.MockHasPIIMaskedValues(m) || !mockMadeWithPIIMasking(m) {
		return false
	}
	fields := strings.TrimSpace(m.Spec.Metadata[piiFieldsMetadataKey])
	if fields == "" {
		if m.Spec.HTTPReq != nil && len(m.Noise) > 0 {
			nc := util.NewNoiseChecker(m.Noise)
			if nc != nil && !nc.IsNoisyWithin(m.Spec.HTTPReq.URL) {
				return false
			}
		}
		return true
	}
	sawEntry := false
	for _, part := range strings.Split(fields, ",") {
		f := strings.ToLower(strings.TrimSpace(part))
		if f == "" {
			continue
		}
		sawEntry = true
		if strings.Contains(f, "...") || strings.Contains(f, "\u2026") || strings.Contains(f, "and more") || f == "a field" {
			return true
		}
		if idx := strings.IndexByte(f, ':'); idx >= 0 {
			f = strings.TrimSpace(f[idx+1:])
		}
		if !isKnownNonURLPIIField(f) {
			return true
		}
	}
	return !sawEntry
}

func isKnownNonURLPIIField(f string) bool {
	return f == "request.header" || strings.HasPrefix(f, "request.header.") ||
		f == "request.body" || strings.HasPrefix(f, "request.body.") ||
		f == "request.form" || strings.HasPrefix(f, "request.form.") ||
		f == "response" || strings.HasPrefix(f, "response.") ||
		f == "header" || strings.HasPrefix(f, "header.") ||
		f == "body" || strings.HasPrefix(f, "body.") ||
		f == "resp" || strings.HasPrefix(f, "resp.")
}

// strictMaskedPathUniqueFits runs ONLY after the strict pass finds zero fits
// and considers unused recordings with 0 URL differences FIRST, then unused
// PII-masked recordings where ONE proven-masked path segment OR ONE
// proven-masked query parameter value differs and everything else (method,
// headers, body, clocks, all other segments and query params) matches
// strictly. Multiple unused look-alike recordings are served in recorded order
// with one per-set notice.
func strictMaskedPathUniqueFits(ctx context.Context, input *req, live destination, pool []*models.Mock, own func(*models.Mock) bool, mockDb integrations.MockMemDb, n strictNoise) ([]*models.Mock, bool, error) {
	fits, _, ok, err := strictMaskedPathUniqueFitsWithZero(ctx, input, live, pool, own, mockDb, n)
	return fits, ok, err
}

func strictMaskedPathUniqueFitsWithZero(ctx context.Context, input *req, live destination, pool []*models.Mock, own func(*models.Mock) bool, mockDb integrations.MockMemDb, n strictNoise) ([]*models.Mock, bool, bool, error) {
	if input == nil || input.url == nil {
		return nil, false, false, nil
	}
	seen := make(map[*models.Mock]struct{}, len(pool))
	var zeroOwn, zeroOther, oneOwn, oneOther []*models.Mock
	for _, m := range pool {
		if ctx.Err() != nil {
			return nil, false, false, ctx.Err()
		}
		if m == nil || m.Spec.HTTPReq == nil {
			continue
		}
		if integrations.BorrowedByChangedCall(mockDb, m.Name, dynamicval.VerdictUnclear) || skipLaterPauseConcurrentHTTPWrite(mockDb, input, m) {
			continue
		}
		if _, dup := seen[m]; dup {
			continue
		}
		seen[m] = struct{}{}
		isOwn := own != nil && own(m)
		matched, urlDiffs := strictMaskedPathMatchLevel(ctx, input, live, m, isOwn, mockDb, n)
		if !matched {
			continue
		}
		if urlDiffs == 0 {
			if isOwn {
				zeroOwn = append(zeroOwn, m)
			} else {
				zeroOther = append(zeroOther, m)
			}
			continue
		}
		if isOwn {
			oneOwn = append(oneOwn, m)
		} else {
			oneOther = append(oneOther, m)
		}
	}
	var active []*models.Mock
	zeroDiff := false
	switch {
	case len(zeroOwn) > 0:
		active = zeroOwn
		zeroDiff = true
	case len(zeroOther) > 0:
		active = zeroOther
		zeroDiff = true
	case len(oneOwn) > 0:
		active = oneOwn
	case len(oneOther) > 0:
		active = oneOther
	default:
		return nil, false, false, nil
	}
	// Same host always comes first: narrow to same-host fits whenever any exist
	// so two PII-masked recordings on different hosts do not falsely collide.
	if sameHost, _ := partitionByDest(active, live); len(sameHost) > 0 {
		active = sameHost
	}
	if len(active) > 1 {
		sort.SliceStable(active, func(i, j int) bool {
			return recordedBefore(active[i], active[j])
		})
	}
	return active, zeroDiff, true, nil
}

func strictMaskedPathMatchesMockWithStore(ctx context.Context, input *req, live destination, m *models.Mock, isOwn bool, mockDb integrations.MockMemDb, n strictNoise) bool {
	matched, _ := strictMaskedPathMatchLevel(ctx, input, live, m, isOwn, mockDb, n)
	return matched
}

func strictMaskedPathMatchLevel(ctx context.Context, input *req, live destination, m *models.Mock, isOwn bool, mockDb integrations.MockMemDb, n strictNoise) (bool, int) {
	if input == nil || input.url == nil || m == nil || m.Spec.HTTPReq == nil {
		return false, 0
	}
	r := m.Spec.HTTPReq
	if string(r.Method) != input.method {
		return false, 0
	}
	if len(strictDestinationDiff(live, m)) > 0 {
		return false, 0
	}
	recPath, recQuery := recordedStrictURL(m)
	livePath, liveQuery := input.url.Path, input.url.Query()

	pathSegDiffs, pathSameShape, diffSegIdx, diffRecSeg, diffLiveSeg := countMaskedPathSegmentDiffs(recPath, livePath, n.url)
	if !pathSameShape || pathSegDiffs > 1 {
		return false, 0
	}
	mayMaskURL := mockMayHaveMaskedURL(m)
	if pathSegDiffs == 1 && !mayMaskURL {
		return false, 0
	}

	k := newStrictKnown(m, n, nil)
	k.envCtx = ctx
	if len(m.Noise) > 0 && hasURLRedaction() {
		k.recRawPath = rawURLPathOnly(r.URL)
		k.liveRawPath = input.url.EscapedPath()
	}

	fakes := integrations.DeliveredPIIMaskedFakes(mockDb)
	urlDiffs := 0
	if pathSegDiffs == 1 {
		if !httpMaskedURLSlotProven(m, fakes, isOwn, k.values, URLRedactionSite{Kind: URLRedactionPathSegment}, diffSegIdx, "", diffRecSeg, diffLiveSeg) {
			return false, 0
		}
		// One path segment differs -> query must match strictly.
		if len(k.queryDiffs(recQuery, liveQuery)) > 0 {
			return false, 0
		}
		urlDiffs = 1
	} else {
		// Path matched strictly: 0 query differences always wins first;
		// otherwise allow 1 proven-masked differing query value.
		if len(k.queryDiffs(recQuery, liveQuery)) > 0 {
			if !mayMaskURL {
				return false, 0
			}
			diffQKey, diffRecQVal, diffLiveQVal, oneQDiff := exactlyOneQueryValueDiffers(recQuery, liveQuery)
			if !oneQDiff {
				return false, 0
			}
			if !httpMaskedURLSlotProven(m, fakes, isOwn, k.values, URLRedactionSite{Kind: URLRedactionQueryParam, Name: diffQKey}, -1, diffQKey, diffRecQVal, diffLiveQVal) {
				return false, 0
			}
			urlDiffs = 1
		}
	}
	if len(k.headerDiffsWithVerdict(r.Header, input.header, input.sentBody(), k.n.absentVerdictFor(m), liveHost(input))) > 0 {
		return false, 0
	}
	if len(k.bodyDiffs(r, input)) > 0 {
		return false, 0
	}
	if len(k.clockDiffs(ctx, input, m)) != 0 {
		return false, 0
	}
	return true, urlDiffs
}

// httpMaskedURLSlotProven reports whether a single differing URL path segment
// (site.Kind == URLRedactionPathSegment, segIdx >= 0) or query parameter value
// (site.Kind == URLRedactionQueryParam, queryKey != "") is proven masked on m.
//
// Proof sources:
//  1. Delivered, recorded, or derived fake verified by DeliveredFakes.MatchDiff
//     (never conflating two distinct delivered fakes).
//  2. Explicit recorded mask in m.Noise matching recVal (raw or URL-unescaped,
//     plus URLRedaction verifier under provenswitch.On()).
//  3. Legacy recordings without m.Noise or keployPIINoise: explicit
//     keployPIIFields naming either the exact differing slot (url.path.<idx>,
//     url.query.<name>) or a broad URL/path/query place with a declared PII
//     kind whose value form matches recVal (and liveVal when provided).
func httpMaskedURLSlotProven(
	m *models.Mock,
	fakes *mocknoise.DeliveredFakes,
	isOwn bool,
	nc *util.NoiseChecker,
	site URLRedactionSite,
	segIdx int,
	queryKey, recVal, liveVal string,
) bool {
	if m == nil || recVal == "" {
		return false
	}
	if fakes != nil && fakes.HasAny() && liveVal != "" {
		var recMock *models.Mock
		if isOwn {
			recMock = m
		}
		if fakes.MatchDiff(recVal, liveVal, recMock) {
			return true
		}
		// Never conflate two distinct fakes delivered to the same test.
		if fakes.ContainsLiveFake(recVal) && fakes.ContainsLiveFake(liveVal) {
			return false
		}
	}
	if len(m.Noise) > 0 {
		if nc == nil {
			nc = util.NewNoiseChecker(m.Noise)
		}
		if nc == nil || !noiseCheckerMatchesURLValue(nc, recVal) {
			return false
		}
		if (provenswitch.On() || hasURLRedaction()) && liveVal != "" && noiseHasURLLiteral(m.Noise, recVal) &&
			!redactedURLValueMatches(m.Noise, site, recVal, liveVal) {
			return false
		}
		return true
	}
	if strings.TrimSpace(m.Spec.Metadata[piiNoiseMetadataKey]) != "" {
		return false
	}
	fields := strings.TrimSpace(m.Spec.Metadata[piiFieldsMetadataKey])
	if fields == "" {
		return false
	}
	lq := strings.ToLower(strings.TrimSpace(queryKey))
	for _, part := range strings.Split(fields, ",") {
		kind, place, ok := parseHTTPURLPIIFieldEntry(part)
		if !ok {
			continue
		}
		if site.Kind == URLRedactionQueryParam && lq != "" {
			if place == "url.query."+lq || place == "query."+lq {
				return true
			}
			if place == "url" || place == "url.query" || place == "query" {
				if kind != "" &&
					((urlValueMatchesPIIKind(kind, recVal) && (liveVal == "" || urlValueMatchesPIIKind(kind, liveVal))) ||
						(isHTTPURLRedactionPlaceholder(recVal) && liveVal != "" && urlValueMatchesPIIKind(kind, liveVal))) {
					return true
				}
			}
			continue
		}
		if site.Kind == URLRedactionPathSegment {
			if exactIdx, isExact := parseExactPathSegIndex(place); isExact {
				if segIdx >= 0 && segIdx == exactIdx {
					return true
				}
				continue
			}
			if place == "url" || place == "url.path" || place == "path" {
				if kind != "" &&
					((urlValueMatchesPIIKind(kind, recVal) && (liveVal == "" || urlValueMatchesPIIKind(kind, liveVal))) ||
						(isHTTPURLRedactionPlaceholder(recVal) && liveVal != "" && urlValueMatchesPIIKind(kind, liveVal))) {
					return true
				}
			}
		}
	}
	return false
}

// isHTTPURLRedactionPlaceholder reports whether val is an explicit redaction
// placeholder token written by one-way PII masking (e.g. REDACTED_EMAIL,
// [REDACTED], MASKED_PHONE, ***), never matching ordinary customer/entity IDs.
func isHTTPURLRedactionPlaceholder(val string) bool {
	s := strings.TrimSpace(val)
	if s == "" {
		return false
	}
	trimmed := strings.Trim(s, "[]<>(){}")
	if trimmed == "" {
		return false
	}
	allStar := true
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] != '*' {
			allStar = false
			break
		}
	}
	if allStar && len(trimmed) >= 3 {
		return true
	}
	up := strings.ToUpper(trimmed)
	return up == "REDACTED" || up == "MASKED" ||
		strings.HasPrefix(up, "REDACTED_") || strings.HasPrefix(up, "REDACTED-") ||
		strings.HasPrefix(up, "MASKED_") || strings.HasPrefix(up, "MASKED-")
}

func noiseCheckerMatchesURLValue(nc *util.NoiseChecker, val string) bool {
	if nc == nil || val == "" {
		return false
	}
	if nc.IsNoisy(val) || nc.IsNoisyWithin(val) {
		return true
	}
	if strings.ContainsAny(val, "%+") {
		if u, err := url.PathUnescape(val); err == nil && u != val && (nc.IsNoisy(u) || nc.IsNoisyWithin(u)) {
			return true
		}
		if u, err := url.QueryUnescape(val); err == nil && u != val && (nc.IsNoisy(u) || nc.IsNoisyWithin(u)) {
			return true
		}
	}
	return false
}

func parseHTTPURLPIIFieldEntry(raw string) (kind, place string, ok bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" || s == "and more" || s == "a field" || s == "unknown" ||
		strings.Contains(s, "...") || strings.Contains(s, "\u2026") {
		return "", "", false
	}
	if colon := strings.IndexByte(s, ':'); colon >= 0 {
		left := strings.TrimSpace(s[:colon])
		right := strings.TrimSpace(s[colon+1:])
		if right == "" {
			return "", "", false
		}
		if isHTTPURLPlaceOrEnvelope(right) {
			kind = left
			place = right
		} else if isHTTPURLPlaceOrEnvelope(left) {
			place = left
			kind = right
		} else {
			kind = left
			place = right
		}
	} else {
		place = s
	}
	place = strings.TrimPrefix(place, "http.")
	for _, pre := range []string{"request.", "req.", "httpreq.", "http_req."} {
		if strings.HasPrefix(place, pre) {
			place = place[len(pre):]
			break
		}
	}
	if place == "" || isKnownNonURLPIIField(place) {
		return "", "", false
	}
	return kind, place, true
}

func isHTTPURLPlaceOrEnvelope(s string) bool {
	if s == "" {
		return false
	}
	if s == "url" || s == "path" || s == "query" || s == "header" || s == "body" || s == "response" || s == "resp" {
		return true
	}
	for _, pre := range []string{
		"request.", "req.", "httpreq.", "http_req.", "http.",
		"url.", "path.", "query.", "header.", "headers.", "body.", "response.", "resp.",
	} {
		if strings.HasPrefix(s, pre) {
			return true
		}
	}
	return false
}

func parseExactPathSegIndex(place string) (int, bool) {
	var raw string
	switch {
	case strings.HasPrefix(place, "url.path."):
		raw = place[len("url.path."):]
	case strings.HasPrefix(place, "path."):
		raw = place[len("path."):]
	default:
		return -1, false
	}
	if raw == "" || !isAllASCIIDigits(raw) {
		return -1, false
	}
	idx, err := strconv.Atoi(raw)
	if err != nil || idx < 0 {
		return -1, false
	}
	return idx, true
}

func urlValueMatchesPIIKind(kind, val string) bool {
	if kind == "" || val == "" {
		return false
	}
	if urlValueMatchesSinglePIIKind(kind, val) {
		return true
	}
	if strings.ContainsAny(val, "%+") {
		if u, err := url.PathUnescape(val); err == nil && u != val && urlValueMatchesSinglePIIKind(kind, u) {
			return true
		}
		if u, err := url.QueryUnescape(val); err == nil && u != val && urlValueMatchesSinglePIIKind(kind, u) {
			return true
		}
	}
	return false
}

func urlValueMatchesSinglePIIKind(kind, val string) bool {
	s := strings.TrimSpace(val)
	if s == "" {
		return false
	}
	k := strings.NewReplacer("-", "_", " ", "_").Replace(strings.ToLower(strings.TrimSpace(kind)))
	switch k {
	case "phone", "phone_number", "mobile", "mobile_number", "tel", "telephone":
		// Reject ISO calendar dates (YYYY-MM-DD) so date segments never match phone.
		if len(s) == 10 && s[4] == '-' && s[7] == '-' &&
			isAllASCIIDigits(s[:4]) && isAllASCIIDigits(s[5:7]) && isAllASCIIDigits(s[8:]) {
			return false
		}
		digits := 0
		hasFormatting := false
		dots := 0
		for i := 0; i < len(s); i++ {
			c := s[i]
			switch {
			case c >= '0' && c <= '9':
				digits++
			case c == '+':
				if i != 0 {
					return false
				}
				hasFormatting = true
			case c == '-' || c == ' ' || c == '(' || c == ')':
				hasFormatting = true
			case c == '.':
				dots++
				hasFormatting = true
			default:
				return false
			}
		}
		// Reject IPv4 addresses (three dots).
		if dots == 3 {
			return false
		}
		if hasFormatting {
			return digits >= 7 && digits <= 15
		}
		return digits >= 10 && digits <= 15
	case "email", "email_address":
		if strings.ContainsAny(s, " \t\r\n/?") {
			return false
		}
		at := strings.IndexByte(s, '@')
		if at <= 0 || at >= len(s)-3 || strings.IndexByte(s[at+1:], '@') >= 0 {
			return false
		}
		domain := s[at+1:]
		dot := strings.LastIndexByte(domain, '.')
		if dot <= 0 || dot >= len(domain)-2 {
			return false
		}
		tld := domain[dot+1:]
		for i := 0; i < len(tld); i++ {
			if !isASCIIAlphaByte(tld[i]) {
				return false
			}
		}
		return true
	case "ssn", "us_ssn":
		if len(s) == 9 {
			return isAllASCIIDigits(s)
		}
		return len(s) == 11 && s[3] == '-' && s[6] == '-' &&
			isAllASCIIDigits(s[:3]) && isAllASCIIDigits(s[4:6]) && isAllASCIIDigits(s[7:])
	case "credit_card", "card", "card_number", "pan", "cc":
		digits := 0
		for i := 0; i < len(s); i++ {
			c := s[i]
			switch {
			case c >= '0' && c <= '9':
				digits++
			case c == '-' || c == ' ':
			default:
				return false
			}
		}
		return digits >= 13 && digits <= 19
	case "ip", "ip_address", "ipv4", "ipv6":
		_, err := netip.ParseAddr(s)
		return err == nil
	case "iban":
		clean := strings.ReplaceAll(s, " ", "")
		if len(clean) < 15 || len(clean) > 34 {
			return false
		}
		for i := 0; i < 2; i++ {
			if !isASCIIAlphaByte(clean[i]) {
				return false
			}
		}
		if !isAllASCIIDigits(clean[2:4]) {
			return false
		}
		for i := 4; i < len(clean); i++ {
			if !isASCIIAlnumByte(clean[i]) {
				return false
			}
		}
		return true
	case "jwt":
		if len(s) < 30 {
			return false
		}
		parts := strings.Split(s, ".")
		if len(parts) != 3 {
			return false
		}
		for _, p := range parts {
			if len(p) == 0 {
				return false
			}
			for i := 0; i < len(p); i++ {
				if !isBase64URLByte(p[i]) {
					return false
				}
			}
		}
		return true
	default:
		return false
	}
}

func isASCIIAlphaByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isASCIIAlnumByte(c byte) bool {
	return (c >= '0' && c <= '9') || isASCIIAlphaByte(c)
}

func isBase64URLByte(c byte) bool {
	return isASCIIAlnumByte(c) || c == '-' || c == '_' || c == '='
}

func countMaskedPathSegmentDiffs(recPath, livePath string, urlNoise []*regexp.Regexp) (int, bool, int, string, string) {
	rSegs := splitCleanPathSegments(maskURLNoise(recPath, urlNoise))
	lSegs := splitCleanPathSegments(maskURLNoise(livePath, urlNoise))
	if len(rSegs) != len(lSegs) {
		return 0, false, -1, "", ""
	}
	diffs := 0
	diffIdx := -1
	diffRecSeg := ""
	diffLiveSeg := ""
	for i := range rSegs {
		if rSegs[i] != lSegs[i] {
			diffs++
			diffIdx = i
			diffRecSeg = rSegs[i]
			diffLiveSeg = lSegs[i]
			if diffs > 1 {
				return diffs, true, -1, "", ""
			}
		}
	}
	return diffs, true, diffIdx, diffRecSeg, diffLiveSeg
}

func splitCleanPathSegments(p string) []string {
	trimmed := strings.TrimPrefix(p, "/")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "/")
}

func exactlyOneQueryValueDiffers(recQ, liveQ url.Values) (string, string, string, bool) {
	if len(recQ) != len(liveQ) {
		return "", "", "", false
	}
	diffs := 0
	diffKey := ""
	diffRecVal := ""
	diffLiveVal := ""
	for k, rv := range recQ {
		lv, ok := liveQ[k]
		if !ok || len(rv) != len(lv) {
			return "", "", "", false
		}
		if sameMembers(rv, lv) {
			continue
		}
		if len(rv) != 1 {
			return "", "", "", false
		}
		diffs++
		diffKey = k
		diffRecVal = rv[0]
		diffLiveVal = lv[0]
		if diffs > 1 {
			return "", "", "", false
		}
	}
	return diffKey, diffRecVal, diffLiveVal, diffs == 1
}

func (h *HTTP) strictServeMaskedPathFits(ctx context.Context, input *req, live destination, fits []*models.Mock, own func(*models.Mock) bool, mockDb integrations.MockMemDb, n strictNoise, statefulMocks bool) (served *models.Mock, answered *answeredSequence, retry bool, err error) {
	fits = filterHTTPMayServeCandidates(ctx, mockDb, input, fits, fits)
	if len(fits) == 0 {
		return nil, nil, false, nil
	}
	fits, outsidePins := filterOutsideToInsideClockFitsWithPins(ctx, input, fits, own, mockDb, n)
	if len(fits) == 0 {
		return nil, nil, false, nil
	}
	fits, _, _ = h.filterLoginWallFits(ctx, input, live, fits, own, mockDb, n)
	if len(fits) == 0 {
		return nil, nil, false, nil
	}
	fits, rollbackHeader, emitHeaderNotice := h.rankHeaderFits(input, live, fits, own, mockDb, n)
	if len(fits) == 0 {
		if rollbackHeader != nil {
			rollbackHeader()
		}
		return nil, nil, false, nil
	}
	member := func(m *models.Mock) bool {
		if hasVariables(m) || string(m.Spec.HTTPReq.Method) != input.method {
			return false
		}
		isOwn := own != nil && own(m)
		return (strictFitsMock(ctx, input, live, m, n) || strictMaskedPathMatchesMockWithStore(ctx, input, live, m, isOwn, mockDb, n)) &&
			httpFinalMayServe(ctx, mockDb, input, m, nil)
	}
	picked, commit, answered := h.strictCursorPickURL(fits, own, mockDb, statefulMocks, n.url, member)
	if answered != nil {
		if rollbackHeader != nil {
			rollbackHeader()
		}
		return nil, answered, false, nil
	}
	claimCtx := ctx
	if !provenswitch.On() && !integrations.ExactServing(mockDb) && (input.method == "GET" || input.method == "HEAD") && !mockHasDifferingLoginHeader(input, picked, n) {
		claimCtx = context.WithValue(ctx, keepForRepeatsKey{}, true)
	}
	served, claimed, err := h.claim(claimCtx, picked, mockDb, nil, nil)
	if err != nil {
		if rollbackHeader != nil {
			rollbackHeader()
		}
		return nil, nil, false, err
	}
	if !claimed {
		if rollbackHeader != nil {
			rollbackHeader()
		}
		return nil, nil, true, nil
	}
	if n.absent != nil {
		if absentOK := n.absent.AbsentOK(picked); absentOK != nil {
			if keys := excusedAbsentHeadersForStrict(picked, input.header, n.header, n.headerPats, absentOK); len(keys) > 0 {
				n.absent.RecordServedAbsentExcused(picked, keys)
			}
		}
	}
	if n.absentNames != nil {
		if exc := excusedAbsentHeaderNamesForStrict(ctx, picked, input.header, liveHost(input), n.header, n.headerPats, n.absentVerdictFor(picked), n.absentNameOK(), n.effectiveAbsentBucket(ctx)); len(exc) > 0 {
			n.absentNames.RecordExcusedAbsentHeaderNames(picked, exc)
		}
	}
	if commit != nil {
		commit()
	}
	commitOutsideClockPinForServed(mockDb, outsidePins, picked)
	if emitHeaderNotice != nil {
		emitHeaderNotice(served)
	}
	if !strictFitsMock(ctx, input, live, served, n) {
		h.emitMaskedPathNoticeOnce(mockDb, input, served)
	}
	recordHTTPMarkedBodyFieldDiffs(mockDb, input, served, n)
	return served, nil, false, nil
}

func (h *HTTP) emitMaskedPathNoticeOnce(mockDb integrations.MockMemDb, input *req, served *models.Mock) {
	mockName := ""
	if served != nil {
		mockName = served.Name
	}
	integrations.RecordUncertainAnswer(mockDb, models.UncertainAnswerNotice{
		Protocol: "http",
		Kind:     integrations.UncertainKindUncomparedPayload,
		MockName: mockName,
		Field:    "url",
		Reason:   integrations.UncertainReasonUncomparedPayload,
	})
	if h.Logger == nil {
		return
	}
	pairs := h.headerPreferencePairsFor(mockDb)
	if pairs == nil {
		return
	}
	route := noticeRouteKey(input, served)
	if pairs.EmitNoticeOnce("masked_path:" + route) {
		h.Logger.Info("http: served PII-masked recording with one differing URL segment or query value",
			zap.String("route", route))
	}
}
