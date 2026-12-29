package proxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"mime/multipart"
	"net"
	"net/http"
	"net/textproto"
	"path/filepath"
	"strings"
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
)

func sendDynamicRawHTTP(t *testing.T, h integrations.Integrations, mm integrations.MockMemDb, raw []byte) (int, string, http.Header) {
	t.Helper()
	app, agent := net.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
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
	return resp.StatusCode, string(b), resp.Header
}

func makeDynHTTPMock(name, method, host, urlPath, contentType, reqBody, respBody string, ts time.Time) *models.Mock {
	hdr := map[string]string{
		"Host":       host,
		"User-Agent": "Go-http-client/1.1",
	}
	if contentType != "" {
		hdr["Content-Type"] = contentType
	}
	if len(reqBody) > 0 {
		hdr["Content-Length"] = fmt.Sprintf("%d", len(reqBody))
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "HttpClient"},
			HTTPReq: &models.HTTPReq{
				Method:     models.Method(method),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://" + host + urlPath,
				Header:     hdr,
				Body:       reqBody,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				ProtoMajor: 1,
				ProtoMinor: 1,
				Header: map[string]string{
					"Content-Type":   "application/json",
					"Content-Length": fmt.Sprintf("%d", len(respBody)),
				},
				Body: respBody,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(10 * time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			IsFiltered: true,
			Lifetime:   models.LifetimePerTest,
		},
	}
}

func makeRawReq(method, host, urlPath, contentType, body string, extraHdrs map[string]string) []byte {
	var b strings.Builder
	b.WriteString(method + " " + urlPath + " HTTP/1.1\r\n")
	b.WriteString("Host: " + host + "\r\n")
	b.WriteString("User-Agent: Go-http-client/1.1\r\n")
	if contentType != "" {
		b.WriteString("Content-Type: " + contentType + "\r\n")
	}
	for k, v := range extraHdrs {
		b.WriteString(k + ": " + v + "\r\n")
	}
	if len(body) > 0 || method == http.MethodPost || method == http.MethodPut {
		fmt.Fprintf(&b, "Content-Length: %d\r\n", len(body))
	}
	b.WriteString("\r\n")
	b.WriteString(body)
	return []byte(b.String())
}

func stageFilledDynamicMM(t *testing.T, testID string, mocks []*models.Mock, t0 time.Time) *MockManager {
	t.Helper()
	mm := NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.ResetForReplaySession()
	mm.ArmSetFence()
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
	mm.SetMocksWithWindow(mocks, nil, models.BaseTime, t0.Add(time.Hour))
	mm.SeedRecordedWindows([]models.TestWindow{{TestCase: testID, Start: t0.Add(-time.Second), End: t0.Add(time.Hour)}})
	mm.ServeExactTest(testID, mocks)
	if opts := integrations.DynamicValOptions(mm, t0); opts.IndexIncomplete {
		t.Fatalf("stageFilledDynamicMM(%s): expected complete origin index, got IndexIncomplete=true (skipped=%v)", testID, opts.SkippedBodies)
	}
	return mm
}

func TestStrictHTTP_DynamicVal_EndToEndCoreRows(t *testing.T) {
	t0 := time.Now().UTC().Truncate(time.Second)
	recAt := t0.Add(-5 * time.Minute)

	t.Run("post_new_request_id_and_time_served_echoed_once_per_set_notice", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		h := httpint.New(zap.New(core))
		const recUUID1 = "550e8400-e29b-41d4-a716-446655440000"
		const recUUID2 = "6ba7b810-9dad-11d1-80b4-00c04fd430c8"
		const liveUUID1 = "7c9e6679-7425-40de-944b-e07fc1f90ae7"
		const liveUUID2 = "f47ac10b-58cc-4372-a567-0e02b2c3d479"

		m1 := makeDynHTTPMock("post-1", http.MethodPost, "orders.local", "/v1/orders", "application/json",
			fmt.Sprintf(`{"request_id":%q,"created_at":%q,"amount":100,"sku":"book"}`, recUUID1, recAt.Format(time.RFC3339)),
			fmt.Sprintf(`{"status":"created","order":1,"request_id":%q}`, recUUID1), recAt)
		m2 := makeDynHTTPMock("post-2", http.MethodPost, "orders.local", "/v1/orders", "application/json",
			fmt.Sprintf(`{"request_id":%q,"created_at":%q,"amount":100,"sku":"book"}`, recUUID2, recAt.Add(time.Second).Format(time.RFC3339)),
			fmt.Sprintf(`{"status":"created","order":2,"request_id":%q}`, recUUID2), recAt.Add(time.Second))
		mm := stageFilledDynamicMM(t, "tc-post-dyn", []*models.Mock{m1, m2}, recAt)

		liveBody1 := fmt.Sprintf(`{"request_id":%q,"created_at":%q,"amount":100,"sku":"book"}`, liveUUID1, t0.Format(time.RFC3339))
		st1, b1, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "orders.local", "/v1/orders", "application/json", liveBody1, nil))
		if st1 != http.StatusOK || !strings.Contains(b1, `"order":1`) || !strings.Contains(b1, liveUUID1) {
			t.Fatalf("call 1: status=%d body=%q, want 200 order=1 echoed liveUUID1", st1, b1)
		}
		// Original pooled mock must never be mutated by response echoing.
		if !strings.Contains(m1.Spec.HTTPResp.Body, recUUID1) {
			t.Fatalf("pooled mock m1 response mutated: %q", m1.Spec.HTTPResp.Body)
		}

		// Second look-alike call in same test must serve m2 in recorded order and NOT repeat the per-set notice.
		liveBody2 := fmt.Sprintf(`{"request_id":%q,"created_at":%q,"amount":100,"sku":"book"}`, liveUUID2, t0.Add(time.Second).Format(time.RFC3339))
		st2, b2, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "orders.local", "/v1/orders", "application/json", liveBody2, nil))
		if st2 != http.StatusOK || !strings.Contains(b2, `"order":2`) || !strings.Contains(b2, liveUUID2) {
			t.Fatalf("call 2: status=%d body=%q, want 200 order=2 echoed liveUUID2", st2, b2)
		}
		noticeCount := len(logs.FilterMessage("HTTP replay notice: served recording matching app-minted dynamic request values (reported once per set; values omitted)").All())
		if noticeCount != 1 {
			t.Fatalf("expected exactly 1 per-set notice, got %d", noticeCount)
		}
	})

	t.Run("put_s3_uuid_txt_and_followup_get_uses_per_test_binding", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		h := httpint.New(zap.New(core))
		const recUUID = "550e8400-e29b-41d4-a716-446655440000"
		const liveUUID = "7c9e6679-7425-40de-944b-e07fc1f90ae7"
		const wrongUUID = "f47ac10b-58cc-4372-a567-0e02b2c3d479"

		mPut := makeDynHTTPMock("s3-put", http.MethodPut, "s3.local", "/s3/"+recUUID+".txt", "text/plain",
			"hello world", fmt.Sprintf(`{"key":"s3/%s.txt"}`, recUUID), recAt)
		mGet := makeDynHTTPMock("s3-get", http.MethodGet, "s3.local", "/s3/"+recUUID+".txt", "",
			"", `{"data":"hello world"}`, recAt.Add(time.Second))
		mm := stageFilledDynamicMM(t, "tc-s3-uuid", []*models.Mock{mPut, mGet}, recAt)

		// Only dynamicval's VerdictDifferent or structural mismatch refuses;
		// differing filename suffixes (.txt -> .png) are served with one notice
		// on a separate fixture, while matching .txt echoes as app-minted.
		coreExt, logsExt := observer.New(zap.InfoLevel)
		hExt := httpint.New(zap.New(coreExt))
		mPutExt := makeDynHTTPMock("s3-put-ext", http.MethodPut, "s3.local", "/s3-ext/"+recUUID+".txt", "text/plain",
			"hello world", `{"ext":"served"}`, recAt)
		mmExt := stageFilledDynamicMM(t, "tc-s3-uuid-ext", []*models.Mock{mPutExt}, recAt)
		stExt, bExt, _ := sendDynamicRawHTTP(t, hExt, mmExt, makeRawReq(http.MethodPut, "s3.local", "/s3-ext/"+liveUUID+".png", "text/plain", "hello world", nil))
		if stExt != http.StatusOK || bExt != `{"ext":"served"}` {
			t.Fatalf("PUT /s3-ext/<uuid>.png must be served with one notice: status=%d body=%q", stExt, bExt)
		}
		if len(logsExt.FilterMessageSnippet("unclear").All()) != 1 {
			t.Fatalf("expected 1 unclear notice for differing filename suffix, got %d", len(logsExt.FilterMessageSnippet("unclear").All()))
		}

		stPut, bPut, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPut, "s3.local", "/s3/"+liveUUID+".txt", "text/plain", "hello world", nil))
		if stPut != http.StatusOK || !strings.Contains(bPut, liveUUID+".txt") {
			t.Fatalf("PUT /s3/<uuid>.txt: status=%d body=%q, want 200 with echoed liveUUID", stPut, bPut)
		}

		// Embedded UUID inside filename must classify as app-minted, not unclear.
		appNotices, unclearNotices := 0, 0
		for _, entry := range logs.All() {
			if strings.Contains(entry.Message, "app-minted dynamic request values") {
				appNotices++
			}
			if strings.Contains(entry.Message, "unclear dynamic request value") {
				unclearNotices++
			}
		}
		if appNotices != 1 || unclearNotices != 0 {
			t.Fatalf("PUT /s3/<uuid>.txt notices: app=%d unclear=%d, want app=1 unclear=0", appNotices, unclearNotices)
		}

		// A follow-up GET with a DIFFERENT UUID must be refused due to per-test binding conflict.
		stWrong, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "s3.local", "/s3/"+wrongUUID+".txt", "", "", nil))
		if stWrong == http.StatusOK {
			t.Fatalf("GET /s3/<wrong-uuid>.txt must be refused when recUUID is already bound to liveUUID, got 200")
		}

		// Follow-up GET with the SAME liveUUID finds the remembered pair and succeeds.
		stGet, bGet, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "s3.local", "/s3/"+liveUUID+".txt", "", "", nil))
		if stGet != http.StatusOK || bGet != `{"data":"hello world"}` {
			t.Fatalf("GET /s3/<live-uuid>.txt: status=%d body=%q, want 200", stGet, bGet)
		}

		// Embedded date inside filename (/logs/YYYY-MM-DD.json, recorded yesterday
		// and replayed today) classifies as app-minted via affix stripping; a
		// differing suffix (.csv) on a separate fixture is refused by the dated-
		// text rule (only the date is cut out, leaving .json != .csv):
		// 3.13.23 refuses here too, row of 28 Dec.
		recYesterday := t0.Add(-24 * time.Hour)
		recDateName := recYesterday.Format("2006-01-02")
		liveDateName := t0.Format("2006-01-02")
		mLogCSV := makeDynHTTPMock("daily-log-csv", http.MethodGet, "s3.local", "/logs-csv/"+recDateName+".json", "", "", `{"entries":3}`, recYesterday)
		coreLogCSV, _ := observer.New(zap.InfoLevel)
		hLogCSV := httpint.New(zap.New(coreLogCSV))
		mmLogCSV := stageFilledDynamicMM(t, "tc-daily-log-csv", []*models.Mock{mLogCSV}, recYesterday)
		stCSV, bCSV, _ := sendDynamicRawHTTP(t, hLogCSV, mmLogCSV, makeRawReq(http.MethodGet, "s3.local", "/logs-csv/"+liveDateName+".csv", "", "", nil))
		if stCSV != http.StatusBadGateway {
			t.Fatalf("GET /logs-csv/<today>.csv must be refused (3.13.23 refuses here too, row of 28 Dec): status=%d body=%q", stCSV, bCSV)
		}
		mLog := makeDynHTTPMock("daily-log", http.MethodGet, "s3.local", "/logs/"+recDateName+".json", "", "", `{"entries":3}`, recYesterday)
		coreLog, logsLog := observer.New(zap.InfoLevel)
		hLog := httpint.New(zap.New(coreLog))
		mmLog := stageFilledDynamicMM(t, "tc-daily-log", []*models.Mock{mLog}, recYesterday)
		stLog, bLog, _ := sendDynamicRawHTTP(t, hLog, mmLog, makeRawReq(http.MethodGet, "s3.local", "/logs/"+liveDateName+".json", "", "", nil))
		if stLog != http.StatusOK || bLog != `{"entries":3}` {
			t.Fatalf("GET /logs/<today>.json: status=%d body=%q, want 200", stLog, bLog)
		}
		logApp, logUnclear := 0, 0
		for _, entry := range logsLog.All() {
			if strings.Contains(entry.Message, "app-minted dynamic request values") {
				logApp++
			}
			if strings.Contains(entry.Message, "unclear dynamic request value") {
				logUnclear++
			}
		}
		if logApp != 1 || logUnclear != 0 {
			t.Fatalf("GET /logs/<today>.json notices: app=%d unclear=%d, want app=1 unclear=0", logApp, logUnclear)
		}
	})

	t.Run("idempotency_key_in_body_and_changed_amount_counter_row_refused", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		m := makeDynHTTPMock("pay-1", http.MethodPost, "pay.local", "/v1/charge", "application/json",
			`{"idempotency_key":"550e8400-e29b-41d4-a716-446655440000","amount":100,"currency":"USD"}`,
			`{"charged":100}`, recAt)
		mm := stageFilledDynamicMM(t, "tc-idem-amount", []*models.Mock{m}, recAt)

		// Counter-row: fresh idempotency_key PLUS changed amount (100 -> 250) MUST be refused.
		stBad, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "pay.local", "/v1/charge", "application/json",
			`{"idempotency_key":"7c9e6679-7425-40de-944b-e07fc1f90ae7","amount":250,"currency":"USD"}`, nil))
		if stBad == http.StatusOK {
			t.Fatalf("changed amount (100 -> 250) alongside fresh idempotency_key must be refused, got 200")
		}

		// Same amount with fresh idempotency_key succeeds.
		stOK, bOK, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "pay.local", "/v1/charge", "application/json",
			`{"idempotency_key":"7c9e6679-7425-40de-944b-e07fc1f90ae7","amount":100,"currency":"USD"}`, nil))
		if stOK != http.StatusOK || bOK != `{"charged":100}` {
			t.Fatalf("fresh idempotency_key with equal amount: status=%d body=%q, want 200", stOK, bOK)
		}
	})

	t.Run("signed_query_x_amz_date_and_signature_served_while_lone_sig_or_business_diff_refused", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		recDate := recAt.Format("20060102T150405Z")
		liveDate := t0.Format("20060102T150405Z")
		recSig := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		liveSig := "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"

		recURL := fmt.Sprintf("/bucket/report.csv?X-Amz-Date=%s&X-Amz-Signature=%s&tenant=acme", recDate, recSig)
		m := makeDynHTTPMock("signed-q", http.MethodGet, "s3.local", recURL, "", "", `{"rows":42}`, recAt)
		mm := stageFilledDynamicMM(t, "tc-signed-q", []*models.Mock{m}, recAt)

		// Changed business query param alongside valid signed query MUST be refused.
		badURL := fmt.Sprintf("/bucket/report.csv?X-Amz-Date=%s&X-Amz-Signature=%s&tenant=other", liveDate, liveSig)
		stBad, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "s3.local", badURL, "", "", nil))
		if stBad == http.StatusOK {
			t.Fatalf("signed query with changed tenant param must be refused, got 200")
		}

		// Valid signed query (X-Amz-Date + X-Amz-Signature) with identical business param succeeds.
		okURL := fmt.Sprintf("/bucket/report.csv?X-Amz-Date=%s&X-Amz-Signature=%s&tenant=acme", liveDate, liveSig)
		stOK, bOK, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "s3.local", okURL, "", "", nil))
		if stOK != http.StatusOK || bOK != `{"rows":42}` {
			t.Fatalf("valid signed query: status=%d body=%q, want 200", stOK, bOK)
		}

		// Lone X-Amz-Signature without X-Amz-Date / X-Amz-Credential must be refused.
		mLone := makeDynHTTPMock("lone-sig", http.MethodGet, "s3.local", "/bucket/report.csv?X-Amz-Signature="+recSig, "", "", `{"rows":1}`, recAt)
		mmLone := stageFilledDynamicMM(t, "tc-lone-sig", []*models.Mock{mLone}, recAt)
		stLone, _, _ := sendDynamicRawHTTP(t, h, mmLone, makeRawReq(http.MethodGet, "s3.local", "/bucket/report.csv?X-Amz-Signature="+liveSig, "", "", nil))
		if stLone == http.StatusOK {
			t.Fatalf("lone X-Amz-Signature without signing date/credential must be refused, got 200")
		}
	})

	t.Run("id_from_earlier_server_answer_changed_is_refused_and_echoed_is_served", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		const serverUUID = "3f8a1c42-9c2d-4b7e-8a51-6d4e2f90a1b2"
		const wrongUUID = "7e4c9b18-2a9b-4d1f-9c83-5b7a1e30c4d5"

		m1 := makeDynHTTPMock("fetch-session", http.MethodGet, "auth.local", "/v1/session", "", "",
			fmt.Sprintf(`{"session_id":%q}`, serverUUID), recAt)
		m2 := makeDynHTTPMock("use-session", http.MethodPost, "orders.local", "/v1/orders", "application/json",
			fmt.Sprintf(`{"session_id":%q,"amount":50}`, serverUUID), `{"ok":true}`, recAt.Add(time.Second))
		mm := stageFilledDynamicMM(t, "tc-known-from-answer", []*models.Mock{m1, m2}, recAt)

		// Sending a DIFFERENT UUID where recorded value came from Call 1's response MUST be refused.
		stBad, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "orders.local", "/v1/orders", "application/json",
			fmt.Sprintf(`{"session_id":%q,"amount":50}`, wrongUUID), nil))
		if stBad == http.StatusOK {
			t.Fatalf("changing a UUID that originated from an earlier recorded response must be refused, got 200")
		}

		// Echoing the exact server-minted UUID succeeds.
		stOK, bOK, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "orders.local", "/v1/orders", "application/json",
			fmt.Sprintf(`{"session_id":%q,"amount":50}`, serverUUID), nil))
		if stOK != http.StatusOK || bOK != `{"ok":true}` {
			t.Fatalf("echoing server-minted UUID: status=%d body=%q, want 200", stOK, bOK)
		}
	})
}

func TestStrictHTTP_DynamicVal_AllFiveBodyFormatsAndUnclearRule(t *testing.T) {
	t0 := time.Now().UTC().Truncate(time.Second)
	recAt := t0.Add(-5 * time.Minute)
	const recUUID = "550e8400-e29b-41d4-a716-446655440000"
	const liveUUID = "7c9e6679-7425-40de-944b-e07fc1f90ae7"

	t.Run("form_urlencoded_body_dynamic_accepted_and_business_refused", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		m := makeDynHTTPMock("form-1", http.MethodPost, "api.local", "/v1/form", "application/x-www-form-urlencoded",
			"amount=42&request_id="+recUUID, `{"ok":true}`, recAt)
		mm := stageFilledDynamicMM(t, "tc-form", []*models.Mock{m}, recAt)

		stBad, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/form", "application/x-www-form-urlencoded",
			"amount=99&request_id="+liveUUID, nil))
		if stBad == http.StatusOK {
			t.Fatalf("form body with changed amount must be refused, got 200")
		}
		stOK, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/form", "application/x-www-form-urlencoded",
			"amount=42&request_id="+liveUUID, nil))
		if stOK != http.StatusOK {
			t.Fatalf("form body with fresh UUID: status=%d, want 200", stOK)
		}
	})

	t.Run("xml_body_dynamic_element_and_attr_accepted_and_business_refused", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		recXML := fmt.Sprintf(`<Order id=%q><Timestamp>%s</Timestamp><Amount>100</Amount></Order>`, recUUID, recAt.Format(time.RFC3339))
		liveXMLOK := fmt.Sprintf(`<Order id=%q><Timestamp>%s</Timestamp><Amount>100</Amount></Order>`, liveUUID, t0.Format(time.RFC3339))
		liveXMLBad := fmt.Sprintf(`<Order id=%q><Timestamp>%s</Timestamp><Amount>250</Amount></Order>`, liveUUID, t0.Format(time.RFC3339))

		m := makeDynHTTPMock("xml-1", http.MethodPost, "soap.local", "/v1/xml", "application/xml", recXML, `<Ack>ok</Ack>`, recAt)
		mm := stageFilledDynamicMM(t, "tc-xml", []*models.Mock{m}, recAt)

		stBad, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "soap.local", "/v1/xml", "application/xml", liveXMLBad, nil))
		if stBad == http.StatusOK {
			t.Fatalf("XML body with changed Amount must be refused, got 200")
		}
		stOK, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "soap.local", "/v1/xml", "application/xml", liveXMLOK, nil))
		if stOK != http.StatusOK {
			t.Fatalf("XML body with fresh UUID attr + timestamp: status=%d, want 200", stOK)
		}
	})

	t.Run("multipart_body_dynamic_json_part_and_filename_accepted_and_business_refused", func(t *testing.T) {
		buildMP := func(boundary, uuid, amount string) (string, string) {
			var buf bytes.Buffer
			mw := multipart.NewWriter(&buf)
			_ = mw.SetBoundary(boundary)
			h1 := make(textproto.MIMEHeader)
			h1.Set("Content-Disposition", `form-data; name="meta"`)
			h1.Set("Content-Type", "application/json")
			p1, _ := mw.CreatePart(h1)
			_, _ = fmt.Fprintf(p1, `{"request_id":%q,"amount":%s}`, uuid, amount)
			h2 := make(textproto.MIMEHeader)
			h2.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s.txt"`, uuid))
			h2.Set("Content-Type", "text/plain")
			p2, _ := mw.CreatePart(h2)
			_, _ = p2.Write([]byte("payload-v1"))
			_ = mw.Close()
			return "multipart/form-data; boundary=" + boundary, buf.String()
		}

		recCT, recBody := buildMP("bound-rec", recUUID, "100")
		liveOKCT, liveOKBody := buildMP("bound-live-1", liveUUID, "100")
		liveBadCT, liveBadBody := buildMP("bound-live-2", liveUUID, "999")

		h := httpint.New(zap.NewNop())
		m := makeDynHTTPMock("mp-1", http.MethodPost, "upload.local", "/v1/upload", recCT, recBody, `{"uploaded":true}`, recAt)
		mm := stageFilledDynamicMM(t, "tc-mp", []*models.Mock{m}, recAt)

		stBad, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "upload.local", "/v1/upload", liveBadCT, liveBadBody, nil))
		if stBad == http.StatusOK {
			t.Fatalf("multipart body with changed amount must be refused, got 200")
		}
		stOK, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "upload.local", "/v1/upload", liveOKCT, liveOKBody, nil))
		if stOK != http.StatusOK {
			t.Fatalf("multipart body with fresh UUID JSON part + filename: status=%d, want 200", stOK)
		}
	})

	t.Run("plain_text_body_dynamic_uuid_token_accepted_and_unclear_served", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		h := httpint.New(zap.New(core))
		m1 := makeDynHTTPMock("txt-1", http.MethodPost, "mail.local", "/v1/send", "text/plain",
			"Confirm order 42 with token "+recUUID+".", `{"sent":1}`, recAt)
		m2 := makeDynHTTPMock("txt-2", http.MethodPost, "mail.local", "/v1/send", "text/plain",
			"Confirm order 42 with token "+recUUID+".", `{"sent":2}`, recAt.Add(time.Millisecond))
		mm := stageFilledDynamicMM(t, "tc-txt", []*models.Mock{m1, m2}, recAt)

		// Whole multi-token text called Unclear by dynamicval stays Unclear (served, one notice).
		stUnclear, bUnclear, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "mail.local", "/v1/send", "text/plain",
			"Confirm order 99 with token "+liveUUID+".", nil))
		if stUnclear != http.StatusOK || bUnclear != `{"sent":1}` {
			t.Fatalf("plain text judged unclear by dynamicval must be served with notice: status=%d body=%q", stUnclear, bUnclear)
		}
		if logs.Len() == 0 {
			t.Fatalf("expected unclear notice log when serving unclear plain text")
		}
		stOK, bOK, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "mail.local", "/v1/send", "text/plain",
			"Confirm order 42 with token "+liveUUID+".", nil))
		if stOK != http.StatusOK || bOK != `{"sent":2}` {
			t.Fatalf("plain text with fresh UUID token: status=%d body=%q", stOK, bOK)
		}
	})

	t.Run("unclear_bcrypt_hash_lookalikes_served_in_recorded_order_with_one_notice_and_business_diff_refused", func(t *testing.T) {
		const hashRec1 = "$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy"
		const hashRec2 = "$2a$10$7EqJtq98hPqEX7fNZaFWoOHi6M1y8dG/jK8pD2oB9h0lK4g6W8a7C"
		const hashLive1 = "$2a$10$abcdefghijklmnopqrstuv1234567890ABCDEFGHIJKLMNOPQRSTU"
		const hashLive2 = "$2a$10$zzzzzzzzzzzzzzzzzzzzzz9876543210ZYXWVUTSRQPONMLKJIHGF"

		// Two unused recordings differing only at an UNCLEAR bcrypt hash are
		// served in recorded order (A then B) with 1 per-set notice, while a
		// changed business field (user: alice -> bob) is still refused.
		core, logs := observer.New(zap.InfoLevel)
		h := httpint.New(zap.New(core))
		mA := makeDynHTTPMock("bcrypt-a", http.MethodPost, "auth.local", "/v1/users", "application/json",
			fmt.Sprintf(`{"user":"alice","pw_hash":%q}`, hashRec1), `{"saved":"A"}`, recAt)
		mB := makeDynHTTPMock("bcrypt-b", http.MethodPost, "auth.local", "/v1/users", "application/json",
			fmt.Sprintf(`{"user":"alice","pw_hash":%q}`, hashRec2), `{"saved":"B"}`, recAt.Add(time.Second))
		mmTwo := stageFilledDynamicMM(t, "tc-unclear-lookalikes", []*models.Mock{mA, mB}, recAt)

		stBad, _, _ := sendDynamicRawHTTP(t, h, mmTwo, makeRawReq(http.MethodPost, "auth.local", "/v1/users", "application/json",
			fmt.Sprintf(`{"user":"bob","pw_hash":%q}`, hashLive1), nil))
		if stBad == http.StatusOK {
			t.Fatalf("changed business user alongside unclear bcrypt hash must be refused, got 200")
		}

		st1, b1, _ := sendDynamicRawHTTP(t, h, mmTwo, makeRawReq(http.MethodPost, "auth.local", "/v1/users", "application/json",
			fmt.Sprintf(`{"user":"alice","pw_hash":%q}`, hashLive1), nil))
		if st1 != http.StatusOK || b1 != `{"saved":"A"}` {
			t.Fatalf("first unclear look-alike: status=%d body=%q, want 200 A", st1, b1)
		}
		st2, b2, _ := sendDynamicRawHTTP(t, h, mmTwo, makeRawReq(http.MethodPost, "auth.local", "/v1/users", "application/json",
			fmt.Sprintf(`{"user":"alice","pw_hash":%q}`, hashLive2), nil))
		if st2 != http.StatusOK || b2 != `{"saved":"B"}` {
			t.Fatalf("second unclear look-alike: status=%d body=%q, want 200 B", st2, b2)
		}
		if n := len(logs.FilterMessage("HTTP replay notice: served recording on unclear dynamic request value (reported once per set; values omitted)").All()); n != 1 {
			t.Fatalf("expected exactly 1 unclear per-set notice across 2 look-alikes, got %d", n)
		}
	})

	t.Run("bound_pair_wins_over_recorded_order_in_same_test", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		const recOther = "11111111-2222-4333-8444-555555555555"
		const recMine = "550e8400-e29b-41d4-a716-446655440000"
		const liveMine = "7c9e6679-7425-40de-944b-e07fc1f90ae7"

		mPut := makeDynHTTPMock("bind-put", http.MethodPut, "s3.local", "/s3/"+recMine+".txt", "text/plain", "x", `{"put":"ok"}`, recAt)
		// recOther appears BEFORE recMine in recorded order on GET, yet recMine
		// is already bound to liveMine from PUT -> GET liveMine MUST pick recMine!
		mGetOther := makeDynHTTPMock("bind-get-other", http.MethodGet, "s3.local", "/s3/"+recOther+".txt", "", "", `{"which":"other"}`, recAt.Add(time.Second))
		mGetMine := makeDynHTTPMock("bind-get-mine", http.MethodGet, "s3.local", "/s3/"+recMine+".txt", "", "", `{"which":"mine"}`, recAt.Add(2*time.Second))
		mm := stageFilledDynamicMM(t, "tc-bound-wins", []*models.Mock{mPut, mGetOther, mGetMine}, recAt)

		stPut, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPut, "s3.local", "/s3/"+liveMine+".txt", "text/plain", "x", nil))
		if stPut != http.StatusOK {
			t.Fatalf("PUT failed: status=%d", stPut)
		}
		stGet, bGet, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "s3.local", "/s3/"+liveMine+".txt", "", "", nil))
		if stGet != http.StatusOK || bGet != `{"which":"mine"}` {
			t.Fatalf("bound pair must beat earlier recorded order: status=%d body=%q, want mine", stGet, bGet)
		}
	})
}

func TestStrictHTTP_DynamicVal_TwoHostsTwoUsersTwoProcessesAndRestage(t *testing.T) {
	t0 := time.Now().UTC().Truncate(time.Second)
	recAt := t0.Add(-5 * time.Minute)
	const recUUID = "550e8400-e29b-41d4-a716-446655440000"
	const recUUID2 = "6ba7b810-9dad-41d1-80b4-00c04fd430c8"
	const liveUUID = "7c9e6679-7425-40de-944b-e07fc1f90ae7"
	const liveUUID2 = "f47ac10b-58cc-4372-a567-0e02b2c3d479"

	t.Run("two_hosts_and_two_tokens_rank_right_recording", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		mHostA := makeDynHTTPMock("host-a-alice", http.MethodPost, "api-a.local", "/v1/submit", "application/json",
			fmt.Sprintf(`{"request_id":%q,"item":"book"}`, recUUID), `{"host":"A","user":"alice"}`, recAt)
		mHostA.Spec.HTTPReq.Header["Authorization"] = "Bearer tok-alice"
		mHostB := makeDynHTTPMock("host-b-bob", http.MethodPost, "api-b.local", "/v1/submit", "application/json",
			fmt.Sprintf(`{"request_id":%q,"item":"book"}`, recUUID), `{"host":"B","user":"bob"}`, recAt.Add(time.Second))
		mHostB.Spec.HTTPReq.Header["Authorization"] = "Bearer tok-bob"
		mm := stageFilledDynamicMM(t, "tc-two-hosts", []*models.Mock{mHostA, mHostB}, recAt)

		body := fmt.Sprintf(`{"request_id":%q,"item":"book"}`, liveUUID)
		stB, bB, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api-b.local", "/v1/submit", "application/json", body, map[string]string{"Authorization": "Bearer tok-bob"}))
		if stB != http.StatusOK || bB != `{"host":"B","user":"bob"}` {
			t.Fatalf("Host B + Bob token: status=%d body=%q, want B/bob", stB, bB)
		}
		stA, bA, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api-a.local", "/v1/submit", "application/json", body, map[string]string{"Authorization": "Bearer tok-alice"}))
		if stA != http.StatusOK || bA != `{"host":"A","user":"alice"}` {
			t.Fatalf("Host A + Alice token: status=%d body=%q, want A/alice", stA, bA)
		}
	})

	t.Run("two_processes_scoped_mock_replay_both_orders_never_mix", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		for _, order := range [][]string{{"svc1", "svc2"}, {"svc2", "svc1"}} {
			mm := NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			m1 := makeDynHTTPMock("svc1-m1", http.MethodPost, "api.local", "/v1/work", "application/json",
				fmt.Sprintf(`{"request_id":%q,"item":"x"}`, recUUID), `{"svc":"svc1"}`, recAt)
			m2 := makeDynHTTPMock("svc2-m1", http.MethodPost, "api.local", "/v1/work", "application/json",
				fmt.Sprintf(`{"request_id":%q,"item":"x"}`, recUUID), `{"svc":"svc2"}`, recAt.Add(time.Second))
			allScoped := []*models.Mock{m1, m2}
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, m := range allScoped {
					mc := m
					if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
						break
					}
				}
				return nil
			})
			mm.SetMocksWithWindow(allScoped, nil, recAt.Add(-time.Second), recAt.Add(time.Hour))
			p := &Proxy{logger: zap.NewNop()}
			p.setMockManager(mm)
			p.SetExactMatching(true)
			// Arm mock-replay session explicitly on the store because
			// scopedMockDb auto-arms it only under KEPLOY_PROVEN=1.
			mm.SetMockReplaySession(true)
			p.SetMappedUniverse([]string{"svc1-m1", "svc2-m1"})
			const pid1, pid2 uint32 = 3001, 3002
			p.SetWorkerScope(pid1, []string{"svc1-m1"})
			p.SetWorkerScope(pid2, []string{"svc2-m1"})
			v1 := &scopedMockDb{MockMemDb: mm, src: p, chain: []uint32{pid1}}
			v2 := &scopedMockDb{MockMemDb: mm, src: p, chain: []uint32{pid2}}
			views := map[string]integrations.MockMemDb{"svc1": v1, "svc2": v2}
			for _, who := range order {
				// Under `keploy mock replay` (scoped worker view), unlearned
				// UUID drift must be refused while exact recorded calls stay
				// isolated per worker in both orders.
				stDrift, _, _ := sendDynamicRawHTTP(t, h, views[who], makeRawReq(http.MethodPost, "api.local", "/v1/work", "application/json",
					fmt.Sprintf(`{"request_id":%q,"item":"x"}`, liveUUID), nil))
				if stDrift == http.StatusOK {
					t.Fatalf("order=%v caller=%s: unlearned UUID drift in mock replay returned 200, want refusal", order, who)
				}
				st, b, _ := sendDynamicRawHTTP(t, h, views[who], makeRawReq(http.MethodPost, "api.local", "/v1/work", "application/json",
					fmt.Sprintf(`{"request_id":%q,"item":"x"}`, recUUID), nil))
				want := fmt.Sprintf(`{"svc":%q}`, who)
				if st != http.StatusOK || b != want {
					t.Fatalf("order=%v caller=%s: status=%d body=%q, want 200 %q", order, who, st, b, want)
				}
			}
		}
	})

	t.Run("per_test_bindings_reset_across_tests_and_restage", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		const liveUUID1 = "7c9e6679-7425-40de-944b-e07fc1f90ae7"
		const liveUUID2 = "f47ac10b-58cc-4372-a567-0e02b2c3d479"

		m1 := makeDynHTTPMock("t1-put", http.MethodPut, "s3.local", "/s3/"+recUUID+".txt", "text/plain", "a", `{"ok":1}`, recAt)
		m2 := makeDynHTTPMock("t2-put", http.MethodPut, "s3.local", "/s3/"+recUUID+".txt", "text/plain", "a", `{"ok":2}`, recAt.Add(time.Second))
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		all := []*models.Mock{m1, m2}
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(all, nil, models.BaseTime, recAt.Add(time.Hour))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: recAt.Add(-time.Second), End: recAt.Add(time.Hour)},
			{TestCase: "tc-2", Start: recAt.Add(-time.Second), End: recAt.Add(time.Hour)},
		})

		// Test 1 binds recUUID -> liveUUID1.
		mm.ServeExactTest("tc-1", []*models.Mock{m1})
		st1, b1, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPut, "s3.local", "/s3/"+liveUUID1+".txt", "text/plain", "a", nil))
		if st1 != http.StatusOK || b1 != `{"ok":1}` {
			t.Fatalf("test 1 PUT: status=%d body=%q, want 200", st1, b1)
		}

		// Test 2 opens with a new staging generation -> recUUID may bind fresh to liveUUID2 without conflict.
		mm.ServeExactTest("tc-2", []*models.Mock{m2})
		st2, b2, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPut, "s3.local", "/s3/"+liveUUID2+".txt", "text/plain", "a", nil))
		if st2 != http.StatusOK || b2 != `{"ok":2}` {
			t.Fatalf("test 2 PUT with fresh UUID must not conflict with test 1 binding: status=%d body=%q", st2, b2)
		}
	})

	t.Run("oversized_and_undecoded_bodies_treated_as_unclear_lookalikes", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		h := httpint.New(zap.New(core))

		// Undecoded bodies: two unused recordings differing only in undecoded
		// bytes are served in recorded order with one notice per set.
		u1 := makeDynHTTPMock("undec-1", http.MethodPost, "api.local", "/v1/blob", "application/json", "", `{"seq":1}`, recAt)
		u1.Spec.HTTPReq.BodyUndecoded = true
		u1.Spec.HTTPReq.BodyRaw = []byte("opaque-compressed-payload-1")
		u2 := makeDynHTTPMock("undec-2", http.MethodPost, "api.local", "/v1/blob", "application/json", "", `{"seq":2}`, recAt.Add(time.Second))
		u2.Spec.HTTPReq.BodyUndecoded = true
		u2.Spec.HTTPReq.BodyRaw = []byte("opaque-compressed-payload-2")

		// Oversized JSON (> 1 MiB) still evaluates already-decoded JSON diffs
		// strictly: equal bytes or fresh UUID are served, while a changed
		// business field is refused.
		bigPad := strings.Repeat("x", (1<<20)+64)
		oJSONEq := makeDynHTTPMock("over-json-eq", http.MethodPost, "api.local", "/v1/bulk-json", "application/json",
			fmt.Sprintf(`{"pad":%q,"request_id":%q,"amount":100}`, bigPad, recUUID), `{"bulk":"json-eq"}`, recAt.Add(2*time.Second))
		oJSONDyn := makeDynHTTPMock("over-json-dyn", http.MethodPost, "api.local", "/v1/bulk-json", "application/json",
			fmt.Sprintf(`{"pad":%q,"request_id":%q,"amount":200}`, bigPad, recUUID2),
			fmt.Sprintf(`{"bulk":"json-dyn","echo":%q}`, recUUID2), recAt.Add(3*time.Second))

		// Oversized XML (> 1 MiB) now streams token-by-token so a changed
		// business element is refused while equal bytes or a fresh UUID match.
		oXMLEq := makeDynHTTPMock("over-xml-eq", http.MethodPost, "api.local", "/v1/bulk-xml", "application/xml",
			fmt.Sprintf(`<bulk><pad>%s</pad><request_id>%s</request_id><seq>100</seq></bulk>`, bigPad, recUUID),
			`{"xml":"eq"}`, recAt.Add(4*time.Second))
		oXMLDyn := makeDynHTTPMock("over-xml-dyn", http.MethodPost, "api.local", "/v1/bulk-xml", "application/xml",
			fmt.Sprintf(`<bulk><pad>%s</pad><request_id>%s</request_id><seq>200</seq></bulk>`, bigPad, recUUID2),
			fmt.Sprintf(`{"xml":"dyn","echo":%q}`, recUUID2), recAt.Add(5*time.Second))

		// Oversized single-line plain text (> 1 MiB dynamic comparison cap):
		// equal served exact, differing served as unclear look-alikes in
		// recorded order, different path refused.
		oTxtEq := makeDynHTTPMock("over-txt-eq", http.MethodPost, "api.local", "/v1/bulk-text", "text/plain",
			bigPad+"-eq", `{"txt":"eq"}`, recAt.Add(6*time.Second))
		oTxt1 := makeDynHTTPMock("over-txt-1", http.MethodPost, "api.local", "/v1/bulk-text", "text/plain",
			bigPad+"-1", `{"txt":1}`, recAt.Add(7*time.Second))
		oTxt2 := makeDynHTTPMock("over-txt-2", http.MethodPost, "api.local", "/v1/bulk-text", "text/plain",
			bigPad+"-2", `{"txt":2}`, recAt.Add(8*time.Second))

		mm := stageFilledDynamicMM(t, "tc-unclear-blob", []*models.Mock{u1, u2, oJSONEq, oJSONDyn, oXMLEq, oXMLDyn, oTxtEq, oTxt1, oTxt2}, recAt)

		st1, b1, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/blob", "application/json", "opaque-compressed-live-1", nil))
		if st1 != http.StatusOK || b1 != `{"seq":1}` {
			t.Fatalf("undecoded call 1: status=%d body=%q, want 200 seq=1", st1, b1)
		}
		st2, b2, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/blob", "application/json", "opaque-compressed-live-2", nil))
		if st2 != http.StatusOK || b2 != `{"seq":2}` {
			t.Fatalf("undecoded call 2: status=%d body=%q, want 200 seq=2", st2, b2)
		}
		// > 1 MiB JSON: changed business amount must be REFUSED.
		stJBad, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/bulk-json", "application/json",
			fmt.Sprintf(`{"pad":%q,"request_id":%q,"amount":999}`, bigPad, liveUUID), nil))
		if stJBad == http.StatusOK {
			t.Fatalf("oversized JSON with changed business amount must be refused, got 200")
		}
		// > 1 MiB JSON: equal bytes served exact, fresh UUID served & echoed.
		stJEq, bJEq, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/bulk-json", "application/json",
			fmt.Sprintf(`{"pad":%q,"request_id":%q,"amount":100}`, bigPad, recUUID), nil))
		if stJEq != http.StatusOK || bJEq != `{"bulk":"json-eq"}` {
			t.Fatalf("oversized JSON equal: status=%d body=%q", stJEq, bJEq)
		}
		stJDyn, bJDyn, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/bulk-json", "application/json",
			fmt.Sprintf(`{"pad":%q,"request_id":%q,"amount":200}`, bigPad, liveUUID2), nil))
		wantJDyn := fmt.Sprintf(`{"bulk":"json-dyn","echo":%q}`, liveUUID2)
		if stJDyn != http.StatusOK || bJDyn != wantJDyn {
			t.Fatalf("oversized JSON fresh UUID: status=%d body=%q, want %q", stJDyn, bJDyn, wantJDyn)
		}
		// > 1 MiB XML: changed business field refused, equal served exact, fresh UUID served & echoed.
		stXBad, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/bulk-xml", "application/xml",
			fmt.Sprintf(`<bulk><pad>%s</pad><request_id>%s</request_id><seq>999</seq></bulk>`, bigPad, liveUUID), nil))
		if stXBad == http.StatusOK {
			t.Fatalf("oversized XML with changed business field must be refused, got 200")
		}
		stXEq, bXEq, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/bulk-xml", "application/xml",
			fmt.Sprintf(`<bulk><pad>%s</pad><request_id>%s</request_id><seq>100</seq></bulk>`, bigPad, recUUID), nil))
		if stXEq != http.StatusOK || bXEq != `{"xml":"eq"}` {
			t.Fatalf("oversized XML equal: status=%d body=%q", stXEq, bXEq)
		}
		stXDyn, bXDyn, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/bulk-xml", "application/xml",
			fmt.Sprintf(`<bulk><pad>%s</pad><request_id>%s</request_id><seq>200</seq></bulk>`, bigPad, liveUUID2), nil))
		wantXDyn := fmt.Sprintf(`{"xml":"dyn","echo":%q}`, liveUUID2)
		if stXDyn != http.StatusOK || bXDyn != wantXDyn {
			t.Fatalf("oversized XML fresh UUID: status=%d body=%q, want %q", stXDyn, bXDyn, wantXDyn)
		}
		// > 1 MiB single-line plain text: equal served exact, differing served as unclear look-alikes, different path refused.
		stTEq, bTEq, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/bulk-text", "text/plain",
			bigPad+"-eq", nil))
		if stTEq != http.StatusOK || bTEq != `{"txt":"eq"}` {
			t.Fatalf("oversized text equal: status=%d body=%q", stTEq, bTEq)
		}
		stT1, bT1, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/bulk-text", "text/plain",
			bigPad+"-live1", nil))
		if stT1 != http.StatusOK || bT1 != `{"txt":1}` {
			t.Fatalf("oversized text unclear 1: status=%d body=%q, want 200 txt=1", stT1, bT1)
		}
		stT2, bT2, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/bulk-text", "text/plain",
			bigPad+"-live2", nil))
		if stT2 != http.StatusOK || bT2 != `{"txt":2}` {
			t.Fatalf("oversized text unclear 2: status=%d body=%q, want 200 txt=2", stT2, bT2)
		}
		stBad, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/other-bulk", "text/plain",
			bigPad+"-live3", nil))
		if stBad == http.StatusOK {
			t.Fatalf("oversized body on different path must be refused, got 200")
		}
		unclearNotices := 0
		for _, entry := range logs.All() {
			if strings.Contains(entry.Message, "unclear dynamic request value") {
				unclearNotices++
			}
		}
		if unclearNotices != 2 {
			t.Fatalf("expected 2 route-scoped unclear notices across distinct undecoded and oversized routes, got %d", unclearNotices)
		}
	})

	t.Run("ahead_and_background_recordings_never_use_dynamicval", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		mPing := makeDynHTTPMock("tc1-ping", http.MethodGet, "api.local", "/ping", "", "", `{"pong":true}`, recAt)
		mAhead := makeDynHTTPMock("tc2-order", http.MethodPost, "api.local", "/v1/orders", "application/json",
			fmt.Sprintf(`{"request_id":%q,"amount":50}`, recUUID), `{"order":"from-ahead"}`, recAt.Add(10*time.Second))
		mBg := makeDynHTTPMock("bg-health", http.MethodPost, "api.local", "/v1/bg-sync", "application/json",
			fmt.Sprintf(`{"request_id":%q,"scope":"bg"}`, recUUID), `{"bg":true}`, recAt.Add(-10*time.Second))

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		all := []*models.Mock{mPing, mAhead, mBg}
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					break
				}
			}
			return nil
		})
		mBg.TestModeInfo.Lifetime = models.LifetimeSession
		mm.SetMocksWithWindow([]*models.Mock{mPing, mAhead}, []*models.Mock{mBg}, models.BaseTime, recAt.Add(time.Hour))
		mm.SeedBackgroundRecordings([]models.BackgroundRecording{{Mock: mBg, Startup: false}})
		mm.ServeExactBackground(models.RecordedWithS12Routing, []string{"bg-health"}, nil)
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: recAt.Add(-time.Second), End: recAt.Add(5 * time.Second)},
			{TestCase: "tc-2", Start: recAt.Add(8 * time.Second), End: recAt.Add(20 * time.Second)},
		})
		mm.ServeExactTest("tc-1", []*models.Mock{mPing})

		// Ahead recording (tc-2) must never be matched by dynamicval during tc-1.
		stAhead, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/orders", "application/json",
			fmt.Sprintf(`{"request_id":%q,"amount":50}`, liveUUID), nil))
		if stAhead == http.StatusOK {
			t.Fatalf("ahead recording from another test must never match via dynamicval, got 200")
		}
		// Background/outside-test recording must never match via dynamicval,
		// while an exact call to the same background recording IS served (premise check).
		stBg, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/bg-sync", "application/json",
			fmt.Sprintf(`{"request_id":%q,"scope":"bg"}`, liveUUID), nil))
		if stBg == http.StatusOK {
			t.Fatalf("background/config recording must never match via dynamicval, got 200")
		}
		stBgExact, bBgExact, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/bg-sync", "application/json",
			fmt.Sprintf(`{"request_id":%q,"scope":"bg"}`, recUUID), nil))
		if stBgExact != http.StatusOK || bBgExact != `{"bg":true}` {
			t.Fatalf("exact call to background recording must be served (premise check): status=%d body=%q", stBgExact, bBgExact)
		}
	})

	t.Run("hundred_sequential_dynamic_calls_fast_and_single_notice", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		h := httpint.New(zap.New(core))
		const count = 100
		mocks := make([]*models.Mock, count)
		for i := 0; i < count; i++ {
			rID := fmt.Sprintf("3f8a%04x-9c2d-4b7e-8a51-6d4e2f90%04x", i+1, i*17+3)
			rTS := recAt.Add(time.Duration(i) * time.Millisecond).Format(time.RFC3339)
			mocks[i] = makeDynHTTPMock(
				fmt.Sprintf("seq-order-%03d", i),
				http.MethodPost, "api.local", "/v1/orders", "application/json",
				fmt.Sprintf(`{"request_id":%q,"ts":%q,"amount":42}`, rID, rTS),
				fmt.Sprintf(`{"idx":%d,"echo":%q}`, i, rID),
				recAt.Add(time.Duration(i)*time.Millisecond),
			)
		}
		mm := stageFilledDynamicMM(t, "tc-seq-100", mocks, recAt)
		nowBase := time.Now().UTC().Truncate(time.Second)
		for i := 0; i < count; i++ {
			lID := fmt.Sprintf("7e4c%04x-2a9b-4d1f-9c83-5b7a1e30%04x", i+1, i*29+7)
			lTS := nowBase.Format(time.RFC3339)
			st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/orders", "application/json",
				fmt.Sprintf(`{"request_id":%q,"ts":%q,"amount":42}`, lID, lTS), nil))
			want := fmt.Sprintf(`{"idx":%d,"echo":%q}`, i, lID)
			if st != http.StatusOK || b != want {
				t.Fatalf("call %d: status=%d body=%q, want 200 %q", i, st, b, want)
			}
		}
		notices := 0
		for _, entry := range logs.All() {
			if strings.Contains(entry.Message, "app-minted dynamic request values") {
				notices++
			}
		}
		if notices != 1 {
			t.Fatalf("expected exactly 1 app-minted notice across %d calls, got %d", count, notices)
		}
	})

	t.Run("prisma_cuid_twice_and_json_array_with_new_uuids", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		h := httpint.New(zap.New(core))

		// Prisma cuid() twice in one test: served in recorded order with one
		// notice, while a changed business field is refused.
		c1 := makeDynHTTPMock("cuid-1", http.MethodPost, "api.local", "/v1/records", "application/json",
			`{"id":"cm4x9a1b200001234abcd5678","kind":"invoice"}`, `{"cuid_seq":1}`, recAt)
		c2 := makeDynHTTPMock("cuid-2", http.MethodPost, "api.local", "/v1/records", "application/json",
			`{"id":"cm4x9a1b200001234efgh9012","kind":"invoice"}`, `{"cuid_seq":2}`, recAt.Add(time.Second))

		// JSON array containing new RFC4122 UUIDs: served & echoed, while a
		// changed sibling business field is refused.
		const rU1 = "11a2b3c4-d5e6-4f7a-8b9c-0d1e2f3a4b5c"
		const rU2 = "22b3c4d5-e6f7-4a8b-9c0d-1e2f3a4b5c6d"
		const lU1 = "33c4d5e6-f7a8-4b9c-8d1e-2f3a4b5c6d7e"
		const lU2 = "44d5e6f7-a8b9-4c0d-9e2f-3a4b5c6d7e8f"
		mArr := makeDynHTTPMock("arr-uuid", http.MethodPost, "api.local", "/v1/batch", "application/json",
			fmt.Sprintf(`{"ids":[%q,%q],"action":"dispatch"}`, rU1, rU2),
			fmt.Sprintf(`{"dispatched":[%q,%q]}`, rU1, rU2), recAt.Add(2*time.Second))

		mm := stageFilledDynamicMM(t, "tc-cuid-arr", []*models.Mock{c1, c2, mArr}, recAt)

		stBadCuid, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/records", "application/json",
			`{"id":"cm4x9z9y800009876ijkl3456","kind":"refund"}`, nil))
		if stBadCuid == http.StatusOK {
			t.Fatalf("Prisma cuid() with changed kind must be refused, got 200")
		}
		stC1, bC1, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/records", "application/json",
			`{"id":"cm4x9z9y800009876ijkl3456","kind":"invoice"}`, nil))
		if stC1 != http.StatusOK || bC1 != `{"cuid_seq":1}` {
			t.Fatalf("Prisma cuid() call 1: status=%d body=%q, want 200 cuid_seq=1", stC1, bC1)
		}
		stC2, bC2, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/records", "application/json",
			`{"id":"cm4x9z9y800009876mnop7890","kind":"invoice"}`, nil))
		if stC2 != http.StatusOK || bC2 != `{"cuid_seq":2}` {
			t.Fatalf("Prisma cuid() call 2: status=%d body=%q, want 200 cuid_seq=2", stC2, bC2)
		}

		stBadArr, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/batch", "application/json",
			fmt.Sprintf(`{"ids":[%q,%q],"action":"cancel"}`, lU1, lU2), nil))
		if stBadArr == http.StatusOK {
			t.Fatalf("JSON array with new UUIDs and changed action must be refused, got 200")
		}
		stArr, bArr, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/batch", "application/json",
			fmt.Sprintf(`{"ids":[%q,%q],"action":"dispatch"}`, lU1, lU2), nil))
		wantArr := fmt.Sprintf(`{"dispatched":[%q,%q]}`, lU1, lU2)
		if stArr != http.StatusOK || bArr != wantArr {
			t.Fatalf("JSON array with new UUIDs: status=%d body=%q, want 200 %q", stArr, bArr, wantArr)
		}
		totalDynNotices := 0
		for _, entry := range logs.All() {
			if strings.Contains(entry.Message, "unclear dynamic request value") {
				totalDynNotices++
			}
		}
		if totalDynNotices > 1 {
			t.Fatalf("expected at most 1 unclear notice per set across 2 cuid() calls, got %d", totalDynNotices)
		}
	})

	t.Run("query_binding_conflict_and_timestamp_no_echo", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		recTS := recAt.Format(time.RFC3339)
		liveTS := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)

		m1 := makeDynHTTPMock("q-bind-1", http.MethodGet, "api.local",
			fmt.Sprintf("/v1/items?req_id=%s&ts=%s", recUUID, recTS), "", "",
			fmt.Sprintf(`{"item":"first","id":%q,"recorded_ts":%q}`, recUUID, recTS), recAt)
		m2 := makeDynHTTPMock("q-bind-2", http.MethodGet, "api.local",
			fmt.Sprintf("/v1/items?req_id=%s&ts=%s", recUUID2, recTS), "", "",
			fmt.Sprintf(`{"item":"second","id":%q,"recorded_ts":%q}`, recUUID2, recTS), recAt.Add(time.Second))
		mFollow1 := makeDynHTTPMock("q-follow-1", http.MethodGet, "api.local",
			fmt.Sprintf("/v1/items/status?req_id=%s", recUUID), "", "",
			`{"status":"from-first"}`, recAt.Add(2*time.Second))
		mFollow2 := makeDynHTTPMock("q-follow-2", http.MethodGet, "api.local",
			fmt.Sprintf("/v1/items/status?req_id=%s", recUUID2), "", "",
			`{"status":"from-second"}`, recAt.Add(3*time.Second))

		mm := stageFilledDynamicMM(t, "tc-query-bind", []*models.Mock{m1, m2, mFollow1, mFollow2}, recAt)

		// First call binds recUUID -> liveUUID; query timestamp must NOT be echoed.
		st1, b1, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "api.local",
			fmt.Sprintf("/v1/items?req_id=%s&ts=%s", liveUUID, liveTS), "", "", nil))
		want1 := fmt.Sprintf(`{"item":"first","id":%q,"recorded_ts":%q}`, liveUUID, recTS)
		if st1 != http.StatusOK || b1 != want1 {
			t.Fatalf("query call 1: status=%d body=%q, want 200 %q", st1, b1, want1)
		}
		// Second call binds recUUID2 -> liveUUID2.
		st2, b2, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "api.local",
			fmt.Sprintf("/v1/items?req_id=%s&ts=%s", liveUUID2, liveTS), "", "", nil))
		want2 := fmt.Sprintf(`{"item":"second","id":%q,"recorded_ts":%q}`, liveUUID2, recTS)
		if st2 != http.StatusOK || b2 != want2 {
			t.Fatalf("query call 2: status=%d body=%q, want 200 %q", st2, b2, want2)
		}
		// Follow-up query carrying liveUUID2 must pick q-follow-2 (bound pair wins over recorded order!).
		stF2, bF2, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "api.local",
			fmt.Sprintf("/v1/items/status?req_id=%s", liveUUID2), "", "", nil))
		if stF2 != http.StatusOK || bF2 != `{"status":"from-second"}` {
			t.Fatalf("query follow-up bound-pair-wins: status=%d body=%q, want from-second", stF2, bF2)
		}
		// Conflicting query: only q-follow-1 (recUUID) remains, which is bound
		// to liveUUID -- sending a brand-new third UUID must be REFUSED.
		stConf, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "api.local",
			"/v1/items/status?req_id=99887766-5544-4332-8110-aabbccddeeff", "", "", nil))
		if stConf == http.StatusOK {
			t.Fatalf("conflicting query binding must be refused, got 200")
		}
	})

	t.Run("argon2_json_email_link_stringified_json_text_cap_and_stale_dates", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		h := httpint.New(zap.New(core))

		// Argon2 PHC password hash in JSON body: served as unclear, while
		// changing the sibling email is refused.
		mArgon := makeDynHTTPMock("argon-user", http.MethodPost, "api.local", "/v1/signup", "application/json",
			`{"email":"alice@example.com","hash":"$argon2id$v=19$m=65536,t=3,p=4$c29tZXNhbHQxMjM0$RdescudvJCsgt3ub+b+dWRWJTmaaJObG"}`,
			`{"created":true}`, recAt)

		// Email text inside a JSON field carrying a fresh verification link:
		// served when only the UUID in the URL changes, refused when prose changes.
		mEmail := makeDynHTTPMock("email-link", http.MethodPost, "api.local", "/v1/notify", "application/json",
			fmt.Sprintf(`{"to":"alice@example.com","message":"Verify your account at https://app.example/verify/%s today."}`, recUUID),
			`{"sent":true}`, recAt.Add(time.Second))

		// Stringified JSON carrying a fresh UUID + business amount: served when
		// only the UUID changes, refused when amount changes.
		mStrJSON := makeDynHTTPMock("str-json", http.MethodPost, "api.local", "/v1/webhook", "application/json",
			fmt.Sprintf(`{"payload":"{\"id\":\"%s\",\"amount\":100}"}`, recUUID),
			`{"accepted":true}`, recAt.Add(2*time.Second))

		// Plain text body just below and just above the 64 KiB cap:
		// <= 64 KiB enforces dynamic-only tokens; > 64 KiB serves equal exact
		// and differing as unclear look-alike.
		smallPad := strings.Repeat("a ", 1000)
		mTxtSmall := makeDynHTTPMock("txt-small", http.MethodPost, "api.local", "/v1/text-small", "text/plain",
			smallPad+"token="+recUUID+" ok", `{"txt":"small"}`, recAt.Add(3*time.Second))
		bigTxtPad := strings.Repeat("b", (64<<10)+128)
		mTxtBigEq := makeDynHTTPMock("txt-big-eq", http.MethodPost, "api.local", "/v1/text-big", "text/plain",
			bigTxtPad+" equal", `{"txt":"big-eq"}`, recAt.Add(4*time.Second))
		mTxtBigDiff := makeDynHTTPMock("txt-big-diff", http.MethodPost, "api.local", "/v1/text-big", "text/plain",
			bigTxtPad+" rec-1", `{"txt":"big-diff"}`, recAt.Add(5*time.Second))

		// Stale bare date segment (20200101 -> 20261224) must stay strictly
		// refused even when RecordedAt is non-zero.
		mStale := makeDynHTTPMock("stale-date-name", http.MethodGet, "api.local", "/v1/tables/20200101", "", "",
			`{"table":"old"}`, recAt.Add(6*time.Second))
		mNum := makeDynHTTPMock("acct-num-name", http.MethodGet, "api.local", "/v1/accounts/acct_100", "", "",
			`{"acct":100}`, recAt.Add(7*time.Second))
		mVer := makeDynHTTPMock("ver-part-name", http.MethodGet, "api.local", "/v1/keys/app-v1-a8f3k2m9", "", "",
			`{"ver":1}`, recAt.Add(8*time.Second))

		mm := stageFilledDynamicMM(t, "tc-argon-text-stale", []*models.Mock{
			mArgon, mEmail, mStrJSON, mTxtSmall, mTxtBigEq, mTxtBigDiff, mStale, mNum, mVer,
		}, recAt)

		// Argon2: changed email refused; fresh Argon2 hash served.
		stArgBad, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/signup", "application/json",
			`{"email":"bob@example.com","hash":"$argon2id$v=19$m=65536,t=3,p=4$b3RoZXJzYWx0NTY3$Z9x8c7v6b5n4m3k2j1h0g9f8d7s6a5p4"}`, nil))
		if stArgBad == http.StatusOK {
			t.Fatalf("Argon2 with changed email must be refused, got 200")
		}
		stArg, bArg, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/signup", "application/json",
			`{"email":"alice@example.com","hash":"$argon2id$v=19$m=65536,t=3,p=4$b3RoZXJzYWx0NTY3$Z9x8c7v6b5n4m3k2j1h0g9f8d7s6a5p4"}`, nil))
		if stArg != http.StatusOK || bArg != `{"created":true}` {
			t.Fatalf("Argon2 hash: status=%d body=%q", stArg, bArg)
		}

		// JSON email link: whole text judged Unclear by dynamicval stays Unclear (served, one notice).
		stEm, bEm, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/notify", "application/json",
			fmt.Sprintf(`{"to":"alice@example.com","message":"Delete your account at https://app.example/verify/%s today."}`, liveUUID), nil))
		if stEm != http.StatusOK || bEm != `{"sent":true}` {
			t.Fatalf("JSON email text judged unclear by dynamicval must be served with notice: status=%d body=%q", stEm, bEm)
		}

		// Stringified JSON: changed amount refused; fresh UUID served.
		stSJBad, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/webhook", "application/json",
			fmt.Sprintf(`{"payload":"{\"id\":\"%s\",\"amount\":250}"}`, liveUUID), nil))
		if stSJBad == http.StatusOK {
			t.Fatalf("stringified JSON with changed amount must be refused, got 200")
		}
		stSJ, bSJ, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/webhook", "application/json",
			fmt.Sprintf(`{"payload":"{\"id\":\"%s\",\"amount\":100}"}`, liveUUID), nil))
		if stSJ != http.StatusOK || bSJ != `{"accepted":true}` {
			t.Fatalf("stringified JSON with fresh UUID: status=%d body=%q", stSJ, bSJ)
		}

		// <= 64 KiB text: whole text judged Unclear by dynamicval stays Unclear (served, one notice).
		stTS, bTS, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/text-small", "text/plain",
			smallPad+"token="+liveUUID+" fail", nil))
		if stTS != http.StatusOK || bTS != `{"txt":"small"}` {
			t.Fatalf("<= 64 KiB text judged unclear by dynamicval must be served with notice: status=%d body=%q", stTS, bTS)
		}

		// > 64 KiB text: equal served exact, differing served as unclear.
		stTBEq, bTBEq, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/text-big", "text/plain",
			bigTxtPad+" equal", nil))
		if stTBEq != http.StatusOK || bTBEq != `{"txt":"big-eq"}` {
			t.Fatalf("> 64 KiB equal text: status=%d body=%q", stTBEq, bTBEq)
		}
		stTBDiff, bTBDiff, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/text-big", "text/plain",
			bigTxtPad+" live-1", nil))
		if stTBDiff != http.StatusOK || bTBDiff != `{"txt":"big-diff"}` {
			t.Fatalf("> 64 KiB differing text must be served as unclear: status=%d body=%q", stTBDiff, bTBDiff)
		}

		// Stale bare date stays strictly refused (8-digit date far from RecordedAt/Now).
		stStale, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "api.local", "/v1/tables/20261224", "", "", nil))
		if stStale == http.StatusOK {
			t.Fatalf("stale dated segment 20200101 -> 20261224 must be refused, got 200")
		}
		_ = logs
	})

	t.Run("raw_body_noise_repeated_form_and_nested_multipart", func(t *testing.T) {
		h := httpint.New(zap.NewNop())

		// Form body with reordered repeated keys + learned body noise + fresh UUID.
		mForm := makeDynHTTPMock("form-noise", http.MethodPost, "api.local", "/v1/form-rep", "application/x-www-form-urlencoded",
			fmt.Sprintf("tag=a&tag=b&nonce=rec-noise&request_id=%s&action=save", recUUID),
			`{"form":"ok"}`, recAt)
		mForm.Spec.ReqBodyNoise = map[string][]string{"body.nonce": {}}

		// Nested multipart (multipart/mixed inside multipart/form-data) with
		// rotating inner boundary and fresh UUID in nested JSON part.
		buildNestedMP := func(outerB, innerB, idVal string) (string, string) {
			var inner bytes.Buffer
			iw := multipart.NewWriter(&inner)
			_ = iw.SetBoundary(innerB)
			ih := make(textproto.MIMEHeader)
			ih.Set("Content-Disposition", `form-data; name="meta"`)
			ih.Set("Content-Type", "application/json")
			ip, _ := iw.CreatePart(ih)
			_, _ = fmt.Fprintf(ip, `{"request_id":%q,"kind":"nested"}`, idVal)
			_ = iw.Close()

			var outer bytes.Buffer
			ow := multipart.NewWriter(&outer)
			_ = ow.SetBoundary(outerB)
			oh := make(textproto.MIMEHeader)
			oh.Set("Content-Disposition", `form-data; name="bundle"`)
			oh.Set("Content-Type", "multipart/mixed; boundary="+innerB)
			op, _ := ow.CreatePart(oh)
			_, _ = op.Write(inner.Bytes())
			_ = ow.Close()
			return "multipart/form-data; boundary=" + outerB, outer.String()
		}
		recCT, recMP := buildNestedMP("outer-rec-1", "inner-rec-1", recUUID)
		liveCT, liveMP := buildNestedMP("outer-live-2", "inner-live-2", liveUUID)
		mMP := makeDynHTTPMock("nested-mp", http.MethodPost, "api.local", "/v1/nested-upload", recCT, recMP, `{"nested":"ok"}`, recAt.Add(time.Second))

		mm := stageFilledDynamicMM(t, "tc-noise-nested-mp", []*models.Mock{mForm, mMP}, recAt)

		stF, bF, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/form-rep", "application/x-www-form-urlencoded",
			fmt.Sprintf("tag=b&tag=a&nonce=live-noise&request_id=%s&action=save", liveUUID), nil))
		if stF != http.StatusOK || bF != `{"form":"ok"}` {
			t.Fatalf("form with reordered repeated key + noise + fresh UUID: status=%d body=%q", stF, bF)
		}
		stMP, bMP, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/nested-upload", liveCT, liveMP, nil))
		if stMP != http.StatusOK || bMP != `{"nested":"ok"}` {
			t.Fatalf("nested multipart with rotating inner boundary + fresh UUID: status=%d body=%q", stMP, bMP)
		}
	})

	t.Run("index_incomplete_emits_once_and_keeps_words_strict", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		h := httpint.New(zap.New(core))
		m1 := makeDynHTTPMock("inc-1", http.MethodPost, "api.local", "/v1/inc", "application/json",
			fmt.Sprintf(`{"request_id":%q,"kind":"order"}`, recUUID), `{"inc":1}`, recAt)
		m2 := makeDynHTTPMock("inc-2", http.MethodPost, "api.local", "/v1/inc", "application/json",
			fmt.Sprintf(`{"request_id":%q,"kind":"order"}`, recUUID2), `{"inc":2}`, recAt.Add(time.Second))

		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ResetForReplaySession()
		mm.ArmSetFence()
		// Returning an error from SetRecordedAll forces IndexIncomplete == true.
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			return errors.New("simulated hydration read failure")
		})
		mm.SetMocksWithWindow([]*models.Mock{m1, m2}, nil, models.BaseTime, recAt.Add(time.Hour))
		mm.ServeExactTest("tc-index-incomplete", []*models.Mock{m1, m2})

		// Plain business word change must STILL be refused when IndexIncomplete == true.
		stBad, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/inc", "application/json",
			fmt.Sprintf(`{"request_id":%q,"kind":"refund"}`, liveUUID), nil))
		if stBad == http.StatusOK {
			t.Fatalf("changed business word under IndexIncomplete must be refused, got 200")
		}
		// Unknown dynamic tokens downgrade to unclear and are served in order.
		st1, b1, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/inc", "application/json",
			fmt.Sprintf(`{"request_id":%q,"kind":"order"}`, liveUUID), nil))
		if st1 != http.StatusOK || b1 != `{"inc":1}` {
			t.Fatalf("IndexIncomplete call 1: status=%d body=%q", st1, b1)
		}
		st2, b2, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/inc", "application/json",
			fmt.Sprintf(`{"request_id":%q,"kind":"order"}`, liveUUID2), nil))
		if st2 != http.StatusOK || b2 != `{"inc":2}` {
			t.Fatalf("IndexIncomplete call 2: status=%d body=%q", st2, b2)
		}
		incNotices := 0
		for _, entry := range logs.All() {
			if strings.Contains(entry.Message, "origin index incomplete") {
				incNotices++
			}
		}
		if incNotices != 1 {
			t.Fatalf("expected exactly 1 index-incomplete notice per set, got %d", incNotices)
		}
	})

	t.Run("write_without_exact_test_does_not_repeat_on_dynamic_match", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		mPost := makeDynHTTPMock("write-once-stateful", http.MethodPost, "api.local", "/v1/charge", "application/json",
			fmt.Sprintf(`{"request_id":%q,"amount":50}`, recUUID), `{"charged":true}`, recAt)
		mPost.Spec.Metadata[models.MetadataLifetimeKey] = string(models.LifetimePerTest)
		mPost.TestModeInfo.Consume = models.ConsumeCursorSaturate

		mm := stageFilledDynamicMM(t, "tc-stateful-write", []*models.Mock{mPost}, recAt)

		st1, b1, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/charge", "application/json",
			fmt.Sprintf(`{"request_id":%q,"amount":50}`, liveUUID), nil))
		if st1 != http.StatusOK || b1 != `{"charged":true}` {
			t.Fatalf("first dynamic stateful POST: status=%d body=%q", st1, b1)
		}
		// Second dynamic POST to the same stateful ConsumeCursorSaturate recording
		// must NOT repeat it (keepForRepeatsKey is GET/HEAD-only).
		st2, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/charge", "application/json",
			fmt.Sprintf(`{"request_id":%q,"amount":50}`, liveUUID2), nil))
		if st2 == http.StatusOK {
			t.Fatalf("second dynamic stateful POST must not repeat a single write recording, got 200")
		}
	})

	t.Run("edge_cases_large_json_strjson_url_presigned_dates_binary_and_redaction", func(t *testing.T) {
		// Verify dynamic matching and fast path stay active with SetURLRedaction
		// registered (as the enterprise agent installs) and a non-zero startup cutoff.
		httpint.SetURLRedaction(func(_ httpint.URLRedactionSite, live string) (string, bool) {
			return live, true
		})
		t.Cleanup(func() { httpint.SetURLRedaction(nil) })

		h := httpint.New(zap.NewNop())
		const noDigitUUID1 = "a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d"
		const noDigitUUID2 = "b2c3d4e5-f6a7-4b8c-9d0e-1f2a3b4c5d6e"
		yesterday := t0.Add(-24 * time.Hour)
		yCompact := yesterday.Format("20060102")
		tCompact := t0.Format("20060102")
		bigPad := strings.Repeat("x", (1<<20)+64)

		// Large (> 1 MiB) JSON with array diff AND changed business field (top-level or inside array) MUST be refused.
		mBigArr := makeDynHTTPMock("big-json-arr", http.MethodPost, "api.local", "/v1/big-arr", "application/json",
			fmt.Sprintf(`{"pad":%q,"amount":100,"items":[{"id":%q,"qty":1}]}`, bigPad, noDigitUUID1),
			fmt.Sprintf(`{"ok":true,"id":%q}`, noDigitUUID1), recAt)

		// Stringified JSON with business acct_100 -> acct_200 refused; UUID without all-digit group served & echoed.
		mStrAcct := makeDynHTTPMock("str-json-acct", http.MethodPost, "api.local", "/v1/str-acct", "application/json",
			`{"payload":"{\"acct\":\"acct_100\"}"}`, `{"acct":100}`, recAt.Add(time.Second))
		mStrUUID := makeDynHTTPMock("str-json-uuid", http.MethodPost, "api.local", "/v1/str-uuid", "application/json",
			fmt.Sprintf(`{"payload":"{\"id\":\"%s\",\"kind\":\"ok\"}"}`, noDigitUUID1),
			fmt.Sprintf(`{"echo":%q}`, noDigitUUID1), recAt.Add(2*time.Second))

		// Email link with changed query amount refused; affixed timestamp in text NOT echoed/bound across 2 calls.
		mLink := makeDynHTTPMock("email-url-query", http.MethodPost, "api.local", "/v1/email-pay", "application/json",
			fmt.Sprintf(`{"msg":"Verify at https://app.example/pay?amount=100&id=%s now"}`, noDigitUUID1),
			`{"paid":100}`, recAt.Add(3*time.Second))
		recTS := recAt.Format(time.RFC3339)
		mTxtTS1 := makeDynHTTPMock("txt-ts-1", http.MethodPost, "api.local", "/v1/log-ts", "text/plain",
			"event ts="+recTS+" ok", fmt.Sprintf(`{"ts":%q,"seq":1}`, recTS), recAt.Add(4*time.Second))
		mTxtTS2 := makeDynHTTPMock("txt-ts-2", http.MethodPost, "api.local", "/v1/log-ts", "text/plain",
			"event ts="+recTS+" ok", fmt.Sprintf(`{"ts":%q,"seq":2}`, recTS), recAt.Add(5*time.Second))

		// GCS X-Goog-* and Azure SAS presigned queries (valid served, lone sig & structural diffs refused).
		recDate := yesterday.Format("20060102T150405Z")
		recSig := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		liveSig := "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
		mGCS := makeDynHTTPMock("gcs-signed", http.MethodGet, "storage.local",
			fmt.Sprintf("/obj/a.txt?X-Goog-Algorithm=GOOG4-RSA-SHA256&X-Goog-Credential=svc%%2F%s%%2Fus-east1%%2Fstorage%%2Fgoog4_request&X-Goog-Date=%s&X-Goog-Expires=300&X-Goog-SignedHeaders=host&X-Goog-Signature=%s", yCompact, recDate, recSig),
			"", "", `{"gcs":true}`, yesterday)
		mLoneGCS := makeDynHTTPMock("gcs-lone-sig", http.MethodGet, "storage.local",
			"/obj/lone.txt?X-Goog-Signature="+recSig, "", "", `{"lone":true}`, recAt.Add(7*time.Second))
		mLoneSAS := makeDynHTTPMock("sas-lone-sig", http.MethodGet, "blob.local",
			"/obj/lone.txt?sig=aBcDeFgHiJkLmNoPqRsTuVwXyZ123456", "", "", `{"lone":true}`, recAt.Add(8*time.Second))
		sasRecST := recAt.Format("2006-01-02T15:04:05Z")
		sasRecSE := recAt.Add(time.Hour).Format("2006-01-02T15:04:05Z")
		mSAS := makeDynHTTPMock("sas-signed", http.MethodGet, "blob.local",
			fmt.Sprintf("/obj/data.bin?sv=2022-11-02&sp=r&sr=b&st=%s&se=%s&sig=aBcDeFgHiJkLmNoPqRsTuVwXyZ1234567890", sasRecST, sasRecSE),
			"", "", `{"sas":true}`, recAt)

		// Compact daily counter, multi-prefix dated path, and suffix-bounded date path (recorded yesterday).
		mCounter := makeDynHTTPMock("daily-counter", http.MethodGet, "api.local", "/v1/counters/"+yCompact, "", "", `{"counter":"ok"}`, yesterday)
		mMultiPre := makeDynHTTPMock("multi-prefix-date", http.MethodGet, "api.local", "/v1/tables/app_events_"+yCompact, "", "", `{"events":"ok"}`, yesterday)
		mRateDate := makeDynHTTPMock("rate-limit-date", http.MethodGet, "api.local", "/cache/rate_limit_"+yesterday.Format("2006-01-02")+"_orders", "", "", `{"rate":"ok"}`, yesterday)

		// Business and HTTP-structure refusals driven by dynamicval.VerdictDifferent
		// and protocol structure rules (plain-word emails, plain-word fields, dotted
		// event names, webhook host mismatch, body presigned/User/Fragment URLs).
		mEmailNum := makeDynHTTPMock("email-plain", http.MethodPost, "api.local", "/v1/user-email", "application/json",
			`{"email":"alice@example.com"}`, `{"user":1}`, recAt.Add(8*time.Second))
		mPrice := makeDynHTTPMock("price-num", http.MethodPost, "api.local", "/v1/price", "application/json",
			`{"amount":100,"currency":"USD"}`, `{"price":100}`, recAt.Add(8*time.Second))
		mUserCode := makeDynHTTPMock("user-word", http.MethodGet, "api.local", "/v1/users/alice", "", "",
			`{"user":"alice"}`, recAt.Add(8*time.Second))
		mCluster := makeDynHTTPMock("cluster-region", http.MethodPost, "api.local", "/v1/deploy", "application/json",
			`{"region":"us-east","event":"order.created"}`, `{"region":"us-east"}`, recAt.Add(8*time.Second))
		mWebhook := makeDynHTTPMock("webhook-host", http.MethodPost, "api.local", "/v1/hook", "application/json",
			`{"webhook_url":"https://acme.example.com/hook"}`, `{"hook":"acme"}`, recAt.Add(8*time.Second))
		mBodyPresigned := makeDynHTTPMock("body-presigned-url", http.MethodPost, "api.local", "/v1/callback-url", "application/json",
			fmt.Sprintf(`{"url":"https://blob.local/obj/a.bin?sv=2022-11-02&sp=r&sr=b&st=%s&se=%s&sig=aBcDeFgHiJkLmNoPqRsTuVwXyZ1234567890"}`, sasRecST, sasRecSE),
			`{"cb":"ok"}`, recAt)
		mBodyURLUser := makeDynHTTPMock("body-url-user-frag", http.MethodPost, "api.local", "/v1/url-frag", "application/json",
			fmt.Sprintf(`{"url":"https://alice@api.example/orders/%s#fragA"}`, noDigitUUID1),
			`{"frag":"A"}`, recAt)
		mCSV := makeDynHTTPMock("json-vs-text", http.MethodPost, "api.local", "/v1/csv", "application/json",
			fmt.Sprintf(`{"payload":"{\"id\":\"%s\"}"}`, noDigitUUID1), `{"csv":true}`, recAt.Add(9*time.Second))

		// 2-token plain-text body ("<uuid> <ts>") and 20-line timestamp log must both be served.
		mTwoTok := makeDynHTTPMock("two-tok-text", http.MethodPost, "api.local", "/v1/two-tok", "text/plain",
			noDigitUUID1+" "+recTS, `{"twotok":true}`, recAt.Add(9*time.Second))
		var logRecLines strings.Builder
		for i := 0; i < 20; i++ {
			fmt.Fprintf(&logRecLines, "line%02d %s\n", i, recAt.Add(time.Duration(i)*time.Second).Format(time.RFC3339))
		}
		mLog20 := makeDynHTTPMock("log-20-ts", http.MethodPost, "api.local", "/v1/log-20", "text/plain",
			logRecLines.String(), `{"lines":20}`, recAt.Add(9*time.Second))

		// Authenticated enterprise mock with redacted Authorization header in m.Noise + Prisma cuid() body must still serve.
		mRedactedAuth := makeDynHTTPMock("redacted-auth-cuid", http.MethodPost, "api.local", "/v1/auth-cuid", "application/json",
			`{"id":"cm4x9a1b200001234abcd5678","kind":"invoice"}`, `{"authed":true}`, recAt.Add(9*time.Second))
		mRedactedAuth.Spec.HTTPReq.Header["Authorization"] = "Bearer REDACTED_SECRET_TOKEN"
		mRedactedAuth.Noise = []string{"^Bearer REDACTED_SECRET_TOKEN$", "^REDACTED_SECRET_TOKEN$"}

		// Large (> 64 KiB) JSON text: unknown diff served as unclear, but changed server-answer known UUID MUST be refused.
		const knownHTMLUUID = "3f8a1c42-9c2d-4b7e-8a51-6d4e2f90a1b2"
		const wrongHTMLUUID = "7e4c9b18-2a9b-4d1f-9c83-5b7a1e30c4d5"
		mSeedKnown := makeDynHTTPMock("seed-html-uuid", http.MethodGet, "api.local", "/v1/seed-token", "", "",
			fmt.Sprintf(`{"tok":%q}`, knownHTMLUUID), recAt.Add(9*time.Second))
		bigText65K := strings.Repeat("word ", 14000)
		mBigJSONTxt := makeDynHTTPMock("big-json-txt", http.MethodPost, "api.local", "/v1/big-email", "application/json",
			fmt.Sprintf(`{"html":%q}`, bigText65K+"rec-1"), `{"html":"ok"}`, recAt.Add(10*time.Second))
		mBigJSONKnown := makeDynHTTPMock("big-json-known", http.MethodPost, "api.local", "/v1/big-email-known", "application/json",
			fmt.Sprintf(`{"html":%q}`, bigText65K+"tok="+knownHTMLUUID), `{"html":"known"}`, recAt.Add(10*time.Second))

		// Old recording without RecordedAt carrying 13-digit Unix ms epoch twice in one test: must NOT bind/echo epoch or conflict on call 2.
		mOldEpoch1 := makeDynHTTPMock("old-epoch-1", http.MethodPost, "api.local", "/v1/epoch-old", "application/json",
			`{"ts":"1766500000000","kind":"ping"}`, `{"seq":1,"ts":"1766500000000"}`, time.Time{})
		mOldEpoch2 := makeDynHTTPMock("old-epoch-2", http.MethodPost, "api.local", "/v1/epoch-old", "application/json",
			`{"ts":"1766500000000","kind":"ping"}`, `{"seq":2,"ts":"1766500000000"}`, time.Time{})

		// 200-byte binary body served.
		bin200Rec := make([]byte, 200)
		bin200Live := make([]byte, 200)
		for i := range bin200Rec {
			bin200Rec[i] = byte((i*7 + 0x80) & 0xff)
			bin200Live[i] = byte((i*11 + 0x81) & 0xff)
		}
		mBin200 := makeDynHTTPMock("bin-200", http.MethodPost, "api.local", "/v1/bin200", "application/octet-stream",
			string(bin200Rec), `{"bin":200}`, recAt.Add(11*time.Second))

		// > 1 MiB multipart body: oversized attachment part is unclear while sibling JSON metadata stays strict.
		var bigMP bytes.Buffer
		mpw := multipart.NewWriter(&bigMP)
		_ = mpw.SetBoundary("big-mp-rec")
		metaH := make(textproto.MIMEHeader)
		metaH.Set("Content-Disposition", `form-data; name="meta"`)
		metaH.Set("Content-Type", "application/json")
		metaP, _ := mpw.CreatePart(metaH)
		_, _ = metaP.Write([]byte(`{"amount":100}`))
		part, _ := mpw.CreateFormField("blob")
		_, _ = part.Write([]byte(bigPad + "rec"))
		_ = mpw.Close()

		buildBigMPLive := func(amount int) string {
			var b bytes.Buffer
			w := multipart.NewWriter(&b)
			_ = w.SetBoundary("big-mp-live")
			mh := make(textproto.MIMEHeader)
			mh.Set("Content-Disposition", `form-data; name="meta"`)
			mh.Set("Content-Type", "application/json")
			mp, _ := w.CreatePart(mh)
			_, _ = fmt.Fprintf(mp, `{"amount":%d}`, amount)
			p, _ := w.CreateFormField("blob")
			_, _ = p.Write([]byte(bigPad + "live"))
			_ = w.Close()
			return b.String()
		}
		mBigMP := makeDynHTTPMock("big-mp", http.MethodPost, "api.local", "/v1/big-mp",
			"multipart/form-data; boundary=big-mp-rec", bigMP.String(), `{"mp":"big"}`, recAt.Add(12*time.Second))

		mocks := []*models.Mock{
			mBigArr, mStrAcct, mStrUUID, mLink, mTxtTS1, mTxtTS2,
			mGCS, mLoneGCS, mLoneSAS, mSAS, mCounter, mMultiPre, mRateDate,
			mEmailNum, mPrice, mUserCode, mCluster, mWebhook, mBodyPresigned, mBodyURLUser, mCSV,
			mTwoTok, mLog20,
			mRedactedAuth, mSeedKnown, mBigJSONTxt, mBigJSONKnown,
			mOldEpoch1, mOldEpoch2, mBin200, mBigMP,
		}
		mm := stageFilledDynamicMM(t, "tc-edge-cases", mocks, recAt)
		mm.SeedStartupCutoff(recAt.Add(-time.Hour))

		// Large JSON array + top-level business change refused, fresh UUID served:
		stBigTop, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/big-arr", "application/json",
			fmt.Sprintf(`{"pad":%q,"amount":999,"items":[{"id":%q,"qty":1}]}`, bigPad, noDigitUUID2), nil))
		if stBigTop == http.StatusOK {
			t.Fatalf(">1MiB JSON with array diff AND changed top-level amount must be refused, got 200")
		}
		stBigInner, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/big-arr", "application/json",
			fmt.Sprintf(`{"pad":%q,"amount":100,"items":[{"id":%q,"qty":9}]}`, bigPad, noDigitUUID2), nil))
		if stBigInner == http.StatusOK {
			t.Fatalf(">1MiB JSON with changed qty inside array element must be refused, got 200")
		}
		stBigOK, bBigOK, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/big-arr", "application/json",
			fmt.Sprintf(`{"pad":%q,"amount":100,"items":[{"id":%q,"qty":1}]}`, bigPad, noDigitUUID2), nil))
		wantBig := fmt.Sprintf(`{"ok":true,"id":%q}`, noDigitUUID2)
		if stBigOK != http.StatusOK || bBigOK != wantBig {
			t.Fatalf(">1MiB JSON with fresh UUID inside array: status=%d body=%q, want %q", stBigOK, bBigOK, wantBig)
		}

		// Stringified JSON checks (different key count / structure and plain-number change refused):
		stStrBad, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/str-acct", "application/json",
			`{"payload":"{\"acct\":\"acct_100\",\"extra\":1}"}`, nil))
		if stStrBad == http.StatusOK {
			t.Fatalf("stringified JSON with extra key must be refused, got 200")
		}
		stStrOK, bStrOK, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/str-uuid", "application/json",
			fmt.Sprintf(`{"payload":"{\"id\":\"%s\",\"kind\":\"ok\"}"}`, noDigitUUID2), nil))
		wantStr := fmt.Sprintf(`{"echo":%q}`, noDigitUUID2)
		if stStrOK != http.StatusOK || bStrOK != wantStr {
			t.Fatalf("stringified JSON UUID without all-digit group must be served and echoed: status=%d body=%q, want %q", stStrOK, bStrOK, wantStr)
		}

		// Email link + affixed timestamp checks:
		stLinkBad, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/email-pay", "application/json",
			fmt.Sprintf(`{"msg":"Verify at https://app.example/pay?amount=999&id=%s now"}`, noDigitUUID2), nil))
		if stLinkBad == http.StatusOK {
			t.Fatalf("email link with changed query amount must be refused, got 200")
		}
		stLinkOK, bLinkOK, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/email-pay", "application/json",
			fmt.Sprintf(`{"msg":"Verify at https://app.example/pay?amount=100&id=%s now"}`, noDigitUUID2), nil))
		if stLinkOK != http.StatusOK || bLinkOK != `{"paid":100}` {
			t.Fatalf("email link with fresh UUID query param: status=%d body=%q", stLinkOK, bLinkOK)
		}
		liveNow := time.Now().UTC().Truncate(time.Second)
		liveTS1 := liveNow.Format(time.RFC3339)
		liveTS2 := liveNow.Add(time.Second).Format(time.RFC3339)
		stTS1, bTS1, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/log-ts", "text/plain", "event ts="+liveTS1+" ok", nil))
		if stTS1 != http.StatusOK || bTS1 != fmt.Sprintf(`{"ts":%q,"seq":1}`, recTS) {
			t.Fatalf("affixed timestamp call 1 must not echo timestamp: status=%d body=%q", stTS1, bTS1)
		}
		stTS2, bTS2, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/log-ts", "text/plain", "event ts="+liveTS2+" ok", nil))
		if stTS2 != http.StatusOK || bTS2 != fmt.Sprintf(`{"ts":%q,"seq":2}`, recTS) {
			t.Fatalf("affixed timestamp call 2 across 1s boundary must not conflict: status=%d body=%q", stTS2, bTS2)
		}

		// GCS and Azure SAS presigned query checks:
		liveNowPresigned := time.Now().UTC().Truncate(time.Second)
		liveDate := liveNowPresigned.Format("20060102T150405Z")
		stGCSBadReg, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "storage.local",
			fmt.Sprintf("/obj/a.txt?X-Goog-Algorithm=GOOG4-RSA-SHA256&X-Goog-Credential=svc%%2F%s%%2Fus-west1%%2Fstorage%%2Fgoog4_request&X-Goog-Date=%s&X-Goog-Expires=300&X-Goog-SignedHeaders=host&X-Goog-Signature=%s", tCompact, liveDate, liveSig),
			"", "", nil))
		if stGCSBadReg == http.StatusOK {
			t.Fatalf("GCS presigned URL with changed region must be refused, got 200")
		}
		stGCSLone, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "storage.local", "/obj/lone.txt?X-Goog-Signature="+liveSig, "", "", nil))
		if stGCSLone == http.StatusOK {
			t.Fatalf("lone X-Goog-Signature must be refused, got 200")
		}
		// Plain "sig" without SAS companion params goes to dynamicval (served, one notice).
		stSASLone, bSASLone, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "blob.local", "/obj/lone.txt?sig=zYxWvUtSrQpOnMlKjIhGfEdCbA654321", "", "", nil))
		if stSASLone != http.StatusOK || bSASLone != `{"lone":true}` {
			t.Fatalf("plain sig param without SAS companions must be served via dynamicval: status=%d body=%q", stSASLone, bSASLone)
		}
		stGCSOK, bGCSOK, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "storage.local",
			fmt.Sprintf("/obj/a.txt?X-Goog-Algorithm=GOOG4-RSA-SHA256&X-Goog-Credential=svc%%2F%s%%2Fus-east1%%2Fstorage%%2Fgoog4_request&X-Goog-Date=%s&X-Goog-Expires=300&X-Goog-SignedHeaders=host&X-Goog-Signature=%s", tCompact, liveDate, liveSig),
			"", "", nil))
		if stGCSOK != http.StatusOK || bGCSOK != `{"gcs":true}` {
			t.Fatalf("valid GCS presigned URL: status=%d body=%q", stGCSOK, bGCSOK)
		}
		sasLiveST := liveNowPresigned.Format("2006-01-02T15:04:05Z")
		sasLiveSE := liveNowPresigned.Add(time.Hour).Format("2006-01-02T15:04:05Z")
		stSASBadPerm, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "blob.local",
			fmt.Sprintf("/obj/data.bin?sv=2022-11-02&sp=rw&sr=b&st=%s&se=%s&sig=zYxWvUtSrQpOnMlKjIhGfEdCbA0987654321", sasLiveST, sasLiveSE),
			"", "", nil))
		if stSASBadPerm == http.StatusOK {
			t.Fatalf("Azure SAS URL with changed sp permission must be refused, got 200")
		}
		stSASOK, bSASOK, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "blob.local",
			fmt.Sprintf("/obj/data.bin?sv=2022-11-02&sp=r&sr=b&st=%s&se=%s&sig=zYxWvUtSrQpOnMlKjIhGfEdCbA0987654321", sasLiveST, sasLiveSE),
			"", "", nil))
		if stSASOK != http.StatusOK || bSASOK != `{"sas":true}` {
			t.Fatalf("valid Azure SAS URL: status=%d body=%q", stSASOK, bSASOK)
		}

		// Compact daily counter and multi-prefix dated path checks:
		stCnt, bCnt, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "api.local", "/v1/counters/"+tCompact, "", "", nil))
		if stCnt != http.StatusOK || bCnt != `{"counter":"ok"}` {
			t.Fatalf("compact date /v1/counters/%s -> %s: status=%d body=%q", yCompact, tCompact, stCnt, bCnt)
		}
		stMPDate, bMPDate, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "api.local", "/v1/tables/app_events_"+tCompact, "", "", nil))
		if stMPDate != http.StatusOK || bMPDate != `{"events":"ok"}` {
			t.Fatalf("multi-prefix date /v1/tables/app_events_%s -> %s: status=%d body=%q", yCompact, tCompact, stMPDate, bMPDate)
		}
		stRateDate, bRateDate, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "api.local", "/cache/rate_limit_"+t0.Format("2006-01-02")+"_orders", "", "", nil))
		if stRateDate != http.StatusOK || bRateDate != `{"rate":"ok"}` {
			t.Fatalf("suffix-bounded date /cache/rate_limit_<today>_orders: status=%d body=%q", stRateDate, bRateDate)
		}

		// Strict refusals driven by dynamicval.VerdictDifferent and HTTP structure rules:
		if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/user-email", "application/json", `{"email":"bob@example.com"}`, nil)); st == http.StatusOK {
			t.Fatalf("email alice@example.com -> bob@example.com must be refused, got 200")
		}
		if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/price", "application/json", `{"amount":250,"currency":"USD"}`, nil)); st == http.StatusOK {
			t.Fatalf("amount 100 -> 250 must be refused, got 200")
		}
		if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/price", "application/json", `{"amount":100,"currency":"EUR"}`, nil)); st == http.StatusOK {
			t.Fatalf("currency USD -> EUR must be refused, got 200")
		}
		if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "api.local", "/v1/users/bob", "", "", nil)); st == http.StatusOK {
			t.Fatalf("plain-word path /v1/users/alice -> bob must be refused, got 200")
		}
		if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/deploy", "application/json", `{"region":"us-west","event":"order.created"}`, nil)); st == http.StatusOK {
			t.Fatalf("region us-east -> us-west must be refused, got 200")
		}
		if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/deploy", "application/json", `{"region":"us-east","event":"order.cancelled"}`, nil)); st == http.StatusOK {
			t.Fatalf("dotted event order.created -> order.cancelled must be refused, got 200")
		}
		if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/hook", "application/json", `{"webhook_url":"https://evil.com/steal"}`, nil)); st == http.StatusOK {
			t.Fatalf("different-host webhook URL must be refused, got 200")
		}
		if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/callback-url", "application/json",
			fmt.Sprintf(`{"url":"https://blob.local/obj/a.bin?sv=2022-11-02&sp=w&sr=b&st=%s&se=%s&sig=zYxWvUtSrQpOnMlKjIhGfEdCbA0987654321"}`, sasLiveST, sasLiveSE), nil)); st == http.StatusOK {
			t.Fatalf("body presigned URL with changed Azure SAS sp=w must be refused, got 200")
		}
		if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/url-frag", "application/json",
			fmt.Sprintf(`{"url":"https://bob@api.example/orders/%s#fragB"}`, noDigitUUID2), nil)); st == http.StatusOK {
			t.Fatalf("body URL with changed user/fragment must be refused, got 200")
		}
		if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/csv", "application/json", `{"payload":"not-json-plain-text"}`, nil)); st == http.StatusOK {
			t.Fatalf("stringified JSON against plain text must be refused, got 200")
		}

		// 2-token plain-text ("<uuid> <ts>") and 20-line timestamp log served:
		liveNowTxt := time.Now().UTC().Truncate(time.Second)
		stTwoTok, bTwoTok, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/two-tok", "text/plain",
			noDigitUUID2+" "+liveNowTxt.Format(time.RFC3339), nil))
		if stTwoTok != http.StatusOK || bTwoTok != `{"twotok":true}` {
			t.Fatalf("2-token dynamic text body must be served: status=%d body=%q", stTwoTok, bTwoTok)
		}
		var logLiveLines strings.Builder
		for i := 0; i < 20; i++ {
			fmt.Fprintf(&logLiveLines, "line%02d %s\n", i, liveNowTxt.Format(time.RFC3339))
		}
		stLog20, bLog20, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/log-20", "text/plain",
			logLiveLines.String(), nil))
		if stLog20 != http.StatusOK || bLog20 != `{"lines":20}` {
			t.Fatalf("20-line timestamp plain-text log must be served: status=%d body=%q", stLog20, bLog20)
		}

		// Redacted Authorization header in m.Noise must NOT disable unclear matching for body cuid():
		stAuthCuid, bAuthCuid, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/auth-cuid", "application/json",
			`{"id":"cm4x9z9y800009876ijkl3456","kind":"invoice"}`, map[string]string{"Authorization": "Bearer live-secret-token"}))
		if stAuthCuid != http.StatusOK || bAuthCuid != `{"authed":true}` {
			t.Fatalf("authenticated request with redacted Authorization header + fresh cuid() must be served: status=%d body=%q", stAuthCuid, bAuthCuid)
		}

		// >64KiB JSON text: changed server-answer known UUID MUST be refused; unknown diff served as unclear:
		if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/big-email-known", "application/json",
			fmt.Sprintf(`{"html":%q}`, bigText65K+"tok="+wrongHTMLUUID), nil)); st == http.StatusOK {
			t.Fatalf(">64KiB JSON text carrying changed server-answer known UUID must be refused, got 200")
		}
		stBigTxt, bBigTxt, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/big-email", "application/json",
			fmt.Sprintf(`{"html":%q}`, bigText65K+"live-2"), nil))
		if stBigTxt != http.StatusOK || bBigTxt != `{"html":"ok"}` {
			t.Fatalf(">64KiB spaced JSON text field must be served as unclear: status=%d body=%q", stBigTxt, bBigTxt)
		}

		// Old recording without RecordedAt carrying 13-digit Unix ms epoch twice: no echo, no binding conflict on call 2:
		stEp1, bEp1, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/epoch-old", "application/json",
			`{"ts":"1766500111000","kind":"ping"}`, nil))
		if stEp1 != http.StatusOK || bEp1 != `{"seq":1,"ts":"1766500000000"}` {
			t.Fatalf("old epoch call 1 must be served without echoing timestamp: status=%d body=%q", stEp1, bEp1)
		}
		stEp2, bEp2, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/epoch-old", "application/json",
			`{"ts":"1766500222000","kind":"ping"}`, nil))
		if stEp2 != http.StatusOK || bEp2 != `{"seq":2,"ts":"1766500000000"}` {
			t.Fatalf("old epoch call 2 must not hit timestamp binding conflict: status=%d body=%q", stEp2, bEp2)
		}

		// 200-byte binary body and >1MiB multipart body (changed sibling metadata refused, equal metadata + >1MiB part served):
		stBin, bBin, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/bin200", "application/octet-stream", string(bin200Live), nil))
		if stBin != http.StatusOK || bBin != `{"bin":200}` {
			t.Fatalf("200-byte binary body must be served: status=%d body=%q", stBin, bBin)
		}
		if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/big-mp",
			"multipart/form-data; boundary=big-mp-live", buildBigMPLive(999), nil)); st == http.StatusOK {
			t.Fatalf(">1MiB multipart with changed sibling JSON metadata amount=999 must be refused, got 200")
		}
		stBigMP, bBigMP, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/big-mp",
			"multipart/form-data; boundary=big-mp-live", buildBigMPLive(100), nil))
		if stBigMP != http.StatusOK || bBigMP != `{"mp":"big"}` {
			t.Fatalf(">1MiB multipart with equal metadata must be served as unclear: status=%d body=%q", stBigMP, bBigMP)
		}
	})
}

func TestStrictHTTP_DynamicVal_UnclearTableRandomTokensAndTextBinaryGuards(t *testing.T) {
	t0 := time.Now().UTC().Truncate(time.Second)
	recAt := t0.Add(-5 * time.Minute)
	yesterday := t0.Add(-24 * time.Hour)
	const recU1 = "a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d"
	const liveU1 = "b2c3d4e5-f6a7-4b8c-9d0e-1f2a3b4c5d6e"
	const knownUUID = "3f8a1c42-9c2d-4b7e-8a51-6d4e2f90a1b2"
	const wrongUUID = "7e4c9b18-2a9b-4d1f-9c83-5b7a1e30c4d5"

	t.Run("dynamicval_unclear_table_pod_names_snowflakes_and_business_refusals", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		htmlPad := strings.Repeat(`<div class="section"><p>Thank you for using Acme Workspace.</p></div>`, 360)
		b64Rec := base64.StdEncoding.EncodeToString([]byte(`{"orderId":"ord_9f2K7pQxV3nB6mL1","tenant":"acme"}`))
		b64Live := base64.StdEncoding.EncodeToString([]byte(`{"orderId":"ord_4tR8mWzL0cY5hJ2d","tenant":"acme"}`))
		jwtHdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
		jwtPayRec := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"550e8400-e29b-41d4-a716-446655440001","role":"member"}`))
		jwtPayLive := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"661f9511-f3ac-42e5-b827-557766550002","role":"member"}`))
		jwtRec := jwtHdr + "." + jwtPayRec + ".sigRec0123456789abcdef0123456789"
		jwtLive := jwtHdr + "." + jwtPayLive + ".sigLive9876543210fedcba9876543210"
		yPath := yesterday.Format("2006/01/02")
		tPath := t0.Format("2006/01/02")

		servePairs := []struct {
			name string
			rec  string
			live string
		}{
			{"nanoid_21_single_digit", `{"id":"abCdefGhIjKlMnOpQrS1u"}`, `{"id":"zyXwvUtSrQpOnMlKjIh2g"}`},
			{"reset_mail_repeated_link",
				fmt.Sprintf(`{"html":%q}`, `<p>Reset: <a href="https://app.example.com/reset?token=recTok111aaa">https://app.example.com/reset?token=recTok111aaa</a></p><p>Link: https://app.example.com/reset?token=recTok111aaa</p>`),
				fmt.Sprintf(`{"html":%q}`, `<p>Reset: <a href="https://app.example.com/reset?token=liveTok222bbb">https://app.example.com/reset?token=liveTok222bbb</a></p><p>Link: https://app.example.com/reset?token=liveTok222bbb</p>`),
			},
			{"reset_mail_html_over_16kib",
				fmt.Sprintf(`{"html":%q}`, `<html><body>`+htmlPad+`<a href="https://app.example.com/reset?token=recTok111aaa">Reset</a></body></html>`),
				fmt.Sprintf(`{"html":%q}`, `<html><body>`+htmlPad+`<a href="https://app.example.com/reset?token=liveTok222bbb">Reset</a></body></html>`),
			},
			{"nested_json_event_text",
				`{"payload":"{\"eventId\":\"ev_9f2K7pQxV3\",\"data\":{\"orderId\":\"ord_1111aaaa2222\",\"status\":\"created\"}}"}`,
				`{"payload":"{\"eventId\":\"ev_4tR8mWzL0c\",\"data\":{\"orderId\":\"ord_3333cccc4444\",\"status\":\"created\"}}"}`,
			},
			{"nested_json_array_text",
				fmt.Sprintf(`{"payload":%q}`, fmt.Sprintf(`[%q]`, recU1)),
				fmt.Sprintf(`{"payload":%q}`, fmt.Sprintf(`[%q]`, liveU1)),
			},
			{"ord_prefix_plus_epoch_ms", `{"order_no":"ORD-1766570400123"}`, `{"order_no":"ORD-1766570405999"}`},
			{"txn_plus_epoch_ms", `{"ref":"TXN1798020000123"}`, `{"ref":"TXN1798020999456"}`},
			{"short_invite_code", `{"referral_code":"K7X9P2"}`, `{"referral_code":"M4R8Q1"}`},
			{"invite_unrelated_letters_digits", `{"code":"abc123"}`, `{"code":"xyz789"}`},
			{"nanoid_in_id", `{"id":"V1StGXR8_Z5jdHi6B-myT"}`, `{"id":"K8PqM2W9_A4kcFj7C-nzR"}`},
			{"rails_active_storage_key", `{"key":"a1b2c3d4e5f6g7h8i9j0k1l2m3n4"}`, `{"key":"z9y8x7w6v5u4t3s2r1q0p9o8n7m6"}`},
			{"mybatis_plus_19digit_snowflake", `{"id":"1738921048192045056"}`, `{"id":"1738921048192049999"}`},
			{"hibernate_uuid_hex", `{"id":"402881e59a3c2b1f019b4a2c1d3e0000"}`, `{"id":"402881e59a3c2f07019b4a300a9c0000"}`},
			{"payu_hash_over_changing_value", `{"hash":"9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"}`, `{"hash":"2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae"}`},
			{"password_reset_link_in_mail_body", `{"body":"Click https://app.example.com/reset?token=abc123def to reset"}`, `{"body":"Click https://app.example.com/reset?token=xyz987uvw to reset"}`},
			{"json_job_payload_with_new_jid", `{"payload":"{\"job\":\"send_email\",\"jid\":\"a1b2c3d4e5f60718293a4b5c\",\"user\":\"alice\"}"}`, `{"payload":"{\"job\":\"send_email\",\"jid\":\"9f8e7d6c5b4a3210fedcba98\",\"user\":\"alice\"}"}`},
			{"end_of_day_wherebetween_timestamp", `{"created_at":"2026-12-23T23:59:59Z"}`, `{"created_at":"2026-12-24T23:59:59Z"}`},
			{"expires_field_unclear_ts", `{"expires":"2026-12-23T23:59:59Z"}`, `{"expires":"2026-12-24T23:59:59Z"}`},
			{"fractional_epoch_seconds", `{"to":"1798070399.999999"}`, `{"to":"1798156799.999999"}`},
			{"otp_code_in_sms_text", `{"message":"Your code is 482910"}`, `{"message":"Your code is 739104"}`},
			{"generated_pod_worker_id", `{"worker":"gen1234@pod-abc"}`, `{"worker":"gen5678@pod-xyz"}`},
			{"generated_at_compound_right_side_digits", `{"worker":"worker_alpha@pid12345"}`, `{"worker":"worker_beta@pid67890"}`},
			{"django_pbkdf2_sha256_slash", `{"password":"pbkdf2_sha256$720000$aBcDeFgHiJkL$9kP2/R7v+X4mQ8nB1cT6wY0z="}`, `{"password":"pbkdf2_sha256$720000$zYxWvUtSrQpO$3jN8/L5q+H2dW9mF4vC1kA7p="}`},
			{"double_nested_sns_in_sqs_json",
				fmt.Sprintf(`{"Message":%q}`, fmt.Sprintf(`{"inner":%q,"tenant":"acme"}`, fmt.Sprintf(`{"id":%q,"amount":100}`, recU1))),
				fmt.Sprintf(`{"Message":%q}`, fmt.Sprintf(`{"inner":%q,"tenant":"acme"}`, fmt.Sprintf(`{"id":%q,"amount":100}`, liveU1))),
			},
			{"base64_json_cursor", fmt.Sprintf(`{"cursor":%q}`, b64Rec), fmt.Sprintf(`{"cursor":%q}`, b64Live)},
			{"jwt_new_sub", fmt.Sprintf(`{"token":%q}`, jwtRec), fmt.Sprintf(`{"token":%q}`, jwtLive)},
			{"dated_upload_path",
				fmt.Sprintf(`{"key":"uploads/%s/%s.png"}`, yPath, recU1),
				fmt.Sprintf(`{"key":"uploads/%s/%s.png"}`, tPath, liveU1),
			},
			{"pod_ip_callback_url", `{"callbackUrl":"http://10.0.1.5:8080/cb"}`, `{"callbackUrl":"http://10.0.2.9:8080/cb"}`},
			{"k8s_pod_name", `{"pod":"payments-7d9f8b6c4-x9k2p"}`, `{"pod":"payments-5a3c1e8b2-abcde"}`},
			{"k8s_pod_name_digit_free_hash", `{"pod":"payments-bcdfghjkl-x9k2p"}`, `{"pod":"payments-mnpqrstvw-abcde"}`},
			{"snowflake_19_digit", `{"snowflake":"7234567890123456789"}`, `{"snowflake":"7234567890123999999"}`},
		}

		refusePairs := []struct {
			name string
			path string
			rec  string
			live string
		}{
			{"tenant_camel", "/v1/refuse-ten", `{"tenant":"tenantAlpha"}`, `{"tenant":"tenantBeta"}`},
			{"email_plain_words", "/v1/refuse-mail", `{"email":"alice@example.com"}`, `{"email":"bob@example.com"}`},
			{"company_phrase", "/v1/refuse-org", `{"company":"Acme Corp"}`, `{"company":"Globex Inc"}`},
			{"dotted_event_name", "/v1/refuse-evt", `{"event":"order.created"}`, `{"event":"order.cancelled"}`},
			{"plain_number_amount", "/v1/refuse-amt", `{"amount":100}`, `{"amount":250}`},
			{"json_vs_plain_text", "/v1/refuse-json-txt",
				fmt.Sprintf(`{"payload":"{\"id\":\"%s\"}"}`, recU1),
				`{"payload":"plain-text-not-json"}`,
			},
			{"json_type_change", "/v1/refuse-type", `{"val":"100"}`, `{"val":100}`},
			{"json_field_count_change", "/v1/refuse-fields", `{"a":"ok"}`, `{"a":"ok","b":"extra"}`},
			{"double_nested_json_changed_amount", "/v1/refuse-double-json",
				fmt.Sprintf(`{"Message":%q}`, fmt.Sprintf(`{"inner":%q,"tenant":"acme"}`, fmt.Sprintf(`{"id":%q,"amount":100}`, recU1))),
				fmt.Sprintf(`{"Message":%q}`, fmt.Sprintf(`{"inner":%q,"tenant":"acme"}`, fmt.Sprintf(`{"id":%q,"amount":999}`, liveU1))),
			},
		}

		mocks := make([]*models.Mock, 0, len(servePairs)+len(refusePairs)+3)
		// Seed a prior server answer with a non-ephemeral service callback URL
		// to verify refusal when that known callback URL is rotated.
		mocks = append(mocks, makeDynHTTPMock("seed-known-cb", http.MethodGet, "api.local", "/v1/seed-cb", "", "",
			`{"worker_callback":"https://hooks.tenant-a.example.com/cb"}`, recAt.Add(-time.Second)))
		for i, sp := range servePairs {
			ts := recAt.Add(time.Duration(i) * time.Millisecond)
			if sp.name == "dated_upload_path" {
				ts = yesterday
			}
			mocks = append(mocks, makeDynHTTPMock("serve-"+sp.name, http.MethodPost, "api.local", "/v1/unclear/"+sp.name, "application/json", sp.rec, `{"ok":true}`, ts))
		}
		for i, rp := range refusePairs {
			mocks = append(mocks, makeDynHTTPMock("refuse-"+rp.name, http.MethodPost, "api.local", rp.path, "application/json", rp.rec, `{"ok":true}`, recAt.Add(time.Duration(i)*time.Millisecond)))
		}
		mocks = append(mocks, makeDynHTTPMock("refuse-known-cb", http.MethodPost, "api.local", "/v1/refuse-known-cb", "application/json",
			`{"callbackUrl":"https://hooks.tenant-a.example.com/cb"}`, `{"ok":true}`, recAt.Add(time.Second)))
		mocks = append(mocks, makeDynHTTPMock("zero-digit-nanoid-path", http.MethodGet, "api.local", "/v1/items/aB-cDe_FgHiJkLmNoPqRs", "", "", `{"item":"ok"}`, recAt))

		mm := stageFilledDynamicMM(t, "tc-unclear-table", mocks, recAt)

		for _, sp := range servePairs {
			st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/unclear/"+sp.name, "application/json", sp.live, nil))
			if st != http.StatusOK || b != `{"ok":true}` {
				t.Fatalf("unclear table %s must be served: status=%d body=%q", sp.name, st, b)
			}
		}
		for _, rp := range refusePairs {
			st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", rp.path, "application/json", rp.live, nil))
			if st == http.StatusOK {
				t.Fatalf("business/structure refusal %s must be refused, got 200", rp.name)
			}
		}
		if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/refuse-known-cb", "application/json",
			`{"callbackUrl":"https://hooks.tenant-b.example.com/cb"}`, nil)); st == http.StatusOK {
			t.Fatalf("known service callback URL from earlier answer must be refused when rotated, got 200")
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "api.local", "/v1/items/zY-xWv_UtSrQpOnMlKjIh", "", "", nil)); st != http.StatusOK || b != `{"item":"ok"}` {
			t.Fatalf("0-digit nanoid in URL path must be served: status=%d body=%q", st, b)
		}
	})

	t.Run("two_thousand_random_nanoid_and_base64url_pairs_all_served", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		rng := rand.New(rand.NewSource(20261224))
		const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_-"
		randToken := func(n int) string {
			b := make([]byte, n)
			for i := range b {
				b[i] = alphabet[rng.Intn(len(alphabet))]
			}
			return string(b)
		}

		// 2,000 random 21- and 32-char nanoid/base64url pairs sent through the
		// real HTTP/1.1 proxy and MockManager in 20 batches of 100.
		const (
			batches   = 20
			batchSize = 100
		)
		for b := 0; b < batches; b++ {
			mocks := make([]*models.Mock, batchSize)
			lives := make([]string, batchSize)
			for i := 0; i < batchSize; i++ {
				idx := b*batchSize + i
				tokLen := 21
				if idx%2 == 1 {
					tokLen = 32
				}
				recTok := randToken(tokLen)
				liveTok := randToken(tokLen)
				mocks[i] = makeDynHTTPMock(
					fmt.Sprintf("rand-tok-%04d", idx),
					http.MethodPost, "api.local", fmt.Sprintf("/v1/tok/%04d", idx), "application/json",
					fmt.Sprintf(`{"id":%q,"kind":"item"}`, recTok),
					fmt.Sprintf(`{"idx":%d}`, idx),
					recAt.Add(time.Duration(idx)*time.Millisecond),
				)
				lives[i] = liveTok
			}
			mm := stageFilledDynamicMM(t, fmt.Sprintf("tc-2000-nanoid-%02d", b), mocks, recAt)
			for i := 0; i < batchSize; i++ {
				idx := b*batchSize + i
				st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", fmt.Sprintf("/v1/tok/%04d", idx), "application/json",
					fmt.Sprintf(`{"id":%q,"kind":"item"}`, lives[i]), nil))
				if st != http.StatusOK {
					t.Fatalf("random nanoid/base64url pair %d refused (status=%d)", idx, st)
				}
			}
		}
	})

	t.Run("plain_text_known_token_gt16_diffs_binary_with_dynamic_and_body_url_ts_binding", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		mSeed := makeDynHTTPMock("seed-tok", http.MethodGet, "api.local", "/v1/seed", "", "",
			fmt.Sprintf(`{"session":%q}`, knownUUID), recAt)

		// >64KiB text/plain carrying a server-answer known UUID: changed known UUID MUST be refused.
		bigTxtPad := strings.Repeat("word ", 14000)
		mBigPlainKnown := makeDynHTTPMock("big-plain-known", http.MethodPost, "api.local", "/v1/plain-big-known", "text/plain",
			bigTxtPad+"session="+knownUUID, `{"ok":true}`, recAt.Add(time.Second))

		// 20-line plain-text log where line 18 has a business amount: changed amount on line 18 MUST be refused.
		var logRec, logLiveBad strings.Builder
		for i := 0; i < 17; i++ {
			fmt.Fprintf(&logRec, "line%02d %s\n", i, recAt.Add(time.Duration(i)*time.Second).Format(time.RFC3339))
			fmt.Fprintf(&logLiveBad, "line%02d %s\n", i, t0.Format(time.RFC3339))
		}
		logRec.WriteString("line18 amount=100\n")
		logLiveBad.WriteString("line18 amount=999\n")
		mLogLateDiff := makeDynHTTPMock("log-late-diff", http.MethodPost, "api.local", "/v1/log-late", "text/plain",
			logRec.String(), `{"ok":true}`, recAt.Add(2*time.Second))

		// Binary body <= 1 MiB paired with dynamic path (PUT /s3/<uuid>.zip) and multipart JSON UUID + binary part.
		binRec := make([]byte, 200)
		binLive := make([]byte, 200)
		for i := range binRec {
			binRec[i] = byte((i*7 + 0x80) & 0xff)
			binLive[i] = byte((i*13 + 0x81) & 0xff)
		}
		mZipDyn := makeDynHTTPMock("zip-dyn-path", http.MethodPut, "s3.local", "/s3/"+recU1+".zip", "application/octet-stream",
			string(binRec), `{"zip":true}`, recAt.Add(3*time.Second))

		buildMPBin := func(boundary, idVal string, amount int, bin []byte) (string, string) {
			var b bytes.Buffer
			w := multipart.NewWriter(&b)
			_ = w.SetBoundary(boundary)
			mh := make(textproto.MIMEHeader)
			mh.Set("Content-Disposition", `form-data; name="meta"`)
			mh.Set("Content-Type", "application/json")
			mp, _ := w.CreatePart(mh)
			_, _ = fmt.Fprintf(mp, `{"request_id":%q,"amount":%d}`, idVal, amount)
			bh := make(textproto.MIMEHeader)
			bh.Set("Content-Disposition", `form-data; name="file"; filename="blob.bin"`)
			bh.Set("Content-Type", "application/octet-stream")
			bp, _ := w.CreatePart(bh)
			_, _ = bp.Write(bin)
			_ = w.Close()
			return "multipart/form-data; boundary=" + boundary, b.String()
		}
		mpCTRec, mpBodyRec := buildMPBin("mp-bin-rec", recU1, 100, binRec)
		mpCTLive, mpBodyLiveOK := buildMPBin("mp-bin-live", liveU1, 100, binLive)
		_, mpBodyLiveBad := buildMPBin("mp-bin-live", liveU1, 999, binLive)
		mMPBin := makeDynHTTPMock("mp-dyn-bin", http.MethodPost, "api.local", "/v1/mp-bin", mpCTRec, mpBodyRec, `{"mpbin":true}`, recAt.Add(4*time.Second))

		// Non-presigned body URL with timestamp query param twice across 1s boundary: must NOT bind/echo timestamp.
		recTS := recAt.Format(time.RFC3339)
		mURLTS1 := makeDynHTTPMock("url-ts-1", http.MethodPost, "api.local", "/v1/cb-ts", "application/json",
			fmt.Sprintf(`{"callback_url":"https://api.example/events?since=%s"}`, recTS),
			fmt.Sprintf(`{"seq":1,"since":%q}`, recTS), recAt.Add(5*time.Second))
		mURLTS2 := makeDynHTTPMock("url-ts-2", http.MethodPost, "api.local", "/v1/cb-ts", "application/json",
			fmt.Sprintf(`{"callback_url":"https://api.example/events?since=%s"}`, recTS),
			fmt.Sprintf(`{"seq":2,"since":%q}`, recTS), recAt.Add(6*time.Second))

		mm := stageFilledDynamicMM(t, "tc-text-bin-url", []*models.Mock{
			mSeed, mBigPlainKnown, mLogLateDiff, mZipDyn, mMPBin, mURLTS1, mURLTS2,
		}, recAt)

		// >64KiB plain text with changed known UUID MUST be refused:
		if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/plain-big-known", "text/plain",
			bigTxtPad+"session="+wrongUUID, nil)); st == http.StatusOK {
			t.Fatalf(">64KiB plain text carrying changed server-answer known UUID must be refused, got 200")
		}
		// 20-line plain-text log judged Unclear as a whole by dynamicval stays Unclear (served, one notice):
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/log-late", "text/plain",
			logLiveBad.String(), nil)); st != http.StatusOK || b != `{"ok":true}` {
			t.Fatalf("20-line plain text log judged unclear by dynamicval must be served with notice: status=%d body=%q", st, b)
		}
		// PUT /s3/<uuid>.zip (200B binary) MUST be served:
		stZip, bZip, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPut, "s3.local", "/s3/"+liveU1+".zip", "application/octet-stream", string(binLive), nil))
		if stZip != http.StatusOK || bZip != `{"zip":true}` {
			t.Fatalf("PUT /s3/<uuid>.zip with 200B binary body must be served: status=%d body=%q", stZip, bZip)
		}
		// Multipart JSON UUID + 200B binary part: changed amount refused, equal amount served:
		if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/mp-bin", mpCTLive, mpBodyLiveBad, nil)); st == http.StatusOK {
			t.Fatalf("multipart dynamic JSON + binary part with changed amount must be refused, got 200")
		}
		stMPBin, bMPBin, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/mp-bin", mpCTLive, mpBodyLiveOK, nil))
		if stMPBin != http.StatusOK || bMPBin != `{"mpbin":true}` {
			t.Fatalf("multipart dynamic JSON + 200B binary part must be served: status=%d body=%q", stMPBin, bMPBin)
		}
		// Non-presigned body URL with ?since=<ts> twice across 1s boundary: both served without echo/conflict:
		nowTS := time.Now().UTC().Truncate(time.Second)
		stU1, bU1, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/cb-ts", "application/json",
			fmt.Sprintf(`{"callback_url":"https://api.example/events?since=%s"}`, nowTS.Format(time.RFC3339)), nil))
		if stU1 != http.StatusOK || bU1 != fmt.Sprintf(`{"seq":1,"since":%q}`, recTS) {
			t.Fatalf("body URL timestamp call 1 must not echo timestamp: status=%d body=%q", stU1, bU1)
		}
		stU2, bU2, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/cb-ts", "application/json",
			fmt.Sprintf(`{"callback_url":"https://api.example/events?since=%s"}`, nowTS.Add(time.Second).Format(time.RFC3339)), nil))
		if stU2 != http.StatusOK || bU2 != fmt.Sprintf(`{"seq":2,"since":%q}`, recTS) {
			t.Fatalf("body URL timestamp call 2 across 1s boundary must not conflict: status=%d body=%q", stU2, bU2)
		}
	})

	t.Run("unordered_json_arrays_with_dynamic_values_and_ndjson_bulk", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		makeUUID := func(seed int) string {
			return fmt.Sprintf("3f8a%04x-9c2d-4b7e-8a51-6d4e2f90%04x", (seed*37+11)&0xffff, (seed*91+7)&0xffff)
		}
		buildAlike := func(n, seedBase int, changeLast bool) string {
			var b strings.Builder
			b.WriteString(`{"items":[`)
			for i := 0; i < n; i++ {
				if i > 0 {
					b.WriteByte(',')
				}
				amt := 100
				if changeLast && i == n-1 {
					amt = 999
				}
				fmt.Fprintf(&b, `{"id":%q,"amount":%d}`, makeUUID(seedBase+i), amt)
			}
			b.WriteString(`]}`)
			return b.String()
		}
		buildShuffledUnclear := func(n, seedBase int, reverse bool) string {
			var b strings.Builder
			b.WriteString(`{"items":[`)
			for i := 0; i < n; i++ {
				idx := i
				if reverse {
					idx = n - 1 - i
				}
				if i > 0 {
					b.WriteByte(',')
				}
				tok := fmt.Sprintf("V1StGXR8_Z5jdHi%02d-%04x", idx, (seedBase+idx*17)&0xffff)
				fmt.Fprintf(&b, `{"id":%q,"sku":"SKU-%02d","amount":%d}`, tok, idx, 100+idx)
			}
			b.WriteString(`]}`)
			return b.String()
		}
		buildChunk25 := func(prefix string, seedBase int, reverse bool) string {
			var b strings.Builder
			b.WriteString(`{"items":[`)
			for i := 0; i < 25; i++ {
				idx := i
				if reverse {
					idx = 24 - i
				}
				if i > 0 {
					b.WriteByte(',')
				}
				fmt.Fprintf(&b, `{"id":%q,"chunk":%q,"idx":%d}`, makeUUID(seedBase+idx), prefix, idx)
			}
			b.WriteString(`]}`)
			return b.String()
		}

		recTS := recAt.Format(time.RFC3339)
		nowTS := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)
		recND := fmt.Sprintf("{\"index\":{\"_index\":\"orders\",\"_id\":%q}}\n{\"amount\":100,\"status\":\"paid\",\"@timestamp\":%q}\n", recU1, recTS)
		liveNDOK := fmt.Sprintf("{\"index\":{\"_index\":\"orders\",\"_id\":%q}}\n{\"amount\":100,\"status\":\"paid\",\"@timestamp\":%q}\n", liveU1, nowTS)
		liveNDBadAmt := fmt.Sprintf("{\"index\":{\"_index\":\"orders\",\"_id\":%q}}\n{\"amount\":999,\"status\":\"paid\",\"@timestamp\":%q}\n", liveU1, nowTS)
		liveNDBadStatus := fmt.Sprintf("{\"index\":{\"_index\":\"orders\",\"_id\":%q}}\n{\"amount\":100,\"status\":\"refunded\",\"@timestamp\":%q}\n", liveU1, nowTS)

		mocks := []*models.Mock{
			makeDynHTTPMock("alike-12", http.MethodPost, "api.local", "/v1/alike12", "application/json", buildAlike(12, 100, false), `{"n":12}`, recAt),
			makeDynHTTPMock("alike-16", http.MethodPost, "api.local", "/v1/alike16", "application/json", buildAlike(16, 200, false), `{"n":16}`, recAt.Add(time.Millisecond)),
			makeDynHTTPMock("rows-20", http.MethodPost, "api.local", "/v1/rows20", "application/json", buildAlike(20, 300, false), `{"n":20}`, recAt.Add(2*time.Millisecond)),
			makeDynHTTPMock("shuf-16", http.MethodPost, "api.local", "/v1/shuf16", "application/json", buildShuffledUnclear(16, 400, false), `{"shuf":16}`, recAt.Add(3*time.Millisecond)),
			makeDynHTTPMock("chunk-a", http.MethodPost, "api.local", "/v1/chunks", "application/json", buildChunk25("alpha", 500, false), `{"chunk":"A"}`, recAt.Add(4*time.Millisecond)),
			makeDynHTTPMock("chunk-b", http.MethodPost, "api.local", "/v1/chunks", "application/json", buildChunk25("beta", 600, false), `{"chunk":"B"}`, recAt.Add(5*time.Millisecond)),
			makeDynHTTPMock("static-tags-dyn-id", http.MethodPost, "api.local", "/v1/tags", "application/json",
				fmt.Sprintf(`{"request_id":%q,"tags":["alpha","beta"]}`, recU1), `{"tags":"ok"}`, recAt.Add(6*time.Millisecond)),
			makeDynHTTPMock("ndjson-bulk", http.MethodPost, "es.local", "/_bulk", "application/x-ndjson", recND, `{"errors":false}`, recAt.Add(7*time.Millisecond)),
		}
		mm := stageFilledDynamicMM(t, "tc-unordered-ndjson", mocks, recAt)

		// 12 & 16 alike with last item changed must be refused rapidly (no factorial hang).
		for _, tc := range []struct {
			path string
			n    int
			seed int
		}{{"/v1/alike12", 12, 1100}, {"/v1/alike16", 16, 1200}} {
			start := time.Now()
			st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", tc.path, "application/json", buildAlike(tc.n, tc.seed, true), nil))
			elapsed := time.Since(start)
			if st == http.StatusOK {
				t.Fatalf("%s with last item amount changed must be refused, got 200", tc.path)
			}
			if elapsed > 2*time.Second {
				t.Fatalf("%s refusal too slow (%v), expected bounded Kuhn matching", tc.path, elapsed)
			}
		}
		// 20 rows with 1 amount changed refused; 20 rows with new IDs and equal amounts served.
		if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/rows20", "application/json", buildAlike(20, 1300, true), nil)); st == http.StatusOK {
			t.Fatalf("20 rows with 1 amount changed must be refused, got 200")
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/rows20", "application/json", buildAlike(20, 1400, false), nil)); st != http.StatusOK || b != `{"n":20}` {
			t.Fatalf("20 rows with new IDs and equal amounts must be served: status=%d body=%q", st, b)
		}
		// 16 shuffled UNCLEAR IDs with business keys served rapidly.
		startShuf := time.Now()
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/shuf16", "application/json", buildShuffledUnclear(16, 1500, true), nil)); st != http.StatusOK || b != `{"shuf":16}` {
			t.Fatalf("16 shuffled unclear IDs must be served: status=%d body=%q", st, b)
		}
		if elapsed := time.Since(startShuf); elapsed > 2*time.Second {
			t.Fatalf("16 shuffled unclear IDs too slow (%v)", elapsed)
		}
		// Two chunks of 25 in swapped order: chunk B first, then chunk A.
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/chunks", "application/json", buildChunk25("beta", 1600, true), nil)); st != http.StatusOK || b != `{"chunk":"B"}` {
			t.Fatalf("chunk B in swapped order must match chunk-b: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/chunks", "application/json", buildChunk25("alpha", 1700, true), nil)); st != http.StatusOK || b != `{"chunk":"A"}` {
			t.Fatalf("chunk A in swapped order must match chunk-a: status=%d body=%q", st, b)
		}
		// Reordered static array alongside fresh request_id served.
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/tags", "application/json",
			fmt.Sprintf(`{"request_id":%q,"tags":["beta","alpha"]}`, liveU1), nil)); st != http.StatusOK || b != `{"tags":"ok"}` {
			t.Fatalf("reordered static array with fresh request_id must be served: status=%d body=%q", st, b)
		}
		// NDJSON _bulk: changed amount or status refused; new _id + @timestamp served.
		if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "es.local", "/_bulk", "application/x-ndjson", liveNDBadAmt, nil)); st == http.StatusOK {
			t.Fatalf("NDJSON bulk with changed amount must be refused, got 200")
		}
		if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "es.local", "/_bulk", "application/x-ndjson", liveNDBadStatus, nil)); st == http.StatusOK {
			t.Fatalf("NDJSON bulk with changed status must be refused, got 200")
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "es.local", "/_bulk", "application/x-ndjson", liveNDOK, nil)); st != http.StatusOK || b != `{"errors":false}` {
			t.Fatalf("NDJSON bulk with new _id and @timestamp must be served: status=%d body=%q", st, b)
		}

		// Bipartite Kuhn test 1 (greedy fails, Kuhn augmenting path succeeds):
		// Call 1 binds boundRec -> boundLive. Call 2 sends [boundLive, freshLive]
		// against recorded [freeRec, boundRec]; freeRec matches both live items
		// (so greedy grabs boundLive first, stranding boundRec) while Kuhn
		// augments boundRec -> boundLive and freeRec -> freshLive.
		boundRec := makeUUID(3001)
		boundLive := makeUUID(3002)
		freeRec := makeUUID(3003)
		freshLive := makeUUID(3004)
		mKuhnBind := makeDynHTTPMock("kuhn-bind", http.MethodPost, "api.local", "/v1/kuhn-bind", "application/json",
			fmt.Sprintf(`{"id":%q}`, boundRec), `{"bound":true}`, recAt)
		mKuhnArr := makeDynHTTPMock("kuhn-arr", http.MethodPost, "api.local", "/v1/kuhn-arr", "application/json",
			fmt.Sprintf(`{"items":[{"id":%q},{"id":%q}]}`, freeRec, boundRec), `{"kuhn":"ok"}`, recAt.Add(time.Millisecond))
		mmKuhn := stageFilledDynamicMM(t, "tc-kuhn-augment", []*models.Mock{mKuhnBind, mKuhnArr}, recAt)
		if st, _, _ := sendDynamicRawHTTP(t, h, mmKuhn, makeRawReq(http.MethodPost, "api.local", "/v1/kuhn-bind", "application/json",
			fmt.Sprintf(`{"id":%q}`, boundLive), nil)); st != http.StatusOK {
			t.Fatalf("kuhn bind call 1 failed: status=%d", st)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmKuhn, makeRawReq(http.MethodPost, "api.local", "/v1/kuhn-arr", "application/json",
			fmt.Sprintf(`{"items":[{"id":%q},{"id":%q}]}`, boundLive, freshLive), nil)); st != http.StatusOK || b != `{"kuhn":"ok"}` {
			t.Fatalf("bipartite Kuhn augmenting-path match must be served: status=%d body=%q", st, b)
		}

		// Bipartite Kuhn test 2 (64 vs 65 items around the 4,096 pair-check budget):
		// 64 shuffled items (64*64 = 4,096 <= maxBipartitePairChecks) served;
		// 65 shuffled items (65*65 = 4,225 > maxBipartitePairChecks) with 1 changed
		// amount strictly refused (never serves over the budget).
		buildSized := func(n, seedBase int, reverse, changeLast bool) string {
			var b strings.Builder
			b.WriteString(`{"items":[`)
			for i := 0; i < n; i++ {
				idx := i
				if reverse {
					idx = n - 1 - i
				}
				if i > 0 {
					b.WriteByte(',')
				}
				amt := 100 + idx
				if changeLast && idx == n-1 {
					amt = 999999
				}
				fmt.Fprintf(&b, `{"id":%q,"amount":%d}`, makeUUID(seedBase+idx), amt)
			}
			b.WriteString(`]}`)
			return b.String()
		}
		mList64 := makeDynHTTPMock("list-64", http.MethodPost, "api.local", "/v1/list64", "application/json", buildSized(64, 4000, false, false), `{"n":64}`, recAt)
		mList65 := makeDynHTTPMock("list-65", http.MethodPost, "api.local", "/v1/list65", "application/json", buildSized(65, 5000, false, false), `{"n":65}`, recAt.Add(time.Millisecond))
		mmBudget := stageFilledDynamicMM(t, "tc-bipartite-budget", []*models.Mock{mList64, mList65}, recAt)
		if st, b, _ := sendDynamicRawHTTP(t, h, mmBudget, makeRawReq(http.MethodPost, "api.local", "/v1/list64", "application/json",
			buildSized(64, 4500, true, false), nil)); st != http.StatusOK || b != `{"n":64}` {
			t.Fatalf("64 shuffled dynamic items (within 4,096 pair budget) must be served: status=%d body=%q", st, b)
		}
		if st, _, _ := sendDynamicRawHTTP(t, h, mmBudget, makeRawReq(http.MethodPost, "api.local", "/v1/list65", "application/json",
			buildSized(65, 5500, true, true), nil)); st == http.StatusOK {
			t.Fatalf("65 shuffled items over 4,096 pair budget with changed amount must be refused, got 200")
		}
	})

	t.Run("production_sigv4_s3_zip_put_get_and_vault_redacted_path_shapes", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		zipRec := "PK\x03\x04\x14\x00\x00\x00\x08\x00rec-zip-payload-\x80\x81\x82\xff"
		zipLive := "PK\x03\x04\x14\x00\x00\x00\x08\x00live-zip-payload-\x90\x91\x92\xfe"

		// Shape 1a: S3 PUT /<org>/<repo>/reports/<same-uuid>.zip with differing
		// SigV4 Authorization header + differing binary zip body (same path).
		mPutSame := makeDynHTTPMock("s3-put-same-uuid-zip", http.MethodPut, "s3.local",
			"/keployio/enterprise/reports/"+recU1+".zip", "application/zip", zipRec, `{"etag":"same"}`, recAt)
		mPutSame.Spec.HTTPReq.Header["Authorization"] = "AWS4-HMAC-SHA256 Credential=AKIAOLD/20261223/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-date, Signature=1111111111111111111111111111111111111111111111111111111111111111"
		mPutSame.Spec.HTTPReq.Header["X-Amz-Date"] = "20261223T100000Z"

		// Shape 1b: S3 PUT /<org>/<repo>/reports/<fresh-uuid>.zip with differing
		// SigV4 Authorization header + differing binary zip body + fresh report UUID.
		mPutFresh := makeDynHTTPMock("s3-put-fresh-uuid-zip", http.MethodPut, "s3.local",
			"/keployio/go-grpc/reports/"+recU1+".zip", "application/zip", zipRec, `{"etag":"fresh"}`, recAt.Add(time.Millisecond))
		mPutFresh.Spec.HTTPReq.Header["Authorization"] = "AWS4-HMAC-SHA256 Credential=AKIAOLD/20261223/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-date, Signature=2222222222222222222222222222222222222222222222222222222222222222"
		mPutFresh.Spec.HTTPReq.Header["X-Amz-Date"] = "20261223T100001Z"

		// Shape 2: S3 GET /keployio with differing SigV4 Authorization header only.
		mGetBucket := makeDynHTTPMock("s3-get-bucket", http.MethodGet, "s3.local",
			"/keployio?list-type=2&prefix=enterprise", "", "", `<ListBucketResult/>`, recAt.Add(2*time.Millisecond))
		mGetBucket.Spec.HTTPReq.Header["Authorization"] = "AWS4-HMAC-SHA256 Credential=AKIAOLD/20261223/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-date, Signature=3333333333333333333333333333333333333333333333333333333333333333"
		mGetBucket.Spec.HTTPReq.Header["X-Amz-Date"] = "20261223T100002Z"

		// Shape 3: OpenBao/Vault GET /v1/<masked-segment> recorded with PII
		// masking and differing Connection / X-Vault-Request / X-Vault-Token headers.
		mVaultMasked := makeDynHTTPMock("vault-masked-get", http.MethodGet, "openbao.local",
			"/v1/[REDACTED]", "", "", `{"data":{"ok":true}}`, recAt.Add(3*time.Millisecond))
		mVaultMasked.Spec.Metadata = map[string]string{"keployPII": "v1:1", "keployPIIFields": "path"}
		mVaultMasked.Spec.HTTPReq.Header["Connection"] = "keep-alive"
		mVaultMasked.Spec.HTTPReq.Header["X-Vault-Request"] = "true"
		mVaultMasked.Spec.HTTPReq.Header["X-Vault-Token"] = "hvs.recorded-token-old"

		// Shape 4: Azure Blob Storage GET /keploy-k8s-mocks recorded with PII-masked
		// path and differing Azure SharedKey Authorization header.
		mAzureCheckpoints := makeDynHTTPMock("azure-checkpoints-masked-get", http.MethodGet, "keploymocks.blob.core.windows.net",
			"/[REDACTED]", "", "", `<EnumerationResults/>`, recAt.Add(4*time.Millisecond))
		mAzureCheckpoints.Spec.Metadata = map[string]string{"keployPII": "v1:1", "keployPIIFields": "path"}
		mAzureCheckpoints.Spec.HTTPReq.Header["Authorization"] = "SharedKey keploymocks:recordedSigOld=="

		mm := stageFilledDynamicMM(t, "tc-prod-s3-vault", []*models.Mock{
			mPutSame, mPutFresh, mGetBucket, mVaultMasked, mAzureCheckpoints,
		}, recAt)

		liveSigHdrs := map[string]string{
			"Authorization": "AWS4-HMAC-SHA256 Credential=AKIANEW/20261224/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-date, Signature=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			"X-Amz-Date":    "20261224T143000Z",
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPut, "s3.local",
			"/keployio/enterprise/reports/"+recU1+".zip", "application/zip", zipLive, liveSigHdrs)); st != http.StatusOK || b != `{"etag":"same"}` {
			t.Fatalf("S3 PUT same-UUID binary zip with differing SigV4 header must be served: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPut, "s3.local",
			"/keployio/go-grpc/reports/"+liveU1+".zip", "application/zip", zipLive, liveSigHdrs)); st != http.StatusOK || b != `{"etag":"fresh"}` {
			t.Fatalf("S3 PUT fresh-UUID binary zip with differing SigV4 header must be served: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "s3.local",
			"/keployio?list-type=2&prefix=enterprise", "", "", liveSigHdrs)); st != http.StatusOK || b != `<ListBucketResult/>` {
			t.Fatalf("S3 GET bucket with differing SigV4 Authorization header must be served: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "openbao.local",
			"/v1/secret-pat-live", "", "", map[string]string{
				"Connection":      "close",
				"X-Vault-Request": "1",
				"X-Vault-Token":   "hvs.live-token-new",
			})); st != http.StatusOK || b != `{"data":{"ok":true}}` {
			t.Fatalf("Vault GET masked path with differing non-meaning headers must be served: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "keploymocks.blob.core.windows.net",
			"/keploy-k8s-mocks", "", "", map[string]string{
				"Authorization": "SharedKey keploymocks:liveSigNew==",
			})); st != http.StatusOK || b != `<EnumerationResults/>` {
			t.Fatalf("Azure Blob GET masked path with differing SharedKey Authorization must be served: status=%d body=%q", st, b)
		}
	})
}

func TestStrictHTTP_DynamicVal_EverydayDynamicShapes(t *testing.T) {
	t0 := time.Now().UTC().Truncate(time.Second)
	recAt := t0.Add(-5 * time.Minute)
	const recU1 = "a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d"
	const liveU1 = "b2c3d4e5-f6a7-4b8c-9d0e-1f2a3b4c5d6e"
	const liveU2 = "c3d4e5f6-a7b8-4c9d-8e0f-2a3b4c5d6e7f"

	t.Run("a_short_ids_nanoid7_8hex_base36_9", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		mocks := []*models.Mock{
			makeDynHTTPMock("short-nanoid7", http.MethodPost, "api.local", "/v1/short-nanoid", "application/json",
				`{"id":"V1StGXR","amount":100}`, `{"ok":"n7"}`, recAt),
			makeDynHTTPMock("short-8hex", http.MethodPost, "api.local", "/v1/short-hex8", "application/json",
				`{"id":"a1b2c3d4","amount":100}`, `{"ok":"h8"}`, recAt.Add(time.Millisecond)),
			makeDynHTTPMock("short-base36", http.MethodPost, "api.local", "/v1/short-b36", "application/json",
				`{"id":"k7x9p2m4r","amount":100}`, `{"ok":"b36"}`, recAt.Add(2*time.Millisecond)),
			makeDynHTTPMock("short-path-nanoid", http.MethodGet, "api.local", "/v1/items/kXpQmWz", "", "",
				`{"ok":"path-n7"}`, recAt.Add(3*time.Millisecond)),
			makeDynHTTPMock("short-path-prefix-us", http.MethodGet, "api.local", "/v1/keys/sess_kXpQmWz", "", "",
				`{"ok":"path-pref-us"}`, recAt.Add(4*time.Millisecond)),
			makeDynHTTPMock("short-path-prefix-dash", http.MethodGet, "api.local", "/v1/locks/req-aBcDeFgH", "", "",
				`{"ok":"path-pref-dash"}`, recAt.Add(5*time.Millisecond)),
		}
		mm := stageFilledDynamicMM(t, "tc-shapes-a", mocks, recAt)

		for _, tc := range []struct {
			path, bad, good, want string
		}{
			{"/v1/short-nanoid", `{"id":"K8PqM2W","amount":999}`, `{"id":"K8PqM2W","amount":100}`, `{"ok":"n7"}`},
			{"/v1/short-hex8", `{"id":"9f8e7d6c","amount":999}`, `{"id":"9f8e7d6c","amount":100}`, `{"ok":"h8"}`},
			{"/v1/short-b36", `{"id":"q3w8n5v1z","amount":999}`, `{"id":"q3w8n5v1z","amount":100}`, `{"ok":"b36"}`},
		} {
			if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", tc.path, "application/json", tc.bad, nil)); st == http.StatusOK {
				t.Fatalf("%s with changed amount must be refused, got 200", tc.path)
			}
			if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", tc.path, "application/json", tc.good, nil)); st != http.StatusOK || b != tc.want {
				t.Fatalf("%s short id must be served: status=%d body=%q", tc.path, st, b)
			}
		}
		for _, tc := range []struct {
			livePath, want string
		}{
			{"/v1/items/mNrTvYb", `{"ok":"path-n7"}`},
			{"/v1/keys/sess_mNrTvYb", `{"ok":"path-pref-us"}`},
			{"/v1/locks/req-zYxWvUtS", `{"ok":"path-pref-dash"}`},
		} {
			if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "api.local", tc.livePath, "", "", nil)); st != http.StatusOK || b != tc.want {
				t.Fatalf("URL path %s must be served: status=%d body=%q", tc.livePath, st, b)
			}
		}
		// Known prefixed non-UUID server answer in URL path MUST be refused.
		const knownPrefTokRec = "sess_V1StGXR8_Z5jdHi6B-myT"
		const knownPrefTokLive = "sess_K9PqM2W4_R7xfLp3N-qzB"
		mAns := makeDynHTTPMock("pref-tok-ans", http.MethodGet, "api.local", "/v1/login", "", "",
			fmt.Sprintf(`{"tok":%q}`, knownPrefTokRec), recAt)
		mUse := makeDynHTTPMock("pref-tok-use", http.MethodGet, "api.local", "/v1/sessions/"+knownPrefTokRec, "", "",
			`{"ok":true}`, recAt.Add(time.Second))
		mmKnown := stageFilledDynamicMM(t, "tc-shapes-a-known", []*models.Mock{mAns, mUse}, recAt)
		if st, _, _ := sendDynamicRawHTTP(t, h, mmKnown, makeRawReq(http.MethodGet, "api.local", "/v1/sessions/"+knownPrefTokLive, "", "", nil)); st == http.StatusOK {
			t.Fatalf("known server-answer prefixed non-UUID token in URL path must be refused, got 200")
		}
	})

	t.Run("b_prefixed_random_underscore_dash_colon", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		mocks := []*models.Mock{
			makeDynHTTPMock("pre-under", http.MethodPost, "api.local", "/v1/keys/sess_"+recU1, "application/json",
				`{"amount":100}`, `{"ok":"_"}`, recAt),
			makeDynHTTPMock("pre-dash", http.MethodPost, "api.local", "/v1/keys/req-"+recU1, "application/json",
				`{"amount":100}`, `{"ok":"-"}`, recAt.Add(time.Millisecond)),
			makeDynHTTPMock("pre-colon", http.MethodPost, "api.local", "/v1/keys/lock:"+recU1, "application/json",
				`{"amount":100}`, `{"ok":":"}`, recAt.Add(2*time.Millisecond)),
		}
		mm := stageFilledDynamicMM(t, "tc-shapes-b", mocks, recAt)

		for _, tc := range []struct {
			path, want string
		}{
			{"/v1/keys/sess_" + liveU1, `{"ok":"_"}`},
			{"/v1/keys/req-" + liveU1, `{"ok":"-"}`},
			{"/v1/keys/lock:" + liveU1, `{"ok":":"}`},
		} {
			if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", tc.path, "application/json", `{"amount":999}`, nil)); st == http.StatusOK {
				t.Fatalf("%s with changed amount must be refused, got 200", tc.path)
			}
			if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", tc.path, "application/json", `{"amount":100}`, nil)); st != http.StatusOK || b != tc.want {
				t.Fatalf("%s prefixed random must be served: status=%d body=%q", tc.path, st, b)
			}
		}
	})

	t.Run("c_app_made_json_object_key_names", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		recBody := fmt.Sprintf(`{"events":{%q:{"amount":100,"status":"created"}}}`, recU1)
		m := makeDynHTTPMock("dyn-map-key", http.MethodPost, "api.local", "/v1/events-map", "application/json",
			recBody, fmt.Sprintf(`{"ack":%q}`, recU1), recAt)
		mm := stageFilledDynamicMM(t, "tc-shapes-c", []*models.Mock{m}, recAt)

		// Changed value under dynamic key -> refused; plain-word key rename -> refused; extra key -> refused.
		if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/events-map", "application/json",
			fmt.Sprintf(`{"events":{%q:{"amount":999,"status":"created"}}}`, liveU1), nil)); st == http.StatusOK {
			t.Fatalf("dynamic JSON key with changed nested amount must be refused, got 200")
		}
		if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/events-map", "application/json",
			fmt.Sprintf(`{"events":{%q:{"amount":100,"status":"created"},%q:{"amount":100,"status":"created"}}}`, liveU1, liveU2), nil)); st == http.StatusOK {
			t.Fatalf("dynamic JSON map with extra key must be refused, got 200")
		}
		if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/events-map", "application/json",
			fmt.Sprintf(`{"otherField":{%q:{"amount":100,"status":"created"}}}`, liveU1), nil)); st == http.StatusOK {
			t.Fatalf("plain-word JSON key rename events -> otherField must be refused, got 200")
		}
		// Fresh app-made UUID key with equal nested payload -> served and echoed.
		st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/events-map", "application/json",
			fmt.Sprintf(`{"events":{%q:{"amount":100,"status":"created"}}}`, liveU1), nil))
		want := fmt.Sprintf(`{"ack":%q}`, liveU1)
		if st != http.StatusOK || b != want {
			t.Fatalf("app-made JSON key must be served and echoed: status=%d body=%q want=%q", st, b, want)
		}
	})

	t.Run("d_fixed_clock_time_tomorrow_noon_and_e_7d_30d_ahead", func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		h := httpint.New(zap.New(core))
		recNoon := time.Date(t0.Year(), t0.Month(), t0.Day()+1, 12, 0, 0, 0, time.UTC).Format(time.RFC3339)
		liveNoon := time.Date(t0.Year(), t0.Month(), t0.Day()+2, 12, 0, 0, 0, time.UTC).Format(time.RFC3339)
		rec7d := recAt.Add(7 * 24 * time.Hour).Format(time.RFC3339)
		live7d := t0.Add(7 * 24 * time.Hour).Format(time.RFC3339)
		rec30d := recAt.Add(30 * 24 * time.Hour).Format(time.RFC3339)
		live30d := t0.Add(30 * 24 * time.Hour).Format(time.RFC3339)

		mocks := []*models.Mock{
			makeDynHTTPMock("noon-1", http.MethodPost, "api.local", "/v1/schedule", "application/json",
				fmt.Sprintf(`{"perform_at":%q,"amount":100}`, recNoon), `{"sched":1}`, recAt),
			makeDynHTTPMock("noon-2", http.MethodPost, "api.local", "/v1/schedule", "application/json",
				fmt.Sprintf(`{"perform_at":%q,"amount":100}`, recNoon), `{"sched":2}`, recAt.Add(time.Millisecond)),
			makeDynHTTPMock("ahead-7d", http.MethodPost, "api.local", "/v1/ttl7", "application/json",
				fmt.Sprintf(`{"expires_at":%q,"amount":100}`, rec7d), `{"ttl":7}`, recAt.Add(2*time.Millisecond)),
			makeDynHTTPMock("ahead-30d", http.MethodPost, "api.local", "/v1/ttl30", "application/json",
				fmt.Sprintf(`{"expires_at":%q,"amount":100}`, rec30d), `{"ttl":30}`, recAt.Add(3*time.Millisecond)),
		}
		mm := stageFilledDynamicMM(t, "tc-shapes-de", mocks, recAt)

		// Fixed clock tomorrow noon: changed amount refused; both valid calls served with ONE unclear notice.
		if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/schedule", "application/json",
			fmt.Sprintf(`{"perform_at":%q,"amount":999}`, liveNoon), nil)); st == http.StatusOK {
			t.Fatalf("tomorrow noon with changed amount must be refused, got 200")
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/schedule", "application/json",
			fmt.Sprintf(`{"perform_at":%q,"amount":100}`, liveNoon), nil)); st != http.StatusOK || b != `{"sched":1}` {
			t.Fatalf("tomorrow noon call 1: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/schedule", "application/json",
			fmt.Sprintf(`{"perform_at":%q,"amount":100}`, liveNoon), nil)); st != http.StatusOK || b != `{"sched":2}` {
			t.Fatalf("tomorrow noon call 2: status=%d body=%q", st, b)
		}
		unclearNotices := 0
		for _, e := range logs.All() {
			if strings.Contains(e.Message, "unclear dynamic request value") {
				unclearNotices++
			}
		}
		if unclearNotices != 1 {
			t.Fatalf("expected 1 unclear notice per set for fixed-clock calls, got %d", unclearNotices)
		}

		// 7 days and 30 days ahead: changed amount refused; matching served.
		for _, tc := range []struct {
			path, liveTS, want string
		}{
			{"/v1/ttl7", live7d, `{"ttl":7}`},
			{"/v1/ttl30", live30d, `{"ttl":30}`},
		} {
			if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", tc.path, "application/json",
				fmt.Sprintf(`{"expires_at":%q,"amount":999}`, tc.liveTS), nil)); st == http.StatusOK {
				t.Fatalf("%s with changed amount must be refused, got 200", tc.path)
			}
			if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", tc.path, "application/json",
				fmt.Sprintf(`{"expires_at":%q,"amount":100}`, tc.liveTS), nil)); st != http.StatusOK || b != tc.want {
				t.Fatalf("%s must be served: status=%d body=%q", tc.path, st, b)
			}
		}
	})

	t.Run("f_65_and_500_new_ids_in_recorded_order", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		makeUUID := func(seed int) string {
			return fmt.Sprintf("4a9c%04x-1b2e-4f8d-9a3c-7e5f2a1b%04x", (seed*41+13)&0xffff, (seed*73+19)&0xffff)
		}
		buildArr := func(n, seedBase int, mutateLast bool) string {
			var b strings.Builder
			b.WriteString(`{"items":[`)
			for i := 0; i < n; i++ {
				if i > 0 {
					b.WriteByte(',')
				}
				amt := 100 + i
				if mutateLast && i == n-1 {
					amt = 999999
				}
				fmt.Fprintf(&b, `{"id":%q,"amount":%d}`, makeUUID(seedBase+i), amt)
			}
			b.WriteString(`]}`)
			return b.String()
		}
		m65 := makeDynHTTPMock("arr-65", http.MethodPost, "api.local", "/v1/arr65", "application/json", buildArr(65, 100, false), `{"n":65}`, recAt)
		m500 := makeDynHTTPMock("arr-500", http.MethodPost, "api.local", "/v1/arr500", "application/json", buildArr(500, 1000, false), `{"n":500}`, recAt.Add(time.Millisecond))
		mm := stageFilledDynamicMM(t, "tc-shapes-f", []*models.Mock{m65, m500}, recAt)

		if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/arr65", "application/json", buildArr(65, 2000, true), nil)); st == http.StatusOK {
			t.Fatalf("65 new IDs with changed last amount must be refused, got 200")
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/arr65", "application/json", buildArr(65, 2100, false), nil)); st != http.StatusOK || b != `{"n":65}` {
			t.Fatalf("65 new IDs in recorded order must be served: status=%d body=%q", st, b)
		}
		if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/arr500", "application/json", buildArr(500, 3000, true), nil)); st == http.StatusOK {
			t.Fatalf("500 new IDs with changed last amount must be refused, got 200")
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/arr500", "application/json", buildArr(500, 4000, false), nil)); st != http.StatusOK || b != `{"n":500}` {
			t.Fatalf("500 new IDs in recorded order must be served: status=%d body=%q", st, b)
		}
	})

	t.Run("g_repeated_read_with_app_made_id_gets_own_last_answer", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "")
		h := httpint.New(zap.NewNop())
		m1 := makeDynHTTPMock("job-get-1", http.MethodGet, "api.local", "/v1/jobs/"+recU1+"?tenant=alpha", "", "",
			fmt.Sprintf(`{"id":%q,"step":1}`, recU1), recAt)
		m2 := makeDynHTTPMock("job-get-2", http.MethodGet, "api.local", "/v1/jobs/"+recU1+"?tenant=alpha", "", "",
			fmt.Sprintf(`{"id":%q,"step":2}`, recU1), recAt.Add(time.Second))
		for _, m := range []*models.Mock{m1, m2} {
			m.Spec.Metadata[models.MetadataLifetimeKey] = "per-test"
			m.TestModeInfo.Consume = models.ConsumeCursorSaturate
		}
		mm := stageFilledDynamicMM(t, "tc-shapes-g", []*models.Mock{m1, m2}, recAt)

		// Different static tenant query -> refused.
		if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "api.local", "/v1/jobs/"+liveU1+"?tenant=beta", "", "", nil)); st == http.StatusOK {
			t.Fatalf("repeated read with different tenant must be refused, got 200")
		}
		// Calls 1 -> step 1, 2 -> step 2, 3 (repeated read) -> test's own last answer (step 2) echoed with liveU1.
		for i, wantStep := range []int{1, 2, 2} {
			st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "api.local", "/v1/jobs/"+liveU1+"?tenant=alpha", "", "", nil))
			want := fmt.Sprintf(`{"id":%q,"step":%d}`, liveU1, wantStep)
			if st != http.StatusOK || b != want {
				t.Fatalf("repeated read call %d: status=%d body=%q, want %q", i+1, st, b, want)
			}
		}

		// Unstated-lifetime GET recording with an app-made ID: call 1 consumes
		// it out of the exact view, and call 2 repeats through
		// strictDynamicRepeatRead with the live ID echoed.
		mOnce := makeDynHTTPMock("job-get-once", http.MethodGet, "api.local", "/v1/once-jobs/"+recU1+"?tenant=alpha", "", "",
			fmt.Sprintf(`{"id":%q,"once":true}`, recU1), recAt)
		mmOnce := stageFilledDynamicMM(t, "tc-shapes-g-once", []*models.Mock{mOnce}, recAt)
		for i := 0; i < 2; i++ {
			st, b, _ := sendDynamicRawHTTP(t, h, mmOnce, makeRawReq(http.MethodGet, "api.local", "/v1/once-jobs/"+liveU1+"?tenant=alpha", "", "", nil))
			want := fmt.Sprintf(`{"id":%q,"once":true}`, liveU1)
			if st != http.StatusOK || b != want {
				t.Fatalf("consume-once dynamic repeat call %d: status=%d body=%q, want %q", i+1, st, b, want)
			}
		}
	})

	t.Run("h_same_test_opened_twice_with_other_new_ids", func(t *testing.T) {
		h := httpint.New(zap.NewNop())
		mm := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)

		runOnce := func(liveID string) {
			mPost := makeDynHTTPMock("reopen-post", http.MethodPost, "api.local", "/v1/reopen", "application/json",
				fmt.Sprintf(`{"id":%q,"amount":100}`, recU1), fmt.Sprintf(`{"id":%q,"ok":true}`, recU1), recAt)
			mGet := makeDynHTTPMock("reopen-get", http.MethodGet, "api.local", "/v1/reopen/"+recU1, "", "",
				fmt.Sprintf(`{"id":%q,"fetched":true}`, recU1), recAt.Add(time.Second))
			mocks := []*models.Mock{mPost, mGet}
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, m := range mocks {
					mc := m
					if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
						break
					}
				}
				return nil
			})
			mm.SetMocksWithWindow(mocks, nil, models.BaseTime, recAt.Add(time.Hour))
			mm.ServeExactTest("tc-reopen-same-name", mocks)

			if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/reopen", "application/json",
				fmt.Sprintf(`{"id":%q,"amount":999}`, liveID), nil)); st == http.StatusOK {
				t.Fatalf("reopened test with changed amount must be refused, got 200")
			}
			st1, b1, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/reopen", "application/json",
				fmt.Sprintf(`{"id":%q,"amount":100}`, liveID), nil))
			if st1 != http.StatusOK || b1 != fmt.Sprintf(`{"id":%q,"ok":true}`, liveID) {
				t.Fatalf("reopened test POST (%s): status=%d body=%q", liveID, st1, b1)
			}
			st2, b2, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "api.local", "/v1/reopen/"+liveID, "", "", nil))
			if st2 != http.StatusOK || b2 != fmt.Sprintf(`{"id":%q,"fetched":true}`, liveID) {
				t.Fatalf("reopened test GET (%s): status=%d body=%q", liveID, st2, b2)
			}
		}

		// Open the SAME test name twice with completely different live UUIDs.
		runOnce(liveU1)
		runOnce(liveU2)
	})
}

func sendKeepAliveRawHTTP(t *testing.T, h integrations.Integrations, mm integrations.MockMemDb, raws [][]byte) []struct {
	status int
	body   string
} {
	t.Helper()
	app, agent := net.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- h.MockOutgoing(ctx, agent, &models.ConditionalDstCfg{}, mm, models.OutgoingOptions{})
		_ = agent.Close()
	}()
	br := bufio.NewReader(app)
	out := make([]struct {
		status int
		body   string
	}, 0, len(raws))
	for i, raw := range raws {
		if _, err := app.Write(raw); err != nil {
			_ = app.Close()
			t.Fatalf("keep-alive write %d: %v (mockOutgoing: %v)", i+1, err, <-done)
		}
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			_ = app.Close()
			t.Fatalf("keep-alive read %d: %v (mockOutgoing: %v)", i+1, err, <-done)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		out = append(out, struct {
			status int
			body   string
		}{status: resp.StatusCode, body: string(b)})
	}
	_ = app.Close()
	<-done
	return out
}

func TestStrictHTTP_CombinationsCalendarBinarySessionAndColdCache(t *testing.T) {
	t0 := time.Now().UTC().Truncate(time.Second)
	recAt := t0.Add(-5 * time.Minute)

	t.Run("masked_plus_unclear_served_and_third_diff_refused", func(t *testing.T) {
		// Case 1: Secret-redacted JSON value + unclear cuid -> served with one
		// notice; changing a third business field is refused.
		core1, logs1 := observer.New(zap.InfoLevel)
		h1 := httpint.New(zap.New(core1))
		mSecret := makeDynHTTPMock("secret-plus-cuid", http.MethodPost, "api.local", "/v1/masked-combo", "application/json",
			`{"api_key":"[REDACTED]","trace_id":"cjld2cjxh0000qzrmn831i7rn","sku":"book"}`,
			`{"ok":"secret-combo"}`, recAt)
		mSecret.Noise = []string{`^\[REDACTED\]$`}
		mm1 := stageFilledDynamicMM(t, "tc-combo-secret-unclear", []*models.Mock{mSecret}, recAt)

		if st, _, _ := sendDynamicRawHTTP(t, h1, mm1, makeRawReq(http.MethodPost, "api.local", "/v1/masked-combo", "application/json",
			`{"api_key":"sk-live-secret-999","trace_id":"cjld2cjxh0001qzrmn831i9zz","sku":"pen"}`, nil)); st == http.StatusOK {
			t.Fatalf("secret-redacted + unclear + different sku must be refused, got 200")
		}
		st1, b1, _ := sendDynamicRawHTTP(t, h1, mm1, makeRawReq(http.MethodPost, "api.local", "/v1/masked-combo", "application/json",
			`{"api_key":"sk-live-secret-999","trace_id":"cjld2cjxh0001qzrmn831i9zz","sku":"book"}`, nil))
		if st1 != http.StatusOK || b1 != `{"ok":"secret-combo"}` {
			t.Fatalf("secret-redacted + unclear cuid: status=%d body=%q, want 200", st1, b1)
		}
		if n := len(logs1.FilterMessage("HTTP replay notice: served recording on unclear dynamic request value (reported once per set; values omitted)").All()); n != 1 {
			t.Fatalf("secret-redacted + unclear notices=%d, want 1", n)
		}

		// Case 2: PII-masked URL path segment (keployPII) using plain single-word
		// segments (/users/alice/orders -> /users/bob/orders) + unclear cuid in
		// JSON body -> served; changing a third field (sku) or a second path
		// segment is refused.
		core2, logs2 := observer.New(zap.InfoLevel)
		h2 := httpint.New(zap.New(core2))
		mPII := makeDynHTTPMock("pii-plus-cuid", http.MethodPost, "api.local", "/users/alice/orders", "application/json",
			`{"trace_id":"cjld2cjxh0000qzrmn831i7rn","sku":"book"}`,
			`{"ok":"pii-combo"}`, recAt)
		mPII.Spec.Metadata["keployPII"] = "v1:hash"
		// Bare keployPII stamp alone (no request URL masking field) must not
		// relax unmasked path segments; mark the masked URL path field as real
		// PII masking does in v3.13.23.
		mPII.Spec.Metadata["keployPIIFields"] = "name: request.url"
		mm2 := stageFilledDynamicMM(t, "tc-combo-pii-unclear", []*models.Mock{mPII}, recAt)

		if st, _, _ := sendDynamicRawHTTP(t, h2, mm2, makeRawReq(http.MethodPost, "api.local", "/users/bob/orders", "application/json",
			`{"trace_id":"cjld2cjxh0001qzrmn831i9zz","sku":"pen"}`, nil)); st == http.StatusOK {
			t.Fatalf("PII-masked path + unclear + different sku must be refused, got 200")
		}
		if st, _, _ := sendDynamicRawHTTP(t, h2, mm2, makeRawReq(http.MethodPost, "api.local", "/accounts/bob/orders", "application/json",
			`{"trace_id":"cjld2cjxh0001qzrmn831i9zz","sku":"book"}`, nil)); st == http.StatusOK {
			t.Fatalf("PII-masked path with TWO differing static segments must be refused, got 200")
		}
		st2, b2, _ := sendDynamicRawHTTP(t, h2, mm2, makeRawReq(http.MethodPost, "api.local", "/users/bob/orders", "application/json",
			`{"trace_id":"cjld2cjxh0001qzrmn831i9zz","sku":"book"}`, nil))
		if st2 != http.StatusOK || b2 != `{"ok":"pii-combo"}` {
			t.Fatalf("PII-masked path + unclear cuid: status=%d body=%q, want 200", st2, b2)
		}
		if n := len(logs2.FilterMessage("HTTP replay notice: served recording on unclear dynamic request value (reported once per set; values omitted)").All()); n != 1 {
			t.Fatalf("PII-masked + unclear notices=%d, want 1", n)
		}
	})

	t.Run("binary_pdf_zip_protobuf_image_and_chunked_served_with_one_notice", func(t *testing.T) {
		cases := []struct {
			name string
			ct   string
			rec  string
			live string
		}{
			{
				name: "ascii_pdf",
				ct:   "application/pdf",
				rec:  "%PDF-1.4\n1 0 obj\n<< /CreationDate (D:20261224100000Z) >>\nendobj\n%%EOF\n",
				live: "%PDF-1.4\n1 0 obj\n<< /CreationDate (D:20261224193000Z) >>\nendobj\n%%EOF\n",
			},
			{
				name: "zip_archive",
				ct:   "application/zip",
				rec:  "PK\x03\x04\x14\x00\x00\x00\x08\x00\xab\xcd\xef\xffrec-zip",
				live: "PK\x03\x04\x14\x00\x00\x00\x08\x00\x12\x34\x56\xfelive-zip",
			},
			{
				name: "protobuf_wire",
				ct:   "application/x-protobuf",
				rec:  "\x0a\x05alpha\x10\x01",
				live: "\x0a\x04beta\x10\x02",
			},
			{
				name: "png_image",
				ct:   "image/png",
				rec:  "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\xff\xfe01",
				live: "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\xfe\xff02",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				core, logs := observer.New(zap.InfoLevel)
				h := httpint.New(zap.New(core))
				m1 := makeDynHTTPMock("bin-"+tc.name+"-1", http.MethodPut, "files.local", "/upload/"+tc.name, tc.ct, tc.rec, `{"uploaded":1}`, recAt)
				m2 := makeDynHTTPMock("bin-"+tc.name+"-2", http.MethodPut, "files.local", "/upload/"+tc.name, tc.ct, tc.rec, `{"uploaded":2}`, recAt.Add(time.Second))
				mm := stageFilledDynamicMM(t, "tc-bin-"+tc.name, []*models.Mock{m1, m2}, recAt)

				if st, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPut, "files.local", "/upload/other", tc.ct, tc.live, nil)); st == http.StatusOK {
					t.Fatalf("%s with wrong path must be refused, got 200", tc.name)
				}
				st1, b1, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPut, "files.local", "/upload/"+tc.name, tc.ct, tc.live, nil))
				st2, b2, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPut, "files.local", "/upload/"+tc.name, tc.ct, tc.live, nil))
				if st1 != http.StatusOK || b1 != `{"uploaded":1}` || st2 != http.StatusOK || b2 != `{"uploaded":2}` {
					t.Fatalf("%s binary calls: (%d %q), (%d %q)", tc.name, st1, b1, st2, b2)
				}
				if n := len(logs.FilterMessage("binary body differs, not compared").All()); n != 1 {
					t.Fatalf("%s binary notices=%d, want 1", tc.name, n)
				}
			})
		}

		// Chunked binary upload (Transfer-Encoding: chunked across multiple chunks).
		coreC, logsC := observer.New(zap.InfoLevel)
		hC := httpint.New(zap.New(coreC))
		mChunk := makeDynHTTPMock("bin-chunked-pdf", http.MethodPost, "files.local", "/upload/chunked", "application/pdf",
			"%PDF-1.4\n%\xe2\xe3\xcf\xd3\nrecorded-chunk-payload\n%%EOF\n", `{"chunked":true}`, recAt)
		delete(mChunk.Spec.HTTPReq.Header, "Content-Length")
		mmC := stageFilledDynamicMM(t, "tc-bin-chunked", []*models.Mock{mChunk}, recAt)

		buildChunked := func(urlPath string, chunks []string) []byte {
			var buf bytes.Buffer
			buf.WriteString("POST " + urlPath + " HTTP/1.1\r\n")
			buf.WriteString("Host: files.local\r\n")
			buf.WriteString("User-Agent: Go-http-client/1.1\r\n")
			buf.WriteString("Content-Type: application/pdf\r\n")
			buf.WriteString("Transfer-Encoding: chunked\r\n\r\n")
			for _, ch := range chunks {
				fmt.Fprintf(&buf, "%x\r\n%s\r\n", len(ch), ch)
			}
			buf.WriteString("0\r\n\r\n")
			return buf.Bytes()
		}
		if st, _, _ := sendDynamicRawHTTP(t, hC, mmC, buildChunked("/upload/wrong", []string{"%PDF-1.4\n", "%\xe2\xe3\xcf\xd3\n", "live-body\n%%EOF\n"})); st == http.StatusOK {
			t.Fatalf("chunked binary with wrong path must be refused, got 200")
		}
		stC, bC, _ := sendDynamicRawHTTP(t, hC, mmC, buildChunked("/upload/chunked", []string{"%PDF-1.4\n", "%\xe2\xe3\xcf\xd3\n", "live-chunk-payload\n%%EOF\n"}))
		if stC != http.StatusOK || bC != `{"chunked":true}` {
			t.Fatalf("chunked binary upload: status=%d body=%q, want 200", stC, bC)
		}
		if n := len(logsC.FilterMessage("binary body differs, not compared").All()); n != 1 {
			t.Fatalf("chunked binary notices=%d, want 1", n)
		}
	})

	t.Run("calendar_month_and_year_in_path_and_json_key_names", func(t *testing.T) {
		anchorMid := time.Date(t0.Year(), t0.Month(), 15, 10, 0, 0, 0, time.UTC)
		recPrevMonth := anchorMid.AddDate(0, -1, 0)
		wrongMonth := anchorMid.AddDate(0, -4, 0)
		recMonthTok := recPrevMonth.Format("2006_01")
		curMonthTok := t0.Format("2006_01")
		wrongMonthTok := wrongMonth.Format("2006_01")

		coreM, logsM := observer.New(zap.InfoLevel)
		hM := httpint.New(zap.New(coreM))
		mMonthPath := makeDynHTTPMock("month-path", http.MethodGet, "analytics.local", "/v1/events_"+recMonthTok+"/summary", "", "", `{"partition":"month"}`, recPrevMonth)
		mMonthKey := makeDynHTTPMock("month-key", http.MethodPost, "analytics.local", "/v1/partitions", "application/json",
			fmt.Sprintf(`{"events_%s":{"count":5}}`, recMonthTok), `{"partition":"json-key"}`, recPrevMonth)
		mmM := stageFilledDynamicMM(t, "tc-cal-month", []*models.Mock{mMonthPath, mMonthKey}, recPrevMonth)

		// Path and JSON key date/month folders go to dynamicval (no parser-own
		// calendar refusal on paths/keys) and are served with one notice per set.
		stMP, bMP, _ := sendDynamicRawHTTP(t, hM, mmM, makeRawReq(http.MethodGet, "analytics.local", "/v1/events_"+curMonthTok+"/summary", "", "", nil))
		if stMP != http.StatusOK || bMP != `{"partition":"month"}` {
			t.Fatalf("month path events_%s -> events_%s: status=%d body=%q", recMonthTok, curMonthTok, stMP, bMP)
		}
		stMK, bMK, _ := sendDynamicRawHTTP(t, hM, mmM, makeRawReq(http.MethodPost, "analytics.local", "/v1/partitions", "application/json",
			fmt.Sprintf(`{"events_%s":{"count":5}}`, curMonthTok), nil))
		if stMK != http.StatusOK || bMK != `{"partition":"json-key"}` {
			t.Fatalf("month JSON key events_%s -> events_%s: status=%d body=%q", recMonthTok, curMonthTok, stMK, bMK)
		}
		mWrongMonth := makeDynHTTPMock("month-path-other", http.MethodGet, "analytics.local", "/v1/other-events_"+recMonthTok+"/summary", "", "", `{"partition":"other-month"}`, recPrevMonth)
		mmOtherM := stageFilledDynamicMM(t, "tc-cal-month-other", []*models.Mock{mWrongMonth}, recPrevMonth)
		if st, b, _ := sendDynamicRawHTTP(t, hM, mmOtherM, makeRawReq(http.MethodGet, "analytics.local", "/v1/other-events_"+wrongMonthTok+"/summary", "", "", nil)); st != http.StatusOK || b != `{"partition":"other-month"}` {
			t.Fatalf("date folder path events_%s -> events_%s must be served with one notice: status=%d body=%q", recMonthTok, wrongMonthTok, st, b)
		}
		if n := len(logsM.FilterMessage("HTTP replay notice: served recording on unclear dynamic request value (reported once per set; values omitted)").All()); n == 0 {
			t.Fatalf("expected unclear notice for path/key date folders, got 0")
		}

		// Date folders with full ISO dates are served with one notice via dynamicval.
		recDateSeg := recPrevMonth.Format("2006-01") + "-15"
		liveDateSeg := t0.Format("2006-01") + "-15"
		if liveDateSeg == t0.Format("2006-01-02") {
			recDateSeg = recPrevMonth.Format("2006-01") + "-14"
			liveDateSeg = t0.Format("2006-01") + "-14"
		}
		mFullDate := makeDynHTTPMock("full-date-folder", http.MethodGet, "analytics.local", "/v1/logs_"+recDateSeg, "", "", `{"day":true}`, recPrevMonth)
		mmFD := stageFilledDynamicMM(t, "tc-cal-fulldate", []*models.Mock{mFullDate}, recPrevMonth)
		if st, b, _ := sendDynamicRawHTTP(t, hM, mmFD, makeRawReq(http.MethodGet, "analytics.local", "/v1/logs_"+liveDateSeg, "", "", nil)); st != http.StatusOK || b != `{"day":true}` {
			t.Fatalf("date folder logs_%s -> logs_%s must be served with one notice: status=%d body=%q", recDateSeg, liveDateSeg, st, b)
		}

		// Plain numeric year in a non-calendar business field stays refused by
		// dynamicval, while calendar year fields and year-prefixed path
		// segments move with the clock and serve with one notice.
		recPrevYear := anchorMid.AddDate(-1, 0, 0)
		recYearTok := recPrevYear.Format("2006")
		curYearTok := t0.Format("2006")

		hY := httpint.New(zap.NewNop())
		mYearPath := makeDynHTTPMock("year-path", http.MethodGet, "analytics.local", "/reports/yr_"+recYearTok+"/annual", "", "", `{"annual":true}`, recPrevYear)
		mYearBiz := makeDynHTTPMock("year-biz-val", http.MethodPost, "analytics.local", "/reports/model", "application/json",
			fmt.Sprintf(`{"invoice_number":"%s"}`, recYearTok), `{"filtered":true}`, recPrevYear)
		mYearCal := makeDynHTTPMock("year-cal-val", http.MethodPost, "analytics.local", "/reports/filter", "application/json",
			fmt.Sprintf(`{"fiscal_year":"%s"}`, recYearTok), `{"filtered":true}`, recPrevYear)
		mmY := stageFilledDynamicMM(t, "tc-cal-year", []*models.Mock{mYearPath, mYearBiz, mYearCal}, recPrevYear)

		if st, _, _ := sendDynamicRawHTTP(t, hY, mmY, makeRawReq(http.MethodPost, "analytics.local", "/reports/model", "application/json",
			fmt.Sprintf(`{"invoice_number":"%s"}`, curYearTok), nil)); st == http.StatusOK {
			t.Fatalf("changing plain number in non-calendar JSON business field must be refused by dynamicval, got 200")
		}
		if st, b, _ := sendDynamicRawHTTP(t, hY, mmY, makeRawReq(http.MethodPost, "analytics.local", "/reports/filter", "application/json",
			fmt.Sprintf(`{"fiscal_year":"%s"}`, curYearTok), nil)); st != http.StatusOK || b != `{"filtered":true}` {
			t.Fatalf("calendar fiscal_year moving with clock must be served: status=%d body=%q", st, b)
		}
		stY, bY, _ := sendDynamicRawHTTP(t, hY, mmY, makeRawReq(http.MethodGet, "analytics.local", "/reports/yr_"+curYearTok+"/annual", "", "", nil))
		if stY != http.StatusOK || bY != `{"annual":true}` {
			t.Fatalf("year folder path /reports/yr_%s -> /reports/yr_%s: status=%d body=%q", recYearTok, curYearTok, stY, bY)
		}
	})

	t.Run("repeated_read_inside_persistent_session_connection_matches_outside", func(t *testing.T) {
		sessionHdr := map[string]string{"Cookie": "sid=sess-alpha-1", "Connection": "keep-alive"}
		makePair := func(testID string) *MockManager {
			m1 := makeDynHTTPMock("sess-get-1", http.MethodGet, "app.local", "/v1/profile", "", "", `{"step":1}`, recAt)
			m2 := makeDynHTTPMock("sess-get-2", http.MethodGet, "app.local", "/v1/profile", "", "", `{"step":2}`, recAt.Add(time.Second))
			m1.Spec.HTTPReq.Header["Cookie"] = "sid=sess-alpha-1"
			m2.Spec.HTTPReq.Header["Cookie"] = "sid=sess-alpha-1"
			return stageFilledDynamicMM(t, testID, []*models.Mock{m1, m2}, recAt)
		}

		// Separate connections (outside persistent session).
		hSep := httpint.New(zap.NewNop())
		mmSep := makePair("tc-sess-sep")
		raw := makeRawReq(http.MethodGet, "app.local", "/v1/profile", "", "", sessionHdr)
		sepResults := make([]struct {
			status int
			body   string
		}, 3)
		for i := 0; i < 3; i++ {
			st, b, _ := sendDynamicRawHTTP(t, hSep, mmSep, raw)
			sepResults[i].status, sepResults[i].body = st, b
		}

		// Single persistent keep-alive connection (inside session).
		hKA := httpint.New(zap.NewNop())
		mmKA := makePair("tc-sess-ka")
		kaResults := sendKeepAliveRawHTTP(t, hKA, mmKA, [][]byte{raw, raw, raw})

		if kaResults[0].status != http.StatusOK || kaResults[0].body != `{"step":1}` ||
			kaResults[1].status != http.StatusOK || kaResults[1].body != `{"step":2}` {
			t.Fatalf("keep-alive session calls 1-2 must serve step 1 & step 2, got (%d %q), (%d %q)",
				kaResults[0].status, kaResults[0].body, kaResults[1].status, kaResults[1].body)
		}
		for i := 0; i < 3; i++ {
			if kaResults[i].status != sepResults[i].status || kaResults[i].body != sepResults[i].body {
				t.Fatalf("repeated READ call %d mismatch: keep-alive=(%d %q) vs separate=(%d %q)",
					i+1, kaResults[i].status, kaResults[i].body, sepResults[i].status, sepResults[i].body)
			}
		}
	})

	t.Run("fractional_epoch_short_hex_stateful_post_and_cross_user_repeat_isolation", func(t *testing.T) {
		// 1. Fractional Unix epoch path segments, short pure-hex path segments,
		// and 6-digit YYYYMM segments must reach dynamic matching instead of
		// being rejected by static-route or file-extension pre-filters.
		recEpoch := fmt.Sprintf("%d.000100", recAt.Unix())
		liveEpoch := fmt.Sprintf("%d.000200", t0.Unix())
		anchorMid := time.Date(t0.Year(), t0.Month(), 15, 10, 0, 0, 0, time.UTC)
		recCompactYM := anchorMid.AddDate(0, -1, 0).Format("200601")
		curCompactYM := t0.Format("200601")

		h := httpint.New(zap.NewNop())
		mEpoch := makeDynHTTPMock("frac-epoch", http.MethodGet, "chat.local", "/v1/messages/"+recEpoch, "", "", `{"epoch":"ok"}`, recAt)
		mHex := makeDynHTTPMock("short-hex", http.MethodGet, "chat.local", "/v1/tokens/abcdef1234567890", "", "", `{"hex":"ok"}`, recAt)
		mYM := makeDynHTTPMock("compact-ym", http.MethodGet, "chat.local", "/reports/events_"+recCompactYM+"/totals", "", "", `{"ym":"ok"}`, anchorMid.AddDate(0, -1, 0))
		mm := stageFilledDynamicMM(t, "tc-route-filters", []*models.Mock{mEpoch, mHex, mYM}, anchorMid.AddDate(0, -1, 0))

		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "chat.local", "/v1/messages/"+liveEpoch, "", "", nil)); st != http.StatusOK || b != `{"epoch":"ok"}` {
			t.Fatalf("fractional epoch path %s -> %s: status=%d body=%q", recEpoch, liveEpoch, st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "chat.local", "/v1/tokens/fedcba0987654321", "", "", nil)); st != http.StatusOK || b != `{"hex":"ok"}` {
			t.Fatalf("short pure-hex path: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "chat.local", "/reports/events_"+curCompactYM+"/totals", "", "", nil)); st != http.StatusOK || b != `{"ym":"ok"}` {
			t.Fatalf("6-digit YYYYMM folder path events_%s -> events_%s: status=%d body=%q", recCompactYM, curCompactYM, st, b)
		}

		// 2. Non-exact-view stateful ConsumeCursorSaturate POST sequence (mock
		// replay with SetExactMatching(true)): call 1 -> seq 1, call 2 -> seq 2.
		const rU1 = "550e8400-e29b-41d4-a716-446655440101"
		const rU2 = "6ba7b810-9dad-41d1-80b4-00c04fd43102"
		const lU1 = "7c9e6679-7425-40de-944b-e07fc1f90101"
		const lU2 = "f47ac10b-58cc-4372-a567-0e02b2c3d102"
		p1 := makeDynHTTPMock("st-post-1", http.MethodPost, "orders.local", "/v1/seq", "application/json",
			fmt.Sprintf(`{"req_id":%q,"item":"book"}`, rU1), `{"seq":1}`, recAt)
		p2 := makeDynHTTPMock("st-post-2", http.MethodPost, "orders.local", "/v1/seq", "application/json",
			fmt.Sprintf(`{"req_id":%q,"item":"book"}`, rU2), `{"seq":2}`, recAt.Add(time.Second))
		for _, pm := range []*models.Mock{p1, p2} {
			pm.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
			pm.TestModeInfo.Consume = models.ConsumeCursorSaturate
		}
		mmSeq := NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmSeq.Close)
		mmSeq.ResetForReplaySession()
		mmSeq.ArmSetFence()
		mmSeq.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, pm := range []*models.Mock{p1, p2} {
				mc := pm
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					break
				}
			}
			return nil
		})
		mmSeq.SetMocksWithWindow([]*models.Mock{p1, p2}, nil, models.BaseTime, recAt.Add(time.Hour))
		mmSeq.SetExactMatching(true)

		stP1, bP1, _ := sendDynamicRawHTTP(t, h, mmSeq, makeRawReq(http.MethodPost, "orders.local", "/v1/seq", "application/json",
			fmt.Sprintf(`{"req_id":%q,"item":"book"}`, lU1), nil))
		stP2, bP2, _ := sendDynamicRawHTTP(t, h, mmSeq, makeRawReq(http.MethodPost, "orders.local", "/v1/seq", "application/json",
			fmt.Sprintf(`{"req_id":%q,"item":"book"}`, lU2), nil))
		if stP1 != http.StatusOK || bP1 != `{"seq":1}` || stP2 != http.StatusOK || bP2 != `{"seq":2}` {
			t.Fatalf("stateful ConsumeCursorSaturate POST sequence: call1=(%d %q) call2=(%d %q), want seq 1 then seq 2", stP1, bP1, stP2, bP2)
		}

		// 3. Cross-user repeat-GET isolation: Alice consumes GET /v1/account;
		// Bob's unrecorded GET /v1/account must be refused (502), never served
		// Alice's consumed response.
		mAlice := makeDynHTTPMock("acct-alice", http.MethodGet, "acct.local", "/v1/account", "", "", `{"owner":"alice"}`, recAt)
		mAlice.Spec.HTTPReq.Header["Authorization"] = "Bearer alice-secret"
		mmUsers := stageFilledDynamicMM(t, "tc-cross-user-repeat", []*models.Mock{mAlice}, recAt)
		stAlice, bAlice, _ := sendDynamicRawHTTP(t, h, mmUsers, makeRawReq(http.MethodGet, "acct.local", "/v1/account", "", "", map[string]string{"Authorization": "Bearer alice-secret"}))
		if stAlice != http.StatusOK || bAlice != `{"owner":"alice"}` {
			t.Fatalf("alice GET failed: status=%d body=%q", stAlice, bAlice)
		}
		if stBob, bBob, _ := sendDynamicRawHTTP(t, h, mmUsers, makeRawReq(http.MethodGet, "acct.local", "/v1/account", "", "", map[string]string{"Authorization": "Bearer bob-secret"})); stBob == http.StatusOK {
			t.Fatalf("bob unrecorded GET must never receive alice's consumed response, got 200 body=%q", bBob)
		}
	})
}

func TestStrictHTTP_NameDigitDifferencesFiveDigitNoticeAndCurrentMonth(t *testing.T) {
	t0 := time.Now().UTC().Truncate(time.Second)
	recAt := t0.Add(-5 * time.Minute)
	anchorMid := time.Date(t0.Year(), t0.Month(), 15, 10, 0, 0, 0, time.UTC)
	recPrevMonth := anchorMid.AddDate(0, -1, 0)
	recMonthTok := recPrevMonth.Format("2006_01")
	curMonthTok := t0.Format("2006_01")

	core, logs := observer.New(zap.InfoLevel)
	h := httpint.New(zap.New(core))

	mOldEventsPath := makeDynHTTPMock("old-events-path", http.MethodGet, "api.local", "/v1/tables/events_2020_01", "", "", `{"old":"path"}`, recAt)
	mOldEventsKey := makeDynHTTPMock("old-events-key", http.MethodPost, "api.local", "/v1/query", "application/json",
		`{"events_2020_01":{"limit":10}}`, `{"old":"key"}`, recAt)
	mV2OldEvents := makeDynHTTPMock("v2-old-events", http.MethodGet, "api.local", "/v1/tables/v2_2020_01", "", "", `{"old":"v2"}`, recAt)
	mTenantPath := makeDynHTTPMock("tenant-path", http.MethodGet, "api.local", "/v1/tenants/tenant_17", "", "", `{"tenant":"17"}`, recAt)
	mTenantKey := makeDynHTTPMock("tenant-key", http.MethodPost, "api.local", "/v1/tenant-cfg", "application/json",
		`{"tenant_17":{"tier":"pro"}}`, `{"tenant":"17-key"}`, recAt)
	mBatchPath := makeDynHTTPMock("batch-5dig-path", http.MethodGet, "api.local", "/v1/batches/tmp_123456", "", "", `{"batch":"path"}`, recAt)
	mBatchExtPath := makeDynHTTPMock("batch-6dig-ext", http.MethodGet, "api.local", "/v1/files/tmp_123456.json", "", "", `{"batch":"ext"}`, recAt)
	mBatchKey := makeDynHTTPMock("batch-5dig-key", http.MethodPost, "api.local", "/v1/batch-run", "application/json",
		`{"batch_12345":{"active":true}}`, `{"batch":"key"}`, recAt)
	mSignedTok := makeDynHTTPMock("signed-dot-tok", http.MethodGet, "api.local", "/verify/eyJhbGciOiJub25lIn0.aB3x9K2m", "", "", `{"verified":true}`, recAt)
	mCurMonthPath := makeDynHTTPMock("cur-month-path", http.MethodGet, "api.local", "/v1/tables/events_"+recMonthTok, "", "", `{"cur":"month-path"}`, recPrevMonth)
	mCurMonthKey := makeDynHTTPMock("cur-month-key", http.MethodPost, "api.local", "/v1/month-query", "application/json",
		fmt.Sprintf(`{"events_%s":{"active":true}}`, recMonthTok), `{"cur":"month-key"}`, recPrevMonth)

	mm := stageFilledDynamicMM(t, "tc-name-digit-rules", []*models.Mock{
		mOldEventsPath, mOldEventsKey, mV2OldEvents,
		mTenantPath, mTenantKey,
		mBatchPath, mBatchExtPath, mBatchKey, mSignedTok,
		mCurMonthPath, mCurMonthKey,
	}, recPrevMonth)

	// 1. Names containing digits in URL paths and JSON keys go to dynamicval
	// (no parser-own short-digit or calendar refusal on paths/keys) and serve
	// with one unclear notice per set; plain-word changes remain refused by dynamicval.
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "api.local", "/v1/tables/events_2020_02", "", "", nil)); st != http.StatusOK || b != `{"old":"path"}` {
		t.Fatalf("events_2020_01 vs events_2020_02 in path must be served with one notice: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "api.local", "/v1/tables/v2_2020_02", "", "", nil)); st != http.StatusOK || b != `{"old":"v2"}` {
		t.Fatalf("v2_2020_01 vs v2_2020_02 in path must be served with one notice: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/query", "application/json", `{"events_2020_02":{"limit":10}}`, nil)); st != http.StatusOK || b != `{"old":"key"}` {
		t.Fatalf("events_2020_01 vs events_2020_02 in JSON key must be served with one notice: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "api.local", "/v1/tenants/tenant_42", "", "", nil)); st != http.StatusOK || b != `{"tenant":"17"}` {
		t.Fatalf("tenant_17 vs tenant_42 in path must be served with one notice: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/tenant-cfg", "application/json", `{"tenant_42":{"tier":"pro"}}`, nil)); st != http.StatusOK || b != `{"tenant":"17-key"}` {
		t.Fatalf("tenant_17 vs tenant_42 in JSON key must be served with one notice: status=%d body=%q", st, b)
	}

	// 2. Month-suffixed path and JSON key (events_<prevMonth> -> events_<curMonth>)
	// are served via dynamicval.
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "api.local", "/v1/tables/events_"+curMonthTok, "", "", nil)); st != http.StatusOK || b != `{"cur":"month-path"}` {
		t.Fatalf("current month path events_%s -> events_%s: status=%d body=%q", recMonthTok, curMonthTok, st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/month-query", "application/json",
		fmt.Sprintf(`{"events_%s":{"active":true}}`, curMonthTok), nil)); st != http.StatusOK || b != `{"cur":"month-key"}` {
		t.Fatalf("current month JSON key events_%s -> events_%s: status=%d body=%q", recMonthTok, curMonthTok, st, b)
	}

	// 3. Plain numbers of 5+ digits in a name (tmp_123456 -> tmp_654321,
	// batch_12345 -> batch_67890) and 2-part dotted signed tokens
	// (/verify/<payload>.<8-char-alnum-sig>) are served with one unclear notice
	// per set.
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "api.local", "/v1/batches/tmp_654321", "", "", nil)); st != http.StatusOK || b != `{"batch":"path"}` {
		t.Fatalf("5+ digit name in path tmp_123456 -> tmp_654321: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "api.local", "/v1/files/tmp_654321.json", "", "", nil)); st != http.StatusOK || b != `{"batch":"ext"}` {
		t.Fatalf("6-digit name with extension tmp_123456.json -> tmp_654321.json: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/batch-run", "application/json", `{"batch_67890":{"active":true}}`, nil)); st != http.StatusOK || b != `{"batch":"key"}` {
		t.Fatalf("5-digit name in JSON key batch_12345 -> batch_67890: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "api.local", "/verify/eyJhbGciOiJub25lIn0.zQ7pL4nW", "", "", nil)); st != http.StatusOK || b != `{"verified":true}` {
		t.Fatalf("2-part dotted signed token must not be rejected as file extension: status=%d body=%q", st, b)
	}
	if n := len(logs.FilterMessage("HTTP replay notice: served recording on unclear dynamic request value (reported once per set; values omitted)").All()); n != 9 {
		t.Fatalf("expected 9 route-scoped unclear notices across distinct routes, got %d", n)
	}

	// 4. 70-item JSON array (>64 bipartite cap) with 68 equal elements and 2
	// swapped dynamic UUID elements MUST be served via equal-pairs-first
	// cancellation before bipartite matching; changing 1 business value MUST be
	// refused.
	buildLargeArr := func(swap bool, badBiz bool, uA, uB string) string {
		var sb strings.Builder
		sb.WriteString(`{"rows":[`)
		for i := 0; i < 68; i++ {
			if i > 0 {
				sb.WriteByte(',')
			}
			amt := 100 + i
			if badBiz && i == 67 {
				amt = 99999
			}
			fmt.Fprintf(&sb, `{"seq":%d,"amt":%d}`, i, amt)
		}
		if swap {
			fmt.Fprintf(&sb, `,{"seq":69,"req_id":%q},{"seq":68,"req_id":%q}]}`, uB, uA)
		} else {
			fmt.Fprintf(&sb, `,{"seq":68,"req_id":%q},{"seq":69,"req_id":%q}]}`, uA, uB)
		}
		return sb.String()
	}
	const rArrA = "550e8400-e29b-41d4-a716-446655440701"
	const rArrB = "6ba7b810-9dad-41d1-80b4-00c04fd43702"
	const lArrA = "7c9e6679-7425-40de-944b-e07fc1f90701"
	const lArrB = "f47ac10b-58cc-4372-a567-0e02b2c3d702"
	mArr70 := makeDynHTTPMock("arr-70-equal-first", http.MethodPost, "api.local", "/v1/arr70", "application/json",
		buildLargeArr(false, false, rArrA, rArrB), `{"arr70":true}`, recAt)
	mmArr := stageFilledDynamicMM(t, "tc-arr70-equal-first", []*models.Mock{mArr70}, recAt)
	if st, _, _ := sendDynamicRawHTTP(t, h, mmArr, makeRawReq(http.MethodPost, "api.local", "/v1/arr70", "application/json", buildLargeArr(true, true, lArrA, lArrB), nil)); st == http.StatusOK {
		t.Fatalf("70-item array with changed business amount must be refused, got 200")
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mmArr, makeRawReq(http.MethodPost, "api.local", "/v1/arr70", "application/json", buildLargeArr(true, false, lArrA, lArrB), nil)); st != http.StatusOK || b != `{"arr70":true}` {
		t.Fatalf("70-item array with 68 equal + 2 swapped dynamic items must be served: status=%d body=%q", st, b)
	}

	// 5. Dynamic prefixes before a trailing calendar month (<uuid>_2026_12 and
	// batch_12345_2026_12) and JSON values with embedded timestamps or durations
	// ("export_2026-12-24T10:00:00Z.csv", "42ms") MUST be served (no false
	// refusal from calendar prefix or short-digit name checks).
	mUUIDCal := makeDynHTTPMock("uuid-cal-prefix", http.MethodGet, "api.local", "/v1/jobs/"+rArrA+"_"+curMonthTok, "", "", `{"job":"uuid-cal"}`, recAt)
	mBatchCal := makeDynHTTPMock("batch-cal-prefix", http.MethodGet, "api.local", "/v1/batch-jobs/batch_12345_"+curMonthTok, "", "", `{"job":"batch-cal"}`, recAt)
	mAffixTS := makeDynHTTPMock("affix-ts-and-dur", http.MethodPost, "api.local", "/v1/stats-report", "application/json",
		`{"filename":"export_2026-12-24T10:00:00Z.csv","latency":"42ms","sku":"book"}`, `{"metrics":true}`, recAt)
	mmDynCal := stageFilledDynamicMM(t, "tc-dyn-cal-and-values", []*models.Mock{mUUIDCal, mBatchCal, mAffixTS}, recAt)

	if st, b, _ := sendDynamicRawHTTP(t, h, mmDynCal, makeRawReq(http.MethodGet, "api.local", "/v1/jobs/"+lArrA+"_"+curMonthTok, "", "", nil)); st != http.StatusOK || b != `{"job":"uuid-cal"}` {
		t.Fatalf("UUID prefix before calendar month must be served: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mmDynCal, makeRawReq(http.MethodGet, "api.local", "/v1/batch-jobs/batch_67890_"+curMonthTok, "", "", nil)); st != http.StatusOK || b != `{"job":"batch-cal"}` {
		t.Fatalf("5+ digit prefix before calendar month must be served: status=%d body=%q", st, b)
	}
	if st, _, _ := sendDynamicRawHTTP(t, h, mmDynCal, makeRawReq(http.MethodPost, "api.local", "/v1/stats-report", "application/json",
		`{"filename":"export_2026-12-24T10:05:00Z.csv","latency":"87ms","sku":"pen"}`, nil)); st == http.StatusOK {
		t.Fatalf("stats report with changed business sku must be refused, got 200")
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mmDynCal, makeRawReq(http.MethodPost, "api.local", "/v1/stats-report", "application/json",
		`{"filename":"export_2026-12-24T10:05:00Z.csv","latency":"87ms","sku":"book"}`, nil)); st != http.StatusOK || b != `{"metrics":true}` {
		t.Fatalf("affixed timestamp filename and duration value must be served: status=%d body=%q", st, b)
	}
}

// TestStrictHTTP_ListWordGuardDatesAndPairLimits verifies:
// (a) an unordered list search never pairs a plain word with an ID, token, or
// timestamp ([uuid, "pending", time] vs [new uuid, "shipped", time] refused),
// (b) dot-separated dates (2026.12.24) and month-name dates (24-Dec-2026) work
// across JSON values and path segments,
// (c) rolling dates at any distance (-5y/-7y/-18y, +2y, 24-month first-of-month,
// last month period, and older dates) go straight to dynamicval and serve with
// one notice, and
// (d) hitting a comparison limit inside a pair check produces no pair.
func TestStrictHTTP_ListWordGuardDatesAndPairLimits(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	h := httpint.New(zap.New(core))
	now := time.Now().UTC().Truncate(time.Second)
	anchorMid := time.Date(now.Year(), now.Month(), 15, 12, 0, 0, 0, time.UTC)
	recAt := anchorMid.AddDate(0, -1, 0) // fixed mid-month anchor, safe on the 31st

	const recUUID = "550e8400-e29b-41d4-a716-446655440801"
	const liveUUID = "7c9e6679-7425-40de-944b-e07fc1f90801"
	recTS := recAt.Format(time.RFC3339)
	liveTS := now.Format(time.RFC3339)

	// (a) Unordered JSON array and multi-value query: when both sides have
	// unmatched plain words ("pending" vs "shipped"), plain words never pair
	// with UUID/time; single-item or one-sided random code without digits
	// (e.g. ["kqzpxw"] -> ["k3zp1w"]) is judged like a single value via dynamicval.
	mList := makeDynHTTPMock("list-word-guard", http.MethodPost, "api.local", "/v1/list-word-guard", "application/json",
		fmt.Sprintf(`{"items":[%q,"pending",%q]}`, recUUID, recTS), `{"list":"ok"}`, recAt)
	mQueryList := makeDynHTTPMock("query-word-guard", http.MethodGet, "api.local",
		"/v1/qlist?tag="+recUUID+"&tag=pending", "", "", `{"qlist":"ok"}`, recAt)
	mCode1 := makeDynHTTPMock("list-single-code", http.MethodPost, "api.local", "/v1/codes1", "application/json",
		`{"codes":["kqzpxw"]}`, `{"c1":"ok"}`, recAt)
	mCode2 := makeDynHTTPMock("list-two-code", http.MethodPost, "api.local", "/v1/codes2", "application/json",
		fmt.Sprintf(`{"codes":["kqzpxw",%q]}`, recUUID), `{"c2":"ok"}`, recAt)
	mQCode := makeDynHTTPMock("query-single-code", http.MethodGet, "api.local",
		"/v1/qcode?tag=same&tag=kqzpxw", "", "", `{"qc":"ok"}`, recAt)
	mmA := stageFilledDynamicMM(t, "tc-list-word-guard", []*models.Mock{mList, mQueryList, mCode1, mCode2, mQCode}, recAt)

	if st, _, _ := sendDynamicRawHTTP(t, h, mmA, makeRawReq(http.MethodPost, "api.local", "/v1/list-word-guard", "application/json",
		fmt.Sprintf(`{"items":[%q,"shipped",%q]}`, liveUUID, liveTS), nil)); st == http.StatusOK {
		t.Fatalf("[uuid, pending, time] vs [new uuid, shipped, time] must be refused, got 200")
	}
	if st, _, _ := sendDynamicRawHTTP(t, h, mmA, makeRawReq(http.MethodPost, "api.local", "/v1/list-word-guard", "application/json",
		fmt.Sprintf(`{"items":["shipped",%q,%q]}`, liveUUID, liveTS), nil)); st == http.StatusOK {
		t.Fatalf("reordered [shipped, new uuid, time] must be refused, got 200")
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mmA, makeRawReq(http.MethodPost, "api.local", "/v1/list-word-guard", "application/json",
		fmt.Sprintf(`{"items":["pending",%q,%q]}`, liveTS, liveUUID), nil)); st != http.StatusOK || b != `{"list":"ok"}` {
		t.Fatalf("reordered same word with new uuid and time must be served: status=%d body=%q", st, b)
	}
	if st, _, _ := sendDynamicRawHTTP(t, h, mmA, makeRawReq(http.MethodGet, "api.local",
		"/v1/qlist?tag=shipped&tag="+liveUUID, "", "", nil)); st == http.StatusOK {
		t.Fatalf("multi-value query changing plain word pending->shipped must be refused, got 200")
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mmA, makeRawReq(http.MethodGet, "api.local",
		"/v1/qlist?tag=pending&tag="+liveUUID, "", "", nil)); st != http.StatusOK || b != `{"qlist":"ok"}` {
		t.Fatalf("reordered multi-value query keeping plain word with new uuid must be served: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mmA, makeRawReq(http.MethodPost, "api.local", "/v1/codes1", "application/json",
		`{"codes":["k3zp1w"]}`, nil)); st != http.StatusOK || b != `{"c1":"ok"}` {
		t.Fatalf("single-element random code list kqzpxw->k3zp1w must be served with one notice: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mmA, makeRawReq(http.MethodPost, "api.local", "/v1/codes2", "application/json",
		fmt.Sprintf(`{"codes":[%q,"k3zp1w"]}`, liveUUID), nil)); st != http.StatusOK || b != `{"c2":"ok"}` {
		t.Fatalf("two-element list with one digitless random code + uuid must serve with one notice: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mmA, makeRawReq(http.MethodGet, "api.local",
		"/v1/qcode?tag=same&tag=k3zp1w", "", "", nil)); st != http.StatusOK || b != `{"qc":"ok"}` {
		t.Fatalf("single remaining unmatched query item kqzpxw->k3zp1w must serve with one notice: status=%d body=%q", st, b)
	}

	// (b) & (c) Dot dates, month-name dates, rolling dates at any distance
	// (-5y, -7y, -18y, +2y, 24-month first-of-month, older dates, last month
	// period) all go straight to dynamicval and serve with one notice (no
	// parser-own date-distance refusal).
	recDot := recAt.Format("2006.01.02")
	liveDot := now.Format("2006.01.02")
	recMonName := recAt.Format("02-Jan-2006")
	liveMonName := now.Format("02-Jan-2006")
	rec2yDot := recAt.AddDate(2, 0, 0).Format("2006.01.02")
	live2yDot := now.AddDate(2, 0, 0).Format("2006.01.02")
	rec2yMon := recAt.AddDate(2, 0, 0).Format("02-Jan-2006")
	live2yMon := now.AddDate(2, 0, 0).Format("02-Jan-2006")
	rec2yISO := recAt.AddDate(2, 0, 0).Format(time.RFC3339)
	live2yISO := now.AddDate(2, 0, 0).Format(time.RFC3339)
	recLastMonth := recAt.AddDate(0, -1, 0).Format("2006_01")
	liveLastMonth := anchorMid.AddDate(0, -1, 0).Format("2006_01")

	mDotToday := makeDynHTTPMock("dot-date-today", http.MethodGet, "api.local", "/v1/dot/"+recDot, "", "", `{"dot":"today"}`, recAt)
	mMonToday := makeDynHTTPMock("mon-date-today", http.MethodGet, "api.local", "/v1/mon/"+recMonName, "", "", `{"mon":"today"}`, recAt)
	mTwoYr := makeDynHTTPMock("two-years-ahead", http.MethodPost, "api.local", "/v1/certs", "application/json",
		fmt.Sprintf(`{"dot":%q,"mon":%q,"exp":%q,"plan":"pro"}`, rec2yDot, rec2yMon, rec2yISO), `{"cert":"ok"}`, recAt)
	mLastMonth := makeDynHTTPMock("last-month-period", http.MethodGet, "api.local", "/v1/billing/period_"+recLastMonth, "", "", `{"period":"prev"}`, recAt)
	mOldDates := makeDynHTTPMock("old-dates-body", http.MethodPost, "api.local", "/v1/archive", "application/json",
		`{"dot":"2020.01.15","mon":"15-Jan-2020","iso":"2020-01-15","ts":"2020-01-15T10:00:00Z"}`, `{"archive":"ok"}`, recAt)
	mLongHistory := makeDynHTTPMock("long-rolling-history", http.MethodPost, "api.local", "/v1/history", "application/json",
		`{"y5":"2021-11-25","y7":"2019-11-25","y18":"2008-11-25","plaid":"2024-11-01"}`, `{"hist":"ok"}`, recAt)
	mmBC := stageFilledDynamicMM(t, "tc-dates-and-distance", []*models.Mock{mDotToday, mMonToday, mTwoYr, mLastMonth, mOldDates, mLongHistory}, recAt)

	if st, b, _ := sendDynamicRawHTTP(t, h, mmBC, makeRawReq(http.MethodGet, "api.local", "/v1/dot/"+liveDot, "", "", nil)); st != http.StatusOK || b != `{"dot":"today"}` {
		t.Fatalf("dot date must be served: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mmBC, makeRawReq(http.MethodGet, "api.local", "/v1/mon/"+liveMonName, "", "", nil)); st != http.StatusOK || b != `{"mon":"today"}` {
		t.Fatalf("month-name date must be served: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mmBC, makeRawReq(http.MethodPost, "api.local", "/v1/certs", "application/json",
		fmt.Sprintf(`{"dot":%q,"mon":%q,"exp":%q,"plan":"pro"}`, live2yDot, live2yMon, live2yISO), nil)); st != http.StatusOK || b != `{"cert":"ok"}` {
		t.Fatalf("two years ahead dates must be served with one notice: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mmBC, makeRawReq(http.MethodGet, "api.local", "/v1/billing/period_"+liveLastMonth, "", "", nil)); st != http.StatusOK || b != `{"period":"prev"}` {
		t.Fatalf("last month period must be served with one notice: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mmBC, makeRawReq(http.MethodPost, "api.local", "/v1/history", "application/json",
		`{"y5":"2021-12-25","y7":"2019-12-25","y18":"2008-12-25","plaid":"2024-12-01"}`, nil)); st != http.StatusOK || b != `{"hist":"ok"}` {
		t.Fatalf("5y/7y/18y rolling history and 24-month first-of-month dates must be served with one notice: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mmBC, makeRawReq(http.MethodPost, "api.local", "/v1/archive", "application/json",
		`{"dot":"2020.05.20","mon":"20-May-2020","iso":"2020-05-20","ts":"2020-05-20T10:00:00Z"}`, nil)); st != http.StatusOK || b != `{"archive":"ok"}` {
		t.Fatalf("older dates must be served with one notice via dynamicval: status=%d body=%q", st, b)
	}
	if logs.FilterMessageSnippet("unclear").Len() == 0 && logs.Len() == 0 {
		t.Fatalf("expected at least one unclear notice log for date serves")
	}

	// (d) Used-up depth/size limits resolve to Unclear (served with one notice
	// naming the limit), equal over the limit is served without notice, and a
	// proven Different field before the limit stays refused.
	wrapNested := func(leaf string, depth int) string {
		cur := fmt.Sprintf(`{"trace":%q}`, leaf)
		for i := 0; i < depth; i++ {
			b, _ := json.Marshal(map[string]string{"inner": cur})
			cur = string(b)
		}
		return cur
	}
	deepRec := wrapNested(recUUID, 5)
	deepLive := wrapNested(liveUUID, 5)
	recDeepBody, _ := json.Marshal(map[string]any{"currency": "USD", "items": []string{recUUID, deepRec}})
	liveDeepEqual := string(recDeepBody)
	liveDeepFresh, _ := json.Marshal(map[string]any{"currency": "USD", "items": []string{deepLive, liveUUID}})
	liveDeepProvenDiff, _ := json.Marshal(map[string]any{"currency": "EUR", "items": []string{deepLive, liveUUID}})
	bigPad := strings.Repeat("x", 17000)
	recBigBody, _ := json.Marshal(map[string]any{"currency": "USD", "items": []string{recUUID, "marker", bigPad + "-" + recUUID}})
	liveBigEqual := string(recBigBody)
	liveBigFresh, _ := json.Marshal(map[string]any{"currency": "USD", "items": []string{"marker", bigPad + "-" + liveUUID, liveUUID}})
	liveBigProvenDiff, _ := json.Marshal(map[string]any{"currency": "EUR", "items": []string{"marker", bigPad + "-" + liveUUID, liveUUID}})

	mDeepEq := makeDynHTTPMock("pair-limit-depth-eq", http.MethodPost, "api.local", "/v1/pair-limit-depth", "application/json",
		string(recDeepBody), `{"deep":"eq"}`, recAt)
	mDeepFresh := makeDynHTTPMock("pair-limit-depth-fresh", http.MethodPost, "api.local", "/v1/pair-limit-depth", "application/json",
		string(recDeepBody), `{"deep":"fresh"}`, recAt.Add(time.Millisecond))
	mBigEq := makeDynHTTPMock("pair-limit-size-eq", http.MethodPost, "api.local", "/v1/pair-limit-size", "application/json",
		string(recBigBody), `{"big":"eq"}`, recAt.Add(2*time.Millisecond))
	mBigFresh := makeDynHTTPMock("pair-limit-size-fresh", http.MethodPost, "api.local", "/v1/pair-limit-size", "application/json",
		string(recBigBody), `{"big":"fresh"}`, recAt.Add(3*time.Millisecond))
	mmD := stageFilledDynamicMM(t, "tc-pair-limits", []*models.Mock{mDeepEq, mDeepFresh, mBigEq, mBigFresh}, recAt)

	// Equal over limit -> served exact without notice.
	logsBeforeEq := logs.Len()
	if st, b, _ := sendDynamicRawHTTP(t, h, mmD, makeRawReq(http.MethodPost, "api.local", "/v1/pair-limit-depth", "application/json",
		liveDeepEqual, nil)); st != http.StatusOK || b != `{"deep":"eq"}` {
		t.Fatalf("equal over nested-JSON depth limit must be served exact: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mmD, makeRawReq(http.MethodPost, "api.local", "/v1/pair-limit-size", "application/json",
		liveBigEqual, nil)); st != http.StatusOK || b != `{"big":"eq"}` {
		t.Fatalf("equal over value-length limit must be served exact: status=%d body=%q", st, b)
	}
	if logs.Len() != logsBeforeEq {
		t.Fatalf("equal requests over limit must emit 0 notices, got %d", logs.Len()-logsBeforeEq)
	}
	// Proven Different before limit -> refused.
	if st, _, _ := sendDynamicRawHTTP(t, h, mmD, makeRawReq(http.MethodPost, "api.local", "/v1/pair-limit-depth", "application/json",
		string(liveDeepProvenDiff), nil)); st == http.StatusOK {
		t.Fatalf("proven currency diff before nested-JSON depth limit must be refused, got 200")
	}
	if st, _, _ := sendDynamicRawHTTP(t, h, mmD, makeRawReq(http.MethodPost, "api.local", "/v1/pair-limit-size", "application/json",
		string(liveBigProvenDiff), nil)); st == http.StatusOK {
		t.Fatalf("proven currency diff before value-length limit must be refused, got 200")
	}
	// Fresh ID hitting limit -> served with notice naming the limit.
	if st, b, _ := sendDynamicRawHTTP(t, h, mmD, makeRawReq(http.MethodPost, "api.local", "/v1/pair-limit-depth", "application/json",
		string(liveDeepFresh), nil)); st != http.StatusOK || b != `{"deep":"fresh"}` {
		t.Fatalf("fresh id hitting nested-JSON depth limit must be served with notice: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mmD, makeRawReq(http.MethodPost, "api.local", "/v1/pair-limit-size", "application/json",
		string(liveBigFresh), nil)); st != http.StatusOK || b != `{"big":"fresh"}` {
		t.Fatalf("fresh id hitting value-length limit must be served with notice: status=%d body=%q", st, b)
	}

	// (e) Repeated look-alike UNCLEAR calls, token-bounded JSON echo, dynamic
	// body URL hosts vs static domain swap, body content with short digits,
	// Elasticsearch NDJSON bulk, equal-but-reordered bodies, and aws-chunked /
	// UTF-8 octet-stream bodies.
	mHook1 := makeDynHTTPMock("unclear-hook-1", http.MethodPost, "api.local", "/v1/job-hook", "application/json",
		`{"event":"done","took":"1ms"}`, `{"total":"12ms","ok":1}`, recAt)
	mHook2 := makeDynHTTPMock("unclear-hook-2", http.MethodPost, "api.local", "/v1/job-hook", "application/json",
		`{"event":"done","took":"1ms"}`, `{"total":"12ms","ok":2}`, recAt.Add(time.Second))
	mCBHost := makeDynHTTPMock("cb-host-container", http.MethodPost, "api.local", "/v1/register-cb", "application/json",
		`{"callbackUrl":"http://3f2a9b1c4d5e:8080/cb/run-17","plan":"pro"}`, `{"cb":"ok"}`, recAt)
	mCBPort := makeDynHTTPMock("cb-host-port", http.MethodPost, "api.local", "/v1/register-port", "application/json",
		`{"callbackUrl":"http://127.0.0.1:41234/cb"}`, `{"port":"ok"}`, recAt)
	mCBIPToHost := makeDynHTTPMock("cb-ip-to-host", http.MethodPost, "api.local", "/v1/register-iphost", "application/json",
		`{"callbackUrl":"http://10.0.1.5:8080/cb"}`, `{"iphost":"ok"}`, recAt)
	mCBCGNAT := makeDynHTTPMock("cb-cgnat-ip", http.MethodPost, "api.local", "/v1/register-cgnat", "application/json",
		`{"callbackUrl":"http://100.64.12.7:8080/cb"}`, `{"cgnat":"ok"}`, recAt)
	mCBPubIP := makeDynHTTPMock("cb-public-ip", http.MethodPost, "api.local", "/v1/register-pubip", "application/json",
		`{"callbackUrl":"http://203.0.113.10:8080/cb"}`, `{"pubip":"ok"}`, recAt)
	mCBEC2Host := makeDynHTTPMock("cb-ec2-4label", http.MethodPost, "api.local", "/v1/register-ec2", "application/json",
		`{"callbackUrl":"http://10.0.1.5:8080/cb"}`, `{"ec2":"ok"}`, recAt)
	mCBDomain := makeDynHTTPMock("cb-host-domain", http.MethodPost, "api.local", "/v1/register-domain", "application/json",
		`{"callbackUrl":"https://acme.example.com/cb"}`, `{"dom":"ok"}`, recAt)
	mTxtDur := makeDynHTTPMock("text-frac-dur", http.MethodPost, "api.local", "/v1/ntfy", "text/plain",
		"backup done in 1.2ms", `{"ntfy":"ok"}`, recAt)
	var recMP bytes.Buffer
	recMPW := multipart.NewWriter(&recMP)
	_ = recMPW.SetBoundary("b-photo")
	fw, _ := recMPW.CreateFormFile("file", "photo_17.png")
	_, _ = fw.Write([]byte("img-bytes"))
	_ = recMPW.Close()
	mPhoto := makeDynHTTPMock("mp-photo", http.MethodPost, "api.local", "/v1/upload",
		"multipart/form-data; boundary=b-photo", recMP.String(), `{"up":"ok"}`, recAt)

	mmE := stageFilledDynamicMM(t, "tc-unclear-and-body-urls",
		[]*models.Mock{mHook1, mHook2, mCBHost, mCBPort, mCBIPToHost, mCBCGNAT, mCBPubIP, mCBEC2Host, mCBDomain, mTxtDur, mPhoto}, recAt)

	if st, b, _ := sendDynamicRawHTTP(t, h, mmE, makeRawReq(http.MethodPost, "api.local", "/v1/job-hook", "application/json",
		`{"event":"done","took":"2ms"}`, nil)); st != http.StatusOK || b != `{"total":"12ms","ok":1}` {
		t.Fatalf("first unclear look-alike call must serve without echoing 1ms->2ms into 12ms: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mmE, makeRawReq(http.MethodPost, "api.local", "/v1/job-hook", "application/json",
		`{"event":"done","took":"3ms"}`, nil)); st != http.StatusOK || b != `{"total":"12ms","ok":2}` {
		t.Fatalf("second unclear look-alike call must not conflict on pair memory: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mmE, makeRawReq(http.MethodPost, "api.local", "/v1/register-cb", "application/json",
		`{"callbackUrl":"http://9a8b7c6d5e4f:8080/cb/run-18","plan":"pro"}`, nil)); st != http.StatusOK || b != `{"cb":"ok"}` {
		t.Fatalf("container-id callback URL host and body URL path run-17->run-18 must be served: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mmE, makeRawReq(http.MethodPost, "api.local", "/v1/register-port", "application/json",
		`{"callbackUrl":"http://127.0.0.1:52345/cb"}`, nil)); st != http.StatusOK || b != `{"port":"ok"}` {
		t.Fatalf("same-host ephemeral port callback URL must be served: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mmE, makeRawReq(http.MethodPost, "api.local", "/v1/register-iphost", "application/json",
		`{"callbackUrl":"http://worker-7d4b9f:8080/cb"}`, nil)); st != http.StatusOK || b != `{"iphost":"ok"}` {
		t.Fatalf("private IP to pod hostname callback URL must be served with one notice: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mmE, makeRawReq(http.MethodPost, "api.local", "/v1/register-cgnat", "application/json",
		`{"callbackUrl":"http://100.64.30.9:8080/cb"}`, nil)); st != http.StatusOK || b != `{"cgnat":"ok"}` {
		t.Fatalf("CGNAT 100.64.x.x IPv4 callback URL must be served with one notice: status=%d body=%q", st, b)
	}
	if st, _, _ := sendDynamicRawHTTP(t, h, mmE, makeRawReq(http.MethodPost, "api.local", "/v1/register-pubip", "application/json",
		`{"callbackUrl":"http://198.51.100.20:8080/cb"}`, nil)); st == http.StatusOK {
		t.Fatalf("different public IPv4 callback URL must be refused, got 200")
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mmE, makeRawReq(http.MethodPost, "api.local", "/v1/register-pubip", "application/json",
		`{"callbackUrl":"http://127.0.0.1:8080/cb"}`, nil)); st != http.StatusOK || b != `{"pubip":"ok"}` {
		t.Fatalf("public IPv4 to loopback callback URL must be served with one notice: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mmE, makeRawReq(http.MethodPost, "api.local", "/v1/register-ec2", "application/json",
		`{"callbackUrl":"http://ip-10-0-1-5.eu-west-1.compute.internal:8080/cb"}`, nil)); st != http.StatusOK || b != `{"ec2":"ok"}` {
		t.Fatalf("IPv4 to 4-label EC2 hostname callback URL must be served with one notice: status=%d body=%q", st, b)
	}
	if st, _, _ := sendDynamicRawHTTP(t, h, mmE, makeRawReq(http.MethodPost, "api.local", "/v1/register-domain", "application/json",
		`{"callbackUrl":"https://evil.example.com/cb"}`, nil)); st == http.StatusOK {
		t.Fatalf("different static domain callback URL must be refused, got 200")
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mmE, makeRawReq(http.MethodPost, "api.local", "/v1/ntfy", "text/plain",
		"backup done in 3.4ms", nil)); st != http.StatusOK || b != `{"ntfy":"ok"}` {
		t.Fatalf("text/plain fractional duration 1.2ms->3.4ms must be served: status=%d body=%q", st, b)
	}
	var liveMP bytes.Buffer
	liveMPW := multipart.NewWriter(&liveMP)
	_ = liveMPW.SetBoundary("b-photo")
	fwL, _ := liveMPW.CreateFormFile("file", "photo_842.png")
	_, _ = fwL.Write([]byte("img-bytes"))
	_ = liveMPW.Close()
	if st, b, _ := sendDynamicRawHTTP(t, h, mmE, makeRawReq(http.MethodPost, "api.local", "/v1/upload",
		"multipart/form-data; boundary=b-photo", liveMP.String(), nil)); st != http.StatusOK || b != `{"up":"ok"}` {
		t.Fatalf("multipart filename photo_17.png->photo_842.png must be served: status=%d body=%q", st, b)
	}

	// Token-bounded UNCLEAR echo preserving valid JSON when a skipped prefix
	// hit precedes a whole-token hit ("export-20261224" inside
	// "export-20261224T101500Z.csv" followed by standalone "export-20261224").
	mBounded := makeDynHTTPMock("bounded-echo", http.MethodPost, "api.local", "/v1/bounded-echo", "application/json",
		`{"name":"export-20261224"}`, `{"file":"export-20261224T101500Z.csv","name":"export-20261224"}`, recAt)
	// Elasticsearch _bulk under application/json & vnd.elasticsearch+x-ndjson,
	// equal-but-reordered NDJSON / stringified JSON / XML, and aws-chunked /
	// UTF-8 octet-stream bodies.
	mESJSON := makeDynHTTPMock("es-bulk-json", http.MethodPost, "es.local", "/_bulk", "application/json",
		fmt.Sprintf("{\"index\":{\"_id\":%q}}\n{\"msg\":\"audit\",\"sku\":\"book\"}\n", recUUID), `{"errors":false}`, recAt)
	mESVnd := makeDynHTTPMock("es-bulk-vnd", http.MethodPost, "es.local", "/_msearch", "application/vnd.elasticsearch+x-ndjson",
		"{\"index\":\"logs\"}\n{\"a\":1,\"b\":2}\n", `{"responses":[]}`, recAt)
	mReordStr := makeDynHTTPMock("reord-str-json", http.MethodPost, "api.local", "/v1/reord-str", "application/json",
		`{"payload":"{\"a\":1,\"b\":2}"}`, `{"reord":"str"}`, recAt)
	mReordXML := makeDynHTTPMock("reord-xml", http.MethodPost, "api.local", "/v1/reord-xml", "application/xml",
		`<item a="1" b="2">ok</item>`, `<ok/>`, recAt)
	mOctetCSV := makeDynHTTPMock("octet-csv", http.MethodPut, "s3.local", "/bucket/report.csv", "application/octet-stream",
		"ts,val\n"+recTS+",100\n", `{"put":"csv"}`, recAt)
	mAWSChunk := makeDynHTTPMock("aws-chunked-s3", http.MethodPut, "s3.local", "/bucket/doc.txt", "application/octet-stream",
		"5;chunk-signature=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\r\nhello\r\n0;chunk-signature=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb\r\n\r\n",
		`{"put":"chunked"}`, recAt)
	mAWSChunkJSON := makeDynHTTPMock("aws-chunked-json", http.MethodPut, "s3.local", "/bucket/config.json", "application/json",
		"b;chunk-signature=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\r\n{\"ok\":true}\r\n0;chunk-signature=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb\r\n\r\n",
		`{"put":"chunked-json"}`, recAt)
	var recMPJSON bytes.Buffer
	recMPJW := multipart.NewWriter(&recMPJSON)
	_ = recMPJW.SetBoundary("b-mpjson")
	jh := make(textproto.MIMEHeader)
	jh.Set("Content-Disposition", `form-data; name="meta"`)
	jh.Set("Content-Type", "application/json")
	jp, _ := recMPJW.CreatePart(jh)
	_, _ = jp.Write([]byte(`{"a":1,"b":2}`))
	_ = recMPJW.Close()
	mReordMPJSON := makeDynHTTPMock("reord-mp-json", http.MethodPost, "api.local", "/v1/reord-mp",
		"multipart/form-data; boundary=b-mpjson", recMPJSON.String(), `{"reord":"mp"}`, recAt)
	mmF := stageFilledDynamicMM(t, "tc-echo-ndjson-reord-s3",
		[]*models.Mock{mBounded, mESJSON, mESVnd, mReordStr, mReordXML, mOctetCSV, mAWSChunk, mAWSChunkJSON, mReordMPJSON}, recAt)

	wantBounded := `{"file":"export-20261224T101500Z.csv","name":"export-20261225"}`
	if st, b, _ := sendDynamicRawHTTP(t, h, mmF, makeRawReq(http.MethodPost, "api.local", "/v1/bounded-echo", "application/json",
		`{"name":"export-20261225"}`, nil)); st != http.StatusOK || b != wantBounded || !json.Valid([]byte(b)) {
		t.Fatalf("token-bounded unclear echo must preserve prefix and valid JSON: status=%d body=%q want %q", st, b, wantBounded)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mmF, makeRawReq(http.MethodPost, "es.local", "/_bulk", "application/json",
		fmt.Sprintf("{\"index\":{\"_id\":%q}}\n{\"sku\":\"book\",\"msg\":\"audit\"}\n", liveUUID), nil)); st != http.StatusOK || b != `{"errors":false}` {
		t.Fatalf("ES _bulk under application/json with fresh _id must be served: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mmF, makeRawReq(http.MethodPost, "es.local", "/_msearch", "application/vnd.elasticsearch+x-ndjson",
		"{\"index\":\"logs\"}\n{\"b\":2,\"a\":1}\n", nil)); st != http.StatusOK || b != `{"responses":[]}` {
		t.Fatalf("ES _msearch equal-but-reordered NDJSON must be served: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mmF, makeRawReq(http.MethodPost, "api.local", "/v1/reord-str", "application/json",
		`{"payload":"{\"b\":2,\"a\":1}"}`, nil)); st != http.StatusOK || b != `{"reord":"str"}` {
		t.Fatalf("equal-but-reordered stringified JSON must be served: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mmF, makeRawReq(http.MethodPost, "api.local", "/v1/reord-xml", "application/xml",
		`<item b="2" a="1">ok</item>`, nil)); st != http.StatusOK || b != `<ok/>` {
		t.Fatalf("equal-but-reordered XML attributes must be served: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mmF, makeRawReq(http.MethodPut, "s3.local", "/bucket/report.csv", "application/octet-stream",
		"ts,val\n"+liveTS+",100\n", nil)); st != http.StatusOK || b != `{"put":"csv"}` {
		t.Fatalf("UTF-8 CSV under application/octet-stream with new timestamp must be served: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mmF, makeRawReq(http.MethodPut, "s3.local", "/bucket/doc.txt", "application/octet-stream",
		"5;chunk-signature=cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc\r\nhello\r\n0;chunk-signature=dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd\r\n\r\n", nil)); st != http.StatusOK || b != `{"put":"chunked"}` {
		t.Fatalf("aws-chunked upload with fresh chunk-signature and equal payload must be served: status=%d body=%q", st, b)
	}
	if st, b, _ := sendDynamicRawHTTP(t, h, mmF, makeRawReq(http.MethodPut, "s3.local", "/bucket/config.json", "application/json",
		"b;chunk-signature=cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc\r\n{\"ok\":true}\r\n0;chunk-signature=dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd\r\n\r\n", nil)); st != http.StatusOK || b != `{"put":"chunked-json"}` {
		t.Fatalf("aws-chunked application/json upload with fresh chunk-signature must be served: status=%d body=%q", st, b)
	}
	var liveMPJSON bytes.Buffer
	liveMPJW := multipart.NewWriter(&liveMPJSON)
	_ = liveMPJW.SetBoundary("b-mpjson")
	jhL := make(textproto.MIMEHeader)
	jhL.Set("Content-Disposition", `form-data; name="meta"`)
	jhL.Set("Content-Type", "application/json")
	jpL, _ := liveMPJW.CreatePart(jhL)
	_, _ = jpL.Write([]byte(`{"b":2,"a":1}`))
	_ = liveMPJW.Close()
	if st, b, _ := sendDynamicRawHTTP(t, h, mmF, makeRawReq(http.MethodPost, "api.local", "/v1/reord-mp",
		"multipart/form-data; boundary=b-mpjson", liveMPJSON.String(), nil)); st != http.StatusOK || b != `{"reord":"mp"}` {
		t.Fatalf("equal-but-reordered multipart form-data JSON part must be served: status=%d body=%q", st, b)
	}
}

// TestStrictHTTP_MapOrderInsideSingleCall verifies that all map-built HTTP
// request shapes (query params, form-urlencoded, multipart/form-data, JSON
// object fields, and JSON batch arrays) with 2 and 4 entries are served when
// reordered and refused when a single business value changes, while positional
// multipart/related remains order-sensitive.
func TestStrictHTTP_MapOrderInsideSingleCall(t *testing.T) {
	h := httpint.New(zap.NewNop())
	recAt := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

	buildMPForm := func(boundary string, fields [][2]string) (string, string) {
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		_ = w.SetBoundary(boundary)
		for _, kv := range fields {
			_ = w.WriteField(kv[0], kv[1])
		}
		_ = w.Close()
		return "multipart/form-data; boundary=" + boundary, buf.String()
	}
	buildMPRelated := func(boundary string, parts [][2]string) (string, string) {
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		_ = w.SetBoundary(boundary)
		for _, pt := range parts {
			hdr := make(textproto.MIMEHeader)
			hdr.Set("Content-Type", pt[0])
			p, _ := w.CreatePart(hdr)
			_, _ = p.Write([]byte(pt[1]))
		}
		_ = w.Close()
		return "multipart/related; boundary=" + boundary, buf.String()
	}

	mp2RecCT, mp2RecBody := buildMPForm("b-rec-2", [][2]string{{"alpha", "one"}, {"beta", "two"}})
	mp2LiveCT, mp2LiveBody := buildMPForm("b-live-2", [][2]string{{"beta", "two"}, {"alpha", "one"}})
	mp2DiffCT, mp2DiffBody := buildMPForm("b-diff-2", [][2]string{{"beta", "changed"}, {"alpha", "one"}})

	mp4RecCT, mp4RecBody := buildMPForm("b-rec-4", [][2]string{
		{"alpha", "one"}, {"beta", "two"}, {"gamma", "three"}, {"delta", "four"},
	})
	mp4LiveCT, mp4LiveBody := buildMPForm("b-live-4", [][2]string{
		{"delta", "four"}, {"beta", "two"}, {"alpha", "one"}, {"gamma", "three"},
	})
	mp4DiffCT, mp4DiffBody := buildMPForm("b-diff-4", [][2]string{
		{"delta", "four"}, {"beta", "two"}, {"alpha", "one"}, {"gamma", "wrong"},
	})

	mpDynRecCT, mpDynRecBody := buildMPForm("b-dyn-rec", [][2]string{
		{"alpha", "one"}, {"req_id", "11111111-1111-4111-8111-111111111111"}, {"beta", "two"}, {"gamma", "three"},
	})
	mpDynLiveCT, mpDynLiveBody := buildMPForm("b-dyn-live", [][2]string{
		{"gamma", "three"}, {"beta", "two"}, {"req_id", "22222222-2222-4222-8222-222222222222"}, {"alpha", "one"},
	})
	mpDynDiffCT, mpDynDiffBody := buildMPForm("b-dyn-diff", [][2]string{
		{"gamma", "three"}, {"beta", "wrong"}, {"req_id", "33333333-3333-4333-8333-333333333333"}, {"alpha", "one"},
	})

	relRecCT, relRecBody := buildMPRelated("b-rel-rec", [][2]string{
		{"application/json", `{"name":"doc.txt"}`}, {"text/plain", "hello"},
	})
	relSwappedCT, relSwappedBody := buildMPRelated("b-rel-swap", [][2]string{
		{"text/plain", "hello"}, {"application/json", `{"name":"doc.txt"}`},
	})

	type shapeCase struct {
		name     string
		method   string
		recURL   string
		recCT    string
		recBody  string
		liveURL  string
		liveCT   string
		liveBody string
		diffURL  string
		diffCT   string
		diffBody string
		respBody string
	}
	cases := []shapeCase{
		{
			name:     "query-2",
			method:   http.MethodGet,
			recURL:   "/v1/q2?a=one&b=two",
			liveURL:  "/v1/q2?b=two&a=one",
			diffURL:  "/v1/q2?b=other&a=one",
			respBody: `{"shape":"q2"}`,
		},
		{
			name:     "query-4",
			method:   http.MethodGet,
			recURL:   "/v1/q4?a=one&b=two&c=three&d=four",
			liveURL:  "/v1/q4?d=four&b=two&a=one&c=three",
			diffURL:  "/v1/q4?d=four&b=two&a=one&c=other",
			respBody: `{"shape":"q4"}`,
		},
		{
			name:     "form-2",
			method:   http.MethodPost,
			recURL:   "/v1/f2",
			recCT:    "application/x-www-form-urlencoded",
			recBody:  "a=one&b=two",
			liveURL:  "/v1/f2",
			liveCT:   "application/x-www-form-urlencoded",
			liveBody: "b=two&a=one",
			diffURL:  "/v1/f2",
			diffCT:   "application/x-www-form-urlencoded",
			diffBody: "b=other&a=one",
			respBody: `{"shape":"f2"}`,
		},
		{
			name:     "form-4",
			method:   http.MethodPost,
			recURL:   "/v1/f4",
			recCT:    "application/x-www-form-urlencoded",
			recBody:  "a=one&b=two&c=three&d=four",
			liveURL:  "/v1/f4",
			liveCT:   "application/x-www-form-urlencoded",
			liveBody: "d=four&b=two&a=one&c=three",
			diffURL:  "/v1/f4",
			diffCT:   "application/x-www-form-urlencoded",
			diffBody: "d=four&b=two&a=one&c=other",
			respBody: `{"shape":"f4"}`,
		},
		{
			name:     "multipart-form-2",
			method:   http.MethodPost,
			recURL:   "/v1/mp2",
			recCT:    mp2RecCT,
			recBody:  mp2RecBody,
			liveURL:  "/v1/mp2",
			liveCT:   mp2LiveCT,
			liveBody: mp2LiveBody,
			diffURL:  "/v1/mp2",
			diffCT:   mp2DiffCT,
			diffBody: mp2DiffBody,
			respBody: `{"shape":"mp2"}`,
		},
		{
			name:     "multipart-form-4",
			method:   http.MethodPost,
			recURL:   "/v1/mp4",
			recCT:    mp4RecCT,
			recBody:  mp4RecBody,
			liveURL:  "/v1/mp4",
			liveCT:   mp4LiveCT,
			liveBody: mp4LiveBody,
			diffURL:  "/v1/mp4",
			diffCT:   mp4DiffCT,
			diffBody: mp4DiffBody,
			respBody: `{"shape":"mp4"}`,
		},
		{
			name:     "multipart-form-4-dynamic",
			method:   http.MethodPost,
			recURL:   "/v1/mp4-dyn",
			recCT:    mpDynRecCT,
			recBody:  mpDynRecBody,
			liveURL:  "/v1/mp4-dyn",
			liveCT:   mpDynLiveCT,
			liveBody: mpDynLiveBody,
			diffURL:  "/v1/mp4-dyn",
			diffCT:   mpDynDiffCT,
			diffBody: mpDynDiffBody,
			respBody: `{"shape":"mp4-dyn"}`,
		},
		{
			name:     "json-fields-2",
			method:   http.MethodPost,
			recURL:   "/v1/j2",
			recCT:    "application/json",
			recBody:  `{"a":"one","b":"two"}`,
			liveURL:  "/v1/j2",
			liveCT:   "application/json",
			liveBody: `{"b":"two","a":"one"}`,
			diffURL:  "/v1/j2",
			diffCT:   "application/json",
			diffBody: `{"b":"other","a":"one"}`,
			respBody: `{"shape":"j2"}`,
		},
		{
			name:     "json-fields-4",
			method:   http.MethodPost,
			recURL:   "/v1/j4",
			recCT:    "application/json",
			recBody:  `{"a":"one","b":"two","c":"three","d":"four"}`,
			liveURL:  "/v1/j4",
			liveCT:   "application/json",
			liveBody: `{"d":"four","b":"two","a":"one","c":"three"}`,
			diffURL:  "/v1/j4",
			diffCT:   "application/json",
			diffBody: `{"d":"four","b":"two","a":"one","c":"other"}`,
			respBody: `{"shape":"j4"}`,
		},
		{
			name:     "batch-array-2",
			method:   http.MethodPost,
			recURL:   "/v1/b2",
			recCT:    "application/json",
			recBody:  `{"ops":[{"k":"a","v":"one"},{"k":"b","v":"two"}]}`,
			liveURL:  "/v1/b2",
			liveCT:   "application/json",
			liveBody: `{"ops":[{"k":"b","v":"two"},{"k":"a","v":"one"}]}`,
			diffURL:  "/v1/b2",
			diffCT:   "application/json",
			diffBody: `{"ops":[{"k":"b","v":"other"},{"k":"a","v":"one"}]}`,
			respBody: `{"shape":"b2"}`,
		},
		{
			name:     "batch-array-4",
			method:   http.MethodPost,
			recURL:   "/v1/b4",
			recCT:    "application/json",
			recBody:  `[{"k":"a","v":"one"},{"k":"b","v":"two"},{"k":"c","v":"three"},{"k":"d","v":"four"}]`,
			liveURL:  "/v1/b4",
			liveCT:   "application/json",
			liveBody: `[{"k":"d","v":"four"},{"k":"b","v":"two"},{"k":"a","v":"one"},{"k":"c","v":"three"}]`,
			diffURL:  "/v1/b4",
			diffCT:   "application/json",
			diffBody: `[{"k":"d","v":"four"},{"k":"b","v":"two"},{"k":"a","v":"one"},{"k":"c","v":"other"}]`,
			respBody: `{"shape":"b4"}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mmServe := stageFilledDynamicMM(t, "map-order-serve-"+tc.name, []*models.Mock{
				makeDynHTTPMock("m-"+tc.name, tc.method, "api.local", tc.recURL, tc.recCT, tc.recBody, tc.respBody, recAt),
			}, recAt)
			if st, b, _ := sendDynamicRawHTTP(t, h, mmServe, makeRawReq(tc.method, "api.local", tc.liveURL, tc.liveCT, tc.liveBody, nil)); st != http.StatusOK || b != tc.respBody {
				t.Fatalf("%s reordered must be served: status=%d body=%q", tc.name, st, b)
			}

			mmDiff := stageFilledDynamicMM(t, "map-order-diff-"+tc.name, []*models.Mock{
				makeDynHTTPMock("m-"+tc.name+"-d", tc.method, "api.local", tc.recURL, tc.recCT, tc.recBody, tc.respBody, recAt),
			}, recAt)
			if st, b, _ := sendDynamicRawHTTP(t, h, mmDiff, makeRawReq(tc.method, "api.local", tc.diffURL, tc.diffCT, tc.diffBody, nil)); st == http.StatusOK {
				t.Fatalf("%s with one changed value must be refused, got 200 body=%q", tc.name, b)
			}
		})
	}

	// Positional multipart/related must stay order-sensitive.
	mmRel := stageFilledDynamicMM(t, "map-order-rel", []*models.Mock{
		makeDynHTTPMock("m-rel", http.MethodPost, "api.local", "/v1/upload-rel", relRecCT, relRecBody, `{"rel":"ok"}`, recAt),
	}, recAt)
	if st, b, _ := sendDynamicRawHTTP(t, h, mmRel, makeRawReq(http.MethodPost, "api.local", "/v1/upload-rel", relSwappedCT, relSwappedBody, nil)); st == http.StatusOK {
		t.Fatalf("multipart/related with swapped positional parts must be refused, got 200 body=%q", b)
	}
}

// TestStrictHTTP_RealMockManagerCachesWindowSwitchAndClaimRefusal exercises
// shrinkingStrictCache, uniformKeyedSessionCache, learnedSkipCache, and
// bucketHasNoOwned through a real MockManager across SetCurrentTestWindow
// transitions, DeleteUnFilteredMock invalidations, and stateful GET bodies.
func TestStrictHTTP_RealMockManagerCachesWindowSwitchAndClaimRefusal(t *testing.T) {
	prevV := integrations.ExactViewVerify.Swap(false)
	defer integrations.ExactViewVerify.Store(prevV)

	now := time.Now().UTC().Truncate(time.Second)
	t1Start := now.Add(-10 * time.Minute)
	t1End := t1Start.Add(2 * time.Minute)
	t2Start := t1Start.Add(4 * time.Minute)
	t2End := t2Start.Add(2 * time.Minute)

	t.Run("shrinking_cache_and_window_switch_with_learned_noise", func(t *testing.T) {
		h := httpint.New(zap.NewNop()).(*httpint.HTTP)
		var filtered []*models.Mock
		for i := 0; i < 80; i++ {
			ts := t1Start.Add(time.Duration(i) * time.Millisecond)
			body := fmt.Sprintf(`{"request_id":"11111111-1111-4111-8111-%012d","amount":100}`, i)
			m := makeDynHTTPMock(fmt.Sprintf("t1-%d", i), http.MethodPost, "api.local", "/v1/orders", "application/json", body, fmt.Sprintf(`{"t":1,"i":%d}`, i), ts)
			m.Spec.ResTimestampMock = ts.Add(time.Millisecond)
			filtered = append(filtered, m)
		}
		m2 := makeDynHTTPMock("t2-learned", http.MethodPost, "api.local", "/v1/orders", "application/json", `{"request_id":"22222222-2222-4222-8222-000000000001","label":"old-word","amount":200}`, `{"t":2,"learned":true}`, t2Start.Add(time.Millisecond))
		m2.Spec.ResTimestampMock = t2Start.Add(2 * time.Millisecond)
		m2.Spec.ReqBodyNoise = map[string][]string{"body.label": {}}
		filtered = append(filtered, m2)

		mm := NewMockManager(nil, nil, zap.NewNop())
		mm.SetExactMatching(true)
		mm.SetFilteredMocks(filtered)
		mm.SetCurrentTestWindow(t1Start, t1End)
		defer mm.Close()

		// Warm shrinkingStrictCache and learnedSkipCache inside Test 1 window.
		for i := 0; i < 5; i++ {
			liveBody := fmt.Sprintf(`{"request_id":"99999999-9999-4999-8999-%012d","amount":100}`, i)
			st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/orders", "application/json", liveBody, nil))
			want := fmt.Sprintf(`{"t":1,"i":%d}`, i)
			if st != http.StatusOK || b != want {
				t.Fatalf("test 1 call %d: status=%d body=%q, want 200 %q", i, st, b, want)
			}
		}

		// Switch window to Test 2 via SetCurrentTestWindow (without restaging).
		mm.SetCurrentTestWindow(t2Start, t2End)

		// Test 1's remaining unconsumed amount=100 mocks MUST NOT leak into Test 2.
		stLeak, bLeak, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/orders", "application/json",
			`{"request_id":"88888888-8888-4888-8888-000000000099","amount":100}`, nil))
		if stLeak == http.StatusOK {
			t.Fatalf("test 1 mock leaked across SetCurrentTestWindow into test 2: got 200 body=%q", bLeak)
		}

		// Test 2's learned-noise mock MUST be found by learnedMatchOf (never skipped by stale Test 1 cache).
		st2, b2, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/orders", "application/json",
			`{"request_id":"22222222-2222-4222-8222-000000000001","label":"new-word","amount":200}`, nil))
		if st2 != http.StatusOK || b2 != `{"t":2,"learned":true}` {
			t.Fatalf("test 2 learned mock must be served after SetCurrentTestWindow: status=%d body=%q", st2, b2)
		}
	})

	t.Run("uniform_keyed_session_delete_no_infinite_retry", func(t *testing.T) {
		h := httpint.New(zap.NewNop()).(*httpint.HTTP)
		var sess []*models.Mock
		for i := 0; i < 24; i++ {
			ts := t1Start.Add(-time.Hour).Add(time.Duration(i) * time.Millisecond)
			m := makeDynHTTPMock(fmt.Sprintf("boot-%d", i), http.MethodGet, "boot.local", "/boot/cfg", "", "", fmt.Sprintf(`{"boot":%d}`, i), ts)
			m.TestModeInfo.IsFiltered = false
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.Consume = models.ConsumeCursorSaturate
			m.TestModeInfo.LifetimeDerived = true
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
			sess = append(sess, m)
		}
		mm := NewMockManager(nil, nil, zap.NewNop())
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow(nil, sess, models.BaseTime, t1End)
		defer mm.Close()

		req := makeRawReq(http.MethodGet, "boot.local", "/boot/cfg", "", "", nil)
		// Warm uniformKeyedSessionCache on Call 1 and verify sequential serves.
		for i := 0; i < 3; i++ {
			st, b, _ := sendDynamicRawHTTP(t, h, mm, req)
			want := fmt.Sprintf(`{"boot":%d}`, i)
			if st != http.StatusOK || b != want {
				t.Fatalf("warmup call %d: status=%d body=%q, want 200 %q", i, st, b, want)
			}
		}

		// Externally delete the next session mock; cache must invalidate and
		// serve cleanly without looping.
		mm.DeleteUnFilteredMock(*sess[3])
		st, b, _ := sendDynamicRawHTTP(t, h, mm, req)
		if st != http.StatusOK || b == "" {
			t.Fatalf("post-delete session call must serve cleanly: status=%d body=%q", st, b)
		}
	})

	t.Run("stateful_get_with_body_does_not_steal_other_user", func(t *testing.T) {
		h := httpint.New(zap.NewNop()).(*httpint.HTTP)
		var filtered []*models.Mock
		for i := 0; i < 70; i++ {
			ts := t1Start.Add(time.Duration(i) * time.Millisecond)
			filtered = append(filtered, makeDynHTTPMock(fmt.Sprintf("pad-%d", i), http.MethodPost, "api.local", "/v1/pad", "application/json",
				fmt.Sprintf(`{"id":"11111111-1111-4111-8111-%012d"}`, i), `{"pad":1}`, ts))
		}
		mAlice := makeDynHTTPMock("search-alice", http.MethodGet, "api.local", "/_search", "application/json",
			`{"req_id":"11111111-1111-4111-8111-000000000001","q":"books"}`, `{"user":"alice"}`, t1Start.Add(100*time.Millisecond))
		mAlice.Spec.HTTPReq.Header["Authorization"] = "Bearer tok-alice-user"
		mBob := makeDynHTTPMock("search-bob", http.MethodGet, "api.local", "/_search", "application/json",
			`{"req_id":"11111111-1111-4111-8111-000000000002","q":"books"}`, `{"user":"bob"}`, t1Start.Add(101*time.Millisecond))
		mBob.Spec.HTTPReq.Header["Authorization"] = "Bearer tok-bob-user"
		filtered = append(filtered, mAlice, mBob)

		mm := NewMockManager(nil, nil, zap.NewNop())
		mm.SetExactMatching(true)
		mm.SetFilteredMocks(filtered)
		mm.SetCurrentTestWindow(t1Start, t1End)
		defer mm.Close()

		// Warm shrinkingStrictCache via a POST call first.
		stPad, _, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/pad", "application/json",
			`{"id":"99999999-9999-4999-8999-000000000001"}`, nil))
		if stPad != http.StatusOK {
			t.Fatalf("pad call failed: status=%d", stPad)
		}

		// Alice's first GET-with-body call must serve Alice's recording.
		aliceHdr := map[string]string{"Authorization": "Bearer tok-alice-user"}
		st1, b1, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "api.local", "/_search", "application/json",
			`{"req_id":"aaaaaaaa-aaaa-4aaa-8aaa-000000000001","q":"books"}`, aliceHdr))
		if st1 != http.StatusOK || b1 != `{"user":"alice"}` {
			t.Fatalf("alice search call 1: status=%d body=%q, want 200 alice", st1, b1)
		}
		// Bob's GET-with-body call must still serve Bob's recording.
		bobHdr := map[string]string{"Authorization": "Bearer tok-bob-user"}
		st2, b2, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "api.local", "/_search", "application/json",
			`{"req_id":"bbbbbbbb-bbbb-4bbb-8bbb-000000000002","q":"books"}`, bobHdr))
		if st2 != http.StatusOK || b2 != `{"user":"bob"}` {
			t.Fatalf("bob search call: status=%d body=%q, want 200 bob", st2, b2)
		}
	})

	t.Run("concurrent_overlapping_startup_get_poll_advances_cursor", func(t *testing.T) {
		h := httpint.New(zap.NewNop()).(*httpint.HTTP)
		const pollCount = 24
		var sess []*models.Mock
		for i := 0; i < pollCount; i++ {
			ts := t1Start.Add(time.Duration(i) * time.Millisecond)
			status := http.StatusServiceUnavailable
			body := fmt.Sprintf(`{"poll":%d,"ready":false}`, i)
			if i == pollCount-1 {
				status = http.StatusOK
				body = fmt.Sprintf(`{"poll":%d,"ready":true}`, i)
			}
			m := makeDynHTTPMock(fmt.Sprintf("poll-%02d", i), http.MethodGet, "boot.local", "/actuator/health", "", "", body, ts)
			m.Spec.HTTPResp.StatusCode = status
			m.TestModeInfo.IsFiltered = false
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.Consume = models.ConsumeCursorSaturate
			m.TestModeInfo.LifetimeDerived = true
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
			sess = append(sess, m)
		}
		for i := 0; i < 24; i++ {
			ts := t1Start.Add(time.Duration(100+i) * time.Millisecond)
			m := makeDynHTTPMock(fmt.Sprintf("other-%02d", i), http.MethodGet, "boot.local", "/other/meta", "", "", fmt.Sprintf(`{"other":%d}`, i), ts)
			m.TestModeInfo.IsFiltered = false
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.Consume = models.ConsumeCursorSaturate
			m.TestModeInfo.LifetimeDerived = true
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
			sess = append(sess, m)
		}
		mm := NewMockManager(nil, nil, zap.NewNop())
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow(nil, sess, models.BaseTime, t1End)
		defer mm.Close()

		pollReq := makeRawReq(http.MethodGet, "boot.local", "/actuator/health", "", "", nil)
		otherReq := makeRawReq(http.MethodGet, "boot.local", "/other/meta", "", "", nil)

		// Advance poll #0 first so re-serving #0 on a cache miss would be obvious.
		st0, b0, _ := sendDynamicRawHTTP(t, h, mm, pollReq)
		if st0 != http.StatusServiceUnavailable || b0 != `{"poll":0,"ready":false}` {
			t.Fatalf("poll 0: status=%d body=%q", st0, b0)
		}

		// Concurrently advance /other/meta (moving SessionRevisionByKind) while
		// polling /actuator/health through the rest of the sequence to 200.
		var wg sync.WaitGroup
		stopOther := make(chan struct{})
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stopOther:
					return
				default:
					_, _, _ = sendDynamicRawHTTP(t, h, mm, otherReq)
				}
			}
		}()

		for i := 1; i < pollCount; i++ {
			st, b, _ := sendDynamicRawHTTP(t, h, mm, pollReq)
			wantSt := http.StatusServiceUnavailable
			wantBody := fmt.Sprintf(`{"poll":%d,"ready":false}`, i)
			if i == pollCount-1 {
				wantSt = http.StatusOK
				wantBody = fmt.Sprintf(`{"poll":%d,"ready":true}`, i)
			}
			if st != wantSt || b != wantBody {
				close(stopOther)
				wg.Wait()
				t.Fatalf("poll %d under concurrent session churn: status=%d body=%q, want %d %q", i, st, b, wantSt, wantBody)
			}
		}
		close(stopOther)
		wg.Wait()

		// Also run two goroutines concurrently polling /actuator/health under -race.
		var raceWG sync.WaitGroup
		for g := 0; g < 2; g++ {
			raceWG.Add(1)
			go func() {
				defer raceWG.Done()
				for k := 0; k < 4; k++ {
					st, b, _ := sendDynamicRawHTTP(t, h, mm, pollReq)
					if st != http.StatusOK || b != fmt.Sprintf(`{"poll":%d,"ready":true}`, pollCount-1) {
						t.Errorf("concurrent saturated poll: status=%d body=%q", st, b)
					}
				}
			}()
		}
		raceWG.Wait()
	})

	t.Run("presigned_s3_dummy_access_key_unclear_serves_changed_expires_refused", func(t *testing.T) {
		h := httpint.New(zap.NewNop()).(*httpint.HTTP)
		u1 := "11111111-1111-4111-8111-000000000011"
		v1 := "22222222-2222-4222-8222-000000000022"
		sig1 := "1a2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f809"
		sig2 := "9f8e7d6c5b4a392817263544536271809f8e7d6c5b4a39281726354453627180"
		sig3 := "0f1e2d3c4b5a69788796a5b4c3d2e1f00f1e2d3c4b5a69788796a5b4c3d2e1f0"
		recURI := "/bucket/" + u1 + ".bin?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%2F20261224%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Date=20261224T100001Z&X-Amz-Expires=300&X-Amz-SignedHeaders=host&X-Amz-Signature=" + sig1 + "&req=" + u1
		recMock := makeDynHTTPMock("s3-presigned-1", http.MethodGet, "s3.us-east-1.amazonaws.com", recURI, "", "", `{"file":"ok"}`, t1Start)
		mm := NewMockManager(nil, nil, zap.NewNop())
		mm.SetExactMatching(true)
		mm.SetFilteredMocks([]*models.Mock{recMock})
		mm.SetCurrentTestWindow(t1Start, t1End)
		defer mm.Close()

		// CI replay with dummy AWS_ACCESS_KEY_ID=test: dynamicval judges AKIA...
		// vs test as Unclear, which must serve rather than refuse.
		dummyKeyURI := "/bucket/" + v1 + ".bin?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=test%2F20261225%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Date=20261225T100001Z&X-Amz-Expires=300&X-Amz-SignedHeaders=host&X-Amz-Signature=" + sig2 + "&req=" + v1
		st1, b1, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "s3.us-east-1.amazonaws.com", dummyKeyURI, "", "", nil))
		if st1 != http.StatusOK || b1 != `{"file":"ok"}` {
			t.Fatalf("presigned S3 URL with CI dummy access key 'test' must serve: status=%d body=%q", st1, b1)
		}

		// Changed X-Amz-Expires (300 -> 600) is a plain number (VerdictDifferent)
		// and must still be refused.
		mm2 := NewMockManager(nil, nil, zap.NewNop())
		mm2.SetExactMatching(true)
		mm2.SetFilteredMocks([]*models.Mock{makeDynHTTPMock("s3-presigned-2", http.MethodGet, "s3.us-east-1.amazonaws.com", recURI, "", "", `{"file":"ok"}`, t1Start)})
		mm2.SetCurrentTestWindow(t1Start, t1End)
		defer mm2.Close()

		badExpiresURI := "/bucket/" + v1 + ".bin?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%2F20261225%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Date=20261225T100001Z&X-Amz-Expires=600&X-Amz-SignedHeaders=host&X-Amz-Signature=" + sig3 + "&req=" + v1
		st2, b2, _ := sendDynamicRawHTTP(t, h, mm2, makeRawReq(http.MethodGet, "s3.us-east-1.amazonaws.com", badExpiresURI, "", "", nil))
		if st2 == http.StatusOK {
			t.Fatalf("presigned S3 URL with changed X-Amz-Expires=600 must be refused, got 200 body=%q", b2)
		}

		// Also cover nested presigned URL inside a JSON body field with CI dummy
		// access key 'test'.
		recBody := fmt.Sprintf(`{"url":"https://s3.us-east-1.amazonaws.com%s"}`, recURI)
		liveBody := fmt.Sprintf(`{"url":"https://s3.us-east-1.amazonaws.com%s"}`, dummyKeyURI)
		mm3 := NewMockManager(nil, nil, zap.NewNop())
		mm3.SetExactMatching(true)
		mm3.SetFilteredMocks([]*models.Mock{makeDynHTTPMock("s3-presigned-body", http.MethodPost, "api.local", "/v1/fetch", "application/json", recBody, `{"fetched":true}`, t1Start)})
		mm3.SetCurrentTestWindow(t1Start, t1End)
		defer mm3.Close()

		st3, b3, _ := sendDynamicRawHTTP(t, h, mm3, makeRawReq(http.MethodPost, "api.local", "/v1/fetch", "application/json", liveBody, nil))
		if st3 != http.StatusOK || b3 != `{"fetched":true}` {
			t.Fatalf("JSON-embedded presigned S3 URL with dummy access key must serve: status=%d body=%q", st3, b3)
		}
	})

	t.Run("dated_folders_and_repeated_startup_token_post", func(t *testing.T) {
		h := httpint.New(zap.NewNop()).(*httpint.HTTP)
		u1 := "11111111-1111-4111-8111-000000000101"
		v1 := "22222222-2222-4222-8222-000000000202"
		recDayStart := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		recDayEnd := recDayStart.Add(2 * time.Minute)
		replayDayNow := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
		mPut := makeDynHTTPMock("s3-dated-put", http.MethodPut, "s3.local", "/bucket/uploads/2026/12/24/"+u1+".png", "application/octet-stream", "png-data", `{"stored":true}`, recDayStart)
		mList := makeDynHTTPMock("s3-dated-list", http.MethodGet, "s3.local", "/bucket?list-type=2&prefix=logs%2F2026%2F12%2F24%2F", "", "", `{"keys":["a"]}`, recDayStart.Add(time.Millisecond))
		mInv := makeDynHTTPMock("inv-ym", http.MethodGet, "inv.local", "/invoices/2026/12/summary", "", "", `{"total":42}`, recDayStart.Add(2*time.Millisecond))
		mBodyURL := makeDynHTTPMock("body-dated-url", http.MethodPost, "api.local", "/v1/notify", "application/json", `{"asset":"https://s3.local/uploads/2026/12/24/`+u1+`.png"}`, `{"notified":true}`, recDayStart.Add(3*time.Millisecond))
		mUserNum := makeDynHTTPMock("user-num", http.MethodGet, "api.local", "/v1/users/24", "", "", `{"id":24}`, recDayStart.Add(4*time.Millisecond))

		mStartupTok := makeDynHTTPMock("startup-oauth", http.MethodPost, "auth.local", "/oauth/token", "application/x-www-form-urlencoded",
			"grant_type=client_credentials&client_id=svc-a&client_secret=sec_recorded_11111111", `{"access_token":"tok-1"}`, recDayStart.Add(-5*time.Second))
		mStartupTok.TestModeInfo.Lifetime = models.LifetimeSession
		mStartupTok.TestModeInfo.Consume = models.ConsumeCursorSaturate
		mStartupTok.TestModeInfo.LifetimeDerived = true
		mStartupTok.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession

		mStartupTok2 := makeDynHTTPMock("startup-oauth-2", http.MethodPost, "auth.local", "/oauth/token", "application/x-www-form-urlencoded",
			"grant_type=client_credentials&client_id=svc-a&client_secret=sec_recorded_11111111", `{"access_token":"tok-2"}`, recDayStart.Add(-4*time.Second))
		mStartupTok2.TestModeInfo.Lifetime = models.LifetimeSession
		mStartupTok2.TestModeInfo.Consume = models.ConsumeCursorSaturate
		mStartupTok2.TestModeInfo.LifetimeDerived = true
		mStartupTok2.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession

		mStartupTok3 := makeDynHTTPMock("startup-oauth-3", http.MethodPost, "auth.local", "/oauth/token", "application/x-www-form-urlencoded",
			"grant_type=client_credentials&client_id=svc-a&client_secret=sec_recorded_11111111", `{"access_token":"tok-3"}`, recDayStart.Add(-3*time.Second))
		mStartupTok3.TestModeInfo.Lifetime = models.LifetimeSession
		mStartupTok3.TestModeInfo.Consume = models.ConsumeCursorSaturate
		mStartupTok3.TestModeInfo.LifetimeDerived = true
		mStartupTok3.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession

		mm := NewMockManager(nil, nil, zap.NewNop())
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return replayDayNow, true })
		mm.SetMocksWithWindow([]*models.Mock{mPut, mList, mInv, mBodyURL, mUserNum}, []*models.Mock{mStartupTok, mStartupTok2, mStartupTok3}, recDayStart, recDayEnd)
		defer mm.Close()

		// 1) YYYY/MM/DD path folder + fresh UUID filename.
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPut, "s3.local", "/bucket/uploads/2026/12/25/"+v1+".png", "application/octet-stream", "png-data", nil)); st != http.StatusOK || b != `{"stored":true}` {
			t.Fatalf("dated folder PUT /2026/12/25 must serve: status=%d body=%q", st, b)
		}
		// 2) Slash-separated prefix query with YYYY/MM/DD folder.
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "s3.local", "/bucket?list-type=2&prefix=logs%2F2026%2F12%2F25%2F", "", "", nil)); st != http.StatusOK || b != `{"keys":["a"]}` {
			t.Fatalf("dated folder query prefix must serve: status=%d body=%q", st, b)
		}
		// 3) YYYY/MM year rollover folder (/2026/12/ -> /2027/01/).
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "inv.local", "/invoices/2027/01/summary", "", "", nil)); st != http.StatusOK || b != `{"total":42}` {
			t.Fatalf("year-month folder /2027/01 must serve: status=%d body=%q", st, b)
		}
		// 4) Dated folder inside body URL.
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/notify", "application/json", `{"asset":"https://s3.local/uploads/2026/12/25/`+v1+`.png"}`, nil)); st != http.StatusOK || b != `{"notified":true}` {
			t.Fatalf("body URL dated folder must serve: status=%d body=%q", st, b)
		}
		// 5) Isolated numeric path segment (/v1/users/24 -> /v1/users/25) stays refused.
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "api.local", "/v1/users/25", "", "", nil)); st == http.StatusOK {
			t.Fatalf("plain numeric path /v1/users/25 must stay refused, got 200 body=%q", b)
		}
		// 6) Reusable startup OAuth token POST with changed client_secret: three
		//    recordings advance 1 -> 2 -> 3 before repeating 3 cleanly.
		liveTokReq := makeRawReq(http.MethodPost, "auth.local", "/oauth/token", "application/x-www-form-urlencoded",
			"grant_type=client_credentials&client_id=svc-a&client_secret=sec_live_99999999", nil)
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, liveTokReq); st != http.StatusOK || b != `{"access_token":"tok-1"}` {
			t.Fatalf("startup token POST #1 must serve tok-1: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, liveTokReq); st != http.StatusOK || b != `{"access_token":"tok-2"}` {
			t.Fatalf("startup token POST #2 must advance to unused tok-2: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, liveTokReq); st != http.StatusOK || b != `{"access_token":"tok-3"}` {
			t.Fatalf("startup token POST #3 must advance to unused tok-3: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, liveTokReq); st != http.StatusOK || b != `{"access_token":"tok-3"}` {
			t.Fatalf("startup token POST #4 must repeat tok-3 cleanly: status=%d body=%q", st, b)
		}

		// 7) Real recorder PII field labels ("<kind>: <place>"):
		//    URL/query labels serve masked numbers; header/body-only labels never widen routes.
		mPIIURL := makeDynHTTPMock("pii-real-url", http.MethodGet, "pii.local", "/orders/9876543210", "", "", `{"order":"ok"}`, t1Start.Add(6*time.Millisecond))
		mPIIURL.Spec.Metadata = map[string]string{"keployPII": "v1:1", "keployPIIFields": "phone: request.url"}
		mPIIQuery := makeDynHTTPMock("pii-real-query", http.MethodGet, "pii.local", "/lookup?mobile=9876543210", "", "", `{"mobile":"ok"}`, t1Start.Add(7*time.Millisecond))
		mPIIQuery.Spec.Metadata = map[string]string{"keployPII": "v1:1", "keployPIIFields": "phone: request.query.mobile"}
		mPIIHdr := makeDynHTTPMock("pii-real-hdr", http.MethodGet, "pii.local", "/v1/cfg-h", "", "", `{"hdr":"ok"}`, t1Start.Add(8*time.Millisecond))
		mPIIHdr.Spec.Metadata = map[string]string{"keployPII": "v1:1", "keployPIIFields": "email: request.header.X"}
		mPIIBody := makeDynHTTPMock("pii-real-body", http.MethodPost, "pii.local", "/v1/cfg-b", "application/json", `{"email":"masked@example.com"}`, `{"body":"ok"}`, t1Start.Add(9*time.Millisecond))
		mPIIBody.Spec.Metadata = map[string]string{"keployPII": "v1:1", "keployPIIFields": "email: request.body.email"}
		mmPII := NewMockManager(nil, nil, zap.NewNop())
		mmPII.SetExactMatching(true)
		mmPII.SetFilteredMocks([]*models.Mock{mPIIURL, mPIIQuery, mPIIHdr, mPIIBody})
		mmPII.SetCurrentTestWindow(t1Start, t1End)
		defer mmPII.Close()

		if st, b, _ := sendDynamicRawHTTP(t, h, mmPII, makeRawReq(http.MethodGet, "pii.local", "/orders/9123456780", "", "", nil)); st != http.StatusOK || b != `{"order":"ok"}` {
			t.Fatalf("real label 'phone: request.url' must serve masked path number: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmPII, makeRawReq(http.MethodGet, "pii.local", "/lookup?mobile=9123456780", "", "", nil)); st != http.StatusOK || b != `{"mobile":"ok"}` {
			t.Fatalf("real label 'phone: request.query.mobile' must serve masked query number: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmPII, makeRawReq(http.MethodGet, "pii.local", "/v1/other-h", "", "", nil)); st == http.StatusOK {
			t.Fatalf("real label 'email: request.header.X' must not widen URL path, got 200 body=%q", b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmPII, makeRawReq(http.MethodPost, "pii.local", "/v1/other-b", "application/json", `{"email":"masked@example.com"}`, nil)); st == http.StatusOK {
			t.Fatalf("real label 'email: request.body.email' must not widen URL path, got 200 body=%q", b)
		}

		// 8) X-Amz-Copy-Source dated folder (/2026/12/24/ -> /2026/12/25/).
		mCopy := makeDynHTTPMock("s3-copy-dated", http.MethodPut, "s3.local", "/dest/archive.png", "", "", `{"copied":true}`, t1Start.Add(5*time.Millisecond))
		mCopy.Spec.HTTPReq.Header["X-Amz-Copy-Source"] = "/bucket/uploads/2026/12/24/" + u1 + ".png"
		mmCopy := NewMockManager(nil, nil, zap.NewNop())
		mmCopy.SetExactMatching(true)
		mmCopy.SetFilteredMocks([]*models.Mock{mCopy})
		mmCopy.SetCurrentTestWindow(t1Start, t1End)
		defer mmCopy.Close()
		if st, b, _ := sendDynamicRawHTTP(t, h, mmCopy, makeRawReq(http.MethodPut, "s3.local", "/dest/archive.png", "", "", map[string]string{
			"X-Amz-Copy-Source": "/bucket/uploads/2026/12/25/" + v1 + ".png",
		})); st != http.StatusOK || b != `{"copied":true}` {
			t.Fatalf("X-Amz-Copy-Source dated folder must serve: status=%d body=%q", st, b)
		}

		// 9) Exact-serving worker startup look-alikes (ServeExactWorker +
		//    ServeExactTest): exercises the live-repeat cursor advance directly
		//    for 3 reusable startup token POSTs (1 -> 2 -> 3 -> 3) and for
		//    masked startup logins (Alice, Alice, Bob -> Alice's 3rd call
		//    repeats Alice's second answer, never Bob's).
		recTokUUID := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		liveTokUUID := "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"
		mkSessTok := func(name, tok string, ts time.Time) *models.Mock {
			m := makeDynHTTPMock(name, http.MethodPost, "auth.local", "/oauth/token", "application/x-www-form-urlencoded",
				"grant_type=client_credentials&client_id=svc-a&client_secret=sec_recorded_11111111", `{"access_token":"`+tok+`"}`, ts)
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.Consume = models.ConsumeReuse
			m.TestModeInfo.LifetimeDerived = true
			m.TestModeInfo.IsFiltered = false
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
			return m
		}
		ew1 := mkSessTok("ew-tok-1", "tok-1", t1Start.Add(-5*time.Second))
		ew2 := mkSessTok("ew-tok-2", "tok-2", t1Start.Add(-4*time.Second))
		ew3 := mkSessTok("ew-tok-3", "tok-3", t1Start.Add(-3*time.Second))
		mkSessLogin := func(name, authHdr, body string, ts time.Time) *models.Mock {
			m := makeDynHTTPMock(name, http.MethodGet, "auth.local", "/v1/session?nonce="+recTokUUID, "", "", body, ts)
			m.Spec.HTTPReq.Header["Authorization"] = authHdr
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.Consume = models.ConsumeReuse
			m.TestModeInfo.LifetimeDerived = true
			m.TestModeInfo.IsFiltered = false
			m.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession
			return m
		}
		al1 := mkSessLogin("ew-alice-1", "Bearer ***alice***", `{"user":"alice","seq":1}`, t1Start.Add(-5*time.Second))
		al2 := mkSessLogin("ew-alice-2", "Bearer ***alice***", `{"user":"alice","seq":2}`, t1Start.Add(-4*time.Second))
		bo1 := mkSessLogin("ew-bob-1", "Bearer ***bob***", `{"user":"bob","seq":1}`, t1Start.Add(-3*time.Second))
		ewAll := []*models.Mock{ew1, ew2, ew3, al1, al2, bo1}

		mmEW := NewMockManager(nil, nil, zap.NewNop())
		mmEW.ResetForReplaySession()
		mmEW.ArmSetFence()
		mmEW.SetExactMatching(true)
		mmEW.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range ewAll {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					break
				}
			}
			return nil
		})
		mmEW.SeedRecordedWindows([]models.TestWindow{{TestCase: "t-exact-startup", Start: t1Start, End: t1End}})
		mmEW.SetMocksWithWindow(nil, ewAll, models.BaseTime, t1End.Add(time.Hour))
		mmEW.ServeExactWorker([]string{"ew-tok-1", "ew-tok-2", "ew-tok-3", "ew-alice-1", "ew-alice-2", "ew-bob-1"})
		mmEW.ServeExactTest("t-exact-startup", nil)
		defer mmEW.Close()

		for idx, want := range []string{`{"access_token":"tok-1"}`, `{"access_token":"tok-2"}`, `{"access_token":"tok-3"}`, `{"access_token":"tok-3"}`} {
			if st, b, _ := sendDynamicRawHTTP(t, h, mmEW, liveTokReq); st != http.StatusOK || b != want {
				t.Fatalf("exact worker startup token POST #%d: status=%d body=%q, want 200 %q", idx+1, st, b, want)
			}
		}
		aliceLiveReq := makeRawReq(http.MethodGet, "auth.local", "/v1/session?nonce="+liveTokUUID, "", "", map[string]string{"Authorization": "Bearer live_alice_token_1111"})
		for idx, want := range []string{`{"user":"alice","seq":1}`, `{"user":"alice","seq":2}`, `{"user":"alice","seq":2}`} {
			if st, b, _ := sendDynamicRawHTTP(t, h, mmEW, aliceLiveReq); st != http.StatusOK || b != want {
				t.Fatalf("exact worker masked login Alice #%d: status=%d body=%q, want 200 %q", idx+1, st, b, want)
			}
		}

		// 10) 100 overlapping equal calls with changing answers: HTTP serves
		//     strictly in the store view's order without re-sorting candidates
		//     by recorded timestamp.
		ovMocks := make([]*models.Mock, 100)
		for i := 0; i < 100; i++ {
			ovMocks[i] = makeDynHTTPMock(
				fmt.Sprintf("ov-eq-%03d", i),
				http.MethodPost, "api.local", "/v1/counter",
				"application/json", `{"op":"inc"}`,
				fmt.Sprintf(`{"count":%d}`, i+1),
				t1Start.Add(time.Duration(i+1)*time.Millisecond),
			)
		}
		mmOv := NewMockManager(nil, nil, zap.NewNop())
		mmOv.SetExactMatching(true)
		mmOv.SetMocksWithWindow(ovMocks, nil, t1Start, t1End)
		defer mmOv.Close()
		ovReq := makeRawReq(http.MethodPost, "api.local", "/v1/counter", "application/json", `{"op":"inc"}`, nil)
		for i := 0; i < 100; i++ {
			want := fmt.Sprintf(`{"count":%d}`, i+1)
			if st, b, _ := sendDynamicRawHTTP(t, h, mmOv, ovReq); st != http.StatusOK || b != want {
				t.Fatalf("overlapping equal call #%d: status=%d body=%q, want 200 %q", i+1, st, b, want)
			}
		}
	})

	t.Run("measured_fields_repeated_write_codes_weekday_and_caller_addr", func(t *testing.T) {
		h := httpint.New(zap.NewNop()).(*httpint.HTTP)
		recDay := time.Now().UTC().AddDate(0, 0, -1).Truncate(time.Second)
		recDayStart := recDay.Add(-time.Second)
		recDayEnd := recDay.Add(time.Hour)
		recWD := int(recDay.Weekday())
		liveWD := int(time.Now().UTC().Weekday())
		if recWD == liveWD {
			recWD = (liveWD + 6) % 7
		}
		mDur := makeDynHTTPMock("dur-1", http.MethodPost, "api.local", "/v1/webhook", "application/json", `{"job":"sync","duration_ms":120}`, `{"ok":1}`, recDay)
		mLat := makeDynHTTPMock("lat-1", http.MethodPost, "api.local", "/v1/metrics", "application/json", `{"metric":"rpc","latency":0.123}`, `{"ok":2}`, recDay.Add(time.Millisecond))
		mOTP := makeDynHTTPMock("otp-1", http.MethodPost, "api.local", "/v1/sms", "application/json", `{"to":"+491701234567","code":"482910"}`, `{"ok":3}`, recDay.Add(2*time.Millisecond))
		mAudit1 := makeDynHTTPMock("audit-1", http.MethodPost, "api.local", "/v1/audit", "application/json", `{"job":"sync","duration_ms":120}`, `{"audit":1}`, recDay.Add(3*time.Millisecond))
		mAudit2 := makeDynHTTPMock("audit-2", http.MethodPost, "api.local", "/v1/audit", "application/json", `{"job":"sync","duration_ms":135}`, `{"audit":2}`, recDay.Add(4*time.Millisecond))
		mWD := makeDynHTTPMock("wd-1", http.MethodPost, "api.local", "/v1/schedule", "application/json", fmt.Sprintf(`{"job":"cron","weekday":%d}`, recWD), `{"ok":5}`, recDay.Add(5*time.Millisecond))
		mCallerJSON := makeDynHTTPMock("caller-json", http.MethodPost, "api.local", "/v1/login-log", "application/json", `{"user":"alice","ip_address":"10.244.1.5"}`, `{"logged":true}`, recDay.Add(6*time.Millisecond))
		mCallerURL := makeDynHTTPMock("caller-url", http.MethodPost, "api.local", "/v1/cb-reg", "application/json", `{"callback":"http://10.244.1.5:8080/hook"}`, `{"reg":1}`, recDay.Add(7*time.Millisecond))
		mCallerV6 := makeDynHTTPMock("caller-v6", http.MethodPost, "api.local", "/v1/cb-reg-v6", "application/json", `{"callback":"http://[::ffff:10.244.1.5]:8080/hook"}`, `{"reg":2}`, recDay.Add(8*time.Millisecond))
		mCallerPub := makeDynHTTPMock("caller-pub", http.MethodPost, "api.local", "/v1/cb-pub", "application/json", `{"callback":"http://8.8.8.8:8080/hook"}`, `{"reg":3}`, recDay.Add(9*time.Millisecond))

		mm := NewMockManager(nil, nil, zap.NewNop())
		mm.SetExactMatching(true)
		mm.SetFilteredMocks([]*models.Mock{mDur, mLat, mOTP, mAudit1, mAudit2, mWD, mCallerJSON, mCallerURL, mCallerV6, mCallerPub})
		mm.SetCurrentTestWindow(recDayStart, recDayEnd)
		defer mm.Close()

		// Measured duration_ms (120 -> 95) and latency (0.123 -> 0.098).
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/webhook", "application/json", `{"job":"sync","duration_ms":95}`, nil)); st != http.StatusOK || b != `{"ok":1}` {
			t.Fatalf("duration_ms 120->95 must serve: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/metrics", "application/json", `{"metric":"rpc","latency":0.098}`, nil)); st != http.StatusOK || b != `{"ok":2}` {
			t.Fatalf("latency 0.123->0.098 must serve: status=%d body=%q", st, b)
		}
		// Login OTP code ("482910" -> "739104").
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/sms", "application/json", `{"to":"+491701234567","code":"739104"}`, nil)); st != http.StatusOK || b != `{"ok":3}` {
			t.Fatalf("OTP code 482910->739104 must serve: status=%d body=%q", st, b)
		}
		// Repeated audit write with measured duration_ms (recorded 120, 135; live 1, 1 -> both served, 3rd refused).
		liveAudit := makeRawReq(http.MethodPost, "api.local", "/v1/audit", "application/json", `{"job":"sync","duration_ms":1}`, nil)
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, liveAudit); st != http.StatusOK || b != `{"audit":1}` {
			t.Fatalf("repeated measured audit write #1 must serve: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, liveAudit); st != http.StatusOK || b != `{"audit":2}` {
			t.Fatalf("repeated measured audit write #2 must advance to unused recording: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, liveAudit); st == http.StatusOK {
			t.Fatalf("repeated measured audit write #3 must be refused, got 200 body=%q", b)
		}
		// Weekday shift across recording and live day.
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/schedule", "application/json", fmt.Sprintf(`{"job":"cron","weekday":%d}`, liveWD), nil)); st != http.StatusOK || b != `{"ok":5}` {
			t.Fatalf("weekday %d->%d must serve: status=%d body=%q", recWD, liveWD, st, b)
		}
		// Caller address 10.244.1.5 -> 127.0.0.1 (JSON leaf & URL hosts, plus v4-mapped -> ::1) served; public 8.8.8.8 -> 1.1.1.1 refused.
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/login-log", "application/json", `{"user":"alice","ip_address":"127.0.0.1"}`, nil)); st != http.StatusOK || b != `{"logged":true}` {
			t.Fatalf("caller addr JSON 10.244.1.5->127.0.0.1 must serve: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/cb-reg", "application/json", `{"callback":"http://127.0.0.1:8080/hook"}`, nil)); st != http.StatusOK || b != `{"reg":1}` {
			t.Fatalf("caller addr URL 10.244.1.5->127.0.0.1 must serve: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/cb-reg-v6", "application/json", `{"callback":"http://[::1]:8080/hook"}`, nil)); st != http.StatusOK || b != `{"reg":2}` {
			t.Fatalf("caller addr URL ::ffff:10.244.1.5->::1 must serve: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "api.local", "/v1/cb-pub", "application/json", `{"callback":"http://1.1.1.1:8080/hook"}`, nil)); st == http.StatusOK {
			t.Fatalf("public IP URL 8.8.8.8->1.1.1.1 must be refused, got 200 body=%q", b)
		}

		// Sort direction, filter, comparison operator, and field-list rows.
		mSort1 := makeDynHTTPMock("sort-drf", http.MethodGet, "api.local", "/products?sort=price", "", "", `{"sort":"asc"}`, recDay.Add(10*time.Millisecond))
		mSort2 := makeDynHTTPMock("sort-strapi", http.MethodGet, "api.local", "/products?sort=name%3Aasc", "", "", `{"sort":"name_asc"}`, recDay.Add(11*time.Millisecond))
		mFilter := makeDynHTTPMock("filter-status", http.MethodGet, "api.local", "/orders?q=status%3Aopen", "", "", `{"q":"open"}`, recDay.Add(12*time.Millisecond))
		mOp := makeDynHTTPMock("filter-op", http.MethodGet, "api.local", "/items?filter=price%3E10", "", "", `{"f":"gt"}`, recDay.Add(13*time.Millisecond))
		mFields := makeDynHTTPMock("fields-list", http.MethodGet, "api.local", "/users?fields=id,name", "", "", `{"fields":"id,name"}`, recDay.Add(14*time.Millisecond))
		mmSort := NewMockManager(nil, nil, zap.NewNop())
		mmSort.SetExactMatching(true)
		mmSort.SetFilteredMocks([]*models.Mock{mSort1, mSort2, mFilter, mOp, mFields})
		mmSort.SetCurrentTestWindow(recDayStart, recDayEnd)
		defer mmSort.Close()

		if st, b, _ := sendDynamicRawHTTP(t, h, mmSort, makeRawReq(http.MethodGet, "api.local", "/products?sort=-price", "", "", nil)); st == http.StatusOK {
			t.Fatalf("sort=price -> sort=-price must be refused, got 200 body=%q", b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmSort, makeRawReq(http.MethodGet, "api.local", "/products?sort=name%3Adesc", "", "", nil)); st == http.StatusOK {
			t.Fatalf("sort=name:asc -> name:desc must be refused, got 200 body=%q", b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmSort, makeRawReq(http.MethodGet, "api.local", "/orders?q=status%3Aclosed", "", "", nil)); st == http.StatusOK {
			t.Fatalf("q=status:open -> status:closed must be refused, got 200 body=%q", b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmSort, makeRawReq(http.MethodGet, "api.local", "/items?filter=price%3C10", "", "", nil)); st == http.StatusOK {
			t.Fatalf("filter=price>10 -> price<10 must be refused, got 200 body=%q", b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmSort, makeRawReq(http.MethodGet, "api.local", "/users?fields=id,email", "", "", nil)); st == http.StatusOK {
			t.Fatalf("fields=id,name -> id,email must be refused, got 200 body=%q", b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmSort, makeRawReq(http.MethodGet, "api.local", "/users?fields=name,id", "", "", nil)); st != http.StatusOK || b != `{"fields":"id,name"}` {
			t.Fatalf("reordered fields=id,name -> name,id must serve: status=%d body=%q", st, b)
		}
	})
}

// TestStrictHTTP_KnownRecordedReadNeverAnsweredWithAnotherRecording loads a
// real mocks.yaml from disk through the shipped YAML reader/decoder and
// verifies that when a live read matches an exact recording anywhere in the
// set (outside a test or in another test), it is NEVER answered with another
// value's recording via Unclear or app-made matching. Covers short words with
// numbers (mix-0/mix-1), numeric IDs, UUIDs, email addresses, and names.
func TestStrictHTTP_KnownRecordedReadNeverAnsweredWithAnotherRecording(t *testing.T) {
	recBase := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	t1Start, t1End := recBase.Add(10*time.Second), recBase.Add(20*time.Second)
	t2Start, t2End := recBase.Add(30*time.Second), recBase.Add(40*time.Second)

	cases := []struct {
		label string
		pathX string
		pathY string
	}{
		{"short_word_num", "/v1/items/mix-0", "/v1/items/mix-1"},
		{"numeric_id", "/v1/accounts/100001", "/v1/accounts/200002"},
		{"uuid", "/v1/orders/550e8400-e29b-41d4-a716-446655440001", "/v1/orders/550e8400-e29b-41d4-a716-446655440002"},
		{"email", "/v1/users?email=alice%40example.com", "/v1/users?email=bob%40example.com"},
		{"name", "/v1/profiles/alice", "/v1/profiles/bob"},
	}

	writeAndLoadYAML := func(t *testing.T, mocks []*models.Mock) []*models.Mock {
		t.Helper()
		dir := t.TempDir()
		const setID = "test-set-0"
		ys := mockdb.New(zap.NewNop(), dir, "")
		for _, m := range mocks {
			if err := ys.InsertMock(context.Background(), m, setID); err != nil {
				t.Fatalf("InsertMock(%s): %v", m.Name, err)
			}
		}
		if err := ys.Close(); err != nil {
			t.Fatalf("Close yaml store: %v", err)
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
		if err != nil {
			t.Fatalf("DecodeMocks: %v", err)
		}
		if len(decoded) != len(mocks) {
			t.Fatalf("decoded %d mocks from mocks.yaml, want %d", len(decoded), len(mocks))
		}
		return decoded
	}

	// Part A: X and Y recorded once outside a test; asked X X X Y Y Y and X Y X Y.
	// Every call must receive its own exact answer and never the other value's.
	t.Run("outside_reads_repeated_never_cross_serve", func(t *testing.T) {
		var toWrite []*models.Mock
		var workerNames []string
		for idx, tc := range cases {
			mx := makeDynHTTPMock("out-x-"+tc.label, http.MethodGet, "store.local", tc.pathX, "", "", fmt.Sprintf(`{"k":%q,"side":"X"}`, tc.label), recBase.Add(time.Duration(idx*2)*time.Millisecond))
			mx.TestModeInfo.Lifetime = models.LifetimeSession
			mx.TestModeInfo.Consume = models.ConsumeReuse
			mx.TestModeInfo.LifetimeDerived = true
			mx.TestModeInfo.IsFiltered = false
			mx.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession

			my := makeDynHTTPMock("out-y-"+tc.label, http.MethodGet, "store.local", tc.pathY, "", "", fmt.Sprintf(`{"k":%q,"side":"Y"}`, tc.label), recBase.Add(time.Duration(idx*2+1)*time.Millisecond))
			my.TestModeInfo.Lifetime = models.LifetimeSession
			my.TestModeInfo.Consume = models.ConsumeReuse
			my.TestModeInfo.LifetimeDerived = true
			my.TestModeInfo.IsFiltered = false
			my.Spec.Metadata["lifetime"] = models.MetadataLifetimeSession

			toWrite = append(toWrite, mx, my)
			workerNames = append(workerNames, mx.Name, my.Name)
		}
		loaded := writeAndLoadYAML(t, toWrite)
		for _, m := range loaded {
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.Consume = models.ConsumeReuse
			m.TestModeInfo.LifetimeDerived = true
			m.TestModeInfo.IsFiltered = false
		}

		h := httpint.New(zap.NewNop())
		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetExactMatching(true)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "tc-1", Start: t1Start, End: t1End}})
		mm.SetMocksWithWindow(nil, loaded, models.BaseTime, t2End.Add(time.Hour))
		mm.ServeExactWorker(workerNames)
		mm.ServeExactTest("tc-1", nil)

		for _, tc := range cases {
			wantX := fmt.Sprintf(`{"k":%q,"side":"X"}`, tc.label)
			wantY := fmt.Sprintf(`{"k":%q,"side":"Y"}`, tc.label)
			reqX := makeRawReq(http.MethodGet, "store.local", tc.pathX, "", "", nil)
			reqY := makeRawReq(http.MethodGet, "store.local", tc.pathY, "", "", nil)
			seq := []struct {
				tag  string
				req  []byte
				want string
			}{
				{"X1", reqX, wantX}, {"X2", reqX, wantX}, {"X3", reqX, wantX},
				{"Y1", reqY, wantY}, {"Y2", reqY, wantY}, {"Y3", reqY, wantY},
				{"X4", reqX, wantX}, {"Y4", reqY, wantY}, {"X5", reqX, wantX}, {"Y5", reqY, wantY},
			}
			for _, step := range seq {
				if st, b, _ := sendDynamicRawHTTP(t, h, mm, step.req); st != http.StatusOK || b != step.want {
					t.Fatalf("[%s] outside read %s: status=%d body=%q, want 200 %q", tc.label, step.tag, st, b, step.want)
				}
			}
		}
	})

	// Part B: Value X recorded in test 1, asked in test 2 whose own recording is Y.
	// - When cross-test cold-cache read is allowed (same user/host): test 2 gets
	//   test 1's exact recording for X, never Y.
	// - When cross-test cold-cache read is disallowed (no cold-cache pool):
	//   test 2 is refused (502), never answered with Y.
	t.Run("test1_value_asked_in_test2_never_served_test2_answer", func(t *testing.T) {
		for _, tc := range cases {
			t.Run(tc.label, func(t *testing.T) {
				mT1 := makeDynHTTPMock("t1-"+tc.label, http.MethodGet, "store.local", tc.pathX, "", "", fmt.Sprintf(`{"k":%q,"owner":"t1-X"}`, tc.label), t1Start.Add(time.Second))
				mT2 := makeDynHTTPMock("t2-"+tc.label, http.MethodGet, "store.local", tc.pathY, "", "", fmt.Sprintf(`{"k":%q,"owner":"t2-Y"}`, tc.label), t2Start.Add(time.Second))
				loaded := writeAndLoadYAML(t, []*models.Mock{mT1, mT2})
				loadedT1, loadedT2 := loaded[0], loaded[1]

				// Subcase B1: cold-cache read allowed (same host/user) -> serves t1's exact X.
				disk, err := NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
				if err != nil {
					t.Fatalf("NewDiskMocksWithBudget: %v", err)
				}
				t.Cleanup(func() { _ = disk.Close() })
				for _, m := range loaded {
					if err := disk.Add(m); err != nil {
						t.Fatalf("disk.Add(%s): %v", m.Name, err)
					}
				}
				disk.Finalize()

				h := httpint.New(zap.NewNop())
				mmAllowed := NewMockManager(nil, nil, zap.NewNop())
				defer mmAllowed.Close()
				mmAllowed.ResetForReplaySession()
				mmAllowed.ArmSetFence()
				mmAllowed.SetExactMatching(true)
				mmAllowed.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "tc-1", Start: t1Start, End: t1End},
					{TestCase: "tc-2", Start: t2Start, End: t2End},
				})
				mmAllowed.SetColdCacheSource(disk.RangeKeysMeta)
				mmAllowed.SetColdCacheOwners(map[string]string{
					loadedT1.Name: "tc-1",
					loadedT2.Name: "tc-2",
				}, []string{"tc-1", "tc-2"}, nil, false)
				mmAllowed.SetMocksWithWindow(loaded, nil, models.BaseTime, t2End.Add(time.Hour))
				mmAllowed.ServeExactTest("tc-2", []*models.Mock{loadedT2})

				wantT1 := fmt.Sprintf(`{"k":%q,"owner":"t1-X"}`, tc.label)
				wantT2 := fmt.Sprintf(`{"k":%q,"owner":"t2-Y"}`, tc.label)
				if st, b, _ := sendDynamicRawHTTP(t, h, mmAllowed, makeRawReq(http.MethodGet, "store.local", tc.pathX, "", "", nil)); st != http.StatusOK || b != wantT1 {
					t.Fatalf("[%s] B1 allowed cross-test read X in tc-2: status=%d body=%q, want 200 %q (never %q)", tc.label, st, b, wantT1, wantT2)
				}
				if st, b, _ := sendDynamicRawHTTP(t, h, mmAllowed, makeRawReq(http.MethodGet, "store.local", tc.pathY, "", "", nil)); st != http.StatusOK || b != wantT2 {
					t.Fatalf("[%s] B1 own read Y in tc-2 must stay unspent and serve: status=%d body=%q, want 200 %q", tc.label, st, b, wantT2)
				}

				// Subcase B2: cross-test cold-cache read NOT allowed AND tc-1's recording
				// lives ONLY on disk in DiskMocks (slim replay: not staged in RAM) ->
				// RangeStagedRecordings must still see X on disk and refuse X in tc-2
				// (502), never answer X with tc-2's Y recording.
				loaded2 := writeAndLoadYAML(t, []*models.Mock{mT1, mT2})
				disk2, err := NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
				if err != nil {
					t.Fatalf("NewDiskMocksWithBudget(B2): %v", err)
				}
				t.Cleanup(func() { _ = disk2.Close() })
				for _, m := range loaded2 {
					if err := disk2.Add(m); err != nil {
						t.Fatalf("disk2.Add(%s): %v", m.Name, err)
					}
				}
				disk2.Finalize()

				mmRefuse := NewMockManager(nil, nil, zap.NewNop())
				defer mmRefuse.Close()
				mmRefuse.SetExactMatching(true)
				mmRefuse.SetRecordingSource(disk2.RangeKeys)
				mmRefuse.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "tc-1", Start: t1Start, End: t1End},
					{TestCase: "tc-2", Start: t2Start, End: t2End},
				})
				// Stage ONLY tc-2's recording in RAM; tc-1's mT1 stays on disk only.
				mmRefuse.SetMocksWithWindow([]*models.Mock{loaded2[1]}, nil, models.BaseTime, t2End.Add(time.Hour))
				mmRefuse.ServeExactTest("tc-2", []*models.Mock{loaded2[1]})

				if st, b, _ := sendDynamicRawHTTP(t, h, mmRefuse, makeRawReq(http.MethodGet, "store.local", tc.pathX, "", "", nil)); st == http.StatusOK {
					t.Fatalf("[%s] B2 disallowed slim on-disk cross-test read X in tc-2 must be refused, got 200 body=%q", tc.label, b)
				}
				if st, b, _ := sendDynamicRawHTTP(t, h, mmRefuse, makeRawReq(http.MethodGet, "store.local", tc.pathY, "", "", nil)); st != http.StatusOK || b != wantT2 {
					t.Fatalf("[%s] B2 own read Y in tc-2 must still serve after X refusal: status=%d body=%q, want 200 %q", tc.label, st, b, wantT2)
				}
			})
		}
	})

	// Part C: Known recorded value rule for WRITES.
	//  - Same test: POST mix-0 and POST mix-1 recorded once each; live asks
	//    mix-0, mix-0, mix-1 -> own (mix-0), refused (502), own (mix-1).
	//  - Cross-test slim on-disk: test 1 records POST mix-0 (stored only on disk
	//    via DiskMocks), test 2 records POST mix-1; test 2 asks POST mix-0 ->
	//    refused (502), never test 2's mix-1; test 2 asks POST mix-1 -> own.
	t.Run("writes_known_value_never_answered_with_another_recording", func(t *testing.T) {
		mW0 := makeDynHTTPMock("w-mix-0", http.MethodPost, "store.local", "/v1/items", "application/json", `{"code":"mix-0"}`, `{"saved":"mix-0"}`, t1Start.Add(time.Second))
		mW1 := makeDynHTTPMock("w-mix-1", http.MethodPost, "store.local", "/v1/items", "application/json", `{"code":"mix-1"}`, `{"saved":"mix-1"}`, t1Start.Add(2*time.Second))
		loadedSame := writeAndLoadYAML(t, []*models.Mock{mW0, mW1})

		h := httpint.New(zap.NewNop())
		mmSame := NewMockManager(nil, nil, zap.NewNop())
		defer mmSame.Close()
		mmSame.SetExactMatching(true)
		mmSame.SetMocksWithWindow(loadedSame, nil, models.BaseTime, t1End.Add(time.Hour))
		mmSame.ServeExactTest("tc-1", loadedSame)

		reqMix0 := makeRawReq(http.MethodPost, "store.local", "/v1/items", "application/json", `{"code":"mix-0"}`, nil)
		reqMix1 := makeRawReq(http.MethodPost, "store.local", "/v1/items", "application/json", `{"code":"mix-1"}`, nil)
		if st, b, _ := sendDynamicRawHTTP(t, h, mmSame, reqMix0); st != http.StatusOK || b != `{"saved":"mix-0"}` {
			t.Fatalf("same-test write #1 mix-0: status=%d body=%q, want 200 mix-0", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmSame, reqMix0); st == http.StatusOK {
			t.Fatalf("same-test write #2 repeated mix-0 must be refused (never served mix-1), got 200 body=%q", b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmSame, reqMix1); st != http.StatusOK || b != `{"saved":"mix-1"}` {
			t.Fatalf("same-test write #3 mix-1 must still serve own recording: status=%d body=%q", st, b)
		}

		// Cross-test slim on-disk write: tc-1 owns mix-0 on disk only; tc-2 owns mix-1.
		mCross0 := makeDynHTTPMock("cw-mix-0", http.MethodPost, "store.local", "/v1/items", "application/json", `{"code":"mix-0"}`, `{"saved":"t1-mix-0"}`, t1Start.Add(time.Second))
		mCross1 := makeDynHTTPMock("cw-mix-1", http.MethodPost, "store.local", "/v1/items", "application/json", `{"code":"mix-1"}`, `{"saved":"t2-mix-1"}`, t2Start.Add(time.Second))
		loadedCross := writeAndLoadYAML(t, []*models.Mock{mCross0, mCross1})
		diskW, err := NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget(write): %v", err)
		}
		t.Cleanup(func() { _ = diskW.Close() })
		for _, m := range loadedCross {
			if err := diskW.Add(m); err != nil {
				t.Fatalf("diskW.Add(%s): %v", m.Name, err)
			}
		}
		diskW.Finalize()

		mmCross := NewMockManager(nil, nil, zap.NewNop())
		defer mmCross.Close()
		mmCross.SetExactMatching(true)
		mmCross.SetRecordingSource(diskW.RangeKeys)
		mmCross.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: t1Start, End: t1End},
			{TestCase: "tc-2", Start: t2Start, End: t2End},
		})
		// Only tc-2's mix-1 is in RAM; tc-1's mix-0 lives only on disk.
		mmCross.SetMocksWithWindow([]*models.Mock{loadedCross[1]}, nil, models.BaseTime, t2End.Add(time.Hour))
		mmCross.ServeExactTest("tc-2", []*models.Mock{loadedCross[1]})

		if st, b, _ := sendDynamicRawHTTP(t, h, mmCross, reqMix0); st == http.StatusOK {
			t.Fatalf("cross-test slim on-disk write mix-0 in tc-2 must be refused (never answered with mix-1), got 200 body=%q", b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmCross, reqMix1); st != http.StatusOK || b != `{"saved":"t2-mix-1"}` {
			t.Fatalf("cross-test own write mix-1 in tc-2 must stay unspent and serve: status=%d body=%q", st, b)
		}
	})

	// Part D: A date/time moved one day later (recorded 24 Dec: tc-1=today,
	// tc-2=yesterday; replayed 25 Dec: tc-2 asks yesterday = 24 Dec = tc-1's
	// recorded value) must still serve tc-2's own unused recording for Unix
	// seconds, ISO instants, and /YYYY/MM/DD/ folder paths, both when
	// cross-test cold-cache is allowed and when it is disallowed.
	t.Run("moved_date_one_day_later_serves_own_recording", func(t *testing.T) {
		recDay := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
		replayDay := recDay.Add(24 * time.Hour)
		todayUnix := fmt.Sprintf("%d", time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC).Unix())
		yestUnix := fmt.Sprintf("%d", time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC).Unix())

		dateCases := []struct {
			label  string
			t1Path string
			t2Path string
			liveT2 string
		}{
			{
				label:  "unix_seconds",
				t1Path: "/v1/charges?created%5Bgte%5D=" + todayUnix,
				t2Path: "/v1/charges?created%5Bgte%5D=" + yestUnix,
				liveT2: "/v1/charges?created%5Bgte%5D=" + todayUnix,
			},
			{
				label:  "iso_instant",
				t1Path: "/v1/events?timeMin=2026-12-24T00:00:00Z",
				t2Path: "/v1/events?timeMin=2026-12-23T00:00:00Z",
				liveT2: "/v1/events?timeMin=2026-12-24T00:00:00Z",
			},
			{
				label:  "dated_folder",
				t1Path: "/reports/2026/12/24/summary",
				t2Path: "/reports/2026/12/23/summary",
				liveT2: "/reports/2026/12/24/summary",
			},
		}

		for _, dc := range dateCases {
			for _, allowCold := range []bool{true, false} {
				name := fmt.Sprintf("%s_cold_%v", dc.label, allowCold)
				t.Run(name, func(t *testing.T) {
					dT1Start := recDay
					dT1End := recDay.Add(10 * time.Second)
					dT2Start := recDay.Add(20 * time.Second)
					dT2End := recDay.Add(30 * time.Second)

					m1 := makeDynHTTPMock("dt1-"+dc.label, http.MethodGet, "api.local", dc.t1Path, "", "", `{"owner":"tc1-today"}`, dT1Start.Add(time.Second))
					m2 := makeDynHTTPMock("dt2-"+dc.label, http.MethodGet, "api.local", dc.t2Path, "", "", `{"owner":"tc2-yesterday"}`, dT2Start.Add(time.Second))
					loaded := writeAndLoadYAML(t, []*models.Mock{m1, m2})

					diskD, err := NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
					if err != nil {
						t.Fatalf("NewDiskMocksWithBudget: %v", err)
					}
					t.Cleanup(func() { _ = diskD.Close() })
					for _, m := range loaded {
						if err := diskD.Add(m); err != nil {
							t.Fatalf("diskD.Add: %v", err)
						}
					}
					diskD.Finalize()

					h := httpint.New(zap.NewNop())
					mm := NewMockManager(nil, nil, zap.NewNop())
					defer mm.Close()
					mm.ResetForReplaySession()
					mm.ArmSetFence()
					mm.SetExactMatching(true)
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return replayDay, true })
					mm.SetRecordingSource(diskD.RangeKeys)
					mm.SeedRecordedWindows([]models.TestWindow{
						{TestCase: "tc-1", Start: dT1Start, End: dT1End},
						{TestCase: "tc-2", Start: dT2Start, End: dT2End},
					})
					if allowCold {
						mm.SetColdCacheSource(diskD.RangeKeysMeta)
						mm.SetColdCacheOwners(map[string]string{
							loaded[0].Name: "tc-1",
							loaded[1].Name: "tc-2",
						}, []string{"tc-1", "tc-2"}, nil, false)
					}
					mm.SetMocksWithWindow([]*models.Mock{loaded[1]}, nil, models.BaseTime, dT2End.Add(time.Hour))
					mm.ServeExactTest("tc-2", []*models.Mock{loaded[1]})

					st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "api.local", dc.liveT2, "", "", nil))
					if st != http.StatusOK || b != `{"owner":"tc2-yesterday"}` {
						t.Fatalf("[%s] moved date one day later must serve tc-2's own recording: status=%d body=%q", name, st, b)
					}
				})
			}
		}
	})

	// Part E: Another test's secret-redacted or noisy URL recording must never
	// trigger the known-value refusal on an open test's look-alike read; and a
	// spilled (>8 KiB) cross-test cold-cache read must hydrate cleanly.
	t.Run("redacted_or_noisy_other_test_never_blocks_and_spilled_cold_read_hydrates", func(t *testing.T) {
		mRedacted := makeDynHTTPMock("t1-redacted", http.MethodGet, "store.local", "/v1/docs/[REDACTED]", "", "", `{"doc":"redacted"}`, t1Start.Add(time.Second))
		mRedacted.Noise = []string{"[REDACTED]"}
		mOwn := makeDynHTTPMock("t2-own-uuid", http.MethodGet, "store.local", "/v1/docs/11111111-1111-4111-8111-111111111111", "", "", `{"doc":"t2-own"}`, t2Start.Add(time.Second))
		loaded := writeAndLoadYAML(t, []*models.Mock{mRedacted, mOwn})

		h := httpint.New(zap.NewNop())
		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow(loaded, nil, models.BaseTime, t2End.Add(time.Hour))
		mm.ServeExactTest("tc-2", []*models.Mock{loaded[1]})

		st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "store.local", "/v1/docs/22222222-2222-4222-8222-222222222222", "", "", nil))
		if st != http.StatusOK || b != `{"doc":"t2-own"}` {
			t.Fatalf("redacted/noisy other test must not cause 502 on own look-alike: status=%d body=%q", st, b)
		}

		// Spilled >10 KiB response cross-test cold-cache read.
		bigBody := `{"payload":"` + strings.Repeat("A", 12*1024) + `"}`
		mBig1 := makeDynHTTPMock("t1-spilled", http.MethodGet, "store.local", "/v1/blob/item-x", "", "", bigBody, t1Start.Add(time.Second))
		mBig2 := makeDynHTTPMock("t2-spilled", http.MethodGet, "store.local", "/v1/blob/item-y", "", "", `{"payload":"t2-y"}`, t2Start.Add(time.Second))
		loadedBig := writeAndLoadYAML(t, []*models.Mock{mBig1, mBig2})

		diskBig, err := NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget(spilled): %v", err)
		}
		t.Cleanup(func() { _ = diskBig.Close() })
		for _, m := range loadedBig {
			if err := diskBig.Add(m); err != nil {
				t.Fatalf("diskBig.Add(%s): %v", m.Name, err)
			}
		}
		diskBig.Finalize()

		mmBig := NewMockManager(nil, nil, zap.NewNop())
		defer mmBig.Close()
		mmBig.ResetForReplaySession()
		mmBig.ArmSetFence()
		mmBig.SetExactMatching(true)
		mmBig.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: t1Start, End: t1End},
			{TestCase: "tc-2", Start: t2Start, End: t2End},
		})
		mmBig.SetColdCacheSource(diskBig.RangeKeysMeta)
		mmBig.SetColdCacheOwners(map[string]string{
			loadedBig[0].Name: "tc-1",
			loadedBig[1].Name: "tc-2",
		}, []string{"tc-1", "tc-2"}, nil, false)
		mmBig.SetMocksWithWindow([]*models.Mock{loadedBig[1]}, nil, models.BaseTime, t2End.Add(time.Hour))
		mmBig.ServeExactTest("tc-2", []*models.Mock{loadedBig[1]})

		if st, b, _ := sendDynamicRawHTTP(t, h, mmBig, makeRawReq(http.MethodGet, "store.local", "/v1/blob/item-x", "", "", nil)); st != http.StatusOK || b != bigBody {
			t.Fatalf("spilled >10 KiB cross-test cold-cache read must hydrate and serve: status=%d len=%d want len=%d", st, len(b), len(bigBody))
		}
	})

	// Part F: Re-opening the same test via ServeExactTest without restaging
	// (as --retry-passing-test does) must start fresh per-test bindings so
	// fresh app-minted UUIDs on attempt 2 never collide with attempt 1.
	t.Run("same_test_retried_without_restage_gets_fresh_bindings", func(t *testing.T) {
		mPost := makeDynHTTPMock("retry-post", http.MethodPost, "orders.local", "/v1/orders", "application/json", `{"id":"11111111-1111-4111-8111-111111111111"}`, `{"ok":true,"id":"11111111-1111-4111-8111-111111111111"}`, t1Start.Add(time.Second))
		loaded := writeAndLoadYAML(t, []*models.Mock{mPost})

		h := httpint.New(zap.NewNop())
		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow(loaded, nil, models.BaseTime, t1End.Add(time.Hour))

		// Attempt 1: binds recorded UUID -> L1.
		mm.ServeExactTest("tc-1", []*models.Mock{loaded[0].ShallowCopy()})
		l1 := "22222222-2222-4222-8222-222222222222"
		st1, b1, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "orders.local", "/v1/orders", "application/json", fmt.Sprintf(`{"id":%q}`, l1), nil))
		if st1 != http.StatusOK || !strings.Contains(b1, l1) {
			t.Fatalf("retry attempt 1 failed: status=%d body=%q", st1, b1)
		}

		// Attempt 2: re-open tc-1 WITHOUT SetMocksWithWindow; send fresh L2.
		mm.ServeExactTest("tc-1", []*models.Mock{loaded[0].ShallowCopy()})
		l2 := "33333333-3333-4333-8333-333333333333"
		st2, b2, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodPost, "orders.local", "/v1/orders", "application/json", fmt.Sprintf(`{"id":%q}`, l2), nil))
		if st2 != http.StatusOK || !strings.Contains(b2, l2) {
			t.Fatalf("retry attempt 2 without restage must not collide with attempt 1 bindings: status=%d body=%q", st2, b2)
		}
	})

	// Part G: Outside-test recordings (ServeExactWorker) shown inside an open
	// test (ServeExactTest):
	//  - short.newfirst: GET mix-2 (new), mix-0, mix-1 -> refused, own, own
	//    (and inside a test where mix-2 claimed mix-0's recording, mix-0 still
	//    counts as a known recorded value and never receives mix-1's answer).
	//  - short.write: DELETE mix-0, mix-0, mix-1 -> own, refused, own.
	//  - short.writenew: DELETE mix-0, mix-2 (new), mix-0 -> own, refused, refused.
	t.Run("outside_worker_short_reads_and_deletes_never_cross_serve", func(t *testing.T) {
		tStart := models.BaseTime.Add(time.Second)
		// G1: GET mix-2, mix-0, mix-1 against outside-test recordings (ServeExactWorker).
		mG0 := makeDynHTTPMock("out-get-0", http.MethodGet, "store.local", "/v1/vals?k=mix-0", "", "", `{"row":"mix-0"}`, tStart.Add(time.Second))
		mG1 := makeDynHTTPMock("out-get-1", http.MethodGet, "store.local", "/v1/vals?k=mix-1", "", "", `{"row":"mix-1"}`, tStart.Add(2*time.Second))
		loadedG := writeAndLoadYAML(t, []*models.Mock{mG0, mG1})
		for _, m := range loadedG {
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.Consume = models.ConsumeReuse
		}
		h := httpint.New(zap.NewNop())
		mmG := NewMockManager(nil, nil, zap.NewNop())
		defer mmG.Close()
		mmG.SetExactMatching(true)
		mmG.SetMocksWithWindow(nil, loadedG, models.BaseTime, t2End.Add(time.Hour))
		mmG.ServeExactWorker([]string{loadedG[0].Name, loadedG[1].Name})
		mmG.ServeExactTest("tc-1", nil)

		if st, b, _ := sendDynamicRawHTTP(t, h, mmG, makeRawReq(http.MethodGet, "store.local", "/v1/vals?k=mix-2", "", "", nil)); st == http.StatusOK {
			t.Fatalf("G1 outside GET mix-2 must be refused, got 200 body=%q", b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmG, makeRawReq(http.MethodGet, "store.local", "/v1/vals?k=mix-0", "", "", nil)); st != http.StatusOK || b != `{"row":"mix-0"}` {
			t.Fatalf("G1 outside GET mix-0 must serve own: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmG, makeRawReq(http.MethodGet, "store.local", "/v1/vals?k=mix-1", "", "", nil)); st != http.StatusOK || b != `{"row":"mix-1"}` {
			t.Fatalf("G1 outside GET mix-1 must serve own: status=%d body=%q", st, b)
		}

		// G1b: Inside a test (own mocks): GET mix-2 claims mix-0's recording as
		// look-alike; then known mix-0 MUST NOT steal mix-1, and mix-1 gets own!
		mIn0 := makeDynHTTPMock("in-get-0", http.MethodGet, "store.local", "/v1/vals?k=mix-0", "", "", `{"row":"in-mix-0"}`, t1Start.Add(time.Second))
		mIn1 := makeDynHTTPMock("in-get-1", http.MethodGet, "store.local", "/v1/vals?k=mix-1", "", "", `{"row":"in-mix-1"}`, t1Start.Add(2*time.Second))
		loadedIn := writeAndLoadYAML(t, []*models.Mock{mIn0, mIn1})
		mmIn := NewMockManager(nil, nil, zap.NewNop())
		defer mmIn.Close()
		mmIn.SetExactMatching(true)
		mmIn.SetMocksWithWindow(loadedIn, nil, models.BaseTime, t2End.Add(time.Hour))
		mmIn.ServeExactTest("tc-1", loadedIn)

		_, _, _ = sendDynamicRawHTTP(t, h, mmIn, makeRawReq(http.MethodGet, "store.local", "/v1/vals?k=mix-2", "", "", nil))
		if st, b, _ := sendDynamicRawHTTP(t, h, mmIn, makeRawReq(http.MethodGet, "store.local", "/v1/vals?k=mix-0", "", "", nil)); st == http.StatusOK && b == `{"row":"in-mix-1"}` {
			t.Fatalf("G1b known GET mix-0 must never receive mix-1's answer after mix-2 claimed mix-0's recording: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmIn, makeRawReq(http.MethodGet, "store.local", "/v1/vals?k=mix-1", "", "", nil)); st != http.StatusOK || b != `{"row":"in-mix-1"}` {
			t.Fatalf("G1b GET mix-1 must still serve own recording: status=%d body=%q", st, b)
		}

		// G2: DELETE mix-0, mix-0, mix-1 against outside-test recordings.
		mD0 := makeDynHTTPMock("out-del-0", http.MethodDelete, "store.local", "/v1/vals/mix-0", "", "", `{"del":"mix-0"}`, tStart.Add(time.Second))
		mD1 := makeDynHTTPMock("out-del-1", http.MethodDelete, "store.local", "/v1/vals/mix-1", "", "", `{"del":"mix-1"}`, tStart.Add(2*time.Second))
		loadedD := writeAndLoadYAML(t, []*models.Mock{mD0, mD1})
		for _, m := range loadedD {
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.Consume = models.ConsumeReuse
		}
		mmD := NewMockManager(nil, nil, zap.NewNop())
		defer mmD.Close()
		mmD.SetExactMatching(true)
		mmD.SetMocksWithWindow(nil, loadedD, models.BaseTime, t2End.Add(time.Hour))
		mmD.ServeExactWorker([]string{loadedD[0].Name, loadedD[1].Name})
		mmD.ServeExactTest("tc-1", nil)

		if st, b, _ := sendDynamicRawHTTP(t, h, mmD, makeRawReq(http.MethodDelete, "store.local", "/v1/vals/mix-0", "", "", nil)); st != http.StatusOK || b != `{"del":"mix-0"}` {
			t.Fatalf("G2 DELETE #1 mix-0: status=%d body=%q, want 200 mix-0", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmD, makeRawReq(http.MethodDelete, "store.local", "/v1/vals/mix-0", "", "", nil)); st == http.StatusOK {
			t.Fatalf("G2 DELETE #2 repeated mix-0 must be refused (never served mix-1), got 200 body=%q", b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmD, makeRawReq(http.MethodDelete, "store.local", "/v1/vals/mix-1", "", "", nil)); st != http.StatusOK || b != `{"del":"mix-1"}` {
			t.Fatalf("G2 DELETE #3 mix-1 must serve own: status=%d body=%q", st, b)
		}

		// G3: DELETE mix-0, mix-2 (new), mix-0 against outside-test recordings.
		loadedDN := writeAndLoadYAML(t, []*models.Mock{mD0, mD1})
		for _, m := range loadedDN {
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.Consume = models.ConsumeReuse
		}
		mmDN := NewMockManager(nil, nil, zap.NewNop())
		defer mmDN.Close()
		mmDN.SetExactMatching(true)
		mmDN.SetMocksWithWindow(nil, loadedDN, models.BaseTime, t2End.Add(time.Hour))
		mmDN.ServeExactWorker([]string{loadedDN[0].Name, loadedDN[1].Name})
		mmDN.ServeExactTest("tc-1", nil)

		if st, b, _ := sendDynamicRawHTTP(t, h, mmDN, makeRawReq(http.MethodDelete, "store.local", "/v1/vals/mix-0", "", "", nil)); st != http.StatusOK || b != `{"del":"mix-0"}` {
			t.Fatalf("G3 DELETE #1 mix-0: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmDN, makeRawReq(http.MethodDelete, "store.local", "/v1/vals/mix-2", "", "", nil)); st == http.StatusOK {
			t.Fatalf("G3 DELETE #2 new mix-2 must be refused (never served mix-1), got 200 body=%q", b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmDN, makeRawReq(http.MethodDelete, "store.local", "/v1/vals/mix-0", "", "", nil)); st == http.StatusOK {
			t.Fatalf("G3 DELETE #3 repeated mix-0 must be refused, got 200 body=%q", b)
		}
	})

	// Part H: Regression rows for repeat-read, moved-date, and startup edge cases:
	//  - H1: Y-before-X in tc-2 (ConsumedInCallView already holds Y): X must
	//    NEVER get Y via strictDynamicRepeatRead (B1 gets tc-1's X, B2 refuses).
	//  - H2: POST write with moved date 1 day later (cross-test & same-test
	//    D+1, D) serves own unused recording for ISO date and midnight instant.
	//  - H3: Startup worker recording with measured duration_ms (120 -> 95)
	//    and startup moved date stay served inside an open test.
	//  - H4: Same-day non-midnight & midnight today vs yesterday stay BLOCKED
	//    by the known-value guard (never falsely treated as clock-moved).
	t.Run("y_before_x_post_moved_date_startup_measured_and_same_day_guard", func(t *testing.T) {
		h := httpint.New(zap.NewNop())

		// H1: Y-before-X in tc-2 (both cold-cache allowed and disallowed).
		mHX := makeDynHTTPMock("h1-t1-x", http.MethodGet, "store.local", "/v1/vals?k=mix-0", "", "", `{"owner":"t1-mix-0"}`, t1Start.Add(time.Second))
		mHY := makeDynHTTPMock("h1-t2-y", http.MethodGet, "store.local", "/v1/vals?k=mix-1", "", "", `{"owner":"t2-mix-1"}`, t2Start.Add(time.Second))
		for _, allowCold := range []bool{true, false} {
			loadedH1 := writeAndLoadYAML(t, []*models.Mock{mHX, mHY})
			diskH1, err := NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget(H1): %v", err)
			}
			t.Cleanup(func() { _ = diskH1.Close() })
			for _, m := range loadedH1 {
				if err := diskH1.Add(m); err != nil {
					t.Fatalf("diskH1.Add: %v", err)
				}
			}
			diskH1.Finalize()

			mmH1 := NewMockManager(nil, nil, zap.NewNop())
			defer mmH1.Close()
			mmH1.ResetForReplaySession()
			mmH1.ArmSetFence()
			mmH1.SetExactMatching(true)
			mmH1.SetRecordingSource(diskH1.RangeKeys)
			mmH1.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "tc-1", Start: t1Start, End: t1End},
				{TestCase: "tc-2", Start: t2Start, End: t2End},
			})
			if allowCold {
				mmH1.SetColdCacheSource(diskH1.RangeKeysMeta)
				mmH1.SetColdCacheOwners(map[string]string{
					loadedH1[0].Name: "tc-1",
					loadedH1[1].Name: "tc-2",
				}, []string{"tc-1", "tc-2"}, nil, false)
			}
			mmH1.SetMocksWithWindow([]*models.Mock{loadedH1[1]}, nil, models.BaseTime, t2End.Add(time.Hour))
			mmH1.ServeExactTest("tc-2", []*models.Mock{loadedH1[1]})

			// Call 1: tc-2's own Y first (consumes Y into ConsumedInCallView).
			if st, b, _ := sendDynamicRawHTTP(t, h, mmH1, makeRawReq(http.MethodGet, "store.local", "/v1/vals?k=mix-1", "", "", nil)); st != http.StatusOK || b != `{"owner":"t2-mix-1"}` {
				t.Fatalf("H1(cold=%v) own Y first failed: status=%d body=%q", allowCold, st, b)
			}
			// Call 2: tc-1's X next -- must NEVER get tc-2's consumed Y!
			st2, b2, _ := sendDynamicRawHTTP(t, h, mmH1, makeRawReq(http.MethodGet, "store.local", "/v1/vals?k=mix-0", "", "", nil))
			if allowCold {
				if st2 != http.StatusOK || b2 != `{"owner":"t1-mix-0"}` {
					t.Fatalf("H1(cold=true) Y-before-X must serve tc-1 X, got status=%d body=%q", st2, b2)
				}
			} else if st2 == http.StatusOK {
				t.Fatalf("H1(cold=false) Y-before-X must refuse X (never serve tc-2 Y), got 200 body=%q", b2)
			}
		}

		// H2: POST write with moved date 1 day later (cross-test & same-test D+1, D).
		recDay := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
		replayDay := recDay.Add(24 * time.Hour)
		postBodies := []struct {
			label string
			t1    string
			t2    string
			live1 string
			live2 string
		}{
			{
				label: "iso_date_range",
				t1:    `{"query":{"range":{"created_at":{"gte":"2026-12-24","lt":"2026-12-25"}}}}`,
				t2:    `{"query":{"range":{"created_at":{"gte":"2026-12-23","lt":"2026-12-24"}}}}`,
				live1: `{"query":{"range":{"created_at":{"gte":"2026-12-25","lt":"2026-12-26"}}}}`,
				live2: `{"query":{"range":{"created_at":{"gte":"2026-12-24","lt":"2026-12-25"}}}}`,
			},
			{
				label: "midnight_instant",
				t1:    `{"since":"2026-12-24T00:00:00Z"}`,
				t2:    `{"since":"2026-12-23T00:00:00Z"}`,
				live1: `{"since":"2026-12-25T00:00:00Z"}`,
				live2: `{"since":"2026-12-24T00:00:00Z"}`,
			},
		}
		for _, pb := range postBodies {
			// Cross-test POST moved date 1 day later.
			mp1 := makeDynHTTPMock("h2-t1-"+pb.label, http.MethodPost, "es.local", "/orders/_search", "application/json", pb.t1, `{"hits":"t1"}`, recDay.Add(time.Second))
			mp2 := makeDynHTTPMock("h2-t2-"+pb.label, http.MethodPost, "es.local", "/orders/_search", "application/json", pb.t2, `{"hits":"t2"}`, recDay.Add(21*time.Second))
			loadedP := writeAndLoadYAML(t, []*models.Mock{mp1, mp2})
			mmP := NewMockManager(nil, nil, zap.NewNop())
			defer mmP.Close()
			mmP.SetExactMatching(true)
			mmP.SetAppClock(func(time.Time) (time.Time, bool) { return replayDay, true })
			mmP.SetMocksWithWindow(loadedP, nil, models.BaseTime, recDay.Add(time.Hour))
			mmP.ServeExactTest("tc-2", []*models.Mock{loadedP[1]})
			if st, b, _ := sendDynamicRawHTTP(t, h, mmP, makeRawReq(http.MethodPost, "es.local", "/orders/_search", "application/json", pb.live2, nil)); st != http.StatusOK || b != `{"hits":"t2"}` {
				t.Fatalf("H2 cross-test POST moved date [%s] failed: status=%d body=%q", pb.label, st, b)
			}

			// Same-test POST moved date 1 day later: D+1 then D -> t1 then t2.
			loadedPSame := writeAndLoadYAML(t, []*models.Mock{mp1, mp2})
			mmPSame := NewMockManager(nil, nil, zap.NewNop())
			defer mmPSame.Close()
			mmPSame.SetExactMatching(true)
			mmPSame.SetAppClock(func(time.Time) (time.Time, bool) { return replayDay, true })
			mmPSame.SetMocksWithWindow(loadedPSame, nil, models.BaseTime, recDay.Add(time.Hour))
			mmPSame.ServeExactTest("tc-1", loadedPSame)
			if st, b, _ := sendDynamicRawHTTP(t, h, mmPSame, makeRawReq(http.MethodPost, "es.local", "/orders/_search", "application/json", pb.live1, nil)); st != http.StatusOK || b != `{"hits":"t1"}` {
				t.Fatalf("H2 same-test POST D+1 [%s] failed: status=%d body=%q", pb.label, st, b)
			}
			if st, b, _ := sendDynamicRawHTTP(t, h, mmPSame, makeRawReq(http.MethodPost, "es.local", "/orders/_search", "application/json", pb.live2, nil)); st != http.StatusOK || b != `{"hits":"t2"}` {
				t.Fatalf("H2 same-test POST D [%s] failed: status=%d body=%q", pb.label, st, b)
			}
		}

		// H3: Startup worker recordings with measured duration_ms, mixed pod
		// host + duration_ms body fields, and moved date stay served inside an
		// open test.
		mHB := makeDynHTTPMock("h3-hb", http.MethodPost, "metrics.local", "/heartbeat", "application/json", `{"job":"sync","host":"pod-rec-1","duration_ms":120}`, `{"ok":true,"hb":1}`, recDay.Add(-5*time.Second))
		mHB.TestModeInfo.Lifetime = models.LifetimeSession
		mHB.TestModeInfo.Consume = models.ConsumeReuse
		mDateW := makeDynHTTPMock("h3-date", http.MethodGet, "metrics.local", "/status?day=2026-12-24", "", "", `{"ok":true,"day":1}`, recDay.Add(-4*time.Second))
		mDateW.TestModeInfo.Lifetime = models.LifetimeSession
		mDateW.TestModeInfo.Consume = models.ConsumeReuse
		loadedH3 := writeAndLoadYAML(t, []*models.Mock{mHB, mDateW})
		for _, m := range loadedH3 {
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.Consume = models.ConsumeReuse
		}
		mmH3 := NewMockManager(nil, nil, zap.NewNop())
		defer mmH3.Close()
		mmH3.SetExactMatching(true)
		mmH3.SetAppClock(func(time.Time) (time.Time, bool) { return replayDay, true })
		mmH3.SetMocksWithWindow(nil, loadedH3, models.BaseTime, recDay.Add(time.Hour))
		mmH3.ServeExactWorker([]string{loadedH3[0].Name, loadedH3[1].Name})
		mmH3.ServeExactTest("tc-1", nil)
		if st, b, _ := sendDynamicRawHTTP(t, h, mmH3, makeRawReq(http.MethodPost, "metrics.local", "/heartbeat", "application/json", `{"job":"sync","host":"pod-live-2","duration_ms":95}`, nil)); st != http.StatusOK || b != `{"ok":true,"hb":1}` {
			t.Fatalf("H3 startup heartbeat with new host + duration_ms must serve inside test: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmH3, makeRawReq(http.MethodGet, "metrics.local", "/status?day=2026-12-25", "", "", nil)); st != http.StatusOK || b != `{"ok":true,"day":1}` {
			t.Fatalf("H3 startup moved date must serve inside test: status=%d body=%q", st, b)
		}

		// H4: Same-day replay (+5s, NO day shift): tc-1 today vs tc-2 yesterday
		// (non-midnight ISO, midnight ISO, Unix seconds, /YYYY/MM/DD/) must stay
		// blocked by the known-value guard (refused when cold-cache off, never
		// served tc-2's yesterday recording).
		sameDayReplay := recDay.Add(5 * time.Second)
		todayUnix := fmt.Sprintf("%d", time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC).Unix())
		yestUnix := fmt.Sprintf("%d", time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC).Unix())
		sameDayCases := []struct {
			label  string
			t1Path string
			t2Path string
		}{
			{"non_midnight_iso", "/v1/events?since=2026-12-24T11:59:59Z", "/v1/events?since=2026-12-23T11:59:59Z"},
			{"midnight_iso", "/v1/events?timeMin=2026-12-24T00:00:00Z", "/v1/events?timeMin=2026-12-23T00:00:00Z"},
			{"unix_seconds", "/v1/charges?created%5Bgte%5D=" + todayUnix, "/v1/charges?created%5Bgte%5D=" + yestUnix},
			{"dated_folder", "/reports/2026/12/24/summary", "/reports/2026/12/23/summary"},
		}
		for _, sc := range sameDayCases {
			ms1 := makeDynHTTPMock("h4-t1-"+sc.label, http.MethodGet, "api.local", sc.t1Path, "", "", `{"owner":"t1-today"}`, recDay.Add(time.Second))
			ms2 := makeDynHTTPMock("h4-t2-"+sc.label, http.MethodGet, "api.local", sc.t2Path, "", "", `{"owner":"t2-yesterday"}`, recDay.Add(2*time.Second))
			loadedS := writeAndLoadYAML(t, []*models.Mock{ms1, ms2})
			mmS := NewMockManager(nil, nil, zap.NewNop())
			defer mmS.Close()
			mmS.SetExactMatching(true)
			mmS.SetAppClock(func(time.Time) (time.Time, bool) { return sameDayReplay, true })
			mmS.SetMocksWithWindow(loadedS, nil, models.BaseTime, recDay.Add(time.Hour))
			mmS.ServeExactTest("tc-2", []*models.Mock{loadedS[1]})
			if st, b, _ := sendDynamicRawHTTP(t, h, mmS, makeRawReq(http.MethodGet, "api.local", sc.t1Path, "", "", nil)); st == http.StatusOK {
				t.Fatalf("H4 same-day [%s] tc-1 today asked in tc-2 must be refused (never served tc-2 yesterday), got 200 body=%q", sc.label, b)
			}
		}
	})

	// Part I: Shipped Agent.stageMocks default wiring (NO SetRecordingSource):
	//  - I1 (disk set): SetRecordedOfKind(disk.RangeKind) + SetRecordedAll,
	//    only tc-2 staged in RAM -> both GET (cold-cache off) and POST/DELETE
	//    writes recorded in tc-1 on disk must be caught and refused in tc-2.
	//  - I2 (resident set): SetMocksWithWindow(tc2Only) + SetRecordedAll, NO
	//    SetRecordedOfKind, NO SetRecordingSource -> both GET and POST from
	//    tc-1 must be caught and refused in tc-2.
	t.Run("shipped_agent_wiring_disk_and_resident_without_recording_source", func(t *testing.T) {
		h := httpint.New(zap.NewNop())

		mGet1 := makeDynHTTPMock("i-t1-get", http.MethodGet, "store.local", "/v1/vals?k=mix-0", "", "", `{"owner":"t1-get"}`, t1Start.Add(time.Second))
		mGet2 := makeDynHTTPMock("i-t2-get", http.MethodGet, "store.local", "/v1/vals?k=mix-1", "", "", `{"owner":"t2-get"}`, t2Start.Add(time.Second))
		mPost1 := makeDynHTTPMock("i-t1-post", http.MethodPost, "store.local", "/v1/items", "application/json", `{"code":"mix-0"}`, `{"owner":"t1-post"}`, t1Start.Add(2*time.Second))
		mPost2 := makeDynHTTPMock("i-t2-post", http.MethodPost, "store.local", "/v1/items", "application/json", `{"code":"mix-1"}`, `{"owner":"t2-post"}`, t2Start.Add(2*time.Second))
		mDel1 := makeDynHTTPMock("i-t1-del", http.MethodDelete, "store.local", "/v1/items/mix-0", "", "", `{"owner":"t1-del"}`, t1Start.Add(3*time.Second))
		mDel2 := makeDynHTTPMock("i-t2-del", http.MethodDelete, "store.local", "/v1/items/mix-1", "", "", `{"owner":"t2-del"}`, t2Start.Add(3*time.Second))

		// I1: Disk set via SetRecordedOfKind(disk.RangeKind) + SetRecordedAll (no SetRecordingSource).
		loadedDisk := writeAndLoadYAML(t, []*models.Mock{mGet1, mGet2, mPost1, mPost2, mDel1, mDel2})
		diskI, err := NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget(I1): %v", err)
		}
		t.Cleanup(func() { _ = diskI.Close() })
		for _, m := range loadedDisk {
			if err := diskI.Add(m); err != nil {
				t.Fatalf("diskI.Add(%s): %v", m.Name, err)
			}
		}
		diskI.Finalize()

		mmDisk := NewMockManager(nil, nil, zap.NewNop())
		defer mmDisk.Close()
		mmDisk.SetExactMatching(true)
		mmDisk.SetRecordedOfKind(diskI.RangeKind)
		mmDisk.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			return diskI.RangeKind(models.HTTP, visit)
		})
		tc2Disk := []*models.Mock{loadedDisk[1], loadedDisk[3], loadedDisk[5]}
		mmDisk.SetMocksWithWindow(tc2Disk, nil, models.BaseTime, t2End.Add(time.Hour))
		mmDisk.ServeExactTest("tc-2", tc2Disk)

		if st, b, _ := sendDynamicRawHTTP(t, h, mmDisk, makeRawReq(http.MethodGet, "store.local", "/v1/vals?k=mix-0", "", "", nil)); st == http.StatusOK {
			t.Fatalf("I1 disk GET mix-0 (cold-cache off, no SetRecordingSource) must be refused, got 200 body=%q", b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmDisk, makeRawReq(http.MethodPost, "store.local", "/v1/items", "application/json", `{"code":"mix-0"}`, nil)); st == http.StatusOK {
			t.Fatalf("I1 disk POST mix-0 (no SetRecordingSource) must be refused, got 200 body=%q", b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmDisk, makeRawReq(http.MethodDelete, "store.local", "/v1/items/mix-0", "", "", nil)); st == http.StatusOK {
			t.Fatalf("I1 disk DELETE mix-0 (no SetRecordingSource) must be refused, got 200 body=%q", b)
		}
		// Own tc-2 recordings must remain unspent and serve cleanly.
		if st, b, _ := sendDynamicRawHTTP(t, h, mmDisk, makeRawReq(http.MethodGet, "store.local", "/v1/vals?k=mix-1", "", "", nil)); st != http.StatusOK || b != `{"owner":"t2-get"}` {
			t.Fatalf("I1 disk own GET mix-1 failed: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmDisk, makeRawReq(http.MethodPost, "store.local", "/v1/items", "application/json", `{"code":"mix-1"}`, nil)); st != http.StatusOK || b != `{"owner":"t2-post"}` {
			t.Fatalf("I1 disk own POST mix-1 failed: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmDisk, makeRawReq(http.MethodDelete, "store.local", "/v1/items/mix-1", "", "", nil)); st != http.StatusOK || b != `{"owner":"t2-del"}` {
			t.Fatalf("I1 disk own DELETE mix-1 failed: status=%d body=%q", st, b)
		}

		// I2: Resident set via SetRecordedAll ONLY (SetRecordedOfKind=nil, SetRecordingSource=nil).
		loadedRes := writeAndLoadYAML(t, []*models.Mock{mGet1, mGet2, mPost1, mPost2})
		mmRes := NewMockManager(nil, nil, zap.NewNop())
		defer mmRes.Close()
		mmRes.SetExactMatching(true)
		mmRes.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range loadedRes {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					break
				}
			}
			return nil
		})
		tc2Res := []*models.Mock{loadedRes[1], loadedRes[3]}
		mmRes.SetMocksWithWindow(tc2Res, nil, models.BaseTime, t2End.Add(time.Hour))
		mmRes.ServeExactTest("tc-2", tc2Res)

		if st, b, _ := sendDynamicRawHTTP(t, h, mmRes, makeRawReq(http.MethodGet, "store.local", "/v1/vals?k=mix-0", "", "", nil)); st == http.StatusOK {
			t.Fatalf("I2 resident GET mix-0 (SetRecordedAll only) must be refused, got 200 body=%q", b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmRes, makeRawReq(http.MethodPost, "store.local", "/v1/items", "application/json", `{"code":"mix-0"}`, nil)); st == http.StatusOK {
			t.Fatalf("I2 resident POST mix-0 (SetRecordedAll only) must be refused, got 200 body=%q", b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmRes, makeRawReq(http.MethodGet, "store.local", "/v1/vals?k=mix-1", "", "", nil)); st != http.StatusOK || b != `{"owner":"t2-get"}` {
			t.Fatalf("I2 resident own GET mix-1 failed: status=%d body=%q", st, b)
		}
		if st, b, _ := sendDynamicRawHTTP(t, h, mmRes, makeRawReq(http.MethodPost, "store.local", "/v1/items", "application/json", `{"code":"mix-1"}`, nil)); st != http.StatusOK || b != `{"owner":"t2-post"}` {
			t.Fatalf("I2 resident own POST mix-1 failed: status=%d body=%q", st, b)
		}
	})

	// Part J: Snapshot cache reuse across mid-set per-test window slides,
	// targeted verification load count (zero decodes of unrelated mocks), and
	// fail-closed behavior on recorded-set load errors.
	t.Run("exact_index_reused_across_window_slides_targeted_load_and_fail_closed", func(t *testing.T) {
		h := httpint.New(zap.NewNop())

		m1 := makeDynHTTPMock("j-t1-x", http.MethodGet, "store.local", "/v1/vals/mix-0", "", "", `{"owner":"t1-x"}`, t1Start.Add(time.Second))
		m2 := makeDynHTTPMock("j-t2-y", http.MethodGet, "store.local", "/v1/vals/mix-1", "", "", `{"owner":"t2-y"}`, t2Start.Add(time.Second))
		mUnrel := makeDynHTTPMock("j-unrelated", http.MethodGet, "store.local", "/v1/other/zzz", "", "", `{"owner":"other"}`, t1Start.Add(2*time.Second))
		// Place j-unrelated BEFORE j-t1-x so targeted verification must skip
		// j-unrelated instead of stopping only because j-t1-x came first.
		loaded := writeAndLoadYAML(t, []*models.Mock{mUnrel, m2, m1})
		unrelName := loaded[0].Name
		targetName := loaded[2].Name

		var rangeCalls, unrelatedLoads, targetLoads int
		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetExactMatching(true)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			rangeCalls++
			for _, m := range loaded {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) {
					switch mc.Name {
					case unrelName:
						unrelatedLoads++
					case targetName:
						targetLoads++
					}
					return mc, nil
				}) {
					break
				}
			}
			return nil
		})
		// Initial set staging (RecordedSetGen = 1).
		mm.SetMocksWithWindow([]*models.Mock{loaded[2]}, nil, models.BaseTime, t2End.Add(time.Hour))
		mm.ServeExactTest("tc-1", []*models.Mock{loaded[2]})

		// Dynamic miss in tc-1 builds both dynamicval KnownSet and exactSetSnapshot once.
		_, _, _ = sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "store.local", "/v1/vals/mix-9", "", "", nil))
		afterInit := rangeCalls
		if afterInit == 0 || afterInit > 2 {
			t.Fatalf("expected 1..2 initial full-set scans (KnownSet + exactSetSnapshot), got rangeCalls=%d", afterInit)
		}

		// Mid-set per-test window slide (non-BaseTime window): must NOT wipe snapshot!
		mm.SetMocksWithWindow([]*models.Mock{loaded[1]}, nil, t2Start, t2End)
		mm.ServeExactTest("tc-2", []*models.Mock{loaded[1]})
		// Dynamic miss in tc-2 must reuse cached snapshot (zero new full-set scans!).
		_, _, _ = sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "store.local", "/v1/vals/mix-8", "", "", nil))
		if rangeCalls != afterInit {
			t.Fatalf("mid-set window slide must reuse exactSetSnapshot without rescanning, got rangeCalls=%d (before slide=%d)", rangeCalls, afterInit)
		}

		// Re-open tc-2 with unused j-t2-y (an already-used own recording now
		// refuses unproved changed IDs directly without consulting disk) so
		// known-value hit for mix-0 exercises targeted verification on j-t1-x.
		mm.ServeExactTest("tc-2", []*models.Mock{loaded[1]})
		beforeUnrel := unrelatedLoads
		beforeTarget := targetLoads
		if st, b, _ := sendDynamicRawHTTP(t, h, mm, makeRawReq(http.MethodGet, "store.local", "/v1/vals/mix-0", "", "", nil)); st == http.StatusOK {
			t.Fatalf("known mix-0 in tc-2 must be refused, got 200 body=%q", b)
		}
		if unrelatedLoads != beforeUnrel {
			t.Fatalf("targeted verification must not load unrelated mock, unrelatedLoads %d -> %d", beforeUnrel, unrelatedLoads)
		}
		if targetLoads != beforeTarget+1 {
			t.Fatalf("targeted verification must load j-t1-x exactly once, targetLoads %d -> %d", beforeTarget, targetLoads)
		}

		// Fail-closed on load error in RangeAllRecordedSet.
		loadedErr := writeAndLoadYAML(t, []*models.Mock{m1, m2})
		mmErr := NewMockManager(nil, nil, zap.NewNop())
		defer mmErr.Close()
		mmErr.SetExactMatching(true)
		mmErr.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			visit("j-t1-x", func() (*models.Mock, error) {
				return nil, fmt.Errorf("simulated disk read error")
			})
			return nil
		})
		mmErr.SetMocksWithWindow([]*models.Mock{loadedErr[1]}, nil, models.BaseTime, t2End.Add(time.Hour))
		mmErr.ServeExactTest("tc-2", []*models.Mock{loadedErr[1]})
		if st, b, _ := sendDynamicRawHTTP(t, h, mmErr, makeRawReq(http.MethodGet, "store.local", "/v1/vals/mix-0", "", "", nil)); st == http.StatusOK {
			t.Fatalf("disk read error during exact-value index build must fail closed, got 200 body=%q", b)
		}
	})
}
