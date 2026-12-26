package replayer

import (
	"context"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

type clockPinProbeTestDb struct {
	*exactMatchingOnlyMySQLDb
	appClock  time.Time
	keepMu    sync.Mutex
	keepSlots map[any]any
}

func (d *clockPinProbeTestDb) AppClockNow(time.Time) (time.Time, bool) {
	return d.appClock, !d.appClock.IsZero()
}

func (d *clockPinProbeTestDb) DynamicValKnownValue(string) bool    { return false }
func (d *clockPinProbeTestDb) DynamicValRecordedValue(string) bool { return false }
func (d *clockPinProbeTestDb) OwnedByOpenTest(m *models.Mock) bool {
	return m != nil && m.TestModeInfo.Lifetime == models.LifetimePerTest
}

func (d *clockPinProbeTestDb) Keep(slot any, mk func() any) (any, bool) {
	d.keepMu.Lock()
	defer d.keepMu.Unlock()
	if d.keepSlots == nil {
		d.keepSlots = make(map[any]any)
	}
	if v, ok := d.keepSlots[slot]; ok {
		return v, true
	}
	v := mk()
	d.keepSlots[slot] = v
	return v, true
}

func (d *clockPinProbeTestDb) InboundOrigin() (*dynamicval.KnownSet, bool) {
	ks := dynamicval.NewKnownSet()
	ks.Freeze()
	return ks, false
}

func mkQueryMockForPinProbe(name, sql string, recAt time.Time, lifetime models.Lifetime) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.MySQL,
		Spec: models.MockSpec{
			ReqTimestampMock: recAt,
			MySQLRequests: []mysql.Request{
				{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{
							Header: &mysql.Header{PayloadLength: uint32(len(sql) + 1)},
							Type:   comQuery,
						},
						Message: &mysql.QueryPacket{Command: 0x03, Query: sql},
					},
				},
			},
			MySQLResponses: []mysql.Response{
				{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Type: "OK"},
						Message: &mysql.OKPacket{AffectedRows: 1},
					},
				},
			},
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:   lifetime,
			IsFiltered: lifetime == models.LifetimePerTest,
		},
	}
}

func mkLiveQueryReqForPinProbe(sql string) mysql.Request {
	return mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{
				Header: &mysql.Header{PayloadLength: uint32(len(sql) + 1)},
				Type:   comQuery,
			},
			Message: &mysql.QueryPacket{Command: 0x03, Query: sql},
		},
	}
}

func newClockPinProbeDb(perTest, session []*models.Mock, now time.Time) *clockPinProbeTestDb {
	return &clockPinProbeTestDb{
		exactMatchingOnlyMySQLDb: &exactMatchingOnlyMySQLDb{
			fakeMockDb: &fakeMockDb{
				perTest: perTest,
				session: session,
			},
			exactMatching: true,
			deleteReturns: true,
			updateReturns: true,
		},
		appClock: now,
	}
}

func TestMySQLClockZonePin_ProbeAndLookAheadNeverMutateSharedPin(t *testing.T) {
	// Compact 14-digit naive timestamps (yyyyMMddHHmmss) where recorded crosses
	// UTC midnight forward (+1h/+5:30) and live sits at 23:31:05Z (so every
	// positive offset crosses UTC midnight on the live side too, leaving no
	// single common zone for sameCalendarDayDistance) reach
	// matchNaiveTimestampWithZonePin -> ClockZonePin.TryPin directly.
	// - recAtPlus1h = 2026-12-24 23:01:03Z -> "20261225000103" is +01:00 (+4).
	// - recAtIST    = 2026-12-24 20:01:03Z -> "20261225013103" is +05:30 (+22).
	// - now         = 2026-12-26 23:31:05Z -> "20261226233105" is UTC (0).
	recAt := time.Date(2026, 12, 25, 10, 1, 3, 0, time.UTC)
	recAtPlus1h := time.Date(2026, 12, 24, 23, 1, 3, 0, time.UTC)
	recAtIST := time.Date(2026, 12, 24, 20, 1, 3, 0, time.UTC)
	now := time.Date(2026, 12, 26, 23, 31, 5, 0, time.UTC)
	ctx := context.Background()

	t.Run("reordered_write_pass1_rejected_candidate_and_probed_never_poison_pin", func(t *testing.T) {
		// Canonical column order sorts (at, code), so column 0 is `at` (+1h on m1)
		// and column 1 is `code` ('ab12' fails against live 'xy99').
		m1 := mkQueryMockForPinProbe("reord-bad-1", "INSERT INTO job_runs (at, code) VALUES ('20261225000103', 'ab12')", recAtPlus1h, models.LifetimePerTest)
		m2 := mkQueryMockForPinProbe("reord-ist-2", "INSERT INTO job_runs (at, code) VALUES ('20261225013103', 'xy99')", recAtIST, models.LifetimePerTest)
		liveSQL := "INSERT INTO job_runs (code, at) VALUES ('xy99', '20261226233105')"
		liveReq := mkLiveQueryReqForPinProbe(liveSQL)

		// First: probed=true must NEVER mutate the shared pin even when m2 fits.
		dbProbed := newClockPinProbeDb([]*models.Mock{m1, m2}, nil, now)
		pickProbed := pickReorderedMySQLWriteMockWithStop(ctx, zap.NewNop(), dbProbed, nil, []*models.Mock{m1, m2}, func(*models.Mock) bool { return true }, liveSQL, liveReq, false, true, nil)
		if pickProbed.mock == nil || pickProbed.mock.Name != "reord-ist-2" {
			t.Fatalf("probed pick = %v, want reord-ist-2", pickProbed.mock)
		}
		if z1, z2, pinned := integrations.DynamicValOptions(dbProbed, time.Time{}).ClockZonePin.Pair(); pinned {
			t.Fatalf("probed=true must not commit ClockZonePin, got (%d, %d)", z1, z2)
		}

		// Second: non-probed pick must ignore rejected m1 (+4, 0) and commit m2's (+22, 0).
		db := newClockPinProbeDb([]*models.Mock{m1, m2}, nil, now)
		pick := pickReorderedMySQLWriteMockWithStop(ctx, zap.NewNop(), db, nil, []*models.Mock{m1, m2}, func(*models.Mock) bool { return true }, liveSQL, liveReq, false, false, nil)
		if pick.mock == nil || pick.mock.Name != "reord-ist-2" {
			t.Fatalf("non-probed pick = %v, want reord-ist-2", pick.mock)
		}
		if z1, z2, pinned := integrations.DynamicValOptions(db, time.Time{}).ClockZonePin.Pair(); !pinned || z1 != 22 || z2 != 0 {
			t.Fatalf("ClockZonePin.Pair() = (%d, %d, %v), want (22, 0, true)", z1, z2, pinned)
		}
	})

	t.Run("reordered_write_pass2_probed_never_commits_shared_pin", func(t *testing.T) {
		nowPass2 := time.Date(2026, 12, 26, 10, 1, 5, 0, time.UTC)
		mIST := mkQueryMockForPinProbe("reord-p2-ist", "INSERT INTO job_runs (at, code) VALUES ('2026-12-25 15:31:03', 'xy99')", recAt, models.LifetimePerTest)
		liveSQL := "INSERT INTO job_runs (code, at) VALUES ('xy99', '2026-12-26 10:01:05')"
		liveReq := mkLiveQueryReqForPinProbe(liveSQL)

		dbProbed := newClockPinProbeDb([]*models.Mock{mIST}, nil, nowPass2)
		pick := pickReorderedMySQLWriteMockWithStop(ctx, zap.NewNop(), dbProbed, nil, []*models.Mock{mIST}, func(*models.Mock) bool { return true }, liveSQL, liveReq, false, true, nil)
		if pick.mock == nil || pick.mock.Name != "reord-p2-ist" {
			t.Fatalf("probed Pass 2 pick = %v, want reord-p2-ist", pick.mock)
		}
		if z1, z2, pinned := integrations.DynamicValOptions(dbProbed, time.Time{}).ClockZonePin.Pair(); pinned {
			t.Fatalf("Pass 2 probed=true must not commit ClockZonePin, got (%d, %d)", z1, z2)
		}
	})

	t.Run("prefer_clock_distance_rejected_candidate_and_probed_never_poison_pin", func(t *testing.T) {
		eqMock := mkQueryMockForPinProbe("eq-old", "SELECT id FROM events WHERE day = '2026-12-26' AND at = '20261226233105' AND tag = 'ok'", recAtPlus1h, models.LifetimePerTest)
		mBad := mkQueryMockForPinProbe("bad-plus1h", "SELECT id FROM events WHERE day = '2026-12-24' AND at = '20261225000103' AND tag = 'wrong'", recAtPlus1h, models.LifetimePerTest)
		mIST := mkQueryMockForPinProbe("good-ist", "SELECT id FROM events WHERE day = '2026-12-24' AND at = '20261225013103' AND tag = 'ok'", recAtIST, models.LifetimePerTest)
		liveSQL := "SELECT id FROM events WHERE day = '2026-12-26' AND at = '20261226233105' AND tag = 'ok'"
		liveReq := mkLiveQueryReqForPinProbe(liveSQL)
		cands := []*models.Mock{mBad, mIST, eqMock}

		// probed=true must not mutate shared pin.
		dbProbed := newClockPinProbeDb(cands, nil, now)
		altProbed := preferMySQLClockDistanceOverEqual(ctx, zap.NewNop(), dbProbed, nil, cands, func(*models.Mock) bool { return true }, liveSQL, liveReq, eqMock, nil, nil, true)
		if altProbed == nil || altProbed.Name != "good-ist" {
			t.Fatalf("probed alt = %v, want good-ist", altProbed)
		}
		if z1, z2, pinned := integrations.DynamicValOptions(dbProbed, time.Time{}).ClockZonePin.Pair(); pinned {
			t.Fatalf("preferMySQLClockDistanceOverEqual(probed=true) must not commit pin, got (%d, %d)", z1, z2)
		}

		// non-probed must skip mBad without poisoning and commit mIST's (22, 0).
		db := newClockPinProbeDb(cands, nil, now)
		alt := preferMySQLClockDistanceOverEqual(ctx, zap.NewNop(), db, nil, cands, func(*models.Mock) bool { return true }, liveSQL, liveReq, eqMock, nil, nil, false)
		if alt == nil || alt.Name != "good-ist" {
			t.Fatalf("non-probed alt = %v, want good-ist", alt)
		}
		if z1, z2, pinned := integrations.DynamicValOptions(db, time.Time{}).ClockZonePin.Pair(); !pinned || z1 != 22 || z2 != 0 {
			t.Fatalf("ClockZonePin.Pair() = (%d, %d, %v), want (22, 0, true)", z1, z2, pinned)
		}
	})

	t.Run("outside_changed_write_picks_winner_cleanly", func(t *testing.T) {
		mLoser := mkQueryMockForPinProbe("out-loser", "INSERT INTO audits (at, code) VALUES ('2026-12-25 11:01:03', 'ab12')", recAt, models.LifetimeSession)
		mWinner := mkQueryMockForPinProbe("out-winner", "INSERT INTO audits (at, code) VALUES ('2026-12-25 15:31:03', 'xy99')", recAt, models.LifetimeSession)
		liveSQL := "INSERT INTO audits (at, code) VALUES ('2026-12-26 10:01:05', 'xy99')"
		liveReq := mkLiveQueryReqForPinProbe(liveSQL)
		cands := []*models.Mock{mLoser, mWinner}
		db := newClockPinProbeDb(nil, cands, now)

		picked := pickMySQLOutsideChangedWriteMock(ctx, db, nil, cands, liveSQL, liveReq, -1, nil)
		if picked == nil || picked.Name != "out-winner" {
			t.Fatalf("picked = %v, want out-winner", picked)
		}
		if z1, z2, pinned := integrations.DynamicValOptions(db, time.Time{}).ClockZonePin.Pair(); pinned && z1 == 4 && z2 == 0 {
			t.Fatalf("losing outside candidate poisoned ClockZonePin to (%d, %d)", z1, z2)
		}
	})

	t.Run("no_later_exact_lookahead_never_mutates_shared_pin", func(t *testing.T) {
		mCand := mkQueryMockForPinProbe("la-cand", "SELECT id FROM events WHERE at = '2026-12-25 11:01:03' AND tag = 'ok'", recAt, models.LifetimePerTest)
		mLater := mkQueryMockForPinProbe("la-later", "SELECT id FROM events WHERE at = '2026-12-26 10:01:05' AND tag = 'ok'", recAt, models.LifetimePerTest)
		liveSQL := "SELECT id FROM events WHERE at = '2026-12-26 10:01:05' AND tag = 'ok'"
		liveReq := mkLiveQueryReqForPinProbe(liveSQL)
		db := newClockPinProbeDb([]*models.Mock{mCand, mLater}, nil, now)
		baseOpts := newMySQLDynamicValBaseOpts(nil, db)

		_ = mysqlNoLaterExactInCands([]*models.Mock{mCand, mLater}, []*models.Mock{mLater}, liveReq, liveSQL, mCand, baseOpts, false)
		if z1, z2, pinned := baseOpts.ClockZonePin.Pair(); pinned {
			t.Fatalf("mysqlNoLaterExactInCands must not mutate shared ClockZonePin, got (%d, %d)", z1, z2)
		}
	})
}

func TestMySQLPlainDate_AppZoneLosAngelesUnderUTCAgent(t *testing.T) {
	laLoc, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Fatalf("LoadLocation(America/Los_Angeles): %v", err)
	}
	// 2026-12-23T00:30:00Z = 2026-12-22 16:30 PST; 2026-12-24T18:00:00Z = 2026-12-24 10:00 PST.
	recAt := time.Date(2026, 12, 23, 0, 30, 0, 0, time.UTC)
	now := time.Date(2026, 12, 24, 18, 0, 0, 0, time.UTC)

	opts := dynamicval.Options{
		RecordedAt:   recAt,
		Now:          now,
		FieldName:    "business_date",
		AppZone:      laLoc,
		ClockZonePin: dynamicval.NewClockZonePin(),
	}
	if mysqlValueHasClockDistanceMismatch(nil, "2026-12-22", "2026-12-24", opts, true, true, true) {
		t.Fatal("expected LA AppZone plain date 2026-12-22 -> 2026-12-24 under UTC agent to pass mysqlValueHasClockDistanceMismatch")
	}
	if !mysqlValueHasClockDistanceMismatch(nil, "2026-12-22", "2026-12-21", opts, true, true, true) {
		t.Fatal("expected wrong LA plain date 2026-12-22 -> 2026-12-21 to stay refused")
	}

	// Verify pickReorderedMySQLWriteMockWithStop wires mysqlAppZoneOf(ctx).
	m := mkQueryMockForPinProbe("rates-la", "INSERT INTO daily_rates (business_date, rate) VALUES ('2026-12-22', 100)", recAt, models.LifetimeSession)
	liveSQL := "INSERT INTO daily_rates (rate, business_date) VALUES (100, '2026-12-24')"
	liveReq := mkLiveQueryReqForPinProbe(liveSQL)
	db := newClockPinProbeDb(nil, []*models.Mock{m}, now)
	ctx := learn.WithProcZone(context.Background(), learn.ProcZone{Loc: laLoc, Name: "America/Los_Angeles"})
	pick := pickReorderedMySQLWriteMockWithStop(ctx, zap.NewNop(), db, nil, []*models.Mock{m}, func(*models.Mock) bool { return false }, liveSQL, liveReq, false, false, nil)
	if pick.mock == nil || pick.mock.Name != "rates-la" {
		t.Fatalf("expected reordered LA plain-date write under UTC agent to match rates-la, got %v", pick.mock)
	}
}
