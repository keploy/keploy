package http

import (
	"errors"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/models"
)

// URLRedactionSiteKind identifies where a value sits in an HTTP/1.1 request
// URL when verifying a redacted recording against a live request.
type URLRedactionSiteKind int

const (
	// URLRedactionQueryParam is a query parameter's value; Name is the
	// parameter name.
	URLRedactionQueryParam URLRedactionSiteKind = iota + 1
	// URLRedactionPathSegment is a path segment in the request URL.
	URLRedactionPathSegment
)

// URLRedactionSite identifies the URL location passed to a registered
// URLRedaction callback.
type URLRedactionSite struct {
	Kind URLRedactionSiteKind
	Name string
}

// URLRedaction maps a live request URL value at site to the exact redacted
// stand-in the recorder wrote into the mock. ok is false where the recorder
// would have left live alone or cannot distinguish values at site.
type URLRedaction func(site URLRedactionSite, live string) (redacted string, ok bool)

var (
	urlRedaction      atomic.Pointer[URLRedaction]
	urlRedactionEpoch atomic.Uint64
)

// SetURLRedaction registers f as HTTP/1.1 URL replay's deterministic redaction
// callback, and nil removes it (falling back to literal comparison).
func SetURLRedaction(f URLRedaction) {
	urlRedactionEpoch.Add(1)
	if f == nil {
		urlRedaction.Store(nil)
		return
	}
	urlRedaction.Store(&f)
}

func hasURLRedaction() bool {
	return urlRedaction.Load() != nil
}

// errAmbiguousRedactedURL is returned when several equal-tier redacted URL
// recordings with different recorded URLs and different responses match the
// same live request.
var errAmbiguousRedactedURL = errors.New("ambiguous redacted HTTP URL match: multiple recordings with different URLs and responses matched")

// quoteMetaBytes are the bytes regexp.QuoteMeta escapes.
const quoteMetaBytes = `\.+*?()|[]{}^$`

// quotedNoiseLiteralEquals reports whether entry is an anchored,
// regexp.QuoteMeta-escaped literal (^QuoteMeta(val)$) matching val, with zero
// allocations.
func quotedNoiseLiteralEquals(entry, val string) bool {
	if len(val) == 0 || len(entry) < len(val)+2 || entry[0] != '^' || entry[len(entry)-1] != '$' {
		return false
	}
	if entry[1] != '\\' && entry[1] != val[0] {
		return false
	}
	p := entry[1 : len(entry)-1]
	vi := 0
	for i := 0; i < len(p); i++ {
		c := p[i]
		if c == '\\' {
			if i+1 == len(p) || !strings.ContainsRune(quoteMetaBytes, rune(p[i+1])) {
				return false
			}
			i++
			c = p[i]
		} else if strings.ContainsRune(quoteMetaBytes, rune(c)) {
			return false
		}
		if vi >= len(val) || val[vi] != c {
			return false
		}
		vi++
	}
	return vi == len(val)
}

// noiseHasURLLiteral reports whether noise contains an exact anchored
// quoted-literal entry (^QuoteMeta(val)$) matching val, with zero allocations.
func noiseHasURLLiteral(noise []string, val string) bool {
	if val == "" || len(noise) == 0 {
		return false
	}
	for _, n := range noise {
		if quotedNoiseLiteralEquals(n, val) {
			return true
		}
	}
	return false
}

// mockParamRedacted reports whether the recorded value for query parameter key
// in mockParams (whole value, comma-separated member, or slash-delimited part)
// appears as an exact anchored literal in mockNoise, with zero allocations.
func mockParamRedacted(mockParams map[string]string, key string, mockNoise []string) bool {
	if len(mockParams) == 0 || len(mockNoise) == 0 {
		return false
	}
	v, ok := mockParams[key]
	if !ok {
		for k, val := range mockParams {
			if strings.EqualFold(k, key) {
				v, ok = val, true
				break
			}
		}
		if !ok {
			return false
		}
	}
	if noiseHasURLLiteral(mockNoise, v) {
		return true
	}
	rest := v
	for {
		part := rest
		done := true
		if i := strings.Index(rest, ", "); i >= 0 {
			part = rest[:i]
			rest = rest[i+2:]
			done = false
		}
		if part != v && noiseHasURLLiteral(mockNoise, part) {
			return true
		}
		if strings.IndexByte(part, '/') >= 0 {
			srest := part
			for {
				seg := srest
				sdone := true
				if j := strings.IndexByte(srest, '/'); j >= 0 {
					seg = srest[:j]
					srest = srest[j+1:]
					sdone = false
				}
				if noiseHasURLLiteral(mockNoise, seg) {
					return true
				}
				if sdone {
					break
				}
			}
		}
		if done {
			break
		}
	}
	return false
}

// redactedURLValueMatches reports whether rec and live are equal, or whether
// rec is an exact anchored quoted literal (^QuoteMeta(rec)$) in noise, live is
// non-empty, a URLRedaction callback is registered, and callback(site, live)
// returns (rec, true). Without a registered callback, differing values always
// return false (literal compare as on main).
func redactedURLValueMatches(noise []string, site URLRedactionSite, rec, live string) bool {
	if rec == live {
		return true
	}
	if live == "" || len(noise) == 0 {
		return false
	}
	f := urlRedaction.Load()
	if f == nil {
		return false
	}
	if !noiseHasURLLiteral(noise, rec) {
		return false
	}
	redacted, ok := (*f)(site, live)
	return ok && redacted == rec
}

// rawURLPathOnly extracts the raw path component of rawURL (before '?' or '#')
// without URL-unescaping percent-encoded sequences such as %2F.
func rawURLPathOnly(rawURL string) string {
	s := rawURL
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		s = s[:i]
	}
	if !strings.HasPrefix(s, "/") {
		if idx := strings.Index(s, "://"); idx >= 0 {
			rest := s[idx+3:]
			if slash := strings.IndexByte(rest, '/'); slash >= 0 {
				return rest[slash:]
			}
			return ""
		}
	}
	return s
}

// hasEncodedSlash reports whether rawPath contains %2F or %2f.
func hasEncodedSlash(rawPath string) bool {
	for i := 0; i+2 < len(rawPath); i++ {
		if rawPath[i] == '%' && rawPath[i+1] == '2' && (rawPath[i+2] == 'F' || rawPath[i+2] == 'f') {
			return true
		}
	}
	return false
}

// decodedURLPathSegments splits rawPath on '/' FIRST and URL-unescapes each
// segment individually so %2F stays inside its segment and cannot cross route
// boundaries. Returns ok=false on malformed percent-escape sequences.
func decodedURLPathSegments(rawPath string) (rawSegs, decSegs []string, ok bool) {
	rawSegs = strings.Split(rawPath, "/")
	decSegs = make([]string, len(rawSegs))
	for i, s := range rawSegs {
		if strings.IndexByte(s, '%') >= 0 {
			d, err := url.PathUnescape(s)
			if err != nil {
				return nil, nil, false
			}
			decSegs[i] = d
		} else {
			decSegs[i] = s
		}
	}
	return rawSegs, decSegs, true
}

// pathSegmentsMatchRedacted compares recRawPath and liveRawPath by splitting on
// raw '/' separators FIRST (so %2F never alters segment count or crosses route
// boundaries), unescaping each segment individually, applying optional urlNoise
// per segment, and verifying any differing segment via redactedURLValueMatches.
// Returns (slots, true) on match (slots == 0 for literal/urlNoise match, >=1
// when at least one segment matched via redaction), or (-1, false) on mismatch.
func pathSegmentsMatchRedacted(recRawPath, liveRawPath string, urlNoise []*regexp.Regexp, mockNoise []string) (int, bool) {
	if len(mockNoise) == 0 || !hasURLRedaction() {
		return -1, false
	}
	rRaw, rDec, rOK := decodedURLPathSegments(recRawPath)
	lRaw, lDec, lOK := decodedURLPathSegments(liveRawPath)
	if !rOK || !lOK || len(rDec) != len(lDec) {
		return -1, false
	}
	site := URLRedactionSite{Kind: URLRedactionPathSegment}
	slots := 0
	for i := range rDec {
		if rDec[i] == lDec[i] {
			continue
		}
		if len(urlNoise) > 0 && maskURLNoise(rDec[i], urlNoise) == maskURLNoise(lDec[i], urlNoise) {
			continue
		}
		if lDec[i] == "" {
			return -1, false
		}
		matched := redactedURLValueMatches(mockNoise, site, rDec[i], lDec[i])
		if !matched && (rRaw[i] != rDec[i] || lRaw[i] != lDec[i]) {
			matched = redactedURLValueMatches(mockNoise, site, rRaw[i], lRaw[i])
		}
		if !matched && len(urlNoise) > 0 {
			mr, ml := maskURLNoise(rDec[i], urlNoise), maskURLNoise(lDec[i], urlNoise)
			if ml != "" {
				matched = redactedURLValueMatches(mockNoise, site, mr, ml)
			}
		}
		if !matched {
			return -1, false
		}
		slots++
	}
	return slots, true
}

// pathHasRedactedSegment reports whether any non-empty path segment of m's
// recorded HTTP request URL matches an exact anchored literal in m.Noise,
// splitting on raw '/' before per-segment unescaping (zero allocations when no
// '%' is present).
func pathHasRedactedSegment(m *models.Mock) bool {
	if m == nil || len(m.Noise) == 0 || m.Spec.HTTPReq == nil {
		return false
	}
	rawPath := rawURLPathOnly(m.Spec.HTTPReq.URL)
	if strings.IndexByte(rawPath, '%') >= 0 {
		rawSegs, decSegs, ok := decodedURLPathSegments(rawPath)
		if !ok {
			return false
		}
		for i := range decSegs {
			if noiseHasURLLiteral(m.Noise, decSegs[i]) || (rawSegs[i] != decSegs[i] && noiseHasURLLiteral(m.Noise, rawSegs[i])) {
				return true
			}
		}
		return false
	}
	p := strings.TrimPrefix(rawPath, "/")
	for {
		seg := p
		done := true
		if i := strings.IndexByte(p, '/'); i >= 0 {
			seg = p[:i]
			p = p[i+1:]
			done = false
		}
		if noiseHasURLLiteral(m.Noise, seg) {
			return true
		}
		if done {
			return false
		}
	}
}

// httpURLRedactedSlots counts how many URL path segments and query parameter
// values in m's recorded HTTP request differ from input's live URL and were
// matched via redaction (0 = exact literal / urlNoise match, >=1 = redacted
// slots used). Returns 0 immediately when m has no Noise entries or no
// URLRedaction callback is registered.
func httpURLRedactedSlots(input *req, m *models.Mock, urlNoise []*regexp.Regexp) int {
	matched, _ := httpURLRedactedSlotCounts(input, m, urlNoise)
	return matched
}

// httpURLRedactedSlotCounts returns (matchedSlots, unmatchedSlots) for m's
// recorded URL path segments and query parameter values against input's live
// URL. matchedSlots counts differing masked values verified by the registered
// URLRedaction callback; unmatchedSlots counts differing recorded values listed
// as masked literals in m.Noise that did not verify against the live value
// (e.g. a Pass-2 auto-dynamic candidate holding a different recorded key).
// Returns (0, 0) immediately when m has no Noise entries or no URLRedaction
// callback is registered.
func httpURLRedactedSlotCounts(input *req, m *models.Mock, urlNoise []*regexp.Regexp) (matchedSlots, unmatchedSlots int) {
	if input == nil || input.url == nil || m == nil || len(m.Noise) == 0 || m.Spec.HTTPReq == nil || !hasURLRedaction() {
		return 0, 0
	}
	recPath, recQuery := recordedStrictURL(m)
	livePath := input.url.Path
	recRawPath := rawURLPathOnly(m.Spec.HTTPReq.URL)
	liveRawPath := input.url.EscapedPath()
	if strings.IndexByte(recRawPath, '%') >= 0 || strings.IndexByte(liveRawPath, '%') >= 0 {
		if rRaw, rDec, rOK := decodedURLPathSegments(recRawPath); rOK {
			if lRaw, lDec, lOK := decodedURLPathSegments(liveRawPath); lOK && len(rDec) == len(lDec) {
				site := URLRedactionSite{Kind: URLRedactionPathSegment}
				for i := range rDec {
					if rDec[i] == lDec[i] {
						continue
					}
					if len(urlNoise) > 0 && maskURLNoise(rDec[i], urlNoise) == maskURLNoise(lDec[i], urlNoise) {
						continue
					}
					matched := redactedURLValueMatches(m.Noise, site, rDec[i], lDec[i])
					if !matched && (rRaw[i] != rDec[i] || lRaw[i] != lDec[i]) {
						matched = redactedURLValueMatches(m.Noise, site, rRaw[i], lRaw[i])
					}
					if !matched && len(urlNoise) > 0 {
						mr, ml := maskURLNoise(rDec[i], urlNoise), maskURLNoise(lDec[i], urlNoise)
						if ml != "" {
							matched = redactedURLValueMatches(m.Noise, site, mr, ml)
						}
					}
					if matched {
						matchedSlots++
					} else if noiseHasURLLiteral(m.Noise, rDec[i]) || (rRaw[i] != rDec[i] && noiseHasURLLiteral(m.Noise, rRaw[i])) {
						unmatchedSlots++
					}
				}
			}
		}
	} else if recPath != livePath {
		maskedRec, maskedLive := recPath, livePath
		if len(urlNoise) > 0 {
			maskedRec = maskURLNoise(recPath, urlNoise)
			maskedLive = maskURLNoise(livePath, urlNoise)
		}
		if maskedRec != maskedLive {
			ms := strings.Split(maskedRec, "/")
			rs := strings.Split(maskedLive, "/")
			rawMS := strings.Split(recPath, "/")
			rawRS := strings.Split(livePath, "/")
			alignedRaw := len(rawMS) == len(ms) && len(rawRS) == len(rs)
			if len(ms) == len(rs) {
				for i := range ms {
					if ms[i] == rs[i] {
						continue
					}
					if (alignedRaw && redactedURLValueMatches(m.Noise, URLRedactionSite{Kind: URLRedactionPathSegment}, rawMS[i], rawRS[i])) ||
						redactedURLValueMatches(m.Noise, URLRedactionSite{Kind: URLRedactionPathSegment}, ms[i], rs[i]) {
						matchedSlots++
					} else if (alignedRaw && noiseHasURLLiteral(m.Noise, rawMS[i])) || noiseHasURLLiteral(m.Noise, ms[i]) {
						unmatchedSlots++
					}
				}
			}
		}
	}
	liveQuery := input.url.Query()
	for name, rv := range recQuery {
		if strings.HasPrefix(strings.ToLower(name), "keploy") {
			continue
		}
		lv, ok := liveQuery[name]
		if !ok {
			continue
		}
		if len(rv) == 1 && len(lv) > 1 {
			if redactedURLValueMatches(m.Noise, URLRedactionSite{Kind: URLRedactionQueryParam, Name: name}, rv[0], strings.Join(lv, ", ")) {
				matchedSlots++
			} else if noiseHasURLLiteral(m.Noise, rv[0]) {
				unmatchedSlots++
			}
			continue
		}
		if len(rv) != len(lv) {
			continue
		}
		if sameMembers(maskValues(rv, urlNoise), maskValues(lv, urlNoise)) {
			continue
		}
		if len(rv) == 1 {
			if redactedURLValueMatches(m.Noise, URLRedactionSite{Kind: URLRedactionQueryParam, Name: name}, rv[0], lv[0]) {
				matchedSlots++
			} else if noiseHasURLLiteral(m.Noise, rv[0]) {
				unmatchedSlots++
			}
			continue
		}
		// Multiset: count how many recorded values did not match literally
		// (after optional urlNoise masking).
		liveCounts := make(map[string]int, len(lv))
		for _, v := range lv {
			liveCounts[maskURLNoise(v, urlNoise)]++
		}
		for _, v := range rv {
			mv := maskURLNoise(v, urlNoise)
			if liveCounts[mv] > 0 {
				liveCounts[mv]--
				continue
			}
			if noiseHasURLLiteral(m.Noise, v) {
				matched := false
				for _, lvItem := range lv {
					if redactedURLValueMatches(m.Noise, URLRedactionSite{Kind: URLRedactionQueryParam, Name: name}, v, lvItem) {
						matched = true
						break
					}
				}
				if matched {
					matchedSlots++
				} else {
					unmatchedSlots++
				}
			}
		}
	}
	return matchedSlots, unmatchedSlots
}

// sortByRedactedURLSlots stably orders mocks so candidates with no unmatched
// masked URL values always precede unmatched masked candidates, and within the
// verified tier orders by ascending redacted URL slot count (0 = literal before
// 1-slot before 2-slot) while preserving relative order within each tier
// (including multi-boot startup order). No-op when no redaction callback is
// registered or len(mocks) <= 1.
func sortByRedactedURLSlots(input *req, mocks []*models.Mock, urlNoise []*regexp.Regexp) {
	if !hasURLRedaction() || len(mocks) <= 1 {
		return
	}
	anyScored := false
	type ranked struct {
		m         *models.Mock
		matched   int
		unmatched int
	}
	items := make([]ranked, len(mocks))
	for i, m := range mocks {
		ms, us := httpURLRedactedSlotCounts(input, m, urlNoise)
		items[i] = ranked{m: m, matched: ms, unmatched: us}
		if ms > 0 || us > 0 {
			anyScored = true
		}
	}
	if !anyScored {
		return
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].unmatched != items[j].unmatched {
			return items[i].unmatched < items[j].unmatched
		}
		return items[i].matched < items[j].matched
	})
	for i, it := range items {
		mocks[i] = it.m
	}
}

// preferFewerRedactedURLFits narrows fits to the subset using the fewest
// redacted URL slots (0 = exact literal strictly outranks >=1 redacted),
// preserving original pool order. Fast-paths to a no-op when len(fits) <= 1
// or no redaction callback is registered.
func preferFewerRedactedURLFits(input *req, fits []*models.Mock, urlNoise []*regexp.Regexp) ([]*models.Mock, int) {
	if len(fits) == 0 {
		return fits, 0
	}
	if !hasURLRedaction() {
		return fits, 0
	}
	if len(fits) == 1 {
		return fits, httpURLRedactedSlots(input, fits[0], urlNoise)
	}
	anyNoise := false
	for _, m := range fits {
		if m != nil && len(m.Noise) > 0 {
			anyNoise = true
			break
		}
	}
	if !anyNoise {
		return fits, 0
	}
	minSlots := -1
	var best []*models.Mock
	for _, m := range fits {
		s := httpURLRedactedSlots(input, m, urlNoise)
		if minSlots < 0 || s < minSlots {
			minSlots = s
			best = best[:0]
			best = append(best, m)
		} else if s == minSlots {
			best = append(best, m)
		}
	}
	return best, minSlots
}

// ambiguousRedactedURLFits reports whether fits (already narrowed to minSlots)
// matched via redaction (minSlots > 0) and contains at least two recordings
// with different recorded URLs AND different HTTP responses. Recordings of the
// same recorded URL (sequential repeats) are not ambiguous.
func ambiguousRedactedURLFits(input *req, fits []*models.Mock, urlNoise []*regexp.Regexp, minSlots int) bool {
	if minSlots <= 0 || len(fits) < 2 {
		return false
	}
	first := fits[0]
	if first == nil || first.Spec.HTTPReq == nil {
		return false
	}
	firstPath, firstQuery := recordedStrictURL(first)
	diffURL := false
	diffResp := false
	for _, m := range fits[1:] {
		if m == nil || m.Spec.HTTPReq == nil {
			continue
		}
		p, q := recordedStrictURL(m)
		if p != firstPath || !equalQueryValues(firstQuery, q) {
			diffURL = true
		}
		if !sameHTTPRespAnswer(httpRespOf(first), httpRespOf(m)) {
			diffResp = true
		}
		if diffURL && diffResp {
			return true
		}
	}
	return false
}

func sameHTTPRespAnswer(a, b *models.HTTPResp) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.StatusCode != b.StatusCode ||
		a.EffectiveBody() != b.EffectiveBody() ||
		a.Binary != b.Binary ||
		a.BodySkipped != b.BodySkipped ||
		a.BodySize != b.BodySize {
		return false
	}
	return sameNonVolatileRespHeaders(a.Header, b.Header)
}

func sameNonVolatileRespHeaders(a, b map[string]string) bool {
	norm := func(h map[string]string) map[string]string {
		if len(h) == 0 {
			return nil
		}
		out := make(map[string]string, len(h))
		for k, v := range h {
			if models.IsVolatileResponseHeader(k) {
				continue
			}
			lk := strings.ToLower(k)
			if lk == "set-cookie" {
				v = withoutCookieDates(v)
			}
			out[lk] = v
		}
		return out
	}
	na, nb := norm(a), norm(b)
	if len(na) != len(nb) {
		return false
	}
	for k, va := range na {
		if vb, ok := nb[k]; !ok || va != vb {
			return false
		}
	}
	return true
}

func equalQueryValues(a, b url.Values) bool {
	countNonKeploy := func(q url.Values) int {
		n := 0
		for k := range q {
			if !strings.HasPrefix(strings.ToLower(k), "keploy") {
				n++
			}
		}
		return n
	}
	if countNonKeploy(a) != countNonKeploy(b) {
		return false
	}
	for k, av := range a {
		if strings.HasPrefix(strings.ToLower(k), "keploy") {
			continue
		}
		bv, ok := b[k]
		if !ok || len(av) != len(bv) {
			return false
		}
		if !slices.Equal(av, bv) {
			as := slices.Clone(av)
			bs := slices.Clone(bv)
			slices.Sort(as)
			slices.Sort(bs)
			if !slices.Equal(as, bs) {
				return false
			}
		}
	}
	return true
}
