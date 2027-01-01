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

// acceptedScopeSeeds are credentials ParseScope reads: the canonical ones
// from the existing tests, plus shapes outside canonical SigV4 that it
// nevertheless accepts because only the part count, emptiness and the date
// are checked — the other parts are opaque strings compared downstream.
func acceptedScopeSeeds() []string {
	return []string{
		"AKIAOLD/20261124/us-east-1/sqs/aws4_request",
		"AKIANEW/20261125/us-east-1/sqs/aws4_request",
		"AKIA1/20261124/us-east-1/s3/aws4_request",
		"AKIA/20261124/us east 1/sqs/aws4_request",     // space in region
		"AKIA/20261124/us-east-1/sqs/aws4_request\r\n", // trailing CRLF rides in the terminator
		"AKIA/20261124/REGION/SERVICE/TERMINATOR",      // uppercase parts
	}
}

// refusedScopeSeeds are the shapes ParseScope must refuse: a wrong part
// count, an empty part, and a date that is not a real YYYYMMDD day.
func refusedScopeSeeds() []string {
	return []string{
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
	}
}

func scopeSeeds() []string {
	return append(acceptedScopeSeeds(), refusedScopeSeeds()...)
}

// TestParseScopeRefusesSeeds pins the refused scope seeds: a fuzz seed
// alone never asserts refusal (the target returns when parsing fails), so
// a loosened parser would otherwise drift past them unnoticed.
func TestParseScopeRefusesSeeds(t *testing.T) {
	for _, s := range refusedScopeSeeds() {
		if _, ok := ParseScope(s); ok {
			t.Fatalf("ParseScope(%q) accepted, want refused", s)
		}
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

// acceptedAuthorizationSeeds are headers ParseAuthorization reads: the
// canonical ones from the existing tests, in any part order, plus extra
// spaces around parts, which it accepts because each part is trimmed.
func acceptedAuthorizationSeeds() []string {
	sig := strings.Repeat("a", 64)
	return []string{
		"AWS4-HMAC-SHA256 Credential=AKIAOLD/20261124/us-east-1/sqs/aws4_request, SignedHeaders=content-type;host;x-amz-date;x-amz-target, Signature=" + sig,
		"AWS4-HMAC-SHA256 Credential=AKIANEW/20261125/us-east-1/sqs/aws4_request, SignedHeaders=content-type;host;x-amz-date;x-amz-security-token;x-amz-target, Signature=" + strings.Repeat("b", 64),
		"AWS4-HMAC-SHA256 SignedHeaders=host, Credential=AKIA/20261124/us-east-1/s3/aws4_request, Signature=" + sig,                       // any order
		"AWS4-HMAC-SHA256  Credential=AKIA/20261124/us-east-1/s3/aws4_request ,  SignedHeaders=host , Signature=" + sig,                   // spaces around parts
		"AWS4-HMAC-SHA256 Credential=AKIA/20261124/us-east-1/s3/aws4_request, SignedHeaders=host ;x-amz-security-token, Signature=" + sig, // space before the token separator
	}
}

// refusedAuthorizationSeeds are the shapes ParseAuthorization must refuse:
// another scheme, a missing, repeated or empty part, an unknown part, and
// a signature that is not 64 lowercase hex digits.
func refusedAuthorizationSeeds() []string {
	sig := strings.Repeat("a", 64)
	return []string{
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
		"AWS4-HMAC-SHA256 Credential=AKIA/20261124/us-east-1/s3/aws4_request,, SignedHeaders=host, Signature=" + sig,                       // empty part
	}
}

func authorizationSeeds() []string {
	return append(acceptedAuthorizationSeeds(), refusedAuthorizationSeeds()...)
}

// TestParseAuthorizationRefusesSeeds pins the refused authorization seeds.
func TestParseAuthorizationRefusesSeeds(t *testing.T) {
	for _, s := range refusedAuthorizationSeeds() {
		if _, ok := ParseAuthorization(s); ok {
			t.Fatalf("ParseAuthorization(%q) accepted, want refused", s)
		}
	}
}

// rotatedScope is s after a credential rotation: a different key id and
// date, the parts that are compared (region, service, terminator) kept.
func rotatedScope(s Scope) Scope {
	s.KeyID += "ROTATED"
	if s.Date == "20280101" {
		s.Date = "20280102"
	} else {
		s.Date = "20280101"
	}
	return s
}

// rotatedSignedHeaders toggles the session token's presence in a
// SignedHeaders list: added when absent, removed when present. Two
// shapes cannot lose the token: a list holding nothing but the token
// (an empty SignedHeaders does not parse), and a list whose token is
// last with whitespace before it (`host ;x-amz-security-token` —
// ParseAuthorization trims that whitespace on re-read, so removing
// the token would make AuthorizationDiffs report a helper-caused
// mismatch). There the token is repeated instead; either way
// SignedHeadersWithoutToken reads the result as the original.
func rotatedSignedHeaders(list string) string {
	var kept []string
	hasToken := false
	for _, h := range strings.Split(list, ";") {
		if h == SecurityTokenHeader {
			hasToken = true
			continue
		}
		kept = append(kept, h)
	}
	if hasToken {
		if joined := strings.Join(kept, ";"); joined == "" || strings.HasSuffix(joined, " ") || strings.HasSuffix(joined, "\t") {
			return list + ";" + SecurityTokenHeader
		}
		return strings.Join(kept, ";")
	}
	return strings.Join(append(kept, SecurityTokenHeader), ";")
}

// rotatedAuthorization renders a after rotating its key id, date,
// signature and session-token presence: the live header a replay with
// fresh credentials would send for the same call.
func rotatedAuthorization(a Auth) string {
	return Algorithm + " Credential=" + renderScope(rotatedScope(a.Scope)) +
		", SignedHeaders=" + rotatedSignedHeaders(a.SignedHeaders) +
		", Signature=" + strings.Repeat("f", 64)
}

// FuzzParseAuthorization holds ParseAuthorization to its grammar over any
// string: a header it reads re-renders to a header that reads back as the same
// Auth, compares equal to the original, and compares equal to a rotated copy
// (different key id, date, signature and session-token presence). A panic
// fails the target.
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
		// Rotation and replay: fresh key id, date, signature and token
		// presence on the live side must still compare equal.
		rotated := rotatedAuthorization(a)
		if diffs, ok := AuthorizationDiffs(rendered, rotated); !ok || len(diffs) != 0 {
			t.Fatalf("AuthorizationDiffs(%q, %q) = %+v, %v; want no diffs for the rotated header", rendered, rotated, diffs, ok)
		}
	})
}

// presignedQuery encodes a valid presigned query after mutate.
func presignedQuery(mutate func(url.Values)) string {
	q := url.Values{
		AmzAlgorithm:  {Algorithm},
		AmzCredential: {"AKIA1/20261124/us-east-1/s3/aws4_request"},
		AmzDate:       {"20261124T100000Z"},
		AmzSignature:  {strings.Repeat("c", 64)},
	}
	mutate(q)
	return q.Encode()
}

// acceptedPresignedSeeds are queries ParsePresigned reads: the canonical
// ones from the existing tests, plus an extra parameter (which it ignores,
// leaving it to the plain query comparison) and a plus in the key id
// (an opaque credential part).
func acceptedPresignedSeeds() []string {
	return []string{
		presignedQuery(func(q url.Values) {}),
		url.Values{
			AmzAlgorithm:     {Algorithm},
			AmzCredential:    {"AKIA2/20261125/us-east-1/s3/aws4_request"},
			AmzDate:          {"20261125T110000Z"},
			AmzSignature:     {strings.Repeat("d", 64)},
			AmzSecurityToken: {"session-tok"},
		}.Encode(),
		presignedQuery(func(q url.Values) { q.Set("X-Amz-Expires", "900") }),                                            // extra parameter
		presignedQuery(func(q url.Values) { q[AmzCredential] = []string{"AKIA+1/20261124/us-east-1/s3/aws4_request"} }), // plus in key id
	}
}

// refusedPresignedSeeds are the shapes ParsePresigned must refuse: a
// missing or repeated parameter, another algorithm, a credential or date
// that does not parse, and a signature that is not 64 lowercase hex digits.
func refusedPresignedSeeds() []string {
	sig := strings.Repeat("c", 64)
	with := presignedQuery
	return []string{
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
		"X-Amz-Algorithm=" + Algorithm + ";X-Amz-Credential=AKIA/20261124/us-east-1/s3/aws4_request",           // semicolons
	}
}

func presignedSeeds() []string {
	return append(acceptedPresignedSeeds(), refusedPresignedSeeds()...)
}

// TestParsePresignedRefusesSeeds pins the refused presigned seeds.
func TestParsePresignedRefusesSeeds(t *testing.T) {
	for _, s := range refusedPresignedSeeds() {
		q, _ := url.ParseQuery(s)
		if _, ok := ParsePresigned(q); ok {
			t.Fatalf("ParsePresigned(%q) accepted, want refused", s)
		}
	}
}

// rotatedPresigned is q after a credential rotation: a different key id,
// date, signature and session token, the compared scope parts kept.
func rotatedPresigned(q url.Values, scope Scope) url.Values {
	out := make(url.Values, len(q)+1)
	for k, vs := range q {
		out[k] = append([]string(nil), vs...)
	}
	out.Set(AmzCredential, renderScope(rotatedScope(scope)))
	if out.Get(AmzDate) == "20280102T000000Z" {
		out.Set(AmzDate, "20280103T000000Z")
	} else {
		out.Set(AmzDate, "20280102T000000Z")
	}
	if out.Get(AmzSignature) == strings.Repeat("f", 64) {
		out.Set(AmzSignature, strings.Repeat("e", 64))
	} else {
		out.Set(AmzSignature, strings.Repeat("f", 64))
	}
	if out.Get(AmzSecurityToken) == "rotated-session-tok" {
		out.Set(AmzSecurityToken, "other-session-tok")
	} else {
		out.Set(AmzSecurityToken, "rotated-session-tok")
	}
	return out
}

// FuzzParsePresigned holds ParsePresigned to its grammar over any query
// string: a query it reads re-encodes to one that reads back as the same
// Scope, compares equal to the original, and compares equal to a rotated
// copy (different credential, date, signature and session token). A panic
// fails the target.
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
		// Rotation and replay: fresh credential, date, signature and
		// session token on the live side must still compare equal.
		rotated := rotatedPresigned(again, p2.Scope)
		if by, diffs := PresignedDiffs(again, rotated); len(by) != 4 || len(diffs) != 0 {
			t.Fatalf("PresignedDiffs(%q, %q) = %v, %+v; want four parameters and no diffs for the rotated query", again.Encode(), rotated.Encode(), by, diffs)
		}
	})
}
