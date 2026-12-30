package replayer_test

import (
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestMySQL_1608_WeekdayRefusedRead_10000Rows_200Callers verifies that a
// refused READ carrying a recorded ID + today's date + non-matching weekday
// against 10,000 off-heap recordings settles via ShapeBucketIndex in one shared
// index build without walking all 10,000 rows per caller (both gap and open).
func TestMySQL_1608_WeekdayRefusedRead_10000Rows_200Callers(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC) // Monday

	// Build the 10,000-row DiskMocks once and share across gap & open subtests.
	const total = 10000
	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(64 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	allNames := make([]string, 0, total)
	for i := 0; i < total; i++ {
		name := fmt.Sprintf("wk-read-%05d", i)
		// Recorded on Friday (day_of_week=5) with the SAME recorded ID 1500001
		// (exact wkB- / same6000 GiantBucket shape).
		q := "SELECT value FROM own WHERE id=1500001 AND day_of_week=5 AND made<'2026-12-27'"
		m := mkCountedSelectQueryMock(name, q, "own-1500001", recBase.Add(time.Duration(i)*time.Microsecond), int64(i+1))
		m.Spec.Metadata["type"] = "mocks"
		m.Spec.Metadata["database"] = "shop"
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add %d: %v", i, err)
		}
		allNames = append(allNames, name)
	}
	if err := disk.Flush(); err != nil {
		t.Fatalf("disk.Flush: %v", err)
	}
	disk.Finalize()

	for _, state := range []string{"gap", "open"} {
		t.Run(state, func(t *testing.T) {
			pw, err := proxy.NewExactPoolWindow(disk, 64<<10, allNames, false, recBase, zap.NewNop())
			if err != nil {
				t.Fatalf("NewExactPoolWindow: %v", err)
			}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "T1", Start: recBase.Add(-10 * time.Second), End: recBase.Add(-5 * time.Second)},
				{TestCase: "T2", Start: recBase.Add(2 * time.Minute), End: recBase.Add(3 * time.Minute)},
			})
			mm.SetExactPoolWindow(pw)

			var diskLoads atomic.Int64
			countedKeys := func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
				return disk.RangeKeys(kind, keys, func(name string, load func() (*models.Mock, error)) bool {
					return visit(name, func() (*models.Mock, error) {
						diskLoads.Add(1)
						return load()
					})
				})
			}
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				return disk.RangeAll(func(name string, load func() (*models.Mock, error)) bool {
					return visit(name, func() (*models.Mock, error) {
						diskLoads.Add(1)
						return load()
					})
				})
			})
			mm.SetRecordedOfKind(disk.RangeKind)
			mm.SetRecordingSource(countedKeys)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, recBase.Add(time.Hour))
			ks := dynamicval.NewKnownSet()
			ks.Freeze()
			mm.SetInboundOrigin(ks, false)
			mm.ServeExactTest("T1", nil)
			mm.ReleaseExactTest("T1", recBase.Add(-5*time.Second))
			if state == "gap" {
				mm.ServeExactPool("gap1", allNames)
			} else {
				mm.ServeExactWorker(allNames)
				mm.ServeExactTest("T2", nil)
			}

			// Live call: recorded id 1500001 + today (2026-12-28, Monday) + wrong weekday (day_of_week=6).
			const workers = 200
			liveSQL := "SELECT value FROM own WHERE id=1500001 AND day_of_week=6 AND made<'2026-12-28'"
			qBefore := replayer.MySQLShapeBucketQueryCallsForTest()

			var answered atomic.Int64
			var ready, done sync.WaitGroup
			goCh := make(chan struct{})
			ready.Add(workers)
			done.Add(workers)
			for i := 0; i < workers; i++ {
				go func() {
					defer done.Done()
					ready.Done()
					<-goCh
					req, dc := mkPauseQueryLive(liveSQL)
					dc.Database = "shop"
					resp, ok, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					if ok && resp != nil {
						answered.Add(1)
					}
				}()
			}
			ready.Wait()
			start := time.Now()
			close(goCh)
			done.Wait()
			elapsed := time.Since(start)
			loads := diskLoads.Load()
			qDelta := replayer.MySQLShapeBucketQueryCallsForTest() - qBefore
			t.Logf("1608 weekday refused read (%s): answered=%d/200 queryCalls=%d diskLoads=%d (total=%d) elapsed=%v",
				state, answered.Load(), qDelta, loads, total, elapsed)

			if answered.Load() != 0 {
				t.Fatalf("%s: want 0/200 answered for wrong weekday, got %d", state, answered.Load())
			}
			if qDelta < workers {
				t.Fatalf("%s: expected ShapeBucketIndex Query calls >= %d, got %d", state, workers, qDelta)
			}
			// One shared ShapeBucketIndex build (<= 2*total loads for 2-pass build)
			// plus at most O(1) hydrations per caller, never O(workers * total).
			if loads > 2*total+workers*2 {
				t.Fatalf("%s: walked too many rows: diskLoads=%d (max allowed %d for total=%d, workers=%d)",
					state, loads, 2*total+workers*2, total, workers)
			}
		})
	}
}

func kitStartUUID(id int) string {
	h := []byte(fmt.Sprintf("%x", md5.Sum([]byte(fmt.Sprintf("%d", id)))))
	h[12], h[16] = '4', 'a'
	return fmt.Sprintf("%s-%s-%s-%s-%s", h[:8], h[8:12], h[12:16], h[16:20], h[20:])
}

// TestMySQL_Redcells_KitStart_AppStartBootUUIDRead_Answered verifies that
// kit-start's app-start boot-minted UUID read (100 Pause-0 UUID recordings,
// NODATE=1) is answered in both M0 and M1 before Test 1.
func TestMySQL_Redcells_KitStart_AppStartBootUUIDRead_Answered(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)

	for _, mode := range []string{"M0", "M1"} {
		t.Run(mode, func(t *testing.T) {
			const n = 100
			all := make([]*models.Mock, 0, n)
			names := make([]string, 0, n)
			for i := 0; i < n; i++ {
				id := 1900001 + i
				name := fmt.Sprintf("p0-uuid-%03d", i)
				q := fmt.Sprintf("SELECT value FROM own WHERE id='%s'", kitStartUUID(id))
				m := mkCountedSelectQueryMock(name, q, fmt.Sprintf("own-%d", id), recBase.Add(time.Duration(i)*time.Millisecond), int64(i+1))
				m.Spec.Metadata["database"] = "shop"
				m.TestModeInfo.Lifetime = models.LifetimeSession
				all = append(all, m)
				names = append(names, name)
			}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "T1", Start: recBase.Add(10 * time.Second), End: recBase.Add(20 * time.Second)},
			})
			mm.SetMocksWithWindow(nil, all, models.BaseTime, recBase.Add(time.Hour))
			if mode == "M1" {
				mm.ServeExactPool("startup", names)
			}

			bootSQL := fmt.Sprintf("SELECT value FROM own WHERE id='%s'", kitStartUUID(8900001))
			knownSQL := fmt.Sprintf("SELECT value FROM own WHERE id='%s'", kitStartUUID(1900001))

			for _, tc := range []struct {
				label string
				sql   string
			}{
				{"boot", bootSQL},
				{"known", knownSQL},
				{"again", bootSQL},
			} {
				req, dc := mkPauseQueryLive(tc.sql)
				dc.Database = "shop"
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil || !ok || resp == nil {
					t.Fatalf("%s %s: expected ANSWERED at app start, got ok=%v err=%v miss=%s", mode, tc.label, ok, err, miss)
				}
			}
		})
	}
}

// TestMySQL_Redcells_Shedlock600_GapAndOpen_ShapeBucketFast reproduces the
// redcells 03-order rc_hb cell (603 UPDATE shedlock mocks across 9 pauses) in
// both gap and open states and asserts ShapeBucketIndex handles all calls
// without walking all 603 recordings per caller.
func TestMySQL_Redcells_Shedlock600_GapAndOpen_ShapeBucketFast(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 17, 1, 59, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 1, 59, 0, time.UTC)

	for _, state := range []string{"gap", "open"} {
		t.Run(state, func(t *testing.T) {
			const pauses = 9
			const perPause = 67
			const total = pauses * perPause
			all := make([]*models.Mock, 0, total)
			names := make([]string, 0, total)
			pause1Names := make([]string, 0, perPause)
			windows := make([]models.TestWindow, 0, pauses+1)
			for w := 0; w <= pauses; w++ {
				ws := recBase.Add(time.Duration(w) * 10 * time.Second)
				windows = append(windows, models.TestWindow{
					TestCase: fmt.Sprintf("T%d", w+1),
					Start:    ws,
					End:      ws.Add(2 * time.Second),
				})
			}
			for p := 0; p < pauses; p++ {
				pStart := recBase.Add(time.Duration(p)*10*time.Second + 3*time.Second)
				for j := 0; j < perPause; j++ {
					i := p*perPause + j
					name := fmt.Sprintf("hb-%04d", i)
					h := fmt.Sprintf("%x", md5.Sum([]byte(fmt.Sprintf("%d", 1600001+i))))
					// Real K8s Deployment pod suffix (mixed letters+digits in both
					// ReplicaSet hash and pod hash) so b32c614da4 K8s pod stripping
					// normalizes all 603 pods uniformly instead of randomly splitting
					// MD5 all-digit segments into singletons ([vmone] YES 11:21).
					pod := fmt.Sprintf("worker-6d9f%s-a%03db", h[:4], i)
					q := fmt.Sprintf("UPDATE shedlock SET lock_until = '2026-12-27 17:02:59.000', locked_at = '2026-12-27 17:01:59.000', locked_by = '%s' WHERE name = 'job1'", pod)
					m := mkPauseQueryMock(name, q, 0, 1, 0x0002, pStart.Add(time.Duration(j)*time.Millisecond), nil)
					m.Spec.Metadata["database"] = "shop"
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					m.TestModeInfo.SortOrder = int64(i + 1)
					all = append(all, m)
					names = append(names, name)
					if p == 0 {
						pause1Names = append(pause1Names, name)
					}
				}
			}

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mm.SeedRecordedWindows(windows)
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, m := range all {
					mc := m
					if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
						return nil
					}
				}
				return nil
			})
			mm.SetMocksWithWindow(nil, all, models.BaseTime, recBase.Add(time.Hour))
			ks := dynamicval.NewKnownSet()
			ks.Freeze()
			mm.SetInboundOrigin(ks, false)
			mm.ServeExactTest("T1", nil)
			mm.ReleaseExactTest("T1", windows[0].End)
			if state == "gap" {
				mm.ServeExactPool("gap1", pause1Names)
			} else {
				mm.ServeExactWorker(names)
				mm.ServeExactTest("T2", nil)
			}

			runBurst := func(label string, workers int, sqlFn func(i int) string, wantAns int64) {
				qBefore := replayer.MySQLShapeBucketQueryCallsForTest()
				var ans atomic.Int64
				var wg sync.WaitGroup
				wg.Add(workers)
				start := time.Now()
				for i := 0; i < workers; i++ {
					id := i
					go func() {
						defer wg.Done()
						req, dc := mkPauseQueryLive(sqlFn(id))
						dc.Database = "shop"
						resp, ok, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
						if ok && resp != nil {
							ans.Add(1)
						}
					}()
				}
				wg.Wait()
				elapsed := time.Since(start)
				qDelta := replayer.MySQLShapeBucketQueryCallsForTest() - qBefore
				t.Logf("rc_hb %s/%s: answered=%d/%d queryCalls=%d elapsed=%v", state, label, ans.Load(), workers, qDelta, elapsed)
				if ans.Load() != wantAns {
					t.Errorf("%s/%s: answered=%d want %d", state, label, ans.Load(), wantAns)
				}
				if qDelta < int64(workers) {
					t.Errorf("%s/%s: expected ShapeBucketIndex queryCalls >= %d, got %d", state, label, workers, qDelta)
				}
			}

			runBurst("changedw", 20, func(i int) string {
				return fmt.Sprintf("UPDATE shedlock SET lock_until = '2026-12-28 17:02:59.000', locked_at = '2026-12-28 17:01:59.000', locked_by = 'worker-7c4e8a9b-m%03dq' WHERE name = 'job1'", i)
			}, 20)
			runBurst("changedfrozen", 200, func(i int) string {
				return fmt.Sprintf("UPDATE shedlock SET lock_until = '2026-12-27 17:03:29.500', locked_at = '2026-12-27 17:02:29.500', locked_by = 'worker-8e3b9c2f-n%03dr' WHERE name = 'job1'", i)
			}, 200)
			runBurst("changedother", 200, func(i int) string {
				return fmt.Sprintf("UPDATE shedlock SET lock_until = '2026-12-28 17:02:59.000', locked_at = '2026-12-28 17:01:59.000', locked_by = 'worker-9a1d5e7c-p%03ds' WHERE name = 'job2'", i)
			}, 0)
		})
	}
}

// TestMySQL_1627_INListRead_ByteEqualAndRecordedUUIDToday verifies that IN-list
// reads carrying recorded UUIDs serve each caller's own row between tests for
// both byte-equal recorded date (case b) and moved today date (case d, 200c).
func TestMySQL_1627_INListRead_ByteEqualAndRecordedUUIDToday(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)

	checkCase := func(t *testing.T, dateStr string, expectShapeIdx bool) {
		t.Helper()
		const total = 300
		all := make([]*models.Mock, 0, total)
		names := make([]string, 0, total)
		for i := 0; i < total; i++ {
			name := fmt.Sprintf("inlist-%03d", i)
			u1 := kitStartUUID(2000001 + i*2)
			u2 := kitStartUUID(2000002 + i*2)
			q := fmt.Sprintf("SELECT value FROM own WHERE id IN ('%s', '%s') AND made<'2026-12-27'", u1, u2)
			m := mkCountedSelectQueryMock(name, q, fmt.Sprintf("own-in-%03d", i), recBase.Add(time.Duration(i)*time.Millisecond), int64(i+1))
			m.Spec.Metadata["database"] = "shop"
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			all = append(all, m)
			names = append(names, name)
		}

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "T1", Start: recBase.Add(-10 * time.Second), End: recBase.Add(-5 * time.Second)},
		})
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, all, models.BaseTime, recBase.Add(time.Hour))
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		mm.ServeExactTest("T1", nil)
		mm.ReleaseExactTest("T1", recBase.Add(-5*time.Second))
		mm.ServeExactPool("gap1", names)

		const workers = 200
		qBefore := replayer.MySQLShapeBucketQueryCallsForTest()
		var wg sync.WaitGroup
		errs := make(chan string, workers)
		wg.Add(workers)
		for i := 0; i < workers; i++ {
			idx := i
			go func() {
				defer wg.Done()
				u1 := kitStartUUID(2000001 + idx*2)
				u2 := kitStartUUID(2000002 + idx*2)
				q := fmt.Sprintf("SELECT value FROM own WHERE id IN ('%s', '%s') AND made<'%s'", u1, u2, dateStr)
				req, dc := mkPauseQueryLive(q)
				dc.Database = "shop"
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil || !ok || resp == nil {
					errs <- fmt.Sprintf("caller %d: ok=%v err=%v miss=%s", idx, ok, err, miss)
					return
				}
				want := fmt.Sprintf("own-in-%03d", idx)
				if got := fmt.Sprintf("%v", resp); !containsBytes(got, want) {
					errs <- fmt.Sprintf("caller %d: got %s want %s", idx, got, want)
				}
			}()
		}
		wg.Wait()
		close(errs)
		for e := range errs {
			t.Fatal(e)
		}
		if expectShapeIdx {
			if qDelta := replayer.MySQLShapeBucketQueryCallsForTest() - qBefore; qDelta < workers {
				t.Fatalf("expected ShapeBucketIndex queryCalls >= %d, got %d", workers, qDelta)
			}
		}
	}

	t.Run("b_byte_equal_between_tests_200c", func(t *testing.T) {
		checkCase(t, "2026-12-27", false)
	})
	t.Run("d_recorded_uuid_today_between_tests_200c", func(t *testing.T) {
		checkCase(t, "2026-12-28", true)
	})
}

func containsBytes(haystack, needle string) bool {
	if len(needle) == 0 {
		return true
	}
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}

// TestMySQL_ClassJ_StreamLoadErrorAndCancelNeverPublishPartialIndex verifies
// that a transient load error or cancelled context while streaming recordings
// for ShapeBucketIndex aborts the build without publishing a partial index
// (no false NeverRecorded refusal on subsequent calls).
func TestMySQL_ClassJ_StreamLoadErrorAndCancelNeverPublishPartialIndex(t *testing.T) {
	recBase := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)

	const total = 300
	makeMocks := func() ([]*models.Mock, []string) {
		all := make([]*models.Mock, 0, total)
		names := make([]string, 0, total)
		for i := 0; i < total; i++ {
			name := fmt.Sprintf("clsj-%03d", i)
			q := fmt.Sprintf("SELECT value FROM own WHERE id='%s' AND made<'2026-12-27'", kitStartUUID(3000001+i))
			m := mkCountedSelectQueryMock(name, q, fmt.Sprintf("own-clsj-%03d", i), recBase.Add(time.Duration(i)*time.Millisecond), int64(i+1))
			m.Spec.Metadata["database"] = "shop"
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			all = append(all, m)
			names = append(names, name)
		}
		return all, names
	}

	t.Run("load_error_aborts_build_no_false_never_recorded", func(t *testing.T) {
		all, names := makeMocks()
		var failBuild atomic.Bool
		failBuild.Store(true)

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "T1", Start: recBase.Add(-10 * time.Second), End: recBase.Add(-5 * time.Second)},
		})
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for idx, m := range all {
				mc := m
				i := idx
				if !visit(mc.Name, func() (*models.Mock, error) {
					if i == 150 && failBuild.Load() {
						return nil, errors.New("injected transient disk load error")
					}
					return mc, nil
				}) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, all, models.BaseTime, recBase.Add(time.Hour))
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		mm.ServeExactTest("T1", nil)
		mm.ReleaseExactTest("T1", recBase.Add(-5*time.Second))
		mm.ServeExactPool("gap1", names)

		// Row 200 sits after the failed mock 150. While failBuild is true on
		// call 1, every build attempt aborts cleanly (0 Query calls, SlowPath
		// answers row 200 without publishing a partial index). Once failBuild
		// clears before call 2, the index builds completely and answers row 200.
		liveSQL := fmt.Sprintf("SELECT value FROM own WHERE id='%s' AND made<'2026-12-28'", kitStartUUID(3000001+200))
		for call := 1; call <= 2; call++ {
			if call == 2 {
				failBuild.Store(false)
			}
			qBefore := replayer.MySQLShapeBucketQueryCallsForTest()
			req, dc := mkPauseQueryLive(liveSQL)
			dc.Database = "shop"
			resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), req, mm, dc)
			if err != nil || !ok || resp == nil {
				t.Fatalf("call %d: row 200 must be answered (no partial index NeverRecorded), got ok=%v err=%v miss=%s", call, ok, err, miss)
			}
			if got := fmt.Sprintf("%v", resp); !containsBytes(got, "own-clsj-200") {
				t.Fatalf("call %d: got %s want own-clsj-200", call, got)
			}
			qDelta := replayer.MySQLShapeBucketQueryCallsForTest() - qBefore
			if call == 1 && qDelta != 0 {
				t.Fatalf("call 1: expected aborted build (0 Query calls), got %d", qDelta)
			}
			if call == 2 && qDelta == 0 {
				t.Fatalf("call 2: expected rebuilt complete index (Query calls > 0), got 0")
			}
		}
	})

	t.Run("cancelled_ctx_aborts_build_no_partial_index", func(t *testing.T) {
		all, names := makeMocks()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "T1", Start: recBase.Add(-10 * time.Second), End: recBase.Add(-5 * time.Second)},
		})
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range all {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, all, models.BaseTime, recBase.Add(time.Hour))
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		mm.ServeExactTest("T1", nil)
		mm.ReleaseExactTest("T1", recBase.Add(-5*time.Second))
		mm.ServeExactPool("gap1", names)

		liveSQL := fmt.Sprintf("SELECT value FROM own WHERE id='%s' AND made<'2026-12-28'", kitStartUUID(3000001+200))
		cctx, cancel := context.WithCancel(context.Background())
		cancel()
		req1, dc1 := mkPauseQueryLive(liveSQL)
		dc1.Database = "shop"
		_, _, _, _ = replayer.MatchForTest(cctx, zap.NewNop(), req1, mm, dc1)

		qBefore := replayer.MySQLShapeBucketQueryCallsForTest()
		req2, dc2 := mkPauseQueryLive(liveSQL)
		dc2.Database = "shop"
		resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), req2, mm, dc2)
		if err != nil || !ok || resp == nil {
			t.Fatalf("post-cancel call: row 200 must be answered, got ok=%v err=%v miss=%s", ok, err, miss)
		}
		if got := fmt.Sprintf("%v", resp); !containsBytes(got, "own-clsj-200") {
			t.Fatalf("post-cancel call: got %s want own-clsj-200", got)
		}
		if qDelta := replayer.MySQLShapeBucketQueryCallsForTest() - qBefore; qDelta == 0 {
			t.Fatalf("post-cancel call: expected complete index build (Query calls > 0), got 0")
		}
	})
}
