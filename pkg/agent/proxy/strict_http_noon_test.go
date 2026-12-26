package proxy

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func makeNoonTestJWT(sub string, exp int64) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payB, _ := json.Marshal(map[string]any{"sub": sub, "exp": exp})
	pay := base64.RawURLEncoding.EncodeToString(payB)
	return "Bearer " + hdr + "." + pay + ".sig1234567890123"
}

func TestStrictHTTP_NoonOutsideWriteAndQueryRules(t *testing.T) {
	t0 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	newOutsideMM := func(t *testing.T, mocks []*models.Mock, label string) *MockManager {
		t.Helper()
		names := make([]string, 0, len(mocks))
		for _, m := range mocks {
			m.TestModeInfo.IsFiltered = false
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.LifetimeDerived = true
			m.TestModeInfo.Consume = models.ConsumeReuse
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
			names = append(names, m.Name)
		}
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(30 * time.Second), true })
		mm.ResetForReplaySession()
		wireRecordedAllForTest(mm, mocks)
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, models.BaseTime)
		mm.ServeExactPool(models.PoolKeyNone, names)
		return mm
	}

	t.Run("outside_write_login_headers_never_refuse_and_order_correctly", func(t *testing.T) {
		h := httpint.New(zap.NewNop())

		// 1. EKS IRSA ASIA + X-Amz-Security-Token recorded -> static AKIA live (no security token): MUST SERVE.
		mAWS := makeDynHTTPMock("ow-aws", http.MethodPost, "sts.amazonaws.com", "/v1/register",
			"application/json", `{"instance":"pod-a"}`, `{"ok":"aws"}`, t0.Add(time.Second))
		mAWS.Spec.HTTPReq.Header["Authorization"] = "AWS4-HMAC-SHA256 Credential=ASIAEXAMPLE123456789/20261225/us-east-1/sts/aws4_request, SignedHeaders=host;x-amz-date;x-amz-security-token, Signature=aaaaaaaaaaaaaaaa"
		mAWS.Spec.HTTPReq.Header["X-Amz-Security-Token"] = "IQoJb3JpZ2luX2VjEC0aCXVzLWVhc3QtMQ=="
		mmAWS := newOutsideMM(t, []*models.Mock{mAWS}, "aws")
		if st, b := sendRawHTTPWithHeaders(t, h, mmAWS, http.MethodPost, "sts.amazonaws.com", "/v1/register",
			"application/json", `{"instance":"pod-b"}`, map[string]string{
				"Authorization": "AWS4-HMAC-SHA256 Credential=AKIASTATIC9876543210/20261225/us-east-1/sts/aws4_request, SignedHeaders=host;x-amz-date, Signature=bbbbbbbbbbbbbbbb",
			}); st != http.StatusOK || b != `{"ok":"aws"}` {
			t.Fatalf("EKS ASIA+token -> static AKIA outside write must serve: status=%d body=%q", st, b)
		}

		// 2. Two JWT users outside a test: live bob picks bob first; live unknown charlie still serves (never refuses).
		mAlice := makeDynHTTPMock("ow-alice", http.MethodPost, "api.local", "/v1/jobs",
			"application/json", `{"job":"a"}`, `{"who":"alice"}`, t0.Add(time.Second))
		mAlice.Spec.HTTPReq.Header["Authorization"] = makeNoonTestJWT("alice", 1900000001)
		mBob := makeDynHTTPMock("ow-bob", http.MethodPost, "api.local", "/v1/jobs",
			"application/json", `{"job":"b"}`, `{"who":"bob"}`, t0.Add(2*time.Second))
		mBob.Spec.HTTPReq.Header["Authorization"] = makeNoonTestJWT("bob", 1900000001)
		mmJWT := newOutsideMM(t, []*models.Mock{mAlice, mBob}, "jwt")
		if st, b := sendRawHTTPWithHeaders(t, h, mmJWT, http.MethodPost, "api.local", "/v1/jobs",
			"application/json", `{"job":"live-b"}`, map[string]string{
				"Authorization": makeNoonTestJWT("bob", 1900000999),
			}); st != http.StatusOK || b != `{"who":"bob"}` {
			t.Fatalf("outside write JWT bob should rank bob first: status=%d body=%q", st, b)
		}
		if st, b := sendRawHTTPWithHeaders(t, h, mmJWT, http.MethodPost, "api.local", "/v1/jobs",
			"application/json", `{"job":"live-c"}`, map[string]string{
				"Authorization": makeNoonTestJWT("charlie", 1900000999),
			}); st != http.StatusOK {
			t.Fatalf("outside write JWT unseen charlie must serve (never refuse): status=%d body=%q", st, b)
		}
	})

	t.Run("outside_write_dynamic_path_and_non_json_body_receipt_fallback", func(t *testing.T) {
		h := httpint.New(zap.NewNop())

		// Eureka / Consul dynamic path segment (container host / random check id) with receipt body.
		mEureka := makeDynHTTPMock("ow-eureka", http.MethodPut, "eureka.local", "/eureka/apps/ORDERS/pod-7f8a9b-1111",
			"", "", "", t0.Add(time.Second))
		mmE := newOutsideMM(t, []*models.Mock{mEureka}, "eureka")
		if st, b := sendRawHTTPWithHeaders(t, h, mmE, http.MethodPut, "eureka.local", "/eureka/apps/ORDERS/pod-9c2d3e-2222",
			"", "", nil); st != http.StatusOK || b != "" {
			t.Fatalf("Eureka dynamic container path outside write must serve: status=%d body=%q", st, b)
		}

		// Non-JSON body (InfluxDB line protocol) outside write with receipt response.
		mInflux := makeDynHTTPMock("ow-influx", http.MethodPost, "influx.local", "/api/v2/write?bucket=app",
			"text/plain", "cpu,host=pod-1 usage=42.1 1766656800000000000\n", "", t0.Add(time.Second))
		mInflux.Spec.HTTPResp.StatusCode = http.StatusNoContent
		mmI := newOutsideMM(t, []*models.Mock{mInflux}, "influx")
		if st, b := sendRawHTTPWithHeaders(t, h, mmI, http.MethodPost, "influx.local", "/api/v2/write?bucket=app",
			"text/plain", "cpu,host=pod-2 usage=58.7 1766656830000000000\n", nil); st != http.StatusNoContent {
			t.Fatalf("InfluxDB line protocol outside write must serve 204: status=%d body=%q", st, b)
		}
	})

	t.Run("outside_write_ephemeral_port_cross_host_refusal_and_ci_rename", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		mPort := makeDynHTTPMock("ow-port", http.MethodPost, "127.0.0.1:49152", "/v1/audit",
			"application/json", `{"ev":"boot-1"}`, `{"ok":true}`, t0.Add(time.Second))
		mmPort := newOutsideMM(t, []*models.Mock{mPort}, "port")
		if st, b := sendRawHTTPWithHeaders(t, h, mmPort, http.MethodPost, "127.0.0.1:52011", "/v1/audit",
			"application/json", `{"ev":"boot-2"}`, nil); st != http.StatusOK || b != `{"ok":true}` {
			t.Fatalf("outside write ephemeral port change must serve: status=%d body=%q", st, b)
		}

		mBill := makeDynHTTPMock("ow-bill", http.MethodPost, "billing.local", "/v1/push",
			"application/json", `{"state":"open"}`, `{"svc":"billing"}`, t0.Add(time.Second))
		mAnal := makeDynHTTPMock("ow-anal", http.MethodPost, "analytics.local", "/v1/other",
			"application/json", `{"state":"open"}`, `{"svc":"analytics"}`, t0.Add(2*time.Second))
		mmHost := newOutsideMM(t, []*models.Mock{mBill, mAnal}, "host")
		if st, b := sendRawHTTPWithHeaders(t, h, mmHost, http.MethodPost, "analytics.local", "/v1/push",
			"application/json", `{"state":"closed"}`, nil); st != http.StatusBadGateway {
			t.Fatalf("known other host analytics.local must not take billing.local: status=%d body=%q", st, b)
		}
		if st, b := sendRawHTTPWithHeaders(t, h, mmHost, http.MethodPost, "ci-billing.local", "/v1/push",
			"application/json", `{"state":"closed"}`, nil); st != http.StatusOK || b != `{"svc":"billing"}` {
			t.Fatalf("unseen CI host rename must serve: status=%d body=%q", st, b)
		}
	})

	t.Run("repeated_query_shared_prefix_and_sort_csv_refused", func(t *testing.T) {
		replayNow := t0.Add(30 * time.Second)
		for _, tc := range []struct {
			name, recPath, livePath string
		}{
			{"user_42_to_43", "/users?id=user-17&id=user-42", "/users?id=user-17&id=user-43"},
			{"cust_8001_to_8002", "/customers?id=cust-8000&id=cust-8001", "/customers?id=cust-8000&id=cust-8002"},
		} {
			m := makeDynHTTPMock("mq-"+tc.name, http.MethodGet, "api.local", tc.recPath, "", "", `{"ok":1}`, t0)
			mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m}, replayNow, "")
			if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", tc.livePath, "", "", nil); st != http.StatusBadGateway {
				t.Fatalf("%s: status=%d body=%q, want 502 refused", tc.name, st, b)
			}
		}

		mSort := makeDynHTTPMock("m-sort", http.MethodGet, "api.local", "/products?sort=price,name", "", "", `{"sort":"pn"}`, t0)
		mFields := makeDynHTTPMock("m-fields", http.MethodGet, "api.local", "/products?fields=id,name", "", "", `{"fields":"in"}`, t0.Add(time.Second))
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{mSort, mFields}, replayNow, "")
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/products?sort=name,price", "", "", nil); st != http.StatusBadGateway {
			t.Fatalf("sort=price,name -> name,price must be refused: status=%d body=%q", st, b)
		}
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/products?fields=name,id", "", "", nil); st != http.StatusOK || b != `{"fields":"in"}` {
			t.Fatalf("fields=id,name -> name,id must be served: status=%d body=%q", st, b)
		}
	})
}

func TestStrictHTTP_NoonRow56SingleOutsideDayRefusedInsideTest(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 14, 20, 0, 0, time.UTC)
	sameDayNow := recAt.Add(2 * time.Minute)
	nextDayNow := recAt.Add(24 * time.Hour)

	newOutsideOnlyMM := func(t *testing.T, m *models.Mock, now time.Time) *MockManager {
		t.Helper()
		m.TestModeInfo.IsFiltered = false
		m.TestModeInfo.Lifetime = models.LifetimeSession
		m.TestModeInfo.LifetimeDerived = true
		m.TestModeInfo.Consume = models.ConsumeReuse
		m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		wireRecordedAllForTest(mm, []*models.Mock{m})
		mm.SetMocksWithWindow(nil, []*models.Mock{m}, models.BaseTime, now.Add(24*time.Hour))
		mm.ServeExactTest("tc-inside", nil)
		return mm
	}

	refuseCases := []struct {
		name, method, recPath, recBody, livePath, liveBody string
	}{
		{"get_day_query", http.MethodGet, "/door/day?d=2026-12-25", "", "/door/day?d=2026-12-24", ""},
		{"get_key_path", http.MethodGet, "/door/key/visits:2026-12-25", "", "/door/key/visits:2026-12-24", ""},
		{"get_time_query", http.MethodGet, "/door/time?at=14:20:00", "", "/door/time?at=10:20:00", ""},
		{"get_ts_query", http.MethodGet, "/door/ts?at=2026-12-25T14:20:00Z", "", "/door/ts?at=2026-12-25T10:20:00Z", ""},
		{"get_hour_query", http.MethodGet, "/door/hour?hour=14", "", "/door/hour?hour=10", ""},
		{"post_day_json", http.MethodPost, "/door/day", `{"day":"2026-12-25"}`, "/door/day", `{"day":"2026-12-24"}`},
		{"post_ts_json", http.MethodPost, "/door/ts", `{"ts":"2026-12-25T14:20:00Z"}`, "/door/ts", `{"ts":"2026-12-25T10:20:00Z"}`},
		{"post_hour_json", http.MethodPost, "/door/hour", `{"hour":"hour:14"}`, "/door/hour", `{"hour":"hour:10"}`},
	}

	for _, tc := range refuseCases {
		t.Run(tc.name, func(t *testing.T) {
			ct := ""
			if tc.recBody != "" {
				ct = "application/json"
			}
			m := makeDynHTTPMock("r56-"+tc.name, tc.method, "api.local", tc.recPath, ct, tc.recBody, `{"row":"rec"}`, recAt)
			mm := newOutsideOnlyMM(t, m, sameDayNow)
			h := httpint.New(zap.NewNop())
			if st, b := sendRawHTTPWithHeaders(t, h, mm, tc.method, "api.local", tc.livePath, ct, tc.liveBody, nil); st != http.StatusBadGateway {
				t.Fatalf("%s: status=%d body=%q, want 502 refused", tc.name, st, b)
			}
		})
	}

	t.Run("next_day_same_distance_outside_recording_still_served", func(t *testing.T) {
		m := makeDynHTTPMock("r56-ctrl", http.MethodGet, "api.local", "/door/day?d=2026-12-25", "", "", `{"row":"today"}`, recAt)
		mm := newOutsideOnlyMM(t, m, nextDayNow)
		h := httpint.New(zap.NewNop())
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/door/day?d=2026-12-26", "", "", nil); st != http.StatusOK || b != `{"row":"today"}` {
			t.Fatalf("next-day same-distance control must serve: status=%d body=%q", st, b)
		}
	})

	t.Run("row57_ts_prefix_in_path_and_query_own_test_served_while_wrong_hour_refused", func(t *testing.T) {
		mPath := makeDynHTTPMock("r57-path", http.MethodGet, "api.local", "/kv/ts:2026-12-25%2014:20:00", "", "", `{"row":"ts-path"}`, recAt)
		mQuery := makeDynHTTPMock("r57-query", http.MethodGet, "api.local", "/kv?k=ts:2026-12-25%2014:20:00", "", "", `{"row":"ts-query"}`, recAt.Add(time.Second))
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{mPath, mQuery}, nextDayNow, "")
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/kv/ts:2026-12-26%2014:20:00", "", "", nil); st != http.StatusOK || b != `{"row":"ts-path"}` {
			t.Fatalf("row57 ts:DATE HH:MM:SS path same distance: status=%d body=%q", st, b)
		}
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/kv?k=ts:2026-12-26%2014:20:00", "", "", nil); st != http.StatusOK || b != `{"row":"ts-query"}` {
			t.Fatalf("row57 ts:DATE HH:MM:SS query same distance: status=%d body=%q", st, b)
		}
		// Wrong hour (4 hours off) on same day must still be refused.
		mmBad, hBad, _ := runSingleOpenTestMM(t, []*models.Mock{
			makeDynHTTPMock("r57-bad", http.MethodGet, "api.local", "/kv/ts:2026-12-25%2014:20:00", "", "", `{"row":"ts-bad"}`, recAt),
		}, sameDayNow, "")
		if st, b := sendRawHTTPWithHeaders(t, hBad, mmBad, http.MethodGet, "api.local", "/kv/ts:2026-12-25%2010:20:00", "", "", nil); st != http.StatusBadGateway {
			t.Fatalf("row57 wrong hour must be refused: status=%d body=%q", st, b)
		}
	})
}

func TestStrictHTTP_NoonSharedLoginWallAndReadOrder(t *testing.T) {
	t0 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	makePerTestStateful := func(name, method, path, resp string, at time.Time, hdrs map[string]string) *models.Mock {
		m := makeDynHTTPMock(name, method, "api.local", path, "", "", resp, at)
		for k, v := range hdrs {
			m.Spec.HTTPReq.Header[k] = v
		}
		m.TestModeInfo.IsFiltered = true
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.TestModeInfo.LifetimeDerived = true
		m.TestModeInfo.Consume = models.ConsumeCursorSaturate
		m.Spec.Metadata["lifetime"] = models.MetadataLifetimePerTest
		return m
	}

	t.Run("overlapping_two_users_refused_with_header_name_not_value", func(t *testing.T) {
		mA := makePerTestStateful("lw-a", http.MethodGet, "/v1/me", `{"who":"alice"}`, t0.Add(2*time.Second), map[string]string{"Authorization": "Bearer opaque-token-alice-999"})
		mB := makePerTestStateful("lw-b", http.MethodGet, "/v1/me", `{"who":"bob"}`, t0.Add(4*time.Second), map[string]string{"Authorization": "Bearer opaque-token-bob-888"})
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-a", Start: t0, End: t0.Add(10 * time.Second)},
			{TestCase: "tc-b", Start: t0.Add(1 * time.Second), End: t0.Add(11 * time.Second)},
		})
		wireRecordedAllForTest(mm, []*models.Mock{mA, mB})
		mm.SetMocksWithWindow([]*models.Mock{mA}, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactTest("tc-a", []*models.Mock{mA})

		respText, report := httpMissSend(t, mm, string(makeRawReq(http.MethodGet, "api.local", "/v1/me", "", "", map[string]string{
			"Authorization": "Bearer opaque-token-bob-888",
		})))
		if respText != "" || report == nil {
			t.Fatalf("overlapping bob token on alice own mock: resp=%q report=%v, want 502 with report", respText, report)
		}
		joined := fmt.Sprintf("%+v", report)
		if !strings.Contains(strings.ToLower(joined), "authorization") {
			t.Fatalf("refusal report must name authorization header, got %s", joined)
		}
		if strings.Contains(joined, "opaque-token-bob-888") || strings.Contains(joined, "opaque-token-alice-999") {
			t.Fatalf("refusal report must NEVER leak token value: %s", joined)
		}
	})

	t.Run("renew_mid_in_test_token_renewal_counts_up_2_3_4", func(t *testing.T) {
		// INBOX 06:10 guard: test 5 records GET /orders/5 three times (T1->2, T2->3, T2->4).
		// Replay sends T1 throughout -> MUST return 2, 3, 4 (Tier 2 renewal beats Tier 3 repeat).
		m1 := makePerTestStateful("rm-1", http.MethodGet, "/orders/5", `{"n":2}`, t0.Add(51*time.Second), map[string]string{"Authorization": "Bearer tok-old-v1"})
		m2 := makePerTestStateful("rm-2", http.MethodGet, "/orders/5", `{"n":3}`, t0.Add(52*time.Second), map[string]string{"Authorization": "Bearer tok-new-v2"})
		m3 := makePerTestStateful("rm-3", http.MethodGet, "/orders/5", `{"n":4}`, t0.Add(53*time.Second), map[string]string{"Authorization": "Bearer tok-new-v2"})
		own5 := []*models.Mock{m1, m2, m3}
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-5", Start: t0.Add(50 * time.Second), End: t0.Add(60 * time.Second)},
		})
		wireRecordedAllForTest(mm, own5)
		mm.SetMocksWithWindow(own5, nil, models.BaseTime, t0.Add(time.Hour))
		mm.SetMocksWithWindow(own5, nil, t0.Add(50*time.Second), t0.Add(60*time.Second))
		h := httpint.New(zap.NewNop())

		for idx, want := range []string{`{"n":2}`, `{"n":3}`, `{"n":4}`} {
			st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/orders/5", "", "", map[string]string{
				"Authorization": "Bearer tok-old-v1",
			})
			if st != http.StatusOK || b != want {
				t.Fatalf("renew.mid call %d: status=%d body=%q, want 200 %s", idx+1, st, b, want)
			}
		}
	})

	t.Run("b3_repeat_never_returns_other_users_answer_all_three_forms", func(t *testing.T) {
		forms := []struct {
			name   string
			header string
			valA   string
			valB   string
		}{
			{"authorization", "Authorization", "Bearer opaque-user-A", "Bearer opaque-user-B"},
			{"cookie", "Cookie", "sid=user-A; _ga=GA1.1", "sid=user-B; _ga=GA1.2"},
			{"x_tenant", "X-Tenant", "tenant-alpha", "tenant-beta"},
		}
		for _, f := range forms {
			t.Run(f.name, func(t *testing.T) {
				mA := makePerTestStateful("b3-a-"+f.name, http.MethodGet, "/orders/5", `{"user":"A"}`, t0.Add(2*time.Second), map[string]string{f.header: f.valA})
				mB := makePerTestStateful("b3-b-"+f.name, http.MethodGet, "/orders/5", `{"user":"B"}`, t0.Add(22*time.Second), map[string]string{f.header: f.valB})
				// Stage mB as session/cross-test visible mock alongside tc-1's own mA.
				mB.TestModeInfo.IsFiltered = false
				mB.TestModeInfo.Lifetime = models.LifetimeSession
				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.ResetForReplaySession()
				mm.ArmSetFence()
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "tc-1", Start: t0, End: t0.Add(10 * time.Second)},
					{TestCase: "tc-2", Start: t0.Add(20 * time.Second), End: t0.Add(30 * time.Second)},
				})
				wireRecordedAllForTest(mm, []*models.Mock{mA, mB})
				mm.SetMocksWithWindow([]*models.Mock{mA}, []*models.Mock{mB}, t0, t0.Add(10*time.Second))
				h := httpint.New(zap.NewNop())

				// Live sends user A TWICE (changing analytics cookie on call 2 for cookie form).
				liveVal1 := f.valA
				liveVal2 := f.valA
				if f.name == "cookie" {
					liveVal2 = "sid=user-A; _ga=GA1.999; AWSALB=lb-new"
				}
				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/orders/5", "", "", map[string]string{f.header: liveVal1}); st != http.StatusOK || b != `{"user":"A"}` {
					t.Fatalf("%s call 1: status=%d body=%q, want 200 user A", f.name, st, b)
				}
				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/orders/5", "", "", map[string]string{f.header: liveVal2}); st != http.StatusOK || b != `{"user":"A"}` {
					t.Fatalf("%s call 2 (repeat) must return A, NEVER B: status=%d body=%q", f.name, st, b)
				}
			})
		}
	})

	t.Run("two_users_B_A_in_one_test_B_repeats_own_not_A", func(t *testing.T) {
		// JWT sub=bob and sub=alice in ONE test -> replay B, B, A MUST return B, B, A.
		mB := makePerTestStateful("ba-b", http.MethodGet, "/orders/9", `{"who":"B"}`, t0.Add(2*time.Second), map[string]string{"Authorization": makeNoonTestJWT("bob", 1900000001)})
		mA := makePerTestStateful("ba-a", http.MethodGet, "/orders/9", `{"who":"A"}`, t0.Add(3*time.Second), map[string]string{"Authorization": makeNoonTestJWT("alice", 1900000001)})
		own := []*models.Mock{mB, mA}
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-ba", Start: t0, End: t0.Add(10 * time.Second)},
		})
		wireRecordedAllForTest(mm, own)
		mm.SetMocksWithWindow(own, nil, t0, t0.Add(10*time.Second))
		h := httpint.New(zap.NewNop())

		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/orders/9", "", "", map[string]string{"Authorization": makeNoonTestJWT("bob", 1900000001)}); st != http.StatusOK || b != `{"who":"B"}` {
			t.Fatalf("B call 1: status=%d body=%q", st, b)
		}
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/orders/9", "", "", map[string]string{"Authorization": makeNoonTestJWT("bob", 1900000001)}); st != http.StatusOK || b != `{"who":"B"}` {
			t.Fatalf("B call 2 (repeat) must return B, NOT A: status=%d body=%q", st, b)
		}
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/orders/9", "", "", map[string]string{"Authorization": makeNoonTestJWT("alice", 1900000001)}); st != http.StatusOK || b != `{"who":"A"}` {
			t.Fatalf("A call 3: status=%d body=%q", st, b)
		}
	})

	t.Run("polling_counter_and_mid_test_cookie_renewal_and_write_no_repeat", func(t *testing.T) {
		// Polling /status: pending, pending, done with same login -> served in recorded order.
		p1 := makePerTestStateful("poll-1", http.MethodGet, "/status", `{"s":"pending-1"}`, t0.Add(1*time.Second), map[string]string{"Cookie": "sid=s1; _ga=1"})
		p2 := makePerTestStateful("poll-2", http.MethodGet, "/status", `{"s":"pending-2"}`, t0.Add(2*time.Second), map[string]string{"Cookie": "sid=s1; _ga=2"})
		p3 := makePerTestStateful("poll-3", http.MethodGet, "/status", `{"s":"done"}`, t0.Add(3*time.Second), map[string]string{"Cookie": "sid=s1; _ga=3"})
		// Session cookie renewed mid-test: call 1 old cookie, call 2 new cookie -> each gets its own answer.
		c1 := makePerTestStateful("ck-1", http.MethodGet, "/profile", `{"v":"old-sess"}`, t0.Add(4*time.Second), map[string]string{"Cookie": "sid=old-1; AWSALB=a"})
		c2 := makePerTestStateful("ck-2", http.MethodGet, "/profile", `{"v":"new-sess"}`, t0.Add(5*time.Second), map[string]string{"Cookie": "sid=new-2; AWSALB=b"})
		// Write once -> 2nd write refused (no Tier 3 repeat for writes).
		w1 := makePerTestStateful("wr-1", http.MethodPost, "/charge", `{"charged":1}`, t0.Add(6*time.Second), map[string]string{"Authorization": "Bearer pay-tok"})
		all := []*models.Mock{p1, p2, p3, c1, c2, w1}

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-mix", Start: t0, End: t0.Add(10 * time.Second)},
		})
		wireRecordedAllForTest(mm, all)
		mm.SetMocksWithWindow(all, nil, t0, t0.Add(10*time.Second))
		h := httpint.New(zap.NewNop())

		for i, want := range []string{`{"s":"pending-1"}`, `{"s":"pending-2"}`, `{"s":"done"}`} {
			st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/status", "", "", map[string]string{"Cookie": "sid=s1; _ga=99"})
			if st != http.StatusOK || b != want {
				t.Fatalf("polling call %d: status=%d body=%q, want 200 %s", i+1, st, b, want)
			}
		}
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/profile", "", "", map[string]string{"Cookie": "sid=old-1; AWSALB=z"}); st != http.StatusOK || b != `{"v":"old-sess"}` {
			t.Fatalf("mid-test cookie 1: status=%d body=%q", st, b)
		}
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/profile", "", "", map[string]string{"Cookie": "sid=new-2; AWSALB=z"}); st != http.StatusOK || b != `{"v":"new-sess"}` {
			t.Fatalf("mid-test cookie 2: status=%d body=%q", st, b)
		}
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/charge", "", "", map[string]string{"Authorization": "Bearer pay-tok"}); st != http.StatusOK || b != `{"charged":1}` {
			t.Fatalf("write call 1: status=%d body=%q", st, b)
		}
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/charge", "", "", map[string]string{"Authorization": "Bearer pay-tok"}); st != http.StatusBadGateway {
			t.Fatalf("write call 2 must be refused (no Tier 3 repeat): status=%d body=%q", st, b)
		}
	})

	t.Run("tenant_hard_wall_vs_unseen_ci_rename_and_fresh_jwt_rename", func(t *testing.T) {
		mAcme := makePerTestStateful("ten-acme", http.MethodGet, "/v1/items", `{"t":"acme"}`, t0.Add(2*time.Second), map[string]string{
			"X-Tenant":      "acme",
			"Authorization": makeNoonTestJWT("alice", 1900000001),
		})
		mGlobex := makePerTestStateful("ten-globex", http.MethodGet, "/v1/other", `{"t":"globex"}`, t0.Add(12*time.Second), map[string]string{
			"X-Tenant": "globex",
		})
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-acme", Start: t0, End: t0.Add(10 * time.Second)},
			{TestCase: "tc-globex", Start: t0.Add(11 * time.Second), End: t0.Add(20 * time.Second)},
		})
		wireRecordedAllForTest(mm, []*models.Mock{mAcme, mGlobex})
		mm.SetMocksWithWindow([]*models.Mock{mAcme}, nil, t0, t0.Add(10*time.Second))
		h := httpint.New(zap.NewNop())

		// Known other tenant globex -> refused naming x-tenant.
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/v1/items", "", "", map[string]string{
			"X-Tenant":      "globex",
			"Authorization": makeNoonTestJWT("alice", 1900000001),
		}); st != http.StatusBadGateway {
			t.Fatalf("known other tenant globex must be refused: status=%d body=%q", st, b)
		}
		// Unseen CI tenant rename + fresh unseen JWT sub=ci-bot -> served (INBOX 05:34 #1 & 06:07 #3).
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/v1/items", "", "", map[string]string{
			"X-Tenant":      "acme_ci",
			"Authorization": makeNoonTestJWT("ci-bot", 1900000999),
		}); st != http.StatusOK || b != `{"t":"acme"}` {
			t.Fatalf("unseen CI tenant + unseen JWT rename must serve: status=%d body=%q", st, b)
		}
	})
}
