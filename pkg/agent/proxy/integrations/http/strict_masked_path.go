package http

import (
	"context"
	"hash/fnv"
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
	if _, loaded := httpPerPlaceCache.LoadOrStore(addr, entry); !loaded {
		runtime.AddCleanup(m, func(k httpPerPlaceCleanupKey) {
			if cur, ok := httpPerPlaceCache.Load(k.addr); ok && cur.(*httpPerPlaceCacheEntry).mock == k.mock {
				httpPerPlaceCache.Delete(k.addr)
			}
		}, httpPerPlaceCleanupKey{addr: addr, mock: wm})
	} else {
		httpPerPlaceCache.Store(addr, entry)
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
// and ONLY considers unused recordings made with PII masking. One path segment
// OR one query parameter value may differ when everything else (method,
// headers, body, clocks, all other segments and query params) matches
// strictly. Multiple unused look-alike recordings are served in recorded order
// with one per-set notice.
func strictMaskedPathUniqueFits(ctx context.Context, input *req, live destination, pool []*models.Mock, own func(*models.Mock) bool, mockDb integrations.MockMemDb, n strictNoise) ([]*models.Mock, bool, error) {
	if input == nil || input.url == nil {
		return nil, false, nil
	}
	seen := make(map[*models.Mock]struct{}, len(pool))
	var ownFits, otherFits []*models.Mock
	for _, m := range pool {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		if m == nil || m.Spec.HTTPReq == nil || !mockMayHaveMaskedURL(m) {
			continue
		}
		if integrations.BorrowedByChangedCall(mockDb, m.Name, dynamicval.VerdictUnclear) || skipLaterPauseConcurrentHTTPWrite(mockDb, input, m) {
			continue
		}
		if _, dup := seen[m]; dup {
			continue
		}
		seen[m] = struct{}{}
		if !strictMaskedPathMatchesMock(ctx, input, live, m, n) {
			continue
		}
		if own != nil && own(m) {
			ownFits = append(ownFits, m)
		} else {
			otherFits = append(otherFits, m)
		}
	}
	active := otherFits
	if len(ownFits) > 0 {
		active = ownFits
	}
	if len(active) == 0 {
		return nil, false, nil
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
	return active, true, nil
}

func strictMaskedPathMatchesMock(ctx context.Context, input *req, live destination, m *models.Mock, n strictNoise) bool {
	r := m.Spec.HTTPReq
	if r == nil || string(r.Method) != input.method {
		return false
	}
	if len(strictDestinationDiff(live, m)) > 0 {
		return false
	}
	k := newStrictKnown(m, n, nil)
	k.envCtx = ctx
	recPath, recQuery := recordedStrictURL(m)
	livePath, liveQuery := input.url.Path, input.url.Query()
	if len(m.Noise) > 0 && hasURLRedaction() {
		k.recRawPath = rawURLPathOnly(r.URL)
		k.liveRawPath = input.url.EscapedPath()
	}

	pathSegDiffs, pathSameShape, diffRecSeg, diffLiveSeg := countMaskedPathSegmentDiffs(recPath, livePath, n.url)
	if !pathSameShape || pathSegDiffs > 1 {
		return false
	}
	if pathSegDiffs == 1 {
		// When Mock.Noise lists exact masked values, a differing clear-text
		// path segment (e.g. a customer ID) must never be excused as masked
		// unless the recorded segment itself matches a noise mask. Under
		// provenswitch.On(), secret-redacted URL literals also require a
		// URLRedaction verifier match.
		if len(m.Noise) > 0 && (k.values == nil || !k.values.IsNoisyWithin(diffRecSeg)) {
			return false
		}
		if provenswitch.On() && len(m.Noise) > 0 && noiseHasURLLiteral(m.Noise, diffRecSeg) &&
			!redactedURLValueMatches(m.Noise, URLRedactionSite{Kind: URLRedactionPathSegment}, diffRecSeg, diffLiveSeg) {
			return false
		}
		// One path segment differs -> query must match strictly.
		if len(k.queryDiffs(recQuery, liveQuery)) > 0 {
			return false
		}
	} else {
		// Path matched strictly -> require exactly one differing query value
		// (same key set, same arity, no missing or extra query keys).
		diffQKey, diffRecQVal, diffLiveQVal, oneQDiff := exactlyOneQueryValueDiffers(recQuery, liveQuery)
		if !oneQDiff {
			return false
		}
		if len(m.Noise) > 0 && (k.values == nil || !k.values.IsNoisyWithin(diffRecQVal)) {
			return false
		}
		if provenswitch.On() && len(m.Noise) > 0 && noiseHasURLLiteral(m.Noise, diffRecQVal) &&
			!redactedURLValueMatches(m.Noise, URLRedactionSite{Kind: URLRedactionQueryParam, Name: diffQKey}, diffRecQVal, diffLiveQVal) {
			return false
		}
	}
	if len(k.headerDiffsWithVerdict(r.Header, input.header, input.sentBody(), k.n.absentVerdictFor(m), liveHost(input))) > 0 {
		return false
	}
	if len(k.bodyDiffs(r, input)) > 0 {
		return false
	}
	return len(k.clockDiffs(ctx, input, m)) == 0
}

func countMaskedPathSegmentDiffs(recPath, livePath string, urlNoise []*regexp.Regexp) (int, bool, string, string) {
	rSegs := splitCleanPathSegments(maskURLNoise(recPath, urlNoise))
	lSegs := splitCleanPathSegments(maskURLNoise(livePath, urlNoise))
	if len(rSegs) != len(lSegs) {
		return 0, false, "", ""
	}
	diffs := 0
	diffRecSeg := ""
	diffLiveSeg := ""
	for i := range rSegs {
		if rSegs[i] != lSegs[i] {
			diffs++
			diffRecSeg = rSegs[i]
			diffLiveSeg = lSegs[i]
			if diffs > 1 {
				return diffs, true, "", ""
			}
		}
	}
	return diffs, true, diffRecSeg, diffLiveSeg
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
		return strictFitsMock(ctx, input, live, m, n) || strictMaskedPathMatchesMock(ctx, input, live, m, n)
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
	h.emitMaskedPathNoticeOnce(mockDb, input, served)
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
