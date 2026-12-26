package replayer_test

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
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
