package replayer_test

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

func TestExactMySQL_DynamicVal_ExecuteAndQuery_AndRefusalOfDifferentValue(t *testing.T) {
	recAt := time.Now().UTC().Add(-24 * time.Hour).Truncate(time.Second)
	liveNow := time.Now().UTC().Truncate(time.Second)
	recTS := recAt.Format("2006-01-02 15:04:05")
	liveTS := liveNow.Format("2006-01-02 15:04:05")

	mkExecMock := func(name, sqlText string, params []mysql.Parameter, okID uint64) *models.Mock {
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
			Kind:    models.MySQL,
			Name:    name,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks", "connID": "c1"},
				MySQLRequests:    []mysql.Request{req},
				MySQLResponses:   []mysql.Response{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Type: "OK"}, Message: &mysql.OKPacket{AffectedRows: okID}}}},
				ReqTimestampMock: recAt,
			},
		}
	}

	mkLiveExec := func(sqlText string, params []mysql.Parameter) mysql.Request {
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
		return req
	}

	mkQueryMock := func(name, sqlText string, okID uint64) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    name,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "mocks", "connID": "c1"},
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sqlText) + 1)}, Type: "COM_QUERY"},
						Message: &mysql.QueryPacket{Command: mysql.COM_QUERY, Query: sqlText},
					},
				}},
				MySQLResponses:   []mysql.Response{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Type: "OK"}, Message: &mysql.OKPacket{AffectedRows: okID}}}},
				ReqTimestampMock: recAt,
			},
		}
	}

	mkLiveQuery := func(sqlText string) mysql.Request {
		return mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sqlText) + 1)}, Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Command: mysql.COM_QUERY, Query: sqlText},
			},
		}
	}

	newExactMM := func(t *testing.T, mocks []*models.Mock) *proxy.MockManager {
		t.Helper()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range mocks {
				mc := m
				if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(mocks, nil, models.BaseTime, recAt.Add(time.Hour))
		mm.SetMocksWithWindow(mocks, nil, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mm.ServeExactTest("t-dv", mm.StagedMocks())
		emptyKS := dynamicval.NewKnownSet()
		emptyKS.Freeze()
		mm.SetInboundOrigin(emptyKS, false)
		return mm
	}

	t.Run("execute_uuid_and_timestamp_served_different_item_refused", func(t *testing.T) {
		const sqlText = "INSERT INTO orders (id, created_at, item) VALUES (?, ?, ?)"
		m := mkExecMock("ord-1", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "6f1c1d2e-3b4a-4c5d-8e6f-1a2b3c4d5e6f"},
			{Type: uint16(mysql.FieldTypeString), Value: recTS},
			{Type: uint16(mysql.FieldTypeString), Value: "book"},
		}, 1)
		mm := newExactMM(t, []*models.Mock{m})
		dctx := &wire.DecodeContext{
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{1: {StatementID: 1, NumParams: 3}},
			StmtIDToQuery:      map[uint32]string{1: sqlText},
		}
		// Really different item next to fresh UUID & timestamp MUST stay refused.
		bad := mkLiveExec(sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "a93e4b2c-7d8e-4f1a-9b2c-3d4e5f6a7b8c"},
			{Type: uint16(mysql.FieldTypeString), Value: liveTS},
			{Type: uint16(mysql.FieldTypeString), Value: "pen"},
		})
		if _, ok, _, _ := replayer.MatchForTest(context.Background(), zap.NewNop(), bad, mm, dctx); ok {
			t.Fatal("EXECUTE with different item='pen' must stay refused")
		}
		// Fresh UUID & timestamp with same item='book' MUST be served.
		good := mkLiveExec(sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "a93e4b2c-7d8e-4f1a-9b2c-3d4e5f6a7b8c"},
			{Type: uint16(mysql.FieldTypeString), Value: liveTS},
			{Type: uint16(mysql.FieldTypeString), Value: "book"},
		})
		resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), good, mm, dctx)
		if err != nil || !ok || resp == nil {
			t.Fatalf("EXECUTE with fresh UUID & timestamp failed: ok=%v err=%v miss=%s", ok, err, miss)
		}
	})

	t.Run("query_uuid_and_timestamp_literals_served_different_item_refused", func(t *testing.T) {
		recSQL := "INSERT INTO orders (id, created_at, item) VALUES ('6f1c1d2e-3b4a-4c5d-8e6f-1a2b3c4d5e6f', '" + recTS + "', 'book')"
		m := mkQueryMock("q-ord-1", recSQL, 1)
		mm := newExactMM(t, []*models.Mock{m})
		dctx := &wire.DecodeContext{}

		badSQL := "INSERT INTO orders (id, created_at, item) VALUES ('a93e4b2c-7d8e-4f1a-9b2c-3d4e5f6a7b8c', '" + liveTS + "', 'pen')"
		if _, ok, _, _ := replayer.MatchForTest(context.Background(), zap.NewNop(), mkLiveQuery(badSQL), mm, dctx); ok {
			t.Fatal("COM_QUERY with different item='pen' must stay refused")
		}

		goodSQL := "INSERT INTO orders (id, created_at, item) VALUES ('a93e4b2c-7d8e-4f1a-9b2c-3d4e5f6a7b8c', '" + liveTS + "', 'book')"
		resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), mkLiveQuery(goodSQL), mm, dctx)
		if err != nil || !ok || resp == nil {
			t.Fatalf("COM_QUERY with fresh UUID & timestamp literals failed: ok=%v err=%v miss=%s", ok, err, miss)
		}
	})

	t.Run("execute_and_query_random_token_and_snowflake_served_different_refused", func(t *testing.T) {
		const sqlText = "INSERT INTO sessions (token, snowflake_id, account_id) VALUES (?, ?, ?)"
		m := mkExecMock("sess-1", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "tok_9f8e7d6c5b4a3210fedcba9876543210"},
			{Type: uint16(mysql.FieldTypeString), Value: "1871234567890123456"},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(42)},
		}, 1)
		mm := newExactMM(t, []*models.Mock{m})
		dctx := &wire.DecodeContext{
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{1: {StatementID: 1, NumParams: 3}},
			StmtIDToQuery:      map[uint32]string{1: sqlText},
		}
		// Changed account_id=99 must stay refused.
		bad := mkLiveExec(sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "tok_1a2b3c4d5e6f708192a3b4c5d6e7f809"},
			{Type: uint16(mysql.FieldTypeString), Value: "1871234567890999888"},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(99)},
		})
		if _, ok, _, _ := replayer.MatchForTest(context.Background(), zap.NewNop(), bad, mm, dctx); ok {
			t.Fatal("EXECUTE with changed account_id=99 must stay refused")
		}
		// Fresh random token + snowflake with same account_id=42 served.
		good := mkLiveExec(sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "tok_1a2b3c4d5e6f708192a3b4c5d6e7f809"},
			{Type: uint16(mysql.FieldTypeString), Value: "1871234567890999888"},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(42)},
		})
		resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), good, mm, dctx)
		if err != nil || !ok || resp == nil {
			t.Fatalf("EXECUTE with fresh random token + snowflake failed: ok=%v err=%v miss=%s", ok, err, miss)
		}
	})

	t.Run("json_param_reordered_keys_and_interior_dynamicval_and_diff_refused", func(t *testing.T) {
		const sqlText = "UPDATE events SET payload = ? WHERE kind = ?"
		recJSON := `{"request_id":"6f1c1d2e-3b4a-4c5d-8e6f-1a2b3c4d5e6f","created_at":"` + recTS + `","kind":"checkout"}`
		m := mkExecMock("ev-1", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: recJSON},
			{Type: uint16(mysql.FieldTypeString), Value: "checkout"},
		}, 1)
		mm := newExactMM(t, []*models.Mock{m})
		dctx := &wire.DecodeContext{
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{1: {StatementID: 1, NumParams: 2}},
			StmtIDToQuery:      map[uint32]string{1: sqlText},
		}
		// Changed non-dynamic JSON field "kind":"refund" must stay refused.
		badJSON := `{"kind":"refund","created_at":"` + liveTS + `","request_id":"a93e4b2c-7d8e-4f1a-9b2c-3d4e5f6a7b8c"}`
		bad := mkLiveExec(sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: badJSON},
			{Type: uint16(mysql.FieldTypeString), Value: "checkout"},
		})
		if _, ok, _, _ := replayer.MatchForTest(context.Background(), zap.NewNop(), bad, mm, dctx); ok {
			t.Fatal("EXECUTE with changed JSON field kind='refund' must stay refused")
		}
		// Reordered keys + fresh UUID & timestamp inside JSON served.
		goodJSON := `{"kind":"checkout","created_at":"` + liveTS + `","request_id":"a93e4b2c-7d8e-4f1a-9b2c-3d4e5f6a7b8c"}`
		good := mkLiveExec(sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: goodJSON},
			{Type: uint16(mysql.FieldTypeString), Value: "checkout"},
		})
		resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), good, mm, dctx)
		if err != nil || !ok || resp == nil {
			t.Fatalf("EXECUTE with reordered JSON + interior dynamicval failed: ok=%v err=%v miss=%s", ok, err, miss)
		}
	})

	t.Run("inbound_known_uuid_refused_by_origin_rule1", func(t *testing.T) {
		const sqlText = "SELECT id FROM orders WHERE id = ?"
		recUUID := "6f1c1d2e-3b4a-4c5d-8e6f-1a2b3c4d5e6f"
		liveUUID := "a93e4b2c-7d8e-4f1a-9b2c-3d4e5f6a7b8c"
		m := mkExecMock("ord-in-1", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: recUUID},
		}, 1)
		mm := newExactMM(t, []*models.Mock{m})
		// The live UUID came from the inbound test HTTP request -> known value!
		ks := dynamicval.NewKnownSet()
		ks.AddInbound(liveUUID)
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		dctx := &wire.DecodeContext{
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{1: {StatementID: 1, NumParams: 1}},
			StmtIDToQuery:      map[uint32]string{1: sqlText},
		}
		live := mkLiveExec(sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: liveUUID},
		})
		if _, ok, _, _ := replayer.MatchForTest(context.Background(), zap.NewNop(), live, mm, dctx); ok {
			t.Fatal("UUID originating from inbound test request must be refused by dynamicval Rule 1")
		}
	})

	t.Run("lookalike_two_unclear_fits_served_in_recorded_order", func(t *testing.T) {
		const sqlText = "INSERT INTO orders (id, hash_sig) VALUES (?, ?)"
		m1 := mkExecMock("ord-amb-1", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "order-fixed"},
			{Type: uint16(mysql.FieldTypeString), Value: "$2b$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy"},
		}, 1)
		m2 := mkExecMock("ord-amb-2", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "order-fixed"},
			{Type: uint16(mysql.FieldTypeString), Value: "$2b$10$EixZaYVK1fsbw1ZfbX3OXePaWxn96p36WQoeG6Lruj3vjPGga31lW"},
		}, 2)
		mm := newExactMM(t, []*models.Mock{m1, m2})
		dctx := &wire.DecodeContext{
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{1: {StatementID: 1, NumParams: 2}},
			StmtIDToQuery:      map[uint32]string{1: sqlText},
		}
		live1 := mkLiveExec(sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "order-fixed"},
			{Type: uint16(mysql.FieldTypeString), Value: "$2b$10$7EqJtq98hPqEX7fNZaFWoOhi5E4kM5xG8Y8p8Y8p8Y8p8Y8p8Y8pK"},
		})
		resp1, ok1, miss1, err1 := replayer.MatchForTest(context.Background(), zap.NewNop(), live1, mm, dctx)
		if err1 != nil || !ok1 || resp1 == nil {
			t.Fatalf("call 1 look-alike VerdictUnclear EXECUTE: want SERVED, got ok=%v resp=%v err=%v miss=%s", ok1, resp1, err1, miss1)
		}
		if okPkt, _ := resp1.Message.(*mysql.OKPacket); okPkt == nil || okPkt.AffectedRows != 1 {
			t.Fatalf("call 1 look-alike VerdictUnclear EXECUTE: got rows=%v, want 1", okPkt)
		}
		live2 := mkLiveExec(sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "order-fixed"},
			{Type: uint16(mysql.FieldTypeString), Value: "$2b$10$8FrKur09iQrFY8gOabGXpPij6F5lN6yH9Z9q9Z9q9Z9q9Z9q9Z9qL"},
		})
		resp2, ok2, miss2, err2 := replayer.MatchForTest(context.Background(), zap.NewNop(), live2, mm, dctx)
		if err2 != nil || !ok2 || resp2 == nil {
			t.Fatalf("call 2 look-alike VerdictUnclear EXECUTE: want SERVED, got ok=%v resp=%v err=%v miss=%s", ok2, resp2, err2, miss2)
		}
		if okPkt, _ := resp2.Message.(*mysql.OKPacket); okPkt == nil || okPkt.AffectedRows != 2 {
			t.Fatalf("call 2 look-alike VerdictUnclear EXECUTE: got rows=%v, want 2", okPkt)
		}
	})
}
