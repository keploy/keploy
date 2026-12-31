package http_test

import (
	"fmt"
	"net/http"
	"net/url"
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

type countingPostFindDB struct {
	*proxy.MockManager
	streamCalls atomic.Int64
	streamMocks atomic.Int64
}

func (c *countingPostFindDB) StreamWindowOffHeapCohort(kind models.Kind, keys []string, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	c.streamCalls.Add(1)
	return c.MockManager.StreamWindowOffHeapCohort(kind, keys, chunkSize, func(chunk []*models.Mock) bool {
		c.streamMocks.Add(int64(len(chunk)))
		return visit(chunk)
	})
}

func (c *countingPostFindDB) StreamWindowOffHeapCohortPartitioned(
	kind models.Kind,
	keys []string,
	chunkSize int,
	deferName func(name string) bool,
	visitPrimary func(chunk []*models.Mock) bool,
	between func() bool,
	visitDeferred func(chunk []*models.Mock) bool,
) error {
	c.streamCalls.Add(1)
	return c.MockManager.StreamWindowOffHeapCohortPartitioned(kind, keys, chunkSize, deferName,
		func(chunk []*models.Mock) bool {
			c.streamMocks.Add(int64(len(chunk)))
			return visitPrimary(chunk)
		},
		between,
		func(chunk []*models.Mock) bool {
			c.streamMocks.Add(int64(len(chunk)))
			return visitDeferred(chunk)
		},
	)
}

func makePostFind(name, method, rawURL, reqBody, resp string, ts time.Time, perTest bool) *models.Mock {
	m := makeHTTPWindowMock(name, method, rawURL, resp, ts)
	m.Spec.HTTPReq.Header = map[string]string{
		"Host": "127.0.0.1:8097",
	}
	if reqBody != "" {
		m.Spec.HTTPReq.Header["Content-Type"] = "application/json"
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
		"Content-Type":   "application/json",
		"Content-Length": fmt.Sprintf("%d", len(resp)),
	}
	if perTest {
		m.TestModeInfo.IsFiltered = true
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.TestModeInfo.LifetimeDerived = true
		m.TestModeInfo.Consume = models.ConsumeCursorSaturate
	} else {
		m.TestModeInfo.Lifetime = models.LifetimeSession
		m.TestModeInfo.LifetimeDerived = true
		m.TestModeInfo.Consume = models.ConsumeReuse
	}
	return m
}

func TestHTTP_PostFindBodyUUID_OpenTest_OwnRowsServedAtomicallyZeroWalk(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(24 * time.Hour)
	wins := []models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(40 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(120 * time.Second), End: base.Add(140 * time.Second)},
	}

	buildOpenEnv := func(t *testing.T, outsideN int, tc1Extra, tc2Own []*models.Mock) *countingPostFindDB {
		t.Helper()
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		tc1 := makeHTTPWindowMock("tc1-seed", "GET", "http://127.0.0.1:8097/tc1", `{"tc":1}`, base.Add(25*time.Second))
		tc1.TestModeInfo.IsFiltered = true
		tc1.TestModeInfo.Lifetime = models.LifetimePerTest
		tc1.TestModeInfo.LifetimeDerived = true
		if err := disk.Add(tc1); err != nil {
			t.Fatal(err)
		}
		for _, m := range tc1Extra {
			if err := disk.Add(m); err != nil {
				t.Fatal(err)
			}
		}

		poolNames := make([]string, 0, outsideN)
		for i := 0; i < outsideN; i++ {
			uid := fmt.Sprintf("550e8400-e29b-41d4-a716-446655%06x", i+1)
			m := makePostFind(
				fmt.Sprintf("bg-find-%04d", i), "POST", "http://127.0.0.1:8097/own/find",
				fmt.Sprintf(`{"id":%q,"before":"2026-12-27"}`, uid),
				fmt.Sprintf(`{"id":%q,"val":"row-%d"}`, uid, i),
				base.Add(50*time.Second+time.Duration(i)*time.Microsecond), false,
			)
			if err := disk.Add(m); err != nil {
				t.Fatal(err)
			}
			poolNames = append(poolNames, m.Name)
		}
		for _, om := range tc2Own {
			if err := disk.Add(om); err != nil {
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
		tc1All := append([]*models.Mock{tc1}, tc1Extra...)
		mm.ServeExactTest("tc-1", tc1All)
		mm.CloseActiveTestWindow()
		mm.ServeExactPool("gap-1", poolNames)
		mm.ServeExactTest("tc-2", tc2Own)
		return &countingPostFindDB{MockManager: mm}
	}

	t.Run("200_callers_new_uuid_serves_5_own_atomically_195_refused_zero_walk", func(t *testing.T) {
		ownMocks := make([]*models.Mock, 0, 5)
		for i := 0; i < 5; i++ {
			uid := fmt.Sprintf("6ba7b810-9dad-41d1-80b4-00c04fd4%04x", i+1)
			ownMocks = append(ownMocks, makePostFind(
				fmt.Sprintf("own-find-%d", i), "POST", "http://127.0.0.1:8097/own/find",
				fmt.Sprintf(`{"id":%q,"before":"2026-12-27"}`, uid),
				fmt.Sprintf(`{"id":%q,"val":"own-%d"}`, uid, i),
				base.Add(125*time.Second+time.Duration(i)*time.Millisecond), true,
			))
		}
		db := buildOpenEnv(t, 4500, nil, ownMocks)
		h := httpparser.New(zap.NewNop())

		const callers = 200
		var wg sync.WaitGroup
		var mu sync.Mutex
		served := 0
		refused := 0
		seenOwn := make(map[string]int, 5)
		t0 := time.Now()
		for c := 0; c < callers; c++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				liveUID := fmt.Sprintf("7c9e6679-7425-40de-944b-e07fc1%06x", idx+1)
				reqBody := fmt.Sprintf(`{"id":%q,"before":"2026-12-28"}`, liveUID)
				code, _, body := sendRealDoorHTTP(t, h, db, http.MethodPost,
					"http://127.0.0.1:8097/own/find", reqBody)
				mu.Lock()
				if code == http.StatusOK {
					served++
					for i := 0; i < 5; i++ {
						tag := fmt.Sprintf(`"own-%d"`, i)
						if strings.Contains(body, tag) {
							seenOwn[tag]++
						}
					}
				} else {
					refused++
				}
				mu.Unlock()
			}(c)
		}
		wg.Wait()
		t.Logf("POST /own/find open 200c: served=%d refused=%d uniqueOwn=%d streamCalls=%d streamMocks=%d wall=%s",
			served, refused, len(seenOwn), db.streamCalls.Load(), db.streamMocks.Load(), time.Since(t0))
		if served != 5 || refused != callers-5 || len(seenOwn) != 5 {
			t.Fatalf("want served=5 refused=195 uniqueOwn=5, got served=%d refused=%d seenOwn=%v", served, refused, seenOwn)
		}
		if db.streamCalls.Load() != 0 || db.streamMocks.Load() != 0 {
			t.Fatalf("open test POST /own/find walked giant cohort: streamCalls=%d streamMocks=%d", db.streamCalls.Load(), db.streamMocks.Load())
		}
	})

	t.Run("one_caller_open_test_echoed_id_own_read_and_write_served", func(t *testing.T) {
		ownPost := makePostFind(
			"own-find-echo", "POST", "http://127.0.0.1:8097/own/find",
			`{"id":"6ba7b810-9dad-41d1-80b4-00c04fd40001","before":"2026-12-27"}`,
			`{"id":"6ba7b810-9dad-41d1-80b4-00c04fd40001","val":"own-post"}`,
			base.Add(125*time.Second), true,
		)
		ownWrite := makePostFind(
			"own-write-echo", "POST", "http://127.0.0.1:8097/own/save",
			`{"id":"6ba7b810-9dad-41d1-80b4-00c04fd40002","before":"2026-12-27"}`,
			`{"saved":"6ba7b810-9dad-41d1-80b4-00c04fd40002"}`,
			base.Add(126*time.Second), true,
		)
		db := buildOpenEnv(t, 300, nil, []*models.Mock{ownPost, ownWrite})
		h := httpparser.New(zap.NewNop())

		codeR, _, bodyR := sendRealDoorHTTP(t, h, db, http.MethodPost,
			"http://127.0.0.1:8097/own/find",
			`{"id":"7c9e6679-7425-40de-944b-e07fc1000001","before":"2026-12-28"}`)
		if codeR != http.StatusOK || !strings.Contains(bodyR, "own-post") {
			t.Fatalf("one caller open echoed-id POST /own/find: got (%d, %q), want 200 own-post", codeR, bodyR)
		}
		codeW, _, bodyW := sendRealDoorHTTP(t, h, db, http.MethodPost,
			"http://127.0.0.1:8097/own/save",
			`{"id":"7c9e6679-7425-40de-944b-e07fc1000002","before":"2026-12-28"}`)
		if codeW != http.StatusOK || !strings.Contains(bodyW, "saved") {
			t.Fatalf("one caller open echoed-id write: got (%d, %q), want 200 saved", codeW, bodyW)
		}
	})

	t.Run("recorded_outside_and_other_test_uuid_never_steals_open_own_row", func(t *testing.T) {
		tc1UID := "990e8400-e29b-41d4-a716-446655000099"
		tc1Rec := makePostFind(
			"tc1-find-only", "POST", "http://127.0.0.1:8097/own/find",
			fmt.Sprintf(`{"id":%q,"before":"2026-12-27"}`, tc1UID),
			fmt.Sprintf(`{"id":%q,"val":"tc1-row"}`, tc1UID),
			base.Add(26*time.Second), true,
		)
		ownRec := makePostFind(
			"tc2-own-only", "POST", "http://127.0.0.1:8097/own/find",
			`{"id":"6ba7b810-9dad-41d1-80b4-00c04fd40001","before":"2026-12-27"}`,
			`{"id":"6ba7b810-9dad-41d1-80b4-00c04fd40001","val":"tc2-own"}`,
			base.Add(125*time.Second), true,
		)
		db := buildOpenEnv(t, 300, []*models.Mock{tc1Rec}, []*models.Mock{ownRec})
		h := httpparser.New(zap.NewNop())

		// 1. UUID recorded in visible outside pool -> gets its OWN outside row (row-1), NOT tc2-own.
		bgUID := "550e8400-e29b-41d4-a716-446655000002"
		codeB, _, bodyB := sendRealDoorHTTP(t, h, db, http.MethodPost,
			"http://127.0.0.1:8097/own/find",
			fmt.Sprintf(`{"id":%q,"before":"2026-12-28"}`, bgUID))
		if codeB != http.StatusOK || !strings.Contains(bodyB, `"row-1"`) {
			t.Fatalf("recorded outside UUID in open test got (%d, %q), want row-1", codeB, bodyB)
		}

		// 2. UUID recorded in another test (tc-1, hidden from tc-2) -> REFUSED, never steals tc2-own.
		codeH, _, bodyH := sendRealDoorHTTP(t, h, db, http.MethodPost,
			"http://127.0.0.1:8097/own/find",
			fmt.Sprintf(`{"id":%q,"before":"2026-12-28"}`, tc1UID))
		if codeH == http.StatusOK {
			t.Fatalf("UUID recorded in another test tc-1 stole a row in tc-2: got (200, %q), want 502", bodyH)
		}
	})

	t.Run("one_caller_8_sequential_new_uuids_5_own_reads_1_own_write_with_giant_outside", func(t *testing.T) {
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		tc1 := makeHTTPWindowMock("tc1-seed", "GET", "http://127.0.0.1:8097/tc1", `{"tc":1}`, base.Add(25*time.Second))
		tc1.TestModeInfo.IsFiltered = true
		tc1.TestModeInfo.Lifetime = models.LifetimePerTest
		tc1.TestModeInfo.LifetimeDerived = true
		if err := disk.Add(tc1); err != nil {
			t.Fatal(err)
		}

		poolNames := make([]string, 0, 1000)
		for i := 0; i < 500; i++ {
			uidR := fmt.Sprintf("550e8400-e29b-41d4-a716-446655%06x", i+1)
			mr := makePostFind(
				fmt.Sprintf("bg-read-%04d", i), "POST", "http://127.0.0.1:8097/own/find",
				fmt.Sprintf(`{"id":%q,"before":"2026-12-27"}`, uidR),
				fmt.Sprintf(`{"id":%q,"val":"row-%d"}`, uidR, i),
				base.Add(50*time.Second+time.Duration(i)*time.Microsecond), false,
			)
			if err := disk.Add(mr); err != nil {
				t.Fatal(err)
			}
			poolNames = append(poolNames, mr.Name)

			uidW := fmt.Sprintf("660e8400-e29b-41d4-a716-446655%06x", i+1)
			mw := makePostFind(
				fmt.Sprintf("bg-write-%04d", i), "POST", "http://127.0.0.1:8097/own/write",
				fmt.Sprintf(`{"id":%q,"before":"2026-12-27"}`, uidW),
				fmt.Sprintf(`{"id":%q,"ok":true}`, uidW),
				base.Add(55*time.Second+time.Duration(i)*time.Microsecond), false,
			)
			if err := disk.Add(mw); err != nil {
				t.Fatal(err)
			}
			poolNames = append(poolNames, mw.Name)
		}

		tc2Own := make([]*models.Mock, 0, 6)
		for i := 0; i < 5; i++ {
			uid := fmt.Sprintf("6ba7b810-9dad-41d1-80b4-00c04fd4%04x", i+1)
			om := makePostFind(
				fmt.Sprintf("own-read-%d", i), "POST", "http://127.0.0.1:8097/own/find",
				fmt.Sprintf(`{"id":%q,"before":"2026-12-27"}`, uid),
				fmt.Sprintf(`{"id":%q,"val":"own-%d"}`, uid, i),
				base.Add(125*time.Second+time.Duration(i)*time.Millisecond), true,
			)
			if err := disk.Add(om); err != nil {
				t.Fatal(err)
			}
			tc2Own = append(tc2Own, om)
		}
		ownW := makePostFind(
			"own-write-0", "POST", "http://127.0.0.1:8097/own/write",
			`{"id":"62af2092-9dad-41d1-80b4-00c04fd40001","before":"2026-12-27"}`,
			`{"id":"62af2092-9dad-41d1-80b4-00c04fd40001","ok":true}`,
			base.Add(126*time.Second), true,
		)
		// Default single-consume per-test write.
		ownW.TestModeInfo.Consume = 0
		if err := disk.Add(ownW); err != nil {
			t.Fatal(err)
		}
		tc2Own = append(tc2Own, ownW)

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
		mm.ServeExactTest("tc-2", tc2Own)

		h := httpparser.New(zap.NewNop())
		readOK := 0
		for i := 0; i < 8; i++ {
			uid := fmt.Sprintf("7c9e6679-7425-40de-944b-e07fc1%06x", i+1)
			code, _, body := sendRealDoorHTTP(t, h, mm, http.MethodPost,
				"http://127.0.0.1:8097/own/find",
				fmt.Sprintf(`{"id":%q,"before":"2026-12-28"}`, uid))
			if code == http.StatusOK {
				readOK++
				t.Logf("read[%d] OK: %s", i, strings.TrimSpace(body))
			}
		}
		writeOK := 0
		for i := 0; i < 8; i++ {
			uid := fmt.Sprintf("8c9e6679-7425-40de-944b-e07fc1%06x", i+1)
			code, _, body := sendRealDoorHTTP(t, h, mm, http.MethodPost,
				"http://127.0.0.1:8097/own/write",
				fmt.Sprintf(`{"id":%q,"before":"2026-12-28"}`, uid))
			if code == http.StatusOK {
				writeOK++
				t.Logf("write[%d] OK: %s", i, strings.TrimSpace(body))
			}
		}
		if readOK != 5 {
			t.Fatalf("open test 1c 8 new-UUID reads: served=%d want=5", readOK)
		}
		if writeOK != 1 {
			t.Fatalf("open test 1c 8 new-UUID writes: served=%d want=1", writeOK)
		}
	})
}

// TestHTTP_List20_RecordedIDAt150Of300_OpenTest_200Callers verifies that a
// 20-element JSON list body with 300 outside recordings never caps or buries a
// recorded UUID at position 150 behind earlier different-UUID recordings under
// 200 concurrent callers with a test open (with and without own rows) and
// between tests, for reads, echoed writes, and bare-receipt writes.
func TestHTTP_List20_RecordedIDAt150Of300_OpenTest_200Callers(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(24 * time.Hour)
	wins := []models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(30 * time.Second), End: base.Add(40 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(120 * time.Second), End: base.Add(140 * time.Second)},
	}
	makeItems20 := func(seed int) string {
		var sb strings.Builder
		sb.WriteByte('[')
		for i := 0; i < 20; i++ {
			if i > 0 {
				sb.WriteByte(',')
			}
			fmt.Fprintf(&sb, `"item-%02d"`, i)
		}
		sb.WriteByte(']')
		_ = seed
		return sb.String()
	}
	items20 := makeItems20(0)
	targetIdx := 150
	targetReadUID := fmt.Sprintf("550e8400-e29b-41d4-a716-446655%06x", targetIdx)
	targetWriteUID := fmt.Sprintf("650e8400-e29b-41d4-a716-446655%06x", targetIdx)

	type tcSpec struct {
		name      string
		openTest  bool
		withOwn   bool
		bareWrite bool
	}
	cases := []tcSpec{
		{name: "open_no_own_read_and_echo_write", openTest: true, withOwn: false, bareWrite: false},
		{name: "open_with_own_read_and_echo_write", openTest: true, withOwn: true, bareWrite: false},
		{name: "open_no_own_bare_write_exact_150_wins", openTest: true, withOwn: false, bareWrite: true},
		{name: "gap_read_and_bare_write_exact_150_wins", openTest: false, withOwn: false, bareWrite: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 32<<20)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(16 << 20)
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
			disk.SetIndexBudget(16 << 20)
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

			tc1 := makePostFind("tc1-seed", "GET", "http://127.0.0.1:8097/seed", "", `{"ok":1}`, base.Add(35*time.Second), true)
			if err := disk.Add(tc1); err != nil {
				t.Fatal(err)
			}
			poolNames := make([]string, 0, 600)
			for i := 0; i < 300; i++ {
				uidR := fmt.Sprintf("550e8400-e29b-41d4-a716-446655%06x", i)
				mr := makePostFind(
					fmt.Sprintf("bg-list20-read-%04d", i), "POST", "http://127.0.0.1:8097/list20/_search",
					fmt.Sprintf(`{"id":%q,"items":%s,"day":"2026-12-27"}`, uidR, items20),
					fmt.Sprintf(`{"id":%q,"pos":%d}`, uidR, i),
					base.Add(50*time.Second+time.Duration(i)*time.Millisecond), false,
				)
				if err := disk.Add(mr); err != nil {
					t.Fatal(err)
				}
				poolNames = append(poolNames, mr.Name)

				uidW := fmt.Sprintf("650e8400-e29b-41d4-a716-446655%06x", i)
				wResp := fmt.Sprintf(`{"id":%q,"pos":%d}`, uidW, i)
				if tc.bareWrite {
					wResp = `{"ok":true}`
				}
				mw := makePostFind(
					fmt.Sprintf("bg-list20-write-%04d", i), "POST", "http://127.0.0.1:8097/list20/write",
					fmt.Sprintf(`{"id":%q,"items":%s,"day":"2026-12-27"}`, uidW, items20),
					wResp,
					base.Add(55*time.Second+time.Duration(i)*time.Millisecond), false,
				)
				if err := disk.Add(mw); err != nil {
					t.Fatal(err)
				}
				poolNames = append(poolNames, mw.Name)
			}

			var tc2Own []*models.Mock
			if tc.withOwn {
				for i := 0; i < 5; i++ {
					uid := fmt.Sprintf("750e8400-e29b-41d4-a716-446655%06x", i+1)
					om := makePostFind(
						fmt.Sprintf("own-list20-read-%d", i), "POST", "http://127.0.0.1:8097/list20/_search",
						fmt.Sprintf(`{"id":%q,"items":%s,"day":"2026-12-27"}`, uid, items20),
						fmt.Sprintf(`{"id":%q,"owner":"own","pos":%d}`, uid, i),
						base.Add(125*time.Second+time.Duration(i)*time.Millisecond), true,
					)
					if err := disk.Add(om); err != nil {
						t.Fatal(err)
					}
					tc2Own = append(tc2Own, om)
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
			if tc.openTest {
				mm.ServeExactTest("tc-2", tc2Own)
			}

			h := httpparser.New(zap.NewNop())
			// Check both 1 caller and 200 concurrent callers with today's date
			// ("2026-12-28" vs recorded "2026-12-27") as well as same day.
			for _, liveDay := range []string{"2026-12-28", "2026-12-27"} {
				code1, _, body1 := sendRealDoorHTTP(t, h, mm, http.MethodPost,
					"http://127.0.0.1:8097/list20/_search",
					fmt.Sprintf(`{"id":%q,"items":%s,"day":%q}`, targetReadUID, items20, liveDay))
				if code1 != http.StatusOK || !strings.Contains(body1, `"pos":150`) || !strings.Contains(body1, targetReadUID) {
					t.Fatalf("list20 read #150 1c day=%s: status=%d body=%q", liveDay, code1, body1)
				}
				const callers = 200
				var readOK, readWrong atomic.Int64
				var sampleWrong atomic.Value
				var wg sync.WaitGroup
				start := make(chan struct{})
				for i := 0; i < callers; i++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						code, _, body := sendRealDoorHTTP(t, h, mm, http.MethodPost,
							"http://127.0.0.1:8097/list20/_search",
							fmt.Sprintf(`{"id":%q,"items":%s,"day":%q}`, targetReadUID, items20, liveDay))
						if code == http.StatusOK && strings.Contains(body, `"pos":150`) && strings.Contains(body, targetReadUID) {
							readOK.Add(1)
						} else {
							readWrong.Add(1)
							sampleWrong.CompareAndSwap(nil, fmt.Sprintf("code=%d body=%q", code, body))
						}
					}()
				}
				close(start)
				wg.Wait()
				if readOK.Load() != callers || readWrong.Load() != 0 {
					t.Fatalf("list20 read #150 200c day=%s: ok=%d wrong=%d want ok=%d wrong=0 sample=%v", liveDay, readOK.Load(), readWrong.Load(), callers, sampleWrong.Load())
				}
			}

			// Single write for recorded UUID at #150 with today's date must
			// claim #150 itself (never #0).
			wCode, _, wBody := sendRealDoorHTTP(t, h, mm, http.MethodPost,
				"http://127.0.0.1:8097/list20/write",
				fmt.Sprintf(`{"id":%q,"items":%s,"day":"2026-12-28"}`, targetWriteUID, items20))
			if wCode != http.StatusOK {
				t.Fatalf("list20 write #150: status=%d want=200 body=%q", wCode, wBody)
			}
			if !tc.bareWrite && (!strings.Contains(wBody, `"pos":150`) || !strings.Contains(wBody, targetWriteUID)) {
				t.Fatalf("list20 echo write #150 got wrong row: %q", wBody)
			}
			consumed := mm.GetConsumedMocks()
			found150 := false
			found0 := false
			for _, cm := range consumed {
				if cm.Name == "bg-list20-write-0150" {
					found150 = true
				}
				if cm.Name == "bg-list20-write-0000" {
					found0 = true
				}
			}
			if !found150 || found0 {
				t.Fatalf("list20 write #150 consumed wrong mock: found150=%v found0=%v", found150, found0)
			}
		})
	}
}

// TestHTTP_Mix_OtherPauseUUID_RefusedFast_And_OpenTest200c_NoWalk verifies that
// (1) between tests with 200 concurrent callers mixing 100 new UUIDs, 11
// present-pause UUIDs, and 89 UUIDs recorded once in a later pause (with
// today's date, both plain body and 1-element list), the 89 other-pause UUIDs
// are refused directly (zero app-start row 1900001 leaks, zero 30k walk); and
// (2) with a test open holding 5 own rows and 200 concurrent new-UUID callers,
// callers 1..5 each get a distinct own row and callers 6..200 refuse directly
// with zero slow-path disk walks.
func TestHTTP_Mix_OtherPauseUUID_RefusedFast_And_OpenTest200c_NoWalk(t *testing.T) {
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(24 * time.Hour)
	wins := []models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(30 * time.Second), End: base.Add(40 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(120 * time.Second), End: base.Add(140 * time.Second)},
		{TestCase: "tc-3", Start: base.Add(220 * time.Second), End: base.Add(240 * time.Second)},
	}
	for _, mode := range []string{"get_path", "plain", "list1"} {
		label := mode
		t.Run(label, func(t *testing.T) {
			disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 32<<20)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(16 << 20)
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
			disk.SetIndexBudget(16 << 20)
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

			mkReq := func(uid, day string) (string, string, string) {
				switch mode {
				case "get_path":
					return http.MethodGet, fmt.Sprintf("http://127.0.0.1:8097/own/%s?before=%s", uid, day), ""
				case "list1":
					return http.MethodPost, "http://127.0.0.1:8097/own/find", fmt.Sprintf(`{"ids":[%q],"before":%q}`, uid, day)
				default:
					return http.MethodPost, "http://127.0.0.1:8097/own/find", fmt.Sprintf(`{"id":%q,"before":%q}`, uid, day)
				}
			}
			// App-start row (1900001 analog) at Pause 0.
			startUID := "19000001-e29b-41d4-a716-446655440001"
			sMethod, sURL, sBody := mkReq(startUID, "2026-12-27")
			startMock := makePostFind("bg-start-1900001", sMethod, sURL, sBody,
				fmt.Sprintf(`{"id":%q,"row":"start-1900001"}`, startUID),
				base.Add(5*time.Second), false)
			if err := disk.Add(startMock); err != nil {
				t.Fatal(err)
			}
			tc1 := makePostFind("tc1-seed", "GET", "http://127.0.0.1:8097/seed", "", `{"ok":1}`, base.Add(35*time.Second), true)
			if err := disk.Add(tc1); err != nil {
				t.Fatal(err)
			}
			poolNames := []string{startMock.Name}
			var p1UIDs, p2UIDs []string
			numBG := 400
			if mode == "get_path" {
				// Exceed the 4096 coarse-route threshold so GET /own/<uuid>
				// exercises the giant coarse ShapeBucketIndex path (arrp-).
				numBG = 4200
			}
			for i := 0; i < numBG; i++ {
				var ts time.Time
				uid := fmt.Sprintf("550e8400-e29b-41d4-a716-446655%06x", i+1)
				if i < 50 {
					ts = base.Add(50*time.Second + time.Duration(i)*time.Microsecond)
					if len(p1UIDs) < 11 {
						p1UIDs = append(p1UIDs, uid)
					}
				} else {
					ts = base.Add(150*time.Second + time.Duration(i)*time.Microsecond)
					if len(p2UIDs) < 89 {
						p2UIDs = append(p2UIDs, uid)
					}
				}
				rMethod, rURL, rBody := mkReq(uid, "2026-12-27")
				m := makePostFind(fmt.Sprintf("bg-mix-%04d", i), rMethod, rURL, rBody,
					fmt.Sprintf(`{"id":%q,"row":"row-%d"}`, uid, i),
					ts, false)
				if err := disk.Add(m); err != nil {
					t.Fatal(err)
				}
				poolNames = append(poolNames, m.Name)
			}
			tc2Own := make([]*models.Mock, 0, 5)
			for i := 0; i < 5; i++ {
				uid := fmt.Sprintf("770e8400-e29b-41d4-a716-446655%06x", i+1)
				oMethod, oURL, oBody := mkReq(uid, "2026-12-27")
				om := makePostFind(fmt.Sprintf("own-mix-%d", i), oMethod, oURL, oBody,
					fmt.Sprintf(`{"id":%q,"owner":"own","row":"own-%d"}`, uid, i),
					base.Add(125*time.Second+time.Duration(i)*time.Millisecond), true)
				if err := disk.Add(om); err != nil {
					t.Fatal(err)
				}
				tc2Own = append(tc2Own, om)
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

			cdb := &countingPostFindDB{MockManager: mm}
			h := httpparser.New(zap.NewNop())

			// Phase 1 (between tests, Pause 1): 100 new UUIDs + 11 Pause-1 UUIDs + 89 Pause-2 UUIDs.
			type probe struct {
				uid  string
				kind string
			}
			probes := make([]probe, 0, 200)
			for i := 0; i < 100; i++ {
				probes = append(probes, probe{uid: fmt.Sprintf("890e8400-e29b-41d4-a716-446655%06x", i+1), kind: "new"})
			}
			for _, u := range p1UIDs {
				probes = append(probes, probe{uid: u, kind: "p1"})
			}
			for _, u := range p2UIDs {
				probes = append(probes, probe{uid: u, kind: "p2"})
			}
			var p1Right, p2Refused, newRefused, leakedStart, wrongAny atomic.Int64
			var wg sync.WaitGroup
			start := make(chan struct{})
			for _, pr := range probes {
				pr := pr
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					qMethod, qURL, qBody := mkReq(pr.uid, "2026-12-28")
					code, _, body := sendRealDoorHTTP(t, h, cdb, qMethod, qURL, qBody)
					if strings.Contains(body, "start-1900001") {
						leakedStart.Add(1)
					}
					switch pr.kind {
					case "p1":
						if code == http.StatusOK && strings.Contains(body, pr.uid) {
							p1Right.Add(1)
						} else {
							wrongAny.Add(1)
						}
					case "p2":
						if code == http.StatusBadGateway {
							p2Refused.Add(1)
						} else {
							wrongAny.Add(1)
						}
					case "new":
						if code == http.StatusBadGateway {
							newRefused.Add(1)
						} else {
							wrongAny.Add(1)
						}
					}
				}()
			}
			close(start)
			wg.Wait()
			if p1Right.Load() != 11 || p2Refused.Load() != 89 || newRefused.Load() != 100 || leakedStart.Load() != 0 || wrongAny.Load() != 0 {
				t.Fatalf("gap mix (%s): p1Right=%d/11 p2Refused=%d/89 newRefused=%d/100 leakedStart=%d wrong=%d streamCalls=%d",
					label, p1Right.Load(), p2Refused.Load(), newRefused.Load(), leakedStart.Load(), wrongAny.Load(), cdb.streamCalls.Load())
			}

			// Phase 2 (test open, 5 own rows): 200 concurrent DIFFERENT new UUIDs -> 5 own + 195 refused, zero stream walk.
			mm.ServeExactTest("tc-2", tc2Own)
			cdb.streamCalls.Store(0)
			var openServed, openRefused, openWrong atomic.Int64
			var wg2 sync.WaitGroup
			start2 := make(chan struct{})
			for i := 0; i < 200; i++ {
				uid := fmt.Sprintf("990e8400-e29b-41d4-a716-446655%06x", i+1)
				wg2.Add(1)
				go func() {
					defer wg2.Done()
					<-start2
					qMethod, qURL, qBody := mkReq(uid, "2026-12-28")
					code, _, body := sendRealDoorHTTP(t, h, cdb, qMethod, qURL, qBody)
					if code == http.StatusOK && strings.Contains(body, `"owner":"own"`) {
						openServed.Add(1)
					} else if code == http.StatusBadGateway {
						openRefused.Add(1)
					} else {
						openWrong.Add(1)
					}
				}()
			}
			close(start2)
			wg2.Wait()
			if openServed.Load() != 5 || openRefused.Load() != 195 || openWrong.Load() != 0 || cdb.streamCalls.Load() != 0 {
				t.Fatalf("open 200c (%s): served=%d/5 refused=%d/195 wrong=%d streamCalls=%d (want 0)",
					label, openServed.Load(), openRefused.Load(), openWrong.Load(), cdb.streamCalls.Load())
			}
		})
	}
}

// TestHTTP_FewNoiseMarks_200Callers_NoSlowPath verifies that when ~5
// recordings (or 1 marked app-start recording) out of a large set carry
// ReqBodyNoise on the indexed UUID field (both plain body and array body,
// between tests with 100 new + 100 other-pause UUIDs and with a test open,
// 1 caller and 200 concurrent callers):
//   - other-pause recorded UUIDs are ALWAYS refused (never answered by a marked
//     recording like app-start 1900001);
//   - neither plain ShapeBucketIndex nor the array index falls back to the 30k
//     slow path.
func TestHTTP_FewNoiseMarks_200Callers_NoSlowPath(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	wins := []models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(30 * time.Second), End: base.Add(40 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(120 * time.Second), End: base.Add(130 * time.Second)},
		{TestCase: "tc-5", Start: base.Add(210 * time.Second), End: base.Add(220 * time.Second)},
	}

	for _, isArray := range []bool{false, true} {
		label := "plain"
		markField := "body.id"
		if isArray {
			label = "list1"
			markField = "body.ids[]"
		}
		t.Run(label, func(t *testing.T) {
			mkBody := func(uid, day string) string {
				if isArray {
					return fmt.Sprintf(`{"ids":[%q],"before":%q}`, uid, day)
				}
				return fmt.Sprintf(`{"id":%q,"before":%q}`, uid, day)
			}
			disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 32<<20)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(16 << 20)
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

			var poolNames []string
			// App-start recording 1900001 with a natural noise mark on body.id / body.ids[].
			startUID := "19000001-e29b-41d4-a716-446655000001"
			startMock := makePostFind(
				"nm-start-1900001",
				http.MethodPost,
				"http://127.0.0.1:8097/nm/find",
				mkBody(startUID, "2026-12-27"),
				fmt.Sprintf(`{"id":%q,"owner":"start","row":"own-1900001"}`, startUID),
				base.Add(5*time.Second),
				false,
			)
			startMock.Spec.ReqBodyNoise = map[string][]string{markField: nil}
			if err := disk.Add(startMock); err != nil {
				t.Fatal(err)
			}
			poolNames = append(poolNames, startMock.Name)

			var p1UIDs, p2UIDs []string
			for i := 0; i < 320; i++ {
				uid := fmt.Sprintf("550e8400-e29b-41d4-a716-446655%06x", i+1)
				ts := base.Add(150*time.Second + time.Duration(i)*time.Microsecond)
				if i < 50 {
					ts = base.Add(50*time.Second + time.Duration(i)*time.Microsecond)
					if len(p1UIDs) < 11 {
						p1UIDs = append(p1UIDs, uid)
					}
				} else if len(p2UIDs) < 89 {
					p2UIDs = append(p2UIDs, uid)
				}
				m := makePostFind(
					fmt.Sprintf("nm-out-%04d", i),
					http.MethodPost,
					"http://127.0.0.1:8097/nm/find",
					mkBody(uid, "2026-12-27"),
					fmt.Sprintf(`{"id":%q,"owner":"bg","row":"bg-%d"}`, uid, i),
					ts,
					false,
				)
				if i >= 20 && i < 24 {
					m.Spec.ReqBodyNoise = map[string][]string{markField: nil}
				}
				if err := disk.Add(m); err != nil {
					t.Fatal(err)
				}
				poolNames = append(poolNames, m.Name)
			}
			// 5 marked per-test recordings for closed Test 5.
			for i := 0; i < 5; i++ {
				uid := fmt.Sprintf("750e8400-e29b-41d4-a716-446655%06x", i+1)
				m := makePostFind(
					fmt.Sprintf("nm-t5-%d", i),
					http.MethodPost,
					"http://127.0.0.1:8097/nm/find",
					mkBody(uid, "2026-12-27"),
					fmt.Sprintf(`{"id":%q,"owner":"t5","row":"t5-%d"}`, uid, i),
					base.Add(215*time.Second+time.Duration(i)*time.Millisecond),
					true,
				)
				m.Spec.ReqBodyNoise = map[string][]string{markField: nil}
				if err := disk.Add(m); err != nil {
					t.Fatal(err)
				}
			}
			// Test 2 own recordings (unmarked).
			tc2Own := make([]*models.Mock, 0, 5)
			for i := 0; i < 5; i++ {
				uid := fmt.Sprintf("660e8400-e29b-41d4-a716-446655%06x", i+1)
				m := makePostFind(
					fmt.Sprintf("nm-t2-%d", i),
					http.MethodPost,
					"http://127.0.0.1:8097/nm/find",
					mkBody(uid, "2026-12-27"),
					fmt.Sprintf(`{"id":%q,"owner":"own","row":"own-%d"}`, uid, i),
					base.Add(125*time.Second+time.Duration(i)*time.Millisecond),
					true,
				)
				if err := disk.Add(m); err != nil {
					t.Fatal(err)
				}
				tc2Own = append(tc2Own, m)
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
			mm.ServeExactTest("tc-1", nil)
			mm.CloseActiveTestWindow()
			mm.ServeExactPool("gap-1", poolNames)

			cdb := &countingPostFindDB{MockManager: mm}
			h := httpparser.New(zap.NewNop())

			// Warm 1 separate Pause-1 recorded UUID call (index 15, not in p1UIDs) to build the staging index once.
			warmUID := fmt.Sprintf("550e8400-e29b-41d4-a716-446655%06x", 16)
			code, _, body := sendRealDoorHTTP(t, h, cdb, http.MethodPost, "http://127.0.0.1:8097/nm/find", mkBody(warmUID, "2026-12-28"))
			if code != http.StatusOK || !strings.Contains(body, `"row":"bg-15"`) {
				t.Fatalf("warm recorded UUID (%s): got (%d, %q)", label, code, body)
			}

			// Gap 200c mix: 11 Pause-1 + 89 Pause-2 + 100 new UUIDs.
			// Pause-2 UUIDs MUST be refused (0 leaked 1900001), ZERO slow-path fallbacks, ZERO disk stream calls.
			slowBefore := httpparser.HTTPShapeBucketSlowPathCount()
			cdb.streamCalls.Store(0)
			var p1OK, p2Refused, p2Leaked atomic.Int64
			type callSpec struct {
				kind string
				uid  string
			}
			calls := make([]callSpec, 0, 200)
			for _, u := range p1UIDs {
				calls = append(calls, callSpec{"p1", u})
			}
			for _, u := range p2UIDs {
				calls = append(calls, callSpec{"p2", u})
			}
			for i := 0; i < 100; i++ {
				calls = append(calls, callSpec{"new", fmt.Sprintf("880e8400-e29b-41d4-a716-446655%06x", i+1)})
			}
			var wg sync.WaitGroup
			start := make(chan struct{})
			for _, cs := range calls {
				cs := cs
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					c, _, b := sendRealDoorHTTP(t, h, cdb, http.MethodPost, "http://127.0.0.1:8097/nm/find", mkBody(cs.uid, "2026-12-28"))
					switch cs.kind {
					case "p1":
						if c == http.StatusOK && strings.Contains(b, cs.uid) {
							p1OK.Add(1)
						}
					case "p2":
						if c == http.StatusBadGateway {
							p2Refused.Add(1)
						} else {
							p2Leaked.Add(1)
						}
					}
				}()
			}
			close(start)
			wg.Wait()
			if delta := httpparser.HTTPShapeBucketSlowPathCount() - slowBefore; p1OK.Load() != 11 || p2Refused.Load() != 89 || p2Leaked.Load() != 0 || delta != 0 || cdb.streamCalls.Load() != 0 {
				t.Fatalf("gap 200c few-noise-marks (%s): p1OK=%d/11 p2Refused=%d/89 p2Leaked=%d slowPathDelta=%d (want 0) streamCalls=%d (want 0)",
					label, p1OK.Load(), p2Refused.Load(), p2Leaked.Load(), delta, cdb.streamCalls.Load())
			}

			// Open Test 2 (5 own rows): 200 concurrent callers with new UUIDs -> 5 own rows served first, ZERO slow-path fallbacks.
			mm.ServeExactTest("tc-2", tc2Own)
			slowBefore = httpparser.HTTPShapeBucketSlowPathCount()
			cdb.streamCalls.Store(0)
			var ownServed atomic.Int64
			var wg2 sync.WaitGroup
			start2 := make(chan struct{})
			for i := 0; i < 200; i++ {
				uid := fmt.Sprintf("990e8400-e29b-41d4-a716-446655%06x", i+1)
				wg2.Add(1)
				go func() {
					defer wg2.Done()
					<-start2
					c, _, b := sendRealDoorHTTP(t, h, cdb, http.MethodPost, "http://127.0.0.1:8097/nm/find", mkBody(uid, "2026-12-28"))
					if c == http.StatusOK && strings.Contains(b, `"owner":"own"`) {
						ownServed.Add(1)
					}
				}()
			}
			close(start2)
			wg2.Wait()
			if delta := httpparser.HTTPShapeBucketSlowPathCount() - slowBefore; delta != 0 || cdb.streamCalls.Load() != 0 || ownServed.Load() != 5 {
				t.Fatalf("open 200c few-noise-marks (%s): ownServed=%d/5 slowPathDelta=%d (want 0) streamCalls=%d (want 0)",
					label, ownServed.Load(), delta, cdb.streamCalls.Load())
			}
		})
	}
}

// TestHTTP_ArrayBody_Test1ClosedUUID_NeverStealsTest2FallbackOwn verifies that
// while Test 2 is open with its own recordings, an array-body request carrying
// a UUID recorded in closed Test 1 is refused and never steals Test 2's own rows.
func TestHTTP_ArrayBody_Test1ClosedUUID_NeverStealsTest2FallbackOwn(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	wins := []models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(10 * time.Second), End: base.Add(20 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(100 * time.Second), End: base.Add(130 * time.Second)},
	}

	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 32<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(16 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	var poolNames []string
	for i := 0; i < 300; i++ {
		uid := fmt.Sprintf("550e8400-e29b-41d4-a716-446655%06x", i+1)
		m := makePostFind(
			fmt.Sprintf("arr-t1-out-%04d", i),
			http.MethodPost,
			"http://127.0.0.1:8097/arr/find",
			fmt.Sprintf(`{"ids":[%q],"before":"2026-12-27"}`, uid),
			fmt.Sprintf(`{"id":%q,"owner":"bg","row":"bg-%d"}`, uid, i),
			base.Add(30*time.Second+time.Duration(i)*time.Millisecond),
			false,
		)
		if err := disk.Add(m); err != nil {
			t.Fatal(err)
		}
		poolNames = append(poolNames, m.Name)
	}
	tc1UID := "11111111-2222-4333-8444-555555555551"
	tc1Mock := makePostFind(
		"arr-tc1-own-0",
		http.MethodPost,
		"http://127.0.0.1:8097/arr/find",
		fmt.Sprintf(`{"ids":[%q],"before":"2026-12-27"}`, tc1UID),
		fmt.Sprintf(`{"id":%q,"owner":"tc1","row":"tc1-0"}`, tc1UID),
		base.Add(15*time.Second),
		true,
	)
	if err := disk.Add(tc1Mock); err != nil {
		t.Fatal(err)
	}
	tc2Own := make([]*models.Mock, 0, 5)
	for i := 0; i < 5; i++ {
		uid := fmt.Sprintf("22222222-2222-4333-8444-55555555550%d", i)
		m := makePostFind(
			fmt.Sprintf("arr-tc2-own-%d", i),
			http.MethodPost,
			"http://127.0.0.1:8097/arr/find",
			fmt.Sprintf(`{"ids":[%q],"before":"2026-12-27"}`, uid),
			fmt.Sprintf(`{"id":%q,"owner":"tc2","row":"tc2-%d"}`, uid, i),
			base.Add(110*time.Second+time.Duration(i)*time.Millisecond),
			true,
		)
		if err := disk.Add(m); err != nil {
			t.Fatal(err)
		}
		tc2Own = append(tc2Own, m)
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
	mm.SeedRecordedWindows(wins)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	mm.SetExactPoolWindow(pw)
	mm.SetRecordedDiskStores([]*proxy.DiskMocks{disk}, nil)
	mm.SetRecordedOfKind(disk.RangeKind)
	mm.SetRecordingSource(disk.RangeKeys)
	mm.SetRecordedAll(disk.RangeAll)
	mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(300*time.Second))
	mm.ServeExactTest("tc-2", tc2Own)

	h := httpparser.New(zap.NewNop())
	code, _, body := sendRealDoorHTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/arr/find",
		fmt.Sprintf(`{"ids":[%q],"before":"2026-12-28"}`, tc1UID))
	if code != http.StatusBadGateway {
		t.Fatalf("closed Test-1 UUID during open Test-2 stole own row: got (%d, %q), want 502 refused", code, body)
	}
}

// TestHTTP_OpenTest_SameDay_EmptyOwn_NeverLeaksOutsideUUID verifies that while
// a test is open with no remaining own rows on the same calendar day, a new
// UUID read is refused rather than leaking an outside recording.
func TestHTTP_OpenTest_SameDay_EmptyOwn_NeverLeaksOutsideUUID(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	wins := []models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(10 * time.Second), End: base.Add(20 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(100 * time.Second), End: base.Add(130 * time.Second)},
	}
	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 32<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(16 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	var poolNames []string
	for i := 0; i < 300; i++ {
		uid := fmt.Sprintf("550e8400-e29b-41d4-a716-446655%06x", i+1)
		m := makePostFind(
			fmt.Sprintf("sd-out-%04d", i),
			http.MethodPost,
			"http://127.0.0.1:8097/sd/find",
			fmt.Sprintf(`{"id":%q,"before":"2026-12-27"}`, uid),
			fmt.Sprintf(`{"id":%q,"owner":"bg","row":"bg-%d"}`, uid, i),
			base.Add(30*time.Second+time.Duration(i)*time.Millisecond),
			false,
		)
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
	mm.SeedRecordedWindows(wins)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return base.Add(115 * time.Second), true })
	mm.SetExactPoolWindow(pw)
	mm.SetRecordedDiskStores([]*proxy.DiskMocks{disk}, nil)
	mm.SetRecordedOfKind(disk.RangeKind)
	mm.SetRecordingSource(disk.RangeKeys)
	mm.SetRecordedAll(disk.RangeAll)
	mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(300*time.Second))
	mm.ServeExactTest("tc-2", nil)

	h := httpparser.New(zap.NewNop())
	newUID := "99999999-e29b-41d4-a716-446655000001"
	code, _, body := sendRealDoorHTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/sd/find",
		fmt.Sprintf(`{"id":%q,"before":"2026-12-27"}`, newUID))
	if code != http.StatusBadGateway {
		t.Fatalf("open test same-day new UUID with empty own leaked outside row: got (%d, %q), want 502 refused", code, body)
	}
}

// TestHTTP_ListWrite_1CallerAnd200Callers_FastIndex verifies that bare-receipt
// writes with a list body serve 1-caller sequential and 200-caller concurrent
// calls with zero slow-path fallbacks and zero per-call disk cohort streams.
func TestHTTP_ListWrite_1CallerAnd200Callers_FastIndex(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	wins := []models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(10 * time.Second), End: base.Add(20 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(100 * time.Second), End: base.Add(130 * time.Second)},
	}
	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 32<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(16 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	var poolNames []string
	for i := 0; i < 320; i++ {
		uid := fmt.Sprintf("550e8400-e29b-41d4-a716-446655%06x", i+1)
		m := makePostFind(
			fmt.Sprintf("lw-out-%04d", i),
			http.MethodPost,
			"http://127.0.0.1:8097/lw/write",
			fmt.Sprintf(`{"id":%q,"tags":["alpha","beta"],"before":"2026-12-27"}`, uid),
			`{"ok":true}`,
			base.Add(30*time.Second+time.Duration(i)*time.Millisecond),
			false,
		)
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
	mm.ServeExactTest("tc-1", nil)
	mm.CloseActiveTestWindow()
	mm.ServeExactPool("gap-1", poolNames)

	cdb := &countingPostFindDB{MockManager: mm}
	h := httpparser.New(zap.NewNop())

	// 1-caller sequential 8 writes with new UUIDs + list field.
	slowBefore := httpparser.HTTPShapeBucketSlowPathCount()
	for i := 0; i < 8; i++ {
		uid := fmt.Sprintf("880e8400-e29b-41d4-a716-446655%06x", i+1)
		code, _, body := sendRealDoorHTTP(t, h, cdb, http.MethodPost, "http://127.0.0.1:8097/lw/write",
			fmt.Sprintf(`{"id":%q,"tags":["alpha","beta"],"before":"2026-12-28"}`, uid))
		if code != http.StatusOK || !strings.Contains(body, `"ok":true`) {
			t.Fatalf("1c list write #%d: got (%d, %q), want 200 ok", i, code, body)
		}
	}
	if delta := httpparser.HTTPShapeBucketSlowPathCount() - slowBefore; delta != 0 || cdb.streamCalls.Load() != 0 {
		t.Fatalf("1c list write: slowPathDelta=%d (want 0) streamCalls=%d (want 0)", delta, cdb.streamCalls.Load())
	}

	// 200 concurrent callers with distinct new UUIDs + list field.
	slowBefore = httpparser.HTTPShapeBucketSlowPathCount()
	var okCount atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 200; i++ {
		uid := fmt.Sprintf("990e8400-e29b-41d4-a716-446655%06x", i+1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			code, _, body := sendRealDoorHTTP(t, h, cdb, http.MethodPost, "http://127.0.0.1:8097/lw/write",
				fmt.Sprintf(`{"id":%q,"tags":["alpha","beta"],"before":"2026-12-28"}`, uid))
			if code == http.StatusOK && strings.Contains(body, `"ok":true`) {
				okCount.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if okCount.Load() != 200 || httpparser.HTTPShapeBucketSlowPathCount()-slowBefore != 0 || cdb.streamCalls.Load() != 0 {
		t.Fatalf("200c list write: ok=%d/200 slowPathDelta=%d streamCalls=%d",
			okCount.Load(), httpparser.HTTPShapeBucketSlowPathCount()-slowBefore, cdb.streamCalls.Load())
	}
}

// TestHTTP_ArrayBody_ReorderedList_HandedToFullMatcher verifies that a JSON
// list carrying the exact same elements in another order (3 items and 20 items)
// is handed to the full matcher rather than refused by the ordered array index.
func TestHTTP_ArrayBody_ReorderedList_HandedToFullMatcher(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	wins := []models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(10 * time.Second), End: base.Add(20 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(100 * time.Second), End: base.Add(130 * time.Second)},
	}
	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 32<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(16 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	var poolNames []string
	for i := 0; i < 300; i++ {
		uid := fmt.Sprintf("550e8400-e29b-41d4-a716-446655%06x", i+1)
		m := makePostFind(
			fmt.Sprintf("reord-out-%04d", i),
			http.MethodPost,
			"http://127.0.0.1:8097/reord/_search",
			fmt.Sprintf(`{"tags":["item-%04d-a","item-%04d-b","item-%04d-c"],"id":%q,"before":"2026-12-27"}`, i, i, i, uid),
			fmt.Sprintf(`{"pos":%d,"id":%q}`, i, uid),
			base.Add(30*time.Second+time.Duration(i)*time.Millisecond),
			false,
		)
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
	mm.ServeExactTest("tc-1", nil)
	mm.CloseActiveTestWindow()
	mm.ServeExactPool("gap-1", poolNames)

	h := httpparser.New(zap.NewNop())
	targetUID := fmt.Sprintf("550e8400-e29b-41d4-a716-446655%06x", 151)
	reorderedBody := fmt.Sprintf(`{"tags":["item-0150-c","item-0150-a","item-0150-b"],"id":%q,"before":"2026-12-27"}`, targetUID)

	// Compare fast path vs full matcher (bypass fast paths): verdicts must match.
	fastCode, _, fastBody := sendRealDoorHTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/reord/_search", reorderedBody)
	httpparser.SetCompareBypassFastPathsForTest(true)
	fullCode, _, fullBody := sendRealDoorHTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/reord/_search", reorderedBody)
	httpparser.SetCompareBypassFastPathsForTest(false)
	if fastCode != fullCode || fastBody != fullBody {
		t.Fatalf("reordered list fast vs full mismatch: fast=(%d, %q) full=(%d, %q)", fastCode, fastBody, fullCode, fullBody)
	}
}

// TestHTTP_R3Blockers_CursorPause2ReorderedAndUndatedSearch verifies:
//   - B1: multi-tenant/header bare-receipt array write cursor never skips
//     earlier unspent recordings belonging to another header/tenant;
//   - B2: a Pause-1 reordered JSON list queried during Pause 2 between tests
//     is forwarded to the full matcher (fast == full);
//   - B3: an undated POST /_search with >256 resident mocks stays on the
//     ShapeBucketIndex (slowPathDelta == 0).
func TestHTTP_R3Blockers_CursorPause2ReorderedAndUndatedSearch(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	wins := []models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(10 * time.Second), End: base.Add(20 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(100 * time.Second), End: base.Add(130 * time.Second)},
	}

	t.Run("B1_bare_write_cursor_preserves_other_tenant", func(t *testing.T) {
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 32<<20)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		var poolNames []string
		// Mock 0 belongs to tenant-A; mocks 1..299 belong to tenant-B.
		for i := 0; i < 300; i++ {
			uid := fmt.Sprintf("550e8400-e29b-41d4-a716-446655%06x", i+1)
			m := makePostFind(
				fmt.Sprintf("b1-w-%04d", i),
				http.MethodPost,
				"http://127.0.0.1:8097/b1/write",
				fmt.Sprintf(`{"id":%q,"tags":["x","y"],"before":"2026-12-27"}`, uid),
				`{"ok":true}`,
				base.Add(30*time.Second+time.Duration(i)*time.Millisecond),
				false,
			)
			if i == 0 {
				m.Spec.HTTPReq.Header["X-Tenant-Id"] = "tenant-a"
			} else {
				m.Spec.HTTPReq.Header["X-Tenant-Id"] = "tenant-b"
			}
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
		mm.ServeExactTest("tc-1", nil)
		mm.CloseActiveTestWindow()
		mm.ServeExactPool("gap-1", poolNames)

		h := httpparser.New(zap.NewNop())
		// First call for tenant-b claims index 1; cursor must NOT advance past unspent index 0 (tenant-a).
		c1, _, b1 := sendRealDoorHTTPWithHeaders(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/b1/write",
			`{"id":"880e8400-e29b-41d4-a716-446655000001","tags":["x","y"],"before":"2026-12-28"}`,
			map[string]string{"X-Tenant-Id": "tenant-b"})
		if c1 != http.StatusOK || !strings.Contains(b1, `"ok":true`) {
			t.Fatalf("tenant-b write: got (%d, %q), want 200 ok", c1, b1)
		}
		c2, _, b2 := sendRealDoorHTTPWithHeaders(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/b1/write",
			`{"id":"880e8400-e29b-41d4-a716-446655000002","tags":["x","y"],"before":"2026-12-28"}`,
			map[string]string{"X-Tenant-Id": "tenant-a"})
		if c2 != http.StatusOK || !strings.Contains(b2, `"ok":true`) {
			t.Fatalf("tenant-a write skipped by cursor: got (%d, %q), want 200 ok", c2, b2)
		}
	})

	t.Run("B2_pause1_reordered_list_in_pause2_matches_full", func(t *testing.T) {
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 32<<20)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		var poolNames []string
		for i := 0; i < 300; i++ {
			m := makePostFind(
				fmt.Sprintf("b2-p1-%04d", i),
				http.MethodPost,
				"http://127.0.0.1:8097/b2/_search",
				fmt.Sprintf(`{"tags":["t-%04d-a","t-%04d-b"]}`, i, i),
				fmt.Sprintf(`{"row":%d}`, i),
				base.Add(30*time.Second+time.Duration(i)*time.Millisecond),
				false,
			)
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
		mm.SeedRecordedWindows(wins)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return base.Add(150 * time.Second), true })
		mm.SetExactPoolWindow(pw)
		mm.SetRecordedDiskStores([]*proxy.DiskMocks{disk}, nil)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SetRecordedAll(disk.RangeAll)
		mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(300*time.Second))
		mm.ServeExactWorker(poolNames)
		mm.ServeExactTest("tc-1", nil)
		mm.CloseActiveTestWindow()
		mm.ServeExactPool("gap-1", poolNames)
		mm.ServeExactTest("tc-2", nil)
		mm.CloseActiveTestWindow()
		mm.ServeExactPool("gap-2", poolNames)

		h := httpparser.New(zap.NewNop())
		body := `{"tags":["t-0150-b","t-0150-a"]}`
		fastCode, _, fastBody := sendRealDoorHTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/b2/_search", body)
		httpparser.SetCompareBypassFastPathsForTest(true)
		fullCode, _, fullBody := sendRealDoorHTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/b2/_search", body)
		httpparser.SetCompareBypassFastPathsForTest(false)
		if fastCode != fullCode || fastBody != fullBody {
			t.Fatalf("Pause-1 reordered list in Pause-2 mismatch: fast=(%d, %q) full=(%d, %q)", fastCode, fastBody, fullCode, fullBody)
		}
	})

	t.Run("B3_undated_post_search_over_256_uses_index", func(t *testing.T) {
		pool := make([]*models.Mock, 0, 300)
		for i := 0; i < 300; i++ {
			uid := fmt.Sprintf("550e8400-e29b-41d4-a716-446655%06x", i+1)
			pool = append(pool, makePostFind(
				fmt.Sprintf("b3-s-%04d", i),
				http.MethodPost,
				"http://127.0.0.1:8097/b3/_search",
				fmt.Sprintf(`{"id":%q}`, uid),
				fmt.Sprintf(`{"id":%q}`, uid),
				base.Add(30*time.Second+time.Duration(i)*time.Millisecond),
				false,
			))
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SeedRecordedWindows(wins)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SetMocksWithWindow(nil, pool, models.BaseTime, base.Add(300*time.Second))
		mm.ServeExactTest("tc-1", nil)
		mm.CloseActiveTestWindow()

		h := httpparser.New(zap.NewNop())
		slowBefore := httpparser.HTTPShapeBucketSlowPathCount()
		code, _, _ := sendRealDoorHTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/b3/_search",
			`{"id":"99999999-e29b-41d4-a716-446655000001"}`)
		if code != http.StatusBadGateway {
			t.Fatalf("undated POST /_search unknown UUID: got %d, want 502", code)
		}
		if delta := httpparser.HTTPShapeBucketSlowPathCount() - slowBefore; delta != 0 {
			t.Fatalf("undated POST /_search over 256 bypassed ShapeBucketIndex: slowPathDelta=%d, want 0", delta)
		}
	})
}
