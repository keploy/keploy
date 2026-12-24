package replayer

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

func newExactJSONTestDb(mocks []*models.Mock, base time.Time) *exactMatchingOnlyMySQLDb {
	for _, m := range mocks {
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.TestModeInfo.IsFiltered = true
	}
	return &exactMatchingOnlyMySQLDb{
		fakeMockDb: &fakeMockDb{
			perTest:  mocks,
			winStart: base.Add(-time.Second),
			winEnd:   base.Add(10 * time.Second),
		},
		exactMatching: true,
		deleteReturns: true,
		updateReturns: true,
	}
}

func TestSameJSONStringValue_KeyOrderArrayOrderAndPrecision(t *testing.T) {
	cases := []struct {
		name string
		rec  string
		live string
		want bool
	}{
		{"reordered_object_keys", `{"a":1,"b":{"x":"hi","y":[1,2]}}`, `{"b":{"y":[1,2],"x":"hi"},"a":1.0}`, true},
		{"array_order_matters", `{"arr":[1,2]}`, `{"arr":[2,1]}`, false},
		{"value_diff_refused", `{"a":1,"b":2}`, `{"b":3,"a":1}`, false},
		{"type_diff_refused", `{"a":"1"}`, `{"a":1}`, false},
		{"plain_scalar_strings_not_json", `"1"`, `"1.0"`, false},
		{"large_int64_precision", `{"id":9007199254740993}`, `{"id":9007199254740992}`, false},
		{"trailing_garbage_refused", `{"a":1}`, `{"a":1} trailing`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sameJSONStringValue(tc.rec, tc.live); got != tc.want {
				t.Fatalf("sameJSONStringValue(%q, %q) = %v, want %v", tc.rec, tc.live, got, tc.want)
			}
		})
	}
}

func TestExactExecuteAndQuery_JSONKeyOrderUniqueFitAndAmbiguityRefused(t *testing.T) {
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	mkExecMock := func(name, sqlText, jsonParam string, id int64, okID uint64) *models.Mock {
		req := mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 10}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					StatementID: 1,
					Parameters: []mysql.Parameter{
						{Type: 0xfd, Value: jsonParam},
						{Type: 0x08, Value: id},
					},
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
				ReqTimestampMock: base,
			},
		}
	}

	mkLiveExec := func(sqlText, jsonParam string, id int64) mysql.Request {
		req := mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 10}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					StatementID: 1,
					Parameters: []mysql.Parameter{
						{Type: 0xfd, Value: jsonParam},
						{Type: 0x08, Value: id},
					},
				},
			},
		}
		req.SetStoredQuery(sqlText)
		return req
	}

	const stmtSQL = "UPDATE users SET prefs = ? WHERE id = ?"

	t.Run("execute_unique_json_key_order_fit_served", func(t *testing.T) {
		m1 := mkExecMock("exec-json-1", stmtSQL, `{"a":1,"b":{"k":"v","n":2}}`, 5, 1)
		mm := newExactJSONTestDb([]*models.Mock{m1}, base)

		dctx := newDecodeCtx()
		dctx.PreparedStatements[1] = &mysql.StmtPrepareOkPacket{StatementID: 1, NumParams: 2}
		dctx.StmtIDToQuery[1] = stmtSQL
		live := mkLiveExec(stmtSQL, `{"b":{"n":2,"k":"v"},"a":1}`, 5)
		resp, matched, _, err := matchCommand(context.Background(), zap.NewNop(), live, mm, dctx, nil, nil)
		if err != nil || !matched || resp == nil {
			t.Fatalf("unique JSON key-order EXECUTE failed: matched=%v err=%v", matched, err)
		}
	})

	t.Run("execute_changed_non_json_param_or_json_value_refused", func(t *testing.T) {
		m1 := mkExecMock("exec-json-2", stmtSQL, `{"a":1,"b":2}`, 5, 1)
		mm := newExactJSONTestDb([]*models.Mock{m1}, base)

		dctx := newDecodeCtx()
		dctx.PreparedStatements[1] = &mysql.StmtPrepareOkPacket{StatementID: 1, NumParams: 2}
		dctx.StmtIDToQuery[1] = stmtSQL
		liveBadID := mkLiveExec(stmtSQL, `{"b":2,"a":1}`, 7)
		if _, matched, _, _ := matchCommand(context.Background(), zap.NewNop(), liveBadID, mm, dctx, nil, nil); matched {
			t.Fatal("EXECUTE with changed non-JSON id=7 must be refused")
		}
		liveBadVal := mkLiveExec(stmtSQL, `{"b":999,"a":1}`, 5)
		if _, matched, _, _ := matchCommand(context.Background(), zap.NewNop(), liveBadVal, mm, dctx, nil, nil); matched {
			t.Fatal("EXECUTE with changed JSON value must be refused")
		}
	})

	t.Run("execute_ambiguous_two_json_key_order_fits_refused", func(t *testing.T) {
		m1 := mkExecMock("exec-amb-1", stmtSQL, `{"a":1,"b":2}`, 5, 1)
		m2 := mkExecMock("exec-amb-2", stmtSQL, `{"b":2,"a":1.0}`, 5, 2)
		mm := newExactJSONTestDb([]*models.Mock{m1, m2}, base)

		dctx := newDecodeCtx()
		dctx.PreparedStatements[1] = &mysql.StmtPrepareOkPacket{StatementID: 1, NumParams: 2}
		dctx.StmtIDToQuery[1] = stmtSQL
		live := mkLiveExec(stmtSQL, `{"b": 2, "a": 1}`, 5)
		if _, matched, _, _ := matchCommand(context.Background(), zap.NewNop(), live, mm, dctx, nil, nil); matched {
			t.Fatal("ambiguous two-fit JSON key-order EXECUTE must be refused")
		}
	})

	t.Run("query_unique_json_literal_key_order_fit_served_and_diff_refused", func(t *testing.T) {
		mkQ := func(name, sqlText string) *models.Mock {
			return &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.MySQL,
				Name:    name,
				Spec: models.MockSpec{
					Metadata: map[string]string{"type": "mocks", "connID": "c1"},
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 10}, Type: "COM_QUERY"},
							Message: &mysql.QueryPacket{Query: sqlText},
						},
					}},
					MySQLResponses:   []mysql.Response{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Type: "OK"}, Message: &mysql.OKPacket{AffectedRows: 1}}}},
					ReqTimestampMock: base,
				},
			}
		}
		m1 := mkQ("q-json-1", `UPDATE users SET prefs = '{"a":1,"b":2}' WHERE id = 5`)
		mm := newExactJSONTestDb([]*models.Mock{m1}, base)

		dctx := newDecodeCtx()
		liveBad := comQueryReq(`UPDATE users SET prefs = '{"b":99,"a":1}' WHERE id = 5`)
		if _, matched, _, _ := matchCommand(context.Background(), zap.NewNop(), liveBad, mm, dctx, nil, nil); matched {
			t.Fatal("COM_QUERY with changed JSON literal value must be refused")
		}

		liveReordered := comQueryReq(`UPDATE users SET prefs = '{"b":2,"a":1}' WHERE id = 5`)
		resp, matched, _, err := matchCommand(context.Background(), zap.NewNop(), liveReordered, mm, dctx, nil, nil)
		if err != nil || !matched || resp == nil {
			t.Fatalf("unique JSON key-order COM_QUERY failed: matched=%v err=%v", matched, err)
		}
	})
}
