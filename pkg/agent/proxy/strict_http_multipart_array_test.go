package proxy

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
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

func sendRawHTTPWithBody(t *testing.T, h integrations.Integrations, mm integrations.MockMemDb, raw []byte) (int, string) {
	t.Helper()
	status, body, _ := sendRawHTTPWithReport(t, h, mm, raw)
	return status, body
}

func sendRawHTTPWithReport(t *testing.T, h integrations.Integrations, mm integrations.MockMemDb, raw []byte) (int, string, *models.MockMismatchReport) {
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
		done <- h.MockOutgoing(ctx, agent, &models.ConditionalDstCfg{}, mm, models.OutgoingOptions{})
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

func makeRawHTTPRequest(method, host, path, contentType, body string) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "%s %s HTTP/1.1\r\nHost: %s\r\nUser-Agent: Go-http-client/1.1\r\n", method, path, host)
	if contentType != "" {
		fmt.Fprintf(&b, "Content-Type: %s\r\n", contentType)
	}
	if body != "" {
		fmt.Fprintf(&b, "Content-Length: %d\r\n", len(body))
	}
	b.WriteString("\r\n")
	b.WriteString(body)
	return b.Bytes()
}

func makeExactHTTPMock(name, method, host, path, contentType, reqBody, respBody string, at time.Time) *models.Mock {
	hdr := map[string]string{
		"Host":       host,
		"User-Agent": "Go-http-client/1.1",
	}
	if contentType != "" {
		hdr["Content-Type"] = contentType
	}
	if reqBody != "" {
		hdr["Content-Length"] = strconv.Itoa(len(reqBody))
	}
	respHdr := map[string]string{
		"Content-Type":   "application/json",
		"Content-Length": strconv.Itoa(len(respBody)),
	}
	m := &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": models.HTTPClient},
			HTTPReq: &models.HTTPReq{
				Method: models.Method(method), ProtoMajor: 1, ProtoMinor: 1,
				URL: "http://" + host + path, Header: hdr, Body: reqBody,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200, Header: respHdr, Body: respBody,
			},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
		},
	}
	m.TestModeInfo.Lifetime, m.TestModeInfo.LifetimeDerived = models.LifetimePerTest, true
	return m
}

func stageExactTestMM(t *testing.T, testName string, mocks []*models.Mock, at time.Time) *MockManager {
	t.Helper()
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	start, end := at.Add(-time.Second), at.Add(time.Hour)
	mm.SetMocksWithWindow(mocks, nil, start, end)
	mm.SeedRecordedWindows([]models.TestWindow{{TestCase: testName, Start: start, End: end}})
	mm.ServeExactPool(models.PoolKeyNone, nil)
	mm.ServeExactTest(testName, mm.StagedMocks())
	return mm
}

func TestStrictHTTP_RealMockManager_MultipartAllSubtypes(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	t.Run("multipart_mixed_google_batch_application_http", func(t *testing.T) {
		mkBatch := func(boundary, cid1, cid2, innerAuth, innerPath2, summary string) (string, string) {
			ct := "multipart/mixed; boundary=" + boundary
			body := "--" + boundary + "\r\n" +
				"Content-Type: application/http\r\n" +
				"Content-ID: <" + cid1 + ">\r\n\r\n" +
				"POST /calendar/v3/calendars/primary/events HTTP/1.1\r\n" +
				"Authorization: Bearer " + innerAuth + "\r\n" +
				"Content-Type: application/json\r\n\r\n" +
				`{"summary":"` + summary + `","attendees":2}` + "\r\n" +
				"--" + boundary + "\r\n" +
				"Content-Type: application/http\r\n" +
				"Content-ID: <" + cid2 + ">\r\n\r\n" +
				"GET " + innerPath2 + "\r\n" +
				"X-Request-Id: " + cid2 + "\r\n\r\n" +
				"--" + boundary + "--\r\n"
			return ct, body
		}
		recCT, recBody := mkBatch("batch_rec_001", "item-rec-1", "item-rec-2", "rec-tok-1", "/storage/v1/b/b1/o/alpha", "Standup")
		m1 := makeExactHTTPMock("gbatch-1", http.MethodPost, "www.googleapis.com", "/batch/calendar/v3", recCT, recBody, `{"ok":1}`, t0)
		m2 := makeExactHTTPMock("gbatch-2", http.MethodPost, "www.googleapis.com", "/batch/calendar/v3", recCT, recBody, `{"ok":2}`, t0.Add(time.Second))
		mm := stageExactTestMM(t, "t-batch", []*models.Mock{m1, m2}, t0)
		h := httpint.New(zap.NewNop())

		// Rotated boundary, rotated Content-IDs, rotated inner Authorization/X-Request-Id -> SERVED.
		liveCT, liveBody := mkBatch("batch_live_999", "item-live-a", "item-live-b", "live-tok-9", "/storage/v1/b/b1/o/alpha", "Standup")
		status, body := sendRawHTTPWithBody(t, h, mm, makeRawHTTPRequest(http.MethodPost, "www.googleapis.com", "/batch/calendar/v3", liveCT, liveBody))
		if status != http.StatusOK || body != `{"ok":1}` {
			t.Fatalf("multipart/mixed batch with rotated boundary/Content-ID failed: status=%d body=%q", status, body)
		}

		// Changed inner request path in part[1] -> REFUSED naming body.part[1].path.
		badCT, badBody := mkBatch("batch_live_888", "item-live-c", "item-live-d", "live-tok-9", "/storage/v1/b/b1/o/other", "Standup")
		var rep *models.MockMismatchReport
		status, _, rep = sendRawHTTPWithReport(t, h, mm, makeRawHTTPRequest(http.MethodPost, "www.googleapis.com", "/batch/calendar/v3", badCT, badBody))
		if status == http.StatusOK {
			t.Fatalf("multipart/mixed batch with changed inner path must be refused, got 200")
		}
		if rep == nil {
			t.Fatalf("expected mismatch report naming changed inner part")
		}
		foundPartPath := false
		for _, d := range rep.Differs {
			if strings.Contains(d, "body.part[1].path") {
				foundPartPath = true
				break
			}
		}
		if !foundPartPath {
			t.Fatalf("expected mismatch report differs to name body.part[1].path, got %v", rep.Differs)
		}
	})

	t.Run("multipart_related_soap_mtom_random_content_id_and_cid_ref", func(t *testing.T) {
		mkMTOM := func(boundary, rootCID, attachCID, payload string) (string, string) {
			ct := `multipart/related; type="application/xop+xml"; start="<` + rootCID + `>"; boundary="` + boundary + `"`
			body := "--" + boundary + "\r\n" +
				"Content-Type: application/xop+xml; charset=UTF-8\r\n" +
				"Content-ID: <" + rootCID + ">\r\n\r\n" +
				`<soap:Envelope><soap:Body><Upload><xop:Include href="cid:` + attachCID + `"/></Upload></soap:Body></soap:Envelope>` + "\r\n" +
				"--" + boundary + "\r\n" +
				"Content-Type: application/octet-stream\r\n" +
				"Content-ID: <" + attachCID + ">\r\n\r\n" +
				payload + "\r\n" +
				"--" + boundary + "--\r\n"
			return ct, body
		}
		recCT, recBody := mkMTOM("uuid-b-rec-1", "root-rec@cxf.apache.org", "att-1111@cxf.apache.org", "BINARY-PDF-BYTES")
		m := makeExactHTTPMock("mtom-1", http.MethodPost, "soap.local", "/ws/upload", recCT, recBody, `{"uploaded":true}`, t0)
		mm := stageExactTestMM(t, "t-mtom", []*models.Mock{m}, t0)
		h := httpint.New(zap.NewNop())

		// Changed attachment bytes must be refused first (does not consume m).
		badCT, badBody := mkMTOM("uuid-b-live-bad", "root-bad@cxf.apache.org", "att-bad@cxf.apache.org", "DIFFERENT-BYTES")
		if status, _ := sendRawHTTPWithBody(t, h, mm, makeRawHTTPRequest(http.MethodPost, "soap.local", "/ws/upload", badCT, badBody)); status == http.StatusOK {
			t.Fatalf("MTOM upload with changed attachment bytes must be refused, got 200")
		}

		// Rotated boundary + rotated Content-IDs + matching cid: reference -> SERVED.
		liveCT, liveBody := mkMTOM("uuid-b-live-9", "root-live@cxf.apache.org", "att-9999@cxf.apache.org", "BINARY-PDF-BYTES")
		status, body := sendRawHTTPWithBody(t, h, mm, makeRawHTTPRequest(http.MethodPost, "soap.local", "/ws/upload", liveCT, liveBody))
		if status != http.StatusOK || body != `{"uploaded":true}` {
			t.Fatalf("MTOM upload with rotated boundary and Content-ID failed: status=%d body=%q", status, body)
		}
	})

	t.Run("multipart_mixed_nested_odata_changeset", func(t *testing.T) {
		mkOData := func(outerB, innerB, jsonBody string) (string, string) {
			inner := "--" + innerB + "\r\n" +
				"Content-Type: application/http\r\n\r\n" +
				"POST /odata/Orders HTTP/1.1\r\n" +
				"Content-Type: application/json\r\n\r\n" +
				jsonBody + "\r\n" +
				"--" + innerB + "--\r\n"
			ct := "multipart/mixed; boundary=" + outerB
			body := "--" + outerB + "\r\n" +
				"Content-Type: multipart/mixed; boundary=" + innerB + "\r\n\r\n" +
				inner + "\r\n" +
				"--" + outerB + "--\r\n"
			return ct, body
		}
		recCT, recBody := mkOData("batch_rec", "changeset_rec", `{"item":"book","qty":2}`)
		m := makeExactHTTPMock("odata-1", http.MethodPost, "erp.local", "/odata/$batch", recCT, recBody, `{"odata":true}`, t0)
		mm := stageExactTestMM(t, "t-odata", []*models.Mock{m}, t0)
		h := httpint.New(zap.NewNop())

		// Changed inner qty -> REFUSED.
		badCT, badBody := mkOData("batch_live_1", "changeset_live_1", `{"qty":9,"item":"book"}`)
		if status, _ := sendRawHTTPWithBody(t, h, mm, makeRawHTTPRequest(http.MethodPost, "erp.local", "/odata/$batch", badCT, badBody)); status == http.StatusOK {
			t.Fatalf("OData $batch with changed qty must be refused, got 200")
		}

		// Rotated outer & inner boundaries + reordered JSON keys -> SERVED.
		liveCT, liveBody := mkOData("batch_live_2", "changeset_live_2", `{"qty":2,"item":"book"}`)
		status, body := sendRawHTTPWithBody(t, h, mm, makeRawHTTPRequest(http.MethodPost, "erp.local", "/odata/$batch", liveCT, liveBody))
		if status != http.StatusOK || body != `{"odata":true}` {
			t.Fatalf("OData $batch with rotated nested boundaries failed: status=%d body=%q", status, body)
		}
	})

	t.Run("multipart_alternative_and_form_data_renamed_refusal", func(t *testing.T) {
		altRecCT := "multipart/alternative; boundary=alt_rec"
		altRecBody := "--alt_rec\r\nContent-Type: text/plain\r\n\r\nHello\r\n--alt_rec\r\nContent-Type: text/html\r\n\r\n<b>Hello</b>\r\n--alt_rec--\r\n"
		mAlt := makeExactHTTPMock("alt-1", http.MethodPost, "mail.local", "/send", altRecCT, altRecBody, `{"sent":true}`, t0)
		mmAlt := stageExactTestMM(t, "t-alt", []*models.Mock{mAlt}, t0)
		h := httpint.New(zap.NewNop())

		altLiveCT := "multipart/alternative; boundary=alt_live"
		altLiveBody := "--alt_live\r\nContent-Type: text/plain\r\n\r\nHello\r\n--alt_live\r\nContent-Type: text/html\r\n\r\n<b>Hello</b>\r\n--alt_live--\r\n"
		if status, _ := sendRawHTTPWithBody(t, h, mmAlt, makeRawHTTPRequest(http.MethodPost, "mail.local", "/send", altLiveCT, altLiveBody)); status != http.StatusOK {
			t.Fatalf("multipart/alternative with rotated boundary must be served, got %d", status)
		}

		// multipart/form-data renamed field must stay refused.
		fdRecCT := "multipart/form-data; boundary=fd_rec"
		fdRecBody := "--fd_rec\r\nContent-Disposition: form-data; name=\"fieldA\"\r\n\r\nval\r\n--fd_rec--\r\n"
		mFD := makeExactHTTPMock("fd-1", http.MethodPost, "form.local", "/submit", fdRecCT, fdRecBody, `{"ok":true}`, t0)
		mmFD := stageExactTestMM(t, "t-fd", []*models.Mock{mFD}, t0)
		fdBadCT := "multipart/form-data; boundary=fd_live"
		fdBadBody := "--fd_live\r\nContent-Disposition: form-data; name=\"fieldB\"\r\n\r\nval\r\n--fd_live--\r\n"
		if status, _ := sendRawHTTPWithBody(t, h, mmFD, makeRawHTTPRequest(http.MethodPost, "form.local", "/submit", fdBadCT, fdBadBody)); status == http.StatusOK {
			t.Fatalf("multipart/form-data with renamed field must stay refused, got 200")
		}
	})
}

func TestStrictHTTP_RealMockManager_JSONArrayOrderUniqueFit(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	t.Run("unique_unused_fit_served_with_one_notice_per_set", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		logger := zap.New(core)

		m1 := makeExactHTTPMock("arr-1", http.MethodPost, "api.local", "/v1/batch", "application/json", `{"ids":[1,2,3],"tag":"alpha"}`, `{"batch":"one"}`, t0)
		m2 := makeExactHTTPMock("arr-2", http.MethodPost, "api.local", "/v1/batch", "application/json", `{"ids":[10,20],"tag":"beta"}`, `{"batch":"two"}`, t0.Add(time.Second))
		mm := stageExactTestMM(t, "t-arr-unique", []*models.Mock{m1, m2}, t0)
		h := httpint.New(logger)

		// Changed element [1,2,99] -> REFUSED.
		if status, _ := sendRawHTTPWithBody(t, h, mm, makeRawHTTPRequest(http.MethodPost, "api.local", "/v1/batch", "application/json", `{"ids":[2,1,99],"tag":"alpha"}`)); status == http.StatusOK {
			t.Fatalf("changed array element must be refused, got 200")
		}
		// Extra element [1,2,3,4] -> REFUSED.
		if status, _ := sendRawHTTPWithBody(t, h, mm, makeRawHTTPRequest(http.MethodPost, "api.local", "/v1/batch", "application/json", `{"ids":[2,1,3,4],"tag":"alpha"}`)); status == http.StatusOK {
			t.Fatalf("extra array element must be refused, got 200")
		}

		// Reordered [2,1,3] matches ONLY m1 -> SERVED with 1 Info notice naming body.ids.
		status, body := sendRawHTTPWithBody(t, h, mm, makeRawHTTPRequest(http.MethodPost, "api.local", "/v1/batch", "application/json", `{"ids":[2,1,3],"tag":"alpha"}`))
		if status != http.StatusOK || body != `{"batch":"one"}` {
			t.Fatalf("unique reordered JSON array must be served: status=%d body=%q", status, body)
		}
		// Second reordered call in same set [20,10] matches ONLY m2 -> SERVED, NO second notice.
		status, body = sendRawHTTPWithBody(t, h, mm, makeRawHTTPRequest(http.MethodPost, "api.local", "/v1/batch", "application/json", `{"ids":[20,10],"tag":"beta"}`))
		if status != http.StatusOK || body != `{"batch":"two"}` {
			t.Fatalf("second unique reordered JSON array must be served: status=%d body=%q", status, body)
		}

		entries := logs.FilterMessage("http: served recording with JSON array in another order").All()
		if len(entries) != 1 {
			t.Fatalf("expected exactly 1 array-order Info notice per set, got %d", len(entries))
		}
		if got := entries[0].ContextMap()["field"]; got != "body.ids" {
			t.Fatalf("expected notice field body.ids, got %v", got)
		}
	})

	t.Run("reordered_array_together_with_excused_new_value_in_same_call", func(t *testing.T) {
		m := makeExactHTTPMock("arr-noise", http.MethodPost, "api.local", "/v1/sync", "application/json", `{"ids":[1,2,3],"request_id":"req-old-1","kind":"sync"}`, `{"synced":true}`, t0)
		m.Spec.ReqBodyNoise = map[string][]string{"body.request_id": {}}
		mm := stageExactTestMM(t, "t-arr-noise", []*models.Mock{m}, t0)
		h := httpint.New(zap.NewNop())

		// Reordered array + changed learned-noise request_id, but wrong kind -> REFUSED.
		if s, _ := sendRawHTTPWithBody(t, h, mm, makeRawHTTPRequest(http.MethodPost, "api.local", "/v1/sync", "application/json", `{"ids":[3,1,2],"request_id":"req-new-2","kind":"other"}`)); s == http.StatusOK {
			t.Fatalf("reordered array with wrong non-noise field must be refused, got 200")
		}
		// Reordered array TOGETHER with new noise-excused request_id -> SERVED.
		if s, b := sendRawHTTPWithBody(t, h, mm, makeRawHTTPRequest(http.MethodPost, "api.local", "/v1/sync", "application/json", `{"ids":[3,1,2],"request_id":"req-new-2","kind":"sync"}`)); s != http.StatusOK || b != `{"synced":true}` {
			t.Fatalf("reordered array together with excused new value must be served: status=%d body=%q", s, b)
		}
	})

	t.Run("two_different_orders_served_in_recorded_order_one_notice", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		logger := zap.New(core)

		m1 := makeExactHTTPMock("list-ord-1", http.MethodPost, "api.local", "/v1/rank", "application/json", `{"ids":[1,2,3]}`, `{"winner":"first"}`, t0)
		m2 := makeExactHTTPMock("list-ord-2", http.MethodPost, "api.local", "/v1/rank", "application/json", `{"ids":[3,2,1]}`, `{"winner":"second"}`, t0.Add(time.Second))
		mm := stageExactTestMM(t, "t-arr-list-rule", []*models.Mock{m1, m2}, t0)
		h := httpint.New(logger)

		// Counter-test: one element changed ([2,1,4]) -> REFUSED 502.
		if s, _ := sendRawHTTPWithBody(t, h, mm, makeRawHTTPRequest(http.MethodPost, "api.local", "/v1/rank", "application/json", `{"ids":[2,1,4]}`)); s == http.StatusOK {
			t.Fatalf("changed element [2,1,4] must be refused, got 200")
		}

		// List rule: two unused recordings in different orders ([1,2,3], [3,2,1])
		// with different answers; live sends a third order [2,1,3] twice ->
		// served in recorded order (first, then second) with one notice per set.
		s1, b1 := sendRawHTTPWithBody(t, h, mm, makeRawHTTPRequest(http.MethodPost, "api.local", "/v1/rank", "application/json", `{"ids":[2,1,3]}`))
		if s1 != http.StatusOK || b1 != `{"winner":"first"}` {
			t.Fatalf("first list-order call failed: status=%d body=%q", s1, b1)
		}
		s2, b2 := sendRawHTTPWithBody(t, h, mm, makeRawHTTPRequest(http.MethodPost, "api.local", "/v1/rank", "application/json", `{"ids":[2,1,3]}`))
		if s2 != http.StatusOK || b2 != `{"winner":"second"}` {
			t.Fatalf("second list-order call failed: status=%d body=%q", s2, b2)
		}
		entries := logs.FilterMessage("http: served recording with JSON array in another order").All()
		if len(entries) != 1 {
			t.Fatalf("expected exactly 1 array-order Info notice per set, got %d", len(entries))
		}
	})

	t.Run("two_identical_unused_recordings_served_in_recorded_order", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		logger := zap.New(core)

		m1 := makeExactHTTPMock("rep-1", http.MethodPost, "api.local", "/v1/items", "application/json", `[{"id":1,"name":"a"},{"id":2,"name":"b"}]`, `{"seq":1}`, t0)
		m2 := makeExactHTTPMock("rep-2", http.MethodPost, "api.local", "/v1/items", "application/json", `[{"id":1,"name":"a"},{"id":2,"name":"b"}]`, `{"seq":2}`, t0.Add(time.Second))
		mm := stageExactTestMM(t, "t-arr-same", []*models.Mock{m1, m2}, t0)
		h := httpint.New(logger)

		reordered := `[{"name":"b","id":2},{"name":"a","id":1}]`
		s1, b1 := sendRawHTTPWithBody(t, h, mm, makeRawHTTPRequest(http.MethodPost, "api.local", "/v1/items", "application/json", reordered))
		if s1 != http.StatusOK || b1 != `{"seq":1}` {
			t.Fatalf("first call on identical repeated recordings failed: status=%d body=%q", s1, b1)
		}
		s2, b2 := sendRawHTTPWithBody(t, h, mm, makeRawHTTPRequest(http.MethodPost, "api.local", "/v1/items", "application/json", reordered))
		if s2 != http.StatusOK || b2 != `{"seq":2}` {
			t.Fatalf("second call on identical repeated recordings failed: status=%d body=%q", s2, b2)
		}
		entries := logs.FilterMessage("http: served recording with JSON array in another order").All()
		if len(entries) != 1 {
			t.Fatalf("expected 1 notice per set across repeated identical recordings, got %d", len(entries))
		}
	})

	t.Run("repeated_identical_requests_with_different_trace_headers_and_nested_array_notice", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		logger := zap.New(core)

		// Two identical POSTs recorded with distinct volatile non-meaning
		// headers and an outer array of objects containing inner arrays: outer
		// reorder must serve both in recorded order and deterministically name
		// body.groups (never inner body.groups[].tags).
		recBody := `{"groups":[{"id":1,"tags":["a","b"]},{"id":2,"tags":["c","d"]}]}`
		m1 := makeExactHTTPMock("rep-trace-1", http.MethodPost, "api.local", "/v1/groups", "application/json", recBody, `{"seq":1}`, t0)
		m1.Spec.HTTPReq.Header["Traceparent"] = "00-11111111111111111111111111111111-1111111111111111-01"
		m1.Spec.HTTPReq.Header["X-Request-Id"] = "req-1"
		m2 := makeExactHTTPMock("rep-trace-2", http.MethodPost, "api.local", "/v1/groups", "application/json", recBody, `{"seq":2}`, t0.Add(time.Second))
		m2.Spec.HTTPReq.Header["Traceparent"] = "00-22222222222222222222222222222222-2222222222222222-01"
		m2.Spec.HTTPReq.Header["X-Request-Id"] = "req-2"
		mm := stageExactTestMM(t, "t-arr-nested-trace", []*models.Mock{m1, m2}, t0)
		h := httpint.New(logger)

		liveBody := `{"groups":[{"id":2,"tags":["c","d"]},{"id":1,"tags":["a","b"]}]}`
		raw := []byte(fmt.Sprintf("POST /v1/groups HTTP/1.1\r\nHost: api.local\r\nUser-Agent: Go-http-client/1.1\r\nContent-Type: application/json\r\nTraceparent: 00-99999999999999999999999999999999-9999999999999999-01\r\nX-Request-Id: req-live\r\nContent-Length: %d\r\n\r\n%s", len(liveBody), liveBody))
		s1, b1 := sendRawHTTPWithBody(t, h, mm, raw)
		s2, b2 := sendRawHTTPWithBody(t, h, mm, raw)
		if s1 != http.StatusOK || b1 != `{"seq":1}` || s2 != http.StatusOK || b2 != `{"seq":2}` {
			t.Fatalf("repeated trace-header array reorder got (%d,%q) then (%d,%q), want seq 1 then 2", s1, b1, s2, b2)
		}
		entries := logs.FilterMessage("http: served recording with JSON array in another order").All()
		if len(entries) != 1 || entries[0].ContextMap()["field"] != "body.groups" {
			t.Fatalf("expected 1 notice with field=body.groups, got %+v", entries)
		}
	})
}

func TestStrictHTTP_RealMockManager_SharedHeaderAndHostPortRule(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	t.Run("changed_non_meaning_header_and_host_port_served_with_name_only_notice_once_per_set", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		logger := zap.New(core)

		m1 := makeExactHTTPMock("h-1", http.MethodGet, "api.prod.internal:443", "/v1/items", "", "", `{"v":1}`, t0)
		m1.Spec.HTTPReq.Header["X-Custom-Tenant"] = "secret-rec-val-111"
		m2 := makeExactHTTPMock("h-2", http.MethodGet, "api.prod.internal:443", "/v1/items", "", "", `{"v":2}`, t0.Add(time.Second))
		m2.Spec.HTTPReq.Header["X-Custom-Tenant"] = "secret-rec-val-222"
		mm := stageExactTestMM(t, "t-hdr-rule", []*models.Mock{m1, m2}, t0)
		h := httpint.New(logger)

		raw1 := []byte("GET /v1/items HTTP/1.1\r\nHost: api.staging.local:8443\r\nUser-Agent: Go-http-client/1.1\r\nX-Custom-Tenant: secret-live-val-999\r\n\r\n")
		s1, b1 := sendRawHTTPWithBody(t, h, mm, raw1)
		if s1 != http.StatusOK || b1 != `{"v":1}` {
			t.Fatalf("changed host/port + non-meaning header must be served: status=%d body=%q", s1, b1)
		}
		raw2 := []byte("GET /v1/items HTTP/1.1\r\nHost: api.staging.local:8443\r\nUser-Agent: Go-http-client/1.1\r\nX-Custom-Tenant: secret-live-val-888\r\n\r\n")
		s2, b2 := sendRawHTTPWithBody(t, h, mm, raw2)
		if s2 != http.StatusOK || b2 != `{"v":2}` {
			t.Fatalf("second call with changed host/port + non-meaning header must be served: status=%d body=%q", s2, b2)
		}

		entries := logs.FilterMessage("http: served recording with changed header value").All()
		seen := make(map[string]int)
		for _, e := range entries {
			hdr, _ := e.ContextMap()["header"].(string)
			seen[hdr]++
			// Never log header values.
			for _, v := range e.ContextMap() {
				sv := fmt.Sprint(v)
				if strings.Contains(sv, "secret-") || strings.Contains(sv, "staging.local") {
					t.Fatalf("changed-header notice leaked value: %+v", e.ContextMap())
				}
			}
		}
		if seen["host"] != 1 || seen["x-custom-tenant"] != 1 {
			t.Fatalf("expected host and x-custom-tenant reported once each per set, got %+v", seen)
		}
	})

	t.Run("seven_request_meaning_headers_still_strictly_refused", func(t *testing.T) {
		meaningCases := []struct {
			name string
			rec  string
			live string
		}{
			{"X-Amz-Target", "DynamoDB_20120810.GetItem", "DynamoDB_20120810.PutItem"},
			{"SOAPAction", `"http://example.com/GetUser"`, `"http://example.com/DeleteUser"`},
			{"X-HTTP-Method-Override", "PATCH", "DELETE"},
			{"Range", "bytes=0-99", "bytes=100-199"},
			{"Content-Range", "bytes 0-99/200", "bytes 100-199/200"},
			{"X-Amz-Copy-Source", "/bucket/a", "/bucket/b"},
			{"Content-Type", "application/json", "application/xml"},
		}
		for _, tc := range meaningCases {
			t.Run(tc.name, func(t *testing.T) {
				m := makeExactHTTPMock("rm-"+tc.name, http.MethodPost, "svc.local", "/op", "", "", `{"ok":true}`, t0)
				m.Spec.HTTPReq.Header[tc.name] = tc.rec
				mm := stageExactTestMM(t, "t-rm-"+tc.name, []*models.Mock{m}, t0)
				h := httpint.New(zap.NewNop())

				raw := []byte(fmt.Sprintf("POST /op HTTP/1.1\r\nHost: svc.local\r\nUser-Agent: Go-http-client/1.1\r\n%s: %s\r\n\r\n", tc.name, tc.live))
				if status, _ := sendRawHTTPWithBody(t, h, mm, raw); status == http.StatusOK {
					t.Fatalf("request-meaning header %s changed (%q -> %q) must be refused, got 200", tc.name, tc.rec, tc.live)
				}
			})
		}
	})

	t.Run("headers_rank_equal_and_paired_login_preference_never_wall", func(t *testing.T) {
		mA := makeExactHTTPMock("user-a", http.MethodGet, "api.local", "/v1/me", "", "", `{"user":"alice"}`, t0)
		mA.Spec.HTTPReq.Header["Authorization"] = "Bearer rec-alice"
		mB := makeExactHTTPMock("user-b", http.MethodGet, "api.local", "/v1/me", "", "", `{"user":"bob"}`, t0.Add(time.Second))
		mB.Spec.HTTPReq.Header["Authorization"] = "Bearer rec-bob"
		mm := stageExactTestMM(t, "t-rank", []*models.Mock{mA, mB}, t0)
		h := httpint.New(zap.NewNop())

		// Exact match on rec-bob ranks ahead of rec-alice even though mA was recorded first.
		rawBob := []byte("GET /v1/me HTTP/1.1\r\nHost: api.local\r\nUser-Agent: Go-http-client/1.1\r\nAuthorization: Bearer rec-bob\r\n\r\n")
		s1, b1 := sendRawHTTPWithBody(t, h, mm, rawBob)
		if s1 != http.StatusOK || b1 != `{"user":"bob"}` {
			t.Fatalf("exact header value must rank first: status=%d body=%q", s1, b1)
		}
		// Second GET with bob's login repeats bob's own answer instead of
		// serving alice's rows across known logins.
		s2, b2 := sendRawHTTPWithBody(t, h, mm, rawBob)
		if s2 != http.StatusOK || b2 != `{"user":"bob"}` {
			t.Fatalf("repeated GET for known login must repeat own answer, not steal alice's rows: status=%d body=%q", s2, b2)
		}

		// For writes (POST), once bob's own recording is used up, a second live
		// write still falls through to alice's unused own recording (login is an
		// order, never a wall for writes).
		wA := makeExactHTTPMock("write-a", http.MethodPost, "api.local", "/v1/me", "application/json", `{"op":"save"}`, `{"user":"alice"}`, t0)
		wA.Spec.HTTPReq.Header["Authorization"] = "Bearer rec-alice"
		wB := makeExactHTTPMock("write-b", http.MethodPost, "api.local", "/v1/me", "application/json", `{"op":"save"}`, `{"user":"bob"}`, t0.Add(time.Second))
		wB.Spec.HTTPReq.Header["Authorization"] = "Bearer rec-bob"
		mmW := stageExactTestMM(t, "t-rank-write", []*models.Mock{wA, wB}, t0)
		rawPostBob := []byte("POST /v1/me HTTP/1.1\r\nHost: api.local\r\nUser-Agent: Go-http-client/1.1\r\nContent-Type: application/json\r\nAuthorization: Bearer rec-bob\r\nContent-Length: 13\r\n\r\n{\"op\":\"save\"}")
		sw1, bw1 := sendRawHTTPWithBody(t, h, mmW, rawPostBob)
		if sw1 != http.StatusOK || bw1 != `{"user":"bob"}` {
			t.Fatalf("first POST must serve bob: status=%d body=%q", sw1, bw1)
		}
		sw2, bw2 := sendRawHTTPWithBody(t, h, mmW, rawPostBob)
		if sw2 != http.StatusOK || bw2 != `{"user":"alice"}` {
			t.Fatalf("exhausted paired token on write must continue in recorded order (never a wall): status=%d body=%q", sw2, bw2)
		}
	})
}

func TestStrictHTTP_RealMockManager_BinaryBodyAndMultipartBinaryPart(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	zipRec1 := "PK\x03\x04\x14\x00\x00\x00\xff\xfe\x01\x01"
	zipRec2 := "PK\x03\x04\x14\x00\x00\x00\xff\xfe\x02\x02"
	zipLiveNew := "PK\x03\x04\x14\x00\x00\x00\xff\xfe\x99\x99"

	t.Run("whole_binary_zip_equal_first_else_served_with_one_notice_text_stays_strict", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		logger := zap.New(core)

		m1 := makeExactHTTPMock("zip-1", http.MethodPost, "files.local", "/v1/archive", "application/zip", zipRec1, `{"id":1}`, t0)
		m2 := makeExactHTTPMock("zip-2", http.MethodPost, "files.local", "/v1/archive", "application/zip", zipRec2, `{"id":2}`, t0.Add(time.Second))
		mText := makeExactHTTPMock("txt-1", http.MethodPost, "files.local", "/v1/text", "text/plain", "hello recorded text", `{"txt":1}`, t0.Add(2*time.Second))
		mm := stageExactTestMM(t, "t-bin", []*models.Mock{m1, m2, mText}, t0)
		h := httpint.New(logger)

		// Equal binary body wins first (m2 beats m1 even though m1 is earlier) with NO notice.
		sEq, bEq := sendRawHTTPWithBody(t, h, mm, makeRawHTTPRequest(http.MethodPost, "files.local", "/v1/archive", "application/zip", zipRec2))
		if sEq != http.StatusOK || bEq != `{"id":2}` {
			t.Fatalf("equal binary body must win first: status=%d body=%q", sEq, bEq)
		}
		if n := len(logs.FilterMessage("binary body differs, not compared").All()); n != 0 {
			t.Fatalf("equal binary body must emit 0 notices, got %d", n)
		}

		// Differing binary body (non-UTF-8) with same method+path+media-type -> SERVED with 1 notice.
		sDiff, bDiff := sendRawHTTPWithBody(t, h, mm, makeRawHTTPRequest(http.MethodPost, "files.local", "/v1/archive", "application/zip", zipLiveNew))
		if sDiff != http.StatusOK || bDiff != `{"id":1}` {
			t.Fatalf("differing binary body must be served in recorded order: status=%d body=%q", sDiff, bDiff)
		}
		if n := len(logs.FilterMessage("binary body differs, not compared").All()); n != 1 {
			t.Fatalf("expected 1 binary body notice per set, got %d", n)
		}

		// Differing media type on binary body -> REFUSED (RequestMeaningHeader Content-Type).
		m3 := makeExactHTTPMock("zip-3", http.MethodPost, "files.local", "/v1/archive2", "application/zip", zipRec1, `{"id":3}`, t0.Add(3*time.Second))
		mm3 := stageExactTestMM(t, "t-bin-ct", []*models.Mock{m3}, t0)
		if sBadCT, _ := sendRawHTTPWithBody(t, h, mm3, makeRawHTTPRequest(http.MethodPost, "files.local", "/v1/archive2", "application/gzip", zipLiveNew)); sBadCT == http.StatusOK {
			t.Fatalf("binary body with different media type must be refused, got 200")
		}

		// Valid UTF-8 text body stays strictly compared (refused on change).
		if sTxt, _ := sendRawHTTPWithBody(t, h, mm, makeRawHTTPRequest(http.MethodPost, "files.local", "/v1/text", "text/plain", "different text")); sTxt == http.StatusOK {
			t.Fatalf("UTF-8 text body with different content must stay refused, got 200")
		}

		// Asymmetric application/octet-stream payloads (for example small
		// protobuf messages where one payload happens to be valid UTF-8 and
		// another contains non-UTF-8 bytes) are unknown framing -> Unclear
		// (served with a notice rather than refused).
		mRecBin := makeExactHTTPMock("bin-vs-utf8", http.MethodPost, "files.local", "/v1/asym-rec-bin", "application/octet-stream", zipRec1, `{"id":4}`, t0.Add(4*time.Second))
		mmAsym1 := stageExactTestMM(t, "t-asym-1", []*models.Mock{mRecBin}, t0)
		if sAsym1, bAsym1 := sendRawHTTPWithBody(t, h, mmAsym1, makeRawHTTPRequest(http.MethodPost, "files.local", "/v1/asym-rec-bin", "application/octet-stream", "valid utf8 live body")); sAsym1 != http.StatusOK || bAsym1 != `{"id":4}` {
			t.Fatalf("recorded octet-stream binary vs live UTF-8 must be served as unclear, got status=%d body=%q", sAsym1, bAsym1)
		}

		mRecUTF8 := makeExactHTTPMock("utf8-vs-bin", http.MethodPost, "files.local", "/v1/asym-rec-utf8", "application/octet-stream", "valid utf8 recorded body", `{"id":5}`, t0.Add(5*time.Second))
		mmAsym2 := stageExactTestMM(t, "t-asym-2", []*models.Mock{mRecUTF8}, t0)
		if sAsym2, bAsym2 := sendRawHTTPWithBody(t, h, mmAsym2, makeRawHTTPRequest(http.MethodPost, "files.local", "/v1/asym-rec-utf8", "application/octet-stream", zipLiveNew)); sAsym2 != http.StatusOK || bAsym2 != `{"id":5}` {
			t.Fatalf("recorded octet-stream UTF-8 vs live binary must be served as unclear, got status=%d body=%q", sAsym2, bAsym2)
		}
	})

	t.Run("multipart_binary_part_served_while_json_part_stays_strict", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		logger := zap.New(core)

		mkUpload := func(boundary, metaJSON, binPayload string) (string, string) {
			ct := "multipart/related; boundary=" + boundary
			body := "--" + boundary + "\r\n" +
				"Content-Type: application/json\r\n\r\n" +
				metaJSON + "\r\n" +
				"--" + boundary + "\r\n" +
				"Content-Type: application/zip\r\n\r\n" +
				binPayload + "\r\n" +
				"--" + boundary + "--\r\n"
			return ct, body
		}
		recCT, recBody := mkUpload("b_rec", `{"bucket":"artifacts","name":"bundle.zip"}`, zipRec1)
		m := makeExactHTTPMock("mp-bin-1", http.MethodPost, "storage.local", "/upload", recCT, recBody, `{"uploaded":1}`, t0)
		mm := stageExactTestMM(t, "t-mp-bin", []*models.Mock{m}, t0)
		h := httpint.New(logger)

		// Changed JSON metadata part must stay REFUSED even when binary part is non-UTF-8.
		badCT, badBody := mkUpload("b_live_bad", `{"bucket":"OTHER","name":"bundle.zip"}`, zipLiveNew)
		if sBad, _ := sendRawHTTPWithBody(t, h, mm, makeRawHTTPRequest(http.MethodPost, "storage.local", "/upload", badCT, badBody)); sBad == http.StatusOK {
			t.Fatalf("multipart upload with changed JSON part must stay refused, got 200")
		}

		// Same JSON metadata + different binary ZIP part -> SERVED with 1 notice.
		liveCT, liveBody := mkUpload("b_live_ok", `{"name":"bundle.zip","bucket":"artifacts"}`, zipLiveNew)
		sOK, bOK := sendRawHTTPWithBody(t, h, mm, makeRawHTTPRequest(http.MethodPost, "storage.local", "/upload", liveCT, liveBody))
		if sOK != http.StatusOK || bOK != `{"uploaded":1}` {
			t.Fatalf("multipart upload with same JSON and different binary part must be served: status=%d body=%q", sOK, bOK)
		}
		if n := len(logs.FilterMessage("binary body differs, not compared").All()); n != 1 {
			t.Fatalf("expected 1 binary body notice per set, got %d", n)
		}
	})

	t.Run("protobuf_valid_utf8_treated_as_binary_whole_and_multipart", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		logger := zap.New(core)

		// Valid UTF-8 protobuf payloads (field 1 length-delimited ASCII strings):
		// "\x0a\x05hello" and "\x0a\x05world" are both valid UTF-8, yet
		// application/x-protobuf MUST be treated as binary.
		pbRec1 := "\x0a\x05hello"
		pbRec2 := "\x0a\x05exact"
		pbLive := "\x0a\x05world"

		m1 := makeExactHTTPMock("pb-1", http.MethodPost, "rpc.local", "/v1/pb", "application/x-protobuf", pbRec1, `{"pb":1}`, t0)
		m2 := makeExactHTTPMock("pb-2", http.MethodPost, "rpc.local", "/v1/pb", "application/x-protobuf", pbRec2, `{"pb":2}`, t0.Add(time.Second))
		mm := stageExactTestMM(t, "t-pb", []*models.Mock{m1, m2}, t0)
		h := httpint.New(logger)

		// Equal protobuf payload wins first with 0 notices.
		if sEq, bEq := sendRawHTTPWithBody(t, h, mm, makeRawHTTPRequest(http.MethodPost, "rpc.local", "/v1/pb", "application/x-protobuf", pbRec2)); sEq != http.StatusOK || bEq != `{"pb":2}` {
			t.Fatalf("equal protobuf body must win first: status=%d body=%q", sEq, bEq)
		}
		if n := len(logs.FilterMessage("binary body differs, not compared").All()); n != 0 {
			t.Fatalf("equal protobuf body must emit 0 notices, got %d", n)
		}

		// Differing valid-UTF-8 protobuf payload -> SERVED with 1 notice.
		if sDiff, bDiff := sendRawHTTPWithBody(t, h, mm, makeRawHTTPRequest(http.MethodPost, "rpc.local", "/v1/pb", "application/x-protobuf", pbLive)); sDiff != http.StatusOK || bDiff != `{"pb":1}` {
			t.Fatalf("differing valid-UTF-8 protobuf body must serve: status=%d body=%q", sDiff, bDiff)
		}
		if n := len(logs.FilterMessage("binary body differs, not compared").All()); n != 1 {
			t.Fatalf("expected 1 protobuf binary notice per set, got %d", n)
		}

		// Multipart containing a valid-UTF-8 protobuf part -> served while JSON part stays strict.
		mkPBPart := func(boundary, metaJSON, pb string) (string, string) {
			ct := "multipart/related; boundary=" + boundary
			body := "--" + boundary + "\r\nContent-Type: application/json\r\n\r\n" + metaJSON + "\r\n" +
				"--" + boundary + "\r\nContent-Type: application/protobuf\r\n\r\n" + pb + "\r\n" +
				"--" + boundary + "--\r\n"
			return ct, body
		}
		recCT, recBody := mkPBPart("pb_b1", `{"op":"sync"}`, pbRec1)
		mMP := makeExactHTTPMock("mp-pb-1", http.MethodPost, "rpc.local", "/v1/mp-pb", recCT, recBody, `{"mp_pb":1}`, t0.Add(2*time.Second))
		mmMP := stageExactTestMM(t, "t-mp-pb", []*models.Mock{mMP}, t0)
		liveCT, liveBody := mkPBPart("pb_b2", `{"op":"sync"}`, pbLive)
		if sMP, bMP := sendRawHTTPWithBody(t, h, mmMP, makeRawHTTPRequest(http.MethodPost, "rpc.local", "/v1/mp-pb", liveCT, liveBody)); sMP != http.StatusOK || bMP != `{"mp_pb":1}` {
			t.Fatalf("multipart valid-UTF-8 protobuf part must serve: status=%d body=%q", sMP, bMP)
		}
	})
}

func TestStrictHTTP_RealMockManager_PIIMaskedPathUniqueFit(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	t.Run("pii_masked_one_segment_or_query_value_unique_fit_served_with_notice", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		logger := zap.New(core)

		m1 := makeExactHTTPMock("pii-seg", http.MethodGet, "storage.local", "/keploy-k8s-mocks/masked-company-aaa/ts-1", "", "", `{"item":"seg"}`, t0)
		m1.Spec.Metadata["keployPII"] = "v1:abcd1234"
		// Bare keployPII stamp alone (no request URL masking field) must not
		// relax unmasked path segments; mark the masked URL path field as real
		// PII masking does in the released version.
		m1.Spec.Metadata["keployPIIFields"] = "company: request.url"
		m2 := makeExactHTTPMock("pii-q", http.MethodGet, "storage.local", "/keploy-k8s-mocks/list", "", "", `{"item":"q"}`, t0.Add(time.Second))
		m2.Spec.HTTPReq.URL = "http://storage.local/keploy-k8s-mocks/list?prefix=masked-company-aaa&limit=10"
		m2.Spec.Metadata["keployPIIFields"] = "url.query.prefix"
		mm := stageExactTestMM(t, "t-pii-unique", []*models.Mock{m1, m2}, t0)
		h := httpint.New(logger)

		// 2 differing path segments must be REFUSED.
		if s, _ := sendRawHTTPWithBody(t, h, mm, makeRawHTTPRequest(http.MethodGet, "storage.local", "/keploy-k8s-mocks/live-company-zzz/ts-OTHER", "", "")); s == http.StatusOK {
			t.Fatalf("2 differing path segments must be refused even on PII-masked mock, got 200")
		}
		// 1 differing path segment on PII-masked unique fit -> SERVED with 1 notice.
		s1, b1 := sendRawHTTPWithBody(t, h, mm, makeRawHTTPRequest(http.MethodGet, "storage.local", "/keploy-k8s-mocks/live-company-zzz/ts-1", "", ""))
		if s1 != http.StatusOK || b1 != `{"item":"seg"}` {
			t.Fatalf("PII-masked 1-segment unique fit failed: status=%d body=%q", s1, b1)
		}
		// 1 differing query value on distinct route -> SERVED with its own
		// route-scoped notice so one endpoint never silences another.
		s2, b2 := sendRawHTTPWithBody(t, h, mm, makeRawHTTPRequest(http.MethodGet, "storage.local", "/keploy-k8s-mocks/list?prefix=live-company-zzz&limit=10", "", ""))
		if s2 != http.StatusOK || b2 != `{"item":"q"}` {
			t.Fatalf("PII-masked 1-query-value unique fit failed: status=%d body=%q", s2, b2)
		}
		if n := len(logs.FilterMessage("http: served PII-masked recording with one differing URL segment or query value").All()); n != 2 {
			t.Fatalf("expected 2 route-scoped PII-masked path notices across distinct routes, got %d", n)
		}
	})

	t.Run("unmasked_refused_and_multiple_pii_masked_served_in_recorded_order", func(t *testing.T) {
		mUnmasked := makeExactHTTPMock("unmasked", http.MethodGet, "storage.local", "/keploy-k8s-mocks/org-a/ts-1", "", "", `{"u":1}`, t0)
		mmUn := stageExactTestMM(t, "t-unmasked", []*models.Mock{mUnmasked}, t0)
		h := httpint.New(zap.NewNop())
		if s, _ := sendRawHTTPWithBody(t, h, mmUn, makeRawHTTPRequest(http.MethodGet, "storage.local", "/keploy-k8s-mocks/org-b/ts-1", "", "")); s == http.StatusOK {
			t.Fatalf("unmasked recording with differing path segment must stay refused, got 200")
		}

		// Look-alike rule: two unused PII-masked recordings
		// differing only at the masked segment are served in recorded order
		// with one notice per set.
		core, logs := observer.New(zap.InfoLevel)
		hLogged := httpint.New(zap.New(core))
		mA := makeExactHTTPMock("pii-a", http.MethodGet, "storage.local", "/keploy-k8s-mocks/org-a/ts-1", "", "", `{"a":1}`, t0)
		mA.Spec.Metadata["keployPII"] = "v1:1111"
		mA.Spec.Metadata["keployPIIFields"] = "org: request.url"
		mB := makeExactHTTPMock("pii-b", http.MethodGet, "storage.local", "/keploy-k8s-mocks/org-b/ts-1", "", "", `{"b":2}`, t0.Add(time.Second))
		mB.Spec.Metadata["keployPII"] = "v1:1111"
		mB.Spec.Metadata["keployPIIFields"] = "org: request.url"
		mmAmb := stageExactTestMM(t, "t-pii-amb", []*models.Mock{mA, mB}, t0)
		if s, b := sendRawHTTPWithBody(t, hLogged, mmAmb, makeRawHTTPRequest(http.MethodGet, "storage.local", "/keploy-k8s-mocks/org-c/ts-1", "", "")); s != http.StatusOK || b != `{"a":1}` {
			t.Fatalf("first PII-masked look-alike must serve first recording, got (%d, %q)", s, b)
		}
		if s, b := sendRawHTTPWithBody(t, hLogged, mmAmb, makeRawHTTPRequest(http.MethodGet, "storage.local", "/keploy-k8s-mocks/org-d/ts-1", "", "")); s != http.StatusOK || b != `{"b":2}` {
			t.Fatalf("second PII-masked look-alike must serve second recording, got (%d, %q)", s, b)
		}
		if n := len(logs.FilterMessage("http: served PII-masked recording with one differing URL segment or query value").All()); n != 1 {
			t.Fatalf("expected 1 PII-masked path notice per set across look-alike recordings, got %d", n)
		}
	})
}

func TestStrictHTTP_RealMockManager_IndexNotRebuiltOnConsumeAndContentCompared(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	t.Run("index_built_once_across_1000_consumed_calls_in_one_test", func(t *testing.T) {
		verify := exactViewVerify.Load()
		exactViewVerify.Store(false)
		t.Cleanup(func() { exactViewVerify.Store(verify) })
		const n = 1000
		mocks := make([]*models.Mock, n)
		for i := 0; i < n; i++ {
			body := fmt.Sprintf(`{"order_id":"ord-%04d","amount":%d}`, i, i+1)
			mocks[i] = makeExactHTTPMock("idx-"+strconv.Itoa(i), http.MethodPost, "orders.local", "/v1/orders", "application/json", body, fmt.Sprintf(`{"ok":%d}`, i), t0.Add(time.Duration(i)*time.Millisecond))
		}
		mm := stageExactTestMM(t, "t-index-reuse", mocks, t0)
		h := httpint.New(zap.NewNop())

		buildsBefore := httpint.StrictIndexBuildCount()
		filingsBefore := httpint.StrictBodyFilingCount()

		// First call builds the strict index and files the POST /v1/orders body bucket.
		raw0 := makeRawHTTPRequest(http.MethodPost, "orders.local", "/v1/orders", "application/json", `{"order_id":"ord-0000","amount":1}`)
		if s, b := sendRawHTTPWithBody(t, h, mm, raw0); s != http.StatusOK || b != `{"ok":0}` {
			t.Fatalf("call 0 failed: status=%d body=%q", s, b)
		}
		buildsAfterFirst := httpint.StrictIndexBuildCount()
		filingsAfterFirst := httpint.StrictBodyFilingCount()
		if buildsAfterFirst-buildsBefore > 1 {
			t.Fatalf("expected at most 1 strict index build on first call, got %d", buildsAfterFirst-buildsBefore)
		}
		if filingsAfterFirst-filingsBefore > 1 {
			t.Fatalf("expected at most 1 strict body filing on first call, got %d", filingsAfterFirst-filingsBefore)
		}

		// Remaining 999 consumed calls MUST NOT rebuild the index or refile the body bucket.
		for i := 1; i < n; i++ {
			raw := makeRawHTTPRequest(http.MethodPost, "orders.local", "/v1/orders", "application/json", fmt.Sprintf(`{"order_id":"ord-%04d","amount":%d}`, i, i+1))
			if s, b := sendRawHTTPWithBody(t, h, mm, raw); s != http.StatusOK || b != fmt.Sprintf(`{"ok":%d}`, i) {
				t.Fatalf("call %d failed: status=%d body=%q", i, s, b)
			}
		}
		if got := httpint.StrictIndexBuildCount() - buildsAfterFirst; got != 0 {
			t.Fatalf("strict index was rebuilt %d time(s) during 999 consumes; want 0", got)
		}
		if got := httpint.StrictBodyFilingCount() - filingsAfterFirst; got != 0 {
			t.Fatalf("strict body bucket was refiled %d time(s) during 999 consumes; want 0", got)
		}
	})

	t.Run("outside_test_used_recording_never_answers_again_and_zero_strict_index_rebuilds", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "")
		m1 := makeRealStoreHTTPMock("ot-1", http.MethodPost, "boot.local", "/v1/init", map[string]string{"Content-Type": "application/json"}, `{"step":1}`, `{"seq":1}`, t0)
		m2 := makeRealStoreHTTPMock("ot-2", http.MethodPost, "boot.local", "/v1/init", map[string]string{"Content-Type": "application/json"}, `{"step":1}`, `{"seq":51}`, t0.Add(time.Millisecond))
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetExactMatching(true)
		mm.SetScopedSuite(true)
		mm.SetMocksWithWindow([]*models.Mock{m1, m2}, nil, models.BaseTime, t0.Add(time.Hour))
		store := &scopedSDKOutsidePoolStore{MockManager: mm, scopedSuite: true}
		h := httpint.New(zap.NewNop())

		buildsBefore := httpint.StrictIndexBuildCount()
		s1, b1 := sendRealStoreHTTP(t, h, store, http.MethodPost, "boot.local", "/v1/init", map[string]string{"Content-Type": "application/json"}, `{"step":1}`)
		s2, b2 := sendRealStoreHTTP(t, h, store, http.MethodPost, "boot.local", "/v1/init", map[string]string{"Content-Type": "application/json"}, `{"step":1}`)
		if s1 != http.StatusOK || b1 != `{"seq":1}` {
			t.Fatalf("outside call 1 = (%d, %q), want (200, seq=1)", s1, b1)
		}
		if s2 != http.StatusOK || b2 != `{"seq":51}` {
			t.Fatalf("outside call 2 = (%d, %q), want (200, seq=51) — used recording must not answer again", s2, b2)
		}
		if got := httpint.StrictIndexBuildCount() - buildsBefore; got != 0 {
			t.Fatalf("outside-test calls triggered %d strict index builds, want 0", got)
		}
	})

	t.Run("content_under_equal_route_and_headers_always_compared_never_served_silently", func(t *testing.T) {
		m := makeExactHTTPMock("content-cmp-1", http.MethodPost, "orders.local", "/v1/charge", "application/json", `{"account":"acct-1","amount":100,"currency":"USD"}`, `{"charged":true}`, t0)
		mm := stageExactTestMM(t, "t-content-cmp", []*models.Mock{m}, t0)
		h := httpint.New(zap.NewNop())

		// Identical method, host, path, headers, JSON schema — only amount changed 100 -> 999 -> MUST BE REFUSED.
		badRaw := makeRawHTTPRequest(http.MethodPost, "orders.local", "/v1/charge", "application/json", `{"account":"acct-1","amount":999,"currency":"USD"}`)
		if s, _ := sendRawHTTPWithBody(t, h, mm, badRaw); s == http.StatusOK {
			t.Fatalf("changed body value under equal route and headers was served silently, want refusal")
		}
		// Exact body still served cleanly afterwards.
		goodRaw := makeRawHTTPRequest(http.MethodPost, "orders.local", "/v1/charge", "application/json", `{"account":"acct-1","amount":100,"currency":"USD"}`)
		if s, b := sendRawHTTPWithBody(t, h, mm, goodRaw); s != http.StatusOK || b != `{"charged":true}` {
			t.Fatalf("exact body after refusal failed: status=%d body=%q", s, b)
		}
	})
}

func TestStrictHTTP_PerSetCachesDroppedAcrossRestages(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 11, 0, 0, 0, time.UTC)
	core, logs := observer.New(zap.InfoLevel)
	h := httpint.New(zap.New(core))
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)

	var prevPairs *models.HeaderPreferencePairs
	for setIdx := 0; setIdx < 3; setIdx++ {
		mm.ResetForReplaySession()
		curPairs := mm.HeaderPreferencePairs()
		if curPairs == nil || curPairs == prevPairs {
			t.Fatalf("set %d: expected fresh HeaderPreferencePairs pointer on restage", setIdx)
		}
		prevPairs = curPairs

		rec := makeExactHTTPMock("set-hdr-"+strconv.Itoa(setIdx), http.MethodPost, "api.local", "/v1/items", "application/json", `{"ids":[1,2,3]}`, fmt.Sprintf(`{"set":%d}`, setIdx), t0)
		rec.Spec.HTTPReq.Header["X-Custom-Tag"] = "rec-tag"
		start, end := t0.Add(-time.Second), t0.Add(time.Second)
		mm.SetMocksWithWindow([]*models.Mock{rec}, nil, start, end)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "t-set", Start: start, End: end}})
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.ServeExactTest("t-set", mm.StagedMocks())

		raw := []byte("POST /v1/items HTTP/1.1\r\nHost: api.local\r\nUser-Agent: Go-http-client/1.1\r\nContent-Type: application/json\r\nX-Custom-Tag: live-tag\r\nContent-Length: 15\r\n\r\n{\"ids\":[3,2,1]}")
		status, body := sendRawHTTPWithBody(t, h, mm, raw)
		if status != http.StatusOK || body != fmt.Sprintf(`{"set":%d}`, setIdx) {
			t.Fatalf("set %d: status=%d body=%q, want 200 set=%d", setIdx, status, body, setIdx)
		}
	}
	// Each of the 3 sets must emit its own fresh changed-header and array-order
	// notices (proving previous set's notices & pairing state were dropped).
	hdrNotices, arrNotices := 0, 0
	for _, entry := range logs.All() {
		switch entry.Message {
		case "http: served recording with changed header value":
			hdrNotices++
		case "http: served recording with JSON array in another order":
			arrNotices++
		}
	}
	if hdrNotices != 3 || arrNotices != 3 {
		t.Fatalf("across 3 restaged sets got hdrNotices=%d arrNotices=%d, want 3 and 3", hdrNotices, arrNotices)
	}
}

func TestStrictHTTP_RealMockManager_TwoHostsHostRule(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

	t.Run("same_path_and_body_and_order_swapped", func(t *testing.T) {
		for _, swapped := range []bool{false, true} {
			mA := makeExactHTTPMock("host-a-1", http.MethodPost, "alpha.local", "/v1/item", "application/json", `{"k":"v"}`, `{"host":"alpha"}`, t0)
			mB := makeExactHTTPMock("host-b-1", http.MethodPost, "beta.local", "/v1/item", "application/json", `{"k":"v"}`, `{"host":"beta"}`, t0.Add(time.Second))
			mocks := []*models.Mock{mA, mB}
			if swapped {
				mocks = []*models.Mock{mB, mA}
			}
			mm := stageExactTestMM(t, "t-two-hosts", mocks, t0)
			h := httpint.New(zap.NewNop())

			// Call beta first: must always get beta (same host first regardless of order).
			if sB, bB := sendRawHTTPWithBody(t, h, mm, makeRawHTTPRequest(http.MethodPost, "beta.local", "/v1/item", "application/json", `{"k":"v"}`)); sB != http.StatusOK || bB != `{"host":"beta"}` {
				t.Fatalf("swapped=%v beta call got (%d, %q), want beta", swapped, sB, bB)
			}
			if sA, bA := sendRawHTTPWithBody(t, h, mm, makeRawHTTPRequest(http.MethodPost, "alpha.local", "/v1/item", "application/json", `{"k":"v"}`)); sA != http.StatusOK || bA != `{"host":"alpha"}` {
				t.Fatalf("swapped=%v alpha call got (%d, %q), want alpha", swapped, sA, bA)
			}
		}
	})

	t.Run("repeated_read_right_host_beats_unused_other_host", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "")
		mA := makeExactHTTPMock("read-a", http.MethodGet, "alpha.local", "/v1/cfg", "", "", `{"host":"alpha"}`, t0)
		mA.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
		mB := makeExactHTTPMock("read-b", http.MethodGet, "beta.local", "/v1/cfg", "", "", `{"host":"beta"}`, t0.Add(time.Second))
		mB.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
		mm := stageExactTestMM(t, "t-two-host-repeat", []*models.Mock{mA, mB}, t0)
		h := httpint.New(zap.NewNop())

		// First GET alpha consumes alpha.
		if s1, b1 := sendRawHTTPWithBody(t, h, mm, makeRawHTTPRequest(http.MethodGet, "alpha.local", "/v1/cfg", "", "")); s1 != http.StatusOK || b1 != `{"host":"alpha"}` {
			t.Fatalf("alpha call 1 got (%d, %q), want alpha", s1, b1)
		}
		// Repeated GET alpha MUST re-serve alpha's used recording, NOT steal beta's unused recording.
		if s2, b2 := sendRawHTTPWithBody(t, h, mm, makeRawHTTPRequest(http.MethodGet, "alpha.local", "/v1/cfg", "", "")); s2 != http.StatusOK || b2 != `{"host":"alpha"}` {
			t.Fatalf("alpha repeat call 2 got (%d, %q), want alpha (must not steal beta)", s2, b2)
		}
		// Beta's recording must still be untouched and answer beta.
		if s3, b3 := sendRawHTTPWithBody(t, h, mm, makeRawHTTPRequest(http.MethodGet, "beta.local", "/v1/cfg", "", "")); s3 != http.StatusOK || b3 != `{"host":"beta"}` {
			t.Fatalf("beta call got (%d, %q), want beta", s3, b3)
		}
	})

	t.Run("one_host_without_recording_served_with_host_notice", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		h := httpint.New(zap.New(core))
		mA := makeExactHTTPMock("only-a", http.MethodGet, "alpha.local", "/v1/only", "", "", `{"host":"alpha"}`, t0)
		mm := stageExactTestMM(t, "t-missing-host", []*models.Mock{mA}, t0)

		if sC, bC := sendRawHTTPWithBody(t, h, mm, makeRawHTTPRequest(http.MethodGet, "gamma.local", "/v1/only", "", "")); sC != http.StatusOK || bC != `{"host":"alpha"}` {
			t.Fatalf("gamma call without gamma recording got (%d, %q), want fallback alpha", sC, bC)
		}
		foundHostNotice := false
		for _, entry := range logs.All() {
			if entry.Message == "http: served recording with changed header value" {
				for _, f := range entry.Context {
					if f.Key == "header" && f.String == "host" {
						foundHostNotice = true
					}
				}
			}
		}
		if !foundHostNotice {
			t.Fatal("expected one per-set changed-header notice naming header=host")
		}
	})

	t.Run("outside_test_two_hosts_same_host_first", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "")
		mA := makeRealStoreHTTPMock("ot-a", http.MethodGet, "alpha.local", "/v1/health", nil, "", `{"host":"alpha"}`, t0)
		mA.TestModeInfo.Lifetime = models.LifetimeSession
		mA.TestModeInfo.IsFiltered = false
		mB := makeRealStoreHTTPMock("ot-b", http.MethodGet, "beta.local", "/v1/health", nil, "", `{"host":"beta"}`, t0.Add(time.Second))
		mB.TestModeInfo.Lifetime = models.LifetimeSession
		mB.TestModeInfo.IsFiltered = false

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow(nil, []*models.Mock{mA, mB}, models.BaseTime, t0.Add(time.Hour))
		store := &scopedSDKOutsidePoolStore{MockManager: mm, scopedSuite: true}
		h := httpint.New(zap.NewNop())

		// Outside any open test: beta call MUST get beta even though alpha is earlier in pool.
		if sB, bB := sendRealStoreHTTP(t, h, store, http.MethodGet, "beta.local", "/v1/health", nil, ""); sB != http.StatusOK || bB != `{"host":"beta"}` {
			t.Fatalf("outside-test beta call got (%d, %q), want beta", sB, bB)
		}
		if sA, bA := sendRealStoreHTTP(t, h, store, http.MethodGet, "alpha.local", "/v1/health", nil, ""); sA != http.StatusOK || bA != `{"host":"alpha"}` {
			t.Fatalf("outside-test alpha call got (%d, %q), want alpha", sA, bA)
		}
	})
}
