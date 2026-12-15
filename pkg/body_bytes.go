package pkg

import "unicode/utf8"

// KeepBodyAsBytes reports whether a captured HTTP request body must be kept as
// its exact bytes (models.HTTPReq BodyRaw with BodyUndecoded) rather than as
// text: every body that is not UTF-8.
//
// Held as a string, every byte of a body that is not UTF-8 turns into U+FFFD
// wherever the test case is encoded as plain JSON, as on the agent's stream of
// test cases to the k8s-proxy (and the k8s-proxy's own stores after it), so
// the replay sends a different body. A gzip file uploaded as application/gzip
// (1F 8B 08 ...) was recorded as 1F EF BF BD 08 ... and replayed that way, and
// the app rightly refused it ("not valid gzip") (keploy/enterprise-ui#2331).
// Text in another charset (a Latin-1 post) lost its bytes the same way, so it
// is kept the same way: a request body is sent to the app at replay, never
// compared, and only its exact bytes replay it. body is the decoded body; the
// caller keeps the bytes as they came, still encoded when the request carried
// a Content-Encoding, since BodyUndecoded means wire bytes.
//
// It is not used for responses. The matcher compares a body kept as bytes
// only with another kept so (pkg/matcher/http), so a test case recorded
// before this change, whose answer is text, would fail against a live answer
// kept as bytes.
func KeepBodyAsBytes(body []byte) bool {
	return len(body) > 0 && !utf8.Valid(body)
}
