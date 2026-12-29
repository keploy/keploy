package replayer

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

type shapeBucketKeepDb struct {
	fakeMockDb
	openTest bool
	mu       sync.Mutex
	kept     map[any]any
}

func newShapeBucketKeepDb() *shapeBucketKeepDb {
	return &shapeBucketKeepDb{kept: make(map[any]any)}
}

func newShapeBucketKeepDbWithOpen(openTest bool) *shapeBucketKeepDb {
	return &shapeBucketKeepDb{openTest: openTest, kept: make(map[any]any)}
}

func (d *shapeBucketKeepDb) IsTestWindowActive() bool { return d.openTest }

func (d *shapeBucketKeepDb) Keep(slot any, mk func() any) (any, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if v, ok := d.kept[slot]; ok {
		return v, true
	}
	v := mk()
	d.kept[slot] = v
	return v, true
}

func (d *shapeBucketKeepDb) WhenRestaged(any, func())            {}
func (d *shapeBucketKeepDb) RecordedSetGen() uint64              { return 1 }
func (d *shapeBucketKeepDb) StructuralStagingGeneration() uint64 { return 1 }

func mkShapeBucketQueryMock(name, sqlText, dbName, userName string, lastID uint64, rowVal string, ts time.Time) *models.Mock {
	var resp mysql.Response
	if rowVal != "" {
		resp = mysql.Response{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16, SequenceID: 1}, Type: "TextResultSet"},
				Message: &mysql.TextResultSet{
					ColumnCount: 1,
					Columns:     []*mysql.ColumnDefinition41{{Name: "v"}},
					Rows:        []*mysql.TextRow{{Values: []mysql.ColumnEntry{{Name: "v", Value: rowVal}}}},
				},
			},
			Payload: rowVal,
		}
	} else {
		resp = mysql.Response{
			PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 7, SequenceID: 1}, Type: "OK"},
				Message: &mysql.OKPacket{AffectedRows: 1, LastInsertID: lastID, StatusFlags: 0x0002},
			},
		}
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.MySQL,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":     "mocks",
				"database": dbName,
				"user":     userName,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			MySQLRequests: []mysql.Request{
				{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 0}, Type: comQuery},
						Message: &mysql.QueryPacket{Command: 0x03, Query: sqlText},
					},
				},
			},
			MySQLResponses: []mysql.Response{resp},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}
}

func mkShapeBucketExecMock(name, prepSQL string, params []mysql.Parameter, dbName, userName string, lastID uint64, rowVal string, ts time.Time) *models.Mock {
	var resp mysql.Response
	if rowVal != "" {
		resp = mysql.Response{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16, SequenceID: 1}, Type: "TextResultSet"},
				Message: &mysql.TextResultSet{
					ColumnCount: 1,
					Columns:     []*mysql.ColumnDefinition41{{Name: "v"}},
					Rows:        []*mysql.TextRow{{Values: []mysql.ColumnEntry{{Name: "v", Value: rowVal}}}},
				},
			},
			Payload: rowVal,
		}
	} else {
		resp = mysql.Response{
			PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 7, SequenceID: 1}, Type: "OK"},
				Message: &mysql.OKPacket{AffectedRows: 1, LastInsertID: lastID, StatusFlags: 0x0002},
			},
		}
	}
	req := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 0}, Type: comStmtExecute},
			Message: &mysql.StmtExecutePacket{StatementID: 1, Parameters: params},
		},
	}
	req.SetStoredQuery(prepSQL)
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.MySQL,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":     "mocks",
				"database": dbName,
				"user":     userName,
			},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
			MySQLRequests:    []mysql.Request{req},
			MySQLResponses:   []mysql.Response{resp},
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}
}

// TestMySQL_ShapeBucketExtractor_Table verifies the exact slot classification
// (Plain/Safe, Date, UUID, Unsafe) and rationale for every MySQL slot class
// across COM_QUERY and COM_STMT_EXECUTE, reads and writes, bare-OK and
// data-carrying answers, between tests and inside an open test.
func TestMySQL_ShapeBucketExtractor_Table(t *testing.T) {
	ts := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	const recUUID = "11111111-1111-4111-8111-111111111101"

	type wantSlot struct {
		class      integrations.ShapeBucketSlotClass
		isNull     bool
		wantUnsafe bool // expected idx.PosUnsafe(k) after building a 1-rec index
	}
	cases := []struct {
		name      string
		mock      *models.Mock
		scope     mysqlShapeBucketScope
		wantData  bool
		wantSlots []wantSlot
	}{
		{
			name:     "read_int_and_date_text",
			mock:     mkShapeBucketQueryMock("r1", "SELECT val FROM day_items WHERE id = 42 AND day = '2026-12-25'", "shop", "app", 0, "v42", ts),
			scope:    mysqlShapeBucketScope{inOpenTest: false},
			wantData: true,
			wantSlots: []wantSlot{
				{class: integrations.ShapeBucketSlotPlain, wantUnsafe: false}, // id=42 SAFE
				{class: integrations.ShapeBucketSlotDate, wantUnsafe: false},  // day=Date
			},
		},
		{
			name:     "write_plain_ok_int_and_date_text",
			mock:     mkShapeBucketQueryMock("w1", "INSERT INTO day_events (id, day) VALUES (42, '2026-12-25')", "shop", "app", 0, "", ts),
			scope:    mysqlShapeBucketScope{inOpenTest: false},
			wantData: false,
			wantSlots: []wantSlot{
				{class: integrations.ShapeBucketSlotPlain, wantUnsafe: false}, // id=42 SAFE
				{class: integrations.ShapeBucketSlotDate, wantUnsafe: false},  // day=Date
			},
		},
		{
			name:     "read_uuid_gap_safe",
			mock:     mkShapeBucketQueryMock("ru1", fmt.Sprintf("SELECT val FROM orders WHERE order_id = '%s'", recUUID), "shop", "app", 0, "ord-1", ts),
			scope:    mysqlShapeBucketScope{inOpenTest: false},
			wantData: true,
			wantSlots: []wantSlot{
				{class: integrations.ShapeBucketSlotUUID, wantUnsafe: false}, // READ UUID = SAFE
			},
		},
		{
			name:     "read_uuid_open_safe",
			mock:     mkShapeBucketQueryMock("ru2", fmt.Sprintf("SELECT val FROM orders WHERE order_id = '%s'", recUUID), "shop", "app", 0, "ord-1", ts),
			scope:    mysqlShapeBucketScope{inOpenTest: true},
			wantData: true,
			wantSlots: []wantSlot{
				{class: integrations.ShapeBucketSlotUUID, wantUnsafe: false}, // READ UUID in open test = SAFE
			},
		},
		{
			name:     "read_uuid_corr_header_name_conservative_unsafe",
			mock:     mkShapeBucketQueryMock("ru3", fmt.Sprintf("SELECT val FROM orders WHERE req_id = '%s'", recUUID), "shop", "app", 0, "ord-1", ts),
			scope:    mysqlShapeBucketScope{inOpenTest: false},
			wantData: true,
			wantSlots: []wantSlot{
				{class: integrations.ShapeBucketSlotUUID, wantUnsafe: true}, // req_id downgraded conservatively by isShapeBucketUnsafeFieldName
			},
		},
		{
			name:     "write_bare_ok_uuid_plus_amount_and_mail_gap",
			mock:     mkShapeBucketQueryMock("wu1", fmt.Sprintf("INSERT INTO log_rich (id, amount, mail) VALUES ('%s', 42, 'alice@example.com')", recUUID), "shop", "app", 0, "", ts),
			scope:    mysqlShapeBucketScope{inOpenTest: false},
			wantData: false,
			wantSlots: []wantSlot{
				{class: integrations.ShapeBucketSlotUUID, wantUnsafe: true},   // bare-OK UUID keeps SlotUUID; index marks posUnsafe
				{class: integrations.ShapeBucketSlotPlain, wantUnsafe: false}, // amount=42 SAFE (refuses new amount!)
				{class: integrations.ShapeBucketSlotPlain, wantUnsafe: false}, // mail SAFE (refuses new mail!)
			},
		},
		{
			name:     "write_bare_ok_uuid_plus_amount_and_mail_open",
			mock:     mkShapeBucketQueryMock("wu2", fmt.Sprintf("INSERT INTO log_rich (id, amount, mail) VALUES ('%s', 42, 'alice@example.com')", recUUID), "shop", "app", 0, "", ts),
			scope:    mysqlShapeBucketScope{inOpenTest: true},
			wantData: false,
			wantSlots: []wantSlot{
				{class: integrations.ShapeBucketSlotUUID, wantUnsafe: true},   // bare-OK UUID keeps SlotUUID; index marks posUnsafe
				{class: integrations.ShapeBucketSlotPlain, wantUnsafe: false}, // amount=42 SAFE
				{class: integrations.ShapeBucketSlotPlain, wantUnsafe: false}, // mail SAFE
			},
		},
		{
			name:     "write_bare_ok_uuid_plus_date_amount_mail_gap",
			mock:     mkShapeBucketQueryMock("wu3", fmt.Sprintf("INSERT INTO log (id, made, amount, mail) VALUES ('%s', '2026-12-25', 42, 'alice@example.com')", recUUID), "shop", "app", 0, "", ts),
			scope:    mysqlShapeBucketScope{inOpenTest: false},
			wantData: false,
			wantSlots: []wantSlot{
				{class: integrations.ShapeBucketSlotUUID, wantUnsafe: true},   // UUID
				{class: integrations.ShapeBucketSlotDate, wantUnsafe: false},  // made = Date
				{class: integrations.ShapeBucketSlotPlain, wantUnsafe: false}, // amount = Plain SAFE (never heartbeat counter!)
				{class: integrations.ShapeBucketSlotPlain, wantUnsafe: false}, // mail = Plain SAFE
			},
		},
		{
			name:     "write_echoing_uuid_in_answer_safe_every_state",
			mock:     mkShapeBucketQueryMock("we1", fmt.Sprintf("INSERT INTO echo_log (id) VALUES ('%s')", recUUID), "shop", "app", 0, "wrote-"+recUUID, ts),
			scope:    mysqlShapeBucketScope{inOpenTest: false},
			wantData: true,
			wantSlots: []wantSlot{
				{class: integrations.ShapeBucketSlotUUID, wantUnsafe: false}, // echoed UUID = SAFE
			},
		},
		{
			name:     "write_last_insert_id_uuid_gap_unsafe_present_pause",
			mock:     mkShapeBucketQueryMock("wl1", fmt.Sprintf("INSERT INTO log_seq (id) VALUES ('%s')", recUUID), "shop", "app", 101, "", ts),
			scope:    mysqlShapeBucketScope{inOpenTest: false},
			wantData: true,
			wantSlots: []wantSlot{
				{class: integrations.ShapeBucketSlotUUID, wantUnsafe: true}, // LastInsertID between tests keeps SlotUUID; index marks posUnsafe
			},
		},
		{
			name:     "write_bare_ok_colon_session_token_non_tok_col",
			mock:     mkShapeBucketQueryMock("ws1", fmt.Sprintf("INSERT INTO sp_sess (cache_key, day) VALUES ('sess:%s', '2026-12-25')", recUUID), "shop", "app", 0, "", ts),
			scope:    mysqlShapeBucketScope{inOpenTest: false},
			wantData: false,
			wantSlots: []wantSlot{
				{class: integrations.ShapeBucketSlotUnsafe, wantUnsafe: true}, // sess:<uuid> with ':' is Unsafe even on cache_key
				{class: integrations.ShapeBucketSlotDate, wantUnsafe: false},
			},
		},
		{
			name:     "write_last_insert_id_uuid_open_safe",
			mock:     mkShapeBucketQueryMock("wl2", fmt.Sprintf("INSERT INTO log_seq (id) VALUES ('%s')", recUUID), "shop", "app", 101, "", ts),
			scope:    mysqlShapeBucketScope{inOpenTest: true},
			wantData: true,
			wantSlots: []wantSlot{
				{class: integrations.ShapeBucketSlotUUID, wantUnsafe: true}, // Push #3 staging-scoped write keeps posPreferUUID; RefuseUnknownUUID enforces open-test refusal
			},
		},
		{
			name:     "read_row_key_and_range_filter",
			mock:     mkShapeBucketQueryMock("rf1", "SELECT name FROM jobs WHERE id = 301 AND qty >= 5", "shop", "app", 0, "j301", ts),
			scope:    mysqlShapeBucketScope{inOpenTest: false},
			wantData: true,
			wantSlots: []wantSlot{
				{class: integrations.ShapeBucketSlotPlain, wantUnsafe: false}, // id=301 row key = SAFE
				{class: integrations.ShapeBucketSlotUnsafe, wantUnsafe: true}, // qty>=5 range filter = UNSAFE
			},
		},
		{
			name:     "heartbeat_update_clock_and_seq_counter",
			mock:     mkShapeBucketQueryMock("hb1", "UPDATE worker_leases SET heartbeat_at = '2026-12-25 10:00:00', seq = 17 WHERE worker_id = 'w-1'", "shop", "app", 0, "", ts),
			scope:    mysqlShapeBucketScope{inOpenTest: false},
			wantData: false,
			wantSlots: []wantSlot{
				{class: integrations.ShapeBucketSlotDate, wantUnsafe: false},  // heartbeat_at = Date
				{class: integrations.ShapeBucketSlotUnsafe, wantUnsafe: true}, // seq = heartbeat counter UNSAFE
				{class: integrations.ShapeBucketSlotPlain, wantUnsafe: true},  // w-1 is posUnclearRefusable under Push #3 D1 positive list
			},
		},
		{
			name: "prepared_null_decimal_and_time",
			mock: mkShapeBucketExecMock("ep1", "SELECT val FROM metrics WHERE tenant = ? AND note = ? AND created_at = ?",
				[]mysql.Parameter{
					{Type: uint16(mysql.FieldTypeDouble), Value: float64(1.0)},
					{Type: uint16(mysql.FieldTypeNULL), Value: nil},
					{Type: uint16(mysql.FieldTypeTimestamp), Value: ts},
				}, "shop", "app", 0, "m1", ts),
			scope:    mysqlShapeBucketScope{inOpenTest: false},
			wantData: true,
			wantSlots: []wantSlot{
				{class: integrations.ShapeBucketSlotPlain, wantUnsafe: false},
				{class: integrations.ShapeBucketSlotPlain, isNull: true, wantUnsafe: false},
				{class: integrations.ShapeBucketSlotDate, wantUnsafe: false},
			},
		},
		{
			name:     "measured_and_redacted_and_json_unsafe",
			mock:     mkShapeBucketQueryMock("mu1", "INSERT INTO perf (latency_ms, secret, meta) VALUES (12.5, '[REDACTED]', '{\"a\":1,\"b\":2}')", "shop", "app", 0, "", ts),
			scope:    mysqlShapeBucketScope{inOpenTest: false},
			wantData: false,
			wantSlots: []wantSlot{
				{class: integrations.ShapeBucketSlotUnsafe, wantUnsafe: true}, // latency_ms measured
				{class: integrations.ShapeBucketSlotUnsafe, wantUnsafe: true}, // [REDACTED] unsafe
				{class: integrations.ShapeBucketSlotUnsafe, wantUnsafe: true}, // JSON compound
				{class: integrations.ShapeBucketSlotUnsafe, wantUnsafe: true}, // compound virtual key-sig
				{class: integrations.ShapeBucketSlotUnsafe, wantUnsafe: true}, // compound virtual uuid0
				{class: integrations.ShapeBucketSlotUnsafe, wantUnsafe: true}, // compound virtual uuid1
			},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			ext := extractMySQLShapeBucketRec(tc.mock, tc.scope)
			if ext.Undecided {
				t.Fatalf("expected decided extraction, got Undecided=true")
			}
			if ext.AnswerHasData != tc.wantData {
				t.Fatalf("AnswerHasData=%v, want %v", ext.AnswerHasData, tc.wantData)
			}
			if len(ext.Slots) != len(tc.wantSlots) {
				t.Fatalf("len(Slots)=%d, want %d", len(ext.Slots), len(tc.wantSlots))
			}
			for k, ws := range tc.wantSlots {
				if ext.Slots[k].Class != ws.class {
					t.Errorf("slot[%d] class=%v, want %v (col=%q val=%q)", k, ext.Slots[k].Class, ws.class, ext.Slots[k].FieldName, ext.Slots[k].Value)
				}
				if ext.Slots[k].IsNullOrAbsent != ws.isNull {
					t.Errorf("slot[%d] isNull=%v, want %v", k, ext.Slots[k].IsNullOrAbsent, ws.isNull)
				}
			}

			// Verify end-to-end inside integrations.ShapeBucketIndex so built-in
			// safety downgrades (redaction, UUID/data) match expectations.
			idx, _, err := integrations.GetOrBuildShapeBucketIndex(context.Background(), newShapeBucketKeepDbWithOpen(tc.scope.inOpenTest), integrations.ShapeBucketConfig{
				Kind:           models.MySQL,
				IsWrite:        models.ClassifyOutsideCall(tc.mock) == models.OutsideCallWrite,
				UUIDSafeInView: true,
				Shape:          "test:" + tc.name,
				Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
					visit(tc.mock)
					return nil
				},
				Extract: func(m *models.Mock) integrations.ShapeBucketExtracted {
					return extractMySQLShapeBucketRec(m, tc.scope)
				},
			})
			if err != nil || idx == nil || !idx.Complete {
				t.Fatalf("GetOrBuildShapeBucketIndex failed: idx=%v err=%v", idx, err)
			}
			for k, ws := range tc.wantSlots {
				if got := idx.PosUnsafe(k); got != ws.wantUnsafe {
					t.Errorf("idx.PosUnsafe(%d)=%v, want %v", k, got, ws.wantUnsafe)
				}
			}
		})
	}
}

// TestMySQL_ShapeBucketIndex_EndToEndSemantics exercises MySQL extraction
// through integrations.ShapeBucketIndex for:
// - Condition (a) equivalence: 1 == 1.0 == '1', case/blank folding, NULL == missing
// - Date + never-recorded refusal (0 candidate loads)
// - Open-test new UUID + new amount/mail refusal
// - Login-before-date ordering across databases/users
func TestMySQL_ShapeBucketIndex_EndToEndSemantics(t *testing.T) {
	recTS := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	scopeGap := mysqlShapeBucketScope{inOpenTest: false}
	scopeOpen := mysqlShapeBucketScope{inOpenTest: true}

	// 1. Equivalence (1 == 1.0, case, blank padding) + never-recorded date read refusal.
	recs := []*models.Mock{
		mkShapeBucketQueryMock("m-alice", "SELECT val FROM users WHERE id = 1 AND mail = 'Alice@Example.com' AND day = '2026-12-25'", "shop", "app", 0, "r1", recTS),
		mkShapeBucketQueryMock("m-bob", "SELECT val FROM users WHERE id = 2 AND mail = 'Bob@Example.com' AND day = '2026-12-25'", "shop", "app", 0, "r2", recTS),
	}
	idx, _, err := integrations.GetOrBuildShapeBucketIndex(context.Background(), newShapeBucketKeepDb(), integrations.ShapeBucketConfig{
		Kind:  models.MySQL,
		Shape: "q:users-day",
		Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
			for _, m := range recs {
				if !visit(m) {
					break
				}
			}
			return nil
		},
		Extract: func(m *models.Mock) integrations.ShapeBucketExtracted {
			return extractMySQLShapeBucketRec(m, scopeGap)
		},
	})
	if err != nil || idx == nil || !idx.Complete {
		t.Fatalf("build users index: idx=%v err=%v", idx, err)
	}

	// Equivalent live call: 1.0 == 1, ' alice@example.com ' == 'Alice@Example.com', today's date.
	dc := &wire.DecodeContext{Database: "shop", Username: "app"}
	liveEqReq := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Type: comQuery},
			Message: &mysql.QueryPacket{Command: 0x03, Query: "SELECT val FROM users WHERE id = 1.0 AND mail = ' alice@example.com ' AND day = '2026-12-26'"},
		},
	}
	liveSlots, loginH, liveOK := extractMySQLShapeBucketLive(liveEqReq, "", -1, dc, false, scopeGap)
	if !liveOK {
		t.Fatal("extractMySQLShapeBucketLive failed for equivalent call")
	}
	resEq := idx.Query(liveSlots, integrations.ShapeBucketQueryOpts{Now: liveNow, LoginHash: loginH})
	if resEq.NeverRecorded || len(resEq.Candidates) != 1 || idx.RecName(resEq.Candidates[0]) != "m-alice" {
		t.Fatalf("equivalent live call want [m-alice], got NeverRecorded=%v cands=%v", resEq.NeverRecorded, resEq.Candidates)
	}

	// Never-recorded live call with moved date: refused with 0 candidates.
	liveMissReq := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Type: comQuery},
			Message: &mysql.QueryPacket{Command: 0x03, Query: "SELECT val FROM users WHERE id = 9999 AND mail = 'nobody@example.com' AND day = '2026-12-26'"},
		},
	}
	missSlots, _, missOK := extractMySQLShapeBucketLive(liveMissReq, "", -1, dc, false, scopeGap)
	if !missOK {
		t.Fatal("extractMySQLShapeBucketLive failed for miss call")
	}
	resMiss := idx.Query(missSlots, integrations.ShapeBucketQueryOpts{Now: liveNow, LoginHash: loginH})
	if !resMiss.NeverRecorded || len(resMiss.Candidates) != 0 {
		t.Fatalf("never-recorded dated read want NeverRecorded=true, got %+v", resMiss)
	}

	// 2. Open-test bare-OK write with new UUID + new amount/mail refused .
	uuidRecs := []*models.Mock{
		mkShapeBucketQueryMock("u1", "INSERT INTO log_rich (id, amount, mail) VALUES ('11111111-1111-4111-8111-111111111101', 42, 'user1@example.com')", "shop", "app", 0, "", recTS),
		mkShapeBucketQueryMock("u2", "INSERT INTO log_rich (id, amount, mail) VALUES ('11111111-1111-4111-8111-111111111102', 42, 'user2@example.com')", "shop", "app", 0, "", recTS),
	}
	uidx, _, err := integrations.GetOrBuildShapeBucketIndex(context.Background(), newShapeBucketKeepDb(), integrations.ShapeBucketConfig{
		Kind:    models.MySQL,
		IsWrite: true,
		Shape:   "q:uuid-rich-open",
		Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
			for _, m := range uuidRecs {
				if !visit(m) {
					break
				}
			}
			return nil
		},
		Extract: func(m *models.Mock) integrations.ShapeBucketExtracted {
			return extractMySQLShapeBucketRec(m, scopeOpen)
		},
	})
	if err != nil || uidx == nil || !uidx.Complete {
		t.Fatalf("build uuid index: idx=%v err=%v", uidx, err)
	}
	// New UUID + new amount -> NeverRecorded=true!
	badAmtReq := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Type: comQuery},
			Message: &mysql.QueryPacket{Command: 0x03, Query: "INSERT INTO log_rich (id, amount, mail) VALUES ('99999999-9999-4999-8999-999999999999', 999, 'user1@example.com')"},
		},
	}
	badAmtSlots, _, _ := extractMySQLShapeBucketLive(badAmtReq, "", -1, dc, true, scopeOpen)
	if res := uidx.Query(badAmtSlots, integrations.ShapeBucketQueryOpts{Now: liveNow, LoginHash: loginH}); !res.NeverRecorded {
		t.Fatalf("open-test new UUID + new amount must be NeverRecorded=true, got %+v", res)
	}
	// New UUID + new mail -> NeverRecorded=true!
	badMailReq := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Type: comQuery},
			Message: &mysql.QueryPacket{Command: 0x03, Query: "INSERT INTO log_rich (id, amount, mail) VALUES ('99999999-9999-4999-8999-999999999999', 42, 'userNEW@example.com')"},
		},
	}
	badMailSlots, _, _ := extractMySQLShapeBucketLive(badMailReq, "", -1, dc, true, scopeOpen)
	if res := uidx.Query(badMailSlots, integrations.ShapeBucketQueryOpts{
		Now:           liveNow,
		LoginHash:     loginH,
		RefuseUnclear: integrations.ShapeBucketRefuseUnclearAlways,
	}); !res.NeverRecorded {
		t.Fatalf("open-test new UUID + new mail must be NeverRecorded=true, got %+v", res)
	}
	// New UUID + recorded amount & mail -> narrowed to [u1]!
	goodUUIDReq := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Type: comQuery},
			Message: &mysql.QueryPacket{Command: 0x03, Query: "INSERT INTO log_rich (id, amount, mail) VALUES ('99999999-9999-4999-8999-999999999999', 42, 'user1@example.com')"},
		},
	}
	goodUUIDSlots, _, _ := extractMySQLShapeBucketLive(goodUUIDReq, "", -1, dc, true, scopeOpen)
	resGood := uidx.Query(goodUUIDSlots, integrations.ShapeBucketQueryOpts{
		Now:           liveNow,
		LoginHash:     loginH,
		RefuseUnclear: integrations.ShapeBucketRefuseUnclearAlways,
	})
	if resGood.NeverRecorded || len(resGood.Candidates) != 1 || uidx.RecName(resGood.Candidates[0]) != "u1" {
		t.Fatalf("open-test new UUID + recorded amount&mail want [u1], got %+v", resGood)
	}

	// 3. Changed number OR changed text TOGETHER with a changed date
	// (reads AND writes, gap AND open) MUST be refused (NeverRecorded=true).
	for _, sc := range []struct {
		name  string
		scope mysqlShapeBucketScope
	}{
		{name: "gap", scope: scopeGap},
		{name: "open", scope: scopeOpen},
	} {
		// Read with number+text+date: changed number OR changed text + moved date = refused.
		rIdx, _, rErr := integrations.GetOrBuildShapeBucketIndex(context.Background(), newShapeBucketKeepDb(), integrations.ShapeBucketConfig{
			Kind:  models.MySQL,
			Shape: "q:1001-read-" + sc.name,
			Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
				for _, m := range recs {
					if !visit(m) {
						break
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) integrations.ShapeBucketExtracted {
				return extractMySQLShapeBucketRec(m, sc.scope)
			},
		})
		if rErr != nil || rIdx == nil || !rIdx.Complete {
			t.Fatalf("build 1001 read index (%s): idx=%v err=%v", sc.name, rIdx, rErr)
		}
		for _, q := range []string{
			"SELECT val FROM users WHERE id = 777 AND mail = 'Alice@Example.com' AND day = '2026-12-26'",
			"SELECT val FROM users WHERE id = 1 AND mail = 'Other@Example.com' AND day = '2026-12-26'",
		} {
			lReq := mysql.Request{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: comQuery},
					Message: &mysql.QueryPacket{Command: 0x03, Query: q},
				},
			}
			lSlots, _, _ := extractMySQLShapeBucketLive(lReq, "", -1, dc, false, sc.scope)
			if res := rIdx.Query(lSlots, integrations.ShapeBucketQueryOpts{Now: liveNow, LoginHash: loginH}); !res.NeverRecorded {
				t.Fatalf("read (%s) %q must be NeverRecorded=true, got %+v", sc.name, q, res)
			}
		}

		// Plain-OK write with number+text+date: changed number OR changed text + moved date = refused.
		wRecs := []*models.Mock{
			mkShapeBucketQueryMock("wd-1", "INSERT INTO day_log (id, tag, day) VALUES (1, 'alpha', '2026-12-25')", "shop", "app", 0, "", recTS),
			mkShapeBucketQueryMock("wd-2", "INSERT INTO day_log (id, tag, day) VALUES (2, 'beta', '2026-12-25')", "shop", "app", 0, "", recTS),
		}
		wIdx, _, wErr := integrations.GetOrBuildShapeBucketIndex(context.Background(), newShapeBucketKeepDb(), integrations.ShapeBucketConfig{
			Kind:    models.MySQL,
			IsWrite: true,
			Shape:   "q:1001-write-" + sc.name,
			Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
				for _, m := range wRecs {
					if !visit(m) {
						break
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) integrations.ShapeBucketExtracted {
				return extractMySQLShapeBucketRec(m, sc.scope)
			},
		})
		if wErr != nil || wIdx == nil || !wIdx.Complete {
			t.Fatalf("build 1001 write index (%s): idx=%v err=%v", sc.name, wIdx, wErr)
		}
		for _, q := range []string{
			"INSERT INTO day_log (id, tag, day) VALUES (777, 'alpha', '2026-12-26')",
			"INSERT INTO day_log (id, tag, day) VALUES (1, 'gamma', '2026-12-26')",
		} {
			lReq := mysql.Request{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: comQuery},
					Message: &mysql.QueryPacket{Command: 0x03, Query: q},
				},
			}
			lSlots, _, _ := extractMySQLShapeBucketLive(lReq, "", -1, dc, true, sc.scope)
			if res := wIdx.Query(lSlots, integrations.ShapeBucketQueryOpts{Now: liveNow, LoginHash: loginH}); !res.NeverRecorded {
				t.Fatalf("changed non-date field + date write (%s) %q must be NeverRecorded=true, got %+v", sc.name, q, res)
			}
		}

		// 4. Recorded UUID with a later date: two recordings in BOTH orders:
		// (A) live UUID + older date (2026-12-24),
		// (B) another UUID + better/today date (2026-12-26).
		// UUID equality must narrow before date ordering: always returns (A), never (B).
		const (
			liveUUID  = "11111111-1111-4111-8111-1111111111aa"
			otherUUID = "22222222-2222-4222-8222-2222222222bb"
		)
		recOwnOlder := mkShapeBucketQueryMock("own-older", "SELECT val FROM uuid_day_items WHERE id = '"+liveUUID+"' AND day = '2026-12-24'", "shop", "app", 0, "own-row", recTS)
		recOtherBetter := mkShapeBucketQueryMock("other-better", "SELECT val FROM uuid_day_items WHERE id = '"+otherUUID+"' AND day = '2026-12-26'", "shop", "app", 0, "other-row", recTS)
		for _, ord := range []struct {
			name string
			list []*models.Mock
		}{
			{name: "own_first", list: []*models.Mock{recOwnOlder, recOtherBetter}},
			{name: "other_first", list: []*models.Mock{recOtherBetter, recOwnOlder}},
		} {
			uDayIdx, _, uDayErr := integrations.GetOrBuildShapeBucketIndex(context.Background(), newShapeBucketKeepDb(), integrations.ShapeBucketConfig{
				Kind:  models.MySQL,
				Shape: "q:rec-uuid-later-date-" + sc.name + "-" + ord.name,
				Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
					for _, m := range ord.list {
						if !visit(m) {
							break
						}
					}
					return nil
				},
				Extract: func(m *models.Mock) integrations.ShapeBucketExtracted {
					return extractMySQLShapeBucketRec(m, sc.scope)
				},
			})
			if uDayErr != nil || uDayIdx == nil || !uDayIdx.Complete {
				t.Fatalf("build rec-uuid-later-date index (%s/%s): idx=%v err=%v", sc.name, ord.name, uDayIdx, uDayErr)
			}
			liveUUIDDayReq := mysql.Request{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: comQuery},
					Message: &mysql.QueryPacket{Command: 0x03, Query: "SELECT val FROM uuid_day_items WHERE id = '" + liveUUID + "' AND day = '2026-12-26'"},
				},
			}
			liveUUIDDaySlots, _, _ := extractMySQLShapeBucketLive(liveUUIDDayReq, "", -1, dc, false, sc.scope)
			uDayRes := uDayIdx.Query(liveUUIDDaySlots, integrations.ShapeBucketQueryOpts{Now: liveNow, LoginHash: loginH})
			if uDayRes.NeverRecorded || len(uDayRes.Candidates) != 1 || uDayIdx.RecName(uDayRes.Candidates[0]) != "own-older" {
				t.Fatalf("recorded UUID + later date (%s/%s): want [own-older], got NeverRecorded=%v cands=%v",
					sc.name, ord.name, uDayRes.NeverRecorded, uDayRes.Candidates)
			}
		}

		// 5. New UUID + never-recorded 2019 old date write: index narrows to the
		// recorded bucket without RejectDateMismatch, and MySQL's own judge
		// refuses the 2019 date (tested end-to-end in TestMySQL_UUID_DangerousWrites_Semantics).
		oldDateRecs := []*models.Mock{
			mkShapeBucketQueryMock("od-1", "INSERT INTO daily_uuid (id, day) VALUES ('11111111-1111-4111-8111-111111111101', '2026-12-25')", "shop", "app", 0, "", recTS),
			mkShapeBucketQueryMock("od-2", "INSERT INTO daily_uuid (id, day) VALUES ('11111111-1111-4111-8111-111111111102', '2026-12-25')", "shop", "app", 0, "", recTS),
		}
		odIdx, _, odErr := integrations.GetOrBuildShapeBucketIndex(context.Background(), newShapeBucketKeepDb(), integrations.ShapeBucketConfig{
			Kind:    models.MySQL,
			IsWrite: true,
			Shape:   "q:uuid-old-2019-" + sc.name,
			Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
				for _, m := range oldDateRecs {
					if !visit(m) {
						break
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) integrations.ShapeBucketExtracted {
				return extractMySQLShapeBucketRec(m, sc.scope)
			},
		})
		if odErr != nil || odIdx == nil || !odIdx.Complete {
			t.Fatalf("build uuid-old-2019 index (%s): idx=%v err=%v", sc.name, odIdx, odErr)
		}
		oldDateLiveReq := mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Type: comQuery},
				Message: &mysql.QueryPacket{Command: 0x03, Query: "INSERT INTO daily_uuid (id, day) VALUES ('99999999-9999-4999-8999-999999999999', '2019-01-15')"},
			},
		}
		oldDateSlots, _, _ := extractMySQLShapeBucketLive(oldDateLiveReq, "", -1, dc, true, sc.scope)
		if res := odIdx.Query(oldDateSlots, integrations.ShapeBucketQueryOpts{Now: liveNow, LoginHash: loginH}); res.UseSlowPath || len(res.Candidates) == 0 {
			t.Fatalf("new UUID + 2019 date (%s) index should hand candidates to MySQL judge, got %+v", sc.name, res)
		}
	}
}

// TestMySQL_ShapeBucketIndex_AdapterRegressions verifies the adapter regressions
// closures: commented SQL normalization, narrow vs coarse winKeys viewTag
// isolation, redacted/proven-mask Undecided handling, and dated UUID+amount
// Plain refusal in 0 candidate loads.
func TestMySQL_ShapeBucketIndex_AdapterRegressions(t *testing.T) {
	ts := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	liveNow := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	dc := &wire.DecodeContext{Database: "shop", Username: "app"}
	loginH := mysqlShapeBucketLoginHash("shop", "app")

	// 1. Commented SQL matches uncommented shape key and extracts identically.
	mComment := mkShapeBucketQueryMock("cm1", "/* traceparent=00-abc */ SELECT val FROM users WHERE id = 1 AND day = '2026-12-25'", "shop", "app", 0, "r1", ts)
	mPlain := mkShapeBucketQueryMock("cm2", "SELECT val FROM users WHERE id = 2 AND day = '2026-12-25'", "shop", "app", 0, "r2", ts)
	k1, ok1 := mysqlShapeBucketKeyForRec(mComment, false)
	k2, ok2 := mysqlShapeBucketKeyForRec(mPlain, false)
	if !ok1 || !ok2 || k1 != k2 {
		t.Fatalf("commented vs plain shape keys must match: k1=%q (%v) k2=%q (%v)", k1, ok1, k2, ok2)
	}
	extC := extractMySQLShapeBucketRec(mComment, mysqlShapeBucketScope{})
	if extC.Undecided || len(extC.Slots) != 2 {
		t.Fatalf("commented SQL must extract cleanly, got Undecided=%v len=%d", extC.Undecided, len(extC.Slots))
	}

	// 2. Narrow vs coarse mysqlWinKeys yield distinct viewTag suffixes, while
	// different exact live Q\x00 SQL strings share the same value-free tag.
	tNarrow1 := mysqlShapeBucketWinKeysTag([]string{"Q\x00SELECT val FROM t WHERE id = 1", "QM\x00SELECT val FROM t WHERE id = ?"})
	tNarrow2 := mysqlShapeBucketWinKeysTag([]string{"Q\x00SELECT val FROM t WHERE id = 2", "QM\x00SELECT val FROM t WHERE id = ?"})
	tCoarse := mysqlShapeBucketWinKeysTag([]string{"Q\x00SELECT val FROM t WHERE id = 1", "QM\x00SELECT val FROM t WHERE id = ?", "QC\x00SELECT"})
	if tNarrow1 == "" || tNarrow1 != tNarrow2 {
		t.Fatalf("live Q\\x00 literals must not split viewTag: t1=%q t2=%q", tNarrow1, tNarrow2)
	}
	if tCoarse == "" || tNarrow1 == tCoarse {
		t.Fatalf("narrow vs coarse winKeys tags must be distinct: narrow=%q coarse=%q", tNarrow1, tCoarse)
	}

	// 3. Bare keployPII stamp stays indexed (Undecided=false), while a proven
	// legacy unnoised mask or fail-closed blanked mock returns Undecided=true.
	mBareStamp := mkShapeBucketQueryMock("mk0", "SELECT val FROM users WHERE id = 1 AND day = '2026-12-25'", "shop", "app", 0, "r1", ts)
	mBareStamp.Spec.Metadata[mocknoise.PIIMetadataKey] = "v1:deadbeef"
	if extractMySQLShapeBucketRec(mBareStamp, mysqlShapeBucketScope{}).Undecided {
		t.Fatalf("mock with bare keployPII stamp must extract Undecided=false")
	}
	mMask := mkShapeBucketQueryMock("mk1", "SELECT val FROM users WHERE id = 1 AND day = '2026-12-25'", "shop", "app", 0, "r1", ts)
	mMask.Spec.Metadata[mocknoise.PIIMetadataKey] = "v1:legacy"
	mMask.Spec.Metadata[mocknoise.PIIFieldsMetadataKey] = "email: mysql.email"
	if !extractMySQLShapeBucketRec(mMask, mysqlShapeBucketScope{}).Undecided {
		t.Fatalf("mock with unnoised legacy keployPIIFields must extract Undecided=true")
	}
	mBlanked := mkShapeBucketQueryMock("mk2", "SELECT val FROM users WHERE id = 1 AND day = '2026-12-25'", "shop", "app", 0, "r1", ts)
	mBlanked.Spec.Metadata[mocknoise.PIIMetadataKey] = mocknoise.PIIBlankedStamp
	if !extractMySQLShapeBucketRec(mBlanked, mysqlShapeBucketScope{}).Undecided {
		t.Fatalf("blanked mock must extract Undecided=true")
	}

	// 4. Dated INSERT INTO log(id, made, amount, mail): new UUID + today +
	// new integer amount returns NeverRecorded (0 candidate loads).
	recs := []*models.Mock{
		mkShapeBucketQueryMock("lg-1", "INSERT INTO log (id, made, amount, mail) VALUES ('11111111-1111-4111-8111-000000000001', '2026-12-25', 101, 'alice@example.com')", "shop", "app", 0, "", ts),
		mkShapeBucketQueryMock("lg-2", "INSERT INTO log (id, made, amount, mail) VALUES ('11111111-1111-4111-8111-000000000002', '2026-12-25', 102, 'bob@example.com')", "shop", "app", 0, "", ts),
	}
	for _, openTest := range []bool{false, true} {
		scope := mysqlShapeBucketScope{inOpenTest: openTest}
		idx, _, err := integrations.GetOrBuildShapeBucketIndex(context.Background(), newShapeBucketKeepDbWithOpen(openTest), integrations.ShapeBucketConfig{
			Kind:    models.MySQL,
			IsWrite: true,
			Shape:   fmt.Sprintf("q:log-amount-%v", openTest),
			Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
				for _, m := range recs {
					if !visit(m) {
						break
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) integrations.ShapeBucketExtracted {
				return extractMySQLShapeBucketRec(m, scope)
			},
		})
		if err != nil || idx == nil || !idx.Complete {
			t.Fatalf("build log-amount index (open=%v): idx=%v err=%v", openTest, idx, err)
		}
		liveNewAmt := mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Type: comQuery},
				Message: &mysql.QueryPacket{Command: 0x03, Query: "INSERT INTO log (id, made, amount, mail) VALUES ('99999999-9999-4999-8999-000000000099', '2026-12-26', 99999, 'alice@example.com')"},
			},
		}
		slots, _, ok := extractMySQLShapeBucketLive(liveNewAmt, "", -1, dc, true, scope)
		if !ok {
			t.Fatalf("extract live new amount failed")
		}
		res := idx.Query(slots, integrations.ShapeBucketQueryOpts{
			Now:           liveNow,
			LoginHash:     loginH,
			RefuseUnclear: integrations.ShapeBucketRefuseUnclearAlways,
		})
		if !res.NeverRecorded || len(res.Candidates) != 0 {
			t.Fatalf("open=%v: new amount beside UUID+date must be NeverRecorded with 0 candidates, got %+v", openTest, res)
		}
	}

	// 5. Same-day 12-hex reads and writes refuse in 0 candidates under
	// ShapeBucketRefuseUnclearAlways.
	for _, isWrite := range []bool{false, true} {
		var hexRecs []*models.Mock
		var liveSQL string
		if isWrite {
			hexRecs = []*models.Mock{
				mkShapeBucketQueryMock("hx-1", "INSERT INTO log (id, made) VALUES ('a1b2c3d4e5f6', '2026-12-25')", "shop", "app", 0, "", ts),
				mkShapeBucketQueryMock("hx-2", "INSERT INTO log (id, made) VALUES ('123456abcdef', '2026-12-25')", "shop", "app", 0, "", ts),
			}
			liveSQL = "INSERT INTO log (id, made) VALUES ('fedcba654321', '2026-12-25')"
		} else {
			hexRecs = []*models.Mock{
				mkShapeBucketQueryMock("hxr-1", "SELECT val FROM log WHERE id = 'a1b2c3d4e5f6' AND made = '2026-12-25'", "shop", "app", 0, "v1", ts),
				mkShapeBucketQueryMock("hxr-2", "SELECT val FROM log WHERE id = '123456abcdef' AND made = '2026-12-25'", "shop", "app", 0, "v2", ts),
			}
			liveSQL = "SELECT val FROM log WHERE id = 'fedcba654321' AND made = '2026-12-25'"
		}
		hIdx, _, hErr := integrations.GetOrBuildShapeBucketIndex(context.Background(), newShapeBucketKeepDb(), integrations.ShapeBucketConfig{
			Kind:    models.MySQL,
			IsWrite: isWrite,
			Shape:   fmt.Sprintf("q:hex-sameday-%v", isWrite),
			Stream: func(_ context.Context, visit func(m *models.Mock) bool) error {
				for _, m := range hexRecs {
					if !visit(m) {
						break
					}
				}
				return nil
			},
			Extract: func(m *models.Mock) integrations.ShapeBucketExtracted {
				return extractMySQLShapeBucketRec(m, mysqlShapeBucketScope{})
			},
		})
		if hErr != nil || hIdx == nil || !hIdx.Complete {
			t.Fatalf("build hex-sameday index (write=%v): idx=%v err=%v", isWrite, hIdx, hErr)
		}
		hReq := mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Type: comQuery},
				Message: &mysql.QueryPacket{Command: 0x03, Query: liveSQL},
			},
		}
		hSlots, _, hOK := extractMySQLShapeBucketLive(hReq, "", -1, dc, isWrite, mysqlShapeBucketScope{})
		if !hOK {
			t.Fatalf("extract live hex failed")
		}
		hRes := hIdx.Query(hSlots, integrations.ShapeBucketQueryOpts{
			Now:           ts.Add(5 * time.Minute),
			LoginHash:     loginH,
			RefuseUnclear: integrations.ShapeBucketRefuseUnclearAlways,
		})
		if !hRes.NeverRecorded || len(hRes.Candidates) != 0 {
			t.Fatalf("same-day 12-hex (write=%v) must be NeverRecorded in 0 candidates, got %+v", isWrite, hRes)
		}
	}
}

type shapeBucketExactKeepDb struct {
	*shapeBucketKeepDb
}

func (d *shapeBucketExactKeepDb) ExactMatchingArmed() bool { return true }
func (d *shapeBucketExactKeepDb) BeforeFirstTest() bool    { return false }

func TestMySQLShapeBucketHydrateErrorAndByteEqualUnwindowed(t *testing.T) {
	ctx := context.Background()
	ts := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	const total = 300
	recs := make([]*models.Mock, 0, total)
	for i := 0; i < total; i++ {
		uid := fmt.Sprintf("11111111-2222-4333-8444-%012d", i+1)
		q := fmt.Sprintf("SELECT val FROM own WHERE id = '%s' AND made = '2026-12-27'", uid)
		recs = append(recs, mkShapeBucketQueryMock(fmt.Sprintf("he-%03d", i), q, "shop", "app", 0, fmt.Sprintf("v-%d", i), ts.Add(time.Duration(i)*time.Millisecond)))
	}
	db := &shapeBucketExactKeepDb{shapeBucketKeepDb: newShapeBucketKeepDb()}
	dc := &wire.DecodeContext{Database: "shop", Username: "app"}
	streamFn := func(_ context.Context, _ string, _ bool, visit func(m *models.Mock) bool) error {
		for _, m := range recs {
			if !visit(m) {
				break
			}
		}
		return nil
	}

	// 1) Transient hydration error (Class j / Q8) must ALWAYS fall back to
	// SlowPath, never hard-refuse.
	liveMovedQ := "SELECT val FROM own WHERE id = '11111111-2222-4333-8444-000000000001' AND made = '2026-12-28'"
	reqMoved := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Type: comQuery},
			Message: &mysql.QueryPacket{Command: 0x03, Query: liveMovedQ},
		},
	}
	errHydrate := errors.New("transient disk read error")
	hydrateCalls := 0
	resErr := mysqlRunShapeBucketQuery(
		ctx, nil, db, nil, reqMoved, liveMovedQ, -1, dc, false, true, "", false, nil, 0, "out|disk",
		streamFn, nil,
		func(_ string) (*models.Mock, error) {
			hydrateCalls++
			return nil, errHydrate
		},
	)
	if hydrateCalls == 0 {
		t.Fatalf("expected hydrateOne to be invoked under bigShapeNoWalk, got 0 calls (outcome=%v)", resErr.outcome)
	}
	if resErr.outcome != mysqlShapeBucketSlowPath {
		t.Fatalf("hydration error must fall back to SlowPath (never refuse), got outcome=%v", resErr.outcome)
	}

	// 2) Unwindowed (nil, nil) on a BYTE-EQUAL read (2026-12-27) must fall
	// back to SlowPath so cross-pause byte-equal reads stay visible .
	liveEqQ := "SELECT val FROM own WHERE id = '11111111-2222-4333-8444-000000000001' AND made = '2026-12-27'"
	reqEq := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Type: comQuery},
			Message: &mysql.QueryPacket{Command: 0x03, Query: liveEqQ},
		},
	}
	resEq := mysqlRunShapeBucketQuery(
		ctx, nil, db, nil, reqEq, liveEqQ, -1, dc, false, true, "", false, nil, 0, "out|disk",
		streamFn, nil,
		func(_ string) (*models.Mock, error) { return nil, nil },
	)
	if resEq.outcome != mysqlShapeBucketSlowPath {
		t.Fatalf("byte-equal unwindowed read must stay visible via SlowPath, got outcome=%v", resEq.outcome)
	}

	// 3) Unwindowed (nil, nil) on a MOVED-DATE read (2026-12-28) refuses in O(1).
	resMoved := mysqlRunShapeBucketQuery(
		ctx, nil, db, nil, reqMoved, liveMovedQ, -1, dc, false, true, "", false, nil, 0, "out|disk",
		streamFn, nil,
		func(_ string) (*models.Mock, error) { return nil, nil },
	)
	if resMoved.outcome != mysqlShapeBucketRefused {
		t.Fatalf("moved-date unwindowed read must refuse in O(1), got outcome=%v", resMoved.outcome)
	}

	// 4) canonicalizeMySQLInGroupSlots marks every slot in an unsorted (!valid)
	// IN group Unsafe so reordered lists never hit positional NeverRecorded.
	dateSlots := []integrations.ShapeBucketSlot{
		{Value: "2026-12-27", Class: integrations.ShapeBucketSlotDate},
		{Value: "2026-12-20", Class: integrations.ShapeBucketSlotDate},
	}
	canonicalizeMySQLInGroupSlots(dateSlots, [][]int{{0, 1}}, 0, false)
	if dateSlots[0].Class != integrations.ShapeBucketSlotUnsafe || dateSlots[1].Class != integrations.ShapeBucketSlotUnsafe {
		t.Fatalf("unsortable date IN group must mark all slots Unsafe, got %+v", dateSlots)
	}
	writeUUIDSlots := []integrations.ShapeBucketSlot{
		{Value: "11111111-2222-4333-8444-000000000001", Class: integrations.ShapeBucketSlotUUID},
		{Value: "laptop", Class: integrations.ShapeBucketSlotPlain},
	}
	canonicalizeMySQLInGroupSlots(writeUUIDSlots, [][]int{{0, 1}}, 0, true)
	if writeUUIDSlots[0].Class != integrations.ShapeBucketSlotUnsafe || writeUUIDSlots[1].Class != integrations.ShapeBucketSlotUnsafe {
		t.Fatalf("unsortable write-UUID IN group must mark all slots Unsafe, got %+v", writeUUIDSlots)
	}
}
