package replayer_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func mkGapPreparedWriteMock(name, sqlText string, params []mysql.Parameter, lastID uint64, ts time.Time) *models.Mock {
	req := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 32}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status:            0x17,
				StatementID:       1,
				IterationCount:    1,
				NewParamsBindFlag: 1,
				ParameterCount:    len(params),
				Parameters:        params,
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
				"type":     "config",
				"database": "shop",
			},
			MySQLRequests: []mysql.Request{req},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 7}, Type: "OK"},
					Message: &mysql.OKPacket{AffectedRows: 1, LastInsertID: lastID},
				},
			}},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}
}

func mkGapPreparedWriteLive(sqlText string, params []mysql.Parameter) (mysql.Request, *wire.DecodeContext) {
	req := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 32}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status:            0x17,
				StatementID:       1,
				IterationCount:    1,
				NewParamsBindFlag: 1,
				ParameterCount:    len(params),
				Parameters:        params,
			},
		},
	}
	dc := &wire.DecodeContext{
		Database:      "shop",
		StmtIDToQuery: map[uint32]string{1: sqlText},
		PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{
			1: {
				StatementID: 1,
				NumParams:   uint16(len(params)),
			},
		},
	}
	return req, dc
}

// TestMySQL_OutsideWriteOncePerGap verifies the MySQL R2 gap-repeat contract:
//   - A start write (prepared COM_STMT_EXECUTE or plain-text COM_QUERY, with
//     or without a clock timestamp) recorded once at app start answers once at
//     start (2nd at start refused), then answers AT MOST ONCE per gap after
//     each test boundary (1st in gap answered, 2nd in the SAME gap refused).
//   - In one gap: (w1, then w2) answers w1 and refuses w2; (w2, then w1)
//     refuses w2 WITHOUT consuming the gap allowance and still answers w1,
//     then refuses a second w1 in that same gap.
//   - Renamed worker (w1 recorded, w2 throughout) answers once at start and
//     once per gap for w2 (2nd w2 in the same gap refused, w3 refused).
func TestMySQL_OutsideWriteOncePerGap(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	newTestRead := func() *models.Mock {
		t1 := mkAutoLearnQueryMock("t1-read", "SELECT 1", 1, base.Add(10*time.Second))
		t1.Spec.Metadata["database"] = "shop"
		t1.TestModeInfo.Lifetime = models.LifetimePerTest
		return t1
	}

	setupMgr := func(t *testing.T, startMock, t1 *models.Mock) *proxy.MockManager {
		t.Helper()
		t.Setenv(provenswitch.Env, "1")
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SeedRecordedWindows([]models.TestWindow{
			{Start: base.Add(8 * time.Second), End: base.Add(12 * time.Second)},
		})
		mm.SetMocksWithWindow(nil, []*models.Mock{startMock, t1}, models.BaseTime, base.Add(time.Minute))
		mm.ServeExactPool(models.PoolKeyNone, []string{startMock.Name})
		return mm
	}

	t.Run("prepared_twicegap_and_hbtwicegap", func(t *testing.T) {
		for _, withClock := range []bool{false, true} {
			name := "plain_params"
			sqlText := "INSERT INTO job_log (worker_id) VALUES (?)"
			recParams := []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "w1"}}
			if withClock {
				name = "with_clock_param"
				sqlText = "INSERT INTO job_log (worker_id, seen_at) VALUES (?, ?)"
				recParams = []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "w1"},
					{Type: uint16(mysql.FieldTypeString), Value: "2026-12-25 10:00:00"},
				}
			}
			t.Run(name, func(t *testing.T) {
				startMock := mkGapPreparedWriteMock("prep-start", sqlText, recParams, 501, base.Add(-24*time.Hour))
				t1 := newTestRead()
				mm := setupMgr(t, startMock, t1)

				makeCall := func(worker, ts string) (mysql.Request, *wire.DecodeContext) {
					params := []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: worker}}
					if withClock {
						params = append(params, mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: ts})
					}
					return mkGapPreparedWriteLive(sqlText, params)
				}

				// App start: 1st answered, 2nd refused.
				r1, dc1 := makeCall("w1", "2026-12-26 10:00:01")
				if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), r1, mm, dc1); err != nil || !ok || resp.Message.(*mysql.OKPacket).LastInsertID != 501 {
					t.Fatalf("start 1st: want 501, got ok=%v err=%v miss=%s", ok, err, miss)
				}
				r2, dc2 := makeCall("w1", "2026-12-26 10:00:02")
				if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), r2, mm, dc2); err != nil || ok {
					t.Fatalf("start 2nd (one more than recorded) must be refused, got ok=%v err=%v", ok, err)
				}

				// Gaps 1..3: 1st answered, 2nd in SAME gap refused.
				for gap := 1; gap <= 3; gap++ {
					mm.ServeExactTest(fmt.Sprintf("T%d", gap), []*models.Mock{t1})
					mm.ServeExactPool(models.PoolKeyNone, []string{startMock.Name})

					rg1, dcg1 := makeCall("w1", fmt.Sprintf("2026-12-26 10:0%d:10", gap))
					if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), rg1, mm, dcg1); err != nil || !ok || resp.Message.(*mysql.OKPacket).LastInsertID != 501 {
						t.Fatalf("gap %d 1st call: want 501, got ok=%v err=%v miss=%s", gap, ok, err, miss)
					}
					rg2, dcg2 := makeCall("w1", fmt.Sprintf("2026-12-26 10:0%d:11", gap))
					if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), rg2, mm, dcg2); err != nil || ok {
						t.Fatalf("gap %d 2nd call in SAME gap must be refused (once per gap), got ok=%v err=%v", gap, ok, err)
					}
				}
			})
		}
	})

	t.Run("plain_text_once_per_gap_and_w1_w2_both_orders", func(t *testing.T) {
		startMock := mkAutoLearnQueryMock("plain-start", "INSERT INTO job_log (worker_id) VALUES ('w1')", 1, base.Add(1*time.Second))
		startMock.Spec.Metadata["database"] = "shop"
		startMock.TestModeInfo.Lifetime = models.LifetimeSession
		startMock.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).LastInsertID = 701
		t1 := newTestRead()
		mm := setupMgr(t, startMock, t1)

		reqW1, dcW1 := mkAutoLearnQueryLive("INSERT INTO job_log (worker_id) VALUES ('w1')")
		dcW1.Database = "shop"
		reqW2, dcW2 := mkAutoLearnQueryLive("INSERT INTO job_log (worker_id) VALUES ('w2')")
		dcW2.Database = "shop"

		// App start: w1 takes the start write; 2nd at start refused.
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqW1, mm, dcW1); err != nil || !ok || resp.Message.(*mysql.OKPacket).LastInsertID != 701 {
			t.Fatalf("start w1: want 701, got ok=%v err=%v miss=%s", ok, err, miss)
		}
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqW1, mm, dcW1); err != nil || ok {
			t.Fatalf("start 2nd w1 must be refused, got ok=%v err=%v", ok, err)
		}

		// Gap 1 (w1, then w2, then w1): w1 answered, w2 refused, 2nd w1 refused.
		mm.ServeExactTest("T1", []*models.Mock{t1})
		mm.ServeExactPool(models.PoolKeyNone, []string{startMock.Name})
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqW1, mm, dcW1); err != nil || !ok || resp.Message.(*mysql.OKPacket).LastInsertID != 701 {
			t.Fatalf("gap 1 w1 (first): want 701, got ok=%v err=%v miss=%s", ok, err, miss)
		}
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqW2, mm, dcW2); err != nil || ok {
			t.Fatalf("gap 1 w2 (after w1) must be refused, got ok=%v err=%v", ok, err)
		}
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqW1, mm, dcW1); err != nil || ok {
			t.Fatalf("gap 1 2nd w1 must be refused (once per gap), got ok=%v err=%v", ok, err)
		}

		// Gap 2 (w2, then w1, then w1): refused w2 must NOT use up the gap allowance;
		// w1 must still answer once, then 2nd w1 refused.
		mm.ServeExactTest("T2", []*models.Mock{t1})
		mm.ServeExactPool(models.PoolKeyNone, []string{startMock.Name})
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqW2, mm, dcW2); err != nil || ok {
			t.Fatalf("gap 2 w2 (first) must be refused, got ok=%v err=%v", ok, err)
		}
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqW1, mm, dcW1); err != nil || !ok || resp.Message.(*mysql.OKPacket).LastInsertID != 701 {
			t.Fatalf("gap 2 w1 (after refused w2) must STILL answer (refused w2 must not consume allowance), got ok=%v err=%v miss=%s", ok, err, miss)
		}
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqW1, mm, dcW1); err != nil || ok {
			t.Fatalf("gap 2 2nd w1 must be refused (once per gap), got ok=%v err=%v", ok, err)
		}
	})

	t.Run("prepared_w2_then_w1_refused_w2_does_not_burn_allowance", func(t *testing.T) {
		sqlText := "INSERT INTO job_log (worker_id) VALUES (?)"
		startMock := mkGapPreparedWriteMock("prep-w1", sqlText, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "w1"}}, 801, base.Add(1*time.Second))
		t1 := newTestRead()
		mm := setupMgr(t, startMock, t1)

		reqW1, dcW1 := mkGapPreparedWriteLive(sqlText, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "w1"}})
		reqW2, dcW2 := mkGapPreparedWriteLive(sqlText, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "w2"}})

		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqW1, mm, dcW1); err != nil || !ok || resp.Message.(*mysql.OKPacket).LastInsertID != 801 {
			t.Fatalf("start w1: want 801, got ok=%v err=%v miss=%s", ok, err, miss)
		}

		mm.ServeExactTest("T1", []*models.Mock{t1})
		mm.ServeExactPool(models.PoolKeyNone, []string{startMock.Name})
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqW2, mm, dcW2); err != nil || ok {
			t.Fatalf("gap 1 w2 (before w1) must be refused, got ok=%v err=%v", ok, err)
		}
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqW1, mm, dcW1); err != nil || !ok || resp.Message.(*mysql.OKPacket).LastInsertID != 801 {
			t.Fatalf("gap 1 w1 (after refused w2) must still answer, got ok=%v err=%v miss=%s", ok, err, miss)
		}
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqW1, mm, dcW1); err != nil || ok {
			t.Fatalf("gap 1 2nd w1 must be refused, got ok=%v err=%v", ok, err)
		}
	})

	t.Run("renamed_worker_once_per_gap", func(t *testing.T) {
		sqlText := "INSERT INTO job_log (worker_id, seen_at) VALUES (?, ?)"
		startMock := mkGapPreparedWriteMock("prep-renamed", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "w1"},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-25 10:00:00"},
		}, 901, base.Add(-24*time.Hour))
		t1 := newTestRead()
		mm := setupMgr(t, startMock, t1)

		makeCall := func(worker, ts string) (mysql.Request, *wire.DecodeContext) {
			return mkGapPreparedWriteLive(sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: worker},
				{Type: uint16(mysql.FieldTypeString), Value: ts},
			})
		}

		// Renamed worker w2 takes the start write; 2nd w2 at start refused.
		rs1, dcs1 := makeCall("w2", "2026-12-26 10:00:01")
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), rs1, mm, dcs1); err != nil || !ok || resp.Message.(*mysql.OKPacket).LastInsertID != 901 {
			t.Fatalf("start w2: want 901, got ok=%v err=%v miss=%s", ok, err, miss)
		}
		rs2, dcs2 := makeCall("w2", "2026-12-26 10:00:02")
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), rs2, mm, dcs2); err != nil || ok {
			t.Fatalf("start 2nd w2 must be refused, got ok=%v err=%v", ok, err)
		}

		// Gaps 1..2: w3 refused without burning allowance, 1st w2 answered, 2nd w2 refused.
		for gap := 1; gap <= 2; gap++ {
			mm.ServeExactTest(fmt.Sprintf("T%d", gap), []*models.Mock{t1})
			mm.ServeExactPool(models.PoolKeyNone, []string{startMock.Name})

			rOther, dcOther := makeCall("w3", fmt.Sprintf("2026-12-26 10:0%d:05", gap))
			if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), rOther, mm, dcOther); err != nil || ok {
				t.Fatalf("gap %d w3 must be refused, got ok=%v err=%v", gap, ok, err)
			}
			rg1, dcg1 := makeCall("w2", fmt.Sprintf("2026-12-26 10:0%d:10", gap))
			if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), rg1, mm, dcg1); err != nil || !ok || resp.Message.(*mysql.OKPacket).LastInsertID != 901 {
				t.Fatalf("gap %d 1st w2: want 901, got ok=%v err=%v miss=%s", gap, ok, err, miss)
			}
			rg2, dcg2 := makeCall("w2", fmt.Sprintf("2026-12-26 10:0%d:11", gap))
			if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), rg2, mm, dcg2); err != nil || ok {
				t.Fatalf("gap %d 2nd w2 in SAME gap must be refused, got ok=%v err=%v", gap, ok, err)
			}
		}
	})
}
