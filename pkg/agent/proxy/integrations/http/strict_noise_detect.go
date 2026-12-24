package http

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"math"
	"net/url"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

const (
	// maxNoiseDetectBodyBytes bounds per-candidate JSON/form body inspection
	// when --mock-noise-detection is active so oversized payloads stay fast
	// and memory-bounded without wall-clock limits.
	maxNoiseDetectBodyBytes = 1 << 20 // 1 MiB
	maxNoiseDetectDepth     = 64
)

type strictNoiseDetectCandidate struct {
	mock     *models.Mock
	detected map[string][]string
}

// strictNoiseDetectFits runs ONLY when --mock-noise-detection (or legacy
// --schema-noise-detection) is enabled, --mock-noise-strict is OFF, and exact
// strict matching found no fit.
//
// It serves and learns ONLY when:
//   - method, path, query, destination/container key, request-meaning headers,
//     and clocks match strictly;
//   - noiseEngine.Detect accepts the body diff (JSON or form-urlencoded value
//     changes only; never type changes, missing/added keys, or opaque bodies);
//   - no newly detected path is guarded by a user keploy.yml regex pattern or
//     barred by a declared clock rule;
//   - every newly differing field outside already-known noise is a
//     self-generated volatile value (full timestamp, modern Unix epoch,
//     UUID/ULID/ObjectID, JWT with identical non-temporal claims, or
//     high-entropy random token/nonce), NEVER an ordinary business value
//     (e.g. quantity 2 -> 3, customer_id cust-1 -> cust-2, dates, or
//     structured business identifiers).
func strictNoiseDetectFits(ctx context.Context, input *req, live destination, pool []*models.Mock, n strictNoise) ([]strictNoiseDetectCandidate, error) {
	if input == nil || len(input.body) == 0 || len(input.body) > maxNoiseDetectBodyBytes {
		return nil, nil
	}
	if n.noiseEngine == nil || !n.noiseEngine.DetectionEnabled() || n.noiseEngine.StrictEnabled() {
		return nil, nil
	}

	sieve := newStrictSieve(input, n)
	hasEnv := envrewrite.Active(ctx)
	seen := make(map[*models.Mock]struct{}, len(pool))
	var fits []strictNoiseDetectCandidate

	for _, m := range pool {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if m == nil || m.Spec.HTTPReq == nil || hasVariables(m) {
			continue
		}
		if _, dup := seen[m]; dup {
			continue
		}
		seen[m] = struct{}{}
		cand := sieve.mayBe(m)
		if !cand && hasEnv {
			cand = string(m.Spec.HTTPReq.Method) == sieve.method
		}
		if !cand {
			continue
		}
		detected, ok := strictNoiseDetectMatchesMock(ctx, input, live, m, n)
		if !ok {
			continue
		}
		fits = append(fits, strictNoiseDetectCandidate{mock: m, detected: detected})
	}
	return fits, nil
}

func strictNoiseDetectMatchesMock(ctx context.Context, input *req, live destination, m *models.Mock, n strictNoise) (map[string][]string, bool) {
	r := m.Spec.HTTPReq
	if r == nil {
		return nil, false
	}
	if len(strictHeadDiff(ctx, input, live, m, n)) > 0 {
		return nil, false
	}
	k := newStrictKnown(m, n, nil)
	k.envCtx = ctx
	if len(k.clockDiffs(ctx, input, m)) > 0 {
		return nil, false
	}
	recBody := recordedBody(r)
	if len(recBody) == 0 || len(recBody) > maxNoiseDetectBodyBytes {
		return nil, false
	}
	detected, comparable := n.noiseEngine.Detect(m, input.body, n.userBodyNoiseRaw)
	if !comparable || len(detected) == 0 {
		return nil, false
	}

	// Build a normalized clock set (collapsing array indices like [0] -> [])
	// so array-element clocks in m.Spec.Clocks are never duplicated into
	// ReqBodyNoise.
	clockLegacy := make(map[string]struct{}, len(k.clocks))
	for cp := range k.clocks {
		clockLegacy[cp] = struct{}{}
		clockLegacy[collapseClockArrayIndices(cp)] = struct{}{}
	}
	// Never learn over a path guarded by a user keploy.yml regex pattern or
	// barred by a declared clock rule; also drop fields already governed by
	// m.Spec.Clocks so learned clocks are not duplicated into ReqBodyNoise.
	for kPath := range mocknoise.StripBodyPrefix(detected) {
		if pats, ok := n.body.Patterns(kPath); ok && len(pats) > 0 {
			return nil, false
		}
		if k.noiseBarred("body." + kPath) {
			return nil, false
		}
		if _, isClock := clockLegacy["body."+kPath]; isClock {
			delete(detected, "body."+kPath)
			delete(detected, kPath)
		}
	}
	if len(detected) == 0 {
		return nil, false
	}

	known := n.noiseEngine.KnownNoise(m, n.userBodyNoiseRaw)
	var valIsNoise func(string) bool
	if nc := util.NewNoiseChecker(m.Noise); nc != nil {
		valIsNoise = nc.IsNoisy
	}

	switch {
	case pkg.IsJSON(recBody) && pkg.IsJSON(input.body):
		if !verifyJSONDetectedDynamicOnly(recBody, input.body, known, detected, k, valIsNoise) {
			return nil, false
		}
	case isFormURLEncoded(r.Header):
		if !verifyFormDetectedDynamicOnly(string(recBody), string(input.body), known, detected, k, valIsNoise) {
			return nil, false
		}
	default:
		return nil, false
	}

	// Re-verify with strictKnown by attaching detected paths ONLY to a shallow
	// copy's Spec.ReqBodyNoise (leaving user n.body and clock rules untouched)
	// so every user regex pattern, camelCase/suffix rule, clock rule, and
	// redaction still fails closed authoritatively.
	mMerged := *m
	mMerged.Spec.ReqBodyNoise = mergeReqBodyNoise(m.Spec.ReqBodyNoise, detected)
	kMerged := newStrictKnown(&mMerged, n, nil)
	kMerged.envCtx = ctx
	if len(kMerged.bodyDiffs(r, input)) > 0 {
		return nil, false
	}

	return detected, true
}

func verifyJSONDetectedDynamicOnly(recBody, liveBody []byte, known, detected map[string][]string, k strictKnown, valIsNoise func(string) bool) bool {
	recVal, ok := decodeJSONDoc(recBody)
	if !ok {
		return false
	}
	liveVal, ok := decodeJSONDoc(liveBody)
	if !ok {
		return false
	}
	matchedAny := false
	ok = walkJSONDynamicOnly("", "", recVal, liveVal, known, detected, k, valIsNoise, 0, &matchedAny)
	return ok && matchedAny
}

func isPathKnownNoise(exactPath, legacyPath string, rec, live any, known map[string][]string, k strictKnown) bool {
	if legacyPath != "" {
		if k.n.body.Covers(legacyPath, scalarText(rec), isScalar(rec)) &&
			k.n.body.Covers(legacyPath, scalarText(live), isScalar(live)) {
			return true
		}
		if pats, ok := known[legacyPath]; ok && len(pats) == 0 {
			return true
		}
	}
	if exactPath != "" && k.learnedAt("body."+exactPath, "body."+legacyPath) {
		return true
	}
	return false
}

func isPathDetected(path string, detected map[string][]string) bool {
	if len(detected) == 0 || path == "" {
		return false
	}
	if _, ok := detected["body."+path]; ok {
		return true
	}
	if _, ok := detected[path]; ok {
		return true
	}
	return false
}

func walkJSONDynamicOnly(exactPath, legacyPath string, rec, live any, known, detected map[string][]string, k strictKnown, valIsNoise func(string) bool, depth int, matchedAny *bool) bool {
	if depth > maxNoiseDetectDepth {
		return false
	}
	if isPathKnownNoise(exactPath, legacyPath, rec, live, known, k) {
		return true
	}
	switch rv := rec.(type) {
	case map[string]any:
		lv, ok := live.(map[string]any)
		if !ok || len(rv) != len(lv) {
			return false
		}
		for key, rChild := range rv {
			lChild, exists := lv[key]
			if !exists {
				return false
			}
			childExact := key
			if exactPath != "" {
				childExact = exactPath + "." + key
			}
			childLegacy := key
			if legacyPath != "" {
				childLegacy = legacyPath + "." + key
			}
			if !walkJSONDynamicOnly(childExact, childLegacy, rChild, lChild, known, detected, k, valIsNoise, depth+1, matchedAny) {
				return false
			}
		}
		return true
	case []any:
		lv, ok := live.([]any)
		if !ok || len(rv) != len(lv) {
			return false
		}
		for i := range rv {
			elemExact := exactPath + "[" + strconv.Itoa(i) + "]"
			elemLegacy := legacyPath + "[]"
			if !walkJSONDynamicOnly(elemExact, elemLegacy, rv[i], lv[i], known, detected, k, valIsNoise, depth+1, matchedAny) {
				return false
			}
		}
		return true
	case string:
		lv, ok := live.(string)
		if !ok {
			return false
		}
		if rv == lv {
			return true
		}
		if valIsNoise != nil && valIsNoise(rv) {
			return true
		}
		if !isPathDetected(legacyPath, detected) {
			return false
		}
		if !isAutoDetectDynamicString(legacyPath, rv, lv) {
			return false
		}
		*matchedAny = true
		return true
	case json.Number:
		lv, ok := live.(json.Number)
		if !ok {
			return false
		}
		if rv.String() == lv.String() || sameScalar(rv, lv) {
			return true
		}
		if valIsNoise != nil && valIsNoise(rv.String()) {
			return true
		}
		if !isPathDetected(legacyPath, detected) {
			return false
		}
		if !isAutoDetectDynamicNumber(rv.String(), lv.String()) {
			return false
		}
		*matchedAny = true
		return true
	case bool:
		lv, ok := live.(bool)
		if !ok {
			return false
		}
		// Never auto-learn boolean flips (e.g. active: true -> false).
		return rv == lv
	case nil:
		return live == nil
	default:
		return false
	}
}

func verifyFormDetectedDynamicOnly(recRaw, liveRaw string, known, detected map[string][]string, k strictKnown, valIsNoise func(string) bool) bool {
	recQ, err := url.ParseQuery(recRaw)
	if err != nil {
		return false
	}
	liveQ, err := url.ParseQuery(liveRaw)
	if err != nil {
		return false
	}
	if len(recQ) != len(liveQ) {
		return false
	}
	matchedAny := false
	for key, rVals := range recQ {
		lVals, ok := liveQ[key]
		if !ok || len(rVals) != len(lVals) {
			return false
		}
		for i := range rVals {
			if rVals[i] == lVals[i] {
				continue
			}
			if isPathKnownNoise(key, key, rVals[i], lVals[i], known, k) {
				continue
			}
			if valIsNoise != nil && valIsNoise(rVals[i]) {
				continue
			}
			if !isPathDetected(key, detected) {
				return false
			}
			if !isAutoDetectDynamicString(key, rVals[i], lVals[i]) && !isAutoDetectDynamicNumber(rVals[i], lVals[i]) {
				return false
			}
			matchedAny = true
		}
	}
	return matchedAny
}

// isAutoDetectDynamicNumber returns true ONLY when both recorded and live
// numeric values are plausible modern Unix timestamps (2020-01-01 .. 2033-05-18
// for 10-digit seconds so sequential 10-digit IDs like 1000000001 and 10-digit
// phone numbers like 2125550100 are never accepted; 2020-01-01 .. 2036-01-01
// for 13-digit ms / 16-digit us / 19-digit ns) and any fractional suffix
// consists strictly of ASCII digits.
func isAutoDetectDynamicNumber(recStr, liveStr string) bool {
	return isPlausibleEpochNumber(recStr) && isPlausibleEpochNumber(liveStr)
}

func isPlausibleEpochNumber(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" || s[0] == '-' {
		return false
	}
	intPart := s
	if dot := strings.IndexByte(s, '.'); dot >= 0 {
		frac := s[dot+1:]
		if len(frac) == 0 || len(frac) > 9 {
			return false
		}
		for i := 0; i < len(frac); i++ {
			if frac[i] < '0' || frac[i] > '9' {
				return false
			}
		}
		intPart = s[:dot]
	}
	if len(intPart) < 10 || len(intPart) > 19 {
		return false
	}
	for i := 0; i < len(intPart); i++ {
		if intPart[i] < '0' || intPart[i] > '9' {
			return false
		}
	}
	v, err := strconv.ParseInt(intPart, 10, 64)
	if err != nil {
		return false
	}
	switch len(intPart) {
	case 10: // Modern Unix seconds: 2020-01-01 .. 2033-05-18 (excludes 10xx..15xx IDs and 2xxx..9xxx phone numbers)
		return v >= 1_577_836_800 && v <= 1_999_999_999
	case 13: // Modern Unix milliseconds: 2020-01-01 .. 2036-01-01
		return v >= 1_577_836_800_000 && v <= 2_082_758_400_000
	case 16: // Modern Unix microseconds: 2020-01-01 .. 2036-01-01
		return v >= 1_577_836_800_000_000 && v <= 2_082_758_400_000_000
	case 19: // Modern Unix nanoseconds: 2020-01-01 .. 2036-01-01
		return v >= 1_577_836_800_000_000_000 && v <= 2_082_758_400_000_000_000
	default:
		return false
	}
}

// isAutoDetectDynamicString returns true ONLY when BOTH recorded and live
// string values belong to the SAME self-generated dynamic value class:
// full timestamp (with time-of-day, never bare calendar dates), modern Unix
// epoch, UUID/ULID/ObjectID, JWT with identical non-temporal claims, or
// high-entropy random token/nonce.
func isAutoDetectDynamicString(_ string, rec, live string) bool {
	rec = strings.TrimSpace(rec)
	live = strings.TrimSpace(live)
	if rec == "" || live == "" || rec == live {
		return false
	}
	if isTimestampString(rec) && isTimestampString(live) {
		return true
	}
	if isPlausibleEpochNumber(rec) && isPlausibleEpochNumber(live) {
		return true
	}
	if isUUIDOrStructuredRandomIDPair(rec, live) {
		return true
	}
	if _, _, isRecJWT := parseJWTParts(rec); isRecJWT {
		return isDynamicJWTPair(rec, live)
	}
	if _, _, isLiveJWT := parseJWTParts(live); isLiveJWT {
		return false
	}
	if isHighEntropyTokenPair(rec, live) {
		return true
	}
	return false
}

// timestampLayouts intentionally excludes bare calendar dates ("2006-01-02")
// so business dates like birth_date, check_in, or billing_start are never
// auto-learned.
var timestampLayouts = []string{
	time.RFC3339Nano,
	time.RFC3339,
	time.RFC1123,
	time.RFC1123Z,
	time.RFC822,
	time.RFC822Z,
	"2006-01-02T15:04:05.999999999",
	"2006-01-02T15:04:05",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02 15:04:05",
	"2006-01-02 15:04:05Z07:00",
}

func isTimestampString(s string) bool {
	if len(s) < 15 || len(s) > 40 {
		return false
	}
	for _, layout := range timestampLayouts {
		if _, err := time.Parse(layout, s); err == nil {
			return true
		}
	}
	return false
}

func isHexByte(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func isAllHexWithMixedClasses(s string) bool {
	if len(s) == 0 {
		return false
	}
	hasDigit, hasAlpha := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !isHexByte(c) {
			return false
		}
		if c >= '0' && c <= '9' {
			hasDigit = true
		} else {
			hasAlpha = true
		}
	}
	return hasDigit && hasAlpha
}

func isUUID(s string) bool {
	// Standard 36-char dashed UUID: 8-4-4-4-12
	if len(s) == 36 && s[8] == '-' && s[13] == '-' && s[18] == '-' && s[23] == '-' {
		for i := 0; i < 36; i++ {
			if i == 8 || i == 13 || i == 18 || i == 23 {
				continue
			}
			if !isHexByte(s[i]) {
				return false
			}
		}
		return true
	}
	// 32-char compact hex UUID with non-trivial entropy and dispersed digits
	if len(s) == 32 && isAllHexWithMixedClasses(s) {
		return isHexRandomCore(s)
	}
	return false
}

func isCrockfordBase32ULID(s string) bool {
	if len(s) != 26 {
		return false
	}
	// Spec: ULID's 48-bit timestamp starts with '0'..'7'.
	if s[0] < '0' || s[0] > '7' {
		return false
	}
	// Uniform case (all upper or all lower) rejects mixed-case CamelCase IDs.
	hasDigit, hasLower, hasUpper := false, false, false
	var counts [256]int
	for i := 0; i < len(s); i++ {
		c := s[i]
		counts[c]++
		switch {
		case c >= '0' && c <= '9':
			hasDigit = true
		case (c >= 'A' && c <= 'H') || (c >= 'J' && c <= 'K') || (c >= 'M' && c <= 'N') || (c >= 'P' && c <= 'T') || (c >= 'V' && c <= 'Z'):
			hasUpper = true
		case (c >= 'a' && c <= 'h') || (c >= 'j' && c <= 'k') || (c >= 'm' && c <= 'n') || (c >= 'p' && c <= 't') || (c >= 'v' && c <= 'z'):
			hasLower = true
		default:
			return false
		}
	}
	if !hasDigit || (!hasLower && !hasUpper) || (hasLower && hasUpper) {
		return false
	}
	return shannonEntropy(s, &counts) >= 3.0
}

func splitPrefixedRandomID(s string) (prefix, suffix string, ok bool) {
	if isUUID(s) || isCrockfordBase32ULID(s) || (len(s) == 24 && isAllHexWithMixedClasses(s) && isHexRandomCore(s)) {
		return "", s, true
	}
	// Prefixed UUID or ULID (e.g. req-<uuid>, trace_<uuid>, idempotency-<uuid>).
	// Prefix MUST match identically between recorded and live so a changed
	// business prefix (e.g. custA_<uuid> -> custB_<uuid>) is always refused.
	if idx := strings.IndexAny(s, "_-:"); idx > 0 && idx < len(s)-20 {
		cand := s[idx+1:]
		if isUUID(cand) || isCrockfordBase32ULID(cand) {
			return s[:idx+1], cand, true
		}
	}
	return "", "", false
}

func isUUIDOrStructuredRandomIDPair(rec, live string) bool {
	rPref, rSuf, okR := splitPrefixedRandomID(rec)
	if !okR {
		return false
	}
	lPref, lSuf, okL := splitPrefixedRandomID(live)
	if !okL {
		return false
	}
	return rPref == lPref && rSuf != lSuf
}

var jwtTemporalClaims = map[string]bool{
	"iat":       true,
	"exp":       true,
	"nbf":       true,
	"jti":       true,
	"auth_time": true,
	"nonce":     true,
}

func parseJWTParts(s string) (map[string]any, map[string]any, bool) {
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return nil, nil, false
	}
	if len(parts[0]) < 8 || len(parts[1]) < 8 || len(parts[2]) < 8 {
		return nil, nil, false
	}
	hdrBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, nil, false
	}
	payBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, nil, false
	}
	if _, err := base64.RawURLEncoding.DecodeString(parts[2]); err != nil {
		return nil, nil, false
	}
	var hdr, pay map[string]any
	hdrDec := json.NewDecoder(bytes.NewReader(hdrBytes))
	hdrDec.UseNumber()
	if err := hdrDec.Decode(&hdr); err != nil || len(hdr) == 0 {
		return nil, nil, false
	}
	payDec := json.NewDecoder(bytes.NewReader(payBytes))
	payDec.UseNumber()
	if err := payDec.Decode(&pay); err != nil || len(pay) == 0 {
		return nil, nil, false
	}
	return hdr, pay, true
}

// isDynamicJWTPair returns true ONLY when both values are structurally valid
// JWTs whose header and EVERY non-temporal payload claim (e.g. sub, tenant_id,
// role, scope) are identical — only temporal/nonce claims (iat, exp, nbf, jti,
// auth_time, nonce) and signature may vary.
func isDynamicJWTPair(rec, live string) bool {
	rHdr, rPay, ok := parseJWTParts(rec)
	if !ok {
		return false
	}
	lHdr, lPay, ok := parseJWTParts(live)
	if !ok {
		return false
	}
	if !reflect.DeepEqual(rHdr, lHdr) {
		return false
	}
	if len(rPay) != len(lPay) {
		return false
	}
	for k, rv := range rPay {
		lv, exists := lPay[k]
		if !exists {
			return false
		}
		if jwtTemporalClaims[k] {
			continue
		}
		if !reflect.DeepEqual(rv, lv) {
			return false
		}
	}
	return true
}

// isTokenPrefixWord reports whether p is a short human-readable token prefix
// (e.g. "sk", "pk", "tok", "req", "user", "admin", "custA", "role1") rather
// than a random mixed-case/digit leading chunk inside a raw base64url token.
func isTokenPrefixWord(p string) bool {
	if len(p) < 2 || len(p) > 12 {
		return false
	}
	if len(p) == 2 {
		return (p[0] >= 'a' && p[0] <= 'z' && p[1] >= 'a' && p[1] <= 'z') ||
			(p[0] >= 'A' && p[0] <= 'Z' && p[1] >= 'A' && p[1] <= 'Z')
	}
	first := p[0]
	if (first < 'a' || first > 'z') && (first < 'A' || first > 'Z') {
		return false
	}
	seenDigit := false
	digitCount := 0
	caseChanges := 0
	prevUpper := first >= 'A' && first <= 'Z'
	for i := 1; i < len(p); i++ {
		c := p[i]
		switch {
		case c >= '0' && c <= '9':
			seenDigit = true
			digitCount++
			if digitCount > 2 {
				return false
			}
		case c >= 'a' && c <= 'z':
			if seenDigit {
				return false
			}
			if prevUpper {
				caseChanges++
				prevUpper = false
			}
		case c >= 'A' && c <= 'Z':
			if seenDigit {
				return false
			}
			if !prevUpper {
				caseChanges++
				prevUpper = true
			}
		default:
			return false
		}
		if caseChanges > 1 {
			return false
		}
	}
	return true
}

func splitBenignTokenPrefix(s string) (prefix, core string) {
	if idx := strings.IndexAny(s, "_-"); idx >= 2 && idx <= 12 && len(s)-idx-1 >= 16 {
		if isTokenPrefixWord(s[:idx]) {
			return s[:idx+1], s[idx+1:]
		}
	}
	return "", s
}

func isHexRandomCore(core string) bool {
	if len(core) < 16 || !isAllHexWithMixedClasses(core) {
		return false
	}
	var counts [256]int
	digitRuns := 0
	inDigit := false
	for i := 0; i < len(core); i++ {
		c := core[i]
		counts[c]++
		if c >= '0' && c <= '9' {
			if !inDigit {
				digitRuns++
				inDigit = true
			}
		} else {
			inDigit = false
		}
	}
	// At least 2 separated digit runs excludes sequential trailing hex counters
	// like "abcdef0000000001".
	return digitRuns >= 2 && shannonEntropy(core, &counts) >= 2.8
}

func isHighEntropyTokenPair(rec, live string) bool {
	if !isHighEntropyToken(rec) || !isHighEntropyToken(live) {
		return false
	}
	prefRec, coreRec := splitBenignTokenPrefix(rec)
	prefLive, coreLive := splitBenignTokenPrefix(live)
	// A changed business prefix (e.g. user_<hex> -> admin_<hex>) is never
	// auto-learned even when the suffix is random.
	if prefRec != prefLive || coreRec == coreLive {
		return false
	}
	minLen := len(coreRec)
	if len(coreLive) < minLen {
		minLen = len(coreLive)
	}
	if minLen == 0 {
		return false
	}
	// Two genuinely independent random tokens never share more than half of
	// their core characters as a common prefix or suffix (rejects sequential
	// business identifiers like "customer_account_000001" vs "...000002").
	pref := 0
	for pref < minLen && coreRec[pref] == coreLive[pref] {
		pref++
	}
	if pref > minLen/2 {
		return false
	}
	suff := 0
	for suff < minLen && coreRec[len(coreRec)-1-suff] == coreLive[len(coreLive)-1-suff] {
		suff++
	}
	return suff <= minLen/2
}

// collapseClockArrayIndices normalizes numeric array indices in a clock path
// (e.g. "body.events[0].ts" -> "body.events[].ts") so array-element clocks
// match mocknoise's wildcard ReqBodyNoise keys.
func collapseClockArrayIndices(path string) string {
	if !strings.ContainsRune(path, '[') {
		return path
	}
	var b strings.Builder
	b.Grow(len(path))
	for i := 0; i < len(path); {
		if path[i] == '[' {
			end := strings.IndexByte(path[i+1:], ']')
			if end > 0 {
				allDigits := true
				for j := i + 1; j < i+1+end; j++ {
					if path[j] < '0' || path[j] > '9' {
						allDigits = false
						break
					}
				}
				if allDigits {
					b.WriteString("[]")
					i += end + 2
					continue
				}
			}
		}
		b.WriteByte(path[i])
		i++
	}
	return b.String()
}

// isWordLikeSegment reports whether seg (length >= 3) is a human word segment
// (all lowercase, all uppercase, or TitleCase [A-Z][a-z]+) rather than a
// random mixed-case cryptographic token chunk.
func isWordLikeSegment(seg string) bool {
	if len(seg) < 3 {
		return false
	}
	allLower, allUpper, titleCase := true, true, seg[0] >= 'A' && seg[0] <= 'Z'
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		isLower := c >= 'a' && c <= 'z'
		isUpper := c >= 'A' && c <= 'Z'
		if !isLower && !isUpper {
			return false
		}
		if !isLower {
			allLower = false
		}
		if !isUpper {
			allUpper = false
		}
		if i > 0 && !isLower {
			titleCase = false
		}
	}
	return allLower || allUpper || titleCase
}

// hasWordSeparatedCodeStructure reports whether s looks like a multi-segment
// human/business code separated by '-' or '_' (e.g. "us-east-1-Prod-Web-01-A",
// "Ord_Item_2026_01_East_Tier_1", "INV-ACME-2026-0001") rather than a random
// base64url token that happens to contain '-' or '_' characters.
func hasWordSeparatedCodeStructure(s string) bool {
	parts := strings.FieldsFunc(s, func(r rune) bool { return r == '-' || r == '_' })
	if len(parts) < 3 {
		return false
	}
	wordCount := 0
	for _, p := range parts {
		if isWordLikeSegment(p) {
			wordCount++
		}
	}
	return wordCount >= 2
}

func isHighEntropyToken(s string) bool {
	if len(s) < 16 || len(s) > 256 {
		return false
	}
	// Reject whitespace, dots (JWT/hostnames/versioned keys), emails, and URL paths.
	if strings.ContainsAny(s, " \t\r\n@.") || strings.HasPrefix(s, "/") || strings.Contains(s, "//") {
		return false
	}
	// Strip a single short benign prefix (e.g. "tok_", "nonce-", "req_") before entropy scoring.
	_, core := splitBenignTokenPrefix(s)
	if len(core) < 16 {
		return false
	}
	// Pure hex random token >= 16 chars with dispersed digits and entropy >= 2.8.
	if isAllHexWithMixedClasses(core) {
		return isHexRandomCore(core)
	}
	// Reject multi-segment human/business codes ("us-east-1-Prod-Web-01-A",
	// "Ord_Item_2026_01_East_Tier_1") while allowing real base64/base64url
	// tokens that randomly contain '-', '_', '+', '/', or trailing '='.
	if hasWordSeparatedCodeStructure(core) {
		return false
	}
	var digits, lower, upper, sepCount int
	var digitRuns, curDigitRun int
	var upperStartsWord int
	var counts [256]int
	for i := 0; i < len(core); i++ {
		c := core[i]
		counts[c]++
		switch {
		case c >= '0' && c <= '9':
			digits++
			if curDigitRun == 0 {
				digitRuns++
			}
			curDigitRun++
		case c >= 'a' && c <= 'z':
			lower++
			curDigitRun = 0
		case c >= 'A' && c <= 'Z':
			upper++
			curDigitRun = 0
			if i+2 < len(core) && core[i+1] >= 'a' && core[i+1] <= 'z' && core[i+2] >= 'a' && core[i+2] <= 'z' {
				upperStartsWord++
			}
		case c == '-' || c == '_':
			sepCount++
			curDigitRun = 0
		case c == '=' || c == '+' || c == '/':
			curDigitRun = 0
		default:
			return false
		}
	}
	ent := shannonEntropy(core, &counts)
	// Lowercase-only alphanumeric random tokens (e.g. 24+ char random base36/nanoid).
	if upper == 0 {
		return sepCount == 0 && len(core) >= 24 && digits >= 4 && lower >= 4 && digitRuns >= 2 && ent >= 3.6
	}
	// Mixed-case cryptographic tokens (base64, base64url, base62): require both
	// cases plus at least one digit (all-caps serial codes fail lower >= 2).
	if lower < 2 || upper < 2 || digits < 1 {
		return false
	}
	// Reject PascalCase/TitleCase business identifiers where almost every
	// uppercase letter begins a lowercase word [A-Z][a-z]{2,} (for example
	// "AcmeCorp2026Q1PlanB2", "Order99Item42Confirmed", "User12345Profile67890").
	// In uniform random base64/base62 only ~16.5% of uppercase letters precede
	// two lowercase letters, whereas PascalCase words exceed 50-100%.
	if upper <= 6 && upperStartsWord*2 >= upper {
		return false
	}
	if upperStartsWord*3 >= upper*2 {
		return false
	}
	// Reject single-digit-cluster business identifiers with skewed case or
	// multiple TitleCase words (e.g. "OrderStatusConfirmed2026").
	if digitRuns == 1 && lower+upper >= 12 && (upper*3 < lower || (upperStartsWord >= 2 && ent < 4.2)) {
		return false
	}
	// Reject strongly lowercase-dominant English phrases with minimal uppercase.
	if len(core) >= 20 && upper*4 < lower {
		return false
	}
	return ent >= 3.5
}

func shannonEntropy(s string, counts *[256]int) float64 {
	n := float64(len(s))
	if n == 0 {
		return 0
	}
	var ent float64
	for _, c := range counts {
		if c == 0 {
			continue
		}
		p := float64(c) / n
		ent -= p * math.Log2(p)
	}
	return ent
}

// hasExactHostAndLoginFit reports whether fits already contains at least one
// recording matching both the live host/port and every live login header
// without relying on cross-host or cross-user fallback.
func hasExactHostAndLoginFit(fits []*models.Mock, input *req, live destination, n strictNoise) bool {
	for _, m := range fits {
		if m == nil || m.Spec.HTTPReq == nil {
			continue
		}
		if sameDestination(live, recordedDestination(m)) && len(loginHeaderDiffsFor(input, m, n)) == 0 {
			return true
		}
	}
	return false
}

// betterNoiseDetectCandidatesForWeakStrictFits returns noise-detection
// candidates that strictly outrank every weak strictFits candidate on host or
// login-header identity:
//   - If strictFits has NO same-host candidate (e.g. a previously learned
//     session mock from Host B matched), any same-host noise-detect candidate
//     (Host A's unlearned recording) wins.
//   - If strictFits has same-host candidates none of which match the live
//     caller's login headers (e.g. Bob's previously learned session mock
//     matched Alice's call), any same-host + exact-login noise-detect candidate
//     (Alice's unlearned recording) wins.
func betterNoiseDetectCandidatesForWeakStrictFits(strictFits []*models.Mock, ndCands []strictNoiseDetectCandidate, input *req, live destination, n strictNoise) []strictNoiseDetectCandidate {
	if len(ndCands) == 0 {
		return nil
	}
	strictHasSameHost := false
	for _, m := range strictFits {
		if m != nil && m.Spec.HTTPReq != nil && sameDestination(live, recordedDestination(m)) {
			strictHasSameHost = true
			break
		}
	}
	var better []strictNoiseDetectCandidate
	for _, c := range ndCands {
		if c.mock == nil || c.mock.Spec.HTTPReq == nil {
			continue
		}
		if !sameDestination(live, recordedDestination(c.mock)) {
			continue
		}
		if !strictHasSameHost {
			better = append(better, c)
			continue
		}
		if len(loginHeaderDiffsFor(input, c.mock, n)) == 0 {
			better = append(better, c)
		}
	}
	return better
}

// strictServeNoiseDetectFits ranks --mock-noise-detection candidates (own test
// first -> same host first -> header/login ranking -> fewest learned fields
// within the winning host+login tier -> recorded order), partitions
// ConsumeCursorSaturate groups by destination and login headers before cursor
// selection, claims the winner passing detectedNoise (suppressed when an
// absent-header excusal was used), and emits at most one Info notice per test
// set naming learned field paths (never raw values).
func (h *HTTP) strictServeNoiseDetectFits(ctx context.Context, input *req, live destination, cands []strictNoiseDetectCandidate, own func(*models.Mock) bool, mockDb integrations.MockMemDb, n strictNoise, statefulMocks bool) (served *models.Mock, answered *answeredSequence, retry bool, err error) {
	if len(cands) == 0 {
		return nil, nil, false, nil
	}
	detectedByMock := make(map[*models.Mock]map[string][]string, len(cands))
	fits := make([]*models.Mock, 0, len(cands))
	for _, c := range cands {
		detectedByMock[c.mock] = c.detected
		fits = append(fits, c.mock)
	}
	fits, minRedactedSlots := preferFewerRedactedURLFits(input, fits, n.url)
	fits = preferLatestStartupBoot(fits, own, integrations.StartupCutoffOf(mockDb))
	if ambiguousRedactedURLFits(input, fits, n.url, minRedactedSlots) {
		return nil, nil, false, errAmbiguousRedactedURL
	}
	if own != nil {
		var ownFits []*models.Mock
		for _, m := range fits {
			if own(m) {
				ownFits = append(ownFits, m)
			}
		}
		if len(ownFits) > 0 {
			fits = ownFits
		}
	}
	// Same host always comes first (before login headers or fewest learned fields).
	var sameHostFits []*models.Mock
	for _, m := range fits {
		if sameDestination(live, recordedDestination(m)) {
			sameHostFits = append(sameHostFits, m)
		}
	}
	if len(sameHostFits) > 0 {
		fits = sameHostFits
	}
	// Rank by header & login-token equality/pairing BEFORE choosing fewest
	// newly-learned fields so an exact login-token match needing 2 dynamic
	// fields is never dropped in favor of a mismatched-token recording needing 1.
	fits, rollbackHeader, emitHeaderNotice := h.rankHeaderFits(input, live, fits, own, mockDb, n)
	if len(fits) > 1 {
		topRef := fits[0]
		topDest := recordedDestination(topRef)
		topGroup := make([]*models.Mock, 0, len(fits))
		for _, m := range fits {
			if sameDestination(recordedDestination(m), topDest) && sameLoginHeaderValues(m, topRef, n) {
				topGroup = append(topGroup, m)
			}
		}
		if len(topGroup) > 1 {
			minFields := len(detectedByMock[topGroup[0]])
			for _, m := range topGroup[1:] {
				if k := len(detectedByMock[m]); k < minFields {
					minFields = k
				}
			}
			fewest := make([]*models.Mock, 0, len(topGroup))
			for _, m := range topGroup {
				if len(detectedByMock[m]) == minFields {
					fewest = append(fewest, m)
				}
			}
			fits = fewest
		} else if len(topGroup) == 1 {
			fits = topGroup
		}
	}
	baseMember := func(m *models.Mock) bool {
		if hasVariables(m) || string(m.Spec.HTTPReq.Method) != input.method {
			return false
		}
		if strictFitsMock(ctx, input, live, m, n) {
			return true
		}
		_, ok := strictNoiseDetectMatchesMock(ctx, input, live, m, n)
		return ok
	}

	var (
		picked *models.Mock
		commit func()
	)
	if statefulMocks && fits[0].TestModeInfo.Consume == models.ConsumeCursorSaturate {
		_, exactSeq := integrations.SequenceViewOf(mockDb)
		cs, hasCursor := mockDb.(integrations.MockCursor)
		// Partition by destination and login-header values before
		// strictCursorPick so login-header ranking is preserved instead of
		// being re-sorted by recording timestamp.
		remaining := fits
		pickedFromGroup := false
		for len(remaining) > 0 {
			chosenRef := remaining[0]
			chosenDest := recordedDestination(chosenRef)
			sameGroup := make([]*models.Mock, 0, len(remaining))
			var otherGroup []*models.Mock
			for _, m := range remaining {
				if sameDestination(recordedDestination(m), chosenDest) && sameLoginHeaderValues(m, chosenRef, n) {
					sameGroup = append(sameGroup, m)
				} else {
					otherGroup = append(otherGroup, m)
				}
			}
			if !exactSeq && hasCursor && len(otherGroup) > 0 {
				hasUnserved := false
				for _, m := range sameGroup {
					if m.TestModeInfo.Consume != models.ConsumeCursorSaturate || cs.MockCursorIndex(servedKey(m), 2) == 0 {
						hasUnserved = true
						break
					}
				}
				if !hasUnserved {
					var sameDestOther []*models.Mock
					otherHasUnserved := false
					for _, m := range otherGroup {
						if !sameDestination(recordedDestination(m), chosenDest) {
							continue
						}
						sameDestOther = append(sameDestOther, m)
						if m.TestModeInfo.Consume != models.ConsumeCursorSaturate || cs.MockCursorIndex(servedKey(m), 2) == 0 {
							otherHasUnserved = true
						}
					}
					if otherHasUnserved {
						remaining = sameDestOther
						continue
					}
					if !hasExactLoginMatch(input, chosenRef) && len(sameDestOther) > 0 {
						sameDest := make([]*models.Mock, 0, len(sameGroup)+len(sameDestOther))
						sameDest = append(sameDest, sameGroup...)
						sameDest = append(sameDest, sameDestOther...)
						sort.SliceStable(sameDest, func(i, j int) bool {
							ti, tj := sameDest[i].Spec.ReqTimestampMock, sameDest[j].Spec.ReqTimestampMock
							if !ti.Equal(tj) {
								return ti.Before(tj)
							}
							return sameDest[i].Name < sameDest[j].Name
						})
						picked = sameDest[len(sameDest)-1]
						pickedFromGroup = true
						break
					}
				}
			}
			groupMember := func(m *models.Mock) bool {
				return sameDestination(recordedDestination(m), chosenDest) && sameLoginHeaderValues(m, chosenRef, n) && baseMember(m)
			}
			picked, commit, answered = h.strictCursorPick(sameGroup, own, mockDb, statefulMocks, groupMember)
			if answered == nil {
				pickedFromGroup = true
				break
			}
			remaining = otherGroup
		}
		if !pickedFromGroup && !exactSeq {
			picked, commit, answered = h.strictCursorPick(fits, own, mockDb, statefulMocks, baseMember)
		}
	} else {
		picked, commit, answered = h.strictCursorPick(fits, own, mockDb, statefulMocks, baseMember)
	}
	if answered != nil {
		if rollbackHeader != nil {
			rollbackHeader()
		}
		return nil, answered, false, nil
	}

	// Suppress ReqBodyNoise persistence whenever an excused absent header was
	// relied upon (honoring ServedWithHeaderExcusal contract before h.claim
	// writes consumedList/consumedPersistent).
	var excAbsentNames []models.ExcusedAbsentHeader
	if n.absentNames != nil || !n.effectiveAbsentBucket(ctx).Empty() {
		excAbsentNames = excusedAbsentHeaderNamesForStrict(ctx, picked, input.header, liveHost(input), n.header, n.headerPats, n.absentVerdictFor(picked), n.absentNameOK(), n.effectiveAbsentBucket(ctx))
	}
	claimDetected := detectedByMock[picked]
	if len(excAbsentNames) > 0 {
		claimDetected = nil
	}

	claimCtx := ctx
	if !provenswitch.On() {
		claimCtx = context.WithValue(ctx, keepForRepeatsKey{}, true)
	}
	served, claimed, err := h.claim(claimCtx, picked, mockDb, claimDetected, nil)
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
	if n.absentNames != nil && len(excAbsentNames) > 0 {
		n.absentNames.RecordExcusedAbsentHeaderNames(picked, excAbsentNames)
	}
	if commit != nil {
		commit()
	}
	if emitHeaderNotice != nil {
		emitHeaderNotice(served)
	}
	if len(claimDetected) > 0 {
		if _, dry := mockDb.(answeredOnly); !dry {
			h.emitNoiseDetectNoticeOnce(mockDb, claimDetected)
		}
	}
	return served, nil, false, nil
}

// emitNoiseDetectNoticeOnce emits at most one Info notice per set when a
// recording is served via --mock-noise-detection (naming field paths only,
// never request values). Dry-match / moved heldScope stores return nil from
// headerPreferencePairsFor and emit nothing.
func (h *HTTP) emitNoiseDetectNoticeOnce(mockDb integrations.MockMemDb, detected map[string][]string) {
	if h.Logger == nil || len(detected) == 0 {
		return
	}
	pairs := h.headerPreferencePairsFor(mockDb)
	if pairs == nil || !pairs.EmitNoticeOnce("noise_detect") {
		return
	}
	fields := make([]string, 0, len(detected))
	for k := range detected {
		fields = append(fields, k)
	}
	sort.Strings(fields)
	h.Logger.Info("http: learned dynamic request-body noise under --mock-noise-detection",
		zap.Strings("fields", fields))
}
