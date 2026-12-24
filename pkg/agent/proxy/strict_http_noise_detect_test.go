package proxy

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"reflect"
	"sort"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	yamlPkg "go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"gopkg.in/yaml.v3"
)

func sendRawHTTPWithOpts(t *testing.T, h integrations.Integrations, mm integrations.MockMemDb, opts models.OutgoingOptions, raw []byte) (int, string, *models.MockMismatchReport) {
	t.Helper()
	app, agent := net.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var (
		mu     sync.Mutex
		report *models.MockMismatchReport
	)
	ctx = models.WithMockMismatchReporter(ctx, func(err error) {
		var mr interface {
			MismatchReport() *models.MockMismatchReport
		}
		if errors.As(err, &mr) && mr != nil && mr.MismatchReport() != nil {
			mu.Lock()
			report = mr.MismatchReport()
			mu.Unlock()
		}
	})
	done := make(chan error, 1)
	go func() {
		done <- h.MockOutgoing(ctx, agent, &models.ConditionalDstCfg{}, mm, opts)
		_ = agent.Close()
	}()
	go func() {
		_, _ = app.Write(raw)
	}()
	resp, err := http.ReadResponse(bufio.NewReader(app), nil)
	if err != nil {
		_ = app.Close()
		t.Fatalf("read response: %v (mockOutgoing: %v)", err, <-done)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	_ = app.Close()
	<-done
	mu.Lock()
	rep := report
	mu.Unlock()
	return resp.StatusCode, string(b), rep
}

func consumedReqBodyNoiseByName(mm *MockManager, name string) map[string][]string {
	for _, st := range mm.GetConsumedMocks() {
		if st.Name == name {
			return st.ReqBodyNoise
		}
	}
	return nil
}

func consumedStateByName(mm *MockManager, name string) (models.MockState, bool) {
	for _, st := range mm.GetConsumedMocks() {
		if st.Name == name {
			return st, true
		}
	}
	return models.MockState{}, false
}

func sortedKeys(m map[string][]string) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func makeTestJWT(hdrJSON, payJSON, sig string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(hdrJSON)) + "." +
		base64.RawURLEncoding.EncodeToString([]byte(payJSON)) + "." +
		base64.RawURLEncoding.EncodeToString([]byte(sig))
}

func TestStrictHTTP_MockNoiseDetection_DynamicLearnedPersistedAndReplayedOff(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	t.Run("json_dynamic_fields_learned_persisted_to_yaml_and_replayed_off", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		h := httpint.New(zap.New(core))

		jwtRec := makeTestJWT(`{"alg":"HS256","typ":"JWT"}`, `{"sub":"user-42","tenant":"acme","iat":1766570400,"exp":1766574000,"jti":"550e8400-e29b-41d4-a716-446655440000"}`, "rec-signature-bytes-01")
		jwtLive1 := makeTestJWT(`{"alg":"HS256","typ":"JWT"}`, `{"sub":"user-42","tenant":"acme","iat":1766575800,"exp":1766579400,"jti":"7c9e6679-7425-40de-944b-e07fc1f90ae7"}`, "live1-signature-bytes-02")
		jwtLive2 := makeTestJWT(`{"alg":"HS256","typ":"JWT"}`, `{"sub":"user-42","tenant":"acme","iat":1766577600,"exp":1766581200,"jti":"f47ac10b-58cc-4372-a567-0e02b2c3d479"}`, "live2-signature-bytes-03")
		jwtLive3 := makeTestJWT(`{"alg":"HS256","typ":"JWT"}`, `{"sub":"user-42","tenant":"acme","iat":1766650500,"exp":1766654100,"jti":"123e4567-e89b-12d3-a456-426614174000"}`, "live3-signature-bytes-04")

		recBody := fmt.Sprintf(`{"customer_id":"cust-1","quantity":2,"ts":"2026-12-24T10:00:00Z","created_ms":1766570400123,"request_id":"550e8400-e29b-41d4-a716-446655440000","trace_id":"req-6ba7b810-9dad-11d1-80b4-00c04fd430c8","ulid":"01JFX9K2M4P6Q8R0S2T4V6W8Y0","nonce":"9f8a7c6b5e4d3c2b1a0f9e8d7c6b5a4f","session_token":"a8fK2mP9qR4xZ7wN3vB6cT1y","assertion":"%s","events":[{"kind":"click","event_id":"11111111-2222-3333-4444-555555555555"}]}`, jwtRec)
		live1 := fmt.Sprintf(`{"customer_id":"cust-1","quantity":2,"ts":"2026-12-24T11:30:45Z","created_ms":1766575845999,"request_id":"7c9e6679-7425-40de-944b-e07fc1f90ae7","trace_id":"req-9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d","ulid":"01JG02A4C6E8G0H2J4K6M8N0P2","nonce":"1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d","session_token":"Z9xY8wV7uT6sR5qP4oN3mL2k","assertion":"%s","events":[{"kind":"click","event_id":"aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"}]}`, jwtLive1)
		live2 := fmt.Sprintf(`{"customer_id":"cust-1","quantity":2,"ts":"2026-12-24T12:00:00Z","created_ms":1766577600555,"request_id":"f47ac10b-58cc-4372-a567-0e02b2c3d479","trace_id":"req-f47ac10b-58cc-4372-a567-0e02b2c3d479","ulid":"01JG15B7D9F1H3J5K7M9N1P3Q5","nonce":"deadbeef0123456789abcdef01234567","session_token":"M4nB5vC6xZ7lK8jH9gF0dS1a","assertion":"%s","events":[{"kind":"click","event_id":"99999999-8888-7777-6666-555555555555"}]}`, jwtLive2)

		// Stage with other mocks present in the pool (filled store) and a second
		// call learning a different field set in the same test set to verify
		// at most 1 Info notice per set.
		m1 := makeExactHTTPMock("mock-0", http.MethodPost, "orders.local", "/v1/orders", "application/json", recBody, `{"ok":1}`, t0)
		m2 := makeExactHTTPMock("mock-1", http.MethodPost, "orders.local", "/v1/orders", "application/json", recBody, `{"ok":2}`, t0.Add(time.Second))
		mOther := makeExactHTTPMock("mock-2", http.MethodPost, "orders.local", "/v1/audit", "application/json",
			`{"action":"submit","nonce":"f1e2d3c4b5a69788796a5b4c3d2e1f0a"}`, `{"ok":3}`, t0.Add(2*time.Second))
		mm := stageExactTestMM(t, "test-dyn-persist", []*models.Mock{m1, m2, mOther}, t0)

		optsOn := models.OutgoingOptions{MockNoiseDetection: true}
		st1, b1, _ := sendRawHTTPWithOpts(t, h, mm, optsOn, makeRawHTTPRequest(http.MethodPost, "orders.local", "/v1/orders", "application/json", live1))
		if st1 != http.StatusOK || b1 != `{"ok":1}` {
			t.Fatalf("pass 1 with --mock-noise-detection ON: status=%d body=%q", st1, b1)
		}
		st2, b2, _ := sendRawHTTPWithOpts(t, h, mm, optsOn, makeRawHTTPRequest(http.MethodPost, "orders.local", "/v1/orders", "application/json", live2))
		if st2 != http.StatusOK || b2 != `{"ok":2}` {
			t.Fatalf("second call in same set with --mock-noise-detection ON: status=%d body=%q", st2, b2)
		}
		// Third call in the same set learning a DIFFERENT field subset must still
		// not emit a second Info notice for the same set.
		st3, b3, _ := sendRawHTTPWithOpts(t, h, mm, optsOn, makeRawHTTPRequest(http.MethodPost, "orders.local", "/v1/audit", "application/json",
			`{"action":"submit","nonce":"9f8a7c6b5e4d3c2b1a0f9e8d7c6b5a4f"}`))
		if st3 != http.StatusOK || b3 != `{"ok":3}` {
			t.Fatalf("third call in same set learning different field: status=%d body=%q", st3, b3)
		}

		wantFields := []string{
			"body.assertion",
			"body.created_ms",
			"body.events[].event_id",
			"body.nonce",
			"body.request_id",
			"body.session_token",
			"body.trace_id",
			"body.ts",
			"body.ulid",
		}
		consumedStates := mm.GetConsumedMocks()
		var learned map[string][]string
		states := make(map[string]models.MockState)
		for _, st := range consumedStates {
			if st.Name == "mock-0" {
				learned = st.ReqBodyNoise
				states[st.Name] = st
			}
		}
		if got := sortedKeys(learned); !reflect.DeepEqual(got, wantFields) {
			t.Fatalf("ReqBodyNoise learned on mock-0 = %v, want %v", got, wantFields)
		}

		notices := logs.FilterMessage("http: learned dynamic request-body noise under --mock-noise-detection").All()
		if len(notices) != 1 {
			t.Fatalf("expected exactly 1 Info notice per set across distinct learned field subsets, got %d", len(notices))
		}
		if gotFields, ok := notices[0].ContextMap()["fields"].([]interface{}); !ok || len(gotFields) != len(wantFields) {
			t.Fatalf("notice must name learned fields without values, got context=%v", notices[0].ContextMap())
		}

		// Real on-disk YAML persistence round-trip via mockdb.PersistMockNoise ->
		// mocks.yaml -> yaml.NewMockReaderF -> mockdb.DecodeMocks -> Replay #2
		// with --mock-noise-detection OFF.
		dir := t.TempDir()
		ys := mockdb.New(zap.NewNop(), dir, "")
		const setID = "test-set-0"
		origForDisk := makeExactHTTPMock("mock-0", http.MethodPost, "orders.local", "/v1/orders", "application/json", recBody, `{"ok":1}`, t0)
		if err := ys.InsertMock(context.Background(), origForDisk, setID); err != nil {
			t.Fatalf("InsertMock: %v", err)
		}
		if err := ys.Close(); err != nil {
			t.Fatalf("Close yaml store: %v", err)
		}
		if err := ys.PersistMockNoise(context.Background(), setID, states); err != nil {
			t.Fatalf("PersistMockNoise: %v", err)
		}
		reader, err := yamlPkg.NewMockReaderF(context.Background(), zap.NewNop(), filepath.Join(dir, setID), "mocks", yamlPkg.FormatYAML)
		if err != nil {
			t.Fatalf("NewMockReaderF: %v", err)
		}
		defer func() { _ = reader.Close() }()
		var docs []*yamlPkg.NetworkTrafficDoc
		for {
			doc, derr := reader.ReadNextDoc()
			if derr != nil {
				break
			}
			docs = append(docs, doc)
		}
		decoded, err := mockdb.DecodeMocks(docs, zap.NewNop())
		if err != nil || len(decoded) != 1 {
			t.Fatalf("DecodeMocks after PersistMockNoise: len=%d err=%v", len(decoded), err)
		}
		replayed1 := decoded[0]
		if got := sortedKeys(replayed1.Spec.ReqBodyNoise); !reflect.DeepEqual(got, wantFields) {
			t.Fatalf("DecodeMocks after PersistMockNoise: ReqBodyNoise = %v, want %v (disk mock name=%q)", got, wantFields, replayed1.Name)
		}
		replayed1.TestModeInfo.Lifetime, replayed1.TestModeInfo.LifetimeDerived = models.LifetimePerTest, true
		replayed2 := replayed1.DeepCopy()
		replayed2.Name = "mock-0-neg"
		replayed2.Spec.ReqTimestampMock = t0.Add(time.Second)

		logs.TakeAll()
		mmReplay := stageExactTestMM(t, "test-replay-off", []*models.Mock{replayed1, replayed2}, t0)

		optsOff := models.OutgoingOptions{MockNoiseDetection: false}
		live3 := fmt.Sprintf(`{"customer_id":"cust-1","quantity":2,"ts":"2026-12-25T08:15:00Z","created_ms":1766650500000,"request_id":"123e4567-e89b-12d3-a456-426614174000","trace_id":"req-123e4567-e89b-12d3-a456-426614174000","ulid":"01JG20C9E1G3H5J7K9M1N3P5Q7","nonce":"cafebabe0123456789abcdef01234567","session_token":"Q1wE2rT3yU4iO5pA6sD7fG8h","assertion":"%s","events":[{"kind":"click","event_id":"123e4567-e89b-12d3-a456-426614174999"}]}`, jwtLive3)
		stR, bR, repR := sendRawHTTPWithOpts(t, h, mmReplay, optsOff, makeRawHTTPRequest(http.MethodPost, "orders.local", "/v1/orders", "application/json", live3))
		if stR != http.StatusOK || bR != `{"ok":1}` {
			t.Fatalf("replay #2 from persisted mocks.yaml with --mock-noise-detection OFF failed: status=%d body=%q report=%+v", stR, bR, repR)
		}
		if n := len(logs.FilterMessage("http: learned dynamic request-body noise under --mock-noise-detection").All()); n != 0 {
			t.Fatalf("replay #2 must emit 0 learning notices, got %d", n)
		}

		// Negative check: field NOT learned (quantity: 2 -> 3) is still refused.
		badBusiness := fmt.Sprintf(`{"customer_id":"cust-1","quantity":3,"ts":"2026-12-25T08:15:00Z","created_ms":1766650500000,"request_id":"123e4567-e89b-12d3-a456-426614174000","trace_id":"req-123e4567-e89b-12d3-a456-426614174000","ulid":"01JG20C9E1G3H5J7K9M1N3P5Q7","nonce":"cafebabe0123456789abcdef01234567","session_token":"Q1wE2rT3yU4iO5pA6sD7fG8h","assertion":"%s","events":[{"kind":"click","event_id":"123e4567-e89b-12d3-a456-426614174999"}]}`, jwtLive3)
		if stBad, _, _ := sendRawHTTPWithOpts(t, h, mmReplay, optsOff, makeRawHTTPRequest(http.MethodPost, "orders.local", "/v1/orders", "application/json", badBusiness)); stBad == http.StatusOK {
			t.Fatalf("replay #2 with changed unlearned field (quantity 2 -> 3) must be refused, got 200")
		}
	})

	t.Run("root_json_array_and_form_urlencoded_dynamic_learned", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		optsOn := models.OutgoingOptions{MockNoiseDetection: true}

		mArr := makeExactHTTPMock("arr-1", http.MethodPost, "batch.local", "/v1/events", "application/json",
			`[{"kind":"login","ts":"2026-12-24T10:00:00Z"}]`, `{"batch":1}`, t0)
		mmArr := stageExactTestMM(t, "test-root-arr", []*models.Mock{mArr}, t0)
		stA, bA, _ := sendRawHTTPWithOpts(t, h, mmArr, optsOn, makeRawHTTPRequest(http.MethodPost, "batch.local", "/v1/events", "application/json",
			`[{"kind":"login","ts":"2026-12-24T14:00:00Z"}]`))
		if stA != http.StatusOK || bA != `{"batch":1}` {
			t.Fatalf("root JSON array dynamic ts must be served: status=%d body=%q", stA, bA)
		}
		if got := sortedKeys(consumedReqBodyNoiseByName(mmArr, "arr-1")); !reflect.DeepEqual(got, []string{"body.[].ts"}) {
			t.Fatalf("root array ReqBodyNoise = %v, want [body.[].ts]", got)
		}

		mForm := makeExactHTTPMock("form-1", http.MethodPost, "auth.local", "/token", "application/x-www-form-urlencoded", "client_id=svc-a&nonce=9f8a7c6b5e4d3c2b1a0f9e8d7c6b5a4f", `{"ok":true}`, t0)
		mmForm := stageExactTestMM(t, "test-form", []*models.Mock{mForm}, t0)
		if st, _, _ := sendRawHTTPWithOpts(t, h, mmForm, optsOn, makeRawHTTPRequest(http.MethodPost, "auth.local", "/token", "application/x-www-form-urlencoded", "client_id=svc-b&nonce=1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d")); st == http.StatusOK {
			t.Fatalf("form request with changed client_id must be refused, got 200")
		}
		if len(mmForm.GetConsumedMocks()) != 0 {
			t.Fatalf("refused form request must not consume or learn, got %d consumed", len(mmForm.GetConsumedMocks()))
		}
		st, b, _ := sendRawHTTPWithOpts(t, h, mmForm, optsOn, makeRawHTTPRequest(http.MethodPost, "auth.local", "/token", "application/x-www-form-urlencoded", "client_id=svc-a&nonce=1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d"))
		if st != http.StatusOK || b != `{"ok":true}` {
			t.Fatalf("form request with rotated random nonce must be served: status=%d body=%q", st, b)
		}
		if got := sortedKeys(consumedReqBodyNoiseByName(mmForm, "form-1")); !reflect.DeepEqual(got, []string{"body.nonce"}) {
			t.Fatalf("form ReqBodyNoise = %v, want [body.nonce]", got)
		}
	})
}

func TestStrictHTTP_MockNoiseDetection_BusinessValuesRefusedNeverLearned(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	jwtUserA := makeTestJWT(`{"alg":"HS256","typ":"JWT"}`, `{"sub":"alice","role":"viewer","tenant":"acme","iat":1766570400}`, "0123456789abcdef0123456789abcdef")
	jwtUserB := makeTestJWT(`{"alg":"HS256","typ":"JWT"}`, `{"sub":"bob","role":"admin","tenant":"globex","iat":1766575801}`, "fedcba9876543210fedcba9876543210")

	cases := []struct {
		name string
		rec  string
		live string
	}{
		{
			name: "quantity_2_to_3",
			rec:  `{"customer_id":"cust-1","quantity":2}`,
			live: `{"customer_id":"cust-1","quantity":3}`,
		},
		{
			name: "customer_id_cust1_to_cust2",
			rec:  `{"customer_id":"cust-1","quantity":2}`,
			live: `{"customer_id":"cust-2","quantity":2}`,
		},
		{
			name: "sequential_snake_case_identifier",
			rec:  `{"account_ref":"customer_account_001","quantity":2}`,
			live: `{"account_ref":"customer_account_002","quantity":2}`,
		},
		{
			name: "long_sequential_prefix_id",
			rec:  `{"order_code":"ORD-A8fK2mP9qR4xZ7wN3vB6_001"}`,
			live: `{"order_code":"ORD-A8fK2mP9qR4xZ7wN3vB6_002"}`,
		},
		{
			name: "camel_case_customer_id_with_digits",
			rec:  `{"ref":"CustomerId9988776655"}`,
			live: `{"ref":"CustomerId1122334455"}`,
		},
		{
			name: "company_invoice_reference",
			rec:  `{"ref":"AcmeCorp_Invoice_2026_01"}`,
			live: `{"ref":"GlobexInc_Receipt_2025_09"}`,
		},
		{
			name: "person_account_reference",
			rec:  `{"ref":"JohnDoe_Account_48291"}`,
			live: `{"ref":"JaneSmith_Profile_93745"}`,
		},
		{
			name: "prefix_plus_long_digits",
			rec:  `{"ref":"AbcDef12345678901234"}`,
			live: `{"ref":"XyzUvw98765432109876"}`,
		},
		{
			name: "bare_calendar_business_date",
			rec:  `{"check_in":"2026-03-10"}`,
			live: `{"check_in":"2026-03-15"}`,
		},
		{
			name: "ten_digit_sequential_account_id",
			rec:  `{"account_id":1000000001}`,
			live: `{"account_id":1000000002}`,
		},
		{
			name: "ten_digit_phone_number_string",
			rec:  `{"phone":"2125550100"}`,
			live: `{"phone":"3105550199"}`,
		},
		{
			name: "epoch_prefix_with_non_digit_suffix",
			rec:  `{"key":"1766570400.order-alice"}`,
			live: `{"key":"1766570400.order-bob"}`,
		},
		{
			name: "mixed_case_26_char_non_ulid_id",
			rec:  `{"dept":"DepartmentManagerKey000001"}`,
			live: `{"dept":"DepartmentManagerKey000002"}`,
		},
		{
			name: "jwt_with_changed_subject_claim",
			rec:  fmt.Sprintf(`{"assertion":"%s"}`, jwtUserA),
			live: fmt.Sprintf(`{"assertion":"%s"}`, jwtUserB),
		},
		{
			name: "word_separated_business_code",
			rec:  `{"ref":"Ord_Item_2026_01_East_Tier_1"}`,
			live: `{"ref":"Inv_Prod_2025_09_West_Plan_2"}`,
		},
		{
			name: "cloud_region_env_identifier",
			rec:  `{"node":"us-east-1-Prod-Web-01-A"}`,
			live: `{"node":"eu-west-2-Stag-Api-02-B"}`,
		},
		{
			name: "pascal_case_business_code",
			rec:  `{"plan":"AcmeCorp2026Q1PlanB2"}`,
			live: `{"plan":"BetaLabs2025Q3TierGold"}`,
		},
		{
			name: "all_caps_asset_serial",
			rec:  `{"serial":"PROD2026US19CA82TX45NY73"}`,
			live: `{"serial":"TEST2025EU37UK61DE94FR58"}`,
		},
		{
			name: "changed_business_prefix_before_same_uuid",
			rec:  `{"key":"custA_550e8400-e29b-41d4-a716-446655440000"}`,
			live: `{"key":"custB_550e8400-e29b-41d4-a716-446655440000"}`,
		},
		{
			name: "changed_role_prefix_before_rotated_uuid",
			rec:  `{"key":"user-550e8400-e29b-41d4-a716-446655440000"}`,
			live: `{"key":"admin-7c9e6679-7425-40de-944b-e07fc1f90ae7"}`,
		},
		{
			name: "changed_role_prefix_before_rotated_hex_token",
			rec:  `{"tok":"user_9f8a7c6b5e4d3c2b1a0f9e8d7c6b5a4f"}`,
			live: `{"tok":"admin_1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d"}`,
		},
		{
			name: "price_change",
			rec:  `{"sku":"widget-1","price":19.99}`,
			live: `{"sku":"widget-1","price":29.99}`,
		},
		{
			name: "status_enum_change",
			rec:  `{"order_id":"ord-9","status":"pending"}`,
			live: `{"order_id":"ord-9","status":"cancelled"}`,
		},
		{
			name: "boolean_flip",
			rec:  `{"customer_id":"cust-1","active":true}`,
			live: `{"customer_id":"cust-1","active":false}`,
		},
		{
			name: "email_change",
			rec:  `{"email":"alice@example.com"}`,
			live: `{"email":"bob@example.com"}`,
		},
		{
			name: "type_change_string_to_number",
			rec:  `{"ts":"2026-12-24T10:00:00Z"}`,
			live: `{"ts":1766570400}`,
		},
		{
			name: "added_field",
			rec:  `{"ts":"2026-12-24T10:00:00Z"}`,
			live: `{"ts":"2026-12-24T10:05:00Z","extra":"x"}`,
		},
		{
			name: "jwt_with_changed_64bit_snowflake_claim",
			rec: fmt.Sprintf(`{"assertion":%q}`, makeTestJWT(
				`{"alg":"HS256","typ":"JWT"}`,
				`{"sub":"u-1","account_id":9007199254740993,"iat":1766570400,"exp":1766574000}`,
				"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")),
			live: fmt.Sprintf(`{"assertion":%q}`, makeTestJWT(
				`{"alg":"HS256","typ":"JWT"}`,
				`{"sub":"u-1","account_id":9007199254740992,"iat":1766570500,"exp":1766574100}`,
				"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")),
		},
	}

	optsOn := models.OutgoingOptions{MockNoiseDetection: true}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			core, logs := observer.New(zap.InfoLevel)
			h := httpint.New(zap.New(core))
			m := makeExactHTTPMock("biz-"+tc.name, http.MethodPost, "orders.local", "/v1/orders", "application/json", tc.rec, `{"ok":true}`, t0)
			mm := stageExactTestMM(t, "test-biz-"+tc.name, []*models.Mock{m}, t0)

			st, _, _ := sendRawHTTPWithOpts(t, h, mm, optsOn, makeRawHTTPRequest(http.MethodPost, "orders.local", "/v1/orders", "application/json", tc.live))
			if st == http.StatusOK {
				t.Fatalf("business value change (%s) must be refused under --mock-noise-detection ON, got 200", tc.name)
			}
			if consumed := mm.GetConsumedMocks(); len(consumed) != 0 {
				t.Fatalf("refused call (%s) must never consume or persist ReqBodyNoise, got %+v", tc.name, consumed)
			}
			if len(m.Spec.ReqBodyNoise) != 0 {
				t.Fatalf("refused call (%s) mutated recorded mock ReqBodyNoise: %v", tc.name, m.Spec.ReqBodyNoise)
			}
			if n := len(logs.FilterMessage("http: learned dynamic request-body noise under --mock-noise-detection").All()); n != 0 {
				t.Fatalf("refused call (%s) must emit 0 learning notices, got %d", tc.name, n)
			}
		})
	}
}

func TestStrictHTTP_MockNoiseDetection_LookAlikeAndMixedNoisyBusiness(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	t.Run("look_alike_recordings_serves_right_one_learns_only_random", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		mA := makeExactHTTPMock("order-a", http.MethodPost, "orders.local", "/v1/orders", "application/json",
			`{"customer_id":"cust-1","quantity":2,"request_id":"550e8400-e29b-41d4-a716-446655440000","ts":"2026-12-24T10:00:00Z"}`,
			`{"order":"A"}`, t0)
		mB := makeExactHTTPMock("order-b", http.MethodPost, "orders.local", "/v1/orders", "application/json",
			`{"customer_id":"cust-2","quantity":3,"request_id":"6ba7b810-9dad-11d1-80b4-00c04fd430c8","ts":"2026-12-24T10:00:05Z"}`,
			`{"order":"B"}`, t0.Add(time.Second))
		mm := stageExactTestMM(t, "test-lookalike", []*models.Mock{mA, mB}, t0)

		liveForB := `{"customer_id":"cust-2","quantity":3,"request_id":"7c9e6679-7425-40de-944b-e07fc1f90ae7","ts":"2026-12-24T11:00:00Z"}`
		st, b, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{MockNoiseDetection: true},
			makeRawHTTPRequest(http.MethodPost, "orders.local", "/v1/orders", "application/json", liveForB))
		if st != http.StatusOK || b != `{"order":"B"}` {
			t.Fatalf("expected look-alike order-b to be served, got status=%d body=%q", st, b)
		}
		wantLearned := []string{"body.request_id", "body.ts"}
		if got := sortedKeys(consumedReqBodyNoiseByName(mm, "order-b")); !reflect.DeepEqual(got, wantLearned) {
			t.Fatalf("only random fields may be learned on order-b: got %v, want %v", got, wantLearned)
		}
		if consumedReqBodyNoiseByName(mm, "order-a") != nil {
			t.Fatalf("order-a must remain untouched")
		}
	})

	t.Run("noisy_field_plus_business_value_refused_nothing_learned", func(t *testing.T) {
		rec := `{"customer_id":"cust-1","quantity":2,"ts":"2026-12-24T10:00:00Z","nonce":"9f8a7c6b5e4d3c2b1a0f9e8d7c6b5a4f"}`
		for _, tc := range []struct {
			name string
			live string
		}{
			{
				name: "dynamic_ts_and_nonce_plus_quantity_2_to_3",
				live: `{"customer_id":"cust-1","quantity":3,"ts":"2026-12-24T12:00:00Z","nonce":"1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d"}`,
			},
			{
				name: "dynamic_ts_and_nonce_plus_customer_id_change",
				live: `{"customer_id":"cust-2","quantity":2,"ts":"2026-12-24T12:00:00Z","nonce":"1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d"}`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				core, logs := observer.New(zap.InfoLevel)
				h := httpint.New(zap.New(core))
				m := makeExactHTTPMock("mixed-"+tc.name, http.MethodPost, "orders.local", "/v1/orders", "application/json", rec, `{"ok":true}`, t0)
				mm := stageExactTestMM(t, "test-mixed-"+tc.name, []*models.Mock{m}, t0)

				st, _, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{MockNoiseDetection: true},
					makeRawHTTPRequest(http.MethodPost, "orders.local", "/v1/orders", "application/json", tc.live))
				if st == http.StatusOK {
					t.Fatalf("call with noisy field AND new business value (%s) must be refused, got 200", tc.name)
				}
				if consumed := mm.GetConsumedMocks(); len(consumed) != 0 {
					t.Fatalf("nothing may be consumed or learned (%s), got %+v", tc.name, consumed)
				}
				if len(m.Spec.ReqBodyNoise) != 0 {
					t.Fatalf("nothing may be written to ReqBodyNoise (%s), got %v", tc.name, m.Spec.ReqBodyNoise)
				}
				if n := len(logs.FilterMessage("http: learned dynamic request-body noise under --mock-noise-detection").All()); n != 0 {
					t.Fatalf("refused mixed call (%s) must emit 0 learning notices, got %d", tc.name, n)
				}
			})
		}
	})
}

func TestStrictHTTP_MockNoiseDetection_OffAndUserNoiseAndExcusedAbsentHeader(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	t.Run("off_refuses_new_change_honors_prior_learned", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		rec := `{"customer_id":"cust-1","quantity":2,"ts":"2026-12-24T10:00:00Z"}`
		liveNewTS := `{"customer_id":"cust-1","quantity":2,"ts":"2026-12-24T14:00:00Z"}`
		liveBadQty := `{"customer_id":"cust-1","quantity":3,"ts":"2026-12-24T14:00:00Z"}`

		mUnlearned := makeExactHTTPMock("off-unlearned", http.MethodPost, "orders.local", "/v1/orders", "application/json", rec, `{"ok":1}`, t0)
		mm1 := stageExactTestMM(t, "test-off-1", []*models.Mock{mUnlearned}, t0)
		if st, _, _ := sendRawHTTPWithOpts(t, h, mm1, models.OutgoingOptions{MockNoiseDetection: false},
			makeRawHTTPRequest(http.MethodPost, "orders.local", "/v1/orders", "application/json", liveNewTS)); st == http.StatusOK {
			t.Fatalf("detection OFF must refuse unlearned dynamic ts, got 200")
		}

		mLearned1 := makeExactHTTPMock("off-learned-1", http.MethodPost, "orders.local", "/v1/orders", "application/json", rec, `{"ok":2}`, t0)
		mLearned1.Spec.ReqBodyNoise = map[string][]string{"body.ts": {}}
		mLearned2 := makeExactHTTPMock("off-learned-2", http.MethodPost, "orders.local", "/v1/orders", "application/json", rec, `{"ok":3}`, t0.Add(time.Second))
		mLearned2.Spec.ReqBodyNoise = map[string][]string{"body.ts": {}}
		mm2 := stageExactTestMM(t, "test-off-2", []*models.Mock{mLearned1, mLearned2}, t0)

		st, b, _ := sendRawHTTPWithOpts(t, h, mm2, models.OutgoingOptions{MockNoiseDetection: false},
			makeRawHTTPRequest(http.MethodPost, "orders.local", "/v1/orders", "application/json", liveNewTS))
		if st != http.StatusOK || b != `{"ok":2}` {
			t.Fatalf("detection OFF must honor prior learned ReqBodyNoise: status=%d body=%q", st, b)
		}
		if stBad, _, _ := sendRawHTTPWithOpts(t, h, mm2, models.OutgoingOptions{MockNoiseDetection: false},
			makeRawHTTPRequest(http.MethodPost, "orders.local", "/v1/orders", "application/json", liveBadQty)); stBad == http.StatusOK {
			t.Fatalf("detection OFF must still refuse unlearned quantity change, got 200")
		}
	})

	t.Run("user_requestBody_camelCase_and_suffix_regex_and_full_ignore", func(t *testing.T) {
		h := httpint.New(zap.NewNop())

		// User regex on camelCase key requestId AND suffix key tag (for meta.tag)
		// MUST fail closed even when the violating live value looks like a UUID.
		rec := `{"requestId":"prod-550e8400-e29b-41d4-a716-446655440000","meta":{"tag":"prod-6ba7b810-9dad-11d1-80b4-00c04fd430c8"},"ts":"2026-12-24T10:00:00Z"}`
		m1 := makeExactHTTPMock("usr-regex-1", http.MethodPost, "orders.local", "/v1/regex", "application/json", rec, `{"ok":1}`, t0)
		m2 := makeExactHTTPMock("usr-regex-2", http.MethodPost, "orders.local", "/v1/regex", "application/json", rec, `{"ok":2}`, t0.Add(time.Second))
		mm := stageExactTestMM(t, "test-user-regex", []*models.Mock{m1, m2}, t0)

		optsRegex := models.OutgoingOptions{
			MockNoiseDetection: true,
			NoiseConfig: map[string]map[string][]string{
				"requestbody": {
					"requestId": {"^prod-.*$"},
					"tag":       {"^prod-.*$"},
				},
			},
		}
		// Violates camelCase regex with UUID-shaped value -> REFUSED, 0 learned!
		badCamel := `{"requestId":"dev-7c9e6679-7425-40de-944b-e07fc1f90ae7","meta":{"tag":"prod-6ba7b810-9dad-11d1-80b4-00c04fd430c8"},"ts":"2026-12-24T12:00:00Z"}`
		if st, _, _ := sendRawHTTPWithOpts(t, h, mm, optsRegex, makeRawHTTPRequest(http.MethodPost, "orders.local", "/v1/regex", "application/json", badCamel)); st == http.StatusOK {
			t.Fatalf("violating camelCase user requestBody regex must be refused, got 200")
		}
		// Violates suffix regex on meta.tag with UUID-shaped value -> REFUSED, 0 learned!
		badSuffix := `{"requestId":"prod-550e8400-e29b-41d4-a716-446655440000","meta":{"tag":"dev-7c9e6679-7425-40de-944b-e07fc1f90ae7"},"ts":"2026-12-24T12:00:00Z"}`
		if st, _, _ := sendRawHTTPWithOpts(t, h, mm, optsRegex, makeRawHTTPRequest(http.MethodPost, "orders.local", "/v1/regex", "application/json", badSuffix)); st == http.StatusOK {
			t.Fatalf("violating suffix user requestBody regex on meta.tag must be refused, got 200")
		}
		if len(mm.GetConsumedMocks()) != 0 {
			t.Fatalf("refused regex violations must not consume or learn, got %+v", mm.GetConsumedMocks())
		}

		// Matching both regexes + rotated dynamic ts -> SERVED, only body.ts learned!
		goodRegex := `{"requestId":"prod-7c9e6679-7425-40de-944b-e07fc1f90ae7","meta":{"tag":"prod-9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"},"ts":"2026-12-24T12:00:00Z"}`
		stG, bG, _ := sendRawHTTPWithOpts(t, h, mm, optsRegex, makeRawHTTPRequest(http.MethodPost, "orders.local", "/v1/regex", "application/json", goodRegex))
		if stG != http.StatusOK || bG != `{"ok":1}` {
			t.Fatalf("matching user regex + rotated dynamic ts must be served: status=%d body=%q", stG, bG)
		}
		if got := sortedKeys(consumedReqBodyNoiseByName(mm, "usr-regex-1")); !reflect.DeepEqual(got, []string{"body.ts"}) {
			t.Fatalf("only body.ts must be learned when regex fields match: got %v", got)
		}

		// Full-ignore camelCase + suffix user requestBody noise alongside dynamic ts -> SERVED, only body.ts learned!
		optsFullIgnore := models.OutgoingOptions{
			MockNoiseDetection: true,
			NoiseConfig: map[string]map[string][]string{
				"requestbody": {
					"requestId": {},
					"tag":       {},
				},
			},
		}
		anyIgnore := `{"requestId":"anything-1","meta":{"tag":"anything-2"},"ts":"2026-12-24T13:00:00Z"}`
		stI, bI, _ := sendRawHTTPWithOpts(t, h, mm, optsFullIgnore, makeRawHTTPRequest(http.MethodPost, "orders.local", "/v1/regex", "application/json", anyIgnore))
		if stI != http.StatusOK || bI != `{"ok":2}` {
			t.Fatalf("full-ignore camelCase/suffix user noise + rotated ts must be served: status=%d body=%q", stI, bI)
		}
		if got := sortedKeys(consumedReqBodyNoiseByName(mm, "usr-regex-2")); !reflect.DeepEqual(got, []string{"body.ts"}) {
			t.Fatalf("full-ignore user fields must not be re-learned: got %v", got)
		}
	})

	t.Run("excused_absent_header_suppresses_req_body_noise_and_notice", func(t *testing.T) {
		installTestAbsentHeaderNamePolicy(t, allowNonProtectedExceptAccessKey)
		core, logs := observer.New(zap.InfoLevel)
		h := httpint.New(zap.New(core))

		m := makeExactHTTPMock("exc-absent-1", http.MethodPost, "orders.local", "/v1/orders", "application/json",
			`{"item":"book","ts":"2026-12-24T10:00:00Z"}`, `{"ok":true}`, t0)
		m.Spec.HTTPReq.Header["X-Custom-Agent-Span"] = "span-rec-1"
		mm := stageExactTestMM(t, "test-exc-absent", []*models.Mock{m}, t0)

		optsExc := models.OutgoingOptions{
			MockNoiseDetection: true,
			NoiseConfig: map[string]map[string][]string{
				"requestheader": {"x-custom-agent-span": {}},
			},
		}
		// Live request omits X-Custom-Agent-Span (excused by requestHeader bucket) AND rotates ts.
		st, b, _ := sendRawHTTPWithOpts(t, h, mm, optsExc, makeRawHTTPRequest(http.MethodPost, "orders.local", "/v1/orders", "application/json",
			`{"item":"book","ts":"2026-12-24T14:00:00Z"}`))
		if st != http.StatusOK || b != `{"ok":true}` {
			t.Fatalf("excused absent header + dynamic ts must serve: status=%d body=%q", st, b)
		}
		cs, ok := consumedStateByName(mm, "exc-absent-1")
		if !ok {
			t.Fatalf("expected exc-absent-1 in consumed mocks")
		}
		if !cs.ServedWithHeaderExcusal {
			t.Fatalf("expected ServedWithHeaderExcusal=true on exc-absent-1")
		}
		if len(cs.ReqBodyNoise) != 0 {
			t.Fatalf("excused absent header serve must suppress ReqBodyNoise, got %v", cs.ReqBodyNoise)
		}
		if n := len(logs.FilterMessage("http: learned dynamic request-body noise under --mock-noise-detection").All()); n != 0 {
			t.Fatalf("excused absent header serve must emit 0 learning notices, got %d", n)
		}
	})
}

func TestStrictHTTP_MockNoiseDetection_LegacyFlagsStrictYAMLTwoHostsAndStateful(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	t.Run("old_v31323_yaml_recording_with_req_body_noise_and_strict_flag", func(t *testing.T) {
		rawYAML := `version: api.keploy.io/v1beta1
kind: Http
name: mock-v31323-0
noise:
  req:
    - body.ts
spec:
  metadata:
    type: HttpClient
  req:
    method: POST
    proto_major: 1
    proto_minor: 1
    url: http://billing.local/v1/charge
    header:
      Host: billing.local
      User-Agent: Go-http-client/1.1
      Content-Type: application/json
    body: '{"amount":500,"ts":"2026-12-20T09:00:00Z","nonce":"f1e2d3c4b5a69788796a5b4c3d2e1f0a"}'
  resp:
    status_code: 200
    header:
      Content-Type: application/json
      Content-Length: "15"
    body: '{"charged":500}'
  reqTimestampMock: 2026-12-24T10:00:00Z
  resTimestampMock: 2026-12-24T10:00:01Z
`
		parseRec := func(t *testing.T, name string) *models.Mock {
			t.Helper()
			var doc yamlPkg.NetworkTrafficDoc
			if err := yaml.Unmarshal([]byte(rawYAML), &doc); err != nil {
				t.Fatalf("unmarshal recorded YAML: %v", err)
			}
			decoded, err := mockdb.DecodeMocks([]*yamlPkg.NetworkTrafficDoc{&doc}, zap.NewNop())
			if err != nil || len(decoded) != 1 || decoded[0].Spec.HTTPReq == nil {
				t.Fatalf("DecodeMocks failed: len=%d err=%v", len(decoded), err)
			}
			m := decoded[0]
			if len(m.Spec.ReqBodyNoise) == 0 {
				t.Fatalf("DecodeMocks did not populate Spec.ReqBodyNoise from recorded YAML")
			}
			m.Name = name
			m.TestModeInfo.Lifetime, m.TestModeInfo.LifetimeDerived = models.LifetimePerTest, true
			return m
		}

		h := httpint.New(zap.NewNop())
		m1 := parseRec(t, "yaml-strict-1")
		m2 := parseRec(t, "yaml-strict-2")
		mm := stageExactTestMM(t, "test-yaml-strict", []*models.Mock{m1, m2}, t0)

		optsStrict := models.OutgoingOptions{MockNoiseDetection: true, MockNoiseStrict: true}
		liveLearnedOnly := `{"amount":500,"ts":"2026-12-24T13:00:00Z","nonce":"f1e2d3c4b5a69788796a5b4c3d2e1f0a"}`
		st, b, _ := sendRawHTTPWithOpts(t, h, mm, optsStrict, makeRawHTTPRequest(http.MethodPost, "billing.local", "/v1/charge", "application/json", liveLearnedOnly))
		if st != http.StatusOK || b != `{"charged":500}` {
			t.Fatalf("old YAML with req_body_noise under --mock-noise-strict ON must serve learned ts: status=%d body=%q", st, b)
		}
		liveUnlearnedNonce := `{"amount":500,"ts":"2026-12-24T13:00:00Z","nonce":"9f8a7c6b5e4d3c2b1a0f9e8d7c6b5a4f"}`
		if stN, _, _ := sendRawHTTPWithOpts(t, h, mm, optsStrict, makeRawHTTPRequest(http.MethodPost, "billing.local", "/v1/charge", "application/json", liveUnlearnedNonce)); stN == http.StatusOK {
			t.Fatalf("--mock-noise-strict ON must refuse unlearned dynamic nonce, got 200")
		}
		liveBadAmt := `{"amount":999,"ts":"2026-12-24T13:00:00Z","nonce":"f1e2d3c4b5a69788796a5b4c3d2e1f0a"}`
		if stA, _, _ := sendRawHTTPWithOpts(t, h, mm, optsStrict, makeRawHTTPRequest(http.MethodPost, "billing.local", "/v1/charge", "application/json", liveBadAmt)); stA == http.StatusOK {
			t.Fatalf("--mock-noise-strict ON must refuse changed amount, got 200")
		}

		// Legacy SchemaNoiseStrict flag behaves identically to MockNoiseStrict.
		//nolint:staticcheck // SA1019: verify legacy field spelling
		optsLegacyStrict := models.OutgoingOptions{SchemaNoiseDetection: true, SchemaNoiseStrict: true}
		if stL, _, _ := sendRawHTTPWithOpts(t, h, mm, optsLegacyStrict, makeRawHTTPRequest(http.MethodPost, "billing.local", "/v1/charge", "application/json", liveUnlearnedNonce)); stL == http.StatusOK {
			t.Fatalf("legacy SchemaNoiseStrict ON must refuse unlearned dynamic nonce, got 200")
		}

		// Legacy SchemaNoiseDetection (without strict) learns the dynamic nonce on the remaining YAML mock.
		//nolint:staticcheck // SA1019: verify legacy field spelling
		optsLegacyDetect := models.OutgoingOptions{SchemaNoiseDetection: true}
		stLD, bLD, _ := sendRawHTTPWithOpts(t, h, mm, optsLegacyDetect, makeRawHTTPRequest(http.MethodPost, "billing.local", "/v1/charge", "application/json", liveUnlearnedNonce))
		if stLD != http.StatusOK || bLD != `{"charged":500}` {
			t.Fatalf("legacy SchemaNoiseDetection ON must serve & learn dynamic nonce: status=%d body=%q", stLD, bLD)
		}
		if got := sortedKeys(consumedReqBodyNoiseByName(mm, "yaml-strict-2")); !reflect.DeepEqual(got, []string{"body.nonce", "body.ts"}) {
			t.Fatalf("legacy SchemaNoiseDetection ReqBodyNoise = %v, want [body.nonce body.ts]", got)
		}
	})

	t.Run("two_hosts_and_stateful_two_tokens_preserve_ranking_and_per_set_cache_drop", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		h := httpint.New(zap.New(core))
		optsOn := models.OutgoingOptions{MockNoiseDetection: true}

		// Host B needs 1 learned field; Host A needs 2 learned fields.
		// Same host (Host A) MUST still win over Host B, and with
		// ConsumeCursorSaturate (stateful mocks ON) Bob's login token MUST beat
		// Alice's earlier timestamp instead of being re-sorted by strictCursorPick.
		mHostB := makeExactHTTPMock("host-b", http.MethodPost, "api-b.local", "/v1/submit", "application/json",
			`{"item":"book","ts":"2026-12-24T10:00:00Z","request_id":"7c9e6679-7425-40de-944b-e07fc1f90ae7"}`,
			`{"host":"B"}`, t0)
		mHostB.Spec.HTTPReq.Header["Authorization"] = "Bearer tok-bob"
		mHostB.TestModeInfo.Consume = models.ConsumeCursorSaturate

		mHostAAlice := makeExactHTTPMock("host-a-alice", http.MethodPost, "api-a.local", "/v1/submit", "application/json",
			`{"item":"book","ts":"2026-12-24T10:00:00Z","request_id":"550e8400-e29b-41d4-a716-446655440000"}`,
			`{"host":"A","user":"alice"}`, t0.Add(time.Second))
		mHostAAlice.Spec.HTTPReq.Header["Authorization"] = "Bearer tok-alice"
		mHostAAlice.TestModeInfo.Consume = models.ConsumeCursorSaturate

		mHostABob := makeExactHTTPMock("host-a-bob", http.MethodPost, "api-a.local", "/v1/submit", "application/json",
			`{"item":"book","ts":"2026-12-24T10:00:00Z","request_id":"6ba7b810-9dad-11d1-80b4-00c04fd430c8"}`,
			`{"host":"A","user":"bob"}`, t0.Add(2*time.Second))
		mHostABob.Spec.HTTPReq.Header["Authorization"] = "Bearer tok-bob"
		mHostABob.TestModeInfo.Consume = models.ConsumeCursorSaturate

		mm := stageExactTestMM(t, "test-2hosts-stateful", []*models.Mock{mHostB, mHostAAlice, mHostABob}, t0)

		liveBody := `{"item":"book","ts":"2026-12-24T14:00:00Z","request_id":"7c9e6679-7425-40de-944b-e07fc1f90ae7"}`
		rawLive := []byte(fmt.Sprintf("POST /v1/submit HTTP/1.1\r\n"+
			"Host: api-a.local\r\n"+
			"User-Agent: Go-http-client/1.1\r\n"+
			"Authorization: Bearer tok-bob\r\n"+
			"Content-Type: application/json\r\n"+
			"Content-Length: %d\r\n\r\n%s", len(liveBody), liveBody))
		st, b, _ := sendRawHTTPWithOpts(t, h, mm, optsOn, rawLive)
		if st != http.StatusOK || b != `{"host":"A","user":"bob"}` {
			t.Fatalf("same host + matching token under ConsumeCursorSaturate must win: status=%d body=%q", st, b)
		}

		// Stateful ConsumeCursorSaturate worker/session recordings with two
		// login tokens (Alice at t0-2s, Bob at t0-1s on same host): Bob's token
		// MUST beat Alice's earlier timestamp instead of being re-sorted by
		// strictCursorPick.
		mmStateful := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmStateful.Close)
		startSF, endSF := t0, t0.Add(time.Hour)
		sAlice := makeExactHTTPMock("sf-alice", http.MethodPost, "api-a.local", "/v1/submit", "application/json",
			`{"item":"book","ts":"2026-12-24T10:00:00Z","request_id":"550e8400-e29b-41d4-a716-446655440000"}`,
			`{"host":"A","user":"alice"}`, t0.Add(-2*time.Second))
		sAlice.Spec.HTTPReq.Header["Authorization"] = "Bearer tok-alice"
		sAlice.TestModeInfo.Lifetime, sAlice.TestModeInfo.LifetimeDerived = models.LifetimeSession, true
		sAlice.TestModeInfo.Consume = models.ConsumeCursorSaturate
		sBob := makeExactHTTPMock("sf-bob", http.MethodPost, "api-a.local", "/v1/submit", "application/json",
			`{"item":"book","ts":"2026-12-24T10:00:00Z","request_id":"6ba7b810-9dad-11d1-80b4-00c04fd430c8"}`,
			`{"host":"A","user":"bob"}`, t0.Add(-time.Second))
		sBob.Spec.HTTPReq.Header["Authorization"] = "Bearer tok-bob"
		sBob.TestModeInfo.Lifetime, sBob.TestModeInfo.LifetimeDerived = models.LifetimeSession, true
		sBob.TestModeInfo.Consume = models.ConsumeCursorSaturate
		mmStateful.SetMocksWithWindow(nil, []*models.Mock{sAlice, sBob}, startSF, endSF)
		mmStateful.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-sf", Start: startSF, End: endSF}})
		mmStateful.ServeExactWorker([]string{"sf-alice", "sf-bob"})
		mmStateful.ServeExactPool("k", nil)
		mmStateful.ServeExactWorker([]string{"sf-alice", "sf-bob"})
		mmStateful.ServeExactTest("test-sf", nil)
		stSF, bSF, _ := sendRawHTTPWithOpts(t, h, mmStateful, optsOn, rawLive)
		if stSF != http.StatusOK || bSF != `{"host":"A","user":"bob"}` {
			t.Fatalf("stateful ConsumeCursorSaturate session mock with Bob token must serve Bob, got status=%d body=%q", stSF, bSF)
		}

		// Cross-user poisoning guard: after Bob learns ReqBodyNoise on his
		// reusable LifetimeSession mock, the very next call for Alice MUST serve
		// Alice's own recording (not Bob's already-learned session mock) and learn
		// ReqBodyNoise on Alice's recording too.
		liveBodyAlice := `{"item":"book","ts":"2026-12-24T14:05:00Z","request_id":"9a8b7c6d-5e4f-4321-8765-abcdef123456"}`
		rawLiveAlice := []byte(fmt.Sprintf("POST /v1/submit HTTP/1.1\r\n"+
			"Host: api-a.local\r\n"+
			"User-Agent: Go-http-client/1.1\r\n"+
			"Authorization: Bearer tok-alice\r\n"+
			"Content-Type: application/json\r\n"+
			"Content-Length: %d\r\n\r\n%s", len(liveBodyAlice), liveBodyAlice))
		stAlice, bAlice, _ := sendRawHTTPWithOpts(t, h, mmStateful, optsOn, rawLiveAlice)
		if stAlice != http.StatusOK || bAlice != `{"host":"A","user":"alice"}` {
			t.Fatalf("Alice after Bob learned on LifetimeSession must serve Alice (never Bob's poisoned mock), got status=%d body=%q", stAlice, bAlice)
		}

		// Cross-host poisoning guard: after Host B learns ReqBodyNoise on a
		// reusable LifetimeSession mock, a live call to Host A MUST serve Host A's
		// unlearned recording (never Host B's already-learned session mock).
		mmHosts := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmHosts.Close)
		shB := makeExactHTTPMock("sh-host-b", http.MethodPost, "api-b.local", "/v1/submit", "application/json",
			`{"item":"book","ts":"2026-12-24T10:00:00Z","request_id":"11111111-2222-4333-8444-555555555555"}`,
			`{"host":"B"}`, t0.Add(-2*time.Second))
		shB.TestModeInfo.Lifetime, shB.TestModeInfo.LifetimeDerived = models.LifetimeSession, true
		shB.TestModeInfo.Consume = models.ConsumeCursorSaturate
		shA := makeExactHTTPMock("sh-host-a", http.MethodPost, "api-a.local", "/v1/submit", "application/json",
			`{"item":"book","ts":"2026-12-24T10:00:00Z","request_id":"22222222-3333-4444-8555-666666666666"}`,
			`{"host":"A"}`, t0.Add(-time.Second))
		shA.TestModeInfo.Lifetime, shA.TestModeInfo.LifetimeDerived = models.LifetimeSession, true
		shA.TestModeInfo.Consume = models.ConsumeCursorSaturate
		mmHosts.SetMocksWithWindow(nil, []*models.Mock{shB, shA}, startSF, endSF)
		mmHosts.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-sh", Start: startSF, End: endSF}})
		mmHosts.ServeExactWorker([]string{"sh-host-b", "sh-host-a"})
		mmHosts.ServeExactPool("k", nil)
		mmHosts.ServeExactWorker([]string{"sh-host-b", "sh-host-a"})
		mmHosts.ServeExactTest("test-sh", nil)
		stHB, bHB, _ := sendRawHTTPWithOpts(t, h, mmHosts, optsOn,
			makeRawHTTPRequest(http.MethodPost, "api-b.local", "/v1/submit", "application/json",
				`{"item":"book","ts":"2026-12-24T14:00:00Z","request_id":"33333333-4444-4555-8666-777777777777"}`))
		if stHB != http.StatusOK || bHB != `{"host":"B"}` {
			t.Fatalf("Host B session call must serve Host B, got status=%d body=%q", stHB, bHB)
		}
		stHA, bHA, _ := sendRawHTTPWithOpts(t, h, mmHosts, optsOn,
			makeRawHTTPRequest(http.MethodPost, "api-a.local", "/v1/submit", "application/json",
				`{"item":"book","ts":"2026-12-24T14:10:00Z","request_id":"44444444-5555-4666-8777-888888888888"}`))
		if stHA != http.StatusOK || bHA != `{"host":"A"}` {
			t.Fatalf("Host A after Host B learned on LifetimeSession must serve Host A (never Host B), got status=%d body=%q", stHA, bHA)
		}

		// Header/login rank before minFields: on the same host, Alice needs
		// only 1 dynamic field (ts) while Bob needs 2 (ts + request_id). A live
		// request with Bob's token MUST still serve Bob instead of Alice.
		mAsymAlice := makeExactHTTPMock("asym-alice", http.MethodPost, "api-a.local", "/v1/asym", "application/json",
			`{"item":"book","ts":"2026-12-24T10:00:00Z","request_id":"7c9e6679-7425-40de-944b-e07fc1f90ae7"}`,
			`{"user":"alice"}`, t0.Add(time.Second))
		mAsymAlice.Spec.HTTPReq.Header["Authorization"] = "Bearer tok-alice"
		mAsymBob := makeExactHTTPMock("asym-bob", http.MethodPost, "api-a.local", "/v1/asym", "application/json",
			`{"item":"book","ts":"2026-12-24T10:00:00Z","request_id":"6ba7b810-9dad-11d1-80b4-00c04fd430c8"}`,
			`{"user":"bob"}`, t0.Add(2*time.Second))
		mAsymBob.Spec.HTTPReq.Header["Authorization"] = "Bearer tok-bob"
		mmAsym := stageExactTestMM(t, "test-asym-login", []*models.Mock{mAsymAlice, mAsymBob}, t0)
		rawAsymBob := []byte(fmt.Sprintf("POST /v1/asym HTTP/1.1\r\n"+
			"Host: api-a.local\r\n"+
			"User-Agent: Go-http-client/1.1\r\n"+
			"Authorization: Bearer tok-bob\r\n"+
			"Content-Type: application/json\r\n"+
			"Content-Length: %d\r\n\r\n%s", len(liveBody), liveBody))
		stAsym, bAsym, _ := sendRawHTTPWithOpts(t, h, mmAsym, optsOn, rawAsymBob)
		if stAsym != http.StatusOK || bAsym != `{"user":"bob"}` {
			t.Fatalf("exact login token (2 dynamic fields) must outrank mismatched token (1 dynamic field): status=%d body=%q", stAsym, bAsym)
		}

		// Point 35: two-process scopedMockDb isolation (svc1 and svc2 in both
		// orders) under --mock-noise-detection ON.
		for _, order := range [][]string{{"svc1", "svc2"}, {"svc2", "svc1"}} {
			mmProc := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mmProc.Close)
			m1 := makeExactHTTPMock("svc1-m1", http.MethodPost, "api-a.local", "/v1/proc", "application/json",
				`{"item":"book","ts":"2026-12-24T10:00:00Z"}`, `{"svc":"svc1"}`, t0.Add(time.Second))
			m2 := makeExactHTTPMock("svc2-m1", http.MethodPost, "api-a.local", "/v1/proc", "application/json",
				`{"item":"book","ts":"2026-12-24T10:00:00Z"}`, `{"svc":"svc2"}`, t0.Add(2*time.Second))
			mmProc.SetMocksWithWindow([]*models.Mock{m1, m2}, nil, t0.Add(-time.Second), t0.Add(time.Hour))
			p := &Proxy{logger: zap.NewNop()}
			p.setMockManager(mmProc)
			p.SetExactMatching(true)
			p.SetMappedUniverse([]string{"svc1-m1", "svc2-m1"})
			const pid1, pid2 uint32 = 1001, 1002
			p.SetWorkerScope(pid1, []string{"svc1-m1"})
			p.SetWorkerScope(pid2, []string{"svc2-m1"})
			v1 := &scopedMockDb{MockMemDb: mmProc, src: p, chain: []uint32{pid1}}
			v2 := &scopedMockDb{MockMemDb: mmProc, src: p, chain: []uint32{pid2}}
			views := map[string]integrations.MockMemDb{"svc1": v1, "svc2": v2}
			for _, who := range order {
				stP, bP, _ := sendRawHTTPWithOpts(t, h, views[who], optsOn,
					makeRawHTTPRequest(http.MethodPost, "api-a.local", "/v1/proc", "application/json",
						`{"item":"book","ts":"2026-12-24T16:00:00Z"}`))
				wantBody := fmt.Sprintf(`{"svc":%q}`, who)
				if stP != http.StatusOK || bP != wantBody {
					t.Fatalf("two-process scoped order=%v caller=%s: got status=%d body=%q, want 200 %q", order, who, stP, bP, wantBody)
				}
			}
		}

		// Real crypto/rand 32-byte base64url, standard base64, and 32-char
		// base62 tokens (not hand-crafted alternating strings) must be accepted
		// reliably end-to-end under --mock-noise-detection ON.
		const b62Alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
		genRandB64URL := func(nBytes int) string {
			buf := make([]byte, nBytes)
			if _, err := rand.Read(buf); err != nil {
				t.Fatalf("crypto/rand: %v", err)
			}
			return base64.RawURLEncoding.EncodeToString(buf)
		}
		genRandB64Std := func(nBytes int) string {
			buf := make([]byte, nBytes)
			if _, err := rand.Read(buf); err != nil {
				t.Fatalf("crypto/rand: %v", err)
			}
			return base64.StdEncoding.EncodeToString(buf)
		}
		genRandB62 := func(nChars int) string {
			buf := make([]byte, nChars)
			if _, err := rand.Read(buf); err != nil {
				t.Fatalf("crypto/rand: %v", err)
			}
			out := make([]byte, nChars)
			for i, b := range buf {
				out[i] = b62Alphabet[int(b)%len(b62Alphabet)]
			}
			return string(out)
		}
		for _, spec := range []struct {
			name    string
			gen     func() string
			trials  int
			minPass int
		}{
			{name: "crypto_rand_32B_base64url", gen: func() string { return genRandB64URL(32) }, trials: 40, minPass: 34},
			{name: "crypto_rand_32B_base64std", gen: func() string { return genRandB64Std(32) }, trials: 40, minPass: 34},
			{name: "crypto_rand_32c_base62", gen: func() string { return genRandB62(32) }, trials: 40, minPass: 35},
		} {
			passed := 0
			for i := 0; i < spec.trials; i++ {
				recTok, liveTok := spec.gen(), spec.gen()
				m := makeExactHTTPMock(fmt.Sprintf("%s-%d", spec.name, i), http.MethodPost, "api-a.local", "/v1/tok", "application/json",
					fmt.Sprintf(`{"item":"ok","csrf":%q}`, recTok), `{"ok":true}`, t0.Add(time.Duration(i)*time.Millisecond))
				mmTok := stageExactTestMM(t, fmt.Sprintf("test-%s-%d", spec.name, i), []*models.Mock{m}, t0)
				stT, _, _ := sendRawHTTPWithOpts(t, h, mmTok, optsOn,
					makeRawHTTPRequest(http.MethodPost, "api-a.local", "/v1/tok", "application/json",
						fmt.Sprintf(`{"item":"ok","csrf":%q}`, liveTok)))
				if stT == http.StatusOK {
					passed++
				}
			}
			if passed < spec.minPass {
				t.Fatalf("%s: only %d/%d real crypto/rand pairs accepted, want >= %d", spec.name, passed, spec.trials, spec.minPass)
			}
		}

		// Per-set cache drop across 3 restaged sets: each set resets pairs and emits its own 1 Info notice.
		logs.TakeAll()
		mmRestage := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmRestage.Close)
		start, end := t0.Add(-time.Second), t0.Add(time.Hour)
		var prevPairs *models.HeaderPreferencePairs
		for i, setName := range []string{"set-1", "set-2", "set-3"} {
			mmRestage.ResetForReplaySession()
			curPairs := mmRestage.HeaderPreferencePairs()
			if curPairs == nil || curPairs == prevPairs {
				t.Fatalf("restaged %s: expected fresh HeaderPreferencePairs on ResetForReplaySession", setName)
			}
			prevPairs = curPairs
			m := makeExactHTTPMock("restage-"+setName, http.MethodPost, "api-a.local", "/v1/ping", "application/json",
				`{"item":"ok","ts":"2026-12-24T10:00:00Z"}`, `{"set":1}`, t0.Add(time.Duration(i)*time.Second))
			mmRestage.SetMocksWithWindow([]*models.Mock{m}, nil, start, end)
			mmRestage.SeedRecordedWindows([]models.TestWindow{{TestCase: setName, Start: start, End: end}})
			mmRestage.ServeExactPool(models.PoolKeyNone, nil)
			mmRestage.ServeExactTest(setName, mmRestage.StagedMocks())
			stI, _, _ := sendRawHTTPWithOpts(t, h, mmRestage, optsOn,
				makeRawHTTPRequest(http.MethodPost, "api-a.local", "/v1/ping", "application/json", `{"item":"ok","ts":"2026-12-24T15:00:00Z"}`))
			if stI != http.StatusOK {
				t.Fatalf("restaged %s: expected 200, got %d", setName, stI)
			}
		}
		if n := len(logs.FilterMessage("http: learned dynamic request-body noise under --mock-noise-detection").All()); n != 3 {
			t.Fatalf("expected 1 Info notice per restaged set (3 total, proves per-set cache drop), got %d", n)
		}
	})
}
