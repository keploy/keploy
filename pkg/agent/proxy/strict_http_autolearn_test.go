package proxy

import (
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// TestStrictHTTP_AutoLearnValueNoise_AndRefusalHint covers the strict-matching
// --mock-noise-detection learning rule and refusal mark-hint rule:
//   - autoamt (int amount) and autonote (word note) in JSON body: served and
//     learned under --mock-noise-detection (1 notice, persisted to ReqBodyNoise),
//     then served green on a subsequent replay with --mock-noise-detection OFF.
//   - bizamt without --mock-noise-detection: stays refused, and the refusal
//     NextSteps names the real field path (body.amount / query.amount) and how
//     to mark it.
//   - swapamt with --mock-noise-detection: when a live value equals another
//     recording's recorded value at that field (even in another test via
//     RecordedAll), it is NEVER learned and stays refused.
//   - multi-call open test: multiple unused open-test recordings differing in
//     the same field are learned and served in recorded order; multiple
//     non-owned or different-field ambiguous recordings are refused.
//   - never-learned guards: WHO/auth headers, identity body keys, structural
//     changes, boolean flips, and URL path/query diffs are never learned.
func TestStrictHTTP_AutoLearnValueNoise_AndRefusalHint(t *testing.T) {
	t0 := time.Date(2026, 12, 25, 19, 10, 0, 0, time.UTC)

	t.Run("autoamt_and_autonote_learn_on_opt_then_green_off", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			path      string
			recBody   string
			liveBody1 string
			liveBody2 string
			wantField string
		}{
			{
				name:      "autoamt_w",
				path:      "/autoamt_w",
				recBody:   `{"amount":65758,"city":"Pune"}`,
				liveBody1: `{"amount":41299,"city":"Pune"}`,
				liveBody2: `{"amount":88321,"city":"Pune"}`,
				wantField: "body.amount",
			},
			{
				name:      "autoamt_r",
				path:      "/autoamt_r",
				recBody:   `{"amount":52104,"city":"Delhi"}`,
				liveBody1: `{"amount":77412,"city":"Delhi"}`,
				liveBody2: `{"amount":19005,"city":"Delhi"}`,
				wantField: "body.amount",
			},
			{
				name:      "autonote_w",
				path:      "/autonote_w",
				recBody:   `{"note":"for quiet river broad ladder","city":"Pune"}`,
				liveBody1: `{"note":"for green garden sharp bridge","city":"Pune"}`,
				liveBody2: `{"note":"for local market round table","city":"Pune"}`,
				wantField: "body.note",
			},
			{
				name:      "autonote_r",
				path:      "/autonote_r",
				recBody:   `{"note":"for local market round table","city":"Delhi"}`,
				liveBody1: `{"note":"for plain letter fresh basket","city":"Delhi"}`,
				liveBody2: `{"note":"for clean window empty pocket","city":"Delhi"}`,
				wantField: "body.note",
			},
			{
				name:      "autonote_word_and_code_unclear",
				path:      "/autonote_w",
				recBody:   `{"note":"for quiet ab12cd","city":"Pune"}`,
				liveBody1: `{"note":"for green ef34gh","city":"Pune"}`,
				liveBody2: `{"note":"for sharp ij56kl","city":"Pune"}`,
				wantField: "body.note",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// Step 1: replay with --mock-noise-detection ON learns the field.
				core, logs := observer.New(zap.InfoLevel)
				h := httpint.New(zap.New(core))
				m := makeExactHTTPMock("rec-"+tc.name, http.MethodPost, "127.0.0.1:8097", tc.path, "application/json", tc.recBody, `{"answer":"own-1"}`, t0)
				mm := stageNoiseDetectMM(t, "tc-"+tc.name, []*models.Mock{m}, t0)

				st, body, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{MockNoiseDetection: true},
					makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", tc.path, "application/json", tc.liveBody1))
				if st != http.StatusOK || body != `{"answer":"own-1"}` {
					t.Fatalf("replay 1 (opt ON): status=%d body=%q, want 200 own-1", st, body)
				}
				learned := consumedReqBodyNoiseByName(mm, "rec-"+tc.name)
				if got := sortedKeys(learned); !reflect.DeepEqual(got, []string{tc.wantField}) {
					t.Fatalf("replay 1 learned ReqBodyNoise = %v, want [%s]", got, tc.wantField)
				}
				if n := len(logs.FilterMessage("http: learned dynamic request-body noise under --mock-noise-detection").All()); n != 1 {
					t.Fatalf("expected 1 learning notice, got %d", n)
				}
				if n := len(logs.FilterMessage("HTTP replay notice: served recording on unclear dynamic request value (reported once per set; values omitted)").All()); n != 0 {
					t.Fatalf("must not emit duplicate unclear notice alongside learning notice, got %d", n)
				}

				// Step 2: replay with --mock-noise-detection OFF using persisted mark is green.
				h2 := httpint.New(zap.NewNop())
				m2 := makeExactHTTPMock("rec-"+tc.name, http.MethodPost, "127.0.0.1:8097", tc.path, "application/json", tc.recBody, `{"answer":"own-1"}`, t0)
				m2.Spec.ReqBodyNoise = learned
				mm2 := stageNoiseDetectMM(t, "tc-"+tc.name+"-after", []*models.Mock{m2}, t0)

				st2, body2, _ := sendRawHTTPWithOpts(t, h2, mm2, models.OutgoingOptions{MockNoiseDetection: false},
					makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", tc.path, "application/json", tc.liveBody2))
				if st2 != http.StatusOK || body2 != `{"answer":"own-1"}` {
					t.Fatalf("replay 2 (opt OFF after learning): status=%d body=%q, want 200 own-1", st2, body2)
				}
			})
		}
	})

	t.Run("bizamt_refused_without_opt_and_names_mark_path", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		m := makeExactHTTPMock("rec-bizamt", http.MethodPost, "127.0.0.1:8097", "/bizamt_w", "application/json",
			`{"amount":4101,"city":"Pune"}`, `{"answer":"id-1"}`, t0)
		mm := stageNoiseDetectMM(t, "tc-bizamt", []*models.Mock{m}, t0)

		st, _, rep := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{MockNoiseDetection: false},
			makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/bizamt_w", "application/json", `{"amount":8307,"city":"Pune"}`))
		if st == http.StatusOK {
			t.Fatalf("bizamt without --mock-noise-detection must be refused, got 200")
		}
		if rep == nil {
			t.Fatalf("expected mismatch report on refusal")
		}
		if !strings.Contains(rep.NextSteps, "body.amount") || !strings.Contains(rep.NextSteps, "requestbody") {
			t.Fatalf("body refusal NextSteps must name real field path and mark syntax, got %q", rep.NextSteps)
		}

		// Query-param value drift refusal must also name query.amount and how to mark it.
		hQ := httpint.New(zap.NewNop())
		mQ := makeExactHTTPMock("rec-bizamt-g", http.MethodGet, "127.0.0.1:8097", "/bizamt_g?amount=4101&city=Pune", "", "", `{"answer":"q-1"}`, t0)
		mmQ := stageNoiseDetectMM(t, "tc-bizamt-g", []*models.Mock{mQ}, t0)

		stQ, _, repQ := sendRawHTTPWithOpts(t, hQ, mmQ, models.OutgoingOptions{MockNoiseDetection: false},
			makeRawHTTPRequest(http.MethodGet, "127.0.0.1:8097", "/bizamt_g?amount=8307&city=Pune", "", ""))
		if stQ == http.StatusOK {
			t.Fatalf("query bizamt without --mock-noise-detection must be refused, got 200")
		}
		if repQ == nil {
			t.Fatalf("expected mismatch report on query refusal")
		}
		if !strings.Contains(repQ.NextSteps, "url.query.amount") || !strings.Contains(repQ.NextSteps, "noise.req") {
			t.Fatalf("query refusal NextSteps must name real field path url.query.amount and how to mark it, got %q", repQ.NextSteps)
		}
	})

	t.Run("swapamt_never_learned_even_with_opt", func(t *testing.T) {
		// Test 1 recorded amount=5213, Test 2 recorded amount=5226.
		// During Test 1 replay with --mock-noise-detection ON, live sends amount=5226
		// (Test 2's recorded value, visible only via RecordedAll). Must NEVER learn.
		h := httpint.New(zap.NewNop())
		m1 := makeExactHTTPMock("swap-1", http.MethodPost, "127.0.0.1:8097", "/swapamt_w", "application/json",
			`{"amount":5213,"city":"Pune"}`, `{"answer":"t1"}`, t0)
		m2 := makeExactHTTPMock("swap-2", http.MethodPost, "127.0.0.1:8097", "/swapamt_w", "application/json",
			`{"amount":5226,"city":"Pune"}`, `{"answer":"t2"}`, t0.Add(time.Second))

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		seedNoiseDetectOrigin(mm, []*models.Mock{m1, m2})
		mm.SetMocksWithWindow([]*models.Mock{m1, m2}, nil, t0.Add(-time.Second), t0.Add(time.Hour))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-swap-1", Start: t0.Add(-time.Second), End: t0.Add(500 * time.Millisecond)},
			{TestCase: "tc-swap-2", Start: t0.Add(500 * time.Millisecond), End: t0.Add(2 * time.Second)},
		})
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.ServeExactTest("tc-swap-1", []*models.Mock{m1})

		st, _, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{MockNoiseDetection: true},
			makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/swapamt_w", "application/json", `{"amount":5226,"city":"Pune"}`))
		if st == http.StatusOK {
			t.Fatalf("swapamt (live value matches another recording) must NEVER be served/learned, got 200")
		}
		if len(mm.GetConsumedMocks()) != 0 {
			t.Fatalf("swapamt must not consume or learn any mock, got %+v", mm.GetConsumedMocks())
		}
	})

	t.Run("multiple_unused_open_test_same_field_learned_in_recorded_order", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		m1 := makeExactHTTPMock("open-1", http.MethodPost, "127.0.0.1:8097", "/batch_w", "application/json",
			`{"amount":101,"city":"Pune"}`, `{"answer":"call-1"}`, t0)
		m2 := makeExactHTTPMock("open-2", http.MethodPost, "127.0.0.1:8097", "/batch_w", "application/json",
			`{"amount":202,"city":"Pune"}`, `{"answer":"call-2"}`, t0.Add(time.Second))
		mm := stageNoiseDetectMM(t, "tc-batch", []*models.Mock{m1, m2}, t0)

		st1, b1, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{MockNoiseDetection: true},
			makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/batch_w", "application/json", `{"amount":901,"city":"Pune"}`))
		st2, b2, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{MockNoiseDetection: true},
			makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/batch_w", "application/json", `{"amount":902,"city":"Pune"}`))
		if st1 != http.StatusOK || b1 != `{"answer":"call-1"}` || st2 != http.StatusOK || b2 != `{"answer":"call-2"}` {
			t.Fatalf("expected recorded order call-1 then call-2, got (%d,%q) then (%d,%q)", st1, b1, st2, b2)
		}
		consumedByName := make(map[string]map[string][]string)
		for _, st := range mm.GetConsumedMocks() {
			consumedByName[st.Name] = st.ReqBodyNoise
		}
		for _, name := range []string{"open-1", "open-2"} {
			if got := sortedKeys(consumedByName[name]); !reflect.DeepEqual(got, []string{"body.amount"}) {
				t.Fatalf("%s learned %v, want [body.amount]", name, got)
			}
		}
	})

	t.Run("ambiguous_non_owned_recordings_refused_even_with_opt", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		mA := makeExactHTTPMock("amb-a", http.MethodPost, "127.0.0.1:8097", "/amb2_w", "application/json",
			`{"a":1,"b":2,"c":3}`, `{"answer":"A"}`, t0)
		mB := makeExactHTTPMock("amb-b", http.MethodPost, "127.0.0.1:8097", "/amb2_w", "application/json",
			`{"a":4,"b":5,"c":6}`, `{"answer":"B"}`, t0.Add(time.Second))
		mmOther := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmOther.Close)
		mmOther.ResetForReplaySession()
		mmOther.ArmSetFence()
		seedNoiseDetectOrigin(mmOther, []*models.Mock{mA, mB})
		mmOther.SetMocksWithWindow([]*models.Mock{mA, mB}, nil, t0.Add(-time.Second), t0.Add(time.Hour))
		mmOther.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-other-1", Start: t0.Add(-time.Second), End: t0.Add(500 * time.Millisecond)},
			{TestCase: "tc-other-2", Start: t0.Add(500 * time.Millisecond), End: t0.Add(2 * time.Second)},
		})
		// Open test owns NEITHER mA nor mB.
		mmOther.ServeExactTest("tc-open-empty", nil)
		st, _, _ := sendRawHTTPWithOpts(t, h, mmOther, models.OutgoingOptions{MockNoiseDetection: true},
			makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/amb2_w", "application/json", `{"a":91,"b":92,"c":93}`))
		if st == http.StatusOK {
			t.Fatalf("two non-owned ambiguous recordings must be refused under --mock-noise-detection, got 200")
		}
	})

	t.Run("never_learns_identity_auth_or_structure_diffs", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			rec  string
			live string
		}{
			{"account_id", `{"account_id":1001,"city":"Pune"}`, `{"account_id":1002,"city":"Pune"}`},
			{"nested_user_id", `{"user":{"id":101},"city":"Pune"}`, `{"user":{"id":102},"city":"Pune"}`},
			{"nested_tenant_name", `{"tenant":{"name":"acme"},"city":"Pune"}`, `{"tenant":{"name":"globex"},"city":"Pune"}`},
			{"email", `{"email":"alice@example.com","city":"Pune"}`, `{"email":"bob@example.com","city":"Pune"}`},
			{"role", `{"role":"viewer","city":"Pune"}`, `{"role":"admin","city":"Pune"}`},
			{"secret_jwt_diff_sub",
				`{"note":"` + makeTestJWT(`{"alg":"HS256","typ":"JWT"}`, `{"sub":"alice","role":"user"}`, "sig-aaa-01") + `","city":"Pune"}`,
				`{"note":"` + makeTestJWT(`{"alg":"HS256","typ":"JWT"}`, `{"sub":"bob","role":"user"}`, "sig-bbb-02") + `","city":"Pune"}`},
			{"secret_bearer_plain", `{"note":"Bearer alice_secret_val","city":"Pune"}`, `{"note":"Bearer bob_secret_val","city":"Pune"}`},
			{"boolean_flip", `{"active":true,"city":"Pune"}`, `{"active":false,"city":"Pune"}`},
			{"type_change", `{"amount":100,"city":"Pune"}`, `{"amount":"100","city":"Pune"}`},
			{"added_key", `{"amount":100,"city":"Pune"}`, `{"amount":100,"city":"Pune","extra":1}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h := httpint.New(zap.NewNop())
				m := makeExactHTTPMock("guard-"+tc.name, http.MethodPost, "127.0.0.1:8097", "/guard_w", "application/json", tc.rec, `{"ok":true}`, t0)
				mm := stageNoiseDetectMM(t, "tc-guard-"+tc.name, []*models.Mock{m}, t0)
				st, _, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{MockNoiseDetection: true},
					makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/guard_w", "application/json", tc.live))
				if st == http.StatusOK {
					t.Fatalf("guard %s must NEVER be learned under --mock-noise-detection, got 200", tc.name)
				}
			})
		}

		// High-entropy credential prefixes (Bearer, AKIA, sk_live_) must NEVER
		// be persisted into ReqBodyNoise under --mock-noise-detection.
		for _, tc := range []struct {
			name string
			rec  string
			live string
		}{
			{"secret_bearer_tok", `{"note":"Bearer tok-aaa-11111111","city":"Pune"}`, `{"note":"Bearer tok-bbb-22222222","city":"Pune"}`},
			{"secret_akia", `{"note":"AKIAIOSFODNN7EXAMPLE","city":"Pune"}`, `{"note":"AKIAI44QH8DHBEXAMPLE","city":"Pune"}`},
			{"secret_sk_live", `{"note":"sk_live_51abcdef1234567890","city":"Pune"}`, `{"note":"sk_live_51fedcba0987654321","city":"Pune"}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h := httpint.New(zap.NewNop())
				m := makeExactHTTPMock("sec-"+tc.name, http.MethodPost, "127.0.0.1:8097", "/guard_w", "application/json", tc.rec, `{"ok":true}`, t0)
				mm := stageNoiseDetectMM(t, "tc-sec-"+tc.name, []*models.Mock{m}, t0)
				_, _, _ = sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{MockNoiseDetection: true},
					makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/guard_w", "application/json", tc.live))
				if got := consumedReqBodyNoiseByName(mm, "sec-"+tc.name); len(got) != 0 {
					t.Fatalf("secret %s must NEVER persist ReqBodyNoise, got %v", tc.name, got)
				}
			})
		}
	})

	t.Run("who_auth_headers_strict_index_incomplete_form_and_query_hint_guards", func(t *testing.T) {
		// Changed WHO/auth/login headers must NEVER be served or learned.
		for _, hdr := range []struct {
			name string
			recV string
			livV string
		}{
			{"Authorization", "Bearer alice-token-111", "Bearer bob-token-222"},
			{"Cookie", "sid=alice", "sid=bob"},
			{"X-Api-Key", "key-alice", "key-bob"},
			{"X-User-Id", "u-alice", "u-bob"},
			{"X-Tenant-Id", "t-acme", "t-globex"},
		} {
			t.Run("header_"+hdr.name, func(t *testing.T) {
				h := httpint.New(zap.NewNop())
				m := makeExactHTTPMock("hdr-"+hdr.name, http.MethodPost, "127.0.0.1:8097", "/orders", "application/json",
					`{"amount":100,"city":"Pune"}`, `{"user":"alice"}`, t0)
				m.Spec.HTTPReq.Header[hdr.name] = hdr.recV
				mm := stageNoiseDetectMM(t, "tc-hdr-"+hdr.name, []*models.Mock{m}, t0)

				liveBody := `{"amount":200,"city":"Pune"}`
				raw := []byte(fmt.Sprintf("POST /orders HTTP/1.1\r\n"+
					"Host: 127.0.0.1:8097\r\n"+
					"User-Agent: Go-http-client/1.1\r\n"+
					"%s: %s\r\n"+
					"Content-Type: application/json\r\n"+
					"Content-Length: %d\r\n\r\n%s", hdr.name, hdr.livV, len(liveBody), liveBody))
				st, _, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{MockNoiseDetection: true}, raw)
				if st == http.StatusOK {
					t.Fatalf("changed %s header must NEVER be served/learned under --mock-noise-detection, got 200", hdr.name)
				}
				if len(mm.GetConsumedMocks()) != 0 {
					t.Fatalf("changed %s header must not consume or persist noise", hdr.name)
				}
			})
		}

		// Incomplete origin index (no SetRecordedAll) must fail closed (refuse).
		t.Run("index_incomplete_fails_closed", func(t *testing.T) {
			h := httpint.New(zap.NewNop())
			m := makeExactHTTPMock("inc-1", http.MethodPost, "127.0.0.1:8097", "/inc_w", "application/json",
				`{"amount":100,"city":"Pune"}`, `{"ok":1}`, t0)
			mm := stageExactTestMM(t, "tc-inc-1", []*models.Mock{m}, t0)
			st, _, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{MockNoiseDetection: true},
				makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/inc_w", "application/json", `{"amount":200,"city":"Pune"}`))
			if st == http.StatusOK {
				t.Fatalf("incomplete origin index must refuse value-only learning, got 200")
			}
		})

		// --mock-noise-strict ON refuses unlearned value drift.
		t.Run("mock_noise_strict_refuses", func(t *testing.T) {
			h := httpint.New(zap.NewNop())
			m := makeExactHTTPMock("strict-1", http.MethodPost, "127.0.0.1:8097", "/strict_w", "application/json",
				`{"amount":100,"city":"Pune"}`, `{"ok":1}`, t0)
			mm := stageNoiseDetectMM(t, "tc-strict-1", []*models.Mock{m}, t0)
			st, _, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{MockNoiseDetection: true, MockNoiseStrict: true},
				makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/strict_w", "application/json", `{"amount":200,"city":"Pune"}`))
			if st == http.StatusOK {
				t.Fatalf("--mock-noise-strict ON must refuse unlearned value drift, got 200")
			}
		})

		// Form-urlencoded learning + repeated-key swapamt refusal.
		t.Run("form_learn_and_repeated_key_swapamt_refused", func(t *testing.T) {
			h := httpint.New(zap.NewNop())
			m1 := makeExactHTTPMock("form-swap-1", http.MethodPost, "127.0.0.1:8097", "/form_w", "application/x-www-form-urlencoded",
				"k=100&k=200&city=Pune", `{"ok":1}`, t0)
			m2 := makeExactHTTPMock("form-swap-2", http.MethodPost, "127.0.0.1:8097", "/form_w", "application/x-www-form-urlencoded",
				"k=300&k=400&city=Pune", `{"ok":2}`, t0.Add(time.Second))
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			seedNoiseDetectOrigin(mm, []*models.Mock{m1, m2})
			mm.SetMocksWithWindow([]*models.Mock{m1, m2}, nil, t0.Add(-time.Second), t0.Add(time.Hour))
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "tc-form-1", Start: t0.Add(-time.Second), End: t0.Add(500 * time.Millisecond)},
				{TestCase: "tc-form-2", Start: t0.Add(500 * time.Millisecond), End: t0.Add(2 * time.Second)},
			})
			mm.ServeExactPool(models.PoolKeyNone, nil)
			mm.ServeExactTest("tc-form-1", []*models.Mock{m1})
			// First value 300 is known from m2, second value 999 is fresh -> MUST refuse!
			st, _, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{MockNoiseDetection: true},
				makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/form_w", "application/x-www-form-urlencoded", "k=300&k=999&city=Pune"))
			if st == http.StatusOK {
				t.Fatalf("repeated form key containing known swap value must be refused, got 200")
			}
			// Both fresh -> learned!
			st2, b2, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{MockNoiseDetection: true},
				makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/form_w", "application/x-www-form-urlencoded", "k=701&k=702&city=Pune"))
			if st2 != http.StatusOK || b2 != `{"ok":1}` {
				t.Fatalf("fresh form values must learn: status=%d body=%q", st2, b2)
			}
		})

		// strictQueryMarkHint must NOT fire on sensitive params, multi-valued params, wrong routes, auth header diffs, or signing params.
		t.Run("query_hint_negative_guards", func(t *testing.T) {
			// Sensitive query param (?token=...) -> no noise.req hint.
			h1 := httpint.New(zap.NewNop())
			m1 := makeExactHTTPMock("q-sens", http.MethodGet, "127.0.0.1:8097", "/sec?token=secret-aaa&city=Pune", "", "", `{"ok":1}`, t0)
			mm1 := stageNoiseDetectMM(t, "tc-q-sens", []*models.Mock{m1}, t0)
			_, _, rep1 := sendRawHTTPWithOpts(t, h1, mm1, models.OutgoingOptions{MockNoiseDetection: false},
				makeRawHTTPRequest(http.MethodGet, "127.0.0.1:8097", "/sec?token=secret-bbb&city=Pune", "", ""))
			if rep1 == nil || strings.Contains(rep1.NextSteps, "url.query.token") {
				t.Fatalf("sensitive query param must not suggest url.query.token, got %+v", rep1)
			}

			// Signing query param (?sig=...) -> no noise.req hint.
			hSig := httpint.New(zap.NewNop())
			mSig := makeExactHTTPMock("q-sig", http.MethodGet, "127.0.0.1:8097", "/sec?sig=abc111&city=Pune", "", "", `{"ok":1}`, t0)
			mmSig := stageNoiseDetectMM(t, "tc-q-sig", []*models.Mock{mSig}, t0)
			_, _, repSig := sendRawHTTPWithOpts(t, hSig, mmSig, models.OutgoingOptions{MockNoiseDetection: false},
				makeRawHTTPRequest(http.MethodGet, "127.0.0.1:8097", "/sec?sig=xyz999&city=Pune", "", ""))
			if repSig == nil || strings.Contains(repSig.NextSteps, "url.query.sig") {
				t.Fatalf("signing query param must not suggest url.query.sig, got %+v", repSig)
			}

			// Cross-user Authorization header diff alongside query diff -> no noise.req hint.
			hAuth := httpint.New(zap.NewNop())
			mAuth := makeExactHTTPMock("q-auth", http.MethodGet, "127.0.0.1:8097", "/orders?amount=100", "", "", `{"ok":1}`, t0)
			mAuth.Spec.HTTPReq.Header["Authorization"] = "Bearer alice-token"
			mmAuth := stageNoiseDetectMM(t, "tc-q-auth", []*models.Mock{mAuth}, t0)
			rawAuthReq := []byte("GET /orders?amount=200 HTTP/1.1\r\nHost: 127.0.0.1:8097\r\nAuthorization: Bearer bob-token\r\n\r\n")
			_, _, repAuth := sendRawHTTPWithOpts(t, hAuth, mmAuth, models.OutgoingOptions{MockNoiseDetection: false}, rawAuthReq)
			if repAuth == nil || strings.Contains(repAuth.NextSteps, "url.query.amount") {
				t.Fatalf("cross-user Authorization refusal must not suggest url.query.amount, got %+v", repAuth)
			}

			// Multi-valued query param (?tag=a&tag=b -> ?tag=a&tag=c) -> no noise.req hint.
			h2 := httpint.New(zap.NewNop())
			m2 := makeExactHTTPMock("q-multi", http.MethodGet, "127.0.0.1:8097", "/items?tag=a&tag=b", "", "", `{"ok":1}`, t0)
			mm2 := stageNoiseDetectMM(t, "tc-q-multi", []*models.Mock{m2}, t0)
			_, _, rep2 := sendRawHTTPWithOpts(t, h2, mm2, models.OutgoingOptions{MockNoiseDetection: false},
				makeRawHTTPRequest(http.MethodGet, "127.0.0.1:8097", "/items?tag=a&tag=c", "", ""))
			if rep2 == nil || strings.Contains(rep2.NextSteps, "url.query.tag") {
				t.Fatalf("multi-valued query param must not suggest url.query.tag, got %+v", rep2)
			}

			// Wrong path + query diff -> no noise.req hint.
			h3 := httpint.New(zap.NewNop())
			m3 := makeExactHTTPMock("q-route", http.MethodGet, "127.0.0.1:8097", "/v1/foo?amount=100", "", "", `{"ok":1}`, t0)
			mm3 := stageNoiseDetectMM(t, "tc-q-route", []*models.Mock{m3}, t0)
			_, _, rep3 := sendRawHTTPWithOpts(t, h3, mm3, models.OutgoingOptions{MockNoiseDetection: false},
				makeRawHTTPRequest(http.MethodGet, "127.0.0.1:8097", "/v1/bar?amount=200", "", ""))
			if rep3 == nil || strings.Contains(rep3.NextSteps, "url.query.amount") {
				t.Fatalf("wrong-route refusal must not suggest url.query.amount, got %+v", rep3)
			}
		})

		// Non-owned single recording during an open test and outside-test single recording must be refused (never served or learned).
		t.Run("non_owned_and_outside_test_single_recording_refused", func(t *testing.T) {
			h := httpint.New(zap.NewNop())
			mOther := makeExactHTTPMock("other-test-w", http.MethodPost, "127.0.0.1:8097", "/orders", "application/json", `{"amount":100,"city":"Pune"}`, `{"ok":1}`, t0)
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			seedNoiseDetectOrigin(mm, []*models.Mock{mOther})
			mm.SetMocksWithWindow(nil, []*models.Mock{mOther}, t0.Add(-time.Second), t0.Add(time.Hour))
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "tc-open", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
				{TestCase: "tc-other", Start: t0.Add(-time.Second), End: t0.Add(time.Second)},
			})
			mm.ServeExactPool(models.PoolKeyNone, nil)
			mm.ServeExactTest("tc-open", nil)
			st, _, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{MockNoiseDetection: true},
				makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/orders", "application/json", `{"amount":999,"city":"Pune"}`))
			if st == http.StatusOK {
				t.Fatalf("non-owned single recording during open test must not be served or learned, got 200")
			}
			if len(consumedReqBodyNoiseByName(mm, "other-test-w")) > 0 || len(mOther.Spec.ReqBodyNoise) > 0 {
				t.Fatalf("non-owned recording must not be mutated with ReqBodyNoise")
			}

			// Concurrent-shared recording during an open test must NOT be
			// served or persist ReqBodyNoise via value-only learning.
			mConc := makeExactHTTPMock("concurrent-own-w", http.MethodPost, "127.0.0.1:8097", "/orders", "application/json", `{"amount":100,"city":"Pune"}`, `{"ok":1}`, t0)
			mmConc := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mmConc.Close)
			mmConc.ResetForReplaySession()
			mmConc.ArmSetFence()
			seedNoiseDetectOrigin(mmConc, []*models.Mock{mConc})
			mmConc.SetMocksWithWindow([]*models.Mock{mConc}, nil, t0.Add(-time.Second), t0.Add(time.Hour))
			mmConc.SeedRecordedWindows([]models.TestWindow{{TestCase: "tc-conc", Start: t0.Add(-time.Second), End: t0.Add(time.Hour)}})
			mmConc.ServeExactPool(models.PoolKeyNone, nil)
			mmConc.ServeExactTestConcurrent("tc-conc", nil, []*models.Mock{mConc})
			stConc, _, _ := sendRawHTTPWithOpts(t, h, mmConc, models.OutgoingOptions{MockNoiseDetection: true},
				makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/orders", "application/json", `{"amount":999,"city":"Pune"}`))
			if stConc == http.StatusOK {
				t.Fatalf("concurrent-shared business-value drift must not be served via value-only learning, got 200")
			}
			if len(consumedReqBodyNoiseByName(mmConc, "concurrent-own-w")) > 0 || len(mConc.Spec.ReqBodyNoise) > 0 {
				t.Fatalf("concurrent-shared business-value drift must not persist ReqBodyNoise")
			}

			// Outside a test (startup call): app-made values (UUID/timestamp) MUST
			// still learn marks under --mock-noise-detection so a subsequent
			// --mock-noise-strict=true replay serves the startup call (v3.13.23 parity).
			recTS := t0.UTC().Format(time.RFC3339)
			liveTS := t0.Add(5 * time.Second).UTC().Format(time.RFC3339)
			mStart := makeExactHTTPMock("outside-startup-register", http.MethodPost, "127.0.0.1:8097", "/register", "application/json",
				`{"app":"svc","started":"`+recTS+`","run_id":"11111111-1111-4111-8111-111111111111"}`, `{"registered":true}`, t0)
			mStart.TestModeInfo.Lifetime = models.LifetimeSession
			mStart.TestModeInfo.Consume = models.ConsumeReuse
			mStart.TestModeInfo.LifetimeDerived = true
			mmStart := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mmStart.Close)
			mmStart.SetExactMatching(true)
			mmStart.ResetForReplaySession()
			mmStart.ArmSetFence()
			seedNoiseDetectOrigin(mmStart, []*models.Mock{mStart})
			mmStart.SetMocksWithWindow(nil, []*models.Mock{mStart}, t0.Add(-time.Second), t0.Add(time.Hour))
			mmStart.SetPoolNames([]string{mStart.Name})
			mmStart.ServeExactPool("before", []string{mStart.Name})
			liveStartReq := makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/register", "application/json",
				`{"app":"svc","started":"`+liveTS+`","run_id":"22222222-2222-4222-8222-222222222222"}`)
			stLearn, _, _ := sendRawHTTPWithOpts(t, h, mmStart, models.OutgoingOptions{MockNoiseDetection: true}, liveStartReq)
			if stLearn != http.StatusOK {
				t.Fatalf("startup app-made POST under --mock-noise-detection must serve, got %d", stLearn)
			}
			learnedStart := consumedReqBodyNoiseByName(mmStart, "outside-startup-register")
			if len(learnedStart) == 0 {
				t.Fatalf("startup app-made POST must persist ReqBodyNoise for subsequent --mock-noise-strict replay")
			}
			mStartStrict := makeExactHTTPMock("outside-startup-register", http.MethodPost, "127.0.0.1:8097", "/register", "application/json",
				`{"app":"svc","started":"`+recTS+`","run_id":"11111111-1111-4111-8111-111111111111"}`, `{"registered":true}`, t0)
			mStartStrict.TestModeInfo.Lifetime = models.LifetimeSession
			mStartStrict.TestModeInfo.Consume = models.ConsumeReuse
			mStartStrict.TestModeInfo.LifetimeDerived = true
			mStartStrict.Spec.ReqBodyNoise = learnedStart
			mmStrict := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mmStrict.Close)
			mmStrict.SetExactMatching(true)
			mmStrict.ResetForReplaySession()
			mmStrict.ArmSetFence()
			mmStrict.SetMocksWithWindow(nil, []*models.Mock{mStartStrict}, t0.Add(-time.Second), t0.Add(time.Hour))
			mmStrict.SetPoolNames([]string{mStartStrict.Name})
			mmStrict.ServeExactPool("before", []string{mStartStrict.Name})
			stStrict, _, _ := sendRawHTTPWithOpts(t, h, mmStrict, models.OutgoingOptions{MockNoiseStrict: true}, liveStartReq)
			if stStrict != http.StatusOK {
				t.Fatalf("startup app-made POST with learned ReqBodyNoise must serve under --mock-noise-strict, got %d", stStrict)
			}
		})

		// Numbered IDs (ord-12345) and mixed prose+ID bodies must NOT persist ReqBodyNoise via unclear pick, while multi-word prose notes DO.
		t.Run("unclear_prose_only_blocks_numbered_ids_and_mixed_bodies", func(t *testing.T) {
			// Single-token numbered ID: ord-12345 -> ord-67890 must NOT persist ReqBodyNoise.
			h1 := httpint.New(zap.NewNop())
			mID := makeExactHTTPMock("unclear-ord-id", http.MethodPost, "127.0.0.1:8097", "/ship", "application/json", `{"order_id":"ord-12345","city":"Pune"}`, `{"ok":1}`, t0)
			mm1 := stageNoiseDetectMM(t, "tc-ord-id", []*models.Mock{mID}, t0)
			_, _, _ = sendRawHTTPWithOpts(t, h1, mm1, models.OutgoingOptions{MockNoiseDetection: true},
				makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/ship", "application/json", `{"order_id":"ord-67890","city":"Pune"}`))
			if got := consumedReqBodyNoiseByName(mm1, "unclear-ord-id"); len(got) > 0 {
				t.Fatalf("numbered ID ord-12345 must not persist ReqBodyNoise, got %v", got)
			}

			// Mixed prose + numbered ID: must NOT persist either field via unclear pick.
			h2 := httpint.New(zap.NewNop())
			mMix := makeExactHTTPMock("unclear-mix", http.MethodPost, "127.0.0.1:8097", "/ship", "application/json", `{"note":"for quiet 1","order_ref":"ord-12345"}`, `{"ok":1}`, t0)
			mm2 := stageNoiseDetectMM(t, "tc-mix", []*models.Mock{mMix}, t0)
			_, _, _ = sendRawHTTPWithOpts(t, h2, mm2, models.OutgoingOptions{MockNoiseDetection: true},
				makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/ship", "application/json", `{"note":"for brisk 2","order_ref":"ord-67890"}`))
			if got := consumedReqBodyNoiseByName(mm2, "unclear-mix"); len(got) > 0 {
				t.Fatalf("mixed prose + numbered ID must not persist ReqBodyNoise, got %v", got)
			}

			// Multi-word prose note alone: MUST persist body.note.
			h3 := httpint.New(zap.NewNop())
			mNote := makeExactHTTPMock("unclear-note", http.MethodPost, "127.0.0.1:8097", "/note", "application/json", `{"note":"for quiet 101","city":"Pune"}`, `{"ok":1}`, t0)
			mm3 := stageNoiseDetectMM(t, "tc-note", []*models.Mock{mNote}, t0)
			st3, _, _ := sendRawHTTPWithOpts(t, h3, mm3, models.OutgoingOptions{MockNoiseDetection: true},
				makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/note", "application/json", `{"note":"for brisk 202","city":"Pune"}`))
			if st3 != http.StatusOK {
				t.Fatalf("multi-word prose note must serve, got %d", st3)
			}
			gotNote := consumedReqBodyNoiseByName(mm3, "unclear-note")
			if _, ok := gotNote["body.note"]; !ok {
				t.Fatalf("multi-word prose note must persist body.note ReqBodyNoise, got %v", gotNote)
			}
		})

		// ConsumeReuse mocks served via value-only noise detection must advance in servedTracker (m1 -> m2, never re-serving m1).
		t.Run("consume_reuse_advances_across_learned_calls", func(t *testing.T) {
			h := httpint.New(zap.NewNop())
			m1 := makeExactHTTPMock("reuse-1", http.MethodPost, "127.0.0.1:8097", "/bizamt", "application/json", `{"amount":10,"city":"Pune"}`, `{"resp":"first"}`, t0)
			m2 := makeExactHTTPMock("reuse-2", http.MethodPost, "127.0.0.1:8097", "/bizamt", "application/json", `{"amount":20,"city":"Pune"}`, `{"resp":"second"}`, t0.Add(100*time.Millisecond))
			m1.TestModeInfo.Consume = models.ConsumeReuse
			m2.TestModeInfo.Consume = models.ConsumeReuse
			mm := stageNoiseDetectMM(t, "tc-reuse", []*models.Mock{m1, m2}, t0)

			st1, b1, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{MockNoiseDetection: true},
				makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/bizamt", "application/json", `{"amount":101,"city":"Pune"}`))
			if st1 != http.StatusOK || b1 != `{"resp":"first"}` {
				t.Fatalf("call 1 want first reuse mock, got status=%d body=%q", st1, b1)
			}
			st2, b2, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{MockNoiseDetection: true},
				makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/bizamt", "application/json", `{"amount":202,"city":"Pune"}`))
			if st2 != http.StatusOK || b2 != `{"resp":"second"}` {
				t.Fatalf("call 2 must advance to second reuse mock (not re-serve m1), got status=%d body=%q", st2, b2)
			}
		})

		// Concurrent overlapping neighbour mocks (neighx / neighc) must NEVER be
		// served or marked via value-only or unclear prose learning, even when
		// openTestOwner reports true for concurrent candidates.
		t.Run("concurrent_neighbour_mock_never_served_or_marked", func(t *testing.T) {
			h := httpint.New(zap.NewNop())
			mOwn := makeExactHTTPMock("neigh-own", http.MethodPost, "127.0.0.1:8097", "/neigh", "application/json", `{"amount":6101,"city":"Pune"}`, `{"resp":"own"}`, t0)
			mNeigh := makeExactHTTPMock("neigh-other", http.MethodPost, "127.0.0.1:8097", "/neigh", "application/json", `{"amount":6202,"city":"Delhi"}`, `{"resp":"other"}`, t0.Add(10*time.Millisecond))

			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			mm.SetMocksWithWindow([]*models.Mock{mOwn, mNeigh}, nil, models.BaseTime, t0.Add(time.Hour))
			mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "tc-neigh", Start: t0, End: t0.Add(5 * time.Second)}})
			mm.ServeExactTestConcurrent("tc-neigh", []*models.Mock{mOwn}, []*models.Mock{mNeigh})

			// neighc: live sends amount=7303 + Delhi (matches neighbour city, differs in 1 field from neighbour, 2 from own).
			// Neighbour is Concurrent -> must NOT steal neighbour or mark it.
			stC, _, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{MockNoiseDetection: true},
				makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/neigh", "application/json", `{"amount":7303,"city":"Delhi"}`))
			if stC == http.StatusOK {
				t.Fatalf("neighc must not steal concurrent neighbour mock, got 200")
			}
			if got := consumedReqBodyNoiseByName(mm, "neigh-other"); len(got) > 0 {
				t.Fatalf("concurrent neighbour mock must never persist ReqBodyNoise, got %v", got)
			}

			// neighx: own mock consumed by exact call, then extra call with new amount must NOT steal concurrent neighbour.
			h2 := httpint.New(zap.NewNop())
			mOwn2 := makeExactHTTPMock("neighx-own", http.MethodPost, "127.0.0.1:8097", "/neighx", "application/json", `{"amount":6101,"city":"Pune"}`, `{"resp":"own"}`, t0)
			mNeigh2 := makeExactHTTPMock("neighx-other", http.MethodPost, "127.0.0.1:8097", "/neighx", "application/json", `{"amount":6202,"city":"Pune"}`, `{"resp":"other"}`, t0.Add(10*time.Millisecond))
			mm2 := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm2.Close)
			mm2.ResetForReplaySession()
			mm2.ArmSetFence()
			mm2.SetMocksWithWindow([]*models.Mock{mOwn2, mNeigh2}, nil, models.BaseTime, t0.Add(time.Hour))
			mm2.SeedRecordedWindows([]models.TestWindow{{TestCase: "tc-neighx", Start: t0, End: t0.Add(5 * time.Second)}})
			mm2.ServeExactTestConcurrent("tc-neighx", []*models.Mock{mOwn2}, []*models.Mock{mNeigh2})

			st1, b1, _ := sendRawHTTPWithOpts(t, h2, mm2, models.OutgoingOptions{MockNoiseDetection: true},
				makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/neighx", "application/json", `{"amount":6101,"city":"Pune"}`))
			if st1 != http.StatusOK || b1 != `{"resp":"own"}` {
				t.Fatalf("neighx call 1 expected own, got status=%d body=%q", st1, b1)
			}
			st2, _, _ := sendRawHTTPWithOpts(t, h2, mm2, models.OutgoingOptions{MockNoiseDetection: true},
				makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/neighx", "application/json", `{"amount":7303,"city":"Pune"}`))
			if st2 == http.StatusOK {
				t.Fatalf("neighx extra call must not steal concurrent neighbour mock, got 200")
			}
			if got := consumedReqBodyNoiseByName(mm2, "neighx-other"); len(got) > 0 {
				t.Fatalf("neighx concurrent neighbour mock must never persist ReqBodyNoise, got %v", got)
			}
		})

		// App-made body values must still learn and persist ReqBodyNoise when
		// Authorization (SigV4 or rotated same-user JWT) or Idempotency-Key
		// changes per call, so a subsequent --mock-noise-strict replay serves 200.
		t.Run("learn_then_strict_sigv4_idempotency_key_and_rotated_jwt", func(t *testing.T) {
			recTS := t0.Format(time.RFC3339Nano)
			liveTS := time.Now().UTC().Format(time.RFC3339Nano)
			cases := []struct {
				name       string
				headerKey  string
				recHdrVal  string
				liveHdrVal string
			}{
				{
					name:       "aws_sigv4",
					headerKey:  "Authorization",
					recHdrVal:  "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20261225/us-east-1/dynamodb/aws4_request, SignedHeaders=content-type;host;x-amz-date, Signature=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
					liveHdrVal: "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20261226/us-east-1/dynamodb/aws4_request, SignedHeaders=content-type;host;x-amz-date, Signature=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
				},
				{
					name:       "idempotency_key",
					headerKey:  "Idempotency-Key",
					recHdrVal:  "11111111-1111-4111-8111-111111111111",
					liveHdrVal: "22222222-2222-4222-8222-222222222222",
				},
				{
					name:       "rotated_jwt",
					headerKey:  "Authorization",
					recHdrVal:  "Bearer eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ1c2VyLTEiLCJleHAiOjE3MDAwMDAwMDF9.sig111111111111111111111111",
					liveHdrVal: "Bearer eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ1c2VyLTEiLCJleHAiOjE4MDAwMDAwMDJ9.sig222222222222222222222222",
				},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					h := httpint.New(zap.NewNop())
					recBody := fmt.Sprintf(`{"request_id":"9a4f8a60-fc71-4e31-a910-3a1554e8e744","at":%q,"sku":"A1"}`, recTS)
					liveBody := fmt.Sprintf(`{"request_id":"c2b8e4d1-7f3a-4b92-8c61-7e50d2a19f08","at":%q,"sku":"A1"}`, liveTS)
					m := makeExactHTTPMock("m-"+tc.name, http.MethodPost, "127.0.0.1:8097", "/v1/orders", "application/json", recBody, `{"ok":1}`, t0)
					m.Spec.HTTPReq.Header[tc.headerKey] = tc.recHdrVal

					mm := stageNoiseDetectMM(t, "tc-"+tc.name, []*models.Mock{m}, t0)
					liveReq := []byte(fmt.Sprintf("POST /v1/orders HTTP/1.1\r\nHost: 127.0.0.1:8097\r\nUser-Agent: Go-http-client/1.1\r\nContent-Type: application/json\r\n%s: %s\r\nContent-Length: %d\r\n\r\n%s",
						tc.headerKey, tc.liveHdrVal, len(liveBody), liveBody))

					st1, _, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{MockNoiseDetection: true}, liveReq)
					if st1 != http.StatusOK {
						t.Fatalf("learn run expected 200, got %d", st1)
					}
					learned := consumedReqBodyNoiseByName(mm, m.Name)
					if _, ok := learned["body.request_id"]; !ok {
						t.Fatalf("expected body.request_id learned with %s rotation, got %v", tc.headerKey, learned)
					}

					// Pass 2: --mock-noise-strict with learned ReqBodyNoise must serve 200.
					mStrict := *m
					mStrict.Spec.ReqBodyNoise = learned
					mmStrict := stageNoiseDetectMM(t, "tc-"+tc.name+"-strict", []*models.Mock{&mStrict}, t0)
					st2, _, _ := sendRawHTTPWithOpts(t, h, mmStrict, models.OutgoingOptions{MockNoiseStrict: true}, liveReq)
					if st2 != http.StatusOK {
						t.Fatalf("strict run after learning with %s expected 200, got %d", tc.headerKey, st2)
					}
				})
			}
		})

		// Overlapping tests' shared recordings must still learn app-made body
		// values (UUID/timestamp) so --mock-noise-strict serves 200.
		t.Run("learn_then_strict_concurrent_shared_app_made_uuid", func(t *testing.T) {
			h := httpint.New(zap.NewNop())
			recBody := `{"request_id":"9a4f8a60-fc71-4e31-a910-3a1554e8e744","sku":"A1"}`
			liveBody := `{"request_id":"d4e7f129-3b65-4a88-9e12-6f0c84b3a715","sku":"A1"}`
			mShared := makeExactHTTPMock("conc-appmade", http.MethodPost, "127.0.0.1:8097", "/v1/shared", "application/json", recBody, `{"ok":1}`, t0)

			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			seedNoiseDetectOrigin(mm, []*models.Mock{mShared})
			mm.SetMocksWithWindow([]*models.Mock{mShared}, nil, models.BaseTime, t0.Add(time.Hour))
			mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "tc-conc-app", Start: t0, End: t0.Add(5 * time.Second)}})
			mm.ServeExactPool(models.PoolKeyNone, nil)
			mm.ServeExactTestConcurrent("tc-conc-app", nil, []*models.Mock{mShared})

			liveReq := makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/v1/shared", "application/json", liveBody)
			st1, _, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{MockNoiseDetection: true}, liveReq)
			if st1 != http.StatusOK {
				t.Fatalf("concurrent shared app-made learn run expected 200, got %d", st1)
			}
			learned := consumedReqBodyNoiseByName(mm, "conc-appmade")
			if _, ok := learned["body.request_id"]; !ok {
				t.Fatalf("expected body.request_id learned on shared overlapping recording, got %v", learned)
			}

			mStrict := *mShared
			mStrict.Spec.ReqBodyNoise = learned
			mmStrict := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mmStrict.Close)
			mmStrict.ResetForReplaySession()
			mmStrict.ArmSetFence()
			seedNoiseDetectOrigin(mmStrict, []*models.Mock{&mStrict})
			mmStrict.SetMocksWithWindow([]*models.Mock{&mStrict}, nil, models.BaseTime, t0.Add(time.Hour))
			mmStrict.SeedRecordedWindows([]models.TestWindow{{TestCase: "tc-conc-app-strict", Start: t0, End: t0.Add(5 * time.Second)}})
			mmStrict.ServeExactPool(models.PoolKeyNone, nil)
			mmStrict.ServeExactTestConcurrent("tc-conc-app-strict", nil, []*models.Mock{&mStrict})

			st2, _, _ := sendRawHTTPWithOpts(t, h, mmStrict, models.OutgoingOptions{MockNoiseStrict: true}, liveReq)
			if st2 != http.StatusOK {
				t.Fatalf("strict run on concurrent shared app-made recording expected 200, got %d", st2)
			}
		})

		// Measured fields (duration_ms) alongside app-made UUID and timestamp,
		// as well as multi-word prose alongside UUID, must learn and serve 200
		// under --mock-noise-strict.
		t.Run("learn_then_strict_uuid_with_measured_duration_and_prose", func(t *testing.T) {
			recTS := t0.Format(time.RFC3339Nano)
			liveTS := time.Now().UTC().Format(time.RFC3339Nano)

			// Case 1: UUID + timestamp + measured duration_ms.
			h1 := httpint.New(zap.NewNop())
			recAudit := fmt.Sprintf(`{"event_id":"9a4f8a60-fc71-4e31-a910-3a1554e8e744","at":%q,"duration_ms":120}`, recTS)
			liveAudit := fmt.Sprintf(`{"event_id":"f18a2c53-9d04-4e7b-b321-8c94e50a6d27","at":%q,"duration_ms":135}`, liveTS)
			mAudit := makeExactHTTPMock("m-audit-meas", http.MethodPost, "127.0.0.1:8097", "/audit", "application/json", recAudit, `{"ok":1}`, t0)
			mm1 := stageNoiseDetectMM(t, "tc-audit-meas", []*models.Mock{mAudit}, t0)
			liveReq1 := makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/audit", "application/json", liveAudit)
			st1, _, _ := sendRawHTTPWithOpts(t, h1, mm1, models.OutgoingOptions{MockNoiseDetection: true}, liveReq1)
			if st1 != http.StatusOK {
				t.Fatalf("audit measured learn run expected 200, got %d", st1)
			}
			learned1 := consumedReqBodyNoiseByName(mm1, "m-audit-meas")
			for _, wantKey := range []string{"body.event_id", "body.at", "body.duration_ms"} {
				if _, ok := learned1[wantKey]; !ok {
					t.Fatalf("expected %s learned on audit measured call, got %v", wantKey, learned1)
				}
			}
			mAuditStrict := *mAudit
			mAuditStrict.Spec.ReqBodyNoise = learned1
			mm1Strict := stageNoiseDetectMM(t, "tc-audit-meas-strict", []*models.Mock{&mAuditStrict}, t0)
			if stS1, _, _ := sendRawHTTPWithOpts(t, h1, mm1Strict, models.OutgoingOptions{MockNoiseStrict: true}, liveReq1); stS1 != http.StatusOK {
				t.Fatalf("audit measured strict run expected 200, got %d", stS1)
			}

			// Case 2: UUID + multi-word prose note.
			h2 := httpint.New(zap.NewNop())
			recMail := `{"event_id":"9a4f8a60-fc71-4e31-a910-3a1554e8e744","note":"for quiet 101","city":"Pune"}`
			liveMail := `{"event_id":"e73b5d91-2c48-4f6a-8190-5a2d7c4e9b13","note":"for brisk 202","city":"Pune"}`
			mMail := makeExactHTTPMock("m-mail-prose", http.MethodPost, "127.0.0.1:8097", "/mail", "application/json", recMail, `{"ok":1}`, t0)
			mm2 := stageNoiseDetectMM(t, "tc-mail-prose", []*models.Mock{mMail}, t0)
			liveReq2 := makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/mail", "application/json", liveMail)
			st2, _, _ := sendRawHTTPWithOpts(t, h2, mm2, models.OutgoingOptions{MockNoiseDetection: true}, liveReq2)
			if st2 != http.StatusOK {
				t.Fatalf("mail uuid+prose learn run expected 200, got %d", st2)
			}
			learned2 := consumedReqBodyNoiseByName(mm2, "m-mail-prose")
			for _, wantKey := range []string{"body.event_id", "body.note"} {
				if _, ok := learned2[wantKey]; !ok {
					t.Fatalf("expected %s learned on mail uuid+prose call, got %v", wantKey, learned2)
				}
			}
			mMailStrict := *mMail
			mMailStrict.Spec.ReqBodyNoise = learned2
			mm2Strict := stageNoiseDetectMM(t, "tc-mail-prose-strict", []*models.Mock{&mMailStrict}, t0)
			if stS2, _, _ := sendRawHTTPWithOpts(t, h2, mm2Strict, models.OutgoingOptions{MockNoiseStrict: true}, liveReq2); stS2 != http.StatusOK {
				t.Fatalf("mail uuid+prose strict run expected 200, got %d", stS2)
			}
		})

		// Measured field whose live value happens to equal another test's
		// recording must still persist ReqBodyNoise when served through the
		// dynamic judge so a later --mock-noise-strict replay serves 200.
		t.Run("learn_then_strict_measured_duration_matches_other_test_recording", func(t *testing.T) {
			h := httpint.New(zap.NewNop())
			mTestA := makeExactHTTPMock("m-log-a", http.MethodPost, "127.0.0.1:8097", "/logs", "application/json",
				`{"route":"/orders","status":200,"duration_ms":3}`, `{"ok":"a"}`, t0)
			mTestB := makeExactHTTPMock("m-log-b", http.MethodPost, "127.0.0.1:8097", "/logs", "application/json",
				`{"route":"/orders","status":200,"duration_ms":5}`, `{"ok":"b"}`, t0.Add(10*time.Second))

			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			seedNoiseDetectOrigin(mm, []*models.Mock{mTestA, mTestB})
			start := t0.Add(-time.Second)
			end := t0.Add(time.Hour)
			mm.SetMocksWithWindow([]*models.Mock{mTestA, mTestB}, nil, start, end)
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "tc-log-a", Start: t0.Add(-time.Second), End: t0.Add(5 * time.Second)},
				{TestCase: "tc-log-b", Start: t0.Add(9 * time.Second), End: t0.Add(15 * time.Second)},
			})
			mm.ServeExactPool(models.PoolKeyNone, nil)
			mm.ServeExactTest("tc-log-a", []*models.Mock{mTestA})

			// Pass 1: Test A sends duration_ms=5 (equal to Test B's recording).
			livePass1 := makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/logs", "application/json",
				`{"route":"/orders","status":200,"duration_ms":5}`)
			st1, body1, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{MockNoiseDetection: true}, livePass1)
			if st1 != http.StatusOK || body1 != `{"ok":"a"}` {
				t.Fatalf("pass 1 expected 200 ok=a, got status=%d body=%q", st1, body1)
			}
			learned := consumedReqBodyNoiseByName(mm, "m-log-a")
			if _, ok := learned["body.duration_ms"]; !ok {
				t.Fatalf("expected body.duration_ms learned when live value matches another test's recording, got %v", learned)
			}

			// Pass 2: --mock-noise-strict with duration_ms=4 must serve 200.
			mStrict := *mTestA
			mStrict.Spec.ReqBodyNoise = learned
			mmStrict := stageNoiseDetectMM(t, "tc-log-a-strict", []*models.Mock{&mStrict}, t0)
			livePass2 := makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/logs", "application/json",
				`{"route":"/orders","status":200,"duration_ms":4}`)
			st2, body2, _ := sendRawHTTPWithOpts(t, h, mmStrict, models.OutgoingOptions{MockNoiseStrict: true}, livePass2)
			if st2 != http.StatusOK || body2 != `{"ok":"a"}` {
				t.Fatalf("strict pass 2 with duration_ms=4 expected 200 ok=a, got status=%d body=%q", st2, body2)
			}
		})

		// Nested JSON-in-string payloads (EventBridge PutEvents Entries[].Detail
		// and SNS Publish form Message) must mark the outer string field so
		// --mock-noise-strict serves 200 on pass 2.
		t.Run("learn_then_strict_nested_json_string_eventbridge_and_sns_form", func(t *testing.T) {
			recTS := t0.Format(time.RFC3339Nano)
			liveTS := time.Now().UTC().Format(time.RFC3339Nano)

			// Case 1: EventBridge PutEvents JSON-in-string.
			h1 := httpint.New(zap.NewNop())
			recDetail := fmt.Sprintf(`{"orderId":"9a4f8a60-fc71-4e31-a910-3a1554e8e744","at":%q}`, recTS)
			liveDetail := fmt.Sprintf(`{"orderId":"d4e7f129-3b65-4a88-9e12-6f0c84b3a715","at":%q}`, liveTS)
			recEB := fmt.Sprintf(`{"Entries":[{"Source":"orders","Detail":%q}]}`, recDetail)
			liveEB := fmt.Sprintf(`{"Entries":[{"Source":"orders","Detail":%q}]}`, liveDetail)
			mEB := makeExactHTTPMock("m-eb-detail", http.MethodPost, "127.0.0.1:8097", "/events", "application/json", recEB, `{"FailedEntryCount":0}`, t0)
			mm1 := stageNoiseDetectMM(t, "tc-eb-detail", []*models.Mock{mEB}, t0)
			liveReq1 := makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/events", "application/json", liveEB)
			st1, _, _ := sendRawHTTPWithOpts(t, h1, mm1, models.OutgoingOptions{MockNoiseDetection: true}, liveReq1)
			if st1 != http.StatusOK {
				t.Fatalf("EventBridge learn pass expected 200, got %d", st1)
			}
			learned1 := consumedReqBodyNoiseByName(mm1, "m-eb-detail")
			if _, ok := learned1["body.Entries[].Detail"]; !ok {
				t.Fatalf("expected body.Entries[].Detail learned on EventBridge PutEvents, got %v", learned1)
			}
			mEBStrict := *mEB
			mEBStrict.Spec.ReqBodyNoise = learned1
			mm1Strict := stageNoiseDetectMM(t, "tc-eb-detail-strict", []*models.Mock{&mEBStrict}, t0)
			if stS1, _, _ := sendRawHTTPWithOpts(t, h1, mm1Strict, models.OutgoingOptions{MockNoiseStrict: true}, liveReq1); stS1 != http.StatusOK {
				t.Fatalf("EventBridge strict pass expected 200, got %d (learned=%v)", stS1, learned1)
			}

			// Case 2: SNS Publish form Message JSON-in-string.
			h2 := httpint.New(zap.NewNop())
			recForm := "Action=Publish&Message=" + url.QueryEscape(recDetail)
			liveForm := "Action=Publish&Message=" + url.QueryEscape(liveDetail)
			mSNS := makeExactHTTPMock("m-sns-msg", http.MethodPost, "127.0.0.1:8097", "/sns", "application/x-www-form-urlencoded", recForm, `<PublishResponse/>`, t0)
			mm2 := stageNoiseDetectMM(t, "tc-sns-msg", []*models.Mock{mSNS}, t0)
			liveReq2 := makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/sns", "application/x-www-form-urlencoded", liveForm)
			st2, _, _ := sendRawHTTPWithOpts(t, h2, mm2, models.OutgoingOptions{MockNoiseDetection: true}, liveReq2)
			if st2 != http.StatusOK {
				t.Fatalf("SNS Publish learn pass expected 200, got %d", st2)
			}
			learned2 := consumedReqBodyNoiseByName(mm2, "m-sns-msg")
			if _, ok := learned2["body.Message"]; !ok {
				t.Fatalf("expected body.Message learned on SNS Publish form, got %v", learned2)
			}
			mSNSStrict := *mSNS
			mSNSStrict.Spec.ReqBodyNoise = learned2
			mm2Strict := stageNoiseDetectMM(t, "tc-sns-msg-strict", []*models.Mock{&mSNSStrict}, t0)
			if stS2, _, _ := sendRawHTTPWithOpts(t, h2, mm2Strict, models.OutgoingOptions{MockNoiseStrict: true}, liveReq2); stS2 != http.StatusOK {
				t.Fatalf("SNS Publish strict pass expected 200, got %d", stS2)
			}
		})

		// Served unclear values (SMS uuid+otp, start-up hostname+pid, report
		// dates, nanoid under id) must persist ReqBodyNoise and serve 200 on a
		// subsequent --mock-noise-strict run.
		t.Run("learn_then_strict_served_unclear_otp_startup_dates_and_nanoid", func(t *testing.T) {
			recDay := time.Now().UTC().AddDate(0, 0, -2)
			recFrom := recDay.AddDate(0, 0, -7).Format("2006-01-02")
			recTo := recDay.Format("2006-01-02")
			liveNow := time.Now().UTC()
			liveFrom := liveNow.AddDate(0, 0, -7).Format("2006-01-02")
			liveTo := liveNow.Format("2006-01-02")

			cases := []struct {
				name     string
				path     string
				recBody  string
				liveBody string
				recAt    time.Time
				startup  bool
				wantKeys []string
			}{
				{
					name:     "sms_uuid_and_otp",
					path:     "/sms",
					recBody:  `{"request_id":"9a4f8a60-fc71-4e31-a910-3a1554e8e744","otp":"483920"}`,
					liveBody: `{"request_id":"d4e7f129-3b65-4a88-9e12-6f0c84b3a715","otp":"917204"}`,
					recAt:    t0,
					wantKeys: []string{"body.request_id", "body.otp"},
				},
				{
					name:     "startup_hostname_and_pid",
					path:     "/register",
					recBody:  `{"hostname":"app-pod-alpha","pid":48213}`,
					liveBody: `{"hostname":"app-pod-bravo","pid":51877}`,
					recAt:    t0,
					startup:  true,
					wantKeys: []string{"body.hostname", "body.pid"},
				},
				{
					name:     "report_dates",
					path:     "/report",
					recBody:  fmt.Sprintf(`{"from":%q,"to":%q}`, recFrom, recTo),
					liveBody: fmt.Sprintf(`{"from":%q,"to":%q}`, liveFrom, liveTo),
					recAt:    recDay,
					wantKeys: []string{"body.from", "body.to"},
				},
				{
					name:     "nanoid_under_id",
					path:     "/items",
					recBody:  `{"id":"V1StGXR8_Z5jdHi6B-myT","kind":"doc"}`,
					liveBody: `{"id":"K9mPqW2x_L7nVbR4c-zYf","kind":"doc"}`,
					recAt:    t0,
					wantKeys: []string{"body.id"},
				},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					h := httpint.New(zap.NewNop())
					m := makeExactHTTPMock("m-"+tc.name, http.MethodPost, "127.0.0.1:8097", tc.path, "application/json", tc.recBody, `{"ok":1}`, tc.recAt)
					var mm *MockManager
					if tc.startup {
						m.TestModeInfo.Lifetime = models.LifetimeSession
						mm = NewMockManager(nil, nil, zap.NewNop())
						t.Cleanup(mm.Close)
						mm.ResetForReplaySession()
						mm.ArmSetFence()
						seedNoiseDetectOrigin(mm, []*models.Mock{m})
						mm.SetMocksWithWindow(nil, []*models.Mock{m}, models.BaseTime, liveNow.Add(time.Hour))
						mm.ServeExactPool(models.PoolKeyNone, nil)
					} else {
						mm = stageNoiseDetectMM(t, "tc-"+tc.name, []*models.Mock{m}, tc.recAt)
					}
					liveReq := makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", tc.path, "application/json", tc.liveBody)
					st1, _, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{MockNoiseDetection: true}, liveReq)
					if st1 != http.StatusOK {
						t.Fatalf("%s learn pass expected 200, got %d", tc.name, st1)
					}
					learned := consumedReqBodyNoiseByName(mm, m.Name)
					for _, k := range tc.wantKeys {
						if _, ok := learned[k]; !ok {
							t.Fatalf("%s expected %s learned, got %v", tc.name, k, learned)
						}
					}
					mStrict := *m
					mStrict.Spec.ReqBodyNoise = learned
					mmStrict := stageNoiseDetectMM(t, "tc-"+tc.name+"-strict", []*models.Mock{&mStrict}, tc.recAt)
					if st2, _, _ := sendRawHTTPWithOpts(t, h, mmStrict, models.OutgoingOptions{MockNoiseStrict: true}, liveReq); st2 != http.StatusOK {
						t.Fatalf("%s strict pass expected 200, got %d", tc.name, st2)
					}
				})
			}
		})

		// Free-text prose must still learn and serve 200 under --mock-noise-strict
		// when Authorization uses SigV4 signature rotation or a rotated same-user JWT.
		t.Run("learn_then_strict_prose_with_sigv4_and_rotated_jwt", func(t *testing.T) {
			cases := []struct {
				name     string
				recAuth  string
				liveAuth string
			}{
				{
					name:     "ses_sigv4",
					recAuth:  "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20261225/us-east-1/ses/aws4_request, SignedHeaders=content-type;host;x-amz-date, Signature=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
					liveAuth: "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20261226/us-east-1/ses/aws4_request, SignedHeaders=content-type;host;x-amz-date, Signature=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
				},
				{
					name:     "mail_rotated_jwt",
					recAuth:  "Bearer eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ1c2VyLTEiLCJleHAiOjE3MDAwMDAwMDF9.sig111111111111111111111111",
					liveAuth: "Bearer eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ1c2VyLTEiLCJleHAiOjE4MDAwMDAwMDJ9.sig222222222222222222222222",
				},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					h := httpint.New(zap.NewNop())
					recBody := `{"text":"order 1234 shipped today to customer"}`
					liveBody := `{"text":"order 1240 shipped today to customer"}`
					m := makeExactHTTPMock("m-"+tc.name, http.MethodPost, "127.0.0.1:8097", "/send", "application/json", recBody, `{"sent":true}`, t0)
					m.Spec.HTTPReq.Header["Authorization"] = tc.recAuth
					mm := stageNoiseDetectMM(t, "tc-"+tc.name, []*models.Mock{m}, t0)

					raw := fmt.Sprintf("POST /send HTTP/1.1\r\nHost: 127.0.0.1:8097\r\nUser-Agent: Go-http-client/1.1\r\nContent-Type: application/json\r\nAuthorization: %s\r\nContent-Length: %d\r\n\r\n%s",
						tc.liveAuth, len(liveBody), liveBody)
					liveReq := []byte(raw)
					st1, _, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{MockNoiseDetection: true}, liveReq)
					if st1 != http.StatusOK {
						t.Fatalf("%s learn pass expected 200, got %d", tc.name, st1)
					}
					learned := consumedReqBodyNoiseByName(mm, m.Name)
					if _, ok := learned["body.text"]; !ok {
						t.Fatalf("%s expected body.text learned, got %v", tc.name, learned)
					}
					mStrict := *m
					mStrict.Spec.ReqBodyNoise = learned
					mmStrict := stageNoiseDetectMM(t, "tc-"+tc.name+"-strict", []*models.Mock{&mStrict}, t0)
					if st2, _, _ := sendRawHTTPWithOpts(t, h, mmStrict, models.OutgoingOptions{MockNoiseStrict: true}, liveReq); st2 != http.StatusOK {
						t.Fatalf("%s strict pass expected 200, got %d", tc.name, st2)
					}
				})
			}
		})

		// Nested JSON-in-string with app-made IDs under blocked key names
		// (userId UUID, idempotencyKey UUID, S3 key with UUID, order_<epoch_ms>)
		// must learn body.Entries[].Detail / body.Message and serve 200 under
		// --mock-noise-strict.
		t.Run("learn_then_strict_nested_json_app_made_under_blocked_keys_and_epoch_id", func(t *testing.T) {
			recTS := t0.Format(time.RFC3339Nano)
			liveTS := time.Now().UTC().Format(time.RFC3339Nano)
			cases := []struct {
				name       string
				recDetail  string
				liveDetail string
			}{
				{
					name:       "eventbridge_userId_uuid",
					recDetail:  fmt.Sprintf(`{"userId":"9a4f8a60-fc71-4e31-a910-3a1554e8e744","occurredAt":%q}`, recTS),
					liveDetail: fmt.Sprintf(`{"userId":"d4e7f129-3b65-4a88-9e12-6f0c84b3a715","occurredAt":%q}`, liveTS),
				},
				{
					name:       "eventbridge_idempotencyKey_uuid",
					recDetail:  fmt.Sprintf(`{"idempotencyKey":"9a4f8a60-fc71-4e31-a910-3a1554e8e744","occurredAt":%q}`, recTS),
					liveDetail: fmt.Sprintf(`{"idempotencyKey":"d4e7f129-3b65-4a88-9e12-6f0c84b3a715","occurredAt":%q}`, liveTS),
				},
				{
					name:       "s3_key_with_uuid",
					recDetail:  `{"bucket":"docs","key":"uploads/9a4f8a60-fc71-4e31-a910-3a1554e8e744.pdf"}`,
					liveDetail: `{"bucket":"docs","key":"uploads/d4e7f129-3b65-4a88-9e12-6f0c84b3a715.pdf"}`,
				},
				{
					name:       "order_epoch_ms",
					recDetail:  fmt.Sprintf(`{"orderId":"order_%d","at":%q}`, t0.UnixMilli(), recTS),
					liveDetail: fmt.Sprintf(`{"orderId":"order_%d","at":%q}`, time.Now().UTC().UnixMilli(), liveTS),
				},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					h := httpint.New(zap.NewNop())
					recEB := fmt.Sprintf(`{"Entries":[{"Source":"users","Detail":%q}]}`, tc.recDetail)
					liveEB := fmt.Sprintf(`{"Entries":[{"Source":"users","Detail":%q}]}`, tc.liveDetail)
					m := makeExactHTTPMock("m-"+tc.name, http.MethodPost, "127.0.0.1:8097", "/events", "application/json", recEB, `{"FailedEntryCount":0}`, t0)
					mm := stageNoiseDetectMM(t, "tc-"+tc.name, []*models.Mock{m}, t0)
					liveReq := makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/events", "application/json", liveEB)
					st1, _, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{MockNoiseDetection: true}, liveReq)
					if st1 != http.StatusOK {
						t.Fatalf("%s learn pass expected 200, got %d", tc.name, st1)
					}
					learned := consumedReqBodyNoiseByName(mm, m.Name)
					if _, ok := learned["body.Entries[].Detail"]; !ok {
						t.Fatalf("%s expected body.Entries[].Detail learned, got %v", tc.name, learned)
					}
					mStrict := *m
					mStrict.Spec.ReqBodyNoise = learned
					mmStrict := stageNoiseDetectMM(t, "tc-"+tc.name+"-strict", []*models.Mock{&mStrict}, t0)
					if st2, _, _ := sendRawHTTPWithOpts(t, h, mmStrict, models.OutgoingOptions{MockNoiseStrict: true}, liveReq); st2 != http.StatusOK {
						t.Fatalf("%s strict pass expected 200, got %d", tc.name, st2)
					}
				})
			}
		})

		// A payout settlement_date that shifts from +1d (Tuesday->Wednesday) to
		// +3d (Friday->Monday) is served by the judge and must still persist
		// noise marks so --mock-noise-strict serves 200 on pass 2.
		t.Run("learn_then_strict_payout_next_business_day_different_weekday", func(t *testing.T) {
			h := httpint.New(zap.NewNop())
			recTue := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC) // Tuesday
			recSettle := recTue.AddDate(0, 0, 1).Format("2006-01-02")
			liveNow := time.Now().UTC()
			liveSettle := liveNow.AddDate(0, 0, 3).Format("2006-01-02")

			recBody := fmt.Sprintf(`{"id":"9a4f8a60-fc71-4e31-a910-3a1554e8e744","settlement_date":%q}`, recSettle)
			liveBody := fmt.Sprintf(`{"id":"d4e7f129-3b65-4a88-9e12-6f0c84b3a715","settlement_date":%q}`, liveSettle)
			m := makeExactHTTPMock("m-payout", http.MethodPost, "127.0.0.1:8097", "/payouts", "application/json", recBody, `{"queued":true}`, recTue)
			mm := stageNoiseDetectMM(t, "tc-payout", []*models.Mock{m}, recTue)
			liveReq := makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/payouts", "application/json", liveBody)
			st1, _, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{MockNoiseDetection: true}, liveReq)
			if st1 != http.StatusOK {
				t.Fatalf("payout learn pass expected 200, got %d", st1)
			}
			learned := consumedReqBodyNoiseByName(mm, m.Name)
			if _, ok := learned["body.id"]; !ok {
				t.Fatalf("expected body.id learned on payout, got %v", learned)
			}
			if _, ok := learned["body.settlement_date"]; !ok {
				t.Fatalf("expected body.settlement_date learned on payout, got %v", learned)
			}
			mStrict := *m
			mStrict.Spec.ReqBodyNoise = learned
			mmStrict := stageNoiseDetectMM(t, "tc-payout-strict", []*models.Mock{&mStrict}, recTue)
			if st2, _, _ := sendRawHTTPWithOpts(t, h, mmStrict, models.OutgoingOptions{MockNoiseStrict: true}, liveReq); st2 != http.StatusOK {
				t.Fatalf("payout strict pass expected 200, got %d", st2)
			}
		})

		// Masked API-key headers (X-Api-Key / api-key) and temporary AWS ASIA
		// SigV4 credential rotation in the same region and service must not be
		// misclassified as another user when persisting body noise marks.
		t.Run("learn_then_strict_masked_api_key_and_temp_asia_sigv4", func(t *testing.T) {
			cases := []struct {
				name       string
				headerName string
				recHeader  string
				liveHeader string
			}{
				{
					name:       "masked_x_api_key",
					headerName: "X-Api-Key",
					recHeader:  "***REDACTED***",
					liveHeader: "dummy-ci-key-987654321",
				},
				{
					name:       "masked_api_key",
					headerName: "api-key",
					recHeader:  "[REDACTED]",
					liveHeader: "xkeysib-dummy-replay-value",
				},
				{
					name:       "temp_asia_sigv4_rotation",
					headerName: "Authorization",
					recHeader:  "AWS4-HMAC-SHA256 Credential=ASIAIOSFODNN7REC1111/20261225/us-east-1/ses/aws4_request, SignedHeaders=content-type;host;x-amz-date, Signature=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
					liveHeader: "AWS4-HMAC-SHA256 Credential=ASIAIOSFODNN7LIVE222/20261226/us-east-1/ses/aws4_request, SignedHeaders=content-type;host;x-amz-date, Signature=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
				},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					h := httpint.New(zap.NewNop())
					recBody := `{"request_id":"9a4f8a60-fc71-4e31-a910-3a1554e8e744","text":"order 1234 shipped today to customer"}`
					liveBody := `{"request_id":"d4e7f129-3b65-4a88-9e12-6f0c84b3a715","text":"order 1240 shipped today to customer"}`
					m := makeExactHTTPMock("m-"+tc.name, http.MethodPost, "127.0.0.1:8097", "/send", "application/json", recBody, `{"sent":true}`, t0)
					m.Spec.HTTPReq.Header[tc.headerName] = tc.recHeader
					mm := stageNoiseDetectMM(t, "tc-"+tc.name, []*models.Mock{m}, t0)

					raw := fmt.Sprintf("POST /send HTTP/1.1\r\nHost: 127.0.0.1:8097\r\nUser-Agent: Go-http-client/1.1\r\nContent-Type: application/json\r\n%s: %s\r\nContent-Length: %d\r\n\r\n%s",
						tc.headerName, tc.liveHeader, len(liveBody), liveBody)
					liveReq := []byte(raw)
					st1, _, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{MockNoiseDetection: true}, liveReq)
					if st1 != http.StatusOK {
						t.Fatalf("%s learn pass expected 200, got %d", tc.name, st1)
					}
					learned := consumedReqBodyNoiseByName(mm, m.Name)
					if _, ok := learned["body.text"]; !ok {
						t.Fatalf("%s expected body.text learned, got %v", tc.name, learned)
					}
					mStrict := *m
					mStrict.Spec.ReqBodyNoise = learned
					mmStrict := stageNoiseDetectMM(t, "tc-"+tc.name+"-strict", []*models.Mock{&mStrict}, t0)
					if st2, _, _ := sendRawHTTPWithOpts(t, h, mmStrict, models.OutgoingOptions{MockNoiseStrict: true}, liveReq); st2 != http.StatusOK {
						t.Fatalf("%s strict pass expected 200, got %d", tc.name, st2)
					}
				})
			}
		})

		// Reordered cart list items paired by content must NEVER mark sku or
		// price as noise; a subsequent --mock-noise-strict run with a changed
		// price must be refused.
		t.Run("reordered_cart_list_never_marks_price_or_sku_as_noise", func(t *testing.T) {
			h := httpint.New(zap.NewNop())
			recBody := `{"items":[{"id":"9a4f8a60-fc71-4e31-a910-3a1554e8e744","sku":"SKU-01","price":10},{"id":"5c1e2a80-7b12-4c91-a210-1b2554e8e799","sku":"SKU-02","price":25}]}`
			liveSwapped := `{"items":[{"id":"d4e7f129-3b65-4a88-9e12-6f0c84b3a715","sku":"SKU-02","price":25},{"id":"8f3a9d11-1c44-4e72-b891-4d9c84b3a722","sku":"SKU-01","price":10}]}`
			m := makeExactHTTPMock("m-cart-swap", http.MethodPost, "127.0.0.1:8097", "/cart", "application/json", recBody, `{"ok":true}`, t0)
			mm := stageNoiseDetectMM(t, "tc-cart-swap", []*models.Mock{m}, t0)

			liveReq := makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/cart", "application/json", liveSwapped)
			st1, _, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{MockNoiseDetection: true}, liveReq)
			if st1 != http.StatusOK {
				t.Fatalf("swapped cart learn pass expected 200, got %d", st1)
			}
			learned := consumedReqBodyNoiseByName(mm, m.Name)
			if _, bad := learned["body.items[].price"]; bad {
				t.Fatalf("swapped cart must NEVER mark body.items[].price as noise, got %v", learned)
			}
			if _, bad := learned["body.items[].sku"]; bad {
				t.Fatalf("swapped cart must NEVER mark body.items[].sku as noise, got %v", learned)
			}
			// Verify strict pass refuses a real price change (10 -> 99).
			mStrict := *m
			mStrict.Spec.ReqBodyNoise = learned
			mmStrict := stageNoiseDetectMM(t, "tc-cart-swap-strict", []*models.Mock{&mStrict}, t0)
			badPriceBody := `{"items":[{"id":"9a4f8a60-fc71-4e31-a910-3a1554e8e744","sku":"SKU-01","price":99},{"id":"5c1e2a80-7b12-4c91-a210-1b2554e8e799","sku":"SKU-02","price":25}]}`
			badPriceReq := makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/cart", "application/json", badPriceBody)
			if st2, _, _ := sendRawHTTPWithOpts(t, h, mmStrict, models.OutgoingOptions{MockNoiseStrict: true}, badPriceReq); st2 == http.StatusOK {
				t.Fatalf("strict pass with changed price 10->99 must refuse, got 200 (learned=%v)", learned)
			}
		})

		// When two recordings differ in the same prose field and the live calls
		// arrive in opposite order (Bob before Alice), word overlap selects
		// Bob's recording for Bob and Alice's for Alice under --mock-noise-detection
		// ON, unclear mixed prose with detection OFF, round-2 marked replay, and
		// --mock-noise-strict ON.
		t.Run("prose_overlap_tiebreak_bob_first_then_alice", func(t *testing.T) {
			for _, tc := range []struct {
				name      string
				recAlice  string
				recBob    string
				liveBob   string
				liveAlice string
				detectOn  bool
			}{
				{
					name:      "five_word_prose_detect_on",
					recAlice:  `{"note":"order for alice shipped today"}`,
					recBob:    `{"note":"order for bob shipped today"}`,
					liveBob:   `{"note":"order for bob shipped now"}`,
					liveAlice: `{"note":"order for alice shipped now"}`,
					detectOn:  true,
				},
				{
					name:      "unclear_mixed_prose_detect_off",
					recAlice:  `{"note":"order for alice shipped ab12cd"}`,
					recBob:    `{"note":"order for bob shipped ab12cd"}`,
					liveBob:   `{"note":"order for bob shipped ef34gh"}`,
					liveAlice: `{"note":"order for alice shipped ef34gh"}`,
					detectOn:  false,
				},
				{
					name:      "three_word_prose_value_learn_detect_on",
					recAlice:  `{"note":"morning greeting alice"}`,
					recBob:    `{"note":"morning greeting bob"}`,
					liveBob:   `{"note":"evening greeting bob"}`,
					liveAlice: `{"note":"evening greeting alice"}`,
					detectOn:  true,
				},
				{
					name:      "innocent_shared_time_word_still_learns",
					recAlice:  `{"note":"order for alice shipped today"}`,
					recBob:    `{"note":"order for bob shipped yesterday"}`,
					liveBob:   `{"note":"order for bob shipped now"}`,
					liveAlice: `{"note":"order for alice shipped yesterday"}`,
					detectOn:  true,
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					h := httpint.New(zap.NewNop())
					mAlice := makeExactHTTPMock("prose-alice", http.MethodPost, "127.0.0.1:8097", "/notify", "application/json",
						tc.recAlice, `{"answer":"n-alice"}`, t0)
					mBob := makeExactHTTPMock("prose-bob", http.MethodPost, "127.0.0.1:8097", "/notify", "application/json",
						tc.recBob, `{"answer":"n-bob"}`, t0.Add(time.Second))
					mm := stageNoiseDetectMM(t, "tc-"+tc.name, []*models.Mock{mAlice, mBob}, t0)

					opts := models.OutgoingOptions{MockNoiseDetection: tc.detectOn}
					st1, b1, _ := sendRawHTTPWithOpts(t, h, mm, opts,
						makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/notify", "application/json", tc.liveBob))
					if st1 != http.StatusOK || b1 != `{"answer":"n-bob"}` {
						t.Fatalf("%s live Bob first: got (%d, %q), want (200, n-bob)", tc.name, st1, b1)
					}
					st2, b2, _ := sendRawHTTPWithOpts(t, h, mm, opts,
						makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/notify", "application/json", tc.liveAlice))
					if st2 != http.StatusOK || b2 != `{"answer":"n-alice"}` {
						t.Fatalf("%s live Alice second: got (%d, %q), want (200, n-alice)", tc.name, st2, b2)
					}
					if tc.detectOn {
						consumedByName := make(map[string]map[string][]string)
						for _, st := range mm.GetConsumedMocks() {
							consumedByName[st.Name] = st.ReqBodyNoise
						}
						bobLearned := consumedByName["prose-bob"]
						aliceLearned := consumedByName["prose-alice"]
						if _, ok := bobLearned["body.note"]; !ok {
							t.Fatalf("%s expected body.note learned on prose-bob, got %v", tc.name, bobLearned)
						}
						if _, ok := aliceLearned["body.note"]; !ok {
							t.Fatalf("%s expected body.note learned on prose-alice, got %v", tc.name, aliceLearned)
						}
						// Round 2 with marks present (both detection OFF and --mock-noise-strict ON)
						// must serve Bob first and Alice second.
						for _, strictMode := range []bool{false, true} {
							mAlice2 := makeExactHTTPMock("prose-alice", http.MethodPost, "127.0.0.1:8097", "/notify", "application/json",
								tc.recAlice, `{"answer":"n-alice"}`, t0)
							mAlice2.Spec.ReqBodyNoise = aliceLearned
							mBob2 := makeExactHTTPMock("prose-bob", http.MethodPost, "127.0.0.1:8097", "/notify", "application/json",
								tc.recBob, `{"answer":"n-bob"}`, t0.Add(time.Second))
							mBob2.Spec.ReqBodyNoise = bobLearned
							mm2 := stageNoiseDetectMM(t, fmt.Sprintf("tc-%s-r2-%v", tc.name, strictMode), []*models.Mock{mAlice2, mBob2}, t0)
							h2 := httpint.New(zap.NewNop())
							r2Opts := models.OutgoingOptions{MockNoiseDetection: false, MockNoiseStrict: strictMode}
							stR1, bR1, _ := sendRawHTTPWithOpts(t, h2, mm2, r2Opts,
								makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/notify", "application/json", tc.liveBob))
							stR2, bR2, _ := sendRawHTTPWithOpts(t, h2, mm2, r2Opts,
								makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/notify", "application/json", tc.liveAlice))
							if stR1 != http.StatusOK || bR1 != `{"answer":"n-bob"}` || stR2 != http.StatusOK || bR2 != `{"answer":"n-alice"}` {
								t.Fatalf("%s round 2 (strict=%v): got (%d,%q) then (%d,%q), want n-bob then n-alice",
									tc.name, strictMode, stR1, bR1, stR2, bR2)
							}
						}
					}
				})
			}
		})

		// Nested JSON-in-string carrying a customer/label field and a drifting
		// slot field must match Bob first and Alice second across JSON and
		// form-urlencoded bodies, both for blocked inner keys ("customer") and
		// non-blocked inner keys ("label"), including on round-2 marked and
		// --mock-noise-strict replays.
		t.Run("json_in_string_overlap_tiebreak_bob_first_then_alice", func(t *testing.T) {
			for _, tc := range []struct {
				name        string
				contentType string
				path        string
				recAlice    string
				recBob      string
				liveBob     string
				liveAlice   string
				wantField   string
			}{
				{
					name:        "blocked_inner_customer_key",
					contentType: "application/json",
					path:        "/pubsub",
					recAlice:    `{"Detail":"{\"customer\":\"alice\",\"slot\":\"morning\"}"}`,
					recBob:      `{"Detail":"{\"customer\":\"bob\",\"slot\":\"morning\"}"}`,
					liveBob:     `{"Detail":"{\"customer\":\"bob\",\"slot\":\"evening\"}"}`,
					liveAlice:   `{"Detail":"{\"customer\":\"alice\",\"slot\":\"evening\"}"}`,
					wantField:   "body.Detail",
				},
				{
					name:        "non_blocked_inner_label_key",
					contentType: "application/json",
					path:        "/pubsub",
					recAlice:    `{"Detail":"{\"label\":\"alice\",\"slot\":\"morning\"}"}`,
					recBob:      `{"Detail":"{\"label\":\"bob\",\"slot\":\"morning\"}"}`,
					liveBob:     `{"Detail":"{\"label\":\"bob\",\"slot\":\"evening\"}"}`,
					liveAlice:   `{"Detail":"{\"label\":\"alice\",\"slot\":\"evening\"}"}`,
					wantField:   "body.Detail",
				},
				{
					name:        "form_urlencoded_blocked_inner_customer_key",
					contentType: "application/x-www-form-urlencoded",
					path:        "/sqs",
					recAlice:    "Action=SendMessage&MessageBody=" + url.QueryEscape(`{"customer":"alice","slot":"morning"}`),
					recBob:      "Action=SendMessage&MessageBody=" + url.QueryEscape(`{"customer":"bob","slot":"morning"}`),
					liveBob:     "Action=SendMessage&MessageBody=" + url.QueryEscape(`{"customer":"bob","slot":"evening"}`),
					liveAlice:   "Action=SendMessage&MessageBody=" + url.QueryEscape(`{"customer":"alice","slot":"evening"}`),
					wantField:   "body.MessageBody",
				},
				{
					name:        "form_urlencoded_non_blocked_inner_label_key",
					contentType: "application/x-www-form-urlencoded",
					path:        "/sqs",
					recAlice:    "Action=SendMessage&MessageBody=" + url.QueryEscape(`{"label":"alice","slot":"morning"}`),
					recBob:      "Action=SendMessage&MessageBody=" + url.QueryEscape(`{"label":"bob","slot":"morning"}`),
					liveBob:     "Action=SendMessage&MessageBody=" + url.QueryEscape(`{"label":"bob","slot":"evening"}`),
					liveAlice:   "Action=SendMessage&MessageBody=" + url.QueryEscape(`{"label":"alice","slot":"evening"}`),
					wantField:   "body.MessageBody",
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					h := httpint.New(zap.NewNop())
					mAlice := makeExactHTTPMock("jsonstr-alice", http.MethodPost, "127.0.0.1:8097", tc.path, tc.contentType,
						tc.recAlice, `{"answer":"n-alice"}`, t0)
					mBob := makeExactHTTPMock("jsonstr-bob", http.MethodPost, "127.0.0.1:8097", tc.path, tc.contentType,
						tc.recBob, `{"answer":"n-bob"}`, t0.Add(time.Second))
					mm := stageNoiseDetectMM(t, "tc-"+tc.name, []*models.Mock{mAlice, mBob}, t0)

					st1, b1, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{MockNoiseDetection: true},
						makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", tc.path, tc.contentType, tc.liveBob))
					if st1 != http.StatusOK || b1 != `{"answer":"n-bob"}` {
						t.Fatalf("%s live Bob first: got (%d, %q), want (200, n-bob)", tc.name, st1, b1)
					}
					st2, b2, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{MockNoiseDetection: true},
						makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", tc.path, tc.contentType, tc.liveAlice))
					if st2 != http.StatusOK || b2 != `{"answer":"n-alice"}` {
						t.Fatalf("%s live Alice second: got (%d, %q), want (200, n-alice)", tc.name, st2, b2)
					}
					consumedByName := make(map[string]map[string][]string)
					for _, st := range mm.GetConsumedMocks() {
						consumedByName[st.Name] = st.ReqBodyNoise
					}
					bobLearned := consumedByName["jsonstr-bob"]
					aliceLearned := consumedByName["jsonstr-alice"]
					if _, ok := bobLearned[tc.wantField]; !ok {
						t.Fatalf("%s expected %s learned on jsonstr-bob, got %v", tc.name, tc.wantField, bobLearned)
					}
					if _, ok := aliceLearned[tc.wantField]; !ok {
						t.Fatalf("%s expected %s learned on jsonstr-alice, got %v", tc.name, tc.wantField, aliceLearned)
					}
					// Round 2 with marks present (both detection OFF and --mock-noise-strict ON)
					// must serve Bob first and Alice second.
					for _, strictMode := range []bool{false, true} {
						mAlice2 := makeExactHTTPMock("jsonstr-alice", http.MethodPost, "127.0.0.1:8097", tc.path, tc.contentType,
							tc.recAlice, `{"answer":"n-alice"}`, t0)
						mAlice2.Spec.ReqBodyNoise = aliceLearned
						mBob2 := makeExactHTTPMock("jsonstr-bob", http.MethodPost, "127.0.0.1:8097", tc.path, tc.contentType,
							tc.recBob, `{"answer":"n-bob"}`, t0.Add(time.Second))
						mBob2.Spec.ReqBodyNoise = bobLearned
						mm2 := stageNoiseDetectMM(t, fmt.Sprintf("tc-%s-r2-%v", tc.name, strictMode), []*models.Mock{mAlice2, mBob2}, t0)
						h2 := httpint.New(zap.NewNop())
						r2Opts := models.OutgoingOptions{MockNoiseDetection: false, MockNoiseStrict: strictMode}
						stR1, bR1, _ := sendRawHTTPWithOpts(t, h2, mm2, r2Opts,
							makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", tc.path, tc.contentType, tc.liveBob))
						stR2, bR2, _ := sendRawHTTPWithOpts(t, h2, mm2, r2Opts,
							makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", tc.path, tc.contentType, tc.liveAlice))
						if stR1 != http.StatusOK || bR1 != `{"answer":"n-bob"}` || stR2 != http.StatusOK || bR2 != `{"answer":"n-alice"}` {
							t.Fatalf("%s round 2 (strict=%v): got (%d,%q) then (%d,%q), want n-bob then n-alice",
								tc.name, strictMode, stR1, bR1, stR2, bR2)
						}
					}
				})
			}
		})

		// One oversized (600 KiB > 512 KiB) recording on a route must skip ONLY
		// itself (emitting one Info notice, never learning on the 600 KiB body),
		// while a small recording on the same route STILL learns and serves 200
		// under --mock-noise-strict.
		t.Run("one_oversized_body_skips_only_itself_small_recordings_still_learn", func(t *testing.T) {
			core, logs := observer.New(zap.InfoLevel)
			h := httpint.New(zap.New(core))
			bigPad := strings.Repeat("p", 600<<10)
			bigRecBody := fmt.Sprintf(`{"status":"PENDING","pad":%q}`, bigPad)
			bigLiveBody := fmt.Sprintf(`{"status":"CANCELLED","pad":%q}`, bigPad)
			smallRecBody := `{"id":"9a4f8a60-fc71-4e31-a910-3a1554e8e744","note":"for quiet river broad ladder"}`
			smallLiveBody := `{"id":"d4e7f129-3b65-4a88-9e12-6f0c84b3a715","note":"for green garden sharp bridge"}`

			mBig := makeExactHTTPMock("rec-big-600k", http.MethodPost, "127.0.0.1:8097", "/mixed-size", "application/json",
				bigRecBody, `{"answer":"big"}`, t0)
			mSmall := makeExactHTTPMock("rec-small", http.MethodPost, "127.0.0.1:8097", "/mixed-size", "application/json",
				smallRecBody, `{"answer":"small"}`, t0.Add(time.Second))
			mm := stageNoiseDetectMM(t, "tc-mixed-size", []*models.Mock{mBig, mSmall}, t0)

			// 1. Small recording on the same route MUST learn cleanly despite 600 KiB sibling.
			smallReq := makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/mixed-size", "application/json", smallLiveBody)
			stSmall, bSmall, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{MockNoiseDetection: true}, smallReq)
			if stSmall != http.StatusOK || bSmall != `{"answer":"small"}` {
				t.Fatalf("small recording alongside 600 KiB sibling: got (%d, %q), want (200, small)", stSmall, bSmall)
			}
			smallLearned := consumedReqBodyNoiseByName(mm, "rec-small")
			if _, ok := smallLearned["body.id"]; !ok {
				t.Fatalf("expected body.id learned on rec-small, got %v", smallLearned)
			}
			if _, ok := smallLearned["body.note"]; !ok {
				t.Fatalf("expected body.note learned on rec-small, got %v", smallLearned)
			}

			// Verify strict pass on learned small recording serves 200.
			mSmallStrict := *mSmall
			mSmallStrict.Spec.ReqBodyNoise = smallLearned
			mmStrict := stageNoiseDetectMM(t, "tc-mixed-size-strict", []*models.Mock{&mSmallStrict}, t0)
			if stStrict, _, _ := sendRawHTTPWithOpts(t, httpint.New(zap.NewNop()), mmStrict, models.OutgoingOptions{MockNoiseStrict: true}, smallReq); stStrict != http.StatusOK {
				t.Fatalf("small recording strict pass expected 200, got %d", stStrict)
			}

			// 2. 600 KiB recording MUST NOT be learned (len(learned) == 0).
			bigReq := makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/mixed-size", "application/json", bigLiveBody)
			stBig, _, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{MockNoiseDetection: true}, bigReq)
			if stBig == http.StatusOK {
				t.Fatalf("600 KiB plain-word drift must not be served/learned, got 200")
			}
			if gotBig := consumedReqBodyNoiseByName(mm, "rec-big-600k"); len(gotBig) != 0 {
				t.Fatalf("600 KiB recording must NEVER learn noise, got %v", gotBig)
			}
			if n := len(logs.FilterMessage("http: skipped oversized or unparseable body during noise learning").All()); n != 1 {
				t.Fatalf("expected 1 skipped-body Info notice, got %d", n)
			}
		})

		// A 600 KiB decoded body (even with an app-made UUID) is NOT learned
		// (len(learned) == 0), while a 100 KiB decoded body IS learned.
		t.Run("decoded_body_over_512kib_not_learned_100kib_learned", func(t *testing.T) {
			pad600 := strings.Repeat("a", 600<<10)
			m600 := makeExactHTTPMock("rec-600k", http.MethodPost, "127.0.0.1:8097", "/size-cap", "application/json",
				fmt.Sprintf(`{"id":"9a4f8a60-fc71-4e31-a910-3a1554e8e744","pad":%q}`, pad600), `{"ok":600}`, t0)
			mm600 := stageNoiseDetectMM(t, "tc-size-600k", []*models.Mock{m600}, t0)
			h600 := httpint.New(zap.NewNop())
			_, _, _ = sendRawHTTPWithOpts(t, h600, mm600, models.OutgoingOptions{MockNoiseDetection: true},
				makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/size-cap", "application/json",
					fmt.Sprintf(`{"id":"d4e7f129-3b65-4a88-9e12-6f0c84b3a715","pad":%q}`, pad600)))
			if got := consumedReqBodyNoiseByName(mm600, "rec-600k"); len(got) != 0 {
				t.Fatalf("600 KiB decoded body must NOT learn ReqBodyNoise, got %v", got)
			}

			pad100 := strings.Repeat("b", 100<<10)
			m100 := makeExactHTTPMock("rec-100k", http.MethodPost, "127.0.0.1:8097", "/size-cap", "application/json",
				fmt.Sprintf(`{"id":"9a4f8a60-fc71-4e31-a910-3a1554e8e744","pad":%q}`, pad100), `{"ok":100}`, t0)
			mm100 := stageNoiseDetectMM(t, "tc-size-100k", []*models.Mock{m100}, t0)
			h100 := httpint.New(zap.NewNop())
			st100, b100, _ := sendRawHTTPWithOpts(t, h100, mm100, models.OutgoingOptions{MockNoiseDetection: true},
				makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/size-cap", "application/json",
					fmt.Sprintf(`{"id":"d4e7f129-3b65-4a88-9e12-6f0c84b3a715","pad":%q}`, pad100)))
			if st100 != http.StatusOK || b100 != `{"ok":100}` {
				t.Fatalf("100 KiB decoded body expected 200, got (%d, %q)", st100, b100)
			}
			if got := consumedReqBodyNoiseByName(mm100, "rec-100k"); len(got) == 0 {
				t.Fatalf("100 KiB decoded body MUST learn ReqBodyNoise, got empty")
			}
		})

		// 5,000 recordings on a single route must NOT hit any silent
		// 4,096-recording cutoff: both hashed/cached sameRouteFieldIndex and
		// giant-cohort open-test strictServeKnown fallback serve and learn
		// drifting calls cleanly.
		t.Run("five_thousand_recordings_learns_without_silent_cutoff", func(t *testing.T) {
			const totalRecs = 5000
			allMocks := make([]*models.Mock, totalRecs)
			for i := 0; i < totalRecs; i++ {
				recBody := fmt.Sprintf(`{"tag":"item-%05d","note":"standard order"}`, i)
				respBody := fmt.Sprintf(`{"idx":%d}`, i)
				allMocks[i] = makeExactHTTPMock(
					fmt.Sprintf("giant-rec-%05d", i),
					http.MethodPost,
					"127.0.0.1:8097",
					"/flags/eval",
					"application/json",
					recBody,
					respBody,
					t0.Add(time.Duration(i)*time.Millisecond),
				)
			}
			// Open test owns the last two recordings while all 5,000 live in
			// the recorded set and giantCohortTestDB exercises the > 4,096
			// exactGiant branch.
			openOwned := []*models.Mock{allMocks[totalRecs-2], allMocks[totalRecs-1]}
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			seedNoiseDetectOrigin(mm, allMocks)
			mm.SetMocksWithWindow(openOwned, nil, t0.Add(-time.Second), t0.Add(time.Hour))
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "tc-prev", Start: t0.Add(-time.Second), End: t0.Add(time.Duration(totalRecs-3) * time.Millisecond)},
				{TestCase: "tc-giant-open", Start: t0.Add(time.Duration(totalRecs-2) * time.Millisecond), End: t0.Add(time.Hour)},
			})
			mm.ServeExactPool(models.PoolKeyNone, nil)
			mm.ServeExactTest("tc-giant-open", openOwned)

			gdb := &giantCohortTestDB{MockManager: mm}
			h := httpint.New(zap.NewNop())

			// Call 1: drifting note on open-test recording #4998 (builds & caches hashed index over all 5,000).
			live1 := fmt.Sprintf(`{"tag":"item-%05d","note":"rush order"}`, totalRecs-2)
			st1, b1, _ := sendRawHTTPWithOpts(t, h, gdb, models.OutgoingOptions{MockNoiseDetection: true},
				makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/flags/eval", "application/json", live1))
			if st1 != http.StatusOK || b1 != fmt.Sprintf(`{"idx":%d}`, totalRecs-2) {
				t.Fatalf("5k call 1 under exactGiant: got (%d, %q), want (200, idx=%d)", st1, b1, totalRecs-2)
			}
			learned1 := consumedReqBodyNoiseByName(mm, allMocks[totalRecs-2].Name)
			if _, ok := learned1["body.note"]; !ok {
				t.Fatalf("5k call 1 expected body.note learned, got %v", learned1)
			}

			// Call 2: drifting note on open-test recording #4999 (reuses cached hashed route index).
			live2 := fmt.Sprintf(`{"tag":"item-%05d","note":"express order"}`, totalRecs-1)
			st2, b2, _ := sendRawHTTPWithOpts(t, h, gdb, models.OutgoingOptions{MockNoiseDetection: true},
				makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/flags/eval", "application/json", live2))
			if st2 != http.StatusOK || b2 != fmt.Sprintf(`{"idx":%d}`, totalRecs-1) {
				t.Fatalf("5k call 2 under exactGiant: got (%d, %q), want (200, idx=%d)", st2, b2, totalRecs-1)
			}
			learned2 := consumedReqBodyNoiseByName(mm, allMocks[totalRecs-1].Name)
			if _, ok := learned2["body.note"]; !ok {
				t.Fatalf("5k call 2 expected body.note learned, got %v", learned2)
			}

			// When a giant route cohort has NO resident open-test mocks left,
			// learning does not fail silently: emit one Info notice.
			coreLim, logsLim := observer.New(zap.InfoLevel)
			hLim := httpint.New(zap.New(coreLim))
			stLim, _, _ := sendRawHTTPWithOpts(t, hLim, gdb, models.OutgoingOptions{MockNoiseDetection: true},
				makeRawHTTPRequest(http.MethodPost, "127.0.0.1:8097", "/flags/eval", "application/json", `{"tag":"item-99999","note":"rush order"}`))
			if stLim == http.StatusOK {
				t.Fatalf("giant cohort with no open mocks remaining must not fabricate 200")
			}
			if n := len(logsLim.FilterMessage("http: giant route cohort learning limited").All()); n != 1 {
				t.Fatalf("expected 1 giant-cohort learning limited Info notice, got %d", n)
			}
		})
	})
}
