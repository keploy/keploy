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
	"go.uber.org/zap"
)

type b2ProbeCase struct {
	name     string
	req      mysql.Request
	wantName string
}

// buildB2MySQLFixture builds a session-tier MySQL pool exercising NO-SURPRISES
// B2 (twins >30s outside an active test window) plus literal-drift, DML AST
// drift, named COM_STMT_EXECUTE, and earlier-off-heap exact twin tie-breaking.
func buildB2MySQLFixture() (pool []*models.Mock, winStart, winEnd time.Time, cases []b2ProbeCase, dctx *wire.DecodeContext) {
	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	winStart = base
	winEnd = base.Add(500 * time.Millisecond)

	const stmtSQL = "SELECT payload FROM b2_stmt WHERE k = ?"
	const fillerCount = 120

	// 1. Pinned PREPARE for statement 7 recorded at boot (-90s).
	pool = append(pool, diffPrepareMock("b2-prep-7", "c1", stmtSQL, 7, base.Add(-90*time.Second)))

	// 2. Earlier off-heap exact twins (>30s before active test window).
	pool = append(pool, diffMock(
		"b2-exact-early-45s", "c1",
		[]mysql.Request{queryReq("SELECT payload FROM b2_exact_early WHERE id = 42")},
		base.Add(-45*time.Second), models.LifetimeSession, "mocks",
	))
	execTwin := executeReq(7, "alpha")
	execTwin.SetStoredQuery(stmtSQL)
	pool = append(pool, diffMock(
		"b2-exec-early-45s", "c1",
		[]mysql.Request{execTwin},
		base.Add(-45*time.Second), models.LifetimeSession, "mocks",
	))

	// 3. Non-DML literal-drift COM_QUERY twin (60s before active test).
	pool = append(pool, diffMock(
		"b2-literal-drift-60s", "c1",
		[]mysql.Request{queryReq("SELECT payload FROM b2_drift WHERE req_id = 'rec-111'")},
		base.Add(-60*time.Second), models.LifetimeSession, "mocks",
	))

	// 4. DML AST-drift COM_QUERY twin (60s before active test).
	pool = append(pool, diffMock(
		"b2-dml-drift-60s", "c1",
		[]mysql.Request{queryReq("INSERT INTO b2_audit (id, tag) VALUES (1, 'rec')")},
		base.Add(-60*time.Second), models.LifetimeSession, "mocks",
	))

	// 5. Tie-breaker pair: identical exact query at -60s AND inside active test (+100ms).
	pool = append(pool, diffMock(
		"b2-tie-early-60s", "c1",
		[]mysql.Request{queryReq("SELECT v FROM b2_tiebreak WHERE k = 1")},
		base.Add(-60*time.Second), models.LifetimeSession, "mocks",
	))
	pool = append(pool, diffMock(
		"b2-tie-in-window", "c1",
		[]mysql.Request{queryReq("SELECT v FROM b2_tiebreak WHERE k = 1")},
		base.Add(100*time.Millisecond), models.LifetimeSession, "mocks",
	))

	// 6. Filler session queries spread across [-120s, +120s] to force eviction under tight budget.
	for i := 0; i < fillerCount; i++ {
		ts := base.Add(-120*time.Second + time.Duration(i)*2*time.Second)
		pool = append(pool, diffMock(
			fmt.Sprintf("b2-filler-%03d", i), "c1",
			[]mysql.Request{queryReq(fmt.Sprintf("SELECT pad FROM b2_filler WHERE id = %d", i))},
			ts, models.LifetimeSession, "mocks",
		))
	}

	// 7. Later off-heap exact twin (>30s after active test window).
	pool = append(pool, diffMock(
		"b2-exact-late-45s", "c1",
		[]mysql.Request{queryReq("SELECT payload FROM b2_exact_late WHERE id = 99")},
		base.Add(45*time.Second), models.LifetimeSession, "mocks",
	))

	liveExec := executeReq(7, "alpha")
	cases = []b2ProbeCase{
		{
			name:     "exact_query_early_45s",
			req:      queryReq("SELECT payload FROM b2_exact_early WHERE id = 42"),
			wantName: "b2-exact-early-45s",
		},
		{
			name:     "exact_query_late_45s",
			req:      queryReq("SELECT payload FROM b2_exact_late WHERE id = 99"),
			wantName: "b2-exact-late-45s",
		},
		{
			name:     "named_execute_early_45s",
			req:      liveExec,
			wantName: "b2-exec-early-45s",
		},
		{
			name:     "literal_drift_non_dml_60s",
			req:      queryReq("SELECT payload FROM b2_drift WHERE req_id = 'live-999'"),
			wantName: "b2-literal-drift-60s",
		},
		{
			name:     "dml_ast_drift_60s",
			req:      queryReq("INSERT INTO b2_audit (id, tag) VALUES (999, 'live')"),
			wantName: "b2-dml-drift-60s",
		},
		{
			name:     "tiebreak_in_window_vs_early_60s",
			req:      queryReq("SELECT v FROM b2_tiebreak WHERE k = 1"),
			wantName: "b2-tie-in-window", // active test window prefers in-window twin
		},
	}

	dctx = &wire.DecodeContext{
		PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{
			7: {StatementID: 7, NumParams: 1},
		},
		StmtIDToQuery: map[uint32]string{7: stmtSQL},
		NextStmtID:    100,
	}
	return pool, winStart, winEnd, cases, dctx
}

// TestB2MySQLTwinOutsideActiveTestWindow_Baseline establishes the ground-truth
// unlimited answers for the B2 probe cases (active test window open, twins >30s
// outside the window) on the v3.9.38 pins. Once the v2 window is wired, the
// forced-eviction arm MUST return identical served mock IDs on every row.
func TestB2MySQLTwinOutsideActiveTestWindow_Baseline(t *testing.T) {
	pool, winStart, winEnd, cases, dctx := buildB2MySQLFixture()
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()

	copies := make([]*models.Mock, len(pool))
	for i, m := range pool {
		copies[i] = m.DeepCopy()
	}
	mm.SetMocksWithWindow(nil, copies, winStart, winEnd)
	mm.SetCurrentTestWindow(winStart, winEnd)

	ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, ok, miss, err := replayer.MatchCommandForTest(ctx, zap.NewNop(), tc.req, mm, dctx, nil, false)
			if err != nil {
				t.Fatalf("MatchCommandForTest err: %v", err)
			}
			if !ok || resp == nil {
				t.Fatalf("expected match %q, got miss=%s", tc.wantName, miss)
			}
			if resp.Payload != tc.wantName {
				t.Fatalf("served mock = %q, want %q", resp.Payload, tc.wantName)
			}
		})
	}
}
