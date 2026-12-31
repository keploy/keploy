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
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

type countingMySQLOffHeapDB struct {
	*proxy.MockManager
	streamCalls atomic.Int64
	streamMocks atomic.Int64
}

func (c *countingMySQLOffHeapDB) StreamWindowOffHeapCohort(kind models.Kind, keys []string, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	c.streamCalls.Add(1)
	return c.MockManager.StreamWindowOffHeapCohort(kind, keys, chunkSize, func(chunk []*models.Mock) bool {
		c.streamMocks.Add(int64(len(chunk)))
		return visit(chunk)
	})
}

func (c *countingMySQLOffHeapDB) StreamWindowOffHeapCohortPartitioned(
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

type mysqlNoiseOrderVariant struct {
	name      string
	noiseKey  string
	mkMock    func(name, id, day, rowVal string, ts time.Time, sortOrd int64) *models.Mock
	mkLiveReq func(id, day string) (mysql.Request, *wire.DecodeContext)
}

func mysqlNoiseOrderVariants() []mysqlNoiseOrderVariant {
	const jsonExecSQL = "SELECT value FROM own WHERE JSON_CONTAINS(tag, ?) AND made < ?"
	const inExecSQL = "SELECT value FROM own WHERE id IN (?, ?, ?) AND made < ?"
	return []mysqlNoiseOrderVariant{
		{
			name:     "json_param_exec",
			noiseKey: "body.parameters.0.value",
			mkMock: func(name, id, day, rowVal string, ts time.Time, sortOrd int64) *models.Mock {
				params := []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf(`{"ids":["%s"]}`, id)},
					{Type: uint16(mysql.FieldTypeString), Value: day},
				}
				m := mkCountedSelectExecMock(name, jsonExecSQL, params, rowVal, ts, sortOrd)
				m.Spec.Metadata["database"] = "shop"
				m.Spec.Metadata["connID"] = "c1"
				m.TestModeInfo.Lifetime = models.LifetimeSession
				return m
			},
			mkLiveReq: func(id, day string) (mysql.Request, *wire.DecodeContext) {
				params := []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf(`{"ids":["%s"]}`, id)},
					{Type: uint16(mysql.FieldTypeString), Value: day},
				}
				req, dc := mkPauseExecLive(jsonExecSQL, params)
				dc.Database = "shop"
				return req, dc
			},
		},
		{
			name:     "json_literal_query",
			noiseKey: "body.query.literals.0",
			mkMock: func(name, id, day, rowVal string, ts time.Time, sortOrd int64) *models.Mock {
				q := fmt.Sprintf(`SELECT value FROM own WHERE JSON_CONTAINS(tag, '{"ids":["%s"]}') AND made < '%s'`, id, day)
				m := mkCountedSelectQueryMock(name, q, rowVal, ts, sortOrd)
				m.Spec.Metadata["connID"] = "c1"
				m.TestModeInfo.Lifetime = models.LifetimeSession
				return m
			},
			mkLiveReq: func(id, day string) (mysql.Request, *wire.DecodeContext) {
				q := fmt.Sprintf(`SELECT value FROM own WHERE JSON_CONTAINS(tag, '{"ids":["%s"]}') AND made < '%s'`, id, day)
				return mkPauseQueryLive(q)
			},
		},
		{
			name:     "in_list_exec",
			noiseKey: "body.parameters.0.value",
			mkMock: func(name, id, day, rowVal string, ts time.Time, sortOrd int64) *models.Mock {
				params := []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: id},
					{Type: uint16(mysql.FieldTypeString), Value: "fixed-a"},
					{Type: uint16(mysql.FieldTypeString), Value: "fixed-b"},
					{Type: uint16(mysql.FieldTypeString), Value: day},
				}
				m := mkCountedSelectExecMock(name, inExecSQL, params, rowVal, ts, sortOrd)
				m.Spec.Metadata["database"] = "shop"
				m.Spec.Metadata["connID"] = "c1"
				m.TestModeInfo.Lifetime = models.LifetimeSession
				return m
			},
			mkLiveReq: func(id, day string) (mysql.Request, *wire.DecodeContext) {
				params := []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: id},
					{Type: uint16(mysql.FieldTypeString), Value: "fixed-a"},
					{Type: uint16(mysql.FieldTypeString), Value: "fixed-b"},
					{Type: uint16(mysql.FieldTypeString), Value: day},
				}
				req, dc := mkPauseExecLive(inExecSQL, params)
				dc.Database = "shop"
				return req, dc
			},
		},
		{
			name:     "in_list_query",
			noiseKey: "body.query.literals.0",
			mkMock: func(name, id, day, rowVal string, ts time.Time, sortOrd int64) *models.Mock {
				q := fmt.Sprintf(`SELECT value FROM own WHERE id IN ('%s', 'fixed-a', 'fixed-b') AND made < '%s'`, id, day)
				m := mkCountedSelectQueryMock(name, q, rowVal, ts, sortOrd)
				m.Spec.Metadata["connID"] = "c1"
				m.TestModeInfo.Lifetime = models.LifetimeSession
				return m
			},
			mkLiveReq: func(id, day string) (mysql.Request, *wire.DecodeContext) {
				q := fmt.Sprintf(`SELECT value FROM own WHERE id IN ('%s', 'fixed-a', 'fixed-b') AND made < '%s'`, id, day)
				return mkPauseQueryLive(q)
			},
		},
	}
}

type mysqlFiveWindowEnv struct {
	db    *countingMySQLOffHeapDB
	loads *atomic.Int64
}

func setupMySQLFiveWindowEnv(
	t *testing.T,
	recBase, liveNow time.Time,
	bg []*models.Mock,
	t2Own []*models.Mock,
	extraTestMocks []*models.Mock,
	openT2 bool,
) *mysqlFiveWindowEnv {
	t.Helper()
	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	t.Cleanup(func() { _ = disk.Close() })
	disk.SetIndexBudget(16 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	bgNames := make([]string, 0, len(bg))
	for i, m := range bg {
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add bg %d: %v", i, err)
		}
		bgNames = append(bgNames, m.Name)
	}
	for i, m := range t2Own {
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add t2Own %d: %v", i, err)
		}
	}
	for i, m := range extraTestMocks {
		if err := disk.Add(m); err != nil {
			t.Fatalf("disk.Add extraTest %d: %v", i, err)
		}
	}
	if err := disk.Flush(); err != nil {
		t.Fatalf("disk.Flush: %v", err)
	}
	disk.Finalize()

	var loads atomic.Int64
	disk.SetOnLoad(func(*models.Mock) {
		loads.Add(1)
	})

	// 1-byte RAM cap keeps the big cohort genuinely off-heap.
	pw, err := proxy.NewExactPoolWindow(disk, 1, bgNames, false, time.Time{}, zap.NewNop())
	if err != nil {
		t.Fatalf("NewExactPoolWindow: %v", err)
	}
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SeedStartupCutoff(recBase.Add(10 * time.Second))
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "T1", Start: recBase.Add(10 * time.Second), End: recBase.Add(15 * time.Second)},
		{TestCase: "T2", Start: recBase.Add(45 * time.Second), End: recBase.Add(50 * time.Second)},
		{TestCase: "T3", Start: recBase.Add(80 * time.Second), End: recBase.Add(85 * time.Second)},
		{TestCase: "T4", Start: recBase.Add(115 * time.Second), End: recBase.Add(120 * time.Second)},
		{TestCase: "T5", Start: recBase.Add(150 * time.Second), End: recBase.Add(155 * time.Second)},
	})
	mm.SetExactPoolWindow(pw)
	mm.SetRecordedDiskStores([]*proxy.DiskMocks{disk}, nil)
	mm.SetRecordedAll(disk.RangeAll)
	mm.SetRecordedAllRequestsOnly(disk.RangeAllRequestsOnly)
	mm.SetRecordedOfKind(disk.RangeKind)
	mm.SetRecordingSource(disk.RangeKeys)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, recBase.Add(time.Hour))
	ks := dynamicval.NewKnownSet()
	ks.Freeze()
	mm.SetInboundOrigin(ks, false)

	mm.ServeExactWorker(bgNames)
	mm.ServeExactTest("T1", nil)
	mm.ReleaseExactTest("T1", recBase.Add(15*time.Second))
	mm.ServeExactPool("gap1", bgNames)
	if openT2 {
		mm.ServeExactTest("T2", t2Own)
	}
	if !mm.WindowKindActive(models.MySQL) {
		t.Fatal("precondition: expected ExactPoolWindow active for MySQL")
	}
	loads.Store(0)
	return &mysqlFiveWindowEnv{
		db:    &countingMySQLOffHeapDB{MockManager: mm},
		loads: &loads,
	}
}

// TestMySQL_MarkedRecordingNeverAnswersOtherPauseRecordedID verifies that when
// a big off-heap MySQL set (>256) contains a recording with a whole-field noise
// mark on the identity slot (empty pattern slice in ReqBodyNoise), between
// tests with 200 concurrent callers (100 new UUIDs + 100 UUIDs recorded once in
// another pause) plus 1 caller:
//   - the marked recording NEVER answers a call whose UUID is recorded in
//     another pause,
//   - never-recorded UUIDs never receive an unmarked recording's row,
//   - 200 concurrent callers do NOT trigger per-caller off-heap giant walks
//     and complete promptly.
//
// Covered on both JSON parameters and SQL IN lists (prepared and text queries).
func TestMySQL_MarkedRecordingNeverAnswersOtherPauseRecordedID(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	const (
		p1Count = 1000
		p2Count = 200
		totalBG = 1 + p1Count + p2Count
	)

	for _, v := range mysqlNoiseOrderVariants() {
		t.Run(v.name, func(t *testing.T) {
			bg := make([]*models.Mock, 0, totalBG)
			// Startup recording (before T1) carrying a whole-field noise mark
			// on the identity slot (empty pattern slice).
			markedStartup := v.mkMock(
				"startup-marked",
				r11UUID(4099999),
				"2026-12-27",
				"marked-startup-row",
				recBase.Add(5*time.Second),
				1,
			)
			markedStartup.Spec.ReqBodyNoise = map[string][]string{
				v.noiseKey: {},
			}
			bg = append(bg, markedStartup)

			// Pause 1 [recBase+16s .. recBase+40s]: 1,000 unmarked recordings.
			for i := 0; i < p1Count; i++ {
				ts := recBase.Add(16*time.Second + time.Duration(i)*20*time.Millisecond)
				m := v.mkMock(
					fmt.Sprintf("p1-%04d", i),
					r11UUID(4100000+i),
					"2026-12-27",
					fmt.Sprintf("p1-unmarked-%04d", i),
					ts,
					int64(i+2),
				)
				bg = append(bg, m)
			}
			// Pause 2 [recBase+52s .. recBase+76s]: 200 distinct recorded UUIDs.
			for i := 0; i < p2Count; i++ {
				ts := recBase.Add(52*time.Second + time.Duration(i)*100*time.Millisecond)
				m := v.mkMock(
					fmt.Sprintf("p2-%04d", i),
					r11UUID(4200000+i),
					"2026-12-27",
					fmt.Sprintf("p2-own-%04d", i),
					ts,
					int64(p1Count+i+2),
				)
				bg = append(bg, m)
			}

			env := setupMySQLFiveWindowEnv(t, recBase, liveNow, bg, nil, nil, false)

			// 1. Single caller carrying an ID recorded in pause 2 must NEVER
			// receive the marked recording or any unmarked pause-1 row.
			singleReq, singleDC := v.mkLiveReq(r11UUID(4200150), "2026-12-28")
			if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), singleReq, env.db, singleDC); err == nil && ok && resp != nil {
				got := firstRowString(resp)
				if got == "marked-startup-row" || strings.HasPrefix(got, "p1-unmarked-") {
					t.Fatalf("single caller with other-pause recorded UUID received %q (marked recording must never answer a recorded ID)", got)
				}
				if got != "p2-own-0150" {
					t.Fatalf("single caller with other-pause recorded UUID received unexpected row %q (want refused or p2-own-0150)", got)
				}
			}

			// 2. 200 concurrent callers: 100 recorded in pause 2 + 100 brand-new.
			var (
				wg               sync.WaitGroup
				otherPauseStolen atomic.Int64
				otherPauseWrong  atomic.Int64
				otherPauseRef    atomic.Int64
				otherPauseOwn    atomic.Int64
				newRef           atomic.Int64
				newMarked        atomic.Int64
				newGotUnmarked   atomic.Int64
				firstStolenRow   atomic.Value
				firstNewWrongRow atomic.Value
			)
			start := make(chan struct{})
			t0 := time.Now()
			for c := 0; c < 200; c++ {
				wg.Add(1)
				go func(ci int) {
					defer wg.Done()
					<-start
					if ci < 100 {
						req, dc := v.mkLiveReq(r11UUID(4200000+ci), "2026-12-28")
						resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, env.db, dc)
						if err != nil || !ok || resp == nil {
							otherPauseRef.Add(1)
							return
						}
						got := firstRowString(resp)
						switch {
						case got == "marked-startup-row":
							otherPauseStolen.Add(1)
							firstStolenRow.CompareAndSwap(nil, fmt.Sprintf("caller=%d got=%q", ci, got))
						case got == fmt.Sprintf("p2-own-%04d", ci):
							otherPauseOwn.Add(1)
						default:
							otherPauseWrong.Add(1)
							firstStolenRow.CompareAndSwap(nil, fmt.Sprintf("caller=%d got=%q want=p2-own-%04d or refused", ci, got, ci))
						}
						return
					}
					req, dc := v.mkLiveReq(r11UUID(9500000+ci), "2026-12-28")
					resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, env.db, dc)
					if err != nil || !ok || resp == nil {
						newRef.Add(1)
						return
					}
					got := firstRowString(resp)
					if got == "marked-startup-row" {
						newMarked.Add(1)
					} else {
						newGotUnmarked.Add(1)
						firstNewWrongRow.CompareAndSwap(nil, fmt.Sprintf("caller=%d got=%q", ci, got))
					}
				}(c)
			}
			close(start)
			wg.Wait()
			elapsed := time.Since(t0)

			t.Logf("[%s 1-marked mix 200c] wall=%v streamCalls=%d streamMocks=%d loads=%d | new(ref=%d marked=%d unmarked=%d) otherPause(ref=%d own=%d stolen=%d wrong=%d)",
				v.name, elapsed, env.db.streamCalls.Load(), env.db.streamMocks.Load(), env.loads.Load(),
				newRef.Load(), newMarked.Load(), newGotUnmarked.Load(),
				otherPauseRef.Load(), otherPauseOwn.Load(), otherPauseStolen.Load(), otherPauseWrong.Load())

			if otherPauseStolen.Load() != 0 {
				t.Fatalf("marked recording answered %d/100 calls whose UUID is recorded in pause 2 (%v)", otherPauseStolen.Load(), firstStolenRow.Load())
			}
			if otherPauseWrong.Load() != 0 {
				t.Fatalf("%d/100 other-pause recorded UUID calls got wrong row (%v)", otherPauseWrong.Load(), firstStolenRow.Load())
			}
			if newGotUnmarked.Load() != 0 {
				t.Fatalf("%d/100 never-recorded UUID calls got an unmarked recording (%v)", newGotUnmarked.Load(), firstNewWrongRow.Load())
			}
			if sc := env.db.streamCalls.Load(); sc > 2 {
				t.Fatalf("1 marked recording among %d forced %d off-heap giant walks (%d mocks, wall=%v; want <= 2)", totalBG, sc, env.db.streamMocks.Load(), elapsed)
			}
			if elapsed > 2*time.Second {
				t.Fatalf("200 concurrent callers with 1 marked recording among %d exceeded 2s: wall=%v", totalBG, elapsed)
			}
		})
	}
}

// TestMySQL_OtherTestMarkedRecordingsNeverLeakIntoOpenTest verifies that when
// six marked recordings belong to another test (T5, IsFiltered=true,
// LifetimePerTest, empty-pattern ReqBodyNoise on the identity slot) alongside a
// big outside set, opening test T2 and running 200 concurrent callers (recorded
// UUID + today, brand-new UUID + today, and 100/100 mix):
//   - ZERO callers receive any row of T5,
//   - all callers carrying a recorded outside UUID receive their own recorded
//     row (200/200 in today, 100/100 in mix),
//   - brand-new UUID callers receive only T2's 5 own rows and 195 refusals
//     (never T5's marked rows or unmarked outside rows),
//   - T5's marks never force per-caller off-heap giant walks in T2.
//
// Covered on both JSON parameters and SQL IN lists (prepared and text queries).
func TestMySQL_OtherTestMarkedRecordingsNeverLeakIntoOpenTest(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	const (
		bgCount     = 1000
		t2OwnCount  = 5
		t5MarkCount = 6
	)

	buildEnv := func(t *testing.T, v mysqlNoiseOrderVariant) *mysqlFiveWindowEnv {
		t.Helper()
		bg := make([]*models.Mock, 0, bgCount)
		for i := 0; i < bgCount; i++ {
			ts := recBase.Add(16*time.Second + time.Duration(i)*25*time.Millisecond)
			m := v.mkMock(
				fmt.Sprintf("bg-p1-%04d", i),
				r11UUID(4300000+i),
				"2026-12-27",
				fmt.Sprintf("bg-own-%04d", i),
				ts,
				int64(i+1),
			)
			bg = append(bg, m)
		}
		t2Own := make([]*models.Mock, 0, t2OwnCount)
		for i := 0; i < t2OwnCount; i++ {
			ts := recBase.Add(46*time.Second + time.Duration(i)*100*time.Millisecond)
			m := v.mkMock(
				fmt.Sprintf("t2-own-%02d", i),
				r11UUID(4400000+i),
				"2026-12-27",
				fmt.Sprintf("t2-own-row-%02d", i),
				ts,
				int64(bgCount+i+1),
			)
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.IsFiltered = true
			t2Own = append(t2Own, m)
		}
		t5Marked := make([]*models.Mock, 0, t5MarkCount)
		for i := 0; i < t5MarkCount; i++ {
			ts := recBase.Add(151*time.Second + time.Duration(i)*100*time.Millisecond)
			m := v.mkMock(
				fmt.Sprintf("t5-marked-%02d", i),
				r11UUID(4500000+i),
				"2026-12-27",
				fmt.Sprintf("t5-marked-row-%02d", i),
				ts,
				int64(bgCount+t2OwnCount+i+1),
			)
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.IsFiltered = true
			m.Spec.ReqBodyNoise = map[string][]string{
				v.noiseKey: {},
			}
			t5Marked = append(t5Marked, m)
		}
		return setupMySQLFiveWindowEnv(t, recBase, liveNow, bg, t2Own, t5Marked, true)
	}

	for _, v := range mysqlNoiseOrderVariants() {
		t.Run(v.name, func(t *testing.T) {
			t.Run("today_200c", func(t *testing.T) {
				env := buildEnv(t, v)
				var (
					wg        sync.WaitGroup
					t5Leaks   atomic.Int64
					ownOK     atomic.Int64
					wrongRows atomic.Int64
					firstBad  atomic.Value
				)
				start := make(chan struct{})
				t0 := time.Now()
				for c := 0; c < 200; c++ {
					wg.Add(1)
					go func(ci int) {
						defer wg.Done()
						<-start
						req, dc := v.mkLiveReq(r11UUID(4300000+ci), "2026-12-28")
						resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, env.db, dc)
						if err != nil || !ok || resp == nil {
							wrongRows.Add(1)
							firstBad.CompareAndSwap(nil, fmt.Sprintf("caller=%d refused ok=%v err=%v miss=%s", ci, ok, err, miss))
							return
						}
						got := firstRowString(resp)
						if strings.HasPrefix(got, "t5-marked-") {
							t5Leaks.Add(1)
							firstBad.CompareAndSwap(nil, fmt.Sprintf("caller=%d leaked T5 row %q", ci, got))
							return
						}
						want := fmt.Sprintf("bg-own-%04d", ci)
						if got != want {
							wrongRows.Add(1)
							firstBad.CompareAndSwap(nil, fmt.Sprintf("caller=%d got=%q want=%q", ci, got, want))
							return
						}
						ownOK.Add(1)
					}(c)
				}
				close(start)
				wg.Wait()
				elapsed := time.Since(t0)

				t.Logf("[%s open T2 today 200c] wall=%v streamCalls=%d streamMocks=%d ownOK=%d t5Leaks=%d wrong=%d",
					v.name, elapsed, env.db.streamCalls.Load(), env.db.streamMocks.Load(), ownOK.Load(), t5Leaks.Load(), wrongRows.Load())

				if t5Leaks.Load() != 0 {
					t.Fatalf("T5 marked recordings leaked into open T2 %d/200 times (%v)", t5Leaks.Load(), firstBad.Load())
				}
				if ownOK.Load() != 200 || wrongRows.Load() != 0 {
					t.Fatalf("today_200c: ownOK=%d/200 wrong=%d (%v)", ownOK.Load(), wrongRows.Load(), firstBad.Load())
				}
				if sc := env.db.streamCalls.Load(); sc > 2 {
					t.Fatalf("today_200c: T5 marks forced %d off-heap giant walks (%d mocks, wall=%v; want <= 2)", sc, env.db.streamMocks.Load(), elapsed)
				}
				if elapsed > 2*time.Second {
					t.Fatalf("today_200c exceeded 2s: wall=%v", elapsed)
				}
			})

			t.Run("changed_200c", func(t *testing.T) {
				env := buildEnv(t, v)
				var (
					wg           sync.WaitGroup
					t5Leaks      atomic.Int64
					t2OwnAns     atomic.Int64
					refused      atomic.Int64
					outsideLeaks atomic.Int64
					firstBad     atomic.Value
				)
				start := make(chan struct{})
				t0 := time.Now()
				for c := 0; c < 200; c++ {
					wg.Add(1)
					go func(ci int) {
						defer wg.Done()
						<-start
						req, dc := v.mkLiveReq(r11UUID(9600000+ci), "2026-12-28")
						resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, env.db, dc)
						if err != nil || !ok || resp == nil {
							refused.Add(1)
							return
						}
						got := firstRowString(resp)
						switch {
						case strings.HasPrefix(got, "t5-marked-"):
							t5Leaks.Add(1)
							firstBad.CompareAndSwap(nil, fmt.Sprintf("caller=%d leaked T5 row %q", ci, got))
						case strings.HasPrefix(got, "t2-own-row-"):
							t2OwnAns.Add(1)
						default:
							outsideLeaks.Add(1)
							firstBad.CompareAndSwap(nil, fmt.Sprintf("caller=%d got unexpected outside row %q", ci, got))
						}
					}(c)
				}
				close(start)
				wg.Wait()
				elapsed := time.Since(t0)

				t.Logf("[%s open T2 changed 200c] wall=%v streamCalls=%d streamMocks=%d t2Own=%d ref=%d t5Leaks=%d outsideLeaks=%d",
					v.name, elapsed, env.db.streamCalls.Load(), env.db.streamMocks.Load(), t2OwnAns.Load(), refused.Load(), t5Leaks.Load(), outsideLeaks.Load())

				if t5Leaks.Load() != 0 {
					t.Fatalf("T5 marked recordings leaked into open T2 %d/200 times (%v)", t5Leaks.Load(), firstBad.Load())
				}
				if outsideLeaks.Load() != 0 {
					t.Fatalf("new UUIDs in open T2 got %d unmarked outside rows (%v)", outsideLeaks.Load(), firstBad.Load())
				}
				if t2OwnAns.Load() != t2OwnCount || refused.Load() != 200-t2OwnCount {
					t.Fatalf("new UUIDs in open T2: want t2Own=%d ref=%d, got t2Own=%d ref=%d", t2OwnCount, 200-t2OwnCount, t2OwnAns.Load(), refused.Load())
				}
				if sc := env.db.streamCalls.Load(); sc > 2 {
					t.Fatalf("changed_200c: T5 marks forced %d off-heap giant walks (%d mocks, wall=%v; want <= 2)", sc, env.db.streamMocks.Load(), elapsed)
				}
				if elapsed > 2*time.Second {
					t.Fatalf("changed_200c exceeded 2s: wall=%v", elapsed)
				}
			})

			t.Run("mix_200c", func(t *testing.T) {
				env := buildEnv(t, v)
				var (
					wg         sync.WaitGroup
					t5Leaks    atomic.Int64
					recOK      atomic.Int64
					recWrong   atomic.Int64
					newOutside atomic.Int64
					newT2Own   atomic.Int64
					newRef     atomic.Int64
					firstBad   atomic.Value
				)
				start := make(chan struct{})
				t0 := time.Now()
				for c := 0; c < 200; c++ {
					wg.Add(1)
					go func(ci int) {
						defer wg.Done()
						<-start
						if ci < 100 {
							req, dc := v.mkLiveReq(r11UUID(4300000+ci), "2026-12-28")
							resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, env.db, dc)
							if err != nil || !ok || resp == nil {
								recWrong.Add(1)
								firstBad.CompareAndSwap(nil, fmt.Sprintf("rec caller=%d refused ok=%v err=%v miss=%s", ci, ok, err, miss))
								return
							}
							got := firstRowString(resp)
							if strings.HasPrefix(got, "t5-marked-") {
								t5Leaks.Add(1)
								firstBad.CompareAndSwap(nil, fmt.Sprintf("rec caller=%d leaked T5 row %q", ci, got))
								return
							}
							want := fmt.Sprintf("bg-own-%04d", ci)
							if got != want {
								recWrong.Add(1)
								firstBad.CompareAndSwap(nil, fmt.Sprintf("rec caller=%d got=%q want=%q", ci, got, want))
								return
							}
							recOK.Add(1)
							return
						}
						req, dc := v.mkLiveReq(r11UUID(9700000+ci), "2026-12-28")
						resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, env.db, dc)
						if err != nil || !ok || resp == nil {
							newRef.Add(1)
							return
						}
						got := firstRowString(resp)
						switch {
						case strings.HasPrefix(got, "t5-marked-"):
							t5Leaks.Add(1)
							firstBad.CompareAndSwap(nil, fmt.Sprintf("new caller=%d leaked T5 row %q", ci, got))
						case strings.HasPrefix(got, "t2-own-row-"):
							newT2Own.Add(1)
						default:
							newOutside.Add(1)
							firstBad.CompareAndSwap(nil, fmt.Sprintf("new caller=%d got unexpected outside row %q", ci, got))
						}
					}(c)
				}
				close(start)
				wg.Wait()
				elapsed := time.Since(t0)

				t.Logf("[%s open T2 mix 200c] wall=%v streamCalls=%d streamMocks=%d recOK=%d newT2Own=%d newRef=%d t5Leaks=%d newOutside=%d",
					v.name, elapsed, env.db.streamCalls.Load(), env.db.streamMocks.Load(), recOK.Load(), newT2Own.Load(), newRef.Load(), t5Leaks.Load(), newOutside.Load())

				if t5Leaks.Load() != 0 {
					t.Fatalf("T5 marked recordings leaked into open T2 %d/200 times (%v)", t5Leaks.Load(), firstBad.Load())
				}
				if recOK.Load() != 100 || recWrong.Load() != 0 {
					t.Fatalf("mix_200c recorded half: ok=%d/100 wrong=%d (%v)", recOK.Load(), recWrong.Load(), firstBad.Load())
				}
				if newOutside.Load() != 0 {
					t.Fatalf("mix_200c new half got %d unmarked outside rows (%v)", newOutside.Load(), firstBad.Load())
				}
				if newT2Own.Load() != t2OwnCount || newRef.Load() != 100-t2OwnCount {
					t.Fatalf("mix_200c new half: want t2Own=%d ref=%d, got t2Own=%d ref=%d", t2OwnCount, 100-t2OwnCount, newT2Own.Load(), newRef.Load())
				}
				if sc := env.db.streamCalls.Load(); sc > 2 {
					t.Fatalf("mix_200c: T5 marks forced %d off-heap giant walks (%d mocks, wall=%v; want <= 2)", sc, env.db.streamMocks.Load(), elapsed)
				}
				if elapsed > 2*time.Second {
					t.Fatalf("mix_200c exceeded 2s: wall=%v", elapsed)
				}
			})
		})
	}
}

func makeListUUIDs(baseSeed, count int) []string {
	out := make([]string, count)
	for i := 0; i < count; i++ {
		out[i] = r11UUID(baseSeed + i)
	}
	return out
}

func rotateSliceRight(in []string) []string {
	n := len(in)
	if n <= 1 {
		return append([]string(nil), in...)
	}
	out := make([]string, n)
	out[0] = in[n-1]
	copy(out[1:], in[:n-1])
	return out
}

func reverseSlice(in []string) []string {
	n := len(in)
	out := make([]string, n)
	for i := 0; i < n; i++ {
		out[i] = in[n-1-i]
	}
	return out
}

func formatJSONIDsPayload(ids []string) string {
	var b strings.Builder
	b.WriteString(`{"ids":[`)
	for i, id := range ids {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('"')
		b.WriteString(id)
		b.WriteByte('"')
	}
	b.WriteString(`]}`)
	return b.String()
}

func formatSQLInQuery(ids []string, day string) string {
	var b strings.Builder
	b.WriteString("SELECT value FROM own WHERE id IN (")
	for i, id := range ids {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteByte('\'')
		b.WriteString(id)
		b.WriteByte('\'')
	}
	fmt.Fprintf(&b, ") AND made < '%s'", day)
	return b.String()
}

func formatSQLInPrepared(count int) string {
	var b strings.Builder
	b.WriteString("SELECT value FROM own WHERE id IN (")
	for i := 0; i < count; i++ {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteByte('?')
	}
	b.WriteString(") AND made < ?")
	return b.String()
}

func makeInExecParams(ids []string, day string) []mysql.Parameter {
	params := make([]mysql.Parameter, 0, len(ids)+1)
	for _, id := range ids {
		params = append(params, mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: id})
	}
	params = append(params, mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: day})
	return params
}

// TestMySQL_ReorderedListNotRefusedByShortcut verifies that on a big off-heap
// MySQL cohort (>256 recordings, target at index 150 past the 64-look window)
// with today's date, sending the exact same list items in a different order is
// NOT refused by the never-recorded shortcut and is answered with its own row.
//
// Covered on both SQL IN lists (3 and 20 items, prepared and text queries) and
// JSON parameters (3-item and 20-item UUID arrays plus non-UUID JSON arrays,
// prepared and text queries), between tests and inside an open test, with 1
// caller and 200 concurrent callers, plus a never-recorded negative control.
func TestMySQL_ReorderedListNotRefusedByShortcut(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)
	const (
		total     = 300
		targetIdx = 150
	)
	const jsonExecSQL = "SELECT value FROM own WHERE JSON_CONTAINS(tag, ?) AND made < ?"

	type orderCase struct {
		name         string
		mkRec        func(i int, ts time.Time) *models.Mock
		mkLiveMatch  func(i int) (mysql.Request, *wire.DecodeContext)
		mkLiveAbsent func(i int) (mysql.Request, *wire.DecodeContext)
	}

	inExec3 := formatSQLInPrepared(3)
	inExec20 := formatSQLInPrepared(20)

	cases := []orderCase{
		{
			name: "in_list_query_3elem",
			mkRec: func(i int, ts time.Time) *models.Mock {
				ids := makeListUUIDs(5100000+i*10, 3)
				m := mkCountedSelectQueryMock(fmt.Sprintf("inq3-%04d", i), formatSQLInQuery(ids, "2026-12-27"), fmt.Sprintf("row-%04d", i), ts, int64(i+1))
				m.Spec.Metadata["connID"] = "c1"
				m.TestModeInfo.Lifetime = models.LifetimeSession
				return m
			},
			mkLiveMatch: func(i int) (mysql.Request, *wire.DecodeContext) {
				ids := rotateSliceRight(makeListUUIDs(5100000+i*10, 3))
				return mkPauseQueryLive(formatSQLInQuery(ids, "2026-12-28"))
			},
			mkLiveAbsent: func(i int) (mysql.Request, *wire.DecodeContext) {
				ids := makeListUUIDs(9810000+i*10, 3)
				return mkPauseQueryLive(formatSQLInQuery(ids, "2026-12-28"))
			},
		},
		{
			name: "in_list_exec_3elem",
			mkRec: func(i int, ts time.Time) *models.Mock {
				ids := makeListUUIDs(5200000+i*10, 3)
				m := mkCountedSelectExecMock(fmt.Sprintf("ine3-%04d", i), inExec3, makeInExecParams(ids, "2026-12-27"), fmt.Sprintf("row-%04d", i), ts, int64(i+1))
				m.Spec.Metadata["database"] = "shop"
				m.Spec.Metadata["connID"] = "c1"
				m.TestModeInfo.Lifetime = models.LifetimeSession
				return m
			},
			mkLiveMatch: func(i int) (mysql.Request, *wire.DecodeContext) {
				ids := rotateSliceRight(makeListUUIDs(5200000+i*10, 3))
				req, dc := mkPauseExecLive(inExec3, makeInExecParams(ids, "2026-12-28"))
				dc.Database = "shop"
				return req, dc
			},
			mkLiveAbsent: func(i int) (mysql.Request, *wire.DecodeContext) {
				ids := makeListUUIDs(9820000+i*10, 3)
				req, dc := mkPauseExecLive(inExec3, makeInExecParams(ids, "2026-12-28"))
				dc.Database = "shop"
				return req, dc
			},
		},
		{
			name: "in_list_query_20elem",
			mkRec: func(i int, ts time.Time) *models.Mock {
				ids := makeListUUIDs(5300000+i*30, 20)
				m := mkCountedSelectQueryMock(fmt.Sprintf("inq20-%04d", i), formatSQLInQuery(ids, "2026-12-27"), fmt.Sprintf("row-%04d", i), ts, int64(i+1))
				m.Spec.Metadata["connID"] = "c1"
				m.TestModeInfo.Lifetime = models.LifetimeSession
				return m
			},
			mkLiveMatch: func(i int) (mysql.Request, *wire.DecodeContext) {
				ids := reverseSlice(makeListUUIDs(5300000+i*30, 20))
				return mkPauseQueryLive(formatSQLInQuery(ids, "2026-12-28"))
			},
			mkLiveAbsent: func(i int) (mysql.Request, *wire.DecodeContext) {
				ids := makeListUUIDs(9830000+i*30, 20)
				return mkPauseQueryLive(formatSQLInQuery(ids, "2026-12-28"))
			},
		},
		{
			name: "in_list_exec_20elem",
			mkRec: func(i int, ts time.Time) *models.Mock {
				ids := makeListUUIDs(5400000+i*30, 20)
				m := mkCountedSelectExecMock(fmt.Sprintf("ine20-%04d", i), inExec20, makeInExecParams(ids, "2026-12-27"), fmt.Sprintf("row-%04d", i), ts, int64(i+1))
				m.Spec.Metadata["database"] = "shop"
				m.Spec.Metadata["connID"] = "c1"
				m.TestModeInfo.Lifetime = models.LifetimeSession
				return m
			},
			mkLiveMatch: func(i int) (mysql.Request, *wire.DecodeContext) {
				ids := reverseSlice(makeListUUIDs(5400000+i*30, 20))
				req, dc := mkPauseExecLive(inExec20, makeInExecParams(ids, "2026-12-28"))
				dc.Database = "shop"
				return req, dc
			},
			mkLiveAbsent: func(i int) (mysql.Request, *wire.DecodeContext) {
				ids := makeListUUIDs(9840000+i*30, 20)
				req, dc := mkPauseExecLive(inExec20, makeInExecParams(ids, "2026-12-28"))
				dc.Database = "shop"
				return req, dc
			},
		},
		{
			name: "json_param_exec_3elem",
			mkRec: func(i int, ts time.Time) *models.Mock {
				ids := makeListUUIDs(5500000+i*10, 3)
				params := []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: formatJSONIDsPayload(ids)},
					{Type: uint16(mysql.FieldTypeString), Value: "2026-12-27"},
				}
				m := mkCountedSelectExecMock(fmt.Sprintf("jpe3-%04d", i), jsonExecSQL, params, fmt.Sprintf("row-%04d", i), ts, int64(i+1))
				m.Spec.Metadata["database"] = "shop"
				m.Spec.Metadata["connID"] = "c1"
				m.TestModeInfo.Lifetime = models.LifetimeSession
				return m
			},
			mkLiveMatch: func(i int) (mysql.Request, *wire.DecodeContext) {
				ids := rotateSliceRight(makeListUUIDs(5500000+i*10, 3))
				params := []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: formatJSONIDsPayload(ids)},
					{Type: uint16(mysql.FieldTypeString), Value: "2026-12-28"},
				}
				req, dc := mkPauseExecLive(jsonExecSQL, params)
				dc.Database = "shop"
				return req, dc
			},
			mkLiveAbsent: func(i int) (mysql.Request, *wire.DecodeContext) {
				ids := makeListUUIDs(9850000+i*10, 3)
				params := []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: formatJSONIDsPayload(ids)},
					{Type: uint16(mysql.FieldTypeString), Value: "2026-12-28"},
				}
				req, dc := mkPauseExecLive(jsonExecSQL, params)
				dc.Database = "shop"
				return req, dc
			},
		},
		{
			name: "json_literal_query_3elem",
			mkRec: func(i int, ts time.Time) *models.Mock {
				ids := makeListUUIDs(5600000+i*10, 3)
				q := fmt.Sprintf(`SELECT value FROM own WHERE JSON_CONTAINS(tag, '%s') AND made < '2026-12-27'`, formatJSONIDsPayload(ids))
				m := mkCountedSelectQueryMock(fmt.Sprintf("jlq3-%04d", i), q, fmt.Sprintf("row-%04d", i), ts, int64(i+1))
				m.Spec.Metadata["connID"] = "c1"
				m.TestModeInfo.Lifetime = models.LifetimeSession
				return m
			},
			mkLiveMatch: func(i int) (mysql.Request, *wire.DecodeContext) {
				ids := rotateSliceRight(makeListUUIDs(5600000+i*10, 3))
				q := fmt.Sprintf(`SELECT value FROM own WHERE JSON_CONTAINS(tag, '%s') AND made < '2026-12-28'`, formatJSONIDsPayload(ids))
				return mkPauseQueryLive(q)
			},
			mkLiveAbsent: func(i int) (mysql.Request, *wire.DecodeContext) {
				ids := makeListUUIDs(9860000+i*10, 3)
				q := fmt.Sprintf(`SELECT value FROM own WHERE JSON_CONTAINS(tag, '%s') AND made < '2026-12-28'`, formatJSONIDsPayload(ids))
				return mkPauseQueryLive(q)
			},
		},
		{
			name: "json_param_exec_20elem",
			mkRec: func(i int, ts time.Time) *models.Mock {
				ids := makeListUUIDs(5700000+i*30, 20)
				params := []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: formatJSONIDsPayload(ids)},
					{Type: uint16(mysql.FieldTypeString), Value: "2026-12-27"},
				}
				m := mkCountedSelectExecMock(fmt.Sprintf("jpe20-%04d", i), jsonExecSQL, params, fmt.Sprintf("row-%04d", i), ts, int64(i+1))
				m.Spec.Metadata["database"] = "shop"
				m.Spec.Metadata["connID"] = "c1"
				m.TestModeInfo.Lifetime = models.LifetimeSession
				return m
			},
			mkLiveMatch: func(i int) (mysql.Request, *wire.DecodeContext) {
				ids := reverseSlice(makeListUUIDs(5700000+i*30, 20))
				params := []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: formatJSONIDsPayload(ids)},
					{Type: uint16(mysql.FieldTypeString), Value: "2026-12-28"},
				}
				req, dc := mkPauseExecLive(jsonExecSQL, params)
				dc.Database = "shop"
				return req, dc
			},
			mkLiveAbsent: func(i int) (mysql.Request, *wire.DecodeContext) {
				ids := makeListUUIDs(9870000+i*30, 20)
				params := []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: formatJSONIDsPayload(ids)},
					{Type: uint16(mysql.FieldTypeString), Value: "2026-12-28"},
				}
				req, dc := mkPauseExecLive(jsonExecSQL, params)
				dc.Database = "shop"
				return req, dc
			},
		},
		{
			name: "json_literal_query_nonuuid_3elem",
			mkRec: func(i int, ts time.Time) *models.Mock {
				q := fmt.Sprintf(
					`SELECT value FROM own WHERE payload = '{"tags":["tag-a-%04d","tag-b-%04d","tag-c-%04d"]}' AND made < '2026-12-27'`,
					i, i, i,
				)
				m := mkCountedSelectQueryMock(fmt.Sprintf("jnu3-%04d", i), q, fmt.Sprintf("row-%04d", i), ts, int64(i+1))
				m.Spec.Metadata["connID"] = "c1"
				m.TestModeInfo.Lifetime = models.LifetimeSession
				return m
			},
			mkLiveMatch: func(i int) (mysql.Request, *wire.DecodeContext) {
				q := fmt.Sprintf(
					`SELECT value FROM own WHERE payload = '{"tags":["tag-c-%04d","tag-a-%04d","tag-b-%04d"]}' AND made < '2026-12-28'`,
					i, i, i,
				)
				return mkPauseQueryLive(q)
			},
			mkLiveAbsent: func(i int) (mysql.Request, *wire.DecodeContext) {
				q := fmt.Sprintf(
					`SELECT value FROM own WHERE payload = '{"tags":["never-a-%04d","never-b-%04d","never-c-%04d"]}' AND made < '2026-12-28'`,
					i, i, i,
				)
				return mkPauseQueryLive(q)
			},
		},
	}

	for _, tc := range cases {
		for _, openT2 := range []bool{false, true} {
			state := "gap"
			if openT2 {
				state = "open"
			}
			t.Run(fmt.Sprintf("%s/%s", tc.name, state), func(t *testing.T) {
				bg := make([]*models.Mock, 0, total)
				for i := 0; i < total; i++ {
					ts := recBase.Add(16*time.Second + time.Duration(i)*20*time.Millisecond)
					bg = append(bg, tc.mkRec(i, ts))
				}
				var ownT2 []*models.Mock
				if openT2 {
					ownT2 = []*models.Mock{}
				}
				env := setupMySQLFiveWindowEnv(t, recBase, liveNow, bg, ownT2, nil, openT2)

				// 1. Single caller: reordered list for recording #150 MUST be answered.
				req1, dc1 := tc.mkLiveMatch(targetIdx)
				resp1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), req1, env.db, dc1)
				if err1 != nil || !ok1 || resp1 == nil {
					t.Fatalf("1 caller reordered #%d want ANSWERED (not refused by shortcut), got ok=%v err=%v miss=%s", targetIdx, ok1, err1, miss1)
				}
				want1 := fmt.Sprintf("row-%04d", targetIdx)
				if got1 := firstRowString(resp1); got1 != want1 {
					t.Fatalf("1 caller reordered #%d got %q want %q", targetIdx, got1, want1)
				}

				// 2. 200 concurrent callers: each sends a reordered recorded list
				// in [100..299] (all past the 64-look window) and MUST get its own row.
				var (
					wg       sync.WaitGroup
					bad      atomic.Int64
					firstErr atomic.Value
				)
				for c := 0; c < 200; c++ {
					wg.Add(1)
					go func(ci int) {
						defer wg.Done()
						idx := 100 + ci
						req, dc := tc.mkLiveMatch(idx)
						resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, env.db, dc)
						if err != nil || !ok || resp == nil {
							bad.Add(1)
							firstErr.CompareAndSwap(nil, fmt.Sprintf("caller=%d idx=%d refused ok=%v err=%v miss=%s", ci, idx, ok, err, miss))
							return
						}
						want := fmt.Sprintf("row-%04d", idx)
						if got := firstRowString(resp); got != want {
							bad.Add(1)
							firstErr.CompareAndSwap(nil, fmt.Sprintf("caller=%d idx=%d got=%q want=%q", ci, idx, got, want))
						}
					}(c)
				}
				wg.Wait()
				if bad.Load() != 0 {
					t.Fatalf("200 callers reordered list: %d/200 failed (%v)", bad.Load(), firstErr.Load())
				}

				// 3. Negative control: genuinely never-recorded list MUST be refused.
				absReq, absDC := tc.mkLiveAbsent(77)
				if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), absReq, env.db, absDC); err == nil && ok && resp != nil {
					t.Fatalf("negative control never-recorded list unexpectedly answered with %q", firstRowString(resp))
				}
			})
		}
	}
}
