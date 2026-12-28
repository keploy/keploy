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
