package replayer_test

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

func TestMySQLOutsideClockDoor_NoisedFieldsNeverRefused(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	winStart := recAt.Add(time.Minute)
	winEnd := recAt.Add(time.Hour)

	setupOutsideManager := func(t *testing.T, m *models.Mock) *proxy.MockManager {
		t.Helper()
		m.TestModeInfo.Lifetime = models.LifetimeSession
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			visit(m.Name, func() (*models.Mock, error) { return m, nil })
			return nil
		})
		mm.SetMocksWithWindow(nil, []*models.Mock{m}, models.BaseTime, winEnd)
		mm.ServeExactBackground(models.RecordedWithS12Routing, []string{m.Name}, nil)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: winStart, End: winEnd}})
		mm.ServeExactTest("test-1", nil)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	t.Run("com_query_literal_noise_overrides_outside_door", func(t *testing.T) {
		recQ := "SELECT id FROM heartbeats WHERE service = 'orders' AND snapshot_at = '2026-12-20 08:00:00'"
		liveQ := "SELECT id FROM heartbeats WHERE service = 'orders' AND snapshot_at = '2026-12-26 09:50:00'"
		liveReq := mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(liveQ) + 1)}, Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Command: mysql.COM_QUERY, Query: liveQ},
			},
		}

		// Without noise: refused by outside clock door.
		mUnmarked := mkTestMySQLQueryMock(t, "mysql-outside-unmarked", recQ, "ok-unmarked", recAt, nil, nil)
		mmUnmarked := setupOutsideManager(t, mUnmarked)
		if _, ok, _, err := replayer.MatchWithNoiseConfigForTest(ctx, zap.NewNop(), liveReq, mmUnmarked, nil, nil); err != nil || ok {
			t.Fatalf("expected unmarked outside COM_QUERY to be refused, got ok=%v err=%v", ok, err)
		}

		// With per-mock ReqBodyNoise on literal 1: allowed.
		mReqNoise := mkTestMySQLQueryMock(t, "mysql-outside-reqnoise", recQ, "ok-reqnoise", recAt, nil, nil)
		mReqNoise.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.1": {}}
		mmReqNoise := setupOutsideManager(t, mReqNoise)
		if _, ok, miss, err := replayer.MatchWithNoiseConfigForTest(ctx, zap.NewNop(), liveReq, mmReqNoise, nil, nil); err != nil || !ok {
			t.Fatalf("expected outside COM_QUERY with ReqBodyNoise on body.query.literals.1 to match, got ok=%v err=%v miss=%s", ok, err, miss)
		}

		// With globalNoise requestbody on body.query.literals.1: allowed.
		mGlobal := mkTestMySQLQueryMock(t, "mysql-outside-global", recQ, "ok-global", recAt, nil, nil)
		mmGlobal := setupOutsideManager(t, mGlobal)
		cfg := map[string]map[string][]string{
			"requestbody": {"body.query.literals.1": {}},
		}
		if _, ok, miss, err := replayer.MatchWithNoiseConfigForTest(ctx, zap.NewNop(), liveReq, mmGlobal, nil, cfg); err != nil || !ok {
			t.Fatalf("expected outside COM_QUERY with globalNoise on body.query.literals.1 to match, got ok=%v err=%v miss=%s", ok, err, miss)
		}
	})

	t.Run("com_stmt_execute_json_param_noise_overrides_outside_door", func(t *testing.T) {
		const prepSQL = "INSERT INTO heartbeats (payload) VALUES (?)"
		recPayload := `{"service":"orders","snapshotAt":"2026-12-20T08:00:00Z"}`
		livePayload := `{"service":"orders","snapshotAt":"2026-12-26T09:50:00Z"}`
		liveReq := mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					Status:            0x17,
					StatementID:       1,
					IterationCount:    1,
					ParameterCount:    1,
					NullBitmap:        []byte{0},
					NewParamsBindFlag: 1,
					Parameters:        []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: livePayload}},
				},
			},
		}
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}

		// Without noise: refused by outside clock door.
		mUnmarked := mkTestMySQLExecMock(t, "mysql-outside-json-unmarked", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: recPayload},
		}, "ok-unmarked", recAt, nil)
		mmUnmarked := setupOutsideManager(t, mUnmarked)
		if _, ok, _, err := replayer.MatchWithNoiseConfigForTest(ctx, zap.NewNop(), liveReq, mmUnmarked, dc, nil); err != nil || ok {
			t.Fatalf("expected unmarked outside COM_STMT_EXECUTE JSON to be refused, got ok=%v err=%v", ok, err)
		}

		// With per-mock ReqBodyNoise on body.parameters.0.value: allowed.
		mReqNoise := mkTestMySQLExecMock(t, "mysql-outside-json-reqnoise", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: recPayload},
		}, "ok-reqnoise", recAt, nil)
		mReqNoise.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}
		mmReqNoise := setupOutsideManager(t, mReqNoise)
		if _, ok, miss, err := replayer.MatchWithNoiseConfigForTest(ctx, zap.NewNop(), liveReq, mmReqNoise, dc, nil); err != nil || !ok {
			t.Fatalf("expected outside COM_STMT_EXECUTE with ReqBodyNoise on parameter to match, got ok=%v err=%v miss=%s", ok, err, miss)
		}

		// With globalNoise on body.parameters.0.value: allowed.
		mGlobal := mkTestMySQLExecMock(t, "mysql-outside-json-global", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: recPayload},
		}, "ok-global", recAt, nil)
		mmGlobal := setupOutsideManager(t, mGlobal)
		cfg := map[string]map[string][]string{
			"requestbody": {"body.parameters.0.value": {}},
		}
		if _, ok, miss, err := replayer.MatchWithNoiseConfigForTest(ctx, zap.NewNop(), liveReq, mmGlobal, dc, cfg); err != nil || !ok {
			t.Fatalf("expected outside COM_STMT_EXECUTE with globalNoise on parameter to match, got ok=%v err=%v miss=%s", ok, err, miss)
		}
	})
}

func TestMySQLOutsideClockDoor_CrossZoneAndDSTWritesMatched(t *testing.T) {
	ctx := context.Background()

	mkQueryWrite := func(name, sqlText, payload string, recAt time.Time, lastInsertID uint64) *models.Mock {
		m := mkTestMySQLQueryMock(t, name, sqlText, payload, recAt, nil, nil)
		if okp, ok := m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket); ok && okp != nil {
			okp.LastInsertID = lastInsertID
		}
		m.TestModeInfo.Lifetime = models.LifetimeSession
		return m
	}
	mkExecWrite := func(name, sqlText string, params []mysql.Parameter, payload string, recAt time.Time, lastInsertID uint64) *models.Mock {
		m := mkTestMySQLExecMock(t, name, sqlText, params, payload, recAt, nil)
		if okp, ok := m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket); ok && okp != nil {
			okp.LastInsertID = lastInsertID
		}
		m.TestModeInfo.Lifetime = models.LifetimeSession
		return m
	}

	setupManager := func(t *testing.T, mocks []*models.Mock, recAt, now time.Time) *proxy.MockManager {
		t.Helper()
		winStart := recAt.Add(time.Minute)
		winEnd := recAt.Add(time.Hour)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, mc := range mocks {
				m := mc
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					return nil
				}
			}
			return nil
		})
		names := make([]string, len(mocks))
		for i, m := range mocks {
			names[i] = m.Name
		}
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, winEnd)
		mm.ServeExactBackground(models.RecordedWithS12Routing, names, nil)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: winStart, End: winEnd}})
		mm.ServeExactTest("test-1", nil)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	t.Run("new_york_oct_to_dec_dst_text_insert_with_last_insert_id", func(t *testing.T) {
		recAt := time.Date(2026, 10, 20, 14, 0, 7, 0, time.UTC)
		now := time.Date(2026, 12, 26, 14, 0, 7, 0, time.UTC)
		recSQL1 := "INSERT INTO job_runs (name, created_at) VALUES ('nightly', '2026-10-20 10:00:07')"
		recSQL2 := "INSERT INTO job_runs (name, created_at) VALUES ('nightly', '2026-10-20 10:00:08')"
		liveSQL := "INSERT INTO job_runs (name, created_at) VALUES ('nightly', '2026-12-26 09:00:07')"
		m1 := mkQueryWrite("ny-dst-q1", recSQL1, "ok-1", recAt, 101)
		m2 := mkQueryWrite("ny-dst-q2", recSQL2, "ok-2", recAt.Add(time.Second), 102)
		mm := setupManager(t, []*models.Mock{m1, m2}, recAt, now)
		liveReq := liveTestQueryReq(liveSQL)
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveReq, mm, nil); err != nil || !ok {
			t.Fatalf("expected NY Oct->Dec DST text INSERT with LastInsertID>0 to match, got ok=%v err=%v miss=%s", ok, err, miss)
		}
	})

	t.Run("new_york_oct_to_dec_dst_prepared_insert_with_last_insert_id", func(t *testing.T) {
		recAt := time.Date(2026, 10, 20, 14, 0, 7, 0, time.UTC)
		now := time.Date(2026, 12, 26, 14, 0, 7, 0, time.UTC)
		const prepSQL = "INSERT INTO job_runs (name, created_at) VALUES (?, ?)"
		m1 := mkExecWrite("ny-dst-e1", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "nightly"},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-10-20 10:00:07"},
		}, "ok-1", recAt, 101)
		m2 := mkExecWrite("ny-dst-e2", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "nightly"},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-10-20 10:00:08"},
		}, "ok-2", recAt.Add(time.Second), 102)
		mm := setupManager(t, []*models.Mock{m1, m2}, recAt, now)
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
		liveReq := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 2,
				NullBitmap: []byte{0}, NewParamsBindFlag: 1,
				Parameters: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "nightly"},
					{Type: uint16(mysql.FieldTypeString), Value: "2026-12-26 09:00:07"},
				},
			},
		}}
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveReq, mm, dc); err != nil || !ok {
			t.Fatalf("expected NY Oct->Dec DST prepared INSERT with LastInsertID>0 to match, got ok=%v err=%v miss=%s", ok, err, miss)
		}
	})

	t.Run("kolkata_to_utc_text_insert_with_last_insert_id", func(t *testing.T) {
		recAt := time.Date(2026, 12, 25, 10, 0, 7, 0, time.UTC)
		now := time.Date(2026, 12, 26, 10, 0, 5, 0, time.UTC)
		recSQL1 := "INSERT INTO job_runs (name, created_at) VALUES ('nightly', '2026-12-25 15:30:07')"
		recSQL2 := "INSERT INTO job_runs (name, created_at) VALUES ('nightly', '2026-12-25 15:30:08')"
		liveSQL := "INSERT INTO job_runs (name, created_at) VALUES ('nightly', '2026-12-26 10:00:05')"
		m1 := mkQueryWrite("ist-utc-q1", recSQL1, "ok-1", recAt, 201)
		m2 := mkQueryWrite("ist-utc-q2", recSQL2, "ok-2", recAt.Add(time.Second), 202)
		mm := setupManager(t, []*models.Mock{m1, m2}, recAt, now)
		liveReq := liveTestQueryReq(liveSQL)
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveReq, mm, nil); err != nil || !ok {
			t.Fatalf("expected Kolkata->UTC text INSERT with LastInsertID>0 to match, got ok=%v err=%v miss=%s", ok, err, miss)
		}
	})

	t.Run("kolkata_to_utc_prepared_insert_with_last_insert_id", func(t *testing.T) {
		recAt := time.Date(2026, 12, 25, 10, 0, 7, 0, time.UTC)
		now := time.Date(2026, 12, 26, 10, 0, 5, 0, time.UTC)
		const prepSQL = "INSERT INTO job_runs (name, created_at) VALUES (?, ?)"
		m1 := mkExecWrite("ist-utc-e1", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "nightly"},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-25 15:30:07"},
		}, "ok-1", recAt, 201)
		m2 := mkExecWrite("ist-utc-e2", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "nightly"},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-25 15:30:08"},
		}, "ok-2", recAt.Add(time.Second), 202)
		mm := setupManager(t, []*models.Mock{m1, m2}, recAt, now)
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
		liveReq := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 2,
				NullBitmap: []byte{0}, NewParamsBindFlag: 1,
				Parameters: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "nightly"},
					{Type: uint16(mysql.FieldTypeString), Value: "2026-12-26 10:00:05"},
				},
			},
		}}
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveReq, mm, dc); err != nil || !ok {
			t.Fatalf("expected Kolkata->UTC prepared INSERT with LastInsertID>0 to match, got ok=%v err=%v miss=%s", ok, err, miss)
		}
	})

	t.Run("once_recorded_shedlock_update_shifted_kolkata_to_utc", func(t *testing.T) {
		recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		now := recAt.Add(24 * time.Hour)
		const shedSQL = "UPDATE shedlock SET lock_until = ?, locked_at = ?, locked_by = ? WHERE name = ? AND lock_until <= ?"
		mShed := mkTestMySQLExecMock(t, "shed-ist-1", shedSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-24 15:35:00"},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-24 15:30:00"},
			{Type: uint16(mysql.FieldTypeString), Value: "orders-api-7c9d8b6f5-x2k4p"},
			{Type: uint16(mysql.FieldTypeString), Value: "sync_invoices"},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-24 15:30:00"},
		}, "shed-ok", recAt, nil)
		mShed.Spec.Metadata["scope"] = "worker"
		mShed.TestModeInfo.Lifetime = models.LifetimeSession

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			visit(mShed.Name, func() (*models.Mock, error) { return mShed, nil })
			return nil
		})
		mm.SetMocksWithWindow(nil, []*models.Mock{mShed}, models.BaseTime, recAt.Add(time.Hour))
		mm.SetMocksWithWindow(nil, []*models.Mock{mShed}, recAt.Add(-time.Minute), recAt.Add(time.Minute))
		mm.OpenExactTestConcurrent("T-shed", nil, []*models.Mock{mShed}, nil)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: shedSQL}}
		liveShed := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 32}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 5,
				NullBitmap: []byte{0}, NewParamsBindFlag: 1,
				Parameters: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "2026-12-25 10:05:00"},
					{Type: uint16(mysql.FieldTypeString), Value: "2026-12-25 10:00:00"},
					{Type: uint16(mysql.FieldTypeString), Value: "orders-api-9b8c7d6e5-q4m8n"},
					{Type: uint16(mysql.FieldTypeString), Value: "sync_invoices"},
					{Type: uint16(mysql.FieldTypeString), Value: "2026-12-25 10:00:00"},
				},
			},
		}}
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveShed, mm, dc); err != nil || !ok {
			t.Fatalf("expected once-recorded ShedLock UPDATE Kolkata->UTC to match, got ok=%v err=%v miss=%s", ok, err, miss)
		}
	})
}

func TestMySQLOutsideClockDoor_ExpiryColumnRefusedAndDoesNotPin(t *testing.T) {
	ctx := context.Background()

	setupManager := func(t *testing.T, mocks []*models.Mock, recAt, now time.Time) *proxy.MockManager {
		t.Helper()
		winStart := recAt.Add(time.Minute)
		winEnd := recAt.Add(time.Hour)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, mc := range mocks {
				m := mc
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					return nil
				}
			}
			return nil
		})
		names := make([]string, len(mocks))
		for i, m := range mocks {
			m.TestModeInfo.Lifetime = models.LifetimeSession
			names[i] = m.Name
		}
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, winEnd)
		mm.ServeExactBackground(models.RecordedWithS12Routing, names, nil)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: winStart, End: winEnd}})
		mm.ServeExactTest("test-1", nil)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	t.Run("shortened_expires_at_refused_and_never_pins_zone", func(t *testing.T) {
		recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
		now := time.Date(2026, 12, 26, 10, 0, 5, 0, time.UTC)
		mExp1 := mkTestMySQLQueryMock(t, "sess-exp-1", "INSERT INTO sessions (expires_at) VALUES ('2026-12-25 11:00:00')", "ok-1", recAt, nil, nil)
		mExp2 := mkTestMySQLQueryMock(t, "sess-exp-2", "INSERT INTO sessions (expires_at) VALUES ('2026-12-25 11:00:01')", "ok-2", recAt.Add(time.Second), nil, nil)
		mIst1 := mkTestMySQLQueryMock(t, "heartbeat-ist-1", "UPDATE heartbeats SET updated_at = '2026-12-25 15:30:00' WHERE service = 'orders'", "ok-ist-1", recAt, nil, nil)
		mIst2 := mkTestMySQLQueryMock(t, "heartbeat-ist-2", "UPDATE heartbeats SET updated_at = '2026-12-25 15:30:01' WHERE service = 'orders'", "ok-ist-2", recAt.Add(time.Second), nil, nil)
		mm := setupManager(t, []*models.Mock{mExp1, mExp2, mIst1, mIst2}, recAt, now)

		liveExp := liveTestQueryReq("INSERT INTO sessions (expires_at) VALUES ('2026-12-26 10:00:05')")
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExp, mm, nil); err != nil || ok {
			t.Fatalf("expected outside INSERT with shortened expires_at (+1h -> +0h) to be refused, got ok=%v err=%v", ok, err)
		}

		// Pin must remain unpoisoned so a genuine Kolkata->UTC write still matches.
		liveIst := liveTestQueryReq("UPDATE heartbeats SET updated_at = '2026-12-26 10:00:05' WHERE service = 'orders'")
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveIst, mm, nil); err != nil || !ok {
			t.Fatalf("expected subsequent Kolkata->UTC UPDATE to still match after refused expires_at, got ok=%v err=%v miss=%s", ok, err, miss)
		}
	})

	t.Run("dst_extended_expires_at_refused", func(t *testing.T) {
		recAt := time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC)
		now := time.Date(2026, 7, 15, 10, 0, 5, 0, time.UTC)
		mExp1 := mkTestMySQLQueryMock(t, "sess-dst-1", "INSERT INTO sessions (expires_at) VALUES ('2026-01-15 11:00:00')", "ok-1", recAt, nil, nil)
		mExp2 := mkTestMySQLQueryMock(t, "sess-dst-2", "INSERT INTO sessions (expires_at) VALUES ('2026-01-15 11:00:01')", "ok-2", recAt.Add(time.Second), nil, nil)
		mm := setupManager(t, []*models.Mock{mExp1, mExp2}, recAt, now)

		liveExp := liveTestQueryReq("INSERT INTO sessions (expires_at) VALUES ('2026-07-15 12:00:05')")
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveExp, mm, nil); err != nil || ok {
			t.Fatalf("expected outside INSERT with extended expires_at across winter->summer (+1h -> +2h) to be refused, got ok=%v err=%v", ok, err)
		}
	})
}

func TestMySQLOutsideClockDoor_ColumnOrderPreScanSessionsAndBookings(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 25, 10, 0, 3, 0, time.UTC)
	now := time.Date(2026, 12, 26, 10, 0, 5, 0, time.UTC)

	setupManager := func(t *testing.T, mocks []*models.Mock) *proxy.MockManager {
		t.Helper()
		winStart := recAt.Add(time.Minute)
		winEnd := recAt.Add(time.Hour)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, mc := range mocks {
				m := mc
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					return nil
				}
			}
			return nil
		})
		names := make([]string, len(mocks))
		for i, m := range mocks {
			m.TestModeInfo.Lifetime = models.LifetimeSession
			names[i] = m.Name
		}
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, winEnd)
		mm.ServeExactBackground(models.RecordedWithS12Routing, names, nil)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: winStart, End: winEnd}})
		mm.ServeExactTest("test-1", nil)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	t.Run("sessions_expires_at_before_created_at_ist_to_utc", func(t *testing.T) {
		const prepSQL = "INSERT INTO sessions (token, expires_at, created_at) VALUES (?, ?, ?)"
		m1 := mkTestMySQLExecMock(t, "sess-col-1", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "tok-a1b2c3d4e5f6"},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-25 16:00:03"},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-25 15:30:03"},
		}, "ok-1", recAt, nil)
		m2 := mkTestMySQLExecMock(t, "sess-col-2", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "tok-b2c3d4e5f6a1"},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-25 16:00:04"},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-25 15:30:04"},
		}, "ok-2", recAt.Add(time.Second), nil)
		mm := setupManager(t, []*models.Mock{m1, m2})
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
		liveReq := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 3,
				NullBitmap: []byte{0}, NewParamsBindFlag: 1,
				Parameters: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "tok-f9e8d7c6b5a4"},
					{Type: uint16(mysql.FieldTypeString), Value: "2026-12-26 10:30:05"},
					{Type: uint16(mysql.FieldTypeString), Value: "2026-12-26 10:00:05"},
				},
			},
		}}
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveReq, mm, dc); err != nil || !ok {
			t.Fatalf("expected INSERT INTO sessions(token, expires_at, created_at) IST->UTC to match, got ok=%v err=%v miss=%s", ok, err, miss)
		}
	})

	t.Run("bookings_starts_at_before_created_at_ist_to_utc", func(t *testing.T) {
		const prepSQL = "INSERT INTO bookings (starts_at, created_at) VALUES (?, ?)"
		m1 := mkTestMySQLExecMock(t, "book-col-1", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-25 16:30:03"},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-25 15:30:03"},
		}, "ok-1", recAt, nil)
		m2 := mkTestMySQLExecMock(t, "book-col-2", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-25 16:30:04"},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-25 15:30:04"},
		}, "ok-2", recAt.Add(time.Second), nil)
		mm := setupManager(t, []*models.Mock{m1, m2})
		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: prepSQL}}
		liveReq := mysql.Request{PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status: 0x17, StatementID: 1, IterationCount: 1, ParameterCount: 2,
				NullBitmap: []byte{0}, NewParamsBindFlag: 1,
				Parameters: []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "2026-12-26 11:00:05"},
					{Type: uint16(mysql.FieldTypeString), Value: "2026-12-26 10:00:05"},
				},
			},
		}}
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveReq, mm, dc); err != nil || !ok {
			t.Fatalf("expected INSERT INTO bookings(starts_at, created_at) IST->UTC to match, got ok=%v err=%v miss=%s", ok, err, miss)
		}
	})
}

func TestMySQLInsideTestWriteRepeat_ExplicitZoneAndNaiveStrict60sGuard(t *testing.T) {
	ctx := context.Background()

	setupOwnWrites := func(t *testing.T, ownMocks []*models.Mock, bgMocks []*models.Mock, recAt, now time.Time) *proxy.MockManager {
		t.Helper()
		winStart := recAt.Add(-time.Minute)
		winEnd := recAt.Add(time.Hour)
		all := make([]*models.Mock, 0, len(ownMocks)+len(bgMocks))
		for _, m := range ownMocks {
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			all = append(all, m)
		}
		bgNames := make([]string, 0, len(bgMocks))
		for _, m := range bgMocks {
			m.TestModeInfo.Lifetime = models.LifetimeSession
			bgNames = append(bgNames, m.Name)
			all = append(all, m)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, mc := range all {
				m := mc
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(ownMocks, bgMocks, winStart, winEnd)
		if len(bgNames) > 0 {
			mm.ServeExactBackground(models.RecordedWithS12Routing, bgNames, nil)
		}
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: winStart, End: winEnd}})
		mm.ServeExactTest("test-1", ownMocks)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	t.Run("explicit_zone_minus_1h_repeat_refused", func(t *testing.T) {
		recAt := time.Date(2026, 12, 24, 10, 0, 7, 0, time.UTC)
		now := time.Date(2026, 12, 24, 13, 0, 7, 0, time.UTC)
		m1 := mkTestMySQLQueryMock(t, "tz-w1", "INSERT INTO ts_w_q(at, val) VALUES ('2026-12-24T10:00:07Z', 'w')", "nr-1", recAt, nil, nil)
		m2 := mkTestMySQLQueryMock(t, "tz-w2", "INSERT INTO ts_w_q(at, val) VALUES ('2026-12-24T09:00:07Z', 'w')", "nr-2", recAt.Add(time.Second), nil, nil)
		mm := setupOwnWrites(t, []*models.Mock{m1, m2}, nil, recAt, now)

		live := liveTestQueryReq("INSERT INTO ts_w_q(at, val) VALUES ('2026-12-24T13:00:07Z', 'w')")
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), live, mm, nil); err != nil || !ok {
			t.Fatalf("call 1 expected match on m1, got ok=%v err=%v miss=%s", ok, err, miss)
		}
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), live, mm, nil); err != nil || ok {
			t.Fatalf("call 2 explicit-zone -1h repeat must be refused, got ok=%v err=%v", ok, err)
		}
	})

	t.Run("naive_minus_3m_repeat_refused", func(t *testing.T) {
		recAt := time.Date(2026, 12, 24, 10, 0, 7, 0, time.UTC)
		now := time.Date(2026, 12, 24, 13, 0, 7, 0, time.UTC)
		m1 := mkTestMySQLQueryMock(t, "naive-w1", "INSERT INTO ts_w_q(at, val) VALUES ('2026-12-24 10:00:07', 'w')", "nr-1", recAt, nil, nil)
		m2 := mkTestMySQLQueryMock(t, "naive-w2", "INSERT INTO ts_w_q(at, val) VALUES ('2026-12-24 09:57:07', 'w')", "nr-2", recAt.Add(time.Second), nil, nil)
		mm := setupOwnWrites(t, []*models.Mock{m1, m2}, nil, recAt, now)

		live := liveTestQueryReq("INSERT INTO ts_w_q(at, val) VALUES ('2026-12-24 13:00:07', 'w')")
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), live, mm, nil); err != nil || !ok {
			t.Fatalf("call 1 expected match on m1, got ok=%v err=%v miss=%s", ok, err, miss)
		}
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), live, mm, nil); err != nil || ok {
			t.Fatalf("call 2 naive -3m repeat must be refused, got ok=%v err=%v", ok, err)
		}
	})

	t.Run("pinned_cross_zone_inside_write_60s_allowed_minus_3m_refused", func(t *testing.T) {
		recAt := time.Date(2026, 12, 25, 10, 0, 7, 0, time.UTC)
		now := time.Date(2026, 12, 26, 10, 0, 7, 0, time.UTC)
		mBg := mkTestMySQLQueryMock(t, "bg-pin-ist", "SELECT id FROM heartbeats WHERE updated_at = '2026-12-25 15:30:07'", "ok-bg", recAt.Add(-2*time.Minute), nil, nil)
		m1 := mkTestMySQLQueryMock(t, "ist-w1", "INSERT INTO ts_w_q(at, val) VALUES ('2026-12-25 15:30:07', 'w')", "nr-1", recAt, nil, nil)
		m2 := mkTestMySQLQueryMock(t, "ist-w2", "INSERT INTO ts_w_q(at, val) VALUES ('2026-12-25 15:30:37', 'w')", "nr-2", recAt.Add(time.Second), nil, nil)
		m3 := mkTestMySQLQueryMock(t, "ist-w3", "INSERT INTO ts_w_q(at, val) VALUES ('2026-12-25 15:27:07', 'w')", "nr-3", recAt.Add(2*time.Second), nil, nil)
		mm := setupOwnWrites(t, []*models.Mock{m1, m2, m3}, []*models.Mock{mBg}, recAt, now)

		// Pin (22, 0) via genuine Kolkata->UTC read first.
		if !integrations.DynamicValOptions(mm, time.Time{}).ClockZonePin.TryPin(22, 0) {
			t.Fatal("failed to pin (22, 0)")
		}
		live0 := liveTestQueryReq("INSERT INTO ts_w_q(at, val) VALUES ('2026-12-26 10:00:07', 'w')")
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), live0, mm, nil); err != nil || !ok {
			t.Fatalf("call 1 pinned IST->UTC expected match, got ok=%v err=%v miss=%s", ok, err, miss)
		}
		live30 := liveTestQueryReq("INSERT INTO ts_w_q(at, val) VALUES ('2026-12-26 10:00:37', 'w')")
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), live30, mm, nil); err != nil || !ok {
			t.Fatalf("call 2 pinned IST->UTC <=60s expected match, got ok=%v err=%v miss=%s", ok, err, miss)
		}
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), live0, mm, nil); err != nil || ok {
			t.Fatalf("call 3 pinned IST->UTC -3m repeat must be refused, got ok=%v err=%v", ok, err)
		}
	})

	t.Run("real_dst_inside_write_60s_allowed_minus_3m_refused", func(t *testing.T) {
		recAt := time.Date(2026, 10, 20, 14, 0, 7, 0, time.UTC)
		now := time.Date(2026, 12, 26, 14, 0, 7, 0, time.UTC)
		m1 := mkTestMySQLQueryMock(t, "dst-w1", "INSERT INTO ts_w_q(at, val) VALUES ('2026-10-20 10:00:07', 'w')", "nr-1", recAt, nil, nil)
		m2 := mkTestMySQLQueryMock(t, "dst-w2", "INSERT INTO ts_w_q(at, val) VALUES ('2026-10-20 10:00:37', 'w')", "nr-2", recAt.Add(time.Second), nil, nil)
		m3 := mkTestMySQLQueryMock(t, "dst-w3", "INSERT INTO ts_w_q(at, val) VALUES ('2026-10-20 09:57:07', 'w')", "nr-3", recAt.Add(2*time.Second), nil, nil)
		mm := setupOwnWrites(t, []*models.Mock{m1, m2, m3}, nil, recAt, now)

		live0 := liveTestQueryReq("INSERT INTO ts_w_q(at, val) VALUES ('2026-12-26 09:00:07', 'w')")
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), live0, mm, nil); err != nil || !ok {
			t.Fatalf("call 1 NY Oct->Dec DST expected match, got ok=%v err=%v miss=%s", ok, err, miss)
		}
		live30 := liveTestQueryReq("INSERT INTO ts_w_q(at, val) VALUES ('2026-12-26 09:00:37', 'w')")
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), live30, mm, nil); err != nil || !ok {
			t.Fatalf("call 2 NY Oct->Dec DST <=60s expected match, got ok=%v err=%v miss=%s", ok, err, miss)
		}
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), live0, mm, nil); err != nil || ok {
			t.Fatalf("call 3 NY Oct->Dec DST -3m repeat must be refused, got ok=%v err=%v", ok, err)
		}
	})
}

func TestMySQLClockZonePin_RejectedShortCodeOutsideWriteNeverPoisonsRealMatch(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 26, 10, 0, 5, 0, time.UTC)
	winStart := recAt.Add(time.Minute)
	winEnd := recAt.Add(time.Hour)

	// m1 has a short unrecognized code 'ab12' and a +1h timestamp (+4, 0).
	// m2 has the exact code 'xy99' and a genuine Kolkata->UTC timestamp (+22, 0).
	// Rejecting m1 on sawShortUnrecognizedCode must never poison ClockZonePin.
	m1 := mkTestMySQLQueryMock(t, "job-bad-short-code", "INSERT INTO job_runs (code, created_at) VALUES ('ab12', '2026-12-25 11:00:00')", "ok-1", recAt, nil, nil)
	m2 := mkTestMySQLQueryMock(t, "job-real-kolkata", "INSERT INTO job_runs (code, created_at) VALUES ('xy99', '2026-12-25 15:30:00')", "ok-2", recAt.Add(time.Second), nil, nil)
	m1.TestModeInfo.Lifetime = models.LifetimeSession
	m2.TestModeInfo.Lifetime = models.LifetimeSession

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	mocks := []*models.Mock{m1, m2}
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, mc := range mocks {
			m := mc
			if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
				return nil
			}
		}
		return nil
	})
	mm.SetMocksWithWindow(nil, mocks, models.BaseTime, winEnd)
	mm.ServeExactBackground(models.RecordedWithS12Routing, []string{m1.Name, m2.Name}, nil)
	mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: winStart, End: winEnd}})
	mm.ServeExactTest("test-1", nil)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
	ks := dynamicval.NewKnownSet()
	ks.Freeze()
	mm.SetInboundOrigin(ks, false)

	liveReq := liveTestQueryReq("INSERT INTO job_runs (code, created_at) VALUES ('xy99', '2026-12-26 10:00:05')")
	if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveReq, mm, nil); err != nil || !ok {
		t.Fatalf("expected real Kolkata->UTC outside write m2 to match without pin poisoning from rejected m1, got ok=%v err=%v miss=%s", ok, err, miss)
	}
	if z1, z2, pinned := integrations.DynamicValOptions(mm, time.Time{}).ClockZonePin.Pair(); !pinned || z1 != 22 || z2 != 0 {
		t.Fatalf("ClockZonePin.Pair() = (%d, %d, %v), want (22, 0, true)", z1, z2, pinned)
	}
}

func TestMySQLOutsideClockDoor_WhereCreatedAtBetweenWindowRefusedAndExistingPinUsed(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 24, 10, 17, 3, 0, time.UTC)
	now := time.Date(2026, 12, 26, 10, 17, 5, 0, time.UTC)
	winStart := recAt.Add(time.Minute)
	winEnd := recAt.Add(time.Hour)

	setupSessionMgr := func(t *testing.T, mocks []*models.Mock) *proxy.MockManager {
		t.Helper()
		names := make([]string, 0, len(mocks))
		for _, m := range mocks {
			m.TestModeInfo.Lifetime = models.LifetimeSession
			names = append(names, m.Name)
		}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, mc := range mocks {
				m := mc
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(nil, mocks, models.BaseTime, winEnd)
		mm.ServeExactBackground(models.RecordedWithS12Routing, names, nil)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: winStart, End: winEnd}})
		mm.ServeExactTest("test-1", nil)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	t.Run("where_created_at_between_prev_hour_to_last_hour_refused_and_followon_expiry_refused", func(t *testing.T) {
		const sqlText = "SELECT id FROM events WHERE created_at BETWEEN ? AND ?"
		mBetween := mkTestMySQLExecMock(t, "between-prev-hour", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-24 08:17:02"},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-24 09:17:02"},
		}, "ok-between", recAt, nil)
		mLease := mkTestMySQLQueryMock(t, "lease-1h", "INSERT INTO leases (owner, expires_at) VALUES ('orders', '2026-12-24 11:17:03')", "ok-1", recAt.Add(time.Second), nil, nil)
		mm := setupSessionMgr(t, []*models.Mock{mBetween, mLease})

		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: sqlText}}
		liveBetween := mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					Status:            0x17,
					StatementID:       1,
					IterationCount:    1,
					ParameterCount:    2,
					NullBitmap:        []byte{0},
					NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "2026-12-26 09:17:04"},
						{Type: uint16(mysql.FieldTypeString), Value: "2026-12-26 10:17:04"},
					},
				},
			},
		}
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveBetween, mm, dc); err != nil || ok {
			t.Fatalf("WHERE created_at BETWEEN previous-hour -> last-hour must be refused, got ok=%v err=%v", ok, err)
		}
		if z1, z2, pinned := integrations.DynamicValOptions(mm, time.Time{}).ClockZonePin.Pair(); pinned {
			t.Fatalf("refused WHERE created_at BETWEEN must not pin ClockZonePin, got (%d, %d)", z1, z2)
		}

		// Follow-on expires_at (+1h -> +2h) must stay refused.
		liveLease := liveTestQueryReq("INSERT INTO leases (owner, expires_at) VALUES ('orders', '2026-12-26 12:17:05')")
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveLease, mm, nil); err != nil || ok {
			t.Fatalf("follow-on expires_at +1h->+2h after refused BETWEEN must stay refused, got ok=%v err=%v", ok, err)
		}
	})

	t.Run("positive_control_insert_pins_ist_to_utc_then_where_between_uses_pin", func(t *testing.T) {
		const sqlText = "SELECT id FROM events WHERE created_at BETWEEN ? AND ?"
		mInsert1 := mkTestMySQLQueryMock(t, "ins-ist-1", "INSERT INTO events (name, created_at) VALUES ('ready', '2026-12-24 15:47:03')", "ok-1", recAt, nil, nil)
		mInsert2 := mkTestMySQLQueryMock(t, "ins-ist-2", "INSERT INTO events (name, created_at) VALUES ('ready', '2026-12-24 15:47:04')", "ok-2", recAt.Add(time.Second), nil, nil)
		mBetween := mkTestMySQLExecMock(t, "between-ist", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-24 14:47:03"},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-24 15:47:03"},
		}, "ok-between", recAt.Add(2*time.Second), nil)
		mm := setupSessionMgr(t, []*models.Mock{mInsert1, mInsert2, mBetween})

		liveInsert := liveTestQueryReq("INSERT INTO events (name, created_at) VALUES ('ready', '2026-12-26 10:17:05')")
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveInsert, mm, nil); err != nil || !ok {
			t.Fatalf("INSERT created_at IST->UTC expected match and pin, got ok=%v err=%v miss=%s", ok, err, miss)
		}
		if z1, z2, pinned := integrations.DynamicValOptions(mm, time.Time{}).ClockZonePin.Pair(); !pinned || z1 != 22 || z2 != 0 {
			t.Fatalf("ClockZonePin.Pair() = (%d, %d, %v), want (22, 0, true)", z1, z2, pinned)
		}

		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: sqlText}}
		liveBetween := mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					Status:            0x17,
					StatementID:       1,
					IterationCount:    1,
					ParameterCount:    2,
					NullBitmap:        []byte{0},
					NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "2026-12-26 09:17:05"},
						{Type: uint16(mysql.FieldTypeString), Value: "2026-12-26 10:17:05"},
					},
				},
			},
		}
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveBetween, mm, dc); err != nil || !ok {
			t.Fatalf("WHERE created_at BETWEEN under existing IST->UTC pin must pass, got ok=%v err=%v miss=%s", ok, err, miss)
		}
	})
}
