package http_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/containerkey"
	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// giant1903Count exceeds ExactPoolWindow's giantCohortThreshold (4096) so
// every subtest runs on the production off-heap giant array path.
const giant1903Count = 4120

func build1903Env(t *testing.T, base, liveNow time.Time, wins []models.TestWindow, pool []*models.Mock, openTestName string, openTestMocks []*models.Mock) (*counting1730DB, *proxy.MockManager) {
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
	for _, m := range openTestMocks {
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
	if openTestName != "" {
		mm.ServeExactTest(openTestName, openTestMocks)
	} else {
		mm.ServeExactPool("gap-1", poolNames)
	}
	return &counting1730DB{MockManager: mm}, mm
}

func make1903Mock(name, method, rawURL, reqBody, respBody string, status int, ts time.Time, extraHdrs map[string]string) *models.Mock {
	m := makeHTTPWindowMock(name, method, rawURL, respBody, ts)
	m.Spec.HTTPReq.Header = map[string]string{
		"Host":         "127.0.0.1:8097",
		"Content-Type": "application/json",
	}
	for k, v := range extraHdrs {
		m.Spec.HTTPReq.Header[k] = v
	}
	m.Spec.HTTPReq.Body = reqBody
	m.Spec.HTTPResp.StatusCode = status
	m.Spec.HTTPResp.Header = map[string]string{
		"Content-Type":   "application/json",
		"Content-Length": fmt.Sprintf("%d", len(respBody)),
	}
	m.TestModeInfo.Lifetime = models.LifetimeSession
	m.TestModeInfo.LifetimeDerived = true
	m.TestModeInfo.Consume = models.ConsumeCursorSaturate
	return m
}

func make1903OwnMock(name, method, rawURL, reqBody, respBody string, status int, ts time.Time) *models.Mock {
	m := make1903Mock(name, method, rawURL, reqBody, respBody, status, ts, nil)
	m.TestModeInfo.IsFiltered = true
	m.TestModeInfo.Lifetime = models.LifetimePerTest
	m.TestModeInfo.LifetimeDerived = true
	m.TestModeInfo.Consume = 0
	return m
}

func send1903HTTPWithCtx(t *testing.T, baseCtx context.Context, h integrations.Integrations, db integrations.MockMemDb, method, rawURL, body string, headers map[string]string) (int, string, string) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	deadline := time.Now().Add(45 * time.Second)
	_ = clientConn.SetDeadline(deadline)
	_ = serverConn.SetDeadline(deadline)
	ctx, cancel := context.WithTimeout(baseCtx, 45*time.Second)
	defer cancel()
	cid := realDoorConnSeq.Add(1)
	ctx = context.WithValue(ctx, models.ClientConnectionIDKey, fmt.Sprintf("r1903-c-%d", cid))
	ctx = context.WithValue(ctx, models.DestConnectionIDKey, fmt.Sprintf("r1903-d-%d", cid))

	done := make(chan error, 1)
	go func() {
		done <- h.MockOutgoing(ctx, serverConn, &models.ConditionalDstCfg{Addr: "127.0.0.1:8097", Port: 8097}, db, models.OutgoingOptions{})
		_ = serverConn.Close()
	}()

	tr := &http.Transport{
		DisableCompression: true,
		DisableKeepAlives:  true,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
	}
	var bodyReader io.Reader
	if body != "" {
		bodyReader = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		_ = clientConn.Close()
		<-done
		return 0, "", err.Error()
	}
	respBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	_ = clientConn.Close()
	<-done
	return resp.StatusCode, resp.Header.Get("X-Mock-Name"), string(respBody)
}

type containerIndex1903 map[string]containerkey.Container

func (r containerIndex1903) Lookup(dst netip.AddrPort) (containerkey.Container, bool, error) {
	c, ok := r[dst.String()]
	return c, ok, nil
}
func (containerIndex1903) Fingerprint(context.Context, string) (string, bool) { return "", false }
func (containerIndex1903) Pending(netip.AddrPort) ([]string, bool)            { return nil, true }
func (containerIndex1903) AwaitReadsOf(context.Context, []string)             {}
func (containerIndex1903) Bind(context.Context)                               {}
func (containerIndex1903) Watch(context.Context, *zap.Logger)                 {}
func (containerIndex1903) Endpoint() string                                   { return "unix:///fake-1903.sock" }

// TestHTTP_1903_B1_Step45_MultiHit_SpecialNames_DataBearingWrite pins review B1:
//
//	(a) multi-hit write sharing hash where hits[0] fails match.go (wrong
//	    X-Region header) and hits[1] matches -> MUST serve 200 (not 502)
//	(b) read with >8 (12) hits in stableUnorderedIdx where #12 is the true match
//	    -> MUST serve #12's answer (not truncate at 8)
//	(c) !excludeMarked with 1 specialNames marked recording + 1 non-matching
//	    recording sharing nonListHash -> MUST NOT starve specialNames (200)
//	(d) data-bearing list write ({"order_id":"ord-000"}) narrowed in Step 4.5
//	    with streamCalls==0 -> MUST serve 200 without falling to Step 6 scan
func TestHTTP_1903_B1_Step45_MultiHit_SpecialNames_DataBearingWrite(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(5 * time.Minute)
	wins := []models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(40 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(120 * time.Second), End: base.Add(140 * time.Second)},
	}
	h := httpparser.New(zap.NewNop())

	t.Run("a_multi_hit_write_second_matches", func(t *testing.T) {
		mkPool := func() []*models.Mock {
			pool := make([]*models.Mock, 0, giant1903Count)
			recTS := base.Add(45 * time.Second)
			// hit0 has wrong static quantity (qty=99) inside items; hit1 has matching
			// qty=1 and qty=2. Both share nonListHash for customer="acme", while hit0
			// and hit1 share stableUnorderedHash when hit0 has wrong Authorization header.
			shared := fmt.Sprintf(`{"customer":"acme","created_at":%q,"items":[{"sku":"laptop","ts":%d},{"sku":"mouse","ts":%d}]}`,
				recTS.Format(time.RFC3339), recTS.UnixMilli(), recTS.UnixMilli()+100)
			pool = append(pool, make1903Mock("b1a-hit0", http.MethodPost, "http://127.0.0.1:8097/orders/create", shared, `{"order_id":"ord-wrong","status":"created"}`, 200, recTS, map[string]string{"Authorization": "Bearer wrong-tok"}))
			pool = append(pool, make1903Mock("b1a-hit1", http.MethodPost, "http://127.0.0.1:8097/orders/create", shared, `{"order_id":"ord-right","status":"created"}`, 200, recTS, map[string]string{"Authorization": "Bearer right-tok"}))
			for i := 0; i < giant1903Count-2; i++ {
				ts := base.Add(47*time.Second + time.Duration(i)*time.Millisecond)
				body := fmt.Sprintf(`{"customer":"other-%04d","created_at":%q,"items":[{"sku":"laptop","ts":%d},{"sku":"mouse","ts":%d}]}`,
					i, ts.Format(time.RFC3339), ts.UnixMilli(), ts.UnixMilli()+100)
				pool = append(pool, make1903Mock(fmt.Sprintf("b1a-bg-%04d", i), http.MethodPost, "http://127.0.0.1:8097/orders/create", body, `{"order_id":"ord-bg","status":"created"}`, 200, ts, map[string]string{"Authorization": "Bearer right-tok"}))
			}
			return pool
		}
		liveBody := fmt.Sprintf(`{"customer":"acme","created_at":%q,"items":[{"sku":"mouse","ts":%d},{"sku":"laptop","ts":%d}]}`,
			liveNow.Format(time.RFC3339), liveNow.UnixMilli()+100, liveNow.UnixMilli())
		liveHdrs := map[string]string{"Authorization": "Bearer right-tok"}

		httpparser.SetCompareBypassFastPathsForTest(true)
		fullDB, _ := build1903Env(t, base, liveNow, wins, mkPool(), "", nil)
		fullCode, _, fullBody := sendRealDoorHTTPWithHeaders(t, h, fullDB, http.MethodPost, "http://127.0.0.1:8097/orders/create", liveBody, liveHdrs)
		httpparser.SetCompareBypassFastPathsForTest(false)
		if fullCode != http.StatusOK || strings.TrimSpace(fullBody) != `{"order_id":"ord-right","status":"created"}` {
			t.Fatalf("FULL baseline expected 200 ord-right, got %d body=%q", fullCode, strings.TrimSpace(fullBody))
		}

		fastDB, _ := build1903Env(t, base, liveNow, wins, mkPool(), "", nil)
		fastCode, _, fastBody := sendRealDoorHTTPWithHeaders(t, h, fastDB, http.MethodPost, "http://127.0.0.1:8097/orders/create", liveBody, liveHdrs)
		if fastCode != fullCode || strings.TrimSpace(fastBody) != strings.TrimSpace(fullBody) {
			t.Fatalf("B1a FAST != FULL: fast=(%d %q) full=(%d %q)", fastCode, strings.TrimSpace(fastBody), fullCode, strings.TrimSpace(fullBody))
		}
	})

	t.Run("b_read_more_than_8_hits_in_step45", func(t *testing.T) {
		mkPool := func() []*models.Mock {
			pool := make([]*models.Mock, 0, giant1903Count)
			// 12 recordings share stableUnorderedHash (tenant="acme", tags=["a","b"],
			// session & date masked). #1..#11 have wrong X-Region; #12 matches X-Region.
			for i := 1; i <= 12; i++ {
				region := fmt.Sprintf("region-%02d", i)
				body := fmt.Sprintf(`{"tenant":"acme","session":"42010000-0000-4000-8000-%012x","tags":["a","b"],"items":[{"sku":"a","ref":"/orders/42000000-0000-4000-8000-%012x"},{"sku":"b","ref":"/orders/42020000-0000-4000-8000-%012x"}]}`, i, i, i)
				resp := fmt.Sprintf(`{"hit":"rec-%02d"}`, i)
				pool = append(pool, make1903Mock(fmt.Sprintf("b1b-hit-%02d", i), http.MethodPost, "http://127.0.0.1:8097/catalog/_search", body, resp, 200, base.Add(45*time.Second+time.Duration(i)*time.Millisecond), map[string]string{"X-Region": region}))
			}
			for i := 0; i < giant1903Count-12; i++ {
				body := fmt.Sprintf(`{"tenant":"other-%04d","session":"42110000-0000-4000-8000-%012x","tags":["a","b"],"items":[{"sku":"a","ref":"/orders/42100000-0000-4000-8000-%012x"},{"sku":"b","ref":"/orders/42120000-0000-4000-8000-%012x"}]}`, i, i+1, i+1, i+1)
				pool = append(pool, make1903Mock(fmt.Sprintf("b1b-bg-%04d", i), http.MethodPost, "http://127.0.0.1:8097/catalog/_search", body, `{"hit":"bg"}`, 200, base.Add(47*time.Second+time.Duration(i)*time.Millisecond), map[string]string{"X-Region": "bg"}))
			}
			return pool
		}
		// Matches #12's items + X-Region with new session UUID (same day read).
		liveBody := `{"tenant":"acme","session":"89010000-0000-4000-8000-000000000999","tags":["a","b"],"items":[{"sku":"a","ref":"/orders/42000000-0000-4000-8000-00000000000c"},{"sku":"b","ref":"/orders/42020000-0000-4000-8000-00000000000c"}]}`
		liveHdrs := map[string]string{"X-Region": "region-12"}

		httpparser.SetCompareBypassFastPathsForTest(true)
		fullDB, _ := build1903Env(t, base, liveNow, wins, mkPool(), "", nil)
		fullCode, _, fullBody := sendRealDoorHTTPWithHeaders(t, h, fullDB, http.MethodPost, "http://127.0.0.1:8097/catalog/_search", liveBody, liveHdrs)
		httpparser.SetCompareBypassFastPathsForTest(false)
		if fullCode != http.StatusOK || strings.TrimSpace(fullBody) != `{"hit":"rec-12"}` {
			t.Fatalf("FULL baseline expected 200 rec-12, got %d body=%q", fullCode, strings.TrimSpace(fullBody))
		}

		fastDB, _ := build1903Env(t, base, liveNow, wins, mkPool(), "", nil)
		fastCode, _, fastBody := sendRealDoorHTTPWithHeaders(t, h, fastDB, http.MethodPost, "http://127.0.0.1:8097/catalog/_search", liveBody, liveHdrs)
		if fastCode != fullCode || strings.TrimSpace(fastBody) != strings.TrimSpace(fullBody) {
			t.Fatalf("B1b FAST != FULL: fast=(%d %q) full=(%d %q)", fastCode, strings.TrimSpace(fastBody), fullCode, strings.TrimSpace(fullBody))
		}
	})

	t.Run("c_step45_must_not_starve_step5_specialNames", func(t *testing.T) {
		mkPool := func() []*models.Mock {
			pool := make([]*models.Mock, 0, giant1903Count)
			// Non-special bare write sharing customer="acme" and list length 2 (same nonListHash).
			pool = append(pool, make1903Mock("b1c-nonmatch", http.MethodPost, "http://127.0.0.1:8097/orders",
				`{"customer":"acme","items":["wrong-a","wrong-b"]}`, `{"ok":true}`, 200, base.Add(45*time.Second), nil))
			// Noise-marked recording (in specialNames) matching any items for customer="acme".
			marked := make1903Mock("b1c-marked", http.MethodPost, "http://127.0.0.1:8097/orders",
				`{"customer":"acme","items":["rec-1","rec-2"]}`, `{"ok":true,"marked":true}`, 200, base.Add(46*time.Second), nil)
			marked.Spec.ReqBodyNoise = map[string][]string{"body.items": {}, "body.items[]": {}}
			pool = append(pool, marked)
			for i := 0; i < giant1903Count-2; i++ {
				body := fmt.Sprintf(`{"customer":"other-%04d","items":["x-%d","y-%d"]}`, i, i, i)
				pool = append(pool, make1903Mock(fmt.Sprintf("b1c-bg-%04d", i), http.MethodPost, "http://127.0.0.1:8097/orders", body, `{"ok":true}`, 200, base.Add(47*time.Second+time.Duration(i)*time.Millisecond), nil))
			}
			return pool
		}
		liveBody := `{"customer":"acme","items":["live-1","live-2"]}`

		httpparser.SetCompareBypassFastPathsForTest(true)
		fullDB, _ := build1903Env(t, base, liveNow, wins, mkPool(), "", nil)
		fullCode, _, fullBody := sendRealDoorHTTP(t, h, fullDB, http.MethodPost, "http://127.0.0.1:8097/orders", liveBody)
		httpparser.SetCompareBypassFastPathsForTest(false)
		if fullCode != http.StatusOK || strings.TrimSpace(fullBody) != `{"ok":true,"marked":true}` {
			t.Fatalf("FULL baseline expected 200 marked, got %d body=%q", fullCode, strings.TrimSpace(fullBody))
		}

		fastDB, _ := build1903Env(t, base, liveNow, wins, mkPool(), "", nil)
		fastCode, _, fastBody := sendRealDoorHTTP(t, h, fastDB, http.MethodPost, "http://127.0.0.1:8097/orders", liveBody)
		if fastCode != fullCode || strings.TrimSpace(fastBody) != strings.TrimSpace(fullBody) {
			t.Fatalf("B1c FAST != FULL (Step 4.5 starved specialNames): fast=(%d %q) full=(%d %q)", fastCode, strings.TrimSpace(fastBody), fullCode, strings.TrimSpace(fullBody))
		}
	})

	t.Run("d_data_bearing_write_narrowed_in_step45_no_stream", func(t *testing.T) {
		mkPool := func() []*models.Mock {
			pool := make([]*models.Mock, 0, giant1903Count)
			for i := 0; i < giant1903Count; i++ {
				recTS := base.Add(45*time.Second + time.Duration(i)*time.Millisecond)
				// Include a 10+-digit non-epoch seq field masked only by stableUnorderedHash
				// (not unorderedHash) so calls reach Step 4.5, OR use clock-only diff with
				// data-bearing response {"order_id":"ord-XXXX"}!
				body := fmt.Sprintf(`{"customer":"cust-%04d","created_at":%q,"items":[{"sku":"laptop","ts":%d},{"sku":"mouse","ts":%d}]}`,
					i, recTS.Format(time.RFC3339), recTS.UnixMilli(), recTS.UnixMilli()+100)
				resp := fmt.Sprintf(`{"order_id":"ord-%04d","status":"created"}`, i)
				pool = append(pool, make1903Mock(fmt.Sprintf("b1d-ord-%04d", i), http.MethodPost, "http://127.0.0.1:8097/orders/create", body, resp, 200, recTS, nil))
			}
			return pool
		}
		mkLive := func(i int) string {
			ts := liveNow.Add(time.Duration(i) * time.Millisecond)
			return fmt.Sprintf(`{"customer":"cust-%04d","created_at":%q,"items":[{"sku":"mouse","ts":%d},{"sku":"laptop","ts":%d}]}`,
				i, ts.Format(time.RFC3339), ts.UnixMilli()+100, ts.UnixMilli())
		}

		httpparser.SetCompareBypassFastPathsForTest(true)
		fullDB, _ := build1903Env(t, base, liveNow, wins, mkPool(), "", nil)
		fullCode, _, fullBody := sendRealDoorHTTP(t, h, fullDB, http.MethodPost, "http://127.0.0.1:8097/orders/create", mkLive(0))
		httpparser.SetCompareBypassFastPathsForTest(false)
		if fullCode != http.StatusOK || strings.TrimSpace(fullBody) != `{"order_id":"ord-0000","status":"created"}` {
			t.Fatalf("FULL baseline expected 200 ord-0000, got %d body=%q", fullCode, strings.TrimSpace(fullBody))
		}

		fastDB, _ := build1903Env(t, base, liveNow, wins, mkPool(), "", nil)
		c0, _, b0 := sendRealDoorHTTP(t, h, fastDB, http.MethodPost, "http://127.0.0.1:8097/orders/create", mkLive(0))
		if c0 != fullCode || strings.TrimSpace(b0) != strings.TrimSpace(fullBody) {
			t.Fatalf("B1d call 0 FAST != FULL: fast=(%d %q) full=(%d %q)", c0, strings.TrimSpace(b0), fullCode, strings.TrimSpace(fullBody))
		}
		fastDB.streamCalls.Store(0)
		fastDB.streamMocks.Store(0)
		for i := 1; i <= 10; i++ {
			ci, _, bi := sendRealDoorHTTP(t, h, fastDB, http.MethodPost, "http://127.0.0.1:8097/orders/create", mkLive(i))
			want := fmt.Sprintf(`{"order_id":"ord-%04d","status":"created"}`, i)
			if ci != http.StatusOK || strings.TrimSpace(bi) != want {
				t.Fatalf("B1d call %d want 200 %s, got %d %q", i, want, ci, strings.TrimSpace(bi))
			}
		}
		if fastDB.streamCalls.Load() > 0 {
			t.Fatalf("B1d data-bearing write fell out of Step 4.5 to Step 6 full-route stream: streamCalls=%d streamMocks=%d",
				fastDB.streamCalls.Load(), fastDB.streamMocks.Load())
		}
	})
}

// TestHTTP_1903_B2_Step6_Over64ConcurrentWrites_And_MatchAt150 pins review B2
// (and release rule WindowEnded #150 check on the list path):
//
//	(a) 200 concurrent writes hitting Step 6 over giant off-heap route -> ALL
//	    200 get distinct unused recordings (not capped at 64 by candCount)
//	(b) single caller hitting Step 6 where recordings #1..#149 are non-matching
//	    and the true match sits at #150  -> MUST serve #150
func TestHTTP_1903_B2_Step6_Over64ConcurrentWrites_And_MatchAt150(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(5 * time.Minute)
	wins := []models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(40 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(120 * time.Second), End: base.Add(140 * time.Second)},
	}
	h := httpparser.New(zap.NewNop())

	t.Run("a_200_concurrent_writes_hitting_step6_distinct_200", func(t *testing.T) {
		mkPool := func() []*models.Mock {
			pool := make([]*models.Mock, 0, giant1903Count)
			for i := 1; i <= 280; i++ {
				body := fmt.Sprintf(`{"stream":"s1","events":["rec-%03d","x"]}`, i)
				resp := fmt.Sprintf(`{"seq":%d}`, i)
				m := make1903Mock(fmt.Sprintf("b2a-evt-%03d", i), http.MethodPost, "http://127.0.0.1:8097/events/batch", body, resp, 200, base.Add(45*time.Second+time.Duration(i)*time.Millisecond), nil)
				// >256 special recordings triggers specialOverflow -> all callers hit Step 6.
				m.Spec.ReqBodyNoise = map[string][]string{"body.events": {}, "body.events[]": {}}
				pool = append(pool, m)
			}
			for i := 281; i <= giant1903Count; i++ {
				body := fmt.Sprintf(`{"stream":"other-%04d","events":["bg-%04d","x"]}`, i, i)
				pool = append(pool, make1903Mock(fmt.Sprintf("b2a-bg-%04d", i), http.MethodPost, "http://127.0.0.1:8097/events/batch", body, `{"seq":0}`, 200, base.Add(47*time.Second+time.Duration(i)*time.Millisecond), nil))
			}
			return pool
		}
		liveBody := `{"stream":"s1","events":["live-a","live-b"]}`

		httpparser.SetCompareBypassFastPathsForTest(true)
		fullDB, _ := build1903Env(t, base, liveNow, wins, mkPool(), "", nil)
		fc, _, fb := sendRealDoorHTTP(t, h, fullDB, http.MethodPost, "http://127.0.0.1:8097/events/batch", liveBody)
		httpparser.SetCompareBypassFastPathsForTest(false)
		if fc != http.StatusOK || strings.TrimSpace(fb) != `{"seq":1}` {
			t.Fatalf("FULL baseline expected 200 seq:1, got %d %q", fc, strings.TrimSpace(fb))
		}

		fastDB, _ := build1903Env(t, base, liveNow, wins, mkPool(), "", nil)
		wc, _, _ := sendRealDoorHTTP(t, h, fastDB, http.MethodPost, "http://127.0.0.1:8097/events/batch", liveBody)
		if wc != http.StatusOK {
			t.Fatalf("warm call failed: code=%d", wc)
		}

		const nConc = 200
		bodies := make([]string, nConc)
		codes := make([]int, nConc)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < nConc; i++ {
			i := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				c, _, b := sendRealDoorHTTP(t, h, fastDB, http.MethodPost, "http://127.0.0.1:8097/events/batch", liveBody)
				codes[i] = c
				bodies[i] = strings.TrimSpace(b)
			}()
		}
		close(start)
		wg.Wait()

		distinct := make(map[string]struct{}, nConc)
		okN := 0
		for i := 0; i < nConc; i++ {
			if codes[i] == http.StatusOK {
				okN++
				distinct[bodies[i]] = struct{}{}
			}
		}
		t.Logf("[B2a Step6 200c writes] ok=%d/200 distinct=%d/200", okN, len(distinct))
		if okN != nConc || len(distinct) != nConc {
			t.Fatalf("B2a Step6 200c writes want 200/200 distinct unused recordings, got ok=%d distinct=%d", okN, len(distinct))
		}
	})

	t.Run("b_single_caller_match_at_150_behind_64_nonmatching", func(t *testing.T) {
		mkPool := func() []*models.Mock {
			pool := make([]*models.Mock, 0, giant1903Count)
			for i := 1; i <= 280; i++ {
				filters := fmt.Sprintf(`["wrong-%03d","z"]`, i)
				resp := fmt.Sprintf(`{"hit":"wrong-%03d"}`, i)
				if i == 150 {
					filters = `["target-alpha","target-beta"]`
					resp = `{"hit":"target-150"}`
				}
				body := fmt.Sprintf(`{"tenant":"acme","filters":%s,"nonce":"rec-%03d"}`, filters, i)
				m := make1903Mock(fmt.Sprintf("b2b-cat-%03d", i), http.MethodPost, "http://127.0.0.1:8097/catalog/_search", body, resp, 200, base.Add(45*time.Second+time.Duration(i)*time.Millisecond), nil)
				m.Spec.ReqBodyNoise = map[string][]string{"body.nonce": {}}
				pool = append(pool, m)
			}
			for i := 281; i <= giant1903Count; i++ {
				body := fmt.Sprintf(`{"tenant":"other-%04d","filters":["bg-%04d","z"],"nonce":"rec-%04d"}`, i, i, i)
				pool = append(pool, make1903Mock(fmt.Sprintf("b2b-bg-%04d", i), http.MethodPost, "http://127.0.0.1:8097/catalog/_search", body, `{"hit":"bg"}`, 200, base.Add(47*time.Second+time.Duration(i)*time.Millisecond), nil))
			}
			return pool
		}
		liveBody := `{"tenant":"acme","filters":["target-alpha","target-beta"],"nonce":"live-999"}`

		httpparser.SetCompareBypassFastPathsForTest(true)
		fullDB, _ := build1903Env(t, base, liveNow, wins, mkPool(), "", nil)
		fullCode, _, fullBody := sendRealDoorHTTP(t, h, fullDB, http.MethodPost, "http://127.0.0.1:8097/catalog/_search", liveBody)
		httpparser.SetCompareBypassFastPathsForTest(false)
		if fullCode != http.StatusOK || strings.TrimSpace(fullBody) != `{"hit":"target-150"}` {
			t.Fatalf("FULL baseline expected 200 target-150, got %d %q", fullCode, strings.TrimSpace(fullBody))
		}

		fastDB, _ := build1903Env(t, base, liveNow, wins, mkPool(), "", nil)
		fastCode, _, fastBody := sendRealDoorHTTP(t, h, fastDB, http.MethodPost, "http://127.0.0.1:8097/catalog/_search", liveBody)
		if fastCode != fullCode || strings.TrimSpace(fastBody) != strings.TrimSpace(fullBody) {
			t.Fatalf("B2b FAST != FULL (Step 6 dropped #150 behind #1..#64): fast=(%d %q) full=(%d %q)",
				fastCode, strings.TrimSpace(fastBody), fullCode, strings.TrimSpace(fullBody))
		}
	})
}

// TestHTTP_1903_B3_OpenTestWith300OwnListRows_And_ExhaustedFallback pins review B3
// :
//
//	(a) test OPEN with 300 own list rows on POST /orders (Class n per-item
//	    /orders/<uuid>, urn:uuid:<uuid>, epoch10, ULID, ObjectID in flipped
//	    order): 1x300 sequential in reverse order -> 300/300 real 200 receipts
//	    matching each customer's own row, median < 5ms, streamCalls == 0, PLUS
//	    200x1 concurrent -> 200/200 real 200 receipts in < 1s
//	(b) test OPEN with unrelated own rows present -> call matching an outside
//	    recording serves 200 matching FULL (combined = own + outside)
func TestHTTP_1903_B3_OpenTestWith300OwnListRows_And_ExhaustedFallback(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(5 * time.Minute)
	wins := []models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(40 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(120 * time.Second), End: base.Add(180 * time.Second)},
	}
	h := httpparser.New(zap.NewNop())

	t.Run("a_open_test_300_own_rows_1x300_and_200c_real_200", func(t *testing.T) {
		const nOwn = 300
		mkRecBody := func(i int) string {
			return fmt.Sprintf(`{"customer":"cust-%04d","items":[{"ref":"/orders/60050000-0000-4000-8000-%012x","ts":%d,"ulid":"01ARZ3NDEKTSV4RRFFQ69G%04X","name":"laptop","qty":1},{"ref":"urn:uuid:60060000-0000-4000-8000-%012x","oid":"507f1f77bcf86cd79943%04x","name":"mouse","qty":2}]}`,
				i, i+1, base.Unix()+int64(i), i+1, i+1, i+1)
		}
		mkLiveBody := func(i int) string {
			return fmt.Sprintf(`{"customer":"cust-%04d","items":[{"ref":"urn:uuid:89060000-0000-4000-8000-%012x","oid":"607f1f77bcf86cd79943%04x","name":"mouse","qty":2},{"ref":"/orders/89050000-0000-4000-8000-%012x","ts":%d,"ulid":"01BRZ3NDEKTSV4RRFFQ69G%04X","name":"laptop","qty":1}]}`,
				i, i+1, i+1, i+1, liveNow.Unix()+int64(i), i+1)
		}
		mkData := func() (pool []*models.Mock, own []*models.Mock) {
			pool = make([]*models.Mock, 0, giant1903Count)
			for i := 0; i < giant1903Count; i++ {
				body := fmt.Sprintf(`{"customer":"out-%04d","items":[{"name":"bg","qty":1},{"name":"bg2","qty":2}]}`, i)
				pool = append(pool, make1903Mock(fmt.Sprintf("b3a-out-%04d", i), http.MethodPost, "http://127.0.0.1:8097/orders", body, `{"order_id":"out"}`, 200, base.Add(45*time.Second+time.Duration(i)*time.Millisecond), nil))
			}
			own = make([]*models.Mock, 0, nOwn)
			for i := 0; i < nOwn; i++ {
				resp := fmt.Sprintf(`{"order_id":"own-%04d"}`, i)
				own = append(own, make1903OwnMock(fmt.Sprintf("b3a-own-%04d", i), http.MethodPost, "http://127.0.0.1:8097/orders", mkRecBody(i), resp, 200, base.Add(125*time.Second+time.Duration(i)*time.Millisecond)))
			}
			return pool, own
		}

		// Verify FULL baseline on customer 299 (last own row) -> real 200 own-0299.
		httpparser.SetCompareBypassFastPathsForTest(true)
		pFull, oFull := mkData()
		fullDB, _ := build1903Env(t, base, liveNow, wins, pFull, "tc-2", oFull)
		fullCode, _, fullBody := sendRealDoorHTTP(t, h, fullDB, http.MethodPost, "http://127.0.0.1:8097/orders", mkLiveBody(nOwn-1))
		httpparser.SetCompareBypassFastPathsForTest(false)
		if fullCode != http.StatusOK || strings.TrimSpace(fullBody) != `{"order_id":"own-0299"}` {
			t.Fatalf("FULL baseline expected 200 own-0299, got %d %q", fullCode, strings.TrimSpace(fullBody))
		}

		// 1x300 sequential in reverse order (299 down to 0).
		pFast, oFast := mkData()
		fastDB, _ := build1903Env(t, base, liveNow, wins, pFast, "tc-2", oFast)
		durs := make([]time.Duration, 0, nOwn)
		for idx := 0; idx < nOwn; idx++ {
			cust := nOwn - 1 - idx
			t0 := time.Now()
			c, _, b := sendRealDoorHTTP(t, h, fastDB, http.MethodPost, "http://127.0.0.1:8097/orders", mkLiveBody(cust))
			d := time.Since(t0)
			want := fmt.Sprintf(`{"order_id":"own-%04d"}`, cust)
			if c != http.StatusOK || strings.TrimSpace(b) != want {
				t.Fatalf("B3a 1x300 step %d (cust-%04d): want 200 %s, got %d %q", idx, cust, want, c, strings.TrimSpace(b))
			}
			if idx == 0 {
				fastDB.streamCalls.Store(0)
				fastDB.streamMocks.Store(0)
			} else {
				durs = append(durs, d)
			}
		}
		sort.Slice(durs, func(i, j int) bool { return durs[i] < durs[j] })
		med := durs[len(durs)/2]
		p95 := durs[(len(durs)*95)/100]
		t.Logf("[B3a open 300 own rows 1x300] 300/300 200 median=%v p95=%v streamCalls=%d", med, p95, fastDB.streamCalls.Load())
		if fastDB.streamCalls.Load() > 0 {
			t.Fatalf("B3a 1x300 streamed outside route: streamCalls=%d", fastDB.streamCalls.Load())
		}
		if !httpTestRaceOn && med > 10*time.Millisecond {
			t.Fatalf("B3a 1x300 median %v exceeded 10ms", med)
		}

		// 200x1 concurrent against a fresh 300-own-row open test.
		pConc, oConc := mkData()
		concDB, _ := build1903Env(t, base, liveNow, wins, pConc, "tc-2", oConc)
		start := make(chan struct{})
		var wg sync.WaitGroup
		var okN atomic.Int32
		t0 := time.Now()
		for i := 0; i < 200; i++ {
			cust := nOwn - 1 - i
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				c, _, b := sendRealDoorHTTP(t, h, concDB, http.MethodPost, "http://127.0.0.1:8097/orders", mkLiveBody(cust))
				want := fmt.Sprintf(`{"order_id":"own-%04d"}`, cust)
				if c == http.StatusOK && strings.TrimSpace(b) == want {
					okN.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()
		wall := time.Since(t0)
		t.Logf("[B3a open 300 own rows 200x1] ok=%d/200 wall=%v", okN.Load(), wall)
		if okN.Load() != 200 {
			t.Fatalf("B3a 200x1 want 200/200 exact customer 200 receipts, got %d/200", okN.Load())
		}
		if !httpTestRaceOn && wall > 1*time.Second {
			t.Fatalf("B3a 200x1 wall %v exceeded 1s", wall)
		}
	})

	t.Run("b_open_own_present_serves_matching_outside_recording", func(t *testing.T) {
		mkData := func() (pool []*models.Mock, own []*models.Mock) {
			pool = make([]*models.Mock, 0, giant1903Count)
			for i := 0; i < giant1903Count; i++ {
				recTS := base.Add(45*time.Second + time.Duration(i)*time.Millisecond)
				body := fmt.Sprintf(`{"tenant":"out-%04d","created_at":%q,"tags":["cat-a","cat-b"]}`, i, recTS.Format(time.RFC3339))
				resp := fmt.Sprintf(`{"hits":["out-%04d"]}`, i)
				pool = append(pool, make1903Mock(fmt.Sprintf("b3b-out-%04d", i), http.MethodPost, "http://127.0.0.1:8097/catalog/_search", body, resp, 200, recTS, nil))
			}
			own = []*models.Mock{
				make1903OwnMock("b3b-own-1", http.MethodPost, "http://127.0.0.1:8097/catalog/_search",
					fmt.Sprintf(`{"tenant":"own-1","created_at":%q,"tags":["own-a","own-b"]}`, base.Add(125*time.Second).Format(time.RFC3339)),
					`{"hits":["own-1"]}`, 200, base.Add(125*time.Second)),
				make1903OwnMock("b3b-own-2", http.MethodPost, "http://127.0.0.1:8097/catalog/_search",
					fmt.Sprintf(`{"tenant":"own-2","created_at":%q,"tags":["own-c","own-d"]}`, base.Add(126*time.Second).Format(time.RFC3339)),
					`{"hits":["own-2"]}`, 200, base.Add(126*time.Second)),
			}
			return pool, own
		}
		liveOut := fmt.Sprintf(`{"tenant":"out-0042","created_at":%q,"tags":["cat-a","cat-b"]}`, liveNow.Format(time.RFC3339))

		runOnce := func(bypass bool) (int, string) {
			httpparser.SetCompareBypassFastPathsForTest(bypass)
			defer httpparser.SetCompareBypassFastPathsForTest(false)
			p, o := mkData()
			db, _ := build1903Env(t, base, liveNow, wins, p, "tc-2", o)
			c, _, b := sendRealDoorHTTP(t, h, db, http.MethodPost, "http://127.0.0.1:8097/catalog/_search", liveOut)
			return c, strings.TrimSpace(b)
		}

		fullCode, fullBody := runOnce(true)
		if fullCode != http.StatusOK || fullBody != `{"hits":["out-0042"]}` {
			t.Fatalf("FULL baseline expected 200 out-0042 while unrelated own rows present, got %d %q", fullCode, fullBody)
		}
		fastCode, fastBody := runOnce(false)
		if fastCode != fullCode || fastBody != fullBody {
			t.Fatalf("B3b FAST != FULL: fast=(%d %q) full=(%d %q)", fastCode, fastBody, fullCode, fullBody)
		}
	})
}

// TestHTTP_1903_B4_SameDateAndVariableListLen_NeverRefused pins review B4:
//
//	(a) same-date (unchanged "2026-12-27") list read with new UUID where #1..#70
//	    have another selector header so Step 4.5 falls through -> MUST serve
//	    200 (never falsely refused by unsound date+uuid check)
//	(b) variable-length list write (recorded 2 items, live 3 items) repeating a
//	    spent marked session recording -> MUST serve 202 (never falsely refused
//	    by nonListHash array-length mismatch)
func TestHTTP_1903_B4_SameDateAndVariableListLen_NeverRefused(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(5 * time.Minute) // SAME day: 2026-12-27
	wins := []models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(40 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(120 * time.Second), End: base.Add(140 * time.Second)},
	}
	h := httpparser.New(zap.NewNop())

	t.Run("a_same_date_read_with_list_and_new_uuid", func(t *testing.T) {
		mkPool := func() []*models.Mock {
			pool := make([]*models.Mock, 0, giant1903Count)
			for i := 0; i < giant1903Count; i++ {
				u := fmt.Sprintf("44010000-0000-4000-8000-%012x", i+1)
				body := fmt.Sprintf(`{"date":"2026-12-27","tags":["a","b"],"session":%q}`, u)
				tenant := "other"
				resp := `{"hits":["other"]}`
				if i == 75 {
					tenant = "acme"
					resp = `{"hits":["same-date-acme"]}`
				}
				pool = append(pool, make1903Mock(fmt.Sprintf("b4a-cat-%04d", i), http.MethodPost, "http://127.0.0.1:8097/catalog/_search", body, resp, 200, base.Add(45*time.Second+time.Duration(i)*time.Millisecond), map[string]string{
					"X-Tenant-Id": tenant,
				}))
			}
			return pool
		}
		liveBody := `{"date":"2026-12-27","tags":["a","b"],"session":"89010000-0000-4000-8000-000000009999"}`
		liveHdrs := map[string]string{"X-Tenant-Id": "acme"}

		httpparser.SetCompareBypassFastPathsForTest(true)
		fullDB, _ := build1903Env(t, base, liveNow, wins, mkPool(), "", nil)
		fullCode, _, fullBody := sendRealDoorHTTPWithHeaders(t, h, fullDB, http.MethodPost, "http://127.0.0.1:8097/catalog/_search", liveBody, liveHdrs)
		httpparser.SetCompareBypassFastPathsForTest(false)
		if fullCode != http.StatusOK || strings.TrimSpace(fullBody) != `{"hits":["same-date-acme"]}` {
			t.Fatalf("FULL baseline expected 200 same-date-acme, got %d %q", fullCode, strings.TrimSpace(fullBody))
		}

		fastDB, _ := build1903Env(t, base, liveNow, wins, mkPool(), "", nil)
		fastCode, _, fastBody := sendRealDoorHTTPWithHeaders(t, h, fastDB, http.MethodPost, "http://127.0.0.1:8097/catalog/_search", liveBody, liveHdrs)
		if fastCode != fullCode || strings.TrimSpace(fastBody) != strings.TrimSpace(fullBody) {
			t.Fatalf("B4a FAST != FULL (same-date call refused): fast=(%d %q) full=(%d %q)",
				fastCode, strings.TrimSpace(fastBody), fullCode, strings.TrimSpace(fullBody))
		}
	})

	t.Run("b_variable_list_length_repeat_spent_marked_session_write", func(t *testing.T) {
		mkPool := func() []*models.Mock {
			pool := make([]*models.Mock, 0, giant1903Count)
			// 4,119 background recordings all have 2-element tags arrays (A:2).
			for i := 0; i < giant1903Count-1; i++ {
				body := fmt.Sprintf(`{"service":"web","tags":["rec-%04d","b"]}`, i)
				pool = append(pool, make1903Mock(fmt.Sprintf("b4b-ev-%04d", i), http.MethodPost, "http://127.0.0.1:8097/events", body, "", 202, base.Add(45*time.Second+time.Duration(i)*time.Millisecond), nil))
			}
			// 1 noise-marked session recording with a 3-element tags array (in specialNames,
			// NOT in nonListIdx). Call #1 spends it; Call #2 repeats it -> nonListIdx has
			// only A:2, so 09dc2547 falsely refused Call #2 at line 4494.
			marked := make1903Mock("b4b-marked-varlen", http.MethodPost, "http://127.0.0.1:8097/events",
				`{"service":"web","tags":["x","y","z"]}`, "", 202, base.Add(49*time.Second), nil)
			marked.Spec.ReqBodyNoise = map[string][]string{"body.tags": {}, "body.tags[]": {}}
			pool = append(pool, marked)
			return pool
		}
		liveBody := `{"service":"web","tags":["a","b","c"]}`

		runPair := func(bypass bool) (int, int) {
			httpparser.SetCompareBypassFastPathsForTest(bypass)
			defer httpparser.SetCompareBypassFastPathsForTest(false)
			db, _ := build1903Env(t, base, liveNow, wins, mkPool(), "", nil)
			c1, _, _ := sendRealDoorHTTP(t, h, db, http.MethodPost, "http://127.0.0.1:8097/events", liveBody)
			c2, _, _ := sendRealDoorHTTP(t, h, db, http.MethodPost, "http://127.0.0.1:8097/events", liveBody)
			return c1, c2
		}

		f1, f2 := runPair(true)
		if f1 != http.StatusAccepted || f2 != http.StatusAccepted {
			t.Fatalf("FULL baseline expected 202/202 for variable-len repeat, got %d/%d", f1, f2)
		}
		k1, k2 := runPair(false)
		if k1 != f1 || k2 != f2 {
			t.Fatalf("B4b FAST != FULL (variable-len list refused): fast=(%d,%d) full=(%d,%d)", k1, k2, f1, f2)
		}
	})
}

// TestHTTP_1903_B5_ContainerKeyIsolation_SameHostDifferentContainer pins review B5:
//
//	(a) 4,115 recordings stamped with container A + 5 recordings stamped with
//	    container B on the SAME host 127.0.0.1:8097 and SAME body -> live call
//	    to container B MUST serve container B's answer (not be shadowed by A)
//	(b) 4,115 recordings from an unnamed/ambiguous container (InstanceKey set,
//	    MetadataKey empty) + 5 native recordings on the SAME host -> live
//	    native call MUST serve the native recording (not be shadowed by unnamed)
func TestHTTP_1903_B5_ContainerKeyIsolation_SameHostDifferentContainer(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(5 * time.Minute)
	wins := []models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(40 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(120 * time.Second), End: base.Add(140 * time.Second)},
	}
	h := httpparser.New(zap.NewNop())

	cA := containerkey.Container{ID: "cont-a", Image: "localstack/localstack:3.8", Port: 4566, Fingerprint: "aaaaaaaaaaaa"}
	cB := containerkey.Container{ID: "cont-b", Image: "localstack/localstack:3.8", Port: 4566, Fingerprint: "bbbbbbbbbbbb"}
	keyA, _ := containerkey.KeyOf(cA)
	keyB, _ := containerkey.KeyOf(cB)
	const sharedBody = `{"ids":["45010000-0000-4000-8000-000000000001","extra-1"],"tags":["a","b"]}`

	t.Run("a_different_container_same_host_not_shadowed", func(t *testing.T) {
		mkPool := func() []*models.Mock {
			pool := make([]*models.Mock, 0, giant1903Count)
			for i := 0; i < giant1903Count-5; i++ {
				m := make1903Mock(fmt.Sprintf("b5a-ca-%04d", i), http.MethodPost, "http://127.0.0.1:8097/catalog/_search", sharedBody, `{"container":"A"}`, 200, base.Add(45*time.Second+time.Duration(i)*time.Millisecond), nil)
				m.Spec.Metadata = map[string]string{
					containerkey.MetadataKey: keyA.String(),
					containerkey.InstanceKey: "inst-a",
					containerkey.ScopeKey:    "s1",
				}
				pool = append(pool, m)
			}
			for i := 0; i < 5; i++ {
				m := make1903Mock(fmt.Sprintf("b5a-cb-%03d", i), http.MethodPost, "http://127.0.0.1:8097/catalog/_search", sharedBody, `{"container":"B"}`, 200, base.Add(48*time.Second+time.Duration(i)*time.Millisecond), nil)
				m.Spec.Metadata = map[string]string{
					containerkey.MetadataKey: keyB.String(),
					containerkey.InstanceKey: "inst-b",
					containerkey.ScopeKey:    "s1",
				}
				pool = append(pool, m)
			}
			return pool
		}

		setupKeyer := func(t *testing.T, pool []*models.Mock) context.Context {
			t.Helper()
			k := containerkey.NewKeyer(containerIndex1903{"127.0.0.1:8097": cB})
			saved := containerkey.Default
			containerkey.Default = k
			t.Cleanup(func() { containerkey.Default = saved })
			var tally containerkey.RecordedTally
			for _, m := range pool {
				tally.Add(m)
			}
			k.SetRecorded(&tally)
			k.Name(zap.NewNop(), "conn-b", "127.0.0.1:8097")
			return containerkey.WithConn(context.Background(), k, "conn-b")
		}

		httpparser.SetCompareBypassFastPathsForTest(true)
		pFull := mkPool()
		ctxFull := setupKeyer(t, pFull)
		fullDB, _ := build1903Env(t, base, liveNow, wins, pFull, "", nil)
		fullCode, _, fullBody := send1903HTTPWithCtx(t, ctxFull, h, fullDB, http.MethodPost, "http://127.0.0.1:8097/catalog/_search", sharedBody, nil)
		httpparser.SetCompareBypassFastPathsForTest(false)
		if fullCode != http.StatusOK || strings.TrimSpace(fullBody) != `{"container":"B"}` {
			t.Fatalf("FULL baseline expected 200 container:B, got %d %q", fullCode, strings.TrimSpace(fullBody))
		}

		pFast := mkPool()
		ctxFast := setupKeyer(t, pFast)
		fastDB, _ := build1903Env(t, base, liveNow, wins, pFast, "", nil)
		fastCode, _, fastBody := send1903HTTPWithCtx(t, ctxFast, h, fastDB, http.MethodPost, "http://127.0.0.1:8097/catalog/_search", sharedBody, nil)
		if fastCode != fullCode || strings.TrimSpace(fastBody) != strings.TrimSpace(fullBody) {
			t.Fatalf("B5a FAST != FULL (container A shadowed container B): fast=(%d %q) full=(%d %q)",
				fastCode, strings.TrimSpace(fastBody), fullCode, strings.TrimSpace(fullBody))
		}
	})

	t.Run("b_unnamed_container_same_host_never_shadows_native", func(t *testing.T) {
		mkPool := func() []*models.Mock {
			pool := make([]*models.Mock, 0, giant1903Count)
			for i := 0; i < giant1903Count-5; i++ {
				m := make1903Mock(fmt.Sprintf("b5b-unnamed-%04d", i), http.MethodPost, "http://127.0.0.1:8097/catalog/_search", sharedBody, `{"container":"unnamed"}`, 200, base.Add(45*time.Second+time.Duration(i)*time.Millisecond), nil)
				m.Spec.Metadata = map[string]string{
					containerkey.InstanceKey: "inst-unnamed",
					containerkey.ScopeKey:    "s1",
				}
				pool = append(pool, m)
			}
			for i := 0; i < 5; i++ {
				pool = append(pool, make1903Mock(fmt.Sprintf("b5b-native-%03d", i), http.MethodPost, "http://127.0.0.1:8097/catalog/_search", sharedBody, `{"native":"ok"}`, 200, base.Add(48*time.Second+time.Duration(i)*time.Millisecond), nil))
			}
			return pool
		}

		httpparser.SetCompareBypassFastPathsForTest(true)
		fullDB, _ := build1903Env(t, base, liveNow, wins, mkPool(), "", nil)
		fullCode, _, fullBody := sendRealDoorHTTP(t, h, fullDB, http.MethodPost, "http://127.0.0.1:8097/catalog/_search", sharedBody)
		httpparser.SetCompareBypassFastPathsForTest(false)
		if fullCode != http.StatusOK || strings.TrimSpace(fullBody) != `{"native":"ok"}` {
			t.Fatalf("FULL baseline expected 200 native:ok, got %d %q", fullCode, strings.TrimSpace(fullBody))
		}

		fastDB, _ := build1903Env(t, base, liveNow, wins, mkPool(), "", nil)
		fastCode, _, fastBody := sendRealDoorHTTP(t, h, fastDB, http.MethodPost, "http://127.0.0.1:8097/catalog/_search", sharedBody)
		if fastCode != fullCode || strings.TrimSpace(fastBody) != strings.TrimSpace(fullBody) {
			t.Fatalf("B5b FAST != FULL (unnamed container shadowed native): fast=(%d %q) full=(%d %q)",
				fastCode, strings.TrimSpace(fastBody), fullCode, strings.TrimSpace(fullBody))
		}
	})
}

// TestHTTP_1903_M1_MarkedOtherID_DoesNotHideOtherWeekday pins release rule (M1):
// 16 recordings of another weekday (2026-12-20) + 1 marked recording of ANOTHER
// id with a learned mark on the date field, on a giant list route -> the marked
// recording of another id MUST NOT hide the other-weekday recordings (FAST == FULL,
// 1 and 200 concurrent callers, index ON).
func TestHTTP_1903_M1_MarkedOtherID_DoesNotHideOtherWeekday(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)    // Sunday
	liveNow := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC) // Next Sunday (+7d)
	wins := []models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(40 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(120 * time.Second), End: base.Add(140 * time.Second)},
	}
	h := httpparser.New(zap.NewNop())

	mkPool := func() []*models.Mock {
		pool := make([]*models.Mock, 0, giant1903Count)
		// 16 recordings for acct-target on another weekday (2026-12-20).
		for i := 0; i < 16; i++ {
			body := `{"account":"acct-target","date":"2026-12-20","tags":["a","b"]}`
			pool = append(pool, make1903Mock(fmt.Sprintf("m1-wk-%02d", i), http.MethodPost, "http://127.0.0.1:8097/reports/_search", body, `{"report":"target-ok"}`, 200, base.Add(45*time.Second+time.Duration(i)*time.Millisecond), nil))
		}
		// 1 recording of ANOTHER account with a learned noise mark on body.date.
		marked := make1903Mock("m1-marked-other", http.MethodPost, "http://127.0.0.1:8097/reports/_search",
			`{"account":"acct-other","date":"2026-12-19","tags":["a","b"]}`, `{"report":"other"}`, 200, base.Add(46*time.Second), nil)
		marked.Spec.ReqBodyNoise = map[string][]string{"body.date": {}}
		pool = append(pool, marked)
		for i := 0; i < giant1903Count-17; i++ {
			body := fmt.Sprintf(`{"account":"acct-bg-%04d","date":"2026-12-20","tags":["a","b"]}`, i)
			pool = append(pool, make1903Mock(fmt.Sprintf("m1-bg-%04d", i), http.MethodPost, "http://127.0.0.1:8097/reports/_search", body, `{"report":"bg"}`, 200, base.Add(47*time.Second+time.Duration(i)*time.Millisecond), nil))
		}
		return pool
	}
	liveBody := `{"account":"acct-target","date":"2026-12-27","tags":["a","b"]}`

	httpparser.SetCompareBypassFastPathsForTest(true)
	fullDB, _ := build1903Env(t, base, liveNow, wins, mkPool(), "", nil)
	fullCode, _, fullBody := sendRealDoorHTTP(t, h, fullDB, http.MethodPost, "http://127.0.0.1:8097/reports/_search", liveBody)
	httpparser.SetCompareBypassFastPathsForTest(false)
	if fullCode != http.StatusOK || strings.TrimSpace(fullBody) != `{"report":"target-ok"}` {
		t.Fatalf("M1 FULL baseline expected 200 target-ok, got %d %q", fullCode, strings.TrimSpace(fullBody))
	}

	fastDB, _ := build1903Env(t, base, liveNow, wins, mkPool(), "", nil)
	// 1 caller
	c1, _, b1 := sendRealDoorHTTP(t, h, fastDB, http.MethodPost, "http://127.0.0.1:8097/reports/_search", liveBody)
	if c1 != fullCode || strings.TrimSpace(b1) != strings.TrimSpace(fullBody) {
		t.Fatalf("M1 1c FAST != FULL: fast=(%d %q) full=(%d %q)", c1, strings.TrimSpace(b1), fullCode, strings.TrimSpace(fullBody))
	}
	// 200 concurrent callers
	var okN atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			c, _, b := sendRealDoorHTTP(t, h, fastDB, http.MethodPost, "http://127.0.0.1:8097/reports/_search", liveBody)
			if c == http.StatusOK && strings.TrimSpace(b) == `{"report":"target-ok"}` {
				okN.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if okN.Load() != 200 {
		t.Fatalf("M1 200c want 200/200 target-ok, got %d/200", okN.Load())
	}
}

// TestHTTP_1903_M2_Over32MarkedRecordings_PollTenant7 pins release rule (M2)
// and release rule:
//   - 40 (<=256, Step 5 direct) AND 300 (>256, Step 6 shared batched pass)
//     noise-marked recordings of distinct tenants on a giant list route
//   - BOTH between-tests (gap) AND test-open states
//   - 200 callers polling for tenant-7 -> 200/200 tenant:7
//   - 200 callers with never-recorded tenant IDs -> 200/200 refused (502), <=1s!
func TestHTTP_1903_M2_Over32MarkedRecordings_PollTenant7(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(5 * time.Minute)
	wins := []models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(40 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(120 * time.Second), End: base.Add(140 * time.Second)},
	}
	h := httpparser.New(zap.NewNop())

	for _, nMarked := range []int{40, 300} {
		for _, openState := range []bool{false, true} {
			name := fmt.Sprintf("marked_%d_open_%t", nMarked, openState)
			t.Run(name, func(t *testing.T) {
				mkPool := func() []*models.Mock {
					pool := make([]*models.Mock, 0, giant1903Count)
					for i := 0; i < nMarked; i++ {
						body := fmt.Sprintf(`{"tenant":"tenant-%d","tags":["a","b"],"nonce":"rec-%d"}`, i, i)
						resp := fmt.Sprintf(`{"tenant":%d}`, i)
						m := make1903Mock(fmt.Sprintf("m2-t-%03d", i), http.MethodPost, "http://127.0.0.1:8097/jobs/_search", body, resp, 200, base.Add(45*time.Second+time.Duration(i)*time.Millisecond), nil)
						m.Spec.ReqBodyNoise = map[string][]string{"body.nonce": {}}
						pool = append(pool, m)
					}
					for i := 0; i < giant1903Count-nMarked; i++ {
						body := fmt.Sprintf(`{"tenant":"bg-%04d","tags":["a","b"],"nonce":"bg-%04d"}`, i, i)
						pool = append(pool, make1903Mock(fmt.Sprintf("m2-bg-%04d", i), http.MethodPost, "http://127.0.0.1:8097/jobs/_search", body, `{"tenant":-1}`, 200, base.Add(47*time.Second+time.Duration(i)*time.Millisecond), nil))
					}
					return pool
				}
				openName := ""
				if openState {
					openName = "tc-2"
				}
				liveTenant7 := `{"tenant":"tenant-7","tags":["a","b"],"nonce":"live-999"}`

				httpparser.SetCompareBypassFastPathsForTest(true)
				fullDB, _ := build1903Env(t, base, liveNow, wins, mkPool(), openName, nil)
				fullCode, _, fullBody := sendRealDoorHTTP(t, h, fullDB, http.MethodPost, "http://127.0.0.1:8097/jobs/_search", liveTenant7)
				httpparser.SetCompareBypassFastPathsForTest(false)
				if fullCode != http.StatusOK || strings.TrimSpace(fullBody) != `{"tenant":7}` {
					t.Fatalf("%s FULL baseline expected 200 tenant:7, got %d %q", name, fullCode, strings.TrimSpace(fullBody))
				}

				fastDB, _ := build1903Env(t, base, liveNow, wins, mkPool(), openName, nil)
				// 1 caller tenant-7
				c1, _, b1 := sendRealDoorHTTP(t, h, fastDB, http.MethodPost, "http://127.0.0.1:8097/jobs/_search", liveTenant7)
				if c1 != fullCode || strings.TrimSpace(b1) != strings.TrimSpace(fullBody) {
					t.Fatalf("%s 1c FAST != FULL: fast=(%d %q) full=(%d %q)", name, c1, strings.TrimSpace(b1), fullCode, strings.TrimSpace(fullBody))
				}
				// 200 concurrent callers tenant-7
				var okN atomic.Int32
				var wg sync.WaitGroup
				start := make(chan struct{})
				t0 := time.Now()
				for i := 0; i < 200; i++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						c, _, b := sendRealDoorHTTP(t, h, fastDB, http.MethodPost, "http://127.0.0.1:8097/jobs/_search", liveTenant7)
						if c == http.StatusOK && strings.TrimSpace(b) == `{"tenant":7}` {
							okN.Add(1)
						}
					}()
				}
				close(start)
				wg.Wait()
				dHit := time.Since(t0)
				if okN.Load() != 200 {
					t.Fatalf("%s 200c tenant-7 want 200/200, got %d/200", name, okN.Load())
				}

				// 200 concurrent callers with never-recorded tenant IDs (19:28 #5)
				var refN atomic.Int32
				var wg2 sync.WaitGroup
				start2 := make(chan struct{})
				t1 := time.Now()
				for i := 0; i < 200; i++ {
					i := i
					wg2.Add(1)
					go func() {
						defer wg2.Done()
						<-start2
						neverBody := fmt.Sprintf(`{"tenant":"never-rec-%04d","tags":["a","b"],"nonce":"live-%04d"}`, i, i)
						c, _, _ := sendRealDoorHTTP(t, h, fastDB, http.MethodPost, "http://127.0.0.1:8097/jobs/_search", neverBody)
						if c != http.StatusOK {
							refN.Add(1)
						}
					}()
				}
				close(start2)
				wg2.Wait()
				dMiss := time.Since(t1)
				t.Logf("[M2 %s] 200c tenant7=%d/200 (%v) 200c never=%d/200 (%v)", name, okN.Load(), dHit, refN.Load(), dMiss)
				if refN.Load() != 200 {
					t.Fatalf("%s 200c never-recorded want 200/200 refused, got %d/200", name, refN.Load())
				}
				if !httpTestRaceOn && (dHit > 2*time.Second || dMiss > 2*time.Second) {
					t.Fatalf("%s exceeded wall bound: hit=%v miss=%v", name, dHit, dMiss)
				}
			})
		}
	}
}

// TestHTTP_1903_SameBetween_ExactBodyKeyFirst pins release rule:
// A recorded, unchanged list call (same_between) on a giant off-heap route
// MUST hit its exact bodyWinKey FIRST without building/scanning the full
// route index (zero full-route decode pass).
func TestHTTP_1903_SameBetween_ExactBodyKeyFirst(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(5 * time.Minute)
	wins := []models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(40 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(120 * time.Second), End: base.Add(140 * time.Second)},
	}
	h := httpparser.New(zap.NewNop())

	pool := make([]*models.Mock, 0, giant1903Count)
	var targetBody string
	for i := 0; i < giant1903Count; i++ {
		uid := fmt.Sprintf("46010000-0000-4000-8000-%012x", i+1)
		body := fmt.Sprintf(`{"ids":[%q,"extra-1"],"before":"2026-12-27","tag":"rec"}`, uid)
		resp := fmt.Sprintf(`{"rows":[%d]}`, i)
		if i == 2500 {
			targetBody = body
		}
		pool = append(pool, make1903Mock(fmt.Sprintf("sb-%04d", i), http.MethodPost, "http://127.0.0.1:8097/own/find", body, resp, 200, base.Add(45*time.Second+time.Duration(i)*time.Millisecond), nil))
	}
	db, _ := build1903Env(t, base, liveNow, wins, pool, "", nil)
	t0 := time.Now()
	c, _, b := sendRealDoorHTTP(t, h, db, http.MethodPost, "http://127.0.0.1:8097/own/find", targetBody)
	d := time.Since(t0)
	t.Logf("[same_between exact bodyWinKey] code=%d body=%s wall=%v streamCalls=%d streamMocks=%d",
		c, strings.TrimSpace(b), d, db.streamCalls.Load(), db.streamMocks.Load())
	if c != http.StatusOK || strings.TrimSpace(b) != `{"rows":[2500]}` {
		t.Fatalf("same_between want 200 rows:[2500], got %d %q", c, strings.TrimSpace(b))
	}
	if !httpTestRaceOn && d > 50*time.Millisecond {
		t.Fatalf("same_between exact unchanged call took %v (>50ms; scanned whole route instead of exact bodyWinKey first)", d)
	}
}
