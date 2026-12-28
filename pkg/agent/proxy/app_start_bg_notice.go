package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// matchesAppStartHiddenBackground reports whether a miss filed before the
// set's first test matches one of the set's later-pause background recordings
// that was hidden solely by IsAppStartHidden.
//
// The start rule itself stays untouched: no recording of a later pause is ever
// served at app start. This check runs only when recording the miss so a
// genuine later-pause background poll (same call and login, differing only in
// clock/epoch reads) is classified as a background notice (OutsideTestMisses)
// in both modes, while a start call recorded nowhere or only with another
// login stays Background=false and still fails the set under KEPLOY_PROVEN=1.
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
	if in := m.background.Load(); in != nil {
		for _, rec := range in.of(kind) {
			if rec.Mock == nil || !m.isAppStartHiddenIn(v, rec.Mock) {
				continue
			}
			if appStartHiddenBackgroundMatches(r, rec.Mock) {
				return true
			}
		}
	}
	if pw := m.activeExactPoolWindow(); pw.isActiveFor(m) && ExactPoolKeyPagedKind(kind) {
		matched := false
		pw.StreamBackgroundRecordingsByKeys(ctx, kind, nil, 64, func(name string) bool {
			return m.IsExplicitWorkerOrStartup(name)
		}, func(chunk []models.BackgroundRecording) bool {
			for _, rec := range chunk {
				if rec.Mock == nil || !m.isAppStartHiddenIn(v, rec.Mock) {
					continue
				}
				if appStartHiddenBackgroundMatches(r, rec.Mock) {
					matched = true
					return false
				}
			}
			return true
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

func appStartHiddenBackgroundMatches(r *models.MockMismatchReport, rec *models.Mock) bool {
	if r == nil || rec == nil {
		return false
	}
	if recDest := appStartMockDestination(rec); r.Destination != "" && recDest != "" {
		if !sameAppStartDestination(r.Destination, recDest) {
			return false
		}
	}
	switch rec.Kind {
	case models.Mongo:
		return appStartHiddenMongoMatches(r, rec)
	case models.HTTP:
		return appStartHiddenHTTPMatches(r, rec)
	case models.HTTP2:
		return appStartHiddenHTTP2Matches(r, rec)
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

func appStartHiddenMongoMatches(r *models.MockMismatchReport, rec *models.Mock) bool {
	if len(rec.Spec.MongoRequests) == 0 {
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
		if !mongoValuesMatchWithClock(liveClean, recClean) {
			return false
		}
		// Compare optional document sequences (docs / seqs) if present on either side.
		if !mongoOptionalSectionMatches(liveMap["docs"], recMap["docs"]) {
			return false
		}
		if !mongoOptionalSectionMatches(liveMap["seqs"], recMap["seqs"]) {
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
		return mongoValuesMatchWithClock(cleanMongoCommandMap(asMap(liveMap["query"])), cleanMongoCommandMap(asMap(recMap["query"])))
	}
	return false
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func mongoOptionalSectionMatches(a, b any) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return mongoValuesMatchWithClock(a, b)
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

func mongoValuesMatchWithClock(a, b any) bool {
	if na, isDateA, okA := unwrapMongoScalar(a); okA {
		nb, isDateB, okB := unwrapMongoScalar(b)
		if !okB {
			return false
		}
		if isDateA && isDateB {
			return true
		}
		if isDateA != isDateB {
			return false
		}
		return scalarsMatchWithClock(na, nb)
	}
	if _, _, okB := unwrapMongoScalar(b); okB {
		return false
	}
	switch va := a.(type) {
	case nil:
		return b == nil
	case bool:
		vb, ok := b.(bool)
		return ok && va == vb
	case map[string]any:
		vb, ok := b.(map[string]any)
		if !ok || len(va) != len(vb) {
			return false
		}
		for k, av := range va {
			bv, exists := vb[k]
			if !exists || !mongoValuesMatchWithClock(av, bv) {
				return false
			}
		}
		return true
	case []any:
		vb, ok := b.([]any)
		if !ok || len(va) != len(vb) {
			return false
		}
		for i := range va {
			if !mongoValuesMatchWithClock(va[i], vb[i]) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

// unwrapMongoScalar normalizes JSON scalars and Mongo Extended JSON scalar
// wrappers ($numberInt, $numberLong, $numberDouble, $numberDecimal, $date).
func unwrapMongoScalar(v any) (val any, isDate bool, ok bool) {
	switch x := v.(type) {
	case string:
		return x, isISO8601Timestamp(x), true
	case json.Number:
		return x, false, true
	case float64:
		return json.Number(strconv.FormatFloat(x, 'g', -1, 64)), false, true
	case int64:
		return json.Number(strconv.FormatInt(x, 10)), false, true
	case map[string]any:
		if len(x) != 1 {
			return nil, false, false
		}
		if _, has := x["$date"]; has {
			return nil, true, true
		}
		for _, nk := range []string{"$numberInt", "$numberLong", "$numberDouble", "$numberDecimal"} {
			if raw, has := x[nk]; has {
				switch s := raw.(type) {
				case string:
					return json.Number(s), false, true
				case json.Number:
					return s, false, true
				case float64:
					return json.Number(strconv.FormatFloat(s, 'g', -1, 64)), false, true
				}
			}
		}
	}
	return nil, false, false
}

func scalarsMatchWithClock(a, b any) bool {
	switch va := a.(type) {
	case string:
		vb, ok := b.(string)
		if !ok {
			return false
		}
		if va == vb {
			return true
		}
		return isISO8601Timestamp(va) && isISO8601Timestamp(vb)
	case json.Number:
		vb, ok := b.(json.Number)
		if !ok {
			return false
		}
		return numbersMatchWithEpoch(va, vb)
	default:
		return false
	}
}

func numbersMatchWithEpoch(a, b json.Number) bool {
	if a.String() == b.String() {
		return true
	}
	ia, errA := a.Int64()
	ib, errB := b.Int64()
	if errA == nil && errB == nil {
		if ia == ib {
			return true
		}
		ua := epochUnit(ia)
		return ua != 0 && ua == epochUnit(ib)
	}
	fa, errFA := a.Float64()
	fb, errFB := b.Float64()
	if errFA == nil && errFB == nil {
		if fa == fb {
			return true
		}
		if math.Trunc(fa) == fa && math.Trunc(fb) == fb {
			ua := epochUnit(int64(fa))
			return ua != 0 && ua == epochUnit(int64(fb))
		}
	}
	return false
}

// epochUnit classifies bare Unix epoch integers (2001-09-09 through 2100-01-01)
// by precision so only two epoch timestamps of the same unit may drift.
func epochUnit(n int64) int {
	switch {
	case n >= 1_000_000_000 && n <= 4_102_444_800:
		return 1 // seconds
	case n >= 1_000_000_000_000 && n <= 4_102_444_800_000:
		return 2 // milliseconds
	case n >= 1_000_000_000_000_000 && n <= 4_102_444_800_000_000:
		return 3 // microseconds
	default:
		return 0
	}
}

func isISO8601Timestamp(s string) bool {
	if len(s) < 20 || len(s) > 40 {
		return false
	}
	if _, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return true
	}
	return false
}

var appStartAuthHeaderNames = []string{
	"Authorization",
	"Proxy-Authorization",
	"Cookie",
	"X-Api-Key",
	"X-Auth-Token",
	"X-Session-Token",
	"X-User",
	"X-Tenant-Id",
}

func appStartHiddenHTTPMatches(r *models.MockMismatchReport, rec *models.Mock) bool {
	if rec.Spec.HTTPReq == nil {
		return false
	}
	method, target, ok := parseHTTPMismatchSummary(r.ActualSummary)
	if !ok || !strings.EqualFold(method, string(rec.Spec.HTTPReq.Method)) {
		return false
	}
	if !httpTargetsMatch(target, rec.Spec.HTTPReq.URL) {
		return false
	}
	if !httpAuthHeadersMatch(r, rec.Spec.HTTPReq.Header) {
		return false
	}
	return httpBodiesMatch(r, rec.Spec.HTTPReq.Body)
}

func appStartHiddenHTTP2Matches(r *models.MockMismatchReport, rec *models.Mock) bool {
	if rec.Spec.HTTP2Req == nil {
		return false
	}
	method, target, ok := parseHTTPMismatchSummary(r.ActualSummary)
	if !ok || !strings.EqualFold(method, string(rec.Spec.HTTP2Req.Method)) {
		return false
	}
	if !httpTargetsMatch(target, rec.Spec.HTTP2Req.URL) {
		return false
	}
	if !httpAuthHeadersMatch(r, rec.Spec.HTTP2Req.Headers) {
		return false
	}
	return httpBodiesMatch(r, rec.Spec.HTTP2Req.Body)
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

func httpTargetsMatch(liveTarget, recRaw string) bool {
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
			if isISO8601Timestamp(lv[i]) && isISO8601Timestamp(rv[i]) {
				continue
			}
			if numbersMatchWithEpoch(json.Number(lv[i]), json.Number(rv[i])) {
				continue
			}
			return false
		}
	}
	return true
}

func httpAuthHeadersMatch(r *models.MockMismatchReport, recHeaders map[string]string) bool {
	liveHeaders := extractLiveHTTPHeaders(r)
	for _, name := range appStartAuthHeaderNames {
		recVal, recHas := headerValueFold(recHeaders, name)
		liveVal, liveHas := headerValueFold(liveHeaders, name)
		if !recHas && !liveHas {
			continue
		}
		if !recHas || !liveHas || recVal != liveVal {
			return false
		}
	}
	return true
}

func headerValueFold(h map[string]string, name string) (string, bool) {
	for k, v := range h {
		if strings.EqualFold(k, name) {
			return strings.TrimSpace(v), true
		}
	}
	return "", false
}

func extractLiveHTTPHeaders(r *models.MockMismatchReport) map[string]string {
	if r == nil {
		return nil
	}
	raw := strings.TrimSpace(r.ReceivedReq)
	if raw == "" {
		return nil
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
				return out
			}
		}
	}
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	out := make(map[string]string)
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			break
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		out[http.CanonicalHeaderKey(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	return out
}

func httpBodiesMatch(r *models.MockMismatchReport, recBody string) bool {
	recBody = strings.TrimSpace(recBody)
	liveBody := strings.TrimSpace(r.MatchBody)
	if recBody == "" {
		return liveBody == ""
	}
	if liveBody == "" {
		return false
	}
	if liveBody == recBody {
		return true
	}
	la, okA := decodeJSONUseNumber([]byte(liveBody))
	rb, okB := decodeJSONUseNumber([]byte(recBody))
	if okA && okB {
		return mongoValuesMatchWithClock(la, rb)
	}
	return false
}
