package http

import (
	"bytes"
	"context"
	"encoding/json"
	"hash/fnv"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/authid"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mismatch"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

const (
	// maxNoiseDetectBodyBytes bounds per-candidate JSON/form body inspection
	// when --mock-noise-detection is active so oversized decoded payloads
	// (> 512 KiB) are never learned.
	maxNoiseDetectBodyBytes = 512 << 10 // 512 KiB
	maxNoiseDetectDepth     = 64
	maxRouteFieldCacheSize  = 256
	maxRouteFieldPostingLen = 16
)

// Test counters (nil in production; zero overhead when unset) for Q21
// 30,000-recording / 200-concurrent-caller proofs.
var (
	httpLearnRouteLoadsForTest  atomic.Pointer[atomic.Int64]
	httpLearnJSONDecodesForTest atomic.Pointer[atomic.Int64]
	httpLearnRouteBuildsForTest atomic.Pointer[atomic.Int64]
)

func recordHTTPLearnRouteLoad() {
	if c := httpLearnRouteLoadsForTest.Load(); c != nil {
		c.Add(1)
	}
}

func recordHTTPLearnJSONDecode() {
	if c := httpLearnJSONDecodesForTest.Load(); c != nil {
		c.Add(1)
	}
}

func recordHTTPLearnRouteBuild() {
	if c := httpLearnRouteBuildsForTest.Load(); c != nil {
		c.Add(1)
	}
}

func isNoiseDetectDynamicScalar(path, recStr, liveStr string, opts dynamicval.Options, allowMeasured bool) bool {
	return isNoiseDetectDynamicScalarWithPolicy(path, recStr, liveStr, opts, allowMeasured, true)
}

func isNoiseDetectDynamicScalarWithPolicy(path, recStr, liveStr string, opts dynamicval.Options, allowMeasured, allowAppMintedID bool) bool {
	if (mismatch.LooksLikeSecretValue(recStr) && !looksLikeJWTString(recStr)) ||
		(mismatch.LooksLikeSecretValue(liveStr) && !looksLikeJWTString(liveStr)) {
		return false
	}
	callOpts := opts
	callOpts.FieldName = path
	verdict, kind, _ := dynamicval.MatchValueVerdict(recStr, liveStr, callOpts)
	if verdict == dynamicval.VerdictAppMinted {
		return allowAppMintedID || kind == dynamicval.KindTimestamp || isNonEntityEphemeralBodyField(path)
	}
	return allowMeasured && verdict == dynamicval.VerdictUnclear && kind == dynamicval.KindMeasured
}

func isNonEntityEphemeralBodyField(path string) bool {
	leaf := strings.ToLower(strings.TrimPrefix(path, "body."))
	if dot := strings.LastIndexByte(leaf, '.'); dot >= 0 {
		leaf = leaf[dot+1:]
	}
	if br := strings.IndexByte(leaf, '['); br >= 0 {
		leaf = leaf[:br]
	}
	switch leaf {
	case "request_id", "requestid", "req_id", "reqid",
		"trace_id", "traceid", "correlation_id", "correlationid",
		"nonce", "idempotency_key", "idempotencykey":
		return true
	}
	return false
}

func verifyJSONDetectedDynamicOnly(recBody, liveBody []byte, known, detected map[string][]string, k strictKnown, valIsNoise func(string) bool, opts dynamicval.Options, allowMeasured, allowAppMintedID bool) bool {
	recVal, ok := decodeJSONDoc(recBody)
	if !ok {
		return false
	}
	liveVal, ok := decodeJSONDoc(liveBody)
	if !ok {
		return false
	}
	matchedAny := false
	ok = walkJSONDynamicOnly("", "", recVal, liveVal, known, detected, k, valIsNoise, opts, allowMeasured, allowAppMintedID, 0, &matchedAny)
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

func walkJSONDynamicOnly(exactPath, legacyPath string, rec, live any, known, detected map[string][]string, k strictKnown, valIsNoise func(string) bool, opts dynamicval.Options, allowMeasured, allowAppMintedID bool, depth int, matchedAny *bool) bool {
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
			if !walkJSONDynamicOnly(childExact, childLegacy, rChild, lChild, known, detected, k, valIsNoise, opts, allowMeasured, allowAppMintedID, depth+1, matchedAny) {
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
			if !walkJSONDynamicOnly(elemExact, elemLegacy, rv[i], lv[i], known, detected, k, valIsNoise, opts, allowMeasured, allowAppMintedID, depth+1, matchedAny) {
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
		if !isNoiseDetectDynamicScalarWithPolicy(exactPath, rv, lv, opts, allowMeasured, allowAppMintedID) {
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
		if !isNoiseDetectDynamicScalarWithPolicy(exactPath, rv.String(), lv.String(), opts, allowMeasured, allowAppMintedID) {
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

func verifyFormDetectedDynamicOnly(recRaw, liveRaw string, known, detected map[string][]string, k strictKnown, valIsNoise func(string) bool, opts dynamicval.Options, allowMeasured, allowAppMintedID bool) bool {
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
			if !isNoiseDetectDynamicScalarWithPolicy(key, rVals[i], lVals[i], opts, allowMeasured, allowAppMintedID) {
				return false
			}
			matchedAny = true
		}
	}
	return matchedAny
}

// collapseClockArrayIndices replaces numeric array indices like [0] with [] to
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

// emitNoiseDetectNoticeOnce emits at most one Info notice per set when a
// recording is served via --mock-noise-detection (naming field paths only,
// never request values). Dry-match / moved heldScope stores return nil from
// headerPreferencePairsFor and emit nothing.
func (h *HTTP) emitNoiseDetectNoticeOnce(mockDb integrations.MockMemDb, input *req, served *models.Mock, detected map[string][]string) {
	if len(detected) == 0 {
		return
	}
	fields := make([]string, 0, len(detected))
	for k := range detected {
		fields = append(fields, k)
	}
	sort.Strings(fields)
	if h.Logger == nil {
		return
	}
	pairs := h.headerPreferencePairsFor(mockDb)
	route := noticeRouteKey(input, served)
	if pairs == nil || !pairs.EmitNoticeOnce("noise_detect:"+route) {
		return
	}
	h.Logger.Info("http: learned dynamic request-body noise under --mock-noise-detection",
		zap.String("route", route),
		zap.Strings("fields", fields))
}

func (h *HTTP) emitSkippedBodyLearnNoticeOnce(mockDb integrations.MockMemDb, input *req, skipped int) {
	if h == nil || h.Logger == nil || skipped <= 0 {
		return
	}
	if _, dry := mockDb.(answeredOnly); dry {
		return
	}
	route := noticeRouteKey(input, nil)
	if pairs := h.headerPreferencePairsFor(mockDb); pairs != nil {
		if !pairs.EmitNoticeOnce("noise_detect_skipped_body:" + route) {
			return
		}
	} else if !h.skippedBodyLearnOnce.CompareAndSwap(false, true) {
		return
	}
	h.Logger.Info("http: skipped oversized or unparseable body during noise learning",
		zap.String("route", route),
		zap.Int("skipped", skipped),
		zap.Int("max_body_bytes", maxNoiseDetectBodyBytes))
}

func (h *HTTP) emitInboundTruncatedLearnNoticeOnce(mockDb integrations.MockMemDb, input *req) {
	if h == nil || h.Logger == nil {
		return
	}
	if _, dry := mockDb.(answeredOnly); dry {
		return
	}
	if pairs := h.headerPreferencePairsFor(mockDb); pairs != nil {
		if !pairs.EmitNoticeOnce("noise_detect_inbound_truncated") {
			return
		}
	} else if !h.inboundTruncLearnOnce.CompareAndSwap(false, true) {
		return
	}
	h.Logger.Info("http: inbound request value index truncated; body noise learning vetoed",
		zap.String("route", noticeRouteKey(input, nil)))
}

func (h *HTTP) emitGiantCohortLearnNoticeOnce(mockDb integrations.MockMemDb, input *req) {
	if h == nil || h.Logger == nil {
		return
	}
	if _, dry := mockDb.(answeredOnly); dry {
		return
	}
	route := noticeRouteKey(input, nil)
	if pairs := h.headerPreferencePairsFor(mockDb); pairs != nil {
		if !pairs.EmitNoticeOnce("giant_cohort_learning_limited:" + route) {
			return
		}
	} else if !h.giantCohortLearnOnce.CompareAndSwap(false, true) {
		return
	}
	h.Logger.Info("http: giant route cohort learning limited",
		zap.String("route", route))
}

func isMockBodySkipped(m *models.Mock, skippedBodies []string) bool {
	if m == nil || m.Name == "" || len(skippedBodies) == 0 {
		return false
	}
	for _, name := range skippedBodies {
		if name == m.Name {
			return true
		}
	}
	return false
}

func isJSONContainerString(s string) bool {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) < 2 || (trimmed[0] != '{' && trimmed[0] != '[') {
		return false
	}
	return pkg.IsJSON([]byte(trimmed))
}

func isLongAppMadeIDForOverlap(tok string) bool {
	return dynamicval.IsUUID(tok) || dynamicval.IsUUIDNoDash(tok) ||
		dynamicval.IsObjectID(tok) || dynamicval.IsULID(tok) ||
		dynamicval.IsKSUID(tok) || dynamicval.IsSnowflake(tok)
}

func isAllASCIIHex(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}

func isPlainAlphaWordPart(s string) bool {
	if len(s) < 2 {
		return false
	}
	for _, r := range s {
		if !unicode.IsLetter(r) {
			return false
		}
	}
	if len(s) >= 8 && isAllASCIIHex(s) {
		return false
	}
	return true
}

// splitJoinedWordParts splits '_'- or '-'-joined multi-word identifiers such as
// "invoice_alice_morning_4711" or "orders-alice" into component words while
// keeping UUIDs, ULIDs, ObjectIDs, KSUIDs, snowflakes, dates/timestamps, and
// single-prefix IDs like "ord-12345" or "req_9f8e7d6c5b4a" whole.
func splitJoinedWordParts(tok string) ([]string, bool) {
	if !strings.ContainsAny(tok, "_-") {
		return nil, false
	}
	if isLongAppMadeIDForOverlap(tok) || isTimestampLikeString(tok) {
		return nil, false
	}
	rawParts := strings.FieldsFunc(tok, func(r rune) bool { return r == '_' || r == '-' })
	if len(rawParts) < 2 {
		return nil, false
	}
	parts := make([]string, 0, len(rawParts))
	alphaWords := 0
	for _, p := range rawParts {
		w := strings.TrimFunc(strings.ToLower(p), func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r)
		})
		if w == "" {
			continue
		}
		parts = append(parts, w)
		if isPlainAlphaWordPart(w) {
			alphaWords++
		}
	}
	if alphaWords < 2 {
		return nil, false
	}
	return parts, true
}

func hasSplittableJoinedWords(s string) bool {
	for _, f := range strings.Fields(s) {
		trimmed := strings.TrimFunc(f, func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r)
		})
		if _, ok := splitJoinedWordParts(trimmed); ok {
			return true
		}
	}
	return false
}

func hasOverlapTextValue(s string) bool {
	return isLearnProseFreeText(s) ||
		strings.ContainsAny(s, " \t\r\n") ||
		isJSONContainerString(s) ||
		hasSplittableJoinedWords(s)
}

func normalizedProseWords(s string) []string {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return nil
	}
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		raw := strings.TrimFunc(f, func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r)
		})
		if raw == "" {
			continue
		}
		if parts, ok := splitJoinedWordParts(raw); ok {
			out = append(out, parts...)
			continue
		}
		out = append(out, strings.ToLower(raw))
	}
	return out
}

func wordOverlapScore(rec, live string) int {
	recWords := normalizedProseWords(rec)
	liveWords := normalizedProseWords(live)
	if len(recWords) == 0 || len(liveWords) == 0 {
		return 0
	}
	counts := make(map[string]int, len(recWords))
	for _, w := range recWords {
		counts[w]++
	}
	overlap := 0
	for _, w := range liveWords {
		if c := counts[w]; c > 0 {
			overlap++
			counts[w] = c - 1
		}
	}
	return overlap
}

func countEqualJSONMembers(rec, live any, depth int) int {
	if depth > maxNoiseDetectDepth {
		return 0
	}
	switch rv := rec.(type) {
	case map[string]any:
		lv, ok := live.(map[string]any)
		if !ok {
			return 0
		}
		score := 0
		for k, rChild := range rv {
			if lChild, exists := lv[k]; exists {
				score += countEqualJSONMembers(rChild, lChild, depth+1)
			}
		}
		return score
	case []any:
		lv, ok := live.([]any)
		if !ok {
			return 0
		}
		n := len(rv)
		if len(lv) < n {
			n = len(lv)
		}
		score := 0
		for i := 0; i < n; i++ {
			score += countEqualJSONMembers(rv[i], lv[i], depth+1)
		}
		return score
	case string:
		lv, ok := live.(string)
		if !ok {
			return 0
		}
		if rv == lv {
			return 1
		}
		if depth < 8 && isJSONContainerString(rv) && isJSONContainerString(lv) {
			rDoc, okR := decodeJSONDoc([]byte(rv))
			lDoc, okL := decodeJSONDoc([]byte(lv))
			if okR && okL {
				return countEqualJSONMembers(rDoc, lDoc, depth+1)
			}
		}
		return 0
	case json.Number:
		lv, ok := live.(json.Number)
		if !ok {
			return 0
		}
		if rv.String() == lv.String() || sameScalar(rv, lv) {
			return 1
		}
		return 0
	case bool:
		lv, ok := live.(bool)
		if ok && rv == lv {
			return 1
		}
		return 0
	case nil:
		if live == nil {
			return 1
		}
		return 0
	default:
		return 0
	}
}

func textOverlapScore(rec, live string) int {
	if rec == "" || live == "" || rec == live {
		return 0
	}
	if isJSONContainerString(rec) && isJSONContainerString(live) {
		rDoc, okR := decodeJSONDoc([]byte(rec))
		lDoc, okL := decodeJSONDoc([]byte(live))
		if okR && okL {
			return countEqualJSONMembers(rDoc, lDoc, 0)
		}
	}
	return wordOverlapScore(rec, live)
}

func jsonDiffTextOverlap(rec, live any, depth int) int {
	if depth > maxNoiseDetectDepth {
		return 0
	}
	switch rv := rec.(type) {
	case map[string]any:
		lv, ok := live.(map[string]any)
		if !ok {
			return 0
		}
		score := 0
		for k, rChild := range rv {
			if lChild, exists := lv[k]; exists {
				score += jsonDiffTextOverlap(rChild, lChild, depth+1)
			}
		}
		return score
	case []any:
		lv, ok := live.([]any)
		if !ok {
			return 0
		}
		n := len(rv)
		if len(lv) < n {
			n = len(lv)
		}
		score := 0
		for i := 0; i < n; i++ {
			score += jsonDiffTextOverlap(rv[i], lv[i], depth+1)
		}
		return score
	case string:
		lv, ok := live.(string)
		if !ok || rv == lv {
			return 0
		}
		return textOverlapScore(rv, lv)
	default:
		return 0
	}
}

func bodyDiffTextOverlap(input *req, m *models.Mock) int {
	if input == nil || m == nil || m.Spec.HTTPReq == nil {
		return 0
	}
	score := 0
	r := m.Spec.HTTPReq
	recBody := recordedBody(r)
	if len(recBody) > 0 && len(input.body) > 0 && len(recBody) <= maxNoiseDetectBodyBytes && len(input.body) <= maxNoiseDetectBodyBytes {
		switch {
		case pkg.IsJSON(recBody) && pkg.IsJSON(input.body):
			rDoc, okR := decodeJSONDoc(recBody)
			lDoc, okL := decodeJSONDoc(input.body)
			if okR && okL {
				score += jsonDiffTextOverlap(rDoc, lDoc, 0)
			}
		case isFormURLEncoded(r.Header):
			rq, errR := url.ParseQuery(string(recBody))
			lq, errL := url.ParseQuery(string(input.body))
			if errR == nil && errL == nil {
				for k, rvs := range rq {
					lvs := lq[k]
					n := len(rvs)
					if len(lvs) < n {
						n = len(lvs)
					}
					for i := 0; i < n; i++ {
						if rvs[i] != lvs[i] {
							score += textOverlapScore(rvs[i], lvs[i])
						}
					}
				}
			}
		default:
			if string(recBody) != string(input.body) {
				score += textOverlapScore(string(recBody), string(input.body))
			}
		}
	}
	if input.url != nil && input.url.RawQuery != "" {
		_, recQ := recordedStrictURL(m)
		liveQ := input.url.Query()
		for k, rvs := range recQ {
			lvs := liveQ[k]
			n := len(rvs)
			if len(lvs) < n {
				n = len(lvs)
			}
			for i := 0; i < n; i++ {
				if rvs[i] != lvs[i] {
					score += textOverlapScore(rvs[i], lvs[i])
				}
			}
		}
	}
	return score
}

func hasBodyNoiseMarksInFits(fits []*models.Mock, n strictNoise) bool {
	if !n.body.Empty() || len(n.url) > 0 {
		return true
	}
	for _, m := range fits {
		if m != nil && (len(m.Spec.ReqBodyNoise) > 0 || httpMockHasRequestNoise(m)) {
			return true
		}
	}
	return false
}

// preferHigherTextOverlapInTopTier narrows ONLY the leading ties in fits that
// share fits[0]'s exact winning (ownership, destination, login-header,
// login-class, header-rank) tier by counting equal JSON members or equal words
// across differing text fields, preserving any lower-ranked tail intact.
// Outside an open test, closest-text choice never runs (unused first in
// recorded order, used last).
func preferHigherTextOverlapInTopTier(ctx context.Context, mockDb integrations.MockMemDb, input *req, live destination, fits []*models.Mock, own func(*models.Mock) bool, n strictNoise) []*models.Mock {
	if len(fits) <= 1 || input == nil || isOutsideOpenTestForNoiseLearn(ctx, mockDb) {
		return fits
	}
	topRef := fits[0]
	topDest := recordedDestination(topRef)
	topOwn := own != nil && own(topRef)
	topCls, _, _ := classifyLoginForMock(input, topRef, n)
	liveH := buildLiveHeaderLower(input.header)
	topRank := headerRankCandidateFor(live, liveH, topRef, topOwn, n)

	var topTier []*models.Mock
	var tail []*models.Mock
	for _, m := range fits {
		if m == topRef {
			topTier = append(topTier, m)
			continue
		}
		mOwn := own != nil && own(m)
		if mOwn == topOwn && sameDestination(recordedDestination(m), topDest) && sameLoginHeaderValues(m, topRef, n) {
			mCls, _, _ := classifyLoginForMock(input, m, n)
			if mCls == topCls {
				mRank := headerRankCandidateFor(live, liveH, m, mOwn, n)
				if mRank.HostChanged == topRank.HostChanged &&
					mRank.ChangedValueCount == topRank.ChangedValueCount &&
					len(mRank.LoginDiffs) == len(topRank.LoginDiffs) &&
					len(mRank.LoginExact) == len(topRank.LoginExact) {
					topTier = append(topTier, m)
					continue
				}
			}
		}
		tail = append(tail, m)
	}
	if len(topTier) <= 1 {
		return fits
	}
	var bestTop []*models.Mock
	if input.url != nil && input.url.RawQuery != "" {
		bestTop = preferFewestRawQueryDiffsAndOverlap(input, topTier)
	} else {
		bestTop = preferHigherTextOverlapMocks(input, topTier)
	}
	if len(bestTop) == len(topTier) {
		return fits
	}
	if len(tail) == 0 {
		return bestTop
	}
	out := make([]*models.Mock, 0, len(bestTop)+len(tail))
	out = append(out, bestTop...)
	out = append(out, tail...)
	return out
}

func preferHigherTextOverlapMocks(input *req, fits []*models.Mock) []*models.Mock {
	if len(fits) <= 1 || input == nil {
		return fits
	}
	scores := make([]int, len(fits))
	maxScore := 0
	for i, m := range fits {
		s := bodyDiffTextOverlap(input, m)
		scores[i] = s
		if s > maxScore {
			maxScore = s
		}
	}
	if maxScore <= 0 {
		return fits
	}
	best := make([]*models.Mock, 0, len(fits))
	for i, m := range fits {
		if scores[i] == maxScore {
			best = append(best, m)
		}
	}
	if len(best) == 0 {
		return fits
	}
	return best
}

type changedScalarPair struct {
	rec  any
	live any
}

// isOutsideOpenTestForNoiseLearn reports whether the current call is outside
// any open test, honoring both outsideTestPinned(ctx) (default mode) and the
// exact SequenceView (sv.Test == "", even under KEPLOY_PROVEN=1).
func isOutsideOpenTestForNoiseLearn(ctx context.Context, mockDb integrations.MockMemDb) bool {
	if outsideCall, _ := outsideTestPinned(ctx); outsideCall {
		return true
	}
	if sv, exact := integrations.SequenceViewOf(mockDb); exact && sv.Test == "" {
		return true
	}
	return false
}

func isBlockedAuthOrIdentityHeader(lowerName string) bool {
	if models.IsRequestLoginHeader(lowerName) {
		return true
	}
	switch lowerName {
	case "authorization", "proxy-authorization", "cookie",
		"x-api-key", "x-auth-token",
		"x-forwarded-user", "x-remote-user", "x-auth-user", "x-amz-credential",
		"x-user-id", "x-tenant-id", "x-account-id", "x-org-id", "x-client-id":
		return true
	}
	return false
}

// hasHeaderFallbackDiff reports whether serving picked relied on any host,
// login-header, blocked auth/identity header, or non-meaning header fallback
// (ignoring host/content-length/keploy*/meaning/non-ranking headers).
func hasHeaderFallbackDiff(input *req, live destination, m *models.Mock, n strictNoise) bool {
	if input == nil || m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	if hasBlockedAuthOrIdentityHeaderDiff(input, m, n) || !sameDestination(live, recordedDestination(m)) {
		return true
	}
	c := headerRankCandidateFor(live, buildLiveHeaderLower(input.header), m, true, n)
	return c.HostChanged || c.ChangedValueCount > 0 || len(c.LoginDiffs) > 0
}

// hasBlockedAuthOrIdentityHeaderDiffRaw compares blocked auth/identity headers
// directly between a live http.Header and a recorded mock (used by query mark
// hints when no strictNoise struct is in scope).
func hasBlockedAuthOrIdentityHeaderDiffRaw(liveHdr map[string][]string, m *models.Mock) bool {
	if m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	recKeys := make([]string, 0, len(m.Spec.HTTPReq.Header))
	for hk := range m.Spec.HTTPReq.Header {
		recKeys = append(recKeys, hk)
	}
	sort.Strings(recKeys)
	recAuth := make(map[string]string)
	for _, hk := range recKeys {
		lk := strings.ToLower(strings.TrimSpace(hk))
		if !isBlockedAuthOrIdentityHeader(lk) {
			continue
		}
		if _, seen := recAuth[lk]; !seen {
			recAuth[lk] = m.Spec.HTTPReq.Header[hk]
		}
	}
	liveAuth := make(map[string][]string)
	for hk, vs := range liveHdr {
		lk := strings.ToLower(strings.TrimSpace(hk))
		if !isBlockedAuthOrIdentityHeader(lk) {
			continue
		}
		liveAuth[lk] = append(liveAuth[lk], vs...)
	}
	checked := make(map[string]struct{}, len(recAuth)+len(liveAuth))
	for lk := range recAuth {
		checked[lk] = struct{}{}
	}
	for lk := range liveAuth {
		checked[lk] = struct{}{}
	}
	for lk := range checked {
		rv, inRec := recAuth[lk]
		lvs, inLive := liveAuth[lk]
		if inRec != inLive {
			return true
		}
		if !sameHeaderValue(lk, rv, lvs) {
			return true
		}
	}
	return false
}

// hasBlockedAuthOrIdentityHeaderDiff reports whether any WHO/auth/login header
// differs (changed value or one-sided presence) between recorded mock m and
// live input, unless explicitly covered by user header noise.
func hasBlockedAuthOrIdentityHeaderDiff(input *req, m *models.Mock, n strictNoise) bool {
	if input == nil || m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	if len(loginHeaderDiffsFor(input, m, n)) > 0 {
		return true
	}
	recKeys := make([]string, 0, len(m.Spec.HTTPReq.Header))
	for hk := range m.Spec.HTTPReq.Header {
		recKeys = append(recKeys, hk)
	}
	sort.Strings(recKeys)
	recAuth := make(map[string]string)
	for _, hk := range recKeys {
		lk := strings.ToLower(strings.TrimSpace(hk))
		if !isBlockedAuthOrIdentityHeader(lk) {
			continue
		}
		if _, seen := recAuth[lk]; !seen {
			recAuth[lk] = m.Spec.HTTPReq.Header[hk]
		}
	}
	liveAuth := make(map[string][]string)
	for hk, vs := range input.header {
		lk := strings.ToLower(strings.TrimSpace(hk))
		if !isBlockedAuthOrIdentityHeader(lk) {
			continue
		}
		liveAuth[lk] = append(liveAuth[lk], vs...)
	}
	checked := make(map[string]struct{}, len(recAuth)+len(liveAuth))
	for lk := range recAuth {
		checked[lk] = struct{}{}
	}
	for lk := range liveAuth {
		checked[lk] = struct{}{}
	}
	for lk := range checked {
		rv, inRec := recAuth[lk]
		lvs, inLive := liveAuth[lk]
		if n.header[lk] {
			continue
		}
		if inRec != inLive {
			return true
		}
		if !sameHeaderValue(lk, rv, lvs) {
			return true
		}
	}
	return false
}

func strictNoiseDetectValueMatchesMock(ctx context.Context, input *req, live destination, m *models.Mock, n strictNoise, baseOpts dynamicval.Options, inboundIdx *dynamicval.KnownSet, inboundTruncVeto *bool) (map[string][]string, map[string][]changedScalarPair, bool) {
	r := m.Spec.HTTPReq
	if r == nil {
		return nil, nil, false
	}
	if hasBlockedAuthOrIdentityHeaderDiff(input, m, n) {
		return nil, nil, false
	}
	if len(strictHeadDiff(ctx, input, live, m, n)) > 0 {
		return nil, nil, false
	}
	k := newStrictKnown(m, n, nil)
	k.envCtx = ctx
	if len(k.clockDiffs(ctx, input, m)) > 0 {
		return nil, nil, false
	}
	recBody := recordedBody(r)
	if len(recBody) == 0 || len(recBody) > maxNoiseDetectBodyBytes {
		return nil, nil, false
	}
	detected, comparable := n.noiseEngine.Detect(m, input.body, n.userBodyNoiseRaw)
	if !comparable || len(detected) == 0 {
		return nil, nil, false
	}
	clockLegacy := make(map[string]struct{}, len(k.clocks))
	for cp := range k.clocks {
		clockLegacy[cp] = struct{}{}
		clockLegacy[collapseClockArrayIndices(cp)] = struct{}{}
	}
	for kPath := range mocknoise.StripBodyPrefix(detected) {
		if pats, ok := n.body.Patterns(kPath); ok && len(pats) > 0 {
			return nil, nil, false
		}
		if k.noiseBarred("body." + kPath) {
			return nil, nil, false
		}
		if _, isClock := clockLegacy["body."+kPath]; isClock {
			delete(detected, "body."+kPath)
			delete(detected, kPath)
		}
	}
	if len(detected) == 0 {
		return nil, nil, false
	}

	known := n.noiseEngine.KnownNoise(m, n.userBodyNoiseRaw)
	var valIsNoise func(string) bool
	if nc := util.NewNoiseChecker(m.Noise); nc != nil {
		valIsNoise = nc.IsNoisy
	}
	changedVals := make(map[string][]changedScalarPair, len(detected))
	switch {
	case pkg.IsJSON(recBody) && pkg.IsJSON(input.body):
		if !verifyJSONValueOnly(recBody, input.body, known, detected, k, valIsNoise, baseOpts, inboundIdx, inboundTruncVeto, changedVals) {
			return nil, nil, false
		}
	case isFormURLEncoded(r.Header):
		if !verifyFormValueOnly(string(recBody), string(input.body), known, detected, k, valIsNoise, baseOpts, inboundIdx, inboundTruncVeto, changedVals) {
			return nil, nil, false
		}
	default:
		return nil, nil, false
	}
	if len(changedVals) == 0 {
		return nil, nil, false
	}

	// Re-verify with strictKnown by attaching detected paths ONLY to a shallow
	// copy's Spec.ReqBodyNoise so user regex patterns, clocks, and redactions
	// remain authoritative.
	mMerged := *m
	mMerged.Spec.ReqBodyNoise = mergeReqBodyNoise(m.Spec.ReqBodyNoise, detected)
	nVerify := n
	nVerify.unmaskMarks = false
	kMerged := newStrictKnown(&mMerged, nVerify, nil)
	kMerged.envCtx = ctx
	if len(kMerged.bodyDiffs(r, input)) > 0 {
		return nil, nil, false
	}
	return detected, changedVals, true
}

func isNoiseLearnBlockedKey(path string) bool {
	if path == "" {
		return false
	}
	for _, seg := range strings.Split(path, ".") {
		if idx := strings.IndexByte(seg, '['); idx >= 0 {
			seg = seg[:idx]
		}
		seg = strings.ToLower(strings.TrimSpace(seg))
		if seg == "" {
			continue
		}
		if mismatch.IsSensitiveKey(seg) {
			return true
		}
		seg = strings.ReplaceAll(seg, "-", "_")
		switch seg {
		case "user", "userid", "user_id", "username", "user_name",
			"account", "accountid", "account_id", "account_ref",
			"customer", "customerid", "customer_id",
			"tenant", "tenantid", "tenant_id",
			"org", "orgid", "org_id", "organization", "organization_id",
			"owner", "owner_id", "email", "e_mail",
			"phone", "phone_number", "phonenumber", "ssn",
			"role", "roles", "scope", "scopes", "permission", "permissions",
			"principal", "subject", "sub", "actor", "caller", "identity", "login",
			"member", "member_id", "assertion",
			"client", "clientid", "client_id",
			"auth", "credential", "credentials", "session",
			"token", "secret", "password", "passwd", "apikey", "api_key",
			"sig", "signature", "hmac", "x_amz_signature", "x_amz_credential", "x_amz_security_token":
			return true
		}
	}
	return false
}

func looksLikeJWTString(s string) bool {
	if len(s) < 20 || !strings.HasPrefix(s, "eyJ") {
		return false
	}
	return strings.Count(s, ".") == 2
}

func isBlockedLearnScalar(exactPath, rv, lv string, baseOpts dynamicval.Options, inboundIdx *dynamicval.KnownSet, inboundTruncVeto *bool) bool {
	if looksLikeJWTString(rv) || looksLikeJWTString(lv) {
		return true
	}
	if mismatch.LooksLikeSecretValue(rv) || mismatch.LooksLikeSecretValue(lv) {
		return true
	}
	if baseOpts.IsKnownValue != nil && (baseOpts.IsKnownValue(rv) || baseOpts.IsKnownValue(lv)) {
		return true
	}
	if baseOpts.IsInboundFieldValue != nil && (baseOpts.IsInboundFieldValue(exactPath, rv) || baseOpts.IsInboundFieldValue(exactPath, lv)) {
		return true
	}
	if inboundIdx != nil && (inboundIdx.HasAnyInboundFieldValue(rv) || inboundIdx.HasAnyInboundFieldValue(lv)) {
		if inboundTruncVeto != nil && inboundIdx.InboundAnyTruncated() {
			*inboundTruncVeto = true
		}
		return true
	}
	return false
}

func verifyJSONValueOnly(recBody, liveBody []byte, known, detected map[string][]string, k strictKnown, valIsNoise func(string) bool, baseOpts dynamicval.Options, inboundIdx *dynamicval.KnownSet, inboundTruncVeto *bool, changedVals map[string][]changedScalarPair) bool {
	recVal, ok := decodeJSONDoc(recBody)
	if !ok {
		return false
	}
	liveVal, ok := decodeJSONDoc(liveBody)
	if !ok {
		return false
	}
	return walkJSONValueOnly("", "", recVal, liveVal, known, detected, k, valIsNoise, baseOpts, inboundIdx, inboundTruncVeto, 0, changedVals)
}

func nestedJSONFieldPath(outerExact, innerPath string) string {
	if strings.HasPrefix(innerPath, "[") {
		return outerExact + "\x00json" + innerPath
	}
	return outerExact + "\x00json." + innerPath
}

func walkNestedJSONValueOnly(outerExact, innerPath string, rec, live any, baseOpts dynamicval.Options, inboundIdx *dynamicval.KnownSet, inboundTruncVeto *bool, depth, nestedDepth int, changedVals map[string][]changedScalarPair) bool {
	if depth > maxNoiseDetectDepth || nestedDepth > 4 {
		return false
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
			childPath := key
			if innerPath != "" {
				childPath = innerPath + "." + key
			}
			if !walkNestedJSONValueOnly(outerExact, childPath, rChild, lChild, baseOpts, inboundIdx, inboundTruncVeto, depth+1, nestedDepth, changedVals) {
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
			elemPath := innerPath + "[" + strconv.Itoa(i) + "]"
			if !walkNestedJSONValueOnly(outerExact, elemPath, rv[i], lv[i], baseOpts, inboundIdx, inboundTruncVeto, depth+1, nestedDepth, changedVals) {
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
		if isNoiseLearnBlockedKey(innerPath) {
			return false
		}
		recJSON := isJSONContainerString(rv)
		liveJSON := isJSONContainerString(lv)
		if recJSON || liveJSON {
			if !recJSON || !liveJSON || nestedDepth >= 4 {
				return false
			}
			rDoc, okR := decodeJSONDoc([]byte(rv))
			lDoc, okL := decodeJSONDoc([]byte(lv))
			if !okR || !okL {
				return false
			}
			nestedOuter := nestedJSONFieldPath(outerExact, innerPath)
			if !walkNestedJSONValueOnly(nestedOuter, "", rDoc, lDoc, baseOpts, inboundIdx, inboundTruncVeto, depth+1, nestedDepth+1, changedVals) {
				return false
			}
			changedVals[nestedOuter] = append(changedVals[nestedOuter], changedScalarPair{rec: rv, live: lv})
			return true
		}
		if isBlockedLearnScalar(innerPath, rv, lv, baseOpts, inboundIdx, inboundTruncVeto) {
			return false
		}
		fp := nestedJSONFieldPath(outerExact, innerPath)
		changedVals[fp] = append(changedVals[fp], changedScalarPair{rec: rv, live: lv})
		return true
	case json.Number:
		lv, ok := live.(json.Number)
		if !ok {
			return false
		}
		if rv.String() == lv.String() || sameScalar(rv, lv) {
			return true
		}
		if isNoiseLearnBlockedKey(innerPath) {
			return false
		}
		if isBlockedLearnScalar(innerPath, rv.String(), lv.String(), baseOpts, inboundIdx, inboundTruncVeto) {
			return false
		}
		fp := nestedJSONFieldPath(outerExact, innerPath)
		changedVals[fp] = append(changedVals[fp], changedScalarPair{rec: rv, live: lv})
		return true
	case bool:
		lv, ok := live.(bool)
		return ok && rv == lv
	case nil:
		return live == nil
	default:
		return false
	}
}

func walkJSONValueOnly(exactPath, legacyPath string, rec, live any, known, detected map[string][]string, k strictKnown, valIsNoise func(string) bool, baseOpts dynamicval.Options, inboundIdx *dynamicval.KnownSet, inboundTruncVeto *bool, depth int, changedVals map[string][]changedScalarPair) bool {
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
			if !walkJSONValueOnly(childExact, childLegacy, rChild, lChild, known, detected, k, valIsNoise, baseOpts, inboundIdx, inboundTruncVeto, depth+1, changedVals) {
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
			if !walkJSONValueOnly(elemExact, elemLegacy, rv[i], lv[i], known, detected, k, valIsNoise, baseOpts, inboundIdx, inboundTruncVeto, depth+1, changedVals) {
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
		if !isPathDetected(legacyPath, detected) || isNoiseLearnBlockedKey(exactPath) {
			return false
		}
		recJSON := isJSONContainerString(rv)
		liveJSON := isJSONContainerString(lv)
		if recJSON || liveJSON {
			if !recJSON || !liveJSON {
				return false
			}
			rDoc, okR := decodeJSONDoc([]byte(rv))
			lDoc, okL := decodeJSONDoc([]byte(lv))
			if !okR || !okL {
				return false
			}
			if !walkNestedJSONValueOnly(exactPath, "", rDoc, lDoc, baseOpts, inboundIdx, inboundTruncVeto, depth+1, 1, changedVals) {
				return false
			}
			changedVals[exactPath] = append(changedVals[exactPath], changedScalarPair{rec: rv, live: lv})
			return true
		}
		if isBlockedLearnScalar(exactPath, rv, lv, baseOpts, inboundIdx, inboundTruncVeto) {
			return false
		}
		changedVals[exactPath] = append(changedVals[exactPath], changedScalarPair{rec: rv, live: lv})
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
		if !isPathDetected(legacyPath, detected) || isNoiseLearnBlockedKey(exactPath) {
			return false
		}
		if isBlockedLearnScalar(exactPath, rv.String(), lv.String(), baseOpts, inboundIdx, inboundTruncVeto) {
			return false
		}
		changedVals[exactPath] = append(changedVals[exactPath], changedScalarPair{rec: rv, live: lv})
		return true
	case bool:
		lv, ok := live.(bool)
		return ok && rv == lv
	case nil:
		return live == nil
	default:
		return false
	}
}

func isFormBoolLiteral(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "true", "false":
		return true
	}
	return false
}

func verifyFormValueOnly(recRaw, liveRaw string, known, detected map[string][]string, k strictKnown, valIsNoise func(string) bool, baseOpts dynamicval.Options, inboundIdx *dynamicval.KnownSet, inboundTruncVeto *bool, changedVals map[string][]changedScalarPair) bool {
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
			if isFormBoolLiteral(rVals[i]) || isFormBoolLiteral(lVals[i]) {
				return false
			}
			if !isPathDetected(key, detected) || isNoiseLearnBlockedKey(key) {
				return false
			}
			recJSON := isJSONContainerString(rVals[i])
			liveJSON := isJSONContainerString(lVals[i])
			if recJSON || liveJSON {
				if !recJSON || !liveJSON {
					return false
				}
				rDoc, okR := decodeJSONDoc([]byte(rVals[i]))
				lDoc, okL := decodeJSONDoc([]byte(lVals[i]))
				if !okR || !okL {
					return false
				}
				if !walkNestedJSONValueOnly(key, "", rDoc, lDoc, baseOpts, inboundIdx, inboundTruncVeto, 1, 1, changedVals) {
					return false
				}
				changedVals[key] = append(changedVals[key], changedScalarPair{rec: rVals[i], live: lVals[i]})
				continue
			}
			if isBlockedLearnScalar(key, rVals[i], lVals[i], baseOpts, inboundIdx, inboundTruncVeto) {
				return false
			}
			changedVals[key] = append(changedVals[key], changedScalarPair{rec: rVals[i], live: lVals[i]})
		}
	}
	return len(changedVals) > 0
}

// collectSameRouteRecordedHTTPMocks enumerates all recorded HTTP mocks on the
// same method+path. Calls RangeRecordedSet(models.HTTP) FIRST so non-HTTP
// protocols are never loaded from disk, falling back to RangeAllRecordedSet
// only when the store has no per-kind index. Fails closed (complete=false) on
// incomplete scans, load errors, or context cancellation.
func collectSameRouteRecordedHTTPMocks(ctx context.Context, input *req, live destination, pool []*models.Mock, mockDb integrations.MockMemDb, n strictNoise) (out []*models.Mock, complete bool, err error) {
	if input == nil || input.url == nil {
		return nil, false, nil
	}
	maskedLivePath := maskedExactPath(input.url.Path, n.url)
	hasLiveDest := live.host != "" || live.container
	seen := make(map[string]struct{}, len(pool))
	add := func(m *models.Mock) {
		if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
			return
		}
		if string(m.Spec.HTTPReq.Method) != input.method {
			return
		}
		if hasLiveDest && !sameDestination(live, recordedDestination(m)) {
			return
		}
		mp, _ := recordedStrictURL(m)
		if maskedExactPath(mp, n.url) != maskedLivePath {
			return
		}
		key := m.Name
		if key != "" {
			if _, dup := seen[key]; dup {
				return
			}
			seen[key] = struct{}{}
		}
		out = append(out, m)
	}
	for _, m := range pool {
		add(m)
	}
	if mockDb == nil {
		return nil, false, nil
	}
	loadFailed := false
	visit := func(name string, load func() (*models.Mock, error)) bool {
		if ctx.Err() != nil {
			return false
		}
		if name != "" {
			if _, dup := seen[name]; dup {
				return true
			}
		}
		m, lerr := load()
		recordHTTPLearnRouteLoad()
		if lerr != nil {
			loadFailed = true
			return false
		}
		if m != nil {
			add(m)
		}
		return true
	}
	var whole bool
	var rerr error
	if c, ok := mockDb.(integrations.BeforeFirstTestChecker); ok && c.BeforeFirstTest() {
		whole, rerr = integrations.RangeAllRecordedSetRequestsOnly(mockDb, visit)
	} else {
		whole, rerr = integrations.RangeRecordedSetRequestsOnly(mockDb, models.HTTP, visit)
	}
	if ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	if rerr != nil || loadFailed {
		return nil, false, rerr
	}
	if whole {
		return out, true, nil
	}
	whole, rerr = integrations.RangeAllRecordedSet(mockDb, visit)
	if ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	if rerr != nil || loadFailed || !whole {
		return nil, false, rerr
	}
	return out, true, nil
}

const maxRouteExactBodyPostingLen = 32

type routeFieldOwner struct {
	onlyMockHash uint64
	multiple     bool
}

type pauseDestKey struct {
	pause int
	dest  string
}

type sameRouteFieldIndex struct {
	// path -> FNV-1a hash of normalized scalar key -> owner(s).
	values map[string]map[uint64]routeFieldOwner
	// routeMocks holds the complete same-route mock slice so pause/open-test
	// callers reuse the singleflight-cached snapshot instead of re-scanning the
	// store per call.
	routeMocks []*models.Mock
	// byPause buckets routeMocks by recorded pause index so present-pause
	// overflow narrowing finds in-pause mocks in O(1) even when earlier pauses
	// have >64 recordings.
	byPause map[int][]*models.Mock
	// byPauseDest buckets routeMocks by (recorded pause index, canonical dest)
	// so sibling checks and present-pause lookup never let >64 recordings on
	// host A crowd out or fail-closed host B in the same pause.
	byPauseDest map[pauseDestKey][]*models.Mock
	// byExactBody maps FNV-1a of trimmed recorded body to matching mocks for
	// O(1) exact-body lookup across 30k-recording routes.
	byExactBody map[uint64][]*models.Mock
	// byFieldVal maps (normPath, valHash) -> up to maxRouteFieldPostingLen
	// mocks (larger buckets mark byFieldValOverflow so callers pick the rarest
	// leaf for O(1) single-field-drift narrowing).
	byFieldVal         map[string]map[uint64][]*models.Mock
	byFieldValOverflow map[string]map[uint64]bool
	// firstConcurrent preserves a representative concurrent recording on this
	// route so narrow candidate subsets never hide concurrent veto state.
	firstConcurrent *models.Mock
	// skippedOversized counts recordings skipped because their body exceeded
	// maxNoiseDetectBodyBytes or could not be decoded as JSON/form.
	skippedOversized int
}

type sameRouteFieldIndexCache struct {
	mu       sync.Mutex
	store    integrations.MockMemDb
	setGen   uint64
	epoch    uint64
	entries  map[string]*sameRouteFieldIndex
	building map[string]chan struct{}
}

func (c *sameRouteFieldIndexCache) get(store integrations.MockMemDb, setGen, epoch uint64, routeKey string) (*sameRouteFieldIndex, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.store != store || c.setGen != setGen || c.epoch != epoch || c.entries == nil {
		return nil, false
	}
	idx, ok := c.entries[routeKey]
	return idx, ok
}

func (c *sameRouteFieldIndexCache) getOrClaimBuild(store integrations.MockMemDb, setGen, epoch uint64, routeKey string) (idx *sameRouteFieldIndex, waitCh chan struct{}, ownBuild chan struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.store != store || c.setGen != setGen || c.epoch != epoch {
		// Reset cache epoch on generation/store change.
		if c.store == store && (setGen < c.setGen || (setGen == c.setGen && epoch < c.epoch)) {
			// Stale caller generation: do not clobber newer cache, just build uncached.
			return nil, nil, nil
		}
		c.store = store
		c.setGen = setGen
		c.epoch = epoch
		c.entries = make(map[string]*sameRouteFieldIndex, 8)
		c.building = make(map[string]chan struct{}, 4)
	}
	if c.entries != nil {
		if cached, ok := c.entries[routeKey]; ok && cached != nil {
			return cached, nil, nil
		}
	}
	if c.building != nil {
		if ch, inflight := c.building[routeKey]; inflight && ch != nil {
			return nil, ch, nil
		}
	}
	if c.building == nil {
		c.building = make(map[string]chan struct{}, 4)
	}
	ch := make(chan struct{})
	c.building[routeKey] = ch
	return nil, nil, ch
}

func (c *sameRouteFieldIndexCache) finishBuild(store integrations.MockMemDb, setGen, epoch uint64, routeKey string, ownBuild chan struct{}, idx *sameRouteFieldIndex) {
	c.mu.Lock()
	if idx != nil && c.store == store && c.setGen == setGen && c.epoch == epoch {
		if c.entries == nil {
			c.entries = make(map[string]*sameRouteFieldIndex, 8)
		}
		if len(c.entries) >= maxRouteFieldCacheSize {
			for k := range c.entries {
				delete(c.entries, k)
				break
			}
		}
		c.entries[routeKey] = idx
	}
	if ownBuild != nil && c.building != nil && c.building[routeKey] == ownBuild {
		delete(c.building, routeKey)
	}
	c.mu.Unlock()
	if ownBuild != nil {
		close(ownBuild)
	}
}

func hashBodyTrimmed(body []byte) uint64 {
	h := fnv.New64a()
	_, _ = h.Write(bytes.TrimSpace(body))
	return h.Sum64()
}

func hashRouteKey(s string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return h.Sum64()
}

func normRouteScalarKey(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return "s:" + x, true
	case json.Number:
		s := strings.TrimSpace(x.String())
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return "n:" + strconv.FormatFloat(f, 'g', -1, 64), true
		}
		return "n:" + s, true
	default:
		return "", false
	}
}

func normRouteOwnerScalarKey(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		t := strings.ToLower(strings.TrimSpace(x))
		if t == "" {
			return "", false
		}
		if compact := strings.ReplaceAll(t, "-", ""); len(compact) == 32 && isHexLower32(compact) {
			return "u:" + compact, true
		}
		return "s:" + t, true
	case json.Number:
		return normRouteScalarKey(x)
	default:
		return "", false
	}
}

func isHexLower32(s string) bool {
	if len(s) != 32 {
		return false
	}
	for i := 0; i < 32; i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func (idx *sameRouteFieldIndex) recordOwnerOnly(path, valKey string, mockHash uint64, hasMockName bool) {
	if idx.values == nil {
		idx.values = make(map[string]map[uint64]routeFieldOwner)
	}
	byVal := idx.values[path]
	if byVal == nil {
		byVal = make(map[uint64]routeFieldOwner)
		idx.values[path] = byVal
	}
	vh := hashRouteKey(valKey)
	cur, exists := byVal[vh]
	if !exists {
		byVal[vh] = routeFieldOwner{onlyMockHash: mockHash, multiple: !hasMockName}
	} else if !cur.multiple && (!hasMockName || cur.onlyMockHash != mockHash) {
		cur.multiple = true
		byVal[vh] = cur
	}
}

func (idx *sameRouteFieldIndex) record(path, valKey string, mockHash uint64, hasMockName bool, ownerMock *models.Mock) {
	if idx.values == nil {
		idx.values = make(map[string]map[uint64]routeFieldOwner)
	}
	byVal := idx.values[path]
	if byVal == nil {
		byVal = make(map[uint64]routeFieldOwner)
		idx.values[path] = byVal
	}
	vh := hashRouteKey(valKey)
	cur, exists := byVal[vh]
	if !exists {
		byVal[vh] = routeFieldOwner{onlyMockHash: mockHash, multiple: !hasMockName}
	} else if !cur.multiple && (!hasMockName || cur.onlyMockHash != mockHash) {
		cur.multiple = true
		byVal[vh] = cur
	}
	if ownerMock == nil {
		return
	}
	if idx.byFieldValOverflow != nil && idx.byFieldValOverflow[path][vh] {
		return
	}
	if idx.byFieldVal == nil {
		idx.byFieldVal = make(map[string]map[uint64][]*models.Mock, 4)
	}
	pv := idx.byFieldVal[path]
	if pv == nil {
		pv = make(map[uint64][]*models.Mock, 8)
		idx.byFieldVal[path] = pv
	}
	list := pv[vh]
	for _, existing := range list {
		if existing == ownerMock {
			return
		}
	}
	if len(list) >= maxRouteFieldPostingLen {
		delete(pv, vh)
		if idx.byFieldValOverflow == nil {
			idx.byFieldValOverflow = make(map[string]map[uint64]bool, 4)
		}
		ov := idx.byFieldValOverflow[path]
		if ov == nil {
			ov = make(map[uint64]bool, 4)
			idx.byFieldValOverflow[path] = ov
		}
		ov[vh] = true
		return
	}
	pv[vh] = append(list, ownerMock)
}

func indexJSONLeaves(exactPath string, v any, mockHash uint64, hasMockName bool, ownerMock *models.Mock, depth, nestedDepth int, idx *sameRouteFieldIndex) {
	if depth > maxNoiseDetectDepth {
		return
	}
	switch x := v.(type) {
	case map[string]any:
		for k, child := range x {
			childPath := k
			if exactPath != "" {
				childPath = exactPath + "." + k
			}
			indexJSONLeaves(childPath, child, mockHash, hasMockName, ownerMock, depth+1, nestedDepth, idx)
		}
	case []any:
		for i, child := range x {
			indexJSONLeaves(exactPath+"["+strconv.Itoa(i)+"]", child, mockHash, hasMockName, ownerMock, depth+1, nestedDepth, idx)
		}
	case string:
		normPath := collapseClockArrayIndices(exactPath)
		if key, ok := normRouteScalarKey(x); ok {
			idx.record(normPath, key, mockHash, hasMockName, ownerMock)
		}
		if ownerKey, ok := normRouteOwnerScalarKey(x); ok {
			idx.recordOwnerOnly(normPath, ownerKey, mockHash, hasMockName)
		}
		if nestedDepth < 4 && isJSONContainerString(x) {
			if doc, ok := decodeJSONDoc([]byte(x)); ok {
				recordHTTPLearnJSONDecode()
				indexJSONLeaves(exactPath+"\x00json", doc, mockHash, hasMockName, ownerMock, depth+1, nestedDepth+1, idx)
			}
		}
	case json.Number:
		if key, ok := normRouteScalarKey(x); ok {
			idx.record(collapseClockArrayIndices(exactPath), key, mockHash, hasMockName, ownerMock)
		}
	}
}

func buildSameRouteFieldIndex(ctx context.Context, routeMocks []*models.Mock) (*sameRouteFieldIndex, bool, error) {
	return buildSameRouteFieldIndexWithSchedule(ctx, routeMocks, nil, nil)
}

func buildSameRouteFieldIndexWithSchedule(ctx context.Context, routeMocks []*models.Mock, sched *models.WindowSchedule, mockDb integrations.MockMemDb) (*sameRouteFieldIndex, bool, error) {
	idx := &sameRouteFieldIndex{
		routeMocks:  routeMocks,
		byExactBody: make(map[uint64][]*models.Mock, len(routeMocks)),
	}
	if sched != nil {
		idx.byPause = make(map[int][]*models.Mock, 4)
		idx.byPauseDest = make(map[pauseDestKey][]*models.Mock, 4)
	}
	for _, m := range routeMocks {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		if m == nil || m.Spec.HTTPReq == nil {
			continue
		}
		if sched != nil && isHTTPPauseMock(mockDb, sched, m) {
			if pIdx, okP := integrations.RecordingPauseIndex(sched, m); okP {
				idx.byPause[pIdx] = append(idx.byPause[pIdx], m)
				dk := pauseDestKey{pause: pIdx, dest: canonicalHTTPDestKey(recordedDestination(m))}
				idx.byPauseDest[dk] = append(idx.byPauseDest[dk], m)
			}
		}
		if m.TestModeInfo.Concurrent && idx.firstConcurrent == nil {
			idx.firstConcurrent = m
		}
		if m.Spec.HTTPReq.BodyUndecoded && len(m.Spec.HTTPReq.BodyRaw) > maxNoiseDetectBodyBytes {
			idx.skippedOversized++
			continue
		}
		body, decOK := decodedRecordedBodyBounded(m.Spec.HTTPReq, maxNoiseDetectBodyBytes)
		if !decOK {
			idx.skippedOversized++
			continue
		}
		if len(body) == 0 {
			continue
		}
		bh := hashBodyTrimmed(body)
		if len(idx.byExactBody[bh]) < maxRouteExactBodyPostingLen {
			idx.byExactBody[bh] = append(idx.byExactBody[bh], m)
		}
		if len(body) > maxNoiseDetectBodyBytes {
			idx.skippedOversized++
			continue
		}
		hasName := m.Name != ""
		var mockHash uint64
		if hasName {
			mockHash = hashRouteKey(m.Name)
		}
		if pkg.IsJSON(body) {
			doc, ok := decodeJSONDoc(body)
			recordHTTPLearnJSONDecode()
			if !ok {
				idx.skippedOversized++
				continue
			}
			if canon, mErr := json.Marshal(doc); mErr == nil {
				if cbh := hashBodyTrimmed(canon); cbh != bh && len(idx.byExactBody[cbh]) < maxRouteExactBodyPostingLen {
					idx.byExactBody[cbh] = append(idx.byExactBody[cbh], m)
				}
			}
			indexJSONLeaves("", doc, mockHash, hasName, m, 0, 0, idx)
		} else if isFormURLEncoded(m.Spec.HTTPReq.Header) {
			q, err := url.ParseQuery(string(body))
			if err != nil {
				idx.skippedOversized++
				continue
			}
			for k, vs := range q {
				for _, rv := range vs {
					if key, ok := normRouteScalarKey(rv); ok {
						idx.record(k, key, mockHash, hasName, m)
					}
					if ownerKey, ok := normRouteOwnerScalarKey(rv); ok {
						idx.recordOwnerOnly(k, ownerKey, mockHash, hasName)
					}
					if isJSONContainerString(rv) {
						if doc, ok := decodeJSONDoc([]byte(rv)); ok {
							recordHTTPLearnJSONDecode()
							indexJSONLeaves(k+"\x00json", doc, mockHash, hasName, m, 1, 1, idx)
						}
					}
				}
			}
		}
	}
	return idx, true, nil
}

func httpRouteIndexDestKey(live destination) string {
	if live.container {
		if live.key == "" {
			return "w:" + live.host
		}
		return "c:" + live.key + ":" + live.host
	}
	return "h:" + live.host
}

func (h *HTTP) getOrBuildSameRouteFieldIndex(ctx context.Context, input *req, live destination, pool []*models.Mock, mockDb integrations.MockMemDb, n strictNoise) (*sameRouteFieldIndex, bool, error) {
	if input == nil || input.url == nil {
		return nil, false, nil
	}
	routeKey := input.method + "\x00" + httpRouteIndexDestKey(live) + "\x00" + maskedExactPath(input.url.Path, n.url) + "\x00" + urlNoiseKey(n.url)
	store, hasBase := cacheKeyBase(mockDb)
	setGen, hasSetGen := integrations.RecordedSetGenOf(mockDb)
	epoch, _ := integrations.StagingEpochOf(mockDb)
	canCache := h != nil && hasBase && store != nil && hasSetGen && setGen != 0 && integrations.KeptGeneration(setGen)

	var ownBuild chan struct{}
	if canCache {
		for {
			cached, waitCh, buildCh := h.routeFieldIx.getOrClaimBuild(store, setGen, epoch, routeKey)
			if cached != nil {
				return cached, true, nil
			}
			if waitCh != nil {
				select {
				case <-waitCh:
					continue
				case <-ctx.Done():
					return nil, false, ctx.Err()
				}
			}
			ownBuild = buildCh
			break
		}
	}
	var builtIdx *sameRouteFieldIndex
	if ownBuild != nil {
		defer func() {
			afterSetGen, okSet := integrations.RecordedSetGenOf(mockDb)
			afterEpoch, _ := integrations.StagingEpochOf(mockDb)
			if !okSet || afterSetGen != setGen || afterEpoch != epoch {
				builtIdx = nil
			}
			h.routeFieldIx.finishBuild(store, setGen, epoch, routeKey, ownBuild, builtIdx)
		}()
	}

	recordHTTPLearnRouteBuild()
	routeOthers, complete, err := collectSameRouteRecordedHTTPMocks(ctx, input, live, pool, mockDb, n)
	if err != nil || !complete {
		return nil, false, err
	}
	_, sched, _ := integrations.CurrentPauseIndex(mockDb)
	idx, idxComplete, err := buildSameRouteFieldIndexWithSchedule(ctx, routeOthers, sched, mockDb)
	if err != nil || !idxComplete {
		return nil, false, err
	}
	builtIdx = idx
	return idx, true, nil
}

func (idx *sameRouteFieldIndex) hasKnownOtherValue(self *models.Mock, changedVals map[string][]changedScalarPair) bool {
	if idx == nil || len(changedVals) == 0 {
		return false
	}
	hasSelfName := self != nil && self.Name != ""
	var selfHash uint64
	if hasSelfName {
		selfHash = hashRouteKey(self.Name)
	}
	for path, pairs := range changedVals {
		normPath := collapseClockArrayIndices(path)
		byVal := idx.values[normPath]
		if len(byVal) == 0 {
			continue
		}
		for _, pair := range pairs {
			valKey, ok := normRouteScalarKey(pair.live)
			if !ok {
				continue
			}
			if owner, found := byVal[hashRouteKey(valKey)]; found {
				if owner.multiple || !hasSelfName || owner.onlyMockHash != selfHash {
					return true
				}
			}
		}
	}
	return false
}

// isLearnProseFreeText reports whether s is multi-word free-text prose (at
// least two whitespace-separated words), distinguishing free-text notes from
// single-token identifiers such as "ord-12345" or opaque codes.
func isLearnProseFreeText(s string) bool {
	return len(strings.Fields(s)) >= 2
}

// isSameScopeTempSigV4Rotation reports whether both recorded and live requests
// carry a single AWS SigV4 Authorization header using temporary credentials
// (ASIA* access key IDs) for the same region, service, and terminator.
func isSameScopeTempSigV4Rotation(input *req, m *models.Mock) bool {
	if input == nil || m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	recAuthVal := ""
	recFound := false
	for _, hk := range sortedStringKeys(m.Spec.HTTPReq.Header) {
		if strings.EqualFold(strings.TrimSpace(hk), "authorization") {
			recAuthVal = m.Spec.HTTPReq.Header[hk]
			recFound = true
			break
		}
	}
	if !recFound {
		return false
	}
	var liveAuthVals []string
	for hk, vs := range input.header {
		if strings.EqualFold(strings.TrimSpace(hk), "authorization") {
			liveAuthVals = append(liveAuthVals, vs...)
		}
	}
	if len(liveAuthVals) != 1 {
		return false
	}
	recSig, okR := parseSigV4Authorization(recAuthVal)
	liveSig, okL := parseSigV4Authorization(liveAuthVals[0])
	if !okR || !okL {
		return false
	}
	if !strings.HasPrefix(recSig.Scope.KeyID, "ASIA") || !strings.HasPrefix(liveSig.Scope.KeyID, "ASIA") {
		return false
	}
	return recSig.Scope.Region == liveSig.Scope.Region &&
		recSig.Scope.Service == liveSig.Scope.Service &&
		recSig.Scope.Terminator == liveSig.Scope.Terminator
}

// hasDifferentLoginOrIdentityHeaderForServed reports whether live input
// represents a DIFFERENT logged-in user or changed explicit non-Authorization
// identity header compared to recorded mock m. Same-user SigV4 signature
// rotation, temporary ASIA SigV4 credential rotation in the same region and
// service, rotated same-user JWTs, masked/exempt recorded API-key headers, and
// Idempotency-Key changes return false.
func hasDifferentLoginOrIdentityHeaderForServed(input *req, m *models.Mock, n strictNoise) bool {
	if input == nil || m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	if cls, _, _, _ := classifyLoginDetail(input, m, n); cls == loginOtherKnown {
		if !isSameScopeTempSigV4Rotation(input, m) {
			return true
		}
	}
	isStrictIdentityHeader := func(lk string) bool {
		switch lk {
		case "proxy-authorization", "cookie", "x-api-key", "api-key", "x-auth-token",
			"x-forwarded-user", "x-remote-user", "x-auth-user",
			"x-user-id", "x-tenant-id", "x-account-id", "x-org-id", "x-client-id":
			return true
		}
		return false
	}
	recKeys := make([]string, 0, len(m.Spec.HTTPReq.Header))
	for hk := range m.Spec.HTTPReq.Header {
		recKeys = append(recKeys, hk)
	}
	sort.Strings(recKeys)
	recAuth := make(map[string]string)
	for _, hk := range recKeys {
		lk := strings.ToLower(strings.TrimSpace(hk))
		if !isStrictIdentityHeader(lk) {
			continue
		}
		if _, seen := recAuth[lk]; !seen {
			recAuth[lk] = m.Spec.HTTPReq.Header[hk]
		}
	}
	liveAuth := make(map[string][]string)
	for hk, vs := range input.header {
		lk := strings.ToLower(strings.TrimSpace(hk))
		if !isStrictIdentityHeader(lk) {
			continue
		}
		liveAuth[lk] = append(liveAuth[lk], vs...)
	}
	checked := make(map[string]struct{}, len(recAuth)+len(liveAuth))
	for lk := range recAuth {
		checked[lk] = struct{}{}
	}
	for lk := range liveAuth {
		checked[lk] = struct{}{}
	}
	k := newStrictKnown(m, n, nil)
	for lk := range checked {
		rv, inRec := recAuth[lk]
		lvs, inLive := liveAuth[lk]
		if n.header[lk] {
			continue
		}
		if inRec != inLive {
			return true
		}
		if isLoginHeaderExempt(m, k, lk, rv, n) || authid.IsMasked(rv) {
			continue
		}
		if !sameHeaderValue(lk, rv, lvs) {
			return true
		}
	}
	return false
}

// isNumberedBusinessID reports whether recStr and liveStr look like a pinned
// business reference ID of the form "<letters>[-_]<digits>" (e.g. "ord-12345"
// -> "ord-67890"), excluding host/pod/node/instance fields and prefixed Unix
// epoch timestamps (e.g. "order_1766718000123").
func isNumberedBusinessID(path, recStr, liveStr string, opts dynamicval.Options) bool {
	leaf := path
	if dot := strings.LastIndexByte(leaf, '.'); dot >= 0 {
		leaf = leaf[dot+1:]
	}
	if br := strings.IndexByte(leaf, '['); br >= 0 {
		leaf = leaf[:br]
	}
	switch strings.ToLower(leaf) {
	case "host", "hostname", "pod", "pod_name", "podname", "node", "node_name", "nodename", "instance", "instance_id":
		return false
	}
	extractDigits := func(s string) (string, bool) {
		if len(s) < 5 || len(s) > 32 {
			return "", false
		}
		sep := strings.IndexAny(s, "-_")
		if sep < 2 || sep > 10 || sep+3 > len(s) {
			return "", false
		}
		for i := 0; i < sep; i++ {
			c := s[i]
			if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
				return "", false
			}
		}
		for i := sep + 1; i < len(s); i++ {
			if s[i] < '0' || s[i] > '9' {
				return "", false
			}
		}
		return s[sep+1:], true
	}
	recDigits, okR := extractDigits(recStr)
	liveDigits, okL := extractDigits(liveStr)
	if !okR || !okL {
		return false
	}
	if v, _, _ := dynamicval.MatchValueVerdict(recDigits, liveDigits, opts); v == dynamicval.VerdictAppMinted {
		return false
	}
	return true
}

// strictNoiseDetectServedDynamicBody extracts safe ReqBodyNoise marks for a
// recording that strictDynamicValServeMode has already decided to serve under
// --mock-noise-detection. It covers app-made fields (UUID/timestamp), measured
// fields (duration_ms), nested JSON-in-string payloads (marking the outer
// string field such as body.Entries[].Detail or body.Message), and served
// unclear fields (otp, hostname, pid, dates, nanoid, free-text prose), while
// keeping user regex patterns, clock-barred paths, identity/WHO keys, secrets,
// different-user logins, structural/boolean diffs, and numbered business IDs
// (ord-12345) strictly closed.
func strictNoiseDetectServedDynamicBody(
	ctx context.Context,
	input *req,
	live destination,
	m *models.Mock,
	n strictNoise,
	baseOpts dynamicval.Options,
	cand dynamicMatchCandidate,
) map[string][]string {
	if input == nil || m == nil || m.Spec.HTTPReq == nil || len(input.body) == 0 || len(input.body) > maxNoiseDetectBodyBytes {
		return nil
	}
	if n.noiseEngine == nil || !n.noiseEngine.DetectionEnabled() || n.noiseEngine.StrictEnabled() {
		return nil
	}
	if cand.bodyReordered || hasDifferentLoginOrIdentityHeaderForServed(input, m, n) {
		return nil
	}
	r := m.Spec.HTTPReq
	if len(strictHeadDiff(ctx, input, live, m, n)) > 0 {
		return nil
	}
	k := newStrictKnown(m, n, nil)
	k.envCtx = ctx
	if len(k.clockDiffs(ctx, input, m)) > 0 {
		return nil
	}
	recBody := recordedBody(r)
	if len(recBody) == 0 || len(recBody) > maxNoiseDetectBodyBytes {
		return nil
	}
	detected, comparable := n.noiseEngine.Detect(m, input.body, n.userBodyNoiseRaw)
	if !comparable || len(detected) == 0 {
		return nil
	}
	clockLegacy := make(map[string]struct{}, len(k.clocks)*2)
	for cp := range k.clocks {
		clockLegacy[cp] = struct{}{}
		clockLegacy[collapseClockArrayIndices(cp)] = struct{}{}
	}
	for kPath := range mocknoise.StripBodyPrefix(detected) {
		if pats, ok := n.body.Patterns(kPath); ok && len(pats) > 0 {
			return nil
		}
		if k.noiseBarred("body." + kPath) {
			return nil
		}
		if _, isClock := clockLegacy["body."+kPath]; isClock {
			delete(detected, "body."+kPath)
			delete(detected, kPath)
			continue
		}
	}
	if len(detected) == 0 {
		return nil
	}

	known := n.noiseEngine.KnownNoise(m, n.userBodyNoiseRaw)
	var valIsNoise func(string) bool
	if nc := util.NewNoiseChecker(m.Noise); nc != nil {
		valIsNoise = nc.IsNoisy
	}
	opts := baseOpts
	opts.RecordedAt = recordedTimestampOf(m)

	switch {
	case pkg.IsJSON(recBody) && pkg.IsJSON(input.body):
		recVal, okR := decodeJSONDoc(recBody)
		liveVal, okL := decodeJSONDoc(input.body)
		if !okR || !okL {
			return nil
		}
		matchedAny := false
		if !walkJSONServedDynamic("", "", recVal, liveVal, known, detected, clockLegacy, k, valIsNoise, opts, false, 0, &matchedAny) || !matchedAny {
			return nil
		}
	case isFormURLEncoded(r.Header):
		if !verifyFormServedDynamic(string(recBody), string(input.body), known, detected, clockLegacy, k, valIsNoise, opts) {
			return nil
		}
	default:
		return nil
	}

	mMerged := *m
	mMerged.Spec.ReqBodyNoise = mergeReqBodyNoise(m.Spec.ReqBodyNoise, detected)
	nVerify := n
	nVerify.unmaskMarks = false
	kMerged := newStrictKnown(&mMerged, nVerify, nil)
	kMerged.envCtx = ctx
	if len(kMerged.bodyDiffs(r, input)) > 0 {
		return nil
	}
	return detected
}

func isPathClockCovered(exactPath, legacyPath string, clockLegacy map[string]struct{}) bool {
	if len(clockLegacy) == 0 {
		return false
	}
	if exactPath != "" {
		if _, ok := clockLegacy["body."+exactPath]; ok {
			return true
		}
	}
	if legacyPath != "" {
		if _, ok := clockLegacy["body."+legacyPath]; ok {
			return true
		}
	}
	return false
}

// isArbitraryCalendarDatePair reports whether recStr and liveStr are bare
// YYYY-MM-DD calendar dates that are not clock-derived (either more than 35
// days away from their respective recording/replay clocks, or shifting while
// the recording and replay clocks stand on the same UTC calendar day).
func isArbitraryCalendarDatePair(recStr, liveStr string, opts dynamicval.Options) bool {
	if len(recStr) != 10 || len(liveStr) != 10 ||
		recStr[4] != '-' || recStr[7] != '-' ||
		liveStr[4] != '-' || liveStr[7] != '-' {
		return false
	}
	recDate, errR := time.Parse("2006-01-02", recStr)
	liveDate, errL := time.Parse("2006-01-02", liveStr)
	if errR != nil || errL != nil {
		return false
	}
	if opts.RecordedAt.IsZero() {
		return true
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	recDay := opts.RecordedAt.UTC().Truncate(24 * time.Hour)
	liveDay := now.UTC().Truncate(24 * time.Hour)
	if recDay.Equal(liveDay) && !recDate.Equal(liveDate) {
		return true
	}
	const maxClockRelativeDays = 35 * 24 * time.Hour
	recDelta := recDate.Sub(recDay)
	if recDelta < 0 {
		recDelta = -recDelta
	}
	liveDelta := liveDate.Sub(liveDay)
	if liveDelta < 0 {
		liveDelta = -liveDelta
	}
	return recDelta > maxClockRelativeDays || liveDelta > maxClockRelativeDays
}

func isServedDynamicScalarSafe(path, recStr, liveStr string, opts dynamicval.Options, nestedDepth int) bool {
	if (mismatch.LooksLikeSecretValue(recStr) && !looksLikeJWTString(recStr)) ||
		(mismatch.LooksLikeSecretValue(liveStr) && !looksLikeJWTString(liveStr)) {
		return false
	}
	if isNoiseDetectDynamicScalar(path, recStr, liveStr, opts, true) {
		return true
	}
	if isNoiseLearnBlockedKey(path) {
		return false
	}
	if isNumberedBusinessID(path, recStr, liveStr, opts) {
		return false
	}
	if isArbitraryCalendarDatePair(recStr, liveStr, opts) {
		return false
	}
	if nestedDepth < 8 && pkg.IsJSON([]byte(recStr)) && pkg.IsJSON([]byte(liveStr)) {
		recDoc, okR := decodeJSONDoc([]byte(recStr))
		liveDoc, okL := decodeJSONDoc([]byte(liveStr))
		if okR && okL {
			return walkNestedJSONServedDynamic("", recDoc, liveDoc, opts, false, nestedDepth+1)
		}
	}
	return true
}

func walkNestedJSONServedDynamic(path string, rec, live any, opts dynamicval.Options, inArray bool, nestedDepth int) bool {
	if nestedDepth > 16 {
		return false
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
			next := key
			if path != "" {
				next = path + "." + key
			}
			if !walkNestedJSONServedDynamic(next, rChild, lChild, opts, inArray, nestedDepth+1) {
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
			if !walkNestedJSONServedDynamic(path, rv[i], lv[i], opts, true, nestedDepth+1) {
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
		if inArray {
			if v, _, _ := dynamicval.MatchFieldValueVerdict(path, rv, lv, opts); v == dynamicval.VerdictDifferent {
				return false
			}
		}
		return isServedDynamicScalarSafe(path, rv, lv, opts, nestedDepth)
	case json.Number:
		lv, ok := live.(json.Number)
		if !ok {
			return false
		}
		if rv.String() == lv.String() {
			return true
		}
		if inArray {
			if v, _, _ := dynamicval.MatchFieldValueVerdict(path, rv.String(), lv.String(), opts); v == dynamicval.VerdictDifferent {
				return false
			}
		}
		return isServedDynamicScalarSafe(path, rv.String(), lv.String(), opts, nestedDepth)
	case bool:
		lv, ok := live.(bool)
		return ok && rv == lv
	case nil:
		return live == nil
	default:
		return false
	}
}

func walkJSONServedDynamic(exactPath, legacyPath string, rec, live any, known, detected map[string][]string, clockLegacy map[string]struct{}, k strictKnown, valIsNoise func(string) bool, opts dynamicval.Options, inArray bool, depth int, matchedAny *bool) bool {
	if depth > 64 {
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
			nextExact := key
			nextLegacy := key
			if exactPath != "" {
				nextExact = exactPath + "." + key
				nextLegacy = legacyPath + "." + key
			}
			if !walkJSONServedDynamic(nextExact, nextLegacy, rChild, lChild, known, detected, clockLegacy, k, valIsNoise, opts, inArray, depth+1, matchedAny) {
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
			nextExact := exactPath + "[" + strconv.Itoa(i) + "]"
			nextLegacy := legacyPath + "[]"
			if !walkJSONServedDynamic(nextExact, nextLegacy, rv[i], lv[i], known, detected, clockLegacy, k, valIsNoise, opts, true, depth+1, matchedAny) {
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
		if valIsNoise != nil && (valIsNoise(rv) || valIsNoise(lv)) {
			return true
		}
		if isPathClockCovered(exactPath, legacyPath, clockLegacy) {
			return true
		}
		if !isPathDetected(exactPath, detected) && !isPathDetected(legacyPath, detected) {
			return false
		}
		if inArray {
			if v, _, _ := dynamicval.MatchFieldValueVerdict(legacyPath, rv, lv, opts); v == dynamicval.VerdictDifferent {
				return false
			}
		}
		if !isServedDynamicScalarSafe(legacyPath, rv, lv, opts, 0) {
			return false
		}
		*matchedAny = true
		return true
	case json.Number:
		lv, ok := live.(json.Number)
		if !ok {
			return false
		}
		if rv.String() == lv.String() {
			return true
		}
		if valIsNoise != nil && (valIsNoise(rv.String()) || valIsNoise(lv.String())) {
			return true
		}
		if isPathClockCovered(exactPath, legacyPath, clockLegacy) {
			return true
		}
		if !isPathDetected(exactPath, detected) && !isPathDetected(legacyPath, detected) {
			return false
		}
		if inArray {
			if v, _, _ := dynamicval.MatchFieldValueVerdict(legacyPath, rv.String(), lv.String(), opts); v == dynamicval.VerdictDifferent {
				return false
			}
		}
		if !isServedDynamicScalarSafe(legacyPath, rv.String(), lv.String(), opts, 0) {
			return false
		}
		*matchedAny = true
		return true
	case bool:
		lv, ok := live.(bool)
		return ok && rv == lv
	case nil:
		return live == nil
	default:
		return false
	}
}

func verifyFormServedDynamic(recStr, liveStr string, known, detected map[string][]string, clockLegacy map[string]struct{}, k strictKnown, valIsNoise func(string) bool, opts dynamicval.Options) bool {
	recVals, errR := url.ParseQuery(recStr)
	liveVals, errL := url.ParseQuery(liveStr)
	if errR != nil || errL != nil || len(recVals) != len(liveVals) {
		return false
	}
	matchedAny := false
	for key, rvs := range recVals {
		lvs, exists := liveVals[key]
		if !exists || len(rvs) != len(lvs) {
			return false
		}
		if isPathKnownNoise(key, key, strings.Join(rvs, ","), strings.Join(lvs, ","), known, k) {
			continue
		}
		for i := range rvs {
			if rvs[i] == lvs[i] {
				continue
			}
			if valIsNoise != nil && (valIsNoise(rvs[i]) || valIsNoise(lvs[i])) {
				continue
			}
			if isPathClockCovered(key, key, clockLegacy) {
				continue
			}
			if isFormBoolLiteral(rvs[i]) || isFormBoolLiteral(lvs[i]) {
				return false
			}
			if !isPathDetected(key, detected) {
				return false
			}
			if !isServedDynamicScalarSafe(key, rvs[i], lvs[i], opts, 0) {
				return false
			}
			matchedAny = true
		}
	}
	return matchedAny
}

// learnedNoiseForDynamicUnclearPick learns non-WHO body multi-word prose
// fields when --mock-noise-detection is ON and strictDynamicValServeMode
// serves an owned, unambiguous (or all-owned same-field) unclear body-value
// match, so automatic replay persists noise.req marks in mocks.yaml without
// ever learning numbered IDs or contaminating multi-field bodies.
func (h *HTTP) learnedNoiseForDynamicUnclearPick(
	ctx context.Context,
	picked *models.Mock,
	input *req,
	live destination,
	pool []*models.Mock,
	chosen []dynamicMatchCandidate,
	own func(*models.Mock) bool,
	mockDb integrations.MockMemDb,
	n strictNoise,
	baseOpts dynamicval.Options,
	cand dynamicMatchCandidate,
) map[string][]string {
	if picked == nil || picked.Spec.HTTPReq == nil || input == nil || len(input.body) == 0 {
		return nil
	}
	if own == nil || !own(picked) || picked.TestModeInfo.Concurrent ||
		isOutsideOpenTestForNoiseLearn(ctx, mockDb) || integrations.InBackground(mockDb, picked.Name) {
		return nil
	}
	if n.noiseEngine == nil || !n.noiseEngine.DetectionEnabled() || n.noiseEngine.StrictEnabled() {
		return nil
	}
	if baseOpts.IndexIncomplete ||
		cand.hasClockMismatch || cand.bodyReordered ||
		cand.unclearInURL || cand.unclearInPath ||
		len(cand.fields) == 0 {
		return nil
	}
	if len(input.body) > maxNoiseDetectBodyBytes ||
		len(recordedBody(picked.Spec.HTTPReq)) > maxNoiseDetectBodyBytes ||
		isMockBodySkipped(picked, baseOpts.SkippedBodies) {
		h.emitSkippedBodyLearnNoticeOnce(mockDb, input, 1)
		return nil
	}
	// Require unambiguous or all-owned same-field cardinality across chosen.
	if len(chosen) > 1 {
		refFields := make(map[string]struct{}, len(cand.fields))
		for _, f := range cand.fields {
			refFields[f] = struct{}{}
		}
		for _, c := range chosen {
			if c.mock == nil || !own(c.mock) || c.mock.TestModeInfo.Concurrent || len(c.fields) != len(refFields) {
				return nil
			}
			for _, f := range c.fields {
				if _, ok := refFields[f]; !ok {
					return nil
				}
			}
		}
	}
	for _, f := range cand.fields {
		if !strings.HasPrefix(f, "body.") {
			return nil
		}
	}
	_, _, inboundIdx := httpDynamicValOptions(mockDb)
	inboundTruncVeto := false
	detected, changedVals, ok := strictNoiseDetectValueMatchesMock(ctx, input, live, picked, n, baseOpts, inboundIdx, &inboundTruncVeto)
	if !ok || len(detected) == 0 || len(changedVals) == 0 {
		if inboundTruncVeto {
			h.emitInboundTruncatedLearnNoticeOnce(mockDb, input)
		}
		return nil
	}
	// Every differing scalar in the body must be either multi-word free-text
	// prose on BOTH sides or an app-made/measured value (UUID/timestamp/duration);
	// numbered IDs (e.g. "ord-12345") or mixed prose+ID bodies fail closed here.
	opts := baseOpts
	opts.RecordedAt = recordedTimestampOf(picked)
	for path, pairs := range changedVals {
		if len(pairs) == 0 {
			return nil
		}
		for _, pair := range pairs {
			rs, rOK := pair.rec.(string)
			ls, lOK := pair.live.(string)
			if rOK && lOK && isLearnProseFreeText(rs) && isLearnProseFreeText(ls) {
				continue
			}
			if isNoiseDetectDynamicScalar(path, scalarText(pair.rec), scalarText(pair.live), opts, true) {
				continue
			}
			return nil
		}
	}
	routeIdx, idxComplete, err := h.getOrBuildSameRouteFieldIndex(ctx, input, live, pool, mockDb, n)
	if err != nil || !idxComplete {
		return nil
	}
	if routeIdx.skippedOversized > 0 {
		h.emitSkippedBodyLearnNoticeOnce(mockDb, input, routeIdx.skippedOversized)
	}
	if routeIdx.hasKnownOtherValue(picked, changedVals) {
		return nil
	}
	return detected
}
