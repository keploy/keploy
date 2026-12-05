package http

import (
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/models"
)

// JSONPathStep identifies one step from a JSON document root to a leaf:
// Index < 0 addresses an object member by Key; Index >= 0 addresses an array
// element by Index.
type JSONPathStep struct {
	Key   string
	Index int
}

// LiveBodyMatcher holds per-request prepared state for lax exact-body matching
// against candidate recorded mocks without re-redacting or re-decoding the
// live request body per candidate.
type LiveBodyMatcher interface {
	// Match reports whether mock's recorded request body matches the prepared
	// live request body under redaction. Callers only invoke Match on mocks
	// where mock.HasRedactedBody() is true.
	Match(mock *models.Mock) bool
}

// TieredLiveBodyMatcher is an optional extension of LiveBodyMatcher for
// implementations that distinguish an exact redaction match (where redacting
// the live body reproduces mock's own recorded credential) from a rotating
// credential excuse. When implemented, lax body matching runs a first pass
// calling MatchExact so a caller's own recorded credential beats an earlier
// candidate's rotating excuse, and only falls back to Match when no candidate
// matches exactly.
type TieredLiveBodyMatcher interface {
	LiveBodyMatcher
	MatchExact(mock *models.Mock) bool
}

// StrictBodyMatcher assists strict structural body diffing when HTTP redaction
// hooks are registered, keeping pre-redacted/decoded live body state across
// leaf and field comparisons of a candidate. Callers only construct and invoke
// it on mocks carrying explicit body redaction marks in Mock.Redacted.
type StrictBodyMatcher interface {
	// WholeBodyMatches reports whether the entire live body matches the
	// recorded body after redaction (fast path before structural diffing, or
	// fallback for opaque bodies).
	WholeBodyMatches() bool

	// JSONLeafMatches reports whether differing recorded scalar rec matches
	// live scalar live at path within the JSON document (including nested JSON
	// strings and noise-listed value redaction).
	JSONLeafMatches(path []JSONPathStep, rec, live any) bool

	// FormFieldMatches reports whether differing recorded form values recVals
	// match liveVals for form field name.
	FormFieldMatches(name string, recVals, liveVals []string) bool

	// MultipartPartMatches reports whether differing recorded multipart part
	// index (partName, fileName, recData) matches liveData.
	MultipartPartMatches(index int, partName, fileName string, recData, liveData []byte) bool
}

// HTTPRedactionHooks is the optional hook surface registered by a build that
// redacts HTTP/1 request fields at record time (URL paths, query parameters,
// headers, and request bodies).
//
// Open-source builds leave this nil, incurring zero allocations and zero extra
// work on the matching hot path. Even when registered, callers ONLY invoke
// these hooks on mocks carrying the matching explicit position mark in
// Mock.Redacted — unmarked mocks (redaction off or legacy recordings) never
// trigger any hook call.
//
// Implementations must be deterministic, cheap, safe for concurrent use without
// locks held by the matcher, and must not call back into the matcher.
type HTTPRedactionHooks interface {
	// RedactURLPath returns the redacted escaped path for liveEscapedPath,
	// or ("", false) when unchanged or refused. Callers only invoke this when
	// a candidate mock carries models.RedactedURLPath.
	RedactURLPath(liveEscapedPath string) (string, bool)

	// PreferHeaderMatches narrows a multi-candidate set in lax mode when one
	// or more candidates match the live request's redacted header values.
	// Returns candidates unchanged when no narrowing applies. Callers only
	// invoke this when at least one candidate carries a redacted header mark.
	PreferHeaderMatches(live http.Header, candidates []*models.Mock) []*models.Mock

	// HeaderValueMatches reports whether a differing recorded header value
	// recVal under lowercased header name matches liveVal via redaction.
	// recIsNoise reports whether recVal is listed in the recording's Mock.Noise
	// or marked redacted. Callers only invoke this when the candidate mock
	// carries a matching header mark in Mock.Redacted.
	HeaderValueMatches(name, recVal, liveVal string, recIsNoise bool) bool

	// QueryParamMatches reports whether a differing single recorded query
	// parameter value recVal under name matches liveVal via redaction.
	// liveQuery must not be mutated. allowValRedact is true only when name
	// carries an exact query mark ("url.query.<name>" /
	// "rotating.url.query.<name>") and false when matching via a collapsed
	// container mark ("url.rawquery"). Callers only invoke this when the
	// candidate mock carries a matching query mark in Mock.Redacted.
	QueryParamMatches(liveQuery url.Values, name, recVal, liveVal string, mockNoise []string, allowValRedact bool) bool

	// QueryValuesMatch reports whether multi-valued recorded query parameter
	// values recVals match liveVals one-to-one under name. mask, when non-nil,
	// normalizes values with URL noise patterns before raw-edge comparison.
	// allowValRedact is true only when name carries an exact query mark
	// ("url.query.<name>" / "rotating.url.query.<name>") and false when
	// matching via a collapsed container mark ("url.rawquery"). Callers only
	// invoke this when the candidate mock carries a matching query mark in
	// Mock.Redacted.
	QueryValuesMatch(liveQuery url.Values, name string, recVals, liveVals []string, mask func(string) string, mockNoise []string, allowValRedact bool) bool

	// MalformedRawQueryMatches compares two raw query strings where at least
	// one failed url.ParseQuery (for example, unescaped "%" or ";" separators).
	// Callers only invoke this when the candidate mock carries
	// models.RedactedURLRawQuery.
	MalformedRawQueryMatches(recRaw, liveRaw string, liveQuery url.Values, mockNoise []string) bool

	// NewLiveBodyMatcher prepares per-request state once outside the candidate
	// loop for lax exact-body matching. Returning nil disables redacted body
	// matching for this request. Callers only invoke this when no raw
	// byte-equal match exists and at least one candidate carries a body mark
	// in Mock.Redacted.
	NewLiveBodyMatcher(liveCT string, liveBody []byte) LiveBodyMatcher

	// RedactBodyForPrint returns the redacted form of liveBody suitable for
	// strict body-fingerprint lookup, or ("", false) when unchanged or
	// inapplicable. Callers only invoke this lazily (at most once per request)
	// when a body bucket contains at least one mock with HasRedactedBody().
	RedactBodyForPrint(contentType string, liveBody []byte) (string, bool)

	// IsRotatingValue reports whether liveVal at position pos (for example
	// "header.x-amz-security-token", "body.token", "body.form.WebIdentityToken")
	// is a structurally valid rotating credential value. Callers only invoke
	// this when the candidate mock explicitly marks pos as rotating in
	// Mock.Redacted.
	IsRotatingValue(pos, liveVal string) bool

	// NewStrictBodyMatcher prepares per-comparison state for strict body
	// diffing of a recorded body against a live body. allowValRedact is true
	// only when the mock carries field-level body marks and false when it
	// carries the collapsed whole-body container mark ("body").
	// allowWholeValRedact is true when the mock carries "body.propagated" so
	// WholeBodyMatches can still match opaque non-structured bodies without
	// enabling leaf-level nameless value redaction on collapsed containers.
	// Callers only invoke this when the candidate mock carries a body mark in
	// Mock.Redacted.
	NewStrictBodyMatcher(recCT, liveCT string, recBody, liveBody []byte, mockNoise []string, allowValRedact, allowWholeValRedact bool) StrictBodyMatcher
}

// WholeBodyRedactedLeafExtractor is an optional extension to HTTPRedactionHooks
// implemented by enterprise to decode a recorded body carrying a collapsed
// whole-body mark ("body") and return the exact recorded values (and form
// "key=value" segments) of ONLY the leaves whose recorded value carries a
// redaction placeholder. When decoded is false (for example, an opaque text,
// XML, or binary body that cannot be decoded into structured leaves), callers
// must not excuse individual leaves or guess another recording.
type WholeBodyRedactedLeafExtractor interface {
	WholeBodyRedactedExactValues(mock *models.Mock, ct, recBody, liveBody string) (values []string, decoded bool)
}

func extractWholeBodyRedactedExactValues(m *models.Mock, ct, recBody, liveBody string) ([]string, bool) {
	hooks := loadHTTPRedactionHooks()
	if hooks == nil {
		return nil, false
	}
	ext, ok := hooks.(WholeBodyRedactedLeafExtractor)
	if !ok {
		return nil, false
	}
	return ext.WholeBodyRedactedExactValues(m, ct, recBody, liveBody)
}

var httpRedactionHooks atomic.Pointer[HTTPRedactionHooks]

// SetHTTPRedactionHooks registers h as the HTTP/1 matcher's redaction hook
// implementation, and nil clears it.
func SetHTTPRedactionHooks(h HTTPRedactionHooks) {
	if h == nil {
		httpRedactionHooks.Store(nil)
		return
	}
	httpRedactionHooks.Store(&h)
}

func loadHTTPRedactionHooks() HTTPRedactionHooks {
	p := httpRedactionHooks.Load()
	if p == nil {
		return nil
	}
	return *p
}

func hasAnyRedacted(mocks []*models.Mock) bool {
	for _, m := range mocks {
		if m.HasRedactions() {
			return true
		}
	}
	return false
}

func hasAnyRedactedHeader(mocks []*models.Mock) bool {
	for _, m := range mocks {
		if m.HasAnyRedactedHeader() {
			return true
		}
	}
	return false
}

func hasAnyRedactedBody(mocks []*models.Mock) bool {
	for _, m := range mocks {
		if m.HasRedactedBody() {
			return true
		}
	}
	return false
}

func liveEscapedPath(u *url.URL) string {
	if u == nil {
		return ""
	}
	return u.EscapedPath()
}

func unescapePathOrRaw(p string) string {
	if u, err := url.PathUnescape(p); err == nil {
		return u
	}
	return p
}

func escapedPathForHook(p string) string {
	for i := 0; i < len(p); i++ {
		c := p[i]
		if c <= 0x20 || c >= 0x7f || c == '?' || c == '#' {
			return (&url.URL{Path: p}).EscapedPath()
		}
	}
	return p
}

func redactedLivePath(liveEscapedPath string) (string, bool) {
	hooks := loadHTTPRedactionHooks()
	if hooks == nil {
		return "", false
	}
	red, ok := hooks.RedactURLPath(liveEscapedPath)
	if !ok || red == liveEscapedPath {
		return "", false
	}
	return red, true
}

func samePathOrRedactedForMock(m *models.Mock, mockURL, liveURL *url.URL) bool {
	if mockURL == nil || liveURL == nil {
		return mockURL == liveURL
	}
	if mockURL.Path == liveURL.Path {
		return true
	}
	if !m.HasRedactedURLPath() {
		return false
	}
	redEsc, ok := redactedLivePath(liveURL.EscapedPath())
	if !ok {
		return false
	}
	return redEsc == mockURL.EscapedPath() || unescapePathOrRaw(redEsc) == mockURL.Path
}

// isMalformedRawQuery reports whether raw is non-empty and fails
// url.ParseQuery (only possible when raw contains '%' or ';').
func isMalformedRawQuery(raw string) bool {
	if raw == "" || !strings.ContainsAny(raw, "%;") {
		return false
	}
	_, err := url.ParseQuery(raw)
	return err != nil
}
