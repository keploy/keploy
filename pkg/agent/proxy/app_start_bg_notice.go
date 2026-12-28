package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

// maxAppStartDiskBgScan bounds the number of off-heap explicit worker/startup
// recordings decoded from ExactPoolWindow on a single app-start miss so a set
// with thousands of explicit worker mocks cannot trigger an unbounded O(N)
// disk decode storm at startup.
const maxAppStartDiskBgScan = 512

// matchesAppStartHiddenBackground reports whether a miss filed before the
// set's first test matches one of the set's later-pause background recordings
// that was hidden solely by IsAppStartHidden.
//
// The start rule itself stays untouched: no recording of a later pause is ever
// served at app start. This check runs only when recording the miss so a
// genuine later-pause background poll (same call and login, equal or differing
// only in a measured timestamp verified by the shared dynamicval judge) is
// classified as a background notice (OutsideTestMisses) in both modes, while a
// start call recorded nowhere, differing in any non-time value, or recorded
// only with another login stays Background=false and still fails the set under
// KEPLOY_PROVEN=1.
func (m *MockManager) matchesAppStartHiddenBackground(ctx context.Context, r *models.MockMismatchReport) bool {
	if m == nil || r == nil || m.closed.Load() {
		return false
	}
	v := m.activeReadView()
	if v == nil || !v.atAppStart || v.startSchedule.Len() == 0 {
		return false
	}
	kind, ok := appStartBackgroundKind(r.Protocol)
	if !ok {
		return false
	}
	wallNow := r.At
	if wallNow.IsZero() {
		wallNow = time.Now()
	}
	liveNow := integrations.AppClockNow(m, wallNow)

	if in := m.background.Load(); in != nil {
		for _, rec := range in.of(kind) {
			if rec.Mock == nil || !m.isAppStartHiddenIn(v, rec.Mock) {
				continue
			}
			if appStartHiddenBackgroundMatches(r, rec.Mock, liveNow) {
				return true
			}
		}
	}
	if pw := m.activeExactPoolWindow(); pw.isActiveFor(m) && ExactPoolKeyPagedKind(kind) {
		matched := false
		scanned := 0
		pw.StreamBackgroundRecordingsByKeys(ctx, kind, nil, 64, func(name string) bool {
			return m.IsExplicitWorkerOrStartup(name)
		}, func(chunk []models.BackgroundRecording) bool {
			for _, rec := range chunk {
				if scanned >= maxAppStartDiskBgScan {
					return false
				}
				if rec.Mock == nil || !m.isAppStartHiddenIn(v, rec.Mock) {
					continue
				}
				scanned++
				if appStartHiddenBackgroundMatches(r, rec.Mock, liveNow) {
					matched = true
					return false
				}
			}
			return scanned < maxAppStartDiskBgScan
		})
		return matched
	}
	return false
}

func appStartBackgroundKind(protocol string) (models.Kind, bool) {
	switch strings.ToLower(strings.TrimSpace(protocol)) {
	case "mongodb", "mongo":
		return models.Mongo, true
	case "http":
		return models.HTTP, true
	case "http/2", "http2":
		return models.HTTP2, true
	default:
		return "", false
	}
}

func appStartHiddenBackgroundMatches(r *models.MockMismatchReport, rec *models.Mock, liveNow time.Time) bool {
	if r == nil || rec == nil {
		return false
	}
	if recDest := appStartMockDestination(rec); r.Destination != "" && recDest != "" {
		if !sameAppStartDestination(r.Destination, recDest) {
			return false
		}
	}
	opts := dynamicval.Options{
		RecordedAt: rec.Spec.ReqTimestampMock,
		Now:        liveNow,
	}
	switch rec.Kind {
	case models.Mongo:
		return appStartHiddenMongoMatches(r, rec, opts)
	case models.HTTP:
		return appStartHiddenHTTPMatches(r, rec, opts)
	case models.HTTP2:
		return appStartHiddenHTTP2Matches(r, rec, opts)
	default:
		return false
	}
}

func appStartMockDestination(rec *models.Mock) string {
	if rec == nil {
		return ""
	}
	for _, k := range []string{"destAddr", "destination", "host"} {
		if v := strings.TrimSpace(rec.Spec.Metadata[k]); v != "" {
			return v
		}
	}
	if rec.Spec.HTTPReq != nil {
		for k, v := range rec.Spec.HTTPReq.Header {
			if strings.EqualFold(k, "Host") && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
		if u, err := url.Parse(strings.TrimSpace(rec.Spec.HTTPReq.URL)); err == nil && u.Host != "" {
			return u.Host
		}
	}
	if rec.Spec.HTTP2Req != nil && strings.TrimSpace(rec.Spec.HTTP2Req.Authority) != "" {
		return strings.TrimSpace(rec.Spec.HTTP2Req.Authority)
	}
	return ""
}

func sameAppStartDestination(a, b string) bool {
	na := normalizeAppStartDest(a)
	nb := normalizeAppStartDest(b)
	if na == "" || nb == "" {
		return true
	}
	if na == nb {
		return true
	}
	ha, pa, errA := net.SplitHostPort(na)
	hb, pb, errB := net.SplitHostPort(nb)
	if errA == nil && errB == nil && pa == pb {
		return isLoopbackHost(ha) && isLoopbackHost(hb)
	}
	return false
}

func normalizeAppStartDest(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil && u.Host != "" {
			s = u.Host
		}
	}
	return strings.ToLower(strings.TrimSpace(s))
}

func isLoopbackHost(h string) bool {
	h = strings.Trim(strings.ToLower(strings.TrimSpace(h)), "[]")
	if h == "localhost" || h == "127.0.0.1" || h == "::1" {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

var appStartMongoWireMetaKeys = map[string]struct{}{
	"$clusterTime":     {},
	"lsid":             {},
	"$readPreference":  {},
	"$client":          {},
	"maxTimeMS":        {},
	"txnNumber":        {},
	"startTransaction": {},
	"autocommit":       {},
}

func appStartMongoRecordedUser(meta map[string]string) string {
	for _, k := range []string{"user", "username", "authUser"} {
		if v := strings.TrimSpace(meta[k]); v != "" {
			return v
		}
	}
	return ""
}

func appStartHiddenMongoMatches(r *models.MockMismatchReport, rec *models.Mock, opts dynamicval.Options) bool {
	if len(rec.Spec.MongoRequests) == 0 {
		return false
	}
	// Fail closed when the recorded MongoDB mock carries an authenticated user
	// login: MockMismatchReport does not carry the live MongoDB connection user,
	// so two distinct authenticated logins on the same $db must never collide.
	if appStartMongoRecordedUser(rec.Spec.Metadata) != "" {
		return false
	}
	raw := strings.TrimSpace(r.MatchBody)
	if raw == "" {
		raw = strings.TrimSpace(r.ReceivedReq)
	}
	if raw == "" {
		return false
	}
	liveBody, ok := decodeJSONUseNumber([]byte(raw))
	if !ok {
		return false
	}
	liveMap, ok := liveBody.(map[string]any)
	if !ok {
		return false
	}
	recMap, ok := extractRecordedMongoCanonical(rec.Spec.MongoRequests)
	if !ok {
		return false
	}

	// OP_MSG shape: {"cmd": {"$db": ..., "<command>": "<collection>", ...}}
	liveCmd, liveHasCmd := liveMap["cmd"].(map[string]any)
	recCmd, recHasCmd := recMap["cmd"].(map[string]any)
	if liveHasCmd && recHasCmd {
		liveClean := cleanMongoCommandMap(liveCmd)
		recClean := cleanMongoCommandMap(recCmd)
		liveDB, _ := liveClean["$db"].(string)
		recDB, _ := recClean["$db"].(string)
		if liveDB == "" || recDB == "" || liveDB != recDB {
			return false
		}
		liveOp, liveColl := extractMongoOpAndCollection(liveClean)
		recOp, recColl := extractMongoOpAndCollection(recClean)
		if liveOp == "" || liveColl == "" || liveColl == "$cmd" || liveOp != recOp || liveColl != recColl {
			return false
		}
		if !mongoValuesMatchWithClock("", recClean, liveClean, opts) {
			return false
		}
		// Compare optional document sequences (docs / seqs) if present on either side.
		if !mongoOptionalSectionMatches("docs", recMap["docs"], liveMap["docs"], opts) {
			return false
		}
		if !mongoOptionalSectionMatches("seqs", recMap["seqs"], liveMap["seqs"], opts) {
			return false
		}
		return true
	}

	// Legacy OP_QUERY shape: {"collection": "<db>.<coll>", "query": {...}}
	liveFull, liveHasColl := liveMap["collection"].(string)
	recFull, recHasColl := recMap["collection"].(string)
	if liveHasColl && recHasColl {
		if liveFull == "" || liveFull != recFull || strings.HasSuffix(liveFull, ".$cmd") {
			return false
		}
		return mongoValuesMatchWithClock("", cleanMongoCommandMap(asMap(recMap["query"])), cleanMongoCommandMap(asMap(liveMap["query"])), opts)
	}
	return false
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func mongoOptionalSectionMatches(fieldPath string, recVal, liveVal any, opts dynamicval.Options) bool {
	if recVal == nil && liveVal == nil {
		return true
	}
	if recVal == nil || liveVal == nil {
		return false
	}
	return mongoValuesMatchWithClock(fieldPath, recVal, liveVal, opts)
}

func decodeJSONUseNumber(b []byte) (any, bool) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	return v, true
}

func extractRecordedMongoCanonical(reqs []models.MongoRequest) (map[string]any, bool) {
	if len(reqs) != 1 {
		return nil, false
	}
	switch msg := reqs[0].Message.(type) {
	case *models.MongoOpMessage:
		if msg == nil {
			return nil, false
		}
		out := make(map[string]any, 2)
		var seqs map[string]any
		var seqIDs []string
		for _, section := range msg.Sections {
			switch {
			case strings.HasPrefix(section, "{ SectionSingle msg:"):
				payload, ok := extractMongoSectionSingle(section)
				if !ok {
					return nil, false
				}
				v, ok := decodeJSONUseNumber([]byte(payload))
				if !ok {
					return nil, false
				}
				cmd, ok := v.(map[string]any)
				if !ok {
					return nil, false
				}
				out["cmd"] = cmd
			case strings.HasPrefix(section, "{ SectionSingle identifier:"):
				id, docs, ok := extractMongoSectionSequence(section)
				if !ok {
					return nil, false
				}
				if seqs == nil {
					seqs = map[string]any{}
				}
				seqs[id] = docs
				seqIDs = append(seqIDs, id)
			}
		}
		if _, ok := out["cmd"]; !ok {
			return nil, false
		}
		if len(seqIDs) == 1 {
			out["docs"] = seqs[seqIDs[0]]
		} else if len(seqIDs) > 1 {
			out["seqs"] = seqs
		}
		return out, true
	case *models.MongoOpQuery:
		if msg == nil {
			return nil, false
		}
		q, ok := decodeJSONUseNumber([]byte(msg.Query))
		if !ok {
			return nil, false
		}
		return map[string]any{
			"collection": msg.FullCollectionName,
			"query":      q,
		}, true
	default:
		return nil, false
	}
}

func extractMongoSectionSingle(section string) (string, bool) {
	const prefix = "{ SectionSingle msg:"
	const suffix = "}"
	if !strings.HasPrefix(section, prefix) || !strings.HasSuffix(section, suffix) {
		return "", false
	}
	body := strings.TrimSpace(section[len(prefix) : len(section)-len(suffix)])
	return body, body != ""
}

func extractMongoSectionSequence(section string) (string, []any, bool) {
	const prefix = "{ SectionSingle identifier:"
	const marker = ", msgs: ["
	const suffix = "] }"
	if !strings.HasPrefix(section, prefix) || !strings.HasSuffix(section, suffix) {
		return "", nil, false
	}
	rest := section[len(prefix) : len(section)-len(suffix)]
	id, rawMsgs, found := strings.Cut(rest, marker)
	if !found {
		return "", nil, false
	}
	id = strings.TrimSpace(id)
	rawMsgs = strings.TrimSpace(rawMsgs)
	if rawMsgs == "" {
		return id, nil, true
	}
	v, ok := decodeJSONUseNumber([]byte("[" + rawMsgs + "]"))
	if !ok {
		return "", nil, false
	}
	arr, ok := v.([]any)
	return id, arr, ok
}

func cleanMongoCommandMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	_, hasStartTx := in["startTransaction"]
	_, hasAutocommit := in["autocommit"]
	isTxStmt := hasStartTx || hasAutocommit
	for k, v := range in {
		if _, skip := appStartMongoWireMetaKeys[k]; skip {
			continue
		}
		if k == "readConcern" {
			if isTxStmt {
				continue
			}
			if rc, ok := v.(map[string]any); ok {
				rcCopy := make(map[string]any, len(rc))
				for rk, rv := range rc {
					if rk == "afterClusterTime" {
						continue
					}
					rcCopy[rk] = rv
				}
				if len(rcCopy) == 0 {
					continue
				}
				out[k] = rcCopy
				continue
			}
		}
		out[k] = v
	}
	return out
}

var appStartMongoCommands = []string{
	"findAndModify", "aggregate", "mapReduce", "explain",
	"find", "insert", "update", "delete", "count", "distinct",
	"createIndexes", "dropIndexes", "listIndexes", "listCollections",
	"create", "drop", "bulkWrite",
}

func extractMongoOpAndCollection(cmd map[string]any) (string, string) {
	for _, op := range appStartMongoCommands {
		if v, ok := cmd[op]; ok {
			if coll, ok := v.(string); ok && coll != "" {
				return op, coll
			}
		}
	}
	return "", ""
}

// appStartNextField propagates the enclosing domain field name across
// MongoDB query/update operators (e.g. claimedAt.$lte -> "claimedAt",
// update.$set.claimedAt -> "claimedAt") while replacing it whenever a
// non-operator field name is entered (e.g. account_id -> "account_id").
func appStartNextField(curField, key string) string {
	if strings.HasPrefix(key, "$") {
		return curField
	}
	return key
}

func mongoValuesMatchWithClock(fieldName string, recVal, liveVal any, opts dynamicval.Options) bool {
	recStr, recIsDate, recIsNum, okRec := unwrapMongoScalar(recVal)
	liveStr, liveIsDate, liveIsNum, okLive := unwrapMongoScalar(liveVal)
	if okRec || okLive {
		if !okRec || !okLive {
			return false
		}
		if recIsDate != liveIsDate || recIsNum != liveIsNum {
			return false
		}
		if recStr == liveStr {
			return true
		}
		return appStartTimeDriftMatches(fieldName, recStr, liveStr, opts)
	}
	switch va := recVal.(type) {
	case nil:
		return liveVal == nil
	case bool:
		vb, ok := liveVal.(bool)
		return ok && va == vb
	case map[string]any:
		vb, ok := liveVal.(map[string]any)
		if !ok || len(va) != len(vb) {
			return false
		}
		for k, av := range va {
			bv, exists := vb[k]
			if !exists {
				return false
			}
			if !mongoValuesMatchWithClock(appStartNextField(fieldName, k), av, bv, opts) {
				return false
			}
		}
		return true
	case []any:
		vb, ok := liveVal.([]any)
		if !ok || len(va) != len(vb) {
			return false
		}
		for i := range va {
			if !mongoValuesMatchWithClock(fieldName, va[i], vb[i], opts) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

// appStartTimeDriftMatches delegates differing scalar values strictly to the
// shared dynamicval judge and accepts ONLY a measured timestamp (KindTimestamp).
// Non-time numbers (e.g. 10-digit account_id/phone/tenant_id), words, UUIDs,
// and static historical dates are rejected.
func appStartTimeDriftMatches(fieldName, recStr, liveStr string, opts dynamicval.Options) bool {
	if recStr == liveStr {
		return true
	}
	if opts.RecordedAt.IsZero() {
		return false
	}
	v, kind, _ := dynamicval.MatchFieldValueVerdict(fieldName, recStr, liveStr, opts)
	return v == dynamicval.VerdictAppMinted && kind == dynamicval.KindTimestamp
}

// unwrapMongoScalar normalizes JSON scalars and Mongo Extended JSON scalar
// wrappers ($numberInt, $numberLong, $numberDouble, $numberDecimal, $date)
// into a canonical string plus type flags so the shared dynamicval judge can
// evaluate time drift without field-blind numeric heuristics.
func unwrapMongoScalar(v any) (val string, isDate bool, isNum bool, ok bool) {
	switch x := v.(type) {
	case string:
		return x, false, false, true
	case json.Number:
		return normalizeJSONNumber(x), false, true, true
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64), false, true, true
	case int64:
		return strconv.FormatInt(x, 10), false, true, true
	case map[string]any:
		if len(x) != 1 {
			return "", false, false, false
		}
		if rawDate, has := x["$date"]; has {
			iso, parsed := extractMongoDateRFC3339(rawDate)
			if !parsed {
				return "", false, false, false
			}
			return iso, true, false, true
		}
		for _, nk := range []string{"$numberInt", "$numberLong", "$numberDouble", "$numberDecimal"} {
			if raw, has := x[nk]; has {
				switch s := raw.(type) {
				case string:
					return normalizeJSONNumber(json.Number(strings.TrimSpace(s))), false, true, true
				case json.Number:
					return normalizeJSONNumber(s), false, true, true
				case float64:
					return strconv.FormatFloat(s, 'g', -1, 64), false, true, true
				}
			}
		}
	}
	return "", false, false, false
}

func normalizeJSONNumber(n json.Number) string {
	s := strings.TrimSpace(n.String())
	if i, err := strconv.ParseInt(s, 10, 64); err == nil {
		return strconv.FormatInt(i, 10)
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return strconv.FormatFloat(f, 'g', -1, 64)
	}
	return s
}

func extractMongoDateRFC3339(raw any) (string, bool) {
	switch d := raw.(type) {
	case string:
		t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(d))
		if err != nil {
			return "", false
		}
		return t.UTC().Format(time.RFC3339Nano), true
	case json.Number:
		ms, err := d.Int64()
		if err != nil {
			return "", false
		}
		return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano), true
	case float64:
		return time.UnixMilli(int64(d)).UTC().Format(time.RFC3339Nano), true
	case map[string]any:
		if len(d) == 1 {
			if nl, has := d["$numberLong"]; has {
				switch v := nl.(type) {
				case string:
					ms, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
					if err != nil {
						return "", false
					}
					return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano), true
				case json.Number:
					ms, err := v.Int64()
					if err != nil {
						return "", false
					}
					return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano), true
				}
			}
		}
	}
	return "", false
}

func isAppStartCredentialHeader(lowerKey string) bool {
	switch lowerKey {
	case "authorization", "proxy-authorization", "cookie",
		"x-api-key", "api-key", "x-auth-token", "x-access-token",
		"x-amz-security-token", "x-amz-credential":
		return true
	}
	return false
}

func isAppStartLoginOrCredHeader(lowerKey string) bool {
	return models.IsLoginWallHeader(lowerKey) || isAppStartCredentialHeader(lowerKey)
}

func appStartHiddenHTTPMatches(r *models.MockMismatchReport, rec *models.Mock, opts dynamicval.Options) bool {
	if rec.Spec.HTTPReq == nil {
		return false
	}
	method, target, ok := parseHTTPMismatchSummary(r.ActualSummary)
	if !ok || !strings.EqualFold(method, string(rec.Spec.HTTPReq.Method)) {
		return false
	}
	if !httpTargetsMatch(target, rec.Spec.HTTPReq.URL, opts) {
		return false
	}
	if !httpAuthHeadersMatch(r, rec.Spec.HTTPReq.Header) {
		return false
	}
	return httpBodiesMatch(r, rec.Spec.HTTPReq.Body, opts)
}

func appStartHiddenHTTP2Matches(r *models.MockMismatchReport, rec *models.Mock, opts dynamicval.Options) bool {
	if rec.Spec.HTTP2Req == nil {
		return false
	}
	method, target, ok := parseHTTPMismatchSummary(r.ActualSummary)
	if !ok || !strings.EqualFold(method, string(rec.Spec.HTTP2Req.Method)) {
		return false
	}
	if !httpTargetsMatch(target, rec.Spec.HTTP2Req.URL, opts) {
		return false
	}
	if !httpAuthHeadersMatch(r, rec.Spec.HTTP2Req.Headers) {
		return false
	}
	return httpBodiesMatch(r, rec.Spec.HTTP2Req.Body, opts)
}

func parseHTTPMismatchSummary(summary string) (method, target string, ok bool) {
	s := strings.TrimSpace(summary)
	m, rest, found := strings.Cut(s, " ")
	if !found {
		return "", "", false
	}
	m = strings.TrimSpace(m)
	rest = strings.TrimSpace(rest)
	if m == "" || rest == "" {
		return "", "", false
	}
	if idx := strings.IndexByte(rest, ' '); idx >= 0 {
		rest = rest[:idx]
	}
	return m, rest, true
}

func httpTargetsMatch(liveTarget, recRaw string, opts dynamicval.Options) bool {
	lu, errL := url.Parse(strings.TrimSpace(liveTarget))
	ru, errR := url.Parse(strings.TrimSpace(recRaw))
	if errL != nil || errR != nil {
		return false
	}
	if lu.Path != ru.Path {
		return false
	}
	lq, rq := lu.Query(), ru.Query()
	if len(lq) != len(rq) {
		return false
	}
	for k, lv := range lq {
		rv, exists := rq[k]
		if !exists || len(lv) != len(rv) {
			return false
		}
		for i := range lv {
			if lv[i] == rv[i] {
				continue
			}
			if appStartTimeDriftMatches(k, rv[i], lv[i], opts) {
				continue
			}
			return false
		}
	}
	return true
}

func httpAuthHeadersMatch(r *models.MockMismatchReport, recHeaders map[string]string) bool {
	// Fail closed when live HTTP headers cannot be extracted from ReceivedReq
	// so an unverified live call (e.g. carrying an auth/tenant header when
	// ReceivedReq was not rendered) can never bypass login isolation.
	liveHeaders, ok := extractLiveHTTPHeaders(r)
	if !ok {
		return false
	}
	recNorm := collectAppStartLoginHeaders(recHeaders)
	liveNorm := collectAppStartLoginHeaders(liveHeaders)
	if len(recNorm) != len(liveNorm) {
		return false
	}
	for lk, rv := range recNorm {
		lv, exists := liveNorm[lk]
		if !exists || rv != lv {
			return false
		}
	}
	return true
}

func collectAppStartLoginHeaders(h map[string]string) map[string]string {
	var out map[string]string
	for k, v := range h {
		lk := strings.ToLower(strings.TrimSpace(k))
		if !isAppStartLoginOrCredHeader(lk) {
			continue
		}
		val := strings.TrimSpace(v)
		if models.IsLoginWallHeader(lk) {
			val = models.NormalizeLoginWallValue(lk, val)
		}
		if out == nil {
			out = make(map[string]string, 4)
		}
		out[lk] = val
	}
	return out
}

func extractLiveHTTPHeaders(r *models.MockMismatchReport) (map[string]string, bool) {
	if r == nil {
		return nil, false
	}
	raw := strings.TrimSpace(r.ReceivedReq)
	if raw == "" {
		return nil, false
	}
	if strings.HasPrefix(raw, "{") {
		var obj map[string]any
		if err := json.Unmarshal([]byte(raw), &obj); err == nil {
			if hm, ok := obj["header"].(map[string]any); ok {
				out := make(map[string]string, len(hm))
				for k, v := range hm {
					if s, ok := v.(string); ok {
						out[k] = s
					}
				}
				return out, true
			}
			if hm, ok := obj["headers"].(map[string]any); ok {
				out := make(map[string]string, len(hm))
				for k, v := range hm {
					if s, ok := v.(string); ok {
						out[k] = s
					}
				}
				return out, true
			}
		}
		return nil, false
	}
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	head, _, _ := strings.Cut(norm, "\n\n")
	lines := strings.Split(head, "\n")
	if len(lines) == 0 {
		return nil, false
	}
	out := make(map[string]string)
	sawRequestOrHeader := false
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			break
		}
		if i == 0 && strings.Contains(trimmed, " HTTP/") {
			sawRequestOrHeader = true
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		sawRequestOrHeader = true
		out[http.CanonicalHeaderKey(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	return out, sawRequestOrHeader
}

func extractLiveHTTPBody(r *models.MockMismatchReport) string {
	if r == nil {
		return ""
	}
	if mb := strings.TrimSpace(r.MatchBody); mb != "" {
		return mb
	}
	raw := strings.TrimSpace(r.ReceivedReq)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "{") {
		var obj map[string]any
		if err := json.Unmarshal([]byte(raw), &obj); err == nil {
			if b, ok := obj["body"].(string); ok {
				return strings.TrimSpace(b)
			}
		}
		return ""
	}
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	if _, body, hasBody := strings.Cut(norm, "\n\n"); hasBody {
		return strings.TrimSpace(body)
	}
	return ""
}

func httpBodiesMatch(r *models.MockMismatchReport, recBody string, opts dynamicval.Options) bool {
	recBody = strings.TrimSpace(recBody)
	liveBody := extractLiveHTTPBody(r)
	if recBody == "" {
		return liveBody == ""
	}
	if liveBody == "" {
		return false
	}
	if liveBody == recBody {
		return true
	}
	rb, okRec := decodeJSONUseNumber([]byte(recBody))
	la, okLive := decodeJSONUseNumber([]byte(liveBody))
	if okRec && okLive {
		return mongoValuesMatchWithClock("", rb, la, opts)
	}
	return false
}
