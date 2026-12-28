package pkg

import (
	"bytes"
	"mime"
	"strings"
	"unicode/utf8"
)

// KeepBodyAsBytes reports whether a captured HTTP request body must be kept as
// its exact bytes (models.HTTPReq BodyRaw with BodyUndecoded) rather than as
// text.
//
// Held as a string, every byte of a body that is not UTF-8 turns into U+FFFD
// wherever the test case is encoded as plain JSON, as on the agent's stream of
// test cases to the k8s-proxy (and the k8s-proxy's own stores after it), so
// the replay sends a different body. A gzip file uploaded as application/gzip
// (1F 8B 08 ...) was recorded as 1F EF BF BD 08 ... and replayed that way, and
// the app rightly refused it ("not valid gzip") (keploy/enterprise-ui#2331).
//
// Only a binary body is kept so: one that is not UTF-8 and either holds a NUL
// byte or is sent as a media type that is not text. Text in another charset
// (a Latin-1 form post) stays text, as before: what reads a request body as
// text reads Body alone, and would lose it. That is the secret encryption and
// obfuscation of a recording (keploy/enterprise pkg/secret, which seal a
// form's password by its key), keploy templatize, the binder of a client
// test's variables and the contract's schema. body is the decoded body; the
// caller keeps the bytes as they came, still encoded when the request carried
// a Content-Encoding, since BodyUndecoded means wire bytes.
//
// It is not used for responses. The matcher compares a body kept as bytes
// only with another kept so (pkg/matcher/http), so a test case recorded
// before this change, whose answer is text, would fail against a live answer
// kept as bytes.
func KeepBodyAsBytes(contentType string, body []byte) bool {
	if len(body) == 0 || utf8.Valid(body) {
		return false
	}
	if bytes.IndexByte(body, 0) >= 0 {
		return true
	}
	return !isTextMediaType(contentType)
}

// isTextMediaType reports whether contentType names a body meant to be read as
// text. An absent or unparseable type is taken as text: without a type, only
// a NUL byte says a body is binary.
func isTextMediaType(contentType string) bool {
	if strings.TrimSpace(contentType) == "" {
		return true
	}
	mt, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return true
	}
	mt = strings.ToLower(mt)
	switch {
	case strings.HasPrefix(mt, "text/"):
		return true
	case strings.HasSuffix(mt, "+json"), strings.HasSuffix(mt, "+xml"):
		return true
	}
	switch mt {
	case "application/json", "application/xml", "application/javascript", "application/x-javascript",
		"application/ecmascript", "application/x-www-form-urlencoded", "application/graphql",
		"application/x-ndjson", "application/yaml", "application/x-yaml", "application/sql":
		return true
	}
	return false
}
