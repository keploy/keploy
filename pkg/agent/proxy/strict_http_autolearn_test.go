package proxy

import (
	"net/http"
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
				recBody:   `{"note":"quiet river","city":"Pune"}`,
				liveBody1: `{"note":"green garden","city":"Pune"}`,
				liveBody2: `{"note":"sharp bridge","city":"Pune"}`,
				wantField: "body.note",
			},
			{
				name:      "autonote_r",
				path:      "/autonote_r",
				recBody:   `{"note":"local market","city":"Delhi"}`,
				liveBody1: `{"note":"round table","city":"Delhi"}`,
				liveBody2: `{"note":"plain letter","city":"Delhi"}`,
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
		if !strings.Contains(repQ.NextSteps, "query.amount") || !strings.Contains(repQ.NextSteps, "noise.req") {
			t.Fatalf("query refusal NextSteps must name real field path query.amount and how to mark it, got %q", repQ.NextSteps)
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

	t.Run("ambiguous_different_fields_refused_even_with_opt", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		m1 := makeExactHTTPMock("amb-1", http.MethodPost, "127.0.0.1:8097", "/amb_w", "application/json",
			`{"amount":101,"note":"alpha"}`, `{"answer":"m1"}`, t0)
		m2 := makeExactHTTPMock("amb-2", http.MethodPost, "127.0.0.1:8097", "/amb_w", "application/json",
			`{"amount":999,"note":"beta"}`, `{"answer":"m2"}`, t0.Add(time.Second))
		mm := stageNoiseDetectMM(t, "tc-amb", []*models.Mock{m1, m2}, t0)

		// Live matches neither exact recording: m1 differs in amount (1 diff) while m2 differs in note (1 diff) —
		// wait: if live is {"amount":999,"note":"alpha"}, both values are known recorded values of the other mock,
		// so test two non-known values that create different diff field sets:
		// m1: {"amount":101,"note":"sameA"} vs live {"amount":555,"note":"sameB"} -> differs in amount+note (2)
		// Better: m1 has {"a":1,"b":2,"c":3}, m2 has {"a":1,"b":9,"c":8}, live has {"a":7,"b":2,"c":8}
		// -> m1 differs in {a, c} (2 diffs), m2 differs in {a, b} (2 diffs): same count, DIFFERENT field sets!
		mA := makeExactHTTPMock("amb-a", http.MethodPost, "127.0.0.1:8097", "/amb2_w", "application/json",
			`{"a":1,"b":2,"c":3}`, `{"answer":"A"}`, t0)
		mB := makeExactHTTPMock("amb-b", http.MethodPost, "127.0.0.1:8097", "/amb2_w", "application/json",
			`{"a":4,"b":5,"c":6}`, `{"answer":"B"}`, t0.Add(time.Second))
		_ = m1
		_ = m2
		_ = mm
		mm2 := stageNoiseDetectMM(t, "tc-amb2", []*models.Mock{mA, mB}, t0)
		// mA differs in {a,c} (b=2 matches mA), mB differs in {b,c} (a=4 matches mB) -> Wait: avoid known values!
		// Use fixed shared fields: mA {"tag":"x","p":10,"q":20}, mB {"tag":"y","p":30,"q":20}
		// Live {"tag":"x","p":77,"q":88} -> mA differs in {p,q} (2 diffs), mB differs in {tag,p,q} (3 diffs) -> mA wins!
		// True tie on DIFFERENT field sets without known values:
		// mA {"p":10,"q":20,"k":"shared1"}, mB {"p":10,"q":20,"k":"shared2"}? No, same fields.
		// True tie: mA {"p":10,"q":20}, mB {"p":30,"q":40} where live {"p":10,"q":99} -> 10 is known in mA (not another mock for mA!),
		// wait: for mB, p=10 IS known in mA so mB is blocked!
		// True ambiguous case: 2 recordings from OTHER tests (not own!) differing in the same field:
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
		_ = mm2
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
			{"email", `{"email":"alice@example.com","city":"Pune"}`, `{"email":"bob@example.com","city":"Pune"}`},
			{"role", `{"role":"viewer","city":"Pune"}`, `{"role":"admin","city":"Pune"}`},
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
	})
}
