package proxy

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

func TestStrictHTTP_WritePathLongRandomIDsAndKnownRefused(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	replayNow := recAt.Add(24 * time.Hour)

	serveCases := []struct {
		name    string
		method  string
		recURL  string
		liveURL string
	}{
		{
			name:    "multer_s3_put_32_hex",
			method:  http.MethodPut,
			recURL:  "/bucket/9f86d081884c7d659a2feaa0c55ad015",
			liveURL: "/bucket/c453cc6de8edfebd72acefc5cb7ab745",
		},
		{
			name:    "nanoid_21_put",
			method:  http.MethodPut,
			recURL:  "/bucket/V1StGXR8_Z5jdHi6B-myT",
			liveURL: "/bucket/X9KtPQW2_M4rcLm8N-qzR",
		},
		{
			name:    "minio_receipt_epoch_random_and_uuid",
			method:  http.MethodPut,
			recURL:  "/order-receipts/receipts/invoice_1735120800123_a1b2c3d4e/11111111-1111-4111-8111-000000000001.txt",
			liveURL: "/order-receipts/receipts/invoice_1735207200456_z9y8x7w6v/22222222-2222-4222-8222-000000000002.txt",
		},
		{
			name:    "rails_activestorage_28_base36",
			method:  http.MethodPut,
			recURL:  "/blobs/1a2b3c4d5e6f7g8h9i0j1k2l3m4n",
			liveURL: "/blobs/9z8y7x6w5v4u3t2s1r0q9p8o7n6m",
		},
		{
			name:    "express_upload_ms_filename",
			method:  http.MethodPut,
			recURL:  "/uploads/1735120800123-photo1.jpg",
			liveURL: "/uploads/1735207200456-photo2.jpg",
		},
		{
			name:    "nightly_export_dated_filename",
			method:  http.MethodPut,
			recURL:  "/exports/report-2026-12-24.csv",
			liveURL: "/exports/report-2026-12-25.csv",
		},
		{
			name:    "backup_timestamp_filename",
			method:  http.MethodPut,
			recURL:  "/backups/db-2026-12-24_10-15-30.sql",
			liveURL: "/backups/db-2026-12-25_11-20-45.sql",
		},
		{
			name:    "pushgateway_pod_name",
			method:  http.MethodPut,
			recURL:  "/metrics/job/x/instance/orders-7d9f8b6c5d-x2k4p",
			liveURL: "/metrics/job/x/instance/orders-9a4c2e1f8b-m7q3n",
		},
		{
			name:    "s3_multipart_post_32_hex_query",
			method:  http.MethodPost,
			recURL:  "/bucket/9f86d081884c7d659a2feaa0c55ad015?uploads=1",
			liveURL: "/bucket/c453cc6de8edfebd72acefc5cb7ab745?uploads=1",
		},
		{
			name:    "delete_32_hex",
			method:  http.MethodDelete,
			recURL:  "/bucket/9f86d081884c7d659a2feaa0c55ad015",
			liveURL: "/bucket/c453cc6de8edfebd72acefc5cb7ab745",
		},
	}

	for _, tc := range serveCases {
		t.Run(tc.name, func(t *testing.T) {
			m := makeDynHTTPMock("m-"+tc.name, tc.method, "s3.local", tc.recURL, "application/json", `{"ok":true}`, `{"served":"ok"}`, recAt)
			m.TestModeInfo.IsFiltered = true
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m}, replayNow, "")
			if st, b := sendRawHTTPWithHeaders(t, h, mm, tc.method, "s3.local", tc.liveURL, "application/json", `{"ok":true}`, nil); st != http.StatusOK || b != `{"served":"ok"}` {
				t.Fatalf("%s: status=%d body=%q, want 200 ok", tc.name, st, b)
			}
		})
	}

	t.Run("known_32_hex_from_another_test_refused", func(t *testing.T) {
		m1 := makeDynHTTPMock("hex-t1", http.MethodPut, "s3.local", "/files/11111111111111111111111111111111", "application/json", `{"ok":true}`, `{"t":1}`, recAt)
		m2 := makeDynHTTPMock("hex-t2", http.MethodPut, "s3.local", "/files/22222222222222222222222222222222", "application/json", `{"ok":true}`, `{"t":2}`, recAt.Add(time.Second))
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m1, m2}, replayNow, "")
		mm.ServeExactTest("tc-1", []*models.Mock{m1})
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPut, "s3.local", "/files/22222222222222222222222222222222", "application/json", `{"ok":true}`, nil); st == http.StatusOK {
			t.Fatalf("known 32-hex from test 2 must be refused, got 200 body=%q", b)
		}
	})

	t.Run("short_word_and_code_in_write_path_stay_refused", func(t *testing.T) {
		for _, tc := range []struct{ rec, live string }{
			{"/tools/bolt-0", "/tools/bolt-7"},
			{"/items/cust-2002", "/items/cust-8002"},
		} {
			m := makeDynHTTPMock("short-m", http.MethodPut, "api.local", tc.rec, "application/json", `{"qty":1}`, `{"ok":true}`, recAt)
			mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m}, replayNow, "")
			if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPut, "api.local", tc.live, "application/json", `{"qty":1}`, nil); st == http.StatusOK {
				t.Fatalf("short path %s -> %s must stay refused, got 200 body=%q", tc.rec, tc.live, b)
			}
		}
	})
}

func TestStrictHTTP_WritePathNewDigitsAndKnownRefused(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	replayNow := recAt.Add(24 * time.Hour)

	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		t.Run("three_orders_in_recorded_order_fourth_refused_"+method, func(t *testing.T) {
			m1 := makeDynHTTPMock("ord-1", method, "orders.local", "/orders/1000001/confirm", "application/json", `{"ok":true}`, `{"seq":1}`, recAt)
			m2 := makeDynHTTPMock("ord-2", method, "orders.local", "/orders/1000002/confirm", "application/json", `{"ok":true}`, `{"seq":2}`, recAt.Add(time.Millisecond))
			m3 := makeDynHTTPMock("ord-3", method, "orders.local", "/orders/1000003/confirm", "application/json", `{"ok":true}`, `{"seq":3}`, recAt.Add(2*time.Millisecond))
			mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m1, m2, m3}, replayNow, "")

			for i, liveNum := range []string{"9000001", "9000002", "9000003"} {
				want := fmt.Sprintf(`{"seq":%d}`, i+1)
				if st, b := sendRawHTTPWithHeaders(t, h, mm, method, "orders.local", "/orders/"+liveNum+"/confirm", "application/json", `{"ok":true}`, nil); st != http.StatusOK || b != want {
					t.Fatalf("%s call %d (%s): status=%d body=%q, want 200 %s", method, i+1, liveNum, st, b, want)
				}
			}
			// Fourth order where only three were recorded must be refused.
			if st, b := sendRawHTTPWithHeaders(t, h, mm, method, "orders.local", "/orders/9000004/confirm", "application/json", `{"ok":true}`, nil); st == http.StatusOK {
				t.Fatalf("%s 4th order beyond 3 recorded must be refused, got 200 body=%q", method, b)
			}
		})
	}

	t.Run("known_4_and_7_digit_from_another_test_refused", func(t *testing.T) {
		for _, tc := range []struct {
			name, p1, p2 string
		}{
			{"4_digits", "/invoices/1001/confirm", "/invoices/1002/confirm"},
			{"7_digits", "/parcels/7000001/confirm", "/parcels/7000002/confirm"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				m1 := makeDynHTTPMock("k1-"+tc.name, http.MethodPost, "orders.local", tc.p1, "application/json", `{"ok":true}`, `{"t":1}`, recAt)
				m2 := makeDynHTTPMock("k2-"+tc.name, http.MethodPost, "orders.local", tc.p2, "application/json", `{"ok":true}`, `{"t":2}`, recAt.Add(time.Second))
				mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m1, m2}, replayNow, "")
				mm.ServeExactTest("tc-1", []*models.Mock{m1})
				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "orders.local", tc.p2, "application/json", `{"ok":true}`, nil); st == http.StatusOK {
					t.Fatalf("%s: live sending test 2's known number %s must be refused, got 200 body=%q", tc.name, tc.p2, b)
				}
			})
		}
	})

	t.Run("swapped_known_numbers_same_test_refused", func(t *testing.T) {
		m1 := makeDynHTTPMock("sw-1", http.MethodPost, "orders.local", "/orders/1001/confirm", "application/json", `{"qty":1}`, `{"o":1}`, recAt)
		m2 := makeDynHTTPMock("sw-2", http.MethodPost, "orders.local", "/orders/1002/confirm", "application/json", `{"qty":2}`, `{"o":2}`, recAt.Add(time.Millisecond))
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m1, m2}, replayNow, "")
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "orders.local", "/orders/1002/confirm", "application/json", `{"qty":1}`, nil); st == http.StatusOK {
			t.Fatalf("swapped known order number 1002 with qty=1 must be refused, got 200 body=%q", b)
		}
	})
}

func TestStrictHTTP_DelimitedUUIDAndDateKeyServed(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	replayNow := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	u1 := deterministicTestUUIDv4("quota-rec", 1)
	u2 := deterministicTestUUIDv4("quota-live", 1)

	t.Run("path_quota_uuid_date", func(t *testing.T) {
		m := makeDynHTTPMock("q-path", http.MethodPost, "upstash.local", "/incr/quota:"+u1+":2026-12-24", "application/json", `{}`, `{"result":1}`, recAt)
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m}, replayNow, "")
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "upstash.local", "/incr/quota:"+u2+":2026-12-25", "application/json", `{}`, nil); st != http.StatusOK || b != `{"result":1}` {
			t.Fatalf("path quota:<uuid>:<date>: status=%d body=%q, want 200", st, b)
		}
	})

	t.Run("body_quota_uuid_date", func(t *testing.T) {
		m := makeDynHTTPMock("q-body", http.MethodPost, "upstash.local", "/pipeline", "application/json",
			fmt.Sprintf(`{"key":"quota:%s:2026-12-24"}`, u1), `{"result":1}`, recAt)
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m}, replayNow, "")
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "upstash.local", "/pipeline", "application/json",
			fmt.Sprintf(`{"key":"quota:%s:2026-12-25"}`, u2), nil); st != http.StatusOK || b != `{"result":1}` {
			t.Fatalf("body quota:<uuid>:<date>: status=%d body=%q, want 200", st, b)
		}
	})

	recMs := fmt.Sprintf("%d", recAt.UnixMilli())
	liveMs := fmt.Sprintf("%d", replayNow.UnixMilli())

	t.Run("path_ms_uuid_jpg", func(t *testing.T) {
		m := makeDynHTTPMock("q-ms-jpg", http.MethodPut, "s3.local", "/bucket/"+recMs+"-"+u1+".jpg", "application/octet-stream", "img", `{"etag":"1"}`, recAt)
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m}, replayNow, "")
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPut, "s3.local", "/bucket/"+liveMs+"-"+u2+".jpg", "application/octet-stream", "img", nil); st != http.StatusOK || b != `{"etag":"1"}` {
			t.Fatalf("path <ms>-<uuid>.jpg: status=%d body=%q, want 200", st, b)
		}
	})

	t.Run("path_uuid_ms", func(t *testing.T) {
		m := makeDynHTTPMock("q-uuid-ms", http.MethodPut, "s3.local", "/items/"+u1+"-"+recMs, "application/json", `{"a":1}`, `{"saved":1}`, recAt)
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m}, replayNow, "")
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPut, "s3.local", "/items/"+u2+"-"+liveMs, "application/json", `{"a":1}`, nil); st != http.StatusOK || b != `{"saved":1}` {
			t.Fatalf("path <uuid>-<ms>: status=%d body=%q, want 200", st, b)
		}
	})

	t.Run("path_uuid_date", func(t *testing.T) {
		m := makeDynHTTPMock("q-uuid-date", http.MethodPut, "logs.local", "/logs/"+u1+"_2026-12-24", "application/json", `{"a":1}`, `{"saved":2}`, recAt)
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m}, replayNow, "")
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPut, "logs.local", "/logs/"+u2+"_2026-12-25", "application/json", `{"a":1}`, nil); st != http.StatusOK || b != `{"saved":2}` {
			t.Fatalf("path <uuid>_<date>: status=%d body=%q, want 200", st, b)
		}
	})

	t.Run("path_date_uuid_json", func(t *testing.T) {
		m := makeDynHTTPMock("q-date-uuid-json", http.MethodPut, "logs.local", "/exports/2026-12-24-"+u1+".json", "application/json", `{"a":1}`, `{"saved":3}`, recAt)
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m}, replayNow, "")
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPut, "logs.local", "/exports/2026-12-25-"+u2+".json", "application/json", `{"a":1}`, nil); st != http.StatusOK || b != `{"saved":3}` {
			t.Fatalf("path <date>-<uuid>.json: status=%d body=%q, want 200", st, b)
		}
	})

	t.Run("multipart_filename_ms_uuid_jpg", func(t *testing.T) {
		recBody := "--b1\r\nContent-Disposition: form-data; name=\"file\"; filename=\"" + recMs + "-" + u1 + ".jpg\"\r\nContent-Type: image/jpeg\r\n\r\nimgbytes\r\n--b1--\r\n"
		liveBody := "--b2\r\nContent-Disposition: form-data; name=\"file\"; filename=\"" + liveMs + "-" + u2 + ".jpg\"\r\nContent-Type: image/jpeg\r\n\r\nimgbytes\r\n--b2--\r\n"
		m := makeDynHTTPMock("q-mp-jpg", http.MethodPost, "upload.local", "/upload", "multipart/form-data; boundary=b1", recBody, `{"uploaded":true}`, recAt)
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{m}, replayNow, "")
		if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "upload.local", "/upload", "multipart/form-data; boundary=b2", liveBody, nil); st != http.StatusOK || b != `{"uploaded":true}` {
			t.Fatalf("multipart filename <ms>-<uuid>.jpg: status=%d body=%q, want 200", st, b)
		}
	})
}

func TestStrictHTTP_SessionCallHintStopsBeforeChangedSegment(t *testing.T) {
	recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	replayNow := recAt.Add(time.Hour)
	m := makeDynHTTPMock("hint-m", http.MethodPut, "api.local", "/tools/bolt-0", "application/json", `{"qty":1}`, `{"ok":true}`, recAt)
	m.Spec.Metadata = map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest}
	mm, _, _ := runSingleOpenTestMM(t, []*models.Mock{m}, replayNow, "")
	_, report := httpMissSend(t, mm, string(makeRawReq(http.MethodPut, "api.local", "/tools/bolt-7", "application/json", `{"qty":1}`, nil)))
	if report == nil {
		t.Fatalf("expected PUT /tools/bolt-7 to produce a mismatch report")
	}
	ns := report.NextSteps
	if strings.Contains(ns, `pathPrefix: "/tools/bolt-7"`) {
		t.Fatalf("sessionCalls hint must stop before changed segment, got NextSteps=%q", ns)
	}
	if !strings.Contains(ns, `pathPrefix: "/tools/"`) {
		t.Fatalf("expected sessionCalls hint with pathPrefix \"/tools/\", got NextSteps=%q", ns)
	}
}

func TestStrictHTTP_R1Blockers_MarksDatesPathDateAndRepeats(t *testing.T) {
	t.Run("r1_b2_marked_months_over_16_mocks_and_one_door_wrong_dist", func(t *testing.T) {
		recAt := time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)
		replayNow := recAt.AddDate(0, 0, 31) // 2026-12-16 (+31d)
		mocks := make([]*models.Mock, 0, 20)
		for cust := 1; cust <= 10; cust++ {
			mPrev := makeDynHTTPMock(fmt.Sprintf("m-c%d-prev", cust), http.MethodPost, "api.local", "/events", "application/json",
				fmt.Sprintf(`{"customer":%d,"from":"2026-10-01","request_id":%q}`, cust, deterministicTestUUIDv4("r1b2-prev", cust)),
				fmt.Sprintf(`{"c":%d,"m":"prev"}`, cust), recAt.Add(time.Duration(cust*2)*time.Millisecond))
			mPrev.Spec.ReqBodyNoise = map[string][]string{"body.request_id": {}}
			mCur := makeDynHTTPMock(fmt.Sprintf("m-c%d-cur", cust), http.MethodPost, "api.local", "/events", "application/json",
				fmt.Sprintf(`{"customer":%d,"from":"2026-11-01","request_id":%q}`, cust, deterministicTestUUIDv4("r1b2-cur", cust)),
				fmt.Sprintf(`{"c":%d,"m":"cur"}`, cust), recAt.Add(time.Duration(cust*2+1)*time.Millisecond))
			mCur.Spec.ReqBodyNoise = map[string][]string{"body.request_id": {}}
			mocks = append(mocks, mPrev, mCur)
		}
		mm, h, _ := runSingleOpenTestMM(t, mocks, replayNow, "")
		live1 := fmt.Sprintf(`{"customer":1,"from":"2026-11-01","request_id":%q}`, deterministicTestUUIDv4("r1b2-live", 1))
		if st, b := sendOneDoorHTTP(t, h, mm, http.MethodPost, "api.local", "/events", "application/json", live1, nil, models.OutgoingOptions{}); st != http.StatusOK || b != `{"c":1,"m":"prev"}` {
			t.Fatalf("marked months >16 call 1: status=%d body=%q, want prev", st, b)
		}
		live2 := fmt.Sprintf(`{"customer":1,"from":"2026-12-01","request_id":%q}`, deterministicTestUUIDv4("r1b2-live", 2))
		if st, b := sendOneDoorHTTP(t, h, mm, http.MethodPost, "api.local", "/events", "application/json", live2, nil, models.OutgoingOptions{}); st != http.StatusOK || b != `{"c":1,"m":"cur"}` {
			t.Fatalf("marked months >16 call 2: status=%d body=%q, want cur", st, b)
		}
	})

	t.Run("r1_b3_path_date_with_new_id_small_and_large_pool", func(t *testing.T) {
		recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
		replayNow := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		for _, extra := range []int{0, 18} {
			label := "small_pool"
			if extra > 0 {
				label = "large_pool"
			}
			t.Run(label, func(t *testing.T) {
				mLast := makeDynHTTPMock("wk-last", http.MethodGet, "api.local",
					"/weeks/2026-12-14?request_id="+deterministicTestUUIDv4("wk-rec", 1), "", "", `{"week":"last"}`, recAt)
				mThis := makeDynHTTPMock("wk-this", http.MethodGet, "api.local",
					"/weeks/2026-12-21?request_id="+deterministicTestUUIDv4("wk-rec", 2), "", "", `{"week":"this"}`, recAt.Add(time.Millisecond))
				mocks := []*models.Mock{mLast, mThis}
				for i := 0; i < extra; i++ {
					mocks = append(mocks, makeDynHTTPMock(fmt.Sprintf("pad-%d", i), http.MethodGet, "api.local",
						fmt.Sprintf("/other/%d", i), "", "", `{"pad":true}`, recAt.Add(time.Duration(10+i)*time.Millisecond)))
				}
				mm, h, _ := runSingleOpenTestMM(t, mocks, replayNow, "")
				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local",
					"/weeks/2026-12-21?request_id="+deterministicTestUUIDv4("wk-live", 1), "", "", nil); st != http.StatusOK || b != `{"week":"last"}` {
					t.Fatalf("%s call 1: status=%d body=%q, want last", label, st, b)
				}
				if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local",
					"/weeks/2026-12-28?request_id="+deterministicTestUUIDv4("wk-live", 2), "", "", nil); st != http.StatusOK || b != `{"week":"this"}` {
					t.Fatalf("%s call 2: status=%d body=%q, want this", label, st, b)
				}
			})
		}
	})

	t.Run("r1_b4a_non_exact_view_one_door_marked_vs_exact", func(t *testing.T) {
		recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
		replayNow := recAt.Add(time.Hour)
		mAlice := makeDynHTTPMock("gql-alice", http.MethodPost, "api.local", "/graphql", "application/json", `{"user":"alice"}`, `{"who":"alice"}`, recAt)
		mAlice.Spec.ReqBodyNoise = map[string][]string{"body.user": {}}
		mBob := makeDynHTTPMock("gql-bob", http.MethodPost, "api.local", "/graphql", "application/json", `{"user":"bob"}`, `{"who":"bob"}`, recAt.Add(time.Millisecond))
		mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{mAlice, mBob}, replayNow, "")
		noExact := noExactViewMemDb{MockMemDb: mm}
		if st, b := sendOneDoorHTTP(t, h, noExact, http.MethodPost, "api.local", "/graphql", "application/json", `{"user":"bob"}`, nil, models.OutgoingOptions{}); st != http.StatusOK || b != `{"who":"bob"}` {
			t.Fatalf("non-exact-view exact bob must beat marked alice: status=%d body=%q, want bob", st, b)
		}
	})

	t.Run("r1_b5_three_app_made_get_repeats_reuse_pool_serves_1_2_3", func(t *testing.T) {
		recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
		replayNow := recAt.Add(time.Hour)
		mocks := make([]*models.Mock, 3)
		for i := 0; i < 3; i++ {
			m := makeDynHTTPMock(fmt.Sprintf("rep-%d", i), http.MethodGet, "api.local",
				"/items?req_id="+deterministicTestUUIDv4("rep3-rec", i+1), "", "", fmt.Sprintf(`{"n":%d}`, i+1), recAt.Add(time.Duration(i)*time.Millisecond))
			m.TestModeInfo.Consume = models.ConsumeReuse
			mocks[i] = m
		}
		mm, h, _ := runSingleOpenTestMM(t, mocks, replayNow, "")
		for i := 0; i < 3; i++ {
			want := fmt.Sprintf(`{"n":%d}`, i+1)
			if st, b := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local",
				"/items?req_id="+deterministicTestUUIDv4("rep3-live", i+1), "", "", nil); st != http.StatusOK || b != want {
				t.Fatalf("GET repeat %d/3: status=%d body=%q, want %s", i+1, st, b, want)
			}
		}
	})

	t.Run("row34_paging_by_date_and_timestamp_with_uuid_and_marks", func(t *testing.T) {
		recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		replayNow := recAt.Add(24 * time.Hour)
		cases := []struct {
			name    string
			recVals [3]string
			live0   string
			marked  bool
		}{
			{
				name:    "pagedate_uuid",
				recVals: [3]string{"2026-12-20", "2026-12-19", "2026-12-18"},
				live0:   "2026-12-20",
			},
			{
				name:    "pagets_uuid",
				recVals: [3]string{"2026-12-24T10:00:00Z", "2026-12-23T10:00:00Z", "2026-12-22T10:00:00Z"},
				live0:   "2026-12-24T10:00:00Z",
			},
			{
				name:    "pagetoday_uuid_marked",
				recVals: [3]string{"2026-12-24", "2026-12-23", "2026-12-22"},
				live0:   "2026-12-25",
				marked:  true,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				mocks := make([]*models.Mock, 3)
				for i := 0; i < 3; i++ {
					nextVal := ""
					if i+1 < 3 {
						nextVal = tc.recVals[i+1]
					}
					body := fmt.Sprintf(`{"before":%q,"request_id":%q}`, tc.recVals[i], deterministicTestUUIDv4("r34-rec-"+tc.name, i+1))
					resp := fmt.Sprintf(`{"page":%d,"next":%q}`, i, nextVal)
					m := makeDynHTTPMock(fmt.Sprintf("r34-%s-%d", tc.name, i), http.MethodPost, "page.local", "/events", "application/json", body, resp, recAt.Add(time.Duration(i)*time.Millisecond))
					if tc.marked {
						m.Spec.ReqBodyNoise = map[string][]string{"body.request_id": {}}
					}
					mocks[i] = m
				}
				mm, h, _ := runSingleOpenTestMM(t, mocks, replayNow, "")
				liveVals := [3]string{tc.live0, tc.recVals[1], tc.recVals[2]}
				for i := 0; i < 3; i++ {
					nextVal := ""
					if i+1 < 3 {
						nextVal = tc.recVals[i+1]
					}
					want := fmt.Sprintf(`{"page":%d,"next":%q}`, i, nextVal)
					liveBody := fmt.Sprintf(`{"before":%q,"request_id":%q}`, liveVals[i], deterministicTestUUIDv4("r34-live-"+tc.name, i+1))
					if st, b := sendOneDoorHTTP(t, h, mm, http.MethodPost, "page.local", "/events", "application/json", liveBody, nil, models.OutgoingOptions{}); st != http.StatusOK || b != want {
						t.Fatalf("%s page %d: status=%d body=%q, want 200 %s", tc.name, i, st, b, want)
					}
				}
			})
		}
	})
}
