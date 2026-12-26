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
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func TestMySQLClockZonePinReadOnly_ReorderedOwnAndOutsidePathsNeverPoisonPin(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 24, 10, 17, 3, 0, time.UTC)
	now := time.Date(2026, 12, 26, 10, 17, 5, 0, time.UTC)
	winStart := recAt.Add(-time.Minute)
	winEnd := recAt.Add(time.Hour)

	setupOwnWithOutsideLeaseMgr := func(t *testing.T, ownMocks []*models.Mock) *proxy.MockManager {
		t.Helper()
		leaseRecAt := recAt.Add(-2 * time.Minute)
		mLease := mkTestMySQLQueryMock(
			t,
			"outside-lease-1h",
			"INSERT INTO leases (owner, expires_at) VALUES ('orders', '2026-12-24 11:15:03')",
			"ok-lease",
			leaseRecAt,
			nil,
			nil,
		)
		mLease.TestModeInfo.Lifetime = models.LifetimeSession
		allMocks := append([]*models.Mock{mLease}, ownMocks...)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, mc := range allMocks {
				m := mc
				if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
					return nil
				}
			}
			return nil
		})
		for _, m := range ownMocks {
			m.TestModeInfo.Lifetime = models.LifetimePerTest
			m.TestModeInfo.IsFiltered = true
		}
		mm.SetMocksWithWindow(ownMocks, []*models.Mock{mLease}, models.BaseTime, winEnd)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: winStart, End: winEnd}})
		mm.ServeExactTest("test-1", ownMocks)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	assertUnpinnedAndFollowOnLeaseRefused := func(t *testing.T, mm *proxy.MockManager, label string) {
		t.Helper()
		if z1, z2, pinned := integrations.DynamicValOptions(mm, time.Time{}).ClockZonePin.Pair(); pinned {
			t.Fatalf("%s must not pin ClockZonePin, got (%d, %d)", label, z1, z2)
		}
		// Follow-on outside expires_at (+1h -> +2h) must stay refused because the
		// shared ClockZonePin was never poisoned to (-4, 0).
		liveLease := liveTestQueryReq("INSERT INTO leases (owner, expires_at) VALUES ('orders', '2026-12-26 12:17:05')")
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveLease, mm, nil); err != nil || ok {
			t.Fatalf("%s: follow-on outside expires_at (+1h -> +2h) must stay refused, got ok=%v err=%v", label, ok, err)
		}
	}

	t.Run("reordered_own_where_created_at_never_pins_or_poisons", func(t *testing.T) {
		mSel := mkTestMySQLQueryMock(
			t,
			"own-reord-sel",
			"SELECT id FROM events WHERE status = 'open' AND created_at >= '2026-12-24 09:17:02'",
			"ok-sel",
			recAt,
			nil,
			nil,
		)
		mm := setupOwnWithOutsideLeaseMgr(t, []*models.Mock{mSel})

		liveSel := liveTestQueryReq("SELECT id FROM events WHERE created_at >= '2026-12-26 10:17:04' AND status = 'open'")
		_, _, _, _ = replayer.MatchForTest(ctx, zap.NewNop(), liveSel, mm, nil)
		assertUnpinnedAndFollowOnLeaseRefused(t, mm, "reordered own SELECT WHERE created_at")
	})

	t.Run("reordered_own_stmt_execute_where_created_at_never_pins_or_poisons", func(t *testing.T) {
		const recSQL = "UPDATE events SET a = ?, b = ? WHERE created_at >= ?"
		const liveSQL = "UPDATE events SET b = ?, a = ? WHERE created_at >= ?"
		mUpd := mkTestMySQLExecMock(t, "own-reord-upd", recSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "alpha"},
			{Type: uint16(mysql.FieldTypeString), Value: "beta"},
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-24 09:17:02"},
		}, "ok-upd", recAt, nil)
		mm := setupOwnWithOutsideLeaseMgr(t, []*models.Mock{mUpd})

		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: liveSQL}}
		liveUpd := mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					Status:            0x17,
					StatementID:       1,
					IterationCount:    1,
					ParameterCount:    3,
					NullBitmap:        []byte{0},
					NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "beta"},
						{Type: uint16(mysql.FieldTypeString), Value: "alpha"},
						{Type: uint16(mysql.FieldTypeString), Value: "2026-12-26 10:17:04"},
					},
				},
			},
		}
		_, _, _, _ = replayer.MatchForTest(ctx, zap.NewNop(), liveUpd, mm, dc)
		assertUnpinnedAndFollowOnLeaseRefused(t, mm, "reordered own UPDATE WHERE created_at")
	})

	t.Run("unused_own_moved_date_where_created_at_never_pins_or_poisons", func(t *testing.T) {
		const sqlText = "SELECT id FROM events WHERE created_at >= ?"
		m1 := mkTestMySQLExecMock(t, "own-moved-1", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-24 09:17:02"},
		}, "ok-1", recAt, nil)
		m2 := mkTestMySQLExecMock(t, "own-moved-2", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-24 09:17:03"},
		}, "ok-2", recAt.Add(time.Second), nil)
		mm := setupOwnWithOutsideLeaseMgr(t, []*models.Mock{m1, m2})

		dc := &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: sqlText}}
		liveSel := mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 64}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					Status:            0x17,
					StatementID:       1,
					IterationCount:    1,
					ParameterCount:    1,
					NullBitmap:        []byte{0},
					NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "2026-12-26 10:17:04"},
					},
				},
			},
		}
		_, _, _, _ = replayer.MatchForTest(ctx, zap.NewNop(), liveSel, mm, dc)
		assertUnpinnedAndFollowOnLeaseRefused(t, mm, "unused own SELECT WHERE created_at")
	})

	t.Run("outside_changed_write_delete_where_and_insert_expires_at_never_poison_pin", func(t *testing.T) {
		outsideAt := time.Date(2026, 12, 24, 10, 17, 3, 0, time.UTC)
		testStart := outsideAt.Add(5 * time.Minute)
		testEnd := outsideAt.Add(time.Hour)

		setupOutsideCallMgr := func(t *testing.T, mocks []*models.Mock) *proxy.MockManager {
			t.Helper()
			t.Setenv(provenswitch.Env, "1")
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			mm.SeedStartupCutoff(testStart)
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
			mm.StageExactBackground(models.RecordedWithS12Routing)
			mm.SetMocksWithWindow(nil, mocks, models.BaseTime, testEnd)
			mm.ServeExactBackground(models.RecordedWithS12Routing, names, nil)
			mm.ServeExactPool(models.PoolKeyNone, names)
			mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: testStart, End: testEnd}})
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return now, true })
			ks := dynamicval.NewKnownSet()
			ks.Freeze()
			mm.SetInboundOrigin(ks, false)
			return mm
		}

		// Case 1: outside-test DELETE WHERE created_at (-1h -> now) must not commit (-4, 0) pin.
		mDel := mkTestMySQLQueryMock(
			t,
			"outside-del-where",
			"DELETE FROM events WHERE created_at >= '2026-12-24 09:17:02'",
			"ok-del",
			outsideAt,
			nil,
			nil,
		)
		mmDel := setupOutsideCallMgr(t, []*models.Mock{mDel})
		liveDel := liveTestQueryReq("DELETE FROM events WHERE created_at >= '2026-12-26 10:17:04'")
		_, _, _, _ = replayer.MatchForTest(ctx, zap.NewNop(), liveDel, mmDel, nil)
		if z1, z2, pinned := integrations.DynamicValOptions(mmDel, time.Time{}).ClockZonePin.Pair(); pinned {
			t.Fatalf("outside DELETE WHERE created_at (-1h -> now) must NOT pin ClockZonePin, got (%d, %d)", z1, z2)
		}

		// Case 2: outside-test INSERT expires_at (+1h -> now) must not commit (+4, 0) pin.
		mExp := mkTestMySQLQueryMock(
			t,
			"outside-ins-exp",
			"INSERT INTO leases (expires_at) VALUES ('2026-12-24 11:17:03')",
			"ok-exp",
			outsideAt,
			nil,
			nil,
		)
		mmExp := setupOutsideCallMgr(t, []*models.Mock{mExp})
		liveExp := liveTestQueryReq("INSERT INTO leases (expires_at) VALUES ('2026-12-26 10:17:05')")
		_, _, _, _ = replayer.MatchForTest(ctx, zap.NewNop(), liveExp, mmExp, nil)
		if z1, z2, pinned := integrations.DynamicValOptions(mmExp, time.Time{}).ClockZonePin.Pair(); pinned {
			t.Fatalf("outside INSERT expires_at (+1h -> now) must NOT pin ClockZonePin, got (%d, %d)", z1, z2)
		}
	})
}
