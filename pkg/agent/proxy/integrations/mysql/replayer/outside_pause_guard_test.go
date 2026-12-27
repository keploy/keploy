package replayer_test

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func mkPauseExecMock(
	name, sqlText string,
	params []mysql.Parameter,
	lastID uint64,
	seqID byte,
	statusFlags uint16,
	ts time.Time,
	noise []string,
) *models.Mock {
	req := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 32, SequenceID: 0}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status:            0x17,
				StatementID:       1,
				IterationCount:    1,
				NewParamsBindFlag: 1,
				ParameterCount:    len(params),
				Parameters:        params,
			},
		},
	}
	req.SetStoredQuery(sqlText)
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.MySQL,
		Noise:   noise,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":     "config",
				"database": "shop",
			},
			MySQLRequests: []mysql.Request{req},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{
						Header: &mysql.Header{PayloadLength: 7, SequenceID: seqID},
						Type:   "OK",
					},
					Message: &mysql.OKPacket{
						AffectedRows: 1,
						LastInsertID: lastID,
						StatusFlags:  statusFlags,
					},
				},
			}},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
	}
}

func mkPauseQueryMock(
	name, sqlText string,
	lastID uint64,
	seqID byte,
	statusFlags uint16,
	ts time.Time,
	noise []string,
) *models.Mock {
	m := mkAutoLearnQueryMock(name, sqlText, 1, ts)
	m.Noise = noise
	m.Spec.Metadata["database"] = "shop"
	m.TestModeInfo.Lifetime = models.LifetimeSession
	if m.Spec.MySQLResponses[0].Header.Header == nil {
		m.Spec.MySQLResponses[0].Header.Header = &mysql.Header{PayloadLength: 7}
	}
	m.Spec.MySQLResponses[0].Header.Header.SequenceID = seqID
	okP := m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket)
	okP.LastInsertID = lastID
	okP.StatusFlags = statusFlags
	return m
}

func mkPauseExecLive(sqlText string, params []mysql.Parameter) (mysql.Request, *wire.DecodeContext) {
	return mkGapPreparedWriteLive(sqlText, params)
}

func mkPauseQueryLive(sqlText string) (mysql.Request, *wire.DecodeContext) {
	req, dc := mkAutoLearnQueryLive(sqlText)
	dc.Database = "shop"
	return req, dc
}

func setupPauseManager(
	t *testing.T,
	exact bool,
	base time.Time,
	outsideMocks []*models.Mock,
) (*proxy.MockManager, *models.Mock, *models.Mock) {
	t.Helper()
	if exact {
		t.Setenv(provenswitch.Env, "1")
	} else {
		t.Setenv(provenswitch.Env, "")
	}
	t1 := mkAutoLearnQueryMock("t1-read", "SELECT 1", 1, base.Add(10*time.Second))
	t1.Spec.Metadata["database"] = "shop"
	t1.TestModeInfo.Lifetime = models.LifetimePerTest

	t2 := mkAutoLearnQueryMock("t2-read", "SELECT 2", 1, base.Add(30*time.Second))
	t2.Spec.Metadata["database"] = "shop"
	t2.TestModeInfo.Lifetime = models.LifetimePerTest

	all := make([]*models.Mock, 0, len(outsideMocks)+2)
	all = append(all, outsideMocks...)
	all = append(all, t1, t2)

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(exact)
	mm.SetMocksWithWindow(nil, all, models.BaseTime, base.Add(time.Hour))
	// Windows: T1 = [8s, 12s], T2 = [28s, 32s]
	// Pause 0 (app start): < 8s
	// Pause 1 (after T1):  (12s, 28s)
	// Pause 2 (after T2):  > 32s
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "T1", Start: base.Add(8 * time.Second), End: base.Add(12 * time.Second)},
		{TestCase: "T2", Start: base.Add(28 * time.Second), End: base.Add(32 * time.Second)},
	})
	poolNames := make([]string, 0, len(outsideMocks))
	for _, m := range outsideMocks {
		poolNames = append(poolNames, m.Name)
	}
	if exact {
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
	}
	return mm, t1, t2
}

func advanceToPause1(mm *proxy.MockManager, exact bool, t1 *models.Mock, outsideMocks []*models.Mock, base time.Time) {
	if exact {
		mm.ServeExactTest("T1", []*models.Mock{t1})
		mm.ReleaseExactTest("T1", base.Add(12*time.Second))
		names := make([]string, 0, len(outsideMocks))
		for _, m := range outsideMocks {
			names = append(names, m.Name)
		}
		mm.ServeExactPoolWithTrailing("p1", names, nil, nil)
		return
	}
	mm.SetMocksWithWindow(nil, []*models.Mock{t1}, base.Add(8*time.Second), base.Add(12*time.Second))
	mm.CloseActiveTestWindow()
}

func openTest2(mm *proxy.MockManager, exact bool, t2 *models.Mock, base time.Time) {
	if exact {
		mm.ServeExactTest("T2", []*models.Mock{t2})
		return
	}
	mm.SetMocksWithWindow(nil, []*models.Mock{t2}, base.Add(28*time.Second), base.Add(32*time.Second))
}

func advanceToPause2(mm *proxy.MockManager, exact bool, t2 *models.Mock, outsideMocks []*models.Mock, base time.Time) {
	if exact {
		mm.ServeExactTest("T2", []*models.Mock{t2})
		mm.ReleaseExactTest("T2", base.Add(32*time.Second))
		names := make([]string, 0, len(outsideMocks))
		for _, m := range outsideMocks {
			names = append(names, m.Name)
		}
		mm.ServeExactPoolWithTrailing("p2", names, nil, nil)
		return
	}
	mm.SetMocksWithWindow(nil, []*models.Mock{t2}, base.Add(28*time.Second), base.Add(32*time.Second))
	mm.CloseActiveTestWindow()
}

func okLastIDOf(resp *mysql.Response) uint64 {
	if resp == nil {
		return 0
	}
	if okP, _ := resp.Message.(*mysql.OKPacket); okP != nil {
		return okP.LastInsertID
	}
	return 0
}

// TestMySQL_OutsidePauseGuard_FourChangedForms verifies that changed outside-
// of-test MySQL calls (new UUID/number, time-only, marked field, list order)
// obey the unified present-pause rule for both text COM_QUERY and prepared
// COM_STMT_EXECUTE, never stealing another pause's recording or reusing a used
// data-bearing recording, while no-data heartbeats with fresh per-response wire
// receipts continue answering N+1.
func TestMySQL_OutsidePauseGuard_FourChangedForms(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	t.Run("uuid_and_number_start_pause0_never_steals_pause1_and_4th_refused", func(t *testing.T) {
		for _, isText := range []bool{false, true} {
			proto := "prepared"
			if isText {
				proto = "text"
			}
			t.Run(proto, func(t *testing.T) {
				const prepSQL = "INSERT INTO v_more_uuids (worker, uid) VALUES (?, ?)"
				mkRec := func(name, uid string, lastID uint64, ts time.Time) *models.Mock {
					if isText {
						return mkPauseQueryMock(name, fmt.Sprintf("INSERT INTO v_more_uuids (worker, uid) VALUES ('mailer', '%s')", uid), lastID, 1, 2, ts, nil)
					}
					return mkPauseExecMock(name, prepSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
						{Type: uint16(mysql.FieldTypeString), Value: uid},
					}, lastID, 1, 2, ts, nil)
				}
				mkLive := func(uid string) (mysql.Request, *wire.DecodeContext) {
					if isText {
						return mkPauseQueryLive(fmt.Sprintf("INSERT INTO v_more_uuids (worker, uid) VALUES ('mailer', '%s')", uid))
					}
					return mkPauseExecLive(prepSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
						{Type: uint16(mysql.FieldTypeString), Value: uid},
					})
				}

				// Recordings ONLY in pause 1 (101..103) and pause 2 (201..203); NONE in pause 0 (start).
				p1a := mkRec("p1-1", "11111111-1111-4111-8111-111111111101", 101, base.Add(15*time.Second))
				p1b := mkRec("p1-2", "11111111-1111-4111-8111-111111111102", 102, base.Add(16*time.Second))
				p1c := mkRec("p1-3", "11111111-1111-4111-8111-111111111103", 103, base.Add(17*time.Second))
				p2a := mkRec("p2-1", "22222222-2222-4222-8222-222222222201", 201, base.Add(35*time.Second))
				p2b := mkRec("p2-2", "22222222-2222-4222-8222-222222222202", 202, base.Add(36*time.Second))
				p2c := mkRec("p2-3", "22222222-2222-4222-8222-222222222203", 203, base.Add(37*time.Second))
				mocks := []*models.Mock{p1a, p1b, p1c, p2a, p2b, p2c}

				mm, t1, t2 := setupPauseManager(t, true, base, mocks)

				// App start (pause 0): MUST refuse (never steal pause 1's 101!).
				req0, dc0 := mkLive("aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaa00")
				if resp0, ok0, _, err0 := replayer.MatchForTest(ctx, zap.NewNop(), req0, mm, dc0); err0 != nil || ok0 {
					t.Fatalf("app start (pause 0) must refuse rather than steal pause 1, got ok=%v id=%d err=%v", ok0, okLastIDOf(resp0), err0)
				}

				// Pause 1: 3 calls get 101, 102, 103 in order; 4th MUST be refused.
				advanceToPause1(mm, true, t1, mocks, base)
				for i, wantID := range []uint64{101, 102, 103} {
					req, dc := mkLive(fmt.Sprintf("bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbb%02d", i+1))
					resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					if err != nil || !ok || okLastIDOf(resp) != wantID {
						t.Fatalf("pause 1 call %d: want id=%d, got ok=%v id=%d err=%v miss=%s", i+1, wantID, ok, okLastIDOf(resp), err, miss)
					}
				}
				reqExtra, dcExtra := mkLive("bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbb99")
				if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqExtra, mm, dcExtra); err != nil || ok {
					t.Fatalf("pause 1 4th call must be refused (no pause 2 steal, no reuse), got ok=%v id=%d err=%v", ok, okLastIDOf(resp), err)
				}

				// Pause 2: all 3 of pause 2 (201..203) remain untouched and serve in order; 4th refused.
				advanceToPause2(mm, true, t2, mocks, base)
				for i, wantID := range []uint64{201, 202, 203} {
					req, dc := mkLive(fmt.Sprintf("cccccccc-cccc-4ccc-8ccc-cccccccccc%02d", i+1))
					resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					if err != nil || !ok || okLastIDOf(resp) != wantID {
						t.Fatalf("pause 2 call %d: want id=%d, got ok=%v id=%d err=%v miss=%s", i+1, wantID, ok, okLastIDOf(resp), err, miss)
					}
				}
				reqExtra2, dcExtra2 := mkLive("cccccccc-cccc-4ccc-8ccc-cccccccccc99")
				if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqExtra2, mm, dcExtra2); err != nil || ok {
					t.Fatalf("pause 2 4th call must be refused, got ok=%v id=%d err=%v", ok, okLastIDOf(resp), err)
				}
			})
		}
	})

	t.Run("time_only_data_bearing_vs_heartbeat_with_fresh_receipts", func(t *testing.T) {
		const prepSQL = "INSERT INTO v_more_beat (worker, ts) VALUES (?, ?)"
		liveNow := time.Now().UTC().Truncate(time.Second)
		recBase := liveNow.Add(-24 * time.Hour)
		fmtTS := func(ts time.Time) string { return ts.Format("2006-01-02 15:04:05") }
		// Data-bearing: LastInsertID = 101..103 in pause 1, 201..203 in pause 2.
		p1a := mkPauseExecMock("beat-p1-1", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
			{Type: uint16(mysql.FieldTypeString), Value: fmtTS(recBase.Add(15 * time.Second))},
		}, 101, 1, 2, recBase.Add(15*time.Second), nil)
		p1b := mkPauseExecMock("beat-p1-2", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
			{Type: uint16(mysql.FieldTypeString), Value: fmtTS(recBase.Add(16 * time.Second))},
		}, 102, 2, 2, recBase.Add(16*time.Second), nil)
		p1c := mkPauseExecMock("beat-p1-3", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
			{Type: uint16(mysql.FieldTypeString), Value: fmtTS(recBase.Add(17 * time.Second))},
		}, 103, 3, 2, recBase.Add(17*time.Second), nil)
		p2a := mkPauseExecMock("beat-p2-1", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
			{Type: uint16(mysql.FieldTypeString), Value: fmtTS(recBase.Add(35 * time.Second))},
		}, 201, 4, 2, recBase.Add(35*time.Second), nil)
		p2b := mkPauseExecMock("beat-p2-2", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
			{Type: uint16(mysql.FieldTypeString), Value: fmtTS(recBase.Add(36 * time.Second))},
		}, 202, 5, 2, recBase.Add(36*time.Second), nil)
		mocks := []*models.Mock{p1a, p1b, p1c, p2a, p2b}

		mm, t1, t2 := setupPauseManager(t, true, recBase, mocks)
		advanceToPause1(mm, true, t1, mocks, recBase)

		// Serve 2 of 3 in pause 1, then open T2 (not held!) while pause 1's 3rd and 4th calls arrive.
		for i, wantID := range []uint64{101, 102} {
			req, dc := mkPauseExecLive(prepSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
				{Type: uint16(mysql.FieldTypeString), Value: fmtTS(liveNow.Add(time.Duration(15+i) * time.Second))},
			})
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			if err != nil || !ok || okLastIDOf(resp) != wantID {
				t.Fatalf("pause 1 call %d: want id=%d, got ok=%v id=%d err=%v miss=%s", i+1, wantID, ok, okLastIDOf(resp), err, miss)
			}
		}
		openTest2(mm, true, t2, recBase)
		// 3rd call (late pause 1 arriving inside open T2) gets 103.
		req3, dc3 := mkPauseExecLive(prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
			{Type: uint16(mysql.FieldTypeString), Value: fmtTS(liveNow.Add(17 * time.Second))},
		})
		if resp3, ok3, miss3, err3 := replayer.MatchForTest(ctx, zap.NewNop(), req3, mm, dc3); err3 != nil || !ok3 || okLastIDOf(resp3) != 103 {
			t.Fatalf("late pause 1 call 3 in open T2: want id=103, got ok=%v id=%d err=%v miss=%s", ok3, okLastIDOf(resp3), err3, miss3)
		}
		// 4th call (extra pause 1 arriving inside open T2) MUST be refused (never steal pause 2's 201 or reuse 101..103!).
		req4, dc4 := mkPauseExecLive(prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
			{Type: uint16(mysql.FieldTypeString), Value: fmtTS(liveNow.Add(18 * time.Second))},
		})
		if resp4, ok4, _, err4 := replayer.MatchForTest(ctx, zap.NewNop(), req4, mm, dc4); err4 != nil || ok4 {
			t.Fatalf("extra pause 1 call 4 in open T2 must be refused, got ok=%v id=%d err=%v", ok4, okLastIDOf(resp4), err4)
		}

		// No-data heartbeat: LastInsertID==0 with a FRESH wire SequenceID & StatusFlags on every recording!
		const hbSQL = "INSERT INTO v_more_beatok (worker, ts) VALUES (?, ?)"
		hb1 := mkPauseExecMock("hb-p1-1", hbSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "mailer-alpha"},
			{Type: uint16(mysql.FieldTypeString), Value: fmtTS(recBase.Add(15 * time.Second))},
		}, 0, 1, 0x0002, recBase.Add(15*time.Second), nil)
		hb2 := mkPauseExecMock("hb-p1-2", hbSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "mailer-alpha"},
			{Type: uint16(mysql.FieldTypeString), Value: fmtTS(recBase.Add(16 * time.Second))},
		}, 0, 2, 0x0003, recBase.Add(16*time.Second), nil)
		hb3 := mkPauseExecMock("hb-p1-3", hbSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "mailer-alpha"},
			{Type: uint16(mysql.FieldTypeString), Value: fmtTS(recBase.Add(17 * time.Second))},
		}, 0, 3, 0x0022, recBase.Add(17*time.Second), nil)
		hbMocks := []*models.Mock{hb1, hb2, hb3}
		mmHB, t1HB, _ := setupPauseManager(t, true, recBase, hbMocks)
		advanceToPause1(mmHB, true, t1HB, hbMocks, recBase)
		for i := 1; i <= 5; i++ {
			req, dc := mkPauseExecLive(hbSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "mailer-alpha"},
				{Type: uint16(mysql.FieldTypeString), Value: fmtTS(liveNow.Add(time.Duration(14+i) * time.Second))},
			})
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mmHB, dc)
			if err != nil || !ok || resp == nil {
				t.Fatalf("no-data heartbeat call %d (with fresh wire receipt per recording) must answer, got ok=%v err=%v miss=%s", i, ok, err, miss)
			}
		}
	})

	t.Run("marked_field_value_regex_present_pause_only_no_steal_no_reuse", func(t *testing.T) {
		const prepSQL = "INSERT INTO v_more_noted (worker, trace) VALUES (?, ?)"
		noise := []string{"^nz-[a-z]+$"}
		p1a := mkPauseExecMock("noted-p1-1", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
			{Type: uint16(mysql.FieldTypeString), Value: "nz-aaaaaaaaaaaa"},
		}, 101, 1, 2, base.Add(15*time.Second), noise)
		p1b := mkPauseExecMock("noted-p1-2", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
			{Type: uint16(mysql.FieldTypeString), Value: "nz-bbbbbbbbbbbb"},
		}, 102, 2, 2, base.Add(16*time.Second), noise)
		p1c := mkPauseExecMock("noted-p1-3", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
			{Type: uint16(mysql.FieldTypeString), Value: "nz-cccccccccccc"},
		}, 103, 3, 2, base.Add(17*time.Second), noise)
		p2a := mkPauseExecMock("noted-p2-1", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
			{Type: uint16(mysql.FieldTypeString), Value: "nz-dddddddddddd"},
		}, 201, 4, 2, base.Add(35*time.Second), noise)
		p2b := mkPauseExecMock("noted-p2-2", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
			{Type: uint16(mysql.FieldTypeString), Value: "nz-eeeeeeeeeeee"},
		}, 202, 5, 2, base.Add(36*time.Second), noise)
		mocks := []*models.Mock{p1a, p1b, p1c, p2a, p2b}

		mm, t1, t2 := setupPauseManager(t, true, base, mocks)
		advanceToPause1(mm, true, t1, mocks, base)
		for i, wantID := range []uint64{101, 102, 103} {
			req, dc := mkPauseExecLive(prepSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
				{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("nz-livecall%c%c%c%c", 'a'+i, 'a'+i, 'a'+i, 'a'+i)},
			})
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			if err != nil || !ok || okLastIDOf(resp) != wantID {
				t.Fatalf("marked pause 1 call %d: want id=%d, got ok=%v id=%d err=%v miss=%s", i+1, wantID, ok, okLastIDOf(resp), err, miss)
			}
		}
		// 4th marked call in pause 1 MUST be refused (no pause 2 steal, no reuse).
		req4, dc4 := mkPauseExecLive(prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
			{Type: uint16(mysql.FieldTypeString), Value: "nz-extralivezzz"},
		})
		if resp4, ok4, _, err4 := replayer.MatchForTest(ctx, zap.NewNop(), req4, mm, dc4); err4 != nil || ok4 {
			t.Fatalf("marked pause 1 4th call must be refused, got ok=%v id=%d err=%v", ok4, okLastIDOf(resp4), err4)
		}

		// Pause 2 gets 201, 202 and refuses 3rd.
		advanceToPause2(mm, true, t2, mocks, base)
		for i, wantID := range []uint64{201, 202} {
			req, dc := mkPauseExecLive(prepSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
				{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("nz-p2call%c%c%c%c%c%c", 'k'+i, 'k'+i, 'k'+i, 'k'+i, 'k'+i, 'k'+i)},
			})
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			if err != nil || !ok || okLastIDOf(resp) != wantID {
				t.Fatalf("marked pause 2 call %d: want id=%d, got ok=%v id=%d err=%v miss=%s", i+1, wantID, ok, okLastIDOf(resp), err, miss)
			}
		}
		reqP2Extra, dcP2Extra := mkPauseExecLive(prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
			{Type: uint16(mysql.FieldTypeString), Value: "nz-p2extraaaaaa"},
		})
		if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqP2Extra, mm, dcP2Extra); err != nil || ok {
			t.Fatalf("marked pause 2 3rd call must be refused, got ok=%v id=%d err=%v", ok, okLastIDOf(resp), err)
		}
	})

	t.Run("list_order_json_array_present_pause_only_no_steal_no_reuse", func(t *testing.T) {
		const prepSQL = "INSERT INTO v_more_list (worker, tags) VALUES (?, ?)"
		p1a := mkPauseExecMock("list-p1-1", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
			{Type: uint16(mysql.FieldTypeString), Value: `["mail","push","sms"]`},
		}, 101, 1, 2, base.Add(15*time.Second), nil)
		p1b := mkPauseExecMock("list-p1-2", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
			{Type: uint16(mysql.FieldTypeString), Value: `["mail","push","sms"]`},
		}, 102, 2, 2, base.Add(16*time.Second), nil)
		p1c := mkPauseExecMock("list-p1-3", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
			{Type: uint16(mysql.FieldTypeString), Value: `["mail","push","sms"]`},
		}, 103, 3, 2, base.Add(17*time.Second), nil)
		p2a := mkPauseExecMock("list-p2-1", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
			{Type: uint16(mysql.FieldTypeString), Value: `["mail","push","sms"]`},
		}, 201, 4, 2, base.Add(35*time.Second), nil)
		p2b := mkPauseExecMock("list-p2-2", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
			{Type: uint16(mysql.FieldTypeString), Value: `["mail","push","sms"]`},
		}, 202, 5, 2, base.Add(36*time.Second), nil)
		mocks := []*models.Mock{p1a, p1b, p1c, p2a, p2b}

		mm, t1, t2 := setupPauseManager(t, true, base, mocks)
		advanceToPause1(mm, true, t1, mocks, base)
		liveReq, liveDC := mkPauseExecLive(prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
			{Type: uint16(mysql.FieldTypeString), Value: `["sms","mail","push"]`},
		})
		for i, wantID := range []uint64{101, 102, 103} {
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveReq, mm, liveDC)
			if err != nil || !ok || okLastIDOf(resp) != wantID {
				t.Fatalf("list pause 1 call %d: want id=%d, got ok=%v id=%d err=%v miss=%s", i+1, wantID, ok, okLastIDOf(resp), err, miss)
			}
		}
		if resp4, ok4, _, err4 := replayer.MatchForTest(ctx, zap.NewNop(), liveReq, mm, liveDC); err4 != nil || ok4 {
			t.Fatalf("list pause 1 4th call must be refused, got ok=%v id=%d err=%v", ok4, okLastIDOf(resp4), err4)
		}

		// Pause 2 gets 201, 202 and refuses 3rd.
		advanceToPause2(mm, true, t2, mocks, base)
		for i, wantID := range []uint64{201, 202} {
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveReq, mm, liveDC)
			if err != nil || !ok || okLastIDOf(resp) != wantID {
				t.Fatalf("list pause 2 call %d: want id=%d, got ok=%v id=%d err=%v miss=%s", i+1, wantID, ok, okLastIDOf(resp), err, miss)
			}
		}
		if resp3, ok3, _, err3 := replayer.MatchForTest(ctx, zap.NewNop(), liveReq, mm, liveDC); err3 != nil || ok3 {
			t.Fatalf("list pause 2 3rd call must be refused, got ok=%v id=%d err=%v", ok3, okLastIDOf(resp3), err3)
		}
	})
}

// TestMySQL_OutsidePauseGuard_ConcurrentRaceAndTwoSetsSameNames verifies:
//   - Concurrent equal-shaped changed calls at the exact same moment never
//     receive the same recording and never steal from a later pause (-race).
//   - Restaging a second test set with identical mock names ("mock-1".."mock-6")
//     empties all claimed/used/ticked maps so Set 2 serves cleanly.
func TestMySQL_OutsidePauseGuard_ConcurrentRaceAndTwoSetsSameNames(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	const prepSQL = "INSERT INTO v_more_uuids (worker, uid) VALUES (?, ?)"

	t.Run("concurrent_equal_shaped_calls_no_duplicate_no_later_pause_steal", func(t *testing.T) {
		p1a := mkPauseExecMock("mock-1", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
			{Type: uint16(mysql.FieldTypeString), Value: "11111111-1111-4111-8111-111111111101"},
		}, 101, 1, 2, base.Add(15*time.Second), nil)
		p1b := mkPauseExecMock("mock-2", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
			{Type: uint16(mysql.FieldTypeString), Value: "11111111-1111-4111-8111-111111111102"},
		}, 102, 2, 2, base.Add(16*time.Second), nil)
		p1c := mkPauseExecMock("mock-3", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
			{Type: uint16(mysql.FieldTypeString), Value: "11111111-1111-4111-8111-111111111103"},
		}, 103, 3, 2, base.Add(17*time.Second), nil)
		p2a := mkPauseExecMock("mock-4", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
			{Type: uint16(mysql.FieldTypeString), Value: "22222222-2222-4222-8222-222222222201"},
		}, 201, 4, 2, base.Add(35*time.Second), nil)
		p2b := mkPauseExecMock("mock-5", prepSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
			{Type: uint16(mysql.FieldTypeString), Value: "22222222-2222-4222-8222-222222222202"},
		}, 202, 5, 2, base.Add(36*time.Second), nil)
		mocks := []*models.Mock{p1a, p1b, p1c, p2a, p2b}

		mm, t1, _ := setupPauseManager(t, true, base, mocks)
		advanceToPause1(mm, true, t1, mocks, base)

		const workers = 8
		start := make(chan struct{})
		var wg sync.WaitGroup
		var mu sync.Mutex
		var gotIDs []uint64
		refused := 0
		wg.Add(workers)
		for g := 0; g < workers; g++ {
			go func(idx int) {
				defer wg.Done()
				req, dc := mkPauseExecLive(prepSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
					{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("dddddddd-dddd-4ddd-8ddd-dddddddddd%02d", idx+1)},
				})
				<-start
				resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					t.Errorf("worker %d err: %v", idx, err)
					return
				}
				if !ok {
					refused++
					return
				}
				gotIDs = append(gotIDs, okLastIDOf(resp))
			}(g)
		}
		close(start)
		wg.Wait()

		sort.Slice(gotIDs, func(i, j int) bool { return gotIDs[i] < gotIDs[j] })
		if len(gotIDs) != 3 || gotIDs[0] != 101 || gotIDs[1] != 102 || gotIDs[2] != 103 || refused != workers-3 {
			t.Fatalf("concurrent pause 1: want exact IDs [101 102 103] and refused=%d, got ids=%v refused=%d", workers-3, gotIDs, refused)
		}
	})

	t.Run("two_sets_same_mock_names_reset_claimed_and_ticked_maps", func(t *testing.T) {
		t.Setenv(provenswitch.Env, "1")
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)

		runSet := func(setNum int, idBase uint64) {
			mm.ResetForReplaySession()
			mm.ArmSetFence()
			p1a := mkPauseExecMock("mock-1", prepSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
				{Type: uint16(mysql.FieldTypeString), Value: "11111111-1111-4111-8111-111111111101"},
			}, idBase+1, 1, 2, base.Add(15*time.Second), nil)
			p1b := mkPauseExecMock("mock-2", prepSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
				{Type: uint16(mysql.FieldTypeString), Value: "11111111-1111-4111-8111-111111111102"},
			}, idBase+2, 2, 2, base.Add(16*time.Second), nil)
			p2a := mkPauseExecMock("mock-5", prepSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
				{Type: uint16(mysql.FieldTypeString), Value: "22222222-2222-4222-8222-222222222201"},
			}, idBase+101, 3, 2, base.Add(35*time.Second), nil)
			t1 := mkAutoLearnQueryMock("t1-read", "SELECT 1", 1, base.Add(10*time.Second))
			t1.Spec.Metadata["database"] = "shop"
			t1.TestModeInfo.Lifetime = models.LifetimePerTest
			t2 := mkAutoLearnQueryMock("t2-read", "SELECT 2", 1, base.Add(30*time.Second))
			t2.Spec.Metadata["database"] = "shop"
			t2.TestModeInfo.Lifetime = models.LifetimePerTest

			mocks := []*models.Mock{p1a, p1b, p2a}
			mm.SetMocksWithWindow(nil, []*models.Mock{p1a, p1b, p2a, t1, t2}, models.BaseTime, base.Add(time.Hour))
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "T1", Start: base.Add(8 * time.Second), End: base.Add(12 * time.Second)},
				{TestCase: "T2", Start: base.Add(28 * time.Second), End: base.Add(32 * time.Second)},
			})
			mm.ServeExactPool(models.PoolKeyNone, []string{"mock-1", "mock-2", "mock-5"})

			// Pause 1: serve 1 of 2 (leave mock-2 unused), then move to Pause 2
			// so Rule 3 ticks off mock-2, then serve mock-5 in Pause 2.
			advanceToPause1(mm, true, t1, mocks, base)
			req1, dc1 := mkPauseExecLive(prepSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
				{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("eeeeeeee-eeee-4eee-8eee-eeeeeeeeee%02d", setNum*10+1)},
			})
			if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req1, mm, dc1); err != nil || !ok || okLastIDOf(resp) != idBase+1 {
				t.Fatalf("set %d pause 1 call 1: want id=%d, got ok=%v id=%d err=%v miss=%s", setNum, idBase+1, ok, okLastIDOf(resp), err, miss)
			}

			advanceToPause2(mm, true, t2, mocks, base)
			// 1st changed call in Pause 2 must be refused and tick off pause 1 leftover mock-2.
			reqTick, dcTick := mkPauseExecLive(prepSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
				{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("eeeeeeee-eeee-4eee-8eee-eeeeeeeeee%02d", setNum*10+2)},
			})
			if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqTick, mm, dcTick); err != nil || ok {
				t.Fatalf("set %d pause 2 call 1 (leftover mock-2 in pause 1) must be refused, got ok=%v id=%d err=%v", setNum, ok, okLastIDOf(resp), err)
			}
			// 2nd changed call in Pause 2 gets mock-5 (idBase+101).
			reqP2, dcP2 := mkPauseExecLive(prepSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
				{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("eeeeeeee-eeee-4eee-8eee-eeeeeeeeee%02d", setNum*10+3)},
			})
			if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqP2, mm, dcP2); err != nil || !ok || okLastIDOf(resp) != idBase+101 {
				t.Fatalf("set %d pause 2 call 2: want mock-5 id=%d, got ok=%v id=%d err=%v miss=%s", setNum, idBase+101, ok, okLastIDOf(resp), err, miss)
			}
		}

		runSet(1, 100)
		runSet(2, 500)
	})
}

func TestMySQL_OutsidePauseGuard_NotHeldAndAppStartGuards(t *testing.T) {
	ctx := context.Background()
	liveNow := time.Now().UTC().Truncate(time.Microsecond)
	recBase := liveNow.Add(-2 * time.Minute)

	t.Run("not_held_open_test_beat_beatok_oneok_list_with_background_scope", func(t *testing.T) {
		const beatSQL = "INSERT INTO v_more_beat(worker, ts) VALUES (?, ?)"
		const beatOKSQL = "INSERT INTO v_more_beatok(worker, ts) VALUES (?, ?)"
		const oneOKSQL = "INSERT INTO v_more_oneok(worker, ts) VALUES (?, ?)"
		const listSQL = "INSERT INTO v_more_list(worker, tags) VALUES (?, ?)"

		var all []*models.Mock
		var bgNames []string
		add := func(m *models.Mock) {
			all = append(all, m)
			bgNames = append(bgNames, m.Name)
		}

		// Pause 1..5 (40 beat mocks >= mysqlOwnTestIndexMinMocks=32) so the
		// own-test index threshold is exercised and proven never to steal
		// worker-scope pause mocks when T2 is open.
		for p := 1; p <= 5; p++ {
			tsBase := recBase.Add(time.Duration(p*20-5) * time.Second)
			worker := fmt.Sprintf("mailer-%d", p)
			for j := 1; j <= 8; j++ {
				ts := tsBase.Add(time.Duration(j) * 100 * time.Millisecond)
				tsStr := ts.Format("2006-01-02 15:04:05.000000")
				add(mkPauseExecMock(fmt.Sprintf("beat-p%d-%d", p, j), beatSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
					{Type: uint16(mysql.FieldTypeString), Value: tsStr},
				}, uint64(p*100+j), byte(j), 2, ts, nil))
				if j <= 2 {
					add(mkPauseExecMock(fmt.Sprintf("beatok-p%d-%d", p, j), beatOKSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: worker},
						{Type: uint16(mysql.FieldTypeString), Value: tsStr},
					}, 0, byte(j), 2, ts, nil))
					add(mkPauseExecMock(fmt.Sprintf("list-p%d-%d", p, j), listSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
						{Type: uint16(mysql.FieldTypeString), Value: `["mail","push","sms"]`},
					}, uint64(p*200+j), byte(j), 2, ts, nil))
				}
			}
			tsOne := tsBase.Add(900 * time.Millisecond)
			add(mkPauseExecMock(fmt.Sprintf("oneok-p%d", p), oneOKSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: worker},
				{Type: uint16(mysql.FieldTypeString), Value: tsOne.Format("2006-01-02 15:04:05.000000")},
			}, 0, byte(p), 2, tsOne, nil))
		}

		t1 := mkAutoLearnQueryMock("nh-t1", "SELECT 1", 1, recBase.Add(10*time.Second))
		t1.Spec.Metadata["database"] = "shop"
		t1.TestModeInfo.Lifetime = models.LifetimePerTest
		t2 := mkAutoLearnQueryMock("nh-t2", "SELECT 2", 1, recBase.Add(25*time.Second))
		t2.Spec.Metadata["database"] = "shop"
		t2.TestModeInfo.Lifetime = models.LifetimePerTest
		allWithTests := append(append([]*models.Mock(nil), all...), t1, t2)

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow.Add(15 * time.Second), true })
		mm.SetMocksWithWindow(nil, allWithTests, models.BaseTime, recBase.Add(time.Hour))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "T1", Start: recBase.Add(8 * time.Second), End: recBase.Add(12 * time.Second)},
			{TestCase: "T2", Start: recBase.Add(22 * time.Second), End: recBase.Add(28 * time.Second)},
		})
		mm.ServeExactBackground(models.RecordedWithS12Routing, bgNames, nil)
		// Run T1, release T1, then IMMEDIATELY open T2 (runner NOT held while pause 1 calls arrive!).
		mm.ServeExactTest("T1", []*models.Mock{t1})
		mm.ReleaseExactTest("T1", recBase.Add(12*time.Second))
		mm.ServeExactTest("T2", []*models.Mock{t2})

		liveTS := liveNow.Add(15 * time.Second).Format("2006-01-02 15:04:05.000000")
		// 1. beat: 8 own pause-1 calls get 101..108; 9th (extra) MUST be refused (never 201!).
		for j := 1; j <= 8; j++ {
			req, dc := mkPauseExecLive(beatSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
				{Type: uint16(mysql.FieldTypeString), Value: liveTS},
			})
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			if err != nil || !ok || okLastIDOf(resp) != uint64(100+j) {
				t.Fatalf("not-held beat %d: want id=%d, got ok=%v id=%d err=%v miss=%s", j, 100+j, ok, okLastIDOf(resp), err, miss)
			}
		}
		reqBeatExtra, dcBeatExtra := mkPauseExecLive(beatSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
			{Type: uint16(mysql.FieldTypeString), Value: liveTS},
		})
		if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqBeatExtra, mm, dcBeatExtra); err != nil || ok {
			t.Fatalf("not-held beat extra must be refused (never steal pause 2), got ok=%v id=%d err=%v", ok, okLastIDOf(resp), err)
		}

		// 2. beatok: 2 own + 2 extra ALL answer OK (no-data repeat).
		for j := 1; j <= 4; j++ {
			req, dc := mkPauseExecLive(beatOKSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "mailer-1"},
				{Type: uint16(mysql.FieldTypeString), Value: liveTS},
			})
			if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err != nil || !ok || resp == nil {
				t.Fatalf("not-held beatok %d: want ok, got ok=%v err=%v miss=%s", j, ok, err, miss)
			}
		}

		// 3. oneok: 1 own + 2 extra ALL answer OK (single-recording plain-OK repeat in pause 1).
		for j := 1; j <= 3; j++ {
			req, dc := mkPauseExecLive(oneOKSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "mailer-1"},
				{Type: uint16(mysql.FieldTypeString), Value: liveTS},
			})
			if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err != nil || !ok || resp == nil {
				t.Fatalf("not-held oneok %d: want ok, got ok=%v err=%v miss=%s", j, ok, err, miss)
			}
		}

		// 4. list: 2 own pause-1 calls get 201, 202; 3rd (extra) MUST be refused.
		for j := 1; j <= 2; j++ {
			req, dc := mkPauseExecLive(listSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
				{Type: uint16(mysql.FieldTypeString), Value: `["sms","mail","push"]`},
			})
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			if err != nil || !ok || okLastIDOf(resp) != uint64(200+j) {
				t.Fatalf("not-held list %d: want id=%d, got ok=%v id=%d err=%v miss=%s", j, 200+j, ok, okLastIDOf(resp), err, miss)
			}
		}
		reqListExtra, dcListExtra := mkPauseExecLive(listSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
			{Type: uint16(mysql.FieldTypeString), Value: `["sms","mail","push"]`},
		})
		if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqListExtra, mm, dcListExtra); err != nil || ok {
			t.Fatalf("not-held list extra must be refused, got ok=%v id=%d err=%v", ok, okLastIDOf(resp), err)
		}
	})

	t.Run("app_start_constant_nums_and_multirow_readuuid_refuse_extra", func(t *testing.T) {
		const numsSQL = "INSERT INTO v_more_nums(worker, ts, qty) VALUES (?, ?, ?)"
		const readUUIDSQL = "SELECT n FROM v_more_readuuid WHERE uid = ?"

		var all []*models.Mock
		var poolNames []string
		for j := 1; j <= 4; j++ {
			ts := recBase.Add(time.Duration(j) * 100 * time.Millisecond)
			mNum := mkPauseExecMock(fmt.Sprintf("start-nums-%d", j), numsSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
				{Type: uint16(mysql.FieldTypeString), Value: ts.Format("2006-01-02 15:04:05.000000")},
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(9)},
			}, uint64(j), byte(j), uint16(j), ts, nil)
			all = append(all, mNum)
			poolNames = append(poolNames, mNum.Name)

			recUID := fmt.Sprintf("11111111-1111-4111-8111-11111111110%d", j)
			mRU := nbMock(fmt.Sprintf("start-ru-%d", j), 10+j, models.LifetimeSession,
				map[string]string{"connID": "c1", "database": "shop"},
				ts, nbExecReq(readUUIDSQL, recUID), nbRowResp(fmt.Sprintf("row-%d", j), strconv.Itoa(j)))
			all = append(all, mRU)
			poolNames = append(poolNames, mRU.Name)
		}
		t1 := mkAutoLearnQueryMock("start-t1", "SELECT 1", 1, recBase.Add(10*time.Second))
		t1.Spec.Metadata["database"] = "shop"
		t1.TestModeInfo.Lifetime = models.LifetimePerTest
		allWithT1 := append(append([]*models.Mock(nil), all...), t1)

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SetMocksWithWindow(nil, allWithT1, models.BaseTime, recBase.Add(time.Hour))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "T1", Start: recBase.Add(8 * time.Second), End: recBase.Add(12 * time.Second)},
		})
		mm.ServeExactPool(models.PoolKeyNone, poolNames)

		// Extra nums call (qty=90219 != constant recorded qty=9) BEFORE own calls
		// MUST be refused without consuming any recorded own slot, so all 4 own
		// nums calls (qty=9) still find their own recordings 1..4.
		reqBadNum, dcBadNum := mkPauseExecLive(numsSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
			{Type: uint16(mysql.FieldTypeString), Value: liveNow.Format("2006-01-02 15:04:05.000000")},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(90219)},
		})
		if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqBadNum, mm, dcBadNum); err != nil || ok {
			t.Fatalf("start nums extra qty=90219 must be refused without consuming, got ok=%v id=%d err=%v", ok, okLastIDOf(resp), err)
		}
		// All 4 own nums calls (qty=9) still answer 1..4.
		for j := 1; j <= 4; j++ {
			reqNum, dcNum := mkPauseExecLive(numsSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
				{Type: uint16(mysql.FieldTypeString), Value: liveNow.Format("2006-01-02 15:04:05.000000")},
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(9)},
			})
			if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqNum, mm, dcNum); err != nil || !ok || okLastIDOf(resp) != uint64(j) {
				t.Fatalf("start nums own %d: want id=%d, got ok=%v id=%d err=%v miss=%s", j, j, ok, okLastIDOf(resp), err, miss)
			}
		}

		// Extra readuuid (never-recorded UUID against 4-row table) BEFORE own calls MUST be refused.
		ruDC := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{1: readUUIDSQL}}
		if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), nbExecReq(readUUIDSQL, "99999999-9999-4999-8999-999999999999"), mm, ruDC); err != nil || ok {
			t.Fatalf("start multi-row readuuid never-recorded UUID must be refused, got ok=%v resp=%v err=%v", ok, resp, err)
		}
		// Recorded UUID still returns exact row-1.
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), nbExecReq(readUUIDSQL, "11111111-1111-4111-8111-111111111101"), mm, ruDC); err != nil || !ok || resp == nil || resp.Payload != "row-1" {
			t.Fatalf("start readuuid recorded UUID 1: want row-1, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
		}
	})
}

func TestMySQL_OutsideChangedReadFilter_HeldAndNotHeld(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)

	const (
		rdu1SQL   = "SELECT n FROM v_more_rdu1 WHERE n=1 AND uid<>?"
		rdu6SQL   = "SELECT n FROM v_more_rdu6 WHERE n=1 AND uid<>?"
		rdc1SQL   = "SELECT n FROM v_more_rdc1 WHERE n=1 AND cnt<>?"
		rdc6SQL   = "SELECT n FROM v_more_rdc6 WHERE n=1 AND cnt<>?"
		eqKeySQL  = "SELECT n FROM v_more_eqkey WHERE cnt=?"
		rowKeySQL = "SELECT n FROM v_more_rowkey WHERE n=? AND cnt<>?"
	)

	buildSet := func(t *testing.T) (*proxy.MockManager, []*models.Mock, []string) {
		t.Helper()
		var all []*models.Mock
		var poolNames []string
		addRead := func(name, sqlText string, params []mysql.Parameter, payload string, ts time.Time) {
			req := mysql.Request{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 32, SequenceID: 0}, Type: "COM_STMT_EXECUTE"},
					Message: &mysql.StmtExecutePacket{
						Status:            0x17,
						StatementID:       1,
						IterationCount:    1,
						NewParamsBindFlag: 1,
						ParameterCount:    len(params),
						Parameters:        params,
					},
				},
			}
			req.SetStoredQuery(sqlText)
			m := &models.Mock{
				Version: models.GetVersion(),
				Name:    name,
				Kind:    models.MySQL,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						"connID":   "c8",
						"database": "shop",
					},
					MySQLRequests:    []mysql.Request{req},
					MySQLResponses:   []mysql.Response{nbRowResp(payload, "1")},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			}
			all = append(all, m)
			poolNames = append(poolNames, name)
		}

		// Record all reads at app start (before T1), matching real kit.more recordings.
		addRead("start-rdu1-1", rdu1SQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "6102aff4-61db-48af-b534-c15e164a4b10"}}, "rdu1-ok", recBase.Add(100*time.Millisecond))
		for j := 1; j <= 6; j++ {
			addRead(fmt.Sprintf("start-rdu6-%d", j), rdu6SQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: fmt.Sprintf("6102aff4-61db-48af-b534-c15e164a4b%02d", j)}}, "rdu6-ok", recBase.Add(time.Duration(100+j*10)*time.Millisecond))
		}
		addRead("start-rdc1-1", rdc1SQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(101)}}, "rdc1-ok", recBase.Add(200*time.Millisecond))
		for j := 1; j <= 6; j++ {
			addRead(fmt.Sprintf("start-rdc6-%d", j), rdc6SQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(100 + j)}}, "rdc6-ok", recBase.Add(time.Duration(200+j*10)*time.Millisecond))
		}
		addRead("start-eqkey-1", eqKeySQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(101)}}, "eq-ok", recBase.Add(300*time.Millisecond))
		addRead("start-rowkey-1", rowKeySQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(101)},
		}, "rk-ok", recBase.Add(320*time.Millisecond))

		var testMocks []*models.Mock
		var wins []models.TestWindow
		for tn := 1; tn <= 3; tn++ {
			ts := recBase.Add(time.Duration(tn*10) * time.Second)
			tm := mkAutoLearnQueryMock(fmt.Sprintf("rd-t%d", tn), fmt.Sprintf("SELECT %d", tn), 1, ts)
			tm.Spec.Metadata["database"] = "shop"
			tm.TestModeInfo.Lifetime = models.LifetimePerTest
			all = append(all, tm)
			testMocks = append(testMocks, tm)
			wins = append(wins, models.TestWindow{
				TestCase: fmt.Sprintf("T%d", tn),
				Start:    ts.Add(-1 * time.Second),
				End:      ts.Add(2 * time.Second),
			})
		}

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetMocksWithWindow(nil, all, models.BaseTime, recBase.Add(time.Hour))
		mm.SeedRecordedWindows(wins)
		mm.ServeExactWorker(poolNames)
		return mm, testMocks, poolNames
	}

	t.Run("not_held_open_test_answers_all_four_and_refuses_eq_key", func(t *testing.T) {
		mm, testMocks, poolNames := buildSet(t)
		mm.ServeExactTest("T1", []*models.Mock{testMocks[0]})
		mm.ReleaseExactTest("T1", recBase.Add(12*time.Second))
		mm.ServeExactTest("T2", []*models.Mock{testMocks[1]})
		_ = poolNames

		for round := 1; round <= 3; round++ {
			liveUID := fmt.Sprintf("aaaaaaaa-bbbb-4ccc-8ddd-%012d", round)
			liveCnt := int64(50000 + round*10 + 1)

			for _, tc := range []struct {
				name   string
				sql    string
				params []mysql.Parameter
				want   string
			}{
				{"rdu1", rdu1SQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: liveUID}}, "rdu1-ok"},
				{"rdu6", rdu6SQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: liveUID}}, "rdu6-ok"},
				{"rdc1", rdc1SQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: liveCnt}}, "rdc1-ok"},
				{"rdc6", rdc6SQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: liveCnt}}, "rdc6-ok"},
			} {
				req, dc := mkPauseExecLive(tc.sql, tc.params)
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil || !ok || resp == nil || resp.Payload != tc.want {
					t.Fatalf("not_held round %d %s: want %s, got ok=%v payload=%q err=%v miss=%s",
						round, tc.name, tc.want, ok, func() string {
							if resp == nil {
								return ""
							}
							return resp.Payload
						}(), err, miss)
				}
			}
		}

		// Negative controls: equality-key plain int and changed row-key MUST refuse.
		reqEq, dcEq := mkPauseExecLive(eqKeySQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(50011)}})
		if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqEq, mm, dcEq); err != nil || ok {
			t.Fatalf("equality-key plain int must refuse, got ok=%v resp=%v err=%v", ok, resp, err)
		}
		reqRK, dcRK := mkPauseExecLive(rowKeySQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(2)},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(50011)},
		})
		if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqRK, mm, dcRK); err != nil || ok {
			t.Fatalf("changed row-key n=2 with filter cnt<>? must refuse, got ok=%v resp=%v err=%v", ok, resp, err)
		}
	})

	t.Run("held_pauses_then_open_test_race_still_answers_all_four", func(t *testing.T) {
		mm, testMocks, poolNames := buildSet(t)
		mm.ServeExactTest("T1", []*models.Mock{testMocks[0]})
		mm.ReleaseExactTest("T1", recBase.Add(12*time.Second))
		mm.ServeExactPool(models.PoolKeyNone, poolNames)

		// Pause 1..2 (between tests) answer all 4 reads with fresh UUIDs & counters.
		for pause := 1; pause <= 2; pause++ {
			liveUID := fmt.Sprintf("11111111-2222-4333-8444-%012d", pause)
			liveCnt := int64(50000 + pause*10 + 1)
			for _, tc := range []struct {
				name   string
				sql    string
				params []mysql.Parameter
				want   string
			}{
				{"rdu1", rdu1SQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: liveUID}}, "rdu1-ok"},
				{"rdu6", rdu6SQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: liveUID}}, "rdu6-ok"},
				{"rdc1", rdc1SQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: liveCnt}}, "rdc1-ok"},
				{"rdc6", rdc6SQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: liveCnt}}, "rdc6-ok"},
			} {
				req, dc := mkPauseExecLive(tc.sql, tc.params)
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil || !ok || resp == nil || resp.Payload != tc.want {
					t.Fatalf("held pause %d %s: want %s, got ok=%v err=%v miss=%s", pause, tc.name, tc.want, ok, err, miss)
				}
			}
		}

		// Simulate open-test race during Pause 2/3 after rdu1/rdu6/rdc1/rdc6 were
		// already served in earlier outside pauses: ALL FOUR MUST STILL ANSWER!
		mm.ServeExactTest("T2", []*models.Mock{testMocks[1]})
		liveUID := "99999999-8888-4777-8666-000000000006"
		liveCnt := int64(50061)
		for _, tc := range []struct {
			name   string
			sql    string
			params []mysql.Parameter
			want   string
		}{
			{"rdu1", rdu1SQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: liveUID}}, "rdu1-ok"},
			{"rdu6", rdu6SQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: liveUID}}, "rdu6-ok"},
			{"rdc1", rdc1SQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: liveCnt}}, "rdc1-ok"},
			{"rdc6", rdc6SQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: liveCnt}}, "rdc6-ok"},
		} {
			req, dc := mkPauseExecLive(tc.sql, tc.params)
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			if err != nil || !ok || resp == nil || resp.Payload != tc.want {
				t.Fatalf("held open-test race %s: want %s, got ok=%v err=%v miss=%s", tc.name, tc.want, ok, err, miss)
			}
		}
	})
}

func TestMySQL_OutsidePauseGuard_OpenTestFitsAndFastVsFull(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 6, 30, 0, 0, time.UTC)
	liveNow := recBase.Add(30 * time.Minute)
	liveTS := liveNow.Format("2006-01-02 15:04:05.000000")

	t.Run("open_test_non_fitting_data_refused_and_two_worker_plain_ok_answered", func(t *testing.T) {
		const dataSQL = "INSERT INTO v_fit_orders(status, ts) VALUES (?, ?)"
		const okSQL = "UPDATE v_fit_hb SET seen_at = ? WHERE worker = ?"

		p1Data := mkPauseExecMock("fit-p1-refunded", dataSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "refunded"},
			{Type: uint16(mysql.FieldTypeString), Value: recBase.Add(15 * time.Second).Format("2006-01-02 15:04:05.000000")},
		}, 101, 1, 2, recBase.Add(15*time.Second), nil)
		p2Data := mkPauseExecMock("fit-p2-paid", dataSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "paid"},
			{Type: uint16(mysql.FieldTypeString), Value: recBase.Add(25 * time.Second).Format("2006-01-02 15:04:05.000000")},
		}, 201, 2, 2, recBase.Add(25*time.Second), nil)

		p1OK := mkPauseExecMock("fit-ok-bravo", okSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: recBase.Add(15 * time.Second).Format("2006-01-02 15:04:05.000000")},
			{Type: uint16(mysql.FieldTypeString), Value: "bravo"},
		}, 0, 1, 2, recBase.Add(15*time.Second), nil)
		p2OK := mkPauseExecMock("fit-ok-alpha", okSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: recBase.Add(25 * time.Second).Format("2006-01-02 15:04:05.000000")},
			{Type: uint16(mysql.FieldTypeString), Value: "alpha"},
		}, 0, 2, 2, recBase.Add(25*time.Second), nil)

		t1 := mkAutoLearnQueryMock("fit-t1", "SELECT 1", 1, recBase.Add(10*time.Second))
		t1.Spec.Metadata["database"] = "shop"
		t1.TestModeInfo.Lifetime = models.LifetimePerTest
		t2 := mkAutoLearnQueryMock("fit-t2", "SELECT 2", 1, recBase.Add(20*time.Second))
		t2.Spec.Metadata["database"] = "shop"
		t2.TestModeInfo.Lifetime = models.LifetimePerTest

		all := []*models.Mock{t1, p1Data, p1OK, t2, p2Data, p2OK}
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SetMocksWithWindow(nil, all, models.BaseTime, recBase.Add(time.Hour))
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "T1", Start: recBase.Add(9 * time.Second), End: recBase.Add(12 * time.Second)},
			{TestCase: "T2", Start: recBase.Add(19 * time.Second), End: recBase.Add(22 * time.Second)},
		})
		mm.ServeExactWorker([]string{p1Data.Name, p2Data.Name, p1OK.Name, p2OK.Name})

		// T2 is open (present pause = 1, where only "refunded" and "bravo" exist).
		// Data-bearing non-fitting sibling ("paid") MUST refuse; plain-OK no-data
		// heartbeat ("alpha" alongside "bravo" on the same SQL) MUST answer OK.
		mm.ServeExactTest("T1", []*models.Mock{t1})
		mm.ReleaseExactTest("T1", recBase.Add(12*time.Second))
		mm.ServeExactTest("T2", []*models.Mock{t2})

		reqData, dcData := mkPauseExecLive(dataSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "paid"},
			{Type: uint16(mysql.FieldTypeString), Value: liveTS},
		})
		if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqData, mm, dcData); err != nil || ok {
			t.Fatalf("open test non-fitting data sibling must refuse, got ok=%v id=%d err=%v", ok, okLastIDOf(resp), err)
		}

		reqOK, dcOK := mkPauseExecLive(okSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: liveTS},
			{Type: uint16(mysql.FieldTypeString), Value: "alpha"},
		})
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqOK, mm, dcOK); err != nil || !ok || resp == nil {
			t.Fatalf("open test two-worker plain-OK heartbeat on same SQL must answer OK, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
		}
	})

	t.Run("fast_path_matches_full_corpus_across_mixed_shapes", func(t *testing.T) {
		const sqlText = "INSERT INTO v_diff_events(worker, ts) VALUES (?, ?)"
		// Build two identical stores: one with 200 unrelated filler mocks
		// (exercising fast-path candidate indexing / refusal cache) and one with
		// only the 4 shape mocks (full corpus). Both must produce identical
		// serve/refuse outcomes and IDs across every call.
		runSeq := func(extraFillers int) []string {
			var all []*models.Mock
			var poolNames []string
			t1 := mkAutoLearnQueryMock("diff-t1", "SELECT 1", 1, recBase.Add(10*time.Second))
			t1.Spec.Metadata["database"] = "shop"
			t1.TestModeInfo.Lifetime = models.LifetimePerTest
			t2 := mkAutoLearnQueryMock("diff-t2", "SELECT 2", 1, recBase.Add(30*time.Second))
			t2.Spec.Metadata["database"] = "shop"
			t2.TestModeInfo.Lifetime = models.LifetimePerTest
			all = append(all, t1, t2)

			for p := 1; p <= 2; p++ {
				base := recBase.Add(time.Duration(p*20) * time.Second)
				for j := 1; j <= 2; j++ {
					ts := base.Add(time.Duration(j) * time.Millisecond * 100)
					m := mkPauseExecMock(fmt.Sprintf("diff-p%d-%d", p, j), sqlText, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
						{Type: uint16(mysql.FieldTypeString), Value: ts.Format("2006-01-02 15:04:05.000000")},
					}, uint64(p*100+j), byte(j), 2, ts, nil)
					all = append(all, m)
					poolNames = append(poolNames, m.Name)
				}
			}
			for f := 0; f < extraFillers; f++ {
				ts := recBase.Add(time.Duration(100+f) * time.Millisecond)
				fm := mkPauseExecMock(fmt.Sprintf("diff-fill-%d", f), fmt.Sprintf("INSERT INTO v_diff_other_%d(v) VALUES (?)", f%10), []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeLongLong), Value: int64(f)},
				}, uint64(1000+f), 1, 2, ts, nil)
				all = append(all, fm)
				poolNames = append(poolNames, fm.Name)
			}

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			mm.SetMocksWithWindow(nil, all, models.BaseTime, recBase.Add(time.Hour))
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "T1", Start: recBase.Add(9 * time.Second), End: recBase.Add(12 * time.Second)},
				{TestCase: "T2", Start: recBase.Add(29 * time.Second), End: recBase.Add(32 * time.Second)},
			})

			var out []string
			call := func(worker string) {
				req, dc := mkPauseExecLive(sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: worker},
					{Type: uint16(mysql.FieldTypeString), Value: liveTS},
				})
				resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil {
					out = append(out, "err")
				} else if !ok {
					out = append(out, "refuse")
				} else {
					var seq byte
					if resp != nil && resp.Header != nil && resp.Header.Header != nil {
						seq = resp.Header.Header.SequenceID
					}
					out = append(out, fmt.Sprintf("ok:%d:%d", okLastIDOf(resp), seq))
				}
			}

			mm.ServeExactTest("T1", []*models.Mock{t1})
			mm.ReleaseExactTest("T1", recBase.Add(12*time.Second))
			mm.ServeExactPool(models.PoolKeyNone, poolNames)
			call("mailer")  // 101
			call("mailer")  // 102
			call("mailer")  // refuse (extra in pause 1)
			call("unknown") // refuse (non-fitting)

			mm.ServeExactTest("T2", []*models.Mock{t2})
			call("mailer") // refuse (pause 1 exhausted, never steal pause 2)
			mm.ReleaseExactTest("T2", recBase.Add(32*time.Second))
			mm.ServeExactPool(models.PoolKeyNone, poolNames)
			call("mailer") // 201
			call("mailer") // 202
			call("mailer") // refuse (pause 2 exhausted)
			// Seeded deterministic pseudo-random tail probing mixed workers
			// after pause 2 opens to verify fast-path matches full-corpus on
			// both serve/refuse order and final consumed-mock marks.
			rng := uint64(0x9e3779b97f4a7c15)
			workers := []string{"mailer", "unknown", "billing"}
			for step := 0; step < 12; step++ {
				rng = rng*6364136223846793005 + 1442695040888963407
				call(workers[int((rng>>33)%uint64(len(workers)))])
			}
			for _, name := range []string{"diff-p1-1", "diff-p1-2", "diff-p2-1", "diff-p2-2"} {
				out = append(out, fmt.Sprintf("used:%s=%v", name, replayer.IsMySQLOutsideUsedForTest(mm, name)))
			}
			return out
		}

		small := runSeq(0)
		large := runSeq(200)
		if len(small) != len(large) {
			t.Fatalf("fast-vs-full length mismatch: small=%d large=%d", len(small), len(large))
		}
		wantPrefix := []string{"ok:101:1", "ok:102:2", "refuse", "refuse", "refuse", "ok:201:1", "ok:202:2", "refuse"}
		for i, w := range wantPrefix {
			if small[i] != w || large[i] != w {
				t.Fatalf("fast-vs-full prefix mismatch at step %d: want=%q small=%v large=%v", i, w, small[:len(wantPrefix)], large[:len(wantPrefix)])
			}
		}
		for i := range small {
			if small[i] != large[i] {
				t.Fatalf("fast-vs-full differential mismatch at step %d: small=%q large=%q", i, small[i], large[i])
			}
		}
	})
}

// TestMySQL_OutsidePauseGuard_TwoWorkersAABIsolation verifies that when two
// workers A ("api") and B ("billing") share one SQL shape with distinct
// data-bearing answers, an A, A, B call sequence never hands B's recording to
// A's second call and always serves B its own answer, across both app start
// and between-test gaps, for both writes and reads, and for both marked fields
// and clock-moved timestamps.
func TestMySQL_OutsidePauseGuard_TwoWorkersAABIsolation(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 26, 6, 30, 0, 0, time.UTC)
	liveNow := recBase.Add(24 * time.Hour)

	for _, atGap := range []bool{false, true} {
		phaseName := "app_start"
		recOff := 2 * time.Second
		if atGap {
			phaseName = "between_tests_gap"
			recOff = 15 * time.Second
		}
		phaseRecTS := recBase.Add(recOff).Format(time.RFC3339)
		phaseLiveTS1 := liveNow.Add(recOff).Format(time.RFC3339)
		phaseLiveTS2 := liveNow.Add(recOff + time.Second).Format(time.RFC3339)
		phaseLiveTS3 := liveNow.Add(recOff + 2*time.Second).Format(time.RFC3339)
		for _, mode := range []string{"marked_field", "moved_time"} {
			t.Run(phaseName+"/write_"+mode, func(t *testing.T) {
				sqlText := "INSERT INTO worker_jobs (worker, marker) VALUES (?, ?)"
				recValA, recValB := "tag-rec-a", "tag-rec-b"
				liveValA1, liveValA2, liveValB := "tag-live-a1", "tag-live-a2", "tag-live-b"
				var reqNoise map[string][]string
				if mode == "marked_field" {
					reqNoise = map[string][]string{"body.parameters.1.value": nil}
				} else {
					recValA, recValB = phaseRecTS, phaseRecTS
					liveValA1, liveValA2, liveValB = phaseLiveTS1, phaseLiveTS2, phaseLiveTS3
				}
				recA := mkPauseExecMock("aab-w-api", sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "api"},
					{Type: uint16(mysql.FieldTypeString), Value: recValA},
				}, 101, 1, 0x0002, recBase.Add(recOff), nil)
				recB := mkPauseExecMock("aab-w-billing", sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "billing"},
					{Type: uint16(mysql.FieldTypeString), Value: recValB},
				}, 202, 2, 0x0002, recBase.Add(recOff+time.Second), nil)
				if reqNoise != nil {
					recA.Spec.ReqBodyNoise = reqNoise
					recB.Spec.ReqBodyNoise = reqNoise
				}
				outside := []*models.Mock{recA, recB}
				mm, t1, _ := setupPauseManager(t, true, recBase, outside)
				ks := dynamicval.NewKnownSet()
				ks.Freeze()
				mm.SetInboundOrigin(ks, false)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow.Add(recOff), true })
				if atGap {
					advanceToPause1(mm, true, t1, outside, recBase)
				}

				callW := func(worker, val string) (bool, uint64) {
					req, dc := mkPauseExecLive(sqlText, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: worker},
						{Type: uint16(mysql.FieldTypeString), Value: val},
					})
					resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					if err != nil {
						t.Fatalf("worker=%s err=%v", worker, err)
					}
					if !ok {
						return false, 0
					}
					return true, okLastIDOf(resp)
				}

				if ok, id := callW("api", liveValA1); !ok || id != 101 {
					t.Fatalf("first api write: want ok=true id=101, got ok=%v id=%d", ok, id)
				}
				if ok, id := callW("api", liveValA2); ok && id == 202 {
					t.Fatalf("second api write stole billing recording (id=202)")
				} else if ok {
					t.Fatalf("second api write must be refused after api exhausted, got id=%d", id)
				}
				if ok, id := callW("billing", liveValB); !ok || id != 202 {
					t.Fatalf("billing write after api exhaustion: want ok=true id=202, got ok=%v id=%d", ok, id)
				}
			})

			t.Run(phaseName+"/read_"+mode, func(t *testing.T) {
				sqlText := "SELECT payload FROM worker_cfg WHERE worker = ? AND marker = ?"
				recValA, recValB := "tag-rec-a", "tag-rec-b"
				liveValA1, liveValA2, liveValB := "tag-live-a1", "tag-live-a2", "tag-live-b"
				var reqNoise map[string][]string
				if mode == "marked_field" {
					reqNoise = map[string][]string{"body.parameters.1.value": nil}
				} else {
					sqlText = "SELECT payload FROM worker_cfg WHERE worker = ? AND checked_at >= ?"
					recValA, recValB = phaseRecTS, phaseRecTS
					liveValA1, liveValA2, liveValB = phaseLiveTS1, phaseLiveTS2, phaseLiveTS3
				}
				mkRead := func(name, worker, val, payload string, ts time.Time) *models.Mock {
					req := mysql.Request{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 32, SequenceID: 0}, Type: "COM_STMT_EXECUTE"},
							Message: &mysql.StmtExecutePacket{
								Status:            0x17,
								StatementID:       1,
								IterationCount:    1,
								NewParamsBindFlag: 1,
								ParameterCount:    2,
								Parameters: []mysql.Parameter{
									{Type: uint16(mysql.FieldTypeString), Value: worker},
									{Type: uint16(mysql.FieldTypeString), Value: val},
								},
							},
						},
					}
					req.SetStoredQuery(sqlText)
					return &models.Mock{
						Version: models.GetVersion(),
						Name:    name,
						Kind:    models.MySQL,
						Spec: models.MockSpec{
							Metadata:         map[string]string{"type": "config", "database": "shop"},
							MySQLRequests:    []mysql.Request{req},
							MySQLResponses:   []mysql.Response{nbRowResp(payload, "1")},
							ReqBodyNoise:     reqNoise,
							ReqTimestampMock: ts,
							ResTimestampMock: ts.Add(time.Millisecond),
						},
						TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
					}
				}
				recA := mkRead("aab-r-api", "api", recValA, "api-answer", recBase.Add(recOff))
				recB := mkRead("aab-r-billing", "billing", recValB, "billing-answer", recBase.Add(recOff+time.Second))
				outside := []*models.Mock{recA, recB}
				mm, t1, _ := setupPauseManager(t, true, recBase, outside)
				ks := dynamicval.NewKnownSet()
				ks.Freeze()
				mm.SetInboundOrigin(ks, false)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow.Add(recOff), true })
				if atGap {
					advanceToPause1(mm, true, t1, outside, recBase)
				}

				callR := func(worker, val string) (bool, string) {
					req, dc := mkPauseExecLive(sqlText, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: worker},
						{Type: uint16(mysql.FieldTypeString), Value: val},
					})
					resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					if err != nil {
						t.Fatalf("worker=%s err=%v", worker, err)
					}
					if !ok || resp == nil {
						return false, ""
					}
					return true, resp.Payload
				}

				if ok, got := callR("api", liveValA1); !ok || got != "api-answer" {
					t.Fatalf("first api read: want ok=true payload=api-answer, got ok=%v payload=%q", ok, got)
				}
				if ok, got := callR("api", liveValA2); ok && got == "billing-answer" {
					t.Fatalf("second api read returned billing-answer")
				}
				if ok, got := callR("billing", liveValB); !ok || got != "billing-answer" {
					t.Fatalf("billing read after api: want ok=true payload=billing-answer, got ok=%v payload=%q", ok, got)
				}
			})
		}
	}
}

// TestMySQL_OutsidePauseGuard_OpenTestUUIDStatusOnlyCrossPauseAndInboundFilter
// covers four edge guards:
//  1. Open-test new-UUID write on a 2-recording data-bearing shape refuses.
//  2. Two status-only UUID writes for worker A plus one for worker B never let
//     A's third call steal B's recording.
//  3. Cross-pause two-worker shapes never steal a later pause at pause 0 and
//     refuse+tick-off an unused earlier pause at pause 1 without touching B.
//  4. Inequality-filter outside reads refuse values known from inbound traffic.
func TestMySQL_OutsidePauseGuard_OpenTestUUIDStatusOnlyCrossPauseAndInboundFilter(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 26, 6, 30, 0, 0, time.UTC)
	liveNow := recBase.Add(24 * time.Hour)

	t.Run("open_test_new_uuid_write_on_data_bearing_shape_refused", func(t *testing.T) {
		sqlText := "INSERT INTO job_runs (worker, run_id) VALUES (?, ?)"
		p1 := mkPauseExecMock("ot-uuid-p1", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
			{Type: uint16(mysql.FieldTypeString), Value: "11111111-1111-4111-8111-111111111101"},
		}, 101, 1, 0x0002, recBase.Add(15*time.Second), nil)
		p2 := mkPauseExecMock("ot-uuid-p2", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
			{Type: uint16(mysql.FieldTypeString), Value: "11111111-1111-4111-8111-111111111102"},
		}, 102, 2, 0x0002, recBase.Add(35*time.Second), nil)
		outside := []*models.Mock{p1, p2}
		mm, t1, t2 := setupPauseManager(t, true, recBase, outside)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		advanceToPause1(mm, true, t1, outside, recBase)
		openTest2(mm, true, t2, recBase)

		req, dc := mkPauseExecLive(sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
			{Type: uint16(mysql.FieldTypeString), Value: "99999999-9999-4999-8999-999999999901"},
		})
		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil {
			t.Fatalf("err=%v", err)
		}
		if ok || resp != nil {
			t.Fatalf("open-test new-UUID write on data-bearing shape must refuse, got ok=%v id=%d", ok, okLastIDOf(resp))
		}
	})

	t.Run("status_only_uuid_write_two_api_one_billing_never_steals_billing", func(t *testing.T) {
		sqlText := "INSERT INTO pulse_uuid (worker, run_id) VALUES (?, ?)"
		for _, atGap := range []bool{false, true} {
			phase := "app_start"
			recOff := 2 * time.Second
			if atGap {
				phase = "between_tests_gap"
				recOff = 15 * time.Second
			}
			t.Run(phase, func(t *testing.T) {
				api1 := mkPauseExecMock("st-api-1", sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "api"},
					{Type: uint16(mysql.FieldTypeString), Value: "22222222-2222-4222-8222-222222222201"},
				}, 0, 1, 0x0002, recBase.Add(recOff), nil)
				api2 := mkPauseExecMock("st-api-2", sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "api"},
					{Type: uint16(mysql.FieldTypeString), Value: "22222222-2222-4222-8222-222222222202"},
				}, 0, 2, 0x0002, recBase.Add(recOff+time.Second), nil)
				bill1 := mkPauseExecMock("st-billing-1", sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "billing"},
					{Type: uint16(mysql.FieldTypeString), Value: "22222222-2222-4222-8222-222222222203"},
				}, 0, 3, 0x0002, recBase.Add(recOff+2*time.Second), nil)
				outside := []*models.Mock{api1, api2, bill1}
				mm, t1, _ := setupPauseManager(t, true, recBase, outside)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow.Add(recOff), true })
				if atGap {
					advanceToPause1(mm, true, t1, outside, recBase)
				}
				call := func(worker, uid string) (bool, byte) {
					req, dc := mkPauseExecLive(sqlText, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: worker},
						{Type: uint16(mysql.FieldTypeString), Value: uid},
					})
					resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					if err != nil {
						t.Fatalf("worker=%s err=%v", worker, err)
					}
					if !ok || resp == nil || resp.Header == nil || resp.Header.Header == nil {
						return false, 0
					}
					return true, resp.Header.Header.SequenceID
				}
				if ok, seq := call("api", "33333333-3333-4333-8333-333333333301"); !ok || seq != 1 {
					t.Fatalf("api call 1: want ok seq=1, got ok=%v seq=%d", ok, seq)
				}
				if ok, seq := call("api", "33333333-3333-4333-8333-333333333302"); !ok || seq != 2 {
					t.Fatalf("api call 2: want ok seq=2, got ok=%v seq=%d", ok, seq)
				}
				// Plain-OK writes carry no data, so between tests an extra call
				// repeats the worker's own latest OK (seq=2) rather than
				// refusing or stealing billing's recording (seq=3).
				if ok, seq := call("api", "33333333-3333-4333-8333-333333333303"); !ok || seq != 2 {
					t.Fatalf("api call 3 must repeat own latest OK (seq=2) without touching billing (seq=3), got ok=%v seq=%d", ok, seq)
				}
				if ok, seq := call("billing", "33333333-3333-4333-8333-333333333304"); !ok || seq != 3 {
					t.Fatalf("billing call 1 must still succeed with its own recording (seq=3), got ok=%v seq=%d", ok, seq)
				}
			})
		}
	})

	t.Run("plain_int_worker_id_cross_pause_matches_string_worker", func(t *testing.T) {
		sqlText := "INSERT INTO int_worker_jobs (worker_id, at) VALUES (?, ?)"
		// recW2's timestamp equals liveTS so a live worker_id=1 call differs
		// from recW2 ONLY in the plain-int worker_id, exercising the
		// quickRejectPlainIntMismatch sibling path directly.
		recTS := recBase.Format("2006-01-02 15:04:05")
		liveTS := liveNow.Format("2006-01-02 15:04:05")
		recW1 := mkPauseExecMock("iw-1-p1", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)},
			{Type: uint16(mysql.FieldTypeString), Value: recTS},
		}, 301, 1, 0x0002, recBase.Add(15*time.Second), nil)
		recW2 := mkPauseExecMock("iw-2-p0", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(2)},
			{Type: uint16(mysql.FieldTypeString), Value: liveTS},
		}, 402, 2, 0x0002, recBase.Add(2*time.Second), nil)
		outside := []*models.Mock{recW1, recW2}
		mm, t1, _ := setupPauseManager(t, true, recBase, outside)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		call := func(workerID int64, ts string) (bool, uint64) {
			req, dc := mkPauseExecLive(sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLongLong), Value: workerID},
				{Type: uint16(mysql.FieldTypeString), Value: ts},
			})
			resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			if err != nil {
				t.Fatalf("worker_id=%d err=%v", workerID, err)
			}
			if !ok {
				return false, 0
			}
			return true, okLastIDOf(resp)
		}
		if ok, id := call(1, liveTS); ok {
			t.Fatalf("worker_id=1 at pause 0 must refuse (never steal pause 1 or worker_id=2), got id=%d", id)
		}
		if ok, id := call(2, liveTS); !ok || id != 402 {
			t.Fatalf("worker_id=2 at pause 0: want ok=true id=402, got ok=%v id=%d", ok, id)
		}
		advanceToPause1(mm, true, t1, outside, recBase)
		if ok, id := call(1, liveTS); !ok || id != 301 {
			t.Fatalf("worker_id=1 at pause 1: want ok=true id=301, got ok=%v id=%d", ok, id)
		}
	})

	t.Run("plain_int_worker_other_database_never_poisons_single_recording", func(t *testing.T) {
		sqlText := "INSERT INTO tenant_job_log (job_id, at) VALUES (?, ?)"
		// recB's timestamp equals liveTS so a live shop_a job_id=1 call
		// differs from recB ONLY in the plain-int job_id, directly exercising
		// the !mysqlOwnAuthRefusalKnown guard in the plain-int sibling branch.
		recTS := recBase.Format("2006-01-02 15:04:05")
		liveTS := liveNow.Format("2006-01-02 15:04:05")
		recB := mkPauseExecMock("db-b-job2", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(2)},
			{Type: uint16(mysql.FieldTypeString), Value: liveTS},
		}, 912, 1, 0x0002, recBase.Add(2*time.Second), nil)
		recB.Spec.Metadata["database"] = "shop_b"
		recA := mkPauseExecMock("db-a-job1", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)},
			{Type: uint16(mysql.FieldTypeString), Value: recTS},
		}, 57, 2, 0x0002, recBase.Add(3*time.Second), nil)
		recA.Spec.Metadata["database"] = "shop_a"
		outside := []*models.Mock{recB, recA}
		mm, t1, _ := setupPauseManager(t, true, recBase, outside)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		callDB := func(dbName string, jobID int64, ts string) (bool, uint64) {
			req, dc := mkPauseExecLive(sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeLongLong), Value: jobID},
				{Type: uint16(mysql.FieldTypeString), Value: ts},
			})
			dc.Database = dbName
			resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			if err != nil {
				t.Fatalf("db=%s job_id=%d err=%v", dbName, jobID, err)
			}
			if !ok {
				return false, 0
			}
			return true, okLastIDOf(resp)
		}
		// shop_b runs at app start (pause 0) and consumes id 912.
		if ok, id := callDB("shop_b", 2, liveTS); !ok || id != 912 {
			t.Fatalf("shop_b job 2 at pause 0: want ok=true id=912, got ok=%v id=%d", ok, id)
		}
		// Advance to pause 1: shop_a's sole recording in shop_a (id 57) must
		// NOT be poisoned by shop_b's used recording from another database.
		advanceToPause1(mm, true, t1, outside, recBase)
		if ok, id := callDB("shop_a", 1, liveTS); !ok || id != 57 {
			t.Fatalf("shop_a job 1 at pause 1 must serve its own id=57 (ignoring shop_b), got ok=%v id=%d", ok, id)
		}
	})

	t.Run("scoped_mock_replay_concurrent_inserts_claim_distinct_ids", func(t *testing.T) {
		sqlText := "INSERT INTO scoped_auto_jobs (worker, run_id) VALUES (?, ?)"
		m1 := mkPauseExecMock("sc-auto-1", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "worker"},
			{Type: uint16(mysql.FieldTypeString), Value: "11111111-1111-4111-8111-111111111101"},
		}, 701, 1, 0x0002, recBase.Add(2*time.Second), nil)
		m2 := mkPauseExecMock("sc-auto-2", sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "worker"},
			{Type: uint16(mysql.FieldTypeString), Value: "11111111-1111-4111-8111-111111111102"},
		}, 702, 2, 0x0002, recBase.Add(15*time.Second), nil)
		t1 := mkAutoLearnQueryMock("sc-t1", "SELECT 1", 1, recBase.Add(10*time.Second))
		t1.Spec.Metadata["database"] = "shop"
		t1.TestModeInfo.Lifetime = models.LifetimePerTest

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetMocksWithWindow([]*models.Mock{t1}, []*models.Mock{m1, m2}, models.BaseTime, recBase.Add(time.Hour))
		mm.SeedRecordedWindows([]models.TestWindow{{Start: recBase.Add(9 * time.Second), End: recBase.Add(12 * time.Second)}})
		mm.SetExactMatching(true)
		mm.SetScopedSuite(true)

		start := make(chan struct{})
		ids := make([]uint64, 2)
		var wg sync.WaitGroup
		uids := []string{"22222222-2222-4222-8222-222222222201", "22222222-2222-4222-8222-222222222202"}
		for i := 0; i < 2; i++ {
			idx := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				req, dc := mkPauseExecLive(sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "worker"},
					{Type: uint16(mysql.FieldTypeString), Value: uids[idx]},
				})
				resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil || !ok {
					t.Errorf("goroutine %d: want ok=true, got ok=%v err=%v", idx, ok, err)
					return
				}
				ids[idx] = okLastIDOf(resp)
			}()
		}
		close(start)
		wg.Wait()
		if (ids[0] != 701 || ids[1] != 702) && (ids[0] != 702 || ids[1] != 701) {
			t.Fatalf("scoped mock replay concurrent inserts must claim distinct ids {701,702}, got %v", ids)
		}
	})

	t.Run("cross_pause_two_workers_never_steals_later_and_ticks_off_earlier", func(t *testing.T) {
		sqlText := "INSERT INTO cross_pause_jobs (worker, run_id) VALUES (?, ?)"
		// Case 1: A recorded in Pause 1 (101), B recorded in Pause 0 (202).
		// At Pause 0, A must refuse (neither stealing Pause 1 nor B's Pause 0),
		// B gets 202 at Pause 0, and A gets 101 once Pause 1 begins.
		t.Run("pause0_never_steals_pause1", func(t *testing.T) {
			recA := mkPauseExecMock("cp-a-p1", sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "api"},
				{Type: uint16(mysql.FieldTypeString), Value: "44444444-4444-4444-8444-444444444401"},
			}, 101, 1, 0x0002, recBase.Add(15*time.Second), nil)
			recB := mkPauseExecMock("cp-b-p0", sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "billing"},
				{Type: uint16(mysql.FieldTypeString), Value: "44444444-4444-4444-8444-444444444402"},
			}, 202, 2, 0x0002, recBase.Add(2*time.Second), nil)
			outside := []*models.Mock{recA, recB}
			mm, t1, _ := setupPauseManager(t, true, recBase, outside)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			call := func(worker, uid string) (bool, uint64) {
				req, dc := mkPauseExecLive(sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: worker},
					{Type: uint16(mysql.FieldTypeString), Value: uid},
				})
				resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil {
					t.Fatalf("worker=%s err=%v", worker, err)
				}
				if !ok {
					return false, 0
				}
				return true, okLastIDOf(resp)
			}
			if ok, id := call("api", "55555555-5555-4555-8555-555555555501"); ok {
				t.Fatalf("api at pause 0 must refuse (not steal pause 1 or billing), got id=%d", id)
			}
			if ok, id := call("billing", "55555555-5555-4555-8555-555555555502"); !ok || id != 202 {
				t.Fatalf("billing at pause 0: want ok=true id=202, got ok=%v id=%d", ok, id)
			}
			advanceToPause1(mm, true, t1, outside, recBase)
			if ok, id := call("api", "55555555-5555-4555-8555-555555555503"); !ok || id != 101 {
				t.Fatalf("api at pause 1: want ok=true id=101, got ok=%v id=%d", ok, id)
			}
		})

		// Case 2: A recorded in Pause 0 (101, unused), B recorded in Pause 1 (202).
		// At Pause 1, A must refuse and tick off its unused Pause 0 recording
		// without touching B; B then gets 202 at Pause 1.
		t.Run("pause1_refuses_and_ticks_off_unused_pause0_without_touching_b", func(t *testing.T) {
			recA := mkPauseExecMock("cp2-a-p0", sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "api"},
				{Type: uint16(mysql.FieldTypeString), Value: "66666666-6666-4666-8666-666666666601"},
			}, 101, 1, 0x0002, recBase.Add(2*time.Second), nil)
			recB := mkPauseExecMock("cp2-b-p1", sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "billing"},
				{Type: uint16(mysql.FieldTypeString), Value: "66666666-6666-4666-8666-666666666602"},
			}, 202, 2, 0x0002, recBase.Add(15*time.Second), nil)
			outside := []*models.Mock{recA, recB}
			mm, t1, _ := setupPauseManager(t, true, recBase, outside)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			advanceToPause1(mm, true, t1, outside, recBase)

			call := func(worker, uid string) (bool, uint64) {
				req, dc := mkPauseExecLive(sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: worker},
					{Type: uint16(mysql.FieldTypeString), Value: uid},
				})
				resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil {
					t.Fatalf("worker=%s err=%v", worker, err)
				}
				if !ok {
					return false, 0
				}
				return true, okLastIDOf(resp)
			}
			if ok, id := call("api", "77777777-7777-4777-8777-777777777701"); ok {
				t.Fatalf("api at pause 1 must refuse unused pause 0 recording, got id=%d", id)
			}
			if ok, id := call("billing", "77777777-7777-4777-8777-777777777702"); !ok || id != 202 {
				t.Fatalf("billing at pause 1: want ok=true id=202, got ok=%v id=%d", ok, id)
			}
		})
	})

	t.Run("filter_read_with_inbound_known_value_refused", func(t *testing.T) {
		rdcSQL := "SELECT n FROM v_more_rdc1 WHERE n = 1 AND cnt <> ?"
		reqRec := mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 32, SequenceID: 0}, Type: "COM_STMT_EXECUTE"},
				Message: &mysql.StmtExecutePacket{
					Status:            0x17,
					StatementID:       1,
					IterationCount:    1,
					NewParamsBindFlag: 1,
					ParameterCount:    1,
					Parameters:        []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(101)}},
				},
			},
		}
		reqRec.SetStoredQuery(rdcSQL)
		recM := &models.Mock{
			Version: models.GetVersion(),
			Name:    "rdc-inbound-guard",
			Kind:    models.MySQL,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"connID": "c8", "database": "shop"},
				MySQLRequests:    []mysql.Request{reqRec},
				MySQLResponses:   []mysql.Response{nbRowResp("rdc-ok", "1")},
				ReqTimestampMock: recBase.Add(2 * time.Second),
				ResTimestampMock: recBase.Add(2*time.Second + time.Millisecond),
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
		}
		mm, t1, _ := setupPauseManager(t, true, recBase, []*models.Mock{recM})
		mm.ServeExactWorker([]string{recM.Name})
		mm.ServeExactTest("T1", []*models.Mock{t1})
		ks := dynamicval.NewKnownSet()
		ks.AddInbound("50055")
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)

		// Inbound-known value 50055 must be refused.
		reqKnown, dcKnown := mkPauseExecLive(rdcSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(50055)}})
		if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqKnown, mm, dcKnown); err != nil || ok || resp != nil {
			t.Fatalf("inbound-known filter value 50055 must refuse, got ok=%v resp=%v err=%v", ok, resp, err)
		}
		// Unknown app-side counter 50099 stays answered.
		reqUnknown, dcUnknown := mkPauseExecLive(rdcSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(50099)}})
		if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqUnknown, mm, dcUnknown); err != nil || !ok || resp == nil || resp.Payload != "rdc-ok" {
			t.Fatalf("non-inbound filter value 50099 must answer, got ok=%v resp=%v err=%v", ok, resp, err)
		}
	})

	t.Run("single_recording_plain_ok_update_with_mysql_status_info_repeats_in_own_pause", func(t *testing.T) {
		mkUpdateMock := func(name, dbName string, jobID int, info string, lastID uint64, ts time.Time) *models.Mock {
			q := fmt.Sprintf("UPDATE worker_jobs_single SET seen_at = '%s' WHERE job_id = %d",
				ts.Format("2006-01-02 15:04:05"), jobID)
			m := &models.Mock{
				Version: models.GetVersion(),
				Name:    name,
				Kind:    models.MySQL,
				Spec: models.MockSpec{
					Metadata: map[string]string{
						"connID":   "c-" + dbName,
						"database": dbName,
					},
					MySQLRequests: []mysql.Request{nbQueryReq(q)},
					MySQLResponses: []mysql.Response{{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 48, SequenceID: 1}, Type: "OK"},
							Message: &mysql.OKPacket{
								AffectedRows: 1,
								LastInsertID: lastID,
								StatusFlags:  0x0002,
								Info:         info,
							},
						},
					}},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
			}
			return m
		}

		for _, mode := range []struct {
			name   string
			proven bool
		}{
			{name: "default", proven: false},
			{name: "proven", proven: true},
		} {
			t.Run(mode.name, func(t *testing.T) {
				if mode.proven {
					t.Setenv(provenswitch.Env, "1")
				} else {
					t.Setenv(provenswitch.Env, "")
				}
				recA := mkUpdateMock("upd-shop-a", "shop_a", 10, "Rows matched: 1  Changed: 1  Warnings: 0", 0, recBase.Add(2*time.Second))
				recB := mkUpdateMock("upd-shop-b", "shop_b", 20, "Rows matched: 1  Changed: 1  Warnings: 0", 0, recBase.Add(2*time.Second+50*time.Millisecond))
				// Negative control 1: non-zero LastInsertID carries data -> must NOT repeat.
				recDataID := mkUpdateMock("upd-data-id", "shop_c", 30, "Rows matched: 1  Changed: 1  Warnings: 0", 101, recBase.Add(2*time.Second+100*time.Millisecond))
				// Negative control 2: arbitrary non-status Info -> must NOT repeat.
				recCustomInfo := mkUpdateMock("upd-custom-info", "shop_d", 40, "custom-payload-token", 0, recBase.Add(2*time.Second+150*time.Millisecond))

				outside := []*models.Mock{recA, recB, recDataID, recCustomInfo}
				mm, _, _ := setupPauseManager(t, true, recBase, outside)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })

				send := func(dbName string, jobID int, ts time.Time) (*mysql.Response, bool) {
					q := fmt.Sprintf("UPDATE worker_jobs_single SET seen_at = '%s' WHERE job_id = %d",
						ts.Format("2006-01-02 15:04:05"), jobID)
					dc := &wire.DecodeContext{Database: dbName}
					resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), nbQueryReq(q), mm, dc)
					if err != nil {
						t.Fatalf("db=%s job=%d err=%v", dbName, jobID, err)
					}
					return resp, ok
				}

				if resp, ok := send("shop_a", 10, liveNow); !ok || resp == nil {
					t.Fatalf("shop_a call 1: want ok, got ok=%v", ok)
				}
				if resp, ok := send("shop_b", 20, liveNow); !ok || resp == nil {
					t.Fatalf("shop_b call 1: want ok, got ok=%v", ok)
				}
				// Extra call on shop_a in the same pause must repeat plain-OK (matches v3.13.23).
				if resp, ok := send("shop_a", 10, liveNow.Add(time.Second)); !ok || resp == nil {
					t.Fatalf("shop_a extra call 2 (MySQL Rows matched Info): want ok repeat, got ok=%v", ok)
				}
				// Wrong job_id on shop_a must still refuse.
				if _, ok := send("shop_a", 99, liveNow.Add(2*time.Second)); ok {
					t.Fatalf("shop_a unrecorded job_id=99 must refuse")
				}
				// LastInsertID != 0 answers once, refuses extra.
				if resp, ok := send("shop_c", 30, liveNow); !ok || okLastIDOf(resp) != 101 {
					t.Fatalf("shop_c call 1: want id=101, got ok=%v id=%d", ok, okLastIDOf(resp))
				}
				if _, ok := send("shop_c", 30, liveNow.Add(time.Second)); ok {
					t.Fatalf("shop_c extra call 2 (LastInsertID=101) must refuse")
				}
				// Non-status custom Info answers once, refuses extra.
				if _, ok := send("shop_d", 40, liveNow); !ok {
					t.Fatalf("shop_d call 1: want ok")
				}
				if _, ok := send("shop_d", 40, liveNow.Add(time.Second)); ok {
					t.Fatalf("shop_d extra call 2 (custom non-status Info) must refuse")
				}
			})
		}
	})
}
