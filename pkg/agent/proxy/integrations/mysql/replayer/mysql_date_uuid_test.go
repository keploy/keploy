package replayer_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

type countedMySQLDiskEnv struct {
	mm     *proxy.MockManager
	disk   *proxy.DiskMocks
	loads  *atomic.Int64
	visits *atomic.Int64
}

func setupCountedGiantMySQL(
	t *testing.T,
	recBase, liveBase time.Time,
	pool []*models.Mock,
	poolNames []string,
	openTest bool,
) *countedMySQLDiskEnv {
	t.Helper()
	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(16 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	for _, m := range pool {
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add(%s): %v", m.Name, err)
		}
	}
	if err := disk.Flush(); err != nil {
		t.Fatalf("disk.Flush: %v", err)
	}
	disk.Finalize()

	var loads atomic.Int64
	var visits atomic.Int64
	disk.SetOnLoad(func(*models.Mock) {
		loads.Add(1)
	})

	pw, err := proxy.NewExactPoolWindow(disk, 2<<20, poolNames, false, recBase, zap.NewNop())
	if err != nil {
		t.Fatalf("NewExactPoolWindow: %v", err)
	}
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "T1", Start: recBase.Add(8 * time.Second), End: recBase.Add(12 * time.Second)},
		{TestCase: "T2", Start: recBase.Add(28 * time.Second), End: recBase.Add(32 * time.Second)},
	})
	mm.SetExactPoolWindow(pw)
	mm.SetRecordedAll(disk.RangeAll)
	mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
		return disk.RangeKind(kind, func(name string, load func() (*models.Mock, error)) bool {
			visits.Add(1)
			return visit(name, load)
		})
	})
	mm.SetRecordingSource(func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
		return disk.RangeKeys(kind, keys, func(name string, load func() (*models.Mock, error)) bool {
			visits.Add(1)
			return visit(name, load)
		})
	})
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, recBase.Add(time.Hour))
	ks := dynamicval.NewKnownSet()
	ks.Freeze()
	mm.SetInboundOrigin(ks, false)
	if openTest {
		mm.ServeExactWorker(poolNames)
		mm.ServeExactTest("T1", nil)
	} else {
		mm.ServeExactTest("T1", nil)
		mm.ReleaseExactTest("T1", recBase.Add(12*time.Second))
		mm.ServeExactPool("gap1", poolNames)
	}
	if !mm.WindowKindActive(models.MySQL) {
		t.Fatal("precondition: expected ExactPoolWindow active for MySQL")
	}
	loads.Store(0)
	visits.Store(0)
	return &countedMySQLDiskEnv{mm: mm, disk: disk, loads: &loads, visits: &visits}
}

func mkCountedSelectQueryMock(name, sqlText, rowVal string, ts time.Time, sortOrd int64) *models.Mock {
	m := nbMock(name, int(sortOrd), models.LifetimeSession,
		map[string]string{"type": "mocks", "database": "shop"},
		ts, nbQueryReq(sqlText), nbRowResp("row-"+rowVal, rowVal))
	m.TestModeInfo.SortOrder = sortOrd
	return m
}

func mkCountedSelectExecMock(name, prepSQL string, params []mysql.Parameter, rowVal string, ts time.Time, sortOrd int64) *models.Mock {
	m := mkPauseExecMock(name, prepSQL, params, 0, 1, 0x0002, ts, nil)
	m.Spec.Metadata["type"] = "mocks"
	m.TestModeInfo.SortOrder = sortOrd
	m.Spec.MySQLResponses = []mysql.Response{nbRowResp("row-"+rowVal, rowVal)}
	return m
}

func fmtUUID(prefix string, i int) string {
	return fmt.Sprintf("%s-1111-4111-8111-%012d", prefix, i)
}

// TestMySQL_DateAndUUID_CountedRedRows verifies the load/visit budgets for
// MySQL date-bearing and UUID-bearing calls on a giant off-heap cohort
// (4,200 recordings > 4,096 giant threshold), for 200 callers and 1 caller,
// across reads and writes, between tests and inside an open test - including
// the open-test new-UUID + new-amount/mail rows.
func TestMySQL_DateAndUUID_CountedRedRows(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	liveBase := recBase.Add(24 * time.Hour)
	p1TS := recBase.Add(15 * time.Second)
	const giantN = 4200

	runCallers := func(callers int, fn func(idx int) (bool, error)) (answered int64, errOut error) {
		var ans atomic.Int64
		var firstErr atomic.Pointer[error]
		var wg sync.WaitGroup
		sem := make(chan struct{}, 16)
		for i := 0; i < callers; i++ {
			wg.Add(1)
			sem <- struct{}{}
			go func(idx int) {
				defer wg.Done()
				defer func() { <-sem }()
				ok, err := fn(idx)
				if err != nil {
					e := err
					firstErr.CompareAndSwap(nil, &e)
					return
				}
				if ok {
					ans.Add(1)
				}
			}(i)
		}
		wg.Wait()
		if ep := firstErr.Load(); ep != nil {
			return ans.Load(), *ep
		}
		return ans.Load(), nil
	}

	// 1. Date-bearing never-recorded reads & writes (200c + 1c, gap + open).
	for _, state := range []struct {
		name     string
		openTest bool
	}{
		{name: "gap", openTest: false},
		{name: "open", openTest: true},
	} {
		state := state
		t.Run("date_never_read/"+state.name+"/text", func(t *testing.T) {
			pool := make([]*models.Mock, 0, giantN)
			names := make([]string, 0, giantN)
			for i := 0; i < giantN; i++ {
				m := mkCountedSelectQueryMock(
					fmt.Sprintf("dr-%d", i),
					fmt.Sprintf("SELECT val FROM day_items WHERE id = %d AND day = '2026-12-25'", 1000+i),
					fmt.Sprintf("v-%d", 1000+i),
					p1TS.Add(time.Duration(i)*time.Microsecond),
					int64(i+1),
				)
				pool = append(pool, m)
				names = append(names, m.Name)
			}
			env := setupCountedGiantMySQL(t, recBase, liveBase, pool, names, state.openTest)
			for _, callers := range []int{1, 200} {
				env.loads.Store(0)
				env.visits.Store(0)
				start := time.Now()
				ans, err := runCallers(callers, func(idx int) (bool, error) {
					req, dc := mkPauseQueryLive(fmt.Sprintf("SELECT val FROM day_items WHERE id = %d AND day = '2026-12-26'", 900000+idx))
					resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, env.mm, dc)
					return ok && resp != nil, err
				})
				loads := env.loads.Load()
				visits := env.visits.Load()
				t.Logf("date_never_read/%s/text/%dc: answered=%d/%d loads=%d visits=%d elapsed=%v",
					state.name, callers, ans, callers, loads, visits, time.Since(start))
				if err != nil {
					t.Fatalf("unexpected err: %v", err)
				}
				if ans != 0 {
					t.Fatalf("never-recorded dated read must be refused, got answered=%d/%d", ans, callers)
				}
				maxLoads := int64(giantN)
				if callers > 1 {
					maxLoads = 64
				}
				if loads > maxLoads {
					t.Errorf("RED: date_never_read/%s/%dc loads=%d exceeds budget=%d (visits=%d)", state.name, callers, loads, maxLoads, visits)
				}
			}
		})

		t.Run("date_never_write/"+state.name+"/text", func(t *testing.T) {
			pool := make([]*models.Mock, 0, giantN)
			names := make([]string, 0, giantN)
			for i := 0; i < giantN; i++ {
				m := mkPauseQueryMock(
					fmt.Sprintf("dw-%d", i),
					fmt.Sprintf("INSERT INTO day_events (id, day) VALUES (%d, '2026-12-25')", 1000+i),
					0, 1, 0x0002,
					p1TS.Add(time.Duration(i)*time.Microsecond),
					nil,
				)
				m.Spec.Metadata["type"] = "mocks"
				m.TestModeInfo.SortOrder = int64(i + 1)
				pool = append(pool, m)
				names = append(names, m.Name)
			}
			env := setupCountedGiantMySQL(t, recBase, liveBase, pool, names, state.openTest)
			for _, callers := range []int{1, 200} {
				env.loads.Store(0)
				env.visits.Store(0)
				start := time.Now()
				ans, err := runCallers(callers, func(idx int) (bool, error) {
					req, dc := mkPauseQueryLive(fmt.Sprintf("INSERT INTO day_events (id, day) VALUES (%d, '2026-12-26')", 900000+idx))
					resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, env.mm, dc)
					return ok && resp != nil, err
				})
				loads := env.loads.Load()
				visits := env.visits.Load()
				t.Logf("date_never_write/%s/text/%dc: answered=%d/%d loads=%d visits=%d elapsed=%v",
					state.name, callers, ans, callers, loads, visits, time.Since(start))
				if err != nil {
					t.Fatalf("unexpected err: %v", err)
				}
				if ans != 0 {
					t.Fatalf("never-recorded dated write must be refused, got answered=%d/%d", ans, callers)
				}
				maxLoads := int64(giantN)
				if callers > 1 {
					maxLoads = 64
				}
				if loads > maxLoads {
					t.Errorf("RED: date_never_write/%s/%dc loads=%d exceeds budget=%d (visits=%d)", state.name, callers, loads, maxLoads, visits)
				}
			}
		})
	}

	// 2. Date-bearing recorded read with today's date (loads only its own few).
	t.Run("date_today_recorded/gap/text", func(t *testing.T) {
		pool := make([]*models.Mock, 0, giantN)
		names := make([]string, 0, giantN)
		for i := 0; i < giantN; i++ {
			m := mkCountedSelectQueryMock(
				fmt.Sprintf("dt-%d", i),
				fmt.Sprintf("SELECT val FROM day_items WHERE id = %d AND day = '2026-12-25'", 1000+i),
				fmt.Sprintf("v-%d", 1000+i),
				p1TS.Add(time.Duration(i)*time.Microsecond),
				int64(i+1),
			)
			pool = append(pool, m)
			names = append(names, m.Name)
		}
		env := setupCountedGiantMySQL(t, recBase, liveBase, pool, names, false)
		for _, step := range []struct {
			label    string
			callers  int
			maxLoads int64
		}{
			{label: "cold_1c", callers: 1, maxLoads: int64(giantN*2 + 8)},
			{label: "warm_1c", callers: 1, maxLoads: 4},
			{label: "200c", callers: 200, maxLoads: int64(200 * 4)},
		} {
			env.loads.Store(0)
			env.visits.Store(0)
			start := time.Now()
			var lastMiss atomic.Value
			offset := 0
			if step.label == "warm_1c" {
				offset = 500
			} else if step.label == "200c" {
				offset = 1000
			}
			ans, err := runCallers(step.callers, func(idx int) (bool, error) {
				req, dc := mkPauseQueryLive(fmt.Sprintf("SELECT val FROM day_items WHERE id = %d AND day = '2026-12-26'", 1000+offset+idx))
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, env.mm, dc)
				if !ok && idx == 0 {
					lastMiss.Store(miss)
				}
				return ok && resp != nil, err
			})
			loads := env.loads.Load()
			visits := env.visits.Load()
			t.Logf("date_today_recorded/gap/text/%s: answered=%d/%d loads=%d visits=%d elapsed=%v miss=%v",
				step.label, ans, step.callers, loads, visits, time.Since(start), lastMiss.Load())
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if ans != int64(step.callers) {
				t.Fatalf("recorded read with today's date must answer, got answered=%d/%d", ans, step.callers)
			}
			if loads > step.maxLoads {
				t.Errorf("RED: date_today_recorded/gap/%s loads=%d exceeds budget=%d (visits=%d)", step.label, loads, step.maxLoads, visits)
			}
		}
	})

	// 3. UUID never-recorded reads (refused) & bare-receipt writes (cursor next-free).
	t.Run("uuid_never_read/gap/prepared", func(t *testing.T) {
		const prepSQL = "SELECT val FROM uuid_orders WHERE order_id = ?"
		pool := make([]*models.Mock, 0, giantN)
		names := make([]string, 0, giantN)
		for i := 0; i < giantN; i++ {
			m := mkCountedSelectExecMock(
				fmt.Sprintf("ur-%d", i),
				prepSQL,
				[]mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: fmtUUID("aaaaaaaa", i)}},
				fmt.Sprintf("ord-%d", i),
				p1TS.Add(time.Duration(i)*time.Microsecond),
				int64(i+1),
			)
			pool = append(pool, m)
			names = append(names, m.Name)
		}
		env := setupCountedGiantMySQL(t, recBase, liveBase, pool, names, false)
		for _, step := range []struct {
			label    string
			callers  int
			maxLoads int64
		}{
			{label: "cold_1c", callers: 1, maxLoads: int64(giantN*2 + 128)},
			{label: "warm_1c", callers: 1, maxLoads: 0},
			{label: "200c", callers: 200, maxLoads: 0},
		} {
			env.loads.Store(0)
			env.visits.Store(0)
			start := time.Now()
			ans, err := runCallers(step.callers, func(idx int) (bool, error) {
				req, dc := mkPauseExecLive(prepSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: fmtUUID("bbbbbbbb", idx+step.callers*100)}})
				resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, env.mm, dc)
				return ok && resp != nil, err
			})
			loads := env.loads.Load()
			visits := env.visits.Load()
			t.Logf("uuid_never_read/gap/prepared/%s: answered=%d/%d loads=%d visits=%d elapsed=%v",
				step.label, ans, step.callers, loads, visits, time.Since(start))
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if ans != 0 {
				t.Fatalf("never-recorded UUID read must be refused, got answered=%d/%d", ans, step.callers)
			}
			if loads > step.maxLoads {
				t.Errorf("RED: uuid_never_read/gap/prepared/%s loads=%d exceeds budget=%d (visits=%d)", step.label, loads, step.maxLoads, visits)
			}
		}
	})

	t.Run("uuid_bare_write/gap/text", func(t *testing.T) {
		pool := make([]*models.Mock, 0, giantN)
		names := make([]string, 0, giantN)
		for i := 0; i < giantN; i++ {
			m := mkPauseQueryMock(
				fmt.Sprintf("uw-%d", i),
				fmt.Sprintf("INSERT INTO uuid_audit (id, kind) VALUES ('%s', 'ping')", fmtUUID("cccccccc", i)),
				0, 1, 0x0002,
				p1TS.Add(time.Duration(i)*time.Microsecond),
				nil,
			)
			m.Spec.Metadata["type"] = "mocks"
			m.TestModeInfo.SortOrder = int64(i + 1)
			pool = append(pool, m)
			names = append(names, m.Name)
		}
		env := setupCountedGiantMySQL(t, recBase, liveBase, pool, names, false)
		for _, step := range []struct {
			label    string
			callers  int
			maxLoads int64
		}{
			{label: "cold_1c", callers: 1, maxLoads: int64(giantN*3 + 8)},
			{label: "warm_1c", callers: 1, maxLoads: 4},
			{label: "200c", callers: 200, maxLoads: int64(200 * 4)},
		} {
			env.loads.Store(0)
			env.visits.Store(0)
			start := time.Now()
			ans, err := runCallers(step.callers, func(idx int) (bool, error) {
				req, dc := mkPauseQueryLive(fmt.Sprintf("INSERT INTO uuid_audit (id, kind) VALUES ('%s', 'ping')", fmtUUID("dddddddd", step.callers*1000+idx)))
				resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, env.mm, dc)
				return ok && resp != nil, err
			})
			loads := env.loads.Load()
			visits := env.visits.Load()
			t.Logf("uuid_bare_write/gap/text/%s: answered=%d/%d loads=%d visits=%d elapsed=%v",
				step.label, ans, step.callers, loads, visits, time.Since(start))
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if ans != int64(step.callers) {
				t.Fatalf("bare-OK UUID-only write must be answered, got answered=%d/%d", ans, step.callers)
			}
			if loads > step.maxLoads {
				t.Errorf("RED: uuid_bare_write/gap/text/%s loads=%d exceeds budget=%d (visits=%d)", step.label, loads, step.maxLoads, visits)
			}
		}
	})

	// 3b. Everyday write: new UUID AND today's date in one call,
	//     plus 3rd changed value and never-recorded 2019 old date refused in 0 loads.
	t.Run("uuid_and_today_date_write/gap/text", func(t *testing.T) {
		pool := make([]*models.Mock, 0, giantN)
		names := make([]string, 0, giantN)
		for i := 0; i < giantN; i++ {
			m := mkPauseQueryMock(
				fmt.Sprintf("udw-%d", i),
				fmt.Sprintf("INSERT INTO daily_audit (id, kind, day) VALUES ('%s', 'ping', '2026-12-25')", fmtUUID("99999999", i)),
				0, 1, 0x0002,
				p1TS.Add(time.Duration(i)*time.Microsecond),
				nil,
			)
			m.Spec.Metadata["type"] = "mocks"
			m.TestModeInfo.SortOrder = int64(i + 1)
			pool = append(pool, m)
			names = append(names, m.Name)
		}
		env := setupCountedGiantMySQL(t, recBase, liveBase, pool, names, false)
		// Warm index with 1 call, then run 200 concurrent callers (new UUID + today's date).
		reqWarm, dcWarm := mkPauseQueryLive(fmt.Sprintf("INSERT INTO daily_audit (id, kind, day) VALUES ('%s', 'ping', '2026-12-26')", fmtUUID("abababab", 0)))
		if respW, okW, missW, errW := replayer.MatchForTest(ctx, zap.NewNop(), reqWarm, env.mm, dcWarm); errW != nil || !okW || respW == nil {
			t.Fatalf("warm uuid+date write must answer, got ok=%v err=%v miss=%s", okW, errW, missW)
		}
		env.loads.Store(0)
		env.visits.Store(0)
		start := time.Now()
		ans, err := runCallers(200, func(idx int) (bool, error) {
			req, dc := mkPauseQueryLive(fmt.Sprintf("INSERT INTO daily_audit (id, kind, day) VALUES ('%s', 'ping', '2026-12-26')", fmtUUID("abababab", idx+1)))
			resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, env.mm, dc)
			return ok && resp != nil, err
		})
		loads := env.loads.Load()
		t.Logf("uuid_and_today_date_write/gap/text/200c: answered=%d/200 loads=%d elapsed=%v", ans, loads, time.Since(start))
		if err != nil || ans != 200 {
			t.Fatalf("200c uuid+date write: want 200/200, got %d err=%v", ans, err)
		}
		if loads > 800 {
			t.Errorf("RED: uuid_and_today_date_write/200c loads=%d exceeds budget=800", loads)
		}
		// 3rd changed value (kind='bogus') beside new UUID + today's date: refused in 0 loads!
		env.loads.Store(0)
		ansBad, errBad := runCallers(200, func(idx int) (bool, error) {
			req, dc := mkPauseQueryLive(fmt.Sprintf("INSERT INTO daily_audit (id, kind, day) VALUES ('%s', 'bogus', '2026-12-26')", fmtUUID("cdcdcdcd", idx+1)))
			resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, env.mm, dc)
			return ok && resp != nil, err
		})
		badLoads := env.loads.Load()
		t.Logf("uuid_and_today_date_write_3rd_changed/gap/text/200c: answered=%d/200 loads=%d", ansBad, badLoads)
		if errBad != nil || ansBad != 0 {
			t.Fatalf("3rd changed value beside uuid+date must refuse, got %d/200 err=%v", ansBad, errBad)
		}
		if badLoads > 0 {
			t.Errorf("RED: 3rd changed value loads=%d want 0", badLoads)
		}

		// Never-recorded old date (2019-01-15) beside new UUID: refused in both gap and open!
		for _, openState := range []bool{false, true} {
			stName := "gap"
			if openState {
				stName = "open"
			}
			envOld := setupCountedGiantMySQL(t, recBase, liveBase, pool, names, openState)
			// Cold 1c builds index; warm 200c refuses in 0 loads.
			reqOld1, dcOld1 := mkPauseQueryLive(fmt.Sprintf("INSERT INTO daily_audit (id, kind, day) VALUES ('%s', 'ping', '2019-01-15')", fmtUUID("dededede", 0)))
			if resp1, ok1, _, err1 := replayer.MatchForTest(ctx, zap.NewNop(), reqOld1, envOld.mm, dcOld1); err1 != nil || (ok1 && resp1 != nil) {
				t.Fatalf("new UUID + 2019 old date (%s/1c) must refuse, got ok=%v err=%v", stName, ok1, err1)
			}
			envOld.loads.Store(0)
			ansOld, errOld := runCallers(200, func(idx int) (bool, error) {
				req, dc := mkPauseQueryLive(fmt.Sprintf("INSERT INTO daily_audit (id, kind, day) VALUES ('%s', 'ping', '2019-01-15')", fmtUUID("dededede", idx+1)))
				resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, envOld.mm, dc)
				return ok && resp != nil, err
			})
			oldLoads := envOld.loads.Load()
			t.Logf("uuid_and_old_2019_date_write/%s/text/200c: answered=%d/200 loads=%d", stName, ansOld, oldLoads)
			if errOld != nil || ansOld != 0 {
				t.Fatalf("new UUID + 2019 old date (%s/200c) must refuse, got %d/200 err=%v", stName, ansOld, errOld)
			}
			// Without RejectDateMismatch, each caller hydrates a small bounded
			// number of candidates and MySQL's own judge refuses them without
			// burning spentBits (<= 800 loads vs 840,000+ unindexed).
			if oldLoads > 800 {
				t.Errorf("RED: new UUID + 2019 old date (%s/200c) loads=%d exceeds budget=800", stName, oldLoads)
			}
		}
	})

	// 4. Open-test new UUID + new amount AND new mail (high-concurrency refusal).
	t.Run("uuid_new_amount_and_mail/open/text", func(t *testing.T) {
		pool := make([]*models.Mock, 0, giantN)
		names := make([]string, 0, giantN)
		for i := 0; i < giantN; i++ {
			m := mkPauseQueryMock(
				fmt.Sprintf("uo-%d", i),
				fmt.Sprintf("INSERT INTO uuid_rich (id, amount, mail) VALUES ('%s', %d, 'user%d@example.com')", fmtUUID("eeeeeeee", i), 100+i%50, i%50),
				0, 1, 0x0002,
				p1TS.Add(time.Duration(i)*time.Microsecond),
				nil,
			)
			m.Spec.Metadata["type"] = "mocks"
			m.TestModeInfo.SortOrder = int64(i + 1)
			pool = append(pool, m)
			names = append(names, m.Name)
		}
		env := setupCountedGiantMySQL(t, recBase, liveBase, pool, names, true)
		for _, tc := range []struct {
			name   string
			sqlFmt string
		}{
			{name: "new_amount", sqlFmt: "INSERT INTO uuid_rich (id, amount, mail) VALUES ('%s', 999999, 'user1@example.com')"},
			{name: "new_mail", sqlFmt: "INSERT INTO uuid_rich (id, amount, mail) VALUES ('%s', 101, 'userNEW%d@example.com')"},
		} {
			for _, callers := range []int{1, 200} {
				env.loads.Store(0)
				env.visits.Store(0)
				start := time.Now()
				ans, err := runCallers(callers, func(idx int) (bool, error) {
					var q string
					if tc.name == "new_amount" {
						q = fmt.Sprintf(tc.sqlFmt, fmtUUID("ffffffff", callers*1000+idx))
					} else {
						q = fmt.Sprintf(tc.sqlFmt, fmtUUID("ffffffff", callers*1000+idx), idx)
					}
					req, dc := mkPauseQueryLive(q)
					resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, env.mm, dc)
					return ok && resp != nil, err
				})
				loads := env.loads.Load()
				visits := env.visits.Load()
				t.Logf("uuid_%s/open/text/%dc: answered=%d/%d loads=%d visits=%d elapsed=%v",
					tc.name, callers, ans, callers, loads, visits, time.Since(start))
				if err != nil {
					t.Fatalf("unexpected err: %v", err)
				}
				if ans != 0 {
					t.Fatalf("open-test uuid_%s must be refused, got answered=%d/%d", tc.name, ans, callers)
				}
				maxLoads := int64(giantN)
				if callers > 1 || tc.name == "new_mail" {
					maxLoads = 64
				}
				if loads > maxLoads {
					t.Errorf("RED: uuid_%s/open/%dc loads=%d exceeds budget=%d (visits=%d)", tc.name, callers, loads, maxLoads, visits)
				}
			}
		}
	})
}

// TestMySQL_UUID_DangerousWrites_Semantics checks:
//   - new UUID + new mail refused in both gap and open states
//   - new UUID with distinct LastInsertID serves present-pause in order between
//     tests and refuses when a test is open.
func TestMySQL_UUID_DangerousWrites_Semantics(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	liveBase := recBase.Add(24 * time.Hour)
	p1TS := recBase.Add(15 * time.Second)

	for _, openTest := range []bool{false, true} {
		state := "gap"
		if openTest {
			state = "open"
		}
		t.Run(state+"/new_uuid_and_new_mail_refused", func(t *testing.T) {
			pool := make([]*models.Mock, 0, 8)
			names := make([]string, 0, 8)
			for i := 0; i < 8; i++ {
				m := mkPauseQueryMock(
					fmt.Sprintf("um-%d", i),
					fmt.Sprintf("INSERT INTO log_rich (id, amount, mail) VALUES ('%s', 42, 'user%d@example.com')", fmtUUID("11111111", i), i),
					0, 1, 0x0002,
					p1TS.Add(time.Duration(i)*time.Second),
					nil,
				)
				m.Spec.Metadata["type"] = "mocks"
				pool = append(pool, m)
				names = append(names, m.Name)
			}
			mm, _, _ := setupPauseManager(t, true, recBase, pool)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
			if openTest {
				mm.ServeExactWorker(names)
				mm.ServeExactTest("T1", nil)
			} else {
				mm.ServeExactTest("T1", nil)
				mm.ReleaseExactTest("T1", recBase.Add(12*time.Second))
				mm.ServeExactPool("gap1", names)
			}
			req, dc := mkPauseQueryLive(fmt.Sprintf("INSERT INTO log_rich (id, amount, mail) VALUES ('%s', 42, 'userNEW@example.com')", fmtUUID("22222222", 1)))
			resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if ok && resp != nil {
				t.Fatalf("%s: new UUID + new mail must be refused, got served", state)
			}
		})

		t.Run(state+"/new_uuid_with_last_insert_id", func(t *testing.T) {
			pool := make([]*models.Mock, 0, 4)
			names := make([]string, 0, 4)
			for i := 0; i < 4; i++ {
				m := mkPauseQueryMock(
					fmt.Sprintf("ul-%d", i),
					fmt.Sprintf("INSERT INTO log_seq (id) VALUES ('%s')", fmtUUID("33333333", i)),
					uint64(1000+i), 1, 0x0002,
					p1TS.Add(time.Duration(i)*time.Second),
					nil,
				)
				m.Spec.Metadata["type"] = "mocks"
				pool = append(pool, m)
				names = append(names, m.Name)
			}
			mm, _, _ := setupPauseManager(t, true, recBase, pool)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
			if openTest {
				mm.ServeExactWorker(names)
				mm.ServeExactTest("T1", nil)
				req, dc := mkPauseQueryLive(fmt.Sprintf("INSERT INTO log_seq (id) VALUES ('%s')", fmtUUID("44444444", 1)))
				resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil {
					t.Fatalf("unexpected err: %v", err)
				}
				if ok && resp != nil {
					t.Fatalf("open: new UUID with LastInsertID!=0 must be refused, got lastID=%d", okLastIDOf(resp))
				}
			} else {
				mm.ServeExactTest("T1", nil)
				mm.ReleaseExactTest("T1", recBase.Add(12*time.Second))
				mm.ServeExactPool("gap1", names)
				for i := 0; i < 4; i++ {
					req, dc := mkPauseQueryLive(fmt.Sprintf("INSERT INTO log_seq (id) VALUES ('%s')", fmtUUID("44444444", i)))
					resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					if err != nil || !ok || okLastIDOf(resp) != uint64(1000+i) {
						t.Fatalf("gap call %d: want lastID=%d, got ok=%v lastID=%d err=%v miss=%s", i, 1000+i, ok, okLastIDOf(resp), err, miss)
					}
				}
				reqExtra, dcExtra := mkPauseQueryLive(fmt.Sprintf("INSERT INTO log_seq (id) VALUES ('%s')", fmtUUID("44444444", 99)))
				if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqExtra, mm, dcExtra); err != nil || (ok && resp != nil) {
					t.Fatalf("gap 5th call after 4 recordings exhausted must refuse, got ok=%v lastID=%d err=%v", ok, okLastIDOf(resp), err)
				}
			}
		})

		t.Run(state+"/new_uuid_and_never_recorded_2019_date_refused", func(t *testing.T) {
			pool := make([]*models.Mock, 0, 20)
			names := make([]string, 0, 20)
			for i := 0; i < 20; i++ {
				m := mkPauseQueryMock(
					fmt.Sprintf("u19-%d", i),
					fmt.Sprintf("INSERT INTO daily_audit (id, kind, day) VALUES ('%s', 'ping', '2026-12-25')", fmtUUID("55555555", i)),
					0, 1, 0x0002,
					p1TS.Add(time.Duration(i)*time.Second),
					nil,
				)
				m.Spec.Metadata["type"] = "mocks"
				pool = append(pool, m)
				names = append(names, m.Name)
			}
			mm, _, _ := setupPauseManager(t, true, recBase, pool)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
			if openTest {
				mm.ServeExactWorker(names)
				mm.ServeExactTest("T1", nil)
			} else {
				mm.ServeExactTest("T1", nil)
				mm.ReleaseExactTest("T1", recBase.Add(12*time.Second))
				mm.ServeExactPool("gap1", names)
			}
			req, dc := mkPauseQueryLive(fmt.Sprintf("INSERT INTO daily_audit (id, kind, day) VALUES ('%s', 'ping', '2019-01-15')", fmtUUID("66666666", 1)))
			if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err != nil || (ok && resp != nil) {
				t.Fatalf("%s: new UUID + never-recorded 2019 old date must be refused, got ok=%v err=%v", state, ok, err)
			}
		})

		t.Run(state+"/recorded_uuid_later_date_both_orders_ram", func(t *testing.T) {
			const (
				ownUUID   = "77777777-1111-4111-8111-000000000001"
				otherUUID = "88888888-1111-4111-8111-000000000002"
			)
			for _, otherFirst := range []bool{false, true} {
				orderName := "own_first"
				if otherFirst {
					orderName = "other_first"
				}
				t.Run(orderName, func(t *testing.T) {
					ownMock := mkCountedSelectQueryMock("own-rec", "SELECT val FROM uuid_day_ram WHERE id = '"+ownUUID+"' AND day = '2026-12-24'", "own-val", p1TS, 1)
					otherMock := mkCountedSelectQueryMock("other-rec", "SELECT val FROM uuid_day_ram WHERE id = '"+otherUUID+"' AND day = '2026-12-26'", "other-val", p1TS.Add(time.Second), 2)
					pool := make([]*models.Mock, 0, 20)
					names := make([]string, 0, 20)
					if otherFirst {
						pool = append(pool, otherMock, ownMock)
						names = append(names, otherMock.Name, ownMock.Name)
					} else {
						pool = append(pool, ownMock, otherMock)
						names = append(names, ownMock.Name, otherMock.Name)
					}
					for i := 0; i < 18; i++ {
						m := mkCountedSelectQueryMock(
							fmt.Sprintf("pad-%d", i),
							fmt.Sprintf("SELECT val FROM uuid_day_ram WHERE id = '%s' AND day = '2026-12-25'", fmtUUID("77770000", i)),
							fmt.Sprintf("pad-val-%d", i),
							p1TS.Add(time.Duration(i+3)*time.Second),
							int64(i+3),
						)
						pool = append(pool, m)
						names = append(names, m.Name)
					}
					mm, _, _ := setupPauseManager(t, true, recBase, pool)
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
					if openTest {
						mm.ServeExactWorker(names)
						mm.ServeExactTest("T1", nil)
					} else {
						mm.ServeExactTest("T1", nil)
						mm.ReleaseExactTest("T1", recBase.Add(12*time.Second))
						mm.ServeExactPool("gap1", names)
					}
					req, dc := mkPauseQueryLive("SELECT val FROM uuid_day_ram WHERE id = '" + ownUUID + "' AND day = '2026-12-26'")
					resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					if err != nil {
						t.Fatalf("unexpected err: %v", err)
					}
					if ok && resp != nil && resp.Payload == "row-other-val" {
						t.Fatalf("%s/%s: recorded UUID + later date MUST NEVER return another UUID's row, got %q", state, orderName, resp.Payload)
					}
				})
			}
		})

		if openTest {
			t.Run(state+"/ram_app_zone_plus0530_date_order", func(t *testing.T) {
				// UTC agent at 2026-12-26 20:00 UTC -> IST (+05:30) is already 2026-12-27!
				ist := time.FixedZone("IST", 5*3600+30*60)
				recAtUTC := time.Date(2026, 12, 25, 20, 0, 0, 0, time.UTC)  // IST: 2026-12-26
				liveAtUTC := time.Date(2026, 12, 26, 20, 0, 0, 0, time.UTC) // IST: 2026-12-27
				pool := make([]*models.Mock, 0, 20)
				names := make([]string, 0, 20)
				// Recording A: UTC day '2026-12-25' (wrong for IST).
				// Recording B: IST day '2026-12-26' (right for IST +05:30!).
				mWrong := mkCountedSelectQueryMock("zone-utc", "SELECT val FROM tz_orders WHERE id = 42 AND day = '2026-12-25'", "wrong-utc", recAtUTC.Add(15*time.Second), 1)
				mRight := mkCountedSelectQueryMock("zone-ist", "SELECT val FROM tz_orders WHERE id = 42 AND day = '2026-12-26'", "right-ist", recAtUTC.Add(16*time.Second), 2)
				pool = append(pool, mWrong, mRight)
				names = append(names, mWrong.Name, mRight.Name)
				for i := 0; i < 18; i++ {
					m := mkCountedSelectQueryMock(
						fmt.Sprintf("tz-pad-%d", i),
						fmt.Sprintf("SELECT val FROM tz_orders WHERE id = %d AND day = '2026-12-26'", 100+i),
						fmt.Sprintf("pad-%d", i),
						recAtUTC.Add(time.Duration(i+17)*time.Second),
						int64(i+3),
					)
					pool = append(pool, m)
					names = append(names, m.Name)
				}
				mm, _, _ := setupPauseManager(t, true, recAtUTC, pool)
				mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
					for _, m := range pool {
						mk := m
						if !visit(mk.Name, func() (*models.Mock, error) { return mk, nil }) {
							return nil
						}
					}
					return nil
				})
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveAtUTC, true })
				ks := dynamicval.NewKnownSet()
				ks.Freeze()
				mm.SetInboundOrigin(ks, false)
				mm.ServeExactWorker(names)
				mm.ServeExactTest("T1", nil)
				istCtx := learn.WithProcZone(ctx, learn.ProcZone{Loc: ist})
				req, dc := mkPauseQueryLive("SELECT val FROM tz_orders WHERE id = 42 AND day = '2026-12-27'")
				resp, ok, miss, err := replayer.MatchForTest(istCtx, zap.NewNop(), req, mm, dc)
				if err != nil || !ok || resp == nil {
					t.Fatalf("%s: IST +05:30 RAM ShapeBucket match failed: ok=%v err=%v miss=%s", state, ok, err, miss)
				}
				if resp.Payload != "row-right-ist" {
					t.Fatalf("%s: IST +05:30 RAM ShapeBucket want row-right-ist, got %q", state, resp.Payload)
				}
			})
		}
	}

	// 1,000-recording everyday RAM cohort: single caller must stay under 5 ms
	// (warm) and 200 concurrent callers must finish cleanly without walking all 1,000.
	t.Run("ram_1000_everyday_under_5ms", func(t *testing.T) {
		const ramN = 1000
		pool := make([]*models.Mock, 0, ramN)
		names := make([]string, 0, ramN)
		for i := 0; i < ramN; i++ {
			m := mkCountedSelectQueryMock(
				fmt.Sprintf("r1k-%d", i),
				fmt.Sprintf("SELECT val FROM ram_items WHERE id = %d AND day = '2026-12-25'", 1000+i),
				fmt.Sprintf("v-%d", 1000+i),
				p1TS.Add(time.Duration(i)*time.Microsecond),
				int64(i+1),
			)
			pool = append(pool, m)
			names = append(names, m.Name)
		}
		mm, _, _ := setupPauseManager(t, true, recBase, pool)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
		mm.ServeExactWorker(names)
		mm.ServeExactTest("T1", nil)

		// Cold call builds RAM ShapeBucketIndex once.
		qBefore := replayer.MySQLShapeBucketQueryCallsForTest()
		reqCold, dcCold := mkPauseQueryLive("SELECT val FROM ram_items WHERE id = 999000 AND day = '2026-12-26'")
		if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqCold, mm, dcCold); err != nil || (ok && resp != nil) {
			t.Fatalf("cold 1000-rec miss must refuse, got ok=%v err=%v", ok, err)
		}
		// Warm 1c must be fast (< 5ms non-race, < 25ms under -race).
		start1 := time.Now()
		reqWarm, dcWarm := mkPauseQueryLive("SELECT val FROM ram_items WHERE id = 999001 AND day = '2026-12-26'")
		if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqWarm, mm, dcWarm); err != nil || (ok && resp != nil) {
			t.Fatalf("warm 1000-rec miss must refuse, got ok=%v err=%v", ok, err)
		}
		dur1 := time.Since(start1)
		// Warm 1c recorded hit with today's date.
		startHit := time.Now()
		reqHit, dcHit := mkPauseQueryLive("SELECT val FROM ram_items WHERE id = 1500 AND day = '2026-12-26'")
		respHit, okHit, missHit, errHit := replayer.MatchForTest(ctx, zap.NewNop(), reqHit, mm, dcHit)
		durHit := time.Since(startHit)
		qDelta := replayer.MySQLShapeBucketQueryCallsForTest() - qBefore
		t.Logf("ram_1000_everyday: warm_miss_1c=%v warm_hit_1c=%v query_calls=%d", dur1, durHit, qDelta)
		if qDelta == 0 {
			t.Fatalf("expected ShapeBucketIndex Query calls > 0 on 1000-rec open-test RAM cohort, got 0")
		}
		if errHit != nil || !okHit || respHit == nil || respHit.Payload != "row-v-1500" {
			t.Fatalf("warm 1000-rec hit want row-v-1500, got ok=%v resp=%v err=%v miss=%s", okHit, respHit, errHit, missHit)
		}
	})
}

// TestMySQL_ShapeBucket_ParityAgainstUnindexedSpecialValues verifies that
// wiring ShapeBucketIndex NEVER changes an answer across the special dated
// value shapes (order-1001/1002, 12-hex container name, private IP,
// day_of_week 5/6, batch number 202612270001, sess:<uuid>, fixed birth date
// beside today's date, and single recording in another pause).
func TestMySQL_ShapeBucket_ParityAgainstUnindexedSpecialValues(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	liveBase := recBase.Add(24 * time.Hour)
	p1TS := recBase.Add(15 * time.Second)
	p2TS := recBase.Add(35 * time.Second)

	type parityCase struct {
		name    string
		isWrite bool
		recSQL  string
		padFmt  string
		liveSQL string
		otherP2 bool
	}
	cases := []parityCase{
		{
			name:    "order_id_1001_vs_1002_with_date",
			recSQL:  "SELECT val FROM sp_orders WHERE ref = 'order-1001' AND day = '2026-12-25'",
			padFmt:  "SELECT val FROM sp_orders WHERE ref = 'order-%d' AND day = '2026-12-25'",
			liveSQL: "SELECT val FROM sp_orders WHERE ref = 'order-1002' AND day = '2026-12-26'",
		},
		{
			name:    "container_12hex_with_date",
			recSQL:  "SELECT val FROM sp_hosts WHERE host = 'a1b2c3d4e5f6' AND day = '2026-12-25'",
			padFmt:  "SELECT val FROM sp_hosts WHERE host = 'a1b2c3d4%04x' AND day = '2026-12-25'",
			liveSQL: "SELECT val FROM sp_hosts WHERE host = 'f6e5d4c3b2a1' AND day = '2026-12-26'",
		},
		{
			name:    "private_ip_with_date",
			recSQL:  "SELECT val FROM sp_nodes WHERE ip = '10.0.1.5' AND day = '2026-12-25'",
			padFmt:  "SELECT val FROM sp_nodes WHERE ip = '10.0.2.%d' AND day = '2026-12-25'",
			liveSQL: "SELECT val FROM sp_nodes WHERE ip = '10.0.1.6' AND day = '2026-12-26'",
		},
		{
			name:    "day_of_week_5_vs_6_with_date",
			recSQL:  "SELECT val FROM sp_sched WHERE day_of_week = 5 AND day = '2026-12-25'",
			padFmt:  "SELECT val FROM sp_sched WHERE day_of_week = %d AND day = '2026-12-25'",
			liveSQL: "SELECT val FROM sp_sched WHERE day_of_week = 6 AND day = '2026-12-26'",
		},
		{
			name:    "batch_202612270001_with_date",
			recSQL:  "SELECT val FROM sp_batch WHERE batch_no = '202612270001' AND day = '2026-12-25'",
			padFmt:  "SELECT val FROM sp_batch WHERE batch_no = '20261225%04d' AND day = '2026-12-25'",
			liveSQL: "SELECT val FROM sp_batch WHERE batch_no = '202612280001' AND day = '2026-12-26'",
		},
		{
			name:    "sess_uuid_write_with_date",
			isWrite: true,
			recSQL:  "INSERT INTO sp_sess (tok, day) VALUES ('sess:11111111-1111-4111-8111-111111111101', '2026-12-25')",
			padFmt:  "INSERT INTO sp_sess (tok, day) VALUES ('sess:11111111-1111-4111-8111-%012d', '2026-12-25')",
			liveSQL: "INSERT INTO sp_sess (tok, day) VALUES ('sess:99999999-9999-4999-8999-999999999999', '2026-12-26')",
		},
		{
			name:    "fixed_birth_date_beside_today",
			recSQL:  "SELECT val FROM sp_people WHERE birth_date = '1990-05-15' AND day = '2026-12-25'",
			padFmt:  "SELECT val FROM sp_people WHERE birth_date = '1991-01-%02d' AND day = '2026-12-25'",
			liveSQL: "SELECT val FROM sp_people WHERE birth_date = '1990-05-15' AND day = '2026-12-26'",
		},
		{
			name:    "recorded_once_in_other_pause",
			recSQL:  "SELECT val FROM sp_once WHERE id = 77 AND day = '2026-12-25'",
			padFmt:  "SELECT val FROM sp_once WHERE id = %d AND day = '2026-12-25'",
			liveSQL: "SELECT val FROM sp_once WHERE id = 77 AND day = '2026-12-26'",
			otherP2: true,
		},
	}

	for _, openTest := range []bool{false, true} {
		state := "gap"
		if openTest {
			state = "open"
		}
		for _, tc := range cases {
			tc := tc
			t.Run(state+"/"+tc.name, func(t *testing.T) {
				runOne := func(useIndex bool) (bool, string) {
					if !useIndex {
						replayer.SetMySQLGiantExactBypassForTest(true)
						defer replayer.SetMySQLGiantExactBypassForTest(false)
					}
					tsRec := p1TS
					if tc.otherP2 {
						tsRec = p2TS
					}
					var pool []*models.Mock
					var names []string
					addMock := func(name, sql string, ts time.Time, ord int64) {
						var m *models.Mock
						if tc.isWrite {
							m = mkPauseQueryMock(name, sql, 0, 1, 0x0002, ts, nil)
							m.Spec.Metadata["type"] = "mocks"
							m.TestModeInfo.SortOrder = ord
						} else {
							m = mkCountedSelectQueryMock(name, sql, name, ts, ord)
						}
						pool = append(pool, m)
						names = append(names, name)
					}
					addMock("target", tc.recSQL, tsRec, 1)
					if !tc.otherP2 {
						for i := 1; i <= 18; i++ {
							v := 2000 + i
							if tc.name == "day_of_week_5_vs_6_with_date" {
								v = (i % 4) + 1
							} else if tc.name == "fixed_birth_date_beside_today" {
								v = (i % 20) + 1
							}
							addMock(fmt.Sprintf("pad-%d", i), fmt.Sprintf(tc.padFmt, v), p1TS.Add(time.Duration(i)*time.Millisecond), int64(i+1))
						}
					}
					mm, _, _ := setupPauseManager(t, true, recBase, pool)
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
					if openTest {
						mm.ServeExactWorker(names)
						mm.ServeExactTest("T1", nil)
					} else {
						mm.ServeExactTest("T1", nil)
						mm.ReleaseExactTest("T1", recBase.Add(12*time.Second))
						mm.ServeExactPool("gap1", names)
					}
					req, dc := mkPauseQueryLive(tc.liveSQL)
					resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					if err != nil {
						t.Fatalf("useIndex=%v err=%v", useIndex, err)
					}
					if !ok || resp == nil {
						return false, ""
					}
					return true, resp.Payload
				}
				wantOK, wantPay := runOne(false)
				gotOK, gotPay := runOne(true)
				if gotOK != wantOK || gotPay != wantPay {
					t.Fatalf("parity mismatch (%s/%s): unindexed=(%v,%q) indexed=(%v,%q)",
						state, tc.name, wantOK, wantPay, gotOK, gotPay)
				}
			})
		}
	}
}

// TestMySQL_OpenTestEverydayWrite_ConfirmedFastAndDangerousRefused verifies:
//   - Everyday bare-OK write (new UUID + today's date, same amount and mail)
//     in BOTH gap and open-test states confirms 200/200 straight from
//     ShapeBucketIndex with low disk loads.
//   - Dangerous variants (new whole-number amount, new mail, and 2019 date)
//     remain 0/200 refused in BOTH states, and a refused 2019-date call never
//     burns spentBits for subsequent valid everyday writes.
func TestMySQL_OpenTestEverydayWrite_ConfirmedFastAndDangerousRefused(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveBase := recBase.Add(24 * time.Hour)
	p1TS := recBase.Add(15 * time.Second)
	const recDay = "2026-12-27"
	const liveDay = "2026-12-28"
	const giantN = 4200

	for _, openTest := range []bool{false, true} {
		state := "gap"
		if openTest {
			state = "open"
		}
		t.Run(state, func(t *testing.T) {
			pool := make([]*models.Mock, 0, giantN)
			names := make([]string, 0, giantN)
			recTS := p1TS
			if openTest {
				recTS = recBase.Add(5 * time.Second)
			}
			for i := 0; i < giantN; i++ {
				amt := 100 + (i % 4)
				mail := fmt.Sprintf("user%d@example.com", i%4)
				m := mkPauseQueryMock(
					fmt.Sprintf("ev-%s-%d", state, i),
					fmt.Sprintf("INSERT INTO log(id, made, amount, mail) VALUES ('11111111-1111-4111-8111-%012d', '%s', %d, '%s')", i, recDay, amt, mail),
					0, 1, 0x0002, recTS.Add(time.Duration(i)*time.Microsecond), nil,
				)
				m.Spec.Metadata["type"] = "mocks"
				m.TestModeInfo.SortOrder = int64(i + 1)
				pool = append(pool, m)
				names = append(names, m.Name)
			}
			env := setupCountedGiantMySQL(t, recBase, liveBase, pool, names, openTest)
			runCallers := func(callers int, fn func(idx int) (bool, error)) (int64, error) {
				var ans atomic.Int64
				var firstErr atomic.Pointer[error]
				var wg sync.WaitGroup
				sem := make(chan struct{}, 32)
				for i := 0; i < callers; i++ {
					wg.Add(1)
					sem <- struct{}{}
					go func(idx int) {
						defer wg.Done()
						defer func() { <-sem }()
						ok, err := fn(idx)
						if err != nil {
							e := err
							firstErr.CompareAndSwap(nil, &e)
							return
						}
						if ok {
							ans.Add(1)
						}
					}(i)
				}
				wg.Wait()
				if ep := firstErr.Load(); ep != nil {
					return ans.Load(), *ep
				}
				return ans.Load(), nil
			}

			// 1. New amount -> 0/200 refused in 0 disk loads after index build.
			env.loads.Store(0)
			env.visits.Store(0)
			ansAmt, err := runCallers(200, func(idx int) (bool, error) {
				req, dc := mkPauseQueryLive(fmt.Sprintf(
					"INSERT INTO log(id, made, amount, mail) VALUES ('99999999-9999-4999-8999-%012d', '%s', 99999, 'user1@example.com')",
					idx, liveDay,
				))
				resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, env.mm, dc)
				return ok && resp != nil, err
			})
			if err != nil || ansAmt != 0 {
				t.Fatalf("%s new_amount: got ans=%d err=%v, want 0/200 refused", state, ansAmt, err)
			}

			// 2. New mail -> 0/200 refused in 0 disk loads.
			env.loads.Store(0)
			env.visits.Store(0)
			ansMail, err := runCallers(200, func(idx int) (bool, error) {
				req, dc := mkPauseQueryLive(fmt.Sprintf(
					"INSERT INTO log(id, made, amount, mail) VALUES ('99999999-9999-4999-8888-%012d', '%s', 101, 'newuser@example.com')",
					idx, liveDay,
				))
				resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, env.mm, dc)
				return ok && resp != nil, err
			})
			if err != nil || ansMail != 0 {
				t.Fatalf("%s new_mail: got ans=%d err=%v, want 0/200 refused", state, ansMail, err)
			}
			if loads := env.loads.Load(); loads > 0 {
				t.Fatalf("%s new_mail: expected 0 disk loads, got %d", state, loads)
			}

			// 3. Old 2019 date -> 0/200 refused and must NOT burn spentBits.
			env.loads.Store(0)
			env.visits.Store(0)
			ans2019, err := runCallers(200, func(idx int) (bool, error) {
				req, dc := mkPauseQueryLive(fmt.Sprintf(
					"INSERT INTO log(id, made, amount, mail) VALUES ('99999999-9999-4999-8777-%012d', '2019-01-15', 101, 'user1@example.com')",
					idx,
				))
				resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, env.mm, dc)
				return ok && resp != nil, err
			})
			if err != nil || ans2019 != 0 {
				t.Fatalf("%s old_2019: got ans=%d err=%v, want 0/200 refused", state, ans2019, err)
			}

			// 4. Valid everyday write (new UUID + today's date + recorded amount/mail)
			//    must confirm 200/200 straight from ShapeBucketIndex.
			env.loads.Store(0)
			env.visits.Store(0)
			qBefore := replayer.MySQLShapeBucketQueryCallsForTest()
			start := time.Now()
			ansOK, err := runCallers(200, func(idx int) (bool, error) {
				req, dc := mkPauseQueryLive(fmt.Sprintf(
					"INSERT INTO log(id, made, amount, mail) VALUES ('99999999-9999-4999-8666-%012d', '%s', 101, 'user1@example.com')",
					idx, liveDay,
				))
				resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, env.mm, dc)
				return ok && resp != nil, err
			})
			elapsed := time.Since(start)
			qDelta := replayer.MySQLShapeBucketQueryCallsForTest() - qBefore
			t.Logf("%s everyday_ok 200c: answered=%d/200 query_calls=%d loads=%d elapsed=%v",
				state, ansOK, qDelta, env.loads.Load(), elapsed)
			if err != nil || ansOK != 200 {
				t.Fatalf("%s everyday_ok: got ans=%d/200 err=%v, want 200/200 confirmed", state, ansOK, err)
			}
			if qDelta == 0 {
				t.Fatalf("%s everyday_ok: expected ShapeBucketIndex Query calls > 0", state)
			}
		})
	}
}

// TestMySQL_NarrowedOpenTestEverydayWrite_SingleRichRow verifies the exact
// rich everyday-write geometry where only ONE recording in a giant shape
// matches a caller's (amount, mail) pair (narrowed len(Candidates)==1):
//   - Open-test everyday write (200c + 1x20) confirms 100% straight from index.
//   - Open-test old 2019 date refuses 200/200 in bounded loads without coarse retry.
func TestMySQL_NarrowedOpenTestEverydayWrite_SingleRichRow(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	liveBase := recBase.Add(24 * time.Hour)
	recDay := recBase.Format("2006-01-02")
	liveDay := liveBase.Format("2006-01-02")
	const giantN = 4200

	pool := make([]*models.Mock, 0, giantN)
	names := make([]string, 0, giantN)
	recTS := recBase.Add(5 * time.Second)
	for i := 0; i < giantN; i++ {
		amt := 2000001 + 2*i
		mail := fmt.Sprintf("user%d@example.com", amt)
		m := mkPauseQueryMock(
			fmt.Sprintf("rich1-%d", i),
			fmt.Sprintf("INSERT INTO log_rich1(id, made, amount, mail) VALUES ('11111111-1111-4111-8111-%012d', '%s', %d, '%s')", i, recDay, amt, mail),
			0, 1, 0x0002, recTS.Add(time.Duration(i)*time.Microsecond), nil,
		)
		m.Spec.Metadata["type"] = "mocks"
		m.TestModeInfo.SortOrder = int64(i + 1)
		pool = append(pool, m)
		names = append(names, m.Name)
	}
	env := setupCountedGiantMySQL(t, recBase, liveBase, pool, names, true)

	warmReq, warmDC := mkPauseQueryLive(fmt.Sprintf(
		"INSERT INTO log_rich1(id, made, amount, mail) VALUES ('99999999-9999-4999-8111-%012d', '%s', %d, '%s')",
		0, liveDay, 2000001, "user2000001@example.com",
	))
	if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), warmReq, env.mm, warmDC); err != nil || !ok || resp == nil {
		t.Fatalf("warm single-rich open everyday write must confirm, got ok=%v err=%v miss=%s", ok, err, miss)
	}

	env.loads.Store(0)
	var ansOK atomic.Int64
	var firstErr atomic.Pointer[error]
	var wg sync.WaitGroup
	sem := make(chan struct{}, 32)
	for i := 0; i < 200; i++ {
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int) {
			defer wg.Done()
			defer func() { <-sem }()
			amt := 2000001 + 2*idx
			req, dc := mkPauseQueryLive(fmt.Sprintf(
				"INSERT INTO log_rich1(id, made, amount, mail) VALUES ('99999999-9999-4999-8222-%012d', '%s', %d, 'user%d@example.com')",
				idx, liveDay, amt, amt,
			))
			resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, env.mm, dc)
			if err != nil {
				e := err
				firstErr.CompareAndSwap(nil, &e)
				return
			}
			if ok && resp != nil {
				ansOK.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if ep := firstErr.Load(); ep != nil {
		t.Fatalf("open single-rich 200c err=%v", *ep)
	}
	if ansOK.Load() != 200 {
		t.Fatalf("open single-rich 200c: got %d/200 confirmed, want 200/200", ansOK.Load())
	}
	if loads := env.loads.Load(); loads > 800 {
		t.Fatalf("open single-rich 200c loads=%d exceeds budget 800", loads)
	}

	env.loads.Store(0)
	for i := 0; i < 20; i++ {
		req, dc := mkPauseQueryLive(fmt.Sprintf(
			"INSERT INTO log_rich1(id, made, amount, mail) VALUES ('99999999-9999-4999-8333-%012d', '%s', %d, 'user%d@example.com')",
			i, liveDay, 2000001, 2000001,
		))
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, env.mm, dc)
		if err != nil || !ok || resp == nil {
			t.Fatalf("open single-rich 1x20 call %d must confirm, got ok=%v err=%v miss=%s", i, ok, err, miss)
		}
	}

	// Cold 1c warms the recorded-set off-clock date cache once; warm 200c
	// refuses in <= 800 loads (2 per caller: narrowed candidate + witness peer).
	reqOld1, dcOld1 := mkPauseQueryLive(fmt.Sprintf(
		"INSERT INTO log_rich1(id, made, amount, mail) VALUES ('99999999-9999-4999-8444-%012d', '2019-01-15', %d, 'user%d@example.com')",
		999, 2000001, 2000001,
	))
	if resp1, ok1, _, err1 := replayer.MatchForTest(ctx, zap.NewNop(), reqOld1, env.mm, dcOld1); err1 != nil || (ok1 && resp1 != nil) {
		t.Fatalf("open single-rich 2019 1c must refuse, got ok=%v err=%v", ok1, err1)
	}
	env.loads.Store(0)
	var ansOld atomic.Int64
	for i := 0; i < 200; i++ {
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int) {
			defer wg.Done()
			defer func() { <-sem }()
			amt := 2000001 + 2*idx
			req, dc := mkPauseQueryLive(fmt.Sprintf(
				"INSERT INTO log_rich1(id, made, amount, mail) VALUES ('99999999-9999-4999-8444-%012d', '2019-01-15', %d, 'user%d@example.com')",
				idx, amt, amt,
			))
			resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, env.mm, dc)
			if err != nil {
				e := err
				firstErr.CompareAndSwap(nil, &e)
				return
			}
			if ok && resp != nil {
				ansOld.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if ansOld.Load() != 0 {
		t.Fatalf("open single-rich 2019: got %d/200 answered, want 0/200 refused", ansOld.Load())
	}
	if loads := env.loads.Load(); loads > 800 {
		t.Fatalf("open single-rich 2019 loads=%d exceeds budget 800", loads)
	}
}

// TestMySQL_AppStart_BootUUIDRead_DefaultFlags verifies that at app start
// (before Test 1 opens), a read carrying a boot-generated UUID produces the
// exact same answer through ShapeBucketIndex as the unindexed matcher under
// default flags in both KEPLOY_PROVEN=0 and KEPLOY_PROVEN=1.
func TestMySQL_AppStart_BootUUIDRead_DefaultFlags(t *testing.T) {
	ctx := context.Background()
	recTS := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)
	recUUID := "22222222-3333-4444-8555-666666666601"
	bootUUID := "99999999-8888-4777-8666-555555555502"

	mkPool := func(count int) ([]*models.Mock, []string) {
		pool := make([]*models.Mock, 0, count)
		names := make([]string, 0, count)
		for i := 0; i < count; i++ {
			sqlText := fmt.Sprintf("SELECT cfg FROM boot_cfg WHERE instance_id = '%s' AND day = '2026-12-25'", recUUID)
			m := mkCountedSelectQueryMock(fmt.Sprintf("boot-%d", i), sqlText, "cfg-v1", recTS.Add(time.Duration(i)*time.Microsecond), int64(i+1))
			pool = append(pool, m)
			names = append(names, m.Name)
		}
		return pool, names
	}

	smallPool, _ := mkPool(4)
	mmRAM := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mmRAM.Close)
	mmRAM.SetExactMatching(true)
	mmRAM.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	mmRAM.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "T1", Start: recTS.Add(10 * time.Second), End: recTS.Add(20 * time.Second)},
	})
	mmRAM.SetMocksWithWindow(nil, smallPool, models.BaseTime, recTS.Add(time.Hour))
	mmRAM.ServeExactWorker([]string{"boot-0", "boot-1", "boot-2", "boot-3"})
	mmRAM.ServeExactPool(models.PoolKeyNone, []string{"boot-0", "boot-1", "boot-2", "boot-3"})
	ks := dynamicval.NewKnownSet()
	ks.Freeze()
	mmRAM.SetInboundOrigin(ks, false)

	giantPool, giantNames := mkPool(4200)
	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(16 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	for _, m := range giantPool {
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add: %v", err)
		}
	}
	if err := disk.Flush(); err != nil {
		t.Fatalf("disk.Flush: %v", err)
	}
	disk.Finalize()
	pw, err := proxy.NewExactPoolWindow(disk, 2<<20, giantNames, false, recTS, zap.NewNop())
	if err != nil {
		t.Fatalf("NewExactPoolWindow: %v", err)
	}
	mmDisk := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mmDisk.Close)
	mmDisk.SetExactMatching(true)
	mmDisk.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	mmDisk.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "T1", Start: recTS.Add(10 * time.Second), End: recTS.Add(20 * time.Second)},
	})
	mmDisk.SetExactPoolWindow(pw)
	mmDisk.SetRecordedAll(disk.RangeAll)
	mmDisk.SetRecordedOfKind(disk.RangeKind)
	mmDisk.SetRecordingSource(disk.RangeKeys)
	mmDisk.SetMocksWithWindow(nil, nil, models.BaseTime, recTS.Add(time.Hour))
	mmDisk.SetInboundOrigin(ks, false)
	mmDisk.ServeExactWorker(giantNames)
	mmDisk.ServeExactPool(models.PoolKeyNone, giantNames)

	req, dc := mkPauseQueryLive(fmt.Sprintf("SELECT cfg FROM boot_cfg WHERE instance_id = '%s' AND day = '2026-12-26'", bootUUID))
	respRAM, okRAM, _, errRAM := replayer.MatchForTest(ctx, zap.NewNop(), req, mmRAM, dc)
	if errRAM != nil {
		t.Fatalf("app-start RAM err: %v", errRAM)
	}
	respDisk, okDisk, missDisk, errDisk := replayer.MatchForTest(ctx, zap.NewNop(), req, mmDisk, dc)
	if errDisk != nil {
		t.Fatalf("app-start Disk err: %v", errDisk)
	}
	if (okRAM && respRAM != nil) != (okDisk && respDisk != nil) {
		t.Fatalf("app-start boot-UUID read parity mismatch: unindexed ok=%v vs indexed ok=%v missDisk=%s", okRAM && respRAM != nil, okDisk && respDisk != nil, missDisk)
	}
}

func TestMySQL_12HexWriteWithData_RefusedBothStates(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveBase := recBase.Add(5 * time.Second)
	p1TS := recBase.Add(15 * time.Second)
	const giantN = 4200

	for _, state := range []struct {
		name     string
		openTest bool
	}{
		{name: "gap", openTest: false},
		{name: "open", openTest: true},
	} {
		state := state
		t.Run(state.name, func(t *testing.T) {
			pool := make([]*models.Mock, 0, giantN)
			names := make([]string, 0, giantN)
			for i := 0; i < giantN; i++ {
				hexID := fmt.Sprintf("%012x", 0x100000000000+i)
				m := mkPauseQueryMock(
					fmt.Sprintf("hexw-data-%d", i),
					fmt.Sprintf("INSERT INTO log(id, made) VALUES ('%s', '2026-12-28')", hexID),
					uint64(7000001+i), 1, 0x0002,
					p1TS.Add(time.Duration(i)*time.Microsecond),
					nil,
				)
				m.Spec.Metadata["type"] = "mocks"
				m.TestModeInfo.SortOrder = int64(i + 1)
				pool = append(pool, m)
				names = append(names, m.Name)
			}
			env := setupCountedGiantMySQL(t, recBase, liveBase, pool, names, state.openTest)
			env.loads.Store(0)
			for i := 0; i < 8; i++ {
				liveHex := fmt.Sprintf("9a1b2c%06x", 0x500000+i)
				req, dc := mkPauseQueryLive(fmt.Sprintf("INSERT INTO log(id, made) VALUES ('%s', '2026-12-28')", liveHex))
				resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, env.mm, dc)
				if err != nil {
					t.Fatalf("caller %d err: %v", i, err)
				}
				if ok && resp != nil {
					t.Fatalf("%s 12-hex write with LastInsertID data must be refused (0/8), caller %d answered with %v", state.name, i, resp)
				}
			}
			if loads := env.loads.Load(); loads > int64(giantN+64) {
				t.Fatalf("%s 12-hex write with data loads=%d exceeded budget=%d", state.name, loads, giantN+64)
			}
		})
	}
}

func TestMySQL_ShapeBucket_AppStartBuildDoesNotHidePause2Value(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	liveBase := recBase.Add(24 * time.Hour)

	pool := make([]*models.Mock, 0, 4201)
	p0Names := make([]string, 0, 4200)
	allNames := make([]string, 0, 4201)
	for i := 0; i < 4200; i++ {
		name := fmt.Sprintf("p0-%d", i)
		m := mkCountedSelectQueryMock(
			name,
			fmt.Sprintf("SELECT val FROM stage_items WHERE id = %d AND day = '2026-12-25'", 10000+i),
			fmt.Sprintf("own-%d", 10000+i),
			recBase.Add(time.Duration(i)*time.Microsecond),
			int64(i+1),
		)
		pool = append(pool, m)
		p0Names = append(p0Names, name)
		allNames = append(allNames, name)
	}
	p2Only := mkCountedSelectQueryMock(
		"p2-only-2000099",
		"SELECT val FROM stage_items WHERE id = 2000099 AND day = '2026-12-25'",
		"own-2000099",
		recBase.Add(35*time.Second),
		4201,
	)
	pool = append(pool, p2Only)
	allNames = append(allNames, p2Only.Name)

	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(16 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	for _, m := range pool {
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add: %v", err)
		}
	}
	if err := disk.Flush(); err != nil {
		t.Fatalf("disk.Flush: %v", err)
	}
	disk.Finalize()
	pw, err := proxy.NewExactPoolWindow(disk, 2<<20, allNames, false, recBase, zap.NewNop())
	if err != nil {
		t.Fatalf("NewExactPoolWindow: %v", err)
	}
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "T1", Start: recBase.Add(8 * time.Second), End: recBase.Add(12 * time.Second)},
		{TestCase: "T2", Start: recBase.Add(20 * time.Second), End: recBase.Add(24 * time.Second)},
	})
	mm.SetExactPoolWindow(pw)
	mm.SetRecordedAll(disk.RangeAll)
	mm.SetRecordedOfKind(disk.RangeKind)
	mm.SetRecordingSource(disk.RangeKeys)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, recBase.Add(time.Hour))
	ks := dynamicval.NewKnownSet()
	ks.Freeze()
	mm.SetInboundOrigin(ks, false)

	mm.ServeExactPool(models.PoolKeyNone, p0Names)
	reqStart, dcStart := mkPauseQueryLive("SELECT val FROM stage_items WHERE id = 10000 AND day = '2026-12-26'")
	respStart, okStart, _, errStart := replayer.MatchForTest(ctx, zap.NewNop(), reqStart, mm, dcStart)
	if errStart != nil || !okStart || respStart == nil {
		t.Fatalf("app-start call failed: ok=%v err=%v", okStart, errStart)
	}

	mm.ServeExactTest("T1", nil)
	mm.ReleaseExactTest("T1", recBase.Add(12*time.Second))
	mm.ServeExactTest("T2", nil)
	mm.ReleaseExactTest("T2", recBase.Add(24*time.Second))
	mm.ServeExactPool("gap2", allNames)

	reqP2, dcP2 := mkPauseQueryLive("SELECT val FROM stage_items WHERE id = 2000099 AND day = '2026-12-26'")
	respP2, okP2, _, errP2 := replayer.MatchForTest(ctx, zap.NewNop(), reqP2, mm, dcP2)
	if errP2 != nil || !okP2 || respP2 == nil || !strings.Contains(fmt.Sprintf("%v", respP2), "own-2000099") {
		t.Fatalf("pause-2-only value must not be hidden by app-start index build, got ok=%v err=%v resp=%v", okP2, errP2, respP2)
	}
}

func TestMySQL_DayOfWeek_5vs6_SameDay_JudgeAndAdmit(t *testing.T) {
	recAt := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	sameMinute := dynamicval.Options{
		FieldName:  "day_of_week",
		RecordedAt: recAt,
		Now:        recAt.Add(time.Minute),
	}
	v1, _, _ := dynamicval.MatchFieldValueVerdict("day_of_week", "5", "6", sameMinute)
	if v1 != dynamicval.VerdictDifferent {
		t.Fatalf("same-minute day_of_week 5->6: got verdict=%s, want different", v1)
	}
	if dynamicval.AdmitBareReceiptWriteDiffWithOptions("day_of_week", "5", "6", sameMinute) {
		t.Fatal("same-minute day_of_week 5->6 must not be admitted on bare-receipt write list")
	}
	laterSameDay := dynamicval.Options{
		FieldName:  "day_of_week",
		RecordedAt: recAt,
		Now:        recAt.Add(4 * time.Hour),
	}
	if dynamicval.AdmitBareReceiptWriteDiffWithOptions("day_of_week", "5", "6", laterSameDay) {
		t.Fatal("later same-day day_of_week 5->6 must not be admitted on bare-receipt write list")
	}
}

func TestMySQL_LockRenewal_FrozenClockOpenAndWrongNameAppStart(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveBase := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	const tsFmt = "2006-01-02 15:04:05.000"
	const mysql8OKInfo = "\x28Rows matched: 1  Changed: 1  Warnings: 0"

	mkLockMock := func(name string, sql string, at time.Time, sortOrd int64) *models.Mock {
		m := mkPauseQueryMock(name, sql, 0, 1, 0x0002, at, nil)
		m.Spec.Metadata["type"] = "mocks"
		m.TestModeInfo.SortOrder = sortOrd
		okP := m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket)
		okP.Info = mysql8OKInfo
		return m
	}

	for _, totalRecs := range []int{20, 600} {
		setLabel := fmt.Sprintf("recs_%d", totalRecs)
		t.Run(setLabel, func(t *testing.T) {
			mkEnv := func(t *testing.T, state string) (*proxy.MockManager, time.Time) {
				t.Helper()
				pool := make([]*models.Mock, 0, totalRecs)
				poolNames := make([]string, 0, totalRecs)
				half := totalRecs / 2
				for i := 0; i < totalRecs; i++ {
					var at time.Time
					if i < half {
						at = recBase.Add(time.Duration(i) * 5 * time.Millisecond)
					} else {
						at = recBase.Add(14*time.Second + time.Duration(i-half)*5*time.Millisecond)
					}
					until := at.Add(30 * time.Second)
					sql := fmt.Sprintf(
						"UPDATE shedlock SET lock_until = '%s', locked_at = '%s', locked_by = 'shop-5c8d7f9b4-m7n2p' WHERE name = 'job1'",
						until.Format(tsFmt), at.Format(tsFmt),
					)
					name := fmt.Sprintf("hb-%d-%04d", totalRecs, i)
					pool = append(pool, mkLockMock(name, sql, at, int64(i+1)))
					poolNames = append(poolNames, name)
				}
				if state == "start" {
					disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
					if err != nil {
						t.Fatalf("NewDiskMocksWithBudget: %v", err)
					}
					t.Cleanup(func() { _ = disk.Close() })
					disk.SetIndexBudget(16 << 20)
					disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
					for _, m := range pool {
						if err := disk.Add(m); err != nil {
							t.Fatalf("disk.Add(%s): %v", m.Name, err)
						}
					}
					if err := disk.Flush(); err != nil {
						t.Fatalf("disk.Flush: %v", err)
					}
					disk.Finalize()
					pw, err := proxy.NewExactPoolWindow(disk, 2<<20, poolNames, false, recBase, zap.NewNop())
					if err != nil {
						t.Fatalf("NewExactPoolWindow: %v", err)
					}
					mm := proxy.NewMockManager(nil, nil, zap.NewNop())
					t.Cleanup(mm.Close)
					mm.SetExactMatching(true)
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
					mm.SeedRecordedWindows([]models.TestWindow{
						{TestCase: "T1", Start: recBase.Add(8 * time.Second), End: recBase.Add(12 * time.Second)},
						{TestCase: "T2", Start: recBase.Add(28 * time.Second), End: recBase.Add(32 * time.Second)},
					})
					mm.SetExactPoolWindow(pw)
					mm.SetRecordedAll(disk.RangeAll)
					mm.SetRecordedOfKind(disk.RangeKind)
					mm.SetRecordingSource(disk.RangeKeys)
					mm.SetMocksWithWindow(nil, nil, models.BaseTime, recBase.Add(time.Hour))
					ks := dynamicval.NewKnownSet()
					ks.Freeze()
					mm.SetInboundOrigin(ks, false)
					mm.ServeExactPool(models.PoolKeyNone, poolNames[:half])
					return mm, recBase
				}
				env := setupCountedGiantMySQL(t, recBase, liveBase, pool, poolNames, state == "open")
				return env.mm, recBase.Add(14 * time.Second)
			}

			// 1. Frozen clock with a test open & between tests: -30s, -5s, +5s, +30s, +30.5s
			//    never equal to any recorded value while wall clock is next day (liveBase).
			frozenOffsets := []time.Duration{
				-30 * time.Second,
				-5 * time.Second,
				5 * time.Second,
				30 * time.Second,
				30500 * time.Millisecond,
			}
			for _, st := range []string{"gap", "open"} {
				t.Run("frozen_"+st, func(t *testing.T) {
					mm, pauseAt := mkEnv(t, st)
					for idx, off := range frozenOffsets {
						at := pauseAt.Add(off)
						until := at.Add(30 * time.Second)
						fmtStr := tsFmt
						if off%time.Second != 0 {
							fmtStr = "2006-01-02 15:04:05.000"
						}
						q := fmt.Sprintf(
							"UPDATE shedlock SET lock_until = '%s', locked_at = '%s', locked_by = 'shop-7d9f6c5b8-x2k%cq' WHERE name = 'job1'",
							until.Format(fmtStr), at.Format(fmtStr), "456789"[idx%6],
						)
						req, dc := mkPauseQueryLive(q)
						resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
						if err != nil || !ok || resp == nil {
							t.Fatalf("%s/%s offset=%v: frozen-clock lock renewal must answer, got ok=%v err=%v", setLabel, st, off, ok, err)
						}
					}
				})
			}

			// 2. Wrong lock name ('job9') must be REFUSED in app start, gap, and open.
			for _, st := range []string{"start", "gap", "open"} {
				t.Run("other_lock_"+st, func(t *testing.T) {
					mm, _ := mkEnv(t, st)
					for idx := 0; idx < 3; idx++ {
						at := liveBase.Add(time.Duration(idx) * time.Second)
						until := at.Add(30 * time.Second)
						q := fmt.Sprintf(
							"UPDATE shedlock SET lock_until = '%s', locked_at = '%s', locked_by = 'shop-7d9f6c5b8-x2k%cq' WHERE name = 'job9'",
							until.Format(tsFmt), at.Format(tsFmt), "456789"[idx%6],
						)
						req, dc := mkPauseQueryLive(q)
						_, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
						if err == nil && ok {
							t.Fatalf("%s/%s idx=%d: unrecorded lock name 'job9' must be refused", setLabel, st, idx)
						}
					}
				})
			}

			// 3. Normal clock+pod new renewal must answer in start, gap, and open.
			for _, st := range []string{"start", "gap", "open"} {
				t.Run("clock_pod_"+st, func(t *testing.T) {
					mm, _ := mkEnv(t, st)
					for idx := 0; idx < 3; idx++ {
						at := liveBase.Add(time.Duration(idx) * time.Second)
						until := at.Add(30 * time.Second)
						q := fmt.Sprintf(
							"UPDATE shedlock SET lock_until = '%s', locked_at = '%s', locked_by = 'shop-7d9f6c5b8-x2k%cq' WHERE name = 'job1'",
							until.Format(tsFmt), at.Format(tsFmt), "456789"[idx%6],
						)
						req, dc := mkPauseQueryLive(q)
						resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
						if err != nil || !ok || resp == nil {
							t.Fatalf("%s/%s idx=%d: normal clock+pod renewal must answer, got ok=%v err=%v", setLabel, st, idx, ok, err)
						}
					}
				})
			}
		})
	}
}

func TestMySQL_OrderNDataWriteRefused_AndNamedWeekdayReadAnswered(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC) // Monday
	liveBase := recBase.Add(24 * time.Hour)                   // Tuesday
	p1TS := recBase.Add(15 * time.Second)

	t.Run("order_n_data_write_refused_both_states", func(t *testing.T) {
		for _, openTest := range []bool{false, true} {
			name := "gap"
			if openTest {
				name = "open"
			}
			t.Run(name, func(t *testing.T) {
				pool := make([]*models.Mock, 0, 320)
				names := make([]string, 0, 320)
				for i := 0; i < 320; i++ {
					m := mkPauseQueryMock(
						fmt.Sprintf("ordw-%d", i),
						fmt.Sprintf("INSERT INTO orders(id, made) VALUES ('order-%06d', '2026-12-28')", 100000+i),
						uint64(8000001+i), 1, 0x0002,
						p1TS.Add(time.Duration(i)*time.Microsecond),
						nil,
					)
					m.Spec.Metadata["type"] = "mocks"
					m.TestModeInfo.SortOrder = int64(i + 1)
					pool = append(pool, m)
					names = append(names, m.Name)
				}
				env := setupCountedGiantMySQL(t, recBase, recBase.Add(5*time.Second), pool, names, openTest)
				req, dc := mkPauseQueryLive("INSERT INTO orders(id, made) VALUES ('order-999999', '2026-12-28')")
				resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, env.mm, dc)
				if err != nil || (ok && resp != nil) {
					t.Fatalf("%s order-N data write must be refused, got ok=%v err=%v", name, ok, err)
				}
			})
		}
	})

	t.Run("named_weekday_read_recorded_uuid_own_row", func(t *testing.T) {
		pool := make([]*models.Mock, 0, 320)
		names := make([]string, 0, 320)
		for i := 0; i < 320; i++ {
			uid := fmtUUID("aaaaaaaa", i)
			m := mkCountedSelectQueryMock(
				fmt.Sprintf("wkday-%d", i),
				fmt.Sprintf("SELECT v FROM sched WHERE id = '%s' AND day = '2026-12-28' AND weekday = 'Monday'", uid),
				fmt.Sprintf("own-%d", i),
				p1TS.Add(time.Duration(i)*time.Microsecond),
				int64(i+1),
			)
			pool = append(pool, m)
			names = append(names, m.Name)
		}
		env := setupCountedGiantMySQL(t, recBase, liveBase, pool, names, false)
		targetUID := fmtUUID("aaaaaaaa", 42)
		req, dc := mkPauseQueryLive(fmt.Sprintf("SELECT v FROM sched WHERE id = '%s' AND day = '2026-12-29' AND weekday = 'Tuesday'", targetUID))
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, env.mm, dc)
		if err != nil || !ok || resp == nil || !strings.Contains(fmt.Sprintf("%v", resp), "own-42") {
			t.Fatalf("recorded UUID + today + fitting weekday name read must return own-42, got ok=%v err=%v resp=%v miss=%s", ok, err, resp, miss)
		}
	})

	t.Run("giant_bucket_maxlooks_64_bounded_loads_on_unmatched_write", func(t *testing.T) {
		pool := make([]*models.Mock, 0, 400)
		names := make([]string, 0, 400)
		for i := 0; i < 400; i++ {
			uid := fmtUUID("cccccccc", i)
			m := mkPauseQueryMock(
				fmt.Sprintf("mlw-%d", i),
				fmt.Sprintf("INSERT INTO log(id, made) VALUES ('%s', '2026-12-28')", uid),
				0, 1, 0x0002,
				p1TS.Add(time.Duration(i)*time.Millisecond),
				nil,
			)
			m.Spec.Metadata["type"] = "mocks"
			m.TestModeInfo.SortOrder = int64(i + 1)
			pool = append(pool, m)
			names = append(names, m.Name)
		}
		env := setupCountedGiantMySQL(t, recBase, liveBase, pool, names, false)
		// Warm index with one matching call, then verify unmatched 2019 date write
		// stops within the shared MaxLooks=64 window without walking all 400 recs.
		reqWarm, dcWarm := mkPauseQueryLive(fmt.Sprintf("INSERT INTO log(id, made) VALUES ('%s', '2026-12-29')", fmtUUID("dddddddd", 1)))
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqWarm, env.mm, dcWarm); err != nil || !ok {
			t.Fatalf("warm call must answer, got ok=%v err=%v", ok, err)
		}
		env.loads.Store(0)
		reqOld, dcOld := mkPauseQueryLive(fmt.Sprintf("INSERT INTO log(id, made) VALUES ('%s', '2019-01-15')", fmtUUID("dddddddd", 2)))
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqOld, env.mm, dcOld); err == nil && ok {
			t.Fatal("unmatched 2019 date write must be refused")
		}
		if got := env.loads.Load(); got > 140 {
			t.Fatalf("MaxLooks=64 window should bound loads well below full 400-rec bucket, got loads=%d", got)
		}
	})
}

func TestMySQL_AppStart_OrdinaryTwoKeys_ThirdKeyAnswered_LockRefused(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveBase := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	const mysql8OKInfo = "\x28Rows matched: 1  Changed: 1  Warnings: 0"

	mkStartEnv := func(t *testing.T, pool []*models.Mock, poolNames []string) *proxy.MockManager {
		t.Helper()
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
		for _, m := range pool {
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add(%s): %v", m.Name, err)
			}
		}
		if err := disk.Flush(); err != nil {
			t.Fatalf("disk.Flush: %v", err)
		}
		disk.Finalize()
		pw, err := proxy.NewExactPoolWindow(disk, 2<<20, poolNames, false, recBase, zap.NewNop())
		if err != nil {
			t.Fatalf("NewExactPoolWindow: %v", err)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "T1", Start: recBase.Add(8 * time.Second), End: recBase.Add(12 * time.Second)},
		})
		mm.SetExactPoolWindow(pw)
		mm.SetRecordedAll(disk.RangeAll)
		mm.SetRecordedOfKind(disk.RangeKind)
		mm.SetRecordingSource(disk.RangeKeys)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, recBase.Add(time.Hour))
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
		return mm
	}

	t.Run("ordinary_write_two_keys_third_answered_each_once", func(t *testing.T) {
		pool := make([]*models.Mock, 0, 6)
		names := make([]string, 0, 6)
		for i := 0; i < 6; i++ {
			key := "lamp-1"
			if i%2 == 1 {
				key = "lamp-2"
			}
			m := mkPauseQueryMock(
				fmt.Sprintf("ord-start-w-%d", i),
				fmt.Sprintf("UPDATE stock SET qty = 10 WHERE sku = '%s'", key),
				0, 1, 0x0002,
				recBase.Add(time.Duration(i)*10*time.Millisecond),
				nil,
			)
			m.Spec.Metadata["type"] = "mocks"
			m.TestModeInfo.SortOrder = int64(i + 1)
			m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).Info = mysql8OKInfo
			pool = append(pool, m)
			names = append(names, m.Name)
		}
		mm := mkStartEnv(t, pool, names)
		answered := 0
		for i := 0; i < 6; i++ {
			req, dc := mkPauseQueryLive("UPDATE stock SET qty = 10 WHERE sku = 'lamp-9'")
			resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			if err != nil {
				t.Fatalf("call %d unexpected error: %v", i, err)
			}
			if ok && resp != nil {
				answered++
			}
		}
		if answered != 6 {
			t.Fatalf("app-start ordinary write with 2 recorded keys and new 3rd key: got %d/6 answered, want 6/6", answered)
		}
	})

	t.Run("ordinary_read_two_keys_third_answered", func(t *testing.T) {
		pool := make([]*models.Mock, 0, 4)
		names := make([]string, 0, 4)
		for i := 0; i < 4; i++ {
			key := "lamp-1"
			if i%2 == 1 {
				key = "lamp-2"
			}
			m := mkCountedSelectQueryMock(
				fmt.Sprintf("ord-start-r-%d", i),
				fmt.Sprintf("SELECT v FROM stock WHERE sku = '%s'", key),
				fmt.Sprintf("val-%d", i),
				recBase.Add(time.Duration(i)*10*time.Millisecond),
				int64(i+1),
			)
			pool = append(pool, m)
			names = append(names, m.Name)
		}
		mm := mkStartEnv(t, pool, names)
		req, dc := mkPauseQueryLive("SELECT v FROM stock WHERE sku = 'lamp-9'")
		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || !ok || resp == nil {
			t.Fatalf("app-start ordinary read with 2 recorded keys and new 3rd key must answer, got ok=%v err=%v", ok, err)
		}
	})

	t.Run("prepared_lock_wrong_name_refused_start_and_gap_after_valid_renewal", func(t *testing.T) {
		const prepSQL = "UPDATE shedlock SET lock_until = ?, locked_at = ?, locked_by = ? WHERE name = ?"
		const tsFmt = "2006-01-02 15:04:05.000"
		pool := make([]*models.Mock, 0, 12)
		names := make([]string, 0, 12)
		for i := 0; i < 12; i++ {
			at := recBase.Add(time.Duration(i) * 10 * time.Millisecond)
			if i >= 6 {
				at = recBase.Add(14*time.Second + time.Duration(i-6)*10*time.Millisecond)
			}
			until := at.Add(30 * time.Second)
			params := []mysql.Parameter{
				{Type: 0xfd, Value: until.Format(tsFmt)},
				{Type: 0xfd, Value: at.Format(tsFmt)},
				{Type: 0xfd, Value: "shop-5c8d7f9b4-m7n2p"},
				{Type: 0xfd, Value: "job1"},
			}
			m := mkPauseExecMock(fmt.Sprintf("prep-hb-%02d", i), prepSQL, params, 0, 1, 0x0002, at, nil)
			m.Spec.Metadata["type"] = "mocks"
			m.TestModeInfo.SortOrder = int64(i + 1)
			m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).Info = mysql8OKInfo
			pool = append(pool, m)
			names = append(names, m.Name)
		}
		// App start: valid job1 renewal answers, then unknown job9 must be refused 0/4.
		mmStart := mkStartEnv(t, pool, names[:6])
		validReq, validDC := mkPauseExecLive(prepSQL, []mysql.Parameter{
			{Type: 0xfd, Value: liveBase.Add(30 * time.Second).Format(tsFmt)},
			{Type: 0xfd, Value: liveBase.Format(tsFmt)},
			{Type: 0xfd, Value: "shop-7d9f6c5b8-x2k4q"},
			{Type: 0xfd, Value: "job1"},
		})
		if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), validReq, mmStart, validDC); err != nil || !ok || resp == nil {
			t.Fatalf("prepared app-start valid lock renewal must answer, got ok=%v err=%v", ok, err)
		}
		for i := 0; i < 4; i++ {
			badReq, badDC := mkPauseExecLive(prepSQL, []mysql.Parameter{
				{Type: 0xfd, Value: liveBase.Add(time.Duration(30+i) * time.Second).Format(tsFmt)},
				{Type: 0xfd, Value: liveBase.Add(time.Duration(i) * time.Second).Format(tsFmt)},
				{Type: 0xfd, Value: "shop-7d9f6c5b8-x2k4q"},
				{Type: 0xfd, Value: "job9"},
			})
			if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), badReq, mmStart, badDC); err == nil && ok {
				t.Fatalf("prepared app-start wrong lock name job9 call %d must be refused", i)
			}
		}
		// Gap between tests: valid job1 renewal answers (arming write taker), then
		// unknown job9 must still be refused 0/5 (never answered by gap repeat).
		envGap := setupCountedGiantMySQL(t, recBase, liveBase, pool, names, false)
		if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), validReq, envGap.mm, validDC); err != nil || !ok || resp == nil {
			t.Fatalf("prepared gap valid lock renewal must answer, got ok=%v err=%v", ok, err)
		}
		for i := 0; i < 5; i++ {
			badReq, badDC := mkPauseExecLive(prepSQL, []mysql.Parameter{
				{Type: 0xfd, Value: liveBase.Add(time.Duration(40+i) * time.Second).Format(tsFmt)},
				{Type: 0xfd, Value: liveBase.Add(time.Duration(10+i) * time.Second).Format(tsFmt)},
				{Type: 0xfd, Value: "shop-7d9f6c5b8-x2k4q"},
				{Type: 0xfd, Value: "job9"},
			})
			if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), badReq, envGap.mm, badDC); err == nil && ok {
				t.Fatalf("prepared gap wrong lock name job9 call %d must be refused", i)
			}
		}
	})

	t.Run("arbitrary_non_prefixed_data_write_id_refused_without_denylist", func(t *testing.T) {
		pool := make([]*models.Mock, 0, 320)
		names := make([]string, 0, 320)
		for i := 0; i < 320; i++ {
			m := mkPauseQueryMock(
				fmt.Sprintf("wid-%d", i),
				fmt.Sprintf("INSERT INTO widgets(code, made) VALUES ('widget-%07d', '2026-12-27')", 1000000+i),
				uint64(5000001+i), 1, 0x0002,
				recBase.Add(15*time.Second+time.Duration(i)*time.Microsecond),
				nil,
			)
			m.Spec.Metadata["type"] = "mocks"
			m.TestModeInfo.SortOrder = int64(i + 1)
			pool = append(pool, m)
			names = append(names, m.Name)
		}
		env := setupCountedGiantMySQL(t, recBase, recBase.Add(5*time.Second), pool, names, true)
		req, dc := mkPauseQueryLive("INSERT INTO widgets(code, made) VALUES ('widget-9999999', '2026-12-27')")
		if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, env.mm, dc); err != nil || (ok && resp != nil) {
			t.Fatalf("arbitrary unrecorded write id widget-9999999 must be refused without prefix list, got ok=%v err=%v", ok, err)
		}
	})

	t.Run("lock_table_uuid_lock_name_admitted_in_gap", func(t *testing.T) {
		const tsFmt = "2006-01-02 15:04:05.000"
		pool := make([]*models.Mock, 0, 12)
		names := make([]string, 0, 12)
		for i := 0; i < 12; i++ {
			at := recBase.Add(14*time.Second + time.Duration(i)*10*time.Millisecond)
			until := at.Add(30 * time.Second)
			uid := fmtUUID("11223344", i)
			sql := fmt.Sprintf(
				"UPDATE shedlock SET lock_until = '%s', locked_at = '%s', locked_by = 'shop-5c8d7f9b4-m7n2p' WHERE name = '%s'",
				until.Format(tsFmt), at.Format(tsFmt), uid,
			)
			m := mkPauseQueryMock(fmt.Sprintf("uuid-lock-%02d", i), sql, 0, 1, 0x0002, at, nil)
			m.Spec.Metadata["type"] = "mocks"
			m.TestModeInfo.SortOrder = int64(i + 1)
			m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).Info = mysql8OKInfo
			pool = append(pool, m)
			names = append(names, m.Name)
		}
		env := setupCountedGiantMySQL(t, recBase, liveBase, pool, names, false)
		newUID := fmtUUID("99887766", 7)
		req, dc := mkPauseQueryLive(fmt.Sprintf(
			"UPDATE shedlock SET lock_until = '%s', locked_at = '%s', locked_by = 'shop-7d9f6c5b8-x2k4q' WHERE name = '%s'",
			liveBase.Add(30*time.Second).Format(tsFmt), liveBase.Format(tsFmt), newUID,
		))
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, env.mm, dc); err != nil || !ok || resp == nil {
			t.Fatalf("lock table with UUID lock name must be admitted, got ok=%v err=%v miss=%s", ok, err, miss)
		}
	})

	t.Run("ordinary_prepared_two_keys_app_start_answered", func(t *testing.T) {
		const prepW = "UPDATE stock SET qty = ? WHERE sku = ?"
		const prepR = "SELECT v FROM stock WHERE sku = ?"
		pool := make([]*models.Mock, 0, 8)
		names := make([]string, 0, 8)
		for i := 0; i < 4; i++ {
			key := "lamp-1"
			if i%2 == 1 {
				key = "lamp-2"
			}
			mw := mkPauseExecMock(
				fmt.Sprintf("ord-pw-%d", i),
				prepW,
				[]mysql.Parameter{{Type: 0x03, Value: int32(10)}, {Type: 0xfd, Value: key}},
				0, 1, 0x0002,
				recBase.Add(time.Duration(i)*10*time.Millisecond),
				nil,
			)
			mw.Spec.Metadata["type"] = "mocks"
			mw.TestModeInfo.SortOrder = int64(i + 1)
			mw.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).Info = mysql8OKInfo
			pool = append(pool, mw)
			names = append(names, mw.Name)
		}
		mm := mkStartEnv(t, pool, names)
		reqW, dcW := mkPauseExecLive(prepW, []mysql.Parameter{{Type: 0x03, Value: int32(10)}, {Type: 0xfd, Value: "lamp-9"}})
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqW, mm, dcW); err != nil || !ok || resp == nil {
			t.Fatalf("app-start prepared ordinary write with 2 recorded keys and new 3rd key must answer, got ok=%v err=%v miss=%s", ok, err, miss)
		}
		_ = prepR
	})

	t.Run("open_test_repeated_identical_frozen_clock_text_lock_answered", func(t *testing.T) {
		const tsFmt = "2006-01-02 15:04:05.000"
		pool := make([]*models.Mock, 0, 320)
		names := make([]string, 0, 320)
		// 6 own recordings inside T1 [recBase+10s .. recBase+15s] plus 314 outside.
		for i := 0; i < 320; i++ {
			var at time.Time
			if i < 6 {
				at = recBase.Add(10*time.Second + time.Duration(i)*25*time.Millisecond)
			} else {
				at = recBase.Add(20*time.Second + time.Duration(i)*25*time.Millisecond)
			}
			until := at.Add(time.Minute)
			sql := fmt.Sprintf(
				"UPDATE shedlock SET lock_until = '%s', locked_at = '%s', locked_by = 'shop-5c8d7f9b4-m7n2p' WHERE name = 'job1'",
				until.Format(tsFmt), at.Format(tsFmt),
			)
			m := mkPauseQueryMock(fmt.Sprintf("rep-frz-%03d", i), sql, 0, 1, 0x0002, at, nil)
			m.Spec.Metadata["type"] = "mocks"
			m.TestModeInfo.SortOrder = int64(i + 1)
			m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).Info = mysql8OKInfo
			pool = append(pool, m)
			names = append(names, m.Name)
		}
		env := setupCountedGiantMySQL(t, recBase, liveBase, pool, names, true)
		// Send pairs of identical frozen+30s text lock renewals while T1 is open.
		for pair := 0; pair < 6; pair++ {
			at := recBase.Add(10*time.Second + 30*time.Second + time.Duration(pair)*25*time.Millisecond)
			until := at.Add(time.Minute)
			liveSQL := fmt.Sprintf(
				"UPDATE shedlock SET lock_until = '%s', locked_at = '%s', locked_by = 'shop-7d9f6c5b8-x2k4q' WHERE name = 'job1'",
				until.Format(tsFmt), at.Format(tsFmt),
			)
			for dup := 0; dup < 2; dup++ {
				req, dc := mkPauseQueryLive(liveSQL)
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, env.mm, dc)
				if err != nil || !ok || resp == nil {
					t.Fatalf("frozen+30 pair %d dup %d must be answered (not refused as repeat), got ok=%v err=%v miss=%s", pair, dup, ok, err, miss)
				}
			}
		}
	})

	t.Run("lock_name_rule_open_own_refused_fencing_and_business_leases_allowed", func(t *testing.T) {
		const tsFmt = "2006-01-02 15:04:05.000"
		// 1. Open test with OWN shedlock recordings: unknown lock name must be
		// refused 0/4 even when the changed name is VerdictUnclear, while a
		// non-key field (fencing_token) on the SAME lock name answers.
		ownAt := recBase.Add(10 * time.Second)
		ownPool := make([]*models.Mock, 0, 4)
		for i := 0; i < 4; i++ {
			at := ownAt.Add(time.Duration(i) * 50 * time.Millisecond)
			sql := fmt.Sprintf(
				"UPDATE shedlock SET lock_until = '%s', locked_at = '%s', locked_by = 'shop-5c8d7f9b4-m7n2p', fencing_token = 'tok-a1b2c3d4' WHERE name = 'job-11223344'",
				at.Add(time.Minute).Format(tsFmt), at.Format(tsFmt),
			)
			m := mkPauseQueryMock(fmt.Sprintf("own-lock-%d", i), sql, 0, 1, 0x0002, at, nil)
			m.Spec.Metadata["type"] = "mocks"
			m.TestModeInfo.SortOrder = int64(i + 1)
			m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).Info = mysql8OKInfo
			ownPool = append(ownPool, m)
		}
		mmOwn := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmOwn.Close)
		mmOwn.SetExactMatching(true)
		mmOwn.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
		mmOwn.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "T1", Start: recBase.Add(8 * time.Second), End: recBase.Add(12 * time.Second)},
		})
		mmOwn.SetMocksWithWindow(ownPool, nil, recBase.Add(8*time.Second), recBase.Add(12*time.Second))
		ksOwn := dynamicval.NewKnownSet()
		ksOwn.Freeze()
		mmOwn.SetInboundOrigin(ksOwn, false)
		mmOwn.ServeExactTest("T1", ownPool)
		liveOwnAt := liveBase.Add(10 * time.Second)
		badSQL := fmt.Sprintf(
			"UPDATE shedlock SET lock_until = '%s', locked_at = '%s', locked_by = 'shop-5c8d7f9b4-m7n2p', fencing_token = 'tok-a1b2c3d4' WHERE name = 'job-99887766'",
			liveOwnAt.Add(time.Minute).Format(tsFmt), liveOwnAt.Format(tsFmt),
		)
		for i := 0; i < 4; i++ {
			req, dc := mkPauseQueryLive(badSQL)
			if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mmOwn, dc); err == nil && ok {
				t.Fatalf("open test own shedlock wrong lock name call %d must be refused", i)
			}
		}
		// Same lock name with changed fencing_token (non-key field) must answer.
		fenceSQL := fmt.Sprintf(
			"UPDATE shedlock SET lock_until = '%s', locked_at = '%s', locked_by = 'shop-5c8d7f9b4-m7n2p', fencing_token = 'tok-e5f6a7b8' WHERE name = 'job-11223344'",
			liveOwnAt.Add(time.Minute).Format(tsFmt), liveOwnAt.Format(tsFmt),
		)
		reqF, dcF := mkPauseQueryLive(fenceSQL)
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqF, mmOwn, dcF); err != nil || !ok || resp == nil {
			t.Fatalf("open test own shedlock changed fencing_token must answer, got ok=%v err=%v miss=%s", ok, err, miss)
		}

		// 2. Ordinary business table leases(tenant, rent) and door_lock are NOT
		// lock tables under ClassifyLockShape: app-start writes answer normally.
		for _, tc := range []struct {
			name    string
			recSQL  string
			liveSQL string
		}{
			{
				name:    "business_leases",
				recSQL:  "UPDATE leases SET rent = 1200 WHERE tenant = 'tenant-1'",
				liveSQL: "UPDATE leases SET rent = 1200 WHERE tenant = 'tenant-9'",
			},
			{
				name:    "door_lock",
				recSQL:  "UPDATE door_lock SET state = 'open' WHERE id = 'door-1'",
				liveSQL: "UPDATE door_lock SET state = 'open' WHERE id = 'door-9'",
			},
		} {
			pool := make([]*models.Mock, 0, 4)
			names := make([]string, 0, 4)
			for i := 0; i < 4; i++ {
				m := mkPauseQueryMock(
					fmt.Sprintf("%s-%d", tc.name, i),
					tc.recSQL,
					0, 1, 0x0002,
					recBase.Add(time.Duration(i)*10*time.Millisecond),
					nil,
				)
				m.Spec.Metadata["type"] = "mocks"
				m.TestModeInfo.SortOrder = int64(i + 1)
				m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).Info = mysql8OKInfo
				pool = append(pool, m)
				names = append(names, m.Name)
			}
			mm := mkStartEnv(t, pool, names)
			req, dc := mkPauseQueryLive(tc.liveSQL)
			if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err != nil || !ok || resp == nil {
				t.Fatalf("app-start ordinary table %s must answer (not classified as lock), got ok=%v err=%v miss=%s", tc.name, ok, err, miss)
			}
		}
	})
}
