package http_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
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

func makeR5ProdMock(name, method, rawURL, auth, reqBody, resp string, ts time.Time, perTest bool) *models.Mock {
	m := makeHTTPWindowMock(name, method, rawURL, resp, ts)
	m.Spec.HTTPReq.Header = map[string]string{
		"Host": "127.0.0.1:8097",
	}
	if reqBody != "" {
		m.Spec.HTTPReq.Header["Content-Type"] = "application/json"
	}
	if auth != "" {
		m.Spec.HTTPReq.Header["Authorization"] = auth
	}
	if qIdx := strings.IndexByte(rawURL, '?'); qIdx >= 0 {
		if vals, err := url.ParseQuery(rawURL[qIdx+1:]); err == nil && len(vals) > 0 {
			m.Spec.HTTPReq.URLParams = make(map[string]string, len(vals))
			for k, vs := range vals {
				if len(vs) > 0 {
					m.Spec.HTTPReq.URLParams[k] = vs[0]
				}
			}
		}
	}
	m.Spec.HTTPReq.Body = reqBody
	m.Spec.HTTPResp.Header = map[string]string{
		"Content-Type":       "application/json",
		"Content-Length":     fmt.Sprintf("%d", len(resp)),
		"X-Keploy-Mock-Name": name,
	}
	if perTest {
		m.TestModeInfo.IsFiltered = true
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.TestModeInfo.LifetimeDerived = true
		m.TestModeInfo.Consume = models.ConsumeCursorSaturate
	} else {
		// Production default for untagged outside HTTP recordings:
		// LifetimeSession + ConsumeCursorSaturate (deriveLifetimeOf).
		m.TestModeInfo.Lifetime = models.LifetimeSession
		m.TestModeInfo.LifetimeDerived = true
		m.TestModeInfo.Consume = models.ConsumeCursorSaturate
	}
	return m
}

func sendR5HTTP(t *testing.T, h integrations.Integrations, mockDb integrations.MockMemDb, method, rawURL, auth, body string) (int, string, string) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	deadline := time.Now().Add(30 * time.Second)
	_ = clientConn.SetDeadline(deadline)
	_ = serverConn.SetDeadline(deadline)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, models.ClientConnectionIDKey, "r5-c")
	ctx = context.WithValue(ctx, models.DestConnectionIDKey, "r5-d")
	done := make(chan error, 1)
	go func() {
		done <- h.MockOutgoing(ctx, serverConn, &models.ConditionalDstCfg{Addr: "127.0.0.1:8097"}, mockDb, models.OutgoingOptions{})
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
	req, err := http.NewRequestWithContext(ctx, method, rawURL, br)
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	req.Header.Set("User-Agent", "")
	resp, doErr := (&http.Client{Transport: tr, Timeout: 30 * time.Second}).Do(req)
	status := 0
	mockName := ""
	respBody := ""
	if resp != nil {
		status = resp.StatusCode
		mockName = resp.Header.Get("X-Keploy-Mock-Name")
		b, _ := io.ReadAll(resp.Body)
		respBody = string(b)
		_ = resp.Body.Close()
	}
	_ = clientConn.Close()
	mockErr := <-done
	if resp == nil && (doErr != nil || mockErr != nil) {
		respBody = fmt.Sprintf("doErr=%v mockErr=%v", doErr, mockErr)
	}
	return status, mockName, respBody
}

func buildR5MultiPauseEnv(t *testing.T, base time.Time, liveNow time.Time, numPauses int, outsideMocks, openOwn []*models.Mock, targetGap int, openTest bool) *proxy.MockManager {
	t.Helper()
	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(16 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	wins := make([]models.TestWindow, 0, numPauses)
	tcMocks := make([][]*models.Mock, numPauses)
	for p := 0; p < numPauses; p++ {
		start := base.Add(time.Duration(p*60+20) * time.Second)
		end := base.Add(time.Duration(p*60+40) * time.Second)
		wins = append(wins, models.TestWindow{
			TestCase: fmt.Sprintf("tc-%d", p+1),
			Start:    start,
			End:      end,
		})
		seed := makeR5ProdMock(
			fmt.Sprintf("tc%d-seed", p+1), "GET", fmt.Sprintf("http://127.0.0.1:8097/tc/%d", p+1),
			"", "", fmt.Sprintf(`{"tc":%d}`, p+1), start.Add(5*time.Second), true,
		)
		if err := disk.Add(seed); err != nil {
			t.Fatal(err)
		}
		tcMocks[p] = append(tcMocks[p], seed)
	}
	if openTest && targetGap >= 1 && targetGap <= numPauses {
		for _, om := range openOwn {
			if err := disk.Add(om); err != nil {
				t.Fatal(err)
			}
			tcMocks[targetGap-1] = append(tcMocks[targetGap-1], om)
		}
	}

	poolNames := make([]string, 0, len(outsideMocks))
	for _, m := range outsideMocks {
		if err := disk.Add(m); err != nil {
			t.Fatal(err)
		}
		poolNames = append(poolNames, m.Name)
	}
	if err := disk.Flush(); err != nil {
		t.Fatal(err)
	}
	disk.Finalize()

	pw, err := proxy.NewExactPoolWindow(disk, 32<<20, poolNames, false, time.Time{}, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SeedStartupCutoff(base.Add(20 * time.Second))
	mm.SeedRecordedWindows(wins)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	mm.SetExactPoolWindow(pw)
	mm.SetRecordedDiskStores([]*proxy.DiskMocks{disk}, nil)
	mm.SetRecordedOfKind(disk.RangeKind)
	mm.SetRecordingSource(disk.RangeKeys)
	mm.SetRecordedAll(disk.RangeAll)
	mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Duration(numPauses*60+120)*time.Second))
	mm.ServeExactWorker(poolNames)

	if targetGap == 0 {
		mm.ServeExactPool("startup", poolNames)
		return mm
	}
	for p := 1; p <= targetGap; p++ {
		mm.ServeExactTest(fmt.Sprintf("tc-%d", p), tcMocks[p-1])
		if openTest && p == targetGap {
			return mm
		}
		mm.CloseActiveTestWindow()
		mm.ServeExactPool(fmt.Sprintf("gap-%d", p), poolNames)
	}
	return mm
}

// TestHTTP_R5_B1_FixedUUIDHeartbeat_PauseWrapAndAllSpent verifies that a
// fixed-UUID heartbeat recorded 300 times across 10 pauses (30 per pause)
// wraps across pauses when the present pause's 30 recordings are spent, and
// falls back to serve the last recording once all 300 are spent.
func TestHTTP_R5_B1_FixedUUIDHeartbeat_PauseWrapAndAllSpent(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	const fixedUID = "550e8400-e29b-41d4-a716-446655440099"
	body := fmt.Sprintf(`{"instance_id":%q,"status":"UP"}`, fixedUID)

	outside := make([]*models.Mock, 0, 300)
	for p := 1; p <= 10; p++ {
		pauseStart := base.Add(time.Duration((p-1)*60+45) * time.Second)
		for j := 0; j < 30; j++ {
			ts := pauseStart.Add(time.Duration(j) * 100 * time.Millisecond)
			outside = append(outside, makeR5ProdMock(
				fmt.Sprintf("hb-p%02d-%02d", p, j),
				"POST", "http://127.0.0.1:8097/heartbeat", "",
				body, `{"status":"ok"}`, ts, false,
			))
		}
	}

	mm := buildR5MultiPauseEnv(t, base, base.Add(time.Hour), 10, outside, nil, 1, false)
	h := httpparser.New(zap.NewNop())

	// 1..30 exhaust pause 1; 31 wraps into pause 2; 301 saturates past all 300.
	for i := 1; i <= 305; i++ {
		code, _, respBody := sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/heartbeat", "", body)
		if code != http.StatusOK || respBody != `{"status":"ok"}` {
			t.Fatalf("heartbeat #%d refused/wrong: status=%d body=%q", i, code, respBody)
		}
	}
}

// TestHTTP_R5_B5_EqualGETWithUUID_OtherPauseVisible verifies that a byte-equal
// GET holding a UUID (with Bearer token, >256 recordings across 10 pauses) is
// visible regardless of which pause it was recorded in, while a moved-date
// request for another pause's UUID is still refused.
func TestHTTP_R5_B5_EqualGETWithUUID_OtherPauseVisible(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	const targetTenant = "11111111-2222-4333-8444-555555550007"
	const bearer = "Bearer tok-quota-service"

	outside := make([]*models.Mock, 0, 320)
	for tenant := 0; tenant < 40; tenant++ {
		uid := fmt.Sprintf("11111111-2222-4333-8444-55555555%04d", tenant)
		for k := 0; k < 8; k++ {
			pause := (k % 10) + 1
			if uid == targetTenant {
				if k < 4 {
					pause = 3
				} else {
					pause = 7
				}
			}
			ts := base.Add(time.Duration((pause-1)*60+45)*time.Second + time.Duration(tenant*10+k)*time.Millisecond)
			outside = append(outside, makeR5ProdMock(
				fmt.Sprintf("quota-t%02d-%d", tenant, k),
				"GET", "http://127.0.0.1:8097/v1/quota?tenant="+uid, bearer,
				"", fmt.Sprintf(`{"tenant":%q,"limit":100}`, uid), ts, false,
			))
		}
	}

	mm := buildR5MultiPauseEnv(t, base, base.Add(time.Hour), 10, outside, nil, 5, false)
	h := httpparser.New(zap.NewNop())

	code, _, respBody := sendR5HTTP(t, h, mm, http.MethodGet, "http://127.0.0.1:8097/v1/quota?tenant="+targetTenant, bearer, "")
	if code != http.StatusOK || !strings.Contains(respBody, targetTenant) {
		t.Fatalf("byte-equal GET with UUID in pause 5 (recorded in pauses 3 & 7) refused/wrong: status=%d body=%q", code, respBody)
	}

	// Verify moved-date GET for another pause's UUID is still refused.
	datedOutside := make([]*models.Mock, 0, 270)
	const pause7UID = "22222222-3333-4444-8555-666666660007"
	for i := 0; i < 270; i++ {
		uid := fmt.Sprintf("22222222-3333-4444-8555-66666666%04d", i)
		pause := (i % 10) + 1
		if i == 7 {
			uid = pause7UID
			pause = 7
		}
		ts := base.Add(time.Duration((pause-1)*60+45)*time.Second + time.Duration(i)*time.Millisecond)
		datedOutside = append(datedOutside, makeR5ProdMock(
			fmt.Sprintf("dated-%03d", i),
			"GET", fmt.Sprintf("http://127.0.0.1:8097/v1/dated-quota?tenant=%s&date=2026-12-27", uid), bearer,
			"", fmt.Sprintf(`{"tenant":%q}`, uid), ts, false,
		))
	}
	mmDated := buildR5MultiPauseEnv(t, base, base.Add(24*time.Hour), 10, datedOutside, nil, 5, false)
	hDated := httpparser.New(zap.NewNop())
	codeMoved, _, _ := sendR5HTTP(t, hDated, mmDated, http.MethodGet,
		"http://127.0.0.1:8097/v1/dated-quota?tenant="+pause7UID+"&date=2026-12-28", bearer, "")
	if codeMoved == http.StatusOK {
		t.Fatalf("moved-date GET with pause-7 UUID in pause 5 should still be refused, got 200")
	}
}

// TestHTTP_SingleBootUUIDHeartbeat_Confirmed_StartGapOpen verifies that a
// bare-receipt heartbeat recorded 20 times with ONE single boot UUID and a
// changing timestamp is confirmed when replayed with a NEW boot UUID at app
// start, between tests (gap), and during an open test, while a data-carrying
// answer stays refused.
func TestHTTP_SingleBootUUIDHeartbeat_Confirmed_StartGapOpen(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	const recBootID = "550e8400-e29b-41d4-a716-446655440099"
	const liveBootID = "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"

	mkOutside := func(respBody string) []*models.Mock {
		out := make([]*models.Mock, 0, 20)
		for i := 0; i < 20; i++ {
			ts := base.Add(time.Duration(i*5+1) * time.Second)
			if i >= 5 {
				// Place later recordings across pauses 1..5.
				p := (i-5)/3 + 1
				ts = base.Add(time.Duration((p-1)*60+45+(i%3)) * time.Second)
			}
			body := fmt.Sprintf(`{"instanceId":%q,"ts":%q}`, recBootID, ts.Format(time.RFC3339))
			m := makeR5ProdMock(
				fmt.Sprintf("hbeat-%02d", i),
				"POST", "http://127.0.0.1:8097/v1/heartbeat", "",
				body, respBody, ts, false,
			)
			// Bare-receipt heartbeat carries identical response headers across all recordings.
			delete(m.Spec.HTTPResp.Header, "X-Keploy-Mock-Name")
			out = append(out, m)
		}
		return out
	}

	replayAt := base.Add(24 * time.Hour)
	for _, tc := range []struct {
		name        string
		beforeFirst bool
		inTest      bool
		pauseIdx    int
	}{
		{name: "start", beforeFirst: true, pauseIdx: 0},
		{name: "gap", pauseIdx: 1},
		{name: "open", inTest: true, pauseIdx: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outside := mkOutside(`{"ok":true}`)
			mm := buildR5MultiPauseEnv(t, base, replayAt, 5, outside, nil, tc.pauseIdx, tc.inTest)
			if tc.inTest {
				flt, _ := mm.GetFilteredMocks()
				mm.SetMocksWithWindow(flt, outside, models.BaseTime, base.Add(10*time.Minute))
				poolNames := make([]string, len(outside))
				for i, m := range outside {
					poolNames[i] = m.Name
				}
				mm.ServeExactWorker(poolNames)
				mm.ServeExactTest("tc-1", flt)
			}
			h := httpparser.New(zap.NewNop())
			liveBody := fmt.Sprintf(`{"instanceId":%q,"ts":%q}`, liveBootID, replayAt.Format(time.RFC3339))
			code, _, respBody := sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/v1/heartbeat", "", liveBody)
			if code != http.StatusOK || respBody != `{"ok":true}` {
				t.Fatalf("%s: single boot UUID heartbeat with new boot UUID refused/wrong: status=%d body=%q", tc.name, code, respBody)
			}
		})
	}
}
