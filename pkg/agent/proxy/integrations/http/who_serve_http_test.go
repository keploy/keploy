package http_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func sendHTTPWhoServeWire(t *testing.T, mm *proxy.MockManager, rawReq string) (int, string, error) {
	t.Helper()
	h := httpparser.New(zap.NewNop())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, s := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = s.Close() }()
		_ = h.MockOutgoing(ctx, s, &models.ConditionalDstCfg{Port: 8080}, mm, models.OutgoingOptions{})
	}()
	if _, err := c.Write([]byte(rawReq)); err != nil {
		_ = c.Close()
		<-done
		return 0, "", err
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	_ = c.Close()
	<-done
	if err != nil {
		return 0, "", err
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode, string(b), nil
}

func makeHTTPVMailMock(name, method, fullURL, reqBody, respBody, standin, piiField string, idx int, ts time.Time) *models.Mock {
	hdr := map[string]string{
		"Host":       "mail.internal:8080",
		"Connection": "close",
	}
	if reqBody != "" {
		hdr["Content-Type"] = "application/json"
		hdr["Content-Length"] = fmt.Sprintf("%d", len(reqBody))
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Noise:   []string{"^" + regexp.QuoteMeta(standin) + "$"},
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                         "HTTP_CLIENT",
				mocknoise.PIIMetadataKey:       fmt.Sprintf("v1:mac%020d", idx),
				mocknoise.PIIFieldsMetadataKey: "email: " + piiField,
				mocknoise.PIINoiseMetadataKey:  "1",
			},
			HTTPReq: &models.HTTPReq{
				Method:     models.Method(method),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        fullURL,
				Header:     hdr,
				Body:       reqBody,
				Timestamp:  ts,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				ProtoMajor: 1,
				ProtoMinor: 1,
				Header: map[string]string{
					"Content-Type":   "application/json",
					"Content-Length": fmt.Sprintf("%d", len(respBody)),
				},
				Body:      respBody,
				Timestamp: ts.Add(time.Millisecond),
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:        models.LifetimeSession,
			LifetimeDerived: true,
		},
	}
}

// TestHTTP_WhoServe_MaskedEmail_1And200Concurrent_ZeroCohortLoad verifies that
// HTTP/1.1 wired to shared WhoServe resolves PII-masked email WHO fields
// across 1 caller and 200 concurrent callers (100 recorded + 100 strangers):
//   - 100/100 recorded customers served with exact customer answer via
//     remask-proven CompareOne (0 cohort loads, 1 candidate load/call);
//   - 100/100 strangers refused in Half 1 with 0 candidate loads and 0 cohort loads;
//   - Wrong PII key fails open (0 false refusals);
//   - Query-param masked emails resolve identically.
func TestHTTP_WhoServe_MaskedEmail_1And200Concurrent_ZeroCohortLoad(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)

	var activeKey atomic.Int32
	activeKey.Store(1)
	installRemasker := func() {
		mocknoise.RegisterMaskedValueRemasker(func(m *models.Mock, _, kind, liveVal string) (string, bool) {
			if m == nil || m.Spec.HTTPResp == nil || kind != "email" {
				return "", false
			}
			if !strings.HasPrefix(m.Spec.Metadata[mocknoise.PIIMetadataKey], "v1:") {
				return "", false
			}
			if activeKey.Load() != 1 {
				return "", false
			}
			if strings.HasPrefix(liveVal, "real-") && strings.HasSuffix(liveVal, "@shop.test") {
				id := strings.TrimSuffix(strings.TrimPrefix(liveVal, "real-"), "@shop.test")
				return "fake-" + id + "@example.invalid", true
			}
			return "", false
		})
	}
	installRemasker()
	t.Cleanup(func() { mocknoise.RegisterMaskedValueRemasker(nil) })

	const nRecs = 100
	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(16 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	names := make([]string, 0, nRecs*2)
	for i := 0; i < nRecs; i++ {
		standin := fmt.Sprintf("fake-%03d@example.invalid", i)
		reqBody := fmt.Sprintf(`{"email":%q,"action":"verify"}`, standin)
		respBody := fmt.Sprintf(`{"customer":"%03d","ok":true}`, i)
		nm := fmt.Sprintf("mail-post-%03d", i)
		if err := disk.Add(makeHTTPVMailMock(nm, "POST", "http://mail.internal:8080/v1/verify", reqBody, respBody, standin, "body.email", i, base.Add(time.Duration(i+1)*time.Millisecond))); err != nil {
			t.Fatal(err)
		}
		names = append(names, nm)

		qNm := fmt.Sprintf("mail-get-%03d", i)
		qURL := fmt.Sprintf("http://mail.internal:8080/v1/lookup?email=%s", standin)
		if err := disk.Add(makeHTTPVMailMock(qNm, "GET", qURL, "", respBody, standin, "query.email", i+1000, base.Add(time.Duration(i+1001)*time.Millisecond))); err != nil {
			t.Fatal(err)
		}
		names = append(names, qNm)
	}
	if err := disk.Flush(); err != nil {
		t.Fatal(err)
	}
	disk.Finalize()

	pw, err := proxy.NewExactPoolWindow(disk, 16<<20, names, true, base.Add(time.Minute), zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SeedStartupCutoff(base.Add(time.Minute))
	mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "t1", Start: base.Add(time.Minute), End: base.Add(2 * time.Hour)}})
	mm.SetExactPoolWindow(pw)
	mm.SetAppStartRecordingSource(disk.RangeKeys)
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		return disk.RangeAll(visit)
	})
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(2*time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, names)

	makePostWire := func(email string) string {
		body := fmt.Sprintf(`{"email":%q,"action":"verify"}`, email)
		return fmt.Sprintf("POST /v1/verify HTTP/1.1\r\nHost: mail.internal:8080\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
	}

	// 1. Single caller warm-up builds ShapeRefusalIndex once (uses real-000).
	code0, body0, err0 := sendHTTPWhoServeWire(t, mm, makePostWire("real-000@shop.test"))
	if err0 != nil || code0 != 200 || !strings.Contains(body0, `"customer":"000"`) {
		t.Fatalf("single caller recorded 000: code=%d body=%q err=%v", code0, body0, err0)
	}

	// 2. 199 concurrent callers after index build: 99 fresh recorded (001..099) + 100 strangers.
	//    Zero cohort loads: total disk loads must stay O(1) per recorded call and 0 per stranger.
	loadsBefore200 := disk.DiskLoads()
	var (
		servedOK  atomic.Int64
		refusedOK atomic.Int64
		wg        sync.WaitGroup
		startCh   = make(chan struct{})
	)
	started := time.Now()
	for i := 1; i < 200; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startCh
			if i < nRecs {
				email := fmt.Sprintf("real-%03d@shop.test", i)
				code, body, callErr := sendHTTPWhoServeWire(t, mm, makePostWire(email))
				want := fmt.Sprintf(`"customer":"%03d"`, i)
				if callErr == nil && code == 200 && strings.Contains(body, want) {
					servedOK.Add(1)
				} else {
					t.Errorf("recorded %d got code=%d body=%q err=%v, want %s", i, code, body, callErr, want)
				}
			} else {
				email := fmt.Sprintf("real-stranger-%03d@shop.test", i)
				code, body, callErr := sendHTTPWhoServeWire(t, mm, makePostWire(email))
				if callErr != nil || code != 200 {
					refusedOK.Add(1)
				} else {
					t.Errorf("stranger %d must be refused, got 200 body=%q", i, body)
				}
			}
		}()
	}
	close(startCh)
	wg.Wait()
	elapsed := time.Since(started)
	loads200 := disk.DiskLoads() - loadsBefore200
	t.Logf("HTTP masked-email 199 concurrent (99 recorded + 100 strangers): served=%d refused=%d in %v, diskLoads=%d",
		servedOK.Load(), refusedOK.Load(), elapsed, loads200)
	if servedOK.Load() != nRecs-1 || refusedOK.Load() != 100 {
		t.Fatalf("want served=%d refused=100, got served=%d refused=%d", nRecs-1, servedOK.Load(), refusedOK.Load())
	}
	// Each recorded call loads its 1 candidate (at most ~2 loads including hydration/claim),
	// strangers load 0; a cohort fallback would load 100x per call (= 20,000 loads).
	if loads200 > int64(nRecs*3) {
		t.Fatalf("masked-email 200c hit slow cohort fallback: diskLoads=%d, want <= %d", loads200, nRecs*3)
	}

	// 3. Query-param masked email (GET /v1/lookup?email=...) recorded + stranger.
	qRawOK := "GET /v1/lookup?email=real-042@shop.test HTTP/1.1\r\nHost: mail.internal:8080\r\nConnection: close\r\n\r\n"
	qCode, qBody, qErr := sendHTTPWhoServeWire(t, mm, qRawOK)
	if qErr != nil || qCode != 200 || !strings.Contains(qBody, `"customer":"042"`) {
		t.Fatalf("query masked-email recorded 042: code=%d body=%q err=%v", qCode, qBody, qErr)
	}
	qLoadsBefore := disk.DiskLoads()
	qRawStranger := "GET /v1/lookup?email=real-stranger-999@shop.test HTTP/1.1\r\nHost: mail.internal:8080\r\nConnection: close\r\n\r\n"
	qsCode, qsBody, qsErr := sendHTTPWhoServeWire(t, mm, qRawStranger)
	qLoads := disk.DiskLoads() - qLoadsBefore
	if qsErr == nil && qsCode == 200 {
		t.Fatalf("query masked-email stranger must be refused, got 200 body=%q", qsBody)
	}
	if qLoads != 0 {
		t.Fatalf("query masked-email stranger loaded %d mocks, want 0", qLoads)
	}

	// 4. Wrong PII key must fail open (WhoServeFallthrough, not 0-load Half 1 hard refusal).
	activeKey.Store(2)
	installRemasker()
	wrongBefore := disk.DiskLoads()
	_, _, _ = sendHTTPWhoServeWire(t, mm, makePostWire("real-007@shop.test"))
	if disk.DiskLoads()-wrongBefore == 0 {
		t.Fatalf("wrong PII key must fail open to HTTP fallback (not 0-load Half 1 refusal)")
	}
}

func TestHTTP_WhoServe_WrongKeySoleMockServes_And_FuturePauseRefused(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)

	t.Run("wrong_key_sole_mock_fails_open_and_serves", func(t *testing.T) {
		mocknoise.RegisterMaskedValueRemasker(func(*models.Mock, string, string, string) (string, bool) {
			return "", false
		})
		t.Cleanup(func() { mocknoise.RegisterMaskedValueRemasker(nil) })

		standin := "fake-only@example.invalid"
		mk := makeHTTPVMailMock("sole-1", "POST", "http://mail.internal:8080/v1/sole", `{"email":"fake-only@example.invalid"}`, `{"ok":"sole"}`, standin, "body.email", 1, base.Add(time.Second))
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetUnFilteredMocks([]*models.Mock{mk})
		mm.SetMocksWithWindow(nil, []*models.Mock{mk}, time.Time{}, time.Time{})
		mm.ServeExactPool("", []string{"sole-1"})

		body := `{"email":"real-only@shop.test"}`
		raw := fmt.Sprintf("POST /v1/sole HTTP/1.1\r\nHost: mail.internal:8080\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
		code, respBody, err := sendHTTPWhoServeWire(t, mm, raw)
		if err != nil || code != 200 || !strings.Contains(respBody, `"ok":"sole"`) {
			t.Fatalf("wrong key sole mock must fail open and serve: code=%d body=%q err=%v", code, respBody, err)
		}
	})

	t.Run("future_pause_masked_email_refused_in_one_load", func(t *testing.T) {
		mocknoise.RegisterMaskedValueRemasker(func(m *models.Mock, _, kind, liveVal string) (string, bool) {
			if m == nil || m.Spec.HTTPResp == nil || kind != "email" {
				return "", false
			}
			if liveVal == "real-later@shop.test" {
				return "fake-later@example.invalid", true
			}
			return "", false
		})
		t.Cleanup(func() { mocknoise.RegisterMaskedValueRemasker(nil) })

		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		// Recorded AFTER test window t1 (pause 1), while live call is at app start (pause 0).
		t1Start := base.Add(time.Minute)
		t1End := base.Add(2 * time.Minute)
		mkLater := makeHTTPVMailMock("later-1", "POST", "http://mail.internal:8080/v1/later", `{"email":"fake-later@example.invalid"}`, `{"ok":"later"}`, "fake-later@example.invalid", "body.email", 9, t1End.Add(10*time.Second))
		if err := disk.Add(mkLater); err != nil {
			t.Fatal(err)
		}
		if err := disk.Flush(); err != nil {
			t.Fatal(err)
		}
		disk.Finalize()

		pw, err := proxy.NewExactPoolWindow(disk, 16<<20, []string{"later-1"}, false, time.Time{}, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SeedStartupCutoff(t1Start)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "t1", Start: t1Start, End: t1End}})
		mm.SetExactPoolWindow(pw)
		mm.SetAppStartRecordingSource(disk.RangeKeys)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			return disk.RangeAll(visit)
		})
		mm.SetMocksWithWindow(nil, nil, time.Time{}, time.Time{})
		mm.ServeExactPool("", []string{"later-1"})

		body := `{"email":"real-later@shop.test"}`
		raw := fmt.Sprintf("POST /v1/later HTTP/1.1\r\nHost: mail.internal:8080\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
		code, respBody, err := sendHTTPWhoServeWire(t, mm, raw)
		if err == nil && code == 200 {
			t.Fatalf("future-pause masked-email must be refused (WhoCompareOutOfWindow), got 200 body=%q", respBody)
		}
	})
}

// TestHTTP_CustUUIDExtraWriteRefused verifies that when three customers with
// prefixed UUIDs are recorded and an open test sends customer A once more than
// recorded (non-clock, non-lock write with a data-bearing receipt), the extra
// write is refused rather than re-serving customer A's or another customer's
// receipt.
func TestHTTP_CustUUIDExtraWriteRefused(t *testing.T) {
	base := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	t1Start := base.Add(10 * time.Second)
	t1End := base.Add(20 * time.Second)

	mkWrite := func(name, custID, receipt string, id int, ts time.Time, perTest bool) *models.Mock {
		lt := models.LifetimePerTest
		if !perTest {
			lt = models.LifetimePerTest
		}
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(5 * time.Millisecond),
				HTTPReq: &models.HTTPReq{
					Method:     models.Method("POST"),
					ProtoMajor: 1,
					ProtoMinor: 1,
					URL:        "http://orders.internal:8080/v1/charges",
					Header: map[string]string{
						"Host":         "orders.internal:8080",
						"Content-Type": "application/json",
					},
					Body: fmt.Sprintf(`{"customer_id":%q,"amount":42}`, custID),
				},
				HTTPResp: &models.HTTPResp{
					StatusCode: 200,
					ProtoMajor: 1,
					ProtoMinor: 1,
					Header:     map[string]string{"Content-Type": "application/json"},
					Body:       fmt.Sprintf(`{"receipt":%q,"customer_id":%q}`, receipt, custID),
				},
			},
			TestModeInfo: models.TestModeInfo{
				ID:         id,
				Lifetime:   lt,
				IsFiltered: perTest,
			},
		}
	}

	custA := "cust-11111111-1111-4111-8111-111111111111"
	custB := "cust-22222222-2222-4222-8222-222222222222"
	custC := "cust-33333333-3333-4333-8333-333333333333"

	mA := mkWrite("charge-a-1", custA, "rcpt-a-1", 1, t1Start.Add(time.Second), true)
	mB := mkWrite("charge-b-1", custB, "rcpt-b-1", 2, t1End.Add(5*time.Second), false)
	mC := mkWrite("charge-c-1", custC, "rcpt-c-1", 3, t1End.Add(15*time.Second), false)

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-a", Start: t1Start, End: t1End},
		{TestCase: "test-b", Start: t1End.Add(2 * time.Second), End: t1End.Add(10 * time.Second)},
		{TestCase: "test-c", Start: t1End.Add(12 * time.Second), End: t1End.Add(20 * time.Second)},
	})
	allRecorded := []*models.Mock{mA, mB, mC}
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, m := range allRecorded {
			mmCopy := m
			if !visit(mmCopy.Name, func() (*models.Mock, error) { return mmCopy, nil }) {
				break
			}
		}
		return nil
	})
	mm.SetMocksWithWindow([]*models.Mock{mA}, []*models.Mock{mB, mC}, t1Start, t1End)
	mm.ServeExactPool("test-a", []string{"charge-a-1"})

	bodyA := fmt.Sprintf(`{"customer_id":%q,"amount":42}`, custA)
	rawA := fmt.Sprintf("POST /v1/charges HTTP/1.1\r\nHost: orders.internal:8080\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(bodyA), bodyA)

	// First write for customer A matches its recorded mock.
	code1, resp1, err1 := sendHTTPWhoServeWire(t, mm, rawA)
	if err1 != nil || code1 != 200 || !strings.Contains(resp1, `"receipt":"rcpt-a-1"`) {
		t.Fatalf("first write for customer A must serve rcpt-a-1: code=%d body=%q err=%v", code1, resp1, err1)
	}

	// Second (extra) write for customer A beyond recorded count must be refused.
	code2, resp2, err2 := sendHTTPWhoServeWire(t, mm, rawA)
	if err2 == nil && code2 == 200 {
		t.Fatalf("extra write for customer A beyond recorded count must be refused, got 200 body=%q", resp2)
	}
}

// TestHTTP_WhoServe_AllDoorsRefuseStrangerIncludingNonExactAndLearnEnded verifies
// that decodeHTTP asks WhoServe BEFORE any answer goes out across open test,
// pause, non-exact mode, and post-learn-ended retry cycles.
func TestHTTP_WhoServe_AllDoorsRefuseStrangerIncludingNonExactAndLearnEnded(t *testing.T) {
	base := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	t1Start := base.Add(10 * time.Second)
	t1End := base.Add(20 * time.Second)

	mocknoise.RegisterMaskedValueRemasker(func(m *models.Mock, _, kind, liveVal string) (string, bool) {
		if m == nil || m.Spec.HTTPResp == nil || kind != "email" {
			return "", false
		}
		if liveVal == "alice@shop.test" {
			return "fake-alice@example.invalid", true
		}
		if liveVal == "stranger@shop.test" {
			return "fake-stranger@example.invalid", true
		}
		return "", false
	})
	t.Cleanup(func() { mocknoise.RegisterMaskedValueRemasker(nil) })

	for _, tc := range []struct {
		name       string
		exact      bool
		learnEnded bool
		openTest   bool
	}{
		{name: "open_test_exact", exact: true, openTest: true},
		{name: "open_test_learn_ended", exact: true, learnEnded: true, openTest: true},
		{name: "pause_between_tests", exact: true, openTest: false},
		{name: "non_exact_legacy_fallback_door", exact: false, openTest: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mk := makeHTTPVMailMock("alice-1", "POST", "http://mail.internal:8080/v1/doors", `{"email":"fake-alice@example.invalid"}`, `{"ok":"alice"}`, "fake-alice@example.invalid", "body.email", 1, t1Start.Add(time.Second))
			if tc.openTest {
				mk.TestModeInfo.Lifetime = models.LifetimePerTest
				mk.TestModeInfo.IsFiltered = true
			} else {
				mk.Spec.ReqTimestampMock = t1End.Add(5 * time.Second)
				mk.Spec.ResTimestampMock = t1End.Add(6 * time.Second)
				mk.TestModeInfo.Lifetime = models.LifetimePerTest
				mk.TestModeInfo.IsFiltered = false
			}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(tc.exact)
			mm.SeedStartupCutoff(t1Start)
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "test-1", Start: t1Start, End: t1End},
				{TestCase: "test-2", Start: t1End.Add(20 * time.Second), End: t1End.Add(30 * time.Second)},
			})
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				visit(mk.Name, func() (*models.Mock, error) { return mk, nil })
				return nil
			})
			if tc.openTest {
				if tc.exact {
					mm.SetMocksWithWindow([]*models.Mock{mk}, nil, t1Start, t1End)
					mm.ServeExactTest("test-1", []*models.Mock{mk})
				} else {
					mm.SetMocksWithWindow([]*models.Mock{mk}, []*models.Mock{mk}, t1Start, t1End)
				}
			} else {
				mm.SetMocksWithWindow(nil, []*models.Mock{mk}, time.Time{}, time.Time{})
				mm.ServeExactTest("test-1", nil)
				mm.ReleaseExactTest("test-1", t1End)
				mm.ServeExactPool("", []string{"alice-1"})
			}
			if tc.learnEnded {
				mm.SetLearnEnded(true)
			}

			// Stranger must be refused before any fallback can serve alice-1.
			strangerBody := `{"email":"stranger@shop.test"}`
			strangerRaw := fmt.Sprintf("POST /v1/doors HTTP/1.1\r\nHost: mail.internal:8080\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(strangerBody), strangerBody)
			codeS, bodyS, errS := sendHTTPWhoServeWire(t, mm, strangerRaw)
			if errS == nil && codeS == 200 {
				t.Fatalf("%s: stranger must be refused at every door, got 200 body=%q", tc.name, bodyS)
			}

			// Alice must still serve her own recording cleanly.
			aliceBody := `{"email":"alice@shop.test"}`
			aliceRaw := fmt.Sprintf("POST /v1/doors HTTP/1.1\r\nHost: mail.internal:8080\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(aliceBody), aliceBody)
			codeA, bodyA, errA := sendHTTPWhoServeWire(t, mm, aliceRaw)
			if errA != nil || codeA != 200 || !strings.Contains(bodyA, `"ok":"alice"`) {
				t.Fatalf("%s: alice must serve her own recording, got code=%d body=%q err=%v", tc.name, codeA, bodyA, errA)
			}
		})
	}
}

func TestHTTP_WhoServe_MaskedEmailWithFreshRequestID_ServesOwnAndRefusesStranger(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	mocknoise.RegisterMaskedValueRemasker(func(_ *models.Mock, _, kind, liveVal string) (string, bool) {
		if kind == "email" && strings.HasSuffix(liveVal, "@shop.test") {
			return strings.TrimSuffix(liveVal, "@shop.test") + ".masked@mask.test", true
		}
		return "", false
	})
	defer mocknoise.RegisterMaskedValueRemasker(nil)

	baseTS := time.Date(2026, 12, 31, 3, 0, 0, 0, time.UTC)
	t1Start := baseTS.Add(-time.Second)
	t1End := baseTS.Add(5 * time.Second)
	p1TS := t1End.Add(2 * time.Second)

	mk := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    "alice-uuid-1",
		Noise:   []string{"^" + regexp.QuoteMeta("alice.masked@mask.test") + "$"},
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":            "Http",
				"keployPII":       "v1:11223344556677889900aabb",
				"keployPIIFields": "email: request.body.email",
				"keployPIINoise":  "1",
			},
			HTTPReq: &models.HTTPReq{
				Method:     models.Method("POST"),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://mail.internal:8080/v1/find",
				Header: map[string]string{
					"Host":         "mail.internal:8080",
					"Content-Type": "application/json",
				},
				Body: `{"request_id":"2ae1be88-6877-4859-adce-80638869e758","email":"alice.masked@mask.test","status":"open"}`,
			},
			HTTPResp: &models.HTTPResp{
				StatusCode: 200,
				ProtoMajor: 1,
				ProtoMinor: 1,
				Header:     map[string]string{"Content-Type": "application/json"},
				Body:       `{"owner":"alice-uuid"}`,
			},
			ReqTimestampMock: p1TS,
			ResTimestampMock: p1TS.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
	}

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		visit(mk.Name, func() (*models.Mock, error) { return mk, nil })
		return nil
	})
	mm.SeedStartupCutoff(t1Start)
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: t1Start, End: t1End},
		{TestCase: "test-2", Start: t1End.Add(20 * time.Second), End: t1End.Add(30 * time.Second)},
	})
	mm.SetMocksWithWindow(nil, []*models.Mock{mk}, time.Time{}, time.Time{})
	mm.ServeExactTest("test-1", nil)
	mm.ReleaseExactTest("test-1", t1End)
	mm.ServeExactPool("", []string{mk.Name})

	// Stranger with fresh UUID must be refused.
	strangerBody := `{"request_id":"9a8b7c6d-1234-4abc-9def-001122334455","email":"stranger@shop.test","status":"open"}`
	strangerRaw := fmt.Sprintf("POST /v1/find HTTP/1.1\r\nHost: mail.internal:8080\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(strangerBody), strangerBody)
	if codeS, bodyS, errS := sendHTTPWhoServeWire(t, mm, strangerRaw); errS == nil && codeS == 200 {
		t.Fatalf("stranger with fresh UUID must be refused, got 200 body=%q", bodyS)
	}

	// Alice with fresh UUID must serve her own recording via CompareOne.
	aliceBody := `{"request_id":"a1b2c3d4-5678-4def-8abc-112233445566","email":"alice@shop.test","status":"open"}`
	aliceRaw := fmt.Sprintf("POST /v1/find HTTP/1.1\r\nHost: mail.internal:8080\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(aliceBody), aliceBody)
	if codeA, bodyA, errA := sendHTTPWhoServeWire(t, mm, aliceRaw); errA != nil || codeA != 200 || !strings.Contains(bodyA, `"owner":"alice-uuid"`) {
		t.Fatalf("alice with fresh UUID must serve own recording, got code=%d body=%q err=%v", codeA, bodyA, errA)
	}
}
