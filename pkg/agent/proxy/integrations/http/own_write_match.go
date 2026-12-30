package http

import (
	"context"
	nethttp "net/http"
	"net/url"
	"strconv"
	"strings"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/authid"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mismatch"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// trySoleOwnWrite serves an open test's sole unused own write recording
// when the live write differs from that recording only in a single non-WHO,
// non-business, non-inbound, non-answer string body value that the shared
// dynamicval judge classifies as app-made or unclear (VerdictAppMinted or
// VerdictUnclear), under default mode (!provenswitch.On()).
//
// Invariants:
//   - Write-only (POST, PUT, PATCH, DELETE; never GET/HEAD or read-only POST).
//   - Strictly inside an open test (own != nil, not outside-test, not mock replay).
//   - Cardinality == 1: the open test owns exactly one recording on this
//     (method, destination, path, query) route in the pool, it is unused and
//     non-concurrent, and every head/WHO/auth/clock check matches strictly.
//   - Body differs in exactly one string scalar field; unmarked plain words
//     (dynamicval.VerdictDifferent) and protected/WHO/identity/region/status/
//     date/secret/inbound/known-answer/other-person values stay refused.
//   - Consumes the recording normally and emits one Info notice per route/field.
func (h *HTTP) trySoleOwnWrite(
	ctx context.Context,
	input *req,
	live destination,
	pool []*models.Mock,
	own func(*models.Mock) bool,
	mockDb integrations.MockMemDb,
	n strictNoise,
	statefulMocks bool,
) (*models.Mock, *answeredSequence, bool, error) {
	if provenswitch.On() || integrations.MockReplaySession(mockDb) || isDryMatch(ctx) || n.noiseStrict {
		return nil, nil, false, nil
	}
	if input == nil || input.url == nil || own == nil || len(input.body) == 0 || len(input.body) > maxNoiseDetectBodyBytes {
		return nil, nil, false, nil
	}
	if !isSoleOwnWriteMethod(input.method) {
		return nil, nil, false, nil
	}
	if outsideCall, ok := outsideTestPinned(ctx); ok && outsideCall {
		return nil, nil, false, nil
	}
	if isOutsideOpenTestForNoiseLearn(ctx, mockDb) {
		return nil, nil, false, nil
	}

	baseOpts, _, _ := httpDynamicValOptions(mockDb)
	if baseOpts.IndexIncomplete {
		return nil, nil, false, nil
	}

	livePath := normalizeExactPath(input.url.Path)
	liveQuery := input.url.Query()
	cs, hasCursor := mockDb.(integrations.MockCursor)
	servedTracker := servedInReplayFor(mockDb)

	seen := make(map[*models.Mock]struct{}, len(pool))
	var cand *models.Mock
	ownRouteCount := 0
	for _, m := range pool {
		if ctx.Err() != nil {
			return nil, nil, false, ctx.Err()
		}
		if m == nil || m.Spec.HTTPReq == nil || (m.Spec.HTTPResp == nil && !m.HasSpilledResponse()) {
			continue
		}
		if hasVariables(m) || models.IsMessageDelivery(m) {
			continue
		}
		if _, dup := seen[m]; dup {
			continue
		}
		seen[m] = struct{}{}
		if !own(m) || m.TestModeInfo.Concurrent || integrations.InBackground(mockDb, m.Name) {
			continue
		}
		if string(m.Spec.HTTPReq.Method) != input.method {
			continue
		}
		if !sameDestination(live, recordedDestination(m)) {
			continue
		}
		recPath, recQuery := recordedStrictURL(m)
		if normalizeExactPath(recPath) != livePath {
			continue
		}
		if !sameQueryValuesIgnoringKeploy(recQuery, liveQuery) {
			continue
		}
		ownRouteCount++
		if ownRouteCount > 1 {
			return nil, nil, false, nil
		}
		if isReadOnlyHTTPMock(m) {
			return nil, nil, false, nil
		}
		if servedTracker != nil && servedTracker.wasServedInReplay(m.Name) {
			return nil, nil, false, nil
		}
		if statefulMocks && m.TestModeInfo.Consume == models.ConsumeCursorSaturate && hasCursor {
			if cs.MockCursorIndex(servedKeyFor(m, true), 2) > 0 {
				return nil, nil, false, nil
			}
		}
		cand = m
	}
	if ownRouteCount != 1 || cand == nil {
		return nil, nil, false, nil
	}

	if hasBlockedAuthOrIdentityHeaderDiff(input, cand, n) {
		return nil, nil, false, nil
	}
	if len(strictHeadDiff(ctx, input, live, cand, n)) > 0 {
		return nil, nil, false, nil
	}
	k := newStrictKnown(cand, n, nil)
	k.envCtx = ctx
	if len(k.clockDiffs(ctx, input, cand)) > 0 {
		return nil, nil, false, nil
	}

	bodyDiffs := k.bodyDiffs(cand.Spec.HTTPReq, input)
	if len(bodyDiffs) != 1 {
		return nil, nil, false, nil
	}
	f := bodyDiffs[0]
	if f.clock || f.pattern != nil || f.why != "" || f.diff.Kind != models.DiffKindValueChanged {
		return nil, nil, false, nil
	}
	if !strings.HasPrefix(f.diff.Path, "body.") {
		return nil, nil, false, nil
	}
	bare := strings.TrimPrefix(f.diff.Path, "body.")
	if bare == "" || isSoleOwnWriteBlockedKey(bare) {
		return nil, nil, false, nil
	}

	recVal, liveVal, okStr := extractSoleOwnWriteSingleStringDiff(cand.Spec.HTTPReq, input, bare)
	if !okStr {
		return nil, nil, false, nil
	}
	pairOpts := baseOpts
	pairOpts.RecordedAt = recordedTimestampOf(cand)
	if !isSoleOwnWriteAllowedValuePair(bare, recVal, liveVal, pairOpts) {
		return nil, nil, false, nil
	}
	if httpRule5ForStore(ctx, mockDb, pool, input).RefusesField(cand, httpRule5FieldKey("body."+bare), recVal, liveVal) {
		return nil, nil, false, nil
	}

	member := func(m *models.Mock) bool {
		return m == cand
	}
	picked, commit, answered := h.strictCursorPickURL([]*models.Mock{cand}, own, mockDb, statefulMocks, n.url, member)
	if answered != nil {
		return nil, answered, false, nil
	}
	if picked == nil {
		return nil, nil, false, nil
	}
	served, claimed, err := h.claim(ctx, picked, mockDb, nil, nil)
	if err != nil {
		return nil, nil, false, err
	}
	if !claimed {
		return nil, nil, true, nil
	}
	if commit != nil {
		commit()
	}
	if servedTracker != nil {
		servedTracker.recordServedWithDateSig(picked.Name, "")
	}
	if h.Logger != nil {
		route := noticeRouteKey(input, served)
		pairs := h.headerPreferencePairsFor(mockDb)
		if pairs == nil || pairs.EmitNoticeOnce("sole_own_write:"+route+":"+bare) {
			h.Logger.Info("http: served open test's sole unused own write recording with one changed field (values omitted)",
				zap.String("route", route),
				zap.String("field", bare),
				zap.String("mock", served.Name))
		}
	}
	return served, nil, false, nil
}

func isSoleOwnWriteMethod(method string) bool {
	switch strings.ToUpper(strings.TrimSpace(method)) {
	case nethttp.MethodPost, nethttp.MethodPut, nethttp.MethodPatch, nethttp.MethodDelete:
		return true
	default:
		return false
	}
}

func sameQueryValuesIgnoringKeploy(a, b url.Values) bool {
	countNonKeploy := func(q url.Values) int {
		n := 0
		for k := range q {
			if strings.HasPrefix(strings.ToLower(k), "keploy") {
				continue
			}
			n++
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
		if !ok || !sameMembers(av, bv) {
			return false
		}
	}
	return true
}

func extractSoleOwnWriteSingleStringDiff(recReq *models.HTTPReq, liveInput *req, barePath string) (string, string, bool) {
	if recReq == nil || liveInput == nil {
		return "", "", false
	}
	recBody := recordedBody(recReq)
	liveBody := liveInput.body
	if len(recBody) == 0 || len(liveBody) == 0 {
		return "", "", false
	}
	switch {
	case pkg.IsJSON(recBody) && pkg.IsJSON(liveBody):
		recDoc, okR := decodeJSONDoc(recBody)
		liveDoc, okL := decodeJSONDoc(liveBody)
		if !okR || !okL {
			return "", "", false
		}
		rv, okR := lookupJSONStringAtPath(recDoc, barePath)
		lv, okL := lookupJSONStringAtPath(liveDoc, barePath)
		if !okR || !okL || rv == lv {
			return "", "", false
		}
		return rv, lv, true
	case isFormURLEncoded(recReq.Header) && strings.Contains(strings.ToLower(liveInput.header.Get("Content-Type")), "application/x-www-form-urlencoded"):
		recQ, errR := url.ParseQuery(string(recBody))
		liveQ, errL := url.ParseQuery(string(liveBody))
		if errR != nil || errL != nil {
			return "", "", false
		}
		rvs := recQ[barePath]
		lvs := liveQ[barePath]
		if len(rvs) != 1 || len(lvs) != 1 || rvs[0] == lvs[0] {
			return "", "", false
		}
		return rvs[0], lvs[0], true
	default:
		return "", "", false
	}
}

func lookupJSONStringAtPath(doc any, barePath string) (string, bool) {
	cur := doc
	for _, seg := range strings.Split(barePath, ".") {
		if seg == "" {
			return "", false
		}
		if br := strings.IndexByte(seg, '['); br >= 0 {
			key := seg[:br]
			if key != "" {
				obj, ok := cur.(map[string]any)
				if !ok {
					return "", false
				}
				cur, ok = obj[key]
				if !ok {
					return "", false
				}
			}
			rest := seg[br:]
			for len(rest) > 0 {
				if rest[0] != '[' {
					return "", false
				}
				closeIdx := strings.IndexByte(rest, ']')
				if closeIdx < 2 {
					return "", false
				}
				idx, err := strconv.Atoi(rest[1:closeIdx])
				if err != nil || idx < 0 {
					return "", false
				}
				arr, ok := cur.([]any)
				if !ok || idx >= len(arr) {
					return "", false
				}
				cur = arr[idx]
				rest = rest[closeIdx+1:]
			}
			continue
		}
		obj, ok := cur.(map[string]any)
		if !ok {
			return "", false
		}
		cur, ok = obj[seg]
		if !ok {
			return "", false
		}
	}
	s, ok := cur.(string)
	return s, ok
}

func isSoleOwnWriteBlockedKey(barePath string) bool {
	if isOutsideWriteProtectedBodyKey(barePath) || isOutsideWriteEnvOrServiceBodyKey(barePath) || isNoiseLearnBlockedKey(barePath) {
		return true
	}
	for _, seg := range strings.Split(barePath, ".") {
		if idx := strings.IndexByte(seg, '['); idx >= 0 {
			seg = seg[:idx]
		}
		seg = strings.ToLower(strings.TrimSpace(seg))
		seg = strings.ReplaceAll(seg, "-", "_")
		if seg == "" {
			continue
		}
		if len(seg) < 2 {
			return true
		}
		if mismatch.IsSensitiveKey(seg) {
			return true
		}
		switch seg {
		case "region", "aws_region", "zone", "az", "availability_zone",
			"vpc", "vpc_id", "cluster", "datacenter", "dc",
			"state", "status", "phase", "currency", "country", "locale", "lang", "language",
			"plan", "tier", "sku", "product", "product_id", "item", "item_id",
			"order", "order_id", "amount", "price", "total", "quantity", "qty",
			"day", "date", "at", "time", "timestamp", "created_at", "updated_at",
			"expires_at", "from", "to", "start", "end", "month", "year", "week",
			"event", "event_type", "event_name", "type",
			"op", "operation", "action", "cmd", "command",
			"method", "endpoint", "url", "uri", "host", "hostname", "path":
			return true
		}
	}
	return false
}

func isSoleOwnWriteAllowedValuePair(barePath, recVal, liveVal string, baseOpts dynamicval.Options) bool {
	if recVal == "" || liveVal == "" || recVal == liveVal {
		return false
	}
	if len(recVal) > 128 || len(liveVal) > 128 {
		return false
	}
	for _, s := range []string{recVal, liveVal} {
		if strings.ContainsAny(s, " \t\r\n@") || strings.Contains(s, "://") {
			return false
		}
		for i := 0; i < len(s); i++ {
			if s[i] < 0x21 || s[i] > 0x7e {
				return false
			}
		}
		if looksLikeJWTString(s) || mismatch.LooksLikeSecretValue(s) {
			return false
		}
		if _, kind := authid.Identity(s); kind != authid.KindUnknown && kind != authid.KindOpaque {
			return false
		}
		if strings.EqualFold(s, "true") || strings.EqualFold(s, "false") || strings.EqualFold(s, "null") {
			return false
		}
		if isPureNumericASCII(s) || looksLikeCloudRegion(s) {
			return false
		}
	}
	if isDateOrTimestampLikePair(recVal, liveVal) {
		return false
	}
	if dv, isDated, _ := dynamicval.MatchDatedTextVerdict(recVal, liveVal, baseOpts); isDated && dv == dynamicval.VerdictDifferent {
		return false
	}
	if baseOpts.IsKnownValue != nil && (baseOpts.IsKnownValue(recVal) || baseOpts.IsKnownValue(liveVal)) {
		return false
	}
	if baseOpts.IsInboundFieldValue != nil {
		if baseOpts.IsInboundFieldValue(barePath, recVal) || baseOpts.IsInboundFieldValue(barePath, liveVal) ||
			baseOpts.IsInboundFieldValue("body."+barePath, recVal) || baseOpts.IsInboundFieldValue("body."+barePath, liveVal) {
			return false
		}
	}
	verdict, _, _ := dynamicval.MatchFieldValueVerdict("body."+barePath, recVal, liveVal, baseOpts)
	if verdict == dynamicval.VerdictDifferent {
		return false
	}

	// Slash-structured values (e.g. "alice/db" -> "alice/cache"):
	// require exact same leading segment(s) before the last '/' (so another
	// person like "alice/db" -> "bob/db" is always refused) and a non-numeric
	// differing final segment (so numeric IDs like "alice/5" -> "alice/7" stay refused).
	hasSlashR := strings.Contains(recVal, "/")
	hasSlashL := strings.Contains(liveVal, "/")
	if hasSlashR || hasSlashL {
		if !hasSlashR || !hasSlashL {
			return false
		}
		recParts := strings.Split(recVal, "/")
		liveParts := strings.Split(liveVal, "/")
		if len(recParts) != len(liveParts) || len(recParts) < 2 {
			return false
		}
		for i := 0; i < len(recParts)-1; i++ {
			if recParts[i] == "" || recParts[i] != liveParts[i] {
				return false
			}
		}
		lastR, lastL := recParts[len(recParts)-1], liveParts[len(liveParts)-1]
		if lastR == "" || lastL == "" || lastR == lastL {
			return false
		}
		if isPureNumericASCII(lastR) || isPureNumericASCII(lastL) {
			return false
		}
		return isPlainTokenASCII(lastR) && isPlainTokenASCII(lastL)
	}

	// Colon-structured values (e.g. "user:alice" -> "user:bob"):
	// always refuse identity/WHO prefixes and mismatched prefixes.
	hasColonR := strings.Contains(recVal, ":")
	hasColonL := strings.Contains(liveVal, ":")
	if hasColonR || hasColonL {
		if !hasColonR || !hasColonL {
			return false
		}
		rPref, rRest, okR := strings.Cut(recVal, ":")
		lPref, lRest, okL := strings.Cut(liveVal, ":")
		if !okR || !okL || rPref == "" || rPref != lPref || rRest == "" || lRest == "" || rRest == lRest {
			return false
		}
		if isSoleOwnWriteIdentityColonPrefix(rPref) {
			return false
		}
		if isPureNumericASCII(rRest) || isPureNumericASCII(lRest) {
			return false
		}
		return isPlainTokenASCII(rRest) && isPlainTokenASCII(lRest)
	}

	// Refuse identifier pairs that share a separator prefix and differ only in a
	// pure numeric suffix (e.g. "mix-0" vs "mix-1", "item_1" vs "item_2").
	if hasSamePrefixNumericSuffix(recVal, liveVal) {
		return false
	}

	// Plain single-token word/code values (e.g. "weekly" -> "monthly"/"quarterly",
	// "import-a" -> "import-b"/"import-c", "x7f3" -> "k9d2"/"m5t1").
	return isPlainTokenASCII(recVal) && isPlainTokenASCII(liveVal)
}

func hasSamePrefixNumericSuffix(a, b string) bool {
	splitLast := func(s string) (string, string, bool) {
		idx := strings.LastIndexAny(s, "-_")
		if idx <= 0 || idx+1 >= len(s) {
			return "", "", false
		}
		return s[:idx+1], s[idx+1:], true
	}
	pa, ta, okA := splitLast(a)
	pb, tb, okB := splitLast(b)
	return okA && okB && pa == pb && isPureNumericASCII(ta) && isPureNumericASCII(tb)
}

func isSoleOwnWriteIdentityColonPrefix(prefix string) bool {
	switch strings.ToLower(strings.TrimSpace(prefix)) {
	case "user", "usr", "owner", "account", "acct", "customer", "cust",
		"tenant", "org", "organization", "member", "actor", "subject", "sub",
		"principal", "role", "group", "login", "person", "client", "uid", "pid",
		"email", "mailto", "urn", "iam", "arn":
		return true
	default:
		return false
	}
}

func isPureNumericASCII(s string) bool {
	if s == "" {
		return false
	}
	if _, err := strconv.ParseInt(s, 10, 64); err == nil {
		return true
	}
	if _, err := strconv.ParseFloat(s, 64); err == nil {
		return true
	}
	return false
}

func isPlainTokenASCII(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	hasAlpha := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z'):
			hasAlpha = true
		case (c >= '0' && c <= '9') || c == '-' || c == '_':
		default:
			return false
		}
	}
	return hasAlpha
}

func looksLikeCloudRegion(s string) bool {
	parts := strings.Split(strings.ToLower(s), "-")
	if len(parts) != 3 || len(parts[0]) != 2 || len(parts[2]) == 0 {
		return false
	}
	if !isPureNumericASCII(parts[2]) {
		return false
	}
	switch parts[1] {
	case "north", "south", "east", "west", "central", "northeast", "northwest", "southeast", "southwest":
		return true
	default:
		return false
	}
}
