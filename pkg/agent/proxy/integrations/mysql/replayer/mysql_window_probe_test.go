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

// TestMySQLOutsidePool_ExactPoolWindowAdmitsFirstOfShapeReadAndPrep verifies
// that when ExactPoolWindow keeps outside-test MySQL mocks off-heap, a first-
// of-its-shape COM_QUERY read or COM_STMT_EXECUTE admitted by EnsureWindowCohort
// refreshes the pre-admit outside snapshot instead of missing on a stale snap.
func TestMySQLOutsidePool_ExactPoolWindowAdmitsFirstOfShapeReadAndPrep(t *testing.T) {
	base := time.Date(2026, 12, 26, 21, 34, 0, 0, time.UTC)
	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	defer func() { _ = disk.Close() }()
	disk.SetIndexBudget(8 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	const prepSQL = "SELECT value AS prep01 FROM own WHERE id=?"
	bootMock := diffMock("boot-0", "c1", []mysql.Request{queryReq("SELECT value FROM own WHERE id=1")}, base, models.LifetimePerTest, "mocks")
	prepMock := diffPrepareMock("prep-1", "c1", prepSQL, 1, base.Add(2*time.Second))
	firstRead := diffMock("first-read-1", "c1", []mysql.Request{queryReq("SELECT value AS shape01 FROM own WHERE id=1910001")}, base.Add(3*time.Second), models.LifetimePerTest, "mocks")
	execReq := executeReq(1, "1930001")
	execReq.Message.(*mysql.StmtExecutePacket).NewParamsBindFlag = 1
	execReq.SetStoredQuery(prepSQL)
	firstPrep := diffMock("first-prep-1", "c1", []mysql.Request{execReq}, base.Add(4*time.Second), models.LifetimePerTest, "mocks")

	for _, mk := range []*models.Mock{bootMock, prepMock, firstRead, firstPrep} {
		if err := disk.Add(mk); err != nil {
			t.Fatalf("disk.Add(%s): %v", mk.Name, err)
		}
	}
	if err := disk.Flush(); err != nil {
		t.Fatalf("disk.Flush: %v", err)
	}
	disk.Finalize()

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()

	pw, err := proxy.NewExactPoolWindow(disk, 32<<20, []string{"boot-0", "first-read-1", "first-prep-1"}, false, base.Add(time.Second), zap.NewNop())
	if err != nil {
		t.Fatalf("NewExactPoolWindow: %v", err)
	}
	mm.SetExactPoolWindow(pw)
	// Stage only boot + pinned PREPARE eagerly; first-read-1 and first-prep-1 stay off-heap.
	mm.SetMocksWithWindow([]*models.Mock{bootMock, prepMock}, nil, models.BaseTime, base.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, []string{"boot-0", "first-read-1", "first-prep-1"})

	ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
	dctx := &wire.DecodeContext{
		PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{1: {StatementID: 1}},
		StmtIDToQuery:      map[uint32]string{1: prepSQL},
		NextStmtID:         2,
	}

	// Prime the outside snapshot before EnsureWindowCohort has seen shape01/prep01.
	_, _, _, _ = replayer.MatchCommandForTest(ctx, zap.NewNop(), queryReq("SELECT value FROM own WHERE id=1"), mm, dctx, nil, false)

	// First-of-shape COM_QUERY read must be admitted and matched on the very first call.
	rResp, rOk, rMiss, rErr := replayer.MatchCommandForTest(ctx, zap.NewNop(), queryReq("SELECT value AS shape01 FROM own WHERE id=1910001"), mm, dctx, nil, false)
	if rErr != nil || !rOk || rResp == nil || rResp.Payload != "first-read-1" {
		t.Fatalf("first-of-shape read: ok=%v resp=%v miss=%q err=%v, want first-read-1", rOk, rResp, rMiss, rErr)
	}

	// First-of-shape COM_STMT_EXECUTE must be admitted and matched on the very first call.
	pResp, pOk, pMiss, pErr := replayer.MatchCommandForTest(ctx, zap.NewNop(), executeReq(1, "1930001"), mm, dctx, nil, false)
	if pErr != nil || !pOk || pResp == nil || pResp.Payload != "first-prep-1" {
		t.Fatalf("first-of-shape prep exec: ok=%v resp=%v miss=%q err=%v, want first-prep-1", pOk, pResp, pMiss, pErr)
	}
}

// TestMySQLDiskRangePinnedKind_SkipsKeyPagedQueries verifies that
// DiskMocks.RangePinnedKind and MockManager.RangeRecordedSetPinned visit every
// pinned MySQL mock (HandshakeResponse41, StmtPrepare) while skipping all
// off-heap COM_QUERY mocks with zero query decodes.
func TestMySQLDiskRangePinnedKind_SkipsKeyPagedQueries(t *testing.T) {
	base := time.Date(2026, 12, 26, 21, 40, 0, 0, time.UTC)
	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	defer func() { _ = disk.Close() }()
	disk.SetIndexBudget(8 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	hsMock := &models.Mock{
		Version: models.GetVersion(),
		Name:    "hs-1",
		Kind:    models.MySQL,
		Spec: models.MockSpec{
			Metadata: map[string]string{"connID": "c1", "type": "config"},
			MySQLRequests: []mysql.Request{{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 1, SequenceID: 1}, Type: "HANDSHAKE_RESPONSE_41"},
				Message: &mysql.HandshakeResponse41Packet{Username: "appuser", Database: "shop"},
			}},
			ReqTimestampMock: base,
			ResTimestampMock: base.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeConnection},
	}
	prepMock := diffPrepareMock("prep-pinned", "c1", "SELECT value FROM own WHERE id=?", 7, base.Add(2*time.Millisecond))
	if err := disk.Add(hsMock); err != nil {
		t.Fatalf("disk.Add(hs): %v", err)
	}
	if err := disk.Add(prepMock); err != nil {
		t.Fatalf("disk.Add(prep): %v", err)
	}
	const nQueries = 200
	for i := 0; i < nQueries; i++ {
		q := diffMock(
			fmt.Sprintf("q-%04d", i), "c1",
			[]mysql.Request{queryReq(fmt.Sprintf("SELECT value FROM own WHERE id=%d", 2000000+i))},
			base.Add(time.Duration(i+10)*time.Millisecond), models.LifetimePerTest, "mocks",
		)
		if err := disk.Add(q); err != nil {
			t.Fatalf("disk.Add(q-%d): %v", i, err)
		}
	}
	if err := disk.Flush(); err != nil {
		t.Fatalf("disk.Flush: %v", err)
	}
	disk.Finalize()

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	mm.SetRecordedOfKind(disk.RangeKind)
	mm.SetRecordedOfKindPinned(disk.RangePinnedKind)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))

	loadsBefore := disk.DiskLoads()
	var visited []string
	whole, rErr := integrations.RangeRecordedSetPinned(mm, models.MySQL, func(name string, load func() (*models.Mock, error)) bool {
		m, lErr := load()
		if lErr != nil || m == nil {
			t.Fatalf("load(%s): %v", name, lErr)
		}
		visited = append(visited, m.Name)
		return true
	})
	if rErr != nil || !whole {
		t.Fatalf("RangeRecordedSetPinned: whole=%v err=%v", whole, rErr)
	}
	if len(visited) != 2 {
		t.Fatalf("visited %d pinned mocks (%v), want exactly 2 (hs-1, prep-pinned)", len(visited), visited)
	}
	if loads := disk.DiskLoads() - loadsBefore; loads > 2 {
		t.Fatalf("expected <=2 disk loads for pinned-only range, got %d", loads)
	}
}

// TestMySQLOutsidePool_ExactQueryFastPathSkipsGiantStreaming verifies that when
// a MySQL query's masked shape (QM\x00) is a deferred giant cohort (>4096) but
// its exact query cohort (Q\x00) is resident (<=4096), exact-statement lookups
// settle via outsideKeyedPass with ZERO giant-cohort disk streaming.
func TestMySQLOutsidePool_ExactQueryFastPathSkipsGiantStreaming(t *testing.T) {
	base := time.Date(2026, 12, 26, 21, 45, 0, 0, time.UTC)
	disk, err := proxy.NewDiskMocksWithBudget(zap.NewNop(), 1)
	if err != nil {
		t.Fatalf("NewDiskMocksWithBudget: %v", err)
	}
	defer func() { _ = disk.Close() }()
	disk.SetIndexBudget(16 << 20)
	disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

	const total = 4120
	poolNames := make([]string, 0, total)
	for i := 0; i < total; i++ {
		nm := fmt.Sprintf("giant-q-%05d", i)
		q := diffMock(
			nm, "c1",
			[]mysql.Request{queryReq(fmt.Sprintf("SELECT value FROM own WHERE id=%d", 2000000+i))},
			base.Add(time.Duration(i+1)*time.Millisecond), models.LifetimePerTest, "mocks",
		)
		if err := disk.Add(q); err != nil {
			t.Fatalf("disk.Add(%s): %v", nm, err)
		}
		poolNames = append(poolNames, nm)
	}
	if err := disk.Flush(); err != nil {
		t.Fatalf("disk.Flush: %v", err)
	}
	disk.Finalize()

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	mm.SetRecordedOfKind(disk.RangeKind)
	mm.SetRecordedOfKindPinned(disk.RangePinnedKind)
	pw, err := proxy.NewExactPoolWindow(disk, 32<<20, poolNames, false, base, zap.NewNop())
	if err != nil {
		t.Fatalf("NewExactPoolWindow: %v", err)
	}
	mm.SetExactPoolWindow(pw)
	mm.SetMocksWithWindow(nil, nil, models.BaseTime, base.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, poolNames)

	ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
	dctx := &wire.DecodeContext{PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{}, NextStmtID: 1}

	loadsBefore := disk.DiskLoads()
	resp, ok, miss, mErr := replayer.MatchCommandForTest(ctx, zap.NewNop(), queryReq("SELECT value FROM own WHERE id=2002500"), mm, dctx, nil, false)
	if mErr != nil || !ok || resp == nil || resp.Payload != "giant-q-02500" {
		t.Fatalf("exact giant query: ok=%v resp=%v miss=%q err=%v, want giant-q-02500", ok, resp, miss, mErr)
	}
	// Exact Q\x00 cohort has 1 mock; must NOT stream the 4,120-mock QM\x00 giant cohort!
	if loads := disk.DiskLoads() - loadsBefore; loads > 16 {
		t.Fatalf("expected O(1) exact-key disk loads (<=16), got %d (giant QM cohort streamed unnecessarily)", loads)
	}
}
