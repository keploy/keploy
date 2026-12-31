package http_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestHTTPNeverRecorded_BaseParityAndLoadCost uses ONLY APIs that exist on both
// unmodified parent a41323fdfe and this branch so the EXACT SAME test file runs
// unmodified on both heads to compare every call's status, body, and refusal
// report byte-for-byte, plus 30k DiskMocks load wall time and peak heap delta.
func TestHTTPNeverRecorded_BaseParityAndLoadCost(t *testing.T) {
	httpparser.SetURLRedaction(func(site httpparser.URLRedactionSite, live string) (string, bool) {
		return "REDACT:" + live, true
	})
	t.Cleanup(func() { httpparser.SetURLRedaction(nil) })

	// 1. Two-store fixture (per-test DiskMocks + session DiskMocks) matching
	// production agent.go layout, with an optional SetRecordedDiskStores hook
	// invoked via type assertion so this file compiles identically on parent.
	type diskStoresSetter interface {
		SetRecordedDiskStores(stores []*proxy.DiskMocks, extra ...[]*models.Mock)
	}

	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	test1Start := base.Add(5 * time.Minute)
	test1End := test1Start.Add(2 * time.Minute)

	newStore := func() *proxy.DiskMocks {
		d, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.Close() })
		d.SetIndexBudget(8 << 20)
		d.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
		return d
	}

	makeMock := func(name, method, rawURL, host, ct, reqBody, respBody string, ts time.Time, life models.Lifetime) *models.Mock {
		m := makeHTTPWindowMock(name, method, rawURL, respBody, ts)
		m.Spec.HTTPReq.Header = map[string]string{"Host": host}
		if ct != "" {
			m.Spec.HTTPReq.Header["Content-Type"] = ct
		}
		m.Spec.HTTPReq.Body = reqBody
		m.Spec.HTTPResp.Header = map[string]string{
			"Content-Length": fmt.Sprintf("%d", len(respBody)),
			"Content-Type":   "application/json",
		}
		m.TestModeInfo.Lifetime = life
		return m
	}

	perTestDisk := newStore()
	sessionDisk := newStore()

	// Session store: boot GET + audit POST /events + 60 plain-id items.
	if err := sessionDisk.Add(makeMock("boot-0", "GET", "http://api.internal/v1/boot/known", "api.internal", "", "", `{"boot":true}`, base.Add(time.Second), models.LifetimeSession)); err != nil {
		t.Fatal(err)
	}
	if err := sessionDisk.Add(makeMock("audit-events-1", "POST", "http://audit.internal/events", "audit.internal", "application/json", `{"event_id":"550e8400-e29b-41d4-a716-446655440001"}`, `{"ok":true}`, base.Add(2*time.Second), models.LifetimeSession)); err != nil {
		t.Fatal(err)
	}
	var sessionNames []string
	sessionNames = append(sessionNames, "boot-0", "audit-events-1")
	for i := 0; i < 60; i++ {
		name := fmt.Sprintf("rec-item-%d", i)
		if err := perTestDisk.Add(makeMock(name, "GET", fmt.Sprintf("http://api.internal/v1/items/%d", i+1), "api.internal", "", "", fmt.Sprintf(`{"id":%d}`, i+1), test1Start.Add(time.Duration(i)*time.Millisecond), models.LifetimePerTest)); err != nil {
			t.Fatal(err)
		}
	}
	// Per-test store: billing host, multipart, form-receipt, form-data, XML, flat JSON, nonce GET, data-bearing POST /v1/orders.
	mpRec := "--boundary-rec\r\nContent-Disposition: form-data; name=\"files\"; filename=\"index.html\"\r\nContent-Type: text/html\r\n\r\n<h1>hi</h1>\r\n--boundary-rec--\r\n"
	extraPerTest := []*models.Mock{
		makeMock("billing-charge-1", "POST", "http://billing.internal/charge", "billing.internal", "application/json", `{"amount":10}`, `{"charged":true}`, test1Start.Add(10*time.Second), models.LifetimePerTest),
		makeMock("mp-1", "POST", "http://gotenberg.internal/forms/chromium/convert/html", "gotenberg.internal", "multipart/form-data; boundary=boundary-rec", mpRec, "%PDF-1.4-ok", test1Start.Add(11*time.Second), models.LifetimePerTest),
		makeMock("form-receipt-1", "POST", "http://api.internal/track-receipt", "api.internal", "application/x-www-form-urlencoded", "status=ok&attempt=1", `{"ok":true}`, test1Start.Add(12*time.Second), models.LifetimePerTest),
		makeMock("form-data-1", "POST", "http://api.internal/track", "api.internal", "application/x-www-form-urlencoded", "status=ok&attempt=1", `{"id":42,"status":"accepted"}`, test1Start.Add(13*time.Second), models.LifetimePerTest),
		makeMock("xml-1", "POST", "http://api.internal/soap", "api.internal", "application/xml", `<req><ok>1</ok></req>`, `{"ok":true}`, test1Start.Add(14*time.Second), models.LifetimePerTest),
		makeMock("json-1", "POST", "http://api.internal/kv-order", "api.internal", "application/json", `{"a":1,"b":2}`, `{"ok":true}`, test1Start.Add(15*time.Second), models.LifetimePerTest),
		makeMock("nonce-1", "GET", "http://api.internal/v1/auth/check?nonce=rec-short-xyz", "api.internal", "", "", `{"ok":true}`, test1Start.Add(16*time.Second), models.LifetimePerTest),
		makeMock("order-1", "POST", "http://api.internal/v1/orders", "api.internal", "application/json", `{"sku":"sku-1","qty":1}`, `{"order_id":101}`, test1Start.Add(17*time.Second), models.LifetimePerTest),
	}
	for _, m := range extraPerTest {
		if err := perTestDisk.Add(m); err != nil {
			t.Fatal(err)
		}
	}
	if err := sessionDisk.Flush(); err != nil {
		t.Fatal(err)
	}
	sessionDisk.Finalize()
	if err := perTestDisk.Flush(); err != nil {
		t.Fatal(err)
	}
	perTestDisk.Finalize()

	mountTwoStore := func(mm *proxy.MockManager, poolRound string) {
		pw, err := proxy.NewExactPoolWindow(sessionDisk, 16<<20, sessionNames, false, test1Start, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		uw, err := proxy.NewUnfilteredWindow(sessionDisk, 16<<20, map[string]bool{"boot-0": true}, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		mm.SetUnfilteredWindow(uw)
		mm.SetExactPoolWindow(pw)
		if setter, ok := any(mm).(diskStoresSetter); ok {
			setter.SetRecordedDiskStores([]*proxy.DiskMocks{perTestDisk, sessionDisk})
		}
		mm.SetRecordedOfKind(func(kind models.Kind, fn func(name string, load func() (*models.Mock, error)) bool) error {
			stop := false
			if err := perTestDisk.RangeKind(kind, func(name string, load func() (*models.Mock, error)) bool {
				if !fn(name, load) {
					stop = true
					return false
				}
				return true
			}); err != nil {
				return err
			}
			if stop {
				return nil
			}
			return sessionDisk.RangeKind(kind, fn)
		})
		mm.SetRecordingSource(func(kind models.Kind, keys []string, fn func(name string, load func() (*models.Mock, error)) bool) error {
			stop := false
			if err := perTestDisk.RangeKeys(kind, keys, func(name string, load func() (*models.Mock, error)) bool {
				if !fn(name, load) {
					stop = true
					return false
				}
				return true
			}); err != nil {
				return err
			}
			if stop {
				return nil
			}
			return sessionDisk.RangeKeys(kind, keys, fn)
		})
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: test1Start, End: test1End}})
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, test1End.Add(time.Hour))
		mm.ServeExactPool(poolRound, sessionNames)
	}

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mountTwoStore(mm, "start-set1")
	h := httpparser.New(zap.NewNop())

	call := func(label, method, host, rawURL, ct, body string) {
		t.Helper()
		clientConn, serverConn := net.Pipe()
		deadline := time.Now().Add(5 * time.Second)
		_ = clientConn.SetDeadline(deadline)
		_ = serverConn.SetDeadline(deadline)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		ctx = context.WithValue(ctx, models.ClientConnectionIDKey, "p-c")
		ctx = context.WithValue(ctx, models.DestConnectionIDKey, "p-d")
		var reported error
		ctx = models.WithMockMismatchReporter(ctx, func(err error) { reported = err })
		done := make(chan error, 1)
		go func() {
			done <- h.MockOutgoing(ctx, serverConn, &models.ConditionalDstCfg{Addr: host + ":80"}, mm, models.OutgoingOptions{})
			_ = serverConn.Close()
		}()
		tr := &http.Transport{
			DisableCompression: true,
			DisableKeepAlives:  true,
			DialContext:        func(context.Context, string, string) (net.Conn, error) { return clientConn, nil },
		}
		var br io.Reader
		if body != "" {
			br = strings.NewReader(body)
		}
		req, _ := http.NewRequestWithContext(ctx, method, rawURL, br)
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		req.Header.Set("User-Agent", "")
		resp, _ := (&http.Client{Transport: tr, Timeout: 5 * time.Second}).Do(req)
		st := 0
		var respBody string
		if resp != nil {
			st = resp.StatusCode
			b, _ := io.ReadAll(resp.Body)
			respBody = string(b)
			_ = resp.Body.Close()
		}
		_ = clientConn.Close()
		<-done
		var withReport interface {
			MismatchReport() *models.MockMismatchReport
		}
		repSig := "none"
		if reported != nil && errors.As(reported, &withReport) {
			if r := withReport.MismatchReport(); r != nil {
				repSig = fmt.Sprintf("proto=%s|phase=%s|closest=%s|cands=%d|reason=%s|diff=%s|next=%s",
					r.Protocol, r.MatchPhase, r.ClosestMock, r.CandidateCount, r.Reason, r.Diff, r.NextSteps)
			}
		}
		t.Logf("PARITY_ROW %s status=%d body=%q rep=%q", label, st, respBody, repSig)
	}

	// Phase 1: Start-up (before first test)
	call("start_known_boot", "GET", "api.internal", "http://api.internal/v1/boot/known", "", "")
	call("start_plain_miss_1", "GET", "api.internal", "http://api.internal/v1/items/999001", "", "")
	call("start_plain_miss_1_repeat", "GET", "api.internal", "http://api.internal/v1/items/999001", "", "")
	call("start_shape_miss", "GET", "api.internal", "http://api.internal/v1/never-recorded/alpha", "", "")
	call("start_uuid_on_plain", "GET", "api.internal", "http://api.internal/v1/items/550e8400-e29b-41d4-a716-446655440999", "", "")
	call("start_post_never", "POST", "api.internal", "http://api.internal/v1/never-post-route-0", "application/json", `{"k":"v"}`)

	// Phase 2: Inside test-1
	mm.ServeExactTest("test-1", nil)
	call("in_test1_plain_miss", "GET", "api.internal", "http://api.internal/v1/items/999002", "", "")
	call("in_test1_plain_miss_repeat", "GET", "api.internal", "http://api.internal/v1/items/999002", "", "")
	call("in_test1_shape_miss", "GET", "api.internal", "http://api.internal/v1/never-in-test/beta", "", "")

	// Phase 3: Gap after test-1 (all B1, B2, Fix-Along #5 rows)
	mm.ServeExactPool("gap-after-test1", sessionNames)
	call("gap_two_store_billing_host_guard", "POST", "billing.internal", "http://billing.internal/events", "application/json", `{"event_id":"550e8400-e29b-41d4-a716-446655449999"}`)
	mpLive := "--boundary-live-999\r\nContent-Disposition: form-data; name=\"files\"; filename=\"index.html\"\r\nContent-Type: text/html\r\n\r\n<h1>hi</h1>\r\n--boundary-live-999--\r\n"
	call("gap_multipart_new_boundary", "POST", "gotenberg.internal", "http://gotenberg.internal/forms/chromium/convert/html", "multipart/form-data; boundary=boundary-live-999", mpLive)
	call("gap_form_receipt_changed", "POST", "api.internal", "http://api.internal/track-receipt", "application/x-www-form-urlencoded", "status=ok&attempt=2")
	call("gap_form_data_reordered", "POST", "api.internal", "http://api.internal/track", "application/x-www-form-urlencoded", "attempt=1&status=ok")
	call("gap_form_data_changed", "POST", "api.internal", "http://api.internal/track", "application/x-www-form-urlencoded", "status=ok&attempt=2")
	call("gap_xml_whitespace", "POST", "api.internal", "http://api.internal/soap", "application/xml", "<req>\n  <ok>1</ok>\n</req>")
	call("gap_json_reordered_keys", "POST", "api.internal", "http://api.internal/kv-order", "application/json", `{"b":2,"a":1}`)
	call("gap_json_receipt_changed_scalar", "POST", "api.internal", "http://api.internal/kv-order", "application/json", `{"a":1,"b":3}`)
	call("gap_json_diff_keyset", "POST", "api.internal", "http://api.internal/kv-order", "application/json", `{"a":1,"c":2}`)
	call("gap_nonce_query_changed", "GET", "api.internal", "http://api.internal/v1/auth/check?nonce=live-short-abc", "", "")
	call("gap_order_diff_body_miss", "POST", "api.internal", "http://api.internal/v1/orders", "application/json", `{"sku":"never-sku","qty":99}`)
	call("gap_order_diff_body_miss_repeat", "POST", "api.internal", "http://api.internal/v1/orders", "application/json", `{"sku":"never-sku","qty":99}`)

	// Phase 4: Set 2 restage (same mock names)
	mountTwoStore(mm, "start-set2")
	call("set2_known_boot", "GET", "api.internal", "http://api.internal/v1/boot/known", "", "")
	call("set2_plain_miss", "GET", "api.internal", "http://api.internal/v1/items/999001", "", "")
}

func TestHTTPNeverRecorded_ParityLoadCost30k(t *testing.T) {
	if os.Getenv("RUN_HTTP_30K_PROFILE") == "" {
		t.Skip("set RUN_HTTP_30K_PROFILE=1 to measure 30k DiskMocks load cost")
	}
	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	runtime.GC()
	var mBefore, mAfter runtime.MemStats
	runtime.ReadMemStats(&mBefore)
	t0 := time.Now()
	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(32 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	for i := 0; i < 30000; i++ {
		method := http.MethodGet
		rawURL := fmt.Sprintf("http://api.internal/v1/items/%d", i+1)
		body := ""
		if i%5 == 0 {
			method = http.MethodPost
			rawURL = "http://api.internal/v1/orders"
			body = fmt.Sprintf(`{"sku":"sku-%d","qty":%d}`, i, i%7+1)
		}
		m := makeHTTPWindowMock(fmt.Sprintf("rec-%d", i), method, rawURL, fmt.Sprintf(`{"id":%d}`, i), base.Add(time.Duration(i)*time.Millisecond))
		m.Spec.HTTPReq.Header = map[string]string{"Host": "api.internal"}
		m.Spec.HTTPReq.Body = body
		m.Spec.HTTPResp.Header = map[string]string{"Content-Length": "16"}
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		if err := disk.Add(m); err != nil {
			t.Fatal(err)
		}
	}
	if err := disk.Flush(); err != nil {
		t.Fatal(err)
	}
	disk.Finalize()
	dur := time.Since(t0)
	runtime.GC()
	runtime.ReadMemStats(&mAfter)
	var heapDeltaMB float64
	if mAfter.HeapAlloc > mBefore.HeapAlloc {
		heapDeltaMB = float64(mAfter.HeapAlloc-mBefore.HeapAlloc) / (1024 * 1024)
	}
	t.Logf("PARITY_LOAD_COST_30K dur=%v heapDelta=%.2fMiB diskLen=%d", dur, heapDeltaMB, disk.Len())
}
