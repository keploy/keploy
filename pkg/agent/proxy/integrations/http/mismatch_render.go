package http

import (
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"net/http"
	"net/textproto"
	"net/url"
	"sort"
	"strings"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mismatch"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
)

// valueRedacted replaces sensitive/obfuscated values in the rendered requests.
const valueRedacted = mismatch.ValueRedacted

// isSensitiveHeader reports whether a header, query-param, or JSON body key
// looks like it carries a credential and should be redacted.
func isSensitiveHeader(name string) bool {
	return mismatch.IsSensitiveKey(name)
}

// looksLikeSecretValue reports whether a single header / query-param /
// JSON-scalar value is credential-shaped and must be redacted even when its key
// isn't on the denylist and the mock's noise config didn't cover it.
func looksLikeSecretValue(v string) bool {
	return mismatch.LooksLikeSecretValue(v)
}

// scrubSecretsInText replaces credential-shaped tokens embedded in free-form
// (opaque, non-JSON / non-form) body text with the redaction marker, leaving
// the surrounding structure intact so the diff stays useful.
func scrubSecretsInText(s string) string {
	return mismatch.ScrubSecretsInText(s)
}

// shouldRedactValue reports whether a bare scalar value matches one of the
// mock's noise patterns or is credential-shaped.
func (p redactedPlaces) shouldRedactValue(raw string) bool {
	return p.noisy(raw) || mismatch.LooksLikeSecretValue(raw)
}

// redactDiffValue redacts a single Expected or Actual field-diff side. For
// type_changed diffs rendered as "<type>: <value>", it inspects the bare value
// so obfuscator patterns anchored on the bare value (^...$) and secret-value
// backstops match cleanly without touching the type prefix.
func redactDiffValue(v string, isTypeChanged, sensitive bool, places redactedPlaces) string {
	return mismatch.RedactDiffValue(v, isTypeChanged, sensitive, places.shouldRedactValue)
}

// redactFieldDiffs redacts the Expected/Actual values of structured field diffs
// in place. Both values are redacted at a place the recording redacted
// (places: by the place, as the live value matches none of the recording's
// patterns), and a value is redacted when its path key looks sensitive, it
// matches the mock's noise patterns or it is credential-shaped. These diffs —
// and the one-line Diff string derived from them — are persisted into the
// report YAML and the platform API, so raw secrets must never reach them (the
// whole-request renders are sanitized separately).
//
// livePath is the call's escaped path, the one its "path" diff names decoded.
func redactFieldDiffs(diffs []models.MockFieldDiff, places redactedPlaces, livePath string) {
	for i := range diffs {
		places.redactDiff(&diffs[i], livePath)
		sensitive := isSensitiveHeader(diffs[i].Path)
		isTypeChanged := diffs[i].Kind == models.DiffKindTypeChanged
		diffs[i].Expected = redactDiffValue(diffs[i].Expected, isTypeChanged, sensitive, places)
		diffs[i].Actual = redactDiffValue(diffs[i].Actual, isTypeChanged, sensitive, places)
	}
}

// renderMockRequest renders the closest mock's recorded request for the LEFT
// side of the side-by-side diff: request line, sorted headers (sensitive /
// obfuscated values redacted), blank line, JSON-pretty body. mockNoise is the
// mock's Mock.Noise so obfuscated values stay redacted.
func renderMockRequest(mockReq *models.HTTPReq, mockNoise []string) string {
	if mockReq == nil {
		return ""
	}
	header := make(map[string]string, len(mockReq.Header))
	for k, v := range mockReq.Header {
		header[k] = v
	}
	places := placesFor(mockReq, mockNoise)
	path := mockURLPath(mockReq.URL)
	if _, err := parseRecordedURL(mockReq.URL); err == nil || places.urlUnread {
		// A URL that does not parse, at a mock that redacted something,
		// is redacted whole (decodedPath).
		path = places.decodedPath(places.recordedPath)
	}
	return renderRequestPreview(string(mockReq.Method), path, mockQueryString(mockReq), header, mockReq.Body, places)
}

// mockQueryString returns the mock's query string, mirroring the matcher's
// source-of-truth fallback: recorded URLParams when present, otherwise the
// query parsed from the full URL. Without the fallback, recordings that store
// the query only in URL would render a false URL difference vs the live request.
func mockQueryString(mockReq *models.HTTPReq) string {
	if len(mockReq.URLParams) > 0 {
		return urlParamsQuery(mockReq.URLParams)
	}
	if parsed, err := parseRecordedURL(mockReq.URL); err == nil {
		return parsed.RawQuery
	}
	return ""
}

// renderLiveRequest renders the live request for the RIGHT side, in the exact
// same format as renderMockRequest so the two line up in the diff. places are
// the closest mock's (redactedPlacesOf): the live value at each is redacted.
func renderLiveRequest(request *http.Request, body []byte, places redactedPlaces) string {
	if request == nil {
		return ""
	}
	header := make(map[string]string, len(request.Header))
	for k := range request.Header {
		header[k] = strings.Join(request.Header.Values(k), ", ")
	}
	return renderRequestPreview(request.Method, places.decodedPath(request.URL.EscapedPath()), request.URL.RawQuery, header, string(body), places)
}

// mockURLPath extracts just the path from a mock's URL (mocks store full URL
// strings); falls back to the raw string when it doesn't parse.
func mockURLPath(mockURL string) string {
	if parsed, err := parseRecordedURL(mockURL); err == nil {
		return parsed.Path
	}
	return mockURL
}

// urlParamsQuery renders a mock's recorded URLParams in canonical (sorted)
// query-string form so it lines up against the live request's query.
func urlParamsQuery(params map[string]string) string {
	if len(params) == 0 {
		return ""
	}
	vals := url.Values{}
	for k, v := range params {
		vals.Set(k, v)
	}
	return vals.Encode()
}

// Rendering bounds. The rendered requests are persisted into the report and
// held in the agent's bounded pending-error queue, so a single pathological
// value or body must not be able to bloat memory unbounded — cap them.
const (
	maxRenderValueLen = 256  // a single header / query value
	maxRenderBodyLen  = 4096 // the rendered body
)

// renderRequestPreview is the shared renderer behind both sides of the diff.
// Sensitive header/query/body values (by key name, by the place the recording
// redacted, or by the mock's noise patterns) are redacted before they ever
// land in a report, and every value and the body are length-capped.
func renderRequestPreview(method, path, rawQuery string, header map[string]string, body string, places redactedPlaces) string {

	var b strings.Builder
	target := path
	if rawQuery != "" {
		// Canonicalize so semantically equal queries render identically on
		// both sides, and redact sensitive / obfuscated parameter values so
		// credentials in the query string never reach the report.
		target += "?" + redactQuery(rawQuery, places.values, places.queryKey)
	}
	fmt.Fprintf(&b, "%s %s", method, target)

	var keys []string
	for k := range header {
		lk := strings.ToLower(k)
		// Skip keploy-internal and per-message framing headers — they differ
		// on every request without ever influencing matching, so showing them
		// would highlight rows that cannot be the cause of the miss.
		if strings.HasPrefix(lk, "keploy") || lk == "content-length" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := header[k]
		if isSensitiveHeader(k) || places.headers[strings.ToLower(k)] || places.noisy(v) || looksLikeSecretValue(v) {
			v = valueRedacted
		} else {
			v = truncateValue(v, maxRenderValueLen)
		}
		fmt.Fprintf(&b, "\n%s: %s", textproto.CanonicalMIMEHeaderKey(k), v)
	}
	if body != "" {
		fmt.Fprintf(&b, "\n\n%s", truncateValue(redactBody(body, headerValue(header, "content-type"), places), maxRenderBodyLen))
	}
	return b.String()
}

// headerValue does a case-insensitive lookup in a header map.
func headerValue(header map[string]string, name string) string {
	for k, v := range header {
		if strings.EqualFold(k, name) {
			return v
		}
	}
	return ""
}

// truncateValue rune-safely caps s, appending an ellipsis when it cuts,
// scanning at most max runes in O(max) time without allocating []rune(s).
func truncateValue(s string, max int) string {
	if len(s) <= max {
		return s
	}
	runes := 0
	for i := range s {
		if runes == max {
			return s[:i] + "…(truncated)"
		}
		runes++
	}
	return s
}

// redactQuery canonicalizes a query string and redacts parameter values whose
// key looks sensitive or the recording redacted (redacted), or whose value
// matches the mock's noise patterns. On a parse failure it fails
// closed — the raw query is never emitted, since it could carry credentials.
func redactQuery(rawQuery string, nc *util.NoiseChecker, redacted func(string) bool) string {
	vals, err := url.ParseQuery(rawQuery)
	if err != nil {
		return valueRedacted
	}
	for k, vs := range vals {
		for i, v := range vs {
			if isSensitiveHeader(k) || redacted(k) || (nc != nil && v != "" && nc.IsNoisy(v)) || looksLikeSecretValue(v) {
				vs[i] = valueRedacted
			} else {
				vs[i] = truncateValue(v, maxRenderValueLen)
			}
		}
	}
	return vals.Encode()
}

// redactBody redacts secret / obfuscated fields in a request body before it is
// rendered into a report. A body the recording redacted whole is redacted
// whole. JSON bodies are walked field-by-field — a value is redacted when its
// key looks sensitive or the recording redacted its place (regardless of its
// type), or the value matches the mock's noise patterns — and re-indented one
// field per line so line diffs align. Form-urlencoded and multipart bodies are
// redacted per field, the same way. When the recording redacted a field of
// its body, the call's body is read as the recording's was (redactFields), and
// one that does not read that way (JSON that does not parse, a multipart form
// cut short, another type) is redacted whole: the field's live value is in it,
// at a place that cannot be found. Other non-JSON bodies are redacted
// wholesale when they match a noise pattern, else returned as-is (the caller
// length-caps them).
func redactBody(body, contentType string, places redactedPlaces) string {
	if places.body {
		return valueRedacted
	}
	if len(places.fields) > 0 {
		if out, ok := places.redactFields(body, contentType); ok {
			return out
		}
		return valueRedacted
	}
	ct := strings.ToLower(contentType)
	// When no per-field redaction map applies, large bodies (> 256 KiB) are
	// rendered via bounded previews so a 16–64 MiB mismatch avoids full-DOM
	// unmarshaling or allocating tens of megabytes only to truncate to
	// maxRenderBodyLen, while still redacting sensitive values first.
	const maxFullRedactBodyBytes = 256 << 10
	if len(body) > maxFullRedactBodyBytes {
		if preview, ok := redactLargeJSONPreview(body, places, maxRenderBodyLen); ok {
			return preview
		}
		if strings.Contains(ct, "x-www-form-urlencoded") {
			return redactLargeFormPreview(body, places, maxRenderBodyLen)
		}
		if strings.Contains(ct, "multipart/") {
			if out, ok := places.redactMultipartBounded(body, contentType, maxRenderBodyLen); ok {
				return out
			}
		}
		if places.noisy(body) {
			return valueRedacted
		}
		// Scrub an extended window past the preview cut so a secret straddling
		// the cut boundary is redacted intact before truncation.
		cut := maxRenderBodyLen * 2
		ext := cut + 8<<10
		if ext > len(body) {
			ext = len(body)
		}
		prefix := body[:ext]
		if strings.Contains(prefix, "-----BEGIN ") && !strings.Contains(prefix, "-----END ") {
			return valueRedacted
		}
		return truncateValue(scrubSecretsInText(prefix), cut)
	}
	if pkg.IsJSON([]byte(body)) {
		var v interface{}
		if err := json.Unmarshal([]byte(body), &v); err != nil {
			return body
		}
		redactJSONValue(v, places, "")
		out, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			return body
		}
		return string(out)
	}
	if strings.Contains(ct, "x-www-form-urlencoded") {
		return redactQuery(body, places.values, places.field)
	}
	if strings.Contains(ct, "multipart/form-data") {
		if out, ok := places.redactMultipart(body, contentType); ok {
			return out
		}
	}
	if places.noisy(body) {
		return valueRedacted
	}
	// Opaque body (XML / SOAP / plain-text / proto / GraphQL): there's no field
	// structure to walk, so scrub credential-shaped tokens in place as a
	// backstop instead of emitting the body verbatim.
	return scrubSecretsInText(body)
}

// redactJSONValue walks a decoded JSON value in place, path its place in the
// body (redactedPlaces.fields' dialect). A sensitive key's value, and the
// value at a place the recording redacted, is redacted whatever its type
// (string, number, object, array); string scalars — in objects and arrays —
// are redacted when they match a noise pattern or are credential-shaped.
func redactJSONValue(v interface{}, places redactedPlaces, path string) {
	redactScalar := func(s string) bool { return places.noisy(s) || looksLikeSecretValue(s) }
	switch t := v.(type) {
	case map[string]interface{}:
		for k, val := range t {
			cp := jsonChildPath(path, k)
			if isSensitiveHeader(k) || places.field(cp) {
				t[k] = valueRedacted
				continue
			}
			if s, ok := val.(string); ok {
				if redactScalar(s) {
					t[k] = valueRedacted
				}
				continue
			}
			redactJSONValue(val, places, cp)
		}
	case []interface{}:
		ep := jsonElemPath(path)
		for i, val := range t {
			if places.field(ep) {
				t[i] = valueRedacted
				continue
			}
			if s, ok := val.(string); ok {
				if redactScalar(s) {
					t[i] = valueRedacted
				}
				continue
			}
			redactJSONValue(val, places, ep)
		}
	}
}

// redactLargeJSONPreview streams up to limit bytes of a large JSON body using
// jsontext.Decoder, writing 2-space-indented JSON while redacting sensitive
// keys and credential-shaped/noisy scalars (tested on the full string before
// any truncation) without decoding the full document into memory. Returns
// ("", false) if body does not begin like a JSON value or fails to tokenize.
func redactLargeJSONPreview(body string, places redactedPlaces, limit int) (string, bool) {
	trimmed := strings.TrimLeft(body, " \t\r\n")
	if trimmed == "" || (trimmed[0] != '{' && trimmed[0] != '[') {
		return "", false
	}
	dec := jsontext.NewDecoder(strings.NewReader(trimmed), jsontext.AllowInvalidUTF8(true), jsontext.AllowDuplicateNames(true))
	var out strings.Builder
	out.Grow(limit + 128)
	// Track whether the next token is an object key or value at each container depth.
	type frame struct {
		isObj       bool
		expectKey   bool
		needComma   bool
		redactValue bool
	}
	var stack []frame
	writeIndent := func(depth int) {
		out.WriteByte('\n')
		for i := 0; i < depth; i++ {
			out.WriteString("  ")
		}
	}
	writeQuoted := func(s string) {
		b, err := json.Marshal(s)
		if err != nil {
			out.WriteString(`"` + valueRedacted + `"`)
			return
		}
		out.Write(b)
	}
	for out.Len() < limit+64 {
		tok, err := dec.ReadToken()
		if err != nil {
			if err == io.EOF {
				return out.String(), out.Len() > 0
			}
			return "", false
		}
		k := tok.Kind()
		if k == '}' || k == ']' {
			if len(stack) == 0 {
				return "", false
			}
			hadItems := stack[len(stack)-1].needComma
			stack = stack[:len(stack)-1]
			if hadItems {
				writeIndent(len(stack))
			}
			out.WriteByte(byte(k))
			continue
		}
		var redactThis bool
		if n := len(stack); n > 0 {
			top := &stack[n-1]
			if top.isObj && top.expectKey {
				if top.needComma {
					out.WriteByte(',')
				}
				writeIndent(n)
				top.needComma = true
				top.expectKey = false
				key := tok.String()
				top.redactValue = isSensitiveHeader(key)
				if len(key) > limit {
					writeQuoted(truncateValue(key, limit))
				} else {
					writeQuoted(key)
				}
				out.WriteString(": ")
				continue
			}
			if top.isObj {
				redactThis = top.redactValue
				top.redactValue = false
				top.expectKey = true
			} else {
				if top.needComma {
					out.WriteByte(',')
				}
				writeIndent(n)
				top.needComma = true
			}
		}
		if redactThis {
			if k == '{' || k == '[' {
				// Skip the entire sensitive subtree without emitting it.
				depth := 1
				for depth > 0 {
					t2, err := dec.ReadToken()
					if err != nil {
						return valueRedacted, true
					}
					switch t2.Kind() {
					case '{', '[':
						depth++
					case '}', ']':
						depth--
					}
				}
			}
			writeQuoted(valueRedacted)
			continue
		}
		switch k {
		case '{':
			out.WriteByte('{')
			stack = append(stack, frame{isObj: true, expectKey: true})
		case '[':
			out.WriteByte('[')
			stack = append(stack, frame{isObj: false})
		case '"':
			s := tok.String()
			// Test the full string for secrets and noise before any truncation
			// so a token crossing the preview boundary is never partially emitted.
			if places.noisy(s) || looksLikeSecretValue(s) || !utf8.ValidString(s) {
				writeQuoted(valueRedacted)
			} else if len(s) > limit {
				writeQuoted(truncateValue(s, limit))
			} else {
				writeQuoted(s)
			}
		default:
			out.WriteString(tok.String())
		}
	}
	return out.String(), true
}

// redactLargeFormPreview streams &-delimited form pairs up to limit+64 bytes,
// testing each pair's full unescaped value for noise/secrets before any
// truncation so a secret crossing the preview cut is never emitted raw.
func redactLargeFormPreview(body string, places redactedPlaces, limit int) string {
	var out strings.Builder
	target := limit + 64
	out.Grow(target)
	rest := body
	first := true
	for len(rest) > 0 && out.Len() < target {
		var pair string
		if idx := strings.IndexByte(rest, '&'); idx >= 0 {
			pair = rest[:idx]
			rest = rest[idx+1:]
		} else {
			pair = rest
			rest = ""
		}
		if pair == "" {
			continue
		}
		rawKey, rawVal, hasEq := strings.Cut(pair, "=")
		key, kErr := url.QueryUnescape(rawKey)
		if kErr != nil {
			return valueRedacted
		}
		var val string
		if hasEq {
			var vErr error
			val, vErr = url.QueryUnescape(rawVal)
			if vErr != nil {
				return valueRedacted
			}
		}
		if !first {
			out.WriteByte('&')
		}
		first = false
		if !hasEq {
			if isSensitiveHeader(key) || places.field(key) || places.noisy(key) || looksLikeSecretValue(key) || scrubSecretsInText(key) != key || !utf8.ValidString(key) {
				out.WriteString(valueRedacted)
			} else if len(rawKey) > limit {
				out.WriteString(truncateValue(rawKey, limit))
			} else {
				out.WriteString(rawKey)
			}
			continue
		}
		if looksLikeSecretValue(key) || scrubSecretsInText(key) != key || !utf8.ValidString(key) {
			out.WriteString(valueRedacted)
		} else if len(rawKey) > limit {
			out.WriteString(truncateValue(rawKey, limit))
		} else {
			out.WriteString(rawKey)
		}
		out.WriteByte('=')
		if isSensitiveHeader(key) || places.field(key) || places.noisy(val) || looksLikeSecretValue(val) || scrubSecretsInText(val) != val || !utf8.ValidString(val) {
			out.WriteString(valueRedacted)
		} else if len(rawVal) > limit {
			out.WriteString(truncateValue(rawVal, limit))
		} else {
			out.WriteString(rawVal)
		}
	}
	return out.String()
}
