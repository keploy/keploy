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

func TestHTTP_PostFindBodyUUID_OpenTest_OwnRowsServedAtomicallyZeroWalk(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(24 * time.Hour)
	wins := []models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(40 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(120 * time.Second), End: base.Add(140 * time.Second)},
	}

	makePostFind := func(name, method, rawURL, reqBody, resp string, ts time.Time, perTest bool) *models.Mock {
		m := makeHTTPWindowMock(name, method, rawURL, resp, ts)
		m.Spec.HTTPReq.Header = map[string]string{
			"Host": "127.0.0.1:8097",
		}
		if reqBody != "" {
			m.Spec.HTTPReq.Header["Content-Type"] = "application/json"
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
