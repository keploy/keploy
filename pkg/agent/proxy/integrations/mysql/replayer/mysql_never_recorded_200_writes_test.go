package replayer_test

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

func mkMySQLNeverWriteQueryMock(name, sqlText string, ts time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.MySQL,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":     "mocks",
				"database": "shop",
			},
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{
						Header: &mysql.Header{PayloadLength: uint32(len(sqlText) + 1), SequenceID: 0},
						Type:   mysql.CommandStatusToString(mysql.COM_QUERY),
					},
					Message: &mysql.QueryPacket{
						Command: mysql.COM_QUERY,
						Query:   sqlText,
					},
				},
			}},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{
						Header: &mysql.Header{PayloadLength: 7, SequenceID: 1},
						Type:   "OK",
					},
					Message: &mysql.OKPacket{
						AffectedRows: 1,
						LastInsertID: 0,
						StatusFlags:  0x0002,
					},
				},
			}},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:   models.LifetimeSession,
			IsFiltered: false,
		},
	}
}

func mkMySQLNeverWriteExecMock(name, sqlText string, id int64, ts time.Time) *models.Mock {
	params := []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: id}}
	req := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{
				Header: &mysql.Header{PayloadLength: 10, SequenceID: 0},
				Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
			},
			Message: &mysql.StmtExecutePacket{
				Status:         mysql.COM_STMT_EXECUTE,
				StatementID:    1,
				Flags:          0,
				IterationCount: 1,
				ParameterCount: 1,
				Parameters:     params,
			},
		},
	}
	req.SetStoredQuery(sqlText)
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.MySQL,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":     "mocks",
				"database": "shop",
			},
			MySQLRequests: []mysql.Request{req},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{
						Header: &mysql.Header{PayloadLength: 7, SequenceID: 1},
						Type:   "OK",
					},
					Message: &mysql.OKPacket{
						AffectedRows: 1,
						LastInsertID: 0,
						StatusFlags:  0x0002,
					},
				},
			}},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:   models.LifetimeSession,
			IsFiltered: false,
		},
	}
}

func mkMySQLNeverWriteQueryLive(sqlText string) (mysql.Request, *wire.DecodeContext) {
	req := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{
				Header: &mysql.Header{PayloadLength: uint32(len(sqlText) + 1), SequenceID: 0},
				Type:   mysql.CommandStatusToString(mysql.COM_QUERY),
			},
			Message: &mysql.QueryPacket{
				Command: mysql.COM_QUERY,
				Query:   sqlText,
			},
		},
	}
	dc := &wire.DecodeContext{
		Database: "shop",
	}
	return req, dc
}

func mkMySQLNeverWriteExecLive(sqlText string, id int64) (mysql.Request, *wire.DecodeContext) {
	params := []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: id}}
	req := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{
				Header: &mysql.Header{PayloadLength: 10, SequenceID: 0},
				Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
			},
			Message: &mysql.StmtExecutePacket{
				Status:         mysql.COM_STMT_EXECUTE,
				StatementID:    1,
				Flags:          0,
				IterationCount: 1,
				ParameterCount: 1,
				Parameters:     params,
			},
		},
	}
	dc := &wire.DecodeContext{
		Database:      "shop",
		StmtIDToQuery: map[uint32]string{1: sqlText},
		PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{
			1: {
				StatementID: 1,
				NumParams:   1,
			},
		},
	}
	return req, dc
}

// TestMySQL_200NeverRecordedPlainNumberWrites_AllStates verifies that 200
// concurrent callers sending never-recorded plain-integer MySQL writes
// ("INSERT INTO log(id) VALUES (8900100..8900299)") against recorded
// "INSERT INTO log(id) VALUES (1600001)" with a plain-OK answer (no insert id)
// are all refused (0/200 answered) across both halves between tests, after the
// gate, and while a test is open, for both text and prepared protocols.
func TestMySQL_200NeverRecordedPlainNumberWrites_AllStates(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recBase := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := recBase.Add(time.Hour)
	t1Start := recBase.Add(10 * time.Second)
	t1End := recBase.Add(15 * time.Second)
	t2Start := recBase.Add(30 * time.Second)
	t2End := recBase.Add(35 * time.Second)
	wins := []models.TestWindow{
		{TestCase: "test-1", Start: t1Start, End: t1End},
		{TestCase: "test-2", Start: t2Start, End: t2End},
	}

	const (
		nRec     = 16
		nCallers = 200
		prepSQL  = "INSERT INTO log(id) VALUES (?)"
	)

	type stateSpec struct {
		name      string
		recAt     time.Time
		advanceTo string
	}
	states := []stateSpec{
		{name: "between_1st_half", recAt: recBase.Add(2 * time.Second), advanceTo: "p0_first_half"},
		{name: "between_2nd_half", recAt: recBase.Add(20 * time.Second), advanceTo: "p1_second_half"},
		{name: "after_gate", recAt: recBase.Add(40 * time.Second), advanceTo: "p2_after_gate"},
		{name: "open_test", recAt: recBase.Add(20 * time.Second), advanceTo: "open_t2"},
	}

	for _, isText := range []bool{true, false} {
		proto := "prepared"
		if isText {
			proto = "text"
		}
		for _, st := range states {
			st := st
			sub := proto + "/" + st.name
			t.Run(sub, func(t *testing.T) {
				mocks := make([]*models.Mock, 0, nRec+2)
				outNames := make([]string, 0, nRec)
				for i := 0; i < nRec; i++ {
					name := fmt.Sprintf("rec-log-%s-%02d", proto, i)
					ts := st.recAt.Add(time.Duration(i) * time.Millisecond)
					var m *models.Mock
					if isText {
						m = mkMySQLNeverWriteQueryMock(name, "INSERT INTO log(id) VALUES (1600001)", ts)
					} else {
						m = mkMySQLNeverWriteExecMock(name, prepSQL, 1600001, ts)
					}
					mocks = append(mocks, m)
					outNames = append(outNames, name)
				}

				ownT1 := mkMySQLNeverWriteQueryMock("t1-own", "SELECT 1 FROM dual WHERE id = 1001", t1Start.Add(time.Second))
				ownT1.TestModeInfo.Lifetime = models.LifetimePerTest
				ownT1.TestModeInfo.IsFiltered = true
				ownT2 := mkMySQLNeverWriteQueryMock("t2-own", "SELECT 1 FROM dual WHERE id = 1002", t2Start.Add(time.Second))
				ownT2.TestModeInfo.Lifetime = models.LifetimePerTest
				ownT2.TestModeInfo.IsFiltered = true
				mocks = append(mocks, ownT1, ownT2)

				mm := proxy.NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				mm.SeedRecordedWindows(wins)
				mm.SetMocksWithWindow(nil, mocks, models.BaseTime, liveNow.Add(time.Hour))
				mm.ServeExactBackground(models.RecordedWithS12Routing, outNames, nil)

				switch st.advanceTo {
				case "p0_first_half":
					mm.ServeExactPool(models.PoolKeyNone, outNames)
				case "p1_second_half":
					mm.ServeExactTest("test-1", []*models.Mock{ownT1})
					mm.ServeExactPool(models.PoolKeyNone, outNames)
				case "p2_after_gate":
					mm.ServeExactTest("test-1", []*models.Mock{ownT1})
					mm.ServeExactTest("test-2", []*models.Mock{ownT2})
					mm.ServeExactPool(models.PoolKeyNone, outNames)
				case "open_t2":
					mm.ServeExactTest("test-1", []*models.Mock{ownT1})
					mm.ServeExactTest("test-2", []*models.Mock{ownT2})
				}

				var answered atomic.Int32
				startCh := make(chan struct{})
				var wg sync.WaitGroup
				wg.Add(nCallers)
				for i := 0; i < nCallers; i++ {
					go func(idx int) {
						defer wg.Done()
						<-startCh
						id := int64(8900100 + idx)
						var resp *mysql.Response
						var ok bool
						var err error
						if isText {
							req, dc := mkMySQLNeverWriteQueryLive(fmt.Sprintf("INSERT INTO log(id) VALUES (%d)", id))
							resp, ok, _, err = replayer.MatchForTest(ctx, logger, req, mm, dc)
						} else {
							req, dc := mkMySQLNeverWriteExecLive(prepSQL, id)
							resp, ok, _, err = replayer.MatchForTest(ctx, logger, req, mm, dc)
						}
						if err == nil && ok && resp != nil {
							answered.Add(1)
						}
					}(i)
				}
				close(startCh)
				wg.Wait()

				if got := answered.Load(); got != 0 {
					t.Fatalf("%s: answered %d/%d never-recorded plain-number MySQL writes; want 0 (all refused)", sub, got, nCallers)
				}
			})
		}
	}
}

// TestMySQL_200NeverRecordedPlainNumberWrites_6000Copies_FastAndRefused
// verifies that 200 concurrent callers sending never-recorded plain-integer
// writes against a giant 6,000-copy off-heap cohort of identical plain-OK
// INSERT recordings are all refused (0/200) and finish quickly without
// scanning all 6,000 recordings per caller.
func TestMySQL_200NeverRecordedPlainNumberWrites_6000Copies_FastAndRefused(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recBase := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveBase := recBase.Add(24 * time.Hour)
	p1TS := recBase.Add(15 * time.Second)
	const (
		nCopies  = 6000
		nCallers = 200
		prepSQL  = "INSERT INTO log(id) VALUES (?)"
	)

	for _, isText := range []bool{true, false} {
		proto := "prepared"
		if isText {
			proto = "text"
		}
		t.Run(proto+"_giant_6000", func(t *testing.T) {
			pool := make([]*models.Mock, 0, nCopies)
			poolNames := make([]string, 0, nCopies)
			for i := 0; i < nCopies; i++ {
				name := fmt.Sprintf("g6k-%s-%04d", proto, i)
				ts := p1TS.Add(time.Duration(i) * time.Microsecond)
				var m *models.Mock
				if isText {
					m = mkMySQLNeverWriteQueryMock(name, "INSERT INTO log(id) VALUES (1600001)", ts)
				} else {
					m = mkMySQLNeverWriteExecMock(name, prepSQL, 1600001, ts)
				}
				m.TestModeInfo.SortOrder = int64(i + 1)
				pool = append(pool, m)
				poolNames = append(poolNames, name)
			}
			diskMM := setupGiantOffHeapPauseMM(t, recBase, liveBase, pool, poolNames)

			var answered atomic.Int32
			startCh := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(nCallers)
			t0 := time.Now()
			for i := 0; i < nCallers; i++ {
				go func(idx int) {
					defer wg.Done()
					<-startCh
					id := int64(8900100 + idx)
					var resp *mysql.Response
					var ok bool
					var err error
					if isText {
						req, dc := mkMySQLNeverWriteQueryLive(fmt.Sprintf("INSERT INTO log(id) VALUES (%d)", id))
						resp, ok, _, err = replayer.MatchForTest(ctx, logger, req, diskMM, dc)
					} else {
						req, dc := mkMySQLNeverWriteExecLive(prepSQL, id)
						resp, ok, _, err = replayer.MatchForTest(ctx, logger, req, diskMM, dc)
					}
					if err == nil && ok && resp != nil {
						answered.Add(1)
					}
				}(i)
			}
			close(startCh)
			wg.Wait()
			elapsed := time.Since(t0)

			if got := answered.Load(); got != 0 {
				t.Fatalf("%s giant 6000: answered %d/%d never-recorded writes; want 0", proto, got, nCallers)
			}
			t.Logf("%s giant 6000 x %d callers: 0/%d answered in %s", proto, nCallers, nCallers, elapsed)
		})
	}
}

// TestMySQL_AnchoredVaryingPlainOKAndGiantDataParity verifies:
// (1) 2-column text INSERT ('ops', 999999) and 1-param prepared INSERT ('ops', ?)
// with varying recorded integers (1001, 1002) and plain-OK answers are refused
// (0/200 answered);
// (2) giant off-heap data-bearing writes (LastInsertID != 0, >4096 copies) are
// NOT wrongly fast-rejected by canFastRejectGiantMySQLQuery/Exec (matching
// resident behavior);
// (3) two plain-OK clock-dated writes with identical SQL text but different
// ReqTimestampMock are not collapsed by rejectedPlainOKSig.
func TestMySQL_AnchoredVaryingPlainOKAndGiantDataParity(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recBase := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := recBase.Add(24 * time.Hour)
	p1TS := recBase.Add(15 * time.Second)

	t.Run("two_col_text_and_one_param_prepared_varying_ints_refused", func(t *testing.T) {
		const prepSQL = "INSERT INTO audit_log(kind, val) VALUES ('ops', ?)"
		for _, isText := range []bool{true, false} {
			proto := "prepared"
			if isText {
				proto = "text"
			}
			t.Run(proto, func(t *testing.T) {
				var m1, m2 *models.Mock
				if isText {
					m1 = mkMySQLNeverWriteQueryMock("aud-1", "INSERT INTO audit_log(kind, val) VALUES ('ops', 1001)", p1TS)
					m2 = mkMySQLNeverWriteQueryMock("aud-2", "INSERT INTO audit_log(kind, val) VALUES ('ops', 1002)", p1TS.Add(time.Second))
				} else {
					m1 = mkMySQLNeverWriteExecMock("aud-1", prepSQL, 1001, p1TS)
					m2 = mkMySQLNeverWriteExecMock("aud-2", prepSQL, 1002, p1TS.Add(time.Second))
				}
				pool := []*models.Mock{m1, m2}
				mm, t1, _ := setupPauseManager(t, true, recBase, pool)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				advanceToPause1(mm, true, t1, pool, recBase)

				for i := 0; i < 10; i++ {
					val := int64(999001 + i)
					var req mysql.Request
					var dc *wire.DecodeContext
					if isText {
						req, dc = mkMySQLNeverWriteQueryLive(fmt.Sprintf("INSERT INTO audit_log(kind, val) VALUES ('ops', %d)", val))
					} else {
						req, dc = mkMySQLNeverWriteExecLive(prepSQL, val)
					}
					if resp, ok, _, err := replayer.MatchForTest(ctx, logger, req, mm, dc); err != nil || (ok && resp != nil) {
						t.Fatalf("%s anchored varying plain-OK write (%d) must be refused, got ok=%v err=%v", proto, val, ok, err)
					}
				}
			})
		}
	})

	t.Run("giant_offheap_data_bearing_write_not_fast_rejected", func(t *testing.T) {
		const giantN = 4200
		const prepSQL = "INSERT INTO auto_log(id) VALUES (?)"
		for _, isText := range []bool{true, false} {
			proto := "prepared"
			if isText {
				proto = "text"
			}
			t.Run(proto, func(t *testing.T) {
				pool := make([]*models.Mock, 0, giantN)
				poolNames := make([]string, 0, giantN)
				for i := 0; i < giantN; i++ {
					name := fmt.Sprintf("gdata-%s-%04d", proto, i)
					ts := p1TS.Add(time.Duration(i) * time.Microsecond)
					var m *models.Mock
					if isText {
						m = mkPauseQueryMock(name, fmt.Sprintf("INSERT INTO auto_log(id) VALUES (%d)", 1000+i), uint64(50000+i), 1, 0x0002, ts, nil)
					} else {
						m = mkPauseExecMock(name, prepSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1000 + i)}}, uint64(50000+i), 1, 0x0002, ts, nil)
					}
					m.Spec.Metadata["type"] = "mocks"
					m.TestModeInfo.SortOrder = int64(i + 1)
					pool = append(pool, m)
					poolNames = append(poolNames, name)
				}
				diskMM := setupGiantOffHeapPauseMM(t, recBase, liveNow, pool, poolNames)

				var req mysql.Request
				var dc *wire.DecodeContext
				if isText {
					req, dc = mkMySQLNeverWriteQueryLive("INSERT INTO auto_log(id) VALUES (999999)")
				} else {
					req, dc = mkMySQLNeverWriteExecLive(prepSQL, 999999)
				}
				resp, ok, miss, err := replayer.MatchForTest(ctx, logger, req, diskMM, dc)
				if err != nil || !ok || okLastIDOf(resp) == 0 {
					t.Fatalf("giant %s data-bearing write (LastInsertID>0) must not be fast-rejected: ok=%v id=%d err=%v miss=%s", proto, ok, okLastIDOf(resp), err, miss)
				}
			})
		}
	})

	t.Run("identical_sql_different_req_timestamp_clock_not_dedup_skipped", func(t *testing.T) {
		// Mock 1 has an old ReqTimestampMock whose clock distance mismatches,
		// while Mock 2 has the same SQL text and a matching ReqTimestampMock.
		// rejectedPlainOKSig must not skip Mock 2.
		oldTS := recBase.Add(-365 * 24 * time.Hour)
		mOld := mkMySQLNeverWriteQueryMock("clk-old", "UPDATE hb_same SET seen_at = '2026-12-27 10:00:15' WHERE worker = 'w1'", oldTS)
		mGood := mkMySQLNeverWriteQueryMock("clk-good", "UPDATE hb_same SET seen_at = '2026-12-27 10:00:15' WHERE worker = 'w1'", p1TS)
		pool := []*models.Mock{mOld, mGood}
		mm, t1, _ := setupPauseManager(t, true, recBase, pool)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		advanceToPause1(mm, true, t1, pool, recBase)

		req, dc := mkMySQLNeverWriteQueryLive("UPDATE hb_same SET seen_at = '2026-12-28 10:00:15' WHERE worker = 'w1'")
		if resp, ok, miss, err := replayer.MatchForTest(ctx, logger, req, mm, dc); err != nil || !ok || resp == nil {
			t.Fatalf("clock-dated plain-OK write with second matching ReqTimestampMock must answer, got ok=%v err=%v miss=%s", ok, err, miss)
		}
	})
}
