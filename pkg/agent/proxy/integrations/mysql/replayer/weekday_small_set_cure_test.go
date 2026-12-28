package replayer_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestMySQL_SmallSet_WeekdayMisfitAndWrite_OpenAndGap verifies small-set MySQL
// weekday parity across gap and open-test states with a recorded number and no
// UUID (Sun 2026-12-27 -> Mon 2026-12-28, 13:30 UTC):
//   - READ with misfit weekday (5 -> 6): REFUSED (0/24).
//   - READ with fitting weekday (7 -> 1): ANSWERED (own row).
//   - WRITE with misfit weekday (5 -> 6): REFUSED in BOTH gap and open test.
//   - WRITE with fitting weekday (7 -> 1): REFUSED in BOTH gap and open test.
func TestMySQL_SmallSet_WeekdayMisfitAndWrite_OpenAndGap(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 13, 30, 0, 0, time.UTC)  // Sunday
	liveBase := time.Date(2026, 12, 28, 13, 30, 0, 0, time.UTC) // Monday
	p1TS := recBase.Add(15 * time.Second)
	const smallN = 24

	type subcase struct {
		name      string
		isWrite   bool
		recSQL    string
		liveSQL   string
		wantMatch bool
	}
	cases := []subcase{
		{
			name:      "read_misfit_5_to_6_refused",
			isWrite:   false,
			recSQL:    "SELECT val FROM sched WHERE id = 1500001 AND day_of_week = 5 AND made = '2026-12-27'",
			liveSQL:   "SELECT val FROM sched WHERE id = 1500001 AND day_of_week = 6 AND made = '2026-12-28'",
			wantMatch: false,
		},
		{
			name:      "read_fitting_7_to_1_answered",
			isWrite:   false,
			recSQL:    "SELECT val FROM sched WHERE id = 1500001 AND day_of_week = 7 AND made = '2026-12-27'",
			liveSQL:   "SELECT val FROM sched WHERE id = 1500001 AND day_of_week = 1 AND made = '2026-12-28'",
			wantMatch: true,
		},
		{
			name:      "write_misfit_5_to_6_refused",
			isWrite:   true,
			recSQL:    "INSERT INTO log(id, day_of_week, made) VALUES (1600001, 5, '2026-12-27')",
			liveSQL:   "INSERT INTO log(id, day_of_week, made) VALUES (1600001, 6, '2026-12-28')",
			wantMatch: false,
		},
		{
			name:      "write_fitting_7_to_1_refused",
			isWrite:   true,
			recSQL:    "INSERT INTO log(id, day_of_week, made) VALUES (1600001, 7, '2026-12-27')",
			liveSQL:   "INSERT INTO log(id, day_of_week, made) VALUES (1600001, 1, '2026-12-28')",
			wantMatch: false,
		},
		{
			name:      "write_fitting_english_sunday_to_monday_refused",
			isWrite:   true,
			recSQL:    "INSERT INTO log(id, day_of_week, made) VALUES (1600001, 'Sunday', '2026-12-27')",
			liveSQL:   "INSERT INTO log(id, day_of_week, made) VALUES (1600001, 'Monday', '2026-12-28')",
			wantMatch: false,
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
				t.Setenv(provenswitch.Env, "1")
				pool := make([]*models.Mock, 0, smallN)
				names := make([]string, 0, smallN)
				for i := 0; i < smallN; i++ {
					name := fmt.Sprintf("wk-%s-%d", state, i)
					ts := p1TS.Add(time.Duration(i) * time.Millisecond)
					var m *models.Mock
					if tc.isWrite {
						m = mkPauseQueryMock(name, tc.recSQL, 0, 1, 0x0002, ts, nil)
						m.Spec.Metadata["type"] = "mocks"
						m.TestModeInfo.SortOrder = int64(i + 1)
					} else {
						m = mkCountedSelectQueryMock(name, tc.recSQL, "own-1500001", ts, int64(i+1))
					}
					pool = append(pool, m)
					names = append(names, name)
				}
				t1 := mkAutoLearnQueryMock("t1-read", "SELECT 1", 1, recBase.Add(10*time.Second))
				t1.Spec.Metadata["database"] = "shop"
				t1.TestModeInfo.Lifetime = models.LifetimePerTest
				t2 := mkAutoLearnQueryMock("t2-read", "SELECT 2", 1, recBase.Add(30*time.Second))
				t2.Spec.Metadata["database"] = "shop"
				t2.TestModeInfo.Lifetime = models.LifetimePerTest
				all := append(append([]*models.Mock(nil), pool...), t1, t2)

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
				mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
					for _, mk := range all {
						m := mk
						if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
							return nil
						}
					}
					return nil
				})
				mm.SetExactMatching(true)
				mm.SetMocksWithWindow(nil, all, models.BaseTime, recBase.Add(time.Hour))
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "T1", Start: recBase.Add(8 * time.Second), End: recBase.Add(12 * time.Second)},
					{TestCase: "T2", Start: recBase.Add(28 * time.Second), End: recBase.Add(32 * time.Second)},
				})
				mm.SetInboundOrigin(dynamicval.NewKnownSet(), false)
				if openTest {
					mm.ServeExactWorker(names)
					mm.ServeExactTest("T1", nil)
				} else {
					mm.ServeExactPool(models.PoolKeyNone, names)
					mm.ServeExactTest("T1", nil)
					mm.ReleaseExactTest("T1", recBase.Add(12*time.Second))
					mm.ServeExactPool("gap1", names)
				}

				req, dc := mkPauseQueryLive(tc.liveSQL)
				resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil {
					t.Fatalf("MatchForTest err=%v", err)
				}
				gotMatch := ok && resp != nil
				if gotMatch != tc.wantMatch {
					t.Fatalf("%s/%s: gotMatch=%v (ok=%v respNil=%v), wantMatch=%v",
						state, tc.name, gotMatch, ok, resp == nil, tc.wantMatch)
				}
			})
		}
	}
}
