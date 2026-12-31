package http_test

import (
	"fmt"
	"net/http"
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

func make1759ListBody(uid string, items []string, extraField string) string {
	q := make([]string, len(items))
	for i, s := range items {
		q[i] = fmt.Sprintf("%q", s)
	}
	if extraField != "" {
		return fmt.Sprintf(`{"id":%q,%s,"items":[%s]}`, uid, extraField, strings.Join(q, ","))
	}
	return fmt.Sprintf(`{"id":%q,"items":[%s]}`, uid, strings.Join(q, ","))
}

// TestHTTP_1749_1759_ReorderedJSONList_3_16_17_600_1And200Callers verifies
// release rule and 17:59 on 3, 16, 17, and 600 items (1 caller and 200
// concurrent callers), strictly forwarding through the full matcher
// (strictArrayOrderUniqueFits) and never answering directly on mismatches.
func TestHTTP_1749_1759_ReorderedJSONList_3_16_17_600_1And200Callers(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(24 * time.Hour)
	wins := []models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(40 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(120 * time.Second), End: base.Add(140 * time.Second)},
		{TestCase: "tc-3", Start: base.Add(220 * time.Second), End: base.Add(240 * time.Second)},
	}
	h := httpparser.New(zap.NewNop())

	for _, nItems := range []int{3, 16, 17, 600} {
		nItems := nItems
		t.Run(fmt.Sprintf("items_%d", nItems), func(t *testing.T) {
			recItems := make([]string, nItems)
			liveItems := make([]string, nItems)
			wrongItems := make([]string, nItems)
			for i := 0; i < nItems; i++ {
				recItems[i] = fmt.Sprintf("sku-%04d", i+1)
				liveItems[i] = fmt.Sprintf("sku-%04d", nItems-i)
				wrongItems[i] = fmt.Sprintf("sku-%04d", nItems-i)
			}
			wrongItems[0] = "sku-9999"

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

			targetUID := "30080000-0000-4000-8000-000000000001"
			multiUID := "30080000-0000-4000-8000-000000000002"
			poolNames := make([]string, 0, 600)
			addListMock := func(name, uid string, items []string, extra string, ts time.Time, consume models.ConsumeMode) {
				resp := "list-row-" + uid
				m := makeHTTPWindowMock(name, http.MethodPost, "http://127.0.0.1:8097/own/items", resp, ts)
				m.Spec.HTTPReq.Header = map[string]string{
					"Host":         "127.0.0.1:8097",
					"Content-Type": "application/json",
				}
				m.Spec.HTTPReq.Body = make1759ListBody(uid, items, extra)
				m.Spec.HTTPResp.Header = map[string]string{
					"Content-Type":   "text/plain",
					"Content-Length": fmt.Sprintf("%d", len(resp)),
				}
				m.TestModeInfo.Lifetime = models.LifetimeSession
				m.TestModeInfo.LifetimeDerived = true
				m.TestModeInfo.Consume = consume
				if err := disk.Add(m); err != nil {
					t.Fatal(err)
				}
				poolNames = append(poolNames, name)
			}
			// 1 copy of targetUID (for 1-caller test) + 220 copies of multiUID (>64 to test len(hits)>64 & 200c concurrency) + 300 bg mocks (>= 257).
			addListMock("p1-target", targetUID, recItems, "", base.Add(45*time.Second), models.ConsumeReuse)
			for i := 0; i < 220; i++ {
				addListMock(fmt.Sprintf("p1-multi-%03d", i+1), multiUID, recItems, "", base.Add(46*time.Second+time.Duration(i)*time.Millisecond), models.ConsumeReuse)
			}
			for i := 0; i < 300; i++ {
				uid := fmt.Sprintf("30080000-0000-4000-8000-00000001%04x", i+1)
				other := append([]string(nil), recItems...)
				other[0] = fmt.Sprintf("other-%04d", i+1)
				addListMock(fmt.Sprintf("p1-bg-%03d", i+1), uid, other, "", base.Add(50*time.Second+time.Duration(i)*10*time.Millisecond), models.ConsumeReuse)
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
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(300*time.Second))
			mm.ServeExactWorker(poolNames)
			mm.ServeExactTest("tc-1", []*models.Mock{tc1})
			mm.CloseActiveTestWindow()
			mm.ServeExactPool("gap-1", poolNames)
			db := &counting1730DB{MockManager: mm}

			// 1 caller: reordered list must be served (200) via full matcher.
			code, _, body := sendRealDoorHTTP(t, h, db, http.MethodPost, "http://127.0.0.1:8097/own/items", make1759ListBody(targetUID, liveItems, ""))
			if code != http.StatusOK || strings.TrimSpace(body) != "list-row-"+targetUID {
				t.Fatalf("[items_%d 1c reordered] want 200 list-row-%s, got code=%d body=%q", nItems, targetUID, code, strings.TrimSpace(body))
			}

			// Negative ("never as an answer"): different item must be refused (502).
			badCode, _, _ := sendRealDoorHTTP(t, h, db, http.MethodPost, "http://127.0.0.1:8097/own/items", make1759ListBody(targetUID, wrongItems, ""))
			if badCode == http.StatusOK {
				t.Fatalf("[items_%d 1c wrong-item] must be refused, got 200", nItems)
			}

			// 200 concurrent callers on multiUID (100 copies > 64) with reordered list:
			// must finish fast with zero giant off-heap walks.
			db.streamCalls.Store(0)
			db.streamMocks.Store(0)
			var okCount, wrongCount atomic.Int32
			start := make(chan struct{})
			var wg sync.WaitGroup
			t0 := time.Now()
			for i := 0; i < 200; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					c, _, b := sendRealDoorHTTP(t, h, db, http.MethodPost, "http://127.0.0.1:8097/own/items", make1759ListBody(multiUID, liveItems, ""))
					if c == http.StatusOK && strings.TrimSpace(b) == "list-row-"+multiUID {
						okCount.Add(1)
					} else {
						wrongCount.Add(1)
					}
				}()
			}
			close(start)
			wg.Wait()
			elapsed := time.Since(t0)
			t.Logf("[17:59 items_%d 200c >64-copies] wall=%v streamCalls=%d streamMocks=%d ok=%d wrong=%d",
				nItems, elapsed, db.streamCalls.Load(), db.streamMocks.Load(), okCount.Load(), wrongCount.Load())
			if okCount.Load() != 200 || wrongCount.Load() != 0 {
				t.Errorf("[items_%d 200c] want 200/200 ok, got ok=%d wrong=%d", nItems, okCount.Load(), wrongCount.Load())
			}
			if db.streamCalls.Load() > 0 {
				t.Errorf("[items_%d 200c] len(hits)>64 bailed to slow-path off-heap walk: streamCalls=%d streamMocks=%d",
					nItems, db.streamCalls.Load(), db.streamMocks.Load())
			}
			// Wall bound stays at 1s in normal builds; under -race, assert
			// answers, race-freedom, and streamCalls==0 without checking wall time.
			if !httpTestRaceOn && elapsed > 1*time.Second {
				t.Errorf("[items_%d 200c] exceeded 1s: wall=%v", nItems, elapsed)
			}
		})
	}
}

// TestHTTP_1759_ReorderedJSONList_EdgeCases verifies the four real edge cases
// on reordered JSON lists:
//  1. Unsafe ephemeral field (request_id) beside reordered list -> 200.
//  2. Canonical numeric equivalence ([1, 2, 3] vs [3, 2, 1.0]) -> 200.
//  3. Open test own-row #3 matched with reordered list among 5 own rows -> 200.
//  4. Other-pause UUID with reordered list + 1 marked mock -> 502 refused (0 marked leaks).
//  5. Closed Test-1 UUID with reordered list in open Test-2 -> 502 refused (0 fallbackOwn steals).
func TestHTTP_1759_ReorderedJSONList_EdgeCases(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(24 * time.Hour)
	wins := []models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(40 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(120 * time.Second), End: base.Add(140 * time.Second)},
		{TestCase: "tc-3", Start: base.Add(220 * time.Second), End: base.Add(240 * time.Second)},
	}
	h := httpparser.New(zap.NewNop())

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

	mkCustom := func(name, reqBody, respBody string, ts time.Time, perTest, marked bool) *models.Mock {
		m := makeHTTPWindowMock(name, http.MethodPost, "http://127.0.0.1:8097/own/edge", respBody, ts)
		m.Spec.HTTPReq.Header = map[string]string{
			"Host":         "127.0.0.1:8097",
			"Content-Type": "application/json",
		}
		m.Spec.HTTPReq.Body = reqBody
		m.Spec.HTTPResp.Header = map[string]string{
			"Content-Type":   "text/plain",
			"Content-Length": fmt.Sprintf("%d", len(respBody)),
		}
		if marked {
			m.Spec.ReqBodyNoise = map[string][]string{"body.id": {}}
		}
		if perTest {
			m.TestModeInfo.IsFiltered = true
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.LifetimeDerived = true
			m.TestModeInfo.Consume = models.ConsumeCursorSaturate
		} else {
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.LifetimeDerived = true
			m.TestModeInfo.Consume = models.ConsumeReuse
		}
		return m
	}

	poolNames := make([]string, 0, 400)
	addPool := func(m *models.Mock) {
		if err := disk.Add(m); err != nil {
			t.Fatal(err)
		}
		poolNames = append(poolNames, m.Name)
	}

	// 1 marked startup recording (1900001).
	startUID := "679ca37c-dcf8-4c78-a3e0-fb675dad0b83"
	addPool(mkCustom("startup-1900001", fmt.Sprintf(`{"id":%q,"items":["a","b","c"]}`, startUID), "marked-1900001", base.Add(5*time.Second), false, true))

	// Case 1: unsafe request_id beside reordered list.
	reqIDUID := "30081000-0000-4000-8000-000000000001"
	addPool(mkCustom("p1-reqid", fmt.Sprintf(`{"id":%q,"request_id":"req-old-1","items":["a","b","c"]}`, reqIDUID), "ok-reqid", base.Add(45*time.Second), false, false))

	// Case 2: numeric canonicalization [1, 2, 3] vs [3, 2, 1.0].
	numUID := "30081000-0000-4000-8000-000000000002"
	addPool(mkCustom("p1-num", fmt.Sprintf(`{"id":%q,"nums":[1,2,3]}`, numUID), "ok-num", base.Add(46*time.Second), false, false))

	// Case 4: other-pause (Pause 2) UUID with list.
	p2UID := "30081000-0000-4000-8000-000000000004"
	addPool(mkCustom("p2-other", fmt.Sprintf(`{"id":%q,"items":["a","b","c"]}`, p2UID), "p2-row", base.Add(150*time.Second), false, false))

	// Case 5: closed Test-1 per-test recording with UUID + list.
	tc1ClosedUID := "30081000-0000-4000-8000-000000000005"
	if err := disk.Add(mkCustom("tc1-closed-list", fmt.Sprintf(`{"id":%q,"items":["a","b","c"]}`, tc1ClosedUID), "tc1-closed-row", base.Add(30*time.Second), true, false)); err != nil {
		t.Fatal(err)
	}

	// Case 3: 5 own rows in Test-2 (own-3 will be called with reordered list).
	tc2Own := make([]*models.Mock, 0, 5)
	var own3UID string
	for i := 0; i < 5; i++ {
		uid := fmt.Sprintf("30082000-0000-4000-8000-00000000%04x", i+1)
		if i == 2 {
			own3UID = uid
		}
		om := mkCustom(fmt.Sprintf("tc2-own-%d", i+1), fmt.Sprintf(`{"id":%q,"items":["x1","x2","x3"]}`, uid), fmt.Sprintf("tc2-own-row-%d", i+1), base.Add(time.Duration(122+i)*time.Second), true, false)
		tc2Own = append(tc2Own, om)
		if err := disk.Add(om); err != nil {
			t.Fatal(err)
		}
	}

	// Case 6 (R3 B2 + B3): undated no-UUID read-only POST /_search list
	// recorded in Pause 1, reordered in Pause 2 (>= 257 resident mocks).
	p1Search := mkCustom("p1-undated-tags", `{"tags":["alpha","beta","gamma"]}`, "ok-p1-tags", base.Add(47*time.Second), false, false)
	p1Search.Spec.HTTPReq.URL = "http://127.0.0.1:8097/own/_search"
	addPool(p1Search)
	for i := 0; i < 260; i++ {
		bg := mkCustom(fmt.Sprintf("p1-search-bg-%03d", i+1), fmt.Sprintf(`{"tags":["s-%d","t-%d","u-%d"]}`, i, i, i), "bg-search", base.Add(48*time.Second+time.Duration(i)*time.Millisecond), false, false)
		bg.Spec.HTTPReq.URL = "http://127.0.0.1:8097/own/_search"
		addPool(bg)
	}

	// Background fillers (>= 257).
	for i := 0; i < 300; i++ {
		uid := fmt.Sprintf("30089000-0000-4000-8000-00000000%04x", i+1)
		addPool(mkCustom(fmt.Sprintf("p1-bg-%03d", i+1), fmt.Sprintf(`{"id":%q,"items":["f-%d","g-%d","h-%d"]}`, uid, i, i, i), "bg-"+uid, base.Add(50*time.Second+time.Duration(i)*10*time.Millisecond), false, false))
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

	t.Run("unsafe_request_id_beside_reordered_list", func(t *testing.T) {
		c, _, b := sendRealDoorHTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/own/edge",
			fmt.Sprintf(`{"id":%q,"request_id":"req-new-999","items":["c","a","b"]}`, reqIDUID))
		if c != http.StatusOK || strings.TrimSpace(b) != "ok-reqid" {
			t.Errorf("want 200 ok-reqid, got code=%d body=%q", c, strings.TrimSpace(b))
		}
	})

	t.Run("numeric_1_vs_1_0_reordered_list", func(t *testing.T) {
		c, _, b := sendRealDoorHTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/own/edge",
			fmt.Sprintf(`{"id":%q,"nums":[3,2,1.0]}`, numUID))
		if c != http.StatusOK || strings.TrimSpace(b) != "ok-num" {
			t.Errorf("want 200 ok-num, got code=%d body=%q", c, strings.TrimSpace(b))
		}
	})

	t.Run("other_pause_uuid_reordered_refused_not_marked", func(t *testing.T) {
		c, _, b := sendRealDoorHTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/own/edge",
			fmt.Sprintf(`{"id":%q,"items":["c","b","a"]}`, p2UID))
		if c == http.StatusOK {
			t.Errorf("other-pause UUID with reordered list MUST be refused (0 marked leaks), got code=%d body=%q", c, strings.TrimSpace(b))
		}
	})

	// Open Test-2 for Cases 3 & 5.
	mm.ServeExactTest("tc-2", tc2Own)

	t.Run("open_test_own3_reordered_list", func(t *testing.T) {
		c, _, b := sendRealDoorHTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/own/edge",
			fmt.Sprintf(`{"id":%q,"items":["x3","x1","x2"]}`, own3UID))
		if c != http.StatusOK || strings.TrimSpace(b) != "tc2-own-row-3" {
			t.Errorf("open test own-3 reordered list MUST match tc2-own-row-3, got code=%d body=%q", c, strings.TrimSpace(b))
		}
	})

	t.Run("closed_tc1_uuid_reordered_list_refused_in_open_tc2", func(t *testing.T) {
		c, _, b := sendRealDoorHTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/own/edge",
			fmt.Sprintf(`{"id":%q,"items":["c","a","b"]}`, tc1ClosedUID))
		if c == http.StatusOK {
			t.Errorf("closed tc-1 UUID with reordered list MUST be refused in open tc-2 (no fallbackOwn steal), got code=%d body=%q", c, strings.TrimSpace(b))
		}
	})

	// Close tc-2 and enter Pause 2 (gap-2): verify R3 B2 (undated no-UUID
	// reordered list recorded in Pause 1 still forwards to match.go and serves).
	mm.CloseActiveTestWindow()
	mm.ServeExactPool("gap-2", poolNames)
	t.Run("pause2_undated_reordered_list_from_pause1", func(t *testing.T) {
		c, _, b := sendRealDoorHTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/own/_search",
			`{"tags":["gamma","alpha","beta"]}`)
		if c != http.StatusOK || strings.TrimSpace(b) != "ok-p1-tags" {
			t.Errorf("Pause-2 undated no-UUID reordered list recorded in Pause 1 MUST be forwarded to full matcher and served, got code=%d body=%q", c, strings.TrimSpace(b))
		}
	})
}
