package replayer

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// consumingExactJSONTestDb wraps exactMatchingOnlyMySQLDb so DeleteFilteredMock
// removes the consumed recording from perTest (mirroring real MockManager
// per-test consumption for recorded-order multi-call assertions).
type consumingExactJSONTestDb struct {
	*exactMatchingOnlyMySQLDb
}

func (d *consumingExactJSONTestDb) DeleteFilteredMock(m models.Mock) bool {
	if !d.deleteReturns {
		return false
	}
	for i, cand := range d.perTest {
		if cand != nil && cand.Name == m.Name {
			d.perTest = append(d.perTest[:i], d.perTest[i+1:]...)
			return true
		}
	}
	return false
}

func newConsumingExactJSONTestDb(mocks []*models.Mock, base time.Time) *consumingExactJSONTestDb {
	return &consumingExactJSONTestDb{exactMatchingOnlyMySQLDb: newExactJSONTestDb(mocks, base)}
}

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

	t.Run("execute_two_json_key_order_and_array_order_fits_served_in_recorded_order", func(t *testing.T) {
		// Reordered list elements: two unused recordings that equal
		// the call except for JSON key/array order are the same request and are
		// served in recorded order with one notice; a changed element refuses.
		m1 := mkExecMock("exec-arr-1", stmtSQL, `{"a":1,"ids":[1,2,3]}`, 5, 11)
		m2 := mkExecMock("exec-arr-2", stmtSQL, `{"ids":[3,2,1],"a":1}`, 5, 22)
		mm := newConsumingExactJSONTestDb([]*models.Mock{m1, m2}, base)

		dctx := newDecodeCtx()
		dctx.PreparedStatements[1] = &mysql.StmtPrepareOkPacket{StatementID: 1, NumParams: 2}
		dctx.StmtIDToQuery[1] = stmtSQL

		// Counter-test: one element changed ([1,2,9]) MUST be refused.
		liveChanged := mkLiveExec(stmtSQL, `{"a":1,"ids":[1,2,9]}`, 5)
		if _, matched, _, _ := matchCommand(context.Background(), zap.NewNop(), liveChanged, mm, dctx, nil, nil); matched {
			t.Fatal("JSON array with one changed element must be refused")
		}

		// Live call in third order [2,1,3], twice -> answer 1 (11), then answer 2 (22).
		live := mkLiveExec(stmtSQL, `{"ids":[2,1,3],"a":1}`, 5)
		resp1, matched1, _, err1 := matchCommand(context.Background(), zap.NewNop(), live, mm, dctx, nil, nil)
		if err1 != nil || !matched1 || resp1 == nil {
			t.Fatalf("first reordered JSON array call failed: matched=%v err=%v", matched1, err1)
		}
		if ok1, _ := resp1.Message.(*mysql.OKPacket); ok1 == nil || ok1.AffectedRows != 11 {
			t.Fatalf("first reordered call got %v, want AffectedRows=11", ok1)
		}
		resp2, matched2, _, err2 := matchCommand(context.Background(), zap.NewNop(), live, mm, dctx, nil, nil)
		if err2 != nil || !matched2 || resp2 == nil {
			t.Fatalf("second reordered JSON array call failed: matched=%v err=%v", matched2, err2)
		}
		if ok2, _ := resp2.Message.(*mysql.OKPacket); ok2 == nil || ok2.AffectedRows != 22 {
			t.Fatalf("second reordered call got %v, want AffectedRows=22", ok2)
		}
	})

	t.Run("sql_in_list_reordered_served_in_recorded_order_and_changed_element_refused", func(t *testing.T) {
		// 1. COM_QUERY inline IN (...) list: recordings IN (1, 2, 3) and IN (3, 2, 1),
		// live IN (2, 1, 3) twice -> answer 1 then answer 2; IN (1, 2, 9) -> refused.
		mkQ := func(name, sqlText string, okID uint64, at time.Time) *models.Mock {
			return &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.MySQL,
				Name:    name,
				Spec: models.MockSpec{
					Metadata: map[string]string{"type": "mocks", "connID": "c1"},
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sqlText) + 1)}, Type: "COM_QUERY"},
							Message: &mysql.QueryPacket{Command: 0x03, Query: sqlText},
						},
					}},
					MySQLResponses:   []mysql.Response{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Type: "OK"}, Message: &mysql.OKPacket{AffectedRows: okID}}}},
					ReqTimestampMock: at,
				},
			}
		}
		q1 := mkQ("q-in-1", `SELECT id FROM users WHERE id IN (1, 2, 3) AND active = 1`, 101, base)
		q2 := mkQ("q-in-2", `SELECT id FROM users WHERE id IN (3, 2, 1) AND active = 1`, 202, base.Add(time.Second))
		mmQ := newConsumingExactJSONTestDb([]*models.Mock{q1, q2}, base)

		dctx := newDecodeCtx()
		if _, matched, _, _ := matchCommand(context.Background(), zap.NewNop(), comQueryReq(`SELECT id FROM users WHERE id IN (1, 2, 9) AND active = 1`), mmQ, dctx, nil, nil); matched {
			t.Fatal("COM_QUERY IN list with one changed element (9) must be refused")
		}
		if _, matched, _, _ := matchCommand(context.Background(), zap.NewNop(), comQueryReq(`SELECT id FROM users WHERE id IN (2, 1, 3) AND active = 0`), mmQ, dctx, nil, nil); matched {
			t.Fatal("COM_QUERY IN list with changed non-IN predicate (active=0) must be refused")
		}
		r1, ok1, miss1, err1 := matchCommand(context.Background(), zap.NewNop(), comQueryReq(`SELECT id FROM users WHERE id IN (2, 1, 3) AND active = 1`), mmQ, dctx, nil, nil)
		if err1 != nil || !ok1 || r1 == nil || r1.Message.(*mysql.OKPacket).AffectedRows != 101 {
			fnDbg := extractSQLValueFieldNames(`SELECT id FROM users WHERE id IN (2, 1, 3) AND active = 1`)
			t.Fatalf("first reordered COM_QUERY IN call got ok=%v err=%v resp=%v miss=%+v fnames=%+v, want 101", ok1, err1, r1, miss1, fnDbg)
		}
		r2, ok2, miss2, err2 := matchCommand(context.Background(), zap.NewNop(), comQueryReq(`SELECT id FROM users WHERE id IN (2, 1, 3) AND active = 1`), mmQ, dctx, nil, nil)
		if err2 != nil || !ok2 || r2 == nil || r2.Message.(*mysql.OKPacket).AffectedRows != 202 {
			t.Fatalf("second reordered COM_QUERY IN call got ok=%v err=%v resp=%v miss=%+v, want 202", ok2, err2, r2, miss2)
		}

		// 2. COM_STMT_EXECUTE parameterized IN (?, ?, ?) list.
		const inExecSQL = "SELECT id FROM users WHERE id IN (?, ?, ?) AND tenant = ?"
		mkInExec := func(name string, a, b, c int64, tenant string, okID uint64, at time.Time) *models.Mock {
			req := mysql.Request{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 20}, Type: "COM_STMT_EXECUTE"},
					Message: &mysql.StmtExecutePacket{
						StatementID: 1,
						Parameters: []mysql.Parameter{
							{Type: 0x08, Value: a},
							{Type: 0x08, Value: b},
							{Type: 0x08, Value: c},
							{Type: 0xfd, Value: tenant},
						},
					},
				},
			}
			req.SetStoredQuery(inExecSQL)
			return &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.MySQL,
				Name:    name,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "mocks", "connID": "c1"},
					MySQLRequests:    []mysql.Request{req},
					MySQLResponses:   []mysql.Response{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Type: "OK"}, Message: &mysql.OKPacket{AffectedRows: okID}}}},
					ReqTimestampMock: at,
				},
			}
		}
		mkLiveInExec := func(a, b, c int64, tenant string) mysql.Request {
			req := mysql.Request{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 20}, Type: "COM_STMT_EXECUTE"},
					Message: &mysql.StmtExecutePacket{
						StatementID: 1,
						Parameters: []mysql.Parameter{
							{Type: 0x08, Value: a},
							{Type: 0x08, Value: b},
							{Type: 0x08, Value: c},
							{Type: 0xfd, Value: tenant},
						},
					},
				},
			}
			req.SetStoredQuery(inExecSQL)
			return req
		}
		e1 := mkInExec("exec-in-1", 10, 20, 30, "acme", 301, base)
		e2 := mkInExec("exec-in-2", 30, 20, 10, "acme", 302, base.Add(time.Second))
		mmE := newConsumingExactJSONTestDb([]*models.Mock{e1, e2}, base)
		dctxE := newDecodeCtx()
		dctxE.PreparedStatements[1] = &mysql.StmtPrepareOkPacket{StatementID: 1, NumParams: 4}
		dctxE.StmtIDToQuery[1] = inExecSQL

		if _, matched, _, _ := matchCommand(context.Background(), zap.NewNop(), mkLiveInExec(10, 20, 99, "acme"), mmE, dctxE, nil, nil); matched {
			t.Fatal("EXECUTE IN list with changed element (99) must be refused")
		}
		if _, matched, _, _ := matchCommand(context.Background(), zap.NewNop(), mkLiveInExec(20, 10, 30, "beta"), mmE, dctxE, nil, nil); matched {
			t.Fatal("EXECUTE IN list with changed tenant must be refused")
		}
		er1, eok1, _, eerr1 := matchCommand(context.Background(), zap.NewNop(), mkLiveInExec(20, 10, 30, "acme"), mmE, dctxE, nil, nil)
		if eerr1 != nil || !eok1 || er1 == nil || er1.Message.(*mysql.OKPacket).AffectedRows != 301 {
			t.Fatalf("first reordered EXECUTE IN call got ok=%v err=%v resp=%v, want 301", eok1, eerr1, er1)
		}
		er2, eok2, _, eerr2 := matchCommand(context.Background(), zap.NewNop(), mkLiveInExec(20, 10, 30, "acme"), mmE, dctxE, nil, nil)
		if eerr2 != nil || !eok2 || er2 == nil || er2.Message.(*mysql.OKPacket).AffectedRows != 302 {
			t.Fatalf("second reordered EXECUTE IN call got ok=%v err=%v resp=%v, want 302", eok2, eerr2, er2)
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

	t.Run("pick_first_ordered_filters_testsOwn_before_512_cap_and_lookalike_flag", func(t *testing.T) {
		cands := make([]*models.Mock, 520)
		for i := range cands {
			cands[i] = &models.Mock{Name: "m-" + strconv.Itoa(i)}
		}
		testsOwn := func(m *models.Mock) bool {
			return m.Name == "m-518"
		}
		picked, lookAlike := pickFirstOrderedExcusedMock(context.Background(), cands, testsOwn, true, func(m *models.Mock) bool {
			return m.Name == "m-518"
		})
		if picked == nil || picked.Name != "m-518" {
			t.Fatalf("owned candidate at index 518 past 512 non-owned must be served, got %v", picked)
		}
		if lookAlike {
			t.Fatal("single fitting owned candidate must set lookAlike=false")
		}

		// Two fitting candidates out of 520 -> lookAlike=true, stops in O(1).
		evals := 0
		picked2, lookAlike2 := pickFirstOrderedExcusedMock(context.Background(), cands, nil, true, func(m *models.Mock) bool {
			evals++
			return m.Name == "m-0" || m.Name == "m-1"
		})
		if picked2 == nil || picked2.Name != "m-0" || !lookAlike2 {
			t.Fatalf("two fitting candidates: got picked=%v lookAlike=%v, want m-0 & true", picked2, lookAlike2)
		}
		if evals != 2 {
			t.Fatalf("expected O(1) stop after 2 evaluations, got %d", evals)
		}

		// Single fit at index 0 among 520 eligible candidates -> stops at 512
		// and serves the best fit found so far (never hard-refuses).
		evals3 := 0
		picked3, lookAlike3 := pickFirstOrderedExcusedMock(context.Background(), cands, nil, true, func(m *models.Mock) bool {
			evals3++
			return m.Name == "m-0"
		})
		if picked3 == nil || picked3.Name != "m-0" || !lookAlike3 {
			t.Fatalf("fit at 0 capped at 512: got picked=%v lookAlike=%v, want m-0 & true", picked3, lookAlike3)
		}
		if evals3 != maxUniqueFitCandidates {
			t.Fatalf("expected cap stop at %d evaluations, got %d", maxUniqueFitCandidates, evals3)
		}
	})
}

func TestMySQL_MatchBipartiteOutcomes_DenseBudgetsZeroPartnerAndCancel(t *testing.T) {
	t.Run("dense_16_and_32_match_and_immediate_zero_partner_refusal", func(t *testing.T) {
		for _, n := range []int{16, 32} {
			start := time.Now()
			calls := 0
			outcomes, ok := matchBipartiteOutcomes(n, n, func(ri, lj int) mysqlBipartiteOutcome {
				calls++
				return mysqlBipartiteOutcome{matched: true, dynDiffs: 1}
			}, nil)
			elapsed := time.Since(start)
			if !ok || len(outcomes) != n {
				t.Fatalf("dense %dx%d: got ok=%v len=%d, want true/%d", n, n, ok, len(outcomes), n)
			}
			if calls != n*n {
				t.Fatalf("dense %dx%d: pairFn called %d times, want %d", n, n, calls, n*n)
			}
			if elapsed > 200*time.Millisecond {
				t.Fatalf("dense %dx%d took %v, want <200ms", n, n, elapsed)
			}

			// Immediate zero-partner refusal on left (ri == 0 has no partner).
			callsLeft := 0
			if _, okL := matchBipartiteOutcomes(n, n, func(ri, lj int) mysqlBipartiteOutcome {
				callsLeft++
				if ri == 0 {
					return mysqlBipartiteOutcome{matched: false}
				}
				return mysqlBipartiteOutcome{matched: true}
			}, nil); okL {
				t.Fatalf("zero-partner left (%d): want false, got true", n)
			}
			if callsLeft != n {
				t.Fatalf("zero-partner left (%d): stopped after %d checks, want immediate stop at %d", n, callsLeft, n)
			}

			// Immediate zero-partner refusal on right (lj == n-1 has no partner).
			if _, okR := matchBipartiteOutcomes(n, n, func(ri, lj int) mysqlBipartiteOutcome {
				if lj == n-1 {
					return mysqlBipartiteOutcome{matched: false}
				}
				return mysqlBipartiteOutcome{matched: true}
			}, nil); okR {
				t.Fatalf("zero-partner right (%d): want false, got true", n)
			}
		}
	})

	t.Run("pair_check_budget_4096_vs_4097_and_dfs_budget_16384_and_cancel", func(t *testing.T) {
		// 64x64 == 4096 pair checks: fits budget -> matches.
		if _, ok64 := matchBipartiteOutcomes(64, 64, func(ri, lj int) mysqlBipartiteOutcome {
			return mysqlBipartiteOutcome{matched: true}
		}, nil); !ok64 {
			t.Fatal("64x64 (=4096 pair checks) must fit maxBipartitePairChecks and match")
		}
		// 65x65 == 4225 > 4096 pair checks: exceeds budget -> refuses.
		checks65 := 0
		if _, ok65 := matchBipartiteOutcomes(65, 65, func(ri, lj int) mysqlBipartiteOutcome {
			checks65++
			return mysqlBipartiteOutcome{matched: true}
		}, nil); ok65 {
			t.Fatal("65x65 (>4096 pair checks) must refuse on budget exhaustion")
		}
		if checks65 > maxBipartitePairChecks {
			t.Fatalf("65x65 ran %d pair checks, must stop at <= %d", checks65, maxBipartitePairChecks)
		}

		// Canceled callback stops early and refuses.
		callsCancel := 0
		if _, okC := matchBipartiteOutcomes(16, 16, func(ri, lj int) mysqlBipartiteOutcome {
			callsCancel++
			return mysqlBipartiteOutcome{matched: true}
		}, func() bool { return callsCancel >= 10 }); okC {
			t.Fatal("canceled matchBipartiteOutcomes must return false")
		}
		if callsCancel > 12 {
			t.Fatalf("canceled matchBipartiteOutcomes ran %d pair checks, want <=12", callsCancel)
		}

		// Exhaustion of maxBipartiteDFSSteps on an unsatisfiable dense graph
		// (Hall violation: 32 left nodes connect only to 30 right nodes, plus 2
		// other left nodes connect to all 32 so every right node has degree >= 1)
		// must terminate cleanly and refuse.
		const n = 40
		start := time.Now()
		if _, okHall := matchBipartiteOutcomes(n, n, func(ri, lj int) mysqlBipartiteOutcome {
			if ri < n-1 && lj >= n-2 {
				return mysqlBipartiteOutcome{matched: false}
			}
			return mysqlBipartiteOutcome{matched: true}
		}, nil); okHall {
			t.Fatal("Hall-violating bipartite graph must return false")
		}
		if d := time.Since(start); d > 200*time.Millisecond {
			t.Fatalf("Hall-violating 40x40 took %v, want <200ms", d)
		}
	})
}

func TestMySQL_JSONUnorderedArray_Dense16And32AndAppMadeKeys(t *testing.T) {
	recAt := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	opts := dynamicval.Options{RecordedAt: recAt, Now: now}
	leafEval := func(fp, rv, lv string) (dynamicval.Verdict, string) {
		return evaluateMySQLCompoundOrIdentPair(context.Background(), strings.TrimPrefix(fp, "json:"), rv, lv, opts, false)
	}

	// Dense 16 and 32 alike dynamic objects in reversed order: fast match when
	// all amounts match, fast refusal when 1 item's amount changes.
	for _, n := range []int{16, 32} {
		build := func(prefix string, reverse bool, mutateLast bool) string {
			var b strings.Builder
			b.WriteByte('[')
			for i := 0; i < n; i++ {
				if i > 0 {
					b.WriteByte(',')
				}
				idx := i
				if reverse {
					idx = n - 1 - i
				}
				amt := 100
				if mutateLast && idx == n-1 {
					amt = 999
				}
				fmt.Fprintf(&b, `{"id":"%s%012d","amount":%d}`, prefix, idx+1, amt)
			}
			b.WriteByte(']')
			return b.String()
		}
		rec := build("550e8400-e29b-41d4-a716-", false, false)
		liveGood := build("6ba7b810-9dad-41d1-80b4-", true, false)
		liveBad := build("6ba7b810-9dad-41d1-80b4-", true, true)

		start := time.Now()
		vGood, rGood := sameJSONStringValueVerdict(context.Background(), rec, liveGood, true, leafEval)
		if vGood != dynamicval.VerdictAppMinted {
			t.Fatalf("dense %d alike items: got (%v, %q), want VerdictAppMinted", n, vGood, rGood)
		}
		vBad, _ := sameJSONStringValueVerdict(context.Background(), rec, liveBad, true, leafEval)
		if vBad != dynamicval.VerdictDifferent {
			t.Fatalf("dense %d alike items with 1 changed amount: got %v, want VerdictDifferent", n, vBad)
		}
		if d := time.Since(start); d > 500*time.Millisecond {
			t.Fatalf("dense %d alike items match+refuse took %v, want <500ms", n, d)
		}
	}

	// Structural JSON vs plain text MUST be refused.
	if v, r := evaluateMySQLCompoundOrIdentPair(context.Background(), "payload", `{"a":1}`, "plain text", opts, false); v != dynamicval.VerdictDifferent || r != "json_vs_plain_text" {
		t.Fatalf("json_vs_plain_text: got (%v, %q), want (VerdictDifferent, json_vs_plain_text)", v, r)
	}

	// Point 49(c): App-made JSON object key name served; business key or
	// changed value under app-made key refused.
	vKeyGood, rKeyGood := sameJSONStringValueVerdict(
		context.Background(),
		`{"550e8400-e29b-41d4-a716-446655440001":{"qty":2}}`,
		`{"6ba7b810-9dad-41d1-80b4-00c04fd43002":{"qty":2}}`,
		true, leafEval,
	)
	if vKeyGood != dynamicval.VerdictAppMinted {
		t.Fatalf("app-made UUID JSON key: got (%v, %q), want VerdictAppMinted", vKeyGood, rKeyGood)
	}
	vKeyBadVal, _ := sameJSONStringValueVerdict(
		context.Background(),
		`{"550e8400-e29b-41d4-a716-446655440001":{"qty":2}}`,
		`{"6ba7b810-9dad-41d1-80b4-00c04fd43002":{"qty":9}}`,
		true, leafEval,
	)
	if vKeyBadVal != dynamicval.VerdictDifferent {
		t.Fatalf("app-made UUID JSON key with changed qty: got %v, want VerdictDifferent", vKeyBadVal)
	}
	vKeyBizDiff, _ := sameJSONStringValueVerdict(
		context.Background(),
		`{"price":2}`,
		`{"cost":2}`,
		true, leafEval,
	)
	if vKeyBizDiff != dynamicval.VerdictDifferent {
		t.Fatalf("different business JSON key price vs cost: got %v, want VerdictDifferent", vKeyBizDiff)
	}
}

func TestMySQLValueHasClockDistanceMismatch_Strict60sExplicitAndNaive(t *testing.T) {
	t.Run("explicit_zone_minus_1h_refused", func(t *testing.T) {
		recAt := time.Date(2026, 12, 24, 10, 0, 7, 0, time.UTC)
		now := time.Date(2026, 12, 24, 13, 0, 7, 0, time.UTC)
		opts := dynamicval.Options{RecordedAt: recAt, Now: now, ClockZonePin: dynamicval.NewClockZonePin()}
		if !mysqlValueHasClockDistanceMismatch(nil, "2026-12-24T09:00:07Z", "2026-12-24T13:00:07Z", opts, true, true, false) {
			t.Fatal("explicit-zone -1h inside-test write must be flagged as clock distance mismatch")
		}
	})

	t.Run("naive_minus_3m_refused", func(t *testing.T) {
		recAt := time.Date(2026, 12, 24, 10, 0, 7, 0, time.UTC)
		now := time.Date(2026, 12, 24, 13, 0, 7, 0, time.UTC)
		opts := dynamicval.Options{RecordedAt: recAt, Now: now, ClockZonePin: dynamicval.NewClockZonePin()}
		if !mysqlValueHasClockDistanceMismatch(nil, "2026-12-24 09:57:07", "2026-12-24 13:00:07", opts, true, true, false) {
			t.Fatal("naive -3m inside-test write must be flagged as clock distance mismatch")
		}
	})

	t.Run("pinned_cross_zone_60s_allowed_minus_3m_refused", func(t *testing.T) {
		recAt := time.Date(2026, 12, 25, 10, 0, 7, 0, time.UTC)
		now := time.Date(2026, 12, 26, 10, 0, 7, 0, time.UTC)
		pin := dynamicval.NewClockZonePin()
		pin.TryPin(22, 0)
		opts := dynamicval.Options{RecordedAt: recAt, Now: now, ClockZonePin: pin}
		if mysqlValueHasClockDistanceMismatch(nil, "2026-12-25 15:30:37", "2026-12-26 10:00:07", opts, true, true, false) {
			t.Fatal("pinned Kolkata->UTC within 60s must be allowed")
		}
		if !mysqlValueHasClockDistanceMismatch(nil, "2026-12-25 15:27:07", "2026-12-26 10:00:07", opts, true, true, false) {
			t.Fatal("pinned Kolkata->UTC -3m repeat must be refused")
		}
	})

	t.Run("real_dst_60s_allowed_minus_3m_refused", func(t *testing.T) {
		recAt := time.Date(2026, 10, 20, 14, 0, 7, 0, time.UTC)
		now := time.Date(2026, 12, 26, 14, 0, 7, 0, time.UTC)
		opts := dynamicval.Options{RecordedAt: recAt, Now: now, ClockZonePin: dynamicval.NewClockZonePin()}
		if mysqlValueHasClockDistanceMismatch(nil, "2026-10-20 10:00:37", "2026-12-26 09:00:07", opts, true, true, false) {
			t.Fatal("NY Oct->Dec DST within 60s must be allowed")
		}
		if !mysqlValueHasClockDistanceMismatch(nil, "2026-10-20 09:57:07", "2026-12-26 09:00:07", opts, true, true, false) {
			t.Fatal("NY Oct->Dec DST -3m repeat must be refused")
		}
	})
}

type keptExactJSONTestDb struct {
	*exactMatchingOnlyMySQLDb
	kept map[any]any
}

func (k *keptExactJSONTestDb) Keep(slot any, mk func() any) (any, bool) {
	if k.kept == nil {
		k.kept = make(map[any]any)
	}
	if v, ok := k.kept[slot]; ok {
		return v, true
	}
	v := mk()
	k.kept[slot] = v
	return v, true
}

func TestMySQL_ReadvEvalTier_UnservedFirstBoundedEvals(t *testing.T) {
	liveNow := time.Now().UTC().Truncate(time.Second)
	baseRec := liveNow.Add(-24 * time.Hour)
	cands := make([]*models.Mock, 512)
	for i := range cands {
		ts := baseRec.Add(time.Duration(i) * 25 * time.Millisecond)
		q := fmt.Sprintf(
			"SELECT CONCAT(v, ' recorded ', DATE_FORMAT(SYSDATE(3), '%%H:%%i:%%s.%%f')) FROM price WHERE item = 'desk-3' AND since < '%s'",
			ts.Format("2006-01-02 15:04:05.000"),
		)
		m := &models.Mock{
			Name: fmt.Sprintf("readv-%03d", i),
			Kind: models.MySQL,
			Spec: models.MockSpec{
				ReqTimestampMock: ts,
				MySQLRequests:    []mysql.Request{comQueryReq(q)},
				MySQLResponses:   []mysql.Response{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Type: "TextResultSet"}}}},
			},
		}
		m.TestModeInfo.Lifetime = models.LifetimePerTest
		m.TestModeInfo.IsFiltered = true
		cands[i] = m
	}

	mm := &keptExactJSONTestDb{exactMatchingOnlyMySQLDb: newExactJSONTestDb(cands, liveNow)}
	for i := 0; i < 400; i++ {
		markMySQLMockServedInReplay(mm, cands[i], false, true, false)
	}

	liveTS := liveNow.Add(5 * time.Second).Format("2006-01-02 15:04:05.000")
	liveSQL := fmt.Sprintf(
		"SELECT CONCAT(v, ' recorded ', DATE_FORMAT(SYSDATE(3), '%%H:%%i:%%s.%%f')) FROM price WHERE item = 'desk-3' AND since < '%s'",
		liveTS,
	)
	liveReq := comQueryReq(liveSQL)
	gate := newStrictGate(nil, zap.NewNop(), comQuery, &liveReq.PacketBundle, -1, liveSQL, nil)

	// 400 mocks already served, 112 unserved: must pick readv-400 (first unserved
	// in recorded order) in O(1) evaluations rather than re-evaluating all 400
	// already-served recordings first.
	verdicts := make(map[*models.Mock]gateVerdict)
	pick := pickExcusedMySQLMockWithOpts(context.Background(), zap.NewNop(), mm, gate, &verdicts, nil, cands, nil, liveSQL, liveReq, false, false)
	if pick.mock == nil || pick.mock.Name != "readv-400" {
		t.Fatalf("expected first unserved readv-400, got %v", pick.mock)
	}
	if len(verdicts) > 2 {
		t.Fatalf("evalTier must skip already-served readv prefix in O(1): evaluated %d mocks (want <= 2)", len(verdicts))
	}

	// Mark the remaining 112 mocks served too: all 512 served must wrap cleanly
	// to readv-0 (first recorded) in O(1) evaluations rather than scanning all 512.
	for i := 400; i < len(cands); i++ {
		markMySQLMockServedInReplay(mm, cands[i], false, true, false)
	}
	verdictsAllServed := make(map[*models.Mock]gateVerdict)
	pickAll := pickExcusedMySQLMockWithOpts(context.Background(), zap.NewNop(), mm, gate, &verdictsAllServed, nil, cands, nil, liveSQL, liveReq, false, false)
	if pickAll.mock == nil || pickAll.mock.Name != "readv-000" {
		t.Fatalf("all-served wrap: expected readv-000, got %v", pickAll.mock)
	}
	if len(verdictsAllServed) > 2 {
		t.Fatalf("all-served wrap must stop in O(1): evaluated %d mocks (want <= 2)", len(verdictsAllServed))
	}

	// Never-recorded business key (item='nonexistent') must still be refused (zero refusal change).
	badSQL := fmt.Sprintf(
		"SELECT CONCAT(v, ' recorded ', DATE_FORMAT(SYSDATE(3), '%%H:%%i:%%s.%%f')) FROM price WHERE item = 'nonexistent' AND since < '%s'",
		liveTS,
	)
	badReq := comQueryReq(badSQL)
	badGate := newStrictGate(nil, zap.NewNop(), comQuery, &badReq.PacketBundle, -1, badSQL, nil)
	badVerdicts := make(map[*models.Mock]gateVerdict)
	badPick := pickExcusedMySQLMockWithOpts(context.Background(), zap.NewNop(), mm, badGate, &badVerdicts, nil, cands, nil, badSQL, badReq, false, false)
	if badPick.mock != nil {
		t.Fatalf("never-recorded item=nonexistent must be refused, got %s", badPick.mock.Name)
	}
}
