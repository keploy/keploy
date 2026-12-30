package dynamicval

import (
	"net/url"
	"slices"
	"strings"
)

// MatchURL reports whether two distinct URLs (e.g. AWS SigV4, GCS V4, or Azure
// SAS presigned URLs) point to the exact same scheme, user, host, path, and
// fragment and differ only in safe per-run dynamic or presigned query
// parameters.
func MatchURL(recURL, liveURL string, opts Options) (Kind, bool) {
	if opts.MockReplay || recURL == "" || liveURL == "" || recURL == liveURL {
		return KindNone, false
	}
	if len(recURL) > MaxJWTLen || len(liveURL) > MaxJWTLen {
		return KindNone, false
	}
	if opts.IndexIncomplete {
		return KindNone, false
	}
	if !hasHTTPURLScheme(recURL) || !hasHTTPURLScheme(liveURL) {
		return KindNone, false
	}
	if isKnownPair(opts, recURL, liveURL) {
		return KindNone, false
	}
	u1, err1 := url.Parse(recURL)
	u2, err2 := url.Parse(liveURL)
	if err1 != nil || err2 != nil {
		return KindNone, false
	}
	if !strings.EqualFold(u1.Scheme, u2.Scheme) ||
		u1.Opaque != u2.Opaque ||
		u1.Host != u2.Host ||
		u1.Path != u2.Path ||
		u1.RawPath != u2.RawPath ||
		u1.Fragment != u2.Fragment {
		return KindNone, false
	}
	if (u1.User == nil) != (u2.User == nil) {
		return KindNone, false
	}
	if u1.User != nil && u1.User.String() != u2.User.String() {
		return KindNone, false
	}
	if u1.RawQuery == u2.RawQuery {
		return KindNone, false
	}
	return MatchQuery(u1.RawQuery, u2.RawQuery, opts)
}

func hasHTTPURLScheme(s string) bool {
	return strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://")
}

// MatchQuery reports whether two distinct URL query strings have the exact same
// parameter keys and differ only in recognized presigned URL parameters (AWS
// SigV4, GCS V4, Azure SAS) or per-parameter dynamic values matching
// MatchFieldValue.
func MatchQuery(recQuery, liveQuery string, opts Options) (Kind, bool) {
	if opts.MockReplay || recQuery == "" || liveQuery == "" || recQuery == liveQuery {
		return KindNone, false
	}
	if len(recQuery) > MaxJWTLen || len(liveQuery) > MaxJWTLen {
		return KindNone, false
	}
	if opts.IndexIncomplete {
		return KindNone, false
	}
	q1, err1 := url.ParseQuery(recQuery)
	q2, err2 := url.ParseQuery(liveQuery)
	if err1 != nil || err2 != nil || len(q1) == 0 || len(q1) != len(q2) {
		return KindNone, false
	}
	isAWS := hasQueryKeyFold(q1, "x-amz-signature") && (hasQueryKeyFold(q1, "x-amz-credential") || hasQueryKeyFold(q1, "x-amz-date"))
	isGCS := hasQueryKeyFold(q1, "x-goog-signature") && (hasQueryKeyFold(q1, "x-goog-credential") || hasQueryKeyFold(q1, "x-goog-date"))
	isAzureSAS := hasQueryKeyFold(q1, "sig") && (hasQueryKeyFold(q1, "se") || hasQueryKeyFold(q1, "st") || hasQueryKeyFold(q1, "sv") || hasQueryKeyFold(q1, "sp"))

	changed := false
	for k, rvList := range q1 {
		lvList, exists := q2[k]
		if !exists || len(rvList) != len(lvList) {
			return KindNone, false
		}
		for i := range rvList {
			rv, lv := rvList[i], lvList[i]
			if rv == lv {
				continue
			}
			if !matchQueryParam(k, rv, lv, isAWS, isGCS, isAzureSAS, opts) {
				return KindNone, false
			}
			changed = true
		}
	}
	if !changed {
		return KindNone, false
	}
	if isAWS || isGCS || isAzureSAS {
		return KindCredentialHeader, true
	}
	return KindOpaqueToken, true
}

func hasQueryKeyFold(q url.Values, lowerKey string) bool {
	for k := range q {
		if strings.ToLower(k) == lowerKey {
			return true
		}
	}
	return false
}

func matchQueryParam(key, rv, lv string, isAWS, isGCS, isAzureSAS bool, opts Options) bool {
	if rv == "" || lv == "" {
		return false
	}
	low := strings.ToLower(strings.TrimSpace(key))
	if isAWS {
		switch low {
		case "x-amz-signature":
			return !isKnownPair(opts, rv, lv) && len(rv) == len(lv) && isHexToken(rv, 64, 128) && isHexToken(lv, 64, 128) && diffHexPositions(rv, lv) >= 6
		case "x-amz-credential":
			return matchSigV4CredentialParam(rv, lv, opts)
		case "x-amz-date":
			return MatchTimestamp(rv, lv, opts)
		case "x-amz-security-token":
			return matchCredentialTokenPair(rv, lv, opts)
		case "x-amz-signedheaders", "x-amz-algorithm", "x-amz-expires":
			return false
		}
	}
	if isGCS {
		switch low {
		case "x-goog-signature":
			return !isKnownPair(opts, rv, lv) && len(rv) == len(lv) && isHexToken(rv, 64, 1024) && isHexToken(lv, 64, 1024) && diffHexPositions(rv, lv) >= 6
		case "x-goog-credential":
			return matchGCSCredentialParam(rv, lv, opts)
		case "x-goog-date":
			return MatchTimestamp(rv, lv, opts)
		case "x-goog-signedheaders", "x-goog-algorithm", "x-goog-expires":
			return false
		}
	}
	if isAzureSAS {
		switch low {
		case "sig":
			return matchCredentialTokenPair(rv, lv, opts)
		case "st", "se":
			return MatchTimestamp(rv, lv, opts)
		case "sv", "ss", "srt", "sp", "sr", "spr", "sip", "si", "ske", "sks", "skt", "skv", "skoid", "sktid",
			"rscc", "rscd", "rsce", "rscl", "rsct":
			return false
		}
	}
	pOpts := opts
	pOpts.FieldName = key
	_, ok := MatchValue(rv, lv, pOpts)
	return ok
}

// matchSigV4CredentialParam validates AWS SigV4 credential scopes of the form
// "<accessKey>/<YYYYMMDD>/<region>/<service>/aws4_request": region, service,
// and access key stay exact (access key may rotate only via credential
// rotation), while the YYYYMMDD signing date may advance with the clock.
func matchSigV4CredentialParam(recVal, liveVal string, opts Options) bool {
	return matchScopedCredentialParam(recVal, liveVal, "aws4_request", opts)
}

// matchGCSCredentialParam validates GCS V4 credential scopes of the form
// "<serviceAccountEmail>/<YYYYMMDD>/<region>/<service>/goog4_request".
func matchGCSCredentialParam(recVal, liveVal string, opts Options) bool {
	return matchScopedCredentialParam(recVal, liveVal, "goog4_request", opts)
}

func matchScopedCredentialParam(recVal, liveVal, terminator string, opts Options) bool {
	if !isCredentialRotationAllowed(opts, recVal, liveVal) && isKnownPair(opts, recVal, liveVal) {
		return false
	}
	rSegs := strings.Split(strings.TrimSpace(recVal), "/")
	lSegs := strings.Split(strings.TrimSpace(liveVal), "/")
	if len(rSegs) != 5 || len(lSegs) != 5 {
		return false
	}
	if rSegs[4] != terminator || lSegs[4] != terminator {
		return false
	}
	// Region and service MUST match identically.
	if rSegs[2] != lSegs[2] || rSegs[3] != lSegs[3] {
		return false
	}
	// Access key / service account MUST match unless explicitly rotated from
	// the same token call (or non-known STS temporary key ASIA...).
	if rSegs[0] != lSegs[0] {
		if terminator != "aws4_request" {
			return false
		}
		if !isCredentialRotationAllowed(opts, rSegs[0], lSegs[0]) {
			if !isAWSTempSTSKey(rSegs[0]) || !isAWSTempSTSKey(lSegs[0]) {
				return false
			}
			if isKnownPair(opts, rSegs[0], lSegs[0]) {
				return false
			}
		}
	}
	// Validate YYYYMMDD signing date segment.
	rDate, lDate := rSegs[1], lSegs[1]
	if plainDateKind(rDate) != plainDateCompact || plainDateKind(lDate) != plainDateCompact {
		return false
	}
	if rDate == lDate {
		// Date didn't change, so accessKey must have rotated validly above.
		return rSegs[0] != lSegs[0]
	}
	if opts.RecordedAt.IsZero() {
		return false
	}
	return MatchTimestamp(rDate, lDate, opts)
}

// ── Parameterized Authorization schemes ──────────────────────────────

// parseAuthParams parses comma-separated key=value (optionally quoted) auth
// header parameters (Digest, OAuth 1.0, HTTP Signature, Hawk). Returns ok=false
// on malformed syntax or duplicate conflicting keys.
func parseAuthParams(cred string) (map[string]string, bool) {
	params := make(map[string]string)
	s := strings.TrimSpace(cred)
	if s == "" {
		return nil, false
	}
	i := 0
	for i < len(s) {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == ',') {
			i++
		}
		if i >= len(s) {
			break
		}
		kStart := i
		for i < len(s) && s[i] != '=' && s[i] != ',' {
			i++
		}
		if i >= len(s) || s[i] != '=' {
			return nil, false
		}
		key := strings.ToLower(strings.TrimSpace(s[kStart:i]))
		if key == "" {
			return nil, false
		}
		i++ // skip '='
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= len(s) {
			return nil, false
		}
		var val string
		if s[i] == '"' {
			i++ // skip opening quote
			var b strings.Builder
			closed := false
			for i < len(s) {
				if s[i] == '\\' && i+1 < len(s) {
					b.WriteByte(s[i+1])
					i += 2
					continue
				}
				if s[i] == '"' {
					i++
					closed = true
					break
				}
				b.WriteByte(s[i])
				i++
			}
			if !closed {
				return nil, false
			}
			val = b.String()
		} else {
			vStart := i
			for i < len(s) && s[i] != ',' {
				i++
			}
			val = strings.TrimSpace(s[vStart:i])
		}
		if prev, dup := params[key]; dup && prev != val {
			return nil, false
		}
		params[key] = val
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i < len(s) {
			if s[i] != ',' {
				return nil, false
			}
			i++
		}
	}
	return params, len(params) > 0
}

func matchParameterizedAuth(recCred, liveCred string, requiredExact, allowedVolatile map[string]bool, mustHave []string, opts Options) bool {
	recP, ok1 := parseAuthParams(recCred)
	liveP, ok2 := parseAuthParams(liveCred)
	if !ok1 || !ok2 {
		return false
	}
	for _, reqKey := range mustHave {
		if recP[reqKey] == "" || liveP[reqKey] == "" {
			return false
		}
	}
	// Exact same parameter keys required so a missing/added identity parameter
	// (e.g. username, realm, uri, keyId) can never slip through.
	if len(recP) != len(liveP) {
		return false
	}
	changed := false
	for k, rv := range recP {
		lv, exists := liveP[k]
		if !exists {
			return false
		}
		if rv == lv {
			continue
		}
		if requiredExact[k] || !allowedVolatile[k] {
			return false
		}
		if rv == "" || lv == "" {
			return false
		}
		if !isCredentialRotationAllowed(opts, rv, lv) && (isKnownPair(opts, rv, lv) || hasKnownWrappedSegment(opts, rv, lv)) {
			return false
		}
		if !matchAuthVolatileParam(k, rv, lv, opts) {
			return false
		}
		changed = true
	}
	return changed
}

func matchAuthVolatileParam(key, rv, lv string, opts Options) bool {
	switch key {
	case "oauth_timestamp", "created", "expires", "ts":
		tsOpts := opts
		tsOpts.FieldName = key
		return MatchTimestamp(rv, lv, tsOpts)
	case "nc":
		return isHexToken(rv, 8, 8) && isHexToken(lv, 8, 8)
	default:
		// Nonce / signature / mac / response / cnonce: require genuine
		// random/cryptographic token shape (percent-unescaping OAuth 1.0
		// percent-encoded Base64 signatures) so plain words, entity IDs,
		// sequential/low-entropy hex counters, and Base64-encoded JSON/text
		// of ANY length never slip through.
		ur := unescapeIfPercentEncoded(rv)
		ul := unescapeIfPercentEncoded(lv)
		if !isAuthParamCharset(rv) || !isAuthParamCharset(lv) {
			return false
		}
		if isNonRandomWordOrBusinessValue(ur) || isNonRandomWordOrBusinessValue(ul) {
			return false
		}
		if handled, ok := matchShortBase64JSONOrText(ur, ul, opts, false); handled && !ok {
			return false
		}
		if _, handled, ok := matchBase64OrURLTokenRaw(ur, ul, opts, false); handled {
			return ok && tokensPairwiseIndependent(ur, ul)
		}
		if isHexToken(ur, 8, 128) && isHexToken(ul, 8, 128) {
			if isCreditCardPANShape(ur) || isCreditCardPANShape(ul) {
				return false
			}
			minDistinct := 4
			if len(ur) < 12 {
				minDistinct = 3
			}
			return hasEnoughHexDistinct(ur, minDistinct) && hasEnoughHexDistinct(ul, minDistinct) &&
				tokensPairwiseIndependent(ur, ul)
		}
		if (key == "nonce" || key == "oauth_nonce" || key == "cnonce") &&
			isShortAuthNonce(ur) && isShortAuthNonce(ul) && tokensPairwiseIndependent(ur, ul) {
			return true
		}
		return isCredentialTokenShape(ur) && isCredentialTokenShape(ul) && tokensPairwiseIndependent(ur, ul)
	}
}

// isShortAuthNonce validates 6-7 char alphanumeric nonces emitted by standard
// Hawk/OAuth clients (e.g. @hapi/hawk's 6-char "j4h3g2") while refusing plain
// words, sequential/repeated digits, and low-transition identifiers.
func isShortAuthNonce(s string) bool {
	if len(s) < 6 || len(s) > 7 {
		return false
	}
	var digits, alphas, transitions int
	prevKind := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		kind := 0
		switch {
		case c >= '0' && c <= '9':
			digits++
			kind = 1
		case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z'):
			alphas++
			kind = 2
		case c == '-' || c == '_':
		default:
			return false
		}
		if kind != 0 {
			if prevKind != 0 && prevKind != kind {
				transitions++
			}
			prevKind = kind
		}
	}
	return digits >= 2 && alphas >= 2 && transitions >= 2 && !isAllSameChar(s)
}

func isAuthParamCharset(s string) bool {
	if len(s) == 0 || len(s) > MaxJWTLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '+' || c == '/' || c == '=' || c == '-' || c == '_' || c == '.' || c == '%'
		if !ok {
			return false
		}
	}
	return true
}

func matchDigestAuth(recCred, liveCred string, opts Options) bool {
	exact := map[string]bool{
		"username":  true,
		"realm":     true,
		"uri":       true,
		"algorithm": true,
		"opaque":    true,
		"domain":    true,
		"userhash":  true,
		"qop":       true,
	}
	volatile := map[string]bool{
		"nonce":    true,
		"cnonce":   true,
		"nc":       true,
		"response": true,
	}
	return matchParameterizedAuth(recCred, liveCred, exact, volatile, []string{"username", "response"}, opts)
}

func isAWSTempSTSKey(s string) bool {
	if len(s) != 20 || !strings.HasPrefix(s, "ASIA") {
		return false
	}
	for i := 4; i < len(s); i++ {
		c := s[i]
		if (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

func splitColonAccountSig(cred string) (acct, sig string, ok bool) {
	trimmed := strings.TrimSpace(cred)
	// Use LastIndexByte so colon-heavy inputs (e.g. "a:a:a:...") run in O(N)
	// without recursive stack frames, while requiring the entire prefix before
	// the signature separator to match identically.
	idx := strings.LastIndexByte(trimmed, ':')
	if idx <= 0 || idx == len(trimmed)-1 {
		return "", "", false
	}
	return trimmed[:idx], trimmed[idx+1:], true
}

func matchSharedKeyAuthWithRotation(recCred, liveCred string, opts Options, parentRotated bool) bool {
	rAcct, rSig, ok1 := splitColonAccountSig(recCred)
	lAcct, lSig, ok2 := splitColonAccountSig(liveCred)
	if !ok1 || !ok2 {
		return false
	}
	if rAcct != lAcct {
		return false
	}
	if rSig == lSig {
		return false
	}
	return matchCredentialTokenPairWithRotation(rSig, lSig, opts, parentRotated)
}

// ExtractSignedAuthIdentity returns the stable caller identity part for
// non-SigV4 signed HTTP Authorization schemes handled by this package
// (SharedKey, SharedKeyLite, AWS v2, HMAC-SHA256, HTTP Signature, and Hawk),
// stripping per-call signatures, timestamps, and nonces so authid shares one
// definition with the dynamicval judge.
func ExtractSignedAuthIdentity(scheme, cred string) (canonical string, matchedScheme bool, ok bool) {
	lowerScheme := strings.ToLower(strings.TrimSpace(scheme))
	switch {
	case lowerScheme == "sharedkey" || lowerScheme == "sharedkeylite" || lowerScheme == "aws" || lowerScheme == "oss":
		acct, _, splitOK := splitColonAccountSig(cred)
		if !splitOK || strings.TrimSpace(acct) == "" {
			return "", true, false
		}
		return lowerScheme + ":" + strings.TrimSpace(acct), true, true

	case strings.Contains(lowerScheme, "hmac"):
		// Colon-separated HMAC schemes (e.g. "APIAuth-HMAC-SHA256 id:sig" or
		// "HMAC acct:sig") carry account:signature rather than key=value params.
		if !looksLikeParameterizedAuth(cred) && strings.ContainsRune(cred, ':') {
			acct, _, splitOK := splitColonAccountSig(cred)
			if !splitOK || strings.TrimSpace(acct) == "" {
				return "", true, false
			}
			return lowerScheme + ":" + strings.TrimSpace(acct), true, true
		}
		// Supports both '&'-separated (e.g. Credential=..&SignedHeaders=..&Signature=..)
		// and ','-separated forms, stripping signature/date/timestamp/expires/signedheaders
		// and dropping plain date segments inside Credential (e.g. AK/20261224/region/...).
		sep := "&"
		if !strings.ContainsRune(cred, '&') && strings.ContainsRune(cred, ',') {
			sep = ","
		}
		parts := strings.Split(cred, sep)
		kept := make([]string, 0, len(parts))
		seenSig := false
		for _, part := range parts {
			p := strings.TrimSpace(part)
			if p == "" {
				continue
			}
			eq := strings.IndexByte(p, '=')
			if eq <= 0 {
				return "", true, false
			}
			k := strings.ToLower(strings.TrimSpace(p[:eq]))
			v := strings.Trim(strings.TrimSpace(p[eq+1:]), `"`)
			switch k {
			case "signature", "sig", "date", "timestamp", "expires", "signedheaders", "nonce":
				if k == "signature" || k == "sig" {
					seenSig = true
				}
				continue
			case "credential":
				v = stripPlainDateSegments(v)
				if v != "" {
					kept = append(kept, k+"="+v)
				}
			default:
				if v != "" {
					kept = append(kept, k+"="+v)
				}
			}
		}
		if !seenSig || len(kept) == 0 {
			return "", true, false
		}
		slices.Sort(kept)
		return lowerScheme + ":" + strings.Join(kept, "&"), true, true

	case lowerScheme == "signature":
		params, pOK := parseAuthParams(cred)
		if !pOK {
			return "", true, false
		}
		keyID := strings.TrimSpace(params["keyid"])
		if keyID == "" {
			return "", true, false
		}
		return "signature:keyid=" + keyID, true, true

	case lowerScheme == "hawk":
		params, pOK := parseAuthParams(cred)
		if !pOK {
			return "", true, false
		}
		id := strings.TrimSpace(params["id"])
		if id == "" {
			return "", true, false
		}
		return "hawk:id=" + id, true, true

	default:
		if !looksLikeParameterizedAuth(cred) && strings.ContainsRune(cred, ':') {
			acct, _, splitOK := splitColonAccountSig(cred)
			if !splitOK || strings.TrimSpace(acct) == "" {
				return "", true, false
			}
			return lowerScheme + ":" + strings.TrimSpace(acct), true, true
		}
	}
	return "", false, false
}

// stripPlainDateSegments drops '/'-separated plain date components (YYYYMMDD or
// YYYY-MM-DD) inside a Credential scope so callers keep one identity across days.
func stripPlainDateSegments(cred string) string {
	if !strings.ContainsRune(cred, '/') {
		return cred
	}
	segs := strings.Split(cred, "/")
	out := make([]string, 0, len(segs))
	for _, seg := range segs {
		dk := plainDateKind(seg)
		if dk == plainDateCompact || dk == plainDateISO {
			continue
		}
		out = append(out, seg)
	}
	return strings.Join(out, "/")
}

func matchOAuth1Auth(recCred, liveCred string, opts Options) bool {
	exact := map[string]bool{
		"oauth_consumer_key":     true,
		"oauth_token":            true,
		"oauth_signature_method": true,
		"oauth_version":          true,
		"realm":                  true,
		"oauth_callback":         true,
		"oauth_verifier":         true,
	}
	volatile := map[string]bool{
		"oauth_nonce":     true,
		"oauth_timestamp": true,
		"oauth_signature": true,
	}
	return matchParameterizedAuth(recCred, liveCred, exact, volatile, []string{"oauth_consumer_key", "oauth_signature"}, opts)
}

func matchSignatureAuth(recCred, liveCred string, opts Options) bool {
	exact := map[string]bool{
		"keyid":     true,
		"algorithm": true,
		"headers":   true,
	}
	volatile := map[string]bool{
		"signature": true,
		"created":   true,
		"expires":   true,
		"nonce":     true,
	}
	return matchParameterizedAuth(recCred, liveCred, exact, volatile, []string{"keyid", "signature"}, opts)
}

func matchHawkAuth(recCred, liveCred string, opts Options) bool {
	exact := map[string]bool{
		"id":   true,
		"hash": true,
		"ext":  true,
		"app":  true,
		"dlg":  true,
	}
	volatile := map[string]bool{
		"ts":    true,
		"nonce": true,
		"mac":   true,
	}
	return matchParameterizedAuth(recCred, liveCred, exact, volatile, []string{"id", "mac"}, opts)
}

func looksLikeParameterizedAuth(cred string) bool {
	if !strings.ContainsRune(cred, '=') {
		return false
	}
	// Trailing base64 padding ("...==" or "...=") is NOT a parameterized scheme.
	trimmed := strings.TrimRight(cred, "=")
	return strings.ContainsRune(trimmed, '=')
}
