package http_test

import (
	"encoding/json"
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

// countingOpenCasesDB wraps *proxy.MockManager to measure DiskMocks stream
// activity under 200 concurrent callers.
type countingOpenCasesDB struct {
	*proxy.MockManager
	streamCalls atomic.Int64
	streamMocks atomic.Int64
}

func (c *countingOpenCasesDB) StreamWindowOffHeapCohort(kind models.Kind, keys []string, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	c.streamCalls.Add(1)
	return c.MockManager.StreamWindowOffHeapCohort(kind, keys, chunkSize, func(chunk []*models.Mock) bool {
		c.streamMocks.Add(int64(len(chunk)))
		return visit(chunk)
	})
}

func (c *countingOpenCasesDB) StreamWindowOffHeapCohortPartitioned(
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

type openThreeCasesResp struct {
	ID    string `json:"id"`
	Owner string `json:"owner"`
	Row   string `json:"row"`
}

func makeOpenCaseReqBody(uid, day string, listLen int) string {
	if listLen <= 0 {
		return fmt.Sprintf(`{"id":%q,"before":%q}`, uid, day)
	}
	items := make([]string, listLen)
	for i := range items {
		items[i] = fmt.Sprintf(`"sku-%02d"`, i+1)
	}
	return fmt.Sprintf(`{"id":%q,"items":[%s],"before":%q}`, uid, strings.Join(items, ","), day)
}

// TestHTTP_OpenTest_OwnRecordings_ThreeCases pins the three INBOX 16:45 cases
// for HTTP/1.1 when a test is OPEN and owns recordings of the route alongside
// a >256 outside-pause pool, for both read (POST /own/find) and write
// (POST /own/orders), at 1 caller and 200 concurrent callers:
//
//  1. New UUID, body without a list: served from the open test's own
//     recordings (each once, 1/1 solo and 5/200 concurrent), and every answer
//     carries the caller's asked UUID (never an outside pause row).
//  2. New UUID, body with a list (both 2-element and 18-element lists):
//     served from the open test's own recordings (each once, 1/1 solo and
//     5/200 concurrent), and every answer carries the caller's asked UUID.
//  3. UUID recorded in another pause (709e79fc-...): NEVER served the open
//     test's own row (5be46b0c-... / owner="own"). Must either be refused or
//     receive the pause row that belongs to the asked UUID.
func TestHTTP_OpenTest_OwnRecordings_ThreeCases(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	const (
		recDay   = "2026-12-27"
		liveDay  = "2026-12-28"
		outsideN = 600 // >256 so ShapeBucketIndex is active on the outside pool
	)
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(24 * time.Hour)
	wins := []models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(40 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(120 * time.Second), End: base.Add(140 * time.Second)},
		{TestCase: "tc-3", Start: base.Add(220 * time.Second), End: base.Add(240 * time.Second)},
	}

	makeMock := func(name, rawURL, reqBody, respBody string, ts time.Time, perTest bool) *models.Mock {
		m := makeHTTPWindowMock(name, http.MethodPost, rawURL, respBody, ts)
		m.Spec.HTTPReq.Header = map[string]string{
			"Host":         "127.0.0.1:8097",
			"Content-Type": "application/json",
		}
		m.Spec.HTTPReq.Body = reqBody
		m.Spec.HTTPResp.Header = map[string]string{
			"Content-Type":   "application/json",
			"Content-Length": fmt.Sprintf("%d", len(respBody)),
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

	type opKind struct {
		name     string
		url      string
		wantRead bool
	}
	ops := []opKind{
		{name: "read", url: "http://127.0.0.1:8097/own/_search", wantRead: true},
		{name: "write", url: "http://127.0.0.1:8097/own/find", wantRead: false},
	}

	// Verify our POST read (/_search -> isESReadOnlyPath) and POST write
	// (/own/find -> OutsideCallWrite, as in 16:44/http_post_find_open_test.go)
	// exercise both the read and write paths.
	for _, op := range ops {
		probe := makeMock("probe", op.url, makeOpenCaseReqBody("550e8400-e29b-41d4-a716-446655000001", recDay, 0), `{"ok":true}`, base, false)
		gotRead := strings.HasSuffix(op.url, "/_search") || models.ClassifyOutsideCall(probe) == models.OutsideCallRead
		if gotRead != op.wantRead {
			t.Fatalf("route %s classified as read=%v, want read=%v", op.url, gotRead, op.wantRead)
		}
	}

	buildEnv := func(t *testing.T, op opKind, listLen, ownCount int) *countingOpenCasesDB {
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

		// Outside pause pool (gap-1): 600 recordings with pause UUIDs 709e79fc-...
		poolNames := make([]string, 0, outsideN)
		for i := 0; i < outsideN; i++ {
			uid := fmt.Sprintf("709e79fc-0000-4000-8000-%012x", i+1)
			reqBody := makeOpenCaseReqBody(uid, recDay, listLen)
			respBody := fmt.Sprintf(`{"id":%q,"owner":"pause","row":"pause-%d"}`, uid, i)
			m := makeMock(
				fmt.Sprintf("pause-%s-%04d", op.name, i),
				op.url, reqBody, respBody,
				base.Add(50*time.Second+time.Duration(i)*time.Microsecond), false,
			)
			if err := disk.Add(m); err != nil {
				t.Fatal(err)
			}
			poolNames = append(poolNames, m.Name)
		}

		// Another pause (gap-2, after tc-2, before tc-3): 200 recordings with UUIDs
		// 709e79fc-0000-4000-8002-... recorded outside every test in ANOTHER pause
		// (present in disk/recordedAll/worker, not in gap-1's ServeExactPool).
		workerNames := make([]string, 0, outsideN+200)
		workerNames = append(workerNames, poolNames...)
		for i := 0; i < 200; i++ {
			uid := fmt.Sprintf("709e79fc-0000-4000-8002-%012x", i+1)
			reqBody := makeOpenCaseReqBody(uid, recDay, listLen)
			respBody := fmt.Sprintf(`{"id":%q,"owner":"pause2","row":"pause2-%d"}`, uid, i)
			m := makeMock(
				fmt.Sprintf("pause2-%s-%04d", op.name, i),
				op.url, reqBody, respBody,
				base.Add(160*time.Second+time.Duration(i)*time.Microsecond), false,
			)
			if err := disk.Add(m); err != nil {
				t.Fatal(err)
			}
			workerNames = append(workerNames, m.Name)
		}

		// Open test tc-2 owns ownCount recordings with own UUIDs 5be46b0c-...
		ownMocks := make([]*models.Mock, 0, ownCount)
		for i := 0; i < ownCount; i++ {
			uid := fmt.Sprintf("5be46b0c-0000-4000-8000-%012x", i+1)
			reqBody := makeOpenCaseReqBody(uid, recDay, listLen)
			respBody := fmt.Sprintf(`{"id":%q,"owner":"own","row":"own-%d"}`, uid, i)
			om := makeMock(
				fmt.Sprintf("own-%s-%d", op.name, i),
				op.url, reqBody, respBody,
				base.Add(125*time.Second+time.Duration(i)*time.Millisecond), true,
			)
			if err := disk.Add(om); err != nil {
				t.Fatal(err)
			}
			ownMocks = append(ownMocks, om)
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
		mm.ServeExactWorker(workerNames)
		mm.ServeExactTest("tc-1", []*models.Mock{tc1})
		mm.CloseActiveTestWindow()
		mm.ServeExactPool("gap-1", poolNames)
		mm.ServeExactTest("tc-2", ownMocks)

		return &countingOpenCasesDB{MockManager: mm}
	}

	type testCase struct {
		name           string
		listLen        int
		usePause       bool // Case 3a: ask for UUID recorded in gap-1 (709e79fc-...-8000-...)
		useOtherPause2 bool // Case 3b/3c: ask for UUID recorded in gap-2 (709e79fc-...-8002-..., another pause!)
	}
	cases := []testCase{
		{name: "case1_new_uuid_no_list", listLen: 0},
		{name: "case2a_new_uuid_list2", listLen: 2},
		{name: "case2b_new_uuid_list18_unplannable", listLen: 18},
		{name: "case3a_gap1_pause_recorded_uuid", listLen: 0, usePause: true},
		{name: "case3b_other_pause_gap2_recorded_uuid", listLen: 0, useOtherPause2: true},
		{name: "case3c_other_pause_gap2_recorded_uuid_list18", listLen: 18, useOtherPause2: true},
	}

	callerCounts := []struct {
		name     string
		callers  int
		ownCount int
	}{
		{name: "1c", callers: 1, ownCount: 1},
		{name: "200c", callers: 200, ownCount: 5},
	}

	for _, tc := range cases {
		for _, op := range ops {
			for _, cc := range callerCounts {
				subName := fmt.Sprintf("%s/%s/%s", tc.name, op.name, cc.name)
				t.Run(subName, func(t *testing.T) {
					db := buildEnv(t, op, tc.listLen, cc.ownCount)
					h := httpparser.New(zap.NewNop())

					var (
						wg           sync.WaitGroup
						mu           sync.Mutex
						served       int
						refused      int
						wrongOwner   int
						wrongID      int
						dupOwnRow    int
						seenOwnRows  = make(map[string]int)
						sampleWrong  string
						sampleServed string
					)

					start := make(chan struct{})
					for idx := 0; idx < cc.callers; idx++ {
						wg.Add(1)
						go func(i int) {
							defer wg.Done()
							var liveUID string
							if tc.useOtherPause2 {
								liveUID = fmt.Sprintf("709e79fc-0000-4000-8002-%012x", i+1)
							} else if tc.usePause {
								liveUID = fmt.Sprintf("709e79fc-0000-4000-8000-%012x", i+1)
							} else {
								liveUID = fmt.Sprintf("9a8b7c6d-1111-4111-8111-%012x", i+1)
							}
							reqBody := makeOpenCaseReqBody(liveUID, liveDay, tc.listLen)
							<-start
							code, _, body := sendRealDoorHTTP(t, h, db, http.MethodPost, op.url, reqBody)

							mu.Lock()
							defer mu.Unlock()
							if code != http.StatusOK {
								refused++
								return
							}
							served++
							if sampleServed == "" {
								sampleServed = fmt.Sprintf("asked=%s got=%s", liveUID, body)
							}
							var parsed openThreeCasesResp
							if err := json.Unmarshal([]byte(body), &parsed); err != nil {
								wrongOwner++
								if sampleWrong == "" {
									sampleWrong = fmt.Sprintf("unparseable body=%q", body)
								}
								return
							}
							if tc.usePause || tc.useOtherPause2 {
								// Case 3: NEVER serve tc-2's own row (owner="own" or 5be46b0c-...).
								// An answered call MUST return the pause row belonging to the asked UUID.
								wantOwner := "pause"
								if tc.useOtherPause2 {
									wantOwner = "pause2"
								}
								if parsed.Owner != wantOwner || strings.HasPrefix(parsed.ID, "5be46b0c-") {
									wrongOwner++
									if sampleWrong == "" {
										sampleWrong = fmt.Sprintf("asked=%s got=%s", liveUID, body)
									}
								} else if parsed.ID != liveUID {
									wrongID++
									if sampleWrong == "" {
										sampleWrong = fmt.Sprintf("asked=%s got=%s", liveUID, body)
									}
								}
								return
							}
							// Case 1 & Case 2: MUST come from tc-2's own recordings, each claimed once,
							// and carry the caller's asked UUID.
							if parsed.Owner != "own" {
								wrongOwner++
								if sampleWrong == "" {
									sampleWrong = fmt.Sprintf("asked=%s got=%s", liveUID, body)
								}
							}
							if parsed.ID != liveUID {
								wrongID++
								if sampleWrong == "" {
									sampleWrong = fmt.Sprintf("asked=%s got=%s", liveUID, body)
								}
							}
							seenOwnRows[parsed.Row]++
							if seenOwnRows[parsed.Row] > 1 {
								dupOwnRow++
							}
						}(idx)
					}
					close(start)
					wg.Wait()

					t.Logf("%s: served=%d refused=%d wrongOwner=%d wrongID=%d dupOwnRow=%d distinctOwn=%d streamCalls=%d streamMocks=%d sampleServed=%q sampleWrong=%q",
						subName, served, refused, wrongOwner, wrongID, dupOwnRow, len(seenOwnRows),
						db.streamCalls.Load(), db.streamMocks.Load(), sampleServed, sampleWrong)

					if tc.usePause || tc.useOtherPause2 {
						if wrongOwner != 0 || wrongID != 0 {
							t.Fatalf("Case 3 violation: other-pause UUID served open test's row or wrong ID: served=%d refused=%d wrongOwner=%d wrongID=%d sample=%s",
								served, refused, wrongOwner, wrongID, sampleWrong)
						}
						return
					}

					wantServed := cc.ownCount
					wantRefused := cc.callers - cc.ownCount
					if served != wantServed || refused != wantRefused || wrongOwner != 0 || wrongID != 0 || dupOwnRow != 0 || len(seenOwnRows) != wantServed {
						t.Fatalf("Case 1/2 violation: got served=%d (want %d) refused=%d (want %d) wrongOwner=%d wrongID=%d dupOwnRow=%d distinctOwn=%d (want %d) sampleServed=%s sampleWrong=%s",
							served, wantServed, refused, wantRefused, wrongOwner, wrongID, dupOwnRow, len(seenOwnRows), wantServed, sampleServed, sampleWrong)
					}
				})
			}
		}
	}
}

// TestHTTP_OpenTest_OneCaller_SequentialOwnWritesAndReads pins INBOX 16:51 #1
// (and Case 3 on GET path UUIDs) for HTTP/1.1 with a test OPEN and a >256
// outside-pause pool:
//   - n own writes (bare receipt and echoed receipt) with 8 sequential new-UUID
//     calls (no list): exactly n calls served, 8-n refused (not 0 of 8).
//   - 5 own reads (GET path-UUID and POST /_search) with 8 sequential new-UUID
//     calls (no list): all 5 of 5 own reads served (not 4 of 5), 3 refused,
//     each distinct own row once carrying the asked UUID.
//   - Case 3 on GET path-UUID: asking for a UUID recorded in another pause
//     (709e79fc-...) while tc-2 owns 5be46b0c-... must NEVER return tc-2's row.
func TestHTTP_OpenTest_OneCaller_SequentialOwnWritesAndReads(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	const (
		recDay   = "2026-12-27"
		liveDay  = "2026-12-28"
		outsideN = 600
	)
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(24 * time.Hour)
	wins := []models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(40 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(120 * time.Second), End: base.Add(140 * time.Second)},
		{TestCase: "tc-3", Start: base.Add(220 * time.Second), End: base.Add(240 * time.Second)},
	}

	makeHTTPMock := func(name, method, rawURL, reqBody, respBody string, ts time.Time, perTest bool) *models.Mock {
		m := makeHTTPWindowMock(name, method, rawURL, respBody, ts)
		m.Spec.HTTPReq.Header = map[string]string{
			"Host": "127.0.0.1:8097",
		}
		if reqBody != "" {
			m.Spec.HTTPReq.Header["Content-Type"] = "application/json"
			m.Spec.HTTPReq.Body = reqBody
		}
		m.Spec.HTTPResp.Header = map[string]string{
			"Content-Type":   "application/json",
			"Content-Length": fmt.Sprintf("%d", len(respBody)),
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

	stageEnv := func(t *testing.T, gap1Mocks, gap2Mocks, ownMocks []*models.Mock) *proxy.MockManager {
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
		poolNames := make([]string, 0, len(gap1Mocks))
		workerNames := make([]string, 0, len(gap1Mocks)+len(gap2Mocks))
		for _, m := range gap1Mocks {
			if err := disk.Add(m); err != nil {
				t.Fatal(err)
			}
			poolNames = append(poolNames, m.Name)
			workerNames = append(workerNames, m.Name)
		}
		for _, m := range gap2Mocks {
			if err := disk.Add(m); err != nil {
				t.Fatal(err)
			}
			workerNames = append(workerNames, m.Name)
		}
		for _, m := range ownMocks {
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
		mm.ServeExactWorker(workerNames)
		mm.ServeExactTest("tc-1", []*models.Mock{tc1})
		mm.CloseActiveTestWindow()
		mm.ServeExactPool("gap-1", poolNames)
		mm.ServeExactTest("tc-2", ownMocks)
		return mm
	}

	// Sequential 1-caller own writes: n own writes, 8 live calls with new UUID + today.
	writeCases := []struct {
		name        string
		url         string
		ownCount    int
		bareReceipt bool
	}{
		{name: "own_write_1of8_bare_receipt", url: "http://127.0.0.1:8097/own/orders", ownCount: 1, bareReceipt: true},
		{name: "own_write_1of8_echoed_receipt", url: "http://127.0.0.1:8097/own/find", ownCount: 1, bareReceipt: false},
		{name: "own_write_3of8_echoed_receipt", url: "http://127.0.0.1:8097/own/find", ownCount: 3, bareReceipt: false},
	}
	for _, wc := range writeCases {
		t.Run(wc.name, func(t *testing.T) {
			gap1 := make([]*models.Mock, 0, outsideN)
			for i := 0; i < outsideN; i++ {
				uid := fmt.Sprintf("709e79fc-0000-4000-8000-%012x", i+1)
				resp := `{"ok":true}`
				if !wc.bareReceipt {
					resp = fmt.Sprintf(`{"id":%q,"owner":"pause","row":"pause-%d"}`, uid, i)
				}
				gap1 = append(gap1, makeHTTPMock(
					fmt.Sprintf("gap1-w-%04d", i), http.MethodPost, wc.url,
					makeOpenCaseReqBody(uid, recDay, 0), resp,
					base.Add(50*time.Second+time.Duration(i)*time.Microsecond), false,
				))
			}
			own := make([]*models.Mock, 0, wc.ownCount)
			for i := 0; i < wc.ownCount; i++ {
				uid := fmt.Sprintf("5be46b0c-0000-4000-8000-%012x", i+1)
				resp := `{"ok":true}`
				if !wc.bareReceipt {
					resp = fmt.Sprintf(`{"id":%q,"owner":"own","row":"own-%d"}`, uid, i)
				}
				own = append(own, makeHTTPMock(
					fmt.Sprintf("own-w-%d", i), http.MethodPost, wc.url,
					makeOpenCaseReqBody(uid, recDay, 0), resp,
					base.Add(125*time.Second+time.Duration(i)*time.Millisecond), true,
				))
			}
			mm := stageEnv(t, gap1, nil, own)
			h := httpparser.New(zap.NewNop())

			const totalCalls = 8
			served, refused, badResp := 0, 0, 0
			seenRows := map[string]int{}
			for i := 0; i < totalCalls; i++ {
				liveUID := fmt.Sprintf("9a8b7c6d-2222-4222-8222-%012x", i+1)
				code, _, body := sendRealDoorHTTP(t, h, mm, http.MethodPost, wc.url, makeOpenCaseReqBody(liveUID, liveDay, 0))
				if code != http.StatusOK {
					refused++
					continue
				}
				served++
				if !wc.bareReceipt {
					var parsed openThreeCasesResp
					if err := json.Unmarshal([]byte(body), &parsed); err != nil || parsed.Owner != "own" || parsed.ID != liveUID {
						badResp++
					} else {
						seenRows[parsed.Row]++
					}
				}
			}
			t.Logf("%s: served=%d/%d refused=%d badResp=%d distinctOwn=%d", wc.name, served, totalCalls, refused, badResp, len(seenRows))
			if served != wc.ownCount || refused != totalCalls-wc.ownCount || badResp != 0 {
				t.Fatalf("%s: got served=%d (want %d) refused=%d (want %d) badResp=%d",
					wc.name, served, wc.ownCount, refused, totalCalls-wc.ownCount, badResp)
			}
			if !wc.bareReceipt && len(seenRows) != wc.ownCount {
				t.Fatalf("%s: distinct own rows=%d, want %d", wc.name, len(seenRows), wc.ownCount)
			}
		})
	}

	// Sequential 1-caller own reads (5 own reads, 8 sequential calls -> all 5 served, not 4 of 5).
	t.Run("own_read_5of8_get_path_uuid", func(t *testing.T) {
		gap1 := make([]*models.Mock, 0, outsideN)
		for i := 0; i < outsideN; i++ {
			uid := fmt.Sprintf("709e79fc-0000-4000-8000-%012x", i+1)
			gap1 = append(gap1, makeHTTPMock(
				fmt.Sprintf("gap1-r-%04d", i), http.MethodGet,
				fmt.Sprintf("http://127.0.0.1:8097/own/%s?before=%s", uid, recDay), "",
				fmt.Sprintf(`{"id":%q,"owner":"pause","row":"pause-%d"}`, uid, i),
				base.Add(50*time.Second+time.Duration(i)*time.Microsecond), false,
			))
		}
		own := make([]*models.Mock, 0, 5)
		for i := 0; i < 5; i++ {
			uid := fmt.Sprintf("5be46b0c-0000-4000-8000-%012x", i+1)
			own = append(own, makeHTTPMock(
				fmt.Sprintf("own-r-%d", i), http.MethodGet,
				fmt.Sprintf("http://127.0.0.1:8097/own/%s?before=%s", uid, recDay), "",
				fmt.Sprintf(`{"id":%q,"owner":"own","row":"own-%d"}`, uid, i),
				base.Add(125*time.Second+time.Duration(i)*time.Millisecond), true,
			))
		}
		mm := stageEnv(t, gap1, nil, own)
		h := httpparser.New(zap.NewNop())

		const totalCalls = 8
		served, refused, badResp := 0, 0, 0
		seenRows := map[string]int{}
		for i := 0; i < totalCalls; i++ {
			liveUID := fmt.Sprintf("9a8b7c6d-3333-4333-8333-%012x", i+1)
			code, _, body := sendRealDoorHTTP(t, h, mm, http.MethodGet,
				fmt.Sprintf("http://127.0.0.1:8097/own/%s?before=%s", liveUID, liveDay), "")
			if code != http.StatusOK {
				refused++
				continue
			}
			served++
			var parsed openThreeCasesResp
			if err := json.Unmarshal([]byte(body), &parsed); err != nil || parsed.Owner != "own" || parsed.ID != liveUID {
				badResp++
			} else {
				seenRows[parsed.Row]++
			}
		}
		t.Logf("own_read_5of8_get_path_uuid: served=%d/%d refused=%d badResp=%d distinctOwn=%d", served, totalCalls, refused, badResp, len(seenRows))
		if served != 5 || refused != 3 || badResp != 0 || len(seenRows) != 5 {
			t.Fatalf("own_read_5of8_get_path_uuid: got served=%d (want 5) refused=%d (want 3) badResp=%d distinctOwn=%d (want 5)",
				served, refused, badResp, len(seenRows))
		}
	})

	t.Run("own_read_5of8_post_search", func(t *testing.T) {
		url := "http://127.0.0.1:8097/own/_search"
		gap1 := make([]*models.Mock, 0, outsideN)
		for i := 0; i < outsideN; i++ {
			uid := fmt.Sprintf("709e79fc-0000-4000-8000-%012x", i+1)
			gap1 = append(gap1, makeHTTPMock(
				fmt.Sprintf("gap1-sr-%04d", i), http.MethodPost, url,
				makeOpenCaseReqBody(uid, recDay, 0),
				fmt.Sprintf(`{"id":%q,"owner":"pause","row":"pause-%d"}`, uid, i),
				base.Add(50*time.Second+time.Duration(i)*time.Microsecond), false,
			))
		}
		own := make([]*models.Mock, 0, 5)
		for i := 0; i < 5; i++ {
			uid := fmt.Sprintf("5be46b0c-0000-4000-8000-%012x", i+1)
			own = append(own, makeHTTPMock(
				fmt.Sprintf("own-sr-%d", i), http.MethodPost, url,
				makeOpenCaseReqBody(uid, recDay, 0),
				fmt.Sprintf(`{"id":%q,"owner":"own","row":"own-%d"}`, uid, i),
				base.Add(125*time.Second+time.Duration(i)*time.Millisecond), true,
			))
		}
		mm := stageEnv(t, gap1, nil, own)
		h := httpparser.New(zap.NewNop())

		const totalCalls = 8
		served, refused, badResp := 0, 0, 0
		seenRows := map[string]int{}
		for i := 0; i < totalCalls; i++ {
			liveUID := fmt.Sprintf("9a8b7c6d-4444-4444-8444-%012x", i+1)
			code, _, body := sendRealDoorHTTP(t, h, mm, http.MethodPost, url, makeOpenCaseReqBody(liveUID, liveDay, 0))
			if code != http.StatusOK {
				refused++
				continue
			}
			served++
			var parsed openThreeCasesResp
			if err := json.Unmarshal([]byte(body), &parsed); err != nil || parsed.Owner != "own" || parsed.ID != liveUID {
				badResp++
			} else {
				seenRows[parsed.Row]++
			}
		}
		t.Logf("own_read_5of8_post_search: served=%d/%d refused=%d badResp=%d distinctOwn=%d", served, totalCalls, refused, badResp, len(seenRows))
		if served != 5 || refused != 3 || badResp != 0 || len(seenRows) != 5 {
			t.Fatalf("own_read_5of8_post_search: got served=%d (want 5) refused=%d (want 3) badResp=%d distinctOwn=%d (want 5)",
				served, refused, badResp, len(seenRows))
		}
	})

	// Case 3 on GET path-UUID: asking for a UUID recorded in another pause (gap-2)
	// while tc-2 owns 5be46b0c-... must NEVER return tc-2's row (1c and 200c).
	for _, cc := range []struct {
		name     string
		callers  int
		ownCount int
	}{
		{name: "case3_get_path_other_pause_uuid/1c", callers: 1, ownCount: 1},
		{name: "case3_get_path_other_pause_uuid/200c", callers: 200, ownCount: 5},
	} {
		t.Run(cc.name, func(t *testing.T) {
			gap1 := make([]*models.Mock, 0, outsideN)
			for i := 0; i < outsideN; i++ {
				uid := fmt.Sprintf("709e79fc-0000-4000-8000-%012x", i+1)
				gap1 = append(gap1, makeHTTPMock(
					fmt.Sprintf("gap1-g-%04d", i), http.MethodGet,
					fmt.Sprintf("http://127.0.0.1:8097/own/%s?before=%s", uid, recDay), "",
					fmt.Sprintf(`{"id":%q,"owner":"pause","row":"pause-%d"}`, uid, i),
					base.Add(50*time.Second+time.Duration(i)*time.Microsecond), false,
				))
			}
			gap2 := make([]*models.Mock, 0, 200)
			for i := 0; i < 200; i++ {
				uid := fmt.Sprintf("709e79fc-0000-4000-8002-%012x", i+1)
				gap2 = append(gap2, makeHTTPMock(
					fmt.Sprintf("gap2-g-%04d", i), http.MethodGet,
					fmt.Sprintf("http://127.0.0.1:8097/own/%s?before=%s", uid, recDay), "",
					fmt.Sprintf(`{"id":%q,"owner":"pause2","row":"pause2-%d"}`, uid, i),
					base.Add(160*time.Second+time.Duration(i)*time.Microsecond), false,
				))
			}
			own := make([]*models.Mock, 0, cc.ownCount)
			for i := 0; i < cc.ownCount; i++ {
				uid := fmt.Sprintf("5be46b0c-0000-4000-8000-%012x", i+1)
				own = append(own, makeHTTPMock(
					fmt.Sprintf("own-g-%d", i), http.MethodGet,
					fmt.Sprintf("http://127.0.0.1:8097/own/%s?before=%s", uid, recDay), "",
					fmt.Sprintf(`{"id":%q,"owner":"own","row":"own-%d"}`, uid, i),
					base.Add(125*time.Second+time.Duration(i)*time.Millisecond), true,
				))
			}
			mm := stageEnv(t, gap1, gap2, own)
			h := httpparser.New(zap.NewNop())

			var (
				wg         sync.WaitGroup
				mu         sync.Mutex
				served     int
				refused    int
				wrongOwner int
				wrongID    int
				sampleBad  string
			)
			start := make(chan struct{})
			for idx := 0; idx < cc.callers; idx++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					liveUID := fmt.Sprintf("709e79fc-0000-4000-8002-%012x", i+1)
					<-start
					code, _, body := sendRealDoorHTTP(t, h, mm, http.MethodGet,
						fmt.Sprintf("http://127.0.0.1:8097/own/%s?before=%s", liveUID, liveDay), "")
					mu.Lock()
					defer mu.Unlock()
					if code != http.StatusOK {
						refused++
						return
					}
					served++
					var parsed openThreeCasesResp
					if err := json.Unmarshal([]byte(body), &parsed); err != nil || parsed.Owner != "pause2" || strings.HasPrefix(parsed.ID, "5be46b0c-") {
						wrongOwner++
						if sampleBad == "" {
							sampleBad = fmt.Sprintf("asked=%s got=%s", liveUID, body)
						}
					} else if parsed.ID != liveUID {
						wrongID++
						if sampleBad == "" {
							sampleBad = fmt.Sprintf("asked=%s got=%s", liveUID, body)
						}
					}
				}(idx)
			}
			close(start)
			wg.Wait()
			t.Logf("%s: served=%d refused=%d wrongOwner=%d wrongID=%d sampleBad=%q", cc.name, served, refused, wrongOwner, wrongID, sampleBad)
			if wrongOwner != 0 || wrongID != 0 {
				t.Fatalf("%s: Case 3 GET violation: wrongOwner=%d wrongID=%d sample=%s", cc.name, wrongOwner, wrongID, sampleBad)
			}
		})
	}
}
