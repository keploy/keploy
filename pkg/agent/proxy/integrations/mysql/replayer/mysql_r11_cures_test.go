package replayer_test

import (
	"context"
	"crypto/md5"
	"fmt"
	"math/rand"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/agent/starts"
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
	mm.SetRecordingSource(countedKeys)
	mm.SetAppStartRecordingSource(countedKeys)
	mm.SetRecordedOfKind(disk.RangeKind)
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
// - between tests: 1 caller and 200 concurrent callers with new UUIDs are
// refused in O(1) with zero post-build off-heap loads; recorded #150 is answered.
// - test open with 5 own recordings: 200 concurrent callers answer all 5 own
// rows and refuse the remaining 195 in O(1) with zero post-build off-heap loads.
// - multi-element UUID array (`{"ids":["<u1>","<u2>"]}`): recorded #150 in
// reversed order is answered via batched fallback past look 64, and 200
// unknown callers are refused.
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

		// Reordered 3-item and 600-item JSON lists must be forwarded to the
		// full matcher rather than falsely refused by any never-recorded shortcut.
		for _, listLen := range []int{3, 600} {
			t.Run(fmt.Sprintf("reordered_json_list_%d_items", listLen), func(t *testing.T) {
				var recItems, liveItems []string
				for k := 0; k < listLen; k++ {
					u := r11UUID(8800000 + listLen*1000 + k)
					recItems = append(recItems, fmt.Sprintf(`"%s"`, u))
				}
				// Reverse order on the live call.
				for k := listLen - 1; k >= 0; k-- {
					liveItems = append(liveItems, recItems[k])
				}
				recListJSON := `{"ids":[` + strings.Join(recItems, ",") + `]}`
				liveListJSON := `{"ids":[` + strings.Join(liveItems, ",") + `]}`
				const totalList = 300
				bgList := make([]*models.Mock, 0, totalList)
				for i := 0; i < totalList; i++ {
					var q string
					if i == 150 {
						q = fmt.Sprintf(`SELECT value FROM own_list WHERE JSON_CONTAINS(tag, '%s') AND made<'2026-12-27'`, recListJSON)
					} else {
						uA := r11UUID(8900000 + i*2)
						uB := r11UUID(8900000 + i*2 + 1)
						q = fmt.Sprintf(`SELECT value FROM own_list WHERE JSON_CONTAINS(tag, '{"ids":["%s","%s"]}') AND made<'2026-12-27'`, uA, uB)
					}
					bgList = append(bgList, r11QueryMock(
						fmt.Sprintf("rlist-%d-%04d", listLen, i),
						q,
						fmt.Sprintf("rlist-val-%04d", i),
						recBase.Add(time.Duration(i)*time.Millisecond),
						int64(i+1),
					))
				}
				mmFast := r11BuildWindowManager(t, bgList, recBase, liveNow, nil, nil, nil)
				bgList2 := make([]*models.Mock, 0, totalList)
				for i := 0; i < totalList; i++ {
					var q string
					if i == 150 {
						q = fmt.Sprintf(`SELECT value FROM own_list WHERE JSON_CONTAINS(tag, '%s') AND made<'2026-12-27'`, recListJSON)
					} else {
						uA := r11UUID(8900000 + i*2)
						uB := r11UUID(8900000 + i*2 + 1)
						q = fmt.Sprintf(`SELECT value FROM own_list WHERE JSON_CONTAINS(tag, '{"ids":["%s","%s"]}') AND made<'2026-12-27'`, uA, uB)
					}
					bgList2 = append(bgList2, r11QueryMock(
						fmt.Sprintf("rlist-%d-%04d", listLen, i),
						q,
						fmt.Sprintf("rlist-val-%04d", i),
						recBase.Add(time.Duration(i)*time.Millisecond),
						int64(i+1),
					))
				}
				mmSlow := r11BuildWindowManager(t, bgList2, recBase, liveNow, nil, nil, nil)
				liveQ := fmt.Sprintf(`SELECT value FROM own_list WHERE JSON_CONTAINS(tag, '%s') AND made<'2026-12-28'`, liveListJSON)
				reqF, dcF := mkPauseQueryLive(liveQ)
				dcF.Database = "shop"
				reqS, dcS := mkPauseQueryLive(liveQ)
				dcS.Database = "shop"
				replayer.SetMySQLGiantExactBypassForTest(false)
				respF, okF, _, errF := replayer.MatchForTest(ctx, zap.NewNop(), reqF, mmFast, dcF)
				replayer.SetMySQLGiantExactBypassForTest(true)
				respS, okS, _, errS := replayer.MatchForTest(ctx, zap.NewNop(), reqS, mmSlow, dcS)
				replayer.SetMySQLGiantExactBypassForTest(false)
				if (errF != nil) != (errS != nil) || okF != okS || !okF || firstRowString(respF) != "rlist-val-0150" || firstRowString(respF) != firstRowString(respS) {
					t.Fatalf("reordered %d-item list parity: fast(ok=%v row=%q err=%v) vs slow(ok=%v row=%q err=%v)",
						listLen, okF, firstRowString(respF), errF, okS, firstRowString(respS), errS)
				}
			})
		}
	})
}

// TestMySQL_RedcellsCell5_WeekdayOfDateMovedClock_6000Rows_GapAndOpen verifies
// that a big cohort carrying a calendar weekday integer matching the moved
// replay clock (Sunday day_of_week=7 on 2026-12-27 -> Monday day_of_week=1 on
// 2026-12-28) answers all 200 callers in both gap and open states instead of
// being refused by RefuseUnclear.
func TestMySQL_RedcellsCell5_WeekdayOfDateMovedClock_6000Rows_GapAndOpen(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC) // Sunday (ISO 7)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC) // Monday (ISO 1)
	const total = 6000

	for _, state := range []string{"gap", "open"} {
		t.Run(state, func(t *testing.T) {
			bg := make([]*models.Mock, 0, total)
			for i := 0; i < total; i++ {
				id := 1500001
				if i >= 10 {
					id = 2000000 + i
				}
				q := fmt.Sprintf("SELECT value FROM own WHERE id=%d AND day_of_week=7 AND made<'2026-12-27'", id)
				m := r11QueryMock(
					fmt.Sprintf("dowfit-%05d", i), q, fmt.Sprintf("own-%d", id),
					recBase.Add(time.Duration(i)*time.Microsecond), int64(i+1),
				)
				if i == 15 {
					// One noise-marked recording for another id: must not
					// hide NeverRecorded and skip the calendar retry for id=1500001.
					m.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.2": nil}
				}
				bg = append(bg, m)
			}
			var openOwn []*models.Mock
			if state == "open" {
				openOwn = []*models.Mock{}
			}
			mm := r11BuildWindowManager(t, bg, recBase, liveNow, openOwn, nil, nil)

			var wg sync.WaitGroup
			var okCount atomic.Int64
			for c := 0; c < 200; c++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					q := "SELECT value FROM own WHERE id=1500001 AND day_of_week=1 AND made<'2026-12-28'"
					req, dc := mkPauseQueryLive(q)
					dc.Database = "shop"
					if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err == nil && ok && firstRowString(resp) == "own-1500001" {
						okCount.Add(1)
					}
				}()
			}
			wg.Wait()
			if okCount.Load() != 200 {
				t.Fatalf("%s weekday-of-date moved clock: want 200/200 own-1500001, got %d", state, okCount.Load())
			}
		})
	}
}

// TestMySQL_FewNoiseMarksOnIndexedJSONField_6000Recs_GapAndOpen verifies that
// a few noise-marked recordings (5 out of 6,000, carrying ReqBodyNoise on the
// indexed JSON slot or date slot, or top-level request Noise) stay Undecided
// inside ShapeBucketIndex and cost only those few extra looks instead of
// sending 200 callers to the slow path, for both new UUIDs and recorded UUIDs
// in gap and open states.
func TestMySQL_FewNoiseMarksOnIndexedJSONField_6000Recs_GapAndOpen(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	const total = 6000
	const ownCount = 5
	const prepSQL = "SELECT value FROM own WHERE JSON_CONTAINS(tag, ?) AND made<?"

	for _, noiseKind := range []string{"req_body_noise_param0_value", "req_body_noise_date_slot", "req_body_noise_json_subpath", "mock_noise_param0"} {
		for _, state := range []string{"gap", "open"} {
			t.Run(fmt.Sprintf("%s/%s", noiseKind, state), func(t *testing.T) {
				bg := make([]*models.Mock, 0, total+100)
				for i := 0; i < total; i++ {
					uid := r11UUID(4100000 + i)
					p0 := fmt.Sprintf(`{"ids":["%s"]}`, uid)
					m := mkCountedSelectExecMock(
						fmt.Sprintf("nm-%05d", i),
						prepSQL,
						[]mysql.Parameter{{Type: 0xfd, Value: p0}, {Type: 0xfd, Value: "2026-12-27"}},
						fmt.Sprintf("nm-val-%05d", i),
						recBase.Add(time.Duration(i)*time.Microsecond),
						int64(i+1),
					)
					m.Spec.Metadata["database"] = "shop"
					m.Spec.Metadata["connID"] = "c1"
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					// Mark 5 recordings with noise on the indexed/date field.
					if i < 5 {
						switch noiseKind {
						case "req_body_noise_param0_value":
							m.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": nil}
						case "req_body_noise_date_slot":
							m.Spec.ReqBodyNoise = map[string][]string{"body.params.1": nil}
						case "req_body_noise_json_subpath":
							m.Spec.ReqBodyNoise = map[string][]string{"body.params.0.ids.0": nil}
						case "mock_noise_param0":
							m.Noise = []string{"body.params.0"}
						}
					}
					bg = append(bg, m)
				}
				// Add 100 unmarked recordings in a later pause (pause 2, after
				// the test window at +5m..+6m) to verify that a noise-marked
				// recording never hijacks an ID recorded elsewhere in the set.
				for i := 0; i < 100; i++ {
					uid := r11UUID(4300000 + i)
					p0 := fmt.Sprintf(`{"ids":["%s"]}`, uid)
					m := mkCountedSelectExecMock(
						fmt.Sprintf("nm-p2-%03d", i),
						prepSQL,
						[]mysql.Parameter{{Type: 0xfd, Value: p0}, {Type: 0xfd, Value: "2026-12-27"}},
						fmt.Sprintf("nm-p2-val-%03d", i),
						recBase.Add(10*time.Minute+time.Duration(i)*time.Millisecond),
						int64(total+1000+i),
					)
					m.Spec.Metadata["database"] = "shop"
					m.Spec.Metadata["connID"] = "c1"
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					bg = append(bg, m)
				}
				var openOwn []*models.Mock
				if state == "open" {
					openOwn = make([]*models.Mock, 0, ownCount)
					for i := 0; i < ownCount; i++ {
						uid := r11UUID(4200000 + i)
						p0 := fmt.Sprintf(`{"ids":["%s"]}`, uid)
						m := mkCountedSelectExecMock(
							fmt.Sprintf("nm-own-%02d", i),
							prepSQL,
							[]mysql.Parameter{{Type: 0xfd, Value: p0}, {Type: 0xfd, Value: "2026-12-27"}},
							fmt.Sprintf("nm-own-val-%02d", i),
							recBase.Add(5*time.Minute+time.Duration(i)*time.Millisecond),
							int64(total+i+1),
						)
						m.Spec.Metadata["database"] = "shop"
						m.Spec.Metadata["connID"] = "c1"
						m.TestModeInfo.Lifetime = models.LifetimePerTest
						m.TestModeInfo.IsFiltered = true
						openOwn = append(openOwn, m)
					}
				}
				var diskLoads atomic.Int64
				mm := r11BuildWindowManager(t, bg, recBase, liveNow, openOwn, nil, &diskLoads)

				mkExecReq := func(uid, day string) (mysql.Request, *wire.DecodeContext) {
					p0 := fmt.Sprintf(`{"ids":["%s"]}`, uid)
					req, dc := mkMySQLExecLive(1, prepSQL, []mysql.Parameter{{Type: 0xfd, Value: p0}, {Type: 0xfd, Value: day}})
					dc.Database = "shop"
					return req, dc
				}

				// 1. Recorded #150 + today's date MUST answer nm-val-00150 in gap
				// (or own row in open) and prime the index once.
				req150, dc150 := mkExecReq(r11UUID(4100150), "2026-12-28")
				resp150, ok150, miss150, err150 := replayer.MatchForTest(ctx, zap.NewNop(), req150, mm, dc150)
				if err150 != nil || !ok150 || resp150 == nil {
					t.Fatalf("recorded #150 want ANSWERED, got ok=%v err=%v miss=%s", ok150, err150, miss150)
				}
				if state == "gap" && firstRowString(resp150) != "nm-val-00150" {
					t.Fatalf("recorded #150 got %q want nm-val-00150", firstRowString(resp150))
				}

				// 2. 200 concurrent callers (100 new UUIDs + 100 UUIDs recorded
				// in pause 2): never walk all 6,000 recordings, and NONE of the
				// 100 pause-2 recorded UUIDs may ever be answered by one of the
				// 5 marked pause-1 recordings (nm-val-00000..nm-val-00004).
				loadsBefore := diskLoads.Load()
				var hijacked atomic.Int64
				var wg sync.WaitGroup
				for c := 0; c < 100; c++ {
					wg.Add(2)
					go func(ci int) {
						defer wg.Done()
						req, dc := mkExecReq(r11UUID(9500000+ci), "2026-12-28")
						_, _, _, _ = replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					}(c)
					go func(ci int) {
						defer wg.Done()
						req, dc := mkExecReq(r11UUID(4300000+ci), "2026-12-28")
						resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
						if err == nil && ok && resp != nil {
							got := firstRowString(resp)
							if strings.HasPrefix(got, "nm-val-0000") {
								hijacked.Add(1)
							}
						}
					}(c)
				}
				wg.Wait()
				if hijacked.Load() > 0 {
					t.Fatalf("%s/%s %d of 100 pause-2 recorded UUIDs were hijacked by a noise-marked recording", noiseKind, state, hijacked.Load())
				}
				extraLoads := diskLoads.Load() - loadsBefore
				// At most a small bounded multiple of the 5 marked recordings
				// (never 200 * 6,000 = 1,200,000 slow-path scans).
				if extraLoads > int64(total) {
					t.Fatalf("%s/%s 200 callers caused %d off-heap loads (want <= %d; fell back to slow path)", noiseKind, state, extraLoads, total)
				}
			})
		}
	}
}

// TestMySQL_RandomDifferential_JSONAndCalendarIndexVsSlowPath_GapAndOpen
// compares ShapeBucketIndex fast path vs full slow path (index bypassed) on a
// seeded random workload covering 0, 1, and 2 UUID JSON payloads, 1-element
// and multi-element UUID arrays, mixed-payload arity stability, and calendar
// columns in both gap and open states, asserting parity on answered/refused,
// returned row identity, and consumed/used tracking.
func TestMySQL_RandomDifferential_JSONAndCalendarIndexVsSlowPath_GapAndOpen(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC) // Sunday (ISO 7)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC) // Monday (ISO 1)
	const total = 300
	sharedTenant := r11UUID(7700001)

	retainedNames := func(mm *proxy.MockManager) string {
		seen := make(map[string]struct{})
		for _, ms := range mm.GetConsumedMocks() {
			if ms.Name != "" {
				seen[ms.Name] = struct{}{}
			}
		}
		names := make([]string, 0, len(seen))
		for nm := range seen {
			names = append(names, nm)
		}
		sort.Strings(names)
		return fmt.Sprintf("%v", names)
	}

	type scenario struct {
		name      string
		buildRec  func(i int) string
		buildLive func(rng *rand.Rand) string
	}
	scenarios := []scenario{
		{
			name: "json_0_uuid_mixed_keys",
			buildRec: func(i int) string {
				return fmt.Sprintf(`SELECT val FROM evt0 WHERE made='2026-12-27' AND payload='{"kind":"k-%03d","seq":%d}'`, i%40, i)
			},
			buildLive: func(rng *rand.Rand) string {
				if rng.Intn(2) == 0 {
					idx := rng.Intn(total)
					day := "2026-12-27"
					if rng.Intn(2) == 0 {
						day = "2026-12-28"
					}
					return fmt.Sprintf(`SELECT val FROM evt0 WHERE made='%s' AND payload='{"seq":%d,"kind":"k-%03d"}'`, day, idx, idx%40)
				}
				return fmt.Sprintf(`SELECT val FROM evt0 WHERE made='2026-12-28' AND payload='{"kind":"k-999","seq":%d}'`, 9000+rng.Intn(500))
			},
		},
		{
			name: "json_1_uuid_scalar",
			buildRec: func(i int) string {
				return fmt.Sprintf(`SELECT val FROM evt1 WHERE made='2026-12-27' AND payload='{"id":"%s","items":[{"sku":"s1","qty":1}]}'`, r11UUID(5100000+i))
			},
			buildLive: func(rng *rand.Rand) string {
				day := "2026-12-28"
				if rng.Intn(3) == 0 {
					day = "2026-12-27"
				}
				if rng.Intn(2) == 0 {
					idx := rng.Intn(total)
					return fmt.Sprintf(`SELECT val FROM evt1 WHERE made='%s' AND payload='{"items":[{"sku":"s1","qty":1}],"id":"%s"}'`, day, r11UUID(5100000+idx))
				}
				return fmt.Sprintf(`SELECT val FROM evt1 WHERE made='%s' AND payload='{"id":"%s","items":[{"sku":"s1","qty":1}]}'`, day, r11UUID(9600000+rng.Intn(500)))
			},
		},
		{
			name: "json_2_uuid_shared_tenant",
			buildRec: func(i int) string {
				return fmt.Sprintf(`SELECT val FROM evt2 WHERE made='2026-12-27' AND payload='{"tenant_id":"%s","order_id":"%s","v":1}'`, sharedTenant, r11UUID(5200000+i))
			},
			buildLive: func(rng *rand.Rand) string {
				if rng.Intn(2) == 0 {
					idx := rng.Intn(total)
					return fmt.Sprintf(`SELECT val FROM evt2 WHERE made='2026-12-28' AND payload='{"v":1,"order_id":"%s","tenant_id":"%s"}'`, r11UUID(5200000+idx), sharedTenant)
				}
				return fmt.Sprintf(`SELECT val FROM evt2 WHERE made='2026-12-28' AND payload='{"tenant_id":"%s","order_id":"%s","v":1}'`, sharedTenant, r11UUID(9700000+rng.Intn(500)))
			},
		},
		{
			name: "json_1_elem_uuid_array",
			buildRec: func(i int) string {
				return fmt.Sprintf(`SELECT val FROM evt_arr1 WHERE JSON_CONTAINS(tag, '{"ids":["%s"]}') AND made<'2026-12-27'`, r11UUID(5300000+i))
			},
			buildLive: func(rng *rand.Rand) string {
				if rng.Intn(2) == 0 {
					idx := rng.Intn(total)
					return fmt.Sprintf(`SELECT val FROM evt_arr1 WHERE JSON_CONTAINS(tag, '{"ids":["%s"]}') AND made<'2026-12-28'`, r11UUID(5300000+idx))
				}
				return fmt.Sprintf(`SELECT val FROM evt_arr1 WHERE JSON_CONTAINS(tag, '{"ids":["%s"]}') AND made<'2026-12-28'`, r11UUID(9800000+rng.Intn(500)))
			},
		},
		{
			name: "json_multi_elem_uuid_array",
			buildRec: func(i int) string {
				return fmt.Sprintf(`SELECT val FROM evt_arr2 WHERE JSON_CONTAINS(tag, '{"ids":["%s","%s"]}') AND made<'2026-12-27'`, r11UUID(5400000+i), r11UUID(5500000+i))
			},
			buildLive: func(rng *rand.Rand) string {
				if rng.Intn(2) == 0 {
					idx := rng.Intn(total)
					u1, u2 := r11UUID(5400000+idx), r11UUID(5500000+idx)
					if rng.Intn(2) == 0 {
						u1, u2 = u2, u1
					}
					return fmt.Sprintf(`SELECT val FROM evt_arr2 WHERE JSON_CONTAINS(tag, '{"ids":["%s","%s"]}') AND made<'2026-12-28'`, u1, u2)
				}
				return fmt.Sprintf(`SELECT val FROM evt_arr2 WHERE JSON_CONTAINS(tag, '{"ids":["%s","%s"]}') AND made<'2026-12-28'`, r11UUID(9900000+rng.Intn(500)), r11UUID(9950000+rng.Intn(500)))
			},
		},
		{
			name: "mixed_0_1_2_uuid_payloads_fixed_arity",
			buildRec: func(i int) string {
				id := r11UUID(5600000 + i)
				switch i % 3 {
				case 0:
					return fmt.Sprintf(`SELECT val FROM outbox WHERE id='%s' AND made='2026-12-27' AND body='{"type":"ping"}'`, id)
				case 1:
					return fmt.Sprintf(`SELECT val FROM outbox WHERE id='%s' AND made='2026-12-27' AND body='{"ref":"%s"}'`, id, r11UUID(5700000+i))
				default:
					return fmt.Sprintf(`SELECT val FROM outbox WHERE id='%s' AND made='2026-12-27' AND body='{"tenant_id":"%s","ref":"%s"}'`, id, sharedTenant, r11UUID(5700000+i))
				}
			},
			buildLive: func(rng *rand.Rand) string {
				if rng.Intn(2) == 0 {
					idx := rng.Intn(total)
					id := r11UUID(5600000 + idx)
					switch idx % 3 {
					case 0:
						return fmt.Sprintf(`SELECT val FROM outbox WHERE id='%s' AND made='2026-12-28' AND body='{"type":"ping"}'`, id)
					case 1:
						return fmt.Sprintf(`SELECT val FROM outbox WHERE id='%s' AND made='2026-12-28' AND body='{"ref":"%s"}'`, id, r11UUID(5700000+idx))
					default:
						return fmt.Sprintf(`SELECT val FROM outbox WHERE id='%s' AND made='2026-12-28' AND body='{"ref":"%s","tenant_id":"%s"}'`, id, r11UUID(5700000+idx), sharedTenant)
					}
				}
				return fmt.Sprintf(`SELECT val FROM outbox WHERE id='%s' AND made='2026-12-28' AND body='{"type":"ping"}'`, r11UUID(9980000+rng.Intn(500)))
			},
		},
		{
			name: "calendar_month_and_weekday",
			buildRec: func(i int) string {
				month := (i % 12) + 1
				return fmt.Sprintf(`SELECT val FROM cal_rep WHERE month=%d AND day_of_week=7 AND made<'2026-12-27'`, month)
			},
			buildLive: func(rng *rand.Rand) string {
				month := (rng.Intn(12)) + 1
				dows := []int{7, 1, 3}
				dow := dows[rng.Intn(len(dows))]
				return fmt.Sprintf(`SELECT val FROM cal_rep WHERE month=%d AND day_of_week=%d AND made<'2026-12-28'`, month, dow)
			},
		},
		{
			name: "in_list_uuid_reads",
			buildRec: func(i int) string {
				return fmt.Sprintf(`SELECT val FROM evt_in WHERE id IN ('%s','%s') AND made<'2026-12-27'`, r11UUID(5800000+i), r11UUID(5900000+i))
			},
			buildLive: func(rng *rand.Rand) string {
				if rng.Intn(2) == 0 {
					idx := rng.Intn(total)
					u1, u2 := r11UUID(5800000+idx), r11UUID(5900000+idx)
					if rng.Intn(2) == 0 {
						u1, u2 = u2, u1
					}
					return fmt.Sprintf(`SELECT val FROM evt_in WHERE id IN ('%s','%s') AND made<'2026-12-28'`, u1, u2)
				}
				return fmt.Sprintf(`SELECT val FROM evt_in WHERE id IN ('%s','%s') AND made<'2026-12-28'`, r11UUID(9910000+rng.Intn(500)), r11UUID(9920000+rng.Intn(500)))
			},
		},
	}

	for _, sc := range scenarios {
		for _, state := range []string{"gap", "open"} {
			t.Run(fmt.Sprintf("%s/%s", sc.name, state), func(t *testing.T) {
				makePool := func() ([]*models.Mock, []*models.Mock) {
					bg := make([]*models.Mock, 0, total)
					for i := 0; i < total; i++ {
						m := r11QueryMock(
							fmt.Sprintf("%s-%04d", sc.name, i),
							sc.buildRec(i),
							fmt.Sprintf("%s-val-%04d", sc.name, i),
							recBase.Add(time.Duration(i)*time.Millisecond),
							int64(i+1),
						)
						// Mark 1 recording on the date slot for calendar_month_and_weekday
						// to exercise B1 parity inside the differential suite.
						if sc.name == "calendar_month_and_weekday" && i == 11 {
							m.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.2": nil}
						}
						bg = append(bg, m)
					}
					var openOwn []*models.Mock
					if state == "open" {
						openOwn = []*models.Mock{}
					}
					return bg, openOwn
				}

				bgFast, ownFast := makePool()
				mmFast := r11BuildWindowManager(t, bgFast, recBase, liveNow, ownFast, nil, nil)
				bgSlow, ownSlow := makePool()
				mmSlow := r11BuildWindowManager(t, bgSlow, recBase, liveNow, ownSlow, nil, nil)

				qBefore := replayer.MySQLShapeBucketQueryCallsForTest()
				rng := rand.New(rand.NewSource(20261229))
				for step := 0; step < 20; step++ {
					liveSQL := sc.buildLive(rng)
					reqF, dcF := mkPauseQueryLive(liveSQL)
					dcF.Database = "shop"
					reqS, dcS := mkPauseQueryLive(liveSQL)
					dcS.Database = "shop"

					replayer.SetMySQLGiantExactBypassForTest(false)
					respF, okF, _, errF := replayer.MatchForTest(ctx, zap.NewNop(), reqF, mmFast, dcF)
					replayer.SetMySQLGiantExactBypassForTest(true)
					respS, okS, _, errS := replayer.MatchForTest(ctx, zap.NewNop(), reqS, mmSlow, dcS)
					replayer.SetMySQLGiantExactBypassForTest(false)

					if (errF != nil) != (errS != nil) || okF != okS {
						t.Fatalf("step=%d sql=%s: fast(ok=%v err=%v) != slow(ok=%v err=%v)", step, liveSQL, okF, errF, okS, errS)
					}
					if okF && firstRowString(respF) != firstRowString(respS) {
						t.Fatalf("step=%d sql=%s: fast row=%q != slow row=%q", step, liveSQL, firstRowString(respF), firstRowString(respS))
					}
					if rf, rs := retainedNames(mmFast), retainedNames(mmSlow); rf != rs {
						t.Fatalf("step=%d sql=%s: retained fast=%s != slow=%s", step, liveSQL, rf, rs)
					}
				}
				if replayer.MySQLShapeBucketQueryCallsForTest() <= qBefore {
					t.Fatalf("%s/%s: shape bucket index was not used on fast side", sc.name, state)
				}
			})
		}
	}

	// Prepared-statement differential parity covering IN lists, JSON arrays,
	// 1-mark and 40-mark (>32) cohorts in both gap and open states.
	for _, prepCase := range []struct {
		name      string
		sql       string
		markCount int
		recParams func(i int) []mysql.Parameter
		live      func(rng *rand.Rand) []mysql.Parameter
	}{
		{
			name:      "prep_in_list_uuid_1mark",
			sql:       "SELECT val FROM p_in WHERE id IN (?, ?) AND made<?",
			markCount: 1,
			recParams: func(i int) []mysql.Parameter {
				return []mysql.Parameter{
					{Type: 0xfd, Value: r11UUID(6200000 + i)},
					{Type: 0xfd, Value: r11UUID(6300000 + i)},
					{Type: 0xfd, Value: "2026-12-27"},
				}
			},
			live: func(rng *rand.Rand) []mysql.Parameter {
				if rng.Intn(2) == 0 {
					idx := rng.Intn(total)
					u1, u2 := r11UUID(6200000+idx), r11UUID(6300000+idx)
					if rng.Intn(2) == 0 {
						u1, u2 = u2, u1
					}
					return []mysql.Parameter{
						{Type: 0xfd, Value: u1},
						{Type: 0xfd, Value: u2},
						{Type: 0xfd, Value: "2026-12-28"},
					}
				}
				return []mysql.Parameter{
					{Type: 0xfd, Value: r11UUID(9930000 + rng.Intn(500))},
					{Type: 0xfd, Value: r11UUID(9940000 + rng.Intn(500))},
					{Type: 0xfd, Value: "2026-12-28"},
				}
			},
		},
		{
			name:      "prep_40_marks_tenants",
			sql:       "SELECT val FROM p_jobs WHERE tenant_id=? AND run_at<=?",
			markCount: 40,
			recParams: func(i int) []mysql.Parameter {
				return []mysql.Parameter{
					{Type: 0xfd, Value: r11UUID(6400000 + i)},
					{Type: 0xfd, Value: "2026-12-27T17:00:00Z"},
				}
			},
			live: func(rng *rand.Rand) []mysql.Parameter {
				if rng.Intn(3) != 0 {
					idx := rng.Intn(60) // hits both marked (0..39) and unmarked (40..59)
					return []mysql.Parameter{
						{Type: 0xfd, Value: r11UUID(6400000 + idx)},
						{Type: 0xfd, Value: "2026-12-28T17:00:00Z"},
					}
				}
				return []mysql.Parameter{
					{Type: 0xfd, Value: r11UUID(9960000 + rng.Intn(500))},
					{Type: 0xfd, Value: "2026-12-28T17:00:00Z"},
				}
			},
		},
	} {
		for _, state := range []string{"gap", "open"} {
			t.Run(fmt.Sprintf("%s/%s", prepCase.name, state), func(t *testing.T) {
				makePool := func() ([]*models.Mock, []*models.Mock) {
					bg := make([]*models.Mock, 0, total)
					for i := 0; i < total; i++ {
						params := prepCase.recParams(i)
						m := mkCountedSelectExecMock(
							fmt.Sprintf("%s-%04d", prepCase.name, i),
							prepCase.sql,
							params,
							fmt.Sprintf("%s-val-%04d", prepCase.name, i),
							recBase.Add(time.Duration(i)*time.Millisecond),
							int64(i+1),
						)
						m.Spec.Metadata["database"] = "shop"
						m.Spec.Metadata["connID"] = "c1"
						m.TestModeInfo.Lifetime = models.LifetimePerTest
						if i < prepCase.markCount {
							lastParam := len(params) - 1
							m.Spec.ReqBodyNoise = map[string][]string{fmt.Sprintf("body.parameters.%d.value", lastParam): nil}
						}
						bg = append(bg, m)
					}
					var openOwn []*models.Mock
					if state == "open" {
						openOwn = []*models.Mock{}
					}
					return bg, openOwn
				}

				bgFast, ownFast := makePool()
				mmFast := r11BuildWindowManager(t, bgFast, recBase, liveNow, ownFast, nil, nil)
				bgSlow, ownSlow := makePool()
				mmSlow := r11BuildWindowManager(t, bgSlow, recBase, liveNow, ownSlow, nil, nil)

				qBefore := replayer.MySQLShapeBucketQueryCallsForTest()
				rng := rand.New(rand.NewSource(20261230))
				for step := 0; step < 20; step++ {
					lp := prepCase.live(rng)
					reqF, dcF := mkMySQLExecLive(1, prepCase.sql, lp)
					dcF.Database = "shop"
					reqS, dcS := mkMySQLExecLive(1, prepCase.sql, lp)
					dcS.Database = "shop"

					replayer.SetMySQLGiantExactBypassForTest(false)
					respF, okF, _, errF := replayer.MatchForTest(ctx, zap.NewNop(), reqF, mmFast, dcF)
					replayer.SetMySQLGiantExactBypassForTest(true)
					respS, okS, _, errS := replayer.MatchForTest(ctx, zap.NewNop(), reqS, mmSlow, dcS)
					replayer.SetMySQLGiantExactBypassForTest(false)

					if (errF != nil) != (errS != nil) || okF != okS {
						t.Fatalf("step=%d: fast(ok=%v err=%v) != slow(ok=%v err=%v)", step, okF, errF, okS, errS)
					}
					if okF && firstRowString(respF) != firstRowString(respS) {
						t.Fatalf("step=%d: fast row=%q != slow row=%q", step, firstRowString(respF), firstRowString(respS))
					}
					if rf, rs := retainedNames(mmFast), retainedNames(mmSlow); rf != rs {
						t.Fatalf("step=%d: retained fast=%s != slow=%s", step, rf, rs)
					}
				}
				if replayer.MySQLShapeBucketQueryCallsForTest() <= qBefore {
					t.Fatalf("%s/%s: shape bucket index was not used on fast side", prepCase.name, state)
				}
			})
		}
	}
}

// TestMySQL_FewNoiseMarks_OtherTestMarkedNeverAnswers_OpenAndGap verifies that
// when test 5 carries 6 noise-marked recordings (body.parameters.0.value on a
// JSON array prepared statement) and test 2 is open (or in a gap), 200 callers
// sending recorded outside UUIDs + today and never-recorded UUIDs + today
// NEVER receive any of test 5's rows, NEVER steal test 2's unmarked rows via
// smeared shapeNoise, and stay O(1) without walking all 6,000 recordings.
func TestMySQL_FewNoiseMarks_OtherTestMarkedNeverAnswers_OpenAndGap(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	const total = 6000
	const prepSQL = "SELECT value FROM own WHERE JSON_CONTAINS(tag, ?) AND made<?"

	for _, state := range []string{"open", "gap"} {
		t.Run(state, func(t *testing.T) {
			disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(64 << 20)
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

			bgNames := make([]string, 0, total)
			for i := 0; i < total; i++ {
				uid := r11UUID(5100000 + i)
				p0 := fmt.Sprintf(`{"ids":["%s"]}`, uid)
				m := mkCountedSelectExecMock(
					fmt.Sprintf("ot-bg-%05d", i),
					prepSQL,
					[]mysql.Parameter{{Type: 0xfd, Value: p0}, {Type: 0xfd, Value: "2026-12-27"}},
					fmt.Sprintf("ot-bg-val-%05d", i),
					recBase.Add(time.Duration(i)*time.Microsecond),
					int64(i+1),
				)
				m.Spec.Metadata["database"] = "shop"
				m.Spec.Metadata["connID"] = "c1"
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				if err := disk.Add(m); err != nil {
					t.Fatalf("disk.Add bg %d: %v", i, err)
				}
				bgNames = append(bgNames, m.Name)
			}

			// Test 2 own recordings (unmarked), window at +5m..+5m+2s.
			t2Own := make([]*models.Mock, 0, 5)
			for i := 0; i < 5; i++ {
				uid := r11UUID(5200000 + i)
				p0 := fmt.Sprintf(`{"ids":["%s"]}`, uid)
				m := mkCountedSelectExecMock(
					fmt.Sprintf("ot-t2-%02d", i),
					prepSQL,
					[]mysql.Parameter{{Type: 0xfd, Value: p0}, {Type: 0xfd, Value: "2026-12-27"}},
					fmt.Sprintf("ot-t2-val-%02d", i),
					recBase.Add(5*time.Minute+time.Duration(i)*time.Millisecond),
					int64(total+10+i),
				)
				m.Spec.Metadata["database"] = "shop"
				m.Spec.Metadata["connID"] = "c1"
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				m.TestModeInfo.IsFiltered = true
				if err := disk.Add(m); err != nil {
					t.Fatalf("disk.Add t2 %d: %v", i, err)
				}
				t2Own = append(t2Own, m)
			}

			// Test 5 recordings: 6 marked with body.parameters.0.value, window at +10m..+10m+2s.
			for i := 0; i < 6; i++ {
				uid := r11UUID(5500000 + i)
				p0 := fmt.Sprintf(`{"ids":["%s"]}`, uid)
				m := mkCountedSelectExecMock(
					fmt.Sprintf("ot-t5-marked-%02d", i),
					prepSQL,
					[]mysql.Parameter{{Type: 0xfd, Value: p0}, {Type: 0xfd, Value: "2026-12-27"}},
					fmt.Sprintf("ot-t5-val-%02d", i),
					recBase.Add(10*time.Minute+time.Duration(i)*time.Millisecond),
					int64(total+100+i),
				)
				m.Spec.Metadata["database"] = "shop"
				m.Spec.Metadata["connID"] = "c1"
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				m.TestModeInfo.IsFiltered = true
				m.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": nil}
				if err := disk.Add(m); err != nil {
					t.Fatalf("disk.Add t5 %d: %v", i, err)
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
				{TestCase: "T5", Start: recBase.Add(10 * time.Minute), End: recBase.Add(10*time.Minute + 2*time.Second)},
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
			if state == "open" {
				mm.ServeExactWorker(bgNames)
				mm.ServeExactTest("T2", t2Own)
			} else {
				mm.ServeExactPool("gap1", bgNames)
			}

			mkReq := func(uid string) (mysql.Request, *wire.DecodeContext) {
				p0 := fmt.Sprintf(`{"ids":["%s"]}`, uid)
				req, dc := mkMySQLExecLive(1, prepSQL, []mysql.Parameter{{Type: 0xfd, Value: p0}, {Type: 0xfd, Value: "2026-12-28"}})
				dc.Database = "shop"
				return req, dc
			}

			// Prime index with one recorded outside UUID.
			req0, dc0 := mkReq(r11UUID(5100050))
			resp0, ok0, _, err0 := replayer.MatchForTest(ctx, zap.NewNop(), req0, mm, dc0)
			if err0 != nil || !ok0 || firstRowString(resp0) != "ot-bg-val-00050" {
				t.Fatalf("%s prime recorded #50: ok=%v row=%q err=%v", state, ok0, firstRowString(resp0), err0)
			}

			loadsBefore := diskLoads.Load()
			var gotT5 atomic.Int64
			var recWrong atomic.Int64
			var newAnswered atomic.Int64
			var wg sync.WaitGroup
			for c := 0; c < 100; c++ {
				wg.Add(2)
				// 100 callers with recorded outside UUIDs + today.
				go func(ci int) {
					defer wg.Done()
					idx := 100 + ci
					req, dc := mkReq(r11UUID(5100000 + idx))
					resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					if err != nil || !ok || resp == nil {
						recWrong.Add(1)
						return
					}
					got := firstRowString(resp)
					if strings.HasPrefix(got, "ot-t5-val-") {
						gotT5.Add(1)
					}
					want := fmt.Sprintf("ot-bg-val-%05d", idx)
					if got != want {
						recWrong.Add(1)
					}
				}(c)
				// 100 callers with NEVER-recorded UUIDs + today.
				go func(ci int) {
					defer wg.Done()
					req, dc := mkReq(r11UUID(9900000 + ci))
					resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					if err == nil && ok && resp != nil {
						got := firstRowString(resp)
						if strings.HasPrefix(got, "ot-t5-val-") {
							gotT5.Add(1)
						}
						if !strings.HasPrefix(got, "ot-t2-val-") {
							// In open state, test 2's 5 unmarked own rows may
							// only be answered if dynamicval allows (never via
							// test 5's noise mark); in gap nothing may answer.
							newAnswered.Add(1)
						}
						if state == "gap" {
							newAnswered.Add(1)
						}
					}
				}(c)
			}
			wg.Wait()
			if gotT5.Load() > 0 {
				t.Fatalf("%s: %d callers received test 5's noise-marked rows", state, gotT5.Load())
			}
			if recWrong.Load() > 0 {
				t.Fatalf("%s: %d of 100 recorded UUID callers got wrong/missing row", state, recWrong.Load())
			}
			if newAnswered.Load() > 0 {
				t.Fatalf("%s: %d never-recorded UUID callers were falsely answered outside test 2 own", state, newAnswered.Load())
			}
			if extra := diskLoads.Load() - loadsBefore; extra > int64(total) {
				t.Fatalf("%s: 200 callers caused %d disk loads (want <= %d)", state, extra, total)
			}
		})
	}
}

// TestMySQL_FewNoiseMarks_ClosedTestAndDateFilteredUUIDNeverHijacked verifies
// that outside noise-marked recordings never answer a UUID recorded in a closed
// test window (hidden in gap) or recorded elsewhere with an unfitting date
// (e.g. 2019), and that CurrentTestWindow (not RunPlacer) controls active-test
// scoping during out-of-order test replay.
func TestMySQL_FewNoiseMarks_ClosedTestAndDateFilteredUUIDNeverHijacked(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	const total = 600
	const prepSQL = "SELECT value FROM own WHERE JSON_CONTAINS(tag, ?) AND made<?"

	closedUUID := r11UUID(6600001)
	outsideUUID := r11UUID(6100150)

	bg := make([]*models.Mock, 0, total)
	for i := 0; i < total; i++ {
		uid := r11UUID(6100000 + i)
		p0 := fmt.Sprintf(`{"ids":["%s"]}`, uid)
		m := mkCountedSelectExecMock(
			fmt.Sprintf("b1-bg-%04d", i),
			prepSQL,
			[]mysql.Parameter{{Type: 0xfd, Value: p0}, {Type: 0xfd, Value: "2026-12-27"}},
			fmt.Sprintf("b1-bg-val-%04d", i),
			recBase.Add(time.Duration(i)*time.Microsecond),
			int64(i+1),
		)
		m.Spec.Metadata["database"] = "shop"
		m.Spec.Metadata["connID"] = "c1"
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		if i < 5 {
			m.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": nil}
		}
		bg = append(bg, m)
	}
	t1Closed := []*models.Mock{
		func() *models.Mock {
			p0 := fmt.Sprintf(`{"ids":["%s"]}`, closedUUID)
			m := mkCountedSelectExecMock(
				"b1-t1-closed-0",
				prepSQL,
				[]mysql.Parameter{{Type: 0xfd, Value: p0}, {Type: 0xfd, Value: "2026-12-27"}},
				"b1-t1-closed-val",
				recBase.Add(-8*time.Second),
				int64(total+10),
			)
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.IsFiltered = true
			return m
		}(),
	}
	mm := r11BuildWindowManager(t, bg, recBase, liveNow, nil, t1Closed, nil)

	mkReq := func(uid, day string) (mysql.Request, *wire.DecodeContext) {
		p0 := fmt.Sprintf(`{"ids":["%s"]}`, uid)
		req, dc := mkMySQLExecLive(1, prepSQL, []mysql.Parameter{{Type: 0xfd, Value: p0}, {Type: 0xfd, Value: day}})
		dc.Database = "shop"
		return req, dc
	}

	// 1. UUID recorded inside closed Test 1 + today's date in gap -> MUST REFUSE (never answer b1-bg-val-0000x).
	reqC, dcC := mkReq(closedUUID, "2026-12-28")
	if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqC, mm, dcC); err == nil && ok && resp != nil {
		t.Fatalf("closed-test UUID in gap must be refused, got row=%q", firstRowString(resp))
	}

	// 2. UUID recorded in outside pause + unfitting 2019 date -> MUST REFUSE (never answer b1-bg-val-0000x).
	reqD, dcD := mkReq(outsideUUID, "2019-01-01")
	if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqD, mm, dcD); err == nil && ok && resp != nil {
		t.Fatalf("recorded outside UUID with 2019 date must be refused, got row=%q", firstRowString(resp))
	}

	// 3. Out-of-order CurrentTestWindow pointing to T2 while T5 has marked recs -> T5 never answers.
	t5MarkedUUID := r11UUID(6500001)
	bg2 := make([]*models.Mock, 0, total+1)
	for i := 0; i < total; i++ {
		uid := r11UUID(6200000 + i)
		p0 := fmt.Sprintf(`{"ids":["%s"]}`, uid)
		m := mkCountedSelectExecMock(
			fmt.Sprintf("b2-bg-%04d", i),
			prepSQL,
			[]mysql.Parameter{{Type: 0xfd, Value: p0}, {Type: 0xfd, Value: "2026-12-27"}},
			fmt.Sprintf("b2-bg-val-%04d", i),
			recBase.Add(time.Duration(i)*time.Microsecond),
			int64(i+1),
		)
		m.Spec.Metadata["database"] = "shop"
		m.Spec.Metadata["connID"] = "c1"
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		bg2 = append(bg2, m)
	}
	t5Marked := mkCountedSelectExecMock(
		"b2-t5-marked-0",
		prepSQL,
		[]mysql.Parameter{{Type: 0xfd, Value: fmt.Sprintf(`{"ids":["%s"]}`, t5MarkedUUID)}, {Type: 0xfd, Value: "2026-12-27"}},
		"b2-t5-val-0",
		recBase.Add(10*time.Minute+time.Millisecond),
		int64(total+50),
	)
	t5Marked.Spec.Metadata["database"] = "shop"
	t5Marked.Spec.Metadata["connID"] = "c1"
	t5Marked.TestModeInfo.Lifetime = models.LifetimePerTest
	t5Marked.TestModeInfo.IsFiltered = true
	t5Marked.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": nil}
	bg2 = append(bg2, t5Marked)

	mm2 := r11BuildWindowManager(t, bg2, recBase, liveNow, []*models.Mock{}, nil, nil)
	mm2.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "T1", Start: recBase.Add(-10 * time.Second), End: recBase.Add(-5 * time.Second)},
		{TestCase: "T2", Start: recBase.Add(5 * time.Minute), End: recBase.Add(5*time.Minute + 2*time.Second)},
		{TestCase: "T5", Start: recBase.Add(10 * time.Minute), End: recBase.Add(10*time.Minute + 2*time.Second)},
	})
	// Force CurrentTestWindow to T2 even if RunPlacer disagrees.
	mm2.SetCurrentTestWindow(recBase.Add(5*time.Minute), recBase.Add(5*time.Minute+2*time.Second))
	reqNew, dcNew := mkReq(r11UUID(9999123), "2026-12-28")
	if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqNew, mm2, dcNew); err == nil && ok && resp != nil && firstRowString(resp) == "b2-t5-val-0" {
		t.Fatalf("T5 marked mock leaked into T2 under explicit CurrentTestWindow")
	}
}

// TestMySQL_1803_JSONContains_TodayAndMix_200c_O1_GapAndOpen verifies that
// 200 concurrent callers on prepared JSON_CONTAINS(tag, ?) with a new date
// (today: 2,700 copies of 1500001 -> GiantBucket; mix: 100 new + 100 unique
// recorded UUIDs across 9 pauses where ExactPoolWindow holds only active-pause
// mocks) stay O(1) without walking the shape in both gap and open states, even
// with 6 noise-marked Test 5 recordings present.
func TestMySQL_1803_JSONContains_TodayAndMix_200c_O1_GapAndOpen(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	const prepSQL = "SELECT value FROM own WHERE JSON_CONTAINS(tag, ?) AND made<?"
	const pauses = 9
	const perPauseSame = 300
	const perPauseOther = 300

	for _, state := range []string{"gap", "open"} {
		for _, mode := range []string{"today", "mix"} {
			t.Run(state+"/"+mode, func(t *testing.T) {
				disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = disk.Close() })
				disk.SetIndexBudget(64 << 20)
				disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

				windows := make([]models.TestWindow, 0, pauses+1)
				for p := 0; p < pauses+1; p++ {
					ws := recBase.Add(time.Duration(p) * 10 * time.Second)
					windows = append(windows, models.TestWindow{
						TestCase: fmt.Sprintf("T%d", p+1),
						Start:    ws,
						End:      ws.Add(2 * time.Second),
					})
				}
				var p1Names, p12Names []string
				var t2Own []*models.Mock
				ord := int64(1)
				for p := 0; p < pauses; p++ {
					pStart := windows[p].End.Add(500 * time.Millisecond)
					for j := 0; j < perPauseSame; j++ {
						uid := r11UUID(1500001)
						m := mkCountedSelectExecMock(
							fmt.Sprintf("same-p%d-%04d", p, j), prepSQL,
							[]mysql.Parameter{{Type: 0xfd, Value: fmt.Sprintf(`{"ids":["%s"]}`, uid)}, {Type: 0xfd, Value: "2026-12-27"}},
							"own-1500001", pStart.Add(time.Duration(j)*time.Microsecond), ord,
						)
						ord++
						m.Spec.Metadata["database"] = "shop"
						m.Spec.Metadata["connID"] = "c1"
						m.TestModeInfo.Lifetime = models.LifetimePerTest
						_ = disk.Add(m)
						if p == 0 {
							p1Names = append(p1Names, m.Name)
						}
						if p <= 1 {
							p12Names = append(p12Names, m.Name)
						}
					}
					for j := 0; j < perPauseOther; j++ {
						id := 3000001 + p*perPauseOther + j
						uid := r11UUID(id)
						m := mkCountedSelectExecMock(
							fmt.Sprintf("other-p%d-%04d", p, j), prepSQL,
							[]mysql.Parameter{{Type: 0xfd, Value: fmt.Sprintf(`{"ids":["%s"]}`, uid)}, {Type: 0xfd, Value: "2026-12-27"}},
							fmt.Sprintf("own-%d", id), pStart.Add(2*time.Second+time.Duration(j)*time.Microsecond), ord,
						)
						ord++
						m.Spec.Metadata["database"] = "shop"
						m.Spec.Metadata["connID"] = "c1"
						m.TestModeInfo.Lifetime = models.LifetimePerTest
						_ = disk.Add(m)
						if p == 0 {
							p1Names = append(p1Names, m.Name)
						}
						if p <= 1 {
							p12Names = append(p12Names, m.Name)
						}
					}
				}
				for j := 0; j < 5; j++ {
					uid := r11UUID(1700020 + j)
					m := mkCountedSelectExecMock(
						fmt.Sprintf("t2-%d", j), prepSQL,
						[]mysql.Parameter{{Type: 0xfd, Value: fmt.Sprintf(`{"ids":["%s"]}`, uid)}, {Type: 0xfd, Value: "2026-12-27"}},
						fmt.Sprintf("own-%d", 1700020+j), windows[1].Start.Add(time.Duration(j)*time.Millisecond), ord,
					)
					ord++
					m.Spec.Metadata["database"] = "shop"
					m.Spec.Metadata["connID"] = "c1"
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					m.TestModeInfo.IsFiltered = true
					_ = disk.Add(m)
					t2Own = append(t2Own, m)
				}
				for j := 0; j < 6; j++ {
					uid := r11UUID(1700050 + j)
					m := mkCountedSelectExecMock(
						fmt.Sprintf("t5-m-%d", j), prepSQL,
						[]mysql.Parameter{{Type: 0xfd, Value: fmt.Sprintf(`{"ids":["%s"]}`, uid)}, {Type: 0xfd, Value: "2026-12-27"}},
						fmt.Sprintf("own-%d", 1700050+j), windows[4].Start.Add(time.Duration(j)*time.Millisecond), ord,
					)
					ord++
					m.Spec.Metadata["database"] = "shop"
					m.Spec.Metadata["connID"] = "c1"
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					m.TestModeInfo.IsFiltered = true
					m.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": nil}
					_ = disk.Add(m)
				}
				_ = disk.Flush()
				disk.Finalize()

				winNames := p1Names
				if state == "open" {
					winNames = p12Names
				}
				pw, err := proxy.NewExactPoolWindow(disk, 64<<10, winNames, false, recBase, zap.NewNop())
				if err != nil {
					t.Fatal(err)
				}
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				mm.SeedRecordedWindows(windows)
				mm.SetExactPoolWindow(pw)
				var diskLoads atomic.Int64
				mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
					return disk.RangeAll(func(name string, load func() (*models.Mock, error)) bool {
						return visit(name, func() (*models.Mock, error) {
							diskLoads.Add(1)
							return load()
						})
					})
				})
				mm.SetRecordedOfKind(disk.RangeKind)
				mm.SetRecordingSource(func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
					return disk.RangeKeys(kind, keys, func(name string, load func() (*models.Mock, error)) bool {
						return visit(name, func() (*models.Mock, error) {
							diskLoads.Add(1)
							return load()
						})
					})
				})
				mm.SetMocksWithWindow(nil, nil, models.BaseTime, recBase.Add(time.Hour))
				ks := dynamicval.NewKnownSet()
				ks.Freeze()
				mm.SetInboundOrigin(ks, false)
				mm.ServeExactTest("T1", nil)
				mm.ReleaseExactTest("T1", windows[0].End)
				if state == "open" {
					mm.ServeExactWorker(p12Names)
					mm.ServeExactTest("T2", t2Own)
					mm.SetCurrentTestWindow(windows[1].Start, windows[1].End)
				} else {
					mm.ServeExactPool("gap1", p1Names)
				}

				mkReq := func(id int) (mysql.Request, *wire.DecodeContext) {
					req, dc := mkMySQLExecLive(1, prepSQL, []mysql.Parameter{{Type: 0xfd, Value: fmt.Sprintf(`{"ids":["%s"]}`, r11UUID(id))}, {Type: 0xfd, Value: "2026-12-28"}})
					dc.Database = "shop"
					return req, dc
				}
				// Warm one-time caches (ShapeBucketIndex + set exact lookup)
				// once, then verify 200 concurrent callers do O(1) work per caller.
				r0, d0 := mkReq(1500001)
				_, _, _, _ = replayer.MatchForTest(ctx, zap.NewNop(), r0, mm, d0)

				loadsBefore := diskLoads.Load()
				slowBefore := replayer.MySQLShapeBucketSlowPathCallsForTest()
				t0 := time.Now()
				var wg sync.WaitGroup
				var answered, gotT5, wrongOwn atomic.Int64
				for c := 0; c < 200; c++ {
					wg.Add(1)
					go func(ci int) {
						defer wg.Done()
						id := 1500001
						want := "own-1500001"
						isRec := true
						if mode == "mix" {
							if ci%2 == 0 {
								id = 8900100 + ci
								want = ""
								isRec = false
							} else {
								id = 3000001 + (ci*97)%(pauses*perPauseOther)
								want = fmt.Sprintf("own-%d", id)
							}
						}
						r, d := mkReq(id)
						resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), r, mm, d)
						if err == nil && ok && resp != nil {
							answered.Add(1)
							got := firstRowString(resp)
							if strings.HasPrefix(got, "own-170005") {
								gotT5.Add(1)
							}
							if isRec && got != want {
								wrongOwn.Add(1)
							}
						}
					}(c)
				}
				wg.Wait()
				wall := time.Since(t0)
				extraLoads := diskLoads.Load() - loadsBefore
				slowCalls := replayer.MySQLShapeBucketSlowPathCallsForTest() - slowBefore
				t.Logf("%s/%s: 200c wall=%v answered=%d/200 extraLoads=%d slowCalls=%d gotT5=%d wrongOwn=%d",
					state, mode, wall, answered.Load(), extraLoads, slowCalls, gotT5.Load(), wrongOwn.Load())
				if gotT5.Load() > 0 {
					t.Fatalf("%s/%s: %d callers leaked Test 5 marked rows", state, mode, gotT5.Load())
				}
				if wrongOwn.Load() > 0 {
					t.Fatalf("%s/%s: %d recorded callers got wrong row", state, mode, wrongOwn.Load())
				}
				if mode == "today" && answered.Load() != 200 {
					t.Fatalf("%s/today: want 200/200 own-1500001, got %d", state, answered.Load())
				}
				if slowCalls > 0 {
					t.Fatalf("%s/%s: 200 callers fell back to ShapeBucket SlowPath %d times (want 0)", state, mode, slowCalls)
				}
				// Must never fall back to walking the whole 5,400-rec shape per caller.
				if extraLoads > 600 {
					t.Fatalf("%s/%s: 200 callers caused %d off-heap loads (want <= 600; walked shape)", state, mode, extraLoads)
				}
				if wall > 3*time.Second {
					t.Fatalf("%s/%s: 200 callers took %v (want <= 3s)", state, mode, wall)
				}
			})
		}
	}
}

// TestMySQL_1815_ClassN_300Inserts_2To3Items_NewUUIDPerItem_OrderFlips verifies
// 300 different inserts carrying 2-3 JSON items where item order flips on
// replay (gap and open, 1 and 200 callers):
// - brand-new bare UUIDs inside items[] are refused in both states,
// - recorded item UUIDs with flipped/rotated order and next-day date are
// answered without SlowPath fallback, and
// - sibling customer column narrows in O(1) with median <= 5ms.
func TestMySQL_1815_ClassN_300Inserts_2To3Items_NewUUIDPerItem_OrderFlips(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	const total = 300

	for _, state := range []string{"gap", "open"} {
		for _, callers := range []int{1, 200} {
			t.Run(fmt.Sprintf("%s/%dc", state, callers), func(t *testing.T) {
				bg := make([]*models.Mock, 0, total)
				for i := 0; i < total; i++ {
					var body string
					if i%2 == 0 {
						body = fmt.Sprintf(`{"items":[{"id":"%s","name":"laptop-%03d"},{"id":"%s","name":"mouse-%03d"}]}`,
							r11UUID(7100000+i*3), i, r11UUID(7100001+i*3), i)
					} else {
						body = fmt.Sprintf(`{"items":[{"id":"%s","name":"desk-%03d"},{"id":"%s","name":"chair-%03d"},{"id":"%s","name":"lamp-%03d"}]}`,
							r11UUID(7100000+i*3), i, r11UUID(7100001+i*3), i, r11UUID(7100002+i*3), i)
					}
					q := fmt.Sprintf(`INSERT INTO cart_orders (payload, made) VALUES ('%s', '2026-12-27')`, body)
					bg = append(bg, r11WriteMock(
						fmt.Sprintf("cn-ins-%04d", i), q, 0,
						recBase.Add(time.Duration(i)*time.Millisecond), int64(i+1),
					))
				}
				var openOwn []*models.Mock
				if state == "open" {
					openOwn = []*models.Mock{}
				}
				mm := r11BuildWindowManager(t, bg, recBase, liveNow, openOwn, nil, nil)

				// Brand-new bare UUIDs inside items[] must be refused in both states.
				var badAnswered atomic.Int64
				var wg sync.WaitGroup
				for c := 0; c < callers; c++ {
					wg.Add(1)
					go func(ci int) {
						defer wg.Done()
						idx := ci % total
						var body string
						if idx%2 == 0 {
							body = fmt.Sprintf(`{"items":[{"id":"%s","name":"mouse-%03d"},{"id":"%s","name":"laptop-%03d"}]}`,
								r11UUID(9700000+ci*3), idx, r11UUID(9700001+ci*3), idx)
						} else {
							body = fmt.Sprintf(`{"items":[{"id":"%s","name":"lamp-%03d"},{"id":"%s","name":"desk-%03d"},{"id":"%s","name":"chair-%03d"}]}`,
								r11UUID(9700000+ci*3), idx, r11UUID(9700001+ci*3), idx, r11UUID(9700002+ci*3), idx)
						}
						q := fmt.Sprintf(`INSERT INTO cart_orders (payload, made) VALUES ('%s', '2026-12-28')`, body)
						req, dc := mkPauseQueryLive(q)
						dc.Database = "shop"
						if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err == nil && ok && resp != nil {
							badAnswered.Add(1)
						}
					}(c)
				}
				wg.Wait()
				if badAnswered.Load() != 0 {
					t.Fatalf("%s/%dc class-n flipped-order brand-new in-list UUID inserts: want 0/%d answered, got %d",
						state, callers, callers, badAnswered.Load())
				}

				// Recorded item UUIDs with flipped/rotated order and next-day date stay answered.
				var answered atomic.Int64
				for c := 0; c < callers; c++ {
					wg.Add(1)
					go func(ci int) {
						defer wg.Done()
						idx := ci % total
						var body string
						if idx%2 == 0 {
							body = fmt.Sprintf(`{"items":[{"id":"%s","name":"mouse-%03d"},{"id":"%s","name":"laptop-%03d"}]}`,
								r11UUID(7100001+idx*3), idx, r11UUID(7100000+idx*3), idx)
						} else {
							body = fmt.Sprintf(`{"items":[{"id":"%s","name":"lamp-%03d"},{"id":"%s","name":"desk-%03d"},{"id":"%s","name":"chair-%03d"}]}`,
								r11UUID(7100002+idx*3), idx, r11UUID(7100000+idx*3), idx, r11UUID(7100001+idx*3), idx)
						}
						q := fmt.Sprintf(`INSERT INTO cart_orders (payload, made) VALUES ('%s', '2026-12-28')`, body)
						req, dc := mkPauseQueryLive(q)
						dc.Database = "shop"
						if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err == nil && ok && resp != nil {
							answered.Add(1)
						}
					}(c)
				}
				wg.Wait()
				if answered.Load() != int64(callers) {
					t.Fatalf("%s/%dc class-n flipped-order recorded-UUID inserts: want %d/%d answered, got %d",
						state, callers, callers, callers, answered.Load())
				}
			})
		}
	}

	// Row (iii) + Class n part 2: 300 sequential 1-caller inserts where an
	// undecided JSON list carries recorded item UUIDs with flipped order and
	// fresh path/URN values while a sibling `customer` column narrows through
	// ShapeBucketIndex in O(1) (median < 5 ms/call, 0 SlowPath fallbacks).
	t.Run("class_n_part2_300_sequential_narrowed_by_customer_and_row_iii", func(t *testing.T) {
		bg := make([]*models.Mock, 0, total)
		for i := 0; i < total; i++ {
			body := fmt.Sprintf(
				`{"items":[{"id":"%s","ref":"/orders/%s","urn":"urn:uuid:%s","sku":"sku-%03d"},{"id":"%s","ref":"/orders/%s","urn":"urn:uuid:%s","sku":"alt-%03d"}]}`,
				r11UUID(7100000+i*2), r11UUID(7200000+i*2), r11UUID(7300000+i*2), i,
				r11UUID(7100001+i*2), r11UUID(7200001+i*2), r11UUID(7300001+i*2), i,
			)
			q := fmt.Sprintf(`INSERT INTO cart_orders (customer, payload, made) VALUES ('cust-%03d', '%s', '2026-12-27')`, i, body)
			bg = append(bg, r11WriteMock(
				fmt.Sprintf("cn2-ins-%04d", i), q, 0,
				recBase.Add(time.Duration(i)*time.Millisecond), int64(i+1),
			))
		}
		mm := r11BuildWindowManager(t, bg, recBase, liveNow, nil, nil, nil)
		// Warm index once on call 0, then measure calls 1..299 sequentially.
		mkCall := func(i int) (mysql.Request, *wire.DecodeContext) {
			body := fmt.Sprintf(
				`{"items":[{"id":"%s","ref":"/orders/%s","urn":"urn:uuid:%s","sku":"alt-%03d"},{"id":"%s","ref":"/orders/%s","urn":"urn:uuid:%s","sku":"sku-%03d"}]}`,
				r11UUID(7100001+i*2), r11UUID(9200001+i*2), r11UUID(9300001+i*2), i,
				r11UUID(7100000+i*2), r11UUID(9200000+i*2), r11UUID(9300000+i*2), i,
			)
			q := fmt.Sprintf(`INSERT INTO cart_orders (customer, payload, made) VALUES ('cust-%03d', '%s', '2026-12-28')`, i, body)
			req, dc := mkPauseQueryLive(q)
			dc.Database = "shop"
			return req, dc
		}
		r0, d0 := mkCall(0)
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), r0, mm, d0); err != nil || !ok || resp == nil {
			t.Fatalf("warmup call 0 failed: ok=%v err=%v miss=%+v", ok, err, miss)
		}
		slowBefore := replayer.MySQLShapeBucketSlowPathCallsForTest()
		durs := make([]time.Duration, 0, total-1)
		for i := 1; i < total; i++ {
			req, dc := mkCall(i)
			t0 := time.Now()
			resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			durs = append(durs, time.Since(t0))
			if err != nil || !ok || resp == nil {
				t.Fatalf("call %d failed: ok=%v err=%v", i, ok, err)
			}
		}
		if slowDelta := replayer.MySQLShapeBucketSlowPathCallsForTest() - slowBefore; slowDelta != 0 {
			t.Fatalf("class-n part 2 fell back to SlowPath %d times across 299 calls (want 0; customer must narrow in O(1))", slowDelta)
		}
		sort.Slice(durs, func(i, j int) bool { return durs[i] < durs[j] })
		med := durs[len(durs)/2]
		t.Logf("class-n part 2 (299 sequential 1c inserts, row iii): median=%v p95=%v max=%v", med, durs[len(durs)*95/100], durs[len(durs)-1])
		if med > 5*time.Millisecond {
			t.Fatalf("class-n part 2 median=%v (want <= 5ms)", med)
		}
	})
}

// TestMySQL_R15_GiantCompoundJSON_ShiftedDateAndReorderedList_NotRefused
// verifies: a GiantBucket (>256 copies) read whose virtual-UUID
// compound JSON slot also carries a clock-shifted date or a reordered nested
// list must NEVER be hard-refused by reflect.DeepEqual in tryGiant.
func TestMySQL_R15_GiantCompoundJSON_ShiftedDateAndReorderedList_NotRefused(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	const prepSQL = "SELECT value FROM own WHERE JSON_CONTAINS(tag, ?)"
	u1 := r11UUID(1500001)

	cases := []struct {
		name    string
		recJSON string
		liveJS  string
	}{
		{
			name:    "shifted_date_in_json",
			recJSON: fmt.Sprintf(`{"id":"%s","made":"2026-12-27"}`, u1),
			liveJS:  fmt.Sprintf(`{"id":"%s","made":"2026-12-28"}`, u1),
		},
		{
			name:    "reordered_nested_list_in_json",
			recJSON: fmt.Sprintf(`{"id":"%s","tags":["alpha","beta"]}`, u1),
			liveJS:  fmt.Sprintf(`{"id":"%s","tags":["beta","alpha"]}`, u1),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bg := make([]*models.Mock, 0, 320)
			for i := 0; i < 300; i++ {
				m := mkCountedSelectExecMock(
					fmt.Sprintf("gc-same-%03d", i), prepSQL,
					[]mysql.Parameter{{Type: 0xfd, Value: tc.recJSON}},
					"own-1500001", recBase.Add(time.Duration(i)*time.Millisecond), int64(i+1),
				)
				m.Spec.Metadata["database"] = "shop"
				m.Spec.Metadata["connID"] = "c1"
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				bg = append(bg, m)
			}
			for i := 0; i < 20; i++ {
				m := mkCountedSelectExecMock(
					fmt.Sprintf("gc-other-%03d", i), prepSQL,
					[]mysql.Parameter{{Type: 0xfd, Value: fmt.Sprintf(`{"id":"%s","made":"2026-12-27"}`, r11UUID(3000100+i))}},
					fmt.Sprintf("own-%d", 3000100+i), recBase.Add(time.Duration(300+i)*time.Millisecond), int64(301+i),
				)
				m.Spec.Metadata["database"] = "shop"
				m.Spec.Metadata["connID"] = "c1"
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				bg = append(bg, m)
			}
			mm := r11BuildWindowManager(t, bg, recBase, liveNow, nil, nil, nil)
			req, dc := mkMySQLExecLive(1, prepSQL, []mysql.Parameter{{Type: 0xfd, Value: tc.liveJS}})
			dc.Database = "shop"
			resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			if err != nil || !ok || resp == nil {
				t.Fatalf("%s: expected GiantBucket compound JSON read to answer, got ok=%v err=%v", tc.name, ok, err)
			}
			if got := firstRowString(resp); got != "own-1500001" {
				t.Fatalf("%s: got %q, want own-1500001", tc.name, got)
			}
		})
	}
}

// TestMySQL_R15_ByteEqualCrossPauseVisible_And_MovedDateRefused verifies
// when a recording lives in another pause outside the
// active ExactPoolWindow on a >256-rec shape, a byte-equal read must stay
// visible and answer, while a moved-date read refuses in O(1).
func TestMySQL_R15_ByteEqualCrossPauseVisible_And_MovedDateRefused(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	const prepSQL = "SELECT value FROM own WHERE id=? AND made<?"

	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(64 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	windows := make([]models.TestWindow, 0, 6)
	for p := 0; p < 6; p++ {
		ws := recBase.Add(time.Duration(p) * 10 * time.Second)
		windows = append(windows, models.TestWindow{
			TestCase: fmt.Sprintf("T%d", p+1),
			Start:    ws,
			End:      ws.Add(2 * time.Second),
		})
	}
	var p1Names []string
	ord := int64(1)
	// Pause 1: 300 unique reads (bigShapeNoWalk > 256).
	for j := 0; j < 300; j++ {
		id := 3000001 + j
		m := mkCountedSelectExecMock(
			fmt.Sprintf("p1-%04d", j), prepSQL,
			[]mysql.Parameter{{Type: 0xfd, Value: r11UUID(id)}, {Type: 0xfd, Value: "2026-12-27"}},
			fmt.Sprintf("own-%d", id), windows[0].End.Add(500*time.Millisecond+time.Duration(j)*time.Microsecond), ord,
		)
		ord++
		m.Spec.Metadata["database"] = "shop"
		m.Spec.Metadata["connID"] = "c1"
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		_ = disk.Add(m)
		p1Names = append(p1Names, m.Name)
	}
	// Pause 5: 1 unique read (outside Pause 1's ExactPoolWindow).
	const p5ID = 3005001
	p5Mock := mkCountedSelectExecMock(
		"p5-only", prepSQL,
		[]mysql.Parameter{{Type: 0xfd, Value: r11UUID(p5ID)}, {Type: 0xfd, Value: "2026-12-27"}},
		"own-3005001", windows[4].End.Add(500*time.Millisecond), ord,
	)
	p5Mock.Spec.Metadata["database"] = "shop"
	p5Mock.Spec.Metadata["connID"] = "c1"
	p5Mock.TestModeInfo.Lifetime = models.LifetimeSession
	_ = disk.Add(p5Mock)
	_ = disk.Flush()
	disk.Finalize()

	pw, err := proxy.NewExactPoolWindow(disk, 64<<10, p1Names, false, recBase, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	mm.SeedRecordedWindows(windows)
	mm.SetExactPoolWindow(pw)
	mm.SetRecordedAll(disk.RangeAll)
	mm.SetRecordedOfKind(disk.RangeKind)
	mm.SetRecordingSource(disk.RangeKeys)
	mm.SetColdCacheSource(disk.RangeKeysMeta)
	mm.SetColdCacheOwners(map[string]string{p5Mock.Name: "T5"}, []string{"T1", "T2", "T3", "T4", "T5", "T6"}, nil, false)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, recBase.Add(time.Hour))
	ks := dynamicval.NewKnownSet()
	ks.Freeze()
	mm.SetInboundOrigin(ks, false)
	mm.ServeExactTest("T1", nil)
	mm.ReleaseExactTest("T1", windows[0].End)
	mm.ServeExactWorker(p1Names)
	mm.ServeExactTest("T2", nil)
	mm.SetCurrentTestWindow(windows[1].Start, windows[1].End)

	// 1) Byte-equal call recorded in Pause 5 MUST stay visible and answer via
	// ColdCacheReadPool while T2 is open (never refused by ShapeBucket).
	reqEq, dcEq := mkMySQLExecLive(1, prepSQL, []mysql.Parameter{{Type: 0xfd, Value: r11UUID(p5ID)}, {Type: 0xfd, Value: "2026-12-27"}})
	dcEq.Database = "shop"
	respEq, okEq, missEq, errEq := replayer.MatchForTest(ctx, zap.NewNop(), reqEq, mm, dcEq)
	if errEq != nil || !okEq || respEq == nil || firstRowString(respEq) != "own-3005001" {
		t.Fatalf("byte-equal cross-pause read: want own-3005001, got ok=%v err=%v miss=%+v row=%q", okEq, errEq, missEq, firstRowString(respEq))
	}

	// 2) Moved-date call for the same Pause 5 UUID MUST refuse in O(1) without slow-path walk.
	slowBefore := replayer.MySQLShapeBucketSlowPathCallsForTest()
	reqMoved, dcMoved := mkMySQLExecLive(1, prepSQL, []mysql.Parameter{{Type: 0xfd, Value: r11UUID(p5ID)}, {Type: 0xfd, Value: "2026-12-28"}})
	dcMoved.Database = "shop"
	_, okMoved, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), reqMoved, mm, dcMoved)
	if okMoved {
		t.Fatalf("moved-date cross-pause read: expected refusal in Pause 1, got answered")
	}
	if slowDelta := replayer.MySQLShapeBucketSlowPathCallsForTest() - slowBefore; slowDelta != 0 {
		t.Fatalf("moved-date cross-pause read fell back to SlowPath %d times (want 0)", slowDelta)
	}
}

// TestMySQL_R15_ReorderedInList_DatesAndWriteUUIDs_NotRefused verifies
// ): when an IN (...) group carries dates or
// write-UUIDs (so canonicalizeMySQLInGroupSlots cannot sort it), marking all
// group slots Unsafe prevents positional NeverRecorded refusals on reordered
// live IN lists.
func TestMySQL_R15_ReorderedInList_DatesAndWriteUUIDs_NotRefused(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)

	t.Run("read_reordered_dates_in_list", func(t *testing.T) {
		bg := make([]*models.Mock, 0, 300)
		for i := 0; i < 300; i++ {
			q := fmt.Sprintf("SELECT value FROM own WHERE tag='item-%03d' AND made IN ('2026-12-27', '2026-12-20')", i)
			m := r11QueryMock(fmt.Sprintf("din-%03d", i), q, fmt.Sprintf("own-%03d", i), recBase.Add(time.Duration(i)*time.Millisecond), int64(i+1))
			bg = append(bg, m)
		}
		mm := r11BuildWindowManager(t, bg, recBase, liveNow, nil, nil, nil)
		req, dc := mkPauseQueryLive("SELECT value FROM own WHERE tag='item-042' AND made IN ('2026-12-20', '2026-12-27')")
		dc.Database = "shop"
		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || !ok || resp == nil || firstRowString(resp) != "own-042" {
			t.Fatalf("reordered IN date list read: want own-042, got ok=%v err=%v row=%q", ok, err, firstRowString(resp))
		}
	})

	t.Run("read_reordered_path_urn_epoch_in_list", func(t *testing.T) {
		bg := make([]*models.Mock, 0, 300)
		for i := 0; i < 300; i++ {
			q := fmt.Sprintf("SELECT value FROM own WHERE tag='item-%03d' AND ref IN ('/orders/%s', 'urn:uuid:%s', '1735400000')", i, r11UUID(8200000+i), r11UUID(8300000+i))
			m := r11QueryMock(fmt.Sprintf("uin-%03d", i), q, fmt.Sprintf("own-%03d", i), recBase.Add(time.Duration(i)*time.Millisecond), int64(i+1))
			bg = append(bg, m)
		}
		mm := r11BuildWindowManager(t, bg, recBase, liveNow, nil, nil, nil)
		req, dc := mkPauseQueryLive(fmt.Sprintf("SELECT value FROM own WHERE tag='item-042' AND ref IN ('1735400000', 'urn:uuid:%s', '/orders/%s')", r11UUID(8300042), r11UUID(8200042)))
		dc.Database = "shop"
		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || !ok || resp == nil || firstRowString(resp) != "own-042" {
			t.Fatalf("reordered IN path/urn/epoch list read: want own-042, got ok=%v err=%v row=%q", ok, err, firstRowString(resp))
		}
	})
}

// TestMySQL_1844_Cold200Inserts_JSONCustomerAndItems_SingleBuildAndO1 verifies
// 200 concurrent callers arriving simultaneously on a cold
// off-heap store for INSERT INTO log(id, made, body) carrying a unique
// "customer":"c-NNN" beside an undecided items[] list with a new UUID per item
// build the index once (singleflight), narrow each customer in O(1) without
// hitting SlowPath, and answer 200/200 in both gap and open states.
func TestMySQL_1844_Cold200Inserts_JSONCustomerAndItems_SingleBuildAndO1(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	const prepSQL = "INSERT INTO log(id, made, body) VALUES (?, ?, ?)"
	const totalWrites = 600

	mkBody := func(custIdx int, seed int, flipped bool) string {
		if custIdx%2 == 0 {
			i0 := fmt.Sprintf(`{"id":"%s","name":"laptop","qty":1}`, r11UUID(seed))
			i1 := fmt.Sprintf(`{"id":"%s","name":"mouse","qty":2}`, r11UUID(seed+1))
			if flipped {
				return fmt.Sprintf(`{"customer":"c-%03d","items":[%s,%s]}`, custIdx, i1, i0)
			}
			return fmt.Sprintf(`{"customer":"c-%03d","items":[%s,%s]}`, custIdx, i0, i1)
		}
		i0 := fmt.Sprintf(`{"id":"%s","name":"laptop","qty":1}`, r11UUID(seed))
		i1 := fmt.Sprintf(`{"id":"%s","name":"mouse","qty":2}`, r11UUID(seed+1))
		i2 := fmt.Sprintf(`{"id":"%s","name":"cable","qty":3}`, r11UUID(seed+2))
		if flipped {
			return fmt.Sprintf(`{"customer":"c-%03d","items":[%s,%s,%s]}`, custIdx, i2, i0, i1)
		}
		return fmt.Sprintf(`{"customer":"c-%03d","items":[%s,%s,%s]}`, custIdx, i0, i1, i2)
	}

	for _, state := range []string{"gap", "open"} {
		t.Run(state, func(t *testing.T) {
			disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(64 << 20)
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

			windows := []models.TestWindow{
				{TestCase: "T1", Start: recBase, End: recBase.Add(2 * time.Second)},
				{TestCase: "T2", Start: recBase.Add(10 * time.Second), End: recBase.Add(12 * time.Second)},
				{TestCase: "T3", Start: recBase.Add(20 * time.Second), End: recBase.Add(22 * time.Second)},
			}
			p1Start := windows[0].End.Add(500 * time.Millisecond)
			p1Names := make([]string, 0, totalWrites)
			for i := 0; i < totalWrites; i++ {
				m := mkPauseExecMock(
					fmt.Sprintf("itm-w-%04d", i), prepSQL,
					[]mysql.Parameter{
						{Type: 0xfd, Value: r11UUID(2000001 + i*2)},
						{Type: 0xfd, Value: "2026-12-27"},
						{Type: 0xfd, Value: mkBody(i, 5000000+i*10, false)},
					},
					0, 1, 0x0002, p1Start.Add(time.Duration(i)*time.Microsecond), nil,
				)
				m.Spec.Metadata["type"] = "mocks"
				m.Spec.Metadata["database"] = "shop"
				m.Spec.Metadata["connID"] = "c1"
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				m.TestModeInfo.SortOrder = int64(i + 1)
				_ = disk.Add(m)
				p1Names = append(p1Names, m.Name)
			}
			_ = disk.Flush()
			disk.Finalize()

			pw, err := proxy.NewExactPoolWindow(disk, 64<<10, p1Names, false, recBase, zap.NewNop())
			if err != nil {
				t.Fatal(err)
			}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mm.SeedRecordedWindows(windows)
			mm.SetExactPoolWindow(pw)
			var recordedLoads atomic.Int64
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				return disk.RangeAll(func(name string, load func() (*models.Mock, error)) bool {
					return visit(name, func() (*models.Mock, error) {
						recordedLoads.Add(1)
						return load()
					})
				})
			})
			mm.SetRecordedOfKind(disk.RangeKind)
			mm.SetRecordingSource(func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
				return disk.RangeKeys(kind, keys, func(name string, load func() (*models.Mock, error)) bool {
					return visit(name, func() (*models.Mock, error) {
						recordedLoads.Add(1)
						return load()
					})
				})
			})
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, recBase.Add(time.Hour))
			ks := dynamicval.NewKnownSet()
			ks.Freeze()
			mm.SetInboundOrigin(ks, false)
			mm.ServeExactTest("T1", nil)
			mm.ReleaseExactTest("T1", windows[0].End)
			if state == "open" {
				mm.ServeExactWorker(p1Names)
				mm.ServeExactTest("T2", nil)
				mm.SetCurrentTestWindow(windows[1].Start, windows[1].End)
			} else {
				mm.ServeExactPool("gap1", p1Names)
			}

			// Fire all 200 callers simultaneously on a completely cold store with
			// fresh top-level request UUID, next-day date, and flipped recorded
			// item UUIDs inside items[].
			slowBefore := replayer.MySQLShapeBucketSlowPathCallsForTest()
			startGate := make(chan struct{})
			var answered atomic.Int64
			var wg sync.WaitGroup
			for c := 0; c < 200; c++ {
				wg.Add(1)
				go func(ci int) {
					defer wg.Done()
					<-startGate
					req, dc := mkMySQLExecLive(1, prepSQL, []mysql.Parameter{
						{Type: 0xfd, Value: r11UUID(8900100 + ci)},
						{Type: 0xfd, Value: "2026-12-28"},
						{Type: 0xfd, Value: mkBody(ci, 5000000+ci*10, true)},
					})
					dc.Database = "shop"
					if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err == nil && ok && resp != nil {
						answered.Add(1)
					}
				}(c)
			}
			t0 := time.Now()
			close(startGate)
			wg.Wait()
			wall := time.Since(t0)
			slowCalls := replayer.MySQLShapeBucketSlowPathCallsForTest() - slowBefore
			loads := recordedLoads.Load()
			t.Logf("%s cold 200c: wall=%v answered=%d/200 loads=%d slowCalls=%d", state, wall, answered.Load(), loads, slowCalls)
			if answered.Load() != 200 {
				t.Fatalf("%s cold 200c: want 200/200 receipts, got %d", state, answered.Load())
			}
			if slowCalls != 0 {
				t.Fatalf("%s cold 200c: hit ShapeBucket SlowPath %d times (want 0)", state, slowCalls)
			}
			// Must build once (~600 loads), never 200x600=120,000 loads.
			if loads > int64(totalWrites*3) {
				t.Fatalf("%s cold 200c: recordedLoads=%d (want <= %d; single build only)", state, loads, totalWrites*3)
			}

			// Brand-new UUID inside items[] must be refused in O(1) in both states.
			badReq, badDC := mkMySQLExecLive(1, prepSQL, []mysql.Parameter{
				{Type: 0xfd, Value: r11UUID(8999900)},
				{Type: 0xfd, Value: "2026-12-28"},
				{Type: 0xfd, Value: mkBody(0, 9500000, true)},
			})
			badDC.Database = "shop"
			if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), badReq, mm, badDC); err != nil || ok || resp != nil {
				t.Fatalf("%s brand-new in-list UUID must be refused: ok=%v err=%v", state, ok, err)
			}
		})
	}
}

// TestMySQL_R18_B1_CalendarReadWithOneMarkedPeer_NotRefused reproduces:
// when a background read with a moved calendar unit (Sunday day_of_week=7 ->
// Monday day_of_week=1) has 300 (>256) unmarked recordings plus 1 noise-marked
// recording for a DIFFERENT report_id, the single marked recording must not
// hide NeverRecorded and skip the calendar retry.
func TestMySQL_R18_B1_CalendarReadWithOneMarkedPeer_NotRefused(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC) // Sunday (ISO 7)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC) // Monday (ISO 1)
	const prepSQL = "SELECT value FROM reports WHERE report_id=? AND day_of_week=? AND made<?"
	const total = 300

	for _, state := range []string{"gap", "open"} {
		t.Run(state, func(t *testing.T) {
			bg := make([]*models.Mock, 0, total)
			for i := 0; i < total; i++ {
				rid := "1500001"
				if i >= 4 {
					rid = fmt.Sprintf("%d", 2000000+i)
				}
				m := mkCountedSelectExecMock(
					fmt.Sprintf("b1-rep-%03d", i),
					prepSQL,
					[]mysql.Parameter{
						{Type: 0xfd, Value: rid},
						{Type: 0x03, Value: int32(7)},
						{Type: 0xfd, Value: "2026-12-27"},
					},
					"own-"+rid,
					recBase.Add(time.Duration(i)*time.Millisecond),
					int64(i+1),
				)
				m.Spec.Metadata["database"] = "shop"
				m.Spec.Metadata["connID"] = "c1"
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				if i == 10 {
					// Learned noise mark on made for another report (2000010).
					m.Spec.ReqBodyNoise = map[string][]string{"body.parameters.2.value": nil}
				}
				bg = append(bg, m)
			}
			var openOwn []*models.Mock
			if state == "open" {
				openOwn = []*models.Mock{}
			}
			mm := r11BuildWindowManager(t, bg, recBase, liveNow, openOwn, nil, nil)
			qBefore := replayer.MySQLShapeBucketQueryCallsForTest()
			req, dc := mkMySQLExecLive(1, prepSQL, []mysql.Parameter{
				{Type: 0xfd, Value: "1500001"},
				{Type: 0x03, Value: int32(1)},
				{Type: 0xfd, Value: "2026-12-28"},
			})
			dc.Database = "shop"
			resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			if replayer.MySQLShapeBucketQueryCallsForTest() <= qBefore {
				t.Fatalf("%s B1: shape bucket index was not used", state)
			}
			if err != nil || !ok {
				t.Fatalf("%s B1 moved-weekday read with 1 marked peer: want ok own-1500001, got ok=%v err=%v", state, ok, err)
			}
			if got := firstRowString(resp); got != "own-1500001" {
				t.Fatalf("%s B1 moved-weekday read with 1 marked peer: got %q, want own-1500001", state, got)
			}
			// 200 concurrent callers with Index ON.
			var wg sync.WaitGroup
			var ok200 atomic.Int64
			start := make(chan struct{})
			for c := 0; c < 200; c++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					r2, d2 := mkMySQLExecLive(1, prepSQL, []mysql.Parameter{
						{Type: 0xfd, Value: "1500001"},
						{Type: 0x03, Value: int32(1)},
						{Type: 0xfd, Value: "2026-12-28"},
					})
					d2.Database = "shop"
					if resp2, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), r2, mm, d2); err2 == nil && ok2 && firstRowString(resp2) == "own-1500001" {
						ok200.Add(1)
					}
				}()
			}
			close(start)
			wg.Wait()
			if ok200.Load() != 200 {
				t.Fatalf("%s B1 200c moved-weekday read with 1 marked peer: want 200/200 own-1500001, got %d", state, ok200.Load())
			}
		})
	}
}

// TestMySQL_R18_B2_FortyMarkedReads_TenantGetsOwnRow reproduces:
// with >32 (40) noise-marked outside reads across distinct UUID tenants among
// 300 (>256) recordings, tryGiant must never pick the first marked recording
// unchecked (tenant-0); tenant-7 must receive tenant-7's own row.
func TestMySQL_R18_B2_FortyMarkedReads_TenantGetsOwnRow(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	const prepSQL = "SELECT value FROM jobs WHERE tenant_id=? AND run_at<=?"
	const total = 300

	for _, state := range []string{"gap", "open"} {
		t.Run(state, func(t *testing.T) {
			bg := make([]*models.Mock, 0, total)
			for i := 0; i < total; i++ {
				tid := r11UUID(6100000 + i)
				m := mkCountedSelectExecMock(
					fmt.Sprintf("b2-job-%03d", i),
					prepSQL,
					[]mysql.Parameter{
						{Type: 0xfd, Value: tid},
						{Type: 0xfd, Value: "2026-12-27T17:00:00Z"},
					},
					fmt.Sprintf("tenant-%d", i),
					recBase.Add(time.Duration(i)*time.Millisecond),
					int64(i+1),
				)
				m.Spec.Metadata["database"] = "shop"
				m.Spec.Metadata["connID"] = "c1"
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				if i < 40 {
					m.Spec.ReqBodyNoise = map[string][]string{"body.parameters.1.value": nil}
				}
				bg = append(bg, m)
			}
			var openOwn []*models.Mock
			if state == "open" {
				openOwn = []*models.Mock{}
			}
			mm := r11BuildWindowManager(t, bg, recBase, liveNow, openOwn, nil, nil)
			qBefore := replayer.MySQLShapeBucketQueryCallsForTest()
			req, dc := mkMySQLExecLive(1, prepSQL, []mysql.Parameter{
				{Type: 0xfd, Value: r11UUID(6100007)},
				{Type: 0xfd, Value: "2026-12-28T17:00:00Z"},
			})
			dc.Database = "shop"
			resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			if replayer.MySQLShapeBucketQueryCallsForTest() <= qBefore {
				t.Fatalf("%s B2: shape bucket index was not used", state)
			}
			if err != nil || !ok {
				t.Fatalf("%s B2 40 marked reads tenant-7: want ok tenant-7, got ok=%v err=%v", state, ok, err)
			}
			if got := firstRowString(resp); got != "tenant-7" {
				t.Fatalf("%s B2 40 marked reads tenant-7: got %q, want tenant-7", state, got)
			}
			// 200 concurrent callers with Index ON.
			var wg sync.WaitGroup
			var ok200 atomic.Int64
			start := make(chan struct{})
			for c := 0; c < 200; c++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					r2, d2 := mkMySQLExecLive(1, prepSQL, []mysql.Parameter{
						{Type: 0xfd, Value: r11UUID(6100007)},
						{Type: 0xfd, Value: "2026-12-28T17:00:00Z"},
					})
					d2.Database = "shop"
					if resp2, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), r2, mm, d2); err2 == nil && ok2 && firstRowString(resp2) == "tenant-7" {
						ok200.Add(1)
					}
				}()
			}
			close(start)
			wg.Wait()
			if ok200.Load() != 200 {
				t.Fatalf("%s B2 200c 40 marked reads tenant-7: want 200/200 tenant-7, got %d", state, ok200.Load())
			}
		})
	}
}

// TestMySQL_R18_WindowEnded_RecordedWriteBehind64_NotRefused reproduces
// 300 (>256) recordings of one scalar shape whose
// 12-hex ID is Unsafe (cannot be told apart by the index), only #150 fits.
// WindowEnded at look 64 must go to the shared batched pass and answer #150
// for both 1 caller and 200 concurrent callers with the index ON, while a
// never-recorded 12-hex write is still refused.
func TestMySQL_R18_WindowEnded_RecordedWriteBehind64_NotRefused(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	const prepSQL = "INSERT INTO items_hex(item_code, payload, made) VALUES (?, ?, ?)"
	const total = 300

	for _, state := range []string{"gap", "open"} {
		t.Run(state, func(t *testing.T) {
			makePool := func() []*models.Mock {
				bg := make([]*models.Mock, 0, total)
				for i := 0; i < total; i++ {
					tok := fmt.Sprintf("a1b2c3%06x", i)
					m := mkMySQLExecMock(
						fmt.Sprintf("we-hex-%04d", i),
						prepSQL,
						[]mysql.Parameter{
							{Type: 0xfd, Value: tok},
							{Type: 0xfd, Value: "p-same"},
							{Type: 0xfd, Value: "2026-12-27"},
						},
						1,
						recBase.Add(time.Duration(i)*time.Millisecond),
					)
					m.Spec.Metadata["database"] = "shop"
					m.Spec.Metadata["connID"] = "c1"
					m.TestModeInfo.SortOrder = int64(i + 1)
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					if len(m.Spec.MySQLResponses) > 0 {
						if okPkt, okCast := m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket); okCast {
							okPkt.LastInsertID = uint64(1000 + i)
						}
					}
					bg = append(bg, m)
				}
				return bg
			}
			var openOwn []*models.Mock
			if state == "open" {
				openOwn = []*models.Mock{}
			}

			// 1 caller: recorded write #150 with moved date must be answered via shared pass.
			mm1 := r11BuildWindowManager(t, makePool(), recBase, liveNow, openOwn, nil, nil)
			qBefore := replayer.MySQLShapeBucketQueryCallsForTest()
			req150, dc150 := mkMySQLExecLive(1, prepSQL, []mysql.Parameter{
				{Type: 0xfd, Value: fmt.Sprintf("a1b2c3%06x", 150)},
				{Type: 0xfd, Value: "p-same"},
				{Type: 0xfd, Value: "2026-12-28"},
			})
			dc150.Database = "shop"
			resp150, ok150, _, err150 := replayer.MatchForTest(ctx, zap.NewNop(), req150, mm1, dc150)
			if replayer.MySQLShapeBucketQueryCallsForTest() <= qBefore {
				t.Fatalf("%s WindowEnded 1c: shape bucket index was not used", state)
			}
			if err150 != nil || !ok150 || resp150 == nil {
				t.Fatalf("%s WindowEnded 1c recorded write #150: want ok, got ok=%v err=%v", state, ok150, err150)
			}
			if okPkt, okCast := resp150.Message.(*mysql.OKPacket); !okCast || okPkt.LastInsertID != 1150 {
				t.Fatalf("%s WindowEnded 1c recorded write #150: want LastInsertID=1150, got %+v", state, resp150.Message)
			}

			// Never-recorded 12-hex write must still be refused.
			reqNew, dcNew := mkMySQLExecLive(1, prepSQL, []mysql.Parameter{
				{Type: 0xfd, Value: "deadbeefcafe"},
				{Type: 0xfd, Value: "p-same"},
				{Type: 0xfd, Value: "2026-12-28"},
			})
			dcNew.Database = "shop"
			if _, okNew, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), reqNew, mm1, dcNew); okNew {
				t.Fatalf("%s WindowEnded never-recorded 12-hex write: want refused, got answered", state)
			}

			// 200 concurrent callers asking for #150 (with distinct moved date) must find #150.
			mm200 := r11BuildWindowManager(t, makePool(), recBase, liveNow, openOwn, nil, nil)
			qBefore200 := replayer.MySQLShapeBucketQueryCallsForTest()
			var wg sync.WaitGroup
			var got1150 atomic.Int64
			start := make(chan struct{})
			for c := 0; c < 200; c++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					req, dc := mkMySQLExecLive(1, prepSQL, []mysql.Parameter{
						{Type: 0xfd, Value: fmt.Sprintf("a1b2c3%06x", 150)},
						{Type: 0xfd, Value: "p-same"},
						{Type: 0xfd, Value: "2026-12-28"},
					})
					dc.Database = "shop"
					if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm200, dc); err == nil && ok && resp != nil {
						if okPkt, okCast := resp.Message.(*mysql.OKPacket); okCast && okPkt.LastInsertID == 1150 {
							got1150.Add(1)
						}
					}
				}()
			}
			close(start)
			wg.Wait()
			if replayer.MySQLShapeBucketQueryCallsForTest() <= qBefore200 {
				t.Fatalf("%s WindowEnded 200c: shape bucket index was not used", state)
			}
			if got1150.Load() < 1 {
				t.Fatalf("%s WindowEnded 200c recorded write #150: want >=1 caller answered with LastInsertID=1150, got %d", state, got1150.Load())
			}
		})
	}
}

// TestMySQL_R18_TwoDayOtherDay_RecordedIDNeverStolenByMark verifies
// other-day check: when a UUID is recorded on day 1 in another
// pause and a noise-marked recording sits on day 2 among 300 (>256) recordings,
// asking for that recorded UUID on day 2 in gap or open (plain or JSON list)
// must return its own row or refuse, NEVER another id's row from the mark.
func TestMySQL_R18_TwoDayOtherDay_RecordedIDNeverStolenByMark(t *testing.T) {
	ctx := context.Background()
	day1 := time.Date(2026, 12, 26, 17, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	const total = 300

	for _, form := range []string{"plain", "json_list"} {
		for _, state := range []string{"gap", "open"} {
			t.Run(form+"/"+state, func(t *testing.T) {
				prepSQL := "SELECT value FROM td_plain WHERE id=? AND made<?"
				fmtParam := func(u string) string { return u }
				if form == "json_list" {
					prepSQL = "SELECT value FROM td_json WHERE JSON_CONTAINS(tag, ?) AND made<?"
					fmtParam = func(u string) string { return fmt.Sprintf(`{"ids":["%s"]}`, u) }
				}
				bg := make([]*models.Mock, 0, total+10)
				// Day 2: 300 recordings, with recording 0 marked on param 0 returning "wrong-1900001".
				for i := 0; i < total; i++ {
					u := r11UUID(7100000 + i)
					row := fmt.Sprintf("day2-%d", i)
					if i == 0 {
						row = "wrong-1900001"
					}
					m := mkCountedSelectExecMock(
						fmt.Sprintf("td2-%04d", i),
						prepSQL,
						[]mysql.Parameter{
							{Type: 0xfd, Value: fmtParam(u)},
							{Type: 0xfd, Value: "2026-12-27"},
						},
						row,
						day2.Add(time.Duration(i)*time.Millisecond),
						int64(i+1),
					)
					m.Spec.Metadata["database"] = "shop"
					m.Spec.Metadata["connID"] = "c1"
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					if i == 0 {
						m.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": nil}
					}
					bg = append(bg, m)
				}
				// Day 1 (another pause/day): 5 recorded UUIDs.
				for i := 0; i < 5; i++ {
					u := r11UUID(7200000 + i)
					m := mkCountedSelectExecMock(
						fmt.Sprintf("td1-%02d", i),
						prepSQL,
						[]mysql.Parameter{
							{Type: 0xfd, Value: fmtParam(u)},
							{Type: 0xfd, Value: "2026-12-26"},
						},
						fmt.Sprintf("day1-own-%d", i),
						day1.Add(time.Duration(i)*time.Millisecond),
						int64(total+10+i),
					)
					m.Spec.Metadata["database"] = "shop"
					m.Spec.Metadata["connID"] = "c1"
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					bg = append(bg, m)
				}
				var openOwn []*models.Mock
				if state == "open" {
					openOwn = []*models.Mock{}
				}
				mm := r11BuildWindowManager(t, bg, day2, liveNow, openOwn, nil, nil)
				for i := 0; i < 5; i++ {
					req, dc := mkMySQLExecLive(1, prepSQL, []mysql.Parameter{
						{Type: 0xfd, Value: fmtParam(r11UUID(7200000 + i))},
						{Type: 0xfd, Value: "2026-12-27"},
					})
					dc.Database = "shop"
					resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					if err == nil && ok {
						got := firstRowString(resp)
						want := fmt.Sprintf("day1-own-%d", i)
						if got != want {
							t.Fatalf("%s/%s OTHERDAY recorded UUID %d got wrong row %q (want %q or refusal)", form, state, i, got, want)
						}
					}
				}
			})
		}
	}
}

// TestMySQL_R18_1928_40And300MarkedReads_200NewAndTenant7_Under1s verifies
// -#5: with 40 and 300 noise-marked reads (on the date column)
// plus 300 unmarked reads, 200 concurrent callers with never-recorded UUIDs
// AND 200 concurrent callers polling tenant-7 both finish in <= 1s with 0
// per-caller SlowPath walks in both gap and open states.
func TestMySQL_R18_1928_40And300MarkedReads_200NewAndTenant7_Under1s(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	const prepSQL = "SELECT value FROM jobs1928 WHERE tenant_id=? AND run_at<=?"

	for _, markedCount := range []int{40, 300} {
		for _, state := range []string{"gap", "open"} {
			t.Run(fmt.Sprintf("marks_%d/%s", markedCount, state), func(t *testing.T) {
				total := markedCount + 300
				bg := make([]*models.Mock, 0, total)
				for i := 0; i < total; i++ {
					tid := r11UUID(7300000 + i)
					m := mkCountedSelectExecMock(
						fmt.Sprintf("m1928-%d-%04d", markedCount, i),
						prepSQL,
						[]mysql.Parameter{
							{Type: 0xfd, Value: tid},
							{Type: 0xfd, Value: "2026-12-27T17:00:00Z"},
						},
						fmt.Sprintf("tenant-%d", i),
						recBase.Add(time.Duration(i)*time.Millisecond),
						int64(i+1),
					)
					m.Spec.Metadata["database"] = "shop"
					m.Spec.Metadata["connID"] = "c1"
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					if i < markedCount {
						m.Spec.ReqBodyNoise = map[string][]string{"body.parameters.1.value": nil}
					}
					bg = append(bg, m)
				}
				var openOwn []*models.Mock
				if state == "open" {
					openOwn = []*models.Mock{}
				}
				mm := r11BuildWindowManager(t, bg, recBase, liveNow, openOwn, nil, nil)

				// 1. 200 callers polling tenant-7 -> 200/200 tenant-7, 0 slowPath.
				slowBefore := replayer.MySQLShapeBucketSlowPathCallsForTest()
				t0 := time.Now()
				var wg sync.WaitGroup
				var okT7 atomic.Int64
				start := make(chan struct{})
				for c := 0; c < 200; c++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						req, dc := mkMySQLExecLive(1, prepSQL, []mysql.Parameter{
							{Type: 0xfd, Value: r11UUID(7300007)},
							{Type: 0xfd, Value: "2026-12-28T17:00:00Z"},
						})
						dc.Database = "shop"
						if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err == nil && ok && firstRowString(resp) == "tenant-7" {
							okT7.Add(1)
						}
					}()
				}
				close(start)
				wg.Wait()
				durT7 := time.Since(t0)
				slowT7 := replayer.MySQLShapeBucketSlowPathCallsForTest() - slowBefore
				if okT7.Load() != 200 {
					t.Fatalf("marks=%d %s tenant-7: want 200/200, got %d", markedCount, state, okT7.Load())
				}
				if slowT7 != 0 {
					t.Fatalf("marks=%d %s tenant-7: slowPathCalls=%d want 0", markedCount, state, slowT7)
				}

				// 2. 200 callers with never-recorded UUIDs -> 0/200 answered, 0 slowPath.
				slowBefore = replayer.MySQLShapeBucketSlowPathCallsForTest()
				t1 := time.Now()
				var ansNew atomic.Int64
				start2 := make(chan struct{})
				for c := 0; c < 200; c++ {
					wg.Add(1)
					go func(ci int) {
						defer wg.Done()
						<-start2
						req, dc := mkMySQLExecLive(1, prepSQL, []mysql.Parameter{
							{Type: 0xfd, Value: r11UUID(9850000 + ci)},
							{Type: 0xfd, Value: "2026-12-28T17:00:00Z"},
						})
						dc.Database = "shop"
						if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err == nil && ok {
							ansNew.Add(1)
						}
					}(c)
				}
				close(start2)
				wg.Wait()
				durNew := time.Since(t1)
				slowNew := replayer.MySQLShapeBucketSlowPathCallsForTest() - slowBefore
				t.Logf("marks=%d %s: tenant7=%v (200/200 slow=%d) new200=%v (ans=%d slow=%d)", markedCount, state, durT7, slowT7, durNew, ansNew.Load(), slowNew)
				if ansNew.Load() != 0 {
					t.Fatalf("marks=%d %s 200 never-recorded UUIDs: want 0 answered, got %d", markedCount, state, ansNew.Load())
				}
				if slowNew != 0 {
					t.Fatalf("marks=%d %s 200 never-recorded UUIDs: slowPathCalls=%d want 0", markedCount, state, slowNew)
				}

				// 3. 200 callers polling tenant-7 with the RECORDED date :
				// equal call to a marked recording finds it immediately, 0 slowPath).
				slowBefore = replayer.MySQLShapeBucketSlowPathCallsForTest()
				t2 := time.Now()
				var okT7Rec atomic.Int64
				start3 := make(chan struct{})
				for c := 0; c < 200; c++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start3
						req, dc := mkMySQLExecLive(1, prepSQL, []mysql.Parameter{
							{Type: 0xfd, Value: r11UUID(7300007)},
							{Type: 0xfd, Value: "2026-12-27T17:00:00Z"},
						})
						dc.Database = "shop"
						if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err == nil && ok && firstRowString(resp) == "tenant-7" {
							okT7Rec.Add(1)
						}
					}()
				}
				close(start3)
				wg.Wait()
				durT7Rec := time.Since(t2)
				slowT7Rec := replayer.MySQLShapeBucketSlowPathCallsForTest() - slowBefore
				t.Logf("marks=%d %s: tenant7(recDate)=%v (ok=%d slow=%d)", markedCount, state, durT7Rec, okT7Rec.Load(), slowT7Rec)
				if okT7Rec.Load() != 200 {
					t.Fatalf("marks=%d %s tenant-7 recorded-date: want 200/200, got %d", markedCount, state, okT7Rec.Load())
				}
				if slowT7Rec != 0 {
					t.Fatalf("marks=%d %s tenant-7 recorded-date: slowPathCalls=%d want 0", markedCount, state, slowT7Rec)
				}
			})
		}
	}
}

// TestMySQL_R19_ExactKeyRead_200CallersSameJSONList_SingleLookup verifies
// 200 concurrent callers hitting an exact-key
// read with 300 identical JSON-list copies on a key-indexed store coalesce via
// mysqlExactKeyReadCache (name-only single-flight, maxExact=1) instead of
// decoding 200*16 big mocks simultaneously.
func TestMySQL_R19_ExactKeyRead_200CallersSameJSONList_SingleLookup(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	const jsonList = `["550e8400-e29b-41d4-a716-000001500001","550e8400-e29b-41d4-a716-000001500002","550e8400-e29b-41d4-a716-000001500003"]`
	const sqlText = `SELECT value FROM jobs1957 WHERE JSON_CONTAINS(ids, '` + jsonList + `') AND run_at <= '2026-12-27'`

	for _, state := range []string{"gap", "open"} {
		t.Run(state, func(t *testing.T) {
			const nRecs = 300
			bg := make([]*models.Mock, 0, nRecs)
			for i := 0; i < nRecs; i++ {
				m := r11QueryMock(
					fmt.Sprintf("m1957-%04d", i),
					sqlText,
					"own-1500001",
					recBase.Add(time.Duration(i)*time.Millisecond),
					int64(i+1),
				)
				m.Spec.Metadata["database"] = "shop"
				m.Spec.Metadata["connID"] = "c1"
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				bg = append(bg, m)
			}
			var openOwn []*models.Mock
			if state == "open" {
				openOwn = []*models.Mock{}
			}
			var diskLoads atomic.Int64
			mm := r11BuildWindowManager(t, bg, recBase, liveNow, openOwn, nil, &diskLoads)
			var wg sync.WaitGroup
			var okCount atomic.Int64
			start := make(chan struct{})
			for c := 0; c < 200; c++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					req, dc := mkPauseQueryLive(sqlText)
					dc.Database = "shop"
					if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err == nil && ok && firstRowString(resp) == "own-1500001" {
						okCount.Add(1)
					}
				}()
			}
			close(start)
			wg.Wait()
			if okCount.Load() != 200 {
				t.Fatalf("%s same_between 200c: want 200/200 own-1500001, got %d", state, okCount.Load())
			}
			// r11BuildWindowManager uses SetRecordedAll (no key index), so a
			// single ShapeBucketIndex build loads each of the 300 mocks once
			// (<= nRecs), never 200*16 = 3,200 loads.
			if loads := diskLoads.Load(); loads > nRecs {
				t.Fatalf("%s same_between 200c: diskLoads=%d > %d (want <= 1 build pass, never 16x amplification)", state, loads, nRecs)
			}
		})
	}
}

// TestMySQL_OpenOwnWrites_AAB verifies:
// open-test own writes A, A, B serve the 2nd A when A2 exists (without being
// blocked by unused B) via findPairedUnusedOwnMock in checkSpentExactOwn.
func TestMySQL_OpenOwnWrites_AAB(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	openBase := recBase.Add(5 * time.Minute)
	a1 := r11WriteMock("own-a1", "INSERT INTO audit_aab (item, ts) VALUES ('alpha', '2026-12-27')", 101, openBase.Add(10*time.Millisecond), 1001)
	a1.Spec.Metadata["database"] = "shop"
	a1.Spec.Metadata["connID"] = "c1"
	a1.TestModeInfo.Lifetime = models.LifetimePerTest
	a2 := r11WriteMock("own-a2", "INSERT INTO audit_aab (item, ts) VALUES ('alpha', '2026-12-27')", 102, openBase.Add(20*time.Millisecond), 1002)
	a2.Spec.Metadata["database"] = "shop"
	a2.Spec.Metadata["connID"] = "c1"
	a2.TestModeInfo.Lifetime = models.LifetimePerTest
	b1 := r11WriteMock("own-b1", "INSERT INTO audit_aab (item, ts) VALUES ('beta', '2026-12-27')", 201, openBase.Add(30*time.Millisecond), 1003)
	b1.Spec.Metadata["database"] = "shop"
	b1.Spec.Metadata["connID"] = "c1"
	b1.TestModeInfo.Lifetime = models.LifetimePerTest

	mm := r11BuildWindowManager(t, nil, recBase, liveNow, []*models.Mock{a1, a2, b1}, nil, nil)
	steps := []struct {
		sql    string
		wantID uint64
	}{
		{"INSERT INTO audit_aab (item, ts) VALUES ('alpha', '2026-12-28')", 101},
		{"INSERT INTO audit_aab (item, ts) VALUES ('alpha', '2026-12-28')", 102},
		{"INSERT INTO audit_aab (item, ts) VALUES ('beta', '2026-12-28')", 201},
	}
	for i, st := range steps {
		req, dc := mkPauseQueryLive(st.sql)
		dc.Database = "shop"
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || !ok || resp == nil {
			t.Fatalf("open AAB step %d (%s): want ok with lastID=%d, got ok=%v err=%v miss=%s", i, st.sql, st.wantID, ok, err, miss)
		}
		okp, _ := resp.Message.(*mysql.OKPacket)
		if okp == nil || okp.LastInsertID != st.wantID {
			t.Fatalf("open AAB step %d: want lastID=%d, got %+v", i, st.wantID, resp.Message)
		}
	}
}

// TestMySQL_R20_CC1_Blocker_GiantEqualReadAcrossGaps_Parity reproduces the
// blocker in delta-mysql-6c7873ec.md: 4,500 equal outbox polls across 4 gaps
// (1,125/gap) where unused leftovers remain in gap 1 and gap 3 holds distinct
// event rows. Calling in gap 3 must serve gap 3's recordings in order (never
// pinned to gap 1's oldest recording) and match the full path by answer/name.
func TestMySQL_R20_CC1_Blocker_GiantEqualReadAcrossGaps_Parity(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	const sqlText = "SELECT id, payload FROM outbox WHERE sent=0 ORDER BY id LIMIT 100"

	// Four test windows T1..T4, producing four gaps after T1, T2, T3, T4.
	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(0 * time.Minute), End: t0.Add(1 * time.Minute)},
		{TestCase: "T2", Start: t0.Add(10 * time.Minute), End: t0.Add(11 * time.Minute)},
		{TestCase: "T3", Start: t0.Add(20 * time.Minute), End: t0.Add(21 * time.Minute)},
		{TestCase: "T4", Start: t0.Add(30 * time.Minute), End: t0.Add(31 * time.Minute)},
	}
	gapStarts := []time.Time{
		t0.Add(2 * time.Minute),  // gap 1 (after T1)
		t0.Add(12 * time.Minute), // gap 2 (after T2)
		t0.Add(22 * time.Minute), // gap 3 (after T3)
		t0.Add(32 * time.Minute), // gap 4 (after T4)
	}

	buildMocks := func() []*models.Mock {
		// 4,500 equal reads across 4 gaps (> 4,096 giant threshold):
		// gap 1 has 1,500 unused leftovers, gap 2 has 0 (already drained so
		// neither fast nor full prefers prev-gap over gap 3), gap 3 has 1,500
		// recordings with distinct row names, gap 4 has 1,500 recordings.
		counts := []int{1500, 0, 1500, 1500}
		out := make([]*models.Mock, 0, 4500)
		var seq int64 = 1
		for g, cnt := range counts {
			for i := 0; i < cnt; i++ {
				mockName := fmt.Sprintf("outbox-g%d-%04d", g+1, i)
				m := r11QueryMock(
					mockName,
					sqlText,
					mockName, // row value == exact recording name for direct name-level parity
					gapStarts[g].Add(time.Duration(i)*time.Millisecond),
					seq,
				)
				seq++
				m.Spec.Metadata["database"] = "shop"
				m.Spec.Metadata["connID"] = "c1"
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				out = append(out, m)
			}
		}
		return out
	}

	runMode := func(fastPath bool) []string {
		mocks := buildMocks()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows(windows)

		if fastPath {
			disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(64 << 20)
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
			bgNames := make([]string, 0, len(mocks))
			for i, m := range mocks {
				if err := disk.Add(m); err != nil {
					t.Fatalf("disk.Add %d: %v", i, err)
				}
				bgNames = append(bgNames, m.Name)
			}
			if err := disk.Flush(); err != nil {
				t.Fatalf("disk.Flush: %v", err)
			}
			disk.Finalize()
			pw, err := proxy.NewExactPoolWindow(disk, 64<<10, bgNames, false, t0, zap.NewNop())
			if err != nil {
				t.Fatalf("NewExactPoolWindow: %v", err)
			}
			mm.SetExactPoolWindow(pw)
			mm.SetRecordedAll(disk.RangeAll)
			mm.SetRecordingSource(disk.RangeKeys)
			mm.SetAppStartRecordingSource(disk.RangeKeys)
			mm.SetRecordedOfKind(disk.RangeKind)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
		} else {
			mm.SetMocksWithWindow(nil, mocks, models.BaseTime, t0.Add(time.Hour))
		}
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		// Advance to gap 3 (after T3), leaving all gap 1 & gap 2 recordings unused.
		bgNamesAll := make([]string, 0, len(mocks))
		for _, m := range mocks {
			bgNamesAll = append(bgNamesAll, m.Name)
		}
		for _, tc := range []struct {
			name string
			end  time.Time
		}{
			{"T1", windows[0].End},
			{"T2", windows[1].End},
			{"T3", windows[2].End},
		} {
			mm.ServeExactTest(tc.name, nil)
			mm.ReleaseExactTest(tc.name, tc.end)
		}
		mm.ServeExactPool("gap3", bgNamesAll)

		got := make([]string, 0, 3)
		for step := 0; step < 3; step++ {
			req, dc := mkPauseQueryLive(sqlText)
			dc.Database = "shop"
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			if err != nil || !ok || resp == nil {
				t.Fatalf("fastPath=%v step %d: want ok, got ok=%v err=%v miss=%s", fastPath, step, ok, err, miss)
			}
			got = append(got, firstRowString(resp))
		}
		return got
	}

	fastGot := runMode(true)
	fullGot := runMode(false)
	want := []string{"outbox-g3-0000", "outbox-g3-0001", "outbox-g3-0002"}
	for i := range want {
		if fastGot[i] != want[i] {
			t.Fatalf("fast path step %d: got recording %q, want %q (all fast=%v full=%v)", i, fastGot[i], want[i], fastGot, fullGot)
		}
		if fastGot[i] != fullGot[i] {
			t.Fatalf("parity mismatch step %d: fast=%q full=%q (all fast=%v full=%v)", i, fastGot[i], fullGot[i], fastGot, fullGot)
		}
	}
}

// TestMySQL_R20_CC1_SmallExactRead_AdvancesAndRepeatsLast verifies that when
// an exact read has multiple (<= 64) copies with different answers (A1, A2, A3),
// tryMySQLExactKeyBeforeShapeBucket does NOT pin A1: it advances A1, A2, A3
// and repeats A3 once all copies are spent, matching the full path, and
// refuses a never-recorded d2 after d1, d1.
func TestMySQL_R20_CC1_SmallExactRead_AdvancesAndRepeatsLast(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	const sqlD1 = "SELECT status FROM jobs_poll_r20 WHERE id = '550e8400-e29b-41d4-a716-000002000001' AND day = '2026-12-27'"
	const sqlD2 = "SELECT status FROM jobs_poll_r20 WHERE id = '550e8400-e29b-41d4-a716-000002000001' AND day = '2026-12-20'"

	buildBG := func() []*models.Mock {
		answers := []string{"pending", "running", "done"}
		bg := make([]*models.Mock, 0, len(answers)+350)
		for i, ans := range answers {
			m := r11QueryMock(
				fmt.Sprintf("poll-d1-%d", i+1),
				sqlD1,
				ans,
				recBase.Add(time.Duration(i+1)*time.Millisecond),
				int64(i+1),
			)
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			bg = append(bg, m)
		}
		// Add filler of the same shape so the shape bucket stays giant-eligible.
		for i := 0; i < 350; i++ {
			q := fmt.Sprintf("SELECT status FROM jobs_poll_r20 WHERE id = '%s' AND day = '2026-12-27'", r11UUID(9000+i))
			m := r11QueryMock(fmt.Sprintf("poll-fill-%04d", i), q, "other", recBase.Add(time.Duration(100+i)*time.Millisecond), int64(100+i))
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			bg = append(bg, m)
		}
		return bg
	}

	mm := r11BuildWindowManager(t, buildBG(), recBase, liveNow, nil, nil, nil)
	want := []string{"pending", "running", "done", "done", "done"}
	for i, w := range want {
		req, dc := mkPauseQueryLive(sqlD1)
		dc.Database = "shop"
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || !ok || resp == nil {
			t.Fatalf("poll step %d: want %q, got ok=%v err=%v miss=%s", i, w, ok, err, miss)
		}
		if got := firstRowString(resp); got != w {
			t.Fatalf("poll step %d: got %q, want %q", i, got, w)
		}
	}
	// Never-recorded date d2 must be refused.
	req2, dc2 := mkPauseQueryLive(sqlD2)
	dc2.Database = "shop"
	if resp2, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), req2, mm, dc2); err2 != nil || ok2 {
		t.Fatalf("d2 after d1: want refused, got ok=%v err=%v resp=%q", ok2, err2, firstRowString(resp2))
	}
}

// TestMySQL_R20_CC1_MarkedRead_DynamicPlainAndZeroTime_NotRefused verifies that
// mysqlMarkedReadFitsUnmarkedSlots and mysqlRunScalarWindowBatchedFallback do
// not refuse a marked read on missing recorded timestamp or a dynamic unmarked
// value without consulting dynamicval, while still refusing a never-recorded UUID.
func TestMySQL_R20_CC1_MarkedRead_DynamicPlainAndZeroTime_NotRefused(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	recUUID := r11UUID(2010001)
	missUUID := r11UUID(2099999)

	bg := make([]*models.Mock, 0, 45)
	for i := 0; i < 40; i++ {
		u := r11UUID(2010001 + i)
		q := fmt.Sprintf("SELECT val FROM marked_r20 WHERE id = '%s' AND run_at <= '2026-12-27'", u)
		m := r11QueryMock(fmt.Sprintf("mk-r20-%03d", i), q, fmt.Sprintf("own-%d", 2010001+i), recBase.Add(time.Duration(i)*time.Millisecond), int64(i+1))
		m.Spec.Metadata["database"] = "shop"
		m.Spec.Metadata["connID"] = "c1"
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.1": nil}
		bg = append(bg, m)
	}
	mm := r11BuildWindowManager(t, bg, recBase, liveNow, nil, nil, nil)
	// Clear app clock so baseOpts.Now.IsZero() is exercised on marked reads:
	// mysqlMarkedReadFitsUnmarkedSlots and mysqlRunScalarWindowBatchedFallback
	// must NOT refuse solely because the clock is unavailable.
	mm.SetAppClock(nil)

	// Target marked recording with today's date must still answer even with no app clock.
	liveQ := fmt.Sprintf("SELECT val FROM marked_r20 WHERE id = '%s' AND run_at <= '2026-12-28'", recUUID)
	req, dc := mkPauseQueryLive(liveQ)
	dc.Database = "shop"
	resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
	if err != nil || !ok || firstRowString(resp) != "own-2010001" {
		t.Fatalf("marked read with zero clock: want own-2010001, got ok=%v err=%v row=%q miss=%s", ok, err, firstRowString(resp), miss)
	}

	// Never-recorded UUID must still be refused.
	missQ := fmt.Sprintf("SELECT val FROM marked_r20 WHERE id = '%s' AND run_at <= '2026-12-28'", missUUID)
	reqM, dcM := mkPauseQueryLive(missQ)
	dcM.Database = "shop"
	if respM, okM, _, errM := replayer.MatchForTest(ctx, zap.NewNop(), reqM, mm, dcM); errM != nil || okM {
		t.Fatalf("never-recorded UUID on marked read: want refused, got ok=%v err=%v row=%q", okM, errM, firstRowString(respM))
	}
}

// TestMySQL_R20_MeasureBgWriteReloadLatency measures
// FA (BG:1428, :1664): per-call latency of an in-test background heartbeat
// write with 5,000 recordings on disk across pooled connections (c1/c2).
func TestMySQL_R20_MeasureBgWriteReloadLatency(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	const nBg = 5000
	bg := make([]*models.Mock, 0, nBg)
	for i := 0; i < nBg; i++ {
		q := fmt.Sprintf("INSERT INTO hb_r20 (id, seen_at) VALUES ('%s', '2026-12-27')", r11UUID(300000+i))
		m := r11WriteMock(fmt.Sprintf("hb-bg-%04d", i), q, 0, recBase.Add(time.Duration(i)*time.Millisecond), int64(i+1))
		m.Spec.Metadata["database"] = "shop"
		m.Spec.Metadata["connID"] = fmt.Sprintf("c%d", (i%2)+1)
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		bg = append(bg, m)
	}
	var diskLoads atomic.Int64
	mm := r11BuildWindowManager(t, bg, recBase, liveNow, []*models.Mock{}, nil, &diskLoads)
	// Warm build pass with call 0, then time 5 subsequent in-test heartbeats.
	for i := 0; i < 6; i++ {
		liveQ := fmt.Sprintf("INSERT INTO hb_r20 (id, seen_at) VALUES ('%s', '2026-12-28')", r11UUID(900000+i))
		req, dc := mkPauseQueryLive(liveQ)
		dc.Database = "shop"
		loadsBefore := diskLoads.Load()
		tStart := time.Now()
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		dur := time.Since(tStart)
		loadsDelta := diskLoads.Load() - loadsBefore
		if err != nil || !ok || resp == nil {
			t.Fatalf("hb call %d: want ok, got ok=%v err=%v miss=%s", i, ok, err, miss)
		}
		t.Logf("BG_WRITE_MEASURE call=%d dur=%v diskLoads=%d", i, dur, loadsDelta)
	}
}

// TestMySQL_R21_Poll40_PresentPausePreferred_GapAndOpen reproduces:
// #2 / poll40-mysql-2e952cd9.log: 20 copies of answer A across pauses 1-2 and
// 20 copies of answer B across pauses 3-4, asked 5 times in pause 3 (gap) and
// with test 4 open (open), for both COM_STMT_EXECUTE and COM_QUERY. Every call
// must return B (present pause), never A (older pause).
func TestMySQL_R21_Poll40_PresentPausePreferred_GapAndOpen(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)

	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(0 * time.Minute), End: t0.Add(1 * time.Minute)},
		{TestCase: "T2", Start: t0.Add(10 * time.Minute), End: t0.Add(11 * time.Minute)},
		{TestCase: "T3", Start: t0.Add(20 * time.Minute), End: t0.Add(21 * time.Minute)},
		{TestCase: "T4", Start: t0.Add(30 * time.Minute), End: t0.Add(31 * time.Minute)},
	}
	gapStarts := []time.Time{
		t0.Add(2 * time.Minute),  // pause 1 -> A
		t0.Add(12 * time.Minute), // pause 2 -> A
		t0.Add(22 * time.Minute), // pause 3 -> B
		t0.Add(32 * time.Minute), // pause 4 -> B
	}

	const querySQL = "SELECT val FROM poll40_r21 WHERE id = '550e8400-e29b-41d4-a716-000003000001'"
	const execSQL = "SELECT val FROM poll40_r21 WHERE id = ?"
	const execID = "550e8400-e29b-41d4-a716-000003000001"

	for _, kind := range []string{"query", "exec"} {
		for _, state := range []string{"gap", "open"} {
			t.Run(kind+"/"+state, func(t *testing.T) {
				mocks := make([]*models.Mock, 0, 40)
				var seq int64 = 1
				for g := 0; g < 4; g++ {
					ans := "own-3000001" // A in pauses 1-2
					if g >= 2 {
						ans = "own-3000269" // B in pauses 3-4
					}
					for i := 0; i < 10; i++ {
						ts := gapStarts[g].Add(time.Duration(i) * time.Millisecond)
						name := fmt.Sprintf("poll40-%s-g%d-%02d", kind, g+1, i)
						var m *models.Mock
						if kind == "query" {
							m = r11QueryMock(name, querySQL, ans, ts, seq)
						} else {
							m = mkCountedSelectExecMock(name, execSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeVarString), Value: execID}}, ans, ts, seq)
							m.Spec.Metadata["database"] = "shop"
							m.Spec.Metadata["connID"] = "c1"
							m.TestModeInfo.Lifetime = models.LifetimePerTest
						}
						seq++
						mocks = append(mocks, m)
					}
				}

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				mm.SeedRecordedWindows(windows)
				mm.SetMocksWithWindow(nil, mocks, models.BaseTime, t0.Add(time.Hour))
				ks := dynamicval.NewKnownSet()
				ks.Freeze()
				mm.SetInboundOrigin(ks, false)

				names := make([]string, len(mocks))
				for i, m := range mocks {
					names[i] = m.Name
				}
				for _, tc := range []struct {
					name string
					end  time.Time
				}{
					{"T1", windows[0].End},
					{"T2", windows[1].End},
					{"T3", windows[2].End},
				} {
					mm.ServeExactTest(tc.name, nil)
					mm.ReleaseExactTest(tc.name, tc.end)
				}
				if state == "gap" {
					mm.ServeExactPool("gap3", names)
				} else {
					mm.ServeExactWorker(names)
					mm.ServeExactTest("T4", []*models.Mock{})
				}

				for step := 0; step < 5; step++ {
					var req mysql.Request
					var dc *wire.DecodeContext
					if kind == "query" {
						req, dc = mkPauseQueryLive(querySQL)
					} else {
						req, dc = mkPauseExecLive(execSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeVarString), Value: execID}})
					}
					dc.Database = "shop"
					resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					if err != nil || !ok || resp == nil {
						t.Fatalf("%s/%s step %d: want ok, got ok=%v err=%v miss=%s", kind, state, step, ok, err, miss)
					}
					if got := firstRowString(resp); got != "own-3000269" {
						t.Fatalf("%s/%s step %d: got %q (old pause!), want %q (pause 3)", kind, state, step, got, "own-3000269")
					}
				}
			})
		}
	}
}

// TestMySQL_R21_Poll40_EarlierOrLaterPauseOnly_StillServed verifies
// "present pause first" must never become "present pause only".
// A read recorded ONLY in an earlier pause (pause 1) or ONLY in a later pause
// (pause 4) is still served in both pause 3 (gap) and test 4 (open), for both
// COM_QUERY and COM_STMT_EXECUTE.
func TestMySQL_R21_Poll40_EarlierOrLaterPauseOnly_StillServed(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)

	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(0 * time.Minute), End: t0.Add(1 * time.Minute)},
		{TestCase: "T2", Start: t0.Add(10 * time.Minute), End: t0.Add(11 * time.Minute)},
		{TestCase: "T3", Start: t0.Add(20 * time.Minute), End: t0.Add(21 * time.Minute)},
		{TestCase: "T4", Start: t0.Add(30 * time.Minute), End: t0.Add(31 * time.Minute)},
	}
	earlyTS := t0.Add(2 * time.Minute) // pause 1 only
	lateTS := t0.Add(32 * time.Minute) // pause 4 only

	for _, kind := range []string{"query", "exec"} {
		for _, state := range []string{"gap", "open"} {
			for _, tc := range []struct {
				label string
				ts    time.Time
				want  string
			}{
				{"earlier_pause_only", earlyTS, "own-early-p1"},
				{"later_pause_only", lateTS, "own-late-p4"},
			} {
				t.Run(kind+"/"+state+"/"+tc.label, func(t *testing.T) {
					const qSQL = "SELECT val FROM poll40_only_r21 WHERE id = '550e8400-e29b-41d4-a716-000003000099'"
					const eSQL = "SELECT val FROM poll40_only_r21 WHERE id = ?"
					const eID = "550e8400-e29b-41d4-a716-000003000099"
					var m *models.Mock
					if kind == "query" {
						m = r11QueryMock("only-"+tc.label, qSQL, tc.want, tc.ts, 1)
					} else {
						m = mkCountedSelectExecMock("only-"+tc.label, eSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeVarString), Value: eID}}, tc.want, tc.ts, 1)
						m.Spec.Metadata["database"] = "shop"
						m.Spec.Metadata["connID"] = "c1"
						m.TestModeInfo.Lifetime = models.LifetimePerTest
					}
					mocks := []*models.Mock{m}
					mm := proxy.NewMockManager(nil, nil, zap.NewNop())
					t.Cleanup(mm.Close)
					mm.SetExactMatching(true)
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
					mm.SeedRecordedWindows(windows)
					mm.SetMocksWithWindow(nil, mocks, models.BaseTime, t0.Add(time.Hour))
					ks := dynamicval.NewKnownSet()
					ks.Freeze()
					mm.SetInboundOrigin(ks, false)

					for _, w := range []struct {
						name string
						end  time.Time
					}{
						{"T1", windows[0].End},
						{"T2", windows[1].End},
						{"T3", windows[2].End},
					} {
						mm.ServeExactTest(w.name, nil)
						mm.ReleaseExactTest(w.name, w.end)
					}
					if state == "gap" {
						mm.ServeExactPool("gap3", []string{m.Name})
					} else {
						mm.ServeExactWorker([]string{m.Name})
						mm.ServeExactTest("T4", []*models.Mock{})
					}

					var req mysql.Request
					var dc *wire.DecodeContext
					if kind == "query" {
						req, dc = mkPauseQueryLive(qSQL)
					} else {
						req, dc = mkPauseExecLive(eSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeVarString), Value: eID}})
					}
					dc.Database = "shop"
					resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					if err != nil || !ok || resp == nil {
						t.Fatalf("%s/%s/%s: want served %q, got ok=%v err=%v miss=%s", kind, state, tc.label, tc.want, ok, err, miss)
					}
					if got := firstRowString(resp); got != tc.want {
						t.Fatalf("%s/%s/%s: got %q, want %q", kind, state, tc.label, got, tc.want)
					}
				})
			}
		}
	}
}

// TestMySQL_R21_Poll4500_TwoAnswers_PresentPausePreferred_GapAndOpen reproduces
// 4,500 equal polls with two answers (2,250 in pause 2 = old A,
// 2,250 in pause 3 = present B) across both giant off-heap (DiskMocksWithBudget)
// and in-memory RAM doors, in both gap and open states. Before the cure,
// giant_exact_bucket.go served pause 2 (A) in both gap and open.
func TestMySQL_R21_Poll4500_TwoAnswers_PresentPausePreferred_GapAndOpen(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	const qSQL = "SELECT value FROM own WHERE id='3f2b8c1a-7d4e-4a9b-8c21-poll45000001' AND made<'2026-12-27'"

	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(0 * time.Minute), End: t0.Add(1 * time.Minute)},
		{TestCase: "T2", Start: t0.Add(10 * time.Minute), End: t0.Add(11 * time.Minute)},
		{TestCase: "T3", Start: t0.Add(20 * time.Minute), End: t0.Add(21 * time.Minute)},
		{TestCase: "T4", Start: t0.Add(30 * time.Minute), End: t0.Add(31 * time.Minute)},
	}
	pause2At := t0.Add(12 * time.Minute) // pause 2 (after T2): 2,250 copies of old answer A
	pause3At := t0.Add(22 * time.Minute) // pause 3 (after T3): 2,250 copies of present answer B

	buildMocks := func() []*models.Mock {
		out := make([]*models.Mock, 0, 4500)
		var seq int64 = 1
		for i := 0; i < 2250; i++ {
			m := r11QueryMock(fmt.Sprintf("p4500-a-%04d", i), qSQL, "own-3000001", pause2At.Add(time.Duration(i)*time.Microsecond), seq)
			seq++
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			out = append(out, m)
		}
		for i := 0; i < 2250; i++ {
			m := r11QueryMock(fmt.Sprintf("p4500-b-%04d", i), qSQL, "own-3002225", pause3At.Add(time.Duration(i)*time.Microsecond), seq)
			seq++
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			out = append(out, m)
		}
		return out
	}

	for _, offHeap := range []bool{true, false} {
		door := "disk"
		if !offHeap {
			door = "ram"
		}
		for _, state := range []string{"gap", "open"} {
			t.Run(door+"/"+state, func(t *testing.T) {
				mocks := buildMocks()
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				mm.SeedRecordedWindows(windows)

				names := make([]string, 0, len(mocks))
				for _, m := range mocks {
					names = append(names, m.Name)
				}
				if offHeap {
					disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
					if err != nil {
						t.Fatalf("NewDiskMocksWithBudget: %v", err)
					}
					t.Cleanup(func() { _ = disk.Close() })
					disk.SetIndexBudget(64 << 20)
					disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
					for i, m := range mocks {
						if err := disk.Add(m); err != nil {
							t.Fatalf("disk.Add %d: %v", i, err)
						}
					}
					if err := disk.Flush(); err != nil {
						t.Fatalf("disk.Flush: %v", err)
					}
					disk.Finalize()
					pw, err := proxy.NewExactPoolWindow(disk, 64<<10, names, false, t0, zap.NewNop())
					if err != nil {
						t.Fatalf("NewExactPoolWindow: %v", err)
					}
					mm.SetExactPoolWindow(pw)
					mm.SetRecordedAll(disk.RangeAll)
					mm.SetRecordingSource(disk.RangeKeys)
					mm.SetAppStartRecordingSource(disk.RangeKeys)
					mm.SetRecordedOfKind(disk.RangeKind)
					mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(time.Hour))
				} else {
					mm.SetMocksWithWindow(nil, mocks, models.BaseTime, t0.Add(time.Hour))
				}
				ks := dynamicval.NewKnownSet()
				ks.Freeze()
				mm.SetInboundOrigin(ks, false)

				for _, tc := range []struct {
					name string
					end  time.Time
				}{
					{"T1", windows[0].End},
					{"T2", windows[1].End},
					{"T3", windows[2].End},
				} {
					mm.ServeExactTest(tc.name, nil)
					mm.ReleaseExactTest(tc.name, tc.end)
				}
				if state == "gap" {
					mm.ServeExactPool("gap3", names)
				} else {
					mm.ServeExactWorker(names)
					mm.ServeExactTest("T4", []*models.Mock{})
				}

				for step := 0; step < 5; step++ {
					req, dc := mkPauseQueryLive(qSQL)
					dc.Database = "shop"
					resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					if err != nil || !ok || resp == nil {
						t.Fatalf("%s/%s step %d: want ok, got ok=%v err=%v miss=%s", door, state, step, ok, err, miss)
					}
					if got := firstRowString(resp); got != "own-3002225" {
						t.Fatalf("%s/%s step %d: got %q (old pause 2!), want %q (present pause 3)", door, state, step, got, "own-3002225")
					}
				}
			})
		}
	}
}

// TestMySQL_R22_MarkedID_NeverAnswersRecordedElsewhere_Over256 reproduces
// >256 dated reads
// across pauses 1..6 + inside test T2, with ONE read in pause 3 noise-marked
// on its ID slot (body.parameters.0.value / body.query.literals.0).
// An ID recorded in pause 4, pause 6, or inside a test (with recorded date or
// moved date) MUST NEVER be answered by pause 3's marked row (own-3003336):
// exact any pause first, else refuse; only a brand-new ID recorded nowhere
// gets the marked row.
func TestMySQL_R22_MarkedID_NeverAnswersRecordedElsewhere_Over256(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	const prepSQL = "SELECT value FROM own WHERE id=? AND made<?"
	const recDay = "2026-12-27"
	const liveDay = "2026-12-28"

	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(0 * time.Minute), End: t0.Add(1 * time.Minute)},
		{TestCase: "T2", Start: t0.Add(10 * time.Minute), End: t0.Add(11 * time.Minute)},
		{TestCase: "T3", Start: t0.Add(20 * time.Minute), End: t0.Add(21 * time.Minute)},
		{TestCase: "T4", Start: t0.Add(30 * time.Minute), End: t0.Add(31 * time.Minute)},
		{TestCase: "T5", Start: t0.Add(40 * time.Minute), End: t0.Add(41 * time.Minute)},
		{TestCase: "T6", Start: t0.Add(50 * time.Minute), End: t0.Add(51 * time.Minute)},
	}
	pauseAt := []time.Time{
		t0.Add(2 * time.Minute),  // pause 1
		t0.Add(12 * time.Minute), // pause 2
		t0.Add(22 * time.Minute), // pause 3 (contains marked row own-3003336)
		t0.Add(32 * time.Minute), // pause 4 (outside gap3 window)
		t0.Add(42 * time.Minute), // pause 5
		t0.Add(52 * time.Minute), // pause 6
	}
	inTestT2At := t0.Add(10*time.Minute + 20*time.Second)

	idMarked := r11UUID(3003336)
	idPause4 := r11UUID(1500004)
	idPause6 := r11UUID(1500006)
	idInTestT2 := r11UUID(1000002)
	idBrandNew := r11UUID(8900100)

	for _, kind := range []string{"exec", "query"} {
		for _, state := range []string{"gap", "open"} {
			t.Run(kind+"/"+state, func(t *testing.T) {
				var allMocks []*models.Mock
				var poolP1to3 []string
				var allBgNames []string
				var seq int64 = 1

				mkRead := func(name, idVal, rowVal string, ts time.Time, marked bool, inPause1to3 bool, inTest bool) {
					var m *models.Mock
					if kind == "exec" {
						m = mkCountedSelectExecMock(
							name, prepSQL,
							[]mysql.Parameter{
								{Type: uint16(mysql.FieldTypeVarString), Value: idVal},
								{Type: uint16(mysql.FieldTypeVarString), Value: recDay},
							},
							rowVal, ts, seq,
						)
						if marked {
							m.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}
						}
					} else {
						q := fmt.Sprintf("SELECT value FROM own WHERE id='%s' AND made<'%s'", idVal, recDay)
						m = r11QueryMock(name, q, rowVal, ts, seq)
						if marked {
							m.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}}
						}
					}
					seq++
					m.Spec.Metadata["database"] = "shop"
					m.Spec.Metadata["connID"] = "c1"
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					allMocks = append(allMocks, m)
					if !inTest {
						allBgNames = append(allBgNames, name)
						if inPause1to3 {
							poolP1to3 = append(poolP1to3, name)
						}
					}
				}

				// 300 unmarked reads across pauses 1..3 (50 per pause * 6 = 300 > 256 threshold)
				for p := 0; p < 6; p++ {
					for i := 0; i < 50; i++ {
						uid := r11UUID(3100000 + p*1000 + i)
						mkRead(fmt.Sprintf("r22-p%d-%03d", p+1, i), uid, fmt.Sprintf("own-%d", 3100000+p*1000+i),
							pauseAt[p].Add(time.Duration(i)*time.Millisecond), false, p < 3, false)
					}
				}
				// One marked read in pause 3 (matches selfm-mysql: own-3003336)
				mkRead("r22-p3-marked", idMarked, "own-3003336", pauseAt[2].Add(200*time.Millisecond), true, true, false)
				// Exact target reads in pause 4, pause 6, and inside closed test T2
				mkRead("r22-p4-target", idPause4, "own-1500004", pauseAt[3].Add(200*time.Millisecond), false, false, false)
				mkRead("r22-p6-target", idPause6, "own-1500006", pauseAt[5].Add(200*time.Millisecond), false, false, false)
				mkRead("r22-t2-target", idInTestT2, "own-1000002", inTestT2At, false, false, true)

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				mm.SeedRecordedWindows(windows)

				disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
				if err != nil {
					t.Fatalf("NewDiskMocksWithBudget: %v", err)
				}
				t.Cleanup(func() { _ = disk.Close() })
				disk.SetIndexBudget(64 << 20)
				disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
				for i, m := range allMocks {
					if err := disk.Add(m); err != nil {
						t.Fatalf("disk.Add %d: %v", i, err)
					}
				}
				if err := disk.Flush(); err != nil {
					t.Fatalf("disk.Flush: %v", err)
				}
				disk.Finalize()

				// In gap3, ExactPoolWindow holds pauses 1..3 (matching OutsideTestPool
				// in selfm-mysql where pauses 4..9 are outside the active gap pool);
				// in open T4, ExactPoolWindow holds all bg names.
				winNames := poolP1to3
				if state == "open" {
					winNames = allBgNames
				}
				pw, err := proxy.NewExactPoolWindow(disk, 64<<10, winNames, false, t0, zap.NewNop())
				if err != nil {
					t.Fatalf("NewExactPoolWindow: %v", err)
				}
				mm.SetExactPoolWindow(pw)
				mm.SetRecordedAll(disk.RangeAll)
				mm.SetRecordingSource(disk.RangeKeys)
				mm.SetAppStartRecordingSource(disk.RangeKeys)
				mm.SetRecordedOfKind(disk.RangeKind)
				mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(2*time.Hour))

				ks := dynamicval.NewKnownSet()
				ks.Freeze()
				mm.SetInboundOrigin(ks, false)

				for _, tc := range []struct {
					name string
					end  time.Time
				}{
					{"T1", windows[0].End},
					{"T2", windows[1].End},
					{"T3", windows[2].End},
				} {
					mm.ServeExactTest(tc.name, nil)
					mm.ReleaseExactTest(tc.name, tc.end)
				}
				if state == "gap" {
					mm.ServeExactPool("gap3", poolP1to3)
				} else {
					mm.ServeExactWorker(allBgNames)
					mm.ServeExactTest("T4", []*models.Mock{})
				}

				ask := func(idVal, dayVal string) (string, bool) {
					var req mysql.Request
					var dc *wire.DecodeContext
					if kind == "exec" {
						req, dc = mkPauseExecLive(prepSQL, []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeVarString), Value: idVal},
							{Type: uint16(mysql.FieldTypeVarString), Value: dayVal},
						})
					} else {
						req, dc = mkPauseQueryLive(fmt.Sprintf("SELECT value FROM own WHERE id='%s' AND made<'%s'", idVal, dayVal))
					}
					dc.Database = "shop"
					resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					if err != nil || !ok || resp == nil {
						return "", false
					}
					return firstRowString(resp), true
				}

				// 1. Pause 4 exact-recorded ID (recorded date): must serve own-1500004 or refuse, NEVER own-3003336.
				if got, ok := ask(idPause4, recDay); ok && got != "own-1500004" {
					t.Fatalf("pause4 exact: got WRONG marked answer %q, want own-1500004 or refuse", got)
				}
				// 2. Pause 6 exact-recorded ID (recorded date): must serve own-1500006 or refuse, NEVER own-3003336.
				if got, ok := ask(idPause6, recDay); ok && got != "own-1500006" {
					t.Fatalf("pause6 exact: got WRONG marked answer %q, want own-1500006 or refuse", got)
				}
				// 3. Pause 4 recorded ID with moved date (today): must serve own-1500004 or refuse, NEVER own-3003336.
				if got, ok := ask(idPause4, liveDay); ok && got != "own-1500004" {
					t.Fatalf("pause4 moved-date: got WRONG marked answer %q, want own-1500004 or refuse", got)
				}
				// 4. ID recorded ONLY inside closed test T2: must refuse, NEVER own-3003336.
				if got, ok := ask(idInTestT2, recDay); ok && got != "own-1000002" {
					t.Fatalf("inTest T2: got WRONG marked answer %q, want refuse", got)
				}
				// 5. Counter-row: brand-new ID recorded nowhere MUST still get the marked row.
				if got, ok := ask(idBrandNew, recDay); !ok || got != "own-3003336" {
					t.Fatalf("counter brand-new ID: got ok=%v %q, want own-3003336", ok, got)
				}
			})
		}
	}
}

// TestMySQL_R22_MarkedRow_2139_ShortIDAndMarkedHost reproduces:
// rows (a) and (b) with >256 rows and a date in the query:
// - (a) short int id 42 marked in pause 3, id 43 recorded in pause 4, live
// id 43 with today's date: marked row steps aside (serves own-43 or refuses,
// never returns own-42).
// - (b) id 77 equal, marked host name worker-1, live (77, worker-2), while
// worker-2 is recorded with id 78: marked row ANSWERS (own-77), in both gap
// and open states.
func TestMySQL_R22_MarkedRow_2139_ShortIDAndMarkedHost(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	const recDay = "2026-12-27"
	const liveDay = "2026-12-28"

	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(0 * time.Minute), End: t0.Add(1 * time.Minute)},
		{TestCase: "T2", Start: t0.Add(10 * time.Minute), End: t0.Add(11 * time.Minute)},
		{TestCase: "T3", Start: t0.Add(20 * time.Minute), End: t0.Add(21 * time.Minute)},
		{TestCase: "T4", Start: t0.Add(30 * time.Minute), End: t0.Add(31 * time.Minute)},
	}
	pauseAt := []time.Time{
		t0.Add(2 * time.Minute),  // pause 1
		t0.Add(12 * time.Minute), // pause 2
		t0.Add(22 * time.Minute), // pause 3
		t0.Add(32 * time.Minute), // pause 4
	}

	t.Run("row_a_short_id_42_marked_43_pause4_today", func(t *testing.T) {
		const prepSQL = "SELECT value FROM short_items WHERE id=? AND made<?"
		for _, state := range []string{"gap", "open"} {
			t.Run(state, func(t *testing.T) {
				var allMocks []*models.Mock
				var poolP1to3, allBg []string
				var seq int64 = 1
				add := func(name string, id int64, row string, ts time.Time, marked, inP1to3 bool) {
					m := mkCountedSelectExecMock(name, prepSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeLongLong), Value: id},
						{Type: uint16(mysql.FieldTypeVarString), Value: recDay},
					}, row, ts, seq)
					seq++
					if marked {
						m.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}
					}
					m.Spec.Metadata["database"] = "shop"
					m.Spec.Metadata["connID"] = "c1"
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					allMocks = append(allMocks, m)
					allBg = append(allBg, name)
					if inP1to3 {
						poolP1to3 = append(poolP1to3, name)
					}
				}
				for i := 0; i < 270; i++ {
					p := i % 4
					id := int64(1000 + i)
					add(fmt.Sprintf("ra-%03d", i), id, fmt.Sprintf("own-%d", id), pauseAt[p].Add(time.Duration(i)*time.Millisecond), false, p < 3)
				}
				add("ra-p3-42-marked", 42, "own-42", pauseAt[2].Add(500*time.Millisecond), true, true)
				add("ra-p4-43", 43, "own-43", pauseAt[3].Add(500*time.Millisecond), false, false)

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				mm.SeedRecordedWindows(windows)
				disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
				if err != nil {
					t.Fatalf("NewDiskMocksWithBudget: %v", err)
				}
				t.Cleanup(func() { _ = disk.Close() })
				disk.SetIndexBudget(64 << 20)
				disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
				for _, m := range allMocks {
					if err := disk.Add(m); err != nil {
						t.Fatalf("disk.Add: %v", err)
					}
				}
				if err := disk.Flush(); err != nil {
					t.Fatalf("disk.Flush: %v", err)
				}
				disk.Finalize()
				winNames := poolP1to3
				if state == "open" {
					winNames = allBg
				}
				pw, err := proxy.NewExactPoolWindow(disk, 64<<10, winNames, false, t0, zap.NewNop())
				if err != nil {
					t.Fatalf("NewExactPoolWindow: %v", err)
				}
				mm.SetExactPoolWindow(pw)
				mm.SetRecordedAll(disk.RangeAll)
				mm.SetRecordingSource(disk.RangeKeys)
				mm.SetAppStartRecordingSource(disk.RangeKeys)
				mm.SetRecordedOfKind(disk.RangeKind)
				mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(2*time.Hour))
				ks := dynamicval.NewKnownSet()
				ks.Freeze()
				mm.SetInboundOrigin(ks, false)
				for _, tc := range []struct {
					name string
					end  time.Time
				}{{"T1", windows[0].End}, {"T2", windows[1].End}, {"T3", windows[2].End}} {
					mm.ServeExactTest(tc.name, nil)
					mm.ReleaseExactTest(tc.name, tc.end)
				}
				if state == "gap" {
					mm.ServeExactPool("gap3", poolP1to3)
				} else {
					mm.ServeExactWorker(allBg)
					mm.ServeExactTest("T4", []*models.Mock{})
				}

				req, dc := mkPauseExecLive(prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeLongLong), Value: int64(43)},
					{Type: uint16(mysql.FieldTypeVarString), Value: liveDay},
				})
				dc.Database = "shop"
				resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err == nil && ok && resp != nil && firstRowString(resp) == "own-42" {
					t.Fatalf("%s: id=43 with today's date got marked row own-42, marked row must step aside", state)
				}
			})
		}
	})

	t.Run("row_b_id_77_marked_host_worker1_live_worker2_answers", func(t *testing.T) {
		const prepSQL = "SELECT value FROM worker_jobs WHERE id=? AND host=? AND made<?"
		for _, state := range []string{"gap", "open"} {
			t.Run(state, func(t *testing.T) {
				var allMocks []*models.Mock
				var poolP1to3, allBg []string
				var seq int64 = 1
				add := func(name string, id int64, host, row string, ts time.Time, marked, inP1to3 bool) {
					m := mkCountedSelectExecMock(name, prepSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeLongLong), Value: id},
						{Type: uint16(mysql.FieldTypeVarString), Value: host},
						{Type: uint16(mysql.FieldTypeVarString), Value: recDay},
					}, row, ts, seq)
					seq++
					if marked {
						m.Spec.ReqBodyNoise = map[string][]string{"body.parameters.1.value": {}}
					}
					m.Spec.Metadata["database"] = "shop"
					m.Spec.Metadata["connID"] = "c1"
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					allMocks = append(allMocks, m)
					allBg = append(allBg, name)
					if inP1to3 {
						poolP1to3 = append(poolP1to3, name)
					}
				}
				for i := 0; i < 270; i++ {
					p := i % 4
					id := int64(2000 + i)
					add(fmt.Sprintf("rb-%03d", i), id, fmt.Sprintf("worker-%d", 10+i%5), fmt.Sprintf("own-%d", id), pauseAt[p].Add(time.Duration(i)*time.Millisecond), false, p < 3)
				}
				add("rb-p3-77-marked", 77, "worker-1", "own-77", pauseAt[2].Add(500*time.Millisecond), true, true)
				add("rb-p4-78-worker2", 78, "worker-2", "own-78", pauseAt[3].Add(500*time.Millisecond), false, false)

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				mm.SeedRecordedWindows(windows)
				disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
				if err != nil {
					t.Fatalf("NewDiskMocksWithBudget: %v", err)
				}
				t.Cleanup(func() { _ = disk.Close() })
				disk.SetIndexBudget(64 << 20)
				disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
				for _, m := range allMocks {
					if err := disk.Add(m); err != nil {
						t.Fatalf("disk.Add: %v", err)
					}
				}
				if err := disk.Flush(); err != nil {
					t.Fatalf("disk.Flush: %v", err)
				}
				disk.Finalize()
				winNames := poolP1to3
				if state == "open" {
					winNames = allBg
				}
				pw, err := proxy.NewExactPoolWindow(disk, 64<<10, winNames, false, t0, zap.NewNop())
				if err != nil {
					t.Fatalf("NewExactPoolWindow: %v", err)
				}
				mm.SetExactPoolWindow(pw)
				mm.SetRecordedAll(disk.RangeAll)
				mm.SetRecordingSource(disk.RangeKeys)
				mm.SetAppStartRecordingSource(disk.RangeKeys)
				mm.SetRecordedOfKind(disk.RangeKind)
				mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(2*time.Hour))
				ks := dynamicval.NewKnownSet()
				ks.Freeze()
				mm.SetInboundOrigin(ks, false)
				for _, tc := range []struct {
					name string
					end  time.Time
				}{{"T1", windows[0].End}, {"T2", windows[1].End}, {"T3", windows[2].End}} {
					mm.ServeExactTest(tc.name, nil)
					mm.ReleaseExactTest(tc.name, tc.end)
				}
				if state == "gap" {
					mm.ServeExactPool("gap3", poolP1to3)
				} else {
					mm.ServeExactWorker(allBg)
					mm.ServeExactTest("T4", []*models.Mock{})
				}

				req, dc := mkPauseExecLive(prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeLongLong), Value: int64(77)},
					{Type: uint16(mysql.FieldTypeVarString), Value: "worker-2"},
					{Type: uint16(mysql.FieldTypeVarString), Value: recDay},
				})
				dc.Database = "shop"
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				// Per INBOX 13:48 #3 + 13:55 #3 (LMP:1299, [vmone] YES 11:21):
				// both in a pause (gap) and in an open test with 0 own recordings
				// of this shape (T4), repeating multi-distinct hosts across pauses
				// (5 hosts x 54 each) refuse a learned mark (v3.13.23 also refuses
				// unmarked worker-1 -> worker-2).
				if err != nil || ok || resp != nil {
					t.Fatalf("%s: id=77 with learned-marked repeating host worker-1 and live worker-2 MUST refuse, got ok=%v resp=%v err=%v miss=%s", state, ok, resp, err, miss)
				}

				// User-marked host (keploy.yml / console noise) MUST still answer
				// own-77 in both gap and open states.
				userNoise := map[string][]string{"body.parameters.1.value": nil}
				uResp, uOK, uMiss, uErr := replayer.MatchWithEngineAndUserNoiseForTest(ctx, zap.NewNop(), req, mm, dc, nil, userNoise)
				if uErr != nil || !uOK || uResp == nil || firstRowString(uResp) != "own-77" {
					t.Fatalf("%s: id=77 with USER-marked host MUST answer own-77, got ok=%v resp=%v err=%v miss=%s", state, uOK, uResp, uErr, uMiss)
				}
			})
		}
	})

	// Sibling green row required beside row_b: one single host in the whole set
	// (worker-1 on every recording) + a new host live (worker-2) -> answered in
	// both gap and open states (Rule 5 allows single-value constant fields).
	t.Run("row_b_single_host_in_set_new_host_live_answers", func(t *testing.T) {
		const prepSQL = "SELECT value FROM worker_jobs_single WHERE id=? AND host=? AND made<?"
		for _, state := range []string{"gap", "open"} {
			t.Run(state, func(t *testing.T) {
				var allMocks []*models.Mock
				var poolP1to3, allBg []string
				var seq int64 = 1
				add := func(name string, id int64, host, row string, ts time.Time, marked, inP1to3 bool) {
					m := mkCountedSelectExecMock(name, prepSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeLongLong), Value: id},
						{Type: uint16(mysql.FieldTypeVarString), Value: host},
						{Type: uint16(mysql.FieldTypeVarString), Value: recDay},
					}, row, ts, seq)
					seq++
					if marked {
						m.Spec.ReqBodyNoise = map[string][]string{"body.parameters.1.value": {}}
					}
					m.Spec.Metadata["database"] = "shop"
					m.Spec.Metadata["connID"] = "c1"
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					allMocks = append(allMocks, m)
					allBg = append(allBg, name)
					if inP1to3 {
						poolP1to3 = append(poolP1to3, name)
					}
				}
				for i := 0; i < 270; i++ {
					p := i % 4
					id := int64(2000 + i)
					add(fmt.Sprintf("rbs-%03d", i), id, "worker-1", fmt.Sprintf("own-%d", id), pauseAt[p].Add(time.Duration(i)*time.Millisecond), false, p < 3)
				}
				add("rbs-p3-77-marked", 77, "worker-1", "own-77", pauseAt[2].Add(500*time.Millisecond), true, true)

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				mm.SeedRecordedWindows(windows)
				disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
				if err != nil {
					t.Fatalf("NewDiskMocksWithBudget: %v", err)
				}
				t.Cleanup(func() { _ = disk.Close() })
				disk.SetIndexBudget(64 << 20)
				disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
				for _, m := range allMocks {
					if err := disk.Add(m); err != nil {
						t.Fatalf("disk.Add: %v", err)
					}
				}
				if err := disk.Flush(); err != nil {
					t.Fatalf("disk.Flush: %v", err)
				}
				disk.Finalize()
				winNames := poolP1to3
				if state == "open" {
					winNames = allBg
				}
				pw, err := proxy.NewExactPoolWindow(disk, 64<<10, winNames, false, t0, zap.NewNop())
				if err != nil {
					t.Fatalf("NewExactPoolWindow: %v", err)
				}
				mm.SetExactPoolWindow(pw)
				mm.SetRecordedAll(disk.RangeAll)
				mm.SetRecordingSource(disk.RangeKeys)
				mm.SetAppStartRecordingSource(disk.RangeKeys)
				mm.SetRecordedOfKind(disk.RangeKind)
				mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(2*time.Hour))
				ks := dynamicval.NewKnownSet()
				ks.Freeze()
				mm.SetInboundOrigin(ks, false)
				for _, tc := range []struct {
					name string
					end  time.Time
				}{{"T1", windows[0].End}, {"T2", windows[1].End}, {"T3", windows[2].End}} {
					mm.ServeExactTest(tc.name, nil)
					mm.ReleaseExactTest(tc.name, tc.end)
				}
				if state == "gap" {
					mm.ServeExactPool("gap3", poolP1to3)
				} else {
					mm.ServeExactWorker(allBg)
					mm.ServeExactTest("T4", []*models.Mock{})
				}

				req, dc := mkPauseExecLive(prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeLongLong), Value: int64(77)},
					{Type: uint16(mysql.FieldTypeVarString), Value: "worker-2"},
					{Type: uint16(mysql.FieldTypeVarString), Value: recDay},
				})
				dc.Database = "shop"
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil || !ok || resp == nil || firstRowString(resp) != "own-77" {
					t.Fatalf("%s: single-host-in-set + live worker-2 MUST answer own-77, got ok=%v resp=%v err=%v miss=%s", state, ok, resp, err, miss)
				}
			})
		}
	})
}

// TestMySQL_R23_B1_MultiPauseMarkedNewIDStillAnswersInGap verifies
// ): when >256 rows have marked reads in BOTH pause 3 and
// pause 4 (pause 4 outside ExactPoolWindow -> hydrateOne returns nil), a
// brand-new ID in gap after T3 MUST STILL answer rather than being refused by
// sawUnwindowed.
func TestMySQL_R23_B1_MultiPauseMarkedNewIDStillAnswersInGap(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	recDay := "2026-12-27"
	liveDay := "2026-12-28"
	const prepSQL = "SELECT value FROM mark_multipause WHERE id=? AND made<?"

	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		{TestCase: "T2", Start: t0.Add(40 * time.Second), End: t0.Add(45 * time.Second)},
		{TestCase: "T3", Start: t0.Add(70 * time.Second), End: t0.Add(75 * time.Second)},
		{TestCase: "T4", Start: t0.Add(100 * time.Second), End: t0.Add(105 * time.Second)},
	}
	pauseAt := []time.Time{
		t0.Add(20 * time.Second),
		t0.Add(50 * time.Second),
		t0.Add(80 * time.Second),
		t0.Add(110 * time.Second),
	}

	var allMocks []*models.Mock
	var poolP1to3 []string
	var seq int64 = 1
	add := func(name string, id int64, row string, ts time.Time, marked, inP1to3 bool) {
		m := mkCountedSelectExecMock(name, prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: id},
			{Type: uint16(mysql.FieldTypeVarString), Value: recDay},
		}, row, ts, seq)
		seq++
		if marked {
			m.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}
		}
		m.Spec.Metadata["database"] = "shop"
		m.Spec.Metadata["connID"] = "c1"
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		allMocks = append(allMocks, m)
		if inP1to3 {
			poolP1to3 = append(poolP1to3, name)
		}
	}
	for i := 0; i < 270; i++ {
		p := i % 4
		id := int64(3100 + i)
		add(fmt.Sprintf("mp-%03d", i), id, fmt.Sprintf("own-%d", id), pauseAt[p].Add(time.Duration(i)*time.Millisecond), false, p < 3)
	}
	// Marked rows in BOTH pause 3 (in ExactPoolWindow) AND pause 4 (outside ExactPoolWindow).
	add("mp-p3-marked", 42, "own-42-marked", pauseAt[2].Add(500*time.Millisecond), true, true)
	add("mp-p4-marked", 43, "own-43-marked", pauseAt[3].Add(500*time.Millisecond), true, false)

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	mm.SeedRecordedWindows(windows)
	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(64 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	for _, m := range allMocks {
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add: %v", err)
		}
	}
	if err := disk.Flush(); err != nil {
		t.Fatalf("disk.Flush: %v", err)
	}
	disk.Finalize()
	pw, err := proxy.NewExactPoolWindow(disk, 64<<10, poolP1to3, false, t0, zap.NewNop())
	if err != nil {
		t.Fatalf("NewExactPoolWindow: %v", err)
	}
	mm.SetExactPoolWindow(pw)
	mm.SetRecordedAll(disk.RangeAll)
	mm.SetRecordingSource(disk.RangeKeys)
	mm.SetAppStartRecordingSource(disk.RangeKeys)
	mm.SetRecordedOfKind(disk.RangeKind)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(2*time.Hour))
	ks := dynamicval.NewKnownSet()
	ks.Freeze()
	mm.SetInboundOrigin(ks, false)
	for _, tc := range []struct {
		name string
		end  time.Time
	}{{"T1", windows[0].End}, {"T2", windows[1].End}, {"T3", windows[2].End}} {
		mm.ServeExactTest(tc.name, nil)
		mm.ReleaseExactTest(tc.name, tc.end)
	}
	mm.ServeExactPool("gap3", poolP1to3)

	req, dc := mkPauseExecLive(prepSQL, []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeLongLong), Value: int64(9999001)},
		{Type: uint16(mysql.FieldTypeVarString), Value: liveDay},
	})
	dc.Database = "shop"
	resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
	if err != nil || !ok || resp == nil || firstRowString(resp) != "own-42-marked" {
		t.Fatalf("brand-new ID in gap with marked rows in pause 3 & pause 4 MUST answer own-42-marked; got ok=%v err=%v miss=%s", ok, err, miss)
	}

	// 200 concurrent callers with 200 NEW IDs on ONE marked
	// read MUST ALL 200 be served (nobody uses the marked read up).
	var wg sync.WaitGroup
	var served200 atomic.Int64
	start := make(chan struct{})
	for c := 0; c < 200; c++ {
		wg.Add(1)
		go func(ci int) {
			defer wg.Done()
			<-start
			r200, dc200 := mkPauseExecLive(prepSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(9999100 + ci)},
				{Type: uint16(mysql.FieldTypeVarString), Value: liveDay},
			})
			dc200.Database = "shop"
			if resp200, ok200, _, err200 := replayer.MatchForTest(ctx, zap.NewNop(), r200, mm, dc200); err200 == nil && ok200 && resp200 != nil && firstRowString(resp200) == "own-42-marked" {
				served200.Add(1)
			}
		}(c)
	}
	close(start)
	wg.Wait()
	if served200.Load() != 200 {
		t.Fatalf("200 concurrent callers with 200 NEW IDs on ONE marked read: want 200/200 served, got %d/200", served200.Load())
	}
}

// TestMySQL_R23_B2_RowB_MarkedUUIDSiblingAnswers verifies
// ): when a marked field is a UUID (id=77, marked
// trace_id=uuid-1) and live asks (77, uuid-2) while (78, uuid-2) is recorded
// in pause 4 and (79, uuid-2) is recorded in closed test T1, single-UUID
// presence MUST NOT reject own-77 because NO other recording fits (77, uuid-2)
// without a mark.
func TestMySQL_R23_B2_RowB_MarkedUUIDSiblingAnswers(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	recDay := "2026-12-27"
	liveDay := "2026-12-28"
	const prepSQL = "SELECT value FROM trace_jobs WHERE id=? AND trace_id=? AND made<?"

	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		{TestCase: "T2", Start: t0.Add(40 * time.Second), End: t0.Add(45 * time.Second)},
		{TestCase: "T3", Start: t0.Add(70 * time.Second), End: t0.Add(75 * time.Second)},
		{TestCase: "T4", Start: t0.Add(100 * time.Second), End: t0.Add(105 * time.Second)},
	}
	pauseAt := []time.Time{
		t0.Add(20 * time.Second),
		t0.Add(50 * time.Second),
		t0.Add(80 * time.Second),
		t0.Add(110 * time.Second),
	}
	uuid1 := r11UUID(8800001)
	uuid2 := r11UUID(8800002)

	for _, state := range []string{"gap", "open"} {
		t.Run(state, func(t *testing.T) {
			var allMocks []*models.Mock
			var poolP1to3, allBg []string
			var seq int64 = 1
			add := func(name string, id int64, traceID, row string, ts time.Time, marked, inP1to3, inT1 bool) {
				m := mkCountedSelectExecMock(name, prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeLongLong), Value: id},
					{Type: uint16(mysql.FieldTypeVarString), Value: traceID},
					{Type: uint16(mysql.FieldTypeVarString), Value: recDay},
				}, row, ts, seq)
				seq++
				if marked {
					m.Spec.ReqBodyNoise = map[string][]string{"body.parameters.1.value": {}}
				}
				m.Spec.Metadata["database"] = "shop"
				m.Spec.Metadata["connID"] = "c1"
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				if inT1 {
					m.TestModeInfo.IsFiltered = true
				}
				allMocks = append(allMocks, m)
				if !inT1 {
					allBg = append(allBg, name)
					if inP1to3 {
						poolP1to3 = append(poolP1to3, name)
					}
				}
			}
			for i := 0; i < 270; i++ {
				p := i % 4
				id := int64(4000 + i)
				add(fmt.Sprintf("tu-%03d", i), id, r11UUID(8810000+i), fmt.Sprintf("own-%d", id), pauseAt[p].Add(time.Duration(i)*time.Millisecond), false, p < 3, false)
			}
			add("tu-p3-77-marked", 77, uuid1, "own-77", pauseAt[2].Add(500*time.Millisecond), true, true, false)
			add("tu-p4-78-uuid2", 78, uuid2, "own-78", pauseAt[3].Add(500*time.Millisecond), false, false, false)
			add("tu-t1-79-uuid2", 79, uuid2, "own-79", windows[0].Start.Add(time.Second), false, false, true)

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mm.SeedRecordedWindows(windows)
			disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(64 << 20)
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
			for _, m := range allMocks {
				if err := disk.Add(m); err != nil {
					t.Fatalf("disk.Add: %v", err)
				}
			}
			if err := disk.Flush(); err != nil {
				t.Fatalf("disk.Flush: %v", err)
			}
			disk.Finalize()
			winNames := poolP1to3
			if state == "open" {
				winNames = allBg
			}
			pw, err := proxy.NewExactPoolWindow(disk, 64<<10, winNames, false, t0, zap.NewNop())
			if err != nil {
				t.Fatalf("NewExactPoolWindow: %v", err)
			}
			mm.SetExactPoolWindow(pw)
			mm.SetRecordedAll(disk.RangeAll)
			mm.SetRecordingSource(disk.RangeKeys)
			mm.SetAppStartRecordingSource(disk.RangeKeys)
			mm.SetRecordedOfKind(disk.RangeKind)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(2*time.Hour))
			ks := dynamicval.NewKnownSet()
			ks.Freeze()
			mm.SetInboundOrigin(ks, false)
			for _, tc := range []struct {
				name string
				end  time.Time
			}{{"T1", windows[0].End}, {"T2", windows[1].End}, {"T3", windows[2].End}} {
				mm.ServeExactTest(tc.name, nil)
				mm.ReleaseExactTest(tc.name, tc.end)
			}
			if state == "gap" {
				mm.ServeExactPool("gap3", poolP1to3)
			} else {
				mm.ServeExactWorker(allBg)
				mm.ServeExactTest("T4", []*models.Mock{})
			}

			callDay := liveDay
			if state == "open" {
				// open test preserves 081567c1 behaviour.
				callDay = recDay
			}
			req, dc := mkPauseExecLive(prepSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(77)},
				{Type: uint16(mysql.FieldTypeVarString), Value: uuid2},
				{Type: uint16(mysql.FieldTypeVarString), Value: callDay},
			})
			dc.Database = "shop"
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			// Per INBOX 13:48 #3 + 13:55 #3 + 13:59 #1 (LMP:1299, [vmone] YES 11:21):
			// uuid-2 repeats across two windows (pause 4 + closed test T1), so
			// both in a pause (gap) and in an open test with 0 own recordings
			// (T4), the learned mark MUST refuse (v3.13.23 also refuses
			// swapping uuid1 -> uuid2).
			if err != nil || ok || resp != nil {
				t.Fatalf("%s: (77, uuid-2, %s) MUST refuse because uuid-2 repeats in pause 4 and T1; got ok=%v resp=%v err=%v miss=%s", state, callDay, ok, resp, err, miss)
			}
		})
	}
}

// TestMySQL_R23_B2_SmallShapeMovedDateRowAStepsAside verifies:
// on small shapes (<=256 rows, below ShapeBucketIndex threshold), a marked row
// in pause 3 MUST step aside for an ID recorded in pause 4 or closed test T1
// even when the live call carries today's moved calendar date (both gap & open,
// both COM_STMT_EXECUTE & COM_QUERY), while still answering a brand-new ID.
func TestMySQL_R23_B2_SmallShapeMovedDateRowAStepsAside(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	recDay := "2026-12-27"
	liveDay := "2026-12-28"
	const prepSQL = "SELECT value FROM small_marked WHERE id=? AND made<?"

	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		{TestCase: "T2", Start: t0.Add(40 * time.Second), End: t0.Add(45 * time.Second)},
		{TestCase: "T3", Start: t0.Add(70 * time.Second), End: t0.Add(75 * time.Second)},
		{TestCase: "T4", Start: t0.Add(100 * time.Second), End: t0.Add(105 * time.Second)},
	}
	pauseAt := []time.Time{
		t0.Add(20 * time.Second),
		t0.Add(50 * time.Second),
		t0.Add(80 * time.Second),
		t0.Add(110 * time.Second),
	}

	for _, form := range []string{"exec", "query"} {
		for _, state := range []string{"gap", "open"} {
			t.Run(form+"/"+state, func(t *testing.T) {
				var allMocks []*models.Mock
				var poolP1to3, allBg []string
				var seq int64 = 1
				add := func(name string, id int64, row string, ts time.Time, marked, inP1to3, inT1 bool) {
					var m *models.Mock
					if form == "exec" {
						m = mkCountedSelectExecMock(name, prepSQL, []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeLongLong), Value: id},
							{Type: uint16(mysql.FieldTypeVarString), Value: recDay},
						}, row, ts, seq)
						if marked {
							m.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}
						}
					} else {
						q := fmt.Sprintf("SELECT value FROM small_marked WHERE id=%d AND made<'%s'", id, recDay)
						m = mkCountedSelectQueryMock(name, q, row, ts, seq)
						if marked {
							m.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}}
						}
					}
					seq++
					m.Spec.Metadata["database"] = "shop"
					m.Spec.Metadata["connID"] = "c1"
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					if inT1 {
						m.TestModeInfo.IsFiltered = true
					}
					allMocks = append(allMocks, m)
					if !inT1 {
						allBg = append(allBg, name)
						if inP1to3 {
							poolP1to3 = append(poolP1to3, name)
						}
					}
				}
				// Small shape: only 20 rows (well below 256 ShapeBucket threshold).
				for i := 0; i < 16; i++ {
					p := i % 4
					id := int64(500 + i)
					add(fmt.Sprintf("sm-%02d", i), id, fmt.Sprintf("own-%d", id), pauseAt[p].Add(time.Duration(i)*time.Millisecond), false, p < 3, false)
				}
				add("sm-p3-42-marked", 42, "own-42", pauseAt[2].Add(500*time.Millisecond), true, true, false)
				add("sm-p4-43", 43, "own-43", pauseAt[3].Add(500*time.Millisecond), false, false, false)
				add("sm-t1-44", 44, "own-44", windows[0].Start.Add(time.Second), false, false, true)

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				mm.SeedRecordedWindows(windows)
				disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
				if err != nil {
					t.Fatalf("NewDiskMocksWithBudget: %v", err)
				}
				t.Cleanup(func() { _ = disk.Close() })
				disk.SetIndexBudget(64 << 20)
				disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
				for _, m := range allMocks {
					if err := disk.Add(m); err != nil {
						t.Fatalf("disk.Add: %v", err)
					}
				}
				if err := disk.Flush(); err != nil {
					t.Fatalf("disk.Flush: %v", err)
				}
				disk.Finalize()
				winNames := poolP1to3
				if state == "open" {
					winNames = allBg
				}
				pw, err := proxy.NewExactPoolWindow(disk, 64<<10, winNames, false, t0, zap.NewNop())
				if err != nil {
					t.Fatalf("NewExactPoolWindow: %v", err)
				}
				mm.SetExactPoolWindow(pw)
				mm.SetRecordedAll(disk.RangeAll)
				mm.SetRecordingSource(disk.RangeKeys)
				mm.SetAppStartRecordingSource(disk.RangeKeys)
				mm.SetRecordedOfKind(disk.RangeKind)
				mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(2*time.Hour))
				ks := dynamicval.NewKnownSet()
				ks.Freeze()
				mm.SetInboundOrigin(ks, false)
				for _, tc := range []struct {
					name string
					end  time.Time
				}{{"T1", windows[0].End}, {"T2", windows[1].End}, {"T3", windows[2].End}} {
					mm.ServeExactTest(tc.name, nil)
					mm.ReleaseExactTest(tc.name, tc.end)
				}
				if state == "gap" {
					mm.ServeExactPool("gap3", poolP1to3)
				} else {
					mm.ServeExactWorker(allBg)
					mm.ServeExactTest("T4", []*models.Mock{})
				}

				callID := func(id int64, day string) (*mysql.Response, bool, error) {
					var req mysql.Request
					var dc *wire.DecodeContext
					if form == "exec" {
						req, dc = mkPauseExecLive(prepSQL, []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeLongLong), Value: id},
							{Type: uint16(mysql.FieldTypeVarString), Value: day},
						})
					} else {
						req, dc = mkPauseQueryLive(fmt.Sprintf("SELECT value FROM small_marked WHERE id=%d AND made<'%s'", id, day))
					}
					dc.Database = "shop"
					resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					return resp, ok, err
				}

				// Pause-4 id=43 and closed-T1 id=44 with today's moved date MUST NOT get marked own-42.
				for _, recID := range []int64{43, 44} {
					resp, ok, err := callID(recID, liveDay)
					if err == nil && ok && resp != nil && firstRowString(resp) == "own-42" {
						t.Fatalf("%s/%s small shape: recorded id=%d + liveDay got marked row own-42, must step aside", form, state, recID)
					}
				}
				// Control in gap.
				if state == "gap" {
					resp, ok, err := callID(9999, liveDay)
					if err != nil || !ok || resp == nil || firstRowString(resp) != "own-42" {
						t.Fatalf("%s/%s small shape control: brand-new id=9999 MUST answer own-42; got ok=%v err=%v", form, state, ok, err)
					}
				}
			})
		}
	}
}

// TestMySQL_R23_2157_DateOnlyMarkRefusesNeverRecordedID verifies:
// a date-only noise mark on COM_STMT_EXECUTE (body.parameters.1.value) frees
// ONLY the date parameter; unmarked param 0 (id) MUST still be compared, so a
// never-recorded ID MUST be refused rather than answered by outsideSecondLook.
func TestMySQL_R23_2157_DateOnlyMarkRefusesNeverRecordedID(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	recDay := "2026-12-27"
	liveDay := "2026-12-28"
	const prepSQL = "SELECT value FROM date_only_mark WHERE id=? AND made<?"

	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		{TestCase: "T2", Start: t0.Add(40 * time.Second), End: t0.Add(45 * time.Second)},
	}
	p1 := mkCountedSelectExecMock("dm-p1-42", prepSQL, []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeLongLong), Value: int64(42)},
		{Type: uint16(mysql.FieldTypeVarString), Value: recDay},
	}, "own-42", t0.Add(20*time.Second), 1)
	p1.Spec.ReqBodyNoise = map[string][]string{"body.parameters.1.value": {}}
	p1.Spec.Metadata["database"] = "shop"
	p1.Spec.Metadata["connID"] = "c1"
	p1.TestModeInfo.Lifetime = models.LifetimePerTest

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	mm.SeedRecordedWindows(windows)
	mm.SetMocksWithWindow(nil, []*models.Mock{p1}, models.BaseTime, t0.Add(2*time.Hour))
	ks := dynamicval.NewKnownSet()
	ks.Freeze()
	mm.SetInboundOrigin(ks, false)
	mm.ServeExactTest("T1", nil)
	mm.ReleaseExactTest("T1", windows[0].End)
	mm.ServeExactPool("gap1", []string{p1.Name})

	// Never-recorded ID 8900100 with date-only mark MUST BE REFUSED.
	reqNew, dcNew := mkPauseExecLive(prepSQL, []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeLongLong), Value: int64(8900100)},
		{Type: uint16(mysql.FieldTypeVarString), Value: liveDay},
	})
	dcNew.Database = "shop"
	if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqNew, mm, dcNew); err == nil && ok && resp != nil {
		t.Fatalf("date-only marked COM_STMT_EXECUTE wrongly answered never-recorded id=8900100 with %q; MUST refuse", firstRowString(resp))
	}

	// Control: recorded ID 42 with today's moved date STILL answers own-42.
	reqRec, dcRec := mkPauseExecLive(prepSQL, []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeLongLong), Value: int64(42)},
		{Type: uint16(mysql.FieldTypeVarString), Value: liveDay},
	})
	dcRec.Database = "shop"
	if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqRec, mm, dcRec); err != nil || !ok || resp == nil || firstRowString(resp) != "own-42" {
		t.Fatalf("date-only marked COM_STMT_EXECUTE control id=42 MUST answer own-42; got ok=%v err=%v miss=%s", ok, err, miss)
	}
}

// TestMySQL_TwoWorkerViewsReadWriteIsolated verifies
// (Audit 9): with two WorkerViewForTest views on one MockManager, read -> write
// on view 1 -> call on view 2 -> read on view 1 MUST return the written value,
// both inside an open test and at startup, and per-view unwrap stops at each
// scopedMockDb rather than collapsing sibling views onto the root store.
func TestMySQL_TwoWorkerViewsReadWriteIsolated(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)

	for _, mode := range []string{"startup", "open_test"} {
		t.Run(mode, func(t *testing.T) {
			orig := starts.Default
			fp := &fakeMySQLProc{byPID: map[uint32]fakeMySQLProcEntry{
				100: {parent: 1, birth: t0, prog: "suite.test"},
				101: {parent: 100, birth: t0.Add(10 * time.Millisecond), prog: "svc1"},
				102: {parent: 100, birth: t0.Add(20 * time.Millisecond), prog: "svc2"},
			}}
			starts.Default = starts.New(fp, 0)
			defer func() { starts.Default = orig }()

			starts.Default.SetTable("/suite", map[string]models.SetTable{
				"e2e/audit9-mysql": {
					Boots: map[string][]string{
						"svc1#1": {"v1-r1", "v1-w1", "v1-r2"},
						"svc2#1": {"v2-r1"},
					},
				},
			})
			starts.Default.Begin(100, "e2e/audit9-mysql", "/suite/e2e/audit9-mysql", true, t0.Add(5*time.Millisecond))

			q1 := "SELECT val FROM kv_audit9 WHERE k = 'p1'"
			w1 := "UPDATE kv_audit9 SET val = 'written-1' WHERE k = 'p1'"
			q2 := "SELECT val FROM kv_audit9 WHERE k = 'p2'"

			r1 := mkCountedSelectQueryMock("v1-r1", q1, "old-1", t0.Add(1*time.Second), 1)
			r1.Spec.Metadata["connID"] = "c1"
			r1.TestModeInfo.Lifetime = models.LifetimeSession

			wr := mkCountedSelectQueryMock("v1-w1", w1, "ok-1", t0.Add(2*time.Second), 2)
			wr.Spec.Metadata["connID"] = "c1"
			wr.TestModeInfo.Lifetime = models.LifetimeSession

			r2 := mkCountedSelectQueryMock("v1-r2", q1, "written-1", t0.Add(3*time.Second), 3)
			r2.Spec.Metadata["connID"] = "c1"
			r2.TestModeInfo.Lifetime = models.LifetimeSession

			v2r := mkCountedSelectQueryMock("v2-r1", q2, "svc2-ans", t0.Add(4*time.Second), 4)
			v2r.Spec.Metadata["connID"] = "c2"
			v2r.TestModeInfo.Lifetime = models.LifetimeSession

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			if mode == "open_test" {
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "T1", Start: t0.Add(500 * time.Millisecond), End: t0.Add(10 * time.Second)},
				})
				mm.SetMocksWithWindow([]*models.Mock{r1, wr, r2, v2r}, nil, t0.Add(500*time.Millisecond), t0.Add(10*time.Second))
			} else {
				mm.SetMocksWithWindow(nil, []*models.Mock{r1, wr, r2, v2r}, models.BaseTime, t0.Add(time.Hour))
			}
			mm.SetExactMatching(true)
			p := &proxy.Proxy{}
			view1 := p.WorkerViewForTest(101, mm)
			view2 := p.WorkerViewForTest(102, mm)

			// Verify per-view unwrap preserves distinct OutsidePoolRevision on view1 vs view2.
			rev1, ok1 := integrations.OutsidePoolRevision(view1, models.MySQL)
			rev2, ok2 := integrations.OutsidePoolRevision(view2, models.MySQL)
			if !ok1 || !ok2 || rev1 == rev2 {
				t.Fatalf("%s: expected distinct view OutsidePoolRevision (rev1=%d ok1=%v rev2=%d ok2=%v)", mode, rev1, ok1, rev2, ok2)
			}
			if w1 := replayer.MySQLWindowRevisionForTest(view1); w1[1] != rev1 {
				t.Fatalf("%s: mysqlWindowRevision(view1) unwrapped past scopedMockDb: got outRev=%d want view1 rev=%d", mode, w1[1], rev1)
			}
			if w2 := replayer.MySQLWindowRevisionForTest(view2); w2[1] != rev2 {
				t.Fatalf("%s: mysqlWindowRevision(view2) unwrapped past scopedMockDb: got outRev=%d want view2 rev=%d", mode, w2[1], rev2)
			}

			call := func(view integrations.MockMemDb, sqlText, want string) {
				t.Helper()
				req, dc := mkPauseQueryLive(sqlText)
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, view, dc)
				if err != nil || !ok || resp == nil || firstRowString(resp) != want {
					t.Fatalf("%s query %q: got ok=%v row=%q err=%v miss=%s, want %q", mode, sqlText, ok, firstRowString(resp), err, miss, want)
				}
			}

			// 1. view1 read -> old-1
			call(view1, q1, "old-1")
			// 2. view1 write -> ok-1
			call(view1, w1, "ok-1")
			// 3. view2 call -> svc2-ans
			call(view2, q2, "svc2-ans")
			// 4. view1 read -> written-1 (NOT rewound to old-1!)
			call(view1, q1, "written-1")
		})
	}
}

// TestMySQL_R24_2233_200NewIDsOneMarkedRead_SingleSharedDecode verifies
// with 200 concurrent callers sending 200 distinct brand-new IDs in
// gap against an off-heap >256 cohort containing ONE marked read, all 200
// callers are answered using ONE shared marked candidate slice (<= 2 disk
// decodes after index build, never 200 per-caller decodes, 0 slow-path walks).
func TestMySQL_R24_2233_200NewIDsOneMarkedRead_SingleSharedDecode(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	recDay := "2026-12-27"
	liveDay := "2026-12-28"
	const prepSQL = "SELECT value FROM mark_shared_200c WHERE id=? AND made<?"

	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(15 * time.Second)},
		{TestCase: "T2", Start: t0.Add(40 * time.Second), End: t0.Add(45 * time.Second)},
		{TestCase: "T3", Start: t0.Add(70 * time.Second), End: t0.Add(75 * time.Second)},
		{TestCase: "T4", Start: t0.Add(100 * time.Second), End: t0.Add(105 * time.Second)},
	}
	pauseAt := []time.Time{
		t0.Add(20 * time.Second),
		t0.Add(50 * time.Second),
		t0.Add(80 * time.Second),
		t0.Add(110 * time.Second),
	}

	var allMocks []*models.Mock
	var poolP1to3 []string
	var seq int64 = 1
	add := func(name string, id int64, row string, ts time.Time, marked, inP1to3 bool) {
		m := mkCountedSelectExecMock(name, prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: id},
			{Type: uint16(mysql.FieldTypeVarString), Value: recDay},
		}, row, ts, seq)
		seq++
		if marked {
			m.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}
		}
		m.Spec.Metadata["database"] = "shop"
		m.Spec.Metadata["connID"] = "c1"
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		allMocks = append(allMocks, m)
		if inP1to3 {
			poolP1to3 = append(poolP1to3, name)
		}
	}
	for i := 0; i < 6000; i++ {
		p := i % 4
		id := int64(5100 + i)
		add(fmt.Sprintf("sh-%04d", i), id, fmt.Sprintf("own-%d", id), pauseAt[p].Add(time.Duration(i)*time.Microsecond), false, p < 3)
	}
	add("sh-p3-marked", 42, "own-42-marked", pauseAt[2].Add(500*time.Millisecond), true, true)

	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(64 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	for _, m := range allMocks {
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add: %v", err)
		}
	}
	if err := disk.Flush(); err != nil {
		t.Fatalf("disk.Flush: %v", err)
	}
	disk.Finalize()

	var diskLoads atomic.Int64
	disk.SetOnLoad(func(*models.Mock) {
		diskLoads.Add(1)
	})
	var shapeRangeKeyCalls atomic.Int64
	countedRangeKeys := func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, k := range keys {
			if strings.HasPrefix(k, "my:s:") || strings.HasPrefix(k, "my:c:") {
				shapeRangeKeyCalls.Add(1)
				break
			}
		}
		return disk.RangeKeys(kind, keys, visit)
	}

	// 1-byte RAM cap forces every uncached hydration to decode from disk.
	pw, err := proxy.NewExactPoolWindow(disk, 1, poolP1to3, false, t0, zap.NewNop())
	if err != nil {
		t.Fatalf("NewExactPoolWindow: %v", err)
	}
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	mm.SeedRecordedWindows(windows)
	mm.SetExactPoolWindow(pw)
	mm.SetRecordedAll(disk.RangeAll)
	mm.SetRecordingSource(countedRangeKeys)
	mm.SetAppStartRecordingSource(countedRangeKeys)
	mm.SetRecordedOfKind(disk.RangeKind)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(2*time.Hour))
	ks := dynamicval.NewKnownSet()
	ks.Freeze()
	mm.SetInboundOrigin(ks, false)
	for _, tc := range []struct {
		name string
		end  time.Time
	}{{"T1", windows[0].End}, {"T2", windows[1].End}, {"T3", windows[2].End}} {
		mm.ServeExactTest(tc.name, nil)
		mm.ReleaseExactTest(tc.name, tc.end)
	}
	mm.ServeExactPool("gap3", poolP1to3)

	// Prime the ShapeBucketIndex once with a single new-ID call.
	req0, dc0 := mkPauseExecLive(prepSQL, []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeLongLong), Value: int64(8888000)},
		{Type: uint16(mysql.FieldTypeVarString), Value: liveDay},
	})
	dc0.Database = "shop"
	if resp0, ok0, miss0, err0 := replayer.MatchForTest(ctx, zap.NewNop(), req0, mm, dc0); err0 != nil || !ok0 || resp0 == nil || firstRowString(resp0) != "own-42-marked" {
		t.Fatalf("prime call want own-42-marked, got ok=%v err=%v miss=%s", ok0, err0, miss0)
	}

	// Now launch 200 concurrent callers with 200 distinct new IDs and count
	// both disk decodes and shape-level RangeKeys scans (must be 0 after prime).
	loadsBefore := diskLoads.Load()
	rangeBefore := shapeRangeKeyCalls.Load()
	slowBefore := replayer.MySQLShapeBucketSlowPathCallsForTest()
	var wg sync.WaitGroup
	var ok200 atomic.Int64
	start := make(chan struct{})
	for c := 0; c < 200; c++ {
		wg.Add(1)
		go func(ci int) {
			defer wg.Done()
			<-start
			req, dc := mkPauseExecLive(prepSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(8889000 + ci)},
				{Type: uint16(mysql.FieldTypeVarString), Value: liveDay},
			})
			dc.Database = "shop"
			if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err == nil && ok && resp != nil && firstRowString(resp) == "own-42-marked" {
				ok200.Add(1)
			}
		}(c)
	}
	close(start)
	wg.Wait()

	extraLoads := diskLoads.Load() - loadsBefore
	extraRangeKeys := shapeRangeKeyCalls.Load() - rangeBefore
	slowDelta := replayer.MySQLShapeBucketSlowPathCallsForTest() - slowBefore
	t.Logf("200 concurrent new IDs on 1 marked read: ok=%d/200 extraDiskDecodes=%d extraShapeRangeKeys=%d slowPath=%d", ok200.Load(), extraLoads, extraRangeKeys, slowDelta)
	if ok200.Load() != 200 {
		t.Fatalf("want 200/200 answered own-42-marked, got %d/200", ok200.Load())
	}
	if extraLoads > 2 {
		t.Fatalf("200 concurrent callers triggered %d disk decodes (want <= 2; ONE shared candidate list per shape)", extraLoads)
	}
	if extraRangeKeys != 0 {
		t.Fatalf("200 concurrent callers triggered %d shape-level RangeKeys scans (want 0; no per-caller 30k scan)", extraRangeKeys)
	}
	if slowDelta != 0 {
		t.Fatalf("200 concurrent callers triggered %d slowPath walks (want 0)", slowDelta)
	}
}

// TestMySQL_R24_2247_PollK1AndK3_200Callers_50Rounds_PresentPauseNeverOld
// reproduces: with 20 old answers
// in pause 1, 20 old answers in pause 2, and K (1 or 3) answers in the present
// pause 3 (none later), every exact read in pause 3 (between tests and with
// test 4 open) must follow the order:
//
//	unused present -> last used present -> older
//
// with claim and fallback under one lock, across small (match.go), big
// (shape_bucket_mysql.go / tryMySQLExactKeyBeforeShapeBucket), and giant
// (giant_exact_bucket.go) paths, both plain COM_QUERY and prepared
// COM_STMT_EXECUTE, including 50 rounds x 200 concurrent callers for K=1.
func TestMySQL_R24_2247_PollK1AndK3_200Callers_50Rounds_PresentPauseNeverOld(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(12 * time.Second)},
		{TestCase: "T2", Start: t0.Add(30 * time.Second), End: t0.Add(32 * time.Second)},
		{TestCase: "T3", Start: t0.Add(50 * time.Second), End: t0.Add(52 * time.Second)},
		{TestCase: "T4", Start: t0.Add(90 * time.Second), End: t0.Add(92 * time.Second)},
	}

	const pollSQL = "SELECT status FROM poll_jobs_r24 WHERE id = 42"
	const pollPrepSQL = "SELECT status FROM poll_jobs_r24 WHERE id = ?"
	pollParams := []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(42)}}

	buildPollSet := func(t *testing.T, k int, oldPerPause int, shapeFillers int, prepared bool, openT4 bool, ramCap int64) *proxy.MockManager {
		t.Helper()
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(64 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		makeMock := func(name, ans string, ts time.Time, sortOrd int64) *models.Mock {
			var m *models.Mock
			if prepared {
				m = mkCountedSelectExecMock(name, pollPrepSQL, pollParams, ans, ts, sortOrd)
			} else {
				m = r11QueryMock(name, pollSQL, ans, ts, sortOrd)
			}
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			return m
		}

		poolNames := make([]string, 0, oldPerPause*2+k+shapeFillers)
		sortOrd := int64(1)
		// Pause 1 (between T1 and T2): old answers
		for i := 0; i < oldPerPause; i++ {
			m := makeMock(fmt.Sprintf("p1-old-%04d", i), "old-p1", t0.Add(15*time.Second+time.Duration(i)*time.Millisecond), sortOrd)
			sortOrd++
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add p1: %v", err)
			}
			poolNames = append(poolNames, m.Name)
		}
		// Pause 2 (between T2 and T3): old answers
		for i := 0; i < oldPerPause; i++ {
			m := makeMock(fmt.Sprintf("p2-old-%04d", i), "old-p2", t0.Add(35*time.Second+time.Duration(i)*time.Millisecond), sortOrd)
			sortOrd++
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add p2: %v", err)
			}
			poolNames = append(poolNames, m.Name)
		}
		// Pause 3 (between T3 and T4): K present-pause answers
		for i := 0; i < k; i++ {
			m := makeMock(fmt.Sprintf("p3-cur-%04d", i), fmt.Sprintf("present-b%d", i+1), t0.Add(55*time.Second+time.Duration(i)*time.Millisecond), sortOrd)
			sortOrd++
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add p3: %v", err)
			}
			poolNames = append(poolNames, m.Name)
		}
		// Optional shape fillers to cross >256 big-shape threshold
		for i := 0; i < shapeFillers; i++ {
			var m *models.Mock
			ts := t0.Add(16*time.Second + time.Duration(i)*time.Millisecond)
			if prepared {
				m = mkCountedSelectExecMock(fmt.Sprintf("fill-%04d", i), pollPrepSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(10000 + i)}}, "other", ts, sortOrd)
			} else {
				m = r11QueryMock(fmt.Sprintf("fill-%04d", i), fmt.Sprintf("SELECT status FROM poll_jobs_r24 WHERE id = %d", 10000+i), "other", ts, sortOrd)
			}
			sortOrd++
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add fill: %v", err)
			}
			poolNames = append(poolNames, m.Name)
		}
		if err := disk.Flush(); err != nil {
			t.Fatalf("disk.Flush: %v", err)
		}
		disk.Finalize()

		pw, err := proxy.NewExactPoolWindow(disk, ramCap, poolNames, false, t0, zap.NewNop())
		if err != nil {
			t.Fatalf("NewExactPoolWindow: %v", err)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows(windows)
		mm.SetExactPoolWindow(pw)
		mm.SetRecordedAll(disk.RangeAll)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SetAppStartRecordingSource(disk.RangeKeys)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(2*time.Hour))
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		for _, tc := range []struct {
			name string
			end  time.Time
		}{{"T1", windows[0].End}, {"T2", windows[1].End}, {"T3", windows[2].End}} {
			mm.ServeExactTest(tc.name, nil)
			mm.ReleaseExactTest(tc.name, tc.end)
		}
		if openT4 {
			mm.ServeExactWorker(poolNames)
			mm.ServeExactTest("T4", nil)
		} else {
			mm.ServeExactPool("gap3", poolNames)
		}
		return mm
	}

	callOne := func(mm *proxy.MockManager, prepared bool) (string, bool, string, error) {
		var req mysql.Request
		var dc *wire.DecodeContext
		if prepared {
			req, dc = mkPauseExecLive(pollPrepSQL, pollParams)
		} else {
			req, dc = mkPauseQueryLive(pollSQL)
		}
		dc.Database = "shop"
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || !ok || resp == nil {
			return "", ok, miss, err
		}
		return firstRowString(resp), true, "", nil
	}

	// 1. K=1, 200 concurrent callers, 50 rounds (gap + open, plain + prepared, small + big)
	for _, tc := range []struct {
		name     string
		prepared bool
		openT4   bool
		fillers  int
		rounds   int
		ramCap   int64
	}{
		{name: "small_plain_gap_K1_50x200", prepared: false, openT4: false, fillers: 0, rounds: 50, ramCap: 64 << 20},
		{name: "small_prep_gap_K1_50x200", prepared: true, openT4: false, fillers: 0, rounds: 50, ramCap: 64 << 20},
		{name: "small_plain_open_K1_10x200", prepared: false, openT4: true, fillers: 0, rounds: 10, ramCap: 64 << 20},
		{name: "small_prep_open_K1_10x200", prepared: true, openT4: true, fillers: 0, rounds: 10, ramCap: 64 << 20},
		{name: "big_prep_gap_K1_10x200", prepared: true, openT4: false, fillers: 350, rounds: 10, ramCap: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var totalOld atomic.Int64
			var totalMiss atomic.Int64
			for round := 0; round < tc.rounds; round++ {
				mm := buildPollSet(t, 1, 20, tc.fillers, tc.prepared, tc.openT4, tc.ramCap)
				var wg sync.WaitGroup
				start := make(chan struct{})
				for c := 0; c < 200; c++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						ans, ok, _, err := callOne(mm, tc.prepared)
						if err != nil || !ok {
							totalMiss.Add(1)
							return
						}
						if ans != "present-b1" {
							totalOld.Add(1)
						}
					}()
				}
				close(start)
				wg.Wait()
				if totalOld.Load() > 0 || totalMiss.Load() > 0 {
					t.Fatalf("round %d: old=%d miss=%d (want 0 old and 0 miss across 50x200 callers)", round, totalOld.Load(), totalMiss.Load())
				}
			}
		})
	}

	// 2. K=3 sequential 5 calls (must advance b1->b2->b3->b3->b3) + 200 callers
	// across small, big (>256), and giant (>512 same-key) in both gap & open.
	for _, tc := range []struct {
		name        string
		prepared    bool
		openT4      bool
		oldPerPause int
		fillers     int
		ramCap      int64
	}{
		{name: "small_plain_gap_K3", prepared: false, openT4: false, oldPerPause: 20, fillers: 0, ramCap: 64 << 20},
		{name: "small_plain_open_K3", prepared: false, openT4: true, oldPerPause: 20, fillers: 0, ramCap: 64 << 20},
		{name: "small_prep_gap_K3", prepared: true, openT4: false, oldPerPause: 20, fillers: 0, ramCap: 64 << 20},
		{name: "small_prep_open_K3", prepared: true, openT4: true, oldPerPause: 20, fillers: 0, ramCap: 64 << 20},
		{name: "big_prep_gap_K3", prepared: true, openT4: false, oldPerPause: 20, fillers: 350, ramCap: 1},
		{name: "big_plain_open_K3", prepared: false, openT4: true, oldPerPause: 20, fillers: 350, ramCap: 1},
		{name: "giant_prep_gap_K3", prepared: true, openT4: false, oldPerPause: 260, fillers: 0, ramCap: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Sequential 5 calls: b1, b2, b3, b3, b3
			mmSeq := buildPollSet(t, 3, tc.oldPerPause, tc.fillers, tc.prepared, tc.openT4, tc.ramCap)
			wantSeq := []string{"present-b1", "present-b2", "present-b3", "present-b3", "present-b3"}
			for i, want := range wantSeq {
				got, ok, miss, err := callOne(mmSeq, tc.prepared)
				if err != nil || !ok {
					t.Fatalf("seq call %d: want %q, got ok=%v err=%v miss=%s", i+1, want, ok, err, miss)
				}
				if got != want {
					t.Fatalf("seq call %d: got %q, want %q", i+1, got, want)
				}
			}
			// 200 concurrent callers: 0 old, 0 miss, all present-b1..b3
			mmPar := buildPollSet(t, 3, tc.oldPerPause, tc.fillers, tc.prepared, tc.openT4, tc.ramCap)
			var wg sync.WaitGroup
			var oldCnt, missCnt atomic.Int64
			start := make(chan struct{})
			for c := 0; c < 200; c++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					got, ok, _, err := callOne(mmPar, tc.prepared)
					if err != nil || !ok {
						missCnt.Add(1)
						return
					}
					if got != "present-b1" && got != "present-b2" && got != "present-b3" {
						oldCnt.Add(1)
					}
				}()
			}
			close(start)
			wg.Wait()
			if oldCnt.Load() != 0 || missCnt.Load() != 0 {
				t.Fatalf("200 concurrent callers: old=%d miss=%d (want 0)", oldCnt.Load(), missCnt.Load())
			}
		})
	}
}

// TestMySQL_R25_2312_OpenTest_VisitedCountFlatAt3800And30000 proves:
// with a test open and N (3,800 vs 30,000) worker recordings staged in memory,
// both the open test's OWN recorded calls (PREPARE / EXECUTE / CLOSE) and an
// unowned poll (K=3 present pause + 40 old pauses) must visit the SAME small
// constant number of candidates at 3,800 and 30,000 (0 walk over other tests'
// or unrelated worker rows), while preserving exact answers under 200 callers.
func TestMySQL_R25_2312_OpenTest_VisitedCountFlatAt3800And30000(t *testing.T) {
	runtime.GC()
	debug.FreeOSMemory()
	prevLim := debug.SetMemoryLimit(850 << 20)
	t.Cleanup(func() {
		debug.SetMemoryLimit(prevLim)
		runtime.GC()
		debug.FreeOSMemory()
	})
	ctx := context.Background()
	t0 := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(12 * time.Second)},
		{TestCase: "T2", Start: t0.Add(30 * time.Second), End: t0.Add(32 * time.Second)},
		{TestCase: "T3", Start: t0.Add(50 * time.Second), End: t0.Add(52 * time.Second)},
		{TestCase: "T4", Start: t0.Add(90 * time.Second), End: t0.Add(92 * time.Second)},
	}
	const prepSQL = "SELECT status FROM items_r25 WHERE id = ?"
	const ownSQL = "SELECT status FROM own_items_r25 WHERE id = ?"

	buildSet := func(t *testing.T, totalWorker int) (*proxy.MockManager, []int64) {
		t.Helper()
		unfiltered := make([]*models.Mock, 0, totalWorker+50)
		workerNames := make([]string, 0, totalWorker+50)
		sortOrd := int64(1)

		// Connection/session PREPARE + CLOSE mocks for both statements.
		for idx, sqlText := range []string{prepSQL, ownSQL} {
			pm := &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.MySQL,
				Name:    fmt.Sprintf("prep-%d", idx),
				Spec: models.MockSpec{
					Metadata: map[string]string{"type": "connection", "database": "shop", "connID": "c1"},
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 0}, Type: mysql.CommandStatusToString(mysql.COM_STMT_PREPARE)},
							Message: &mysql.StmtPreparePacket{Query: sqlText},
						},
					}},
					MySQLResponses: []mysql.Response{{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 1}, Type: mysql.StatusToString(mysql.OK)},
							Message: &mysql.StmtPrepareOkPacket{
								Status:      0,
								StatementID: uint32(idx + 1),
								NumColumns:  1,
								NumParams:   1,
							},
						},
					}},
					ReqTimestampMock: t0.Add(time.Duration(idx+1) * time.Millisecond),
					ResTimestampMock: t0.Add(time.Duration(idx+2) * time.Millisecond),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeConnection, SortOrder: sortOrd},
			}
			sortOrd++
			unfiltered = append(unfiltered, pm)
			workerNames = append(workerNames, pm.Name)

			cm := &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.MySQL,
				Name:    fmt.Sprintf("close-%d", idx),
				Spec: models.MockSpec{
					Metadata: map[string]string{"type": "connection", "database": "shop", "connID": "c1", "query": sqlText},
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 0}, Type: mysql.CommandStatusToString(mysql.COM_STMT_CLOSE)},
							Message: &mysql.StmtClosePacket{StatementID: uint32(idx + 1)},
						},
					}},
					MySQLResponses:   []mysql.Response{{}},
					ReqTimestampMock: t0.Add(time.Duration(10+idx) * time.Millisecond),
					ResTimestampMock: t0.Add(time.Duration(11+idx) * time.Millisecond),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeConnection, SortOrder: sortOrd},
			}
			sortOrd++
			unfiltered = append(unfiltered, cm)
			workerNames = append(workerNames, cm.Name)
		}

		// 20 old polls in pause 1, 20 in pause 2, 3 present polls in pause 3.
		pollParams := []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(42)}}
		for i := 0; i < 20; i++ {
			m := mkCountedSelectExecMock(fmt.Sprintf("poll-p1-%02d", i), prepSQL, pollParams, "old-p1", t0.Add(15*time.Second+time.Duration(i)*time.Millisecond), sortOrd)
			sortOrd++
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			unfiltered = append(unfiltered, m)
			workerNames = append(workerNames, m.Name)
		}
		for i := 0; i < 20; i++ {
			m := mkCountedSelectExecMock(fmt.Sprintf("poll-p2-%02d", i), prepSQL, pollParams, "old-p2", t0.Add(35*time.Second+time.Duration(i)*time.Millisecond), sortOrd)
			sortOrd++
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			unfiltered = append(unfiltered, m)
			workerNames = append(workerNames, m.Name)
		}
		for i := 0; i < 3; i++ {
			m := mkCountedSelectExecMock(fmt.Sprintf("poll-p3-%02d", i), prepSQL, pollParams, fmt.Sprintf("present-b%d", i+1), t0.Add(55*time.Second+time.Duration(i)*time.Millisecond), sortOrd)
			sortOrd++
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			unfiltered = append(unfiltered, m)
			workerNames = append(workerNames, m.Name)
		}

		// Background worker mocks for other IDs (3,800 vs 30,000).
		for i := 0; i < totalWorker; i++ {
			m := mkCountedSelectExecMock(
				fmt.Sprintf("wrk-%05d", i),
				prepSQL,
				[]mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(100000 + i)}},
				fmt.Sprintf("row-%d", i),
				t0.Add(16*time.Second+time.Duration(i)*time.Microsecond),
				sortOrd,
			)
			sortOrd++
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			unfiltered = append(unfiltered, m)
			workerNames = append(workerNames, m.Name)
		}

		// Open test T4's 5 OWN recordings.
		ownIDs := []int64{7001, 7002, 7003, 7004, 7005}
		t4Own := make([]*models.Mock, 0, len(ownIDs))
		for i, id := range ownIDs {
			m := mkCountedSelectExecMock(
				fmt.Sprintf("t4-own-%d", i+1),
				ownSQL,
				[]mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: id}},
				fmt.Sprintf("own-t4-%d", i+1),
				t0.Add(90*time.Second+time.Duration(i+1)*time.Millisecond),
				sortOrd,
			)
			sortOrd++
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			t4Own = append(t4Own, m)
		}

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows(windows)
		mm.SetMocksWithWindow(t4Own, unfiltered, models.BaseTime, t0.Add(2*time.Hour))
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		for _, tc := range []struct {
			name string
			end  time.Time
		}{{"T1", windows[0].End}, {"T2", windows[1].End}, {"T3", windows[2].End}} {
			mm.ServeExactTest(tc.name, nil)
			mm.ReleaseExactTest(tc.name, tc.end)
		}
		mm.ServeExactWorker(workerNames)
		mm.ServeExactTest("T4", t4Own)
		return mm, ownIDs
	}

	measure := func(t *testing.T, totalWorker int) (prepVisited, ownExecVisited, pollVisited int) {
		t.Helper()
		mm, ownIDs := buildSet(t, totalWorker)
		defer mm.Close()

		// 1. PREPARE for ownSQL (must NOT walk 3,800 / 30,000 worker data mocks!)
		prepReq := mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 0}, Type: mysql.CommandStatusToString(mysql.COM_STMT_PREPARE)},
				Message: &mysql.StmtPreparePacket{Query: ownSQL},
			},
		}
		dcPrep := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{}, PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{}}
		_, okP, exP, errP := replayer.MatchExaminedForTest(ctx, zap.NewNop(), prepReq, mm, dcPrep)
		if errP != nil || !okP {
			t.Fatalf("N=%d PREPARE ownSQL: ok=%v err=%v", totalWorker, okP, errP)
		}
		prepVisited = exP

		// 2. OWN EXECUTE (must visit only T4's own mocks!)
		reqOwn, dcOwn := mkPauseExecLive(ownSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: ownIDs[0]}})
		dcOwn.Database = "shop"
		respOwn, okOwn, exOwn, errOwn := replayer.MatchExaminedForTest(ctx, zap.NewNop(), reqOwn, mm, dcOwn)
		if errOwn != nil || !okOwn || respOwn == nil || firstRowString(respOwn) != "own-t4-1" {
			t.Fatalf("N=%d own EXEC: ok=%v err=%v got=%q", totalWorker, okOwn, errOwn, firstRowString(respOwn))
		}
		ownExecVisited = exOwn

		// 2b. CLOSE for ownSQL (must NOT walk 3,800 / 4,090 / 30,000 worker data mocks!)
		closeReq := mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 0}, Type: mysql.CommandStatusToString(mysql.COM_STMT_CLOSE)},
				Message: &mysql.StmtClosePacket{StatementID: 2},
			},
		}
		dcClose := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{2: ownSQL}, PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{}}
		_, okC, exC, errC := replayer.MatchExaminedForTest(ctx, zap.NewNop(), closeReq, mm, dcClose)
		if errC != nil || !okC {
			t.Fatalf("N=%d CLOSE ownSQL: ok=%v err=%v", totalWorker, okC, errC)
		}
		if exC > prepVisited {
			prepVisited = exC
		}

		// 3. UNOWNED POLL EXECUTE (must visit only T4's 5 own mocks + 43 exact poll copies, NEVER the 3,800/4,090/30,000 unrelated worker mocks!)
		pollParams := []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(42)}}
		wantPoll := []string{"present-b1", "present-b2", "present-b3", "present-b3", "present-b3"}
		for i, want := range wantPoll {
			reqPoll, dcPoll := mkPauseExecLive(prepSQL, pollParams)
			dcPoll.Database = "shop"
			respPoll, okPoll, exPoll, errPoll := replayer.MatchExaminedForTest(ctx, zap.NewNop(), reqPoll, mm, dcPoll)
			if errPoll != nil || !okPoll || respPoll == nil || firstRowString(respPoll) != want {
				t.Fatalf("N=%d poll step %d: want %q, got ok=%v err=%v resp=%q", totalWorker, i+1, want, okPoll, errPoll, firstRowString(respPoll))
			}
			if exPoll > pollVisited {
				pollVisited = exPoll
			}
		}

		// 4. 200 concurrent callers with T4 open: 0 old, 0 miss, 0 races.
		var wg sync.WaitGroup
		var bad200 atomic.Int64
		var firstBad atomic.Value
		start := make(chan struct{})
		for c := 0; c < 200; c++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				reqP, dcP := mkPauseExecLive(prepSQL, pollParams)
				dcP.Database = "shop"
				respP, okP, _, errP := replayer.MatchForTest(ctx, zap.NewNop(), reqP, mm, dcP)
				if errP != nil || !okP || respP == nil || firstRowString(respP) != "present-b3" {
					if bad200.Add(1) == 1 {
						firstBad.Store(fmt.Sprintf("ok=%v err=%v resp=%q", okP, errP, firstRowString(respP)))
					}
				}
			}()
		}
		close(start)
		wg.Wait()
		if bad200.Load() != 0 {
			t.Fatalf("N=%d 200 concurrent open-test polls: bad=%d/200 first=%v (want 0)", totalWorker, bad200.Load(), firstBad.Load())
		}
		return prepVisited, ownExecVisited, pollVisited
	}

	prep3800, own3800, poll3800 := measure(t, 3800)
	runtime.GC()
	debug.FreeOSMemory()
	prep4090, own4090, poll4090 := measure(t, 4090)
	runtime.GC()
	debug.FreeOSMemory()
	prep8150, own8150, poll8150 := measure(t, 8150)
	runtime.GC()
	debug.FreeOSMemory()
	t.Logf("visited at 3,800: prep=%d own=%d poll=%d | at 4,090: prep=%d own=%d poll=%d | at 8,150: prep=%d own=%d poll=%d",
		prep3800, own3800, poll3800, prep4090, own4090, poll4090, prep8150, own8150, poll8150)
	if prep3800 != prep4090 || prep3800 != prep8150 || prep8150 > 20 {
		t.Fatalf("PREPARE visited count grew or too large: 3800=%d 4090=%d 8150=%d (want identical and <= 20)", prep3800, prep4090, prep8150)
	}
	if own3800 != own4090 || own3800 != own8150 || own8150 > 20 {
		t.Fatalf("OWN EXEC visited count grew or too large: 3800=%d 4090=%d 8150=%d (want identical and <= 20)", own3800, own4090, own8150)
	}
	if poll3800 != poll4090 || poll3800 != poll8150 || poll8150 > 60 {
		t.Fatalf("POLL EXEC visited count grew or too large: 3800=%d 4090=%d 8150=%d (want identical and <= 60)", poll3800, poll4090, poll8150)
	}
}

// TestMySQL_R25_2315_OpenTest_OwnVisitedCountFlatAt5And50And200 verifies
// with 5, 50, and 200 own recordings in one open test (plus
// 3,800 background worker recordings and a K=3 poll), an own PREPARE, own
// EXECUTE (in-order and reverse order), own CLOSE, and background poll EXECUTE
// (which also triggers OwnRepeatCall/ownExactRepeats) all visit a flat O(1)
// number of recordings rather than scanning all own recordings of the test.
func TestMySQL_R25_2315_OpenTest_OwnVisitedCountFlatAt5And50And200(t *testing.T) {
	ctx := context.Background()
	const prepSQL = "SELECT val FROM items WHERE id = ?"
	t0 := time.Date(2026, 12, 29, 4, 0, 0, 0, time.UTC)
	liveNow := t0.Add(time.Hour)
	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(11 * time.Second)},
		{TestCase: "T2", Start: t0.Add(30 * time.Second), End: t0.Add(31 * time.Second)},
		{TestCase: "T3", Start: t0.Add(50 * time.Second), End: t0.Add(51 * time.Second)},
		{TestCase: "T4", Start: t0.Add(90 * time.Second), End: t0.Add(95 * time.Second)},
	}

	mkPrep := func(name string, stmtID uint32, ts time.Time, sortOrd int64, lt models.Lifetime) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    name,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "connection", "database": "shop", "connID": "c1"},
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 0}, Type: mysql.CommandStatusToString(mysql.COM_STMT_PREPARE)},
						Message: &mysql.StmtPreparePacket{Query: prepSQL},
					},
				}},
				MySQLResponses: []mysql.Response{{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 1}, Type: mysql.StatusToString(mysql.OK)},
						Message: &mysql.StmtPrepareOkPacket{
							Status:      0,
							StatementID: stmtID,
							NumColumns:  1,
							NumParams:   1,
						},
					},
				}},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(100 * time.Microsecond),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: lt, SortOrder: sortOrd},
		}
	}
	mkClose := func(name string, stmtID uint32, ts time.Time, sortOrd int64, lt models.Lifetime) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    name,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "connection", "database": "shop", "connID": "c1", "query": prepSQL},
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 0}, Type: mysql.CommandStatusToString(mysql.COM_STMT_CLOSE)},
						Message: &mysql.StmtClosePacket{StatementID: stmtID},
					},
				}},
				MySQLResponses:   []mysql.Response{{}},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(100 * time.Microsecond),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: lt, SortOrder: sortOrd},
		}
	}

	measure := func(t *testing.T, nOwn int) (prepVisited, ownExecVisited, closeVisited, pollVisited int) {
		t.Helper()
		unfiltered := make([]*models.Mock, 0, 3900)
		workerNames := make([]string, 0, 3900)
		sortOrd := int64(1)

		pm := mkPrep("pool-prep-1", 1, t0.Add(time.Millisecond), sortOrd, models.LifetimeConnection)
		sortOrd++
		unfiltered = append(unfiltered, pm)
		workerNames = append(workerNames, pm.Name)

		cm := mkClose("pool-close-1", 1, t0.Add(2*time.Millisecond), sortOrd, models.LifetimeConnection)
		sortOrd++
		unfiltered = append(unfiltered, cm)
		workerNames = append(workerNames, cm.Name)

		// 40 old polls + 3 present polls + 3,800 unrelated worker mocks.
		pollParams := []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(42)}}
		for i := 0; i < 20; i++ {
			m := mkCountedSelectExecMock(fmt.Sprintf("poll-p1-%02d", i), prepSQL, pollParams, "old-p1", t0.Add(15*time.Second+time.Duration(i)*time.Millisecond), sortOrd)
			sortOrd++
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			unfiltered = append(unfiltered, m)
			workerNames = append(workerNames, m.Name)
		}
		for i := 0; i < 20; i++ {
			m := mkCountedSelectExecMock(fmt.Sprintf("poll-p2-%02d", i), prepSQL, pollParams, "old-p2", t0.Add(35*time.Second+time.Duration(i)*time.Millisecond), sortOrd)
			sortOrd++
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			unfiltered = append(unfiltered, m)
			workerNames = append(workerNames, m.Name)
		}
		for i := 0; i < 3; i++ {
			m := mkCountedSelectExecMock(fmt.Sprintf("poll-p3-%02d", i), prepSQL, pollParams, fmt.Sprintf("present-b%d", i+1), t0.Add(55*time.Second+time.Duration(i)*time.Millisecond), sortOrd)
			sortOrd++
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			unfiltered = append(unfiltered, m)
			workerNames = append(workerNames, m.Name)
		}
		for i := 0; i < 3800; i++ {
			m := mkCountedSelectExecMock(
				fmt.Sprintf("wrk-%05d", i),
				prepSQL,
				[]mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(700000 + i)}},
				fmt.Sprintf("w-%d", i),
				t0.Add(16*time.Second+time.Duration(i)*time.Microsecond),
				sortOrd,
			)
			sortOrd++
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			unfiltered = append(unfiltered, m)
			workerNames = append(workerNames, m.Name)
		}

		// T4 (open test) owns nOwn reads: PREPARE + EXECUTE + CLOSE (3 * nOwn own mocks).
		t4Own := make([]*models.Mock, 0, nOwn*3)
		for i := 0; i < nOwn; i++ {
			ts := t0.Add(90*time.Second + time.Duration(i*3+1)*time.Millisecond)
			ownPrep := mkPrep(fmt.Sprintf("t4-prep-%03d", i), uint32(10+i), ts, sortOrd, models.LifetimePerTest)
			sortOrd++
			t4Own = append(t4Own, ownPrep)

			ownExec := mkCountedSelectExecMock(
				fmt.Sprintf("t4-exec-%03d", i),
				prepSQL,
				[]mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(50000 + i)}},
				fmt.Sprintf("own-row-%d", i),
				ts.Add(time.Millisecond),
				sortOrd,
			)
			sortOrd++
			ownExec.Spec.Metadata["database"] = "shop"
			ownExec.Spec.Metadata["connID"] = "c1"
			ownExec.TestModeInfo.Lifetime = models.LifetimePerTest
			t4Own = append(t4Own, ownExec)

			ownClose := mkClose(fmt.Sprintf("t4-close-%03d", i), uint32(10+i), ts.Add(2*time.Millisecond), sortOrd, models.LifetimePerTest)
			sortOrd++
			t4Own = append(t4Own, ownClose)
		}

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows(windows)
		mm.SetMocksWithWindow(t4Own, unfiltered, models.BaseTime, t0.Add(2*time.Hour))
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		for _, tc := range []struct {
			name string
			end  time.Time
		}{{"T1", windows[0].End}, {"T2", windows[1].End}, {"T3", windows[2].End}} {
			mm.ServeExactTest(tc.name, nil)
			mm.ReleaseExactTest(tc.name, tc.end)
		}
		mm.ServeExactWorker(workerNames)
		mm.ServeExactTest("T4", t4Own)

		// Run all nOwn own reads in reverse order (worst case for linear own scan).
		for i := nOwn - 1; i >= 0; i-- {
			dc := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{}, PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{}}
			reqP := mysql.Request{PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 0}, Type: mysql.CommandStatusToString(mysql.COM_STMT_PREPARE)},
				Message: &mysql.StmtPreparePacket{Query: prepSQL},
			}}
			respP, okP, exP, errP := replayer.MatchExaminedForTest(ctx, zap.NewNop(), reqP, mm, dc)
			if errP != nil || !okP || respP == nil {
				t.Fatalf("nOwn=%d i=%d PREPARE failed: ok=%v err=%v", nOwn, i, okP, errP)
			}
			if exP > prepVisited {
				prepVisited = exP
			}

			stmtID := uint32(1)
			if po, okPO := respP.Message.(*mysql.StmtPrepareOkPacket); okPO && po != nil {
				stmtID = po.StatementID
			}
			dc.StmtIDToQuery[stmtID] = prepSQL
			reqE := mysql.Request{PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 0}, Type: mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE)},
				Message: &mysql.StmtExecutePacket{
					StatementID:       stmtID,
					NewParamsBindFlag: 1,
					Parameters:        []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(50000 + i)}},
				},
			}}
			respE, okE, exE, errE := replayer.MatchExaminedForTest(ctx, zap.NewNop(), reqE, mm, dc)
			wantRow := fmt.Sprintf("own-row-%d", i)
			if errE != nil || !okE || respE == nil || firstRowString(respE) != wantRow {
				t.Fatalf("nOwn=%d i=%d OWN EXEC: want %q, got ok=%v err=%v resp=%q", nOwn, i, wantRow, okE, errE, firstRowString(respE))
			}
			if exE > ownExecVisited {
				ownExecVisited = exE
			}

			reqC := mysql.Request{PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 0}, Type: mysql.CommandStatusToString(mysql.COM_STMT_CLOSE)},
				Message: &mysql.StmtClosePacket{StatementID: stmtID},
			}}
			_, okC, exC, errC := replayer.MatchExaminedForTest(ctx, zap.NewNop(), reqC, mm, dc)
			if errC != nil || !okC {
				t.Fatalf("nOwn=%d i=%d CLOSE failed: ok=%v err=%v", nOwn, i, okC, errC)
			}
			if exC > closeVisited {
				closeVisited = exC
			}
		}

		// Background poll EXECUTE while T4 is open (also triggers OwnRepeatCall -> ownExactRepeats).
		for step, want := range []string{"present-b1", "present-b2", "present-b3", "present-b3"} {
			reqPoll, dcPoll := mkPauseExecLive(prepSQL, pollParams)
			dcPoll.Database = "shop"
			respPoll, okPoll, exPoll, errPoll := replayer.MatchExaminedForTest(ctx, zap.NewNop(), reqPoll, mm, dcPoll)
			if errPoll != nil || !okPoll || respPoll == nil || firstRowString(respPoll) != want {
				t.Fatalf("nOwn=%d poll step %d: want %q, got ok=%v err=%v resp=%q", nOwn, step+1, want, okPoll, errPoll, firstRowString(respPoll))
			}
			if exPoll > pollVisited {
				pollVisited = exPoll
			}
		}

		return prepVisited, ownExecVisited, closeVisited, pollVisited
	}

	p5, e5, c5, q5 := measure(t, 5)
	p50, e50, c50, q50 := measure(t, 50)
	p200, e200, c200, q200 := measure(t, 200)
	t.Logf("own visited at 5: prep=%d exec=%d close=%d poll=%d | at 50: prep=%d exec=%d close=%d poll=%d | at 200: prep=%d exec=%d close=%d poll=%d",
		p5, e5, c5, q5, p50, e50, c50, q50, p200, e200, c200, q200)
	if p5 != p50 || p5 != p200 || p200 > 10 {
		t.Fatalf("PREPARE visited count grew with nOwn: 5=%d 50=%d 200=%d (want identical and <= 10)", p5, p50, p200)
	}
	if e5 != e50 || e5 != e200 || e200 > 10 {
		t.Fatalf("OWN EXEC visited count grew with nOwn: 5=%d 50=%d 200=%d (want identical and <= 10)", e5, e50, e200)
	}
	if c5 != c50 || c5 != c200 || c200 > 10 {
		t.Fatalf("CLOSE visited count grew with nOwn: 5=%d 50=%d 200=%d (want identical and <= 10)", c5, c50, c200)
	}
	if q5 != q50 || q5 != q200 || q200 > 50 {
		t.Fatalf("POLL EXEC visited count grew with nOwn: 5=%d 50=%d 200=%d (want identical and <= 50)", q5, q50, q200)
	}
	runtime.GC()
	debug.FreeOSMemory()
}

// TestMySQL_R26_MovedDatePollK1_StaysInPresentPause verifies that when a
// big-shape (>256) poll runs with a moved date (2026-12-28 -> 2026-12-29) and
// K=3 present-pause recordings sit after 40 older-pause recordings, calls 1..K
// return the unused present-pause recordings in order and calls K+1..40 repeat
// the LAST used present-pause recording (never wrapping back to Pause 1's old
// answer) in both gap and open states.
func TestMySQL_R26_MovedDatePollK1_StaysInPresentPause(t *testing.T) {
	ctx := context.Background()
	const prepSQL = "SELECT value FROM own WHERE id=? AND made<?"
	t0 := time.Date(2026, 12, 28, 4, 0, 0, 0, time.UTC)
	liveNow := t0.Add(24 * time.Hour)
	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(12 * time.Second)},
		{TestCase: "T2", Start: t0.Add(20 * time.Second), End: t0.Add(22 * time.Second)},
		{TestCase: "T3", Start: t0.Add(30 * time.Second), End: t0.Add(32 * time.Second)},
		{TestCase: "T4", Start: t0.Add(50 * time.Second), End: t0.Add(52 * time.Second)},
	}
	pollID := r11UUID(3000001)

	for _, openTest := range []bool{false, true} {
		state := "gap"
		if openTest {
			state = "open"
		}
		t.Run(state, func(t *testing.T) {
			disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1<<20)
			if err != nil {
				t.Fatalf("NewDiskMocksWithBudget: %v", err)
			}
			t.Cleanup(func() { _ = disk.Close() })
			disk.SetIndexBudget(64 << 20)
			disk.SetSortByReqTime()
			disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

			var (
				workerNames []string
				sortOrd     int64 = 1
			)
			add := func(m *models.Mock) {
				m.Spec.Metadata["database"] = "shop"
				m.Spec.Metadata["connID"] = "c1"
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				workerNames = append(workerNames, m.Name)
				if err := disk.Add(m); err != nil {
					t.Fatalf("disk.Add: %v", err)
				}
			}
			// 20 old polls in Pause 1, 20 old polls in Pause 2.
			for i := 0; i < 20; i++ {
				m := mkCountedSelectExecMock(fmt.Sprintf("p1-%02d", i), prepSQL,
					[]mysql.Parameter{{Type: 0xfd, Value: pollID}, {Type: 0xfd, Value: "2026-12-28"}},
					"own-3000001", t0.Add(14*time.Second+time.Duration(i)*time.Millisecond), sortOrd)
				sortOrd++
				add(m)
			}
			for i := 0; i < 20; i++ {
				m := mkCountedSelectExecMock(fmt.Sprintf("p2-%02d", i), prepSQL,
					[]mysql.Parameter{{Type: 0xfd, Value: pollID}, {Type: 0xfd, Value: "2026-12-28"}},
					"own-3000001", t0.Add(24*time.Second+time.Duration(i)*time.Millisecond), sortOrd)
				sortOrd++
				add(m)
			}
			// K=3 present-pause polls in Pause 3.
			for i := 0; i < 3; i++ {
				m := mkCountedSelectExecMock(fmt.Sprintf("p3-%02d", i), prepSQL,
					[]mysql.Parameter{{Type: 0xfd, Value: pollID}, {Type: 0xfd, Value: "2026-12-28"}},
					fmt.Sprintf("own-3000269-b%d", i+1), t0.Add(34*time.Second+time.Duration(i)*time.Millisecond), sortOrd)
				sortOrd++
				add(m)
			}
			// 300 distinct unrelated reads in Pause 3 so bucket > 256 (big shape).
			for i := 0; i < 300; i++ {
				m := mkCountedSelectExecMock(fmt.Sprintf("bg-%03d", i), prepSQL,
					[]mysql.Parameter{{Type: 0xfd, Value: r11UUID(3100000 + i)}, {Type: 0xfd, Value: "2026-12-28"}},
					fmt.Sprintf("bg-%d", i), t0.Add(35*time.Second+time.Duration(i)*time.Millisecond), sortOrd)
				sortOrd++
				add(m)
			}
			if err := disk.Flush(); err != nil {
				t.Fatalf("disk.Flush: %v", err)
			}
			disk.Finalize()

			pw, err := proxy.NewExactPoolWindow(disk, 64<<10, workerNames, false, t0, zap.NewNop())
			if err != nil {
				t.Fatalf("NewExactPoolWindow: %v", err)
			}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mm.SeedRecordedWindows(windows)
			mm.SetExactPoolWindow(pw)
			mm.SetRecordedAll(disk.RangeAll)
			mm.SetRecordingSource(disk.RangeKeys)
			mm.SetAppStartRecordingSource(disk.RangeKeys)
			mm.SetRecordedOfKind(disk.RangeKind)
			mm.SetMocksWithWindow(nil, nil, models.BaseTime, t0.Add(2*time.Hour))
			ks := dynamicval.NewKnownSet()
			ks.Freeze()
			mm.SetInboundOrigin(ks, false)
			for _, w := range windows[:3] {
				mm.ServeExactTest(w.TestCase, nil)
				mm.ReleaseExactTest(w.TestCase, w.End)
			}
			if openTest {
				mm.ServeExactWorker(workerNames)
				mm.ServeExactTest("T4", nil)
			} else {
				mm.ServeExactPool("gap3", workerNames)
			}

			for call := 1; call <= 40; call++ {
				req, dc := mkMySQLExecLive(1, prepSQL, []mysql.Parameter{
					{Type: 0xfd, Value: pollID},
					{Type: 0xfd, Value: "2026-12-29"},
				})
				dc.Database = "shop"
				resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil || !ok || resp == nil {
					t.Fatalf("%s call %d: want ok, got ok=%v err=%v", state, call, ok, err)
				}
				got := firstRowString(resp)
				want := "own-3000269-b3"
				if call <= 3 {
					want = fmt.Sprintf("own-3000269-b%d", call)
				}
				if got != want {
					t.Fatalf("%s call %d: want %q, got %q", state, call, want, got)
				}
			}
		})
	}
}

// TestMySQL_R26_OwnDatedBeatsUnownedSession verifies that when an open test
// owns dated or non-date dynamic recordings (with >=4 or >=32 mocks so
// ownExactIndex is active) and an unowned session recording shares the same
// statement, the open test's own recording is still evaluated and wins over
// the unowned session recording (never skipped by pass1UsedExactOwnOnly).
func TestMySQL_R26_OwnDatedBeatsUnownedSession(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := t0.Add(24 * time.Hour)
	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
		{TestCase: "T2", Start: t0.Add(30 * time.Second), End: t0.Add(40 * time.Second)},
	}

	t.Run("dated_own_6_mocks_vs_session_same_stmt", func(t *testing.T) {
		const prepSQL = "SELECT value FROM orders WHERE id=? AND made<?"
		targetID := r11UUID(9100001)
		ownMocks := make([]*models.Mock, 0, 6)
		for i := 0; i < 6; i++ {
			uid := r11UUID(9100001 + i)
			m := mkCountedSelectExecMock(
				fmt.Sprintf("b1-own-%d", i),
				prepSQL,
				[]mysql.Parameter{{Type: 0xfd, Value: uid}, {Type: 0xfd, Value: "2026-12-28"}},
				fmt.Sprintf("own-row-%d", i),
				t0.Add(31*time.Second+time.Duration(i)*time.Millisecond),
				int64(100+i),
			)
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			ownMocks = append(ownMocks, m)
		}
		// Unowned session mock in Pause 1 with the same targetID and recorded date.
		sessMock := mkCountedSelectExecMock(
			"b1-sess-same-stmt",
			prepSQL,
			[]mysql.Parameter{{Type: 0xfd, Value: targetID}, {Type: 0xfd, Value: "2026-12-28"}},
			"unowned-session-row",
			t0.Add(22*time.Second),
			10,
		)
		sessMock.Spec.Metadata["database"] = "shop"
		sessMock.Spec.Metadata["connID"] = "c1"
		sessMock.TestModeInfo.Lifetime = models.LifetimePerTest

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows(windows)
		mm.SetMocksWithWindow(ownMocks, []*models.Mock{sessMock}, models.BaseTime, t0.Add(2*time.Hour))
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		mm.ServeExactTest("T1", nil)
		mm.ReleaseExactTest("T1", windows[0].End)
		mm.ServeExactWorker([]string{sessMock.Name})
		mm.ServeExactTest("T2", ownMocks)

		req, dc := mkMySQLExecLive(1, prepSQL, []mysql.Parameter{
			{Type: 0xfd, Value: targetID},
			{Type: 0xfd, Value: "2026-12-29"},
		})
		dc.Database = "shop"
		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || !ok || resp == nil {
			t.Fatalf("B1 dated own vs unowned session: want ok, got ok=%v err=%v", ok, err)
		}
		if got := firstRowString(resp); got != "own-row-0" {
			t.Fatalf("B1 dated own vs unowned session: want own-row-0, got %q", got)
		}
	})

	t.Run("nondate_dynamic_own_35_mocks_vs_session_same_stmt", func(t *testing.T) {
		const prepSQL = "INSERT INTO checkout_events(req_id, label) VALUES (?, ?)"
		ownMocks := make([]*models.Mock, 0, 35)
		for i := 0; i < 35; i++ {
			m := mkMySQLExecMock(
				fmt.Sprintf("b1-dyn-own-%02d", i),
				prepSQL,
				[]mysql.Parameter{{Type: 0xfd, Value: r11UUID(9110000 + i)}, {Type: 0xfd, Value: "own"}},
				1,
				t0.Add(31*time.Second+time.Duration(i)*time.Millisecond),
			)
			m.TestModeInfo.SortOrder = int64(200 + i)
			m.Spec.Metadata["database"] = "shop"
			m.Spec.Metadata["connID"] = "c1"
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			if okPkt, okCast := m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket); okCast {
				okPkt.LastInsertID = uint64(7000 + i)
			}
			ownMocks = append(ownMocks, m)
		}
		sessMock := mkMySQLExecMock(
			"b1-dyn-sess",
			prepSQL,
			[]mysql.Parameter{{Type: 0xfd, Value: r11UUID(9120001)}, {Type: 0xfd, Value: "own"}},
			1,
			t0.Add(22*time.Second),
		)
		sessMock.TestModeInfo.SortOrder = 20
		sessMock.Spec.Metadata["database"] = "shop"
		sessMock.Spec.Metadata["connID"] = "c1"
		sessMock.TestModeInfo.Lifetime = models.LifetimePerTest
		if okPkt, okCast := sessMock.Spec.MySQLResponses[0].Message.(*mysql.OKPacket); okCast {
			okPkt.LastInsertID = 9999
		}

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows(windows)
		mm.SetMocksWithWindow(ownMocks, []*models.Mock{sessMock}, models.BaseTime, t0.Add(2*time.Hour))
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		mm.ServeExactTest("T1", nil)
		mm.ReleaseExactTest("T1", windows[0].End)
		mm.ServeExactWorker([]string{sessMock.Name})
		mm.ServeExactTest("T2", ownMocks)

		// Live sends a brand-new app-minted UUID (non-date dynamic own write).
		req, dc := mkMySQLExecLive(1, prepSQL, []mysql.Parameter{
			{Type: 0xfd, Value: r11UUID(9199999)},
			{Type: 0xfd, Value: "own"},
		})
		dc.Database = "shop"
		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || !ok || resp == nil {
			t.Fatalf("B1 non-date dynamic own vs session: want ok, got ok=%v err=%v", ok, err)
		}
		if okPkt, okCast := resp.Message.(*mysql.OKPacket); !okCast || okPkt.LastInsertID != 7000 {
			t.Fatalf("B1 non-date dynamic own vs session: want LastInsertID=7000 (own), got %+v", resp.Message)
		}
	})
}

// TestMySQL_R26_TwoWorkerViewsExactReadK1Isolated verifies that two sibling
// WorkerViewForTest views sharing one MockManager isolate exact-read K+1 state
// (exactReadLastPresent and exactReadInFlight) so view2 gets its own
// present-pause mock and never serves view1's mock.
func TestMySQL_R26_TwoWorkerViewsExactReadK1Isolated(t *testing.T) {
	ctx := context.Background()
	const prepSQL = "SELECT val FROM polls WHERE k = ?"
	t0 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := t0.Add(time.Hour)
	windows := []models.TestWindow{
		{TestCase: "T1", Start: t0.Add(10 * time.Second), End: t0.Add(20 * time.Second)},
		{TestCase: "T2", Start: t0.Add(30 * time.Second), End: t0.Add(40 * time.Second)},
	}
	pollParams := []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(7)}}

	orig := starts.Default
	fp := &fakeMySQLProc{byPID: map[uint32]fakeMySQLProcEntry{
		100: {parent: 1, birth: t0, prog: "suite.test"},
		101: {parent: 100, birth: t0.Add(10 * time.Millisecond), prog: "svc1"},
		102: {parent: 100, birth: t0.Add(20 * time.Millisecond), prog: "svc2"},
	}}
	starts.Default = starts.New(fp, 0)
	defer func() { starts.Default = orig }()
	starts.Default.SetTable("/suite", map[string]models.SetTable{
		"e2e/r26-b2-mysql": {
			Boots: map[string][]string{
				"svc1#1": {"b2-view1-p1"},
				"svc2#1": {"b2-view2-p1"},
			},
		},
	})
	starts.Default.Begin(100, "e2e/r26-b2-mysql", "/suite/e2e/r26-b2-mysql", true, t0.Add(5*time.Millisecond))

	mV1 := mkCountedSelectExecMock("b2-view1-p1", prepSQL, pollParams, "view1-ans", t0.Add(22*time.Second), 1)
	mV1.Spec.Metadata["database"] = "shop"
	mV1.Spec.Metadata["connID"] = "c1"
	mV1.TestModeInfo.Lifetime = models.LifetimeSession

	mV2 := mkCountedSelectExecMock("b2-view2-p1", prepSQL, pollParams, "view2-ans", t0.Add(23*time.Second), 2)
	mV2.Spec.Metadata["database"] = "shop"
	mV2.Spec.Metadata["connID"] = "c1"
	mV2.TestModeInfo.Lifetime = models.LifetimeSession

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	mm.SeedRecordedWindows(windows)
	mm.SetMocksWithWindow(nil, []*models.Mock{mV1, mV2}, models.BaseTime, t0.Add(2*time.Hour))
	ks := dynamicval.NewKnownSet()
	ks.Freeze()
	mm.SetInboundOrigin(ks, false)

	p := &proxy.Proxy{}
	v1 := p.WorkerViewForTest(101, mm)
	v2 := p.WorkerViewForTest(102, mm)
	rev1, ok1 := integrations.OutsidePoolRevision(v1, models.MySQL)
	rev2, ok2 := integrations.OutsidePoolRevision(v2, models.MySQL)
	if !ok1 || !ok2 || rev1 == rev2 {
		t.Fatalf("expected distinct view OutsidePoolRevision (rev1=%d ok1=%v rev2=%d ok2=%v)", rev1, ok1, rev2, ok2)
	}

	// Call view1 twice (K=1 then K+1 repeat) -> both must return "view1-ans".
	for step := 1; step <= 2; step++ {
		req1, dc1 := mkMySQLExecLive(1, prepSQL, pollParams)
		dc1.Database = "shop"
		resp1, ok1, _, err1 := replayer.MatchForTest(ctx, zap.NewNop(), req1, v1, dc1)
		if err1 != nil || !ok1 || firstRowString(resp1) != "view1-ans" {
			t.Fatalf("view1 step %d: want view1-ans, got ok=%v err=%v resp=%q", step, ok1, err1, firstRowString(resp1))
		}
	}
	// Call view2 twice (K=1 then K+1 repeat) -> both must return "view2-ans", NEVER "view1-ans"!
	for step := 1; step <= 2; step++ {
		req2, dc2 := mkMySQLExecLive(1, prepSQL, pollParams)
		dc2.Database = "shop"
		resp2, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), req2, v2, dc2)
		if err2 != nil || !ok2 || firstRowString(resp2) != "view2-ans" {
			t.Fatalf("view2 step %d: want view2-ans, got ok=%v err=%v resp=%q", step, ok2, err2, firstRowString(resp2))
		}
	}
}
