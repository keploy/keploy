package http

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"hash/fnv"
	"net/http"
	"sort"
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
)

const (
	httpWindowExactPrefix     = "P\x00"
	httpWindowCoarsePrefix    = "I\x00"
	httpWindowExactBodyPrefix = "B\x00"
	httpWindowMaxBodyKeyBytes = 64 << 10

	httpMetaMaxHosts      = 512
	httpMetaMaxCohorts    = 4096
	httpMetaMaxBodyHashes = 32768

	httpCohortHasAppMintedPath   uint8 = 1 << 0
	httpCohortHasClock           uint8 = 1 << 1
	httpCohortHasNoiseOrRedacted uint8 = 1 << 2
	httpCohortHasDataFreeOrLogin uint8 = 1 << 3
)

type httpCohortMeta struct {
	count              uint32
	distinctExactPaths uint8
	flags              uint8
	firstExactPath     string
	bodyHashesComplete bool
	bodyHashes         map[uint64]struct{}
}

type httpGlobalPoolMeta struct {
	hasRedactedURL  bool
	hasLoginWall    bool
	hostsComplete   bool
	hosts           map[string]struct{}
	cohortsComplete bool
	cohorts         map[string]*httpCohortMeta
	exactSketch     [4096]uint8
}

type httpWindowMetaAccumulator struct {
	meta httpGlobalPoolMeta
}

func newHTTPWindowMetaAccumulator() *httpWindowMetaAccumulator {
	return &httpWindowMetaAccumulator{
		meta: httpGlobalPoolMeta{
			hostsComplete:   true,
			hosts:           make(map[string]struct{}, 8),
			cohortsComplete: true,
			cohorts:         make(map[string]*httpCohortMeta, 32),
		},
	}
}

func httpSegmentMayMatchAppMintedID(seg string) bool {
	if seg == "" {
		return false
	}
	if isAppMintedIDToken(seg) {
		return true
	}
	if len(seg) >= 12 {
		return true
	}
	if len(seg) >= 6 {
		hasDigit := false
		hasNonDigit := false
		for i := 0; i < len(seg); i++ {
			c := seg[i]
			if c >= '0' && c <= '9' {
				hasDigit = true
			} else {
				hasNonDigit = true
			}
		}
		if hasDigit && hasNonDigit {
			return true
		}
	}
	return false
}

func httpPathOrQueryMayMatchAppMintedID(path, rawQuery string) bool {
	for _, seg := range pathSegments(path) {
		if httpSegmentMayMatchAppMintedID(seg) {
			return true
		}
	}
	if rawQuery != "" {
		if queryHasAppMintedIDValue(rawQuery) {
			return true
		}
		rem := rawQuery
		for rem != "" {
			part := rem
			if i := strings.IndexByte(rem, '&'); i >= 0 {
				part = rem[:i]
				rem = rem[i+1:]
			} else {
				rem = ""
			}
			if eq := strings.IndexByte(part, '='); eq >= 0 && httpSegmentMayMatchAppMintedID(part[eq+1:]) {
				return true
			}
		}
	}
	return false
}

// canonicalPlainBodyHash returns a deterministic FNV-1a-64 digest for empty
// bodies, non-JSON plain bodies (trimmed), and flat JSON objects (sorting
// key-value pairs so key-order permutations hash identically). Nested JSON
// objects/arrays, escapes, floats, or bodies over httpWindowMaxBodyKeyBytes
// return (0, false) so callers stay fail-closed.
func canonicalPlainBodyHash(body []byte) (uint64, bool) {
	if len(body) > httpWindowMaxBodyKeyBytes {
		return 0, false
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return 0, true
	}
	if trimmed[0] == '[' {
		return 0, false
	}
	if trimmed[0] != '{' {
		h := fnv.New64a()
		_, _ = h.Write(trimmed)
		return h.Sum64(), true
	}
	if len(trimmed) < 2 || trimmed[len(trimmed)-1] != '}' {
		return 0, false
	}
	i := 1
	skipWS := func() {
		for i < len(trimmed) && (trimmed[i] == ' ' || trimmed[i] == '\t' || trimmed[i] == '\r' || trimmed[i] == '\n') {
			i++
		}
	}
	readQuoted := func() ([]byte, bool) {
		if i >= len(trimmed) || trimmed[i] != '"' {
			return nil, false
		}
		start := i
		i++
		for i < len(trimmed) {
			if trimmed[i] == '\\' {
				return nil, false
			}
			if trimmed[i] == '"' {
				i++
				return trimmed[start:i], true
			}
			i++
		}
		return nil, false
	}
	readPlainScalar := func() ([]byte, bool) {
		if i >= len(trimmed) {
			return nil, false
		}
		if trimmed[i] == '"' {
			return readQuoted()
		}
		if trimmed[i] == '{' || trimmed[i] == '[' {
			return nil, false
		}
		start := i
		for i < len(trimmed) && trimmed[i] != ',' && trimmed[i] != '}' && trimmed[i] != ' ' && trimmed[i] != '\t' && trimmed[i] != '\r' && trimmed[i] != '\n' {
			if trimmed[i] == '.' || trimmed[i] == 'e' || trimmed[i] == 'E' {
				return nil, false
			}
			i++
		}
		if i == start {
			return nil, false
		}
		return trimmed[start:i], true
	}
	type kv struct {
		k []byte
		v []byte
	}
	var pairs []kv
	for {
		skipWS()
		if i >= len(trimmed) {
			return 0, false
		}
		if trimmed[i] == '}' {
			i++
			if i != len(trimmed) {
				return 0, false
			}
			break
		}
		k, okK := readQuoted()
		if !okK {
			return 0, false
		}
		skipWS()
		if i >= len(trimmed) || trimmed[i] != ':' {
			return 0, false
		}
		i++
		skipWS()
		v, okV := readPlainScalar()
		if !okV {
			return 0, false
		}
		pairs = append(pairs, kv{k: k, v: v})
		skipWS()
		if i >= len(trimmed) {
			return 0, false
		}
		if trimmed[i] == ',' {
			i++
			continue
		}
		if trimmed[i] == '}' {
			i++
			if i != len(trimmed) {
				return 0, false
			}
			break
		}
		return 0, false
	}
	sort.Slice(pairs, func(a, b int) bool {
		return bytes.Compare(pairs[a].k, pairs[b].k) < 0
	})
	h := fnv.New64a()
	for _, p := range pairs {
		_, _ = h.Write(p.k)
		_, _ = h.Write([]byte{':'})
		_, _ = h.Write(p.v)
		_, _ = h.Write([]byte{0})
	}
	return h.Sum64(), true
}

func (a *httpWindowMetaAccumulator) recordCohort(key, normExactPath string, flags uint8, trackBody bool, body []byte) {
	if key == "" {
		return
	}
	cm, ok := a.meta.cohorts[key]
	if !ok {
		if len(a.meta.cohorts) >= httpMetaMaxCohorts {
			a.meta.cohortsComplete = false
			return
		}
		cm = &httpCohortMeta{
			distinctExactPaths: 1,
			firstExactPath:     normExactPath,
			bodyHashesComplete: trackBody,
		}
		a.meta.cohorts[key] = cm
	} else if cm.distinctExactPaths == 1 && cm.firstExactPath != normExactPath {
		cm.distinctExactPaths = 2
		cm.firstExactPath = ""
	}
	cm.count++
	cm.flags |= flags
	if trackBody && cm.bodyHashesComplete {
		bh, okBH := canonicalPlainBodyHash(body)
		if !okBH {
			cm.bodyHashesComplete = false
			cm.bodyHashes = nil
		} else {
			if cm.bodyHashes == nil {
				cm.bodyHashes = make(map[uint64]struct{}, 8)
			}
			if _, exists := cm.bodyHashes[bh]; !exists {
				if len(cm.bodyHashes) >= httpMetaMaxBodyHashes {
					cm.bodyHashesComplete = false
					cm.bodyHashes = nil
				} else {
					cm.bodyHashes[bh] = struct{}{}
				}
			}
		}
	}
}

func (a *httpWindowMetaAccumulator) Add(m *models.Mock) {
	if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
		return
	}
	if mockHasRedactedURLSlot(m) || mockMayHaveMaskedURL(m) {
		a.meta.hasRedactedURL = true
	}
	if !a.meta.hasLoginWall && mockMayContributeToLoginWall(m) {
		a.meta.hasLoginWall = true
	}
	dest := recordedDestination(m)
	host := strings.ToLower(strings.TrimSpace(dest.host))
	if a.meta.hostsComplete {
		if host == "" {
			a.meta.hostsComplete = false
		} else if _, exists := a.meta.hosts[host]; !exists {
			if len(a.meta.hosts) >= httpMetaMaxHosts {
				a.meta.hostsComplete = false
			} else {
				a.meta.hosts[host] = struct{}{}
			}
		}
	}
	method, path, ok := indexedRequest(m)
	if !ok {
		a.meta.cohortsComplete = false
		return
	}
	rawQuery := ""
	if idx := strings.IndexByte(m.Spec.HTTPReq.URL, '?'); idx >= 0 && idx+1 < len(m.Spec.HTTPReq.URL) {
		rawQuery = m.Spec.HTTPReq.URL[idx+1:]
	}
	var flags uint8
	if httpPathOrQueryMayMatchAppMintedID(path, rawQuery) {
		flags |= httpCohortHasAppMintedPath
	}
	if len(m.Spec.Clocks) > 0 || pathHasClockOrDateHint(path) || strings.Contains(rawQuery, ":") || strings.Contains(rawQuery, "-") {
		flags |= httpCohortHasClock
	}
	if len(m.Noise) > 0 || len(m.Spec.ReqBodyNoise) > 0 || mockHasRedactedURLSlot(m) || mockMayHaveMaskedURL(m) || hasVariables(m) {
		flags |= httpCohortHasNoiseOrRedacted
	}
	if isHTTPPureReceiptResponse(m.Spec.HTTPResp) || mockHasOutsideLoginHeader(m) || bodyHasLoginOrSTSContext([]byte(m.Spec.HTTPReq.Body)) {
		flags |= httpCohortHasDataFreeOrLogin
	}
	normExact := normalizeExactPath(path)
	exactKey := httpWindowExactKey(method, path)
	coarseKey := httpWindowCoarseKey(method, path)
	// Increment the 4 KB conservative sketch for exactKey so
	// httpExactPathCohortSmallOrZero works in O(1) even when a set holds
	// 30,000 distinct dynamic exact paths (without blowing cohorts cap).
	eh := fnv.New64a()
	_, _ = eh.Write([]byte(exactKey))
	slot := eh.Sum64() & 4095
	if a.meta.exactSketch[slot] < 255 {
		a.meta.exactSketch[slot]++
	}
	trackBody := method != http.MethodGet && method != http.MethodHead
	a.recordCohort(coarseKey, normExact, flags, trackBody, []byte(m.Spec.HTTPReq.Body))
}

func pathHasClockOrDateHint(path string) bool {
	if strings.ContainsRune(path, ':') {
		return true
	}
	for _, seg := range pathSegments(path) {
		if len(seg) >= 8 && strings.ContainsRune(seg, '-') {
			digits := 0
			for i := 0; i < len(seg); i++ {
				if seg[i] >= '0' && seg[i] <= '9' {
					digits++
				}
			}
			if digits >= 6 {
				return true
			}
		}
	}
	return false
}

func mockMayContributeToLoginWall(m *models.Mock) bool {
	if m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	for k, v := range m.Spec.HTTPReq.Header {
		if strings.TrimSpace(v) == "" {
			continue
		}
		if models.IsLoginWallHeader(strings.ToLower(strings.TrimSpace(k))) {
			return true
		}
	}
	if m.HasSpilledResponse() {
		return true
	}
	if m.Spec.HTTPResp != nil {
		for k, v := range m.Spec.HTTPResp.Header {
			if strings.EqualFold(strings.TrimSpace(k), "set-cookie") && strings.TrimSpace(v) != "" {
				return true
			}
		}
	}
	return false
}

// httpLoginWallIndexFor returns the per-set LoginWallIndex for HTTP, skipping
// a full-set disk scan in O(1) when DiskMocks' ingest accumulator confirms
// zero HTTP recordings carry any login-wall header, Set-Cookie, or spilled
// response (and no candidate in cands carries one either).
func httpLoginWallIndexFor(mockDb integrations.MockMemDb, cands []*models.Mock) *models.LoginWallIndex {
	if meta, ok := httpGlobalPoolMetaOf(mockDb); ok && !meta.hasLoginWall {
		candHas := false
		for _, m := range cands {
			if mockMayContributeToLoginWall(m) {
				candHas = true
				break
			}
		}
		if !candHas {
			return models.NewLoginWallIndex(integrations.RecordedWindowScheduleOf(mockDb))
		}
	}
	return integrations.LoginWallIndexFor(mockDb, models.HTTP, cands)
}

func mockHasOutsideLoginHeader(m *models.Mock) bool {
	if m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	for k := range m.Spec.HTTPReq.Header {
		lk := strings.ToLower(k)
		if models.IsLoginWallHeader(lk) || isOutsideWriteCredentialHeader(lk) {
			return true
		}
	}
	return false
}

func (a *httpWindowMetaAccumulator) Result() any {
	return &a.meta
}

func httpGlobalPoolMetaOf(mockDb integrations.MockMemDb) (*httpGlobalPoolMeta, bool) {
	if mockDb == nil {
		return nil, false
	}
	raw := integrations.WindowGlobalPoolMeta(mockDb, models.HTTP)
	if raw == nil {
		return nil, false
	}
	meta, ok := raw.(*httpGlobalPoolMeta)
	return meta, ok && meta != nil
}

// httpSetMayHaveRedactedURL reports whether URL redaction is registered AND
// the staged HTTP set may contain at least one redacted/masked URL recording.
// When DiskMocks' HTTP ingest accumulator confirms zero redacted URLs across
// the entire set, returns false in O(1) even when enterprise registered
// SetURLRedaction globally.
func httpSetMayHaveRedactedURL(mockDb integrations.MockMemDb) bool {
	if !hasURLRedaction() {
		return false
	}
	if meta, ok := httpGlobalPoolMetaOf(mockDb); ok {
		return meta.hasRedactedURL
	}
	return true
}

// httpGlobalPoolHasHost answers in O(1) whether the staged HTTP recorded set
// contains target's hostname when DiskMocks' ingest accumulator tracked all
// HTTP hosts completely.
func httpGlobalPoolHasHost(mockDb integrations.MockMemDb, target destination) (has bool, authoritative bool) {
	meta, ok := httpGlobalPoolMetaOf(mockDb)
	if !ok || !meta.hostsComplete {
		return false, false
	}
	h := strings.ToLower(strings.TrimSpace(target.host))
	if h == "" {
		return false, true
	}
	_, exists := meta.hosts[h]
	return exists, true
}

func httpCohortMetaOf(mockDb integrations.MockMemDb, key string) *httpCohortMeta {
	if key == "" {
		return nil
	}
	meta, ok := httpGlobalPoolMetaOf(mockDb)
	if !ok || !meta.cohortsComplete {
		return nil
	}
	return meta.cohorts[key]
}

// httpGapExactBodyDefinitelyAbsent reports in O(1) whether an outside-of-test
// gap call on a giant exact-path write cohort (e.g. POST /v1/orders) is
// provably absent from every recording in that cohort (zero clocks, zero
// noise/redacted URLs, zero login/receipt mocks, and canonical body hash not
// present in any recorded body of that cohort).
func httpGapExactBodyDefinitelyAbsent(ctx context.Context, mockDb integrations.MockMemDb, input *req, urlNoise []string, bodyNoiseEmpty bool) bool {
	if input == nil || input.url == nil || mockDb == nil || !isOutsideCallInGap(mockDb) {
		return false
	}
	if envrewrite.Active(ctx) || len(urlNoise) > 0 || !bodyNoiseEmpty || httpSetMayHaveRedactedURL(mockDb) {
		return false
	}
	if requestHasClockDateOrTime(input) || requestHasOutsideLoginOrEphemeralKey(input) || requestHasAppMintedIDToken(input) {
		return false
	}
	em := httpCohortMetaOf(mockDb, httpWindowCoarseKey(input.method, input.url.Path))
	if em == nil || em.distinctExactPaths != 1 || em.firstExactPath != normalizeExactPath(input.url.Path) || !em.bodyHashesComplete {
		return false
	}
	if (em.flags & (httpCohortHasClock | httpCohortHasNoiseOrRedacted | httpCohortHasDataFreeOrLogin)) != 0 {
		return false
	}
	bh, okBH := canonicalPlainBodyHash(input.body)
	if !okBH {
		return false
	}
	_, exists := em.bodyHashes[bh]
	return !exists
}

// httpExactPathCohortSmallOrZero reports whether the exact (method, path)
// cohort in DiskMocks has at most 64 recordings (including 0 for unknown paths
// or unseen IDs), making direct RangeRecordedSetByKeys O(1) with zero
// full-set snapshot build.
func httpExactPathCohortSmallOrZero(mockDb integrations.MockMemDb, method, path string) bool {
	meta, ok := httpGlobalPoolMetaOf(mockDb)
	if !ok {
		return false
	}
	eh := fnv.New64a()
	_, _ = eh.Write([]byte(httpWindowExactKey(method, path)))
	return meta.exactSketch[eh.Sum64()&4095] <= 64
}

func init() {
	integrations.RegisterWindowKeyExtractor(models.HTTP, extractHTTPWindowKeys)
	integrations.RegisterWindowIngestAccumulator(models.HTTP, func() integrations.WindowIngestAccumulator {
		return newHTTPWindowMetaAccumulator()
	})
}

func httpWindowExactKey(method, path string) string {
	return httpWindowExactPrefix + pathKey(method, path)
}

func httpWindowCoarseKey(method, path string) string {
	return httpWindowCoarsePrefix + idKey(method, foldHTTPWindowISOTimestamps(path))
}

func foldHTTPWindowISOTimestamps(path string) string {
	if !strings.ContainsAny(path, "Tt ") || !strings.ContainsRune(path, ':') {
		return path
	}
	var b strings.Builder
	b.Grow(len(path))
	last := 0
	for i := 0; i < len(path); {
		if n, ok := matchWindowISOTimestampAt(path, i); ok {
			b.WriteString(path[last:i])
			b.WriteString("2000-01-01")
			i += n
			last = i
			continue
		}
		i++
	}
	if last == 0 {
		return path
	}
	b.WriteString(path[last:])
	return b.String()
}

func matchWindowISOTimestampAt(seg string, i int) (int, bool) {
	if i > 0 {
		p := seg[i-1]
		if (p >= 'a' && p <= 'z') || (p >= 'A' && p <= 'Z') || (p >= '0' && p <= '9') {
			return 0, false
		}
	}
	rem := seg[i:]
	if len(rem) < 19 || rem[4] != '-' || rem[7] != '-' || (rem[10] != 'T' && rem[10] != 't' && rem[10] != ' ') || rem[13] != ':' || rem[16] != ':' {
		return 0, false
	}
	for _, idx := range []int{0, 1, 2, 3, 5, 6, 8, 9, 11, 12, 14, 15, 17, 18} {
		if rem[idx] < '0' || rem[idx] > '9' {
			return 0, false
		}
	}
	pos := 19
	if pos < len(rem) && rem[pos] == '.' {
		fracStart := pos + 1
		fracEnd := fracStart
		for fracEnd < len(rem) && fracEnd-fracStart < 9 && rem[fracEnd] >= '0' && rem[fracEnd] <= '9' {
			fracEnd++
		}
		if fracEnd == fracStart {
			return 0, false
		}
		pos = fracEnd
	}
	if pos < len(rem) {
		switch rem[pos] {
		case 'Z', 'z':
			pos++
		case '+', '-':
			if pos+5 < len(rem) && rem[pos+3] == ':' {
				pos += 6
			} else if pos+4 < len(rem) {
				pos += 5
			}
		}
	}
	if pos < len(rem) {
		c := rem[pos]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			return 0, false
		}
	}
	return pos, true
}

func httpWindowExactBodyKey(method, path, body string) string {
	if len(body) == 0 || len(body) > httpWindowMaxBodyKeyBytes {
		return ""
	}
	sum := sha256.Sum256([]byte(body))
	return httpWindowExactBodyPrefix + pathKey(method, path) + "\x00" + hex.EncodeToString(sum[:16])
}

func httpWindowExactBodyKeyBytes(method, path string, body []byte) string {
	if len(body) == 0 || len(body) > httpWindowMaxBodyKeyBytes {
		return ""
	}
	sum := sha256.Sum256(body)
	return httpWindowExactBodyPrefix + pathKey(method, path) + "\x00" + hex.EncodeToString(sum[:16])
}

func httpWindowKeysFor(method, path string) []string {
	exact := httpWindowExactKey(method, path)
	coarse := httpWindowCoarseKey(method, path)
	if exact == coarse {
		return []string{exact}
	}
	return []string{exact, coarse}
}

func httpWindowKeysForWithBody(method, path, body string) []string {
	keys := httpWindowKeysFor(method, path)
	if bk := httpWindowExactBodyKey(method, path, body); bk != "" {
		keys = append(keys, bk)
	}
	return keys
}

func httpWindowKeysForWithBodyBytes(method, path string, body []byte) []string {
	keys := httpWindowKeysFor(method, path)
	if bk := httpWindowExactBodyKeyBytes(method, path, body); bk != "" {
		keys = append(keys, bk)
	}
	return keys
}

func splitHTTPWindowKeys(keys []string) (exactKey, coarseKey, bodyKey string) {
	for _, k := range keys {
		switch {
		case strings.HasPrefix(k, httpWindowExactPrefix):
			exactKey = k
		case strings.HasPrefix(k, httpWindowCoarsePrefix):
			coarseKey = k
		case strings.HasPrefix(k, httpWindowExactBodyPrefix):
			bodyKey = k
		}
	}
	if coarseKey == "" {
		coarseKey = exactKey
	}
	return exactKey, coarseKey, bodyKey
}

// extractHTTPWindowKeys classifies an HTTP/1 mock for Pass-2 unfiltered disk
// windowing. Mocks carrying variables, learned URL places, OpenAtStop
// faults, Expect: 100-continue refusals, type:config (including recordOne
// passthrough mocks), unparseable URLs, or registered models.RegisterWindowPin
// predicates (such as enterprise SQS mocks) stay permanently pinned resident.
//
// All other HTTP/1 mocks are indexed under BOTH exact pathKey(method, path)
// and coarse idKey(method, path) from lax_keyed.go (grouping dynamic ID
// segments like /orders/123 and /orders/456 together while keeping exact-path
// cohorts small even when a coarse dynamic template exceeds 4,096 mocks).
func extractHTTPWindowKeys(m *models.Mock) (windowKeys []string, pinned bool, protoFlags uint8) {
	if m == nil || m.Spec.HTTPReq == nil {
		return nil, true, 0
	}
	if m.Spec.Metadata["type"] == "config" {
		return nil, true, 0
	}
	if hasVariables(m) || learnsURL(m) || isOpenAtStop(m) || isExpectContinueRefused(m) || pathHasRedactedSegment(m) {
		return nil, true, 0
	}
	method, path, ok := indexedRequest(m)
	if !ok {
		return nil, true, 0
	}
	return httpWindowKeysForWithBody(method, path, m.Spec.HTTPReq.Body), false, 0
}

// ensureHTTPWindowCohort guarantees that every off-heap unfiltered HTTP/1 mock
// matching input's exact pathKey and coarse idKey(method, path) is resident
// before any HTTP pass runs. If urlNoise or envrewrite is active, or if an
// Expect: 100-continue refusal check hits a deferred giant cohort (whose
// accepted mocks must be visible to refusedOrderPool), HTTP/1 is auto-pinned
// resident for the rest of the set.
func (h *HTTP) ensureHTTPWindowCohort(ctx context.Context, mockDb integrations.MockMemDb, input *req, urlNoise []string) ([]string, error) {
	if mockDb == nil || !integrations.WindowKindActive(mockDb, models.HTTP) {
		return nil, nil
	}
	if len(urlNoise) > 0 {
		if err := integrations.PinWindowKind(mockDb, models.HTTP, "urlNoise"); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if envrewrite.Active(ctx) {
		if err := integrations.PinWindowKind(mockDb, models.HTTP, "envrewrite"); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if input == nil || input.url == nil {
		return nil, nil
	}
	keys := httpWindowKeysForWithBodyBytes(input.method, input.url.Path, input.body)
	if err := integrations.EnsureWindowCohort(mockDb, models.HTTP, keys...); err != nil {
		return nil, err
	}
	if expectContinueRefusedOnly(ctx) && len(keys) > 0 && integrations.HasDeferredGiantCohort(mockDb, models.HTTP, keys[0]) {
		if err := integrations.PinWindowKind(mockDb, models.HTTP, "expectContinueRefusedGiant"); err != nil {
			return nil, err
		}
		return nil, nil
	}
	return keys, nil
}

func mockOrderLess(a, b *models.Mock) bool {
	if a == nil || b == nil {
		return a != nil
	}
	if a.TestModeInfo.SortOrder != b.TestModeInfo.SortOrder {
		return a.TestModeInfo.SortOrder < b.TestModeInfo.SortOrder
	}
	return a.TestModeInfo.ID < b.TestModeInfo.ID
}

// outsideUsedOf returns a predicate reporting whether a recording name has
// already been served outside a test in the current staging (via either a
// keeping door or a delete door), unwrapping MockMemDb wrappers when needed.
func outsideUsedOf(db integrations.MockMemDb) func(string) bool {
	type outsideUsedReader interface{ OutsideUsed(string) bool }
	type baseProvider interface{ BaseMockDb() integrations.MockMemDb }
	cur := db
	for cur != nil {
		if ou, ok := cur.(outsideUsedReader); ok {
			return ou.OutsideUsed
		}
		bp, ok := cur.(baseProvider)
		if !ok {
			break
		}
		next := bp.BaseMockDb()
		if next == nil || next == cur {
			break
		}
		cur = next
	}
	return mockSpentOf(db)
}

// mergeHTTPGiantChunks yields bounded canonical chunks (size <= chunkSize) for
// a giant HTTP cohort (>4096) in exact MockManager tier order without wrapping
// mockDb:
//  1. perTest mocks (if supplied by the caller);
//  2. startup mocks (GetStartupMocks — strictly ahead of session mocks, never
//     interleaved with m.unfiltered's independent SortOrder space);
//  3. two-pointer merge of resident session mocks (GetSessionScopedMocks) and
//     off-heap giant-cohort mocks (StreamWindowOffHeapCohort, filtered through
//     WindowChunkFilter) in exact canonical (SortOrder, ID) order.
func mergeHTTPGiantChunks(mockDb integrations.MockMemDb, perTest []*models.Mock, keys []string, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	if chunkSize <= 0 {
		chunkSize = 2048
	}
	startup, err := mockDb.GetStartupMocks()
	if err != nil {
		return err
	}
	resSession, err := mockDb.GetSessionScopedMocks()
	if err != nil {
		return err
	}
	isOT := false
	if otPool, _, ok := integrations.OutsideTestPool(mockDb, models.HTTP); ok && len(otPool) > 0 {
		resSession = otPool
		isOT = true
	}
	isSpent := outsideUsedOf(mockDb)

	buf := make([]*models.Mock, 0, chunkSize)
	stopped := false
	flush := func() bool {
		if len(buf) == 0 {
			return true
		}
		ok := visit(buf)
		buf = buf[:0]
		if !ok {
			stopped = true
		}
		return ok
	}
	push := func(m *models.Mock) bool {
		if m == nil {
			return true
		}
		buf = append(buf, m)
		if len(buf) >= chunkSize {
			return flush()
		}
		return true
	}

	for _, m := range perTest {
		if !push(m) {
			return nil
		}
	}
	seenStartup := make(map[*models.Mock]struct{}, len(startup))
	var deferredSpent []*models.Mock
	for _, m := range startup {
		if m == nil {
			continue
		}
		seenStartup[m] = struct{}{}
		if isOT && m.Name != "" && isSpent(m.Name) {
			deferredSpent = append(deferredSpent, m)
			continue
		}
		if !push(m) {
			return nil
		}
	}

	// Filter resident session mocks to HTTP only (preserving canonical tree order).
	// Outside a test, defer already-spent resident mocks until after off-heap
	// unspent chunks so unused off-heap recordings always rank before spent
	// resident recordings (matching OutsideTestPool unused-first order).
	resHTTP := make([]*models.Mock, 0, len(resSession))
	for _, m := range resSession {
		if m == nil || m.Kind != models.HTTP {
			continue
		}
		if _, dup := seenStartup[m]; dup {
			continue
		}
		if isOT && m.Name != "" && isSpent(m.Name) {
			deferredSpent = append(deferredSpent, m)
			continue
		}
		resHTTP = append(resHTTP, m)
	}

	ri := 0
	if err := integrations.StreamWindowOffHeapCohort(mockDb, models.HTTP, keys, chunkSize, func(offChunk []*models.Mock) bool {
		for _, om := range offChunk {
			for ri < len(resHTTP) && mockOrderLess(resHTTP[ri], om) {
				if !push(resHTTP[ri]) {
					return false
				}
				ri++
			}
			if !push(om) {
				return false
			}
		}
		return true
	}); err != nil {
		return err
	}
	for !stopped && ri < len(resHTTP) {
		if !push(resHTTP[ri]) {
			break
		}
		ri++
	}
	for _, sm := range deferredSpent {
		if stopped || !push(sm) {
			break
		}
	}
	if !stopped {
		flush()
	}
	return nil
}

// mergeHTTPGiantByReqTime streams all candidate HTTP mocks (perTest, startup,
// resident session, and off-heap giant cohort) in exact record order
// (recordedBefore: ReqTimestampMock) for stateful cursor resolution.
// Unlike mergeHTTPGiantChunks (which orders by SortOrder and moves served
// resident mocks to the end), merging by ReqTimestampMock keeps SortOrder-bumped
// resident mocks in their original recorded slot so cursor index N always picks
// the exact N-th recording in record order without bulk-inserting the cohort.
func mergeHTTPGiantByReqTime(mockDb integrations.MockMemDb, perTest []*models.Mock, keys []string, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	if chunkSize <= 0 {
		chunkSize = 2048
	}
	startup, err := mockDb.GetStartupMocks()
	if err != nil {
		return err
	}
	resSession, err := mockDb.GetSessionScopedMocks()
	if err != nil {
		return err
	}
	if otPool, _, isOT := integrations.OutsideTestPool(mockDb, models.HTTP); isOT && len(otPool) > 0 {
		resSession = otPool
	}

	// Collect all in-memory HTTP candidates (perTest + startup + resident session)
	// deduplicated by name and sorted by recordedBefore (ReqTimestampMock).
	seenInMem := make(map[string]struct{}, len(perTest)+len(startup)+len(resSession))
	inMem := make([]*models.Mock, 0, len(perTest)+len(startup)+len(resSession))
	addInMem := func(list []*models.Mock) {
		for _, m := range list {
			if m == nil || m.Kind != models.HTTP {
				continue
			}
			if m.Name != "" {
				if _, dup := seenInMem[m.Name]; dup {
					continue
				}
				seenInMem[m.Name] = struct{}{}
			}
			inMem = append(inMem, m)
		}
	}
	addInMem(perTest)
	addInMem(startup)
	addInMem(resSession)
	sort.SliceStable(inMem, func(i, j int) bool {
		return recordedBefore(inMem[i], inMem[j])
	})

	buf := make([]*models.Mock, 0, chunkSize)
	stopped := false
	flush := func() bool {
		if len(buf) == 0 {
			return true
		}
		ok := visit(buf)
		buf = buf[:0]
		if !ok {
			stopped = true
		}
		return ok
	}
	push := func(m *models.Mock) bool {
		if m == nil {
			return true
		}
		buf = append(buf, m)
		if len(buf) >= chunkSize {
			return flush()
		}
		return true
	}

	ri := 0
	if err := integrations.StreamWindowOffHeapCohort(mockDb, models.HTTP, keys, chunkSize, func(offChunk []*models.Mock) bool {
		for _, om := range offChunk {
			if om != nil && om.Name != "" {
				if _, dup := seenInMem[om.Name]; dup {
					continue
				}
			}
			for ri < len(inMem) && !recordedBefore(om, inMem[ri]) {
				if !push(inMem[ri]) {
					return false
				}
				ri++
			}
			if !push(om) {
				return false
			}
		}
		return true
	}); err != nil {
		return err
	}
	for !stopped && ri < len(inMem) {
		if !push(inMem[ri]) {
			break
		}
		ri++
	}
	if !stopped {
		flush()
	}
	return nil
}

// mergeHTTPGiantStagedByReqTime streams ALL staged HTTP mocks for a giant
// cohort (perTest, startup, resident session, stagedOf(mockDb) including spent
// or unoffered resident mocks, and raw unfiltered off-heap staged mocks via
// StreamWindowOffHeapCohortStaged) in exact record order (recordedBefore) for
// exact-serving stateful sequence walks.
func mergeHTTPGiantStagedByReqTime(mockDb integrations.MockMemDb, perTest []*models.Mock, keys []string, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	if chunkSize <= 0 {
		chunkSize = 2048
	}
	startup, err := mockDb.GetStartupMocks()
	if err != nil {
		return err
	}
	resSession, err := mockDb.GetSessionScopedMocks()
	if err != nil {
		return err
	}
	if otPool, _, isOT := integrations.OutsideTestPool(mockDb, models.HTTP); isOT && len(otPool) > 0 {
		resSession = otPool
	}
	stagedRes := stagedOf(mockDb)

	seenInMem := make(map[string]struct{}, len(perTest)+len(startup)+len(resSession)+len(stagedRes))
	inMem := make([]*models.Mock, 0, len(perTest)+len(startup)+len(resSession)+len(stagedRes))
	addInMem := func(list []*models.Mock) {
		for _, m := range list {
			if m == nil || m.Kind != models.HTTP {
				continue
			}
			if m.Name != "" {
				if _, dup := seenInMem[m.Name]; dup {
					continue
				}
				seenInMem[m.Name] = struct{}{}
			}
			inMem = append(inMem, m)
		}
	}
	addInMem(perTest)
	addInMem(startup)
	addInMem(resSession)
	addInMem(stagedRes)
	sort.SliceStable(inMem, func(i, j int) bool {
		return recordedBefore(inMem[i], inMem[j])
	})

	buf := make([]*models.Mock, 0, chunkSize)
	stopped := false
	flush := func() bool {
		if len(buf) == 0 {
			return true
		}
		ok := visit(buf)
		buf = buf[:0]
		if !ok {
			stopped = true
		}
		return ok
	}
	push := func(m *models.Mock) bool {
		if m == nil {
			return true
		}
		buf = append(buf, m)
		if len(buf) >= chunkSize {
			return flush()
		}
		return true
	}

	ri := 0
	if err := integrations.StreamWindowOffHeapCohortStaged(mockDb, models.HTTP, keys, chunkSize, func(offChunk []*models.Mock) bool {
		for _, om := range offChunk {
			if om != nil && om.Name != "" {
				if _, dup := seenInMem[om.Name]; dup {
					continue
				}
			}
			for ri < len(inMem) && !recordedBefore(om, inMem[ri]) {
				if !push(inMem[ri]) {
					return false
				}
				ri++
			}
			if !push(om) {
				return false
			}
		}
		return true
	}); err != nil {
		return err
	}
	for !stopped && ri < len(inMem) {
		if !push(inMem[ri]) {
			break
		}
		ri++
	}
	if !stopped {
		flush()
	}
	return nil
}
