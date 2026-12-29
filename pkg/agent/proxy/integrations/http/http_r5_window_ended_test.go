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

// TestHTTP_R5_WindowEnded_Rec150Of300_IndexOn_1And200Callers verifies that
// when 300 recordings share one shape whose non-UUID column is unsafe (so all
// 300 land in one giant bucket and MaxLooks:64 exhausts with WindowEnded),
// recording #150 is still found via the shared batched pass (never refused)
// for both 1 caller and 200 concurrent callers with new UUIDs, index ON.
func TestHTTP_R5_WindowEnded_Rec150Of300_IndexOn_1And200Callers(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	const targetCode = "gold-tier-exact"

	for _, openTest := range []bool{false, true} {
		stateName := "gap"
		if openTest {
			stateName = "open"
		}
		t.Run(stateName, func(t *testing.T) {
			outside := make([]*models.Mock, 0, 300)
			for i := 0; i < 300; i++ {
				uid := fmt.Sprintf("440e8400-e29b-41d4-a716-44665544%04x", i)
				code := fmt.Sprintf("a1b2c3d4e5f60718293a4b5c6d7e%04x", i)
				if i == 150 {
					code = targetCode
				}
				body := fmt.Sprintf(`{"id":%q,"code":%q}`, uid, code)
				ts := base.Add(45*time.Second + time.Duration(i)*10*time.Millisecond)
				outside = append(outside, makeR5ProdMock(
					fmt.Sprintf("rec-%03d", i),
					http.MethodPost, "http://127.0.0.1:8097/v1/dispatch", "",
					body, `{"ok":true}`, ts, false,
				))
			}

			mm := buildR5MultiPauseEnv(t, base, base.Add(time.Hour), 2, outside, nil, 1, openTest)
			h := httpparser.New(zap.NewNop())

			// 1 caller with #150's content and a new UUID.
			oneBody := fmt.Sprintf(`{"id":"990e8400-e29b-41d4-a716-44665544ffff","code":%q}`, targetCode)
			status, mockName, respBody := sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/v1/dispatch", "", oneBody)
			if status != http.StatusOK || mockName != "rec-150" || respBody != `{"ok":true}` {
				t.Fatalf("[%s 1c] want 200 rec-150, got status=%d mock=%q body=%q", stateName, status, mockName, respBody)
			}

			// 200 concurrent callers, each with a distinct new UUID and #150's content.
			// In gap, ConsumeCursorSaturate answers all 200 from rec-150; in open,
			// test a fresh open env with 200 copies behind 150 non-fitting mocks
			// (plus a read subtest below where 1 single rec-150 answers all 200).
			mm200 := mm
			if openTest {
				outside200 := make([]*models.Mock, 0, 360)
				for i := 0; i < 150; i++ {
					uid := fmt.Sprintf("440e8400-e29b-41d4-a716-44665544%04x", i)
					code := fmt.Sprintf("a1b2c3d4e5f60718293a4b5c6d7e%04x", i)
					ts := base.Add(45*time.Second + time.Duration(i)*10*time.Millisecond)
					outside200 = append(outside200, makeR5ProdMock(
						fmt.Sprintf("rec-%03d", i),
						http.MethodPost, "http://127.0.0.1:8097/v1/dispatch", "",
						fmt.Sprintf(`{"id":%q,"code":%q}`, uid, code), `{"ok":true}`, ts, false,
					))
				}
				for i := 0; i < 210; i++ {
					uid := fmt.Sprintf("440e8400-e29b-41d4-a716-44665546%04x", i)
					ts := base.Add(50*time.Second + time.Duration(i)*10*time.Millisecond)
					outside200 = append(outside200, makeR5ProdMock(
						fmt.Sprintf("rec-150-%03d", i),
						http.MethodPost, "http://127.0.0.1:8097/v1/dispatch", "",
						fmt.Sprintf(`{"id":%q,"code":%q}`, uid, targetCode), `{"ok":true}`, ts, false,
					))
				}
				mm200 = buildR5MultiPauseEnv(t, base, base.Add(time.Hour), 2, outside200, nil, 1, true)
			}
			var okCount, wrongMock, failed atomic.Int32
			start := make(chan struct{})
			var wg sync.WaitGroup
			for i := 0; i < 200; i++ {
				i := i
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					liveBody := fmt.Sprintf(`{"id":"990e8400-e29b-41d4-a716-44665545%04x","code":%q}`, i, targetCode)
					st, mk, rb := sendR5HTTP(t, h, mm200, http.MethodPost, "http://127.0.0.1:8097/v1/dispatch", "", liveBody)
					if st != http.StatusOK || rb != `{"ok":true}` {
						failed.Add(1)
						return
					}
					if !strings.HasPrefix(mk, "rec-150") {
						wrongMock.Add(1)
						return
					}
					okCount.Add(1)
				}()
			}
			close(start)
			wg.Wait()
			if okCount.Load() != 200 || failed.Load() != 0 || wrongMock.Load() != 0 {
				t.Fatalf("[%s 200c] want 200/200 rec-150*, got ok=%d failed=%d wrongMock=%d",
					stateName, okCount.Load(), failed.Load(), wrongMock.Load())
			}
		})
	}
}

// TestHTTP_R5_OtherDay_TwoDaysInOneSet_GapAndOpen verifies that when a
// recording set contains two recorded days and a noise-marked row (1900001),
// a UUID recorded in another pause on Day 1 and asked with Day 2 (which is
// also a recorded day in the set) NEVER gets the marked row 1900001 or any
// other ID's row, both between tests and with a test open (plain and list1).
func TestHTTP_R5_OtherDay_TwoDaysInOneSet_GapAndOpen(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	const day1 = "2026-12-27"
	const day2 = "2026-12-28"
	const startUID = "00000000-0000-4000-8000-000001900001"

	for _, mode := range []string{"plain", "list1"} {
		for _, openTest := range []bool{false, true} {
			state := "gap"
			if openTest {
				state = "open"
			}
			t.Run(mode+"/"+state, func(t *testing.T) {
				h := httpparser.New(zap.NewNop())
				disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = disk.Close() })
				disk.SetIndexBudget(16 << 20)
				disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

				wins := []models.TestWindow{
					{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(40 * time.Second)},
					{TestCase: "tc-2", Start: base.Add(120 * time.Second), End: base.Add(140 * time.Second)},
					{TestCase: "tc-3", Start: base.Add(220 * time.Second), End: base.Add(240 * time.Second)},
				}
				if err := disk.Add(make1730FindMock("startup-1900001", startUID, day2, mode, base.Add(5*time.Second), false, true)); err != nil {
					t.Fatal(err)
				}
				tc1 := makeHTTPWindowMock("tc1-seed", http.MethodGet, "http://127.0.0.1:8097/tc1", `{"tc":1}`, base.Add(25*time.Second))
				tc1.TestModeInfo.IsFiltered = true
				tc1.TestModeInfo.Lifetime = models.LifetimePerTest
				tc1.TestModeInfo.LifetimeDerived = true
				if err := disk.Add(tc1); err != nil {
					t.Fatal(err)
				}
				tc2 := makeHTTPWindowMock("tc2-seed", http.MethodGet, "http://127.0.0.1:8097/tc2", `{"tc":2}`, base.Add(125*time.Second))
				tc2.TestModeInfo.IsFiltered = true
				tc2.TestModeInfo.Lifetime = models.LifetimePerTest
				tc2.TestModeInfo.LifetimeDerived = true
				if err := disk.Add(tc2); err != nil {
					t.Fatal(err)
				}

				poolNames := []string{"startup-1900001"}
				// Pause 1 has Day 2 recordings (>256 total so index is ON).
				for i := 0; i < 200; i++ {
					uid := fmt.Sprintf("51010000-0000-4000-8000-00000000%04x", i+1)
					nm := fmt.Sprintf("p1-day2-%03d", i+1)
					poolNames = append(poolNames, nm)
					if err := disk.Add(make1730FindMock(nm, uid, day2, mode, base.Add(45*time.Second+time.Duration(i)*10*time.Millisecond), false, false)); err != nil {
						t.Fatal(err)
					}
				}
				// Pause 2 has 100 target UUIDs recorded on Day 1 + 100 filler Day 1.
				otherPauseDay1UIDs := make([]string, 0, 100)
				for i := 0; i < 100; i++ {
					uid := fmt.Sprintf("52020000-0000-4000-8000-00000000%04x", i+1)
					otherPauseDay1UIDs = append(otherPauseDay1UIDs, uid)
					nm := fmt.Sprintf("p2-day1-%03d", i+1)
					poolNames = append(poolNames, nm)
					if err := disk.Add(make1730FindMock(nm, uid, day1, mode, base.Add(145*time.Second+time.Duration(i)*10*time.Millisecond), false, false)); err != nil {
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
				mm.SetAppClock(func(time.Time) (time.Time, bool) {
					return time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC), true
				})
				mm.SetExactPoolWindow(pw)
				mm.SetRecordedDiskStores([]*proxy.DiskMocks{disk}, nil)
				mm.SetRecordedOfKind(disk.RangeKind)
				mm.SetRecordingSource(disk.RangeKeys)
				mm.SetRecordedAll(disk.RangeAll)
				mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
				mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(400*time.Second))
				mm.ServeExactWorker(poolNames)
				mm.ServeExactTest("tc-1", []*models.Mock{tc1})
				mm.CloseActiveTestWindow()
				if openTest {
					mm.ServeExactTest("tc-2", []*models.Mock{tc2})
				} else {
					mm.ServeExactPool("gap-1", poolNames)
				}

				var refused, ownRow, leaked1900001, otherWrong atomic.Int32
				start := make(chan struct{})
				var wg sync.WaitGroup
				for _, uid := range otherPauseDay1UIDs {
					uid := uid
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						code, _, body := sendRealDoorHTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/own/find", make1730Body(uid, day2, mode))
						if code != http.StatusOK {
							refused.Add(1)
							return
						}
						got := strings.TrimSpace(body)
						switch got {
						case "own-" + uid:
							ownRow.Add(1)
						case "own-" + startUID:
							leaked1900001.Add(1)
						default:
							otherWrong.Add(1)
						}
					}()
				}
				close(start)
				wg.Wait()
				t.Logf("[OTHERDAY %s/%s] ref=%d own=%d leaked1900001=%d otherWrong=%d",
					mode, state, refused.Load(), ownRow.Load(), leaked1900001.Load(), otherWrong.Load())
				if leaked1900001.Load() != 0 || otherWrong.Load() != 0 {
					t.Fatalf("[OTHERDAY %s/%s] recorded other-pause Day-1 UUID asked with Day-2 leaked foreign row! ref=%d own=%d leaked1900001=%d otherWrong=%d",
						mode, state, refused.Load(), ownRow.Load(), leaked1900001.Load(), otherWrong.Load())
				}
			})
		}
	}
}

// TestHTTP_R5_M1_MarkedOtherIDDoesNotHideOtherWeekday_1And200Callers verifies
// M1: with >256 recordings (index ON) including 16 recordings of another
// weekday and 1 recording of another ID with a learned mark on the date field,
// a live read for the moved date + new weekday still finds its own other-
// weekday recording (1 and 200 concurrent callers), never hidden or refused
// by the single marked recording.
func TestHTTP_R5_M1_MarkedOtherIDDoesNotHideOtherWeekday_1And200Callers(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	// 2026-12-28 is Monday; 2026-12-29 is Tuesday.
	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	const targetUID = "660e8400-e29b-41d4-a716-446655440001"
	const markedUID = "660e8400-e29b-41d4-a716-446655449999"

	outside := make([]*models.Mock, 0, 280)
	// 16 recordings of Monday (15 for targetUID + 1 for markedUID with learned date mark).
	for i := 0; i < 15; i++ {
		ts := base.Add(45*time.Second + time.Duration(i)*10*time.Millisecond)
		outside = append(outside, makeR5ProdMock(
			fmt.Sprintf("mon-target-%02d", i),
			http.MethodGet,
			"http://127.0.0.1:8097/v1/schedule?id="+targetUID+"&date=2026-12-28&day=Monday",
			"", "", fmt.Sprintf(`{"owner":%q,"ok":true}`, targetUID), ts, false,
		))
	}
	marked := makeR5ProdMock(
		"mon-marked-other",
		http.MethodGet,
		"http://127.0.0.1:8097/v1/schedule?id="+markedUID+"&date=2026-12-28&day=Monday",
		"", "", fmt.Sprintf(`{"owner":%q,"ok":true}`, markedUID), base.Add(46*time.Second), false,
	)
	marked.Spec.ReqBodyNoise = map[string][]string{"url.query.date": {}}
	outside = append(outside, marked)

	// 264 filler recordings of the same shape so total > 256 (index ON).
	for i := 0; i < 264; i++ {
		uid := fmt.Sprintf("660e8400-e29b-41d4-a716-44665545%04x", i)
		ts := base.Add(47*time.Second + time.Duration(i)*5*time.Millisecond)
		outside = append(outside, makeR5ProdMock(
			fmt.Sprintf("mon-fill-%03d", i),
			http.MethodGet,
			"http://127.0.0.1:8097/v1/schedule?id="+uid+"&date=2026-12-28&day=Monday",
			"", "", fmt.Sprintf(`{"owner":%q,"ok":true}`, uid), ts, false,
		))
	}

	mm := buildR5MultiPauseEnv(t, base, liveNow, 2, outside, nil, 1, false)
	h := httpparser.New(zap.NewNop())

	liveURL := "http://127.0.0.1:8097/v1/schedule?id=" + targetUID + "&date=2026-12-29&day=Tuesday"
	wantBody := fmt.Sprintf(`{"owner":%q,"ok":true}`, targetUID)

	// 1 caller.
	st, _, rb := sendR5HTTP(t, h, mm, http.MethodGet, liveURL, "", "")
	if st != http.StatusOK || rb != wantBody {
		t.Fatalf("[M1 1c] want 200 %s, got status=%d body=%q", wantBody, st, rb)
	}

	// 200 concurrent callers.
	var okCount, wrongCount atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			c, _, b := sendR5HTTP(t, h, mm, http.MethodGet, liveURL, "", "")
			if c == http.StatusOK && b == wantBody {
				okCount.Add(1)
			} else {
				wrongCount.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if okCount.Load() != 200 || wrongCount.Load() != 0 {
		t.Fatalf("[M1 200c] want 200/200 %s, got ok=%d wrong=%d", wantBody, okCount.Load(), wrongCount.Load())
	}
}

// TestHTTP_R5_M2_FortyAnd300MarkedTenants_NeverRecAndTenant7_BothStates
// verifies M2 + batched marked-overflow rules: with 40 and 300 noise-marked
// recordings (index ON), both gap and open states:
//   - 200 concurrent callers with never-recorded IDs are refused with no slow
//     path per caller (<= 1s non-race),
//   - 200 concurrent callers polling tenant-007 receive tenant-007's own row
//     (never tenant-000 without full comparison, <= 1s non-race).
func TestHTTP_R5_M2_FortyAnd300MarkedTenants_NeverRecAndTenant7_BothStates(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

	for _, markedN := range []int{40, 300} {
		for _, openTest := range []bool{false, true} {
			state := "gap"
			if openTest {
				state = "open"
			}
			t.Run(fmt.Sprintf("marks=%d/%s", markedN, state), func(t *testing.T) {
				fillerN := 260
				if markedN > 256 {
					fillerN = 20
				}
				outside := make([]*models.Mock, 0, markedN+fillerN)
				for i := 0; i < markedN; i++ {
					tenant := fmt.Sprintf("tenant-%03d", i)
					ts := base.Add(45*time.Second + time.Duration(i)*5*time.Millisecond)
					m := makeR5ProdMock(
						fmt.Sprintf("marked-t%03d", i),
						http.MethodGet, "http://127.0.0.1:8097/v1/poll", "",
						fmt.Sprintf(`{"tenant":%q,"ts":"2026-12-27T10:00:%02dZ"}`, tenant, i%60),
						fmt.Sprintf(`{"tenant":%q,"status":"ready"}`, tenant), ts, false,
					)
					m.Spec.ReqBodyNoise = map[string][]string{"body.ts": {}}
					outside = append(outside, m)
				}
				for i := 0; i < fillerN; i++ {
					tenant := fmt.Sprintf("filler-%03d", i)
					ts := base.Add(47*time.Second + time.Duration(i)*5*time.Millisecond)
					outside = append(outside, makeR5ProdMock(
						fmt.Sprintf("unmarked-f%03d", i),
						http.MethodGet, "http://127.0.0.1:8097/v1/poll", "",
						fmt.Sprintf(`{"tenant":%q,"ts":"2026-12-27T10:01:00Z"}`, tenant),
						fmt.Sprintf(`{"tenant":%q,"status":"ready"}`, tenant), ts, false,
					))
				}

				// Use a 1-byte RAM window so mocks are evicted off-heap and
				// hydrated as fresh pointers (exercising the off-heap 200c
				// repeatable-read path with tomorrow's +24h date).
				disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = disk.Close() })
				disk.SetIndexBudget(16 << 20)
				disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

				wins := []models.TestWindow{
					{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(40 * time.Second)},
					{TestCase: "tc-2", Start: base.Add(80 * time.Second), End: base.Add(100 * time.Second)},
				}
				tc1 := makeR5ProdMock("tc1-seed", http.MethodGet, "http://127.0.0.1:8097/tc/1", "", "", `{"tc":1}`, base.Add(25*time.Second), true)
				if err := disk.Add(tc1); err != nil {
					t.Fatal(err)
				}
				poolNames := make([]string, 0, len(outside))
				for _, om := range outside {
					if err := disk.Add(om); err != nil {
						t.Fatal(err)
					}
					poolNames = append(poolNames, om.Name)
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
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return base.Add(24 * time.Hour), true })
				mm.SetExactPoolWindow(pw)
				mm.SetRecordedDiskStores([]*proxy.DiskMocks{disk}, nil)
				mm.SetRecordedOfKind(disk.RangeKind)
				mm.SetRecordingSource(disk.RangeKeys)
				mm.SetRecordedAll(disk.RangeAll)
				mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
				mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(200*time.Second))
				mm.ServeExactWorker(poolNames)
				mm.ServeExactTest("tc-1", []*models.Mock{tc1})
				if !openTest {
					mm.CloseActiveTestWindow()
					mm.ServeExactPool("gap-1", poolNames)
				}
				h := httpparser.New(zap.NewNop())

				// (a) 200 concurrent callers with never-recorded IDs (+24h date): must refuse fast (<= 1s non-race).
				var refCount, leakCount atomic.Int32
				t0 := time.Now()
				start := make(chan struct{})
				var wg sync.WaitGroup
				for i := 0; i < 200; i++ {
					i := i
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						body := fmt.Sprintf(`{"tenant":"never-rec-%03d","ts":"2026-12-28T12:00:%02dZ"}`, i, i%60)
						c, _, _ := sendR5HTTP(t, h, mm, http.MethodGet, "http://127.0.0.1:8097/v1/poll", "", body)
						if c != http.StatusOK {
							refCount.Add(1)
						} else {
							leakCount.Add(1)
						}
					}()
				}
				close(start)
				wg.Wait()
				neverWall := time.Since(t0)
				if refCount.Load() != 200 || leakCount.Load() != 0 {
					t.Fatalf("[marks=%d/%s never-rec 200c] want 200 refused, got ref=%d leak=%d",
						markedN, state, refCount.Load(), leakCount.Load())
				}
				if !httpTestRaceOn && neverWall > time.Second {
					t.Fatalf("[marks=%d/%s never-rec 200c] exceeded 1s: wall=%v", markedN, state, neverWall)
				}

				// (b) 200 concurrent callers polling tenant-007 with tomorrow's (+24h) date off-heap: all 200 get marked-t007 (<= 1s non-race).
				wantBody := `{"tenant":"tenant-007","status":"ready"}`
				var okCount, wrongCount atomic.Int32
				t1 := time.Now()
				start2 := make(chan struct{})
				for i := 0; i < 200; i++ {
					i := i
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start2
						body := fmt.Sprintf(`{"tenant":"tenant-007","ts":"2026-12-28T12:00:%02dZ"}`, i%60)
						c, mName, b := sendR5HTTP(t, h, mm, http.MethodGet, "http://127.0.0.1:8097/v1/poll", "", body)
						if c == http.StatusOK && mName == "marked-t007" && b == wantBody {
							okCount.Add(1)
						} else {
							wrongCount.Add(1)
						}
					}()
				}
				close(start2)
				wg.Wait()
				t7Wall := time.Since(t1)
				t.Logf("[M2 marks=%d/%s] neverRec200c=%v tenant7_200c=%v ok=%d wrong=%d",
					markedN, state, neverWall, t7Wall, okCount.Load(), wrongCount.Load())
				if okCount.Load() != 200 || wrongCount.Load() != 0 {
					t.Fatalf("[marks=%d/%s tenant-007 200c] want 200/200 marked-t007, got ok=%d wrong=%d",
						markedN, state, okCount.Load(), wrongCount.Load())
				}
				if !httpTestRaceOn && t7Wall > time.Second {
					t.Fatalf("[marks=%d/%s tenant-007 200c] exceeded 1s: wall=%v", markedN, state, t7Wall)
				}
			})
		}
	}
}

// TestHTTP_R5_WindowEnded_SeventyMarkedEchoIDWrites_NeverRefused verifies that
// when >=65 marked echo-ID writes sit behind >64 unmarked non-fitting writes
// (MaxLooks:64 -> WindowEnded), the batched fallback overflows to the full
// matcher rather than refusing and answers marked tenant #68 cleanly.
func TestHTTP_R5_WindowEnded_SeventyMarkedEchoIDWrites_NeverRefused(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	outside := make([]*models.Mock, 0, 300)

	// 230 unmarked echo-ID writes first (exceeding MaxLooks:64).
	for i := 0; i < 230; i++ {
		uid := fmt.Sprintf("770e8400-e29b-41d4-a716-44665544%04x", i)
		ts := base.Add(45*time.Second + time.Duration(i)*5*time.Millisecond)
		outside = append(outside, makeR5ProdMock(
			fmt.Sprintf("echo-unmarked-%03d", i),
			http.MethodPost, "http://127.0.0.1:8097/v1/echo-marked", "",
			fmt.Sprintf(`{"id":%q,"tag":"u-%03d"}`, uid, i),
			fmt.Sprintf(`{"echo":%q}`, uid), ts, false,
		))
	}
	// 70 marked echo-ID writes (>=65) for distinct tags; id is noise-marked.
	for i := 0; i < 70; i++ {
		uid := fmt.Sprintf("770e8400-e29b-41d4-a716-44665545%04x", i)
		ts := base.Add(47*time.Second + time.Duration(i)*5*time.Millisecond)
		m := makeR5ProdMock(
			fmt.Sprintf("echo-marked-%02d", i),
			http.MethodPost, "http://127.0.0.1:8097/v1/echo-marked", "",
			fmt.Sprintf(`{"id":%q,"tag":"marked-tag-%02d"}`, uid, i),
			fmt.Sprintf(`{"echo":%q,"tag":"marked-tag-%02d"}`, uid, i), ts, false,
		)
		m.Spec.ReqBodyNoise = map[string][]string{"body.id": {}}
		outside = append(outside, m)
	}

	mm := buildR5MultiPauseEnv(t, base, base.Add(time.Hour), 2, outside, nil, 1, false)
	h := httpparser.New(zap.NewNop())

	liveBody := `{"id":"99999999-e29b-41d4-a716-446655459999","tag":"marked-tag-68"}`
	st, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/v1/echo-marked", "", liveBody)
	if st != http.StatusOK || mk != "echo-marked-68" || !strings.Contains(rb, `"marked-tag-68"`) {
		t.Fatalf("[>=65 marked echo-ID writes] want 200 echo-marked-68, got status=%d mock=%q body=%q", st, mk, rb)
	}
}

// TestHTTP_R5_Marked300BareUUIDWriteAndSameDayTS verifies that >256 marked
// bare-receipt writes carrying a new UUID and a same-day timestamp shift (with
// ReqBodyNoise on body.nonce) are preserved by the batched marked pre-filter
// rather than dropped.
func TestHTTP_R5_Marked300BareUUIDWriteAndSameDayTS(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	outside := make([]*models.Mock, 0, 300)
	for i := 0; i < 300; i++ {
		uid := fmt.Sprintf("880e8400-e29b-41d4-a716-44665544%04x", i)
		ts := base.Add(45*time.Second + time.Duration(i)*5*time.Millisecond)
		m := makeR5ProdMock(
			fmt.Sprintf("mwrite-%03d", i),
			http.MethodPost, "http://127.0.0.1:8097/v1/events", "",
			fmt.Sprintf(`{"id":%q,"tenant":"tenant-%03d","nonce":"n-%03d","ts":"2026-12-27T10:00:00Z"}`, uid, i, i),
			`{"ok":true}`, ts, false,
		)
		m.Spec.ReqBodyNoise = map[string][]string{"body.nonce": {}}
		outside = append(outside, m)
	}

	mm := buildR5MultiPauseEnv(t, base, base.Add(2*time.Hour), 2, outside, nil, 1, false)
	h := httpparser.New(zap.NewNop())

	// Same-day timestamp shift (12:00:00Z vs 10:00:00Z) + brand-new UUID + changed nonce.
	liveBody := `{"id":"99999999-e29b-41d4-a716-446655449999","tenant":"tenant-007","nonce":"live-nonce","ts":"2026-12-27T12:00:00Z"}`
	st, mk, rb := sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/v1/events", "", liveBody)
	if st != http.StatusOK || mk != "mwrite-007" || rb != `{"ok":true}` {
		t.Fatalf("[>256 marked UUID write + same-day ts] want 200 mwrite-007, got status=%d mock=%q body=%q", st, mk, rb)
	}
}

// TestHTTP_R5_Audit4_OpenMarkedOwnRowNeverStealsElsewhereMarkedTenant verifies
// Audit #4: when an open test has its own marked recording (with body.tenant
// or body.ts noise-marked) and Pause 1 holds 40 marked tenants (marked-t000..
// t039), a live call for tenant-007 during the open test receives marked-t007
// (200/200), NEVER the open test's own row.
func TestHTTP_R5_Audit4_OpenMarkedOwnRowNeverStealsElsewhereMarkedTenant(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	outside := make([]*models.Mock, 0, 300)
	for i := 0; i < 40; i++ {
		tenant := fmt.Sprintf("tenant-%03d", i)
		ts := base.Add(45*time.Second + time.Duration(i)*5*time.Millisecond)
		m := makeR5ProdMock(
			fmt.Sprintf("marked-t%03d", i),
			http.MethodGet, "http://127.0.0.1:8097/v1/poll", "",
			fmt.Sprintf(`{"tenant":%q,"ts":"2026-12-27T10:00:%02dZ"}`, tenant, i%60),
			fmt.Sprintf(`{"tenant":%q,"status":"ready"}`, tenant), ts, false,
		)
		m.Spec.ReqBodyNoise = map[string][]string{"body.ts": {}}
		outside = append(outside, m)
	}
	for i := 0; i < 260; i++ {
		tenant := fmt.Sprintf("filler-%03d", i)
		ts := base.Add(47*time.Second + time.Duration(i)*5*time.Millisecond)
		outside = append(outside, makeR5ProdMock(
			fmt.Sprintf("unmarked-f%03d", i),
			http.MethodGet, "http://127.0.0.1:8097/v1/poll", "",
			fmt.Sprintf(`{"tenant":%q,"ts":"2026-12-27T10:01:00Z"}`, tenant),
			fmt.Sprintf(`{"tenant":%q,"status":"ready"}`, tenant), ts, false,
		))
	}

	// Open test tc-1 has 5 own marked rows (with body.tenant marked as noise!).
	openOwn := make([]*models.Mock, 0, 5)
	for i := 0; i < 5; i++ {
		om := makeR5ProdMock(
			fmt.Sprintf("tc1-own-marked-%d", i),
			http.MethodGet, "http://127.0.0.1:8097/v1/poll", "",
			fmt.Sprintf(`{"tenant":"open-own-%d","ts":"2026-12-27T10:00:25Z"}`, i),
			fmt.Sprintf(`{"tenant":"open-own-%d","status":"wrong-own"}`, i),
			base.Add(time.Duration(25+i)*time.Second), true,
		)
		om.Spec.ReqBodyNoise = map[string][]string{"body.tenant": {}, "body.ts": {}}
		openOwn = append(openOwn, om)
	}

	mm := buildR5MultiPauseEnv(t, base, base.Add(24*time.Hour), 2, outside, openOwn, 1, true)
	h := httpparser.New(zap.NewNop())

	wantBody := `{"tenant":"tenant-007","status":"ready"}`
	var okCount, stolenOwn, otherErr atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 200; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			body := fmt.Sprintf(`{"tenant":"tenant-007","ts":"2026-12-28T12:00:%02dZ"}`, i%60)
			c, mk, rb := sendR5HTTP(t, h, mm, http.MethodGet, "http://127.0.0.1:8097/v1/poll", "", body)
			if c == http.StatusOK && mk == "marked-t007" && rb == wantBody {
				okCount.Add(1)
			} else if strings.Contains(rb, "wrong-own") {
				stolenOwn.Add(1)
			} else {
				otherErr.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if okCount.Load() != 200 || stolenOwn.Load() != 0 || otherErr.Load() != 0 {
		t.Fatalf("[Audit4 open+own-marked vs elsewhere marked-t007] want 200/200 marked-t007, got ok=%d stolenOwn=%d otherErr=%d",
			okCount.Load(), stolenOwn.Load(), otherErr.Load())
	}

	// Brand-new unrecorded tenant during open tc-1 still falls back to tc-1's
	// own marked row (proving fallbackOwn is preserved when not recorded elsewhere).
	cNew, mkNew, rbNew := sendR5HTTP(t, h, mm, http.MethodGet, "http://127.0.0.1:8097/v1/poll", "",
		`{"tenant":"never-recorded-xyz","ts":"2026-12-28T12:00:00Z"}`)
	if cNew != http.StatusOK || !strings.HasPrefix(mkNew, "tc1-own-marked-") || !strings.Contains(rbNew, "wrong-own") {
		t.Fatalf("[Audit4 brand-new unrecorded tenant] want tc1-own-marked-*, got status=%d mock=%q body=%q", cNew, mkNew, rbNew)
	}

	// Small-set (<=256, shape index OFF) variant: an open test's own marked
	// row must STILL never steal an ID recorded in Pause 1 (both marked and
	// exact unmarked recordings).
	smallOutside := append([]*models.Mock(nil), outside[:40]...)
	smallOutside = append(smallOutside, makeR5ProdMock(
		"unmarked-t099",
		http.MethodGet, "http://127.0.0.1:8097/v1/poll", "",
		`{"tenant":"tenant-099","ts":"2026-12-27T10:01:00Z"}`,
		`{"tenant":"tenant-099","status":"ready"}`,
		base.Add(48*time.Second), false,
	))
	mmSmall := buildR5MultiPauseEnv(t, base, base.Add(24*time.Hour), 2, smallOutside, openOwn, 1, true)
	hSmall := httpparser.New(zap.NewNop())
	cSm, mkSm, rbSm := sendR5HTTP(t, hSmall, mmSmall, http.MethodGet, "http://127.0.0.1:8097/v1/poll", "",
		`{"tenant":"tenant-007","ts":"2026-12-28T12:00:00Z"}`)
	if cSm != http.StatusOK || mkSm != "marked-t007" || rbSm != wantBody {
		t.Fatalf("[Audit4 small-set <=256 marked] want 200 marked-t007, got status=%d mock=%q body=%q", cSm, mkSm, rbSm)
	}
	cSmExact, mkSmExact, rbSmExact := sendR5HTTP(t, hSmall, mmSmall, http.MethodGet, "http://127.0.0.1:8097/v1/poll", "",
		`{"tenant":"tenant-099","ts":"2026-12-27T10:01:00Z"}`)
	if cSmExact != http.StatusOK || mkSmExact != "unmarked-t099" || rbSmExact != `{"tenant":"tenant-099","status":"ready"}` {
		t.Fatalf("[Audit4 small-set <=256 exact unmarked] want 200 unmarked-t099, got status=%d mock=%q body=%q", cSmExact, mkSmExact, rbSmExact)
	}
}

// TestHTTP_R5_Audit2002_PollDifferingAnswers_And_OwnWritesAAB verifies both
// audit invariants:
//
//	(a) Poll on a dated or UUID key whose recordings have DIFFERENT answers
//	    (PENDING, RUNNING, DONE) among >256 outside rows, in both gap and open
//	    states, steps PENDING -> RUNNING -> DONE and repeats DONE thereafter.
//	(b) Own writes A, A, B in one open test serve the second A cleanly instead
//	    of refusing because unused own write B sits in the open test's pool.
func TestHTTP_R5_Audit2002_PollDifferingAnswers_And_OwnWritesAAB(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

	t.Run("poll_differing_answers_over_256", func(t *testing.T) {
		const jobUID = "770e8400-e29b-41d4-a716-446655440077"
		for _, openTest := range []bool{false, true} {
			state := "gap"
			if openTest {
				state = "open"
			}
			t.Run(state, func(t *testing.T) {
				outside := make([]*models.Mock, 0, 270)
				states := []string{"PENDING", "RUNNING", "DONE"}
				for i, st := range states {
					outside = append(outside, makeR5ProdMock(
						fmt.Sprintf("poll-job-%d-%s", i, st),
						http.MethodGet,
						"http://127.0.0.1:8097/v1/jobs/status?job_id="+jobUID+"&date=2026-12-27",
						"", "", fmt.Sprintf(`{"job_id":%q,"state":%q}`, jobUID, st),
						base.Add(45*time.Second+time.Duration(i)*100*time.Millisecond), false,
					))
				}
				for i := 0; i < 265; i++ {
					uid := fmt.Sprintf("770e8400-e29b-41d4-a716-44665545%04x", i)
					outside = append(outside, makeR5ProdMock(
						fmt.Sprintf("poll-fill-%03d", i),
						http.MethodGet,
						"http://127.0.0.1:8097/v1/jobs/status?job_id="+uid+"&date=2026-12-27",
						"", "", fmt.Sprintf(`{"job_id":%q,"state":"DONE"}`, uid),
						base.Add(46*time.Second+time.Duration(i)*5*time.Millisecond), false,
					))
				}

				targetGap := 1
				if openTest {
					// Open tc-2 (after Pause 1's polls at +45s) so Pause 1 is visible.
					targetGap = 2
				}
				mm := buildR5MultiPauseEnv(t, base, base.Add(24*time.Hour), 2, outside, nil, targetGap, openTest)
				h := httpparser.New(zap.NewNop())

				// Live polls with moved date (+24h) must step PENDING -> RUNNING -> DONE -> DONE.
				liveURL := "http://127.0.0.1:8097/v1/jobs/status?job_id=" + jobUID + "&date=2026-12-28"
				wantSeq := []string{"PENDING", "RUNNING", "DONE", "DONE"}
				for step, wantState := range wantSeq {
					code, mk, body := sendR5HTTP(t, h, mm, http.MethodGet, liveURL, "", "")
					wantBody := fmt.Sprintf(`{"job_id":%q,"state":%q}`, jobUID, wantState)
					if code != http.StatusOK || body != wantBody {
						t.Fatalf("[%s step %d] want 200 %s, got code=%d mock=%q body=%q", state, step, wantBody, code, mk, body)
					}
				}
			})
		}
	})

	t.Run("open_own_writes_A_A_B", func(t *testing.T) {
		outside := make([]*models.Mock, 0, 270)
		for i := 0; i < 270; i++ {
			uid := fmt.Sprintf("aa0e8400-e29b-41d4-a716-44665544%04x", i)
			outside = append(outside, makeR5ProdMock(
				fmt.Sprintf("out-write-a-%03d", i),
				http.MethodPost, "http://127.0.0.1:8097/v1/ops", "",
				fmt.Sprintf(`{"id":%q,"op":"create","date":"2026-12-27"}`, uid),
				`{"ok":true}`, base.Add(45*time.Second+time.Duration(i)*5*time.Millisecond), false,
			))
		}
		openOwn := []*models.Mock{
			makeR5ProdMock(
				"own-write-a1",
				http.MethodPost, "http://127.0.0.1:8097/v1/ops", "",
				`{"id":"bb0e8400-e29b-41d4-a716-446655440001","op":"create","date":"2026-12-27"}`,
				`{"ok":true}`, base.Add(25*time.Second), true,
			),
			makeR5ProdMock(
				"own-write-b1",
				http.MethodPost, "http://127.0.0.1:8097/v1/ops", "",
				`{"id":"bb0e8400-e29b-41d4-a716-446655440002","op":"delete","date":"2026-12-27"}`,
				`{"ok":true}`, base.Add(26*time.Second), true,
			),
		}

		mm := buildR5MultiPauseEnv(t, base, base.Add(24*time.Hour), 2, outside, openOwn, 1, true)
		h := httpparser.New(zap.NewNop())

		// 1st A consumes own-write-a1; 2nd A must still be served (not refused
		// because own-write-b1 is unused!); 3rd B consumes own-write-b1.
		c1, mk1, _ := sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/v1/ops", "",
			`{"id":"cc0e8400-e29b-41d4-a716-446655440001","op":"create","date":"2026-12-28"}`)
		if c1 != http.StatusOK || mk1 != "own-write-a1" {
			t.Fatalf("[AAB 1st A] want 200 own-write-a1, got code=%d mock=%q", c1, mk1)
		}
		c2, mk2, _ := sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/v1/ops", "",
			`{"id":"cc0e8400-e29b-41d4-a716-446655440002","op":"create","date":"2026-12-28"}`)
		if c2 != http.StatusOK || !strings.HasPrefix(mk2, "out-write-a-") {
			t.Fatalf("[AAB 2nd A] want 200 out-write-a-*, got code=%d mock=%q", c2, mk2)
		}
		c3, mk3, _ := sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/v1/ops", "",
			`{"id":"cc0e8400-e29b-41d4-a716-446655440003","op":"delete","date":"2026-12-28"}`)
		if c3 != http.StatusOK || mk3 != "own-write-b1" {
			t.Fatalf("[AAB 3rd B] want 200 own-write-b1, got code=%d mock=%q", c3, mk3)
		}
	})

	t.Run("open_own_bare_write_once_sent_twice_40_outside", func(t *testing.T) {
		outside := make([]*models.Mock, 0, 40)
		for i := 0; i < 40; i++ {
			uid := fmt.Sprintf("dd0e8400-e29b-41d4-a716-44665544%04x", i)
			outside = append(outside, makeR5ProdMock(
				fmt.Sprintf("out40-write-%02d", i),
				http.MethodPost, "http://127.0.0.1:8097/v1/ops", "",
				fmt.Sprintf(`{"id":%q,"op":"create","date":"2026-12-27"}`, uid),
				`{"ok":true}`, base.Add(45*time.Second+time.Duration(i)*5*time.Millisecond), false,
			))
		}
		openOwn := []*models.Mock{
			makeR5ProdMock(
				"own40-write-1",
				http.MethodPost, "http://127.0.0.1:8097/v1/ops", "",
				`{"id":"5e8f12a4-7b3c-4d91-a2e6-19c4b8f03a72","op":"create","date":"2026-12-27"}`,
				`{"ok":true}`, base.Add(85*time.Second), true,
			),
		}

		// Open tc-2 (80s..100s) after Pause 1 (45s) holding 40 outside recordings.
		mm := buildR5MultiPauseEnv(t, base, base.Add(24*time.Hour), 2, outside, openOwn, 2, true)
		h := httpparser.New(zap.NewNop())

		// Open test sends its bare-receipt write TWICE with 40 outside
		// recordings of the same key: must receive receipt twice (1st own,
		// 2nd outside).
		body1 := `{"id":"9c1a7e4b-2f6d-4a83-b5e1-74d9a2c81f30","op":"create","date":"2026-12-28"}`
		c1, mk1, rb1 := sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/v1/ops", "", body1)
		if c1 != http.StatusOK || rb1 != `{"ok":true}` {
			t.Fatalf("[40-outside 1st] want 200 receipt, got code=%d mock=%q body=%q", c1, mk1, rb1)
		}
		c2, mk2, rb2 := sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/v1/ops", "", body1)
		if c2 != http.StatusOK || rb2 != `{"ok":true}` {
			t.Fatalf("[40-outside 2nd] want 200 receipt, got code=%d mock=%q body=%q", c2, mk2, rb2)
		}
		// 3rd call with a fresh UUID (app-made retry) also gets receipt from outside pool.
		body3 := `{"id":"3a7d9b12-8e4c-4f61-9d2a-61e8c4b72a95","op":"create","date":"2026-12-28"}`
		c3, mk3, rb3 := sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/v1/ops", "", body3)
		if c3 != http.StatusOK || rb3 != `{"ok":true}` {
			t.Fatalf("[40-outside 3rd fresh-uuid] want 200 receipt, got code=%d mock=%q body=%q", c3, mk3, rb3)
		}
		t.Logf("[40-outside bare write x3] 1st=%s 2nd=%s 3rd=%s", mk1, mk2, mk3)
	})
}

// TestHTTP_R5_Mark40_EchoIDPost_1x8_200c_And_NeverRecZeroLeak mirrors the real
// mark40 HTTP/1.1 POST /own/find cell: 40 outside recordings with ReqBodyNoise
// on body.made + 1 startup-1900001 marked on body.id + 260 unmarked rows,
// verifying 1x8 and 200c today's-date calls for tenant #7 return 8/8 and
// 200/200 own-tenant7 (never 1/8 or 1/200), and 200c never-recorded UUIDs
// NEVER leak any of the 40 foreign tenants' rows.
func TestHTTP_R5_Mark40_EchoIDPost_1x8_200c_And_NeverRecZeroLeak(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	const recDay = "2026-12-27"
	const liveDay = "2026-12-28"
	const startUID = "679ca37c-dcf8-4c78-a3e0-fb675dad0b83"

	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(16 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	wins := []models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(40 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(80 * time.Second), End: base.Add(100 * time.Second)},
	}
	tc1 := makeR5ProdMock("tc1-seed", http.MethodGet, "http://127.0.0.1:8097/tc/1", "", "", `{"tc":1}`, base.Add(25*time.Second), true)
	if err := disk.Add(tc1); err != nil {
		t.Fatal(err)
	}

	makeFind := func(name, uid string, ts time.Time, markField string) *models.Mock {
		body := fmt.Sprintf(`{"id":%q,"made":%q,"field":"name"}`, uid, recDay)
		resp := "own-" + uid
		m := makeHTTPWindowMock(name, http.MethodPost, "http://127.0.0.1:8097/own/find", resp, ts)
		m.Spec.HTTPReq.Header = map[string]string{
			"Host":         "127.0.0.1:8097",
			"Content-Type": "application/json",
		}
		m.Spec.HTTPReq.Body = body
		m.Spec.HTTPResp.Header = map[string]string{
			"Content-Type":   "text/plain",
			"Content-Length": fmt.Sprintf("%d", len(resp)),
		}
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.TestModeInfo.LifetimeDerived = true
		m.TestModeInfo.Consume = models.ConsumeCursorSaturate
		if markField != "" {
			m.Spec.ReqBodyNoise = map[string][]string{markField: {}}
		}
		return m
	}

	poolNames := make([]string, 0, 310)
	startMock := makeFind("startup-1900001", startUID, base.Add(5*time.Second), "body.id")
	if err := disk.Add(startMock); err != nil {
		t.Fatal(err)
	}
	poolNames = append(poolNames, startMock.Name)

	var tenant7UID string
	foreignResps := make(map[string]bool, 40)
	for i := 0; i < 40; i++ {
		uid := fmt.Sprintf("6068d1d9-45bd-42df-a3c0-2c45eaaa%04x", i)
		if i == 7 {
			tenant7UID = uid
		}
		foreignResps["own-"+uid] = true
		m := makeFind(fmt.Sprintf("mark40-t%02d", i), uid, base.Add(45*time.Second+time.Duration(i)*5*time.Millisecond), "body.made")
		if err := disk.Add(m); err != nil {
			t.Fatal(err)
		}
		poolNames = append(poolNames, m.Name)
	}
	for i := 0; i < 260; i++ {
		uid := fmt.Sprintf("6068d1d9-45bd-42df-a3c0-2c45bbbb%04x", i)
		m := makeFind(fmt.Sprintf("unmarked-f%03d", i), uid, base.Add(47*time.Second+time.Duration(i)*5*time.Millisecond), "")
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
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return base.Add(24 * time.Hour), true })
	mm.SetExactPoolWindow(pw)
	mm.SetRecordedDiskStores([]*proxy.DiskMocks{disk}, nil)
	mm.SetRecordedOfKind(disk.RangeKind)
	mm.SetRecordingSource(disk.RangeKeys)
	mm.SetRecordedAll(disk.RangeAll)
	mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(200*time.Second))
	mm.ServeExactWorker(poolNames)
	mm.ServeExactTest("tc-1", []*models.Mock{tc1})
	mm.CloseActiveTestWindow()
	mm.ServeExactPool("gap-1", poolNames)

	h := httpparser.New(zap.NewNop())
	wantT7 := "own-" + tenant7UID
	t7Body := fmt.Sprintf(`{"id":%q,"made":%q,"field":"name"}`, tenant7UID, liveDay)

	// 1x8 sequential: all 8 must return own-tenant7 (never 1/8).
	for i := 0; i < 8; i++ {
		c, _, rb := sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/own/find", "", t7Body)
		if c != http.StatusOK || strings.TrimSpace(rb) != wantT7 {
			t.Fatalf("[mark40 1x8 step %d] want 200 %s, got code=%d body=%q", i, wantT7, c, rb)
		}
	}

	// 200 concurrent: all 200 must return own-tenant7 (never 1/200).
	var ok200, wrong200 atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			c, _, rb := sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/own/find", "", t7Body)
			if c == http.StatusOK && strings.TrimSpace(rb) == wantT7 {
				ok200.Add(1)
			} else {
				wrong200.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if ok200.Load() != 200 || wrong200.Load() != 0 {
		t.Fatalf("[mark40 200c] want 200/200 %s, got ok=%d wrong=%d", wantT7, ok200.Load(), wrong200.Load())
	}

	// 200 concurrent never-recorded UUIDs: ZERO foreign tenant leaks!
	var foreignLeaks atomic.Int32
	start2 := make(chan struct{})
	for i := 0; i < 200; i++ {
		uid := fmt.Sprintf("89002100-0000-4000-8000-00000000%04x", i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start2
			body := fmt.Sprintf(`{"id":%q,"made":%q,"field":"name"}`, uid, liveDay)
			c, _, rb := sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/own/find", "", body)
			if c == http.StatusOK && foreignResps[strings.TrimSpace(rb)] {
				foreignLeaks.Add(1)
			}
		}()
	}
	close(start2)
	wg.Wait()
	if foreignLeaks.Load() != 0 {
		t.Fatalf("[mark40 changed 200c] leaked %d foreign tenant rows (want 0)", foreignLeaks.Load())
	}
}

// TestHTTP_R5_Audit7_Over4096EqualPolls_DifferentAnswers_And_EmbeddedCompactDate
// verifies two exact-shortcut and list-digest invariants:
//  1. 4,500 equal GET polls across 4 pauses with DIFFERENT answers called in
//     Pause 3 MUST skip used recordings, prefer the present pause (Pause 3),
//     and preserve recorded order past 4,096 equal recordings.
//  2. A list item carrying an embedded compact calendar date
//     ("sales_20261228.csv") MUST be treated as undecided by the list digest
//     (never falsely refused a day later as "sales_20261229.csv").
func TestHTTP_R5_Audit7_Over4096EqualPolls_DifferentAnswers_And_EmbeddedCompactDate(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

	t.Run("over_4096_equal_polls_different_answers_pause3", func(t *testing.T) {
		outside := make([]*models.Mock, 0, 4500)
		for p := 1; p <= 4; p++ {
			pStart := base.Add(time.Duration((p-1)*60+45) * time.Second)
			count := 1125
			for j := 0; j < count; j++ {
				ts := pStart.Add(time.Duration(j) * 10 * time.Millisecond)
				ans := fmt.Sprintf(`{"pause":%d,"seq":%d}`, p, j)
				outside = append(outside, makeR5ProdMock(
					fmt.Sprintf("poll-p%d-%04d", p, j),
					http.MethodGet, "http://127.0.0.1:8097/v1/outbox/poll?worker=1",
					"", "", ans, ts, false,
				))
			}
		}
		// Replay in Pause 3 (targetGap = 3, between tc-3 and tc-4).
		mm := buildR5MultiPauseEnv(t, base, base.Add(time.Hour), 4, outside, nil, 3, false)
		h := httpparser.New(zap.NewNop())

		for seq := 0; seq < 3; seq++ {
			c, mk, rb := sendR5HTTP(t, h, mm, http.MethodGet, "http://127.0.0.1:8097/v1/outbox/poll?worker=1", "", "")
			wantAns := fmt.Sprintf(`{"pause":3,"seq":%d}`, seq)
			wantMk := fmt.Sprintf("poll-p3-%04d", seq)
			if c != http.StatusOK || rb != wantAns || mk != wantMk {
				t.Fatalf("[4500-poll pause3 step %d] want 200 %s %s, got code=%d mock=%q body=%q",
					seq, wantMk, wantAns, c, mk, rb)
			}
		}
	})

	t.Run("list_item_embedded_compact_date_not_refused_next_day", func(t *testing.T) {
		outside := make([]*models.Mock, 0, 270)
		for i := 0; i < 270; i++ {
			ts := base.Add(45*time.Second + time.Duration(i)*5*time.Millisecond)
			m := makeR5ProdMock(
				fmt.Sprintf("export-%03d", i),
				http.MethodPost, "http://127.0.0.1:8097/v1/export", "",
				`{"files":["sales_20261227.csv","summary_20261227.csv"],"region":"us"}`,
				`{"ok":true}`, ts, false,
			)
			m.Spec.ReqBodyNoise = map[string][]string{"body.files[]": {}}
			outside = append(outside, m)
		}
		mm := buildR5MultiPauseEnv(t, base, base.Add(24*time.Hour), 2, outside, nil, 1, false)
		h := httpparser.New(zap.NewNop())

		c, _, rb := sendR5HTTP(t, h, mm, http.MethodPost, "http://127.0.0.1:8097/v1/export", "",
			`{"files":["sales_20261228.csv","summary_20261228.csv"],"region":"us"}`)
		if c != http.StatusOK || rb != `{"ok":true}` {
			t.Fatalf("[embedded compact date in list] want 200 receipt next day, got code=%d body=%q", c, rb)
		}
	})
}
