package http

import (
	"context"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mismatch"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
)

// bodyFieldsDiffering names, sorted, the request-body fields ("body.ts") at
// which live, the call's body, differs from x's, as sameCallBodies compares
// them, a field only the call holds among them: marking each as
// request-body noise makes x the call's own recording. None where the
// bodies have no fields to compare (neither JSON nor a form), or are not
// the same kind of JSON document.
func (h *HTTP) bodyFieldsDiffering(x *models.Mock, live *mocknoise.JSONBody, userBodyNoise map[string][]string) []string {
	recorded, ok := h.ownBodies.read(x)
	return bodyFieldsOf(mocknoise.SameCallDrift(httpNoiseAdapter{}, x, recorded.json(), ok, live, userBodyNoise))
}

// bodyFieldsOf names, sorted, the request-body fields of drift
// (SameCallDrift's), the whole body ("body") not among them.
func bodyFieldsOf(drift map[string][]string) []string {
	var out []string
	for p := range drift {
		if strings.HasPrefix(p, "body.") {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

// urlNoiseEntry is the keploy.yml url-noise key (test.globalNoise.global.url,
// a regex MatchURLPath masks a path with) that makes recorded, a recorded
// path, match each path that differs from it only at the segments differs
// names (idPlacesDiffering's url.path.<i>): anchored to the whole path,
// every other segment as it is, an all-digit segment as [0-9]+ and any other
// as [^/]+. It is written Go-quoted, which YAML reads as the same string.
func urlNoiseEntry(recorded string, differs []string) string {
	varied := map[string]bool{}
	for _, d := range differs {
		varied[strings.TrimPrefix(d, "url.path.")] = true
	}
	segs := strings.Split(strings.TrimPrefix(recorded, "/"), "/")
	for i, s := range segs {
		switch {
		case !varied[strconv.Itoa(i)]:
			segs[i] = regexp.QuoteMeta(s)
		case reSegAllDigits.MatchString(s):
			segs[i] = "[0-9]+"
		default:
			segs[i] = "[^/]+"
		}
	}
	return strconv.Quote("^/" + strings.Join(segs, "/") + "$")
}

// requestBodyNoiseEntries are the keploy.yml request-body noise entries
// (test.globalNoise.global.requestbody, root-relative keys) that excuse the
// body fields fields names ("body.ts"), each Go-quoted, which YAML reads as
// the same string, with no patterns: `"ts": []`.
func requestBodyNoiseEntries(fields []string) string {
	entries := make([]string, 0, len(fields))
	for _, f := range fields {
		entries = append(entries, strconv.Quote(strings.TrimPrefix(f, "body."))+": []")
	}
	return strings.Join(entries, ", ")
}

const (
	minTokenDigitCore = 6
	minTokenIDCore    = 8
	minTokenTotalLen  = 16
)

// queryValueEntry is the url-noise regex that matches a whole query value
// of class, a dynamic type-class queryValueTypeClass gives: the class's own
// shape (a digit run of minDynamicQueryDigits or more, a uuid, long hex),
// and for a long token, the members' common literal prefix and suffix
// (trimmed to separator boundaries and regexp-quoted) around the varying
// part's own id class and length, with the core regex itself requiring a
// digit and the class's minimum length. Returns "" when no entry can be
// confined without matching "/" (paths) or values the matcher never calls an
// id (plain words, letter-only cores, snake_case enums, short digit runs).
func queryValueEntry(class string, members []string) string {
	switch class {
	case "digits":
		return "^[0-9]{" + strconv.Itoa(minDynamicQueryDigits) + ",}$"
	case "uuid":
		return reSegUUID.String()
	case "hex":
		return reSegLongHex.String()
	case "token":
		return tokenQueryValueEntry(members)
	default:
		return ""
	}
}

func isASCIIAlnum(r rune) bool {
	return (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
}

func isASCIIAlpha(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
}

func hasASCIIAlpha(s string) bool {
	for _, r := range s {
		if isASCIIAlpha(r) {
			return true
		}
	}
	return false
}

// tokenQueryValueEntry confines a "token" query id to its common literal
// prefix and suffix around a narrow id-shaped varying core (uuid, digits,
// hex, or a prefix-labeled alphanumeric id). Every emitted hex or alnum core
// pattern syntactically requires at least one ASCII digit and the "token"
// class's total length floor, so letter-only values (class "") never match.
// Any member containing "/" or lacking a narrow id-shaped core returns "",
// so the next step names the record step alone.
func tokenQueryValueEntry(members []string) string {
	var toks []string
	for _, m := range members {
		if queryValueTypeClass(m) != "token" {
			continue
		}
		if strings.ContainsRune(m, '/') {
			return ""
		}
		toks = append(toks, m)
	}
	if len(toks) < 2 {
		return ""
	}
	prefix, suffix := commonTokenAffixes(toks)
	cores := make([]string, len(toks))
	for i, t := range toks {
		cores[i] = t[len(prefix) : len(t)-len(suffix)]
		if cores[i] == "" {
			return ""
		}
	}
	corePat := tokenCorePattern(cores, prefix, suffix)
	if corePat == "" {
		return ""
	}
	return "^" + regexp.QuoteMeta(prefix) + corePat + regexp.QuoteMeta(suffix) + "$"
}

// commonTokenAffixes extracts the longest common prefix and non-overlapping
// suffix of toks, trimmed to non-alphanumeric separator boundaries so a
// coincidental shared character inside the random id body is not baked into
// the literal affix.
func commonTokenAffixes(toks []string) (prefix, suffix string) {
	rawPre := toks[0]
	for _, t := range toks[1:] {
		i := 0
		for i < len(rawPre) && i < len(t) {
			r1, w1 := utf8.DecodeRuneInString(rawPre[i:])
			r2, _ := utf8.DecodeRuneInString(t[i:])
			if r1 != r2 {
				break
			}
			i += w1
		}
		rawPre = rawPre[:i]
	}
	preEnd := 0
	for i := 0; i < len(rawPre); {
		r, w := utf8.DecodeRuneInString(rawPre[i:])
		if !isASCIIAlnum(r) {
			preEnd = i + w
		}
		i += w
	}
	prefix = rawPre[:preEnd]

	rawSuf := toks[0][len(prefix):]
	for _, t := range toks[1:] {
		rem := t[len(prefix):]
		for len(rawSuf) > 0 {
			if len(rawSuf) <= len(rem) && strings.HasSuffix(rem, rawSuf) {
				break
			}
			_, w := utf8.DecodeRuneInString(rawSuf)
			rawSuf = rawSuf[w:]
		}
	}
	for i := 0; i < len(rawSuf); {
		r, w := utf8.DecodeRuneInString(rawSuf[i:])
		if !isASCIIAlnum(r) {
			suffix = rawSuf[i:]
			break
		}
		i += w
	}
	return prefix, suffix
}

// digitCorePattern builds an RE2 pattern over [charClass] that:
//  1. matches every string of length >= minLen over [charClass] containing at
//     least one ASCII digit [0-9], and
//  2. matches only strings of length >= minMatch containing at least one ASCII
//     digit [0-9] (with 1 <= minMatch <= minLen).
//
// Each branch has the form C{a,}[0-9]C{b,} with a+1+b == minMatch, so every
// match has length >= minMatch and includes a digit; stepping a by
// (minLen - minMatch + 1) covers every digit position 0..minLen-1. Returns ""
// when minMatch < 1 or minMatch > minLen.
func digitCorePattern(charClass string, minLen, minMatch int) string {
	if minMatch < 1 || minMatch > minLen {
		return ""
	}
	c := "[" + charClass + "]"
	quant := func(n int) string {
		switch n {
		case 0:
			return "*"
		case 1:
			return "+"
		default:
			return "{" + strconv.Itoa(n) + ",}"
		}
	}
	step := minLen - minMatch + 1
	var branches []string
	for a := 0; ; a += step {
		if a > minMatch-1 {
			a = minMatch - 1
		}
		b := minMatch - 1 - a
		branches = append(branches, c+quant(a)+"[0-9]"+c+quant(b))
		if a == minMatch-1 {
			break
		}
	}
	if len(branches) == 1 {
		return branches[0]
	}
	return "(?:" + strings.Join(branches, "|") + ")"
}

// tokenCorePattern returns the regex fragment for the varying cores of a
// token query id, or "" when the cores do not share a narrow id shape.
func tokenCorePattern(cores []string, prefix, suffix string) string {
	allUUID := true
	for _, c := range cores {
		if !reSegUUID.MatchString(c) {
			allUUID = false
			break
		}
	}
	if allUUID {
		return strings.TrimSuffix(strings.TrimPrefix(reSegUUID.String(), "^"), "$")
	}

	minLen, maxLen := len(cores[0]), len(cores[0])
	allDigits := true
	allHex := true
	allAlnum := true
	everyHasDigit := true
	everyHasAlpha := true
	hasLower, hasUpper := false, false
	for _, c := range cores {
		minLen = min(minLen, len(c))
		maxLen = max(maxLen, len(c))
		cDigit, cAlpha := false, false
		for i := 0; i < len(c); i++ {
			b := c[i]
			switch {
			case b >= '0' && b <= '9':
				cDigit = true
			case b >= 'a' && b <= 'f':
				allDigits = false
				cAlpha = true
				hasLower = true
			case b >= 'A' && b <= 'F':
				allDigits = false
				cAlpha = true
				hasUpper = true
			case b >= 'g' && b <= 'z':
				allDigits = false
				allHex = false
				cAlpha = true
				hasLower = true
			case b >= 'G' && b <= 'Z':
				allDigits = false
				allHex = false
				cAlpha = true
				hasUpper = true
			default:
				allDigits = false
				allHex = false
				allAlnum = false
			}
		}
		if !cDigit {
			everyHasDigit = false
		}
		if !cAlpha {
			everyHasAlpha = false
		}
	}

	hasPrefixLabel := hasASCIIAlpha(prefix)
	affixHasAlpha := hasPrefixLabel || hasASCIIAlpha(suffix)
	affixLen := len(prefix) + len(suffix)
	minMatch := max(minTokenIDCore, minTokenTotalLen-affixLen)

	if allDigits {
		minReq := minDynamicQueryDigits
		if hasPrefixLabel {
			minReq = minTokenDigitCore
		}
		if minLen < minReq {
			return ""
		}
		if minLen == maxLen {
			return "[0-9]{" + strconv.Itoa(minLen) + "}"
		}
		return "[0-9]{" + strconv.Itoa(minLen) + ",}"
	}
	if allHex && everyHasDigit && affixHasAlpha {
		minReq := 16
		if hasPrefixLabel {
			minReq = minTokenIDCore
		}
		if minLen < minReq {
			return ""
		}
		switch {
		case hasLower && !hasUpper:
			return digitCorePattern("0-9a-f", minLen, minMatch)
		case hasUpper && !hasLower:
			return digitCorePattern("0-9A-F", minLen, minMatch)
		default:
			return digitCorePattern("0-9a-fA-F", minLen, minMatch)
		}
	}
	if allAlnum && hasPrefixLabel && everyHasDigit && everyHasAlpha && minLen >= minTokenIDCore {
		switch {
		case hasLower && !hasUpper:
			return digitCorePattern("0-9a-z", minLen, minMatch)
		case hasUpper && !hasLower:
			return digitCorePattern("0-9A-Z", minLen, minMatch)
		default:
			return digitCorePattern("0-9A-Za-z", minLen, minMatch)
		}
	}
	return ""
}

// collectWinningExcusals computes the deterministic outgoing header and
// non-header field ("path", "query.<name>", "body") env-rewrite excusals for
// the single winning mock x (pure read; zero side effects). Called once after
// the winning mock has been selected so rejected candidate mocks never emit
// AnswerHeaderExcused reports.
func (h *HTTP) collectWinningExcusals(ctx context.Context, input *req, x *models.Mock, headerNoise, bodyNoise map[string][]string, urlNoise []string, mockDb integrations.MockMemDb, strictMode bool) ([]envrewrite.HeaderExcusal, []envrewrite.FieldExcusal) {
	if !envrewrite.Active(ctx) || input == nil || x == nil || x.Spec.HTTPReq == nil {
		return nil, nil
	}
	livePath := ""
	var liveQuery url.Values
	if input.url != nil {
		livePath, liveQuery = input.url.Path, input.url.Query()
	}
	absentVerdict := integrations.AbsentVerdictFor(mockDb, x)
	absentNames := integrations.AbsentNamesFor(mockDb)
	absentBucket := absentHeaderBucketFrom(ctx)
	host := liveHost(input)
	if strictMode {
		n := h.newStrictNoiseFor(ctx, input, headerNoise, bodyNoise, urlNoise).withSources(mockDb).withAbsentBucket(absentBucket)
		k := newStrictKnown(x, n, nil)
		k.envCtx = ctx
		recPath, recQuery := recordedStrictURL(x)
		_, pathExc := k.pathDiffsWithExcusals(recPath, livePath)
		_, queryExc := k.queryDiffsWithExcusals(recQuery, liveQuery)
		_, hdrExc := k.headerDiffsWithExcusalsVerdict(x.Spec.HTTPReq.Header, input.header, input.sentBody(), absentVerdict, host)
		_, bodyExc := k.bodyDiffsWithExcusals(x.Spec.HTTPReq, input)
		var fieldExc []envrewrite.FieldExcusal
		fieldExc = append(fieldExc, pathExc...)
		fieldExc = append(fieldExc, queryExc...)
		fieldExc = append(fieldExc, bodyExc...)
		return hdrExc, fieldExc
	}
	_, hdrExc := h.headersContainKeysWithAbsentCtx(ctx, x.Spec.HTTPReq.Header, input.header, headerNoise, x.Spec.Metadata, absentVerdict, absentNames, absentBucket, host)
	var fieldExc []envrewrite.FieldExcusal
	if pathExc, ok := h.collectLaxPathExcusal(ctx, x.Spec.HTTPReq.URL, livePath, urlNoise); ok {
		fieldExc = append(fieldExc, pathExc)
	}
	fieldExc = append(fieldExc, h.collectLaxQueryExcusals(ctx, x.Spec.HTTPReq.URLParams, liveQuery, urlNoise)...)
	fieldExc = append(fieldExc, h.collectLaxBodyExcusals(ctx, x.Spec.HTTPReq.EffectiveBody(), input.body)...)
	return hdrExc, fieldExc
}

func (h *HTTP) collectLaxPathExcusal(ctx context.Context, mockURL, livePath string, urlNoise []string) (envrewrite.FieldExcusal, bool) {
	mockPath, ok := recordedURLPath(mockURL)
	if !ok || mockPath == livePath {
		return envrewrite.FieldExcusal{}, false
	}
	if len(urlNoise) > 0 {
		noiseRes := compileURLNoise(h.Logger, urlNoise)
		if maskURLNoise(mockPath, noiseRes) == maskURLNoise(livePath, noiseRes) {
			return envrewrite.FieldExcusal{}, false
		}
	}
	if keys, matched := envrewrite.MatchValue(ctx, mockPath, livePath); matched {
		return envrewrite.SubstitutedFieldExcusal("path", keys), true
	}
	return envrewrite.FieldExcusal{}, false
}

func (h *HTTP) collectLaxQueryExcusals(ctx context.Context, mockParams map[string]string, liveQuery url.Values, urlNoise []string) []envrewrite.FieldExcusal {
	if len(mockParams) == 0 {
		return nil
	}
	var (
		excusals      []envrewrite.FieldExcusal
		noiseRes      []*regexp.Regexp
		noiseCompiled bool
	)
	for _, key := range slices.Sorted(maps.Keys(mockParams)) {
		if strings.HasPrefix(strings.ToLower(key), "keploy") {
			continue
		}
		recorded := mockParams[key]
		liveVals, exists := liveQuery[key]
		if !exists {
			if keys, emptied := envrewrite.MatchEmptied(ctx, recorded); emptied {
				excusals = append(excusals, envrewrite.EmptiedFieldExcusal("query."+key, keys))
			}
			continue
		}
		actual := strings.Join(liveVals, ", ")
		if recorded == actual {
			continue
		}
		if !noiseCompiled {
			noiseRes, noiseCompiled = compileURLNoise(h.Logger, urlNoise), true
		}
		recVals := strings.Split(recorded, ", ")
		if len(recVals) == len(liveVals) && slices.Equal(maskAndSort(recVals, noiseRes), maskAndSort(liveVals, noiseRes)) {
			continue
		}
		if keys, matched := envrewrite.MatchValue(ctx, recorded, actual); matched {
			excusals = append(excusals, envrewrite.SubstitutedFieldExcusal("query."+key, keys))
			continue
		}
		if len(recVals) != len(liveVals) {
			continue
		}
		rv, av := maskAndSort(recVals, noiseRes), maskAndSort(liveVals, noiseRes)
		var memberKeys []string
		for i := range rv {
			if rv[i] == av[i] {
				continue
			}
			if keys, matched := envrewrite.MatchValue(ctx, rv[i], av[i]); matched {
				memberKeys = append(memberKeys, keys...)
			}
		}
		if len(memberKeys) > 0 {
			excusals = append(excusals, envrewrite.SubstitutedFieldExcusal("query."+key, memberKeys))
		}
	}
	return excusals
}

func (h *HTTP) collectLaxBodyExcusals(ctx context.Context, mockBody string, liveBody []byte) []envrewrite.FieldExcusal {
	liveBodyStr := string(liveBody)
	if mockBody == liveBodyStr {
		return nil
	}
	if pkg.IsJSON(liveBody) && pkg.IsJSON([]byte(mockBody)) {
		rv, rok := decodeJSONDoc([]byte(mockBody))
		lv, lok := decodeJSONDoc(liveBody)
		var track bodyEnvTracker
		if rok && lok {
			if !collectJSONEnvKeys(ctx, rv, lv, &track) {
				return nil // semantically identical JSON (e.g., key order or whitespace)
			}
		}
		if !envrewrite.MatchJSONBody(ctx, []byte(mockBody), liveBody) {
			return nil
		}
		if !track.empty() {
			return track.excusals()
		}
		if keys, matched := envrewrite.MatchValue(ctx, mockBody, liveBodyStr); matched {
			return []envrewrite.FieldExcusal{envrewrite.SubstitutedFieldExcusal("body", keys)}
		}
		return []envrewrite.FieldExcusal{envrewrite.SubstitutedFieldExcusal("body", nil)}
	}
	if keys, matched := envrewrite.MatchValue(ctx, mockBody, liveBodyStr); matched {
		return []envrewrite.FieldExcusal{envrewrite.SubstitutedFieldExcusal("body", keys)}
	}
	return nil
}

func collectJSONEnvKeys(ctx context.Context, r, l interface{}, track *bodyEnvTracker) (differs bool) {
	if jsonKind(r) != jsonKind(l) {
		if l == nil {
			if rs, ok := r.(string); ok {
				if keys, matched := envrewrite.MatchEmptied(ctx, rs); matched {
					track.addEmp(keys)
				}
			}
		}
		return true
	}
	switch rv := r.(type) {
	case map[string]interface{}:
		lv := l.(map[string]interface{})
		for _, key := range slices.Sorted(maps.Keys(rv)) {
			rc := rv[key]
			lc, inLive := lv[key]
			if !inLive {
				differs = true
				if rs, ok := rc.(string); ok {
					if keys, matched := envrewrite.MatchEmptied(ctx, rs); matched {
						track.addEmp(keys)
					}
				}
				continue
			}
			if collectJSONEnvKeys(ctx, rc, lc, track) {
				differs = true
			}
		}
		for key := range lv {
			if _, inRec := rv[key]; !inRec {
				differs = true
			}
		}
		return differs
	case []interface{}:
		lv := l.([]interface{})
		if len(rv) != len(lv) {
			return true
		}
		for i := range rv {
			if collectJSONEnvKeys(ctx, rv[i], lv[i], track) {
				differs = true
			}
		}
		return differs
	default:
		if sameScalar(r, l) {
			return false
		}
		rs, okR := r.(string)
		ls, okL := l.(string)
		if okR && okL {
			if keys, matched := envrewrite.MatchValue(ctx, rs, ls); matched {
				track.addSub(keys)
			}
		}
		return true
	}
}

// reportFieldExcusals reports the winning mock's deterministically excused
// outgoing request header and non-header field differences via
// models.ReportAnswer, stamped with the call's round (integrations.StampMark).
// Never includes raw request or env values.
func reportFieldExcusals(ctx context.Context, input *req, x *models.Mock, headerExcusals []envrewrite.HeaderExcusal, fieldExcusals []envrewrite.FieldExcusal, call integrations.CallRound) {
	if (len(headerExcusals) == 0 && len(fieldExcusals) == 0) || input == nil || x == nil || x.Spec.HTTPReq == nil {
		return
	}
	path, dest := "/", input.header.Get("Host")
	if input.url != nil {
		if escaped := input.url.EscapedPath(); escaped != "" {
			path = escaped
		}
		if dest == "" {
			dest = input.url.Host
		}
	}
	liveCall := placesOf(x).summary(input.method, path)
	r := envrewrite.BuildFieldExcusalReport(mismatch.ProtocolHTTP, liveCall, dest, x.Name, headerExcusals, fieldExcusals)
	if r == nil {
		return
	}
	r.PathTag = models.URLPathTag(ctx, input.method, input.url)
	integrations.StampMark(r, call)
	models.ReportAnswer(ctx, r)
}
