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

func seedNoiseDetectOrigin(mm *MockManager, mocks []*models.Mock) {
	all := append([]*models.Mock(nil), mocks...)
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, m := range all {
			if m == nil {
				continue
			}
			mc := m
			if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
				break
			}
		}
		return nil
	})
}

func stageNoiseDetectMM(t *testing.T, testID string, mocks []*models.Mock, t0 time.Time) *MockManager {
	t.Helper()
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	seedNoiseDetectOrigin(mm, mocks)
	start := t0.Add(-time.Second)
	end := t0.Add(time.Hour)
	mm.SetMocksWithWindow(mocks, nil, start, end)
	mm.SeedRecordedWindows([]models.TestWindow{{TestCase: testID, Start: start, End: end}})
	mm.ServeExactPool(models.PoolKeyNone, nil)
	mm.ServeExactTest(testID, mocks)
	if opts := integrations.DynamicValOptions(mm, t0); opts.IndexIncomplete {
		t.Fatalf("stageNoiseDetectMM(%s): expected complete origin index, got IndexIncomplete=true", testID)
	}
	return mm
}

func makeTestULID(ts time.Time, rand16 string) string {
	const enc = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	ms := uint64(ts.UnixMilli())
	var buf [10]byte
	for i := 9; i >= 0; i-- {
		buf[i] = enc[ms&31]
		ms >>= 5
	}
	return string(buf[:]) + rand16
}

func TestStrictHTTP_MockNoiseDetection_DynamicLearnedPersistedAndReplayedOff(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	t0 := now.Add(-time.Hour)
	recTS := t0.Format(time.RFC3339)
	liveTS1 := now.Format(time.RFC3339)
	liveTS2 := now.Add(2 * time.Second).Format(time.RFC3339)
	liveTS3 := now.Add(4 * time.Second).Format(time.RFC3339)
	recMS := t0.UnixMilli()
	liveMS1 := now.UnixMilli()
	liveMS2 := now.Add(2 * time.Second).UnixMilli()
	liveMS3 := now.Add(4 * time.Second).UnixMilli()
	ulidRec := makeTestULID(t0, "K2M4P6Q8R0S2T4V6")
	ulidLive1 := makeTestULID(now, "A4C6E8G0H2J4K6M8")
	ulidLive2 := makeTestULID(now.Add(2*time.Second), "B7D9F1H3J5K7M9N1")
	ulidLive3 := makeTestULID(now.Add(4*time.Second), "C9E1G3H5J7K9M1N3")

	t.Run("json_dynamic_fields_learned_persisted_to_yaml_and_replayed_off", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		h := httpint.New(zap.New(core))

		jwtRec := makeTestJWT(`{"alg":"HS256","typ":"JWT"}`, fmt.Sprintf(`{"sub":"user-42","tenant":"acme","iat":%d,"exp":%d,"jti":"550e8400-e29b-41d4-a716-446655440000"}`, t0.Unix(), t0.Add(time.Hour).Unix()), "rec-signature-bytes-01")
		jwtLive1 := makeTestJWT(`{"alg":"HS256","typ":"JWT"}`, fmt.Sprintf(`{"sub":"user-42","tenant":"acme","iat":%d,"exp":%d,"jti":"7c9e6679-7425-40de-944b-e07fc1f90ae7"}`, now.Unix(), now.Add(time.Hour).Unix()), "live1-signature-bytes-02")
		jwtLive2 := makeTestJWT(`{"alg":"HS256","typ":"JWT"}`, fmt.Sprintf(`{"sub":"user-42","tenant":"acme","iat":%d,"exp":%d,"jti":"f47ac10b-58cc-4372-a567-0e02b2c3d479"}`, now.Unix()+2, now.Add(time.Hour).Unix()+2), "live2-signature-bytes-03")
		jwtLive3 := makeTestJWT(`{"alg":"HS256","typ":"JWT"}`, fmt.Sprintf(`{"sub":"user-42","tenant":"acme","iat":%d,"exp":%d,"jti":"123e4567-e89b-42d3-a456-426614174000"}`, now.Unix()+4, now.Add(time.Hour).Unix()+4), "live3-signature-bytes-04")

		recBody := fmt.Sprintf(`{"customer_id":"cust-1","quantity":2,"ts":%q,"created_ms":%d,"request_id":"550e8400-e29b-41d4-a716-446655440000","trace_id":"req-6ba7b810-9dad-41d1-80b4-00c04fd430c8","ulid":%q,"nonce":"a7f3c918e2b44d0681f5a3c7e9b204d8","session_token":"a8fK2mP9qR4xZ7wN3vB6cT1y","assertion":"%s","events":[{"kind":"click","event_id":"e3a9c412-7b58-4d61-9f02-3c8a1b7e4d90"}]}`, recTS, recMS, ulidRec, jwtRec)
		live1 := fmt.Sprintf(`{"customer_id":"cust-1","quantity":2,"ts":%q,"created_ms":%d,"request_id":"7c9e6679-7425-40de-944b-e07fc1f90ae7","trace_id":"req-9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d","ulid":%q,"nonce":"d4e8b127a9c34f6592d1b8e4c6a037f1","session_token":"Z9xY8wV7uT6sR5qP4oN3mL2k","assertion":"%s","events":[{"kind":"click","event_id":"b7d2f804-1e63-4a95-8c41-9d2e6a5b3f18"}]}`, liveTS1, liveMS1, ulidLive1, jwtLive1)
		live2 := fmt.Sprintf(`{"customer_id":"cust-1","quantity":2,"ts":%q,"created_ms":%d,"request_id":"f47ac10b-58cc-4372-a567-0e02b2c3d479","trace_id":"req-f47ac10b-58cc-4372-a567-0e02b2c3d479","ulid":%q,"nonce":"c91d4f28b7e34a5096c2d8f4a1e7b309","session_token":"M4nB5vC6xZ7lK8jH9gF0dS1a","assertion":"%s","events":[{"kind":"click","event_id":"c4f1a928-6d30-4e82-a15b-7e90c3d48a21"}]}`, liveTS2, liveMS2, ulidLive2, jwtLive2)

		// Stage with other mocks present in the pool (filled store) and a second
		// call learning a different field set in the same test set to verify
		// at most 1 Info notice per set.
		m1 := makeExactHTTPMock("mock-0", http.MethodPost, "orders.local", "/v1/orders", "application/json", recBody, `{"ok":1}`, t0)
		m2 := makeExactHTTPMock("mock-1", http.MethodPost, "orders.local", "/v1/orders", "application/json", recBody, `{"ok":2}`, t0.Add(time.Second))
		mOther := makeExactHTTPMock("mock-2", http.MethodPost, "orders.local", "/v1/audit", "application/json",
			`{"action":"submit","nonce":"a7f3c918e2b44d0681f5a3c7e9b204d8"}`, `{"ok":3}`, t0.Add(2*time.Second))
		mm := stageNoiseDetectMM(t, "test-dyn-persist", []*models.Mock{m1, m2, mOther}, t0)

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
			`{"action":"submit","nonce":"d4e8b127a9c34f6592d1b8e4c6a037f1"}`))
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
		if len(notices) != 2 {
			t.Fatalf("expected 2 route-scoped Info notices across distinct routes (/v1/orders and /v1/audit), got %d", len(notices))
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
		mmReplay := stageNoiseDetectMM(t, "test-replay-off", []*models.Mock{replayed1, replayed2}, t0)

		optsOff := models.OutgoingOptions{MockNoiseDetection: false}
		live3 := fmt.Sprintf(`{"customer_id":"cust-1","quantity":2,"ts":%q,"created_ms":%d,"request_id":"123e4567-e89b-42d3-a456-426614174000","trace_id":"req-123e4567-e89b-42d3-a456-426614174000","ulid":%q,"nonce":"e5b2a849c6d14f739a0e2c8b4f6d1a3e","session_token":"Q1wE2rT3yU4iO5pA6sD7fG8h","assertion":"%s","events":[{"kind":"click","event_id":"123e4567-e89b-42d3-a456-426614174999"}]}`, liveTS3, liveMS3, ulidLive3, jwtLive3)
		stR, bR, repR := sendRawHTTPWithOpts(t, h, mmReplay, optsOff, makeRawHTTPRequest(http.MethodPost, "orders.local", "/v1/orders", "application/json", live3))
		if stR != http.StatusOK || bR != `{"ok":1}` {
			t.Fatalf("replay #2 from persisted mocks.yaml with --mock-noise-detection OFF failed: status=%d body=%q report=%+v", stR, bR, repR)
		}
		if n := len(logs.FilterMessage("http: learned dynamic request-body noise under --mock-noise-detection").All()); n != 0 {
			t.Fatalf("replay #2 must emit 0 learning notices, got %d", n)
		}

		// Negative check: field NOT learned (quantity: 2 -> 3) is still refused.
		badBusiness := fmt.Sprintf(`{"customer_id":"cust-1","quantity":3,"ts":%q,"created_ms":%d,"request_id":"123e4567-e89b-42d3-a456-426614174000","trace_id":"req-123e4567-e89b-42d3-a456-426614174000","ulid":%q,"nonce":"e5b2a849c6d14f739a0e2c8b4f6d1a3e","session_token":"Q1wE2rT3yU4iO5pA6sD7fG8h","assertion":"%s","events":[{"kind":"click","event_id":"123e4567-e89b-42d3-a456-426614174999"}]}`, liveTS3, liveMS3, ulidLive3, jwtLive3)
		if stBad, _, _ := sendRawHTTPWithOpts(t, h, mmReplay, optsOff, makeRawHTTPRequest(http.MethodPost, "orders.local", "/v1/orders", "application/json", badBusiness)); stBad == http.StatusOK {
			t.Fatalf("replay #2 with changed unlearned field (quantity 2 -> 3) must be refused, got 200")
		}
	})

	t.Run("root_json_array_and_form_urlencoded_dynamic_learned", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		optsOn := models.OutgoingOptions{MockNoiseDetection: true}

		mArr := makeExactHTTPMock("arr-1", http.MethodPost, "batch.local", "/v1/events", "application/json",
			fmt.Sprintf(`[{"kind":"login","ts":%q}]`, recTS), `{"batch":1}`, t0)
		mmArr := stageNoiseDetectMM(t, "test-root-arr", []*models.Mock{mArr}, t0)
		stA, bA, _ := sendRawHTTPWithOpts(t, h, mmArr, optsOn, makeRawHTTPRequest(http.MethodPost, "batch.local", "/v1/events", "application/json",
			fmt.Sprintf(`[{"kind":"login","ts":%q}]`, liveTS1)))
		if stA != http.StatusOK || bA != `{"batch":1}` {
			t.Fatalf("root JSON array dynamic ts must be served: status=%d body=%q", stA, bA)
		}
		if got := sortedKeys(consumedReqBodyNoiseByName(mmArr, "arr-1")); !reflect.DeepEqual(got, []string{"body.[].ts"}) {
			t.Fatalf("root array ReqBodyNoise = %v, want [body.[].ts]", got)
		}

		mForm := makeExactHTTPMock("form-1", http.MethodPost, "auth.local", "/token", "application/x-www-form-urlencoded", "client_id=alpha&nonce=a7f3c918e2b44d0681f5a3c7e9b204d8", `{"ok":true}`, t0)
		mmForm := stageNoiseDetectMM(t, "test-form", []*models.Mock{mForm}, t0)
		if st, _, _ := sendRawHTTPWithOpts(t, h, mmForm, optsOn, makeRawHTTPRequest(http.MethodPost, "auth.local", "/token", "application/x-www-form-urlencoded", "client_id=beta&nonce=d4e8b127a9c34f6592d1b8e4c6a037f1")); st == http.StatusOK {
			t.Fatalf("form request with changed client_id must be refused, got 200")
		}
		if len(mmForm.GetConsumedMocks()) != 0 {
			t.Fatalf("refused form request must not consume or learn, got %d consumed", len(mmForm.GetConsumedMocks()))
		}
		st, b, _ := sendRawHTTPWithOpts(t, h, mmForm, optsOn, makeRawHTTPRequest(http.MethodPost, "auth.local", "/token", "application/x-www-form-urlencoded", "client_id=alpha&nonce=d4e8b127a9c34f6592d1b8e4c6a037f1"))
		if st != http.StatusOK || b != `{"ok":true}` {
			t.Fatalf("form request with rotated random nonce must be served: status=%d body=%q", st, b)
		}
		if got := sortedKeys(consumedReqBodyNoiseByName(mmForm, "form-1")); !reflect.DeepEqual(got, []string{"body.nonce"}) {
			t.Fatalf("form ReqBodyNoise = %v, want [body.nonce]", got)
		}
	})
}

func TestStrictHTTP_MockNoiseDetection_BusinessValuesRefusedNeverLearned(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	t0 := now.Add(-time.Hour)

	jwtUserA := makeTestJWT(`{"alg":"HS256","typ":"JWT"}`, fmt.Sprintf(`{"sub":"alice","role":"viewer","tenant":"acme","iat":%d}`, t0.Unix()), "0123456789abcdef0123456789abcdef")
	jwtUserB := makeTestJWT(`{"alg":"HS256","typ":"JWT"}`, fmt.Sprintf(`{"sub":"bob","role":"admin","tenant":"globex","iat":%d}`, now.Unix()), "fedcba9876543210fedcba9876543210")

	// Identity/WHO, JWT identity claim, boolean flip, and structural changes
	// must ALWAYS be refused even when --mock-noise-detection is ON.
	alwaysRefusedCases := []struct {
		name string
		rec  string
		live string
	}{
		{
			name: "ten_digit_sequential_account_id",
			rec:  `{"account_id":1000000001}`,
			live: `{"account_id":1000000002}`,
		},
		{
			name: "jwt_with_changed_subject_claim",
			rec:  fmt.Sprintf(`{"assertion":"%s"}`, jwtUserA),
			live: fmt.Sprintf(`{"assertion":"%s"}`, jwtUserB),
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
			rec:  fmt.Sprintf(`{"ts":%q}`, t0.Format(time.RFC3339)),
			live: fmt.Sprintf(`{"ts":%d}`, now.Unix()),
		},
		{
			name: "added_field",
			rec:  fmt.Sprintf(`{"ts":%q}`, t0.Format(time.RFC3339)),
			live: fmt.Sprintf(`{"ts":%q,"extra":"x"}`, now.Format(time.RFC3339)),
		},
		{
			name: "jwt_with_changed_numeric_account_claim",
			rec: fmt.Sprintf(`{"assertion":%q}`, makeTestJWT(
				`{"alg":"HS256","typ":"JWT"}`,
				fmt.Sprintf(`{"sub":"u-1","account_id":1001,"iat":%d,"exp":%d}`, t0.Unix(), t0.Add(time.Hour).Unix()),
				"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")),
			live: fmt.Sprintf(`{"assertion":%q}`, makeTestJWT(
				`{"alg":"HS256","typ":"JWT"}`,
				fmt.Sprintf(`{"sub":"u-1","account_id":1002,"iat":%d,"exp":%d}`, now.Unix(), now.Add(time.Hour).Unix()),
				"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")),
		},
	}

	optsOn := models.OutgoingOptions{MockNoiseDetection: true}
	optsOff := models.OutgoingOptions{MockNoiseDetection: false}
	for _, tc := range alwaysRefusedCases {
		t.Run(tc.name, func(t *testing.T) {
			core, logs := observer.New(zap.InfoLevel)
			h := httpint.New(zap.New(core))
			m := makeExactHTTPMock("biz-"+tc.name, http.MethodPost, "orders.local", "/v1/orders", "application/json", tc.rec, `{"ok":true}`, t0)
			mm := stageNoiseDetectMM(t, "test-biz-"+tc.name, []*models.Mock{m}, t0)

			st, _, _ := sendRawHTTPWithOpts(t, h, mm, optsOn, makeRawHTTPRequest(http.MethodPost, "orders.local", "/v1/orders", "application/json", tc.live))
			if st == http.StatusOK {
				t.Fatalf("guarded change (%s) must be refused under --mock-noise-detection ON, got 200", tc.name)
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

	// Ordinary non-WHO scalar value drifts are REFUSED when --mock-noise-detection
	// is OFF, and learned on a single unambiguous recording when ON.
	valueDriftCases := []struct {
		name      string
		rec       string
		live      string
		wantField string
	}{
		{
			name:      "quantity_2_to_3",
			rec:       `{"customer_id":"cust-1","quantity":2}`,
			live:      `{"customer_id":"cust-1","quantity":3}`,
			wantField: "body.quantity",
		},
		{
			name:      "ten_digit_phone_number_string",
			rec:       `{"phone":"2125550100"}`,
			live:      `{"phone":"3105550199"}`,
			wantField: "body.phone",
		},
		{
			name:      "price_change",
			rec:       `{"sku":"widget-1","price":19.99}`,
			live:      `{"sku":"widget-1","price":29.99}`,
			wantField: "body.price",
		},
		{
			name:      "status_enum_change",
			rec:       `{"order_id":"ord-9","status":"pending"}`,
			live:      `{"order_id":"ord-9","status":"cancelled"}`,
			wantField: "body.status",
		},
		{
			name:      "plain_word_plan_change",
			rec:       `{"plan":"starter"}`,
			live:      `{"plan":"enterprise"}`,
			wantField: "body.plan",
		},
	}
	for _, tc := range valueDriftCases {
		t.Run(tc.name+"_refused_off_learned_on", func(t *testing.T) {
			hOff := httpint.New(zap.NewNop())
			mOff := makeExactHTTPMock("biz-off-"+tc.name, http.MethodPost, "orders.local", "/v1/orders", "application/json", tc.rec, `{"ok":true}`, t0)
			mmOff := stageNoiseDetectMM(t, "test-biz-off-"+tc.name, []*models.Mock{mOff}, t0)
			if st, _, _ := sendRawHTTPWithOpts(t, hOff, mmOff, optsOff, makeRawHTTPRequest(http.MethodPost, "orders.local", "/v1/orders", "application/json", tc.live)); st == http.StatusOK {
				t.Fatalf("value drift (%s) must be refused when --mock-noise-detection is OFF, got 200", tc.name)
			}

			core, logs := observer.New(zap.InfoLevel)
			hOn := httpint.New(zap.New(core))
			mOn := makeExactHTTPMock("biz-on-"+tc.name, http.MethodPost, "orders.local", "/v1/orders", "application/json", tc.rec, `{"ok":true}`, t0)
			mmOn := stageNoiseDetectMM(t, "test-biz-on-"+tc.name, []*models.Mock{mOn}, t0)
			if st, _, _ := sendRawHTTPWithOpts(t, hOn, mmOn, optsOn, makeRawHTTPRequest(http.MethodPost, "orders.local", "/v1/orders", "application/json", tc.live)); st != http.StatusOK {
				t.Fatalf("unambiguous value drift (%s) must be learned when --mock-noise-detection is ON, got %d", tc.name, st)
			}
			if got := sortedKeys(consumedReqBodyNoiseByName(mmOn, "biz-on-"+tc.name)); !reflect.DeepEqual(got, []string{tc.wantField}) {
				t.Fatalf("learned ReqBodyNoise (%s) = %v, want [%s]", tc.name, got, tc.wantField)
			}
			if n := len(logs.FilterMessage("http: learned dynamic request-body noise under --mock-noise-detection").All()); n != 1 {
				t.Fatalf("expected 1 learning notice (%s), got %d", tc.name, n)
			}
		})
	}

	// Unclear app-made tokens (numbered identifiers, calendar dates, etc.) are
	// served by dynamic-value matching with a notice rather than regressed when
	// --mock-noise-detection is ON, and MUST NEVER widen persisted ReqBodyNoise.
	unclearCases := []struct {
		name string
		rec  string
		live string
	}{
		{
			name: "numbered_customer_id",
			rec:  `{"customer_id":"cust-12345","quantity":2}`,
			live: `{"customer_id":"cust-67890","quantity":2}`,
		},
		{
			name: "sequential_snake_case_identifier",
			rec:  `{"account_ref":"customer_account_12345","quantity":2}`,
			live: `{"account_ref":"customer_account_67890","quantity":2}`,
		},
		{
			name: "bare_calendar_date",
			rec:  `{"check_in":"2026-03-10"}`,
			live: `{"check_in":"2026-03-15"}`,
		},
	}
	for _, tc := range unclearCases {
		t.Run("unclear_never_persists_noise_"+tc.name, func(t *testing.T) {
			core, logs := observer.New(zap.InfoLevel)
			h := httpint.New(zap.New(core))
			m := makeExactHTTPMock("unc-"+tc.name, http.MethodPost, "orders.local", "/v1/orders", "application/json", tc.rec, `{"ok":true}`, t0)
			mm := stageNoiseDetectMM(t, "test-unc-"+tc.name, []*models.Mock{m}, t0)

			st, _, _ := sendRawHTTPWithOpts(t, h, mm, optsOn, makeRawHTTPRequest(http.MethodPost, "orders.local", "/v1/orders", "application/json", tc.live))
			if st != http.StatusOK {
				t.Fatalf("unclear token (%s) must still be served when --mock-noise-detection is ON, got %d", tc.name, st)
			}
			if got := consumedReqBodyNoiseByName(mm, "unc-"+tc.name); len(got) != 0 {
				t.Fatalf("unclear token (%s) must never persist ReqBodyNoise, got %v", tc.name, got)
			}
			if len(m.Spec.ReqBodyNoise) != 0 {
				t.Fatalf("unclear token (%s) mutated recorded mock ReqBodyNoise: %v", tc.name, m.Spec.ReqBodyNoise)
			}
			if n := len(logs.FilterMessage("http: learned dynamic request-body noise under --mock-noise-detection").All()); n != 0 {
				t.Fatalf("unclear token (%s) must emit 0 noise-detect learning notices, got %d", tc.name, n)
			}
		})
	}
}

func TestStrictHTTP_MockNoiseDetection_LookAlikeAndMixedNoisyBusiness(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	t0 := now.Add(-time.Hour)
	recTS := t0.Format(time.RFC3339)
	liveTS := now.Format(time.RFC3339)

	t.Run("look_alike_recordings_serves_right_one_learns_only_random", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		mA := makeExactHTTPMock("order-a", http.MethodPost, "orders.local", "/v1/orders", "application/json",
			fmt.Sprintf(`{"customer_id":"cust-1","quantity":2,"request_id":"550e8400-e29b-41d4-a716-446655440000","ts":%q}`, recTS),
			`{"order":"A"}`, t0)
		mB := makeExactHTTPMock("order-b", http.MethodPost, "orders.local", "/v1/orders", "application/json",
			fmt.Sprintf(`{"customer_id":"cust-2","quantity":3,"request_id":"6ba7b810-9dad-41d1-80b4-00c04fd430c8","ts":%q}`, recTS),
			`{"order":"B"}`, t0.Add(time.Second))
		mm := stageNoiseDetectMM(t, "test-lookalike", []*models.Mock{mA, mB}, t0)

		liveForB := fmt.Sprintf(`{"customer_id":"cust-2","quantity":3,"request_id":"7c9e6679-7425-40de-944b-e07fc1f90ae7","ts":%q}`, liveTS)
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

	t.Run("noisy_field_plus_business_value_refused_off_learned_on", func(t *testing.T) {
		rec := fmt.Sprintf(`{"customer_id":"cust-1","status":"pending","quantity":2,"ts":%q,"nonce":"a7f3c918e2b44d0681f5a3c7e9b204d8"}`, recTS)
		for _, tc := range []struct {
			name       string
			live       string
			wantFields []string
		}{
			{
				name:       "dynamic_ts_and_nonce_plus_quantity_2_to_3",
				live:       fmt.Sprintf(`{"customer_id":"cust-1","status":"pending","quantity":3,"ts":%q,"nonce":"d4e8b127a9c34f6592d1b8e4c6a037f1"}`, liveTS),
				wantFields: []string{"body.nonce", "body.quantity", "body.ts"},
			},
			{
				name:       "dynamic_ts_and_nonce_plus_status_change",
				live:       fmt.Sprintf(`{"customer_id":"cust-1","status":"cancelled","quantity":2,"ts":%q,"nonce":"d4e8b127a9c34f6592d1b8e4c6a037f1"}`, liveTS),
				wantFields: []string{"body.nonce", "body.status", "body.ts"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				hOff := httpint.New(zap.NewNop())
				mOff := makeExactHTTPMock("mixed-off-"+tc.name, http.MethodPost, "orders.local", "/v1/orders", "application/json", rec, `{"ok":true}`, t0)
				mmOff := stageNoiseDetectMM(t, "test-mixed-off-"+tc.name, []*models.Mock{mOff}, t0)
				if st, _, _ := sendRawHTTPWithOpts(t, hOff, mmOff, models.OutgoingOptions{MockNoiseDetection: false},
					makeRawHTTPRequest(http.MethodPost, "orders.local", "/v1/orders", "application/json", tc.live)); st == http.StatusOK {
					t.Fatalf("call with noisy field AND new business value (%s) must be refused when --mock-noise-detection is OFF, got 200", tc.name)
				}

				core, logs := observer.New(zap.InfoLevel)
				h := httpint.New(zap.New(core))
				m := makeExactHTTPMock("mixed-"+tc.name, http.MethodPost, "orders.local", "/v1/orders", "application/json", rec, `{"ok":true}`, t0)
				mm := stageNoiseDetectMM(t, "test-mixed-"+tc.name, []*models.Mock{m}, t0)

				st, _, _ := sendRawHTTPWithOpts(t, h, mm, models.OutgoingOptions{MockNoiseDetection: true},
					makeRawHTTPRequest(http.MethodPost, "orders.local", "/v1/orders", "application/json", tc.live))
				if st != http.StatusOK {
					t.Fatalf("unambiguous mixed value drift (%s) must be learned under --mock-noise-detection ON, got %d", tc.name, st)
				}
				if got := sortedKeys(consumedReqBodyNoiseByName(mm, "mixed-"+tc.name)); !reflect.DeepEqual(got, tc.wantFields) {
					t.Fatalf("learned ReqBodyNoise (%s) = %v, want %v", tc.name, got, tc.wantFields)
				}
				if n := len(logs.FilterMessage("http: learned dynamic request-body noise under --mock-noise-detection").All()); n != 1 {
					t.Fatalf("expected 1 learning notice (%s), got %d", tc.name, n)
				}
			})
		}
	})
}

func TestStrictHTTP_MockNoiseDetection_OffAndUserNoiseAndExcusedAbsentHeader(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	t0 := now.Add(-time.Hour)
	recTS := t0.Format(time.RFC3339)
	liveTS := now.Format(time.RFC3339)

	t.Run("off_refuses_new_change_honors_prior_learned", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		rec := fmt.Sprintf(`{"customer_id":"cust-1","status":"pending","quantity":2,"ts":%q}`, recTS)
		liveNewStatus := fmt.Sprintf(`{"customer_id":"cust-1","status":"active","quantity":2,"ts":%q}`, recTS)
		liveBadQty := fmt.Sprintf(`{"customer_id":"cust-1","status":"active","quantity":3,"ts":%q}`, recTS)
		liveNewTS := fmt.Sprintf(`{"customer_id":"cust-1","status":"pending","quantity":2,"ts":%q}`, liveTS)

		mUnlearned := makeExactHTTPMock("off-unlearned", http.MethodPost, "orders.local", "/v1/orders", "application/json", rec, `{"ok":1}`, t0)
		mm1 := stageNoiseDetectMM(t, "test-off-1", []*models.Mock{mUnlearned}, t0)
		if st, _, _ := sendRawHTTPWithOpts(t, h, mm1, models.OutgoingOptions{MockNoiseDetection: false},
			makeRawHTTPRequest(http.MethodPost, "orders.local", "/v1/orders", "application/json", liveNewStatus)); st == http.StatusOK {
			t.Fatalf("detection OFF must refuse unlearned non-dynamic status change, got 200")
		}
		// Unlearned dynamic ts IS served by dynamic-value matching with detection
		// OFF, without persisting ReqBodyNoise.
		stDyn, bDyn, _ := sendRawHTTPWithOpts(t, h, mm1, models.OutgoingOptions{MockNoiseDetection: false},
			makeRawHTTPRequest(http.MethodPost, "orders.local", "/v1/orders", "application/json", liveNewTS))
		if stDyn != http.StatusOK || bDyn != `{"ok":1}` {
			t.Fatalf("detection OFF must serve dynamic ts without persisting noise: status=%d body=%q", stDyn, bDyn)
		}
		if got := consumedReqBodyNoiseByName(mm1, "off-unlearned"); len(got) != 0 {
			t.Fatalf("detection OFF must not persist ReqBodyNoise, got %v", got)
		}

		mLearned1 := makeExactHTTPMock("off-learned-1", http.MethodPost, "orders.local", "/v1/orders", "application/json", rec, `{"ok":2}`, t0)
		mLearned1.Spec.ReqBodyNoise = map[string][]string{"body.status": {}}
		mLearned2 := makeExactHTTPMock("off-learned-2", http.MethodPost, "orders.local", "/v1/orders", "application/json", rec, `{"ok":3}`, t0.Add(time.Second))
		mLearned2.Spec.ReqBodyNoise = map[string][]string{"body.status": {}}
		mm2 := stageNoiseDetectMM(t, "test-off-2", []*models.Mock{mLearned1, mLearned2}, t0)

		st, b, _ := sendRawHTTPWithOpts(t, h, mm2, models.OutgoingOptions{MockNoiseDetection: false},
			makeRawHTTPRequest(http.MethodPost, "orders.local", "/v1/orders", "application/json", liveNewStatus))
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
		rec := fmt.Sprintf(`{"requestId":"prod-550e8400-e29b-41d4-a716-446655440000","meta":{"tag":"prod-6ba7b810-9dad-41d1-80b4-00c04fd430c8"},"ts":%q}`, recTS)
		m1 := makeExactHTTPMock("usr-regex-1", http.MethodPost, "orders.local", "/v1/regex", "application/json", rec, `{"ok":1}`, t0)
		m2 := makeExactHTTPMock("usr-regex-2", http.MethodPost, "orders.local", "/v1/regex", "application/json", rec, `{"ok":2}`, t0.Add(time.Second))
		mm := stageNoiseDetectMM(t, "test-user-regex", []*models.Mock{m1, m2}, t0)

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
		badCamel := fmt.Sprintf(`{"requestId":"dev-7c9e6679-7425-40de-944b-e07fc1f90ae7","meta":{"tag":"prod-6ba7b810-9dad-41d1-80b4-00c04fd430c8"},"ts":%q}`, liveTS)
		if st, _, _ := sendRawHTTPWithOpts(t, h, mm, optsRegex, makeRawHTTPRequest(http.MethodPost, "orders.local", "/v1/regex", "application/json", badCamel)); st == http.StatusOK {
			t.Fatalf("violating camelCase user requestBody regex must be refused, got 200")
		}
		// Violates suffix regex on meta.tag with UUID-shaped value -> REFUSED, 0 learned!
		badSuffix := fmt.Sprintf(`{"requestId":"prod-550e8400-e29b-41d4-a716-446655440000","meta":{"tag":"dev-7c9e6679-7425-40de-944b-e07fc1f90ae7"},"ts":%q}`, liveTS)
		if st, _, _ := sendRawHTTPWithOpts(t, h, mm, optsRegex, makeRawHTTPRequest(http.MethodPost, "orders.local", "/v1/regex", "application/json", badSuffix)); st == http.StatusOK {
			t.Fatalf("violating suffix user requestBody regex on meta.tag must be refused, got 200")
		}
		if len(mm.GetConsumedMocks()) != 0 {
			t.Fatalf("refused regex violations must not consume or learn, got %+v", mm.GetConsumedMocks())
		}

		// Matching both regexes + rotated dynamic ts -> SERVED, only body.ts learned!
		goodRegex := fmt.Sprintf(`{"requestId":"prod-7c9e6679-7425-40de-944b-e07fc1f90ae7","meta":{"tag":"prod-9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"},"ts":%q}`, liveTS)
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
		anyIgnore := fmt.Sprintf(`{"requestId":"anything-1","meta":{"tag":"anything-2"},"ts":%q}`, liveTS)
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
			fmt.Sprintf(`{"item":"book","ts":%q}`, recTS), `{"ok":true}`, t0)
		m.Spec.HTTPReq.Header["X-Custom-Agent-Span"] = "span-rec-1"
		mm := stageNoiseDetectMM(t, "test-exc-absent", []*models.Mock{m}, t0)

		optsExc := models.OutgoingOptions{
			MockNoiseDetection: true,
			NoiseConfig: map[string]map[string][]string{
				"requestheader": {"x-custom-agent-span": {}},
			},
		}
		// Live request omits X-Custom-Agent-Span (excused by requestHeader bucket) AND rotates ts.
		st, b, _ := sendRawHTTPWithOpts(t, h, mm, optsExc, makeRawHTTPRequest(http.MethodPost, "orders.local", "/v1/orders", "application/json",
			fmt.Sprintf(`{"item":"book","ts":%q}`, liveTS)))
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
	now := time.Now().UTC().Truncate(time.Second)
	t0 := now.Add(-time.Hour)
	recTS := t0.Format(time.RFC3339)
	liveTS := now.Format(time.RFC3339)

	t.Run("old_v31323_yaml_recording_with_req_body_noise_and_strict_flag", func(t *testing.T) {
		rawYAML := fmt.Sprintf(`version: api.keploy.io/v1beta1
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
    body: '{"amount":500,"ts":"%s","nonce":"a7f3c918e2b44d0681f5a3c7e9b204d8"}'
  resp:
    status_code: 200
    header:
      Content-Type: application/json
      Content-Length: "15"
    body: '{"charged":500}'
  reqTimestampMock: %s
  resTimestampMock: %s
`, recTS, recTS, t0.Add(time.Second).Format(time.RFC3339))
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
		mm := stageNoiseDetectMM(t, "test-yaml-strict", []*models.Mock{m1, m2}, t0)

		optsStrict := models.OutgoingOptions{MockNoiseDetection: true, MockNoiseStrict: true}
		liveLearnedOnly := fmt.Sprintf(`{"amount":500,"ts":%q,"nonce":"a7f3c918e2b44d0681f5a3c7e9b204d8"}`, liveTS)
		st, b, _ := sendRawHTTPWithOpts(t, h, mm, optsStrict, makeRawHTTPRequest(http.MethodPost, "billing.local", "/v1/charge", "application/json", liveLearnedOnly))
		if st != http.StatusOK || b != `{"charged":500}` {
			t.Fatalf("old YAML with req_body_noise under --mock-noise-strict ON must serve learned ts: status=%d body=%q", st, b)
		}
		liveUnlearnedNonce := fmt.Sprintf(`{"amount":500,"ts":%q,"nonce":"d4e8b127a9c34f6592d1b8e4c6a037f1"}`, liveTS)
		if stN, _, _ := sendRawHTTPWithOpts(t, h, mm, optsStrict, makeRawHTTPRequest(http.MethodPost, "billing.local", "/v1/charge", "application/json", liveUnlearnedNonce)); stN == http.StatusOK {
			t.Fatalf("--mock-noise-strict ON must refuse unlearned dynamic nonce, got 200")
		}
		liveBadAmt := fmt.Sprintf(`{"amount":999,"ts":%q,"nonce":"a7f3c918e2b44d0681f5a3c7e9b204d8"}`, liveTS)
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

		// Host B needs 1 learned field (request_id); Host A needs 2 learned fields
		// (ts + request_id). Same host (Host A) MUST still win over Host B, and
		// with ConsumeCursorSaturate (stateful mocks ON) Bob's login token MUST
		// beat Alice's earlier timestamp instead of being re-sorted by
		// strictCursorPick.
		mHostB := makeExactHTTPMock("host-b", http.MethodPost, "api-b.local", "/v1/submit", "application/json",
			fmt.Sprintf(`{"item":"book","ts":%q,"request_id":"e3a9c412-7b58-4d61-9f02-3c8a1b7e4d90"}`, liveTS),
			`{"host":"B"}`, t0)
		mHostB.Spec.HTTPReq.Header["Authorization"] = "Bearer tok-bob"
		mHostB.TestModeInfo.Consume = models.ConsumeCursorSaturate

		mHostAAlice := makeExactHTTPMock("host-a-alice", http.MethodPost, "api-a.local", "/v1/submit", "application/json",
			fmt.Sprintf(`{"item":"book","ts":%q,"request_id":"550e8400-e29b-41d4-a716-446655440000"}`, recTS),
			`{"host":"A","user":"alice"}`, t0.Add(time.Second))
		mHostAAlice.Spec.HTTPReq.Header["Authorization"] = "Bearer tok-alice"
		mHostAAlice.TestModeInfo.Consume = models.ConsumeCursorSaturate

		mHostABob := makeExactHTTPMock("host-a-bob", http.MethodPost, "api-a.local", "/v1/submit", "application/json",
			fmt.Sprintf(`{"item":"book","ts":%q,"request_id":"6ba7b810-9dad-41d1-80b4-00c04fd430c8"}`, recTS),
			`{"host":"A","user":"bob"}`, t0.Add(2*time.Second))
		mHostABob.Spec.HTTPReq.Header["Authorization"] = "Bearer tok-bob"
		mHostABob.TestModeInfo.Consume = models.ConsumeCursorSaturate

		mm := stageNoiseDetectMM(t, "test-2hosts-stateful", []*models.Mock{mHostB, mHostAAlice, mHostABob}, t0)

		liveBody := fmt.Sprintf(`{"item":"book","ts":%q,"request_id":"7c9e6679-7425-40de-944b-e07fc1f90ae7"}`, liveTS)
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
		mmStateful.ResetForReplaySession()
		mmStateful.ArmSetFence()
		startSF, endSF := t0, t0.Add(time.Hour)
		sAlice := makeExactHTTPMock("sf-alice", http.MethodPost, "api-a.local", "/v1/submit", "application/json",
			fmt.Sprintf(`{"item":"book","ts":%q,"request_id":"550e8400-e29b-41d4-a716-446655440000"}`, recTS),
			`{"host":"A","user":"alice"}`, t0.Add(-2*time.Second))
		sAlice.Spec.HTTPReq.Header["Authorization"] = "Bearer tok-alice"
		sAlice.TestModeInfo.Lifetime, sAlice.TestModeInfo.LifetimeDerived = models.LifetimeSession, true
		sAlice.TestModeInfo.Consume = models.ConsumeCursorSaturate
		sBob := makeExactHTTPMock("sf-bob", http.MethodPost, "api-a.local", "/v1/submit", "application/json",
			fmt.Sprintf(`{"item":"book","ts":%q,"request_id":"6ba7b810-9dad-41d1-80b4-00c04fd430c8"}`, recTS),
			`{"host":"A","user":"bob"}`, t0.Add(-time.Second))
		sBob.Spec.HTTPReq.Header["Authorization"] = "Bearer tok-bob"
		sBob.TestModeInfo.Lifetime, sBob.TestModeInfo.LifetimeDerived = models.LifetimeSession, true
		sBob.TestModeInfo.Consume = models.ConsumeCursorSaturate
		seedNoiseDetectOrigin(mmStateful, []*models.Mock{sAlice, sBob})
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

		// Cross-user poisoning guard (Run 2): Bob's reusable LifetimeSession
		// mock ALREADY carries persisted ReqBodyNoise from Run 1 while Alice's
		// mock does not yet; a live call for Alice MUST serve Alice's own
		// recording (not Bob's weak cross-user strict fit) and learn
		// ReqBodyNoise on Alice's recording too.
		mmStatefulRun2 := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmStatefulRun2.Close)
		mmStatefulRun2.ResetForReplaySession()
		mmStatefulRun2.ArmSetFence()
		sAlice2 := makeExactHTTPMock("sf-alice-r2", http.MethodPost, "api-a.local", "/v1/submit", "application/json",
			fmt.Sprintf(`{"item":"book","ts":%q,"request_id":"550e8400-e29b-41d4-a716-446655440000"}`, recTS),
			`{"host":"A","user":"alice"}`, t0.Add(-2*time.Second))
		sAlice2.Spec.HTTPReq.Header["Authorization"] = "Bearer tok-alice"
		sAlice2.TestModeInfo.Lifetime, sAlice2.TestModeInfo.LifetimeDerived = models.LifetimeSession, true
		sAlice2.TestModeInfo.Consume = models.ConsumeCursorSaturate
		sBob2 := makeExactHTTPMock("sf-bob-r2", http.MethodPost, "api-a.local", "/v1/submit", "application/json",
			fmt.Sprintf(`{"item":"book","ts":%q,"request_id":"6ba7b810-9dad-41d1-80b4-00c04fd430c8"}`, recTS),
			`{"host":"A","user":"bob"}`, t0.Add(-time.Second))
		sBob2.Spec.HTTPReq.Header["Authorization"] = "Bearer tok-bob"
		sBob2.Spec.ReqBodyNoise = map[string][]string{"body.ts": {}, "body.request_id": {}}
		sBob2.TestModeInfo.Lifetime, sBob2.TestModeInfo.LifetimeDerived = models.LifetimeSession, true
		sBob2.TestModeInfo.Consume = models.ConsumeCursorSaturate
		seedNoiseDetectOrigin(mmStatefulRun2, []*models.Mock{sAlice2, sBob2})
		mmStatefulRun2.SetMocksWithWindow(nil, []*models.Mock{sAlice2, sBob2}, startSF, endSF)
		mmStatefulRun2.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-sf-r2", Start: startSF, End: endSF}})
		mmStatefulRun2.ServeExactWorker([]string{"sf-alice-r2", "sf-bob-r2"})
		mmStatefulRun2.ServeExactPool("k", nil)
		mmStatefulRun2.ServeExactWorker([]string{"sf-alice-r2", "sf-bob-r2"})
		mmStatefulRun2.ServeExactTest("test-sf-r2", nil)
		liveBodyAlice := fmt.Sprintf(`{"item":"book","ts":%q,"request_id":"9a8b7c6d-5e4f-4321-8765-abcdef123456"}`, liveTS)
		rawLiveAlice := []byte(fmt.Sprintf("POST /v1/submit HTTP/1.1\r\n"+
			"Host: api-a.local\r\n"+
			"User-Agent: Go-http-client/1.1\r\n"+
			"Authorization: Bearer tok-alice\r\n"+
			"Content-Type: application/json\r\n"+
			"Content-Length: %d\r\n\r\n%s", len(liveBodyAlice), liveBodyAlice))
		stAlice, bAlice, _ := sendRawHTTPWithOpts(t, h, mmStatefulRun2, optsOn, rawLiveAlice)
		if stAlice != http.StatusOK || bAlice != `{"host":"A","user":"alice"}` {
			t.Fatalf("Alice after Bob learned on LifetimeSession must serve Alice (never Bob's poisoned mock), got status=%d body=%q", stAlice, bAlice)
		}

		// Cross-host poisoning guard (Run 2): Host B's reusable LifetimeSession
		// mock ALREADY carries persisted ReqBodyNoise while Host A's mock does not;
		// a live call to Host A MUST serve Host A's unlearned recording (never
		// Host B's weak cross-host strict fit).
		mmHosts := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmHosts.Close)
		mmHosts.ResetForReplaySession()
		mmHosts.ArmSetFence()
		shB := makeExactHTTPMock("sh-host-b", http.MethodPost, "api-b.local", "/v1/submit", "application/json",
			fmt.Sprintf(`{"item":"book","ts":%q,"request_id":"e3a9c412-7b58-4d61-9f02-3c8a1b7e4d90"}`, recTS),
			`{"host":"B"}`, t0.Add(-2*time.Second))
		shB.Spec.ReqBodyNoise = map[string][]string{"body.ts": {}, "body.request_id": {}}
		shB.TestModeInfo.Lifetime, shB.TestModeInfo.LifetimeDerived = models.LifetimeSession, true
		shB.TestModeInfo.Consume = models.ConsumeCursorSaturate
		shA := makeExactHTTPMock("sh-host-a", http.MethodPost, "api-a.local", "/v1/submit", "application/json",
			fmt.Sprintf(`{"item":"book","ts":%q,"request_id":"b7d2f804-1e63-4a95-8c41-9d2e6a5b3f18"}`, recTS),
			`{"host":"A"}`, t0.Add(-time.Second))
		shA.TestModeInfo.Lifetime, shA.TestModeInfo.LifetimeDerived = models.LifetimeSession, true
		shA.TestModeInfo.Consume = models.ConsumeCursorSaturate
		seedNoiseDetectOrigin(mmHosts, []*models.Mock{shB, shA})
		mmHosts.SetMocksWithWindow(nil, []*models.Mock{shB, shA}, startSF, endSF)
		mmHosts.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-sh", Start: startSF, End: endSF}})
		mmHosts.ServeExactWorker([]string{"sh-host-b", "sh-host-a"})
		mmHosts.ServeExactPool("k", nil)
		mmHosts.ServeExactWorker([]string{"sh-host-b", "sh-host-a"})
		mmHosts.ServeExactTest("test-sh", nil)
		stHA, bHA, _ := sendRawHTTPWithOpts(t, h, mmHosts, optsOn,
			makeRawHTTPRequest(http.MethodPost, "api-a.local", "/v1/submit", "application/json",
				fmt.Sprintf(`{"item":"book","ts":%q,"request_id":"c4f1a928-6d30-4e82-a15b-7e90c3d48a21"}`, liveTS)))
		if stHA != http.StatusOK || bHA != `{"host":"A"}` {
			t.Fatalf("Host A after Host B learned on LifetimeSession must serve Host A (never Host B), got status=%d body=%q", stHA, bHA)
		}

		// Header/login rank before minFields: on the same host, Alice needs
		// only 1 dynamic field (request_id) while Bob needs 2 (ts + request_id).
		// A live request with Bob's token MUST still serve Bob instead of Alice.
		mAsymAlice := makeExactHTTPMock("asym-alice", http.MethodPost, "api-a.local", "/v1/asym", "application/json",
			fmt.Sprintf(`{"item":"book","ts":%q,"request_id":"e3a9c412-7b58-4d61-9f02-3c8a1b7e4d90"}`, liveTS),
			`{"user":"alice"}`, t0.Add(time.Second))
		mAsymAlice.Spec.HTTPReq.Header["Authorization"] = "Bearer tok-alice"
		mAsymBob := makeExactHTTPMock("asym-bob", http.MethodPost, "api-a.local", "/v1/asym", "application/json",
			fmt.Sprintf(`{"item":"book","ts":%q,"request_id":"6ba7b810-9dad-41d1-80b4-00c04fd430c8"}`, recTS),
			`{"user":"bob"}`, t0.Add(2*time.Second))
		mAsymBob.Spec.HTTPReq.Header["Authorization"] = "Bearer tok-bob"
		mmAsym := stageNoiseDetectMM(t, "test-asym-login", []*models.Mock{mAsymAlice, mAsymBob}, t0)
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

		// Two-process scopedMockDb isolation (svc1 and svc2 in both
		// orders) under --mock-noise-detection ON.
		for _, order := range [][]string{{"svc1", "svc2"}, {"svc2", "svc1"}} {
			mmProc := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mmProc.Close)
			mmProc.ResetForReplaySession()
			mmProc.ArmSetFence()
			m1 := makeExactHTTPMock("svc1-m1", http.MethodPost, "api-a.local", "/v1/proc", "application/json",
				fmt.Sprintf(`{"item":"book","ts":%q}`, recTS), `{"svc":"svc1"}`, t0.Add(time.Second))
			m2 := makeExactHTTPMock("svc2-m1", http.MethodPost, "api-a.local", "/v1/proc", "application/json",
				fmt.Sprintf(`{"item":"book","ts":%q}`, recTS), `{"svc":"svc2"}`, t0.Add(2*time.Second))
			seedNoiseDetectOrigin(mmProc, []*models.Mock{m1, m2})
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
						fmt.Sprintf(`{"item":"book","ts":%q}`, liveTS)))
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
				mmTok := stageNoiseDetectMM(t, fmt.Sprintf("test-%s-%d", spec.name, i), []*models.Mock{m}, t0)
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
			mmRestage.ArmSetFence()
			curPairs := mmRestage.HeaderPreferencePairs()
			if curPairs == nil || curPairs == prevPairs {
				t.Fatalf("restaged %s: expected fresh HeaderPreferencePairs on ResetForReplaySession", setName)
			}
			prevPairs = curPairs
			m := makeExactHTTPMock("restage-"+setName, http.MethodPost, "api-a.local", "/v1/ping", "application/json",
				fmt.Sprintf(`{"item":"ok","ts":%q}`, recTS), `{"set":1}`, t0.Add(time.Duration(i)*time.Second))
			seedNoiseDetectOrigin(mmRestage, []*models.Mock{m})
			mmRestage.SetMocksWithWindow([]*models.Mock{m}, nil, start, end)
			mmRestage.SeedRecordedWindows([]models.TestWindow{{TestCase: setName, Start: start, End: end}})
			mmRestage.ServeExactPool(models.PoolKeyNone, nil)
			mmRestage.ServeExactTest(setName, mmRestage.StagedMocks())
			stI, _, _ := sendRawHTTPWithOpts(t, h, mmRestage, optsOn,
				makeRawHTTPRequest(http.MethodPost, "api-a.local", "/v1/ping", "application/json", fmt.Sprintf(`{"item":"ok","ts":%q}`, liveTS)))
			if stI != http.StatusOK {
				t.Fatalf("restaged %s: expected 200, got %d", setName, stI)
			}
		}
		if n := len(logs.FilterMessage("http: learned dynamic request-body noise under --mock-noise-detection").All()); n != 3 {
			t.Fatalf("expected 1 Info notice per restaged set (3 total, proves per-set cache drop), got %d", n)
		}
	})

	t.Run("known_answer_uuid_incomplete_index_and_derived_lifetime_post_guards", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		optsOn := models.OutgoingOptions{MockNoiseDetection: true}

		// 1. Known server-answer UUID MUST be refused and never learned under --mock-noise-detection ON.
		const knownU = "550e8400-e29b-41d4-a716-446655440000"
		const liveU = "7c9e6679-7425-40de-944b-e07fc1f90ae7"
		mAns := makeExactHTTPMock("nd-known-ans", http.MethodGet, "api-a.local", "/v1/issue", "", "",
			fmt.Sprintf(`{"id":%q}`, knownU), t0)
		mUse := makeExactHTTPMock("nd-known-use", http.MethodPost, "api-a.local", "/v1/use", "application/json",
			fmt.Sprintf(`{"id":%q,"amount":10}`, knownU), `{"ok":true}`, t0.Add(time.Second))
		mmKnown := stageNoiseDetectMM(t, "test-nd-known", []*models.Mock{mAns, mUse}, t0)
		if st, _, _ := sendRawHTTPWithOpts(t, h, mmKnown, optsOn,
			makeRawHTTPRequest(http.MethodPost, "api-a.local", "/v1/use", "application/json",
				fmt.Sprintf(`{"id":%q,"amount":10}`, liveU))); st == http.StatusOK {
			t.Fatalf("known server-answer UUID must be refused under --mock-noise-detection ON, got 200")
		}
		if len(mmKnown.GetConsumedMocks()) != 0 || len(mUse.Spec.ReqBodyNoise) != 0 {
			t.Fatalf("refused known-UUID call must not consume or persist ReqBodyNoise")
		}

		// 2. Incomplete origin index (no SetRecordedAll) MUST NOT persist ReqBodyNoise.
		mInc := makeExactHTTPMock("nd-incomplete", http.MethodPost, "api-a.local", "/v1/inc", "application/json",
			fmt.Sprintf(`{"item":"book","ts":%q}`, recTS), `{"ok":true}`, t0)
		mmInc := stageExactTestMM(t, "test-nd-incomplete", []*models.Mock{mInc}, t0)
		stInc, _, _ := sendRawHTTPWithOpts(t, h, mmInc, optsOn,
			makeRawHTTPRequest(http.MethodPost, "api-a.local", "/v1/inc", "application/json",
				fmt.Sprintf(`{"item":"book","ts":%q}`, liveTS)))
		if stInc != http.StatusOK {
			t.Fatalf("incomplete-index call should still be served as unclear, got %d", stInc)
		}
		if got := consumedReqBodyNoiseByName(mmInc, "nd-incomplete"); len(got) != 0 {
			t.Fatalf("incomplete origin index must never persist ReqBodyNoise, got %v", got)
		}

		// 3. DeriveLifetime()-classified POST mock (ConsumeCursorSaturate + StatesLifetime)
		// must NOT be kept for repeats under --mock-noise-detection ON: 2nd POST -> 502.
		mPost := makeExactHTTPMock("nd-post-once", http.MethodPost, "api-a.local", "/v1/write", "application/json",
			fmt.Sprintf(`{"item":"book","ts":%q}`, recTS), `{"written":1}`, t0)
		mPost.Spec.Metadata[models.MetadataLifetimeKey] = "per-test"
		mPost.TestModeInfo.LifetimeDerived = false
		mPost.DeriveLifetime()
		mmPost := stageNoiseDetectMM(t, "test-nd-post-once", []*models.Mock{mPost}, t0)
		stP1, bP1, _ := sendRawHTTPWithOpts(t, h, mmPost, optsOn,
			makeRawHTTPRequest(http.MethodPost, "api-a.local", "/v1/write", "application/json",
				fmt.Sprintf(`{"item":"book","ts":%q}`, liveTS)))
		if stP1 != http.StatusOK || bP1 != `{"written":1}` {
			t.Fatalf("first DeriveLifetime POST must succeed: status=%d body=%q", stP1, bP1)
		}
		if stP2, _, _ := sendRawHTTPWithOpts(t, h, mmPost, optsOn,
			makeRawHTTPRequest(http.MethodPost, "api-a.local", "/v1/write", "application/json",
				fmt.Sprintf(`{"item":"book","ts":%q}`, liveTS))); stP2 == http.StatusOK {
			t.Fatalf("second unrecorded DeriveLifetime POST must be refused (502), got 200")
		}
	})
}
