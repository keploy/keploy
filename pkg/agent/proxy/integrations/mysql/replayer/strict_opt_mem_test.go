package replayer

import (
	"fmt"
	"runtime"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

func TestMySQLCommandIsWrite_ReadVsWriteClassification(t *testing.T) {
	qReq := func(sql string) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Type: comQuery},
			Message: &mysql.QueryPacket{Query: sql},
		}}
	}
	execReq := func(stmtID uint32, stored string) mysql.Request {
		r := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Type: comStmtExecute},
			Message: &mysql.StmtExecutePacket{StatementID: stmtID},
		}}
		if stored != "" {
			r.SetStoredQuery(stored)
		}
		return r
	}

	dctx := &wire.DecodeContext{
		StmtIDToQuery: map[uint32]string{
			1: "SELECT value FROM settings WHERE name = ?",
			2: "UPDATE settings SET value = ? WHERE name = ?",
			3: "SELECT value FROM settings WHERE name = ? FOR UPDATE",
		},
	}

	cases := []struct {
		name      string
		req       mysql.Request
		wantWrite bool
	}{
		{"select_query", qReq("SELECT id FROM settings WHERE k = 'tz'"), false},
		{"select_with_comment", qReq("/* traceparent=00-abc */ SELECT id FROM settings"), false},
		{"show_query", qReq("SHOW VARIABLES LIKE 'time_zone'"), false},
		{"union_select", qReq("(SELECT 1) UNION (SELECT 2)"), false},
		{"select_for_update", qReq("SELECT id FROM orders WHERE id = 1 FOR UPDATE"), true},
		{"select_lock_in_share", qReq("SELECT id FROM orders WHERE id = 1 LOCK IN SHARE MODE"), true},
		{"select_into_outfile", qReq("SELECT 1 INTO OUTFILE '/tmp/x'"), true},
		{"insert_query", qReq("INSERT INTO orders (id) VALUES (1)"), true},
		{"update_query", qReq("UPDATE orders SET s = 'ok' WHERE id = 1"), true},
		{"delete_query", qReq("DELETE FROM orders WHERE id = 1"), true},
		{"set_query", qReq("SET SESSION autocommit = 0"), true},
		{"multi_stmt_rejected", qReq("SELECT 1; DELETE FROM orders"), true},
		{"empty_query", qReq(""), true},
		{"exec_select", execReq(1, ""), false},
		{"exec_update", execReq(2, ""), true},
		{"exec_select_for_update", execReq(3, ""), true},
		{"exec_unknown_stmt_fail_closed", execReq(99, ""), true},
		{"exec_stored_select_fallback", execReq(99, "SELECT id FROM t WHERE id = ?"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := mysqlCommandIsWrite(tc.req, dctx); got != tc.wantWrite {
				t.Fatalf("mysqlCommandIsWrite(%s) = %v, want %v", tc.name, got, tc.wantWrite)
			}
		})
	}
}

// TestStrictOpt_ExecuteParamIndex_50k3KBStatementHeapBound verifies that
// executeParamIndex hashes the folded SQL statement to a 128-bit digest so
// 50,000 recorded EXECUTEs of a 3 KB ORM statement keep index key memory small
// (a few MiB instead of ~150 MiB of repeated 3 KB statement text).
func TestStrictOpt_ExecuteParamIndex_50k3KBStatementHeapBound(t *testing.T) {
	cols := make([]string, 0, 140)
	for i := 0; i < 140; i++ {
		cols = append(cols, fmt.Sprintf("order_item_column_%03d", i))
	}
	stmt3KB := "SELECT " + strings.Join(cols, ", ") + " FROM customer_order_line_items WHERE tenant_id = ? AND order_id = ?"
	if len(stmt3KB) < 3000 {
		t.Fatalf("precondition: statement len=%d, want >= 3000", len(stmt3KB))
	}

	const n = 50000
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	keys := make([]string, 0, n)
	totalKeyBytes := 0
	for i := 0; i < n; i++ {
		req := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Type: comStmtExecute},
			Message: &mysql.StmtExecutePacket{
				StatementID:       1,
				NewParamsBindFlag: 1,
				ParameterCount:    2,
				Parameters: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "acme"},
					{Type: uint16(mysql.FieldTypeLongLong), Value: int64(i)},
				},
			},
		}}
		req.SetStoredQuery(stmt3KB)
		m := &models.Mock{
			Kind: models.MySQL,
			Spec: models.MockSpec{MySQLRequests: []mysql.Request{req}},
		}
		ks := executeParamKeys(m)
		if len(ks) != 1 {
			t.Fatalf("i=%d: got %d keys, want 1", i, len(ks))
		}
		if len(ks[0]) > 80 {
			t.Fatalf("i=%d: executeParamKey len=%d exceeds hashed bound (80 B)", i, len(ks[0]))
		}
		keys = append(keys, ks[0])
		totalKeyBytes += len(ks[0])
	}

	runtime.GC()
	runtime.ReadMemStats(&after)
	var keptMB float64
	if after.HeapAlloc > before.HeapAlloc {
		keptMB = float64(after.HeapAlloc-before.HeapAlloc) / (1024 * 1024)
	}
	t.Logf("EXECUTE_PARAM_INDEX_50K_3KB stmt_bytes=%d n=%d key_bytes_each=%d total_key_mb=%.2f kept_heap_mb=%.2f",
		len(stmt3KB), n, len(keys[0]), float64(totalKeyBytes)/(1024*1024), keptMB)

	// Without 128-bit hashing, 50k * 3 KB = ~150 MiB of key bytes alone.
	// With hashing, total key bytes are ~2.4 MiB.
	if totalKeyBytes > 5<<20 {
		t.Fatalf("totalKeyBytes=%d exceeds 5 MiB bound", totalKeyBytes)
	}
	runtime.KeepAlive(keys)
}
