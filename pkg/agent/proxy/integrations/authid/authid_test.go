package authid

import (
	"encoding/base64"
	"net/url"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
)

func makeTestJWT(alg, payload, sig string) string {
	h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"` + alg + `","typ":"JWT"}`))
	p := base64.RawURLEncoding.EncodeToString([]byte(payload))
	if sig == "" {
		return h + "." + p + "."
	}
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
	if !strings.HasPrefix(id1, "sigv4:") || strings.Contains(id1, "AKIAIOSFODNN7EXAMPLE") {
		t.Fatalf("SigV4 id must be hashed and not expose raw key id: %q", id1)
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

func TestIdentity_JWTClaimsWithoutSubAndAlgNone(t *testing.T) {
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

	// Extra tenant claim names (tenant_id, tenantId, orgId, organization_id) keep tenants apart.
	for _, claim := range []string{"tenant_id", "tenantId", "orgId", "organization_id"} {
		t1 := "Bearer " + makeTestJWT("HS256", `{"sub":"1","`+claim+`":"acme","iat":10}`, "sig-tenant-a-1234567890")
		t2 := "Bearer " + makeTestJWT("HS256", `{"sub":"1","`+claim+`":"globex","iat":20}`, "sig-tenant-b-1234567890")
		id1, k1 := Identity(t1)
		id2, k2 := Identity(t2)
		if k1 != KindJWT || k2 != KindJWT || id1 == id2 {
			t.Fatalf("tenant claim %s must isolate tenants: %q(%q) vs %q(%q)", claim, id1, k1, id2, k2)
		}
	}

	// Without sub: Spring Security (user_name + client_id), .NET (nameid + unique_name),
	// and Node jsonwebtoken ({userId} + iss) keep distinct users apart while matching
	// rotating temporal claims for the same user.
	springAlice1 := "Bearer " + makeTestJWT("HS256", `{"user_name":"alice","client_id":"web","scope":["read"],"jti":"j1","iat":10}`, "sig-sp-1-1234567890")
	springAlice2 := "Bearer " + makeTestJWT("HS256", `{"user_name":"alice","client_id":"web","scope":["read"],"jti":"j2","iat":20}`, "sig-sp-2-1234567890")
	springBob := "Bearer " + makeTestJWT("HS256", `{"user_name":"bob","client_id":"web","scope":["read"],"jti":"j3","iat":20}`, "sig-sp-3-1234567890")
	sa1, ksa1 := Identity(springAlice1)
	sa2, ksa2 := Identity(springAlice2)
	sb, _ := Identity(springBob)
	if ksa1 != KindJWT || ksa2 != KindJWT || sa1 != sa2 || sa1 == sb {
		t.Fatalf("Spring JWT without sub mismatch: a1=%q a2=%q bob=%q", sa1, sa2, sb)
	}

	dotnetAlice := "Bearer " + makeTestJWT("RS256", `{"iss":"https://id.local","aud":"api","nameid":"u-1","unique_name":"alice","exp":100}`, "sig-dn-1-1234567890")
	dotnetBob := "Bearer " + makeTestJWT("RS256", `{"iss":"https://id.local","aud":"api","nameid":"u-2","unique_name":"bob","exp":100}`, "sig-dn-2-1234567890")
	da, kda := Identity(dotnetAlice)
	db, kdb := Identity(dotnetBob)
	if kda != KindJWT || kdb != KindJWT || da == db {
		t.Fatalf(".NET JWT without sub must isolate users: %q vs %q", da, db)
	}

	nodeAlice1 := "Bearer " + makeTestJWT("HS256", `{"iss":"app","userId":"42","iat":100,"rat":100}`, "sig-nd-1-1234567890")
	nodeAlice2 := "Bearer " + makeTestJWT("HS256", `{"iss":"app","userId":"42","iat":200,"rat":200}`, "sig-nd-2-1234567890")
	nodeBob := "Bearer " + makeTestJWT("HS256", `{"iss":"app","userId":"99","iat":100,"rat":100}`, "sig-nd-3-1234567890")
	na1, _ := Identity(nodeAlice1)
	na2, _ := Identity(nodeAlice2)
	nb, _ := Identity(nodeBob)
	if na1 != na2 || na1 == nb {
		t.Fatalf("Node JWT without sub mismatch: a1=%q a2=%q bob=%q", na1, na2, nb)
	}
	if strings.Contains(na1, "userId") || !strings.HasPrefix(na1, "jwt:") || len(na1) != len("jwt:")+64 {
		t.Fatalf("JWT id must be hashed and not expose claims: %q", na1)
	}

	// Django simplejwt ({user_id, iat, exp}) without sub keeps users apart.
	djU1 := "Bearer " + makeTestJWT("HS256", `{"user_id":101,"iat":100,"exp":400}`, "sig-dj-1-1234567890")
	djU2 := "Bearer " + makeTestJWT("HS256", `{"user_id":101,"iat":200,"exp":500}`, "sig-dj-2-1234567890")
	djSvc := "Bearer " + makeTestJWT("HS256", `{"user_id":999,"iat":100,"exp":400}`, "sig-dj-3-1234567890")
	idDJ1, kDJ1 := Identity(djU1)
	idDJ2, kDJ2 := Identity(djU2)
	idDJSvc, _ := Identity(djSvc)
	if kDJ1 != KindJWT || kDJ2 != KindJWT || idDJ1 != idDJ2 || idDJ1 == idDJSvc {
		t.Fatalf("Django simplejwt mismatch: %q(%q) %q(%q) svc=%q", idDJ1, kDJ1, idDJ2, kDJ2, idDJSvc)
	}

	// Constant sub ("auth") with distinct userId claims must stay apart, while
	// two tokens for the same (sub, userId) with rotating temporal claims match.
	constSubA1 := "Bearer " + makeTestJWT("HS256", `{"sub":"auth","userId":101,"iat":1,"exp":100,"jti":"a1","rat":1}`, "sig-cs-1-1234567890")
	constSubA2 := "Bearer " + makeTestJWT("HS256", `{"sub":"auth","userId":101,"iat":2,"exp":200,"jti":"a2","rat":2}`, "sig-cs-2-1234567890")
	constSubB := "Bearer " + makeTestJWT("HS256", `{"sub":"auth","userId":202,"iat":1,"exp":100,"jti":"b1","rat":1}`, "sig-cs-3-1234567890")
	csA1, kCSA1 := Identity(constSubA1)
	csA2, kCSA2 := Identity(constSubA2)
	csB, kCSB := Identity(constSubB)
	if kCSA1 != KindJWT || kCSA2 != KindJWT || kCSB != KindJWT || csA1 != csA2 || csA1 == csB {
		t.Fatalf("constant-sub + userId JWT mismatch: a1=%q a2=%q b=%q", csA1, csA2, csB)
	}

	// alg:none (Firebase Auth emulator) with empty signature reads claims normally.
	fb1 := "Bearer " + makeTestJWT("none", `{"iss":"https://securetoken.google.com/demo","sub":"uid-1","iat":10,"exp":20}`, "")
	fb2 := "Bearer " + makeTestJWT("none", `{"iss":"https://securetoken.google.com/demo","sub":"uid-1","iat":30,"exp":40}`, "")
	fbBob := "Bearer " + makeTestJWT("none", `{"iss":"https://securetoken.google.com/demo","sub":"uid-2","iat":10,"exp":20}`, "")
	idFB1, kFB1 := Identity(fb1)
	idFB2, kFB2 := Identity(fb2)
	idFBBob, _ := Identity(fbBob)
	if kFB1 != KindJWT || kFB2 != KindJWT || idFB1 != idFB2 || idFB1 == idFBBob {
		t.Fatalf("alg:none JWT mismatch: fb1=%q(%q) fb2=%q(%q) bob=%q", idFB1, kFB1, idFB2, kFB2, idFBBob)
	}

	// JWT with only volatile claims has no readable user identity -> KindUnknown.
	anonJWT := "Bearer " + makeTestJWT("HS256", `{"iat":1700000001,"exp":1700003601}`, "sig-anon-1234567890")
	if id, k := Identity(anonJWT); k != KindUnknown || id != "" {
		t.Fatalf("JWT without identity claims must be KindUnknown, got (%q, %q)", id, k)
	}
}

func TestIdentity_BasicDigestOAuth1SignedSchemesOpaqueAndUnknown(t *testing.T) {
	// Basic: SHA-256 of username (never raw secret such as Stripe key), ignores password.
	b1 := "Basic " + base64.StdEncoding.EncodeToString([]byte("sk_live_secret_key_123:pass-1"))
	b2 := "Basic " + base64.StdEncoding.EncodeToString([]byte("sk_live_secret_key_123:pass-2"))
	bBob := "Basic " + base64.StdEncoding.EncodeToString([]byte("bob:pass-1"))
	idB1, kB1 := Identity(b1)
	idB2, kB2 := Identity(b2)
	idBBob, _ := Identity(bBob)
	if kB1 != KindBasic || kB2 != KindBasic || idB1 != idB2 || idB1 == idBBob {
		t.Fatalf("Basic identity mismatch: %q(%q) %q(%q) bob=%q", idB1, kB1, idB2, kB2, idBBob)
	}
	if strings.Contains(idB1, "sk_live_secret_key_123") {
		t.Fatalf("Basic id must not expose raw credential: %q", idB1)
	}

	// Basic with empty username (Azure DevOps ":<PAT>"): distinct PATs stay distinct and hashed.
	pat1 := "Basic " + base64.StdEncoding.EncodeToString([]byte(":azdo-pat-token-one"))
	pat2 := "Basic " + base64.StdEncoding.EncodeToString([]byte(":azdo-pat-token-two"))
	idP1, kP1 := Identity(pat1)
	idP2, kP2 := Identity(pat2)
	if kP1 != KindBasic || kP2 != KindBasic || idP1 == idP2 {
		t.Fatalf("Basic empty-user PAT mismatch: %q(%q) vs %q(%q)", idP1, kP1, idP2, kP2)
	}
	if strings.Contains(idP1, "azdo-pat-token-one") {
		t.Fatalf("Basic PAT id must not expose raw PAT: %q", idP1)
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

	// SharedKey / SharedKeyLite / AWS S3 v2 / custom colon schemes (OSS):
	// account prefix before last ':', drops per-call signature.
	sk1, ksk1 := Identity("SharedKey myacct:sigOneBase64==")
	sk2, ksk2 := Identity("SharedKey myacct:sigTwoBase64==")
	skOther, _ := Identity("SharedKey otheracct:sigOneBase64==")
	if ksk1 != KindSharedKey || ksk2 != KindSharedKey || sk1 != sk2 || sk1 == skOther {
		t.Fatalf("SharedKey mismatch: %q(%q) %q(%q) other=%q", sk1, ksk1, sk2, ksk2, skOther)
	}
	skl1, kskl1 := Identity("SharedKeyLite myacct:sigOne==")
	skl2, kskl2 := Identity("SharedKeyLite myacct:sigTwo==")
	if kskl1 != KindSharedKey || kskl2 != KindSharedKey || skl1 != skl2 || skl1 == sk1 {
		t.Fatalf("SharedKeyLite mismatch: %q(%q) %q(%q)", skl1, kskl1, skl2, kskl2)
	}
	oss1, koss1 := Identity("OSS ak-alice:sigOne==")
	oss2, koss2 := Identity("OSS ak-alice:sigTwo==")
	ossOther, _ := Identity("OSS ak-bob:sigOne==")
	if koss1 != KindSharedKey || koss2 != KindSharedKey || oss1 != oss2 || oss1 == ossOther {
		t.Fatalf("OSS colon scheme mismatch: %q(%q) %q(%q) other=%q", oss1, koss1, oss2, koss2, ossOther)
	}
	aws1, kaws1 := Identity("AWS AKIA1111:hmacOne=")
	aws2, kaws2 := Identity("AWS AKIA1111:hmacTwo=")
	awsOther, _ := Identity("AWS AKIA2222:hmacOne=")
	if kaws1 != KindSharedKey || kaws2 != KindSharedKey || aws1 != aws2 || aws1 == awsOther {
		t.Fatalf("AWS v2 mismatch: %q(%q) %q(%q) other=%q", aws1, kaws1, aws2, kaws2, awsOther)
	}
	hm1, khm1 := Identity("HMAC-SHA256 Credential=acct-1&SignedHeaders=x-ms-date;host&Date=20261224&Signature=sigOne==")
	hm2, khm2 := Identity("HMAC-SHA256 Credential=acct-1&SignedHeaders=x-ms-date;host&Date=20261225&Signature=sigTwo==")
	hmOther, _ := Identity("HMAC-SHA256 Credential=acct-2&SignedHeaders=x-ms-date;host&Date=20261224&Signature=sigOne==")
	if khm1 != KindSharedKey || khm2 != KindSharedKey || hm1 != hm2 || hm1 == hmOther {
		t.Fatalf("HMAC-SHA256 mismatch: %q(%q) %q(%q) other=%q", hm1, khm1, hm2, khm2, hmOther)
	}
	if strings.Contains(hm1, "acct-1") {
		t.Fatalf("HMAC-SHA256 id must be hashed: %q", hm1)
	}
	// Colon-separated HMAC scheme (e.g. APIAuth-HMAC-SHA256 id:sig) keeps account only.
	hmc1, khmc1 := Identity("APIAuth-HMAC-SHA256 acctA:sigOne==")
	hmc2, khmc2 := Identity("APIAuth-HMAC-SHA256 acctA:sigTwo==")
	hmcOther, _ := Identity("APIAuth-HMAC-SHA256 acctB:sigOne==")
	if khmc1 != KindSharedKey || khmc2 != KindSharedKey || hmc1 != hmc2 || hmc1 == hmcOther {
		t.Fatalf("HMAC colon scheme mismatch: %q(%q) %q(%q) other=%q", hmc1, khmc1, hmc2, khmc2, hmcOther)
	}
	// Signing date inside HMAC Credential (YYYYMMDD or YYYY-MM-DD) is stripped across days.
	tc1, ktc1 := Identity("TC3-HMAC-SHA256 Credential=id1/2026-12-24/cvm/tc3_request, SignedHeaders=host, Signature=aaa111")
	tc2, ktc2 := Identity("TC3-HMAC-SHA256 Credential=id1/2026-12-25/cvm/tc3_request, SignedHeaders=host, Signature=bbb222")
	tcOther, _ := Identity("TC3-HMAC-SHA256 Credential=id2/2026-12-24/cvm/tc3_request, SignedHeaders=host, Signature=aaa111")
	if ktc1 != KindSharedKey || ktc2 != KindSharedKey || tc1 != tc2 || tc1 == tcOther {
		t.Fatalf("TC3-HMAC-SHA256 date strip mismatch: %q(%q) %q(%q) other=%q", tc1, ktc1, tc2, ktc2, tcOther)
	}
	volc1, kvolc1 := Identity("HMAC-SHA256 Credential=AK1/20261224/cn-north-1/s3/request&Signature=aaa111")
	volc2, kvolc2 := Identity("HMAC-SHA256 Credential=AK1/20261225/cn-north-1/s3/request&Signature=bbb222")
	if kvolc1 != KindSharedKey || kvolc2 != KindSharedKey || volc1 != volc2 {
		t.Fatalf("HMAC-SHA256 compact date strip mismatch: %q(%q) %q(%q)", volc1, kvolc1, volc2, kvolc2)
	}

	// HTTP Signature (keyId) and Hawk (id) drop per-call signatures/nonces/ts.
	hs1, khs1 := Identity(`Signature keyId="rsa-key-1",algorithm="rsa-sha256",signature="abc=="`)
	hs2, khs2 := Identity(`Signature keyId="rsa-key-1",algorithm="rsa-sha256",signature="xyz=="`)
	hsOther, _ := Identity(`Signature keyId="rsa-key-2",algorithm="rsa-sha256",signature="abc=="`)
	if khs1 != KindSignature || khs2 != KindSignature || hs1 != hs2 || hs1 == hsOther {
		t.Fatalf("Signature mismatch: %q(%q) %q(%q) other=%q", hs1, khs1, hs2, khs2, hsOther)
	}
	hk1, khk1 := Identity(`Hawk id="dh37fgj492je", ts="1353832234", nonce="j4h3g2", mac="a1b2=="`)
	hk2, khk2 := Identity(`Hawk id="dh37fgj492je", ts="1353832299", nonce="z9y8x7", mac="c3d4=="`)
	hkOther, _ := Identity(`Hawk id="other-id", ts="1353832234", nonce="j4h3g2", mac="a1b2=="`)
	if khk1 != KindHawk || khk2 != KindHawk || hk1 != hk2 || hk1 == hkOther {
		t.Fatalf("Hawk mismatch: %q(%q) %q(%q) other=%q", hk1, khk1, hk2, khk2, hkOther)
	}

	// Opaque tokens: hashed (no raw secret in id), distinct tokens stay distinct.
	idOpA, kOpA := Identity("Bearer token-alice-secret")
	idOpB, kOpB := Identity("Bearer token-bob-secret")
	if kOpA != KindOpaque || kOpB != KindOpaque || idOpA == idOpB {
		t.Fatalf("Opaque mismatch: (%q,%q) (%q,%q)", idOpA, kOpA, idOpB, kOpB)
	}
	if strings.Contains(idOpA, "token-alice-secret") {
		t.Fatalf("Opaque id must not expose raw secret: %q", idOpA)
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
		"Basic " + base64.StdEncoding.EncodeToString([]byte(":")),
		"Digest realm=\"only-realm\"",
		"OAuth oauth_token=\"only-token\"",
		"SharedKey no-colon",
		"Signature algorithm=\"rsa-sha256\"",
		"Hawk ts=\"123\"",
		"Bearer eyJhbGciOiJIUzI1NiJ9.not-json-payload.c2ln",
	}
	for _, tc := range unknownCases {
		if id, k := Identity(tc); k != KindUnknown || id != "" {
			t.Fatalf("case %q: got (%q, %q), want (\"\", KindUnknown)", tc, id, k)
		}
	}
}

func TestIdentityRecorded_LegacyObfuscationReturnsUnknown(t *testing.T) {
	// Legacy record-time obfuscation scrambles letters/digits while keeping
	// punctuation and "Bearer ", and stores an anchored regex in Mock.Noise.
	cases := []struct {
		name  string
		value string
		noise []string
	}{
		{
			name:  "legacy obfuscated JWT keeps Bearer prefix",
			value: "Bearer xYzAbCdEfGhIjK.qWeRtYuIoPaSdFgHjKl.zXcVbNm1234567890",
			noise: []string{`^xYzAbCdEfGhIjK\.qWeRtYuIoPaSdFgHjKl\.zXcVbNm1234567890$`},
		},
		{
			name:  "legacy obfuscated SigV4 header",
			value: "QRT9-ABCD-XYZ123 BcdEfGhIjK=ZXCVBNMASDFGHJKLQWER/98765432/ab-cd-9/x9/qrs9_tuvwxyz",
			noise: []string{`^QRT9-ABCD-XYZ123 BcdEfGhIjK=ZXCVBNMASDFGHJKLQWER/98765432/ab-cd-9/x9/qrs9_tuvwxyz$`},
		},
		{
			name:  "legacy obfuscated Basic header",
			value: "XyZpq WxYzAbCdEfGhIjKlMnOpQr==",
			noise: []string{`^XyZpq WxYzAbCdEfGhIjKlMnOpQr==$`},
		},
		{
			name:  "legacy obfuscated fixed token",
			value: "Bearer mNpQrStUvWxYz98765",
			noise: []string{`^mNpQrStUvWxYz98765$`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			nc := util.NewNoiseChecker(tc.noise)
			if id, k := IdentityRecorded(tc.value, nc); k != KindUnknown || id != "" {
				t.Fatalf("IdentityRecorded(%q) = (%q, %q), want (\"\", KindUnknown)", tc.value, id, k)
			}
		})
	}

	// Explicit caller masking hook (e.g. format-preserving or encrypt masking).
	if id, k := IdentityWithMask("Bearer "+makeTestJWT("HS256", `{"sub":"alice","iat":1}`, "sig-1234567890"), true); k != KindUnknown || id != "" {
		t.Fatalf("IdentityWithMask(..., true) = (%q, %q), want (\"\", KindUnknown)", id, k)
	}
}

func FuzzIdentity(f *testing.F) {
	f.Add(strings.Repeat("A", 65536))
	f.Add(`Digest username="`)
	f.Add(`OAuth =,=`)
	f.Add(`Digest username*='`)
	f.Add("Bearer " + makeTestJWT("HS256", `{"a":{"b":{"c":{"d":{"e":{"f":"v"}}}}}}`, "sig"))
	f.Add("\xff\xfe\xfd")
	f.Add("https://s3.amazonaws.com/k?X-Amz-Credential=AKIA/20261224/us-east-1/s3/aws4_request;bad")
	f.Fuzz(func(t *testing.T, s string) {
		_, _ = Identity(s)
		_, _ = IdentityFromURL(s)
	})
}
