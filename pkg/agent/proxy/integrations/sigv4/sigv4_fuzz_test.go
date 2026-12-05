package sigv4

import (
	"net/url"
	"strings"
	"testing"
)

// renderScope writes a Scope as the credential ParseScope reads: the five
// parts, slash separated.
func renderScope(s Scope) string {
	return strings.Join([]string{s.KeyID, s.Date, s.Region, s.Service, s.Terminator}, "/")
}

// renderAuthorization writes an Auth as a canonical SigV4 Authorization header:
// the algorithm, then Credential, SignedHeaders and Signature in that order.
// Auth keeps no signature (nothing compares it), so a fixed valid one stands
// in; ParseAuthorization must read back the same Scope and SignedHeaders.
func renderAuthorization(a Auth) string {
	return Algorithm + " Credential=" + renderScope(a.Scope) +
		", SignedHeaders=" + a.SignedHeaders +
		", Signature=" + strings.Repeat("0", 64)
}

// scopeSeeds are credentials from the existing tests and the shapes a
// credential must refuse: a wrong part count, an empty part, a date that is
// not YYYYMMDD, and bytes a header can carry.
func scopeSeeds() []string {
	return []string{
		"AKIAOLD/20261124/us-east-1/sqs/aws4_request",
		"AKIANEW/20261125/us-east-1/sqs/aws4_request",
		"AKIA1/20261124/us-east-1/s3/aws4_request",
		"",
		"AKIA/20261124/us-east-1/sqs", // four parts
		"AKIA/20261124/us-east-1/sqs/aws4_request/extra", // six parts
		"AKIA//us-east-1/sqs/aws4_request",               // empty region
		"/20261124/us-east-1/sqs/aws4_request",           // empty key id
		"AKIA/20261124/us-east-1/sqs/",                   // empty terminator
		"AKIA/2026-11-24/us-east-1/sqs/aws4_request",     // dashed date
		"AKIA/20261301/us-east-1/sqs/aws4_request",       // month 13
		"AKIA/20260230/us-east-1/sqs/aws4_request",       // 30 February
		"AKIA/2026112/us-east-1/sqs/aws4_request",        // short date
		"AKIA/20261124/us east 1/sqs/aws4_request",       // space in region
		"AKIA/20261124/us-east-1/sqs/aws4_request\r\n",   // header line ending
		"AKIA/20261124/REGION/SERVICE/TERMINATOR",        // uppercase parts
	}
}

// FuzzParseScope holds ParseScope to its grammar over any string: a credential
// it reads re-renders to five slash-separated parts that read back as the same
// Scope. A panic fails the target.
func FuzzParseScope(f *testing.F) {
	for _, s := range scopeSeeds() {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		sc, ok := ParseScope(s)
		if !ok {
			return
		}
		again, ok := ParseScope(renderScope(sc))
		if !ok {
			t.Fatalf("ParseScope(%q) = %+v; re-rendered %q is refused", s, sc, renderScope(sc))
		}
		if again != sc {
			t.Fatalf("ParseScope(%q) = %+v; re-rendered %q reads back as %+v", s, sc, renderScope(sc), again)
		}
	})
}

// authorizationSeeds are headers from the existing tests and the shapes
// ParseAuthorization must refuse: another scheme, a missing or repeated part,
// an unknown part, and a signature that is not 64 lowercase hex digits.
func authorizationSeeds() []string {
	sig := strings.Repeat("a", 64)
	return []string{
		"AWS4-HMAC-SHA256 Credential=AKIAOLD/20261124/us-east-1/sqs/aws4_request, SignedHeaders=content-type;host;x-amz-date;x-amz-target, Signature=" + sig,
		"AWS4-HMAC-SHA256 Credential=AKIANEW/20261125/us-east-1/sqs/aws4_request, SignedHeaders=content-type;host;x-amz-date;x-amz-security-token;x-amz-target, Signature=" + strings.Repeat("b", 64),
		"AWS4-HMAC-SHA256 SignedHeaders=host, Credential=AKIA/20261124/us-east-1/s3/aws4_request, Signature=" + sig, // any order
		"",
		"Bearer some-token",
		"aws4-hmac-sha256 Credential=AKIA/20261124/us-east-1/s3/aws4_request, SignedHeaders=host, Signature=" + sig, // wrong case
		"AWS4-HMAC-SHA256",
		"AWS4-HMAC-SHA256 Credential=AKIA/20261124/us-east-1/s3/aws4_request, SignedHeaders=host",                                          // no signature
		"AWS4-HMAC-SHA256 Credential=AKIA/20261124/us-east-1/s3/aws4_request, SignedHeaders=host, Signature=" + sig + ", Signature=" + sig, // repeated
		"AWS4-HMAC-SHA256 Credential=AKIA/20261124/us-east-1/s3/aws4_request, SignedHeaders=host, Signature=" + sig + ", X-Extra=1",        // unknown part
		"AWS4-HMAC-SHA256 Credential=AKIA/20261124/us-east-1/s3/aws4_request, SignedHeaders=, Signature=" + sig,                            // empty signed headers
		"AWS4-HMAC-SHA256 Credential=AKIA/20261124/us-east-1/s3/aws4_request, SignedHeaders=host, Signature=" + strings.Repeat("A", 64),    // uppercase signature
		"AWS4-HMAC-SHA256 Credential=AKIA/20261124/us-east-1/s3/aws4_request, SignedHeaders=host, Signature=" + strings.Repeat("a", 63),    // short signature
		"AWS4-HMAC-SHA256 Credential=AKIA/20261124/us-east-1/s3/aws4_request, SignedHeaders=host, Signature=" + strings.Repeat("a", 65),    // long signature
		"AWS4-HMAC-SHA256 Credential=AKIA/20261124/us-east-1/s3/aws4_request, SignedHeaders=host, Signature=" + strings.Repeat("z", 64),    // not hex
		"AWS4-HMAC-SHA256  Credential=AKIA/20261124/us-east-1/s3/aws4_request ,  SignedHeaders=host , Signature=" + sig,                    // spaces
		"AWS4-HMAC-SHA256 Credential=AKIA/20261124/us-east-1/s3/aws4_request,, SignedHeaders=host, Signature=" + sig,                       // empty part
	}
}

// FuzzParseAuthorization holds ParseAuthorization to its grammar over any
// string: a header it reads re-renders to a header that reads back as the same
// Auth, and compares equal to the original (the key id, date and signature are
// not compared). A panic fails the target.
func FuzzParseAuthorization(f *testing.F) {
	for _, v := range authorizationSeeds() {
		f.Add(v)
	}
	f.Fuzz(func(t *testing.T, v string) {
		a, ok := ParseAuthorization(v)
		if !ok {
			return
		}
		rendered := renderAuthorization(a)
		again, ok := ParseAuthorization(rendered)
		if !ok {
			t.Fatalf("ParseAuthorization(%q) = %+v; re-rendered %q is refused", v, a, rendered)
		}
		if again != a {
			t.Fatalf("ParseAuthorization(%q) = %+v; re-rendered %q reads back as %+v", v, a, rendered, again)
		}
		if diffs, ok := AuthorizationDiffs(v, rendered); !ok || len(diffs) != 0 {
			t.Fatalf("AuthorizationDiffs(%q, %q) = %+v, %v; want no diffs", v, rendered, diffs, ok)
		}
	})
}

// presignedSeeds are queries from the existing tests and the shapes
// ParsePresigned must refuse: a missing or repeated parameter, another
// algorithm, a credential or date that does not parse, and a signature that is
// not 64 lowercase hex digits.
func presignedSeeds() []string {
	sig := strings.Repeat("c", 64)
	valid := func() url.Values {
		return url.Values{
			AmzAlgorithm:  {Algorithm},
			AmzCredential: {"AKIA1/20261124/us-east-1/s3/aws4_request"},
			AmzDate:       {"20261124T100000Z"},
			AmzSignature:  {sig},
		}
	}
	with := func(mutate func(url.Values)) string {
		q := valid()
		mutate(q)
		return q.Encode()
	}
	return []string{
		valid().Encode(),
		url.Values{
			AmzAlgorithm:     {Algorithm},
			AmzCredential:    {"AKIA2/20261125/us-east-1/s3/aws4_request"},
			AmzDate:          {"20261125T110000Z"},
			AmzSignature:     {strings.Repeat("d", 64)},
			AmzSecurityToken: {"session-tok"},
		}.Encode(),
		"",
		"X-Amz-Algorithm=" + Algorithm,
		with(func(q url.Values) { delete(q, AmzAlgorithm) }),
		with(func(q url.Values) { delete(q, AmzCredential) }),
		with(func(q url.Values) { delete(q, AmzDate) }),
		with(func(q url.Values) { delete(q, AmzSignature) }),
		with(func(q url.Values) {
			q[AmzCredential] = append(q[AmzCredential], "AKIA3/20261124/us-east-1/s3/aws4_request")
		}), // repeated
		with(func(q url.Values) { q[AmzSignature] = append(q[AmzSignature], sig) }),                            // repeated
		with(func(q url.Values) { q[AmzAlgorithm] = []string{Algorithm + "X"} }),                               // another algorithm
		with(func(q url.Values) { q[AmzCredential] = []string{"AKIA1/20261124/us-east-1/s3"} }),                // four parts
		with(func(q url.Values) { q[AmzCredential] = []string{"AKIA1/2026-11-24/us-east-1/s3/aws4_request"} }), // dashed date
		with(func(q url.Values) { q[AmzDate] = []string{"20261124"} }),                                         // date only
		with(func(q url.Values) { q[AmzDate] = []string{"2026-11-24T10:00:00Z"} }),                             // dashed date
		with(func(q url.Values) { q[AmzSignature] = []string{strings.Repeat("c", 63)} }),                       // short signature
		with(func(q url.Values) { q[AmzSignature] = []string{strings.Repeat("c", 65)} }),                       // long signature
		with(func(q url.Values) { q[AmzSignature] = []string{strings.Repeat("C", 64)} }),                       // uppercase signature
		with(func(q url.Values) { q[AmzSignature] = []string{strings.Repeat("z", 64)} }),                       // not hex
		with(func(q url.Values) { q.Set("X-Amz-Expires", "900") }),                                             // extra parameter
		with(func(q url.Values) { q[AmzCredential] = []string{"AKIA+1/20261124/us-east-1/s3/aws4_request"} }),  // plus in key id
		"X-Amz-Algorithm=" + Algorithm + ";X-Amz-Credential=AKIA/20261124/us-east-1/s3/aws4_request",           // semicolons
	}
}

// FuzzParsePresigned holds ParsePresigned to its grammar over any query
// string: a query it reads re-encodes to one that reads back as the same
// Scope, and compares equal to the original (the signature, signing time and
// session token are not compared). A panic fails the target.
func FuzzParsePresigned(f *testing.F) {
	for _, raw := range presignedSeeds() {
		f.Add(raw)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		q, _ := url.ParseQuery(raw)
		p, ok := ParsePresigned(q)
		if !ok {
			return
		}
		again, err := url.ParseQuery(q.Encode())
		if err != nil {
			t.Fatalf("url.ParseQuery(%q) after Encode: %v; Encode must write a query that parses", q.Encode(), err)
		}
		p2, ok := ParsePresigned(again)
		if !ok {
			t.Fatalf("ParsePresigned(%q) = %+v; re-encoded %q is refused", raw, p, q.Encode())
		}
		if p2.Scope != p.Scope {
			t.Fatalf("ParsePresigned(%q) = %+v; re-encoded %q reads back as %+v", raw, p, q.Encode(), p2)
		}
		if by, diffs := PresignedDiffs(q, again); len(by) != 4 || len(diffs) != 0 {
			t.Fatalf("PresignedDiffs(%q, %q) = %v, %+v; want four parameters and no diffs", q.Encode(), again.Encode(), by, diffs)
		}
	})
}
