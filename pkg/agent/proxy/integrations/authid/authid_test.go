package authid

import (
	"encoding/base64"
	"net/url"
	"testing"
)

func makeTestJWT(alg, payload, sig string) string {
	h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"` + alg + `","typ":"JWT"}`))
	p := base64.RawURLEncoding.EncodeToString([]byte(payload))
	s := base64.RawURLEncoding.EncodeToString([]byte(sig))
	return h + "." + p + "." + s
}

func TestIdentity_SigV4HeaderAndPresigned(t *testing.T) {
	sig1 := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20261224/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	sig2 := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20261225/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-date;x-amz-security-token, Signature=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	otherKey := "AWS4-HMAC-SHA256 Credential=AKIAOTHERUSER1234567/20261224/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-date, Signature=cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	otherSvc := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20261224/us-east-1/sqs/aws4_request, SignedHeaders=host;x-amz-date, Signature=dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"

	id1, k1 := Identity(sig1)
	id2, k2 := Identity(sig2)
	if k1 != KindSigV4 || k2 != KindSigV4 {
		t.Fatalf("got kinds %q, %q, want %q", k1, k2, KindSigV4)
	}
	if id1 != id2 {
		t.Fatalf("same SigV4 key/region/service with different date/signed headers/sig must match: %q != %q", id1, id2)
	}
	if id1 != "sigv4:AKIAIOSFODNN7EXAMPLE/us-east-1/s3" {
		t.Fatalf("unexpected SigV4 id: %q", id1)
	}

	idOtherKey, _ := Identity(otherKey)
	if idOtherKey == id1 {
		t.Fatalf("distinct access key ids must differ: %q", idOtherKey)
	}
	idOtherSvc, _ := Identity(otherSvc)
	if idOtherSvc == id1 {
		t.Fatalf("distinct services must differ: %q", idOtherSvc)
	}

	// Presigned URL and query extract the same access key id + region + service.
	presignedURL1 := "https://bucket.s3.amazonaws.com/k.csv?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%2F20261224%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Date=20261224T100001Z&X-Amz-Expires=300&X-Amz-SignedHeaders=host&X-Amz-Security-Token=tok1&X-Amz-Signature=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	presignedURL2 := "https://bucket.s3.amazonaws.com/k.csv?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%2F20261225%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Date=20261225T120001Z&X-Amz-Expires=600&X-Amz-SignedHeaders=host%3Bx-amz-security-token&X-Amz-Security-Token=tok2&X-Amz-Signature=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	pid1, pk1 := Identity(presignedURL1)
	pid2, pk2 := IdentityFromURL(presignedURL2)
	if pk1 != KindSigV4 || pk2 != KindSigV4 || pid1 != id1 || pid2 != id1 {
		t.Fatalf("presigned SigV4 mismatch: (%q,%q) (%q,%q) want (%q,%q)", pid1, pk1, pid2, pk2, id1, KindSigV4)
	}
	u, _ := url.Parse(presignedURL2)
	qid, qk := IdentityFromQuery(u.Query())
	if qk != KindSigV4 || qid != id1 {
		t.Fatalf("IdentityFromQuery got (%q,%q), want (%q,%q)", qid, qk, id1, KindSigV4)
	}
}

func TestIdentity_JWTClaimsAndIsolation(t *testing.T) {
	alice1 := "Bearer " + makeTestJWT("HS256", `{"iss":"https://auth.example","aud":"orders","sub":"alice","tid":"t-1","iat":1700000001,"exp":1700003601,"jti":"j1","nonce":"n1"}`, "signature-alpha-1234567890")
	alice2 := "Bearer " + makeTestJWT("HS256", `{"iss":"https://auth.example","aud":"orders","sub":"alice","tid":"t-1","iat":1700000099,"exp":1700003699,"jti":"j2","nonce":"n2","nbf":1700000000}`, "signature-beta-0987654321")
	bob := "Bearer " + makeTestJWT("HS256", `{"iss":"https://auth.example","aud":"orders","sub":"bob","tid":"t-1","iat":1700000001,"exp":1700003601,"jti":"j3"}`, "signature-gamma-1234567890")
	aliceOtherTenant := "Bearer " + makeTestJWT("HS256", `{"iss":"https://auth.example","aud":"orders","sub":"alice","tid":"t-2","iat":1700000001}`, "signature-delta-1234567890")

	idA1, kA1 := Identity(alice1)
	idA2, kA2 := Identity(alice2)
	idB, kB := Identity(bob)
	idAT2, _ := Identity(aliceOtherTenant)
	if kA1 != KindJWT || kA2 != KindJWT || kB != KindJWT {
		t.Fatalf("expected KindJWT, got %q %q %q", kA1, kA2, kB)
	}
	if idA1 != idA2 {
		t.Fatalf("same user JWTs with rotating iat/exp/jti/nonce/sig must match: %q != %q", idA1, idA2)
	}
	if idA1 == idB {
		t.Fatalf("distinct JWT users must differ: %q", idA1)
	}
	if idA1 == idAT2 {
		t.Fatalf("distinct JWT tenants must differ: %q", idA1)
	}

	// Without sub: falls back to client_id / azp; with sub: ignores azp.
	svc1 := makeTestJWT("RS256", `{"iss":"https://auth.example","client_id":"worker-1","org_id":"org-9","iat":10}`, "sig-svc-1-1234567890")
	svc2 := makeTestJWT("RS256", `{"iss":"https://auth.example","client_id":"worker-1","org_id":"org-9","iat":20}`, "sig-svc-2-1234567890")
	svcOther := makeTestJWT("RS256", `{"iss":"https://auth.example","client_id":"worker-2","org_id":"org-9","iat":20}`, "sig-svc-3-1234567890")
	s1, ks1 := Identity(svc1)
	s2, ks2 := Identity(svc2)
	s3, _ := Identity(svcOther)
	if ks1 != KindJWT || ks2 != KindJWT || s1 != s2 || s1 == s3 {
		t.Fatalf("client_id JWT fallback mismatch: s1=%q(%q) s2=%q(%q) s3=%q", s1, ks1, s2, ks2, s3)
	}

	// Sub present ignores azp changes.
	subWithAzp1 := "Bearer " + makeTestJWT("HS256", `{"sub":"alice","azp":"web","iat":1}`, "sig-azp-1-1234567890")
	subWithAzp2 := "Bearer " + makeTestJWT("HS256", `{"sub":"alice","azp":"cli","iat":2}`, "sig-azp-2-1234567890")
	z1, _ := Identity(subWithAzp1)
	z2, _ := Identity(subWithAzp2)
	if z1 != z2 {
		t.Fatalf("with sub present, azp must not split identity: %q != %q", z1, z2)
	}

	// JWT with only volatile claims has no readable user identity -> KindUnknown.
	anonJWT := "Bearer " + makeTestJWT("HS256", `{"iat":1700000001,"exp":1700003601}`, "sig-anon-1234567890")
	if id, k := Identity(anonJWT); k != KindUnknown || id != "" {
		t.Fatalf("JWT without identity claims must be KindUnknown, got (%q, %q)", id, k)
	}
}

func TestIdentity_BasicDigestOAuth1OpaqueAndUnknown(t *testing.T) {
	// Basic: username only, ignores password.
	b1 := "Basic " + base64.StdEncoding.EncodeToString([]byte("alice:secret-1"))
	b2 := "Basic " + base64.StdEncoding.EncodeToString([]byte("alice:secret-2"))
	bBob := "Basic " + base64.StdEncoding.EncodeToString([]byte("bob:secret-1"))
	idB1, kB1 := Identity(b1)
	idB2, kB2 := Identity(b2)
	idBBob, _ := Identity(bBob)
	if kB1 != KindBasic || kB2 != KindBasic || idB1 != idB2 || idB1 == idBBob {
		t.Fatalf("Basic identity mismatch: %q(%q) %q(%q) bob=%q", idB1, kB1, idB2, kB2, idBBob)
	}

	// Digest: username + realm, ignores nonce/nc/cnonce/response.
	d1 := `Digest username="alice", realm="api@example.com", nonce="dcd98b7102dd2f0e8b11d0f600bfb0c093", uri="/orders", nc=00000001, cnonce="0a4f113b", response="6629fae49393a05397450978507c4ef1"`
	d2 := `Digest username="alice", realm="api@example.com", nonce="ffffffffffffffffffffffffffffffffff", uri="/orders", nc=00000002, cnonce="99999999", response="11111111111111111111111111111111"`
	dBob := `Digest username="bob", realm="api@example.com", nonce="dcd98b7102dd2f0e8b11d0f600bfb0c093", response="6629fae49393a05397450978507c4ef1"`
	idD1, kD1 := Identity(d1)
	idD2, kD2 := Identity(d2)
	idDBob, _ := Identity(dBob)
	if kD1 != KindDigest || kD2 != KindDigest || idD1 != idD2 || idD1 == idDBob {
		t.Fatalf("Digest identity mismatch: %q(%q) %q(%q) bob=%q", idD1, kD1, idD2, kD2, idDBob)
	}

	// OAuth 1: consumer key + token + realm, ignores nonce/timestamp/signature.
	o1 := `OAuth realm="Photos", oauth_consumer_key="dpf43f3p2l4k3l03", oauth_token="nnch734d00sl2jdk", oauth_signature_method="HMAC-SHA1", oauth_timestamp="1191242096", oauth_nonce="kllo9940pd9333jh", oauth_signature="tR3%2BTy81lMeYAr%2FFid0kMTYa%2FWM%3D"`
	o2 := `OAuth realm="Photos", oauth_consumer_key="dpf43f3p2l4k3l03", oauth_token="nnch734d00sl2jdk", oauth_signature_method="HMAC-SHA1", oauth_timestamp="1191242099", oauth_nonce="zzzz9940pd9333jh", oauth_signature="differentSig%3D"`
	oOther := `OAuth realm="Photos", oauth_consumer_key="dpf43f3p2l4k3l03", oauth_token="otherToken999", oauth_timestamp="1191242099", oauth_nonce="a", oauth_signature="x"`
	idO1, kO1 := Identity(o1)
	idO2, kO2 := Identity(o2)
	idOOther, _ := Identity(oOther)
	if kO1 != KindOAuth1 || kO2 != KindOAuth1 || idO1 != idO2 || idO1 == idOOther {
		t.Fatalf("OAuth1 identity mismatch: %q(%q) %q(%q) other=%q", idO1, kO1, idO2, kO2, idOOther)
	}

	// Any other scheme / fixed token: opaque raw text.
	idOpA, kOpA := Identity("Bearer token-alice")
	idOpB, kOpB := Identity("Bearer token-bob")
	if kOpA != KindOpaque || kOpB != KindOpaque || idOpA != "Bearer token-alice" || idOpA == idOpB {
		t.Fatalf("Opaque mismatch: (%q,%q) (%q,%q)", idOpA, kOpA, idOpB, kOpB)
	}

	// Masked and unreadable values -> KindUnknown.
	unknownCases := []string{
		"",
		"   ",
		"[REDACTED]",
		"Bearer [REDACTED]",
		"Bearer REDACTED_abc123",
		"REDACTED-7",
		"Bearer ****",
		"AWS4-HMAC-SHA256 Credential=[REDACTED]/20261224/us-east-1/s3/aws4_request, SignedHeaders=host, Signature=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"AWS4-HMAC-SHA256 broken-header",
		"Basic not-valid-base64!!!",
		"Basic " + base64.StdEncoding.EncodeToString([]byte("no-colon")),
		"Digest realm=\"only-realm\"",
		"OAuth oauth_token=\"only-token\"",
		"Bearer eyJhbGciOiJIUzI1NiJ9.not-json-payload.c2ln",
	}
	for _, tc := range unknownCases {
		if id, k := Identity(tc); k != KindUnknown || id != "" {
			t.Fatalf("case %q: got (%q, %q), want (\"\", KindUnknown)", tc, id, k)
		}
	}
}
