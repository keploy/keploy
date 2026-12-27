package integrations

import (
	"encoding/base64"
	"encoding/json"
	"testing"
)

func makeTestJWTForRenewal(t *testing.T, hdr, pay map[string]any, sig string) string {
	t.Helper()
	hb, err := json.Marshal(hdr)
	if err != nil {
		t.Fatalf("marshal hdr: %v", err)
	}
	pb, err := json.Marshal(pay)
	if err != nil {
		t.Fatalf("marshal pay: %v", err)
	}
	return base64.RawURLEncoding.EncodeToString(hb) + "." +
		base64.RawURLEncoding.EncodeToString(pb) + "." +
		base64.RawURLEncoding.EncodeToString([]byte(sig))
}

func TestEvalLoginTokenRenewal(t *testing.T) {
	hdr := map[string]any{"alg": "RS256", "typ": "JWT"}
	recJWT := makeTestJWTForRenewal(t, hdr, map[string]any{
		"sub": "svc-billing",
		"iss": "https://idp.example.com",
		"aud": "https://api.example.com",
		"iat": 1700000000,
		"exp": 1700003600,
		"nbf": 1700000000,
		"jti": "jti-1",
	}, "sig-1")
	renewedJWT := makeTestJWTForRenewal(t, hdr, map[string]any{
		"sub": "svc-billing",
		"iss": "https://idp.example.com",
		"aud": "https://api.example.com",
		"iat": 1700010000,
		"exp": 1700013600,
		"nbf": 1700010000,
		"jti": "jti-2",
	}, "sig-2")
	diffSubJWT := makeTestJWTForRenewal(t, hdr, map[string]any{
		"sub": "svc-other",
		"iss": "https://idp.example.com",
		"aud": "https://api.example.com",
		"iat": 1700010000,
		"exp": 1700013600,
	}, "sig-3")
	diffIssJWT := makeTestJWTForRenewal(t, hdr, map[string]any{
		"sub": "svc-billing",
		"iss": "https://other.example.com",
		"aud": "https://api.example.com",
		"iat": 1700010000,
		"exp": 1700013600,
	}, "sig-4")
	diffAudJWT := makeTestJWTForRenewal(t, hdr, map[string]any{
		"sub": "svc-billing",
		"iss": "https://idp.example.com",
		"aud": "https://other-api.example.com",
		"iat": 1700010000,
		"exp": 1700013600,
	}, "sig-5")
	wlRec := makeTestJWTForRenewal(t, hdr, map[string]any{
		"sub": "system:serviceaccount:shop:api",
		"iss": "https://oidc.cluster-a.example",
		"aud": []string{"sts.amazonaws.com"},
		"iat": 1700000000,
	}, "sig-wl-1")
	wlOther := makeTestJWTForRenewal(t, hdr, map[string]any{
		"sub": "system:serviceaccount:shop:worker",
		"iss": "https://oidc.cluster-b.example",
		"aud": []string{"sts.alt.amazonaws.com"},
		"iat": 1700010000,
	}, "sig-wl-2")

	tests := []struct {
		name string
		rec  string
		live string
		sole bool
		want LoginTokenRenewalResult
	}{
		{"jwt_renewed_only_volatile_and_sig_sole", recJWT, renewedJWT, true, LoginTokenServeWithNotice},
		{"jwt_renewed_only_volatile_and_sig_multi", recJWT, renewedJWT, false, LoginTokenServeWithNotice},
		{"jwt_diff_sub_refused", recJWT, diffSubJWT, true, LoginTokenRefuse},
		{"jwt_diff_iss_refused", recJWT, diffIssJWT, true, LoginTokenRefuse},
		{"jwt_diff_aud_refused", recJWT, diffAudJWT, true, LoginTokenRefuse},
		{"two_workload_tokens_allowed", wlRec, wlOther, false, LoginTokenServeWithNotice},
		{"workload_vs_non_workload_refused", wlRec, diffSubJWT, true, LoginTokenRefuse},
		{"opaque_sole_allowed", "opaque-token-recorded-111111", "opaque-token-live-2222222222", true, LoginTokenServeWithNotice},
		{"opaque_multi_refused", "opaque-token-recorded-111111", "opaque-token-live-2222222222", false, LoginTokenRefuse},
		{"masked_sole_allowed", "[REDACTED]", "opaque-token-live-2222222222", true, LoginTokenServeWithNotice},
		{"masked_multi_refused", "[REDACTED]", "opaque-token-live-2222222222", false, LoginTokenRefuse},
		{"short_plain_words_refused", "alice", "bob", true, LoginTokenRefuse},
		{"empty_live_refused", recJWT, "", true, LoginTokenRefuse},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := EvalLoginTokenRenewal(tc.rec, tc.live, tc.sole); got != tc.want {
				t.Fatalf("EvalLoginTokenRenewal(%s): got %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}
