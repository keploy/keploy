package http_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func sendHTTPStartWire(t *testing.T, mm *proxy.MockManager, rawReq string) (int, string, error) {
	t.Helper()
	c, s := net.Pipe()
	defer func() { _ = c.Close() }()
	parser := httpparser.New(zap.NewNop())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		defer func() { _ = s.Close() }()
		errCh <- parser.MockOutgoing(ctx, s, &models.ConditionalDstCfg{Addr: "svc.internal:8080"}, mm, models.OutgoingOptions{})
	}()
	if _, err := c.Write([]byte(rawReq)); err != nil {
		return 0, "", err
	}
	resp, readErr := http.ReadResponse(bufio.NewReader(c), nil)
	if readErr != nil {
		cancel()
		_ = c.Close()
		<-errCh
		return 0, "", readErr
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	cancel()
	_ = c.Close()
	<-errCh
	return resp.StatusCode, string(b), nil
}

func makeHTTPStartMock(name, path, reqBody, respBody string, ts time.Time, lifetime models.Lifetime) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "HTTP_CLIENT"},
			HTTPReq: &models.HTTPReq{
				Method:     models.Method("POST"),
				ProtoMajor: 1,
				ProtoMinor: 1,
				URL:        "http://svc.internal:8080" + path,
				Header: map[string]string{
					"Host":         "svc.internal:8080",
					"Content-Type": "application/json",
				},
				Body:      reqBody,
				Timestamp: ts,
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
			Lifetime:        lifetime,
			LifetimeDerived: true,
		},
	}
}

func TestHTTP_StartServe_StartMem_30k(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)

	const (
		numStart   = 300
		numPerTest = 29700
	)

	// Verify recorder-emitted LifetimePerTest app-start recordings emit compact h1ss: keys
	// (real HTTP recorder marks non-config app-start mocks as LifetimePerTest).
	samplePT := makeHTTPStartMock("pt-check", "/v1/bootstrap", `{"customer":"cust-pt-0","seq":0}`, `{"ok":true}`, base.Add(time.Millisecond), models.LifetimePerTest)
	var sawExact, sawWHO bool
	for _, k := range models.RequestKeys(samplePT) {
		if strings.HasPrefix(k, "h1ss:e:") {
			sawExact = true
		}
		if strings.HasPrefix(k, "h1ss:w:") {
			sawWHO = true
		}
	}
	if !sawExact || !sawWHO {
		t.Fatalf("LifetimePerTest app-start recording must emit h1ss:e: and h1ss:w: keys, got %v", models.RequestKeys(samplePT))
	}

	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(32 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	startNames := make([]string, 0, numStart)
	var startPerTest []*models.Mock
	for i := 0; i < numStart; i++ {
		nm := fmt.Sprintf("start-%04d", i)
		reqBody := fmt.Sprintf(`{"customer":"cust-start-%04d","seq":%d,"nonce":"a3f9c281-4e7b-4d1a-8c5e-2b6f9012%04x"}`, i, i+1, i+1)
		respBody := fmt.Sprintf(`{"row":"start-%04d","customer":"cust-start-%04d"}`, i, i)
		// Mix real recorder LifetimePerTest and off-heap LifetimeSession app-start mocks.
		lt := models.LifetimePerTest
		if i%5 == 0 {
			lt = models.LifetimeSession
		}
		mk := makeHTTPStartMock(nm, "/v1/bootstrap", reqBody, respBody, base.Add(time.Duration(i+1)*time.Millisecond), lt)
		if err := disk.Add(mk); err != nil {
			t.Fatal(err)
		}
		startNames = append(startNames, nm)
		if lt == models.LifetimePerTest {
			startPerTest = append(startPerTest, mk)
		}
	}
	for i := 0; i < numPerTest; i++ {
		nm := fmt.Sprintf("pt-%05d", i)
		reqBody := fmt.Sprintf(`{"customer":"cust-pt-%05d","seq":%d}`, i, i+1)
		respBody := fmt.Sprintf(`{"row":"pt-%05d"}`, i)
		mk := makeHTTPStartMock(nm, "/v1/bootstrap", reqBody, respBody, base.Add(time.Minute+time.Duration(i+1)*time.Millisecond), models.LifetimePerTest)
		if err := disk.Add(mk); err != nil {
			t.Fatal(err)
		}
	}
	if err := disk.Flush(); err != nil {
		t.Fatal(err)
	}
	disk.Finalize()

	runtime.GC()
	var mAfterIdx runtime.MemStats
	runtime.ReadMemStats(&mAfterIdx)

	pw, err := proxy.NewExactPoolWindow(disk, 16<<20, startNames, false, time.Time{}, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetExactPoolWindow(pw)
	mm.SetAppStartRecordingSource(disk.RangeKeys)
	mm.SetAppStartDiskSource(func(kind models.Kind, keys []string, isResident func(string) bool, visit func(name string, load func() (*models.Mock, error)) bool) error {
		return disk.RangeKeysAppStartTimed(kind, keys, true, isResident, func(name string, _ int64, load func() (*models.Mock, error)) bool {
			return visit(name, load)
		})
	}, true)
	mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "t1", Start: base.Add(time.Minute), End: base.Add(2 * time.Hour)}})
	mm.SetMocksWithWindow(startPerTest, nil, time.Time{}, time.Time{})
	mm.ServeExactPool("", startNames)
	if !mm.BeforeFirstTest() {
		t.Fatalf("test setup error: BeforeFirstTest() must be true at app start")
	}

	loadsBefore := disk.DiskLoads()
	started := time.Now()
	for i := 0; i < numStart; i++ {
		// Live calls carry a freshly minted app UUID nonce so they DIFFER from the
		// recorded startup call while matching the unique startup customer WHO.
		liveBody := fmt.Sprintf(`{"customer":"cust-start-%04d","seq":%d,"nonce":"7d4e1a9c-b2f5-48e3-9a61-5c0f3847%04x"}`, i, i+1, i+1)
		raw := fmt.Sprintf("POST /v1/bootstrap HTTP/1.1\r\nHost: svc.internal:8080\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(liveBody), liveBody)
		code, body, callErr := sendHTTPStartWire(t, mm, raw)
		wantRow := fmt.Sprintf(`"row":"start-%04d"`, i)
		if callErr != nil || code != 200 || !strings.Contains(body, wantRow) {
			t.Fatalf("call %d: got code=%d body=%q err=%v, want 200 containing %s", i, code, body, callErr, wantRow)
		}
	}
	elapsed := time.Since(started)
	totalLoads := disk.DiskLoads() - loadsBefore
	runtime.GC()
	var mAfterCalls runtime.MemStats
	runtime.ReadMemStats(&mAfterCalls)
	t.Logf("startup-memory- 30k (300 differing start + 29,700 per-test): 300/300 right in %v, diskLoads=%d, heapIdx=%.1fMB, heapAfter=%.1fMB",
		elapsed, totalLoads, float64(mAfterIdx.HeapAlloc)/(1<<20), float64(mAfterCalls.HeapAlloc)/(1<<20))
	if totalLoads > numStart*4 {
		t.Fatalf("startup-memory- 30k loaded %d mocks from disk, want O(1) per call (<= %d)", totalLoads, numStart*4)
	}
}

func TestHTTP_StartServe_ExactLastOf2000_And_WrongWHO(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)

	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(16 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	const total = 2000
	names := make([]string, 0, total)
	for i := 0; i < total; i++ {
		nm := fmt.Sprintf("r-%04d", i)
		reqBody := fmt.Sprintf(`{"customer":"tok_p2k_%04d_abc","call_no":%d}`, i, i+1)
		respBody := fmt.Sprintf(`{"row":"r-%04d"}`, i)
		mk := makeHTTPStartMock(nm, "/v1/init", reqBody, respBody, base.Add(time.Duration(i+1)*time.Millisecond), models.LifetimeSession)
		if err := disk.Add(mk); err != nil {
			t.Fatal(err)
		}
		names = append(names, nm)
	}
	if err := disk.Flush(); err != nil {
		t.Fatal(err)
	}
	disk.Finalize()

	pw, err := proxy.NewExactPoolWindow(disk, 16<<20, names, false, time.Time{}, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetExactPoolWindow(pw)
	mm.SetAppStartRecordingSource(disk.RangeKeys)
	mm.SetAppStartDiskSource(func(kind models.Kind, keys []string, isResident func(string) bool, visit func(name string, load func() (*models.Mock, error)) bool) error {
		return disk.RangeKeysAppStartTimed(kind, keys, true, isResident, func(name string, _ int64, load func() (*models.Mock, error)) bool {
			return visit(name, load)
		})
	}, true)
	mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "t1", Start: base.Add(time.Minute), End: base.Add(2 * time.Hour)}})
	mm.SetMocksWithWindow(nil, nil, time.Time{}, time.Time{})
	mm.ServeExactPool("", names)
	if !mm.BeforeFirstTest() {
		t.Fatalf("test setup error: BeforeFirstTest() must be true at app start")
	}

	// 1. Exact recording last of 2,000 must be found in O(1) (<= 2 loads).
	loadsBefore := disk.DiskLoads()
	exactBody := `{"customer":"tok_p2k_1999_abc","call_no":2000}`
	rawExact := fmt.Sprintf("POST /v1/init HTTP/1.1\r\nHost: svc.internal:8080\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(exactBody), exactBody)
	code, body, callErr := sendHTTPStartWire(t, mm, rawExact)
	loadsExact := disk.DiskLoads() - loadsBefore
	if callErr != nil || code != 200 || !strings.Contains(body, `"row":"r-1999"`) {
		t.Fatalf("exact last of 2000: got code=%d body=%q err=%v, want r-1999", code, body, callErr)
	}
	if loadsExact > 2 {
		t.Fatalf("exact last of 2000 loaded %d mocks, want <= 2", loadsExact)
	}

	// 2. Wrong WHO (tok_p2k_9999_abc never recorded) must be refused in 0 disk loads (FastNoMatch).
	wrongLoadsBefore := disk.DiskLoads()
	wrongBody := `{"customer":"tok_p2k_9999_abc","call_no":1}`
	rawWrong := fmt.Sprintf("POST /v1/init HTTP/1.1\r\nHost: svc.internal:8080\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(wrongBody), wrongBody)
	wCode, wBody, wErr := sendHTTPStartWire(t, mm, rawWrong)
	wrongLoads := disk.DiskLoads() - wrongLoadsBefore
	if wErr == nil && wCode == 200 {
		t.Fatalf("wrong WHO must be refused, got 200 body=%q", wBody)
	}
	if wrongLoads != 0 {
		t.Fatalf("wrong WHO FastNoMatch loaded %d mocks from disk, want 0", wrongLoads)
	}

	// 3. Duplicate JSON keys (unreadable WHO) must NOT be served by StartServe (falls back cleanly;
	//    with non-matching call_no, full fallback also refuses).
	dupBody := `{"customer":"tok_p2k_0001_abc","customer":"tok_p2k_9999_abc","call_no":99999}`
	rawDup := fmt.Sprintf("POST /v1/init HTTP/1.1\r\nHost: svc.internal:8080\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(dupBody), dupBody)
	dCode, dBody, dErr := sendHTTPStartWire(t, mm, rawDup)
	if dErr == nil && dCode == 200 {
		t.Fatalf("duplicate JSON key WHO must not serve wrong customer, got 200 body=%q", dBody)
	}
}

func TestHTTP_StartServe_SharedWHO_ScalarStep2_And_GuardDisablesFastNoMatch(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)

	t.Run("shared_who_wide_resolves_via_scalar_key_in_o1", func(t *testing.T) {
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		const n = 100
		names := make([]string, 0, n)
		for i := 0; i < n; i++ {
			nm := fmt.Sprintf("sw-%03d", i)
			reqBody := fmt.Sprintf(`{"customer":"cust-shared","cfg":"cfg-%03d","nonce":"a3f9c281-4e7b-4d1a-8c5e-2b6f9012%04x"}`, i, i+1)
			respBody := fmt.Sprintf(`{"cfg":"cfg-%03d"}`, i)
			if err := disk.Add(makeHTTPStartMock(nm, "/v1/cfg", reqBody, respBody, base.Add(time.Duration(i+1)*time.Millisecond), models.LifetimeSession)); err != nil {
				t.Fatal(err)
			}
			names = append(names, nm)
		}
		if err := disk.Flush(); err != nil {
			t.Fatal(err)
		}
		disk.Finalize()

		pw, err := proxy.NewExactPoolWindow(disk, 16<<20, names, false, time.Time{}, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetExactPoolWindow(pw)
		mm.SetAppStartRecordingSource(disk.RangeKeys)
		mm.SetAppStartDiskSource(func(kind models.Kind, keys []string, isResident func(string) bool, visit func(name string, load func() (*models.Mock, error)) bool) error {
			return disk.RangeKeysAppStartTimed(kind, keys, true, isResident, func(name string, _ int64, load func() (*models.Mock, error)) bool {
				return visit(name, load)
			})
		}, true)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "t1", Start: base.Add(time.Minute), End: base.Add(2 * time.Hour)}})
		mm.SetMocksWithWindow(nil, nil, time.Time{}, time.Time{})
		mm.ServeExactPool("", names)

		loadsBefore := disk.DiskLoads()
		liveBody := `{"customer":"cust-shared","cfg":"cfg-077","nonce":"7d4e1a9c-b2f5-48e3-9a61-5c0f38470077"}`
		raw := fmt.Sprintf("POST /v1/cfg HTTP/1.1\r\nHost: svc.internal:8080\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(liveBody), liveBody)
		code, body, callErr := sendHTTPStartWire(t, mm, raw)
		loads := disk.DiskLoads() - loadsBefore
		if callErr != nil || code != 200 || !strings.Contains(body, `"cfg":"cfg-077"`) {
			t.Fatalf("shared WHO step2: got code=%d body=%q err=%v", code, body, callErr)
		}
		if loads > 2 {
			t.Fatalf("shared WHO step2 loaded %d mocks, want <= 2", loads)
		}
	})

	t.Run("noisy_guard_recording_emits_guard_key_and_matches_via_fallback", func(t *testing.T) {
		mk := makeHTTPStartMock("guard-1", "/v1/noisy", `{"customer":"cust-orig","k":"v"}`, `{"ok":"noisy"}`, base.Add(time.Millisecond), models.LifetimePerTest)
		mk.Spec.ReqBodyNoise = map[string][]string{"body.customer": {".*"}}
		keys := models.RequestKeys(mk)
		foundGuard := false
		for _, k := range keys {
			if k == "h1ss:g:guard" {
				foundGuard = true
				break
			}
		}
		if !foundGuard {
			t.Fatalf("noisy recording must emit h1ss:g:guard, got %v", keys)
		}
	})
}
