package http

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mismatch"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// credentialValueOnlyHeaders lists the credential, signature, CSRF, and
// idempotency headers in models.FlakyHeaders whose values may rotate across
// runs when present on both sides, but whose absence must never be
// auto-excused.
var credentialValueOnlyHeaders = []string{
	"Authorization",
	"X-Amz-Credential",
	"X-Amz-Signature",
	"Stripe-Signature",
	"X-Hub-Signature-256",
	"X-Hub-Signature",
	"X-Twilio-Signature",
	"X-Shopify-Hmac-Sha256",
	"X-Slack-Signature",
	"Webhook-Signature",
	"Idempotency-Key",
	"X-Idempotency-Key",
	"X-Csrf-Token",
	"X-Xsrf-Token",
}

// nonCredentialPresenceFlakyHeaders lists representative non-credential
// flaky headers (including STS/IRSA X-Amz-Security-Token) whose absence
// must continue to be excused by auto header noise.
var nonCredentialPresenceFlakyHeaders = []string{
	"X-Request-Id",
	"Date",
	"Traceparent",
	"Baggage",
	"X-Datadog-Tags",
	"X-Amz-Security-Token",
	"X-Amz-Date",
	"X-Correlation-Id",
	"Sentry-Trace",
}

func TestDefaultMode_MissingFlakyCredentialHeaderFailsPresenceCheck(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	lastRequestNoise.Store(nil)

	for _, hdr := range credentialValueOnlyHeaders {
		t.Run(hdr, func(t *testing.T) {
			h := newHTTP()
			opts := models.OutgoingOptions{}
			noise := NewRequestNoise(zap.NewNop(), opts)

			rec := recorded("mock-"+strings.ToLower(hdr), "/v1/orders", map[string]string{
				"Content-Type": "application/json",
				hdr:            "Bearer rec-token-12345",
			}, `{"order":"1"}`)

			// 1. Live request OMITS the credential/signature header: must MISS.
			liveMissing := sent("/v1/orders", map[string]string{
				"Content-Type": "application/json",
			}, `{"order":"1"}`)
			dbMissing := &mockMemDb{mocks: []*models.Mock{rec}, updateUnFilteredReturn: true}
			ok, stub, diag, err := h.match(context.Background(), liveMissing, dbMissing, noise.Header, noise.Body, noise.URL, true, false, false, true, true)
			if err != nil {
				t.Fatalf("match missing %s: %v", hdr, err)
			}
			if ok || stub != nil {
				t.Fatalf("default mode matched mock when %s was absent from live request (stub=%v)", hdr, stub)
			}

			// Closest-mock mismatch report must surface header.<hdr> missing_in_live.
			reqMissing, _ := http.NewRequest("POST", "http://api.example/v1/orders", strings.NewReader(`{"order":"1"}`))
			reqMissing.Header.Set("Content-Type", "application/json")
			reqMissing.Header.Set("Host", "api.example")
			report := h.buildHTTPMismatchReport(context.Background(), reqMissing, []byte(`{"order":"1"}`), dbMissing, nil, noise.Header, noise.Body, diag)
			if report == nil {
				t.Fatalf("missing %s: expected mismatch report", hdr)
			}
			wantPath := "header." + hdr
			if !slices.ContainsFunc(report.FieldDiffs, func(d models.MockFieldDiff) bool {
				return strings.EqualFold(d.Path, wantPath) && d.Kind == models.DiffKindMissingInLive
			}) {
				t.Fatalf("missing %s: mismatch report FieldDiffs=%+v, want %s (%s)", hdr, report.FieldDiffs, wantPath, models.DiffKindMissingInLive)
			}

			// 2. Live request INCLUDES the header with a rotated value: must MATCH.
			liveRotated := sent("/v1/orders", map[string]string{
				"Content-Type": "application/json",
				hdr:            "Bearer live-rotated-99999",
			}, `{"order":"1"}`)
			dbRotated := &mockMemDb{mocks: []*models.Mock{rec}, updateUnFilteredReturn: true}
			ok, stub, diag, err = h.match(context.Background(), liveRotated, dbRotated, noise.Header, noise.Body, noise.URL, true, false, false, true, true)
			if err != nil {
				t.Fatalf("match rotated %s: %v", hdr, err)
			}
			if !ok || stub == nil {
				t.Fatalf("default mode failed to match when %s was present with rotated value (diag=%+v)", hdr, diag)
			}
		})
	}
}

func TestDecodeHTTP_DefaultMode_AuthorizationPresenceRequiredAndValueIgnored(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	lastRequestNoise.Store(nil)
	h := newHTTP()
	opts := models.OutgoingOptions{}

	recRaw := "POST /v1/orders HTTP/1.1\r\n" +
		"Host: orders.local\r\n" +
		"Content-Type: application/json\r\n" +
		"Authorization: Bearer rec-secret-token\r\n" +
		"X-Request-Id: rec-req-id\r\n" +
		"Content-Length: 13\r\n\r\n" +
		`{"order":"1"}`

	t.Run("missing_authorization_returns_502", func(t *testing.T) {
		m := recordedAs(t, h, "mock-auth", 1, recRaw, jsonAnswer(200, `{"ok":true}`), nil)
		db := &learnDb{perTest: []*models.Mock{m}}
		liveMissing := "POST /v1/orders HTTP/1.1\r\n" +
			"Host: orders.local\r\n" +
			"Content-Type: application/json\r\n" +
			"Content-Length: 13\r\n\r\n" +
			`{"order":"1"}`
		if got := serveOne(t, h, db, opts, liveMissing); got != 502 {
			t.Fatalf("decodeHTTP default mode with missing Authorization = %d, want 502", got)
		}
	})

	t.Run("present_rotated_authorization_and_absent_x_request_id_returns_200", func(t *testing.T) {
		m := recordedAs(t, h, "mock-auth", 1, recRaw, jsonAnswer(200, `{"ok":true}`), nil)
		db := &learnDb{perTest: []*models.Mock{m}}
		liveRotated := "POST /v1/orders HTTP/1.1\r\n" +
			"Host: orders.local\r\n" +
			"Content-Type: application/json\r\n" +
			"Authorization: Bearer live-rotated-token\r\n" +
			"Content-Length: 13\r\n\r\n" +
			`{"order":"1"}`
		if got := serveOne(t, h, db, opts, liveRotated); got != 200 {
			t.Fatalf("decodeHTTP default mode with rotated Authorization (and absent X-Request-Id) = %d, want 200", got)
		}
	})

	t.Run("explicit_user_header_noise_still_excuses_missing_authorization", func(t *testing.T) {
		m := recordedAs(t, h, "mock-auth", 1, recRaw, jsonAnswer(200, `{"ok":true}`), nil)
		db := &learnDb{perTest: []*models.Mock{m}}
		userOpts := models.OutgoingOptions{
			NoiseConfig: map[string]map[string][]string{
				"header": {"authorization": {}},
			},
		}
		liveMissing := "POST /v1/orders HTTP/1.1\r\n" +
			"Host: orders.local\r\n" +
			"Content-Type: application/json\r\n" +
			"Content-Length: 13\r\n\r\n" +
			`{"order":"1"}`
		if got := serveOne(t, h, db, userOpts, liveMissing); got != 200 {
			t.Fatalf("decodeHTTP with explicit user authorization noise = %d, want 200", got)
		}
	})
}

func TestAsyncMatchRequestShape_CredentialHeaderPresenceRequired(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			h := newHTTP()
			lane := models.AsyncLane{Name: "poll"}

			rec := &models.Mock{
				Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq: &models.HTTPReq{
						Method: "GET",
						URL:    "http://api.example/v1/poll",
						Header: map[string]string{
							"Host":          "api.example",
							"Authorization": "Bearer rec-tok",
							"X-Request-Id":  "req-1",
						},
					},
				},
			}

			liveMissing := &models.Mock{
				Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq: &models.HTTPReq{
						Method: "GET",
						URL:    "http://api.example/v1/poll",
						Header: map[string]string{
							"Host": "api.example",
						},
					},
				},
			}
			if ok, _ := h.MatchRequestShape(context.Background(), liveMissing, rec, lane); ok {
				t.Fatalf("MatchRequestShape matched when Authorization was absent (KEPLOY_PROVEN=%q)", proven)
			}

			liveRotated := &models.Mock{
				Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq: &models.HTTPReq{
						Method: "GET",
						URL:    "http://api.example/v1/poll",
						Header: map[string]string{
							"Host":          "api.example",
							"Authorization": "Bearer live-tok",
						},
					},
				},
			}
			if ok, reason := h.MatchRequestShape(context.Background(), liveRotated, rec, lane); !ok {
				t.Fatalf("MatchRequestShape failed when Authorization was present with rotated value (KEPLOY_PROVEN=%q): %s", proven, reason)
			}
		})
	}
}

func TestStrictMode_WebhookSignatureValueOnlyNotPresenceExcused(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	lastRequestNoise.Store(nil)
	h := newHTTP()
	opts := models.OutgoingOptions{}

	webhookHeaders := []string{
		"Stripe-Signature",
		"X-Hub-Signature-256",
		"X-Hub-Signature",
		"X-Twilio-Signature",
		"X-Shopify-Hmac-Sha256",
		"X-Slack-Signature",
		"Webhook-Signature",
		"X-Amz-Credential",
		"X-Amz-Signature",
	}

	for _, hdr := range webhookHeaders {
		t.Run(hdr, func(t *testing.T) {
			recRaw := fmt.Sprintf(
				"POST /v1/webhook HTTP/1.1\r\nHost: hook.local\r\nContent-Type: application/json\r\n%s: sig-recorded-111\r\nContent-Length: 12\r\n\r\n{\"evt\":\"ok\"}",
				hdr,
			)
			// 1. Live OMITS header -> must fail closed (502).
			mMissing := recordedAs(t, h, "mock-wh-miss", 1, recRaw, jsonAnswer(200, `{"ok":true}`), nil)
			dbMissing := &learnDb{perTest: []*models.Mock{mMissing}}
			liveMissing := "POST /v1/webhook HTTP/1.1\r\nHost: hook.local\r\nContent-Type: application/json\r\nContent-Length: 12\r\n\r\n{\"evt\":\"ok\"}"
			if got := serveOne(t, h, dbMissing, opts, liveMissing); got != 502 {
				t.Fatalf("KEPLOY_PROVEN=1 with missing %s = %d, want 502", hdr, got)
			}

			// 2. Live INCLUDES header with rotated signature -> must match (200).
			mRotated := recordedAs(t, h, "mock-wh-rot", 1, recRaw, jsonAnswer(200, `{"ok":true}`), nil)
			dbRotated := &learnDb{perTest: []*models.Mock{mRotated}}
			liveRotated := fmt.Sprintf(
				"POST /v1/webhook HTTP/1.1\r\nHost: hook.local\r\nContent-Type: application/json\r\n%s: sig-live-222\r\nContent-Length: 12\r\n\r\n{\"evt\":\"ok\"}",
				hdr,
			)
			if got := serveOne(t, h, dbRotated, opts, liveRotated); got != 200 {
				t.Fatalf("KEPLOY_PROVEN=1 with rotated %s = %d, want 200", hdr, got)
			}

			// 3. With DisableAutoHeaderNoise=true, rotated non-meaning signature
			// still serves under the shared header rule (only RequestMeaningHeaders
			// refuse on value change), while missing header still fails closed (502).
			mNoAuto := recordedAs(t, h, "mock-wh-noauto", 1, recRaw, jsonAnswer(200, `{"ok":true}`), nil)
			dbNoAuto := &learnDb{perTest: []*models.Mock{mNoAuto}}
			if got := serveOne(t, h, dbNoAuto, models.OutgoingOptions{DisableAutoHeaderNoise: true}, liveRotated); got != 200 {
				t.Fatalf("KEPLOY_PROVEN=1 DisableAutoHeaderNoise with rotated non-meaning %s = %d, want 200", hdr, got)
			}
			mNoAutoMiss := recordedAs(t, h, "mock-wh-noauto-miss", 1, recRaw, jsonAnswer(200, `{"ok":true}`), nil)
			dbNoAutoMiss := &learnDb{perTest: []*models.Mock{mNoAutoMiss}}
			if got := serveOne(t, h, dbNoAutoMiss, models.OutgoingOptions{DisableAutoHeaderNoise: true}, liveMissing); got != 502 {
				t.Fatalf("KEPLOY_PROVEN=1 DisableAutoHeaderNoise with missing %s = %d, want 502", hdr, got)
			}
		})
	}
}

func TestNonCredentialFlakyHeaders_PreservePresenceExcusal(t *testing.T) {
	for _, proven := range []string{"", "1"} {
		t.Run("KEPLOY_PROVEN="+proven, func(t *testing.T) {
			t.Setenv(provenswitch.Env, proven)
			lastRequestNoise.Store(nil)
			h := newHTTP()
			opts := models.OutgoingOptions{}

			for _, hdr := range nonCredentialPresenceFlakyHeaders {
				t.Run(hdr, func(t *testing.T) {
					recRaw := fmt.Sprintf(
						"POST /v1/orders HTTP/1.1\r\nHost: orders.local\r\nContent-Type: application/json\r\n%s: flaky-val-1\r\nContent-Length: 13\r\n\r\n{\"order\":\"1\"}",
						hdr,
					)
					m := recordedAs(t, h, "mock-flaky-"+strings.ToLower(hdr), 1, recRaw, jsonAnswer(200, `{"ok":true}`), nil)
					db := &learnDb{perTest: []*models.Mock{m}}
					liveMissing := "POST /v1/orders HTTP/1.1\r\nHost: orders.local\r\nContent-Type: application/json\r\nContent-Length: 13\r\n\r\n{\"order\":\"1\"}"
					if got := serveOne(t, h, db, opts, liveMissing); got != 200 {
						t.Fatalf("non-credential flaky header %s absent (KEPLOY_PROVEN=%q) = %d, want 200", hdr, proven, got)
					}
				})
			}
		})
	}
}

func TestHeadersContainKeys_FlakyPresenceExcusedHeaderNoise_SplitsCredentialsFromPresence(t *testing.T) {
	h := newHTTP()
	noise := models.FlakyPresenceExcusedHeaderNoise()

	for _, hdr := range credentialValueOnlyHeaders {
		mockHeaders := map[string]string{
			"Content-Type": "application/json",
			hdr:            "rec-val",
		}
		if h.HeadersContainKeys(mockHeaders, http.Header{"Content-Type": {"application/json"}}, noise, nil) {
			t.Errorf("HeadersContainKeys(models.FlakyPresenceExcusedHeaderNoise()) excused missing %s", hdr)
		}
		if !h.HeadersContainKeys(mockHeaders, http.Header{"Content-Type": {"application/json"}, hdr: {"live-rotated"}}, noise, nil) {
			t.Errorf("HeadersContainKeys(models.FlakyPresenceExcusedHeaderNoise()) rejected present rotated %s", hdr)
		}
	}

	for _, hdr := range nonCredentialPresenceFlakyHeaders {
		mockHeaders := map[string]string{
			"Content-Type": "application/json",
			hdr:            "rec-val",
		}
		if !h.HeadersContainKeys(mockHeaders, http.Header{"Content-Type": {"application/json"}}, noise, nil) {
			t.Errorf("HeadersContainKeys(models.FlakyPresenceExcusedHeaderNoise()) failed to excuse absent non-credential flaky header %s", hdr)
		}
	}
}

func TestBackgroundCall_DefaultMode_AuthorizationValueOnlyNotPresenceExcused(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	lastRequestNoise.Store(nil)
	h := newHTTP()
	opts := models.OutgoingOptions{}
	noise := NewRequestNoise(zap.NewNop(), opts)
	ctx := withHeaderValueOnly(context.Background(), noise.HeaderValueOnly)

	bgRec := recorded("worker-poll", "/v1/health", map[string]string{
		"Content-Type":  "application/json",
		"Authorization": "Bearer rec-worker-token",
	}, "")
	bgRec.Spec.HTTPReq.Method = "GET"
	db := &bgTestDb{
		mockMemDb: &mockMemDb{},
		recs:      []models.BackgroundRecording{{Mock: bgRec}},
	}

	u, _ := url.Parse("/v1/health")
	liveMissing := &req{
		method: "GET",
		url:    u,
		header: http.Header{"Host": {"api.example"}, "Content-Type": {"application/json"}},
	}
	// Missing Authorization must NOT match background recording.
	if ok, _, _ := h.backgroundCall(ctx, liveMissing, db, db, integrations.CallRound{}, false, noise.Header, noise.Body, noise.URL); ok {
		t.Fatal("backgroundCall matched when Authorization was absent in default mode")
	}

	liveRotated := &req{
		method: "GET",
		url:    u,
		header: http.Header{
			"Host":          {"api.example"},
			"Content-Type":  {"application/json"},
			"Authorization": {"Bearer live-rotated-worker-token"},
		},
	}
	// Present Authorization with rotated token MUST still match in default mode.
	if ok, _, _ := h.backgroundCall(ctx, liveRotated, db, db, integrations.CallRound{}, false, noise.Header, noise.Body, noise.URL); !ok {
		t.Fatal("backgroundCall rejected rotated Authorization when present on both sides in default mode")
	}
}

func TestRepeatReadOf_WebhookSignaturePresencePreservedAndValueIgnored(t *testing.T) {
	n := NewRepeatReadNoise(models.OutgoingOptions{})
	m1 := repeatReadMock(func(m *models.Mock) {
		m.Spec.HTTPReq.Header["Stripe-Signature"] = "t=1,v1=aaa"
	})
	m2 := repeatReadMock(func(m *models.Mock) {
		m.Spec.HTTPReq.Header["Stripe-Signature"] = "t=2,v1=bbb"
	})
	mMissing := repeatReadMock(nil)

	c1, _, ok1 := RepeatReadOf(m1, n)
	c2, _, ok2 := RepeatReadOf(m2, n)
	cMissing, _, ok3 := RepeatReadOf(mMissing, n)
	if !ok1 || !ok2 || !ok3 {
		t.Fatalf("RepeatReadOf ok = (%v, %v, %v), want all true", ok1, ok2, ok3)
	}
	if c1 != c2 {
		t.Errorf("RepeatReadOf should collapse rotated Stripe-Signature values: %q vs %q", c1, c2)
	}
	if c1 == cMissing {
		t.Errorf("RepeatReadOf must distinguish present vs absent Stripe-Signature: both %q", c1)
	}
}

func TestNonNoiseHeaderMismatches_ValueOnlyIgnoresRotatedValueButCountsAbsence(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	// Lax/outside-test noise (exact=false) puts Authorization in HeaderValueOnly;
	// strict noise (exact=true, NewRequestNoise default) puts webhook signatures
	// such as Stripe-Signature in HeaderValueOnly.
	laxNoise := newRequestNoiseFor(zap.NewNop(), models.OutgoingOptions{}, false)

	rec := map[string]string{
		"Content-Type":  "application/json",
		"Authorization": "Bearer rec-tok",
	}
	liveRotated := http.Header{
		"Content-Type":  {"application/json"},
		"Authorization": {"Bearer live-tok"},
	}
	liveMissing := http.Header{
		"Content-Type": {"application/json"},
	}

	if got := nonNoiseHeaderMismatches(liveRotated, rec, laxNoise.Header, laxNoise.HeaderValueOnly); got != 0 {
		t.Errorf("nonNoiseHeaderMismatches(rotated Authorization, lax noise) = %d, want 0", got)
	}
	if got := nonNoiseHeaderMismatches(liveMissing, rec, laxNoise.Header, laxNoise.HeaderValueOnly); got != 1 {
		t.Errorf("nonNoiseHeaderMismatches(missing Authorization, lax noise) = %d, want 1", got)
	}

	strictNoise := NewRequestNoise(zap.NewNop(), models.OutgoingOptions{})
	recSig := map[string]string{
		"Content-Type":     "application/json",
		"Stripe-Signature": "t=1,v1=aaa",
	}
	liveSigRotated := http.Header{
		"Content-Type":     {"application/json"},
		"Stripe-Signature": {"t=2,v1=bbb"},
	}
	if got := nonNoiseHeaderMismatches(liveSigRotated, recSig, strictNoise.Header, strictNoise.HeaderValueOnly); got != 0 {
		t.Errorf("nonNoiseHeaderMismatches(rotated Stripe-Signature, strict noise) = %d, want 0", got)
	}
	if got := nonNoiseHeaderMismatches(liveMissing, recSig, strictNoise.Header, strictNoise.HeaderValueOnly); got != 1 {
		t.Errorf("nonNoiseHeaderMismatches(missing Stripe-Signature, strict noise) = %d, want 1", got)
	}
}

func TestShouldHoldOpenAtStopRearmFrom_ValueOnlyCredentialPresenceVsRotation(t *testing.T) {
	t.Setenv(provenswitch.Env, "")
	noise := NewRequestNoise(zap.NewNop(), models.OutgoingOptions{})

	openRec := recorded("open-watch", "/v1/watch", map[string]string{
		"Authorization": "Bearer open-tok",
	}, "")
	openRec.Spec.HTTPReq.Method = "GET"
	openRec.Spec.Fault = &models.Fault{OpenAtStop: true}

	ansSameAuth := recorded("ans-watch", "/v1/watch", map[string]string{
		"Authorization": "Bearer ans-tok",
	}, "")
	ansSameAuth.Spec.HTTPReq.Method = "GET"

	ansNoAuth := recorded("ans-no-auth", "/v1/watch", map[string]string{}, "")
	ansNoAuth.Spec.HTTPReq.Method = "GET"

	u, _ := url.Parse("/v1/watch")
	liveAuth := &req{
		method: "GET",
		url:    u,
		header: http.Header{"Host": {"api.example"}, "Authorization": {"Bearer live-tok"}},
	}

	// Both open and answered carry Authorization (only rotated values differ):
	// open must NOT spuriously outrank answered on a rotated credential value.
	if shouldHoldOpenAtStopRearmFrom(liveAuth, []*models.Mock{openRec, ansSameAuth}, noise.Header) {
		t.Error("open-at-stop spuriously outranked answered mock on rotated Authorization value")
	}

	// Open carries Authorization, answered omits it, and live carries Authorization:
	// presence difference is real, so open MUST outrank answered.
	if !shouldHoldOpenAtStopRearmFrom(liveAuth, []*models.Mock{openRec, ansNoAuth}, noise.Header) {
		t.Error("open-at-stop failed to outrank answered mock when Authorization presence differed")
	}
}

func TestTryServeExpectContinueRefused_ValueOnlyHeaderWiring(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	t.Run("default_mode_rotated_authorization_does_not_let_earlier_accepted_preempt_refusal", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		lastRequestNoise.Store(nil)
		h := newHTTP()

		// Earlier accepted mock carries a DIFFERENT X-Key (1 real mismatch)
		// and happens to carry the live Authorization value.
		earlierAccepted := &models.Mock{
			Name: "acc-earlier",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method:     http.MethodPost,
					ProtoMajor: 1,
					ProtoMinor: 1,
					URL:        "http://127.0.0.1:9104/upload",
					Header: map[string]string{
						"Host":           "127.0.0.1:9104",
						"Content-Length": "13",
						"Expect":         "100-continue",
						"X-Key":          "k-other",
						"Authorization":  "Bearer live-tok",
					},
					Body: `{"payload":1}`,
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					ProtoMajor: 1,
					ProtoMinor: 1,
					Header:     map[string]string{"Content-Length": "2"},
					Body:       "ok",
				},
				ReqTimestampMock: now,
				ResTimestampMock: now.Add(time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		}

		// Later refused 413 mock matches X-Key exactly and carries a rotated
		// Authorization value. Because Authorization is value-only, the refused
		// mock has 0 mismatches vs earlierAccepted's 1 mismatch, so
		// tryServeExpectContinueRefused MUST serve ref-later (413).
		laterRefused := &models.Mock{
			Name: "ref-later",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					models.MetadataExpectContinueRefused: "true",
				},
				HTTPReq: &models.HTTPReq{
					Method:     http.MethodPost,
					ProtoMajor: 1,
					ProtoMinor: 1,
					URL:        "http://127.0.0.1:9104/upload",
					Header: map[string]string{
						"Host":           "127.0.0.1:9104",
						"Content-Length": "13",
						"Expect":         "100-continue",
						"X-Key":          "k-want",
						"Authorization":  "Bearer recorded-tok",
					},
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 413,
					ProtoMajor: 1,
					ProtoMinor: 1,
					Header:     map[string]string{"Content-Length": "7", "Connection": "close"},
					Body:       "too-big",
				},
				ReqTimestampMock: now.Add(5 * time.Millisecond),
				ResTimestampMock: now.Add(6 * time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		}

		reqHead := []byte("POST /upload HTTP/1.1\r\n" +
			"Host: 127.0.0.1:9104\r\n" +
			"Content-Length: 13\r\n" +
			"Expect: 100-continue\r\n" +
			"X-Key: k-want\r\n" +
			"Authorization: Bearer live-tok\r\n\r\n")

		db := &mockMemDb{
			mocks:                  []*models.Mock{earlierAccepted, laterRefused},
			deleteFilteredReturn:   true,
			updateUnFilteredReturn: true,
		}
		app, proxy := tcpPair(t)
		defer func() { _ = app.Close(); _ = proxy.Close() }()

		name, _, served, _, err := h.tryServeExpectContinueRefused(context.Background(), reqHead, proxy, nil, db, models.OutgoingOptions{})
		if err != nil {
			t.Fatalf("tryServeExpectContinueRefused error: %v", err)
		}
		if !served || name != "ref-later" {
			t.Fatalf("tryServeExpectContinueRefused = (name=%q, served=%v), want (ref-later, true)", name, served)
		}
		got := readUntil(app, "too-big", 5*time.Second)
		if !strings.HasPrefix(got, "HTTP/1.1 413") {
			t.Fatalf("refused response = %q, want HTTP/1.1 413", got)
		}

		// When live request OMITS Authorization completely, ref-later MUST NOT match.
		reqMissing := []byte("POST /upload HTTP/1.1\r\n" +
			"Host: 127.0.0.1:9104\r\n" +
			"Content-Length: 13\r\n" +
			"Expect: 100-continue\r\n" +
			"X-Key: k-want\r\n\r\n")
		dbMissing := &mockMemDb{
			mocks:                  []*models.Mock{laterRefused},
			deleteFilteredReturn:   true,
			updateUnFilteredReturn: true,
		}
		app2, proxy2 := tcpPair(t)
		defer func() { _ = app2.Close(); _ = proxy2.Close() }()
		if name, _, served, _, err := h.tryServeExpectContinueRefused(context.Background(), reqMissing, proxy2, nil, dbMissing, models.OutgoingOptions{}); err != nil || served {
			t.Fatalf("missing Authorization on 100-continue refusal: name=%q served=%v err=%v, want served=false", name, served, err)
		}
	})

	t.Run("proven_mode_rotated_webhook_signature_serves_refusal_and_absent_fails_closed", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		lastRequestNoise.Store(nil)
		h := newHTTP()

		newRefused := func() *models.Mock {
			return &models.Mock{
				Name: "ref-wh",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						models.MetadataExpectContinueRefused: "true",
					},
					HTTPReq: &models.HTTPReq{
						Method:     http.MethodPost,
						ProtoMajor: 1,
						ProtoMinor: 1,
						URL:        "http://127.0.0.1:9104/webhook",
						Header: map[string]string{
							"Host":             "127.0.0.1:9104",
							"Content-Length":   "13",
							"Expect":           "100-continue",
							"Stripe-Signature": "t=1,v1=rec-sig",
						},
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 413,
						ProtoMajor: 1,
						ProtoMinor: 1,
						Header:     map[string]string{"Content-Length": "7", "Connection": "close"},
						Body:       "too-big",
					},
					ReqTimestampMock: now,
					ResTimestampMock: now.Add(time.Millisecond),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			}
		}

		// Rotated Stripe-Signature MUST match the recorded 100-continue refusal under KEPLOY_PROVEN=1.
		reqRotated := []byte("POST /webhook HTTP/1.1\r\n" +
			"Host: 127.0.0.1:9104\r\n" +
			"Content-Length: 13\r\n" +
			"Expect: 100-continue\r\n" +
			"Stripe-Signature: t=2,v1=live-sig\r\n\r\n")
		dbRot := &mockMemDb{
			mocks:                  []*models.Mock{newRefused()},
			deleteFilteredReturn:   true,
			updateUnFilteredReturn: true,
		}
		app, proxy := tcpPair(t)
		defer func() { _ = app.Close(); _ = proxy.Close() }()

		name, _, served, _, err := h.tryServeExpectContinueRefused(context.Background(), reqRotated, proxy, nil, dbRot, models.OutgoingOptions{})
		if err != nil {
			t.Fatalf("tryServeExpectContinueRefused proven rotated error: %v", err)
		}
		if !served || name != "ref-wh" {
			t.Fatalf("proven 100-continue refusal with rotated Stripe-Signature = (name=%q, served=%v), want (ref-wh, true)", name, served)
		}
		got := readUntil(app, "too-big", 5*time.Second)
		if !strings.HasPrefix(got, "HTTP/1.1 413") {
			t.Fatalf("refused response = %q, want HTTP/1.1 413", got)
		}

		// Missing Stripe-Signature MUST fail closed (served=false).
		reqMissing := []byte("POST /webhook HTTP/1.1\r\n" +
			"Host: 127.0.0.1:9104\r\n" +
			"Content-Length: 13\r\n" +
			"Expect: 100-continue\r\n\r\n")
		dbMiss := &mockMemDb{
			mocks:                  []*models.Mock{newRefused()},
			deleteFilteredReturn:   true,
			updateUnFilteredReturn: true,
		}
		app2, proxy2 := tcpPair(t)
		defer func() { _ = app2.Close(); _ = proxy2.Close() }()
		if name, _, served, _, err := h.tryServeExpectContinueRefused(context.Background(), reqMissing, proxy2, nil, dbMiss, models.OutgoingOptions{}); err != nil || served {
			t.Fatalf("proven 100-continue refusal with missing Stripe-Signature: name=%q served=%v err=%v, want served=false", name, served, err)
		}
	})
}

func TestLearn_WebhookSignatureValueOnlyNotPresenceExcused(t *testing.T) {
	t.Run("rotated_value_matches_without_learning_noise_and_absent_fails_closed", func(t *testing.T) {
		h, n, opts := learnOn(t)

		rec := learnRecorded("mock-wh", 0, "POST", "/v1/webhook", `{"evt":"ok"}`, map[string]string{
			"Stripe-Signature": "t=1,v1=aaa",
		}, `{"ok":true}`)

		// Shape must pin presence in Fixed and must NOT emit header.stripe-signature as a leaf.
		sh := n.shape(recordedParts(rec), "")
		if _, ok := sh.Fixed["header_present.stripe-signature"]; !ok {
			t.Fatalf("learn shape missing header_present.stripe-signature in Fixed: %+v", sh.Fixed)
		}
		if _, hasLeaf := sh.Leaves["header.stripe-signature"]; hasLeaf {
			t.Fatalf("learn shape unexpectedly emitted header.stripe-signature as a leaf: %+v", sh.Leaves)
		}

		// 1. Rotated Stripe-Signature present on both sides: learnMatch succeeds
		// and does NOT learn header.stripe-signature as noise.
		dbRot := &learnDb{perTest: []*models.Mock{rec}}
		served, miss, err := h.learnMatch(context.Background(), live("POST", "/v1/webhook", `{"evt":"ok"}`, map[string]string{
			"Stripe-Signature": "t=2,v1=bbb",
		}), dbRot, n, opts)
		if err != nil || miss != nil || served == nil {
			t.Fatalf("learnMatch rotated Stripe-Signature: served=%v miss=%+v err=%v", served, miss, err)
		}
		if len(dbRot.consumed) != 1 {
			t.Fatalf("consumed = %d, want 1", len(dbRot.consumed))
		}
		if len(dbRot.consumed[0].Spec.ReqBodyNoise) != 0 {
			t.Fatalf("learnMatch should not learn noise on value-only Stripe-Signature, got ReqBodyNoise=%v", dbRot.consumed[0].Spec.ReqBodyNoise)
		}

		// 2. Absent Stripe-Signature in live request: learnMatch MUST fail closed.
		recMiss := learnRecorded("mock-wh-miss", 0, "POST", "/v1/webhook", `{"evt":"ok"}`, map[string]string{
			"Stripe-Signature": "t=1,v1=aaa",
		}, `{"ok":true}`)
		dbMiss := &learnDb{perTest: []*models.Mock{recMiss}}
		served, miss, err = h.learnMatch(context.Background(), live("POST", "/v1/webhook", `{"evt":"ok"}`, nil), dbMiss, n, opts)
		if err != nil || served != nil || miss == nil {
			t.Fatalf("learnMatch absent Stripe-Signature: served=%v miss=%+v err=%v, want miss", served, miss, err)
		}

		// 3. learnedMatchOf replay: rotated Stripe-Signature serves, absent fails closed.
		recLearned := learnRecorded("mock-wh-learned", 0, "POST", "/v1/webhook", `{"req_id":"r-1","evt":"ok"}`, map[string]string{
			"Stripe-Signature": "t=1,v1=aaa",
		}, `{"ok":true}`)
		recLearned.Spec.ReqBodyNoise = map[string][]string{"body.req_id": {}}
		replayOpts := models.OutgoingOptions{}
		replayNoise := h.newLearnNoise(replayOpts, nil, nil)

		dbReplayRot := &learnDb{perTest: []*models.Mock{recLearned}}
		stub, err := h.learnedMatchOf(context.Background(), live("POST", "/v1/webhook", `{"req_id":"r-2","evt":"ok"}`, map[string]string{
			"Stripe-Signature": "t=2,v1=bbb",
		}), dbReplayRot, dbReplayRot, replayNoise, replayOpts)
		if err != nil || stub == nil {
			t.Fatalf("learnedMatchOf rotated Stripe-Signature: stub=%v err=%v, want served", stub, err)
		}

		dbReplayMiss := &learnDb{perTest: []*models.Mock{recLearned}}
		stub, err = h.learnedMatchOf(context.Background(), live("POST", "/v1/webhook", `{"req_id":"r-2","evt":"ok"}`, nil), dbReplayMiss, dbReplayMiss, replayNoise, replayOpts)
		if err != nil || stub != nil {
			t.Fatalf("learnedMatchOf absent Stripe-Signature: stub=%v err=%v, want nil", stub, err)
		}
	})

	t.Run("explicit_user_header_noise_and_pattern_guards_override_value_only", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		h := newHTTP()

		// Full-ignore user noise excuses absent Stripe-Signature.
		optsIgnore := models.OutgoingOptions{
			Learn: true,
			NoiseConfig: map[string]map[string][]string{
				"header": {"stripe-signature": {}},
			},
		}
		nIgnore := h.newLearnNoise(optsIgnore, nil, nil)
		rec := learnRecorded("mock-wh-user-ignore", 0, "POST", "/v1/webhook", `{"evt":"ok"}`, map[string]string{
			"Stripe-Signature": "t=1,v1=aaa",
		}, `{"ok":true}`)
		dbIgnore := &learnDb{perTest: []*models.Mock{rec}}
		served, miss, err := h.learnMatch(context.Background(), live("POST", "/v1/webhook", `{"evt":"ok"}`, nil), dbIgnore, nIgnore, optsIgnore)
		if err != nil || miss != nil || served == nil {
			t.Fatalf("learnMatch with explicit user full-ignore on Stripe-Signature: served=%v miss=%+v err=%v", served, miss, err)
		}

		// Pattern-guarded user noise constrains both recorded and live values.
		optsPat := models.OutgoingOptions{
			Learn: true,
			NoiseConfig: map[string]map[string][]string{
				"header": {"stripe-signature": {`^t=1,`}},
			},
		}
		nPat := h.newLearnNoise(optsPat, nil, nil)
		recPatOK := learnRecorded("mock-wh-pat-ok", 0, "POST", "/v1/webhook", `{"evt":"ok"}`, map[string]string{
			"Stripe-Signature": "t=1,v1=aaa",
		}, `{"ok":true}`)
		dbPatOK := &learnDb{perTest: []*models.Mock{recPatOK}}
		served, miss, err = h.learnMatch(context.Background(), live("POST", "/v1/webhook", `{"evt":"ok"}`, map[string]string{
			"Stripe-Signature": "t=1,v1=bbb",
		}), dbPatOK, nPat, optsPat)
		if err != nil || miss != nil || served == nil {
			t.Fatalf("learnMatch with matching user pattern on Stripe-Signature: served=%v miss=%+v err=%v", served, miss, err)
		}

		recPatFail := learnRecorded("mock-wh-pat-fail", 0, "POST", "/v1/webhook", `{"evt":"ok"}`, map[string]string{
			"Stripe-Signature": "t=1,v1=aaa",
		}, `{"ok":true}`)
		dbPatFail := &learnDb{perTest: []*models.Mock{recPatFail}}
		served, miss, err = h.learnMatch(context.Background(), live("POST", "/v1/webhook", `{"evt":"ok"}`, map[string]string{
			"Stripe-Signature": "t=2,v1=bbb",
		}), dbPatFail, nPat, optsPat)
		if err != nil || served != nil || miss == nil {
			t.Fatalf("learnMatch with non-matching user pattern on Stripe-Signature: served=%v miss=%+v err=%v, want miss", served, miss, err)
		}
	})
}

func TestExtraSignatureInLiveOnly_ProvenRefusesAndDefaultAllows(t *testing.T) {
	recRaw := "POST /v1/webhook HTTP/1.1\r\n" +
		"Host: hook.local\r\n" +
		"Content-Type: application/json\r\n" +
		"Content-Length: 12\r\n\r\n" +
		`{"evt":"ok"}`
	liveExtra := "POST /v1/webhook HTTP/1.1\r\n" +
		"Host: hook.local\r\n" +
		"Content-Type: application/json\r\n" +
		"Stripe-Signature: t=2,v1=extra-live-sig\r\n" +
		"Content-Length: 12\r\n\r\n" +
		`{"evt":"ok"}`

	// Under the shared header rule, extra live-only non-meaning headers
	// (such as Stripe-Signature) rank instead of refusing in both modes,
	// matching the released version HeadersContainKeys.
	t.Run("proven_allows_extra_signature_in_live_with_200", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		lastRequestNoise.Store(nil)
		h := newHTTP()
		m := recordedAs(t, h, "mock-stripe-extra-proven", 1, recRaw, jsonAnswer(200, `{"ok":true}`), nil)
		db := &learnDb{perTest: []*models.Mock{m}}
		if got := serveOne(t, h, db, models.OutgoingOptions{}, liveExtra); got != 200 {
			t.Fatalf("KEPLOY_PROVEN=1 stripe-extra-live = %d, want 200", got)
		}
	})

	t.Run("default_allows_extra_signature_in_live_with_200", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "")
		lastRequestNoise.Store(nil)
		h := newHTTP()
		m := recordedAs(t, h, "mock-stripe-extra-default", 1, recRaw, jsonAnswer(200, `{"ok":true}`), nil)
		db := &learnDb{perTest: []*models.Mock{m}}
		if got := serveOne(t, h, db, models.OutgoingOptions{}, liveExtra); got != 200 {
			t.Fatalf("KEPLOY_PROVEN=\"\" stripe-extra-live = %d, want 200", got)
		}
	})
}

func TestShopifyHmacHeader_ProtectedAndRedactedInStrictMismatchReport(t *testing.T) {
	if !models.IsProtectedHeader("X-Shopify-Hmac-Sha256") {
		t.Fatal("models.IsProtectedHeader(X-Shopify-Hmac-Sha256) = false, want true")
	}
	if !mismatch.IsSensitiveKey("X-Shopify-Hmac-Sha256") {
		t.Fatal("mismatch.IsSensitiveKey(X-Shopify-Hmac-Sha256) = false, want true")
	}

	t.Setenv(provenswitch.Env, "1")
	lastRequestNoise.Store(nil)
	h := newHTTP()
	noise := NewRequestNoise(zap.NewNop(), models.OutgoingOptions{})
	const recSecret = "shopify-recorded-hmac-secret-9876543210"
	rec := recorded("mock-shopify", "/v1/shopify", map[string]string{
		"Content-Type":          "application/json",
		"X-Shopify-Hmac-Sha256": recSecret,
	}, `{"evt":"ok"}`)
	liveMissing := sent("/v1/shopify", map[string]string{
		"Content-Type": "application/json",
	}, `{"evt":"ok"}`)
	liveMissing.headerValueOnly = noise.HeaderValueOnly
	db := &mockMemDb{mocks: []*models.Mock{rec}, updateUnFilteredReturn: true}

	ok, stub, diag, err := h.match(context.Background(), liveMissing, db, noise.Header, noise.Body, noise.URL, true, false, false, true, true)
	if err != nil || ok || stub != nil {
		t.Fatalf("match missing X-Shopify-Hmac-Sha256: ok=%v stub=%v err=%v, want miss", ok, stub, err)
	}

	reqMissing, _ := http.NewRequest("POST", "http://api.example/v1/shopify", strings.NewReader(`{"evt":"ok"}`))
	reqMissing.Header.Set("Content-Type", "application/json")
	reqMissing.Header.Set("Host", "api.example")
	report := h.buildHTTPMismatchReport(context.Background(), reqMissing, []byte(`{"evt":"ok"}`), db, nil, noise.Header, noise.Body, diag)
	if report == nil {
		t.Fatal("expected mismatch report for missing X-Shopify-Hmac-Sha256")
	}
	found := false
	for _, d := range report.FieldDiffs {
		if strings.EqualFold(d.Path, "header.x-shopify-hmac-sha256") && d.Kind == models.DiffKindMissingInLive {
			found = true
			if d.Expected != mismatch.ValueRedacted {
				t.Errorf("X-Shopify-Hmac-Sha256 diff Expected = %q, want %q", d.Expected, mismatch.ValueRedacted)
			}
			if strings.Contains(d.Expected, recSecret) {
				t.Errorf("X-Shopify-Hmac-Sha256 secret leaked in FieldDiff: %+v", d)
			}
		}
	}
	if !found {
		t.Fatalf("expected header.x-shopify-hmac-sha256 missing_in_live in FieldDiffs, got %+v", report.FieldDiffs)
	}
	if strings.Contains(report.Diff, recSecret) || strings.Contains(report.ActualSummary, recSecret) {
		t.Fatalf("X-Shopify-Hmac-Sha256 secret leaked into report text: diff=%q summary=%q", report.Diff, report.ActualSummary)
	}
}

func TestVariableMatch_And_StrictFits_ValueOnlySignature(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	lastRequestNoise.Store(nil)
	h := newHTTP()
	noise := NewRequestNoise(zap.NewNop(), models.OutgoingOptions{})

	// VariableMatch: recorded mock carries Stripe-Signature + bound variable.
	t.Run("VariableMatch_rotated_signature_serves_and_absent_does_not", func(t *testing.T) {
		mRot := sqsSend("mock-var-sig", "dedup-rec", models.MockVariables{"dedup": bindV("dedup-rec", "body.MessageDeduplicationId")})
		mRot.Spec.HTTPReq.Header["Stripe-Signature"] = "t=1,v1=rec-sig"
		dbRot := &varDb{perTest: []*models.Mock{mRot}}

		callRot := sqsCall("dedup-live")
		callRot.Header = callRot.Header.Clone()
		callRot.Header.Set("Stripe-Signature", "t=2,v1=live-rotated-sig")

		res, err := h.VariableMatch(context.Background(), ReadVariableScope(dbRot), callRot, noise, []*models.Mock{mRot}, dbRot, func(*models.Mock) bool { return true }, nil)
		if err != nil || res.Outcome != VariableServed {
			t.Fatalf("VariableMatch with rotated Stripe-Signature = (%+v, %v), want VariableServed", res, err)
		}

		// Absent Stripe-Signature must NOT fit.
		mMiss := sqsSend("mock-var-sig-miss", "dedup-rec", models.MockVariables{"dedup": bindV("dedup-rec", "body.MessageDeduplicationId")})
		mMiss.Spec.HTTPReq.Header["Stripe-Signature"] = "t=1,v1=rec-sig"
		dbMiss := &varDb{perTest: []*models.Mock{mMiss}}
		callMiss := sqsCall("dedup-live")

		resMiss, err := h.VariableMatch(context.Background(), ReadVariableScope(dbMiss), callMiss, noise, []*models.Mock{mMiss}, dbMiss, func(*models.Mock) bool { return true }, nil)
		if err != nil || resMiss.Outcome == VariableServed {
			t.Fatalf("VariableMatch with absent Stripe-Signature = (%+v, %v), want non-served", resMiss, err)
		}
	})

	// StrictFits: recorded mock carries Stripe-Signature.
	t.Run("StrictFits_rotated_signature_fits_and_absent_does_not", func(t *testing.T) {
		rec := sqsSend("plain-sig", "d", nil)
		rec.Spec.HTTPReq.Header["Stripe-Signature"] = "t=1,v1=rec-sig"

		callRot := sqsCall("d")
		callRot.Header = callRot.Header.Clone()
		callRot.Header.Set("Stripe-Signature", "t=2,v1=live-rotated-sig")

		fitsRot, err := h.StrictFits(context.Background(), callRot, noise, []*models.Mock{rec})
		if err != nil || len(fitsRot) != 1 {
			t.Fatalf("StrictFits with rotated Stripe-Signature = (%d fits, %v), want 1", len(fitsRot), err)
		}

		callMiss := sqsCall("d")
		fitsMiss, err := h.StrictFits(context.Background(), callMiss, noise, []*models.Mock{rec})
		if err != nil || len(fitsMiss) != 0 {
			t.Fatalf("StrictFits with absent Stripe-Signature = (%d fits, %v), want 0", len(fitsMiss), err)
		}
	})
}
