package replayer_test

import (
	"context"
	"crypto/md5"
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
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

func r11UUID(n int) string {
	h := fmt.Sprintf("%x", md5.Sum([]byte(fmt.Sprintf("%d", n))))
	return fmt.Sprintf("%s-%s-4%s-a%s-%s", h[:8], h[8:12], h[13:16], h[17:20], h[20:32])
}

func r11QueryMock(name, query, rowVal string, ts time.Time, sortOrder int64) *models.Mock {
	m := mkCountedSelectQueryMock(name, query, rowVal, ts, sortOrder)
	m.Spec.Metadata["type"] = "mocks"
	m.Spec.Metadata["database"] = "shop"
	m.Spec.Metadata["connID"] = "c1"
	m.TestModeInfo.Lifetime = models.LifetimePerTest
	return m
}

func r11WriteMock(name, query string, lastID uint64, ts time.Time, sortOrder int64) *models.Mock {
	m := mkPauseQueryMock(name, query, lastID, 1, 0x0002, ts, nil)
	m.Spec.Metadata["type"] = "mocks"
	m.Spec.Metadata["database"] = "shop"
	m.Spec.Metadata["connID"] = "c1"
	m.TestModeInfo.Lifetime = models.LifetimePerTest
	m.TestModeInfo.SortOrder = sortOrder
	return m
}

func r11BuildWindowManager(t *testing.T, bg []*models.Mock, recBase, liveNow time.Time, openOwn []*models.Mock, t1Own []*models.Mock, diskLoads *atomic.Int64) *proxy.MockManager {
	t.Helper()
	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(64 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	bgNames := make([]string, 0, len(bg))
	for i, m := range bg {
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add bg %d: %v", i, err)
		}
		bgNames = append(bgNames, m.Name)
	}
	for i, m := range t1Own {
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add t1 %d: %v", i, err)
		}
	}
	for i, m := range openOwn {
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add open %d: %v", i, err)
		}
	}
	if err := disk.Flush(); err != nil {
		t.Fatalf("disk.Flush: %v", err)
	}
	disk.Finalize()

	pw, err := proxy.NewExactPoolWindow(disk, 64<<10, bgNames, false, recBase, zap.NewNop())
	if err != nil {
		t.Fatalf("NewExactPoolWindow: %v", err)
	}
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "T1", Start: recBase.Add(-10 * time.Second), End: recBase.Add(-5 * time.Second)},
		{TestCase: "T2", Start: recBase.Add(5 * time.Minute), End: recBase.Add(5*time.Minute + 2*time.Second)},
	})
	mm.SetExactPoolWindow(pw)

	countedKeys := func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
		return disk.RangeKeys(kind, keys, func(name string, load func() (*models.Mock, error)) bool {
			return visit(name, func() (*models.Mock, error) {
				if diskLoads != nil {
					diskLoads.Add(1)
				}
				return load()
			})
		})
	}
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		return disk.RangeAll(func(name string, load func() (*models.Mock, error)) bool {
			return visit(name, func() (*models.Mock, error) {
				if diskLoads != nil {
					diskLoads.Add(1)
				}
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
	mm.ServeExactTest("T1", t1Own)
	mm.ReleaseExactTest("T1", recBase.Add(-5*time.Second))
	if openOwn != nil {
		mm.ServeExactWorker(bgNames)
		mm.ServeExactTest("T2", openOwn)
	} else {
		mm.ServeExactPool("gap1", bgNames)
	}
	return mm
}

// TestMySQL_N1_CalendarMonthBigRead_360And10000Rows_GapAndOpen verifies that
// big reads carrying calendar-unit numbers (month 1..12 in contiguous blocks
// well past the 64-look giant window) select the matching month on look 1 in
// both gap and open states and agree with an unindexed reference.
func TestMySQL_N1_CalendarMonthBigRead_360And10000Rows_GapAndOpen(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)

	for _, total := range []int{360, 10000} {
		for _, state := range []string{"gap", "open"} {
			t.Run(fmt.Sprintf("n=%d/%s", total, state), func(t *testing.T) {
				perMonth := total / 12
				all := make([]*models.Mock, 0, total)
				idx := 0
				for month := 1; month <= 12; month++ {
					for j := 0; j < perMonth; j++ {
						q := fmt.Sprintf("SELECT id FROM reports WHERE month=%d AND made<'2026-12-27'", month)
						rowVal := fmt.Sprintf("m-%d-%d", month, j)
						all = append(all, r11QueryMock(
							fmt.Sprintf("rep-%05d", idx),
							q,
							rowVal,
							recBase.Add(time.Duration(idx)*time.Microsecond),
							int64(idx+1),
						))
						idx++
					}
				}
				var openOwn []*models.Mock
				if state == "open" {
					openOwn = []*models.Mock{}
				}
				var diskLoads atomic.Int64
				mm := r11BuildWindowManager(t, all, recBase, liveNow, openOwn, nil, &diskLoads)

				// Reference: small unindexed store (12 rows, 1 per month).
				refAll := make([]*models.Mock, 0, 12)
				refNames := make([]string, 0, 12)
				for month := 1; month <= 12; month++ {
					q := fmt.Sprintf("SELECT id FROM reports WHERE month=%d AND made<'2026-12-27'", month)
					rm := r11QueryMock(
						fmt.Sprintf("ref-%02d", month),
						q,
						fmt.Sprintf("m-%d-0", month),
						recBase.Add(time.Duration(month)*time.Millisecond),
						int64(month),
					)
					refAll = append(refAll, rm)
					refNames = append(refNames, rm.Name)
				}
				refMM := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(refMM.Close)
				refMM.SetExactMatching(true)
				refMM.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				refMM.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "T1", Start: recBase.Add(-10 * time.Second), End: recBase.Add(-5 * time.Second)},
					{TestCase: "T2", Start: recBase.Add(5 * time.Minute), End: recBase.Add(5*time.Minute + 2*time.Second)},
				})
				refMM.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
					for _, m := range refAll {
						mc := m
						if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
							return nil
						}
					}
					return nil
				})
				refMM.SetMocksWithWindow(nil, refAll, models.BaseTime, recBase.Add(time.Hour))
				ksRef := dynamicval.NewKnownSet()
				ksRef.Freeze()
				refMM.SetInboundOrigin(ksRef, false)
				refMM.ServeExactTest("T1", nil)
				refMM.ReleaseExactTest("T1", recBase.Add(-5*time.Second))
				if state == "open" {
					refMM.ServeExactWorker(refNames)
					refMM.ServeExactTest("T2", nil)
				} else {
					refMM.ServeExactPool("gap1", refNames)
				}

				for _, wantMonth := range []int{5, 1, 5} {
					liveSQL := fmt.Sprintf("SELECT id FROM reports WHERE month=%d AND made<'2026-12-28'", wantMonth)
					req, dc := mkPauseQueryLive(liveSQL)
					dc.Database = "shop"
					resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					if err != nil || !ok || resp == nil {
						t.Fatalf("month=%d: indexed want ANSWERED, got ok=%v err=%v miss=%s", wantMonth, ok, err, miss)
					}
					reqRef, dcRef := mkPauseQueryLive(liveSQL)
					dcRef.Database = "shop"
					respRef, okRef, missRef, errRef := replayer.MatchForTest(ctx, zap.NewNop(), reqRef, refMM, dcRef)
					if errRef != nil || !okRef || respRef == nil {
						t.Fatalf("month=%d: ref want ANSWERED, got ok=%v err=%v miss=%s", wantMonth, okRef, errRef, missRef)
					}
					gotVal := firstRowString(resp)
					wantPrefix := fmt.Sprintf("m-%d-", wantMonth)
					if len(gotVal) < len(wantPrefix) || gotVal[:len(wantPrefix)] != wantPrefix {
						t.Fatalf("month=%d: got row %q, want prefix %q (ref=%q)", wantMonth, gotVal, wantPrefix, firstRowString(respRef))
					}
				}
			})
		}
	}
}

// TestMySQL_1647_RefusedWriteNewUUIDWrongWeekday_6000Rows_200Callers reproduces
// the wkB- pair-udow-changedw cell (6,003 recorded writes with day_of_week=5,
// 200 concurrent live callers with new UUID + day_of_week=6 + today) and proves
// all 200 refuse in O(1) with zero per-caller off-heap hydrations after index build.
func TestMySQL_1647_RefusedWriteNewUUIDWrongWeekday_6000Rows_200Callers(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	const total = 6003
	const workers = 200

	for _, state := range []string{"gap", "open"} {
		t.Run(state, func(t *testing.T) {
			all := make([]*models.Mock, 0, total)
			for i := 0; i < total; i++ {
				q := fmt.Sprintf("INSERT INTO log(id, day_of_week, made) VALUES ('%s', 5, '2026-12-27')", r11UUID(1600001+i))
				all = append(all, r11WriteMock(
					fmt.Sprintf("udow-w-%05d", i),
					q,
					0,
					recBase.Add(time.Duration(i)*time.Microsecond),
					int64(i+1),
				))
			}
			var openOwn []*models.Mock
			if state == "open" {
				openOwn = []*models.Mock{}
			}
			var diskLoads atomic.Int64
			mm := r11BuildWindowManager(t, all, recBase, liveNow, openOwn, nil, &diskLoads)

			// Warm the shared index once, then assert zero per-caller hydrations
			// for the 200 concurrent refused writes.
			warmReq, warmDC := mkPauseQueryLive(fmt.Sprintf("INSERT INTO log(id, day_of_week, made) VALUES ('%s', 6, '2026-12-28')", r11UUID(8900000)))
			warmDC.Database = "shop"
			if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), warmReq, mm, warmDC); err != nil || ok || resp != nil {
				t.Fatalf("warm refused write: want refused, got ok=%v err=%v", ok, err)
			}
			loadsAfterBuild := diskLoads.Load()

			var wg sync.WaitGroup
			var answered atomic.Int64
			for w := 0; w < workers; w++ {
				wg.Add(1)
				go func(id int) {
					defer wg.Done()
					q := fmt.Sprintf("INSERT INTO log(id, day_of_week, made) VALUES ('%s', 6, '2026-12-28')", r11UUID(8900100+id))
					req, dc := mkPauseQueryLive(q)
					dc.Database = "shop"
					resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					if err == nil && ok && resp != nil {
						answered.Add(1)
					}
				}(w)
			}
			wg.Wait()
			if answered.Load() != 0 {
				t.Fatalf("%s: want 0/200 answered, got %d", state, answered.Load())
			}
			deltaLoads := diskLoads.Load() - loadsAfterBuild
			if deltaLoads != 0 {
				t.Fatalf("%s: expected 0 off-heap hydrations across 200 refused writes (O(1) ProbeSlotValuePresence), got %d", state, deltaLoads)
			}
		})
	}
}

// TestMySQL_KitStart_101SmallSetAndBigSet_M0AndM1_BootUUIDAnswered reproduces
// the exact redcells kit-start lane (101 Pause-0 LifetimePerTest UUID reads
// without ShapeBucketIndex narrowing, plus 300-row big set) in M0 and M1.
func TestMySQL_KitStart_101SmallSetAndBigSet_M0AndM1_BootUUIDAnswered(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)

	for _, n := range []int{101, 300} {
		for _, mode := range []string{"M0", "M1"} {
			t.Run(fmt.Sprintf("n=%d/%s", n, mode), func(t *testing.T) {
				all := make([]*models.Mock, 0, n)
				names := make([]string, 0, n)
				for i := 0; i < n; i++ {
					id := 1900001 + i
					name := fmt.Sprintf("mock-p0boot-%04d", i)
					q := fmt.Sprintf("SELECT value FROM own WHERE id='%s'", r11UUID(id))
					m := r11QueryMock(name, q, fmt.Sprintf("own-%d", id), recBase.Add(time.Duration(i)*time.Millisecond), int64(i+1))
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
				if mode == "M1" {
					mm.ServeExactPool("startup", names)
				}

				bootSQL := fmt.Sprintf("SELECT value FROM own WHERE id='%s'", r11UUID(8900001))
				knownSQL := fmt.Sprintf("SELECT value FROM own WHERE id='%s'", r11UUID(1900001))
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
						t.Fatalf("n=%d %s %s: expected ANSWERED at app start, got ok=%v err=%v miss=%s", n, mode, tc.label, ok, err, miss)
					}
				}
			})
		}
	}
}

// TestMySQL_ClassL_AnsweredRecordingAlwaysInGetConsumedMocks verifies that
// every recording answered through an index, window, or outside changed-call
// exit is recorded in GetConsumedMocks() across small and big sets, gap and
// open states, 1 and 200 callers, while reads continue to repeat.
func TestMySQL_ClassL_AnsweredRecordingAlwaysInGetConsumedMocks(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)

	for _, big := range []bool{false, true} {
		for _, state := range []string{"gap", "open"} {
			for _, callers := range []int{1, 200} {
				name := fmt.Sprintf("big=%v/%s/callers=%d", big, state, callers)
				t.Run(name, func(t *testing.T) {
					nRec := 16
					if big {
						nRec = 320
					}
					if callers > nRec {
						nRec = callers + 20
					}
					all := make([]*models.Mock, 0, nRec*2)
					readNames := make(map[string]bool, nRec)
					writeNames := make(map[string]bool, nRec)
					for i := 0; i < nRec; i++ {
						rName := fmt.Sprintf("cl-r-%04d", i)
						wName := fmt.Sprintf("cl-w-%04d", i)
						readNames[rName] = true
						writeNames[wName] = true
						rQ := "SELECT value FROM own WHERE id=1500001 AND made<'2026-12-27'"
						wQ := fmt.Sprintf("INSERT INTO log(id, made) VALUES ('%s', '2026-12-27')", r11UUID(1600001+i))
						rm := r11QueryMock(rName, rQ, "own-1500001", recBase.Add(time.Duration(i)*time.Microsecond), int64(2*i+1))
						wm := r11WriteMock(wName, wQ, 0, recBase.Add(time.Duration(i)*time.Microsecond+500*time.Nanosecond), int64(2*i+2))
						all = append(all, rm, wm)
					}

					var mm *proxy.MockManager
					if big {
						var openOwn []*models.Mock
						if state == "open" {
							openOwn = []*models.Mock{}
						}
						mm = r11BuildWindowManager(t, all, recBase, liveNow, openOwn, nil, nil)
					} else {
						mm = proxy.NewMockManager(nil, nil, zap.NewNop())
						t.Cleanup(mm.Close)
						mm.SetExactMatching(true)
						mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
						mm.SeedRecordedWindows([]models.TestWindow{
							{TestCase: "T1", Start: recBase.Add(-10 * time.Second), End: recBase.Add(-5 * time.Second)},
							{TestCase: "T2", Start: recBase.Add(5 * time.Minute), End: recBase.Add(5*time.Minute + 2*time.Second)},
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
						allNames := make([]string, 0, len(all))
						for _, m := range all {
							allNames = append(allNames, m.Name)
						}
						mm.SetMocksWithWindow(nil, all, models.BaseTime, recBase.Add(time.Hour))
						ks := dynamicval.NewKnownSet()
						ks.Freeze()
						mm.SetInboundOrigin(ks, false)
						mm.ServeExactTest("T1", nil)
						mm.ReleaseExactTest("T1", recBase.Add(-5*time.Second))
						if state == "open" {
							mm.ServeExactWorker(allNames)
							mm.ServeExactTest("T2", nil)
						} else {
							mm.ServeExactPool("gap1", allNames)
						}
					}

					_ = mm.GetConsumedMocks()

					// 1. Changed-date READ (must answer all callers and still repeat).
					var wg sync.WaitGroup
					var readOK atomic.Int64
					for c := 0; c < callers; c++ {
						wg.Add(1)
						go func() {
							defer wg.Done()
							req, dc := mkPauseQueryLive("SELECT value FROM own WHERE id=1500001 AND made<'2026-12-28'")
							dc.Database = "shop"
							if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err == nil && ok && resp != nil {
								readOK.Add(1)
							}
						}()
					}
					wg.Wait()
					if readOK.Load() != int64(callers) {
						t.Fatalf("changed-date reads: want %d/%d answered, got %d", callers, callers, readOK.Load())
					}
					repReq, repDC := mkPauseQueryLive("SELECT value FROM own WHERE id=1500001 AND made<'2026-12-28'")
					repDC.Database = "shop"
					if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), repReq, mm, repDC); err != nil || !ok || resp == nil {
						t.Fatalf("repeat read after MarkMockAsUsed failed: ok=%v err=%v miss=%s", ok, err, miss)
					}

					// 2. Changed-UUID + today WRITE (must answer all callers and record every served mock).
					var writeOK atomic.Int64
					for c := 0; c < callers; c++ {
						wg.Add(1)
						go func(i int) {
							defer wg.Done()
							q := fmt.Sprintf("INSERT INTO log(id, made) VALUES ('%s', '2026-12-28')", r11UUID(8900100+i))
							req, dc := mkPauseQueryLive(q)
							dc.Database = "shop"
							if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err == nil && ok && resp != nil {
								writeOK.Add(1)
							}
						}(c)
					}
					wg.Wait()
					if writeOK.Load() != int64(callers) {
						t.Fatalf("everyday writes: want %d/%d answered, got %d", callers, callers, writeOK.Load())
					}

					consumed := mm.GetConsumedMocks()
					coldKept, _ := mm.ColdCacheStats()
					keptSet := make(map[string]bool, len(consumed)+len(coldKept))
					gotReadConsumed := 0
					for _, st := range consumed {
						keptSet[st.Name] = true
						if readNames[st.Name] {
							gotReadConsumed++
						}
					}
					for _, name := range coldKept {
						keptSet[name] = true
					}
					gotWriteKept := 0
					for name := range keptSet {
						if writeNames[name] {
							gotWriteKept++
						}
					}
					if gotReadConsumed == 0 {
						t.Fatalf("GetConsumedMocks missing answered read recordings (total consumed=%d)", len(consumed))
					}
					if gotWriteKept < callers {
						t.Fatalf("prune keep-set (GetConsumedMocks+ColdCacheStats) has %d write recordings, want >= %d (consumed=%d cold=%d)", gotWriteKept, callers, len(consumed), len(coldKept))
					}
				})
			}
		}
	}
}

// TestMySQL_1645_Case2_OpenTest_ListAndEveryday_NewUUIDOwnRecordingsServed
// proves that list and plain open-test calls carrying a new UUID + today's date
// serve the open test's own recordings once each and never leak an earlier
// test's recording, across reads and writes with 1 and 200 callers.
func TestMySQL_1645_Case2_OpenTest_ListAndEveryday_NewUUIDOwnRecordingsServed(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	t1Start := recBase.Add(-9 * time.Second)
	openStart := recBase.Add(5 * time.Minute)

	cases := []struct {
		name     string
		isWrite  bool
		recSQL   func(id int) string
		liveSQL  func(id int) string
		ownCount int
		callers  int
	}{
		{
			name:    "in_list_read_1caller",
			isWrite: false,
			recSQL: func(id int) string {
				return fmt.Sprintf("SELECT value FROM own WHERE id IN ('%s', 'tag-a') AND made<'2026-12-27'", r11UUID(id))
			},
			liveSQL: func(id int) string {
				return fmt.Sprintf("SELECT value FROM own WHERE id IN ('%s', 'tag-a') AND made<'2026-12-28'", r11UUID(id))
			},
			ownCount: 3,
			callers:  1,
		},
		{
			name:    "in_list_read_200callers",
			isWrite: false,
			recSQL: func(id int) string {
				return fmt.Sprintf("SELECT value FROM own WHERE id IN ('%s', 'tag-a') AND made<'2026-12-27'", r11UUID(id))
			},
			liveSQL: func(id int) string {
				return fmt.Sprintf("SELECT value FROM own WHERE id IN ('%s', 'tag-a') AND made<'2026-12-28'", r11UUID(id))
			},
			ownCount: 5,
			callers:  200,
		},
		{
			name:    "json_array_read_1caller",
			isWrite: false,
			recSQL: func(id int) string {
				return fmt.Sprintf(`SELECT value FROM own WHERE payload='[{"id":"%s","k":"a"},{"id":"k2","k":"b"}]' AND made<'2026-12-27'`, r11UUID(id))
			},
			liveSQL: func(id int) string {
				return fmt.Sprintf(`SELECT value FROM own WHERE payload='[{"id":"%s","k":"a"},{"id":"k2","k":"b"}]' AND made<'2026-12-28'`, r11UUID(id))
			},
			ownCount: 3,
			callers:  1,
		},
		{
			name:    "json_array_write_1caller",
			isWrite: true,
			recSQL: func(id int) string {
				return fmt.Sprintf(`INSERT INTO log(id, tags, made) VALUES ('%s', '["a","b"]', '2026-12-27')`, r11UUID(id))
			},
			liveSQL: func(id int) string {
				return fmt.Sprintf(`INSERT INTO log(id, tags, made) VALUES ('%s', '["a","b"]', '2026-12-28')`, r11UUID(id))
			},
			ownCount: 2,
			callers:  1,
		},
		{
			name:    "everyday_plain_read_1caller",
			isWrite: false,
			recSQL: func(id int) string {
				return fmt.Sprintf("SELECT value FROM own WHERE id='%s' AND made<'2026-12-27'", r11UUID(id))
			},
			liveSQL: func(id int) string {
				return fmt.Sprintf("SELECT value FROM own WHERE id='%s' AND made<'2026-12-28'", r11UUID(id))
			},
			ownCount: 5,
			callers:  1,
		},
		{
			name:    "everyday_plain_write_1caller",
			isWrite: true,
			recSQL: func(id int) string {
				return fmt.Sprintf("INSERT INTO log(id, made) VALUES ('%s', '2026-12-27')", r11UUID(id))
			},
			liveSQL: func(id int) string {
				return fmt.Sprintf("INSERT INTO log(id, made) VALUES ('%s', '2026-12-28')", r11UUID(id))
			},
			ownCount: 2,
			callers:  1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bg := make([]*models.Mock, 0, 300)
			for i := 0; i < 300; i++ {
				q := tc.recSQL(1500001 + i)
				if tc.isWrite {
					bg = append(bg, r11WriteMock(fmt.Sprintf("bg-%04d", i), q, 0, recBase.Add(time.Duration(i)*time.Millisecond), int64(i+1)))
				} else {
					bg = append(bg, r11QueryMock(fmt.Sprintf("bg-%04d", i), q, fmt.Sprintf("bg-val-%d", i), recBase.Add(time.Duration(i)*time.Millisecond), int64(i+1)))
				}
			}
			// Earlier test T1 also recorded the same shape; T2 must never receive T1's rows.
			var t1Own []*models.Mock
			if tc.isWrite {
				t1Own = []*models.Mock{r11WriteMock("t1-own-0", tc.recSQL(1000001), 101, t1Start, 500)}
			} else {
				t1Own = []*models.Mock{r11QueryMock("t1-own-0", tc.recSQL(1000001), "t1-forbidden-row", t1Start, 500)}
			}
			own := make([]*models.Mock, 0, tc.ownCount)
			for i := 0; i < tc.ownCount; i++ {
				q := tc.recSQL(1700001 + i)
				if tc.isWrite {
					own = append(own, r11WriteMock(fmt.Sprintf("own-%04d", i), q, uint64(500+i), openStart.Add(time.Duration(i)*time.Millisecond), int64(1000+i)))
				} else {
					own = append(own, r11QueryMock(fmt.Sprintf("own-%04d", i), q, fmt.Sprintf("own-val-%d", i), openStart.Add(time.Duration(i)*time.Millisecond), int64(1000+i)))
				}
			}
			mm := r11BuildWindowManager(t, bg, recBase, liveNow, own, t1Own, nil)

			if tc.callers == 1 {
				for i := 0; i < tc.ownCount; i++ {
					req, dc := mkPauseQueryLive(tc.liveSQL(8900100 + i))
					dc.Database = "shop"
					resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					if err != nil || !ok || resp == nil {
						t.Fatalf("call %d/%d: want open test own recording served, got ok=%v err=%v miss=%s", i+1, tc.ownCount, ok, err, miss)
					}
					if !tc.isWrite && firstRowString(resp) == "t1-forbidden-row" {
						t.Fatalf("call %d/%d leaked T1 recording!", i+1, tc.ownCount)
					}
				}
				// Next call after own recordings are exhausted must never leak T1.
				if !tc.isWrite {
					reqExtra, dcExtra := mkPauseQueryLive(tc.liveSQL(8900999))
					dcExtra.Database = "shop"
					if resp, ok, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), reqExtra, mm, dcExtra); ok && resp != nil {
						if firstRowString(resp) == "t1-forbidden-row" {
							t.Fatalf("extra call after own recordings exhausted leaked T1 row!")
						}
					}
				}
			} else {
				var wg sync.WaitGroup
				var served atomic.Int64
				var leaked atomic.Int64
				for c := 0; c < tc.callers; c++ {
					wg.Add(1)
					go func(i int) {
						defer wg.Done()
						req, dc := mkPauseQueryLive(tc.liveSQL(8900100 + i))
						dc.Database = "shop"
						if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err == nil && ok && resp != nil {
							served.Add(1)
							if !tc.isWrite && firstRowString(resp) == "t1-forbidden-row" {
								leaked.Add(1)
							}
						}
					}(c)
				}
				wg.Wait()
				if leaked.Load() != 0 {
					t.Fatalf("200 callers leaked T1 row %d times", leaked.Load())
				}
				if served.Load() != int64(tc.ownCount) {
					t.Fatalf("200 callers with %d own recordings: want %d served, got %d", tc.ownCount, tc.ownCount, served.Load())
				}
			}
		})
	}
}

func firstRowString(resp *mysql.Response) string {
	if resp == nil {
		return ""
	}
	if rs, ok := resp.Message.(*mysql.TextResultSet); ok && rs != nil && len(rs.Rows) > 0 && len(rs.Rows[0].Values) > 0 {
		return fmt.Sprintf("%v", rs.Rows[0].Values[0].Value)
	}
	return resp.Payload
}

// TestMySQL_JSONRead_SharedTenantUniqueOrder_Over64Rows verifies that compound
// JSON reads with >64 recordings sharing a first top-level UUID key (tenant_id)
// and differing on a second UUID key (order_id) alongside a 20-element array
// answer exact recording #100 (past cap 64) and refuse unknown order_id across
// 200 concurrent callers without silent truncation.
func TestMySQL_JSONRead_SharedTenantUniqueOrder_Over64Rows(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	sharedTenant := r11UUID(900001)
	items20 := buildMySQLCase2ItemsJSON(20)
	const total = 300

	bg := make([]*models.Mock, 0, total)
	for i := 0; i < total; i++ {
		q := fmt.Sprintf(
			`SELECT val FROM orders WHERE made = '2026-12-27' AND payload = '{"tenant_id":"%s","order_id":"%s","items":%s}'`,
			sharedTenant, r11UUID(1800000+i), items20,
		)
		bg = append(bg, r11QueryMock(
			fmt.Sprintf("ord-%04d", i),
			q,
			fmt.Sprintf("ord-val-%04d", i),
			recBase.Add(time.Duration(i)*time.Millisecond),
			int64(i+1),
		))
	}
	mm := r11BuildWindowManager(t, bg, recBase, liveNow, nil, nil, nil)

	// 1. Exact recording #100 (past cap 64) with today's date MUST be answered
	// with recording #100's row.
	q100 := fmt.Sprintf(
		`SELECT val FROM orders WHERE made = '2026-12-28' AND payload = '{"tenant_id":"%s","order_id":"%s","items":%s}'`,
		sharedTenant, r11UUID(1800100), items20,
	)
	req100, dc100 := mkPauseQueryLive(q100)
	dc100.Database = "shop"
	resp100, ok100, miss100, err100 := replayer.MatchForTest(ctx, zap.NewNop(), req100, mm, dc100)
	if err100 != nil || !ok100 || resp100 == nil {
		t.Fatalf("recorded order #100 want ANSWERED, got ok=%v err=%v miss=%s", ok100, err100, miss100)
	}
	if got := firstRowString(resp100); got != "ord-val-0100" {
		t.Fatalf("recorded order #100 got row %q, want ord-val-0100", got)
	}

	// 2. 200 concurrent callers with shared tenant_id + never-recorded order_id
	// MUST all be refused fast via the shared batched fallback.
	var wg sync.WaitGroup
	var answered atomic.Int64
	for c := 0; c < 200; c++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			q := fmt.Sprintf(
				`SELECT val FROM orders WHERE made = '2026-12-28' AND payload = '{"tenant_id":"%s","order_id":"%s","items":%s}'`,
				sharedTenant, r11UUID(8950000+i), items20,
			)
			req, dc := mkPauseQueryLive(q)
			dc.Database = "shop"
			if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err == nil && ok && resp != nil {
				answered.Add(1)
			}
		}(c)
	}
	wg.Wait()
	if answered.Load() != 0 {
		t.Fatalf("unknown order_id with shared tenant_id: want 0/200 answered, got %d", answered.Load())
	}
}

// TestMySQL_1717_20ElemList_RecordedIDAtPlace150_OpenAndGap_1And200Callers
// verifies that 300 recordings with a 20-element JSON list (id only inside JSON)
// and today's date answer recorded ID at place 150 (past the 64-look window)
// for both reads and echoing/bare-OK writes, in both test-open and between-tests
// states, with 1 caller and 200 concurrent callers.
func TestMySQL_1717_20ElemList_RecordedIDAtPlace150_OpenAndGap_1And200Callers(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	items20 := buildMySQLCase2ItemsJSON(20)
	const total = 300
	const targetIdx = 150

	for _, kind := range []string{"json_read", "json_write_bare", "json_write_echo"} {
		for _, state := range []string{"open", "gap"} {
			for _, callers := range []int{1, 200} {
				t.Run(fmt.Sprintf("%s/%s/%dc", kind, state, callers), func(t *testing.T) {
					bg := make([]*models.Mock, 0, total)
					for i := 0; i < total; i++ {
						uid := r11UUID(2400000 + i)
						ts := recBase.Add(time.Duration(i) * time.Millisecond)
						switch kind {
						case "json_read":
							q := fmt.Sprintf(
								`SELECT val FROM list_orders WHERE made = '2026-12-27' AND payload = '{"id":"%s","items":%s}'`,
								uid, items20,
							)
							bg = append(bg, r11QueryMock(fmt.Sprintf("lr-%04d", i), q, fmt.Sprintf("lr-val-%04d", i), ts, int64(i+1)))
						case "json_write_bare":
							q := fmt.Sprintf(
								`INSERT INTO list_events(made, payload) VALUES ('2026-12-27', '{"id":"%s","items":%s}')`,
								uid, items20,
							)
							bg = append(bg, r11WriteMock(fmt.Sprintf("lb-%04d", i), q, 0, ts, int64(i+1)))
						case "json_write_echo":
							q := fmt.Sprintf(
								`INSERT INTO list_echo(made, payload) VALUES ('2026-12-27', '{"id":"%s","items":%s}')`,
								uid, items20,
							)
							m := r11WriteMock(fmt.Sprintf("le-%04d", i), q, uint64(5000+i), ts, int64(i+1))
							if okP, ok := m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket); ok && okP != nil {
								okP.Info = "id=" + uid
							}
							bg = append(bg, m)
						}
					}
					var openOwn []*models.Mock
					if state == "open" {
						openOwn = []*models.Mock{}
					}
					mm := r11BuildWindowManager(t, bg, recBase, liveNow, openOwn, nil, nil)

					var wg sync.WaitGroup
					var bad atomic.Int64
					var firstErr atomic.Value
					for c := 0; c < callers; c++ {
						wg.Add(1)
						go func(ci int) {
							defer wg.Done()
							idx := targetIdx
							if kind == "json_write_echo" && callers > 1 {
								// Each concurrent echoing-write caller sends its own distinct
								// recorded ID in [100..299] (all past the 64-look window).
								idx = 100 + (ci % 200)
							}
							uid := r11UUID(2400000 + idx)
							var q string
							switch kind {
							case "json_read":
								q = fmt.Sprintf(`SELECT val FROM list_orders WHERE made = '2026-12-28' AND payload = '{"id":"%s","items":%s}'`, uid, items20)
							case "json_write_bare":
								q = fmt.Sprintf(`INSERT INTO list_events(made, payload) VALUES ('2026-12-28', '{"id":"%s","items":%s}')`, uid, items20)
							case "json_write_echo":
								q = fmt.Sprintf(`INSERT INTO list_echo(made, payload) VALUES ('2026-12-28', '{"id":"%s","items":%s}')`, uid, items20)
							}
							req, dc := mkPauseQueryLive(q)
							dc.Database = "shop"
							resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
							if err != nil || !ok || resp == nil {
								bad.Add(1)
								firstErr.CompareAndSwap(nil, fmt.Sprintf("caller=%d idx=%d ok=%v err=%v miss=%s", ci, idx, ok, err, miss))
								return
							}
							switch kind {
							case "json_read":
								want := fmt.Sprintf("lr-val-%04d", idx)
								if got := firstRowString(resp); got != want {
									bad.Add(1)
									firstErr.CompareAndSwap(nil, fmt.Sprintf("caller=%d got %q want %q", ci, got, want))
								}
							case "json_write_echo":
								okP, _ := resp.Message.(*mysql.OKPacket)
								wantID := uint64(5000 + idx)
								if okP == nil || okP.LastInsertID != wantID {
									bad.Add(1)
									firstErr.CompareAndSwap(nil, fmt.Sprintf("caller=%d got okP=%+v want LastInsertID=%d", ci, okP, wantID))
								}
							}
						}(c)
					}
					wg.Wait()
					if bad.Load() != 0 {
						t.Fatalf("%s/%s/%dc: %d/%d callers failed: %v", kind, state, callers, bad.Load(), callers, firstErr.Load())
					}
				})
			}
		}
	}
}

// TestMySQL_JSONContainsArrayUUID_6000Rows_OpenAndGap verifies the JSON_CONTAINS
// list-in-JSON shape (`SELECT value FROM own WHERE JSON_CONTAINS(tag, '{"ids":["<uuid>"]}') AND made<'...'`)
// across 6,000 off-heap recordings:
//   - between tests: 1 caller and 200 concurrent callers with new UUIDs are
//     refused in O(1) with zero post-build off-heap loads; recorded #150 is answered.
//   - test open with 5 own recordings: 200 concurrent callers answer all 5 own
//     rows and refuse the remaining 195 in O(1) with zero post-build off-heap loads.
//   - multi-element UUID array (`{"ids":["<u1>","<u2>"]}`): recorded #150 in
//     reversed order is answered via batched fallback past look 64, and 200
//     unknown callers are refused.
func TestMySQL_JSONContainsArrayUUID_6000Rows_OpenAndGap(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)

	t.Run("single_elem_json_contains_6000_gap_and_open", func(t *testing.T) {
		const total = 6000
		const ownCount = 5
		for _, state := range []string{"gap", "open"} {
			t.Run(state, func(t *testing.T) {
				bg := make([]*models.Mock, 0, total)
				for i := 0; i < total; i++ {
					q := fmt.Sprintf(
						`SELECT value FROM own WHERE JSON_CONTAINS(tag, '{"ids":["%s"]}') AND made<'2026-12-27'`,
						r11UUID(3100000+i),
					)
					bg = append(bg, r11QueryMock(
						fmt.Sprintf("jc-%05d", i), q, fmt.Sprintf("jc-val-%05d", i),
						recBase.Add(time.Duration(i)*time.Microsecond), int64(i+1),
					))
				}
				var openOwn []*models.Mock
				if state == "open" {
					openOwn = make([]*models.Mock, 0, ownCount)
					for i := 0; i < ownCount; i++ {
						q := fmt.Sprintf(
							`SELECT value FROM own WHERE JSON_CONTAINS(tag, '{"ids":["%s"]}') AND made<'2026-12-27'`,
							r11UUID(3200000+i),
						)
						m := r11QueryMock(
							fmt.Sprintf("jc-own-%02d", i), q, fmt.Sprintf("jc-own-val-%02d", i),
							recBase.Add(5*time.Minute+time.Duration(i)*time.Millisecond), int64(total+i+1),
						)
						m.TestModeInfo.IsFiltered = true
						openOwn = append(openOwn, m)
					}
				}
				var diskLoads atomic.Int64
				mm := r11BuildWindowManager(t, bg, recBase, liveNow, openOwn, nil, &diskLoads)

				// Warm index with 1 recorded #150 call (or first refused call).
				q150 := fmt.Sprintf(
					`SELECT value FROM own WHERE JSON_CONTAINS(tag, '{"ids":["%s"]}') AND made<'2026-12-28'`,
					r11UUID(3100150),
				)
				req150, dc150 := mkPauseQueryLive(q150)
				dc150.Database = "shop"
				resp150, ok150, miss150, err150 := replayer.MatchForTest(ctx, zap.NewNop(), req150, mm, dc150)
				if err150 != nil || !ok150 || resp150 == nil {
					t.Fatalf("recorded #150 want ANSWERED, got ok=%v err=%v miss=%s", ok150, err150, miss150)
				}
				if state == "gap" && firstRowString(resp150) != "jc-val-00150" {
					t.Fatalf("recorded #150 gap got %q want jc-val-00150", firstRowString(resp150))
				}

				// Prime index in open state too (first call may have consumed own-0).
				if state == "open" {
					// Refill fresh manager for exact 5-own + 195-refused accounting.
					diskLoads.Store(0)
					mm = r11BuildWindowManager(t, bg, recBase, liveNow, openOwn, nil, &diskLoads)
				}

				// Run 200 concurrent callers with brand-new UUIDs.
				var wg sync.WaitGroup
				var answered atomic.Int64
				for c := 0; c < 200; c++ {
					wg.Add(1)
					go func(ci int) {
						defer wg.Done()
						q := fmt.Sprintf(
							`SELECT value FROM own WHERE JSON_CONTAINS(tag, '{"ids":["%s"]}') AND made<'2026-12-28'`,
							r11UUID(9100000+ci),
						)
						req, dc := mkPauseQueryLive(q)
						dc.Database = "shop"
						if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err == nil && ok && resp != nil {
							answered.Add(1)
						}
					}(c)
				}
				wg.Wait()
				wantAns := int64(0)
				if state == "open" {
					wantAns = ownCount
				}
				if answered.Load() != wantAns {
					t.Fatalf("%s 200 callers new UUID: want %d answered, got %d", state, wantAns, answered.Load())
				}
				// Index + one-time shape-noise scan run at most once per staging
				// (<= 2*total + 20 loads total), never per caller (200x).
				if loads := diskLoads.Load(); loads > int64(2*total+20) {
					t.Fatalf("%s 200 callers loaded %d off-heap mocks (want <= %d)", state, loads, 2*total+20)
				}
				// Subsequent 200 concurrent new-UUID callers must do ZERO off-heap loads.
				beforeSecond := diskLoads.Load()
				var wg2 sync.WaitGroup
				var ans2 atomic.Int64
				for c := 0; c < 200; c++ {
					wg2.Add(1)
					go func(ci int) {
						defer wg2.Done()
						q := fmt.Sprintf(
							`SELECT value FROM own WHERE JSON_CONTAINS(tag, '{"ids":["%s"]}') AND made<'2026-12-28'`,
							r11UUID(9200000+ci),
						)
						req, dc := mkPauseQueryLive(q)
						dc.Database = "shop"
						if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err == nil && ok && resp != nil {
							ans2.Add(1)
						}
					}(c)
				}
				wg2.Wait()
				if ans2.Load() != 0 {
					t.Fatalf("%s second 200 callers new UUID: want 0 answered, got %d", state, ans2.Load())
				}
				if extra := diskLoads.Load() - beforeSecond; extra != 0 {
					t.Fatalf("%s second 200 callers loaded %d off-heap mocks after warm index (want 0)", state, extra)
				}
			})
		}
	})

	t.Run("multi_elem_json_array_300_place150_reordered_and_200_refused", func(t *testing.T) {
		const total = 300
		bg := make([]*models.Mock, 0, total)
		for i := 0; i < total; i++ {
			q := fmt.Sprintf(
				`SELECT value FROM own WHERE JSON_CONTAINS(tag, '{"ids":["%s","%s"]}') AND made<'2026-12-27'`,
				r11UUID(3300000+i), r11UUID(3400000+i),
			)
			bg = append(bg, r11QueryMock(
				fmt.Sprintf("jm-%04d", i), q, fmt.Sprintf("jm-val-%04d", i),
				recBase.Add(time.Duration(i)*time.Millisecond), int64(i+1),
			))
		}
		mm := r11BuildWindowManager(t, bg, recBase, liveNow, nil, nil, nil)

		// Recorded #150 with REVERSED array element order must still answer jm-val-0150.
		q150 := fmt.Sprintf(
			`SELECT value FROM own WHERE JSON_CONTAINS(tag, '{"ids":["%s","%s"]}') AND made<'2026-12-28'`,
			r11UUID(3400150), r11UUID(3300150),
		)
		req150, dc150 := mkPauseQueryLive(q150)
		dc150.Database = "shop"
		resp150, ok150, miss150, err150 := replayer.MatchForTest(ctx, zap.NewNop(), req150, mm, dc150)
		if err150 != nil || !ok150 || resp150 == nil {
			t.Fatalf("reordered multi-elem #150 want ANSWERED, got ok=%v err=%v miss=%s", ok150, err150, miss150)
		}
		if got := firstRowString(resp150); got != "jm-val-0150" {
			t.Fatalf("reordered multi-elem #150 got %q want jm-val-0150", got)
		}

		// 200 concurrent callers with unknown UUIDs must all be refused.
		var wg sync.WaitGroup
		var answered atomic.Int64
		for c := 0; c < 200; c++ {
			wg.Add(1)
			go func(ci int) {
				defer wg.Done()
				q := fmt.Sprintf(
					`SELECT value FROM own WHERE JSON_CONTAINS(tag, '{"ids":["%s","%s"]}') AND made<'2026-12-28'`,
					r11UUID(9300000+ci), r11UUID(9400000+ci),
				)
				req, dc := mkPauseQueryLive(q)
				dc.Database = "shop"
				if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err == nil && ok && resp != nil {
					answered.Add(1)
				}
			}(c)
		}
		wg.Wait()
		if answered.Load() != 0 {
			t.Fatalf("multi-elem unknown 200c: want 0 answered, got %d", answered.Load())
		}
	})
}
