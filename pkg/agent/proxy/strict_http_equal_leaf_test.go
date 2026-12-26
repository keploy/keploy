package proxy

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpint "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func makeJWTTokenForSub(sub string) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	pay := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"sub":%q,"iss":"test"}`, sub)))
	sig := base64.RawURLEncoding.EncodeToString([]byte("sig-" + sub + "-1234567890"))
	return "Bearer " + hdr + "." + pay + "." + sig
}

func makeDynHTTPMockWithHeaders(name, method, host, rawURL, ct, body, respBody string, recAt time.Time, extraHeaders map[string]string) *models.Mock {
	m := makeDynHTTPMock(name, method, host, rawURL, ct, body, respBody, recAt)
	for k, v := range extraHeaders {
		m.Spec.HTTPReq.Header[k] = v
	}
	return m
}

func runSingleOpenTestMM(t *testing.T, mocks []*models.Mock, replayClock time.Time, inboundBody string) (*MockManager, integrations.Integrations, *observer.ObservedLogs) {
	t.Helper()
	core, logs := observer.New(zap.InfoLevel)
	h := httpint.New(zap.New(core))
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return replayClock, true })
	mm.ResetForReplaySession()
	mm.ArmSetFence()
	wireRecordedAllForTest(mm, mocks)
	mm.SetMocksWithWindow(mocks, nil, models.BaseTime, replayClock.Add(24*time.Hour))
	mm.ServeExactTest("tc-equal-leaf", mocks)
	if inboundBody != "" {
		p := &Proxy{logger: zap.NewNop()}
		p.setMockManager(mm)
		p.SetInboundTestRequest(&models.TestRequest{
			Test: "tc-equal-leaf",
			Parts: []models.TestRequestPart{
				{Name: "body", Recorded: inboundBody, Sent: inboundBody},
			},
		})
	}
	return mm, h, logs
}

func sendRawHTTPWithHeaders(t *testing.T, h integrations.Integrations, mm integrations.MockMemDb, method, host, rawURL, ct, body string, extraHeaders map[string]string) (int, string) {
	t.Helper()
	st, respBody, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(method, host, rawURL, ct, body, extraHeaders))
	return st, respBody
}

// noExactViewMemDb wraps MockManager behind integrations.MockMemDb without
// exposing ExactView so tests exercise the shrinking-pool path directly.
type noExactViewMemDb struct {
	integrations.MockMemDb
	mm *MockManager
}

func (w *noExactViewMemDb) OwnedByOpenTest(m *models.Mock) bool {
	return w.mm.OwnedByOpenTest(m)
}
func (w *noExactViewMemDb) StagingEpoch() uint64 {
	return w.mm.StagingEpoch()
}
func (w *noExactViewMemDb) AppClockNow(fallback time.Time) time.Time {
	return integrations.AppClockNow(w.mm, fallback)
}

func TestStrictHTTP_EqualLeafSelectionMatrix(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	t.Run("business_date_per_day_body_right_last", func(t *testing.T) {
		const n = 20
		mocks := make([]*models.Mock, 0, n)
		for i := 0; i < n; i++ {
			day := fmt.Sprintf("2026-03-%02d", i+1)
			body := fmt.Sprintf(`{"requestId":%q,"checkIn":%q}`, deterministicTestUUIDv4("biz-day", i+1), day)
			mocks = append(mocks, makeDynHTTPMock(fmt.Sprintf("day-%d", i+1), http.MethodPost, "api.local", "/availability", "application/json", body, fmt.Sprintf(`{"day":%d}`, i+1), recAt.Add(time.Duration(i)*time.Millisecond)))
		}
		mm, h, _ := runSingleOpenTestMM(t, mocks, recAt.Add(10*time.Second), "")
		liveBody := fmt.Sprintf(`{"requestId":%q,"checkIn":"2026-03-20"}`, deterministicTestUUIDv4("biz-day-live", 20))
		st, resp := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/availability", "application/json", liveBody, nil)
		if st != http.StatusOK || resp != `{"day":20}` {
			t.Fatalf("expected 200 day 20 (right recording last), got status=%d body=%q", st, resp)
		}
	})

	t.Run("business_date_per_day_query_right_last", func(t *testing.T) {
		const n = 20
		mocks := make([]*models.Mock, 0, n)
		for i := 0; i < n; i++ {
			day := fmt.Sprintf("2026-03-%02d", i+1)
			u := fmt.Sprintf("/availability?requestId=%s&checkIn=%s", deterministicTestUUIDv4("biz-q", i+1), day)
			mocks = append(mocks, makeDynHTTPMock(fmt.Sprintf("qday-%d", i+1), http.MethodGet, "api.local", u, "", "", fmt.Sprintf(`{"day":%d}`, i+1), recAt.Add(time.Duration(i)*time.Millisecond)))
		}
		mm, h, _ := runSingleOpenTestMM(t, mocks, recAt.Add(10*time.Second), "")
		liveU := fmt.Sprintf("/availability?requestId=%s&checkIn=2026-03-20", deterministicTestUUIDv4("biz-q-live", 20))
		st, resp := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", liveU, "", "", nil)
		if st != http.StatusOK || resp != `{"day":20}` {
			t.Fatalf("expected 200 query day 20, got status=%d body=%q", st, resp)
		}
	})

	t.Run("slot_per_hour_right_last", func(t *testing.T) {
		const n = 18
		mocks := make([]*models.Mock, 0, n)
		for i := 0; i < n; i++ {
			slot := fmt.Sprintf("2026-12-26T%02d:00:00Z", 5+i)
			body := fmt.Sprintf(`{"requestId":%q,"slot":%q}`, deterministicTestUUIDv4("slot", i+1), slot)
			mocks = append(mocks, makeDynHTTPMock(fmt.Sprintf("slot-%d", i+1), http.MethodPost, "api.local", "/reservations", "application/json", body, fmt.Sprintf(`{"slot":%d}`, i+1), recAt.Add(time.Duration(i)*time.Millisecond)))
		}
		mm, h, _ := runSingleOpenTestMM(t, mocks, recAt.Add(10*time.Second), "")
		liveBody := fmt.Sprintf(`{"requestId":%q,"slot":"2026-12-26T22:00:00Z"}`, deterministicTestUUIDv4("slot-live", 18))
		st, resp := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/reservations", "application/json", liveBody, nil)
		if st != http.StatusOK || resp != `{"slot":18}` {
			t.Fatalf("expected 200 slot 18, got status=%d body=%q", st, resp)
		}
	})

	t.Run("uuid_with_suffix_pdf_right_last", func(t *testing.T) {
		const n = 18
		mocks := make([]*models.Mock, 0, n)
		for i := 0; i < n; i++ {
			day := fmt.Sprintf("2027-01-%02d", i+1)
			file := deterministicTestUUIDv4("pdf", i+1) + ".pdf"
			body := fmt.Sprintf(`{"file":%q,"expires":%q}`, file, day)
			mocks = append(mocks, makeDynHTTPMock(fmt.Sprintf("pdf-%d", i+1), http.MethodPost, "api.local", "/files", "application/json", body, fmt.Sprintf(`{"file":%d}`, i+1), recAt.Add(time.Duration(i)*time.Millisecond)))
		}
		mm, h, _ := runSingleOpenTestMM(t, mocks, recAt.Add(10*time.Second), "")
		liveBody := fmt.Sprintf(`{"file":%q,"expires":"2027-01-18"}`, deterministicTestUUIDv4("pdf-live", 18)+".pdf")
		st, resp := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/files", "application/json", liveBody, nil)
		if st != http.StatusOK || resp != `{"file":18}` {
			t.Fatalf("expected 200 file 18, got status=%d body=%q", st, resp)
		}
	})

	t.Run("prefixed_uuid_req_dash_right_last", func(t *testing.T) {
		const n = 18
		mocks := make([]*models.Mock, 0, n)
		for i := 0; i < n; i++ {
			label := fmt.Sprintf("A9xK2mQ7pL4vR8nW%04d", i+1)
			body := fmt.Sprintf(`{"id":"req-%s","label":%q}`, deterministicTestUUIDv4("pref", i+1), label)
			mocks = append(mocks, makeDynHTTPMock(fmt.Sprintf("pref-%d", i+1), http.MethodPost, "api.local", "/orders", "application/json", body, fmt.Sprintf(`{"order":%d}`, i+1), recAt.Add(time.Duration(i)*time.Millisecond)))
		}
		mm, h, _ := runSingleOpenTestMM(t, mocks, recAt.Add(10*time.Second), "")
		liveBody := fmt.Sprintf(`{"id":"req-%s","label":"A9xK2mQ7pL4vR8nW0018"}`, deterministicTestUUIDv4("pref-live", 18))
		st, resp := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/orders", "application/json", liveBody, nil)
		if st != http.StatusOK || resp != `{"order":18}` {
			t.Fatalf("expected 200 order 18, got status=%d body=%q", st, resp)
		}
	})

	t.Run("soap_xml_right_last", func(t *testing.T) {
		const n = 18
		mocks := make([]*models.Mock, 0, n)
		for i := 0; i < n; i++ {
			day := fmt.Sprintf("2026-04-%02d", i+1)
			body := fmt.Sprintf(`<Envelope><Body><Book><MessageID>%s</MessageID><ServiceDate>%s</ServiceDate></Book></Body></Envelope>`, deterministicTestUUIDv4("soap", i+1), day)
			mocks = append(mocks, makeDynHTTPMock(fmt.Sprintf("soap-%d", i+1), http.MethodPost, "api.local", "/soap", "application/xml", body, fmt.Sprintf(`<Resp>%d</Resp>`, i+1), recAt.Add(time.Duration(i)*time.Millisecond)))
		}
		mm, h, _ := runSingleOpenTestMM(t, mocks, recAt.Add(10*time.Second), "")
		liveBody := fmt.Sprintf(`<Envelope><Body><Book><MessageID>%s</MessageID><ServiceDate>2026-04-18</ServiceDate></Book></Body></Envelope>`, deterministicTestUUIDv4("soap-live", 18))
		st, resp := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/soap", "application/xml", liveBody, nil)
		if st != http.StatusOK || resp != `<Resp>18</Resp>` {
			t.Fatalf("expected 200 SOAP 18, got status=%d body=%q", st, resp)
		}
	})

	t.Run("ndjson_line_json_right_last", func(t *testing.T) {
		const n = 18
		mocks := make([]*models.Mock, 0, n)
		for i := 0; i < n; i++ {
			body := fmt.Sprintf("{\"id\":%q,\"kind\":\"head\"}\n{\"batch\":%d,\"code\":\"B%04d\"}\n", deterministicTestUUIDv4("ndjson", i+1), i+1, i+1)
			mocks = append(mocks, makeDynHTTPMock(fmt.Sprintf("ndj-%d", i+1), http.MethodPost, "api.local", "/bulk", "application/x-ndjson", body, fmt.Sprintf(`{"batch":%d}`, i+1), recAt.Add(time.Duration(i)*time.Millisecond)))
		}
		mm, h, _ := runSingleOpenTestMM(t, mocks, recAt.Add(10*time.Second), "")
		liveBody := fmt.Sprintf("{\"id\":%q,\"kind\":\"head\"}\n{\"batch\":18,\"code\":\"B0018\"}\n", deterministicTestUUIDv4("ndjson-live", 18))
		st, resp := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/bulk", "application/x-ndjson", liveBody, nil)
		if st != http.StatusOK || resp != `{"batch":18}` {
			t.Fatalf("expected 200 NDJSON 18, got status=%d body=%q", st, resp)
		}
	})

	t.Run("array_items_noise_right_last", func(t *testing.T) {
		const n = 18
		mocks := make([]*models.Mock, 0, n)
		for i := 0; i < n; i++ {
			body := fmt.Sprintf(`{"items":[{"seq":"seq-%d","sku":"SKU-%03d"}],"tag":"T%02d"}`, i+100, i+1, i+1)
			m := makeDynHTTPMock(fmt.Sprintf("arr-%d", i+1), http.MethodPost, "api.local", "/items", "application/json", body, fmt.Sprintf(`{"item":%d}`, i+1), recAt.Add(time.Duration(i)*time.Millisecond))
			m.Spec.ReqBodyNoise = map[string][]string{"body.items[].seq": {}}
			mocks = append(mocks, m)
		}
		mm, h, _ := runSingleOpenTestMM(t, mocks, recAt.Add(10*time.Second), "")
		liveBody := `{"items":[{"seq":"seq-99999","sku":"SKU-018"}],"tag":"T18"}`
		st, resp := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/items", "application/json", liveBody, nil)
		if st != http.StatusOK || resp != `{"item":18}` {
			t.Fatalf("expected 200 item 18, got status=%d body=%q", st, resp)
		}
	})

	t.Run("expiry_plus_3d_vs_plus_7d_right_last", func(t *testing.T) {
		const n = 18
		mocks := make([]*models.Mock, 0, n)
		for i := 0; i < n; i++ {
			exp := recAt.AddDate(0, 0, 3)
			if i == n-1 {
				exp = recAt.AddDate(0, 0, 7)
			}
			body := fmt.Sprintf(`{"id":%q,"expiresAt":%q}`, deterministicTestUUIDv4("exp", i+1), exp.Format(time.RFC3339))
			mocks = append(mocks, makeDynHTTPMock(fmt.Sprintf("exp-%d", i+1), http.MethodPost, "api.local", "/tokens", "application/json", body, fmt.Sprintf(`{"tok":%d}`, i+1), recAt.Add(time.Duration(i)*time.Millisecond)))
		}
		replayNow := recAt.AddDate(0, 0, 1)
		mm, h, _ := runSingleOpenTestMM(t, mocks, replayNow, "")
		liveBody := fmt.Sprintf(`{"id":%q,"expiresAt":%q}`, deterministicTestUUIDv4("exp-live", 18), replayNow.AddDate(0, 0, 7).Format(time.RFC3339))
		st, resp := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/tokens", "application/json", liveBody, nil)
		if st != http.StatusOK || resp != `{"tok":18}` {
			t.Fatalf("expected 200 +7d token 18, got status=%d body=%q", st, resp)
		}
	})

	t.Run("two_users_same_route_and_body_right_last", func(t *testing.T) {
		const n = 20
		tokA := makeJWTTokenForSub("user-alpha")
		tokB := makeJWTTokenForSub("user-beta")
		mocks := make([]*models.Mock, 0, n)
		for i := 0; i < n; i++ {
			tok := tokA
			action := "add"
			if i == 0 {
				action = "view"
			}
			if i == n-1 {
				tok = tokB
			}
			body := fmt.Sprintf(`{"action":%q,"id":%q}`, action, deterministicTestUUIDv4("usr", i+1))
			mocks = append(mocks, makeDynHTTPMockWithHeaders(
				fmt.Sprintf("usr-%d", i+1), http.MethodPost, "api.local", "/cart/events", "application/json", body,
				fmt.Sprintf(`{"userMock":%d}`, i+1), recAt.Add(time.Duration(i)*time.Millisecond),
				map[string]string{"Authorization": tok},
			))
		}
		mm, h, _ := runSingleOpenTestMM(t, mocks, recAt.Add(10*time.Second), "")
		liveBody := fmt.Sprintf(`{"action":"add","id":%q}`, deterministicTestUUIDv4("usr-live", 20))
		st, resp := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/cart/events", "application/json", liveBody, map[string]string{"Authorization": tokB})
		if st != http.StatusOK || resp != `{"userMock":20}` {
			t.Fatalf("expected 200 user-beta mock 20, got status=%d body=%q", st, resp)
		}
	})

	t.Run("two_hosts_same_path_right_last", func(t *testing.T) {
		const n = 20
		mocks := make([]*models.Mock, 0, n)
		for i := 0; i < n; i++ {
			host := "host-a.local"
			if i == n-1 {
				host = "host-b.local"
			}
			body := fmt.Sprintf(`{"op":"query","id":%q}`, deterministicTestUUIDv4("host", i+1))
			mocks = append(mocks, makeDynHTTPMock(fmt.Sprintf("host-%d", i+1), http.MethodPost, host, "/graphql", "application/json", body, fmt.Sprintf(`{"hostMock":%d}`, i+1), recAt.Add(time.Duration(i)*time.Millisecond)))
		}
		mm, h, _ := runSingleOpenTestMM(t, mocks, recAt.Add(10*time.Second), "")
		liveBody := fmt.Sprintf(`{"op":"query","id":%q}`, deterministicTestUUIDv4("host-live", 20))
		st, resp := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "host-b.local", "/graphql", "application/json", liveBody, nil)
		if st != http.StatusOK || resp != `{"hostMock":20}` {
			t.Fatalf("expected 200 host-b mock 20, got status=%d body=%q", st, resp)
		}
	})

	t.Run("multipart_2MB_file_A_vs_B_right_last", func(t *testing.T) {
		boundary := "----TestBound2MB"
		ct := "multipart/form-data; boundary=" + boundary
		makeMP := func(reqID string, fill byte) string {
			payload := strings.Repeat(string(fill), 2*1024*1024)
			return "--" + boundary + "\r\n" +
				"Content-Disposition: form-data; name=\"requestId\"\r\n\r\n" + reqID + "\r\n" +
				"--" + boundary + "\r\n" +
				"Content-Disposition: form-data; name=\"file\"; filename=\"doc.bin\"\r\n" +
				"Content-Type: application/octet-stream\r\n\r\n" + payload + "\r\n" +
				"--" + boundary + "--\r\n"
		}
		mocks := []*models.Mock{
			makeDynHTTPMock("mp-A", http.MethodPost, "files.local", "/upload", ct, makeMP(deterministicTestUUIDv4("mp", 1), 'A'), `{"file":"A"}`, recAt),
			makeDynHTTPMock("mp-B", http.MethodPost, "files.local", "/upload", ct, makeMP(deterministicTestUUIDv4("mp", 2), 'B'), `{"file":"B"}`, recAt.Add(time.Millisecond)),
		}
		mm, h, _ := runSingleOpenTestMM(t, mocks, recAt.Add(10*time.Second), "")
		liveBody := makeMP(deterministicTestUUIDv4("mp-live", 2), 'B')
		st, resp := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "files.local", "/upload", ct, liveBody, nil)
		if st != http.StatusOK || resp != `{"file":"B"}` {
			t.Fatalf("expected 200 2MB multipart file B, got status=%d body=%q", st, resp)
		}
	})

	t.Run("xml_2MB_right_last", func(t *testing.T) {
		pad := strings.Repeat("x", 1500*1024)
		makeXML := func(id, tag string) string {
			return fmt.Sprintf(`<Doc><Id>%s</Id><Tag>%s</Tag><Blob>%s</Blob></Doc>`, id, tag, pad)
		}
		mocks := []*models.Mock{
			makeDynHTTPMock("xml-1", http.MethodPost, "xml.local", "/xml-doc", "application/xml", makeXML(deterministicTestUUIDv4("xml2m", 1), "ALPHA"), `<Ok>1</Ok>`, recAt),
			makeDynHTTPMock("xml-2", http.MethodPost, "xml.local", "/xml-doc", "application/xml", makeXML(deterministicTestUUIDv4("xml2m", 2), "OMEGA"), `<Ok>2</Ok>`, recAt.Add(time.Millisecond)),
		}
		mm, h, logs := runSingleOpenTestMM(t, mocks, recAt.Add(10*time.Second), "")
		liveBody := makeXML(deterministicTestUUIDv4("xml2m-live", 2), "OMEGA")
		st, resp := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "xml.local", "/xml-doc", "application/xml", liveBody, nil)
		if st != http.StatusOK || resp != `<Ok>2</Ok>` {
			t.Fatalf("expected 200 2MB XML 2, got status=%d body=%q logs=%v", st, resp, logs.All())
		}
	})

	t.Run("plain_text_300KB_right_last", func(t *testing.T) {
		const n = 18
		filler := strings.Repeat("common static payload line for body padding\n", 7000)
		mocks := make([]*models.Mock, 0, n)
		for i := 0; i < n; i++ {
			body := fmt.Sprintf("req_id=%s\n%ssection=doc-%02d\n", deterministicTestUUIDv4("txt", i+1), filler, i+1)
			mocks = append(mocks, makeDynHTTPMock(fmt.Sprintf("txt-%d", i+1), http.MethodPost, "txt.local", "/notes", "text/plain", body, fmt.Sprintf("doc-%d", i+1), recAt.Add(time.Duration(i)*time.Millisecond)))
		}
		mm, h, _ := runSingleOpenTestMM(t, mocks, recAt.Add(10*time.Second), "")
		liveBody := fmt.Sprintf("req_id=%s\n%ssection=doc-18\n", deterministicTestUUIDv4("txt-live", 18), filler)
		st, resp := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "txt.local", "/notes", "text/plain", liveBody, nil)
		if st != http.StatusOK || resp != "doc-18" {
			t.Fatalf("expected 200 300KB text doc-18, got status=%d body=%q", st, resp)
		}
	})

	t.Run("query_with_semicolon_and_bad_percent", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			q    string
		}{
			{name: "semicolon", q: "filter=a;b&label="},
			{name: "bad_percent", q: "filter=%zz&label="},
		} {
			t.Run(tc.name, func(t *testing.T) {
				const n = 18
				mocks := make([]*models.Mock, 0, n)
				for i := 0; i < n; i++ {
					u := fmt.Sprintf("/orders?%sL%04d", tc.q, i+1)
					mocks = append(mocks, makeDynHTTPMock(fmt.Sprintf("q-%s-%d", tc.name, i+1), http.MethodGet, "api.local", u, "", "", fmt.Sprintf(`{"hit":%d}`, i+1), recAt.Add(time.Duration(i)*time.Millisecond)))
				}
				mm, h, _ := runSingleOpenTestMM(t, mocks, recAt.Add(10*time.Second), "")
				liveU := fmt.Sprintf("/orders?%sL0018", tc.q)
				st, resp := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", liveU, "", "", nil)
				if st != http.StatusOK || resp != `{"hit":18}` {
					t.Fatalf("expected 200 %s hit 18, got status=%d body=%q", tc.name, st, resp)
				}
			})
		}
	})

	t.Run("stay_night_dates_clock_distance", func(t *testing.T) {
		for _, recHourUTC := range []int{6, 12} {
			anchor := time.Date(2026, 12, 24, recHourUTC, 10, 0, 0, time.UTC)
			for _, nights := range []int{2, 7} {
				for _, replayShiftDays := range []int{0, 1, 3} {
					name := fmt.Sprintf("h%02d_%d_nights_shift_%dd", recHourUTC, nights, replayShiftDays)
					t.Run(name, func(t *testing.T) {
						mocks := make([]*models.Mock, 0, nights)
						for i := 0; i < nights; i++ {
							night := anchor.AddDate(0, 0, i).Format("2006-01-02")
							body := fmt.Sprintf(`{"id":%q,"night":%q}`, deterministicTestUUIDv4(name, i+1), night)
							mocks = append(mocks, makeDynHTTPMock(fmt.Sprintf("night-%d", i), http.MethodPost, "hotel.local", "/stay", "application/json", body, fmt.Sprintf(`{"nightIdx":%d}`, i), anchor.Add(time.Duration(i)*time.Millisecond)))
						}
						replayNow := anchor.AddDate(0, 0, replayShiftDays)
						if replayShiftDays > 0 && recHourUTC == 6 {
							replayNow = replayNow.Add(4*time.Hour + 7*time.Minute)
						}
						mm, h, _ := runSingleOpenTestMM(t, mocks, replayNow, "")
						for i := 0; i < nights; i++ {
							liveNight := replayNow.AddDate(0, 0, i).Format("2006-01-02")
							liveBody := fmt.Sprintf(`{"id":%q,"night":%q}`, deterministicTestUUIDv4(name+"-live", i+1), liveNight)
							st, resp := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "hotel.local", "/stay", "application/json", liveBody, nil)
							want := fmt.Sprintf(`{"nightIdx":%d}`, i)
							if st != http.StatusOK || resp != want {
								t.Fatalf("%s call %d (live night %s): want 200 %s, got status=%d body=%q", name, i, liveNight, want, st, resp)
							}
						}
					})
				}
			}
		}

		// Outside-test recordings (worker/unfiltered scope) with 7 nights replayed +1d.
		t.Run("outside_test_7_nights_shift_1d", func(t *testing.T) {
			anchor := time.Date(2026, 12, 24, 6, 10, 0, 0, time.UTC)
			replayNow := anchor.AddDate(0, 0, 1).Add(4*time.Hour + 7*time.Minute)
			const nights = 7
			mocks := make([]*models.Mock, 0, nights)
			for i := 0; i < nights; i++ {
				night := anchor.AddDate(0, 0, i).Format("2006-01-02")
				body := fmt.Sprintf(`{"id":%q,"night":%q}`, deterministicTestUUIDv4("out7", i+1), night)
				m := makeDynHTTPMock(fmt.Sprintf("out-night-%d", i), http.MethodPost, "hotel.local", "/stay", "application/json", body, fmt.Sprintf(`{"nightIdx":%d}`, i), anchor.Add(time.Duration(i)*time.Millisecond))
				m.TestModeInfo.Lifetime = models.LifetimeSession
				m.TestModeInfo.Consume = models.ConsumeCursorSaturate
				mocks = append(mocks, m)
			}
			core, _ := observer.New(zap.InfoLevel)
			h := httpint.New(zap.New(core))
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return replayNow, true })
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			wireRecordedAllForTest(mm, mocks)
			mm.SetMocksWithWindow(nil, mocks, models.BaseTime, replayNow.Add(24*time.Hour))
			names := make([]string, 0, len(mocks))
			for _, m := range mocks {
				names = append(names, m.Name)
			}
			mm.ServeExactWorker(names)
			for i := 0; i < nights; i++ {
				liveNight := replayNow.AddDate(0, 0, i).Format("2006-01-02")
				liveBody := fmt.Sprintf(`{"id":%q,"night":%q}`, deterministicTestUUIDv4("out7-live", i+1), liveNight)
				st, resp := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "hotel.local", "/stay", "application/json", liveBody, nil)
				want := fmt.Sprintf(`{"nightIdx":%d}`, i)
				if st != http.StatusOK || resp != want {
					t.Fatalf("outside 7 nights call %d (live night %s): want 200 %s, got status=%d body=%q", i, liveNight, want, st, resp)
				}
			}
		})

		t.Run("2_nights_reverse_order_shift_3d", func(t *testing.T) {
			mocks := []*models.Mock{
				makeDynHTTPMock("night-1", http.MethodPost, "hotel.local", "/stay", "application/json",
					fmt.Sprintf(`{"id":%q,"night":%q}`, deterministicTestUUIDv4("rev", 2), recAt.AddDate(0, 0, 1).Format("2006-01-02")),
					`{"nightIdx":1}`, recAt),
				makeDynHTTPMock("night-0", http.MethodPost, "hotel.local", "/stay", "application/json",
					fmt.Sprintf(`{"id":%q,"night":%q}`, deterministicTestUUIDv4("rev", 1), recAt.Format("2006-01-02")),
					`{"nightIdx":0}`, recAt.Add(time.Millisecond)),
			}
			// Under Date Rule V3, at +3d neither live night equals a recorded
			// date, so same-clock-distance picks night-0 even in reverse order.
			replayNow := recAt.AddDate(0, 0, 3)
			mm, h, _ := runSingleOpenTestMM(t, mocks, replayNow, "")
			liveBody := fmt.Sprintf(`{"id":%q,"night":%q}`, deterministicTestUUIDv4("rev-live", 1), replayNow.Format("2006-01-02"))
			st, resp := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "hotel.local", "/stay", "application/json", liveBody, nil)
			if st != http.StatusOK || resp != `{"nightIdx":0}` {
				t.Fatalf("reverse order shift +3d: want 200 nightIdx 0, got status=%d body=%q", st, resp)
			}
		})

		// Date Rule V3 paging rows: pagetoday, pagetodaymid, pagedate, pagemid,
		// pagets, pagenow at +1d (+0m, +30m, +4h), inside and outside a test.
		t.Run("date_rule_v3_paging_all_times_of_day", func(t *testing.T) {
			baseRec := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
			offsets := []struct {
				name  string
				delta time.Duration
			}{
				{"0m", 24 * time.Hour},
				{"30m", 24*time.Hour + 30*time.Minute},
				{"4h", 24*time.Hour + 4*time.Hour},
			}
			for _, off := range offsets {
				off := off
				t.Run(off.name, func(t *testing.T) {
					replayNow := baseRec.Add(off.delta)
					cases := []struct {
						name    string
						outside bool
						withID  bool
						recVals [3]string
						live0   string
					}{
						{
							name:    "pagetoday_plain",
							recVals: [3]string{"2026-12-24", "2026-12-23", "2026-12-22"},
							live0:   "2026-12-25",
						},
						{
							name:    "pagetoday_plain_with_uuid",
							withID:  true,
							recVals: [3]string{"2026-12-24", "2026-12-23", "2026-12-22"},
							live0:   "2026-12-25",
						},
						{
							name:    "pagetodaymid",
							recVals: [3]string{"2026-12-24T00:00:00Z", "2026-12-23T00:00:00Z", "2026-12-22T00:00:00Z"},
							live0:   "2026-12-25T00:00:00Z",
						},
						{
							name:    "pagedate_inside",
							recVals: [3]string{"2026-12-20", "2026-12-19", "2026-12-18"},
							live0:   "2026-12-20",
						},
						{
							name:    "pagedate_outside",
							outside: true,
							recVals: [3]string{"2026-12-20", "2026-12-19", "2026-12-18"},
							live0:   "2026-12-20",
						},
						{
							name:    "pagemid_inside",
							recVals: [3]string{"2026-12-20T00:00:00Z", "2026-12-19T00:00:00Z", "2026-12-18T00:00:00Z"},
							live0:   "2026-12-20T00:00:00Z",
						},
						{
							name:    "pagemid_outside",
							outside: true,
							recVals: [3]string{"2026-12-20T00:00:00Z", "2026-12-19T00:00:00Z", "2026-12-18T00:00:00Z"},
							live0:   "2026-12-20T00:00:00Z",
						},
						{
							name:    "pagets_inside",
							recVals: [3]string{"2026-12-24T10:00:00Z", "2026-12-23T10:00:00Z", "2026-12-22T10:00:00Z"},
							live0:   "2026-12-24T10:00:00Z",
						},
						{
							name:    "pagets_outside",
							outside: true,
							recVals: [3]string{"2026-12-24T10:00:00Z", "2026-12-23T10:00:00Z", "2026-12-22T10:00:00Z"},
							live0:   "2026-12-24T10:00:00Z",
						},
						{
							name:    "pagenow_inside",
							recVals: [3]string{"2026-12-24T10:00:00Z", "2026-12-23T10:00:00Z", "2026-12-22T10:00:00Z"},
							live0:   replayNow.Format(time.RFC3339),
						},
						{
							name:    "pagenow_outside",
							outside: true,
							recVals: [3]string{"2026-12-24T10:00:00Z", "2026-12-23T10:00:00Z", "2026-12-22T10:00:00Z"},
							live0:   replayNow.Format(time.RFC3339),
						},
						{
							name:    "pagetoday_outside",
							outside: true,
							recVals: [3]string{"2026-12-24", "2026-12-23", "2026-12-22"},
							live0:   "2026-12-25",
						},
					}
					for _, tc := range cases {
						tc := tc
						t.Run(tc.name, func(t *testing.T) {
							mocks := make([]*models.Mock, 0, 3)
							for i := 0; i < 3; i++ {
								u := "/events?before=" + tc.recVals[i]
								if tc.withID {
									u += "&req=" + deterministicTestUUIDv4("pg-rec-"+tc.name, i+1)
								}
								nextVal := ""
								if i+1 < 3 {
									nextVal = tc.recVals[i+1]
								}
								m := makeDynHTTPMock(fmt.Sprintf("%s-%d", tc.name, i), http.MethodGet, "page.local", u, "", "", fmt.Sprintf(`{"page":%d,"next":%q}`, i, nextVal), baseRec.Add(time.Duration(i)*time.Millisecond))
								if tc.outside {
									m.TestModeInfo.Lifetime = models.LifetimeSession
									m.TestModeInfo.Consume = models.ConsumeReuse
								}
								mocks = append(mocks, m)
							}
							var mm *MockManager
							var h integrations.Integrations
							if tc.outside {
								h = httpint.New(zap.NewNop())
								mm = NewMockManager(nil, nil, zap.NewNop())
								t.Cleanup(mm.Close)
								mm.SetExactMatching(true)
								mm.SetAppClock(func(time.Time) (time.Time, bool) { return replayNow, true })
								mm.ResetForReplaySession()
								mm.ArmSetFence()
								wireRecordedAllForTest(mm, mocks)
								mm.SetMocksWithWindow(nil, mocks, models.BaseTime, replayNow.Add(24*time.Hour))
								names := make([]string, 0, len(mocks))
								for _, m := range mocks {
									names = append(names, m.Name)
								}
								mm.ServeExactWorker(names)
							} else {
								mm, h, _ = runSingleOpenTestMM(t, mocks, replayNow, "")
							}
							liveVals := [3]string{tc.live0, tc.recVals[1], tc.recVals[2]}
							for i := 0; i < 3; i++ {
								u := "/events?before=" + liveVals[i]
								if tc.withID {
									u += "&req=" + deterministicTestUUIDv4("pg-live-"+tc.name, i+1)
								}
								st, resp := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "page.local", u, "", "", nil)
								nextVal := ""
								if i+1 < 3 {
									nextVal = tc.recVals[i+1]
								}
								want := fmt.Sprintf(`{"page":%d,"next":%q}`, i, nextVal)
								if st != http.StatusOK || resp != want {
									t.Fatalf("%s/%s page %d (val=%s): want 200 %s, got status=%d body=%q", off.name, tc.name, i, liveVals[i], want, st, resp)
								}
							}
						})
					}
				})
			}
		})

		t.Run("fixed_date_twice_then_day_before_inside_test_no_id", func(t *testing.T) {
			// Same fixed date asked twice, then the day before, inside a test,
			// with no per-call ID, replayed +1d later: call 1 gets rec 0 (D0),
			// call 2 (repeated D0) gets rec 0 (repeat) or rec 1 (if recorded
			// twice), call 3 (D-1) gets D-1 (never stolen by call 2).
			baseRec := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
			d0 := "2026-12-20"
			dm1 := "2026-12-19"
			mocks := []*models.Mock{
				makeDynHTTPMock("fx-1", http.MethodGet, "hotel.local", "/rates?day="+d0, "", "", `{"day":"D0-1"}`, baseRec),
				makeDynHTTPMock("fx-2", http.MethodGet, "hotel.local", "/rates?day="+d0, "", "", `{"day":"D0-2"}`, baseRec.Add(time.Millisecond)),
				makeDynHTTPMock("fx-3", http.MethodGet, "hotel.local", "/rates?day="+dm1, "", "", `{"day":"D-1"}`, baseRec.Add(2*time.Millisecond)),
			}
			replayNow := baseRec.AddDate(0, 0, 1)
			mm, h, _ := runSingleOpenTestMM(t, mocks, replayNow, "")
			if st, r := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "hotel.local", "/rates?day="+d0, "", "", nil); st != http.StatusOK || r != `{"day":"D0-1"}` {
				t.Fatalf("call 1 (D0): got %d %q, want 200 D0-1", st, r)
			}
			if st, r := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "hotel.local", "/rates?day="+d0, "", "", nil); st != http.StatusOK || r != `{"day":"D0-2"}` {
				t.Fatalf("call 2 (D0 repeat): got %d %q, want 200 D0-2", st, r)
			}
			if st, r := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "hotel.local", "/rates?day="+dm1, "", "", nil); st != http.StatusOK || r != `{"day":"D-1"}` {
				t.Fatalf("call 3 (D-1): got %d %q, want 200 D-1", st, r)
			}
		})

		t.Run("fixed_date_2000_invoices_next_day_zero_judgments", func(t *testing.T) {
			prevVerify := integrations.ExactViewVerify.Swap(false)
			t.Cleanup(func() { integrations.ExactViewVerify.Store(prevVerify) })
			const n = 2000
			mocks := make([]*models.Mock, 0, n)
			for i := 0; i < n; i++ {
				body := fmt.Sprintf(`{"invoice":"INV-%04d","dueDate":"2026-12-24","amount":%d}`, i+1, (i+1)*10)
				m := makeDynHTTPMock(fmt.Sprintf("inv-%d", i+1), http.MethodPost, "billing.local", "/invoices", "application/json", body, fmt.Sprintf(`{"ok":%d}`, i+1), recAt.Add(time.Duration(i)*time.Millisecond))
				m.TestModeInfo.IsFiltered = true
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				m.DeriveLifetime()
				mocks = append(mocks, m)
			}
			replayNow := recAt.AddDate(0, 0, 1)
			mm, h, _ := runSingleOpenTestMM(t, mocks, replayNow, "")
			before := httpint.StrictDynamicJudgedCount()
			start := time.Now()
			for i := 0; i < n; i++ {
				body := fmt.Sprintf(`{"invoice":"INV-%04d","dueDate":"2026-12-24","amount":%d}`, i+1, (i+1)*10)
				st, resp := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "billing.local", "/invoices", "application/json", body, nil)
				want := fmt.Sprintf(`{"ok":%d}`, i+1)
				if st != http.StatusOK || resp != want {
					t.Fatalf("invoice %d: want 200 %s, got status=%d body=%q", i+1, want, st, resp)
				}
			}
			elapsed := time.Since(start)
			judged := httpint.StrictDynamicJudgedCount() - before
			if judged != 0 {
				t.Fatalf("fixed-date 2000 invoices in recorded order must cost 0 dynamic judgments, got %d (elapsed=%s)", judged, elapsed)
			}
			t.Logf("2000 fixed-date invoices next day: judged=%d elapsed=%s", judged, elapsed)
		})

		t.Run("fixed_inbound_business_date_1d_later", func(t *testing.T) {
			const n = 18
			mocks := make([]*models.Mock, 0, n)
			for i := 0; i < n; i++ {
				day := fmt.Sprintf("2026-12-%02d", 10+i)
				body := fmt.Sprintf(`{"id":%q,"businessDate":%q}`, deterministicTestUUIDv4("fixd", i+1), day)
				mocks = append(mocks, makeDynHTTPMock(fmt.Sprintf("fixd-%d", i+1), http.MethodPost, "biz.local", "/invoice", "application/json", body, fmt.Sprintf(`{"inv":%d}`, i+1), recAt.Add(time.Duration(i)*time.Millisecond)))
			}
			replayNow := recAt.AddDate(0, 0, 1)
			mm, h, _ := runSingleOpenTestMM(t, mocks, replayNow, `{"businessDate":"2026-12-27"}`)
			liveBody := fmt.Sprintf(`{"id":%q,"businessDate":"2026-12-27"}`, deterministicTestUUIDv4("fixd-live", 18))
			st, resp := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "biz.local", "/invoice", "application/json", liveBody, nil)
			if st != http.StatusOK || resp != `{"inv":18}` {
				t.Fatalf("expected 200 inbound fixed business date mock 18, got status=%d body=%q", st, resp)
			}
		})

		// nightsfix: seven fixed consecutive dates near today, new ID each,
		// asked in order, inside and outside a test (reusable GET), replayed +1d.
		t.Run("nightsfix_7_fixed_consecutive_dates_in_order_1d_later", func(t *testing.T) {
			anchor := time.Date(2026, 12, 24, 6, 10, 0, 0, time.UTC)
			replayNow := anchor.AddDate(0, 0, 1).Add(4 * time.Hour)
			const nights = 7
			for _, outside := range []bool{false, true} {
				sub := "inside_test"
				if outside {
					sub = "outside_test_get"
				}
				t.Run(sub, func(t *testing.T) {
					mocks := make([]*models.Mock, 0, nights)
					for i := 0; i < nights; i++ {
						day := anchor.AddDate(0, 0, i).Format("2006-01-02")
						u := fmt.Sprintf("/stay?id=%s&day=%s", deterministicTestUUIDv4("nfix-"+sub, i+1), day)
						m := makeDynHTTPMock(fmt.Sprintf("nfix-%s-%d", sub, i), http.MethodGet, "hotel.local", u, "", "", fmt.Sprintf(`{"fixedIdx":%d}`, i), anchor.Add(time.Duration(i)*time.Millisecond))
						if outside {
							m.TestModeInfo.Lifetime = models.LifetimeSession
							m.TestModeInfo.Consume = models.ConsumeReuse
						}
						mocks = append(mocks, m)
					}
					var mm *MockManager
					var h integrations.Integrations
					if outside {
						core, _ := observer.New(zap.InfoLevel)
						h = httpint.New(zap.New(core))
						mm = NewMockManager(nil, nil, zap.NewNop())
						t.Cleanup(mm.Close)
						mm.SetExactMatching(true)
						mm.SetAppClock(func(time.Time) (time.Time, bool) { return replayNow, true })
						mm.ResetForReplaySession()
						mm.ArmSetFence()
						wireRecordedAllForTest(mm, mocks)
						mm.SetMocksWithWindow(nil, mocks, models.BaseTime, replayNow.Add(24*time.Hour))
						names := make([]string, 0, len(mocks))
						for _, m := range mocks {
							names = append(names, m.Name)
						}
						mm.ServeExactWorker(names)
					} else {
						mm, h, _ = runSingleOpenTestMM(t, mocks, replayNow, "")
					}
					for i := 0; i < nights; i++ {
						fixedDay := anchor.AddDate(0, 0, i).Format("2006-01-02")
						liveU := fmt.Sprintf("/stay?id=%s&day=%s", deterministicTestUUIDv4("nfix-live-"+sub, i+1), fixedDay)
						st, resp := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "hotel.local", liveU, "", "", nil)
						want := fmt.Sprintf(`{"fixedIdx":%d}`, i)
						if st != http.StatusOK || resp != want {
							t.Fatalf("%s call %d (fixed day %s): want 200 %s, got status=%d body=%q", sub, i, fixedDay, want, st, resp)
						}
					}
				})
			}
		})
	})

	t.Run("pool_without_exact_view_no_moving_tail_drift", func(t *testing.T) {
		const n = 100
		mocks := make([]*models.Mock, 0, n)
		for i := 0; i < n; i++ {
			body := fmt.Sprintf(`{"id":%q,"label":"ITEM-%04d"}`, deterministicTestUUIDv4("noev", i+1), i+1)
			mocks = append(mocks, makeDynHTTPMock(fmt.Sprintf("noev-%d", i+1), http.MethodPost, "api.local", "/events", "application/json", body, fmt.Sprintf(`{"ev":%d}`, i+1), recAt.Add(time.Duration(i)*time.Millisecond)))
		}
		mm, h, _ := runSingleOpenTestMM(t, mocks, recAt.Add(10*time.Second), "")
		wrap := &noExactViewMemDb{MockMemDb: mm, mm: mm}

		// Call 1 consumes an unclear leader (advancing tail cursor by 1).
		call1 := fmt.Sprintf(`{"id":%q,"label":"UNKNOWN-ONE"}`, deterministicTestUUIDv4("noev-live", 1))
		_, _ = sendRawHTTPWithHeaders(t, h, wrap, http.MethodPost, "api.local", "/events", "application/json", call1, nil)

		// Call 2 carries a new UUID + the static label of recording 90; must hit 90 (not 91).
		call2 := fmt.Sprintf(`{"id":%q,"label":"ITEM-0090"}`, deterministicTestUUIDv4("noev-live", 90))
		st2, resp2 := sendRawHTTPWithHeaders(t, h, wrap, http.MethodPost, "api.local", "/events", "application/json", call2, nil)
		if st2 != http.StatusOK || resp2 != `{"ev":90}` {
			t.Fatalf("expected 200 recording 90 without moving-tail drift, got status=%d body=%q", st2, resp2)
		}
	})

	t.Run("two_unclear_leaves_2000_calls_step_capped", func(t *testing.T) {
		prevVerify := integrations.ExactViewVerify.Swap(false)
		t.Cleanup(func() { integrations.ExactViewVerify.Store(prevVerify) })
		const n = 2000
		mocks := make([]*models.Mock, 0, n)
		for i := 0; i < n; i++ {
			body := fmt.Sprintf(`{"label":"rec-label-%04d","note":"rec-note-%04d","tag":"T"}`, i+1, i+1)
			m := makeDynHTTPMock(fmt.Sprintf("u2-%d", i+1), http.MethodPost, "api.local", "/ping", "application/json", body, fmt.Sprintf(`{"p":%d}`, i+1), recAt.Add(time.Duration(i)*time.Millisecond))
			m.TestModeInfo.IsFiltered = true
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.DeriveLifetime()
			mocks = append(mocks, m)
		}
		mm, h, _ := runSingleOpenTestMM(t, mocks, recAt.Add(10*time.Second), "")
		before := httpint.StrictDynamicJudgedCount()
		start := time.Now()
		for i := 0; i < n; i++ {
			liveBody := fmt.Sprintf(`{"label":"live-label-%04d","note":"live-note-%04d","tag":"T"}`, i+1, i+1)
			st, resp := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/ping", "application/json", liveBody, nil)
			if st != http.StatusOK {
				t.Fatalf("call %d failed: status=%d body=%q", i, st, resp)
			}
		}
		elapsed := time.Since(start)
		judged := httpint.StrictDynamicJudgedCount() - before
		if judged > int64(n)+100 {
			t.Fatalf("step limit violated: %d judged for %d calls (want <= %d)", judged, n, n+100)
		}
		t.Logf("2000 calls with 2 unclear leaves: judged=%d elapsed=%s", judged, elapsed)
	})

	t.Run("second_round_exact_reads_inside_test", func(t *testing.T) {
		// Exact whole-request second-round reads inside a test:
		// (a) Moving-night GETs repeated with the exact same live request return
		//     each request's round-1 answer after all recordings are consumed.
		// (b) Two users (Alice & Bob) with distinct Bearer tokens never collide.
		// (c) Accounts A, B, then A again return A's answer (never B's); an
		//     unrecorded Account C is refused (502).
		t.Run("moving_nights_same_request_round2", func(t *testing.T) {
			const nights = 7
			baseRec := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
			mocks := make([]*models.Mock, 0, nights)
			for i := 0; i < nights; i++ {
				day := baseRec.AddDate(0, 0, i).Format("2006-01-02")
				u := fmt.Sprintf("/stay?id=%s&day=%s", deterministicTestUUIDv4("r2-rec", i+1), day)
				mocks = append(mocks, makeDynHTTPMock(fmt.Sprintf("r2-%d", i+1), http.MethodGet, "hotel.local", u, "", "", fmt.Sprintf(`{"night":%d}`, i), baseRec.Add(time.Duration(i)*time.Millisecond)))
			}
			replayClock := baseRec.AddDate(0, 0, 1)
			mm, h, _ := runSingleOpenTestMM(t, mocks, replayClock, "")
			for round := 0; round < 2; round++ {
				for i := 0; i < nights; i++ {
					liveDay := replayClock.AddDate(0, 0, i).Format("2006-01-02")
					liveU := fmt.Sprintf("/stay?id=%s&day=%s", deterministicTestUUIDv4("r2-live-same", i+1), liveDay)
					st, resp := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "hotel.local", liveU, "", "", nil)
					want := fmt.Sprintf(`{"night":%d}`, i)
					if st != http.StatusOK || resp != want {
						t.Fatalf("round %d night %d (day %s): want 200 %s, got status=%d body=%q", round+1, i, liveDay, want, st, resp)
					}
				}
			}
		})

		t.Run("two_users_alice_bob_never_collide", func(t *testing.T) {
			baseRec := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
			aliceTok := makeJWTTokenForSub("alice")
			bobTok := makeJWTTokenForSub("bob")
			mAlice := makeDynHTTPMockWithHeaders("u-alice", http.MethodGet, "api.local", "/me/usage?date=2026-12-24", "", "", `{"user":"alice"}`, baseRec, map[string]string{"Authorization": aliceTok})
			mBob := makeDynHTTPMockWithHeaders("u-bob", http.MethodGet, "api.local", "/me/usage?date=2026-12-24", "", "", `{"user":"bob"}`, baseRec.Add(time.Millisecond), map[string]string{"Authorization": bobTok})
			mm, h, _ := runSingleOpenTestMM(t, []*models.Mock{mAlice, mBob}, baseRec.AddDate(0, 0, 1), "")

			st1, r1 := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/me/usage?date=2026-12-25", "", "", map[string]string{"Authorization": aliceTok})
			if st1 != http.StatusOK || r1 != `{"user":"alice"}` {
				t.Fatalf("alice call 1: got %d %q", st1, r1)
			}
			st2, r2 := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/me/usage?date=2026-12-25", "", "", map[string]string{"Authorization": bobTok})
			if st2 != http.StatusOK || r2 != `{"user":"bob"}` {
				t.Fatalf("bob call 1: got %d %q", st2, r2)
			}
			st3, r3 := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "api.local", "/me/usage?date=2026-12-25", "", "", map[string]string{"Authorization": aliceTok})
			if st3 != http.StatusOK || r3 != `{"user":"alice"}` {
				t.Fatalf("alice repeat: must get alice (not bob), got %d %q", st3, r3)
			}
		})

		t.Run("accounts_A_B_A_and_unrecorded_C_refused", func(t *testing.T) {
			baseRec := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
			accA := deterministicTestUUIDv4("acc-walk", 1)
			accB := deterministicTestUUIDv4("acc-walk", 2)
			accC := deterministicTestUUIDv4("acc-walk", 3)
			mList := makeDynHTTPMock("acc-list", http.MethodGet, "ads.local", "/accounts", "", "",
				fmt.Sprintf(`{"accounts":[%q,%q,%q]}`, accA, accB, accC), baseRec.Add(-5*time.Second))
			mA := makeDynHTTPMock("acc-a", http.MethodGet, "ads.local", "/accounts/"+accA+"/balance?asOf=2026-12-24", "", "", `{"bal":"A"}`, baseRec)
			mB := makeDynHTTPMock("acc-b", http.MethodGet, "ads.local", "/accounts/"+accB+"/balance?asOf=2026-12-24", "", "", `{"bal":"B"}`, baseRec.Add(time.Millisecond))
			h := httpint.New(zap.NewNop())
			mm := stageFilledDynamicMM(t, "tc-acc-aba", []*models.Mock{mList, mA, mB}, baseRec.Add(-5*time.Second))
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return baseRec.Add(5 * time.Second), true })

			if st, _ := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "ads.local", "/accounts", "", "", nil); st != http.StatusOK {
				t.Fatalf("list accounts: got %d", st)
			}
			if st, r := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "ads.local", "/accounts/"+accA+"/balance?asOf=2026-12-24", "", "", nil); st != http.StatusOK || r != `{"bal":"A"}` {
				t.Fatalf("A call 1: got %d %q", st, r)
			}
			if st, r := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "ads.local", "/accounts/"+accB+"/balance?asOf=2026-12-24", "", "", nil); st != http.StatusOK || r != `{"bal":"B"}` {
				t.Fatalf("B call 1: got %d %q", st, r)
			}
			if st, r := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "ads.local", "/accounts/"+accA+"/balance?asOf=2026-12-24", "", "", nil); st != http.StatusOK || r != `{"bal":"A"}` {
				t.Fatalf("A repeat: must get A (not B), got %d %q", st, r)
			}
			if st, r := sendRawHTTPWithHeaders(t, h, mm, http.MethodGet, "ads.local", "/accounts/"+accC+"/balance?asOf=2026-12-24", "", "", nil); st == http.StatusOK {
				t.Fatalf("unrecorded known account C must be refused, got 200 %q", r)
			}

			// 16-digit ad account IDs A, B, A must return A (never B).
			adA, adB := "1000000000000001", "2000000000000002"
			mAdA := makeDynHTTPMock("ad-a", http.MethodGet, "ads.local", "/insights/"+adA+"?date=2026-12-24", "", "", `{"ad":"A"}`, baseRec)
			mAdB := makeDynHTTPMock("ad-b", http.MethodGet, "ads.local", "/insights/"+adB+"?date=2026-12-24", "", "", `{"ad":"B"}`, baseRec.Add(time.Millisecond))
			mmAd, hAd, _ := runSingleOpenTestMM(t, []*models.Mock{mAdA, mAdB}, baseRec.AddDate(0, 0, 1), "")
			if st, r := sendRawHTTPWithHeaders(t, hAd, mmAd, http.MethodGet, "ads.local", "/insights/"+adA+"?date=2026-12-25", "", "", nil); st != http.StatusOK || r != `{"ad":"A"}` {
				t.Fatalf("ad A call 1: got %d %q", st, r)
			}
			if st, r := sendRawHTTPWithHeaders(t, hAd, mmAd, http.MethodGet, "ads.local", "/insights/"+adB+"?date=2026-12-25", "", "", nil); st != http.StatusOK || r != `{"ad":"B"}` {
				t.Fatalf("ad B call 1: got %d %q", st, r)
			}
			if st, r := sendRawHTTPWithHeaders(t, hAd, mmAd, http.MethodGet, "ads.local", "/insights/"+adA+"?date=2026-12-25", "", "", nil); st != http.StatusOK || r != `{"ad":"A"}` {
				t.Fatalf("ad A repeat: must get A (not B), got %d %q", st, r)
			}
		})
	})

	t.Run("background_clock_distance_outside_to_inside_gate", func(t *testing.T) {
		// An outside-of-test (worker/session) recording answers inside an open
		// test only at the same clock distance (shared outside-to-inside clock
		// door): a -1h recorded gte called inside a test at -5m is refused,
		// while the matching -1h distance is served.
		baseRec := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		replayNow := baseRec.AddDate(0, 0, 1).Add(2 * time.Hour)
		bg := makeDynHTTPMock("os-bg", http.MethodPost, "search.local", "/logs/_search", "application/json",
			`{"query":{"range":{"@timestamp":{"gte":"2026-12-24T09:00:00Z"}}}}`, `{"hits":7}`, baseRec)
		bg.TestModeInfo.Lifetime = models.LifetimeSession
		bg.TestModeInfo.Consume = models.ConsumeReuse
		core, _ := observer.New(zap.InfoLevel)
		h := httpint.New(zap.New(core))
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return replayNow, true })
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		wireRecordedAllForTest(mm, []*models.Mock{bg})
		mm.SetMocksWithWindow(nil, []*models.Mock{bg}, models.BaseTime, replayNow.Add(24*time.Hour))
		mm.ServeExactWorker([]string{bg.Name})
		mm.ServeExactTest("tc-os-bg", nil)

		mismatchBody := `{"query":{"range":{"@timestamp":{"gte":"2026-12-25T11:55:00Z"}}}}`
		if st, resp := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "search.local", "/logs/_search", "application/json", mismatchBody, nil); st != http.StatusBadGateway {
			t.Fatalf("outside-to-inside clock-distance mismatch (-5m vs -1h) must be refused: got %d %q", st, resp)
		}
		sameDistBody := `{"query":{"range":{"@timestamp":{"gte":"2026-12-25T11:00:00Z"}}}}`
		if st, resp := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "search.local", "/logs/_search", "application/json", sameDistBody, nil); st != http.StatusOK || resp != `{"hits":7}` {
			t.Fatalf("outside-to-inside matching clock distance (-1h) must be served: got %d %q", st, resp)
		}
	})

	t.Run("large_csv_over_64kb_single_changed_word_unclear_not_refused", func(t *testing.T) {
		// A >64 KB multi-line text where one cut line changes a single short
		// word ("active" -> "paused") must be treated as Unclear and served
		// with a notice (consistent with <= 64 KB plain text), never refused
		// by cut-line splitting.
		var recB, liveB strings.Builder
		for i := 0; i < 2000; i++ {
			if i == 1500 {
				recB.WriteString("active\n")
				liveB.WriteString("paused\n")
			} else {
				line := fmt.Sprintf("row-%04d,alpha,beta,gamma,delta,epsilon,zeta,eta\n", i)
				recB.WriteString(line)
				liveB.WriteString(line)
			}
		}
		m := makeDynHTTPMock("csv-1", http.MethodPut, "s3.local", "/bucket/report.csv", "text/csv", recB.String(), `{"etag":"ok"}`, recAt)
		mm, h, logs := runSingleOpenTestMM(t, []*models.Mock{m}, recAt.Add(5*time.Second), "")
		st, resp := sendRawHTTPWithHeaders(t, h, mm, http.MethodPut, "s3.local", "/bucket/report.csv", "text/csv", liveB.String(), nil)
		if st != http.StatusOK || resp != `{"etag":"ok"}` {
			t.Fatalf("large CSV with 1 changed word must be served as Unclear: got %d %q", st, resp)
		}
		foundNotice := false
		for _, e := range logs.All() {
			if strings.Contains(e.Message, "unclear dynamic request value") {
				foundNotice = true
				break
			}
		}
		if !foundNotice {
			t.Fatalf("expected unclear dynamic request value notice for large CSV, got logs=%v", logs.All())
		}
	})

	t.Run("concurrent_10_at_a_time_100_requests", func(t *testing.T) {
		const n = 100
		mocks := make([]*models.Mock, 0, n)
		for i := 0; i < n; i++ {
			day := fmt.Sprintf("2026-05-%02d", (i%28)+1)
			body := fmt.Sprintf(`{"id":%q,"day":%q,"seq":"S%04d"}`, deterministicTestUUIDv4("conc", i+1), day, i+1)
			mocks = append(mocks, makeDynHTTPMock(fmt.Sprintf("conc-%d", i+1), http.MethodPost, "api.local", "/conc", "application/json", body, fmt.Sprintf(`{"c":%d}`, i+1), recAt.Add(time.Duration(i)*time.Millisecond)))
		}
		mm, h, _ := runSingleOpenTestMM(t, mocks, recAt.Add(10*time.Second), "")
		sem := make(chan struct{}, 10)
		var wg sync.WaitGroup
		errCh := make(chan error, n)
		for i := n - 1; i >= 0; i-- {
			i := i
			wg.Add(1)
			sem <- struct{}{}
			go func() {
				defer wg.Done()
				defer func() { <-sem }()
				day := fmt.Sprintf("2026-05-%02d", (i%28)+1)
				liveBody := fmt.Sprintf(`{"id":%q,"day":%q,"seq":"S%04d"}`, deterministicTestUUIDv4("conc-live", i+1), day, i+1)
				st, resp := sendRawHTTPWithHeaders(t, h, mm, http.MethodPost, "api.local", "/conc", "application/json", liveBody, nil)
				want := fmt.Sprintf(`{"c":%d}`, i+1)
				if st != http.StatusOK || resp != want {
					errCh <- fmt.Errorf("call %d: want 200 %s, got status=%d body=%q", i+1, want, st, resp)
				}
			}()
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}
	})
}
