package proxy

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestStrictHTTP_StartupLoginTokenRenewalInsideOpenTestAndGap(t *testing.T) {
	makeJWT := func(claims map[string]any, sig string) string {
		hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
		raw, err := json.Marshal(claims)
		if err != nil {
			t.Fatalf("marshal claims: %v", err)
		}
		pay := base64.RawURLEncoding.EncodeToString(raw)
		return hdr + "." + pay + "." + base64.RawURLEncoding.EncodeToString([]byte(sig))
	}

	countUncertainNotices := func(mm *MockManager) int {
		total := 0
		for _, cm := range mm.GetConsumedMocks() {
			if cm.UncertainAnswerCount > 0 {
				total += cm.UncertainAnswerCount
			} else {
				total += len(cm.UncertainAnswers)
			}
		}
		return total
	}

	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	now := t0.Add(2 * time.Hour)

	tokRec := makeJWT(map[string]any{
		"sub": "svc-billing-app",
		"iss": "https://idp.example.com",
		"aud": "https://login.example.com/token",
		"iat": t0.Unix(),
		"exp": t0.Add(time.Hour).Unix(),
		"nbf": t0.Unix(),
		"jti": "jti-rec-1",
	}, "sig-rec-1111111111111111")

	tokRenewed := makeJWT(map[string]any{
		"sub": "svc-billing-app",
		"iss": "https://idp.example.com",
		"aud": "https://login.example.com/token",
		"iat": now.Unix(),
		"exp": now.Add(time.Hour).Unix(),
		"nbf": now.Unix(),
		"jti": "jti-live-2",
	}, "sig-live-2222222222222222")

	tokDiffSub := makeJWT(map[string]any{
		"sub": "svc-other-app",
		"iss": "https://idp.example.com",
		"aud": "https://login.example.com/token",
		"iat": now.Unix(),
		"exp": now.Add(time.Hour).Unix(),
		"nbf": now.Unix(),
		"jti": "jti-sub-3",
	}, "sig-sub-3333333333333333")

	tokDiffIss := makeJWT(map[string]any{
		"sub": "svc-billing-app",
		"iss": "https://other-idp.example.com",
		"aud": "https://login.example.com/token",
		"iat": now.Unix(),
		"exp": now.Add(time.Hour).Unix(),
		"nbf": now.Unix(),
		"jti": "jti-iss-4",
	}, "sig-iss-4444444444444444")

	tokDiffAud := makeJWT(map[string]any{
		"sub": "svc-billing-app",
		"iss": "https://idp.example.com",
		"aud": "https://other-aud.example.com/token",
		"iat": now.Unix(),
		"exp": now.Add(time.Hour).Unix(),
		"nbf": now.Unix(),
		"jti": "jti-aud-5",
	}, "sig-aud-5555555555555555")

	tokWorkloadRec := makeJWT(map[string]any{
		"sub": "system:serviceaccount:shop:api",
		"iss": "https://oidc.cluster-a.example",
		"aud": []string{"sts.amazonaws.com"},
		"iat": t0.Unix(),
		"exp": t0.Add(time.Hour).Unix(),
		"jti": "jti-wl-1",
	}, "sig-wl-1111111111111111")

	tokWorkloadOther := makeJWT(map[string]any{
		"sub": "system:serviceaccount:shop:worker",
		"iss": "https://oidc.cluster-b.example",
		"aud": []string{"sts.alt.amazonaws.com"},
		"iat": now.Unix(),
		"exp": now.Add(time.Hour).Unix(),
		"jti": "jti-wl-2",
	}, "sig-wl-2222222222222222")

	stsForm := func(roleArn, sessionName, tok string) string {
		v := url.Values{}
		v.Set("Action", "AssumeRoleWithWebIdentity")
		v.Set("Version", "2011-06-15")
		v.Set("RoleArn", roleArn)
		v.Set("RoleSessionName", sessionName)
		v.Set("WebIdentityToken", tok)
		return v.Encode()
	}

	setupMM := func(t *testing.T, exact bool, startupMocks []*models.Mock) *MockManager {
		t.Helper()
		for _, m := range startupMocks {
			m.TestModeInfo.IsFiltered = false
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.LifetimeDerived = true
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
		}
		mOwn := makeDynHTTPMock("own-health", http.MethodGet, "api.local", "/health", "", "", `{"ok":true}`, t0.Add(100*time.Millisecond))
		mOwn.TestModeInfo.IsFiltered = true
		mOwn.TestModeInfo.Lifetime = models.LifetimePerTest
		mOwn.TestModeInfo.LifetimeDerived = true
		mOwn.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest

		mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(exact)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		all := append([]*models.Mock{mOwn}, startupMocks...)
		wireRecordedAllForTest(mm, all)
		mm.SetMocksWithWindow([]*models.Mock{mOwn}, startupMocks, t0, t0.Add(2*time.Second))
		if exact {
			mm.ServeExactTest("tc-login-1", []*models.Mock{mOwn})
		}
		return mm
	}

	// Baseline control: non-exact matching serves renewed start-up token calls with 200.
	t.Run("non_exact_control_serves_startup_renewal", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "")
		mStart := makeDynHTTPMock("start-msal-ctrl", http.MethodPost, "login.microsoftonline.com", "/tenant/oauth2/v2.0/token",
			"application/x-www-form-urlencoded",
			"grant_type=client_credentials&client_id=svc-alpha&client_assertion_type=urn:ietf:params:oauth:client-assertion-type:jwt-bearer&client_assertion="+tokRec,
			`{"access_token":"tok-azure-1","expires_in":3600}`, t0.Add(-5*time.Second))
		mm := setupMM(t, false, []*models.Mock{mStart})
		h := httpint.New(zap.NewNop())
		st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "login.microsoftonline.com", "/tenant/oauth2/v2.0/token",
			"application/x-www-form-urlencoded",
			"grant_type=client_credentials&client_id=svc-alpha&client_assertion_type=urn:ietf:params:oauth:client-assertion-type:jwt-bearer&client_assertion="+tokRenewed,
			nil)
		if st != http.StatusOK || !strings.Contains(b, "tok-azure-1") {
			t.Fatalf("non-exact control want 200, got (%d, %q)", st, b)
		}
	})

	for _, mode := range []struct {
		name string
		env  string
	}{
		{"shipped_proven=0", ""},
		{"proven=1", "1"},
	} {
		t.Run(mode.name, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", mode.env)
			h := httpint.New(zap.NewNop())

			jwtCases := []struct {
				name        string
				host        string
				path        string
				contentType string
				mkBody      func(idOrRole, tok string) string
				goodID      string
				badID       string
				respBody    string
			}{
				{
					name:        "msal_client_assertion",
					host:        "login.microsoftonline.com",
					path:        "/tenant/oauth2/v2.0/token",
					contentType: "application/x-www-form-urlencoded",
					mkBody: func(cid, tok string) string {
						return "grant_type=client_credentials&client_id=" + cid + "&client_assertion_type=urn:ietf:params:oauth:client-assertion-type:jwt-bearer&client_assertion=" + tok
					},
					goodID:   "svc-alpha",
					badID:    "svc-other",
					respBody: `{"access_token":"tok-azure-1","expires_in":3600}`,
				},
				{
					name:        "gcp_assertion",
					host:        "oauth2.googleapis.com",
					path:        "/token",
					contentType: "application/x-www-form-urlencoded",
					mkBody: func(scope, tok string) string {
						return "grant_type=urn:ietf:params:oauth:grant-type:jwt-bearer&scope=" + scope + "&assertion=" + tok
					},
					goodID:   "https://www.googleapis.com/auth/cloud-platform",
					badID:    "https://www.googleapis.com/auth/admin.directory",
					respBody: `{"access_token":"tok-gcp-1","expires_in":3600}`,
				},
				{
					name:        "vault_k8s_jwt",
					host:        "secrets.example.internal:8200",
					path:        "/v1/auth/kubernetes/login",
					contentType: "application/json",
					mkBody: func(role, tok string) string {
						return `{"role":"` + role + `","jwt":"` + tok + `"}`
					},
					goodID:   "billing-worker",
					badID:    "admin-worker",
					respBody: `{"auth":{"client_token":"hvs.vault-1","lease_duration":3600}}`,
				},
			}

			for _, tc := range jwtCases {
				t.Run(tc.name, func(t *testing.T) {
					mStart := makeDynHTTPMock("start-"+tc.name, http.MethodPost, tc.host, tc.path,
						tc.contentType, tc.mkBody(tc.goodID, tokRec), tc.respBody, t0.Add(-5*time.Second))
					mm := setupMM(t, true, []*models.Mock{mStart})

					for _, bad := range []struct {
						label string
						body  string
					}{
						{"diff_sub", tc.mkBody(tc.goodID, tokDiffSub)},
						{"diff_iss", tc.mkBody(tc.goodID, tokDiffIss)},
						{"diff_aud", tc.mkBody(tc.goodID, tokDiffAud)},
						{"diff_role_or_client", tc.mkBody(tc.badID, tokRenewed)},
					} {
						st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, tc.host, tc.path, tc.contentType, bad.body, nil)
						if st != http.StatusBadGateway {
							t.Fatalf("%s %s must refuse 502, got (%d, %q)", tc.name, bad.label, st, b)
						}
					}

					before := countUncertainNotices(mm)
					stOK, bOK := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, tc.host, tc.path, tc.contentType, tc.mkBody(tc.goodID, tokRenewed), nil)
					if stOK != http.StatusOK || !strings.Contains(bOK, tc.respBody) {
						t.Fatalf("%s open-test renewed JWT want 200 %q, got (%d, %q)", tc.name, tc.respBody, stOK, bOK)
					}
					if got := countUncertainNotices(mm) - before; got != 1 {
						t.Fatalf("%s open-test renewed JWT want 1 uncertain notice, got %d", tc.name, got)
					}

					mm.ServeExactPool(models.PoolKeyNone, []string{mStart.Name})
					beforeGap := countUncertainNotices(mm)
					stGap, bGap := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, tc.host, tc.path, tc.contentType, tc.mkBody(tc.goodID, tokRenewed), nil)
					if stGap != http.StatusOK || !strings.Contains(bGap, tc.respBody) {
						t.Fatalf("%s gap renewed JWT want 200 %q, got (%d, %q)", tc.name, tc.respBody, stGap, bGap)
					}
					if got := countUncertainNotices(mm) - beforeGap; got < 1 {
						t.Fatalf("%s gap renewed JWT want >=1 uncertain notice, got %d", tc.name, got)
					}
				})
			}

			t.Run("aws_sts_workload_and_session_name_only", func(t *testing.T) {
				const roleAPI = "arn:aws:iam::123456789012:role/shop-api"
				mStart := makeDynHTTPMock("start-sts", http.MethodPost, "sts.amazonaws.com", "/",
					"application/x-www-form-urlencoded",
					stsForm(roleAPI, "aws-go-sdk-1735190001000000000", tokWorkloadRec),
					`<AssumeRoleWithWebIdentityResponse><Credentials><AccessKeyId>ASIA1</AccessKeyId></Credentials></AssumeRoleWithWebIdentityResponse>`,
					t0.Add(-5*time.Second))
				mm := setupMM(t, true, []*models.Mock{mStart})

				stBad, bBad := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "sts.amazonaws.com", "/",
					"application/x-www-form-urlencoded",
					stsForm("arn:aws:iam::123456789012:role/shop-admin", "aws-go-sdk-1735190009000000000", tokWorkloadOther), nil)
				if stBad != http.StatusBadGateway {
					t.Fatalf("sts diff RoleArn must refuse 502, got (%d, %q)", stBad, bBad)
				}

				before := countUncertainNotices(mm)
				stSess, bSess := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "sts.amazonaws.com", "/",
					"application/x-www-form-urlencoded",
					stsForm(roleAPI, "aws-go-sdk-1735190009000000000", tokWorkloadRec), nil)
				if stSess != http.StatusOK || !strings.Contains(bSess, "ASIA1") {
					t.Fatalf("sts RoleSessionName-only renewal want 200, got (%d, %q)", stSess, bSess)
				}
				if got := countUncertainNotices(mm) - before; got != 1 {
					t.Fatalf("sts RoleSessionName-only want 1 notice, got %d", got)
				}

				beforeWL := countUncertainNotices(mm)
				stWL, bWL := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "sts.amazonaws.com", "/",
					"application/x-www-form-urlencoded",
					stsForm(roleAPI, "aws-go-sdk-1735190015000000000", tokWorkloadOther), nil)
				if stWL != http.StatusOK || !strings.Contains(bWL, "ASIA1") {
					t.Fatalf("sts two-workload-token renewal want 200, got (%d, %q)", stWL, bWL)
				}
				if got := countUncertainNotices(mm) - beforeWL; got < 1 {
					t.Fatalf("sts two-workload-token want >=1 notice, got %d", got)
				}
			})

			t.Run("unreadable_opaque_token_sole_vs_two_logins", func(t *testing.T) {
				mOne := makeDynHTTPMock("start-opaque-1", http.MethodPost, "auth.internal", "/oauth/token",
					"application/x-www-form-urlencoded",
					"grant_type=client_credentials&client_id=svc-1&subject_token=opaque-recorded-token-aaaaaaaaaaaaaaaa",
					`{"access_token":"tok-opaque-1"}`, t0.Add(-5*time.Second))
				mmOne := setupMM(t, true, []*models.Mock{mOne})
				before := countUncertainNotices(mmOne)
				st1, b1 := sendRawHTTPWithHeaders(t, h, mmOne, http.MethodPost, "auth.internal", "/oauth/token",
					"application/x-www-form-urlencoded",
					"grant_type=client_credentials&client_id=svc-1&subject_token=opaque-live-token-bbbbbbbbbbbbbbbb", nil)
				if st1 != http.StatusOK || !strings.Contains(b1, "tok-opaque-1") {
					t.Fatalf("sole opaque login want 200, got (%d, %q)", st1, b1)
				}
				if got := countUncertainNotices(mmOne) - before; got != 1 {
					t.Fatalf("sole opaque login want 1 notice, got %d", got)
				}

				mTwoA := makeDynHTTPMock("start-opaque-2a", http.MethodPost, "auth.internal", "/oauth/token",
					"application/x-www-form-urlencoded",
					"grant_type=client_credentials&client_id=svc-1&subject_token=opaque-recorded-token-aaaaaaaaaaaaaaaa",
					`{"access_token":"tok-opaque-a"}`, t0.Add(-5*time.Second))
				mTwoB := makeDynHTTPMock("start-opaque-2b", http.MethodPost, "auth.internal", "/oauth/token",
					"application/x-www-form-urlencoded",
					"grant_type=client_credentials&client_id=svc-2&subject_token=opaque-recorded-token-cccccccccccccccc",
					`{"access_token":"tok-opaque-b"}`, t0.Add(-4*time.Second))
				mmTwo := setupMM(t, true, []*models.Mock{mTwoA, mTwoB})
				st2, b2 := sendRawHTTPWithHeaders(t, h, mmTwo, http.MethodPost, "auth.internal", "/oauth/token",
					"application/x-www-form-urlencoded",
					"grant_type=client_credentials&client_id=svc-1&subject_token=opaque-live-token-bbbbbbbbbbbbbbbb", nil)
				if st2 != http.StatusBadGateway {
					t.Fatalf("opaque login with 2 recorded logins at route must refuse 502, got (%d, %q)", st2, b2)
				}
			})

			t.Run("rotated_client_secret_two_scopes_two_clients_short_and_rotated_kid", func(t *testing.T) {
				// Two scopes for one client at one token URL + rotated secret
				// (both long and short <16-char CI secrets) inside an open test.
				mGraph := makeDynHTTPMock("start-scope-graph", http.MethodPost, "auth.internal", "/oauth/token",
					"application/x-www-form-urlencoded",
					"grant_type=client_credentials&client_id=svc-a&client_secret=rec-secret-graph-11111111&scope=graph",
					`{"access_token":"tok-graph"}`, t0.Add(-5*time.Second))
				mVault := makeDynHTTPMock("start-scope-vault", http.MethodPost, "auth.internal", "/oauth/token",
					"application/x-www-form-urlencoded",
					"grant_type=client_credentials&client_id=svc-a&client_secret=rec-secret-vault-22222222&scope=vault",
					`{"access_token":"tok-vault"}`, t0.Add(-4*time.Second))
				mmScopes := setupMM(t, true, []*models.Mock{mGraph, mVault})
				stG, bG := sendRawHTTPWithHeaders(t, h, mmScopes, http.MethodPost, "auth.internal", "/oauth/token",
					"application/x-www-form-urlencoded",
					"grant_type=client_credentials&client_id=svc-a&client_secret=ci-rotated-secret-9999999&scope=graph", nil)
				if stG != http.StatusOK || !strings.Contains(bG, "tok-graph") {
					t.Fatalf("two-scopes rotated secret (graph) want 200 tok-graph, got (%d, %q)", stG, bG)
				}
				stV, bV := sendRawHTTPWithHeaders(t, h, mmScopes, http.MethodPost, "auth.internal", "/oauth/token",
					"application/x-www-form-urlencoded",
					"grant_type=client_credentials&client_id=svc-a&client_secret=ci-sec-123&scope=vault", nil)
				if stV != http.StatusOK || !strings.Contains(bV, "tok-vault") {
					t.Fatalf("two-scopes short rotated secret (vault) want 200 tok-vault, got (%d, %q)", stV, bV)
				}

				// Two distinct clients at one token URL with rotated client_secret.
				mCliA := makeDynHTTPMock("start-cli-a", http.MethodPost, "auth.internal", "/oauth/token",
					"application/x-www-form-urlencoded",
					"grant_type=client_credentials&client_id=svc-a&client_secret=rec-secret-a-11111111",
					`{"access_token":"tok-cli-a"}`, t0.Add(-5*time.Second))
				mCliB := makeDynHTTPMock("start-cli-b", http.MethodPost, "auth.internal", "/oauth/token",
					"application/x-www-form-urlencoded",
					"grant_type=client_credentials&client_id=svc-b&client_secret=rec-secret-b-22222222",
					`{"access_token":"tok-cli-b"}`, t0.Add(-4*time.Second))
				mmClients := setupMM(t, true, []*models.Mock{mCliA, mCliB})
				stA, bA := sendRawHTTPWithHeaders(t, h, mmClients, http.MethodPost, "auth.internal", "/oauth/token",
					"application/x-www-form-urlencoded",
					"grant_type=client_credentials&client_id=svc-a&client_secret=ci-secret-a-99999999", nil)
				if stA != http.StatusOK || !strings.Contains(bA, "tok-cli-a") {
					t.Fatalf("two-clients rotated secret (svc-a) want 200 tok-cli-a, got (%d, %q)", stA, bA)
				}
				stB, bB := sendRawHTTPWithHeaders(t, h, mmClients, http.MethodPost, "auth.internal", "/oauth/token",
					"application/x-www-form-urlencoded",
					"grant_type=client_credentials&client_id=svc-b&client_secret=ci-secret-b-99999999", nil)
				if stB != http.StatusOK || !strings.Contains(bB, "tok-cli-b") {
					t.Fatalf("two-clients rotated secret (svc-b) want 200 tok-cli-b, got (%d, %q)", stB, bB)
				}

				// JWT renewal with rotated signing key kid + ephemeral sid/auth_time/at_hash.
				makeJWTWithHdr := func(hdrMap, claims map[string]any, sig string) string {
					hb, err := json.Marshal(hdrMap)
					if err != nil {
						t.Fatalf("marshal hdr: %v", err)
					}
					pb, err := json.Marshal(claims)
					if err != nil {
						t.Fatalf("marshal claims: %v", err)
					}
					return base64.RawURLEncoding.EncodeToString(hb) + "." +
						base64.RawURLEncoding.EncodeToString(pb) + "." +
						base64.RawURLEncoding.EncodeToString([]byte(sig))
				}
				kidRec := makeJWTWithHdr(
					map[string]any{"alg": "RS256", "typ": "JWT", "kid": "kid-old"},
					map[string]any{
						"iss": "https://login.microsoftonline.com/t1/v2.0", "sub": "app-1",
						"aud": "https://login.microsoftonline.com/t1/oauth2/v2.0/token",
						"iat": 1700000000, "exp": 1700003600, "sid": "s1", "auth_time": 1700000000, "at_hash": "h1",
					}, "sig-old")
				kidLive := makeJWTWithHdr(
					map[string]any{"alg": "RS256", "typ": "JWT", "kid": "kid-new"},
					map[string]any{
						"iss": "https://login.microsoftonline.com/t1/v2.0", "sub": "app-1",
						"aud": "https://login.microsoftonline.com/t1/oauth2/v2.0/token",
						"iat": 1700009000, "exp": 1700012600, "sid": "s2", "auth_time": 1700009000, "at_hash": "h2",
					}, "sig-new")
				mKid := makeDynHTTPMock("start-msal-kid", http.MethodPost, "login.microsoftonline.com", "/t1/oauth2/v2.0/token",
					"application/x-www-form-urlencoded",
					"grant_type=client_credentials&client_id=app-1&client_assertion="+kidRec,
					`{"access_token":"tok-kid-ok"}`, t0.Add(-5*time.Second))
				mmKid := setupMM(t, true, []*models.Mock{mKid})
				beforeKid := countUncertainNotices(mmKid)
				stK, bK := sendRawHTTPWithHeaders(t, h, mmKid, http.MethodPost, "login.microsoftonline.com", "/t1/oauth2/v2.0/token",
					"application/x-www-form-urlencoded",
					"grant_type=client_credentials&client_id=app-1&client_assertion="+kidLive, nil)
				if stK != http.StatusOK || !strings.Contains(bK, "tok-kid-ok") {
					t.Fatalf("rotated kid JWT renewal want 200 tok-kid-ok, got (%d, %q)", stK, bK)
				}
				if got := countUncertainNotices(mmKid) - beforeKid; got != 1 {
					t.Fatalf("rotated kid JWT renewal want 1 notice, got %d", got)
				}
			})
		})
	}
}
