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

// TestStrictOpt_RealDefaultExactDifferential compares the shipping strict
// default (ServeExactTest + background lists + filled SetRecordedAll +
// strictMockWindow + separate start-up tier) side by side against the released
// v3.8.9 lenient default (strictMockWindow: true, separate start-up tier, no
// ServeExactTest) across realistic exact hits, changing UUID/time values,
// ordinary business value diffs, lost-statement older recordings, repeated
// READ vs repeated WRITE, JSON key-order & unordered arrays, and outside-test
// polls. Every intentional difference inside a test is accounted for with its
// explicit reason; any unexplained divergence fails the test.
func TestStrictOpt_RealDefaultExactDifferential(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	startupAt := now.Add(-40 * time.Minute)
	recAt := now.Add(-30 * time.Minute)
	winStart, winEnd := recAt.Add(-time.Minute), recAt.Add(time.Minute)
	nextWinStart, nextWinEnd := recAt.Add(5*time.Minute), recAt.Add(7*time.Minute)

	mkQuery := func(name, sqlText string, okRows uint64, at time.Time, lifetime models.Lifetime, filtered bool) *models.Mock {
		m := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    name,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "mocks", "connID": "c1"},
				MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16}, Type: "COM_QUERY"},
					Message: &mysql.QueryPacket{Query: sqlText},
				}}},
				MySQLResponses:   []mysql.Response{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Type: "OK"}, Message: &mysql.OKPacket{AffectedRows: okRows}}}},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
			},
		}
		m.TestModeInfo.Lifetime = lifetime
		m.TestModeInfo.IsFiltered = filtered
		return roundTripMySQLMockYAML(t, m)
	}

	mkLiveQuery := func(sqlText string) (mysql.Request, *wire.DecodeContext) {
		return mysql.Request{PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Query: sqlText},
		}}, &wire.DecodeContext{}
	}

	mkLostExec := func(name string, params []mysql.Parameter, okRows uint64, at time.Time) *models.Mock {
		m := mkMySQLExecMock(name, "", params, okRows, at)
		m.Spec.MySQLRequests[0].SetStoredQuery("")
		return roundTripMySQLMockYAML(t, m)
	}

	const (
		qReadSetting = "SELECT val FROM settings WHERE k = 'tz'"
		qWriteAudit  = "INSERT INTO audit_log(action) VALUES ('ping')"
		qInsertOrder = "INSERT INTO orders(id, created_at, item) VALUES (?, ?, ?)"
		qUpdatePrefs = "UPDATE users SET prefs = ? WHERE id = ?"
		qLostSelect  = "SELECT id FROM legacy_items WHERE code = ?"
		qOutsidePoll = "SELECT heartbeat FROM cluster_state WHERE node = 'n1'"
	)

	buildCorpus := func() (startupMocks, ownMocks, nextTestMocks, allMocks []*models.Mock) {
		// Start-up tier (separate from per-test tier, matching released default).
		sRead := mkQuery("startup-read-tz", qReadSetting, 10, startupAt, models.LifetimeSession, false)
		sWrite := mkQuery("startup-write-audit", qWriteAudit, 11, startupAt.Add(time.Second), models.LifetimeSession, false)
		sPoll1 := mkQuery("startup-poll-1", qOutsidePoll, 101, startupAt.Add(2*time.Second), models.LifetimeSession, false)
		sPoll2 := mkQuery("startup-poll-2", qOutsidePoll, 102, startupAt.Add(3*time.Second), models.LifetimeSession, false)
		sPoll3 := mkQuery("startup-poll-3", qOutsidePoll, 103, startupAt.Add(4*time.Second), models.LifetimeSession, false)
		for _, p := range []*models.Mock{sPoll1, sPoll2, sPoll3} {
			p.TestModeInfo.LifetimeDerived = true
			p.TestModeInfo.Consume = models.ConsumeCursorSaturate
		}
		startupMocks = []*models.Mock{sRead, sWrite, sPoll1, sPoll2, sPoll3}

		// Test T1 own recordings.
		t1Read := mkQuery("t1-read-tz", qReadSetting, 20, recAt, models.LifetimePerTest, true)
		t1Write := mkQuery("t1-write-audit", qWriteAudit, 21, recAt.Add(time.Second), models.LifetimePerTest, true)
		t1OrderDyn := roundTripMySQLMockYAML(t, mkMySQLExecMock("t1-order-dyn", qInsertOrder, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "550e8400-e29b-41d4-a716-446655440000"},
			{Type: uint16(mysql.FieldTypeVarString), Value: recAt.Format("2006-01-02 15:04:05")},
			{Type: uint16(mysql.FieldTypeVarString), Value: "book"},
		}, 30, recAt.Add(2*time.Second)))
		t1OrderBiz := roundTripMySQLMockYAML(t, mkMySQLExecMock("t1-order-biz", qInsertOrder, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "order-fixed-1"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "2026-12-01 10:00:00"},
			{Type: uint16(mysql.FieldTypeVarString), Value: "laptop"},
		}, 31, recAt.Add(3*time.Second)))
		t1PrefsJSON := roundTripMySQLMockYAML(t, mkMySQLExecMock("t1-prefs-json", qUpdatePrefs, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: `{"a":1,"b":2}`},
			{Type: uint16(mysql.FieldTypeLong), Value: int32(5)},
		}, 40, recAt.Add(4*time.Second)))
		t1LostUnique := mkLostExec("t1-lost-unique", []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeVarString), Value: "sku-8"},
		}, 50, recAt.Add(5*time.Second))

		ownMocks = []*models.Mock{t1Read, t1Write, t1OrderDyn, t1OrderBiz, t1PrefsJSON, t1LostUnique}

		// Next test T2 mock (must stay invisible inside T1 under strictMockWindow).
		t2Only := mkQuery("t2-only", "SELECT secret FROM t2_table WHERE id = 99", 99, nextWinStart.Add(time.Second), models.LifetimePerTest, true)
		nextTestMocks = []*models.Mock{t2Only}

		allMocks = append(allMocks, startupMocks...)
		allMocks = append(allMocks, ownMocks...)
		allMocks = append(allMocks, nextTestMocks...)
		return startupMocks, ownMocks, nextTestMocks, allMocks
	}

	setupArm := func(strictDefault bool) *proxy.MockManager {
		startupMocks, ownMocks, _, allMocks := buildCorpus()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		startupNames := make([]string, len(startupMocks))
		for i, sm := range startupMocks {
			startupNames[i] = sm.Name
		}
		if strictDefault {
			mm.ServeExactPool(models.PoolKeyNone, startupNames)
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, mk := range allMocks {
					m := mk
					if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
						return nil
					}
				}
				return nil
			})
		}
		mm.SetMocksWithWindow(ownMocks, startupMocks, models.BaseTime, nextWinEnd)
		mm.SetMocksWithWindow(ownMocks, startupMocks, winStart, winEnd)
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-1", Start: winStart, End: winEnd},
			{TestCase: "tc-2", Start: nextWinStart, End: nextWinEnd},
		})
		if strictDefault {
			mm.ServeExactBackground(models.RecordedWithS12Routing, startupNames, nil)
		}
		return mm
	}

	mmReleased := setupArm(false)
	mmStrict := setupArm(true)

	type step struct {
		name           string
		inTest         bool
		makeReq        func() (mysql.Request, *wire.DecodeContext)
		wantDiffReason string // empty means strict and released must agree on answered/rows
	}

	steps := []step{
		{
			name:   "outside_startup_poll_1",
			inTest: false,
			makeReq: func() (mysql.Request, *wire.DecodeContext) {
				return mkLiveQuery(qOutsidePoll)
			},
		},
		{
			name:   "outside_startup_poll_2",
			inTest: false,
			makeReq: func() (mysql.Request, *wire.DecodeContext) {
				return mkLiveQuery(qOutsidePoll)
			},
		},
		{
			name:   "outside_startup_poll_3",
			inTest: false,
			makeReq: func() (mysql.Request, *wire.DecodeContext) {
				return mkLiveQuery(qOutsidePoll)
			},
		},
		{
			name:   "outside_startup_poll_4_repeats_latest",
			inTest: false,
			makeReq: func() (mysql.Request, *wire.DecodeContext) {
				return mkLiveQuery(qOutsidePoll)
			},
			wantDiffReason: "OutsideTestPool: repeats latest startup poll answer (103) instead of wrapping to first (101)",
		},
		{
			name:   "in_test_read_first_own",
			inTest: true,
			makeReq: func() (mysql.Request, *wire.DecodeContext) {
				return mkLiveQuery(qReadSetting)
			},
		},
		{
			name:   "in_test_read_repeat_answered_by_startup_S6",
			inTest: true,
			makeReq: func() (mysql.Request, *wire.DecodeContext) {
				return mkLiveQuery(qReadSetting)
			},
			wantDiffReason: "own-repeat read: repeated plain SELECT inside a test replays the test's own last recording (20) before falling back to startup boot (10)",
		},
		{
			name:   "in_test_write_first_own",
			inTest: true,
			makeReq: func() (mysql.Request, *wire.DecodeContext) {
				return mkLiveQuery(qWriteAudit)
			},
		},
		{
			name:   "in_test_write_repeat_refused_S6",
			inTest: true,
			makeReq: func() (mysql.Request, *wire.DecodeContext) {
				return mkLiveQuery(qWriteAudit)
			},
			wantDiffReason: "S6: repeated WRITE past own recording is refused under strict default (released served startup write copy)",
		},
		{
			name:   "in_test_dynamic_uuid_and_timestamp_excused_S20",
			inTest: true,
			makeReq: func() (mysql.Request, *wire.DecodeContext) {
				return mkMySQLExecLive(1, qInsertOrder, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"},
					{Type: uint16(mysql.FieldTypeVarString), Value: now.Format("2006-01-02 15:04:05")},
					{Type: uint16(mysql.FieldTypeVarString), Value: "book"},
				})
			},
		},
		{
			name:   "in_test_business_value_diff_refused_S20",
			inTest: true,
			makeReq: func() (mysql.Request, *wire.DecodeContext) {
				return mkMySQLExecLive(1, qInsertOrder, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: "order-fixed-1"},
					{Type: uint16(mysql.FieldTypeVarString), Value: "2026-12-01 10:00:00"},
					{Type: uint16(mysql.FieldTypeVarString), Value: "phone"},
				})
			},
			wantDiffReason: "S20/bar(b): real business parameter change ('laptop' -> 'phone') is refused under strict default (released served by FIFO)",
		},
		{
			name:   "in_test_json_key_order_unique_fit_S5",
			inTest: true,
			makeReq: func() (mysql.Request, *wire.DecodeContext) {
				return mkMySQLExecLive(2, qUpdatePrefs, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: `{"b":2,"a":1}`},
					{Type: uint16(mysql.FieldTypeLong), Value: int32(5)},
				})
			},
		},
		{
			name:   "in_test_lost_statement_unique_served_S7",
			inTest: true,
			makeReq: func() (mysql.Request, *wire.DecodeContext) {
				return mkMySQLExecLive(3, qLostSelect, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeVarString), Value: "sku-8"},
				})
			},
		},
	}

	inTestOpen := false
	_, ownForStrict, _, _ := buildCorpus()
	diffs := 0
	for _, st := range steps {
		if st.inTest && !inTestOpen {
			mmStrict.ServeExactTest("tc-1", ownForStrict)
			inTestOpen = true
		}
		reqR, dctxR := st.makeReq()
		respR, okR, _, errR := replayer.MatchForTest(context.Background(), zap.NewNop(), reqR, mmReleased, dctxR)
		if errR != nil {
			t.Fatalf("%s released err: %v", st.name, errR)
		}
		reqS, dctxS := st.makeReq()
		respS, okS, missS, errS := replayer.MatchForTest(context.Background(), zap.NewNop(), reqS, mmStrict, dctxS)
		if errS != nil {
			t.Fatalf("%s strict err: %v", st.name, errS)
		}

		rowsOf := func(r *mysql.Response, ok bool) string {
			if !ok || r == nil {
				return "MISS"
			}
			if pkt, _ := r.Message.(*mysql.OKPacket); pkt != nil {
				return fmt.Sprintf("OK(%d)", pkt.AffectedRows)
			}
			return "OK"
		}
		gotR, gotS := rowsOf(respR, okR), rowsOf(respS, okS)
		if gotR == gotS {
			if st.wantDiffReason != "" {
				t.Fatalf("%s: expected intentional strict diff (%s), but both arms returned %s", st.name, st.wantDiffReason, gotS)
			}
			continue
		}
		if st.wantDiffReason == "" {
			t.Fatalf("%s: UNEXPLAINED diff vs released v3.8.9 default: released=%s strict=%s miss=%s", st.name, gotR, gotS, missS)
		}
		diffs++
		t.Logf("EXPLAINED_DIFF step=%s released=%s strict=%s reason=%s", st.name, gotR, gotS, st.wantDiffReason)
	}
	if diffs != 4 {
		t.Fatalf("expected exactly 4 explained strict diffs (OutsideTestPool latest-repeat + own-repeat read before startup + repeated WRITE + business value diff), got %d", diffs)
	}
}
