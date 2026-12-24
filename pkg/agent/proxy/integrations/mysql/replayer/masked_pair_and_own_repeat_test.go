package replayer_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestMySQLOwnRepeat_MultiKeyQueryAndExecute(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

	mkQueryMock := func(name, sqlText, payload string, at time.Time, life models.Lifetime) *models.Mock {
		m := diffMock(name, "c1", []mysql.Request{queryReq(sqlText)}, at, life, "mocks")
		m.Spec.MySQLResponses[0].Payload = payload
		return m
	}

	t.Run("com_query_multi_key_repeat_before_boot_and_unrecorded_miss", func(t *testing.T) {
		const (
			sqlA = "SELECT v FROM kv WHERE k = 'a'"
			sqlB = "SELECT v FROM kv WHERE k = 'b'"
			sqlC = "SELECT v FROM kv WHERE k = 'c'"
		)
		boot := mkQueryMock("boot-a", sqlA, "boot-a", t0.Add(-time.Second), models.LifetimeSession)
		m1 := mkQueryMock("t1-a", sqlA, "own-a", t0.Add(time.Millisecond), models.LifetimePerTest)
		m2 := mkQueryMock("t1-b", sqlB, "own-b", t0.Add(2*time.Millisecond), models.LifetimePerTest)

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow(nil, []*models.Mock{boot, m1, m2}, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactBackground(models.RecordedWithS12Routing, []string{boot.Name}, nil)
		mm.ServeExactTest("T1", []*models.Mock{m1, m2})

		ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
		dctx := &wire.DecodeContext{}

		// 1. First k='a' consumes m1.
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq(sqlA), mm, dctx)
		if err != nil || !ok || resp == nil || resp.Payload != "own-a" {
			t.Fatalf("first k='a': got ok=%v resp=%v miss=%s err=%v, want own-a", ok, resp, miss, err)
		}
		// 2. Repeat k='a' while m2 (k='b') is STILL unused -> answers m1 (NOT miss, NOT boot).
		resp, ok, miss, err = replayer.MatchForTest(ctx, zap.NewNop(), queryReq(sqlA), mm, dctx)
		if err != nil || !ok || resp == nil || resp.Payload != "own-a" {
			t.Fatalf("repeat k='a' with unused m2: got ok=%v resp=%v miss=%s err=%v, want own-a", ok, resp, miss, err)
		}
		// 3. Call k='b' -> answers m2.
		resp, ok, miss, err = replayer.MatchForTest(ctx, zap.NewNop(), queryReq(sqlB), mm, dctx)
		if err != nil || !ok || resp == nil || resp.Payload != "own-b" {
			t.Fatalf("call k='b': got ok=%v resp=%v miss=%s err=%v, want own-b", ok, resp, miss, err)
		}
		// 4. Call unrecorded k='c' -> MISS.
		resp, ok, _, err = replayer.MatchForTest(ctx, zap.NewNop(), queryReq(sqlC), mm, dctx)
		if err != nil || ok {
			t.Fatalf("unrecorded k='c': got ok=%v resp=%v err=%v, want MISS", ok, resp, err)
		}
		// 5. Startup boot remained unspent.
		mm.ServeExactPool(models.PoolKeyNone, []string{boot.Name})
		resp, ok, miss, err = replayer.MatchForTest(ctx, zap.NewNop(), queryReq(sqlA), mm, dctx)
		if err != nil || !ok || resp == nil || resp.Payload != "boot-a" {
			t.Fatalf("startup boot after T1: got ok=%v resp=%v miss=%s err=%v, want boot-a", ok, resp, miss, err)
		}
	})

	t.Run("com_stmt_execute_multi_key_repeat_before_boot_and_unrecorded_miss", func(t *testing.T) {
		const selSQL = "SELECT v FROM kv WHERE id = ?"
		prep := diffPrepareMock("prep-kv-sel", "c1", selSQL, 7, t0.Add(-2*time.Second))
		mkExec := func(name, id, payload string, at time.Time, life models.Lifetime) *models.Mock {
			m := diffMock(name, "c1", []mysql.Request{executeReq(7, id)}, at, life, "mocks")
			m.Spec.MySQLRequests[0].SetStoredQuery(selSQL)
			m.Spec.MySQLResponses[0].Payload = payload
			return m
		}
		boot := mkExec("boot-exec-a", "a", "boot-exec-a", t0.Add(-time.Second), models.LifetimeSession)
		m1 := mkExec("t1-exec-a", "a", "own-exec-a", t0.Add(time.Millisecond), models.LifetimePerTest)
		m2 := mkExec("t1-exec-b", "b", "own-exec-b", t0.Add(2*time.Millisecond), models.LifetimePerTest)

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow(nil, []*models.Mock{prep, boot, m1, m2}, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactBackground(models.RecordedWithS12Routing, []string{boot.Name}, nil)
		mm.ServeExactTest("T1", []*models.Mock{m1, m2})

		ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
		dctx := &wire.DecodeContext{
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{7: {StatementID: 7, NumParams: 1}},
			StmtIDToQuery:      map[uint32]string{7: selSQL},
			NextStmtID:         100,
		}

		// 1. First id='a' consumes m1.
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), executeReq(7, "a"), mm, dctx)
		if err != nil || !ok || resp == nil || resp.Payload != "own-exec-a" {
			t.Fatalf("first exec id='a': got ok=%v resp=%v miss=%s err=%v, want own-exec-a", ok, resp, miss, err)
		}
		// 2. Repeat id='a' while m2 (id='b') is STILL unused -> answers m1 (NOT miss, NOT boot).
		resp, ok, miss, err = replayer.MatchForTest(ctx, zap.NewNop(), executeReq(7, "a"), mm, dctx)
		if err != nil || !ok || resp == nil || resp.Payload != "own-exec-a" {
			t.Fatalf("repeat exec id='a' with unused m2: got ok=%v resp=%v miss=%s err=%v, want own-exec-a", ok, resp, miss, err)
		}
		// 3. Call id='b' -> answers m2.
		resp, ok, miss, err = replayer.MatchForTest(ctx, zap.NewNop(), executeReq(7, "b"), mm, dctx)
		if err != nil || !ok || resp == nil || resp.Payload != "own-exec-b" {
			t.Fatalf("call exec id='b': got ok=%v resp=%v miss=%s err=%v, want own-exec-b", ok, resp, miss, err)
		}
		// 4. Call unrecorded id='c' -> MISS.
		resp, ok, _, err = replayer.MatchForTest(ctx, zap.NewNop(), executeReq(7, "c"), mm, dctx)
		if err != nil || ok {
			t.Fatalf("unrecorded exec id='c': got ok=%v resp=%v err=%v, want MISS", ok, resp, err)
		}
		// 5. Startup boot remained unspent.
		mm.ServeExactPool(models.PoolKeyNone, []string{boot.Name})
		resp, ok, miss, err = replayer.MatchForTest(ctx, zap.NewNop(), executeReq(7, "a"), mm, dctx)
		if err != nil || !ok || resp == nil || resp.Payload != "boot-exec-a" {
			t.Fatalf("startup exec boot after T1: got ok=%v resp=%v miss=%s err=%v, want boot-exec-a", ok, resp, miss, err)
		}
	})

	t.Run("write_and_locking_select_refused_while_plain_intx_select_repeats", func(t *testing.T) {
		const (
			updA   = "UPDATE kv SET v = 'x' WHERE k = 'a'"
			updB   = "UPDATE kv SET v = 'y' WHERE k = 'b'"
			selA   = "SELECT v FROM kv WHERE k = 'a'"
			selB   = "SELECT v FROM kv WHERE k = 'b'"
			forUpd = "SELECT v FROM kv WHERE k = 'a' FOR UPDATE"
		)
		w1 := mkQueryMock("t1-upd-a", updA, "upd-a", t0.Add(time.Millisecond), models.LifetimePerTest)
		w2 := mkQueryMock("t1-upd-b", updB, "upd-b", t0.Add(2*time.Millisecond), models.LifetimePerTest)
		s1 := mkQueryMock("t1-sel-a", selA, "sel-a", t0.Add(3*time.Millisecond), models.LifetimePerTest)
		s2 := mkQueryMock("t1-sel-b", selB, "sel-b", t0.Add(4*time.Millisecond), models.LifetimePerTest)
		l1 := mkQueryMock("t1-lock-a", forUpd, "lock-a", t0.Add(5*time.Millisecond), models.LifetimePerTest)

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		all := []*models.Mock{w1, w2, s1, s2, l1}
		mm.SetMocksWithWindow(nil, all, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactTest("T1", all)

		ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
		dctx := &wire.DecodeContext{}

		// Repeated WRITE must be refused even when w2 is unused.
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq(updA), mm, dctx); err != nil || !ok || resp.Payload != "upd-a" {
			t.Fatalf("first updA: ok=%v resp=%v miss=%s err=%v", ok, resp, miss, err)
		}
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq(updA), mm, dctx); err != nil || ok {
			t.Fatalf("repeated WRITE updA must be refused, got ok=%v err=%v", ok, err)
		}

		// Repeated SELECT FOR UPDATE inside a transaction stays refused.
		dctxTx := &wire.DecodeContext{InTx: true}
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq(forUpd), mm, dctxTx); err != nil || !ok || resp.Payload != "lock-a" {
			t.Fatalf("first FOR UPDATE: ok=%v resp=%v miss=%s err=%v", ok, resp, miss, err)
		}
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq(forUpd), mm, dctxTx); err != nil || ok {
			t.Fatalf("repeated SELECT FOR UPDATE must be refused, got ok=%v err=%v", ok, err)
		}

		// Plain SELECT inside a transaction (e.g. autocommit=0 SQLAlchemy /
		// Spring @Transactional) follows the same repeat rule as outside.
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq(selA), mm, dctxTx); err != nil || !ok || resp.Payload != "sel-a" {
			t.Fatalf("first in-tx selA: ok=%v resp=%v miss=%s err=%v", ok, resp, miss, err)
		}
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq(selA), mm, dctxTx); err != nil || !ok || resp.Payload != "sel-a" {
			t.Fatalf("repeated plain in-tx SELECT must answer own last recording, got ok=%v resp=%v miss=%s err=%v", ok, resp, miss, err)
		}
	})
}

func TestMySQLMaskedPair_OrderIsolationConflictAndLiteralWins(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	const (
		phA  = "ph_alpha_1111111111"
		phB  = "ph_beta_2222222222"
		ph1  = "ph_shared_0000000000"
		tokA = "live_access_token_AAAA"
		tokB = "live_refresh_token_BBBB"

		insExecSQL = "INSERT INTO tokens (org, secret_tok) VALUES (?, ?)"
		selExecSQL = "SELECT val FROM tokens WHERE org = ? AND secret_tok = ?"
	)

	mkMaskedQuery := func(name, sqlText, noisePat, payload string, at time.Time, life models.Lifetime) *models.Mock {
		m := diffMock(name, "c1", []mysql.Request{queryReq(sqlText)}, at, life, "mocks")
		if noisePat != "" {
			m.Noise = []string{noisePat}
		}
		m.Spec.MySQLResponses[0].Payload = payload
		return m
	}
	mkExecPkt := func(stmtID uint32, org, tok string) mysql.Request {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16, SequenceID: 0}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status:            mysql.COM_STMT_EXECUTE,
				StatementID:       stmtID,
				NewParamsBindFlag: 1,
				Parameters: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: org},
					{Type: uint16(mysql.FieldTypeString), Value: tok},
				},
			},
		}}
	}
	mkMaskedExec := func(name string, stmtID uint32, sqlText, org, tok, noisePat, payload string, at time.Time, life models.Lifetime) *models.Mock {
		m := diffMock(name, "c1", []mysql.Request{mkExecPkt(stmtID, org, tok)}, at, life, "mocks")
		m.Spec.MySQLRequests[0].SetStoredQuery(sqlText)
		if noisePat != "" {
			m.Noise = []string{noisePat}
		}
		m.Spec.MySQLResponses[0].Payload = payload
		return m
	}

	ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
	execDctx := func() *wire.DecodeContext {
		return &wire.DecodeContext{
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{
				11: {StatementID: 11, NumParams: 2},
				12: {StatementID: 12, NumParams: 2},
			},
			StmtIDToQuery: map[uint32]string{
				11: insExecSQL,
				12: selExecSQL,
			},
			NextStmtID: 100,
		}
	}

	t.Run("com_query_known_pair_out_of_order", func(t *testing.T) {
		insA := mkMaskedQuery("ins-a", fmt.Sprintf("INSERT INTO tokens (org, secret_tok) VALUES ('acme', '%s')", phA), "^"+phA+"$", "ins-a", t0.Add(time.Millisecond), models.LifetimePerTest)
		insB := mkMaskedQuery("ins-b", fmt.Sprintf("INSERT INTO tokens (org, secret_tok) VALUES ('acme', '%s')", phB), "^"+phB+"$", "ins-b", t0.Add(2*time.Millisecond), models.LifetimePerTest)
		selA := mkMaskedQuery("sel-a", fmt.Sprintf("SELECT val FROM tokens WHERE org = 'acme' AND secret_tok = '%s'", phA), "^"+phA+"$", "row-a", t0.Add(3*time.Millisecond), models.LifetimePerTest)
		selB := mkMaskedQuery("sel-b", fmt.Sprintf("SELECT val FROM tokens WHERE org = 'acme' AND secret_tok = '%s'", phB), "^"+phB+"$", "row-b", t0.Add(4*time.Millisecond), models.LifetimePerTest)

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		all := []*models.Mock{insA, insB, selA, selB}
		mm.SetMocksWithWindow(nil, all, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactTest("T1", all)

		dctx := &wire.DecodeContext{}
		for i, tc := range []struct {
			q    string
			want string
		}{
			{fmt.Sprintf("INSERT INTO tokens (org, secret_tok) VALUES ('acme', '%s')", tokA), "ins-a"},
			{fmt.Sprintf("INSERT INTO tokens (org, secret_tok) VALUES ('acme', '%s')", tokB), "ins-b"},
			// Read tokB BEFORE tokA -> known pair (phB <-> tokB) must select selB first!
			{fmt.Sprintf("SELECT val FROM tokens WHERE org = 'acme' AND secret_tok = '%s'", tokB), "row-b"},
			{fmt.Sprintf("SELECT val FROM tokens WHERE org = 'acme' AND secret_tok = '%s'", tokA), "row-a"},
		} {
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq(tc.q), mm, dctx)
			if err != nil || !ok || resp == nil || resp.Payload != tc.want {
				t.Fatalf("step %d (%s): got ok=%v resp=%v miss=%s err=%v, want %s", i+1, tc.q, ok, resp, miss, err, tc.want)
			}
		}
	})

	t.Run("com_stmt_execute_known_pair_out_of_order", func(t *testing.T) {
		prepIns := diffPrepareMock("prep-ins", "c1", insExecSQL, 11, t0.Add(-2*time.Second))
		prepSel := diffPrepareMock("prep-sel", "c1", selExecSQL, 12, t0.Add(-time.Second))
		insA := mkMaskedExec("exec-ins-a", 11, insExecSQL, "acme", phA, "^"+phA+"$", "ins-a", t0.Add(time.Millisecond), models.LifetimePerTest)
		insB := mkMaskedExec("exec-ins-b", 11, insExecSQL, "acme", phB, "^"+phB+"$", "ins-b", t0.Add(2*time.Millisecond), models.LifetimePerTest)
		selA := mkMaskedExec("exec-sel-a", 12, selExecSQL, "acme", phA, "^"+phA+"$", "row-a", t0.Add(3*time.Millisecond), models.LifetimePerTest)
		selB := mkMaskedExec("exec-sel-b", 12, selExecSQL, "acme", phB, "^"+phB+"$", "row-b", t0.Add(4*time.Millisecond), models.LifetimePerTest)

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		own := []*models.Mock{insA, insB, selA, selB}
		mm.SetMocksWithWindow(nil, append([]*models.Mock{prepIns, prepSel}, own...), models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactTest("T1", own)

		dctx := execDctx()
		for i, tc := range []struct {
			req  mysql.Request
			want string
		}{
			{mkExecPkt(11, "acme", tokA), "ins-a"},
			{mkExecPkt(11, "acme", tokB), "ins-b"},
			// Read tokB BEFORE tokA -> known pair (phB <-> tokB) must select selB first!
			{mkExecPkt(12, "acme", tokB), "row-b"},
			{mkExecPkt(12, "acme", tokA), "row-a"},
		} {
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), tc.req, mm, dctx)
			if err != nil || !ok || resp == nil || resp.Payload != tc.want {
				t.Fatalf("exec step %d: got ok=%v resp=%v miss=%s err=%v, want %s", i+1, ok, resp, miss, err, tc.want)
			}
		}
	})

	t.Run("cross_test_isolation_T1_pairs_do_not_leak_to_T2", func(t *testing.T) {
		prepIns := diffPrepareMock("prep-ins-iso", "c1", insExecSQL, 11, t0.Add(-2*time.Second))
		prepSel := diffPrepareMock("prep-sel-iso", "c1", selExecSQL, 12, t0.Add(-time.Second))
		t1InsA := mkMaskedExec("t1-ins-a", 11, insExecSQL, "acme", phA, "^"+phA+"$", "t1-ins-a", t0.Add(time.Millisecond), models.LifetimePerTest)
		t1InsB := mkMaskedExec("t1-ins-b", 11, insExecSQL, "acme", phB, "^"+phB+"$", "t1-ins-b", t0.Add(2*time.Millisecond), models.LifetimePerTest)
		t2SelA := mkMaskedExec("t2-sel-a", 12, selExecSQL, "acme", phA, "^"+phA+"$", "t2-row-a", t0.Add(10*time.Millisecond), models.LifetimePerTest)
		t2SelB := mkMaskedExec("t2-sel-b", 12, selExecSQL, "acme", phB, "^"+phB+"$", "t2-row-b", t0.Add(11*time.Millisecond), models.LifetimePerTest)

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow(nil, []*models.Mock{prepIns, prepSel, t1InsA, t1InsB, t2SelA, t2SelB}, models.BaseTime, t0.Add(time.Hour))
		dctx := execDctx()

		// T1 learns (phA <-> tokA) and (phB <-> tokB).
		mm.ServeExactTest("T1", []*models.Mock{t1InsA, t1InsB})
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkExecPkt(11, "acme", tokA), mm, dctx); err != nil || !ok || resp.Payload != "t1-ins-a" {
			t.Fatalf("T1 insA: ok=%v resp=%v miss=%s err=%v", ok, resp, miss, err)
		}
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkExecPkt(11, "acme", tokB), mm, dctx); err != nil || !ok || resp.Payload != "t1-ins-b" {
			t.Fatalf("T1 insB: ok=%v resp=%v miss=%s err=%v", ok, resp, miss, err)
		}

		// T2 has NOT seen any masked pairs; selecting tokB must fall back to
		// recorded order (t2-row-a first, then t2-row-b), NOT T1's (phB <-> tokB).
		mm.ServeExactTest("T2", []*models.Mock{t2SelA, t2SelB})
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkExecPkt(12, "acme", tokB), mm, dctx)
		if err != nil || !ok || resp == nil || resp.Payload != "t2-row-a" {
			t.Fatalf("T2 sel(tokB) must not inherit T1 pairs: got ok=%v resp=%v miss=%s err=%v, want t2-row-a", ok, resp, miss, err)
		}
		resp, ok, miss, err = replayer.MatchForTest(ctx, zap.NewNop(), mkExecPkt(12, "acme", tokA), mm, dctx)
		if err != nil || !ok || resp == nil || resp.Payload != "t2-row-b" {
			t.Fatalf("T2 sel(tokA): got ok=%v resp=%v miss=%s err=%v, want t2-row-b", ok, resp, miss, err)
		}
	})

	t.Run("when_restaged_clears_masked_pairs_on_same_test_name", func(t *testing.T) {
		prepIns := diffPrepareMock("prep-ins-rs", "c1", insExecSQL, 11, t0.Add(-2*time.Second))
		prepSel := diffPrepareMock("prep-sel-rs", "c1", selExecSQL, 12, t0.Add(-time.Second))
		r1InsA := mkMaskedExec("rs1-ins-a", 11, insExecSQL, "acme", phA, "^"+phA+"$", "rs1-ins-a", t0.Add(time.Millisecond), models.LifetimePerTest)
		r1InsB := mkMaskedExec("rs1-ins-b", 11, insExecSQL, "acme", phB, "^"+phB+"$", "rs1-ins-b", t0.Add(2*time.Millisecond), models.LifetimePerTest)

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow(nil, []*models.Mock{prepIns, prepSel, r1InsA, r1InsB}, models.BaseTime, t0.Add(time.Hour))
		dctx := execDctx()

		// Run 1 of T1 learns (phA <-> tokA) and (phB <-> tokB).
		mm.ServeExactTest("T1", []*models.Mock{r1InsA, r1InsB})
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkExecPkt(11, "acme", tokA), mm, dctx); err != nil || !ok || resp.Payload != "rs1-ins-a" {
			t.Fatalf("run1 T1 insA: ok=%v resp=%v miss=%s err=%v", ok, resp, miss, err)
		}
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkExecPkt(11, "acme", tokB), mm, dctx); err != nil || !ok || resp.Payload != "rs1-ins-b" {
			t.Fatalf("run1 T1 insB: ok=%v resp=%v miss=%s err=%v", ok, resp, miss, err)
		}

		// Restage the store (WhenRestaged) with fresh mocks under the SAME test
		// name T1; learned pairs from run 1 MUST be wiped so selecting tokB
		// falls back to recorded order (rs2-row-a first), NOT run 1's (phB <-> tokB).
		r2SelA := mkMaskedExec("rs2-sel-a", 12, selExecSQL, "acme", phA, "^"+phA+"$", "rs2-row-a", t0.Add(10*time.Millisecond), models.LifetimePerTest)
		r2SelB := mkMaskedExec("rs2-sel-b", 12, selExecSQL, "acme", phB, "^"+phB+"$", "rs2-row-b", t0.Add(11*time.Millisecond), models.LifetimePerTest)
		mm.SetMocksWithWindow(nil, []*models.Mock{prepIns, prepSel, r2SelA, r2SelB}, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactTest("T1", []*models.Mock{r2SelA, r2SelB})
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkExecPkt(12, "acme", tokB), mm, dctx)
		if err != nil || !ok || resp == nil || resp.Payload != "rs2-row-a" {
			t.Fatalf("restaged T1 sel(tokB) must not inherit pre-restage pairs: got ok=%v resp=%v miss=%s err=%v, want rs2-row-a", ok, resp, miss, err)
		}
	})

	t.Run("shared_fake_pair_conflict_fallback_in_recorded_order_with_one_notice", func(t *testing.T) {
		core, logs := observer.New(zapcore.InfoLevel)
		obsLogger := zap.New(core)

		// COM_QUERY with shared placeholder ph1 used for both tokA and tokB.
		ins1 := mkMaskedQuery("sf-ins-1", fmt.Sprintf("INSERT INTO tokens (org, secret_tok) VALUES ('acme', '%s')", ph1), "^"+ph1+"$", "sf-ins-1", t0.Add(time.Millisecond), models.LifetimePerTest)
		ins2 := mkMaskedQuery("sf-ins-2", fmt.Sprintf("INSERT INTO tokens (org, secret_tok) VALUES ('acme', '%s')", ph1), "^"+ph1+"$", "sf-ins-2", t0.Add(2*time.Millisecond), models.LifetimePerTest)
		sel1 := mkMaskedQuery("sf-sel-1", fmt.Sprintf("SELECT val FROM tokens WHERE org = 'acme' AND secret_tok = '%s'", ph1), "^"+ph1+"$", "sf-row-1", t0.Add(3*time.Millisecond), models.LifetimePerTest)
		sel2 := mkMaskedQuery("sf-sel-2", fmt.Sprintf("SELECT val FROM tokens WHERE org = 'acme' AND secret_tok = '%s'", ph1), "^"+ph1+"$", "sf-row-2", t0.Add(4*time.Millisecond), models.LifetimePerTest)
		sel3 := mkMaskedQuery("sf-sel-3", fmt.Sprintf("SELECT val FROM tokens WHERE org = 'acme' AND secret_tok = '%s'", ph1), "^"+ph1+"$", "sf-row-3", t0.Add(5*time.Millisecond), models.LifetimePerTest)

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		all := []*models.Mock{ins1, ins2, sel1, sel2, sel3}
		mm.SetMocksWithWindow(nil, all, models.BaseTime, t0.Add(time.Hour))
		mm.ServeExactTest("T1", all)

		dctx := &wire.DecodeContext{}
		for i, tc := range []struct {
			q    string
			want string
		}{
			{fmt.Sprintf("INSERT INTO tokens (org, secret_tok) VALUES ('acme', '%s')", tokA), "sf-ins-1"},
			{fmt.Sprintf("INSERT INTO tokens (org, secret_tok) VALUES ('acme', '%s')", tokB), "sf-ins-2"},
			{fmt.Sprintf("SELECT val FROM tokens WHERE org = 'acme' AND secret_tok = '%s'", tokB), "sf-row-1"},
			{fmt.Sprintf("SELECT val FROM tokens WHERE org = 'acme' AND secret_tok = '%s'", tokA), "sf-row-2"},
			{fmt.Sprintf("SELECT val FROM tokens WHERE org = 'acme' AND secret_tok = '%s'", tokB), "sf-row-3"},
		} {
			resp, ok, miss, err := replayer.MatchForTest(ctx, obsLogger, queryReq(tc.q), mm, dctx)
			if err != nil || !ok || resp == nil || resp.Payload != tc.want {
				t.Fatalf("shared-fake step %d: got ok=%v resp=%v miss=%s err=%v, want %s", i+1, ok, resp, miss, err, tc.want)
			}
		}

		// Exactly one per-set Info notice is emitted for the masked serves
		// (recording name only, never live token values).
		if got := logs.FilterLevelExact(zapcore.InfoLevel).Len(); got != 1 {
			t.Fatalf("shared-fake masked Info notice count = %d, want 1", got)
		}
		for _, entry := range logs.All() {
			if strings.Contains(entry.Message, tokA) || strings.Contains(entry.Message, tokB) {
				t.Fatalf("shared-fake masked log leaked live token: %q", entry.Message)
			}
		}
	})

	t.Run("literal_exact_beats_known_pair_masked_same_tier_and_cross_tier", func(t *testing.T) {
		// 1. Same-tier COM_QUERY: literal beats known-pair masked.
		insA := mkMaskedQuery("lit-ins-a", fmt.Sprintf("INSERT INTO tokens (org, secret_tok) VALUES ('acme', '%s')", phA), "^"+phA+"$", "ins-a", t0.Add(time.Millisecond), models.LifetimePerTest)
		insB := mkMaskedQuery("lit-ins-b", fmt.Sprintf("INSERT INTO tokens (org, secret_tok) VALUES ('acme', '%s')", phB), "^"+phB+"$", "ins-b", t0.Add(2*time.Millisecond), models.LifetimePerTest)
		selA := mkMaskedQuery("lit-sel-a", fmt.Sprintf("SELECT val FROM tokens WHERE org = 'acme' AND secret_tok = '%s'", phA), "^"+phA+"$", "masked-a", t0.Add(3*time.Millisecond), models.LifetimePerTest)
		selB := mkMaskedQuery("lit-sel-b", fmt.Sprintf("SELECT val FROM tokens WHERE org = 'acme' AND secret_tok = '%s'", phB), "^"+phB+"$", "masked-b", t0.Add(4*time.Millisecond), models.LifetimePerTest)
		selLit := mkMaskedQuery("lit-sel-exact", fmt.Sprintf("SELECT val FROM tokens WHERE org = 'acme' AND secret_tok = '%s'", tokB), "", "literal-b", t0.Add(5*time.Millisecond), models.LifetimePerTest)

		mmQ := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmQ.Close()
		allQ := []*models.Mock{insA, insB, selA, selB, selLit}
		mmQ.SetMocksWithWindow(nil, allQ, models.BaseTime, t0.Add(time.Hour))
		mmQ.ServeExactTest("T1", allQ)
		dctxQ := &wire.DecodeContext{}

		for _, q := range []string{
			fmt.Sprintf("INSERT INTO tokens (org, secret_tok) VALUES ('acme', '%s')", tokA),
			fmt.Sprintf("INSERT INTO tokens (org, secret_tok) VALUES ('acme', '%s')", tokB),
		} {
			if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq(q), mmQ, dctxQ); err != nil || !ok {
				t.Fatalf("literal setup %s: ok=%v miss=%s err=%v", q, ok, miss, err)
			}
		}
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), queryReq(fmt.Sprintf("SELECT val FROM tokens WHERE org = 'acme' AND secret_tok = '%s'", tokB)), mmQ, dctxQ)
		if err != nil || !ok || resp == nil || resp.Payload != "literal-b" {
			t.Fatalf("COM_QUERY literal over known-pair masked: got ok=%v resp=%v miss=%s err=%v, want literal-b", ok, resp, miss, err)
		}

		// 2. Cross-tier COM_STMT_EXECUTE: pool literal (defExecMock) beats own known-pair masked!
		prepIns := diffPrepareMock("prep-ins-ct", "c1", insExecSQL, 11, t0.Add(-2*time.Second))
		prepSel := diffPrepareMock("prep-sel-ct", "c1", selExecSQL, 12, t0.Add(-time.Second))
		eInsA := mkMaskedExec("ct-ins-a", 11, insExecSQL, "acme", phA, "^"+phA+"$", "ins-a", t0.Add(time.Millisecond), models.LifetimePerTest)
		eInsB := mkMaskedExec("ct-ins-b", 11, insExecSQL, "acme", phB, "^"+phB+"$", "ins-b", t0.Add(2*time.Millisecond), models.LifetimePerTest)
		eSelA := mkMaskedExec("ct-sel-a", 12, selExecSQL, "acme", phA, "^"+phA+"$", "masked-a", t0.Add(3*time.Millisecond), models.LifetimePerTest)
		eSelB := mkMaskedExec("ct-sel-b", 12, selExecSQL, "acme", phB, "^"+phB+"$", "masked-b", t0.Add(4*time.Millisecond), models.LifetimePerTest)
		poolLit := mkMaskedExec("ct-pool-lit", 12, selExecSQL, "acme", tokB, "", "pool-literal-b", t0.Add(-500*time.Millisecond), models.LifetimeSession)
		poolLit.Spec.Metadata["type"] = "config"

		mmE := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mmE.Close()
		ownE := []*models.Mock{eInsA, eInsB, eSelA, eSelB}
		mmE.SetMocksWithWindow(nil, append([]*models.Mock{prepIns, prepSel, poolLit}, ownE...), models.BaseTime, t0.Add(time.Hour))
		mmE.ServeExactTest("T1", ownE)
		dctxE := execDctx()

		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkExecPkt(11, "acme", tokA), mmE, dctxE); err != nil || !ok {
			t.Fatalf("cross-tier insA: ok=%v miss=%s err=%v", ok, miss, err)
		}
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkExecPkt(11, "acme", tokB), mmE, dctxE); err != nil || !ok {
			t.Fatalf("cross-tier insB: ok=%v miss=%s err=%v", ok, miss, err)
		}
		resp, ok, miss, err = replayer.MatchForTest(ctx, zap.NewNop(), mkExecPkt(12, "acme", tokB), mmE, dctxE)
		if err != nil || !ok || resp == nil || resp.Payload != "pool-literal-b" {
			t.Fatalf("COM_STMT_EXECUTE cross-tier pool literal over own known-pair masked: got ok=%v resp=%v miss=%s err=%v, want pool-literal-b", ok, resp, miss, err)
		}
	})
}
