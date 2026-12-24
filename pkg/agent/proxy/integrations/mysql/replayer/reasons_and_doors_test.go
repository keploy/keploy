package replayer_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"strings"
	"sync"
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

func mkTestMySQLStartupQueryMock(t *testing.T, name, query, payload string, recAt time.Time) *models.Mock {
	t.Helper()
	m := mkTestMySQLQueryMock(t, name, query, payload, recAt, map[string]string{
		"type":  "config",
		"scope": "startup",
	}, nil)
	m.TestModeInfo.Lifetime = models.LifetimeSession
	return m
}

func mkReasonsExecMock(t *testing.T, name, stmtQuery, payload string, params []mysql.Parameter, recAt time.Time) *models.Mock {
	t.Helper()
	execReq := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{
				Header: &mysql.Header{PayloadLength: 16},
				Type:   "COM_STMT_EXECUTE",
			},
			Message: &mysql.StmtExecutePacket{
				StatementID:    1,
				ParameterCount: len(params),
				Parameters:     params,
			},
		},
	}
	if stmtQuery != "" {
		execReq.SetStoredQuery(stmtQuery)
	}
	return roundTripMySQLMockYAML(t, &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.MySQL,
		Name:    name,
		Spec: models.MockSpec{
			Metadata:      map[string]string{"type": "mocks", "connID": "c1"},
			MySQLRequests: []mysql.Request{execReq},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{}, Type: "OK"},
					Message: &mysql.OKPacket{AffectedRows: 1, Info: payload},
				},
				Payload: payload,
			}},
			ReqTimestampMock: recAt,
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
	})
}

func liveQueryReq(sql string) mysql.Request {
	return mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sql) + 1)}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Query: sql},
		},
	}
}

func liveExecReq(stmtID uint32, params []mysql.Parameter) mysql.Request {
	return mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				StatementID:    stmtID,
				ParameterCount: len(params),
				Parameters:     params,
			},
		},
	}
}

// TestMySQLDoorOrder_RealStore verifies exact-vs-repeat-vs-startup door order
// through the real proxy.MockManager:
//
//	(a) unused equal own recording
//	(b) answered equal own recording (read = last exact answer; write = refused)
//	(c) equal start-up / background recording
//	(d) app-made / Unclear own look-alike
func TestMySQLDoorOrder_RealStore(t *testing.T) {
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	winStart := base.Add(-time.Minute)
	winEnd := base.Add(10 * time.Minute)
	ctx := context.Background()
	dctx := &wire.DecodeContext{Database: "shop"}

	qD1 := "SELECT total FROM daily_stats WHERE day = '2026-12-01'"
	qD2 := "SELECT total FROM daily_stats WHERE day = '2026-12-02'"
	wD1 := "INSERT INTO daily_audit (day, kind) VALUES ('2026-12-01', 'sync')"
	wD2 := "INSERT INTO daily_audit (day, kind) VALUES ('2026-12-02', 'sync')"

	t.Run("read_d1_d1_d2_sequential", func(t *testing.T) {
		m1 := mkTestMySQLQueryMock(t, "q-d1", qD1, "ans-1", base.Add(1*time.Second), nil, nil)
		m2 := mkTestMySQLQueryMock(t, "q-d2", qD2, "ans-2", base.Add(2*time.Second), nil, nil)
		mm := makeExactTestMySQLManager(t, "pt13-read-seq", []*models.Mock{m1, m2}, nil, []*models.Mock{m1, m2}, winStart, winEnd, base.Add(time.Minute))

		r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(qD1), mm, dctx)
		r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(qD1), mm, dctx)
		r3, ok3, miss3, err3 := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(qD2), mm, dctx)
		if err1 != nil || !ok1 || okInfo(r1) != "ans-1" {
			t.Fatalf("call 1 (d1) = (%q, ok=%v, miss=%s, err=%v), want ans-1", okInfo(r1), ok1, miss1, err1)
		}
		if err2 != nil || !ok2 || okInfo(r2) != "ans-1" {
			t.Fatalf("call 2 (repeat d1) = (%q, ok=%v, miss=%s, err=%v), want ans-1 (must not steal d2)", okInfo(r2), ok2, miss2, err2)
		}
		if err3 != nil || !ok3 || okInfo(r3) != "ans-2" {
			t.Fatalf("call 3 (d2) = (%q, ok=%v, miss=%s, err=%v), want ans-2", okInfo(r3), ok3, miss3, err3)
		}
	})

	t.Run("read_d1_d2_d1_sequential", func(t *testing.T) {
		m1 := mkTestMySQLQueryMock(t, "q-d1", qD1, "ans-1", base.Add(1*time.Second), nil, nil)
		m2 := mkTestMySQLQueryMock(t, "q-d2", qD2, "ans-2", base.Add(2*time.Second), nil, nil)
		mm := makeExactTestMySQLManager(t, "pt13-read-121", []*models.Mock{m1, m2}, nil, []*models.Mock{m1, m2}, winStart, winEnd, base.Add(time.Minute))

		r1, ok1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(qD1), mm, dctx)
		r2, ok2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(qD2), mm, dctx)
		r3, ok3, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(qD1), mm, dctx)
		if !ok1 || okInfo(r1) != "ans-1" || !ok2 || okInfo(r2) != "ans-2" || !ok3 || okInfo(r3) != "ans-1" {
			t.Fatalf("d1,d2,d1 got (%q/%v, %q/%v, %q/%v), want (ans-1, ans-2, ans-1)",
				okInfo(r1), ok1, okInfo(r2), ok2, okInfo(r3), ok3)
		}
	})

	t.Run("read_d1_d1_d2_concurrent", func(t *testing.T) {
		for iter := 0; iter < 10; iter++ {
			m1 := mkTestMySQLQueryMock(t, fmt.Sprintf("qc-d1-%d", iter), qD1, "ans-1", base.Add(1*time.Second), nil, nil)
			m2 := mkTestMySQLQueryMock(t, fmt.Sprintf("qc-d2-%d", iter), qD2, "ans-2", base.Add(2*time.Second), nil, nil)
			mm := makeExactTestMySQLManager(t, fmt.Sprintf("pt13-read-conc-%d", iter), []*models.Mock{m1, m2}, nil, []*models.Mock{m1, m2}, winStart, winEnd, base.Add(time.Minute))

			reqs := []string{qD1, qD1, qD2}
			got := make([]string, 3)
			oks := make([]bool, 3)
			start := make(chan struct{})
			var wg sync.WaitGroup
			for i := range reqs {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-start
					resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(reqs[idx]), mm, dctx)
					if err == nil && ok {
						got[idx] = okInfo(resp)
						oks[idx] = true
					}
				}(i)
			}
			close(start)
			wg.Wait()
			if !oks[0] || !oks[1] || !oks[2] || got[0] != "ans-1" || got[1] != "ans-1" || got[2] != "ans-2" {
				t.Fatalf("iter %d concurrent read d1,d1,d2 = (%q/%v, %q/%v, %q/%v), want (ans-1, ans-1, ans-2)",
					iter, got[0], oks[0], got[1], oks[1], got[2], oks[2])
			}
		}
	})

	t.Run("write_d1_d1_d2_sequential_and_concurrent", func(t *testing.T) {
		m1 := mkTestMySQLQueryMock(t, "w-d1", wD1, "w-1", base.Add(1*time.Second), nil, nil)
		m2 := mkTestMySQLQueryMock(t, "w-d2", wD2, "w-2", base.Add(2*time.Second), nil, nil)
		mm := makeExactTestMySQLManager(t, "pt13-write-seq", []*models.Mock{m1, m2}, nil, []*models.Mock{m1, m2}, winStart, winEnd, base.Add(time.Minute))

		r1, ok1, _, err1 := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(wD1), mm, dctx)
		_, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(wD1), mm, dctx)
		r3, ok3, miss3, err3 := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(wD2), mm, dctx)
		if err1 != nil || !ok1 || okInfo(r1) != "w-1" {
			t.Fatalf("write 1 (d1) = (%q, ok=%v, err=%v), want w-1", okInfo(r1), ok1, err1)
		}
		if err2 != nil || ok2 {
			t.Fatalf("write 2 (repeat d1) = (ok=%v, err=%v), want refused without stealing d2", ok2, err2)
		}
		if err3 != nil || !ok3 || okInfo(r3) != "w-2" {
			t.Fatalf("write 3 (d2) = (%q, ok=%v, miss=%s, err=%v), want w-2", okInfo(r3), ok3, miss3, err3)
		}

		// Concurrent d1, d1, d2 write: exactly one d1 gets w-1, the other d1 is refused, d2 gets w-2.
		for iter := 0; iter < 10; iter++ {
			cm1 := mkTestMySQLQueryMock(t, fmt.Sprintf("wc-d1-%d", iter), wD1, "w-1", base.Add(1*time.Second), nil, nil)
			cm2 := mkTestMySQLQueryMock(t, fmt.Sprintf("wc-d2-%d", iter), wD2, "w-2", base.Add(2*time.Second), nil, nil)
			cmm := makeExactTestMySQLManager(t, fmt.Sprintf("pt13-write-conc-%d", iter), []*models.Mock{cm1, cm2}, nil, []*models.Mock{cm1, cm2}, winStart, winEnd, base.Add(time.Minute))

			reqs := []string{wD1, wD1, wD2}
			got := make([]string, 3)
			oks := make([]bool, 3)
			start := make(chan struct{})
			var wg sync.WaitGroup
			for i := range reqs {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-start
					resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(reqs[idx]), cmm, dctx)
					if err == nil && ok {
						got[idx] = okInfo(resp)
						oks[idx] = true
					}
				}(i)
			}
			close(start)
			wg.Wait()
			d1Wins := 0
			for i := 0; i < 2; i++ {
				if oks[i] {
					if got[i] != "w-1" {
						t.Fatalf("iter %d write d1[%d] stole %q", iter, i, got[i])
					}
					d1Wins++
				}
			}
			if d1Wins != 1 || !oks[2] || got[2] != "w-2" {
				t.Fatalf("iter %d concurrent write d1,d1,d2: d1Wins=%d d2=(%q/%v), want d1Wins=1 d2=w-2/true",
					iter, d1Wins, got[2], oks[2])
			}
		}
	})

	t.Run("exec_read_and_write_d1_d1_d2", func(t *testing.T) {
		selStmt := "SELECT total FROM daily_stats WHERE day = ?"
		insStmt := "INSERT INTO daily_audit (day, kind) VALUES (?, ?)"
		edctx := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{1: selStmt, 2: insStmt}}

		pD1 := []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "2026-12-01"}}
		pD2 := []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "2026-12-02"}}
		em1 := mkReasonsExecMock(t, "ex-d1", selStmt, "ex-1", pD1, base.Add(1*time.Second))
		em2 := mkReasonsExecMock(t, "ex-d2", selStmt, "ex-2", pD2, base.Add(2*time.Second))
		emm := makeExactTestMySQLManager(t, "pt13-exec-read", []*models.Mock{em1, em2}, nil, []*models.Mock{em1, em2}, winStart, winEnd, base.Add(time.Minute))

		r1, ok1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, pD1), emm, edctx)
		r2, ok2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, pD1), emm, edctx)
		r3, ok3, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, pD2), emm, edctx)
		if !ok1 || okInfo(r1) != "ex-1" || !ok2 || okInfo(r2) != "ex-1" || !ok3 || okInfo(r3) != "ex-2" {
			t.Fatalf("exec read d1,d1,d2 = (%q/%v, %q/%v, %q/%v), want (ex-1, ex-1, ex-2)",
				okInfo(r1), ok1, okInfo(r2), ok2, okInfo(r3), ok3)
		}

		wp1 := []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "2026-12-01"}, {Type: uint16(mysql.FieldTypeString), Value: "sync"}}
		wp2 := []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "2026-12-02"}, {Type: uint16(mysql.FieldTypeString), Value: "sync"}}
		wm1 := mkReasonsExecMock(t, "exw-d1", insStmt, "exw-1", wp1, base.Add(1*time.Second))
		wm2 := mkReasonsExecMock(t, "exw-d2", insStmt, "exw-2", wp2, base.Add(2*time.Second))
		wmm := makeExactTestMySQLManager(t, "pt13-exec-write", []*models.Mock{wm1, wm2}, nil, []*models.Mock{wm1, wm2}, winStart, winEnd, base.Add(time.Minute))

		wr1, wok1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(2, wp1), wmm, edctx)
		_, wok2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(2, wp1), wmm, edctx)
		wr3, wok3, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(2, wp2), wmm, edctx)
		if !wok1 || okInfo(wr1) != "exw-1" || wok2 || !wok3 || okInfo(wr3) != "exw-2" {
			t.Fatalf("exec write d1,d1,d2 = (%q/%v, ok2=%v, %q/%v), want (exw-1/true, false, exw-2/true)",
				okInfo(wr1), wok1, wok2, okInfo(wr3), wok3)
		}
	})

	t.Run("startup_equal_beats_unused_and_answered_own_lookalike", func(t *testing.T) {
		startupM := mkTestMySQLStartupQueryMock(t, "startup-d1", qD1, "startup-ans", base.Add(-30*time.Second))
		ownD2 := mkTestMySQLQueryMock(t, "own-d2", qD2, "own-d2-ans", base.Add(2*time.Second), nil, nil)
		mm := makeExactTestMySQLManager(t, "pt13-startup-unused", []*models.Mock{ownD2}, []*models.Mock{startupM}, []*models.Mock{ownD2}, winStart, winEnd, base.Add(time.Minute))

		// Case 1: own look-alike d2 is UNUSED -> equal start-up wins and leaves d2 unused.
		r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(qD1), mm, dctx)
		if err1 != nil || !ok1 || okInfo(r1) != "startup-ans" {
			t.Fatalf("startup equal vs unused own look-alike = (%q, ok=%v, miss=%s, err=%v), want startup-ans",
				okInfo(r1), ok1, miss1, err1)
		}
		// Prove own d2 remained UNUSED and answers its own exact call.
		r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(qD2), mm, dctx)
		if err2 != nil || !ok2 || okInfo(r2) != "own-d2-ans" {
			t.Fatalf("own d2 after startup equal = (%q, ok=%v, miss=%s, err=%v), want own-d2-ans (must stay unused)",
				okInfo(r2), ok2, miss2, err2)
		}
		// Case 2: own look-alike d2 is ALREADY ANSWERED -> equal start-up STILL wins over spent d2!
		r3, ok3, miss3, err3 := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(qD1), mm, dctx)
		if err3 != nil || !ok3 || okInfo(r3) != "startup-ans" {
			t.Fatalf("startup equal vs answered own look-alike = (%q, ok=%v, miss=%s, err=%v), want startup-ans",
				okInfo(r3), ok3, miss3, err3)
		}
	})
}

// TestMySQLReasonsCoverage exercises multi-row INSERTs, dynamic table names,
// over-limit Unclear handling, lost prepared statements, LOAD DATA INFILE
// double-quoted paths, and cut SEND_LONG_DATA chunks.
func TestMySQLReasonsCoverage(t *testing.T) {
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	winStart := base.Add(-time.Minute)
	winEnd := base.Add(10 * time.Minute)
	ctx := context.Background()
	dctx := &wire.DecodeContext{Database: "shop"}

	t.Run("swapped_multi_row_insert_query_and_exec", func(t *testing.T) {
		recQ := "INSERT INTO items (k, name) VALUES (1, 'pear'), (1, 'apple')"
		liveSwapped := "INSERT INTO items (k, name) VALUES (1, 'apple'), (1, 'pear')"
		liveWrong := "INSERT INTO items (k, name) VALUES (1, 'apple'), (1, 'banana')"

		m1 := mkTestMySQLQueryMock(t, "ins-rows", recQ, "ok-rows", base.Add(time.Second), nil, nil)
		mm := makeExactTestMySQLManager(t, "f3-q", []*models.Mock{m1}, nil, []*models.Mock{m1}, winStart, winEnd, base.Add(time.Minute))
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveSwapped), mm, dctx); err != nil || !ok || okInfo(resp) != "ok-rows" {
			t.Fatalf("swapped multi-row INSERT COM_QUERY = (%q, ok=%v, miss=%s, err=%v), want ok-rows", okInfo(resp), ok, miss, err)
		}
		m2 := mkTestMySQLQueryMock(t, "ins-rows-2", recQ, "ok-rows-2", base.Add(time.Second), nil, nil)
		mm2 := makeExactTestMySQLManager(t, "f3-q-wrong", []*models.Mock{m2}, nil, []*models.Mock{m2}, winStart, winEnd, base.Add(time.Minute))
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveWrong), mm2, dctx); err != nil || ok {
			t.Fatalf("multi-row INSERT with wrong value must stay refused: ok=%v err=%v", ok, err)
		}

		// COM_STMT_EXECUTE swapped rows with fresh UUIDs per row.
		stmt := "INSERT INTO items (id, label) VALUES (?, ?), (?, ?)"
		edctx := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{1: stmt}}
		recParams := []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "550e8400-e29b-41d4-a716-446655440001"},
			{Type: uint16(mysql.FieldTypeString), Value: "pear"},
			{Type: uint16(mysql.FieldTypeString), Value: "550e8400-e29b-41d4-a716-446655440002"},
			{Type: uint16(mysql.FieldTypeString), Value: "apple"},
		}
		liveParams := []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "6ba7b810-9dad-41d1-80b4-00c04fd43001"},
			{Type: uint16(mysql.FieldTypeString), Value: "apple"},
			{Type: uint16(mysql.FieldTypeString), Value: "6ba7b810-9dad-41d1-80b4-00c04fd43002"},
			{Type: uint16(mysql.FieldTypeString), Value: "pear"},
		}
		em := mkReasonsExecMock(t, "ex-rows", stmt, "ok-ex-rows", recParams, base.Add(time.Second))
		emm := makeExactTestMySQLManager(t, "f3-exec", []*models.Mock{em}, nil, []*models.Mock{em}, winStart, winEnd, base.Add(time.Minute))
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, liveParams), emm, edctx); err != nil || !ok || okInfo(resp) != "ok-ex-rows" {
			t.Fatalf("swapped multi-row INSERT EXECUTE = (%q, ok=%v, miss=%s, err=%v), want ok-ex-rows", okInfo(resp), ok, miss, err)
		}
	})

	t.Run("second_table_subquery_and_insert_select", func(t *testing.T) {
		recIns := "INSERT INTO daily_report SELECT id FROM tmp_load_550e8400_e29b_41d4_a716_446655440001"
		liveIns := "INSERT INTO daily_report SELECT id FROM tmp_load_6ba7b810_9dad_41d1_80b4_00c04fd43002"
		recDel := "DELETE FROM orders WHERE id IN (SELECT id FROM tmp_ids_550e8400_e29b_41d4_a716_446655440001)"
		liveDel := "DELETE FROM orders WHERE id IN (SELECT id FROM tmp_ids_6ba7b810_9dad_41d1_80b4_00c04fd43002)"
		liveDelBad := "DELETE FROM orders WHERE id IN (SELECT id FROM other_static_table)"

		m1 := mkTestMySQLQueryMock(t, "f4-ins", recIns, "ok-ins-sel", base.Add(time.Second), nil, nil)
		m2 := mkTestMySQLQueryMock(t, "f4-del", recDel, "ok-del-sub", base.Add(2*time.Second), nil, nil)
		mm := makeExactTestMySQLManager(t, "f4", []*models.Mock{m1, m2}, nil, []*models.Mock{m1, m2}, winStart, winEnd, base.Add(time.Minute))
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveIns), mm, dctx); err != nil || !ok || okInfo(resp) != "ok-ins-sel" {
			t.Fatalf("INSERT...SELECT dynamic second table = (%q, ok=%v, miss=%s, err=%v), want ok-ins-sel", okInfo(resp), ok, miss, err)
		}
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveDel), mm, dctx); err != nil || !ok || okInfo(resp) != "ok-del-sub" {
			t.Fatalf("DELETE subquery dynamic second table = (%q, ok=%v, miss=%s, err=%v), want ok-del-sub", okInfo(resp), ok, miss, err)
		}
		m3 := mkTestMySQLQueryMock(t, "f4-del-bad", recDel, "ok-del-bad", base.Add(3*time.Second), nil, nil)
		mmBad := makeExactTestMySQLManager(t, "f4-bad", []*models.Mock{m3}, nil, []*models.Mock{m3}, winStart, winEnd, base.Add(time.Minute))
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveDelBad), mmBad, dctx); err != nil || ok {
			t.Fatalf("DELETE subquery different static table must stay refused: ok=%v err=%v", ok, err)
		}
	})

	t.Run("digitless_nanoid_table_name", func(t *testing.T) {
		recQ := "INSERT INTO tmp_AbCdEfGhIjKlMnOpQrStU (v) VALUES ('ok')"
		liveQ := "INSERT INTO tmp_ZyXwVuTsRqPoNmLkJiHgF (v) VALUES ('ok')"
		m := mkTestMySQLQueryMock(t, "f5-nanoid", recQ, "ok-f5", base.Add(time.Second), nil, nil)
		mm := makeExactTestMySQLManager(t, "f5", []*models.Mock{m}, nil, []*models.Mock{m}, winStart, winEnd, base.Add(time.Minute))
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveQ), mm, dctx); err != nil || !ok || okInfo(resp) != "ok-f5" {
			t.Fatalf("digit-less NanoID table = (%q, ok=%v, miss=%s, err=%v), want ok-f5", okInfo(resp), ok, miss, err)
		}
	})

	t.Run("over_limit_equal_quiet_drifted_notice_proven_diff_refused", func(t *testing.T) {
		type item struct {
			ID  string `json:"id"`
			Amt int    `json:"amt"`
		}
		recItems := make([]item, 66)
		liveEqItems := make([]item, 66)
		liveDriftItems := make([]item, 66)
		for i := 0; i < 66; i++ {
			recItems[i] = item{ID: fmt.Sprintf("550e8400-e29b-41d4-a716-%012d", i+1), Amt: i + 10}
			liveEqItems[i] = recItems[i]
			liveDriftItems[65-i] = item{ID: fmt.Sprintf("6ba7b810-9dad-41d1-80b4-%012d", i+101), Amt: i + 10}
		}
		recJSON, _ := json.Marshal(recItems)
		eqJSON, _ := json.Marshal(liveEqItems)
		driftJSON, _ := json.Marshal(liveDriftItems)

		stmt := "INSERT INTO batches (payload) VALUES (?)"
		edctx := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{1: stmt}}

		// (1) Equal over limit -> served WITHOUT notice.
		core1, logs1 := observer.New(zapcore.InfoLevel)
		mEq := mkReasonsExecMock(t, "f6-eq", stmt, "ok-eq", []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: string(recJSON)}}, base.Add(time.Second))
		mmEq := makeExactTestMySQLManager(t, "f6-eq", []*models.Mock{mEq}, nil, []*models.Mock{mEq}, winStart, winEnd, base.Add(time.Minute))
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.New(core1), liveExecReq(1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: string(eqJSON)}}), mmEq, edctx); err != nil || !ok || okInfo(resp) != "ok-eq" || logs1.Len() != 0 {
			t.Fatalf("equal over limit = (%q, ok=%v, miss=%s, err=%v, logs=%d), want ok-eq with 0 notices", okInfo(resp), ok, miss, err, logs1.Len())
		}

		// (2) 66 reordered objects with fresh UUIDs (over 64 limit) -> served WITH 1 notice naming limit.
		core2, logs2 := observer.New(zapcore.InfoLevel)
		mDr := mkReasonsExecMock(t, "f6-dr", stmt, "ok-dr", []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: string(recJSON)}}, base.Add(time.Second))
		mmDr := makeExactTestMySQLManager(t, "f6-dr", []*models.Mock{mDr}, nil, []*models.Mock{mDr}, winStart, winEnd, base.Add(time.Minute))
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.New(core2), liveExecReq(1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: string(driftJSON)}}), mmDr, edctx); err != nil || !ok || okInfo(resp) != "ok-dr" || logs2.Len() != 1 {
			t.Fatalf("66 reordered over limit = (%q, ok=%v, miss=%s, err=%v, logs=%d), want ok-dr with 1 notice", okInfo(resp), ok, miss, err, logs2.Len())
		}

		// (3) Proven different value before limit (e.g. second parameter "orders" vs "users") -> REFUSED.
		stmt2 := "INSERT INTO batches (kind, payload) VALUES (?, ?)"
		edctx2 := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{2: stmt2}}
		mBad := mkReasonsExecMock(t, "f6-bad", stmt2, "ok-bad", []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "orders"},
			{Type: uint16(mysql.FieldTypeString), Value: string(recJSON)},
		}, base.Add(time.Second))
		mmBad := makeExactTestMySQLManager(t, "f6-bad", []*models.Mock{mBad}, nil, []*models.Mock{mBad}, winStart, winEnd, base.Add(time.Minute))
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(2, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "users"},
			{Type: uint16(mysql.FieldTypeString), Value: string(driftJSON)},
		}), mmBad, edctx2); err != nil || ok {
			t.Fatalf("proven different value alongside over-limit field must stay refused: ok=%v err=%v", ok, err)
		}
	})

	t.Run("two_lost_statement_recordings_serve_in_recorded_order", func(t *testing.T) {
		stmt := "SELECT id FROM events WHERE k = ?"
		edctx := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{1: stmt}}
		params := []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(42)}}
		m1 := mkReasonsExecMock(t, "lost-1", "", "lost-ans-1", params, base.Add(1*time.Second))
		m2 := mkReasonsExecMock(t, "lost-2", "", "lost-ans-2", params, base.Add(2*time.Second))
		core, logs := observer.New(zapcore.InfoLevel)
		mm := makeExactTestMySQLManager(t, "f7-lost", []*models.Mock{m1, m2}, nil, []*models.Mock{m1, m2}, winStart, winEnd, base.Add(time.Minute))
		r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.New(core), liveExecReq(1, params), mm, edctx)
		if err1 != nil || !ok1 || okInfo(r1) != "lost-ans-1" || logs.Len() < 1 {
			t.Fatalf("2 lost-statement recordings = (%q, ok=%v, miss=%s, err=%v, logs=%d), want lost-ans-1 with notice",
				okInfo(r1), ok1, miss1, err1, logs.Len())
		}
	})

	t.Run("load_data_double_quoted_filename", func(t *testing.T) {
		recQ := `LOAD DATA LOCAL INFILE "/tmp/import_550e8400-e29b-41d4-a716-446655440001.csv" INTO TABLE stage`
		liveQ := `LOAD DATA LOCAL INFILE "/tmp/import_6ba7b810-9dad-41d1-80b4-00c04fd43002.csv" INTO TABLE stage`
		liveBadTable := `LOAD DATA LOCAL INFILE "/tmp/import_6ba7b810-9dad-41d1-80b4-00c04fd43002.csv" INTO TABLE other_stage`

		m := mkTestMySQLQueryMock(t, "f8-ld", recQ, "ok-f8", base.Add(time.Second), nil, nil)
		mm := makeExactTestMySQLManager(t, "f8", []*models.Mock{m}, nil, []*models.Mock{m}, winStart, winEnd, base.Add(time.Minute))
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveQ), mm, dctx); err != nil || !ok || okInfo(resp) != "ok-f8" {
			t.Fatalf("double-quoted LOAD DATA = (%q, ok=%v, miss=%s, err=%v), want ok-f8", okInfo(resp), ok, miss, err)
		}
		m2 := mkTestMySQLQueryMock(t, "f8-ld-bad", recQ, "ok-f8-bad", base.Add(time.Second), nil, nil)
		mm2 := makeExactTestMySQLManager(t, "f8-bad", []*models.Mock{m2}, nil, []*models.Mock{m2}, winStart, winEnd, base.Add(time.Minute))
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveBadTable), mm2, dctx); err != nil || ok {
			t.Fatalf("double-quoted LOAD DATA different table must stay refused: ok=%v err=%v", ok, err)
		}
	})

	t.Run("send_long_data_cut_chunk_never_refuses", func(t *testing.T) {
		mkSLD := func(name string, data []byte) *models.Mock {
			return roundTripMySQLMockYAML(t, &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.MySQL,
				Name:    name,
				Spec: models.MockSpec{
					Metadata: map[string]string{"type": "mocks", "connID": "c1"},
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(data) + 7)}, Type: "COM_STMT_SEND_LONG_DATA"},
							Message: &mysql.StmtSendLongDataPacket{
								StatementID: 1,
								ParameterID: 0,
								Data:        data,
							},
						},
					}},
					MySQLResponses:   []mysql.Response{},
					ReqTimestampMock: base.Add(time.Second),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			})
		}
		m := mkSLD("f9-sld", []byte("chunkAlpha"))
		core, logs := observer.New(zapcore.InfoLevel)
		mm := makeExactTestMySQLManager(t, "f9", []*models.Mock{m}, nil, []*models.Mock{m}, winStart, winEnd, base.Add(time.Minute))
		liveSLD := mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 17}, Type: "COM_STMT_SEND_LONG_DATA"},
				Message: &mysql.StmtSendLongDataPacket{
					StatementID: 1,
					ParameterID: 0,
					Data:        []byte("chunkBeta"),
				},
			},
		}
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.New(core), liveSLD, mm, dctx); err != nil || !ok || logs.Len() < 1 {
			t.Fatalf("COM_STMT_SEND_LONG_DATA cut chunk = (ok=%v, miss=%s, err=%v, logs=%d), want served with notice", ok, miss, err, logs.Len())
		}
	})
}

// TestRefusalsHaveAReason verifies across 20,000 generated MySQL
// requests (fixed seed) covering every protocol shape, mutated only at
// app-made or Unclear places -> zero refusals; then one value dynamicval calls
// Different -> refused.
func TestRefusalsHaveAReason(t *testing.T) {
	const totalGenerated = 20000
	rng := rand.New(rand.NewSource(20261225))
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	winStart := base.Add(-time.Minute)
	winEnd := base.Add(10 * time.Minute)
	ctx := context.Background()

	randUUID := func() string {
		return fmt.Sprintf("%08x-%04x-4%03x-8%03x-%012x",
			rng.Uint32(), rng.Uint32()&0xffff, rng.Uint32()&0xfff, rng.Uint32()&0xfff, rng.Uint64()&0xffffffffffff)
	}
	const nanoAlpha = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	randNano21 := func() string {
		b := make([]byte, 21)
		for i := range b {
			b[i] = nanoAlpha[rng.Intn(len(nanoAlpha))]
		}
		return string(b)
	}
	randDate := func() string {
		d := base.AddDate(0, 0, -rng.Intn(365))
		return d.Format("2006-01-02")
	}

	makePair := func(i int) (recReq *models.Mock, liveReq mysql.Request, dctx *wire.DecodeContext, badLive mysql.Request) {
		dctx = &wire.DecodeContext{Database: "shop"}
		shape := i % 10
		switch shape {
		case 0: // SELECT with UUID + date literal
			rq := fmt.Sprintf("SELECT id FROM orders WHERE req_id = '%s' AND created_day = '%s' AND status = 'open'", randUUID(), randDate())
			lq := fmt.Sprintf("SELECT id FROM orders WHERE req_id = '%s' AND created_day = '%s' AND status = 'open'", randUUID(), randDate())
			bq := fmt.Sprintf("SELECT id FROM orders WHERE req_id = '%s' AND created_day = '%s' AND status = 'closed'", randUUID(), randDate())
			return mkQueryMockRaw(fmt.Sprintf("r-%d", i), rq, base), liveQueryReq(lq), dctx, liveQueryReq(bq)
		case 1: // INSERT with fresh UUID + epoch ms
			rq := fmt.Sprintf("INSERT INTO events (id, ts, kind) VALUES ('%s', %d, 'created')", randUUID(), base.UnixMilli())
			lq := fmt.Sprintf("INSERT INTO events (id, ts, kind) VALUES ('%s', %d, 'created')", randUUID(), base.Add(time.Minute).UnixMilli())
			bq := fmt.Sprintf("INSERT INTO events (id, ts, kind) VALUES ('%s', %d, 'deleted')", randUUID(), base.Add(time.Minute).UnixMilli())
			return mkQueryMockRaw(fmt.Sprintf("r-%d", i), rq, base), liveQueryReq(lq), dctx, liveQueryReq(bq)
		case 2: // Swapped multi-row INSERT with fresh UUIDs
			rq := fmt.Sprintf("INSERT INTO items (id, tag) VALUES ('%s', 'alpha'), ('%s', 'beta')", randUUID(), randUUID())
			lq := fmt.Sprintf("INSERT INTO items (id, tag) VALUES ('%s', 'beta'), ('%s', 'alpha')", randUUID(), randUUID())
			bq := fmt.Sprintf("INSERT INTO items (id, tag) VALUES ('%s', 'beta'), ('%s', 'gamma')", randUUID(), randUUID())
			return mkQueryMockRaw(fmt.Sprintf("r-%d", i), rq, base), liveQueryReq(lq), dctx, liveQueryReq(bq)
		case 3: // SQL IN list reordered with fresh UUIDs
			rq := fmt.Sprintf("SELECT id FROM items WHERE id IN ('%s', '%s', '%s') AND active = 1", randUUID(), randUUID(), randUUID())
			lq := fmt.Sprintf("SELECT id FROM items WHERE id IN ('%s', '%s', '%s') AND active = 1", randUUID(), randUUID(), randUUID())
			bq := fmt.Sprintf("SELECT id FROM items WHERE id IN ('%s', '%s', '%s') AND active = 2", randUUID(), randUUID(), randUUID())
			return mkQueryMockRaw(fmt.Sprintf("r-%d", i), rq, base), liveQueryReq(lq), dctx, liveQueryReq(bq)
		case 4: // JSON object reordered keys + fresh UUID
			rq := fmt.Sprintf(`UPDATE docs SET body = '{"a":"%s","status":"ok"}' WHERE kind = 'doc'`, randUUID())
			lq := fmt.Sprintf(`UPDATE docs SET body = '{"status":"ok","a":"%s"}' WHERE kind = 'doc'`, randUUID())
			bq := fmt.Sprintf(`UPDATE docs SET body = '{"status":"fail","a":"%s"}' WHERE kind = 'doc'`, randUUID())
			return mkQueryMockRaw(fmt.Sprintf("r-%d", i), rq, base), liveQueryReq(lq), dctx, liveQueryReq(bq)
		case 5: // LOAD DATA single- and double-quoted date/UUID path
			quote := "'"
			if (i/10)%2 == 1 {
				quote = `"`
			}
			rq := fmt.Sprintf("LOAD DATA LOCAL INFILE %s/tmp/%s/batch_%s.csv%s INTO TABLE stage", quote, randDate(), randUUID(), quote)
			lq := fmt.Sprintf("LOAD DATA LOCAL INFILE %s/tmp/%s/batch_%s.csv%s INTO TABLE stage", quote, randDate(), randUUID(), quote)
			bq := fmt.Sprintf("LOAD DATA LOCAL INFILE %s/tmp/%s/batch_%s.csv%s INTO TABLE other_stage", quote, randDate(), randUUID(), quote)
			return mkQueryMockRaw(fmt.Sprintf("r-%d", i), rq, base), liveQueryReq(lq), dctx, liveQueryReq(bq)
		case 6: // Dynamic NanoID table name (including digit-less)
			rq := fmt.Sprintf("INSERT INTO tmp_%s (kind) VALUES ('sync')", randNano21())
			lq := fmt.Sprintf("INSERT INTO tmp_%s (kind) VALUES ('sync')", randNano21())
			bq := fmt.Sprintf("INSERT INTO tmp_%s (kind) VALUES ('drop')", randNano21())
			return mkQueryMockRaw(fmt.Sprintf("r-%d", i), rq, base), liveQueryReq(lq), dctx, liveQueryReq(bq)
		case 7: // INSERT...SELECT second dynamic table
			rq := fmt.Sprintf("INSERT INTO daily_report SELECT id FROM tmp_load_%s", strings.ReplaceAll(randUUID(), "-", "_"))
			lq := fmt.Sprintf("INSERT INTO daily_report SELECT id FROM tmp_load_%s", strings.ReplaceAll(randUUID(), "-", "_"))
			bq := "INSERT INTO daily_report SELECT id FROM static_other_table"
			return mkQueryMockRaw(fmt.Sprintf("r-%d", i), rq, base), liveQueryReq(lq), dctx, liveQueryReq(bq)
		case 8: // COM_STMT_EXECUTE with UUID + JSON param
			stmt := "INSERT INTO events (id, meta, kind) VALUES (?, ?, ?)"
			dctx.StmtIDToQuery = map[uint32]string{1: stmt}
			rp := []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: randUUID()},
				{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf(`{"req":"%s","ok":true}`, randUUID())},
				{Type: uint16(mysql.FieldTypeString), Value: "order"},
			}
			lp := []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: randUUID()},
				{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf(`{"ok":true,"req":"%s"}`, randUUID())},
				{Type: uint16(mysql.FieldTypeString), Value: "order"},
			}
			bp := []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: randUUID()},
				{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf(`{"ok":true,"req":"%s"}`, randUUID())},
				{Type: uint16(mysql.FieldTypeString), Value: "refund"},
			}
			return mkExecMockRaw(fmt.Sprintf("re-%d", i), stmt, rp, base), liveExecReq(1, lp), dctx, liveExecReq(1, bp)
		default: // COM_INIT_DB dynamic schema
			rInit := fmt.Sprintf("tenant_%s", randNano21())
			lInit := fmt.Sprintf("tenant_%s", randNano21())
			bInit := "static_other_db"
			mkInit := func(schema string) mysql.Request {
				return mysql.Request{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(schema) + 1)}, Type: "COM_INIT_DB"},
						Message: &mysql.InitDBPacket{Schema: schema},
					},
				}
			}
			m := &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.MySQL,
				Name:    fmt.Sprintf("ri-%d", i),
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "mocks", "connID": "c1"},
					MySQLRequests:    []mysql.Request{mkInit(rInit)},
					MySQLResponses:   []mysql.Response{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Header: &mysql.Header{}, Type: "OK"}, Message: &mysql.OKPacket{Info: "ok"}}, Payload: "ok"}},
					ReqTimestampMock: base,
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			}
			return m, mkInit(lInit), dctx, mkInit(bInit)
		}
	}

	// Batch 200 mocks per MockManager (100 batches * 200 = 20,000 requests) to keep
	// memory bounded and runtime fast while exercising the real proxy.MockManager.
	refused := 0
	const batchSize = 200
	for b := 0; b < totalGenerated; b += batchSize {
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return base.Add(time.Minute), true })
		for j := 0; j < batchSize; j++ {
			idx := b + j
			rec, live, dctx, _ := makePair(idx)
			mm.SetMocksWithWindow([]*models.Mock{rec}, nil, winStart, winEnd)
			mm.ServeExactTest(fmt.Sprintf("t-%d", idx), []*models.Mock{rec})
			if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), live, mm, dctx); err != nil || !ok {
				refused++
				if refused <= 5 {
					t.Errorf("request %d (shape %d) falsely refused: ok=%v err=%v miss=%s", idx, idx%10, ok, err, miss)
				}
			}
			// Every 100th request (200 checks across all 10 shapes): prove a real
			// dynamicval.Different value IS refused with a reason.
			if idx%100 < 10 {
				rec2, _, dctx2, bad2 := makePair(idx)
				mm.SetMocksWithWindow([]*models.Mock{rec2}, nil, winStart, winEnd)
				mm.ServeExactTest(fmt.Sprintf("tb-%d", idx), []*models.Mock{rec2})
				if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), bad2, mm, dctx2); err != nil || ok || miss == "" {
					t.Fatalf("bad request %d (shape %d) must be refused with reason: ok=%v err=%v miss=%q", idx, idx%10, ok, err, miss)
				}
			}
		}
		mm.Close()
	}
	if refused != 0 {
		t.Fatalf("TestRefusalsHaveAReason: %d/%d generated requests falsely refused, want 0", refused, totalGenerated)
	}
}

func mkQueryMockRaw(name, query string, recAt time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.MySQL,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks", "connID": "c1"},
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(query) + 1)}, Type: "COM_QUERY"},
					Message: &mysql.QueryPacket{Query: query},
				},
			}},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{}, Type: "OK"},
					Message: &mysql.OKPacket{AffectedRows: 1, Info: "ok"},
				},
				Payload: "ok",
			}},
			ReqTimestampMock: recAt,
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
	}
}

func mkExecMockRaw(name, stmtQuery string, params []mysql.Parameter, recAt time.Time) *models.Mock {
	execReq := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				StatementID:    1,
				ParameterCount: len(params),
				Parameters:     params,
			},
		},
	}
	if stmtQuery != "" {
		execReq.SetStoredQuery(stmtQuery)
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.MySQL,
		Name:    name,
		Spec: models.MockSpec{
			Metadata:      map[string]string{"type": "mocks", "connID": "c1"},
			MySQLRequests: []mysql.Request{execReq},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{}, Type: "OK"},
					Message: &mysql.OKPacket{AffectedRows: 1, Info: "ok"},
				},
				Payload: "ok",
			}},
			ReqTimestampMock: recAt,
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
	}
}
