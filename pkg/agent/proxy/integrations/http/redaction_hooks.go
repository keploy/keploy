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
	// live request body under redaction.
	Match(mock *models.Mock) bool
}

// StrictBodyMatcher assists strict structural body diffing when HTTP redaction
// hooks are registered, keeping pre-redacted/decoded live body state across
// leaf and field comparisons of a candidate.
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
// work on the matching hot path.
//
// Implementations must be deterministic, cheap, safe for concurrent use without
// locks held by the matcher, and must not call back into the matcher.
type HTTPRedactionHooks interface {
	// RedactURLPath returns the redacted escaped path for liveEscapedPath,
	// or ("", false) when unchanged or refused.
	RedactURLPath(liveEscapedPath string) (string, bool)

	// PreferHeaderMatches narrows a multi-candidate set in lax mode when one
	// or more candidates match the live request's redacted header values.
	// Returns candidates unchanged when no narrowing applies.
	PreferHeaderMatches(live http.Header, candidates []*models.Mock) []*models.Mock

	// HeaderValueMatches reports whether a differing recorded header value
	// recVal under lowercased header name matches liveVal via redaction.
	// recIsNoise reports whether recVal is listed in the recording's Mock.Noise.
	HeaderValueMatches(name, recVal, liveVal string, recIsNoise bool) bool

	// QueryParamMatches reports whether a differing single recorded query
	// parameter value recVal under name matches liveVal via redaction.
	// liveQuery must not be mutated.
	QueryParamMatches(liveQuery url.Values, name, recVal, liveVal string, mockNoise []string) bool

	// QueryValuesMatch reports whether multi-valued recorded query parameter
	// values recVals match liveVals one-to-one under name. mask, when non-nil,
	// normalizes values with URL noise patterns before raw-edge comparison.
	QueryValuesMatch(liveQuery url.Values, name string, recVals, liveVals []string, mask func(string) string, mockNoise []string) bool

	// MalformedRawQueryMatches compares two raw query strings where at least
	// one failed url.ParseQuery (for example, unescaped "%" or ";" separators).
	MalformedRawQueryMatches(recRaw, liveRaw string, liveQuery url.Values, mockNoise []string) bool

	// NewLiveBodyMatcher prepares per-request state once outside the candidate
	// loop for lax exact-body matching. Returning nil disables redacted body
	// matching for this request.
	NewLiveBodyMatcher(liveCT string, liveBody []byte) LiveBodyMatcher

	// LivePrintBypass reports whether strict mode's body-fingerprint bucket
	// lookup must be bypassed for (liveCT, liveBody).
	LivePrintBypass(liveCT string, liveBody []byte) bool

	// NewStrictBodyMatcher prepares per-comparison state for strict body
	// diffing of a recorded body against a live body.
	NewStrictBodyMatcher(recCT, liveCT string, recBody, liveBody []byte, mockNoise []string) StrictBodyMatcher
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

func samePathOrRedacted(mockURL, liveURL *url.URL) bool {
	if mockURL == nil || liveURL == nil {
		return mockURL == liveURL
	}
	if mockURL.Path == liveURL.Path {
		return true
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
