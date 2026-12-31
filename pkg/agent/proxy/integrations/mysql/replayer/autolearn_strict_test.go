package replayer_test

import (
	"context"
	"encoding/binary"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire/phase/query/preparedstmt"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func mkAutoLearnQueryMock(name, sqlText string, okRows uint64, at time.Time) *models.Mock {
	m := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.MySQL,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks", "connID": "c1", "database": "shop", "user": "root"},
			MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sqlText) + 1)}, Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Command: 0x03, Query: sqlText},
			}}},
			MySQLResponses: []mysql.Response{{PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Type: "OK"},
				Message: &mysql.OKPacket{AffectedRows: okRows},
			}}},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(2 * time.Millisecond),
		},
	}
	m.TestModeInfo.Lifetime = models.LifetimePerTest
	m.TestModeInfo.IsFiltered = true
	return m
}

func mkAutoLearnQueryLive(sqlText string) (mysql.Request, *wire.DecodeContext) {
	req := mysql.Request{PacketBundle: mysql.PacketBundle{
		Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sqlText) + 1)}, Type: "COM_QUERY"},
		Message: &mysql.QueryPacket{Command: 0x03, Query: sqlText},
	}}
	dctx := &wire.DecodeContext{
		Database: "shop",
		Username: "root",
	}
	return req, dctx
}

func mkAutoLearnExecMockWithAuth(name, sqlText string, params []mysql.Parameter, okRows uint64, at time.Time, dbName, user string) *models.Mock {
	m := mkMySQLExecMock(name, sqlText, params, okRows, at)
	m.Spec.Metadata["database"] = dbName
	m.Spec.Metadata["user"] = user
	return m
}

func mkAutoLearnExecLiveWithAuth(stmtID uint32, sqlText string, params []mysql.Parameter, dbName, user string) (mysql.Request, *wire.DecodeContext) {
	req, dctx := mkMySQLExecLive(stmtID, sqlText, params)
	dctx.Database = dbName
	dctx.Username = user
	return req, dctx
}

func persistAndReloadMySQLMocks(t *testing.T, mocks []*models.Mock, consumed []models.MockState) []*models.Mock {
	t.Helper()
	dir := t.TempDir()
	db := mockdb.New(zap.NewNop(), dir, "mocks")
	ctx := context.Background()
	origToDisk := make(map[string]string, len(mocks))
	for _, m := range mocks {
		cp := *m
		if err := db.InsertMock(ctx, &cp, "test-set-0"); err != nil {
			t.Fatalf("InsertMock(%s): %v", m.Name, err)
		}
		origToDisk[m.Name] = cp.Name
	}
	states := make(map[string]models.MockState, len(consumed))
	for _, st := range consumed {
		diskName := origToDisk[st.Name]
		if diskName == "" {
			diskName = st.Name
		}
		st.Name = diskName
		states[diskName] = st
	}
	if err := db.PersistMockNoise(ctx, "test-set-0", states); err != nil {
		t.Fatalf("PersistMockNoise: %v", err)
	}
	tsm, err := db.GetTestSetMocks(ctx, "test-set-0", time.Time{}, time.Time{}, nil, nil)
	if err != nil {
		t.Fatalf("GetTestSetMocks: %v", err)
	}
	all := append(tsm.Filtered, tsm.Unfiltered...)
	byName := make(map[string]*models.Mock, len(all))
	for _, m := range all {
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.TestModeInfo.IsFiltered = true
		byName[m.Name] = m
	}
	out := make([]*models.Mock, 0, len(mocks))
	for _, orig := range mocks {
		diskName := origToDisk[orig.Name]
		reloaded := byName[diskName]
		if reloaded == nil {
			t.Fatalf("reloaded mock %q (disk %q) missing", orig.Name, diskName)
		}
		reloaded.Name = orig.Name
		out = append(out, reloaded)
	}
	return out
}

func consumedNoiseByName(consumed []models.MockState, name string) map[string][]string {
	for _, st := range consumed {
		if st.Name == name {
			return st.ReqBodyNoise
		}
	}
	return nil
}

func okRowsOf(resp *mysql.Response) uint64 {
	if resp == nil {
		return 0
	}
	okp, _ := resp.Message.(*mysql.OKPacket)
	if okp == nil {
		return 0
	}
	return okp.AffectedRows
}

// TestMySQLAutoLearn_DetectionLearnsAndReplay2Passes verifies that under strict
// matching with --mock-noise-detection enabled, value-only drift on COM_STMT_EXECUTE
// and COM_QUERY (reads and writes, plain numbers, words, and JSON payloads) is
// served, records exact ReqBodyNoise field paths onto the consumed mock, emits
// one per-set notice, and passes on a second replay without --mock-noise-detection.
func TestMySQLAutoLearn_DetectionLearnsAndReplay2Passes(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	t0 := now.Add(-10 * time.Minute)
	winStart, winEnd := t0.Add(-time.Minute), t0.Add(time.Minute)

	cases := []struct {
		name      string
		isQuery   bool
		sql       string
		recSQL    string
		liveSQL1  string
		liveSQL2  string
		recParams []mysql.Parameter
		liveP1    []mysql.Parameter
		liveP2    []mysql.Parameter
		refuseP2  []mysql.Parameter
		wantPath  string
	}{
		{
			name: "exec_write_plain_number",
			sql:  "INSERT INTO autoamt_w(amount, city) VALUES (?, ?)",
			recParams: []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(67835)},
				{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
			},
			liveP1: []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(30126)},
				{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
			},
			liveP2: []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(88412)},
				{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
			},
			wantPath: "body.parameters.0.value",
		},
		{
			name: "exec_read_plain_number",
			sql:  "SELECT owner FROM autoamt_r WHERE amount < ? AND city = ?",
			recParams: []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(15717)},
				{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
			},
			liveP1: []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(73813)},
				{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
			},
			liveP2: []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(92114)},
				{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
			},
			wantPath: "body.parameters.0.value",
		},
		{
			name: "exec_write_plain_words",
			sql:  "INSERT INTO autonote_w(note, city) VALUES (?, ?)",
			recParams: []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "round garden quiet river"},
				{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
			},
			liveP1: []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "heavy market fresh basket"},
				{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
			},
			liveP2: []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "sharp ladder green mirror"},
				{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
			},
			wantPath: "body.parameters.0.value",
		},
		{
			name: "exec_read_plain_words",
			sql:  "SELECT owner FROM autonote_r WHERE note <> ? AND city = ?",
			recParams: []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "green table early window"},
				{Type: uint16(mysql.FieldTypeString), Value: "Delhi"},
			},
			liveP1: []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "plain ticket broad ladder"},
				{Type: uint16(mysql.FieldTypeString), Value: "Delhi"},
			},
			liveP2: []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "young forest clean bridge"},
				{Type: uint16(mysql.FieldTypeString), Value: "Delhi"},
			},
			wantPath: "body.parameters.0.value",
		},
		{
			name: "exec_write_json_value_drift",
			sql:  "INSERT INTO events_w(payload, city) VALUES (?, ?)",
			recParams: []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: `{"amount":4101,"tag":"alpha"}`},
				{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
			},
			liveP1: []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: `{"amount":4101,"tag":"beta"}`},
				{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
			},
			liveP2: []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: `{"amount":4101,"tag":"gamma"}`},
				{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
			},
			refuseP2: []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: `{"amount":9942,"tag":"gamma"}`},
				{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
			},
			wantPath: "body.parameters.0.value.tag",
		},
		{
			name:     "query_write_inline_number",
			isQuery:  true,
			recSQL:   "INSERT INTO marklit_w(order_no, city) VALUES (1001, 'Pune')",
			liveSQL1: "INSERT INTO marklit_w(order_no, city) VALUES (9001, 'Pune')",
			liveSQL2: "INSERT INTO marklit_w(order_no, city) VALUES (7001, 'Pune')",
			wantPath: "body.query.literals.0",
		},
		{
			name:     "query_read_inline_number",
			isQuery:  true,
			recSQL:   "SELECT owner FROM marklit_r WHERE order_no = 1001 AND city = 'Pune'",
			liveSQL1: "SELECT owner FROM marklit_r WHERE order_no = 9001 AND city = 'Pune'",
			liveSQL2: "SELECT owner FROM marklit_r WHERE order_no = 7001 AND city = 'Pune'",
			wantPath: "body.query.literals.0",
		},
		{
			name:     "query_write_inline_words",
			isQuery:  true,
			recSQL:   "INSERT INTO notes_lit(note, city) VALUES ('green river', 'Pune')",
			liveSQL1: "INSERT INTO notes_lit(note, city) VALUES ('quiet market', 'Pune')",
			liveSQL2: "INSERT INTO notes_lit(note, city) VALUES ('fresh basket', 'Pune')",
			wantPath: "body.query.literals.0",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var recMock *models.Mock
			if tc.isQuery {
				recMock = mkAutoLearnQueryMock("m1", tc.recSQL, 11, t0)
			} else {
				recMock = mkAutoLearnExecMockWithAuth("m1", tc.sql, tc.recParams, 11, t0, "shop", "root")
			}

			// Replay 1: --mock-noise-detection ON -> served + learns exact field path + notice.
			mm1 := makeFilledExactMySQLManager(t, "tc-1", []*models.Mock{recMock}, []*models.Mock{recMock}, winStart, winEnd)
			core, logs := observer.New(zapcore.InfoLevel)
			logger := zap.New(core)
			detectEng := replayer.NoiseEngineForTest(true, false)

			var req1 mysql.Request
			var dctx1 *wire.DecodeContext
			if tc.isQuery {
				req1, dctx1 = mkAutoLearnQueryLive(tc.liveSQL1)
			} else {
				req1, dctx1 = mkAutoLearnExecLiveWithAuth(1, tc.sql, tc.liveP1, "shop", "root")
			}
			resp1, ok1, miss1, err1 := replayer.MatchWithEngineForTest(context.Background(), logger, req1, mm1, dctx1, detectEng)
			if err1 != nil || !ok1 || okRowsOf(resp1) != 11 {
				t.Fatalf("replay 1 (--mock-noise-detection) failed: ok=%v rows=%d err=%v miss=%s", ok1, okRowsOf(resp1), err1, miss1)
			}
			consumed := mm1.GetConsumedMocks()
			noise := consumedNoiseByName(consumed, "m1")
			if _, has := noise[tc.wantPath]; !has {
				t.Fatalf("replay 1 learned noise = %v, want %q", noise, tc.wantPath)
			}
			if len(noise) != 1 {
				t.Fatalf("replay 1 learned unexpected extra paths: %v, want only %q", noise, tc.wantPath)
			}
			if logs.Len() == 0 {
				t.Errorf("expected one auto-learn notice in info logs, got none")
			}

			// Persist learned noise to mocks.yaml and reload for Replay 2 WITHOUT --mock-noise-detection.
			reloaded := persistAndReloadMySQLMocks(t, []*models.Mock{recMock}, consumed)
			mm2 := makeFilledExactMySQLManager(t, "tc-1", reloaded, reloaded, winStart, winEnd)
			var req2 mysql.Request
			var dctx2 *wire.DecodeContext
			if tc.isQuery {
				req2, dctx2 = mkAutoLearnQueryLive(tc.liveSQL2)
			} else {
				req2, dctx2 = mkAutoLearnExecLiveWithAuth(1, tc.sql, tc.liveP2, "shop", "root")
			}
			resp2, ok2, miss2, err2 := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req2, mm2, dctx2, nil)
			if err2 != nil || !ok2 || okRowsOf(resp2) != 11 {
				t.Fatalf("replay 2 (without --mock-noise-detection) failed: ok=%v rows=%d err=%v miss=%s", ok2, okRowsOf(resp2), err2, miss2)
			}
			if len(tc.refuseP2) > 0 {
				mm3 := makeFilledExactMySQLManager(t, "tc-1", reloaded, reloaded, winStart, winEnd)
				req3, dctx3 := mkAutoLearnExecLiveWithAuth(1, tc.sql, tc.refuseP2, "shop", "root")
				if _, ok3, _, err3 := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req3, mm3, dctx3, nil); err3 != nil || ok3 {
					t.Fatalf("replay 2 with changed neighboring JSON leaf must be REFUSED (ok=%v err=%v)", ok3, err3)
				}
			}
		})
	}
}

// TestMySQLAutoLearn_MultiUnusedOwnSameFieldsServedInOrder verifies that when
// the open test owns several unused recordings differing in the exact same
// field paths, --mock-noise-detection serves them in recorded order, emits only
// one notice per set, and replay 2 without the option passes for every call.
func TestMySQLAutoLearn_MultiUnusedOwnSameFieldsServedInOrder(t *testing.T) {
	t0 := time.Now().UTC().Truncate(time.Second).Add(-10 * time.Minute)
	winStart, winEnd := t0.Add(-time.Minute), t0.Add(time.Minute)
	const sqlText = "INSERT INTO items_w(amount, city) VALUES (?, ?)"

	m1 := mkAutoLearnExecMockWithAuth("m1", sqlText, []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeLongLong), Value: int64(101)},
		{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
	}, 1, t0, "shop", "root")
	m2 := mkAutoLearnExecMockWithAuth("m2", sqlText, []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeLongLong), Value: int64(102)},
		{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
	}, 2, t0.Add(10*time.Millisecond), "shop", "root")

	mm := makeFilledExactMySQLManager(t, "tc-multi", []*models.Mock{m1, m2}, []*models.Mock{m1, m2}, winStart, winEnd)
	core, logs := observer.New(zapcore.InfoLevel)
	logger := zap.New(core)
	detectEng := replayer.NoiseEngineForTest(true, false)

	req1, dctx1 := mkAutoLearnExecLiveWithAuth(1, sqlText, []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeLongLong), Value: int64(901)},
		{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
	}, "shop", "root")
	resp1, ok1, miss1, err1 := replayer.MatchWithEngineForTest(context.Background(), logger, req1, mm, dctx1, detectEng)
	if err1 != nil || !ok1 || okRowsOf(resp1) != 1 {
		t.Fatalf("call 1: ok=%v rows=%d err=%v miss=%s (want m1 rows=1)", ok1, okRowsOf(resp1), err1, miss1)
	}

	req2, dctx2 := mkAutoLearnExecLiveWithAuth(1, sqlText, []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeLongLong), Value: int64(902)},
		{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
	}, "shop", "root")
	resp2, ok2, miss2, err2 := replayer.MatchWithEngineForTest(context.Background(), logger, req2, mm, dctx2, detectEng)
	if err2 != nil || !ok2 || okRowsOf(resp2) != 2 {
		t.Fatalf("call 2: ok=%v rows=%d err=%v miss=%s (want m2 rows=2)", ok2, okRowsOf(resp2), err2, miss2)
	}

	// Exactly ONE notice per test set for this statement.
	if logs.Len() != 1 {
		t.Fatalf("expected exactly 1 per-set notice for 2 learned calls, got %d: %v", logs.Len(), logs.All())
	}

	consumed := mm.GetConsumedMocks()
	for _, name := range []string{"m1", "m2"} {
		noise := consumedNoiseByName(consumed, name)
		if _, has := noise["body.parameters.0.value"]; !has {
			t.Fatalf("%s learned noise = %v, want body.parameters.0.value", name, noise)
		}
	}

	// Replay 2 without --mock-noise-detection passes both calls in order.
	reloaded := persistAndReloadMySQLMocks(t, []*models.Mock{m1, m2}, consumed)
	mm2 := makeFilledExactMySQLManager(t, "tc-multi", reloaded, reloaded, winStart, winEnd)
	for i, amt := range []int64{701, 702} {
		req, dctx := mkAutoLearnExecLiveWithAuth(1, sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: amt},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		resp, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm2, dctx, nil)
		if err != nil || !ok || okRowsOf(resp) != uint64(i+1) {
			t.Fatalf("replay 2 call %d: ok=%v rows=%d err=%v miss=%s", i+1, ok, okRowsOf(resp), err, miss)
		}
	}
}

// TestMySQLAutoLearn_HardRefusalGuards verifies every non-learnable case stays
// strictly refused and learns nothing even when --mock-noise-detection is ON.
func TestMySQLAutoLearn_HardRefusalGuards(t *testing.T) {
	t0 := time.Now().UTC().Truncate(time.Second).Add(-10 * time.Minute)
	winStart, winEnd := t0.Add(-time.Minute), t0.Add(time.Minute)
	detectEng := replayer.NoiseEngineForTest(true, false)

	t.Run("who_different_user_refused", func(t *testing.T) {
		const q = "INSERT INTO autoamt_w(amount, city) VALUES (?, ?)"
		m := mkAutoLearnExecMockWithAuth("m-user", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(100)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0, "shop", "alice")
		mm := makeFilledExactMySQLManager(t, "tc-u", []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)
		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(999)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "bob")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng); err != nil || ok {
			t.Fatalf("different DB user must stay refused under detection (ok=%v err=%v)", ok, err)
		}
		if len(mm.GetConsumedMocks()) != 0 {
			t.Fatalf("refused call must learn/consume nothing: %v", mm.GetConsumedMocks())
		}
	})

	t.Run("who_different_database_refused", func(t *testing.T) {
		const q = "INSERT INTO autoamt_w(amount, city) VALUES (?, ?)"
		m := mkAutoLearnExecMockWithAuth("m-db", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(100)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0, "shop", "root")
		mm := makeFilledExactMySQLManager(t, "tc-db", []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)
		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(999)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "billing", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng); err != nil || ok {
			t.Fatalf("different database must stay refused under detection (ok=%v err=%v)", ok, err)
		}
	})

	t.Run("different_table_refused", func(t *testing.T) {
		m := mkAutoLearnQueryMock("m-tbl", "INSERT INTO orders_a(amount, city) VALUES (100, 'Pune')", 1, t0)
		mm := makeFilledExactMySQLManager(t, "tc-tbl", []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)
		req, dctx := mkAutoLearnQueryLive("INSERT INTO orders_b(amount, city) VALUES (999, 'Pune')")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng); err != nil || ok {
			t.Fatalf("different table must stay refused under detection (ok=%v err=%v)", ok, err)
		}
	})

	t.Run("different_operation_refused", func(t *testing.T) {
		m := mkAutoLearnQueryMock("m-op", "SELECT owner FROM orders_a WHERE amount = 100", 1, t0)
		mm := makeFilledExactMySQLManager(t, "tc-op", []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)
		req, dctx := mkAutoLearnQueryLive("DELETE FROM orders_a WHERE amount = 999")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng); err != nil || ok {
			t.Fatalf("different SQL operation must stay refused under detection (ok=%v err=%v)", ok, err)
		}
	})

	t.Run("different_column_list_refused", func(t *testing.T) {
		m := mkAutoLearnQueryMock("m-col", "INSERT INTO orders_a(amount, city) VALUES (100, 'Pune')", 1, t0)
		mm := makeFilledExactMySQLManager(t, "tc-col", []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)
		req, dctx := mkAutoLearnQueryLive("INSERT INTO orders_a(total, city) VALUES (999, 'Pune')")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng); err != nil || ok {
			t.Fatalf("different column list must stay refused under detection (ok=%v err=%v)", ok, err)
		}
	})

	t.Run("null_vs_nonnull_exec_refused", func(t *testing.T) {
		const q = "INSERT INTO autoamt_w(amount, city) VALUES (?, ?)"
		m := mkAutoLearnExecMockWithAuth("m-null", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(100)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0, "shop", "root")
		mm := makeFilledExactMySQLManager(t, "tc-null", []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)
		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeNULL), Value: nil},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng); err != nil || ok {
			t.Fatalf("NULL vs non-NULL must stay refused under detection (ok=%v err=%v)", ok, err)
		}
	})

	t.Run("type_mismatch_exec_string_vs_number_refused", func(t *testing.T) {
		const q = "INSERT INTO autoamt_w(amount, city) VALUES (?, ?)"
		m := mkAutoLearnExecMockWithAuth("m-type", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(100)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0, "shop", "root")
		mm := makeFilledExactMySQLManager(t, "tc-type", []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)
		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "not-a-number"},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng); err != nil || ok {
			t.Fatalf("string vs number type mismatch on EXEC must stay refused under detection (ok=%v err=%v)", ok, err)
		}
	})

	t.Run("type_mismatch_query_literal_string_vs_number_refused", func(t *testing.T) {
		m := mkAutoLearnQueryMock("m-qtype", "INSERT INTO marklit_w(order_no, city) VALUES (1001, 'Pune')", 1, t0)
		mm := makeFilledExactMySQLManager(t, "tc-qtype", []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)
		req, dctx := mkAutoLearnQueryLive("INSERT INTO marklit_w(order_no, city) VALUES ('not-a-number', 'Pune')")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng); err != nil || ok {
			t.Fatalf("string vs number type mismatch on COM_QUERY literal must stay refused under detection (ok=%v err=%v)", ok, err)
		}
	})

	t.Run("json_param_type_mismatch_refused", func(t *testing.T) {
		const q = "INSERT INTO events_w(payload, city) VALUES (?, ?)"
		m := mkAutoLearnExecMockWithAuth("m-jtype", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"amount":100,"city":"Pune"}`},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0, "shop", "root")
		mm := makeFilledExactMySQLManager(t, "tc-jtype", []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)
		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"amount":"bad","city":"Pune"}`},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng); err != nil || ok {
			t.Fatalf("JSON value type mismatch must stay refused under detection (ok=%v err=%v)", ok, err)
		}
	})

	t.Run("known_recorded_value_of_another_recording_swap_refused", func(t *testing.T) {
		const q = "INSERT INTO swapamt_w(amount, city) VALUES (?, ?)"
		m1 := mkAutoLearnExecMockWithAuth("m-swap-1", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(5213)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0, "shop", "root")
		m2 := mkAutoLearnExecMockWithAuth("m-swap-2", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(5226)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 2, t0.Add(time.Minute), "shop", "root")

		// Open test owns only m1; m2 is in the recorded set for another test.
		mm := makeFilledExactMySQLManager(t, "tc-swap-1", []*models.Mock{m1, m2}, []*models.Mock{m1}, winStart, winEnd)
		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(5226)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng); err != nil || ok {
			t.Fatalf("live value equal to another recording's value (swap) must stay refused under detection (ok=%v err=%v)", ok, err)
		}
		if len(mm.GetConsumedMocks()) != 0 {
			t.Fatalf("refused swap must learn nothing: %v", mm.GetConsumedMocks())
		}
	})

	t.Run("known_recorded_field_value_even_with_different_city_refused", func(t *testing.T) {
		const q = "INSERT INTO swapamt_w(amount, city) VALUES (?, ?)"
		m1 := mkAutoLearnExecMockWithAuth("m-swap-a", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(5213)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0, "shop", "root")
		m2 := mkAutoLearnExecMockWithAuth("m-swap-b", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(5226)},
			{Type: uint16(mysql.FieldTypeString), Value: "Delhi"},
		}, 2, t0.Add(time.Minute), "shop", "root")

		mm := makeFilledExactMySQLManager(t, "tc-swap-a", []*models.Mock{m1, m2}, []*models.Mock{m1}, winStart, winEnd)
		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(5226)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng); err != nil || ok {
			t.Fatalf("live field value equal to another recording's value at that field must stay refused (ok=%v err=%v)", ok, err)
		}
	})

	t.Run("ambiguous_multi_recording_differing_in_different_fields_refused", func(t *testing.T) {
		const q = "INSERT INTO ambig_w(amount, city) VALUES (?, ?)"
		m1 := mkAutoLearnExecMockWithAuth("m-ambig-1", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(100)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0, "shop", "root")
		m2 := mkAutoLearnExecMockWithAuth("m-ambig-2", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(999)},
			{Type: uint16(mysql.FieldTypeString), Value: "Delhi"},
		}, 2, t0.Add(10*time.Millisecond), "shop", "root")
		mm := makeFilledExactMySQLManager(t, "tc-ambig", []*models.Mock{m1, m2}, []*models.Mock{m1, m2}, winStart, winEnd)
		// Live (999, "Pune") differs from m1 in param 0 and from m2 in param 1.
		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(999)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng); err != nil || ok {
			t.Fatalf("ambiguous recordings differing in different fields must stay refused (ok=%v err=%v)", ok, err)
		}
	})

	t.Run("multi_recording_subset_diff_picks_fewest_fields_and_marks_only_changed", func(t *testing.T) {
		const q = "INSERT INTO ambig2_w(amount, city) VALUES (?, ?)"
		m1 := mkAutoLearnExecMockWithAuth("m-sub-1", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(100)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 11, t0, "shop", "root")
		m2 := mkAutoLearnExecMockWithAuth("m-sub-2", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(200)},
			{Type: uint16(mysql.FieldTypeString), Value: "Delhi"},
		}, 22, t0.Add(10*time.Millisecond), "shop", "root")
		mm := makeFilledExactMySQLManager(t, "tc-sub", []*models.Mock{m1, m2}, []*models.Mock{m1, m2}, winStart, winEnd)
		// Live (777, "Pune") differs from m1 in {param 0} (1 field) and from m2 in {param 0, param 1} (2 fields):
		// m1 is the unique fewest-diff match and only body.parameters.0.value is marked.
		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(777)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		resp, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng)
		if err != nil || !ok || okRowsOf(resp) != 11 {
			t.Fatalf("unique fewest-diff recording m1 must be served: ok=%v rows=%d err=%v miss=%s", ok, okRowsOf(resp), err, miss)
		}
		consumed := mm.GetConsumedMocks()
		gotM1 := consumedNoiseByName(consumed, "m-sub-1")
		if len(gotM1) != 1 {
			t.Fatalf("expected only body.parameters.0.value marked on m1, got %v", gotM1)
		}
		if _, okPath := gotM1["body.parameters.0.value"]; !okPath {
			t.Fatalf("expected body.parameters.0.value marked on m1, got %v", gotM1)
		}
		if gotM2 := consumedNoiseByName(consumed, "m-sub-2"); len(gotM2) != 0 {
			t.Fatalf("m2 must stay unmarked, got %v", gotM2)
		}
	})

	t.Run("multi_row_order_items_exec_and_comquery_learn_and_replay2_passes", func(t *testing.T) {
		const execSQL = "INSERT INTO order_items(order_no, sku, qty) VALUES (?, ?, ?)"
		m1 := mkAutoLearnExecMockWithAuth("m-ord-1", execSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(48213)},
			{Type: uint16(mysql.FieldTypeString), Value: "SKU-A"},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)},
		}, 11, t0, "shop", "root")
		m2 := mkAutoLearnExecMockWithAuth("m-ord-2", execSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(48213)},
			{Type: uint16(mysql.FieldTypeString), Value: "SKU-B"},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(2)},
		}, 22, t0.Add(10*time.Millisecond), "shop", "root")
		mm := makeFilledExactMySQLManager(t, "tc-ord-exec", []*models.Mock{m1, m2}, []*models.Mock{m1, m2}, winStart, winEnd)

		itemReq1, d1 := mkAutoLearnExecLiveWithAuth(1, execSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(90417)},
			{Type: uint16(mysql.FieldTypeString), Value: "SKU-A"},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)},
		}, "shop", "root")
		resp1, ok1, miss1, err1 := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), itemReq1, mm, d1, detectEng)
		if err1 != nil || !ok1 || okRowsOf(resp1) != 11 {
			t.Fatalf("exec order item 1 must match m1: ok=%v rows=%d err=%v miss=%s", ok1, okRowsOf(resp1), err1, miss1)
		}
		itemReq2, d2 := mkAutoLearnExecLiveWithAuth(1, execSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(90417)},
			{Type: uint16(mysql.FieldTypeString), Value: "SKU-B"},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(2)},
		}, "shop", "root")
		resp2, ok2, miss2, err2 := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), itemReq2, mm, d2, detectEng)
		if err2 != nil || !ok2 || okRowsOf(resp2) != 22 {
			t.Fatalf("exec order item 2 must match m2: ok=%v rows=%d err=%v miss=%s", ok2, okRowsOf(resp2), err2, miss2)
		}
		// Replay-2 WITHOUT --mock-noise-detection on persisted learned marks must pass both items.
		offEng := replayer.NoiseEngineForTest(false, false)
		reloadedExec := persistAndReloadMySQLMocks(t, []*models.Mock{m1, m2}, mm.GetConsumedMocks())
		mm2 := makeFilledExactMySQLManager(t, "tc-ord-exec-replay2", reloadedExec, reloadedExec, winStart, winEnd)
		r1b, d1b := mkAutoLearnExecLiveWithAuth(1, execSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(77711)},
			{Type: uint16(mysql.FieldTypeString), Value: "SKU-A"},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)},
		}, "shop", "root")
		resp1b, ok1b, miss1b, err1b := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), r1b, mm2, d1b, offEng)
		if err1b != nil || !ok1b || okRowsOf(resp1b) != 11 {
			t.Fatalf("replay-2 exec item 1 must pass without option: ok=%v rows=%d err=%v miss=%s", ok1b, okRowsOf(resp1b), err1b, miss1b)
		}
		r2b, d2b := mkAutoLearnExecLiveWithAuth(1, execSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(77711)},
			{Type: uint16(mysql.FieldTypeString), Value: "SKU-B"},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(2)},
		}, "shop", "root")
		resp2b, ok2b, miss2b, err2b := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), r2b, mm2, d2b, offEng)
		if err2b != nil || !ok2b || okRowsOf(resp2b) != 22 {
			t.Fatalf("replay-2 exec item 2 must pass without option: ok=%v rows=%d err=%v miss=%s", ok2b, okRowsOf(resp2b), err2b, miss2b)
		}

		// Same two-item order via COM_QUERY inline literals.
		qm1 := mkAutoLearnQueryMock("m-qord-1", "INSERT INTO order_items(order_no, sku, qty) VALUES (48213, 'SKU-A', 1)", 31, t0)
		qm2 := mkAutoLearnQueryMock("m-qord-2", "INSERT INTO order_items(order_no, sku, qty) VALUES (48213, 'SKU-B', 2)", 32, t0.Add(10*time.Millisecond))
		qmm := makeFilledExactMySQLManager(t, "tc-ord-q", []*models.Mock{qm1, qm2}, []*models.Mock{qm1, qm2}, winStart, winEnd)
		qr1, qd1 := mkAutoLearnQueryLive("INSERT INTO order_items(order_no, sku, qty) VALUES (90417, 'SKU-A', 1)")
		qresp1, qok1, qmiss1, qerr1 := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), qr1, qmm, qd1, detectEng)
		if qerr1 != nil || !qok1 || okRowsOf(qresp1) != 31 {
			t.Fatalf("COM_QUERY order item 1 must match qm1: ok=%v rows=%d err=%v miss=%s", qok1, okRowsOf(qresp1), qerr1, qmiss1)
		}
		qr2, qd2 := mkAutoLearnQueryLive("INSERT INTO order_items(order_no, sku, qty) VALUES (90417, 'SKU-B', 2)")
		qresp2, qok2, qmiss2, qerr2 := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), qr2, qmm, qd2, detectEng)
		if qerr2 != nil || !qok2 || okRowsOf(qresp2) != 32 {
			t.Fatalf("COM_QUERY order item 2 must match qm2: ok=%v rows=%d err=%v miss=%s", qok2, okRowsOf(qresp2), qerr2, qmiss2)
		}
		reloadedQ := persistAndReloadMySQLMocks(t, []*models.Mock{qm1, qm2}, qmm.GetConsumedMocks())
		qmm2 := makeFilledExactMySQLManager(t, "tc-ord-q-replay2", reloadedQ, reloadedQ, winStart, winEnd)
		qr1b, qd1b := mkAutoLearnQueryLive("INSERT INTO order_items(order_no, sku, qty) VALUES (77711, 'SKU-A', 1)")
		qresp1b, qok1b, qmiss1b, qerr1b := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), qr1b, qmm2, qd1b, offEng)
		if qerr1b != nil || !qok1b || okRowsOf(qresp1b) != 31 {
			t.Fatalf("replay-2 COM_QUERY item 1 must pass without option: ok=%v rows=%d err=%v miss=%s", qok1b, okRowsOf(qresp1b), qerr1b, qmiss1b)
		}
		qr2b, qd2b := mkAutoLearnQueryLive("INSERT INTO order_items(order_no, sku, qty) VALUES (77711, 'SKU-B', 2)")
		qresp2b, qok2b, qmiss2b, qerr2b := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), qr2b, qmm2, qd2b, offEng)
		if qerr2b != nil || !qok2b || okRowsOf(qresp2b) != 32 {
			t.Fatalf("replay-2 COM_QUERY item 2 must pass without option: ok=%v rows=%d err=%v miss=%s", qok2b, okRowsOf(qresp2b), qerr2b, qmiss2b)
		}
	})

	t.Run("large_19_digit_json_id_and_company_id_refused", func(t *testing.T) {
		const compSQL = "INSERT INTO orders(company_id, note) VALUES (?, ?)"
		mc := mkAutoLearnExecMockWithAuth("m-comp", compSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "acme"},
			{Type: uint16(mysql.FieldTypeString), Value: "ok"},
		}, 1, t0, "shop", "root")
		mmc := makeFilledExactMySQLManager(t, "tc-comp", []*models.Mock{mc}, []*models.Mock{mc}, winStart, winEnd)
		rc, dc := mkAutoLearnExecLiveWithAuth(1, compSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "beta"},
			{Type: uint16(mysql.FieldTypeString), Value: "ok"},
		}, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), rc, mmc, dc, detectEng); err != nil || ok {
			t.Fatalf("company_id identity column must stay refused (ok=%v err=%v)", ok, err)
		}

		// Two 19-digit JSON integers differing only in the last digit: must NOT
		// compare equal as float64 and must hit the known-value check.
		const jSQL = "INSERT INTO jids(payload) VALUES (?)"
		mj1 := mkAutoLearnExecMockWithAuth("m-jid-1", jSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"ref":900719925474099301}`},
		}, 1, t0, "shop", "root")
		mj2 := mkAutoLearnExecMockWithAuth("m-jid-2", jSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"ref":900719925474099302}`},
		}, 2, t0.Add(10*time.Millisecond), "shop", "root")
		mmj := makeFilledExactMySQLManager(t, "tc-jid", []*models.Mock{mj1, mj2}, []*models.Mock{mj1}, winStart, winEnd)
		rj, dj := mkAutoLearnExecLiveWithAuth(1, jSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"ref":900719925474099302}`},
		}, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), rj, mmj, dj, detectEng); err != nil || ok {
			t.Fatalf("19-digit JSON integer known from another recording must stay refused (ok=%v err=%v)", ok, err)
		}
	})
}

// TestMySQLAutoLearn_WithoutOptionRefusesAndNamesRealFieldPath verifies that
// without --mock-noise-detection, changed business values remain refused and
// the refusal message includes an actionable marking line naming the real
// differing field path (not a hardcoded index 0).
func TestMySQLAutoLearn_WithoutOptionRefusesAndNamesRealFieldPath(t *testing.T) {
	t0 := time.Now().UTC().Truncate(time.Second).Add(-10 * time.Minute)
	winStart, winEnd := t0.Add(-time.Minute), t0.Add(time.Minute)

	t.Run("exec_param_0_refused_with_real_path_hint", func(t *testing.T) {
		const q = "INSERT INTO bizamt_w(amount, city) VALUES (?, ?)"
		m := mkAutoLearnExecMockWithAuth("m-biz-0", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(4101)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0, "shop", "root")
		mm := makeFilledExactMySQLManager(t, "tc-biz-0", []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)
		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(8307)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		_, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, nil)
		if err != nil || ok {
			t.Fatalf("without --mock-noise-detection, business value drift must stay refused (ok=%v err=%v)", ok, err)
		}
		if !strings.Contains(miss, "- body.parameters.0.value") {
			t.Fatalf("refusal hint must name '- body.parameters.0.value', got: %s", miss)
		}
	})

	t.Run("exec_param_1_refused_with_real_path_hint", func(t *testing.T) {
		const q = "INSERT INTO bizamt_w(city, amount) VALUES (?, ?)"
		m := mkAutoLearnExecMockWithAuth("m-biz-1", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(4101)},
		}, 1, t0, "shop", "root")
		mm := makeFilledExactMySQLManager(t, "tc-biz-1", []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)
		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(8307)},
		}, "shop", "root")
		_, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, nil)
		if err != nil || ok {
			t.Fatalf("without --mock-noise-detection, business value drift must stay refused (ok=%v err=%v)", ok, err)
		}
		if !strings.Contains(miss, "- body.parameters.1.value") {
			t.Fatalf("refusal hint must name real field path '- body.parameters.1.value', got: %s", miss)
		}
	})

	t.Run("query_literal_1_refused_with_real_path_hint", func(t *testing.T) {
		m := mkAutoLearnQueryMock("m-lit-1", "INSERT INTO marklit_w(city, order_no) VALUES ('Pune', 1001)", 1, t0)
		mm := makeFilledExactMySQLManager(t, "tc-lit-1", []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)
		req, dctx := mkAutoLearnQueryLive("INSERT INTO marklit_w(city, order_no) VALUES ('Pune', 9001)")
		_, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, nil)
		if err != nil || ok {
			t.Fatalf("without --mock-noise-detection, literal drift must stay refused (ok=%v err=%v)", ok, err)
		}
		if !strings.Contains(miss, "- body.query.literals.1") {
			t.Fatalf("refusal hint must name real field path '- body.query.literals.1', got: %s", miss)
		}
	})
}

// TestMySQLAutoLearn_IndexBuiltOnceAcrossWindowsAndIncompleteCached verifies:
//   - Two test windows in one staged set trigger exactly ONE index build and
//     ZERO second-round disk loads across window close/open.
//   - An incomplete (over-cap) set fails closed AND caches the incomplete
//     result so subsequent calls trigger ZERO rebuilds.
func TestMySQLAutoLearn_IndexBuiltOnceAcrossWindowsAndIncompleteCached(t *testing.T) {
	t0 := time.Now().UTC().Truncate(time.Second).Add(-10 * time.Minute)
	const q = "SELECT id FROM autoamt_w WHERE amount = ? AND city = ?"
	m1 := mkAutoLearnExecMockWithAuth("m-win-1", q, []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1101)},
		{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
	}, 11, t0, "shop", "root")
	m2 := mkAutoLearnExecMockWithAuth("m-win-2", q, []mysql.Parameter{
		{Type: uint16(mysql.FieldTypeLongLong), Value: int64(2202)},
		{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
	}, 22, t0.Add(10*time.Second), "shop", "root")
	allMocks := []*models.Mock{m1, m2}

	t.Run("two_windows_one_set_zero_second_round_disk_loads", func(t *testing.T) {
		var diskLoads atomic.Int64
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, mk := range allMocks {
				m := mk
				if !visit(m.Name, func() (*models.Mock, error) {
					diskLoads.Add(1)
					return m, nil
				}) {
					return nil
				}
			}
			return nil
		})
		win1Start, win1End := t0.Add(-time.Second), t0.Add(2*time.Second)
		win2Start, win2End := t0.Add(9*time.Second), t0.Add(12*time.Second)
		mm.SetMocksWithWindow(allMocks, nil, models.BaseTime, win2End)
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: win1Start, End: win1End},
			{TestCase: "tc-2", Start: win2Start, End: win2End},
		})

		detectEng := replayer.NoiseEngineForTest(true, false)
		buildsBefore := replayer.AutoLearnIndexBuildCountForTest()

		// Window 1
		mm.SetMocksWithWindow([]*models.Mock{m1}, nil, win1Start, win1End)
		mm.ServeExactTest("tc-1", []*models.Mock{m1})
		req1, dctx1 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(5501)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		resp1, ok1, miss1, err1 := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req1, mm, dctx1, detectEng)
		if err1 != nil || !ok1 || okRowsOf(resp1) != 11 {
			t.Fatalf("window 1 auto-learn failed: ok=%v rows=%d err=%v miss=%s", ok1, okRowsOf(resp1), err1, miss1)
		}
		buildsAfterW1 := replayer.AutoLearnIndexBuildCountForTest()
		loadsAfterW1 := diskLoads.Load()
		if buildsAfterW1-buildsBefore != 1 {
			t.Fatalf("expected exactly 1 index build in window 1, got %d", buildsAfterW1-buildsBefore)
		}

		// Close window 1 (return to outside-of-test pool) and open window 2
		// within the SAME staged set.
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.SetMocksWithWindow([]*models.Mock{m2}, nil, win2Start, win2End)
		mm.ServeExactTest("tc-2", []*models.Mock{m2})
		req2, dctx2 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(6602)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		resp2, ok2, miss2, err2 := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req2, mm, dctx2, detectEng)
		if err2 != nil || !ok2 || okRowsOf(resp2) != 22 {
			t.Fatalf("window 2 auto-learn failed: ok=%v rows=%d err=%v miss=%s", ok2, okRowsOf(resp2), err2, miss2)
		}
		if got := replayer.AutoLearnIndexBuildCountForTest() - buildsBefore; got != 1 {
			t.Fatalf("expected 0 rebuilds in window 2 (total builds=1), got %d", got)
		}
		if got := diskLoads.Load() - loadsAfterW1; got != 0 {
			t.Fatalf("expected 0 second-round disk loads in window 2, got %d", got)
		}
	})

	t.Run("incomplete_set_fails_closed_and_is_cached_without_rescan", func(t *testing.T) {
		restore := replayer.SetAutoLearnIndexMaxMocksForTest(1)
		defer restore()

		var diskLoads atomic.Int64
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, mk := range allMocks {
				m := mk
				if !visit(m.Name, func() (*models.Mock, error) {
					diskLoads.Add(1)
					return m, nil
				}) {
					return nil
				}
			}
			return nil
		})
		winStart, winEnd := t0.Add(-time.Second), t0.Add(2*time.Second)
		mm.SetMocksWithWindow([]*models.Mock{m1}, nil, models.BaseTime, winEnd)
		mm.SetMocksWithWindow([]*models.Mock{m1}, nil, winStart, winEnd)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "tc-cap", Start: winStart, End: winEnd}})
		mm.ServeExactTest("tc-cap", []*models.Mock{m1})

		detectEng := replayer.NoiseEngineForTest(true, false)
		buildsBefore := replayer.AutoLearnIndexBuildCountForTest()
		for i := 0; i < 3; i++ {
			req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(9000 + i)},
				{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
			}, "shop", "root")
			_, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng)
			if err != nil || ok {
				t.Fatalf("call %d on incomplete/capped set must fail closed (ok=%v err=%v)", i, ok, err)
			}
		}
		if got := replayer.AutoLearnIndexBuildCountForTest() - buildsBefore; got != 1 {
			t.Fatalf("incomplete index must be cached (1 build total across 3 calls), got %d", got)
		}
	})
}

// TestMySQLAutoLearn_KnownFromEarlierResponseAndSpilledHydration verifies that
// values known from an earlier recorded response (including short integers in
// a MySQL TextResultSet and >= 8 KiB spilled hydrated responses) or from the
// open test's inbound request (including short <6-char values like "8307",
// "Goa", and "vip") are never learned as noise.
func TestMySQLAutoLearn_KnownFromEarlierResponseAndSpilledHydration(t *testing.T) {
	t0 := time.Now().UTC().Truncate(time.Second).Add(-10 * time.Minute)
	winStart, winEnd := t0.Add(-time.Minute), t0.Add(time.Minute)
	const insertSQL = "INSERT INTO order_items(price, city) VALUES (?, ?)"

	t.Run("short_int_known_from_earlier_mysql_text_resultset_refused", func(t *testing.T) {
		earlierSelect := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    "m-earlier-products",
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "mocks", "connID": "c1", "database": "shop", "user": "root"},
				MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: "COM_QUERY"},
					Message: &mysql.QueryPacket{Command: 0x03, Query: "SELECT price FROM products"},
				}}},
				MySQLResponses: []mysql.Response{{PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{Type: "TextResultSet"},
					Message: &mysql.TextResultSet{
						Rows: []*mysql.TextRow{{
							Values: []mysql.ColumnEntry{{Type: mysql.FieldTypeLong, Value: "4242"}},
						}},
					},
				}}},
				ReqTimestampMock: t0.Add(-5 * time.Second),
				ResTimestampMock: t0.Add(-4 * time.Second),
			},
		}
		earlierSelect.TestModeInfo.Lifetime = models.LifetimePerTest
		earlierSelect.TestModeInfo.IsFiltered = true

		targetInsert := mkAutoLearnExecMockWithAuth("m-insert", insertSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1999)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0, "shop", "root")

		mm := makeFilledExactMySQLManager(t, "tc-resp-short", []*models.Mock{earlierSelect, targetInsert}, []*models.Mock{targetInsert}, winStart, winEnd)
		detectEng := replayer.NoiseEngineForTest(true, false)
		req, dctx := mkAutoLearnExecLiveWithAuth(1, insertSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(4242)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		_, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng)
		if err != nil || ok {
			t.Fatalf("short int 4242 known from earlier MySQL response must NEVER be learned (ok=%v err=%v)", ok, err)
		}
	})

	t.Run("large_8kib_spilled_response_hydrated_and_refused", func(t *testing.T) {
		padding := strings.Repeat("x", 9*1024)
		largeBody := fmt.Sprintf(`{"pad":"%s","products":[{"id":1,"price":4242}]}`, padding)
		spilledHTTP := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    "m-spilled-catalog",
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: t0.Add(-5 * time.Second),
				ResTimestampMock: t0.Add(-4 * time.Second),
			},
		}
		spilledHTTP.SetResponseHydrator(func() (*models.HTTPResp, []models.MongoResponse, error) {
			return &models.HTTPResp{StatusCode: 200, Body: largeBody}, nil, nil
		})
		if !spilledHTTP.HasSpilledResponse() {
			t.Fatal("fixture must have HasSpilledResponse() == true")
		}

		targetInsert := mkAutoLearnExecMockWithAuth("m-insert-spilled", insertSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1999)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0, "shop", "root")

		mm := makeFilledExactMySQLManager(t, "tc-resp-spilled", []*models.Mock{spilledHTTP, targetInsert}, []*models.Mock{targetInsert}, winStart, winEnd)
		detectEng := replayer.NoiseEngineForTest(true, false)
		req, dctx := mkAutoLearnExecLiveWithAuth(1, insertSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(4242)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		_, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng)
		if err != nil || ok {
			t.Fatalf("short int 4242 inside >=8KiB spilled response must be hydrated and NEVER learned (ok=%v err=%v)", ok, err)
		}
		if !spilledHTTP.HasSpilledResponse() {
			t.Fatalf("resident spilled mock must stay spilled (hydration must run on ShallowCopy)")
		}
	})

	t.Run("short_inbound_known_values_refused", func(t *testing.T) {
		const sqlStmt = "INSERT INTO orders(amount, city, tier) VALUES (?, ?, ?)"
		cases := []struct {
			name   string
			recP   []mysql.Parameter
			liveP  []mysql.Parameter
			inJSON string
		}{
			{
				name: "short_int_8307",
				recP: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeLongLong), Value: int64(4101)},
					{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
					{Type: uint16(mysql.FieldTypeString), Value: "std"},
				},
				liveP: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeLongLong), Value: int64(8307)},
					{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
					{Type: uint16(mysql.FieldTypeString), Value: "std"},
				},
				inJSON: `{"amount":8307,"city":"Pune","tier":"std"}`,
			},
			{
				name: "short_word_Goa",
				recP: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeLongLong), Value: int64(4101)},
					{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
					{Type: uint16(mysql.FieldTypeString), Value: "std"},
				},
				liveP: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeLongLong), Value: int64(4101)},
					{Type: uint16(mysql.FieldTypeString), Value: "Goa"},
					{Type: uint16(mysql.FieldTypeString), Value: "std"},
				},
				inJSON: `{"amount":4101,"city":"Goa","tier":"std"}`,
			},
			{
				name: "short_word_vip",
				recP: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeLongLong), Value: int64(4101)},
					{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
					{Type: uint16(mysql.FieldTypeString), Value: "std"},
				},
				liveP: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeLongLong), Value: int64(4101)},
					{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
					{Type: uint16(mysql.FieldTypeString), Value: "vip"},
				},
				inJSON: `{"amount":4101,"city":"Pune","tier":"vip"}`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				m := mkAutoLearnExecMockWithAuth("m-in-"+tc.name, sqlStmt, tc.recP, 1, t0, "shop", "root")
				mm := makeFilledExactMySQLManager(t, "tc-in-"+tc.name, []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)
				ks := dynamicval.NewKnownSet()
				ks.AddInboundTokensFromText(tc.inJSON)
				ks.Freeze()
				mm.SetInboundOrigin(ks, false)

				detectEng := replayer.NoiseEngineForTest(true, false)
				req, dctx := mkAutoLearnExecLiveWithAuth(1, sqlStmt, tc.liveP, "shop", "root")
				_, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng)
				if err != nil || ok {
					t.Fatalf("short inbound-known value (%s) must be vetoed via HasInboundFieldValue (ok=%v err=%v)", tc.name, ok, err)
				}
			})
		}
	})
}

// TestMySQLAutoLearn_NoOpenTestAndIneligibleMocksFailClosed verifies:
//   - Outside any open test window, when LearnEnded is set, or for concurrent,
//     reusable, config, or identity-column mocks, auto-learning stays shut.
//   - Equal recordings beat look-alikes in d1, d1, d2 order for reads (1, 1, 2)
//     and writes (1, refused, 2) even with --mock-noise-detection enabled.
//   - Email/PII JSON map keys are never emitted in refusal hints or info logs.
func TestMySQLAutoLearn_NoOpenTestAndIneligibleMocksFailClosed(t *testing.T) {
	t0 := time.Now().UTC().Truncate(time.Second).Add(-10 * time.Minute)
	winStart, winEnd := t0.Add(-time.Minute), t0.Add(time.Minute)

	t.Run("no_open_test_window_fails_closed", func(t *testing.T) {
		const q = "INSERT INTO autoamt_w(amount, city) VALUES (?, ?)"
		m := mkAutoLearnExecMockWithAuth("m-out", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1101)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0, "shop", "root")
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			visit(m.Name, func() (*models.Mock, error) { return m, nil })
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{m}, nil, models.BaseTime, t0.Add(time.Minute))
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "tc-1", Start: t0.Add(-time.Minute), End: t0.Add(time.Minute)}})
		mm.ServeExactPool(models.PoolKeyNone, []string{m.Name})

		buildsBefore := replayer.AutoLearnIndexBuildCountForTest()
		detectEng := replayer.NoiseEngineForTest(true, false)
		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(9999)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		_, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng)
		if err != nil {
			t.Fatalf("unexpected error with no open test window: %v", err)
		}
		if got := replayer.AutoLearnIndexBuildCountForTest() - buildsBefore; got != 0 {
			t.Fatalf("auto-learn door must stay shut with no open test window (builds=%d)", got)
		}
		if ok {
			if noise := consumedNoiseByName(mm.GetConsumedMocks(), m.Name); len(noise) > 0 {
				t.Fatalf("auto-learn must never learn noise with no open test window, got %v", noise)
			}
		}
	})

	t.Run("concurrent_mock_refused", func(t *testing.T) {
		const q = "INSERT INTO autoamt_w(amount, city) VALUES (?, ?)"
		m := mkAutoLearnExecMockWithAuth("m-conc", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1101)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0, "shop", "root")
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			visit(m.Name, func() (*models.Mock, error) { return m, nil })
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{m}, nil, models.BaseTime, winEnd)
		mm.SetMocksWithWindow([]*models.Mock{m}, nil, winStart, winEnd)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "tc-conc", Start: winStart, End: winEnd}})
		// Stage m as a concurrent neighbour candidate (not owned by tc-conc).
		mm.ServeExactTestConcurrent("tc-conc", nil, []*models.Mock{m})

		detectEng := replayer.NoiseEngineForTest(true, false)
		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(9999)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		_, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng)
		if err != nil || ok {
			t.Fatalf("concurrent neighbour mock must never be auto-learned (ok=%v err=%v)", ok, err)
		}
	})

	t.Run("learn_ended_fails_closed", func(t *testing.T) {
		const q = "INSERT INTO autoamt_w(amount, city) VALUES (?, ?)"
		m := mkAutoLearnExecMockWithAuth("m-ended", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1101)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0, "shop", "root")
		mm := makeFilledExactMySQLManager(t, "tc-ended", []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)
		mm.SetLearnEnded(true)

		buildsBefore := replayer.AutoLearnIndexBuildCountForTest()
		detectEng := replayer.NoiseEngineForTest(true, false)
		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(9999)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		_, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng)
		if err != nil || ok {
			t.Fatalf("with LearnEnded=true, auto-learn must stay shut (ok=%v err=%v)", ok, err)
		}
		if got := replayer.AutoLearnIndexBuildCountForTest() - buildsBefore; got != 0 {
			t.Fatalf("expected 0 auto-learn builds when LearnEnded=true, got %d", got)
		}
	})

	t.Run("identity_column_and_json_key_refused", func(t *testing.T) {
		const qCol = "INSERT INTO audit_events(user_id, city) VALUES (?, ?)"
		mCol := mkAutoLearnExecMockWithAuth("m-ident-col", qCol, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(101)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0, "shop", "root")
		mmCol := makeFilledExactMySQLManager(t, "tc-ident-col", []*models.Mock{mCol}, []*models.Mock{mCol}, winStart, winEnd)
		detectEng := replayer.NoiseEngineForTest(true, false)
		reqCol, dctxCol := mkAutoLearnExecLiveWithAuth(1, qCol, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(202)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), reqCol, mmCol, dctxCol, detectEng); err != nil || ok {
			t.Fatalf("identity column user_id must never be auto-learned (ok=%v err=%v)", ok, err)
		}

		const qJSON = "INSERT INTO audit_payload(payload, city) VALUES (?, ?)"
		mJSON := mkAutoLearnExecMockWithAuth("m-ident-json", qJSON, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"tenant_id":"acme","tag":"alpha"}`},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0, "shop", "root")
		mmJSON := makeFilledExactMySQLManager(t, "tc-ident-json", []*models.Mock{mJSON}, []*models.Mock{mJSON}, winStart, winEnd)
		reqJSON, dctxJSON := mkAutoLearnExecLiveWithAuth(1, qJSON, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"tenant_id":"beta","tag":"alpha"}`},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), reqJSON, mmJSON, dctxJSON, nil); err != nil || ok {
			t.Fatalf("without detection, identity JSON key tenant_id must be refused (ok=%v err=%v)", ok, err)
		}
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), reqJSON, mmJSON, dctxJSON, detectEng); err != nil || ok {
			t.Fatalf("identity JSON key tenant_id must never be auto-learned (ok=%v err=%v)", ok, err)
		}
	})

	t.Run("equal_beats_lookalike_d1_d1_d2_with_detection_on_read_and_write", func(t *testing.T) {
		detectEng := replayer.NoiseEngineForTest(true, false)

		// Read: d1, d1, d2 -> 1, 1, 2
		const readSQL = "SELECT owner FROM orders WHERE code = ?"
		rd1 := mkAutoLearnExecMockWithAuth("rd1", readSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "d1"}}, 1, t0, "shop", "root")
		rd2 := mkAutoLearnExecMockWithAuth("rd2", readSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "d2"}}, 2, t0.Add(time.Second), "shop", "root")
		mmR := makeFilledExactMySQLManager(t, "tc-eq-r", []*models.Mock{rd1, rd2}, []*models.Mock{rd1, rd2}, winStart, winEnd)
		for i, want := range []struct {
			code string
			rows uint64
		}{{"d1", 1}, {"d1", 1}, {"d2", 2}} {
			req, dctx := mkAutoLearnExecLiveWithAuth(1, readSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: want.code}}, "shop", "root")
			resp, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mmR, dctx, detectEng)
			if err != nil || !ok || okRowsOf(resp) != want.rows {
				t.Fatalf("read call %d (%s): ok=%v rows=%d want=%d err=%v miss=%s", i, want.code, ok, okRowsOf(resp), want.rows, err, miss)
			}
		}

		// Write: d1, d1, d2 -> 1, refused, 2
		const writeSQL = "INSERT INTO orders(code) VALUES (?)"
		w1 := mkAutoLearnExecMockWithAuth("w1", writeSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "d1"}}, 1, t0, "shop", "root")
		w2 := mkAutoLearnExecMockWithAuth("w2", writeSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "d2"}}, 2, t0.Add(time.Second), "shop", "root")
		mmW := makeFilledExactMySQLManager(t, "tc-eq-w", []*models.Mock{w1, w2}, []*models.Mock{w1, w2}, winStart, winEnd)

		reqW1, dctxW1 := mkAutoLearnExecLiveWithAuth(1, writeSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "d1"}}, "shop", "root")
		respW1, okW1, missW1, errW1 := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), reqW1, mmW, dctxW1, detectEng)
		if errW1 != nil || !okW1 || okRowsOf(respW1) != 1 {
			t.Fatalf("write call 1 (d1): ok=%v rows=%d err=%v miss=%s", okW1, okRowsOf(respW1), errW1, missW1)
		}
		// Second d1 write must be refused (never served w2).
		reqW1b, dctxW1b := mkAutoLearnExecLiveWithAuth(1, writeSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "d1"}}, "shop", "root")
		_, okW1b, _, errW1b := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), reqW1b, mmW, dctxW1b, detectEng)
		if errW1b != nil || okW1b {
			t.Fatalf("write call 2 (repeat d1) must be refused and never learn onto w2 (ok=%v err=%v)", okW1b, errW1b)
		}
		// Third call (d2) still gets w2 cleanly.
		reqW2, dctxW2 := mkAutoLearnExecLiveWithAuth(1, writeSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "d2"}}, "shop", "root")
		respW2, okW2, missW2, errW2 := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), reqW2, mmW, dctxW2, detectEng)
		if errW2 != nil || !okW2 || okRowsOf(respW2) != 2 {
			t.Fatalf("write call 3 (d2): ok=%v rows=%d err=%v miss=%s", okW2, okRowsOf(respW2), errW2, missW2)
		}
	})

	t.Run("pii_json_map_key_not_leaked_in_hint_or_log", func(t *testing.T) {
		const q = "INSERT INTO prefs(payload, city) VALUES (?, ?)"
		m := mkAutoLearnExecMockWithAuth("m-pii", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"jane.doe@example.com":"v1"}`},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0, "shop", "root")
		mm := makeFilledExactMySQLManager(t, "tc-pii", []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)
		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"jane.doe@example.com":"v2"}`},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		_, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, nil)
		if err != nil || ok {
			t.Fatalf("expected refusal without detection (ok=%v err=%v)", ok, err)
		}
		_, nextSteps, hasNS := strings.Cut(miss, "nextSteps:")
		if !hasNS {
			t.Fatalf("missing nextSteps in miss report: %s", miss)
		}
		if strings.Contains(nextSteps, "jane.doe@example.com") {
			t.Fatalf("refusal hint leaked email map key: %s", nextSteps)
		}
		if !strings.Contains(nextSteps, "- body.parameters.0.value") {
			t.Fatalf("refusal hint should name '- body.parameters.0.value', got: %s", nextSteps)
		}
		// Unsafe PII email map key must NEVER be expanded into a leaf mark or
		// leaked into logs/mocks.yaml (refused with zero learned marks).
		core, logs := observer.New(zapcore.InfoLevel)
		logger := zap.New(core)
		detectEng := replayer.NoiseEngineForTest(true, false)
		_, ok2, _, err2 := replayer.MatchWithEngineForTest(context.Background(), logger, req, mm, dctx, detectEng)
		if err2 != nil || ok2 {
			t.Fatalf("expected detection refusal for unsafe PII email JSON key (ok=%v err=%v)", ok2, err2)
		}
		if noise := consumedNoiseByName(mm.GetConsumedMocks(), "m-pii"); len(noise) != 0 {
			t.Fatalf("unsafe PII email JSON key must not write noise marks, got %v", noise)
		}
		for _, entry := range logs.All() {
			if strings.Contains(entry.Message, "jane.doe@example.com") {
				t.Fatalf("notice log message leaked email: %s", entry.Message)
			}
			for _, f := range entry.Context {
				if strings.Contains(fmt.Sprint(f.Interface), "jane.doe@example.com") || strings.Contains(f.String, "jane.doe@example.com") {
					t.Fatalf("notice log field leaked email: %+v", f)
				}
			}
		}
		// Safe-key JSON sibling learns ONLY the changed leaf, passes replay 2,
		// and refuses a change at a neighboring leaf.
		mSafe := mkAutoLearnExecMockWithAuth("m-safe-pref", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"pref":"v1","keep":"same"}`},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0, "shop", "root")
		mmSafe := makeFilledExactMySQLManager(t, "tc-safe-pref", []*models.Mock{mSafe}, []*models.Mock{mSafe}, winStart, winEnd)
		reqSafe1, dctxSafe1 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"pref":"v2","keep":"same"}`},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		if _, okS, missS, errS := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), reqSafe1, mmSafe, dctxSafe1, detectEng); errS != nil || !okS {
			t.Fatalf("safe JSON leaf drift must learn and serve (ok=%v err=%v miss=%s)", okS, errS, missS)
		}
		consumedSafe := mmSafe.GetConsumedMocks()
		safeNoise := consumedNoiseByName(consumedSafe, "m-safe-pref")
		if _, has := safeNoise["body.parameters.0.value.pref"]; !has || len(safeNoise) != 1 {
			t.Fatalf("expected only body.parameters.0.value.pref learned, got %v", safeNoise)
		}
		reloadedSafe := persistAndReloadMySQLMocks(t, []*models.Mock{mSafe}, consumedSafe)
		mmSafe2 := makeFilledExactMySQLManager(t, "tc-safe-pref", reloadedSafe, reloadedSafe, winStart, winEnd)
		reqSafe2, dctxSafe2 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"pref":"v3","keep":"same"}`},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		if _, okS2, missS2, errS2 := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), reqSafe2, mmSafe2, dctxSafe2, nil); errS2 != nil || !okS2 {
			t.Fatalf("replay 2 with learned pref leaf must pass (ok=%v err=%v miss=%s)", okS2, errS2, missS2)
		}
		mmSafe3 := makeFilledExactMySQLManager(t, "tc-safe-pref", reloadedSafe, reloadedSafe, winStart, winEnd)
		reqSafe3, dctxSafe3 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"pref":"v3","keep":"other"}`},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		if _, okS3, _, errS3 := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), reqSafe3, mmSafe3, dctxSafe3, nil); errS3 != nil || okS3 {
			t.Fatalf("replay 2 with changed neighboring keep leaf must be REFUSED (ok=%v err=%v)", okS3, errS3)
		}
	})
}

// TestMySQLAutoLearn_Scale20kRecordings2kCalls verifies that 20,000 recordings
// in one staged set across 500 test windows (2,000 auto-learn calls) and a
// 200-call same-statement burst inside one test both build the per-set
// known-value index exactly once with zero rescans.
func TestMySQLAutoLearn_Scale20kRecordings2kCalls(t *testing.T) {
	t0 := time.Now().UTC().Truncate(time.Second).Add(-30 * time.Minute)
	const q = "INSERT INTO scale_orders(amount, city) VALUES (?, ?)"
	const totalMocks = 20000
	const totalWindows = 500
	const callsPerWindow = 4

	allMocks := make([]*models.Mock, totalMocks)
	for i := 0; i < totalMocks; i++ {
		at := t0.Add(time.Duration(i) * time.Millisecond)
		allMocks[i] = mkAutoLearnExecMockWithAuth(
			fmt.Sprintf("m-scale-%05d", i),
			q,
			[]mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(100000 + i)},
				{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
			},
			uint64(i+1),
			at,
			"shop",
			"root",
		)
	}

	t.Run("20k_recordings_2k_calls_across_500_windows_single_index_build", func(t *testing.T) {
		var diskLoads atomic.Int64
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, mk := range allMocks {
				m := mk
				if !visit(m.Name, func() (*models.Mock, error) {
					diskLoads.Add(1)
					return m, nil
				}) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(allMocks, nil, models.BaseTime, t0.Add(time.Duration(totalMocks+10)*time.Millisecond))

		detectEng := replayer.NoiseEngineForTest(true, false)
		buildsBefore := replayer.AutoLearnIndexBuildCountForTest()
		start := time.Now()
		for w := 0; w < totalWindows; w++ {
			base := w * 40
			own := allMocks[base : base+callsPerWindow]
			mm.ServeExactTest(fmt.Sprintf("tc-scale-%04d", w), own)
			for c := 0; c < callsPerWindow; c++ {
				idx := w*callsPerWindow + c
				req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeLongLong), Value: int64(900000 + idx)},
					{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
				}, "shop", "root")
				resp, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng)
				if err != nil || !ok || okRowsOf(resp) != uint64(base+c+1) {
					t.Fatalf("scale win=%d call=%d failed: ok=%v rows=%d err=%v miss=%s", w, c, ok, okRowsOf(resp), err, miss)
				}
			}
			mm.ServeExactPool(models.PoolKeyNone, nil)
		}
		elapsed := time.Since(start)
		builds := replayer.AutoLearnIndexBuildCountForTest() - buildsBefore
		if builds != 1 {
			t.Fatalf("expected exactly 1 index build across 20,000 recordings and 2,000 calls, got %d", builds)
		}
		t.Logf("MYSQL_AUTOLEARN_SCALE_20K_2K=PASS builds=%d disk_loads=%d elapsed=%s", builds, diskLoads.Load(), elapsed)
	})

	t.Run("200_same_statement_calls_in_one_test", func(t *testing.T) {
		const burst = 200
		own := allMocks[:burst]
		winStart := t0.Add(-time.Second)
		winEnd := t0.Add(time.Duration(burst+10) * time.Millisecond)
		mm := makeFilledExactMySQLManager(t, "tc-burst", allMocks, own, winStart, winEnd)

		detectEng := replayer.NoiseEngineForTest(true, false)
		buildsBefore := replayer.AutoLearnIndexBuildCountForTest()
		start := time.Now()
		for i := 0; i < burst; i++ {
			req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(950000 + i)},
				{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
			}, "shop", "root")
			resp, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng)
			if err != nil || !ok || okRowsOf(resp) != uint64(i+1) {
				t.Fatalf("burst call %d failed: ok=%v rows=%d err=%v miss=%s", i, ok, okRowsOf(resp), err, miss)
			}
		}
		elapsed := time.Since(start)
		builds := replayer.AutoLearnIndexBuildCountForTest() - buildsBefore
		if builds != 1 {
			t.Fatalf("expected exactly 1 index build across 200 burst calls, got %d", builds)
		}
		t.Logf("MYSQL_AUTOLEARN_SCALE_200_BURST=PASS builds=%d elapsed=%s", builds, elapsed)
	})
}

func TestMySQLAutoLearn_RedactedPlaceholderAndSkippedBodyRefused(t *testing.T) {
	q := "INSERT INTO audit_events (note, city) VALUES (?, ?)"
	t0 := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
	detectEng := replayer.NoiseEngineForTest(true, false)

	t.Run("redacted_placeholders_never_auto_learned", func(t *testing.T) {
		offEng := replayer.NoiseEngineForTest(false, false)
		for _, placeholder := range []string{"***", "[REDACTED]", "REDACTED", "<redacted>", "xxxx"} {
			// Case A: live value is a redacted placeholder.
			mLive := mkAutoLearnExecMockWithAuth("m-red-live-"+placeholder, q, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "plain-note-1"},
				{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
			}, 1, t0, "shop", "root")
			mmLive := makeFilledExactMySQLManager(t, "tc-red-live", []*models.Mock{mLive}, []*models.Mock{mLive}, t0.Add(-time.Second), t0.Add(time.Second))
			reqOff, dctxOff := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: placeholder},
				{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
			}, "shop", "root")
			_, okOff, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), reqOff, mmLive, dctxOff, offEng)
			if err != nil {
				t.Fatalf("off placeholder %q returned unexpected err: %v", placeholder, err)
			}
			mLive2 := mkAutoLearnExecMockWithAuth("m-red-live2-"+placeholder, q, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "plain-note-1"},
				{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
			}, 1, t0, "shop", "root")
			mmLive2 := makeFilledExactMySQLManager(t, "tc-red-live2", []*models.Mock{mLive2}, []*models.Mock{mLive2}, t0.Add(-time.Second), t0.Add(time.Second))
			reqDet, dctxDet := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: placeholder},
				{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
			}, "shop", "root")
			_, okDet, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), reqDet, mmLive2, dctxDet, detectEng)
			if err != nil {
				t.Fatalf("detect placeholder %q returned unexpected err: %v", placeholder, err)
			}
			if (okDet && !okOff) || len(mLive2.Noise) > 0 {
				t.Fatalf("live redacted placeholder %q must NEVER be auto-learned: okDet=%v okOff=%v noise=%v", placeholder, okDet, okOff, mLive2.Noise)
			}

			// Case B: recorded value is a redacted placeholder, live is a fresh unseen string.
			mRec := mkAutoLearnExecMockWithAuth("m-red-rec-"+placeholder, q, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: placeholder},
				{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
			}, 1, t0, "shop", "root")
			mmRec := makeFilledExactMySQLManager(t, "tc-red-rec", []*models.Mock{mRec}, []*models.Mock{mRec}, t0.Add(-time.Second), t0.Add(time.Second))
			reqRec, dctxRec := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "fresh-unseen-note-99"},
				{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
			}, "shop", "root")
			_, _, _, err = replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), reqRec, mmRec, dctxRec, detectEng)
			if err != nil {
				t.Fatalf("recorded placeholder %q returned unexpected err: %v", placeholder, err)
			}
			if len(mRec.Noise) > 0 {
				t.Fatalf("recorded redacted placeholder %q must NEVER be auto-learned: noise=%v", placeholder, mRec.Noise)
			}
		}
	})

	t.Run("skipped_body_in_recorded_set_fails_closed", func(t *testing.T) {
		m := mkAutoLearnExecMockWithAuth("m-skip-1", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "recorded-note-abc"},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0, "shop", "root")
		undecodedHTTP := &models.Mock{
			Name: "http-gzip-undecoded",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: t0.Add(-500 * time.Millisecond),
				HTTPReq:          &models.HTTPReq{Method: "GET", URL: "http://svc/compressed"},
				HTTPResp: &models.HTTPResp{
					StatusCode:    200,
					Header:        map[string]string{"Content-Encoding": "gzip"},
					BodyRaw:       []byte{0x1f, 0x8b, 0x08, 0x00, 0x01, 0x02},
					BodyUndecoded: true,
				},
			},
		}
		all := []*models.Mock{undecodedHTTP, m}
		mm := makeFilledExactMySQLManager(t, "tc-skip", all, []*models.Mock{m}, t0.Add(-time.Second), t0.Add(time.Second))
		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "completely-fresh-note-xyz"},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		_, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng)
		if err != nil {
			t.Fatalf("skipped body returned unexpected err: %v", err)
		}
		if ok {
			t.Fatalf("auto-learn must fail closed when recorded set contains undecodable/skipped bodies")
		}
	})

	t.Run("cross_field_short_inbound_to_Leh_in_dest_city_refused_and_substring_not_vetoed", func(t *testing.T) {
		const tripSQL = "INSERT INTO trips (dest_city, origin_city) VALUES (?, ?)"
		m := mkAutoLearnExecMockWithAuth("m-trip-1", tripSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
			{Type: uint16(mysql.FieldTypeString), Value: "Goa"},
		}, 1, t0, "shop", "root")
		mm := makeFilledExactMySQLManager(t, "tc-trip", []*models.Mock{m}, []*models.Mock{m}, t0.Add(-time.Second), t0.Add(time.Second))
		ks := dynamicval.NewKnownSet()
		ks.AddInboundTokensFromText("/book?from=Goa&to=Leh&note=elephants")
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		// Live writes inbound query value "Leh" (from field "to") into unrelated column "dest_city" -> MUST refuse!
		reqRefuse, dctxRefuse := mkAutoLearnExecLiveWithAuth(1, tripSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "Leh"},
			{Type: uint16(mysql.FieldTypeString), Value: "Goa"},
		}, "shop", "root")
		_, okRefuse, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), reqRefuse, mm, dctxRefuse, detectEng)
		if err != nil {
			t.Fatalf("cross-field Leh returned unexpected err: %v", err)
		}
		if okRefuse || len(m.Noise) > 0 {
			t.Fatalf("cross-field short inbound value to=Leh in dest_city must be REFUSED (ok=%v noise=%v)", okRefuse, m.Noise)
		}

		// Live writes "ant" (merely a substring of inbound "elephants", NOT a whole inbound value) -> MUST learn!
		reqLearn, dctxLearn := mkAutoLearnExecLiveWithAuth(1, tripSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "ant"},
			{Type: uint16(mysql.FieldTypeString), Value: "Goa"},
		}, "shop", "root")
		respLearn, okLearn, missLearn, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), reqLearn, mm, dctxLearn, detectEng)
		if err != nil || !okLearn || okRowsOf(respLearn) != 1 {
			t.Fatalf("unseen short value not matching whole inbound value should learn (ok=%v rows=%d err=%v miss=%s)", okLearn, okRowsOf(respLearn), err, missLearn)
		}
	})

	t.Run("cross_statement_short_values_not_vetoed_same_statement_vetoed", func(t *testing.T) {
		type tcCase struct {
			name                string
			q1                  string
			q2                  string
			rec1                mysql.Parameter
			rec2                mysql.Parameter
			liveVal             mysql.Parameter
			otherStmtMustRefuse bool
			sameStmtMustRefuse  bool
		}
		cases := []tcCase{
			{
				name:                "short_number_other_table",
				q1:                  "INSERT INTO shortnum_w(order_no, city) VALUES (?, ?)",
				q2:                  "INSERT INTO shortnum2_w(order_no, city) VALUES (?, ?)",
				rec1:                mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(8307)},
				rec2:                mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(8411)},
				liveVal:             mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(8411)},
				otherStmtMustRefuse: true,
				sameStmtMustRefuse:  true,
			},
			{
				name:               "short_city_other_table",
				q1:                 "INSERT INTO shortcity_w(place, city) VALUES (?, ?)",
				q2:                 "INSERT INTO shortcity2_w(place, city) VALUES (?, ?)",
				rec1:               mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "Goa"},
				rec2:               mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "Leh"},
				liveVal:            mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "Leh"},
				sameStmtMustRefuse: false,
			},
			{
				name:               "short_word_other_table",
				q1:                 "INSERT INTO shortword_w(tier, city) VALUES (?, ?)",
				q2:                 "INSERT INTO shortword2_w(tier, city) VALUES (?, ?)",
				rec1:               mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "vip"},
				rec2:               mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "reg"},
				liveVal:            mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "reg"},
				sameStmtMustRefuse: false,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				// 1) Shared CollectForLearn valOwners refuses ID-shaped numbers
				// recorded anywhere in the set (fail-closed) while still allowing
				// plain words from another statement to learn.
				m1 := mkAutoLearnExecMockWithAuth("m-"+tc.name+"-1", tc.q1, []mysql.Parameter{
					tc.rec1,
					{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
				}, 1, t0, "shop", "root")
				m2 := mkAutoLearnExecMockWithAuth("m-"+tc.name+"-2", tc.q2, []mysql.Parameter{
					tc.rec2,
					{Type: uint16(mysql.FieldTypeString), Value: "Delhi"},
				}, 2, t0.Add(5*time.Second), "shop", "root")
				mm := makeFilledExactMySQLManager(t, "tc-"+tc.name, []*models.Mock{m1, m2}, []*models.Mock{m1}, t0.Add(-time.Second), t0.Add(time.Second))
				req, dctx := mkAutoLearnExecLiveWithAuth(1, tc.q1, []mysql.Parameter{
					tc.liveVal,
					{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
				}, "shop", "root")
				_, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng)
				if tc.otherStmtMustRefuse {
					if err != nil || ok || len(m1.Noise) > 0 {
						t.Fatalf("%s: ID-shaped number recorded in another mock must fail closed (ok=%v err=%v noise=%v)", tc.name, ok, err, m1.Noise)
					}
				} else if err != nil || !ok {
					t.Fatalf("%s: short plain word only in a different statement must be learned (ok=%v err=%v miss=%s)", tc.name, ok, err, miss)
				}

				// 2) Same short value recorded in another mock of the SAME statement must be REFUSED.
				mSame1 := mkAutoLearnExecMockWithAuth("m-"+tc.name+"-same-1", tc.q1, []mysql.Parameter{
					tc.rec1,
					{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
				}, 1, t0, "shop", "root")
				mSame2 := mkAutoLearnExecMockWithAuth("m-"+tc.name+"-same-2", tc.q1, []mysql.Parameter{
					tc.rec2,
					{Type: uint16(mysql.FieldTypeString), Value: "Delhi"},
				}, 1, t0.Add(5*time.Second), "shop", "root")
				mmSame := makeFilledExactMySQLManager(t, "tc-"+tc.name+"-same", []*models.Mock{mSame1, mSame2}, []*models.Mock{mSame1}, t0.Add(-time.Second), t0.Add(time.Second))
				reqSame, dctxSame := mkAutoLearnExecLiveWithAuth(1, tc.q1, []mysql.Parameter{
					tc.liveVal,
					{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
				}, "shop", "root")
				_, okSame, _, errSame := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), reqSame, mmSame, dctxSame, detectEng)
				if errSame != nil {
					t.Fatalf("%s same-stmt returned unexpected err: %v", tc.name, errSame)
				}
				if tc.sameStmtMustRefuse {
					if okSame || len(mSame1.Noise) > 0 {
						t.Fatalf("%s: short ID/number recorded in same statement must be REFUSED (ok=%v noise=%v)", tc.name, okSame, mSame1.Noise)
					}
				} else {
					if !okSame {
						t.Fatalf("%s: open-test plain word recorded in another test of same statement must learn via shared EvaluateLearnGuard (ok=%v)", tc.name, okSame)
					}
				}
			})
		}
	})

	t.Run("overlapping_neighbor_extra_call_refused_never_marks_neighbor", func(t *testing.T) {
		const neighSQL = "INSERT INTO neighx_w(amount, city) VALUES (?, ?)"
		m1 := mkAutoLearnExecMockWithAuth("m-neighx-1", neighSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(6101)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 11, t0, "shop", "root")
		m2 := mkAutoLearnExecMockWithAuth("m-neighx-2", neighSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(6202)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 22, t0.Add(20*time.Millisecond), "shop", "root")
		all := []*models.Mock{m1, m2}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, mk := range all {
				m := mk
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					return nil
				}
			}
			return nil
		})
		winStart, winEnd := t0.Add(-time.Second), t0.Add(time.Second)
		mm.SetMocksWithWindow(all, nil, models.BaseTime, winEnd)
		mm.SetMocksWithWindow(all, nil, winStart, winEnd)
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-neighx-1", Start: winStart, End: winEnd},
			{TestCase: "tc-neighx-2", Start: winStart.Add(10 * time.Millisecond), End: winEnd.Add(10 * time.Millisecond)},
		})
		mm.ServeExactTestConcurrent("tc-neighx-1", []*models.Mock{m1}, []*models.Mock{m2})

		// Call 1 uses test 1's own recording (6101).
		req1, dctx1 := mkAutoLearnExecLiveWithAuth(1, neighSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(6101)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		resp1, ok1, miss1, err1 := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req1, mm, dctx1, detectEng)
		if err1 != nil || !ok1 || okRowsOf(resp1) != 11 {
			t.Fatalf("call 1 must match own recording m1: ok=%v rows=%d err=%v miss=%s", ok1, okRowsOf(resp1), err1, miss1)
		}

		// Call 2 is an extra call with a new amount (7303) after m1 is spent:
		// must REFUSE and NEVER serve or mark neighbor's overlapping m2.
		req2, dctx2 := mkAutoLearnExecLiveWithAuth(1, neighSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(7303)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		_, ok2, _, err2 := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req2, mm, dctx2, detectEng)
		if err2 != nil {
			t.Fatalf("extra call returned unexpected err: %v", err2)
		}
		if ok2 || len(m2.Noise) > 0 {
			t.Fatalf("extra call after own mock spent must NEVER serve or mark neighbor mock m2 (ok=%v noise=%v)", ok2, m2.Noise)
		}
	})
}

// TestMySQLAutoLearn_EnvelopeBoolRegexDepthAndLastInsertIDGuards verifies
// binary/timestamp parameter envelopes, boolean inbound vetoes, regex-guarded
// paths, deep JSON fail-closed bounds, and OKPacket.LastInsertID indexing.
func TestMySQLAutoLearn_EnvelopeBoolRegexDepthAndLastInsertIDGuards(t *testing.T) {
	t0 := time.Now().UTC().Truncate(time.Second).Add(-10 * time.Minute)
	winStart, winEnd := t0.Add(-time.Minute), t0.Add(time.Minute)
	detectEng := replayer.NoiseEngineForTest(true, false)

	t.Run("bytes_envelope_inbound_redacted_refused_and_fresh_learned", func(t *testing.T) {
		const q = "INSERT INTO blobs(tag, city) VALUES (?, ?)"
		// Scenario A: fastExecOK=false (another field already marked on mock),
		// inbound has ?to=Leh, live sends []byte("Leh") -> MUST refuse!
		mKnown := mkAutoLearnExecMockWithAuth("m-bin-known", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeBLOB), Value: []byte("Goa")},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0, "shop", "root")
		mKnown.Spec.ReqBodyNoise = map[string][]string{"body.parameters.1.value": {}}
		mm := makeFilledExactMySQLManager(t, "tc-bin-known", []*models.Mock{mKnown}, []*models.Mock{mKnown}, winStart, winEnd)
		ks := dynamicval.NewKnownSet()
		ks.AddInboundTokensFromText("/book?to=Leh")
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		reqKnown, dctxKnown := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeBLOB), Value: []byte("Leh")},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), reqKnown, mm, dctxKnown, detectEng); err != nil || ok {
			t.Fatalf("binary param matching inbound value Leh must be REFUSED (ok=%v err=%v)", ok, err)
		}
		// Binary redacted placeholder must also be refused by auto-learn.
		reqRed, dctxRed := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeBLOB), Value: []byte("xxxx")},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), reqRed, mm, dctxRed, detectEng); err != nil || ok {
			t.Fatalf("binary redacted placeholder xxxx must be REFUSED (ok=%v err=%v)", ok, err)
		}
		// Scenario B: clean mock with legitimately fresh []byte drifts cleanly.
		mFresh := mkAutoLearnExecMockWithAuth("m-bin-fresh", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeBLOB), Value: []byte("fresh-rec-xyz-1")},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 7, t0, "shop", "root")
		mmFresh := makeFilledExactMySQLManager(t, "tc-bin-fresh", []*models.Mock{mFresh}, []*models.Mock{mFresh}, winStart, winEnd)
		reqFresh, dctxFresh := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeBLOB), Value: []byte("fresh-live-uvw-9")},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		resp, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), reqFresh, mmFresh, dctxFresh, detectEng)
		if err != nil || !ok || okRowsOf(resp) != 7 {
			t.Fatalf("clean mock fresh binary param must learn: ok=%v rows=%d err=%v miss=%s", ok, okRowsOf(resp), err, miss)
		}
		if got := consumedNoiseByName(mmFresh.GetConsumedMocks(), "m-bin-fresh"); len(got["body.parameters.0.value.data"]) != 0 || got == nil {
			if _, has := got["body.parameters.0.value.data"]; !has {
				t.Fatalf("expected body.parameters.0.value.data marked, got %v", got)
			}
		}
	})

	t.Run("bool_param_inbound_vetoed", func(t *testing.T) {
		const q = "INSERT INTO ships(express, city) VALUES (?, ?)"
		m := mkAutoLearnExecMockWithAuth("m-bool-1", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeTiny), Value: false},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0, "shop", "root")
		mm := makeFilledExactMySQLManager(t, "tc-bool", []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)
		ks := dynamicval.NewKnownSet()
		ks.AddInboundTokensFromText(`{"express":true}`)
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeTiny), Value: true},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng); err != nil || ok {
			t.Fatalf("bool param matching inbound JSON true must be REFUSED (ok=%v err=%v)", ok, err)
		}
	})

	t.Run("regex_guarded_path_violation_refused_never_overwritten_with_wildcard", func(t *testing.T) {
		const q = "INSERT INTO regord(code, city) VALUES (?, ?)"
		m := mkAutoLearnExecMockWithAuth("m-regex-1", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "alpha"},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0, "shop", "root")
		userNoise := map[string][]string{"parameters.0.value": {"^alpha[0-9]*$"}}
		mm := makeFilledExactMySQLManager(t, "tc-regex", []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)
		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "CORRUPT"},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineAndUserNoiseForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng, userNoise); err != nil || ok {
			t.Fatalf("regex-guarded path violation must be REFUSED and never learned (ok=%v err=%v)", ok, err)
		}
		if len(m.Spec.ReqBodyNoise) != 0 {
			t.Fatalf("regex-guarded path must never be persisted as learned wildcard noise, got %v", m.Spec.ReqBodyNoise)
		}
	})

	t.Run("deep_json_over_max_depth_fails_closed", func(t *testing.T) {
		const q = "INSERT INTO deepjson(payload) VALUES (?)"
		makeDeep := func(leaf string) string {
			var b strings.Builder
			for i := 0; i < 36; i++ {
				b.WriteString(`{"a":`)
			}
			b.WriteString(`{"user_id":`)
			b.WriteString(leaf)
			b.WriteString(`}`)
			for i := 0; i < 36; i++ {
				b.WriteString(`}`)
			}
			return b.String()
		}
		m := mkAutoLearnExecMockWithAuth("m-deep-1", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: makeDeep(`"alice"`)},
		}, 1, t0, "shop", "root")
		mm := makeFilledExactMySQLManager(t, "tc-deep", []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)
		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: makeDeep(`"bob"`)},
		}, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng); err != nil || ok {
			t.Fatalf("JSON nested deeper than max depth must fail closed (ok=%v err=%v)", ok, err)
		}
	})

	t.Run("earlier_ok_packet_last_insert_id_short_refused", func(t *testing.T) {
		const insSQL = "INSERT INTO parent_orders(city) VALUES (?)"
		const selSQL = "SELECT id FROM child_items WHERE order_id = ? AND city = ?"
		mIns := mkAutoLearnExecMockWithAuth("m-ins-id", insSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0.Add(-5*time.Second), "shop", "root")
		if okp, ok := mIns.Spec.MySQLResponses[0].Message.(*mysql.OKPacket); ok && okp != nil {
			okp.LastInsertID = 4242
		}
		mSel := mkAutoLearnExecMockWithAuth("m-sel-id", selSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(100)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0, "shop", "root")
		mm := makeFilledExactMySQLManager(t, "tc-lastid", []*models.Mock{mIns, mSel}, []*models.Mock{mSel}, winStart, winEnd)
		req, dctx := mkAutoLearnExecLiveWithAuth(1, selSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(4242)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng); err != nil || ok {
			t.Fatalf("short LastInsertID 4242 from earlier OKPacket must be REFUSED (ok=%v err=%v)", ok, err)
		}
	})
}

func TestMySQLAutoLearn_TimeParamAndEnvelopeGuards(t *testing.T) {
	detectEng := replayer.NoiseEngineForTest(true, false)
	strictEng := replayer.StrictEngineForTest()
	t0 := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	winStart := t0.Add(-1 * time.Minute)
	winEnd := t0.Add(1 * time.Minute)

	tsRec := time.Date(2024, 3, 1, 10, 0, 0, 0, time.UTC)
	tsOther := time.Date(2024, 3, 15, 10, 0, 0, 0, time.UTC)
	tsOtherIST := tsOther.In(time.FixedZone("IST", 5*3600+30*60))
	tsFresh := time.Date(2024, 6, 19, 17, 42, 13, 0, time.UTC)

	t.Run("time_param_from_other_recording_vetoed_including_cross_tz", func(t *testing.T) {
		const q = "INSERT INTO bookings(slot_at, amount, city) VALUES (?, ?, ?)"
		m1 := mkAutoLearnExecMockWithAuth("m-ts-1", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeDateTime), Value: tsRec},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(100)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0, "shop", "root")
		m2 := mkAutoLearnExecMockWithAuth("m-ts-2", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeDateTime), Value: tsOther},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(300)},
			{Type: uint16(mysql.FieldTypeString), Value: "Delhi"},
		}, 1, t0.Add(10*time.Second), "shop", "root")
		// Verify strict baseline (auto-learn OFF) refuses this drifted call.
		mmBase := makeFilledExactMySQLManager(t, "tc-ts-other-base", []*models.Mock{m1.DeepCopy(), m2.DeepCopy()}, []*models.Mock{m1.DeepCopy()}, winStart, winEnd)
		reqBase, dctxBase := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeDateTime), Value: tsOtherIST},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(200)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), reqBase, mmBase, dctxBase, strictEng); err != nil || ok {
			t.Fatalf("strict baseline without detect must refuse drifted (slot_at, amount) call (ok=%v err=%v)", ok, err)
		}
		mm := makeFilledExactMySQLManager(t, "tc-ts-other", []*models.Mock{m1, m2}, []*models.Mock{m1}, winStart, winEnd)
		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeDateTime), Value: tsOtherIST},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(200)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng); err != nil || ok {
			t.Fatalf("time.Time param known from another recording must be REFUSED (ok=%v err=%v)", ok, err)
		}
	})

	t.Run("time_param_from_earlier_binary_resultset_response_vetoed", func(t *testing.T) {
		const prevSQL = "SELECT slot_at FROM schedules WHERE id = 1"
		const q = "INSERT INTO bookings(slot_at, amount, city) VALUES (?, ?, ?)"
		mPrev := mkAutoLearnQueryMock("m-ts-prev", prevSQL, 1, t0.Add(-5*time.Second))
		mPrev.Spec.MySQLResponses = []mysql.Response{
			{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{
						Header: &mysql.Header{PayloadLength: 10, SequenceID: 1},
						Type:   "BinaryProtocolResultSet",
					},
					Message: &mysql.BinaryProtocolResultSet{
						Rows: []*mysql.BinaryRow{
							{Values: []mysql.ColumnEntry{{Name: "slot_at", Value: tsOther}}},
						},
					},
				},
			},
		}
		m1 := mkAutoLearnExecMockWithAuth("m-ts-resp-1", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeDateTime), Value: tsRec},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(100)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0, "shop", "root")
		mm := makeFilledExactMySQLManager(t, "tc-ts-resp", []*models.Mock{mPrev, m1}, []*models.Mock{m1}, winStart, winEnd)
		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeDateTime), Value: tsOther},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(200)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng); err != nil || ok {
			t.Fatalf("time.Time param from earlier BinaryProtocolResultSet response must be REFUSED (ok=%v err=%v)", ok, err)
		}
	})

	t.Run("time_param_from_inbound_vetoed", func(t *testing.T) {
		const q = "INSERT INTO bookings(slot_at, amount, city) VALUES (?, ?, ?)"
		m1 := mkAutoLearnExecMockWithAuth("m-ts-inb-1", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeDateTime), Value: tsRec},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(100)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0, "shop", "root")
		mm := makeFilledExactMySQLManager(t, "tc-ts-inb", []*models.Mock{m1}, []*models.Mock{m1}, winStart, winEnd)
		ks := dynamicval.NewKnownSet()
		ks.AddInboundTokensFromText(`{"slot":"2024-03-15T10:00:00Z"}`)
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeDateTime), Value: tsOther},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(200)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng); err != nil || ok {
			t.Fatalf("time.Time param from inbound request must be REFUSED (ok=%v err=%v)", ok, err)
		}
	})

	t.Run("time_param_fresh_learns_and_replay2_passes", func(t *testing.T) {
		const q = "INSERT INTO bookings(slot_at, amount, city) VALUES (?, ?, ?)"
		m1 := mkAutoLearnExecMockWithAuth("m-ts-fresh-1", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeDateTime), Value: tsRec},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(100)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0, "shop", "root")
		mm := makeFilledExactMySQLManager(t, "tc-ts-fresh", []*models.Mock{m1}, []*models.Mock{m1}, winStart, winEnd)
		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeDateTime), Value: tsFresh},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(250)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		if _, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng); err != nil || !ok {
			t.Fatalf("fresh time.Time param under detect must learn and serve (ok=%v err=%v miss=%s)", ok, err, miss)
		}
		consumed := mm.GetConsumedMocks()
		learned := consumedNoiseByName(consumed, "m-ts-fresh-1")
		if _, hasPath := learned["body.parameters.0.value.value"]; !hasPath {
			t.Fatalf("expected learned body.parameters.0.value.value, got %v", learned)
		}
		if _, hasAmt := learned["body.parameters.1.value"]; !hasAmt {
			t.Fatalf("expected learned body.parameters.1.value, got %v", learned)
		}
		reloaded := persistAndReloadMySQLMocks(t, []*models.Mock{m1}, consumed)
		mm2 := makeFilledExactMySQLManager(t, "tc-ts-fresh", reloaded, reloaded, winStart, winEnd)
		req2, dctx2 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeDateTime), Value: tsFresh.Add(48 * time.Hour)},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(375)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		if _, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req2, mm2, dctx2, strictEng); err != nil || !ok {
			t.Fatalf("replay-2 with persisted time.Time noise must pass under strict without option (ok=%v err=%v miss=%s)", ok, err, miss)
		}
	})
}

func decodeRealWireExecStringParams(t *testing.T, stmtID uint32, vals ...string) *mysql.StmtExecutePacket {
	t.Helper()
	var buf []byte
	buf = append(buf, 0x17) // COM_STMT_EXECUTE
	var tmp4 [4]byte
	binary.LittleEndian.PutUint32(tmp4[:], stmtID)
	buf = append(buf, tmp4[:]...)
	buf = append(buf, 0x00) // flags
	binary.LittleEndian.PutUint32(tmp4[:], 1)
	buf = append(buf, tmp4[:]...) // iteration_count
	nullBitmapLen := (len(vals) + 7) / 8
	buf = append(buf, make([]byte, nullBitmapLen)...)
	buf = append(buf, 0x01) // new_params_bind_flag
	for range vals {
		buf = append(buf, byte(mysql.FieldTypeString), 0x00)
	}
	for _, s := range vals {
		b := []byte(s)
		if len(b) >= 251 {
			t.Fatalf("test helper expects len < 251, got %d", len(b))
		}
		buf = append(buf, byte(len(b)))
		buf = append(buf, b...)
	}
	pkt, err := preparedstmt.DecodeStmtExecute(
		context.Background(),
		zap.NewNop(),
		buf,
		map[uint32]*mysql.StmtPrepareOkPacket{stmtID: {StatementID: stmtID, NumParams: uint16(len(vals))}},
		0,
		map[uint16]bool{},
		nil,
	)
	if err != nil {
		t.Fatalf("DecodeStmtExecute failed: %v", err)
	}
	return pkt
}

func TestMySQLAutoLearn_NonASCIIWireDecodedGuards(t *testing.T) {
	t0 := time.Date(2026, 5, 10, 10, 0, 0, 0, time.UTC)
	winStart := t0.Add(-1 * time.Minute)
	winEnd := t0.Add(1 * time.Minute)
	detectEng := replayer.NoiseEngineForTest(true, false)
	strictEng := replayer.NoiseEngineForTest(false, false)

	t.Run("munchen_zurich_from_inbound_and_earlier_answer_refused", func(t *testing.T) {
		const q = "SELECT id FROM routes WHERE city = ?"
		recPkt := decodeRealWireExecStringParams(t, 1, "Zürich")
		livePkt := decodeRealWireExecStringParams(t, 1, "München")
		// Sanity-check the real wire decoder stored non-ASCII UTF-8 as base64.
		if recStr, _ := recPkt.Parameters[0].Value.(string); recStr == "Zürich" {
			t.Fatalf("expected wire decoder to base64-encode non-ASCII string, got raw %q", recStr)
		}

		// Case 1: "München" comes from the open test's inbound request (?to=München).
		m1 := mkAutoLearnExecMockWithAuth("m-city-inb", q, recPkt.Parameters, 1, t0, "shop", "root")
		mm := makeFilledExactMySQLManager(t, "tc-city-inb", []*models.Mock{m1}, []*models.Mock{m1}, winStart, winEnd)
		ks := dynamicval.NewKnownSet()
		ks.AddInboundFieldValue("to", "München")
		mm.SetInboundOrigin(ks, false)
		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, livePkt.Parameters, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng); err != nil || ok {
			t.Fatalf("non-ASCII wire param matching inbound ?to=München must be REFUSED (ok=%v err=%v)", ok, err)
		}

		// Case 2: "München" comes from an earlier recorded SQL answer.
		const prevSQL = "SELECT city FROM hub_cities WHERE id = 1"
		mPrev := mkAutoLearnQueryMock("m-city-prev", prevSQL, 1, t0.Add(-5*time.Second))
		mPrev.Spec.MySQLResponses = []mysql.Response{{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Type: "TextResultSet"},
				Message: &mysql.TextResultSet{
					Columns: []*mysql.ColumnDefinition41{{Name: "city"}},
					Rows:    []*mysql.TextRow{{Values: []mysql.ColumnEntry{{Name: "city", Value: "München"}}}},
				},
			},
		}}
		m2 := mkAutoLearnExecMockWithAuth("m-city-resp", q, recPkt.Parameters, 1, t0, "shop", "root")
		mm2 := makeFilledExactMySQLManager(t, "tc-city-resp", []*models.Mock{mPrev, m2}, []*models.Mock{m2}, winStart, winEnd)
		req2, dctx2 := mkAutoLearnExecLiveWithAuth(1, q, livePkt.Parameters, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req2, mm2, dctx2, detectEng); err != nil || ok {
			t.Fatalf("non-ASCII wire param known from earlier SQL answer must be REFUSED (ok=%v err=%v)", ok, err)
		}
	})

	t.Run("jose_json_changed_user_id_refused", func(t *testing.T) {
		const q = "INSERT INTO outbox(payload) VALUES (?)"
		recPkt := decodeRealWireExecStringParams(t, 1, `{"user_id":"alice","name":"José"}`)
		livePkt := decodeRealWireExecStringParams(t, 1, `{"user_id":"bob","name":"José"}`)
		m1 := mkAutoLearnExecMockWithAuth("m-jose-id", q, recPkt.Parameters, 1, t0, "shop", "root")
		mm := makeFilledExactMySQLManager(t, "tc-jose-id", []*models.Mock{m1}, []*models.Mock{m1}, winStart, winEnd)
		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, livePkt.Parameters, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng); err != nil || ok {
			t.Fatalf("non-ASCII JSON with changed user_id must be REFUSED (ok=%v err=%v)", ok, err)
		}
	})

	t.Run("jose_json_unknown_new_amount_learned", func(t *testing.T) {
		const q = "INSERT INTO outbox(payload) VALUES (?)"
		recPkt := decodeRealWireExecStringParams(t, 1, `{"amount":100,"name":"José"}`)
		livePkt := decodeRealWireExecStringParams(t, 1, `{"amount":250,"name":"José"}`)
		m1 := mkAutoLearnExecMockWithAuth("m-jose-amt", q, recPkt.Parameters, 1, t0, "shop", "root")
		mm := makeFilledExactMySQLManager(t, "tc-jose-amt", []*models.Mock{m1}, []*models.Mock{m1}, winStart, winEnd)
		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, livePkt.Parameters, "shop", "root")
		if _, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng); err != nil || !ok {
			t.Fatalf("non-ASCII JSON with unknown new amount must learn and serve (ok=%v err=%v miss=%s)", ok, err, miss)
		}
		consumed := mm.GetConsumedMocks()
		noise := consumedNoiseByName(consumed, "m-jose-amt")
		if _, has := noise["body.parameters.0.value.amount"]; !has || len(noise) != 1 {
			t.Fatalf("expected only body.parameters.0.value.amount learned, got %v", noise)
		}
		reloaded := persistAndReloadMySQLMocks(t, []*models.Mock{m1}, consumed)
		mm2 := makeFilledExactMySQLManager(t, "tc-jose-amt", reloaded, reloaded, winStart, winEnd)
		livePkt2 := decodeRealWireExecStringParams(t, 1, `{"amount":375,"name":"José"}`)
		req2, dctx2 := mkAutoLearnExecLiveWithAuth(1, q, livePkt2.Parameters, "shop", "root")
		if _, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req2, mm2, dctx2, strictEng); err != nil || !ok {
			t.Fatalf("replay-2 with persisted non-ASCII JSON leaf noise must pass (ok=%v err=%v miss=%s)", ok, err, miss)
		}
		mm3 := makeFilledExactMySQLManager(t, "tc-jose-amt", reloaded, reloaded, winStart, winEnd)
		livePkt3 := decodeRealWireExecStringParams(t, 1, `{"amount":375,"name":"Other"}`)
		req3, dctx3 := mkAutoLearnExecLiveWithAuth(1, q, livePkt3.Parameters, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req3, mm3, dctx3, strictEng); err != nil || ok {
			t.Fatalf("replay-2 with changed neighboring name leaf must be REFUSED (ok=%v err=%v)", ok, err)
		}
	})

	t.Run("ascii_to_nonascii_json_jose_learned", func(t *testing.T) {
		const q = "INSERT INTO profiles(payload) VALUES (?)"
		recPkt := decodeRealWireExecStringParams(t, 1, `{"name":"Jose","city":"Madrid"}`)
		livePkt := decodeRealWireExecStringParams(t, 1, "{\"name\":\"Jos\u00e9\",\"city\":\"Madrid\"}")
		m1 := mkAutoLearnExecMockWithAuth("m-jose-acc", q, recPkt.Parameters, 1, t0, "shop", "root")
		mm := makeFilledExactMySQLManager(t, "tc-jose-acc", []*models.Mock{m1}, []*models.Mock{m1}, winStart, winEnd)
		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, livePkt.Parameters, "shop", "root")
		if _, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng); err != nil || !ok {
			t.Fatalf("ASCII-to-non-ASCII JSON (Jose -> José) must learn and serve (ok=%v err=%v miss=%s)", ok, err, miss)
		}
		consumed := mm.GetConsumedMocks()
		noise := consumedNoiseByName(consumed, "m-jose-acc")
		if _, has := noise["body.parameters.0.value.name"]; !has || len(noise) != 1 {
			t.Fatalf("expected only body.parameters.0.value.name learned, got %v", noise)
		}
		reloaded := persistAndReloadMySQLMocks(t, []*models.Mock{m1}, consumed)
		mm2 := makeFilledExactMySQLManager(t, "tc-jose-acc", reloaded, reloaded, winStart, winEnd)
		livePkt2 := decodeRealWireExecStringParams(t, 1, "{\"name\":\"Josu\u00e9\",\"city\":\"Madrid\"}")
		req2, dctx2 := mkAutoLearnExecLiveWithAuth(1, q, livePkt2.Parameters, "shop", "root")
		if _, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req2, mm2, dctx2, strictEng); err != nil || !ok {
			t.Fatalf("replay-2 with persisted accent JSON leaf noise must pass (ok=%v err=%v miss=%s)", ok, err, miss)
		}
		mm3 := makeFilledExactMySQLManager(t, "tc-jose-acc", reloaded, reloaded, winStart, winEnd)
		livePkt3 := decodeRealWireExecStringParams(t, 1, "{\"name\":\"Josu\u00e9\",\"city\":\"Paris\"}")
		req3, dctx3 := mkAutoLearnExecLiveWithAuth(1, q, livePkt3.Parameters, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req3, mm3, dctx3, strictEng); err != nil || ok {
			t.Fatalf("replay-2 with changed neighboring city leaf must be REFUSED (ok=%v err=%v)", ok, err)
		}
	})
}

func TestMySQLAutoLearn_NestedJSONIdentityGuards(t *testing.T) {
	t0 := time.Date(2026, 5, 10, 10, 0, 0, 0, time.UTC)
	winStart := t0.Add(-1 * time.Minute)
	winEnd := t0.Add(1 * time.Minute)
	detectEng := replayer.NoiseEngineForTest(true, false)
	strictEng := replayer.NoiseEngineForTest(false, false)

	refusedCases := []struct {
		name string
		rec  string
		live string
	}{
		{
			name: "nested_tenant_id_refused",
			rec:  `{"tenant":{"id":"acme"},"type":"order.paid"}`,
			live: `{"tenant":{"id":"beta"},"type":"order.paid"}`,
		},
		{
			name: "nested_user_id_refused",
			rec:  `{"user":{"id":"alice"},"type":"order.paid"}`,
			live: `{"user":{"id":"bob"},"type":"order.paid"}`,
		},
		{
			name: "nested_customer_id_refused",
			rec:  `{"customer":{"id":"cust-acme"},"type":"order.paid"}`,
			live: `{"customer":{"id":"cust-beta"},"type":"order.paid"}`,
		},
		{
			name: "nested_users_array_id_refused",
			rec:  `{"users":[{"id":"alice"}],"type":"order.paid"}`,
			live: `{"users":[{"id":"bob"}],"type":"order.paid"}`,
		},
	}

	for _, tc := range refusedCases {
		t.Run(tc.name, func(t *testing.T) {
			const q = "INSERT INTO outbox(payload) VALUES (?)"
			m1 := mkAutoLearnExecMockWithAuth("m-"+tc.name, q, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: tc.rec},
			}, 1, t0, "shop", "root")
			mm := makeFilledExactMySQLManager(t, "tc-"+tc.name, []*models.Mock{m1}, []*models.Mock{m1}, winStart, winEnd)
			req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: tc.live},
			}, "shop", "root")
			if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng); err != nil || ok {
				t.Fatalf("%s: nested identity JSON change must be REFUSED (ok=%v err=%v)", tc.name, ok, err)
			}
		})
	}

	t.Run("json_set_nested_tenant_id_refused", func(t *testing.T) {
		const q = "UPDATE outbox SET payload = JSON_SET(payload, '$.tenant.id', ?) WHERE id = 1"
		m1 := mkAutoLearnExecMockWithAuth("m-jsonset-tenant", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "acme"},
		}, 1, t0, "shop", "root")
		mm := makeFilledExactMySQLManager(t, "tc-jsonset-tenant", []*models.Mock{m1}, []*models.Mock{m1}, winStart, winEnd)
		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "beta"},
		}, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng); err != nil || ok {
			t.Fatalf("JSON_SET($.tenant.id, ?) with changed tenant must be REFUSED (ok=%v err=%v)", ok, err)
		}
	})

	t.Run("nested_order_amount_unknown_learned", func(t *testing.T) {
		const q = "INSERT INTO outbox(payload) VALUES (?)"
		m1 := mkAutoLearnExecMockWithAuth("m-order-amt", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"order":{"amount":100},"type":"order.paid"}`},
		}, 1, t0, "shop", "root")
		mm := makeFilledExactMySQLManager(t, "tc-order-amt", []*models.Mock{m1}, []*models.Mock{m1}, winStart, winEnd)
		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"order":{"amount":250},"type":"order.paid"}`},
		}, "shop", "root")
		if _, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng); err != nil || !ok {
			t.Fatalf("nested order.amount with unknown value must learn and serve (ok=%v err=%v miss=%s)", ok, err, miss)
		}
		consumed := mm.GetConsumedMocks()
		noise := consumedNoiseByName(consumed, "m-order-amt")
		if _, has := noise["body.parameters.0.value.order.amount"]; !has || len(noise) != 1 {
			t.Fatalf("expected only body.parameters.0.value.order.amount learned, got %v", noise)
		}
		reloaded := persistAndReloadMySQLMocks(t, []*models.Mock{m1}, consumed)
		mm2 := makeFilledExactMySQLManager(t, "tc-order-amt", reloaded, reloaded, winStart, winEnd)
		req2, dctx2 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"order":{"amount":375},"type":"order.paid"}`},
		}, "shop", "root")
		if _, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req2, mm2, dctx2, strictEng); err != nil || !ok {
			t.Fatalf("replay-2 with persisted order.amount leaf noise must pass (ok=%v err=%v miss=%s)", ok, err, miss)
		}
		mm3 := makeFilledExactMySQLManager(t, "tc-order-amt", reloaded, reloaded, winStart, winEnd)
		req3, dctx3 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"order":{"amount":375},"type":"order.cancelled"}`},
		}, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req3, mm3, dctx3, strictEng); err != nil || ok {
			t.Fatalf("replay-2 with changed neighboring type leaf must be REFUSED (ok=%v err=%v)", ok, err)
		}
	})
}

func TestMySQLAutoLearn_JSONParamWithIdentityRefusedAndFixAlongs(t *testing.T) {
	t0 := time.Date(2026, 4, 20, 12, 0, 0, 0, time.UTC)
	winStart := t0.Add(-time.Second)
	winEnd := t0.Add(time.Minute)

	detectEng := replayer.NoiseEngineForTest(true, false)
	strictEng := replayer.NoiseEngineForTest(false, false)

	// Leaf-scoped JSON identity guard: when only a
	// non-identity leaf (order.amount) drifts inside a JSON parameter holding
	// an identity key (tenant.id, tenant.data.id, entries[].account.id,
	// seller.id), learning saves ONLY the exact leaf mark
	// (body.parameters.0.value.order.amount), NEVER the whole parameter.
	// Replay 2 passes with the same identity and a new amount, and REFUSES
	// any change to the neighboring identity leaf.
	leafScopedJSONWithIdentity := []struct {
		name     string
		rec      string
		live1    string
		live2OK  string
		live2Bad string
	}{
		{
			name:     "tenant_id_present_only_amount_drifted_leaf_only",
			rec:      `{"tenant":{"id":"acme"},"order":{"amount":100}}`,
			live1:    `{"tenant":{"id":"acme"},"order":{"amount":250}}`,
			live2OK:  `{"tenant":{"id":"acme"},"order":{"amount":375}}`,
			live2Bad: `{"tenant":{"id":"beta"},"order":{"amount":375}}`,
		},
		{
			name:     "deep_tenant_data_id_present_only_amount_drifted_leaf_only",
			rec:      `{"tenant":{"data":{"id":"acme"}},"order":{"amount":100}}`,
			live1:    `{"tenant":{"data":{"id":"acme"}},"order":{"amount":250}}`,
			live2OK:  `{"tenant":{"data":{"id":"acme"}},"order":{"amount":375}}`,
			live2Bad: `{"tenant":{"data":{"id":"beta"}},"order":{"amount":375}}`,
		},
		{
			name:     "list_account_id_present_only_amount_drifted_leaf_only",
			rec:      `{"entries":[{"account":{"id":"acc-1"}}],"order":{"amount":100}}`,
			live1:    `{"entries":[{"account":{"id":"acc-1"}}],"order":{"amount":250}}`,
			live2OK:  `{"entries":[{"account":{"id":"acc-1"}}],"order":{"amount":375}}`,
			live2Bad: `{"entries":[{"account":{"id":"acc-2"}}],"order":{"amount":375}}`,
		},
		{
			name:     "seller_id_present_only_amount_drifted_leaf_only",
			rec:      `{"seller":{"id":"s-1"},"order":{"amount":100}}`,
			live1:    `{"seller":{"id":"s-1"},"order":{"amount":250}}`,
			live2OK:  `{"seller":{"id":"s-1"},"order":{"amount":375}}`,
			live2Bad: `{"seller":{"id":"s-2"},"order":{"amount":375}}`,
		},
	}

	for _, tc := range leafScopedJSONWithIdentity {
		t.Run(tc.name, func(t *testing.T) {
			const q = "INSERT INTO outbox(payload) VALUES (?)"
			m1 := mkAutoLearnExecMockWithAuth("m-"+tc.name, q, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: tc.rec},
			}, 1, t0, "shop", "root")
			mm := makeFilledExactMySQLManager(t, "tc-"+tc.name, []*models.Mock{m1}, []*models.Mock{m1}, winStart, winEnd)
			req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: tc.live1},
			}, "shop", "root")
			if _, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng); err != nil || !ok {
				t.Fatalf("%s: leaf-only amount drift must learn and serve (ok=%v err=%v miss=%s)", tc.name, ok, err, miss)
			}
			consumed := mm.GetConsumedMocks()
			noise := consumedNoiseByName(consumed, "m-"+tc.name)
			if _, has := noise["body.parameters.0.value.order.amount"]; !has || len(noise) != 1 {
				t.Fatalf("%s: expected only body.parameters.0.value.order.amount learned (never whole param), got %v", tc.name, noise)
			}
			reloaded := persistAndReloadMySQLMocks(t, []*models.Mock{m1}, consumed)
			mm2 := makeFilledExactMySQLManager(t, "tc-"+tc.name, reloaded, reloaded, winStart, winEnd)
			req2, dctx2 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: tc.live2OK},
			}, "shop", "root")
			if _, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req2, mm2, dctx2, strictEng); err != nil || !ok {
				t.Fatalf("%s: replay-2 with same identity and new amount must pass (ok=%v err=%v miss=%s)", tc.name, ok, err, miss)
			}
			mm3 := makeFilledExactMySQLManager(t, "tc-"+tc.name, reloaded, reloaded, winStart, winEnd)
			req3, dctx3 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: tc.live2Bad},
			}, "shop", "root")
			if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req3, mm3, dctx3, strictEng); err != nil || ok {
				t.Fatalf("%s: replay-2 with changed neighboring identity leaf must be REFUSED (ok=%v err=%v)", tc.name, ok, err)
			}
		})
	}

	t.Run("pure_order_amount_json_still_learned_and_replay2_passes", func(t *testing.T) {
		const q = "INSERT INTO outbox(payload) VALUES (?)"
		m1 := mkAutoLearnExecMockWithAuth("m-pure-order", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"order":{"amount":100,"currency":"USD"}}`},
		}, 1, t0, "shop", "root")
		mm := makeFilledExactMySQLManager(t, "tc-pure-order", []*models.Mock{m1}, []*models.Mock{m1}, winStart, winEnd)
		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"order":{"amount":250,"currency":"USD"}}`},
		}, "shop", "root")
		if _, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng); err != nil || !ok {
			t.Fatalf("pure order.amount JSON without identity key must learn and serve (ok=%v err=%v miss=%s)", ok, err, miss)
		}
		consumed := mm.GetConsumedMocks()
		noise := consumedNoiseByName(consumed, "m-pure-order")
		if _, has := noise["body.parameters.0.value.order.amount"]; !has || len(noise) != 1 {
			t.Fatalf("expected only body.parameters.0.value.order.amount learned, got %v", noise)
		}
		reloaded := persistAndReloadMySQLMocks(t, []*models.Mock{m1}, consumed)
		mm2 := makeFilledExactMySQLManager(t, "tc-pure-order", reloaded, reloaded, winStart, winEnd)
		req2, dctx2 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"order":{"amount":375,"currency":"USD"}}`},
		}, "shop", "root")
		if _, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req2, mm2, dctx2, strictEng); err != nil || !ok {
			t.Fatalf("replay-2 with persisted pure order.amount leaf noise must pass (ok=%v err=%v miss=%s)", ok, err, miss)
		}
		mm3 := makeFilledExactMySQLManager(t, "tc-pure-order", reloaded, reloaded, winStart, winEnd)
		req3, dctx3 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"order":{"amount":375,"currency":"EUR"}}`},
		}, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req3, mm3, dctx3, strictEng); err != nil || ok {
			t.Fatalf("replay-2 with changed neighboring currency leaf must be REFUSED (ok=%v err=%v)", ok, err)
		}
	})

	t.Run("json_set_dynamic_path_placeholder_keeps_index_aligned", func(t *testing.T) {
		const q = "UPDATE outbox SET a = JSON_SET(a, ?, ?), b = JSON_SET(b, '$.tenant.id', ?) WHERE id = 1"
		m1 := mkAutoLearnExecMockWithAuth("m-jsonset-dynpath", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "$.note"},
			{Type: uint16(mysql.FieldTypeString), Value: "n1"},
			{Type: uint16(mysql.FieldTypeString), Value: "acme"},
		}, 1, t0, "shop", "root")
		mm := makeFilledExactMySQLManager(t, "tc-jsonset-dynpath", []*models.Mock{m1}, []*models.Mock{m1}, winStart, winEnd)
		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "$.note"},
			{Type: uint16(mysql.FieldTypeString), Value: "n1"},
			{Type: uint16(mysql.FieldTypeString), Value: "beta"},
		}, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng); err != nil || ok {
			t.Fatalf("JSON_SET with earlier ? path placeholder must still align param index and refuse $.tenant.id change (ok=%v err=%v)", ok, err)
		}
	})

	t.Run("inline_com_query_json_set_tenant_id_refused", func(t *testing.T) {
		m1 := mkAutoLearnQueryMock("m-inline-jsonset", "UPDATE outbox SET payload = JSON_SET(payload, '$.tenant.id', 'acme') WHERE id = 1", 1, t0)
		mm := makeFilledExactMySQLManager(t, "tc-inline-jsonset", []*models.Mock{m1}, []*models.Mock{m1}, winStart, winEnd)
		req, dctx := mkAutoLearnQueryLive("UPDATE outbox SET payload = JSON_SET(payload, '$.tenant.id', 'beta') WHERE id = 1")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng); err != nil || ok {
			t.Fatalf("inline COM_QUERY JSON_SET($.tenant.id, 'beta') must be REFUSED (ok=%v err=%v)", ok, err)
		}
	})

	t.Run("inline_com_query_json_literal_with_tenant_id_leaf_only", func(t *testing.T) {
		m1 := mkAutoLearnQueryMock("m-inline-json-tenant", `INSERT INTO outbox(payload) VALUES ('{"tenant":{"id":"acme"},"order":{"amount":100}}')`, 1, t0)
		mm := makeFilledExactMySQLManager(t, "tc-inline-json-tenant", []*models.Mock{m1}, []*models.Mock{m1}, winStart, winEnd)
		req, dctx := mkAutoLearnQueryLive(`INSERT INTO outbox(payload) VALUES ('{"tenant":{"id":"acme"},"order":{"amount":250}}')`)
		if _, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng); err != nil || !ok {
			t.Fatalf("inline COM_QUERY JSON literal leaf-only amount drift must learn and serve (ok=%v err=%v miss=%s)", ok, err, miss)
		}
		consumed := mm.GetConsumedMocks()
		noise := consumedNoiseByName(consumed, "m-inline-json-tenant")
		if _, has := noise["body.query.literals.0.order.amount"]; !has || len(noise) != 1 {
			t.Fatalf("expected only body.query.literals.0.order.amount learned (never whole literal), got %v", noise)
		}
		reloaded := persistAndReloadMySQLMocks(t, []*models.Mock{m1}, consumed)
		mm2 := makeFilledExactMySQLManager(t, "tc-inline-json-tenant", reloaded, reloaded, winStart, winEnd)
		req2, dctx2 := mkAutoLearnQueryLive(`INSERT INTO outbox(payload) VALUES ('{"tenant":{"id":"acme"},"order":{"amount":375}}')`)
		if _, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req2, mm2, dctx2, strictEng); err != nil || !ok {
			t.Fatalf("replay-2 with same tenant.id and new amount must pass (ok=%v err=%v miss=%s)", ok, err, miss)
		}
		mm3 := makeFilledExactMySQLManager(t, "tc-inline-json-tenant", reloaded, reloaded, winStart, winEnd)
		req3, dctx3 := mkAutoLearnQueryLive(`INSERT INTO outbox(payload) VALUES ('{"tenant":{"id":"beta"},"order":{"amount":375}}')`)
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req3, mm3, dctx3, strictEng); err != nil || ok {
			t.Fatalf("replay-2 with changed neighboring tenant.id leaf must be REFUSED (ok=%v err=%v)", ok, err)
		}
	})
}

func TestMySQLAutoLearn_OrdinaryDoorUUIDWithTenantDoesNotWriteBlanketMark(t *testing.T) {
	t0 := time.Date(2026, 4, 20, 12, 0, 0, 0, time.UTC)
	winStart := t0.Add(-time.Second)
	winEnd := t0.Add(time.Minute)

	detectEng := replayer.NoiseEngineForTest(true, false)
	strictEng := replayer.NoiseEngineForTest(false, false)

	t.Run("exec_outbox_uuid_drifts_with_tenant_no_blanket_mark_and_replay2_refuses_other_tenant", func(t *testing.T) {
		const q = "INSERT INTO outbox(payload) VALUES (?)"
		m1 := mkAutoLearnExecMockWithAuth("m-outbox-uuid", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"tenant":"acme","event":"order.created","event_id":"11111111-2222-4333-8444-555555555555"}`},
		}, 1, t0, "shop", "root")
		mm := makeFilledExactMySQLManager(t, "tc-outbox-uuid", []*models.Mock{m1}, []*models.Mock{m1}, winStart, winEnd)
		req1, dctx1 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"tenant":"acme","event":"order.created","event_id":"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"}`},
		}, "shop", "root")
		if _, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req1, mm, dctx1, detectEng); err != nil || !ok {
			t.Fatalf("learn run with new UUID and same tenant must be served by normal door (ok=%v err=%v miss=%s)", ok, err, miss)
		}
		reloaded := persistAndReloadMySQLMocks(t, []*models.Mock{m1}, mm.GetConsumedMocks())
		if len(reloaded[0].Spec.ReqBodyNoise) > 0 {
			t.Fatalf("ordinary detection must NOT write a blanket parameter mark when JSON holds tenant: got %v", reloaded[0].Spec.ReqBodyNoise)
		}
		// Replay 2 (plain keploy test, detection off): another tenant must be REFUSED.
		mm2 := makeFilledExactMySQLManager(t, "tc-outbox-uuid", reloaded, reloaded, winStart, winEnd)
		req2, dctx2 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"tenant":"beta","event":"order.created","event_id":"cccccccc-dddd-4eee-8fff-999999999999"}`},
		}, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req2, mm2, dctx2, strictEng); err != nil || ok {
			t.Fatalf("replay-2 with changed tenant beta must be REFUSED (ok=%v err=%v)", ok, err)
		}
		// Replay 2 with same tenant and another fresh UUID must still pass via normal door without any mark.
		mm3 := makeFilledExactMySQLManager(t, "tc-outbox-uuid", reloaded, reloaded, winStart, winEnd)
		req3, dctx3 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"tenant":"acme","event":"order.created","event_id":"12345678-1234-4123-8123-123456789abc"}`},
		}, "shop", "root")
		if _, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req3, mm3, dctx3, strictEng); err != nil || !ok {
			t.Fatalf("replay-2 with same tenant acme and fresh UUID must still pass (ok=%v err=%v miss=%s)", ok, err, miss)
		}
	})

	t.Run("extra_identity_spellings_account_number_created_by_user_hyphen_id_leaf_only", func(t *testing.T) {
		cases := []struct {
			name     string
			rec      string
			live1    string
			live2OK  string
			live2Bad string
		}{
			{"account_number", `{"account_number":"A1","order":{"amount":100}}`, `{"account_number":"A1","order":{"amount":250}}`, `{"account_number":"A1","order":{"amount":375}}`, `{"account_number":"A2","order":{"amount":375}}`},
			{"created_by", `{"created_by":"u1","order":{"amount":100}}`, `{"created_by":"u1","order":{"amount":250}}`, `{"created_by":"u1","order":{"amount":375}}`, `{"created_by":"u2","order":{"amount":375}}`},
			{"user-id", `{"user-id":"u1","order":{"amount":100}}`, `{"user-id":"u1","order":{"amount":250}}`, `{"user-id":"u1","order":{"amount":375}}`, `{"user-id":"u2","order":{"amount":375}}`},
		}
		for _, tc := range cases {
			const q = "INSERT INTO outbox(payload) VALUES (?)"
			m1 := mkAutoLearnExecMockWithAuth("m-"+tc.name, q, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: tc.rec},
			}, 1, t0, "shop", "root")
			mm := makeFilledExactMySQLManager(t, "tc-"+tc.name, []*models.Mock{m1}, []*models.Mock{m1}, winStart, winEnd)
			req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: tc.live1},
			}, "shop", "root")
			if _, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng); err != nil || !ok {
				t.Fatalf("%s: leaf-only amount drift must learn and serve (ok=%v err=%v miss=%s)", tc.name, ok, err, miss)
			}
			consumed := mm.GetConsumedMocks()
			noise := consumedNoiseByName(consumed, "m-"+tc.name)
			if _, has := noise["body.parameters.0.value.order.amount"]; !has || len(noise) != 1 {
				t.Fatalf("%s: expected only body.parameters.0.value.order.amount learned, got %v", tc.name, noise)
			}
			reloaded := persistAndReloadMySQLMocks(t, []*models.Mock{m1}, consumed)
			mm2 := makeFilledExactMySQLManager(t, "tc-"+tc.name, reloaded, reloaded, winStart, winEnd)
			req2, dctx2 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: tc.live2OK},
			}, "shop", "root")
			if _, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req2, mm2, dctx2, strictEng); err != nil || !ok {
				t.Fatalf("%s: replay-2 with same identity and new amount must pass (ok=%v err=%v miss=%s)", tc.name, ok, err, miss)
			}
			mm3 := makeFilledExactMySQLManager(t, "tc-"+tc.name, reloaded, reloaded, winStart, winEnd)
			req3, dctx3 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: tc.live2Bad},
			}, "shop", "root")
			if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req3, mm3, dctx3, strictEng); err != nil || ok {
				t.Fatalf("%s: replay-2 with changed neighboring identity leaf must be REFUSED (ok=%v err=%v)", tc.name, ok, err)
			}
		}
	})
}

func TestMySQLAutoLearn_CamelCaseColumnInlineAndStrictOutside(t *testing.T) {
	t0 := time.Date(2026, 4, 20, 12, 0, 0, 0, time.UTC)
	winStart := t0.Add(-time.Second)
	winEnd := t0.Add(time.Minute)

	detectEng := replayer.NoiseEngineForTest(true, false)
	plainEng := replayer.NoiseEngineForTest(false, false)
	strictEng := replayer.NoiseEngineForTest(false, true)

	t.Run("camelCase_userEmail_accessToken_tenantCode_no_blanket_mark_and_refuses_other_user", func(t *testing.T) {
		const q = "INSERT INTO outbox(payload) VALUES (?)"
		cases := []struct {
			name  string
			rec   string
			learn string
			other string
		}{
			{
				name:  "userEmail",
				rec:   `{"eventId":"11111111-2222-4333-8444-555555555555","userEmail":"alice@shop.com","action":"login"}`,
				learn: `{"eventId":"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee","userEmail":"alice@shop.com","action":"login"}`,
				other: `{"eventId":"cccccccc-dddd-4eee-8fff-999999999999","userEmail":"bob@shop.com","action":"login"}`,
			},
			{
				name:  "accessToken",
				rec:   `{"eventId":"11111111-2222-4333-8444-555555555555","accessToken":"tok_alice_live","action":"audit"}`,
				learn: `{"eventId":"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee","accessToken":"tok_alice_live","action":"audit"}`,
				other: `{"eventId":"cccccccc-dddd-4eee-8fff-999999999999","accessToken":"tok_bob_live","action":"audit"}`,
			},
			{
				name:  "customerEmail_tenantCode",
				rec:   `{"eventId":"11111111-2222-4333-8444-555555555555","customerEmail":"alice@co.io","tenantCode":"acme"}`,
				learn: `{"eventId":"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee","customerEmail":"alice@co.io","tenantCode":"acme"}`,
				other: `{"eventId":"cccccccc-dddd-4eee-8fff-999999999999","customerEmail":"bob@co.io","tenantCode":"beta"}`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				m1 := mkAutoLearnExecMockWithAuth("m-id-"+tc.name, q, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: tc.rec},
				}, 1, t0, "shop", "root")
				mm := makeFilledExactMySQLManager(t, "tc-id-"+tc.name, []*models.Mock{m1}, []*models.Mock{m1}, winStart, winEnd)
				req1, dctx1 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: tc.learn},
				}, "shop", "root")
				if _, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req1, mm, dctx1, detectEng); err != nil || !ok {
					t.Fatalf("%s: learn run with new UUID must be served (ok=%v err=%v miss=%s)", tc.name, ok, err, miss)
				}
				reloaded := persistAndReloadMySQLMocks(t, []*models.Mock{m1}, mm.GetConsumedMocks())
				if len(reloaded[0].Spec.ReqBodyNoise) > 0 {
					t.Fatalf("%s: ordinary detection must NOT write blanket mark for camelCase identity JSON, got %v", tc.name, reloaded[0].Spec.ReqBodyNoise)
				}
				mm2 := makeFilledExactMySQLManager(t, "tc-id-"+tc.name, reloaded, reloaded, winStart, winEnd)
				req2, dctx2 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: tc.other},
				}, "shop", "root")
				if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req2, mm2, dctx2, plainEng); err != nil || ok {
					t.Fatalf("%s: replay-2 with different user/tenant must be REFUSED (ok=%v err=%v)", tc.name, ok, err)
				}
			})
		}
	})

	t.Run("column_name_profile_with_nested_id_no_blanket_mark", func(t *testing.T) {
		const q = "UPDATE sessions SET profile = ? WHERE kind = ?"
		m1 := mkAutoLearnExecMockWithAuth("m-id-profile", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"id":7,"event_id":"11111111-2222-4333-8444-555555555555"}`},
			{Type: uint16(mysql.FieldTypeString), Value: "web"},
		}, 1, t0, "shop", "root")
		mm := makeFilledExactMySQLManager(t, "tc-id-profile", []*models.Mock{m1}, []*models.Mock{m1}, winStart, winEnd)
		req1, dctx1 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"id":7,"event_id":"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"}`},
			{Type: uint16(mysql.FieldTypeString), Value: "web"},
		}, "shop", "root")
		if _, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req1, mm, dctx1, detectEng); err != nil || !ok {
			t.Fatalf("learn run on profile column with fresh UUID must be served (ok=%v err=%v miss=%s)", ok, err, miss)
		}
		reloaded := persistAndReloadMySQLMocks(t, []*models.Mock{m1}, mm.GetConsumedMocks())
		if len(reloaded[0].Spec.ReqBodyNoise) > 0 {
			t.Fatalf("ordinary detection must pass column name 'profile' so {'id':7} is NOT blanket-marked: got %v", reloaded[0].Spec.ReqBodyNoise)
		}
		mm2 := makeFilledExactMySQLManager(t, "tc-id-profile", reloaded, reloaded, winStart, winEnd)
		req2, dctx2 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"id":8,"event_id":"cccccccc-dddd-4eee-8fff-999999999999"}`},
			{Type: uint16(mysql.FieldTypeString), Value: "web"},
		}, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req2, mm2, dctx2, plainEng); err != nil || ok {
			t.Fatalf("replay-2 with profile id=8 must be REFUSED (ok=%v err=%v)", ok, err)
		}
	})

	t.Run("inline_com_query_outbox_uuid_drifts_with_tenant_no_blanket_mark", func(t *testing.T) {
		m1 := mkAutoLearnQueryMock("m-id-inline", `INSERT INTO outbox(payload) VALUES ('{"tenant":"acme","event_id":"11111111-2222-4333-8444-555555555555"}')`, 1, t0)
		mm := makeFilledExactMySQLManager(t, "tc-id-inline", []*models.Mock{m1}, []*models.Mock{m1}, winStart, winEnd)
		req1, dctx1 := mkAutoLearnQueryLive(`INSERT INTO outbox(payload) VALUES ('{"tenant":"acme","event_id":"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"}')`)
		if _, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req1, mm, dctx1, detectEng); err != nil || !ok {
			t.Fatalf("inline learn run with fresh UUID must be served (ok=%v err=%v miss=%s)", ok, err, miss)
		}
		reloaded := persistAndReloadMySQLMocks(t, []*models.Mock{m1}, mm.GetConsumedMocks())
		if len(reloaded[0].Spec.ReqBodyNoise) > 0 {
			t.Fatalf("inline COM_QUERY ordinary detection must NOT blanket-mark JSON holding tenant: got %v", reloaded[0].Spec.ReqBodyNoise)
		}
		mm2 := makeFilledExactMySQLManager(t, "tc-id-inline", reloaded, reloaded, winStart, winEnd)
		req2, dctx2 := mkAutoLearnQueryLive(`INSERT INTO outbox(payload) VALUES ('{"tenant":"beta","event_id":"cccccccc-dddd-4eee-8fff-999999999999"}')`)
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req2, mm2, dctx2, plainEng); err != nil || ok {
			t.Fatalf("inline replay-2 with changed tenant beta must be REFUSED (ok=%v err=%v)", ok, err)
		}
	})

	makeOutsideMgr := func(t *testing.T, m *models.Mock) *proxy.MockManager {
		t.Helper()
		mc := *m
		mc.TestModeInfo.Lifetime = models.LifetimeSession
		mc.TestModeInfo.IsFiltered = false
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			visit(mc.Name, func() (*models.Mock, error) { return &mc, nil })
			return nil
		})
		// Recorded outside any test window (no open test, in outside/unfiltered pool).
		mm.SetMocksWithWindow(nil, []*models.Mock{&mc}, models.BaseTime, t0.Add(time.Minute))
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "tc-later", Start: t0.Add(10 * time.Minute), End: t0.Add(11 * time.Minute)}})
		mm.ServeExactPool(models.PoolKeyNone, nil)
		return mm
	}

	t.Run("outside_test_exec_outbox_uuid_drift_served_under_mock_noise_strict_and_refuses_other_tenant", func(t *testing.T) {
		const q = "INSERT INTO outbox(payload) VALUES (?)"
		m1 := mkAutoLearnExecMockWithAuth("m-id-out-exec", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"tenant":"acme","event":"order.created","event_id":"f47ac10b-58cc-4372-a567-0e02b2c3d479"}`},
		}, 1, t0, "shop", "root")
		mm1 := makeOutsideMgr(t, m1)
		req1, dctx1 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"tenant":"acme","event":"order.created","event_id":"9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"}`},
		}, "shop", "root")
		if _, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req1, mm1, dctx1, detectEng); err != nil || !ok {
			t.Fatalf("outside-test learn run must be served (ok=%v err=%v miss=%s)", ok, err, miss)
		}
		reloaded := persistAndReloadMySQLMocks(t, []*models.Mock{m1}, mm1.GetConsumedMocks())
		if len(reloaded[0].Spec.ReqBodyNoise) > 0 {
			t.Fatalf("outside-test learn run must NOT write blanket mark on JSON holding tenant: got %v", reloaded[0].Spec.ReqBodyNoise)
		}
		// Replay 2 under --mock-noise-strict ON: same tenant + fresh UUID must be SERVED.
		mm2 := makeOutsideMgr(t, reloaded[0])
		req2, dctx2 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"tenant":"acme","event":"order.created","event_id":"6ba7b810-9dad-41d1-80b4-00c04fd430c8"}`},
		}, "shop", "root")
		if _, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req2, mm2, dctx2, strictEng); err != nil || !ok {
			t.Fatalf("outside-test replay under --mock-noise-strict with same tenant + fresh UUID must be SERVED (ok=%v err=%v miss=%s)", ok, err, miss)
		}
		// Replay 2 under --mock-noise-strict ON: changed tenant must be REFUSED.
		mm3 := makeOutsideMgr(t, reloaded[0])
		req3, dctx3 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"tenant":"beta","event":"order.created","event_id":"6ba7b810-9dad-41d1-80b4-00c04fd430c8"}`},
		}, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req3, mm3, dctx3, strictEng); err != nil || ok {
			t.Fatalf("outside-test replay under --mock-noise-strict with changed tenant must be REFUSED (ok=%v err=%v)", ok, err)
		}
		// Replay 2 under --mock-noise-strict ON: changed non-app-minted field must be REFUSED.
		mm4 := makeOutsideMgr(t, reloaded[0])
		req4, dctx4 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"tenant":"acme","event":"order.cancelled","event_id":"6ba7b810-9dad-41d1-80b4-00c04fd430c8"}`},
		}, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req4, mm4, dctx4, strictEng); err != nil || ok {
			t.Fatalf("outside-test replay under --mock-noise-strict with changed plain field must be REFUSED (ok=%v err=%v)", ok, err)
		}
	})

	t.Run("outside_test_inline_outbox_uuid_drift_served_under_mock_noise_strict_and_refuses_other_tenant", func(t *testing.T) {
		m1 := mkAutoLearnQueryMock("m-id-out-inline", `INSERT INTO outbox(payload) VALUES ('{"tenant":"acme","event":"order.created","event_id":"f47ac10b-58cc-4372-a567-0e02b2c3d479"}')`, 1, t0)
		mm1 := makeOutsideMgr(t, m1)
		req1, dctx1 := mkAutoLearnQueryLive(`INSERT INTO outbox(payload) VALUES ('{"tenant":"acme","event":"order.created","event_id":"9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"}')`)
		if _, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req1, mm1, dctx1, detectEng); err != nil || !ok {
			t.Fatalf("outside-test inline learn run must be served (ok=%v err=%v miss=%s)", ok, err, miss)
		}
		reloaded := persistAndReloadMySQLMocks(t, []*models.Mock{m1}, mm1.GetConsumedMocks())
		if len(reloaded[0].Spec.ReqBodyNoise) > 0 {
			t.Fatalf("outside-test inline learn run must NOT write blanket mark on JSON holding tenant: got %v", reloaded[0].Spec.ReqBodyNoise)
		}
		mm2 := makeOutsideMgr(t, reloaded[0])
		req2, dctx2 := mkAutoLearnQueryLive(`INSERT INTO outbox(payload) VALUES ('{"tenant":"acme","event":"order.created","event_id":"6ba7b810-9dad-41d1-80b4-00c04fd430c8"}')`)
		if _, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req2, mm2, dctx2, strictEng); err != nil || !ok {
			t.Fatalf("outside-test inline replay under --mock-noise-strict with same tenant + fresh UUID must be SERVED (ok=%v err=%v miss=%s)", ok, err, miss)
		}
		mm3 := makeOutsideMgr(t, reloaded[0])
		req3, dctx3 := mkAutoLearnQueryLive(`INSERT INTO outbox(payload) VALUES ('{"tenant":"beta","event":"order.created","event_id":"6ba7b810-9dad-41d1-80b4-00c04fd430c8"}')`)
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req3, mm3, dctx3, strictEng); err != nil || ok {
			t.Fatalf("outside-test inline replay under --mock-noise-strict with changed tenant must be REFUSED (ok=%v err=%v)", ok, err)
		}
	})
}

func TestMySQLAutoLearn_TieOverlapOversizedSkipAnd512KiB(t *testing.T) {
	t0 := time.Date(2026, 4, 20, 12, 0, 0, 0, time.UTC)
	winStart := t0.Add(-time.Second)
	winEnd := t0.Add(time.Minute)
	detectEng := replayer.NoiseEngineForTest(true, false)

	t.Run("a_learn_whotext_plain_text_reversed_order_picks_matching_customer", func(t *testing.T) {
		const q = "INSERT INTO notes(msg) VALUES (?)"
		mAlice := mkAutoLearnExecMockWithAuth("m-who-alice", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "region=north team=alpha ticket=old1"},
		}, 11, t0, "shop", "root")
		mBob := mkAutoLearnExecMockWithAuth("m-who-bob", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "region=south team=beta ticket=old2"},
		}, 22, t0.Add(time.Second), "shop", "root")
		mm := makeFilledExactMySQLManager(t, "tc-who-text", []*models.Mock{mAlice, mBob}, []*models.Mock{mAlice, mBob}, winStart, winEnd)

		// Ask in REVERSED order (beta first, with one word changed): must pick mBob (22), never mAlice (11).
		req1, dctx1 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "region=south team=beta ticket=new9"},
		}, "shop", "root")
		resp1, ok1, miss1, err1 := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req1, mm, dctx1, detectEng)
		if err1 != nil || !ok1 {
			t.Fatalf("reversed beta call must be served (ok=%v err=%v miss=%s)", ok1, err1, miss1)
		}
		if got := okRowsOf(resp1); got != 22 {
			t.Fatalf("learn.whotext plain text reversed order got AffectedRows=%d, want 22 (mBob, not mAlice 11)", got)
		}
		req2, dctx2 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "region=north team=alpha ticket=new8"},
		}, "shop", "root")
		resp2, ok2, miss2, err2 := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req2, mm, dctx2, detectEng)
		if err2 != nil || !ok2 {
			t.Fatalf("second alpha call must be served (ok=%v err=%v miss=%s)", ok2, err2, miss2)
		}
		if got := okRowsOf(resp2); got != 11 {
			t.Fatalf("learn.whotext plain text second call got AffectedRows=%d, want 11 (mAlice)", got)
		}
	})

	t.Run("a_afteropt_marked_swap_and_join_reversed_order_picks_matching_customer", func(t *testing.T) {
		defaultEng := replayer.NoiseEngineForTest(false, false)
		const q = "INSERT INTO notes(msg) VALUES (?)"
		mAlice := mkAutoLearnExecMockWithAuth("m-marked-alice", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "invoice_alice_morning_4711"},
		}, 11, t0, "shop", "root")
		mAlice.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}
		mBob := mkAutoLearnExecMockWithAuth("m-marked-bob", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "invoice_bob_morning_4712"},
		}, 22, t0.Add(time.Second), "shop", "root")
		mBob.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}
		mm := makeFilledExactMySQLManager(t, "tc-who-marked-prep", []*models.Mock{mAlice, mBob}, []*models.Mock{mAlice, mBob}, winStart, winEnd)

		req1, dctx1 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "invoice_bob_evening_9999"},
		}, "shop", "root")
		resp1, ok1, miss1, err1 := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req1, mm, dctx1, defaultEng)
		if err1 != nil || !ok1 {
			t.Fatalf("marked prepared swapword bob must be served (ok=%v err=%v miss=%s)", ok1, err1, miss1)
		}
		if got := okRowsOf(resp1); got != 22 {
			t.Fatalf("marked prepared swapword bob got AffectedRows=%d, want 22 (mBob, not mAlice 11)", got)
		}
		req2, dctx2 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "invoice_alice_evening_9998"},
		}, "shop", "root")
		resp2, ok2, miss2, err2 := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req2, mm, dctx2, defaultEng)
		if err2 != nil || !ok2 {
			t.Fatalf("marked prepared swapword alice must be served (ok=%v err=%v miss=%s)", ok2, err2, miss2)
		}
		if got := okRowsOf(resp2); got != 11 {
			t.Fatalf("marked prepared swapword alice got AffectedRows=%d, want 11 (mAlice)", got)
		}

		// Text-literal marked recordings in default replay (learnwho join_l / text_l / code_l).
		mlAlice := mkAutoLearnQueryMock("m-marked-lit-alice", "INSERT INTO notes(msg) VALUES ('invoice_alice_morning_4711')", 11, t0)
		mlAlice.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}}
		mlBob := mkAutoLearnQueryMock("m-marked-lit-bob", "INSERT INTO notes(msg) VALUES ('invoice_bob_morning_4712')", 22, t0.Add(time.Second))
		mlBob.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}}
		mmLit := makeFilledExactMySQLManager(t, "tc-who-marked-lit", []*models.Mock{mlAlice, mlBob}, []*models.Mock{mlAlice, mlBob}, winStart, winEnd)

		lreq1, ldctx1 := mkAutoLearnQueryLive("INSERT INTO notes(msg) VALUES ('invoice_bob_evening_9999')")
		lresp1, lok1, lmiss1, lerr1 := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), lreq1, mmLit, ldctx1, defaultEng)
		if lerr1 != nil || !lok1 {
			t.Fatalf("marked literal swapword bob must be served (ok=%v err=%v miss=%s)", lok1, lerr1, lmiss1)
		}
		if got := okRowsOf(lresp1); got != 22 {
			t.Fatalf("marked literal swapword bob got AffectedRows=%d, want 22 (mlBob, not mlAlice 11)", got)
		}

		// Also cover learnwho text ("Report for alice, run N") and code ("for alice K7QX-4031")
		// in both prepared and inline text-literal forms with default engine (marked).
		for _, tc := range []struct {
			name  string
			a, b  string
			liveB string
			liveA string
		}{
			{
				name:  "text",
				a:     "Report for alice, run 4711",
				b:     "Report for bob, run 4712",
				liveB: "Summary for bob, run 9999",
				liveA: "Summary for alice, run 9998",
			},
			{
				name:  "code",
				a:     "for alice K7QX-4031",
				b:     "for bob K7QX-4032",
				liveB: "with bob K7QX-9999",
				liveA: "with alice K7QX-9998",
			},
		} {
			mpA := mkAutoLearnExecMockWithAuth("m-mp-"+tc.name+"-a", q, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: tc.a}}, 11, t0, "shop", "root")
			mpA.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}
			mpB := mkAutoLearnExecMockWithAuth("m-mp-"+tc.name+"-b", q, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: tc.b}}, 22, t0.Add(time.Second), "shop", "root")
			mpB.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}
			mmp := makeFilledExactMySQLManager(t, "tc-mp-"+tc.name, []*models.Mock{mpA, mpB}, []*models.Mock{mpA, mpB}, winStart, winEnd)
			pr1, pd1 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: tc.liveB}}, "shop", "root")
			if r, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), pr1, mmp, pd1, defaultEng); err != nil || !ok || okRowsOf(r) != 22 {
				t.Fatalf("marked prepared %s bob: want 22, got %d ok=%v err=%v miss=%s", tc.name, okRowsOf(r), ok, err, miss)
			}
			pr2, pd2 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: tc.liveA}}, "shop", "root")
			if r, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), pr2, mmp, pd2, defaultEng); err != nil || !ok || okRowsOf(r) != 11 {
				t.Fatalf("marked prepared %s alice: want 11, got %d ok=%v err=%v miss=%s", tc.name, okRowsOf(r), ok, err, miss)
			}

			mtA := mkAutoLearnQueryMock("m-mt-"+tc.name+"-a", fmt.Sprintf("INSERT INTO notes(msg) VALUES ('%s')", tc.a), 11, t0)
			mtA.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}}
			mtB := mkAutoLearnQueryMock("m-mt-"+tc.name+"-b", fmt.Sprintf("INSERT INTO notes(msg) VALUES ('%s')", tc.b), 22, t0.Add(time.Second))
			mtB.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}}
			mmt := makeFilledExactMySQLManager(t, "tc-mt-"+tc.name, []*models.Mock{mtA, mtB}, []*models.Mock{mtA, mtB}, winStart, winEnd)
			tr1, td1 := mkAutoLearnQueryLive(fmt.Sprintf("INSERT INTO notes(msg) VALUES ('%s')", tc.liveB))
			if r, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), tr1, mmt, td1, defaultEng); err != nil || !ok || okRowsOf(r) != 22 {
				t.Fatalf("marked literal %s bob: want 22, got %d ok=%v err=%v miss=%s", tc.name, okRowsOf(r), ok, err, miss)
			}
		}
	})

	t.Run("a_learn_whotext_json_reversed_order_picks_matching_members", func(t *testing.T) {
		const q = "INSERT INTO summaries(doc) VALUES (?)"
		mA := mkAutoLearnExecMockWithAuth("m-jwho-a", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"region":"emea","tier":"gold","note":"alpha-old"}`},
		}, 31, t0, "shop", "root")
		mB := mkAutoLearnExecMockWithAuth("m-jwho-b", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"region":"apac","tier":"silver","note":"beta-old"}`},
		}, 42, t0.Add(time.Second), "shop", "root")
		mm := makeFilledExactMySQLManager(t, "tc-who-json", []*models.Mock{mA, mB}, []*models.Mock{mA, mB}, winStart, winEnd)

		req1, dctx1 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"region":"apac","tier":"silver","note":"beta-new"}`},
		}, "shop", "root")
		resp1, ok1, miss1, err1 := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req1, mm, dctx1, detectEng)
		if err1 != nil || !ok1 {
			t.Fatalf("reversed JSON apac call must be served (ok=%v err=%v miss=%s)", ok1, err1, miss1)
		}
		if got := okRowsOf(resp1); got != 42 {
			t.Fatalf("learn.whotext JSON reversed order got AffectedRows=%d, want 42 (mB, not mA 31)", got)
		}
		consumed := mm.GetConsumedMocks()
		noise := consumedNoiseByName(consumed, "m-jwho-b")
		if _, has := noise["body.parameters.0.value.note"]; !has || len(noise) != 1 {
			t.Fatalf("expected only body.parameters.0.value.note learned on m-jwho-b, got %v", noise)
		}
		reloaded := persistAndReloadMySQLMocks(t, []*models.Mock{mA, mB}, consumed)
		mm2 := makeFilledExactMySQLManager(t, "tc-who-json", reloaded, reloaded, winStart, winEnd)
		req2, dctx2 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"region":"apac","tier":"silver","note":"beta-3"}`},
		}, "shop", "root")
		if resp2, ok2, miss2, err2 := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req2, mm2, dctx2, nil); err2 != nil || !ok2 || okRowsOf(resp2) != 42 {
			t.Fatalf("replay-2 with persisted note leaf must serve mB (42): ok=%v rows=%d err=%v miss=%s", ok2, okRowsOf(resp2), err2, miss2)
		}
		mm3 := makeFilledExactMySQLManager(t, "tc-who-json", reloaded, reloaded, winStart, winEnd)
		req3, dctx3 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"region":"emea","tier":"silver","note":"beta-3"}`},
		}, "shop", "root")
		if _, ok3, _, err3 := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req3, mm3, dctx3, nil); err3 != nil || ok3 {
			t.Fatalf("replay-2 with changed neighboring region leaf must be REFUSED (ok=%v err=%v)", ok3, err3)
		}
	})

	t.Run("b_single_oversized_2mib_response_skipped_without_disabling_set_learning", func(t *testing.T) {
		const q = "INSERT INTO autoamt_w(amount, city) VALUES (?, ?)"
		mBig := &models.Mock{
			Version: models.GetVersion(),
			Name:    "m-big-resp",
			Kind:    models.MySQL,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks", "database": "shop", "username": "root"},
				ReqTimestampMock: t0.Add(-5 * time.Second),
				ResTimestampMock: t0.Add(-4 * time.Second),
				MySQLRequests: []mysql.Request{
					{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{Type: "COM_QUERY"},
							Message: &mysql.QueryPacket{
								Query: "SELECT blob_text FROM exports WHERE id = 1",
							},
						},
					},
				},
				MySQLResponses: []mysql.Response{
					{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{Type: "MySQLTextResultSet"},
							Message: &mysql.TextResultSet{
								Columns: []*mysql.ColumnDefinition41{{Name: "blob_text"}},
								Rows: []*mysql.TextRow{
									{Values: []mysql.ColumnEntry{{Name: "blob_text", Value: strings.Repeat("Z", 3<<20)}}},
								},
							},
						},
					},
				},
			},
		}
		mTarget := mkAutoLearnExecMockWithAuth("m-after-big", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(5100)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0, "shop", "root")
		mm := makeFilledExactMySQLManager(t, "tc-big-resp", []*models.Mock{mBig, mTarget}, []*models.Mock{mTarget}, winStart, winEnd)

		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(8200)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		if _, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng); err != nil || !ok {
			t.Fatalf("single oversized 3 MiB response in set must be skipped, NOT disable learning for mTarget (ok=%v err=%v miss=%s)", ok, err, miss)
		}
	})

	t.Run("b_5000_recordings_set_learns_unknown_and_refuses_known_value_from_4999th", func(t *testing.T) {
		const q = "INSERT INTO bulk_items(code, city) VALUES (?, ?)"
		const total = 5000
		allMocks := make([]*models.Mock, 0, total)
		for i := 0; i < total-1; i++ {
			if i == total-2 {
				allMocks = append(allMocks, mkAutoLearnExecMockWithAuth(
					fmt.Sprintf("m-5k-%04d", i),
					q,
					[]mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("SKU-BULK-%05d", i)},
						{Type: uint16(mysql.FieldTypeString), Value: "Mumbai"},
					},
					1,
					t0.Add(-time.Duration(total-i)*time.Millisecond),
					"shop", "root",
				))
				continue
			}
			allMocks = append(allMocks, mkAutoLearnExecMockWithAuth(
				fmt.Sprintf("m-5k-%04d", i),
				"SELECT id FROM catalog WHERE sku = ?",
				[]mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("SKU-BULK-%05d", i)}},
				1,
				t0.Add(-time.Duration(total-i)*time.Millisecond),
				"shop", "root",
			))
		}
		mTarget := mkAutoLearnExecMockWithAuth("m-5k-target", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "CODE-OLD-0001"},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0, "shop", "root")
		allMocks = append(allMocks, mTarget)

		// 1) Unknown new value in a 5,000-recording set must learn and serve.
		mm1 := makeFilledExactMySQLManager(t, "tc-5k-learn", allMocks, []*models.Mock{mTarget}, winStart, winEnd)
		req1, dctx1 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "CODE-BRAND-NEW-9999"},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		if _, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req1, mm1, dctx1, detectEng); err != nil || !ok {
			t.Fatalf("5,000-recording set must learn unknown value without silent cap (ok=%v err=%v miss=%s)", ok, err, miss)
		}

		// 2) Value known on the same statement at recording #4998 (past 4,096!) must still be REFUSED.
		mTarget2 := mkAutoLearnExecMockWithAuth("m-5k-target-2", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "CODE-OLD-0001"},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0, "shop", "root")
		allMocks[total-1] = mTarget2
		mm2 := makeFilledExactMySQLManager(t, "tc-5k-known", allMocks, []*models.Mock{mTarget2}, winStart, winEnd)
		req2, dctx2 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "SKU-BULK-04998"},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req2, mm2, dctx2, detectEng); err != nil || ok {
			t.Fatalf("value from same-statement recording #4998 (past 4,096) in 5,000-recording set must be REFUSED (ok=%v err=%v)", ok, err)
		}
	})

	t.Run("c_decoded_request_body_over_512kib_not_learned", func(t *testing.T) {
		const q = "INSERT INTO blobs(note, city) VALUES (?, ?)"
		bigBlob := strings.Repeat("a", 520<<10)
		// C1: >512 KiB request with plain-word drift (Pune -> Surat) must NOT be auto-learned or served.
		mBigReq := mkAutoLearnExecMockWithAuth("m-over-512k-autolearn", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: bigBlob},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0, "shop", "root")
		mm := makeFilledExactMySQLManager(t, "tc-over-512k-c1", []*models.Mock{mBigReq}, []*models.Mock{mBigReq}, winStart, winEnd)

		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: bigBlob},
			{Type: uint16(mysql.FieldTypeString), Value: "Surat"},
		}, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng); err != nil || ok {
			t.Fatalf("decoded request body > 512 KiB must NOT be auto-learned (ok=%v err=%v)", ok, err)
		}

		// C2: >512 KiB request served via normal door must NOT write any learned noise mark onto ReqBodyNoise.
		mBigNorm := mkAutoLearnExecMockWithAuth("m-over-512k-norm", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: bigBlob + "-rec"},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0, "shop", "root")
		mm2 := makeFilledExactMySQLManager(t, "tc-over-512k-c2", []*models.Mock{mBigNorm}, []*models.Mock{mBigNorm}, winStart, winEnd)
		req2, dctx2 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: bigBlob + "-live"},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		_, ok2, _, err2 := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req2, mm2, dctx2, detectEng)
		if err2 != nil {
			t.Fatalf("unexpected error on C2: %v", err2)
		}
		if ok2 {
			reloaded := persistAndReloadMySQLMocks(t, []*models.Mock{mBigNorm}, mm2.GetConsumedMocks())
			if len(reloaded[0].Spec.ReqBodyNoise) > 0 {
				t.Fatalf("decoded request body > 512 KiB served via normal door must NOT learn any ReqBodyNoise mark, got %v", reloaded[0].Spec.ReqBodyNoise)
			}
		}
	})

	t.Run("d_unrelated_word_and_small_number_in_other_stmt_learned_and_cross_index_json_list_vetoed", func(t *testing.T) {
		const qOtherWord = "SELECT id FROM shift_slots WHERE label = ?"
		const qOtherNum = "SELECT id FROM priority_tiers WHERE level = ?"
		const qTarget = "INSERT INTO delivery_notes(note_word, seq_rank) VALUES (?, ?)"

		mOtherWord := mkAutoLearnExecMockWithAuth("m-other-word", qOtherWord, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "evening"},
		}, 1, t0.Add(-2*time.Second), "shop", "root")
		mOtherNum := mkAutoLearnExecMockWithAuth("m-other-num", qOtherNum, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLong), Value: int32(3)},
		}, 2, t0.Add(-time.Second), "shop", "root")
		mTargetWord := mkAutoLearnExecMockWithAuth("m-target-word", qTarget, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "morning"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(7)},
		}, 3, t0, "shop", "root")

		// 1) An unrelated word ("evening") in a DIFFERENT statement must NOT veto learning on qTarget.
		mm1 := makeFilledExactMySQLManager(t, "tc-other-stmt-word", []*models.Mock{mOtherWord, mOtherNum, mTargetWord}, []*models.Mock{mTargetWord}, winStart, winEnd)
		req1, dctx1 := mkAutoLearnExecLiveWithAuth(3, qTarget, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "evening"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(7)},
		}, "shop", "root")
		if _, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req1, mm1, dctx1, detectEng); err != nil || !ok {
			t.Fatalf("unrelated word in another statement must be learned, not vetoed (ok=%v err=%v miss=%s)", ok, err, miss)
		}

		// 2) An ID-shaped number (3) recorded in another mock fails closed under
		// shared CollectForLearn valOwners (never auto-learned across mocks).
		mTargetNum := mkAutoLearnExecMockWithAuth("m-target-num", qTarget, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "morning"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(7)},
		}, 3, t0, "shop", "root")
		mm2 := makeFilledExactMySQLManager(t, "tc-other-stmt-num", []*models.Mock{mOtherWord, mOtherNum, mTargetNum}, []*models.Mock{mTargetNum}, winStart, winEnd)
		req2, dctx2 := mkAutoLearnExecLiveWithAuth(3, qTarget, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "morning"},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(3)},
		}, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req2, mm2, dctx2, detectEng); err != nil || ok || len(mTargetNum.Noise) > 0 {
			t.Fatalf("ID-shaped number in another recording must fail closed under shared valOwners (ok=%v err=%v noise=%v)", ok, err, mTargetNum.Noise)
		}

		// 3) Cross-index JSON list: open-test plain words learn via shared
		// EvaluateLearnGuard, while an ID-shaped cross-index element on the
		// SAME statement stays VETOED via collapsed ".*" path.
		const qJSON = "INSERT INTO tag_batches(payload) VALUES (?)"
		mJSONOther := mkAutoLearnExecMockWithAuth("m-json-other", qJSON, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"tags":["alpha","beta"],"kind":"batch"}`},
		}, 4, t0.Add(-time.Second), "shop", "root")
		mJSONTarget := mkAutoLearnExecMockWithAuth("m-json-target", qJSON, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"tags":["gamma","delta"],"kind":"batch"}`},
		}, 4, t0, "shop", "root")
		mm3 := makeFilledExactMySQLManager(t, "tc-json-list-cross-index", []*models.Mock{mJSONOther, mJSONTarget}, []*models.Mock{mJSONTarget}, winStart, winEnd)
		req3, dctx3 := mkAutoLearnExecLiveWithAuth(4, qJSON, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"tags":["beta","delta"],"kind":"batch"}`},
		}, "shop", "root")
		if _, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req3, mm3, dctx3, detectEng); err != nil || !ok {
			t.Fatalf("open-test plain-word JSON list element must learn via shared EvaluateLearnGuard (ok=%v err=%v miss=%s)", ok, err, miss)
		}
		consumedTags := mm3.GetConsumedMocks()
		tagNoise := consumedNoiseByName(consumedTags, "m-json-target")
		if _, has := tagNoise["body.parameters.0.value.tags[]"]; !has || len(tagNoise) != 1 {
			t.Fatalf("expected only body.parameters.0.value.tags[] learned, got %v", tagNoise)
		}
		reloadedTags := persistAndReloadMySQLMocks(t, []*models.Mock{mJSONTarget}, consumedTags)
		mm3R2 := makeFilledExactMySQLManager(t, "tc-json-list-cross-index", reloadedTags, reloadedTags, winStart, winEnd)
		req3R2, dctx3R2 := mkAutoLearnExecLiveWithAuth(4, qJSON, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"tags":["omega","delta"],"kind":"batch"}`},
		}, "shop", "root")
		if _, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req3R2, mm3R2, dctx3R2, nil); err != nil || !ok {
			t.Fatalf("replay-2 with learned tags[] leaf must pass (ok=%v err=%v miss=%s)", ok, err, miss)
		}
		mm3Bad := makeFilledExactMySQLManager(t, "tc-json-list-cross-index", reloadedTags, reloadedTags, winStart, winEnd)
		req3Bad, dctx3Bad := mkAutoLearnExecLiveWithAuth(4, qJSON, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"tags":["omega","delta"],"kind":"other"}`},
		}, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req3Bad, mm3Bad, dctx3Bad, nil); err != nil || ok {
			t.Fatalf("replay-2 with changed neighboring kind leaf must be REFUSED (ok=%v err=%v)", ok, err)
		}

		// ID-shaped cross-index JSON list element on the SAME statement MUST stay VETOED via collapsed ".*" path.
		mJSONIDOther := mkAutoLearnExecMockWithAuth("m-json-id-other", qJSON, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"tags":["item-101","item-202"]}`},
		}, 5, t0.Add(-time.Second), "shop", "root")
		mJSONIDTarget := mkAutoLearnExecMockWithAuth("m-json-id-target", qJSON, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"tags":["item-303","item-404"]}`},
		}, 5, t0, "shop", "root")
		mm3ID := makeFilledExactMySQLManager(t, "tc-json-list-id-cross-index", []*models.Mock{mJSONIDOther, mJSONIDTarget}, []*models.Mock{mJSONIDTarget}, winStart, winEnd)
		req3ID, dctx3ID := mkAutoLearnExecLiveWithAuth(5, qJSON, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: `{"tags":["item-202","item-404"]}`},
		}, "shop", "root")
		if _, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req3ID, mm3ID, dctx3ID, detectEng); err != nil || ok {
			t.Fatalf("cross-index ID JSON list element recorded in another mock of same statement must be VETOED (ok=%v err=%v)", ok, err)
		}
	})
}

// TestMySQL_MeasuredJSONMemberPreservesRecordedOrder verifies that ordinary
// in-test strict matching (without --mock-noise-detection) preserves recorded
// order even when a later recording happens to share a measured JSON member
// (such as duration_ms) alongside a long text column and a timestamp.
func TestMySQL_MeasuredJSONMemberPreservesRecordedOrder(t *testing.T) {
	recBase := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	winStart := recBase.Add(-time.Second)
	winEnd := recBase.Add(time.Minute)
	const ua = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	const recTS = "2026-12-20 10:00:00"
	const liveTS = "2026-12-26 14:45:00"

	for _, count := range []int{2, 3} {
		t.Run(fmt.Sprintf("prepared_%d_recordings", count), func(t *testing.T) {
			const q = "INSERT INTO api_logs (user_agent, meta, created_at) VALUES (?, ?, ?)"
			durations := []int{12, 1, 1}
			mocks := make([]*models.Mock, 0, count)
			for i := 0; i < count; i++ {
				meta := fmt.Sprintf(`{"request_id":"11111111-1111-4111-8111-00000000000%d","duration_ms":%d}`, i+1, durations[i])
				mocks = append(mocks, mkAutoLearnExecMockWithAuth(
					fmt.Sprintf("api-log-prep-%d", i+1),
					q,
					[]mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: ua},
						{Type: uint16(mysql.FieldTypeString), Value: meta},
						{Type: uint16(mysql.FieldTypeString), Value: recTS},
					},
					uint64(101+i),
					recBase.Add(time.Duration(i)*time.Second),
					"shop", "root",
				))
			}
			mm := makeFilledExactMySQLManager(t, fmt.Sprintf("tc-api-log-prep-%d", count), mocks, mocks, winStart, winEnd)
			for i := 0; i < count; i++ {
				liveMeta := fmt.Sprintf(`{"request_id":"99999999-9999-4999-8999-00000000000%d","duration_ms":1}`, i+1)
				req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: ua},
					{Type: uint16(mysql.FieldTypeString), Value: liveMeta},
					{Type: uint16(mysql.FieldTypeString), Value: liveTS},
				}, "shop", "root")
				resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), req, mm, dctx)
				if err != nil || !ok {
					t.Fatalf("prepared call %d/%d: want match, got ok=%v err=%v miss=%s", i+1, count, ok, err, miss)
				}
				if got, want := okRowsOf(resp), uint64(101+i); got != want {
					t.Fatalf("prepared call %d/%d: got id=%d, want %d (recorded order must beat measured duration_ms)", i+1, count, got, want)
				}
			}
		})

		t.Run(fmt.Sprintf("text_%d_recordings", count), func(t *testing.T) {
			durations := []int{12, 1, 1}
			mocks := make([]*models.Mock, 0, count)
			for i := 0; i < count; i++ {
				meta := fmt.Sprintf(`{"request_id":"11111111-1111-4111-8111-00000000000%d","duration_ms":%d}`, i+1, durations[i])
				q := fmt.Sprintf("INSERT INTO api_logs (user_agent, meta, created_at) VALUES ('%s', '%s', '%s')", ua, meta, recTS)
				mocks = append(mocks, mkAutoLearnQueryMock(
					fmt.Sprintf("api-log-text-%d", i+1),
					q,
					uint64(101+i),
					recBase.Add(time.Duration(i)*time.Second),
				))
			}
			mm := makeFilledExactMySQLManager(t, fmt.Sprintf("tc-api-log-text-%d", count), mocks, mocks, winStart, winEnd)
			for i := 0; i < count; i++ {
				liveMeta := fmt.Sprintf(`{"request_id":"99999999-9999-4999-8999-00000000000%d","duration_ms":1}`, i+1)
				q := fmt.Sprintf("INSERT INTO api_logs (user_agent, meta, created_at) VALUES ('%s', '%s', '%s')", ua, liveMeta, liveTS)
				req, dctx := mkAutoLearnQueryLive(q)
				resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), req, mm, dctx)
				if err != nil || !ok {
					t.Fatalf("text call %d/%d: want match, got ok=%v err=%v miss=%s", i+1, count, ok, err, miss)
				}
				if got, want := okRowsOf(resp), uint64(101+i); got != want {
					t.Fatalf("text call %d/%d: got id=%d, want %d (recorded order must beat measured duration_ms)", i+1, count, got, want)
				}
			}
		})
	}

	// Run A: fresh UUID + measured log text (2, 6, and 40 recordings, prepared and text).
	for _, count := range []int{2, 6, 40} {
		t.Run(fmt.Sprintf("runA_import_log_prepared_%d", count), func(t *testing.T) {
			const q = "INSERT INTO import_log (run_id, message) VALUES (?, ?)"
			mocks := make([]*models.Mock, 0, count)
			for i := 0; i < count; i++ {
				rowsWritten := 3 + 2*i
				if i == 1 {
					rowsWritten = 5
				}
				mocks = append(mocks, mkAutoLearnExecMockWithAuth(
					fmt.Sprintf("imp-prep-%d-%d", count, i+1),
					q,
					[]mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("11111111-1111-4111-8111-%012d", i+1)},
						{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("Import finished, %d rows written to the archive", rowsWritten)},
					},
					uint64(101+i),
					recBase.Add(time.Duration(i)*time.Second),
					"shop", "root",
				))
			}
			mm := makeFilledExactMySQLManager(t, fmt.Sprintf("tc-imp-prep-%d", count), mocks, mocks, winStart, winEnd)
			for i := 0; i < count; i++ {
				rowsWritten := 3 + 2*i
				if i == 1 {
					rowsWritten = 5
				}
				req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("99999999-9999-4999-8999-%012d", i+1)},
					{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("Import finished, %d rows written to the archive", rowsWritten)},
				}, "shop", "root")
				resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), req, mm, dctx)
				if err != nil || !ok {
					t.Fatalf("runA prepared %d call %d: want match, got ok=%v err=%v miss=%s", count, i+1, ok, err, miss)
				}
				if got, want := okRowsOf(resp), uint64(101+i); got != want {
					t.Fatalf("runA prepared %d call %d: got id=%d, want %d (recorded order)", count, i+1, got, want)
				}
			}
		})

		t.Run(fmt.Sprintf("runA_import_log_text_%d", count), func(t *testing.T) {
			mocks := make([]*models.Mock, 0, count)
			for i := 0; i < count; i++ {
				rowsWritten := 3 + 2*i
				q := fmt.Sprintf("INSERT INTO import_log (run_id, message) VALUES ('11111111-1111-4111-8111-%012d', 'Import finished, %d rows written to the archive')", i+1, rowsWritten)
				mocks = append(mocks, mkAutoLearnQueryMock(
					fmt.Sprintf("imp-text-%d-%d", count, i+1),
					q,
					uint64(101+i),
					recBase.Add(time.Duration(i)*time.Second),
				))
			}
			mm := makeFilledExactMySQLManager(t, fmt.Sprintf("tc-imp-text-%d", count), mocks, mocks, winStart, winEnd)
			for i := 0; i < count; i++ {
				rowsWritten := 3 + 2*i
				q := fmt.Sprintf("INSERT INTO import_log (run_id, message) VALUES ('99999999-9999-4999-8999-%012d', 'Import finished, %d rows written to the archive')", i+1, rowsWritten)
				req, dctx := mkAutoLearnQueryLive(q)
				resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), req, mm, dctx)
				if err != nil || !ok {
					t.Fatalf("runA text %d call %d: want match, got ok=%v err=%v miss=%s", count, i+1, ok, err, miss)
				}
				if got, want := okRowsOf(resp), uint64(101+i); got != want {
					t.Fatalf("runA text %d call %d: got id=%d, want %d (recorded order)", count, i+1, got, want)
				}
			}
		})
	}

	// Run B: message + created_at (5 recordings, prepared and text).
	t.Run("runB_job_log_message_created_at_5_prepared", func(t *testing.T) {
		const q = "INSERT INTO job_log (message, created_at) VALUES (?, ?)"
		const count = 5
		mocks := make([]*models.Mock, 0, count)
		for i := 0; i < count; i++ {
			mocks = append(mocks, mkAutoLearnExecMockWithAuth(
				fmt.Sprintf("job-prep-%d", i+1),
				q,
				[]mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("Job finished, %d rows archived cleanly", 3+2*i)},
					{Type: uint16(mysql.FieldTypeString), Value: recTS},
				},
				uint64(201+i),
				recBase.Add(time.Duration(i)*time.Second),
				"shop", "root",
			))
		}
		mm := makeFilledExactMySQLManager(t, "tc-job-prep-5", mocks, mocks, winStart, winEnd)
		for i := 0; i < count; i++ {
			req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("Job finished, %d rows archived cleanly", 3+2*i)},
				{Type: uint16(mysql.FieldTypeString), Value: liveTS},
			}, "shop", "root")
			resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), req, mm, dctx)
			if err != nil || !ok {
				t.Fatalf("runB prepared call %d: want match, got ok=%v err=%v miss=%s", i+1, ok, err, miss)
			}
			if got, want := okRowsOf(resp), uint64(201+i); got != want {
				t.Fatalf("runB prepared call %d: got id=%d, want %d (recorded order)", i+1, got, want)
			}
		}
	})

	t.Run("runB_job_log_message_created_at_5_text", func(t *testing.T) {
		const count = 5
		mocks := make([]*models.Mock, 0, count)
		for i := 0; i < count; i++ {
			q := fmt.Sprintf("INSERT INTO job_log (message, created_at) VALUES ('Job finished, %d rows archived cleanly', '%s')", 3+2*i, recTS)
			mocks = append(mocks, mkAutoLearnQueryMock(
				fmt.Sprintf("job-text-%d", i+1),
				q,
				uint64(201+i),
				recBase.Add(time.Duration(i)*time.Second),
			))
		}
		mm := makeFilledExactMySQLManager(t, "tc-job-text-5", mocks, mocks, winStart, winEnd)
		for i := 0; i < count; i++ {
			q := fmt.Sprintf("INSERT INTO job_log (message, created_at) VALUES ('Job finished, %d rows archived cleanly', '%s')", 3+2*i, liveTS)
			req, dctx := mkAutoLearnQueryLive(q)
			resp, ok, miss, err := replayer.MatchForTest(context.Background(), zap.NewNop(), req, mm, dctx)
			if err != nil || !ok {
				t.Fatalf("runB text call %d: want match, got ok=%v err=%v miss=%s", i+1, ok, err, miss)
			}
			if got, want := okRowsOf(resp), uint64(201+i); got != want {
				t.Fatalf("runB text call %d: got id=%d, want %d (recorded order)", i+1, got, want)
			}
		}
	})

	// Runs A & B on marked recordings (afteropt default replay: computeOverlap=true,
	// measured leaves still excluded so recorded order is preserved).
	t.Run("runA_and_runB_marked_afteropt_preserves_recorded_order", func(t *testing.T) {
		defaultEng := replayer.NoiseEngineForTest(false, false)
		const qA = "INSERT INTO import_log (run_id, message) VALUES (?, ?)"
		mA1 := mkAutoLearnExecMockWithAuth("imp-marked-1", qA, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "11111111-1111-4111-8111-000000000001"},
			{Type: uint16(mysql.FieldTypeString), Value: "Import finished, 3 rows written to the archive"},
		}, 301, recBase, "shop", "root")
		mA1.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}, "body.parameters.1.value": {}}
		mA2 := mkAutoLearnExecMockWithAuth("imp-marked-2", qA, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "11111111-1111-4111-8111-000000000002"},
			{Type: uint16(mysql.FieldTypeString), Value: "Import finished, 5 rows written to the archive"},
		}, 302, recBase.Add(time.Second), "shop", "root")
		mA2.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}, "body.parameters.1.value": {}}
		mmA := makeFilledExactMySQLManager(t, "tc-imp-marked", []*models.Mock{mA1, mA2}, []*models.Mock{mA1, mA2}, winStart, winEnd)

		reqA, dctxA := mkAutoLearnExecLiveWithAuth(1, qA, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "99999999-9999-4999-8999-000000000001"},
			{Type: uint16(mysql.FieldTypeString), Value: "Import finished, 5 rows written to the archive"},
		}, "shop", "root")
		respA, okA, missA, errA := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), reqA, mmA, dctxA, defaultEng)
		if errA != nil || !okA || okRowsOf(respA) != 301 {
			t.Fatalf("runA marked afteropt: want id=301, got id=%d ok=%v err=%v miss=%s", okRowsOf(respA), okA, errA, missA)
		}

		// Run B text-literal marked.
		mB1 := mkAutoLearnQueryMock("job-marked-1", fmt.Sprintf("INSERT INTO job_log (message, created_at) VALUES ('Job finished, 3 rows archived cleanly', '%s')", recTS), 401, recBase)
		mB1.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}, "body.query.literals.1": {}}
		mB2 := mkAutoLearnQueryMock("job-marked-2", fmt.Sprintf("INSERT INTO job_log (message, created_at) VALUES ('Job finished, 5 rows archived cleanly', '%s')", recTS), 402, recBase.Add(time.Second))
		mB2.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}, "body.query.literals.1": {}}
		mmB := makeFilledExactMySQLManager(t, "tc-job-marked", []*models.Mock{mB1, mB2}, []*models.Mock{mB1, mB2}, winStart, winEnd)

		reqB, dctxB := mkAutoLearnQueryLive(fmt.Sprintf("INSERT INTO job_log (message, created_at) VALUES ('Job finished, 5 rows archived cleanly', '%s')", liveTS))
		respB, okB, missB, errB := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), reqB, mmB, dctxB, defaultEng)
		if errB != nil || !okB || okRowsOf(respB) != 401 {
			t.Fatalf("runB marked afteropt text: want id=401, got id=%d ok=%v err=%v miss=%s", okRowsOf(respB), okB, errB, missB)
		}
	})

	// Run C: JSON latencyMs across plain replay, learning mode (--mock-noise-detection),
	// and marked afteropt replay (prepared and text).
	for _, mode := range []struct {
		name   string
		detect bool
		marked bool
	}{
		{name: "plain_unmarked", detect: false, marked: false},
		{name: "learning_detect", detect: true, marked: false},
		{name: "marked_afteropt", detect: false, marked: true},
	} {
		t.Run("runC_latencyMs_prepared_"+mode.name, func(t *testing.T) {
			eng := replayer.NoiseEngineForTest(mode.detect, false)
			const q = "INSERT INTO api_logs (user_agent, meta, created_at) VALUES (?, ?, ?)"
			m1 := mkAutoLearnExecMockWithAuth("lat-prep-1", q, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: ua},
				{Type: uint16(mysql.FieldTypeString), Value: `{"request_id":"11111111-1111-4111-8111-000000000001","latencyMs":12}`},
				{Type: uint16(mysql.FieldTypeString), Value: recTS},
			}, 501, recBase, "shop", "root")
			m2 := mkAutoLearnExecMockWithAuth("lat-prep-2", q, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: ua},
				{Type: uint16(mysql.FieldTypeString), Value: `{"request_id":"11111111-1111-4111-8111-000000000002","latencyMs":1}`},
				{Type: uint16(mysql.FieldTypeString), Value: recTS},
			}, 502, recBase.Add(time.Second), "shop", "root")
			if mode.marked {
				m1.Spec.ReqBodyNoise = map[string][]string{"body.parameters.1.value": {}, "body.parameters.2.value": {}}
				m2.Spec.ReqBodyNoise = map[string][]string{"body.parameters.1.value": {}, "body.parameters.2.value": {}}
			}
			mm := makeFilledExactMySQLManager(t, "tc-lat-prep-"+mode.name, []*models.Mock{m1, m2}, []*models.Mock{m1, m2}, winStart, winEnd)
			req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: ua},
				{Type: uint16(mysql.FieldTypeString), Value: `{"request_id":"99999999-9999-4999-8999-000000000001","latencyMs":1}`},
				{Type: uint16(mysql.FieldTypeString), Value: liveTS},
			}, "shop", "root")
			resp, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, eng)
			if err != nil || !ok || okRowsOf(resp) != 501 {
				t.Fatalf("runC prepared %s: want id=501, got id=%d ok=%v err=%v miss=%s", mode.name, okRowsOf(resp), ok, err, miss)
			}
		})

		t.Run("runC_latencyMs_text_"+mode.name, func(t *testing.T) {
			eng := replayer.NoiseEngineForTest(mode.detect, false)
			m1 := mkAutoLearnQueryMock("lat-text-1", fmt.Sprintf("INSERT INTO api_logs (user_agent, meta, created_at) VALUES ('%s', '{\"request_id\":\"11111111-1111-4111-8111-000000000001\",\"latencyMs\":12}', '%s')", ua, recTS), 601, recBase)
			m2 := mkAutoLearnQueryMock("lat-text-2", fmt.Sprintf("INSERT INTO api_logs (user_agent, meta, created_at) VALUES ('%s', '{\"request_id\":\"11111111-1111-4111-8111-000000000002\",\"latencyMs\":1}', '%s')", ua, recTS), 602, recBase.Add(time.Second))
			if mode.marked {
				m1.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.1": {}, "body.query.literals.2": {}}
				m2.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.1": {}, "body.query.literals.2": {}}
			}
			mm := makeFilledExactMySQLManager(t, "tc-lat-text-"+mode.name, []*models.Mock{m1, m2}, []*models.Mock{m1, m2}, winStart, winEnd)
			req, dctx := mkAutoLearnQueryLive(fmt.Sprintf("INSERT INTO api_logs (user_agent, meta, created_at) VALUES ('%s', '{\"request_id\":\"99999999-9999-4999-8999-000000000001\",\"latencyMs\":1}', '%s')", ua, liveTS))
			resp, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, eng)
			if err != nil || !ok || okRowsOf(resp) != 601 {
				t.Fatalf("runC text %s: want id=601, got id=%d ok=%v err=%v miss=%s", mode.name, okRowsOf(resp), ok, err, miss)
			}
		})
	}
}

func TestMySQLAutoLearn_MarkedOverlapNoEarlyReturnOnWarmIndexOrFiveCands(t *testing.T) {
	t0 := time.Date(2026, 4, 20, 12, 0, 0, 0, time.UTC)
	winStart := t0.Add(-time.Second)
	winEnd := t0.Add(time.Minute)
	defaultEng := replayer.NoiseEngineForTest(false, false)

	t.Run("five_marked_customers_bob_first_inline", func(t *testing.T) {
		names := []string{"alice", "bob", "carol", "david", "frank"}
		mocks := make([]*models.Mock, 0, len(names))
		for i, name := range names {
			q := fmt.Sprintf("INSERT INTO notes(msg) VALUES ('Report for %s, run %d')", name, 4711+i)
			m := mkAutoLearnQueryMock(fmt.Sprintf("m-5cust-%s", name), q, uint64(101+i), t0.Add(time.Duration(i)*time.Second))
			m.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}}
			mocks = append(mocks, m)
		}
		mm := makeFilledExactMySQLManager(t, "tc-5cust-marked", mocks, mocks, winStart, winEnd)

		// Bob asks first with a new run number: must get bob (102), never alice (101).
		reqBob, dctxBob := mkAutoLearnQueryLive("INSERT INTO notes(msg) VALUES ('Report for bob, run 9999')")
		respBob, okBob, missBob, errBob := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), reqBob, mm, dctxBob, defaultEng)
		if errBob != nil || !okBob {
			t.Fatalf("5-customer bob call must be served (ok=%v err=%v miss=%s)", okBob, errBob, missBob)
		}
		if got := okRowsOf(respBob); got != 102 {
			t.Fatalf("5-customer marked bob-first got id=%d, want 102 (bob, not alice 101)", got)
		}
	})

	t.Run("two_marked_customers_warm_index_32_other_calls_bob_first_inline", func(t *testing.T) {
		mocks := make([]*models.Mock, 0, 35)
		// Seed 32 other recordings in the same test so the own-test index threshold (>=32) is met.
		for i := 0; i < 32; i++ {
			q := fmt.Sprintf("INSERT INTO audit_pad(req_id) VALUES ('11111111-1111-4111-8111-%012d')", i+1)
			mocks = append(mocks, mkAutoLearnQueryMock(fmt.Sprintf("m-pad-%d", i+1), q, uint64(1000+i), t0.Add(time.Duration(i)*time.Millisecond)))
		}
		mAlice := mkAutoLearnQueryMock("m-warm-alice", "INSERT INTO notes(msg) VALUES ('Report for alice, run 4711')", 11, t0.Add(time.Second))
		mAlice.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}}
		mBob := mkAutoLearnQueryMock("m-warm-bob", "INSERT INTO notes(msg) VALUES ('Report for bob, run 4712')", 22, t0.Add(2*time.Second))
		mBob.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}}
		mocks = append(mocks, mAlice, mBob)

		mm := makeFilledExactMySQLManager(t, "tc-warm-idx-marked", mocks, mocks, winStart, winEnd)

		// Trigger index build via a drifted UUID call first.
		warmReq, warmDctx := mkAutoLearnQueryLive("INSERT INTO audit_pad(req_id) VALUES ('99999999-9999-4999-8999-000000000001')")
		if _, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), warmReq, mm, warmDctx, defaultEng); err != nil || !ok {
			t.Fatalf("warm-up drifted call must be served (ok=%v err=%v miss=%s)", ok, err, miss)
		}

		// Now bob asks first on the warm index: must get bob (22), never alice (11).
		reqBob, dctxBob := mkAutoLearnQueryLive("INSERT INTO notes(msg) VALUES ('Report for bob, run 9999')")
		respBob, okBob, missBob, errBob := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), reqBob, mm, dctxBob, defaultEng)
		if errBob != nil || !okBob {
			t.Fatalf("warm-index bob call must be served (ok=%v err=%v miss=%s)", okBob, errBob, missBob)
		}
		if got := okRowsOf(respBob); got != 22 {
			t.Fatalf("warm-index marked bob-first got id=%d, want 22 (bob, not alice 11)", got)
		}
	})

	t.Run("asymmetric_unmarked_earlier_vs_marked_later_symmetric_overlap", func(t *testing.T) {
		mEarlier := mkAutoLearnQueryMock("m-asym-unmarked", "INSERT INTO audit_text(msg) VALUES ('Daily report for Saturday')", 31, t0)
		mLater := mkAutoLearnQueryMock("m-asym-marked", "INSERT INTO audit_text(msg) VALUES ('Export 8f3a91c2 for Acme ready')", 42, t0.Add(time.Second))
		mLater.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}}
		mm := makeFilledExactMySQLManager(t, "tc-asym-overlap", []*models.Mock{mEarlier, mLater}, []*models.Mock{mEarlier, mLater}, winStart, winEnd)

		req, dctx := mkAutoLearnQueryLive("INSERT INTO audit_text(msg) VALUES ('Daily report for Monday')")
		resp, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, defaultEng)
		if err != nil || !ok {
			t.Fatalf("asymmetric overlap call must be served (ok=%v err=%v miss=%s)", ok, err, miss)
		}
		if got := okRowsOf(resp); got != 31 {
			t.Fatalf("asymmetric unmarked vs marked got id=%d, want 31 (Daily report for Saturday, not marked Export 42)", got)
		}
	})
}

func TestMySQLAutoLearn_LongMarkedPayloadClockShiftNoSwap(t *testing.T) {
	now := time.Now().UTC().Truncate(24 * time.Hour).Add(12 * time.Hour)
	recAt := now.Add(-24 * time.Hour)
	winStart := recAt.Add(-time.Second)
	winEnd := recAt.Add(time.Minute)
	defaultEng := replayer.NoiseEngineForTest(false, false)

	mkJobJSON := func(uuidSuffix int, day string) string {
		return fmt.Sprintf(
			`{"jobId":"11111111-1111-4111-8111-%012d","day":"%s","kind":"daily","region":"us-east-1","source":"scheduler","pipeline":"nightly-summary-report","format":"parquet"}`,
			uuidSuffix, day,
		)
	}
	mkLiveJobJSON := func(uuidSuffix int, day string) string {
		return fmt.Sprintf(
			`{"jobId":"99999999-9999-4999-8999-%012d","day":"%s","kind":"daily","region":"us-east-1","source":"scheduler","pipeline":"nightly-summary-report","format":"parquet"}`,
			uuidSuffix, day,
		)
	}

	t.Run("prepared_2day_long_json_payload_clock_plus1", func(t *testing.T) {
		sqlText := "INSERT INTO report_jobs (payload) VALUES (?)"
		day0 := recAt.Add(-24 * time.Hour).Format("2006-01-02")
		day1 := recAt.Format("2006-01-02")
		day2 := now.Format("2006-01-02")

		m1 := mkAutoLearnExecMockWithAuth("m-job-1", sqlText, []mysql.Parameter{{Type: uint16(mysql.FieldTypeVarString), Value: mkJobJSON(1, day0)}}, 101, recAt, "shop", "root")
		m1.Spec.ReqBodyNoise = map[string][]string{"body.stmt.params.0": {}}
		m2 := mkAutoLearnExecMockWithAuth("m-job-2", sqlText, []mysql.Parameter{{Type: uint16(mysql.FieldTypeVarString), Value: mkJobJSON(2, day1)}}, 102, recAt.Add(time.Second), "shop", "root")
		m2.Spec.ReqBodyNoise = map[string][]string{"body.stmt.params.0": {}}
		mm := makeFilledExactMySQLManager(t, "tc-job-prep-2d", []*models.Mock{m1, m2}, []*models.Mock{m1, m2}, winStart, winEnd)

		for i, want := range []struct {
			day string
			id  uint64
		}{{day1, 101}, {day2, 102}} {
			req, dctx := mkAutoLearnExecLiveWithAuth(1, sqlText, []mysql.Parameter{{Type: uint16(mysql.FieldTypeVarString), Value: mkLiveJobJSON(i+1, want.day)}}, "shop", "root")
			resp, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, defaultEng)
			if err != nil || !ok {
				t.Fatalf("call %d (%s): must be served (ok=%v err=%v miss=%s)", i+1, want.day, ok, err, miss)
			}
			if got := okRowsOf(resp); got != want.id {
				t.Fatalf("call %d (%s): got id=%d, want %d (recorded order)", i+1, want.day, got, want.id)
			}
		}
	})

	t.Run("prepared_7day_long_json_payload_clock_plus1", func(t *testing.T) {
		sqlText := "INSERT INTO report_jobs (payload) VALUES (?)"
		mocks := make([]*models.Mock, 0, 7)
		for i := 0; i < 7; i++ {
			day := recAt.AddDate(0, 0, i-6).Format("2006-01-02")
			m := mkAutoLearnExecMockWithAuth(fmt.Sprintf("m-job7-%d", i+1), sqlText, []mysql.Parameter{{Type: uint16(mysql.FieldTypeVarString), Value: mkJobJSON(i+1, day)}}, uint64(101+i), recAt.Add(time.Duration(i)*time.Second), "shop", "root")
			m.Spec.ReqBodyNoise = map[string][]string{"body.stmt.params.0": {}}
			mocks = append(mocks, m)
		}
		mm := makeFilledExactMySQLManager(t, "tc-job-prep-7d", mocks, mocks, winStart, winEnd)

		for i := 0; i < 7; i++ {
			liveDay := recAt.AddDate(0, 0, i-5).Format("2006-01-02")
			req, dctx := mkAutoLearnExecLiveWithAuth(1, sqlText, []mysql.Parameter{{Type: uint16(mysql.FieldTypeVarString), Value: mkLiveJobJSON(i+1, liveDay)}}, "shop", "root")
			resp, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, defaultEng)
			if err != nil || !ok {
				t.Fatalf("7day call %d (%s): must be served (ok=%v err=%v miss=%s)", i+1, liveDay, ok, err, miss)
			}
			if got := okRowsOf(resp); got != uint64(101+i) {
				t.Fatalf("7day call %d (%s): got id=%d, want %d (recorded order)", i+1, liveDay, got, 101+i)
			}
		}
	})

	t.Run("inline_2day_long_json_payload_clock_plus1", func(t *testing.T) {
		day0 := recAt.Add(-24 * time.Hour).Format("2006-01-02")
		day1 := recAt.Format("2006-01-02")
		day2 := now.Format("2006-01-02")

		m1 := mkAutoLearnQueryMock("m-ijob-1", fmt.Sprintf("INSERT INTO report_jobs (payload) VALUES ('%s')", mkJobJSON(1, day0)), 101, recAt)
		m1.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}}
		m2 := mkAutoLearnQueryMock("m-ijob-2", fmt.Sprintf("INSERT INTO report_jobs (payload) VALUES ('%s')", mkJobJSON(2, day1)), 102, recAt.Add(time.Second))
		m2.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}}
		mm := makeFilledExactMySQLManager(t, "tc-job-inline-2d", []*models.Mock{m1, m2}, []*models.Mock{m1, m2}, winStart, winEnd)

		for i, want := range []struct {
			day string
			id  uint64
		}{{day1, 101}, {day2, 102}} {
			req, dctx := mkAutoLearnQueryLive(fmt.Sprintf("INSERT INTO report_jobs (payload) VALUES ('%s')", mkLiveJobJSON(i+1, want.day)))
			resp, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, defaultEng)
			if err != nil || !ok {
				t.Fatalf("inline call %d (%s): must be served (ok=%v err=%v miss=%s)", i+1, want.day, ok, err, miss)
			}
			if got := okRowsOf(resp); got != want.id {
				t.Fatalf("inline call %d (%s): got id=%d, want %d (recorded order)", i+1, want.day, got, want.id)
			}
		}
	})

	t.Run("inline_warm_index_32_long_json_payload_clock_plus1", func(t *testing.T) {
		day0 := recAt.Add(-24 * time.Hour).Format("2006-01-02")
		day1 := recAt.Format("2006-01-02")
		day2 := now.Format("2006-01-02")

		mocks := make([]*models.Mock, 0, 35)
		for i := 0; i < 32; i++ {
			q := fmt.Sprintf("INSERT INTO audit_pad(req_id) VALUES ('11111111-1111-4111-8111-%012d')", i+1)
			mocks = append(mocks, mkAutoLearnQueryMock(fmt.Sprintf("m-wpad-%d", i+1), q, uint64(1000+i), recAt.Add(time.Duration(i)*time.Millisecond)))
		}
		m1 := mkAutoLearnQueryMock("m-wjob-1", fmt.Sprintf("INSERT INTO report_jobs (payload) VALUES ('%s')", mkJobJSON(1, day0)), 101, recAt.Add(time.Second))
		m1.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}}
		m2 := mkAutoLearnQueryMock("m-wjob-2", fmt.Sprintf("INSERT INTO report_jobs (payload) VALUES ('%s')", mkJobJSON(2, day1)), 102, recAt.Add(2*time.Second))
		m2.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}}
		mocks = append(mocks, m1, m2)
		mm := makeFilledExactMySQLManager(t, "tc-job-warm-2d", mocks, mocks, winStart, winEnd)

		warmReq, warmDctx := mkAutoLearnQueryLive("INSERT INTO audit_pad(req_id) VALUES ('99999999-9999-4999-8999-000000000001')")
		if _, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), warmReq, mm, warmDctx, defaultEng); err != nil || !ok {
			t.Fatalf("warm-up call must be served (ok=%v err=%v miss=%s)", ok, err, miss)
		}

		for i, want := range []struct {
			day string
			id  uint64
		}{{day1, 101}, {day2, 102}} {
			req, dctx := mkAutoLearnQueryLive(fmt.Sprintf("INSERT INTO report_jobs (payload) VALUES ('%s')", mkLiveJobJSON(i+1, want.day)))
			resp, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, defaultEng)
			if err != nil || !ok {
				t.Fatalf("warm inline call %d (%s): must be served (ok=%v err=%v miss=%s)", i+1, want.day, ok, err, miss)
			}
			if got := okRowsOf(resp); got != want.id {
				t.Fatalf("warm inline call %d (%s): got id=%d, want %d (recorded order)", i+1, want.day, got, want.id)
			}
		}
	})

	t.Run("inline_long_prose_with_date_and_time_clock_plus1", func(t *testing.T) {
		day0 := recAt.Add(-24 * time.Hour).Format("2006-01-02")
		day1 := recAt.Format("2006-01-02")
		day2 := now.Format("2006-01-02")

		mkProse := func(prefix string, idx int, day, hhmmss string) string {
			return fmt.Sprintf(
				"Daily summary report for %s at %s region=us-east-1 source=scheduler pipeline=nightly-summary-report format=parquet trace=%s-%012d",
				day, hhmmss, prefix, idx,
			)
		}
		m1 := mkAutoLearnQueryMock("m-prose-1", fmt.Sprintf("INSERT INTO report_notes (msg) VALUES ('%s')", mkProse("11111111-1111-4111-8111", 1, day0, "10:31:05")), 201, recAt)
		m1.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}}
		m2 := mkAutoLearnQueryMock("m-prose-2", fmt.Sprintf("INSERT INTO report_notes (msg) VALUES ('%s')", mkProse("11111111-1111-4111-8111", 2, day1, "10:31:06")), 202, recAt.Add(time.Second))
		m2.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}}
		mm := makeFilledExactMySQLManager(t, "tc-prose-clock-2d", []*models.Mock{m1, m2}, []*models.Mock{m1, m2}, winStart, winEnd)

		for i, want := range []struct {
			day    string
			hhmmss string
			id     uint64
		}{{day1, "10:31:06", 201}, {day2, "10:31:07", 202}} {
			req, dctx := mkAutoLearnQueryLive(fmt.Sprintf("INSERT INTO report_notes (msg) VALUES ('%s')", mkProse("99999999-9999-4999-8999", i+1, want.day, want.hhmmss)))
			resp, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, defaultEng)
			if err != nil || !ok {
				t.Fatalf("prose call %d (%s): must be served (ok=%v err=%v miss=%s)", i+1, want.day, ok, err, miss)
			}
			if got := okRowsOf(resp); got != want.id {
				t.Fatalf("prose call %d (%s): got id=%d, want %d (recorded order)", i+1, want.day, got, want.id)
			}
		}
	})

	t.Run("inline_marked_uuid_plus_date_stays_in_order", func(t *testing.T) {
		day0 := recAt.Format("2006-01-02")
		day1 := now.Format("2006-01-02")
		m1 := mkAutoLearnQueryMock("m-iuuid-1", fmt.Sprintf("INSERT INTO orders(req_id, order_date) VALUES ('11111111-1111-4111-8111-000000000001', '%s')", day0), 301, recAt)
		m1.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}, "body.query.literals.1": {}}
		m2 := mkAutoLearnQueryMock("m-iuuid-2", fmt.Sprintf("INSERT INTO orders(req_id, order_date) VALUES ('11111111-1111-4111-8111-000000000002', '%s')", day0), 302, recAt.Add(time.Second))
		m2.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}, "body.query.literals.1": {}}
		mm := makeFilledExactMySQLManager(t, "tc-inline-uuid-date", []*models.Mock{m1, m2}, []*models.Mock{m1, m2}, winStart, winEnd)

		for i, wantID := range []uint64{301, 302} {
			req, dctx := mkAutoLearnQueryLive(fmt.Sprintf("INSERT INTO orders(req_id, order_date) VALUES ('99999999-9999-4999-8999-%012d', '%s')", i+1, day1))
			resp, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, defaultEng)
			if err != nil || !ok || okRowsOf(resp) != wantID {
				t.Fatalf("inline uuid+date call %d: got id=%d ok=%v err=%v miss=%s, want %d", i+1, okRowsOf(resp), ok, err, miss, wantID)
			}
		}
	})
}
