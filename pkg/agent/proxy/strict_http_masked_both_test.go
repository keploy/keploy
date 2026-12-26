package proxy

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func makeSignInJWTForMix(email, sub, jti string, iat int64) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT","kid":"k1"}`))
	payBytes, _ := json.Marshal(map[string]any{
		"iss":   "https://login.example.test",
		"aud":   "shop-web",
		"sub":   sub,
		"email": email,
		"name":  strings.ToUpper(email[:1]) + email[1:],
		"iat":   iat,
		"exp":   iat + 3600,
		"jti":   jti,
	})
	pay := base64.RawURLEncoding.EncodeToString(payBytes)
	sig := base64.RawURLEncoding.EncodeToString([]byte("sig-" + jti + "-0123456789abcdef"))
	return hdr + "." + pay + "." + sig
}

func makeSignInJWEForMix(seed byte) string {
	mkBytes := func(n int, salt byte) string {
		buf := make([]byte, n)
		for i := range buf {
			buf[i] = byte((i*73 + int(seed)*41 + int(salt)*19) ^ 0xa5)
		}
		return base64.RawURLEncoding.EncodeToString(buf)
	}
	p1 := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RSA-OAEP","enc":"A256GCM","kid":"k2"}`))
	return strings.Join([]string{p1, mkBytes(256, 1), mkBytes(12, 2), mkBytes(220, 3), mkBytes(16, 4)}, ".")
}

func TestStrictHTTP_MaskedBothSignInsWithinOneTest(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 7, 16, 0, 0, time.UTC)

	aliceRecJWT := makeSignInJWTForMix("alice@example.test", "00u1a4c8d3", "09ad23ec-678c-411f-8f5a-59aae3aa5e6a", t0.Unix())
	aliceLiveJWT := makeSignInJWTForMix("alice@example.test", "00u1a4c8d3", "8f31c900-1122-4333-8444-5566778899aa", t0.Unix()+90)

	// Authentic 64-char base64url opaque tokens (48 random bytes) as emitted by noonapp.
	zoeRecOpaque := "Z1p5xB3Tul5EVsYcsAxeWPzyiOF83a4XlmktTQEdRAVMpiwbcp9dpSy7EyGJY6Va"
	zoeLiveOpaque := "kM8qR2vWxN7pL4bT9sD1fH6jC0zY3uA5eG8iO2wQ4nV7mK1xP9rS6tB0cF3hJ5dU"
	zoeRecOpaque2 := "LNqeyznoC5jfCKnsn3Z4CVe8HVbrxejIcRXb9kfyY_I-0NBL22rfS9YD_lrLx2jC"
	zoeRecOpaqueOBO := "bXwBWjdEALwLHy2zy5KyeU7ZrnJA4MGZg02FTGMORWzkgPdj4S6Zh0Qf8g6mtXoa"
	zoeRecJWE := makeSignInJWEForMix(1)
	zoeLiveJWE := makeSignInJWEForMix(2)

	// Obfuscated Alice JWT (masked into non-JWT 3-part token by --enable-obfuscation).
	aliceMaskedOBO := "zxKthItcKsOsYECxFYCdYVWmoXtzDwmsQmsDMTPcLSAzuJHlJnJpibVshJ.ajLby2HdAbHzoOH1uEJ6Nv5fh0gwkd3hwPJjhZrsLlGsa6ErLXVrZSGeGdqtSoKda1Upt5CjIdvlLmZ4CvD3QOBrRMJvNIDiOYHeUltqXkHuURotKtzrRbNfnAAzSUW7DP1nyLWlhVFtoIDrLEGqKI9gMoxqAwDodFGaJwsfXdfzrHW6XFS2NBeuQgncQqLoKTUezARvHwIaRna4PoowRVE1WIDtlbHsEoahUiB1NFQ5UkZ8WNEsDTgfVVtsNA7rBCElEYBoGxFgKMKjRQrxWNX8.dz2nxkfustS6K0l0LcLkHxeAlnFUhaRzPUuY5mxKyV8"

	// Enterprise binaries register SetURLRedaction; verify both with it armed
	// and nil across both KEPLOY_PROVEN=0 and KEPLOY_PROVEN=1.
	for _, urlRedact := range []bool{false, true} {
		for _, mode := range []string{"0", "1"} {
			t.Run(fmt.Sprintf("urlRedact=%v/PROVEN=%s", urlRedact, mode), func(t *testing.T) {
				t.Setenv("KEPLOY_PROVEN", mode)
				if urlRedact {
					httpint.SetURLRedaction(func(_ httpint.URLRedactionSite, _ string) (string, bool) {
						return "", false
					})
					t.Cleanup(func() { httpint.SetURLRedaction(nil) })
				} else {
					httpint.SetURLRedaction(nil)
				}

				type callSpec struct {
					who    string
					ct     string
					hdrs   map[string]string
					body   string
					expect string // empty = any 200 (never refused); non-empty = must contain
				}

				runPair := func(t *testing.T, name, path string, mocks []*models.Mock, calls []callSpec) {
					t.Helper()
					h := httpint.New(zap.NewNop())
					mm := stageFilledDynamicMM(t, "tc-"+name, mocks, t0)
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(90 * time.Second), true })
					for i, c := range calls {
						st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "127.0.0.1:19090", path, c.ct, c.body, c.hdrs)
						if st != http.StatusOK {
							t.Fatalf("%s call %d (%s): got status %d body=%q, want 200 (never refused)", name, i+1, c.who, st, b)
						}
						if c.expect != "" && !strings.Contains(b, c.expect) {
							t.Fatalf("%s call %d (%s): got %q, want substring %q", name, i+1, c.who, b, c.expect)
						}
					}
				}

				// 1. h1.llm ao_idtoken (alice unmasked JWT, zoe masked opaque) - fresh & otherfirst
				for _, order := range []string{"fresh", "otherfirst"} {
					t.Run("llm_ao_idtoken_"+order, func(t *testing.T) {
						path := "/login-idtoken-ao-both/session"
						mAlice := makeDynHTTPMock("m-a", http.MethodPost, "127.0.0.1:19090", path, "application/json",
							fmt.Sprintf(`{"id_token": %q, "client": "shop-web"}`, aliceRecJWT),
							`{"user":"alice@example.test","mark":"ce0ba7a7c1"}`, t0.Add(1*time.Second))
						mAlice.Noise = []string{`^oxya_resp_only$`}
						mZoe := makeDynHTTPMock("m-z", http.MethodPost, "127.0.0.1:19090", path, "application/json",
							fmt.Sprintf(`{"id_token": %q, "client": "shop-web"}`, zoeRecOpaque),
							`{"user":"zoe@example.test","mark":"4561611eca"}`, t0.Add(2*time.Second))
						mZoe.Noise = []string{`^` + zoeRecOpaque + `$`, `^lzhm_resp_only$`}

						cA := callSpec{who: "alice", ct: "application/json", body: fmt.Sprintf(`{"id_token": %q, "client": "shop-web"}`, aliceLiveJWT), expect: "alice@example.test"}
						cZ := callSpec{who: "zoe", ct: "application/json", body: fmt.Sprintf(`{"id_token": %q, "client": "shop-web"}`, zoeLiveOpaque), expect: "zoe@example.test"}
						calls := []callSpec{cA, cZ}
						if order == "otherfirst" {
							calls = []callSpec{cZ, cA}
						}
						runPair(t, "llm_ao_idtoken_"+order, path, []*models.Mock{mAlice, mZoe}, calls)
					})
				}

				// 2. h1.llm ao_idbasic (masked Basic Authorization + alice unmasked JWT, zoe masked opaque)
				for _, order := range []string{"fresh", "otherfirst"} {
					t.Run("llm_ao_idbasic_"+order, func(t *testing.T) {
						path := "/login-idbasic-ao-both/session"
						recAuth := "Bfsru g8orzJ51XRD6tDPxrD2fhAcui2JngrY2"
						liveAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("shop-web:testonly-secret"))
						mAlice := makeDynHTTPMockWithHeaders("m-a", http.MethodPost, "127.0.0.1:19090", path, "application/json",
							fmt.Sprintf(`{"id_token": %q, "client": "shop-web"}`, aliceRecJWT),
							`{"user":"alice@example.test","mark":"9ceb728848"}`, t0.Add(1*time.Second),
							map[string]string{"Authorization": recAuth})
						mAlice.Noise = []string{`^` + recAuth + `$`, `^ylar_resp$`}
						mZoe := makeDynHTTPMockWithHeaders("m-z", http.MethodPost, "127.0.0.1:19090", path, "application/json",
							fmt.Sprintf(`{"id_token": %q, "client": "shop-web"}`, zoeRecOpaque2),
							`{"user":"zoe@example.test","mark":"bdb17ec9b3"}`, t0.Add(2*time.Second),
							map[string]string{"Authorization": recAuth})
						mZoe.Noise = []string{`^` + recAuth + `$`, `^` + zoeRecOpaque2 + `$`, `^jgkx_resp$`}

						hdr := map[string]string{"Authorization": liveAuth}
						cA := callSpec{who: "alice", ct: "application/json", hdrs: hdr, body: fmt.Sprintf(`{"id_token": %q, "client": "shop-web"}`, aliceLiveJWT), expect: "alice@example.test"}
						cZ := callSpec{who: "zoe", ct: "application/json", hdrs: hdr, body: fmt.Sprintf(`{"id_token": %q, "client": "shop-web"}`, zoeLiveOpaque), expect: "zoe@example.test"}
						calls := []callSpec{cA, cZ}
						if order == "otherfirst" {
							calls = []callSpec{cZ, cA}
						}
						runPair(t, "llm_ao_idbasic_"+order, path, []*models.Mock{mAlice, mZoe}, calls)
					})
				}

				// 3. h1.llm ao_nested (alice unmasked nested JWT, zoe masked nested opaque)
				t.Run("llm_ao_nested_fresh", func(t *testing.T) {
					path := "/login-nested-ao-both/session"
					mAlice := makeDynHTTPMock("m-a", http.MethodPost, "127.0.0.1:19090", path, "application/json",
						fmt.Sprintf(`{"auth": {"id_token": %q, "provider": "google"}, "client": "shop-web"}`, aliceRecJWT),
						`{"user":"alice@example.test"}`, t0.Add(1*time.Second))
					mAlice.Noise = []string{`^resp_a$`}
					mZoe := makeDynHTTPMock("m-z", http.MethodPost, "127.0.0.1:19090", path, "application/json",
						fmt.Sprintf(`{"auth": {"id_token": %q, "provider": "google"}, "client": "shop-web"}`, zoeRecOpaque),
						`{"user":"zoe@example.test"}`, t0.Add(2*time.Second))
					mZoe.Noise = []string{`^` + zoeRecOpaque + `$`, `^resp_z$`}

					runPair(t, "llm_ao_nested_fresh", path, []*models.Mock{mAlice, mZoe}, []callSpec{
						{who: "alice", ct: "application/json", body: fmt.Sprintf(`{"auth": {"id_token": %q, "provider": "google"}, "client": "shop-web"}`, aliceLiveJWT), expect: "alice@example.test"},
						{who: "zoe", ct: "application/json", body: fmt.Sprintf(`{"auth": {"id_token": %q, "provider": "google"}, "client": "shop-web"}`, zoeLiveOpaque), expect: "zoe@example.test"},
					})
				})

				// 4. h1.llm ao_obo & zo_obo (alice masked assertion + client_secret; zoe unmasked opaque assertion + masked client_secret)
				for _, recOrder := range []string{"ao", "zo"} {
					for _, liveOrder := range []string{"fresh", "otherfirst"} {
						t.Run("llm_"+recOrder+"_obo_"+liveOrder, func(t *testing.T) {
							path := "/login-obo-" + recOrder + "-both/session"
							mkOBO := func(secret, assertion string) string {
								return "grant_type=urn%3Aietf%3Aparams%3Aoauth%3Agrant-type%3Ajwt-bearer&client_id=2b6d3f0e-1111-4222-8333-444455556666&client_secret=" +
									url.QueryEscape(secret) + "&assertion=" + url.QueryEscape(assertion) + "&scope=orders.read&requested_token_use=on_behalf_of"
							}
							mAlice := makeDynHTTPMock("m-a", http.MethodPost, "127.0.0.1:19090", path, "application/x-www-form-urlencoded",
								mkOBO("ahlvbrrb", aliceMaskedOBO), `{"user":"alice@example.test"}`, t0.Add(1*time.Second))
							mAlice.Noise = []string{`^ahlvbrrb$`, `^assertion=[^&]+$`, `^client_secret=[^&]+$`, `^` + strings.ReplaceAll(aliceMaskedOBO, ".", `\.`) + `$`}
							mZoe := makeDynHTTPMock("m-z", http.MethodPost, "127.0.0.1:19090", path, "application/x-www-form-urlencoded",
								mkOBO("ahlvbrrb", zoeRecOpaqueOBO), `{"user":"zoe@example.test"}`, t0.Add(2*time.Second))
							mZoe.Noise = []string{`^ahlvbrrb$`, `^client_secret=[^&]+$`}

							mocks := []*models.Mock{mAlice, mZoe}
							if recOrder == "zo" {
								mZoe.Spec.ReqTimestampMock = t0.Add(1 * time.Second)
								mAlice.Spec.ReqTimestampMock = t0.Add(2 * time.Second)
								mocks = []*models.Mock{mZoe, mAlice}
							}
							cA := callSpec{who: "alice", ct: "application/x-www-form-urlencoded", body: mkOBO("testonly", aliceLiveJWT)}
							cZ := callSpec{who: "zoe", ct: "application/x-www-form-urlencoded", body: mkOBO("testonly", zoeLiveOpaque)}
							var calls []callSpec
							if (recOrder == "zo") != (liveOrder == "otherfirst") {
								calls = []callSpec{cZ, cA}
							} else {
								calls = []callSpec{cA, cZ}
							}
							runPair(t, "llm_"+recOrder+"_obo_"+liveOrder, path, mocks, calls)
						})
					}
				}

				// 5. h1.ll otherfirst ae_credential & ao_credential (unmasked, zoe first then alice)
				for _, kind := range []string{"ae", "ao"} {
					t.Run("ll_"+kind+"_credential_otherfirst", func(t *testing.T) {
						path := "/login-credential-" + kind + "-both/session"
						mkCred := func(tok string) string {
							return "credential=" + url.QueryEscape(tok) + "&g_csrf_token=3f2a9c1d7e"
						}
						zRec, zLive := zoeRecOpaque, zoeLiveOpaque
						if kind == "ae" {
							zRec, zLive = zoeRecJWE, zoeLiveJWE
						}
						mAlice := makeDynHTTPMock("m-a", http.MethodPost, "127.0.0.1:19090", path, "application/x-www-form-urlencoded",
							mkCred(aliceRecJWT), `{"user":"alice@example.test"}`, t0.Add(1*time.Second))
						mZoe := makeDynHTTPMock("m-z", http.MethodPost, "127.0.0.1:19090", path, "application/x-www-form-urlencoded",
							mkCred(zRec), `{"user":"zoe@example.test"}`, t0.Add(2*time.Second))

						runPair(t, "ll_"+kind+"_credential_otherfirst", path, []*models.Mock{mAlice, mZoe}, []callSpec{
							{who: "zoe", ct: "application/x-www-form-urlencoded", body: mkCred(zLive), expect: "zoe@example.test"},
							{who: "alice", ct: "application/x-www-form-urlencoded", body: mkCred(aliceLiveJWT), expect: "alice@example.test"},
						})
					})
				}
			})
		}
	}
}
