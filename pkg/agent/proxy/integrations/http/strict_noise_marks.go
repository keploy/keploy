package http

import (
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/matcher"
	"go.keploy.io/server/v3/pkg/models"
)

// defaultAutoFlakyHeaders caches the union of presence-excused and value-only
// auto-injected flaky headers once at startup so ONE-DOOR mark checks can tell
// user-configured global header noise apart from default transport/trace
// headers in O(1) without allocations.
var defaultAutoFlakyHeaders = func() map[string]bool {
	p := models.FlakyPresenceExcusedHeaderNoise()
	v := models.FlakyValueOnlyHeaderNoise()
	pp := models.ProvenFlakyPresenceExcusedHeaderNoise()
	pv := models.ProvenFlakyValueOnlyHeaderNoise()
	out := make(map[string]bool, len(p)+len(v)+len(pp)+len(pv))
	for k := range p {
		out[strings.ToLower(k)] = true
	}
	for k := range v {
		out[strings.ToLower(k)] = true
	}
	for k := range pp {
		out[strings.ToLower(k)] = true
	}
	for k := range pv {
		out[strings.ToLower(k)] = true
	}
	return out
}()

func hasUserMarkedHeaderNoise(n strictNoise) bool {
	if len(n.headerPats) > 0 {
		return true
	}
	for k := range n.header {
		if !defaultAutoFlakyHeaders[k] && !isNonRankingHeader(k) {
			return true
		}
	}
	return false
}

func hasGlobalNoiseMarkings(n strictNoise) bool {
	return !n.body.Empty() || len(n.url) > 0 || hasUserMarkedHeaderNoise(n)
}

// strictNoiseWithoutUserMarks strips user-configured body, URL, and header
// noise while retaining default transport/flaky headers, absent-header rules,
// and declared clock rules. Used so Exact Door and header ranking compare
// marked fields like unmarked fields, while marks only excuse diffs inside
// strictDynamicValServe.
func strictNoiseWithoutUserMarks(n strictNoise) strictNoise {
	var autoHdr map[string]bool
	if len(n.header) > 0 {
		autoHdr = make(map[string]bool, len(n.header))
		for k, v := range n.header {
			if v && (defaultAutoFlakyHeaders[k] || isNonRankingHeader(k)) {
				autoHdr[k] = true
			}
		}
	}
	return strictNoise{
		header:          autoHdr,
		headerValueOnly: n.headerValueOnly,
		declaredRules:   n.declaredRules,
		absent:          n.absent,
		absentVerdict:   n.absentVerdict,
		absentNames:     n.absentNames,
		absentBucket:    n.absentBucket,
		noiseEngine:     n.noiseEngine,
		noiseStrict:     n.noiseStrict,
		unmaskMarks:     n.unmaskMarks,
	}
}

// canonicalJSONFieldShape writes a deterministic structural signature of a
// decoded JSON value using only object key names (sorted) and container kinds,
// never leaf values, so two calls of the same kind share one signature.
func canonicalJSONFieldShape(sb *strings.Builder, v any, depth int) {
	if depth > 8 {
		sb.WriteByte('*')
		return
	}
	switch x := v.(type) {
	case map[string]any:
		sb.WriteByte('{')
		if len(x) > 0 {
			keys := make([]string, 0, len(x))
			for k := range x {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for i, k := range keys {
				if i > 0 {
					sb.WriteByte(',')
				}
				sb.WriteString(k)
				sb.WriteByte(':')
				canonicalJSONFieldShape(sb, x[k], depth+1)
			}
		}
		sb.WriteByte('}')
	case []any:
		sb.WriteByte('[')
		if len(x) > 0 {
			canonicalJSONFieldShape(sb, x[0], depth+1)
		}
		sb.WriteByte(']')
	default:
		sb.WriteByte('_')
	}
}

func bodyFieldSignature(ct string, body []byte) string {
	if len(body) == 0 {
		return ""
	}
	mt := mediaTypeKey(ct)
	if len(body) > heavyCallBytes {
		return "raw:" + mt
	}
	if mt == "application/x-www-form-urlencoded" {
		if vals, err := url.ParseQuery(string(body)); err == nil && len(vals) > 0 {
			keys := make([]string, 0, len(vals))
			for k := range vals {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			return "form:" + strings.Join(keys, ",")
		}
	}
	if doc, ok := decodeJSONDoc(body); ok {
		var sb strings.Builder
		sb.WriteString("json:")
		canonicalJSONFieldShape(&sb, doc, 0)
		return sb.String()
	}
	return "raw:" + mt
}

func httpCallKindSignature(method, rawPath string, query url.Values, ct string, body []byte, urlNoise []*regexp.Regexp) string {
	masked := strings.TrimPrefix(maskURLNoise(rawPath, urlNoise), "/")
	var sb strings.Builder
	sb.WriteString(method)
	sb.WriteByte(0)
	sb.WriteString(masked)
	sb.WriteByte(0)
	if len(query) > 0 {
		qKeys := make([]string, 0, len(query))
		for k := range query {
			if isKeployQueryKey(k) {
				continue
			}
			qKeys = append(qKeys, k)
		}
		sort.Strings(qKeys)
		for i, k := range qKeys {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString(k)
		}
	}
	sb.WriteByte(0)
	sb.WriteString(bodyFieldSignature(ct, body))
	return sb.String()
}

func mockCallKindSignature(m *models.Mock, urlNoise []*regexp.Regexp) string {
	if m == nil || m.Spec.HTTPReq == nil {
		return ""
	}
	r := m.Spec.HTTPReq
	rp, rq := recordedStrictURL(m)
	return httpCallKindSignature(string(r.Method), rp, rq, headerValue(r.Header, "Content-Type"), recordedBody(r), urlNoise)
}

func liveCallKindSignature(input *req, urlNoise []*regexp.Regexp) string {
	if input == nil {
		return ""
	}
	lp := ""
	var lq url.Values
	if input.url != nil {
		lp = input.url.Path
		lq = input.url.Query()
	}
	ct := ""
	if input.header != nil {
		ct = input.header.Get("Content-Type")
	}
	return httpCallKindSignature(input.method, lp, lq, ct, input.body, urlNoise)
}

type callKindNoiseSlot struct{ scopeRev uint64 }

type callKindNoiseEntry struct {
	gen    uint64
	hasAny bool
	byKind map[string]map[string][]string
}

type callKindNoiseHolder struct {
	mu    sync.Mutex
	byURL map[string]*callKindNoiseEntry
}

func (h *callKindNoiseHolder) clear() {
	h.mu.Lock()
	clear(h.byURL)
	h.mu.Unlock()
}

func mergeMarkSet(dst map[string][]string, src map[string][]string) map[string][]string {
	if len(src) == 0 {
		return dst
	}
	if dst == nil {
		dst = make(map[string][]string, len(src))
	}
	for k, pats := range src {
		prev, exists := dst[k]
		if !exists {
			if len(pats) == 0 {
				dst[k] = nil
			} else {
				cp := make([]string, len(pats))
				copy(cp, pats)
				dst[k] = cp
			}
			continue
		}
		// Empty pattern slice means the entire field is marked regardless of regex.
		if len(prev) == 0 || len(pats) == 0 {
			dst[k] = nil
			continue
		}
		merged := append([]string(nil), prev...)
		for _, p := range pats {
			found := false
			for _, ep := range merged {
				if ep == p {
					found = true
					break
				}
			}
			if !found {
				merged = append(merged, p)
			}
		}
		dst[k] = merged
	}
	return dst
}

func buildCallKindNoiseFromSlice(all []*models.Mock, urlNoise []*regexp.Regexp) (map[string]map[string][]string, bool) {
	var byKind map[string]map[string][]string
	hasAny := false
	for _, m := range all {
		if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil || len(m.Spec.ReqBodyNoise) == 0 {
			continue
		}
		hasAny = true
		sig := mockCallKindSignature(m, urlNoise)
		if sig == "" {
			continue
		}
		if byKind == nil {
			byKind = make(map[string]map[string][]string, 4)
		}
		byKind[sig] = mergeMarkSet(byKind[sig], m.Spec.ReqBodyNoise)
	}
	return byKind, hasAny
}

// callKindUnionReqBodyNoise returns the union of Spec.ReqBodyNoise across ALL
// staged recordings of the exact same call kind (same method, masked path,
// query keys, and body field shape), cached per staging generation.
func (h *HTTP) callKindUnionReqBodyNoise(mockDb integrations.MockMemDb, input *req, pool []*models.Mock, n strictNoise) map[string][]string {
	if mockDb == nil || input == nil || integrations.LearnEnded(mockDb) {
		return nil
	}
	if base, ok := cacheKeyBase(mockDb); ok {
		if gen, genOK := integrations.StagingGenerationOf(base, models.HTTP); genOK && integrations.KeptGeneration(gen) {
			slot := callKindNoiseSlot{scopeRev: httpScopedKeepRev(mockDb)}
			rawHolder, kept := integrations.Keep(base, slot, func() any {
				return &callKindNoiseHolder{byURL: make(map[string]*callKindNoiseEntry)}
			})
			if kept {
				holder := rawHolder.(*callKindNoiseHolder)
				uKey := urlNoiseKey(n.url)
				holder.mu.Lock()
				entry := holder.byURL[uKey]
				holder.mu.Unlock()
				if entry == nil || entry.gen != gen {
					all := stagedOf(mockDb)
					afterGen, afterOK := integrations.StagingGenerationOf(base, models.HTTP)
					if afterOK && afterGen == gen && integrations.KeptGeneration(afterGen) {
						byKind, hasAny := buildCallKindNoiseFromSlice(all, n.url)
						built := &callKindNoiseEntry{gen: gen, hasAny: hasAny, byKind: byKind}
						integrations.WhenRestaged(base, slot, func() { holder.clear() })
						holder.mu.Lock()
						holder.byURL[uKey] = built
						holder.mu.Unlock()
						if again, ok2 := integrations.StagingGenerationOf(base, models.HTTP); !ok2 || again != gen {
							holder.clear()
						}
						entry = built
					}
				}
				if entry != nil && entry.gen == gen {
					if !entry.hasAny {
						return nil
					}
					return entry.byKind[liveCallKindSignature(input, n.url)]
				}
			}
		}
	}
	// Fallback for non-cached / lightweight test stores: scan stagedOf + consumed + pool.
	all := stagedOf(mockDb)
	if len(all) == 0 {
		all = append(all, pool...)
		if consumed, ok := integrations.ConsumedInCallView(mockDb); ok && len(consumed) > 0 {
			all = append(all, consumed...)
		}
		if rp, ok := mockDb.(integrations.RunPlacer); ok {
			all = append(all, rp.OpenTestRecordings()...)
		}
	}
	if len(all) == 0 {
		return nil
	}
	var union map[string][]string
	liveSig := ""
	for _, m := range all {
		if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil || len(m.Spec.ReqBodyNoise) == 0 {
			continue
		}
		if liveSig == "" {
			liveSig = liveCallKindSignature(input, n.url)
		}
		if mockCallKindSignature(m, n.url) == liveSig {
			union = mergeMarkSet(union, m.Spec.ReqBodyNoise)
		}
	}
	return union
}

func (h *HTTP) hasCallKindNoiseFor(mockDb integrations.MockMemDb, input *req, n strictNoise) bool {
	return len(h.callKindUnionReqBodyNoise(mockDb, input, nil, n)) > 0
}

// markedFieldChecker decides whether a differing field is excused by an
// explicit mark (global NoiseConfig, per-mock Noise, or Spec.ReqBodyNoise on
// at least one recording of the same call kind). It ONLY excuses refusals; it
// never ranks or prefers marked recordings over unmarked ones.
type markedFieldChecker struct {
	callKindNoise  map[string][]string
	userBody       matcher.NoiseLookup
	userURL        []*regexp.Regexp
	userHeader     map[string]bool
	userHeaderPats map[string][]*regexp.Regexp
	hasMockNoise   bool

	// When strictKnownActive is true, unexcusedPaths holds the exact diffs
	// returned by strictKnown (with n + mock ReqBodyNoise + callKindNoise +
	// mock.Noise). Any field NOT present in unexcusedPaths was authoritatively
	// excused by Keploy's full noise/pattern/clock/URL/form/SigV4 engine.
	strictKnownActive bool
	unexcusedPaths    map[string]bool
	unexcusedHasBody  bool
	unexcusedHasPath  bool
	unexcusedHasQuery bool
}

func (h *HTTP) buildMarkedFieldChecker(mockDb integrations.MockMemDb, input *req, pool []*models.Mock, n strictNoise) markedFieldChecker {
	var userHdr map[string]bool
	for k, v := range n.header {
		if v && !defaultAutoFlakyHeaders[k] && !isNonRankingHeader(k) {
			if userHdr == nil {
				userHdr = make(map[string]bool, 4)
			}
			userHdr[k] = true
		}
	}
	hasMockNoise := false
	var livePath string
	var liveQuery url.Values
	if input != nil && input.url != nil {
		livePath = input.url.Path
		liveQuery = input.url.Query()
	}
	for _, m := range pool {
		if m == nil || (!httpMockHasRequestNoise(m) && len(m.Spec.ReqBodyNoise) == 0) {
			continue
		}
		if input != nil && m.Spec.HTTPReq != nil {
			if string(m.Spec.HTTPReq.Method) != input.method {
				continue
			}
			if livePath != "" && !mayFitDynamicRoute(livePath, liveQuery, m, n) {
				continue
			}
		}
		hasMockNoise = true
		break
	}
	return markedFieldChecker{
		callKindNoise:  h.callKindUnionReqBodyNoise(mockDb, input, pool, n),
		userBody:       n.body,
		userURL:        n.url,
		userHeader:     userHdr,
		userHeaderPats: n.headerPats,
		hasMockNoise:   hasMockNoise,
	}
}

func (c markedFieldChecker) isEmpty() bool {
	return !c.strictKnownActive && !c.hasMockNoise && len(c.callKindNoise) == 0 && c.userBody.Empty() && len(c.userURL) == 0 && len(c.userHeader) == 0 && len(c.userHeaderPats) == 0
}

func mockWithCallKindNoise(m *models.Mock, callKindNoise map[string][]string) *models.Mock {
	if m == nil || len(callKindNoise) == 0 {
		return m
	}
	merged := mergeMarkSet(mergeMarkSet(nil, m.Spec.ReqBodyNoise), callKindNoise)
	mc := *m
	mc.Spec.ReqBodyNoise = merged
	return &mc
}

func (c markedFieldChecker) withStrictKnownDiffs(maskedDiffs []strictField) markedFieldChecker {
	out := c
	out.strictKnownActive = true
	if len(maskedDiffs) == 0 {
		out.unexcusedPaths = nil
		out.unexcusedHasBody = false
		out.unexcusedHasPath = false
		out.unexcusedHasQuery = false
		return out
	}
	unexcused := make(map[string]bool, len(maskedDiffs)*2)
	hasBody, hasPath, hasQuery := false, false, false
	for _, f := range maskedDiffs {
		p := f.diff.Path
		if p != "" {
			unexcused[p] = true
			lp := strings.ToLower(p)
			if lp != p {
				unexcused[lp] = true
			}
			if norm := normalizeIndexedArrayPath(p); norm != p {
				unexcused[norm] = true
			}
		}
		if f.shape != "" {
			unexcused[f.shape] = true
		}
		switch {
		case p == "body" || strings.HasPrefix(p, "body."):
			hasBody = true
		case p == "path" || strings.HasPrefix(p, "path."):
			hasPath = true
		case strings.HasPrefix(p, "query."):
			hasQuery = true
		}
	}
	out.unexcusedPaths = unexcused
	out.unexcusedHasBody = hasBody
	out.unexcusedHasPath = hasPath
	out.unexcusedHasQuery = hasQuery
	return out
}

func normalizeIndexedArrayPath(p string) string {
	if !strings.ContainsRune(p, '[') {
		return p
	}
	var sb strings.Builder
	sb.Grow(len(p))
	for i := 0; i < len(p); i++ {
		if p[i] == '[' {
			j := i + 1
			for j < len(p) && p[j] >= '0' && p[j] <= '9' {
				j++
			}
			if j > i+1 && j < len(p) && p[j] == ']' {
				sb.WriteString("[]")
				i = j
				continue
			}
		}
		sb.WriteByte(p[i])
	}
	return sb.String()
}

func regexPatternsCoverPair(pats []string, recVal, liveVal string) bool {
	if len(pats) == 0 {
		return true
	}
	recOK := recVal == ""
	liveOK := liveVal == ""
	for _, pat := range pats {
		re, err := regexp.Compile(pat)
		if err != nil {
			continue
		}
		if !recOK && re.MatchString(recVal) {
			recOK = true
		}
		if !liveOK && re.MatchString(liveVal) {
			liveOK = true
		}
		if recOK && liveOK {
			return true
		}
	}
	return recOK && liveOK
}

func (c markedFieldChecker) matchesCallKindKey(key, recVal, liveVal string) bool {
	if len(c.callKindNoise) == 0 {
		return false
	}
	if pats, ok := c.callKindNoise[key]; ok && regexPatternsCoverPair(pats, recVal, liveVal) {
		return true
	}
	norm := normalizeIndexedArrayPath(key)
	if norm != key {
		if pats, ok := c.callKindNoise[norm]; ok && regexPatternsCoverPair(pats, recVal, liveVal) {
			return true
		}
	}
	// Check ancestor prefixes (e.g. body.metadata marked excuses body.metadata.foo).
	cur := norm
	for {
		dot := strings.LastIndexByte(cur, '.')
		if dot <= 0 {
			break
		}
		cur = cur[:dot]
		if pats, ok := c.callKindNoise[cur]; ok && len(pats) == 0 {
			return true
		}
	}
	return false
}

// allowsDiff reports whether fieldPath is covered by an explicit noise mark
// (call-kind ReqBodyNoise union or user NoiseConfig) for (recVal, liveVal).
func (c markedFieldChecker) allowsDiff(fieldPath, recVal, liveVal string) bool {
	if c.isEmpty() {
		return false
	}
	if c.strictKnownActive {
		if len(c.unexcusedPaths) == 0 {
			return true
		}
		if c.unexcusedPaths[fieldPath] || c.unexcusedPaths[strings.ToLower(fieldPath)] {
			return false
		}
		if norm := normalizeIndexedArrayPath(fieldPath); norm != fieldPath && c.unexcusedPaths[norm] {
			return false
		}
		// Any sub-path (e.g. body.msg.url.amount or body.payload.acct) whose
		// enclosing field (e.g. body.msg) was NOT excused by strictKnown stays
		// unexcused.
		for cur := fieldPath; ; {
			dot := strings.LastIndexByte(cur, '.')
			if dot <= 0 {
				break
			}
			cur = cur[:dot]
			if c.unexcusedPaths[cur] || c.unexcusedPaths[strings.ToLower(cur)] {
				return false
			}
			if norm := normalizeIndexedArrayPath(cur); norm != cur && c.unexcusedPaths[norm] {
				return false
			}
		}
		switch {
		case fieldPath == "body" || strings.HasPrefix(fieldPath, "body."):
			if !c.unexcusedHasBody {
				return true
			}
			if c.unexcusedPaths["body"] {
				return false
			}
			return true
		case fieldPath == "path" || strings.HasPrefix(fieldPath, "path."):
			return !c.unexcusedHasPath
		case strings.HasPrefix(fieldPath, "query."):
			return !c.unexcusedPaths[fieldPath]
		case strings.HasPrefix(fieldPath, "header."):
			return !c.unexcusedPaths[strings.ToLower(fieldPath)]
		default:
			return !c.unexcusedPaths[fieldPath]
		}
	}
	switch {
	case strings.HasPrefix(fieldPath, "body."):
		if c.matchesCallKindKey(fieldPath, recVal, liveVal) {
			return true
		}
		stripped := strings.TrimPrefix(fieldPath, "body.")
		if c.matchesCallKindKey(stripped, recVal, liveVal) {
			return true
		}
		if !c.userBody.Empty() {
			norm := normalizeIndexedArrayPath(stripped)
			if c.userBody.Covers(stripped, recVal, false) && c.userBody.Covers(stripped, liveVal, false) {
				return true
			}
			if norm != stripped && c.userBody.Covers(norm, recVal, false) && c.userBody.Covers(norm, liveVal, false) {
				return true
			}
			if _, pats, noisy := c.userBody.Entry(stripped); noisy && len(pats) == 0 {
				return true
			}
			if norm != stripped {
				if _, pats, noisy := c.userBody.Entry(norm); noisy && len(pats) == 0 {
					return true
				}
			}
		}
	case fieldPath == "body":
		if c.matchesCallKindKey("body", recVal, liveVal) {
			return true
		}
		if !c.userBody.Empty() {
			if _, pats, noisy := c.userBody.Entry("body"); noisy && len(pats) == 0 {
				return true
			}
		}
	case strings.HasPrefix(fieldPath, "query."):
		qKey := strings.TrimPrefix(fieldPath, "query.")
		if c.matchesCallKindKey("url.query."+qKey, recVal, liveVal) || c.matchesCallKindKey(fieldPath, recVal, liveVal) {
			return true
		}
		if len(c.userURL) > 0 && maskURLNoise(recVal, c.userURL) == maskURLNoise(liveVal, c.userURL) {
			return true
		}
	case fieldPath == "path" || strings.HasPrefix(fieldPath, "path."):
		if c.matchesCallKindKey("url."+fieldPath, recVal, liveVal) || c.matchesCallKindKey(fieldPath, recVal, liveVal) {
			return true
		}
		if len(c.userURL) > 0 && maskURLNoise(recVal, c.userURL) == maskURLNoise(liveVal, c.userURL) {
			return true
		}
	case strings.HasPrefix(fieldPath, "header."):
		hk := strings.ToLower(strings.TrimPrefix(fieldPath, "header."))
		if c.matchesCallKindKey("header."+hk, recVal, liveVal) {
			return true
		}
		if c.userHeader[hk] {
			return true
		}
		if pats := c.userHeaderPats[hk]; len(pats) > 0 {
			recOK := recVal == ""
			liveOK := liveVal == ""
			for _, re := range pats {
				if !recOK && re.MatchString(recVal) {
					recOK = true
				}
				if !liveOK && re.MatchString(liveVal) {
					liveOK = true
				}
				if recOK && liveOK {
					return true
				}
			}
		}
	default:
		if c.matchesCallKindKey(fieldPath, recVal, liveVal) {
			return true
		}
	}
	return false
}

// allowsUserDiff reports whether fieldPath is explicitly excused by user
// NoiseConfig (never by learned ReqBodyNoise marks or strictKnownActive).
func (c markedFieldChecker) allowsUserDiff(fieldPath, recVal, liveVal string) bool {
	switch {
	case strings.HasPrefix(fieldPath, "body."):
		if !c.userBody.Empty() {
			stripped := strings.TrimPrefix(fieldPath, "body.")
			norm := normalizeIndexedArrayPath(stripped)
			if c.userBody.Covers(stripped, recVal, false) && c.userBody.Covers(stripped, liveVal, false) {
				return true
			}
			if norm != stripped && c.userBody.Covers(norm, recVal, false) && c.userBody.Covers(norm, liveVal, false) {
				return true
			}
			if _, pats, noisy := c.userBody.Entry(stripped); noisy && len(pats) == 0 {
				return true
			}
			if norm != stripped {
				if _, pats, noisy := c.userBody.Entry(norm); noisy && len(pats) == 0 {
					return true
				}
			}
		}
	case fieldPath == "body":
		if !c.userBody.Empty() {
			if _, pats, noisy := c.userBody.Entry("body"); noisy && len(pats) == 0 {
				return true
			}
		}
	case strings.HasPrefix(fieldPath, "query."):
		if len(c.userURL) > 0 && maskURLNoise(recVal, c.userURL) == maskURLNoise(liveVal, c.userURL) {
			return true
		}
	case fieldPath == "path" || strings.HasPrefix(fieldPath, "path."):
		if len(c.userURL) > 0 && maskURLNoise(recVal, c.userURL) == maskURLNoise(liveVal, c.userURL) {
			return true
		}
	case strings.HasPrefix(fieldPath, "header."):
		hk := strings.ToLower(strings.TrimPrefix(fieldPath, "header."))
		if c.userHeader[hk] {
			return true
		}
		if pats := c.userHeaderPats[hk]; len(pats) > 0 {
			recOK := recVal == ""
			liveOK := liveVal == ""
			for _, re := range pats {
				if !recOK && re.MatchString(recVal) {
					recOK = true
				}
				if !liveOK && re.MatchString(liveVal) {
					liveOK = true
				}
				if recOK && liveOK {
					return true
				}
			}
		}
	}
	return false
}

func pathHasEmptySegmentMismatch(recPath, livePath string) bool {
	rSegs := strings.Split(recPath, "/")
	lSegs := strings.Split(livePath, "/")
	if len(rSegs) != len(lSegs) {
		return false
	}
	for i := range rSegs {
		if (rSegs[i] == "") != (lSegs[i] == "") {
			return true
		}
	}
	return false
}

func containsMockName(recs []*models.Mock, name string) bool {
	if name == "" {
		return false
	}
	for _, m := range recs {
		if m != nil && m.Name == name {
			return true
		}
	}
	return false
}

// testStartDistanceOf returns the absolute distance between the live call's
// elapsed time since the currently open test started and m's recorded elapsed
// time since its owning test's window started. Returns (0, false) when either
// side lacks a recorded window or test-open timestamp.
func testStartDistanceOf(
	m *models.Mock,
	sched *models.WindowSchedule,
	liveElapsed time.Duration,
	hasLiveElapsed bool,
) (time.Duration, bool) {
	if !hasLiveElapsed || sched == nil || sched.Len() == 0 || m == nil {
		return 0, false
	}
	recAt := recordedTimestampOf(m)
	if recAt.IsZero() {
		return 0, false
	}
	idx, ok := sched.EdgeOwner(m)
	if !ok {
		idx, _, ok = sched.OwnerOf(recAt, 0)
	}
	if !ok || idx < 0 || idx >= sched.Len() {
		return 0, false
	}
	recStart := sched.Window(idx).Start
	if recStart.IsZero() {
		return 0, false
	}
	recElapsed := recAt.Sub(recStart)
	if recElapsed < 0 {
		recElapsed = 0
	}
	d := liveElapsed - recElapsed
	if d < 0 {
		d = -d
	}
	return d, true
}

// selectOneDoorDynamicCandidates selects the winning equivalence class across
// marked and unmarked fitting candidates using the unified four-level order:
//
//  0. Preserve clock-distance consistency (no clock mismatch ahead of mismatched).
//  1. Fewest differing values, marked and unmarked fields counted alike
//     (breaking exact diffCount ties by app-made ahead of unclear and exact path).
//  2. Recording owned by the currently open test (own(m) == true).
//  3. Distance of the time since the test's start (differences under 1 ms tie).
//  4. Recorded order (preserved stably for downstream cursor picking).
func selectOneDoorDynamicCandidates(
	appCands []dynamicMatchCandidate,
	unclearCands []dynamicMatchCandidate,
	own func(*models.Mock) bool,
	livePath string,
	mockDb integrations.MockMemDb,
	bindingStore *dynamicValTestBindings,
	testStamp uint64,
	deferExactTZFilter bool,
) (chosen []dynamicMatchCandidate, isUnclear bool) {
	all := make([]dynamicMatchCandidate, 0, len(appCands)+len(unclearCands))
	all = append(all, appCands...)
	all = append(all, unclearCands...)
	if len(all) == 0 {
		return nil, false
	}

	// Step 0: prefer candidates without a clock-distance mismatch, keeping
	// equal-date and moved-date fits competing in served order.
	var noClock []dynamicMatchCandidate
	for _, c := range all {
		if !c.hasClockMismatch {
			noClock = append(noClock, c)
		}
	}
	if len(noClock) > 0 {
		if !deferExactTZFilter {
			var exact []dynamicMatchCandidate
			for _, c := range noClock {
				if !c.hasTimeDiff || c.allTimeDiffsExactTZ {
					exact = append(exact, c)
				}
			}
			if len(exact) > 0 {
				noClock = exact
			}
		}
		for i := 0; i < len(noClock); {
			j := i + 1
			for j < len(noClock) && noClock[j].equalLeaves == noClock[i].equalLeaves {
				j++
			}
			if j-i > 1 {
				sub := noClock[i:j]
				sort.SliceStable(sub, func(a, b int) bool {
					return servedBefore(sub[a].mock, sub[b].mock)
				})
			}
			i = j
		}
		all = noClock
	}

	// Step 1: fewest differing values, marked fields included. When an equal
	// date at the wrong clock distance competes with a moved date at the exact
	// clock/period distance, do not penalize the moved date field against the
	// raw-equal wrong-distance date so served order decides fairly between them.
	hasWrongDist := false
	for _, c := range all {
		if c.equalClockDateWrongDist {
			hasWrongDist = true
			break
		}
	}
	effDiff := func(c dynamicMatchCandidate) int {
		d := c.diffCount
		if hasWrongDist && c.hasTimeDiff && !c.hasClockMismatch && c.allTimeDiffsExactTZ && len(c.timePairs) > 0 {
			d -= len(c.timePairs)
			if d < 0 {
				d = 0
			}
		}
		return d
	}
	minDiff := effDiff(all[0])
	for _, c := range all[1:] {
		if d := effDiff(c); d < minDiff {
			minDiff = d
		}
	}
	var bestDiff []dynamicMatchCandidate
	for _, c := range all {
		if effDiff(c) == minDiff {
			bestDiff = append(bestDiff, c)
		}
	}
	all = bestDiff

	// Within equal diffCount, prefer app-made (!anyUnclear) over unclear,
	// and exact path over differing path.
	var appOnly []dynamicMatchCandidate
	for _, c := range all {
		if !c.anyUnclear {
			appOnly = append(appOnly, c)
		}
	}
	if len(appOnly) > 0 {
		all = appOnly
	} else if len(all) > 1 {
		minUnclear := all[0].unclearCount
		for _, c := range all[1:] {
			if c.unclearCount < minUnclear {
				minUnclear = c.unclearCount
			}
		}
		var bestUnclear []dynamicMatchCandidate
		for _, c := range all {
			if c.unclearCount == minUnclear {
				bestUnclear = append(bestUnclear, c)
			}
		}
		if len(bestUnclear) > 0 && len(bestUnclear) < len(all) {
			all = bestUnclear
		}
	}
	if len(all) > 1 && livePath != "" {
		skipSamePathForClockDate := false
		if urlPathHasClockDateOrTime(livePath) {
			for _, c := range all {
				if c.hasTimeDiff && !c.equalClockDateWrongDist {
					skipSamePathForClockDate = true
					break
				}
			}
		}
		if !skipSamePathForClockDate {
			var samePath []dynamicMatchCandidate
			for _, c := range all {
				if c.mock != nil && c.mock.Spec.HTTPReq != nil {
					if rp, _ := recordedStrictURL(c.mock); rp == livePath {
						samePath = append(samePath, c)
					}
				}
			}
			if len(samePath) > 0 {
				all = samePath
			}
		}
	}

	// Step 2: recording's owner is this test, and inside the open test's
	// active recorded window whenever an in-window candidate fits.
	if len(all) > 1 && own != nil {
		var owned []dynamicMatchCandidate
		for _, c := range all {
			if own(c.mock) {
				owned = append(owned, c)
			}
		}
		if len(owned) > 0 {
			all = owned
		}
	}
	if len(all) > 1 {
		if winStart, winEnd, hasWin := httpActiveRecordedWindow(mockDb); hasWin {
			var inWin []dynamicMatchCandidate
			for _, c := range all {
				if httpMockInRecordedWindow(c.mock, winStart, winEnd) {
					inWin = append(inWin, c)
				}
			}
			if len(inWin) > 0 {
				all = inWin
			}
		}
	}

	// When overlap-window planning placed all tied candidates into Concurrent
	// in planned order (this test's planned recording first, neighbours after),
	// preserve that planned order directly rather than reordering by elapsed
	// time or raw recorded timestamp.
	allConcurrent := len(all) > 1
	for _, c := range all {
		if c.mock == nil || !c.mock.TestModeInfo.Concurrent {
			allConcurrent = false
			break
		}
	}
	if allConcurrent {
		return all, all[0].anyUnclear
	}

	// Step 3: distance of time since the test's start decides ONLY WHICH TEST a
	// recording comes from, never which of several recordings of the SAME test; within one test recorded order (Step 4) always decides.
	if len(all) > 1 && mockDb != nil {
		allOwnedByOpen := own != nil
		for _, c := range all {
			if !allOwnedByOpen || !own(c.mock) {
				allOwnedByOpen = false
				break
			}
		}
		if !allOwnedByOpen {
			var sched *models.WindowSchedule
			if rwr, ok := mockDb.(integrations.RecordedWindowsReader); ok {
				sched = rwr.RecordedWindows()
			}
			var liveElapsed time.Duration
			hasLiveElapsed := false
			if bindingStore != nil && testStamp != 0 {
				bindingStore.mu.RLock()
				if openedAt, ok := bindingStore.stampOpenedAt[testStamp]; ok && !openedAt.IsZero() {
					liveElapsed = time.Since(openedAt)
					if liveElapsed < 0 {
						liveElapsed = 0
					}
					hasLiveElapsed = true
				}
				bindingStore.mu.RUnlock()
			}
			if sched != nil && hasLiveElapsed {
				ownerIdx := make([]int, len(all))
				dists := make([]time.Duration, len(all))
				hasDist := make([]bool, len(all))
				distinctTests := make(map[int]struct{}, 4)
				for i, c := range all {
					ownerIdx[i] = -1
					if c.mock == nil {
						continue
					}
					idx, ok := sched.EdgeOwner(c.mock)
					if !ok {
						if recAt := recordedTimestampOf(c.mock); !recAt.IsZero() {
							idx, _, ok = sched.OwnerOf(recAt, 0)
						}
					}
					if !ok || idx < 0 || idx >= sched.Len() {
						continue
					}
					ownerIdx[i] = idx
					distinctTests[idx] = struct{}{}
					if d, dok := testStartDistanceOf(c.mock, sched, liveElapsed, true); dok {
						dists[i] = d
						hasDist[i] = true
					}
				}
				// Only apply elapsed-time distance when tied candidates actually
				// span multiple distinct tests. Within any winning test, keep all
				// of its recordings so Step 4 preserves recorded order.
				if len(distinctTests) > 1 {
					minByTest := make(map[int]time.Duration, len(distinctTests))
					var globalMin time.Duration
					hasGlobalMin := false
					for i := range all {
						if !hasDist[i] || ownerIdx[i] < 0 {
							continue
						}
						idx := ownerIdx[i]
						d := dists[i]
						if prev, seen := minByTest[idx]; !seen || d < prev {
							minByTest[idx] = d
						}
						if !hasGlobalMin || d < globalMin {
							globalMin = d
							hasGlobalMin = true
						}
					}
					if hasGlobalMin {
						var nearTests []dynamicMatchCandidate
						for i, c := range all {
							idx := ownerIdx[i]
							if idx >= 0 {
								if td, ok := minByTest[idx]; ok && td-globalMin < time.Millisecond {
									nearTests = append(nearTests, c)
								}
							}
						}
						if len(nearTests) > 0 {
							all = nearTests
						}
					}
				}
			}
		}
	}

	// Step 4: served order (plan order when shared/concurrent, else recorded order).
	if len(all) > 1 {
		sort.SliceStable(all, func(i, j int) bool {
			return servedBefore(all[i].mock, all[j].mock)
		})
	}
	return all, all[0].anyUnclear
}
