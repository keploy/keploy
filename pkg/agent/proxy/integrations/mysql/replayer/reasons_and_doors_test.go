package replayer_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"runtime"
	"strings"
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
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func mkTestMySQLHandshakeMock(t *testing.T, name, connID, user, db string, recAt time.Time) *models.Mock {
	t.Helper()
	return roundTripMySQLMockYAML(t, &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.MySQL,
		Name:    name,
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "config", "connID": connID},
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 1}, Type: mysql.HandshakeResponse41},
					Message: &mysql.HandshakeResponse41Packet{
						CapabilityFlags: 0x000fa285,
						MaxPacketSize:   1 << 24,
						CharacterSet:    0x21,
						Username:        user,
						Database:        db,
						AuthPluginName:  "mysql_native_password",
					},
				},
			}},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 2}, Type: "OK"},
					Message: &mysql.OKPacket{Header: mysql.OK},
				},
			}},
			ReqTimestampMock: recAt,
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	})
}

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
		mm := makeExactTestMySQLManager(t, "door-read-seq", []*models.Mock{m1, m2}, nil, []*models.Mock{m1, m2}, winStart, winEnd, base.Add(time.Minute))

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
		mm := makeExactTestMySQLManager(t, "door-read-121", []*models.Mock{m1, m2}, nil, []*models.Mock{m1, m2}, winStart, winEnd, base.Add(time.Minute))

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
			mm := makeExactTestMySQLManager(t, fmt.Sprintf("door-read-conc-%d", iter), []*models.Mock{m1, m2}, nil, []*models.Mock{m1, m2}, winStart, winEnd, base.Add(time.Minute))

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
					connCtx := &wire.DecodeContext{Database: "shop"}
					resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(reqs[idx]), mm, connCtx)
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
		mm := makeExactTestMySQLManager(t, "door-write-seq", []*models.Mock{m1, m2}, nil, []*models.Mock{m1, m2}, winStart, winEnd, base.Add(time.Minute))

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
			cmm := makeExactTestMySQLManager(t, fmt.Sprintf("door-write-conc-%d", iter), []*models.Mock{cm1, cm2}, nil, []*models.Mock{cm1, cm2}, winStart, winEnd, base.Add(time.Minute))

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
					connCtx := &wire.DecodeContext{Database: "shop"}
					resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(reqs[idx]), cmm, connCtx)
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
		emm := makeExactTestMySQLManager(t, "door-exec-read", []*models.Mock{em1, em2}, nil, []*models.Mock{em1, em2}, winStart, winEnd, base.Add(time.Minute))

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
		wmm := makeExactTestMySQLManager(t, "door-exec-write", []*models.Mock{wm1, wm2}, nil, []*models.Mock{wm1, wm2}, winStart, winEnd, base.Add(time.Minute))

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
		mm := makeExactTestMySQLManager(t, "door-startup-unused", []*models.Mock{ownD2}, []*models.Mock{startupM}, []*models.Mock{ownD2}, winStart, winEnd, base.Add(time.Minute))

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

	t.Run("traced_exec_and_prepare_door_b_bind_stmt_id", func(t *testing.T) {
		// Traced COM_STMT_EXECUTE carrying a changing query attribute (traceparent):
		// Door (b) must still recognize the spent exact own recording and never steal d2.
		selStmt := "SELECT total FROM daily_stats WHERE day = ?"
		edctx := &wire.DecodeContext{
			Database:           "shop",
			StmtIDToQuery:      map[uint32]string{1: selStmt},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{1: {StatementID: 1, NumParams: 1}},
		}
		mkTraced := func(day, trace string) []mysql.Parameter {
			return []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: day},
				{Type: uint16(mysql.FieldTypeString), Name: "traceparent", Value: trace},
			}
		}
		mkTracedMock := func(name, payload string, params []mysql.Parameter, recAt time.Time) *models.Mock {
			m := mkReasonsExecMock(t, name, selStmt, payload, params, recAt)
			if ep, ok := m.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket); ok {
				ep.NewParamsBindFlag = 1
			}
			return m
		}
		liveTracedExec := func(params []mysql.Parameter) mysql.Request {
			r := liveExecReq(1, params)
			if ep, ok := r.Message.(*mysql.StmtExecutePacket); ok {
				ep.NewParamsBindFlag = 1
			}
			return r
		}
		tm1 := mkTracedMock("tr-d1", "tr-1", mkTraced("2026-12-01", "00-11111111111111111111111111111111-1111111111111111-01"), base.Add(1*time.Second))
		tm2 := mkTracedMock("tr-d2", "tr-2", mkTraced("2026-12-02", "00-22222222222222222222222222222222-2222222222222222-01"), base.Add(2*time.Second))
		tmm := makeExactTestMySQLManager(t, "door-traced-exec", []*models.Mock{tm1, tm2}, nil, []*models.Mock{tm1, tm2}, winStart, winEnd, base.Add(time.Minute))

		tr1, tok1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveTracedExec(mkTraced("2026-12-01", "00-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-aaaaaaaaaaaaaaaa-01")), tmm, edctx)
		tr2, tok2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveTracedExec(mkTraced("2026-12-01", "00-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb-bbbbbbbbbbbbbbbb-01")), tmm, edctx)
		tr3, tok3, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveTracedExec(mkTraced("2026-12-02", "00-cccccccccccccccccccccccccccccccc-cccccccccccccccc-01")), tmm, edctx)
		if !tok1 || okInfo(tr1) != "tr-1" || !tok2 || okInfo(tr2) != "tr-1" || !tok3 || okInfo(tr3) != "tr-2" {
			t.Fatalf("traced exec d1,d1,d2 = (%q/%v, %q/%v, %q/%v), want (tr-1, tr-1, tr-2)",
				okInfo(tr1), tok1, okInfo(tr2), tok2, okInfo(tr3), tok3)
		}

		// COM_STMT_PREPARE read Door (b): repeating PREPARE for tmp_d1 when tmp_d2 is
		// unused must return a freshly bound StmtPrepareOkPacket with a new NextStmtID
		// and populate StmtIDToQuery without stealing tmp_d2.
		pQ1 := "SELECT id FROM tmp_20261201 WHERE k = ?"
		pQ2 := "SELECT id FROM tmp_20261202 WHERE k = ?"
		mkPrepMock := func(name, q string, stmtID uint32, recAt time.Time) *models.Mock {
			return roundTripMySQLMockYAML(t, &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.MySQL,
				Name:    name,
				Spec: models.MockSpec{
					Metadata: map[string]string{"type": "mocks", "connID": "c1", "database": "shop"},
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(q) + 1)}, Type: "COM_STMT_PREPARE"},
							Message: &mysql.StmtPreparePacket{Query: q},
						},
					}},
					MySQLResponses: []mysql.Response{{
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Header: &mysql.Header{}, Type: "COM_STMT_PREPARE_OK"},
							Message: &mysql.StmtPrepareOkPacket{StatementID: stmtID, NumColumns: 1, NumParams: 1},
						},
					}},
					ReqTimestampMock: recAt,
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			})
		}
		livePrep := func(q string) mysql.Request {
			return mysql.Request{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(q) + 1)}, Type: "COM_STMT_PREPARE"},
					Message: &mysql.StmtPreparePacket{Query: q},
				},
			}
		}
		pm1 := mkPrepMock("prep-d1", pQ1, 10, base.Add(1*time.Second))
		pm2 := mkPrepMock("prep-d2", pQ2, 20, base.Add(2*time.Second))
		pmm := makeExactTestMySQLManager(t, "door-prep-read", []*models.Mock{pm1, pm2}, nil, []*models.Mock{pm1, pm2}, winStart, winEnd, base.Add(time.Minute))
		pdctx := &wire.DecodeContext{Database: "shop", NextStmtID: 100}

		pr1, pok1, _, perr1 := replayer.MatchForTest(ctx, zap.NewNop(), livePrep(pQ1), pmm, pdctx)
		pr2, pok2, _, perr2 := replayer.MatchForTest(ctx, zap.NewNop(), livePrep(pQ1), pmm, pdctx)
		pr3, pok3, _, perr3 := replayer.MatchForTest(ctx, zap.NewNop(), livePrep(pQ2), pmm, pdctx)
		if perr1 != nil || !pok1 || perr2 != nil || !pok2 || perr3 != nil || !pok3 {
			t.Fatalf("prepare d1,d1,d2 = (%v/%v, %v/%v, %v/%v), want all ok", pok1, perr1, pok2, perr2, pok3, perr3)
		}
		okP1, _ := pr1.Message.(*mysql.StmtPrepareOkPacket)
		okP2, _ := pr2.Message.(*mysql.StmtPrepareOkPacket)
		okP3, _ := pr3.Message.(*mysql.StmtPrepareOkPacket)
		if okP1 == nil || okP2 == nil || okP3 == nil || okP1.StatementID == okP2.StatementID || pdctx.StmtIDToQuery[okP2.StatementID] != pQ1 || pdctx.StmtIDToQuery[okP3.StatementID] != pQ2 {
			t.Fatalf("prepare Door (b) binding failed: ids=(%v,%v,%v) map=%v", okP1, okP2, okP3, pdctx.StmtIDToQuery)
		}
	})

	t.Run("repeated_write_app_made_or_order_served_unclear_refused", func(t *testing.T) {
		// Row 1: two inserts recorded at :01 and :02, both sent at :01 (app-made timestamp) -> 1, 2 with notice.
		ins1 := "INSERT INTO heartbeats (ts, svc) VALUES ('2026-12-24T10:00:01Z', 'api')"
		ins2 := "INSERT INTO heartbeats (ts, svc) VALUES ('2026-12-24T10:00:02Z', 'api')"
		hb1 := mkTestMySQLQueryMock(t, "hb-1", ins1, "hb-ans-1", base.Add(1*time.Second), nil, nil)
		hb2 := mkTestMySQLQueryMock(t, "hb-2", ins2, "hb-ans-2", base.Add(2*time.Second), nil, nil)
		core1, logs1 := observer.New(zapcore.InfoLevel)
		mm1 := makeExactTestMySQLManager(t, "wr-same-sec", []*models.Mock{hb1, hb2}, nil, []*models.Mock{hb1, hb2}, winStart, winEnd, base.Add(1*time.Second))
		r1, ok1, m1, e1 := replayer.MatchForTest(ctx, zap.New(core1), liveQueryReq(ins1), mm1, dctx)
		r2, ok2, m2, e2 := replayer.MatchForTest(ctx, zap.New(core1), liveQueryReq(ins1), mm1, dctx)
		if e1 != nil || !ok1 || okInfo(r1) != "hb-ans-1" || e2 != nil || !ok2 || okInfo(r2) != "hb-ans-2" || logs1.Len() != 1 {
			t.Fatalf("same-second write repeat = (%q/%v/%s, %q/%v/%s, logs=%d), want (hb-ans-1, hb-ans-2, logs=1)",
				okInfo(r1), ok1, m1, okInfo(r2), ok2, m2, logs1.Len())
		}

		// Row 2: recorded [1,2,3] and [3,2,1], called [1,2,3] twice -> 1, 2 with notice.
		ord1 := `INSERT INTO tags (items) VALUES ('[1,2,3]')`
		ord2 := `INSERT INTO tags (items) VALUES ('[3,2,1]')`
		om1 := mkTestMySQLQueryMock(t, "ord-1", ord1, "ord-ans-1", base.Add(1*time.Second), nil, nil)
		om2 := mkTestMySQLQueryMock(t, "ord-2", ord2, "ord-ans-2", base.Add(2*time.Second), nil, nil)
		core2, logs2 := observer.New(zapcore.InfoLevel)
		mm2 := makeExactTestMySQLManager(t, "wr-order", []*models.Mock{om1, om2}, nil, []*models.Mock{om1, om2}, winStart, winEnd, base.Add(time.Minute))
		or1, ook1, _, _ := replayer.MatchForTest(ctx, zap.New(core2), liveQueryReq(ord1), mm2, dctx)
		or2, ook2, _, _ := replayer.MatchForTest(ctx, zap.New(core2), liveQueryReq(ord1), mm2, dctx)
		if !ook1 || okInfo(or1) != "ord-ans-1" || !ook2 || okInfo(or2) != "ord-ans-2" || logs2.Len() != 1 {
			t.Fatalf("reordered list write repeat = (%q/%v, %q/%v, logs=%d), want (ord-ans-1, ord-ans-2, logs=1)",
				okInfo(or1), ook1, okInfo(or2), ook2, logs2.Len())
		}

		// Row 3: calendar dates d1, d2 (Unclear), called d1, d1, d2 -> 1, refused, 2.
		dm1 := mkTestMySQLQueryMock(t, "cal-d1", wD1, "cal-1", base.Add(1*time.Second), nil, nil)
		dm2 := mkTestMySQLQueryMock(t, "cal-d2", wD2, "cal-2", base.Add(2*time.Second), nil, nil)
		mm3 := makeExactTestMySQLManager(t, "wr-cal", []*models.Mock{dm1, dm2}, nil, []*models.Mock{dm1, dm2}, winStart, winEnd, base.Add(time.Minute))
		dr1, dok1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(wD1), mm3, dctx)
		_, dok2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(wD1), mm3, dctx)
		dr3, dok3, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(wD2), mm3, dctx)
		if !dok1 || okInfo(dr1) != "cal-1" || dok2 || !dok3 || okInfo(dr3) != "cal-2" {
			t.Fatalf("calendar date write repeat = (%q/%v, ok2=%v, %q/%v), want (cal-1/true, false, cal-2/true)",
				okInfo(dr1), dok1, dok2, okInfo(dr3), dok3)
		}

		// Row 4: write recorded once, sent twice -> 1, refused.
		s1 := mkTestMySQLQueryMock(t, "single-w", ins1, "single-1", base.Add(1*time.Second), nil, nil)
		mm4 := makeExactTestMySQLManager(t, "wr-once", []*models.Mock{s1}, nil, []*models.Mock{s1}, winStart, winEnd, base.Add(1*time.Second))
		sr1, sok1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(ins1), mm4, dctx)
		_, sok2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(ins1), mm4, dctx)
		if !sok1 || okInfo(sr1) != "single-1" || sok2 {
			t.Fatalf("single write sent twice = (%q/%v, ok2=%v), want (single-1/true, false)", okInfo(sr1), sok1, sok2)
		}
	})

	t.Run("secret_masked_login_startup_and_cross_test_reads_served", func(t *testing.T) {
		// Handshake mock with secret-masked Username + start-up read + cross-test read.
		hsMock := roundTripMySQLMockYAML(t, &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    "hs-masked",
			Noise:   []string{"^REDACTED_USER$"},
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "config", "connID": "c-mask"},
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 1}, Type: mysql.HandshakeResponse41},
						Message: &mysql.HandshakeResponse41Packet{
							CapabilityFlags: 0x000fa285,
							MaxPacketSize:   1 << 24,
							CharacterSet:    0x21,
							Username:        "REDACTED_USER",
							Database:        "shop",
							AuthPluginName:  "mysql_native_password",
						},
					},
				}},
				MySQLResponses: []mysql.Response{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 2}, Type: "OK"},
						Message: &mysql.OKPacket{Header: mysql.OK},
					},
				}},
				ReqTimestampMock: base.Add(-2 * time.Minute),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
		})
		startupQ := "SELECT cfg_val FROM app_settings WHERE k = 'theme'"
		crossQ := "SELECT price FROM catalog WHERE sku = 'SKU-99'"
		startupM := mkTestMySQLStartupQueryMock(t, "st-read-masked", startupQ, "dark", base.Add(-time.Minute))
		startupM.Spec.Metadata["connID"] = "c-mask"
		crossM := mkTestMySQLQueryMock(t, "cross-read-masked", crossQ, "499", base.Add(1*time.Second), nil, nil)
		crossM.Spec.Metadata["connID"] = "c-mask"
		crossM.Spec.Metadata["database"] = "shop"

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return base.Add(time.Minute), true })
		mm.SetMocksWithWindow([]*models.Mock{crossM}, []*models.Mock{hsMock, startupM}, winStart, winEnd)
		mm.SetColdCacheOwners(map[string]string{"cross-read-masked": "test-1"}, []string{"test-1", "test-other"}, nil, false)
		mm.ServeExactTest("test-other", nil)

		maskedDctx := &wire.DecodeContext{Database: "shop", Username: "real_app_user"}
		// 1. Start-up read with secret-masked login user on connection -> served.
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(startupQ), mm, maskedDctx); err != nil || !ok || okInfo(resp) != "dark" {
			t.Fatalf("startup read with secret-masked login = (%q, ok=%v, miss=%s, err=%v), want dark", okInfo(resp), ok, miss, err)
		}
		// 2. Cross-test read from another test whose recorded connection had secret-masked login user -> served.
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(crossQ), mm, maskedDctx); err != nil || !ok || okInfo(resp) != "499" {
			t.Fatalf("cross-test read with secret-masked login = (%q, ok=%v, miss=%s, err=%v), want 499", okInfo(resp), ok, miss, err)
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
		mm := makeExactTestMySQLManager(t, "cov-ins-q", []*models.Mock{m1}, nil, []*models.Mock{m1}, winStart, winEnd, base.Add(time.Minute))
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveSwapped), mm, dctx); err != nil || !ok || okInfo(resp) != "ok-rows" {
			t.Fatalf("swapped multi-row INSERT COM_QUERY = (%q, ok=%v, miss=%s, err=%v), want ok-rows", okInfo(resp), ok, miss, err)
		}
		m2 := mkTestMySQLQueryMock(t, "ins-rows-2", recQ, "ok-rows-2", base.Add(time.Second), nil, nil)
		mm2 := makeExactTestMySQLManager(t, "cov-ins-q-wrong", []*models.Mock{m2}, nil, []*models.Mock{m2}, winStart, winEnd, base.Add(time.Minute))
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveWrong), mm2, dctx); err != nil || ok {
			t.Fatalf("multi-row INSERT with wrong value must stay refused: ok=%v err=%v", ok, err)
		}

		// COM_QUERY with NULL and NOW() cells (e.g. Hibernate Set / ORM batch).
		recNullQ := "INSERT INTO items (k, name, note, ts) VALUES (1, 'pear', NULL, NOW()), (1, 'apple', NULL, NOW())"
		liveNullSwapped := "INSERT INTO items (k, name, note, ts) VALUES (1, 'apple', NULL, NOW()), (1, 'pear', NULL, NOW())"
		liveNullWrong := "INSERT INTO items (k, name, note, ts) VALUES (1, 'apple', NULL, NOW()), (1, 'cherry', NULL, NOW())"
		mn1 := mkTestMySQLQueryMock(t, "ins-null-rows", recNullQ, "ok-null-rows", base.Add(time.Second), nil, nil)
		mmn := makeExactTestMySQLManager(t, "cov-ins-null", []*models.Mock{mn1}, nil, []*models.Mock{mn1}, winStart, winEnd, base.Add(time.Minute))
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveNullSwapped), mmn, dctx); err != nil || !ok || okInfo(resp) != "ok-null-rows" {
			t.Fatalf("swapped multi-row INSERT with NULL/NOW() = (%q, ok=%v, miss=%s, err=%v), want ok-null-rows", okInfo(resp), ok, miss, err)
		}
		mn2 := mkTestMySQLQueryMock(t, "ins-null-wrong", recNullQ, "ok-null-wrong", base.Add(time.Second), nil, nil)
		mmn2 := makeExactTestMySQLManager(t, "cov-ins-null-wrong", []*models.Mock{mn2}, nil, []*models.Mock{mn2}, winStart, winEnd, base.Add(time.Minute))
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveNullWrong), mmn2, dctx); err != nil || ok {
			t.Fatalf("multi-row INSERT with NULL/NOW() wrong value must stay refused: ok=%v err=%v", ok, err)
		}

		// COM_STMT_EXECUTE swapped rows with fresh UUIDs + NOW()/NULL fixed cells.
		stmt := "INSERT INTO items (id, label, created_at, note) VALUES (?, ?, NOW(), NULL), (?, ?, NOW(), NULL)"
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
		emm := makeExactTestMySQLManager(t, "cov-ins-exec", []*models.Mock{em}, nil, []*models.Mock{em}, winStart, winEnd, base.Add(time.Minute))
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, liveParams), emm, edctx); err != nil || !ok || okInfo(resp) != "ok-ex-rows" {
			t.Fatalf("swapped multi-row INSERT EXECUTE with NOW()/NULL = (%q, ok=%v, miss=%s, err=%v), want ok-ex-rows", okInfo(resp), ok, miss, err)
		}

		// COM_STMT_EXECUTE swapped rows with function wrapping '?' + literal (UUID_TO_BIN(?, 1), COALESCE(?, 0)).
		fnStmt := "INSERT INTO items (id, label, created_at) VALUES (UUID_TO_BIN(?, 1), COALESCE(?, 'none'), NOW()), (UUID_TO_BIN(?, 1), COALESCE(?, 'none'), NOW())"
		fndctx := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{1: fnStmt}}
		fnm := mkReasonsExecMock(t, "ex-fn-rows", fnStmt, "ok-fn-rows", recParams, base.Add(time.Second))
		fnmm := makeExactTestMySQLManager(t, "cov-ins-fn", []*models.Mock{fnm}, nil, []*models.Mock{fnm}, winStart, winEnd, base.Add(time.Minute))
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, liveParams), fnmm, fndctx); err != nil || !ok || okInfo(resp) != "ok-fn-rows" {
			t.Fatalf("swapped multi-row INSERT EXECUTE with UUID_TO_BIN(?, 1)/COALESCE = (%q, ok=%v, miss=%s, err=%v), want ok-fn-rows", okInfo(resp), ok, miss, err)
		}
	})

	t.Run("second_table_subquery_and_insert_select", func(t *testing.T) {
		recIns := "INSERT INTO daily_report SELECT id FROM tmp_load_550e8400_e29b_41d4_a716_446655440001"
		liveIns := "INSERT INTO daily_report SELECT id FROM tmp_load_6ba7b810_9dad_41d1_80b4_00c04fd43002"
		recDel := "DELETE FROM orders WHERE id IN (SELECT id FROM tmp_ids_550e8400_e29b_41d4_a716_446655440001)"
		liveDel := "DELETE FROM orders WHERE id IN (SELECT id FROM tmp_ids_6ba7b810_9dad_41d1_80b4_00c04fd43002)"
		liveDelBad := "DELETE FROM orders WHERE id IN (SELECT id FROM other_static_table)"

		m1 := mkTestMySQLQueryMock(t, "tbl-ins", recIns, "ok-ins-sel", base.Add(time.Second), nil, nil)
		m2 := mkTestMySQLQueryMock(t, "tbl-del", recDel, "ok-del-sub", base.Add(2*time.Second), nil, nil)
		mm := makeExactTestMySQLManager(t, "cov-subtbl", []*models.Mock{m1, m2}, nil, []*models.Mock{m1, m2}, winStart, winEnd, base.Add(time.Minute))
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveIns), mm, dctx); err != nil || !ok || okInfo(resp) != "ok-ins-sel" {
			t.Fatalf("INSERT...SELECT dynamic second table = (%q, ok=%v, miss=%s, err=%v), want ok-ins-sel", okInfo(resp), ok, miss, err)
		}
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveDel), mm, dctx); err != nil || !ok || okInfo(resp) != "ok-del-sub" {
			t.Fatalf("DELETE subquery dynamic second table = (%q, ok=%v, miss=%s, err=%v), want ok-del-sub", okInfo(resp), ok, miss, err)
		}
		m3 := mkTestMySQLQueryMock(t, "tbl-del-bad", recDel, "ok-del-bad", base.Add(3*time.Second), nil, nil)
		mmBad := makeExactTestMySQLManager(t, "cov-subtbl-bad", []*models.Mock{m3}, nil, []*models.Mock{m3}, winStart, winEnd, base.Add(time.Minute))
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveDelBad), mmBad, dctx); err != nil || ok {
			t.Fatalf("DELETE subquery different static table must stay refused: ok=%v err=%v", ok, err)
		}

		// Comma-joined second dynamic table in UPDATE and DELETE (including table name "orders" containing "ORDER"),
		// plus UPDATE with a subquery referencing a dynamic table.
		recUpdComma := "UPDATE orders o, tmp_ids_550e8400_e29b_41d4_a716_446655440001 t SET o.state = 'done' WHERE o.id = t.id"
		liveUpdComma := "UPDATE orders o, tmp_ids_6ba7b810_9dad_41d1_80b4_00c04fd43002 t SET o.state = 'done' WHERE o.id = t.id"
		recDelComma := "DELETE o FROM orders o, tmp_ids_550e8400_e29b_41d4_a716_446655440001 t WHERE o.id = t.id"
		liveDelComma := "DELETE o FROM orders o, tmp_ids_6ba7b810_9dad_41d1_80b4_00c04fd43002 t WHERE o.id = t.id"
		recUpdSub := "UPDATE orders SET status = 'done' WHERE id IN (SELECT id FROM tmp_ids_550e8400_e29b_41d4_a716_446655440001)"
		liveUpdSub := "UPDATE orders SET status = 'done' WHERE id IN (SELECT id FROM tmp_ids_6ba7b810_9dad_41d1_80b4_00c04fd43002)"
		recStraight := "SELECT o.id FROM orders o STRAIGHT_JOIN tmp_ids_550e8400_e29b_41d4_a716_446655440001 t ON o.id = t.id"
		liveStraight := "SELECT o.id FROM orders o STRAIGHT_JOIN tmp_ids_6ba7b810_9dad_41d1_80b4_00c04fd43002 t ON o.id = t.id"
		mu := mkTestMySQLQueryMock(t, "tbl-upd-comma", recUpdComma, "ok-upd-comma", base.Add(4*time.Second), nil, nil)
		md := mkTestMySQLQueryMock(t, "tbl-del-comma", recDelComma, "ok-del-comma", base.Add(5*time.Second), nil, nil)
		ms := mkTestMySQLQueryMock(t, "tbl-upd-sub", recUpdSub, "ok-upd-sub", base.Add(6*time.Second), nil, nil)
		mj := mkTestMySQLQueryMock(t, "tbl-straight", recStraight, "ok-straight", base.Add(7*time.Second), nil, nil)
		mmComma := makeExactTestMySQLManager(t, "cov-comma", []*models.Mock{mu, md, ms, mj}, nil, []*models.Mock{mu, md, ms, mj}, winStart, winEnd, base.Add(time.Minute))
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveUpdComma), mmComma, dctx); err != nil || !ok || okInfo(resp) != "ok-upd-comma" {
			t.Fatalf("UPDATE comma-join dynamic table = (%q, ok=%v, miss=%s, err=%v), want ok-upd-comma", okInfo(resp), ok, miss, err)
		}
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveDelComma), mmComma, dctx); err != nil || !ok || okInfo(resp) != "ok-del-comma" {
			t.Fatalf("DELETE comma-join dynamic table = (%q, ok=%v, miss=%s, err=%v), want ok-del-comma", okInfo(resp), ok, miss, err)
		}
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveUpdSub), mmComma, dctx); err != nil || !ok || okInfo(resp) != "ok-upd-sub" {
			t.Fatalf("UPDATE subquery dynamic table = (%q, ok=%v, miss=%s, err=%v), want ok-upd-sub", okInfo(resp), ok, miss, err)
		}
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveStraight), mmComma, dctx); err != nil || !ok || okInfo(resp) != "ok-straight" {
			t.Fatalf("STRAIGHT_JOIN dynamic table = (%q, ok=%v, miss=%s, err=%v), want ok-straight", okInfo(resp), ok, miss, err)
		}
	})

	t.Run("digitless_nanoid_table_name", func(t *testing.T) {
		recQ := "INSERT INTO tmp_AbCdEfGhIjKlMnOpQrStU (v) VALUES ('ok')"
		liveQ := "INSERT INTO tmp_ZyXwVuTsRqPoNmLkJiHgF (v) VALUES ('ok')"
		m := mkTestMySQLQueryMock(t, "tbl-nanoid", recQ, "ok-nanoid", base.Add(time.Second), nil, nil)
		mm := makeExactTestMySQLManager(t, "cov-nanoid", []*models.Mock{m}, nil, []*models.Mock{m}, winStart, winEnd, base.Add(time.Minute))
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveQ), mm, dctx); err != nil || !ok || okInfo(resp) != "ok-nanoid" {
			t.Fatalf("digit-less NanoID table = (%q, ok=%v, miss=%s, err=%v), want ok-nanoid", okInfo(resp), ok, miss, err)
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
		mEq := mkReasonsExecMock(t, "lim-eq", stmt, "ok-eq", []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: string(recJSON)}}, base.Add(time.Second))
		mmEq := makeExactTestMySQLManager(t, "cov-lim-eq", []*models.Mock{mEq}, nil, []*models.Mock{mEq}, winStart, winEnd, base.Add(time.Minute))
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.New(core1), liveExecReq(1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: string(eqJSON)}}), mmEq, edctx); err != nil || !ok || okInfo(resp) != "ok-eq" || logs1.Len() != 0 {
			t.Fatalf("equal over limit = (%q, ok=%v, miss=%s, err=%v, logs=%d), want ok-eq with 0 notices", okInfo(resp), ok, miss, err, logs1.Len())
		}

		// (2) 66 reordered objects with fresh UUIDs (over 64 limit) -> served WITH 1 notice naming limit.
		core2, logs2 := observer.New(zapcore.InfoLevel)
		mDr := mkReasonsExecMock(t, "lim-dr", stmt, "ok-dr", []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: string(recJSON)}}, base.Add(time.Second))
		mmDr := makeExactTestMySQLManager(t, "cov-lim-dr", []*models.Mock{mDr}, nil, []*models.Mock{mDr}, winStart, winEnd, base.Add(time.Minute))
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.New(core2), liveExecReq(1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: string(driftJSON)}}), mmDr, edctx); err != nil || !ok || okInfo(resp) != "ok-dr" || logs2.Len() != 1 {
			t.Fatalf("66 reordered over limit = (%q, ok=%v, miss=%s, err=%v, logs=%d), want ok-dr with 1 notice", okInfo(resp), ok, miss, err, logs2.Len())
		}

		// (3) Proven different value before limit (e.g. second parameter "orders" vs "users") -> REFUSED.
		stmt2 := "INSERT INTO batches (kind, payload) VALUES (?, ?)"
		edctx2 := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{2: stmt2}}
		mBad := mkReasonsExecMock(t, "lim-bad", stmt2, "ok-bad", []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "orders"},
			{Type: uint16(mysql.FieldTypeString), Value: string(recJSON)},
		}, base.Add(time.Second))
		mmBad := makeExactTestMySQLManager(t, "cov-lim-bad", []*models.Mock{mBad}, nil, []*models.Mock{mBad}, winStart, winEnd, base.Add(time.Minute))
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
		mm := makeExactTestMySQLManager(t, "cov-lost", []*models.Mock{m1, m2}, nil, []*models.Mock{m1, m2}, winStart, winEnd, base.Add(time.Minute))
		r1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.New(core), liveExecReq(1, params), mm, edctx)
		if err1 != nil || !ok1 || okInfo(r1) != "lost-ans-1" || logs.Len() != 1 {
			t.Fatalf("2 lost-statement call 1 = (%q, ok=%v, miss=%s, err=%v, logs=%d), want lost-ans-1 with 1 notice",
				okInfo(r1), ok1, miss1, err1, logs.Len())
		}
		r2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.New(core), liveExecReq(1, params), mm, edctx)
		if err2 != nil || !ok2 || okInfo(r2) != "lost-ans-2" || logs.Len() != 1 {
			t.Fatalf("2 lost-statement call 2 = (%q, ok=%v, miss=%s, err=%v, logs=%d), want lost-ans-2 with 1 per-set notice",
				okInfo(r2), ok2, miss2, err2, logs.Len())
		}
	})

	t.Run("load_data_double_quoted_filename", func(t *testing.T) {
		recQ := `LOAD DATA LOCAL INFILE "/tmp/import_550e8400-e29b-41d4-a716-446655440001.csv" INTO TABLE stage`
		liveQ := `LOAD DATA LOCAL INFILE "/tmp/import_6ba7b810-9dad-41d1-80b4-00c04fd43002.csv" INTO TABLE stage`
		liveBadTable := `LOAD DATA LOCAL INFILE "/tmp/import_6ba7b810-9dad-41d1-80b4-00c04fd43002.csv" INTO TABLE other_stage`

		m := mkTestMySQLQueryMock(t, "ld-dq", recQ, "ok-ld", base.Add(time.Second), nil, nil)
		mm := makeExactTestMySQLManager(t, "cov-ld", []*models.Mock{m}, nil, []*models.Mock{m}, winStart, winEnd, base.Add(time.Minute))
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(liveQ), mm, dctx); err != nil || !ok || okInfo(resp) != "ok-ld" {
			t.Fatalf("double-quoted LOAD DATA = (%q, ok=%v, miss=%s, err=%v), want ok-ld", okInfo(resp), ok, miss, err)
		}
		m2 := mkTestMySQLQueryMock(t, "ld-dq-bad", recQ, "ok-ld-bad", base.Add(time.Second), nil, nil)
		mm2 := makeExactTestMySQLManager(t, "cov-ld-bad", []*models.Mock{m2}, nil, []*models.Mock{m2}, winStart, winEnd, base.Add(time.Minute))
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
		m := mkSLD("sld-chunk", []byte("chunkAlpha"))
		core, logs := observer.New(zapcore.InfoLevel)
		mm := makeExactTestMySQLManager(t, "cov-sld", []*models.Mock{m}, nil, []*models.Mock{m}, winStart, winEnd, base.Add(time.Minute))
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

	t.Run("no_early_parser_known_value_check_before_dynamicval", func(t *testing.T) {
		// 1. Seed a known comma-separated ID list in an earlier mock's ANSWER
		// so dynamicval's origin index marks it known; reordered numbers must
		// reach dynamicval (which serves them) instead of an early parser-side
		// known-value refusal.
		// 2. Also verify known-date / report-date queries are served cleanly.
		recListQ := "SELECT id FROM items WHERE ids = '1001,1002,1003' AND kind = 'batch'"
		liveListQ := "SELECT id FROM items WHERE ids = '1003,1001,1002' AND kind = 'batch'"
		recDateQ := "SELECT id FROM exports WHERE report_day = '2026-12-24' AND kind = 'daily'"
		liveDateQ := "SELECT id FROM exports WHERE report_day = '2027-01-02' AND kind = 'daily'"
		recRepQ := "SELECT id FROM exports WHERE tag = 'report-2026-12-24' AND kind = 'daily'"
		liveRepQ := "SELECT id FROM exports WHERE tag = 'report-2027-01-02' AND kind = 'daily'"

		knownSeed := mkTestMySQLQueryMock(t, "known-seed", "SELECT ids FROM seed WHERE id = 1", "1001,1002,1003", base.Add(-2*time.Second), nil, nil)
		mList := mkTestMySQLQueryMock(t, "exp-list", recListQ, "ok-list", base.Add(500*time.Millisecond), nil, nil)
		mDate := mkTestMySQLQueryMock(t, "exp-date", recDateQ, "ok-date", base.Add(time.Second), nil, nil)
		mRep := mkTestMySQLQueryMock(t, "exp-rep", recRepQ, "ok-rep", base.Add(2*time.Second), nil, nil)
		core, logs := observer.New(zapcore.InfoLevel)
		mm := makeExactTestMySQLManager(t, "cov-known-date", []*models.Mock{knownSeed, mList, mDate, mRep}, nil, []*models.Mock{knownSeed, mList, mDate, mRep}, winStart, winEnd, base.AddDate(0, 0, 9))

		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.New(core), liveQueryReq(liveListQ), mm, dctx); err != nil || !ok || okInfo(resp) != "ok-list" {
			t.Fatalf("known answer list reordered 1001,1002,1003 -> 1003,1001,1002 = (%q, ok=%v, miss=%s, err=%v), want ok-list", okInfo(resp), ok, miss, err)
		}
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.New(core), liveQueryReq(liveDateQ), mm, dctx); err != nil || !ok || okInfo(resp) != "ok-date" {
			t.Fatalf("known recorded date 2026-12-24 -> 2027-01-02 = (%q, ok=%v, miss=%s, err=%v), want ok-date", okInfo(resp), ok, miss, err)
		}
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.New(core), liveQueryReq(liveRepQ), mm, dctx); err != nil || !ok || okInfo(resp) != "ok-rep" {
			t.Fatalf("known recorded report-2026-12-24 -> report-2027-01-02 = (%q, ok=%v, miss=%s, err=%v, logs=%d), want ok-rep served", okInfo(resp), ok, miss, err, logs.Len())
		}
	})

	t.Run("point18_live_repeat_filed_under_live_values", func(t *testing.T) {
		dayD := base
		dayDm1 := base.AddDate(0, 0, -1)
		dayDp1 := base.AddDate(0, 0, 1)
		d0 := dayD.Format("2006-01-02")
		dm1 := dayDm1.Format("2006-01-02")
		dp1 := dayDp1.Format("2006-01-02")
		selExecSQL := "SELECT total FROM daily_sales WHERE day = ?"
		insExecSQL := "INSERT INTO daily_log (day, note) VALUES (?, 'ok')"
		p18Ctx := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{1: selExecSQL, 2: insExecSQL}}

		// 1. Read (COM_QUERY + COM_STMT_EXECUTE): recorded [D->1, D-1->2], called [D+1, D] on D+1 -> 1, 2;
		// then repeating D+1 gets 1 and repeating D gets 2 (filed under live values).
		rq1 := mkTestMySQLQueryMock(t, "p18-rq-1", fmt.Sprintf("SELECT total FROM daily_sales WHERE day = '%s'", d0), "ans-1", dayD.Add(time.Second), nil, nil)
		rq2 := mkTestMySQLQueryMock(t, "p18-rq-2", fmt.Sprintf("SELECT total FROM daily_sales WHERE day = '%s'", dm1), "ans-2", dayD.Add(2*time.Second), nil, nil)
		mmRQ := makeExactTestMySQLManager(t, "p18-read-q", []*models.Mock{rq1, rq2}, nil, []*models.Mock{rq1, rq2}, winStart, winEnd, dayDp1)
		got1, ok1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(fmt.Sprintf("SELECT total FROM daily_sales WHERE day = '%s'", dp1)), mmRQ, p18Ctx)
		got2, ok2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(fmt.Sprintf("SELECT total FROM daily_sales WHERE day = '%s'", d0)), mmRQ, p18Ctx)
		got3, ok3, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(fmt.Sprintf("SELECT total FROM daily_sales WHERE day = '%s'", dp1)), mmRQ, p18Ctx)
		got4, ok4, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(fmt.Sprintf("SELECT total FROM daily_sales WHERE day = '%s'", d0)), mmRQ, p18Ctx)
		if !ok1 || okInfo(got1) != "ans-1" || !ok2 || okInfo(got2) != "ans-2" || !ok3 || okInfo(got3) != "ans-1" || !ok4 || okInfo(got4) != "ans-2" {
			t.Fatalf("point18 read query [D+1,D,D+1,D] = (%q/%v, %q/%v, %q/%v, %q/%v), want (ans-1, ans-2, ans-1, ans-2)",
				okInfo(got1), ok1, okInfo(got2), ok2, okInfo(got3), ok3, okInfo(got4), ok4)
		}

		re1 := mkTestMySQLExecMock(t, "p18-re-1", selExecSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: d0}}, "eans-1", dayD.Add(time.Second), nil)
		re2 := mkTestMySQLExecMock(t, "p18-re-2", selExecSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: dm1}}, "eans-2", dayD.Add(2*time.Second), nil)
		mmRE := makeExactTestMySQLManager(t, "p18-read-e", []*models.Mock{re1, re2}, nil, []*models.Mock{re1, re2}, winStart, winEnd, dayDp1)
		eg1, eok1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: dp1}}), mmRE, p18Ctx)
		eg2, eok2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: d0}}), mmRE, p18Ctx)
		eg3, eok3, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: dp1}}), mmRE, p18Ctx)
		eg4, eok4, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: d0}}), mmRE, p18Ctx)
		if !eok1 || okInfo(eg1) != "eans-1" || !eok2 || okInfo(eg2) != "eans-2" || !eok3 || okInfo(eg3) != "eans-1" || !eok4 || okInfo(eg4) != "eans-2" {
			t.Fatalf("point18 read exec [D+1,D,D+1,D] = (%q/%v, %q/%v, %q/%v, %q/%v), want (eans-1, eans-2, eans-1, eans-2)",
				okInfo(eg1), eok1, okInfo(eg2), eok2, okInfo(eg3), eok3, okInfo(eg4), eok4)
		}

		// 2. Write (COM_QUERY + COM_STMT_EXECUTE): recorded [D->1, D-1->2], called [D+1, D] on D+1 -> 1, 2;
		// then repeating D+1 or D is refused (real live repeat write).
		wq1 := mkTestMySQLQueryMock(t, "p18-wq-1", fmt.Sprintf("INSERT INTO daily_log (day, note) VALUES ('%s', 'ok')", d0), "wans-1", dayD.Add(time.Second), nil, nil)
		wq2 := mkTestMySQLQueryMock(t, "p18-wq-2", fmt.Sprintf("INSERT INTO daily_log (day, note) VALUES ('%s', 'ok')", dm1), "wans-2", dayD.Add(2*time.Second), nil, nil)
		mmWQ := makeExactTestMySQLManager(t, "p18-write-q", []*models.Mock{wq1, wq2}, nil, []*models.Mock{wq1, wq2}, winStart, winEnd, dayDp1)
		wg1, wok1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(fmt.Sprintf("INSERT INTO daily_log (day, note) VALUES ('%s', 'ok')", dp1)), mmWQ, p18Ctx)
		wg2, wok2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(fmt.Sprintf("INSERT INTO daily_log (day, note) VALUES ('%s', 'ok')", d0)), mmWQ, p18Ctx)
		_, wok3, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(fmt.Sprintf("INSERT INTO daily_log (day, note) VALUES ('%s', 'ok')", dp1)), mmWQ, p18Ctx)
		if !wok1 || okInfo(wg1) != "wans-1" || !wok2 || okInfo(wg2) != "wans-2" || wok3 {
			t.Fatalf("point18 write query [D+1,D,D+1] = (%q/%v, %q/%v, ok3=%v), want (wans-1, wans-2, false)",
				okInfo(wg1), wok1, okInfo(wg2), wok2, wok3)
		}

		we1 := mkTestMySQLExecMock(t, "p18-we-1", insExecSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: d0}}, "weans-1", dayD.Add(time.Second), nil)
		we2 := mkTestMySQLExecMock(t, "p18-we-2", insExecSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: dm1}}, "weans-2", dayD.Add(2*time.Second), nil)
		mmWE := makeExactTestMySQLManager(t, "p18-write-e", []*models.Mock{we1, we2}, nil, []*models.Mock{we1, we2}, winStart, winEnd, dayDp1)
		weg1, weok1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(2, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: dp1}}), mmWE, p18Ctx)
		weg2, weok2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(2, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: d0}}), mmWE, p18Ctx)
		_, weok3, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveExecReq(2, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: d0}}), mmWE, p18Ctx)
		if !weok1 || okInfo(weg1) != "weans-1" || !weok2 || okInfo(weg2) != "weans-2" || weok3 {
			t.Fatalf("point18 write exec [D+1,D,D] = (%q/%v, %q/%v, ok3=%v), want (weans-1, weans-2, false)",
				okInfo(weg1), weok1, okInfo(weg2), weok2, weok3)
		}

		// 3. Look-alike taking own D does NOT hide equal start-up copy for live D (Door c).
		su := mkTestMySQLStartupQueryMock(t, "p18-startup-d", fmt.Sprintf("SELECT total FROM daily_sales WHERE day = '%s'", d0), "startup-d", dayD.Add(-5*time.Minute))
		so1 := mkTestMySQLQueryMock(t, "p18-own-d", fmt.Sprintf("SELECT total FROM daily_sales WHERE day = '%s'", d0), "own-1", dayD.Add(time.Second), nil, nil)
		so2 := mkTestMySQLQueryMock(t, "p18-own-dm1", fmt.Sprintf("SELECT total FROM daily_sales WHERE day = '%s'", dm1), "own-2", dayD.Add(2*time.Second), nil, nil)
		mmSU := makeExactTestMySQLManager(t, "p18-startup-door-c", []*models.Mock{so1, so2}, []*models.Mock{su}, []*models.Mock{so1, so2}, winStart, winEnd, dayDp1)
		sg1, sok1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(fmt.Sprintf("SELECT total FROM daily_sales WHERE day = '%s'", dp1)), mmSU, p18Ctx)
		sg2, sok2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(fmt.Sprintf("SELECT total FROM daily_sales WHERE day = '%s'", d0)), mmSU, p18Ctx)
		if !sok1 || okInfo(sg1) != "own-1" || !sok2 || okInfo(sg2) != "startup-d" {
			t.Fatalf("point18 look-alike spent own D -> live D door(c) = (%q/%v, %q/%v), want (own-1, startup-d)",
				okInfo(sg1), sok1, okInfo(sg2), sok2)
		}

		// 4. Restage (WhenRestaged) clears live-answered state even under the same test name.
		rst1 := mkTestMySQLQueryMock(t, "p18-rst-1", fmt.Sprintf("INSERT INTO daily_log (day, note) VALUES ('%s', 'ok')", d0), "rst-1", dayD.Add(time.Second), nil, nil)
		mmRst := makeExactTestMySQLManager(t, "p18-restage", []*models.Mock{rst1}, nil, []*models.Mock{rst1}, winStart, winEnd, dayDp1)
		if r1, ok, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(fmt.Sprintf("INSERT INTO daily_log (day, note) VALUES ('%s', 'ok')", dp1)), mmRst, p18Ctx); !ok || okInfo(r1) != "rst-1" {
			t.Fatalf("pre-restage write failed: %q/%v", okInfo(r1), ok)
		}
		rst2 := mkTestMySQLQueryMock(t, "p18-rst-2", fmt.Sprintf("INSERT INTO daily_log (day, note) VALUES ('%s', 'ok')", d0), "rst-2", dayD.Add(2*time.Second), nil, nil)
		mmRst.SetMocksWithWindow([]*models.Mock{rst2}, nil, winStart, winEnd)
		mmRst.ServeExactTest("p18-restage", []*models.Mock{rst2})
		if r2, ok, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(fmt.Sprintf("INSERT INTO daily_log (day, note) VALUES ('%s', 'ok')", dp1)), mmRst, p18Ctx); !ok || okInfo(r2) != "rst-2" {
			t.Fatalf("post-restage write same live value = (%q/%v), want (rst-2, true)", okInfo(r2), ok)
		}
	})

	t.Run("point18_twice_recorded_drifted_call_serves_both_then_repeats", func(t *testing.T) {
		// Recorded x, x -> (1, 2); replayed y, y, y:
		//   Reads  -> 1, 2, 2 (both app-made UUID and Unclear date, query & EXECUTE).
		//   Writes -> 1, 2, REFUSED (both app-made UUID and Unclear date, query & EXECUTE).
		recUUID := "550e8400-e29b-41d4-a716-446655440001"
		liveUUID := "6ba7b810-9dad-41d1-80b4-00c04fd430c8"
		recDay := base.AddDate(0, 0, -1).Format("2006-01-02")
		liveDay := base.Format("2006-01-02")
		dayDp1 := base.AddDate(0, 0, 1)

		selUUIDSQL := "SELECT state FROM orders WHERE id = ?"
		updDaySQL := "UPDATE daily_stats SET hits = hits + 1 WHERE day = ?"
		selDaySQL := "SELECT hits FROM daily_stats WHERE day = ?"
		insUUIDSQL := "INSERT INTO audit_events (id, kind) VALUES (?, 'created')"
		pCtx := &wire.DecodeContext{
			Database: "shop",
			StmtIDToQuery: map[uint32]string{
				1: selUUIDSQL,
				2: updDaySQL,
				3: selDaySQL,
				4: insUUIDSQL,
			},
		}

		// 1. Query read with app-made UUID (Spring Data JPA read-insert-read): 1, 2, 2.
		qr1 := mkTestMySQLQueryMock(t, "twice-qr-1", fmt.Sprintf("SELECT state FROM orders WHERE id = '%s'", recUUID), "not-found", base.Add(time.Second), nil, nil)
		qr2 := mkTestMySQLQueryMock(t, "twice-qr-2", fmt.Sprintf("SELECT state FROM orders WHERE id = '%s'", recUUID), "found-row", base.Add(2*time.Second), nil, nil)
		mmQR := makeExactTestMySQLManager(t, "twice-qr", []*models.Mock{qr1, qr2}, nil, []*models.Mock{qr1, qr2}, winStart, winEnd, base.Add(time.Minute))
		liveQR := liveQueryReq(fmt.Sprintf("SELECT state FROM orders WHERE id = '%s'", liveUUID))
		a1, ok1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQR, mmQR, pCtx)
		a2, ok2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQR, mmQR, pCtx)
		a3, ok3, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQR, mmQR, pCtx)
		if !ok1 || okInfo(a1) != "not-found" || !ok2 || okInfo(a2) != "found-row" || !ok3 || okInfo(a3) != "found-row" {
			t.Fatalf("twice query read UUID [y,y,y] = (%q/%v, %q/%v, %q/%v), want (not-found, found-row, found-row)",
				okInfo(a1), ok1, okInfo(a2), ok2, okInfo(a3), ok3)
		}

		// 2. Query write with Unclear date (UPDATE daily_stats twice, replayed a day later): 1, 2, REFUSED.
		qw1 := mkTestMySQLQueryMock(t, "twice-qw-1", fmt.Sprintf("UPDATE daily_stats SET hits = hits + 1 WHERE day = '%s'", recDay), "upd-1", base.Add(time.Second), nil, nil)
		qw2 := mkTestMySQLQueryMock(t, "twice-qw-2", fmt.Sprintf("UPDATE daily_stats SET hits = hits + 1 WHERE day = '%s'", recDay), "upd-2", base.Add(2*time.Second), nil, nil)
		mmQW := makeExactTestMySQLManager(t, "twice-qw", []*models.Mock{qw1, qw2}, nil, []*models.Mock{qw1, qw2}, winStart, winEnd, dayDp1)
		liveQW := liveQueryReq(fmt.Sprintf("UPDATE daily_stats SET hits = hits + 1 WHERE day = '%s'", liveDay))
		w1, wok1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQW, mmQW, pCtx)
		w2, wok2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQW, mmQW, pCtx)
		_, wok3, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQW, mmQW, pCtx)
		if !wok1 || okInfo(w1) != "upd-1" || !wok2 || okInfo(w2) != "upd-2" || wok3 {
			t.Fatalf("twice query write Unclear date [y,y,y] = (%q/%v, %q/%v, ok3=%v), want (upd-1, upd-2, false)",
				okInfo(w1), wok1, okInfo(w2), wok2, wok3)
		}

		// 3. EXECUTE read with app-made UUID AND Unclear date: 1, 2, 2.
		er1 := mkTestMySQLExecMock(t, "twice-er-1", selUUIDSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: recUUID}}, "er-1", base.Add(time.Second), nil)
		er2 := mkTestMySQLExecMock(t, "twice-er-2", selUUIDSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: recUUID}}, "er-2", base.Add(2*time.Second), nil)
		mmER := makeExactTestMySQLManager(t, "twice-er", []*models.Mock{er1, er2}, nil, []*models.Mock{er1, er2}, winStart, winEnd, base.Add(time.Minute))
		liveER := liveExecReq(1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: liveUUID}})
		ea1, eok1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveER, mmER, pCtx)
		ea2, eok2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveER, mmER, pCtx)
		ea3, eok3, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveER, mmER, pCtx)
		if !eok1 || okInfo(ea1) != "er-1" || !eok2 || okInfo(ea2) != "er-2" || !eok3 || okInfo(ea3) != "er-2" {
			t.Fatalf("twice exec read UUID [y,y,y] = (%q/%v, %q/%v, %q/%v), want (er-1, er-2, er-2)",
				okInfo(ea1), eok1, okInfo(ea2), eok2, okInfo(ea3), eok3)
		}

		ed1 := mkTestMySQLExecMock(t, "twice-ed-1", selDaySQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: recDay}}, "ed-1", base.Add(time.Second), nil)
		ed2 := mkTestMySQLExecMock(t, "twice-ed-2", selDaySQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: recDay}}, "ed-2", base.Add(2*time.Second), nil)
		mmED := makeExactTestMySQLManager(t, "twice-ed", []*models.Mock{ed1, ed2}, nil, []*models.Mock{ed1, ed2}, winStart, winEnd, dayDp1)
		liveED := liveExecReq(3, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: liveDay}})
		da1, dok1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveED, mmED, pCtx)
		da2, dok2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveED, mmED, pCtx)
		da3, dok3, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveED, mmED, pCtx)
		if !dok1 || okInfo(da1) != "ed-1" || !dok2 || okInfo(da2) != "ed-2" || !dok3 || okInfo(da3) != "ed-2" {
			t.Fatalf("twice exec read Unclear date [y,y,y] = (%q/%v, %q/%v, %q/%v), want (ed-1, ed-2, ed-2)",
				okInfo(da1), dok1, okInfo(da2), dok2, okInfo(da3), dok3)
		}

		// 4. EXECUTE write with Unclear date AND app-made UUID: 1, 2, REFUSED.
		ew1 := mkTestMySQLExecMock(t, "twice-ew-1", updDaySQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: recDay}}, "ew-1", base.Add(time.Second), nil)
		ew2 := mkTestMySQLExecMock(t, "twice-ew-2", updDaySQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: recDay}}, "ew-2", base.Add(2*time.Second), nil)
		mmEW := makeExactTestMySQLManager(t, "twice-ew", []*models.Mock{ew1, ew2}, nil, []*models.Mock{ew1, ew2}, winStart, winEnd, dayDp1)
		liveEW := liveExecReq(2, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: liveDay}})
		ewr1, ewok1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveEW, mmEW, pCtx)
		ewr2, ewok2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveEW, mmEW, pCtx)
		_, ewok3, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveEW, mmEW, pCtx)
		if !ewok1 || okInfo(ewr1) != "ew-1" || !ewok2 || okInfo(ewr2) != "ew-2" || ewok3 {
			t.Fatalf("twice exec write Unclear date [y,y,y] = (%q/%v, %q/%v, ok3=%v), want (ew-1, ew-2, false)",
				okInfo(ewr1), ewok1, okInfo(ewr2), ewok2, ewok3)
		}

		eu1 := mkTestMySQLExecMock(t, "twice-eu-1", insUUIDSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: recUUID}}, "eu-1", base.Add(time.Second), nil)
		eu2 := mkTestMySQLExecMock(t, "twice-eu-2", insUUIDSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: recUUID}}, "eu-2", base.Add(2*time.Second), nil)
		mmEU := makeExactTestMySQLManager(t, "twice-eu", []*models.Mock{eu1, eu2}, nil, []*models.Mock{eu1, eu2}, winStart, winEnd, base.Add(time.Minute))
		liveEU := liveExecReq(4, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: liveUUID}})
		eur1, euok1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveEU, mmEU, pCtx)
		eur2, euok2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveEU, mmEU, pCtx)
		_, euok3, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveEU, mmEU, pCtx)
		if !euok1 || okInfo(eur1) != "eu-1" || !euok2 || okInfo(eur2) != "eu-2" || euok3 {
			t.Fatalf("twice exec write UUID [y,y,y] = (%q/%v, %q/%v, ok3=%v), want (eu-1, eu-2, false)",
				okInfo(eur1), euok1, okInfo(eur2), euok2, euok3)
		}
	})

	t.Run("point20_six_rows_a_through_f_real_entry", func(t *testing.T) {
		// Point 20 rows (a)-(f), read AND write, through MatchForTest + real MockManager.
		u := "550e8400-e29b-41d4-a716-446655440010"
		w := "550e8400-e29b-41d4-a716-446655440020"
		v := "6ba7b810-9dad-41d1-80b4-00c04fd43010"
		x := "6ba7b810-9dad-41d1-80b4-00c04fd43020"

		// (a) recorded u,u,u = 1,2,3; live v,v,v = 1,2,3, 4th read = 3, 4th write = REFUSED (query & EXECUTE).
		qa1 := mkTestMySQLQueryMock(t, "p20a-r1", fmt.Sprintf("SELECT status FROM jobs WHERE id = '%s'", u), "pending-1", base.Add(1*time.Second), nil, nil)
		qa2 := mkTestMySQLQueryMock(t, "p20a-r2", fmt.Sprintf("SELECT status FROM jobs WHERE id = '%s'", u), "pending-2", base.Add(2*time.Second), nil, nil)
		qa3 := mkTestMySQLQueryMock(t, "p20a-r3", fmt.Sprintf("SELECT status FROM jobs WHERE id = '%s'", u), "done-3", base.Add(3*time.Second), nil, nil)
		mmA := makeExactTestMySQLManager(t, "p20-a-read", []*models.Mock{qa1, qa2, qa3}, nil, []*models.Mock{qa1, qa2, qa3}, winStart, winEnd, base.Add(time.Minute))
		liveVA := liveQueryReq(fmt.Sprintf("SELECT status FROM jobs WHERE id = '%s'", v))
		for i, want := range []string{"pending-1", "pending-2", "done-3", "done-3"} {
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveVA, mmA, dctx)
			if err != nil || !ok || okInfo(r) != want {
				t.Fatalf("row (a) query read call %d = (%q, ok=%v, miss=%s, err=%v), want %q", i+1, okInfo(r), ok, miss, err, want)
			}
		}
		execJobSQL := "SELECT status FROM jobs WHERE id = ?"
		execJobCtx := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{1: execJobSQL, 2: "INSERT INTO job_ticks (job_id, step) VALUES (?, 1)"}}
		ea1 := mkTestMySQLExecMock(t, "p20a-er1", execJobSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: u}}, "ep-1", base.Add(1*time.Second), nil)
		ea2 := mkTestMySQLExecMock(t, "p20a-er2", execJobSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: u}}, "ep-2", base.Add(2*time.Second), nil)
		ea3 := mkTestMySQLExecMock(t, "p20a-er3", execJobSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: u}}, "ep-3", base.Add(3*time.Second), nil)
		mmAE := makeExactTestMySQLManager(t, "p20-a-exec-read", []*models.Mock{ea1, ea2, ea3}, nil, []*models.Mock{ea1, ea2, ea3}, winStart, winEnd, base.Add(time.Minute))
		liveVAE := liveExecReq(1, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: v}})
		for i, want := range []string{"ep-1", "ep-2", "ep-3", "ep-3"} {
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveVAE, mmAE, execJobCtx)
			if err != nil || !ok || okInfo(r) != want {
				t.Fatalf("row (a) exec read call %d = (%q, ok=%v, miss=%s, err=%v), want %q", i+1, okInfo(r), ok, miss, err, want)
			}
		}
		wa1 := mkTestMySQLQueryMock(t, "p20a-w1", fmt.Sprintf("INSERT INTO job_ticks (job_id, step) VALUES ('%s', 1)", u), "w-1", base.Add(1*time.Second), nil, nil)
		wa2 := mkTestMySQLQueryMock(t, "p20a-w2", fmt.Sprintf("INSERT INTO job_ticks (job_id, step) VALUES ('%s', 1)", u), "w-2", base.Add(2*time.Second), nil, nil)
		wa3 := mkTestMySQLQueryMock(t, "p20a-w3", fmt.Sprintf("INSERT INTO job_ticks (job_id, step) VALUES ('%s', 1)", u), "w-3", base.Add(3*time.Second), nil, nil)
		mmAW := makeExactTestMySQLManager(t, "p20-a-write", []*models.Mock{wa1, wa2, wa3}, nil, []*models.Mock{wa1, wa2, wa3}, winStart, winEnd, base.Add(time.Minute))
		liveVAW := liveQueryReq(fmt.Sprintf("INSERT INTO job_ticks (job_id, step) VALUES ('%s', 1)", v))
		for i, want := range []string{"w-1", "w-2", "w-3"} {
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveVAW, mmAW, dctx)
			if err != nil || !ok || okInfo(r) != want {
				t.Fatalf("row (a) write call %d = (%q, ok=%v, miss=%s, err=%v), want %q", i+1, okInfo(r), ok, miss, err, want)
			}
		}
		if _, ok4, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveVAW, mmAW, dctx); ok4 {
			t.Fatal("row (a) query 4th write must be refused")
		}
		execTickSQL := "INSERT INTO job_ticks (job_id, step) VALUES (?, 1)"
		ewa1 := mkTestMySQLExecMock(t, "p20a-ew1", execTickSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: u}}, "ew-1", base.Add(1*time.Second), nil)
		ewa2 := mkTestMySQLExecMock(t, "p20a-ew2", execTickSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: u}}, "ew-2", base.Add(2*time.Second), nil)
		ewa3 := mkTestMySQLExecMock(t, "p20a-ew3", execTickSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: u}}, "ew-3", base.Add(3*time.Second), nil)
		mmAEW := makeExactTestMySQLManager(t, "p20-a-exec-write", []*models.Mock{ewa1, ewa2, ewa3}, nil, []*models.Mock{ewa1, ewa2, ewa3}, winStart, winEnd, base.Add(time.Minute))
		liveVAEW := liveExecReq(2, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: v}})
		for i, want := range []string{"ew-1", "ew-2", "ew-3"} {
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveVAEW, mmAEW, execJobCtx)
			if err != nil || !ok || okInfo(r) != want {
				t.Fatalf("row (a) exec write call %d = (%q, ok=%v, miss=%s, err=%v), want %q", i+1, okInfo(r), ok, miss, err, want)
			}
		}
		if _, ok4, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveVAEW, mmAEW, execJobCtx); ok4 {
			t.Fatal("row (a) exec 4th write must be refused")
		}

		// Mixed databaseUnknown=true + database=shop recordings (pooled conn + new conn):
		// Per Points 21b/21e, Unknown is not a second value and keeps recorded order
		// alongside same known (matching the released version): [unknown, shop, shop] -> 1, 2, 3, 3;
		// dated write [unknown, shop] -> 1, 2, REFUSED.
		unkMeta := map[string]string{"databaseUnknown": "true"}
		shopMeta := map[string]string{"database": "shop"}
		mu1 := mkTestMySQLQueryMock(t, "p20-unk-q1", fmt.Sprintf("SELECT status FROM jobs WHERE id = '%s'", u), "uq-1", base.Add(1*time.Second), unkMeta, nil)
		mu2 := mkTestMySQLQueryMock(t, "p20-unk-q2", fmt.Sprintf("SELECT status FROM jobs WHERE id = '%s'", u), "uq-2", base.Add(2*time.Second), shopMeta, nil)
		mu3 := mkTestMySQLQueryMock(t, "p20-unk-q3", fmt.Sprintf("SELECT status FROM jobs WHERE id = '%s'", u), "uq-3", base.Add(3*time.Second), shopMeta, nil)
		mmUnkQ := makeExactTestMySQLManager(t, "p20-unk-q", []*models.Mock{mu1, mu2, mu3}, nil, []*models.Mock{mu1, mu2, mu3}, winStart, winEnd, base.Add(time.Minute))
		for i, want := range []string{"uq-1", "uq-2", "uq-3", "uq-3"} {
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveVA, mmUnkQ, dctx)
			if err != nil || !ok || okInfo(r) != want {
				t.Fatalf("mixed [unknown,shop,shop] query poll %d = (%q, ok=%v, miss=%s, err=%v), want %q", i+1, okInfo(r), ok, miss, err, want)
			}
		}
		eu1 := mkTestMySQLExecMock(t, "p20-unk-e1", execJobSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: u}}, "ue-1", base.Add(1*time.Second), nil)
		eu1.Spec.Metadata["databaseUnknown"] = "true"
		eu2 := mkTestMySQLExecMock(t, "p20-unk-e2", execJobSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: u}}, "ue-2", base.Add(2*time.Second), nil)
		eu2.Spec.Metadata["database"] = "shop"
		eu3 := mkTestMySQLExecMock(t, "p20-unk-e3", execJobSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: u}}, "ue-3", base.Add(3*time.Second), nil)
		eu3.Spec.Metadata["database"] = "shop"
		mmUnkE := makeExactTestMySQLManager(t, "p20-unk-e", []*models.Mock{eu1, eu2, eu3}, nil, []*models.Mock{eu1, eu2, eu3}, winStart, winEnd, base.Add(time.Minute))
		for i, want := range []string{"ue-1", "ue-2", "ue-3", "ue-3"} {
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveVAE, mmUnkE, execJobCtx)
			if err != nil || !ok || okInfo(r) != want {
				t.Fatalf("mixed [unknown,shop,shop] exec poll %d = (%q, ok=%v, miss=%s, err=%v), want %q", i+1, okInfo(r), ok, miss, err, want)
			}
		}
		d0Unk := base.Format("2006-01-02")
		dp1Unk := base.AddDate(0, 0, 1).Format("2006-01-02")
		wu1 := mkTestMySQLQueryMock(t, "p20-unk-w1", fmt.Sprintf("INSERT INTO daily_log (day) VALUES ('%s')", d0Unk), "uw-1", base.Add(1*time.Second), unkMeta, nil)
		wu2 := mkTestMySQLQueryMock(t, "p20-unk-w2", fmt.Sprintf("INSERT INTO daily_log (day) VALUES ('%s')", d0Unk), "uw-2", base.Add(2*time.Second), shopMeta, nil)
		mmUnkW := makeExactTestMySQLManager(t, "p20-unk-w", []*models.Mock{wu1, wu2}, nil, []*models.Mock{wu1, wu2}, winStart, winEnd, base.AddDate(0, 0, 1))
		liveUnkW := liveQueryReq(fmt.Sprintf("INSERT INTO daily_log (day) VALUES ('%s')", dp1Unk))
		ruw1, okuw1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveUnkW, mmUnkW, dctx)
		ruw2, okuw2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveUnkW, mmUnkW, dctx)
		_, okuw3, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveUnkW, mmUnkW, dctx)
		if !okuw1 || okInfo(ruw1) != "uw-1" || !okuw2 || okInfo(ruw2) != "uw-2" || okuw3 {
			t.Fatalf("mixed [unknown,shop] dated write = (%q/%v, %q/%v, ok3=%v), want (uw-1, uw-2, false)", okInfo(ruw1), okuw1, okInfo(ruw2), okuw2, okuw3)
		}

		// (b) recorded u,w,u = 1,2,3; live v,x,v = 1,2,3 (read AND write).
		qb1 := mkTestMySQLQueryMock(t, "p20b-r1", fmt.Sprintf("SELECT status FROM jobs WHERE id = '%s'", u), "b-1", base.Add(1*time.Second), nil, nil)
		qb2 := mkTestMySQLQueryMock(t, "p20b-r2", fmt.Sprintf("SELECT status FROM jobs WHERE id = '%s'", w), "b-2", base.Add(2*time.Second), nil, nil)
		qb3 := mkTestMySQLQueryMock(t, "p20b-r3", fmt.Sprintf("SELECT status FROM jobs WHERE id = '%s'", u), "b-3", base.Add(3*time.Second), nil, nil)
		mmB := makeExactTestMySQLManager(t, "p20-b-read", []*models.Mock{qb1, qb2, qb3}, nil, []*models.Mock{qb1, qb2, qb3}, winStart, winEnd, base.Add(time.Minute))
		for i, tc := range []struct{ id, want string }{{v, "b-1"}, {x, "b-2"}, {v, "b-3"}} {
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(fmt.Sprintf("SELECT status FROM jobs WHERE id = '%s'", tc.id)), mmB, dctx)
			if err != nil || !ok || okInfo(r) != tc.want {
				t.Fatalf("row (b) read call %d = (%q, ok=%v, miss=%s, err=%v), want %q", i+1, okInfo(r), ok, miss, err, tc.want)
			}
		}
		wb1 := mkTestMySQLQueryMock(t, "p20b-w1", fmt.Sprintf("UPDATE jobs SET seen = seen + 1 WHERE id = '%s'", u), "bw-1", base.Add(1*time.Second), nil, nil)
		wb2 := mkTestMySQLQueryMock(t, "p20b-w2", fmt.Sprintf("UPDATE jobs SET seen = seen + 1 WHERE id = '%s'", w), "bw-2", base.Add(2*time.Second), nil, nil)
		wb3 := mkTestMySQLQueryMock(t, "p20b-w3", fmt.Sprintf("UPDATE jobs SET seen = seen + 1 WHERE id = '%s'", u), "bw-3", base.Add(3*time.Second), nil, nil)
		mmBW := makeExactTestMySQLManager(t, "p20-b-write", []*models.Mock{wb1, wb2, wb3}, nil, []*models.Mock{wb1, wb2, wb3}, winStart, winEnd, base.Add(time.Minute))
		for i, tc := range []struct{ id, want string }{{v, "bw-1"}, {x, "bw-2"}, {v, "bw-3"}} {
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(fmt.Sprintf("UPDATE jobs SET seen = seen + 1 WHERE id = '%s'", tc.id)), mmBW, dctx)
			if err != nil || !ok || okInfo(r) != tc.want {
				t.Fatalf("row (b) write call %d = (%q, ok=%v, miss=%s, err=%v), want %q", i+1, okInfo(r), ok, miss, err, tc.want)
			}
		}

		// (c) recorded D, D-1; live D+1, D+1, D = 1, 1, 2 for reads (and 1, REFUSED, 2 for writes).
		d0 := base.Format("2006-01-02")
		dm1 := base.AddDate(0, 0, -1).Format("2006-01-02")
		dp1 := base.AddDate(0, 0, 1).Format("2006-01-02")
		dayDp1 := base.AddDate(0, 0, 1)
		qc1 := mkTestMySQLQueryMock(t, "p20c-r1", fmt.Sprintf("SELECT total FROM sales WHERE day = '%s'", d0), "c-1", base.Add(1*time.Second), nil, nil)
		qc2 := mkTestMySQLQueryMock(t, "p20c-r2", fmt.Sprintf("SELECT total FROM sales WHERE day = '%s'", dm1), "c-2", base.Add(2*time.Second), nil, nil)
		mmC := makeExactTestMySQLManager(t, "p20-c-read", []*models.Mock{qc1, qc2}, nil, []*models.Mock{qc1, qc2}, winStart, winEnd, dayDp1)
		for i, tc := range []struct{ day, want string }{{dp1, "c-1"}, {dp1, "c-1"}, {d0, "c-2"}} {
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(fmt.Sprintf("SELECT total FROM sales WHERE day = '%s'", tc.day)), mmC, dctx)
			if err != nil || !ok || okInfo(r) != tc.want {
				t.Fatalf("row (c) read call %d = (%q, ok=%v, miss=%s, err=%v), want %q", i+1, okInfo(r), ok, miss, err, tc.want)
			}
		}
		wc1 := mkTestMySQLQueryMock(t, "p20c-w1", fmt.Sprintf("INSERT INTO sales_log (day) VALUES ('%s')", d0), "cw-1", base.Add(1*time.Second), nil, nil)
		wc2 := mkTestMySQLQueryMock(t, "p20c-w2", fmt.Sprintf("INSERT INTO sales_log (day) VALUES ('%s')", dm1), "cw-2", base.Add(2*time.Second), nil, nil)
		mmCW := makeExactTestMySQLManager(t, "p20-c-write", []*models.Mock{wc1, wc2}, nil, []*models.Mock{wc1, wc2}, winStart, winEnd, dayDp1)
		rCW1, okCW1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(fmt.Sprintf("INSERT INTO sales_log (day) VALUES ('%s')", dp1)), mmCW, dctx)
		_, okCW2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(fmt.Sprintf("INSERT INTO sales_log (day) VALUES ('%s')", dp1)), mmCW, dctx)
		rCW3, okCW3, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq(fmt.Sprintf("INSERT INTO sales_log (day) VALUES ('%s')", d0)), mmCW, dctx)
		if !okCW1 || okInfo(rCW1) != "cw-1" || okCW2 || !okCW3 || okInfo(rCW3) != "cw-2" {
			t.Fatalf("row (c) write [D+1,D+1,D] = (%q/%v, ok2=%v, %q/%v), want (cw-1, false, cw-2)", okInfo(rCW1), okCW1, okCW2, okInfo(rCW3), okCW3)
		}

		// (d) two ranges/slices of one query with a drifted UUID (exercises live-key repeat path):
		// OFFSET 0 and OFFSET 10 are never repeats of each other.
		qd1 := mkTestMySQLQueryMock(t, "p20d-1", fmt.Sprintf("SELECT body FROM chunks WHERE file_id = '%s' LIMIT 10 OFFSET 0", u), "slice-0", base.Add(1*time.Second), nil, nil)
		qd2 := mkTestMySQLQueryMock(t, "p20d-2", fmt.Sprintf("SELECT body FROM chunks WHERE file_id = '%s' LIMIT 10 OFFSET 10", u), "slice-10", base.Add(2*time.Second), nil, nil)
		mmD := makeExactTestMySQLManager(t, "p20-d-ranges", []*models.Mock{qd1, qd2}, nil, []*models.Mock{qd1, qd2}, winStart, winEnd, base.Add(time.Minute))
		liveD0 := liveQueryReq(fmt.Sprintf("SELECT body FROM chunks WHERE file_id = '%s' LIMIT 10 OFFSET 0", v))
		liveD10 := liveQueryReq(fmt.Sprintf("SELECT body FROM chunks WHERE file_id = '%s' LIMIT 10 OFFSET 10", v))
		rd1, okD1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveD0, mmD, dctx)
		rd2, okD2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveD10, mmD, dctx)
		rd3, okD3, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveD0, mmD, dctx)
		rd4, okD4, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveD10, mmD, dctx)
		if !okD1 || okInfo(rd1) != "slice-0" || !okD2 || okInfo(rd2) != "slice-10" || !okD3 || okInfo(rd3) != "slice-0" || !okD4 || okInfo(rd4) != "slice-10" {
			t.Fatalf("row (d) two drifted ranges [0,10,0,10] = (%q/%v, %q/%v, %q/%v, %q/%v), want (slice-0, slice-10, slice-0, slice-10)",
				okInfo(rd1), okD1, okInfo(rd2), okD2, okInfo(rd3), okD3, okInfo(rd4), okD4)
		}

		// (e) two users on ONE database, AND one user on TWO databases (separately),
		// proving BOTH user and database are independently part of the live key.
		sameLiveQ := liveQueryReq(fmt.Sprintf("SELECT balance FROM accounts WHERE req_id = '%s'", v))

		// (e1) Two users (alice vs bob) on the SAME database (shop):
		eu1m := mkTestMySQLQueryMock(t, "p20e-u1", fmt.Sprintf("SELECT balance FROM accounts WHERE req_id = '%s'", u), "alice-only", base.Add(1*time.Second), map[string]string{"database": "shop", "user": "alice"}, nil)
		eu2m := mkTestMySQLQueryMock(t, "p20e-u2", fmt.Sprintf("SELECT balance FROM accounts WHERE req_id = '%s'", u), "bob-only", base.Add(2*time.Second), map[string]string{"database": "shop", "user": "bob"}, nil)
		mmEU := makeExactTestMySQLManager(t, "p20-e-two-users", []*models.Mock{eu1m, eu2m}, nil, []*models.Mock{eu1m, eu2m}, winStart, winEnd, base.Add(time.Minute))
		aliceSameDB := &wire.DecodeContext{Database: "shop", Username: "alice"}
		bobSameDB := &wire.DecodeContext{Database: "shop", Username: "bob"}
		ruA1, okUA1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), sameLiveQ, mmEU, aliceSameDB)
		ruB1, okUB1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), sameLiveQ, mmEU, bobSameDB)
		ruA2, okUA2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), sameLiveQ, mmEU, aliceSameDB)
		ruB2, okUB2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), sameLiveQ, mmEU, bobSameDB)
		if !okUA1 || okInfo(ruA1) != "alice-only" || !okUB1 || okInfo(ruB1) != "bob-only" || !okUA2 || okInfo(ruA2) != "alice-only" || !okUB2 || okInfo(ruB2) != "bob-only" {
			t.Fatalf("row (e1) two users same db [A,B,A,B] = (%q/%v, %q/%v, %q/%v, %q/%v), want (alice-only, bob-only, alice-only, bob-only)",
				okInfo(ruA1), okUA1, okInfo(ruB1), okUB1, okInfo(ruA2), okUA2, okInfo(ruB2), okUB2)
		}

		// (e2) One user (alice) on TWO databases (shop_a vs shop_b):
		ed1m := mkTestMySQLQueryMock(t, "p20e-d1", fmt.Sprintf("SELECT balance FROM accounts WHERE req_id = '%s'", u), "db-a-only", base.Add(1*time.Second), map[string]string{"database": "shop_a", "user": "alice"}, nil)
		ed2m := mkTestMySQLQueryMock(t, "p20e-d2", fmt.Sprintf("SELECT balance FROM accounts WHERE req_id = '%s'", u), "db-b-only", base.Add(2*time.Second), map[string]string{"database": "shop_b", "user": "alice"}, nil)
		mmED := makeExactTestMySQLManager(t, "p20-e-two-dbs", []*models.Mock{ed1m, ed2m}, nil, []*models.Mock{ed1m, ed2m}, winStart, winEnd, base.Add(time.Minute))
		aliceDBA := &wire.DecodeContext{Database: "shop_a", Username: "alice"}
		aliceDBB := &wire.DecodeContext{Database: "shop_b", Username: "alice"}
		rdA1, okDA1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), sameLiveQ, mmED, aliceDBA)
		rdB1, okDB1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), sameLiveQ, mmED, aliceDBB)
		rdA2, okDA2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), sameLiveQ, mmED, aliceDBA)
		rdB2, okDB2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), sameLiveQ, mmED, aliceDBB)
		if !okDA1 || okInfo(rdA1) != "db-a-only" || !okDB1 || okInfo(rdB1) != "db-b-only" || !okDA2 || okInfo(rdA2) != "db-a-only" || !okDB2 || okInfo(rdB2) != "db-b-only" {
			t.Fatalf("row (e2) one user two dbs [A,B,A,B] = (%q/%v, %q/%v, %q/%v, %q/%v), want (db-a-only, db-b-only, db-a-only, db-b-only)",
				okInfo(rdA1), okDA1, okInfo(rdB1), okDB1, okInfo(rdA2), okDA2, okInfo(rdB2), okDB2)
		}

		// (e3) Write with two users on same DB: alice's write does not mark bob's write as a repeat.
		we1 := mkTestMySQLQueryMock(t, "p20e-w1", fmt.Sprintf("INSERT INTO audit_log (day) VALUES ('%s')", d0), "wa-1", base.Add(1*time.Second), map[string]string{"database": "shop", "user": "alice"}, nil)
		we2 := mkTestMySQLQueryMock(t, "p20e-w2", fmt.Sprintf("INSERT INTO audit_log (day) VALUES ('%s')", d0), "wb-1", base.Add(2*time.Second), map[string]string{"database": "shop", "user": "bob"}, nil)
		mmEW := makeExactTestMySQLManager(t, "p20-e-users-w", []*models.Mock{we1, we2}, nil, []*models.Mock{we1, we2}, winStart, winEnd, dayDp1)
		sameWriteQ := liveQueryReq(fmt.Sprintf("INSERT INTO audit_log (day) VALUES ('%s')", dp1))
		rwA, okWA, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), sameWriteQ, mmEW, aliceSameDB)
		rwB, okWB, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), sameWriteQ, mmEW, bobSameDB)
		_, okWA2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), sameWriteQ, mmEW, aliceSameDB)
		if !okWA || okInfo(rwA) != "wa-1" || !okWB || okInfo(rwB) != "wb-1" || okWA2 {
			t.Fatalf("row (e3) two users same db write [A,B,A] = (%q/%v, %q/%v, okA2=%v), want (wa-1, wb-1, false)", okInfo(rwA), okWA, okInfo(rwB), okWB, okWA2)
		}

		// (e4) Both-known-and-differ twin refusal: recorded [A, B], called [A, A, B].
		// Second A must NOT pair with unused B (read -> A, A, B; dated write -> A, REFUSED, B),
		// tested independently for two databases and for two users.
		dbPair1 := mkTestMySQLQueryMock(t, "p20e4-db-r1", fmt.Sprintf("SELECT balance FROM accounts WHERE req_id = '%s'", u), "dba-ans", base.Add(1*time.Second), map[string]string{"database": "shop_a"}, nil)
		dbPair2 := mkTestMySQLQueryMock(t, "p20e4-db-r2", fmt.Sprintf("SELECT balance FROM accounts WHERE req_id = '%s'", u), "dbb-ans", base.Add(2*time.Second), map[string]string{"database": "shop_b"}, nil)
		mmE4DBR := makeExactTestMySQLManager(t, "p20-e4-db-r", []*models.Mock{dbPair1, dbPair2}, nil, []*models.Mock{dbPair1, dbPair2}, winStart, winEnd, base.Add(time.Minute))
		rE4A1, okE4A1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), sameLiveQ, mmE4DBR, aliceDBA)
		rE4A2, okE4A2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), sameLiveQ, mmE4DBR, aliceDBA)
		rE4B1, okE4B1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), sameLiveQ, mmE4DBR, aliceDBB)
		if !okE4A1 || okInfo(rE4A1) != "dba-ans" || !okE4A2 || okInfo(rE4A2) != "dba-ans" || !okE4B1 || okInfo(rE4B1) != "dbb-ans" {
			t.Fatalf("row (e4) two dbs read [A,A,B] = (%q/%v, %q/%v, %q/%v), want (dba-ans, dba-ans, dbb-ans)",
				okInfo(rE4A1), okE4A1, okInfo(rE4A2), okE4A2, okInfo(rE4B1), okE4B1)
		}
		unclearWriteQ := liveQueryReq("INSERT INTO audit_log (day) VALUES ('2026-12-02')")
		dbW1 := mkTestMySQLQueryMock(t, "p20e4-db-w1", "INSERT INTO audit_log (day) VALUES ('2026-12-01')", "dbwa", base.Add(1*time.Second), map[string]string{"database": "shop_a"}, nil)
		dbW2 := mkTestMySQLQueryMock(t, "p20e4-db-w2", "INSERT INTO audit_log (day) VALUES ('2026-12-01')", "dbwb", base.Add(2*time.Second), map[string]string{"database": "shop_b"}, nil)
		mmE4DBW := makeExactTestMySQLManager(t, "p20-e4-db-w", []*models.Mock{dbW1, dbW2}, nil, []*models.Mock{dbW1, dbW2}, winStart, winEnd, dayDp1)
		rwDB1, okDBW1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), unclearWriteQ, mmE4DBW, aliceDBA)
		_, okDBW2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), unclearWriteQ, mmE4DBW, aliceDBA)
		rwDB3, okDBW3, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), unclearWriteQ, mmE4DBW, aliceDBB)
		if !okDBW1 || okInfo(rwDB1) != "dbwa" || okDBW2 || !okDBW3 || okInfo(rwDB3) != "dbwb" {
			t.Fatalf("row (e4) two dbs write [A,A,B] = (%q/%v, ok2=%v, %q/%v), want (dbwa, false, dbwb)",
				okInfo(rwDB1), okDBW1, okDBW2, okInfo(rwDB3), okDBW3)
		}

		uPair1 := mkTestMySQLQueryMock(t, "p20e4-u-r1", fmt.Sprintf("SELECT balance FROM accounts WHERE req_id = '%s'", u), "ua-ans", base.Add(1*time.Second), map[string]string{"database": "shop", "user": "alice"}, nil)
		uPair2 := mkTestMySQLQueryMock(t, "p20e4-u-r2", fmt.Sprintf("SELECT balance FROM accounts WHERE req_id = '%s'", u), "ub-ans", base.Add(2*time.Second), map[string]string{"database": "shop", "user": "bob"}, nil)
		mmE4UR := makeExactTestMySQLManager(t, "p20-e4-u-r", []*models.Mock{uPair1, uPair2}, nil, []*models.Mock{uPair1, uPair2}, winStart, winEnd, base.Add(time.Minute))
		rE4U1, okE4U1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), sameLiveQ, mmE4UR, aliceSameDB)
		rE4U2, okE4U2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), sameLiveQ, mmE4UR, aliceSameDB)
		rE4U3, okE4U3, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), sameLiveQ, mmE4UR, bobSameDB)
		if !okE4U1 || okInfo(rE4U1) != "ua-ans" || !okE4U2 || okInfo(rE4U2) != "ua-ans" || !okE4U3 || okInfo(rE4U3) != "ub-ans" {
			t.Fatalf("row (e4) two users read [A,A,B] = (%q/%v, %q/%v, %q/%v), want (ua-ans, ua-ans, ub-ans)",
				okInfo(rE4U1), okE4U1, okInfo(rE4U2), okE4U2, okInfo(rE4U3), okE4U3)
		}
		uW1 := mkTestMySQLQueryMock(t, "p20e4-u-w1", "INSERT INTO audit_log (day) VALUES ('2026-12-01')", "uwa", base.Add(1*time.Second), map[string]string{"database": "shop", "user": "alice"}, nil)
		uW2 := mkTestMySQLQueryMock(t, "p20e4-u-w2", "INSERT INTO audit_log (day) VALUES ('2026-12-01')", "uwb", base.Add(2*time.Second), map[string]string{"database": "shop", "user": "bob"}, nil)
		mmE4UW := makeExactTestMySQLManager(t, "p20-e4-u-w", []*models.Mock{uW1, uW2}, nil, []*models.Mock{uW1, uW2}, winStart, winEnd, dayDp1)
		rwU1, okUW1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), unclearWriteQ, mmE4UW, aliceSameDB)
		_, okUW2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), unclearWriteQ, mmE4UW, aliceSameDB)
		rwU3, okUW3, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), unclearWriteQ, mmE4UW, bobSameDB)
		if !okUW1 || okInfo(rwU1) != "uwa" || okUW2 || !okUW3 || okInfo(rwU3) != "uwb" {
			t.Fatalf("row (e4) two users write [A,A,B] = (%q/%v, ok2=%v, %q/%v), want (uwa, false, uwb)",
				okInfo(rwU1), okUW1, okUW2, okInfo(rwU3), okUW3)
		}

		// (f) same write/delivery recorded twice, sent twice -> both served, 3rd refused.
		qf1 := mkTestMySQLQueryMock(t, "p20f-1", fmt.Sprintf("INSERT INTO webhook_deliveries (event_id, payload) VALUES ('%s', 'ev')", u), "deliv-1", base.Add(1*time.Second), nil, nil)
		qf2 := mkTestMySQLQueryMock(t, "p20f-2", fmt.Sprintf("INSERT INTO webhook_deliveries (event_id, payload) VALUES ('%s', 'ev')", u), "deliv-2", base.Add(2*time.Second), nil, nil)
		mmF := makeExactTestMySQLManager(t, "p20-f-twice", []*models.Mock{qf1, qf2}, nil, []*models.Mock{qf1, qf2}, winStart, winEnd, base.Add(time.Minute))
		liveF := liveQueryReq(fmt.Sprintf("INSERT INTO webhook_deliveries (event_id, payload) VALUES ('%s', 'ev')", v))
		rf1, okF1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveF, mmF, dctx)
		rf2, okF2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveF, mmF, dctx)
		_, okF3, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveF, mmF, dctx)
		if !okF1 || okInfo(rf1) != "deliv-1" || !okF2 || okInfo(rf2) != "deliv-2" || okF3 {
			t.Fatalf("row (f) same write twice [v,v,v] = (%q/%v, %q/%v, ok3=%v), want (deliv-1, deliv-2, false)", okInfo(rf1), okF1, okInfo(rf2), okF2, okF3)
		}
	})

	t.Run("point21e_own_recording_login_and_db_order_and_notice", func(t *testing.T) {
		liveQ := liveQueryReq("SELECT role FROM users WHERE id = 7")
		rootCtx := &wire.DecodeContext{Database: "shop", Username: "root"}

		// 1) Recorded [app_user, root]: while replay has shown only ONE login
		//    (root), login name says nothing and own recordings answer in
		//    recorded order ([ans-app, ans-root]). Once a second live login
		//    appears, same known login wins first with 0 user-diff notices.
		mApp := mkTestMySQLQueryMock(t, "p21e-u-app", "SELECT role FROM users WHERE id = 7", "ans-app", base.Add(1*time.Second), map[string]string{"database": "shop", "user": "app_user"}, nil)
		mRoot := mkTestMySQLQueryMock(t, "p21e-u-root", "SELECT role FROM users WHERE id = 7", "ans-root", base.Add(2*time.Second), map[string]string{"database": "shop", "user": "root"}, nil)
		mmOrderSingle := makeExactTestMySQLManager(t, "p21e-order-single", []*models.Mock{mApp, mRoot}, nil, []*models.Mock{mApp, mRoot}, winStart, winEnd, base.Add(time.Minute))
		resp1a, ok1a, _, err1a := replayer.MatchForTest(ctx, zap.NewNop(), liveQ, mmOrderSingle, rootCtx)
		resp1b, ok1b, _, err1b := replayer.MatchForTest(ctx, zap.NewNop(), liveQ, mmOrderSingle, rootCtx)
		if err1a != nil || !ok1a || okInfo(resp1a) != "ans-app" || err1b != nil || !ok1b || okInfo(resp1b) != "ans-root" {
			t.Fatalf("single live login [app_user,root] = (%q/%v, %q/%v), want (ans-app, ans-root)", okInfo(resp1a), ok1a, okInfo(resp1b), ok1b)
		}
		mAppTwo := mkTestMySQLQueryMock(t, "p21e-u-app-2", "SELECT role FROM users WHERE id = 7", "ans-app", base.Add(1*time.Second), map[string]string{"database": "shop", "user": "app_user"}, nil)
		mRootTwo := mkTestMySQLQueryMock(t, "p21e-u-root-2", "SELECT role FROM users WHERE id = 7", "ans-root", base.Add(2*time.Second), map[string]string{"database": "shop", "user": "root"}, nil)
		mSeedApp := mkTestMySQLQueryMock(t, "p21e-u-seed-app", "SELECT 1", "one", base.Add(500*time.Millisecond), map[string]string{"database": "shop", "user": "app_user"}, nil)
		mmOrder := makeExactTestMySQLManager(t, "p21e-order", []*models.Mock{mSeedApp, mAppTwo, mRootTwo}, nil, []*models.Mock{mSeedApp, mAppTwo, mRootTwo}, winStart, winEnd, base.Add(time.Minute))
		_, _, _, _ = replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq("SELECT 1"), mmOrder, &wire.DecodeContext{Database: "shop", Username: "app_user"})
		core1, logs1 := observer.New(zap.InfoLevel)
		resp1, ok1, _, err1 := replayer.MatchForTest(ctx, zap.New(core1), liveQ, mmOrder, rootCtx)
		if err1 != nil || !ok1 || okInfo(resp1) != "ans-root" {
			t.Fatalf("two live logins [app_user,root] live root = (%q, %v, %v), want (ans-root, true, nil)", okInfo(resp1), ok1, err1)
		}
		if logs1.Len() != 0 {
			t.Fatalf("[app_user,root] exact login match should emit 0 notices, got %d", logs1.Len())
		}

		// 2) Recorded [app_user, unknown], live only root -> unknown ranks ahead of different known login.
		mApp2 := mkTestMySQLQueryMock(t, "p21e-u-app2", "SELECT role FROM users WHERE id = 7", "ans-app", base.Add(1*time.Second), map[string]string{"database": "shop", "user": "app_user"}, nil)
		mUnk := mkTestMySQLQueryMock(t, "p21e-u-unk", "SELECT role FROM users WHERE id = 7", "ans-unk", base.Add(2*time.Second), map[string]string{"database": "shop"}, nil)
		mmUnk := makeExactTestMySQLManager(t, "p21e-unk", []*models.Mock{mApp2, mUnk}, nil, []*models.Mock{mApp2, mUnk}, winStart, winEnd, base.Add(time.Minute))
		resp2, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), liveQ, mmUnk, rootCtx)
		if err2 != nil || !ok2 || okInfo(resp2) != "ans-unk" {
			t.Fatalf("[app_user,unknown] live root = (%q, %v, %v), want (ans-unk, true, nil)", okInfo(resp2), ok2, err2)
		}

		// 3) Recorded [app_user] only, live root -> NEVER refuses; serves app_user with 1 notice naming both users.
		mAppOnly := mkTestMySQLQueryMock(t, "p21e-u-only", "SELECT role FROM users WHERE id = 7", "ans-app-only", base.Add(1*time.Second), map[string]string{"database": "shop", "user": "app_user"}, nil)
		mmOnly := makeExactTestMySQLManager(t, "p21e-only", []*models.Mock{mAppOnly}, nil, []*models.Mock{mAppOnly}, winStart, winEnd, base.Add(time.Minute))
		core3, logs3 := observer.New(zap.InfoLevel)
		resp3, ok3, _, err3 := replayer.MatchForTest(ctx, zap.New(core3), liveQ, mmOnly, rootCtx)
		if err3 != nil || !ok3 || okInfo(resp3) != "ans-app-only" {
			t.Fatalf("[app_user] only live root = (%q, %v, %v), want (ans-app-only, true, nil)", okInfo(resp3), ok3, err3)
		}
		foundUserNotice := false
		for _, ent := range logs3.All() {
			ctxMap := ent.ContextMap()
			if ctxMap["place"] == "connection.user" && ctxMap["recorded_user"] == "app_user" && ctxMap["live_user"] == "root" {
				foundUserNotice = true
			}
		}
		if !foundUserNotice {
			t.Fatalf("[app_user] only live root did not emit user-diff notice naming app_user and root; entries=%v", logs3.All())
		}

		// 4) Handshake-derived connID login users ([app_user conn, root conn] -> live root gets root;
		//    and [app_user conn] only -> live root gets app_user with user-diff notice).
		hsApp := mkTestMySQLHandshakeMock(t, "p21e-hs-app", "conn-app", "app_user", "shop", base.Add(-10*time.Second))
		hsRoot := mkTestMySQLHandshakeMock(t, "p21e-hs-root", "conn-root", "root", "shop", base.Add(-9*time.Second))
		mConnSeed := mkTestMySQLQueryMock(t, "p21e-c-seed", "SELECT 1", "one", base.Add(500*time.Millisecond), map[string]string{"database": "shop", "connID": "conn-app"}, nil)
		mConnApp := mkTestMySQLQueryMock(t, "p21e-c-app", "SELECT role FROM users WHERE id = 7", "conn-ans-app", base.Add(1*time.Second), map[string]string{"database": "shop", "connID": "conn-app"}, nil)
		mConnRoot := mkTestMySQLQueryMock(t, "p21e-c-root", "SELECT role FROM users WHERE id = 7", "conn-ans-root", base.Add(2*time.Second), map[string]string{"database": "shop", "connID": "conn-root"}, nil)
		mmConnOrder := makeExactTestMySQLManager(t, "p21e-conn-order", []*models.Mock{mConnSeed, mConnApp, mConnRoot}, []*models.Mock{hsApp, hsRoot}, []*models.Mock{mConnSeed, mConnApp, mConnRoot}, winStart, winEnd, base.Add(time.Minute))
		_, _, _, _ = replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq("SELECT 1"), mmConnOrder, &wire.DecodeContext{Database: "shop", Username: "app_user"})
		rc1, okc1, _, errc1 := replayer.MatchForTest(ctx, zap.NewNop(), liveQ, mmConnOrder, rootCtx)
		if errc1 != nil || !okc1 || okInfo(rc1) != "conn-ans-root" {
			t.Fatalf("connID [app_user,root] live root = (%q, %v, %v), want (conn-ans-root, true, nil)", okInfo(rc1), okc1, errc1)
		}
		mConnAppOnly := mkTestMySQLQueryMock(t, "p21e-c-app-only", "SELECT role FROM users WHERE id = 7", "conn-ans-app-only", base.Add(1*time.Second), map[string]string{"database": "shop", "connID": "conn-app"}, nil)
		mmConnOnly := makeExactTestMySQLManager(t, "p21e-conn-only", []*models.Mock{mConnAppOnly}, []*models.Mock{hsApp}, []*models.Mock{mConnAppOnly}, winStart, winEnd, base.Add(time.Minute))
		coreC, logsC := observer.New(zap.InfoLevel)
		rc2, okc2, _, errc2 := replayer.MatchForTest(ctx, zap.New(coreC), liveQ, mmConnOnly, rootCtx)
		if errc2 != nil || !okc2 || okInfo(rc2) != "conn-ans-app-only" {
			t.Fatalf("connID [app_user] only live root = (%q, %v, %v), want (conn-ans-app-only, true, nil)", okInfo(rc2), okc2, errc2)
		}
		foundConnNotice := false
		for _, ent := range logsC.All() {
			ctxMap := ent.ContextMap()
			if ctxMap["place"] == "connection.user" && ctxMap["recorded_user"] == "app_user" && ctxMap["live_user"] == "root" {
				foundConnNotice = true
			}
		}
		if !foundConnNotice {
			t.Fatalf("connID [app_user] only live root missing user-diff notice; entries=%v", logsC.All())
		}

		// 5) Database affinity: recorded [db_a, db_b], live db_b -> db_b first; [db_a] only -> serves db_a with schema notice.
		mDBA := mkTestMySQLQueryMock(t, "p21e-db-a", "SELECT role FROM users WHERE id = 7", "ans-dba", base.Add(1*time.Second), map[string]string{"database": "db_a"}, nil)
		mDBB := mkTestMySQLQueryMock(t, "p21e-db-b", "SELECT role FROM users WHERE id = 7", "ans-dbb", base.Add(2*time.Second), map[string]string{"database": "db_b"}, nil)
		mmDB := makeExactTestMySQLManager(t, "p21e-db-order", []*models.Mock{mDBA, mDBB}, nil, []*models.Mock{mDBA, mDBB}, winStart, winEnd, base.Add(time.Minute))
		rdb, okdb, _, errdb := replayer.MatchForTest(ctx, zap.NewNop(), liveQ, mmDB, &wire.DecodeContext{Database: "db_b"})
		if errdb != nil || !okdb || okInfo(rdb) != "ans-dbb" {
			t.Fatalf("[db_a,db_b] live db_b = (%q, %v, %v), want (ans-dbb, true, nil)", okInfo(rdb), okdb, errdb)
		}
		mDBAOnly := mkTestMySQLQueryMock(t, "p21e-db-only", "SELECT role FROM users WHERE id = 7", "ans-dba-only", base.Add(1*time.Second), map[string]string{"database": "db_a"}, nil)
		mmDBOnly := makeExactTestMySQLManager(t, "p21e-db-only", []*models.Mock{mDBAOnly}, nil, []*models.Mock{mDBAOnly}, winStart, winEnd, base.Add(time.Minute))
		coreDB, logsDB := observer.New(zap.InfoLevel)
		rdb2, okdb2, _, errdb2 := replayer.MatchForTest(ctx, zap.New(coreDB), liveQ, mmDBOnly, &wire.DecodeContext{Database: "db_b"})
		if errdb2 != nil || !okdb2 || okInfo(rdb2) != "ans-dba-only" {
			t.Fatalf("[db_a] only live db_b = (%q, %v, %v), want (ans-dba-only, true, nil)", okInfo(rdb2), okdb2, errdb2)
		}
		foundDBNotice := false
		for _, ent := range logsDB.All() {
			ctxMap := ent.ContextMap()
			if ctxMap["place"] == "connection.schema" && ctxMap["recorded_schema"] == "db_a" && ctxMap["live_schema"] == "db_b" {
				foundDBNotice = true
			}
		}
		if !foundDBNotice {
			t.Fatalf("[db_a] only live db_b missing schema-diff notice; entries=%v", logsDB.All())
		}

		// 5b) Drifted own recordings: [app_user, root] with fresh UUID (2 live logins) -> root wins first.
		mDriftSeed := mkTestMySQLQueryMock(t, "p21e-d-seed", "SELECT 1", "one", base.Add(500*time.Millisecond), map[string]string{"database": "shop", "user": "app_user"}, nil)
		mDriftApp := mkTestMySQLQueryMock(t, "p21e-d-app", "SELECT role FROM users WHERE req_id = '11111111-1111-4111-8111-111111111111'", "drift-app", base.Add(1*time.Second), map[string]string{"database": "shop", "user": "app_user"}, nil)
		mDriftRoot := mkTestMySQLQueryMock(t, "p21e-d-root", "SELECT role FROM users WHERE req_id = '22222222-2222-4222-8222-222222222222'", "drift-root", base.Add(2*time.Second), map[string]string{"database": "shop", "user": "root"}, nil)
		mmDrift := makeExactTestMySQLManager(t, "p21e-drift-order", []*models.Mock{mDriftSeed, mDriftApp, mDriftRoot}, nil, []*models.Mock{mDriftSeed, mDriftApp, mDriftRoot}, winStart, winEnd, base.Add(time.Minute))
		_, _, _, _ = replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq("SELECT 1"), mmDrift, &wire.DecodeContext{Database: "shop", Username: "app_user"})
		liveDrift := liveQueryReq("SELECT role FROM users WHERE req_id = '33333333-3333-4333-8333-333333333333'")
		rd1, okd1, _, errd1 := replayer.MatchForTest(ctx, zap.NewNop(), liveDrift, mmDrift, rootCtx)
		if errd1 != nil || !okd1 || okInfo(rd1) != "drift-root" {
			t.Fatalf("drifted [app_user,root] live root = (%q, %v, %v), want (drift-root, true, nil)", okInfo(rd1), okd1, errd1)
		}

		// 6) COM_STMT_EXECUTE: recorded [app_user, root] (2 live logins), live root -> root first; [app_user] only -> serves with notice.
		prepSQL := "SELECT role FROM users WHERE id = ?"
		p7 := []mysql.Parameter{{Type: 0xfe, Value: "7"}}
		eSeed := mkTestMySQLQueryMock(t, "p21e-exec-seed", "SELECT 1", "one", base.Add(500*time.Millisecond), map[string]string{"database": "shop", "user": "app_user"}, nil)
		eApp := mkTestMySQLExecMock(t, "p21e-exec-app", prepSQL, p7, "exec-app", base.Add(1*time.Second), nil)
		eApp.Spec.Metadata["database"] = "shop"
		eApp.Spec.Metadata["user"] = "app_user"
		eRoot := mkTestMySQLExecMock(t, "p21e-exec-root", prepSQL, p7, "exec-root", base.Add(2*time.Second), nil)
		eRoot.Spec.Metadata["database"] = "shop"
		eRoot.Spec.Metadata["user"] = "root"
		mmExec := makeExactTestMySQLManager(t, "p21e-exec-order", []*models.Mock{eSeed, eApp, eRoot}, nil, []*models.Mock{eSeed, eApp, eRoot}, winStart, winEnd, base.Add(time.Minute))
		_, _, _, _ = replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq("SELECT 1"), mmExec, &wire.DecodeContext{Database: "shop", Username: "app_user"})
		execRootCtx := &wire.DecodeContext{
			Database:           "shop",
			Username:           "root",
			StmtIDToQuery:      map[uint32]string{1: prepSQL},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{1: {StatementID: 1, NumParams: 1}},
		}
		liveExec := liveExecReq(1, p7)
		re1, oke1, _, erre1 := replayer.MatchForTest(ctx, zap.NewNop(), liveExec, mmExec, execRootCtx)
		if erre1 != nil || !oke1 || okInfo(re1) != "exec-root" {
			t.Fatalf("EXECUTE [app_user,root] live root = (%q, %v, %v), want (exec-root, true, nil)", okInfo(re1), oke1, erre1)
		}
		eAppOnly := mkTestMySQLExecMock(t, "p21e-exec-only", prepSQL, p7, "exec-app-only", base.Add(1*time.Second), nil)
		eAppOnly.Spec.Metadata["database"] = "shop"
		eAppOnly.Spec.Metadata["user"] = "app_user"
		mmExecOnly := makeExactTestMySQLManager(t, "p21e-exec-only", []*models.Mock{eAppOnly}, nil, []*models.Mock{eAppOnly}, winStart, winEnd, base.Add(time.Minute))
		coreE, logsE := observer.New(zap.InfoLevel)
		re2, oke2, _, erre2 := replayer.MatchForTest(ctx, zap.New(coreE), liveExec, mmExecOnly, execRootCtx)
		if erre2 != nil || !oke2 || okInfo(re2) != "exec-app-only" {
			t.Fatalf("EXECUTE [app_user] only live root = (%q, %v, %v), want (exec-app-only, true, nil)", okInfo(re2), oke2, erre2)
		}
		foundExecNotice := false
		for _, ent := range logsE.All() {
			ctxMap := ent.ContextMap()
			if ctxMap["place"] == "connection.user" && ctxMap["recorded_user"] == "app_user" && ctxMap["live_user"] == "root" {
				foundExecNotice = true
			}
		}
		if !foundExecNotice {
			t.Fatalf("EXECUTE [app_user] only live root missing user-diff notice; entries=%v", logsE.All())
		}
		// 2nd repeat of the same EXECUTE in the same test must NOT emit a duplicate user-diff notice.
		re2Repeat, oke2Repeat, _, erre2Repeat := replayer.MatchForTest(ctx, zap.New(coreE), liveExec, mmExecOnly, execRootCtx)
		if erre2Repeat != nil || !oke2Repeat || okInfo(re2Repeat) != "exec-app-only" || logsE.Len() != 1 {
			t.Fatalf("EXECUTE repeat = (%q, %v, %v, notices=%d), want (exec-app-only, true, nil, 1)", okInfo(re2Repeat), oke2Repeat, erre2Repeat, logsE.Len())
		}

		// 7) known_A -> unknown -> known_B pairing guard: pairing through unknown
		//    must NOT erase known_A and steal known_B's recording.
		uTwin := "11111111-1111-4111-8111-111111111111"
		vTwin := "99999999-9999-4999-8999-999999999999"
		tAlice := mkTestMySQLQueryMock(t, "p21e-k-u-k-1", fmt.Sprintf("SELECT v FROM t WHERE id = '%s'", uTwin), "alice-1", base.Add(1*time.Second), map[string]string{"database": "shop", "user": "alice"}, nil)
		tUnk := mkTestMySQLQueryMock(t, "p21e-k-u-k-2", fmt.Sprintf("SELECT v FROM t WHERE id = '%s'", uTwin), "unk-2", base.Add(2*time.Second), map[string]string{"database": "shop"}, nil)
		tBob := mkTestMySQLQueryMock(t, "p21e-k-u-k-3", fmt.Sprintf("SELECT v FROM t WHERE id = '%s'", uTwin), "bob-3", base.Add(3*time.Second), map[string]string{"database": "shop", "user": "bob"}, nil)
		mmKUK := makeExactTestMySQLManager(t, "p21e-kuk", []*models.Mock{tAlice, tUnk, tBob}, nil, []*models.Mock{tAlice, tUnk, tBob}, winStart, winEnd, base.Add(time.Minute))
		liveKUK := liveQueryReq(fmt.Sprintf("SELECT v FROM t WHERE id = '%s'", vTwin))
		aliceCtx := &wire.DecodeContext{Database: "shop", Username: "alice"}
		bobCtx := &wire.DecodeContext{Database: "shop", Username: "bob"}
		k1, okk1, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveKUK, mmKUK, aliceCtx)
		k2, okk2, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveKUK, mmKUK, aliceCtx)
		k3, okk3, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveKUK, mmKUK, aliceCtx)
		k4, okk4, _, _ := replayer.MatchForTest(ctx, zap.NewNop(), liveKUK, mmKUK, bobCtx)
		if !okk1 || okInfo(k1) != "alice-1" || !okk2 || okInfo(k2) != "unk-2" || !okk3 || okInfo(k3) != "unk-2" || !okk4 || okInfo(k4) != "bob-3" {
			t.Fatalf("known_A->unknown->known_B = (%q/%v, %q/%v, %q/%v, %q/%v), want (alice-1, unk-2, unk-2, bob-3)",
				okInfo(k1), okk1, okInfo(k2), okk2, okInfo(k3), okk3, okInfo(k4), okk4)
		}

		// 8) Own recording with another known login (app_user) vs startup [root]:
		//    under single-login CI (unproven user diff), the open test's own
		//    recording beats startup and serves with notice.
		mOwnApp := mkTestMySQLQueryMock(t, "p21e-own-app", "SELECT role FROM users WHERE id = 7", "own-app-ans", base.Add(1*time.Second), map[string]string{"database": "shop", "user": "app_user"}, nil)
		mStartRoot := mkTestMySQLStartupQueryMock(t, "p21e-start-root", "SELECT role FROM users WHERE id = 7", "startup-root-ans", base.Add(-1*time.Minute))
		mStartRoot.Spec.Metadata["database"] = "shop"
		mStartRoot.Spec.Metadata["user"] = "root"
		mmOwnBeatsStartup := makeExactTestMySQLManager(t, "p21e-own-vs-startup", []*models.Mock{mOwnApp}, []*models.Mock{mStartRoot}, []*models.Mock{mOwnApp}, winStart, winEnd, base.Add(time.Minute))
		robs, okobs, _, errobs := replayer.MatchForTest(ctx, zap.NewNop(), liveQ, mmOwnBeatsStartup, rootCtx)
		if errobs != nil || !okobs || okInfo(robs) != "own-app-ans" {
			t.Fatalf("own [app_user] vs startup [root] = (%q, %v, %v), want (own-app-ans, true, nil)", okInfo(robs), okobs, errobs)
		}

		// 9) COM_STMT_PREPARE: recorded [app_user, root], live root -> root wins first (stmt_id=22).
		pApp := roundTripMySQLMockYAML(t, &models.Mock{
			Version: models.GetVersion(), Kind: models.MySQL, Name: "p21e-prep-app",
			Spec: models.MockSpec{
				Metadata: map[string]string{"database": "shop", "user": "app_user"},
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 0}, Type: "COM_STMT_PREPARE"},
						Message: &mysql.StmtPreparePacket{Query: prepSQL},
					},
				}},
				MySQLResponses: []mysql.Response{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 1}, Type: "COM_STMT_PREPARE_OK"},
						Message: &mysql.StmtPrepareOkPacket{StatementID: 11, NumColumns: 11, NumParams: 1},
					},
				}},
				ReqTimestampMock: base.Add(1 * time.Second),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		})
		pRoot := roundTripMySQLMockYAML(t, &models.Mock{
			Version: models.GetVersion(), Kind: models.MySQL, Name: "p21e-prep-root",
			Spec: models.MockSpec{
				Metadata: map[string]string{"database": "shop", "user": "root"},
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 0}, Type: "COM_STMT_PREPARE"},
						Message: &mysql.StmtPreparePacket{Query: prepSQL},
					},
				}},
				MySQLResponses: []mysql.Response{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 1}, Type: "COM_STMT_PREPARE_OK"},
						Message: &mysql.StmtPrepareOkPacket{StatementID: 22, NumColumns: 22, NumParams: 1},
					},
				}},
				ReqTimestampMock: base.Add(2 * time.Second),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		})
		pSeed := mkTestMySQLQueryMock(t, "p21e-prep-seed", "SELECT 1", "one", base.Add(500*time.Millisecond), map[string]string{"database": "shop", "user": "app_user"}, nil)
		mmPrep := makeExactTestMySQLManager(t, "p21e-prep-order", []*models.Mock{pSeed, pApp, pRoot}, nil, []*models.Mock{pSeed, pApp, pRoot}, winStart, winEnd, base.Add(time.Minute))
		_, _, _, _ = replayer.MatchForTest(ctx, zap.NewNop(), liveQueryReq("SELECT 1"), mmPrep, &wire.DecodeContext{Database: "shop", Username: "app_user"})
		livePrep := mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 0}, Type: "COM_STMT_PREPARE"},
				Message: &mysql.StmtPreparePacket{Query: prepSQL},
			},
		}
		prepCtx := &wire.DecodeContext{Database: "shop", Username: "root", NextStmtID: 100, StmtIDToQuery: map[uint32]string{}, PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{}}
		rp, okp, _, errp := replayer.MatchForTest(ctx, zap.NewNop(), livePrep, mmPrep, prepCtx)
		if errp != nil || !okp || rp == nil {
			t.Fatalf("PREPARE [app_user,root] live root = (%v, %v, %v), want ok", rp, okp, errp)
		}
		prepOk, _ := rp.Message.(*mysql.StmtPrepareOkPacket)
		if prepOk == nil || prepOk.NumColumns != 22 {
			t.Fatalf("PREPARE [app_user,root] live root returned %+v, want NumColumns=22 (root)", prepOk)
		}

		// 10) Large single-test CI different-login fast path: 2,000 distinct queries
		//     all recorded under app_user, replayed under root -> O(N), zero refusal, 1 notice.
		const bulkN = 2000
		bulkMocks := make([]*models.Mock, bulkN)
		for i := 0; i < bulkN; i++ {
			bulkMocks[i] = mkTestMySQLQueryMock(t, fmt.Sprintf("p21e-bulk-%d", i), fmt.Sprintf("SELECT val FROM items WHERE id = %d", i), fmt.Sprintf("b-%d", i), base.Add(time.Duration(i+1)*time.Millisecond), map[string]string{"database": "shop", "user": "app_user"}, nil)
		}
		mmBulk := makeExactTestMySQLManager(t, "p21e-bulk-diff-user", bulkMocks, nil, bulkMocks, winStart, winEnd, base.Add(time.Minute))
		coreB, logsB := observer.New(zap.InfoLevel)
		loggerB := zap.New(coreB)
		tStart := time.Now()
		for i := 0; i < bulkN; i++ {
			rb, okb, _, errb := replayer.MatchForTest(ctx, loggerB, liveQueryReq(fmt.Sprintf("SELECT val FROM items WHERE id = %d", i)), mmBulk, rootCtx)
			if errb != nil || !okb || okInfo(rb) != fmt.Sprintf("b-%d", i) {
				t.Fatalf("bulk diff-user query %d = (%q, %v, %v)", i, okInfo(rb), okb, errb)
			}
		}
		if elapsed := time.Since(tStart); elapsed > 10*time.Second {
			t.Fatalf("bulk 2000 diff-user queries took %v (>10s, possible O(N^2) regression)", elapsed)
		}
		if logsB.Len() != 1 {
			t.Fatalf("bulk 2000 diff-user queries emitted %d notices, want 1", logsB.Len())
		}
	})
}

// TestRefusalsHaveAReason verifies across 20,000 generated MySQL
// requests (fixed seed) covering every protocol shape, mutated only at
// app-made or Unclear places -> zero refusals; then one value dynamicval calls
// Different -> refused.
func TestRefusalsHaveAReason(t *testing.T) {
	t.Parallel()
	const totalGenerated = 20000
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	winStart := base.Add(-time.Minute)
	winEnd := base.Add(10 * time.Minute)
	ctx := context.Background()

	const nanoAlpha = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	makePair := func(rng *rand.Rand, i int) (recReq *models.Mock, liveReq mysql.Request, dctx *wire.DecodeContext, badLive mysql.Request) {
		randUUID := func() string {
			return fmt.Sprintf("%08x-%04x-4%03x-8%03x-%012x",
				rng.Uint32(), rng.Uint32()&0xffff, rng.Uint32()&0xfff, rng.Uint32()&0xfff, rng.Uint64()&0xffffffffffff)
		}
		randNano21 := func() string {
			b := make([]byte, 21)
			for k := range b {
				b[k] = nanoAlpha[rng.Intn(len(nanoAlpha))]
			}
			return string(b)
		}
		randDate := func() string {
			d := base.AddDate(0, 0, -rng.Intn(365))
			return d.Format("2006-01-02")
		}
		dctx = &wire.DecodeContext{Database: "shop"}
		shape := i % 12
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
		case 2: // Swapped multi-row INSERT with fresh UUIDs + NULL + NOW()
			rq := fmt.Sprintf("INSERT INTO items (id, tag, note, ts) VALUES ('%s', 'alpha', NULL, NOW()), ('%s', 'beta', NULL, NOW())", randUUID(), randUUID())
			lq := fmt.Sprintf("INSERT INTO items (id, tag, note, ts) VALUES ('%s', 'beta', NULL, NOW()), ('%s', 'alpha', NULL, NOW())", randUUID(), randUUID())
			bq := fmt.Sprintf("INSERT INTO items (id, tag, note, ts) VALUES ('%s', 'beta', NULL, NOW()), ('%s', 'gamma', NULL, NOW())", randUUID(), randUUID())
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
			if (i/12)%2 == 1 {
				quote = `"`
			}
			rq := fmt.Sprintf("LOAD DATA LOCAL INFILE %s/tmp/%s/batch_%s.csv%s INTO TABLE stage", quote, randDate(), randUUID(), quote)
			lq := fmt.Sprintf("LOAD DATA LOCAL INFILE %s/tmp/%s/batch_%s.csv%s INTO TABLE stage", quote, randDate(), randUUID(), quote)
			bq := fmt.Sprintf("LOAD DATA LOCAL INFILE %s/tmp/%s/batch_%s.csv%s INTO TABLE other_stage", quote, randDate(), randUUID(), quote)
			return mkQueryMockRaw(fmt.Sprintf("r-%d", i), rq, base), liveQueryReq(lq), dctx, liveQueryReq(bq)
		case 6: // Dynamic NanoID and date-named partition tables
			if (i/12)%2 == 1 {
				rq := "INSERT INTO events_20261223 (kind) VALUES ('sync')"
				lq := "INSERT INTO events_20261224 (kind) VALUES ('sync')"
				bq := "INSERT INTO events_20261224 (kind) VALUES ('drop')"
				return mkQueryMockRaw(fmt.Sprintf("r-%d", i), rq, base.AddDate(0, 0, -1)), liveQueryReq(lq), dctx, liveQueryReq(bq)
			}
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
		case 9: // Over-limit 66-item reordered JSON array (Unclear -> served with notice); wrong sibling refused
			stmt := "INSERT INTO batches (kind, payload) VALUES (?, ?)"
			dctx.StmtIDToQuery = map[uint32]string{1: stmt}
			var rsb, lsb strings.Builder
			rsb.WriteByte('[')
			lsb.WriteByte('[')
			for k := 0; k < 66; k++ {
				if k > 0 {
					rsb.WriteByte(',')
					lsb.WriteByte(',')
				}
				fmt.Fprintf(&rsb, `"%s"`, randUUID())
				fmt.Fprintf(&lsb, `"%s"`, randUUID())
			}
			rsb.WriteByte(']')
			lsb.WriteByte(']')
			rp := []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "sync"},
				{Type: uint16(mysql.FieldTypeString), Value: rsb.String()},
			}
			lp := []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "sync"},
				{Type: uint16(mysql.FieldTypeString), Value: lsb.String()},
			}
			bp := []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "delete"},
				{Type: uint16(mysql.FieldTypeString), Value: lsb.String()},
			}
			return mkExecMockRaw(fmt.Sprintf("rl-%d", i), stmt, rp, base), liveExecReq(1, lp), dctx, liveExecReq(1, bp)
		case 10: // COM_STMT_SEND_LONG_DATA cut chunk served with notice; wrong ParameterID refused
			mkSLDReq := func(paramID uint16, data []byte) mysql.Request {
				return mysql.Request{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(data) + 7)}, Type: "COM_STMT_SEND_LONG_DATA"},
						Message: &mysql.StmtSendLongDataPacket{StatementID: 1, ParameterID: paramID, Data: data},
					},
				}
			}
			m := &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.MySQL,
				Name:    fmt.Sprintf("rsld-%d", i),
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "mocks", "connID": "c1"},
					MySQLRequests:    []mysql.Request{mkSLDReq(0, []byte(randUUID()))},
					ReqTimestampMock: base,
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			}
			return m, mkSLDReq(0, []byte("chunk-cut-text")), dctx, mkSLDReq(1, []byte("chunk-cut-text"))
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

	// Batch 200 mocks per MockManager (100 batches * 200 = 20,000 requests)
	// distributed across worker goroutines with deterministic per-batch seeds
	// to keep memory bounded and runtime fast while exercising all 20,000 rows.
	const batchSize = 200
	numBatches := totalGenerated / batchSize
	workers := runtime.GOMAXPROCS(0)
	if workers < 1 {
		workers = 1
	}
	if workers > 4 {
		workers = 4
	}
	var refused atomic.Int64
	var badErr atomic.Value
	var wg sync.WaitGroup
	batchCh := make(chan int, numBatches)
	for b := 0; b < totalGenerated; b += batchSize {
		batchCh <- b
	}
	close(batchCh)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for b := range batchCh {
				rng := rand.New(rand.NewSource(20261225 + int64(b)))
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return base.Add(time.Minute), true })
				for j := 0; j < batchSize; j++ {
					idx := b + j
					rec, live, dctx, _ := makePair(rng, idx)
					mm.SetMocksWithWindow([]*models.Mock{rec}, nil, winStart, winEnd)
					mm.ServeExactTest(fmt.Sprintf("t-%d", idx), []*models.Mock{rec})
					if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), live, mm, dctx); err != nil || !ok {
						if refused.Add(1) <= 5 {
							t.Errorf("request %d (shape %d) falsely refused: ok=%v err=%v miss=%s", idx, idx%12, ok, err, miss)
						}
					}
					// Every 100th batch across all 12 shapes (240 checks): prove a real
					// different value IS refused with a concrete reason & place/closest mock.
					if idx%100 < 12 {
						rec2, _, dctx2, bad2 := makePair(rng, idx)
						mm.SetMocksWithWindow([]*models.Mock{rec2}, nil, winStart, winEnd)
						mm.ServeExactTest(fmt.Sprintf("tb-%d", idx), []*models.Mock{rec2})
						if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), bad2, mm, dctx2); err != nil || ok || miss == "" || (!strings.Contains(miss, "closestMock:") && !strings.Contains(miss, "fieldDiffs:") && !strings.Contains(miss, "matchPhase:")) {
							badErr.CompareAndSwap(nil, fmt.Sprintf("bad request %d (shape %d) must be refused with reason+place: ok=%v err=%v miss=%q", idx, idx%12, ok, err, miss))
							mm.Close()
							return
						}
					}
				}
				mm.Close()
			}
		}()
	}
	wg.Wait()
	if v := badErr.Load(); v != nil {
		t.Fatal(v.(string))
	}
	if n := refused.Load(); n != 0 {
		t.Fatalf("TestRefusalsHaveAReason: %d/%d generated requests falsely refused, want 0", n, totalGenerated)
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
