package http

import (
	"encoding/json"
	"fmt"
	"mime"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"go.keploy.io/server/v3/pkg/agent/containerkey"
	"go.keploy.io/server/v3/pkg/models"
)

func init() {
	models.RegisterConcurrentKeys(models.HTTP, httpConcurrentKeys())
}

// httpConcurrentKeys returns models.ConcurrentKeys for models.HTTP so
// keploy record's full round and legacy migration can share HTTP mocks
// recorded while multiple tests' requests were open simultaneously and settle
// exact ownership without false greens or swapped answers.
func httpConcurrentKeys() models.ConcurrentKeys {
	return models.ConcurrentKeys{
		Statement: httpConcurrentStatement,
		Request:   httpConcurrentRequest,
		Answer:    httpConcurrentAnswer,
		Positions: httpConcurrentPositions,
		Shareable: httpConcurrentShareable,
		Describe:  httpConcurrentDescribe,
	}
}

func httpConcurrentShareable(m *models.Mock) (bool, string) {
	if m == nil || m.Spec.HTTPReq == nil {
		return false, "no HTTP request"
	}
	if m.IsProtocolPhase() || m.OutsideTestScopes() {
		return false, "outside test scopes"
	}
	if len(m.Spec.ReqBodyNoise) > 0 || len(m.Noise) > 0 {
		return false, "noise"
	}
	if len(m.Spec.Variables) > 0 {
		return false, "variables"
	}
	if len(m.Spec.Clocks) > 0 {
		return false, "clocks"
	}
	if len(m.Spec.Correlations) > 0 {
		return false, "correlations"
	}
	return true, ""
}

func httpConcurrentDest(m *models.Mock) string {
	if containerkey.RecordedContainer(m) && !containerkey.Default.RecordedAmbiguous(m) {
		if k, ok := containerkey.Recorded(m); ok && k != "" {
			return "container:" + k
		}
	}
	if host, ok := m.RecordedDestination(); ok {
		return strings.ToLower(strings.TrimSpace(host))
	}
	return ""
}

func parseHTTPConcurrentURL(raw string) (segments []string, query url.Values) {
	u, err := models.ParseRequestURL(raw)
	if err != nil || u == nil {
		path := raw
		if i := strings.IndexByte(path, '?'); i >= 0 {
			query, _ = url.ParseQuery(path[i+1:])
			path = path[:i]
		}
		return splitPathSegments(path), query
	}
	return splitPathSegments(u.Path), u.Query()
}

func splitPathSegments(path string) []string {
	trimmed := strings.Trim(path, "/")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "/")
}

func httpConcurrentStatement(m *models.Mock) (string, bool) {
	if m == nil || m.Spec.HTTPReq == nil {
		return "", false
	}
	method := strings.ToUpper(strings.TrimSpace(string(m.Spec.HTTPReq.Method)))
	if method == "" {
		return "", false
	}
	segs, _ := parseHTTPConcurrentURL(m.Spec.HTTPReq.URL)
	return fmt.Sprintf("%s|%s|%d", method, httpConcurrentDest(m), len(segs)), true
}

func isHTTPConcurrentPresenceExcusedHeader(lower string) bool {
	if lower == "host" || lower == "content-length" || lower == "transfer-encoding" || lower == "content-type" ||
		lower == "connection" || lower == "keep-alive" || lower == "accept-encoding" || lower == "user-agent" {
		return true
	}
	if _, ok := models.ProvenFlakyPresenceExcusedHeaderNoise()[lower]; ok {
		return true
	}
	return false
}

func isHTTPConcurrentValueOnlyHeader(lower string) bool {
	_, ok := models.ProvenFlakyValueOnlyHeaderNoise()[lower]
	return ok
}

func httpConcurrentMediaType(hdr map[string]string) string {
	for k, v := range hdr {
		if strings.EqualFold(k, "Content-Type") {
			mt, _, err := mime.ParseMediaType(v)
			if err == nil && mt != "" {
				return strings.ToLower(strings.TrimSpace(mt))
			}
			return strings.ToLower(strings.TrimSpace(v))
		}
	}
	return ""
}

func httpConcurrentPositions(m *models.Mock) map[string]string {
	out := map[string]string{}
	if m == nil || m.Spec.HTTPReq == nil {
		return out
	}
	req := m.Spec.HTTPReq
	segs, query := parseHTTPConcurrentURL(req.URL)
	for i, seg := range segs {
		out["url.path."+strconv.Itoa(i)] = seg
	}
	if len(query) > 0 {
		qKeys := make([]string, 0, len(query))
		for k := range query {
			qKeys = append(qKeys, k)
		}
		sort.Strings(qKeys)
		for _, k := range qKeys {
			vals := append([]string(nil), query[k]...)
			sort.Strings(vals)
			out["url.query."+k] = strings.Join(vals, "\x00")
		}
	}
	if len(req.URLParams) > 0 {
		pKeys := make([]string, 0, len(req.URLParams))
		for k := range req.URLParams {
			pKeys = append(pKeys, k)
		}
		sort.Strings(pKeys)
		for _, k := range pKeys {
			if _, exists := out["url.query."+k]; !exists {
				out["url.query."+k] = req.URLParams[k]
			}
		}
	}
	if mt := httpConcurrentMediaType(req.Header); mt != "" {
		out["content-type"] = mt
	}
	if len(req.Header) > 0 {
		hKeys := make([]string, 0, len(req.Header))
		lowerVals := make(map[string]string, len(req.Header))
		for k, v := range req.Header {
			lk := strings.ToLower(strings.TrimSpace(k))
			if lk == "" || isHTTPConcurrentPresenceExcusedHeader(lk) {
				continue
			}
			if isHTTPConcurrentValueOnlyHeader(lk) {
				// Presence matters; value rotates per request.
				if _, dup := lowerVals[lk]; !dup {
					hKeys = append(hKeys, lk)
				}
				lowerVals[lk] = "<present>"
				continue
			}
			if _, dup := lowerVals[lk]; !dup {
				hKeys = append(hKeys, lk)
				lowerVals[lk] = v
			} else {
				lowerVals[lk] += "," + v
			}
		}
		sort.Strings(hKeys)
		for _, lk := range hKeys {
			out["header."+lk] = lowerVals[lk]
		}
	}
	body := req.EffectiveBody()
	if body != "" {
		if !collectHTTPConcurrentJSONBody(body, out) {
			out["body"] = body
		}
	}
	return out
}

func collectHTTPConcurrentJSONBody(body string, out map[string]string) bool {
	trimmed := strings.TrimSpace(body)
	if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '[') {
		return false
	}
	var doc any
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		return false
	}
	walkHTTPConcurrentJSON("body", doc, out)
	return true
}

func walkHTTPConcurrentJSON(prefix string, v any, out map[string]string) {
	switch x := v.(type) {
	case map[string]any:
		if len(x) == 0 {
			out[prefix] = "{}"
			return
		}
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			walkHTTPConcurrentJSON(prefix+"."+k, x[k], out)
		}
	case []any:
		if len(x) == 0 {
			out[prefix] = "[]"
			return
		}
		for i, elem := range x {
			walkHTTPConcurrentJSON(prefix+"["+strconv.Itoa(i)+"]", elem, out)
		}
	case string:
		out[prefix] = "s:" + x
	case json.Number:
		out[prefix] = "n:" + x.String()
	case bool:
		out[prefix] = "b:" + strconv.FormatBool(x)
	case nil:
		out[prefix] = "null"
	default:
		out[prefix] = fmt.Sprint(x)
	}
}

func httpConcurrentRequest(m *models.Mock, excused []string) (string, bool) {
	stmt, ok := httpConcurrentStatement(m)
	if !ok {
		return "", false
	}
	ex := make(map[string]bool, len(excused))
	for _, k := range excused {
		ex[k] = true
	}
	pos := httpConcurrentPositions(m)
	keys := make([]string, 0, len(pos))
	for k := range pos {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(stmt)
	for _, k := range keys {
		b.WriteByte('\x00')
		b.WriteString(k)
		b.WriteByte('=')
		if ex[k] {
			b.WriteByte('*')
		} else {
			b.WriteString(pos[k])
		}
	}
	return b.String(), true
}

func httpConcurrentAnswer(m *models.Mock, echoes []string) (string, bool) {
	if m == nil || m.Spec.HTTPResp == nil {
		return "", false
	}
	resp := m.Spec.HTTPResp
	body := resp.EffectiveBody()
	pos := httpConcurrentPositions(m)
	if len(echoes) > 0 {
		for _, k := range echoes {
			if v := pos[k]; v != "" {
				// Strip JSON type prefix if present.
				if strings.HasPrefix(v, "s:") || strings.HasPrefix(v, "n:") || strings.HasPrefix(v, "b:") {
					v = v[2:]
				}
				if v != "" {
					body = strings.ReplaceAll(body, v, "<"+k+">")
				}
			}
		}
	}
	var b strings.Builder
	b.WriteString(strconv.Itoa(resp.StatusCode))
	if len(resp.Header) > 0 {
		hKeys := make([]string, 0, len(resp.Header))
		lowerVals := make(map[string]string, len(resp.Header))
		for k, v := range resp.Header {
			lk := strings.ToLower(strings.TrimSpace(k))
			if lk == "" || lk == "date" || lk == "content-length" || lk == "connection" || lk == "keep-alive" || lk == "transfer-encoding" {
				continue
			}
			if _, dup := lowerVals[lk]; !dup {
				hKeys = append(hKeys, lk)
				lowerVals[lk] = v
			} else {
				lowerVals[lk] += "," + v
			}
		}
		sort.Strings(hKeys)
		for _, lk := range hKeys {
			b.WriteByte('\x00')
			b.WriteString(lk)
			b.WriteByte('=')
			b.WriteString(lowerVals[lk])
		}
	}
	b.WriteByte('\x00')
	b.WriteString(body)
	return b.String(), true
}

func httpConcurrentDescribe(m *models.Mock) (string, string) {
	if m == nil || m.Spec.HTTPReq == nil {
		return "HTTP", ""
	}
	summary := models.MockSummaryFromSpec(m)
	if summary == "" {
		summary = strings.TrimSpace(string(m.Spec.HTTPReq.Method) + " " + m.Spec.HTTPReq.URL)
	}
	return "HTTP", summary
}
