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

type counting1730DB struct {
	*proxy.MockManager
	streamCalls atomic.Int64
	streamMocks atomic.Int64
}

func (c *counting1730DB) StreamWindowOffHeapCohort(kind models.Kind, keys []string, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	c.streamCalls.Add(1)
	return c.MockManager.StreamWindowOffHeapCohort(kind, keys, chunkSize, func(chunk []*models.Mock) bool {
		c.streamMocks.Add(int64(len(chunk)))
		return visit(chunk)
	})
}

func (c *counting1730DB) StreamWindowOffHeapCohortPartitioned(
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

func make1730Body(uid, day string, mode string) string {
	switch mode {
	case "list1":
		return fmt.Sprintf(`{"ids":[%q],"before":%q,"fields":["name","price"]}`, uid, day)
	case "list20":
		elems := make([]string, 20)
		for i := 0; i < 20; i++ {
			elems[i] = fmt.Sprintf(`"sku-%02d"`, i+1)
		}
		return fmt.Sprintf(`{"id":%q,"before":%q,"items":[%s]}`, uid, day, strings.Join(elems, ","))
	default:
		return fmt.Sprintf(`{"id":%q,"before":%q,"field":"name"}`, uid, day)
	}
}

func make1730FindMock(name, uid, recDay, mode string, ts time.Time, perTest, withNoiseMark bool) *models.Mock {
	reqBody := make1730Body(uid, recDay, mode)
	respBody := "own-" + uid
	m := makeHTTPWindowMock(name, http.MethodPost, "http://127.0.0.1:8097/own/find", respBody, ts)
	m.Spec.HTTPReq.Header = map[string]string{
		"Host":         "127.0.0.1:8097",
		"Content-Type": "application/json",
	}
	m.Spec.HTTPReq.Body = reqBody
	m.Spec.HTTPResp.Header = map[string]string{
		"Content-Type":   "text/plain",
		"Content-Length": fmt.Sprintf("%d", len(respBody)),
	}
	if withNoiseMark {
		if mode == "list1" {
			m.Spec.ReqBodyNoise = map[string][]string{"body.ids[]": {}}
		} else {
			m.Spec.ReqBodyNoise = map[string][]string{"body.id": {}}
		}
	}
	if perTest {
		m.TestModeInfo.IsFiltered = true
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.TestModeInfo.LifetimeDerived = true
		m.TestModeInfo.Consume = models.ConsumeCursorSaturate
	} else {
		// Outside-every-test recordings in real same6000/arrp sets carry
		// LifetimePerTest (IsFiltered=false, outside every test window).
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.TestModeInfo.LifetimeDerived = true
		m.TestModeInfo.Consume = models.ConsumeCursorSaturate
	}
	return m
}

// TestHTTP_1738_Mix100New100OtherPause_OneMarkedIn15000 pins INBOX 17:38 #1-#3:
// Among 15,000 off-heap HTTP/1.1 POST /own/find recordings, ONE recording
// (startup 1900001) carries a natural noise mark on the identity field
// (body.id without a list; body.ids with a list). Between tests (pause 1),
// 200 concurrent callers send 100 new UUIDs + 100 UUIDs recorded ONCE in
// another pause (pauses 2..4) with today's date:
//   - A marked recording MUST NEVER answer a call whose UUID is recorded
//     somewhere else in the set (100/100 other-pause UUIDs refused, 0 x 1900001).
//   - Never-recorded UUIDs never receive an unmarked recording's row.
//   - All 200 concurrent callers finish within 1s with zero giant off-heap walks.
func TestHTTP_1738_Mix100New100OtherPause_OneMarkedIn15000(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	const (
		recDay   = "2026-12-27"
		liveDay  = "2026-12-28"
		startUID = "679ca37c-dcf8-4c78-a3e0-fb675dad0b83"
		sameUID  = "9a452baa-9c13-4a87-a691-34291aeb2bf0"
		totalN   = 15000
	)
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(24 * time.Hour)
	wins := []models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(40 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(120 * time.Second), End: base.Add(140 * time.Second)},
		{TestCase: "tc-3", Start: base.Add(220 * time.Second), End: base.Add(240 * time.Second)},
		{TestCase: "tc-4", Start: base.Add(320 * time.Second), End: base.Add(340 * time.Second)},
		{TestCase: "tc-5", Start: base.Add(420 * time.Second), End: base.Add(440 * time.Second)},
	}
	h := httpparser.New(zap.NewNop())

	for _, mode := range []string{"plain", "list1"} {
		t.Run(mode, func(t *testing.T) {
			disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(16 << 20)
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

			// ONE marked recording among 15,000: startup 1900001 with noise on
			// body.id (plain) or body.ids (list1).
			if err := disk.Add(make1730FindMock("startup-1900001", startUID, recDay, mode, base.Add(5*time.Second), false, true)); err != nil {
				t.Fatal(err)
			}
			tc1 := makeHTTPWindowMock("tc1-seed", http.MethodGet, "http://127.0.0.1:8097/tc1", `{"tc":1}`, base.Add(25*time.Second))
			tc1.TestModeInfo.IsFiltered = true
			tc1.TestModeInfo.Lifetime = models.LifetimePerTest
			tc1.TestModeInfo.LifetimeDerived = true
			if err := disk.Add(tc1); err != nil {
				t.Fatal(err)
			}

			poolNames := make([]string, 0, totalN+1)
			poolNames = append(poolNames, "startup-1900001")
			otherPauseUIDs := make([]string, 0, 100)

			// Pause 1 (between tc-1 and tc-2): 3,000 copies of sameUID + 1,000 unique pause-1 UUIDs.
			for i := 0; i < 3000; i++ {
				nm := fmt.Sprintf("p1-same-%04d", i+1)
				poolNames = append(poolNames, nm)
				if err := disk.Add(make1730FindMock(nm, sameUID, recDay, mode, base.Add(45*time.Second+time.Duration(i)*10*time.Millisecond), false, false)); err != nil {
					t.Fatal(err)
				}
			}
			for i := 0; i < 1000; i++ {
				uid := fmt.Sprintf("30010000-0000-4000-8000-00000000%04x", i+1)
				nm := fmt.Sprintf("p1-uniq-%04d", i+1)
				poolNames = append(poolNames, nm)
				if err := disk.Add(make1730FindMock(nm, uid, recDay, mode, base.Add(80*time.Second+time.Duration(i)*10*time.Millisecond), false, false)); err != nil {
					t.Fatal(err)
				}
			}

			// Pauses 2..4 (another pause, after tc-2): 100 target unique UUIDs +
			// 2,000 sameUID + 8,900 filler unique UUIDs = 15,000 total outside recordings.
			for i := 0; i < 100; i++ {
				p := (i % 3) + 2
				pStart := base.Add(time.Duration((p-1)*100+45) * time.Second)
				uid := fmt.Sprintf("30020000-0000-4000-8000-00000000%04x", i+1)
				otherPauseUIDs = append(otherPauseUIDs, uid)
				nm := fmt.Sprintf("p%d-target-%03d", p, i+1)
				poolNames = append(poolNames, nm)
				if err := disk.Add(make1730FindMock(nm, uid, recDay, mode, pStart.Add(time.Duration(i)*100*time.Millisecond), false, false)); err != nil {
					t.Fatal(err)
				}
			}
			for i := 0; i < 2000; i++ {
				p := (i % 3) + 2
				pStart := base.Add(time.Duration((p-1)*100+56) * time.Second)
				nm := fmt.Sprintf("p%d-same-%04d", p, i+1)
				poolNames = append(poolNames, nm)
				if err := disk.Add(make1730FindMock(nm, sameUID, recDay, mode, pStart.Add(time.Duration(i)*10*time.Millisecond), false, false)); err != nil {
					t.Fatal(err)
				}
			}
			for i := 0; i < 8900; i++ {
				p := (i % 3) + 2
				pStart := base.Add(time.Duration((p-1)*100+77) * time.Second)
				uid := fmt.Sprintf("30090000-0000-4000-8000-00000000%04x", i+1)
				nm := fmt.Sprintf("p%d-fill-%04d", p, i+1)
				poolNames = append(poolNames, nm)
				if err := disk.Add(make1730FindMock(nm, uid, recDay, mode, pStart.Add(time.Duration(i)*time.Millisecond), false, false)); err != nil {
					t.Fatal(err)
				}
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

			type callSpec struct {
				uid   string
				isNew bool
			}
			calls := make([]callSpec, 0, 200)
			for i := 0; i < 100; i++ {
				calls = append(calls, callSpec{
					uid:   fmt.Sprintf("89007000-0000-4000-8000-00000000%04x", i+1),
					isNew: true,
				})
			}
			for _, u := range otherPauseUIDs {
				calls = append(calls, callSpec{uid: u, isNew: false})
			}

			var newRef, newMarked, newUnmarkedWrong atomic.Int32
			var otherRef, otherMarked1900001, otherRight, otherWrong atomic.Int32

			start := make(chan struct{})
			var wg sync.WaitGroup
			t0 := time.Now()
			for _, c := range calls {
				c := c
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					code, _, body := sendRealDoorHTTP(t, h, db, http.MethodPost, "http://127.0.0.1:8097/own/find", make1730Body(c.uid, liveDay, mode))
					if code != http.StatusOK {
						if c.isNew {
							newRef.Add(1)
						} else {
							otherRef.Add(1)
						}
						return
					}
					got := strings.TrimSpace(body)
					if c.isNew {
						if got == "own-"+startUID {
							newMarked.Add(1)
						} else {
							newUnmarkedWrong.Add(1)
						}
					} else {
						switch got {
						case "own-" + c.uid:
							otherRight.Add(1)
						case "own-" + startUID:
							otherMarked1900001.Add(1)
						default:
							otherWrong.Add(1)
						}
					}
				}()
			}
			close(start)
			wg.Wait()
			elapsed := time.Since(t0)

			t.Logf("[17:38 %s 15k 1-marked mix 200c] wall=%v streamCalls=%d streamMocks=%d | new(ref=%d marked=%d unmarkedWrong=%d) otherPause(ref=%d right=%d leaked1900001=%d wrong=%d)",
				mode, elapsed, db.streamCalls.Load(), db.streamMocks.Load(),
				newRef.Load(), newMarked.Load(), newUnmarkedWrong.Load(),
				otherRef.Load(), otherRight.Load(), otherMarked1900001.Load(), otherWrong.Load())

			if otherMarked1900001.Load() != 0 || otherWrong.Load() != 0 || otherRef.Load() != 100 {
				t.Errorf("[%s] other-pause recorded UUIDs MUST be refused (0 x marked 1900001, 0 wrong), got ref=%d right=%d leaked1900001=%d wrong=%d",
					mode, otherRef.Load(), otherRight.Load(), otherMarked1900001.Load(), otherWrong.Load())
			}
			if newUnmarkedWrong.Load() != 0 {
				t.Errorf("[%s] new UUIDs got %d unmarked foreign rows", mode, newUnmarkedWrong.Load())
			}
			if db.streamCalls.Load() > 0 {
				t.Errorf("[%s] 1 marked mock among 15,000 forced giant off-heap walk: streamCalls=%d streamMocks=%d",
					mode, db.streamCalls.Load(), db.streamMocks.Load())
			}
			// Under -race we check answers, data races, and streamCalls == 0
			// rather than wall time; the normal build keeps the exact 1s bound.
			if !httpTestRaceOn && elapsed > 1*time.Second {
				t.Errorf("[%s] 200 concurrent callers with 1 marked recording among 15,000 exceeded 1s: wall=%v", mode, elapsed)
			}
		})
	}
}

// TestHTTP_1748_OpenTest_SixMarkedInOtherTest_NeverAnswer pins INBOX 17:48 #1:
// With Test 2 open (5 own rows) and 6 noise-marked recordings belonging to
// ANOTHER test (Test 5) in the staged set, 200 concurrent callers sending
// (a) a recorded pause-1 UUID with today's date, and (b) 200 new UUIDs with
// today's date MUST NEVER receive any of Test 5's 6 marked recordings, in both
// plain (body.id) and list1 (body.ids[]) forms, finishing within 1s.
func TestHTTP_1748_OpenTest_SixMarkedInOtherTest_NeverAnswer(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	const (
		recDay   = "2026-12-27"
		liveDay  = "2026-12-28"
		startUID = "679ca37c-dcf8-4c78-a3e0-fb675dad0b83"
		outsideN = 4500
	)
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(24 * time.Hour)
	wins := []models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(40 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(120 * time.Second), End: base.Add(140 * time.Second)},
		{TestCase: "tc-3", Start: base.Add(220 * time.Second), End: base.Add(240 * time.Second)},
		{TestCase: "tc-4", Start: base.Add(320 * time.Second), End: base.Add(340 * time.Second)},
		{TestCase: "tc-5", Start: base.Add(420 * time.Second), End: base.Add(440 * time.Second)},
	}
	h := httpparser.New(zap.NewNop())

	for _, mode := range []string{"plain", "list1"} {
		t.Run(mode, func(t *testing.T) {
			disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(16 << 20)
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

			if err := disk.Add(make1730FindMock("startup-1900001", startUID, recDay, mode, base.Add(5*time.Second), false, false)); err != nil {
				t.Fatal(err)
			}
			tc1 := makeHTTPWindowMock("tc1-seed", http.MethodGet, "http://127.0.0.1:8097/tc1", `{"tc":1}`, base.Add(25*time.Second))
			tc1.TestModeInfo.IsFiltered = true
			tc1.TestModeInfo.Lifetime = models.LifetimePerTest
			tc1.TestModeInfo.LifetimeDerived = true
			if err := disk.Add(tc1); err != nil {
				t.Fatal(err)
			}

			tc2Own := make([]*models.Mock, 0, 5)
			tc2OwnResps := make(map[string]bool, 5)
			for i := 0; i < 5; i++ {
				uid := fmt.Sprintf("5be46b0c-eb52-41d0-aba2-0af9e88f%04x", i+1)
				tc2OwnResps["own-"+uid] = true
				om := make1730FindMock(fmt.Sprintf("tc2-own-%d", i+1), uid, recDay, mode, base.Add(time.Duration(122+i)*time.Second), true, false)
				tc2Own = append(tc2Own, om)
				if err := disk.Add(om); err != nil {
					t.Fatal(err)
				}
			}

			// 6 noise-marked recordings belonging to ANOTHER test (tc-5).
			tc5MarkedResps := make(map[string]bool, 6)
			for i := 0; i < 6; i++ {
				uid := fmt.Sprintf("55555555-0000-4000-8000-00000000%04x", i+1)
				tc5MarkedResps["own-"+uid] = true
				m5 := make1730FindMock(fmt.Sprintf("tc5-marked-%d", i+1), uid, recDay, mode, base.Add(time.Duration(422+i)*time.Second), true, true)
				if err := disk.Add(m5); err != nil {
					t.Fatal(err)
				}
			}

			poolNames := make([]string, 0, outsideN+251)
			poolNames = append(poolNames, "startup-1900001")
			const recP1UID = "30050000-0000-4000-8000-000000000097"
			for i := 0; i < 250; i++ {
				nm := fmt.Sprintf("p1-same-%03d", i+1)
				poolNames = append(poolNames, nm)
				if err := disk.Add(make1730FindMock(nm, recP1UID, recDay, mode, base.Add(45*time.Second+time.Duration(i)*10*time.Millisecond), false, false)); err != nil {
					t.Fatal(err)
				}
			}
			for i := 0; i < outsideN; i++ {
				uid := fmt.Sprintf("30050000-0000-4000-8000-00000001%04x", i+1)
				nm := fmt.Sprintf("p1-rec-%04d", i+1)
				poolNames = append(poolNames, nm)
				if err := disk.Add(make1730FindMock(nm, uid, recDay, mode, base.Add(50*time.Second+time.Duration(i)*10*time.Millisecond), false, false)); err != nil {
					t.Fatal(err)
				}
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
			mm.ServeExactTest("tc-2", tc2Own)
			db := &counting1730DB{MockManager: mm}

			// Sub-case A: 200 concurrent callers with recorded pause-1 UUID + today.
			t.Run("recorded_id_today_200c", func(t *testing.T) {
				var right, tc5Leak, wrong atomic.Int32
				start := make(chan struct{})
				var wg sync.WaitGroup
				t0 := time.Now()
				for i := 0; i < 200; i++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						code, _, body := sendRealDoorHTTP(t, h, db, http.MethodPost, "http://127.0.0.1:8097/own/find", make1730Body(recP1UID, liveDay, mode))
						got := strings.TrimSpace(body)
						if code == http.StatusOK && got == "own-"+recP1UID {
							right.Add(1)
						} else if code == http.StatusOK && tc5MarkedResps[got] {
							tc5Leak.Add(1)
						} else {
							wrong.Add(1)
						}
					}()
				}
				close(start)
				wg.Wait()
				elapsed := time.Since(t0)
				t.Logf("[17:48 %s open tc2 recID 200c] wall=%v streamCalls=%d right=%d tc5Leak=%d wrong=%d",
					mode, elapsed, db.streamCalls.Load(), right.Load(), tc5Leak.Load(), wrong.Load())
				if tc5Leak.Load() != 0 || right.Load() != 200 || wrong.Load() != 0 {
					t.Errorf("[%s open tc2 recID 200c] want right=200 tc5Leak=0 wrong=0, got right=%d tc5Leak=%d wrong=%d",
						mode, right.Load(), tc5Leak.Load(), wrong.Load())
				}
				if db.streamCalls.Load() > 0 {
					t.Errorf("[%s open tc2 recID 200c] unexpected off-heap walk: streamCalls=%d", mode, db.streamCalls.Load())
				}
				// Under -race we check answers, data races, and streamCalls == 0
				// rather than wall time; the normal build keeps the exact 1s bound.
				if !httpTestRaceOn && elapsed > 1*time.Second {
					t.Errorf("[%s open tc2 recID 200c] exceeded 1s: wall=%v", mode, elapsed)
				}
			})

			// Sub-case B: 200 concurrent callers with new UUIDs + today (5 tc-2 own rows + 195 refused; 0 tc-5 marked leaks).
			t.Run("new_id_today_200c", func(t *testing.T) {
				var ownServed, refused, tc5Leak, wrong atomic.Int32
				start := make(chan struct{})
				var wg sync.WaitGroup
				t0 := time.Now()
				for i := 0; i < 200; i++ {
					uid := fmt.Sprintf("89008800-0000-4000-8000-00000000%04x", i+1)
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						code, _, body := sendRealDoorHTTP(t, h, db, http.MethodPost, "http://127.0.0.1:8097/own/find", make1730Body(uid, liveDay, mode))
						if code != http.StatusOK {
							refused.Add(1)
							return
						}
						got := strings.TrimSpace(body)
						if tc2OwnResps[got] {
							ownServed.Add(1)
						} else if tc5MarkedResps[got] {
							tc5Leak.Add(1)
						} else {
							wrong.Add(1)
						}
					}()
				}
				close(start)
				wg.Wait()
				elapsed := time.Since(t0)
				t.Logf("[17:48 %s open tc2 newID 200c] wall=%v streamCalls=%d own=%d ref=%d tc5Leak=%d wrong=%d",
					mode, elapsed, db.streamCalls.Load(), ownServed.Load(), refused.Load(), tc5Leak.Load(), wrong.Load())
				if tc5Leak.Load() != 0 || ownServed.Load() != 5 || refused.Load() != 195 || wrong.Load() != 0 {
					t.Errorf("[%s open tc2 newID 200c] want own=5 ref=195 tc5Leak=0 wrong=0, got own=%d ref=%d tc5Leak=%d wrong=%d",
						mode, ownServed.Load(), refused.Load(), tc5Leak.Load(), wrong.Load())
				}
				if db.streamCalls.Load() > 0 {
					t.Errorf("[%s open tc2 newID 200c] unexpected off-heap walk: streamCalls=%d", mode, db.streamCalls.Load())
				}
				// Under -race we check answers, data races, and streamCalls == 0
				// rather than wall time; the normal build keeps the exact 1s bound.
				if !httpTestRaceOn && elapsed > 1*time.Second {
					t.Errorf("[%s open tc2 newID 200c] exceeded 1s: wall=%v", mode, elapsed)
				}
			})
		})
	}
}

// TestHTTP_1730_FewNoiseMarks_PlannableAndList20_1And200Callers verifies
// INBOX 17:30 #1: when 5 out of 4,500+ off-heap HTTP/1.1 recordings carry
// auto-replay noise marks on the identity/list field (body.id / body.ids),
// both plannable (plain, list1) and unplannable (list20) calls keep O(1)/single-
// wave performance (zero per-caller giant off-heap walks, <=1s) and exact
// answers across 1 and 200 concurrent callers, in both gap and open-test states.
func TestHTTP_1730_FewNoiseMarks_PlannableAndList20_1And200Callers(t *testing.T) {
	provenswitch.Pin(false)
	t.Cleanup(provenswitch.Unpin)

	const (
		recDay   = "2026-12-27"
		liveDay  = "2026-12-28"
		startUID = "679ca37c-dcf8-4c78-a3e0-fb675dad0b83"
		outsideN = 4500
	)
	base := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := base.Add(24 * time.Hour)
	wins := []models.TestWindow{
		{TestCase: "tc-1", Start: base.Add(20 * time.Second), End: base.Add(40 * time.Second)},
		{TestCase: "tc-2", Start: base.Add(120 * time.Second), End: base.Add(140 * time.Second)},
		{TestCase: "tc-3", Start: base.Add(220 * time.Second), End: base.Add(240 * time.Second)},
	}

	buildEnv := func(t *testing.T, mode string, openTC2 bool) (*counting1730DB, string, map[string]bool) {
		t.Helper()
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		if err := disk.Add(make1730FindMock("startup-1900001", startUID, recDay, mode, base.Add(5*time.Second), false, false)); err != nil {
			t.Fatal(err)
		}
		tc1 := makeHTTPWindowMock("tc1-seed", http.MethodGet, "http://127.0.0.1:8097/tc1", `{"tc":1}`, base.Add(25*time.Second))
		tc1.TestModeInfo.IsFiltered = true
		tc1.TestModeInfo.Lifetime = models.LifetimePerTest
		tc1.TestModeInfo.LifetimeDerived = true
		if err := disk.Add(tc1); err != nil {
			t.Fatal(err)
		}

		ownRespSet := make(map[string]bool, 5)
		tc2Own := make([]*models.Mock, 0, 5)
		for i := 0; i < 5; i++ {
			uid := fmt.Sprintf("5be46b0c-eb52-41d0-aba2-0af9e88f%04x", i+1)
			ownRespSet["own-"+uid] = true
			om := make1730FindMock(fmt.Sprintf("tc2-own-%d", i+1), uid, recDay, mode, base.Add(time.Duration(122+i)*time.Second), true, false)
			tc2Own = append(tc2Own, om)
			if err := disk.Add(om); err != nil {
				t.Fatal(err)
			}
		}

		poolNames := make([]string, 0, outsideN+251)
		poolNames = append(poolNames, "startup-1900001")
		const rec150UID = "30050000-0000-4000-8000-000000000097"
		for i := 0; i < 250; i++ {
			nm := fmt.Sprintf("p1-same-%03d", i+1)
			poolNames = append(poolNames, nm)
			if err := disk.Add(make1730FindMock(nm, rec150UID, recDay, mode, base.Add(45*time.Second+time.Duration(i)*10*time.Millisecond), false, false)); err != nil {
				t.Fatal(err)
			}
		}
		for i := 0; i < outsideN; i++ {
			uid := fmt.Sprintf("7528bb37-3ef5-4f94-ab17-1560a7c4%04x", i+1)
			marked := i >= 10 && i < 15
			nm := fmt.Sprintf("p1-rec-%04d", i+1)
			poolNames = append(poolNames, nm)
			if err := disk.Add(make1730FindMock(nm, uid, recDay, mode, base.Add(50*time.Second+time.Duration(i)*10*time.Millisecond), false, marked)); err != nil {
				t.Fatal(err)
			}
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
		if openTC2 {
			mm.ServeExactTest("tc-2", tc2Own)
		}
		return &counting1730DB{MockManager: mm}, rec150UID, ownRespSet
	}

	h := httpparser.New(zap.NewNop())

	for _, mode := range []string{"plain", "list1", "list20"} {
		callers := 200
		if mode == "list20" {
			callers = 50
		}
		t.Run(mode+"/open_new_uuid_concurrent_5own", func(t *testing.T) {
			db, _, ownRespSet := buildEnv(t, mode, true)
			markedRespSet := make(map[string]bool, 5)
			for i := 10; i < 15; i++ {
				uid := fmt.Sprintf("7528bb37-3ef5-4f94-ab17-1560a7c4%04x", i+1)
				markedRespSet["own-"+uid] = true
			}
			var ownServed, markedServed, refused, wrong atomic.Int32
			start := make(chan struct{})
			var wg sync.WaitGroup
			t0 := time.Now()
			for i := 0; i < callers; i++ {
				uid := fmt.Sprintf("fe94b605-86be-49b3-a8e2-9c9d32e9%04x", i+1)
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					code, _, body := sendRealDoorHTTP(t, h, db, http.MethodPost, "http://127.0.0.1:8097/own/find", make1730Body(uid, liveDay, mode))
					if code != http.StatusOK {
						refused.Add(1)
						return
					}
					got := strings.TrimSpace(body)
					if ownRespSet[got] {
						ownServed.Add(1)
					} else if markedRespSet[got] {
						markedServed.Add(1)
					} else {
						wrong.Add(1)
					}
				}()
			}
			close(start)
			wg.Wait()
			elapsed := time.Since(t0)
			t.Logf("[%s open new %dc] wall=%v streamCalls=%d streamMocks=%d own=%d marked=%d ref=%d wrong=%d",
				mode, callers, elapsed, db.streamCalls.Load(), db.streamMocks.Load(),
				ownServed.Load(), markedServed.Load(), refused.Load(), wrong.Load())
			if ownServed.Load() != 5 || markedServed.Load() != int32(callers-5) || refused.Load() != 0 || wrong.Load() != 0 {
				t.Errorf("[%s open new %dc] want own=5 marked=%d ref=0 wrong=0, got own=%d marked=%d ref=%d wrong=%d",
					mode, callers, callers-5, ownServed.Load(), markedServed.Load(), refused.Load(), wrong.Load())
			}
			// Under -race we check answers, data races, and streamCalls == 0
			// rather than wall time; the normal build keeps the exact 2s bound.
			if db.streamCalls.Load() > 0 || (!httpTestRaceOn && elapsed > 2*time.Second) {
				t.Errorf("[%s open new %dc] 5 noise-marked mocks stalled or walked off-heap: wall=%v streamCalls=%d streamMocks=%d",
					mode, callers, elapsed, db.streamCalls.Load(), db.streamMocks.Load())
			}
		})

		t.Run(mode+"/gap_recorded_150_today_concurrent", func(t *testing.T) {
			db, rec150UID, _ := buildEnv(t, mode, false)
			var right, wrong atomic.Int32
			start := make(chan struct{})
			var wg sync.WaitGroup
			t0 := time.Now()
			for i := 0; i < callers; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					code, _, body := sendRealDoorHTTP(t, h, db, http.MethodPost, "http://127.0.0.1:8097/own/find", make1730Body(rec150UID, liveDay, mode))
					if code == http.StatusOK && strings.TrimSpace(body) == "own-"+rec150UID {
						right.Add(1)
					} else {
						wrong.Add(1)
					}
				}()
			}
			close(start)
			wg.Wait()
			elapsed := time.Since(t0)
			t.Logf("[%s gap rec150 %dc] wall=%v streamCalls=%d streamMocks=%d right=%d wrong=%d",
				mode, callers, elapsed, db.streamCalls.Load(), db.streamMocks.Load(), right.Load(), wrong.Load())
			if right.Load() != int32(callers) || wrong.Load() != 0 {
				t.Errorf("[%s gap rec150 %dc] want %d/%d right, got right=%d wrong=%d",
					mode, callers, callers, callers, right.Load(), wrong.Load())
			}
			// Under -race we check answers, data races, and streamCalls == 0
			// rather than wall time; the normal build keeps the exact 1s bound.
			if db.streamCalls.Load() > 0 || (!httpTestRaceOn && elapsed > 1*time.Second) {
				t.Errorf("[%s gap rec150 %dc] 5 noise-marked mocks stalled or walked off-heap: wall=%v streamCalls=%d streamMocks=%d",
					mode, callers, elapsed, db.streamCalls.Load(), db.streamMocks.Load())
			}
		})
	}
}
