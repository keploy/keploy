package replayer

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

type scaleGuardMockDb struct {
	integrations.MockMemDb

	mu                   sync.Mutex
	gen                  uint64
	rev                  uint64
	appNow               time.Time
	mysqlMocks           []*models.Mock
	allMocks             []*models.Mock
	disableKindRange     bool
	exactServingDisabled bool
	knownValues          map[string]bool
	bucket               map[any]any
	restagedHook         map[any]func()

	mysqlScans atomic.Int64
	allScans   atomic.Int64
	revCalls   atomic.Int64
}

func (s *scaleGuardMockDb) RecordedSetGen() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gen
}

func (s *scaleGuardMockDb) ExactServing() bool                            { return !s.exactServingDisabled }
func (s *scaleGuardMockDb) BeforeFirstTest() bool                         { return true }
func (s *scaleGuardMockDb) OutsideTestView() (bool, bool)                 { return true, true }
func (s *scaleGuardMockDb) IsOutsideEveryTestRecording(*models.Mock) bool { return true }

func (s *scaleGuardMockDb) setGen(g uint64) {
	s.mu.Lock()
	s.gen = g
	s.mu.Unlock()
}

func (s *scaleGuardMockDb) OutsidePoolRevision(kind models.Kind) uint64 {
	s.revCalls.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rev
}

func (s *scaleGuardMockDb) setRev(r uint64) {
	s.mu.Lock()
	s.rev = r
	s.mu.Unlock()
}

func (s *scaleGuardMockDb) AppClockNow(real time.Time) (time.Time, bool) {
	s.mu.Lock()
	now := s.appNow
	s.mu.Unlock()
	if now.IsZero() {
		return real, false
	}
	return now, true
}

func (s *scaleGuardMockDb) DynamicValKnownValue(v string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.knownValues[v]
}

func (s *scaleGuardMockDb) DynamicValRecordedValue(string) bool { return false }

func (s *scaleGuardMockDb) CurrentTestWindow() (time.Time, time.Time) {
	return time.Time{}, time.Time{}
}
func (s *scaleGuardMockDb) IsTestWindowActive() bool              { return false }
func (s *scaleGuardMockDb) HasFirstTestFired() bool               { return false }
func (s *scaleGuardMockDb) FirstTestWindowStart() time.Time       { return time.Time{} }
func (s *scaleGuardMockDb) WindowSnapshot() models.WindowSnapshot { return models.WindowSnapshot{} }

func (s *scaleGuardMockDb) Keep(slot any, mk func() any) (any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bucket == nil {
		s.bucket = make(map[any]any)
	}
	if v, ok := s.bucket[slot]; ok {
		return v, true
	}
	v := mk()
	s.bucket[slot] = v
	return v, true
}

func (s *scaleGuardMockDb) WhenRestaged(slot any, release func()) {
	s.mu.Lock()
	if s.restagedHook == nil {
		s.restagedHook = make(map[any]func())
	}
	s.restagedHook[slot] = release
	s.mu.Unlock()
}

func (s *scaleGuardMockDb) fireRestaged(slot any) bool {
	s.mu.Lock()
	fn := s.restagedHook[slot]
	if fn != nil {
		delete(s.restagedHook, slot)
	}
	s.mu.Unlock()
	if fn == nil {
		return false
	}
	fn()
	return true
}

func (s *scaleGuardMockDb) RangeRecordedSet(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	s.mu.Lock()
	disabled := s.disableKindRange
	mocks := append([]*models.Mock(nil), s.mysqlMocks...)
	s.mu.Unlock()
	if disabled {
		return false, nil
	}
	s.mysqlScans.Add(1)
	if kind != models.MySQL {
		return true, nil
	}
	for _, m := range mocks {
		mk := m
		if !visit(mk.Name, func() (*models.Mock, error) { return mk, nil }) {
			break
		}
	}
	return true, nil
}

func (s *scaleGuardMockDb) RangeAllRecordedSet(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	s.allScans.Add(1)
	s.mu.Lock()
	mocks := append([]*models.Mock(nil), s.allMocks...)
	s.mu.Unlock()
	for _, m := range mocks {
		mk := m
		if !visit(mk.Name, func() (*models.Mock, error) { return mk, nil }) {
			break
		}
	}
	return true, nil
}

func (s *scaleGuardMockDb) GetStartupMocks() ([]*models.Mock, error)         { return nil, nil }
func (s *scaleGuardMockDb) GetSessionScopedMocks() ([]*models.Mock, error)   { return nil, nil }
func (s *scaleGuardMockDb) GetPerTestMocksInWindow() ([]*models.Mock, error) { return nil, nil }
func (s *scaleGuardMockDb) GetSessionMocks() ([]*models.Mock, error)         { return nil, nil }
func (s *scaleGuardMockDb) GetFilteredMocks() ([]*models.Mock, error)        { return nil, nil }
func (s *scaleGuardMockDb) GetUnFilteredMocks() ([]*models.Mock, error)      { return nil, nil }

type ephemeralConnDbWrapper struct {
	integrations.MockMemDb
	root            *scaleGuardMockDb
	wrapperRev      uint64
	wrapperRevCalls atomic.Int64
}

func (w *ephemeralConnDbWrapper) RootMockMemDb() integrations.MockMemDb { return w.root }

func (w *ephemeralConnDbWrapper) OutsidePoolRevision(kind models.Kind) uint64 {
	w.wrapperRevCalls.Add(1)
	return w.wrapperRev
}

func scaleGuardQueryReq(sqlText string) mysql.Request {
	return mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Type: comQuery},
			Message: &mysql.QueryPacket{Query: sqlText},
		},
	}
}

func scaleGuardExecReq(sqlText string, params ...mysql.Parameter) mysql.Request {
	req := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Type: comStmtExecute},
			Message: &mysql.StmtExecutePacket{
				StatementID:       1,
				NewParamsBindFlag: 1,
				ParameterCount:    len(params),
				Parameters:        params,
			},
		},
	}
	req.SetStoredQuery(sqlText)
	return req
}

func scaleGuardQueryMock(name, dbName, sqlText string, at time.Time) *models.Mock {
	meta := map[string]string{"type": "mocks"}
	if dbName != "" {
		meta["database"] = dbName
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.MySQL,
		Name:    name,
		Spec: models.MockSpec{
			Metadata:         meta,
			MySQLRequests:    []mysql.Request{scaleGuardQueryReq(sqlText)},
			ReqTimestampMock: at,
		},
	}
}

func scaleGuardExecMock(name, dbName, sqlText string, at time.Time, params ...mysql.Parameter) *models.Mock {
	meta := map[string]string{"type": "mocks"}
	if dbName != "" {
		meta["database"] = dbName
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.MySQL,
		Name:    name,
		Spec: models.MockSpec{
			Metadata:         meta,
			MySQLRequests:    []mysql.Request{scaleGuardExecReq(sqlText, params...)},
			ReqTimestampMock: at,
		},
	}
}

func TestMySQL_LiveAnsweredScaleGuard_OutsideSecondLookWritePayloadClockDrift(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	now := recAt.Add(24 * time.Hour)
	dc := &wire.DecodeContext{Database: "shop"}

	t.Run("com_query_shifted_day_payload_allowed_as_order_only", func(t *testing.T) {
		m := scaleGuardQueryMock("w-day", "shop", "UPDATE jobs SET run_day = '2026-12-25', note = 'rec' WHERE id = 1", recAt)
		stub := &scaleGuardMockDb{gen: 1, appNow: now, mysqlMocks: []*models.Mock{m}}

		shiftedDaySQL := "UPDATE jobs SET run_day = '2026-12-28', note = 'live' WHERE id = 1"
		if !mysqlOutsideSecondLookAllowed(ctx, stub, scaleGuardQueryReq(shiftedDaySQL), shiftedDaySQL, -1, m, dc, true) {
			t.Fatal("expected shifted-day write payload slot to be allowed (clock distance is an order, not a refusal)")
		}

		sameDistSQL := "UPDATE jobs SET run_day = '2026-12-26', note = 'live' WHERE id = 1"
		if !mysqlOutsideSecondLookAllowed(ctx, stub, scaleGuardQueryReq(sameDistSQL), sameDistSQL, -1, m, dc, true) {
			t.Fatal("expected same-clock-distance write payload slot to be allowed in outside second look")
		}
	})

	t.Run("com_query_shifted_timestamp_payload_allowed_as_order_only", func(t *testing.T) {
		m := scaleGuardQueryMock("w-ts", "shop", "INSERT INTO audit_events(id, occurred_at, body) VALUES (42, '2026-12-25 10:00:00', 'a')", recAt)
		stub := &scaleGuardMockDb{gen: 1, appNow: now, mysqlMocks: []*models.Mock{m}}

		driftedSQL := "INSERT INTO audit_events(id, occurred_at, body) VALUES (42, '2026-12-26 13:00:00', 'b')"
		if !mysqlOutsideSecondLookAllowed(ctx, stub, scaleGuardQueryReq(driftedSQL), driftedSQL, -1, m, dc, true) {
			t.Fatal("expected shifted timestamp in write payload slot to be allowed (clock distance is an order, not a refusal)")
		}

		alignedSQL := "INSERT INTO audit_events(id, occurred_at, body) VALUES (42, '2026-12-26 10:00:05', 'b')"
		if !mysqlOutsideSecondLookAllowed(ctx, stub, scaleGuardQueryReq(alignedSQL), alignedSQL, -1, m, dc, true) {
			t.Fatal("expected clock-aligned timestamp in write payload slot to be allowed")
		}
	})

	t.Run("com_stmt_execute_shifted_day_payload_allowed_as_order_only", func(t *testing.T) {
		const stmtSQL = "UPDATE jobs SET run_day = ? WHERE id = ?"
		m := scaleGuardExecMock("w-exec-day", "shop", stmtSQL, recAt,
			mysql.Parameter{Type: 0xfd, Value: "2026-12-25"},
			mysql.Parameter{Type: 0x08, Value: int64(1)},
		)
		stub := &scaleGuardMockDb{gen: 1, appNow: now, mysqlMocks: []*models.Mock{m}}

		shiftedReq := scaleGuardExecReq(stmtSQL,
			mysql.Parameter{Type: 0xfd, Value: "2026-12-29"},
			mysql.Parameter{Type: 0x08, Value: int64(1)},
		)
		if !mysqlOutsideSecondLookAllowed(ctx, stub, shiftedReq, stmtSQL, 2, m, dc, true) {
			t.Fatal("expected prepared shifted-day write payload slot to be allowed (clock distance is an order, not a refusal)")
		}

		alignedReq := scaleGuardExecReq(stmtSQL,
			mysql.Parameter{Type: 0xfd, Value: "2026-12-26"},
			mysql.Parameter{Type: 0x08, Value: int64(1)},
		)
		if !mysqlOutsideSecondLookAllowed(ctx, stub, alignedReq, stmtSQL, 2, m, dc, true) {
			t.Fatal("expected prepared same-clock-distance write payload slot to be allowed")
		}
	})
}

func TestMySQL_LiveAnsweredScaleGuard_SingleRecordedValueRenamedDBAndCache(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	t.Run("renamed_ci_db_succeeds_and_caches_per_set_gen", func(t *testing.T) {
		m1 := scaleGuardQueryMock("cfg-1", "app_prod", "SELECT val FROM config WHERE env = 'prod'", at)
		m2 := scaleGuardQueryMock("cfg-2", "app_prod", "SELECT val FROM config WHERE env = 'prod'", at.Add(time.Second))
		nonMySQL := &models.Mock{Kind: models.HTTP, Name: "http-unrelated"}

		stub := &scaleGuardMockDb{
			gen:        1,
			mysqlMocks: []*models.Mock{m1, m2},
			allMocks:   []*models.Mock{nonMySQL, m1, m2},
		}
		liveSQL := "SELECT val FROM config WHERE env = 'ci'"
		liveReq := scaleGuardQueryReq(liveSQL)
		dc := &wire.DecodeContext{Database: "app_ci"}

		for i := 0; i < 50; i++ {
			if !mysqlSetHasSingleRecordedValueAtSlot(stub, liveReq, liveSQL, -1, dc, 0) {
				t.Fatalf("call %d: expected single recorded value check to succeed on renamed CI database", i)
			}
		}
		if got := stub.mysqlScans.Load(); got != 1 {
			t.Fatalf("expected RangeRecordedSet(MySQL) to be called once across 50 repeated lookups, got %d", got)
		}
		if got := stub.allScans.Load(); got != 0 {
			t.Fatalf("expected RangeAllRecordedSet to be called 0 times when RangeRecordedSet is supported, got %d", got)
		}

		// Bump set generation and introduce a second distinct value in app_prod.
		m3 := scaleGuardQueryMock("cfg-3", "app_prod", "SELECT val FROM config WHERE env = 'staging'", at.Add(2*time.Second))
		stub.mu.Lock()
		stub.mysqlMocks = append(stub.mysqlMocks, m3)
		stub.allMocks = append(stub.allMocks, m3)
		stub.gen = 2
		stub.mu.Unlock()

		for i := 0; i < 10; i++ {
			if mysqlSetHasSingleRecordedValueAtSlot(stub, liveReq, liveSQL, -1, dc, 0) {
				t.Fatalf("post-restage call %d: expected false after adding second distinct value in app_prod", i)
			}
		}
		if got := stub.mysqlScans.Load(); got != 2 {
			t.Fatalf("expected exactly one rescan after set-gen bump (total 2), got %d", got)
		}
		if got := stub.allScans.Load(); got != 0 {
			t.Fatalf("expected RangeAllRecordedSet to remain 0 after set-gen bump, got %d", got)
		}
	})

	t.Run("multi_recorded_db_scopes_to_candidate_recorded_db", func(t *testing.T) {
		mApp := scaleGuardQueryMock("cfg-app", "app_prod", "SELECT val FROM config WHERE env = 'prod'", at)
		mAnalytics := scaleGuardQueryMock("cfg-analytics", "analytics_prod", "SELECT val FROM config WHERE env = 'analytics'", at.Add(time.Second))
		stub := &scaleGuardMockDb{
			gen:        10,
			mysqlMocks: []*models.Mock{mApp, mAnalytics},
			allMocks:   []*models.Mock{mApp, mAnalytics},
		}
		liveSQL := "SELECT val FROM config WHERE env = 'ci'"
		liveReq := scaleGuardQueryReq(liveSQL)
		dc := &wire.DecodeContext{Database: "app_ci"}

		if !mysqlOutsideSecondLookAllowed(ctx, stub, liveReq, liveSQL, -1, mApp, dc, false) {
			t.Fatal("expected renamed CI database outside second look to scope single-value check to candidate recorded DB app_prod")
		}
		if got := stub.allScans.Load(); got != 0 {
			t.Fatalf("expected RangeAllRecordedSet to be called 0 times, got %d", got)
		}
	})

	t.Run("falls_back_to_range_all_only_when_kind_ranger_unsupported", func(t *testing.T) {
		m1 := scaleGuardQueryMock("cfg-1", "app_prod", "SELECT val FROM config WHERE env = 'prod'", at)
		stub := &scaleGuardMockDb{
			gen:              20,
			disableKindRange: true,
			allMocks:         []*models.Mock{m1},
		}
		liveSQL := "SELECT val FROM config WHERE env = 'ci'"
		liveReq := scaleGuardQueryReq(liveSQL)
		dc := &wire.DecodeContext{Database: "app_ci"}

		for i := 0; i < 10; i++ {
			if !mysqlSetHasSingleRecordedValueAtSlot(stub, liveReq, liveSQL, -1, dc, 0) {
				t.Fatalf("fallback call %d: expected true via RangeAllRecordedSet", i)
			}
		}
		if got := stub.allScans.Load(); got != 1 {
			t.Fatalf("expected RangeAllRecordedSet fallback to be cached to 1 scan across 10 calls, got %d", got)
		}
	})
}

func TestMySQL_LiveAnsweredScaleGuard_OutsideLastReadClearedOnSetGenChange(t *testing.T) {
	req := scaleGuardQueryReq("SELECT status FROM health WHERE k = 'ok'")
	dc := &wire.DecodeContext{Database: "shop"}
	resp := mysql.Response{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Type: "OK"},
			Message: &mysql.OKPacket{Info: "gen1-answer"},
		},
		Payload: "gen1-answer",
	}
	servedMock := scaleGuardQueryMock("served-m1", "shop", "SELECT 1", time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC))

	cases := []struct {
		name string
		step func(stub *scaleGuardMockDb)
	}{
		{
			name: "claimMySQLOutsideMock",
			step: func(stub *scaleGuardMockDb) { _ = claimMySQLOutsideMock(stub, "m-gen2") },
		},
		{
			name: "claimMySQLOutsideChangedMock",
			step: func(stub *scaleGuardMockDb) { _ = claimMySQLOutsideChangedMock(stub, "m-gen2") },
		},
		{
			name: "markMySQLOutsideChangedUsed",
			step: func(stub *scaleGuardMockDb) { markMySQLOutsideChangedUsed(stub, "m-gen2") },
		},
		{
			name: "markMySQLMockServedInReplay",
			step: func(stub *scaleGuardMockDb) { markMySQLMockServedInReplay(stub, servedMock, false, true, true) },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := &scaleGuardMockDb{gen: 1}
			noteMySQLOutsideLastRead(stub, req, dc, &resp)
			if got := lookupMySQLOutsideLastRead(stub, req, dc); got == nil || got.Payload != "gen1-answer" {
				t.Fatalf("expected gen1 outsideLastRead hit, got %+v", got)
			}

			stub.setGen(2)
			tc.step(stub)

			if got := lookupMySQLOutsideLastRead(stub, req, dc); got != nil {
				t.Fatalf("expected outsideLastRead to be cleared on set-gen change via %s, got stale %+v", tc.name, got)
			}
		})
	}
}

func TestMySQL_LiveAnsweredScaleGuard_SetAuthLiveMapsRespectSetGenAndInvalidateBeforeBuild(t *testing.T) {
	t.Run("live_db_and_user_checks_respect_live_set_key", func(t *testing.T) {
		stub := &scaleGuardMockDb{gen: 1}
		noteMySQLLiveAuth(stub, "shop_live", "alice")

		if !mysqlSetIsLiveDB(stub, "shop_live") {
			t.Fatal("expected shop_live to be reported live at gen 1")
		}
		if !mysqlSetIsLiveUser(stub, "alice") {
			t.Fatal("expected alice to be reported live at gen 1")
		}

		stub.setGen(2)
		if mysqlSetIsLiveDB(stub, "shop_live") {
			t.Fatal("expected shop_live to report false after set-gen bump")
		}
		if mysqlSetIsLiveUser(stub, "alice") {
			t.Fatal("expected alice to report false after set-gen bump")
		}
	})

	t.Run("invalidate_if_stale_clears_live_maps_even_when_unbuilt", func(t *testing.T) {
		stub := &scaleGuardMockDb{gen: 1}
		noteMySQLLiveAuth(stub, "shop_live", "alice")

		idx := getMySQLSetAuthIndex(stub)
		if idx == nil {
			t.Fatal("expected non-nil set auth index")
		}
		idx.mu.Lock()
		builtBefore := idx.built
		idx.mu.Unlock()
		if builtBefore {
			t.Fatal("expected set auth index to remain unbuilt after noteMySQLLiveAuth")
		}

		stub.setGen(2)
		idx.invalidateIfStale(stub)

		idx.mu.Lock()
		liveDBCount := len(idx.liveDBs)
		liveUserCount := len(idx.liveUsers)
		liveKey := idx.liveSetKey
		idx.mu.Unlock()
		if liveDBCount != 0 || liveUserCount != 0 || liveKey != 0 {
			t.Fatalf("expected invalidateIfStale to clear live maps when unbuilt; got liveDBs=%d liveUsers=%d liveSetKey=%d", liveDBCount, liveUserCount, liveKey)
		}
	})
}

func TestMySQL_LiveAnsweredScaleGuard_ConnUserIndexArmWhenRestagedUsesRoot(t *testing.T) {
	root := &scaleGuardMockDb{rev: 7}
	wrapper := &ephemeralConnDbWrapper{
		root:       root,
		wrapperRev: integrations.RestagedGeneration,
	}
	idx := &mysqlConnUserIndex{
		built: true,
		rev:   7,
		users: map[string]string{"c1": "alice"},
	}

	idx.armWhenRestaged(wrapper)

	if got := wrapper.wrapperRevCalls.Load(); got != 0 {
		t.Fatalf("expected armWhenRestaged to query root store, not ephemeral wrapper; wrapper OutsidePoolRevision called %d times", got)
	}
	idx.mu.Lock()
	builtAfterArm := idx.built
	userAfterArm := idx.users["c1"]
	idx.mu.Unlock()
	if !builtAfterArm || userAfterArm != "alice" {
		t.Fatalf("expected index to remain built while root rev stays 7; got built=%v user=%q", builtAfterArm, userAfterArm)
	}

	// Simulate a mid-set restaged callback where root revision has not changed.
	if !root.fireRestaged(mysqlConnUserSlot{}) {
		t.Fatal("expected WhenRestaged hook to be registered on root store")
	}
	if got := wrapper.wrapperRevCalls.Load(); got != 0 {
		t.Fatalf("expected restaged callback to query root store, not ephemeral wrapper; got %d wrapper calls", got)
	}
	idx.mu.Lock()
	builtMidSet := idx.built
	idx.mu.Unlock()
	if !builtMidSet {
		t.Fatal("expected index to stay built when root rev is unchanged")
	}

	// Now advance root revision and fire the re-armed callback.
	root.setRev(8)
	if !root.fireRestaged(mysqlConnUserSlot{}) {
		t.Fatal("expected WhenRestaged hook to be re-armed on root store")
	}
	idx.mu.Lock()
	builtAfterMove := idx.built
	usersAfterMove := len(idx.users)
	idx.mu.Unlock()
	if builtAfterMove || usersAfterMove != 0 {
		t.Fatalf("expected index to invalidate after root rev moved to 8; got built=%v users=%d", builtAfterMove, usersAfterMove)
	}
}

type syncFireRestagedDb struct {
	*scaleGuardMockDb
}

func (s *syncFireRestagedDb) RecordedSetGen() uint64 { return s.rev }

func (s *syncFireRestagedDb) WhenRestaged(slot any, release func()) {
	s.scaleGuardMockDb.WhenRestaged(slot, release)
	if release != nil {
		release()
	}
}

func TestMySQL_LiveAnsweredScaleGuard_SolePeerArmWhenRestagedSyncCallbackNoRecursion(t *testing.T) {
	root := &syncFireRestagedDb{scaleGuardMockDb: &scaleGuardMockDb{rev: 7}}
	st := &mysqlSolePeerState{
		built:    true,
		builtKey: 7,
		byShape:  map[mysqlWriteShapeKey][]mysqlSoleSlotRow{},
	}
	st.armWhenRestaged(root)
	st.mu.Lock()
	stillBuilt := st.built
	st.mu.Unlock()
	if !stillBuilt {
		t.Fatal("expected sole peer state to remain built when rev did not change during sync WhenRestaged")
	}
}

func TestMySQL_LiveAnsweredScaleGuard_OutsideSecondLookLiveValueKnownChecksBaseOpts(t *testing.T) {
	at := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	stub := &scaleGuardMockDb{
		gen: 1,
		knownValues: map[string]bool{
			"customer-bob": true,
			"tenant-99":    true,
		},
	}

	t.Run("com_query_known_non_date_scalar_detected", func(t *testing.T) {
		m := scaleGuardQueryMock("q-cust", "shop", "SELECT * FROM orders WHERE customer = 'customer-alice'", at)

		knownSQL := "SELECT * FROM orders WHERE customer = 'customer-bob'"
		if !mysqlOutsideSecondLookLiveValueKnown(stub, scaleGuardQueryReq(knownSQL), knownSQL, -1, m) {
			t.Fatal("expected known non-date scalar from baseOpts.IsKnownValue to be flagged")
		}

		unknownSQL := "SELECT * FROM orders WHERE customer = 'customer-new'"
		if mysqlOutsideSecondLookLiveValueKnown(stub, scaleGuardQueryReq(unknownSQL), unknownSQL, -1, m) {
			t.Fatal("expected unknown scalar not to be flagged")
		}
	})

	t.Run("com_stmt_execute_known_non_date_param_detected", func(t *testing.T) {
		const stmtSQL = "SELECT * FROM orders WHERE tenant = ?"
		m := scaleGuardExecMock("exec-tenant", "shop", stmtSQL, at,
			mysql.Parameter{Type: 0xfd, Value: "tenant-1"},
		)

		knownReq := scaleGuardExecReq(stmtSQL, mysql.Parameter{Type: 0xfd, Value: "tenant-99"})
		if !mysqlOutsideSecondLookLiveValueKnown(stub, knownReq, stmtSQL, 1, m) {
			t.Fatal("expected known non-date prepared param from baseOpts.IsKnownValue to be flagged")
		}

		unknownReq := scaleGuardExecReq(stmtSQL, mysql.Parameter{Type: 0xfd, Value: "tenant-fresh"})
		if mysqlOutsideSecondLookLiveValueKnown(stub, unknownReq, stmtSQL, 1, m) {
			t.Fatal("expected unknown prepared param not to be flagged")
		}
	})
}

func TestMySQL_LiveAnsweredScaleGuard_OutsideReadHelpersRequireExactServing(t *testing.T) {
	at := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	req := scaleGuardQueryReq("SELECT v FROM cfg WHERE k = 'mode'")
	dc := &wire.DecodeContext{Database: "shop", Username: "app"}
	mock := scaleGuardQueryMock("m-hw", "shop", "SELECT v FROM cfg WHERE k = 'mode'", at)
	resp := mysql.Response{Payload: "exact-only-answer"}

	t.Run("note_helpers_noop_when_exact_serving_false", func(t *testing.T) {
		stub := &scaleGuardMockDb{gen: 1, exactServingDisabled: true}
		noteMySQLOutsideLastRead(stub, req, dc, &resp)
		noteMySQLReadHighWater(stub, req, dc, mock, &resp, false)

		// Even if ExactServing is later enabled, nothing should have been recorded.
		stub.exactServingDisabled = false
		if got := lookupMySQLOutsideLastRead(stub, req, dc); got != nil {
			t.Fatalf("noteMySQLOutsideLastRead must be a no-op when ExactServing=false, got %+v", got)
		}
		if _, hwResp, _, ok := lookupMySQLReadHighWater(stub, req, dc); ok || hwResp != nil {
			t.Fatalf("noteMySQLReadHighWater must be a no-op when ExactServing=false, got ok=%v resp=%+v", ok, hwResp)
		}
	})

	t.Run("lookup_helpers_noop_when_exact_serving_false", func(t *testing.T) {
		stub := &scaleGuardMockDb{gen: 1}
		noteMySQLOutsideLastRead(stub, req, dc, &resp)
		noteMySQLReadHighWater(stub, req, dc, mock, &resp, false)

		if got := lookupMySQLOutsideLastRead(stub, req, dc); got == nil || got.Payload != "exact-only-answer" {
			t.Fatalf("precondition: expected outsideLastRead hit with ExactServing=true, got %+v", got)
		}
		if _, hwResp, _, ok := lookupMySQLReadHighWater(stub, req, dc); !ok || hwResp == nil || hwResp.Payload != "exact-only-answer" {
			t.Fatalf("precondition: expected readHighWater hit with ExactServing=true, got ok=%v resp=%+v", ok, hwResp)
		}

		stub.exactServingDisabled = true
		if got := lookupMySQLOutsideLastRead(stub, req, dc); got != nil {
			t.Fatalf("lookupMySQLOutsideLastRead must return nil when ExactServing=false, got %+v", got)
		}
		if _, hwResp, _, ok := lookupMySQLReadHighWater(stub, req, dc); ok || hwResp != nil {
			t.Fatalf("lookupMySQLReadHighWater must return false when ExactServing=false, got ok=%v resp=%+v", ok, hwResp)
		}
	})
}
