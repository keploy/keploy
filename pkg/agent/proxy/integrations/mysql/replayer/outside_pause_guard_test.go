package replayer_test

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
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
	m.Spec.Metadata["type"] = "config"
	m.Spec.Metadata["database"] = "shop"
	m.TestModeInfo.Lifetime = models.LifetimeSession
	m.TestModeInfo.IsFiltered = false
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

		// An INSERT carrying a LastInsertID is data-bearing: a differing plain
		// number (qty=90219 vs 9) orders rather than refusing, claiming the
		// next unused recording of the present pause (id=1), and the subsequent
		// qty=9 calls claim the remaining unused recordings 2..4 in order.
		reqBadNum, dcBadNum := mkPauseExecLive(numsSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
			{Type: uint16(mysql.FieldTypeString), Value: liveNow.Format("2006-01-02 15:04:05.000000")},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(90219)},
		})
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqBadNum, mm, dcBadNum); err != nil || !ok || okLastIDOf(resp) != 1 {
			t.Fatalf("start nums qty=90219: want next unused id=1, got ok=%v id=%d err=%v miss=%s", ok, okLastIDOf(resp), err, miss)
		}
		// Remaining 3 own nums calls (qty=9) claim unused recordings 2..4 in order.
		for j := 2; j <= 4; j++ {
			reqNum, dcNum := mkPauseExecLive(numsSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "mailer"},
				{Type: uint16(mysql.FieldTypeString), Value: liveNow.Format("2006-01-02 15:04:05.000000")},
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(9)},
			})
			if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqNum, mm, dcNum); err != nil || !ok || okLastIDOf(resp) != uint64(j) {
				t.Fatalf("start nums own %d: want id=%d, got ok=%v id=%d err=%v miss=%s", j, j, ok, okLastIDOf(resp), err, miss)
			}
		}

		// At app start (before T1), an ordinary-table read with a boot-minted
		// UUID is answered (v3.13.23 / kit-start parity), while a recorded UUID
		// still returns its exact own row.
		ruDC := &wire.DecodeContext{Database: "shop", StmtIDToQuery: map[uint32]string{1: readUUIDSQL}}
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), nbExecReq(readUUIDSQL, "99999999-9999-4999-8999-999999999999"), mm, ruDC); err != nil || !ok || resp == nil {
			t.Fatalf("start multi-row readuuid boot-minted UUID must be answered at app start, got ok=%v resp=%v err=%v miss=%s", ok, resp, err, miss)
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
				// Never-recorded WHERE job_id = 99 (vs recorded 10) must be refused.
				if _, ok := send("shop_a", 99, liveNow.Add(2*time.Second)); ok {
					t.Fatalf("shop_a never-recorded job_id=99 must be refused")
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

func TestMySQL_OutsidePauseGuard_OwnerFilterTwoIDAndConcurrentRace(t *testing.T) {
	ctx := context.Background()
	const (
		partSQL = "INSERT INTO twoid_part_log(partition_id, ts, seq) VALUES (?, ?, ?)"
		uuidSQL = "INSERT INTO twoid_uuid_log(tenant, ts, seq) VALUES (?, ?, ?)"
		uuidA   = "11111111-1111-4111-8111-111111111111"
		uuidB   = "22222222-2222-4222-8222-222222222222"
	)
	recBase := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveBase := time.Date(2026, 12, 27, 12, 30, 0, 0, time.UTC)

	buildTwoIDPool := func(sqlText string, valA, valB any) []*models.Mock {
		var out []*models.Mock
		// Pause 0: +1..+4s (< T1 at 8..12s), Pause 1: +15..+18s (between T1 and T2 at 28..32s), Pause 2: +35..+38s (> T2).
		pauseOffsets := []time.Duration{1 * time.Second, 15 * time.Second, 35 * time.Second}
		for pIdx, off := range pauseOffsets {
			seqBase := int64(pIdx*20 + 5)
			idBase := uint64((pIdx + 1) * 100)
			recs := []struct {
				tag string
				val any
				seq int64
				id  uint64
			}{
				{"A1", valA, seqBase + 0, idBase + 1},
				{"A2", valA, seqBase + 1, idBase + 2},
				{"B1", valB, seqBase + 2, idBase + 11},
				{"B2", valB, seqBase + 3, idBase + 12},
			}
			for j, r := range recs {
				ts := recBase.Add(off + time.Duration(j)*time.Second)
				p0Type := uint16(mysql.FieldTypeLongLong)
				if _, isStr := r.val.(string); isStr {
					p0Type = uint16(mysql.FieldTypeString)
				}
				params := []mysql.Parameter{
					{Type: p0Type, Value: r.val},
					{Type: uint16(mysql.FieldTypeString), Value: ts.Format(time.RFC3339)},
					{Type: uint16(mysql.FieldTypeLongLong), Value: r.seq},
				}
				out = append(out, mkPauseExecMock(
					fmt.Sprintf("p%d-%s", pIdx, r.tag),
					sqlText,
					params,
					r.id,
					byte(j+1),
					0x0002,
					ts,
					nil,
				))
			}
		}
		return out
	}

	t.Run("twoid_part_and_uuid_writes_start_and_between_zero_swaps", func(t *testing.T) {
		cases := []struct {
			name    string
			sqlText string
			valA    any
			valB    any
		}{
			{"part_write", partSQL, int64(1), int64(2)},
			{"uuid_write", uuidSQL, uuidA, uuidB},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				pool := buildTwoIDPool(tc.sqlText, tc.valA, tc.valB)
				mm, t1, t2 := setupPauseManager(t, true, recBase, pool)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })

				for pIdx := 0; pIdx < 3; pIdx++ {
					switch pIdx {
					case 1:
						advanceToPause1(mm, true, t1, pool, recBase)
					case 2:
						advanceToPause2(mm, true, t2, pool, recBase)
					}
					seqBase := int64(pIdx*20 + 5)
					idBase := uint64((pIdx + 1) * 100)
					liveOrder := []struct {
						wantOwner string
						wantIDs   [2]uint64
						val       any
						seq       int64
					}{
						{"B", [2]uint64{idBase + 11, idBase + 12}, tc.valB, seqBase + 0},
						{"A", [2]uint64{idBase + 1, idBase + 2}, tc.valA, seqBase + 1},
						{"A", [2]uint64{idBase + 1, idBase + 2}, tc.valA, seqBase + 2},
						{"B", [2]uint64{idBase + 11, idBase + 12}, tc.valB, seqBase + 3},
					}
					seen := make(map[uint64]bool)
					for step, call := range liveOrder {
						ts := liveBase.Add(time.Duration(pIdx*20+step+1) * time.Second)
						p0Type := uint16(mysql.FieldTypeLongLong)
						if _, isStr := call.val.(string); isStr {
							p0Type = uint16(mysql.FieldTypeString)
						}
						req, dc := mkPauseExecLive(tc.sqlText, []mysql.Parameter{
							{Type: p0Type, Value: call.val},
							{Type: uint16(mysql.FieldTypeString), Value: ts.Format(time.RFC3339)},
							{Type: uint16(mysql.FieldTypeLongLong), Value: call.seq},
						})
						resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
						if err != nil {
							t.Fatalf("pause %d step %d (%s): err=%v", pIdx, step, call.wantOwner, err)
						}
						if !ok || resp == nil {
							t.Fatalf("pause %d step %d (%s): refused (want owner %s id in %v)", pIdx, step, call.wantOwner, call.wantOwner, call.wantIDs)
						}
						gotID := okLastIDOf(resp)
						if gotID != call.wantIDs[0] && gotID != call.wantIDs[1] {
							t.Fatalf("pause %d step %d (%s): swapped owner: got id=%d, want one of %v", pIdx, step, call.wantOwner, gotID, call.wantIDs)
						}
						if seen[gotID] {
							t.Fatalf("pause %d step %d: duplicate id=%d", pIdx, step, gotID)
						}
						seen[gotID] = true
					}
				}
			})
		}
	})

	t.Run("strong_constant_uuid_used_up_refuses_never_steals_other_owner", func(t *testing.T) {
		mA := mkPauseExecMock("p0-A1", uuidSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: uuidA},
			{Type: uint16(mysql.FieldTypeString), Value: recBase.Add(1 * time.Second).Format(time.RFC3339)},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)},
		}, 101, 1, 0x0002, recBase.Add(1*time.Second), nil)
		mB := mkPauseExecMock("p0-B1", uuidSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: uuidB},
			{Type: uint16(mysql.FieldTypeString), Value: recBase.Add(2 * time.Second).Format(time.RFC3339)},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(2)},
		}, 201, 2, 0x0002, recBase.Add(2*time.Second), nil)
		pool := []*models.Mock{mA, mB}
		mm, _, _ := setupPauseManager(t, true, recBase, pool)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })

		reqA1, dcA1 := mkPauseExecLive(uuidSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: uuidA},
			{Type: uint16(mysql.FieldTypeString), Value: liveBase.Add(1 * time.Second).Format(time.RFC3339)},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(10)},
		})
		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqA1, mm, dcA1)
		if err != nil || !ok || okLastIDOf(resp) != 101 {
			t.Fatalf("A call 1: got ok=%v id=%d err=%v, want id=101", ok, okLastIDOf(resp), err)
		}
		reqA2, dcA2 := mkPauseExecLive(uuidSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: uuidA},
			{Type: uint16(mysql.FieldTypeString), Value: liveBase.Add(2 * time.Second).Format(time.RFC3339)},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(11)},
		})
		resp, ok, _, err = replayer.MatchForTest(ctx, zap.NewNop(), reqA2, mm, dcA2)
		if err != nil || ok {
			t.Fatalf("A call 2 (used up): got ok=%v id=%d err=%v, want refused (never steal B)", ok, okLastIDOf(resp), err)
		}
	})

	t.Run("strong_raw_16byte_binary_owner_isolates_workers", func(t *testing.T) {
		const binSQL = "INSERT INTO twoid_bin_log(tenant_bin, ts, seq) VALUES (?, ?, ?)"
		binA := []byte{0x01, 0x00, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0x01}
		binB := []byte{0x02, 0x00, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0x02}
		pool := []*models.Mock{
			mkPauseExecMock("p0-A1", binSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeBLOB), Value: binA},
				{Type: uint16(mysql.FieldTypeString), Value: recBase.Add(1 * time.Second).Format(time.RFC3339)},
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(5)},
			}, 101, 1, 0x0002, recBase.Add(1*time.Second), nil),
			mkPauseExecMock("p0-B1", binSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeBLOB), Value: binB},
				{Type: uint16(mysql.FieldTypeString), Value: recBase.Add(2 * time.Second).Format(time.RFC3339)},
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(6)},
			}, 201, 2, 0x0002, recBase.Add(2*time.Second), nil),
		}
		mm, _, _ := setupPauseManager(t, true, recBase, pool)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })

		// Live B arrives with seq=5 (colliding with A1) -- raw 16-byte owner must still pick B1 (201).
		reqB, dcB := mkPauseExecLive(binSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeBLOB), Value: binB},
			{Type: uint16(mysql.FieldTypeString), Value: liveBase.Add(1 * time.Second).Format(time.RFC3339)},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(5)},
		})
		resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqB, mm, dcB)
		if err != nil || !ok || okLastIDOf(resp) != 201 {
			t.Fatalf("raw 16B binary owner: got ok=%v id=%d err=%v, want id=201", ok, okLastIDOf(resp), err)
		}
	})

	t.Run("weak_servable_present_pause_only_not_earlier_pause", func(t *testing.T) {
		const jobSQL = "INSERT INTO job_runs(worker, ts, n) VALUES (?, ?, ?)"
		p1TS := recBase.Add(15 * time.Second)
		p2TS := recBase.Add(35 * time.Second)
		pool := []*models.Mock{
			mkPauseExecMock("p1-n5", jobSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "worker-a"},
				{Type: uint16(mysql.FieldTypeString), Value: p1TS.Format(time.RFC3339)},
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(5)},
			}, 111, 1, 0x0002, p1TS, nil),
			mkPauseExecMock("p2-n6", jobSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "worker-a"},
				{Type: uint16(mysql.FieldTypeString), Value: p2TS.Format(time.RFC3339)},
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(6)},
			}, 222, 2, 0x0002, p2TS, nil),
		}
		mm, t1, t2 := setupPauseManager(t, true, recBase, pool)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
		advanceToPause1(mm, true, t1, pool, recBase)
		// Consume p1-n5 during Pause 1.
		req1, dc1 := mkPauseExecLive(jobSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "worker-a"},
			{Type: uint16(mysql.FieldTypeString), Value: liveBase.Add(1 * time.Second).Format(time.RFC3339)},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(5)},
		})
		if resp1, ok1, _, err1 := replayer.MatchForTest(ctx, zap.NewNop(), req1, mm, dc1); err1 != nil || !ok1 || okLastIDOf(resp1) != 111 {
			t.Fatalf("pause 1 consume: got ok=%v id=%d err=%v, want 111", ok1, okLastIDOf(resp1), err1)
		}
		// Advance to Pause 2 and send n=5 again -- servable must see only Pause 2's p2-n6 (222).
		advanceToPause2(mm, true, t2, pool, recBase)
		req2, dc2 := mkPauseExecLive(jobSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "worker-a"},
			{Type: uint16(mysql.FieldTypeString), Value: liveBase.Add(2 * time.Second).Format(time.RFC3339)},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(5)},
		})
		resp2, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), req2, mm, dc2)
		if err2 != nil || !ok2 || okLastIDOf(resp2) != 222 {
			t.Fatalf("pause 2 live n=5: got ok=%v id=%d err=%v, want 222", ok2, okLastIDOf(resp2), err2)
		}
	})

	t.Run("two_callers_same_moment_under_race", func(t *testing.T) {
		for round := 0; round < 20; round++ {
			pool := buildTwoIDPool(uuidSQL, uuidA, uuidB)
			mm, t1, _ := setupPauseManager(t, true, recBase, pool)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
			// Consume Pause 0 recordings during Pause 0 before advancing to Pause 1.
			for p0Idx, p0 := range []struct {
				uid string
				seq int64
			}{
				{uuidA, 10}, {uuidA, 11}, {uuidB, 12}, {uuidB, 13},
			} {
				r0, dc0 := mkPauseExecLive(uuidSQL, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: p0.uid},
					{Type: uint16(mysql.FieldTypeString), Value: liveBase.Add(time.Duration(p0Idx) * time.Second).Format(time.RFC3339)},
					{Type: uint16(mysql.FieldTypeLongLong), Value: p0.seq},
				})
				if _, ok0, miss0, err0 := replayer.MatchForTest(ctx, zap.NewNop(), r0, mm, dc0); err0 != nil || !ok0 {
					t.Fatalf("round %d pause 0 setup %d failed: ok=%v err=%v miss=%s", round, p0Idx, ok0, err0, miss0)
				}
			}
			advanceToPause1(mm, true, t1, pool, recBase)

			start := make(chan struct{})
			type res struct {
				ok  bool
				id  uint64
				err error
			}
			calls := []struct {
				wantIDs [2]uint64
				uid     string
				seq     int64
			}{
				{[2]uint64{211, 212}, uuidB, 25},
				{[2]uint64{211, 212}, uuidB, 26},
				{[2]uint64{201, 202}, uuidA, 27},
				{[2]uint64{201, 202}, uuidA, 28},
			}
			results := make([]res, len(calls))
			var wg sync.WaitGroup
			for i, c := range calls {
				wg.Add(1)
				go func(idx int, uid string, seq int64) {
					defer wg.Done()
					req, dc := mkPauseExecLive(uuidSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: uid},
						{Type: uint16(mysql.FieldTypeString), Value: liveBase.Add(time.Duration(idx+1) * time.Second).Format(time.RFC3339)},
						{Type: uint16(mysql.FieldTypeLongLong), Value: seq},
					})
					<-start
					resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					results[idx] = res{ok: ok, id: okLastIDOf(resp), err: err}
				}(i, c.uid, c.seq)
			}
			close(start)
			wg.Wait()

			seen := make(map[uint64]bool, len(calls))
			for i, r := range results {
				if r.err != nil || !r.ok {
					t.Fatalf("round %d caller %d: got ok=%v id=%d err=%v, want served", round, i, r.ok, r.id, r.err)
				}
				if r.id != calls[i].wantIDs[0] && r.id != calls[i].wantIDs[1] {
					t.Fatalf("round %d caller %d: swapped owner: got id=%d want one of %v", round, i, r.id, calls[i].wantIDs)
				}
				if seen[r.id] {
					t.Fatalf("round %d caller %d: double-claimed id=%d", round, i, r.id)
				}
				seen[r.id] = true
			}
		}
	})

	t.Run("negative_safety_where_rowkey_refused_and_insert_plain_int_orders", func(t *testing.T) {
		const constSQL = "INSERT INTO inv_counts(worker, ts, qty) VALUES (?, ?, ?)"
		const updSQL = "UPDATE inv_tickets SET owner = ? WHERE id = ?"
		p1TS := recBase.Add(15 * time.Second)
		pool := []*models.Mock{
			mkPauseExecMock("c1", constSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "w1"},
				{Type: uint16(mysql.FieldTypeString), Value: p1TS.Format(time.RFC3339)},
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(9)},
			}, 301, 1, 0x0002, p1TS, nil),
			mkPauseExecMock("c2", constSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "w1"},
				{Type: uint16(mysql.FieldTypeString), Value: p1TS.Add(time.Second).Format(time.RFC3339)},
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(9)},
			}, 302, 2, 0x0002, p1TS.Add(time.Second), nil),
			mkPauseExecMock("u1", updSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "alice"},
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)},
			}, 401, 1, 0x0002, p1TS.Add(2*time.Second), nil),
			mkPauseExecMock("u2", updSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "bob"},
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(2)},
			}, 402, 2, 0x0002, p1TS.Add(3*time.Second), nil),
		}
		mm, t1, _ := setupPauseManager(t, true, recBase, pool)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
		advanceToPause1(mm, true, t1, pool, recBase)

		// Data-bearing UPDATE with a never-recorded WHERE row-key id=9 must refuse.
		reqBadUpd, dcBadUpd := mkPauseExecLive(updSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "alice"},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(9)},
		})
		if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqBadUpd, mm, dcBadUpd); err != nil || ok {
			t.Fatalf("data-bearing UPDATE with changed WHERE id=9 must refuse, got ok=%v id=%d err=%v", ok, okLastIDOf(resp), err)
		}

		// Data-bearing INSERT with differing plain number qty=90219 takes the
		// next unused recording of the present pause (id=301), then qty=9
		// claims the remaining unused recording (id=302).
		reqIns1, dcIns1 := mkPauseExecLive(constSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "w1"},
			{Type: uint16(mysql.FieldTypeString), Value: liveBase.Add(1 * time.Second).Format(time.RFC3339)},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(90219)},
		})
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqIns1, mm, dcIns1); err != nil || !ok || okLastIDOf(resp) != 301 {
			t.Fatalf("data-bearing INSERT qty=90219: want id=301, got ok=%v id=%d err=%v miss=%s", ok, okLastIDOf(resp), err, miss)
		}
		reqIns2, dcIns2 := mkPauseExecLive(constSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "w1"},
			{Type: uint16(mysql.FieldTypeString), Value: liveBase.Add(2 * time.Second).Format(time.RFC3339)},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(9)},
		})
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqIns2, mm, dcIns2); err != nil || !ok || okLastIDOf(resp) != 302 {
			t.Fatalf("data-bearing INSERT qty=9: want id=302, got ok=%v id=%d err=%v miss=%s", ok, okLastIDOf(resp), err, miss)
		}
	})

	t.Run("all_uuid_recordings_spent_and_masked_suppressed_no_spin_2s_deadline", func(t *testing.T) {
		// Verify bounded termination (< 2s deadline) when all recordings of one
		// UUID are already spent in the store (both data-bearing and plain-OK)
		// and after a masked answer that suppresses exact matching, without
		// spinning or stealing another UUID's recording.
		const (
			dataSQL  = "INSERT INTO spent_data_jobs(tenant_uuid, ts, seq) VALUES (?, ?, ?)"
			plainSQL = "INSERT INTO spent_plain_jobs(tenant_uuid, ts, seq) VALUES (?, ?, ?)"
		)
		p1TS := recBase.Add(15 * time.Second)

		runCase := func(t *testing.T, sqlText string, withData bool, withMask bool) {
			t.Helper()
			var idA1, idA2, idB1 uint64
			if withData {
				idA1, idA2, idB1 = 501, 502, 601
			}
			var noise []string
			if withMask {
				noise = []string{`2026-12-2[67]T[0-9:]+Z`}
			}
			pool := []*models.Mock{
				mkPauseExecMock("sp-a1", sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: uuidA},
					{Type: uint16(mysql.FieldTypeString), Value: p1TS.Format(time.RFC3339)},
					{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)},
				}, idA1, 1, 0x0002, p1TS, noise),
				mkPauseExecMock("sp-a2", sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: uuidA},
					{Type: uint16(mysql.FieldTypeString), Value: p1TS.Add(time.Second).Format(time.RFC3339)},
					{Type: uint16(mysql.FieldTypeLongLong), Value: int64(2)},
				}, idA2, 2, 0x0002, p1TS.Add(time.Second), noise),
				mkPauseExecMock("sp-b1", sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: uuidB},
					{Type: uint16(mysql.FieldTypeString), Value: p1TS.Add(2 * time.Second).Format(time.RFC3339)},
					{Type: uint16(mysql.FieldTypeLongLong), Value: int64(3)},
				}, idB1, 3, 0x0002, p1TS.Add(2*time.Second), noise),
			}
			mm, t1, _ := setupPauseManager(t, true, recBase, pool)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
			advanceToPause1(mm, true, t1, pool, recBase)

			callWithDeadline := func(uid string, seq int64) (*mysql.Response, bool, error) {
				callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
				defer cancel()
				start := time.Now()
				req, dc := mkPauseExecLive(sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: uid},
					{Type: uint16(mysql.FieldTypeString), Value: liveBase.Add(time.Duration(seq) * time.Second).Format(time.RFC3339)},
					{Type: uint16(mysql.FieldTypeLongLong), Value: seq},
				})
				resp, ok, _, err := replayer.MatchForTest(callCtx, zap.NewNop(), req, mm, dc)
				if elapsed := time.Since(start); elapsed >= 2*time.Second || callCtx.Err() != nil {
					t.Fatalf("exceeded 2s deadline (elapsed=%v ctxErr=%v) for uid=%s seq=%d", elapsed, callCtx.Err(), uid, seq)
				}
				return resp, ok, err
			}

			// Spend both uuidA recordings.
			if _, ok, err := callWithDeadline(uuidA, 11); err != nil || !ok {
				t.Fatalf("uuidA call 1 failed: ok=%v err=%v", ok, err)
			}
			if _, ok, err := callWithDeadline(uuidA, 12); err != nil || !ok {
				t.Fatalf("uuidA call 2 failed: ok=%v err=%v", ok, err)
			}
			if withMask {
				// Simulate store-level suppression after a masked answer.
				mm.SetExactMatching(false)
			}

			// 3rd call for uuidA after all uuidA recordings are spent must finish
			// well under 2s and NEVER steal uuidB's recording.
			resp3, ok3, err3 := callWithDeadline(uuidA, 13)
			if err3 != nil {
				t.Fatalf("uuidA call 3 err=%v", err3)
			}
			if withData {
				if ok3 && okLastIDOf(resp3) == idB1 {
					t.Fatalf("uuidA call 3 STOLE uuidB recording id=%d", idB1)
				}
			} else if !ok3 {
				t.Fatalf("plain-OK uuidA call 3 must repeat own OK without spinning")
			} else if resp3 != nil && resp3.Header != nil && resp3.Header.Header != nil && resp3.Header.Header.SequenceID == 3 {
				t.Fatalf("plain-OK uuidA call 3 STOLE uuidB seq=3")
			}

			if withMask {
				mm.SetExactMatching(true)
			}
			// uuidB's recording must remain intact and servable.
			respB, okB, errB := callWithDeadline(uuidB, 14)
			if errB != nil || !okB {
				t.Fatalf("uuidB call 1 failed: ok=%v err=%v", okB, errB)
			}
			if withData && okLastIDOf(respB) != idB1 {
				t.Fatalf("uuidB call 1: want id=%d, got %d", idB1, okLastIDOf(respB))
			}
		}

		t.Run("data_bearing", func(t *testing.T) { runCase(t, dataSQL, true, false) })
		t.Run("data_bearing_after_masked_suppressed", func(t *testing.T) { runCase(t, dataSQL, true, true) })
		t.Run("plain_ok", func(t *testing.T) { runCase(t, plainSQL, false, false) })
		t.Run("plain_ok_after_masked_suppressed", func(t *testing.T) { runCase(t, plainSQL, false, true) })
	})

	t.Run("owner_filter_zero_false_empty_null_vs_one_aab", func(t *testing.T) {
		const sqlText = "INSERT INTO part_owner_jobs(owner_key, ts, seq) VALUES (?, ?, ?)"
		p1TS := recBase.Add(15 * time.Second)
		cases := []struct {
			name   string
			paramA mysql.Parameter
			paramB mysql.Parameter
		}{
			{
				name:   "int_0_vs_1",
				paramA: mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(0)},
				paramB: mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)},
			},
			{
				name:   "bool_false_vs_true",
				paramA: mysql.Parameter{Type: uint16(mysql.FieldTypeTiny), Value: false},
				paramB: mysql.Parameter{Type: uint16(mysql.FieldTypeTiny), Value: true},
			},
			{
				name:   "empty_string_vs_1",
				paramA: mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: ""},
				paramB: mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "1"},
			},
			{
				name:   "sql_null_vs_1",
				paramA: mysql.Parameter{Type: uint16(mysql.FieldTypeNULL), Value: nil},
				paramB: mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "1"},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				// Weak owner field A, A, B with B placed between A1 and A2:
				// A1 gets 701, A2 skips B (702) and gets 703, victim B gets 702.
				pool := []*models.Mock{
					mkPauseExecMock("ow-a1", sqlText, []mysql.Parameter{
						tc.paramA,
						{Type: uint16(mysql.FieldTypeString), Value: p1TS.Format(time.RFC3339)},
						{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)},
					}, 701, 1, 0x0002, p1TS, nil),
					mkPauseExecMock("ow-b1", sqlText, []mysql.Parameter{
						tc.paramB,
						{Type: uint16(mysql.FieldTypeString), Value: p1TS.Add(time.Second).Format(time.RFC3339)},
						{Type: uint16(mysql.FieldTypeLongLong), Value: int64(2)},
					}, 702, 2, 0x0002, p1TS.Add(time.Second), nil),
					mkPauseExecMock("ow-a2", sqlText, []mysql.Parameter{
						tc.paramA,
						{Type: uint16(mysql.FieldTypeString), Value: p1TS.Add(2 * time.Second).Format(time.RFC3339)},
						{Type: uint16(mysql.FieldTypeLongLong), Value: int64(3)},
					}, 703, 3, 0x0002, p1TS.Add(2*time.Second), nil),
				}
				mm, t1, _ := setupPauseManager(t, true, recBase, pool)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
				advanceToPause1(mm, true, t1, pool, recBase)

				call := func(owner mysql.Parameter, seq int64) (bool, uint64) {
					req, dc := mkPauseExecLive(sqlText, []mysql.Parameter{
						owner,
						{Type: uint16(mysql.FieldTypeString), Value: liveBase.Add(time.Duration(seq) * time.Second).Format(time.RFC3339)},
						{Type: uint16(mysql.FieldTypeLongLong), Value: seq},
					})
					resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					if err != nil {
						t.Fatalf("seq=%d err=%v", seq, err)
					}
					return ok, okLastIDOf(resp)
				}
				if ok, id := call(tc.paramA, 11); !ok || id != 701 {
					t.Fatalf("A1: want id=701, got ok=%v id=%d", ok, id)
				}
				if ok, id := call(tc.paramA, 12); !ok || id != 703 {
					t.Fatalf("A2: want own id=703 (never steal B=702), got ok=%v id=%d", ok, id)
				}
				if ok, id := call(tc.paramB, 13); !ok || id != 702 {
					t.Fatalf("B1: want own id=702, got ok=%v id=%d", ok, id)
				}

				// B-first ordering: B1 precedes A1, live A must still pick A1.
				poolBFirst := []*models.Mock{
					mkPauseExecMock("bf-b1", sqlText, []mysql.Parameter{
						tc.paramB,
						{Type: uint16(mysql.FieldTypeString), Value: p1TS.Format(time.RFC3339)},
						{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)},
					}, 712, 1, 0x0002, p1TS, nil),
					mkPauseExecMock("bf-a1", sqlText, []mysql.Parameter{
						tc.paramA,
						{Type: uint16(mysql.FieldTypeString), Value: p1TS.Add(time.Second).Format(time.RFC3339)},
						{Type: uint16(mysql.FieldTypeLongLong), Value: int64(2)},
					}, 711, 2, 0x0002, p1TS.Add(time.Second), nil),
				}
				mmBF, t1BF, _ := setupPauseManager(t, true, recBase, poolBFirst)
				mmBF.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
				advanceToPause1(mmBF, true, t1BF, poolBFirst, recBase)
				reqBF, dcBF := mkPauseExecLive(sqlText, []mysql.Parameter{
					tc.paramA,
					{Type: uint16(mysql.FieldTypeString), Value: liveBase.Add(14 * time.Second).Format(time.RFC3339)},
					{Type: uint16(mysql.FieldTypeLongLong), Value: int64(14)},
				})
				if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqBF, mmBF, dcBF); err != nil || !ok || okLastIDOf(resp) != 711 {
					t.Fatalf("B-first A1: want id=711, got ok=%v id=%d err=%v miss=%s", ok, okLastIDOf(resp), err, miss)
				}
			})
		}
	})

	t.Run("owner_filter_clock_like_account_ids_aab", func(t *testing.T) {
		const sqlText = "INSERT INTO acct_owner_jobs(account_id, ts, seq) VALUES (?, ?, ?)"
		p1TS := recBase.Add(15 * time.Second)
		cases := []struct {
			name   string
			paramA mysql.Parameter
			paramB mysql.Parameter
		}{
			{
				name:   "ten_digit_text_1_vs_2",
				paramA: mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "1987654321"},
				paramB: mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "2987654321"},
			},
			{
				name:   "ten_digit_int_1_vs_2",
				paramA: mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1987654321)},
				paramB: mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(2987654321)},
			},
			{
				name:   "thirteen_digit_text_1_vs_2",
				paramA: mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "1735000000000"},
				paramB: mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "2735000000000"},
			},
			{
				name:   "thirteen_digit_int_1_vs_2",
				paramA: mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1735000000000)},
				paramB: mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(2735000000000)},
			},
			{
				name:   "yyyymmdd_text_20260114_vs_20260115",
				paramA: mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "20260114"},
				paramB: mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "20260115"},
			},
			{
				name:   "yyyymmdd_int_20260114_vs_20260115",
				paramA: mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(20260114)},
				paramB: mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(20260115)},
			},
			{
				name:   "prefixed_epoch_text_acct_1_vs_2",
				paramA: mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "acct-1234567890"},
				paramB: mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "acct-2234567890"},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				// Weak owner field A, A, B with B placed between A1 and A2:
				// A1 gets 801, A2 skips B (802) and gets 803, victim B gets 802.
				pool := []*models.Mock{
					mkPauseExecMock("ac-a1", sqlText, []mysql.Parameter{
						tc.paramA,
						{Type: uint16(mysql.FieldTypeString), Value: p1TS.Format(time.RFC3339)},
						{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)},
					}, 801, 1, 0x0002, p1TS, nil),
					mkPauseExecMock("ac-b1", sqlText, []mysql.Parameter{
						tc.paramB,
						{Type: uint16(mysql.FieldTypeString), Value: p1TS.Add(time.Second).Format(time.RFC3339)},
						{Type: uint16(mysql.FieldTypeLongLong), Value: int64(2)},
					}, 802, 2, 0x0002, p1TS.Add(time.Second), nil),
					mkPauseExecMock("ac-a2", sqlText, []mysql.Parameter{
						tc.paramA,
						{Type: uint16(mysql.FieldTypeString), Value: p1TS.Add(2 * time.Second).Format(time.RFC3339)},
						{Type: uint16(mysql.FieldTypeLongLong), Value: int64(3)},
					}, 803, 3, 0x0002, p1TS.Add(2*time.Second), nil),
				}
				mm, t1, _ := setupPauseManager(t, true, recBase, pool)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
				advanceToPause1(mm, true, t1, pool, recBase)

				call := func(acct mysql.Parameter, seq int64) (bool, uint64) {
					req, dc := mkPauseExecLive(sqlText, []mysql.Parameter{
						acct,
						{Type: uint16(mysql.FieldTypeString), Value: liveBase.Add(time.Duration(seq) * time.Second).Format(time.RFC3339)},
						{Type: uint16(mysql.FieldTypeLongLong), Value: seq},
					})
					resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
					if err != nil {
						t.Fatalf("seq=%d err=%v", seq, err)
					}
					return ok, okLastIDOf(resp)
				}
				if ok, id := call(tc.paramA, 21); !ok || id != 801 {
					t.Fatalf("A1: want id=801, got ok=%v id=%d", ok, id)
				}
				if ok, id := call(tc.paramA, 22); !ok || id != 803 {
					t.Fatalf("A2: want own id=803 (never steal B=802), got ok=%v id=%d", ok, id)
				}
				if ok, id := call(tc.paramB, 23); !ok || id != 802 {
					t.Fatalf("B1: want own id=802, got ok=%v id=%d", ok, id)
				}

				// B-first ordering: B1 precedes A1, live A must still pick A1.
				poolBFirst := []*models.Mock{
					mkPauseExecMock("ac-bf-b1", sqlText, []mysql.Parameter{
						tc.paramB,
						{Type: uint16(mysql.FieldTypeString), Value: p1TS.Format(time.RFC3339)},
						{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)},
					}, 812, 1, 0x0002, p1TS, nil),
					mkPauseExecMock("ac-bf-a1", sqlText, []mysql.Parameter{
						tc.paramA,
						{Type: uint16(mysql.FieldTypeString), Value: p1TS.Add(time.Second).Format(time.RFC3339)},
						{Type: uint16(mysql.FieldTypeLongLong), Value: int64(2)},
					}, 811, 2, 0x0002, p1TS.Add(time.Second), nil),
				}
				mmBF, t1BF, _ := setupPauseManager(t, true, recBase, poolBFirst)
				mmBF.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
				advanceToPause1(mmBF, true, t1BF, poolBFirst, recBase)
				reqBF, dcBF := mkPauseExecLive(sqlText, []mysql.Parameter{
					tc.paramA,
					{Type: uint16(mysql.FieldTypeString), Value: liveBase.Add(24 * time.Second).Format(time.RFC3339)},
					{Type: uint16(mysql.FieldTypeLongLong), Value: int64(24)},
				})
				if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqBF, mmBF, dcBF); err != nil || !ok || okLastIDOf(resp) != 811 {
					t.Fatalf("B-first A1: want id=811, got ok=%v id=%d err=%v miss=%s", ok, okLastIDOf(resp), err, miss)
				}
			})
		}
	})

	t.Run("strict_off_orders_never_refuses_and_open_test_carries_data_outside_only", func(t *testing.T) {
		// (a1) With strict matching opted out (SetStrictMockWindowOptedOut(true)),
		// a multi-UUID write shape orders the matching owner first (901) and
		// never refuses even after all recordings for uuidA have been used.
		const strictOffSQL = "INSERT INTO strict_off_jobs(tenant_uuid, ts, seq) VALUES (?, ?, ?)"
		p1TS := recBase.Add(15 * time.Second)
		poolOff := []*models.Mock{
			mkPauseExecMock("so-b", strictOffSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: uuidB},
				{Type: uint16(mysql.FieldTypeString), Value: p1TS.Format(time.RFC3339)},
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(2)},
			}, 902, 1, 0x0002, p1TS, nil),
			mkPauseExecMock("so-a", strictOffSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: uuidA},
				{Type: uint16(mysql.FieldTypeString), Value: p1TS.Add(time.Second).Format(time.RFC3339)},
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)},
			}, 901, 2, 0x0002, p1TS.Add(time.Second), nil),
		}
		mmOff, t1Off, _ := setupPauseManager(t, true, recBase, poolOff)
		mmOff.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
		advanceToPause1(mmOff, true, t1Off, poolOff, recBase)
		mmOff.SetStrictMockWindowOptedOut(true)

		for seq := int64(1); seq <= 3; seq++ {
			req, dc := mkPauseExecLive(strictOffSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: uuidA},
				{Type: uint16(mysql.FieldTypeString), Value: liveBase.Add(time.Duration(seq) * time.Second).Format(time.RFC3339)},
				{Type: uint16(mysql.FieldTypeLongLong), Value: seq},
			})
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mmOff, dc)
			if err != nil || !ok || resp == nil {
				t.Fatalf("strict-off call %d must never refuse, got ok=%v err=%v miss=%s", seq, ok, err, miss)
			}
			if seq == 1 && okLastIDOf(resp) != 901 {
				t.Fatalf("strict-off call 1 must still order matching owner uuidA (901) before earlier uuidB (902), got id=%d", okLastIDOf(resp))
			}
		}

		// (a2) Inside an open test after a masked answer is served, exact matching
		// stays armed (never suppressed) so outside spent recordings are NOT
		// bypassed into cross-owner reuse.
		piiMock := mkPauseQueryMock("pii-masked-read", "SELECT email FROM users WHERE id=1", 0, 1, 0x0002, recBase.Add(29*time.Second), nil)
		piiMock.TestModeInfo.Lifetime = models.LifetimePerTest
		piiMock.TestModeInfo.IsFiltered = true
		piiMock.Spec.Metadata[models.PIIFieldsMetadataKey] = "response.email"
		poolSup := []*models.Mock{
			mkPauseExecMock("sup-a", strictOffSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: uuidA},
				{Type: uint16(mysql.FieldTypeString), Value: p1TS.Format(time.RFC3339)},
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)},
			}, 911, 1, 0x0002, p1TS, nil),
			mkPauseExecMock("sup-b", strictOffSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: uuidB},
				{Type: uint16(mysql.FieldTypeString), Value: p1TS.Add(time.Second).Format(time.RFC3339)},
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(2)},
			}, 912, 2, 0x0002, p1TS.Add(time.Second), nil),
		}
		mmSup, t1Sup, _ := setupPauseManager(t, true, recBase, poolSup)
		mmSup.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
		advanceToPause1(mmSup, true, t1Sup, poolSup, recBase)
		openTest2(mmSup, true, piiMock, recBase)
		piiReq, piiDC := mkPauseQueryLive("SELECT email FROM users WHERE id=1")
		if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), piiReq, mmSup, piiDC); err != nil || !ok {
			t.Fatalf("serve pii-masked read: ok=%v err=%v miss=%s", ok, err, miss)
		}
		if mmSup.ExactMatchingSuppressed() || !mmSup.ExactMatchingArmed() {
			t.Fatalf("serving masked answer must keep ExactMatchingArmed=true and ExactMatchingSuppressed=false")
		}
		for seq := int64(1); seq <= 3; seq++ {
			req, dc := mkPauseExecLive(strictOffSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: uuidA},
				{Type: uint16(mysql.FieldTypeString), Value: liveBase.Add(time.Duration(seq) * time.Second).Format(time.RFC3339)},
				{Type: uint16(mysql.FieldTypeLongLong), Value: seq},
			})
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mmSup, dc)
			if seq == 1 {
				if err != nil || !ok || resp == nil || okLastIDOf(resp) != 911 {
					t.Fatalf("first matching uuidA call after masked answer must serve sup-a (911): ok=%v id=%v err=%v miss=%s", ok, okLastIDOf(resp), err, miss)
				}
			} else if ok || resp != nil {
				t.Fatalf("call %d after sup-a spent must NOT steal foreign outside uuidB recording (sup-b), got ok=%v id=%v", seq, ok, okLastIDOf(resp))
			}
		}

		// (b) Inside an open test, "carries data" is evaluated strictly over
		// outside recordings, never over the open test's own data-bearing
		// recording even when the open test has a same-shape data-bearing write.
		const hbSQL = "INSERT INTO bg_events_iso(worker, seen_at, seq) VALUES (?, ?, ?)"
		hb1 := mkPauseExecMock("hb-iso-1", hbSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "bg-main"},
			{Type: uint16(mysql.FieldTypeString), Value: recBase.Add(1 * time.Second).Format(time.RFC3339)},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)},
		}, 0, 1, 0x0002, recBase.Add(1*time.Second), nil)
		hb2 := mkPauseExecMock("hb-iso-2", hbSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "bg-main"},
			{Type: uint16(mysql.FieldTypeString), Value: p1TS.Format(time.RFC3339)},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(2)},
		}, 0, 2, 0x0002, p1TS, nil)
		ownTS := recBase.Add(29 * time.Second).Format(time.RFC3339)
		ownData := mkPauseExecMock("t2-own-data", hbSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "test-own"},
			{Type: uint16(mysql.FieldTypeString), Value: ownTS},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(10)},
		}, 999, 3, 0x0002, recBase.Add(29*time.Second), nil)
		ownData.TestModeInfo.Lifetime = models.LifetimePerTest
		ownData.TestModeInfo.IsFiltered = true

		poolHB := []*models.Mock{hb1, hb2}
		mmHB, t1HB, _ := setupPauseManager(t, true, recBase, poolHB)
		mmHB.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
		advanceToPause1(mmHB, true, t1HB, poolHB, recBase)
		openTest2(mmHB, true, ownData, recBase)

		// First the open test consumes its own same-shape data-bearing mock (id=999).
		reqOwn, dcOwn := mkPauseExecLive(hbSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "test-own"},
			{Type: uint16(mysql.FieldTypeString), Value: ownTS},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(10)},
		})
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqOwn, mmHB, dcOwn); err != nil || !ok || okLastIDOf(resp) != 999 {
			t.Fatalf("open-test own data-bearing call: want id=999, got ok=%v id=%d err=%v miss=%s", ok, okLastIDOf(resp), err, miss)
		}

		// Background heartbeat inside the still-open test must still answer plain OK
		// because carries-data is checked only over outside recordings.
		reqHB, dcHB := mkPauseExecLive(hbSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "bg-main"},
			{Type: uint16(mysql.FieldTypeString), Value: liveBase.Add(5 * time.Second).Format(time.RFC3339)},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(9)},
		})
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqHB, mmHB, dcHB); err != nil || !ok || resp == nil || okLastIDOf(resp) != 0 {
			t.Fatalf("open-test outside plain-OK heartbeat must answer plain OK despite own same-shape data-bearing mock: ok=%v id=%d err=%v miss=%s", ok, okLastIDOf(resp), err, miss)
		}
	})

	t.Run("owner_filter_72_fields_constant_uuid_50_runs_deterministic", func(t *testing.T) {
		// 72-parameter prepared write with the constant owner UUID at slot 71
		// (past any 64-field cutoff) and a live timestamp at slot 70. MySQL
		// indexes all slots deterministically 0..n-1 with no truncation, so
		// across 50 runs two recordings always select the first matching owner.
		var cols, phs strings.Builder
		for i := 0; i < 72; i++ {
			if i > 0 {
				cols.WriteString(", ")
				phs.WriteString(", ")
			}
			fmt.Fprintf(&cols, "c%d", i)
			phs.WriteByte('?')
		}
		wideSQL := fmt.Sprintf("INSERT INTO wide_72_events(%s) VALUES (%s)", cols.String(), phs.String())
		makeWideParams := func(ownerUUID string, ts time.Time, seq int) []mysql.Parameter {
			ps := make([]mysql.Parameter, 72)
			for i := 0; i < 70; i++ {
				ps[i] = mysql.Parameter{
					Type:  uint16(mysql.FieldTypeString),
					Value: fmt.Sprintf("v%02d", i),
				}
			}
			ps[70] = mysql.Parameter{
				Type:  uint16(mysql.FieldTypeString),
				Value: ts.Format(time.RFC3339),
			}
			ps[71] = mysql.Parameter{
				Type:  uint16(mysql.FieldTypeString),
				Value: ownerUUID,
			}
			_ = seq
			return ps
		}
		p1TS := recBase.Add(15 * time.Second)
		for run := 0; run < 50; run++ {
			recA := mkPauseExecMock("wide-a", wideSQL, makeWideParams(uuidA, p1TS, run), 7201, 1, 0x0002, p1TS, nil)
			recB := mkPauseExecMock("wide-b", wideSQL, makeWideParams(uuidB, p1TS.Add(time.Second), run), 7202, 2, 0x0002, p1TS.Add(time.Second), nil)
			var pool []*models.Mock
			if run%2 == 0 {
				pool = []*models.Mock{recA, recB}
			} else {
				pool = []*models.Mock{recB, recA}
			}
			mm, t1, _ := setupPauseManager(t, true, recBase, pool)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
			advanceToPause1(mm, true, t1, pool, recBase)

			req, dc := mkPauseExecLive(wideSQL, makeWideParams(uuidA, liveBase.Add(time.Duration(run+1)*time.Second), run))
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			if err != nil || !ok || okLastIDOf(resp) != 7201 {
				t.Fatalf("run %d (order=%d): want first owner recording id=7201, got ok=%v id=%d err=%v miss=%s",
					run, run%2, ok, okLastIDOf(resp), err, miss)
			}
		}
	})
}

func TestMySQL_OutsidePauseGuard_CrossedUnclearWeakOpenSafetyAndSpill(t *testing.T) {
	ctx := context.WithValue(context.Background(), models.ClientConnectionIDKey, "c1")
	recBase := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	liveBase := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	p1TS := recBase.Add(15 * time.Second)

	t.Run("crossed_unclear_columns_never_refuse_text_and_prepared", func(t *testing.T) {
		const prepSQL = "INSERT INTO app_logs(thread_name, message) VALUES (?, ?)"
		for _, isText := range []bool{true, false} {
			mode := "prepared"
			if isText {
				mode = "text"
			}
			t.Run(mode, func(t *testing.T) {
				mk := func(name, thread, msg string, id uint64, ts time.Time) *models.Mock {
					if isText {
						q := fmt.Sprintf("INSERT INTO app_logs(thread_name, message) VALUES ('%s', '%s')", thread, msg)
						return mkPauseQueryMock(name, q, id, 1, 0x0002, ts, nil)
					}
					return mkPauseExecMock(name, prepSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: thread},
						{Type: uint16(mysql.FieldTypeString), Value: msg},
					}, id, 1, 0x0002, ts, nil)
				}
				pool := []*models.Mock{
					mk("log-1", "pool-1-thread-1", "Loaded twelve pricing rules from catalog", 101, p1TS),
					mk("log-2", "pool-1-thread-2", "Opened connection pool for reporting schema", 102, p1TS.Add(time.Second)),
				}
				mm, t1, _ := setupPauseManager(t, true, recBase, pool)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
				advanceToPause1(mm, true, t1, pool, recBase)

				var req mysql.Request
				var dc *wire.DecodeContext
				if isText {
					req, dc = mkPauseQueryLive("INSERT INTO app_logs(thread_name, message) VALUES ('pool-1-thread-1', 'Opened connection pool for reporting schema')")
				} else {
					req, dc = mkPauseExecLive(prepSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "pool-1-thread-1"},
						{Type: uint16(mysql.FieldTypeString), Value: "Opened connection pool for reporting schema"},
					})
				}
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil || !ok || (okLastIDOf(resp) != 101 && okLastIDOf(resp) != 102) {
					t.Fatalf("%s crossed unclear write must answer unused recording (101 or 102), got ok=%v id=%d err=%v miss=%s",
						mode, ok, okLastIDOf(resp), err, miss)
				}
			})
		}
	})

	t.Run("weak_field_sequential_and_concurrent_never_refuse", func(t *testing.T) {
		const sqlText = "INSERT INTO retry_jobs(worker, retry_count, ts) VALUES (?, ?, ?)"
		// Sequential: r1=('w1', 1, T1) used -> live ('w1', 1, L2) must claim unused r2=('w1', 2, T2).
		poolSeq := []*models.Mock{
			mkPauseExecMock("rj-1", sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "w1"},
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)},
				{Type: uint16(mysql.FieldTypeString), Value: p1TS.Format(time.RFC3339)},
			}, 101, 1, 0x0002, p1TS, nil),
			mkPauseExecMock("rj-2", sqlText, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "w1"},
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(2)},
				{Type: uint16(mysql.FieldTypeString), Value: p1TS.Add(time.Second).Format(time.RFC3339)},
			}, 102, 2, 0x0002, p1TS.Add(time.Second), nil),
		}
		mmSeq, t1Seq, _ := setupPauseManager(t, true, recBase, poolSeq)
		mmSeq.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
		advanceToPause1(mmSeq, true, t1Seq, poolSeq, recBase)

		req1, dc1 := mkPauseExecLive(sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "w1"},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)},
			{Type: uint16(mysql.FieldTypeString), Value: liveBase.Add(time.Second).Format(time.RFC3339)},
		})
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req1, mmSeq, dc1); err != nil || !ok || okLastIDOf(resp) != 101 {
			t.Fatalf("sequential call 1: want id=101, got ok=%v id=%d err=%v miss=%s", ok, okLastIDOf(resp), err, miss)
		}
		req2, dc2 := mkPauseExecLive(sqlText, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "w1"},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)},
			{Type: uint16(mysql.FieldTypeString), Value: liveBase.Add(2 * time.Second).Format(time.RFC3339)},
		})
		if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req2, mmSeq, dc2); err != nil || !ok || okLastIDOf(resp) != 102 {
			t.Fatalf("sequential call 2 on weak retry_count must claim unused r2 (102), got ok=%v id=%d err=%v miss=%s", ok, okLastIDOf(resp), err, miss)
		}

		// Concurrent under -race: two callers with ('w1', 1) race -> both succeed with distinct IDs {101, 102}.
		for round := 0; round < 10; round++ {
			poolConc := []*models.Mock{
				mkPauseExecMock("rjc-1", sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "w1"},
					{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)},
					{Type: uint16(mysql.FieldTypeString), Value: p1TS.Format(time.RFC3339)},
				}, 101, 1, 0x0002, p1TS, nil),
				mkPauseExecMock("rjc-2", sqlText, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "w1"},
					{Type: uint16(mysql.FieldTypeLongLong), Value: int64(2)},
					{Type: uint16(mysql.FieldTypeString), Value: p1TS.Add(time.Second).Format(time.RFC3339)},
				}, 102, 2, 0x0002, p1TS.Add(time.Second), nil),
			}
			mmC, t1C, _ := setupPauseManager(t, true, recBase, poolConc)
			mmC.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
			advanceToPause1(mmC, true, t1C, poolConc, recBase)

			var wg sync.WaitGroup
			start := make(chan struct{})
			ids := make([]uint64, 2)
			oks := make([]bool, 2)
			errs := make([]error, 2)
			for g := 0; g < 2; g++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					cCtx := context.WithValue(context.Background(), models.ClientConnectionIDKey, fmt.Sprintf("c%d", idx+1))
					req, dc := mkPauseExecLive(sqlText, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "w1"},
						{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)},
						{Type: uint16(mysql.FieldTypeString), Value: liveBase.Add(time.Duration(idx+1) * time.Second).Format(time.RFC3339)},
					})
					<-start
					resp, ok, _, err := replayer.MatchForTest(cCtx, zap.NewNop(), req, mmC, dc)
					oks[idx] = ok
					errs[idx] = err
					ids[idx] = okLastIDOf(resp)
				}(g)
			}
			close(start)
			wg.Wait()
			if errs[0] != nil || errs[1] != nil || !oks[0] || !oks[1] {
				t.Fatalf("round %d concurrent weak race refused: oks=%v ids=%v errs=%v", round, oks, ids, errs)
			}
			if (ids[0] == ids[1]) || (ids[0] != 101 && ids[0] != 102) || (ids[1] != 101 && ids[1] != 102) {
				t.Fatalf("round %d concurrent weak race duplicate/wrong ids=%v, want {101,102}", round, ids)
			}
		}
	})

	t.Run("open_test_plain_ok_refuses_expiry_rowkey_never_int_third_word_and_const_date_id", func(t *testing.T) {
		openWith := func(t *testing.T, pool []*models.Mock) *proxy.MockManager {
			t.Helper()
			mm, t1, t2 := setupPauseManager(t, true, recBase, pool)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
			advanceToPause1(mm, true, t1, pool, recBase)
			openTest2(mm, true, t2, recBase)
			return mm
		}

		// (a) Expiry-column clock mismatch inside open test must REFUSE.
		const expSQL = "UPDATE tokens_ot SET expires_at=? WHERE kind='session'"
		mmExp := openWith(t, []*models.Mock{
			mkPauseExecMock("exp-1", expSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "2026-12-26 10:00:01"}}, 0, 1, 0x0002, recBase.Add(time.Second), nil),
			mkPauseExecMock("exp-2", expSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "2026-12-26 10:00:15"}}, 0, 2, 0x0002, p1TS, nil),
		})
		reqExp, dcExp := mkPauseExecLive(expSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "2099-01-01 00:00:00"}})
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqExp, mmExp, dcExp); err != nil || ok {
			t.Fatalf("open-test expiry clock mismatch must refuse, got ok=%v err=%v", ok, err)
		}

		// (b) WHERE row-key change inside open test must REFUSE.
		const rkSQL = "UPDATE sessions_ot SET seen_at=? WHERE id=?"
		mmRK := openWith(t, []*models.Mock{
			mkPauseExecMock("rk-1", rkSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "2026-12-26 10:00:01"},
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)},
			}, 0, 1, 0x0002, recBase.Add(time.Second), nil),
			mkPauseExecMock("rk-2", rkSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "2026-12-26 10:00:15"},
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(2)},
			}, 0, 2, 0x0002, p1TS, nil),
		})
		reqRK, dcRK := mkPauseExecLive(rkSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-27 10:00:01"},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(999)},
		})
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqRK, mmRK, dcRK); err != nil || ok {
			t.Fatalf("open-test WHERE row-key change must refuse, got ok=%v err=%v", ok, err)
		}

		// (c) Never-recorded single-column plain-int INSERT with real pause schedule must REFUSE inside open test.
		const logSQL = "INSERT INTO log_ot(id) VALUES (?)"
		mmLog := openWith(t, []*models.Mock{
			mkPauseExecMock("log-1", logSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1600001)}}, 0, 1, 0x0002, recBase.Add(time.Second), nil),
			mkPauseExecMock("log-2", logSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1600002)}}, 0, 2, 0x0002, p1TS, nil),
		})
		reqLog, dcLog := mkPauseExecLive(logSQL, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: int64(8000001)}})
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqLog, mmLog, dcLog); err != nil || ok {
			t.Fatalf("open-test never-recorded plain-int INSERT must refuse, got ok=%v err=%v", ok, err)
		}

		// (d) Arbitrary third non-clock string mutation inside open test must REFUSE.
		const wordSQL = "INSERT INTO audit_ot(actor, action) VALUES (?, ?)"
		mmWord := openWith(t, []*models.Mock{
			mkPauseExecMock("w-1", wordSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "bg"},
				{Type: uint16(mysql.FieldTypeString), Value: "alpha"},
			}, 0, 1, 0x0002, recBase.Add(time.Second), nil),
			mkPauseExecMock("w-2", wordSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "bg"},
				{Type: uint16(mysql.FieldTypeString), Value: "beta"},
			}, 0, 2, 0x0002, p1TS, nil),
		})
		reqWord, dcWord := mkPauseExecLive(wordSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "bg"},
			{Type: uint16(mysql.FieldTypeString), Value: "unrecorded-test-mutation"},
		})
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqWord, mmWord, dcWord); err != nil || ok {
			t.Fatalf("open-test third arbitrary word mutation must refuse, got ok=%v err=%v", ok, err)
		}

		// (e) Constant YYYYMMDD account ID mismatch inside open test must REFUSE.
		const acctSQL = "UPDATE acct_ot SET seen_at=? WHERE acct_code=?"
		mmAcct := openWith(t, []*models.Mock{
			mkPauseExecMock("ac-1", acctSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "2026-12-26 10:00:01"},
				{Type: uint16(mysql.FieldTypeString), Value: "20260114"},
			}, 0, 1, 0x0002, recBase.Add(time.Second), nil),
			mkPauseExecMock("ac-2", acctSQL, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "2026-12-26 10:00:15"},
				{Type: uint16(mysql.FieldTypeString), Value: "20260114"},
			}, 0, 2, 0x0002, p1TS, nil),
		})
		reqAcct, dcAcct := mkPauseExecLive(acctSQL, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "2026-12-27 10:00:01"},
			{Type: uint16(mysql.FieldTypeString), Value: "20260115"},
		})
		if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), reqAcct, mmAcct, dcAcct); err != nil || ok {
			t.Fatalf("open-test constant YYYYMMDD account ID mismatch must refuse, got ok=%v err=%v", ok, err)
		}
	})

	t.Run("open_test_bg_heartbeat_before_unused_own_same_shape_data_mock", func(t *testing.T) {
		const prepSQL = "INSERT INTO bg_interleave(worker, seen_at, seq) VALUES (?, ?, ?)"
		for _, isText := range []bool{true, false} {
			mode := "prepared"
			if isText {
				mode = "text"
			}
			t.Run(mode, func(t *testing.T) {
				mkRec := func(name, worker, tsStr string, seq int64, id uint64, ts time.Time) *models.Mock {
					if isText {
						q := fmt.Sprintf("INSERT INTO bg_interleave(worker, seen_at, seq) VALUES ('%s', '%s', %d)", worker, tsStr, seq)
						return mkPauseQueryMock(name, q, id, 1, 0x0002, ts, nil)
					}
					return mkPauseExecMock(name, prepSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: worker},
						{Type: uint16(mysql.FieldTypeString), Value: tsStr},
						{Type: uint16(mysql.FieldTypeLongLong), Value: seq},
					}, id, 1, 0x0002, ts, nil)
				}
				mkLive := func(worker, tsStr string, seq int64) (mysql.Request, *wire.DecodeContext) {
					if isText {
						return mkPauseQueryLive(fmt.Sprintf("INSERT INTO bg_interleave(worker, seen_at, seq) VALUES ('%s', '%s', %d)", worker, tsStr, seq))
					}
					return mkPauseExecLive(prepSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: worker},
						{Type: uint16(mysql.FieldTypeString), Value: tsStr},
						{Type: uint16(mysql.FieldTypeLongLong), Value: seq},
					})
				}

				hb1 := mkRec("il-hb-1", "bg-main", recBase.Add(time.Second).Format(time.RFC3339), 1, 0, recBase.Add(time.Second))
				hb2 := mkRec("il-hb-2", "bg-main", p1TS.Format(time.RFC3339), 2, 0, p1TS)
				ownTS := recBase.Add(29 * time.Second).Format(time.RFC3339)
				ownData := mkRec("il-t2-own", "test-own", ownTS, 10, 999, recBase.Add(29*time.Second))
				ownData.TestModeInfo.Lifetime = models.LifetimePerTest
				ownData.TestModeInfo.IsFiltered = true

				pool := []*models.Mock{hb1, hb2}
				mm, t1, _ := setupPauseManager(t, true, recBase, pool)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
				advanceToPause1(mm, true, t1, pool, recBase)
				openTest2(mm, true, ownData, recBase)

				// Send background heartbeat FIRST while ownData is still UNUSED.
				reqHB, dcHB := mkLive("bg-main", liveBase.Add(5*time.Second).Format(time.RFC3339), 9)
				if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqHB, mm, dcHB); err != nil || !ok || resp == nil || okLastIDOf(resp) != 0 {
					t.Fatalf("%s bg heartbeat before unused ownData must answer plain OK: ok=%v id=%d err=%v miss=%s",
						mode, ok, okLastIDOf(resp), err, miss)
				}
				// Own test's same-shape data-bearing mock must remain intact and serve id=999.
				reqOwn, dcOwn := mkLive("test-own", ownTS, 10)
				if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqOwn, mm, dcOwn); err != nil || !ok || okLastIDOf(resp) != 999 {
					t.Fatalf("%s own data-bearing call after bg heartbeat: want id=999, got ok=%v id=%d err=%v miss=%s",
						mode, ok, okLastIDOf(resp), err, miss)
				}
			})
		}
	})

	t.Run("strict_bypass_preserves_owner_order_when_all_spent", func(t *testing.T) {
		const (
			uuidA = "11111111-aaaa-4111-8111-111111111111"
			uuidB = "22222222-bbbb-4222-8222-222222222222"
			sqlT  = "INSERT INTO strict_ord_jobs(tenant_uuid, ts, seq) VALUES (?, ?, ?)"
		)
		pool := []*models.Mock{
			mkPauseExecMock("sord-b", sqlT, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: uuidB},
				{Type: uint16(mysql.FieldTypeString), Value: p1TS.Format(time.RFC3339)},
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(2)},
			}, 902, 1, 0x0002, p1TS, nil),
			mkPauseExecMock("sord-a", sqlT, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: uuidA},
				{Type: uint16(mysql.FieldTypeString), Value: p1TS.Add(time.Second).Format(time.RFC3339)},
				{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1)},
			}, 901, 2, 0x0002, p1TS.Add(time.Second), nil),
		}
		mm, t1, _ := setupPauseManager(t, true, recBase, pool)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
		advanceToPause1(mm, true, t1, pool, recBase)
		mm.SetStrictMockWindowOptedOut(true)

		for seq := int64(1); seq <= 3; seq++ {
			req, dc := mkPauseExecLive(sqlT, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: uuidA},
				{Type: uint16(mysql.FieldTypeString), Value: liveBase.Add(time.Duration(seq) * time.Second).Format(time.RFC3339)},
				{Type: uint16(mysql.FieldTypeLongLong), Value: seq},
			})
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			if err != nil || !ok || resp == nil {
				t.Fatalf("strict-off call %d refused: ok=%v err=%v miss=%s", seq, ok, err, miss)
			}
			if seq == 3 && okLastIDOf(resp) != 901 {
				t.Fatalf("strict-off call 3 (all spent) must preserve matching owner uuidA (901), got id=%d", okLastIDOf(resp))
			}
		}
	})
}

func okAffectedRowsOf(resp *mysql.Response) uint64 {
	if resp == nil {
		return 0
	}
	okp, ok := resp.Message.(*mysql.OKPacket)
	if !ok || okp == nil {
		return 0
	}
	return okp.AffectedRows
}

// TestMySQL_OutsidePauseGuard_OpenTestOwnWriteWinsOverOutside proves that inside
// an open test, an unused own write with a moved clock wins over outside-every-test
// recordings of the same SQL shape (both for affected-row counts and AUTO_INCREMENT
// insert IDs, text and prepared).
func TestMySQL_OutsidePauseGuard_OpenTestOwnWriteWinsOverOutside(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	liveBase := recBase.Add(24 * time.Hour)
	p1TS := recBase.Add(15 * time.Second)
	t2TS := recBase.Add(29 * time.Second)

	t.Run("run1_outbox_claim_own_affected_rows_wins", func(t *testing.T) {
		const prepSQL = "UPDATE outbox SET claimed_at = ? WHERE state = 'queued'"
		for _, isText := range []bool{true, false} {
			mode := "prepared"
			if isText {
				mode = "text"
			}
			t.Run(mode, func(t *testing.T) {
				mkRec := func(name, tsStr string, affected uint64, recAt time.Time) *models.Mock {
					var m *models.Mock
					if isText {
						q := fmt.Sprintf("UPDATE outbox SET claimed_at = '%s' WHERE state = 'queued'", tsStr)
						m = mkPauseQueryMock(name, q, 0, 1, 0x0002, recAt, nil)
					} else {
						m = mkPauseExecMock(name, prepSQL, []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeString), Value: tsStr},
						}, 0, 1, 0x0002, recAt, nil)
					}
					m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).AffectedRows = affected
					return m
				}
				mkLive := func(tsStr string) (mysql.Request, *wire.DecodeContext) {
					if isText {
						return mkPauseQueryLive(fmt.Sprintf("UPDATE outbox SET claimed_at = '%s' WHERE state = 'queued'", tsStr))
					}
					return mkPauseExecLive(prepSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: tsStr},
					})
				}

				out1 := mkRec("outbox-gap-1", recBase.Add(time.Second).Format("2006-01-02 15:04:05"), 0, recBase.Add(time.Second))
				out2 := mkRec("outbox-gap-2", p1TS.Format("2006-01-02 15:04:05"), 0, p1TS)
				own := mkRec("outbox-t2-own", t2TS.Format("2006-01-02 15:04:05"), 1, t2TS)
				own.TestModeInfo.Lifetime = models.LifetimePerTest
				own.TestModeInfo.IsFiltered = true

				pool := []*models.Mock{out1, out2}
				mm, t1, _ := setupPauseManager(t, true, recBase, pool)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
				advanceToPause1(mm, true, t1, pool, recBase)
				openTest2(mm, true, own, recBase)

				req, dc := mkLive(liveBase.Add(29 * time.Second).Format("2006-01-02 15:04:05"))
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil || !ok || resp == nil {
					t.Fatalf("%s outbox claim inside test 2 failed: ok=%v err=%v miss=%s", mode, ok, err, miss)
				}
				if got := okAffectedRowsOf(resp); got != 1 {
					t.Fatalf("%s outbox claim inside test 2: want own AffectedRows=1, got %d (outside recording stole own write)", mode, got)
				}
			})
		}
	})

	t.Run("run2_job_runs_own_auto_increment_id_wins", func(t *testing.T) {
		const prepSQL = "INSERT INTO job_runs(job, started_at) VALUES ('sync', ?)"
		for _, isText := range []bool{true, false} {
			mode := "prepared"
			if isText {
				mode = "text"
			}
			t.Run(mode, func(t *testing.T) {
				mkRec := func(name, tsStr string, lastID uint64, recAt time.Time) *models.Mock {
					if isText {
						q := fmt.Sprintf("INSERT INTO job_runs(job, started_at) VALUES ('sync', '%s')", tsStr)
						return mkPauseQueryMock(name, q, lastID, 1, 0x0002, recAt, nil)
					}
					return mkPauseExecMock(name, prepSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: tsStr},
					}, lastID, 1, 0x0002, recAt, nil)
				}
				mkLive := func(tsStr string) (mysql.Request, *wire.DecodeContext) {
					if isText {
						return mkPauseQueryLive(fmt.Sprintf("INSERT INTO job_runs(job, started_at) VALUES ('sync', '%s')", tsStr))
					}
					return mkPauseExecLive(prepSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: tsStr},
					})
				}

				gap1 := mkRec("jobrun-gap-1", recBase.Add(time.Second).Format("2006-01-02 15:04:05"), 49, recBase.Add(time.Second))
				gap2 := mkRec("jobrun-gap-2", p1TS.Format("2006-01-02 15:04:05"), 50, p1TS)
				own := mkRec("jobrun-t2-own", t2TS.Format("2006-01-02 15:04:05"), 51, t2TS)
				own.TestModeInfo.Lifetime = models.LifetimePerTest
				own.TestModeInfo.IsFiltered = true

				pool := []*models.Mock{gap1, gap2}
				mm, t1, _ := setupPauseManager(t, true, recBase, pool)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
				advanceToPause1(mm, true, t1, pool, recBase)
				openTest2(mm, true, own, recBase)

				req, dc := mkLive(liveBase.Add(29 * time.Second).Format("2006-01-02 15:04:05"))
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil || !ok || resp == nil {
					t.Fatalf("%s job_runs insert inside test 2 failed: ok=%v err=%v miss=%s", mode, ok, err, miss)
				}
				if got := okLastIDOf(resp); got != 51 {
					t.Fatalf("%s job_runs insert inside test 2: want own LastInsertID=51, got %d (unused gap recording stole own write)", mode, got)
				}
			})
		}
	})

	t.Run("spilled_bg_write_served_end_to_end_inside_open_test", func(t *testing.T) {
		mkSpilled := func(name, tsStr string, recAt time.Time) *models.Mock {
			m := mkPauseQueryMock(name, fmt.Sprintf("UPDATE bg_spilled SET seen_at = '%s' WHERE worker = 'bg'", tsStr), 0, 1, 0x0002, recAt, nil)
			m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).AffectedRows = 0
			saved := m.Spec.MySQLResponses
			m.Spec.MySQLResponses = nil
			m.SetResponsePayloadHydrator(func() (models.SpilledResponse, error) {
				return models.SpilledResponse{MySQL: saved}, nil
			})
			return m
		}
		sp1 := mkSpilled("sp-hb-1", recBase.Add(time.Second).Format("2006-01-02 15:04:05"), recBase.Add(time.Second))
		sp2 := mkSpilled("sp-hb-2", p1TS.Format("2006-01-02 15:04:05"), p1TS)
		mm, t1, t2 := setupPauseManager(t, true, recBase, []*models.Mock{sp1, sp2})
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveBase, true })
		advanceToPause1(mm, true, t1, []*models.Mock{sp1, sp2}, recBase)
		openTest2(mm, true, t2, recBase)

		req, dc := mkPauseQueryLive(fmt.Sprintf("UPDATE bg_spilled SET seen_at = '%s' WHERE worker = 'bg'", liveBase.Add(5*time.Second).Format("2006-01-02 15:04:05")))
		resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
		if err != nil || !ok || resp == nil {
			t.Fatalf("spilled bg write inside open test must be served end-to-end: ok=%v err=%v miss=%s", ok, err, miss)
		}
	})
}
