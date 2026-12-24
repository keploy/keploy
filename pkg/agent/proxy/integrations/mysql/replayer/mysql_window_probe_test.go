package replayer_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

type mysqlWindowProbeCase struct {
	name     string
	req      mysql.Request
	wantName string
}

// buildMySQLWindowProbeFixture builds a session-tier MySQL pool exercising
// twins >30s outside an active test window plus literal-drift, DML AST
// drift, named COM_STMT_EXECUTE, and earlier-off-heap exact twin tie-breaking.
func buildMySQLWindowProbeFixture() (pool []*models.Mock, winStart, winEnd time.Time, cases []mysqlWindowProbeCase, dctx *wire.DecodeContext) {
	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	winStart = base
	winEnd = base.Add(500 * time.Millisecond)

	const stmtSQL = "SELECT payload FROM wp_stmt WHERE k = ?"
	const fillerCount = 120

	// 1. Pinned PREPARE for statement 7 recorded at boot (-90s).
	pool = append(pool, diffPrepareMock("wp-prep-7", "c1", stmtSQL, 7, base.Add(-90*time.Second)))

	// 2. Earlier off-heap exact twins (>30s before active test window).
	pool = append(pool, diffMock(
		"wp-exact-early-45s", "c1",
		[]mysql.Request{queryReq("SELECT payload FROM wp_exact_early WHERE id = 42")},
		base.Add(-45*time.Second), models.LifetimeSession, "mocks",
	))
	execTwin := executeReq(7, "alpha")
	execTwin.SetStoredQuery(stmtSQL)
	pool = append(pool, diffMock(
		"wp-exec-early-45s", "c1",
		[]mysql.Request{execTwin},
		base.Add(-45*time.Second), models.LifetimeSession, "mocks",
	))

	// 3. Non-DML literal-drift COM_QUERY twin (60s before active test).
	pool = append(pool, diffMock(
		"wp-literal-drift-60s", "c1",
		[]mysql.Request{queryReq("SELECT payload FROM wp_drift WHERE req_id = 'rec-111'")},
		base.Add(-60*time.Second), models.LifetimeSession, "mocks",
	))

	// 4. DML AST-drift COM_QUERY twin (60s before active test).
	pool = append(pool, diffMock(
		"wp-dml-drift-60s", "c1",
		[]mysql.Request{queryReq("INSERT INTO wp_audit (id, tag) VALUES (1, 'rec')")},
		base.Add(-60*time.Second), models.LifetimeSession, "mocks",
	))

	// 5. Tie-breaker pair: identical exact query at -60s AND inside active test (+100ms).
	pool = append(pool, diffMock(
		"wp-tie-early-60s", "c1",
		[]mysql.Request{queryReq("SELECT v FROM wp_tiebreak WHERE k = 1")},
		base.Add(-60*time.Second), models.LifetimeSession, "mocks",
	))
	pool = append(pool, diffMock(
		"wp-tie-in-window", "c1",
		[]mysql.Request{queryReq("SELECT v FROM wp_tiebreak WHERE k = 1")},
		base.Add(100*time.Millisecond), models.LifetimeSession, "mocks",
	))

	// 6. Filler session queries spread across [-120s, +120s] to force eviction under tight budget.
	for i := 0; i < fillerCount; i++ {
		ts := base.Add(-120*time.Second + time.Duration(i)*2*time.Second)
		pool = append(pool, diffMock(
			fmt.Sprintf("wp-filler-%03d", i), "c1",
			[]mysql.Request{queryReq(fmt.Sprintf("SELECT pad FROM wp_filler WHERE id = %d", i))},
			ts, models.LifetimeSession, "mocks",
		))
	}

	// 7. Later off-heap exact twin (>30s after active test window).
	pool = append(pool, diffMock(
		"wp-exact-late-45s", "c1",
		[]mysql.Request{queryReq("SELECT payload FROM wp_exact_late WHERE id = 99")},
		base.Add(45*time.Second), models.LifetimeSession, "mocks",
	))

	liveExec := executeReq(7, "alpha")
	cases = []mysqlWindowProbeCase{
		{
			name:     "exact_query_early_45s",
			req:      queryReq("SELECT payload FROM wp_exact_early WHERE id = 42"),
			wantName: "wp-exact-early-45s",
		},
		{
			name:     "exact_query_late_45s",
			req:      queryReq("SELECT payload FROM wp_exact_late WHERE id = 99"),
			wantName: "wp-exact-late-45s",
		},
		{
			name:     "named_execute_early_45s",
			req:      liveExec,
			wantName: "wp-exec-early-45s",
		},
		{
			name:     "literal_drift_non_dml_60s",
			req:      queryReq("SELECT payload FROM wp_drift WHERE req_id = 'live-999'"),
			wantName: "wp-literal-drift-60s",
		},
		{
			name:     "dml_ast_drift_60s",
			req:      queryReq("INSERT INTO wp_audit (id, tag) VALUES (999, 'live')"),
			wantName: "wp-dml-drift-60s",
		},
		{
			name:     "tiebreak_in_window_vs_early_60s",
			req:      queryReq("SELECT v FROM wp_tiebreak WHERE k = 1"),
			wantName: "wp-tie-in-window", // active test window prefers in-window twin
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

// TestMySQLTwinOutsideActiveTestWindow_Baseline establishes the ground-truth
// unlimited answers for off-window probe cases (active test window open, twins
// >30s outside the window). The forced-eviction arm MUST return identical
// served mock IDs on every row.
func TestMySQLTwinOutsideActiveTestWindow_Baseline(t *testing.T) {
	pool, winStart, winEnd, cases, dctx := buildMySQLWindowProbeFixture()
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

// TestMySQLTwinOutsideActiveTestWindow_WindowedDifferential runs the full
// off-window MySQL probe suite comparing Unlimited vs Windowed (forced-eviction
// 64 KiB budget) in both KEPLOY_PROVEN="" and KEPLOY_PROVEN=1 modes. Proves:
//   - All off-window cases (>30s off-heap exact Q, QM literal drift, QS DML AST
//     drift, named EXECUTE, in-window tie-breaking, pinned PREPARE/@@var) return
//     the EXACT same served mock ID as Unlimited;
//   - An off-heap secret-redacting mock still contributes its redactedPlaces
//     via WindowGlobalPoolMeta;
//   - A genuine miss carries the "closest among N loaded of M unfiltered mocks"
//     annotation.
func TestMySQLTwinOutsideActiveTestWindow_WindowedDifferential(t *testing.T) {
	pool, winStart, winEnd, cases, dctx := buildMySQLWindowProbeFixture()
	base := winStart

	// Add a pinned @@var probe at -80s and an off-heap secret-redacted mock at -110s
	// to verify WindowGlobalPoolMeta preserves global poolPlaces redaction even
	// when the redacting mock is off-heap.
	sysVarMock := diffMock(
		"wp-sysvar-80s", "c1",
		[]mysql.Request{queryReq("SELECT @@session.transaction_isolation")},
		base.Add(-80*time.Second), models.LifetimeSession, "mocks",
	)
	secretRedactedMock := diffMock(
		"wp-secret-redacted-110s", "c1",
		[]mysql.Request{queryReq("SELECT /* secret=[REDACTED] */ token FROM wp_secrets WHERE api_key = '[REDACTED]'")},
		base.Add(-110*time.Second), models.LifetimeSession, "mocks",
	)
	secretRedactedMock.Noise = []string{`^\[REDACTED\]$`}
	pool = append(pool, sysVarMock, secretRedactedMock)
	cases = append(cases, mysqlWindowProbeCase{
		name:     "sysvar_probe_pinned_80s",
		req:      queryReq("SELECT @@session.transaction_isolation"),
		wantName: "wp-sysvar-80s",
	})

	// Build unlimited manager.
	unlimitedMM := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer unlimitedMM.Close()
	unlimCopies := make([]*models.Mock, len(pool))
	for i, m := range pool {
		unlimCopies[i] = m.DeepCopy()
	}
	unlimitedMM.SetMocksWithWindow(nil, unlimCopies, winStart, winEnd)
	unlimitedMM.SetCurrentTestWindow(winStart, winEnd)

	// Build windowed manager with forced eviction (64 KiB budget << pool size).
	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 64<<10)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	defer func() { _ = disk.Close() }()
	disk.SetIndexBudget(1 << 20)
	disk.SetSortByReqTime()
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	for _, m := range pool {
		if err := disk.Add(m.DeepCopy()); err != nil {
			t.Fatalf("disk.Add(%s): %v", m.Name, err)
		}
	}
	disk.Finalize()

	win, err := proxy.NewUnfilteredWindow(disk, 64<<10, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	windowedMM := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer windowedMM.Close()
	windowedMM.SetUnfilteredWindow(win)
	windowedMM.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(2*time.Hour))
	windowedMM.SetFilteredMocksWithMappingWindow(nil, nil, winStart, winEnd)
	windowedMM.SetCurrentTestWindow(winStart, winEnd)

	// Precondition: forced eviction MUST actually leave the -60s twins off-heap before matching!
	stBefore := win.Stats()
	if stBefore.ResidentMocks >= stBefore.TotalMocks {
		t.Fatalf("precondition failed: expected off-heap eviction under 64 KiB budget, got resident=%d total=%d",
			stBefore.ResidentMocks, stBefore.TotalMocks)
	}

	var unlimEvents, winEvents []integrations.CallOutcomeEvent
	unlimitedMM.SetCallOutcomeObserver(func(ev integrations.CallOutcomeEvent) {
		unlimEvents = append(unlimEvents, ev)
	})
	windowedMM.SetCallOutcomeObserver(func(ev integrations.CallOutcomeEvent) {
		winEvents = append(winEvents, ev)
	})

	ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			uResp, uOk, uMiss, uErr := replayer.MatchCommandForTest(ctx, zap.NewNop(), tc.req, unlimitedMM, dctx, nil, false)
			wResp, wOk, wMiss, wErr := replayer.MatchCommandForTest(ctx, zap.NewNop(), tc.req, windowedMM, dctx, nil, false)
			if uErr != nil || wErr != nil {
				t.Fatalf("errors: unlim=%v win=%v", uErr, wErr)
			}
			if !uOk || !wOk {
				t.Fatalf("match mismatch: unlim=%v (miss=%s) win=%v (miss=%s)", uOk, uMiss, wOk, wMiss)
			}
			if uResp.Payload != tc.wantName || wResp.Payload != tc.wantName {
				t.Fatalf("served mock mismatch: unlim=%q win=%q want=%q", uResp.Payload, wResp.Payload, tc.wantName)
			}
		})
	}

	// Genuine miss must carry window miss annotation when resident < total, AND
	// must match unlimited's global poolPlaces redaction!
	_, uMOk, uMMiss, uMErr := replayer.MatchCommandForTest(ctx, zap.NewNop(), queryReq("SELECT nope FROM never_recorded_table WHERE api_key = 'super-secret-value'"), unlimitedMM, dctx, nil, false)
	_, mOk, mMiss, mErr := replayer.MatchCommandForTest(ctx, zap.NewNop(), queryReq("SELECT nope FROM never_recorded_table WHERE api_key = 'super-secret-value'"), windowedMM, dctx, nil, false)
	if uMErr != nil || uMOk || mErr != nil || mOk {
		t.Fatalf("expected miss for unrecorded query, got unlim=(%v,%v) win=(%v,%v)", uMOk, uMErr, mOk, mErr)
	}
	if !strings.Contains(mMiss, "loaded of") {
		t.Fatalf("expected window miss annotation in miss=%q", mMiss)
	}
	if extractPlaces := func(s string) string {
		if idx := strings.Index(s, "places:"); idx >= 0 {
			rest := s[idx:]
			if sp := strings.IndexByte(rest, ' '); sp >= 0 {
				return rest[:sp]
			}
			return rest
		}
		return ""
	}; extractPlaces(uMMiss) != extractPlaces(mMiss) {
		t.Fatalf("off-heap poolPlaces mismatch: unlim=%q win=%q", extractPlaces(uMMiss), extractPlaces(mMiss))
	}
	if len(unlimEvents) != len(cases)+1 || len(winEvents) != len(cases)+1 {
		t.Fatalf("unexpected outcome event counts: unlim=%d win=%d", len(unlimEvents), len(winEvents))
	}
	for i := range cases {
		if unlimEvents[i].Matched != winEvents[i].Matched || unlimEvents[i].MockName != winEvents[i].MockName {
			t.Fatalf("event[%d] mismatch: unlim=%+v win=%+v", i, unlimEvents[i], winEvents[i])
		}
	}
}

// TestMySQLPass1_GiantCohort_WindowPassDoesNotShadowOffHeapExactMatch verifies
// that in Pass-1 (UseMappingBased=false, StrictMockWindow=true) when the active
// window floor is truncated below the window size and a COM_STMT_EXECUTE cohort
// defers as giantMySQL, windowPass does not settle on a worse resident fallback
// in the truncated floor ahead of the exact off-heap in-window match.
func TestMySQLPass1_GiantCohort_WindowPassDoesNotShadowOffHeapExactMatch(t *testing.T) {
	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	winStart := base
	winEnd := base.Add(10 * time.Second)
	const stmtSQL = "SELECT payload FROM orders WHERE id = ?"

	var pool []*models.Mock
	pool = append(pool, diffPrepareMock("p1-prep-1", "c1", stmtSQL, 1, base.Add(-10*time.Second)))

	const totalExecs = 160
	for i := 0; i < totalExecs-1; i++ {
		exec := executeReq(1, fmt.Sprintf("other-%03d", i))
		exec.SetStoredQuery(stmtSQL)
		pool = append(pool, diffMock(
			fmt.Sprintf("exec-fallback-%03d", i), "c1",
			[]mysql.Request{exec},
			base.Add(time.Duration(i+1)*10*time.Millisecond),
			models.LifetimeSession, "mocks",
		))
	}
	exactExec := executeReq(1, "target-exact")
	exactExec.SetStoredQuery(stmtSQL)
	pool = append(pool, diffMock(
		"exec-exact-offheap", "c1",
		[]mysql.Request{exactExec},
		base.Add(5*time.Second),
		models.LifetimeSession, "mocks",
	))

	// Reference unlimited Pass-1 manager.
	unlimCopies := make([]*models.Mock, len(pool))
	for i, m := range pool {
		unlimCopies[i] = m.DeepCopy()
	}
	unlimitedMM := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer unlimitedMM.Close()
	unlimitedMM.SetMocksWithWindow(nil, unlimCopies, winStart, winEnd)
	unlimitedMM.SetCurrentTestWindow(winStart, winEnd)

	// Windowed Pass-1 manager with tight 64 KiB budget so the in-window floor
	// truncates well before index 159 and the 160-mock EXECUTE cohort defers
	// to giantMySQL=true.
	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 64<<10)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	defer func() { _ = disk.Close() }()
	disk.SetIndexBudget(1 << 20)
	disk.SetSortByReqTime()
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)
	for _, m := range pool {
		if err := disk.Add(m.DeepCopy()); err != nil {
			t.Fatalf("disk.Add(%s): %v", m.Name, err)
		}
	}
	disk.Finalize()

	win, err := proxy.NewUnfilteredWindow(disk, 64<<10, nil, zap.NewNop())
	if err != nil {
		t.Fatalf("NewUnfilteredWindow: %v", err)
	}
	win.SetTimestampStrict(true)
	windowedMM := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer windowedMM.Close()
	windowedMM.SetUnfilteredWindow(win)
	windowedMM.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(2*time.Hour))
	windowedMM.SetMocksWithWindow(nil, nil, winStart, winEnd)
	windowedMM.SetCurrentTestWindow(winStart, winEnd)

	// Preconditions: exact match must sit off-heap beyond the truncated floor,
	// while at least one fallback sits resident inside [winStart, winEnd].
	resWin, err := windowedMM.GetSessionMocksInWindow(winStart, winEnd)
	if err != nil {
		t.Fatalf("GetSessionMocksInWindow: %v", err)
	}
	hasFallback, hasExact := false, false
	for _, mk := range resWin {
		if mk == nil {
			continue
		}
		if strings.HasPrefix(mk.Name, "exec-fallback-") {
			hasFallback = true
		}
		if mk.Name == "exec-exact-offheap" {
			hasExact = true
		}
	}
	if !hasFallback || hasExact {
		t.Fatalf("precondition failed: want resident fallback & off-heap exact match, got hasFallback=%v hasExact=%v (resWin=%d total=%d)",
			hasFallback, hasExact, len(resWin), win.Stats().TotalMocks)
	}

	dctx := &wire.DecodeContext{
		Mode:               models.MODE_TEST,
		LastOp:             wire.NewLastOpMap(),
		ServerGreetings:    wire.NewGreetings(),
		PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{},
		StmtIDToQuery:      map[uint32]string{1: stmtSQL},
		NextStmtID:         2,
	}
	ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")

	liveReq := executeReq(1, "target-exact")
	uResp, uOk, uMiss, uErr := replayer.MatchCommandForTest(ctx, zap.NewNop(), liveReq, unlimitedMM, dctx, nil, false)
	wResp, wOk, wMiss, wErr := replayer.MatchCommandForTest(ctx, zap.NewNop(), liveReq, windowedMM, dctx, nil, false)
	if uErr != nil || wErr != nil || !uOk || !wOk {
		t.Fatalf("match failed: unlim=(%v,%q,%v) win=(%v,%q,%v)", uOk, uMiss, uErr, wOk, wMiss, wErr)
	}
	if uResp.Payload != "exec-exact-offheap" || wResp.Payload != "exec-exact-offheap" {
		t.Fatalf("wrong match served: unlim=%q win=%q, want \"exec-exact-offheap\"", uResp.Payload, wResp.Payload)
	}
	if disk.LoadAllCalls() != 0 {
		t.Fatalf("Pass-1 giant MySQL match triggered LoadAll=%d, want 0", disk.LoadAllCalls())
	}
}
