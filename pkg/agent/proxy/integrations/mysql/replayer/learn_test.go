package replayer

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

func TestMySQLLearnPairsDynamicLiteralAndRefusesDifferentStatement(t *testing.T) {
	recTime := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	recMock := &models.Mock{
		Name: "mock-mysql-1",
		Kind: models.MySQL,
		Spec: models.MockSpec{
			ReqTimestampMock: recTime,
			ResTimestampMock: recTime.Add(time.Millisecond),
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{Type: mysql.CommandStatusToString(mysql.COM_QUERY)},
					Message: &mysql.QueryPacket{
						Query: "INSERT INTO orders (request_id, item) VALUES ('1111aaaa-2222-48d1-8aaa-0123456789ab', 'book')",
					},
				},
			}},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: mysql.StatusToString(mysql.OK)},
					Message: &mysql.OKPacket{AffectedRows: 1},
				},
			}},
		},
	}

	tracker := learn.NewTracker()
	tracker.NewSet()
	tracker.Begin()
	ctx := learn.WithTracker(context.Background(), tracker)

	// Same SQL template with a new random UUID literal -> learns noise on query.literals.0.
	liveReq := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Type: mysql.CommandStatusToString(mysql.COM_QUERY)},
			Message: &mysql.QueryPacket{
				Query: "INSERT INTO orders (request_id, item) VALUES ('9999cccc-7777-4c9e-9bbb-fedcba987654', 'book')",
			},
		},
	}
	cand, resp, delta := tryMySQLLearn(ctx, zap.NewNop(), nil, []*models.Mock{recMock}, liveReq, nil, nil, func(*models.Mock) bool { return true }, nil, time.Time{})
	if cand == nil || resp == nil {
		t.Fatal("expected MySQL learner to pair same-template query with dynamic UUID literal")
	}
	if _, ok := delta.noise["query.literals.0"]; !ok {
		t.Fatalf("expected learned noise on query.literals.0, got %+v", delta.noise)
	}

	// Different SQL statement / table -> MUST NOT pair.
	diffReq := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Type: mysql.CommandStatusToString(mysql.COM_QUERY)},
			Message: &mysql.QueryPacket{
				Query: "INSERT INTO users (request_id, item) VALUES ('9999cccc-7777-4c9e-9bbb-fedcba987654', 'book')",
			},
		},
	}
	if cand2, _, _ := tryMySQLLearn(ctx, zap.NewNop(), nil, []*models.Mock{recMock}, diffReq, nil, nil, nil, nil, time.Time{}); cand2 != nil {
		t.Fatalf("different SQL statement must never pair in learner, got %q", cand2.Name)
	}
}

func TestMySQLStoredNoiseUsesVariablePlacesAndPassesExactReplay(t *testing.T) {
	recMock := &models.Mock{
		Name: "mock-mysql-var",
		Kind: models.MySQL,
		Spec: models.MockSpec{
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{Type: mysql.CommandStatusToString(mysql.COM_QUERY)},
					Message: &mysql.QueryPacket{
						Query: "INSERT INTO orders (request_id, item) VALUES ('1111aaaa-2222-48d1-8aaa-0123456789ab', 'book')",
					},
				},
			}},
			Variables: models.MockVariables{
				"var_query_literals_0": {
					Recorded: "1111aaaa-2222-48d1-8aaa-0123456789ab",
					Use:      []string{"body.query.literals.0"},
				},
			},
		},
	}

	stored := (mysqlNoiseAdapter{}).StoredNoise(recMock)
	if _, ok := stored["query.literals.0"]; !ok {
		t.Fatalf("StoredNoise missing variable Use path query.literals.0: got %+v", stored)
	}
	if _, wrongKey := stored["var_query_literals_0"]; wrongKey {
		t.Fatalf("StoredNoise must not key by variable name var_query_literals_0: got %+v", stored)
	}

	liveBundle := &mysql.PacketBundle{
		Header: &mysql.PacketInfo{Type: mysql.CommandStatusToString(mysql.COM_QUERY)},
		Message: &mysql.QueryPacket{
			Query: "INSERT INTO orders (request_id, item) VALUES ('9999cccc-7777-4c9e-9bbb-fedcba987654', 'book')",
		},
	}
	engine := mocknoise.New(mysqlNoiseAdapter{}, false, true)
	gate := newStrictGate(engine, zap.NewNop(), mysql.CommandStatusToString(mysql.COM_QUERY), liveBundle, -1, "", nil)
	if !gate.allows(recMock) {
		t.Fatal("exact strict gate rejected MySQL mock whose drifted literal is covered by MockVariable.Use")
	}
	if !gate.allowsLiterals(recMock) {
		t.Fatal("allowsLiterals rejected MySQL mock whose drifted literal is covered by MockVariable.Use")
	}

	// Drift on an unlearned literal (item -> 'pens') must still be rejected.
	wrongBundle := &mysql.PacketBundle{
		Header: &mysql.PacketInfo{Type: mysql.CommandStatusToString(mysql.COM_QUERY)},
		Message: &mysql.QueryPacket{
			Query: "INSERT INTO orders (request_id, item) VALUES ('9999cccc-7777-4c9e-9bbb-fedcba987654', 'pens')",
		},
	}
	wrongGate := newStrictGate(engine, zap.NewNop(), mysql.CommandStatusToString(mysql.COM_QUERY), wrongBundle, -1, "", nil)
	if wrongGate.allows(recMock) {
		t.Fatal("exact strict gate must reject drift on unmarked literal query.literals.1")
	}
}

func TestMySQLLearnRefusesAmbiguousMultipleCandidates(t *testing.T) {
	recTime := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	makeMock := func(name, key, ts string) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.MySQL,
			Spec: models.MockSpec{
				ReqTimestampMock: recTime,
				ResTimestampMock: recTime.Add(time.Millisecond),
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{Type: mysql.CommandStatusToString(mysql.COM_QUERY)},
						Message: &mysql.QueryPacket{
							Query: "INSERT INTO sessions (k, created_at) VALUES ('" + key + "', '" + ts + "')",
						},
					},
				}},
				MySQLResponses: []mysql.Response{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Type: mysql.StatusToString(mysql.OK)},
						Message: &mysql.OKPacket{AffectedRows: 1},
					},
				}},
			},
		}
	}

	// Two recordings of the same statement differing in both key and timestamp.
	m1 := makeMock("mock-mysql-a", "alpha-key", "2026-12-19T10:00:00Z")
	m2 := makeMock("mock-mysql-b", "beta-key", "2026-12-19T10:00:01Z")

	tracker := learn.NewTracker()
	tracker.NewSet()
	tracker.Begin()
	ctx := learn.WithTracker(context.Background(), tracker)

	// Live call carries a third key and a fresh timestamp: both m1 and m2
	// classify, so the learner MUST refuse rather than pairing crosswise and
	// falsely learning the key literal as noise.
	liveReq := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Type: mysql.CommandStatusToString(mysql.COM_QUERY)},
			Message: &mysql.QueryPacket{
				Query: "INSERT INTO sessions (k, created_at) VALUES ('gamma-key', '2026-12-19T11:00:00Z')",
			},
		},
	}

	for _, tc := range []struct {
		name     string
		testsOwn func(*models.Mock) bool
	}{
		{"own_tier_ambiguous", func(*models.Mock) bool { return true }},
		{"pool_tier_ambiguous", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cand, resp, delta := tryMySQLLearn(ctx, zap.NewNop(), nil, []*models.Mock{m1, m2}, liveReq, nil, nil, tc.testsOwn, nil, time.Time{})
			if cand != nil || resp != nil || len(delta.noise) != 0 || len(delta.clocks) != 0 || len(delta.variables) != 0 {
				t.Fatalf("ambiguous 2-candidate MySQL learn must refuse; got cand=%v delta=%+v", cand, delta)
			}
		})
	}
}

func TestMySQLLearnPicksStrictlyMinimalDriftAndRefusesTiedMinDrift(t *testing.T) {
	recTime := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	makeMock := func(name, rowID, traceID string) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.MySQL,
			Spec: models.MockSpec{
				ReqTimestampMock: recTime,
				ResTimestampMock: recTime.Add(time.Millisecond),
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{Type: mysql.CommandStatusToString(mysql.COM_QUERY)},
						Message: &mysql.QueryPacket{
							Query: "UPDATE items SET trace_id = '" + traceID + "' WHERE row_id = '" + rowID + "'",
						},
					},
				}},
				MySQLResponses: []mysql.Response{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Type: mysql.StatusToString(mysql.OK)},
						Message: &mysql.OKPacket{AffectedRows: 1},
					},
				}},
			},
		}
	}

	// near differs in only 1 learnable field (trace_id: query.literals.0) while
	// far differs in 2 learnable fields (trace_id + row_id: query.literals.0 & .1).
	near := makeMock("mock-near", "11111111-1111-4111-8111-111111111111", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	far := makeMock("mock-far", "22222222-2222-4222-8222-222222222222", "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
	tiedNear := makeMock("mock-tied-near", "11111111-1111-4111-8111-111111111111", "cccccccc-cccc-4ccc-8ccc-cccccccccccc")

	liveReq := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Type: mysql.CommandStatusToString(mysql.COM_QUERY)},
			Message: &mysql.QueryPacket{
				Query: "UPDATE items SET trace_id = 'dddddddd-dddd-4ddd-8ddd-dddddddddddd' WHERE row_id = '11111111-1111-4111-8111-111111111111'",
			},
		},
	}

	tracker := learn.NewTracker()
	tracker.NewSet()
	tracker.Begin()
	ctx := learn.WithTracker(context.Background(), tracker)

	for _, tc := range []struct {
		name string
		pool []*models.Mock
	}{
		{"far_before_near", []*models.Mock{far, near}},
		{"near_before_far", []*models.Mock{near, far}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cand, resp, delta := tryMySQLLearn(ctx, zap.NewNop(), nil, tc.pool, liveReq, nil, nil, func(*models.Mock) bool { return true }, nil, time.Time{})
			if cand == nil || resp == nil {
				t.Fatalf("expected minimal-drift candidate %q to pair", near.Name)
			}
			if cand.Name != near.Name {
				t.Fatalf("paired %q, want minimal-drift %q", cand.Name, near.Name)
			}
			if len(delta.noise) != 1 {
				t.Fatalf("expected exactly 1 learned noise field (query.literals.0), got %+v", delta.noise)
			}
			if _, ok := delta.noise["query.literals.0"]; !ok {
				t.Fatalf("missing learned noise on query.literals.0, got %+v", delta.noise)
			}
			if _, leaked := delta.noise["query.literals.1"]; leaked {
				t.Fatalf("matching key query.literals.1 must never be learned as noise: %+v", delta.noise)
			}
		})
	}

	t.Run("tied_minimal_drift_refused", func(t *testing.T) {
		cand, resp, delta := tryMySQLLearn(ctx, zap.NewNop(), nil, []*models.Mock{near, tiedNear, far}, liveReq, nil, nil, func(*models.Mock) bool { return true }, nil, time.Time{})
		if cand != nil || resp != nil || len(delta.noise) != 0 {
			t.Fatalf("two tied minimal-drift candidates must be refused; got cand=%v delta=%+v", cand, delta)
		}
	})
}

func TestMySQLLearn_EchoMySQLUpdatedAtWithPrepareBeforeExecute(t *testing.T) {
	const stmt = "INSERT INTO `short_code_infos` (`short_code`,`url`,`updated_at`,`end_time`,`created_by`) VALUES (?,?,?,?,?)"
	recTestStart := time.Now().UTC().Add(-27 * time.Second)
	recUpdatedAt := recTestStart.Add(3 * time.Millisecond)
	recPrepAt := recTestStart.Add(20 * time.Millisecond)
	recExecAt := recTestStart.Add(25 * time.Millisecond)

	liveTestStart := time.Now().UTC().Add(-60 * time.Millisecond)
	liveUpdatedAt := liveTestStart.Add(3 * time.Millisecond)
	livePrepAt := liveTestStart.Add(50 * time.Millisecond)

	prepMock := &models.Mock{
		Name: "mock-50",
		Kind: models.MySQL,
		Spec: models.MockSpec{
			ReqTimestampMock: recPrepAt,
			ResTimestampMock: recPrepAt.Add(time.Millisecond),
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: mysql.CommandStatusToString(mysql.COM_STMT_PREPARE)},
					Message: &mysql.StmtPreparePacket{Command: 0x16, Query: stmt},
				},
			}},
			MySQLResponses: []mysql.Response{{}},
		},
	}
	execBundle := mysql.PacketBundle{
		Header: &mysql.PacketInfo{Type: mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE)},
		Message: &mysql.StmtExecutePacket{
			Status:            0x17,
			StatementID:       1,
			IterationCount:    1,
			NewParamsBindFlag: 1,
			ParameterCount:    5,
			Parameters: []mysql.Parameter{
				{Type: 253, Value: "4KepjkTT"},
				{Type: 253, Value: "https://github.com"},
				{Type: 12, Value: recUpdatedAt.Format("2006-01-02 15:04:05.000")},
				{Type: 12, Value: "0001-01-01 00:00:00"},
				{Type: 253, Value: ""},
			},
		},
	}
	execBundle.SetStoredQuery(stmt)
	execMock := &models.Mock{
		Name: "mock-51",
		Kind: models.MySQL,
		Spec: models.MockSpec{
			ReqTimestampMock: recExecAt,
			ResTimestampMock: recExecAt.Add(time.Millisecond),
			MySQLRequests:    []mysql.Request{{PacketBundle: execBundle}},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: mysql.StatusToString(mysql.OK)},
					Message: &mysql.OKPacket{AffectedRows: 1},
				},
			}},
		},
	}

	tracker := learn.NewTracker()
	tracker.SetAppClock(func(real time.Time) (time.Time, bool) { return real, true })
	tracker.SetAppClockRun(func(time.Time) (time.Time, bool) { return time.Time{}, true })
	tracker.NewSet()
	tracker.RecordedBegin(recTestStart)
	tracker.BeginAt(liveTestStart)
	tracker.ServedMockAt(prepMock, livePrepAt)
	ctx := learn.WithTracker(context.Background(), tracker)

	liveReq := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Type: mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE)},
			Message: &mysql.StmtExecutePacket{
				Status:            0x17,
				StatementID:       33,
				IterationCount:    1,
				NewParamsBindFlag: 1,
				ParameterCount:    5,
				Parameters: []mysql.Parameter{
					{Type: 253, Value: "4KepjkTT"},
					{Type: 253, Value: "https://github.com"},
					{Type: 12, Value: liveUpdatedAt.Format("2006-01-02 15:04:05.000")},
					{Type: 12, Value: "0001-01-01 00:00:00"},
					{Type: 253, Value: ""},
				},
			},
		},
	}
	dctx := newDecodeCtx()
	dctx.StmtIDToQuery[33] = stmt
	// Duplicate execMock in pool to replicate merge(perTestTier, sessionMocks)
	// returning the same mock twice during the post-record learn round.
	pool := []*models.Mock{prepMock, execMock, execMock}

	// Also print CallWindow + ClassifyFollowing directly for diagnostics.
	win := tracker.CallWindow(execMock, pool, time.Now())
	_, liveShape, _ := mysqlLearnOpKeyAndShape(&liveReq.PacketBundle, stmt)
	_, recShape, _ := mysqlLearnOpKeyAndShape(&execMock.Spec.MySQLRequests[0].PacketBundle, stmt)
	_, earlier, _, _, _ := tracker.Places()
	classified := learn.ClassifyFollowing(tracker.DriftsOf(ctx), []string{"body.parameters.2.value"}, liveShape, recShape, execMock.Spec.ReqTimestampMock, earlier, nil, nil, win, nil)
	t.Logf("win=%+v classified=%+v", win, classified)

	cand, resp, delta := tryMySQLLearn(ctx, zap.NewNop(), nil, pool, liveReq, dctx, nil, func(*models.Mock) bool { return true }, nil, time.Time{})
	if cand == nil || resp == nil {
		t.Fatalf("expected tryMySQLLearn to pair echo-mysql updated_at (win=%+v, classified=%+v)", win, classified)
	}
	t.Logf("paired=%s delta=%+v", cand.Name, delta)
}

type stagedMockDB struct {
	integrations.MockMemDb
	staged []*models.Mock
}

func (s *stagedMockDB) StagedMocks() []*models.Mock { return s.staged }

func TestMySQLLearn_UsesStagedMocksAfterPreviousConsumed(t *testing.T) {
	const stmt = "INSERT INTO `short_code_infos` (`short_code`,`url`,`updated_at`,`end_time`,`created_by`) VALUES (?,?,?,?,?)"
	recTestStart := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	recPrepAt := recTestStart.Add(10 * time.Millisecond)
	recUpdatedAt := recTestStart.Add(22 * time.Millisecond)
	recExecAt := recTestStart.Add(25 * time.Millisecond)

	liveTestStart := recTestStart.Add(30 * time.Second)
	livePrepAt := liveTestStart.Add(10 * time.Millisecond)
	liveUpdatedAt := liveTestStart.Add(22 * time.Millisecond)
	liveArrived := liveTestStart.Add(25 * time.Millisecond)

	prepMock := &models.Mock{
		Name: "mock-prep-consumed",
		Kind: models.MySQL,
		Spec: models.MockSpec{
			ReqTimestampMock: recPrepAt,
			ResTimestampMock: recPrepAt.Add(time.Millisecond),
		},
	}
	execBundle := mysql.PacketBundle{
		Header: &mysql.PacketInfo{Type: mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE)},
		Message: &mysql.StmtExecutePacket{
			Status:            0x17,
			StatementID:       33,
			IterationCount:    1,
			NewParamsBindFlag: 1,
			ParameterCount:    5,
			Parameters: []mysql.Parameter{
				{Type: 253, Value: "4KepjkTT"},
				{Type: 253, Value: "https://github.com"},
				{Type: 12, Value: recUpdatedAt.Format("2006-01-02 15:04:05.000")},
				{Type: 12, Value: "0001-01-01 00:00:00"},
				{Type: 253, Value: ""},
			},
		},
	}
	execBundle.SetStoredQuery(stmt)
	execMock := &models.Mock{
		Name: "mock-exec-next",
		Kind: models.MySQL,
		Spec: models.MockSpec{
			ReqTimestampMock: recExecAt,
			ResTimestampMock: recExecAt.Add(time.Millisecond),
			MySQLRequests:    []mysql.Request{{PacketBundle: execBundle}},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: mysql.StatusToString(mysql.OK)},
					Message: &mysql.OKPacket{AffectedRows: 1},
				},
			}},
		},
	}

	tracker := learn.NewTracker()
	tracker.SetAppClock(func(real time.Time) (time.Time, bool) { return real, true })
	tracker.SetAppClockRun(func(time.Time) (time.Time, bool) { return time.Time{}, true })
	tracker.NewSet()
	tracker.RecordedBegin(recTestStart)
	tracker.BeginAt(liveTestStart)
	tracker.ServedMockAt(prepMock, livePrepAt)
	ctx := learn.WithTracker(context.Background(), tracker)

	liveReq := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Type: mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE)},
			Message: &mysql.StmtExecutePacket{
				Status:            0x17,
				StatementID:       33,
				IterationCount:    1,
				NewParamsBindFlag: 1,
				ParameterCount:    5,
				Parameters: []mysql.Parameter{
					{Type: 253, Value: "4KepjkTT"},
					{Type: 253, Value: "https://github.com"},
					{Type: 12, Value: liveUpdatedAt.Format("2006-01-02 15:04:05.000")},
					{Type: 12, Value: "0001-01-01 00:00:00"},
					{Type: 253, Value: ""},
				},
			},
		},
	}
	dctx := newDecodeCtx()
	dctx.StmtIDToQuery[33] = stmt
	// prepMock was ALREADY consumed so it is NOT in pool — only in StagedMocks().
	pool := []*models.Mock{execMock}
	db := &stagedMockDB{staged: []*models.Mock{prepMock, execMock}}

	cand, resp, delta := tryMySQLLearn(ctx, zap.NewNop(), db, pool, liveReq, dctx, nil, func(*models.Mock) bool { return true }, nil, liveArrived)
	if cand == nil || resp == nil {
		t.Fatalf("expected tryMySQLLearn to pair using StagedMocks() and arrival time after prepMock was consumed")
	}
	if _, ok := delta.clocks["body.parameters.2.value"]; !ok {
		t.Fatalf("expected learned clock on body.parameters.2.value, got delta=%+v", delta)
	}
}
