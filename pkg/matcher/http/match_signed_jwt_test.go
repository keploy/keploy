package http

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func makeTestJWT(t *testing.T, header, claims map[string]interface{}, secret string) string {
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
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return hp + "." + sig
}

func jwtLoginClaims(exp int64, overrides map[string]interface{}) map[string]interface{} {
	c := map[string]interface{}{
		"username":   "ops-admin",
		"userId":     "user-101",
		"email":      "ops.admin@example.com",
		"role":       "admin",
		"cid":        "comp-acme-01",
		"cluster_id": "cluster-west-1",
		"exp":        exp,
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

func jwtHTTPPair(t *testing.T, recBody, liveBody string, recHdr, liveHdr map[string]string) (*models.TestCase, *models.HTTPResp) {
	t.Helper()
	rh := map[string]string{
		"Content-Type":   "application/json",
		"Content-Length": strconv.Itoa(len(recBody)),
	}
	lh := map[string]string{
		"Content-Type":   "application/json",
		"Content-Length": strconv.Itoa(len(liveBody)),
	}
	for k, v := range recHdr {
		rh[k] = v
	}
	for k, v := range liveHdr {
		lh[k] = v
	}
	tc := &models.TestCase{
		Name: "post-cluster-login-1",
		HTTPResp: models.HTTPResp{
			StatusCode: 200,
			Header:     rh,
			Body:       recBody,
		},
	}
	live := &models.HTTPResp{
		StatusCode: 200,
		Header:     lh,
		Body:       liveBody,
	}
	return tc, live
}

func TestMatch_SignedJWTResignedPassesWithNotice(t *testing.T) {
	hdr := map[string]interface{}{"alg": "HS256", "typ": "JWT"}
	recTok := makeTestJWT(t, hdr, jwtLoginClaims(1700000000, nil), "signing-key-a")
	liveTok := makeTestJWT(t, hdr, jwtLoginClaims(1700014400, nil), "signing-key-b")

	hdrKid1 := map[string]interface{}{"alg": "HS256", "typ": "JWT", "kid": "key-2026-11"}
	hdrKid2 := map[string]interface{}{"alg": "HS256", "typ": "JWT", "kid": "key-2026-12"}
	recKid := makeTestJWT(t, hdrKid1, jwtLoginClaims(1700000000, map[string]interface{}{
		"iat":       int64(1699985600),
		"nbf":       int64(1699985600),
		"auth_time": int64(1699985600),
		"jti":       "tok-id-111",
	}), "signing-key-a")
	liveKid := makeTestJWT(t, hdrKid2, jwtLoginClaims(1700014400, map[string]interface{}{
		"iat":       int64(1700000000),
		"nbf":       int64(1700000000),
		"auth_time": int64(1700000000),
		"jti":       "tok-id-222",
	}), "signing-key-b")

	cases := []struct {
		name           string
		recBody        string
		liveBody       string
		recHdr         map[string]string
		liveHdr        map[string]string
		ignoreOrdering bool
		compareAll     bool
	}{
		{
			name:     "login with new exp",
			recBody:  jsonBody(t, map[string]string{"token": recTok}),
			liveBody: jsonBody(t, map[string]string{"token": liveTok}),
		},
		{
			name:     "login with new exp, iat, nbf, auth_time, jti, and kid",
			recBody:  jsonBody(t, map[string]string{"token": recKid}),
			liveBody: jsonBody(t, map[string]string{"token": liveKid}),
		},
		{
			name:     "token nested in a list",
			recBody:  jsonBody(t, map[string]interface{}{"tokens": []string{recTok, recKid}, "items": []map[string]string{{"token": recTok}}}),
			liveBody: jsonBody(t, map[string]interface{}{"tokens": []string{liveTok, liveKid}, "items": []map[string]string{{"token": liveTok}}}),
		},
		{
			name:           "token nested in an unordered list",
			recBody:        jsonBody(t, map[string]interface{}{"tokens": []string{recTok, recKid}}),
			liveBody:       jsonBody(t, map[string]interface{}{"tokens": []string{liveKid, liveTok}}),
			ignoreOrdering: true,
		},
		{
			name:     "token inside a longer text (Bearer in JSON)",
			recBody:  jsonBody(t, map[string]string{"authorization": "Bearer " + recTok}),
			liveBody: jsonBody(t, map[string]string{"authorization": "Bearer " + liveTok}),
		},
		{
			name:     "token inside a longer text (Bearer in response header)",
			recBody:  `{"ok":true}`,
			liveBody: `{"ok":true}`,
			recHdr:   map[string]string{"Authorization": "Bearer " + recTok},
			liveHdr:  map[string]string{"Authorization": "Bearer " + liveTok},
		},
		{
			name:       "token inside plain text body (Bearer)",
			recBody:    "Bearer " + recTok + "\n",
			liveBody:   "Bearer " + liveTok + "\n",
			recHdr:     map[string]string{"Content-Type": "text/plain"},
			liveHdr:    map[string]string{"Content-Type": "text/plain"},
			compareAll: true,
		},
	}

	for _, tcCase := range cases {
		t.Run(tcCase.name, func(t *testing.T) {
			tc, live := jwtHTTPPair(t, tcCase.recBody, tcCase.liveBody, tcCase.recHdr, tcCase.liveHdr)
			core, logs := observer.New(zapcore.InfoLevel)
			logger := zap.New(core)

			var out bytes.Buffer
			pass, res := Match(tc, live, nil, tcCase.ignoreOrdering, tcCase.compareAll, logger, true, WithAutoHeaderNoise(true), WithConsole(&out))
			if !pass {
				t.Fatalf("expected re-signed JWT case %q to pass", tcCase.name)
			}
			foundNotice := false
			for _, entry := range logs.All() {
				if entry.Message == "same token, signed again" {
					foundNotice = true
					break
				}
			}
			if !foundNotice {
				t.Fatalf("expected visible info notice %q for %q, got logs=%v", "same token, signed again", tcCase.name, logs.All())
			}
			if res == nil || len(res.MatchNotices) == 0 || !strings.Contains(res.MatchNotices[0], "same token, signed again") {
				t.Fatalf("expected res.MatchNotices to contain %q for %q, got %+v", "same token, signed again", tcCase.name, res)
			}
			if !strings.Contains(out.String(), "same token, signed again") {
				t.Fatalf("expected pass output to contain %q for %q, got %q", "same token, signed again", tcCase.name, out.String())
			}

			// Normal keploy test quiet-pre-match path: Match(..., emitFailureLogs=false)
			// followed by PrintPassLine + PrintMatchNotices must also print the notice.
			var quietOut bytes.Buffer
			qPass, qRes := Match(tc, live, nil, tcCase.ignoreOrdering, tcCase.compareAll, zap.NewNop(), false, WithAutoHeaderNoise(true), WithConsole(&quietOut))
			if !qPass {
				t.Fatalf("expected quiet pre-match for %q to pass", tcCase.name)
			}
			PrintPassLine(tc, zap.NewNop(), WithConsole(&quietOut))
			PrintMatchNotices(tc, qRes, zap.NewNop(), WithConsole(&quietOut))
			if !strings.Contains(quietOut.String(), "same token, signed again") {
				t.Fatalf("expected PrintMatchNotices console output to contain %q for %q, got %q", "same token, signed again", tcCase.name, quietOut.String())
			}
		})
	}
}

func TestMatch_SignedJWTClaimChangesStayFailed(t *testing.T) {
	hdr := map[string]interface{}{"alg": "HS256", "typ": "JWT"}
	recTok := makeTestJWT(t, hdr, jwtLoginClaims(1700000000, nil), "signing-key-a")

	cases := []struct {
		name     string
		recBody  string
		liveBody string
	}{
		{
			name:     "another company stays red",
			recBody:  jsonBody(t, map[string]string{"token": recTok}),
			liveBody: jsonBody(t, map[string]string{"token": makeTestJWT(t, hdr, jwtLoginClaims(1700014400, map[string]interface{}{"cid": "comp-other-99"}), "signing-key-b")}),
		},
		{
			name:     "another user stays red",
			recBody:  jsonBody(t, map[string]string{"token": recTok}),
			liveBody: jsonBody(t, map[string]string{"token": makeTestJWT(t, hdr, jwtLoginClaims(1700014400, map[string]interface{}{"userId": "user-999"}), "signing-key-b")}),
		},
		{
			name:     "added claim stays red",
			recBody:  jsonBody(t, map[string]string{"token": recTok}),
			liveBody: jsonBody(t, map[string]string{"token": makeTestJWT(t, hdr, jwtLoginClaims(1700014400, map[string]interface{}{"superuser": true}), "signing-key-b")}),
		},
		{
			name:     "missing claim stays red",
			recBody:  jsonBody(t, map[string]string{"token": recTok}),
			liveBody: jsonBody(t, map[string]string{"token": makeTestJWT(t, hdr, jwtLoginClaims(1700014400, map[string]interface{}{"cid": nil}), "signing-key-b")}),
		},
		{
			name:     "removed exp stays red",
			recBody:  jsonBody(t, map[string]string{"token": recTok}),
			liveBody: jsonBody(t, map[string]string{"token": makeTestJWT(t, hdr, jwtLoginClaims(1700014400, map[string]interface{}{"exp": nil}), "signing-key-b")}),
		},
		{
			name:     "different alg stays red",
			recBody:  jsonBody(t, map[string]string{"token": recTok}),
			liveBody: jsonBody(t, map[string]string{"token": makeTestJWT(t, map[string]interface{}{"alg": "RS256", "typ": "JWT"}, jwtLoginClaims(1700014400, nil), "signing-key-b")}),
		},
		{
			name:     "different typ stays red",
			recBody:  jsonBody(t, map[string]string{"token": recTok}),
			liveBody: jsonBody(t, map[string]string{"token": makeTestJWT(t, map[string]interface{}{"alg": "HS256", "typ": "at+jwt"}, jwtLoginClaims(1700014400, nil), "signing-key-b")}),
		},
		{
			name:     "changed surrounding text around Bearer stays red",
			recBody:  jsonBody(t, map[string]string{"authorization": "Bearer " + recTok}),
			liveBody: jsonBody(t, map[string]string{"authorization": "Basic " + makeTestJWT(t, hdr, jwtLoginClaims(1700014400, nil), "signing-key-b")}),
		},
		{
			name:     "non-JWT random session tokens stay red without noise",
			recBody:  jsonBody(t, map[string]string{"token": "sess_a1b2c3d4e5f6"}),
			liveBody: jsonBody(t, map[string]string{"token": "sess_9z8y7x6w5v4u"}),
		},
	}

	for _, tcCase := range cases {
		t.Run(tcCase.name, func(t *testing.T) {
			tc, live := jwtHTTPPair(t, tcCase.recBody, tcCase.liveBody, nil, nil)
			pass, _ := Match(tc, live, nil, false, false, zap.NewNop(), false, WithAutoHeaderNoise(true))
			if pass {
				t.Fatalf("expected case %q to FAIL, but it passed", tcCase.name)
			}
		})
	}
}
