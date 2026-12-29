package matcher

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
	"sync"
	"testing"
)

func buildSignedJWT(t *testing.T, header, claims map[string]interface{}, secret string) string {
	t.Helper()
	hb, err := json.Marshal(header)
	if err != nil {
		t.Fatalf("marshal header: %v", err)
	}
	cb, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal claims: %v", err)
	}
	hp := base64.RawURLEncoding.EncodeToString(hb) + "." + base64.RawURLEncoding.EncodeToString(cb)
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(hp))
	return hp + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func TestSameSignedJWTExceptTimeAndSig(t *testing.T) {
	hdr := map[string]interface{}{"alg": "HS256", "typ": "JWT"}
	baseClaims := func(overrides map[string]interface{}) map[string]interface{} {
		c := map[string]interface{}{
			"cid":    "company-alpha",
			"userId": "user-42",
			"email":  "alice@example.com",
			"role":   "owner",
			"meta":   map[string]interface{}{"tier": "pro", "flags": []interface{}{"a", "b"}},
			"exp":    int64(1700000000),
		}
		for k, v := range overrides {
			if v == nil {
				delete(c, k)
				continue
			}
			c[k] = v
		}
		return c
	}

	rec := buildSignedJWT(t, hdr, baseClaims(nil), "key-1")
	liveExp := buildSignedJWT(t, hdr, baseClaims(map[string]interface{}{"exp": int64(1700014400)}), "key-2")

	recAllVolatile := buildSignedJWT(t,
		map[string]interface{}{"alg": "RS256", "typ": "JWT", "kid": "k-old"},
		baseClaims(map[string]interface{}{"iat": int64(1699980000), "nbf": int64(1699980000), "auth_time": int64(1699980000), "jti": "jti-1"}),
		"key-1")
	liveAllVolatile := buildSignedJWT(t,
		map[string]interface{}{"alg": "RS256", "typ": "JWT", "kid": "k-new"},
		baseClaims(map[string]interface{}{"exp": int64(1700020000), "iat": int64(1700005000), "nbf": int64(1700005000), "auth_time": int64(1700005000), "jti": "jti-2"}),
		"key-2")

	t.Run("matching cases", func(t *testing.T) {
		cases := []struct {
			name      string
			rec, live string
		}{
			{"bare JWT new exp and sig", rec, liveExp},
			{"identical valid JWT", rec, rec},
			{"all volatile claims and kid rotation", recAllVolatile, liveAllVolatile},
			{"Bearer prefix", "Bearer " + rec, "Bearer " + liveExp},
			{"cookie wrapper", "session=" + rec + "; Path=/; HttpOnly", "session=" + liveExp + "; Path=/; HttpOnly"},
			{"two JWTs in one string", "access=" + rec + " refresh=" + recAllVolatile, "access=" + liveExp + " refresh=" + liveAllVolatile},
			{"no typ header on either side", buildSignedJWT(t, map[string]interface{}{"alg": "HS256"}, baseClaims(nil), "k1"), buildSignedJWT(t, map[string]interface{}{"alg": "HS256"}, baseClaims(map[string]interface{}{"exp": int64(1700014400)}), "k2")},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if !SameSignedJWTExceptTimeAndSig(tc.rec, tc.live) {
					t.Fatalf("expected true for %q", tc.name)
				}
			})
		}
	})

	t.Run("rejecting cases", func(t *testing.T) {
		algNone := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`)) + "." +
			base64.RawURLEncoding.EncodeToString([]byte(`{"cid":"company-alpha","exp":1700000000}`)) + "." +
			base64.RawURLEncoding.EncodeToString([]byte("sig"))
		algNone2 := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`)) + "." +
			base64.RawURLEncoding.EncodeToString([]byte(`{"cid":"company-alpha","exp":1700014400}`)) + "." +
			base64.RawURLEncoding.EncodeToString([]byte("sig2"))
		emptySig := strings.Join(strings.Split(rec, ".")[:2], ".") + "."

		cases := []struct {
			name      string
			rec, live string
		}{
			{"different company cid", rec, buildSignedJWT(t, hdr, baseClaims(map[string]interface{}{"cid": "company-beta"}), "key-2")},
			{"different userId", rec, buildSignedJWT(t, hdr, baseClaims(map[string]interface{}{"userId": "user-99"}), "key-2")},
			{"different email", rec, buildSignedJWT(t, hdr, baseClaims(map[string]interface{}{"email": "bob@example.com"}), "key-2")},
			{"different nested claim", rec, buildSignedJWT(t, hdr, baseClaims(map[string]interface{}{"meta": map[string]interface{}{"tier": "enterprise", "flags": []interface{}{"a", "b"}}}), "key-2")},
			{"added claim", rec, buildSignedJWT(t, hdr, baseClaims(map[string]interface{}{"extra": true}), "key-2")},
			{"missing claim", rec, buildSignedJWT(t, hdr, baseClaims(map[string]interface{}{"role": nil}), "key-2")},
			{"removed exp claim", rec, buildSignedJWT(t, hdr, baseClaims(map[string]interface{}{"exp": nil}), "key-2")},
			{"added jti claim", rec, buildSignedJWT(t, hdr, baseClaims(map[string]interface{}{"jti": "new-id"}), "key-2")},
			{"non-numeric exp", rec, buildSignedJWT(t, hdr, baseClaims(map[string]interface{}{"exp": "never"}), "key-2")},
			{"non-string jti", recAllVolatile, buildSignedJWT(t, map[string]interface{}{"alg": "RS256", "typ": "JWT", "kid": "k-new"}, baseClaims(map[string]interface{}{"iat": int64(1700005000), "nbf": int64(1700005000), "auth_time": int64(1700005000), "jti": 12345}), "key-2")},
			{"different alg", rec, buildSignedJWT(t, map[string]interface{}{"alg": "RS256", "typ": "JWT"}, baseClaims(map[string]interface{}{"exp": int64(1700014400)}), "key-2")},
			{"different typ", rec, buildSignedJWT(t, map[string]interface{}{"alg": "HS256", "typ": "at+jwt"}, baseClaims(map[string]interface{}{"exp": int64(1700014400)}), "key-2")},
			{"extra header field", rec, buildSignedJWT(t, map[string]interface{}{"alg": "HS256", "typ": "JWT", "cty": "JWT"}, baseClaims(map[string]interface{}{"exp": int64(1700014400)}), "key-2")},
			{"non-string kid", recAllVolatile, buildSignedJWT(t, map[string]interface{}{"alg": "RS256", "typ": "JWT", "kid": 7}, baseClaims(map[string]interface{}{"iat": int64(1700005000), "nbf": int64(1700005000), "auth_time": int64(1700005000), "jti": "jti-2"}), "key-2")},
			{"alg none rejected", algNone, algNone2},
			{"empty signature rejected", emptySig, liveExp},
			{"four segment token rejected", rec + ".extra", liveExp + ".extra"},
			{"surrounding text changed", "Bearer " + rec, "Basic " + liveExp},
			{"trailing text changed", "Bearer " + rec + " ok", "Bearer " + liveExp + " bad"},
			{"second JWT in string has wrong company", "a=" + rec + " b=" + rec, "a=" + liveExp + " b=" + buildSignedJWT(t, hdr, baseClaims(map[string]interface{}{"cid": "other"}), "key-2")},
			{"plain non-JWT strings", "sess_abc123", "sess_def456"},
			{"identical non-JWT strings", "hello.world.again", "hello.world.again"},
			{"one JWT one random string", rec, "not-a-jwt-token"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if SameSignedJWTExceptTimeAndSig(tc.rec, tc.live) {
					t.Fatalf("expected false for %q", tc.name)
				}
			})
		}
	})
}

func TestBodyNoiseAndRiskIgnoreResignedJWTOnly(t *testing.T) {
	hdr := map[string]interface{}{"alg": "HS256", "typ": "JWT"}
	recTok := buildSignedJWT(t, hdr, map[string]interface{}{"cid": "comp-1", "userId": "u-1", "exp": int64(1700000000)}, "k1")
	liveTok := buildSignedJWT(t, hdr, map[string]interface{}{"cid": "comp-1", "userId": "u-1", "exp": int64(1700014400)}, "k2")
	otherCompTok := buildSignedJWT(t, hdr, map[string]interface{}{"cid": "comp-2", "userId": "u-1", "exp": int64(1700014400)}, "k2")

	expJSON := `{"token":"` + recTok + `","updatedAt":"2026-12-29T20:00:00Z"}`
	actSameJSON := `{"token":"` + liveTok + `","updatedAt":"2026-12-29T20:05:00Z"}`
	actOtherJSON := `{"token":"` + otherCompTok + `","updatedAt":"2026-12-29T20:05:00Z"}`

	paths, skipped := BodyNoiseFromJSONDiff(expJSON, actSameJSON, nil, false)
	if len(skipped) != 0 || len(paths) != 1 || paths[0] != "updatedAt" {
		t.Fatalf("expected only updatedAt emitted (never blanket token for re-signed JWT), got paths=%v skipped=%v", paths, skipped)
	}

	assess, err := ComputeFailureAssessmentJSON(expJSON, actSameJSON, nil, false)
	if err != nil {
		t.Fatalf("ComputeFailureAssessmentJSON: %v", err)
	}
	if len(assess.ValueChanges) != 1 || assess.ValueChanges[0] != "updatedAt" {
		t.Fatalf("expected ValueChanges=[updatedAt], got %v", assess.ValueChanges)
	}

	assessOther, err := ComputeFailureAssessmentJSON(expJSON, actOtherJSON, nil, false)
	if err != nil {
		t.Fatalf("ComputeFailureAssessmentJSON other company: %v", err)
	}
	foundToken := false
	for _, vc := range assessOther.ValueChanges {
		if vc == "token" {
			foundToken = true
			break
		}
	}
	if !foundToken {
		t.Fatalf("expected wrong-company JWT reported in ValueChanges, got %v", assessOther.ValueChanges)
	}
}

func TestContainmentPairAllPropagatesJWTResignedFields(t *testing.T) {
	hdr := map[string]interface{}{"alg": "HS256", "typ": "JWT"}
	rec1 := buildSignedJWT(t, hdr, map[string]interface{}{"cid": "c1", "userId": "u1", "exp": int64(1700000000)}, "k1")
	live1 := buildSignedJWT(t, hdr, map[string]interface{}{"cid": "c1", "userId": "u1", "exp": int64(1700014400)}, "k2")
	rec2 := buildSignedJWT(t, hdr, map[string]interface{}{"cid": "c1", "userId": "u2", "exp": int64(1700000000)}, "k1")

	expected := map[string]interface{}{
		"items": []interface{}{
			map[string]interface{}{"token": rec1},
			map[string]interface{}{"token": rec2},
		},
	}
	actual := map[string]interface{}{
		"items": []interface{}{
			map[string]interface{}{"token": rec2, "extra": "ok"},
			map[string]interface{}{"token": live1, "extra": "ok"},
		},
	}

	c := &containment{budget: containmentBudget}
	res, err := matchJSONWithNoiseHandlingIndexed("", expected, actual, noiseIndex{}, nil, true, false, c)
	if err != nil || !res.matches {
		t.Fatalf("expected containment match for unordered JWT list, got matches=%v err=%v", res.matches, err)
	}
	if len(res.jwtResignedFields) != 1 || res.jwtResignedFields[0] != "body.items.token" {
		t.Fatalf("expected jwtResignedFields=[body.items.token], got %v", res.jwtResignedFields)
	}
}

func TestUnorderedJWTListMultiplicityAndConcurrency(t *testing.T) {
	hdr := map[string]interface{}{"alg": "HS256", "typ": "JWT"}
	tokA1 := buildSignedJWT(t, hdr, map[string]interface{}{"cid": "c1", "userId": "uA", "exp": int64(1700000000)}, "k1")
	tokA2 := buildSignedJWT(t, hdr, map[string]interface{}{"cid": "c1", "userId": "uA", "exp": int64(1700000100)}, "k2")
	tokA3 := buildSignedJWT(t, hdr, map[string]interface{}{"cid": "c1", "userId": "uA", "exp": int64(1700000200)}, "k3")
	tokA4 := buildSignedJWT(t, hdr, map[string]interface{}{"cid": "c1", "userId": "uA", "exp": int64(1700000300)}, "k4")
	tokA5 := buildSignedJWT(t, hdr, map[string]interface{}{"cid": "c1", "userId": "uA", "exp": int64(1700000400)}, "k5")
	tokB1 := buildSignedJWT(t, hdr, map[string]interface{}{"cid": "c1", "userId": "uB", "exp": int64(1700000000)}, "k1")
	tokB2 := buildSignedJWT(t, hdr, map[string]interface{}{"cid": "c1", "userId": "uB", "exp": int64(1700000100)}, "k2")

	// [A, A, B] vs [A', B', A'] must match; [A, A, B] vs [A', A', A'] must fail.
	exp := map[string]interface{}{"tokens": []interface{}{tokA1, tokA2, tokB1}}
	actPass := map[string]interface{}{"tokens": []interface{}{tokA3, tokB2, tokA4}}
	actFail := map[string]interface{}{"tokens": []interface{}{tokA3, tokA4, tokA5}}

	resPass, err := matchJSONWithNoiseHandlingIndexed("", exp, actPass, noiseIndex{}, nil, true, false, nil)
	if err != nil || !resPass.matches {
		t.Fatalf("expected [A,A,B] unordered match against [A',B',A'], got matches=%v err=%v", resPass.matches, err)
	}
	resFail, err := matchJSONWithNoiseHandlingIndexed("", exp, actFail, noiseIndex{}, nil, true, false, nil)
	if err == nil && resFail.matches {
		t.Fatal("expected [A,A,B] unordered match against [A',A',A'] to fail")
	}

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				if !SameSignedJWTExceptTimeAndSig(tokA1, tokA3) {
					t.Error("concurrent match unexpectedly returned false")
				}
				if SameSignedJWTExceptTimeAndSig(tokA1, tokB1) {
					t.Error("concurrent mismatch unexpectedly returned true")
				}
			}
		}()
	}
	wg.Wait()
}
