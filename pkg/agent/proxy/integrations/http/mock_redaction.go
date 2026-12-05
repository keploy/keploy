package http

import (
	"net/url"
	"slices"
	"strconv"
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/variables"
)

// mockHasRedactedValues reports whether m carries any legacy obfuscation
// patterns (Mock.Noise) or explicit redaction position marks (Mock.Redacted).
// O(1), zero allocations.
func mockHasRedactedValues(m *models.Mock) bool {
	return m != nil && (len(m.Noise) > 0 || m.HasRedactions())
}

// mockLegacyNoise returns m's legacy Mock.Noise slice (nil when m is nil or
// empty). Callers that need both legacy patterns and explicit Mock.Redacted
// positions should use mockRedactedExactValues or mockRedactedNoiseChecker.
func mockLegacyNoise(m *models.Mock) []string {
	if m == nil || len(m.Noise) == 0 {
		return nil
	}
	return m.Noise
}

// mockLegacyNoiseChecker returns a util.NoiseChecker for unmarked legacy
// recordings that rely on Mock.Noise. Returns nil immediately with zero
// allocations for unredacted mocks and for marked mocks (which use explicit
// redaction hooks during matching rather than blind Mock.Noise excuses).
func mockLegacyNoiseChecker(m *models.Mock) *util.NoiseChecker {
	if m == nil || m.HasRedactions() || len(m.Noise) == 0 {
		return nil
	}
	return util.NewNoiseChecker(m.Noise)
}

// mockRedactedExactValues returns the exact recorded string values at every
// position marked in Mock.Redacted without compiling them into regex patterns.
//
// For mocks without explicit redaction marks (!m.HasRedactions()) it returns
// nil immediately with zero allocations.
func mockRedactedExactValues(m *models.Mock) []string {
	return mockRedactedExactValuesForLiveBody(m, "")
}

func mockRedactedExactValuesForLiveBody(m *models.Mock, liveBody string) []string {
	if m == nil || !m.HasRedactions() {
		return nil
	}
	r := m.Spec.HTTPReq
	if r == nil {
		return nil
	}
	out := make([]string, 0, len(m.RedactedList()))
	seen := make(map[string]struct{}, len(m.RedactedList()))
	addExact := func(v string) {
		if v == "" {
			return
		}
		if _, ok := seen[v]; ok {
			return
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}

	lookup := models.NewRedactedLookup(m)
	if lookup.HasAnyRedactedHeader() {
		for k, v := range r.Header {
			if v != "" && lookup.HasRedactedHeader(k) {
				addExact(v)
			}
		}
	}

	if lookup.HasAnyRedactedQuery() {
		for k, v := range r.URLParams {
			if v == "" || !lookup.HasRedactedQuery(k) {
				continue
			}
			addExact(v)
			if strings.Contains(v, ", ") {
				for _, part := range strings.Split(v, ", ") {
					addExact(part)
				}
			}
		}
		if u, err := parseRecordedURL(r.URL); err == nil {
			for k, vs := range u.Query() {
				if !lookup.HasRedactedQuery(k) {
					continue
				}
				for _, v := range vs {
					addExact(v)
				}
			}
			if lookup.HasRedactedRawQuery() && u.RawQuery != "" {
				addExact(u.RawQuery)
			}
		}
	}

	if lookup.HasRedactedBody() {
		body := r.EffectiveBody()
		if body != "" {
			if lookup.HasWholeBodyMark() {
				// Under a collapsed whole-body mark ("body"), ask the optional
				// enterprise leaf extractor to decode the recorded body and
				// return ONLY the leaves whose recorded value carries a
				// redaction placeholder (never unmarked non-secret siblings).
				// When no extractor is registered or the body cannot be
				// decoded, emit only the whole recorded body so unmarked leaves
				// are never excused.
				if vals, decoded := extractWholeBodyRedactedExactValues(m, headerValue(r.Header, "Content-Type"), body, liveBody); decoded {
					for _, v := range vals {
						addExact(v)
					}
				} else {
					addExact(body)
				}
			} else {
				ct := headerValue(r.Header, "Content-Type")
				form := fieldsForm(ct)
				if form == bodyFormURLEncoded && variables.IsJSONDoc(body) {
					form = bodyJSON
				}
				extractForm := func() {
					for _, seg := range strings.Split(body, "&") {
						if seg == "" {
							continue
						}
						rawKey, rawVal, hasEq := strings.Cut(seg, "=")
						key, err := url.QueryUnescape(rawKey)
						if err != nil {
							key = rawKey
						}
						if !lookup.HasRedactedFormKey(key) {
							continue
						}
						// Emit both the raw "key=value" segment (read by form
						// drift/noise helpers) and the decoded value (read by
						// leaf-level learners and pattern checks).
						addExact(seg)
						if hasEq {
							val, err := url.QueryUnescape(rawVal)
							if err != nil {
								val = rawVal
							}
							addExact(val)
							addExact(url.QueryEscape(key) + "=" + url.QueryEscape(val))
						}
					}
				}
				switch form {
				case bodyFormURLEncoded:
					extractForm()
				case bodyMultipart:
					if parts, ok := multipartParts(ct, []byte(body)); ok {
						for _, part := range parts {
							if lookup.HasRedactedMultipartPart(part.name) {
								addExact(string(part.data))
							}
						}
					}
				default:
					if v, err := decodeJSONNumbers(body); err == nil {
						collectMarkedJSONValues(lookup, v, "", addExact)
					} else if looksLikeFormEncoded(body) {
						extractForm()
					}
				}
			}
		}
	}

	return out
}

func collectMarkedJSONValues(lookup *models.RedactedLookup, v any, dotPath string, add func(string)) {
	switch t := v.(type) {
	case map[string]any:
		for k, child := range t {
			cp := k
			if dotPath != "" {
				cp = dotPath + "." + k
			}
			collectMarkedJSONValues(lookup, child, cp, add)
		}
	case []any:
		for i, child := range t {
			cp := dotPath + "[" + strconv.Itoa(i) + "]"
			collectMarkedJSONValues(lookup, child, cp, add)
		}
	default:
		if dotPath != "" && lookup.HasRedactedBodyPath(dotPath) {
			add(scalarText(v))
		}
	}
}

// mockRedactedNoiseChecker builds a util.NoiseChecker covering both legacy
// Mock.Noise regex patterns and exact recorded values at explicit Mock.Redacted
// positions without compiling regular expressions for marked values. Returns
// nil immediately with zero allocations when m has neither.
func mockRedactedNoiseChecker(m *models.Mock) *util.NoiseChecker {
	return mockRedactedNoiseCheckerForLiveBody(m, "")
}

func mockRedactedNoiseCheckerForLiveBody(m *models.Mock, liveBody string) *util.NoiseChecker {
	if m == nil || (len(m.Noise) == 0 && !m.HasRedactions()) {
		return nil
	}
	return util.NewNoiseCheckerWithExact(m.Noise, mockRedactedExactValuesForLiveBody(m, liveBody))
}

// mockMarksLeaf reports whether m's explicit Mock.Redacted positions mark the
// leaf identified by exactPath or noisePath (in the learner's dialect:
// "header.<name>", "url.query.<name>", "url.path.<i>", "body.<path>", "body").
// O(1) false with zero allocations when m has no explicit redaction marks.
func mockMarksLeaf(m *models.Mock, exactPath, noisePath string) bool {
	if !m.HasRedactions() {
		return false
	}
	if mockMarksOneLeaf(m, exactPath) {
		return true
	}
	if noisePath != "" && noisePath != exactPath {
		return mockMarksOneLeaf(m, noisePath)
	}
	return false
}

func mockMarksOneLeaf(m *models.Mock, p string) bool {
	switch {
	case strings.HasPrefix(p, "header."):
		return m.HasRedactedHeader(strings.ToLower(p[len("header."):]))
	case strings.HasPrefix(p, "url.query."):
		return m.HasRedactedQuery(p[len("url.query."):])
	case p == "url.path" || strings.HasPrefix(p, "url.path."):
		return m.HasRedactedURLPath()
	case p == "body":
		return slices.Contains(m.RedactedList(), models.RedactedBody)
	case strings.HasPrefix(p, "body."):
		dot := p[len("body."):]
		return m.HasRedactedBodyPath(dot) || m.HasRedactedFormKey(dot) || m.HasRedactedMultipartPart(dot)
	case strings.HasPrefix(p, "body["):
		dot := p[len("body"):]
		return m.HasRedactedBodyPath(dot)
	default:
		return false
	}
}
