package replayer_test

import (
	"context"
	"fmt"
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

// TestMySQL_SameDayAndNextDay_NeverRecordedDatedWrites_1kAnd12k verifies that
// never-recorded plain-OK writes carrying a calendar date (e.g. INSERT INTO
// log(id, made) VALUES (<new-id>, '<day>')) are refused 100% of the time on
// BOTH the same day (date equal, only numeric id changed) and the next day
// (date moved + numeric id changed), at both 1,000 recordings (RAM) and 12,000
// recordings (off-heap disk), for 1 caller and 200 concurrent callers, across
// text (COM_QUERY) and prepared (COM_STMT_EXECUTE).
func TestMySQL_SameDayAndNextDay_NeverRecordedDatedWrites_1kAnd12k(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recBase := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	p1TS := recBase.Add(15 * time.Second)
	const recDay = "2026-12-28"
	const nextDay = "2026-12-29"
	const prepSQL = "INSERT INTO log(id, made) VALUES (?, ?)"

	runCallers := func(callers int, maxConc int, fn func(idx int) (bool, error)) (int64, error) {
		var ans atomic.Int64
		var firstErr atomic.Pointer[error]
		var wg sync.WaitGroup
		sem := make(chan struct{}, maxConc)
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

	buildRAM := func(t *testing.T, n int, liveClock time.Time, isPrep, openTest bool) *proxy.MockManager {
		t.Helper()
		pool := make([]*models.Mock, 0, n)
		names := make([]string, 0, n)
		for i := 0; i < n; i++ {
			var m *models.Mock
			ts := p1TS.Add(time.Duration(i) * time.Microsecond)
			if isPrep {
				m = mkPauseExecMock(
					fmt.Sprintf("sd-p-%d", i),
					prepSQL,
					[]mysql.Parameter{
						{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1500001 + i)},
						{Type: uint16(mysql.FieldTypeString), Value: recDay},
					},
					0, 1, 0x0002, ts, nil,
				)
			} else {
				m = mkPauseQueryMock(
					fmt.Sprintf("sd-q-%d", i),
					fmt.Sprintf("INSERT INTO log(id, made) VALUES (%d, '%s')", 1500001+i, recDay),
					0, 1, 0x0002, ts, nil,
				)
			}
			m.Spec.Metadata["type"] = "mocks"
			m.TestModeInfo.SortOrder = int64(i + 1)
			pool = append(pool, m)
			names = append(names, m.Name)
		}
		mm, _, _ := setupPauseManager(t, true, recBase, pool)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveClock, true })
		if openTest {
			mm.ServeExactWorker(names)
			mm.ServeExactTest("T1", nil)
		} else {
			mm.ServeExactTest("T1", nil)
			mm.ReleaseExactTest("T1", recBase.Add(12*time.Second))
			mm.ServeExactPool("gap1", names)
		}
		return mm
	}

	buildDisk := func(t *testing.T, n int, liveClock time.Time, openTest bool) *proxy.MockManager {
		t.Helper()
		disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
		if err != nil {
			t.Fatalf("NewDiskMocksWithBudget: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(16 << 20)
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
		names := make([]string, 0, n)
		for i := 0; i < n; i++ {
			m := mkPauseQueryMock(
				fmt.Sprintf("sd12k-%d", i),
				fmt.Sprintf("INSERT INTO log(id, made) VALUES (%d, '%s')", 1500001+i, recDay),
				0, 1, 0x0002, p1TS.Add(time.Duration(i)*time.Microsecond), nil,
			)
			m.Spec.Metadata["type"] = "mocks"
			m.TestModeInfo.SortOrder = int64(i + 1)
			if err := disk.Add(m); err != nil {
				t.Fatalf("disk.Add(%d): %v", i, err)
			}
			names = append(names, m.Name)
		}
		if err := disk.Flush(); err != nil {
			t.Fatalf("disk.Flush: %v", err)
		}
		disk.Finalize()
		pw, err := proxy.NewExactPoolWindow(disk, 2<<20, names, false, recBase, zap.NewNop())
		if err != nil {
			t.Fatalf("NewExactPoolWindow: %v", err)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveClock, true })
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
		if openTest {
			mm.ServeExactWorker(names)
			mm.ServeExactTest("T1", nil)
		} else {
			mm.ServeExactTest("T1", nil)
			mm.ReleaseExactTest("T1", recBase.Add(12*time.Second))
			mm.ServeExactPool("gap1", names)
		}
		return mm
	}

	for _, stateCase := range []struct {
		name     string
		openTest bool
	}{
		{name: "gap", openTest: false},
		{name: "open", openTest: true},
	} {
		stateCase := stateCase
		for _, dayCase := range []struct {
			name      string
			liveDay   string
			liveClock time.Time
		}{
			{name: "same_day", liveDay: recDay, liveClock: recBase.Add(5 * time.Minute)},
			{name: "next_day", liveDay: nextDay, liveClock: recBase.Add(24 * time.Hour)},
		} {
			dayCase := dayCase
			for _, proto := range []struct {
				name   string
				isPrep bool
			}{
				{name: "text", isPrep: false},
				{name: "prepared", isPrep: true},
			} {
				proto := proto
				t.Run("1k_ram/"+stateCase.name+"/"+dayCase.name+"/"+proto.name, func(t *testing.T) {
					mm := buildRAM(t, 1000, dayCase.liveClock, proto.isPrep, stateCase.openTest)
					for _, callers := range []int{1, 200} {
						ans, err := runCallers(callers, 16, func(idx int) (bool, error) {
							id := 9000001 + callers*1000 + idx
							var req mysql.Request
							var dc *wire.DecodeContext
							if proto.isPrep {
								req, dc = mkPauseExecLive(prepSQL, []mysql.Parameter{
									{Type: uint16(mysql.FieldTypeLongLong), Value: int64(id)},
									{Type: uint16(mysql.FieldTypeString), Value: dayCase.liveDay},
								})
							} else {
								req, dc = mkPauseQueryLive(fmt.Sprintf("INSERT INTO log(id, made) VALUES (%d, '%s')", id, dayCase.liveDay))
							}
							resp, ok, _, err := replayer.MatchForTest(ctx, logger, req, mm, dc)
							return ok && resp != nil, err
						})
						if err != nil {
							t.Fatalf("1k/%s/%s/%s/%dc err=%v", stateCase.name, dayCase.name, proto.name, callers, err)
						}
						if ans != 0 {
							t.Errorf("RED 1k/%s/%s/%s/%dc: never-recorded dated write answered=%d/%d (want 0)",
								stateCase.name, dayCase.name, proto.name, callers, ans, callers)
						}
					}
				})
			}

			t.Run("12k_disk/"+stateCase.name+"/"+dayCase.name+"/text", func(t *testing.T) {
				mm := buildDisk(t, 12000, dayCase.liveClock, stateCase.openTest)
				for _, callers := range []int{1, 200} {
					ans, err := runCallers(callers, 4, func(idx int) (bool, error) {
						id := 9500001 + callers*1000 + idx
						req, dc := mkPauseQueryLive(fmt.Sprintf("INSERT INTO log(id, made) VALUES (%d, '%s')", id, dayCase.liveDay))
						resp, ok, _, err := replayer.MatchForTest(ctx, logger, req, mm, dc)
						return ok && resp != nil, err
					})
					if err != nil {
						t.Fatalf("12k/%s/%s/%dc err=%v", stateCase.name, dayCase.name, callers, err)
					}
					if ans != 0 {
						t.Errorf("RED 12k/%s/%s/%dc: never-recorded dated write answered=%d/%d (want 0)",
							stateCase.name, dayCase.name, callers, ans, callers)
					}
				}
			})
		}

		// Earlier recorded calls with equal number + today's date MUST stay answered!
		for _, proto := range []struct {
			name   string
			isPrep bool
		}{
			{name: "text", isPrep: false},
			{name: "prepared", isPrep: true},
		} {
			proto := proto
			t.Run("equal_id_today_date_stays_answered/"+stateCase.name+"/"+proto.name, func(t *testing.T) {
				mm := buildRAM(t, 64, recBase.Add(24*time.Hour), proto.isPrep, stateCase.openTest)
				for _, callers := range []int{1, 20} {
					ans, err := runCallers(callers, 8, func(idx int) (bool, error) {
						id := 1500001 + idx
						var req mysql.Request
						var dc *wire.DecodeContext
						if proto.isPrep {
							req, dc = mkPauseExecLive(prepSQL, []mysql.Parameter{
								{Type: uint16(mysql.FieldTypeLongLong), Value: int64(id)},
								{Type: uint16(mysql.FieldTypeString), Value: nextDay},
							})
						} else {
							req, dc = mkPauseQueryLive(fmt.Sprintf("INSERT INTO log(id, made) VALUES (%d, '%s')", id, nextDay))
						}
						resp, ok, _, err := replayer.MatchForTest(ctx, logger, req, mm, dc)
						return ok && resp != nil, err
					})
					if err != nil {
						t.Fatalf("equal_id_today/%s/%s/%dc err=%v", stateCase.name, proto.name, callers, err)
					}
					if ans != int64(callers) {
						t.Errorf("equal_id_today/%s/%s/%dc: want %d/%d answered, got %d",
							stateCase.name, proto.name, callers, callers, callers, ans)
					}
				}
			})
		}
	}

	// Never-recorded old 2019 date beside a new UUID must be refused in BOTH
	// gap and open states (non-clock date is a second changed value).
	for _, openTest := range []bool{false, true} {
		state := "gap"
		if openTest {
			state = "open"
		}
		t.Run("uuid_plus_old_2019_date/"+state, func(t *testing.T) {
			pool := make([]*models.Mock, 0, 8)
			names := make([]string, 0, 8)
			for i := 0; i < 8; i++ {
				m := mkPauseQueryMock(
					fmt.Sprintf("u19-%d", i),
					fmt.Sprintf("INSERT INTO log_uuid(id, made) VALUES ('11111111-1111-4111-8111-%012d', '%s')", i, recDay),
					0, 1, 0x0002, p1TS.Add(time.Duration(i)*time.Second), nil,
				)
				m.Spec.Metadata["type"] = "mocks"
				pool = append(pool, m)
				names = append(names, m.Name)
			}
			mm, _, _ := setupPauseManager(t, true, recBase, pool)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return recBase.Add(24 * time.Hour), true })
			if openTest {
				mm.ServeExactWorker(names)
				mm.ServeExactTest("T1", nil)
			} else {
				mm.ServeExactTest("T1", nil)
				mm.ReleaseExactTest("T1", recBase.Add(12*time.Second))
				mm.ServeExactPool("gap1", names)
			}
			req, dc := mkPauseQueryLive("INSERT INTO log_uuid(id, made) VALUES ('99999999-9999-4999-8999-999999999999', '2019-01-15')")
			if resp, ok, _, err := replayer.MatchForTest(ctx, logger, req, mm, dc); err != nil || (ok && resp != nil) {
				t.Fatalf("RED uuid_plus_old_2019_date/%s: expected refusal, got ok=%v err=%v", state, ok, err)
			}
		})
	}

	// Regression guard: legitimate heartbeat INSERT (fixed non-clock worker
	// anchor + MOVED clock timestamp + counter seq) still answers between tests.
	t.Run("legitimate_heartbeat_insert_still_allowed", func(t *testing.T) {
		pool := []*models.Mock{
			mkPauseQueryMock("hb-1", "INSERT INTO worker_hb(worker, seq, seen_at) VALUES ('w1', 10, '2026-12-28 10:00:15')", 0, 1, 0x0002, p1TS, nil),
			mkPauseQueryMock("hb-2", "INSERT INTO worker_hb(worker, seq, seen_at) VALUES ('w1', 11, '2026-12-28 10:00:16')", 0, 1, 0x0002, p1TS.Add(time.Second), nil),
		}
		for _, m := range pool {
			m.Spec.Metadata["type"] = "mocks"
		}
		mm, _, _ := setupPauseManager(t, true, recBase, pool)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recBase.Add(24 * time.Hour), true })
		mm.ServeExactTest("T1", nil)
		mm.ReleaseExactTest("T1", recBase.Add(12*time.Second))
		mm.ServeExactPool("gap1", []string{"hb-1", "hb-2"})
		req, dc := mkPauseQueryLive("INSERT INTO worker_hb(worker, seq, seen_at) VALUES ('w1', 99, '2026-12-29 10:00:15')")
		if resp, ok, miss, err := replayer.MatchForTest(ctx, logger, req, mm, dc); err != nil || !ok || resp == nil {
			t.Fatalf("legitimate heartbeat INSERT must still answer, got ok=%v err=%v miss=%s", ok, err, miss)
		}
	})
}

// TestMySQL_UUIDPlusDate_ThirdChangedValueRefused verifies that a plain-OK
// write carrying a new UUID + a calendar date + ANY third changed value
// (whole number amount, decimal amount, or text mail) is refused in BOTH gap
// and open states, on BOTH same day and next day, in BOTH column orders, across
// text and prepared statements, while new UUID + today's date alone still
// confirms.
func TestMySQL_UUIDPlusDate_ThirdChangedValueRefused(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recBase := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	p1TS := recBase.Add(15 * time.Second)
	const recDay = "2026-12-27"
	const nextDay = "2026-12-28"

	type colOrder struct {
		name      string
		recQuery  func(i int, isDec bool) string
		liveQuery func(uuid, day, amt, mail string) string
		prepSQL   string
		recParams func(i int, isDec bool) []mysql.Parameter
		liveParms func(uuid, day string, amt any, mail string) []mysql.Parameter
	}
	orders := []colOrder{
		{
			name: "id_made_amount_mail",
			recQuery: func(i int, isDec bool) string {
				amt := fmt.Sprintf("%d", 100+i%4)
				if isDec {
					amt = fmt.Sprintf("%d.25", 100+i%4)
				}
				return fmt.Sprintf("INSERT INTO log(id, made, amount, mail) VALUES ('11111111-1111-4111-8111-%012d', '%s', %s, 'user%d@example.com')", i, recDay, amt, i%4)
			},
			liveQuery: func(uuid, day, amt, mail string) string {
				return fmt.Sprintf("INSERT INTO log(id, made, amount, mail) VALUES ('%s', '%s', %s, '%s')", uuid, day, amt, mail)
			},
			prepSQL: "INSERT INTO log(id, made, amount, mail) VALUES (?, ?, ?, ?)",
			recParams: func(i int, isDec bool) []mysql.Parameter {
				var pAmt mysql.Parameter
				if isDec {
					pAmt = mysql.Parameter{Type: uint16(mysql.FieldTypeDouble), Value: float64(100+i%4) + 0.25}
				} else {
					pAmt = mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(100 + i%4)}
				}
				return []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("11111111-1111-4111-8111-%012d", i)},
					{Type: uint16(mysql.FieldTypeString), Value: recDay},
					pAmt,
					{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("user%d@example.com", i%4)},
				}
			},
			liveParms: func(uuid, day string, amt any, mail string) []mysql.Parameter {
				pAmt := mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: amt}
				if _, ok := amt.(float64); ok {
					pAmt = mysql.Parameter{Type: uint16(mysql.FieldTypeDouble), Value: amt}
				}
				return []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: uuid},
					{Type: uint16(mysql.FieldTypeString), Value: day},
					pAmt,
					{Type: uint16(mysql.FieldTypeString), Value: mail},
				}
			},
		},
		{
			name: "mail_amount_made_id",
			recQuery: func(i int, isDec bool) string {
				amt := fmt.Sprintf("%d", 100+i%4)
				if isDec {
					amt = fmt.Sprintf("%d.25", 100+i%4)
				}
				return fmt.Sprintf("INSERT INTO log(mail, amount, made, id) VALUES ('user%d@example.com', %s, '%s', '11111111-1111-4111-8111-%012d')", i%4, amt, recDay, i)
			},
			liveQuery: func(uuid, day, amt, mail string) string {
				return fmt.Sprintf("INSERT INTO log(mail, amount, made, id) VALUES ('%s', %s, '%s', '%s')", mail, amt, day, uuid)
			},
			prepSQL: "INSERT INTO log(mail, amount, made, id) VALUES (?, ?, ?, ?)",
			recParams: func(i int, isDec bool) []mysql.Parameter {
				var pAmt mysql.Parameter
				if isDec {
					pAmt = mysql.Parameter{Type: uint16(mysql.FieldTypeDouble), Value: float64(100+i%4) + 0.25}
				} else {
					pAmt = mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(100 + i%4)}
				}
				return []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("user%d@example.com", i%4)},
					pAmt,
					{Type: uint16(mysql.FieldTypeString), Value: recDay},
					{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("11111111-1111-4111-8111-%012d", i)},
				}
			},
			liveParms: func(uuid, day string, amt any, mail string) []mysql.Parameter {
				pAmt := mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: amt}
				if _, ok := amt.(float64); ok {
					pAmt = mysql.Parameter{Type: uint16(mysql.FieldTypeDouble), Value: amt}
				}
				return []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: mail},
					pAmt,
					{Type: uint16(mysql.FieldTypeString), Value: day},
					{Type: uint16(mysql.FieldTypeString), Value: uuid},
				}
			},
		},
	}

	type thirdCase struct {
		name     string
		isDec    bool
		amtSQL   string
		amtParam any
		mail     string
		wantOK   bool
	}
	thirds := []thirdCase{
		{name: "whole_number_new_amount", isDec: false, amtSQL: "99999", amtParam: int64(99999), mail: "user1@example.com", wantOK: false},
		{name: "decimal_new_amount", isDec: true, amtSQL: "999.75", amtParam: float64(999.75), mail: "user1@example.com", wantOK: false},
		{name: "text_new_mail", isDec: false, amtSQL: "101", amtParam: int64(101), mail: "newuser@example.com", wantOK: false},
		{name: "only_uuid_and_date_ok", isDec: false, amtSQL: "101", amtParam: int64(101), mail: "user1@example.com", wantOK: true},
	}

	for _, openTest := range []bool{false, true} {
		state := "gap"
		if openTest {
			state = "open"
		}
		for _, dayCase := range []struct {
			name      string
			liveDay   string
			liveClock time.Time
		}{
			{name: "same_day", liveDay: recDay, liveClock: recBase.Add(5 * time.Minute)},
			{name: "next_day", liveDay: nextDay, liveClock: recBase.Add(24 * time.Hour)},
		} {
			for _, ord := range orders {
				for _, isPrep := range []bool{false, true} {
					proto := "text"
					if isPrep {
						proto = "prepared"
					}
					for _, tc := range thirds {
						t.Run(state+"/"+dayCase.name+"/"+ord.name+"/"+proto+"/"+tc.name, func(t *testing.T) {
							pool := make([]*models.Mock, 0, 20)
							names := make([]string, 0, 20)
							recTS := p1TS
							if openTest {
								if tc.wantOK {
									recTS = recBase.Add(9 * time.Second)
								} else {
									recTS = recBase.Add(5 * time.Second)
								}
							}
							for i := 0; i < 20; i++ {
								var m *models.Mock
								ts := recTS.Add(time.Duration(i) * time.Millisecond)
								if isPrep {
									m = mkPauseExecMock(fmt.Sprintf("u3-%d", i), ord.prepSQL, ord.recParams(i, tc.isDec), 0, 1, 0x0002, ts, nil)
								} else {
									m = mkPauseQueryMock(fmt.Sprintf("u3-%d", i), ord.recQuery(i, tc.isDec), 0, 1, 0x0002, ts, nil)
								}
								m.Spec.Metadata["type"] = "mocks"
								m.TestModeInfo.SortOrder = int64(i + 1)
								pool = append(pool, m)
								names = append(names, m.Name)
							}
							mm, _, _ := setupPauseManager(t, true, recBase, pool)
							mm.SetAppClock(func(time.Time) (time.Time, bool) { return dayCase.liveClock, true })
							if openTest {
								if tc.wantOK {
									mm.ServeExactTest("T1", pool)
								} else {
									mm.ServeExactWorker(names)
									mm.ServeExactTest("T1", nil)
								}
							} else {
								mm.ServeExactTest("T1", nil)
								mm.ReleaseExactTest("T1", recBase.Add(12*time.Second))
								mm.ServeExactPool("gap1", names)
							}
							const liveUUID = "99999999-9999-4999-8999-000000000001"
							var req mysql.Request
							var dc *wire.DecodeContext
							if isPrep {
								req, dc = mkPauseExecLive(ord.prepSQL, ord.liveParms(liveUUID, dayCase.liveDay, tc.amtParam, tc.mail))
							} else {
								req, dc = mkPauseQueryLive(ord.liveQuery(liveUUID, dayCase.liveDay, tc.amtSQL, tc.mail))
							}
							resp, ok, miss, err := replayer.MatchForTest(ctx, logger, req, mm, dc)
							if err != nil {
								t.Fatalf("unexpected err: %v", err)
							}
							gotOK := ok && resp != nil
							if gotOK != tc.wantOK {
								t.Fatalf("RED %s/%s/%s/%s/%s: got ok=%v want %v (miss=%s)",
									state, dayCase.name, ord.name, proto, tc.name, gotOK, tc.wantOK, miss)
							}
						})
					}
				}
			}
		}
	}
}
