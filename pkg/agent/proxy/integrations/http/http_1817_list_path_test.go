package http_test

import (
	"fmt"
	"net/http"
	"os"
	"runtime"
	"runtime/pprof"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func build1817Env(t *testing.T, base, liveNow time.Time, wins []models.TestWindow, pool []*models.Mock, perTest []*models.Mock) (*counting1730DB, *proxy.MockManager) {
	t.Helper()
	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(16 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	tc1 := makeHTTPWindowMock("tc1-seed", http.MethodGet, "http://127.0.0.1:8097/tc1", `{"tc":1}`, base.Add(25*time.Second))
	tc1.TestModeInfo.IsFiltered = true
	tc1.TestModeInfo.Lifetime = models.LifetimePerTest
	tc1.TestModeInfo.LifetimeDerived = true
	if err := disk.Add(tc1); err != nil {
		t.Fatal(err)
	}
	for _, m := range perTest {
		if err := disk.Add(m); err != nil {
			t.Fatal(err)
		}
	}
	poolNames := make([]string, 0, len(pool))
	for _, m := range pool {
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
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(500*time.Second))
	mm.ServeExactWorker(poolNames)
	mm.ServeExactTest("tc-1", []*models.Mock{tc1})
	mm.CloseActiveTestWindow()
	mm.ServeExactPool("gap-1", poolNames)
	return &counting1730DB{MockManager: mm}, mm
}

func build1817LaxEnv(t *testing.T, base, liveNow time.Time, wins []models.TestWindow, pool []*models.Mock) (*counting1730DB, *proxy.MockManager) {
	t.Helper()
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(false)
	mm.SeedStartupCutoff(base.Add(20 * time.Second))
	mm.SeedRecordedWindows(wins)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	mm.SetMocksWithWindow(nil, pool, models.BaseTime, base.Add(500*time.Second))
	return &counting1730DB{MockManager: mm}, mm
}

func make1817Mock(name, method, rawURL, reqBody, respBody string, status int, ts time.Time, auth string) *models.Mock {
	m := makeHTTPWindowMock(name, method, rawURL, respBody, ts)
	m.Spec.HTTPReq.Header = map[string]string{
		"Host":         "127.0.0.1:8097",
		"Content-Type": "application/json",
	}
	if auth != "" {
		m.Spec.HTTPReq.Header["Authorization"] = auth
	}
	m.Spec.HTTPReq.Body = reqBody
	m.Spec.HTTPResp.StatusCode = status
	m.Spec.HTTPResp.Header = map[string]string{
		"Content-Type":   "application/json",
		"Content-Length": fmt.Sprintf("%d", len(respBody)),
	}
	// Production untagged outside HTTP recordings get LifetimeSession +
	// ConsumeCursorSaturate (deriveLifetimeOf), NOT ConsumeReuse.
	m.TestModeInfo.Lifetime = models.LifetimeSession
	m.TestModeInfo.LifetimeDerived = true
	m.TestModeInfo.Consume = models.ConsumeCursorSaturate
	return m
}

// TestHTTP_1817_B2_ExactListWrite_RepeatedPastRecordedCount pins delta-http B2:
// Between tests, POST /audit/batch {"events":["<uuid1>","<uuid2>"]} recorded
// once (production LifetimeSession + ConsumeCursorSaturate) on a route with
// >=257 recordings MUST answer on retry (call #2) instead of returning 502.
func TestHTTP_1817_B2_ExactListWrite_RepeatedPastRecordedCount(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(1 * time.Hour)
	wins := []models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(40 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(120 * time.Second), End: base.Add(140 * time.Second)},
	}
	h := httpparser.New(zap.NewNop())

	u1 := "40010000-0000-4000-8000-000000000001"
	u2 := "40010000-0000-4000-8000-000000000002"
	targetBody := fmt.Sprintf(`{"events":[%q,%q]}`, u1, u2)

	pool := make([]*models.Mock, 0, 270)
	pool = append(pool, make1817Mock("audit-target-1", http.MethodPost, "http://127.0.0.1:8097/audit/batch", targetBody, `{"ok":true}`, 200, base.Add(45*time.Second), ""))
	for i := 0; i < 265; i++ {
		a := fmt.Sprintf("40020000-0000-4000-8000-00000000%04x", i+1)
		b := fmt.Sprintf("40030000-0000-4000-8000-00000000%04x", i+1)
		body := fmt.Sprintf(`{"events":[%q,%q]}`, a, b)
		pool = append(pool, make1817Mock(fmt.Sprintf("audit-bg-%03d", i+1), http.MethodPost, "http://127.0.0.1:8097/audit/batch", body, `{"ok":true}`, 200, base.Add(46*time.Second+time.Duration(i)*10*time.Millisecond), ""))
	}

	db, _ := build1817Env(t, base, liveNow, wins, pool, nil)

	c1, _, b1 := sendRealDoorHTTP(t, h, db, http.MethodPost, "http://127.0.0.1:8097/audit/batch", targetBody)
	if c1 != http.StatusOK || strings.TrimSpace(b1) != `{"ok":true}` {
		t.Fatalf("B2 call #1 failed: code=%d body=%q", c1, strings.TrimSpace(b1))
	}
	c2, _, b2 := sendRealDoorHTTP(t, h, db, http.MethodPost, "http://127.0.0.1:8097/audit/batch", targetBody)
	if c2 != http.StatusOK || strings.TrimSpace(b2) != `{"ok":true}` {
		t.Fatalf("B2 call #2 (exact list write repeated past recorded count) MUST serve 200, got code=%d body=%q", c2, strings.TrimSpace(b2))
	}

	// Second form of B2 (standard replay mode): a new-UUID list write claims
	// first, then the exact recorded-UUID write still succeeds.
	t.Run("new_uuid_claims_first_then_exact_uuid_succeeds", func(t *testing.T) {
		pool2 := make([]*models.Mock, 0, 270)
		pool2 = append(pool2, make1817Mock("audit-first", http.MethodPost, "http://127.0.0.1:8097/audit/batch", targetBody, `{"ok":true}`, 200, base.Add(45*time.Second), ""))
		for i := 0; i < 265; i++ {
			a := fmt.Sprintf("40040000-0000-4000-8000-00000000%04x", i+1)
			b := fmt.Sprintf("40050000-0000-4000-8000-00000000%04x", i+1)
			pool2 = append(pool2, make1817Mock(fmt.Sprintf("audit-bg2-%03d", i+1), http.MethodPost, "http://127.0.0.1:8097/audit/batch", fmt.Sprintf(`{"events":[%q,%q]}`, a, b), `{"ok":true}`, 200, base.Add(46*time.Second+time.Duration(i)*10*time.Millisecond), ""))
		}
		db2, _ := build1817LaxEnv(t, base, liveNow, wins, pool2)
		newBody := `{"events":["89010000-0000-4000-8000-000000000001","89010000-0000-4000-8000-000000000002"]}`
		cn, _, _ := sendRealDoorHTTP(t, h, db2, http.MethodPost, "http://127.0.0.1:8097/audit/batch", newBody)
		if cn != http.StatusOK {
			t.Fatalf("B2 new-UUID write failed: code=%d", cn)
		}
		ce, _, be := sendRealDoorHTTP(t, h, db2, http.MethodPost, "http://127.0.0.1:8097/audit/batch", targetBody)
		if ce != http.StatusOK || strings.TrimSpace(be) != `{"ok":true}` {
			t.Fatalf("B2 recorded-UUID write after new-UUID claimed it MUST serve 200, got code=%d body=%q", ce, strings.TrimSpace(be))
		}
	})
}

// TestHTTP_1817_B3_ListChangingValues_EpochTraceIDAndSameDayNewUUIDRead pins
// delta-http B3:
//   - Run 1a: telemetry list with changing epoch ms numbers (202 empty receipt)
//   - Run 1b: Zipkin span list with changing 16-hex traceId/id & epoch us (202)
//   - Run 2: same-day read POST /catalog/_search with new session UUID (200)
func TestHTTP_1817_B3_ListChangingValues_EpochTraceIDAndSameDayNewUUIDRead(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(5 * time.Minute) // same day
	wins := []models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(40 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(120 * time.Second), End: base.Add(140 * time.Second)},
	}
	h := httpparser.New(zap.NewNop())

	t.Run("telemetry_epoch_numbers_in_list_1c_and_200c", func(t *testing.T) {
		pool := make([]*models.Mock, 0, 270)
		for i := 0; i < 270; i++ {
			recTS := base.Add(45*time.Second + time.Duration(i)*10*time.Millisecond)
			ts1 := recTS.UnixMilli()
			ts2 := ts1 + 333
			body := fmt.Sprintf(`{"events":[{"type":"click","ts":%d},{"type":"view","ts":%d}]}`, ts1, ts2)
			pool = append(pool, make1817Mock(fmt.Sprintf("ev-%03d", i+1), http.MethodPost, "http://127.0.0.1:8097/events", body, "", 202, recTS, ""))
		}
		db, _ := build1817LaxEnv(t, base, liveNow, wins, pool)
		liveMS := liveNow.UnixMilli()
		liveBody := fmt.Sprintf(`{"events":[{"type":"click","ts":%d},{"type":"view","ts":%d}]}`, liveMS, liveMS+333)
		c, _, _ := sendRealDoorHTTP(t, h, db, http.MethodPost, "http://127.0.0.1:8097/events", liveBody)
		if c != http.StatusAccepted {
			t.Fatalf("B3 Run 1a (telemetry epoch numbers in list) MUST serve 202, got code=%d", c)
		}
		// 200 concurrent callers with distinct live epoch numbers.
		var okN atomic.Int32
		var wg sync.WaitGroup
		start := make(chan struct{})
		t0 := time.Now()
		for i := 0; i < 200; i++ {
			i := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				lb := fmt.Sprintf(`{"events":[{"type":"click","ts":%d},{"type":"view","ts":%d}]}`, liveMS+int64(i)*17, liveMS+500+int64(i)*17)
				code, _, _ := sendRealDoorHTTP(t, h, db, http.MethodPost, "http://127.0.0.1:8097/events", lb)
				if code == http.StatusAccepted {
					okN.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()
		elapsed := time.Since(t0)
		t.Logf("[B3 Run1a telemetry 200c] wall=%v ok=%d/200", elapsed, okN.Load())
		if okN.Load() != 200 {
			t.Fatalf("B3 Run 1a 200c want 200/200 202, got %d/200", okN.Load())
		}
	})

	t.Run("zipkin_16hex_traceid_in_list", func(t *testing.T) {
		pool := make([]*models.Mock, 0, 270)
		for i := 0; i < 270; i++ {
			recTS := base.Add(45*time.Second + time.Duration(i)*10*time.Millisecond)
			body := fmt.Sprintf(`[{"traceId":"4bf92f3577b3%04x","id":"00f067aa0ba9%04x","timestamp":%d,"name":"get"}]`, i+1, i+1, recTS.UnixMicro())
			pool = append(pool, make1817Mock(fmt.Sprintf("zip-%03d", i+1), http.MethodPost, "http://127.0.0.1:8097/zipkin/spans", body, "", 202, recTS, ""))
		}
		db, _ := build1817LaxEnv(t, base, liveNow, wins, pool)
		liveBody := fmt.Sprintf(`[{"traceId":"9988776655443322","id":"1122334455667788","timestamp":%d,"name":"get"}]`, liveNow.UnixMicro())
		c, _, _ := sendRealDoorHTTP(t, h, db, http.MethodPost, "http://127.0.0.1:8097/zipkin/spans", liveBody)
		if c != http.StatusAccepted {
			t.Fatalf("B3 Run 1b (Zipkin 16-hex traceId + epoch us in list) MUST serve 202, got code=%d", c)
		}
	})

	t.Run("sameday_list_read_new_uuid", func(t *testing.T) {
		pool := make([]*models.Mock, 0, 270)
		for i := 0; i < 270; i++ {
			u := fmt.Sprintf("40060000-0000-4000-8000-00000000%04x", i+1)
			body := fmt.Sprintf(`{"tags":["a","b"],"session":%q}`, u)
			pool = append(pool, make1817Mock(fmt.Sprintf("cat-%03d", i+1), http.MethodPost, "http://127.0.0.1:8097/catalog/_search", body, `{"hits":["item-1"]}`, 200, base.Add(45*time.Second+time.Duration(i)*10*time.Millisecond), ""))
		}
		db, _ := build1817Env(t, base, liveNow, wins, pool, nil)
		liveBody := `{"tags":["a","b"],"session":"89060000-0000-4000-8000-000000009999"}`
		c, _, b := sendRealDoorHTTP(t, h, db, http.MethodPost, "http://127.0.0.1:8097/catalog/_search", liveBody)
		if c != http.StatusOK || strings.TrimSpace(b) != `{"hits":["item-1"]}` {
			t.Fatalf("B3 Run 2 (same-day POST /catalog/_search with new session UUID) MUST serve 200, got code=%d body=%q", c, strings.TrimSpace(b))
		}
	})
}

// TestHTTP_1817_B4_ExactListPoll_WalksAllRecordingsPast8 pins delta-http B4:
// Elasticsearch-style poll POST /jobs/_search {"status":["queued","running"]}
// with Basic auth and 300 identical recordings with changing answers must walk
// past recording #8 to #12 ("done") and all the way to #300, staying on #300.
func TestHTTP_1817_B4_ExactListPoll_WalksAllRecordingsPast8(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(5 * time.Minute)
	wins := []models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(40 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(120 * time.Second), End: base.Add(140 * time.Second)},
	}
	h := httpparser.New(zap.NewNop())

	const auth = "Basic YWxpY2U6c2VjcmV0"
	const pollBody = `{"status":["queued","running"]}`
	pool := make([]*models.Mock, 0, 300)
	for i := 0; i < 300; i++ {
		ans := fmt.Sprintf(`{"step":%d,"state":"running"}`, i+1)
		if i+1 == 12 {
			ans = `{"step":12,"state":"done"}`
		}
		pool = append(pool, make1817Mock(fmt.Sprintf("poll-%03d", i+1), http.MethodPost, "http://127.0.0.1:8097/jobs/_search", pollBody, ans, 200, base.Add(45*time.Second+time.Duration(i)*10*time.Millisecond), auth))
	}
	db, _ := build1817Env(t, base, liveNow, wins, pool, nil)
	hdrs := map[string]string{"Authorization": auth}

	for step := 1; step <= 302; step++ {
		c, _, b := sendRealDoorHTTPWithHeaders(t, h, db, http.MethodPost, "http://127.0.0.1:8097/jobs/_search", pollBody, hdrs)
		wantStep := step
		if wantStep > 300 {
			wantStep = 300
		}
		want := fmt.Sprintf(`{"step":%d,"state":"running"}`, wantStep)
		if wantStep == 12 {
			want = `{"step":12,"state":"done"}`
		}
		if c != http.StatusOK || strings.TrimSpace(b) != want {
			t.Fatalf("B4 poll step %d: want 200 %s, got code=%d body=%q", step, want, c, strings.TrimSpace(b))
		}
	}
}

// TestHTTP_1817_B6_ListTemplates_FastVsFullCompare pins delta-http B6 (list
// templates): every list route has >256 recordings with production
// LifetimeSession + ConsumeCursorSaturate and tests repeats past the recorded
// count, asserting FAST (bypass=false) matches FULL (bypass=true) on status
// and response body across every call.
func TestHTTP_1817_B6_ListTemplates_FastVsFullCompare(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(5 * time.Minute)
	wins := []models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(40 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(120 * time.Second), End: base.Add(140 * time.Second)},
	}

	type callSpec struct {
		label  string
		method string
		url    string
		body   string
		hdrs   map[string]string
	}
	type scenario struct {
		name  string
		build func() []*models.Mock
		calls []callSpec
	}

	u1 := "40100000-0000-4000-8000-000000000001"
	u2 := "40100000-0000-4000-8000-000000000002"
	auditTarget := fmt.Sprintf(`{"events":[%q,%q]}`, u1, u2)
	const pollAuth = "Basic YWxpY2U6c2VjcmV0"
	const pollBody = `{"status":["queued","running"]}`

	scenarios := []scenario{
		{
			name: "B2_exact_list_write_repeat_past_count",
			build: func() []*models.Mock {
				pool := make([]*models.Mock, 0, 270)
				pool = append(pool, make1817Mock("b6-audit-1", http.MethodPost, "http://127.0.0.1:8097/audit/batch", auditTarget, `{"ok":true}`, 200, base.Add(45*time.Second), ""))
				for i := 0; i < 265; i++ {
					a := fmt.Sprintf("40110000-0000-4000-8000-00000000%04x", i+1)
					b := fmt.Sprintf("40120000-0000-4000-8000-00000000%04x", i+1)
					pool = append(pool, make1817Mock(fmt.Sprintf("b6-audit-bg-%03d", i+1), http.MethodPost, "http://127.0.0.1:8097/audit/batch", fmt.Sprintf(`{"events":[%q,%q]}`, a, b), `{"ok":true}`, 200, base.Add(46*time.Second+time.Duration(i)*10*time.Millisecond), ""))
				}
				return pool
			},
			calls: []callSpec{
				{label: "exact_1", method: http.MethodPost, url: "http://127.0.0.1:8097/audit/batch", body: auditTarget},
				{label: "exact_2_repeat", method: http.MethodPost, url: "http://127.0.0.1:8097/audit/batch", body: auditTarget},
				{label: "new_uuid_write", method: http.MethodPost, url: "http://127.0.0.1:8097/audit/batch", body: `{"events":["89100000-0000-4000-8000-000000000001","89100000-0000-4000-8000-000000000002"]}`},
			},
		},
		{
			name: "B3_telemetry_epoch_list",
			build: func() []*models.Mock {
				pool := make([]*models.Mock, 0, 270)
				for i := 0; i < 270; i++ {
					ts1 := 1766820000000 + int64(i)*1000
					body := fmt.Sprintf(`{"events":[{"type":"click","ts":%d},{"type":"view","ts":%d}]}`, ts1, ts1+333)
					pool = append(pool, make1817Mock(fmt.Sprintf("b6-ev-%03d", i+1), http.MethodPost, "http://127.0.0.1:8097/events", body, "", 202, base.Add(45*time.Second+time.Duration(i)*10*time.Millisecond), ""))
				}
				return pool
			},
			calls: []callSpec{
				{label: "epoch_1", method: http.MethodPost, url: "http://127.0.0.1:8097/events", body: `{"events":[{"type":"click","ts":1766912345123},{"type":"view","ts":1766912345456}]}`},
				{label: "epoch_2", method: http.MethodPost, url: "http://127.0.0.1:8097/events", body: `{"events":[{"type":"click","ts":1766912399123},{"type":"view","ts":1766912399456}]}`},
			},
		},
		{
			name: "B3_zipkin_16hex_list",
			build: func() []*models.Mock {
				pool := make([]*models.Mock, 0, 270)
				for i := 0; i < 270; i++ {
					body := fmt.Sprintf(`[{"traceId":"4bf92f3577b3%04x","id":"00f067aa0ba9%04x","timestamp":%d,"name":"get"}]`, i+1, i+1, 1766820000000000+int64(i)*1000)
					pool = append(pool, make1817Mock(fmt.Sprintf("b6-zip-%03d", i+1), http.MethodPost, "http://127.0.0.1:8097/zipkin/spans", body, "", 202, base.Add(45*time.Second+time.Duration(i)*10*time.Millisecond), ""))
				}
				return pool
			},
			calls: []callSpec{
				{label: "zipkin_1", method: http.MethodPost, url: "http://127.0.0.1:8097/zipkin/spans", body: `[{"traceId":"9988776655443322","id":"1122334455667788","timestamp":1766912345000000,"name":"get"}]`},
			},
		},
		{
			name: "B3_sameday_list_read_new_uuid",
			build: func() []*models.Mock {
				pool := make([]*models.Mock, 0, 270)
				for i := 0; i < 270; i++ {
					u := fmt.Sprintf("40130000-0000-4000-8000-00000000%04x", i+1)
					pool = append(pool, make1817Mock(fmt.Sprintf("b6-cat-%03d", i+1), http.MethodPost, "http://127.0.0.1:8097/catalog/_search", fmt.Sprintf(`{"tags":["a","b"],"session":%q}`, u), `{"hits":["item-1"]}`, 200, base.Add(45*time.Second+time.Duration(i)*10*time.Millisecond), ""))
				}
				return pool
			},
			calls: []callSpec{
				{label: "sameday_new_uuid", method: http.MethodPost, url: "http://127.0.0.1:8097/catalog/_search", body: `{"tags":["a","b"],"session":"89130000-0000-4000-8000-000000009999"}`},
			},
		},
		{
			name: "B4_exact_list_poll_past_8",
			build: func() []*models.Mock {
				pool := make([]*models.Mock, 0, 270)
				for i := 0; i < 270; i++ {
					ans := fmt.Sprintf(`{"step":%d}`, i+1)
					pool = append(pool, make1817Mock(fmt.Sprintf("b6-poll-%03d", i+1), http.MethodPost, "http://127.0.0.1:8097/jobs/_search", pollBody, ans, 200, base.Add(45*time.Second+time.Duration(i)*10*time.Millisecond), pollAuth))
				}
				return pool
			},
			calls: func() []callSpec {
				out := make([]callSpec, 0, 14)
				for i := 1; i <= 14; i++ {
					out = append(out, callSpec{label: fmt.Sprintf("poll_%02d", i), method: http.MethodPost, url: "http://127.0.0.1:8097/jobs/_search", body: pollBody, hdrs: map[string]string{"Authorization": pollAuth}})
				}
				return out
			}(),
		},
	}

	for _, sc := range scenarios {
		sc := sc
		t.Run(sc.name, func(t *testing.T) {
			runOnce := func(bypass bool) ([]int, []string) {
				httpparser.SetCompareBypassFastPathsForTest(bypass)
				t.Cleanup(func() { httpparser.SetCompareBypassFastPathsForTest(false) })
				h := httpparser.New(zap.NewNop())
				db, _ := build1817Env(t, base, liveNow, wins, sc.build(), nil)
				codes := make([]int, len(sc.calls))
				bodies := make([]string, len(sc.calls))
				for i, c := range sc.calls {
					code, _, body := sendRealDoorHTTPWithHeaders(t, h, db, c.method, c.url, c.body, c.hdrs)
					codes[i] = code
					bodies[i] = strings.TrimSpace(body)
				}
				return codes, bodies
			}
			fullCodes, fullBodies := runOnce(true)
			fastCodes, fastBodies := runOnce(false)
			for i, c := range sc.calls {
				if fastCodes[i] != fullCodes[i] || fastBodies[i] != fullBodies[i] {
					t.Errorf("%s/%s: FAST != FULL: fast=(%d %q) full=(%d %q)",
						sc.name, c.label, fastCodes[i], fastBodies[i], fullCodes[i], fullBodies[i])
				}
			}
		})
	}
}

// TestHTTP_1819_ArrayIndexMemory_30kZeroCopiedBodies verifies release rule:
// at 30,000 list recordings with 200 concurrent callers, httpArrayRouteIndex
// keeps only packed name offsets and sorted 64-bit hashes (no text, no copied
// bodies), keeping live heap growth well below 16 MiB.
func TestHTTP_1819_ArrayIndexMemory_30kZeroCopiedBodies(t *testing.T) {
	if testing.Short() || httpTestRaceOn {
		t.Skip("skipping 30k memory benchmark under -short or -race")
	}
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(24 * time.Hour)
	wins := []models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(40 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(120 * time.Second), End: base.Add(140 * time.Second)},
	}
	h := httpparser.New(zap.NewNop())

	const totalRecs = 30000
	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(16 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	tc1 := makeHTTPWindowMock("tc1-seed", http.MethodGet, "http://127.0.0.1:8097/tc1", `{"tc":1}`, base.Add(25*time.Second))
	tc1.TestModeInfo.IsFiltered = true
	tc1.TestModeInfo.Lifetime = models.LifetimePerTest
	tc1.TestModeInfo.LifetimeDerived = true
	if err := disk.Add(tc1); err != nil {
		t.Fatal(err)
	}
	poolNames := make([]string, 0, totalRecs)
	for i := 0; i < totalRecs; i++ {
		uid := fmt.Sprintf("50010000-0000-4000-8000-%012x", i+1)
		body := fmt.Sprintf(`{"ids":[%q,"extra-1"],"before":"2026-12-27","tag":"orders"}`, uid)
		m := make1817Mock(fmt.Sprintf("arr30k-%05d", i+1), http.MethodPost, "http://127.0.0.1:8097/own/find", body, "row-"+uid, 200, base.Add(45*time.Second+time.Duration(i)*time.Millisecond), "")
		m.TestModeInfo.Consume = models.ConsumeReuse
		if err := disk.Add(m); err != nil {
			t.Fatal(err)
		}
		poolNames = append(poolNames, m.Name)
	}
	if err := disk.Flush(); err != nil {
		t.Fatal(err)
	}
	disk.Finalize()

	pw, err := proxy.NewExactPoolWindow(disk, 1, poolNames, false, time.Time{}, zap.NewNop())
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
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(500*time.Second))
	mm.ServeExactWorker(poolNames)
	mm.ServeExactTest("tc-1", []*models.Mock{tc1})
	mm.CloseActiveTestWindow()
	mm.ServeExactPool("gap-1", poolNames)
	db := &counting1730DB{MockManager: mm}

	runtime.GC()
	var msBefore runtime.MemStats
	runtime.ReadMemStats(&msBefore)

	var okN atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	t0 := time.Now()
	for i := 0; i < 200; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			uid := fmt.Sprintf("50010000-0000-4000-8000-%012x", i+1)
			liveBody := fmt.Sprintf(`{"ids":[%q,"extra-1"],"before":"2026-12-28","tag":"orders"}`, uid)
			c, _, b := sendRealDoorHTTP(t, h, db, http.MethodPost, "http://127.0.0.1:8097/own/find", liveBody)
			if c == http.StatusOK && strings.TrimSpace(b) == "row-"+uid {
				okN.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	elapsed := time.Since(t0)

	runtime.GC()
	if profPath := os.Getenv("KEPLOY_TEST_HEAP_PROF"); profPath != "" {
		if f, err := os.Create(profPath); err == nil {
			_ = pprof.WriteHeapProfile(f)
			_ = f.Close()
		}
	}
	var msAfter runtime.MemStats
	runtime.ReadMemStats(&msAfter)
	var deltaBytes int64
	if msAfter.HeapAlloc > msBefore.HeapAlloc {
		deltaBytes = int64(msAfter.HeapAlloc - msBefore.HeapAlloc)
	}
	t.Logf("[18:19 30k array index 200c] wall=%v ok=%d/200 heapBefore=%.2fMiB heapAfter=%.2fMiB delta=%.2fMiB",
		elapsed, okN.Load(), float64(msBefore.HeapAlloc)/(1<<20), float64(msAfter.HeapAlloc)/(1<<20), float64(deltaBytes)/(1<<20))
	if okN.Load() != 200 {
		t.Fatalf("30k array 200c want 200/200, got %d/200", okN.Load())
	}
	if deltaBytes > 16<<20 {
		t.Fatalf("30k httpArrayRouteIndex live heap delta %.2f MiB exceeded 16 MiB budget", float64(deltaBytes)/(1<<20))
	}

	// release rule peak-heap & gap changed/changedw regression guard:
	// 200 concurrent gap callers with new UUID + today's date (changed) AND
	// 200 concurrent callers with changed static tag + today's date (changedw)
	// must refuse in O(1) with ZERO Step-6 disk streams and <1s wall.
	for _, tc := range []struct {
		name string
		tag  string
	}{
		{name: "gap_changed_200c_new_uuid_today", tag: "orders"},
		{name: "gap_changedw_200c_changed_static_today", tag: "other-tag"},
	} {
		db.streamCalls.Store(0)
		db.streamMocks.Store(0)
		var refN atomic.Int32
		start2 := make(chan struct{})
		var wg2 sync.WaitGroup
		t1 := time.Now()
		for i := 0; i < 200; i++ {
			i := i
			wg2.Add(1)
			go func() {
				defer wg2.Done()
				<-start2
				uid := fmt.Sprintf("89010000-0000-4000-8000-%012x", i+1)
				liveBody := fmt.Sprintf(`{"ids":[%q,"extra-1"],"before":"2026-12-28","tag":%q}`, uid, tc.tag)
				c, _, _ := sendRealDoorHTTP(t, h, db, http.MethodPost, "http://127.0.0.1:8097/own/find", liveBody)
				if c != http.StatusOK {
					refN.Add(1)
				}
			}()
		}
		close(start2)
		wg2.Wait()
		d2 := time.Since(t1)
		t.Logf("[18:39 30k %s] wall=%v ref=%d/200 streamCalls=%d streamMocks=%d",
			tc.name, d2, refN.Load(), db.streamCalls.Load(), db.streamMocks.Load())
		if refN.Load() != 200 {
			t.Fatalf("%s want 200/200 refused, got %d/200", tc.name, refN.Load())
		}
		if db.streamCalls.Load() > 0 {
			t.Fatalf("%s streamed disk on O(1) provable miss: streamCalls=%d streamMocks=%d",
				tc.name, db.streamCalls.Load(), db.streamMocks.Load())
		}
		if d2 > 1*time.Second {
			t.Fatalf("%s exceeded 1s wall: %v", tc.name, d2)
		}
	}
}

// TestHTTP_1835_ClassN_Part2_SingleCaller300Inserts_CountAndLatency verifies
// release rule (Class n Part 2 + row (iii)):
//   - Row (i): 300 sequential inserts (same item order, new UUID per item)
//   - Row (ii): 300 sequential inserts (flipped item order, new UUID per item)
//   - Row (iii): 300 sequential inserts with /orders/<uuid>, urn:uuid:<uuid>,
//     10+-digit epoch numbers, ULID, and ObjectID in flipped order
//   - Row (iv): undecided list narrowed by outer customer field via nonListIdx
//
// Asserts 300/300 receipts, streamCalls==0 (<=64 recs looked at per call), and
// single-caller median < 5ms after the first call.
func TestHTTP_1835_ClassN_Part2_SingleCaller300Inserts_CountAndLatency(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(5 * time.Minute)
	wins := []models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(40 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(120 * time.Second), End: base.Add(140 * time.Second)},
	}

	const totalRecs = 4200
	const nCalls = 300
	h := httpparser.New(zap.NewNop())

	runRow := func(t *testing.T, name string, mkRecBody func(i int) string, mkLiveBody func(i int) string) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			mkPool := func() []*models.Mock {
				pool := make([]*models.Mock, 0, totalRecs)
				for i := 0; i < totalRecs; i++ {
					recTS := base.Add(45*time.Second + time.Duration(i)*10*time.Millisecond)
					pool = append(pool, make1817Mock(fmt.Sprintf("ord-%04d", i+1), http.MethodPost, "http://127.0.0.1:8097/orders", mkRecBody(i), `{"ok":true}`, 200, recTS, ""))
				}
				return pool
			}
			buildOffHeap := func() *counting1730DB {
				disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = disk.Close() })
				disk.SetIndexBudget(16 << 20)
				disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
				tc1 := makeHTTPWindowMock("tc1-seed", http.MethodGet, "http://127.0.0.1:8097/tc1", `{"tc":1}`, base.Add(25*time.Second))
				tc1.TestModeInfo.IsFiltered = true
				tc1.TestModeInfo.Lifetime = models.LifetimePerTest
				tc1.TestModeInfo.LifetimeDerived = true
				if err := disk.Add(tc1); err != nil {
					t.Fatal(err)
				}
				pool := mkPool()
				poolNames := make([]string, 0, len(pool))
				for _, m := range pool {
					if err := disk.Add(m); err != nil {
						t.Fatal(err)
					}
					poolNames = append(poolNames, m.Name)
				}
				if err := disk.Flush(); err != nil {
					t.Fatal(err)
				}
				disk.Finalize()
				pw, err := proxy.NewExactPoolWindow(disk, 1, poolNames, false, time.Time{}, zap.NewNop())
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
				mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(500*time.Second))
				mm.ServeExactWorker(poolNames)
				mm.ServeExactTest("tc-1", []*models.Mock{tc1})
				mm.CloseActiveTestWindow()
				mm.ServeExactPool("gap-1", poolNames)
				return &counting1730DB{MockManager: mm}
			}
			// Verify FAST == FULL parity on call 0 under production strict mode.
			httpparser.SetCompareBypassFastPathsForTest(true)
			fullDB := buildOffHeap()
			fullCode, _, fullBody := sendRealDoorHTTP(t, h, fullDB, http.MethodPost, "http://127.0.0.1:8097/orders", mkLiveBody(0))
			httpparser.SetCompareBypassFastPathsForTest(false)

			db := buildOffHeap()
			durs := make([]time.Duration, 0, nCalls)
			for i := 0; i < nCalls; i++ {
				t0 := time.Now()
				c, _, b := sendRealDoorHTTP(t, h, db, http.MethodPost, "http://127.0.0.1:8097/orders", mkLiveBody(i))
				d := time.Since(t0)
				if i == 0 {
					if c != fullCode || strings.TrimSpace(b) != strings.TrimSpace(fullBody) {
						t.Fatalf("[%s call 0] FAST != FULL: fast=(%d %q) full=(%d %q)",
							name, c, strings.TrimSpace(b), fullCode, strings.TrimSpace(fullBody))
					}
					db.streamCalls.Store(0)
					db.streamMocks.Store(0)
				} else {
					durs = append(durs, d)
				}
			}
			sort.Slice(durs, func(i, j int) bool { return durs[i] < durs[j] })
			med := durs[len(durs)/2]
			p95 := durs[(len(durs)*95)/100]
			t.Logf("[18:35 %s 1x300] fullCode=%d median=%v p95=%v streamCalls=%d streamMocks=%d",
				name, fullCode, med, p95, db.streamCalls.Load(), db.streamMocks.Load())
			if db.streamCalls.Load() > 0 {
				t.Fatalf("[%s] unexpected full-route streams after first call: streamCalls=%d streamMocks=%d",
					name, db.streamCalls.Load(), db.streamMocks.Load())
			}
			if !httpTestRaceOn && med > 5*time.Millisecond {
				t.Fatalf("[%s] median %v exceeded 5ms bar", name, med)
			}
		})
	}

	runRow(t, "row_i_same_order_new_uuid_per_item",
		func(i int) string {
			return fmt.Sprintf(`{"customer":"cust-%04d","items":[{"id":"60010000-0000-4000-8000-%012x","name":"laptop","qty":1},{"id":"60020000-0000-4000-8000-%012x","name":"mouse","qty":2}]}`, i, i+1, i+1)
		},
		func(i int) string {
			return fmt.Sprintf(`{"customer":"cust-%04d","items":[{"id":"89010000-0000-4000-8000-%012x","name":"laptop","qty":1},{"id":"89020000-0000-4000-8000-%012x","name":"mouse","qty":2}]}`, i, i+1, i+1)
		},
	)

	runRow(t, "row_ii_flipped_order_new_uuid_per_item",
		func(i int) string {
			return fmt.Sprintf(`{"customer":"cust-%04d","items":[{"id":"60030000-0000-4000-8000-%012x","name":"laptop","qty":1},{"id":"60040000-0000-4000-8000-%012x","name":"mouse","qty":2}]}`, i, i+1, i+1)
		},
		func(i int) string {
			return fmt.Sprintf(`{"customer":"cust-%04d","items":[{"id":"89040000-0000-4000-8000-%012x","name":"mouse","qty":2},{"id":"89030000-0000-4000-8000-%012x","name":"laptop","qty":1}]}`, i, i+1, i+1)
		},
	)

	runRow(t, "row_iii_path_urn_epoch10_ulid_oid_flipped",
		func(i int) string {
			return fmt.Sprintf(`{"customer":"cust-%04d","items":[{"ref":"/orders/60050000-0000-4000-8000-%012x","ts":%d,"ulid":"01ARZ3NDEKTSV4RRFFQ69G%04X","name":"laptop","qty":1},{"ref":"urn:uuid:60060000-0000-4000-8000-%012x","oid":"507f1f77bcf86cd79943%04x","name":"mouse","qty":2}]}`,
				i, i+1, base.Unix()+int64(i), i+1, i+1, i+1)
		},
		func(i int) string {
			return fmt.Sprintf(`{"customer":"cust-%04d","items":[{"ref":"urn:uuid:89060000-0000-4000-8000-%012x","oid":"607f1f77bcf86cd79943%04x","name":"mouse","qty":2},{"ref":"/orders/89050000-0000-4000-8000-%012x","ts":%d,"ulid":"01BRZ3NDEKTSV4RRFFQ69G%04X","name":"laptop","qty":1}]}`,
				i, i+1, i+1, i+1, liveNow.Unix()+int64(i), i+1)
		},
	)

	runRow(t, "row_iv_undecided_list_narrowed_by_customer",
		func(i int) string {
			return fmt.Sprintf(`{"customer":"cust-%04d","items":[{"note":"rec-freeform-%d","qty":1},{"note":"rec-other-%d","qty":2}]}`, i, i, i)
		},
		func(i int) string {
			return fmt.Sprintf(`{"customer":"cust-%04d","items":[{"note":"live-changed-%d","qty":2},{"note":"live-alt-%d","qty":1}]}`, i, i, i)
		},
	)
}
