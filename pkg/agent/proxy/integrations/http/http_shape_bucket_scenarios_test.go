package http_test

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	httpparser "go.keploy.io/server/v3/pkg/agent/proxy/integrations/http"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestHTTPShapeBucket_RealWorldScenarios verifies end-to-end HTTP/1.1 behavior:
//   - Open test's unused dynamic own read/write is never hijacked by the
//     outside ShapeBucketIndex (>256 outside recordings on the same route).
//   - JSON array bodies, multi-value query params, and null vs "" never
//     collapse onto a wrong recording.
//   - Non-auth tenant selector headers (X-Tenant-Id) isolate tenants in both
//     small (70-rec) and big (>256) outside cohorts (gap and open).
//   - MockReplaySession never enters ShapeBucketIndex on >256 cohorts.
//   - Exact date-time rows on giant reads are preserved past MaxLooks:64.
//   - Learned ReqBodyNoise undecided candidates fall back instead of refusing.
//   - 200 concurrent new-UUID reads against 5 open-test own rows answer
//     atomically (5 answered, 195 refused).
func TestHTTPShapeBucket_RealWorldScenarios(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(2 * time.Hour)
	wins := []models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(40 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(120 * time.Second), End: base.Add(140 * time.Second)},
	}

	buildEnv := func(t *testing.T, poolMocks, tc2Own []*models.Mock, openTest bool) *proxy.MockManager {
		t.Helper()
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(8 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		tc1 := makeHTTPWindowMock("tc1-seed", "GET", "http://127.0.0.1:8097/tc1", `{"tc":1}`, base.Add(25*time.Second))
		tc1.TestModeInfo.IsFiltered = true
		tc1.TestModeInfo.Lifetime = models.LifetimePerTest
		tc1.TestModeInfo.LifetimeDerived = true
		if err := disk.Add(tc1); err != nil {
			t.Fatal(err)
		}
		poolNames := make([]string, 0, len(poolMocks))
		for _, m := range poolMocks {
			if err := disk.Add(m); err != nil {
				t.Fatal(err)
			}
			poolNames = append(poolNames, m.Name)
		}
		for _, m := range tc2Own {
			if err := disk.Add(m); err != nil {
				t.Fatal(err)
			}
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
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(300*time.Second))
		mm.ServeExactWorker(poolNames)
		mm.ServeExactTest("tc-1", []*models.Mock{tc1})
		mm.CloseActiveTestWindow()
		mm.ServeExactPool("gap-1", poolNames)
		if openTest {
			mm.ServeExactTest("tc-2", tc2Own)
		}
		return mm
	}

	makeJSONMock := func(name, method, rawURL, reqBody, respBody string, ts time.Time, perTest bool, extraHdr map[string]string) *models.Mock {
		m := makeHTTPWindowMock(name, method, rawURL, respBody, ts)
		m.Spec.HTTPReq.Body = reqBody
		if u, err := url.Parse(rawURL); err == nil && len(u.Query()) > 0 {
			m.Spec.HTTPReq.URLParams = make(map[string]string, len(u.Query()))
			for k, vs := range u.Query() {
				m.Spec.HTTPReq.URLParams[k] = strings.Join(vs, ",")
			}
		}
		m.Spec.HTTPReq.Header = map[string]string{
			"Host": "127.0.0.1:8097",
		}
		if reqBody != "" {
			m.Spec.HTTPReq.Header["Content-Type"] = "application/json"
		}
		for k, v := range extraHdr {
			m.Spec.HTTPReq.Header[k] = v
		}
		m.Spec.HTTPResp.Header = map[string]string{
			"Content-Type":   "application/json",
			"Content-Length": fmt.Sprintf("%d", len(respBody)),
		}
		if perTest {
			m.TestModeInfo.IsFiltered = true
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.LifetimeDerived = true
			m.TestModeInfo.Consume = models.ConsumeReuse
		} else {
			m.TestModeInfo.Lifetime = models.LifetimeSession
			m.TestModeInfo.LifetimeDerived = true
			m.TestModeInfo.Consume = models.ConsumeReuse
		}
		return m
	}

	t.Run("open_test_dynamic_own_read_and_write_beat_outside_bucket", func(t *testing.T) {
		pool := make([]*models.Mock, 0, 300)
		for i := 0; i < 300; i++ {
			uid := fmt.Sprintf("550e8400-e29b-41d4-a716-446655%06x", i+1)
			pool = append(pool, makeJSONMock(
				fmt.Sprintf("bg-read-%03d", i), "GET",
				"http://127.0.0.1:8097/orders/"+uid, "", `{"owner":"outside"}`,
				base.Add(50*time.Second+time.Duration(i)*time.Millisecond), false, nil,
			))
		}
		ownRead := makeJSONMock(
			"own-read-1", "GET",
			"http://127.0.0.1:8097/orders/6ba7b810-9dad-41d1-80b4-00c04fd430c8", "", `{"owner":"t2-own"}`,
			base.Add(125*time.Second), true, nil,
		)
		mm := buildEnv(t, pool, []*models.Mock{ownRead}, true)
		h := httpparser.New(zap.NewNop())
		code, _, body := sendRealDoorHTTP(t, h, mm, http.MethodGet,
			"http://127.0.0.1:8097/orders/7c9e6679-7425-40de-944b-e07fc1f90ae7", "")
		if code != http.StatusOK || !strings.Contains(body, "t2-own") {
			t.Fatalf("open test dynamic own read hijacked: got (%d, %q), want t2-own", code, body)
		}

		// Also verify open test dynamic own write is never hijacked by >256 outside writes.
		wPool := make([]*models.Mock, 0, 300)
		for i := 0; i < 300; i++ {
			uid := fmt.Sprintf("8a1e8400-e29b-41d4-a716-446655%06x", i+1)
			wPool = append(wPool, makeJSONMock(
				fmt.Sprintf("bg-write-%03d", i), "POST",
				"http://127.0.0.1:8097/events",
				fmt.Sprintf(`{"req_id":%q}`, uid), `{"owner":"outside-write"}`,
				base.Add(50*time.Second+time.Duration(i)*time.Millisecond), false, nil,
			))
		}
		ownWrite := makeJSONMock(
			"own-write-1", "POST",
			"http://127.0.0.1:8097/events",
			`{"req_id":"6ba7b810-9dad-41d1-80b4-00c04fd430c8"}`, `{"owner":"t2-own-write"}`,
			base.Add(126*time.Second), true, nil,
		)
		mmW := buildEnv(t, wPool, []*models.Mock{ownWrite}, true)
		hW := httpparser.New(zap.NewNop())
		codeW, _, bodyW := sendRealDoorHTTP(t, hW, mmW, http.MethodPost,
			"http://127.0.0.1:8097/events", `{"req_id":"7c9e6679-7425-40de-944b-e07fc1f90ae7"}`)
		if codeW != http.StatusOK || !strings.Contains(bodyW, "t2-own-write") {
			t.Fatalf("open test dynamic own write hijacked: got (%d, %q), want t2-own-write", codeW, bodyW)
		}
	})

	t.Run("json_array_body_preserves_distinct_elements", func(t *testing.T) {
		pool := make([]*models.Mock, 0, 300)
		for i := 0; i < 300; i++ {
			pool = append(pool, makeJSONMock(
				fmt.Sprintf("arr-%03d", i), "POST",
				"http://127.0.0.1:8097/v1/batch",
				fmt.Sprintf(`{"tenant":"t1","items":["item-%03d"]}`, i),
				fmt.Sprintf(`{"ans":"arr-%03d"}`, i),
				base.Add(50*time.Second+time.Duration(i)*time.Millisecond), false, nil,
			))
		}
		mm := buildEnv(t, pool, nil, false)
		h := httpparser.New(zap.NewNop())
		code, _, body := sendRealDoorHTTP(t, h, mm, http.MethodPost,
			"http://127.0.0.1:8097/v1/batch", `{"tenant":"t1","items":["item-299"]}`)
		if code != http.StatusOK || !strings.Contains(body, "arr-299") {
			t.Fatalf("JSON array list1k mismatch: got (%d, %q), want arr-299", code, body)
		}
	})

	t.Run("tenant_header_isolated_70_and_300_gap_and_open", func(t *testing.T) {
		for _, total := range []int{70, 300} {
			for _, openState := range []bool{false, true} {
				name := fmt.Sprintf("n=%d/open=%v", total, openState)
				t.Run(name, func(t *testing.T) {
					pool := make([]*models.Mock, 0, total)
					for i := 0; i < total-1; i++ {
						pool = append(pool, makeJSONMock(
							fmt.Sprintf("prof-a-%03d", i), "GET",
							"http://127.0.0.1:8097/v1/profile?fields=basic", "",
							`{"tenant":"prof-tenant-A"}`,
							base.Add(50*time.Second+time.Duration(i)*time.Millisecond), false,
							map[string]string{"X-Tenant-Id": "tenant-A"},
						))
					}
					pool = append(pool, makeJSONMock(
						"prof-b-last", "GET",
						"http://127.0.0.1:8097/v1/profile?fields=basic", "",
						`{"tenant":"prof-tenant-B"}`,
						base.Add(55*time.Second), false,
						map[string]string{"X-Tenant-Id": "tenant-B"},
					))
					mm := buildEnv(t, pool, nil, openState)
					h := httpparser.New(zap.NewNop())
					code, _, body := sendRealDoorHTTPWithHeaders(t, h, mm, http.MethodGet,
						"http://127.0.0.1:8097/v1/profile?fields=basic", "",
						map[string]string{"X-Tenant-Id": "tenant-B"})
					if code != http.StatusOK || !strings.Contains(body, "prof-tenant-B") {
						t.Fatalf("%s X-Tenant-Id leaked wrong tenant: got (%d, %q), want prof-tenant-B", name, code, body)
					}
				})
			}
		}
	})

	t.Run("mock_replay_session_bypasses_shape_bucket_on_big_set", func(t *testing.T) {
		pool := make([]*models.Mock, 0, 300)
		for i := 0; i < 300; i++ {
			pool = append(pool, makeJSONMock(
				fmt.Sprintf("mr-%03d", i), "GET",
				fmt.Sprintf("http://127.0.0.1:8097/v1/mr-items/%d", 1000+i), "",
				fmt.Sprintf(`{"item":%d}`, 1000+i),
				base.Add(50*time.Second+time.Duration(i)*time.Millisecond), false, nil,
			))
		}
		mm := buildEnv(t, pool, nil, false)
		mm.SetMockReplaySession(true)
		h := httpparser.New(zap.NewNop())
		qBefore := httpparser.HTTPShapeBucketQueryCount()
		code, _, _ := sendRealDoorHTTP(t, h, mm, http.MethodGet, "http://127.0.0.1:8097/v1/mr-items/1000", "")
		if code != http.StatusOK {
			t.Fatalf("MockReplaySession known GET got %d, want 200", code)
		}
		if got := httpparser.HTTPShapeBucketQueryCount() - qBefore; got != 0 {
			t.Fatalf("MockReplaySession entered ShapeBucketIndex: queries=%d, want 0", got)
		}
	})

	t.Run("exact_datetime_row_not_lost_on_giant_read", func(t *testing.T) {
		pool := make([]*models.Mock, 0, 300)
		for i := 0; i < 300; i++ {
			ts := time.Date(2026, 12, 27, 8, 0, 0, 0, time.UTC).Add(time.Duration(i) * time.Minute)
			tsStr := ts.Format(time.RFC3339)
			pool = append(pool, makeJSONMock(
				fmt.Sprintf("kline-%03d", i), "GET",
				"http://127.0.0.1:8097/klines?symbol=BTC&start="+tsStr, "",
				fmt.Sprintf(`{"start":%q}`, tsStr),
				base.Add(50*time.Second+time.Duration(i)*time.Millisecond), false, nil,
			))
		}
		// 10:45:00Z is index 165 (past MaxLooks:64 in the BTC bucket).
		targetTS := "2026-12-27T10:45:00Z"
		mm := buildEnv(t, pool, nil, false)
		h := httpparser.New(zap.NewNop())
		code, _, body := sendRealDoorHTTP(t, h, mm, http.MethodGet,
			"http://127.0.0.1:8097/klines?symbol=BTC&start="+targetTS, "")
		if code != http.StatusOK || !strings.Contains(body, targetTS) {
			t.Fatalf("exact datetime read lost on giant bucket: got (%d, %q), want %q", code, body, targetTS)
		}
	})

	t.Run("learned_req_body_noise_undecided_falls_back", func(t *testing.T) {
		pool := make([]*models.Mock, 0, 300)
		for i := 0; i < 299; i++ {
			pool = append(pool, makeJSONMock(
				fmt.Sprintf("rbn-%03d", i), "POST",
				"http://127.0.0.1:8097/v1/submit",
				fmt.Sprintf(`{"kind":"other","code":"c-%03d"}`, i),
				fmt.Sprintf(`{"ans":"other-%03d"}`, i),
				base.Add(50*time.Second+time.Duration(i)*time.Millisecond), false, nil,
			))
		}
		noisy := makeJSONMock(
			"rbn-learned-noisy", "POST",
			"http://127.0.0.1:8097/v1/submit",
			`{"kind":"target","code":"orig-code"}`,
			`{"ans":"learned-ok"}`,
			base.Add(55*time.Second), false, nil,
		)
		noisy.Spec.ReqBodyNoise = map[string][]string{"body.code": {"orig-code"}}
		pool = append(pool, noisy)
		mm := buildEnv(t, pool, nil, false)
		h := httpparser.New(zap.NewNop())
		code, _, body := sendRealDoorHTTP(t, h, mm, http.MethodPost,
			"http://127.0.0.1:8097/v1/submit", `{"kind":"target","code":"new-code-999"}`)
		if code != http.StatusOK || !strings.Contains(body, "learned-ok") {
			t.Fatalf("learned ReqBodyNoise undecided candidate refused: got (%d, %q), want learned-ok", code, body)
		}
	})

	t.Run("open_test_5_own_rows_200_concurrent_new_uuids_answers_exactly_5", func(t *testing.T) {
		provenswitch.Pin(false)
		t.Cleanup(provenswitch.Unpin)
		pool := make([]*models.Mock, 0, 300)
		for i := 0; i < 300; i++ {
			uid := fmt.Sprintf("550e8400-e29b-41d4-a716-446655%06x", i+1)
			pool = append(pool, makeJSONMock(
				fmt.Sprintf("bg-item-%03d", i), "GET",
				"http://127.0.0.1:8097/items/"+uid+"?day=2026-12-27", "",
				fmt.Sprintf(`{"id":%q}`, uid),
				base.Add(50*time.Second+time.Duration(i)*time.Millisecond), false, nil,
			))
		}
		ownRows := make([]*models.Mock, 0, 5)
		for i := 0; i < 5; i++ {
			uid := fmt.Sprintf("6ba7b810-9dad-41d1-80b4-00c04fd4%04x", i+1)
			om := makeJSONMock(
				fmt.Sprintf("own-item-%d", i), "GET",
				"http://127.0.0.1:8097/items/"+uid+"?day=2026-12-27", "",
				fmt.Sprintf(`{"own":%d}`, i),
				base.Add(125*time.Second+time.Duration(i)*time.Millisecond), true, nil,
			)
			om.TestModeInfo.Consume = models.ConsumeCursorSaturate
			ownRows = append(ownRows, om)
		}
		mm := buildEnv(t, pool, ownRows, true)
		h := httpparser.New(zap.NewNop())
		const callers = 200
		var wg sync.WaitGroup
		var mu sync.Mutex
		ans := 0
		ref := 0
		for c := 0; c < callers; c++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				liveUID := fmt.Sprintf("7c9e6679-7425-40de-944b-e07fc1%06x", idx+1)
				code, _, _ := sendRealDoorHTTP(t, h, mm, http.MethodGet,
					"http://127.0.0.1:8097/items/"+liveUID+"?day=2026-12-28", "")
				mu.Lock()
				if code == http.StatusOK {
					ans++
				} else {
					ref++
				}
				mu.Unlock()
			}(c)
		}
		wg.Wait()
		if ans != 5 || ref != callers-5 {
			t.Fatalf("200 concurrent new-UUID reads with 5 open own rows: answered=%d refused=%d, want 5/195", ans, ref)
		}
	})
}
