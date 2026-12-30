package proxy

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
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

	t.Run("outside_write_login_headers_order_and_refuse_distinct_users", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		sigA := strings.Repeat("a", 64)
		sigB := strings.Repeat("b", 64)

		// 1. EKS IRSA ASIA + X-Amz-Security-Token recorded -> static AKIA live (same region/service): MUST SERVE.
		mAWS := makeDynHTTPMock("ow-aws", http.MethodPost, "sts.amazonaws.com", "/v1/register",
			"application/json", `{"instance":"pod-a"}`, `{"ok":"aws"}`, t0.Add(time.Second))
		mAWS.Spec.HTTPReq.Header["Authorization"] = "AWS4-HMAC-SHA256 Credential=ASIAEXAMPLE123456789/20261225/us-east-1/sts/aws4_request, SignedHeaders=host;x-amz-date;x-amz-security-token, Signature=" + sigA
		mAWS.Spec.HTTPReq.Header["X-Amz-Security-Token"] = "IQoJb3JpZ2luX2VjEC0aCXVzLWVhc3QtMQ=="
		mmAWS := newOutsideMM(t, []*models.Mock{mAWS}, "aws")
		if st, b := sendRawHTTPWithHeaders(t, h, mmAWS, http.MethodPost, "sts.amazonaws.com", "/v1/register",
			"application/json", `{"instance":"pod-b"}`, map[string]string{
				"Authorization": "AWS4-HMAC-SHA256 Credential=AKIASTATIC9876543210/20261225/us-east-1/sts/aws4_request, SignedHeaders=host;x-amz-date, Signature=" + sigB,
			}); st != http.StatusOK || b != `{"ok":"aws"}` {
			t.Fatalf("EKS ASIA+token -> static AKIA outside write must serve: status=%d body=%q", st, b)
		}

		// 1b. Static AWS AKIA start write under unseen CI AKIA (single recorded login): MUST SERVE;
		// once the recorded static AKIA has been seen live, a distinct static AKIA MUST REFUSE.
		mStaticAWS := makeDynHTTPMock("ow-aws-static", http.MethodPost, "sts.amazonaws.com", "/v1/register",
			"application/json", `{"instance":"pod-a"}`, `{"ok":"aws-static"}`, t0.Add(time.Second))
		mStaticAWS.Spec.HTTPReq.Header["Authorization"] = "AWS4-HMAC-SHA256 Credential=AKIAFIRSTUSER1234567/20261225/us-east-1/sts/aws4_request, SignedHeaders=host;x-amz-date, Signature=" + sigA
		mmStaticAWS := newOutsideMM(t, []*models.Mock{mStaticAWS}, "aws-static")
		if st, b := sendRawHTTPWithHeaders(t, h, mmStaticAWS, http.MethodPost, "sts.amazonaws.com", "/v1/register",
			"application/json", `{"instance":"pod-b"}`, map[string]string{
				"Authorization": "AWS4-HMAC-SHA256 Credential=AKIASECONDUSER765432/20261225/us-east-1/sts/aws4_request, SignedHeaders=host;x-amz-date, Signature=" + sigB,
			}); st != http.StatusOK || b != `{"ok":"aws-static"}` {
			t.Fatalf("unseen CI static AKIA on single-login route must serve (200): status=%d body=%q", st, b)
		}
		mStaticAWSPing := makeDynHTTPMock("ow-aws-static-ping", http.MethodGet, "sts.amazonaws.com", "/v1/whoami",
			"", "", `{"who":"first"}`, t0.Add(2*time.Second))
		mStaticAWSPing.Spec.HTTPReq.Header["Authorization"] = "AWS4-HMAC-SHA256 Credential=AKIAFIRSTUSER1234567/20261225/us-east-1/sts/aws4_request, SignedHeaders=host;x-amz-date, Signature=" + sigA
		mmStaticAWSTwo := newOutsideMM(t, []*models.Mock{mStaticAWS, mStaticAWSPing}, "aws-static-two")
		if st, _ := sendRawHTTPWithHeaders(t, h, mmStaticAWSTwo, http.MethodGet, "sts.amazonaws.com", "/v1/whoami",
			"", "", map[string]string{
				"Authorization": "AWS4-HMAC-SHA256 Credential=AKIAFIRSTUSER1234567/20261225/us-east-1/sts/aws4_request, SignedHeaders=host;x-amz-date, Signature=" + sigA,
			}); st != http.StatusOK {
			t.Fatalf("first static AKIA whoami setup call failed: status=%d", st)
		}
		if st, b := sendRawHTTPWithHeaders(t, h, mmStaticAWSTwo, http.MethodPost, "sts.amazonaws.com", "/v1/register",
			"application/json", `{"instance":"pod-b"}`, map[string]string{
				"Authorization": "AWS4-HMAC-SHA256 Credential=AKIASECONDUSER765432/20261225/us-east-1/sts/aws4_request, SignedHeaders=host;x-amz-date, Signature=" + sigB,
			}); st != http.StatusBadGateway {
			t.Fatalf("distinct static AKIA after recorded AKIA seen live must be refused: status=%d body=%q", st, b)
		}

		// 2. Two JWT users outside a test: live bob picks bob first; distinct JWT sub charlie must be refused.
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
			}); st != http.StatusBadGateway {
			t.Fatalf("outside write JWT distinct user charlie must be refused: status=%d body=%q", st, b)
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

	// Outside writes and reads that carry LifetimePerTest on disk (as in
	// door.tgz) must still be vetoed by outsideToInsideClockMismatch when
	// recorded outside every test window.
	t.Run("outside_lifetime_per_test_write_and_time_read_vetoed", func(t *testing.T) {
		r56At := time.Date(2026, 12, 26, 0, 7, 4, 0, time.UTC)
		r56Now := time.Date(2026, 12, 26, 1, 48, 6, 0, time.UTC)
		mWrite := makeDynHTTPMock("r56-pt-write", http.MethodPost, "api.local", "/d_write", "application/json", `{"at":"2026-12-25"}`, `{"row":"n-1"}`, r56At)
		mWrite.TestModeInfo.IsFiltered = true
		mWrite.TestModeInfo.Lifetime = models.LifetimePerTest
		mRead := makeDynHTTPMock("r56-pt-time", http.MethodGet, "api.local", "/d_time?at=2026-12-25%2000%3A07%3A04", "", "", `{"row":"n-1"}`, r56At)
		mRead.TestModeInfo.IsFiltered = true
		mRead.TestModeInfo.Lifetime = models.LifetimePerTest

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return r56Now, true })
		mm.SetMocksWithWindow([]*models.Mock{mWrite, mRead}, nil, models.BaseTime, r56At.Add(time.Hour))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-open", Start: r56At.Add(10 * time.Minute), End: r56At.Add(20 * time.Minute)},
		})
		mm.ServeExactTest("tc-open", nil)
		mm.ServeExactWorker([]string{mWrite.Name, mRead.Name})
		h := httpint.New(zap.NewNop())

		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/d_write", "application/json", `{"at":"2026-12-26"}`, nil); st != http.StatusBadGateway {
			t.Fatalf("outside LifetimePerTest write asked for today must refuse: status=%d body=%q", st, b)
		}
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/d_time?at=2026-12-26%2001%3A48%3A06", "", "", nil); st != http.StatusBadGateway {
			t.Fatalf("outside LifetimePerTest time read asked for today must refuse: status=%d body=%q", st, b)
		}
	})

	// Row 75 / prbatch 07:18 negative forms: standalone day=26, month=12, y=1080
	// are NOT calendar dates and must be refused on both read and write.
	t.Run("standalone_key_eq_number_not_a_day_refused_read_and_write", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			rec  string
			live string
		}{
			{"day_alone", "day=25", "day=26"},
			{"month_alone", "month=11", "month=12"},
			{"y_dimension", "y=720", "y=1080"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mRead := makeDynHTTPMock("r75-r-"+tc.name, http.MethodGet, "api.local", "/forms?day="+strings.ReplaceAll(tc.rec, "=", "%3D"), "", "", `{"row":"rec"}`, recAt)
				mmR := newOutsideOnlyMM(t, mRead, nextDayNow)
				h := httpint.New(zap.NewNop())
				if st, b := sendRawHTTPWithHeaders(t, h, mmR, http.MethodGet, "api.local", "/forms?day="+strings.ReplaceAll(tc.live, "=", "%3D"), "", "", nil); st != http.StatusBadGateway {
					t.Fatalf("read %s (%s->%s) must refuse: status=%d body=%q", tc.name, tc.rec, tc.live, st, b)
				}
				mWrite := makeDynHTTPMock("r75-w-"+tc.name, http.MethodPost, "api.local", "/forms", "application/json", fmt.Sprintf(`{"day":%q}`, tc.rec), `{"row":"rec"}`, recAt)
				mmW := newOutsideOnlyMM(t, mWrite, nextDayNow)
				if st, b := sendRawHTTPWithHeaders(t, h, mmW, http.MethodPost, "api.local", "/forms", "application/json", fmt.Sprintf(`{"day":%q}`, tc.live), nil); st != http.StatusBadGateway {
					t.Fatalf("write %s (%s->%s) must refuse: status=%d body=%q", tc.name, tc.rec, tc.live, st, b)
				}
			})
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

	t.Run("renew_overlap_map_concurrent_20_tests_get_own_post_renewal_answers", func(t *testing.T) {
		const total = 20
		all := make([]*models.Mock, 0, total)
		windows := make([]models.TestWindow, 0, total)
		for i := 1; i <= total; i++ {
			start := t0.Add(time.Duration(i-1) * 200 * time.Millisecond)
			end := start.Add(1000 * time.Millisecond)
			windows = append(windows, models.TestWindow{
				TestCase: fmt.Sprintf("tc-%02d", i),
				Start:    start,
				End:      end,
			})
			tok := "Bearer tok-overlap-v1"
			if i > 10 {
				tok = "Bearer tok-overlap-v2"
			}
			at := start.Add(100 * time.Millisecond)
			resp := fmt.Sprintf(`{"login":"ann","path":"/me","count":%d}`, 10+i)
			m := makePerTestStateful(fmt.Sprintf("ov-%02d", i), http.MethodGet, "/me", resp, at, map[string]string{
				"Authorization": tok,
			})
			all = append(all, m)
		}

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedRecordedWindows(windows)
		wireRecordedAllForTest(mm, all)
		mm.SetMocksWithWindow(all, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactPool("-", nil)
		h := httpint.New(zap.NewNop())

		for i := 1; i <= total; i++ {
			w := windows[i-1]
			var shared []*models.Mock
			for _, m := range all {
				at := m.Spec.ReqTimestampMock
				if !at.Before(w.Start) && !at.After(w.End) {
					shared = append(shared, m)
				}
			}
			mm.ServeExactTestConcurrent(w.TestCase, nil, shared)
			want := fmt.Sprintf(`{"login":"ann","path":"/me","count":%d}`, 10+i)
			st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/me", "", "", map[string]string{
				"Authorization": "Bearer tok-overlap-v1",
			})
			if st != http.StatusOK || b != want {
				t.Fatalf("renew.overlap test %d (%s): status=%d body=%q, want 200 %s", i, w.TestCase, st, b, want)
			}
		}
	})

	t.Run("overlapping_two_users_concurrent_shared_still_refused", func(t *testing.T) {
		mA := makePerTestStateful("ov2-a", http.MethodGet, "/me", `{"who":"alice"}`, t0.Add(100*time.Millisecond), map[string]string{
			"Authorization": "Bearer tok-user-alice",
		})
		mB := makePerTestStateful("ov2-b", http.MethodGet, "/me", `{"who":"bob"}`, t0.Add(300*time.Millisecond), map[string]string{
			"Authorization": "Bearer tok-user-bob",
		})
		all := []*models.Mock{mA, mB}
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-a", Start: t0, End: t0.Add(1 * time.Second)},
			{TestCase: "tc-b", Start: t0.Add(200 * time.Millisecond), End: t0.Add(1200 * time.Millisecond)},
		})
		wireRecordedAllForTest(mm, all)
		mm.SetMocksWithWindow(all, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactPool("-", nil)
		mm.ServeExactTestConcurrent("tc-a", nil, []*models.Mock{mA})
		h := httpint.New(zap.NewNop())

		// Live sends Bob's token while only Alice's concurrent mock is in view -> MUST refuse.
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/me", "", "", map[string]string{
			"Authorization": "Bearer tok-user-bob",
		}); st != http.StatusBadGateway {
			t.Fatalf("overlapping concurrent two-user must refuse Bob on Alice's mock: status=%d body=%q", st, b)
		}
	})

	t.Run("interleaved_alice_and_overlapping_bob_concurrent_refused", func(t *testing.T) {
		mA1 := makePerTestStateful("il-a1", http.MethodGet, "/me", `{"who":"alice-1"}`, t0.Add(200*time.Millisecond), map[string]string{
			"Authorization": "Bearer tok-il-alice",
		})
		mB1 := makePerTestStateful("il-b1", http.MethodGet, "/me", `{"who":"bob-1"}`, t0.Add(5200*time.Millisecond), map[string]string{
			"Authorization": "Bearer tok-il-bob",
		})
		mB2 := makePerTestStateful("il-b2", http.MethodGet, "/me", `{"who":"bob-2"}`, t0.Add(5600*time.Millisecond), map[string]string{
			"Authorization": "Bearer tok-il-bob",
		})
		mA2 := makePerTestStateful("il-a2", http.MethodGet, "/me", `{"who":"alice-2"}`, t0.Add(10200*time.Millisecond), map[string]string{
			"Authorization": "Bearer tok-il-alice",
		})
		all := []*models.Mock{mA1, mB1, mB2, mA2}
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: t0, End: t0.Add(1 * time.Second)},
			{TestCase: "tc-2", Start: t0.Add(5 * time.Second), End: t0.Add(6 * time.Second)},
			{TestCase: "tc-3", Start: t0.Add(5200 * time.Millisecond), End: t0.Add(6200 * time.Millisecond)},
			{TestCase: "tc-4", Start: t0.Add(10 * time.Second), End: t0.Add(11 * time.Second)},
		})
		wireRecordedAllForTest(mm, all)
		mm.SetMocksWithWindow(all, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactPool("-", nil)
		mm.ServeExactTestConcurrent("tc-2", nil, []*models.Mock{mB1, mB2})
		h := httpint.New(zap.NewNop())

		// Alice's token interleaves before and after Bob's overlapping tests -> MUST NOT get Bob's answer.
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/me", "", "", map[string]string{
			"Authorization": "Bearer tok-il-alice",
		}); st != http.StatusBadGateway {
			t.Fatalf("interleaved Alice on overlapping Bob concurrent view must refuse: status=%d body=%q", st, b)
		}
	})

	t.Run("concurrent_without_seeded_windows_fails_closed", func(t *testing.T) {
		mA := makePerTestStateful("nw-a", http.MethodGet, "/me", `{"who":"alice"}`, t0.Add(100*time.Millisecond), map[string]string{
			"Authorization": "Bearer tok-nw-alice",
		})
		mB := makePerTestStateful("nw-b", http.MethodGet, "/me", `{"who":"bob"}`, t0.Add(300*time.Millisecond), map[string]string{
			"Authorization": "Bearer tok-nw-bob",
		})
		all := []*models.Mock{mA, mB}
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		wireRecordedAllForTest(mm, all)
		mm.SetMocksWithWindow(all, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactPool("-", nil)
		mm.ServeExactTestConcurrent("tc-b", nil, []*models.Mock{mB})
		h := httpint.New(zap.NewNop())

		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/me", "", "", map[string]string{
			"Authorization": "Bearer tok-nw-alice",
		}); st != http.StatusBadGateway {
			t.Fatalf("concurrent view without seeded windows must refuse other token: status=%d body=%q", st, b)
		}
	})

	t.Run("renew_overlap_single_test_11_alone_gets_count_21", func(t *testing.T) {
		const total = 20
		all := make([]*models.Mock, 0, total)
		windows := make([]models.TestWindow, 0, total)
		for i := 1; i <= total; i++ {
			start := t0.Add(time.Duration(i-1) * 200 * time.Millisecond)
			end := start.Add(1000 * time.Millisecond)
			windows = append(windows, models.TestWindow{
				TestCase: fmt.Sprintf("tc-%02d", i),
				Start:    start,
				End:      end,
			})
			tok := "Bearer tok-ov11-v1"
			if i > 10 {
				tok = "Bearer tok-ov11-v2"
			}
			at := start.Add(100 * time.Millisecond)
			resp := fmt.Sprintf(`{"login":"ann","path":"/me","count":%d}`, 10+i)
			all = append(all, makePerTestStateful(fmt.Sprintf("ov11-%02d", i), http.MethodGet, "/me", resp, at, map[string]string{
				"Authorization": tok,
			}))
		}
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedRecordedWindows(windows)
		wireRecordedAllForTest(mm, all)
		mm.SetMocksWithWindow(all, nil, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactPool("-", nil)
		// Replay ONLY tc-11 with its post-renewal concurrent recordings.
		mm.ServeExactTestConcurrent("tc-11", nil, all[10:15])
		h := httpint.New(zap.NewNop())

		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/me", "", "", map[string]string{
			"Authorization": "Bearer tok-ov11-v1",
		}); st != http.StatusOK || b != `{"login":"ann","path":"/me","count":21}` {
			t.Fatalf("single-test replay of tc-11: status=%d body=%q, want 200 count 21", st, b)
		}
	})
}

func TestStrictHTTP_NoonWriteColumnVerdictsAndRedactedQueryGuard(t *testing.T) {
	t0 := time.Date(2026, 12, 25, 13, 0, 0, 0, time.UTC)
	now := t0.Add(15 * time.Minute)

	stageOwnWrites := func(t *testing.T, testID string, mocks []*models.Mock, inbound *models.TestRequest) *MockManager {
		t.Helper()
		for _, m := range mocks {
			m.TestModeInfo.IsFiltered = true
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.Consume = 0
		}
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		wireRecordedAllForTest(mm, mocks)
		mm.SetMocksWithWindow(mocks, nil, models.BaseTime, t0.Add(time.Hour))
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: testID, Start: t0.Add(-time.Second), End: t0.Add(time.Hour)}})
		mm.ServeExactTest(testID, mocks)
		if inbound != nil {
			p := &Proxy{logger: zap.NewNop()}
			p.setMockManager(mm)
			p.SetInboundTestRequest(inbound)
		}
		if opts := integrations.DynamicValOptions(mm, t0); opts.IndexIncomplete {
			t.Fatalf("stageOwnWrites(%s): expected complete origin index", testID)
		}
		return mm
	}

	t.Run("bulkphrase40_serves_all_40_in_recorded_order_and_refuses_inbound_and_under_floor", func(t *testing.T) {
		adj := []string{"Rustic", "Silver", "Velvet", "Copper", "Nordic", "Amber", "Linen", "Woven"}
		mat := []string{"Cedar", "Walnut", "Birch", "Maple", "Granite", "Bronze", "Bamboo", "Marble"}
		obj := []string{"Shelf", "Lamp", "Table", "Chair", "Mirror", "Cabinet", "Stool", "Bench"}

		recMocks := make([]*models.Mock, 0, 40)
		for i := 0; i < 40; i++ {
			phrase := fmt.Sprintf("%s %s %s", adj[i%len(adj)], mat[(i/len(adj))%len(mat)], obj[(i*3+1)%len(obj)])
			ts := t0.Add(time.Duration(i) * time.Millisecond)
			body := fmt.Sprintf(`{"body":%q,"made":%q}`, phrase, ts.Format(time.RFC3339Nano))
			resp := fmt.Sprintf(`{"value":"%d"}`, i+1)
			recMocks = append(recMocks, makeDynHTTPMock(fmt.Sprintf("bp-%d", i), http.MethodPost, "127.0.0.1:8097", "/events", "application/json", body, resp, ts))
		}
		mm := stageOwnWrites(t, "tc-bulkphrase40", recMocks, &models.TestRequest{
			Test:  "tc-bulkphrase40",
			Parts: []models.TestRequestPart{{Name: "url", Recorded: "/bulkphrase40", Sent: "/bulkphrase40"}},
		})
		h := httpint.New(zap.NewNop())

		liveAdj := []string{"Golden", "Mossy", "Cinder", "Pebble", "Cobalt", "Ivory", "Ochre", "Slate"}
		liveMat := []string{"Spruce", "Willow", "Alder", "Quartz", "Flint", "Teak", "Ash", "Poplar"}
		liveObj := []string{"Tray", "Frame", "Rack", "Box", "Bowl", "Stand", "Hook", "Ledger"}
		for i := 0; i < 40; i++ {
			phrase := fmt.Sprintf("%s %s %s", liveAdj[i%len(liveAdj)], liveMat[(i/len(liveAdj))%len(liveMat)], liveObj[(i*3+2)%len(liveObj)])
			liveTS := now.Add(time.Duration(i) * time.Millisecond)
			body := fmt.Sprintf(`{"body":%q,"made":%q}`, phrase, liveTS.Format(time.RFC3339Nano))
			raw := makeRawReq(http.MethodPost, "127.0.0.1:8097", "/events", "application/json", body, nil)
			want := fmt.Sprintf(`{"value":"%d"}`, i+1)
			st, b, _ := sendDynamicRawHTTP(t, h, mm, raw)
			if st != http.StatusOK || b != want {
				t.Fatalf("bulkphrase40 write %d: got %d %q, want 200 %s", i+1, st, b, want)
			}
		}

		// Negative 1: live phrase word that appeared in the open test's inbound
		// request must be refused.
		recInbound := make([]*models.Mock, 0, 8)
		for i := 0; i < 8; i++ {
			ts := t0.Add(time.Duration(i) * time.Millisecond)
			body := fmt.Sprintf(`{"body":"%s %s %s","made":%q}`, adj[i], mat[i], obj[i], ts.Format(time.RFC3339Nano))
			recInbound = append(recInbound, makeDynHTTPMock(fmt.Sprintf("bpin-%d", i), http.MethodPost, "127.0.0.1:8097", "/events", "application/json", body, `{"value":"1"}`, ts))
		}
		mmIn := stageOwnWrites(t, "tc-bulkphrase-in", recInbound, &models.TestRequest{
			Test:  "tc-bulkphrase-in",
			Parts: []models.TestRequestPart{{Name: "body", Recorded: `{"title":"Quartz"}`, Sent: `{"title":"Quartz"}`}},
		})
		rawIn := makeRawReq(http.MethodPost, "127.0.0.1:8097", "/events", "application/json", fmt.Sprintf(`{"body":"Golden Quartz Tray","made":%q}`, now.Format(time.RFC3339Nano)), nil)
		if st, b, _ := sendDynamicRawHTTP(t, h, mmIn, rawIn); st != http.StatusBadGateway {
			t.Fatalf("bulkphrase with inbound word must be refused: got %d %q", st, b)
		}

		// Negative 2: fewer than 6 recorded phrases must stay refused.
		recSmall := make([]*models.Mock, 0, 5)
		for i := 0; i < 5; i++ {
			ts := t0.Add(time.Duration(i) * time.Millisecond)
			body := fmt.Sprintf(`{"body":"%s %s %s","made":%q}`, adj[i], mat[i], obj[i], ts.Format(time.RFC3339Nano))
			recSmall = append(recSmall, makeDynHTTPMock(fmt.Sprintf("bpsm-%d", i), http.MethodPost, "127.0.0.1:8097", "/events", "application/json", body, `{"value":"1"}`, ts))
		}
		mmSmall := stageOwnWrites(t, "tc-bulkphrase-small", recSmall, &models.TestRequest{
			Test:  "tc-bulkphrase-small",
			Parts: []models.TestRequestPart{{Name: "url", Recorded: "/bulkphrase-small", Sent: "/bulkphrase-small"}},
		})
		rawSmall := makeRawReq(http.MethodPost, "127.0.0.1:8097", "/events", "application/json", fmt.Sprintf(`{"body":"Golden Spruce Tray","made":%q}`, now.Format(time.RFC3339Nano)), nil)
		if st, b, _ := sendDynamicRawHTTP(t, h, mmSmall, rawSmall); st != http.StatusBadGateway {
			t.Fatalf("bulkphrase with only 5 recordings must be refused: got %d %q", st, b)
		}

		// Negative 3: missing inbound request index must fail closed for generated phrases.
		mmNoIn := stageOwnWrites(t, "tc-bulkphrase-noin", recInbound, nil)
		rawNoIn := makeRawReq(http.MethodPost, "127.0.0.1:8097", "/events", "application/json", fmt.Sprintf(`{"body":"Golden Spruce Tray","made":%q}`, now.Format(time.RFC3339Nano)), nil)
		if st, b, _ := sendDynamicRawHTTP(t, h, mmNoIn, rawNoIn); st != http.StatusBadGateway {
			t.Fatalf("bulkphrase without inbound request index must fail closed: got %d %q", st, b)
		}
	})

	t.Run("bulkorderno40_and_bulkcontrol40_and_prefixed_codes_serve_40_of_40", func(t *testing.T) {
		h := httpint.New(zap.NewNop())

		// bulkorderno40: JSON numeric field order_no (6 digits) + timestamp.
		orderMocks := make([]*models.Mock, 0, 40)
		for i := 0; i < 40; i++ {
			ts := t0.Add(time.Duration(i) * time.Millisecond)
			body := fmt.Sprintf(`{"made":%q,"order_no":%d}`, ts.Format(time.RFC3339Nano), 410000+i*173)
			resp := fmt.Sprintf(`{"value":"%d"}`, 121+i)
			orderMocks = append(orderMocks, makeDynHTTPMock(fmt.Sprintf("bo-%d", i), http.MethodPost, "127.0.0.1:8097", "/events", "application/json", body, resp, ts))
		}
		mmOrder := stageOwnWrites(t, "tc-bulkorderno40", orderMocks, nil)
		for i := 0; i < 40; i++ {
			liveTS := now.Add(time.Duration(i) * time.Millisecond)
			body := fmt.Sprintf(`{"made":%q,"order_no":%d}`, liveTS.Format(time.RFC3339Nano), 720000+i*197)
			raw := makeRawReq(http.MethodPost, "127.0.0.1:8097", "/events", "application/json", body, nil)
			want := fmt.Sprintf(`{"value":"%d"}`, 121+i)
			st, b, _ := sendDynamicRawHTTP(t, h, mmOrder, raw)
			if st != http.StatusOK || b != want {
				t.Fatalf("bulkorderno40 write %d: got %d %q, want 200 %s", i+1, st, b, want)
			}
		}

		// bulkcontrol40: 6-letter lowercase random code in body.body + timestamp.
		alpha := "bcdfghjklmnpqrstvwxz"
		makeCode := func(seed int) string {
			buf := make([]byte, 6)
			v := seed
			for j := 0; j < 6; j++ {
				buf[j] = alpha[v%len(alpha)]
				v = v/len(alpha) + (j+3)*7
			}
			return string(buf)
		}
		ctrlMocks := make([]*models.Mock, 0, 40)
		for i := 0; i < 40; i++ {
			ts := t0.Add(time.Duration(i) * time.Millisecond)
			body := fmt.Sprintf(`{"body":%q,"made":%q}`, makeCode(100+i*13), ts.Format(time.RFC3339Nano))
			resp := fmt.Sprintf(`{"value":"%d"}`, 81+i)
			ctrlMocks = append(ctrlMocks, makeDynHTTPMock(fmt.Sprintf("bc-%d", i), http.MethodPost, "127.0.0.1:8097", "/events", "application/json", body, resp, ts))
		}
		mmCtrl := stageOwnWrites(t, "tc-bulkcontrol40", ctrlMocks, nil)
		for i := 0; i < 40; i++ {
			liveTS := now.Add(time.Duration(i) * time.Millisecond)
			body := fmt.Sprintf(`{"body":%q,"made":%q}`, makeCode(5000+i*19), liveTS.Format(time.RFC3339Nano))
			raw := makeRawReq(http.MethodPost, "127.0.0.1:8097", "/events", "application/json", body, nil)
			want := fmt.Sprintf(`{"value":"%d"}`, 81+i)
			st, b, _ := sendDynamicRawHTTP(t, h, mmCtrl, raw)
			if st != http.StatusOK || b != want {
				t.Fatalf("bulkcontrol40 write %d: got %d %q, want 200 %s", i+1, st, b, want)
			}
		}

		// Negative: non-code numeric field (amount) must NOT be excused by RandomCodeColumn.
		amtMocks := make([]*models.Mock, 0, 6)
		for i := 0; i < 6; i++ {
			ts := t0.Add(time.Duration(i) * time.Millisecond)
			body := fmt.Sprintf(`{"amount":%d,"made":%q}`, 410000+i*173, ts.Format(time.RFC3339Nano))
			amtMocks = append(amtMocks, makeDynHTTPMock(fmt.Sprintf("amt-%d", i), http.MethodPost, "127.0.0.1:8097", "/events", "application/json", body, `{"ok":1}`, ts))
		}
		mmAmt := stageOwnWrites(t, "tc-amount-refused", amtMocks, nil)
		rawAmt := makeRawReq(http.MethodPost, "127.0.0.1:8097", "/events", "application/json", fmt.Sprintf(`{"amount":720000,"made":%q}`, now.Format(time.RFC3339Nano)), nil)
		if st, b, _ := sendDynamicRawHTTP(t, h, mmAmt, rawAmt); st != http.StatusBadGateway {
			t.Fatalf("numeric amount field must stay refused: got %d %q", st, b)
		}
	})

	t.Run("redacted_query_secret_never_waives_unmarked_query_param_diff", func(t *testing.T) {
		httpint.SetURLRedaction(func(site httpint.URLRedactionSite, live string) (string, bool) {
			if site.Kind == httpint.URLRedactionQueryParam && site.Name == "api_secret" && live == "ga4_sec_123456" {
				return "REDACTED_GA4_SEC", true
			}
			return "", false
		})
		t.Cleanup(func() { httpint.SetURLRedaction(nil) })

		m := makeDynHTTPMock("ga4-rec", http.MethodPost, "www.google-analytics.com", "/mp/collect?measurement_id=G-SYNTH123&api_secret=REDACTED_GA4_SEC", "application/json", `{"client_id":"c1"}`, `{"ga4":"matched"}`, t0)
		m.Noise = []string{"^REDACTED_GA4_SEC$"}
		mm := stageOwnWrites(t, "tc-ga4", []*models.Mock{m}, nil)
		h := httpint.New(zap.NewNop())

		wrongRaw := makeRawReq(http.MethodPost, "www.google-analytics.com", "/mp/collect?measurement_id=G-WRONG999&api_secret=ga4_sec_123456", "application/json", `{"client_id":"c1"}`, nil)
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, wrongRaw); st != http.StatusBadGateway {
			t.Fatalf("wrong measurement_id with redacted api_secret must refuse (502): got %d %q", st, b)
		}
		rightRaw := makeRawReq(http.MethodPost, "www.google-analytics.com", "/mp/collect?measurement_id=G-SYNTH123&api_secret=ga4_sec_123456", "application/json", `{"client_id":"c1"}`, nil)
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, rightRaw); st != http.StatusOK || b != `{"ga4":"matched"}` {
			t.Fatalf("matching measurement_id with redacted api_secret must serve 200: got %d %q", st, b)
		}
	})

	t.Run("bulkfewlines_measured_count_text_serves_in_recorded_order_despite_equal_count", func(t *testing.T) {
		recCounts := []int{2, 5, 3, 7, 4, 6, 2, 8, 3, 5, 4, 6, 2, 7, 9, 3, 5, 4, 8, 6}
		liveCounts := []int{9, 8, 7, 6, 5, 4, 3, 2, 9, 8, 7, 6, 5, 4, 3, 2, 9, 8, 7, 6}
		recMocks := make([]*models.Mock, 0, len(recCounts))
		for i, c := range recCounts {
			ts := t0.Add(time.Duration(i) * time.Millisecond)
			body := fmt.Sprintf(`{"body":"synced %d lines from worker batch","made":%q}`, c, ts.Format(time.RFC3339Nano))
			resp := fmt.Sprintf(`{"value":"%d"}`, i+1)
			recMocks = append(recMocks, makeDynHTTPMock(fmt.Sprintf("bfl-%d", i), http.MethodPost, "127.0.0.1:8097", "/events", "application/json", body, resp, ts))
		}
		mm := stageOwnWrites(t, "tc-bulkfewlines", recMocks, &models.TestRequest{
			Test:  "tc-bulkfewlines",
			Parts: []models.TestRequestPart{{Name: "url", Recorded: "/bulkfewlines", Sent: "/bulkfewlines"}},
		})
		h := httpint.New(zap.NewNop())
		for i, c := range liveCounts {
			liveTS := now.Add(time.Duration(i) * time.Millisecond)
			body := fmt.Sprintf(`{"body":"synced %d lines from worker batch","made":%q}`, c, liveTS.Format(time.RFC3339Nano))
			raw := makeRawReq(http.MethodPost, "127.0.0.1:8097", "/events", "application/json", body, nil)
			want := fmt.Sprintf(`{"value":"%d"}`, i+1)
			st, b, _ := sendDynamicRawHTTP(t, h, mm, raw)
			if st != http.StatusOK || b != want {
				t.Fatalf("bulkfewlines write %d (count=%d): got %d %q, want 200 %s", i+1, c, st, b, want)
			}
		}
	})

	t.Run("standalone_bare_day_param_refused_in_query_and_form", func(t *testing.T) {
		recAt := now.Add(-24 * time.Hour)
		recDayNum := fmt.Sprintf("%d", recAt.UTC().Day())
		liveDayNum := fmt.Sprintf("%d", now.UTC().Day())
		if recDayNum == liveDayNum {
			recAt = now.Add(-48 * time.Hour)
			recDayNum = fmt.Sprintf("%d", recAt.UTC().Day())
		}
		h := httpint.New(zap.NewNop())

		// Query read: ?day=25 recorded outside test, live asks ?day=26 -> 502.
		mRead := makeDynHTTPMock("bare-day-read", http.MethodGet, "127.0.0.1:19090", "/g_http_day_other?day="+recDayNum, "", "", `{"row":"n0"}`, recAt)
		mRead.TestModeInfo.IsFiltered = true
		mRead.TestModeInfo.Lifetime = models.LifetimePerTest
		mmRead := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmRead.Close)
		mmRead.SetExactMatching(true)
		mmRead.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		mmRead.SetMocksWithWindow([]*models.Mock{mRead}, nil, models.BaseTime, recAt.Add(time.Hour))
		mmRead.SeedRecordedWindows([]models.TestWindow{{TestCase: "tc-bare-day-read", Start: recAt.Add(10 * time.Minute), End: recAt.Add(20 * time.Minute)}})
		mmRead.ServeExactTest("tc-bare-day-read", nil)
		mmRead.ServeExactWorker([]string{mRead.Name})
		rawRead := makeRawReq(http.MethodGet, "127.0.0.1:19090", "/g_http_day_other?day="+liveDayNum, "", "", nil)
		if st, b, _ := sendDynamicRawHTTP(t, h, mmRead, rawRead); st != http.StatusBadGateway {
			t.Fatalf("standalone query ?day=%s vs ?day=%s must refuse (502): got %d %q", recDayNum, liveDayNum, st, b)
		}

		// URL-encoded form write: day=25 recorded outside test, live posts day=26 -> 502.
		mWrite := makeDynHTTPMock("bare-day-write", http.MethodPost, "127.0.0.1:19090", "/g_http_day_other", "application/x-www-form-urlencoded", "day="+recDayNum, `{"row":"n0"}`, recAt)
		mWrite.TestModeInfo.IsFiltered = true
		mWrite.TestModeInfo.Lifetime = models.LifetimePerTest
		mmWrite := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmWrite.Close)
		mmWrite.SetExactMatching(true)
		mmWrite.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		mmWrite.SetMocksWithWindow([]*models.Mock{mWrite}, nil, models.BaseTime, recAt.Add(time.Hour))
		mmWrite.SeedRecordedWindows([]models.TestWindow{{TestCase: "tc-bare-day-write", Start: recAt.Add(10 * time.Minute), End: recAt.Add(20 * time.Minute)}})
		mmWrite.ServeExactTest("tc-bare-day-write", nil)
		mmWrite.ServeExactWorker([]string{mWrite.Name})
		rawWrite := makeRawReq(http.MethodPost, "127.0.0.1:19090", "/g_http_day_other", "application/x-www-form-urlencoded", "day="+liveDayNum, nil)
		if st, b, _ := sendDynamicRawHTTP(t, h, mmWrite, rawWrite); st != http.StatusBadGateway {
			t.Fatalf("standalone form day=%s vs day=%s must refuse (502): got %d %q", recDayNum, liveDayNum, st, b)
		}
	})

	t.Run("outside_to_inside_inbound_day_vetoed_even_on_next_day", func(t *testing.T) {
		recAt := now.Add(-24 * time.Hour)
		recDay := recAt.UTC().Format("2006-01-02")
		liveDay := now.UTC().Format("2006-01-02")
		h := httpint.New(zap.NewNop())

		m := makeDynHTTPMock("out-inbound-day", http.MethodGet, "127.0.0.1:19090", "/f_http_req?day="+recDay, "", "", `{"row":"n-1"}`, recAt)
		m.TestModeInfo.IsFiltered = true
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		mm.SetMocksWithWindow([]*models.Mock{m}, nil, models.BaseTime, recAt.Add(time.Hour))
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "tc-inbound-day", Start: recAt.Add(10 * time.Minute), End: recAt.Add(20 * time.Minute)}})
		mm.ServeExactTest("tc-inbound-day", nil)
		mm.ServeExactWorker([]string{m.Name})
		p := &Proxy{logger: zap.NewNop()}
		p.setMockManager(mm)
		p.SetInboundTestRequest(&models.TestRequest{
			Test: "tc-inbound-day",
			Parts: []models.TestRequestPart{{
				Name:     "url",
				Recorded: "/ask?row=http.one&at=" + recDay + "T20:00:00Z",
				Sent:     "/ask?row=http.one&at=" + liveDay + "T20:00:00Z",
			}},
		})
		raw := makeRawReq(http.MethodGet, "127.0.0.1:19090", "/f_http_req?day="+liveDay, "", "", nil)
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, raw); st != http.StatusBadGateway {
			t.Fatalf("outside mock must be vetoed when live day came from inbound test request: got %d %q", st, b)
		}

		// Offset (+05:30 crossing midnight into UTC prev day), epoch-sec, and epoch-ms inbound times.
		utcDay := now.UTC().Truncate(24 * time.Hour)
		t20UTC := utcDay.Add(20 * time.Hour)
		ist := time.FixedZone("IST", 5*3600+30*60)
		for _, tc := range []struct {
			name   string
			atSent string
		}{
			{"offset_next_local_day", t20UTC.In(ist).Format(time.RFC3339)},
			{"epoch_sec", fmt.Sprintf("%d", t20UTC.Unix())},
			{"epoch_ms", fmt.Sprintf("%d", t20UTC.UnixMilli())},
		} {
			t.Run(tc.name, func(t *testing.T) {
				m2 := makeDynHTTPMock("out-inbound-"+tc.name, http.MethodGet, "127.0.0.1:19090", "/f_http_req?day="+recDay, "", "", `{"row":"n-1"}`, recAt)
				m2.TestModeInfo.IsFiltered = true
				m2.TestModeInfo.Lifetime = models.LifetimePerTest
				mm2 := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm2.Close)
				mm2.SetExactMatching(true)
				mm2.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
				mm2.SetMocksWithWindow([]*models.Mock{m2}, nil, models.BaseTime, recAt.Add(time.Hour))
				mm2.SeedRecordedWindows([]models.TestWindow{{TestCase: "tc-in-" + tc.name, Start: recAt.Add(10 * time.Minute), End: recAt.Add(20 * time.Minute)}})
				mm2.ServeExactTest("tc-in-"+tc.name, nil)
				mm2.ServeExactWorker([]string{m2.Name})
				p2 := &Proxy{logger: zap.NewNop()}
				p2.setMockManager(mm2)
				p2.SetInboundTestRequest(&models.TestRequest{
					Test: "tc-in-" + tc.name,
					Parts: []models.TestRequestPart{{
						Name:     "url",
						Recorded: "/ask?row=http.one&at=" + tc.atSent,
						Sent:     "/ask?row=http.one&at=" + tc.atSent,
					}},
				})
				if st, b, _ := sendDynamicRawHTTP(t, h, mm2, raw); st != http.StatusBadGateway {
					t.Fatalf("%s: outside mock must be vetoed for inbound UTC day %s: got %d %q", tc.name, liveDay, st, b)
				}
			})
		}
	})

	t.Run("row74_mixed_exact_and_seg_bucket_equal_leaves_keep_recorded_order", func(t *testing.T) {
		recDay := now.UTC().Add(-24 * time.Hour)
		d0 := recDay.Format("2006-01-02")
		dm1 := recDay.Add(-24 * time.Hour).Format("2006-01-02")
		dm2 := recDay.Add(-48 * time.Hour).Format("2006-01-02")
		h := httpint.New(zap.NewNop())

		// Exercise both sides of the equalLeafIndexMinBucket=16 threshold:
		// 13 vs 14 outside reads (segBucket 16 vs 17), and 16 vs 17 recordings
		// on the same path (exactBucket 16 vs 17 so the two lists switch sides).
		for _, tc := range []struct {
			name        string
			outsideN    int
			samePathDup int
		}{
			{"out13_seg16", 13, 1},
			{"out14_seg17", 14, 1},
			{"same16_exact16", 0, 16},
			{"same17_exact17", 0, 17},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var outMocks []*models.Mock
				outNames := make([]string, 0, tc.outsideN)
				for i := 0; i < tc.outsideN; i++ {
					d := recDay.Add(time.Duration(i%7) * 24 * time.Hour).Format("2006-01-02")
					name := fmt.Sprintf("r74-%s-out-%d", tc.name, i)
					m := makeDynHTTPMock(name, http.MethodGet, "127.0.0.1:19090",
						fmt.Sprintf("/f_httppath_iso_r2_same_id_read_out/%s?request_id=00000000-0000-4000-8000-%012d", d, i+1),
						"", "", fmt.Sprintf(`{"row":"n%d"}`, i%7), recDay.Add(-10*time.Minute+time.Duration(i)*time.Millisecond))
					m.TestModeInfo.IsFiltered = true
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					outMocks = append(outMocks, m)
					outNames = append(outNames, name)
				}
				var ownMocks []*models.Mock
				for i := 0; i < tc.samePathDup; i++ {
					ownMocks = append(ownMocks, makeDynHTTPMock(fmt.Sprintf("r74-%s-own-0-%d", tc.name, i), http.MethodGet, "127.0.0.1:19090",
						fmt.Sprintf("/f_httppath_z_d3_same_id_read_in/%s?request_id=%s", d0, deterministicTestUUIDv4("r74-rec0-"+tc.name, i+1)),
						"", "", fmt.Sprintf(`{"row":"n0","i":%d}`, i), recDay.Add(time.Duration(i+1)*time.Millisecond)))
				}
				baseTS := recDay.Add(time.Duration(tc.samePathDup+1) * time.Millisecond)
				ownMocks = append(ownMocks,
					makeDynHTTPMock(fmt.Sprintf("r74-%s-own-1", tc.name), http.MethodGet, "127.0.0.1:19090",
						"/f_httppath_z_d3_same_id_read_in/"+dm1+"?request_id="+deterministicTestUUIDv4("r74-rec1-"+tc.name, 1),
						"", "", `{"row":"n-1"}`, baseTS),
					makeDynHTTPMock(fmt.Sprintf("r74-%s-own-2", tc.name), http.MethodGet, "127.0.0.1:19090",
						"/f_httppath_z_d3_same_id_read_in/"+dm2+"?request_id="+deterministicTestUUIDv4("r74-rec2-"+tc.name, 1),
						"", "", `{"row":"n-2"}`, baseTS.Add(time.Millisecond)),
				)
				allMocks := append(append([]*models.Mock(nil), outMocks...), ownMocks...)
				for _, m := range allMocks {
					m.TestModeInfo.IsFiltered = true
					m.TestModeInfo.Lifetime = models.LifetimePerTest
				}
				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
				wireRecordedAllForTest(mm, allMocks)
				mm.SetMocksWithWindow(allMocks, nil, models.BaseTime, recDay.Add(time.Hour))
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "tc-r74-" + tc.name, Start: recDay, End: recDay.Add(10 * time.Second)},
				})
				mm.ServeExactTest("tc-r74-"+tc.name, ownMocks)
				if len(outNames) > 0 {
					mm.ServeExactWorker(outNames)
				}
				p := &Proxy{logger: zap.NewNop()}
				p.setMockManager(mm)
				p.SetInboundTestRequest(&models.TestRequest{
					Test: "tc-r74-" + tc.name,
					Parts: []models.TestRequestPart{{
						Name:     "url",
						Recorded: "/ask?row=httppath.z.d3_same_id_read_in&at=" + d0 + "T20:00:00Z",
						Sent:     "/ask?row=httppath.z.d3_same_id_read_in&at=" + d0 + "T20:00:00Z",
					}},
				})

				for i := 0; i < tc.samePathDup; i++ {
					raw := makeRawReq(http.MethodGet, "127.0.0.1:19090", fmt.Sprintf("/f_httppath_z_d3_same_id_read_in/%s?request_id=%s", d0, deterministicTestUUIDv4("r74-live0-"+tc.name, i+1)), "", "", nil)
					st, b, _ := sendDynamicRawHTTP(t, h, mm, raw)
					if st != http.StatusOK || !strings.Contains(b, `"row":"n0"`) {
						t.Fatalf("%s call d0[%d]: got %d %q, want 200 n0", tc.name, i, st, b)
					}
				}
				for _, call := range []struct {
					day, uuid, want string
				}{
					{dm1, deterministicTestUUIDv4("r74-live1-"+tc.name, 1), `{"row":"n-1"}`},
					{dm2, deterministicTestUUIDv4("r74-live2-"+tc.name, 1), `{"row":"n-2"}`},
				} {
					raw := makeRawReq(http.MethodGet, "127.0.0.1:19090", "/f_httppath_z_d3_same_id_read_in/"+call.day+"?request_id="+call.uuid, "", "", nil)
					if st, b, _ := sendDynamicRawHTTP(t, h, mm, raw); st != http.StatusOK || b != call.want {
						t.Fatalf("%s day %s: got %d %q, want 200 %s", tc.name, call.day, st, b, call.want)
					}
				}
			})
		}
	})
}

func TestStrictHTTP_Row75_DateForms(t *testing.T) {
	now := time.Date(2026, 12, 26, 8, 30, 0, 0, time.UTC)
	recAt := now.Add(-24 * time.Hour)

	for _, proven := range []string{"0", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", proven)
			h := httpint.New(zap.NewNop())

			stageAndRun := func(t *testing.T, name string, mocks []*models.Mock, reqs []struct {
				method, target, ct, body string
				wantStatus               int
				wantBody                 string
			}) {
				t.Helper()
				for _, m := range mocks {
					m.TestModeInfo.IsFiltered = true
					m.TestModeInfo.Lifetime = models.LifetimePerTest
				}
				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
				wireRecordedAllForTest(mm, mocks)
				mm.SetMocksWithWindow(mocks, nil, models.BaseTime, recAt.Add(time.Hour))
				mm.SeedRecordedWindows([]models.TestWindow{{TestCase: name, Start: recAt, End: recAt.Add(10 * time.Second)}})
				mm.ServeExactTest(name, mocks)
				for i, r := range reqs {
					raw := makeRawReq(r.method, "127.0.0.1:19090", r.target, r.ct, r.body, nil)
					st, b, _ := sendDynamicRawHTTP(t, h, mm, raw)
					if st != r.wantStatus || (r.wantBody != "" && b != r.wantBody) {
						t.Fatalf("%s req[%d] %s %s: got %d %q, want %d %q", name, i, r.method, r.target, st, b, r.wantStatus, r.wantBody)
					}
				}
			}

			t.Run("partitioned_path_day_and_hour", func(t *testing.T) {
				mocks := []*models.Mock{
					makeDynHTTPMock("r75-p0", http.MethodGet, "127.0.0.1:19090", "/g_l2s/year=2026/month=12/day=25", "", "", `{"row":"n0"}`, recAt),
					makeDynHTTPMock("r75-p1", http.MethodGet, "127.0.0.1:19090", "/g_l2s/year=2026/month=12/day=24", "", "", `{"row":"n-1"}`, recAt.Add(time.Millisecond)),
					makeDynHTTPMock("r75-h0", http.MethodGet, "127.0.0.1:19090", "/g_s1sh/y=2026/m=12/d=25/h=8", "", "", `{"row":"h0"}`, recAt.Add(2*time.Millisecond)),
					makeDynHTTPMock("r75-h1", http.MethodGet, "127.0.0.1:19090", "/g_s1sh/y=2026/m=12/d=25/h=7", "", "", `{"row":"h-1"}`, recAt.Add(3*time.Millisecond)),
				}
				stageAndRun(t, "tc-r75-path", mocks, []struct {
					method, target, ct, body string
					wantStatus               int
					wantBody                 string
				}{
					{http.MethodGet, "/g_l2s/year=2026/month=12/day=26", "", "", http.StatusOK, `{"row":"n0"}`},
					{http.MethodGet, "/g_l2s/year=2026/month=12/day=25", "", "", http.StatusOK, `{"row":"n-1"}`},
					{http.MethodGet, "/g_s1sh/y=2026/m=12/d=26/h=8", "", "", http.StatusOK, `{"row":"h0"}`},
					{http.MethodGet, "/g_s1sh/y=2026/m=12/d=26/h=7", "", "", http.StatusOK, `{"row":"h-1"}`},
				})
			})

			t.Run("partitioned_query_and_form_day_and_hour", func(t *testing.T) {
				mocks := []*models.Mock{
					makeDynHTTPMock("r75-q0", http.MethodGet, "127.0.0.1:19090", "/g_l2a?year=2026&month=12&day=25", "", "", `{"row":"n0"}`, recAt),
					makeDynHTTPMock("r75-q1", http.MethodGet, "127.0.0.1:19090", "/g_l2a?year=2026&month=12&day=24", "", "", `{"row":"n-1"}`, recAt.Add(time.Millisecond)),
					makeDynHTTPMock("r75-f0", http.MethodPost, "127.0.0.1:19090", "/g_s1ah", "application/x-www-form-urlencoded", "y=2026&m=12&d=25&h=8", `{"row":"fh0"}`, recAt.Add(2*time.Millisecond)),
					makeDynHTTPMock("r75-f1", http.MethodPost, "127.0.0.1:19090", "/g_s1ah", "application/x-www-form-urlencoded", "y=2026&m=12&d=25&h=7", `{"row":"fh-1"}`, recAt.Add(3*time.Millisecond)),
					makeDynHTTPMock("r75-qs0", http.MethodGet, "127.0.0.1:19090", "/g_l2s_q?day=year%3D2026%2Fmonth%3D12%2Fday%3D25", "", "", `{"row":"qs0"}`, recAt.Add(4*time.Millisecond)),
					makeDynHTTPMock("r75-qs1", http.MethodGet, "127.0.0.1:19090", "/g_l2s_q?day=year%3D2026%2Fmonth%3D12%2Fday%3D24", "", "", `{"row":"qs-1"}`, recAt.Add(5*time.Millisecond)),
				}
				stageAndRun(t, "tc-r75-qf", mocks, []struct {
					method, target, ct, body string
					wantStatus               int
					wantBody                 string
				}{
					{http.MethodGet, "/g_l2a?year=2026&month=12&day=26", "", "", http.StatusOK, `{"row":"n0"}`},
					{http.MethodGet, "/g_l2a?year=2026&month=12&day=25", "", "", http.StatusOK, `{"row":"n-1"}`},
					{http.MethodPost, "/g_s1ah", "application/x-www-form-urlencoded", "y=2026&m=12&d=26&h=8", http.StatusOK, `{"row":"fh0"}`},
					{http.MethodPost, "/g_s1ah", "application/x-www-form-urlencoded", "y=2026&m=12&d=26&h=7", http.StatusOK, `{"row":"fh-1"}`},
					{http.MethodGet, "/g_l2s_q?day=year%3D2026%2Fmonth%3D12%2Fday%3D26", "", "", http.StatusOK, `{"row":"qs0"}`},
					{http.MethodGet, "/g_l2s_q?day=year%3D2026%2Fmonth%3D12%2Fday%3D25", "", "", http.StatusOK, `{"row":"qs-1"}`},
				})
			})

			t.Run("english_month_day_year_path_query_json", func(t *testing.T) {
				mocks := []*models.Mock{
					makeDynHTTPMock("r75-ns0", http.MethodGet, "127.0.0.1:19090", "/g_ns/Dec%2025%2C%202026", "", "", `{"row":"n0"}`, recAt),
					makeDynHTTPMock("r75-ns1", http.MethodGet, "127.0.0.1:19090", "/g_ns/Dec%2024%2C%202026", "", "", `{"row":"n-1"}`, recAt.Add(time.Millisecond)),
					makeDynHTTPMock("r75-nf0", http.MethodPost, "127.0.0.1:19090", "/g_nf", "application/json", `{"day":"December 25, 2026"}`, `{"row":"nf0"}`, recAt.Add(2*time.Millisecond)),
					makeDynHTTPMock("r75-nf1", http.MethodPost, "127.0.0.1:19090", "/g_nf", "application/json", `{"day":"December 24, 2026"}`, `{"row":"nf-1"}`, recAt.Add(3*time.Millisecond)),
				}
				stageAndRun(t, "tc-r75-named", mocks, []struct {
					method, target, ct, body string
					wantStatus               int
					wantBody                 string
				}{
					{http.MethodGet, "/g_ns/Dec%2026%2C%202026", "", "", http.StatusOK, `{"row":"n0"}`},
					{http.MethodGet, "/g_ns/Dec%2025%2C%202026", "", "", http.StatusOK, `{"row":"n-1"}`},
					{http.MethodPost, "/g_nf", "application/json", `{"day":"December 26, 2026"}`, http.StatusOK, `{"row":"nf0"}`},
					{http.MethodPost, "/g_nf", "application/json", `{"day":"December 25, 2026"}`, http.StatusOK, `{"row":"nf-1"}`},
				})
			})

			t.Run("far_future_dates_clock_distance_overrides_literal_overlap", func(t *testing.T) {
				mocks := []*models.Mock{
					makeDynHTTPMock("r75-far-p10", http.MethodGet, "127.0.0.1:19090", "/g_far_l2s/year=2027/month=01/day=04", "", "", `{"row":"n10"}`, recAt),
					makeDynHTTPMock("r75-far-p11", http.MethodGet, "127.0.0.1:19090", "/g_far_l2s/year=2027/month=01/day=05", "", "", `{"row":"n11"}`, recAt.Add(time.Millisecond)),
					makeDynHTTPMock("r75-far-q10", http.MethodGet, "127.0.0.1:19090", "/g_far_l2a?year=2027&month=01&day=04", "", "", `{"row":"q10"}`, recAt.Add(2*time.Millisecond)),
					makeDynHTTPMock("r75-far-q11", http.MethodGet, "127.0.0.1:19090", "/g_far_l2a?year=2027&month=01&day=05", "", "", `{"row":"q11"}`, recAt.Add(3*time.Millisecond)),
					makeDynHTTPMock("r75-far-ns10", http.MethodGet, "127.0.0.1:19090", "/g_far_ns?day=Jan+4%2C+2027", "", "", `{"row":"ns10"}`, recAt.Add(4*time.Millisecond)),
					makeDynHTTPMock("r75-far-ns11", http.MethodGet, "127.0.0.1:19090", "/g_far_ns?day=Jan+5%2C+2027", "", "", `{"row":"ns11"}`, recAt.Add(5*time.Millisecond)),
				}
				stageAndRun(t, "tc-r75-far", mocks, []struct {
					method, target, ct, body string
					wantStatus               int
					wantBody                 string
				}{
					{http.MethodGet, "/g_far_l2s/year=2027/month=01/day=05", "", "", http.StatusOK, `{"row":"n10"}`},
					{http.MethodGet, "/g_far_l2s/year=2027/month=01/day=06", "", "", http.StatusOK, `{"row":"n11"}`},
					{http.MethodGet, "/g_far_l2a?year=2027&month=01&day=05", "", "", http.StatusOK, `{"row":"q10"}`},
					{http.MethodGet, "/g_far_l2a?year=2027&month=01&day=06", "", "", http.StatusOK, `{"row":"q11"}`},
					{http.MethodGet, "/g_far_ns?day=Jan+5%2C+2027", "", "", http.StatusOK, `{"row":"ns10"}`},
					{http.MethodGet, "/g_far_ns?day=Jan+6%2C+2027", "", "", http.StatusOK, `{"row":"ns11"}`},
				})
			})

			t.Run("hourly_path_folder_cross_zone_overrides_literal_overlap", func(t *testing.T) {
				ist := time.FixedZone("IST", 5*3600+30*60)
				recIST := time.Date(2026, 12, 26, 2, 30, 15, 0, ist) // 2026-12-25 21:00:15 UTC
				nowUTC := time.Date(2026, 12, 26, 3, 24, 0, 0, time.UTC)
				mocks := []*models.Mock{
					makeDynHTTPMock("hr-loc-0", http.MethodGet, "127.0.0.1:19090", "/hour3/2026/12/26/00", "", "", `{"row":"nr-1"}`, recIST),
					makeDynHTTPMock("hr-loc-1", http.MethodGet, "127.0.0.1:19090", "/hour3/2026/12/26/01", "", "", `{"row":"nr-2"}`, recIST.Add(time.Millisecond)),
					makeDynHTTPMock("hr-loc-2", http.MethodGet, "127.0.0.1:19090", "/hour3/2026/12/26/02", "", "", `{"row":"nr-3"}`, recIST.Add(2*time.Millisecond)),
				}
				for _, m := range mocks {
					m.TestModeInfo.IsFiltered = true
					m.TestModeInfo.Lifetime = models.LifetimePerTest
				}
				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return nowUTC, true })
				wireRecordedAllForTest(mm, mocks)
				mm.SetMocksWithWindow(mocks, nil, models.BaseTime, recIST.Add(time.Hour))
				mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "tc-hr-loc", Start: recIST, End: recIST.Add(10 * time.Second)}})
				mm.ServeExactTest("tc-hr-loc", mocks)
				for _, tc := range []struct {
					path, want string
				}{
					{"/hour3/2026/12/26/01", `{"row":"nr-1"}`},
					{"/hour3/2026/12/26/02", `{"row":"nr-2"}`},
					{"/hour3/2026/12/26/03", `{"row":"nr-3"}`},
				} {
					raw := makeRawReq(http.MethodGet, "127.0.0.1:19090", tc.path, "", "", nil)
					if st, b, _ := sendDynamicRawHTTP(t, h, mm, raw); st != http.StatusOK || b != tc.want {
						t.Fatalf("hourly cross-zone %s: got %d %q, want 200 %s", tc.path, st, b, tc.want)
					}
				}
			})

			t.Run("non_days_refused_in_path_query_and_form", func(t *testing.T) {
				mocks := []*models.Mock{
					makeDynHTTPMock("r75-nd-q1", http.MethodGet, "127.0.0.1:19090", "/g_m?month=11", "", "", `{"row":"m11"}`, recAt),
					makeDynHTTPMock("r75-nd-q2", http.MethodGet, "127.0.0.1:19090", "/g_y?y=1080", "", "", `{"row":"y1080"}`, recAt.Add(time.Millisecond)),
					makeDynHTTPMock("r75-nd-f1", http.MethodPost, "127.0.0.1:19090", "/g_fm", "application/x-www-form-urlencoded", "month=11", `{"row":"fm11"}`, recAt.Add(2*time.Millisecond)),
					makeDynHTTPMock("r75-nd-p1", http.MethodGet, "127.0.0.1:19090", "/g_pd/day=25", "", "", `{"row":"d25"}`, recAt.Add(3*time.Millisecond)),
					makeDynHTTPMock("r75-nd-p2", http.MethodGet, "127.0.0.1:19090", "/g_pm/month=11", "", "", `{"row":"pm11"}`, recAt.Add(4*time.Millisecond)),
					makeDynHTTPMock("r75-nd-p3", http.MethodGet, "127.0.0.1:19090", "/g_py/y=1080", "", "", `{"row":"py1080"}`, recAt.Add(5*time.Millisecond)),
				}
				stageAndRun(t, "tc-r75-nondays", mocks, []struct {
					method, target, ct, body string
					wantStatus               int
					wantBody                 string
				}{
					{http.MethodGet, "/g_m?month=12", "", "", http.StatusBadGateway, ""},
					{http.MethodGet, "/g_y?y=720", "", "", http.StatusBadGateway, ""},
					{http.MethodPost, "/g_fm", "application/x-www-form-urlencoded", "month=12", http.StatusBadGateway, ""},
					{http.MethodGet, "/g_pd/day=26", "", "", http.StatusBadGateway, ""},
					{http.MethodGet, "/g_pm/month=12", "", "", http.StatusBadGateway, ""},
					{http.MethodGet, "/g_py/y=720", "", "", http.StatusBadGateway, ""},
				})
			})
		})
	}
}

func TestStrictHTTP_MockReplay_FourCasesAndMarkedNoise(t *testing.T) {
	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	recAt := now.Add(-24 * time.Hour)

	for _, proven := range []string{"0", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", proven)
			h := httpint.New(zap.NewNop())

			// Build recordings belonging to test-1 and test-2 in one real MockManager
			// and replay through real scopedMockDb views (MockReplaySession == true).
			mT1Exact := makeDynHTTPMock("mr-t1-exact", http.MethodPost, "api.local", "/orders", "application/json",
				`{"item":"book1","id":"550e8400-e29b-41d4-a716-446655440000","day":"2026-12-25","tags":["a","b"]}`,
				`{"from":"t1-exact"}`, recAt)
			mT1Exact.Spec.HTTPReq.Header["Authorization"] = "Bearer token-alice-1111111111"
			mT1Exact.Spec.Metadata = map[string]string{"keploy_test_id": "test-1"}
			mT1Exact.TestModeInfo.IsFiltered = true
			mT1Exact.TestModeInfo.Lifetime = models.LifetimePerTest

			mT1Only := makeDynHTTPMock("mr-t1-only", http.MethodGet, "api.local", "/only-t1", "", "", `{"from":"t1-only"}`, recAt.Add(time.Millisecond))
			mT1Only.Spec.Metadata = map[string]string{"keploy_test_id": "test-1"}
			mT1Only.TestModeInfo.IsFiltered = true
			mT1Only.TestModeInfo.Lifetime = models.LifetimePerTest

			mT1Marked := makeDynHTTPMock("mr-t1-marked", http.MethodPost, "api.local", "/marked", "application/json",
				`{"item":"steady","req_id":"550e8400-e29b-41d4-a716-446655440000"}`,
				`{"from":"t1-marked"}`, recAt.Add(2*time.Millisecond))
			mT1Marked.Spec.HTTPReq.Header["Authorization"] = "Bearer token-alice-1111111111"
			mT1Marked.Spec.ReqBodyNoise = map[string][]string{
				"header.authorization": {},
				"body.req_id":          {},
			}
			mT1Marked.Spec.Metadata = map[string]string{"keploy_test_id": "test-1"}
			mT1Marked.TestModeInfo.IsFiltered = true
			mT1Marked.TestModeInfo.Lifetime = models.LifetimePerTest

			mT2Only := makeDynHTTPMock("mr-t2-only", http.MethodGet, "api.local", "/only-t2", "", "", `{"from":"t2-only"}`, recAt.Add(10*time.Second))
			mT2Only.Spec.Metadata = map[string]string{"keploy_test_id": "test-2"}
			mT2Only.TestModeInfo.IsFiltered = true
			mT2Only.TestModeInfo.Lifetime = models.LifetimePerTest

			allMocks := []*models.Mock{mT1Exact, mT1Only, mT1Marked, mT2Only}
			mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetMockReplaySession(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
			wireRecordedAllForTest(mm, allMocks)
			mm.SetMocksWithWindow(allMocks, nil, models.BaseTime, recAt.Add(time.Hour))
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "test-1", Start: recAt, End: recAt.Add(time.Second)},
				{TestCase: "test-2", Start: recAt.Add(9 * time.Second), End: recAt.Add(11 * time.Second)},
			})

			// Open test-1 via real scopedMockDb (live=true -> MockReplaySession=true).
			mm.ServeExactTest("test-1", []*models.Mock{mT1Exact, mT1Only, mT1Marked})
			viewT1 := &scopedMockDb{MockMemDb: mm, pid: 70001, live: true}
			if !integrations.MockReplaySession(viewT1) {
				t.Fatal("scopedMockDb(live=true) must report MockReplaySession=true")
			}

			// Case 1: 1-byte change, app-made UUID, clock-shifted date, reordered array -> ALL REFUSED (502).
			for _, tc := range []struct {
				name string
				body string
			}{
				{"one_byte_diff", `{"item":"book2","id":"550e8400-e29b-41d4-a716-446655440000","day":"2026-12-25","tags":["a","b"]}`},
				{"app_made_uuid", `{"item":"book1","id":"660e8400-e29b-41d4-a716-446655440001","day":"2026-12-25","tags":["a","b"]}`},
				{"clock_shifted_day", `{"item":"book1","id":"550e8400-e29b-41d4-a716-446655440000","day":"2026-12-26","tags":["a","b"]}`},
				{"reordered_array", `{"item":"book1","id":"550e8400-e29b-41d4-a716-446655440000","day":"2026-12-25","tags":["b","a"]}`},
			} {
				raw := makeRawReq(http.MethodPost, "api.local", "/orders", "application/json", tc.body, map[string]string{"Authorization": "Bearer token-alice-1111111111"})
				if st, b, _ := sendDynamicRawHTTP(t, h, viewT1, raw); st != http.StatusBadGateway {
					t.Fatalf("case 1 (%s): mock replay must refuse (502), got %d %q", tc.name, st, b)
				}
			}

			// Case 2: rotated login header on own recording (e.g. AWS SigV4 + X-Amz-Date,
			// renewed JWT, or session token) is answered as on 3.13.23 when no exact-header
			// own recording exists, while an exact-header own recording is preferred when present.
			rawOtherTok := makeRawReq(http.MethodPost, "api.local", "/orders", "application/json",
				`{"item":"book1","id":"550e8400-e29b-41d4-a716-446655440000","day":"2026-12-25","tags":["a","b"]}`,
				map[string]string{"Authorization": "Bearer token-bob-2222222222"})
			if st, b, _ := sendDynamicRawHTTP(t, h, viewT1, rawOtherTok); st != http.StatusOK || b != `{"from":"t1-exact"}` {
				t.Fatalf("case 2 (rotated login header on own recording): got %d %q, want 200 t1-exact", st, b)
			}

			// Case 2b: AWS SigV4 (Authorization + X-Amz-Date) and own JWT (same sub, fresh iat/exp/sig).
			mAWS := makeDynHTTPMock("mr-t1-aws", http.MethodGet, "api.local", "/aws-item?k=alpha-1", "", "", `{"from":"aws-ok"}`, recAt.Add(3*time.Millisecond))
			mAWS.Spec.HTTPReq.Header["Authorization"] = "AWS4-HMAC-SHA256 Credential=AKIAEXAMPLE000000001/20261225/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-date, Signature=" + strings.Repeat("a", 64)
			mAWS.Spec.HTTPReq.Header["X-Amz-Date"] = "20261225T100000Z"
			mAWS.TestModeInfo.IsFiltered = true
			mAWS.TestModeInfo.Lifetime = models.LifetimePerTest
			mJWT := makeDynHTTPMock("mr-t1-jwt", http.MethodGet, "api.local", "/jwt-item?k=alpha-1", "", "", `{"from":"jwt-ok"}`, recAt.Add(4*time.Millisecond))
			mJWT.Spec.HTTPReq.Header["Authorization"] = makeNoonTestJWT("alice", 1766700000)
			mJWT.TestModeInfo.IsFiltered = true
			mJWT.TestModeInfo.Lifetime = models.LifetimePerTest
			mm.ServeExactTest("test-1", []*models.Mock{mAWS, mJWT, mT1Only, mT1Marked})
			rawAWS := makeRawReq(http.MethodGet, "api.local", "/aws-item?k=alpha-1", "", "", map[string]string{
				"Authorization": "AWS4-HMAC-SHA256 Credential=AKIAEXAMPLE000000001/20261226/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-date, Signature=" + strings.Repeat("b", 64),
				"X-Amz-Date":    "20261226T100000Z",
			})
			if st, b, _ := sendDynamicRawHTTP(t, h, viewT1, rawAWS); st != http.StatusOK || b != `{"from":"aws-ok"}` {
				t.Fatalf("case 2b (aws_sig on own recording): got %d %q, want 200 aws-ok", st, b)
			}
			rawJWT := makeRawReq(http.MethodGet, "api.local", "/jwt-item?k=alpha-1", "", "", map[string]string{
				"Authorization": makeNoonTestJWT("alice", 1766790000),
			})
			if st, b, _ := sendDynamicRawHTTP(t, h, viewT1, rawJWT); st != http.StatusOK || b != `{"from":"jwt-ok"}` {
				t.Fatalf("case 2b (own_jwt on own recording): got %d %q, want 200 jwt-ok", st, b)
			}

			// Positive control: exact byte-for-byte call on own recording -> SERVED (200).
			mT1Exact2 := makeDynHTTPMock("mr-t1-exact-2", http.MethodPost, "api.local", "/orders", "application/json",
				`{"item":"book1","id":"550e8400-e29b-41d4-a716-446655440000","day":"2026-12-25","tags":["a","b"]}`,
				`{"from":"t1-exact-2"}`, recAt.Add(500*time.Microsecond))
			mT1Exact2.Spec.HTTPReq.Header["Authorization"] = "Bearer token-alice-1111111111"
			mT1Exact2.Spec.Metadata = map[string]string{"keploy_test_id": "test-1"}
			mT1Exact2.TestModeInfo.IsFiltered = true
			mT1Exact2.TestModeInfo.Lifetime = models.LifetimePerTest
			mm.ServeExactTest("test-1", []*models.Mock{mT1Exact2, mT1Only, mT1Marked})
			rawExact := makeRawReq(http.MethodPost, "api.local", "/orders", "application/json",
				`{"item":"book1","id":"550e8400-e29b-41d4-a716-446655440000","day":"2026-12-25","tags":["a","b"]}`,
				map[string]string{"Authorization": "Bearer token-alice-1111111111"})
			if st, b, _ := sendDynamicRawHTTP(t, h, viewT1, rawExact); st != http.StatusOK || b != `{"from":"t1-exact-2"}` {
				t.Fatalf("positive exact own recording: got %d %q, want 200 t1-exact-2", st, b)
			}

			// Positive control: learned/marked noise excused, unmarked field on same mock still refused.
			rawMarkedBad := makeRawReq(http.MethodPost, "api.local", "/marked", "application/json",
				`{"item":"changed","req_id":"660e8400-e29b-41d4-a716-446655440001"}`,
				map[string]string{"Authorization": "Bearer token-rotated-9999999999"})
			if st, b, _ := sendDynamicRawHTTP(t, h, viewT1, rawMarkedBad); st != http.StatusBadGateway {
				t.Fatalf("marked mock with unmarked body diff must refuse (502), got %d %q", st, b)
			}
			rawMarkedOK := makeRawReq(http.MethodPost, "api.local", "/marked", "application/json",
				`{"item":"steady","req_id":"660e8400-e29b-41d4-a716-446655440001"}`,
				map[string]string{"Authorization": "Bearer token-rotated-9999999999"})
			if st, b, _ := sendDynamicRawHTTP(t, h, viewT1, rawMarkedOK); st != http.StatusOK || b != `{"from":"t1-marked"}` {
				t.Fatalf("marked/learned noise on own recording must serve (200): got %d %q", st, b)
			}

			// Case 3: call only another test (test-1) recorded, asked from test-2 -> REFUSED (502).
			mm.ServeExactTest("test-2", []*models.Mock{mT2Only})
			viewT2 := &scopedMockDb{MockMemDb: mm, pid: 70002, live: true}
			rawT1FromT2 := makeRawReq(http.MethodGet, "api.local", "/only-t1", "", "", nil)
			if st, b, _ := sendDynamicRawHTTP(t, h, viewT2, rawT1FromT2); st != http.StatusBadGateway {
				t.Fatalf("case 3 (call only test-1 recorded, asked by test-2): must refuse (502), got %d %q", st, b)
			}
			rawT2Own := makeRawReq(http.MethodGet, "api.local", "/only-t2", "", "", nil)
			if st, b, _ := sendDynamicRawHTTP(t, h, viewT2, rawT2Own); st != http.StatusOK || b != `{"from":"t2-only"}` {
				t.Fatalf("test-2 own recording must serve (200): got %d %q", st, b)
			}

			// Case 4: new test without any recording -> REFUSED (502).
			mm.ServeExactTest("test-new-empty", nil)
			viewNew := &scopedMockDb{MockMemDb: mm, pid: 70003, live: true}
			if st, b, _ := sendDynamicRawHTTP(t, h, viewNew, rawT1FromT2); st != http.StatusBadGateway {
				t.Fatalf("case 4 (new test without recording): must refuse (502), got %d %q", st, b)
			}
		})
	}
}

func makeRawNoonJWT(headerJSON, payloadJSON, sigB64 string) string {
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(headerJSON)) + "." + enc([]byte(payloadJSON)) + "." + sigB64
}

func TestStrictHTTP_K3_StartupBodyTokenLogin(t *testing.T) {
	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	recAt := now.Add(-24 * time.Hour)
	hdr := `{"alg":"RS256","kid":"k8s-sa-key-1","typ":"JWT"}`
	recJWT := makeRawNoonJWT(hdr,
		`{"aud":["https://kubernetes.default.svc"],"exp":1766700000,"iat":1766696400,"iss":"https://kubernetes.default.svc","jti":"rec-jti-1111","kubernetes.io":{"namespace":"gotls-app","pod":{"name":"bao-app-old-1111","uid":"11111111-1111-4111-8111-111111111111"},"serviceaccount":{"name":"bao-app","uid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"}},"nbf":1766696400,"sub":"system:serviceaccount:gotls-app:bao-app"}`,
		"c2lnbmF0dXJlLXJlY29yZGVkLTAxMjM0NTY3ODlhYmNkZWY")
	liveJWT := makeRawNoonJWT(hdr,
		`{"aud":["https://kubernetes.default.svc"],"exp":1766790000,"iat":1766786400,"iss":"https://kubernetes.default.svc","jti":"live-jti-2222","kubernetes.io":{"namespace":"gotls-app","pod":{"name":"bao-app-rpl-2222","uid":"22222222-2222-4222-8222-222222222222"},"serviceaccount":{"name":"bao-app","uid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"}},"nbf":1766786400,"sub":"system:serviceaccount:gotls-app:bao-app"}`,
		"c2lnbmF0dXJlLWxpdmUtOTg3NjU0MzIxMGZlZGNiYTk4NzY")

	for _, proven := range []string{"0", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", proven)
			h := httpint.New(zap.NewNop())

			// Startup (before test 1, outside every test window) PUT /v1/auth/kubernetes/login
			// with a fresh Kubernetes SA JWT in the JSON body (both old recording style without
			// TestWindows and new recording style with a later test window).
			for _, layout := range []string{"old_recording_session_only", "outside_before_test_1"} {
				t.Run(layout, func(t *testing.T) {
					m := makeDynHTTPMock("k3-vault-login", http.MethodPut, "bao.gotls-app.svc.cluster.local:8200",
						"/v1/auth/kubernetes/login", "application/json",
						fmt.Sprintf(`{"jwt":%q,"role":"bao-app"}`, recJWT),
						`{"auth":{"client_token":"hvs.synthetic-token-123"}}`, recAt)
					m.Spec.HTTPReq.URL = "https://bao.gotls-app.svc.cluster.local:8200/v1/auth/kubernetes/login"
					if layout == "old_recording_session_only" {
						m.TestModeInfo.IsFiltered = false
						m.TestModeInfo.Lifetime = models.LifetimeSession
					} else {
						m.TestModeInfo.IsFiltered = true
						m.TestModeInfo.Lifetime = models.LifetimePerTest
					}
					mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
					t.Cleanup(mm.Close)
					mm.SetExactMatching(true)
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
					wireRecordedAllForTest(mm, []*models.Mock{m})
					if layout == "old_recording_session_only" {
						mm.SetMocksWithWindow(nil, []*models.Mock{m}, models.BaseTime, recAt.Add(time.Hour))
					} else {
						mm.SetMocksWithWindow([]*models.Mock{m}, nil, models.BaseTime, recAt.Add(time.Hour))
						mm.SeedRecordedWindows([]models.TestWindow{
							{TestCase: "test-1", Start: recAt.Add(30 * time.Second), End: recAt.Add(40 * time.Second)},
						})
					}
					rawLive := makeRawReq(http.MethodPut, "bao.gotls-app.svc.cluster.local:8200",
						"/v1/auth/kubernetes/login", "application/json",
						fmt.Sprintf(`{"jwt":%q,"role":"bao-app"}`, liveJWT), nil)
					st, b, _ := sendDynamicRawHTTP(t, h, mm, rawLive)
					if st != http.StatusOK || !strings.Contains(b, "hvs.synthetic-token-123") {
						t.Fatalf("K3 HTTP/1.1 startup login (%s, proven=%s): got %d %q, want 200 vault token", layout, proven, st, b)
					}
				})
			}

			// Also verify AWS STS AssumeRoleWithWebIdentity (form body WebIdentityToken)
			// and Google/Azure OAuth token exchange (form body subject_token / client_assertion).
			for _, tc := range []struct {
				name, method, host, path, ct, recBody, liveBody, resp string
			}{
				{
					name: "aws_sts_web_identity_form", method: http.MethodPost, host: "sts.amazonaws.com", path: "/",
					ct:       "application/x-www-form-urlencoded",
					recBody:  "Action=AssumeRoleWithWebIdentity&RoleArn=arn%3Aaws%3Aiam%3A%3A123456789012%3Arole%2Fapp&RoleSessionName=app&Version=2011-06-15&WebIdentityToken=" + recJWT,
					liveBody: "Action=AssumeRoleWithWebIdentity&RoleArn=arn%3Aaws%3Aiam%3A%3A123456789012%3Arole%2Fapp&RoleSessionName=app&Version=2011-06-15&WebIdentityToken=" + liveJWT,
					resp:     `<AssumeRoleWithWebIdentityResponse/>`,
				},
				{
					name: "azure_workload_identity_form", method: http.MethodPost, host: "login.microsoftonline.com", path: "/tenant-1/oauth2/v2.0/token",
					ct:       "application/x-www-form-urlencoded",
					recBody:  "client_assertion=" + recJWT + "&client_assertion_type=urn%3Aietf%3Aparams%3Aoauth%3Aclient-assertion-type%3Ajwt-bearer&client_id=cid-1&grant_type=client_credentials&scope=api%3A%2F%2Fapp%2F.default",
					liveBody: "client_assertion=" + liveJWT + "&client_assertion_type=urn%3Aietf%3Aparams%3Aoauth%3Aclient-assertion-type%3Ajwt-bearer&client_id=cid-1&grant_type=client_credentials&scope=api%3A%2F%2Fapp%2F.default",
					resp:     `{"access_token":"az.tok"}`,
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					m := makeDynHTTPMock("k3-"+tc.name, tc.method, tc.host, tc.path, tc.ct, tc.recBody, tc.resp, recAt)
					m.TestModeInfo.IsFiltered = false
					m.TestModeInfo.Lifetime = models.LifetimeSession
					mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
					t.Cleanup(mm.Close)
					mm.SetExactMatching(true)
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
					wireRecordedAllForTest(mm, []*models.Mock{m})
					mm.SetMocksWithWindow(nil, []*models.Mock{m}, models.BaseTime, recAt.Add(time.Hour))
					raw := makeRawReq(tc.method, tc.host, tc.path, tc.ct, tc.liveBody, nil)
					st, b, _ := sendDynamicRawHTTP(t, h, mm, raw)
					if st != http.StatusOK || b != tc.resp {
						t.Fatalf("K3 HTTP/1.1 %s (proven=%s): got %d %q, want 200 %s", tc.name, proven, st, b, tc.resp)
					}
				})
			}
		})
	}
}

func TestStrictHTTP_Row87_RenewOverlapAndConcurrentTwoUsers(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)

	t.Run("overlapping_tests_sequential_token_renewal_serves_own_unused_recordings", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "0")
		h := httpint.New(zap.NewNop())

		// 10 overlapping tests with token T1 (counts 11..20), then 10 overlapping
		// tests with renewed token T2 (counts 21..30). Replay sends T1 throughout.
		const tok1 = "Bearer overlap-tok-111111111111"
		const tok2 = "Bearer overlap-tok-222222222222"
		allMocks := make([]*models.Mock, 0, 20)
		windows := make([]models.TestWindow, 0, 20)
		for i := 0; i < 20; i++ {
			tok := tok1
			if i >= 10 {
				tok = tok2
			}
			// Staggered overlapping windows: each test lasts 3s, starts 1s after previous.
			start := t0.Add(time.Duration(i) * time.Second)
			if i >= 10 {
				// Clean renewal gap between T1's last call and T2's first call while
				// keeping tests 11..20 overlapping with each other.
				start = t0.Add(20*time.Second + time.Duration(i-10)*time.Second)
			}
			reqAt := start.Add(500 * time.Millisecond)
			m := makeDynHTTPMock(fmt.Sprintf("ov-m-%02d", i+1), http.MethodGet, "api.local", "/me", "", "",
				fmt.Sprintf(`{"login":"ann","path":"/me","count":%d}`, 11+i), reqAt)
			m.Spec.HTTPReq.Header["Authorization"] = tok
			m.TestModeInfo.IsFiltered = true
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.Consume = models.ConsumeCursorSaturate
			m.TestModeInfo.Concurrent = true
			allMocks = append(allMocks, m)
			windows = append(windows, models.TestWindow{
				TestCase: fmt.Sprintf("test-%02d", i+1),
				Start:    start,
				End:      start.Add(3 * time.Second),
			})
		}

		mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		wireRecordedAllForTest(mm, allMocks)
		mm.SetMocksWithWindow(allMocks, nil, models.BaseTime, t0.Add(time.Hour))
		mm.SeedRecordedWindows(windows)

		// Replay tests 1..20 sending T1 on every call; tests 11..20 must each
		// receive their own unused T2 recording (count 21..30), never count 20.
		for i := 0; i < 20; i++ {
			mm.ServeExactTest(fmt.Sprintf("test-%02d", i+1), []*models.Mock{allMocks[i]})
			raw := makeRawReq(http.MethodGet, "api.local", "/me", "", "", map[string]string{"Authorization": tok1})
			want := fmt.Sprintf(`{"login":"ann","path":"/me","count":%d}`, 11+i)
			st, b, _ := sendDynamicRawHTTP(t, h, mm, raw)
			if st != http.StatusOK || b != want {
				t.Fatalf("test-%02d: got %d %q, want 200 %s", i+1, st, b, want)
			}
		}
	})

	t.Run("interleaved_concurrent_two_users_never_treated_as_renewal", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "0")
		h := httpint.New(zap.NewNop())

		// User A and User B interleave in overlapping windows (A, B, A, B):
		// A returns after B, so strictlySequential is false and B's recording
		// must be refused when A asks.
		const tokA = "Bearer user-ann-aaaaaaaaaaaa"
		const tokB = "Bearer user-bob-bbbbbbbbbbbb"
		m1 := makeDynHTTPMock("cu-a1", http.MethodGet, "api.local", "/me", "", "", `{"user":"ann","n":1}`, t0.Add(100*time.Millisecond))
		m2 := makeDynHTTPMock("cu-b1", http.MethodGet, "api.local", "/me", "", "", `{"user":"bob","n":1}`, t0.Add(200*time.Millisecond))
		m3 := makeDynHTTPMock("cu-a2", http.MethodGet, "api.local", "/me", "", "", `{"user":"ann","n":2}`, t0.Add(300*time.Millisecond))
		m4 := makeDynHTTPMock("cu-b2", http.MethodGet, "api.local", "/me", "", "", `{"user":"bob","n":2}`, t0.Add(400*time.Millisecond))
		m1.Spec.HTTPReq.Header["Authorization"] = tokA
		m2.Spec.HTTPReq.Header["Authorization"] = tokB
		m3.Spec.HTTPReq.Header["Authorization"] = tokA
		m4.Spec.HTTPReq.Header["Authorization"] = tokB
		all := []*models.Mock{m1, m2, m3, m4}
		for _, m := range all {
			m.TestModeInfo.IsFiltered = true
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.Concurrent = true
		}
		mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		wireRecordedAllForTest(mm, all)
		mm.SetMocksWithWindow(all, nil, models.BaseTime, t0.Add(time.Hour))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: t0, End: t0.Add(time.Second)},
			{TestCase: "tc-2", Start: t0.Add(50 * time.Millisecond), End: t0.Add(time.Second)},
		})
		// Open test owns only bob's recording, live request sends ann's token -> refused.
		mm.ServeExactTest("tc-2", []*models.Mock{m2})
		raw := makeRawReq(http.MethodGet, "api.local", "/me", "", "", map[string]string{"Authorization": tokA})
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, raw); st != http.StatusBadGateway {
			t.Fatalf("interleaved concurrent two users must refuse (502): got %d %q", st, b)
		}
	})
}

func TestStrictHTTP_Row94_RestartBodyTokenSignInAndBusinessCounterRows(t *testing.T) {
	recAt := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	jwt1 := "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJzeXN0ZW06c2VydmljZWFjY291bnQ6c2hvcDphcGkiLCJqdGkiOiIxMTExIn0.sig1111111111111111111111"
	jwt2 := "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJzeXN0ZW06c2VydmljZWFjY291bnQ6c2hvcDphcGkiLCJqdGkiOiIyMjIyIn0.sig2222222222222222222222"
	jwt3 := "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJzeXN0ZW06c2VydmljZWFjY291bnQ6c2hvcDpvdGhlciIsImp0aSI6IjMzMzMifQ.sig3333333333333333333333"

	newOutsideMM := func(t *testing.T, m *models.Mock) (*MockManager, integrations.Integrations) {
		t.Helper()
		m.TestModeInfo.IsFiltered = false
		m.TestModeInfo.Lifetime = models.LifetimeSession
		m.TestModeInfo.LifetimeDerived = true
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: recAt.Add(10 * time.Second), End: recAt.Add(15 * time.Second)},
		})
		mm.SetMocksWithWindow(nil, []*models.Mock{m}, models.BaseTime, recAt.Add(time.Hour))
		mm.ServeExactPool("startup", []string{m.Name})
		return mm, httpint.New(zap.NewNop())
	}

	t.Run("vaultk8s_restart_and_other_sa_answered", func(t *testing.T) {
		m := makeDynHTTPMock("vault-login-1", http.MethodPut, "vault.local", "/v1/auth/kubernetes/login",
			"application/json", fmt.Sprintf(`{"jwt":%q,"role":"shop-api"}`, jwt1),
			`{"auth":{"client_token":"hvs.recorded123456","lease_duration":3600}}`, recAt)
		mm, h := newOutsideMM(t, m)

		// First start consumes the single outside recording.
		raw1 := makeRawReq(http.MethodPut, "vault.local", "/v1/auth/kubernetes/login", "application/json",
			fmt.Sprintf(`{"jwt":%q,"role":"shop-api"}`, jwt2), map[string]string{"X-Vault-Request": "true"})
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, raw1); st != http.StatusOK || !strings.Contains(b, "hvs.recorded123456") {
			t.Fatalf("first start vault login failed: %d %q", st, b)
		}
		// Restart (second start) with fresh token (and another SA) must also succeed.
		raw2 := makeRawReq(http.MethodPut, "vault.local", "/v1/auth/kubernetes/login", "application/json",
			fmt.Sprintf(`{"jwt":%q,"role":"shop-api"}`, jwt3), map[string]string{"X-Vault-Request": "true"})
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, raw2); st != http.StatusOK || !strings.Contains(b, "hvs.recorded123456") {
			t.Fatalf("restart vault login refused: %d %q", st, b)
		}
	})

	t.Run("awssts_restart_fresh_token_and_session_name_answered", func(t *testing.T) {
		m := makeDynHTTPMock("sts-login-1", http.MethodPost, "sts.local", "/",
			"application/x-www-form-urlencoded",
			"Action=AssumeRoleWithWebIdentity&RoleArn=arn%3Aaws%3Aiam%3A%3A000000000000%3Arole%2Fshop-api&RoleSessionName=aws-go-sdk-1735190001&Version=2011-06-15&WebIdentityToken="+jwt1,
			`<AssumeRoleWithWebIdentityResponse><Credentials><SessionToken>sts-tok-1</SessionToken></Credentials></AssumeRoleWithWebIdentityResponse>`, recAt)
		m.Spec.HTTPReq.Header["Amz-Sdk-Invocation-Id"] = "11111111-1111-4111-8111-111111111111"
		mm, h := newOutsideMM(t, m)

		raw1 := makeRawReq(http.MethodPost, "sts.local", "/", "application/x-www-form-urlencoded",
			"Action=AssumeRoleWithWebIdentity&RoleArn=arn%3Aaws%3Aiam%3A%3A000000000000%3Arole%2Fshop-api&RoleSessionName=aws-go-sdk-1735190002&Version=2011-06-15&WebIdentityToken="+jwt2,
			map[string]string{"Amz-Sdk-Invocation-Id": "22222222-2222-4222-8222-222222222222"})
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, raw1); st != http.StatusOK || !strings.Contains(b, "sts-tok-1") {
			t.Fatalf("first start awssts failed: %d %q", st, b)
		}
		raw2 := makeRawReq(http.MethodPost, "sts.local", "/", "application/x-www-form-urlencoded",
			"Action=AssumeRoleWithWebIdentity&RoleArn=arn%3Aaws%3Aiam%3A%3A000000000000%3Arole%2Fshop-api&RoleSessionName=aws-go-sdk-1735190009&Version=2011-06-15&WebIdentityToken="+jwt3,
			map[string]string{"Amz-Sdk-Invocation-Id": "33333333-3333-4333-8333-333333333333"})
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, raw2); st != http.StatusOK || !strings.Contains(b, "sts-tok-1") {
			t.Fatalf("restart awssts refused: %d %q", st, b)
		}
	})

	t.Run("googlests_and_azurewi_restart_answered", func(t *testing.T) {
		mg := makeDynHTTPMock("gsts-1", http.MethodPost, "sts.googleapis.local", "/v1/token",
			"application/x-www-form-urlencoded",
			"grant_type=urn%3Aietf%3Aparams%3Aoauth%3Agrant-type%3Atoken-exchange&subject_token="+jwt1+"&subject_token_type=urn%3Aietf%3Aparams%3Aoauth%3Atoken-type%3Ajwt",
			`{"access_token":"goog-tok-1","token_type":"Bearer"}`, recAt)
		mmg, hg := newOutsideMM(t, mg)
		for idx, tok := range []string{jwt2, jwt3} {
			raw := makeRawReq(http.MethodPost, "sts.googleapis.local", "/v1/token", "application/x-www-form-urlencoded",
				"grant_type=urn%3Aietf%3Aparams%3Aoauth%3Agrant-type%3Atoken-exchange&subject_token="+tok+"&subject_token_type=urn%3Aietf%3Aparams%3Aoauth%3Atoken-type%3Ajwt", nil)
			if st, b, _ := sendDynamicRawHTTP(t, hg, mmg, raw); st != http.StatusOK || !strings.Contains(b, "goog-tok-1") {
				t.Fatalf("googlests start #%d failed: %d %q", idx+1, st, b)
			}
		}

		ma := makeDynHTTPMock("azwi-1", http.MethodPost, "login.azure.local", "/tenant-1/oauth2/v2.0/token",
			"application/x-www-form-urlencoded",
			"client_assertion="+jwt1+"&client_assertion_type=urn%3Aietf%3Aparams%3Aoauth%3Aclient-assertion-type%3Ajwt-bearer&client_id=app-1&grant_type=client_credentials",
			`{"access_token":"az-tok-1","token_type":"Bearer"}`, recAt)
		ma.Spec.HTTPReq.Header["Client-Request-Id"] = "44444444-4444-4444-8444-444444444444"
		mma, ha := newOutsideMM(t, ma)
		for idx, pair := range [][2]string{{jwt2, "55555555-5555-4555-8555-555555555555"}, {jwt3, "66666666-6666-4666-8666-666666666666"}} {
			raw := makeRawReq(http.MethodPost, "login.azure.local", "/tenant-1/oauth2/v2.0/token", "application/x-www-form-urlencoded",
				"client_assertion="+pair[0]+"&client_assertion_type=urn%3Aietf%3Aparams%3Aoauth%3Aclient-assertion-type%3Ajwt-bearer&client_id=app-1&grant_type=client_credentials",
				map[string]string{"Client-Request-Id": pair[1]})
			if st, b, _ := sendDynamicRawHTTP(t, ha, mma, raw); st != http.StatusOK || !strings.Contains(b, "az-tok-1") {
				t.Fatalf("azurewi start #%d failed: %d %q", idx+1, st, b)
			}
		}
	})

	t.Run("counter_rows_business_bizjwt_vaultrole_awsststenant_answered_on_restart_by_rule_a", func(t *testing.T) {
		// Under outside-of-test second look, a single recording on a route with
		// no competing user/tenant repeats on restart with one notice (matching
		// v3.13.23); distinct-ID refusal applies when >=2 recordings carry
		// different answers.
		// 1) business: changed amount on single recording order-1 -> answered on both starts.
		mb := makeDynHTTPMock("order-1", http.MethodPost, "shop.local", "/v1/orders",
			"application/json", `{"customer":"c-17","amount":100}`, `{"order":"ord-1","amount":100}`, recAt)
		mmb, hb := newOutsideMM(t, mb)
		rawB1 := makeRawReq(http.MethodPost, "shop.local", "/v1/orders", "application/json", `{"customer":"c-17","amount":250}`, nil)
		if st, b, _ := sendDynamicRawHTTP(t, hb, mmb, rawB1); st != http.StatusOK || b != `{"order":"ord-1","amount":100}` {
			t.Fatalf("business amount changed on unspent recording must be answered (200): got %d %q", st, b)
		}
		rawB2 := makeRawReq(http.MethodPost, "shop.local", "/v1/orders", "application/json", `{"customer":"c-17","amount":300}`, nil)
		if st, b, _ := sendDynamicRawHTTP(t, hb, mmb, rawB2); st != http.StatusOK || b != `{"order":"ord-1","amount":100}` {
			t.Fatalf("business restart on single recording must answer (200): got %d %q", st, b)
		}

		// 2) bizjwt: changed amount + fresh JWT on single recording bizjwt-1 -> answered on both starts.
		mj := makeDynHTTPMock("bizjwt-1", http.MethodPost, "shop.local", "/v1/orders",
			"application/json", fmt.Sprintf(`{"customer":"c-17","amount":100,"approval":%q}`, jwt1), `{"order":"ord-2","amount":100}`, recAt)
		mmj, hj := newOutsideMM(t, mj)
		rawJ1 := makeRawReq(http.MethodPost, "shop.local", "/v1/orders", "application/json",
			fmt.Sprintf(`{"customer":"c-17","amount":250,"approval":%q}`, jwt2), nil)
		if st, b, _ := sendDynamicRawHTTP(t, hj, mmj, rawJ1); st != http.StatusOK || b != `{"order":"ord-2","amount":100}` {
			t.Fatalf("bizjwt amount+jwt changed on unspent recording must be answered (200): got %d %q", st, b)
		}
		rawJ2 := makeRawReq(http.MethodPost, "shop.local", "/v1/orders", "application/json",
			fmt.Sprintf(`{"customer":"c-17","amount":300,"approval":%q}`, jwt3), nil)
		if st, b, _ := sendDynamicRawHTTP(t, hj, mmj, rawJ2); st != http.StatusOK || b != `{"order":"ord-2","amount":100}` {
			t.Fatalf("bizjwt restart on single recording must answer (200): got %d %q", st, b)
		}

		// 3) vaultrole: role changed from shop-api to shop-admin + fresh jwt on unspent recording -> answered once.
		mv := makeDynHTTPMock("vaultrole-1", http.MethodPut, "vault.local", "/v1/auth/kubernetes/login",
			"application/json", fmt.Sprintf(`{"jwt":%q,"role":"shop-api"}`, jwt1),
			`{"auth":{"client_token":"hvs.recorded999999","lease_duration":3600}}`, recAt)
		mmv, hv := newOutsideMM(t, mv)
		rawV1 := makeRawReq(http.MethodPut, "vault.local", "/v1/auth/kubernetes/login", "application/json",
			fmt.Sprintf(`{"jwt":%q,"role":"shop-admin"}`, jwt2), nil)
		if st, b, _ := sendDynamicRawHTTP(t, hv, mmv, rawV1); st != http.StatusOK || !strings.Contains(b, "hvs.recorded999999") {
			t.Fatalf("vaultrole changed role on unspent outside recording must be answered (200): got %d %q", st, b)
		}

		// 4) awsststenant: RoleSessionName tenant-7 -> tenant-8 + fresh WebIdentityToken on unspent recording -> answered once.
		ms := makeDynHTTPMock("awsststenant-1", http.MethodPost, "sts.local", "/",
			"application/x-www-form-urlencoded",
			"Action=AssumeRoleWithWebIdentity&RoleArn=arn%3Aaws%3Aiam%3A%3A000000000000%3Arole%2Fshop-api&RoleSessionName=tenant-7&Version=2011-06-15&WebIdentityToken="+jwt1,
			`<AssumeRoleWithWebIdentityResponse><Credentials><SessionToken>sts-tenant-tok</SessionToken></Credentials></AssumeRoleWithWebIdentityResponse>`, recAt)
		mms, hs := newOutsideMM(t, ms)
		rawS1 := makeRawReq(http.MethodPost, "sts.local", "/", "application/x-www-form-urlencoded",
			"Action=AssumeRoleWithWebIdentity&RoleArn=arn%3Aaws%3Aiam%3A%3A000000000000%3Arole%2Fshop-api&RoleSessionName=tenant-8&Version=2011-06-15&WebIdentityToken="+jwt2, nil)
		if st, b, _ := sendDynamicRawHTTP(t, hs, mms, rawS1); st != http.StatusOK || !strings.Contains(b, "sts-tenant-tok") {
			t.Fatalf("awsststenant changed session name on unspent outside recording must be answered (200): got %d %q", st, b)
		}
	})

	t.Run("obfuscated_noise_reqbodynoise_and_sibling_client_restart_answered", func(t *testing.T) {
		// 1) Vault with ReqBodyNoise excusing body.jwt still re-authenticates on restart.
		mn := makeDynHTTPMock("vault-noise-1", http.MethodPut, "vault.local", "/v1/auth/kubernetes/login",
			"application/json", fmt.Sprintf(`{"jwt":%q,"role":"shop-api"}`, jwt1),
			`{"auth":{"client_token":"hvs.noised123456","lease_duration":3600}}`, recAt)
		mn.Spec.ReqBodyNoise = map[string][]string{"body.jwt": {""}}
		mmn, hn := newOutsideMM(t, mn)
		for idx, tok := range []string{jwt2, jwt3} {
			raw := makeRawReq(http.MethodPut, "vault.local", "/v1/auth/kubernetes/login", "application/json",
				fmt.Sprintf(`{"jwt":%q,"role":"shop-api"}`, tok), nil)
			if st, b, _ := sendDynamicRawHTTP(t, hn, mmn, raw); st != http.StatusOK || !strings.Contains(b, "hvs.noised123456") {
				t.Fatalf("vault with ReqBodyNoise start #%d failed: %d %q", idx+1, st, b)
			}
		}

		// 2) AWS STS with obfuscated WebIdentityToken in m.Noise + non-epoch RoleSessionName.
		mo := makeDynHTTPMock("sts-obf-1", http.MethodPost, "sts.local", "/",
			"application/x-www-form-urlencoded",
			"Action=AssumeRoleWithWebIdentity&RoleArn=arn%3Aaws%3Aiam%3A%3A000000000000%3Arole%2Fshop-api&RoleSessionName=app-session-11111111&Version=2011-06-15&WebIdentityToken="+jwt1,
			`<AssumeRoleWithWebIdentityResponse><Credentials><SessionToken>sts-obf-tok</SessionToken></Credentials></AssumeRoleWithWebIdentityResponse>`, recAt)
		mo.Noise = []string{"^WebIdentityToken=[^&]+$"}
		mmo, ho := newOutsideMM(t, mo)
		for idx, pair := range [][2]string{{jwt2, "app-session-22222222"}, {jwt3, "app-session-33333333"}} {
			raw := makeRawReq(http.MethodPost, "sts.local", "/", "application/x-www-form-urlencoded",
				"Action=AssumeRoleWithWebIdentity&RoleArn=arn%3Aaws%3Aiam%3A%3A000000000000%3Arole%2Fshop-api&RoleSessionName="+pair[1]+"&Version=2011-06-15&WebIdentityToken="+pair[0], nil)
			if st, b, _ := sendDynamicRawHTTP(t, ho, mmo, raw); st != http.StatusOK || !strings.Contains(b, "sts-obf-tok") {
				t.Fatalf("obfuscated awssts start #%d failed: %d %q", idx+1, st, b)
			}
		}

		// 3) Two sibling Azure clients on same token endpoint do not poison loginOnly restart.
		m1 := makeDynHTTPMock("az-app1", http.MethodPost, "login.azure.local", "/tenant-1/oauth2/v2.0/token",
			"application/x-www-form-urlencoded",
			"client_assertion="+jwt1+"&client_assertion_type=urn%3Aietf%3Aparams%3Aoauth%3Aclient-assertion-type%3Ajwt-bearer&client_id=app-1&grant_type=client_credentials",
			`{"access_token":"az-tok-app1","token_type":"Bearer"}`, recAt)
		m2 := makeDynHTTPMock("az-app2", http.MethodPost, "login.azure.local", "/tenant-1/oauth2/v2.0/token",
			"application/x-www-form-urlencoded",
			"client_assertion="+jwt1+"&client_assertion_type=urn%3Aietf%3Aparams%3Aoauth%3Aclient-assertion-type%3Ajwt-bearer&client_id=app-2&grant_type=client_credentials",
			`{"access_token":"az-tok-app2","token_type":"Bearer"}`, recAt.Add(time.Second))
		for _, m := range []*models.Mock{m1, m2} {
			m.TestModeInfo.IsFiltered = false
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.LifetimeDerived = true
		}
		mms := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mms.Close)
		mms.SetExactMatching(true)
		mms.ResetForReplaySession()
		mms.ArmSetFence()
		mms.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: recAt.Add(10 * time.Second), End: recAt.Add(15 * time.Second)},
		})
		mms.SetMocksWithWindow(nil, []*models.Mock{m1, m2}, models.BaseTime, recAt.Add(time.Hour))
		mms.ServeExactPool("startup", []string{m1.Name, m2.Name})
		hs := httpint.New(zap.NewNop())

		// Boot #1 consumes both mocks; Boot #2 re-authenticates app-1 cleanly.
		for idx, tok := range []string{jwt2, jwt3} {
			r1 := makeRawReq(http.MethodPost, "login.azure.local", "/tenant-1/oauth2/v2.0/token", "application/x-www-form-urlencoded",
				"client_assertion="+tok+"&client_assertion_type=urn%3Aietf%3Aparams%3Aoauth%3Aclient-assertion-type%3Ajwt-bearer&client_id=app-1&grant_type=client_credentials", nil)
			if st, b, _ := sendDynamicRawHTTP(t, hs, mms, r1); st != http.StatusOK || !strings.Contains(b, "az-tok-app1") {
				t.Fatalf("sibling azure app-1 start #%d failed: %d %q", idx+1, st, b)
			}
			if idx == 0 {
				r2 := makeRawReq(http.MethodPost, "login.azure.local", "/tenant-1/oauth2/v2.0/token", "application/x-www-form-urlencoded",
					"client_assertion="+tok+"&client_assertion_type=urn%3Aietf%3Aparams%3Aoauth%3Aclient-assertion-type%3Ajwt-bearer&client_id=app-2&grant_type=client_credentials", nil)
				if st, b, _ := sendDynamicRawHTTP(t, hs, mms, r2); st != http.StatusOK || !strings.Contains(b, "az-tok-app2") {
					t.Fatalf("sibling azure app-2 start #1 failed: %d %q", st, b)
				}
			}
		}
	})
}

func TestStrictHTTP_Row97AndRow96_TwoUsersExtraBackgroundWriteNoPanicNoSwap(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	const tokAnn = "Bearer opaque-ann-token-aaaaaaaaaaaa"
	const tokBob = "Bearer opaque-bob-token-bbbbbbbbbbbb"

	for _, mode := range []string{"0", "1"} {
		t.Run("proven="+mode, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", mode)

			t.Run("in_test_background_write_extra_call_no_panic_and_no_other_user_swap", func(t *testing.T) {
				mAnn := makeDynHTTPMock("bg-ann-1", http.MethodPost, "audit.local", "/events",
					"application/json", `{"kind":"sync"}`, `{"who":"ann","n":1}`, t0.Add(100*time.Millisecond))
				mAnn.Spec.HTTPReq.Header["Authorization"] = tokAnn
				mBob := makeDynHTTPMock("bg-bob-1", http.MethodPost, "audit.local", "/events",
					"application/json", `{"kind":"sync"}`, `{"who":"bob","n":1}`, t0.Add(200*time.Millisecond))
				mBob.Spec.HTTPReq.Header["Authorization"] = tokBob
				for _, m := range []*models.Mock{mAnn, mBob} {
					m.TestModeInfo.IsFiltered = false
					m.TestModeInfo.Lifetime = models.LifetimeSession
					m.TestModeInfo.Consume = models.ConsumeCursorSaturate
				}
				all := []*models.Mock{mAnn, mBob}
				mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				wireRecordedAllForTest(mm, all)
				mm.SetMocksWithWindow(nil, all, models.BaseTime, t0.Add(time.Hour))
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "tc-1", Start: t0, End: t0.Add(5 * time.Second)},
				})
				mm.ServeExactWorker([]string{mAnn.Name, mBob.Name})
				mm.ServeExactTest("tc-1", nil)
				h := httpint.New(zap.NewNop())

				// First write for ann succeeds with ann's answer.
				rAnn := makeRawReq(http.MethodPost, "audit.local", "/events", "application/json", `{"kind":"sync"}`,
					map[string]string{"Authorization": tokAnn})
				if st, b, _ := sendDynamicRawHTTP(t, h, mm, rAnn); st != http.StatusOK || b != `{"who":"ann","n":1}` {
					t.Fatalf("first ann write failed: %d %q", st, b)
				}
				// Second write for ann (more than recorded) must NOT panic and must NEVER return bob's recording.
				st2, b2, _ := sendDynamicRawHTTP(t, h, mm, rAnn)
				if strings.Contains(b2, `"who":"bob"`) {
					t.Fatalf("ann extra write received bob's recording: %d %q", st2, b2)
				}
				if st2 != http.StatusOK && st2 != http.StatusBadGateway {
					t.Fatalf("ann extra write returned unexpected status: %d %q", st2, b2)
				}
			})

			t.Run("owned_write_exhausted_no_panic_and_refuses_cleanly", func(t *testing.T) {
				// Two distinct users (ann in tc-1 and tc-3, bob in tc-2) so bob's
				// opaque token is a separate user, never a mid-test renewal of ann.
				mAnn1 := makeDynHTTPMock("own-ann-1", http.MethodPost, "audit.local", "/events",
					"application/json", `{"kind":"sync"}`, `{"who":"ann","n":1}`, t0.Add(100*time.Millisecond))
				mAnn1.Spec.HTTPReq.Header["Authorization"] = tokAnn
				mBob1 := makeDynHTTPMock("own-bob-1", http.MethodPost, "audit.local", "/events",
					"application/json", `{"kind":"sync"}`, `{"who":"bob","n":1}`, t0.Add(6*time.Second))
				mBob1.Spec.HTTPReq.Header["Authorization"] = tokBob
				mAnn2 := makeDynHTTPMock("own-ann-2", http.MethodPost, "audit.local", "/events",
					"application/json", `{"kind":"sync"}`, `{"who":"ann","n":2}`, t0.Add(12*time.Second))
				mAnn2.Spec.HTTPReq.Header["Authorization"] = tokAnn
				for _, m := range []*models.Mock{mAnn1, mBob1, mAnn2} {
					m.TestModeInfo.IsFiltered = false
					m.TestModeInfo.Lifetime = models.LifetimeSession
					m.TestModeInfo.Consume = models.ConsumeCursorSaturate
				}
				all := []*models.Mock{mAnn1, mBob1, mAnn2}
				mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				wireRecordedAllForTest(mm, all)
				mm.SetMocksWithWindow(nil, all, models.BaseTime, t0.Add(time.Hour))
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "tc-1", Start: t0, End: t0.Add(5 * time.Second)},
					{TestCase: "tc-2", Start: t0.Add(5 * time.Second), End: t0.Add(10 * time.Second)},
					{TestCase: "tc-3", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
				})
				mm.ServeExactTest("tc-1", []*models.Mock{mAnn1})
				h := httpint.New(zap.NewNop())

				rAnn := makeRawReq(http.MethodPost, "audit.local", "/events", "application/json", `{"kind":"sync"}`,
					map[string]string{"Authorization": tokAnn})
				if st, b, _ := sendDynamicRawHTTP(t, h, mm, rAnn); st != http.StatusOK || b != `{"who":"ann","n":1}` {
					t.Fatalf("first owned ann write failed: %d %q", st, b)
				}
				// Second write when ann's owned write is already consumed must NOT panic and must NEVER return bob.
				st2, b2, _ := sendDynamicRawHTTP(t, h, mm, rAnn)
				if strings.Contains(b2, `"who":"bob"`) {
					t.Fatalf("owned ann extra write stole bob's recording: %d %q", st2, b2)
				}
				if mode == "0" && st2 != http.StatusBadGateway {
					t.Fatalf("owned ann extra write must refuse cleanly (502), got %d %q", st2, b2)
				}
			})

			t.Run("outside_test_background_write_extra_call_never_steals_bob", func(t *testing.T) {
				mAnn := makeDynHTTPMock("out-ann-1", http.MethodPost, "audit.local", "/events",
					"application/json", `{"kind":"sync"}`, `{"who":"ann","n":1}`, t0.Add(100*time.Millisecond))
				mAnn.Spec.HTTPReq.Header["Authorization"] = tokAnn
				mBob := makeDynHTTPMock("out-bob-1", http.MethodPost, "audit.local", "/events",
					"application/json", `{"kind":"sync"}`, `{"who":"bob","n":1}`, t0.Add(200*time.Millisecond))
				mBob.Spec.HTTPReq.Header["Authorization"] = tokBob
				for _, m := range []*models.Mock{mAnn, mBob} {
					m.TestModeInfo.IsFiltered = false
					m.TestModeInfo.Lifetime = models.LifetimeSession
					m.TestModeInfo.LifetimeDerived = true
					m.TestModeInfo.Consume = models.ConsumeCursorSaturate
				}
				all := []*models.Mock{mAnn, mBob}
				mm := NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.ResetForReplaySession()
				mm.ArmSetFence()
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "tc-1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
				})
				mm.SetMocksWithWindow(nil, all, models.BaseTime, t0.Add(time.Hour))
				mm.ServeExactPool("startup", []string{mAnn.Name, mBob.Name})
				h := httpint.New(zap.NewNop())

				rAnn := makeRawReq(http.MethodPost, "audit.local", "/events", "application/json", `{"kind":"sync"}`,
					map[string]string{"Authorization": tokAnn})
				if st, b, _ := sendDynamicRawHTTP(t, h, mm, rAnn); st != http.StatusOK || b != `{"who":"ann","n":1}` {
					t.Fatalf("outside first ann write failed: %d %q", st, b)
				}
				st2, b2, _ := sendDynamicRawHTTP(t, h, mm, rAnn)
				if strings.Contains(b2, `"who":"bob"`) {
					t.Fatalf("outside ann extra write stole bob's recording: %d %q", st2, b2)
				}
			})
		})
	}
}

func TestStrictHTTP_Row99_InTestLazyWorkloadTokenSignInAndUserRefusal(t *testing.T) {
	makeJWT := func(claims map[string]any) string {
		hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
		raw, err := json.Marshal(claims)
		if err != nil {
			t.Fatalf("marshal claims: %v", err)
		}
		pay := base64.RawURLEncoding.EncodeToString(raw)
		sig := base64.RawURLEncoding.EncodeToString([]byte("sig-" + pay[:8]))
		return hdr + "." + pay + "." + sig
	}

	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := t0.Add(48 * time.Hour)

	tokAPI1 := makeJWT(map[string]any{
		"sub": "system:serviceaccount:shop:api",
		"iss": "https://oidc.cluster-a.example",
		"aud": []string{"sts.amazonaws.com"},
		"iat": t0.Unix(),
		"exp": t0.Add(time.Hour).Unix(),
		"jti": "jti-api-1",
	})
	tokAPI2 := makeJWT(map[string]any{
		"sub": "system:serviceaccount:shop:api",
		"iss": "https://oidc.cluster-a.example",
		"aud": []string{"sts.amazonaws.com"},
		"iat": now.Unix(),
		"exp": now.Add(time.Hour).Unix(),
		"jti": "jti-api-2",
	})
	tokOther := makeJWT(map[string]any{
		"sub": "system:serviceaccount:shop:other",
		"iss": "https://oidc.cluster-a.example",
		"aud": []string{"sts.amazonaws.com"},
		"iat": now.Unix(),
		"exp": now.Add(time.Hour).Unix(),
		"jti": "jti-other-2",
	})
	tokCluster := makeJWT(map[string]any{
		"sub": "system:serviceaccount:shop:api",
		"iss": "https://oidc.cluster-b.example",
		"aud": []string{"sts.alt.amazonaws.com"},
		"iat": now.Unix(),
		"exp": now.Add(time.Hour).Unix(),
		"jti": "jti-cluster-2",
		"kubernetes.io": map[string]any{
			"namespace":      "shop",
			"serviceaccount": map[string]any{"name": "api", "uid": "uid-cluster-b"},
		},
	})
	tokUserAlice := makeJWT(map[string]any{
		"sub": "alice",
		"iss": "https://idp.example",
		"aud": "shop-web",
		"iat": t0.Unix(),
		"exp": t0.Add(time.Hour).Unix(),
	})
	tokUserBob := makeJWT(map[string]any{
		"sub": "bob",
		"iss": "https://idp.example",
		"aud": "shop-web",
		"iat": now.Unix(),
		"exp": now.Add(time.Hour).Unix(),
	})

	stageLazyTest := func(t *testing.T, tc string, mocks []*models.Mock, mockReplay bool) *MockManager {
		t.Helper()
		for _, m := range mocks {
			m.TestModeInfo.IsFiltered = true
			m.TestModeInfo.Lifetime = models.LifetimePerTest
		}
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		if mockReplay {
			mm.SetMockReplaySession(true)
		}
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		mm.SetMocksWithWindow(mocks, nil, models.BaseTime, t0.Add(time.Hour))
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: tc, Start: t0, End: t0.Add(5 * time.Minute)}})
		mm.ServeExactTest(tc, mocks)
		return mm
	}

	for _, mode := range []string{"0", "1"} {
		t.Run("KEPLOY_PROVEN="+mode, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", mode)
			h := httpint.New(zap.NewNop())

			t.Run("awssts_lazy_api_other_cluster", func(t *testing.T) {
				form := func(roleArn, sessionName, tok string) string {
					v := url.Values{}
					v.Set("Action", "AssumeRoleWithWebIdentity")
					v.Set("Version", "2011-06-15")
					v.Set("RoleArn", roleArn)
					v.Set("RoleSessionName", sessionName)
					v.Set("WebIdentityToken", tok)
					return v.Encode()
				}
				const roleAPI = "arn:aws:iam::123456789012:role/shop-api"

				for _, tc := range []struct {
					name        string
					recSession  string
					tok         string
					sessionName string
					roleArn     string
					mockReplay  bool
					wantStatus  int
				}{
					{"api_fresh", "aws-go-sdk-1735190001000000000", tokAPI2, "aws-go-sdk-1735190009000000000", roleAPI, false, http.StatusOK},
					{"other_sa", "aws-go-sdk-1735190001000000000", tokOther, "aws-go-sdk-1735190009000000000", roleAPI, false, http.StatusOK},
					{"other_cluster", "aws-go-sdk-1735190001000000000", tokCluster, "aws-go-sdk-1735190009000000000", roleAPI, false, http.StatusOK},
					{"pod_name_session_unclear_served", "shop-api-7d9f8b6c5d-x2x4z", tokOther, "shop-api-7d9f8b6c5d-k8m2p", roleAPI, false, http.StatusOK},
					{"base64_uuid_session_unclear_served", "MTExMTExMTEtMTExMS00MTExLTgxMTEtMTExMTExMTExMTEx", tokOther, "MjIyMjIyMjItMjIyMi00MjIyLTgyMjItMjIyMjIyMjIyMjIy", roleAPI, false, http.StatusOK},
					{"short_hex_session_unclear_served", "session-a1b2c3d4", tokOther, "session-f9e8d7c6", roleAPI, false, http.StatusOK},
					{"date_session_served", "etl-2026-12-24", tokOther, "etl-2026-12-26", roleAPI, false, http.StatusOK},
					{"diff_role_arn_refused", "aws-go-sdk-1735190001000000000", tokOther, "aws-go-sdk-1735190009000000000", "arn:aws:iam::123456789012:role/shop-admin", false, http.StatusBadGateway},
					{"workload_vs_human_refused", "aws-go-sdk-1735190001000000000", tokUserBob, "aws-go-sdk-1735190009000000000", roleAPI, false, http.StatusBadGateway},
					{"mock_replay_refused", "aws-go-sdk-1735190001000000000", tokOther, "aws-go-sdk-1735190009000000000", roleAPI, true, http.StatusBadGateway},
				} {
					t.Run(tc.name, func(t *testing.T) {
						m := makeDynHTTPMock("aws-lazy-"+tc.name, http.MethodPost, "sts.amazonaws.com", "/",
							"application/x-www-form-urlencoded", form(roleAPI, tc.recSession, tokAPI1), `<AssumeRoleWithWebIdentityResponse/>`, t0.Add(time.Second))
						m.Spec.HTTPReq.Header["Amz-Sdk-Invocation-Id"] = "11111111-1111-4111-8111-111111111111"
						mm := stageLazyTest(t, "tc-aws-"+tc.name, []*models.Mock{m}, tc.mockReplay)
						raw := makeRawReq(http.MethodPost, "sts.amazonaws.com", "/", "application/x-www-form-urlencoded",
							form(tc.roleArn, tc.sessionName, tc.tok),
							map[string]string{"Amz-Sdk-Invocation-Id": "22222222-2222-4222-8222-222222222222"})
						st, b, _ := sendDynamicRawHTTP(t, h, mm, raw)
						if st != tc.wantStatus {
							t.Fatalf("%s: got %d %q, want %d", tc.name, st, b, tc.wantStatus)
						}
					})
				}
			})

			t.Run("azurewi_lazy_api_other_cluster", func(t *testing.T) {
				form := func(clientID, tok string) string {
					v := url.Values{}
					v.Set("grant_type", "client_credentials")
					v.Set("client_id", clientID)
					v.Set("scope", "https://management.azure.com/.default")
					v.Set("client_assertion_type", "urn:ietf:params:oauth:client-assertion-type:jwt-bearer")
					v.Set("client_assertion", tok)
					return v.Encode()
				}
				recBody := form("app-client-1", tokAPI1)
				for _, tc := range []struct {
					name       string
					clientID   string
					tok        string
					wantStatus int
				}{
					{"api_fresh", "app-client-1", tokAPI2, http.StatusOK},
					{"other_sa", "app-client-1", tokOther, http.StatusOK},
					{"other_cluster", "app-client-1", tokCluster, http.StatusOK},
					{"diff_client_id_refused", "app-client-admin", tokOther, http.StatusBadGateway},
					{"human_user_refused", "app-client-1", tokUserBob, http.StatusBadGateway},
				} {
					t.Run(tc.name, func(t *testing.T) {
						m := makeDynHTTPMock("az-lazy-"+tc.name, http.MethodPost, "login.microsoftonline.com", "/tenant/oauth2/v2.0/token",
							"application/x-www-form-urlencoded", recBody, `{"access_token":"az-ok"}`, t0.Add(time.Second))
						m.Spec.HTTPReq.Header["X-Ms-Client-Request-Id"] = "11111111-1111-4111-8111-111111111111"
						mm := stageLazyTest(t, "tc-az-"+tc.name, []*models.Mock{m}, false)
						raw := makeRawReq(http.MethodPost, "login.microsoftonline.com", "/tenant/oauth2/v2.0/token", "application/x-www-form-urlencoded",
							form(tc.clientID, tc.tok),
							map[string]string{"X-Ms-Client-Request-Id": "22222222-2222-4222-8222-222222222222"})
						st, b, _ := sendDynamicRawHTTP(t, h, mm, raw)
						if st != tc.wantStatus {
							t.Fatalf("%s: got %d %q, want %d", tc.name, st, b, tc.wantStatus)
						}
					})
				}
			})

			t.Run("googlests_and_vaultk8s_lazy_and_user_jwt_refused", func(t *testing.T) {
				// Google STS JSON body.
				for _, tc := range []struct {
					name       string
					tok        string
					wantStatus int
				}{
					{"gcp_api", tokAPI2, http.StatusOK},
					{"gcp_other", tokOther, http.StatusOK},
					{"gcp_cluster", tokCluster, http.StatusOK},
				} {
					t.Run(tc.name, func(t *testing.T) {
						recBody := fmt.Sprintf(`{"grant_type":"urn:ietf:params:oauth:grant-type:token-exchange","audience":"//iam.googleapis.com/projects/1/pools/p","subject_token":%q}`, tokAPI1)
						liveBody := fmt.Sprintf(`{"grant_type":"urn:ietf:params:oauth:grant-type:token-exchange","audience":"//iam.googleapis.com/projects/1/pools/p","subject_token":%q}`, tc.tok)
						m := makeDynHTTPMock("gcp-lazy-"+tc.name, http.MethodPost, "sts.googleapis.com", "/v1/token",
							"application/json", recBody, `{"access_token":"gcp-ok"}`, t0.Add(time.Second))
						mm := stageLazyTest(t, "tc-"+tc.name, []*models.Mock{m}, false)
						raw := makeRawReq(http.MethodPost, "sts.googleapis.com", "/v1/token", "application/json", liveBody, nil)
						if st, b, _ := sendDynamicRawHTTP(t, h, mm, raw); st != tc.wantStatus {
							t.Fatalf("%s: got %d %q, want %d", tc.name, st, b, tc.wantStatus)
						}
					})
				}

				// Vault K8s JSON body: role change MUST stay refused; human JWT alice->bob MUST stay refused.
				mVault := makeDynHTTPMock("vault-lazy", http.MethodPost, "vault.local", "/v1/auth/kubernetes/login",
					"application/json", fmt.Sprintf(`{"jwt":%q,"role":"shop-api"}`, tokAPI1), `{"auth":{"client_token":"v-ok"}}`, t0.Add(time.Second))
				mmVault := stageLazyTest(t, "tc-vault-role", []*models.Mock{mVault}, false)
				rawWrongRole := makeRawReq(http.MethodPost, "vault.local", "/v1/auth/kubernetes/login", "application/json",
					fmt.Sprintf(`{"jwt":%q,"role":"shop-admin"}`, tokOther), nil)
				if st, b, _ := sendDynamicRawHTTP(t, h, mmVault, rawWrongRole); st != http.StatusBadGateway {
					t.Fatalf("vault role change must refuse (502), got %d %q", st, b)
				}
				rawOtherSA := makeRawReq(http.MethodPost, "vault.local", "/v1/auth/kubernetes/login", "application/json",
					fmt.Sprintf(`{"jwt":%q,"role":"shop-api"}`, tokOther), nil)
				if st, b, _ := sendDynamicRawHTTP(t, h, mmVault, rawOtherSA); st != http.StatusOK {
					t.Fatalf("vault other workload SA must serve 200, got %d %q", st, b)
				}

				// Real human user JWT (alice recorded vs bob live) MUST stay refused.
				mUser := makeDynHTTPMock("user-jwt", http.MethodPost, "auth.local", "/v1/exchange",
					"application/json", fmt.Sprintf(`{"assertion":%q,"scope":"orders"}`, tokUserAlice), `{"user":"alice"}`, t0.Add(time.Second))
				mmUser := stageLazyTest(t, "tc-user-jwt", []*models.Mock{mUser}, false)
				rawBob := makeRawReq(http.MethodPost, "auth.local", "/v1/exchange", "application/json",
					fmt.Sprintf(`{"assertion":%q,"scope":"orders"}`, tokUserBob), nil)
				if st, b, _ := sendDynamicRawHTTP(t, h, mmUser, rawBob); st != http.StatusBadGateway {
					t.Fatalf("human user JWT alice->bob must refuse (502), got %d %q", st, b)
				}
			})

			t.Run("ordering_equal_sub_iss_aud_beats_differing_workload_token", func(t *testing.T) {
				form := func(sessionName, tok string) string {
					v := url.Values{}
					v.Set("Action", "AssumeRoleWithWebIdentity")
					v.Set("Version", "2011-06-15")
					v.Set("RoleArn", "arn:aws:iam::123456789012:role/shop-api")
					v.Set("RoleSessionName", sessionName)
					v.Set("WebIdentityToken", tok)
					return v.Encode()
				}
				// Record "other" FIRST and "api" SECOND so recorded order would pick "other"
				// unless workloadClaimDiffs ranks equal sub/iss/aud ahead of differing sub.
				mOther := makeDynHTTPMock("ord-other", http.MethodPost, "sts.amazonaws.com", "/",
					"application/x-www-form-urlencoded", form("aws-go-sdk-1735190001000000000", tokOther), `{"picked":"other"}`, t0.Add(1*time.Second))
				mAPI := makeDynHTTPMock("ord-api", http.MethodPost, "sts.amazonaws.com", "/",
					"application/x-www-form-urlencoded", form("aws-go-sdk-1735190002000000000", tokAPI1), `{"picked":"api"}`, t0.Add(2*time.Second))
				mm := stageLazyTest(t, "tc-order", []*models.Mock{mOther, mAPI}, false)
				raw := makeRawReq(http.MethodPost, "sts.amazonaws.com", "/", "application/x-www-form-urlencoded",
					form("aws-go-sdk-1735190009000000000", tokAPI2), nil)
				st, b, _ := sendDynamicRawHTTP(t, h, mm, raw)
				if st != http.StatusOK || b != `{"picked":"api"}` {
					t.Fatalf("equal sub/iss/aud must beat earlier differing workload token: got %d %q", st, b)
				}
			})
		})
	}
}

func TestStrictHTTP_Row105_StartupTwoUsersSwappedOrderAndRestart(t *testing.T) {
	makeJWT := func(sub string, iat int64, jti string) string {
		hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
		raw, err := json.Marshal(map[string]any{
			"sub": sub,
			"iss": "https://idp.example",
			"aud": "shop-api",
			"iat": iat,
			"exp": iat + 3600,
			"jti": jti,
		})
		if err != nil {
			t.Fatalf("marshal claims: %v", err)
		}
		pay := base64.RawURLEncoding.EncodeToString(raw)
		sig := base64.RawURLEncoding.EncodeToString([]byte("signature-material-" + jti))
		return hdr + "." + pay + "." + sig
	}

	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	now := t0.Add(24 * time.Hour)

	alice1 := makeJWT("alice", t0.Unix(), "a1")
	alice2 := makeJWT("alice", now.Unix(), "a2")
	alice3 := makeJWT("alice", now.Unix()+60, "a3")
	bob1 := makeJWT("bob", t0.Unix(), "b1")
	bob2 := makeJWT("bob", now.Unix(), "b2")
	bob3 := makeJWT("bob", now.Unix()+60, "b3")
	charlie := makeJWT("charlie", now.Unix(), "c1")

	saOther1 := makeJWT("system:serviceaccount:shop:other", t0.Unix(), "so1")
	saAPI1 := makeJWT("system:serviceaccount:shop:api", t0.Unix(), "sa1")
	saAPI2 := makeJWT("system:serviceaccount:shop:api", now.Unix(), "sa2")
	saThird := makeJWT("system:serviceaccount:shop:third", now.Unix(), "st1")

	newStartupMM := func(t *testing.T, mocks []*models.Mock) *MockManager {
		t.Helper()
		names := make([]string, 0, len(mocks))
		for _, m := range mocks {
			m.TestModeInfo.IsFiltered = false
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.LifetimeDerived = true
			m.TestModeInfo.Consume = models.ConsumeCursorSaturate
			names = append(names, m.Name)
		}
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: t0.Add(10 * time.Minute), End: t0.Add(15 * time.Minute)},
		})
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactPool("startup", names)
		return mm
	}

	for _, mode := range []string{"0", "1"} {
		t.Run("KEPLOY_PROVEN="+mode, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", mode)
			h := httpint.New(zap.NewNop())

			t.Run("id_token_json_body_swapped_order_and_restart", func(t *testing.T) {
				mAlice := makeDynHTTPMock("id-alice", http.MethodPost, "auth.local", "/v1/session",
					"application/json", fmt.Sprintf(`{"id_token":%q}`, alice1), `{"session":"alice-sess"}`, t0.Add(1*time.Second))
				mBob := makeDynHTTPMock("id-bob", http.MethodPost, "auth.local", "/v1/session",
					"application/json", fmt.Sprintf(`{"id_token":%q}`, bob1), `{"session":"bob-sess"}`, t0.Add(2*time.Second))
				mm := newStartupMM(t, []*models.Mock{mAlice, mBob})

				// Bob signs in FIRST with a fresh token -> must get bob's session, NEVER alice's.
				rBob := makeRawReq(http.MethodPost, "auth.local", "/v1/session", "application/json", fmt.Sprintf(`{"id_token":%q}`, bob2), nil)
				if st, b, _ := sendDynamicRawHTTP(t, h, mm, rBob); st != http.StatusOK || b != `{"session":"bob-sess"}` {
					t.Fatalf("bob first sign-in got %d %q, want bob-sess", st, b)
				}
				// Bob signs in a SECOND time (restart) while alice is still unused -> must still get bob's session.
				rBobRestart := makeRawReq(http.MethodPost, "auth.local", "/v1/session", "application/json", fmt.Sprintf(`{"id_token":%q}`, bob3), nil)
				if st, b, _ := sendDynamicRawHTTP(t, h, mm, rBobRestart); st != http.StatusOK || b != `{"session":"bob-sess"}` {
					t.Fatalf("bob restart sign-in got %d %q, want bob-sess", st, b)
				}
				// Alice signs in with a fresh token -> must get alice's session.
				rAlice := makeRawReq(http.MethodPost, "auth.local", "/v1/session", "application/json", fmt.Sprintf(`{"id_token":%q}`, alice2), nil)
				if st, b, _ := sendDynamicRawHTTP(t, h, mm, rAlice); st != http.StatusOK || b != `{"session":"alice-sess"}` {
					t.Fatalf("alice sign-in got %d %q, want alice-sess", st, b)
				}
				// Alice restarts -> still alice's session.
				rAliceRestart := makeRawReq(http.MethodPost, "auth.local", "/v1/session", "application/json", fmt.Sprintf(`{"id_token":%q}`, alice3), nil)
				if st, b, _ := sendDynamicRawHTTP(t, h, mm, rAliceRestart); st != http.StatusOK || b != `{"session":"alice-sess"}` {
					t.Fatalf("alice restart sign-in got %d %q, want alice-sess", st, b)
				}
			})

			t.Run("on_behalf_of_form_assertion_swapped_order_and_restart", func(t *testing.T) {
				oboForm := func(tok string) string {
					v := url.Values{}
					v.Set("grant_type", "urn:ietf:params:oauth:grant-type:jwt-bearer")
					v.Set("requested_token_use", "on_behalf_of")
					v.Set("scope", "api.read")
					v.Set("assertion", tok)
					return v.Encode()
				}
				basicClient := "Basic " + base64.StdEncoding.EncodeToString([]byte("svc-client:secret"))
				mAlice := makeDynHTTPMock("obo-alice", http.MethodPost, "idp.local", "/oauth/token",
					"application/x-www-form-urlencoded", oboForm(alice1), `{"access_token":"obo-alice"}`, t0.Add(1*time.Second))
				mAlice.Spec.HTTPReq.Header["Authorization"] = basicClient
				mBob := makeDynHTTPMock("obo-bob", http.MethodPost, "idp.local", "/oauth/token",
					"application/x-www-form-urlencoded", oboForm(bob1), `{"access_token":"obo-bob"}`, t0.Add(2*time.Second))
				mBob.Spec.HTTPReq.Header["Authorization"] = basicClient
				mm := newStartupMM(t, []*models.Mock{mAlice, mBob})

				rBob := makeRawReq(http.MethodPost, "idp.local", "/oauth/token", "application/x-www-form-urlencoded", oboForm(bob2),
					map[string]string{"Authorization": basicClient})
				if st, b, _ := sendDynamicRawHTTP(t, h, mm, rBob); st != http.StatusOK || b != `{"access_token":"obo-bob"}` {
					t.Fatalf("bob OBO first got %d %q, want obo-bob", st, b)
				}
				rAlice := makeRawReq(http.MethodPost, "idp.local", "/oauth/token", "application/x-www-form-urlencoded", oboForm(alice2),
					map[string]string{"Authorization": basicClient})
				if st, b, _ := sendDynamicRawHTTP(t, h, mm, rAlice); st != http.StatusOK || b != `{"access_token":"obo-alice"}` {
					t.Fatalf("alice OBO second got %d %q, want obo-alice", st, b)
				}
				rBob2 := makeRawReq(http.MethodPost, "idp.local", "/oauth/token", "application/x-www-form-urlencoded", oboForm(bob3),
					map[string]string{"Authorization": basicClient})
				if st, b, _ := sendDynamicRawHTTP(t, h, mm, rBob2); st != http.StatusOK || b != `{"access_token":"obo-bob"}` {
					t.Fatalf("bob OBO restart got %d %q, want obo-bob", st, b)
				}
			})

			t.Run("authorization_header_equal_body_swapped_order_and_restart", func(t *testing.T) {
				mAlice := makeDynHTTPMock("hdr-alice", http.MethodPost, "auth.local", "/v1/whoami",
					"application/json", `{}`, `{"session":"alice-hdr"}`, t0.Add(1*time.Second))
				mAlice.Spec.HTTPReq.Header["Authorization"] = "Bearer " + alice1
				mBob := makeDynHTTPMock("hdr-bob", http.MethodPost, "auth.local", "/v1/whoami",
					"application/json", `{}`, `{"session":"bob-hdr"}`, t0.Add(2*time.Second))
				mBob.Spec.HTTPReq.Header["Authorization"] = "Bearer " + bob1
				mm := newStartupMM(t, []*models.Mock{mAlice, mBob})

				rBob := makeRawReq(http.MethodPost, "auth.local", "/v1/whoami", "application/json", `{}`,
					map[string]string{"Authorization": "Bearer " + bob2})
				if st, b, _ := sendDynamicRawHTTP(t, h, mm, rBob); st != http.StatusOK || b != `{"session":"bob-hdr"}` {
					t.Fatalf("bob header first got %d %q, want bob-hdr", st, b)
				}
				rAlice := makeRawReq(http.MethodPost, "auth.local", "/v1/whoami", "application/json", `{}`,
					map[string]string{"Authorization": "Bearer " + alice2})
				if st, b, _ := sendDynamicRawHTTP(t, h, mm, rAlice); st != http.StatusOK || b != `{"session":"alice-hdr"}` {
					t.Fatalf("alice header second got %d %q, want alice-hdr", st, b)
				}
				rBob2 := makeRawReq(http.MethodPost, "auth.local", "/v1/whoami", "application/json", `{}`,
					map[string]string{"Authorization": "Bearer " + bob3})
				if st, b, _ := sendDynamicRawHTTP(t, h, mm, rBob2); st != http.StatusOK || b != `{"session":"bob-hdr"}` {
					t.Fatalf("bob header restart got %d %q, want bob-hdr", st, b)
				}
			})

			t.Run("unrecorded_person_and_workload_sa_ranking", func(t *testing.T) {
				// Single-user recording: unrecorded live person (CI account) drops nothing
				// in default mode (KEPLOY_PROVEN=0); strict proven mode (KEPLOY_PROVEN=1)
				// refuses differing human user JWTs.
				mAliceOnly := makeDynHTTPMock("only-alice", http.MethodPost, "auth.local", "/v1/session",
					"application/json", fmt.Sprintf(`{"id_token":%q}`, alice1), `{"session":"alice-only"}`, t0.Add(1*time.Second))
				mmOnly := newStartupMM(t, []*models.Mock{mAliceOnly})
				rCharlie := makeRawReq(http.MethodPost, "auth.local", "/v1/session", "application/json", fmt.Sprintf(`{"id_token":%q}`, charlie), nil)
				st, b, _ := sendDynamicRawHTTP(t, h, mmOnly, rCharlie)
				if mode == "0" && (st != http.StatusOK || b != `{"session":"alice-only"}`) {
					t.Fatalf("unrecorded CI person must not be dropped in mode 0: got %d %q", st, b)
				}
				if mode == "1" && st != http.StatusBadGateway {
					t.Fatalf("strict proven mode must refuse differing human user JWT: got %d %q", st, b)
				}

				// Workload tokens at startup: equal SA ranks first, unrecorded SA still answered.
				mOther := makeDynHTTPMock("wl-other", http.MethodPost, "vault.local", "/v1/auth/kubernetes/login",
					"application/json", fmt.Sprintf(`{"jwt":%q,"role":"shop-api"}`, saOther1), `{"sa":"other"}`, t0.Add(1*time.Second))
				mAPI := makeDynHTTPMock("wl-api", http.MethodPost, "vault.local", "/v1/auth/kubernetes/login",
					"application/json", fmt.Sprintf(`{"jwt":%q,"role":"shop-api"}`, saAPI1), `{"sa":"api"}`, t0.Add(2*time.Second))
				mmWL := newStartupMM(t, []*models.Mock{mOther, mAPI})
				rAPI := makeRawReq(http.MethodPost, "vault.local", "/v1/auth/kubernetes/login", "application/json",
					fmt.Sprintf(`{"jwt":%q,"role":"shop-api"}`, saAPI2), nil)
				if st, b, _ := sendDynamicRawHTTP(t, h, mmWL, rAPI); st != http.StatusOK || b != `{"sa":"api"}` {
					t.Fatalf("equal workload SA must beat earlier differing SA: got %d %q", st, b)
				}
				rThird := makeRawReq(http.MethodPost, "vault.local", "/v1/auth/kubernetes/login", "application/json",
					fmt.Sprintf(`{"jwt":%q,"role":"shop-api"}`, saThird), nil)
				if st, b, _ := sendDynamicRawHTTP(t, h, mmWL, rThird); st != http.StatusOK {
					t.Fatalf("unrecorded workload SA must stay answered (never refused): got %d %q", st, b)
				}
			})

			t.Run("credential_nested_and_masked_recordings_swapped_and_restart", func(t *testing.T) {
				// Realistic 342-char RS256-like signature padding.
				makeRS256JWT := func(sub string, iat int64, jti string) string {
					hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT","kid":"k1"}`))
					raw, err := json.Marshal(map[string]any{
						"sub":   sub,
						"email": sub + "@example.test",
						"iss":   "https://login.example.test",
						"aud":   "shop-web",
						"iat":   iat,
						"exp":   iat + 3600,
						"jti":   jti,
					})
					if err != nil {
						t.Fatalf("marshal claims: %v", err)
					}
					pay := base64.RawURLEncoding.EncodeToString(raw)
					sigSeed := strings.Repeat(jti+"-rs256-sig-material-", 15)
					sig := base64.RawURLEncoding.EncodeToString([]byte(sigSeed[:256]))
					return hdr + "." + pay + "." + sig
				}
				a1 := makeRS256JWT("00u-alice", t0.Unix(), "rs-a1")
				a2 := makeRS256JWT("00u-alice", now.Unix(), "rs-a2")
				a3 := makeRS256JWT("00u-alice", now.Unix()+60, "rs-a3")
				b1 := makeRS256JWT("00u-bob", t0.Unix(), "rs-b1")
				b2 := makeRS256JWT("00u-bob", now.Unix(), "rs-b2")
				b3 := makeRS256JWT("00u-bob", now.Unix()+60, "rs-b3")

				// 1. Google credential form field on /v1/login (auth/login path).
				credForm := func(tok string) string {
					return "credential=" + url.QueryEscape(tok) + "&g_csrf_token=3f2a9c1d7e"
				}
				mCredA := makeDynHTTPMock("cred-alice", http.MethodPost, "auth.local", "/v1/login",
					"application/x-www-form-urlencoded", credForm(a1), `{"user":"alice"}`, t0.Add(1*time.Second))
				mCredB := makeDynHTTPMock("cred-bob", http.MethodPost, "auth.local", "/v1/login",
					"application/x-www-form-urlencoded", credForm(b1), `{"user":"bob"}`, t0.Add(2*time.Second))
				mmCred := newStartupMM(t, []*models.Mock{mCredA, mCredB})
				for _, tc := range []struct {
					name, tok, want string
				}{
					{"bob-first", b2, `{"user":"bob"}`},
					{"bob-repeat-before-alice", b3, `{"user":"bob"}`},
					{"alice-second", a2, `{"user":"alice"}`},
					{"alice-restart", a3, `{"user":"alice"}`},
				} {
					r := makeRawReq(http.MethodPost, "auth.local", "/v1/login", "application/x-www-form-urlencoded", credForm(tc.tok), nil)
					if st, b, _ := sendDynamicRawHTTP(t, h, mmCred, r); st != http.StatusOK || b != tc.want {
						t.Fatalf("credential %s got %d %q, want %s", tc.name, st, b, tc.want)
					}
				}

				// 2. Masked id_token + scrambled Authorization: Basic header.
				basicLive := "Basic " + base64.StdEncoding.EncodeToString([]byte("shop-web:client-secret"))
				mBasicA := makeDynHTTPMock("idbasic-alice", http.MethodPost, "auth.local", "/login-idbasic/session",
					"application/json", fmt.Sprintf(`{"id_token":%q,"client":"shop-web"}`, a1), `{"user":"alice"}`, t0.Add(1*time.Second))
				mBasicA.Spec.HTTPReq.Header["Authorization"] = "Xyzzy ScrambledHeaderValueAlice001"
				mBasicA.Noise = []string{`^Xyzzy ScrambledHeaderValueAlice001$`}
				mBasicB := makeDynHTTPMock("idbasic-bob", http.MethodPost, "auth.local", "/login-idbasic/session",
					"application/json", fmt.Sprintf(`{"id_token":%q,"client":"shop-web"}`, b1), `{"user":"bob"}`, t0.Add(2*time.Second))
				mBasicB.Spec.HTTPReq.Header["Authorization"] = "Xyzzy ScrambledHeaderValueBob002"
				mBasicB.Noise = []string{`^Xyzzy ScrambledHeaderValueBob002$`}
				mmBasic := newStartupMM(t, []*models.Mock{mBasicA, mBasicB})
				for _, tc := range []struct {
					name, tok, want string
				}{
					{"bob-first", b2, `{"user":"bob"}`},
					{"alice-second", a2, `{"user":"alice"}`},
					{"bob-restart", b3, `{"user":"bob"}`},
					{"alice-restart", a3, `{"user":"alice"}`},
				} {
					r := makeRawReq(http.MethodPost, "auth.local", "/login-idbasic/session", "application/json",
						fmt.Sprintf(`{"id_token":%q,"client":"shop-web"}`, tc.tok), map[string]string{"Authorization": basicLive})
					if st, b, _ := sendDynamicRawHTTP(t, h, mmBasic, r); st != http.StatusOK || b != tc.want {
						t.Fatalf("masked idbasic %s got %d %q, want %s", tc.name, st, b, tc.want)
					}
				}

				// 3. Nested JSON {"auth":{"id_token":...}} with bob first and restarts.
				mNestA := makeDynHTTPMock("nest-alice", http.MethodPost, "auth.local", "/login-nested/session",
					"application/json", fmt.Sprintf(`{"auth":{"id_token":%q,"provider":"google"},"client":"shop-web"}`, a1), `{"user":"alice"}`, t0.Add(1*time.Second))
				mNestB := makeDynHTTPMock("nest-bob", http.MethodPost, "auth.local", "/login-nested/session",
					"application/json", fmt.Sprintf(`{"auth":{"id_token":%q,"provider":"google"},"client":"shop-web"}`, b1), `{"user":"bob"}`, t0.Add(2*time.Second))
				mmNest := newStartupMM(t, []*models.Mock{mNestA, mNestB})
				for _, tc := range []struct {
					name, tok, want string
				}{
					{"bob-first", b2, `{"user":"bob"}`},
					{"alice-second", a2, `{"user":"alice"}`},
					{"bob-restart", b3, `{"user":"bob"}`},
					{"alice-restart", a3, `{"user":"alice"}`},
				} {
					r := makeRawReq(http.MethodPost, "auth.local", "/login-nested/session", "application/json",
						fmt.Sprintf(`{"auth":{"id_token":%q,"provider":"google"},"client":"shop-web"}`, tc.tok), nil)
					if st, b, _ := sendDynamicRawHTTP(t, h, mmNest, r); st != http.StatusOK || b != tc.want {
						t.Fatalf("nested %s got %d %q, want %s", tc.name, st, b, tc.want)
					}
				}

				// 4. Masked OBO where obfuscation scrambled assertion so the recording
				// cannot tell who is who: earliest recording first (alice), never
				// saturating on bob after restart or swapping alice in bob-first.
				mMaskOboA := makeDynHTTPMock("mask-obo-alice", http.MethodPost, "auth.local", "/login-obo-start/session",
					"application/x-www-form-urlencoded",
					"grant_type=urn%3Aietf%3Aparams%3Aoauth%3Agrant-type%3Ajwt-bearer&assertion=scrambledA.part2A.sigA&scope=orders.read",
					`{"user":"alice"}`, t0.Add(1*time.Second))
				mMaskOboA.Noise = []string{`^assertion=[^&]+$`}
				mMaskOboB := makeDynHTTPMock("mask-obo-bob", http.MethodPost, "auth.local", "/login-obo-start/session",
					"application/x-www-form-urlencoded",
					"grant_type=urn%3Aietf%3Aparams%3Aoauth%3Agrant-type%3Ajwt-bearer&assertion=scrambledB.part2B.sigB&scope=orders.read",
					`{"user":"bob"}`, t0.Add(2*time.Second))
				mMaskOboB.Noise = []string{`^assertion=[^&]+$`}
				mmMaskObo := newStartupMM(t, []*models.Mock{mMaskOboA, mMaskOboB})
				oboLive := func(tok string) string {
					return "grant_type=urn%3Aietf%3Aparams%3Aoauth%3Agrant-type%3Ajwt-bearer&assertion=" + url.QueryEscape(tok) + "&scope=orders.read"
				}
				// Bob first -> gets earliest (alice); alice second -> ALSO gets earliest (alice), matching 3.13.23.
				rMaskBob := makeRawReq(http.MethodPost, "auth.local", "/login-obo-start/session", "application/x-www-form-urlencoded", oboLive(b2), nil)
				if st, b, _ := sendDynamicRawHTTP(t, h, mmMaskObo, rMaskBob); st != http.StatusOK || b != `{"user":"alice"}` {
					t.Fatalf("masked OBO bob first got %d %q, want earliest alice", st, b)
				}
				rMaskAlice := makeRawReq(http.MethodPost, "auth.local", "/login-obo-start/session", "application/x-www-form-urlencoded", oboLive(a2), nil)
				if st, b, _ := sendDynamicRawHTTP(t, h, mmMaskObo, rMaskAlice); st != http.StatusOK || b != `{"user":"alice"}` {
					t.Fatalf("masked OBO alice second got %d %q, want earliest alice", st, b)
				}
				// Restart -> alice still gets earliest (alice), never saturating to bob.
				rMaskAlice2 := makeRawReq(http.MethodPost, "auth.local", "/login-obo-start/session", "application/x-www-form-urlencoded", oboLive(a3), nil)
				if st, b, _ := sendDynamicRawHTTP(t, h, mmMaskObo, rMaskAlice2); st != http.StatusOK || b != `{"user":"alice"}` {
					t.Fatalf("masked OBO alice restart got %d %q, want earliest alice", st, b)
				}

				// 5. Same-host-first invariant: a same-host recording must beat a
				// foreign-host recording even when the foreign-host recording carries livePerson.
				mSameHost := makeDynHTTPMock("same-host-a", http.MethodPost, "primary.local", "/v1/session",
					"application/json", `{"id_token":"scrambled.payload.sig"}`, `{"host":"primary"}`, t0.Add(1*time.Second))
				mSameHost.Noise = []string{`^scrambled\.payload\.sig$`}
				mOtherHost := makeDynHTTPMock("other-host-b", http.MethodPost, "secondary.local", "/v1/session",
					"application/json", fmt.Sprintf(`{"id_token":%q}`, b1), `{"host":"secondary"}`, t0.Add(2*time.Second))
				mmHost := newStartupMM(t, []*models.Mock{mSameHost, mOtherHost})
				rPrimary := makeRawReq(http.MethodPost, "primary.local", "/v1/session", "application/json",
					fmt.Sprintf(`{"id_token":%q}`, b2), nil)
				if st, b, _ := sendDynamicRawHTTP(t, h, mmHost, rPrimary); st != http.StatusOK || b != `{"host":"primary"}` {
					t.Fatalf("same-host recording must beat cross-host recording: got %d %q", st, b)
				}
			})

			t.Run("cached_person_500_recordings_scale", func(t *testing.T) {
				mocks := make([]*models.Mock, 0, 500)
				for i := 0; i < 498; i++ {
					tok := makeJWT(fmt.Sprintf("user-%03d", i), t0.Unix(), fmt.Sprintf("u%03d", i))
					mocks = append(mocks, makeDynHTTPMock(
						fmt.Sprintf("scale-%03d", i), http.MethodPost, "auth.local", "/v1/scale-login",
						"application/json", fmt.Sprintf(`{"id_token":%q}`, tok),
						fmt.Sprintf(`{"u":%d}`, i), t0.Add(time.Duration(i+1)*time.Millisecond),
					))
				}
				mocks = append(mocks,
					makeDynHTTPMock("scale-alice", http.MethodPost, "auth.local", "/v1/scale-login",
						"application/json", fmt.Sprintf(`{"id_token":%q}`, alice1), `{"u":"alice"}`, t0.Add(600*time.Millisecond)),
					makeDynHTTPMock("scale-bob", http.MethodPost, "auth.local", "/v1/scale-login",
						"application/json", fmt.Sprintf(`{"id_token":%q}`, bob1), `{"u":"bob"}`, t0.Add(601*time.Millisecond)),
				)
				mm := newStartupMM(t, mocks)
				for _, tc := range []struct {
					tok, want string
				}{
					{bob2, `{"u":"bob"}`},
					{alice2, `{"u":"alice"}`},
					{bob3, `{"u":"bob"}`},
					{alice3, `{"u":"alice"}`},
				} {
					r := makeRawReq(http.MethodPost, "auth.local", "/v1/scale-login", "application/json",
						fmt.Sprintf(`{"id_token":%q}`, tc.tok), nil)
					if st, b, _ := sendDynamicRawHTTP(t, h, mm, r); st != http.StatusOK || b != tc.want {
						t.Fatalf("500-recording scale sign-in got %d %q, want %s", st, b, tc.want)
					}
				}
			})
		})
	}
}

func TestStrictHTTP_Hunt1And2_ReadOnlyPostRepeatAndGiantDynamicVal(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	t.Run("hunt1_readonly_post_exact_repeat_allowed_writes_refused", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "0")
		h := httpint.New(zap.NewNop())

		mGQLRead := makeDynHTTPMock("gql-read", http.MethodPost, "gql.local", "/graphql",
			"application/json", `{"query":"query { me { id } }"}`, `{"data":{"me":{"id":"u1"}}}`, t0.Add(1*time.Second))
		mGQLWrite := makeDynHTTPMock("gql-write", http.MethodPost, "gql.local", "/graphql",
			"application/json", `{"query":"mutation { createOrder { id } }"}`, `{"data":{"createOrder":{"id":"o1"}}}`, t0.Add(2*time.Second))
		mESSearch := makeDynHTTPMock("es-search", http.MethodPost, "es.local", "/items/_search",
			"application/json", `{"query":{"match":{"sku":"abc"}}}`, `{"hits":{"total":1}}`, t0.Add(3*time.Second))
		mDDBGet := makeDynHTTPMock("ddb-get", http.MethodPost, "ddb.local", "/",
			"application/x-amz-json-1.0", `{"TableName":"users","Key":{"id":{"S":"u1"}}}`, `{"Item":{"id":{"S":"u1"}}}`, t0.Add(4*time.Second))
		mDDBGet.Spec.HTTPReq.Header["X-Amz-Target"] = "DynamoDB_20120810.GetItem"
		mOrderWrite := makeDynHTTPMock("order-write", http.MethodPost, "api.local", "/v1/orders",
			"application/json", `{"item":"book","qty":1}`, `{"order":"o1"}`, t0.Add(5*time.Second))

		mm := stageFilledDynamicMM(t, "tc-hunt1-post-read",
			[]*models.Mock{mGQLRead, mGQLWrite, mESSearch, mDDBGet, mOrderWrite}, t0)

		// Read-only POSTs repeated twice (identical) must both return 200.
		for _, tc := range []struct {
			name, host, path, ct, body, want string
			hdr                              map[string]string
		}{
			{"graphql_query", "gql.local", "/graphql", "application/json", `{"query":"query { me { id } }"}`, `{"data":{"me":{"id":"u1"}}}`, nil},
			{"es_search", "es.local", "/items/_search", "application/json", `{"query":{"match":{"sku":"abc"}}}`, `{"hits":{"total":1}}`, nil},
			{"ddb_getitem", "ddb.local", "/", "application/x-amz-json-1.0", `{"TableName":"users","Key":{"id":{"S":"u1"}}}`, `{"Item":{"id":{"S":"u1"}}}`, map[string]string{"X-Amz-Target": "DynamoDB_20120810.GetItem"}},
		} {
			for attempt := 1; attempt <= 2; attempt++ {
				r := makeRawReq(http.MethodPost, tc.host, tc.path, tc.ct, tc.body, tc.hdr)
				if st, b, _ := sendDynamicRawHTTP(t, h, mm, r); st != http.StatusOK || b != tc.want {
					t.Fatalf("hunt1 %s attempt %d got %d %q, want 200 %s", tc.name, attempt, st, b, tc.want)
				}
			}
		}

		// Mutations and plain writes must STILL be refused on repeat (2nd call = 502).
		for _, tc := range []struct {
			name, host, path, body string
		}{
			{"graphql_mutation", "gql.local", "/graphql", `{"query":"mutation { createOrder { id } }"}`},
			{"plain_post_write", "api.local", "/v1/orders", `{"item":"book","qty":1}`},
		} {
			r1 := makeRawReq(http.MethodPost, tc.host, tc.path, "application/json", tc.body, nil)
			if st, _, _ := sendDynamicRawHTTP(t, h, mm, r1); st != http.StatusOK {
				t.Fatalf("hunt1 %s attempt 1 got %d, want 200", tc.name, st)
			}
			r2 := makeRawReq(http.MethodPost, tc.host, tc.path, "application/json", tc.body, nil)
			if st, _, _ := sendDynamicRawHTTP(t, h, mm, r2); st != http.StatusBadGateway {
				t.Fatalf("hunt1 %s attempt 2 must be refused 502, got %d", tc.name, st)
			}
		}
	})

	t.Run("hunt2_giant_route_dynamicval_serves_uuid_refuses_word_change", func(t *testing.T) {
		for _, mode := range []string{"0", "1"} {
			t.Run("KEPLOY_PROVEN="+mode, func(t *testing.T) {
				t.Setenv("KEPLOY_PROVEN", mode)
				h := httpint.New(zap.NewNop())

				mUUID := makeDynHTTPMock("giant-aws-uuid", http.MethodPost, "aws.local", "/",
					"application/json",
					`{"op":"put","clientToken":"9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d","sku":"widget"}`,
					`{"ok":true,"from":"giant-aws-uuid"}`, t0.Add(1*time.Second))
				mm := stageFilledDynamicMM(t, "tc-hunt2-giant", []*models.Mock{mUUID}, t0)
				gdb := &giantCohortTestDB{MockManager: mm}

				// Plain-word change on giant route must still be refused 502.
				rBad := makeRawReq(http.MethodPost, "aws.local", "/", "application/json",
					`{"op":"delete","clientToken":"9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d","sku":"widget"}`, nil)
				if st, _, _ := sendDynamicRawHTTP(t, h, gdb, rBad); st != http.StatusBadGateway {
					t.Fatalf("hunt2 giant plain-word change must be refused 502, got %d", st)
				}

				// Fresh app-minted UUID on giant route (>4096 cohort) must be served 200.
				rFresh := makeRawReq(http.MethodPost, "aws.local", "/", "application/json",
					`{"op":"put","clientToken":"109156be-c4fb-41ea-b1b4-efe1671c5836","sku":"widget"}`, nil)
				if st, b, _ := sendDynamicRawHTTP(t, h, gdb, rFresh); st != http.StatusOK || b != `{"ok":true,"from":"giant-aws-uuid"}` {
					t.Fatalf("hunt2 giant dynamic UUID got %d %q, want 200 giant-aws-uuid", st, b)
				}
			})
		}
	})
}

func TestStrictHTTP_RuleA_Row116_Row118_And_Hunt1b(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	day2 := t0.Add(24 * time.Hour)
	nextMonth := time.Date(2027, 1, 24, 10, 0, 0, 0, time.UTC)

	newOutsideMM := func(t *testing.T, mocks []*models.Mock, allRecorded []*models.Mock, windows []models.TestWindow, now time.Time) *MockManager {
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
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		if len(windows) > 0 {
			mm.SeedRecordedWindows(windows)
		}
		if len(allRecorded) == 0 {
			allRecorded = mocks
		}
		wireRecordedAllForTest(mm, allRecorded)
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, now.Add(24*time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, names)
		return mm
	}

	t.Run("row116_dated_path_inside_and_outside_plus_wrong_day_refusal", func(t *testing.T) {
		for _, mode := range []string{"0", "1"} {
			t.Run("KEPLOY_PROVEN="+mode, func(t *testing.T) {
				t.Setenv("KEPLOY_PROVEN", mode)
				h := httpint.New(zap.NewNop())

				// Inside-test daily and monthly dated path writes with non-empty JSON bodies.
				cases := []struct {
					name      string
					method    string
					recPath   string
					livePath  string
					wrongPath string
					now       time.Time
				}{
					{"iso_day", http.MethodPost, "/v1/events/2026-12-24", "/v1/events/2026-12-25", "/v1/events/2026-12-20", day2},
					{"underscore_day", http.MethodPut, "/logs_2026_12_24/doc", "/logs_2026_12_25/doc", "/logs_2026_12_20/doc", day2},
					{"dot_day_long", http.MethodPost, "/indices/events-2026.12.24/_doc", "/indices/events-2026.12.25/_doc", "/indices/events-2026.12.20/_doc", day2},
					{"compact_day", http.MethodPost, "/logs_20261224/write", "/logs_20261225/write", "/logs_20261220/write", day2},
					{"underscore_month", http.MethodPost, "/reports/events_2026_12/write", "/reports/events_2027_01/write", "/reports/events_2026_05/write", nextMonth},
					{"iso_month", http.MethodPost, "/reports/2026-12/write", "/reports/2027-01/write", "/reports/2026-05/write", nextMonth},
				}
				for _, tc := range cases {
					t.Run("inside_"+tc.name, func(t *testing.T) {
						m := makeDynHTTPMock("r116-in-"+tc.name, tc.method, "api.local", tc.recPath,
							"application/json", `{"ok":1}`, `{"stored":true}`, t0.Add(time.Second))
						mm, _, _ := runSingleOpenTestMM(t, []*models.Mock{m}, tc.now, "")
						if st, b := sendRawHTTPWithHeaders(t, h, mm, tc.method, "api.local", tc.wrongPath,
							"application/json", `{"ok":1}`, nil); st != http.StatusBadGateway {
							t.Fatalf("inside wrong date %s must be refused 502, got %d %q", tc.wrongPath, st, b)
						}
						if st, b := sendRawHTTPWithHeaders(t, h, mm, tc.method, "api.local", tc.livePath,
							"application/json", `{"ok":1}`, nil); st != http.StatusOK || b != `{"stored":true}` {
							t.Fatalf("inside valid date %s got %d %q, want 200", tc.livePath, st, b)
						}
					})
					t.Run("outside_"+tc.name, func(t *testing.T) {
						m := makeDynHTTPMock("r116-out-"+tc.name, tc.method, "api.local", tc.recPath,
							"application/json", `{"ok":1}`, `{"stored":"outside"}`, t0.Add(time.Second))
						mm := newOutsideMM(t, []*models.Mock{m}, nil, nil, tc.now)
						if st, b := sendRawHTTPWithHeaders(t, h, mm, tc.method, "api.local", tc.livePath,
							"application/json", `{"ok":1}`, nil); st != http.StatusOK || b != `{"stored":"outside"}` {
							t.Fatalf("outside valid date %s got %d %q, want 200", tc.livePath, st, b)
						}
					})
				}
			})
		}
	})

	t.Run("ruleA_outside_second_look_non_consuming_and_future_test_safe", func(t *testing.T) {
		for _, mode := range []string{"0", "1"} {
			t.Run("KEPLOY_PROVEN="+mode, func(t *testing.T) {
				t.Setenv("KEPLOY_PROVEN", mode)
				h := httpint.New(zap.NewNop())
				testStart := t0.Add(10 * time.Second)
				testEnd := t0.Add(20 * time.Second)

				mBg := makeDynHTTPMock("rulea-bg", http.MethodPost, "api.local", "/v1/events",
					"application/json", `{"job":"a","n":1}`, `{"id":10}`, t0.Add(2*time.Second))
				mFuture := makeDynHTTPMock("rulea-future", http.MethodPost, "api.local", "/v1/events",
					"application/json", `{"job":"t2","n":2}`, `{"id":20}`, testStart.Add(2*time.Second))
				mBg.Spec.HTTPReq.Header["X-Tenant"] = "alpha"
				mFuture.Spec.HTTPReq.Header["X-Tenant"] = "alpha"

				mm := newOutsideMM(t, []*models.Mock{mBg, mFuture}, nil,
					[]models.TestWindow{{TestCase: "test-2", Start: testStart, End: testEnd}}, t0.Add(30*time.Second))

				// Call 1: in default mode (KEPLOY_PROVEN=0), consumes unused unowned mBg;
				// under KEPLOY_PROVEN=1, changed outside writes without Rule A second look are refused.
				st1, b1 := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/v1/events",
					"application/json", `{"job":"a","n":99}`, map[string]string{"X-Tenant": "alpha"})
				if mode == "1" {
					if st1 != http.StatusBadGateway {
						t.Fatalf("KEPLOY_PROVEN=1 changed outside write must refuse 502, got %d %q", st1, b1)
					}
					// Control: future test's own exact call must STILL get its own answer mFuture.
					if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/v1/events",
						"application/json", `{"job":"t2","n":2}`, map[string]string{"X-Tenant": "alpha"}); st != http.StatusOK || b != `{"id":20}` {
						t.Fatalf("ruleA future-test control got %d %q, want 200 id=20", st, b)
					}
					return
				}
				if st1 != http.StatusOK || b1 != `{"id":10}` {
					t.Fatalf("ruleA call 1 got %d %q, want 200 id=10", st1, b1)
				}
				// Call 2 (one POST more on single unowned recording): outside-of-test
				// second look repeats the single unowned recording (matching v3.13.23)
				// without stealing future-test mFuture.
				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/v1/events",
					"application/json", `{"job":"a","n":100}`, map[string]string{"X-Tenant": "alpha"}); st != http.StatusOK || b != `{"id":10}` {
					t.Fatalf("outside second look call 2 (single unowned recording repeat) got %d %q, want 200 id=10", st, b)
				}
				// Control: future test's own exact call must STILL get its own answer mFuture.
				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/v1/events",
					"application/json", `{"job":"t2","n":2}`, map[string]string{"X-Tenant": "alpha"}); st != http.StatusOK || b != `{"id":20}` {
					t.Fatalf("ruleA future-test control got %d %q, want 200 id=20", st, b)
				}
				// Wall (b): different X-Tenant must STAY refused 502.
				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/v1/events",
					"application/json", `{"job":"a","n":101}`, map[string]string{"X-Tenant": "beta"}); st != http.StatusBadGateway {
					t.Fatalf("ruleA wall(b) other tenant must stay refused 502, got %d %q", st, b)
				}
			})
		}
	})

	t.Run("row118_afteranswer_exact_recording_in_set_blocks_unrelated_outside_tie", func(t *testing.T) {
		for _, mode := range []string{"0", "1"} {
			t.Run("KEPLOY_PROVEN="+mode, func(t *testing.T) {
				t.Setenv("KEPLOY_PROVEN", mode)
				h := httpint.New(zap.NewNop())
				testStart := t0.Add(10 * time.Second)
				testEnd := t0.Add(20 * time.Second)

				// m143 belongs to ended test-1 (in full recorded set, not in outside pool).
				m143 := makeDynHTTPMock("audit-143", http.MethodPost, "api.local", "/v1/audit",
					"application/json", `{"id":143,"event":"done"}`, `{"saved":143}`, testStart.Add(2*time.Second))
				m143.TestModeInfo.IsFiltered = true
				m143.TestModeInfo.Lifetime = models.LifetimePerTest
				// Unrelated unowned recordings in outside pool.
				m87 := makeDynHTTPMock("audit-87", http.MethodPost, "api.local", "/v1/audit",
					"application/json", `{"id":87,"event":"bg"}`, `{"saved":87}`, t0.Add(1*time.Second))
				m88 := makeDynHTTPMock("audit-88", http.MethodPost, "api.local", "/v1/audit",
					"application/json", `{"id":88,"event":"bg"}`, `{"saved":88}`, t0.Add(2*time.Second))

				mm := newOutsideMM(t, []*models.Mock{m87, m88}, []*models.Mock{m87, m88, m143},
					[]models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}}, t0.Add(30*time.Second))

				st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/v1/audit",
					"application/json", `{"id":143,"event":"done"}`, nil)
				if st == http.StatusOK && b != `{"saved":143}` {
					t.Fatalf("row118 afteranswer served unrelated recording %q instead of 143 or refusal", b)
				}
			})
		}
	})

	t.Run("row118_echoed_uuid_register_allowed_at_start_and_gap_plain_word_refused", func(t *testing.T) {
		for _, mode := range []string{"0", "1"} {
			for _, phase := range []string{"start", "gap"} {
				t.Run("KEPLOY_PROVEN="+mode+"/"+phase, func(t *testing.T) {
					t.Setenv("KEPLOY_PROVEN", mode)
					h := httpint.New(zap.NewNop())
					testStart := t0.Add(10 * time.Second)
					testEnd := t0.Add(20 * time.Second)
					recBase := t0.Add(1 * time.Second)
					if phase == "gap" {
						recBase = testEnd.Add(1 * time.Second)
					}

					// Two recorded app-minted UUID register writes that echo instance in the answer.
					mReg1 := makeDynHTTPMock("reg-1", http.MethodPost, "api.local", "/register",
						"application/json", `{"instance":"7b4e9c12-3f8a-4d5b-9e6c-1a2b3c4d5e6f"}`,
						`{"instance":"7b4e9c12-3f8a-4d5b-9e6c-1a2b3c4d5e6f","ok":true}`, recBase)
					mReg2 := makeDynHTTPMock("reg-2", http.MethodPost, "api.local", "/register",
						"application/json", `{"instance":"c9f0a341-8b2d-4c7e-a519-8e7d6c5b4a3f"}`,
						`{"instance":"c9f0a341-8b2d-4c7e-a519-8e7d6c5b4a3f","ok":true}`, recBase.Add(time.Second))
					// Two recorded plain-word writes that echo the plain word in the answer.
					mWord1 := makeDynHTTPMock("word-1", http.MethodPost, "api.local", "/items",
						"application/json", `{"name":"alpha","event":"bg"}`, `{"saved":"alpha"}`, recBase.Add(2*time.Second))
					mWord2 := makeDynHTTPMock("word-2", http.MethodPost, "api.local", "/items",
						"application/json", `{"name":"beta","event":"bg"}`, `{"saved":"beta"}`, recBase.Add(3*time.Second))

					t1Mock := makeDynHTTPMock("t1-ping", http.MethodGet, "api.local", "/ping", "", "", `{"ok":1}`, testStart.Add(time.Second))
					t1Mock.TestModeInfo.IsFiltered = true
					t1Mock.TestModeInfo.Lifetime = models.LifetimePerTest

					out := []*models.Mock{mReg1, mReg2, mWord1, mWord2}
					all := []*models.Mock{mReg1, mReg2, mWord1, mWord2, t1Mock}
					mm := newOutsideMM(t, out, all,
						[]models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}}, t0.Add(30*time.Second))
					if phase == "gap" {
						mm.ServeExactTest("test-1", []*models.Mock{t1Mock})
						mm.CloseActiveTestWindow()
						mm.ServeExactPool(models.PoolKeyNone, []string{mReg1.Name, mReg2.Name, mWord1.Name, mWord2.Name})
					}

					st1, b1 := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/register",
						"application/json", `{"instance":"4e8d2a91-6c3b-4f1e-b842-9f0e1d2c3b4a"}`, nil)
					st2, b2 := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/register",
						"application/json", `{"instance":"a1d7f509-2e4c-4a8b-8361-5c4b3a29180f"}`, nil)
					// v3.13.23 M0 echoed wrong recorded instance UUIDs (c9f0.../7b4e...
					// for live 4e8d.../a1d7...); M1 refused both. Refusal is right.
					if st1 != http.StatusBadGateway || st2 != http.StatusBadGateway {
						t.Fatalf("non-correlated echoed UUID register (%s, proven=%s): want 502 refusals, got (%d %q) and (%d %q)",
							phase, mode, st1, b1, st2, b2)
					}

					stW, bW := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/items",
						"application/json", `{"name":"zebra","event":"bg"}`, nil)
					if stW != http.StatusBadGateway {
						t.Fatalf("echoed plain-word write (%s, proven=%s): want 502 refusal, got %d %q", phase, mode, stW, bW)
					}
				})
			}
		}
	})

	t.Run("hunt1b_f1_retried_masked_signin_503_to_200", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "0")
		h := httpint.New(zap.NewNop())
		aliceTok := strings.TrimPrefix(makeNoonTestJWT("alice", 1900000001), "Bearer ")

		m503 := makeDynHTTPMock("masked-retry-1", http.MethodPost, "sts.local", "/oauth/token",
			"application/x-www-form-urlencoded",
			"grant_type=client_credentials&client_assertion=MASKED_SAME_BODY",
			`{"error":"busy"}`, t0.Add(1*time.Second))
		m503.Spec.HTTPResp.StatusCode = http.StatusServiceUnavailable
		m503.Noise = []string{"MASKED_SAME_BODY"}
		m503.TestModeInfo.Consume = models.ConsumeCursorSaturate

		m200 := makeDynHTTPMock("masked-retry-2", http.MethodPost, "sts.local", "/oauth/token",
			"application/x-www-form-urlencoded",
			"grant_type=client_credentials&client_assertion=MASKED_SAME_BODY",
			`{"access_token":"ok"}`, t0.Add(2*time.Second))
		m200.Noise = []string{"MASKED_SAME_BODY"}
		m200.TestModeInfo.Consume = models.ConsumeCursorSaturate

		mm := stageFilledDynamicMM(t, "tc-hunt1b-f1", []*models.Mock{m503, m200}, t0)
		liveBody := "grant_type=client_credentials&client_assertion=" + aliceTok
		r1 := makeRawReq(http.MethodPost, "sts.local", "/oauth/token", "application/x-www-form-urlencoded", liveBody, nil)
		st1, b1, _ := sendDynamicRawHTTP(t, h, mm, r1)
		r2 := makeRawReq(http.MethodPost, "sts.local", "/oauth/token", "application/x-www-form-urlencoded", liveBody, nil)
		st2, b2, _ := sendDynamicRawHTTP(t, h, mm, r2)
		if st1 != http.StatusServiceUnavailable || st2 != http.StatusOK || b2 != `{"access_token":"ok"}` {
			t.Fatalf("hunt1b f1 retried masked sign-in got (%d %q) then (%d %q), want 503 then 200", st1, b1, st2, b2)
		}
	})

	t.Run("hunt1b_f2_in_test_sole_own_unused_served_on_ci_single_login", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "0")
		h := httpint.New(zap.NewNop())
		basicOrders := "Basic " + base64.StdEncoding.EncodeToString([]byte("svc-orders:pw1"))
		basicRates := "Basic " + base64.StdEncoding.EncodeToString([]byte("svc-rates:pw2"))

		mOrders := makeDynHTTPMock("t1-orders", http.MethodGet, "api.local", "/v1/orders", "", "", `{"orders":1}`, t0.Add(1*time.Second))
		mOrders.Spec.HTTPReq.Header["Authorization"] = basicOrders
		mOrders.TestModeInfo.IsFiltered = true
		mOrders.TestModeInfo.Lifetime = models.LifetimePerTest

		mRates := makeDynHTTPMock("t2-rates", http.MethodGet, "api.local", "/v1/rates", "", "", `{"rates":1}`, t0.Add(15*time.Second))
		mRates.Spec.HTTPReq.Header["Authorization"] = basicRates
		mRates.TestModeInfo.IsFiltered = true
		mRates.TestModeInfo.Lifetime = models.LifetimePerTest

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return t0.Add(30 * time.Second), true })
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: t0, End: t0.Add(10 * time.Second)},
			{TestCase: "test-2", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
		})
		wireRecordedAllForTest(mm, []*models.Mock{mOrders, mRates})
		mm.SetMocksWithWindow([]*models.Mock{mRates}, nil, t0.Add(10*time.Second), t0.Add(20*time.Second))
		mm.ServeExactTest("test-2", []*models.Mock{mRates})

		// Live CI sends Test 2's sole own call with Test 1's Basic login (svc-orders).
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/v1/rates", "", "",
			map[string]string{"Authorization": basicOrders}); st != http.StatusOK || b != `{"rates":1}` {
			t.Fatalf("hunt1b f2 sole own unused recording under CI single login got %d %q, want 200 rates", st, b)
		}
	})

	t.Run("hunt1b_f3_outside_byte_equal_body_wins_over_login_mismatch", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "0")
		h := httpint.New(zap.NewNop())
		jwtA := makeNoonTestJWT("alice", 1900000001)
		jwtB := makeNoonTestJWT("bob", 1900000001)

		mInv := makeDynHTTPMock("gql-inv", http.MethodPost, "gql.local", "/graphql",
			"application/json", `{"query":"{inventory}"}`, `{"data":"inv"}`, t0.Add(1*time.Second))
		mInv.Spec.HTTPReq.Header["Authorization"] = jwtA
		mPrice := makeDynHTTPMock("gql-price", http.MethodPost, "gql.local", "/graphql",
			"application/json", `{"query":"{prices}"}`, `{"data":"prices"}`, t0.Add(2*time.Second))
		mPrice.Spec.HTTPReq.Header["Authorization"] = jwtB

		mm := newOutsideMM(t, []*models.Mock{mInv, mPrice}, nil, nil, t0.Add(30*time.Second))
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "gql.local", "/graphql",
			"application/json", `{"query":"{prices}"}`, map[string]string{"Authorization": jwtA}); st != http.StatusOK || b != `{"data":"prices"}` {
			t.Fatalf("hunt1b f3 byte-equal body must beat login mismatch: got %d %q, want prices", st, b)
		}
	})

	t.Run("hunt1b_f4_masked_background_write_respects_non_token_fields", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "0")
		h := httpint.New(zap.NewNop())
		aliceTok := strings.TrimPrefix(makeNoonTestJWT("alice", 1900000001), "Bearer ")

		mIdx := makeDynHTTPMock("bg-idx", http.MethodPost, "api.local", "/v1/jobs",
			"application/json", `{"access_token":"MASKED_TOK_1","kind":"index","runAt":"2026-12-24T10:00:00Z"}`,
			`{"job":"index"}`, t0.Add(1*time.Second))
		mIdx.Noise = []string{"^MASKED_TOK_1$"}
		mEmail := makeDynHTTPMock("bg-email", http.MethodPost, "api.local", "/v1/jobs",
			"application/json", `{"access_token":"MASKED_TOK_2","kind":"email","runAt":"2026-12-24T10:01:00Z"}`,
			`{"job":"email"}`, t0.Add(2*time.Second))
		mEmail.Noise = []string{"^MASKED_TOK_2$"}

		mm := newOutsideMM(t, []*models.Mock{mIdx, mEmail}, nil, nil, day2)
		liveBody := fmt.Sprintf(`{"access_token":%q,"kind":"email","runAt":"2026-12-25T10:01:00Z"}`, aliceTok)
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/v1/jobs",
			"application/json", liveBody, nil); st != http.StatusOK || b != `{"job":"email"}` {
			t.Fatalf("hunt1b f4 masked bg write must respect kind=email, got %d %q", st, b)
		}
	})

	t.Run("ruleA_guard_c_outside_read_never_answers_another_path", func(t *testing.T) {
		for _, mode := range []string{"0", "1"} {
			t.Run("KEPLOY_PROVEN="+mode, func(t *testing.T) {
				t.Setenv("KEPLOY_PROVEN", mode)
				h := httpint.New(zap.NewNop())
				mMotd := makeDynHTTPMock("read-motd", http.MethodGet, "api.local", "/kv/motd", "", "", `{"val":"hello"}`, t0.Add(time.Second))
				mm := newOutsideMM(t, []*models.Mock{mMotd}, nil, nil, t0.Add(30*time.Second))
				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/kv/never", "", "", nil); st != http.StatusBadGateway {
					t.Fatalf("ruleA guard(c) GET /kv/never must refuse (not serve /kv/motd), got %d %q", st, b)
				}
				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/kv/motd", "", "", nil); st != http.StatusOK || b != `{"val":"hello"}` {
					t.Fatalf("ruleA guard(c) GET /kv/motd control got %d %q", st, b)
				}
			})
		}
	})

	t.Run("ruleA_changed_query_word_outside_stays_refused_like_31323", func(t *testing.T) {
		for _, mode := range []string{"0", "1"} {
			t.Run("KEPLOY_PROVEN="+mode, func(t *testing.T) {
				t.Setenv("KEPLOY_PROVEN", mode)
				h := httpint.New(zap.NewNop())

				// v3.13.23 refuses changed query words (?env=prod -> ?env=ci) outside a test.
				mProd := makeDynHTTPMock("onlyone-prod", http.MethodGet, "api.local", "/v1/settings?env=prod", "", "", `{"cfg":"prod"}`, t0.Add(time.Second))
				mProd.Spec.HTTPReq.URLParams = map[string]string{"env": "prod"}
				mmOne := newOutsideMM(t, []*models.Mock{mProd}, nil, nil, t0.Add(30*time.Second))
				if st, b := sendRawHTTPWithHeaders(t, h, mmOne, http.MethodGet, "api.local", "/v1/settings?env=ci", "", "", nil); st != http.StatusBadGateway {
					t.Fatalf("ruleA changed query word ?env=ci must stay refused 502 like 3.13.23, got %d %q", st, b)
				}
				if st, b := sendRawHTTPWithHeaders(t, h, mmOne, http.MethodGet, "api.local", "/v1/settings?env=prod", "", "", nil); st != http.StatusOK || b != `{"cfg":"prod"}` {
					t.Fatalf("ruleA exact query ?env=prod control got %d %q, want 200 prod", st, b)
				}
			})
		}
	})

	t.Run("admission_non_admission_app_region_refused_when_exact_armed", func(t *testing.T) {
		for _, mode := range []string{"0", "1"} {
			t.Run("KEPLOY_PROVEN="+mode, func(t *testing.T) {
				t.Setenv("KEPLOY_PROVEN", mode)
				h := httpint.New(zap.NewNop())
				m := makeDynHTTPMock("mock-dep-config", http.MethodPost, "dep.internal", "/v1/config",
					"application/json", `{"vpc":"app-vpc","region":"us-east-1"}`, `{"dep":"ok"}`, t0.Add(time.Second))
				mm := stageFilledDynamicMM(t, "tc-app-region", []*models.Mock{m}, t0)
				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "dep.internal", "/v1/config",
					"application/json", `{"vpc":"app-vpc","region":"eu-west-1"}`, nil); st != http.StatusBadGateway {
					t.Fatalf("non-admission APP_REGION=eu-west-1 must be refused 502, got %d %q", st, b)
				}
				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "dep.internal", "/v1/config",
					"application/json", `{"vpc":"app-vpc","region":"us-east-1"}`, nil); st != http.StatusOK || b != `{"dep":"ok"}` {
					t.Fatalf("exact region control got %d %q, want 200 ok", st, b)
				}
			})
		}
		// Explicit SetExactMatching(true) on a bare NewMockManager + SetFilteredMocks
		// refuses non-admission APP_REGION=eu-west-1 under KEPLOY_PROVEN=1.
		t.Run("bare_mockmanager_proven1_refuses_app_region", func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", "1")
			h := httpint.New(zap.NewNop())
			m := makeDynHTTPMock("mock-dep-config-bare", http.MethodPost, "dep.internal", "/v1/config",
				"application/json", `{"vpc":"app-vpc","region":"us-east-1"}`, `{"dep":"ok"}`, t0.Add(time.Second))
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetFilteredMocks([]*models.Mock{m})
			if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "dep.internal", "/v1/config",
				"application/json", `{"vpc":"app-vpc","region":"eu-west-1"}`, nil); st != http.StatusBadGateway {
				t.Fatalf("bare MockManager KEPLOY_PROVEN=1 non-admission APP_REGION=eu-west-1 must refuse 502, got %d %q", st, b)
			}
		})
	})

	t.Run("p18807_url_userinfo_header_distinct_and_redacted_password_excused", func(t *testing.T) {
		for _, mode := range []string{"0", "1"} {
			t.Run("KEPLOY_PROVEN="+mode, func(t *testing.T) {
				t.Setenv("KEPLOY_PROVEN", mode)
				h := httpint.New(zap.NewNop())

				mRed := makeDynHTTPMock("cb-red", http.MethodGet, "api.example.com", "/cb", "", "", `A`, t0.Add(time.Second))
				mRed.Spec.HTTPReq.Header["X-Callback"] = "https://bob:REDACTEDPW123@h.io/x"
				mRed.Noise = []string{"^REDACTEDPW123$"}
				mmRed := stageFilledDynamicMM(t, "tc-cb-red", []*models.Mock{mRed}, t0)

				// Different path / host / wholly other must be refused 502.
				for _, bad := range []string{
					"https://bob:hunter2secret@h.io/y",
					"https://bob:hunter2secret@h2.io/x",
					"tenant-b",
				} {
					if st, b := sendRawHTTPWithHeaders(t, h, mmRed, http.MethodGet, "api.example.com", "/cb", "", "",
						map[string]string{"X-Callback": bad}); st != http.StatusBadGateway {
						t.Fatalf("unrecorded X-Callback=%q must refuse 502, got %d %q", bad, st, b)
					}
				}
				// Own call (same host/path, live plaintext password) must serve 200 A.
				if st, b := sendRawHTTPWithHeaders(t, h, mmRed, http.MethodGet, "api.example.com", "/cb", "", "",
					map[string]string{"X-Callback": "https://bob:hunter2secret@h.io/x"}); st != http.StatusOK || b != "A" {
					t.Fatalf("own X-Callback must serve 200 A, got %d %q", st, b)
				}
			})
		}
	})
}

func TestStrictHTTP_FormLoneMonthOrDaySharedJudge(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	now := time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)

	stage := func(t *testing.T, tcName string, mocks []*models.Mock, inbound *models.TestRequest) (*MockManager, integrations.Integrations) {
		t.Helper()
		for _, m := range mocks {
			m.TestModeInfo.IsFiltered = true
			m.TestModeInfo.Lifetime = models.LifetimePerTest
		}
		h := httpint.New(zap.NewNop())
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		wireRecordedAllForTest(mm, mocks)
		mm.SetMocksWithWindow(mocks, nil, models.BaseTime, recAt.Add(time.Hour))
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: tcName, Start: recAt, End: recAt.Add(10 * time.Second)}})
		mm.ServeExactTest(tcName, mocks)
		if inbound != nil {
			p := &Proxy{logger: zap.NewNop()}
			p.setMockManager(mm)
			p.SetInboundTestRequest(inbound)
		}
		return mm, h
	}

	for _, proven := range []string{"0", "1"} {
		t.Run("proven="+proven, func(t *testing.T) {
			t.Setenv("KEPLOY_PROVEN", proven)

			t.Run("lone_month_and_day_form_served_with_notice", func(t *testing.T) {
				cases := []struct {
					name     string
					recBody  string
					liveBody string
				}{
					{"lone_month", "month=12", "month=1"},
					{"year_and_month", "year=2026&month=12", "year=2027&month=1"},
					{"numbered_group_with_lone_month", "Items.1.sku=a&Items.2.sku=b&month=12", "Items.1.sku=a&Items.2.sku=b&month=1"},
					{"lone_day", "day=25", "day=2"},
				}
				for _, tc := range cases {
					t.Run(tc.name, func(t *testing.T) {
						m := makeDynHTTPMock("fm-"+tc.name, http.MethodPost, "127.0.0.1:19090", "/bill",
							"application/x-www-form-urlencoded", tc.recBody, `{"ok":"`+tc.name+`"}`, recAt)
						mm, h := stage(t, "tc-"+tc.name, []*models.Mock{m}, nil)
						raw := makeRawReq(http.MethodPost, "127.0.0.1:19090", "/bill",
							"application/x-www-form-urlencoded", tc.liveBody, nil)
						st, b, _ := sendDynamicRawHTTP(t, h, mm, raw)
						if st != http.StatusOK || b != `{"ok":"`+tc.name+`"}` {
							t.Fatalf("%s (%q -> %q): got %d %q, want 200 with notice", tc.name, tc.recBody, tc.liveBody, st, b)
						}
						consumed := mm.GetConsumedMocks()
						notices := 0
						for _, cm := range consumed {
							notices += cm.UncertainAnswerCount + len(cm.UncertainAnswers)
						}
						if notices == 0 {
							t.Fatalf("%s (%q -> %q): served 200 but recorded 0 uncertain-answer notices", tc.name, tc.recBody, tc.liveBody)
						}
					})
				}
			})

			t.Run("inbound_stated_month_diff_refused", func(t *testing.T) {
				m := makeDynHTTPMock("fm-inbound-12", http.MethodPost, "127.0.0.1:19090", "/bill",
					"application/x-www-form-urlencoded", "month=12", `{"m":"12"}`, recAt)
				inbound := &models.TestRequest{
					Test: "tc-inbound-month",
					Parts: []models.TestRequestPart{{
						Name:     "url",
						Recorded: "/report?month=12",
						Sent:     "/report?month=12",
					}},
				}
				mm, h := stage(t, "tc-inbound-month", []*models.Mock{m}, inbound)
				raw := makeRawReq(http.MethodPost, "127.0.0.1:19090", "/bill",
					"application/x-www-form-urlencoded", "month=1", nil)
				if st, b, _ := sendDynamicRawHTTP(t, h, mm, raw); st != http.StatusBadGateway {
					t.Fatalf("inbound-stated month=12 must refuse live month=1 (502), got %d %q", st, b)
				}
			})

			t.Run("two_recordings_11_and_12_serves_exact_12", func(t *testing.T) {
				m11 := makeDynHTTPMock("fm-m11", http.MethodPost, "127.0.0.1:19090", "/bill",
					"application/x-www-form-urlencoded", "month=11", `{"m":"11"}`, recAt)
				m12 := makeDynHTTPMock("fm-m12", http.MethodPost, "127.0.0.1:19090", "/bill",
					"application/x-www-form-urlencoded", "month=12", `{"m":"12"}`, recAt.Add(time.Millisecond))
				mm, h := stage(t, "tc-two-months", []*models.Mock{m11, m12}, nil)
				raw := makeRawReq(http.MethodPost, "127.0.0.1:19090", "/bill",
					"application/x-www-form-urlencoded", "month=12", nil)
				st, b, _ := sendDynamicRawHTTP(t, h, mm, raw)
				if st != http.StatusOK || b != `{"m":"12"}` {
					t.Fatalf("two recordings 11 and 12 asking 12: got %d %q, want 200 {\"m\":\"12\"}", st, b)
				}
			})
		})
	}
}

func TestMockReplayUnsetSwitch_HTTPLoginOrderMatchesReleased(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	runCase := func(t *testing.T, exact bool, wantBody string) {
		t.Helper()
		t.Setenv("KEPLOY_PROVEN", "")
		h := httpint.New(zap.NewNop())

		m1 := makeDynHTTPMock("acct-admin", http.MethodGet, "api.local",
			"/accounts/11111111-1111-4111-8111-111111111111/balance", "", "", `100`, t0)
		m1.Spec.HTTPReq.Header["X-Api-Key"] = "admin"
		m1.TestModeInfo.IsFiltered = true
		m1.TestModeInfo.Lifetime = models.LifetimePerTest

		m2 := makeDynHTTPMock("acct-ci", http.MethodGet, "api.local",
			"/accounts/22222222-2222-4222-8222-222222222222/balance", "", "", `50`, t0.Add(time.Second))
		m2.Spec.HTTPReq.Header["X-Api-Key"] = "ci"
		m2.TestModeInfo.IsFiltered = true
		m2.TestModeInfo.Lifetime = models.LifetimePerTest

		mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(exact)
		mm.SetFilteredMocks([]*models.Mock{m1, m2})

		raw := makeRawReq(http.MethodGet, "api.local",
			"/accounts/33333333-3333-4333-8333-333333333333/balance", "", "",
			map[string]string{"X-Api-Key": "ci"})
		st, b, _ := sendDynamicRawHTTP(t, h, mm, raw)
		if st != http.StatusOK || b != wantBody {
			t.Fatalf("exact=%v: got %d %q, want 200 %q", exact, st, b, wantBody)
		}
	}

	// Released 3.13.23 (ExactMatching=false, KEPLOY_PROVEN unset) picks recorded order (100),
	// never narrowing by X-Api-Key before recorded order.
	t.Run("unset_switch_recorded_order_matches_released", func(t *testing.T) {
		runCase(t, false, "100")
	})

	// Under ExactMatching=true, strict login matching still selects the ci recording (50).
	t.Run("exact_matching_selects_matching_login", func(t *testing.T) {
		runCase(t, true, "50")
	})
}

func sendDynamicRawHTTPCtx(ctx context.Context, h integrations.Integrations, mm integrations.MockMemDb, raw []byte) (int, string, http.Header, error) {
	app, agent := net.Pipe()
	mockDone := make(chan error, 1)
	writeDone := make(chan struct{})
	go func() {
		mockDone <- h.MockOutgoing(ctx, agent, &models.ConditionalDstCfg{}, mm, models.OutgoingOptions{})
		_ = agent.Close()
	}()
	go func() {
		defer close(writeDone)
		_, _ = app.Write(raw)
	}()
	stopClose := context.AfterFunc(ctx, func() {
		_ = app.Close()
		_ = agent.Close()
	})
	resp, err := http.ReadResponse(bufio.NewReader(app), nil)
	stopClose()
	if err != nil {
		_ = app.Close()
		_ = agent.Close()
		<-writeDone
		mockErr := <-mockDone
		if ctx.Err() != nil {
			return 0, "", nil, ctx.Err()
		}
		return 0, "", nil, fmt.Errorf("read response: %w (mockOutgoing: %v)", err, mockErr)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	_ = app.Close()
	<-writeDone
	<-mockDone
	return resp.StatusCode, string(b), resp.Header, nil
}

func TestHuntHTTP_F1_F2_F4_BetweenTestsNoLoopAndOneLoginCIUsedAndRepeatRead(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	// Finding 1 (A): a background read just after a test (between-tests view)
	// matching an already-served per-test recording must NOT spin-loop on
	// refused claim; it must return immediately without hanging.
	t.Run("f1_between_tests_read_after_test_no_endless_loop", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "")
		h := httpint.New(zap.NewNop())

		mBg := makeDynHTTPMock("bg-job-7001", http.MethodGet, "api.local", "/jobs/7001/status", "", "", `{"job":7001}`, t0)
		mBg.TestModeInfo.IsFiltered = true
		mBg.TestModeInfo.Lifetime = models.LifetimeSession

		mT1 := makeDynHTTPMock("t1-job-8123", http.MethodGet, "api.local", "/jobs/8123/status", "", "", `{"job":8123}`, t0.Add(2*time.Second))
		mT1.TestModeInfo.IsFiltered = true
		mT1.TestModeInfo.Lifetime = models.LifetimePerTest

		all := []*models.Mock{mBg, mT1}
		mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		wireRecordedAllForTest(mm, all)
		mm.SetMocksWithWindow(all, nil, models.BaseTime, t0.Add(time.Hour))
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "tc-1", Start: t0.Add(time.Second), End: t0.Add(5 * time.Second)}})

		// Test 1 opens, asks for /jobs/8123/status, and is served.
		mm.ServeExactTest("tc-1", []*models.Mock{mT1})
		mm.ServeExactWorker([]string{mBg.Name})
		raw8123 := makeRawReq(http.MethodGet, "api.local", "/jobs/8123/status", "", "", nil)
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, raw8123); st != http.StatusOK || b != `{"job":8123}` {
			t.Fatalf("test 1 /jobs/8123/status: got %d %q, want 200 {\"job\":8123}", st, b)
		}

		// Test 1 closes (between-tests view: only outside mBg is visible, NOT mT1).
		mm.ServeExactTest("", nil)
		mm.ServeExactWorker([]string{mBg.Name})

		// Background poller asks /jobs/8123/status between tests: must return
		// promptly with 200 {"job":8123}, NEVER spin-loop until context cancel.
		callCtx, callCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer callCancel()
		gotSt, gotBody, _, gotErr := sendDynamicRawHTTPCtx(callCtx, h, mm, raw8123)
		if gotErr != nil {
			t.Fatalf("between-tests background read /jobs/8123/status failed or hung (>3s): %v", gotErr)
		}
		if gotSt != http.StatusOK || gotBody != `{"job":8123}` {
			t.Fatalf("between-tests background read: got %d %q, want 200 {\"job\":8123}", gotSt, gotBody)
		}
	})

	// Findings 2 & 4 (A): under one CI login (unseen recorded login),
	// (a) the served recording MUST be marked used in MockManager.GetConsumedMocks()
	//     (prevents false OBSOLETE, --assert-dependencies failures, and
	//     --remove-unused-mocks deletions), while staying available if its own
	//     login calls later;
	// (b) repeating the same GET read twice in the test MUST succeed on call 2
	//     (cold cache / retry), while a second extra POST write stays refused.
	t.Run("f2_f4_one_login_ci_marks_used_and_repeats_reads_only", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "")
		h := httpint.New(zap.NewNop())

		mGet := makeDynHTTPMock("ci-get-me", http.MethodGet, "api.local", "/me", "", "", `{"user":"alice"}`, t0)
		mGet.Spec.HTTPReq.Header["Authorization"] = "Bearer alice-recorded-token-1111"
		mGet.TestModeInfo.IsFiltered = true
		mGet.TestModeInfo.Lifetime = models.LifetimePerTest

		mPost := makeDynHTTPMock("ci-post-charge", http.MethodPost, "api.local", "/charge", "application/json", `{"amt":10}`, `{"charged":true}`, t0.Add(time.Second))
		mPost.Spec.HTTPReq.Header["Authorization"] = "Bearer alice-recorded-token-1111"
		mPost.TestModeInfo.IsFiltered = true
		mPost.TestModeInfo.Lifetime = models.LifetimePerTest

		all := []*models.Mock{mGet, mPost}
		mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		wireRecordedAllForTest(mm, all)
		mm.SetMocksWithWindow(all, nil, models.BaseTime, t0.Add(time.Hour))
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "tc-ci-one", Start: t0, End: t0.Add(10 * time.Second)}})
		mm.ServeExactTest("tc-ci-one", all)

		ciHdr := map[string]string{"Authorization": "Bearer ci-runner-token-9999"}
		rawGet := makeRawReq(http.MethodGet, "api.local", "/me", "", "", ciHdr)
		// Call 1 GET /me under CI login -> 200
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, rawGet); st != http.StatusOK || b != `{"user":"alice"}` {
			t.Fatalf("CI login GET /me call 1: got %d %q, want 200", st, b)
		}
		// F2 check: ci-get-me MUST be reported in GetConsumedMocks()!
		used := false
		for _, cm := range mm.GetConsumedMocks() {
			if cm.Name == "ci-get-me" {
				used = true
				break
			}
		}
		if !used {
			t.Fatalf("F2: ci-get-me was served under CI login but missing from GetConsumedMocks(): %+v", mm.GetConsumedMocks())
		}
		// F4 check: Call 2 GET /me under CI login (retry/cold cache) -> 200!
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, rawGet); st != http.StatusOK || b != `{"user":"alice"}` {
			t.Fatalf("F4: CI login repeated GET /me call 2: got %d %q, want 200", st, b)
		}
		// F4 negative check: POST /charge call 1 -> 200, call 2 (extra write) -> 502!
		rawPost := makeRawReq(http.MethodPost, "api.local", "/charge", "application/json", `{"amt":10}`, ciHdr)
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, rawPost); st != http.StatusOK || b != `{"charged":true}` {
			t.Fatalf("CI login POST /charge call 1: got %d %q, want 200", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, rawPost); st != http.StatusBadGateway {
			t.Fatalf("F4 write guard: CI login extra POST /charge call 2 must refuse 502, got %d %q", st, b)
		}
	})
}
