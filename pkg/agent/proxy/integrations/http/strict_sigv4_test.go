package http

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap/zaptest"
)

// sigV4 is an AWS SigV4 Authorization header.
func sigV4(keyID, date, region, service, signedHeaders, signature string) string {
	return fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s/%s/%s/aws4_request, SignedHeaders=%s, Signature=%s", keyID, date, region, service, signedHeaders, signature)
}

// sig is a signature: 64 hex digits, distinct per n.
func sig(n int) string {
	sum := sha256.Sum256([]byte(fmt.Sprint(n)))
	return hex.EncodeToString(sum[:])
}

func hashOf(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

const signed = "host;x-amz-content-sha256;x-amz-date"

// awsCall is an S3 PUT signed at amzDate with auth, its payload's hash in
// x-amz-content-sha256.
func awsCall(auth, amzDate, payloadHash string) map[string]string {
	return map[string]string{"Authorization": auth, "X-Amz-Date": amzDate, "X-Amz-Content-Sha256": payloadHash}
}

// Under the switch an AWS SigV4 call is the recorded one when its
// Authorization's parts are, whatever its signature and signing time: the
// signature is over the request and the time it is made, so a replay's is
// never the recording's. Compared whole, every AWS SDK call missed.
func TestStrictSigV4SignatureAndSigningTimeMayDiffer(t *testing.T) {
	body := "hello"
	rec := recorded("put", "/bucket/key", awsCall(sigV4("AKID", "20261015", "us-east-1", "s3", signed, sig(1)), "20261015T101010Z", hashOf(body)), body)
	live := sent("/bucket/key", awsCall(sigV4("AKID", "20261015", "us-east-1", "s3", signed, sig(2)), "20261015T101533Z", hashOf(body)), body)
	if got, diag := strictMatch(t, live, nil, nil, nil, rec); got == nil {
		t.Fatalf("a call signed again was not served: differs %v", differs(diag))
	}
}

// Under the shared header rule Authorization is not a RequestMeaningHeader so a
// changed SigV4 credential scope serves rather than refusing when alone, while
// sigV4AuthorizationDiffs still compares each scope part by name.
func TestStrictSigV4ComparesTheCredentialScope(t *testing.T) {
	body := "hello"
	recAuth := sigV4("AKID", "20261015", "us-east-1", "s3", signed, sig(1))
	rec := recorded("put", "/bucket/key", awsCall(recAuth, "20261015T101010Z", hashOf(body)), body)
	for _, tc := range []struct {
		auth string
		want string
	}{
		{sigV4("AKID", "20261015", "eu-west-1", "s3", signed, sig(2)), "header.authorization.region"},
		{sigV4("AKID", "20261015", "us-east-1", "sqs", signed, sig(2)), "header.authorization.service"},
		{strings.Replace(sigV4("AKID", "20261015", "us-east-1", "s3", signed, sig(2)), "aws4_request", "aws5_request", 1), "header.authorization.terminator"},
		{sigV4("AKID", "20261015", "us-east-1", "s3", "host;x-amz-date", sig(2)), "header.authorization.signed_headers"},
	} {
		live := sent("/bucket/key", awsCall(tc.auth, "20261015T101533Z", hashOf(body)), body)
		if got, diag := strictMatch(t, live, nil, nil, nil, rec); got == nil {
			t.Fatalf("%s: a changed Authorization value was refused: differs %v", tc.want, differs(diag))
		}
		parts, ok := sigV4AuthorizationDiffs(recAuth, tc.auth)
		if !ok || len(parts) != 1 || parts[0].diff.Path != tc.want {
			t.Fatalf("%s: sigV4AuthorizationDiffs ok=%v parts=%+v", tc.want, ok, parts)
		}
	}
}

// The access key id and the date are never compared (founder ruling on
// SF-3): a replay runs with the credentials of where it runs, a CI's, not
// the recording machine's, and on the day it runs, whatever its signing time
// says. Compared, every replay with other AWS credentials or on another day
// missed.
func TestStrictSigV4NeverComparesTheAccessKeyOrTheDate(t *testing.T) {
	body := "hello"
	auth := func(key, date string, n int) string { return sigV4(key, date, "us-east-1", "s3", signed, sig(n)) }
	rec := recorded("put", "/bucket/key", awsCall(auth("AKID", "20261015", 1), "20261015T235959Z", hashOf(body)), body)
	for _, tc := range []struct {
		name string
		live map[string]string
	}{
		{"other credentials", awsCall(auth("CIKEY", "20261015", 2), "20261015T101533Z", hashOf(body))},
		{"another day", awsCall(auth("AKID", "20261023", 2), "20261023T081500Z", hashOf(body))},
		{"a date that is not its signing day", awsCall(auth("AKID", "20261016", 2), "20261015T101010Z", hashOf(body))},
		{"no signing time", map[string]string{"Authorization": auth("AKID", "20261016", 2), "X-Amz-Content-Sha256": hashOf(body)}},
		{"other credentials on another day", awsCall(auth("CIKEY", "20261101", 2), "20261101T120000Z", hashOf(body))},
	} {
		if got, diag := strictMatch(t, sent("/bucket/key", tc.live, body), nil, nil, nil, rec); got == nil {
			t.Fatalf("%s: not served: differs %v", tc.name, differs(diag))
		}
	}
	// A request dated by its Date header, the same.
	byDate := recorded("put", "/bucket/key", map[string]string{"Authorization": auth("AKID", "20261015", 1), "Date": "Thu, 15 Oct 2026 10:10:10 GMT"}, body)
	if got, diag := strictMatch(t, sent("/bucket/key", map[string]string{"Authorization": auth("CIKEY", "20261016", 2), "Date": "Fri, 16 Oct 2026 08:00:00 GMT"}, body), nil, nil, nil, byDate); got == nil {
		t.Fatalf("a call dated by its Date header was not served: differs %v", differs(diag))
	}
}

// Under the shared header rule Authorization is not a RequestMeaningHeader:
// non-SigV4 Authorization values rank candidates (exact match first) rather
// than refusing when alone, while sigV4AuthorizationDiffs still returns ok=false.
func TestStrictSigV4ComparesAnythingElseWhole(t *testing.T) {
	for _, tc := range []struct{ name, rec, live string }{
		{"bearer", "Bearer token-1", "Bearer token-2"},
		{"sigv4a", strings.Replace(sigV4("AKID", "20261015", "us-east-1", "s3", signed, sig(1)), sigV4Algorithm, "AWS4-ECDSA-P256-SHA256", 1), strings.Replace(sigV4("AKID", "20261015", "us-east-1", "s3", signed, sig(2)), sigV4Algorithm, "AWS4-ECDSA-P256-SHA256", 1)},
		{"short signature", strings.Replace(sigV4("AKID", "20261015", "us-east-1", "s3", signed, sig(1)), sig(1), "abc", 1), sigV4("AKID", "20261015", "us-east-1", "s3", signed, sig(2))},
		{"another field", sigV4("AKID", "20261015", "us-east-1", "s3", signed, sig(1)) + ", Extra=1", sigV4("AKID", "20261015", "us-east-1", "s3", signed, sig(2)) + ", Extra=1"},
		{"a scope of four parts", strings.Replace(sigV4("AKID", "20261015", "us-east-1", "s3", signed, sig(1)), "/aws4_request", "", 1), strings.Replace(sigV4("AKID", "20261015", "us-east-1", "s3", signed, sig(2)), "/aws4_request", "", 1)},
		{"two lines", sigV4("AKID", "20261015", "us-east-1", "s3", signed, sig(1)), sigV4("AKID", "20261015", "us-east-1", "s3", signed, sig(2)) + "\n" + sigV4("AKID", "20261015", "us-east-1", "s3", signed, sig(3))},
		{"another scheme live", sigV4("AKID", "20261015", "us-east-1", "s3", signed, sig(1)), "Bearer token"},
	} {
		rec := recorded("m", "/bucket/key", map[string]string{"Authorization": tc.rec, "X-Amz-Date": "20261015T101010Z"}, "")
		live := sent("/bucket/key", map[string]string{"X-Amz-Date": "20261015T101533Z"}, "")
		for _, line := range strings.Split(tc.live, "\n") {
			live.header.Add("Authorization", line)
		}
		if got, diag := strictMatch(t, live, nil, nil, nil, rec); got == nil {
			t.Fatalf("%s: a changed Authorization value was refused: differs %v", tc.name, differs(diag))
		}
		if _, ok := sigV4AuthorizationDiffs(tc.rec, strings.ReplaceAll(tc.live, "\n", ",")); ok {
			t.Fatalf("%s: parsed as SigV4 unexpectedly", tc.name)
		}
	}
	// Exact Authorization ranks ahead of a differing one.
	r1 := recorded("m1", "/bucket/key", map[string]string{"Authorization": "Bearer token-1"}, "")
	r2 := recorded("m2", "/bucket/key", map[string]string{"Authorization": "Bearer token-2"}, "")
	if got, _ := strictMatch(t, sent("/bucket/key", map[string]string{"Authorization": "Bearer token-2"}, ""), nil, nil, nil, r1, r2); got == nil || got.Name != "m2" {
		t.Fatalf("exact Authorization ranking: served %v, want m2", got)
	}
}

// Under the shared header rule x-amz-content-sha256 is not a RequestMeaningHeader:
// a changed payload hash ranks candidates rather than refusing when alone.
func TestStrictSigV4ThePayloadHashIsTheBodys(t *testing.T) {
	auth := func(n int) string { return sigV4("AKID", "20261015", "us-east-1", "s3", signed, sig(n)) }
	call := func(n int, hash, body string) *req {
		h := awsCall(auth(n), "20261015T101533Z", hash)
		h["Content-Type"] = "application/json"
		return sent("/bucket/key", h, body)
	}
	recBody := `{"id":"a-1","n":1}`
	rec := recorded("put", "/bucket/key", awsCall(auth(1), "20261015T101010Z", hashOf(recBody)), recBody)
	rec.Spec.HTTPReq.Header["Content-Type"] = "application/json"

	// A learned field changed the body, and with it its hash.
	learned := *rec
	learned.Spec.ReqBodyNoise = map[string][]string{"body.id": {}}
	liveBody := `{"id":"b-2","n":1}`
	if got, diag := strictMatch(t, call(2, hashOf(liveBody), liveBody), nil, nil, nil, &learned); got == nil {
		t.Fatalf("the hash of a body keploy excuses was not served: differs %v", differs(diag))
	}
	// Under the shared header rule, a differing x-amz-content-sha256 does not refuse when alone.
	if got, diag := strictMatch(t, call(2, hashOf("something else"), recBody), nil, nil, nil, rec); got == nil {
		t.Fatalf("a differing x-amz-content-sha256 was refused under the shared header rule: differs %v", differs(diag))
	}
	// The recorded literal.
	unsigned := recorded("put", "/bucket/key", awsCall(auth(1), "20261015T101010Z", "UNSIGNED-PAYLOAD"), recBody)
	unsigned.Spec.HTTPReq.Header["Content-Type"] = "application/json"
	if got, diag := strictMatch(t, call(2, "UNSIGNED-PAYLOAD", recBody), nil, nil, nil, unsigned); got == nil {
		t.Fatalf("UNSIGNED-PAYLOAD was not served: differs %v", differs(diag))
	}
	if got, diag := strictMatch(t, call(2, hashOf(recBody), recBody), nil, nil, nil, unsigned); got == nil {
		t.Fatalf("a hash for UNSIGNED-PAYLOAD was refused under the shared header rule: differs %v", differs(diag))
	}

	// It is a hash of the body as sent, before keploy undoes its encoding.
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	_, _ = w.Write([]byte(recBody))
	_ = w.Close()
	encoded := call(2, hashOf(gz.String()), recBody)
	encoded.encoded = gz.Bytes()
	if got, diag := strictMatch(t, encoded, nil, nil, nil, rec); got == nil {
		t.Fatalf("the hash of an encoded body was not served: differs %v", differs(diag))
	}
}

// presigned is a SigV4 presigned URL's query for a GET of /bucket/key.
func presigned(cred, amzDate string, expires, n int) string {
	return fmt.Sprintf("/bucket/key?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=%s&X-Amz-Date=%s&X-Amz-Expires=%d&X-Amz-SignedHeaders=host&X-Amz-Signature=%s&x-id=GetObject",
		strings.ReplaceAll(cred, "/", "%2F"), amzDate, expires, sig(n))
}

// A presigned URL's signing parameters are read the same way: the credential
// by its parts, the signature and the signing time not compared; any other
// parameter as any query value.
func TestStrictSigV4ReadsAPresignedURL(t *testing.T) {
	rec := recorded("get", presigned("AKID/20261015/us-east-1/s3/aws4_request", "20261015T101010Z", 900, 1), nil, "")
	if got, diag := strictMatch(t, sent(presigned("AKID/20261015/us-east-1/s3/aws4_request", "20261015T101533Z", 900, 2), nil, ""), nil, nil, nil, rec); got == nil {
		t.Fatalf("a URL presigned again was not served: differs %v", differs(diag))
	}
	if got, diag := strictMatch(t, sent(presigned("AKID/20261016/us-east-1/s3/aws4_request", "20261016T000003Z", 900, 2), nil, ""), nil, nil, nil, rec); got == nil {
		t.Fatalf("a URL presigned on another day was not served: differs %v", differs(diag))
	}
	// Nor its access key id or its date (SF-3).
	for _, cred := range []string{"OTHER/20261015/us-east-1/s3/aws4_request", "AKID/20261016/us-east-1/s3/aws4_request"} {
		if got, diag := strictMatch(t, sent(presigned(cred, "20261015T101533Z", 900, 2), nil, ""), nil, nil, nil, rec); got == nil {
			t.Fatalf("a URL presigned with credential %s was not served: differs %v", cred, differs(diag))
		}
	}
	for _, tc := range []struct {
		path, want string
	}{
		{presigned("AKID/20261015/eu-west-1/s3/aws4_request", "20261015T101533Z", 900, 2), "query.X-Amz-Credential.region"},
		{presigned("AKID/20261015/us-east-1/sqs/aws4_request", "20261015T101533Z", 900, 2), "query.X-Amz-Credential.service"},
		{presigned("AKID/20261015/us-east-1/s3/aws4_request", "20261015T101533Z", 3600, 2), "query.X-Amz-Expires"},
	} {
		got, diag := strictMatch(t, sent(tc.path, nil, ""), nil, nil, nil, rec)
		if got != nil {
			t.Fatalf("%s: served", tc.want)
		}
		if d := differs(diag); len(d) != 1 || d[0] != tc.want {
			t.Fatalf("%s: differs %v", tc.want, d)
		}
	}
	// A query that is no presigned URL's (no algorithm) is compared value by
	// value.
	plain := recorded("get", "/bucket/key?X-Amz-Signature="+sig(1), nil, "")
	if got, diag := strictMatch(t, sent("/bucket/key?X-Amz-Signature="+sig(2), nil, ""), nil, nil, nil, plain); got != nil || !hasField(differs(diag), "query.X-Amz-Signature") {
		t.Fatalf("a lone X-Amz-Signature: served %v, differs %v", got != nil, differs(diag))
	}
}

// The payload hash leaves the strict static list (both KEPLOY_PROVEN="" and
// KEPLOY_PROVEN=1), while released lax mode (flakyHeaderNoiseFor(false)) keeps
// it on the static list.
func TestStrictSigV4ThePayloadHashLeavesTheSwitchedList(t *testing.T) {
	for _, mode := range []string{"", "1"} {
		t.Setenv("KEPLOY_PROVEN", mode)
		for _, h := range models.PayloadHashHeaders {
			if _, ok := models.ProvenFlakyHeaderNoise()[h]; ok {
				t.Fatalf("%s is still on the switched static list", h)
			}
			if _, ok := flakyHeaderNoise()[h]; ok {
				t.Fatalf("mode=%q: decode still treats %s as noise", mode, h)
			}
		}
	}
	for _, h := range models.PayloadHashHeaders {
		if _, ok := flakyHeaderNoiseFor(false)[h]; !ok {
			t.Fatalf("released lax list lost %s", h)
		}
	}
}

// Under the shared header rule Authorization is not a RequestMeaningHeader, so a
// changed Authorization (whether SigV4 scope or another scheme, with or
// without learned header.authorization noise) serves rather than refusing.
func TestStrictSigV4ALearnedAuthorizationKeepsTheScope(t *testing.T) {
	body := "hello"
	rec := recorded("put", "/bucket/key", awsCall(sigV4("AKID", "20261015", "us-east-1", "s3", signed, sig(1)), "20261015T101010Z", hashOf(body)), body)
	rec.Spec.ReqBodyNoise = map[string][]string{"header.authorization": {}}
	if got, diag := strictMatch(t, sent("/bucket/key", awsCall(sigV4("AKID", "20261015", "us-east-1", "s3", signed, sig(2)), "20261015T101533Z", hashOf(body)), body), nil, nil, nil, rec); got == nil {
		t.Fatalf("a call signed again was not served: differs %v", differs(diag))
	}
	for _, tc := range []struct {
		auth string
		name string
	}{
		{sigV4("AKID", "20261015", "eu-west-1", "s3", signed, sig(2)), "header.authorization.region"},
		{sigV4("AKID", "20261015", "us-east-1", "sqs", signed, sig(2)), "header.authorization.service"},
		{strings.Replace(sigV4("AKID", "20261015", "us-east-1", "s3", signed, sig(2)), "aws4_request", "aws5_request", 1), "header.authorization.terminator"},
		{sigV4("AKID", "20261015", "us-east-1", "s3", "host;x-amz-date", sig(2)), "header.authorization.signed_headers"},
		{"Bearer token", "bearer"},
		{strings.Replace(sigV4("OTHER", "20261015", "eu-west-1", "s3", signed, sig(2)), sigV4Algorithm, "AWS4-ECDSA-P256-SHA256", 1), "sigv4a"},
	} {
		if got, diag := strictMatch(t, sent("/bucket/key", awsCall(tc.auth, "20261015T101533Z", hashOf(body)), body), nil, nil, nil, rec); got == nil {
			t.Fatalf("%s (%s): refused under the shared header rule: differs %v", tc.name, tc.auth, differs(diag))
		}
	}
	bearer := recorded("m", "/bucket/key", map[string]string{"Authorization": "Bearer token-1"}, "")
	bearer.Spec.ReqBodyNoise = map[string][]string{"header.authorization": {}}
	if got, diag := strictMatch(t, sent("/bucket/key", map[string]string{"Authorization": "Bearer token-2"}, ""), nil, nil, nil, bearer); got == nil {
		t.Fatalf("a learned Bearer token was not excused: differs %v", differs(diag))
	}
}

// decodeHTTP keeps the body as the client sent it before it undoes its
// Content-Encoding, and the payload hash is checked against that: a SigV4
// call whose body the client gzipped is served under the switch.
func TestDecodeHTTPChecksThePayloadHashAgainstTheBodyAsSent(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	body := `{"id":"a-1"}`
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	_, _ = w.Write([]byte(body))
	_ = w.Close()
	recH := awsCall(sigV4("AKID", "20261015", "us-east-1", "s3", signed, sig(1)), "20261015T101010Z", hashOf(gz.String()))
	recH["Content-Encoding"], recH["Content-Type"] = "gzip", "application/json"
	rec := recorded("put", "/bucket/key", recH, body)
	rec.Spec.HTTPReq.ProtoMajor, rec.Spec.HTTPReq.ProtoMinor = 1, 1
	head := fmt.Sprintf("POST /bucket/key HTTP/1.1\r\nHost: api.example\r\nAuthorization: %s\r\nX-Amz-Date: 20261015T101533Z\r\nX-Amz-Content-Sha256: %s\r\nContent-Encoding: gzip\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n",
		sigV4("AKID", "20261015", "us-east-1", "s3", signed, sig(2)), hashOf(gz.String()), gz.Len())
	app, proxy := tcpPair(t)
	h := &HTTP{Logger: zaptest.NewLogger(t)}
	runDecode(t, proxy, func(ctx context.Context) error {
		return h.decodeHTTP(ctx, append([]byte(head), gz.Bytes()...), proxy, nil, &mockMemDb{mocks: []*models.Mock{rec}, updateUnFilteredReturn: true}, models.OutgoingOptions{})
	})
	// The bound only turns a hang into a failure.
	if got := readUntil(app, "\r\n\r\n", time.Minute); !strings.HasPrefix(got, "HTTP/1.1 200") {
		t.Fatalf("a gzipped SigV4 call hashed as sent was answered %q", got)
	}
}

// Whether the session token is signed says what kind of credentials signed
// the call (temporary: an SSO session, an assumed role, IRSA), which the
// credentials of where the replay runs decide: a recording made with
// temporary credentials is the call made with static ones, and the reverse.
// Another signed header than the token is still another call.
func TestStrictSigV4TheKindOfCredentialsIsNeverCompared(t *testing.T) {
	body := "hello"
	const withToken = "host;x-amz-content-sha256;x-amz-date;x-amz-security-token"
	temporary := func(n int) map[string]string {
		h := awsCall(sigV4("ASIATEMP", "20261015", "us-east-1", "s3", withToken, sig(n)), "20261015T101010Z", hashOf(body))
		h["X-Amz-Security-Token"] = fmt.Sprintf("session-token-%d", n)
		return h
	}
	static := func(n int) map[string]string {
		return awsCall(sigV4("AKIASTATIC", "20261023", "us-east-1", "s3", signed, sig(n)), "20261023T090000Z", hashOf(body))
	}
	for _, tc := range []struct {
		name      string
		rec, live map[string]string
	}{
		{"recorded with temporary credentials, replayed with static ones", temporary(1), static(2)},
		{"recorded with static credentials, replayed with temporary ones", static(1), temporary(2)},
		{"a rotated session token", temporary(1), temporary(2)},
	} {
		rec := recorded("put", "/bucket/key", tc.rec, body)
		if got, diag := strictMatch(t, sent("/bucket/key", tc.live, body), nil, nil, nil, rec); got == nil {
			t.Fatalf("%s: not served: differs %v", tc.name, differs(diag))
		}
	}
	rec := recorded("put", "/bucket/key", temporary(1), body)
	other := temporary(2)
	other["Authorization"] = sigV4("ASIATEMP", "20261015", "us-east-1", "s3", "host;x-amz-date;x-amz-security-token", sig(2))
	// Under the shared header rule, Authorization is not a RequestMeaningHeader so changed
	// SignedHeaders serves rather than refusing.
	if got, diag := strictMatch(t, sent("/bucket/key", other, body), nil, nil, nil, rec); got == nil {
		t.Fatalf("another signed header than the token was refused under the shared header rule: differs %v", differs(diag))
	}
}

// A presigned URL's session token is a credential: read by the grammar,
// never compared. A URL presigned with temporary credentials is the one
// presigned again with a rotated token, or with static credentials.
func TestStrictSigV4APresignedURLsSessionTokenIsNeverCompared(t *testing.T) {
	withToken := func(path, token string) string { return path + "&X-Amz-Security-Token=" + token }
	rec := recorded("get", withToken(presigned("ASIATEMP/20261015/us-east-1/s3/aws4_request", "20261015T101010Z", 900, 1), "token-a"), nil, "")
	for name, path := range map[string]string{
		"a rotated token":     withToken(presigned("ASIATEMP/20261015/us-east-1/s3/aws4_request", "20261015T101533Z", 900, 2), "token-b"),
		"static credentials":  presigned("AKIASTATIC/20261023/us-east-1/s3/aws4_request", "20261023T090000Z", 900, 2),
		"the token, recorded": withToken(presigned("ASIATEMP/20261015/us-east-1/s3/aws4_request", "20261015T101533Z", 900, 2), "token-a"),
	} {
		if got, diag := strictMatch(t, sent(path, nil, ""), nil, nil, nil, rec); got == nil {
			t.Fatalf("%s: not served: differs %v", name, differs(diag))
		}
	}
}

// aws-sdk-java v1's retry header differs from call to call once one
// throttle came: noise under the switch, and only there.
func TestStrictTheJavaSDKsRetryHeaderIsNoise(t *testing.T) {
	if _, ok := models.ProvenFlakyHeaderNoise()["amz-sdk-retry"]; !ok {
		t.Fatal("amz-sdk-retry is not on the switched static list")
	}
	if _, ok := models.FlakyHeaderNoise()["amz-sdk-retry"]; ok {
		t.Fatal("amz-sdk-retry joined the list without the switch")
	}
	rec := recorded("post", "/", map[string]string{"Amz-Sdk-Retry": "0/0/500"}, "{}")
	if got, diag := strictMatch(t, sent("/", map[string]string{"Amz-Sdk-Retry": "0/0/495"}, "{}"), nil, nil, nil, rec); got == nil {
		t.Fatalf("a call after a throttle was not served: differs %v", differs(diag))
	}
}

// The learn step reads the proven switch's own static additions as the
// strict matcher does: one list (models.ProvenOnlyFlakyHeaders).
func TestTheLearnStepReadsTheProvenOnlyStaticHeaders(t *testing.T) {
	h := &HTTP{Logger: zaptest.NewLogger(t)}
	n := h.newLearnNoise(models.OutgoingOptions{}, nil, nil)
	for _, k := range models.ProvenOnlyFlakyHeaders {
		if !n.headers[k] {
			t.Fatalf("the learn step compares %s, which the strict matcher excuses", k)
		}
		if _, ok := models.ProvenFlakyHeaderNoise()[k]; !ok {
			t.Fatalf("%s is not on the strict matcher's switched list", k)
		}
	}
}

// A SigV4 Authorization keploy.yml guards with patterns is excused when its
// recorded and its live value each match one; when the live one is outside
// them, header.authorization is refused with the patterns and the side.
func TestStrictSigV4KeployYmlPatternNamesEachPart(t *testing.T) {
	body := "hello"
	rec := recorded("put", "/bucket/key", awsCall(sigV4("AKID", "20261015", "us-east-1", "s3", signed, sig(1)), "20261015T101010Z", hashOf(body)), body)
	live := sent("/bucket/key", awsCall(sigV4("AKID", "20261015", "eu-west-1", "s3", signed, sig(2)), "20261015T101533Z", hashOf(body)), body)
	if got, diag := strictMatch(t, live, map[string][]string{"authorization": {`^AWS4-HMAC-SHA256 `}}, nil, nil, rec); got == nil {
		t.Fatalf("an Authorization both of whose values match was compared: %v", differs(diag))
	}
	got, diag := strictMatch(t, live, map[string][]string{"authorization": {`/us-east-1/s3/`}}, nil, nil, rec)
	if got != nil || !hasField(differs(diag), "header.authorization") {
		t.Fatalf("a live Authorization outside the pattern: served %v, differs %v", got != nil, differs(diag))
	}
	why := whyOf(diag, "header.authorization")
	for _, want := range []string{"header.authorization", `"/us-east-1/s3/"`, "live value"} {
		if !strings.Contains(why, want) {
			t.Fatalf("reason %q does not say %q", why, want)
		}
	}
}
